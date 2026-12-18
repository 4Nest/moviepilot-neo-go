package notify

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func hijackAndCloseAfterRead(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// TestIssue88_RichHijackDropDoesNotFallbackOrReplay 验证 Issue #88 核心场景：
// 服务端完整接收 sendRichMessage 请求后直接断开底层连接（响应丢失），
// 客户端绝不降级 sendMessage、绝不剥离媒体重发，且 Dispatcher 绝不重放。
func TestIssue88_RichHijackDropDoesNotFallbackOrReplay(t *testing.T) {
	const testToken = "123456:TEST_TOKEN"

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer imgSrv.Close()

	for _, tc := range []struct {
		name      string
		withMedia bool
	}{
		{name: "plain_rich_json", withMedia: false},
		{name: "multipart_rich_with_media", withMedia: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var richCalls atomic.Int32
			var legacyCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
					richCalls.Add(1)
					hijackAndCloseAfterRead(w, r)
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					legacyCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":999}}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			tg := NewTelegramClient(TelegramConfig{
				Name:               "tg-issue88",
				BotToken:           testToken,
				DefaultChatID:      "10001",
				APIBaseURL:         srv.URL,
				RichMessageEnabled: true,
				AllowPrivateCover:  true,
				HTTPClient:         srv.Client(),
			})

			d := NewDispatcher(QueueOptions{
				Capacity:       8,
				MaxRetries:     3,
				BaseRetryDelay: time.Millisecond,
			})
			d.Register(tg)

			msg := domain.NotificationMessage{
				Channel: "tg-issue88",
				Title:   "入库通知",
				Text:    "测试媒体入库完成",
			}
			if tc.withMedia {
				msg.Image = imgSrv.URL + "/poster.png"
				msg.RichHTML = `<p>测试媒体入库完成</p><img src="` + imgSrv.URL + `/poster.png"/>`
			}

			_, err := d.Send(context.Background(), msg)
			if err == nil {
				t.Fatalf("响应丢失时必须返回错误，不能误报发送成功")
			}
			if !isAmbiguousDeliveryError(err) {
				t.Fatalf("期望判定为结果不明错误 (AmbiguousDeliveryError)，实际=%T %v", err, err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("错误消息泄露了 botToken: %s", err.Error())
			}
			if retry, _ := d.classifyRetry(err, 0); retry {
				t.Fatalf("结果不明错误绝不能被 classifyRetry 判定为可重试")
			}
			if got := richCalls.Load(); got != 1 {
				t.Fatalf("期望 sendRichMessage 仅调用 1 次（禁止剥离媒体重试与队列重放），实际=%d", got)
			}
			if got := legacyCalls.Load(); got != 0 {
				t.Fatalf("响应丢失时绝不能降级调用 sendMessage，实际=%d", got)
			}
		})
	}
}

// TestIssue88_RichResponseTimeoutDoesNotFallbackOrReplay 验证请求已写出但响应超时场景：
// 服务端收完请求后阻塞超过客户端 Timeout，必须判定为结果不明，禁止降级、媒体剥离重试与队列重放。
func TestIssue88_RichResponseTimeoutDoesNotFallbackOrReplay(t *testing.T) {
	const testToken = "123456:TEST_TOKEN"

	var richCalls atomic.Int32
	var legacyCalls atomic.Int32
	releaseCh := make(chan struct{})
	defer close(releaseCh)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
			richCalls.Add(1)
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			select {
			case <-releaseCh:
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
			}
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			legacyCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":999}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := srv.Client()
	client.Timeout = 80 * time.Millisecond

	tg := NewTelegramClient(TelegramConfig{
		Name:               "tg-issue88-timeout",
		BotToken:           testToken,
		DefaultChatID:      "10001",
		APIBaseURL:         srv.URL,
		RichMessageEnabled: true,
		HTTPClient:         client,
	})

	d := NewDispatcher(QueueOptions{
		Capacity:       8,
		MaxRetries:     3,
		BaseRetryDelay: time.Millisecond,
	})
	d.Register(tg)

	_, err := d.Send(context.Background(), domain.NotificationMessage{
		Channel: "tg-issue88-timeout",
		Title:   "超时测试",
		Text:    "响应超时后不应降级重发",
	})
	if err == nil {
		t.Fatalf("响应超时必须返回错误")
	}
	if !isAmbiguousDeliveryError(err) {
		t.Fatalf("期望判定为结果不明错误，实际=%T %v", err, err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("错误消息泄露了 botToken: %s", err.Error())
	}
	if retry, _ := d.classifyRetry(err, 0); retry {
		t.Fatalf("响应超时导致的结果不明错误不可重试")
	}
	if got := richCalls.Load(); got != 1 {
		t.Fatalf("期望 sendRichMessage 仅调用 1 次，实际=%d", got)
	}
	if got := legacyCalls.Load(); got != 0 {
		t.Fatalf("响应超时绝不能降级调用 sendMessage，实际=%d", got)
	}
}

// TestIssue88_HTTP200TruncatedBodyIsAmbiguous 验证 HTTP 200 但响应体截断/EOF 时也判定为结果不明。
func TestIssue88_HTTP200TruncatedBodyIsAmbiguous(t *testing.T) {
	var richCalls atomic.Int32
	var legacyCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
			richCalls.Add(1)
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, bufrw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = bufrw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 64\r\nContent-Type: application/json\r\n\r\n{\"ok\":true")
			_ = bufrw.Flush()
			_ = conn.Close()
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			legacyCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":999}}`))
		}
	}))
	defer srv.Close()

	tg := NewTelegramClient(TelegramConfig{
		Name:               "tg-issue88-eof",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      "10001",
		APIBaseURL:         srv.URL,
		RichMessageEnabled: true,
		HTTPClient:         srv.Client(),
	})

	_, err := tg.Send(context.Background(), domain.NotificationMessage{
		Title: "截断响应测试",
		Text:  "HTTP 200 响应体截断",
	})
	if !isAmbiguousDeliveryError(err) {
		t.Fatalf("HTTP 200 响应体截断应判定为结果不明，实际=%T %v", err, err)
	}
	if richCalls.Load() != 1 || legacyCalls.Load() != 0 {
		t.Fatalf("期望 rich=1 legacy=0，实际 rich=%d legacy=%d", richCalls.Load(), legacyCalls.Load())
	}
}

// TestIssue88_ExplicitRejectionAndUnwrittenFailurePreserveFallbackAndRetry 验证对比用例：
// 1. 服务端明确返回 400/404/501 时，仍正常降级为传统 HTML sendMessage；
// 2. 服务端明确返回 400 媒体错误时，仍正常触发媒体剥离降级；
// 3. 请求尚未写出即失败（连接被拒）时，不误判为结果不明，保留可重试与降级语义。
func TestIssue88_ExplicitRejectionAndUnwrittenFailurePreserveFallbackAndRetry(t *testing.T) {
	t.Run("explicit_400_404_501_fallback_to_legacy", func(t *testing.T) {
		for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented} {
			var richCalls atomic.Int32
			var legacyCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
					richCalls.Add(1)
					w.WriteHeader(code)
					_, _ = w.Write([]byte(`{"ok":false,"description":"rich message unsupported"}`))
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					legacyCalls.Add(1)
					_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":321}}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))

			tg := NewTelegramClient(TelegramConfig{
				BotToken:           "123456:TEST_TOKEN",
				DefaultChatID:      "10001",
				APIBaseURL:         srv.URL,
				RichMessageEnabled: true,
				HTTPClient:         srv.Client(),
			})

			id, err := tg.Send(context.Background(), domain.NotificationMessage{
				Title: "明确拒绝降级",
				Text:  "应正常降级为传统 HTML",
			})
			srv.Close()

			if err != nil || id != "321" {
				t.Fatalf("status=%d: 期望降级成功 id=321，实际 id=%q err=%v", code, id, err)
			}
			if richCalls.Load() != 1 || legacyCalls.Load() != 1 {
				t.Fatalf("status=%d: 期望 rich=1 legacy=1，实际 rich=%d legacy=%d", code, richCalls.Load(), legacyCalls.Load())
			}
		}
	})

	t.Run("explicit_400_media_error_strips_media", func(t *testing.T) {
		imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(samplePNGBytes)
		}))
		defer imgSrv.Close()

		var richCalls atomic.Int32
		var legacyCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
				n := richCalls.Add(1)
				if n == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: invalid media"}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":654}}`))
			case strings.HasSuffix(r.URL.Path, "/sendMessage"):
				legacyCalls.Add(1)
			}
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "123456:TEST_TOKEN",
			DefaultChatID:      "10001",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			AllowPrivateCover:  true,
			HTTPClient:         srv.Client(),
		})

		id, err := tg.Send(context.Background(), domain.NotificationMessage{
			Title:    "媒体剥离降级",
			Text:     "正文",
			Image:    imgSrv.URL + "/poster.png",
			RichHTML: `<p>正文</p><img src="` + imgSrv.URL + `/poster.png"/>`,
		})
		if err != nil || id != "654" {
			t.Fatalf("期望媒体剥离后发送成功 id=654，实际 id=%q err=%v", id, err)
		}
		if richCalls.Load() != 2 || legacyCalls.Load() != 0 {
			t.Fatalf("期望 rich=2 legacy=0，实际 rich=%d legacy=%d", richCalls.Load(), legacyCalls.Load())
		}
	})

	t.Run("unwritten_dial_failure_is_not_ambiguous_and_remains_retryable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("分配临时端口失败: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		tg := NewTelegramClient(TelegramConfig{
			Name:               "tg-dial-refused",
			BotToken:           "123456:TEST_TOKEN",
			DefaultChatID:      "10001",
			APIBaseURL:         "http://" + closedAddr,
			RichMessageEnabled: true,
			HTTPClient:         &http.Client{Timeout: 2 * time.Second},
		})

		_, sendErr := tg.Send(context.Background(), domain.NotificationMessage{
			Title: "未写出连接失败",
			Text:  "应保留普通网络错误语义",
		})
		if sendErr == nil {
			t.Fatalf("连接被拒必须返回错误")
		}
		if isAmbiguousDeliveryError(sendErr) {
			t.Fatalf("请求未写出时的连接被拒不应误判为结果不明: %v", sendErr)
		}
		var statusErr *HTTPStatusError
		if errors.As(sendErr, &statusErr) {
			t.Fatalf("连接被拒不应包装为 HTTPStatusError: %v", sendErr)
		}

		d := NewDispatcher(QueueOptions{
			Capacity:       4,
			MaxRetries:     2,
			BaseRetryDelay: time.Millisecond,
		})
		if retry, _ := d.classifyRetry(sendErr, 0); !retry {
			t.Fatalf("请求未写出时的普通网络错误应保留可重试语义")
		}
	})
}
