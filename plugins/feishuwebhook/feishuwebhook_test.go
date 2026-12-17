package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type fakeHostAPI struct {
	mu       sync.Mutex
	kv       map[string]any
	cfg      map[string]any
	addedSub []pluginsdk.AddSubscribeRequest
}

func (f *fakeHostAPI) KVGet(_ context.Context, key string, dst any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.kv[key]
	if !ok {
		return false, nil
	}
	raw, _ := json.Marshal(v)
	return true, json.Unmarshal(raw, dst)
}

func (f *fakeHostAPI) KVSet(_ context.Context, key string, value any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kv == nil {
		f.kv = map[string]any{}
	}
	f.kv[key] = value
	return nil
}

func (f *fakeHostAPI) ConfigSave(_ context.Context, cfg map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg = cfg
	return nil
}

func (f *fakeHostAPI) AddSubscribe(_ context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addedSub = append(f.addedSub, req)
	return &pluginsdk.AddSubscribeResponse{
		Success:     true,
		SubscribeID: int64(200 + len(f.addedSub)),
	}, nil
}

func TestFeishuSignPayloadAndTimeRange(t *testing.T) {
	ts := int64(1599360473)
	sign := GenFeishuSign("demo", ts)
	if len(sign) != 44 {
		t.Fatalf("unexpected base64 hmac-sha256 length: %d", len(sign))
	}

	t10 := time.Date(2026, 12, 17, 10, 30, 0, 0, time.Local)
	t02 := time.Date(2026, 12, 17, 2, 30, 0, 0, time.Local)
	if !inAllowedTimeRange("08:00-23:00", t10) {
		t.Fatal("expected 10:30 inside 08:00-23:00")
	}
	if inAllowedTimeRange("08:00-23:00", t02) {
		t.Fatal("expected 02:30 outside 08:00-23:00")
	}
	if !inAllowedTimeRange("22:00-08:00", t02) {
		t.Fatal("expected 02:30 inside overnight 22:00-08:00")
	}

	bot := BotConfig{
		ID:           "b1",
		Name:         "影视群",
		Enabled:      true,
		WebhookURL:   "https://open.feishu.cn/open-apis/bot/v2/hook/test",
		Secret:       "sec",
		MsgFormat:    "interactive",
		CardTemplate: "auto",
		KeywordHint:  "MoviePilot",
		AtAll:        true,
		ShowLinkBtn:  true,
	}
	payload := BuildFeishuPayload(bot, FeishuMessage{
		EventType: pluginsdk.EventTransferComplete,
		MType:     "整理入库",
		Title:     "入库完成：沙丘 (2021)",
		Text:      "4K HDR",
	}, "https://mp.example.com", time.Unix(ts, 0))
	if payload["msg_type"] != "interactive" || payload["sign"] != GenFeishuSign("sec", ts) {
		t.Fatalf("unexpected interactive payload: %+v", payload)
	}
	card := payload["card"].(map[string]any)
	header := card["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("expected green template for transfer complete, got %v", header["template"])
	}
}

func TestSSRFValidationAndRedirectBlocked(t *testing.T) {
	if err := validateWebhookURL("http://169.254.169.254/latest/meta-data"); err == nil {
		t.Fatal("expected cloud metadata IP blocked")
	}
	if err := validateWebhookURL("https://user:pass@open.feishu.cn/hook"); err == nil {
		t.Fatal("expected embedded credentials blocked")
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/evil", http.StatusFound)
	}))
	defer redirectSrv.Close()

	cli := &FeishuClient{HTTPClient: redirectSrv.Client()}
	res := cli.Send(context.Background(), BotConfig{
		ID:         "r1",
		Name:       "RedirectTest",
		Enabled:    true,
		WebhookURL: redirectSrv.URL,
		MsgFormat:  "text",
	}, FeishuMessage{Title: "hello"}, "", 5, 0)
	if res.Success || !strings.Contains(res.Msg, "禁止重定向") {
		t.Fatalf("expected redirect blocked error, got %+v", res)
	}
}

func TestSwitchRoutingRetryDedupAndApproval(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		_, _ = io.ReadAll(r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":9999,"msg":"transient"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()

	host := &fakeHostAPI{}
	p := NewPlugin()
	p.host = host
	p.feishu.HTTPClient = srv.Client()

	_, err := p.Init(context.Background(), nil, pluginsdk.InitRequest{
		PluginID: pluginID,
		Config: configToMap(Config{
			Enabled:         true,
			WebBaseURL:      "https://mp.example.com",
			InterceptWebSub: true,
			DedupWindowSec:  30,
			TimeoutSec:      5,
			MaxRetries:      2,
			Bots: []BotConfig{
				{
					ID:           "group-movie",
					Name:         "影视通知群",
					Enabled:      true,
					WebhookURL:   srv.URL,
					Secret:       "sec-123",
					MsgFormat:    "interactive",
					CardTemplate: "auto",
					Switches:     []string{"整理入库", "求片审批"},
					EventTypes:   []string{"all"},
				},
			},
		}),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer p.Stop(context.Background())

	// 1. Switch filter skips "站点"
	simSkip := p.Simulate(FeishuMessage{EventType: pluginsdk.EventNoticeMessage, MType: "站点", Title: "站点签到"})
	if simSkip.MatchedCount != 0 {
		t.Fatalf("expected 0 matches for 站点, got %+v", simSkip)
	}

	// 2. Matches "整理入库" + retries 500 -> 200
	sent, failed, _ := p.DispatchMessage(context.Background(), FeishuMessage{
		EventType: pluginsdk.EventTransferComplete,
		MType:     "整理入库",
		Title:     "入库完成：沙丘 (2021)",
		Text:      "4K HDR",
	}, "", "event")
	if sent != 1 || failed != 0 || attempts.Load() != 2 {
		t.Fatalf("expected sent=1 failed=0 attempts=2, got sent=%d failed=%d attempts=%d", sent, failed, attempts.Load())
	}

	// 3. Dedup skips identical event within window
	sent2, _, _ := p.DispatchMessage(context.Background(), FeishuMessage{
		EventType: pluginsdk.EventTransferComplete,
		MType:     "整理入库",
		Title:     "入库完成：沙丘 (2021)",
		Text:      "4K HDR",
	}, "", "event")
	if sent2 != 0 {
		t.Fatalf("expected dedup skip, got sent=%d", sent2)
	}

	// 4. Subscribe intercept: superuser allowed, normal user queued + approved
	allowSuper, err := p.OnSubscribeIntercept(context.Background(), pluginsdk.SubscribeInterceptRequest{
		Username:    "admin",
		IsSuperuser: true,
	})
	if err != nil || !allowSuper.Allow {
		t.Fatalf("expected superuser allowed, got %+v err=%v", allowSuper, err)
	}

	dec, err := p.OnSubscribeIntercept(context.Background(), pluginsdk.SubscribeInterceptRequest{
		Username: "alice",
		Payload:  map[string]any{"name": "星际穿越", "year": "2014", "type": "电影", "tmdbid": float64(157336)},
	})
	if err != nil || dec.Allow {
		t.Fatalf("expected normal user intercepted, got %+v err=%v", dec, err)
	}

	reqs := p.ListMediaRequests(context.Background())
	if len(reqs) != 1 || reqs[0].Status != "pending" {
		t.Fatalf("expected 1 pending request, got %+v", reqs)
	}

	rec, _, ok := p.ReviewMediaRequest(context.Background(), reqs[0].ID, true, "admin", "approved")
	if !ok || rec.Status != "approved" || len(host.addedSub) != 1 || !host.addedSub[0].SkipIntercept {
		t.Fatalf("approval failed: ok=%v rec=%+v added=%+v", ok, rec, host.addedSub)
	}
}
