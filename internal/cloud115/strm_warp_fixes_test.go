package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestR4_01_ConcurrentForceRefreshSingleRotationNoCascade 验证 R4-01：
// 多协程携带同一失效 access_token 并发遭遇 HTTP 401 / 业务码 40140125（含先后错峰到达场景），
// 全局仅触发 1 次 /open/refreshToken，绝不重放旧 refresh_token 或级联重刷。
func TestR4_01_ConcurrentForceRefreshSingleRotationNoCascade(t *testing.T) {
	var (
		refreshCalls atomic.Int32
		usedRTsMu    sync.Mutex
		usedRTs      []string
		refreshGate  = make(chan struct{})
		firstInRef   = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/refreshToken":
			_ = r.ParseForm()
			rt := r.FormValue("refresh_token")
			usedRTsMu.Lock()
			usedRTs = append(usedRTs, rt)
			usedRTsMu.Unlock()
			n := refreshCalls.Add(1)
			if n == 1 {
				select {
				case firstInRef <- struct{}{}:
				default:
				}
				<-refreshGate
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"access_token":  fmt.Sprintf("new_at_%d", n),
					"refresh_token": fmt.Sprintf("new_rt_%d", n),
					"expires_in":    7200,
				},
			})
		case "/open/ufile/files":
			auth := r.Header.Get("Authorization")
			if auth == "Bearer stale_at" {
				// 交替返回 HTTP 401 与业务码 40140125
				if r.URL.Query().Get("cid") == "1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    40140125,
					"message": "access_token 无效",
				})
				return
			}
			if auth != "Bearer new_at_1" {
				t.Errorf("刷新后应统一使用首次轮换的 new_at_1，实际收到 %q", auth)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": []map[string]any{
					{"fid": "101", "fn": "Movie.mkv", "fc": "1", "pc": "pc1", "fs": 1024},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		PassportBaseURL: srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          100,
		DownURLQPS:      100,
		OpenAPI: OpenAPICredential{
			AccessToken:  "stale_at",
			RefreshToken: "init_rt",
			ExpiresIn:    7200,
			RefreshTime:  time.Now().Unix(),
		},
	})
	defer cli.Close()

	ctx := context.Background()
	// 先记录初始 token 与版本号，用于模拟“刷新完成后才迟到触发 forceRefresh”的并发协程
	staleTok, staleGen, err := cli.ensureOpenAPITokenWithFailed(ctx, false, "", 0)
	if err != nil || staleTok != "stale_at" {
		t.Fatalf("初始获取 token 失败: tok=%q err=%v", staleTok, err)
	}

	// 1. 第一批 6 协程并发请求，同时命中 401 与 40140125 并折叠进 singleflight
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("%d", idx+1)
			_, errs[idx] = cli.listDirLimitedUncached(ctx, domain.QoSP1Transfer, cid, "/", 10)
		}(i)
	}

	select {
	case <-firstInRef:
	case <-time.After(3 * time.Second):
		t.Fatal("等待首次 refreshToken 请求超时")
	}
	// 短暂等待其余并发协程进入 singleflight 排队
	time.Sleep(40 * time.Millisecond)
	close(refreshGate)
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("并发协程[%d]刷新重试失败: %v", i, e)
		}
	}

	// 2. 模拟迟到协程在轮换完成后才携带旧 stale_at/staleGen 调用 forceRefresh：必须直接复用 new_at_1，0 次重刷
	for i := 0; i < 4; i++ {
		gotTok, gotGen, ferr := cli.ensureOpenAPITokenWithFailed(ctx, true, staleTok, staleGen)
		if ferr != nil {
			t.Fatalf("迟到 forceRefresh[%d] 失败: %v", i, ferr)
		}
		if gotTok != "new_at_1" || gotGen <= staleGen {
			t.Fatalf("迟到 forceRefresh[%d] 应复用 new_at_1 且版本号递增，实际 tok=%q gen=%d", i, gotTok, gotGen)
		}
	}

	if got := refreshCalls.Load(); got != 1 {
		usedRTsMu.Lock()
		rts := append([]string(nil), usedRTs...)
		usedRTsMu.Unlock()
		t.Fatalf("并发与迟到 forceRefresh 应全局仅触发 1 次 /open/refreshToken，实际=%d rts=%v", got, rts)
	}
}

// TestR4_02_PriorityCookieOnlyNoOpenAPILeakAndCookieRateLimitCooldown 验证 R4-02：
// 1. PriorityCookieOnly 下无健康 Cookie（冷却或过期）时，GetItemStrict/ListDir/CreateFolder/CopyFiles/deleteTempDirAuto 绝不穿透 OpenAPI；
// 2. PriorityCookieOnly 下有健康 Cookie 时，CopyFiles 与 deleteTempDirAuto 直接走 Cookie 而不触碰 OpenAPI；
// 3. fetchCookieDirPage 遇 HTTP 401 标记 Cookie 认证过期，listDirCookieUncached 遇业务限流码触发冷却并返回 ErrCloudGuardTripped。
func TestR4_02_PriorityCookieOnlyNoOpenAPILeakAndCookieRateLimitCooldown(t *testing.T) {
	var (
		openAPICalls atomic.Int32
		cookieCopies atomic.Int32
		cookieDels   atomic.Int32
		filesMode    atomic.Int32 // 0=正常, 1=401, 2=业务限流码 40101012
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/open/") {
			openAPICalls.Add(1)
			http.Error(w, "OpenAPI must never be called under PriorityCookieOnly", http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/files/copy":
			cookieCopies.Add(1)
			_, _ = w.Write([]byte(`{"state":true}`))
		case "/rb/delete":
			cookieDels.Add(1)
			_, _ = w.Write([]byte(`{"state":true}`))
		case "/files":
			switch filesMode.Load() {
			case 1:
				w.WriteHeader(http.StatusUnauthorized)
				return
			case 2:
				_, _ = w.Write([]byte(`{"state":false,"errNo":40101012,"error":"已达到当前访问上限"}`))
				return
			default:
				_, _ = w.Write([]byte(`{"state":true,"data":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityCookieOnly,
		APIQPS:          100,
		DownURLQPS:      100,
		GuardCooldown:   5 * time.Minute,
		OpenAPI: OpenAPICredential{
			AccessToken: "valid_openapi_token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		Cookies: []CookieCredential{
			{ID: "ck-1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
	})
	defer cli.Close()

	ctx := context.Background()

	// 1. Cookie 健康时：CopyFiles 与 deleteTempDirAuto 直接走 Cookie，OpenAPI 零调用
	if err := cli.CopyFiles(ctx, []string{"f1"}, "dest1", domain.QoSP0Realtime); err != nil {
		t.Fatalf("PriorityCookieOnly CopyFiles 失败: %v", err)
	}
	if err := cli.deleteTempDirAuto(ctx, "dir1"); err != nil {
		t.Fatalf("PriorityCookieOnly deleteTempDirAuto 失败: %v", err)
	}
	if cookieCopies.Load() != 1 || cookieDels.Load() != 1 || openAPICalls.Load() != 0 {
		t.Fatalf("应仅走 Cookie 通道且 OpenAPI=0，实际 copy=%d del=%d open=%d",
			cookieCopies.Load(), cookieDels.Load(), openAPICalls.Load())
	}

	// 2. listDirCookieUncached 遇限流码 40101012：触发通道冷却并返回 ErrCloudGuardTripped
	filesMode.Store(2)
	_, err := cli.ListDir(ctx, domain.QoSP1Transfer, "0", "/")
	if !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 列目录遇限流码应返回 ErrCloudGuardTripped，实际 err=%v", err)
	}
	if cli.HasHealthyCookieChannel() {
		t.Fatal("触发 Cookie 限流码冷却后 HasHealthyCookieChannel 应为 false")
	}

	// 3. Cookie 冷却期间：GetItemStrict / ListDir / CreateFolder / CopyFiles / deleteTempDirAuto 严禁穿透 OpenAPI
	if _, err := cli.GetItemStrict(ctx, "/Movies"); !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 冷却期 GetItemStrict 应返回 ErrCloudGuardTripped，实际=%v", err)
	}
	if _, err := cli.ListDir(ctx, domain.QoSP1Transfer, "0", "/"); !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 冷却期 ListDir 应返回 ErrCloudGuardTripped，实际=%v", err)
	}
	if _, err := cli.CreateFolder(ctx, "0", "/", "TempStream"); !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 冷却期 CreateFolder 应返回 ErrCloudGuardTripped，实际=%v", err)
	}
	if err := cli.CopyFiles(ctx, []string{"f1"}, "dest1", domain.QoSP0Realtime); !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 冷却期 CopyFiles 应返回 ErrCloudGuardTripped，实际=%v", err)
	}
	if err := cli.deleteTempDirAuto(ctx, "dir1"); !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("Cookie 冷却期 deleteTempDirAuto 应返回 ErrCloudGuardTripped，实际=%v", err)
	}

	// 4. 恢复通道冷却后测试 fetchCookieDirPage HTTP 401：必须调用 RecordCookieAuthExpired 并返回 ErrCookieAuthExpired
	cli.qos.ResetGuard()
	filesMode.Store(1)
	if _, err := cli.ListDir(ctx, domain.QoSP1Transfer, "0", "/"); !errors.Is(err, ErrCookieAuthExpired) {
		t.Fatalf("Cookie 列目录 HTTP 401 应返回 ErrCookieAuthExpired，实际=%v", err)
	}
	if !cli.IsCookieAuthExpired() {
		t.Fatal("Cookie HTTP 401 后 IsCookieAuthExpired 应为 true")
	}
	// Cookie 认证过期后，PriorityCookieOnly 下再次 GetItemStrict / ListDir 应直接返回 ErrCookieAuthExpired 且不穿透 OpenAPI
	if _, err := cli.GetItemStrict(ctx, "/Movies"); !errors.Is(err, ErrCookieAuthExpired) {
		t.Fatalf("Cookie 过期后 GetItemStrict 应返回 ErrCookieAuthExpired，实际=%v", err)
	}
	if openAPICalls.Load() != 0 {
		t.Fatalf("PriorityCookieOnly 全程严禁调用 OpenAPI，实际调用次数=%d", openAPICalls.Load())
	}
}

// TestR4_04_ToFileItemParentCIDAndRenameCacheInvalidation 验证 R4-04 (Part B)：
// 1. folderInfoData.toFileItem 从 paths 倒序提取有效祖先节点填充 ParentCID；
// 2. Rename 命中已缓存目录时清除目录及其子前缀，未直接命中缓存目录时保守清空 folderCache 避免子目录命中陈旧路径。
func TestR4_04_ToFileItemParentCIDAndRenameCacheInvalidation(t *testing.T) {
	// 1. 验证 folderInfoData.toFileItem ParentCID 提取（含末尾意外包含自身 ID 的边界）
	rawJSON := `{
		"file_id": "300",
		"file_name": "Season 1",
		"file_category": "0",
		"paths": [
			{"file_id": "0", "file_name": "根目录"},
			{"file_id": "100", "file_name": "TV"},
			{"file_id": "200", "file_name": "ShowA"},
			{"file_id": "300", "file_name": "Season 1"}
		]
	}`
	var info folderInfoData
	if err := json.Unmarshal([]byte(rawJSON), &info); err != nil {
		t.Fatalf("解析 folderInfoData 失败: %v", err)
	}
	item := info.toFileItem("u115", "/TV/ShowA/Season 1", 0)
	if item.ParentCID != "200" {
		t.Fatalf("toFileItem 期望 ParentCID=200，实际=%q", item.ParentCID)
	}

	// 2. 验证 Rename 缓存清理行为
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/ufile/update" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":true,"code":0}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          100,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	defer cli.Close()
	ctx := context.Background()

	// 2a. 父目录本身在缓存中：重命名父目录应清理自身及全部子目录，保留兄弟分支
	cli.putCachedFolder(&FileItem{FileID: "100", ParentCID: "0", Name: "Movies", Path: "/Movies/", IsDir: true})
	cli.putCachedFolder(&FileItem{FileID: "101", ParentCID: "100", Name: "Action", Path: "/Movies/Action/", IsDir: true})
	cli.putCachedFolder(&FileItem{FileID: "102", ParentCID: "101", Name: "2024", Path: "/Movies/Action/2024/", IsDir: true})
	cli.putCachedFolder(&FileItem{FileID: "200", ParentCID: "0", Name: "TV", Path: "/TV/", IsDir: true})

	if err := cli.Rename(ctx, "100", "Films"); err != nil {
		t.Fatalf("Rename 失败: %v", err)
	}
	if _, ok := cli.getCachedFolder("/Movies"); ok {
		t.Fatal("Rename 后 /Movies 不应继续命中 folderCache")
	}
	if _, ok := cli.getCachedFolder("/Movies/Action"); ok {
		t.Fatal("Rename 后子目录 /Movies/Action 不应继续命中 folderCache")
	}
	if _, ok := cli.getCachedFolder("/Movies/Action/2024"); ok {
		t.Fatal("Rename 后深层子目录 /Movies/Action/2024 不应继续命中 folderCache")
	}
	if _, ok := cli.getCachedFolder("/TV"); !ok {
		t.Fatal("Rename /Movies 不应误清无关兄弟目录 /TV")
	}

	// 2b. 父目录不在缓存中，仅深层子目录在缓存中：重命名未命中的父目录 ID 应保守清空 folderCache，杜绝陈旧子目录残留
	cli.putCachedFolder(&FileItem{FileID: "302", ParentCID: "301", Name: "Deep", Path: "/ParentUnCached/Mid/Deep/", IsDir: true})
	if err := cli.Rename(ctx, "300", "ParentRenamed"); err != nil {
		t.Fatalf("Rename 未缓存目录失败: %v", err)
	}
	if _, ok := cli.getCachedFolder("/ParentUnCached/Mid/Deep"); ok {
		t.Fatal("Rename 未缓存祖先目录后必须保守清空陈旧子目录缓存")
	}
}

// TestWARP_02_MultiPlaybackCreateFolderCookieOnlyAndOpenAPICooling 验证 WARP-02：
// 纯 Cookie 通道与 OpenAPI 冷却期下，CreateFolder/EnsureFolder 与 MultiPlayback 分身复制全链路完整可用。
func TestWARP_02_MultiPlaybackCreateFolderCookieOnlyAndOpenAPICooling(t *testing.T) {
	var (
		openAPICalls atomic.Int32
		cookieAdds   atomic.Int32
		cookieCopies atomic.Int32
		cookieDels   atomic.Int32
		mu           sync.Mutex
		tempExists   bool
		subSeq       int
		subDirs      = map[string]string{} // subCID -> copyPickCode
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/open/") {
			openAPICalls.Add(1)
			http.Error(w, "OpenAPI should not be invoked", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/files/getid":
			p := r.URL.Query().Get("path")
			mu.Lock()
			exists := tempExists
			mu.Unlock()
			if p == "/TempStream" && exists {
				_, _ = w.Write([]byte(`{"state":true,"id":"9000"}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":false,"id":"0"}`))
		case "/files/add":
			_ = r.ParseForm()
			cname := r.FormValue("cname")
			cookieAdds.Add(1)
			if cname == "TempStream" {
				mu.Lock()
				tempExists = true
				mu.Unlock()
				_, _ = w.Write([]byte(`{"state":true,"cid":"9000","cname":"TempStream"}`))
				return
			}
			if cname == "ExistingConflict" {
				_, _ = w.Write([]byte(`{"state":false,"errno":20004,"error":"该目录名称已存在"}`))
				return
			}
			mu.Lock()
			subSeq++
			cid := fmt.Sprintf("920%d", subSeq)
			subDirs[cid] = fmt.Sprintf("ck_copy_pc_%d", subSeq)
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"state":true,"cid":%q,"cname":%q}`, cid, cname)
		case "/files/copy":
			cookieCopies.Add(1)
			_, _ = w.Write([]byte(`{"state":true}`))
		case "/files":
			cid := r.URL.Query().Get("cid")
			mu.Lock()
			pc := subDirs[cid]
			mu.Unlock()
			if pc != "" {
				_, _ = fmt.Fprintf(w, `{"state":true,"data":[{"fid":"8801","cid":%q,"n":"Movie.mkv","s":4096,"pc":%q,"ico":"mkv"}]}`, cid, pc)
				return
			}
			_, _ = w.Write([]byte(`{"state":true,"data":[]}`))
		case "/files/download":
			pc := r.URL.Query().Get("pickcode")
			exp := time.Now().Add(1 * time.Hour).Unix()
			_, _ = fmt.Fprintf(w, `{"state":true,"file_name":"Movie.mkv","file_size":4096,"file_url":"https://cdn.115.example/%s?t=%d"}`, pc, exp)
		case "/rb/delete":
			cookieDels.Add(1)
			_, _ = w.Write([]byte(`{"state":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 场景 A：纯 Cookie 通道（无 OpenAPI）完整跑通 MultiPlayback 建目录 + 复制 + 签发分身直链 + 清理
	cliPureCookie := NewClient(Config{
		StorageSlug:          "u115",
		WebAPIBaseURL:        srv.URL,
		ChromeDownURLBaseURL: srv.URL,
		ChannelPriority:      PriorityCookieOnly,
		APIQPS:               100,
		DownURLQPS:           100,
		Cookies: []CookieCredential{
			{ID: "ck-1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 0,
			SessionTTL:     10 * time.Minute,
			ImmediateDelay: 80 * time.Millisecond,
		},
	})
	defer cliPureCookie.Close()

	ctx := context.Background()
	linkA, err := cliPureCookie.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "10.0.0.1",
		DeviceID:     "dev-A",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil || linkA.MultiPlaybackCopy {
		t.Fatalf("纯 Cookie 端 A 应走原直链: link=%+v err=%v", linkA, err)
	}
	linkB, err := cliPureCookie.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "10.0.0.2",
		DeviceID:     "dev-B",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil {
		t.Fatalf("纯 Cookie 端 B 播放失败: %v", err)
	}
	if !linkB.MultiPlaybackCopy || !strings.Contains(linkB.URL, "/ck_copy_pc_1?") {
		t.Fatalf("纯 Cookie 端 B 应成功创建分身副本并返回独立直链，实际=%+v", linkB)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && cookieDels.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if cookieAdds.Load() < 2 || cookieCopies.Load() != 1 || cookieDels.Load() != 1 {
		t.Fatalf("纯 Cookie MultiPlayback 调用统计异常: adds=%d copies=%d dels=%d",
			cookieAdds.Load(), cookieCopies.Load(), cookieDels.Load())
	}

	// 场景 B：双通道模式下 OpenAPI 处于冷却期，CreateFolder / EnsureFolder 自动走 Cookie 建目录，零触碰 OpenAPI
	cliCooling := NewClient(Config{
		StorageSlug:          "u115",
		OpenAPIBaseURL:       srv.URL,
		WebAPIBaseURL:        srv.URL,
		ChromeDownURLBaseURL: srv.URL,
		ChannelPriority:      PriorityOpenAPIFirst,
		APIQPS:               100,
		DownURLQPS:           100,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		Cookies: []CookieCredential{
			{ID: "ck-1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
	})
	defer cliCooling.Close()
	cliCooling.qos.CoolChannel("openapi", 5*time.Minute)

	dir, err := cliCooling.CreateFolder(ctx, "9000", "/TempStream", "mp-cooltest")
	if err != nil || dir == nil || !dir.IsDir || dir.FileID == "" {
		t.Fatalf("OpenAPI 冷却期 CreateFolder 回退 Cookie 失败: dir=%+v err=%v", dir, err)
	}
	if openAPICalls.Load() != 0 {
		t.Fatalf("OpenAPI 冷却期回退 Cookie 建目录不应调用 OpenAPI，实际=%d", openAPICalls.Load())
	}
}

// TestWARP_06_MultiPlaybackSameDeviceIDIPChangeNoSelfCopy 验证 WARP-06 (115 侧)：
// 同 DeviceID 切网/双栈换 IP 复用同一主身份键，绝不触发自我分身复制；
// 同 IP 不同 DeviceID 仍正确识别为两台设备触发分身复制；DeviceID 为空时退回 IP|UA。
func TestWARP_06_MultiPlaybackSameDeviceIDIPChangeNoSelfCopy(t *testing.T) {
	// 1. 单元测试 buildPlaybackClientKey
	k1 := buildPlaybackClientKey("192.168.1.50", "iphone-16", "Infuse/8.0")
	k2 := buildPlaybackClientKey("2409:8a00::1234", "iphone-16", "Infuse/8.0")
	if k1 != k2 || k1 != "dev:iphone-16|Infuse/8.0" {
		t.Fatalf("同 DeviceID 换 IP 应生成相同客户端键，实际 k1=%q k2=%q", k1, k2)
	}
	kNoDev1 := buildPlaybackClientKey("10.0.0.1", "", "VLC/3.0")
	kNoDev2 := buildPlaybackClientKey("10.0.0.2", "", "VLC/3.0")
	if kNoDev1 == kNoDev2 || kNoDev1 != "10.0.0.1|VLC/3.0" {
		t.Fatalf("空 DeviceID 应退回 IP|UA，实际 k1=%q k2=%q", kNoDev1, kNoDev2)
	}

	// 2. 端到端 MultiPlayback 验证
	var copyCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"9000","file_name":"TempStream","file_category":"0"}}`))
		case "/open/folder/add":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"9101"}}`))
		case "/open/ufile/copy":
			copyCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":true,"code":0}`))
		case "/open/ufile/files":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[{"fid":"2001","fc":"1","fn":"Movie.mkv","pc":"copy_pc_1","fs":1024}]}`))
		case "/open/ufile/downurl":
			_ = r.ParseForm()
			pc := r.FormValue("pick_code")
			exp := time.Now().Add(1 * time.Hour).Unix()
			_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":{"f1":{"file_name":"Movie.mkv","file_size":1024,"pick_code":%q,"url":{"url":"https://cdn.115.example/%s?t=%d"}}}}`, pc, pc, exp)
		case "/open/ufile/delete":
			_, _ = w.Write([]byte(`{"state":true,"code":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          100,
		DownURLQPS:      100,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 0,
			SessionTTL:     10 * time.Minute,
			ImmediateDelay: 5 * time.Second,
		},
	})
	defer cli.Close()
	ctx := context.Background()

	// 同设备 Wi-Fi -> 5G/IPv6 切网：零分身复制
	linkWifi, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "192.168.1.50",
		DeviceID:     "iphone-16",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil || linkWifi.MultiPlaybackCopy {
		t.Fatalf("Wi-Fi 首次播放失败: link=%+v err=%v", linkWifi, err)
	}
	link5G, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "2409:8a00::1234",
		DeviceID:     "iphone-16",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil || link5G.MultiPlaybackCopy || copyCalls.Load() != 0 {
		t.Fatalf("同 DeviceID 切网换 IP 不得触发自我分身复制: link=%+v err=%v copyCalls=%d", link5G, err, copyCalls.Load())
	}

	// 同 NAT IP 下另一台设备（不同 DeviceID）：必须正确触发独立分身复制
	linkOtherDev, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "192.168.1.50",
		DeviceID:     "ipad-pro",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil || !linkOtherDev.MultiPlaybackCopy || copyCalls.Load() != 1 {
		t.Fatalf("同 IP 不同 DeviceID 应触发独立分身复制: link=%+v err=%v copyCalls=%d", linkOtherDev, err, copyCalls.Load())
	}
}

// TestSTRM_04_LifeEventExpandImportedDirSubtree 验证 STRM-04 (115 侧)：
// LifeEvent 收到落入 WatchRoots 的转存(14)/复制目录(18)/非监控移入(6)目录事件且本地无缓存子文件时，
// 自动展开子树（含嵌套子目录）写入缓存并将子文件以 TreeChangeAdd 追加到 res.Changes；
// 对监控内已有缓存子文件的移动、WatchRoots 外部目录、以及批内已删除目录均不发起多余展开。
func TestSTRM_04_LifeEventExpandImportedDirSubtree(t *testing.T) {
	now := time.Now().Unix()
	var (
		listedMu   sync.Mutex
		listedCIDs []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/behavior/detail":
			// /behavior/detail 按 update_time 倒序返回
			resp := map[string]any{
				"state": true,
				"data": map[string]any{
					"count":     7,
					"next_page": false,
					"list": []map[string]any{
						// 7. 批内删除刚刚转存的 dir_del（最晚发生）
						{"id": "ev7", "type": lifeTypeDeleteFile, "file_id": "dir_del", "parent_id": "10", "file_name": "DeletedShow", "file_category": 0, "update_time": now - 1},
						// 6. 转存后马上被删的目录
						{"id": "ev6", "type": lifeTypeReceiveFiles, "file_id": "dir_del", "parent_id": "10", "file_name": "DeletedShow", "file_category": 0, "update_time": now - 2},
						// 5. 落在 WatchRoots 之外的转存目录
						{"id": "ev5", "type": lifeTypeReceiveFiles, "file_id": "dir_outside", "parent_id": "99", "file_name": "BackupDir", "file_category": 0, "update_time": now - 3},
						// 4. 监控内已有缓存子文件的目录移动（不重复展开）
						{"id": "ev4", "type": lifeTypeMoveFile, "file_id": "dir_cached", "parent_id": "10", "file_name": "AlreadyCached", "file_category": 0, "update_time": now - 4},
						// 3. 从非监控目录移入 /media/ 的目录（本地无缓存子文件，应展开）
						{"id": "ev3", "type": lifeTypeMoveFile, "file_id": "dir_move", "parent_id": "10", "file_name": "MovedFilm", "file_category": 0, "update_time": now - 5},
						// 2. 复制目录到 /media/（应展开）
						{"id": "ev2", "type": lifeTypeCopyFolder, "file_id": "dir_copy", "parent_id": "10", "file_name": "CopiedFilm", "file_category": 0, "update_time": now - 6},
						// 1. 转存嵌套剧集目录到 /media/（应递归展开 ShowA -> Season 1 -> S01E01.mkv）
						{"id": "ev1", "type": lifeTypeReceiveFiles, "file_id": "dir_recv", "parent_id": "10", "file_name": "ShowA", "file_category": 0, "update_time": now - 7},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/files":
			cid := r.URL.Query().Get("cid")
			listedMu.Lock()
			listedCIDs = append(listedCIDs, cid)
			listedMu.Unlock()
			switch cid {
			case "dir_recv":
				_, _ = w.Write([]byte(`{"state":true,"data":[{"cid":"dir_s1","pid":"dir_recv","n":"Season 1","te":1700000100}]}`))
			case "dir_s1":
				_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"f_s01e01","cid":"dir_s1","n":"S01E01.mkv","s":2048,"pc":"pc_e01","ico":"mkv","te":1700000101}]}`))
			case "dir_copy":
				_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"f_copy1","cid":"dir_copy","n":"CopiedFilm.mkv","s":4096,"pc":"pc_cp1","ico":"mkv","te":1700000102}]}`))
			case "dir_move":
				_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"f_move1","cid":"dir_move","n":"MovedFilm.mkv","s":8192,"pc":"pc_mv1","ico":"mkv","te":1700000103}]}`))
			default:
				_, _ = w.Write([]byte(`{"state":true,"data":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	ctx := context.Background()
	// 预置目录树节点：/media (cid=10)、/other (cid=99)、以及已在监控内缓存有子文件的 /media/Inbox/AlreadyCached (dir_cached)
	for _, n := range []CloudTreeNode{
		{StorageSlug: "u115", RemoteFileID: "10", ParentCID: "0", CloudPath: "/media/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "11", ParentCID: "10", CloudPath: "/media/Inbox/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "99", ParentCID: "0", CloudPath: "/other/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "dir_cached", ParentCID: "11", CloudPath: "/media/Inbox/AlreadyCached/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "f_cached_1", ParentCID: "dir_cached", PickCode: "pc_old", CloudPath: "/media/Inbox/AlreadyCached/Exist.mkv", FileSize: 512, IsDir: false},
	} {
		if err := store.UpsertNode(ctx, n); err != nil {
			t.Fatalf("预置节点失败: %v", err)
		}
	}
	if err := store.SetCursor(ctx, "u115", now-100); err != nil {
		t.Fatalf("设置初始游标失败: %v", err)
	}

	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityCookieOnly,
		APIQPS:          100,
		TreeStore:       store,
		Cookies: []CookieCredential{
			{ID: "ck-1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, []WatchRoot{{CID: "10", CloudPath: "/media/"}})
	res, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("SyncIncremental 失败: %v", err)
	}
	if res.Mode != "life_event" {
		t.Fatalf("期望 mode=life_event，实际=%q", res.Mode)
	}

	// 1. 验证三个新迁入目录的子文件均以 TreeChangeAdd 出现在 res.Changes 中
	addedFiles := map[string]TreeChangeEvent{}
	for _, ev := range res.Changes {
		if ev.Kind == TreeChangeAdd && !ev.IsDir {
			addedFiles[ev.RemoteFileID] = ev
		}
	}
	wantFiles := map[string]string{
		"f_s01e01": "/media/ShowA/Season 1/S01E01.mkv",
		"f_copy1":  "/media/CopiedFilm/CopiedFilm.mkv",
		"f_move1":  "/media/MovedFilm/MovedFilm.mkv",
	}
	for fid, wantPath := range wantFiles {
		ev, ok := addedFiles[fid]
		if !ok {
			t.Fatalf("缺少展开后的子文件 TreeChangeAdd 事件: fid=%s, actual=%+v", fid, res.Changes)
		}
		if ev.CloudPath != wantPath {
			t.Fatalf("子文件 %s 路径不符: got=%q want=%q", fid, ev.CloudPath, wantPath)
		}
		// 同时校验已落盘进 treeStore
		node, gerr := store.GetByFileID(ctx, "u115", fid)
		if gerr != nil || node == nil || node.CloudPath != wantPath {
			t.Fatalf("子文件 %s 未正确写入缓存树: node=%+v err=%v", fid, node, gerr)
		}
	}

	// 2. 验证不应对 dir_cached / dir_outside / dir_del 发起多余 ListDir 展开
	listedMu.Lock()
	gotListed := append([]string(nil), listedCIDs...)
	listedMu.Unlock()
	for _, cid := range gotListed {
		if cid == "dir_cached" || cid == "dir_outside" || cid == "dir_del" {
			t.Fatalf("不应展开目录 %s，实际展开列表=%v", cid, gotListed)
		}
	}
}
