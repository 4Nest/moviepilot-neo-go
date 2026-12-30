package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue590EventCollector struct {
	mu     sync.Mutex
	events []domain.Event
}

func (c *issue590EventCollector) Publish(_ context.Context, evType domain.EventType, payload any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, domain.Event{Type: evType, Payload: payload, Timestamp: time.Now()})
}

func (c *issue590EventCollector) DispatchChain(_ context.Context, evType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: evType, Payload: payload}}, nil
}

type issue590MockRepoWithFailures struct {
	batchH06MockSiteRepo
	failMu   sync.Mutex
	failures []struct {
		domain string
		errMsg string
	}
}

func (r *issue590MockRepoWithFailures) SaveSiteUserDataFailure(_ context.Context, dom, _, errMsg string, _ time.Time) error {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	r.failures = append(r.failures, struct {
		domain string
		errMsg string
	}{domain: dom, errMsg: errMsg})
	return nil
}

func TestIssue590_SiteChainRefresh_AggregatedEventFailurePersistAndSingleflight(t *testing.T) {
	var hits atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})

	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.php":
			if hits.Add(1) == 1 {
				started <- struct{}{}
				<-release
			}
			_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=100">okuser</a> 上传量: 1 TB 下载量: 10 GB 魔力值: 100 当前做种: 0</div>`))
		case "/userdetails.php":
			_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2023-01-01</td></tr></table>`))
		}
	}))
	defer srvOK.Close()

	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("unauthorized"))
	}))
	defer srvFail.Close()

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"auth_demo": {
				Name:   "AuthDemo",
				Domain: "site1.example.test",
				Params: map[string]indexer.AuthParamSpec{
					"api_key": {Name: "API Key", Type: "text"},
				},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			"site1.example.test": {Name: "Site1", Domain: "site1.example.test", Schema: "NexusPhp", URL: srvOK.URL},
			"site2.example.test": {Name: "Site2", Domain: "site2.example.test", Schema: "NexusPhp", URL: srvFail.URL},
		},
	})
	repo := &issue590MockRepoWithFailures{
		batchH06MockSiteRepo: batchH06MockSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{ID: 10, Name: "Site1", Domain: "site1.example.test", URL: srvOK.URL, Cookie: "c=1", IsActive: true},
				{ID: 20, Name: "Site2", Domain: "site2.example.test", URL: srvFail.URL, Cookie: "c=2", IsActive: true},
			},
		},
	}
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	collector := &issue590EventCollector{}
	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), indexer.NewUserDataEngine(srvOK.Client()), repo)
	sc.SetEventPublisher(collector)

	// 两路并发 RefreshAllUserData（模拟定时任务与手动刷新撞车）应被 singleflight 合并
	schedCtx := WithSiteUserDataRefreshTrigger(context.Background(), SiteUserDataRefreshTriggerScheduler)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = sc.RefreshAllUserData(schedCtx, 2)
	}()
	<-started
	go func() {
		defer wg.Done()
		_, _ = sc.RefreshAllUserData(context.Background(), 2)
	}()
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if hits.Load() != 1 {
		t.Fatalf("concurrent RefreshAllUserData should coalesce to 1 fetch per site, got %d", hits.Load())
	}
	if len(repo.saved) != 1 {
		t.Fatalf("expected 1 successful SaveSiteUserData, got %d", len(repo.saved))
	}
	if len(repo.failures) != 1 || repo.failures[0].domain != "site2.example.test" {
		t.Fatalf("expected 1 recorded failure for site2, got %+v", repo.failures)
	}

	// 仅发布 1 条 scope="all" 汇总事件，绝不逐站风暴
	if len(collector.events) != 1 {
		t.Fatalf("expected exactly 1 aggregated event, got %d: %+v", len(collector.events), collector.events)
	}
	if collector.events[0].Type != domain.EventSiteUserDataRefreshed {
		t.Fatalf("unexpected event type: %q", collector.events[0].Type)
	}
	payload, ok := collector.events[0].Payload.(pluginsdk.SiteUserDataRefreshedEventData)
	if !ok {
		t.Fatalf("unexpected payload type: %T", collector.events[0].Payload)
	}
	if payload.Scope != "all" || payload.Trigger != "scheduler" || payload.SucceededCount != 1 || payload.FailedCount != 1 || len(payload.SiteIDs) != 2 {
		t.Fatalf("unexpected aggregated event payload: %+v", payload)
	}
}
