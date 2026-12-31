package api

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestExtractSiteBrowseTorrentID_DownloadLinkEndpoint(t *testing.T) {
	cases := []struct {
		name string
		t    domain.TorrentInfo
		want string
	}{
		{
			name: "download-link 中段数字为 ID",
			t:    domain.TorrentInfo{Enclosure: "https://api.example.test/v1/api/torrents/57458/download-link"},
			want: "57458",
		},
		{
			name: "download-link 端点未命中时回退 detail 页 ID",
			t: domain.TorrentInfo{
				Enclosure: "https://api.example.test/v1/api/torrents/57458/download-link",
				PageURL:   "https://example.test/detail/57458",
			},
			want: "57458",
		},
		{
			name: "孤立 download-link 不得当作种子 ID",
			t:    domain.TorrentInfo{Enclosure: "https://example.test/download-link"},
			want: "",
		},
	}
	for _, tc := range cases {
		if got := extractSiteBrowseTorrentID(tc.t); got != tc.want {
			t.Errorf("%s: extractSiteBrowseTorrentID = %q, want %q", tc.name, got, tc.want)
		}
	}
}
