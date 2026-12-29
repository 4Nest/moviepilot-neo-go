package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue538_DefaultAnimeGenreID16Classification 验证 Issue #538 决策：
// Neo 内置标准/动漫两套预设及分类匹配器稳定采用固定 TMDB 默认动漫类型 ID 16。
func TestIssue538_DefaultAnimeGenreID16Classification(t *testing.T) {
	presets := make(map[string]CategoryConfig)
	for _, p := range BuiltinCategoryPresets() {
		presets[p.ID] = p.Config
	}

	stdMatcher, err := NewCategoryMatcherFromConfig(presets["standard"], CategorySourceBuiltin)
	if err != nil {
		t.Fatalf("init standard matcher: %v", err)
	}
	animeMatcher, err := NewCategoryMatcherFromConfig(presets["anime"], CategorySourceBuiltin)
	if err != nil {
		t.Fatalf("init anime matcher: %v", err)
	}

	cases := []struct {
		name         string
		matcher      *CategoryMatcher
		info         *domain.MediaInfo
		wantCategory string
	}{
		{
			name:    "standard_movie_anime_genre_16",
			matcher: stdMatcher,
			info: &domain.MediaInfo{
				Type:             domain.MediaTypeMovie,
				GenreIDs:         []int{16},
				OriginalLanguage: "ja",
			},
			wantCategory: "动画电影",
		},
		{
			name:    "standard_tv_jp_anime_genre_16",
			matcher: stdMatcher,
			info: &domain.MediaInfo{
				Type:          domain.MediaTypeTV,
				GenreIDs:      []int{16, 10759},
				OriginCountry: []string{"JP"},
			},
			wantCategory: "日番",
		},
		{
			name:    "standard_tv_cn_anime_genre_16",
			matcher: stdMatcher,
			info: &domain.MediaInfo{
				Type:          domain.MediaTypeTV,
				GenreIDs:      []int{16},
				OriginCountry: []string{"CN"},
			},
			wantCategory: "国漫",
		},
		{
			name:    "standard_tv_non_anime_does_not_match_anime",
			matcher: stdMatcher,
			info: &domain.MediaInfo{
				Type:          domain.MediaTypeTV,
				GenreIDs:      []int{18, 9648},
				OriginCountry: []string{"JP"},
			},
			wantCategory: "日韩剧",
		},
		{
			name:    "anime_preset_movie_jp_genre_16",
			matcher: animeMatcher,
			info: &domain.MediaInfo{
				Type:             domain.MediaTypeMovie,
				GenreIDs:         []int{16},
				OriginalLanguage: "ja",
			},
			wantCategory: "日本剧场版",
		},
		{
			name:    "anime_preset_tv_western_genre_16",
			matcher: animeMatcher,
			info: &domain.MediaInfo{
				Type:          domain.MediaTypeTV,
				GenreIDs:      []int{16},
				OriginCountry: []string{"US"},
			},
			wantCategory: "欧美动画",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.matcher.MatchMediaInfo(tc.info); got != tc.wantCategory {
				t.Fatalf("MatchMediaInfo() = %q, want %q", got, tc.wantCategory)
			}
		})
	}
}
