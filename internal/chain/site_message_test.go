package chain

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type memSiteMsgRepo struct {
	sites []indexer.RuntimeSiteConfig
	state *SiteMessageState
	mu    sync.Mutex
}

func (r *memSiteMsgRepo) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	return r.sites, nil
}
func (r *memSiteMsgRepo) UpdateSiteCredentials(_ context.Context, _ int64, _, _ string) error {
	return nil
}
func (r *memSiteMsgRepo) SaveSiteUserData(_ context.Context, _ *indexer.SiteUserData) error {
	return nil
}
func (r *memSiteMsgRepo) LoadSiteMessageState(_ context.Context) (*SiteMessageState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		return newEmptySiteMessageState(), nil
	}
	return r.state, nil
}
func (r *memSiteMsgRepo) SaveSiteMessageState(_ context.Context, st *SiteMessageState) error {
	r.mu.Lock()
	r.state = st
	r.mu.Unlock()
	return nil
}

type captureSiteEventPub struct {
	mu     sync.Mutex
	events []domain.Event
}

func (p *captureSiteEventPub) Publish(_ context.Context, ev domain.EventType, payload any) {
	p.mu.Lock()
	p.events = append(p.events, domain.Event{Type: ev, Payload: payload})
	p.mu.Unlock()
}

func (p *captureSiteEventPub) DispatchChain(_ context.Context, ev domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: ev, Payload: payload}}, nil
}

func newAuthenticatedTestSiteAuth(t *testing.T, reg *indexer.BundleRegistry) *indexer.SiteAuthManager {
	t.Helper()
	mgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-secret-key",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	var (
		firstKey  string
		firstSpec indexer.AuthSiteSpec
	)
	for k, spec := range mgr.GetAuthSites() {
		firstKey = k
		firstSpec = spec
		break
	}
	params := make(map[string]string, len(firstSpec.Params))
	for pk := range firstSpec.Params {
		params[pk] = "demo-val"
	}
	res := mgr.Authenticate(context.Background(), indexer.UserSiteAuthParams{
		Site:   firstKey,
		Params: params,
	})
	if !res.Success || res.AuthLevel < 2 {
		t.Fatalf("测试站点认证解锁失败: %+v", res)
	}
	return mgr
}

func TestCheckUnreadMessages_BaselineAntiFloodAndIncrementalDedup(t *testing.T) {
	now := time.Now()
	recentTime := now.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
	oldTime := now.Add(-72 * time.Hour).Format("2006-01-02 15:04:05")

	var detailCalls atomic.Int32
	var round atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "viewmessage" {
			detailCalls.Add(1)
			id := r.URL.Query().Get("id")
			_, _ = fmt.Fprintf(w, `<table><tr><td class="text">正文内容-%s</td></tr></table>`, id)
			return
		}
		var b strings.Builder
		b.WriteString("<table>")
		if round.Load() >= 2 {
			fmt.Fprintf(&b, `<tr><td><img class="unreadpm"/></td><td><a href="messages.php?action=viewmessage&amp;id=999"><b>新到的实时站内信</b></a></td><td>系统</td><td>%s</td></tr>`, now.Format("2006-01-02 15:04:05"))
		}
		// 2 条 24h 内新消息 + 5 条 72h 前历史积压未读
		for i := 1; i <= 2; i++ {
			fmt.Fprintf(&b, `<tr><td><img class="unreadpm"/></td><td><a href="messages.php?action=viewmessage&amp;id=%d"><b>今日提醒 %d</b></a></td><td>系统</td><td>%s</td></tr>`, 100+i, i, recentTime)
		}
		for i := 1; i <= 5; i++ {
			fmt.Fprintf(&b, `<tr><td><img class="unreadpm"/></td><td><a href="messages.php?action=viewmessage&amp;id=%d"><b>历史积压 %d</b></a></td><td>系统</td><td>%s</td></tr>`, 10+i, i, oldTime)
		}
		b.WriteString("</table>")
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	pub := &captureSiteEventPub{}
	sentinel := indexer.NewSiteHealthSentinel(pub)
	udEng := indexer.NewUserDataEngine(srv.Client())
	repo := &memSiteMsgRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       1,
				Name:     "老账号示例站",
				Domain:   "127.0.0.1",
				URL:      srv.URL,
				Cookie:   "uid=1",
				IsActive: true,
			},
		},
	}
	sc := NewSiteChain(reg, newAuthenticatedTestSiteAuth(t, reg), sentinel, udEng, repo)
	sc.SetEventPublisher(pub)
	sc.SetMessageStateStore(repo)

	// 第 1 轮：冷启动首次建基线，应仅推 2 条 24h 内新信，静默归档 5 条历史积压且不拉历史详情页
	round.Store(1)
	rep1, err := sc.CheckUnreadMessages(context.Background(), "", 2)
	if err != nil {
		t.Fatalf("第 1 轮巡检失败: %v", err)
	}
	if rep1.NewMessages != 2 || rep1.BaselinedCount != 5 {
		t.Fatalf("首轮防炸屏结果不符: new=%d baselined=%d", rep1.NewMessages, rep1.BaselinedCount)
	}
	if detailCalls.Load() != 2 {
		t.Fatalf("首轮应仅拉取 2 条待推消息详情，绝不碰 5 条历史老信，实际拉取 %d 次", detailCalls.Load())
	}

	// 第 2 轮（无新增）：应 0 推送、0 详情拉取
	rep2, err := sc.CheckUnreadMessages(context.Background(), "", 2)
	if err != nil {
		t.Fatalf("第 2 轮巡检失败: %v", err)
	}
	if rep2.NewMessages != 0 || detailCalls.Load() != 2 {
		t.Fatalf("无新增轮次不应重复推送或拉详情: new=%d detailCalls=%d", rep2.NewMessages, detailCalls.Load())
	}

	// 第 3 轮（新增 1 条 ID=999）：仅推送 ID=999
	round.Store(2)
	rep3, err := sc.CheckUnreadMessages(context.Background(), "", 2)
	if err != nil {
		t.Fatalf("第 3 轮巡检失败: %v", err)
	}
	if rep3.NewMessages != 1 || detailCalls.Load() != 3 {
		t.Fatalf("增量轮次应仅推 1 条新信并拉 1 次详情: new=%d detailCalls=%d", rep3.NewMessages, detailCalls.Load())
	}
}

func TestCheckUnreadMessages_AuthFailureTripsSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	pub := &captureSiteEventPub{}
	sentinel := indexer.NewSiteHealthSentinel(pub)
	udEng := indexer.NewUserDataEngine(srv.Client())
	repo := &memSiteMsgRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       2,
				Name:     "失效示例站",
				Domain:   "expired.example.org",
				URL:      srv.URL,
				Cookie:   "expired=1",
				IsActive: true,
			},
		},
	}
	sc := NewSiteChain(reg, newAuthenticatedTestSiteAuth(t, reg), sentinel, udEng, repo)
	sc.SetEventPublisher(pub)
	sc.SetMessageStateStore(repo)

	rep, err := sc.CheckUnreadMessages(context.Background(), "", 2)
	if err != nil {
		t.Fatalf("CheckUnreadMessages 返回意外 error: %v", err)
	}
	if rep.FailedSites != 1 {
		t.Fatalf("应记录 1 个失败站点，实际 %d", rep.FailedSites)
	}
	if open, _ := sentinel.IsCircuitOpen("expired.example.org", false); !open {
		t.Fatalf("HTTP 403 鉴权失效后哨兵应立即熔断")
	}

	var gotTripped bool
	for _, ev := range pub.events {
		if ev.Type == domain.EventSiteHealthTripped {
			gotTripped = true
		}
	}
	if !gotTripped {
		t.Fatalf("鉴权失效后必须发布 EventSiteHealthTripped 事件")
	}

	// 熔断期再次巡检应直接跳过
	rep2, err := sc.CheckUnreadMessages(context.Background(), "", 2)
	if err != nil {
		t.Fatalf("熔断期二次巡检失败: %v", err)
	}
	if rep2.SkippedSites != 1 || rep2.CheckedSites != 0 {
		t.Fatalf("熔断中站点应被跳过，实际 skipped=%d checked=%d", rep2.SkippedSites, rep2.CheckedSites)
	}
}
