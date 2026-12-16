package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestSmartRenameEngine_DefaultRulesFieldSeparatorsAndLookaround(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	rules, err := CompileConfig(cfg)
	if err != nil {
		t.Fatalf("编译默认配置失败: %v", err)
	}

	tpl := "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}} {{edition}} {{effect}} {{videoCodec}} {{audioCodec}}{% if customization %} [{{customization}}]{% endif %}{{fileExt}}"
	renameDict := map[string]any{
		"title":         "沙丘2",
		"year":          "2024",
		"videoFormat":   "2160p",
		"edition":       "BluRay REMUX",
		"effect":        "HDR DV",
		"videoCodec":    "H265",
		"audioCodec":    "TrueHD Atmos 7.1",
		"customization": "简繁内封.特效",
		"fileExt":       ".mkv",
	}
	baseRender, err := RenderRenameTemplate(tpl, renameDict)
	if err != nil {
		t.Fatalf("初始模板渲染失败: %v", err)
	}

	trace := rules.Apply(pluginsdk.TransferRenameRequest{
		TemplateString: tpl,
		RenameDict:     renameDict,
		RenderStr:      baseRender,
		Category:       "欧美电影",
		TMDBID:         693134,
	})
	if !trace.Updated {
		t.Fatalf("期望默认 SmartRename 规则生效，实际未更新: %+v", trace)
	}
	// 字段级分隔符：BluRay REMUX -> BluRay.REMUX -> 正则替换为 REMUX
	if !strings.Contains(trace.FinalStr, "REMUX") || strings.Contains(trace.FinalStr, "BluRay.REMUX") {
		t.Fatalf("BluRay.REMUX 未按预期替换为 REMUX: %s", trace.FinalStr)
	}
	// HDR DV -> HDR.DV -> DoVi.HDR
	if !strings.Contains(trace.FinalStr, "DoVi.HDR") {
		t.Fatalf("HDR.DV 未按预期替换为 DoVi.HDR: %s", trace.FinalStr)
	}
	// H265 -> x265
	if !strings.Contains(trace.FinalStr, "x265") {
		t.Fatalf("H265 未按预期替换为 x265: %s", trace.FinalStr)
	}
	// TrueHD Atmos 7.1 -> TrueHD.Atmos.7.1 -> 移除 .Atmos -> TrueHD.7.1
	if !strings.Contains(trace.FinalStr, "TrueHD.7.1") || strings.Contains(trace.FinalStr, "Atmos") {
		t.Fatalf("Atmos 移除规则未生效: %s", trace.FinalStr)
	}
	// customization 默认分隔符 @
	if !strings.Contains(trace.FinalStr, "[简繁内封@特效]") {
		t.Fatalf("customization 分隔符未切换为 @: %s", trace.FinalStr)
	}
}

func TestSmartRenameEngine_TemplateGroupsPriorityAndChaining(t *testing.T) {
	cfg := Config{
		Enabled:         true,
		Separator:       "",
		CustomSeparator: "@",
		WordReplacements: `(?i)(?<=[\W_])NF(?=[\W_]) => Netflix
(?i)(?<=[\W_])AMZN(?=[\W_]) => Amazon`,
		TemplateGroups: `# 注释行
日番:{{title}} ({{year}})/S{{season}}/{{title}} - {{season_episode}} [{{videoFormat}}]{{fileExt}}
220542:{{title}} [TMDB-{{tmdbid}}]/{{title}} {{season_episode}}{{fileExt}}`,
	}
	rules, err := CompileConfig(cfg)
	if err != nil {
		t.Fatalf("编译模板组失败: %v", err)
	}

	// 1. 仅命中二级分类模板
	trCat := rules.Apply(pluginsdk.TransferRenameRequest{
		TemplateString: "{{title}}/{{title}}{{fileExt}}",
		RenameDict: map[string]any{
			"title":          "葬送的芙莉莲",
			"year":           "2023",
			"season":         1,
			"season_episode": "S01E01",
			"videoFormat":    "1080p",
			"fileExt":        ".mkv",
		},
		RenderStr: "葬送的芙莉莲/葬送的芙莉莲.mkv",
		Category:  "日番",
		TMDBID:    209867,
	})
	if !trCat.Updated || trCat.TemplateMatchedBy != "category:日番" || trCat.FinalStr != "葬送的芙莉莲 (2023)/S1/葬送的芙莉莲 - S01E01 [1080p].mkv" {
		t.Fatalf("二级分类模板命中异常: %+v", trCat)
	}

	// 2. 同时命中二级分类与 TMDB ID 时，TMDB ID 优先级更高
	trTMDB := rules.Apply(pluginsdk.TransferRenameRequest{
		TemplateString: "{{title}}/{{title}}{{fileExt}}",
		RenameDict: map[string]any{
			"title":          "药屋少女的呢喃",
			"tmdbid":         "220542",
			"season_episode": "S02E05",
			"fileExt":        ".mkv",
		},
		RenderStr: "药屋少女的呢喃/药屋少女的呢喃.mkv",
		Category:  "日番",
		TMDBID:    220542,
	})
	if !trTMDB.Updated || trTMDB.TemplateMatchedBy != "tmdbid:220542" || trTMDB.FinalStr != "药屋少女的呢喃 [TMDB-220542]/药屋少女的呢喃 S02E05.mkv" {
		t.Fatalf("TMDB ID 模板覆盖优先级异常: %+v", trTMDB)
	}

	// 3. 链式叠加：不改字段且不换模板时，沿用上游 UpdatedStr 并仅应用词替换
	trChain := rules.Apply(pluginsdk.TransferRenameRequest{
		TemplateString: "{{title}}/{{title}}{{fileExt}}",
		RenameDict:     map[string]any{"title": "三体", "fileExt": ".mkv"},
		RenderStr:      "三体/三体.mkv",
		Updated:        true,
		UpdatedStr:     "三体 (2024)/三体 - S01E01 NF WEB-DL.mkv",
		Source:         "UpstreamPlugin",
		Category:       "国产剧",
	})
	if !trChain.Updated || trChain.FinalStr != "三体 (2024)/三体 - S01E01 Netflix WEB-DL.mkv" {
		t.Fatalf("链式叠加词替换异常: %+v", trChain)
	}
}

func TestSmartRenamePlugin_ValidationSandboxAndActions(t *testing.T) {
	ctx := context.Background()
	p := NewPlugin()
	if _, err := p.Init(ctx, nil, pluginsdk.InitRequest{PluginID: "SmartRename"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	// 禁用态 OnTransferRename 直接透传不改写
	disabledRes, err := p.OnTransferRename(ctx, pluginsdk.TransferRenameRequest{
		RenderStr: "Test/Test.H265.mkv",
	})
	if err != nil || disabledRes.Updated {
		t.Fatalf("禁用态不应改写: %+v err=%v", disabledRes, err)
	}

	// 校验非法正则与危险模板标签（{% include %}）
	badRegex := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Method: http.MethodPost,
		Action: "/config",
		Body:   []byte(`{"enabled":true,"word_replacements":"[unclosed => X"}`),
	})
	var badResp pluginsdk.APIResponse
	_ = json.Unmarshal(badRegex.Body, &badResp)
	if badResp.Success {
		t.Fatalf("非法正则必须被拒绝: %s", string(badRegex.Body))
	}

	badTpl := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Method: http.MethodPost,
		Action: "/config",
		Body:   []byte(`{"enabled":true,"template_groups":"电影:{% include \"/etc/passwd\" %}"}`),
	})
	_ = json.Unmarshal(badTpl.Body, &badResp)
	if badResp.Success {
		t.Fatalf("危险 include 模板标签必须被沙盒拦截: %s", string(badTpl.Body))
	}

	// 沙盒试跑接口 /simulate
	simRes := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Method: http.MethodPost,
		Action: "/simulate",
		Body: []byte(`{
			"category":"欧美电影",
			"tmdb_id":693134,
			"rename_dict":{"title":"沙丘2","year":"2024","videoFormat":"2160p","edition":"BluRay REMUX","effect":"HDR DV","videoCodec":"H265","audioCodec":"TrueHD Atmos 7.1","fileExt":".mkv"}
		}`),
	})
	var simEnv struct {
		Success bool       `json:"success"`
		Data    ApplyTrace `json:"data"`
	}
	if err := json.Unmarshal(simRes.Body, &simEnv); err != nil || !simEnv.Success || !simEnv.Data.Updated {
		t.Fatalf("沙盒试跑失败: err=%v body=%s", err, string(simRes.Body))
	}
	if !strings.Contains(simEnv.Data.FinalStr, "DoVi.HDR") || !strings.Contains(simEnv.Data.FinalStr, "x265") {
		t.Fatalf("沙盒输出未命中替换规则: %+v", simEnv.Data)
	}

	// 保存启用配置并触发一次真实 Hook，确认 /overview 统计与历史递增
	saveRes := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Method: http.MethodPost,
		Action: "/config",
		Body:   []byte(`{"enabled":true,"separator":".","separator_types":["edition","effect","videoCodec"],"custom_separator":"@","word_replacements":"(?i)(?<=[\\W_])H265(?=[\\W_]) => x265"}`),
	})
	_ = json.Unmarshal(saveRes.Body, &badResp)
	if !badResp.Success {
		t.Fatalf("保存合法配置失败: %s", string(saveRes.Body))
	}
	hookRes, err := p.OnTransferRename(ctx, pluginsdk.TransferRenameRequest{
		TemplateString: "{{title}} ({{year}})/{{title}} - {{videoCodec}}{{fileExt}}",
		RenameDict:     map[string]any{"title": "奥本海默", "year": "2023", "videoCodec": "H265", "fileExt": ".mkv"},
		RenderStr:      "奥本海默 (2023)/奥本海默 - H265.mkv",
		Category:       "欧美电影",
		TMDBID:         872585,
	})
	if err != nil || !hookRes.Updated || hookRes.UpdatedStr != "奥本海默 (2023)/奥本海默 - x265.mkv" {
		t.Fatalf("启用态 OnTransferRename 异常: %+v err=%v", hookRes, err)
	}
	ovRes := p.HandleAction(ctx, &pluginsdk.ActionRequest{Method: http.MethodGet, Action: "/overview"})
	if !strings.Contains(string(ovRes.Body), "奥本海默 (2023)/奥本海默 - x265.mkv") {
		t.Fatalf("overview 缺少命中历史记录: %s", string(ovRes.Body))
	}
}
