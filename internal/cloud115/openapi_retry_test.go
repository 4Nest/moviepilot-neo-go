package cloud115

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestOpenAPIRequest_RetriesOnClientTimeoutAndRecovers(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			// 模拟云盾 WAF 半开连接挂起直至触发 Client.Timeout
			select {
			case <-time.After(350 * time.Millisecond):
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"9988"}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		RequestTimeout: 120 * time.Millisecond,
		APIQPS:         100,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok-test",
			ExpiresIn:   3600,
			RefreshTime: time.Now().Unix(),
		},
	})
	defer cli.Close()

	raw, err := cli.doOpenAPIRequest(context.Background(), domain.QoSP1Transfer, BucketAPI, http.MethodPost, "/open/folder/add", nil, nil, "", map[int]bool{0: true})
	if err != nil {
		t.Fatalf("expected retry to recover from Client.Timeout, got err=%v", err)
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected at least 2 attempts, got %d", attempts.Load())
	}
	if len(raw) == 0 {
		t.Fatalf("expected non-empty response body")
	}
}
