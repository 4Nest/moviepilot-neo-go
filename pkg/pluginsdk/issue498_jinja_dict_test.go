package pluginsdk

import (
	"fmt"
	"strings"
	"testing"
)

func TestIssue498JinjaDictLiteralAndGetLookup(t *testing.T) {
	const setMapTpl = `{% set ws_map = {'DSNP': 'Disney+', 'NF': 'Netflix', 'AMZN': 'Amazon', 'HMAX': 'Max', 'ATVP': 'Apple TV+'} %}{% set ws = ws_map.get(webSource, webSource) %}{{title}} {{season_episode}} {{videoFormat}}{% if ws %}.{{ws}}{% endif %}{% if releaseGroup %}{% if ws %}@{% else %}.{% endif %}{{releaseGroup}}{% endif %}{{fileExt}}`

	cases := []struct {
		name string
		tpl  string
		ctx  map[string]any
		want string
	}{
		{
			name: "set_map_DSNP",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "DSNP", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Disney+@ADWeb.mkv",
		},
		{
			name: "set_map_NF",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "NF", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Netflix@ADWeb.mkv",
		},
		{
			name: "set_map_AMZN",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "AMZN", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Amazon@ADWeb.mkv",
		},
		{
			name: "set_map_HMAX",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "HMAX", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Max@ADWeb.mkv",
		},
		{
			name: "set_map_ATVP",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "ATVP", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Apple TV+@ADWeb.mkv",
		},
		{
			name: "set_map_unmapped_fallback",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "Baha", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.Baha@ADWeb.mkv",
		},
		{
			name: "set_map_empty_webSource_no_dot_at",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "webSource": "", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.ADWeb.mkv",
		},
		{
			name: "set_map_nil_webSource_no_dot_at",
			tpl:  setMapTpl,
			ctx:  map[string]any{"title": "Some Anime", "season_episode": "S01E01", "videoFormat": "1080p", "releaseGroup": "ADWeb", "fileExt": ".mkv"},
			want: "Some Anime S01E01 1080p.ADWeb.mkv",
		},
		{
			name: "inline_dict_get_hit",
			tpl:  `{{ {'DSNP': 'Disney+', 'NF': 'Netflix'}.get(webSource, webSource) }}`,
			ctx:  map[string]any{"webSource": "DSNP"},
			want: "Disney+",
		},
		{
			name: "inline_dict_get_miss_fallback",
			tpl:  `{{ {'DSNP': 'Disney+', 'NF': 'Netflix'}.get(webSource, webSource) }}`,
			ctx:  map[string]any{"webSource": "CR"},
			want: "CR",
		},
		{
			name: "inline_dict_double_quotes_and_trailing_comma",
			tpl:  `{{ {"DSNP": "Disney+", "NF": "Netflix",}.get(webSource, "Other") }}`,
			ctx:  map[string]any{"webSource": "NF"},
			want: "Netflix",
		},
		{
			name: "inline_dict_no_spaces_tight_braces",
			tpl:  `{{{'DSNP':'Disney+'}.get('DSNP')}}`,
			ctx:  nil,
			want: "Disney+",
		},
		{
			name: "nested_dict_inline_braces_not_truncated",
			tpl:  `{{ {'a': {'b': 'ok'}}.get('a').get('b') }}`,
			ctx:  nil,
			want: "ok",
		},
		{
			name: "empty_dict_and_one_arg_get_miss",
			tpl:  `{% set m = {} %}[{{ m.get('DSNP') }}][{% if m.get('DSNP') %}Y{% else %}N{% endif %}][{% if m %}T{% else %}F{% endif %}]`,
			ctx:  nil,
			want: "[][N][F]",
		},
		{
			name: "explicit_empty_value_in_dict_wins_over_default",
			tpl:  `{% set m = {'DSNP': ''} %}{% set ws = m.get(webSource, webSource) %}[{{ ws }}][{% if ws %}Y{% else %}N{% endif %}]`,
			ctx:  map[string]any{"webSource": "DSNP"},
			want: "[][N]",
		},
		{
			name: "index_lookup_hit_and_miss",
			tpl:  `{% set m = {'NF': 'Netflix'} %}{{ m[webSource] }}|{{ m['MISSING'] }}`,
			ctx:  map[string]any{"webSource": "NF"},
			want: "Netflix|",
		},
		{
			name: "in_operator_and_length_filter",
			tpl:  `{% set m = {'NF': 'Netflix', 'AMZN': 'Amazon'} %}{{ 'NF' in m }}|{{ 'Netflix' in m }}|{{ 'CR' not in m }}|{{ m|length }}`,
			ctx:  nil,
			want: "True|False|True|2",
		},
		{
			name: "context_map_string_string_get_and_index",
			tpl:  `{{ m.get('NF', 'x') }}|{{ m.get('CR', 'fallback') }}|{{ m['NF'] }}`,
			ctx:  map[string]any{"m": map[string]string{"NF": "Netflix"}},
			want: "Netflix|fallback|Netflix",
		},
		{
			name: "escaped_legacy_quotes_in_dict_literal",
			tpl:  `{% set m = {\'DSNP\': \'Disney+\'} %}{{ m.get(webSource, webSource) }}`,
			ctx:  map[string]any{"webSource": "DSNP"},
			want: "Disney+",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RenderJinjaTemplate(tc.tpl, tc.ctx)
			if err != nil {
				t.Fatalf("RenderJinjaTemplate err = %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIssue498JinjaDictSandboxAndErrors(t *testing.T) {
	badCases := []struct {
		name string
		tpl  string
		ctx  map[string]any
	}{
		{
			name: "missing_colon",
			tpl:  `{{ {'DSNP' 'Disney+'} }}`,
		},
		{
			name: "missing_comma",
			tpl:  `{{ {'DSNP': 'Disney+' 'NF': 'Netflix'} }}`,
		},
		{
			name: "unclosed_dict_brace",
			tpl:  `{{ {'DSNP': 'Disney+' }}`,
		},
		{
			name: "get_zero_args",
			tpl:  `{{ {'DSNP': 'Disney+'}.get() }}`,
		},
		{
			name: "get_three_args",
			tpl:  `{{ {'DSNP': 'Disney+'}.get('DSNP', 'a', 'b') }}`,
		},
		{
			name: "get_on_non_dict_string",
			tpl:  `{{ webSource.get('a', 'b') }}`,
			ctx:  map[string]any{"webSource": "DSNP"},
		},
		{
			name: "get_on_non_dict_list",
			tpl:  `{{ ['a', 'b'].get('a') }}`,
		},
		{
			name: "banned_dict_method_pop",
			tpl:  `{{ {'DSNP': 'Disney+'}.pop('DSNP') }}`,
		},
		{
			name: "banned_dict_method_clear",
			tpl:  `{{ {'DSNP': 'Disney+'}.clear() }}`,
		},
		{
			name: "banned_dict_dunder_attr",
			tpl:  `{{ {'DSNP': 'Disney+'}.__class__ }}`,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if out, err := RenderJinjaTemplate(tc.tpl, tc.ctx); err == nil {
				t.Fatalf("expected error for %q, got out=%q", tc.tpl, out)
			}
		})
	}

	t.Run("dict_entry_limit_enforced", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("{{ {")
		for i := 0; i <= maxJinjaDictEntries; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, "'k%d':'v%d'", i, i)
		}
		sb.WriteString("}.get('k0') }}")
		if _, err := RenderJinjaTemplate(sb.String(), nil); err == nil {
			t.Fatalf("dict exceeding %d entries must be rejected", maxJinjaDictEntries)
		}
	})

	t.Run("dict_depth_limit_enforced", func(t *testing.T) {
		deep := strings.Repeat("{'a':", maxJinjaDictDepth+1) + "'x'" + strings.Repeat("}", maxJinjaDictDepth+1)
		if _, err := RenderJinjaTemplate("{{ "+deep+" }}", nil); err == nil {
			t.Fatalf("dict exceeding depth %d must be rejected", maxJinjaDictDepth)
		}
	})
}
