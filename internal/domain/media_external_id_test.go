package domain

import (
	"encoding/json"
	"testing"
)

func TestMediaInfoHasValidExternalMetadata(t *testing.T) {
	var nilMedia *MediaInfo
	if nilMedia.HasValidExternalMetadata() {
		t.Fatalf("nil MediaInfo 不应视为有效外部元数据")
	}

	cases := []struct {
		name  string
		media MediaInfo
		want  bool
	}{
		{
			name:  "bare_title_only",
			media: MediaInfo{Title: "Random Clip", Year: "2025", Type: MediaTypeMovie},
			want:  false,
		},
		{
			name:  "whitespace_ids_and_zero",
			media: MediaInfo{Title: "Empty", TMDBID: 0, DoubanID: "   ", BangumiID: 0, IMDBID: "\t", TVDBID: " ", Extra: map[string]any{"anilist_id": "0"}},
			want:  false,
		},
		{
			name:  "negative_anilist_id",
			media: MediaInfo{Title: "Neg", Extra: map[string]any{"anilist_id": -5}},
			want:  false,
		},
		{
			name:  "tmdb_id",
			media: MediaInfo{Title: "Movie", TMDBID: 157336},
			want:  true,
		},
		{
			name:  "douban_id",
			media: MediaInfo{Title: "Movie", DoubanID: "1889243"},
			want:  true,
		},
		{
			name:  "bangumi_id",
			media: MediaInfo{Title: "Anime", BangumiID: 400602},
			want:  true,
		},
		{
			name:  "imdb_id",
			media: MediaInfo{Title: "Movie", IMDBID: "tt0816692"},
			want:  true,
		},
		{
			name:  "tvdb_id",
			media: MediaInfo{Title: "Show", TVDBID: "389597"},
			want:  true,
		},
		{
			name:  "anilist_int",
			media: MediaInfo{Title: "Anime", Extra: map[string]any{"anilist_id": 154587}},
			want:  true,
		},
		{
			name:  "anilist_float64",
			media: MediaInfo{Title: "Anime", Extra: map[string]any{"anilist_id": float64(154587)}},
			want:  true,
		},
		{
			name:  "anilist_json_number",
			media: MediaInfo{Title: "Anime", Extra: map[string]any{"anilist_id": json.Number("154587")}},
			want:  true,
		},
		{
			name:  "anilist_string",
			media: MediaInfo{Title: "Anime", Extra: map[string]any{"anilist_id": " 154587 "}},
			want:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.media.HasValidExternalMetadata(); got != tc.want {
				t.Fatalf("HasValidExternalMetadata() = %v, want %v (media=%+v)", got, tc.want, tc.media)
			}
		})
	}
}
