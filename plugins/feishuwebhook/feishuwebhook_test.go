package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type fakeHostAPI struct {
	mu         sync.Mutex
	kv         map[string]any
	kvGetErr   error
	kvSetCalls int
	cfg        map[string]any
	addedSub   []pluginsdk.AddSubscribeRequest
}

func (f *fakeHostAPI) KVGet(_ context.Context, key string, dst any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kvGetErr != nil {
		return false, f.kvGetErr
	}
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
	f.kvSetCalls++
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

// rewriteClient 返回将公网测试 Webhook URL 转发至本地 httptest.Server 的 HTTP 客户端，
// 使单测无需放宽 validateWebhookURL 的生产 SSRF 回环拦截规则。
func rewriteClient(srv *httptest.Server) *http.Client {
	target, _ := url.Parse(srv.URL)
	base := srv.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cp := req.Clone(req.Context())
			cp.URL.Scheme = target.Scheme
			cp.URL.Host = target.Host
			cp.Host = target.Host
			return base.RoundTrip(cp)
		}),
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func toWirePayload(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal payload failed: %v", err)
	}
	return out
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

func TestBuildMessageFromRealPluginsdkEventData(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.Local)
	bot := BotConfig{ID: "b1", Name: "群", CardTemplate: "auto"}

	// 1. TransferCompleteEventData: success=true
	s1, e5 := 1, 5
	okPayload := toWirePayload(t, pluginsdk.TransferCompleteEventData{
		TransferID:  101,
		DestPath:    "/media/tv/Shogun/Season 1/S01E05.mkv",
		DestStorage: "local",
		Title:       "幕府将军",
		Year:        "2024",
		MediaType:   "tv",
		TMDBID:      126308,
		Season:      &s1,
		Episode:     &e5,
		Success:     true,
	})
	okMsg := BuildMessageFromEvent(pluginsdk.EventTransferComplete, okPayload, now)
	if !strings.Contains(okMsg.Title, "入库完成：幕府将军 (2024)") {
		t.Fatalf("unexpected transfer success title: %q", okMsg.Title)
	}
	for _, want := range []string{"**类型**：电视剧", "**季集**：S01E05", "/media/tv/Shogun/Season 1/S01E05.mkv", "**目标存储**：local"} {
		if !strings.Contains(okMsg.Text, want) {
			t.Fatalf("expected %q in transfer text, got:\n%s", want, okMsg.Text)
		}
	}
	if tpl := pickCardTemplate(bot, okMsg); tpl != "green" {
		t.Fatalf("expected green template for transfer success, got %s", tpl)
	}

	// 2. TransferCompleteEventData: success=false must NOT report green 入库完成
	failPayload := toWirePayload(t, pluginsdk.TransferCompleteEventData{
		TransferID: 102,
		Title:      "沙丘2",
		Year:       "2024",
		MediaType:  "movie",
		Success:    false,
	})
	failMsg := BuildMessageFromEvent(pluginsdk.EventTransferComplete, failPayload, now)
	if !strings.Contains(failMsg.Title, "入库失败：沙丘2 (2024)") {
		t.Fatalf("expected 入库失败 title, got %q", failMsg.Title)
	}
	if tpl := pickCardTemplate(bot, failMsg); tpl != "red" {
		t.Fatalf("expected red template for failed transfer, got %s", tpl)
	}

	// 3. DownloadAddedEventData: large byte size must render human-readable, never scientific notation
	dlPayload := toWirePayload(t, pluginsdk.DownloadAddedEventData{
		DownloadHash: "abc123",
		Downloader:   "qBittorrent",
		Title:        "Dune.Part.Two.2024.2160p.REMUX",
		SavePath:     "/downloads/movies",
		Size:         12884901888, // 12.00 GiB
	})
	dlMsg := BuildMessageFromEvent(pluginsdk.EventDownloadAdded, dlPayload, now)
	if strings.Contains(dlMsg.Text, "e+") || strings.Contains(dlMsg.Text, "E+") {
		t.Fatalf("size rendered in scientific notation: %s", dlMsg.Text)
	}
	for _, want := range []string{"**体积**：12.00 GB", "**下载器**：qBittorrent", "**保存路径**：`/downloads/movies`"} {
		if !strings.Contains(dlMsg.Text, want) {
			t.Fatalf("expected %q in download text, got:\n%s", want, dlMsg.Text)
		}
	}

	// 4. SubscribeMatchedEventData: uses torrent_title, site, season, media_type
	s2 := 2
	subPayload := toWirePayload(t, pluginsdk.SubscribeMatchedEventData{
		SubscribeID:  88,
		Title:        "庆余年",
		Year:         "2024",
		MediaType:    "tv",
		Season:       &s2,
		TorrentTitle: "Joy.of.Life.S02E01.2160p.WEB-DL",
		Site:         "MTeam",
	})
	subMsg := BuildMessageFromEvent(pluginsdk.EventSubscribeMatched, subPayload, now)
	if !strings.Contains(subMsg.Title, "订阅命中：庆余年 (2024)") {
		t.Fatalf("unexpected subscribe title: %q", subMsg.Title)
	}
	for _, want := range []string{"**类型**：电视剧", "**季数**：第 2 季", "**站点**：MTeam", "**命中资源**：Joy.of.Life.S02E01.2160p.WEB-DL"} {
		if !strings.Contains(subMsg.Text, want) {
			t.Fatalf("expected %q in subscribe text, got:\n%s", want, subMsg.Text)
		}
	}
}

func TestDefaultEventRoutingNoDuplicateStorm(t *testing.T) {
	var sentCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sentCount.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()

	p := NewPlugin()
	p.host = &fakeHostAPI{}
	p.feishu.HTTPClient = rewriteClient(srv)

	_, err := p.Init(context.Background(), nil, pluginsdk.InitRequest{
		PluginID: pluginID,
		Config: configToMap(Config{
			Enabled:        true,
			DedupWindowSec: 8,
			TimeoutSec:     5,
			MaxRetries:     0,
			Bots: []BotConfig{
				{
					ID:         "default-bot",
					Name:       "默认通知群",
					Enabled:    true,
					WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/default",
					Switches:   []string{"全部"},
					// 留空 EventTypes -> 默认仅消费 notice.message
				},
			},
		}),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer p.Stop(context.Background())

	cfg, _ := p.snapshotConfig()
	if len(cfg.Bots) != 1 || len(cfg.Bots[0].EventTypes) != 1 || cfg.Bots[0].EventTypes[0] != pluginsdk.EventNoticeMessage {
		t.Fatalf("expected default event_types=[notice.message], got %+v", cfg.Bots[0].EventTypes)
	}

	// 模拟宿主同时派发底层业务事件 + 聚合后的 notice.message
	s1 := 1
	p.DispatchMessage(context.Background(), BuildMessageFromEvent(pluginsdk.EventTransferComplete, toWirePayload(t, pluginsdk.TransferCompleteEventData{
		Title: "庆余年", Year: "2024", MediaType: "tv", Season: &s1, Success: true,
	}), time.Now()), "", "event")
	p.DispatchMessage(context.Background(), BuildMessageFromEvent(pluginsdk.EventDownloadAdded, toWirePayload(t, pluginsdk.DownloadAddedEventData{
		Title: "庆余年 S01E01", Size: 2048000000, Downloader: "qBittorrent",
	}), time.Now()), "", "event")
	p.DispatchMessage(context.Background(), BuildMessageFromEvent(pluginsdk.EventSubscribeMatched, toWirePayload(t, pluginsdk.SubscribeMatchedEventData{
		Title: "庆余年", TorrentTitle: "S01E01", Site: "MTeam",
	}), time.Now()), "", "event")
	p.DispatchMessage(context.Background(), BuildMessageFromEvent(pluginsdk.EventNoticeMessage, toWirePayload(t, pluginsdk.NoticeMessageEventData{
		MType: "整理入库", Title: "庆余年 第1季 共10集 已入库", Text: "整季聚合入库通知",
	}), time.Now()), "", "event")

	if got := sentCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 delivery from notice.message (no duplicate storm), got %d", got)
	}
}

func TestSSRFValidationAndRedirectBlocked(t *testing.T) {
	blockedURLs := []string{
		"http://127.0.0.1:8080/hook",
		"http://127.0.0.2/hook",
		"http://[::1]:8080/hook",
		"http://localhost/hook",
		"http://api.localhost:3000/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://100.100.100.200/latest/meta-data",
		"http://[fd00:ec2::254]/latest/meta-data",
		"http://[fe80::1]/hook",
		"http://0.0.0.0/hook",
		"http://[::]/hook",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://metadata/latest",
		"http://2130706433/hook",
		"http://2852039166/hook",
		"http://0x7f000001/hook",
		"http://0xa9fea9fe/hook",
		"http://0177.0.0.1/hook",
		"http://0251.0376.0251.0376/hook",
		"http://127.1/hook",
		"http://0/hook",
		"https://user:pass@open.feishu.cn/hook",
		"https://open.feishu.cn/hook#frag",
		"ftp://open.feishu.cn/hook",
	}
	for _, raw := range blockedURLs {
		if err := validateWebhookURL(raw); err == nil {
			t.Errorf("expected SSRF URL %q to be blocked", raw)
		}
	}

	allowedURLs := []string{
		"https://open.feishu.cn/open-apis/bot/v2/hook/abc-123",
		"http://192.168.1.10:8080/feishu-proxy",
		"http://10.0.0.5:3000/hook",
	}
	for _, raw := range allowedURLs {
		if err := validateWebhookURL(raw); err != nil {
			t.Errorf("expected legitimate URL %q allowed, got error: %v", raw, err)
		}
	}

	// 拨号期二次校验同样拒绝回环与云元数据 IP
	for _, dialAddr := range []string{
		"127.0.0.1:80",
		"[::1]:80",
		"169.254.169.254:80",
		"100.100.100.200:80",
		"[fd00:ec2::254]:80",
	} {
		if conn, err := safeFeishuDialContext(context.Background(), "tcp", dialAddr); err == nil {
			_ = conn.Close()
			t.Errorf("expected safeFeishuDialContext to reject %q", dialAddr)
		}
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/evil", http.StatusFound)
	}))
	defer redirectSrv.Close()

	cli := &FeishuClient{HTTPClient: rewriteClient(redirectSrv)}
	res := cli.Send(context.Background(), BotConfig{
		ID:         "r1",
		Name:       "RedirectTest",
		Enabled:    true,
		WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/redirect",
		MsgFormat:  "text",
	}, FeishuMessage{Title: "hello"}, "", 5, 0)
	if res.Success || !strings.Contains(res.Msg, "禁止重定向") {
		t.Fatalf("expected redirect blocked error, got %+v", res)
	}
}

func TestKVGetFailurePreservesPersistedData(t *testing.T) {
	existingHist := []DeliveryRecord{
		{ID: "hist-old-1", Title: "旧推送记录", Success: true},
	}
	existingReqs := []MediaRequestRecord{
		{ID: "req-old-1", Status: "pending", Title: "旧求片", MediaType: "电影", TMDBID: 1001},
	}
	host := &fakeHostAPI{
		kv: map[string]any{
			kvKeyHistory:  existingHist,
			kvKeyRequests: existingReqs,
		},
		kvGetErr: errors.New("permission kv:read not granted yet"),
	}

	p := NewPlugin()
	p.host = host
	_, err := p.Init(context.Background(), nil, pluginsdk.InitRequest{
		PluginID: pluginID,
		Config:   configToMap(DefaultConfig()),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer p.Stop(context.Background())

	// 授权恢复前发生新推送与新求片：不得锁死 loaded，也不得调用 KVSet 覆盖存量数据
	p.appendHistory(context.Background(), DeliveryRecord{ID: "hist-mem-1", Title: "瞬时失败期间新推送", Success: true})
	p.CreateMediaRequest(context.Background(), MediaRequestRecord{ID: "req-mem-1", Title: "瞬时失败期间新求片", MediaType: "电影", TMDBID: 2002})

	host.mu.Lock()
	setCallsDuringErr := host.kvSetCalls
	host.mu.Unlock()
	if setCallsDuringErr != 0 {
		t.Fatalf("expected 0 KVSet calls while KVGet fails, got %d", setCallsDuringErr)
	}

	// 权限恢复后：应重新 KVGet 并将存量记录与内存增量记录合并保存，零丢失
	host.mu.Lock()
	host.kvGetErr = nil
	host.mu.Unlock()

	p.appendHistory(context.Background(), DeliveryRecord{ID: "hist-after-1", Title: "恢复后新推送", Success: true})
	p.CreateMediaRequest(context.Background(), MediaRequestRecord{ID: "req-after-1", Title: "恢复后新求片", MediaType: "电影", TMDBID: 3003})

	hist := p.getHistory(context.Background())
	if len(hist) != 3 {
		t.Fatalf("expected 3 merged history records (old + mem + after), got %d: %+v", len(hist), hist)
	}
	reqs := p.ListMediaRequests(context.Background())
	if len(reqs) != 3 {
		t.Fatalf("expected 3 merged media requests (old + mem + after), got %d: %+v", len(reqs), reqs)
	}
}

func TestTVSubscribeApprovalSeasonDedupAndPendingRetention(t *testing.T) {
	host := &fakeHostAPI{}
	p := NewPlugin()
	p.host = host

	_, err := p.Init(context.Background(), nil, pluginsdk.InitRequest{
		PluginID: pluginID,
		Config: configToMap(Config{
			Enabled:         true,
			InterceptWebSub: true,
		}),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer p.Stop(context.Background())

	// 1. 普通用户提交剧集求片（payload.type="tv", season=2）
	season2 := 2
	dec1, err := p.OnSubscribeIntercept(context.Background(), pluginsdk.SubscribeInterceptRequest{
		Username: "alice",
		Season:   &season2,
		Payload: map[string]any{
			"name":   "三体",
			"year":   "2024",
			"type":   "tv",
			"tmdbid": float64(108545),
			"season": float64(2),
		},
	})
	if err != nil || dec1.Allow {
		t.Fatalf("expected TV request intercepted, got dec=%+v err=%v", dec1, err)
	}
	reqID1, _ := dec1.ModifiedPayload["request_id"].(string)
	if reqID1 == "" {
		t.Fatalf("expected request_id in ModifiedPayload, got %+v", dec1.ModifiedPayload)
	}

	// 2. 同剧同季重复求片去重，复用原单号
	decDup, err := p.OnSubscribeIntercept(context.Background(), pluginsdk.SubscribeInterceptRequest{
		Username: "bob",
		Payload: map[string]any{
			"name":   "三体",
			"year":   "2024",
			"type":   "电视剧",
			"tmdbid": float64(108545),
			"season": float64(2),
		},
	})
	if err != nil || decDup.Allow || decDup.ModifiedPayload["request_id"] != reqID1 || decDup.ModifiedPayload["deduplicated"] != true {
		t.Fatalf("expected duplicate TV request deduplicated to %s, got %+v", reqID1, decDup)
	}

	// 3. 写入超过 200 条已处理审批单，不得挤掉早期 pending 审批单
	for i := 0; i < maxRequestRecords+15; i++ {
		p.CreateMediaRequest(context.Background(), MediaRequestRecord{
			ID:        fmt.Sprintf("req-done-%d", i),
			Status:    "approved",
			Title:     fmt.Sprintf("已处理影片-%d", i),
			MediaType: "电影",
			TMDBID:    50000 + i,
		})
	}
	allReqs := p.ListMediaRequests(context.Background())
	foundPending := false
	for _, r := range allReqs {
		if r.ID == reqID1 {
			foundPending = true
			if r.MediaType != "电视剧" || r.Season != 2 {
				t.Fatalf("expected normalized MediaType=电视剧 Season=2, got %+v", r)
			}
			break
		}
	}
	if !foundPending {
		t.Fatalf("early pending request %s was evicted by processed records!", reqID1)
	}

	// 4. 审批通过时应正确传递 Type="电视剧" 且 Season=2
	rec, _, ok := p.ReviewMediaRequest(context.Background(), reqID1, true, "admin", "准予订阅")
	if !ok || rec.Status != "approved" {
		t.Fatalf("ReviewMediaRequest failed: ok=%v rec=%+v", ok, rec)
	}
	if len(host.addedSub) != 1 {
		t.Fatalf("expected 1 AddSubscribe call, got %d", len(host.addedSub))
	}
	subReq := host.addedSub[0]
	if subReq.Type != "电视剧" || subReq.Season == nil || *subReq.Season != 2 || !subReq.SkipIntercept {
		t.Fatalf("AddSubscribe lost TV type or season: %+v", subReq)
	}
}

func TestClearSecretAndDisabledBotTargetedSend(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		payloads = append(payloads, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()

	p := NewPlugin()
	p.host = &fakeHostAPI{}
	p.feishu.HTTPClient = rewriteClient(srv)

	_, err := p.Init(context.Background(), nil, pluginsdk.InitRequest{
		PluginID: pluginID,
		Config: configToMap(Config{
			Enabled:    true,
			TimeoutSec: 5,
			MaxRetries: 0,
			Bots: []BotConfig{
				{
					ID:         "bot-sec",
					Name:       "加签群",
					Enabled:    true,
					WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/sec",
					Secret:     "old-secret",
					MsgFormat:  "text",
				},
			},
		}),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer p.Stop(context.Background())

	// 1. 通过 clear_secret=true 清空已保存密钥
	clearBody, _ := json.Marshal(Config{
		Enabled: true,
		Bots: []BotConfig{
			{
				ID:          "bot-sec",
				Name:        "加签群",
				Enabled:     true,
				WebhookURL:  "https://open.feishu.cn/open-apis/bot/v2/hook/sec",
				ClearSecret: true,
				MsgFormat:   "text",
			},
		},
	})
	resp := p.handleRoute(context.Background(), http.MethodPost, "/config", clearBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear secret config save failed: %s", string(resp.Body))
	}
	cfg, _ := p.snapshotConfig()
	if cfg.Bots[0].Secret != "" || cfg.Bots[0].HasSecret {
		t.Fatalf("expected secret cleared, got %+v", cfg.Bots[0])
	}

	// 验证清空后发送的载荷不包含 sign / timestamp
	wfBody, _ := json.Marshal(map[string]any{"bot_id": "bot-sec", "title": "无密钥测试", "text": "hello"})
	wfResp := p.handleRoute(context.Background(), http.MethodPost, "/mcp/send_message", wfBody)
	if wfResp.StatusCode != http.StatusOK || !strings.Contains(string(wfResp.Body), `"success":true`) {
		t.Fatalf("expected mcp send ok, got: %s", string(wfResp.Body))
	}
	mu.Lock()
	if len(payloads) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}
	if _, hasSign := payloads[0]["sign"]; hasSign {
		mu.Unlock()
		t.Fatalf("expected no sign after clearing secret, got %+v", payloads[0])
	}
	mu.Unlock()

	// 2. 停用机器人后，工作流与 MCP 指定 bot_id 不得绕过停用状态发送
	disableBody, _ := json.Marshal(Config{
		Enabled: true,
		Bots: []BotConfig{
			{
				ID:         "bot-sec",
				Name:       "加签群",
				Enabled:    false,
				WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/sec",
				MsgFormat:  "text",
			},
		},
	})
	p.handleRoute(context.Background(), http.MethodPost, "/config", disableBody)

	wfDisabled := p.handleRoute(context.Background(), http.MethodPost, "/workflow/send_message", wfBody)
	mcpDisabled := p.handleRoute(context.Background(), http.MethodPost, "/mcp/send_message", wfBody)
	if strings.Contains(string(wfDisabled.Body), `"success":true`) || strings.Contains(string(mcpDisabled.Body), `"success":true`) {
		t.Fatalf("disabled bot should not be sent via targeted workflow/mcp: wf=%s mcp=%s", string(wfDisabled.Body), string(mcpDisabled.Body))
	}
	mu.Lock()
	gotCount := len(payloads)
	mu.Unlock()
	if gotCount != 1 {
		t.Fatalf("expected no additional HTTP delivery for disabled bot, got total %d", gotCount)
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
	p.feishu.HTTPClient = rewriteClient(srv)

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
					WebhookURL:   "https://open.feishu.cn/open-apis/bot/v2/hook/movie",
					Secret:       "sec-123",
					MsgFormat:    "interactive",
					CardTemplate: "auto",
					Switches:     []string{"整理入库", "求片审批"},
					EventTypes:   []string{"notice.message"},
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
		EventType: pluginsdk.EventNoticeMessage,
		MType:     "整理入库",
		Title:     "入库完成：沙丘 (2021)",
		Text:      "4K HDR",
	}, "", "event")
	if sent != 1 || failed != 0 || attempts.Load() != 2 {
		t.Fatalf("expected sent=1 failed=0 attempts=2, got sent=%d failed=%d attempts=%d", sent, failed, attempts.Load())
	}

	// 3. Dedup skips identical event within window
	sent2, _, _ := p.DispatchMessage(context.Background(), FeishuMessage{
		EventType: pluginsdk.EventNoticeMessage,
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
		Payload:  map[string]any{"name": "星际穿越", "year": "2014", "type": "movie", "tmdbid": float64(157336)},
	})
	if err != nil || dec.Allow {
		t.Fatalf("expected normal user intercepted, got %+v err=%v", dec, err)
	}

	reqs := p.ListMediaRequests(context.Background())
	if len(reqs) != 1 || reqs[0].Status != "pending" || reqs[0].MediaType != "电影" {
		t.Fatalf("expected 1 normalized pending movie request, got %+v", reqs)
	}

	rec, _, ok := p.ReviewMediaRequest(context.Background(), reqs[0].ID, true, "admin", "approved")
	if !ok || rec.Status != "approved" || len(host.addedSub) != 1 || !host.addedSub[0].SkipIntercept {
		t.Fatalf("approval failed: ok=%v rec=%+v added=%+v", ok, rec, host.addedSub)
	}
}
