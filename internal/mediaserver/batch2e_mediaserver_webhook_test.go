package mediaserver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func batch2eGenerateRSAKeyPair(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 密钥失败: %v", err)
	}
	pubDER := x509.MarshalPKCS1PublicKey(&priv.PublicKey)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: pubDER,
	}))
	return priv, pubPEM
}

func batch2eDecryptRSA(t *testing.T, priv *rsa.PrivateKey, b64 string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		t.Fatalf("Base64 解码失败: %v", err)
	}
	bs := priv.Size()
	var out []byte
	for off := 0; off < len(raw); off += bs {
		chunk, err := rsa.DecryptPKCS1v15(rand.Reader, priv, raw[off:off+bs])
		if err != nil {
			t.Fatalf("RSA 解密失败: %v", err)
		}
		out = append(out, chunk...)
	}
	return string(out)
}

func batch2eWriteEncrypted(w http.ResponseWriter, aesKey string, payload any) {
	w.Header().Set("Content-Type", "application/json")
	raw, _ := json.Marshal(payload)
	enc, _ := UgreenAESGCMEncrypt(string(raw), aesKey)
	_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
}

// TestBatch2EUgreenConcurrent401ReloginPreservesFreshSession 验证 H20-R16-02：
// 绿联内部接口与 media_service 并发请求遭遇旧令牌 401 过期时，先手刷新出新会话后，
// 迟到的旧令牌 401 必须复用新会话而不得抹杀已刷新会话或触发冗余重登，且绝不出现空加密会话报错。
func TestBatch2EUgreenConcurrent401ReloginPreservesFreshSession(t *testing.T) {
	t.Run("internal_mode", func(t *testing.T) {
		priv, pubPEM := batch2eGenerateRSAKeyPair(t)
		var (
			mu          sync.Mutex
			loginCount  atomic.Int32
			activeToken string
			expiredTok1 atomic.Bool

			req1Entered   = make(chan struct{})
			req1Once      sync.Once
			req2Entered   = make(chan struct{})
			req2Once      sync.Once
			releaseReq1   = make(chan struct{})
			tok2Succeeded = make(chan struct{})
			tok2Once      sync.Once
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ugreen/v1/verify/check":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "ok"})
				return
			case "/ugreen/v1/verify/login":
				n := loginCount.Add(1)
				tok := fmt.Sprintf("tok-%d", n)
				mu.Lock()
				activeToken = tok
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"token":      tok,
						"public_key": pubPEM,
					},
				})
				return
			}

			aesKey := batch2eDecryptRSA(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
			reqTok := batch2eDecryptRSA(t, priv, r.Header.Get("X-Ugreen-Token"))

			if reqTok == "tok-1" && expiredTok1.Load() {
				isFirst := false
				req1Once.Do(func() {
					isFirst = true
					close(req1Entered)
				})
				if isFirst {
					<-releaseReq1
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				req2Once.Do(func() { close(req2Entered) })
				<-tok2Succeeded
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			mu.Lock()
			curTok := activeToken
			mu.Unlock()
			if reqTok != curTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if reqTok == "tok-2" {
				tok2Once.Do(func() { close(tok2Succeeded) })
			}

			switch r.URL.Path {
			case "/ugreen/v1/video/media_lib/get_user_list":
				batch2eWriteEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"user_info_arr": []map[string]any{{"uid": 1, "username": "ugadmin", "role": "admin"}},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli := NewUgreenClient(ServerConfig{
			Name:     "Ugreen-Race",
			Type:     ServerTypeUgreen,
			Host:     srv.URL,
			Username: "ugadmin",
			Password: "pw",
			Mode:     UgreenModeInternal,
			Enabled:  true,
		})
		ctx := context.Background()
		if _, err := cli.ListUsers(ctx); err != nil {
			t.Fatalf("初始登录 ListUsers 失败: %v", err)
		}

		expiredTok1.Store(true)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := cli.ListUsers(ctx)
				errs <- err
			}()
		}
		<-req1Entered
		<-req2Entered
		close(releaseReq1)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("并发 401 续期期间 ListUsers 不应失败: %v", err)
			}
		}

		if got := loginCount.Load(); got != 2 {
			t.Fatalf("迟到 401 应复用已刷新的 tok-2，期望 loginCount=2，实际=%d", got)
		}
	})

	t.Run("media_service_mode", func(t *testing.T) {
		var (
			mu          sync.Mutex
			loginCount  atomic.Int32
			activeToken string
			expiredTok1 atomic.Bool

			req1Entered   = make(chan struct{})
			req1Once      sync.Once
			req2Entered   = make(chan struct{})
			req2Once      sync.Once
			releaseReq1   = make(chan struct{})
			tok2Succeeded = make(chan struct{})
			tok2Once      sync.Once
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/emby/Users/AuthenticateByName" {
				n := loginCount.Add(1)
				tok := fmt.Sprintf("ms-tok-%d", n)
				mu.Lock()
				activeToken = tok
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": tok,
					"ServerId":    "srv-1",
					"User":        map[string]any{"Id": "u1", "Name": "ugadmin"},
				})
				return
			}

			reqTok := r.URL.Query().Get("api_key")
			if reqTok == "ms-tok-1" && expiredTok1.Load() {
				isFirst := false
				req1Once.Do(func() {
					isFirst = true
					close(req1Entered)
				})
				if isFirst {
					<-releaseReq1
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				req2Once.Do(func() { close(req2Entered) })
				<-tok2Succeeded
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			mu.Lock()
			curTok := activeToken
			mu.Unlock()
			if reqTok != curTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if reqTok == "ms-tok-2" {
				tok2Once.Do(func() { close(tok2Succeeded) })
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "u1", "Name": "ugadmin"})
		}))
		defer srv.Close()

		cli := NewUgreenClient(ServerConfig{
			Name:     "Ugreen-MS-Race",
			Type:     ServerTypeUgreen,
			Host:     srv.URL,
			Username: "ugadmin",
			Password: "pw",
			Mode:     UgreenModeMediaService,
			Enabled:  true,
		})
		ctx := context.Background()
		if err := cli.TestConnection(ctx); err != nil {
			t.Fatalf("初始 media_service 登录失败: %v", err)
		}

		expiredTok1.Store(true)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- cli.TestConnection(ctx)
			}()
		}
		<-req1Entered
		<-req2Entered
		close(releaseReq1)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("media_service 并发 401 续期不应失败: %v", err)
			}
		}
		if got := loginCount.Load(); got != 2 {
			t.Fatalf("media_service 迟到 401 应复用 ms-tok-2，期望 loginCount=2，实际=%d", got)
		}
	})
}

// TestBatch2EUgreenInternalMultiFolderLibrarySync 验证 H20-R16-03：
// 绿联内部接口同一媒体库挂载多个物理根目录时，GetLibraries 完整返回全部目录，
// ListAllMediaItemsWithSeasons 遍历并同步全部挂载目录条目，且路径刷新诊断全部命中。
func TestBatch2EUgreenInternalMultiFolderLibrarySync(t *testing.T) {
	priv, pubPEM := batch2eGenerateRSAKeyPair(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ugreen/v1/verify/check":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "ok"})
			return
		case "/ugreen/v1/verify/login":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"token": "tok-multi", "public_key": pubPEM},
			})
			return
		}

		aesKey := batch2eDecryptRSA(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
		plainQ, _ := UgreenAESGCMDecrypt(r.URL.Query().Get("encrypt_query"), aesKey)
		qVals, _ := url.ParseQuery(plainQ)

		switch r.URL.Path {
		case "/ugreen/v1/video/homepage/media_list":
			batch2eWriteEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"media_lib_info_list": []map[string]any{
						{"media_lib_set_id": 101, "media_name": "电影库", "video_count": 2},
					},
				},
			})
		case "/ugreen/v1/video/poster_wall/media_lib/get_folder":
			switch qVals.Get("path") {
			case "":
				batch2eWriteEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"folder_arr": []map[string]any{
							{"media_lib_set_id": 101, "path": "/vol1/movies"},
							{"media_lib_set_id": 101, "path": "/vol2/movies"},
							{"media_lib_set_id": 101, "path": "/vol1/movies"}, // 重复项应去重
						},
					},
				})
			case "/vol1/movies":
				batch2eWriteEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{"ug_video_info_id": 1001, "media_lib_set_id": 101, "type": 1, "name": "电影A", "year": 2024, "tmdb_id": 10001, "path": "/vol1/movies/A.mkv"},
						},
					},
				})
			case "/vol2/movies":
				batch2eWriteEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{"ug_video_info_id": 1002, "media_lib_set_id": 101, "type": 1, "name": "电影B", "year": 2025, "tmdb_id": 10002, "path": "/vol2/movies/B.mkv"},
						},
					},
				})
			default:
				batch2eWriteEncrypted(w, aesKey, map[string]any{"code": 200, "data": map[string]any{"is_last_page": true}})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewUgreenClient(ServerConfig{
		Name:     "Ugreen-MultiDir",
		Type:     ServerTypeUgreen,
		Host:     srv.URL,
		Username: "ugadmin",
		Password: "pw",
		Mode:     UgreenModeInternal,
		Enabled:  true,
	})
	ctx := context.Background()
	libs, err := cli.GetLibraries(ctx)
	if err != nil {
		t.Fatalf("GetLibraries 失败: %v", err)
	}
	if len(libs) != 1 || len(libs[0].Paths) != 2 {
		t.Fatalf("期望媒体库保留 2 个去重物理目录，实际 libs=%+v", libs)
	}
	items, err := cli.ListAllMediaItemsWithSeasons(ctx)
	if err != nil {
		t.Fatalf("ListAllMediaItemsWithSeasons 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望同步全部 2 个挂载目录共 2 部电影，实际=%d items=%+v", len(items), items)
	}
	matched, unmatched, _ := cli.InspectRefreshPaths(ctx, []string{"/vol1/movies/A.mkv", "/vol2/movies/B.mkv"})
	if len(unmatched) != 0 || len(matched) != 1 {
		t.Fatalf("多目录路径刷新诊断应全部命中电影库: matched=%v unmatched=%v", matched, unmatched)
	}
}

type batch2eDelayStore struct {
	*MemoryDeleteConfirmStore
	listDelay   time.Duration
	createDelay time.Duration
}

func (s *batch2eDelayStore) ListPending(ctx context.Context) ([]DeleteConfirmRecord, error) {
	if s.listDelay > 0 {
		time.Sleep(s.listDelay)
	}
	return s.MemoryDeleteConfirmStore.ListPending(ctx)
}

func (s *batch2eDelayStore) Create(ctx context.Context, rec *DeleteConfirmRecord) (int64, error) {
	if s.createDelay > 0 {
		time.Sleep(s.createDelay)
	}
	return s.MemoryDeleteConfirmStore.Create(ctx, rec)
}

// TestBatch2EWebhookConcurrentSameTargetDedup 验证 H20-R16-04：
// 同一删片目标的并发 Webhook 在 HandleWebhook 中按 targetKey 串行互斥：
// 1) auto_strm 模式下不返回 ErrDeleteNotPending、不残留孤儿 pending、仅执行一次删除；
// 2) confirm 模式下仅创建 1 条 pending 确认单且两路均幂等复用同一确认单 ID。
func TestBatch2EWebhookConcurrentSameTargetDedup(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	ev := &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: "Emby-Main",
		Event:      "library.deleted",
		ItemID:     "item-99",
		ItemName:   "Demo",
		ItemPath:   "/emby_strm/Movies/Demo (2025)/Demo.strm",
	}

	// 场景 A：auto_strm 并发去重无孤儿 pending、无 ErrDeleteNotPending
	autoMem := NewMemoryDeleteConfirmStore()
	autoStore := &batch2eDelayStore{
		MemoryDeleteConfirmStore: autoMem,
		createDelay:              20 * time.Millisecond,
	}
	var execCount atomic.Int32
	execStarted := make(chan struct{})
	execRelease := make(chan struct{})
	var execOnce sync.Once
	wpAuto := &WebhookProcessor{
		ConfirmStore:    autoStore,
		AsyncAutoDelete: false,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			execCount.Add(1)
			execOnce.Do(func() { close(execStarted) })
			<-execRelease
			return nil
		},
	}
	wpAuto.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:          true,
		Mode:             SyncDeleteModeAutoStrm,
		EmbyPathPrefix:   "/emby_strm",
		LocalStrmRoot:    strmRoot,
		AllowedStrmRoots: []string{strmRoot},
	})

	type whRes struct {
		rec *DeleteConfirmRecord
		err error
	}
	resCh := make(chan whRes, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := wpAuto.HandleWebhook(ctx, ev)
			resCh <- whRes{rec: r, err: err}
		}()
	}
	<-execStarted
	// 等待一小段时间确保第 2 路已经过 targetKey 锁检查并复用在途记录
	time.Sleep(40 * time.Millisecond)
	close(execRelease)
	wg.Wait()
	close(resCh)

	var gotIDs []int64
	for r := range resCh {
		if r.err != nil {
			t.Fatalf("auto_strm 并发同目标不应报错: %v", r.err)
		}
		if r.rec == nil || r.rec.ID <= 0 {
			t.Fatalf("auto_strm 并发同目标应返回有效记录: %+v", r.rec)
		}
		gotIDs = append(gotIDs, r.rec.ID)
	}
	if len(gotIDs) != 2 || gotIDs[0] != gotIDs[1] {
		t.Fatalf("auto_strm 两路并发应复用同一确认单 ID，实际=%v", gotIDs)
	}
	if execCount.Load() != 1 {
		t.Fatalf("auto_strm 同目标并发应仅执行 1 次删片，实际=%d", execCount.Load())
	}
	pendingsAuto, _ := autoMem.ListPending(ctx)
	if len(pendingsAuto) != 0 {
		t.Fatalf("auto_strm 完成后不应残留孤儿 pending 记录，实际=%d", len(pendingsAuto))
	}

	// 场景 B：confirm 并发去重仅产生 1 条 pending 记录
	confMem := NewMemoryDeleteConfirmStore()
	confStore := &batch2eDelayStore{
		MemoryDeleteConfirmStore: confMem,
		listDelay:                20 * time.Millisecond,
	}
	wpConfirm := &WebhookProcessor{ConfirmStore: confStore}
	wpConfirm.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:          true,
		Mode:             SyncDeleteModeConfirm,
		EmbyPathPrefix:   "/emby_strm",
		LocalStrmRoot:    strmRoot,
		AllowedStrmRoots: []string{strmRoot},
	})
	confResCh := make(chan whRes, 3)
	var wg2 sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			r, err := wpConfirm.HandleWebhook(ctx, ev)
			confResCh <- whRes{rec: r, err: err}
		}()
	}
	wg2.Wait()
	close(confResCh)

	pendingsConf, _ := confMem.ListPending(ctx)
	if len(pendingsConf) != 1 {
		t.Fatalf("confirm 模式并发入站应仅生成 1 条 pending 确认单，实际=%d", len(pendingsConf))
	}
	for r := range confResCh {
		if r.err != nil || r.rec == nil || r.rec.ID != pendingsConf[0].ID {
			t.Fatalf("confirm 并发返回记录应幂等复用 ID=%d，实际 rec=%+v err=%v", pendingsConf[0].ID, r.rec, r.err)
		}
	}
	_ = filepath.Join(strmRoot, "Movies", "Demo (2025)", "Demo.strm")
}

// TestBatch2EMediaServerRedirectOriginTokenGuard 验证 H20-R16-07：
// 1) Emby/Jellyfin/Plex 客户端在跨源 302 重定向时必须剥离 X-Emby-Token / X-Plex-Token / Authorization 等认证头；
// 2) 同源 302 重定向正常保留认证头并成功完成请求。
func TestBatch2EMediaServerRedirectOriginTokenGuard(t *testing.T) {
	ctx := context.Background()

	type capturedHeaders struct {
		embyToken     string
		plexToken     string
		authorization string
	}
	var mu sync.Mutex
	var got capturedHeaders

	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got.embyToken = r.Header.Get("X-Emby-Token")
		got.plexToken = r.Header.Get("X-Plex-Token")
		got.authorization = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Items":[]}`))
	}))
	defer sink.Close()

	// 跨源重定向：127.0.0.1 -> localhost（不同主机名且不同端口）
	sinkCrossHost := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sinkCrossHost+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirector.Close()

	jf := NewJellyfinClient(ServerConfig{
		Name:   "jf-cross",
		Type:   ServerTypeJellyfin,
		Host:   redirector.URL,
		APIKey: "jellyfin-demo-token",
	})
	_ = jf.TestConnection(ctx)
	mu.Lock()
	jfAuth, jfToken := got.authorization, got.embyToken
	mu.Unlock()
	if jfAuth != "" || jfToken != "" {
		t.Fatalf("跨源重定向不得泄露 Jellyfin 认证头: Authorization=%q X-Emby-Token=%q", jfAuth, jfToken)
	}

	mu.Lock()
	got = capturedHeaders{}
	mu.Unlock()
	plex := NewPlexClient(ServerConfig{
		Name:   "plex-cross",
		Type:   ServerTypePlex,
		Host:   redirector.URL,
		APIKey: "plex-demo-token",
	})
	_, _ = plex.FetchSections(ctx)
	mu.Lock()
	plexToken := got.plexToken
	mu.Unlock()
	if plexToken != "" {
		t.Fatalf("跨源重定向不得泄露 Plex 认证头: X-Plex-Token=%q", plexToken)
	}

	// 同源重定向：认证头必须正常保留且调用成功
	sameOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			http.Redirect(w, r, "/emby/Users/real", http.StatusFound)
		case "/emby/Users/real":
			if r.Header.Get("X-Emby-Token") != "emby-same-origin-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/library/sections":
			http.Redirect(w, r, "/library/sections/real", http.StatusFound)
		case "/library/sections/real":
			if r.Header.Get("X-Plex-Token") != "plex-same-origin-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"Movies","type":"movie"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sameOrigin.Close()

	embySame := NewEmbyClient(ServerConfig{
		Name:   "emby-same",
		Type:   ServerTypeEmby,
		Host:   sameOrigin.URL,
		APIKey: "emby-same-origin-tok",
	})
	if err := embySame.TestConnection(ctx); err != nil {
		t.Fatalf("同源 302 重定向 Emby TestConnection 应保留 token 并成功: %v", err)
	}
	plexSame := NewPlexClient(ServerConfig{
		Name:   "plex-same",
		Type:   ServerTypePlex,
		Host:   sameOrigin.URL,
		APIKey: "plex-same-origin-tok",
	})
	secs, err := plexSame.FetchSections(ctx)
	if err != nil || len(secs) != 1 {
		t.Fatalf("同源 302 重定向 Plex FetchSections 应保留 token 并成功: secs=%+v err=%v", secs, err)
	}
}

// TestBatch2EStripURLCredentialsRemovesUserinfoAndQuery 验证 H20-R16-08：
// StripURLCredentials 在有无 query 参数的情况下均必须剥离 Basic Auth userinfo 与敏感 query 键。
func TestBatch2EStripURLCredentialsRemovesUserinfoAndQuery(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "userinfo_without_query_with_fragment",
			in:   "https://demo-user:demo-pass@emby.example.com/web/index.html#!/item?id=12345",
			want: "https://emby.example.com/web/index.html#!/item?id=12345",
		},
		{
			name: "userinfo_with_sensitive_and_normal_query",
			in:   "https://alice:secret@media.example.com/Items/1?api_key=K1&maxWidth=400",
			want: "https://media.example.com/Items/1?maxWidth=400",
		},
		{
			name: "clean_url_unchanged",
			in:   "https://emby.example.com/web/index.html#!/item?id=12345",
			want: "https://emby.example.com/web/index.html#!/item?id=12345",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripURLCredentials(tc.in); got != tc.want {
				t.Fatalf("StripURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
