package pluginsdk

import (
	"math"
	"strings"
	"testing"
)

func TestRenderJinjaTemplate_MoviePilotComplexSyntaxAndFloatNormalization(t *testing.T) {
	movieTpl := `{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}{% set aud = audioCodec | replace(\'DDP \', \'DDP\') | replace(\'TrueHD \', \'TrueHD\') | replace(\'DTS-HD MA \', \'DTS-HD.MA\') if audioCodec else \'\' %}{% if videoFormat or webSource or resourceType or videoCodec or videoBit or effect or aud or customization or releaseGroup %} - {% if videoFormat %}[{{videoFormat}}]{% if webSource or resourceType or videoCodec or videoBit or effect or aud or customization %} {% endif %}{% endif %}{{ [webSource, resourceType, videoCodec, videoBit, effect, aud, customization] | select | join(\'.\') | replace(\' \', \'.\') }}{% if releaseGroup %}{% if videoFormat or webSource or resourceType or videoCodec or videoBit or effect or aud or customization %}-{% endif %}{{releaseGroup}}{% endif %}{% endif %}{{fileExt}}`

	gotMovie, err := RenderJinjaTemplate(movieTpl, map[string]any{
		"title":         "沙丘2",
		"year":          "2024",
		"tmdbid":        float64(693134), // JSON 跨进程解码后的整数 float64
		"videoFormat":   "2160p",
		"resourceType":  "BluRay.REMUX",
		"videoCodec":    "H265",
		"videoBit":      "10bit",
		"effect":        "HDR.DV",
		"audioCodec":    "TrueHD.Atmos.7.1",
		"customization": "HQ@中字",
		"releaseGroup":  "WiKi",
		"fileExt":       ".mkv",
		"_internal":     "secret",
	})
	if err != nil {
		t.Fatalf("复杂电影 Jinja2 模板渲染失败: %v", err)
	}
	wantMovie := "沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) {tmdb-693134} - [2160p] BluRay.REMUX.H265.10bit.HDR.DV.TrueHD.Atmos.7.1.HQ@中字-WiKi.mkv"
	if gotMovie != wantMovie {
		t.Fatalf("复杂电影模板渲染不符:\ngot:  %s\nwant: %s", gotMovie, wantMovie)
	}

	tvTpl := `{{title}}{% if year %} ({{year}}){% endif %}/Season {{(season|string).zfill(2)}}/{{title}} - {{season_episode}}{% if variant %} - {{ ('[' ~ variant ~ ']') if (variant|string).isdigit() else variant }}{% endif %}{{fileExt}}`
	gotTV, err := RenderJinjaTemplate(tvTpl, map[string]any{
		"title":          "现在就出发",
		"year":           "2023",
		"season":         float64(4),
		"season_episode": "S04E20",
		"variant":        "20260401",
		"fileExt":        ".mp4",
	})
	if err != nil {
		t.Fatalf("复杂剧集 Jinja2 模板渲染失败: %v", err)
	}
	wantTV := "现在就出发 (2023)/Season 04/现在就出发 - S04E20 - [20260401].mp4"
	if gotTV != wantTV {
		t.Fatalf("复杂剧集模板渲染不符:\ngot:  %s\nwant: %s", gotTV, wantTV)
	}
}

func TestRenderJinjaTemplate_SandboxAndSpecialFloats(t *testing.T) {
	for _, bad := range []string{
		`{% include "/etc/passwd" %}`,
		`{% extends "base.html" %}`,
		`{% import "macros.html" as m %}`,
		`{% macro evil() %}x{% endmacro %}`,
		`{% from "x" import y %}`,
		`{{ title.__class__ }}`,
	} {
		if _, err := RenderJinjaTemplate(bad, map[string]any{"title": "demo"}); err == nil {
			t.Fatalf("危险模板必须被沙盒拦截: %s", bad)
		}
	}

	// NaN/Inf 不应触发越界 int64 强转或 panic
	out, err := RenderJinjaTemplate(`{{ a }}|{{ b }}`, map[string]any{
		"a": math.NaN(),
		"b": math.Inf(1),
	})
	if err != nil {
		t.Fatalf("特殊浮点数不应报错: %v", err)
	}
	if !strings.Contains(out, "NaN") || !strings.Contains(out, "+Inf") {
		t.Fatalf("特殊浮点数渲染异常: %q", out)
	}
}
