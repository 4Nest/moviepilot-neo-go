package chain

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestIssue393_SubscribeDownloadAddedEventCarriesRealHashSubscribeIDAndMediaFields(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	evBus := &issue366RecordingEventBus{}

	// 故意令下载器返回与候选 Torrent.InfoHash 不同的真实入队 hash，验证事件携带的是实际入队 hash
	const realDispatchedHash = "9988776655443322110099887766554433221100"
	qbDrv := &issue366StubQBDriver{
		captureDownloaderDriver: captureDownloaderDriver{name: "qb_sub"},
		next:                    realDispatchedHash,
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb_sub",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, qbDrv)
	dlAdapter := NewDownloaderDispatcherAdapter(dlMgr).WithDownloadDirResolver(func(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo) string {
		return "local:/downloads/tv/sub"
	})

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Dispatcher: dlAdapter,
		Events:     evBus,
	})

	tvSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "星海奇旅",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       393101,
		Season:       1,
		TotalEpisode: 12,
		LackEpisode:  12,
		State:        SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}

	tvTor := domain.TorrentInfo{
		SiteName:  "DemoIndexer",
		Title:     "星海奇旅 S01E01-E04 2026 2160p WEB-DL H265 DDP5.1-SampleGroup",
		Enclosure: "magnet:?xt=urn:btih:1111111111111111111111111111111111111111",
		InfoHash:  "1111111111111111111111111111111111111111",
		Size:      4294967296,
		Seeders:   30,
	}

	round, err := sc.ExecuteSubscribeSearch(ctx, tvSubID, "rss", []indexer.SearchResultItem{{Torrent: tvTor}})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if round.SelectedCount != 1 {
		t.Fatalf("期望命中 1 个候选，实际 selected=%d", round.SelectedCount)
	}

	var dlPayload map[string]any
	for _, ev := range evBus.snapshot() {
		if ev.Type == domain.EventDownloadAdded {
			if m, ok := ev.Payload.(map[string]any); ok {
				dlPayload = m
			}
		}
	}
	if dlPayload == nil {
		t.Fatalf("未收到 EventDownloadAdded 事件")
	}

	if dlPayload["download_hash"] != realDispatchedHash {
		t.Fatalf("download_hash 应为下载器返回的真实入队 hash %q，实际=%#v", realDispatchedHash, dlPayload["download_hash"])
	}
	if gotSubID, _ := dlPayload["subscribe_id"].(int64); gotSubID != tvSubID {
		t.Fatalf("subscribe_id 应为 %d，实际=%#v", tvSubID, dlPayload["subscribe_id"])
	}
	if dlPayload["downloader"] != "qb_sub" || dlPayload["save_path"] != "/downloads/tv/sub" {
		t.Fatalf("downloader/save_path 异常: %+v", dlPayload)
	}
	if dlPayload["title"] != "星海奇旅" || dlPayload["title_year"] != "星海奇旅 (2026)" {
		t.Fatalf("title/title_year 异常: title=%#v title_year=%#v", dlPayload["title"], dlPayload["title_year"])
	}
	if dlPayload["torrent_title"] != strings.TrimSpace(tvTor.Title) {
		t.Fatalf("torrent_title 异常: %#v", dlPayload["torrent_title"])
	}
	if dlPayload["season_episode"] != "S01E01-E04" || dlPayload["download_episodes"] != "E01-E04" {
		t.Fatalf("season_episode/download_episodes 异常: se=%#v eps=%#v", dlPayload["season_episode"], dlPayload["download_episodes"])
	}
	if gotTMDB, _ := dlPayload["tmdbid"].(int); gotTMDB != 393101 {
		t.Fatalf("tmdbid 应为 393101，实际=%#v", dlPayload["tmdbid"])
	}
	if gotBytes, _ := dlPayload["size_bytes"].(int64); gotBytes != 4294967296 {
		t.Fatalf("size_bytes 应为 4294967296，实际=%#v", dlPayload["size_bytes"])
	}
}
