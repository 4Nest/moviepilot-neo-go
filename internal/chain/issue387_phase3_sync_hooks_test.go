package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type phase3StubCompletionCheckHook struct {
	fn func(ctx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult
}

func (h *phase3StubCompletionCheckHook) InvokeSubscribeCompletionCheck(ctx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.SubscribeCompletionCheckResult{}
}

type phase3StubEpisodesRefreshHook struct {
	fn func(ctx context.Context, in domain.SubscribeEpisodesRefreshInput) domain.SubscribeEpisodesRefreshResult
}

func (h *phase3StubEpisodesRefreshHook) InvokeSubscribeEpisodesRefresh(ctx context.Context, in domain.SubscribeEpisodesRefreshInput) domain.SubscribeEpisodesRefreshResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.SubscribeEpisodesRefreshResult{}
}

type phase3StubResourceSelectionHook struct {
	fn func(ctx context.Context, in domain.ResourceSelectionHookInput) domain.ResourceSelectionHookResult
}

func (h *phase3StubResourceSelectionHook) InvokeResourceSelection(ctx context.Context, in domain.ResourceSelectionHookInput) domain.ResourceSelectionHookResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.ResourceSelectionHookResult{}
}

type phase3StubResourceSubmitHook struct {
	fn func(ctx context.Context, in domain.ResourceSubmitHookInput) domain.ResourceSubmitHookResult
}

func (h *phase3StubResourceSubmitHook) InvokeResourceSubmit(ctx context.Context, in domain.ResourceSubmitHookInput) domain.ResourceSubmitHookResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.ResourceSubmitHookResult{}
}

type phase3StubResourceDownloadHook struct {
	fn func(ctx context.Context, in domain.ResourceDownloadHookInput) domain.ResourceDownloadHookResult
}

func (h *phase3StubResourceDownloadHook) InvokeResourceDownload(ctx context.Context, in domain.ResourceDownloadHookInput) domain.ResourceDownloadHookResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.ResourceDownloadHookResult{}
}

type phase3StubTransferInterceptHook struct {
	fn func(ctx context.Context, in domain.TransferInterceptHookInput) domain.TransferInterceptHookResult
}

func (h *phase3StubTransferInterceptHook) InvokeTransferIntercept(ctx context.Context, in domain.TransferInterceptHookInput) domain.TransferInterceptHookResult {
	if h.fn != nil {
		return h.fn(ctx, in)
	}
	return domain.TransferInterceptHookResult{}
}

type phase3StubDispatcher struct {
	mu      sync.Mutex
	pushed  []domain.TorrentInfo
	nextErr error
}

func (d *phase3StubDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nextErr != nil {
		return "", d.nextErr
	}
	d.pushed = append(d.pushed, tor)
	if tor.InfoHash != "" {
		return tor.InfoHash, nil
	}
	return "1111111111111111111111111111111111111111", nil
}

func (d *phase3StubDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *phase3StubDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

type phase3StubLibraryChecker struct {
	presence LibraryPresence
}

func (l *phase3StubLibraryChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return l.presence, nil
}

type phase3StubLocalExec struct {
	mu    sync.Mutex
	calls [][2]string
}

func (e *phase3StubLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	e.mu.Lock()
	e.calls = append(e.calls, [2]string{srcPath, destPath})
	e.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

type phase3StubDownloaderDriver struct {
	captureDownloaderDriver
	addCalls atomic.Int32
}

func (d *phase3StubDownloaderDriver) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	d.addCalls.Add(1)
	return &downloader.AddResult{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}

func openPhase3TestDB(t *testing.T) (*db.DB, *DBSubscribeRepository) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "phase3.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, NewDBSubscribeRepository(database)
}

func waitForAtomicCount(t *testing.T, counter *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if counter.Load() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestIssue387Phase3_CompletionCheck_VetoNextStateAndNoDeadlock(t *testing.T) {
	ctx := context.Background()
	database, repo := openPhase3TestDB(t)
	bus := eventbus.New(64)
	subLock := keylock.NewSubscribeLock()

	var completeCount atomic.Int32
	var modifiedCount atomic.Int32
	unsubC := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
		completeCount.Add(1)
	})
	defer unsubC()
	unsubM := bus.Subscribe(domain.EventSubscribeModified, func(_ context.Context, _ domain.Event) {
		modifiedCount.Add(1)
	})
	defer unsubM()

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Starlight Series",
		Year:              "2025",
		Type:              domain.MediaTypeTV,
		TMDBID:            70001,
		Season:            1,
		State:             SubscribeStateRunning,
		TotalEpisode:      2,
		StartEpisode:      1,
		LackEpisode:       1,
		CompletedEpisodes: []int{1},
		MissingEpisodes:   map[string][]int{"1": {2}},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	var reacquiredLockInsideHook atomic.Bool
	hook := &phase3StubCompletionCheckHook{
		fn: func(hCtx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
			// 防死锁验证：如果在锁内调用钩子，此处 Acquire 同 subID 必然自死锁超时
			lockCtx, cancel := context.WithTimeout(hCtx, 2*time.Second)
			defer cancel()
			unlock, lerr := subLock.Acquire(lockCtx, in.Subscribe.SubscribeID)
			if lerr == nil {
				reacquiredLockInsideHook.Store(true)
				unlock()
			}
			return domain.SubscribeCompletionCheckResult{
				Cancel:    true,
				Source:    "CompletionGuard",
				Reason:    "next episode not aired yet",
				NextState: "P",
			}
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:                repo,
		Events:              bus,
		SubLock:             subLock,
		CompletionCheckHook: hook,
	})

	// 1. 入库第 2 集触及完成条件，被钩子否决并置为 P，不归档不发 EventSubscribeComplete，广播 EventSubscribeModified
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      70001,
		Title:       "Starlight Series",
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{2},
	}); err != nil {
		t.Fatalf("HandleIngestEvent: %v", err)
	}

	if !reacquiredLockInsideHook.Load() {
		t.Fatalf("subscribe.completion_check 必须在释放 SubLock 后调用，否则回调内操作订阅将自死锁")
	}
	waitForAtomicCount(t, &modifiedCount, 1)
	if completeCount.Load() != 0 {
		t.Fatalf("被否决时严禁发布 EventSubscribeComplete，实际=%d", completeCount.Load())
	}
	if modifiedCount.Load() != 1 {
		t.Fatalf("被否决且 next_state=P 落库后应发布 EventSubscribeModified，实际=%d", modifiedCount.Load())
	}
	got, err := repo.GetSubscribe(ctx, subID)
	if err != nil || got == nil {
		t.Fatalf("被否决后订阅必须仍处于活跃表而非被归档，got=%+v err=%v", got, err)
	}
	if got.State != SubscribeStatePending {
		t.Fatalf("期望订阅被置为待定态 P，实际=%q", got.State)
	}
	hist, err := database.ListSubscribeHistory(ctx, "", 1, 10)
	if err != nil {
		t.Fatalf("ListSubscribeHistory: %v", err)
	}
	if len(hist) != 0 {
		t.Fatalf("被否决时严禁写入 subscribehistory，实际=%d", len(hist))
	}

	// 2. 恢复为 R 后，切换为通过库同步触发：先否决失败改为放行 -> 应正常归档
	got.State = SubscribeStateRunning
	if err := repo.SaveSubscribe(ctx, got); err != nil {
		t.Fatalf("SaveSubscribe: %v", err)
	}
	hook.fn = func(_ context.Context, _ domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
		return domain.SubscribeCompletionCheckResult{Cancel: false}
	}
	sc.deps.LibraryChecker = &phase3StubLibraryChecker{
		presence: LibraryPresence{
			LiveQueried:    true,
			SeasonEpisodes: map[int][]int{1: {1, 2}},
		},
	}
	_, archived := sc.SyncActiveSubscribesWithLibrary(ctx)
	waitForAtomicCount(t, &completeCount, 1)
	if archived != 1 || completeCount.Load() != 1 {
		t.Fatalf("放行后应成功归档并广播 EventSubscribeComplete，archived=%d complete=%d", archived, completeCount.Load())
	}
}

func TestIssue387Phase3_EpisodesRefresh_OverrideBoundsAndManualGuard(t *testing.T) {
	ctx := context.Background()
	_, repo := openPhase3TestDB(t)
	subLock := keylock.NewSubscribeLock()

	// 订阅 1：未手动锁定总集数（12 集）
	subAutoID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:               "Ongoing Anime",
		Year:               "2025",
		Type:               domain.MediaTypeTV,
		TMDBID:             70002,
		Season:             1,
		State:              SubscribeStateRunning,
		TotalEpisode:       12,
		StartEpisode:       1,
		LackEpisode:        0,
		CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		ManualTotalEpisode: false,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe auto: %v", err)
	}
	// 订阅 2：手动锁定总集数（manual_total_episode=true），绝不允许被钩子覆写
	subManualID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:               "Locked Anime",
		Year:               "2025",
		Type:               domain.MediaTypeTV,
		TMDBID:             70003,
		Season:             1,
		State:              SubscribeStateRunning,
		TotalEpisode:       12,
		StartEpisode:       1,
		LackEpisode:        0,
		CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		ManualTotalEpisode: true,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe manual: %v", err)
	}

	hook := &phase3StubEpisodesRefreshHook{
		fn: func(hCtx context.Context, in domain.SubscribeEpisodesRefreshInput) domain.SubscribeEpisodesRefreshResult {
			// 验证锁外调用：可以成功获取同 subID 的 SubLock
			unlock, lerr := subLock.Acquire(hCtx, in.Subscribe.SubscribeID)
			if lerr != nil {
				t.Errorf("episodes_refresh 应在锁外调用，Acquire 失败: %v", lerr)
			} else {
				unlock()
			}
			return domain.SubscribeEpisodesRefreshResult{
				Override:     true,
				TotalEpisode: 24,
				Source:       "SiteEvidencePlugin",
				Reason:       "site lists 24 eps",
				LeaseHours:   24,
			}
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:                repo,
		SubLock:             subLock,
		EpisodesRefreshHook: hook,
	})

	expanded := sc.RefreshActiveTVSeasonTotals(ctx)
	if expanded != 1 {
		t.Fatalf("期望仅非手动锁定订阅被覆写（expanded=1），实际=%d", expanded)
	}

	gotAuto, _ := repo.GetSubscribe(ctx, subAutoID)
	if gotAuto.TotalEpisode != 24 || gotAuto.LackEpisode != 12 {
		t.Fatalf("合法覆写应落库 total_episode=24 且缺集重算为 12，实际 total=%d lack=%d", gotAuto.TotalEpisode, gotAuto.LackEpisode)
	}
	if gotAuto.Note["episodes_refresh_source"] != "SiteEvidencePlugin" || gotAuto.Note["episodes_refresh_lease_until"] == "" {
		t.Fatalf("期望在非受保护 note 元数据中记录来源与租约提示，实际 note=%+v", gotAuto.Note)
	}

	gotManual, _ := repo.GetSubscribe(ctx, subManualID)
	if gotManual.TotalEpisode != 12 {
		t.Fatalf("manual_total_episode=true 订阅绝不允许被钩子覆写总集数，实际=%d", gotManual.TotalEpisode)
	}

	// 越界值（> MaxBackfillEpisodeNumber）必须被拦截拒绝
	hook.fn = func(_ context.Context, _ domain.SubscribeEpisodesRefreshInput) domain.SubscribeEpisodesRefreshResult {
		return domain.SubscribeEpisodesRefreshResult{
			Override:     true,
			TotalEpisode: MaxBackfillEpisodeNumber + 1,
			Source:       "BadPlugin",
		}
	}
	if expandedBad := sc.RefreshActiveTVSeasonTotals(ctx); expandedBad != 0 {
		t.Fatalf("越界总集数必须被拦截拒绝，实际 expanded=%d", expandedBad)
	}
	gotAutoAfter, _ := repo.GetSubscribe(ctx, subAutoID)
	if gotAutoAfter.TotalEpisode != 24 {
		t.Fatalf("越界覆写不应改动既有总集数 24，实际=%d", gotAutoAfter.TotalEpisode)
	}
}

func TestIssue387Phase3_ResourceSelectionSubmitAndDownloadHooks(t *testing.T) {
	ctx := context.Background()
	_, repo := openPhase3TestDB(t)
	bus := eventbus.New(64)
	subLock := keylock.NewSubscribeLock()

	var modifiedEvents atomic.Int32
	unsubMod := bus.Subscribe(domain.EventSubscribeModified, func(_ context.Context, _ domain.Event) {
		modifiedEvents.Add(1)
	})
	defer unsubMod()

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:             "Cosmic Odyssey",
		Year:             "2025",
		Type:             domain.MediaTypeTV,
		TMDBID:           70010,
		Season:           1,
		State:            SubscribeStateRunning,
		TotalEpisode:     3,
		StartEpisode:     1,
		LackEpisode:      3,
		SkipLibraryCheck: true,
		MissingEpisodes:  map[string][]int{"1": {1, 2, 3}},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	disp := &phase3StubDispatcher{}
	var capturedSelIn domain.ResourceSelectionHookInput
	selHook := &phase3StubResourceSelectionHook{
		fn: func(_ context.Context, in domain.ResourceSelectionHookInput) domain.ResourceSelectionHookResult {
			capturedSelIn = in
			// 过滤掉 E02，将 E03 排在 E01 前面，并故意夹带伪造 ID 验证被安全忽略
			var idE1, idE2, idE3 string
			for _, c := range in.Candidates {
				switch {
				case slices.Contains(c.Episodes, 1):
					idE1 = c.CandidateID
				case slices.Contains(c.Episodes, 2):
					idE2 = c.CandidateID
				case slices.Contains(c.Episodes, 3):
					idE3 = c.CandidateID
				}
			}
			return domain.ResourceSelectionHookResult{
				SelectedIDs: []string{idE3, "forged-candidate-id", idE1},
				Rejected: map[string]domain.ResourceSelectionRejection{
					idE2: {Source: "SelPlug", Reason: "deleted fingerprint"},
				},
				Modified: true,
			}
		},
	}

	// resource.submit：拦截 E03，放行 E01
	var submitCount atomic.Int32
	submitHook := &phase3StubResourceSubmitHook{
		fn: func(_ context.Context, in domain.ResourceSubmitHookInput) domain.ResourceSubmitHookResult {
			submitCount.Add(1)
			if slices.Contains(in.Episodes, 3) {
				return domain.ResourceSubmitHookResult{
					Cancel: true,
					Source: "SubmitPlug",
					Reason: "hash blacklisted",
				}
			}
			return domain.ResourceSubmitHookResult{Cancel: false}
		},
	}

	// resource.download：E01 放行并请求 mark_pending=true
	var downloadHookCalls atomic.Int32
	downloadHook := &phase3StubResourceDownloadHook{
		fn: func(_ context.Context, in domain.ResourceDownloadHookInput) domain.ResourceDownloadHookResult {
			downloadHookCalls.Add(1)
			return domain.ResourceDownloadHookResult{
				Cancel:      false,
				MarkPending: true,
				Source:      "DownloadPlug",
				Reason:      "await hash verification",
			}
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:                  repo,
		Dispatcher:            disp,
		Recognizer:            metainfo.NewEngine(metainfo.ParseOptions{}),
		Events:                bus,
		SubLock:               subLock,
		ResourceSelectionHook: selHook,
		ResourceSubmitHook:    submitHook,
		ResourceDownloadHook:  downloadHook,
	})

	preCandidates := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:       "Cosmic.Odyssey.S01E01.1080p.WEB-DL",
				Description: "https://private.example.invalid/dl?passkey=demo_masked_key from 10.20.30.40",
				SiteName:    "DemoTracker",
				SiteDomain:  "private.example.invalid",
				SiteCookie:  "uid=1; pass=demo_masked_cookie",
				Enclosure:   "https://private.example.invalid/download.php?id=1&passkey=demo_masked_key",
				PageURL:     "https://private.example.invalid/details.php?id=1",
				InfoHash:    "1111111111111111111111111111111111111111",
				Seeders:     20,
				Size:        1 << 30,
			},
			Media: &domain.MediaInfo{Type: domain.MediaTypeTV, TMDBID: 70010, Title: "Cosmic Odyssey", Year: "2025"},
		},
		{
			Torrent: domain.TorrentInfo{
				Title:     "Cosmic.Odyssey.S01E02.1080p.WEB-DL",
				SiteName:  "DemoTracker",
				Enclosure: "https://private.example.invalid/download.php?id=2",
				InfoHash:  "2222222222222222222222222222222222222222",
				Seeders:   18,
				Size:      1 << 30,
			},
			Media: &domain.MediaInfo{Type: domain.MediaTypeTV, TMDBID: 70010, Title: "Cosmic Odyssey", Year: "2025"},
		},
		{
			Torrent: domain.TorrentInfo{
				Title:     "Cosmic.Odyssey.S01E03.1080p.WEB-DL",
				SiteName:  "DemoTracker",
				Enclosure: "https://private.example.invalid/download.php?id=3",
				InfoHash:  "3333333333333333333333333333333333333333",
				Seeders:   15,
				Size:      1 << 30,
			},
			Media: &domain.MediaInfo{Type: domain.MediaTypeTV, TMDBID: 70010, Title: "Cosmic Odyssey", Year: "2025"},
		},
	}

	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", preCandidates); err != nil {
		t.Fatalf("ExecuteSubscribeSearch: %v", err)
	}

	// 1. 验证脱敏：传给 resource.selection 的候选不得包含 passkey / cookie / URL / 内网 IP
	for _, c := range capturedSelIn.Candidates {
		for _, forbidden := range []string{"demo_masked_key", "demo_masked_cookie", "10.20.30.40", "private.example.invalid"} {
			if strings.Contains(c.Description, forbidden) || strings.Contains(c.Title, forbidden) || strings.Contains(c.SiteName, forbidden) {
				t.Fatalf("resource.selection 候选泄露敏感内容 %q: %+v", forbidden, c)
			}
		}
	}
	// 2. 验证过滤 + 重排 + submit 拦截：E02 被 selection 过滤，E03 被 submit 拦截，最终仅 E01 下单且原 Enclosure 未被篡改
	if submitCount.Load() != 2 {
		t.Fatalf("期望对 E03 与 E01 共调用 2 次 resource.submit，实际=%d", submitCount.Load())
	}
	if downloadHookCalls.Load() != 1 {
		t.Fatalf("E03 被 submit 拦截后不应触发 resource.download，仅 E01 触发 1 次，实际=%d", downloadHookCalls.Load())
	}
	if len(disp.pushed) != 1 || disp.pushed[0].InfoHash != "1111111111111111111111111111111111111111" {
		t.Fatalf("期望仅推送原 E01 候选，实际=%+v", disp.pushed)
	}
	if disp.pushed[0].Enclosure != "https://private.example.invalid/download.php?id=1&passkey=demo_masked_key" {
		t.Fatalf("原始候选下载链不得被插件修改，实际=%q", disp.pushed[0].Enclosure)
	}
	// 3. 验证 resource.download 返回 mark_pending=true 后订阅被安全置为 P 并广播 EventSubscribeModified
	waitForAtomicCount(t, &modifiedEvents, 1)
	gotSub, _ := repo.GetSubscribe(ctx, subID)
	if gotSub.State != SubscribeStatePending {
		t.Fatalf("期望订阅被置为待定态 P，实际=%q", gotSub.State)
	}
	if modifiedEvents.Load() < 1 {
		t.Fatalf("期望广播 EventSubscribeModified，实际=%d", modifiedEvents.Load())
	}
}

func TestIssue387Phase3_DownloaderDispatcherAdapter_SubmitAndDownloadCancelBeforeAddTorrent(t *testing.T) {
	ctx := context.Background()
	mgr := downloader.NewMultiManager(nil)
	drv := &phase3StubDownloaderDriver{
		captureDownloaderDriver: captureDownloaderDriver{name: "qb"},
	}
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, drv)

	var sawHash string
	adapter := NewDownloaderDispatcherAdapter(mgr).
		WithResourceSubmitHook(&phase3StubResourceSubmitHook{
			fn: func(_ context.Context, in domain.ResourceSubmitHookInput) domain.ResourceSubmitHookResult {
				sawHash = in.InfoHash
				return domain.ResourceSubmitHookResult{
					Cancel: true,
					Source: "DispatcherSubmitGuard",
					Reason: "blocked before AddTorrent",
				}
			},
		})

	_, err := adapter.DispatchDownload(ctx, &SubscribeRecord{
		ID:     88,
		Name:   "Test Movie",
		Type:   domain.MediaTypeMovie,
		TMDBID: 12345,
	}, domain.TorrentInfo{
		Title:     "Test.Movie.2025.1080p",
		SiteName:  "DemoTracker",
		Enclosure: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
	}, "")
	if !errors.Is(err, ErrResourceSubmitCancelled) {
		t.Fatalf("期望返回 ErrResourceSubmitCancelled，实际=%v", err)
	}
	if sawHash != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("resource.submit 应收到预解析出的真实 info_hash，实际=%q", sawHash)
	}
	if drv.addCalls.Load() != 0 {
		t.Fatalf("被 resource.submit 取消时绝不能调用下载器 AddTorrent，实际=%d", drv.addCalls.Load())
	}
}

func TestIssue387Phase3_TransferIntercept_CancelAndCleanupBeforeAllow(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "downloads")
	libDir := filepath.Join(tmp, "media")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(libDir, 0o755)

	srcFile := filepath.Join(srcDir, "Movie.2025.mkv")
	if err := os.WriteFile(srcFile, []byte("new-video-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("Movies/Movie (2025)/Movie.2025.mkv")
	if err != nil {
		t.Fatal(err)
	}
	destFile := filepath.Join(libDir, filepath.FromSlash(rel.String()))
	_ = os.MkdirAll(filepath.Dir(destFile), 0o755)
	if err := os.WriteFile(destFile, []byte("old-stale-target"), 0o644); err != nil {
		t.Fatal(err)
	}

	localExec := &phase3StubLocalExec{}
	hook := &phase3StubTransferInterceptHook{
		fn: func(_ context.Context, in domain.TransferInterceptHookInput) domain.TransferInterceptHookResult {
			if in.Dest != destFile || in.Src != srcFile {
				t.Errorf("transfer.intercept 路径不符: src=%q dest=%q", in.Src, in.Dest)
			}
			return domain.TransferInterceptHookResult{
				Cancel: true,
				Source: "TransferGuard",
				Reason: "hold before cleanup",
			}
		},
	}

	tc := NewTransferChain(TransferChainDeps{
		Projector:             domain.PathProjector{LocalRoot: libDir},
		LocalExec:             localExec,
		TransferInterceptHook: hook,
	})
	defer tc.Close()

	task := TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         TransferModeLocalCopy,
		OverwriteMode: "never",
		Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, TMDBID: 555, Title: "Movie", Year: "2025"},
		SubscribeID:  99,
		DownloadHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}

	// 1. 插件返回 cancel=true 时中止整理且不触碰本地执行器与旧目标文件
	out, execErr := tc.Execute(ctx, task)
	if !errors.Is(execErr, ErrTransferIntercepted) || out == nil || !out.Skipped || out.Status {
		t.Fatalf("期望返回 ErrTransferIntercepted 与 Skipped=true，实际 out=%+v err=%v", out, execErr)
	}
	if len(localExec.calls) != 0 {
		t.Fatalf("被拦截时绝不能执行本地转移，实际调用次数=%d", len(localExec.calls))
	}

	// 2. 插件在回调中先清理旧目标文件后返回 cancel=false 放行 -> 即使 OverwriteMode=never 也能顺利写入新文件
	hook.fn = func(_ context.Context, in domain.TransferInterceptHookInput) domain.TransferInterceptHookResult {
		if rmErr := os.Remove(in.Dest); rmErr != nil {
			t.Errorf("插件预清理旧目标失败: %v", rmErr)
		}
		return domain.TransferInterceptHookResult{Cancel: false}
	}
	out2, execErr2 := tc.Execute(ctx, task)
	if execErr2 != nil || out2 == nil || !out2.Status || out2.Skipped {
		t.Fatalf("预清理放行后应成功完成转移，实际 out=%+v err=%v", out2, execErr2)
	}
	gotBytes, _ := os.ReadFile(destFile)
	if string(gotBytes) != "new-video-content" {
		t.Fatalf("目标文件内容期望为新文件，实际=%q", string(gotBytes))
	}
}
