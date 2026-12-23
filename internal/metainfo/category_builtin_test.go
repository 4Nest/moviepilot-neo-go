package metainfo

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuiltinCategoryPresetsAlignWithConfigFiles(t *testing.T) {
	checkPreset := func(presetID string, relFile string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", "configs", relFile))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", relFile, err)
		}
		fileCfg, err := ParseCategoryYAML(string(raw))
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", relFile, err)
		}
		var presetCfg CategoryConfig
		found := false
		for _, p := range BuiltinCategoryPresets() {
			if p.ID == presetID {
				presetCfg = p.Config
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("内置预设缺少 %q", presetID)
		}
		if !reflect.DeepEqual(presetCfg, fileCfg) {
			t.Fatalf("内置预设 %q 与 configs/%s 不一致:\ngot:  %+v\nwant: %+v", presetID, relFile, presetCfg, fileCfg)
		}
	}

	checkPreset("standard", "category.default.yaml")
	checkPreset("anime", "category.anime.yaml")

	meta := BuiltinCategoryMetadata()
	if len(meta.Presets) != 2 || len(meta.MovieGenres) == 0 || len(meta.TVGenres) == 0 || len(meta.Countries) == 0 || len(meta.Languages) == 0 {
		t.Fatalf("内置元数据字典不完整: presets=%d movieGenres=%d tvGenres=%d countries=%d languages=%d",
			len(meta.Presets), len(meta.MovieGenres), len(meta.TVGenres), len(meta.Countries), len(meta.Languages))
	}
}

func TestRenderCategoryYAML_OrderedRoundTripAndNestedPaths(t *testing.T) {
	orig := CategoryConfig{
		Movie: []CategoryRule{
			{Name: "电影/动画/日本剧场版", Conditions: map[string]string{
				"genre_ids":         "16",
				"original_language": "ja",
				"release_year":      "2000-2026",
				"adult":             "false",
			}},
			{Name: "电影/华语电影", Conditions: map[string]string{
				"original_language": "zh,cn",
			}},
			{Name: "电影/外语电影"},
		},
		TV: []CategoryRule{
			{Name: "动漫/日番", Conditions: map[string]string{
				"genre_ids":      "16",
				"origin_country": "JP",
			}},
			{Name: "剧集/欧美动画", Conditions: map[string]string{
				"genre_ids":      "16",
				"origin_country": "!JP,!CN,!TW,!HK",
			}},
			{Name: "剧集/其他剧集"},
		},
	}

	rendered := RenderCategoryYAML(orig)
	parsed, err := ParseCategoryYAML(rendered)
	if err != nil {
		t.Fatalf("ParseCategoryYAML(RenderCategoryYAML) 失败: %v\nYAML:\n%s", err, rendered)
	}
	if !reflect.DeepEqual(parsed, orig) {
		t.Fatalf("YAML 往返顺序或条件不一致:\ngot:  %+v\nwant: %+v\nYAML:\n%s", parsed, orig, rendered)
	}

	m, err := NewCategoryMatcherFromConfig(orig, CategorySourceDB)
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromConfig failed: %v", err)
	}
	if got := m.MatchMediaInfo(&domain.MediaInfo{
		Type:             domain.MediaTypeMovie,
		GenreIDs:         []int{16},
		OriginalLanguage: "ja",
		Year:             "2024",
		Extra:            map[string]any{"adult": false},
	}); got != "电影/动画/日本剧场版" {
		t.Fatalf("多级路径与多条件匹配异常: got %q", got)
	}
	if got := m.MatchMediaInfo(&domain.MediaInfo{
		Type:          domain.MediaTypeTV,
		GenreIDs:      []int{16},
		OriginCountry: []string{"US"},
	}); got != "剧集/欧美动画" {
		t.Fatalf("排除条件匹配异常: got %q", got)
	}
}

func TestValidateAndNormalizeCategoryConfig_RejectsInvalidAndDuplicate(t *testing.T) {
	if _, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{}); err == nil {
		t.Fatal("空分类配置应报错")
	}
	if _, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{
		Movie: []CategoryRule{
			{Name: "电影/华语电影", Conditions: map[string]string{"original_language": "zh"}},
			{Name: "电影/华语电影", Conditions: map[string]string{"original_language": "cn"}},
		},
	}); err == nil {
		t.Fatal("同分区重名分类应报错")
	}
	for _, badName := range []string{"", "../escape", `电影\华语`, "a/b/c/d/e", "/电影", "电影/"} {
		if _, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{
			Movie: []CategoryRule{{Name: badName}},
		}); err == nil {
			t.Fatalf("非法分类名 %q 应被拒绝", badName)
		}
	}
	if _, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{
		TV: []CategoryRule{{Name: "日番", Conditions: map[string]string{"123-bad": "16"}}},
	}); err == nil {
		t.Fatal("非法条件键应被拒绝")
	}

	// 验证 SaveConfig 热重载及同步 RawYAML
	m, err := NewCategoryMatcherFromConfig(DefaultCategoryConfig(), CategorySourceBuiltin)
	if err != nil {
		t.Fatal(err)
	}
	if m.Source() != CategorySourceBuiltin {
		t.Fatalf("初始 source 应为 builtin，实际=%q", m.Source())
	}
	nextCfg := CategoryConfig{
		Movie: []CategoryRule{{Name: "电影/精选", Conditions: map[string]string{"genre_ids": "16", "empty_val": "   "}}},
		TV:    []CategoryRule{{Name: "剧集/日番", Conditions: map[string]string{"origin_country": "JP"}}},
	}
	if err := m.SaveConfig(nextCfg); err != nil {
		t.Fatalf("SaveConfig 失败: %v", err)
	}
	if m.Source() != CategorySourceDB {
		t.Fatalf("SaveConfig 后 source 应为 db，实际=%q", m.Source())
	}
	if _, exists := m.Config().Movie[0].Conditions["empty_val"]; exists {
		t.Fatalf("空白条件值应自动清理")
	}
	if parsed, err := ParseCategoryYAML(m.RawYAML()); err != nil || len(parsed.Movie) != 1 || parsed.Movie[0].Name != "电影/精选" {
		t.Fatalf("SaveConfig 后 RawYAML 未同步最新配置: err=%v parsed=%+v", err, parsed)
	}
}
