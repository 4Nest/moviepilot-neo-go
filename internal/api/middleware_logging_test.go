package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestMiddlewarePreservesErrorDetailThroughGzip(t *testing.T) {
	ctx := context.Background()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	srv := &Server{deps: Dependencies{Logs: logMgr}}
	wrap := func(h http.HandlerFunc) http.Handler {
		return srv.traceAndRecoverMiddleware(srv.corsMiddleware(srv.gzipMiddleware(h)))
	}

	t.Run("5xx经gzip包装后仍完整记录detail", func(t *testing.T) {
		handler := wrap(func(w http.ResponseWriter, r *http.Request) {
			writeDetailError(w, http.StatusInternalServerError, "查询订阅列表失败")
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("期望 500，实际=%d", rec.Code)
		}
		res, qerr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 20})
		if qerr != nil {
			t.Fatal(qerr)
		}
		found := false
		for _, it := range res.Items {
			if it.Message == "API 请求异常" && it.Fields["path"] == "/api/v1/subscribe/" {
				found = true
				if got := it.Fields["detail"]; got != "查询订阅列表失败" {
					t.Fatalf("gzip 包装下日志 detail 不应丢失，期望=查询订阅列表失败，实际=%q", got)
				}
			}
		}
		if !found {
			t.Fatalf("未找到 /api/v1/subscribe/ 的 API 请求异常日志，items=%+v", res.Items)
		}
	})

	t.Run("400经gzip包装后仍完整记录detail", func(t *testing.T) {
		handler := wrap(func(w http.ResponseWriter, r *http.Request) {
			writeDetailError(w, http.StatusBadRequest, "参数格式非法")
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test/bad", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("期望 400，实际=%d", rec.Code)
		}
		res, qerr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 20})
		if qerr != nil {
			t.Fatal(qerr)
		}
		found := false
		for _, it := range res.Items {
			if it.Message == "API 请求被拒" && it.Fields["path"] == "/api/v1/test/bad" {
				found = true
				if got := it.Fields["detail"]; got != "参数格式非法" {
					t.Fatalf("gzip 包装下 400 detail 不应丢失，期望=参数格式非法，实际=%q", got)
				}
			}
		}
		if !found {
			t.Fatalf("未找到 /api/v1/test/bad 的 API 请求被拒日志，items=%+v", res.Items)
		}
	})
}

func TestMiddlewareSuppressesClientCanceledErrorLogs(t *testing.T) {
	ctx := context.Background()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	srv := &Server{deps: Dependencies{Logs: logMgr}}
	wrap := func(h http.HandlerFunc) http.Handler {
		return srv.traceAndRecoverMiddleware(srv.corsMiddleware(srv.gzipMiddleware(h)))
	}

	t.Run("客户端主动取消请求不记为API错误", func(t *testing.T) {
		reqCtx, cancel := context.WithCancel(context.Background())
		handler := wrap(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			writeDetailError(w, http.StatusInternalServerError, "查询订阅列表失败")
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/", nil).WithContext(reqCtx)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		res, qerr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 20})
		if qerr != nil {
			t.Fatal(qerr)
		}
		for _, it := range res.Items {
			if it.Fields["path"] == "/api/v1/subscribe/" {
				t.Fatalf("客户端主动取消的请求不应写入系统异常日志，实际=%+v", it)
			}
		}
	})

	t.Run("服务端超时DeadlineExceeded仍必须记录API异常", func(t *testing.T) {
		reqCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		handler := wrap(func(w http.ResponseWriter, r *http.Request) {
			writeDetailError(w, http.StatusBadGateway, "上游数据源暂时不可用: timeout")
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/discover/tmdb_movies", nil).WithContext(reqCtx)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		res, qerr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 20})
		if qerr != nil {
			t.Fatal(qerr)
		}
		found := false
		for _, it := range res.Items {
			if it.Message == "API 请求异常" && it.Fields["path"] == "/api/v1/discover/tmdb_movies" {
				found = true
				if got := it.Fields["detail"]; got != "上游数据源暂时不可用: timeout" {
					t.Fatalf("超时异常 detail 不符，实际=%q", got)
				}
			}
		}
		if !found {
			t.Fatalf("DeadlineExceeded 必须继续记录 API 请求异常，items=%+v", res.Items)
		}
	})

	t.Run("客户端取消但handler发生panic仍必须记录panic日志", func(t *testing.T) {
		reqCtx, cancel := context.WithCancel(context.Background())
		handler := wrap(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			panic("boom")
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test/panic", nil).WithContext(reqCtx)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		res, qerr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 20})
		if qerr != nil {
			t.Fatal(qerr)
		}
		found := false
		for _, it := range res.Items {
			if it.Message == "HTTP 请求触发未捕获 panic" && it.Fields["path"] == "/api/v1/test/panic" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("即便 ctx 已取消，未捕获 panic 也必须记录错误日志，items=%+v", res.Items)
		}
	})
}
