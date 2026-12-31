package notify

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestTelegramClient_PollTransportIsolatedFromSendTransport(t *testing.T) {
	proxyURL, err := url.Parse("http://127.0.0.1:7890")
	if err != nil {
		t.Fatal(err)
	}
	sendTr := http.DefaultTransport.(*http.Transport).Clone()
	sendTr.IdleConnTimeout = 90 * time.Second
	sendTr.Proxy = http.ProxyURL(proxyURL)

	tg := NewTelegramClient(TelegramConfig{
		Name:          "tg-isolated-tr",
		BotToken:      "123456:ISO_TOKEN",
		DefaultChatID: "10001",
		HTTPClient: &http.Client{
			Timeout:   25 * time.Second,
			Transport: sendTr,
		},
	})
	defer tg.CloseIdleConnections()

	pollTr, ok := tg.pollClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("期望 pollClient.Transport 为 *http.Transport，实际=%T", tg.pollClient.Transport)
	}
	if pollTr == sendTr {
		t.Fatalf("pollClient 必须持有独立的 *http.Transport 实例，不能与发送端共享连接池")
	}
	if pollTr.IdleConnTimeout != telegramIdleConnTimeout {
		t.Fatalf("期望 pollClient IdleConnTimeout=%v，实际=%v", telegramIdleConnTimeout, pollTr.IdleConnTimeout)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://api.telegram.org/bot123/getUpdates", nil)
	gotProxy, perr := pollTr.Proxy(req)
	if perr != nil || gotProxy == nil || gotProxy.String() != proxyURL.String() {
		t.Fatalf("pollClient 克隆后必须保留原代理配置，实际 proxy=%v err=%v", gotProxy, perr)
	}
}

func TestTelegramClient_GetUpdatesDisconnectNotAmbiguousAndSanitized(t *testing.T) {
	const secretToken = "998877:SECRET_POLL_TOKEN"

	t.Run("getUpdates_disconnect_returns_plain_sanitized_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hijackAndCloseAfterRead(w, r)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name:          "tg-poll-eof",
			BotToken:      secretToken,
			DefaultChatID: "10001",
			APIBaseURL:    srv.URL,
			HTTPClient:    srv.Client(),
		})
		defer tg.CloseIdleConnections()

		_, err := tg.PollOnce(context.Background(), 0, TelegramInteractionHandler{})
		if err == nil {
			t.Fatalf("期望 PollOnce 断连返回错误")
		}
		if isAmbiguousDeliveryError(err) {
			t.Fatalf("只读 getUpdates 断连不应误判为 AmbiguousDeliveryError: %v", err)
		}
		if strings.Contains(err.Error(), "通知投递结果不明") {
			t.Fatalf("getUpdates 错误文案不应包含“通知投递结果不明”: %s", err.Error())
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("getUpdates 错误文案泄露了 botToken: %s", err.Error())
		}
	})

	t.Run("sendPhoto_disconnect_still_ambiguous_and_no_fallback", func(t *testing.T) {
		var photoCalls, textCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
				photoCalls.Add(1)
				hijackAndCloseAfterRead(w, r)
			case strings.HasSuffix(r.URL.Path, "/sendMessage"):
				textCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":777}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name:               "tg-photo-eof",
			BotToken:           secretToken,
			DefaultChatID:      "10001",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: false,
			HTTPClient:         srv.Client(),
		})
		defer tg.CloseIdleConnections()

		_, err := tg.Send(context.Background(), domain.NotificationMessage{
			Title:     "入库通知",
			Text:      "第一序列",
			ImageData: samplePNGBytes,
			ImageName: "poster.png",
		})
		if !isAmbiguousDeliveryError(err) {
			t.Fatalf("sendPhoto 写后断连必须保持 AmbiguousDeliveryError，实际=%T %v", err, err)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("sendPhoto 错误文案泄露了 botToken: %s", err.Error())
		}
		if photoCalls.Load() != 1 || textCalls.Load() != 0 {
			t.Fatalf("期望 sendPhoto=1 sendMessage=0，实际 photo=%d msg=%d", photoCalls.Load(), textCalls.Load())
		}
	})
}

func TestTelegramClient_CoverHTTPClientProxyIsolationAndSSRF(t *testing.T) {
	var (
		proxyHits      atomic.Int32
		photoMultipart atomic.Bool
	)
	// 本地模拟 HTTP 代理：直接返回合法 PNG，无需外网或本地 DNS 解析 poster.invalid-example.test
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer mockProxy.Close()

	// 模拟 Telegram 自定义反代（直连，不走代理）
	mockTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendPhoto") {
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `name="photo"`) {
					photoMultipart.Store(true)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":512}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockTG.Close()

	proxyURL, err := url.Parse(mockProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	directTGTr := http.DefaultTransport.(*http.Transport).Clone()
	directTGTr.Proxy = nil

	coverTr := http.DefaultTransport.(*http.Transport).Clone()
	coverTr.Proxy = http.ProxyURL(proxyURL)

	tg := NewTelegramClient(TelegramConfig{
		Name:               "tg-cover-proxy",
		BotToken:           "123456:COVER_PROXY_TOK",
		DefaultChatID:      "10001",
		APIBaseURL:         mockTG.URL,
		RichMessageEnabled: false,
		AllowPrivateCover:  false, // 生产默认开启 SSRF 防护
		HTTPClient:         &http.Client{Timeout: 5 * time.Second, Transport: directTGTr},
		CoverHTTPClient:    &http.Client{Timeout: 5 * time.Second, Transport: coverTr},
	})
	defer tg.CloseIdleConnections()

	// 1. 合法外网域名：应通过 CoverHTTPClient 走代理成功抓取并 multipart 上传，跳过本地 DNS 解析
	id, err := tg.Send(context.Background(), domain.NotificationMessage{
		Title: "封面代理抓取测试",
		Text:  "自定义反代直连 + 封面走系统代理",
		Image: "http://poster.invalid-example.test/t/p/w500/demo.png",
	})
	if err != nil || id != "512" {
		t.Fatalf("期望发送成功 id=512，实际 id=%q err=%v", id, err)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("期望封面请求经由 CoverHTTPClient 代理命中 1 次，实际=%d", proxyHits.Load())
	}
	if !photoMultipart.Load() {
		t.Fatalf("期望抓取到封面字节后以 multipart/form-data 上传 sendPhoto")
	}

	// 2. 代理模式下私网字面 IP 与非 80/443 端口仍必须被 SSRF 拦下（代理 0 新增命中）
	for _, blockedURL := range []string{
		"http://127.0.0.1/secret.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost/admin.png",
		"http://poster.invalid-example.test:8080/nonstd.png",
	} {
		data, _, _ := tg.fetchCoverImage(context.Background(), blockedURL)
		if len(data) != 0 {
			t.Fatalf("代理模式下应拦截 SSRF URL %q，却返回了 %d 字节", blockedURL, len(data))
		}
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("被 SSRF 拦截的 URL 不应到达代理，实际 proxyHits=%d", proxyHits.Load())
	}

	// 3. CoverHTTPClient 代理错误时必须 Fail-Closed，绝不降级直连
	var directHits atomic.Int32
	directImgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer directImgSrv.Close()

	badProxyTr := http.DefaultTransport.(*http.Transport).Clone()
	badProxyTr.Proxy = func(*http.Request) (*url.URL, error) {
		return nil, errors.New("invalid proxy")
	}
	tgBadProxy := NewTelegramClient(TelegramConfig{
		BotToken:          "123456:BAD_PROXY",
		DefaultChatID:     "10001",
		APIBaseURL:        mockTG.URL,
		AllowPrivateCover: true,
		HTTPClient:        mockTG.Client(),
		CoverHTTPClient:   &http.Client{Timeout: 5 * time.Second, Transport: badProxyTr},
	})
	defer tgBadProxy.CloseIdleConnections()

	if data, _, _ := tgBadProxy.fetchCoverImage(context.Background(), directImgSrv.URL+"/a.png"); len(data) != 0 || directHits.Load() != 0 {
		t.Fatalf("非法代理配置必须 Fail-Closed 禁止降级直连，data=%d directHits=%d", len(data), directHits.Load())
	}
}

func TestTelegramClient_RichCircuitExponentialBackoffAndReset(t *testing.T) {
	var (
		mu          sync.Mutex
		now         = time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
		supportRich atomic.Bool
		richCalls   atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
			richCalls.Add(1)
			if supportRich.Load() {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":900}}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"Not Found"}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":100}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tg := NewTelegramClient(TelegramConfig{
		BotToken:           "123456:BACKOFF_TOK",
		DefaultChatID:      "10001",
		APIBaseURL:         srv.URL,
		RichMessageEnabled: true,
		HTTPClient:         srv.Client(),
	})
	defer tg.CloseIdleConnections()
	tg.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	expectedCooldowns := []time.Duration{
		10 * time.Minute,
		30 * time.Minute,
		2 * time.Hour,
		6 * time.Hour,
		6 * time.Hour, // 封顶 6h
	}
	for i, want := range expectedCooldowns {
		if _, err := tg.Send(context.Background(), domain.NotificationMessage{Title: "t", Text: "b"}); err != nil {
			t.Fatalf("round %d send failed: %v", i+1, err)
		}
		if int(richCalls.Load()) != i+1 {
			t.Fatalf("round %d: expected richCalls=%d got=%d", i+1, i+1, richCalls.Load())
		}
		advance(want - time.Second)
		if !tg.IsRichCircuitOpen() {
			t.Fatalf("round %d: expected circuit still open at %v-1s", i+1, want)
		}
		advance(2 * time.Second)
		if tg.IsRichCircuitOpen() {
			t.Fatalf("round %d: expected circuit closed after %v", i+1, want)
		}
	}

	// 网关恢复支持后成功一次 -> 立即清零连续退避计数
	supportRich.Store(true)
	if id, err := tg.Send(context.Background(), domain.NotificationMessage{Title: "ok", Text: "rich"}); err != nil || id != "900" {
		t.Fatalf("expected rich success id=900, got id=%q err=%v", id, err)
	}

	// 再次 404 时应回到基础 10 分钟冷却，而非停留在 6 小时
	supportRich.Store(false)
	if _, err := tg.Send(context.Background(), domain.NotificationMessage{Title: "again", Text: "b"}); err != nil {
		t.Fatalf("send after reset failed: %v", err)
	}
	advance(10*time.Minute + time.Second)
	if tg.IsRichCircuitOpen() {
		t.Fatalf("Rich 成功后重置退避计数，再次 404 应只冷却 10 分钟")
	}
}
