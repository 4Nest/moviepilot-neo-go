package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestOverlayTransferFixes_OVC03_OVC04_OVC05(t *testing.T) {
	t.Run("OVC03A_JobTransfer应用leaseSub私有偏移CustomWords", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.SubscribeChain = nil
		h.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{})

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:         "Frieren",
			Year:         "2023",
			Type:         domain.MediaTypeTV,
			TMDBID:       209867,
			Season:       1,
			TotalEpisode: 24,
			State:        chain.SubscribeStateRunning,
			CustomWords:  "Frieren <> 1080p >> EP+12",
		})
		if err != nil {
			t.Fatal(err)
		}

		torHash := "1111aaaa2222bbbb3333cccc4444dddd5555eeee"
		torDir := filepath.Join(h.rawDir, "Frieren.S01E01.1080p-GRP")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Frieren.S01E01.1080p.WEB-DL-GRP.mkv"), []byte("ep1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:         torDir,
			Type:         string(domain.MediaTypeTV),
			Title:        "Frieren",
			Year:         "2023",
			TMDBID:       209867,
			Seasons:      "S01",
			Episodes:     "E13",
			Downloader:   "qb",
			DownloadHash: torHash,
			TorrentName:  "Frieren.S01E01.1080p.WEB-DL-GRP",
			Channel:      "Subscribe",
			SubscribeID:  &subID,
		}); err != nil {
			t.Fatal(err)
		}
		h.stubDL.torrents = []downloader.TorrentItem{{
			Hash:        torHash,
			Name:        "Frieren.S01E01.1080p.WEB-DL-GRP",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		}}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}
		wantPath := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01", "Frieren - S01E13 - 1080p GRP.strm")
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("期望按 leaseSub.CustomWords 落盘 %s: %v", wantPath, err)
		}
	})

	t.Run("OVC03B_JobTransfer尊重leaseSub_no-global隔离全局偏移", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.SubscribeChain = nil
		h.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{
			CustomIdentifiers: []string{"Frieren <> 1080p >> EP+12"},
		})

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:         "Frieren",
			Year:         "2023",
			Type:         domain.MediaTypeTV,
			TMDBID:       209867,
			Season:       1,
			TotalEpisode: 12,
			State:        chain.SubscribeStateRunning,
			CustomWords:  "@no-global",
		})
		if err != nil {
			t.Fatal(err)
		}

		torHash := "2222aaaa2222bbbb3333cccc4444dddd5555eeee"
		torDir := filepath.Join(h.rawDir, "Frieren.S01E01.Iso")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Frieren - 01 [1080p][GRP].mkv"), []byte("ep1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:         torDir,
			Type:         string(domain.MediaTypeTV),
			Title:        "Frieren",
			Year:         "2023",
			TMDBID:       209867,
			Seasons:      "S01",
			Episodes:     "E01",
			Downloader:   "qb",
			DownloadHash: torHash,
			TorrentName:  "Frieren - 01 [1080p][GRP]",
			Channel:      "Subscribe",
			SubscribeID:  &subID,
		}); err != nil {
			t.Fatal(err)
		}
		h.stubDL.torrents = []downloader.TorrentItem{{
			Hash:        torHash,
			Name:        "Frieren - 01 [1080p][GRP]",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		}}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}
		seasonDir := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01")
		matchesE01, _ := filepath.Glob(filepath.Join(seasonDir, "Frieren - S01E01*.strm"))
		matchesE13, _ := filepath.Glob(filepath.Join(seasonDir, "Frieren - S01E13*.strm"))
		if len(matchesE01) == 0 || len(matchesE13) > 0 {
			entries, _ := os.ReadDir(seasonDir)
			t.Fatalf("期望 @no-global 屏蔽全局偏移落盘 S01E01 且不落盘 S01E13: e01=%v e13=%v all=%v", matchesE01, matchesE13, entries)
		}
	})

	t.Run("OVC04_JobTransfer正向EpisodeOffset不被alreadySeasonLocal跳过", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.SubscribeChain = nil
		h.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{})

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:          "Frieren",
			Year:          "2023",
			Type:          domain.MediaTypeTV,
			TMDBID:        209867,
			Season:        1,
			TotalEpisode:  24,
			State:         chain.SubscribeStateRunning,
			EpisodeOffset: "EP+12",
		})
		if err != nil {
			t.Fatal(err)
		}

		torHash := "3333aaaa2222bbbb3333cccc4444dddd5555eeee"
		torDir := filepath.Join(h.rawDir, "Frieren.Part2.E01")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Frieren.S01E01.1080p.WEB-DL-GRP.mkv"), []byte("ep13"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:         torDir,
			Type:         string(domain.MediaTypeTV),
			Title:        "Frieren",
			Year:         "2023",
			TMDBID:       209867,
			Seasons:      "S01",
			Episodes:     "E13",
			Downloader:   "qb",
			DownloadHash: torHash,
			TorrentName:  "Frieren.S01E01.1080p.WEB-DL-GRP",
			Channel:      "Subscribe",
			SubscribeID:  &subID,
		}); err != nil {
			t.Fatal(err)
		}
		h.stubDL.torrents = []downloader.TorrentItem{{
			Hash:        torHash,
			Name:        "Frieren.S01E01.1080p.WEB-DL-GRP",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		}}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}
		wantPath := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01", "Frieren - S01E13 - 1080p GRP.strm")
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("期望正向 EpisodeOffset=EP+12 落盘 %s: %v", wantPath, err)
		}
	})

	t.Run("OVC05A_整包副标题不污染多文件种子中的裸数字单集文件", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.SubscribeChain = nil
		h.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{})

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:         "Frieren",
			Year:         "2023",
			Type:         domain.MediaTypeTV,
			TMDBID:       209867,
			Season:       1,
			TotalEpisode: 100,
			State:        chain.SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		torHash := "4444aaaa2222bbbb3333cccc4444dddd5555eeee"
		torDir := filepath.Join(h.rawDir, "Frieren.S01.1080p.WEB-DL-GRP")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "62.mp4"), []byte("ep62"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "63.mp4"), []byte("ep63"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:               torDir,
			Type:               string(domain.MediaTypeTV),
			Title:              "Frieren",
			Year:               "2023",
			TMDBID:             209867,
			Seasons:            "S01",
			Downloader:         "qb",
			DownloadHash:       torHash,
			TorrentName:        "Frieren.S01.1080p.WEB-DL-GRP",
			TorrentDescription: "葬送的芙莉莲 | 第01-12集 | 1080p",
			Channel:            "Subscribe",
			SubscribeID:        &subID,
		}); err != nil {
			t.Fatal(err)
		}
		h.stubDL.torrents = []downloader.TorrentItem{{
			Hash:        torHash,
			Name:        "Frieren.S01.1080p.WEB-DL-GRP",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		}}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}
		want62 := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01", "Frieren - S01E62 - 1080p GRP.strm")
		want63 := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01", "Frieren - S01E63 - 1080p GRP.strm")
		if _, err := os.Stat(want62); err != nil {
			t.Fatalf("裸数字文件 62.mp4 被整包副标题污染，未落盘 %s: %v", want62, err)
		}
		if _, err := os.Stat(want63); err != nil {
			t.Fatalf("裸数字文件 63.mp4 被整包副标题污染，未落盘 %s: %v", want63, err)
		}
	})

	t.Run("OVC05B_单文件缺少尾标时继承种子已命中的自定义偏移词", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.SubscribeChain = nil
		h.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{
			CustomIdentifiers: []string{"Frieren <> 1080p >> EP+12"},
		})

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:         "Frieren",
			Year:         "2023",
			Type:         domain.MediaTypeTV,
			TMDBID:       209867,
			Season:       1,
			TotalEpisode: 24,
			State:        chain.SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		torHash := "5555aaaa2222bbbb3333cccc4444dddd5555eeee"
		torDir := filepath.Join(h.rawDir, "Frieren.SingleMissingPix")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Frieren.S01E05-GRP.mkv"), []byte("ep17"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:               torDir,
			Type:               string(domain.MediaTypeTV),
			Title:              "Frieren",
			Year:               "2023",
			TMDBID:             209867,
			Seasons:            "S01",
			Episodes:           "E17",
			Downloader:         "qb",
			DownloadHash:       torHash,
			TorrentName:        "Frieren.S01E05.1080p.WEB-DL-GRP",
			TorrentDescription: "葬送的芙莉莲 | 第05集 | 1080p",
			Channel:            "Subscribe",
			SubscribeID:        &subID,
		}); err != nil {
			t.Fatal(err)
		}
		h.stubDL.torrents = []downloader.TorrentItem{{
			Hash:        torHash,
			Name:        "Frieren.S01E05.1080p.WEB-DL-GRP",
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Progress:    100,
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
		}}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}
		wantPath := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01", "Frieren - S01E17 - 1080p GRP.strm")
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("单文件缺尾标未继承种子偏移，期望落盘 %s: %v", wantPath, err)
		}
	})
}
