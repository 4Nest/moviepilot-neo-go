package workflow

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch4BMockHandler struct {
	typ      string
	name     string
	contract ActionContract
	fn       func(ctx context.Context, req ActionRequest) ActionResult
}

func (h *batch4BMockHandler) Type() string                { return h.typ }
func (h *batch4BMockHandler) Name() string                { return h.name }
func (h *batch4BMockHandler) Description() string         { return h.name }
func (h *batch4BMockHandler) Contract() ActionContract    { return h.contract }
func (h *batch4BMockHandler) DefaultData() map[string]any { return map[string]any{} }
func (h *batch4BMockHandler) Execute(ctx context.Context, req ActionRequest) ActionResult {
	return h.fn(ctx, req)
}

// TestBatch4B_R09_02_FailStopCancelsConcurrentLoopAndReleasesLocker 验证 H20-R09-02：
// 当并行分支以 fail_policy="stop" 失败时，dagExecutor 立即取消所有在途并发兄弟（含 loop 轮询节点），
// 快速返回失败（Stopped=false，保留根因错误）并释放 RunLocker。
func TestBatch4B_R09_02_FailStopCancelsConcurrentLoopAndReleasesLocker(t *testing.T) {
	reg := NewRegistry()
	loopStarted := make(chan struct{})
	var loopIterations atomic.Int32
	var loopSawCancel atomic.Bool

	reg.Register(&batch4BMockHandler{
		typ:  "Batch4BFailFastAction",
		name: "失败分支",
		fn: func(_ context.Context, req ActionRequest) ActionResult {
			time.Sleep(15 * time.Millisecond)
			return ActionResult{Success: false, Done: true, Message: "模拟致命失败", Context: req.Context}
		},
	})
	reg.Register(&batch4BMockHandler{
		typ:  "Batch4BLoopAction",
		name: "并发轮询节点",
		fn: func(ctx context.Context, req ActionRequest) ActionResult {
			if loopIterations.Add(1) == 1 {
				close(loopStarted)
			}
			select {
			case <-ctx.Done():
				loopSawCancel.Store(true)
				return ActionResult{Success: false, Done: true, Message: "cancelled", Context: req.Context}
			case <-time.After(10 * time.Millisecond):
				return ActionResult{Success: false, Done: false, Message: "still waiting", Context: req.Context}
			}
		},
	})

	wf := &Workflow{
		ID:   940201,
		Name: "Batch4B FailStop Cancel Loop",
		ExecutionConfig: &ExecutionConfig{
			MaxWorkers: 4,
		},
		Actions: []Action{
			{ID: "n_fail", Type: "Batch4BFailFastAction", Name: "失败分支", FailPolicy: "stop"},
			{ID: "n_loop", Type: "Batch4BLoopAction", Name: "轮询分支", Loop: true, LoopInterval: 1},
		},
	}

	locker := NewRunLocker()
	doneCh := make(chan ExecuteResult, 1)
	go func() {
		doneCh <- ExecuteWorkflow(context.Background(), wf, ExecuteOptions{
			Registry:  reg,
			Locker:    locker,
			FromBegin: true,
		})
	}()

	<-loopStarted
	select {
	case res := <-doneCh:
		if res.Success {
			t.Fatalf("fail_policy=stop 分支失败时整体结果必须为失败")
		}
		if res.Stopped {
			t.Fatalf("内部 fail_policy=stop 中止不得误标记为外部取消 Stopped=true")
		}
		if !strings.Contains(res.ErrMsg, "模拟致命失败") {
			t.Fatalf("应保留触发中止的根因错误消息，实际=%q", res.ErrMsg)
		}
		if locker.IsRunning(wf.ID) {
			t.Fatalf("工作流结束后 RunLocker 必须已释放")
		}
		if !loopSawCancel.Load() && loopIterations.Load() > 3 {
			t.Fatalf("期望 loop 节点收到内部取消并迅速退出，实际 sawCancel=%v iterations=%d", loopSawCancel.Load(), loopIterations.Load())
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("fail_policy=stop 未取消并发 loop 兄弟节点，导致 ExecuteWorkflow 挂死")
	}
}

type batch4BPassAllFilter struct {
	mu     sync.Mutex
	called int
}

func (f *batch4BPassAllFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	f.mu.Lock()
	f.called++
	f.mu.Unlock()
	return &domain.FilterDecision{Passed: true, EncodedPriority: 100}, nil
}

// TestBatch4B_R09_03_SimulatorTorrentSamplesMatchTorrentContextContract 验证 H20-R09-03：
// Simulator 生成标准 TorrentContext 样本，live_dry_run 下 FilterTorrentsAction 完整保留样本且下游命中拦截；
// normal 离线模式下条件表达式 torrents[0].torrent_info.size > 0 求值为真且预览条目完整。
func TestBatch4B_R09_03_SimulatorTorrentSamplesMatchTorrentContextContract(t *testing.T) {
	reg := NewRegistry()

	t.Run("live_dry_run_filter_preserves_samples", func(t *testing.T) {
		filterMock := &batch4BPassAllFilter{}
		sim := NewSimulator(reg, &ActionDeps{
			TorrentFilter: filterMock,
		})
		resp := sim.Simulate(context.Background(), WorkflowSimulateRequest{
			Scenario: "live_dry_run",
			Actions: []Action{
				{ID: "fetch1", Type: "FetchTorrentsAction", Name: "搜索资源", Data: map[string]any{"search_type": "keyword", "name": "TestAnime"}},
				{ID: "filter1", Type: "FilterTorrentsAction", Name: "过滤资源", Data: map[string]any{}},
				{ID: "dl1", Type: "AddDownloadAction", Name: "添加下载", Data: map[string]any{}},
			},
			Flows: []ActionFlow{
				{ID: "f1", Source: "fetch1", Target: "filter1"},
				{ID: "f2", Source: "filter1", Target: "dl1"},
			},
		})
		if !resp.Success {
			t.Fatalf("Simulate 失败: %+v", resp.Diagnostics)
		}
		if got := resp.Nodes["fetch1"].OutputsSummary["torrents"]; got != 3 {
			t.Fatalf("期望 fetch1 产出 3 条样本，实际=%d", got)
		}
		if got := resp.Nodes["filter1"].OutputsSummary["torrents"]; got != 3 {
			t.Fatalf("期望 filter1 保留 3 条样本，实际=%d", got)
		}
		if got := len(resp.Nodes["filter1"].PreviewItems); got == 0 {
			t.Fatalf("期望 filter1 产出非空 PreviewItems")
		}
		if !resp.Nodes["dl1"].DryRunIntercepted {
			t.Fatalf("期望下游 dl1 命中样本并触发 DryRunIntercepted=true")
		}
	})

	t.Run("normal_condition_and_preview", func(t *testing.T) {
		sim := NewSimulator(reg, nil)
		resp := sim.Simulate(context.Background(), WorkflowSimulateRequest{
			Scenario: "normal",
			Actions: []Action{
				{ID: "rss1", Type: "FetchRssAction", Name: "拉取RSS", Data: map[string]any{"url": "https://example.invalid/rss"}},
				{ID: "filter1", Type: "FilterTorrentsAction", Name: "过滤资源", Data: map[string]any{}},
				{ID: "dl1", Type: "AddDownloadAction", Name: "添加下载", Data: map[string]any{}},
			},
			Flows: []ActionFlow{
				{ID: "f1", Source: "rss1", Target: "filter1"},
				{ID: "f2", Source: "filter1", Target: "dl1", Condition: `torrents[0].torrent_info.size > 0`},
			},
		})
		if !resp.Success {
			t.Fatalf("Simulate 失败: %+v", resp.Diagnostics)
		}
		if resp.Edges["f2"].State != "matched" {
			t.Fatalf("条件 torrents[0].torrent_info.size>0 应命中 matched，实际=%q", resp.Edges["f2"].State)
		}
		if resp.Nodes["dl1"].State != "success" {
			t.Fatalf("dl1 应执行成功，实际=%q", resp.Nodes["dl1"].State)
		}
		if got := len(resp.Nodes["filter1"].PreviewItems); got == 0 {
			t.Fatalf("filter1 PreviewItems 不应为空")
		}
		if got := len(resp.Nodes["rss1"].PreviewItems); got == 0 {
			t.Fatalf("rss1 PreviewItems 不应为空")
		}
	})
}

type batch4BRSSStub struct {
	items []RSSItem
}

func (s *batch4BRSSStub) FetchRSS(context.Context, RSSRequest) ([]RSSItem, error) {
	return s.items, nil
}

type batch4BRecognizerStub struct{}

func (batch4BRecognizerStub) Parse(_ context.Context, title, _ string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	return &domain.ParsedMedia{Title: title, Type: domain.MediaTypeTV}, nil
}

func (batch4BRecognizerStub) ParseBatch(_ context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		out[i] = &domain.ParsedMedia{Title: it.Title, Type: domain.MediaTypeTV}
	}
	return out, nil
}

type batch4BTimeoutFirstMediaStub struct {
	calls atomic.Int32
}

func (m *batch4BTimeoutFirstMediaStub) RecognizeByMeta(ctx context.Context, meta *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if m.calls.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &domain.MediaInfo{Title: meta.Title, Type: domain.MediaTypeTV, TMDBID: 12345}, nil
}
func (m *batch4BTimeoutFirstMediaStub) RecognizeByPath(context.Context, string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	return nil, nil, errors.New("not implemented")
}
func (m *batch4BTimeoutFirstMediaStub) ScrapeMetadata(context.Context, FileItem, *domain.ParsedMedia, *domain.MediaInfo) error {
	return nil
}
func (m *batch4BTimeoutFirstMediaStub) MediaExists(context.Context, *domain.MediaInfo) (*ExistMediaInfo, error) {
	return &ExistMediaInfo{}, nil
}
func (m *batch4BTimeoutFirstMediaStub) FetchRanking(context.Context, string) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (m *batch4BTimeoutFirstMediaStub) FetchCustomAPI(context.Context, string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type batch4BSearchStub struct {
	items []TorrentContext
}

func (s *batch4BSearchStub) SearchByTitle(context.Context, string, []int64) ([]TorrentContext, error) {
	return s.items, nil
}
func (s *batch4BSearchStub) SearchByMedia(context.Context, domain.MediaInfo, []int64) ([]TorrentContext, error) {
	return s.items, nil
}

// TestBatch4B_R09_07_OnlyNewCommitsIncrementalAfterMatchMedia 验证 H20-R09-07：
// FetchRssAction / FetchTorrentsAction 在 only_new=true + match_media=true 首次识别超时失败后，
// 不得提前污染增量基线；重试成功时完整产出新资源并提交基线，后续再次运行才去重跳过。
func TestBatch4B_R09_07_OnlyNewCommitsIncrementalAfterMatchMedia(t *testing.T) {
	t.Run("FetchRssAction_retry_keeps_fresh", func(t *testing.T) {
		rss := &batch4BRSSStub{
			items: []RSSItem{
				{Title: "Anime.S01E01.1080p", Link: "https://example.invalid/t/1", Size: 1024},
			},
		}
		media := &batch4BTimeoutFirstMediaStub{}
		deps := &ActionDeps{
			RSS:        rss,
			Recognizer: batch4BRecognizerStub{},
			Media:      media,
			Clock:      func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) },
		}

		// 第 1 轮建立存量基线（仅含 E01）
		wfInit := &Workflow{
			ID:   940701,
			Name: "R09-07 RSS Baseline",
			Actions: []Action{
				{
					ID:   "rss1",
					Type: "FetchRssAction",
					Data: map[string]any{"url": "https://example.invalid/rss", "only_new": true, "match_media": false},
				},
			},
		}
		initRes := ExecuteWorkflow(context.Background(), wfInit, ExecuteOptions{Deps: deps, FromBegin: true})
		if !initRes.Success || initRes.ExecutionState == nil || initRes.ExecutionState.Incremental["rss1"] == nil {
			t.Fatalf("首轮建立基线失败: %+v", initRes)
		}

		// 第 2 轮出现新资源 E02；第 1 次尝试超时触发第 2 次重试
		rss.items = append(rss.items, RSSItem{Title: "Anime.S01E02.1080p", Link: "https://example.invalid/t/2", Size: 2048})
		wfRetry := &Workflow{
			ID:   940701,
			Name: "R09-07 RSS Retry",
			Actions: []Action{
				{
					ID:      "rss1",
					Type:    "FetchRssAction",
					Timeout: 1,
					Retry:   &RetryConfig{MaxAttempts: 2, Interval: 0},
					Data:    map[string]any{"url": "https://example.invalid/rss", "only_new": true, "match_media": true},
				},
			},
			ExecutionState: initRes.ExecutionState,
		}
		res := ExecuteWorkflow(context.Background(), wfRetry, ExecuteOptions{Deps: deps, FromBegin: true})
		if !res.Success {
			t.Fatalf("第 2 次重试应成功，实际 err=%s", res.ErrMsg)
		}
		if media.calls.Load() != 2 {
			t.Fatalf("期望 RecognizeByMeta 被调用 2 次（首轮超时 + 重试成功），实际=%d", media.calls.Load())
		}
		if len(res.Context.Torrents) != 1 || res.Context.Torrents[0].TorrentInfo.Title != "Anime.S01E02.1080p" {
			t.Fatalf("重试后必须产出新资源 E02，实际=%+v", res.Context.Torrents)
		}

		// 第 3 轮无新增资源时，E02 已被成功提交至基线，应去重返回 0 条
		wfThird := *wfRetry
		wfThird.ExecutionState = res.ExecutionState
		res3 := ExecuteWorkflow(context.Background(), &wfThird, ExecuteOptions{Deps: deps, FromBegin: true})
		if !res3.Success || len(res3.Context.Torrents) != 0 {
			t.Fatalf("第 3 轮无新增时应返回 0 条，实际 success=%v count=%d", res3.Success, len(res3.Context.Torrents))
		}
	})

	t.Run("FetchTorrentsAction_retry_keeps_fresh", func(t *testing.T) {
		search := &batch4BSearchStub{
			items: []TorrentContext{
				{MetaInfo: &domain.ParsedMedia{Title: "Anime", Type: domain.MediaTypeTV}, TorrentInfo: &domain.TorrentInfo{Title: "Anime.S01E01.1080p", PageURL: "https://example.invalid/s/1", Size: 1024}},
			},
		}
		media := &batch4BTimeoutFirstMediaStub{}
		deps := &ActionDeps{
			Search: search,
			Media:  media,
			Clock:  func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) },
		}

		wfInit := &Workflow{
			ID:   940702,
			Name: "R09-07 Search Baseline",
			Actions: []Action{
				{
					ID:   "ft1",
					Type: "FetchTorrentsAction",
					Data: map[string]any{"search_type": "keyword", "name": "Anime", "only_new": true, "match_media": false},
				},
			},
		}
		initRes := ExecuteWorkflow(context.Background(), wfInit, ExecuteOptions{Deps: deps, FromBegin: true})
		if !initRes.Success || initRes.ExecutionState == nil || initRes.ExecutionState.Incremental["ft1"] == nil {
			t.Fatalf("首轮建立基线失败: %+v", initRes)
		}

		search.items = append(search.items, TorrentContext{
			MetaInfo:    &domain.ParsedMedia{Title: "Anime", Type: domain.MediaTypeTV},
			TorrentInfo: &domain.TorrentInfo{Title: "Anime.S01E02.1080p", PageURL: "https://example.invalid/s/2", Size: 2048},
		})
		wfRetry := &Workflow{
			ID:   940702,
			Name: "R09-07 Search Retry",
			Actions: []Action{
				{
					ID:      "ft1",
					Type:    "FetchTorrentsAction",
					Timeout: 1,
					Retry:   &RetryConfig{MaxAttempts: 2, Interval: 0},
					Data:    map[string]any{"search_type": "keyword", "name": "Anime", "only_new": true, "match_media": true},
				},
			},
			ExecutionState: initRes.ExecutionState,
		}
		res := ExecuteWorkflow(context.Background(), wfRetry, ExecuteOptions{Deps: deps, FromBegin: true})
		if !res.Success {
			t.Fatalf("FetchTorrentsAction 重试应成功，实际 err=%s", res.ErrMsg)
		}
		if len(res.Context.Torrents) != 1 || res.Context.Torrents[0].TorrentInfo.Title != "Anime.S01E02.1080p" {
			t.Fatalf("FetchTorrentsAction 重试后应产出 E02，实际=%+v", res.Context.Torrents)
		}
	})
}

// TestBatch4B_R09_08_FetchTorrentsKeywordTypeFilterFallbackMetaInfo 验证 H20-R09-08：
// 关键词模式默认 match_media=false 且 MediaInfo==nil 时，type 过滤必须回退比对 MetaInfo.Type。
func TestBatch4B_R09_08_FetchTorrentsKeywordTypeFilterFallbackMetaInfo(t *testing.T) {
	reg := NewRegistry()
	h, ok := reg.Get("FetchTorrentsAction")
	if !ok {
		t.Fatal("FetchTorrentsAction 未注册")
	}
	search := &batch4BSearchStub{
		items: []TorrentContext{
			{
				MetaInfo:    &domain.ParsedMedia{Type: domain.MediaTypeTV, Title: "SampleTV", Year: "2025"},
				TorrentInfo: &domain.TorrentInfo{Title: "SampleTV S01E01 1080p", Enclosure: "https://example.invalid/tv.torrent"},
			},
			{
				MetaInfo:    &domain.ParsedMedia{Type: domain.MediaTypeMovie, Title: "SampleMovie", Year: "2025"},
				TorrentInfo: &domain.TorrentInfo{Title: "SampleMovie 2025 1080p", Enclosure: "https://example.invalid/movie.torrent"},
			},
		},
	}

	res := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940801,
		Action: Action{
			ID:   "ft1",
			Type: "FetchTorrentsAction",
			Data: map[string]any{"search_type": "keyword", "name": "Sample", "type": "电影"},
		},
		Context: NewActionContext(),
		Deps:    &ActionDeps{Search: search},
		State:   NewStateAccess(&ExecutionState{}),
	})
	if !res.Success {
		t.Fatalf("FetchTorrentsAction 应成功: %s", res.Message)
	}
	if len(res.Context.Torrents) != 1 || res.Context.Torrents[0].MetaInfo.Type != domain.MediaTypeMovie {
		t.Fatalf("type=电影 必须剔除电视剧仅保留电影，实际=%+v", res.Context.Torrents)
	}
}

type batch4BSubGatewaySpy struct {
	reqs []SubscribeAddRequest
}

func (s *batch4BSubGatewaySpy) Exists(context.Context, domain.MediaInfo) (bool, error) {
	return false, nil
}
func (s *batch4BSubGatewaySpy) Add(_ context.Context, req SubscribeAddRequest) (*SubscribeItem, error) {
	s.reqs = append(s.reqs, req)
	return &SubscribeItem{ID: int64(len(s.reqs)), Name: req.Media.Title}, nil
}

// TestBatch4B_FE6c803_AddSubscribeConsumesFilterGroups 验证 [FE-6c8-03]：
// AddSubscribeAction 读取 data.filter_groups 并透传至 SubscribeAddRequest.FilterGroups。
func TestBatch4B_FE6c803_AddSubscribeConsumesFilterGroups(t *testing.T) {
	reg := NewRegistry()
	h, ok := reg.Get("AddSubscribeAction")
	if !ok {
		t.Fatal("AddSubscribeAction 未注册")
	}
	if _, exists := h.DefaultData()["filter_groups"]; !exists {
		t.Fatalf("AddSubscribeAction.DefaultData 应声明 filter_groups")
	}
	spy := &batch4BSubGatewaySpy{}
	ac := NewActionContext()
	ac.Medias = []domain.MediaInfo{{Title: "TestShow", Type: domain.MediaTypeTV, Year: "2026", TMDBID: 778899}}
	res := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940901,
		Action: Action{
			ID:   "sub1",
			Type: "AddSubscribeAction",
			Data: map[string]any{"filter_groups": []string{" strict-4k ", "free-only", "strict-4k", ""}},
		},
		Context: ac,
		Deps:    &ActionDeps{Subscribe: spy, Superuser: "admin"},
		State:   NewStateAccess(&ExecutionState{}),
	})
	if !res.Success || len(spy.reqs) != 1 {
		t.Fatalf("AddSubscribeAction 应成功调用 1 次网关，实际 success=%v calls=%d", res.Success, len(spy.reqs))
	}
	want := []string{"strict-4k", "free-only"}
	if !reflect.DeepEqual(spy.reqs[0].FilterGroups, want) {
		t.Fatalf("期望 FilterGroups=%v，实际=%v", want, spy.reqs[0].FilterGroups)
	}
}

type batch4BDownloadGatewaySpy struct {
	calls []string
}

func (s *batch4BDownloadGatewaySpy) DownloadSingle(context.Context, DownloadAddRequest) (string, error) {
	return "ok", nil
}
func (s *batch4BDownloadGatewaySpy) ListTorrents(_ context.Context, hashes []string, downloader string) ([]DownloadTask, error) {
	s.calls = append(s.calls, downloader)
	qb := DownloadTask{DownloadID: "dl-qb-1", Downloader: "qbittorrent", Title: "QbMovie", Progress: 100, Completed: true}
	tr := DownloadTask{DownloadID: "dl-tr-1", Downloader: "transmission", Title: "TrMovie", Progress: 20, Completed: false}
	if len(hashes) > 0 {
		if hashes[0] == "dl-qb-1" {
			return []DownloadTask{qb}, nil
		}
		return []DownloadTask{tr}, nil
	}
	if downloader == "qbittorrent" {
		return []DownloadTask{qb}, nil
	}
	return []DownloadTask{qb, tr}, nil
}

// TestBatch4B_FE6c803_FetchDownloadsConsumesDownloader 验证 [FE-6c8-03]：
// FetchDownloadsAction 在空队列拉取和已有队列轮询两种场景下均消费 data.downloader。
func TestBatch4B_FE6c803_FetchDownloadsConsumesDownloader(t *testing.T) {
	reg := NewRegistry()
	h, ok := reg.Get("FetchDownloadsAction")
	if !ok {
		t.Fatal("FetchDownloadsAction 未注册")
	}
	if _, exists := h.DefaultData()["downloader"]; !exists {
		t.Fatalf("FetchDownloadsAction.DefaultData 应声明 downloader")
	}

	// 1. 空队列分支：必须传 downloader 并仅返回目标客户端任务
	spy1 := &batch4BDownloadGatewaySpy{}
	res1 := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940902,
		Action:     Action{ID: "fd1", Type: "FetchDownloadsAction", Data: map[string]any{"downloader": "qbittorrent"}},
		Context:    NewActionContext(),
		Deps:       &ActionDeps{Download: spy1},
		State:      NewStateAccess(&ExecutionState{}),
	})
	if !res1.Success {
		t.Fatalf("FetchDownloadsAction 应成功: %s", res1.Message)
	}
	if !reflect.DeepEqual(spy1.calls, []string{"qbittorrent"}) {
		t.Fatalf("期望 ListTorrents 收到 downloader=qbittorrent，实际=%v", spy1.calls)
	}
	if len(res1.Context.Downloads) != 1 || res1.Context.Downloads[0].Downloader != "qbittorrent" {
		t.Fatalf("期望仅返回 qbittorrent 任务，实际=%+v", res1.Context.Downloads)
	}

	// 2. 已有队列轮询分支：过滤掉非目标下载器任务，且为缺省下载器的任务补齐目标下载器
	spy2 := &batch4BDownloadGatewaySpy{}
	ac2 := NewActionContext()
	ac2.Downloads = []DownloadTask{
		{DownloadID: "dl-qb-1", Downloader: "", Title: "QbMovie"},
		{DownloadID: "dl-tr-1", Downloader: "transmission", Title: "TrMovie"},
	}
	res2 := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940902,
		Action:     Action{ID: "fd2", Type: "FetchDownloadsAction", Data: map[string]any{"downloader": "qbittorrent"}},
		Context:    ac2,
		Deps:       &ActionDeps{Download: spy2},
		State:      NewStateAccess(&ExecutionState{}),
	})
	if !res2.Success || !res2.Done {
		t.Fatalf("目标下载器任务全部完成应返回 Success=true Done=true，实际=%+v", res2)
	}
	if !reflect.DeepEqual(spy2.calls, []string{"qbittorrent"}) {
		t.Fatalf("期望仅轮询 qbittorrent 任务，实际调用=%v", spy2.calls)
	}
	if len(res2.Context.Downloads) != 1 || res2.Context.Downloads[0].DownloadID != "dl-qb-1" {
		t.Fatalf("期望仅保留 qbittorrent 任务，实际=%+v", res2.Context.Downloads)
	}
}

type batch4BEventPublisherSpy struct {
	chainTypes   []domain.EventType
	publishTypes []domain.EventType
}

func (s *batch4BEventPublisherSpy) Publish(_ context.Context, eventType domain.EventType, _ any) {
	s.publishTypes = append(s.publishTypes, eventType)
}
func (s *batch4BEventPublisherSpy) DispatchChain(_ context.Context, eventType domain.EventType, _ any) (*domain.ChainEvent, error) {
	s.chainTypes = append(s.chainTypes, eventType)
	return nil, nil
}

// TestBatch4B_FE6c803_SendEventConsumesCustomEventType 验证 [FE-6c8-03]：
// SendEventAction 在配置了 data.event_type 时广播自定义事件类型，未配置时回退默认 workflow.execution。
func TestBatch4B_FE6c803_SendEventConsumesCustomEventType(t *testing.T) {
	reg := NewRegistry()
	h, ok := reg.Get("SendEventAction")
	if !ok {
		t.Fatal("SendEventAction 未注册")
	}
	if _, exists := h.DefaultData()["event_type"]; !exists {
		t.Fatalf("SendEventAction.DefaultData 应声明 event_type")
	}

	spyCustom := &batch4BEventPublisherSpy{}
	resCustom := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940903,
		Action:     Action{ID: "ev1", Type: "SendEventAction", Data: map[string]any{"event_type": "custom.workflow.done"}},
		Context:    NewActionContext(),
		Deps:       &ActionDeps{EventPublisher: spyCustom},
		State:      NewStateAccess(&ExecutionState{}),
	})
	if !resCustom.Success {
		t.Fatalf("SendEventAction 应成功: %s", resCustom.Message)
	}
	wantCustom := []domain.EventType{"custom.workflow.done"}
	if !reflect.DeepEqual(spyCustom.chainTypes, wantCustom) || !reflect.DeepEqual(spyCustom.publishTypes, wantCustom) {
		t.Fatalf("期望自定义事件类型 %v，实际 chain=%v publish=%v", wantCustom, spyCustom.chainTypes, spyCustom.publishTypes)
	}
	if !strings.Contains(resCustom.Message, "custom.workflow.done") {
		t.Fatalf("返回消息应体现自定义事件类型，实际=%q", resCustom.Message)
	}

	spyDefault := &batch4BEventPublisherSpy{}
	resDefault := h.Execute(context.Background(), ActionRequest{
		WorkflowID: 940903,
		Action:     Action{ID: "ev2", Type: "SendEventAction", Data: map[string]any{}},
		Context:    NewActionContext(),
		Deps:       &ActionDeps{EventPublisher: spyDefault},
		State:      NewStateAccess(&ExecutionState{}),
	})
	if !resDefault.Success {
		t.Fatalf("默认 SendEventAction 应成功: %s", resDefault.Message)
	}
	wantDefault := []domain.EventType{EventWorkflowExecution}
	if !reflect.DeepEqual(spyDefault.chainTypes, wantDefault) || !reflect.DeepEqual(spyDefault.publishTypes, wantDefault) {
		t.Fatalf("空 event_type 应回退 %v，实际 chain=%v publish=%v", wantDefault, spyDefault.chainTypes, spyDefault.publishTypes)
	}
}
