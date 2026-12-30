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
	secondStarted := make(chan struct{})
	go func() {
		defer wg.Done()
		close(secondStarted)
		_, _ = sc.RefreshAllUserData(context.Background(), 2)
	}()
	<-secondStarted
	// 给第二路 goroutine 充足窗口进入 singleflight 阻塞态，避免高负载 CI 下提前释放
	time.Sleep(150 * time.Millisecond)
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

func TestIssue590_RefreshSitesUserData_MixedRunnableAndSkipped_RaceSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=200">race_user</a> 上传量: 500 GB 下载量: 10 GB 魔力值: 88 当前做种: 0</div>`))
		case "/userdetails.php":
			_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2024-02-01</td></tr></table>`))
		}
	}))
	defer srv.Close()

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"auth_demo": {
				Name:   "AuthDemo",
				Domain: "ok1.example.test",
				Params: map[string]indexer.AuthParamSpec{
					"api_key": {Name: "API Key", Type: "text"},
				},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			"ok1.example.test":    {Name: "OK1", Domain: "ok1.example.test", Schema: "NexusPhp", URL: srv.URL},
			"ok2.example.test":    {Name: "OK2", Domain: "ok2.example.test", Schema: "NexusPhp", URL: srv.URL},
			"tripped.example.test": {Name: "Tripped", Domain: "tripped.example.test", Schema: "NexusPhp", URL: srv.URL},
			"pub.example.test":    {Name: "Public", Domain: "pub.example.test", Schema: "NexusPhp", URL: srv.URL, Public: true},
		},
	})
	repo := &issue590MockRepoWithFailures{
		batchH06MockSiteRepo: batchH06MockSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{ID: 1, Name: "OK1", Domain: "ok1.example.test", URL: srv.URL, Cookie: "c=1", IsActive: true},
				{ID: 2, Name: "OK2", Domain: "ok2.example.test", URL: srv.URL, Cookie: "c=2", IsActive: true},
				{ID: 3, Name: "Tripped", Domain: "tripped.example.test", URL: srv.URL, Cookie: "c=3", IsActive: true},
				{ID: 4, Name: "Public", Domain: "pub.example.test", URL: srv.URL, Public: true, IsActive: true},
			},
		},
	}
	sentinel := indexer.NewSiteHealthSentinel(nil)
	// 将 site 3 触发熔断（鉴权失效即刻熔断）
	sentinel.RecordFailure(context.Background(), "tripped.example.test", "HTTP 401 unauthorized", true)

	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	collector := &issue590EventCollector{}
	sc := NewSiteChain(reg, authMgr, sentinel, indexer.NewUserDataEngine(srv.Client()), repo)
	sc.SetEventPublisher(collector)

	// 混合：正常可运行站（1, 2）+ 熔断跳过站（3）+ 公开跳过站（4）+ 不存在/停用跳过站（99）
	// 并发下反复执行，确保预过滤与并发 goroutine 写入 itemResults 彻底无 DATA RACE
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := sc.RefreshSitesUserData(context.Background(), []int64{1, 3, 2, 4, 99}, 3)
			if err != nil {
				t.Errorf("RefreshSitesUserData failed: %v", err)
				return
			}
			if res.Scope != "sites" || res.RequestedCount != 5 || res.SucceededCount != 2 || res.FailedCount != 0 || res.SkippedCount != 3 || len(res.Results) != 5 {
				t.Errorf("unexpected mixed batch result: %+v", res)
				return
			}
			codeByID := make(map[int64]string, len(res.Results))
			okByID := make(map[int64]bool, len(res.Results))
			for _, item := range res.Results {
				codeByID[item.SiteID] = item.ErrorCode
				okByID[item.SiteID] = item.OK
			}
			if !okByID[1] || !okByID[2] {
				t.Errorf("expected site 1 & 2 succeeded, got ok=%+v", okByID)
			}
			if codeByID[3] != pluginsdk.SiteUserDataErrorRateLimited ||
				codeByID[4] != pluginsdk.SiteUserDataErrorUnsupported ||
				codeByID[99] != pluginsdk.SiteUserDataErrorSiteDisabled {
				t.Errorf("unexpected skipped error codes: %+v", codeByID)
			}
		}()
	}
	wg.Wait()
}
