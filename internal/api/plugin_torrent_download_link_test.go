package api

import "testing"

// TestExtractTorrentsDownloadLinkID_ExactTorrentsSegment 验证 .../torrents/{id}/download-link 识别：
// 大小写不敏感，且必须精确匹配 /torrents 路径段（不能误命中 nottorrents 等前缀相同的段）。
func TestExtractTorrentsDownloadLinkID_ExactTorrentsSegment(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{"standard", "v1/api/torrents/57458/download-link", "57458"},
		{"leading_slash_trimmed_by_caller", "torrents/57458/download-link", "57458"},
		{"case_insensitive", "V1/API/Torrents/57458/Download-Link", "57458"},
		{"trailing_slash", "v1/api/torrents/57458/download-link/", "57458"},
		{"nottorrents_segment_rejected", "v1/api/nottorrents/57458/download-link", ""},
		{"xtorrents_segment_rejected", "v1/api/xtorrents/57458/download-link", ""},
		{"non_numeric_id_rejected", "v1/api/torrents/abc/download-link", ""},
		{"missing_id", "v1/api/torrents//download-link", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTorrentsDownloadLinkID(tc.path); got != tc.want {
				t.Fatalf("extractTorrentsDownloadLinkID(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}
