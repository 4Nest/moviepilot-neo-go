package chain

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type memSiteAuthConfigStore struct {
	mu   sync.Mutex
	data map[string]any
}

func (s *memSiteAuthConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *memSiteAuthConfigStore) SetConfig(_ context.Context, key string, val any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]any)
	}
	s.data[key] = val
	return nil
}

func (s *memSiteAuthConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func TestSiteChainSetLoggerPreservesSiteAuthSystemScopeAndThrottle(t *testing.T) {
	ctx := context.Background()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"example_site": {
				Name:     "ExampleSite",
				Domain:   "site.example.test",
				BaseURL:  "https://site.example.test",
				Protocol: "mteam_apikey",
				Params: map[string]indexer.AuthParamSpec{
					"apikey": {Name: "APIKey", Type: "string"},
				},
			},
		},
	})

	store := &memSiteAuthConfigStore{}
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	var verifierCalls atomic.Int32
	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "synthetic-chain-secret-key-32bytes!",
		NowFunc:   func() time.Time { return now },
		Logger:    logMgr.Logger(domain.ScopeSystem),
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			verifierCalls.Add(1)
			return indexer.DiagOK, "ok"
		},
	})

	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), indexer.NewUserDataEngine(nil), nil)
	// SiteChain 装配聚合搜索 logger，不应覆盖 SiteAuthManager 已绑定的 ScopeSystem logger
	sc.SetLogger(logMgr.Logger(domain.ScopeSearch))

	if res := sc.Authenticate(ctx, indexer.UserSiteAuthParams{
		Site:   "example_site",
		Params: indexer.FlexStringMap{"apikey": "synthetic-apikey-123"},
	}); !res.Success {
		t.Fatalf("预认证失败: %+v", res)
	}

	// 新鲜期内调用 ReverifyAuthIfStale 应短路（0 次新增 verifier 调用）
	now = now.Add(30 * time.Minute)
	if res, err := sc.ReverifyAuthIfStale(ctx); err != nil || !res.Success {
		t.Fatalf("新鲜期内 ReverifyAuthIfStale 失败: res=%+v err=%v", res, err)
	}
	if verifierCalls.Load() != 1 {
		t.Fatalf("ReverifyAuthIfStale 在新鲜期内不应触发远端复验，calls=%d", verifierCalls.Load())
	}

	// 手动强制 ReverifyAuth 应立即执行并仅写入 ScopeSystem，不得污染 ScopeSearch
	if res, err := sc.ReverifyAuth(ctx); err != nil || !res.Success {
		t.Fatalf("手动 ReverifyAuth 失败: res=%+v err=%v", res, err)
	}
	if verifierCalls.Load() != 2 {
		t.Fatalf("手动 ReverifyAuth 应强制调用 verifier，calls=%d", verifierCalls.Load())
	}

	sysLogs, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var foundInSystem bool
	for _, rec := range sysLogs.Items {
		if rec.Level == "INFO" && strings.Contains(rec.Message, "站点认证复验成功[example_site]") {
			foundInSystem = true
			break
		}
	}
	if !foundInSystem {
		t.Fatalf("站点认证复验成功日志应落盘至系统核心板块(%s)，实际=%+v", domain.ScopeSystem, sysLogs.Items)
	}

	searchLogs, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range searchLogs.Items {
		if strings.Contains(rec.Message, "站点认证") {
			t.Fatalf("SiteChain.SetLogger 不应覆盖 SiteAuthManager 的系统核心 logger，聚合搜索出现认证日志: %+v", rec)
		}
	}

	// 兼容检查：若 SiteAuthManager 未预先配置 logger，SiteChain.SetLogger 仍兜底注入
	authWithoutLogger := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "synthetic-chain-secret-key-32bytes!",
	})
	scFallback := NewSiteChain(reg, authWithoutLogger, nil, nil, nil)
	scFallback.SetLogger(logMgr.Logger(domain.ScopeSearch))
	if !authWithoutLogger.HasLogger() {
		t.Fatal("未预设 logger 的 SiteAuthManager 应由 SiteChain.SetLogger 兜底注入")
	}
}
