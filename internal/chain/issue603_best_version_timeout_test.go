package chain

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type issue603EventCapture struct {
	mu     sync.Mutex
	events []domain.Event
}

func (e *issue603EventCapture) Publish(_ context.Context, evType domain.EventType, payload any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, domain.Event{Type: evType, Payload: payload})
}

func (e *issue603EventCapture) DispatchChain(_ context.Context, evType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Type: evType, Payload: payload}, nil
}

func (e *issue603EventCapture) snapshot() []domain.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]domain.Event, len(e.events))
	copy(out, e.events)
	return out
}

type issue603StubDispatcher struct {
	mu     sync.Mutex
	active []StalledDownloadItem
	err    error
}

func (d *issue603StubDispatcher) DispatchDownload(context.Context, *SubscribeRecord, domain.TorrentInfo, string) (string, error) {
	return "", nil
}

func (d *issue603StubDispatcher) CancelDownload(context.Context, string, string, bool) error {
	return nil
}

func (d *issue603StubDispatcher) ListActiveDownloads(context.Context) ([]StalledDownloadItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	return append([]StalledDownloadItem(nil), d.active...), nil
}

type issue603StubStrmStore struct {
	mu    sync.Mutex
	items map[string]*domain.StrmMediaInfo
}

func (s *issue603StubStrmStore) GetStrmByPath(context.Context, string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *issue603StubStrmStore) GetStrmByRelPath(context.Context, string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *issue603StubStrmStore) GetStrmByPickCode(context.Context, string, string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *issue603StubStrmStore) GetStrmByTransferID(context.Context, int64) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *issue603StubStrmStore) UpsertStrmRecord(context.Context, *domain.StrmRecord) error {
	return nil
}

func (s *issue603StubStrmStore) DeleteStrmByPath(context.Context, string) error {
	return nil
}

func (s *issue603StubStrmStore) RecordStrmPlayOutcome(context.Context, string, bool) error {
	return nil
}

func (s *issue603StubStrmStore) GetStrmMediaInfo(context.Context, string, string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}

func (s *issue603StubStrmStore) GetStrmMediaInfoByRelPath(_ context.Context, rel string) (*domain.StrmMediaInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.items[rel]; ok && rec != nil {
		cp := *rec
		return &cp, nil
	}
	return nil, nil
}

func (s *issue603StubStrmStore) UpsertStrmMediaInfo(context.Context, *domain.StrmMediaInfo) error {
	return nil
}

func setupIssue603SQLiteEnv(t *testing.T, startTime time.Time) (
	*db.DB,
	*DBSubscribeRepository,
	*SubscribeChain,
	*time.Time,
	*issue603EventCapture,
	*issue603StubDispatcher,
	*issue50DynamicMetaGW,
) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue603.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate sqlite db: %v", err)
	}

	now := startTime.UTC()
	nowPtr := &now
	events := &issue603EventCapture{}
	disp := &issue603StubDispatcher{}
	metaGW := &issue50DynamicMetaGW{}
	mediaChain := NewMediaChain(nil, metaGW)
	repo := NewDBSubscribeRepository(database)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		MediaChain: mediaChain,
		Events:     events,
		SubLock:    keylock.NewSubscribeLock(),
		NowFunc:    func() time.Time { return *nowPtr },
	})
	return database, repo, sc, nowPtr, events, disp, metaGW
}

func intPtr603(v int) *int {
	return &v
}

func TestIssue603_MovieFirstIngestAndTimeoutArchive(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, events, _, _ := setupIssue603SQLiteEnv(t, t0)

	if err := database.SetConfig(ctx, DefaultMovieSubscribeConfigKey, map[string]any{
		"best_version_timeout_days": 5,
	}); err != nil {
		t.Fatalf("set movie default config: %v", err)
	}

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:        "Test Movie Alpha",
		Year:        "2026",
		Type:        domain.MediaTypeMovie,
		TMDBID:      603001,
		State:       SubscribeStateRunning,
		BestVersion: true,
		UserNote:    "keep-my-note",
		Note: map[string]any{
			"custom_tag": "preserve-me",
			"user_note":  "keep-my-note",
		},
	})
	if err != nil {
		t.Fatalf("create movie subscribe: %v", err)
	}

	// 1. 电影首次整理入库（开启洗版未达顶档）：保留活跃并记录起算锚点，不破坏 note 已有字段
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subID,
		TMDBID:       603001,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Test Movie Alpha (2026)/Test.Movie.Alpha.1080p.mkv",
	}); err != nil {
		t.Fatalf("handle movie first ingest: %v", err)
	}

	afterIngest, err := repo.GetSubscribe(ctx, subID)
	if err != nil || afterIngest == nil {
		t.Fatalf("movie subscribe should remain active for best_version, err=%v", err)
	}
	if got := afterIngest.Note[NoteKeyBestVersionStartedAt]; got != t0.Format(time.RFC3339) {
		t.Fatalf("expected started_at=%s, got=%v", t0.Format(time.RFC3339), got)
	}
	if afterIngest.Note["custom_tag"] != "preserve-me" || afterIngest.UserNote != "keep-my-note" {
		t.Fatalf("note existing fields destroyed: note=%+v user_note=%q", afterIngest.Note, afterIngest.UserNote)
	}

	// 2. 4 天后仍未超时，不得归档
	*nowPtr = t0.Add(4*24*time.Hour + 23*time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("expected 0 archived before timeout, got %d", n)
	}

	// 3. 满 5 天后执行周期检查：复用 ArchiveSubscribe 归档到 subscribehistory 并发布完成事件
	*nowPtr = t0.Add(5 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("expected 1 archived after 5d timeout, got %d", n)
	}

	stillActive, err := repo.GetSubscribe(ctx, subID)
	if err != nil || stillActive != nil {
		t.Fatalf("expected archived subscribe removed from active table, sub=%+v err=%v", stillActive, err)
	}

	hist, err := database.ListSubscribeHistory(ctx, string(domain.MediaTypeMovie), 1, 20)
	if err != nil || len(hist) != 1 {
		t.Fatalf("expected 1 history record, len=%d err=%v", len(hist), err)
	}
	if hist[0]["archive_reason"] != ArchiveReasonBestVersionTimeout {
		t.Fatalf("expected archive_reason=%q, got %v", ArchiveReasonBestVersionTimeout, hist[0]["archive_reason"])
	}

	var foundComplete *SubscribeRecord
	for _, ev := range events.snapshot() {
		if ev.Type == domain.EventSubscribeComplete {
			if sr, ok := ev.Payload.(*SubscribeRecord); ok {
				foundComplete = sr
			}
		}
	}
	if foundComplete == nil || foundComplete.ArchiveReason != ArchiveReasonBestVersionTimeout {
		t.Fatalf("expected EventSubscribeComplete with archive_reason=%q, got %+v", ArchiveReasonBestVersionTimeout, foundComplete)
	}
}

func TestIssue603_TVOngoingUnconfirmedOrMissingNeverTimesOut(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, _, _, metaGW := setupIssue603SQLiteEnv(t, t0)

	if err := database.SetConfig(ctx, DefaultTvSubscribeConfigKey, map[string]any{
		"best_version_timeout_days": 3,
	}); err != nil {
		t.Fatalf("set tv default config: %v", err)
	}

	// Case A: 连载中剧集（Returning Series，第 1 季全部暂报集数已入库，但尚未完结）
	metaGW.setState(&domain.MediaInfo{
		TMDBID:          603010,
		Title:           "Ongoing Drama",
		Type:            domain.MediaTypeTV,
		NumberOfSeasons: 1,
		Seasons:         map[int][]int{1: {1, 2, 3, 4}},
		Extra:           map[string]any{"status": "Returning Series", "in_production": true},
	}, nil)

	ongoingID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Ongoing Drama",
		Type:              domain.MediaTypeTV,
		TMDBID:            603010,
		Season:            1,
		TotalEpisode:      4,
		LackEpisode:       0,
		CompletedEpisodes: []int{1, 2, 3, 4},
		State:             SubscribeStateRunning,
		BestVersion:       true,
	})
	if err != nil {
		t.Fatalf("create ongoing tv: %v", err)
	}

	// Case B: 总集数未确认（total_episode = 0）
	unconfirmedID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Unconfirmed Total Drama",
		Type:              domain.MediaTypeTV,
		TMDBID:            603011,
		Season:            1,
		TotalEpisode:      0,
		LackEpisode:       0,
		CompletedEpisodes: []int{1, 2},
		State:             SubscribeStateRunning,
		BestVersion:       true,
	})
	if err != nil {
		t.Fatalf("create unconfirmed tv: %v", err)
	}

	// Case C: 仍有缺集（lack_episode > 0）
	missingID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Missing Ep Drama",
		Type:              domain.MediaTypeTV,
		TMDBID:            603012,
		Season:            1,
		TotalEpisode:      4,
		LackEpisode:       1,
		CompletedEpisodes: []int{1, 2, 3},
		MissingEpisodes:   map[string][]int{"1": {4}},
		State:             SubscribeStateRunning,
		BestVersion:       true,
	})
	if err != nil {
		t.Fatalf("create missing ep tv: %v", err)
	}

	// 入库第 4 集时，连载中剧集绝不得启动计时
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  ongoingID,
		TMDBID:       603010,
		MediaType:    domain.MediaTypeTV,
		Season:       1,
		Episodes:     []int{4},
		MediaRelPath: "TV/Ongoing Drama/S01E04.mkv",
	}); err != nil {
		t.Fatalf("ingest ongoing ep4: %v", err)
	}

	*nowPtr = t0.Add(30 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("expected 0 archived for ongoing/unconfirmed/missing TV, got %d", n)
	}

	for _, id := range []int64{ongoingID, unconfirmedID, missingID} {
		sub, err := repo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			t.Fatalf("subscribe #%d must remain active, err=%v", id, err)
		}
		if sub.Note != nil {
			if _, hasStart := parseNoteRFC3339(sub.Note, NoteKeyBestVersionStartedAt); hasStart {
				t.Fatalf("subscribe #%d must NOT start timer before season ended & complete, note=%+v", id, sub.Note)
			}
		}
	}
}

func TestIssue603_TVSeasonConfirmedEndedAndCompleteTimesOut(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, _, _, metaGW := setupIssue603SQLiteEnv(t, t0)

	if err := database.SetConfig(ctx, DefaultTvSubscribeConfigKey, map[string]any{
		"best_version_timeout_days": 7,
	}); err != nil {
		t.Fatalf("set tv default config: %v", err)
	}

	metaGW.setState(&domain.MediaInfo{
		TMDBID:          603020,
		Title:           "Ended Mini Series",
		Type:            domain.MediaTypeTV,
		NumberOfSeasons: 1,
		Seasons:         map[int][]int{1: {1, 2}},
		Extra:           map[string]any{"status": "Ended", "in_production": false},
	}, nil)

	tvID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Ended Mini Series",
		Type:              domain.MediaTypeTV,
		TMDBID:            603020,
		Season:            1,
		TotalEpisode:      2,
		LackEpisode:       1,
		CompletedEpisodes: []int{1},
		MissingEpisodes:   map[string][]int{"1": {2}},
		State:             SubscribeStateRunning,
		BestVersion:       true,
	})
	if err != nil {
		t.Fatalf("create tv sub: %v", err)
	}

	// 最后一集入库 -> TMDB 确认 Ended 且全部目标集齐 -> 开始计时
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  tvID,
		TMDBID:       603020,
		MediaType:    domain.MediaTypeTV,
		Season:       1,
		Episodes:     []int{2},
		MediaRelPath: "TV/Ended Mini Series/S01E02.mkv",
	}); err != nil {
		t.Fatalf("ingest final ep: %v", err)
	}

	sub, err := repo.GetSubscribe(ctx, tvID)
	if err != nil || sub == nil {
		t.Fatalf("expected active tv sub after final ep, err=%v", err)
	}
	if sub.Note[NoteKeyBestVersionStartedAt] != t0.Format(time.RFC3339) {
		t.Fatalf("expected tv started_at=%s, got=%v", t0.Format(time.RFC3339), sub.Note[NoteKeyBestVersionStartedAt])
	}

	*nowPtr = t0.Add(6 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("expected 0 archived at day 6, got %d", n)
	}

	*nowPtr = t0.Add(7 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("expected 1 archived at day 7, got %d", n)
	}
}

func TestIssue603_EffectiveUpgradeRefreshesTimer(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	_, repo, sc, nowPtr, _, _, _ := setupIssue603SQLiteEnv(t, t0)

	// 配置三档过滤规则组（2160p-Remux 顶档 > 2160p-WEB > 1080p）
	eng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "Best3Tier",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "2160p-Remux", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
				{Name: "2160p-WEB", Resolutions: []string{"2160p"}},
				{Name: "1080p", Resolutions: []string{"1080p"}},
			},
		},
	})
	strmStore := &issue603StubStrmStore{
		items: map[string]*domain.StrmMediaInfo{
			"Movies/Upgrade/v1_1080p.mkv": {
				MediaRelPath: "Movies/Upgrade/v1_1080p.mkv",
				ProbeStatus:  "ready",
				Streams:      []domain.MediaStream{{Type: "Video", Height: 1080, Width: 1920, Codec: "hevc"}},
			},
			"Movies/Upgrade/v2_2160p_web.mkv": {
				MediaRelPath: "Movies/Upgrade/v2_2160p_web.mkv",
				ProbeStatus:  "ready",
				Streams:      []domain.MediaStream{{Type: "Video", Height: 2160, Width: 3840, Codec: "hevc"}},
			},
			"Movies/Upgrade/v3_low_720p.mkv": {
				MediaRelPath: "Movies/Upgrade/v3_low_720p.mkv",
				ProbeStatus:  "ready",
				Streams:      []domain.MediaStream{{Type: "Video", Height: 720, Width: 1280, Codec: "h264"}},
			},
		},
	}
	sc.deps.Filter = eng
	sc.deps.StrmStore = strmStore

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                   "Upgrade Film",
		Type:                   domain.MediaTypeMovie,
		TMDBID:                 603030,
		State:                  SubscribeStateRunning,
		BestVersion:            true,
		BestVersionTimeoutDays: intPtr603(5),
		FilterGroups:           []string{"Best3Tier"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Day 0: 首次入库 1080p -> 开始计时
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subID,
		TMDBID:       603030,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Upgrade/v1_1080p.mkv",
	}); err != nil {
		t.Fatalf("first ingest: %v", err)
	}

	// Day 4: 发生有效洗版升级（1080p -> 2160p WEB-DL，仍未达 Remux 顶档）-> 自动重置计时起点
	*nowPtr = t0.Add(4 * 24 * time.Hour)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subID,
		TMDBID:       603030,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Upgrade/v2_2160p_web.mkv",
	}); err != nil {
		t.Fatalf("upgrade ingest: %v", err)
	}

	upgradedSub, _ := repo.GetSubscribe(ctx, subID)
	if upgradedSub == nil || upgradedSub.Note[NoteKeyBestVersionStartedAt] != nowPtr.Format(time.RFC3339) {
		t.Fatalf("expected timer refreshed to day 4, sub=%+v", upgradedSub)
	}
	if upgradedSub.Note[NoteKeyBestVersionLastUpgradeAt] != nowPtr.Format(time.RFC3339) {
		t.Fatalf("expected last_upgrade_at recorded, got %v", upgradedSub.Note[NoteKeyBestVersionLastUpgradeAt])
	}

	// Day 6（距首次入库 6 天 > 5 天，但距洗版升级仅 2 天 < 5 天）：不得归档
	*nowPtr = t0.Add(6 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("expected 0 archived 2 days after upgrade, got %d", n)
	}

	// Day 7: 误触发更低画质（720p）入库 -> 不是更高版本升级，严禁续期！
	*nowPtr = t0.Add(7 * 24 * time.Hour)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subID,
		TMDBID:       603030,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Upgrade/v3_low_720p.mkv",
	}); err != nil {
		t.Fatalf("downgrade ingest: %v", err)
	}
	afterDowngrade, _ := repo.GetSubscribe(ctx, subID)
	if afterDowngrade.Note[NoteKeyBestVersionStartedAt] != t0.Add(4*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("lower-quality ingest must NOT refresh timer, got %v", afterDowngrade.Note[NoteKeyBestVersionStartedAt])
	}

	// Day 9（距 Day 4 有效升级满 5 天）：应触发超时归档
	*nowPtr = t0.Add(9 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("expected 1 archived 5 days after upgrade, got %d", n)
	}
}

func TestIssue603_InFlightDownloadOrLeaseBlocksTimeout(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, _, disp, _ := setupIssue603SQLiteEnv(t, t0)

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                   "InFlight Protected Film",
		Type:                   domain.MediaTypeMovie,
		TMDBID:                 603040,
		State:                  SubscribeStateRunning,
		BestVersion:            true,
		BestVersionTimeoutDays: intPtr603(3),
		CompletedEpisodes:      []int{0},
		Note: map[string]any{
			NoteKeyBestVersionStartedAt: t0.Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	*nowPtr = t0.Add(10 * 24 * time.Hour)

	// 1. 存在未过期在途洗版租约：严禁超时归档
	leaseKey := EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0}
	sc.leaseMu.Lock()
	sc.leases[leaseKey] = &InFlightEpisodeLease{
		Key:          leaseKey,
		TMDBID:       603040,
		DownloadHash: "hash_lease_1",
		CreatedAt:    *nowPtr,
		ExpiresAt:    nowPtr.Add(2 * time.Hour),
	}
	sc.leaseMu.Unlock()

	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("active lease must block timeout archive, got %d", n)
	}

	// 释放租约，但下载器中仍存在该订阅的进行中下载任务（通过 downloadhistory 关联）
	sc.deleteLeases([]EpisodeLeaseKey{leaseKey})
	if _, err := database.Exec(ctx, `
		INSERT INTO downloadhistory (path, type, title, tmdbid, download_hash, subscribe_id, date)
		VALUES ('/dl/movie', '电影', 'InFlight Protected Film', 603040, 'hash_dl_active', ?, '2026-08-10 00:00:00')
	`, subID); err != nil {
		t.Fatalf("insert downloadhistory: %v", err)
	}
	disp.mu.Lock()
	disp.active = []StalledDownloadItem{{
		Downloader:   "qb",
		DownloadHash: "hash_dl_active",
		Title:        "InFlight Protected Film 2160p",
		Progress:     0.45,
		State:        "downloading",
	}}
	disp.mu.Unlock()

	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("active download must block timeout archive, got %d", n)
	}

	// 3. 下载完成后转为保种（Progress=1.0），不再阻塞超时归档
	disp.mu.Lock()
	disp.active = []StalledDownloadItem{{
		Downloader:   "qb",
		DownloadHash: "hash_dl_active",
		Title:        "InFlight Protected Film 2160p",
		Progress:     1.0,
		State:        "uploading",
	}}
	disp.mu.Unlock()

	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("completed seeding torrent must not block timeout archive, got %d", n)
	}
}

func TestIssue603_PauseFreezesAndResumeContinuesAcrossRestart(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, _, _, _ := setupIssue603SQLiteEnv(t, t0)

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                   "Paused Timer Film",
		Type:                   domain.MediaTypeMovie,
		TMDBID:                 603050,
		State:                  SubscribeStateRunning,
		BestVersion:            true,
		BestVersionTimeoutDays: intPtr603(5),
		UserNote:               "stay-intact",
		Note: map[string]any{
			"extra_key": "still-here",
			"user_note": "stay-intact",
		},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// Day 0: 首次入库起算
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subID,
		TMDBID:       603050,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Paused/v1.mkv",
	}); err != nil {
		t.Fatalf("first ingest: %v", err)
	}

	// Day 2: 暂停订阅（R -> S），冻结计时并落盘
	*nowPtr = t0.Add(2 * 24 * time.Hour)
	sub, _ := repo.GetSubscribe(ctx, subID)
	prevState := sub.State
	sub.State = SubscribeStatePaused
	if !SyncBestVersionTimerOnStateChange(sub, prevState, sub.State, *nowPtr) {
		t.Fatalf("expected FreezeBestVersionTimer to trigger on R -> S")
	}
	if err := repo.SaveSubscribe(ctx, sub); err != nil {
		t.Fatalf("save paused sub: %v", err)
	}

	// 模拟服务重启：基于同一 SQLite 数据库创建全新 Repo 与 SubscribeChain
	restartedRepo := NewDBSubscribeRepository(database)
	restartedChain := NewSubscribeChain(SubscribeChainDeps{
		Repo:    restartedRepo,
		SubLock: keylock.NewSubscribeLock(),
		NowFunc: func() time.Time { return *nowPtr },
	})

	// Day 12（暂停 10 天期间）：绝不超时归档，且 note 其它字段完好无损
	*nowPtr = t0.Add(12 * 24 * time.Hour)
	if n := restartedChain.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("paused subscribe must not time out, got %d", n)
	}
	reloaded, _ := restartedRepo.GetSubscribe(ctx, subID)
	if reloaded == nil || reloaded.Note["extra_key"] != "still-here" || reloaded.UserNote != "stay-intact" {
		t.Fatalf("note corrupted after restart: %+v", reloaded)
	}

	// Day 12: 恢复订阅（S -> R），从冻结的 2 天进度继续计时
	prevState = reloaded.State
	reloaded.State = SubscribeStateRunning
	if !SyncBestVersionTimerOnStateChange(reloaded, prevState, reloaded.State, *nowPtr) {
		t.Fatalf("expected ResumeBestVersionTimer to trigger on S -> R")
	}
	if err := restartedRepo.SaveSubscribe(ctx, reloaded); err != nil {
		t.Fatalf("save resumed sub: %v", err)
	}

	// Day 14（累计 2 + 2 = 4 天 < 5 天）：不得归档
	*nowPtr = t0.Add(14 * 24 * time.Hour)
	if n := restartedChain.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("expected 0 archived at elapsed 4d (<5d), got %d", n)
	}

	// Day 15（累计 2 + 3 = 5 天 >= 5 天）：触发超时归档
	*nowPtr = t0.Add(15 * 24 * time.Hour)
	if n := restartedChain.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("expected 1 archived at elapsed 5d, got %d", n)
	}
}

func TestIssue603_DefaultsOverridesCompatibilityAndTopTier(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	database, repo, sc, nowPtr, _, _, _ := setupIssue603SQLiteEnv(t, t0)

	// 1. 默认 0 保持现有行为不变（100 天也不归档）
	subInheritID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "Inherit Default Film",
		Type:              domain.MediaTypeMovie,
		TMDBID:            603060,
		State:             SubscribeStateRunning,
		BestVersion:       true,
		CompletedEpisodes: []int{0},
		Note:              map[string]any{NoteKeyBestVersionStartedAt: t0.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatalf("create inherit sub: %v", err)
	}

	// 单订阅显式 0：覆盖全局正值，永不超时
	subZeroOverrideID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                   "Explicit Zero Override Film",
		Type:                   domain.MediaTypeMovie,
		TMDBID:                 603061,
		State:                  SubscribeStateRunning,
		BestVersion:            true,
		BestVersionTimeoutDays: intPtr603(0),
		CompletedEpisodes:      []int{0},
		Note:                   map[string]any{NoteKeyBestVersionStartedAt: t0.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatalf("create zero override sub: %v", err)
	}

	// 未开洗版订阅不受超时逻辑影响（入库即按现有逻辑正常归档，且非超时原因）
	subNonBestID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:        "Normal Non-Best Film",
		Type:        domain.MediaTypeMovie,
		TMDBID:      603062,
		State:       SubscribeStateRunning,
		BestVersion: false,
	})
	if err != nil {
		t.Fatalf("create non-best sub: %v", err)
	}

	*nowPtr = t0.Add(100 * 24 * time.Hour)
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 0 {
		t.Fatalf("default 0 must not archive any subscribe, got %d", n)
	}

	// 2. 开启全局电影默认洗版时限 7 天 -> 留空订阅超时归档，显式 0 订阅继续保留！
	if err := database.SetConfig(ctx, DefaultMovieSubscribeConfigKey, map[string]any{
		"best_version_timeout_days": 7,
	}); err != nil {
		t.Fatalf("set movie default timeout=7: %v", err)
	}
	if n := sc.ArchiveTimedOutBestVersionSubscribes(ctx); n != 1 {
		t.Fatalf("expected only inherit-default subscribe archived, got %d", n)
	}
	if s, _ := repo.GetSubscribe(ctx, subInheritID); s != nil {
		t.Fatalf("inherit-default subscribe should be archived")
	}
	if s, _ := repo.GetSubscribe(ctx, subZeroOverrideID); s == nil {
		t.Fatalf("explicit 0 override subscribe must NOT be archived")
	}

	// 3. 未开洗版订阅首次入库立即正常归档（archive_reason 为空）
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subNonBestID,
		TMDBID:       603062,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/Normal/movie.mkv",
	}); err != nil {
		t.Fatalf("normal ingest: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, subNonBestID); s != nil {
		t.Fatalf("non-best movie should archive immediately on ingest")
	}

	// 4. 开启洗版但已达顶档（top_tier_reached=true）时仍立即归档，不标记为超时
	subTopTierID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                   "Top Tier Immediate Film",
		Type:                   domain.MediaTypeMovie,
		TMDBID:                 603063,
		State:                  SubscribeStateRunning,
		BestVersion:            true,
		BestVersionTimeoutDays: intPtr603(30),
		Note:                   map[string]any{"top_tier_reached": true},
	})
	if err != nil {
		t.Fatalf("create top tier sub: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subTopTierID,
		TMDBID:       603063,
		MediaType:    domain.MediaTypeMovie,
		Episodes:     []int{0},
		MediaRelPath: "Movies/TopTier/movie.2160p.remux.mkv",
	}); err != nil {
		t.Fatalf("top tier ingest: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, subTopTierID); s != nil {
		t.Fatalf("top-tier best_version subscribe must archive immediately")
	}
	hist, _ := database.ListSubscribeHistory(ctx, string(domain.MediaTypeMovie), 1, 20)
	for _, item := range hist {
		if item["name"] == "Top Tier Immediate Film" && item["archive_reason"] == ArchiveReasonBestVersionTimeout {
			t.Fatalf("top-tier immediate archive must not be labeled best_version_timeout")
		}
	}
}
