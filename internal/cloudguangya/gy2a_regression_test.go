package cloudguangya

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// GY-05 [P0]: 并发登出或扫码切号期间，飞行中的旧令牌刷新不得覆盖新凭据、不得复活已登出账号、不得触发旧账号持久化回调，且新账号不得复用旧账号 refreshFlight。
func TestGY2A_GY05_RefreshAccessTokenCredGenGuardsLogoutAndAccountSwitch(t *testing.T) {
	t.Run("logout_during_inflight_refresh_never_revives", func(t *testing.T) {
		inRefresh := make(chan struct{})
		releaseRefresh := make(chan struct{})
		var persistCalls atomic.Int32

		accSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/auth/token" {
				close(inRefresh)
				<-releaseRefresh
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-A-revived",
					"refresh_token": "rt-A-revived",
					"sub":           "user-A",
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer accSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"expired"}`))
		}))
		defer apiSrv.Close()

		cli := NewClient(Config{
			AccountBaseURL: accSrv.URL,
			APIBaseURL:     apiSrv.URL,
			HTTPClient:     apiSrv.Client(),
			AllowAnyHost:   true,
			OnCredentialUpdate: func(cred Credential) {
				persistCalls.Add(1)
			},
		})
		cli.SyncCredential(Credential{AccessToken: "tok-A-old", RefreshToken: "rt-A-old", UserID: "user-A"})

		done := make(chan error, 1)
		go func() {
			_, err := cli.Quota(context.Background())
			done <- err
		}()

		<-inRefresh
		// 在刷新在途期间执行登出清凭据
		cli.SyncCredential(Credential{})
		close(releaseRefresh)

		err := <-done
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired after logout during refresh, got %v", err)
		}
		if cli.HasAuth() {
			t.Fatalf("expected client to remain logged out, got cred=%+v", cli.SnapshotCredential())
		}
		if persistCalls.Load() != 0 {
			t.Fatalf("expected 0 persistence callbacks for stale refresh, got %d", persistCalls.Load())
		}
	})

	t.Run("account_switch_during_inflight_refresh_isolated", func(t *testing.T) {
		inRefreshA := make(chan struct{})
		releaseRefreshA := make(chan struct{})
		var (
			mu            sync.Mutex
			persistedATs  []string
			refreshTokens []string
		)

		accSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/auth/token" {
				http.NotFound(w, r)
				return
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			rt := body["refresh_token"]
			mu.Lock()
			refreshTokens = append(refreshTokens, rt)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if rt == "rt-A-1" {
				close(inRefreshA)
				<-releaseRefreshA
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-A-new",
					"refresh_token": "rt-A-new",
					"sub":           "user-A",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-B-new",
				"refresh_token": "rt-B-new",
				"sub":           "user-B",
			})
		}))
		defer accSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer tok-A-old" || r.Header.Get("Authorization") == "Bearer tok-B-old" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"expired"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(1000), "usedSpaceSize": int64(100)},
			})
		}))
		defer apiSrv.Close()

		cli := NewClient(Config{
			AccountBaseURL: accSrv.URL,
			APIBaseURL:     apiSrv.URL,
			HTTPClient:     apiSrv.Client(),
			AllowAnyHost:   true,
			OnCredentialUpdate: func(cred Credential) {
				mu.Lock()
				persistedATs = append(persistedATs, cred.AccessToken)
				mu.Unlock()
			},
		})
		cli.SyncCredential(Credential{AccessToken: "tok-A-old", RefreshToken: "rt-A-1", RootID: "root-A", UserID: "user-A"})

		errChA := make(chan error, 1)
		go func() {
			_, err := cli.Quota(context.Background())
			errChA <- err
		}()

		<-inRefreshA
		// 切换到账号 B，并发起账号 B 的 401 刷新，验证不会被账号 A 的 refreshFlight 劫持
		cli.SyncCredential(Credential{AccessToken: "tok-B-old", RefreshToken: "rt-B-1", RootID: "root-B", UserID: "user-B"})
		qB, errB := cli.Quota(context.Background())
		if errB != nil || qB == nil {
			t.Fatalf("account B Quota should succeed via its own refreshFlight, got err=%v", errB)
		}

		// 释放旧账号 A 的迟到刷新响应
		close(releaseRefreshA)
		errA := <-errChA
		if !errors.Is(errA, ErrAuthExpired) {
			t.Fatalf("expected stale account A request to fail with ErrAuthExpired, got %v", errA)
		}

		snap := cli.SnapshotCredential()
		if snap.UserID != "user-B" || snap.RootID != "root-B" || snap.AccessToken != "tok-B-new" || snap.RefreshToken != "rt-B-new" {
			t.Fatalf("account B credential was overwritten by stale refresh A: %+v", snap)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, at := range persistedATs {
			if at == "tok-A-new" {
				t.Fatalf("stale account A token must never be persisted: %v", persistedATs)
			}
		}
	})
}

// GY-09 [P1]: GetItemStrict 必须旁路 60s dirCache 实时回源；putCachedDir 清理消失子项；idIndex 具备 TTL。
func TestGY2A_GY09_GetItemStrictBypassesDirCacheAndEvictsStaleIDIndexWithTTL(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		replaced bool
		listHits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/userres/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		listHits.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		pid, _ := req["parentId"].(string)
		if pid == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "dir-movies", "parentId": "", "fileName": "Movies", "resType": 2}},
				},
			})
			return
		}
		mu.Lock()
		isRep := replaced
		mu.Unlock()
		if !isRep {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "file-old", "parentId": "dir-movies", "fileName": "Old.mkv", "fileSize": 100, "resType": 1}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "success",
			"data": map[string]any{
				"total": 1,
				"list":  []map[string]any{{"fileId": "file-new", "parentId": "dir-movies", "fileName": "New.mkv", "fileSize": 200, "resType": 1}},
			},
		})
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 1. 预热缓存
	if _, err := cli.ListDir(ctx, "dir-movies", "/Movies"); err != nil {
		t.Fatalf("warmup ListDir failed: %v", err)
	}
	if _, ok := cli.LookupCachedItemByID("file-old"); !ok {
		t.Fatalf("expected file-old in idIndex after ListDir")
	}

	// 2. 模拟云端外部删 Old.mkv 并新增 New.mkv（仍在 60s dirCache TTL 内）
	mu.Lock()
	replaced = true
	mu.Unlock()
	beforeHits := listHits.Load()

	// GetItemStrict 必须实时回源，不能命中陈旧缓存
	if _, err := cli.GetItemStrict(ctx, "/Movies/Old.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for externally deleted Old.mkv, got %v", err)
	}
	if listHits.Load() <= beforeHits {
		t.Fatalf("expected GetItemStrict to bypass dirCache and hit upstream")
	}
	if _, ok := cli.LookupCachedItemByID("file-old"); ok {
		t.Fatalf("expected disappeared file-old to be evicted from idIndex")
	}
	newIt, err := cli.GetItemStrict(ctx, "/Movies/New.mkv")
	if err != nil || newIt.FileID != "file-new" {
		t.Fatalf("expected GetItemStrict to see externally created New.mkv, got err=%v item=%+v", err, newIt)
	}

	// 3. 验证 idIndex TTL 到期后失效
	cli.cacheMu.Lock()
	ent := cli.idIndex["file-new"]
	ent.expiresAt = time.Now().Add(-1 * time.Second)
	cli.idIndex["file-new"] = ent
	cli.cacheMu.Unlock()
	if _, ok := cli.LookupCachedItemByID("file-new"); ok {
		t.Fatalf("expected expired idIndex entry to return false")
	}
}

// GY-10 [P1]: 非根 parentID 缺有效非根路径时不伪造根级 "/<name>" 也不污染缓存；ListDir("", "/") 严格使用 RootID。
func TestGY2A_GY10_ListDirParentPathKnownAndRootIDEnforcement(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		seenPIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		pid, _ := req["parentId"].(string)
		mu.Lock()
		seenPIDs = append(seenPIDs, pid)
		mu.Unlock()
		switch pid {
		case "vault-root":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "dir-in-vault", "parentId": "vault-root", "fileName": "VaultMovies", "resType": 2}},
				},
			})
		case "dir-secret":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "file-secret", "parentId": "dir-secret", "fileName": "Secret.mkv", "fileSize": 500, "resType": 1}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "file-outside-root", "parentId": "", "fileName": "Outside.mkv", "resType": 1}},
				},
			})
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt", RootID: "vault-root"})

	// 1. ListDir("", "/") 必须发送配置的 RootID
	rootItems, err := cli.ListDir(ctx, "", "/")
	if err != nil {
		t.Fatalf("ListDir root failed: %v", err)
	}
	if len(rootItems) != 1 || rootItems[0].FileID != "dir-in-vault" || rootItems[0].Path != "/VaultMovies" {
		t.Fatalf("ListDir('', '/') bypassed configured RootID, got %+v", rootItems)
	}
	mu.Lock()
	firstPID := seenPIDs[0]
	mu.Unlock()
	if firstPID != "vault-root" {
		t.Fatalf("expected parentId='vault-root', got %q", firstPID)
	}

	// 2. ListDir("dir-secret", "") 和 ListDir("dir-secret", "/") 不得伪造 "/Secret.mkv" 也不得污染 dirCache/idIndex
	for _, p := range []string{"", "/"} {
		items, err := cli.ListDir(ctx, "dir-secret", p)
		if err != nil {
			t.Fatalf("ListDir(dir-secret, %q) failed: %v", p, err)
		}
		if len(items) != 1 || items[0].Path != "" {
			t.Fatalf("expected empty Path for unknown non-root parent (%q), got %+v", p, items)
		}
		if _, cached := cli.LookupCachedItemByID("file-secret"); cached {
			t.Fatalf("unknown non-root parent listing must not pollute idIndex")
		}
		cli.cacheMu.RLock()
		_, inDirCache := cli.dirCache["id:dir-secret"]
		cli.cacheMu.RUnlock()
		if inDirCache {
			t.Fatalf("unknown non-root parent listing must not pollute dirCache")
		}
	}

	// 3. 当提供真实非根路径后，正常拼装路径并写入索引
	knownItems, err := cli.ListDir(ctx, "dir-secret", "/Protected/SecretDir")
	if err != nil || len(knownItems) != 1 || knownItems[0].Path != "/Protected/SecretDir/Secret.mkv" {
		t.Fatalf("expected real path for known parent, got err=%v items=%+v", err, knownItems)
	}
}

// GY-11 [P1]: 非零业务码配合空 msg 或 "success" msg 不得被误判成功，ListDir 异常不写空缓存。
func TestGY2A_GY11_NonZeroBizCodeWithEmptyOrSuccessMsgRejected(t *testing.T) {
	ctx := context.Background()
	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/nd.bizuserres.s/v1/file/delete_file":
			_, _ = w.Write([]byte(`{"code":41001,"msg":"","data":{}}`))
		case "/userres/v1/file/get_file_list":
			listCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":41002,"msg":"success","data":{"total":0,"list":[]}}`))
		case "/nd.bizassets.s/v1/get_assets":
			_, _ = w.Write([]byte(`{"code":50001,"msg":"","data":{"totalSpaceSize":100,"usedSpaceSize":10}}`))
		case "/nd.bizuserres.s/v1/file/rename":
			_, _ = w.Write([]byte(`{"code":40003,"msg":""}`))
		case "/nd.bizuserres.s/v1/get_res_download_url":
			_, _ = w.Write([]byte(`{"code":40004,"msg":"","data":{"signedURL":"https://cdn.guangyapan.com/x"}}`))
		case "/nd.bizuserres.s/v1/get_res_center_token":
			_, _ = w.Write([]byte(`{"code":50005,"msg":"","data":{"taskId":"t1"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	if err := cli.Delete(ctx, []string{"file-1"}); err == nil {
		t.Fatalf("expected Delete to fail on code=41001 msg=''")
	}
	if _, err := cli.ListDir(ctx, "", "/"); err == nil {
		t.Fatalf("expected ListDir to fail on code=41002 msg='success'")
	}
	// 再次调用 ListDir 应继续回源，说明失败未被缓存为空目录
	if _, err := cli.ListDir(ctx, "", "/"); err == nil {
		t.Fatalf("expected second ListDir to still fail")
	}
	if listCalls.Load() != 2 {
		t.Fatalf("expected 2 upstream ListDir calls (no empty error caching), got %d", listCalls.Load())
	}
	if _, err := cli.Quota(ctx); err == nil {
		t.Fatalf("expected Quota to fail on code=50001 msg=''")
	}
	if err := cli.Rename(ctx, "file-1", "new.mkv"); err == nil {
		t.Fatalf("expected Rename to fail on code=40003 msg=''")
	}
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{RemoteFileID: "file-1"}); err == nil {
		t.Fatalf("expected ResolveDirectLink to fail on code=40004 msg=''")
	}
	if _, _, err := cli.requestUploadToken(ctx, "", "a.mkv", 10, "deadbeef"); err == nil {
		t.Fatalf("expected requestUploadToken to fail on code=50005 msg=''")
	}
}

// GY-12 [P1]: ResolveDirectLink 写 linkCache 必须校验 cacheGen/credGen，防止并发删除或切号后旧直链写回污染缓存。
func TestGY2A_GY12_ResolveDirectLinkCacheGenGuardsConcurrentDeleteAndSwitch(t *testing.T) {
	ctx := context.Background()
	inSign := make(chan struct{})
	releaseSign := make(chan struct{})
	var signCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/nd.bizuserres.s/v1/get_res_download_url":
			n := signCalls.Add(1)
			if n == 1 {
				close(inSign)
				<-releaseSign
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"signedURL": fmt.Sprintf("https://cdn.guangyapan.com/dl/f1?call=%d", n),
				},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok-A", RefreshToken: "rt-A"})

	done := make(chan error, 1)
	go func() {
		_, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-race-1"})
		done <- err
	}()

	<-inSign
	// 并发切号并触发 InvalidateCache
	cli.SyncCredential(Credential{AccessToken: "tok-B", RefreshToken: "rt-B"})
	close(releaseSign)
	if err := <-done; err != nil {
		t.Fatalf("inflight ResolveDirectLink failed: %v", err)
	}

	// 账号 B 随后解析同一 fileID，不得命中账号 A 写回的缓存
	linkB, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-race-1"})
	if err != nil {
		t.Fatalf("account B ResolveDirectLink failed: %v", err)
	}
	if linkB.FromCache || !strings.Contains(linkB.URL, "call=2") || signCalls.Load() != 2 {
		t.Fatalf("expected fresh sign for account B without stale cache pollution, got link=%+v calls=%d", linkB, signCalls.Load())
	}
}

// GY-50 [P2]: ResolveDirectLink 真实解析签名 URL 的 Expires / x-oss-expires 计算有效 TTL，且 singleflight 折叠并发请求。
func TestGY2A_GY50_ResolveDirectLinkURLExpiryAndSingleflight(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		mode     = "short_expires"
		apiCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/nd.bizuserres.s/v1/get_res_download_url" {
			http.NotFound(w, r)
			return
		}
		n := apiCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		m := mode
		mu.Unlock()
		var signedURL string
		switch m {
		case "short_expires":
			exp := time.Now().Add(30 * time.Second).Unix()
			signedURL = fmt.Sprintf("https://cdn.guangyapan.com/dl/sf?Expires=%d&n=%d", exp, n)
		case "oss_relative":
			signedURL = fmt.Sprintf("https://cdn.guangyapan.com/dl/oss?x-oss-expires=45&n=%d", n)
		case "long_expires":
			exp := time.Now().Add(2 * time.Hour).Unix()
			signedURL = fmt.Sprintf("https://cdn.guangyapan.com/dl/long?Expires=%d&n=%d", exp, n)
		case "already_expired":
			exp := time.Now().Add(-5 * time.Second).Unix()
			signedURL = fmt.Sprintf("https://cdn.guangyapan.com/dl/dead?x-oss-expires=%d&n=%d", exp, n)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "success",
			"data": map[string]any{"signedURL": signedURL},
		})
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 1. 并发 6 路解析同一 fileID，必须折叠为 1 次上游签发，且 ExpiresAt <= 30s
	const workers = 6
	var wg sync.WaitGroup
	links := make([]*domain.CloudDirectLink, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			links[idx], errs[idx] = cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
				StorageSlug:  StorageSlug,
				RemoteFileID: "gy-sf-1",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	if apiCalls.Load() != 1 {
		t.Fatalf("expected singleflight to fold 6 concurrent calls into 1, got %d", apiCalls.Load())
	}
	if ttl := time.Until(links[0].ExpiresAt); ttl <= 0 || ttl > 31*time.Second {
		t.Fatalf("expected ExpiresAt to honor 30s URL Expires (not hardcoded 20m), got ttl=%v", ttl)
	}

	// 2. 相对秒数 x-oss-expires=45
	mu.Lock()
	mode = "oss_relative"
	mu.Unlock()
	l2, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "gy-oss-rel"})
	if err != nil {
		t.Fatalf("oss_relative failed: %v", err)
	}
	if ttl := time.Until(l2.ExpiresAt); ttl <= 0 || ttl > 46*time.Second {
		t.Fatalf("expected x-oss-expires=45 to cap TTL <=45s, got ttl=%v", ttl)
	}

	// 3. 超长 2h Expires 应与 defaultLinkCacheTTL (20m) 取最小值
	mu.Lock()
	mode = "long_expires"
	mu.Unlock()
	l3, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "gy-long"})
	if err != nil {
		t.Fatalf("long_expires failed: %v", err)
	}
	if ttl := time.Until(l3.ExpiresAt); ttl > defaultLinkCacheTTL+time.Second || ttl < defaultLinkCacheTTL-5*time.Second {
		t.Fatalf("expected 2h URL expiry capped at %v, got ttl=%v", defaultLinkCacheTTL, ttl)
	}

	// 4. 已过期的 URL 不得写入有效缓存，下一次调用必须重新签发
	mu.Lock()
	mode = "already_expired"
	mu.Unlock()
	beforeCalls := apiCalls.Load()
	l4a, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "gy-dead"})
	if err != nil {
		t.Fatalf("already_expired call 1 failed: %v", err)
	}
	if l4a.ExpiresAt.After(time.Now()) {
		t.Fatalf("expected expired URL to preserve past ExpiresAt, got %v", l4a.ExpiresAt)
	}
	l4b, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "gy-dead"})
	if err != nil {
		t.Fatalf("already_expired call 2 failed: %v", err)
	}
	if l4b.FromCache || apiCalls.Load() != beforeCalls+2 {
		t.Fatalf("expired URL must not be served from cache, got FromCache=%v calls=%d", l4b.FromCache, apiCalls.Load()-beforeCalls)
	}
}

// GY-13 [P1]: ListDir 兼容 0-based 与 1-based 分页并去重，遇到重复死循环/越界/缺字段时报错且不写 dirCache。
func TestGY2A_GY13_ListDirPaginationDedupeAndLoopProtection(t *testing.T) {
	ctx := context.Background()

	makeItems := func(start, count int) []map[string]any {
		out := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("item-%03d", start+i)
			out = append(out, map[string]any{
				"fileId":   id,
				"parentId": "dir-big",
				"fileName": id + ".mkv",
				"fileSize": 1000,
				"resType":  1,
			})
		}
		return out
	}

	t.Run("one_based_server_no_duplicate_no_truncation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var req struct {
				Page int `json:"page"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			p := req.Page
			if p <= 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"total": 150, "list": makeItems(0, 100)},
				})
				return
			}
			if p == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"total": 150, "list": makeItems(100, 50)},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": 150, "list": []map[string]any{}},
			})
		}))
		defer srv.Close()

		cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
		cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

		items, err := cli.ListDir(ctx, "dir-big", "/BigDir")
		if err != nil {
			t.Fatalf("1-based ListDir failed: %v", err)
		}
		if len(items) != 150 {
			t.Fatalf("expected 150 unique items, got %d", len(items))
		}
		seen := make(map[string]int, len(items))
		for _, it := range items {
			seen[it.FileID]++
		}
		if len(seen) != 150 || seen["item-000"] != 1 || seen["item-149"] != 1 {
			t.Fatalf("expected exact 150 unique items without duplication/truncation, unique=%d item-000=%d item-149=%d",
				len(seen), seen["item-000"], seen["item-149"])
		}
	})

	t.Run("infinite_duplicate_page_errors_and_never_caches", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// 不管 page 是多少都返回同样的 100 条（死循环）
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": 500, "list": makeItems(0, 100)},
			})
		}))
		defer srv.Close()

		cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
		cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

		if _, err := cli.ListDir(ctx, "dir-big", "/LoopDir"); err == nil {
			t.Fatalf("expected duplicate page loop error")
		}
		if calls.Load() > 5 {
			t.Fatalf("expected early loop termination, got %d calls", calls.Load())
		}
		cli.cacheMu.RLock()
		_, cached := cli.dirCache["id:dir-big"]
		cli.cacheMu.RUnlock()
		if cached {
			t.Fatalf("errored pagination must not write dirCache")
		}
	})

	t.Run("total_overflow_errors_and_never_caches", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": 1, "list": makeItems(0, 3)},
			})
		}))
		defer srv.Close()

		cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
		cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

		if _, err := cli.ListDir(ctx, "dir-big", "/OverflowDir"); err == nil {
			t.Fatalf("expected total overflow error when unique items > total")
		}
		cli.cacheMu.RLock()
		_, cached := cli.dirCache["id:dir-big"]
		cli.cacheMu.RUnlock()
		if cached {
			t.Fatalf("overflowed pagination must not write dirCache")
		}
	})
}

// GY-14 [P1]: Rename 拒绝重命名根目录 ("/"、"0"、"root"、RootID) 及非法名称。
func TestGY2A_GY14_RenameRootProtectionAndInvalidName(t *testing.T) {
	ctx := context.Background()
	var upstreamHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt", RootID: "vault-root-99"})

	for _, id := range []string{"/", "0", "root", "ROOT", "vault-root-99"} {
		if err := cli.Rename(ctx, id, "Hacked"); !errors.Is(err, ErrRootProtected) {
			t.Fatalf("Rename(%q) expected ErrRootProtected, got %v", id, err)
		}
	}
	for _, badName := range []string{".", "..", "a/b.mkv", `a\b.mkv`} {
		if err := cli.Rename(ctx, "file-ok-1", badName); err == nil {
			t.Fatalf("Rename with invalid name %q expected error", badName)
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for blocked renames, got %d", upstreamHits.Load())
	}
	if err := cli.Rename(ctx, "file-ok-1", "Valid.Name.mkv"); err != nil {
		t.Fatalf("valid Rename failed: %v", err)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream call for valid rename, got %d", upstreamHits.Load())
	}
}

// GY-42 [P2]: 配额与目录项 DTO 同时兼容 totalSpaceSize/usedSpaceSize/resType 与 storageTotal/storageUsed/isFolder。
func TestGY2A_GY42_QuotaAndFileListDTODriftCompatibility(t *testing.T) {
	ctx := context.Background()
	var (
		mu      sync.Mutex
		variant = "storage_isfolder"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		v := variant
		mu.Unlock()
		switch r.URL.Path {
		case "/nd.bizassets.s/v1/get_assets":
			switch v {
			case "storage_isfolder":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"storageTotal": int64(2000), "storageUsed": int64(500)},
				})
			case "space_restype":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"totalSpaceSize": int64(4000), "usedSpaceSize": int64(1000)},
				})
			case "missing_fields":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{},
				})
			}
		case "/userres/v1/file/get_file_list":
			if v == "storage_isfolder" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 2,
						"list": []map[string]any{
							{"fileId": "d1", "fileName": "Movies", "isFolder": true},
							{"fileId": "f1", "fileName": "a.mkv", "isFolder": false, "fileSize": 123},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 2,
					"list": []map[string]any{
						{"fileId": "d2", "fileName": "TV", "resType": 2},
						{"fileId": "f2", "fileName": "b.mkv", "resType": 1, "fileSize": 456},
					},
				},
			})
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// Variant 1: storageTotal/storageUsed + isFolder
	q1, err := cli.Quota(ctx)
	if err != nil || q1.TotalBytes != 2000 || q1.UsedBytes != 500 || q1.FreeBytes != 1500 {
		t.Fatalf("storageTotal/storageUsed DTO parse failed: err=%v q=%+v", err, q1)
	}
	items1, err := cli.ListDir(ctx, "", "/")
	if err != nil || len(items1) != 2 || !items1[0].IsDir || items1[1].IsDir {
		t.Fatalf("isFolder DTO parse failed: err=%v items=%+v", err, items1)
	}

	// Variant 2: totalSpaceSize/usedSpaceSize + resType
	mu.Lock()
	variant = "space_restype"
	mu.Unlock()
	cli.InvalidateCache()
	q2, err := cli.Quota(ctx)
	if err != nil || q2.TotalBytes != 4000 || q2.UsedBytes != 1000 || q2.FreeBytes != 3000 {
		t.Fatalf("totalSpaceSize/usedSpaceSize DTO parse failed: err=%v q=%+v", err, q2)
	}
	items2, err := cli.ListDir(ctx, "", "/")
	if err != nil || len(items2) != 2 || !items2[0].IsDir || items2[1].IsDir {
		t.Fatalf("resType DTO parse failed: err=%v items=%+v", err, items2)
	}

	// Variant 3: 配额字段完全缺失时报错，避免静默零值
	mu.Lock()
	variant = "missing_fields"
	mu.Unlock()
	if _, err := cli.Quota(ctx); err == nil {
		t.Fatalf("expected error when quota response omits all known space fields")
	}
}

// GY-21 [P1]: calcUploadPartSize 在 4K Remux 大文件下动态保证分片数 <= 10,000、MiB 对齐且单片 <= 5 GiB。
func TestGY2A_GY21_CalcUploadPartSizeRespectsOSS10000Limit(t *testing.T) {
	const (
		mib = int64(1024 * 1024)
		gib = int64(1024 * 1024 * 1024)
		tib = int64(1024) * gib
	)
	sizes := []int64{
		1,
		50 * mib,
		10 * gib,
		40 * gib,
		50 * gib,
		100 * gib,
		160 * gib,
		200 * gib,
		1 * tib,
		48 * tib,
	}
	for _, sz := range sizes {
		ps := calcUploadPartSize(sz)
		if ps <= 0 || ps%mib != 0 {
			t.Fatalf("size=%d: partSize=%d must be positive and MiB-aligned", sz, ps)
		}
		if ps > ossMaxPartSize {
			t.Fatalf("size=%d: partSize=%d exceeds 5 GiB OSS limit", sz, ps)
		}
		partCount := (sz + ps - 1) / ps
		if partCount > ossMaxParts {
			t.Fatalf("size=%d: partCount=%d (partSize=%d) exceeds OSS 10,000 parts limit", sz, partCount, ps)
		}
	}
}

// GY-22 [P1]: OSS CompleteMultipartUpload 返回 HTTP 200 <Error> XML 或空/非法根元素时必须判失败并触发 abort 清理。
func TestGY2A_GY22_OSSCompleteMultipart200ErrorTriggersAbortAndFails(t *testing.T) {
	ctx := context.Background()
	sampleFile := filepath.Join(t.TempDir(), "remux.mkv")
	if err := os.WriteFile(sampleFile, []byte(strings.Repeat("01234567", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		body string
	}{
		{name: "http200_xml_error", body: `<Error><Code>InvalidPart</Code><Message>part mismatch</Message></Error>`},
		{name: "http200_empty_body", body: ``},
		{name: "http200_unexpected_root", body: `<UnknownResult><Status>weird</Status></UnknownResult>`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var completeCalls, abortCalls atomic.Int32
			ossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.RawQuery == "uploads":
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>up-gy22</UploadId></InitiateMultipartUploadResult>`)
				case r.Method == http.MethodPut && strings.Contains(r.URL.RawQuery, "partNumber="):
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("ETag", `"etag-1"`)
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploadId="):
					_, _ = io.Copy(io.Discard, r.Body)
					completeCalls.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.body)
				case r.Method == http.MethodDelete && strings.Contains(r.URL.RawQuery, "uploadId="):
					abortCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ossSrv.Close()

			oc, err := newOSSClient(ossCredentials{
				Endpoint:        ossSrv.URL,
				Bucket:          "gy-bucket",
				AccessKeyID:     "ak",
				AccessKeySecret: "sk",
				SecurityToken:   "sts",
			}, ossSrv.Client(), true)
			if err != nil {
				t.Fatalf("newOSSClient failed: %v", err)
			}
			cli := NewClient(Config{AllowAnyHost: true})
			err = cli.multipartUploadLocalFile(ctx, oc, "u/remux.mkv", sampleFile, int64(32768), nil)
			if err == nil {
				t.Fatalf("case %s: expected multipartUploadLocalFile to fail", tc.name)
			}
			if completeCalls.Load() != 1 || abortCalls.Load() != 1 {
				t.Fatalf("case %s: expected complete=1 abort=1, got complete=%d abort=%d",
					tc.name, completeCalls.Load(), abortCalls.Load())
			}
		})
	}
}

// GY-23 [P1]: OSS 上传客户端（含默认客户端与外部注入 UploadHTTPClient）强制禁止重定向，阻断跨源 302 泄露 STS Token。
func TestGY2A_GY23_OSSClientBlocksCrossOriginRedirectAndSTSTokenLeak(t *testing.T) {
	ctx := context.Background()
	var evilHits atomic.Int32
	var leakedToken atomic.Value

	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		leakedToken.Store(r.Header.Get("x-oss-security-token"))
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>evil-id</UploadId></InitiateMultipartUploadResult>`)
	}))
	defer evilSrv.Close()

	redirectOSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirectOSS.Close()

	// 外部故意注入允许重定向的 UploadHTTPClient
	customUploadClient := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return nil
		},
	}
	cli := NewClient(Config{
		UploadHTTPClient: customUploadClient,
		AllowAnyHost:     true,
	})
	oc, err := newOSSClient(ossCredentials{
		Endpoint:        redirectOSS.URL,
		Bucket:          "gy-bucket",
		AccessKeyID:     "ak",
		AccessKeySecret: "sk",
		SecurityToken:   "sts-secret-token-must-not-leak",
	}, cli.uploadHTTPClient, true)
	if err != nil {
		t.Fatalf("newOSSClient failed: %v", err)
	}

	if _, err := oc.initiateMultipart(ctx, "u/test.mkv"); err == nil {
		t.Fatalf("expected 302 redirect to fail initiateMultipart")
	}
	if evilHits.Load() != 0 {
		t.Fatalf("OSS upload client followed cross-origin redirect: evilHits=%d leakedToken=%v",
			evilHits.Load(), leakedToken.Load())
	}
	// 同时确认直接调用 newOSSClient(cred, nil, true) 默认客户端也禁止重定向
	ocDefault, err := newOSSClient(ossCredentials{
		Endpoint:        redirectOSS.URL,
		Bucket:          "gy-bucket",
		AccessKeyID:     "ak",
		AccessKeySecret: "sk",
		SecurityToken:   "sts-secret-2",
	}, nil, true)
	if err != nil {
		t.Fatalf("newOSSClient(nil) failed: %v", err)
	}
	if err := ocDefault.putEmptyObject(ctx, "u/empty.mkv"); err == nil {
		t.Fatalf("expected 302 redirect to fail putEmptyObject")
	}
	if evilHits.Load() != 0 {
		t.Fatalf("default OSS client followed redirect: evilHits=%d", evilHits.Load())
	}
}

// GY-24 [P1]: checkCanFlashUpload 仅在业务成功 + canFlashUpload=true + fileId!="" 时判秒传命中。
func TestGY2A_GY24_CheckCanFlashUploadStrictConditions(t *testing.T) {
	ctx := context.Background()
	sampleFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(sampleFile, []byte(strings.Repeat("XYZ12345", 8192)), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		respBody  map[string]any
		wantRapid bool
	}{
		{
			name: "code0_canFlash_false_with_nonempty_fileId_must_miss",
			respBody: map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"canFlashUpload": false, "fileId": "fid-unrelated"},
			},
			wantRapid: false,
		},
		{
			name: "code400_canFlash_true_with_fileId_must_miss",
			respBody: map[string]any{
				"code": 400, "msg": "bad request",
				"data": map[string]any{"canFlashUpload": true, "fileId": "fid-unrelated"},
			},
			wantRapid: false,
		},
		{
			name: "code0_canFlash_true_with_empty_fileId_must_miss",
			respBody: map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"canFlashUpload": true, "fileId": ""},
			},
			wantRapid: false,
		},
		{
			name: "code156_canFlash_true_with_fileId_must_hit",
			respBody: map[string]any{
				"code": 156, "msg": "秒传成功",
				"data": map[string]any{"canFlashUpload": true, "fileId": "fid-valid-hit"},
			},
			wantRapid: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/nd.bizuserres.s/v1/get_res_center_token":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "msg": "success",
						"data": map[string]any{"taskId": "task-gy24"},
					})
				case "/userres/v1/check_can_flash_upload":
					_ = json.NewEncoder(w).Encode(tc.respBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
			cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

			res, err := cli.UploadWithOptions(ctx, FileItem{FileID: "dir-1", Path: "/Movies", IsDir: true}, sampleFile, "movie.mkv", UploadOptions{RapidOnly: true})
			if tc.wantRapid {
				if err != nil || !res.Rapid || res.FileID != "fid-valid-hit" {
					t.Fatalf("expected rapid hit, got err=%v res=%+v", err, res)
				}
			} else {
				if !errors.Is(err, ErrRapidUploadMiss) {
					t.Fatalf("expected ErrRapidUploadMiss, got err=%v res=%+v", err, res)
				}
			}
		})
	}
}

// GY-25 [P1]: 根目录上传和无 Path 父目录上传后正确清理 dirCache / idIndex / linkCache。
func TestGY2A_GY25_UploadRootAndNoPathParentCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	sampleFile := filepath.Join(t.TempDir(), "up.mkv")
	if err := os.WriteFile(sampleFile, []byte("hello-guangya-upload"), 0o644); err != nil {
		t.Fatal(err)
	}

	var listCalls atomic.Int32
	var signCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			listCalls.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			pid, _ := req["parentId"].(string)
			if pid == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 1,
						"list":  []map[string]any{{"fileId": "fid-root-old", "parentId": "", "fileName": "up.mkv", "fileSize": 10, "resType": 1}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "fid-sub-1", "parentId": "dir-sub", "fileName": "old.mkv", "fileSize": 10, "resType": 1}},
				},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			n := signCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"signedURL": fmt.Sprintf("https://cdn.guangyapan.com/dl?n=%d", n)},
			})
		case "/nd.bizuserres.s/v1/get_res_center_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 156, "msg": "上传已完成",
				"data": map[string]any{"taskId": "task-rapid-1"},
			})
		case "/nd.bizuserres.s/v1/file/get_info_by_task_id":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"fileId": "fid-new-uploaded"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 场景 1：根目录上传清理根目录 idIndex 与 linkCache（无 "//" 失效漏洞）
	if _, err := cli.ListDir(ctx, "", "/"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{RemoteFileID: "fid-root-old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.UploadWithOptions(ctx, FileItem{FileID: "", Path: "/", IsDir: true}, sampleFile, "up.mkv", UploadOptions{RapidOnly: true}); err != nil {
		t.Fatalf("root upload failed: %v", err)
	}
	if _, ok := cli.LookupCachedItemByID("fid-root-old"); ok {
		t.Fatalf("root upload must invalidate root idIndex entry")
	}
	lAfter, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{RemoteFileID: "fid-root-old"})
	if err != nil || lAfter.FromCache || signCalls.Load() != 2 {
		t.Fatalf("root upload must invalidate linkCache, got err=%v fromCache=%v signCalls=%d", err, lAfter.FromCache, signCalls.Load())
	}

	// 场景 2：无 Path 仅 FileID 的父目录上传，按 parent.FileID 精准失效 dirCache["id:dir-sub"]
	if _, err := cli.ListDir(ctx, "dir-sub", "/Movies"); err != nil {
		t.Fatal(err)
	}
	beforeList := listCalls.Load()
	if _, err := cli.UploadWithOptions(ctx, FileItem{FileID: "dir-sub", Path: "", IsDir: true}, sampleFile, "up.mkv", UploadOptions{RapidOnly: true}); err != nil {
		t.Fatalf("no-path parent upload failed: %v", err)
	}
	if _, ok := cli.LookupCachedItemByID("fid-sub-1"); ok {
		t.Fatalf("no-path parent upload must evict child idIndex by parent.FileID")
	}
	if _, err := cli.ListDir(ctx, "dir-sub", "/Movies"); err != nil {
		t.Fatal(err)
	}
	if listCalls.Load() != beforeList+1 {
		t.Fatalf("expected ListDir after no-path parent upload to refetch upstream, got calls delta=%d", listCalls.Load()-beforeList)
	}
}

// GY-45 & GY-46 [P2]: checkCanFlashUpload 不吞 ErrAuthExpired / ctx.Err() / 5xx 错误；multipartUploadLocalFile 的 abortMultipart 带短超时上下文。
func TestGY2A_GY45_GY46_FlashUploadErrorPropagationAndBoundedAbort(t *testing.T) {
	sampleFile := filepath.Join(t.TempDir(), "vid.mkv")
	if err := os.WriteFile(sampleFile, []byte(strings.Repeat("ABCD", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("gy45_auth_expired_not_swallowed_as_rapid_miss", func(t *testing.T) {
		accSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		}))
		defer accSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/nd.bizuserres.s/v1/get_res_center_token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"taskId": "task-gy45-auth"},
				})
			case "/userres/v1/check_can_flash_upload":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"expired"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		cli := NewClient(Config{
			AccountBaseURL: accSrv.URL,
			APIBaseURL:     apiSrv.URL,
			HTTPClient:     apiSrv.Client(),
			AllowAnyHost:   true,
		})
		cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

		_, err := cli.UploadWithOptions(context.Background(), FileItem{FileID: "d1", Path: "/M"}, sampleFile, "vid.mkv", UploadOptions{RapidOnly: true})
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired (must not swallow into ErrRapidUploadMiss), got %v", err)
		}
	})

	t.Run("gy45_ctx_canceled_and_http500_not_swallowed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var mode atomic.Int32 // 0=cancel, 1=500
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/nd.bizuserres.s/v1/get_res_center_token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"taskId": "task-gy45"},
				})
			case "/userres/v1/check_can_flash_upload":
				if mode.Load() == 0 {
					cancel()
					select {
					case <-r.Context().Done():
					case <-time.After(100 * time.Millisecond):
					}
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`internal error`))
			}
		}))
		defer srv.Close()

		cli := NewClient(Config{APIBaseURL: srv.URL, HTTPClient: srv.Client(), AllowAnyHost: true})
		cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

		_, err := cli.UploadWithOptions(ctx, FileItem{FileID: "d1", Path: "/M"}, sampleFile, "vid.mkv", UploadOptions{RapidOnly: true})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		mode.Store(1)
		_, err = cli.UploadWithOptions(context.Background(), FileItem{FileID: "d1", Path: "/M"}, sampleFile, "vid.mkv", UploadOptions{RapidOnly: true})
		if err == nil || errors.Is(err, ErrRapidUploadMiss) {
			t.Fatalf("expected HTTP 500 error to propagate (not ErrRapidUploadMiss), got %v", err)
		}
	})

	t.Run("gy46_abort_multipart_uses_bounded_independent_timeout", func(t *testing.T) {
		var (
			abortSawDeadline atomic.Bool
			abortTTL         atomic.Int64
			abortNotCanceled atomic.Bool
		)
		baseRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.RawQuery == "uploads":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/xml"}},
					Body:       io.NopCloser(strings.NewReader(`<InitiateMultipartUploadResult><UploadId>up-gy46</UploadId></InitiateMultipartUploadResult>`)),
				}, nil
			case req.Method == http.MethodPut && strings.Contains(req.URL.RawQuery, "partNumber="):
				<-req.Context().Done()
				return nil, req.Context().Err()
			case req.Method == http.MethodDelete && strings.Contains(req.URL.RawQuery, "uploadId="):
				if dl, ok := req.Context().Deadline(); ok {
					abortSawDeadline.Store(true)
					abortTTL.Store(int64(time.Until(dl)))
				}
				abortNotCanceled.Store(req.Context().Err() == nil)
				return &http.Response{
					StatusCode: http.StatusNoContent,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		})

		hc := &http.Client{Timeout: 10 * time.Minute, Transport: baseRT}
		oc, err := newOSSClient(ossCredentials{
			Endpoint:        "https://oss-cn-shanghai.aliyuncs.com",
			Bucket:          "gy-bucket",
			AccessKeyID:     "ak",
			AccessKeySecret: "sk",
			SecurityToken:   "sts",
		}, hc, false)
		if err != nil {
			t.Fatalf("newOSSClient failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		cli := NewClient(Config{})
		err = cli.multipartUploadLocalFile(ctx, oc, "u/vid.mkv", sampleFile, int64(16384), nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if !abortSawDeadline.Load() || !abortNotCanceled.Load() {
			t.Fatalf("expected abortMultipart to run with independent bounded context, sawDeadline=%v notCanceled=%v",
				abortSawDeadline.Load(), abortNotCanceled.Load())
		}
		gotTTL := time.Duration(abortTTL.Load())
		if gotTTL <= 0 || gotTTL > 20*time.Second {
			t.Fatalf("expected bounded abort timeout <=20s (not 10m unbounded), got %v", gotTTL)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// 顺带协同增强: SetRateLimits 传入 <= 0 时恢复对应默认速率，同时保持正值限幅 [0.5, 10]。
func TestGY2A_SetRateLimitsResetToDefaultOnNonPositive(t *testing.T) {
	// 生产默认 2.0 QPS (500ms)
	cli := NewClient(Config{})
	defAPI, defDL := cli.RateLimits()
	if defAPI < 1.99 || defAPI > 2.01 || defDL < 1.99 || defDL > 2.01 {
		t.Fatalf("expected default 2.0/2.0 QPS, got %.2f/%.2f", defAPI, defDL)
	}

	// 正值限幅与更新
	cli.SetRateLimits(0.1, 25.0)
	apiQPS, dlQPS := cli.RateLimits()
	if apiQPS < 0.49 || apiQPS > 0.51 || dlQPS < 9.99 || dlQPS > 10.01 {
		t.Fatalf("expected clamped [0.5, 10], got %.2f/%.2f", apiQPS, dlQPS)
	}

	// 单侧传入 0 恢复默认速率
	cli.SetRateLimits(4.0, 0)
	apiQPS, dlQPS = cli.RateLimits()
	if apiQPS < 3.99 || apiQPS > 4.01 || dlQPS < 1.99 || dlQPS > 2.01 {
		t.Fatalf("expected api=4.0 downurl=2.0(default), got %.2f/%.2f", apiQPS, dlQPS)
	}

	// 双侧传入 <= 0 全部恢复默认速率
	cli.SetRateLimits(0, -1)
	apiQPS, dlQPS = cli.RateLimits()
	if apiQPS < 1.99 || apiQPS > 2.01 || dlQPS < 1.99 || dlQPS > 2.01 {
		t.Fatalf("expected reset to default 2.0/2.0, got %.2f/%.2f", apiQPS, dlQPS)
	}
}
