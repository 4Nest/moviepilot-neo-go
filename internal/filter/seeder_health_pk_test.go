package filter

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSimulatePK_DeprioritizesDeadAndSingleSeeder(t *testing.T) {
	prof := DefaultStructuredProfile()
	candidates := []RankedCandidate{
		{
			Torrent: &domain.TorrentInfo{
				Title:                "Demo.Movie.2023.2160p.WEB-DL.H265.DV.HDR.Atmos-GroupA",
				Description:          "中文字幕 官方压制",
				Size:                 9 * 1024 * 1024 * 1024,
				Seeders:              0,
				SeedersKnown:         true,
				DownloadVolumeFactor: 0,
			},
		},
		{
			Torrent: &domain.TorrentInfo{
				Title:                "Demo.Movie.2023.2160p.WEB-DL.H265.DV.HDR.Atmos-GroupA",
				Description:          "中文字幕 官方压制",
				Size:                 9 * 1024 * 1024 * 1024,
				Seeders:              1,
				SeedersKnown:         true,
				DownloadVolumeFactor: 0,
			},
		},
		{
			Torrent: &domain.TorrentInfo{
				Title:                "Demo.Movie.2023.2160p.WEB-DL.H265-GroupB",
				Size:                 10 * 1024 * 1024 * 1024,
				Seeders:              24,
				SeedersKnown:         true,
				DownloadVolumeFactor: 1,
			},
		},
	}

	ranked := SimulatePK(prof, candidates)
	if len(ranked) != 3 {
		t.Fatalf("期望 3 条排序结果，实际 %d", len(ranked))
	}
	if ranked[0].Torrent.Seeders != 24 {
		t.Fatalf("首位应为健康多做种(24)，实际 seeders=%d", ranked[0].Torrent.Seeders)
	}
	if ranked[1].Torrent.Seeders != 1 {
		t.Fatalf("次位应为 1 保种，实际 seeders=%d", ranked[1].Torrent.Seeders)
	}
	if ranked[2].Torrent.Seeders != 0 {
		t.Fatalf("末位应为断种(0)，实际 seeders=%d", ranked[2].Torrent.Seeders)
	}
}
