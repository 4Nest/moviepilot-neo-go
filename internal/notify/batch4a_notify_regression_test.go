package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// H20-R08-04 回归：Webhook 渠道正确解析并应用 WEBHOOK_METHOD（白名单 GET/POST/PUT/PATCH）
// 与 WEBHOOK_HEADERS（多行文本与 JSON，过滤 CRLF/非法名/Host/Content-Length 等危险头）。
func TestBatch4A_R08_04_WebhookMethodHeadersAndSecurityValidation(t *testing.T) {
	ctx := context.Background()

	// 1. ParseWebhookHeaders 多行文本 + 危险头与非法输入过滤
	parsed := ParseWebhookHeaders("Authorization: Bearer test-token\nX-Custom-Auth: val-1\nHost: evil.example.com\nContent-Length: 999\nTransfer-Encoding: chunked\nBad Header: nope\nX-Blank-Line-OK: yes")
	if parsed["Authorization"] != "Bearer test-token" {
		t.Fatalf("Authorization 解析失败: %+v", parsed)
	}
	if parsed["X-Custom-Auth"] != "val-1" || parsed["X-Blank-Line-Ok"] != "yes" {
		t.Fatalf("自定义头解析异常: %+v", parsed)
	}
	for _, blocked := range []string{"Host", "Content-Length", "Transfer-Encoding", "Bad Header"} {
		if _, exists := parsed[blocked]; exists {
			t.Fatalf("危险或非法 Header %q 不应被保留: %+v", blocked, parsed)
		}
	}

	// JSON 格式解析与 CRLF 注入拦截
	parsedJSON := ParseWebhookHeaders(`{"X-Api-Key":"k-123","X-Inject":"ok\r\nX-Evil: 1","Connection":"close"}`)
	if parsedJSON["X-Api-Key"] != "k-123" {
		t.Fatalf("JSON Header 解析失败: %+v", parsedJSON)
	}
	if _, exists := parsedJSON["X-Inject"]; exists {
		t.Fatalf("含 CRLF 的 Header 值必须被拦截: %+v", parsedJSON)
	}
	if _, exists := parsedJSON["Connection"]; exists {
		t.Fatalf("Connection 逐跳头必须被拦截: %+v", parsedJSON)
	}

	// 2. 实际发起 GET / PUT 请求并校验方法、Query/Body 与自定义头
	type capture struct {
		method      string
		rawQuery    string
		queryTitle  string
		queryKeep   string
		auth        string
		customAuth  string
		contentType string
		host        string
		body        string
	}
	var (
		mu   sync.Mutex
		caps []capture
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		caps = append(caps, capture{
			method:      r.Method,
			rawQuery:    r.URL.RawQuery,
			queryTitle:  r.URL.Query().Get("title"),
			queryKeep:   r.URL.Query().Get("existing"),
			auth:        r.Header.Get("Authorization"),
			customAuth:  r.Header.Get("X-Custom-Auth"),
			contentType: r.Header.Get("Content-Type"),
			host:        r.Host,
			body:        string(raw),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok-1"}`))
	}))
	defer srv.Close()

	// GET 模式：保留原 query 参数 + 附带通知字段，不强加 application/json，携带自定义鉴权头且禁止伪造 Host
	getCli := NewAppPushClient(AppPushConfig{
		Name:      "wh-get",
		Provider:  AppPushProviderWebhook,
		ServerURL: srv.URL + "/hook?existing=keepme",
		Method:    "get",
		Headers: map[string]string{
			"Authorization": "CustomAuth 123",
			"X-Custom-Auth": "token-get",
			"Host":          "spoof.example.com",
		},
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if id, err := getCli.Send(ctx, domain.NotificationMessage{
		MType: "资源下载",
		Title: "GET通知标题",
		Text:  "GET通知内容",
	}); err != nil || id != "ok-1" {
		t.Fatalf("GET Webhook 发送失败: id=%q err=%v", id, err)
	}

	// PUT 模式：发送 JSON body 与自定义头
	putCli := NewAppPushClient(AppPushConfig{
		Name:      "wh-put",
		Provider:  AppPushProviderWebhook,
		ServerURL: srv.URL + "/hook",
		Method:    "PUT",
		Headers: map[string]string{
			"X-Custom-Auth": "token-put",
		},
		TokenOrKey:          "fallback-bearer",
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if _, err := putCli.Send(ctx, domain.NotificationMessage{
		MType: "整理入库",
		Title: "PUT通知标题",
		Text:  "PUT通知内容",
	}); err != nil {
		t.Fatalf("PUT Webhook 发送失败: %v", err)
	}

	// 非法方法白名单拦截
	badCli := NewAppPushClient(AppPushConfig{
		Name:                "wh-bad",
		Provider:            AppPushProviderWebhook,
		ServerURL:           srv.URL + "/hook",
		Method:              "TRACE",
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if _, err := badCli.Send(ctx, domain.NotificationMessage{Title: "bad", Text: "method"}); err == nil || !strings.Contains(err.Error(), "不支持的 Webhook 请求方法") {
		t.Fatalf("非法方法 TRACE 必须被白名单拒绝，实际 err=%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(caps) != 2 {
		t.Fatalf("期望服务端收到 2 次合法请求，实际=%d", len(caps))
	}

	gotGet := caps[0]
	if gotGet.method != http.MethodGet {
		t.Fatalf("GET Webhook 方法错误: got=%s", gotGet.method)
	}
	if gotGet.queryKeep != "keepme" || gotGet.queryTitle != "GET通知标题" {
		t.Fatalf("GET Webhook query 参数异常: raw=%q keep=%q title=%q", gotGet.rawQuery, gotGet.queryKeep, gotGet.queryTitle)
	}
	if gotGet.auth != "CustomAuth 123" || gotGet.customAuth != "token-get" {
		t.Fatalf("GET Webhook 自定义头丢失: auth=%q custom=%q", gotGet.auth, gotGet.customAuth)
	}
	if gotGet.contentType != "" || gotGet.body != "" {
		t.Fatalf("GET Webhook 不应发送 JSON body 或强加 Content-Type: ct=%q body=%q", gotGet.contentType, gotGet.body)
	}
	if strings.Contains(gotGet.host, "spoof.example.com") {
		t.Fatalf("危险 Host 头不应覆盖真实 Host: %q", gotGet.host)
	}

	gotPut := caps[1]
	if gotPut.method != http.MethodPut || gotPut.auth != "Bearer fallback-bearer" || gotPut.customAuth != "token-put" {
		t.Fatalf("PUT Webhook 请求形态异常: %+v", gotPut)
	}
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(gotPut.body), &bodyMap); err != nil || bodyMap["title"] != "PUT通知标题" {
		t.Fatalf("PUT Webhook JSON body 异常: err=%v body=%q", err, gotPut.body)
	}
}

type stubNamedDriver struct {
	name  string
	label string
	onHit func(label string)
}

func (s *stubNamedDriver) Name() string { return s.name }
func (s *stubNamedDriver) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	if s.onHit != nil {
		s.onHit(s.label)
	}
	return s.label, nil
}
func (s *stubNamedDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }

// H20-R08-07 回归（Dispatcher 层）：ReplaceAllWithScopes 遇到不区分大小写的重名驱动时，
// 禁止静默覆盖先注册渠道，必须为后续重名驱动分配隔离键（name#2），保证两者均可独立投递。
func TestBatch4A_R08_07_DispatcherReplaceAllIsolatesDuplicateKeys(t *testing.T) {
	ctx := context.Background()
	disp := NewDispatcher(QueueOptions{MaxRetries: -1, BaseRetryDelay: time.Millisecond})
	defer disp.Close(context.Background())

	var (
		mu   sync.Mutex
		hits []string
	)
	record := func(label string) {
		mu.Lock()
		hits = append(hits, label)
		mu.Unlock()
	}

	first := &stubNamedDriver{name: "NotifyBot", label: "FIRST", onHit: record}
	second := &stubNamedDriver{name: "notifybot", label: "SECOND", onHit: record}

	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: first, Type: "telegram"},
		{Driver: second, Type: "telegram"},
	}, nil)

	chans := disp.Channels()
	if len(chans) != 2 {
		t.Fatalf("重名渠道不得静默覆盖，期望 2 个独立渠道键，实际=%v", chans)
	}

	// 定向发给 NotifyBot -> 必须命中先注册的 FIRST
	if id, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "NotifyBot",
		Title:   "first-only",
		Text:    "hello",
	}); err != nil || delivered != 1 || id != "FIRST" {
		t.Fatalf("定向发送 NotifyBot 应命中先注册渠道 FIRST: id=%q delivered=%d err=%v", id, delivered, err)
	}

	// 定向发给隔离键 notifybot#2 -> 必须命中第二个渠道 SECOND
	if id, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "notifybot#2",
		Title:   "second-only",
		Text:    "hello",
	}); err != nil || delivered != 1 || id != "SECOND" {
		t.Fatalf("定向发送隔离键 notifybot#2 应命中 SECOND: id=%q delivered=%d err=%v", id, delivered, err)
	}

	// 广播发送 -> 两个渠道均收到
	mu.Lock()
	hits = nil
	mu.Unlock()
	if _, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Title: "broadcast",
		Text:  "all",
	}); err != nil || delivered != 2 {
		t.Fatalf("广播发送应送达全部 2 个渠道: delivered=%d err=%v", delivered, err)
	}
	mu.Lock()
	gotBroadcast := append([]string(nil), hits...)
	mu.Unlock()
	if len(gotBroadcast) != 2 {
		t.Fatalf("广播命中记录异常: %v", gotBroadcast)
	}
}
