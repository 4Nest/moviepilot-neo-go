package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue486NetFetchResponseBodyLimit(t *testing.T) {
	const maxBytes = int(maxNetFetchResponseBytes)

	exactPayload := bytes.Repeat([]byte("a"), maxBytes)
	exactPayload[0] = '{'
	exactPayload[len(exactPayload)-1] = '}'

	overPayload := make([]byte, maxBytes+1)
	copy(overPayload, exactPayload)
	overPayload[maxBytes] = '!'

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact-cl":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(exactPayload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(exactPayload)
		case "/exact-chunked":
			w.Header().Set("Content-Type", "text/plain")
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			const chunk = 256 << 10
			for off := 0; off < len(exactPayload); off += chunk {
				end := min(off+chunk, len(exactPayload))
				_, _ = w.Write(exactPayload[off:end])
			}
		case "/over-cl":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(overPayload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(overPayload)
		case "/over-chunked":
			w.Header().Set("Content-Type", "text/plain")
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			const chunk = 256 << 10
			for off := 0; off < len(overPayload); off += chunk {
				end := min(off+chunk, len(overPayload))
				if _, err := w.Write(overPayload[off:end]); err != nil {
					return
				}
			}
		case "/over-stream":
			w.Header().Set("Content-Type", "application/octet-stream")
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			block := bytes.Repeat([]byte("z"), 256<<10)
			for range 96 { // 24 MiB 远超 8 MiB 上限
				if _, err := w.Write(block); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
	ctx := context.Background()

	t.Run("exact_8MiB_with_content_length_succeeds", func(t *testing.T) {
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/exact-cl",
		})
		if err != nil {
			t.Fatalf("恰好 8 MiB（带 Content-Length）应成功返回，实际错误: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("期望上游状态码 200，实际 %d", resp.StatusCode)
		}
		if len(resp.Body) != maxBytes {
			t.Fatalf("期望完整响应体长度 %d，实际 %d", maxBytes, len(resp.Body))
		}
		if resp.Body[0] != '{' || resp.Body[len(resp.Body)-1] != '}' {
			t.Fatalf("响应体首尾字节不一致，疑似截断或错位")
		}
	})

	t.Run("exact_8MiB_chunked_succeeds", func(t *testing.T) {
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/exact-chunked",
		})
		if err != nil {
			t.Fatalf("恰好 8 MiB（chunked 无 Content-Length）应成功返回，实际错误: %v", err)
		}
		if resp.StatusCode != http.StatusOK || len(resp.Body) != maxBytes {
			t.Fatalf("期望状态码 200 且完整长度 %d，实际 status=%d len=%d", maxBytes, resp.StatusCode, len(resp.Body))
		}
	})

	t.Run("over_8MiB_with_content_length_rejected", func(t *testing.T) {
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/over-cl",
		})
		if err == nil {
			t.Fatalf("8 MiB + 1（带 Content-Length）必须报错拒绝，绝不能静默截断返回成功，实际 len=%d", len(resp.Body))
		}
		if resp != nil {
			t.Fatalf("超限失败时应返回 nil 响应，实际=%+v", resp)
		}
		if !errors.Is(err, pluginsdk.ErrResponseTooLarge) {
			t.Fatalf("期望错误匹配 pluginsdk.ErrResponseTooLarge，实际=%v", err)
		}
	})

	t.Run("over_8MiB_chunked_rejected", func(t *testing.T) {
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/over-chunked",
		})
		if err == nil {
			t.Fatalf("8 MiB + 1（chunked 无 Content-Length）必须报错拒绝，绝不能静默截断返回成功，实际 len=%d", len(resp.Body))
		}
		if resp != nil {
			t.Fatalf("超限失败时应返回 nil 响应，实际=%+v", resp)
		}
		if !errors.Is(err, pluginsdk.ErrResponseTooLarge) {
			t.Fatalf("期望错误匹配 pluginsdk.ErrResponseTooLarge，实际=%v", err)
		}
	})

	t.Run("over_8MiB_large_stream_rejected", func(t *testing.T) {
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/over-stream",
		})
		if err == nil || resp != nil {
			t.Fatalf("大流超限必须报错拒绝并返回 nil，实际 resp=%v err=%v", resp, err)
		}
		if !errors.Is(err, pluginsdk.ErrResponseTooLarge) {
			t.Fatalf("期望错误匹配 pluginsdk.ErrResponseTooLarge，实际=%v", err)
		}
	})
}
