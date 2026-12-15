package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestTelegramCoverFetch_BlocksLoopbackByDefault(t *testing.T) {
	var coverHits atomic.Int32
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coverHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer imgSrv.Close()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
	}))
	defer tgSrv.Close()

	tg := NewTelegramClient(TelegramConfig{
		BotToken:           "123:TEST_TOK",
		DefaultChatID:      "456",
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: true,
		HTTPClient:         tgSrv.Client(),
	})
	if _, err := tg.Send(context.Background(), domain.NotificationMessage{
		Title: "SSRF 封面防护",
		Text:  "内容",
		Image: imgSrv.URL + "/internal.png",
	}); err != nil {
		t.Fatalf("消息主流程应正常发送: %v", err)
	}
	if coverHits.Load() != 0 {
		t.Fatalf("默认关闭 AllowPrivateCover 时严禁请求回环地址封面图，实际命中=%d", coverHits.Load())
	}
}
