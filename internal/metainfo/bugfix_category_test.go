package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBug024_ParseCategoryYAMLDeepValidation(t *testing.T) {
	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{"empty_string", ""},
		{"whitespace_only", "   \n\t  "},
		{"comments_only", "# 仅注释无映射\n# line 2\n"},
		{"top_level_scalar", "just a string"},
		{"top_level_sequence", "- movie\n- tv\n"},
		{"colon_garbage_mapping", ":::invalid:::"},
		{"unknown_top_key", "anime:\n  日番:\n    genre_ids: '16'\n"},
		{"empty_root_map", "{}"},
		{"movie_scalar_int", "movie: 123"},
		{"movie_scalar_str", `movie: "abc"`},
		{"movie_sequence", "movie: []"},
		{"movie_null_value", "movie:\n"},
		{"tv_scalar_int", "tv: 456"},
		{"zero_subcategories", "movie: {}\ntv: {}\n"},
		{"subcat_cond_scalar_int", "movie:\n  动画电影: 123\n"},
		{"subcat_cond_scalar_str", "movie:\n  动画电影: \"16\"\n"},
		{"subcat_cond_sequence", "movie:\n  动画电影:\n    - 16\n"},
		{"subcat_bad_cond_key", "movie:\n  动画电影:\n    '123-bad-key': '16'\n"},
		{"subcat_nested_map_cond_val", "movie:\n  动画电影:\n    genre_ids:\n      nested: '16'\n"},
		{"subcat_path_traversal_name", "movie:\n  ../evil:\n    genre_ids: '16'\n"},
	}

	for _, tc := range invalidPayloads {
		if cfg, err := ParseCategoryYAML(tc.raw); err == nil {
			t.Errorf("用例 %s (%q) 应返回校验错误，实际成功解析为: %+v", tc.name, tc.raw, cfg)
		}
	}

	// 验证合法配置（含单顶层 tv、空条件兜底分类、序列值条件）正常解析且 SaveRawYAML 拒绝坏配置时不破坏原内存配置
	validYAML := `
movie:
  动画电影:
    genre_ids: [16]
  外语电影:
tv:
  日番:
    genre_ids: '16'
    origin_country: 'JP'
`
	m, err := NewCategoryMatcherFromYAML(validYAML)
	if err != nil {
		t.Fatalf("合法 category.yaml 解析失败: %v", err)
	}
	if got := m.Match(domain.MediaTypeMovie, map[string]any{"genre_ids": []int{16}}); got != "动画电影" {
		t.Fatalf("动画电影匹配异常: got %q", got)
	}
	if got := m.Match(domain.MediaTypeMovie, map[string]any{"genre_ids": []int{28}}); got != "外语电影" {
		t.Fatalf("兜底分类匹配异常: got %q", got)
	}

	// 尝试用畸形 YAML 覆盖，必须报错且原内存分类完好保留
	for _, bad := range []string{"", "movie: 123", ":::invalid:::"} {
		if err := m.SaveRawYAML(bad); err == nil {
			t.Fatalf("SaveRawYAML(%q) 必须拒绝保存", bad)
		}
	}
	if len(m.Config().Movie) != 2 || len(m.Config().TV) != 1 {
		t.Fatalf("SaveRawYAML 拒绝非法内容后原分类被破坏: %+v", m.Config())
	}
}
