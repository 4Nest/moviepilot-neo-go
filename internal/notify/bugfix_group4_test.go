package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// BUG-218：企业微信长消息分片发送途中遇到 5xx 时，Dispatcher 重试必须仅续发剩余未送达分片，绝不重放已送达的标题/首片。
func TestBUG218_WeComChunkedRetryResumesWithoutReplayingSentChunks(t *testing.T) {
	var (
		mu          sync.Mutex
		sentLengths []int
		sentStatus  []int
		sendCalls   atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok-bug218","expires_in":7200}`))
		case "/cgi-bin/message/send":
			var body struct {
				Text struct {
					Content string `json:"content"`
				} `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			n := sendCalls.Add(1)
			mu.Lock()
			sentLengths = append(sentLengths, len(body.Text.Content))
			if n == 2 {
				sentStatus = append(sentStatus, http.StatusInternalServerError)
				mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`upstream error`))
				return
			}
			sentStatus = append(sentStatus, http.StatusOK)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"msg-` + string(rune('0'+n)) + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	wc := NewWeComClient(WeComConfig{
		Name:       "wecom-bug218",
		CorpID:     "corp",
		AppSecret:  "secret",
		AgentID:    10001,
		MsgType:    "text",
		ProxyURL:   srv.URL,
		HTTPClient: srv.Client(),
	})

	d := NewDispatcher(QueueOptions{
		Capacity:       16,
		MaxRetries:     2,
		BaseRetryDelay: time.Millisecond,
		MaxRetryDelay:  5 * time.Millisecond,
	})
	d.Register(wc)

	// 标题 7 字节 + 正文 4196 字节（无换行） -> 拆分为 [7, 2048, 2048, 100]
	msg := domain.NotificationMessage{
		Channel: "wecom-bug218",
		Title:   "Title01",
		Text:    strings.Repeat("A", 4196),
	}
	id, err := d.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("期望续发剩余分片后最终成功，实际失败: %v", err)
	}
	if id == "" {
		t.Fatalf("期望返回最终 msgid")
	}

	mu.Lock()
	defer mu.Unlock()
	// 第 1 次成功(7)，第 2 次 500(2048)，重试直接从第 2 片续发：2048(200), 2048(200), 100(200)
	wantLens := []int{7, 2048, 2048, 2048, 100}
	wantCodes := []int{200, 500, 200, 200, 200}
	if len(sentLengths) != len(wantLens) {
		t.Fatalf("分片发送序列长度不符: got=%v codes=%v want=%v", sentLengths, sentStatus, wantLens)
	}
	for i := range wantLens {
		if sentLengths[i] != wantLens[i] || sentStatus[i] != wantCodes[i] {
			t.Fatalf("第 %d 次 POST 不符: got=(len=%d,code=%d) want=(len=%d,code=%d); full=%v",
				i, sentLengths[i], sentStatus[i], wantLens[i], wantCodes[i], sentLengths)
		}
	}
	// 确认标题片（7B）仅发送 1 次
	titleCount := 0
	for _, l := range sentLengths {
		if l == 7 {
			titleCount++
		}
	}
	if titleCount != 1 {
		t.Fatalf("标题片被重复发送: count=%d seq=%v", titleCount, sentLengths)
	}
}

// BUG-218 补充：后续分片遇 4xx 业务错时绝不重试，且返回结构化 PartialSendError 准确记录已送达分片数。
func TestBUG218_WeComChunked4xxStopsAndReturnsPartialSendError(t *testing.T) {
	var sendCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok","expires_in":7200}`))
		case "/cgi-bin/message/send":
			n := sendCalls.Add(1)
			if n == 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`bad request`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"msg-1"}`))
		}
	}))
	defer srv.Close()

	wc := NewWeComClient(WeComConfig{
		Name:       "wecom-4xx",
		CorpID:     "corp",
		AppSecret:  "secret",
		AgentID:    10001,
		MsgType:    "text",
		ProxyURL:   srv.URL,
		HTTPClient: srv.Client(),
	})
	d := NewDispatcher(QueueOptions{
		Capacity:       8,
		MaxRetries:     3,
		BaseRetryDelay: time.Millisecond,
	})
	d.Register(wc)

	id, err := d.Send(context.Background(), domain.NotificationMessage{
		Channel: "wecom-4xx",
		Title:   "Title01",
		Text:    strings.Repeat("B", 4196),
	})
	if err == nil {
		t.Fatalf("400 失败必须向上返回错误")
	}
	var partial *PartialSendError
	if !errors.As(err, &partial) {
		t.Fatalf("期望返回 *PartialSendError，实际: %T %v", err, err)
	}
	if partial.SentSegments != 1 || partial.TotalSegments != 4 || partial.LastMessageID != "msg-1" || id != "msg-1" {
		t.Fatalf("PartialSendError 元数据不符: %+v id=%q", partial, id)
	}
	if got := sendCalls.Load(); got != 2 {
		t.Fatalf("4xx 绝不应重试，期望调用 2 次，实际=%d", got)
	}
}

// BUG-219：Telegram Rich 分段首段成功后第二段失败（400 或 500），绝不吞错返回 nil，返回 PartialSendError 且 Dispatcher 绝不重放首段。
func TestBUG219_TelegramRichPartialFailureReturnsErrorAndNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		secondCode int
		secondBody string
	}{
		{
			name:       "second_segment_400",
			secondCode: http.StatusBadRequest,
			secondBody: `{"ok":false,"error_code":400,"description":"Bad Request: invalid segment"}`,
		},
		{
			name:       "second_segment_500_must_not_replay_first",
			secondCode: http.StatusInternalServerError,
			secondBody: `{"ok":false,"error_code":500,"description":"Internal Server Error"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var richCalls atomic.Int32
			var legacyCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
					n := richCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if n == 1 {
						_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":11}}`))
						return
					}
					w.WriteHeader(tc.secondCode)
					_, _ = w.Write([]byte(tc.secondBody))
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					legacyCalls.Add(1)
					_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			tg := NewTelegramClient(TelegramConfig{
				Name:               "tg-bug219",
				BotToken:           "123:test",
				DefaultChatID:      "456",
				APIBaseURL:         srv.URL,
				RichMessageEnabled: true,
				HTTPClient:         srv.Client(),
			})

			d := NewDispatcher(QueueOptions{
				Capacity:       8,
				MaxRetries:     2,
				BaseRetryDelay: time.Millisecond,
			})
			d.Register(tg)

			id, err := d.Send(context.Background(), domain.NotificationMessage{
				Channel: "tg-bug219",
				Title:   "Rich 长消息",
				Text:    strings.Repeat("A", 31000),
			})
			if err == nil {
				t.Fatalf("首段成功后续段失败绝不能吞错返回 nil")
			}
			var partial *PartialSendError
			if !errors.As(err, &partial) {
				t.Fatalf("期望返回 *PartialSendError，实际: %T %v", err, err)
			}
			if partial.SentSegments != 1 || partial.TotalSegments < 2 || !partial.NoReplay {
				t.Fatalf("PartialSendError 字段异常: %+v", partial)
			}
			if partial.LastMessageID != "11" || id != "11" {
				t.Fatalf("期望保留已送达首段 message_id=11，实际 partial=%q ret=%q", partial.LastMessageID, id)
			}
			if got := richCalls.Load(); got != 2 {
				t.Fatalf("Dispatcher 绝不得重放已送达首段，期望 sendRichMessage 调用 2 次，实际=%d", got)
			}
			if got := legacyCalls.Load(); got != 0 {
				t.Fatalf("首段已送达时不得降级 sendMessage 重发，实际=%d", got)
			}
		})
	}
}
