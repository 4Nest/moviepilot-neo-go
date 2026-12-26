package pluginhost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue364_FetchCatalogForceRefreshHeadersAndCacheUpdate(t *testing.T) {
	ctx := context.Background()
	platKey := runtime.GOOS + "/" + runtime.GOARCH

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(pub)

	makeOfficialPayload := func(ver, sha, updatedAt string) ([]byte, []byte) {
		idx := pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Name:          "Official Test Registry",
			UpdatedAt:     updatedAt,
			Plugins: []pluginsdk.RegistryPlugin{
				{
					ID:         "OfficialDemo",
					Name:       "官方演示插件",
					Version:    ver,
					APIVersion: pluginsdk.CurrentAPIVersion,
					Runtime:    pluginsdk.RuntimeBinary,
					Artifacts: map[string]pluginsdk.RegistryArtifact{
						platKey: {URL: "https://example.invalid/official-" + ver + ".tar.gz", SHA256: sha},
					},
				},
			},
		}
		raw, mErr := json.Marshal(idx)
		if mErr != nil {
			t.Fatal(mErr)
		}
		sig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)) + "\n")
		return raw, sig
	}

	makeCustomPayload := func(ver, sha string) []byte {
		idx := pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Name:          "Community Test Registry",
			UpdatedAt:     "2026-12-26T00:00:00Z",
			Plugins: []pluginsdk.RegistryPlugin{
				{
					ID:         "CustomDemo",
					Name:       "自定义演示插件",
					Version:    ver,
					APIVersion: pluginsdk.CurrentAPIVersion,
					Runtime:    pluginsdk.RuntimeBinary,
					Artifacts: map[string]pluginsdk.RegistryArtifact{
						platKey: {URL: "https://example.invalid/custom-" + ver + ".tar.gz", SHA256: sha},
					},
				},
			},
		}
		raw, mErr := json.Marshal(idx)
		if mErr != nil {
			t.Fatal(mErr)
		}
		return raw
	}

	shaOld := strings.Repeat("1", 64)
	shaNew := strings.Repeat("2", 64)
	offOldJSON, offOldSig := makeOfficialPayload("1.0.2", shaOld, "2026-12-25T10:00:00Z")
	offNewJSON, offNewSig := makeOfficialPayload("1.0.3", shaNew, "2026-12-26T10:00:00Z")
	custOldJSON := makeCustomPayload("1.0.2", shaOld)
	custNewJSON := makeCustomPayload("1.0.3", shaNew)

	type reqHeaderLog struct {
		path         string
		cacheControl string
		pragma       string
	}

	var (
		mu             sync.Mutex
		upstreamNew    atomic.Bool
		offline        atomic.Bool
		offEdgeFresh   bool
		custEdgeFresh  bool
		recordedHeader []reqHeaderLog
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		cc := r.Header.Get("Cache-Control")
		pragma := r.Header.Get("Pragma")
		bypass := strings.Contains(strings.ToLower(cc), "no-cache") && strings.Contains(strings.ToLower(pragma), "no-cache")

		mu.Lock()
		recordedHeader = append(recordedHeader, reqHeaderLog{
			path:         r.URL.Path,
			cacheControl: cc,
			pragma:       pragma,
		})
		if upstreamNew.Load() && bypass {
			switch r.URL.Path {
			case "/official/registry.json", "/official/registry.json.sig":
				offEdgeFresh = true
			case "/custom/registry.json":
				custEdgeFresh = true
			}
		}
		useOffNew := offEdgeFresh
		useCustNew := custEdgeFresh
		mu.Unlock()

		switch r.URL.Path {
		case "/official/registry.json":
			w.Header().Set("Content-Type", "application/json")
			if useOffNew {
				_, _ = w.Write(offNewJSON)
			} else {
				_, _ = w.Write(offOldJSON)
			}
		case "/official/registry.json.sig":
			if useOffNew {
				_, _ = w.Write(offNewSig)
			} else {
				_, _ = w.Write(offOldSig)
			}
		case "/custom/registry.json":
			w.Header().Set("Content-Type", "application/json")
			if useCustNew {
				_, _ = w.Write(custNewJSON)
			} else {
				_, _ = w.Write(custOldJSON)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		OfficialRegistryURL:       srv.URL + "/official/registry.json",
		OfficialPublicKey:         pubHex,
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "custom-demo",
		Name:    "自定义演示源",
		URL:     srv.URL + "/custom/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry failed: %v", err)
	}

	findPlugin := func(cat *CatalogResponse, id string) (CatalogPluginItem, bool) {
		for _, p := range cat.Plugins {
			if p.ID == id {
				return p, true
			}
		}
		return CatalogPluginItem{}, false
	}

	// 1. 首次普通拉取：建立初始缓存（上游版本 v1.0.2）
	catInit, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("initial FetchCatalog failed: %v", err)
	}
	if p, ok := findPlugin(catInit, "CustomDemo"); !ok || p.Version != "1.0.2" || p.Artifacts[platKey].SHA256 != shaOld {
		t.Fatalf("expected initial CustomDemo v1.0.2/%s, got %+v", shaOld, p)
	}

	// 2. 上游发布 v1.0.3，但普通请求不带 ForceRefresh：不发送防缓存头，保持原有缓存行为
	upstreamNew.Store(true)
	mu.Lock()
	recordedHeader = nil
	mu.Unlock()

	catCached, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("non-refresh FetchCatalog failed: %v", err)
	}
	if p, ok := findPlugin(catCached, "CustomDemo"); !ok || p.Version != "1.0.2" || p.Artifacts[platKey].SHA256 != shaOld {
		t.Fatalf("expected cached CustomDemo v1.0.2 before refresh, got %+v", p)
	}
	mu.Lock()
	for _, h := range recordedHeader {
		if h.cacheControl != "" || h.pragma != "" {
			t.Fatalf("普通拉取不应发送防缓存请求头，实际 path=%s Cache-Control=%q Pragma=%q", h.path, h.cacheControl, h.pragma)
		}
	}
	recordedHeader = nil
	mu.Unlock()

	// 3. 强制刷新：所有源（含官方源索引、签名与自定义源索引）必须携带 Cache-Control/Pragma: no-cache 并返回最新 v1.0.3 / shaNew
	catRefreshed, err := mgr.FetchCatalogWithOptions(ctx, FetchCatalogOptions{ForceRefresh: true})
	if err != nil {
		t.Fatalf("ForceRefresh FetchCatalogWithOptions failed: %v", err)
	}
	if p, ok := findPlugin(catRefreshed, "OfficialDemo"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaNew {
		t.Fatalf("expected refreshed OfficialDemo v1.0.3/%s, got %+v", shaNew, p)
	}
	if p, ok := findPlugin(catRefreshed, "CustomDemo"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaNew {
		t.Fatalf("expected refreshed CustomDemo v1.0.3/%s, got %+v", shaNew, p)
	}

	seenPaths := make(map[string]bool)
	mu.Lock()
	for _, h := range recordedHeader {
		seenPaths[h.path] = true
		if h.cacheControl != "no-cache" || h.pragma != "no-cache" {
			t.Fatalf("强制刷新必须发送 Cache-Control/Pragma: no-cache，实际 path=%s Cache-Control=%q Pragma=%q", h.path, h.cacheControl, h.pragma)
		}
	}
	mu.Unlock()
	for _, want := range []string{"/official/registry.json", "/official/registry.json.sig", "/custom/registry.json"} {
		if !seenPaths[want] {
			t.Fatalf("强制刷新缺少对 %s 的请求，实际记录: %+v", want, seenPaths)
		}
	}

	// 4. 刷新后写回缓存：后续普通请求（及官方源离线回退磁盘缓存）均返回最新 v1.0.3 / shaNew
	catAfter, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("post-refresh FetchCatalog failed: %v", err)
	}
	if p, ok := findPlugin(catAfter, "CustomDemo"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaNew {
		t.Fatalf("expected post-refresh normal FetchCatalog to see v1.0.3/%s, got %+v", shaNew, p)
	}

	offline.Store(true)
	catOffline, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("offline fallback FetchCatalog failed: %v", err)
	}
	if p, ok := findPlugin(catOffline, "OfficialDemo"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaNew {
		t.Fatalf("expected updated official disk cache v1.0.3/%s on offline fallback, got %+v", shaNew, p)
	}
}

func TestIssue364_ForceRefreshProxyFallbackAndSSRFIntact(t *testing.T) {
	ctx := context.Background()
	platKey := runtime.GOOS + "/" + runtime.GOARCH
	shaNew := strings.Repeat("3", 64)

	// 1. 直连返回 502，回退到下载加速代理时仍必须透传防缓存请求头
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer directSrv.Close()

	var proxySawNoCache atomic.Bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cache-Control") == "no-cache" && r.Header.Get("Pragma") == "no-cache" {
			proxySawNoCache.Store(true)
		}
		idx := pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Name:          "Proxied Community Source",
			Plugins: []pluginsdk.RegistryPlugin{
				{
					ID:         "ProxyDemo",
					Name:       "代理回退插件",
					Version:    "2.0.0",
					APIVersion: pluginsdk.CurrentAPIVersion,
					Runtime:    pluginsdk.RuntimeBinary,
					Artifacts: map[string]pluginsdk.RegistryArtifact{
						platKey: {URL: "https://example.invalid/proxy-2.0.0.tar.gz", SHA256: shaNew},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(idx)
	}))
	defer proxySrv.Close()

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		OfficialRegistryURL:       directSrv.URL + "/missing-official.json",
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.SetDownloadProxy(ctx, proxySrv.URL+"/"); err != nil {
		t.Fatalf("SetDownloadProxy failed: %v", err)
	}
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "proxy-fallback-src",
		Name:    "代理测试源",
		URL:     directSrv.URL + "/custom/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry failed: %v", err)
	}

	cat, err := mgr.FetchCatalogWithOptions(ctx, FetchCatalogOptions{ForceRefresh: true})
	if err != nil {
		t.Fatalf("FetchCatalogWithOptions failed: %v", err)
	}
	if !proxySawNoCache.Load() {
		t.Fatalf("直连失败回退代理时未透传 Cache-Control/Pragma: no-cache 请求头")
	}
	found := false
	for _, p := range cat.Plugins {
		if p.RegistryID == "proxy-fallback-src" && p.ID == "ProxyDemo" && p.Version == "2.0.0" && p.FetchedViaProxy {
			found = true
		}
	}
	if !found {
		t.Fatalf("未从代理回退源获取到最新插件: %+v", cat.Plugins)
	}

	// 2. 开启 SSRF 校验时，ForceRefresh 不得绕过对回环/内网地址的安全拦截
	ssrfDir := t.TempDir()
	ssrfMgr, err := NewManager(Config{
		PluginsDir:          filepath.Join(ssrfDir, "plugins"),
		ConfigDir:           ssrfDir,
		OfficialRegistryURL: "http://127.0.0.1:9999/registry.json",
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer ssrfMgr.Shutdown(ctx)

	ssrfCat, err := ssrfMgr.FetchCatalogWithOptions(ctx, FetchCatalogOptions{ForceRefresh: true})
	if err != nil {
		t.Fatalf("FetchCatalogWithOptions should surface per-registry error rather than hard fail: %v", err)
	}
	if len(ssrfCat.Registries) != 1 || ssrfCat.Registries[0].Error == "" {
		t.Fatalf("ForceRefresh 必须保持 SSRF 安全拦截，实际: %+v", ssrfCat.Registries)
	}
}
