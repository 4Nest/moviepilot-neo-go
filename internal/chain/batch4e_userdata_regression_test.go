package chain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type batch4EUserDataRepo struct {
	mu      sync.Mutex
	sites   []indexer.RuntimeSiteConfig
	records []*indexer.SiteUserData
}

func (r *batch4EUserDataRepo) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]indexer.RuntimeSiteConfig, len(r.sites))
	copy(out, r.sites)
	return out, nil
}

func (r *batch4EUserDataRepo) UpdateSiteCredentials(_ context.Context, _ int64, _, _ string) error {
	return nil
}

func (r *batch4EUserDataRepo) SaveSiteUserData(_ context.Context, data *indexer.SiteUserData) error {
	if data == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *data
	r.records = append(r.records, &cp)
	return nil
}

func (r *batch4EUserDataRepo) latestValidRecord(domain string) *indexer.SiteUserData {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.records) - 1; i >= 0; i-- {
		rec := r.records[i]
		if rec.Domain == domain && rec.ErrMsg == "" {
			cp := *rec
			return &cp
		}
	}
	return nil
}

type batch4ECfgStore struct {
	mu   sync.Mutex
	data map[string]any
}

func (s *batch4ECfgStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *batch4ECfgStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]any)
	}
	s.data[key] = value
	return nil
}

func (s *batch4ECfgStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]any, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out, nil
}

// H20-R15-01: HTTP 200 CF 质询页 / 非 JSON 维护页不得覆盖清零 siteuserdata 历史流量，也不得误调 RecordSuccess。
func TestBatch4E_UserDataChallengeAndMaintenanceDoNotZeroOverwrite(t *testing.T) {
	ctx := context.Background()

	var htmlPhase atomic.Int32
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if htmlPhase.Load() == 0 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html><body><table id="info_block"><tr><td>欢迎回来, <a href="userdetails.php?id=1001">alice</a> 魔力值: 1234.5 上传量: 2.50 TB 下载量: 100.00 GB 当前做种数: 15</td></tr></table></body></html>`))
			return
		}
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("CF-Ray", "99999999-SIM")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><div id="cf-browser-verification">Checking your browser...</div></body></html>`))
	}))
	defer htmlSrv.Close()

	var jsonPhase atomic.Int32
	jsonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if jsonPhase.Load() == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id": 2002, "username": "bob", "uploaded": 5368709120000, "downloaded": 107374182400, "seedbonus": 888.5, "seeding": 42}`))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<html><body><h1>502 Service Temporarily Maintenance</h1></body></html>`))
	}))
	defer jsonSrv.Close()

	// 通过临时热更目录注册中性测试站点，不依赖或暴露任何真实私有站点名
	cfgDir := t.TempDir()
	sitesDir := filepath.Join(cfgDir, "sites")
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	overlay := indexer.HotOverlayConfig{
		Version: "test-1",
		Supplements: map[string]*indexer.SiteDefinition{
			"sim-html.example.com": {
				ID:     "sim-html",
				Name:   "SimHTMLSite",
				Domain: "sim-html.example.com",
				URL:    "https://sim-html.example.com/",
				Schema: "NexusPhp",
			},
			"sim-json.example.com": {
				ID:     "sim-json",
				Name:   "SimJSONSite",
				Domain: "sim-json.example.com",
				URL:    "https://sim-json.example.com/",
				Schema: "Unit3d",
			},
		},
	}
	rawOverlay, _ := json.Marshal(overlay)
	if err := os.WriteFile(filepath.Join(sitesDir, "neo.sites.json"), rawOverlay, 0o644); err != nil {
		t.Fatalf("WriteFile overlay: %v", err)
	}

	reg, err := indexer.NewBundleRegistry(cfgDir)
	if err != nil {
		t.Fatalf("NewBundleRegistry: %v", err)
	}
	authKeys := reg.SortedAuthSiteKeys()
	if len(authKeys) == 0 {
		t.Fatal("bundle missing auth sites")
	}
	authSpec := reg.GetAuthSites()[authKeys[0]]
	authParams := make(indexer.FlexStringMap, len(authSpec.Params))
	for k := range authSpec.Params {
		authParams[k] = "sim-auth-" + k
	}
	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		Store:     &batch4ECfgStore{},
		SecretKey: "batch4e-ud-secret",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	if res := authMgr.Authenticate(ctx, indexer.UserSiteAuthParams{
		Site:   authKeys[0],
		Params: authParams,
	}); !res.Success || res.AuthLevel != 2 {
		t.Fatalf("Authenticate failed: %+v", res)
	}

	repo := &batch4EUserDataRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       1,
				Name:     "SimHTMLSite",
				Domain:   "sim-html.example.com",
				URL:      htmlSrv.URL,
				Cookie:   "c_secure_uid=1001",
				Timeout:  5,
				IsActive: true,
			},
			{
				ID:       2,
				Name:     "SimJSONSite",
				Domain:   "sim-json.example.com",
				URL:      jsonSrv.URL,
				APIKey:   "sim-unit3d-token",
				Timeout:  5,
				IsActive: true,
			},
		},
	}
	sentinel := indexer.NewSiteHealthSentinel(nil)
	udEngine := indexer.NewUserDataEngine(&http.Client{Timeout: 5 * time.Second})
	sc := NewSiteChain(reg, authMgr, sentinel, udEngine, repo)

	// Phase 0: 首次刷新正常写入历史流量
	results0, err := sc.RefreshAllUserData(ctx, 2)
	if err != nil || len(results0) != 2 {
		t.Fatalf("phase 0 RefreshAllUserData failed: len=%d err=%v", len(results0), err)
	}
	beforeHTML := repo.latestValidRecord("sim-html.example.com")
	beforeJSON := repo.latestValidRecord("sim-json.example.com")
	if beforeHTML == nil || beforeHTML.Upload == 0 || beforeHTML.Seeding == 0 {
		t.Fatalf("phase 0 html record invalid: %+v", beforeHTML)
	}
	if beforeJSON == nil || beforeJSON.Upload == 0 || beforeJSON.Seeding == 0 {
		t.Fatalf("phase 0 json record invalid: %+v", beforeJSON)
	}

	// 预设失败计数，验证异常 200 页不会误调 RecordSuccess 清零失败计数
	sentinel.RecordFailure(ctx, "sim-html.example.com", "prev network error", false)
	sentinel.RecordFailure(ctx, "sim-json.example.com", "prev network error", false)

	// Phase 1: 切换至 HTTP 200 CF 质询页与维护 HTML 页
	htmlPhase.Store(1)
	jsonPhase.Store(1)

	results1, err := sc.RefreshAllUserData(ctx, 2)
	if err != nil {
		t.Fatalf("phase 1 RefreshAllUserData returned unexpected outer error: %v", err)
	}
	if len(results1) != 0 {
		t.Fatalf("expected 0 successful userdata results on challenge/maintenance pages, got %d", len(results1))
	}

	afterHTML := repo.latestValidRecord("sim-html.example.com")
	afterJSON := repo.latestValidRecord("sim-json.example.com")
	if afterHTML == nil || afterHTML.Upload != beforeHTML.Upload || afterHTML.Seeding != beforeHTML.Seeding {
		t.Fatalf("HTML historical userdata overwritten: before=%+v after=%+v", beforeHTML, afterHTML)
	}
	if afterJSON == nil || afterJSON.Upload != beforeJSON.Upload || afterJSON.Seeding != beforeJSON.Seeding {
		t.Fatalf("JSON historical userdata overwritten: before=%+v after=%+v", beforeJSON, afterJSON)
	}
	if sentinel.GetStatus("sim-html.example.com").ConsecutiveFails < 2 {
		t.Fatalf("expected html sentinel failure incremented (not reset), got=%+v", sentinel.GetStatus("sim-html.example.com"))
	}
	if sentinel.GetStatus("sim-json.example.com").ConsecutiveFails < 2 {
		t.Fatalf("expected json sentinel failure incremented (not reset), got=%+v", sentinel.GetStatus("sim-json.example.com"))
	}

	// RefreshSingleUserData 同样必须返回明确错误，不覆盖历史记录
	if _, serr := sc.RefreshSingleUserData(ctx, "sim-html.example.com"); serr == nil {
		t.Fatalf("expected RefreshSingleUserData to return error on HTTP 200 CF challenge page")
	}
	if _, serr := sc.RefreshSingleUserData(ctx, "sim-json.example.com"); serr == nil {
		t.Fatalf("expected RefreshSingleUserData to return error on HTTP 200 maintenance HTML page")
	}
}
