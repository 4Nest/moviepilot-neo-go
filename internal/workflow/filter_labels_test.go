package workflow

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestFilterTorrentsActionMatchesTorrentLabels(t *testing.T) {
	act := filterTorrentsAction{}
	ac := &ActionContext{
		Torrents: []TorrentContext{
			{
				TorrentInfo: &domain.TorrentInfo{
					Title:       "Sample Anime S01 2026 1080p BluRay x265 10bit FLAC 2.0-TestGroup",
					Description: "示例番剧 第一季 [01-12Fin] [简繁字幕]",
					Labels:      []string{"官方", "中字", "动画", "完结"},
				},
			},
			{
				TorrentInfo: &domain.TorrentInfo{
					Title:       "Sample Anime S01 2026 1080p BluRay x264 FLAC 2.0-TestGroup",
					Description: "示例番剧 第一季 [01-12Fin] [简繁字幕]",
					Labels:      []string{"官方", "中字", "动画", "完结"},
				},
			},
			{
				TorrentInfo: &domain.TorrentInfo{
					Title:       "Sample Drama S01 2026 1080p BluRay x265 10bit FLAC 2.0-TestGroup",
					Description: "示例真人剧 第一季 [01-12Fin] [简繁字幕]",
					Labels:      []string{"官方", "中字", "完结"},
				},
			},
		},
	}

	res := act.Execute(context.Background(), ActionRequest{
		Action: Action{
			ID:   "filter_anime",
			Type: "FilterTorrentsAction",
			Data: map[string]any{
				"quality": "BluRay",
				"include": "动画",
				"exclude": "Remux|x264",
			},
		},
		Context: ac,
		Deps:    &ActionDeps{},
	})
	if !res.Success {
		t.Fatalf("FilterTorrentsAction 执行失败: %s", res.Message)
	}
	if len(res.Context.Torrents) != 1 {
		t.Fatalf("期望仅保留带动画标签的 x265 种子 1 条，实际 %d 条（msg=%s）", len(res.Context.Torrents), res.Message)
	}
	if got := res.Context.Torrents[0].TorrentInfo.Title; got != "Sample Anime S01 2026 1080p BluRay x265 10bit FLAC 2.0-TestGroup" {
		t.Fatalf("保留条目不符预期: %s", got)
	}

	// 验证 exclude 同样可命中站点标签（如排除「完结」）
	resEx := act.Execute(context.Background(), ActionRequest{
		Action: Action{
			ID:   "filter_no_complete",
			Type: "FilterTorrentsAction",
			Data: map[string]any{
				"include": "动画",
				"exclude": "完结",
			},
		},
		Context: &ActionContext{
			Torrents: []TorrentContext{
				{
					TorrentInfo: &domain.TorrentInfo{
						Title:       "Sample Anime S01 2026 1080p BluRay x265-TestGroup",
						Description: "示例番剧 第一季",
						Labels:      []string{"动画", "完结"},
					},
				},
			},
		},
		Deps: &ActionDeps{},
	})
	if !resEx.Success || len(resEx.Context.Torrents) != 0 {
		t.Fatalf("exclude 应命中站点标签「完结」并淘汰该条目，实际 kept=%d msg=%s", len(resEx.Context.Torrents), resEx.Message)
	}
}
