package metainfo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue43_CustomizationSemanticDedupe 验证问题 1：customization 语言维度语义去重。
// 覆盖 Issue #43 表格全部 4 组用例、顺序无关性、跨轴保护与英文大小写/词边界防误伤。
func TestIssue43_CustomizationSemanticDedupe(t *testing.T) {
	baseMarkers := []string{
		"简体内嵌",
		"繁体内嵌",
		"简繁日内封",
		"简繁内封",
		"简体",
		"繁体",
		"简繁",
		"简日",
		"中字",
	}
	baseIdentifiers := []string{
		`\[GB\] => [简体内嵌]`,
		`\[BIG5\] => [繁体内嵌]`,
		`\[CHT\] => [繁体内嵌]`,
	}

	eng := NewEngine(ParseOptions{
		CustomIdentifiers:    baseIdentifiers,
		CustomizationMarkers: baseMarkers,
	})

	cases := []struct {
		name     string
		filename string
		wantCust string
	}{
		{
			name:     "GB_单一简体内嵌去重冗余简体",
			filename: "[Comicat&Romanticat][Bleach][01][1080P][GB][MP4].mp4",
			wantCust: "简体内嵌",
		},
		{
			name:     "BIG5_单一繁体内嵌去重冗余繁体",
			filename: "[Comicat&Romanticat][Bleach][01][1080P][BIG5][MP4].mp4",
			wantCust: "繁体内嵌",
		},
		{
			name:     "GB_CHT_合法双语并存并去重冗余裸语言",
			filename: "[Comicat&Romanticat][Bleach][01][1080P][GB][CHT][MP4].mp4",
			wantCust: "简体内嵌.繁体内嵌",
		},
		{
			name:     "单独简体保留",
			filename: "[Comicat&Romanticat][Bleach][01][1080P][简体][MP4].mp4",
			wantCust: "简体",
		},
		{
			name:     "简繁日内封覆盖裸简体繁体简繁简日中字",
			filename: "[LoliHouse] Frieren - 01 [1080p][简繁日内封][简体][繁体][中字].mkv",
			wantCust: "简繁日内封",
		},
		{
			name:     "繁体内嵌不误删跨语言轴的裸简体",
			filename: "[TestSub] Anime - 01 [1080p][繁体内嵌][简体].mkv",
			wantCust: "繁体内嵌.简体",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := eng.Parse(context.Background(), tc.filename, "", nil, true)
			if err != nil {
				t.Fatalf("Parse 失败: %v", err)
			}
			if pm.Customization != tc.wantCust {
				t.Fatalf("期望 Customization=%q，实际=%q (ApplyWords=%v)", tc.wantCust, pm.Customization, pm.ApplyWords)
			}
		})
	}

	t.Run("markers顺序反转仍去重冗余裸语言", func(t *testing.T) {
		revMarkers := []string{"中字", "简体", "繁体", "简体内嵌", "繁体内嵌"}
		revEng := NewEngine(ParseOptions{
			CustomIdentifiers:    baseIdentifiers,
			CustomizationMarkers: revMarkers,
		})
		pm, err := revEng.Parse(context.Background(), "[Comicat&Romanticat][Bleach][01][1080P][GB][CHT][MP4].mp4", "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		if pm.Customization != "简体内嵌.繁体内嵌" {
			t.Fatalf("反转顺序时期望 Customization=%q，实际=%q", "简体内嵌.繁体内嵌", pm.Customization)
		}
	})

	t.Run("英文区分大小写与词边界防误伤", func(t *testing.T) {
		// DVD 不得误覆盖 DV，BDRip 不得误覆盖 BD，Atmos 不得误覆盖 AT
		kept, changed := dropCoveredLanguageMarkers([]string{"DVD", "DV", "BDRip", "BD", "Atmos", "AT"})
		if changed || strings.Join(kept, ".") != "DVD.DV.BDRip.BD.Atmos.AT" {
			t.Fatalf("英文非冗余标记不应被误删: kept=%v changed=%v", kept, changed)
		}
		// HDR10 应覆盖 HDR，CHS&CHT 应覆盖 CHS
		kept2, changed2 := dropCoveredLanguageMarkers([]string{"HDR10", "HDR", "CHS&CHT", "CHS"})
		if !changed2 || strings.Join(kept2, ".") != "HDR10.CHS&CHT" {
			t.Fatalf("英文词边界包含应去重: kept=%v changed=%v", kept2, changed2)
		}
	})

	t.Run("matchCustomization与matchCompiledCustomization一致", func(t *testing.T) {
		raw := "[Test][简体内嵌][繁体内嵌][简体][繁体][中字]"
		gotUnc := matchCustomization(raw, baseMarkers)
		gotCmp := matchCompiledCustomization(raw, compileCustomizationMarkers(baseMarkers))
		if gotUnc != "简体内嵌.繁体内嵌" || gotCmp != "简体内嵌.繁体内嵌" {
			t.Fatalf("两入口去重结果不一致: uncompiled=%q compiled=%q", gotUnc, gotCmp)
		}
	})
}

// TestIssue43_CustomizationBracketBoundaryAndUTF8Group 验证问题 2：
// 1. 紧贴 ][ / () / {} / 【】 / <> / 《》 的标记在分组符号边界归一后可被精准识别（含 RE2 与 PCRE lookaround 正则）；
// 2. 不污染 ParsedMedia 的其他字段，且 ReleaseGroupSource 保持原生 UTF-8 中文（无 \u6975 转义）。
func TestIssue43_CustomizationBracketBoundaryAndUTF8Group(t *testing.T) {
	const sample = "[極彩字幕组] Some Anime - 05 [1080p][简繁日内封].mkv"

	markerSets := []struct {
		name    string
		markers []string
		want    string
	}{
		{
			name:    "纯中文标记",
			markers: []string{"简繁日内封"},
			want:    "简繁日内封",
		},
		{
			name:    "RE2空白边界正则紧贴方括号",
			markers: []string{`(?:^|\s)简繁日内封(?:\s|$)`},
			want:    "简繁日内封",
		},
		{
			name:    "PCRE_lookaround空白边界正则紧贴方括号",
			markers: []string{`(?<=^|[\s._-])简繁日内封(?=$|[\s._-])`},
			want:    "简繁日内封",
		},
		{
			name:    "显式匹配方括号的旧配置兼容",
			markers: []string{`\[简繁日内封\]`},
			want:    "[简繁日内封]",
		},
		{
			name:    "负向用例不误匹配",
			markers: []string{`(?<=^|\s)简繁外挂(?=\s|$)`},
			want:    "",
		},
	}

	for _, tc := range markerSets {
		t.Run(tc.name, func(t *testing.T) {
			eng := NewEngine(ParseOptions{
				CustomizationMarkers: tc.markers,
			})
			pm, err := eng.Parse(context.Background(), sample, "", nil, true)
			if err != nil {
				t.Fatalf("Parse 失败: %v", err)
			}
			if pm.Customization != tc.want {
				t.Fatalf("期望 Customization=%q，实际=%q", tc.want, pm.Customization)
			}
			// 验证其它字段不受边界归一影响
			if pm.OrgString != sample {
				t.Fatalf("OrgString 不应被修改: got %q", pm.OrgString)
			}
			if !strings.EqualFold(pm.Title, "Some Anime") {
				t.Fatalf("Title 不应受影响: got %q", pm.Title)
			}
			if pm.SeasonEpisode != "S01E05" || pm.ResourcePix != "1080p" {
				t.Fatalf("季集或分辨率受损: se=%q pix=%q", pm.SeasonEpisode, pm.ResourcePix)
			}
			// 验证 ReleaseGroupSource 为原生 UTF-8 中文且 JSON 序列化无 \u6975 转义
			if pm.ReleaseGroupSource != "極彩字幕组" {
				t.Fatalf("期望 ReleaseGroupSource=%q，实际=%q", "極彩字幕组", pm.ReleaseGroupSource)
			}
			rawJSON, err := json.Marshal(pm)
			if err != nil {
				t.Fatalf("json.Marshal 失败: %v", err)
			}
			jsonStr := string(rawJSON)
			if !strings.Contains(jsonStr, `"release_group_source":"極彩字幕组"`) {
				t.Fatalf("JSON 序列化应输出原生 UTF-8 中文，实际=%s", jsonStr)
			}
			if strings.Contains(jsonStr, `\u6975`) {
				t.Fatalf("JSON 序列化不应包含 \\u6975 转义，实际=%s", jsonStr)
			}
		})
	}

	t.Run("全量分组符号归一覆盖", func(t *testing.T) {
		markers := []string{`(?<=^|\s)简繁日内封(?=\s|$)`}
		eng := NewEngine(ParseOptions{CustomizationMarkers: markers})
		inputs := []string{
			"Show.S01E01.(1080p)(简繁日内封).mkv",
			"Show.S01E01.{1080p}{简繁日内封}.mkv",
			"Show.S01E01.【1080p】【简繁日内封】.mkv",
			"Show.S01E01.<1080p><简繁日内封>.mkv",
			"Show.S01E01.《1080p》《简繁日内封》.mkv",
		}
		for _, in := range inputs {
			pm, err := eng.Parse(context.Background(), in, "", nil, true)
			if err != nil {
				t.Fatalf("Parse(%q) 失败: %v", in, err)
			}
			if pm.Customization != "简繁日内封" {
				t.Fatalf("输入 %q 期望 Customization=%q，实际=%q", in, "简繁日内封", pm.Customization)
			}
		}
	})
}

// TestIssue43_WordRewritePreservesInjectedCodecAndContext 验证问题 3：
// 1. 识别词 `1080p.ADE => 1080p.x265.ADE` 生效后，x265 完整进入 VideoEncode 与 BuildRenameContext["videoCodec"]；
// 2. BuildRenameContext 暴露清洗后的 wordRewrittenName，支持高级模板直接引用；
// 3. 多属性词替换注入（片源/编码/音频/官组）全部准确同步至 RenameContext，且不破坏无词替换路径。
func TestIssue43_WordRewritePreservesInjectedCodecAndContext(t *testing.T) {
	t.Run("1080p.ADE_改写注入x265全链路", func(t *testing.T) {
		eng := NewEngine(ParseOptions{
			CustomIdentifiers: []string{
				`1080p.ADE => 1080p.x265.ADE`,
			},
		})
		pm, err := eng.Parse(context.Background(), "Sousou.no.Frieren.S01E01.2023.1080p.ADE.mkv", "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		if pm.VideoEncode != "x265" {
			t.Fatalf("词替换注入 x265 后期望 pm.VideoEncode=%q，实际=%q (ApplyWords=%v)", "x265", pm.VideoEncode, pm.ApplyWords)
		}
		if pm.ResourcePix != "1080p" || pm.SeasonEpisode != "S01E01" || pm.Year != "2023" {
			t.Fatalf("基础字段解析异常: pix=%q se=%q year=%q", pm.ResourcePix, pm.SeasonEpisode, pm.Year)
		}

		media := &domain.MediaInfo{
			Title: "葬送的芙莉莲",
			Year:  "2023",
			Type:  domain.MediaTypeTV,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")
		if got, _ := ctx["videoCodec"].(string); got != "x265" {
			t.Fatalf("BuildRenameContext videoCodec 期望 %q，实际=%q", "x265", got)
		}
		if got, _ := ctx["videoFormat"].(string); got != "1080p" {
			t.Fatalf("BuildRenameContext videoFormat 期望 %q，实际=%q", "1080p", got)
		}
		wantRewritten := "Sousou.no.Frieren.S01E01.2023.1080p.x265.ADE"
		if got, _ := ctx["wordRewrittenName"].(string); got != wantRewritten {
			t.Fatalf("BuildRenameContext wordRewrittenName 期望 %q，实际=%q", wantRewritten, got)
		}

		// 1) 含 videoCodec 的模板正确保留 x265
		tplWithCodec := "{{title}} ({{year}})/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if videoCodec %}.{{videoCodec}}{% endif %}{{fileExt}}"
		out, err := RenderRenamePath(tplWithCodec, ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath 失败: %v", err)
		}
		wantPath := "葬送的芙莉莲 (2023)/Season 1/葬送的芙莉莲 S01E01 1080p.x265.mkv"
		if out != wantPath {
			t.Fatalf("渲染路径不符:\nwant: %s\ngot:  %s", wantPath, out)
		}

		// 2) 高级模板直接引用 wordRewrittenName（例如提取尾部编码/组标识）
		tplRewritten := "{{title}} ({{year}})/Season {{season}}/{{wordRewrittenName}}{{fileExt}}"
		out2, err := RenderRenamePath(tplRewritten, ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath(wordRewrittenName) 失败: %v", err)
		}
		wantPath2 := "葬送的芙莉莲 (2023)/Season 1/Sousou.no.Frieren.S01E01.2023.1080p.x265.ADE.mkv"
		if out2 != wantPath2 {
			t.Fatalf("wordRewrittenName 模板渲染不符:\nwant: %s\ngot:  %s", wantPath2, out2)
		}
	})

	t.Run("词替换同时注入片源编码音频与官组", func(t *testing.T) {
		eng := NewEngine(ParseOptions{
			CustomIdentifiers: []string{
				`1080p\.ADE => 1080p.WEB-DL.x265.DDP5.1-ADE`,
			},
		})
		pm, err := eng.Parse(context.Background(), "Sousou.no.Frieren.S01E01.2023.1080p.ADE.mkv", "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		ctx := BuildRenameContext(pm, &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023", Type: domain.MediaTypeTV}, ".mkv")
		if ctx["resourceType"] != "WEB-DL" {
			t.Fatalf("resourceType 期望 WEB-DL，实际=%v", ctx["resourceType"])
		}
		if ctx["videoCodec"] != "x265" {
			t.Fatalf("videoCodec 期望 x265，实际=%v", ctx["videoCodec"])
		}
		if ctx["audioCodec"] != "DDP5.1" && ctx["audioCodec"] != "DDP 5.1" {
			t.Fatalf("audioCodec 期望含 DDP5.1，实际=%v", ctx["audioCodec"])
		}
		if ctx["releaseGroup"] != "ADE" {
			t.Fatalf("releaseGroup 期望 ADE，实际=%v", ctx["releaseGroup"])
		}
	})

	t.Run("上游传入缺字段ParsedMedia时BuildRenameContext兜底补齐且不覆写已有值", func(t *testing.T) {
		stalePM := &domain.ParsedMedia{
			IsFile:      true,
			OrgString:   "/downloads/Sousou.no.Frieren.S01E01.2023.1080p.ADE.mkv",
			Title:       "Sousou no Frieren",
			ResourcePix: "1080p",
			ApplyWords:  []string{`1080p\.ADE => 1080p.WEB-DL.x265.DDP5.1-ADE`},
		}
		ctx := BuildRenameContext(stalePM, &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023"}, ".mkv")
		if ctx["videoCodec"] != "x265" || ctx["resourceType"] != "WEB-DL" || ctx["releaseGroup"] != "ADE" {
			t.Fatalf("BuildRenameContext 词替换补齐失败: videoCodec=%v resourceType=%v releaseGroup=%v",
				ctx["videoCodec"], ctx["resourceType"], ctx["releaseGroup"])
		}
		if ctx["wordRewrittenName"] != "Sousou.no.Frieren.S01E01.2023.1080p.WEB-DL.x265.DDP5.1-ADE" {
			t.Fatalf("带路径输入应剥离目录与扩展名: got %v", ctx["wordRewrittenName"])
		}

		// 若 pm.VideoEncode 已有值（如 MediaInfo 实测值），绝不覆写
		stalePM.VideoEncode = "AV1"
		ctx2 := BuildRenameContext(stalePM, &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023"}, ".mkv")
		if ctx2["videoCodec"] != "AV1" {
			t.Fatalf("不应覆写已有 VideoEncode: got %v", ctx2["videoCodec"])
		}
	})

	t.Run("无词替换时wordRewrittenName等于清洗后原名", func(t *testing.T) {
		pm := ParsePath("/media/Sousou.no.Frieren.S01E01.2023.1080p.ADE.mkv")
		ctx := BuildRenameContext(pm, &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023"}, ".mkv")
		if ctx["wordRewrittenName"] != "Sousou.no.Frieren.S01E01.2023.1080p.ADE" {
			t.Fatalf("无词替换时 wordRewrittenName 期望清洗后原名，实际=%v", ctx["wordRewrittenName"])
		}
		if ctx["org_string"] != pm.OrgString {
			t.Fatalf("BuildRenameContext 必须透传 org_string，期望=%q 实际=%v", pm.OrgString, ctx["org_string"])
		}
	})

	t.Run("BuildRenameContext与ApplyTransferRenameHook透传org_string", func(t *testing.T) {
		pm := &domain.ParsedMedia{
			OrgString: "Dune.Part.Two.2024.2160p.BluRay.REMUX.TrueHD.7.1.x265-ADE.mkv",
			Title:     "Dune Part Two",
			Year:      "2024",
		}
		ctx := BuildRenameContext(pm, &domain.MediaInfo{Title: "沙丘2", Year: "2024"}, ".mkv")
		if got, ok := ctx["org_string"].(string); !ok || got != pm.OrgString {
			t.Fatalf("BuildRenameContext org_string 不匹配: ok=%v got=%q want=%q", ok, got, pm.OrgString)
		}

		// 空 OrgString 时也应保持 string 类型空值
		emptyCtx := BuildRenameContext(&domain.ParsedMedia{Title: "Test"}, nil, ".mkv")
		if got, ok := emptyCtx["org_string"].(string); !ok || got != "" {
			t.Fatalf("空 OrgString 应返回空字符串，实际: ok=%v got=%q", ok, got)
		}

		var captured domain.TransferRenameHookInput
		invoker := stubTransferRenameInvoker{fn: func(in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
			captured = in
			return domain.TransferRenameHookResult{Updated: false}
		}}
		_ = ApplyTransferRenameHook(t.Context(), invoker, "{{title}} ({{year}}){{fileExt}}", ctx, &domain.MediaInfo{Title: "沙丘2"}, "沙丘2 (2024).mkv", "")
		if got, ok := captured.RenameDict["org_string"].(string); !ok || got != pm.OrgString {
			t.Fatalf("transfer.rename Hook 入参 rename_dict 缺失 org_string: ok=%v got=%q want=%q", ok, got, pm.OrgString)
		}
	})

	t.Run("org_string单段模板安全清洗且不破坏Hook原始入参", func(t *testing.T) {
		pm := &domain.ParsedMedia{
			OrgString: "Anime/2024/Season 01/Frieren.S01E01.1080p.mkv",
			Title:     "葬送的芙莉莲",
			Year:      "2023",
		}
		ctx := BuildRenameContext(pm, &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023"}, ".mkv")
		rendered, err := RenderRenamePath("{{ org_string }}", ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath({{ org_string }}) 失败: %v", err)
		}
		if strings.Contains(rendered, "/") || strings.Contains(rendered, `\`) {
			t.Fatalf("org_string 作为模板单段变量必须清洗斜杠，防止拆分成子目录，实际=%q", rendered)
		}

		// 验证 ApplyTransferRenameHook 仍收到未经模板清洗的原始 org_string
		var hookOrg string
		invoker := stubTransferRenameInvoker{fn: func(in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
			hookOrg, _ = in.RenameDict["org_string"].(string)
			return domain.TransferRenameHookResult{Updated: false}
		}}
		_ = ApplyTransferRenameHook(t.Context(), invoker, "{{title}}{{fileExt}}", ctx, &domain.MediaInfo{Title: "葬送的芙莉莲"}, rendered, "")
		if hookOrg != pm.OrgString {
			t.Fatalf("ApplyTransferRenameHook 应保留原始 org_string=%q，实际=%q", pm.OrgString, hookOrg)
		}
	})
}

type stubTransferRenameInvoker struct {
	fn func(in domain.TransferRenameHookInput) domain.TransferRenameHookResult
}

func (s stubTransferRenameInvoker) InvokeTransferRename(_ context.Context, in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
	return s.fn(in)
}
