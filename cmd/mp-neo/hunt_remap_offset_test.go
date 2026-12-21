package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type stubTransferEpisodeRemapInvoker struct {
	fn func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult
}

func (s *stubTransferEpisodeRemapInvoker) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	if s.fn != nil {
		return s.fn(in)
	}
	return domain.EpisodeRemapHookResult{}
}

// TestBug04_TransferEpisodeOffsetNotBlockedOnSkipOrInvalidRemap 验证 BUG-04 整理链路端到端行为：
// 1. 插件仅返回 Skip: true 时，ApplyTransferEpisodeRemap 返回 false，整理链路正常应用订阅 EpisodeOffset（EP-5: S01E13 -> S01E08）；
// 2. 插件返回全越界非法字段被清洗时，ApplyTransferEpisodeRemap 返回 false，整理链路正常应用订阅 EpisodeOffset（EP-5: S01E13 -> S01E08）；
// 3. 插件正常改写季集（S01E13 -> S02E07）时，返回 remapped=true 并跳过订阅 EpisodeOffset（避免二次减 5 变成 S02E02），精准落盘 S02E07。
func TestBug04_TransferEpisodeOffsetNotBlockedOnSkipOrInvalidRemap(t *testing.T) {
	runCase := func(
		t *testing.T,
		subSeason int,
		hook domain.EpisodeRemapHookInvoker,
		wantFileName string,
		forbidFileNames []string,
	) {
		t.Helper()
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})
		h.deps.EpisodeRemapHooks = hook
		h.deps.SubscribeChain = nil

		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:          "Frieren",
			Year:          "2023",
			Type:          domain.MediaTypeTV,
			TMDBID:        209867,
			Season:        subSeason,
			TotalEpisode:  12,
			State:         chain.SubscribeStateRunning,
			EpisodeOffset: "EP-5",
		})
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}

		torHash := "aaaa1111bbbb2222cccc3333dddd4444eeee5555"
		torDir := filepath.Join(h.rawDir, "Frieren.Ep13.SubGroup")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		srcVideo := filepath.Join(torDir, "Frieren.S01E13.2160p.WEB-DL-SubGroup.mkv")
		if err := os.WriteFile(srcVideo, []byte("video-ep13"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:         torDir,
			Type:         string(domain.MediaTypeTV),
			Title:        "Frieren",
			Year:         "2023",
			TMDBID:       209867,
			Seasons:      "S01",
			Episodes:     "E08",
			Downloader:   "qb",
			DownloadHash: torHash,
			TorrentName:  "Frieren.S01E13.2160p.WEB-DL-SubGroup",
			Channel:      "Subscribe",
			SubscribeID:  &subID,
		}); err != nil {
			t.Fatalf("写入 downloadhistory 失败: %v", err)
		}

		h.stubDL.torrents = []downloader.TorrentItem{
			{
				Hash:        torHash,
				Name:        "Frieren.S01E13.2160p.WEB-DL-SubGroup",
				SavePath:    h.rawDir,
				ContentPath: torDir,
				Progress:    100,
				IsCompleted: true,
				Tags:        []string{"MoviePilot"},
			},
		}

		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}

		seasonDir := filepath.Join(h.strmRoot, "Frieren (2023)", "Season 01")
		wantPath := filepath.Join(seasonDir, wantFileName)
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("期望落盘 STRM(%s)，实际失败: %v", wantPath, err)
		}
		for _, forbidFileName := range forbidFileNames {
			forbidPath := filepath.Join(seasonDir, forbidFileName)
			if _, err := os.Stat(forbidPath); !os.IsNotExist(err) {
				t.Fatalf("不应落盘未偏移或错误偏移的 STRM(%s)", forbidPath)
			}
		}
	}

	t.Run("插件仅返回Skip=true时不屏蔽订阅EpisodeOffset", func(t *testing.T) {
		hook := &stubTransferEpisodeRemapInvoker{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:   0,
						Updated: true,
						Skip:    true,
					}},
				}
			},
		}
		runCase(t, 1, hook, "Frieren - S01E08 - 2160p SubGroup.strm", []string{
			"Frieren - S01E13 - 2160p SubGroup.strm",
		})
	})

	t.Run("插件返回全越界非法字段清洗后不屏蔽订阅EpisodeOffset", func(t *testing.T) {
		badSeason, badEp := -1, 99999
		hook := &stubTransferEpisodeRemapInvoker{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:        0,
						Updated:      true,
						BeginSeason:  &badSeason,
						BeginEpisode: &badEp,
					}},
				}
			},
		}
		runCase(t, 1, hook, "Frieren - S01E08 - 2160p SubGroup.strm", []string{
			"Frieren - S01E13 - 2160p SubGroup.strm",
		})
	})

	t.Run("插件正常改写季集时置位EpisodeRemapped并跳过EpisodeOffset避免二次偏移", func(t *testing.T) {
		s2, e7 := 2, 7
		hook := &stubTransferEpisodeRemapInvoker{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:        0,
						Updated:      true,
						BeginSeason:  &s2,
						BeginEpisode: &e7,
					}},
				}
			},
		}
		runCase(t, 2, hook, "Frieren - S02E07 - 2160p SubGroup.strm", []string{
			"Frieren - S02E02 - 2160p SubGroup.strm",
			"Frieren - S02E13 - 2160p SubGroup.strm",
			"Frieren - S01E08 - 2160p SubGroup.strm",
		})
	})
}
