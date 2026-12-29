package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCategoryMatcher_TitleRegexAndKeywords(t *testing.T) {
	rawYAML := `
movie:
  演唱会:
    keywords: concert,live performance
  特典影像:
    title: '演唱会|Live|Tour'
  华语电影:
    original_language: zh,cn
    title: '!幕后|花絮'
  外语电影:
tv:
  特摄剧:
    origin_country: JP
    keywords: tokusatsu,super sentai
  短剧:
    keywords: miniseries
  欧美剧:
`
	m, err := NewCategoryMatcherFromYAML(rawYAML)
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", err)
	}

	// 1. 电影按 TMDB keywords 命中「演唱会」（大小写不敏感）
	got := m.MatchMediaInfo(&domain.MediaInfo{
		Type:     domain.MediaTypeMovie,
		Title:    "Taylor Swift",
		Keywords: []string{"Pop Music", "Concert"},
	})
	if got != "演唱会" {
		t.Fatalf("expected 演唱会, got %q", got)
	}

	// 2. 电影按 title 正则命中「特典影像」（支持英文名/原名匹配）
	got = m.MatchMediaInfo(&domain.MediaInfo{
		Type:    domain.MediaTypeMovie,
		Title:   "某巡演记录",
		EnTitle: "World Tour 2026",
	})
	if got != "特典影像" {
		t.Fatalf("expected 特典影像, got %q", got)
	}

	// 3. 电影 title 取反排除：含「花絮」跳过华语电影落入兜底
	got = m.MatchMediaInfo(&domain.MediaInfo{
		Type:             domain.MediaTypeMovie,
		Title:            "流浪地球幕后花絮",
		OriginalLanguage: "zh",
	})
	if got != "外语电影" {
		t.Fatalf("expected 外语电影 after negated title exclusion, got %q", got)
	}

	// 4. 剧集按 origin_country + keywords 命中「特摄剧」
	got = m.MatchMediaInfo(&domain.MediaInfo{
		Type:          domain.MediaTypeTV,
		Title:         "假面骑士",
		OriginCountry: []string{"JP"},
		Keywords:      []string{"Tokusatsu"},
	})
	if got != "特摄剧" {
		t.Fatalf("expected 特摄剧, got %q", got)
	}

	// 5. 直接 Match() 兼容原始 TMDB 嵌套 keywords 字典
	got = m.Match(domain.MediaTypeTV, map[string]any{
		"origin_country": []string{"JP"},
		"keywords": map[string]any{
			"results": []any{map[string]any{"id": 1, "name": "tokusatsu"}},
		},
	})
	if got != "特摄剧" {
		t.Fatalf("expected 特摄剧 from raw TMDB dict, got %q", got)
	}
}

func TestCategoryMatcher_RejectsInvalidAndReDoSTitleRegex(t *testing.T) {
	badConfigs := []CategoryConfig{
		{
			Movie: []CategoryRule{{Name: "坏正则", Conditions: map[string]string{"title": "[unclosed"}}},
		},
		{
			Movie: []CategoryRule{{Name: "ReDoS", Conditions: map[string]string{"title": "(a+)+$"}}},
		},
	}
	for _, cfg := range badConfigs {
		if _, err := ValidateAndNormalizeCategoryConfig(cfg); err == nil {
			t.Fatalf("expected validation error for unsafe title regex %+v", cfg.Movie[0].Conditions["title"])
		}
	}
}
