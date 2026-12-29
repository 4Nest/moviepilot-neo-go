package chain

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// countingLeaseRepo 包装真实 DBSubscribeRepository，记录 SaveInFlightLeases 调用次数并支持钩子注入（延迟/失败）。
type countingLeaseRepo struct {
	*DBSubscribeRepository
	saveCalls atomic.Int64
	mu        sync.Mutex
	onSave    func(call int64, leases []InFlightEpisodeLease) error
}

func (r *countingLeaseRepo) SaveInFlightLeases(ctx context.Context, leases []InFlightEpisodeLease) error {
	call := r.saveCalls.Add(1)
	r.mu.Lock()
	hook := r.onSave
	r.mu.Unlock()
	if hook != nil {
		if err := hook(call, leases); err != nil {
			return err
		}
	}
	return r.DBSubscribeRepository.SaveInFlightLeases(ctx, leases)
}

func (r *countingLeaseRepo) setOnSave(fn func(call int64, leases []InFlightEpisodeLease) error) {
	r.mu.Lock()
	r.onSave = fn
	r.mu.Unlock()
}

type issue520TestDispatcher struct {
	mu           sync.Mutex
	onDispatch   func(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error)
	onCancel     func(ctx context.Context, downloader, hash string, deleteFiles bool) error
	canceledList []string
}

func (d *issue520TestDispatcher) DispatchDownload(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error) {
	d.mu.Lock()
	fn := d.onDispatch
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, sub, tor, versionID)
	}
	return stringsToHash(tor.InfoHash, "9999999999999999999999999999999999999999"), nil
}

func (d *issue520TestDispatcher) CancelDownload(ctx context.Context, downloader, hash string, deleteFiles bool) error {
	d.mu.Lock()
	d.canceledList = append(d.canceledList, hash)
	fn := d.onCancel
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, downloader, hash, deleteFiles)
	}
	return nil
}

func (d *issue520TestDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func stringsToHash(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func openIssue520LeaseTestDB(t *testing.T) (*db.DB, *countingLeaseRepo) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue520_chain.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, &countingLeaseRepo{
		DBSubscribeRepository: NewDBSubscribeRepository(database),
	}
}

func makeRangeInts(from, to int) []int {
	out := make([]int, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// TestIssue520_BatchDispatch1000Plus100AndIngestReleaseSinglePersist 验证 Issue #520 问题 2 核心路径：
// 1. 预置 1,000 条存量在途租约 + 一次 100 集整季派单，仅调用 SaveInFlightLeases 1 次；
// 2. 重启后新 SubscribeChain 从 SQLite 读回，1,100 条租约逐条完整一致；
// 3. 一次 100 集批次入库释放，仅调用 SaveInFlightLeases 1 次，重启后 100 条已释放、1,000 条存量完整保留。
func TestIssue520_BatchDispatch1000Plus100AndIngestReleaseSinglePersist(t *testing.T) {
	ctx := context.Background()
	_, repo := openIssue520LeaseTestDB(t)

	// 创建 10 个存量订阅（每个 100 集 = 1,000 条存量在途租约），确保重启 RestoreLeases 保留全部活跃订阅租约
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	existingLeases := make([]InFlightEpisodeLease, 0, 1000)
	for s := 0; s < 10; s++ {
		sid, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            fmt.Sprintf("ExistingShow-%02d", s+1),
			Year:            "2025",
			Type:            domain.MediaTypeTV,
			TMDBID:          60000 + s,
			Season:          1,
			TotalEpisode:    100,
			LackEpisode:     100,
			MissingEpisodes: map[string][]int{"1": makeRangeInts(1, 100)},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}
		for ep := 1; ep <= 100; ep++ {
			existingLeases = append(existingLeases, InFlightEpisodeLease{
				Key:             EpisodeLeaseKey{SubscribeID: sid, Season: 1, Episode: ep, VersionID: "default"},
				TMDBID:          60000 + s,
				DownloadHash:    fmt.Sprintf("10000000000000000000000000000000%04x%04x", s+1, ep),
				Downloader:      "qb-main",
				TorrentTitle:    fmt.Sprintf("ExistingShow.%02d.S01E%03d", s+1, ep),
				EncodedPriority: 5000,
				TierCount:       1,
				CreatedAt:       now.Add(-time.Hour),
				ExpiresAt:       now.Add(24 * time.Hour),
			})
		}
	}

	// 创建目标整季 100 集新订阅
	targetSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Season100 Show",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          70001,
		Season:          1,
		TotalEpisode:    100,
		LackEpisode:     100,
		Downloader:      "qb-main",
		MissingEpisodes: map[string][]int{"1": makeRangeInts(1, 100)},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	seasonPackHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	disp := &issue520TestDispatcher{
		onDispatch: func(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
			return seasonPackHash, nil
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		NowFunc:    nowFn,
	})
	// 批量预置 1,000 条存量在途租约后清零计数
	sc.putLeases(existingLeases)
	if got := repo.saveCalls.Load(); got != 1 {
		t.Fatalf("预置 1,000 条存量租约期望仅保存 1 次，实际=%d", got)
	}
	repo.saveCalls.Store(0)

	// 1. 一次 100 集整季派单：严格仅保存 1 次
	s1 := 1
	e1 := 1
	e100 := 100
	eps100 := makeRangeInts(1, 100)
	cands := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:     "Season100.Show.S01.Complete.E001-E100.2160p.WEB-DL",
				Enclosure: "magnet:?xt=urn:btih:" + seasonPackHash,
				Seeders:   50,
				Size:      50 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Season100 Show",
				Year:         "2026",
				Type:         domain.MediaTypeTV,
				BeginSeason:  &s1,
				BeginEpisode: &e1,
				EndEpisode:   &e100,
				EpisodeList:  eps100,
				ResourcePix:  "2160p",
				ResourceType: "WEB-DL",
			},
		},
	}
	if _, err := sc.ExecuteSubscribeSearch(ctx, targetSubID, "rss", cands); err != nil {
		t.Fatalf("100 集整季派单失败: %v", err)
	}
	if got := repo.saveCalls.Load(); got != 1 {
		t.Fatalf("1,000 存量 + 100 新增整季派单期望仅调用 SaveInFlightLeases 1 次，实际=%d", got)
	}

	// 2. 重启从 SQLite 读回并逐条核对全部 1,100 条租约
	scRestart := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: nowFn,
	})
	restored := scRestart.RestoreLeases(ctx)
	if restored != 1100 {
		t.Fatalf("重启后期望恢复 1,100 条租约，实际=%d", restored)
	}
	for _, want := range existingLeases {
		got, ok := scRestart.getActiveLease(want.Key, now)
		if !ok || got.DownloadHash != want.DownloadHash || got.TorrentTitle != want.TorrentTitle {
			t.Fatalf("存量租约 %+v 读回不一致: ok=%v got=%+v", want.Key, ok, got)
		}
	}
	for ep := 1; ep <= 100; ep++ {
		k := EpisodeLeaseKey{SubscribeID: targetSubID, Season: 1, Episode: ep, VersionID: "default"}
		got, ok := scRestart.getActiveLease(k, now)
		if !ok || got.DownloadHash != seasonPackHash || got.TMDBID != 70001 {
			t.Fatalf("新增第 %d 集租约读回不一致: ok=%v got=%+v", ep, ok, got)
		}
	}

	// 3. 批次入库释放全部 100 集：严格仅调用 SaveInFlightLeases 1 次
	repo.saveCalls.Store(0)
	if err := scRestart.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  targetSubID,
		TMDBID:       70001,
		MediaType:    domain.MediaTypeTV,
		Season:       1,
		Episodes:     eps100,
		VersionID:    "default",
		DownloadHash: seasonPackHash,
	}); err != nil {
		t.Fatalf("批次入库释放失败: %v", err)
	}
	if got := repo.saveCalls.Load(); got != 1 {
		t.Fatalf("100 集批次入库释放期望仅调用 SaveInFlightLeases 1 次，实际=%d", got)
	}

	// 4. 再次重启校验：目标订阅 100 条均已释放，1,000 条存量完整无损
	scAfterRelease := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: nowFn,
	})
	if restored2 := scAfterRelease.RestoreLeases(ctx); restored2 != 1000 {
		t.Fatalf("释放 100 集后重启期望剩余 1,000 条，实际=%d", restored2)
	}
	for ep := 1; ep <= 100; ep++ {
		k := EpisodeLeaseKey{SubscribeID: targetSubID, Season: 1, Episode: ep, VersionID: "default"}
		if _, ok := scAfterRelease.getActiveLease(k, now); ok {
			t.Fatalf("已入库第 %d 集租约不应在重启后复活", ep)
		}
	}
}

// TestIssue520_BatchLeaseEdgeCases 覆盖问题 2 全部高危边界：
// 1. 并发删订阅；2. 部分选集；3. 多版本与衍生变体；4. 取消旧任务部分失败；5. 保存失败恢复一致性；6. 并发慢写入防乱序覆盖。
func TestIssue520_BatchLeaseEdgeCases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	t.Run("并发删订阅阻止写入租约并撤回孤儿下载", func(t *testing.T) {
		database, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Concurrent Delete Show",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71001,
			Season:          1,
			TotalEpisode:    12,
			LackEpisode:     12,
			Downloader:      "qb-main",
			MissingEpisodes: map[string][]int{"1": makeRangeInts(1, 12)},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		var sc *SubscribeChain
		packHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		disp := &issue520TestDispatcher{
			onDispatch: func(dctx context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
				// 模拟派单往返期间订阅被并发删除
				if _, derr := database.Exec(dctx, `DELETE FROM subscribe WHERE id = ?`, subID); derr != nil {
					return "", derr
				}
				sc.ReleaseLeasesBySubscribeID(subID)
				return packHash, nil
			},
		}
		sc = NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			NowFunc:    nowFn,
		})

		s1, e1, e12 := 1, 1, 12
		cands := []indexer.SearchResultItem{{
			Torrent: domain.TorrentInfo{Title: "Concurrent.Delete.Show.S01E01-E12.1080p.WEB-DL", Enclosure: "magnet:?xt=urn:btih:" + packHash, Seeders: 20},
			Parsed:  &domain.ParsedMedia{Title: "Concurrent Delete Show", Year: "2026", Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1, EndEpisode: &e12, EpisodeList: makeRangeInts(1, 12)},
		}}
		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if len(sc.ActiveLeasesSnapshot()) != 0 {
			t.Fatalf("并发删订阅后内存中不应残留任何租约，实际=%d", len(sc.ActiveLeasesSnapshot()))
		}
		saved, err := repo.LoadInFlightLeases(ctx)
		if err != nil || len(saved) != 0 {
			t.Fatalf("并发删订阅后数据库中不应残留任何租约: len=%d err=%v", len(saved), err)
		}
		disp.mu.Lock()
		canceled := append([]string(nil), disp.canceledList...)
		disp.mu.Unlock()
		if len(canceled) != 1 || canceled[0] != packHash {
			t.Fatalf("并发删订阅后应自动撤回孤儿下载 %s，实际=%v", packHash, canceled)
		}
	})

	t.Run("部分选集仅对实际下载集数单次建租约", func(t *testing.T) {
		_, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Partial Select Show",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71002,
			Season:          1,
			TotalEpisode:    10,
			LackEpisode:     10,
			Downloader:      "qb-main",
			MissingEpisodes: map[string][]int{"1": makeRangeInts(1, 10)},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		packHash := "cccccccccccccccccccccccccccccccccccccccc"
		disp := &issue520TestDispatcher{
			onDispatch: func(dctx context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
				// 仅选文件下载第 3、5、7 集
				if meta := SubscribeDispatchMetaFromContext(dctx); meta != nil && meta.DispatchedEpisodes != nil {
					*meta.DispatchedEpisodes = []int{3, 5, 7}
				}
				return packHash, nil
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			NowFunc:    nowFn,
		})

		s1, e1, e10 := 1, 1, 10
		cands := []indexer.SearchResultItem{{
			Torrent: domain.TorrentInfo{Title: "Partial.Select.Show.S01E01-E10.1080p.WEB-DL", Enclosure: "magnet:?xt=urn:btih:" + packHash, Seeders: 20},
			Parsed:  &domain.ParsedMedia{Title: "Partial Select Show", Year: "2026", Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1, EndEpisode: &e10, EpisodeList: makeRangeInts(1, 10)},
		}}
		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatal(err)
		}
		if got := repo.saveCalls.Load(); got != 1 {
			t.Fatalf("部分选集批次写租约期望保存 1 次，实际=%d", got)
		}
		saved, err := repo.LoadInFlightLeases(ctx)
		if err != nil || len(saved) != 3 {
			t.Fatalf("期望仅持久化实际选集 3 条租约，实际=%d err=%v", len(saved), err)
		}
		for _, ep := range []int{3, 5, 7} {
			if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now); !ok {
				t.Fatalf("期望第 %d 集存在租约", ep)
			}
		}
		if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}, now); ok {
			t.Fatal("未选下载的第 1 集不应建立租约")
		}
	})

	t.Run("多版本与衍生变体隔离且批次释放各仅保存1次", func(t *testing.T) {
		_, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "MultiVer Variant Show",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71003,
			Season:          1,
			TotalEpisode:    6,
			LackEpisode:     6,
			MissingEpisodes: map[string][]int{"1": makeRangeInts(1, 6)},
			State:           SubscribeStateRunning,
			VersionRules: []VersionRule{
				{ID: "v4k", Name: "4K"},
				{ID: "v1080", Name: "1080p"},
			},
			VersionProgress: map[string]VersionProgress{
				"v4k":   {},
				"v1080": {},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo, NowFunc: nowFn})
		var seedBatch []InFlightEpisodeLease
		for ep := 1; ep <= 6; ep++ {
			seedBatch = append(seedBatch,
				InFlightEpisodeLease{
					Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "v4k"},
					TMDBID:       71003,
					DownloadHash: "ddddddddddddddddddddddddddddddddddddddd1",
					CreatedAt:    now,
					ExpiresAt:    now.Add(DefaultLeaseTTL),
				},
				InFlightEpisodeLease{
					Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "v1080"},
					TMDBID:       71003,
					DownloadHash: "ddddddddddddddddddddddddddddddddddddddd2",
					CreatedAt:    now,
					ExpiresAt:    now.Add(DefaultLeaseTTL),
				},
				InFlightEpisodeLease{
					Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "v4k", Variant: normalizeVariantKey(domain.VariantPure)},
					TMDBID:       71003,
					DownloadHash: "ddddddddddddddddddddddddddddddddddddddd3",
					CreatedAt:    now,
					ExpiresAt:    now.Add(DefaultLeaseTTL),
				},
			)
		}
		sc.putLeases(seedBatch)
		repo.saveCalls.Store(0)

		// 1) 衍生变体 6 集批次入库：仅保存 1 次，仅释放 v4k+VariantPure，保留正片 v4k 和 v1080
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:    subID,
			TMDBID:         71003,
			MediaType:      domain.MediaTypeTV,
			Season:         1,
			Episodes:       makeRangeInts(1, 6),
			VersionID:      "v4k",
			ContentVariant: domain.VariantPure,
		}); err != nil {
			t.Fatal(err)
		}
		if got := repo.saveCalls.Load(); got != 1 {
			t.Fatalf("衍生变体 6 集入库期望保存 1 次，实际=%d", got)
		}
		if len(sc.ActiveLeasesSnapshot()) != 12 {
			t.Fatalf("释放 6 条变体租约后应剩余 12 条正片租约，实际=%d", len(sc.ActiveLeasesSnapshot()))
		}

		// 2) 多版本 v4k 6 集批次入库：仅保存 1 次，保留 v1080 6 条
		repo.saveCalls.Store(0)
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID,
			TMDBID:      71003,
			MediaType:   domain.MediaTypeTV,
			Season:      1,
			Episodes:    makeRangeInts(1, 6),
			VersionID:   "v4k",
		}); err != nil {
			t.Fatal(err)
		}
		if got := repo.saveCalls.Load(); got != 1 {
			t.Fatalf("多版本 v4k 6 集入库期望保存 1 次，实际=%d", got)
		}
		if len(sc.ActiveLeasesSnapshot()) != 6 {
			t.Fatalf("释放 v4k 后应仅剩 v1080 的 6 条租约，实际=%d", len(sc.ActiveLeasesSnapshot()))
		}
		for ep := 1; ep <= 6; ep++ {
			if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "v1080"}, now); !ok {
				t.Fatalf("v1080 第 %d 集租约不应被误删", ep)
			}
		}
	})

	t.Run("取消旧任务部分失败时保留失败集旧租约并切换成功集新租约", func(t *testing.T) {
		_, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Preempt Partial Fail",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71004,
			Season:          1,
			TotalEpisode:    4,
			LackEpisode:     4,
			BestVersion:     true,
			Downloader:      "qb-main",
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		oldHashFail := "eeee000000000000000000000000000000000001"
		oldHashOK := "eeee000000000000000000000000000000000002"
		newHash := "ffff000000000000000000000000000000000009"
		disp := &issue520TestDispatcher{
			onDispatch: func(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
				return newHash, nil
			},
			onCancel: func(_ context.Context, _, hash string, _ bool) error {
				if hash == oldHashFail {
					return errors.New("qb cancel failed")
				}
				return nil
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo, Dispatcher: disp, NowFunc: nowFn})
		lowPri := domain.EncodePriority(1, 0, -500)
		sc.putLeases([]InFlightEpisodeLease{
			{Key: EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}, TMDBID: 71004, DownloadHash: oldHashFail, Downloader: "qb-main", EncodedPriority: lowPri, TierCount: 1, CreatedAt: now, ExpiresAt: now.Add(DefaultLeaseTTL)},
			{Key: EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 2, VersionID: "default"}, TMDBID: 71004, DownloadHash: oldHashFail, Downloader: "qb-main", EncodedPriority: lowPri, TierCount: 1, CreatedAt: now, ExpiresAt: now.Add(DefaultLeaseTTL)},
			{Key: EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 3, VersionID: "default"}, TMDBID: 71004, DownloadHash: oldHashOK, Downloader: "qb-main", EncodedPriority: lowPri, TierCount: 1, CreatedAt: now, ExpiresAt: now.Add(DefaultLeaseTTL)},
			{Key: EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 4, VersionID: "default"}, TMDBID: 71004, DownloadHash: oldHashOK, Downloader: "qb-main", EncodedPriority: lowPri, TierCount: 1, CreatedAt: now, ExpiresAt: now.Add(DefaultLeaseTTL)},
		})
		repo.saveCalls.Store(0)

		s1, e1, e4 := 1, 1, 4
		cands := []indexer.SearchResultItem{{
			Torrent: domain.TorrentInfo{Title: "Preempt.Partial.Fail.S01E01-E04.2160p.UHD.BluRay.REMUX.DV.HDR", Enclosure: "magnet:?xt=urn:btih:" + newHash, Seeders: 80, Size: 30 << 30},
			Parsed:  &domain.ParsedMedia{Title: "Preempt Partial Fail", Year: "2026", Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1, EndEpisode: &e4, EpisodeList: []int{1, 2, 3, 4}, ResourcePix: "2160p", ResourceType: "BluRay REMUX", ResourceEffect: "DV HDR"},
		}}
		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatal(err)
		}
		// 取消旧任务批量持久化 1 次 + 写入新租约批量持久化 1 次，总计 <= 2 次（不再是 4*2+4=12 次）
		if got := repo.saveCalls.Load(); got > 2 {
			t.Fatalf("抢占取消与写新租约合并保存期望 <=2 次，实际=%d", got)
		}

		// 验证重启恢复后：E1/E2 保留 oldHashFail，E3/E4 切换为 newHash
		scCheck := NewSubscribeChain(SubscribeChainDeps{Repo: repo, NowFunc: nowFn})
		if n := scCheck.RestoreLeases(ctx); n != 4 {
			t.Fatalf("期望恢复 4 条租约，实际=%d", n)
		}
		for _, ep := range []int{1, 2} {
			l, ok := scCheck.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now)
			if !ok || l.DownloadHash != oldHashFail {
				t.Fatalf("取消失败的 E%d 必须保留旧租约 %s，实际=%+v", ep, oldHashFail, l)
			}
		}
		for _, ep := range []int{3, 4} {
			l, ok := scCheck.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now)
			if !ok || l.DownloadHash != newHash {
				t.Fatalf("取消成功的 E%d 应切换为新租约 %s，实际=%+v", ep, newHash, l)
			}
		}
	})

	t.Run("保存失败保留内存占坑且后续操作自动补偿落盘恢复一致", func(t *testing.T) {
		_, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Save Failure Recovery",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71005,
			Season:          1,
			TotalEpisode:    5,
			LackEpisode:     5,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		var failFirst atomic.Bool
		failFirst.Store(true)
		repo.setOnSave(func(call int64, _ []InFlightEpisodeLease) error {
			if failFirst.CompareAndSwap(true, false) {
				return errors.New("database is locked")
			}
			return nil
		})

		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo, NowFunc: nowFn})
		batch := make([]InFlightEpisodeLease, 0, 5)
		for ep := 1; ep <= 5; ep++ {
			batch = append(batch, InFlightEpisodeLease{
				Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"},
				TMDBID:       71005,
				DownloadHash: "1111111111111111111111111111111111111111",
				CreatedAt:    now,
				ExpiresAt:    now.Add(DefaultLeaseTTL),
			})
		}

		// 第 1 次保存失败：内存中 5 条占坑仍完整保留，避免本进程重复推送；且版本号未推进为已持久化
		sc.putLeases(batch)
		if len(sc.ActiveLeasesSnapshot()) != 5 {
			t.Fatalf("保存失败不应回滚内存租约，实际=%d", len(sc.ActiveLeasesSnapshot()))
		}
		if persisted, err := repo.LoadInFlightLeases(ctx); err != nil || len(persisted) != 0 {
			t.Fatalf("第 1 次失败时数据库应尚未落盘: len=%d err=%v", len(persisted), err)
		}

		// 随后数据库恢复，即使仅再次调用 persistLeases（无新变更）也因 leasePersistedVersion < leaseVersion 自动补偿落盘
		if err := sc.persistLeases(); err != nil {
			t.Fatalf("补偿落盘应成功: %v", err)
		}
		persisted, err := repo.LoadInFlightLeases(ctx)
		if err != nil || len(persisted) != 5 {
			t.Fatalf("补偿落盘后数据库应完整恢复 5 条租约: len=%d err=%v", len(persisted), err)
		}
		// 再次调用 persistLeases：版本号已一致，应短路不产生冗余写库
		callsBefore := repo.saveCalls.Load()
		if err := sc.persistLeases(); err != nil {
			t.Fatal(err)
		}
		if repo.saveCalls.Load() != callsBefore {
			t.Fatalf("版本已同步时不应产生冗余写库: before=%d after=%d", callsBefore, repo.saveCalls.Load())
		}
	})

	t.Run("并发慢写入绝不以旧快照覆盖新状态且不阻塞内存读", func(t *testing.T) {
		_, repo := openIssue520LeaseTestDB(t)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Out Of Order Guard",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          71006,
			Season:          1,
			TotalEpisode:    4,
			LackEpisode:     4,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		firstSaveEntered := make(chan struct{})
		releaseFirstSave := make(chan struct{})
		repo.setOnSave(func(call int64, _ []InFlightEpisodeLease) error {
			if call == 1 {
				close(firstSaveEntered)
				<-releaseFirstSave
			}
			return nil
		})

		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo, NowFunc: nowFn})
		key1 := EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}
		key2 := EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 2, VersionID: "default"}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc.putLeases([]InFlightEpisodeLease{{
				Key:          key1,
				TMDBID:       71006,
				DownloadHash: "aaaa111111111111111111111111111111111111",
				CreatedAt:    now,
				ExpiresAt:    now.Add(DefaultLeaseTTL),
			}})
		}()

		<-firstSaveEntered

		// 慢写入进行期间：内存读路径绝对不可被阻塞
		readDone := make(chan bool, 1)
		go func() {
			_, ok := sc.getActiveLease(key1, now)
			readDone <- ok
		}()
		select {
		case ok := <-readDone:
			if !ok {
				t.Fatal("慢写库期间应能立即读到已写入内存的 key1")
			}
		case <-time.After(time.Second):
			t.Fatal("慢写库期间 getActiveLease 被阻塞")
		}

		// 并发触发新状态变更：写入 key2 并删除 key1
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc.putLeases([]InFlightEpisodeLease{{
				Key:          key2,
				TMDBID:       71006,
				DownloadHash: "bbbb222222222222222222222222222222222222",
				CreatedAt:    now,
				ExpiresAt:    now.Add(DefaultLeaseTTL),
			}})
			sc.deleteLeases([]EpisodeLeaseKey{key1})
		}()

		// 稍作等待确保并发变更已入内存并在等待持久化锁，再放行慢写入 A
		time.Sleep(20 * time.Millisecond)
		close(releaseFirstSave)
		wg.Wait()

		// 最终数据库快照必须严格反映最新状态：仅存 key2，key1 已被删，绝不被慢写入 A 的旧快照覆盖
		saved, err := repo.LoadInFlightLeases(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(saved) != 1 || saved[0].Key != key2 || saved[0].DownloadHash != "bbbb222222222222222222222222222222222222" {
			t.Fatalf("最终数据库快照应严格为最新状态 [key2]，实际=%+v", saved)
		}
	})
}
