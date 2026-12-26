package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func batch7cCloseConnAfterFullRead(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	_, _ = io.Copy(io.Discard, r.Body)
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("response writer does not support Hijacker")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Fatalf("hijack failed: %v", err)
	}
	_ = conn.Close()
}

// H10-R26-07: Dispatcher 替换/注销通知驱动时应安全关闭旧驱动空闲连接池。
func TestBatch7C_R26_07_DispatcherReplaceAndUnregisterCloseIdleConns(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	srv1Conns := make(map[net.Conn]http.ConnState)
	srv1 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok1","expires_in":7200}`))
		case "/cgi-bin/message/send":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"msg1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv1.Config.ConnState = func(c net.Conn, st http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if st == http.StateClosed || st == http.StateHijacked {
			delete(srv1Conns, c)
		} else {
			srv1Conns[c] = st
		}
	}
	srv1.Start()
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok2","expires_in":7200,"msgid":"msg2"}`))
	}))
	defer srv2.Close()

	tr1 := &http.Transport{IdleConnTimeout: 90 * time.Second}
	defer tr1.CloseIdleConnections()
	hc1 := &http.Client{Timeout: 5 * time.Second, Transport: tr1}

	tr2 := &http.Transport{IdleConnTimeout: 90 * time.Second}
	defer tr2.CloseIdleConnections()
	hc2 := &http.Client{Timeout: 5 * time.Second, Transport: tr2}

	drv1 := NewWeComClient(WeComConfig{
		Name:       "wecom-main",
		CorpID:     "corp1",
		AppSecret:  "sec1",
		AgentID:    1001,
		ProxyURL:   srv1.URL,
		HTTPClient: hc1,
	})
	drv2 := NewWeComClient(WeComConfig{
		Name:       "wecom-main",
		CorpID:     "corp1",
		AppSecret:  "sec1",
		AgentID:    1001,
		ProxyURL:   srv2.URL,
		HTTPClient: hc2,
	})

	disp := NewDispatcher(QueueOptions{Capacity: 16})
	disp.Start(ctx)
	defer func() { _ = disp.Close(context.Background()) }()

	disp.Register(drv1)
	if _, err := disp.Send(ctx, domain.NotificationMessage{
		Channel: "wecom-main",
		Title:   "test",
		Text:    "hello",
	}); err != nil {
		t.Fatalf("send via drv1 failed: %v", err)
	}

	mu.Lock()
	idleBefore := len(srv1Conns)
	mu.Unlock()
	if idleBefore == 0 {
		t.Fatalf("expected active/idle conn on srv1 before ReplaceAllWithScopes")
	}

	disp.ReplaceAllWithScopes([]ChannelRegistration{{Driver: drv2, Type: "wechat"}}, nil)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		rem := len(srv1Conns)
		mu.Unlock()
		if rem == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	idleAfter := len(srv1Conns)
	mu.Unlock()
	if idleAfter != 0 {
		t.Fatalf("expected replaced drv1 idle connections to be closed, got %d remaining", idleAfter)
	}

	// 验证 Unregister 同样释放 AppPush 空闲连接
	var appMu sync.Mutex
	appConns := make(map[net.Conn]http.ConnState)
	appSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"ok"}`)
	}))
	appSrv.Config.ConnState = func(c net.Conn, st http.ConnState) {
		appMu.Lock()
		defer appMu.Unlock()
		if st == http.StateClosed || st == http.StateHijacked {
			delete(appConns, c)
		} else {
			appConns[c] = st
		}
	}
	appSrv.Start()
	defer appSrv.Close()

	appTr := &http.Transport{IdleConnTimeout: 90 * time.Second}
	defer appTr.CloseIdleConnections()
	appDrv := NewAppPushClient(AppPushConfig{
		Name:                "bark-idle",
		Provider:            AppPushProviderBark,
		ServerURL:           appSrv.URL,
		TokenOrKey:          "key1",
		AllowPrivateNetwork: true,
		HTTPClient:          &http.Client{Timeout: 5 * time.Second, Transport: appTr},
	})
	disp.Register(appDrv)
	if _, err := disp.Send(ctx, domain.NotificationMessage{
		Channel: "bark-idle",
		Title:   "t",
		Text:    "b",
	}); err != nil {
		t.Fatalf("apppush send failed: %v", err)
	}
	disp.Unregister("bark-idle")

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		appMu.Lock()
		rem := len(appConns)
		appMu.Unlock()
		if rem == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	appMu.Lock()
	appRem := len(appConns)
	appMu.Unlock()
	if appRem != 0 {
		t.Fatalf("expected unregistered AppPush idle connections to be closed, got %d remaining", appRem)
	}
}

// H10-R26-10: 企微发送已写出请求后连接断开必须返回 AmbiguousDeliveryError 阻止队列重试；写前失败则可安全重试。
func TestBatch7C_R26_10_WeComPostWriteDropReturnsAmbiguousNoRetry(t *testing.T) {
	t.Run("post_write_drop_is_ambiguous_and_not_retried", func(t *testing.T) {
		var sendHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/cgi-bin/gettoken" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"secret-tok-1","expires_in":7200}`)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/cgi-bin/message/send") {
				sendHits.Add(1)
				batch7cCloseConnAfterFullRead(t, w, r)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		wc := NewWeComClient(WeComConfig{
			Name:          "wecom-ambig",
			CorpID:        "corp",
			AppSecret:     "secret",
			AgentID:       1,
			ProxyURL:      srv.URL,
			DefaultToUser: "@all",
			MsgType:       "text",
			HTTPClient:    &http.Client{Timeout: 5 * time.Second},
		})
		d := NewDispatcher(QueueOptions{MaxRetries: 2, BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond})
		_, err := d.sendWithRetry(context.Background(), wc, domain.NotificationMessage{Title: "T", Text: "B"})
		if err == nil {
			t.Fatal("expected error on post-write connection drop")
		}
		if !isAmbiguousDeliveryError(err) {
			t.Fatalf("expected AmbiguousDeliveryError, got %T: %v", err, err)
		}
		if strings.Contains(err.Error(), "secret-tok-1") {
			t.Fatalf("error leaked access_token: %v", err)
		}
		if got := sendHits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 /message/send attempt (no duplicate retry), got %d", got)
		}
	})

	t.Run("pre_write_dial_error_remains_retryable", func(t *testing.T) {
		var attempts atomic.Int32
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/cgi-bin/gettoken") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok","access_token":"tok-dial","expires_in":7200}`)),
				}, nil
			}
			n := attempts.Add(1)
			if n == 1 {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok","msgid":"m-ok"}`)),
			}, nil
		})
		wc := NewWeComClient(WeComConfig{
			Name:       "wecom-retry",
			CorpID:     "corp",
			AppSecret:  "secret",
			AgentID:    1,
			ProxyURL:   "https://example.invalid",
			MsgType:    "text",
			HTTPClient: &http.Client{Transport: tr},
		})
		d := NewDispatcher(QueueOptions{MaxRetries: 2, BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond})
		id, err := d.sendWithRetry(context.Background(), wc, domain.NotificationMessage{Title: "T", Text: "B"})
		if err != nil || id != "m-ok" {
			t.Fatalf("expected pre-write dial error to retry and succeed, id=%q err=%v", id, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected 2 send attempts, got %d", attempts.Load())
		}
	})
}

// H10-R26-11: AppPush 写后断连必须返回 AmbiguousDeliveryError 阻止队列重试；写前失败仍可安全重试。
func TestBatch7C_R26_11_AppPushPostWriteDropReturnsAmbiguousNoRetry(t *testing.T) {
	t.Run("post_write_drop_is_ambiguous_and_not_retried", func(t *testing.T) {
		var pushHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/push" {
				pushHits.Add(1)
				batch7cCloseConnAfterFullRead(t, w, r)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		ap := NewAppPushClient(AppPushConfig{
			Name:                "bark-ambig",
			Provider:            AppPushProviderBark,
			ServerURL:           srv.URL,
			TokenOrKey:          "bark-secret-token",
			AllowPrivateNetwork: true,
			HTTPClient:          &http.Client{Timeout: 5 * time.Second},
		})
		d := NewDispatcher(QueueOptions{MaxRetries: 2, BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond})
		_, err := d.sendWithRetry(context.Background(), ap, domain.NotificationMessage{Title: "T", Text: "B"})
		if err == nil {
			t.Fatal("expected error after post-write drop")
		}
		if !isAmbiguousDeliveryError(err) {
			t.Fatalf("expected AmbiguousDeliveryError, got %T: %v", err, err)
		}
		if strings.Contains(err.Error(), "bark-secret-token") {
			t.Fatalf("error leaked token: %v", err)
		}
		if got := pushHits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 /push attempt, got %d", got)
		}
	})

	t.Run("pre_write_error_remains_retryable", func(t *testing.T) {
		var attempts atomic.Int32
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"ok-2"}`)),
			}, nil
		})
		ap := NewAppPushClient(AppPushConfig{
			Name:                "bark-retry",
			Provider:            AppPushProviderBark,
			ServerURL:           "https://example.invalid",
			TokenOrKey:          "key1",
			AllowPrivateNetwork: true,
			HTTPClient:          &http.Client{Transport: tr},
		})
		d := NewDispatcher(QueueOptions{MaxRetries: 2, BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond})
		id, err := d.sendWithRetry(context.Background(), ap, domain.NotificationMessage{Title: "T", Text: "B"})
		if err != nil || id != "ok-2" {
			t.Fatalf("expected retry success, id=%q err=%v", id, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts.Load())
		}
	})
}

// H10-R26-12: AppPush HTTP 200 响应体截断不得静默返回 nil，必须上报 AmbiguousDeliveryError 且不重发。
func TestBatch7C_R26_12_AppPushTruncated2xxReturnsError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/push" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("no hijacker")
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		_, _ = fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 200\r\nConnection: close\r\n\r\n{\"code\":2")
		_ = rw.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	ap := NewAppPushClient(AppPushConfig{
		Name:                "bark-trunc",
		Provider:            AppPushProviderBark,
		ServerURL:           srv.URL,
		TokenOrKey:          "device-key",
		AllowPrivateNetwork: true,
		HTTPClient:          &http.Client{Timeout: 5 * time.Second},
	})
	d := NewDispatcher(QueueOptions{MaxRetries: 2, BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond})
	_, err := d.sendWithRetry(context.Background(), ap, domain.NotificationMessage{Title: "T", Text: "B"})
	if err == nil {
		t.Fatal("expected error for truncated 200 response body, got nil")
	}
	if !isAmbiguousDeliveryError(err) {
		t.Fatalf("expected AmbiguousDeliveryError for truncated 200 response after write, got %T: %v", err, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected no retry on truncated 200 response, got %d hits", hits.Load())
	}
}

// H10-R28-02: WeCom ToUser 逗号/中文逗号/分号/空白规范化并去重为 '|' 分隔协议。
func TestBatch7C_R28_02_WeComToUserDelimiterNormalization(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"alice,bob", "alice|bob"},
		{" alice , bob ， charlie ; alice \n bob ", "alice|bob|charlie"},
		{"u1|u2,u3、u2；u4", "u1|u2|u3|u4"},
		{"alice,@all,bob", "@all"},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := NormalizeWeComToUser(tc.in); got != tc.want {
			t.Errorf("NormalizeWeComToUser(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	var gotToUsers []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
			_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"tok","expires_in":7200}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var p struct {
			ToUser string `json:"touser"`
		}
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		gotToUsers = append(gotToUsers, p.ToUser)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"errcode":0,"msgid":"m1"}`)
	}))
	defer srv.Close()

	wc := NewWeComClient(WeComConfig{
		Name:          "wecom-norm",
		CorpID:        "corp",
		AppSecret:     "sec",
		AgentID:       1,
		ProxyURL:      srv.URL,
		DefaultToUser: "alice, bob，alice",
		MsgType:       "text",
		HTTPClient:    srv.Client(),
	})
	if _, err := wc.Send(context.Background(), domain.NotificationMessage{Title: "T", Text: "B"}); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	if _, err := wc.Send(context.Background(), domain.NotificationMessage{Title: "T", Text: "B", UserID: "u1;u2,u1"}); err != nil {
		t.Fatalf("send with UserID failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotToUsers) != 2 || gotToUsers[0] != "alice|bob" || gotToUsers[1] != "u1|u2" {
		t.Fatalf("unexpected touser values: %v", gotToUsers)
	}
}

// H10-R28-03: 企微 markdown 模式保留 msg.Link、按 4096 UTF-8 字节安全分段，首段 45002 时自动降级 text 分段。
func TestBatch7C_R28_03_WeComMarkdownChunkingLinkAndFallback(t *testing.T) {
	t.Run("over_4096_bytes_chunked_and_preserves_link", func(t *testing.T) {
		var mu sync.Mutex
		var mdChunks []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
				_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"tok","expires_in":7200}`)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var p struct {
				MsgType  string `json:"msgtype"`
				Markdown struct {
					Content string `json:"content"`
				} `json:"markdown"`
			}
			_ = json.Unmarshal(body, &p)
			if p.MsgType != "markdown" {
				t.Errorf("expected markdown msgtype, got %q", p.MsgType)
			}
			if len(p.Markdown.Content) > 4096 {
				_, _ = io.WriteString(w, `{"errcode":45002,"errmsg":"content size out of limit"}`)
				return
			}
			if !utf8.ValidString(p.Markdown.Content) {
				t.Errorf("invalid UTF-8 chunk")
			}
			mu.Lock()
			mdChunks = append(mdChunks, p.Markdown.Content)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"errcode":0,"msgid":"md-ok"}`)
		}))
		defer srv.Close()

		wc := NewWeComClient(WeComConfig{
			Name: "wecom-md", CorpID: "corp", AppSecret: "sec", AgentID: 1,
			ProxyURL: srv.URL, MsgType: "markdown", HTTPClient: srv.Client(),
		})
		longBody := strings.Repeat("正文内容A", 1100)
		link := "https://example.com/item/12345"
		id, err := wc.Send(context.Background(), domain.NotificationMessage{
			Title: "长文标题",
			Text:  longBody,
			Link:  link,
		})
		if err != nil || id == "" {
			t.Fatalf("expected chunked markdown send to succeed, id=%q err=%v", id, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(mdChunks) < 2 {
			t.Fatalf("expected >= 2 markdown chunks, got %d", len(mdChunks))
		}
		joined := strings.Join(mdChunks, "\n")
		if !strings.Contains(joined, link) {
			t.Fatalf("expected markdown payload to preserve msg.Link %q", link)
		}
	})

	t.Run("first_chunk_45002_falls_back_to_text_chunks", func(t *testing.T) {
		var textChunks atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
				_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"tok","expires_in":7200}`)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var p struct {
				MsgType string `json:"msgtype"`
				Text    struct {
					Content string `json:"content"`
				} `json:"text"`
			}
			_ = json.Unmarshal(body, &p)
			if p.MsgType == "markdown" {
				_, _ = io.WriteString(w, `{"errcode":45002,"errmsg":"content size out of limit"}`)
				return
			}
			if p.MsgType == "text" {
				if len(p.Text.Content) > 2048 {
					_, _ = io.WriteString(w, `{"errcode":45002,"errmsg":"text too long"}`)
					return
				}
				textChunks.Add(1)
				_, _ = io.WriteString(w, `{"errcode":0,"msgid":"txt-fb"}`)
				return
			}
		}))
		defer srv.Close()

		wc := NewWeComClient(WeComConfig{
			Name: "wecom-md-fb", CorpID: "corp", AppSecret: "sec", AgentID: 1,
			ProxyURL: srv.URL, MsgType: "markdown", HTTPClient: srv.Client(),
		})
		id, err := wc.Send(context.Background(), domain.NotificationMessage{
			Title: "降级测试",
			Text:  strings.Repeat("中文行", 900),
			Link:  "https://example.com/fb",
		})
		if err != nil || id != "txt-fb" {
			t.Fatalf("expected fallback to text to succeed, id=%q err=%v", id, err)
		}
		if textChunks.Load() < 2 {
			t.Fatalf("expected text fallback chunks >= 2, got %d", textChunks.Load())
		}
	})
}

// H10-R28-04: Telegram Edit 传统模式超 4096 UTF-16 安全截断保持标签闭合，且命中 message is too long 兜底成功。
func TestBatch7C_R28_04_TelegramLegacyEditOver4096UTF16SafeTruncateAndFallback(t *testing.T) {
	t.Run("over_4096_utf16_truncated_safely_before_send", func(t *testing.T) {
		var mu sync.Mutex
		var editedText string
		var successEdits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if !strings.HasSuffix(r.URL.Path, "/editMessageText") {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var p struct {
				Text      string `json:"text"`
				ParseMode string `json:"parse_mode"`
			}
			_ = json.Unmarshal(body, &p)
			if telegramUTF16Len(p.Text) > 4096 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
				return
			}
			mu.Lock()
			editedText = p.Text
			mu.Unlock()
			successEdits.Add(1)
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":77}}`)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name: "tg-edit", BotToken: "tok", DefaultChatID: "123",
			APIBaseURL: srv.URL, RichMessageEnabled: false, HTTPClient: srv.Client(),
		})
		err := tg.Edit(context.Background(), domain.NotificationMessage{
			MessageID: "77",
			Title:     "卡片标题",
			Text:      strings.Repeat("🎬长", 2200) + strings.Repeat("x", 1200),
		})
		if err != nil {
			t.Fatalf("expected legacy Edit to succeed with safe truncation, got err=%v", err)
		}
		if successEdits.Load() != 1 {
			t.Fatalf("expected 1 successful edit, got %d", successEdits.Load())
		}
		mu.Lock()
		got := editedText
		mu.Unlock()
		if telegramUTF16Len(got) > 4096 {
			t.Fatalf("edited text exceeds 4096 UTF-16 units: %d", telegramUTF16Len(got))
		}
		if strings.Count(got, "<b>") != strings.Count(got, "</b>") {
			t.Fatalf("unbalanced <b> tags in truncated HTML: %q", got)
		}
	})

	t.Run("upstream_message_is_too_long_triggers_plain_fallback", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := attempts.Add(1)
			body, _ := io.ReadAll(r.Body)
			var p struct {
				Text      string `json:"text"`
				ParseMode string `json:"parse_mode"`
			}
			_ = json.Unmarshal(body, &p)
			if n == 1 && p.ParseMode == "HTML" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
				return
			}
			if p.ParseMode != "" {
				t.Errorf("expected plain text fallback without parse_mode, got %q", p.ParseMode)
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":77}}`)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name: "tg-edit-fb", BotToken: "tok", DefaultChatID: "123",
			APIBaseURL: srv.URL, RichMessageEnabled: false, HTTPClient: srv.Client(),
		})
		if err := tg.Edit(context.Background(), domain.NotificationMessage{
			MessageID: "77",
			Title:     "标题",
			Text:      "短正文",
		}); err != nil {
			t.Fatalf("expected fallback on message is too long to succeed, got %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected 2 attempts (HTML + plain fallback), got %d", attempts.Load())
		}
	})
}

// H10-R28-05: 超长 callback_data (>64B) 发送前过滤 + BUTTON_DATA_INVALID 去按钮降级兜底确保正文必达。
func TestBatch7C_R28_05_TelegramOversizedCallbackDataSanitizeAndButtonFallback(t *testing.T) {
	t.Run("oversized_callback_data_filtered_before_send_preserving_valid_buttons", func(t *testing.T) {
		var delivered atomic.Int32
		var mu sync.Mutex
		var seenButtons [][]map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			body, _ := io.ReadAll(r.Body)
			var p struct {
				ReplyMarkup struct {
					InlineKeyboard [][]map[string]any `json:"inline_keyboard"`
				} `json:"reply_markup"`
			}
			_ = json.Unmarshal(body, &p)
			for _, row := range p.ReplyMarkup.InlineKeyboard {
				for _, btn := range row {
					if cb, ok := btn["callback_data"].(string); ok && len(cb) > 64 {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: BUTTON_DATA_INVALID"}`)
						return
					}
				}
			}
			mu.Lock()
			seenButtons = p.ReplyMarkup.InlineKeyboard
			mu.Unlock()
			delivered.Add(1)
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":55}}`)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name: "tg-btn", BotToken: "tok", DefaultChatID: "123",
			APIBaseURL: srv.URL, RichMessageEnabled: false, HTTPClient: srv.Client(),
		})
		longCB := "[PLUGIN]ApproveBot|approve_request:" + strings.Repeat("a", 60)
		id, err := tg.Send(context.Background(), domain.NotificationMessage{
			Title: "插件审批",
			Text:  "请审批求片申请",
			Buttons: [][]domain.ActionButton{{
				{Text: "超长回调", CallbackData: longCB},
				{Text: "查看详情", URL: "https://example.com/req/1"},
				{Text: "短回调", CallbackData: "req:ok:1"},
			}},
		})
		if err != nil || id != "55" || delivered.Load() != 1 {
			t.Fatalf("expected notification delivered after filtering oversized callback_data, id=%q delivered=%d err=%v", id, delivered.Load(), err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenButtons) != 1 || len(seenButtons[0]) != 2 {
			t.Fatalf("expected 2 valid buttons kept, got %+v", seenButtons)
		}
	})

	t.Run("button_data_invalid_error_triggers_strip_buttons_fallback", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			attempts.Add(1)
			body, _ := io.ReadAll(r.Body)
			var p map[string]any
			_ = json.Unmarshal(body, &p)
			if _, hasMarkup := p["reply_markup"]; hasMarkup {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: BUTTON_DATA_INVALID"}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":66}}`)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name: "tg-btn-fb", BotToken: "tok", DefaultChatID: "123",
			APIBaseURL: srv.URL, RichMessageEnabled: false, HTTPClient: srv.Client(),
		})
		id, err := tg.Send(context.Background(), domain.NotificationMessage{
			Title: "兜底测试",
			Text:  "正文必达",
			Buttons: [][]domain.ActionButton{{
				{Text: "按钮", CallbackData: "short_but_rejected"},
			}},
		})
		if err != nil || id != "66" {
			t.Fatalf("expected BUTTON_DATA_INVALID to trigger button-strip fallback, id=%q err=%v", id, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected 2 attempts (with button -> stripped button), got %d", attempts.Load())
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
