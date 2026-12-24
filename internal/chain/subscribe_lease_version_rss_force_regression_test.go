package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type b3MockSubRepo struct {
	mu          sync.Mutex
	nextID      int64
	subs        map[int64]*SubscribeRecord
	blacklisted map[string]DownloadFailureRecord
}

func newB3MockSubRepo() *b3MockSubRepo {
	return &b3MockSubRepo{
		nextID:      1,
		subs:        make(map[int64]*SubscribeRecord),
		blacklisted: make(map[string]DownloadFailureRecord),
	}
}

func (r *b3MockSubRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.subs[id]
	if !ok {
		return nil, nil
	}
	return cloneSubForTest(s), nil
}

func (r *b3MockSubRepo) ListActiveSubscribes(_ context.Context) ([]*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*SubscribeRecord, 0, len(r.subs))
	for _, s := range r.subs {
		if s.State == SubscribeStateNew || s.State == SubscribeStateRunning || s.State == SubscribeStateHold {
			out = append(out, cloneSubForTest(s))
		}
	}
	return out, nil
}

func (r *b3MockSubRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.nextID
	r.nextID++
	cp := cloneSubForTest(sub)
	cp.ID = id
	r.subs[id] = cp
	return id, nil
}

func (r *b3MockSubRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subs[sub.ID] = cloneSubForTest(sub)
	return nil
}

func (r *b3MockSubRepo) ArchiveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs, sub.ID)
	return nil
}

func (r *b3MockSubRepo) RecordDownloadFailure(_ context.Context, rec DownloadFailureRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blacklisted[strings.ToLower(strings.TrimSpace(rec.Fingerprint))] = rec
	return nil
}

func (r *b3MockSubRepo) IsDownloadBlacklisted(_ context.Context, fingerprint string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.blacklisted[strings.ToLower(strings.TrimSpace(fingerprint))]
	if !ok {
		return false, nil
	}
	return now.Before(rec.CooldownEnd), nil
}

type b3MockDispatcher struct {
	mu             sync.Mutex
	dispatchFn     func(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error)
	cancelFn       func(ctx context.Context, dlName, hash string, deleteFiles bool) error
	dispatched     []domain.TorrentInfo
	canceledHashes []string
}

func (d *b3MockDispatcher) DispatchDownload(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error) {
	d.mu.Lock()
	fn := d.dispatchFn
	d.dispatched = append(d.dispatched, tor)
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, sub, tor, versionID)
	}
	h := strings.TrimSpace(tor.InfoHash)
	if h == "" {
		h = shortHash(tor.Title)
	}
	return h, nil
}

func (d *b3MockDispatcher) CancelDownload(ctx context.Context, dlName, hash string, deleteFiles bool) error {
	d.mu.Lock()
	fn := d.cancelFn
	d.canceledHashes = append(d.canceledHashes, strings.ToLower(strings.TrimSpace(hash)))
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, dlName, hash, deleteFiles)
	}
	return nil
}

func (d *b3MockDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

type b3CaptureDriver struct {
	mu          sync.Mutex
	name        string
	addedOpts   []downloader.AddOptions
	addedResult downloader.AddResult
}

func (d *b3CaptureDriver) Type() string { return downloader.TypeQBittorrent }
func (d *b3CaptureDriver) Name() string { return d.name }
func (d *b3CaptureDriver) Ping(context.Context) (string, error) {
	return "ok", nil
}
func (d *b3CaptureDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addedOpts = append(d.addedOpts, opts)
	res := d.addedResult
	if res.Hash == "" {
		res.Hash = "cccc111122223333444455556666777788889999"
	}
	return &res, nil
}
func (d *b3CaptureDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *b3CaptureDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *b3CaptureDriver) SetWantedFiles(context.Context, string, []int, []int) error { return nil }
func (d *b3CaptureDriver) StartTorrents(context.Context, []string) error              { return nil }
func (d *b3CaptureDriver) StopTorrents(context.Context, []string) error               { return nil }
func (d *b3CaptureDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *b3CaptureDriver) SetTorrentTags(context.Context, []string, []string, bool) error { return nil }
func (d *b3CaptureDriver) SetTorrentCategory(context.Context, []string, string) error     { return nil }
func (d *b3CaptureDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error     { return nil }
func (d *b3CaptureDriver) Reannounce(context.Context, []string) error                     { return nil }
func (d *b3CaptureDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}

func newB3RSSSubscribeChain(t *testing.T, nowPtr *time.Time, disp SubscribeDownloadDispatcher) (*SubscribeChain, SubscribeRepository) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "b3_rss_seen.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := NewDBSubscribeRepository(database)
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:     &unraidAuditPassFilter{},
		Dispatcher: disp,
		NowFunc:    func() time.Time { return *nowPtr },
	})
	return sc, repo
}

// TestSubscribeLeasePreemptMultiPackReleasesSiblingLeases 验证 C07：
// 高优单集抢占取消低优多集包物理任务成功后，同作用域下共用该 Hash 的其余集数租约必须一并释放，
// 避免遗留 48h 孤儿租约阻塞后续补抓；同时当 CancelDownload 失败时严格保留原旧租约。
func TestSubscribeLeasePreemptMultiPackReleasesSiblingLeases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	fEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "默认画质",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K", Resolutions: []string{"2160p"}},
				{Name: "1080P", Resolutions: []string{"1080p"}},
			},
		},
	})

	t.Run("CancelSuccessReleasesAllSiblingPackLeases", func(t *testing.T) {
		repo := newB3MockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Starlight Chronicle",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          910007,
			Season:          1,
			TotalEpisode:    4,
			StartEpisode:    1,
			State:           SubscribeStateRunning,
			BestVersion:     true,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4}},
			LackEpisode:     4,
			FilterGroups:    []string{"默认画质"},
		})
		if err != nil {
			t.Fatal(err)
		}

		disp := &b3MockDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now },
		})

		hashOld := "1111111111111111111111111111111111111101"
		hashNew := "2222222222222222222222222222222222222201"
		hashEp2 := "3333333333333333333333333333333333333302"

		// 第 1 轮：推送 1080p 多集包 E01-E04，建立 1..4 租约
		r1, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Starlight.Chronicle.S01E01-E04.2026.1080p.WEB-DL.H265-DEMO",
					InfoHash:   hashOld,
					Size:       8 << 30,
					Seeders:    30,
				},
			},
		})
		if err != nil || r1.SelectedCount != 1 {
			t.Fatalf("第 1 轮推送多集包失败: round=%+v err=%v", r1, err)
		}
		for _, ep := range []int{1, 2, 3, 4} {
			l, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now)
			if !ok || !strings.EqualFold(l.DownloadHash, hashOld) {
				t.Fatalf("第 1 轮后 E%02d 应持有旧包租约，实际 ok=%v lease=%+v", ep, ok, l)
			}
		}

		// 第 2 轮：更高优 2160p 单集 E01 抢占取消 hashOld
		r2, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Starlight.Chronicle.S01E01.2026.2160p.WEB-DL.H265-DEMO",
					InfoHash:   hashNew,
					Size:       5 << 30,
					Seeders:    50,
				},
			},
		})
		if err != nil || r2.SelectedCount != 1 {
			t.Fatalf("第 2 轮高优单集抢占失败: round=%+v err=%v", r2, err)
		}
		disp.mu.Lock()
		canceled := append([]string(nil), disp.canceledHashes...)
		disp.mu.Unlock()
		if len(canceled) != 1 || canceled[0] != hashOld {
			t.Fatalf("应仅取消一次旧多集包 %s，实际=%v", hashOld, canceled)
		}

		// E01 持有新租约 hashNew；E02..E04 绝不可遗留指向 hashOld 的孤儿租约
		l1, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}, now)
		if !ok || !strings.EqualFold(l1.DownloadHash, hashNew) {
			t.Fatalf("E01 应持有新单集租约 %s，实际 ok=%v lease=%+v", hashNew, ok, l1)
		}
		for _, ep := range []int{2, 3, 4} {
			if orphan, exists := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now); exists {
				t.Fatalf("旧多集包被抢占取消后 E%02d 遗留孤儿租约: %+v", ep, orphan)
			}
		}

		// 第 3 轮：1080p E02 单集立刻可补抓，不再被 rejected_inflight 拦截
		r3, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Starlight.Chronicle.S01E02.2026.1080p.WEB-DL.H265-DEMO",
					InfoHash:   hashEp2,
					Size:       2 << 30,
					Seeders:    25,
				},
			},
		})
		if err != nil || r3.SelectedCount != 1 || r3.CoveredInFlight != 0 {
			t.Fatalf("释放孤儿租约后 E02 应正常补抓 (selected=1, inflight=0)，实际=%+v err=%v", r3, err)
		}
	})

	t.Run("CancelFailurePreservesAllOldLeases", func(t *testing.T) {
		repo := newB3MockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Starlight Chronicle",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          910008,
			Season:          1,
			TotalEpisode:    4,
			StartEpisode:    1,
			State:           SubscribeStateRunning,
			BestVersion:     true,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4}},
			LackEpisode:     4,
			FilterGroups:    []string{"默认画质"},
		})
		if err != nil {
			t.Fatal(err)
		}
		disp := &b3MockDispatcher{
			cancelFn: func(context.Context, string, string, bool) error {
				return errors.New("downloader connection refused")
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now },
		})

		hashOld := "4444444444444444444444444444444444444401"
		_, _ = sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Starlight.Chronicle.S01E01-E04.2026.1080p.WEB-DL.H265-DEMO",
					InfoHash:   hashOld,
					Size:       8 << 30,
					Seeders:    30,
				},
			},
		})
		_, _ = sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Starlight.Chronicle.S01E01.2026.2160p.WEB-DL.H265-DEMO",
					InfoHash:   "5555555555555555555555555555555555555501",
					Size:       5 << 30,
					Seeders:    50,
				},
			},
		})
		for _, ep := range []int{1, 2, 3, 4} {
			l, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now)
			if !ok || !strings.EqualFold(l.DownloadHash, hashOld) {
				t.Fatalf("CancelDownload 失败时 E%02d 应保留原租约 %s，实际 ok=%v lease=%+v", ep, hashOld, ok, l)
			}
		}
	})
}

// TestSubscribeTransferFailedEmptyEpisodesReleasesHashLeases 验证 C14：
// HandleTransferFailed 未携带 Episodes（剧集整包损坏、无法解析集号或无 SubscribeID 场景）时，
// 在拉黑坏种指纹的同时必须按 DownloadHash 释放对应在途租约，且绝不误伤同订阅其他正常任务的租约。
func TestSubscribeTransferFailedEmptyEpisodesReleasesHashLeases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 10, 30, 0, 0, time.UTC)

	repo := newB3MockSubRepo()
	tvSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Orbit Rescue",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          910014,
		Season:          1,
		TotalEpisode:    6,
		StartEpisode:    1,
		State:           SubscribeStateRunning,
		MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6}},
		LackEpisode:     6,
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: func() time.Time { return now },
	})

	badHash := "aaaa000000000000000000000000000000000014"
	goodHash := "bbbb000000000000000000000000000000000014"
	badFP := "fp-bad-pack-c14"

	for _, ep := range []int{1, 2} {
		sc.putLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: tvSubID, Season: 1, Episode: ep, VersionID: "default"},
			TMDBID:       910014,
			DownloadHash: badHash,
			Fingerprint:  badFP,
			CreatedAt:    now,
			ExpiresAt:    now.Add(DefaultLeaseTTL),
		})
	}
	sc.putLease(InFlightEpisodeLease{
		Key:          EpisodeLeaseKey{SubscribeID: tvSubID, Season: 1, Episode: 3, VersionID: "default"},
		TMDBID:       910014,
		DownloadHash: goodHash,
		Fingerprint:  "fp-good-ep3",
		CreatedAt:    now,
		ExpiresAt:    now.Add(DefaultLeaseTTL),
	})

	if err := sc.HandleTransferFailed(ctx, TransferFailedEventPayload{
		SubscribeID:  tvSubID,
		DownloadHash: badHash,
		SrcPath:      "/downloads/Orbit.Rescue.S01E01-E02.corrupt",
		Reason:       "目录中未找到有效视频文件",
	}); err != nil {
		t.Fatalf("HandleTransferFailed 失败: %v", err)
	}

	if bl, _ := repo.IsDownloadBlacklisted(ctx, badFP, now); !bl {
		t.Fatalf("坏种指纹 %s 应被拉黑", badFP)
	}
	for _, ep := range []int{1, 2} {
		if l, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: tvSubID, Season: 1, Episode: ep, VersionID: "default"}, now); ok {
			t.Fatalf("Episodes 为空时同 DownloadHash 的 E%02d 租约应已释放，实际残留=%+v", ep, l)
		}
	}
	if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: tvSubID, Season: 1, Episode: 3, VersionID: "default"}, now); !ok {
		t.Fatalf("同订阅其他任务 E03 的正常租约不应被误删")
	}

	// 额外验证 SubscribeID<=0 但携带 DownloadHash 场景同样释放租约不泄漏
	orphanHash := "cccc000000000000000000000000000000000014"
	sc.putLease(InFlightEpisodeLease{
		Key:          EpisodeLeaseKey{SubscribeID: 999, Season: 1, Episode: 1, VersionID: "default"},
		TMDBID:       910015,
		DownloadHash: orphanHash,
		Fingerprint:  "fp-orphan-c14",
		CreatedAt:    now,
		ExpiresAt:    now.Add(DefaultLeaseTTL),
	})
	if err := sc.HandleTransferFailed(ctx, TransferFailedEventPayload{
		SubscribeID:  0,
		DownloadHash: orphanHash,
		SrcPath:      "/downloads/unlinked.corrupt",
		Reason:       "CRC 校验失败",
	}); err != nil {
		t.Fatalf("SubscribeID=0 HandleTransferFailed 失败: %v", err)
	}
	if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: 999, Season: 1, Episode: 1, VersionID: "default"}, now); ok {
		t.Fatalf("SubscribeID=0 但带 DownloadHash 的失败事件也应释放对应租约")
	}
}

// TestSubscribeNormalDispatchWithoutDispatchedEpisodesFiltersCompletedLeases 验证 C19：
// 正常推送成功（derr==nil）但下载器未回填 DispatchedEpisodes 时，严禁按整包未过滤全集为已入库旧集建立 48h 孤儿租约；
// 同时验证真实 DownloaderDispatcherAdapter 在远端 magnet 直推场景回写准确目标集号。
func TestSubscribeNormalDispatchWithoutDispatchedEpisodesFiltersCompletedLeases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	t.Run("SubscribeChainFallbackFiltersCompletedOnSuccess", func(t *testing.T) {
		repo := newB3MockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Harbor Tales",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            910019,
			Season:            1,
			TotalEpisode:      12,
			StartEpisode:      1,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			MissingEpisodes:   map[string][]int{"1": {11, 12}},
			LackEpisode:       2,
		})
		if err != nil {
			t.Fatal(err)
		}
		disp := &b3MockDispatcher{
			dispatchFn: func(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
				// 故意不回写 meta.DispatchedEpisodes，模拟未预取种子文件清单的远端 URL/magnet 推送
				return tor.InfoHash, nil
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			Recognizer: rec,
			NowFunc:    func() time.Time { return now },
		})

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:    "MockSite",
					SiteDomain:  "tracker.example.invalid",
					Title:       "Harbor.Tales.S01E01-E12.2026.1080p.WEB-DL.H265-DEMO",
					Description: "全12集",
					InfoHash:    "aaaa111122223333444455556666777788880019",
					Size:        12 << 30,
					Seeders:     40,
				},
			},
		})
		if err != nil || round.SelectedCount != 1 {
			t.Fatalf("整季包补缺推送失败: round=%+v err=%v", round, err)
		}

		var leased []int
		for ep := 1; ep <= 12; ep++ {
			if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: ep, VersionID: "default"}, now); ok {
				leased = append(leased, ep)
			}
		}
		sort.Ints(leased)
		if !reflect.DeepEqual(leased, []int{11, 12}) {
			t.Fatalf("正常推送未回填 DispatchedEpisodes 时仅应对缺集 [11 12] 建租约，实际=%v", leased)
		}
	})

	t.Run("AdapterDirectMagnetPushWritesFilteredDispatchedEpisodes", func(t *testing.T) {
		mgr := downloader.NewMultiManager(nil)
		drv := &b3CaptureDriver{name: "qb-main"}
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name:    "qb-main",
			Type:    downloader.TypeQBittorrent,
			Default: true,
			Enabled: true,
		}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(rec)

		var dispatchedEps []int
		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			Episodes:           []int{1, 2, 3, 4, 5, 6},
			IsSeasonPack:       true,
			MissingSet:         map[int]bool{5: true, 6: true},
			CompletedSet:       map[int]bool{1: true, 2: true, 3: true, 4: true},
			BestVersion:        false,
			StartEpisode:       1,
			DispatchedEpisodes: &dispatchedEps,
		})
		sub := &SubscribeRecord{
			ID:           19,
			Name:         "Harbor Tales",
			Type:         domain.MediaTypeTV,
			TMDBID:       910019,
			Season:       1,
			TotalEpisode: 6,
		}
		_, err := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			Title:     "Harbor.Tales.S01E01-E06.2026.1080p.WEB-DL.H265-DEMO",
			Enclosure: "magnet:?xt=urn:btih:bbbb111122223333444455556666777788880019",
		}, "default")
		if err != nil {
			t.Fatalf("DispatchDownload 失败: %v", err)
		}
		sort.Ints(dispatchedEps)
		if !reflect.DeepEqual(dispatchedEps, []int{5, 6}) {
			t.Fatalf("远端磁力直推应回写缺集 [5 6] 到 DispatchedEpisodes，实际=%v", dispatchedEps)
		}
	})
}

// TestSubscribeMultiVersionDisabledRuleIngestRedirectsToEnabledBucket 验证 C10：
// 多版本订阅中某子规则被中途禁用后，其已下发的在途任务完成入库时，必须清理旧禁用桶的在途租约，
// 并将入库进度归属到缺失该集的启用子版本桶，避免聚合遗漏导致反复重复下载。
func TestSubscribeMultiVersionDisabledRuleIngestRedirectsToEnabledBucket(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 11, 30, 0, 0, time.UTC)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	enabledTrue := true
	enabledFalse := false

	t.Run("SingleEnabledFallbackPreventsRedownload", func(t *testing.T) {
		repo := newB3MockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Twin Version Show",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          910010,
			Season:          1,
			TotalEpisode:    2,
			StartEpisode:    1,
			State:           SubscribeStateRunning,
			VersionMode:     "all",
			MissingEpisodes: map[string][]int{"1": {1, 2}},
			LackEpisode:     2,
			VersionRules: []VersionRule{
				{ID: "v-main", Name: "主力版", Enabled: &enabledTrue},
				{ID: "v-alt", Name: "备用版", Enabled: &enabledFalse},
			},
			VersionProgress: map[string]VersionProgress{
				"v-main": {LackEpisode: 2, State: SubscribeStateRunning},
				"v-alt":  {LackEpisode: 2, State: SubscribeStateRunning},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		disp := &b3MockDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: disp,
			Recognizer: rec,
			NowFunc:    func() time.Time { return now },
		})

		// v-alt 被禁用前已有 E01 在途租约
		sc.putLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "v-alt"},
			TMDBID:       910010,
			DownloadHash: "aaaa111122223333444455556666777788880010",
			CreatedAt:    now,
			ExpiresAt:    now.Add(DefaultLeaseTTL),
		})

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			TMDBID:       910010,
			Season:       1,
			Episodes:     []int{1},
			VersionID:    "v-alt",
			DownloadHash: "aaaa111122223333444455556666777788880010",
			MediaRelPath: "/media/tv/Twin.Version.Show/S01E01.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent 失败: %v", err)
		}

		// 旧禁用桶 v-alt 的租约必须清理
		if l, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "v-alt"}, now); ok {
			t.Fatalf("禁用桶 v-alt 的旧租约应已释放，实际残留=%+v", l)
		}

		updated, err := repo.GetSubscribe(ctx, subID)
		if err != nil || updated == nil {
			t.Fatalf("读取更新后的订阅失败: %v", err)
		}
		if !reflect.DeepEqual(updated.VersionProgress["v-main"].CompletedEpisodes, []int{1}) {
			t.Fatalf("入库进度应回退归属到启用桶 v-main，实际 v-main=%v v-alt=%v",
				updated.VersionProgress["v-main"].CompletedEpisodes,
				updated.VersionProgress["v-alt"].CompletedEpisodes)
		}
		if !reflect.DeepEqual(updated.CompletedEpisodes, []int{1}) || updated.LackEpisode != 1 || !reflect.DeepEqual(updated.MissingEpisodes["1"], []int{2}) {
			t.Fatalf("主订阅聚合状态应推进为完成=[1] 缺集=[2] lack=1，实际 done=%v missing=%v lack=%d",
				updated.CompletedEpisodes, updated.MissingEpisodes, updated.LackEpisode)
		}

		// 下一轮遇到 E01 候选时绝不重复推送下载
		rNext, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.invalid",
					Title:      "Twin.Version.Show.S01E01.2026.1080p.WEB-DL.H265-DEMO",
					InfoHash:   "bbbb111122223333444455556666777788880010",
					Size:       2 << 30,
					Seeders:    20,
				},
			},
		})
		if err != nil {
			t.Fatalf("后续搜索异常: %v", err)
		}
		if rNext.SelectedCount != 0 {
			t.Fatalf("E01 已回退归属至启用桶入库，不应再触发重复下载，实际 selected=%d", rNext.SelectedCount)
		}
	})

	t.Run("PrefersEnabledBucketMissingTheEpisode", func(t *testing.T) {
		repo := newB3MockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Triple Version Show",
			Year:            "2026",
			Type:            domain.MediaTypeTV,
			TMDBID:          910011,
			Season:          1,
			TotalEpisode:    2,
			StartEpisode:    1,
			State:           SubscribeStateRunning,
			VersionMode:     "all",
			MissingEpisodes: map[string][]int{"1": {1, 2}},
			LackEpisode:     2,
			VersionRules: []VersionRule{
				{ID: "v-main", Name: "版本1", Enabled: &enabledTrue},
				{ID: "v-extra", Name: "版本2", Enabled: &enabledTrue},
				{ID: "v-alt", Name: "已禁用", Enabled: &enabledFalse},
			},
			VersionProgress: map[string]VersionProgress{
				"v-main":  {CompletedEpisodes: []int{1}, LackEpisode: 1, State: SubscribeStateRunning},
				"v-extra": {CompletedEpisodes: nil, LackEpisode: 2, State: SubscribeStateRunning},
				"v-alt":   {CompletedEpisodes: nil, LackEpisode: 2, State: SubscribeStateRunning},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    repo,
			NowFunc: func() time.Time { return now },
		})
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			TMDBID:       910011,
			Season:       1,
			Episodes:     []int{1},
			VersionID:    "v-alt",
			MediaRelPath: "/media/tv/Triple.Version.Show/S01E01.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent 失败: %v", err)
		}
		updated, _ := repo.GetSubscribe(ctx, subID)
		if !reflect.DeepEqual(updated.VersionProgress["v-extra"].CompletedEpisodes, []int{1}) {
			t.Fatalf("v-main 已有 E01 时，禁用桶入库应优先落入缺 E01 的启用桶 v-extra，实际=%v", updated.VersionProgress["v-extra"].CompletedEpisodes)
		}
		if !reflect.DeepEqual(updated.CompletedEpisodes, []int{1}) || updated.LackEpisode != 1 {
			t.Fatalf("两启用桶均已有 E01 后聚合应显示完成 [1] 缺 1 集，实际 done=%v lack=%d", updated.CompletedEpisodes, updated.LackEpisode)
		}
	})
}

// TestSubscribeRSSPermanentVsTransientPushErrorAndInFlightSeenGuard 验证 C13 + R1-02：
// 1. 永久不可恢复推送错误（401/403/404、无效种子、跨作品 hash 冲突）写入订阅级 6h seen，杜绝每轮无限重推；
// 2. 瞬态网络/下载器错误（connection refused / timeout / 503 / 429）绝不写 seen，恢复后立刻补推；
// 3. R1-02：因已有在途租约暂退的备选种（rejected_inflight）绝不被锁死在 6h seen 中，在途主种失败后备选种立即可补推。
func TestSubscribeRSSPermanentVsTransientPushErrorAndInFlightSeenGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("PermanentErrorsWriteSeenAndStopInfiniteRetry", func(t *testing.T) {
		permErrors := []struct {
			name string
			err  error
		}{
			{name: "HTTP401Passkey", err: errors.New("下载种子文件失败: HTTP 401 invalid passkey / 种子文件校验失败")},
			{name: "HTTP404NotFound", err: errors.New("MockSite 返回 HTTP 404，无法获取种子文件")},
			{name: "InvalidTorrent", err: fmt.Errorf("%w (MockSite)", indexer.ErrTorrentInvalidContent)},
			{name: "CrossWorkConflict", err: fmt.Errorf("%w: info_hash deadbeef 已归属另一作品 (tmdb-8888)，拒绝跨作品复下", ErrTorrentCrossWorkHashConflict)},
		}

		for idx, tc := range permErrors {
			t.Run(tc.name, func(t *testing.T) {
				now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
				var attempts atomic.Int32
				disp := &b3MockDispatcher{
					dispatchFn: func(context.Context, *SubscribeRecord, domain.TorrentInfo, string) (string, error) {
						attempts.Add(1)
						return "", tc.err
					},
				}
				sc, repo := newB3RSSSubscribeChain(t, &now, disp)
				subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
					Name:            "Meteor Drift",
					Type:            domain.MediaTypeTV,
					TMDBID:          910130 + idx,
					Season:          1,
					TotalEpisode:    12,
					LackEpisode:     12,
					MissingEpisodes: map[string][]int{"1": {1, 2}},
					State:           SubscribeStateRunning,
				})
				if err != nil {
					t.Fatal(err)
				}
				tor := domain.TorrentInfo{
					Title:    "Meteor.Drift.S01E01.1080p.WEB-DL.H265-DEMO",
					InfoHash: fmt.Sprintf("11111111111111111111111111111111111111%02d", idx),
					SiteName: "MockSite",
				}
				fp := indexer.RSSItemFingerprint(tor)

				for round := 0; round < 3; round++ {
					now = now.Add(5 * time.Minute)
					n, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{tor})
					if err != nil || n != 0 {
						t.Fatalf("round %d 期望 n=0 err=nil，实际 n=%d err=%v", round+1, n, err)
					}
				}
				if got := attempts.Load(); got != 1 {
					t.Fatalf("永久推送错误 [%s] 仅应尝试 1 次即写入 seen 冷却，实际尝试 %d 次", tc.name, got)
				}
				if !sc.isRSSSeen(subID, fp, now) {
					t.Fatalf("永久推送错误 [%s] 应已写入订阅 %d 的 RSS seen", tc.name, subID)
				}
			})
		}
	})

	t.Run("TransientErrorsNeverWriteSeenAndRetryOnRecovery", func(t *testing.T) {
		transientErrors := []struct {
			name string
			err  error
		}{
			{name: "ConnRefused", err: errors.New("connection refused: downloader offline")},
			{name: "DeadlineExceeded", err: fmt.Errorf("request failed: %w", context.DeadlineExceeded)},
			{name: "HTTP503", err: errors.New("MockSite 返回 HTTP 503，无法获取种子文件")},
			{name: "HTTP429", err: errors.New("MockSite 返回 HTTP 429 Too Many Requests")},
		}

		for idx, tc := range transientErrors {
			t.Run(tc.name, func(t *testing.T) {
				now := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
				var failFlag atomic.Bool
				failFlag.Store(true)
				disp := &b3MockDispatcher{
					dispatchFn: func(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
						if failFlag.Load() {
							return "", tc.err
						}
						return tor.InfoHash, nil
					},
				}
				sc, repo := newB3RSSSubscribeChain(t, &now, disp)
				subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
					Name:            "Meteor Drift",
					Type:            domain.MediaTypeTV,
					TMDBID:          910230 + idx,
					Season:          1,
					TotalEpisode:    12,
					LackEpisode:     12,
					MissingEpisodes: map[string][]int{"1": {1, 2}},
					State:           SubscribeStateRunning,
				})
				if err != nil {
					t.Fatal(err)
				}
				tor := domain.TorrentInfo{
					Title:    "Meteor.Drift.S01E01.1080p.WEB-DL.H265-DEMO",
					InfoHash: fmt.Sprintf("22222222222222222222222222222222222222%02d", idx),
					SiteName: "MockSite",
				}
				fp := indexer.RSSItemFingerprint(tor)

				n1, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{tor})
				if err != nil || n1 != 0 {
					t.Fatalf("第 1 轮瞬态失败期望 n=0，实际 n=%d err=%v", n1, err)
				}
				if sc.isRSSSeen(subID, fp, now) {
					t.Fatalf("瞬态推送错误 [%s] 严禁写入 RSS seen", tc.name)
				}

				failFlag.Store(false)
				now = now.Add(5 * time.Minute)
				n2, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{tor})
				if err != nil || n2 != 1 {
					t.Fatalf("恢复后第 2 轮应立刻补推成功 (n=1)，实际 n=%d err=%v", n2, err)
				}
			})
		}
	})

	t.Run("RejectedInFlightBackupCandidateNotLockedInSeen", func(t *testing.T) {
		now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		disp := &b3MockDispatcher{}
		sc, repo := newB3RSSSubscribeChain(t, &now, disp)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Backup Guard Show",
			Type:            domain.MediaTypeTV,
			TMDBID:          910330,
			Season:          1,
			TotalEpisode:    6,
			LackEpisode:     6,
			MissingEpisodes: map[string][]int{"1": {1, 2}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		primaryTor := domain.TorrentInfo{
			Title:    "Backup.Guard.Show.S01E01.1080p.WEB-DL.H265-MAIN",
			InfoHash: "3333333333333333333333333333333333333301",
			SiteName: "MockSite",
			Seeders:  100,
		}
		backupTor := domain.TorrentInfo{
			Title:    "Backup.Guard.Show.S01E01.1080p.WEB-DL.H265-ALT",
			InfoHash: "3333333333333333333333333333333333333302",
			SiteName: "MockSite",
			Seeders:  20,
		}
		primaryFP := indexer.RSSItemFingerprint(primaryTor)
		backupFP := indexer.RSSItemFingerprint(backupTor)

		// 第 1 轮：主种选中推送，备选种因同轮/在途占坑被 rejected_inflight
		n1, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{primaryTor, backupTor})
		if err != nil || n1 != 1 {
			t.Fatalf("第 1 轮应选中主种 1 条，实际 n=%d err=%v", n1, err)
		}
		if !sc.isRSSSeen(subID, primaryFP, now) {
			t.Fatalf("已推送主种应写入 seen")
		}
		if sc.isRSSSeen(subID, backupFP, now) {
			t.Fatalf("R1-02: rejected_inflight 备选种严禁被锁死在 6h seen 中")
		}

		// 主种随后整理失败并释放租约
		if err := sc.HandleTransferFailed(ctx, TransferFailedEventPayload{
			SubscribeID:  subID,
			DownloadHash: primaryTor.InfoHash,
			Episodes:     []int{1},
			SrcPath:      "/downloads/primary.mkv",
			Reason:       "视频损坏",
		}); err != nil {
			t.Fatalf("HandleTransferFailed 失败: %v", err)
		}

		// 第 2 轮：5 分钟后备选种仍在 RSS 列表中，应立刻顶上补推成功
		now = now.Add(5 * time.Minute)
		n2, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{backupTor})
		if err != nil || n2 != 1 {
			t.Fatalf("主种失败释放租约后，备选种应立即补推成功 (n=1)，实际 n=%d err=%v", n2, err)
		}
	})
}

// TestSubscribeForceApproveCacheMissSafeRecoveryAndFailClosed 验证 C17（Owner 方案 1）：
// 1. 候选原始带 passkey 链接绝不落盘到数据库或决策 JSON；
// 2. 进程重启/FIFO 淘汰致内存缓存 miss 且落库链接已脱敏时：
//   - 有 PageURL 与站点配置时，安全重拉详情页实时还原有效下载链接并推送成功（库内依然零明文 passkey）；
//   - 无 PageURL / 详情页不可用 / 重拉仍无鉴权参数时，直接返回清晰中文错误拒绝推送且绝不建立 48h 假租约；
//
// 3. 原本无 passkey 的公开链接重启后强制放行不受影响。
func TestSubscribeForceApproveCacheMissSafeRecoveryAndFailClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	// 严格 L1 规则：拦截 720p，迫使候选进入决策追踪卡待用户强制放行
	fEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "只要4K",
			Enabled: true,
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"720p"},
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K", Resolutions: []string{"2160p"}},
			},
		},
	})

	const (
		origPasskey    = "FAKE_PLACEHOLDER_KEY_001"
		refreshedKey   = "FAKE_REFRESHED_KEY_002"
		siteCookieText = "uid=9999; pass=FAKE_COOKIE_TOKEN"
		sampleHash     = "abcdef0123456789abcdef0123456789abcdef17"
	)

	// 打开真实 SQLite，用于验证落盘零明文 passkey 与真实 DownloaderDispatcherAdapter 站点查表重拉
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "force_approve_c17.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	defer database.Close()

	var detailCookieGot atomic.Value
	var detailBody atomic.Value
	detailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		detailCookieGot.Store(r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if v, ok := detailBody.Load().(string); ok {
			_, _ = w.Write([]byte(v))
		}
	}))
	defer detailSrv.Close()

	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "PrivateDemo",
		Domain:   "private.example.invalid",
		URL:      detailSrv.URL,
		Cookie:   siteCookieText,
		UA:       "NeoTestUA/1.0",
		Public:   0,
		IsActive: true,
	}); err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}

	subRepo := NewDBSubscribeRepository(database)
	subID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "Cipher Harbor",
		Year:         "2026",
		Type:         domain.MediaTypeMovie,
		TMDBID:       910017,
		State:        SubscribeStateRunning,
		FilterGroups: []string{"只要4K"},
	})
	if err != nil {
		t.Fatal(err)
	}

	origMagnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=Cipher.Harbor&tr=https%%3A%%2F%%2Ftracker.example.invalid%%2Fannounce%%3Fpasskey%%3D%s", sampleHash, origPasskey)
	pageURL := detailSrv.URL + "/details.php?id=17001"

	// 第 1 阶段：旧进程运行搜索，候选因 720p 被 L1 拒绝写入决策卡
	scBeforeRestart := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		Recognizer: rec,
		Filter:     fEng,
		NowFunc:    func() time.Time { return now },
	})
	round, err := scBeforeRestart.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "PrivateDemo",
				SiteDomain: "private.example.invalid",
				Title:      "Cipher.Harbor.2026.720p.WEB-DL.H264-DEMO",
				Enclosure:  origMagnet,
				PageURL:    pageURL,
				InfoHash:   sampleHash,
				Size:       1 << 30,
				Seeders:    15,
			},
		},
	})
	if err != nil || len(round.Candidates) != 1 {
		t.Fatalf("初始搜索应产出 1 条被拒候选，实际 round=%+v err=%v", round, err)
	}
	candID := round.Candidates[0].CandidateID

	// 安全红线校验：落盘数据库整行记录绝不含任何明文 passkey，且标记了 EnclosureSanitized=true
	assertDBHasNoSecret := func(t *testing.T, secrets ...string) {
		t.Helper()
		stored, gerr := subRepo.GetSubscribe(ctx, subID)
		if gerr != nil || stored == nil {
			t.Fatalf("读取落库订阅失败: %v", gerr)
		}
		rawJSON, _ := json.Marshal(stored)
		rawStr := string(rawJSON)
		for _, sec := range secrets {
			if strings.Contains(rawStr, sec) {
				t.Fatalf("安全红线违规：数据库/决策 JSON 中泄露了明文敏感凭据 %q", sec)
			}
		}
	}
	assertDBHasNoSecret(t, origPasskey, refreshedKey, siteCookieText)

	storedSub, _ := subRepo.GetSubscribe(ctx, subID)
	if storedSub.DecisionSummary == nil || len(storedSub.DecisionSummary.Rounds) == 0 || !storedSub.DecisionSummary.Rounds[0].Candidates[0].EnclosureSanitized {
		t.Fatalf("脱敏后的候选必须落盘 EnclosureSanitized=true 标记，实际=%+v", storedSub.DecisionSummary)
	}

	// 第 2 阶段：模拟进程重启（全新 SubscribeChain，内存 rawURLs 缓存完全 miss）
	t.Run("CacheMissRecoversFromDetailPageAndPushesWithoutPersistingPasskey", func(t *testing.T) {
		refreshedMagnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=Cipher.Harbor&tr=https%%3A%%2F%%2Ftracker.example.invalid%%2Fannounce%%3Fpasskey%%3D%s", sampleHash, refreshedKey)
		detailBody.Store(fmt.Sprintf(`<html><body><h1>Cipher Harbor</h1><a href="%s">磁力下载</a></body></html>`, refreshedMagnet))

		mgr := downloader.NewMultiManager(nil)
		drv := &b3CaptureDriver{
			name:        "qb-main",
			addedResult: downloader.AddResult{Hash: sampleHash},
		}
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name:    "qb-main",
			Type:    downloader.TypeQBittorrent,
			Default: true,
			Enabled: true,
		}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).
			WithHistoryDB(database).
			WithHTTPClient(detailSrv.Client())

		scAfterRestart := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Dispatcher: adapter,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now.Add(time.Minute) },
		})

		gotHash, err := scAfterRestart.ForceApproveCandidate(ctx, subID, candID)
		if err != nil {
			t.Fatalf("缓存 miss 后经详情页安全重拉应强制放行成功，实际 err=%v", err)
		}
		if !strings.EqualFold(gotHash, sampleHash) {
			t.Fatalf("返回 hash=%q want %q", gotHash, sampleHash)
		}
		if gotCookie, _ := detailCookieGot.Load().(string); gotCookie != siteCookieText {
			t.Fatalf("重拉详情页应自动携带站点 DB Cookie，实际=%q", gotCookie)
		}
		drv.mu.Lock()
		added := append([]downloader.AddOptions(nil), drv.addedOpts...)
		drv.mu.Unlock()
		if len(added) != 1 || !strings.Contains(added[0].Magnet, refreshedKey) {
			t.Fatalf("推送给下载器的磁力链接应包含重拉还原后的 passkey，实际=%+v", added)
		}
		// 再次验证推送并保存 forced 决策轮次后，数据库依然零明文 passkey
		assertDBHasNoSecret(t, origPasskey, refreshedKey, siteCookieText)
	})

	t.Run("CacheMissRefusesSanitizedURLAndCreatesNoLeaseWhenRecoveryFails", func(t *testing.T) {
		// 详情页返回无 passkey 的脱敏链接（或无有效下载链接）
		detailBody.Store(`<html><body><h1>Cipher Harbor</h1><a href="magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef17&amp;tr=https%3A%2F%2Ftracker.example.invalid%2Fannounce">脱敏磁力</a></body></html>`)

		mgr := downloader.NewMultiManager(nil)
		drv := &b3CaptureDriver{name: "qb-main"}
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name:    "qb-main",
			Type:    downloader.TypeQBittorrent,
			Default: true,
			Enabled: true,
		}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).
			WithHistoryDB(database).
			WithHTTPClient(detailSrv.Client())

		scFail := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Dispatcher: adapter,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now.Add(2 * time.Minute) },
		})

		_, err := scFail.ForceApproveCandidate(ctx, subID, candID)
		if err == nil {
			t.Fatalf("重拉详情页仍无有效鉴权参数时必须拒绝静默推送脱敏链接")
		}
		if !strings.Contains(err.Error(), "重新搜索") {
			t.Fatalf("错误消息应给出清晰中文提示引导重新搜索，实际=%q", err.Error())
		}
		if strings.Contains(err.Error(), origPasskey) || strings.Contains(err.Error(), refreshedKey) || strings.Contains(err.Error(), siteCookieText) {
			t.Fatalf("错误消息严禁包含敏感凭据: %q", err.Error())
		}
		drv.mu.Lock()
		pushCount := len(drv.addedOpts)
		drv.mu.Unlock()
		if pushCount != 0 {
			t.Fatalf("拒绝推送脱敏链接时绝不能调用下载器，实际调用 %d 次", pushCount)
		}
		if l, ok := scFail.getActiveLease(EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0, VersionID: "default"}, now.Add(2*time.Minute)); ok {
			t.Fatalf("强制放行失败时绝不能建立 48h 假租约，实际=%+v", l)
		}
	})

	t.Run("CacheMissWithoutPageURLRefusesAndCreatesNoLease", func(t *testing.T) {
		noPageSubID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "NoPage Movie",
			Year:         "2026",
			Type:         domain.MediaTypeMovie,
			TMDBID:       910018,
			State:        SubscribeStateRunning,
			FilterGroups: []string{"只要4K"},
		})
		if err != nil {
			t.Fatal(err)
		}
		scInit := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now },
		})
		rNoPage, err := scInit.ExecuteSubscribeSearch(ctx, noPageSubID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "PrivateDemo",
					SiteDomain: "private.example.invalid",
					Title:      "NoPage.Movie.2026.720p.WEB-DL.H264-DEMO",
					Enclosure:  origMagnet,
					PageURL:    "",
					InfoHash:   sampleHash,
					Size:       1 << 30,
					Seeders:    10,
				},
			},
		})
		if err != nil || len(rNoPage.Candidates) != 1 {
			t.Fatalf("初始化无 PageURL 候选失败: %+v err=%v", rNoPage, err)
		}
		disp := &b3MockDispatcher{}
		scRestart := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Dispatcher: disp,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now.Add(time.Minute) },
		})
		_, err = scRestart.ForceApproveCandidate(ctx, noPageSubID, rNoPage.Candidates[0].CandidateID)
		if err == nil || !strings.Contains(err.Error(), "缺少详情页地址") {
			t.Fatalf("无 PageURL 时应返回清晰中文拒绝错误，实际 err=%v", err)
		}
		disp.mu.Lock()
		dispatchedCnt := len(disp.dispatched)
		disp.mu.Unlock()
		if dispatchedCnt != 0 {
			t.Fatalf("拒绝时绝不能触发下载推送，实际=%d", dispatchedCnt)
		}
		if l, ok := scRestart.getActiveLease(EpisodeLeaseKey{SubscribeID: noPageSubID, Season: 0, Episode: 0, VersionID: "default"}, now.Add(time.Minute)); ok {
			t.Fatalf("拒绝时绝不能建立假租约，实际=%+v", l)
		}
	})

	t.Run("PublicMagnetWithoutPasskeyStillForceApprovesAfterRestart", func(t *testing.T) {
		pubSubID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "Open Commons Film",
			Year:         "2026",
			Type:         domain.MediaTypeMovie,
			TMDBID:       910020,
			State:        SubscribeStateRunning,
			FilterGroups: []string{"只要4K"},
		})
		if err != nil {
			t.Fatal(err)
		}
		pubMagnet := "magnet:?xt=urn:btih:fedcba9876543210fedcba9876543210fedcba20&dn=Open.Commons.Film"
		scInit := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now },
		})
		rPub, err := scInit.ExecuteSubscribeSearch(ctx, pubSubID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "PublicDemo",
					SiteDomain: "public.example.invalid",
					Title:      "Open.Commons.Film.2026.720p.WEB-DL.H264-DEMO",
					Enclosure:  pubMagnet,
					InfoHash:   "fedcba9876543210fedcba9876543210fedcba20",
					Size:       1 << 30,
					Seeders:    50,
				},
			},
		})
		if err != nil || len(rPub.Candidates) != 1 {
			t.Fatalf("初始化公开磁力候选失败: %+v err=%v", rPub, err)
		}
		disp := &b3MockDispatcher{}
		scRestart := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Dispatcher: disp,
			Recognizer: rec,
			Filter:     fEng,
			NowFunc:    func() time.Time { return now.Add(time.Minute) },
		})
		gotHash, err := scRestart.ForceApproveCandidate(ctx, pubSubID, rPub.Candidates[0].CandidateID)
		if err != nil || gotHash == "" {
			t.Fatalf("不含 passkey 的公开磁力重启后应正常强制放行，实际 hash=%q err=%v", gotHash, err)
		}
	})
}
