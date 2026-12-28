package chain

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type leaseRestoreDispatcher struct {
	active        []StalledDownloadItem
	dispatchCalls int
}

func (d *leaseRestoreDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
	d.dispatchCalls++
	return "new-duplicate-hash", nil
}

func (d *leaseRestoreDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *leaseRestoreDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return append([]StalledDownloadItem(nil), d.active...), nil
}

func TestSubscribeLeasePersistenceAndRestartDedup(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "lease_persist.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer func() { _ = database.Close() }()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "饥饿游戏：收获日出",
		Year:            "2026",
		Type:            domain.MediaTypeMovie,
		TMDBID:          1300968,
		State:           SubscribeStateRunning,
		CurrentPriority: 8595,
		EpisodePriority: map[string]int{"0": 8595},
		MediaCategory:   "外语电影",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	now := time.Date(2026, 12, 29, 1, 22, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// 1. 进程 A 写入观众站占坑租约，自动持久化到 systemconfig.SubscribeInFlightLeases
	chainA := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: nowFn,
	})
	chainA.SeedInFlightLease(InFlightEpisodeLease{
		Key:             EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0},
		TMDBID:          1300968,
		DownloadHash:    "124ea004a6cf635d0c9e345bad0302b7412debf3",
		Downloader:      "Main",
		TorrentTitle:    "The Hunger Games Sunrise on the Reaping 2026 2160p MA WEB-DL H265 DV HDR DDP5.1 Atmos-BiVerse@ADWeb",
		EncodedPriority: 8595,
		TierCount:       6,
		CreatedAt:       now.Add(-2 * time.Hour),
		ExpiresAt:       now.Add(22 * time.Hour),
	})

	// 2. 模拟容器重启：全新进程 B 执行 RestoreLeases，随后处理来自彩虹岛的同分不同 hash 候选
	dispB := &leaseRestoreDispatcher{}
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "外语电影",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K 纯正 WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"PUREWEBDL"}},
			},
		},
	})
	chainB := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: dispB,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:     filterEng,
		NowFunc:    nowFn,
	})
	if restored := chainB.RestoreLeases(ctx); restored != 1 {
		t.Fatalf("expected 1 persisted lease restored after restart, got %d", restored)
	}

	// 验证在途锁直接拦截彩虹岛不同 hash 的同片候选，0 次重复推送
	subRec, err := repo.GetSubscribe(ctx, subID)
	if err != nil || subRec == nil {
		t.Fatalf("GetSubscribe failed: %v", err)
	}
	lease, hasLease := chainB.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0}, now)
	if !hasLease || lease.DownloadHash != "124ea004a6cf635d0c9e345bad0302b7412debf3" {
		t.Fatalf("expected active restored lease for audience torrent, got hasLease=%v lease=%+v", hasLease, lease)
	}

	// 3. 释放租约后同步持久化，再次重启不应复活
	if n := chainB.ReleaseLeasesByHash("124ea004a6cf635d0c9e345bad0302b7412debf3"); n != 1 {
		t.Fatalf("expected 1 lease released, got %d", n)
	}
	chainC := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: nowFn,
	})
	if restored := chainC.RestoreLeases(ctx); restored != 0 {
		t.Fatalf("expected 0 leases after release & restart, got %d", restored)
	}

	// 4. 模拟老版本升级（systemconfig 中无持久化租约），从下载器活跃任务 + downloadhistory 兜底重建租约
	if _, err := database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/media/Raw/Movie",
		Type:         "电影",
		Title:        "饥饿游戏：收获日出",
		Year:         "2026",
		TMDBID:       1300968,
		Downloader:   "Main",
		DownloadHash: "124ea004a6cf635d0c9e345bad0302b7412debf3",
		TorrentName:  "The Hunger Games Sunrise on the Reaping 2026 2160p MA WEB-DL H265 DV HDR DDP5.1 Atmos-BiVerse@ADWeb",
		TorrentSite:  "观众",
		Date:         "2026-12-28 22:54:07",
	}); err != nil {
		t.Fatalf("InsertDownloadHistory failed: %v", err)
	}
	dispUpgrade := &leaseRestoreDispatcher{
		active: []StalledDownloadItem{
			{
				Downloader:   "Main",
				DownloadHash: "124ea004a6cf635d0c9e345bad0302b7412debf3",
				Title:        "The Hunger Games Sunrise on the Reaping 2026 2160p MA WEB-DL H265 DV HDR DDP5.1 Atmos-BiVerse@ADWeb",
				Progress:     0,
				AddedAt:      now.Add(-2 * time.Hour),
				State:        "downloading",
			},
		},
	}
	chainUpgrade := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: dispUpgrade,
		NowFunc:    nowFn,
	})
	if restored := chainUpgrade.RestoreLeases(ctx); restored != 1 {
		t.Fatalf("expected 1 lease rebuilt from active downloader + downloadhistory, got %d", restored)
	}
	rebuilt, ok := chainUpgrade.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0}, now)
	if !ok || rebuilt.EncodedPriority != 8595 || rebuilt.DownloadHash != "124ea004a6cf635d0c9e345bad0302b7412debf3" {
		t.Fatalf("unexpected rebuilt lease: ok=%v lease=%+v", ok, rebuilt)
	}
}
