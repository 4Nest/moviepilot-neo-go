package mediaserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestIssue611_EmbyAndJellyfinRefreshLibrary(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		embyCalls      []string
		embyRootCalls  atomic.Int32
		jfCalls        []string
		jfRootCalls    atomic.Int32
	)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		embyCalls = append(embyCalls, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Library/Refresh":
			embyRootCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/lib-123/Refresh":
			if r.URL.Query().Get("Recursive") != "true" {
				http.Error(w, "missing recursive", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/missing-lib/Refresh":
			http.Error(w, "library not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/broken-lib/Refresh":
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		jfCalls = append(jfCalls, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Library/Refresh":
			jfRootCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/Items/jf_lib-456/Refresh":
			if r.URL.Query().Get("Recursive") != "true" {
				http.Error(w, "missing recursive", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/Items/jf-missing/Refresh":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	embyCli := NewEmbyClient(ServerConfig{
		Name:    "emby-test",
		Host:    embySrv.URL,
		APIKey:  "demo-emby-key",
		Enabled: true,
	})
	jfCli := NewJellyfinClient(ServerConfig{
		Name:    "jf-test",
		Host:    jfSrv.URL,
		APIKey:  "demo-jf-key",
		Enabled: true,
	})

	// 1. 合法 library_id 命中库级刷新端点，不触发 RefreshRoot
	if err := embyCli.RefreshLibrary(ctx, "lib-123"); err != nil {
		t.Fatalf("Emby RefreshLibrary 合法 ID 应成功，实际报错: %v", err)
	}
	if err := jfCli.RefreshLibrary(ctx, "jf_lib-456"); err != nil {
		t.Fatalf("Jellyfin RefreshLibrary 合法 ID 应成功，实际报错: %v", err)
	}

	// 2. 目标库不存在或服务端 500 时透传错误，绝不降级为 RefreshRoot
	if err := embyCli.RefreshLibrary(ctx, "missing-lib"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Emby 不存在的库应透传 404 错误，实际: %v", err)
	}
	if err := embyCli.RefreshLibrary(ctx, "broken-lib"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("Emby 上游 500 应透传错误，实际: %v", err)
	}
	if err := jfCli.RefreshLibrary(ctx, "jf-missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Jellyfin 不存在的库应透传 404 错误，实际: %v", err)
	}

	// 3. 非法 library_id 必须拒绝，且不发起任何上游 HTTP 请求
	mu.Lock()
	embyBeforeInvalid := len(embyCalls)
	jfBeforeInvalid := len(jfCalls)
	mu.Unlock()

	invalidIDs := []string{
		"",
		"   ",
		".",
		"..",
		"../Library/Refresh",
		"123/456",
		`123\456`,
		"123?Recursive=false",
		"123#frag",
		"123\r\nX-Test: 1",
		"123\n",
		"123\x00",
		"123%2f456",
	}
	for _, bad := range invalidIDs {
		if err := embyCli.RefreshLibrary(ctx, bad); !errors.Is(err, ErrInvalidItemID) {
			t.Fatalf("Emby RefreshLibrary(%q) 应返回 ErrInvalidItemID，实际: %v", bad, err)
		}
		if err := jfCli.RefreshLibrary(ctx, bad); !errors.Is(err, ErrInvalidItemID) {
			t.Fatalf("Jellyfin RefreshLibrary(%q) 应返回 ErrInvalidItemID，实际: %v", bad, err)
		}
	}

	mu.Lock()
	embyAfterInvalid := len(embyCalls)
	jfAfterInvalid := len(jfCalls)
	mu.Unlock()
	if embyAfterInvalid != embyBeforeInvalid || jfAfterInvalid != jfBeforeInvalid {
		t.Fatalf("非法 library_id 不应发送任何上游请求: emby=%d->%d jf=%d->%d",
			embyBeforeInvalid, embyAfterInvalid, jfBeforeInvalid, jfAfterInvalid)
	}
	if embyRootCalls.Load() != 0 || jfRootCalls.Load() != 0 {
		t.Fatalf("库级刷新绝不应降级调用 RefreshRoot: embyRoot=%d jfRoot=%d",
			embyRootCalls.Load(), jfRootCalls.Load())
	}
}

func TestIssue611_PlexRefreshLibrary(t *testing.T) {
	ctx := context.Background()

	var (
		mu        sync.Mutex
		calls     []string
		rootCalls atomic.Int32
	)

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "demo-plex-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/all/refresh":
			rootCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/7/refresh":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/999/refresh":
			http.Error(w, "section not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	plexCli := NewPlexClient(ServerConfig{
		Name:    "plex-test",
		Host:    plexSrv.URL,
		APIKey:  "demo-plex-token",
		Enabled: true,
	})

	// 1. 合法 section key 触发单库刷新
	if err := plexCli.RefreshLibrary(ctx, "7"); err != nil {
		t.Fatalf("Plex RefreshLibrary(7) 应成功，实际报错: %v", err)
	}

	// 2. 不存在的 section 透传 404 错误，绝不降级全库刷新
	if err := plexCli.RefreshLibrary(ctx, "999"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Plex 不存在分区应透传 404 错误，实际: %v", err)
	}

	// 3. 拒绝 all（避免借单库接口误触发全库扫描）及各类路径/控制字符注入
	mu.Lock()
	beforeInvalid := len(calls)
	mu.Unlock()

	invalidIDs := []string{"all", "ALL", "../all", "1/2", `1\2`, "1?force=1", "1#frag", "1\r\n", "1\x00", ""}
	for _, bad := range invalidIDs {
		if err := plexCli.RefreshLibrary(ctx, bad); !errors.Is(err, ErrInvalidItemID) {
			t.Fatalf("Plex RefreshLibrary(%q) 应返回 ErrInvalidItemID，实际: %v", bad, err)
		}
	}

	mu.Lock()
	afterInvalid := len(calls)
	mu.Unlock()
	if afterInvalid != beforeInvalid {
		t.Fatalf("非法 section ID 不应发送任何上游请求: %d -> %d", beforeInvalid, afterInvalid)
	}
	if rootCalls.Load() != 0 {
		t.Fatalf("Plex RefreshLibrary 绝不应触发 /library/sections/all/refresh，实际=%d", rootCalls.Load())
	}
}

func TestIssue611_UgreenRefreshLibrary(t *testing.T) {
	ctx := context.Background()

	// 1. 非法 ID 直接拒绝（无需登录）
	ugCli := NewUgreenClient(ServerConfig{
		Name:    "ug-test",
		Host:    "http://127.0.0.1:9999",
		Enabled: true,
	})
	if err := ugCli.RefreshLibrary(ctx, "../bad"); !errors.Is(err, ErrInvalidItemID) {
		t.Fatalf("Ugreen RefreshLibrary 非法 ID 应返回 ErrInvalidItemID，实际: %v", err)
	}

	// 2. media_service 模式明确不支持按库刷新，绝不静默返回 nil
	ugCli.mu.Lock()
	ugCli.loggedIn = true
	ugCli.activeMode = UgreenModeMediaService
	ugCli.msToken = "demo-ms-token"
	ugCli.msUserID = "demo-uid"
	ugCli.mu.Unlock()

	err := ugCli.RefreshLibrary(ctx, "101")
	if err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("Ugreen media_service 模式 RefreshLibrary 应返回明确不支持错误，实际: %v", err)
	}

	// 3. internal 模式单库刷新成功（含空格 ID 不二次编码）及业务错误透传，且不触发全库枚举
	priv, pubPEM := generateTestRSAKeyPair(t)
	const wantUser = "demo-ug-user"
	const wantPass = "demo-ug-pass"
	const wantTok = "demo-ug-token"

	var (
		mu             sync.Mutex
		scannedLibIDs  []string
		mediaListCalls atomic.Int32
	)
	writeEncrypted := func(w http.ResponseWriter, aesKey string, payload any) {
		plain, _ := json.Marshal(payload)
		enc, encErr := UgreenAESGCMEncrypt(string(plain), aesKey)
		if encErr != nil {
			http.Error(w, encErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
	}

	ugSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ugreen/v1/verify/check":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "ok", "data": map[string]any{}})
			return
		case "/ugreen/v1/verify/login":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"msg":  "ok",
				"data": map[string]any{
					"token_id":     wantTok,
					"static_token": "static-" + wantTok,
					"is_ugk":       false,
					"public_key":   base64.StdEncoding.EncodeToString([]byte(pubPEM)),
				},
			})
			return
		}

		aesKey := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
		plainQ, decErr := UgreenAESGCMDecrypt(r.URL.Query().Get("encrypt_query"), aesKey)
		if decErr != nil {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		qVals, _ := url.ParseQuery(plainQ)

		switch r.URL.Path {
		case "/ugreen/v1/video/media_lib/scan":
			libID := qVals.Get("media_lib_set_id")
			mu.Lock()
			scannedLibIDs = append(scannedLibIDs, libID)
			mu.Unlock()
			if libID == "missing-lib" {
				writeEncrypted(w, aesKey, map[string]any{"code": 404, "msg": "library not found"})
				return
			}
			writeEncrypted(w, aesKey, map[string]any{"code": 200, "msg": "ok"})
		case "/ugreen/v1/video/homepage/media_list":
			mediaListCalls.Add(1)
			writeEncrypted(w, aesKey, map[string]any{"code": 200, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ugSrv.Close()

	internalCli := NewUgreenClient(ServerConfig{
		Name:     "ug-internal",
		Host:     ugSrv.URL,
		Username: wantUser,
		Password: wantPass,
		Mode:     UgreenModeInternal,
		Enabled:  true,
	})

	if err := internalCli.RefreshLibrary(ctx, "101"); err != nil {
		t.Fatalf("Ugreen internal RefreshLibrary(101) 应成功，实际报错: %v", err)
	}
	if err := internalCli.RefreshLibrary(ctx, " lib 101 "); err != nil {
		t.Fatalf("Ugreen internal RefreshLibrary(lib 101) 应成功且无双重编码，实际报错: %v", err)
	}
	if err := internalCli.RefreshLibrary(ctx, "missing-lib"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Ugreen internal 不存在的库应透传业务错误，实际: %v", err)
	}

	mu.Lock()
	gotIDs := append([]string(nil), scannedLibIDs...)
	mu.Unlock()
	if len(gotIDs) != 3 || gotIDs[0] != "101" || gotIDs[1] != "lib 101" || gotIDs[2] != "missing-lib" {
		t.Fatalf("Ugreen internal 扫描 ID 序列异常（期望原值无双重编码）: got=%v", gotIDs)
	}
	if mediaListCalls.Load() != 0 {
		t.Fatalf("Ugreen RefreshLibrary 不应触发全库列表枚举，实际=%d", mediaListCalls.Load())
	}
}
