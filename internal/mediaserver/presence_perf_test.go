package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestManagerFindMediaPresence_SingleflightAndCancelIsolation(t *testing.T) {
	var idCalls atomic.Int64
	var searchCalls atomic.Int64
	inItems := make(chan struct{}, 4)
	releaseItems := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				idCalls.Add(1)
				select {
				case inItems <- struct{}{}:
				default:
				}
				<-releaseItems
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-shared",
							"ParentId":       "lib-mv",
							"Type":           "Movie",
							"Name":           "Shared Movie",
							"ProductionYear": 2026,
							"ProviderIds":    map[string]string{"Tmdb": "910001"},
						},
					},
				})
				return
			}
			searchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{Name: "EmbyA", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// 预热 userID，隔离统计
	if _, err := mgr.ListUsers(context.Background(), "EmbyA"); err != nil {
		t.Fatal(err)
	}

	ctxCancel, cancelA := context.WithCancel(context.Background())
	defer cancelA()

	const callers = 6
	results := make([]MediaPresence, callers)
	var wg sync.WaitGroup
	wg.Add(callers)

	// 调用方 0：即将主动取消
	go func() {
		defer wg.Done()
		results[0] = mgr.FindMediaPresence(ctxCancel, domain.MediaTypeMovie, 910001, "", "Shared Movie", "2026")
	}()

	// 等待共享请求已发出到模拟 Emby
	<-inItems

	// 其余 5 个调用方并发汇入同一个在途 flight
	for i := 1; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = mgr.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 910001, "", "Shared Movie", "2026")
		}(i)
	}

	// 短暂等待并发汇入后取消调用方 0，验证其退出不会取消共享上游查询
	time.Sleep(25 * time.Millisecond)
	cancelA()
	time.Sleep(15 * time.Millisecond)
	close(releaseItems)
	wg.Wait()

	if got := idCalls.Load(); got != 1 {
		t.Fatalf("期望 6 路并发查询合并为 1 次上游 ID 查询，实际=%d", got)
	}
	if got := searchCalls.Load(); got != 0 {
		t.Fatalf("ID 命中时不应触发片名回退，实际=%d", got)
	}
	if results[0].MovieExists {
		t.Fatalf("已取消调用方 0 不应拿到成功结果: %+v", results[0])
	}
	for i := 1; i < callers; i++ {
		if !results[i].MovieExists || len(results[i].MatchedItems) != 1 || results[i].MatchedItems[0].ItemID != "m-shared" {
			t.Fatalf("调用方 %d 应不受调用方 0 取消影响并拿到命中结果，实际=%+v", i, results[i])
		}
	}
}

func TestManagerFindMediaPresence_NegativeCacheAndInvalidation(t *testing.T) {
	var idCalls atomic.Int64
	var searchCalls atomic.Int64
	var addedMovie atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			q := r.URL.Query()
			if q.Get("AnyProviderIdEquals") != "" {
				idCalls.Add(1)
				if addedMovie.Load() && q.Get("IncludeItemTypes") == "Movie" && q.Get("AnyProviderIdEquals") == "tmdb.920001" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items": []map[string]any{
							{
								"Id":             "m-new-1",
								"ParentId":       "lib-mv",
								"Type":           "Movie",
								"Name":           "Fresh Movie",
								"ProductionYear": 2026,
								"ProviderIds":    map[string]string{"Tmdb": "920001"},
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
				return
			}
			if q.Get("SearchTerm") != "" {
				searchCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{Name: "Emby1", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(ServerConfig{Name: "Emby2", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k2", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. 首次查询未收录影片：2 台 Emby 各查 1 次 ID + 1 次片名回退
	p1 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920001, "", "Fresh Movie", "2026")
	if !p1.QueriedAny || p1.MovieExists || len(p1.FailedServers) != 0 {
		t.Fatalf("首次未收录结果异常: %+v", p1)
	}
	if idCalls.Load() != 2 || searchCalls.Load() != 2 {
		t.Fatalf("首次 2 台 Emby 期望 id=2 search=2，实际 id=%d search=%d", idCalls.Load(), searchCalls.Load())
	}

	// 2. 重复查询同影片命中短时负缓存：0 次上游请求
	p2 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920001, "", "Fresh Movie", "2026")
	if !p2.QueriedAny || p2.MovieExists {
		t.Fatalf("命中负缓存时应返回 QueriedAny=true, MovieExists=false: %+v", p2)
	}
	if idCalls.Load() != 2 || searchCalls.Load() != 2 {
		t.Fatalf("重复查询命中负缓存不应增加上游请求，实际 id=%d search=%d", idCalls.Load(), searchCalls.Load())
	}

	// 3. 不同类型（TV）与同名异年（2025）绝不串用电影 2026 的负缓存
	_ = mgr.FindMediaPresence(ctx, domain.MediaTypeTV, 920001, "", "Fresh Movie", "2026")
	if idCalls.Load() != 4 {
		t.Fatalf("TV 查询不应复用 Movie 负缓存，实际 id=%d", idCalls.Load())
	}
	_ = mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920001, "", "Fresh Movie", "2025")
	if idCalls.Load() != 6 {
		t.Fatalf("不同年份查询不应复用 2026 负缓存，实际 id=%d", idCalls.Load())
	}

	// 4. 远端新增入库后，显式 InvalidatePresenceCache 立即失效并命中
	addedMovie.Store(true)
	mgr.InvalidatePresenceCache()
	p3 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920001, "", "Fresh Movie", "2026")
	if !p3.MovieExists || len(p3.MatchedItems) == 0 {
		t.Fatalf("失效负缓存后应立即命中新增入库电影，实际=%+v", p3)
	}

	// 5. 配置变更（Register 更新/新增实例）推进配置版本并失效负缓存
	addedMovie.Store(false)
	_ = mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920002, "", "Config Change Movie", "2026")
	beforeID := idCalls.Load()
	_ = mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920002, "", "Config Change Movie", "2026")
	if idCalls.Load() != beforeID {
		t.Fatalf("配置未变前应命中负缓存，实际 id=%d before=%d", idCalls.Load(), beforeID)
	}
	prevVer := mgr.ConfigVersion()
	if _, err := mgr.Register(ServerConfig{Name: "Emby2", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k2-updated", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if mgr.ConfigVersion() <= prevVer {
		t.Fatalf("Register 应递增 ConfigVersion: prev=%d curr=%d", prevVer, mgr.ConfigVersion())
	}
	_ = mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 920002, "", "Config Change Movie", "2026")
	if idCalls.Load() != beforeID+2 {
		t.Fatalf("配置变更后负缓存必须失效并重新回源，实际 id=%d want=%d", idCalls.Load(), beforeID+2)
	}

	// 6. WithFreshPresenceCheck 绕过负缓存直接穿透回源
	beforeFresh := idCalls.Load()
	_ = mgr.FindMediaPresence(WithFreshPresenceCheck(ctx), domain.MediaTypeMovie, 920002, "", "Config Change Movie", "2026")
	if idCalls.Load() != beforeFresh+2 {
		t.Fatalf("WithFreshPresenceCheck 必须穿透负缓存，实际 id=%d want=%d", idCalls.Load(), beforeFresh+2)
	}
}

func TestManagerFindMediaPresence_PartialFailureNeverNegativeCached(t *testing.T) {
	var okCalls atomic.Int64
	var flakyCalls atomic.Int64
	var flakyFail atomic.Bool
	flakyFail.Store(true)

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				okCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer okSrv.Close()

	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u2", "Name": "admin"}})
		case "/emby/Users/u2/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				flakyCalls.Add(1)
			}
			if flakyFail.Load() {
				http.Error(w, "upstream temporary outage", http.StatusServiceUnavailable)
				return
			}
			if r.URL.Query().Get("AnyProviderIdEquals") == "tmdb.930001" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "flaky-hit-1",
							"ParentId":       "lib-mv",
							"Type":           "Movie",
							"Name":           "Recovered Movie",
							"ProductionYear": 2026,
							"ProviderIds":    map[string]string{"Tmdb": "930001"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer flakySrv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{Name: "EmbyOK", Type: ServerTypeEmby, Host: okSrv.URL, APIKey: "k1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(ServerConfig{Name: "EmbyFlaky", Type: ServerTypeEmby, Host: flakySrv.URL, APIKey: "k2", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// 1. EmbyFlaky 返回 503：产生部分失败，绝不可写入负缓存
	p1 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 930001, "", "Recovered Movie", "2026")
	if p1.MovieExists {
		t.Fatalf("首次不应命中: %+v", p1)
	}
	if len(p1.FailedServers) != 1 || p1.FailedServers[0] != "EmbyFlaky" {
		t.Fatalf("期望 FailedServers=[EmbyFlaky]，实际=%+v", p1.FailedServers)
	}

	// 2. 再次查询仍须穿透回源，不得命中负缓存
	p2 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 930001, "", "Recovered Movie", "2026")
	if okCalls.Load() != 2 || flakyCalls.Load() != 2 {
		t.Fatalf("部分失败结果严禁缓存，后续查询必须重试回源，实际 ok=%d flaky=%d", okCalls.Load(), flakyCalls.Load())
	}
	if len(p2.FailedServers) != 1 {
		t.Fatalf("第 2 次仍应上报失败实例: %+v", p2.FailedServers)
	}

	// 3. EmbyFlaky 恢复后，下一次请求立即命中已入库
	flakyFail.Store(false)
	p3 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 930001, "", "Recovered Movie", "2026")
	if !p3.MovieExists || len(p3.MatchedItems) != 1 || p3.MatchedItems[0].ItemID != "flaky-hit-1" {
		t.Fatalf("故障恢复后应立刻重试命中已入库，实际=%+v", p3)
	}
}

func TestManagerFindMediaPresence_TimeoutNeverNegativeCached(t *testing.T) {
	var calls atomic.Int64
	var slow atomic.Bool
	slow.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				calls.Add(1)
			}
			if slow.Load() {
				time.Sleep(180 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{
		Name:           "EmbySlow",
		Type:           ServerTypeEmby,
		Host:           srv.URL,
		APIKey:         "k1",
		Enabled:        true,
		RequestTimeout: 60 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	// 先快速预热 userID
	slow.Store(false)
	if _, err := mgr.ListUsers(context.Background(), "EmbySlow"); err != nil {
		t.Fatal(err)
	}
	slow.Store(true)

	p1 := mgr.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 940001, "", "Timeout Movie", "2026")
	if len(p1.FailedServers) != 1 || p1.FailedServers[0] != "EmbySlow" {
		t.Fatalf("超时查询必须上报 FailedServers=[EmbySlow]，实际=%+v", p1.FailedServers)
	}

	// 恢复正常延迟后，下一次请求必须重试回源而非命中负缓存
	slow.Store(false)
	p2 := mgr.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 940001, "", "Timeout Movie", "2026")
	if !p2.QueriedAny || len(p2.FailedServers) != 0 {
		t.Fatalf("超时恢复后应正常完成查询: %+v", p2)
	}
	if calls.Load() != 2 {
		t.Fatalf("超时后严禁写负缓存，应重试回源 2 次，实际=%d", calls.Load())
	}
}

type stubNotQueriedPresenceClient struct {
	cfg   ServerConfig
	calls atomic.Int64
}

func (s *stubNotQueriedPresenceClient) Config() ServerConfig                                        { return s.cfg }
func (s *stubNotQueriedPresenceClient) TestConnection(context.Context) error                        { return nil }
func (s *stubNotQueriedPresenceClient) GetLibraries(context.Context) ([]Library, error)             { return nil, nil }
func (s *stubNotQueriedPresenceClient) GetItemMeta(context.Context, string) (*domain.MediaServerItemMeta, error) {
	return nil, nil
}
func (s *stubNotQueriedPresenceClient) GetNextEpisodes(context.Context, string, int) ([]domain.MediaServerItemMeta, error) {
	return nil, nil
}
func (s *stubNotQueriedPresenceClient) ListUsers(context.Context) ([]domain.MediaServerUser, error) {
	return nil, nil
}
func (s *stubNotQueriedPresenceClient) RefreshByPaths(context.Context, []string) error { return nil }
func (s *stubNotQueriedPresenceClient) RefreshRoot(context.Context) error              { return nil }
func (s *stubNotQueriedPresenceClient) FindMediaPresence(
	_ context.Context,
	_ domain.MediaType,
	_ int,
	_, _, _ string,
) (MediaPresence, error) {
	s.calls.Add(1)
	return MediaPresence{
		QueriedAny:     false,
		SeasonEpisodes: make(map[int][]int),
	}, nil
}

func TestManagerFindMediaPresence_NotQueriedAnyNoFailedServerAndNoNegativeCache(t *testing.T) {
	var okCalls atomic.Int64
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				okCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer okSrv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{
		Name:    "EmbyOK",
		Type:    ServerTypeEmby,
		Host:    okSrv.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	stub := &stubNotQueriedPresenceClient{
		cfg: ServerConfig{Name: "SkipServer", Type: ServerTypeEmby, Enabled: true},
	}
	mgr.mu.Lock()
	mgr.clients[stub.cfg.Name] = stub
	mgr.mu.Unlock()
	mgr.configVersion.Add(1)
	mgr.InvalidatePresenceCache()

	ctx := context.Background()
	p1 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 945001, "", "Skipped Query Movie", "2026")
	if len(p1.FailedServers) != 0 {
		t.Fatalf("客户端返回 err==nil && !QueriedAny 时不应写入 FailedServers，实际=%v", p1.FailedServers)
	}
	if !p1.QueriedAny {
		t.Fatalf("其他正常实例完成查询时应保留 QueriedAny=true: %+v", p1)
	}

	// 因存在未实际完成查询的实例，绝不可写入负缓存，后续查询必须重试回源
	p2 := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 945001, "", "Skipped Query Movie", "2026")
	if len(p2.FailedServers) != 0 {
		t.Fatalf("第 2 次查询同样不应污染 FailedServers，实际=%v", p2.FailedServers)
	}
	if stub.calls.Load() != 2 || okCalls.Load() != 2 {
		t.Fatalf("未全部实际查询时严禁写负缓存，后续请求应重试回源，实际 stub=%d ok=%d", stub.calls.Load(), okCalls.Load())
	}
}
