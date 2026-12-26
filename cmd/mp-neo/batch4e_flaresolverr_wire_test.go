package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// H20-R15-08: 验证主程序按 SiteNetwork / FLARESOLVERR_URL 正确装配 FlareSolverr 到 SpiderRegistry，
// 且仅在 site.Runtime.Render == true 时触发渲染回退。
func TestBatch4E_ResolveFlareSolverrClientAndSpiderRegistryWire(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "flaresolverr_wire.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ConfigDir: tmpDir,
		LogDir:    filepath.Join(tmpDir, "logs"),
	}
	cfgMgr := config.NewManager(boot, database)

	// 未配置时返回 nil
	t.Setenv("FLARESOLVERR_URL", "")
	t.Setenv("FLARESOLVERR_ENDPOINT", "")
	if cli := resolveFlareSolverrClient(ctx, database, cfgMgr); cli != nil {
		t.Fatalf("expected nil FlareSolverr client when unconfigured, got %+v", cli)
	}

	var fsHits atomic.Int32
	fsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"message": "ok",
			"solution": map[string]any{
				"url":      "https://render-wire.example.com/torrents.php",
				"status":   200,
				"response": "<html><body><table class='torrents'></table></body></html>",
			},
		})
	}))
	defer fsSrv.Close()

	cfSiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Server", "cloudflare")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body>cf-browser-verification</body></html>`))
	}))
	defer cfSiteSrv.Close()

	// 配置 SiteNetwork.flaresolverr_url 并装配到 SpiderRegistry
	if err := database.SetConfig(ctx, "SiteNetwork", map[string]any{
		"flaresolverr_url":     fsSrv.URL,
		"flaresolverr_timeout": 10,
	}); err != nil {
		t.Fatalf("SetConfig SiteNetwork: %v", err)
	}
	fsClient := resolveFlareSolverrClient(ctx, database, cfgMgr)
	if fsClient == nil || !fsClient.Enabled() {
		t.Fatalf("expected enabled FlareSolverr client from SiteNetwork")
	}

	reg := indexer.NewSpiderRegistry(cfSiteSrv.Client(), fsClient)
	site := &indexer.ResolvedSite{
		Def: indexer.SiteDefinition{
			ID:     "simwire",
			Name:   "SimWireSite",
			Domain: "render-wire.example.com",
			URL:    cfSiteSrv.URL + "/",
			Schema: "NexusPhp",
			Public: true,
		},
		Runtime: indexer.RuntimeSiteConfig{
			ID:       88001,
			Name:     "SimWireSite",
			Domain:   "render-wire.example.com",
			URL:      cfSiteSrv.URL + "/",
			Render:   false,
			IsActive: true,
			Timeout:  5,
		},
	}

	// render=false 禁止触发 FlareSolverr
	if _, err := reg.SearchSite(ctx, site, "Demo", domain.MediaTypeMovie, "", 0); err == nil {
		t.Fatalf("expected CF error when render=false")
	}
	if fsHits.Load() != 0 {
		t.Fatalf("expected 0 FlareSolverr calls for render=false, got %d", fsHits.Load())
	}

	// render=true 正常调用已装配的 FlareSolverr
	site.Runtime.Render = true
	if _, err := reg.SearchSite(ctx, site, "Demo", domain.MediaTypeMovie, "", 0); err != nil {
		t.Fatalf("expected render=true to succeed via wired FlareSolverr, got %v", err)
	}
	if fsHits.Load() != 1 {
		t.Fatalf("expected 1 FlareSolverr call for render=true, got %d", fsHits.Load())
	}

	// 热清空配置后 SetFlareSolverr(nil) 立即生效
	reg.SetFlareSolverr(nil)
	if _, err := reg.SearchSite(ctx, site, "Demo", domain.MediaTypeMovie, "", 0); err == nil {
		t.Fatalf("expected CF error after hot-clearing FlareSolverr")
	}
}
