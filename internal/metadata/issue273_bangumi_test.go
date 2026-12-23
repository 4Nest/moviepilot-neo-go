package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBangumiDefaultTimeoutIs30Seconds(t *testing.T) {
	cli := NewBangumiClient(BangumiConfig{})
	if got := cli.HTTPTimeout(); got != 30*time.Second {
		t.Fatalf("默认 BangumiClient 超时应为 30s，实际=%v", got)
	}
	cli.SetHTTPClient(nil)
	if got := cli.HTTPTimeout(); got != 30*time.Second {
		t.Fatalf("SetHTTPClient(nil) 后超时应回落 30s，实际=%v", got)
	}
}

func TestBangumiDoJSONPreservesAndSanitizesTransportErrors(t *testing.T) {
	t.Run("客户端超时保留DeadlineExceeded与net.Error.Timeout并归类为timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		cli := NewBangumiClient(BangumiConfig{
			BaseURL:    srv.URL,
			HTTPClient: &http.Client{Timeout: 40 * time.Millisecond},
		})
		cli.retryBackoff = 5 * time.Millisecond

		_, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
		if err == nil {
			t.Fatalf("预期触发超时错误，实际为 nil")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("超时错误应满足 errors.Is(err, context.DeadlineExceeded)，实际 err=%v", err)
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("超时错误应满足 net.Error.Timeout()==true，实际 err=%v", err)
		}
		if got := ClassifyError(err); got != "timeout" {
			t.Fatalf("ClassifyError 应返回 timeout，实际=%q (err=%v)", got, err)
		}
		if !strings.Contains(err.Error(), "/v0/subjects") {
			t.Fatalf("错误消息应包含请求路径，实际=%q", err.Error())
		}
	})

	t.Run("url.Error脱敏剥离代理账密敏感query与本机路径并保留错误分类", func(t *testing.T) {
		fakeLocalPath := "/" + "Users" + "/demo_tester/private/config.yaml"
		rawProxyErr := &url.Error{
			Op:  "Get",
			URL: "https://user_secret:pass_secret@api.bgm.example/v0/subjects?access_token=tok_secret_999&type=2",
			Err: fmt.Errorf("proxyconnect tcp: error connecting to proxy http://proxy_admin:proxy_s3cr3t@proxy.example.test:7890?api_key=k_secret: dial tcp proxy.example.test:7890: read %s: connection refused", fakeLocalPath),
		}
		cli := NewBangumiClient(BangumiConfig{
			BaseURL: "https://api.bgm.example",
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, rawProxyErr
				}),
			},
		})
		cli.retryBackoff = time.Millisecond

		_, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
		if err == nil {
			t.Fatalf("预期返回代理连接错误，实际为 nil")
		}
		msg := err.Error()
		for _, forbidden := range []string{"user_secret", "pass_secret", "tok_secret_999", "proxy_admin", "proxy_s3cr3t", "k_secret", "demo_tester"} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("错误消息泄露敏感信息 %q: %s", forbidden, msg)
			}
		}
		if !strings.Contains(msg, "proxyconnect") || !strings.Contains(msg, "proxy.example.test:7890") {
			t.Fatalf("错误消息应保留代理故障根因，实际=%q", msg)
		}
		if got := ClassifyError(err); got != "proxy_error" {
			t.Fatalf("代理错误分类期望 proxy_error，实际=%q (err=%v)", got, err)
		}
		var outUE *url.Error
		if errors.As(err, &outUE) {
			for _, forbidden := range []string{"user_secret", "pass_secret", "tok_secret_999"} {
				if strings.Contains(outUE.URL, forbidden) || strings.Contains(outUE.Error(), forbidden) {
					t.Fatalf("包装链中 *url.Error 未彻底脱敏 %q: url=%q err=%q", forbidden, outUE.URL, outUE.Error())
				}
			}
		}
	})

	t.Run("错误分类覆盖rate_limited/auth_or_blocked/network_error/timeout", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want string
		}{
			{"timeout_sentinel", fmt.Errorf("Bangumi 请求失败 (/v0/subjects): %w", context.DeadlineExceeded), "timeout"},
			{"rate_limited", errors.New("Bangumi HTTP 429 (/v0/subjects)"), "rate_limited"},
			{"auth_401", errors.New("Bangumi HTTP 401 (/v0/subjects)"), "auth_or_blocked"},
			{"auth_403", errors.New("Bangumi HTTP 403 (/v0/subjects)"), "auth_or_blocked"},
			{"dns_network", errors.New("Bangumi 请求失败 (/v0/subjects): dial tcp: lookup api.bgm.example: no such host"), "network_error"},
			{"tls_network", errors.New("Bangumi 请求失败 (/v0/subjects): tls: handshake failure"), "network_error"},
			{"eof_network", errors.New("Bangumi 读取响应失败 (/v0/subjects): unexpected EOF"), "network_error"},
			{"proxy", errors.New("Bangumi 请求失败 (/v0/subjects): proxyconnect tcp: connection refused"), "proxy_error"},
		}
		for _, tc := range cases {
			if got := ClassifyError(tc.err); got != tc.want {
				t.Fatalf("case=%s: ClassifyError=%q, want=%q", tc.name, got, tc.want)
			}
		}
	})
}

func TestBangumiDoJSONRetryPolicy(t *testing.T) {
	subjectPayload := `{"data":[{"id":400602,"name":"Frieren","name_cn":"葬送的芙莉莲","platform":"TV","date":"2023-09-29","rating":{"score":8.9,"total":10000,"rank":1}}]}`

	t.Run("GET遇502/503/504/429瞬态失败重试1次后成功", func(t *testing.T) {
		for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests} {
			status := status
			t.Run(fmt.Sprintf("HTTP_%d", status), func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := hits.Add(1)
					if n == 1 {
						if status == http.StatusTooManyRequests {
							// 传入超大 Retry-After 验证严格受 maxRetryAfter 上限约束
							w.Header().Set("Retry-After", "60")
						}
						w.WriteHeader(status)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(subjectPayload))
				}))
				defer srv.Close()

				cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
				cli.retryBackoff = 5 * time.Millisecond
				cli.maxRetryAfter = 15 * time.Millisecond

				start := time.Now()
				items, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("HTTP %d 重试 1 次应成功，实际 err=%v", status, err)
				}
				if hits.Load() != 2 {
					t.Fatalf("期望总计尝试 2 次，实际=%d", hits.Load())
				}
				if len(items) != 1 || items[0].BangumiID != 400602 {
					t.Fatalf("返回结果异常: %+v", items)
				}
				if elapsed > time.Second {
					t.Fatalf("Retry-After 上限未生效，耗时过长=%v", elapsed)
				}
			})
		}
	})

	t.Run("GET遇单次客户端超时或临时EOF/连接重置重试1次后成功", func(t *testing.T) {
		t.Run("timeout_retry_success", func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					select {
					case <-time.After(200 * time.Millisecond):
					case <-r.Context().Done():
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(subjectPayload))
			}))
			defer srv.Close()

			cli := NewBangumiClient(BangumiConfig{
				BaseURL:    srv.URL,
				HTTPClient: &http.Client{Timeout: 50 * time.Millisecond},
			})
			cli.retryBackoff = 5 * time.Millisecond

			items, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
			if err != nil {
				t.Fatalf("单次超时后重试应成功，实际 err=%v", err)
			}
			if hits.Load() != 2 || len(items) != 1 {
				t.Fatalf("期望尝试 2 次且返回 1 条，实际 hits=%d len=%d", hits.Load(), len(items))
			}
		})

		t.Run("conn_reset_and_eof_retry_success", func(t *testing.T) {
			for _, simErr := range []error{io.ErrUnexpectedEOF, syscall.ECONNRESET} {
				var hits atomic.Int32
				cli := NewBangumiClient(BangumiConfig{
					BaseURL: "https://api.bgm.example",
					HTTPClient: &http.Client{
						Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
							if hits.Add(1) == 1 {
								return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: simErr}
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(subjectPayload)),
							}, nil
						}),
					},
				})
				cli.retryBackoff = 2 * time.Millisecond

				items, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
				if err != nil || hits.Load() != 2 || len(items) != 1 {
					t.Fatalf("错误 %v 重试应成功: hits=%d len=%d err=%v", simErr, hits.Load(), len(items), err)
				}
			}
		})
	})

	t.Run("持续502最多尝试2次即返回错误", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()

		cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		cli.retryBackoff = 2 * time.Millisecond

		_, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
		if err == nil {
			t.Fatalf("预期返回 502 错误")
		}
		if hits.Load() != 2 {
			t.Fatalf("最多重试 1 次（总计 2 次），实际=%d", hits.Load())
		}
	})

	t.Run("非幂等POST与400/404/401/403不重试", func(t *testing.T) {
		var postHits atomic.Int32
		postSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			postHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer postSrv.Close()

		postCli := NewBangumiClient(BangumiConfig{BaseURL: postSrv.URL, HTTPClient: postSrv.Client()})
		postCli.retryBackoff = 2 * time.Millisecond
		if _, err := postCli.SearchSubjects(context.Background(), "葬送", []int{2}, 10, 0); err == nil {
			t.Fatalf("POST 502 应报错")
		}
		if postHits.Load() != 1 {
			t.Fatalf("非幂等 POST 不应重试，实际尝试=%d", postHits.Load())
		}

		for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden} {
			var getHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				getHits.Add(1)
				w.WriteHeader(code)
			}))
			cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
			cli.retryBackoff = 2 * time.Millisecond
			_, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
			srv.Close()
			if err == nil || getHits.Load() != 1 {
				t.Fatalf("HTTP %d 不应重试，实际 hits=%d err=%v", code, getHits.Load(), err)
			}
		}
	})

	t.Run("ctx取消或剩余预算不足时立即停止不重试", func(t *testing.T) {
		// 1) 退避等待期间取消 ctx
		var cancelHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancelHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()

		cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		cli.retryBackoff = 500 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()
		_, err := cli.BrowseSubjects(ctx, 2, "", "rank", 0, 20, 0)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("退避期间取消 ctx 应返回 context.Canceled，实际=%v", err)
		}
		if cancelHits.Load() != 1 {
			t.Fatalf("取消 ctx 后不应发起第 2 次请求，实际=%d", cancelHits.Load())
		}

		// 2) 外层 ctx 剩余 deadline 小于退避时长时立即停止不硬等
		var budgetHits atomic.Int32
		budgetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			budgetHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer budgetSrv.Close()

		budgetCli := NewBangumiClient(BangumiConfig{BaseURL: budgetSrv.URL, HTTPClient: budgetSrv.Client()})
		budgetCli.retryBackoff = 400 * time.Millisecond

		shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer shortCancel()
		start := time.Now()
		_, err = budgetCli.BrowseSubjects(shortCtx, 2, "", "rank", 0, 20, 0)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("预期返回 503 错误")
		}
		if budgetHits.Load() != 1 {
			t.Fatalf("剩余预算不足时不应发起第 2 次请求，实际=%d", budgetHits.Load())
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("剩余预算不足时应立即退出而非硬等退避，耗时=%v", elapsed)
		}
	})
}

func TestAggregatorBangumiDiscoverStaleOnErrorAndSingleflight(t *testing.T) {
	t.Run("fresh命中_过期刷新成功_上游失败回退stale并记WARN", func(t *testing.T) {
		logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
		if err != nil {
			t.Fatal(err)
		}
		defer logMgr.Close(context.Background())

		var mode atomic.Int32 // 1=v1成功, 2=v2成功, 3=502故障
		var upstreamHits atomic.Int32
		mode.Store(1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load() {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{"id": 1001, "name": "Version One", "name_cn": "第一版快照", "date": "2024-01-01"},
					},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{"id": 1002, "name": "Version Two", "name_cn": "第二版快照", "date": "2025-01-01"},
					},
				})
			default:
				w.WriteHeader(http.StatusBadGateway)
			}
		}))
		defer srv.Close()

		bgm := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		bgm.retryBackoff = 2 * time.Millisecond
		agg := NewAggregator(AggregatorConfig{
			Bangumi: bgm,
			Logger:  logMgr.Logger(domain.ScopeMetadata),
		})
		defer agg.Close()
		agg.bangumiFreshTTL = 60 * time.Millisecond
		agg.bangumiStaleTTL = 2 * time.Second

		req := DiscoverRequest{
			Sources:     []string{SourceBangumi},
			Category:    "discover",
			SubjectType: 2,
			SortBy:      "rank",
			Page:        1,
			Limit:       20,
		}

		// 1. 首次拉取成功（v1）
		items, err := agg.Discover(context.Background(), req)
		if err != nil || len(items) != 1 || items[0].BangumiID != 1001 {
			t.Fatalf("首次 Discover 失败: items=%+v err=%v", items, err)
		}
		if upstreamHits.Load() != 1 {
			t.Fatalf("首次请求上游命中期望 1，实际=%d", upstreamHits.Load())
		}

		// 2. fresh 窗口内命中缓存，不访问上游
		items, err = agg.Discover(context.Background(), req)
		if err != nil || len(items) != 1 || items[0].BangumiID != 1001 {
			t.Fatalf("fresh 缓存命中异常: items=%+v err=%v", items, err)
		}
		if upstreamHits.Load() != 1 {
			t.Fatalf("fresh 命中不应打上游，实际=%d", upstreamHits.Load())
		}

		// 3. 等待 fresh 过期后，上游刷新成功（v2）
		time.Sleep(90 * time.Millisecond)
		mode.Store(2)
		items, err = agg.Discover(context.Background(), req)
		if err != nil || len(items) != 1 || items[0].BangumiID != 1002 {
			t.Fatalf("过期后刷新应拿到 v2: items=%+v err=%v", items, err)
		}

		// 4. 再次等待 fresh 过期，上游变 502 -> 优雅回退至 v2 stale 快照并记录 WARN 日志
		time.Sleep(90 * time.Millisecond)
		mode.Store(3)
		items, err = agg.Discover(context.Background(), req)
		if err != nil {
			t.Fatalf("存在有效 stale 快照时上游 502 不应报错，实际 err=%v", err)
		}
		if len(items) != 1 || items[0].BangumiID != 1002 || items[0].Title != "第二版快照" {
			t.Fatalf("应回退到最新 stale 快照 v2，实际=%+v", items)
		}

		metaLogs, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeMetadata, Limit: 20})
		foundStaleWarn := false
		for _, rec := range metaLogs.Items {
			if rec.Level == "WARN" && strings.Contains(rec.Message, "已回退至缓存旧快照") && rec.Fields["site"] == SourceBangumi {
				foundStaleWarn = true
				break
			}
		}
		if !foundStaleWarn {
			t.Fatalf("回退 stale 快照时应记录 WARN 日志，实际 logs=%+v", metaLogs.Items)
		}

		// 5. ClearDiscoverCache 清空后，stale 也一并失效，上游故障必须返回真实错误
		agg.ClearDiscoverCache()
		items, err = agg.Discover(context.Background(), req)
		if err == nil || len(items) != 0 {
			t.Fatalf("清空缓存后上游故障应返回错误而非旧快照或假空列表: items=%+v err=%v", items, err)
		}
	})

	t.Run("冷缓存首次超时或502必须返回明确错误绝不返回假空列表", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		bgm := NewBangumiClient(BangumiConfig{
			BaseURL:    srv.URL,
			HTTPClient: &http.Client{Timeout: 35 * time.Millisecond},
		})
		bgm.retryBackoff = 2 * time.Millisecond
		agg := NewAggregator(AggregatorConfig{Bangumi: bgm})
		defer agg.Close()

		items, err := agg.Discover(context.Background(), DiscoverRequest{
			Sources:     []string{SourceBangumi},
			Category:    "discover",
			SubjectType: 2,
			SortBy:      "rank",
			Page:        1,
			Limit:       20,
		})
		if err == nil {
			t.Fatalf("冷缓存上游超时必须返回错误，实际 items=%+v", items)
		}
		if len(items) != 0 {
			t.Fatalf("冷缓存失败不应返回非空列表: %+v", items)
		}
		if got := ClassifyError(err); got != "timeout" {
			t.Fatalf("冷缓存超时错误分类应为 timeout，实际=%q (err=%v)", got, err)
		}
	})

	t.Run("Bangumi日历同样支持stale-on-error", func(t *testing.T) {
		var fail atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"weekday": map[string]any{"id": 1, "en": "Mon", "cn": "星期一"},
					"items": []map[string]any{
						{"id": 2001, "name": "Cal Show", "name_cn": "日历旧番"},
					},
				},
			})
		}))
		defer srv.Close()

		bgm := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		bgm.retryBackoff = 2 * time.Millisecond
		agg := NewAggregator(AggregatorConfig{Bangumi: bgm})
		defer agg.Close()
		agg.bangumiFreshTTL = 40 * time.Millisecond
		agg.bangumiStaleTTL = 2 * time.Second

		req := DiscoverRequest{Sources: []string{SourceBangumi}, Category: "calendar", Page: 1, Limit: 20}
		if items, err := agg.Recommend(context.Background(), req); err != nil || len(items) != 1 {
			t.Fatalf("首次 calendar 拉取失败: items=%+v err=%v", items, err)
		}
		time.Sleep(70 * time.Millisecond)
		fail.Store(true)
		items, err := agg.Recommend(context.Background(), req)
		if err != nil || len(items) != 1 || items[0].BangumiID != 2001 {
			t.Fatalf("calendar 过期遇 503 应回退 stale 快照: items=%+v err=%v", items, err)
		}
	})

	t.Run("并发同页Bangumi请求经singleflight合并仅打上游1次", func(t *testing.T) {
		var hits atomic.Int32
		started := make(chan struct{}, 1)
		gate := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": 3001, "name": "Concurrent Anime", "name_cn": "并发测试番"},
				},
			})
		}))
		defer srv.Close()

		bgm := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{Bangumi: bgm})
		defer agg.Close()

		req := DiscoverRequest{
			Sources:     []string{SourceBangumi},
			Category:    "discover",
			SubjectType: 2,
			SortBy:      "rank",
			Page:        1,
			Limit:       20,
		}

		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				items, err := agg.Discover(context.Background(), req)
				if err != nil {
					errs <- err
					return
				}
				if len(items) != 1 || items[0].BangumiID != 3001 {
					errs <- fmt.Errorf("unexpected items: %+v", items)
				}
			}()
		}
		<-started
		time.Sleep(25 * time.Millisecond)
		close(gate)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("并发请求失败: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("singleflight 应将 %d 个并发请求合并为 1 次上游调用，实际=%d", workers, hits.Load())
		}
	})
}

func TestBangumiCalendarAndSubjectsImageURLHTTPSNormalization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendar":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"weekday": map[string]any{"id": 5, "en": "Fri", "cn": "星期五"},
					"items": []map[string]any{
						{
							"id":      501,
							"name_cn": "HTTP封面升级",
							"images":  map[string]any{"large": "http://lain.bgm.tv/pic/cover/l/ab/cd/501.jpg"},
						},
						{
							"id":      502,
							"name_cn": "大写HTTP封面升级",
							"images":  map[string]any{"common": "HTTP://LAIN.BGM.TV/pic/cover/c/502.jpg"},
						},
						{
							"id":      503,
							"name_cn": "外域封面不误改",
							"images":  map[string]any{"large": "http://cdn.example.test/cover/503.jpg"},
						},
						{
							"id":      504,
							"name_cn": "混淆域名不误改",
							"images":  map[string]any{"large": "http://lain.bgm.tv.other.example/504.jpg"},
						},
					},
				},
			})
		case "/v0/subjects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":      601,
						"name_cn": "索引HTTPS保持",
						"images":  map[string]any{"large": "https://lain.bgm.tv/pic/cover/l/601.jpg"},
					},
					{
						"id":      602,
						"name_cn": "索引HTTP也升级",
						"images":  map[string]any{"medium": "http://lain.bgm.tv/pic/cover/m/602.jpg"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})

	days, err := cli.GetDailyCalendar(context.Background())
	if err != nil {
		t.Fatalf("GetDailyCalendar 失败: %v", err)
	}
	if len(days) != 1 || len(days[0].Items) != 4 {
		t.Fatalf("日历条目数异常: %+v", days)
	}
	wantCal := []string{
		"https://lain.bgm.tv/pic/cover/l/ab/cd/501.jpg",
		"https://lain.bgm.tv/pic/cover/c/502.jpg",
		"http://cdn.example.test/cover/503.jpg",
		"http://lain.bgm.tv.other.example/504.jpg",
	}
	for i, want := range wantCal {
		if got := days[0].Items[i].PosterPath; got != want {
			t.Fatalf("calendar item[%d] PosterPath=%q, want=%q", i, got, want)
		}
	}

	subs, err := cli.BrowseSubjects(context.Background(), 2, "", "rank", 0, 20, 0)
	if err != nil {
		t.Fatalf("BrowseSubjects 失败: %v", err)
	}
	if len(subs) != 2 {
		t.Fatalf("索引条目数异常: %+v", subs)
	}
	if subs[0].PosterPath != "https://lain.bgm.tv/pic/cover/l/601.jpg" {
		t.Fatalf("HTTPS URL 不应被改动: %q", subs[0].PosterPath)
	}
	if subs[1].PosterPath != "https://lain.bgm.tv/pic/cover/m/602.jpg" {
		t.Fatalf("索引 HTTP lain.bgm.tv 应升级为 HTTPS: %q", subs[1].PosterPath)
	}
}
