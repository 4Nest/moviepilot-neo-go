package mediaproxy

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestBug243_OversizedImageRejectedAndNeverCached 验证 BUG-243：
// 上游图片响应超过 16MiB（无论携带 Content-Length 或分块传输）时，
// handleCachedImage 严禁返回截断的 HTTP 200 且严禁将残片写入 imageCache。
func TestBug243_OversizedImageRejectedAndNeverCached(t *testing.T) {
	payload := bytes.Repeat([]byte("P"), maxCachedImageBytes+12345)
	payload[len(payload)-1] = 'Z'

	for _, chunked := range []bool{false, true} {
		name := "with_content_length"
		if chunked {
			name = "chunked_no_content_length"
		}
		t.Run(name, func(t *testing.T) {
			var upstreamHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamHits.Add(1)
				w.Header().Set("Content-Type", "image/png")
				if chunked {
					fl, _ := w.(http.Flusher)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(payload[:maxCachedImageBytes/2])
					if fl != nil {
						fl.Flush()
					}
					_, _ = w.Write(payload[maxCachedImageBytes/2:])
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			}))
			defer upstream.Close()

			proxy, err := NewProxy(Config{
				ServerType:  "emby",
				UpstreamURL: upstream.URL,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer proxy.Close()

			req := httptest.NewRequest(http.MethodGet, "/Items/img243/Images/Primary", nil)
			rr := httptest.NewRecorder()
			proxy.ServeHTTP(rr, req)

			if rr.Code == http.StatusOK {
				t.Fatalf("BUG-243 回归：超过 16MiB 的图片严禁静默截断返回 HTTP 200 (body_len=%d)", rr.Body.Len())
			}
			if rr.Code != http.StatusBadGateway && rr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("期望返回 502 或 413，实际 status=%d", rr.Code)
			}

			// 二次请求不应命中边缘缓存（证明残片未写入 imageCache）
			req2 := httptest.NewRequest(http.MethodGet, "/Items/img243/Images/Primary", nil)
			rr2 := httptest.NewRecorder()
			proxy.ServeHTTP(rr2, req2)
			if rr2.Header().Get("X-Neo-Warp-Edge-Cache") == "HIT" {
				t.Fatalf("BUG-243 回归：超限图片残片绝不能被缓存")
			}
			if upstreamHits.Load() < 2 {
				t.Fatalf("未缓存时两次请求都应打到上游，实际 hits=%d", upstreamHits.Load())
			}
		})
	}
}
