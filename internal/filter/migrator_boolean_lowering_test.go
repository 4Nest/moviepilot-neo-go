package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func assertMigratedProfilesValidAndSafe(t *testing.T, profiles []domain.StructuredFilterProfile) {
	t.Helper()
	if err := ValidateStructuredFilterProfiles(profiles); err != nil {
		t.Fatalf("迁移产出的规则组未通过 ValidateStructuredFilterProfiles: %v", err)
	}
	for _, p := range profiles {
		for _, pat := range p.L1.ExcludePatterns {
			if HasReDoSRisk(pat) {
				t.Fatalf("规则组 %q L1 ExcludePattern 触发 ReDoS 风险: %q", p.Name, pat)
			}
			if _, err := CompileSafeRegex(pat); err != nil {
				t.Fatalf("规则组 %q L1 ExcludePattern 编译失败 %q: %v", p.Name, pat, err)
			}
		}
		for _, pat := range p.L1.IncludePatterns {
			if HasReDoSRisk(pat) {
				t.Fatalf("规则组 %q L1 IncludePattern 触发 ReDoS 风险: %q", p.Name, pat)
			}
			if _, err := CompileSafeRegex(pat); err != nil {
				t.Fatalf("规则组 %q L1 IncludePattern 编译失败 %q: %v", p.Name, pat, err)
			}
		}
		for idx, tier := range p.L2Tiers {
			if tier.MatchRegex == "" {
				continue
			}
			if HasReDoSRisk(tier.MatchRegex) {
				t.Fatalf("规则组 %q L2[%d] MatchRegex 触发 ReDoS 风险: %q", p.Name, idx, tier.MatchRegex)
			}
			if _, err := CompileSafeRegex(tier.MatchRegex); err != nil {
				t.Fatalf("规则组 %q L2[%d] MatchRegex 编译失败 %q: %v", p.Name, idx, tier.MatchRegex, err)
			}
		}
	}
}

// 1. 媒体范围（MediaType / Category）无损透传并参与 EvaluateForMedia 自动路由
func TestMigratorPreservesMediaTypeAndCategoryScope(t *testing.T) {
	ctx := context.Background()
	profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{
		{
			Name:       "剧集外语规则组",
			RuleString: "1080P & WEB-DL",
			MediaType:  "电视剧",
			Category:   "欧美剧,日韩剧",
		},
		{
			Name:       "电影高画质规则组",
			RuleString: "4K & REMUX",
			MediaType:  "电影",
			Category:   "外语电影",
		},
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("预期无告警，实际: %v", warnings)
	}
	if len(profiles) != 2 {
		t.Fatalf("预期 2 条规则组，实际 %d", len(profiles))
	}
	assertMigratedProfilesValidAndSafe(t, profiles)

	if profiles[0].MediaType != "电视剧" || profiles[0].Category != "欧美剧,日韩剧" {
		t.Fatalf("剧集规则组媒体范围未透传: MediaType=%q Category=%q", profiles[0].MediaType, profiles[0].Category)
	}
	if profiles[1].MediaType != "电影" || profiles[1].Category != "外语电影" {
		t.Fatalf("电影规则组媒体范围未透传: MediaType=%q Category=%q", profiles[1].MediaType, profiles[1].Category)
	}

	eng := NewEngine(profiles)
	// 路由至「剧集外语规则组」：放行 1080p WEB-DL，拒绝 2160p REMUX
	decTVPass, err := eng.EvaluateForMedia(ctx, "",
		domain.FilterMediaContext{MediaType: domain.MediaTypeTV, Category: "欧美剧"},
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Demo.Show.S01E01.2026.1080p.WEB-DL.H265-GRP", Seeders: 10},
	)
	if err != nil || !decTVPass.Passed {
		t.Fatalf("按电视剧/欧美剧路由应放行 1080p WEB-DL: err=%v dec=%+v", err, decTVPass)
	}
	decTVReject, err := eng.EvaluateForMedia(ctx, "",
		domain.FilterMediaContext{MediaType: domain.MediaTypeTV, Category: "日韩剧"},
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Demo.Show.S01E01.2026.2160p.UHD.BluRay.REMUX-GRP", Seeders: 10},
	)
	if err != nil || decTVReject.Passed {
		t.Fatalf("按电视剧/日韩剧路由应命中 1080P & WEB-DL 并拒绝 4K REMUX: err=%v dec=%+v", err, decTVReject)
	}
}

// 2. 否定特征映射补全（!AV1 / !H264 / !H265 / !HDR / !DOLBY / !CNSUB / !CNVOI）
func TestMigratorNegatedFeaturesLoweredToL1Gates(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name        string
		rule        string
		rejectMedia *domain.ParsedMedia
		rejectTor   *domain.TorrentInfo
		passMedia   *domain.ParsedMedia
		passTor     *domain.TorrentInfo
	}{
		{
			name:        "BlockAV1",
			rule:        "!AV1 & 1080P",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "AV1"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.WEB-DL.AV1-GRP", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "H265"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.WEB-DL.H265-GRP", Seeders: 10},
		},
		{
			name:        "BlockH264",
			rule:        "!H264 & 1080P",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "x264"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x264-GRP", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "x265"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x265-GRP", Seeders: 10},
		},
		{
			name:        "BlockH265",
			rule:        "!H265 & 1080P",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "HEVC"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.WEB-DL.HEVC-GRP", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "H264"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.WEB-DL.H.264-GRP", Seeders: 10},
		},
		{
			name:        "BlockHDR",
			rule:        "!HDR & 4K",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", DynamicRange: "HDR10"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.2160p.WEB-DL.HDR10.H265-GRP", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", DynamicRange: "SDR"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.2160p.WEB-DL.SDR.H265-GRP", Seeders: 10},
		},
		{
			name:        "BlockDolby",
			rule:        "!DOLBY & 4K",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", DynamicRange: "DoVi"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.2160p.WEB-DL.DV.HDR.H265-GRP", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", DynamicRange: "HDR10"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.2160p.WEB-DL.HDR10.H265-GRP", Seeders: 10},
		},
		{
			name:        "BlockCNSub",
			rule:        "!CNSUB & 1080P",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x264-GRP", Description: "简繁中字", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x264-ENGRP", Description: "无中字纯原声", Seeders: 10},
		},
		{
			name:        "BlockCNVoi",
			rule:        "!CNVOI & 1080P",
			rejectMedia: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			rejectTor:   &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x264-GRP", Description: "国语配音", Seeders: 10},
			passMedia:   &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			passTor:     &domain.TorrentInfo{Title: "Sample.Movie.2026.1080p.BluRay.x264-ENGRP", Description: "原声英音", Seeders: 10},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{{Name: tc.name, RuleString: tc.rule}}, nil)
			if len(warnings) != 0 {
				t.Fatalf("规则 %q 迁移出现意外告警: %v", tc.rule, warnings)
			}
			assertMigratedProfilesValidAndSafe(t, profiles)

			eng := NewEngine(profiles)
			decRej, err := eng.Evaluate(ctx, tc.name, tc.rejectMedia, tc.rejectTor)
			if err != nil {
				t.Fatalf("Evaluate 反例报错: %v", err)
			}
			if decRej.Passed {
				t.Fatalf("规则 %q 应拒绝反例 %q，但被放行: %+v", tc.rule, tc.rejectTor.Title, decRej)
			}

			decPass, err := eng.Evaluate(ctx, tc.name, tc.passMedia, tc.passTor)
			if err != nil {
				t.Fatalf("Evaluate 正例报错: %v", err)
			}
			if !decPass.Passed {
				t.Fatalf("规则 %q 应放行正例 %q，但被拒绝: %s", tc.rule, tc.passTor.Title, decPass.RejectReason)
			}
		})
	}
}

// 3. 复合 OR（含 exprAnd 子式）无损 DNF 展开为有序多档 L2QualityTier，并防组合爆炸
func TestMigratorCompoundOrWithAndExpandsLosslessly(t *testing.T) {
	ctx := context.Background()
	profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{
		{
			Name:       "复合OR分档",
			RuleString: "(4K & REMUX) | (1080P & BLURAY)",
		},
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("预期无告警，实际: %v", warnings)
	}
	assertMigratedProfilesValidAndSafe(t, profiles)
	if len(profiles[0].L2Tiers) != 2 {
		t.Fatalf("预期展开为 2 个有序 L2 档位，实际 %d: %+v", len(profiles[0].L2Tiers), profiles[0].L2Tiers)
	}

	eng := NewEngine(profiles)

	// 正例 1：命中第 1 档 4K & REMUX
	d4kRemux, err := eng.Evaluate(ctx, "复合OR分档",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.HEVC-GRP", Seeders: 10},
	)
	if err != nil || !d4kRemux.Passed || d4kRemux.TierIndex != 0 {
		t.Fatalf("4K REMUX 应命中 Tier 0: err=%v dec=%+v", err, d4kRemux)
	}

	// 正例 2：命中第 2 档 1080P & BLURAY
	d1080BD, err := eng.Evaluate(ctx, "复合OR分档",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.x264-GRP", Seeders: 10},
	)
	if err != nil || !d1080BD.Passed || d1080BD.TierIndex != 1 {
		t.Fatalf("1080p BluRay 应命中 Tier 1: err=%v dec=%+v", err, d1080BD)
	}

	// 反例 1：720p HDTV 必须拒绝（不再产出空 L2 档位全放行）
	d720, err := eng.Evaluate(ctx, "复合OR分档",
		&domain.ParsedMedia{ResourcePix: "720p", ResourceType: "HDTV"},
		&domain.TorrentInfo{Title: "Sample.2026.720p.HDTV.x264-GRP", Seeders: 10},
	)
	if err != nil || d720.Passed {
		t.Fatalf("720p HDTV 必须被拒绝: err=%v dec=%+v", err, d720)
	}

	// 反例 2：4K WEB-DL 不满足任一分支，必须拒绝
	d4kWeb, err := eng.Evaluate(ctx, "复合OR分档",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL.H265-GRP", Seeders: 10},
	)
	if err != nil || d4kWeb.Passed {
		t.Fatalf("4K WEB-DL 不满足任一复合分支，必须被拒绝: err=%v dec=%+v", err, d4kWeb)
	}

	// 反例 3：1080p REMUX 不满足 4K&REMUX 也不满足 1080P&BLURAY，必须拒绝
	d1080Remux, err := eng.Evaluate(ctx, "复合OR分档",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.REMUX.AVC-GRP", Seeders: 10},
	)
	if err != nil || d1080Remux.Passed {
		t.Fatalf("1080p REMUX 必须被拒绝: err=%v dec=%+v", err, d1080Remux)
	}

	// 组合爆炸上限守卫：6 个两项跨维 OR 相乘（2^6 = 64 > maxDNFBranchesPerLevel=32）应安全截断并产出告警
	explosiveRule := "(4K | REMUX) & (1080P | BLURAY) & (720P | WEBDL) & (H265 | HDR) & (H264 | DOLBY) & (AV1 | SDR)"
	expProfiles, expWarns := MigrateLegacyGroups([]LegacyRuleGroup{{Name: "防爆炸规则", RuleString: explosiveRule}}, nil)
	assertMigratedProfilesValidAndSafe(t, expProfiles)
	if len(expProfiles[0].L2Tiers) > maxDNFBranchesPerLevel {
		t.Fatalf("DNF 分支数超出安全上限 %d: got %d", maxDNFBranchesPerLevel, len(expProfiles[0].L2Tiers))
	}
	if len(expWarns) == 0 || !strings.Contains(strings.Join(expWarns, ";"), "超过分支上限") {
		t.Fatalf("组合爆炸截断应产生明确告警，实际 warnings=%v", expWarns)
	}
}

// 4. 跨维度 OR（如 4K | REMUX）无损拆分为多档；同维度 OR（如 4K | 1080P）保持紧凑单档
func TestMigratorCrossDimensionOrAndSameDimensionMerge(t *testing.T) {
	ctx := context.Background()
	profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{
		{Name: "跨维OR", RuleString: "4K | REMUX"},
		{Name: "同维OR", RuleString: "4K | 1080P"},
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("预期无告警，实际: %v", warnings)
	}
	assertMigratedProfilesValidAndSafe(t, profiles)

	if len(profiles[0].L2Tiers) != 2 {
		t.Fatalf("跨维 OR 应拆分为 2 档，实际 %d: %+v", len(profiles[0].L2Tiers), profiles[0].L2Tiers)
	}
	if len(profiles[1].L2Tiers) != 1 || len(profiles[1].L2Tiers[0].Resolutions) != 2 {
		t.Fatalf("同维 OR 应合并为单档双分辨率，实际: %+v", profiles[1].L2Tiers)
	}

	eng := NewEngine(profiles)

	// 跨维 OR 正例 1：2160p WEB-DL（仅命中 4K）放行
	d4kWeb, err := eng.Evaluate(ctx, "跨维OR",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL.x265-GRP", Seeders: 10},
	)
	if err != nil || !d4kWeb.Passed {
		t.Fatalf("4K | REMUX 应放行 2160p WEB-DL: err=%v dec=%+v", err, d4kWeb)
	}

	// 跨维 OR 正例 2：1080p REMUX（仅命中 REMUX）放行
	d1080Remux, err := eng.Evaluate(ctx, "跨维OR",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.REMUX.AVC-GRP", Seeders: 10},
	)
	if err != nil || !d1080Remux.Passed {
		t.Fatalf("4K | REMUX 应放行 1080p REMUX: err=%v dec=%+v", err, d1080Remux)
	}

	// 跨维 OR 反例：1080p WEB-DL（均不命中）拒绝
	d1080Web, err := eng.Evaluate(ctx, "跨维OR",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.WEB-DL.x265-GRP", Seeders: 10},
	)
	if err != nil || d1080Web.Passed {
		t.Fatalf("4K | REMUX 应拒绝 1080p WEB-DL: err=%v dec=%+v", err, d1080Web)
	}
}

// 5. OR 组内硬门槛词（1080P & (CNSUB | CNVOI)）不丢失，满足中字或国语之一才放行
func TestMigratorOrGroupHardGatesPreserved(t *testing.T) {
	ctx := context.Background()
	profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{
		{Name: "中字或国语", RuleString: "1080P & (CNSUB | CNVOI)"},
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("预期无告警，实际: %v", warnings)
	}
	assertMigratedProfilesValidAndSafe(t, profiles)

	// 不得错误提升为同时必含中字和国语
	if profiles[0].L1.RequireChineseSub || profiles[0].L1.RequireMandarin {
		t.Fatalf("OR 组内硬门槛词不得错误提升为 L1 同时必含: %+v", profiles[0].L1)
	}

	eng := NewEngine(profiles)

	// 反例 1：无中字无国语的 1080p 必须拒绝
	dRaw, err := eng.Evaluate(ctx, "中字或国语",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.x264-ENGRP", Seeders: 10},
	)
	if err != nil || dRaw.Passed {
		t.Fatalf("无中字无国语的 1080p 必须被拒绝: err=%v dec=%+v", err, dRaw)
	}

	// 反例 2：明确声明无中字且无国语的 1080p 必须拒绝
	dNoSub, err := eng.Evaluate(ctx, "中字或国语",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.x264-ENGRP", Description: "无中字 原盘直出", Seeders: 10},
	)
	if err != nil || dNoSub.Passed {
		t.Fatalf("明确声明无中字且无国语的 1080p 必须被拒绝: err=%v dec=%+v", err, dNoSub)
	}

	// 正例 1：含中字的 1080p 放行
	dSub, err := eng.Evaluate(ctx, "中字或国语",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", SubtitleTags: []string{"中字"}},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.x264-GRP", Description: "简繁中字", Seeders: 10},
	)
	if err != nil || !dSub.Passed {
		t.Fatalf("含中字的 1080p 应放行: err=%v dec=%+v", err, dSub)
	}

	// 正例 2：含国语配音（无中字）的 1080p 放行
	dVoi, err := eng.Evaluate(ctx, "中字或国语",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", AudioTags: []string{"国语"}},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.BluRay.x264-GRP", Description: "国语配音", Seeders: 10},
	)
	if err != nil || !dVoi.Passed {
		t.Fatalf("含国语配音的 1080p 应放行: err=%v dec=%+v", err, dVoi)
	}

	// 反例 3：720p 即使含中字也必须因分辨率不匹配被拒
	d720Sub, err := eng.Evaluate(ctx, "中字或国语",
		&domain.ParsedMedia{ResourcePix: "720p", ResourceType: "BluRay"},
		&domain.TorrentInfo{Title: "Sample.2026.720p.BluRay.x264-GRP", Description: "简繁中字", Seeders: 10},
	)
	if err != nil || d720Sub.Passed {
		t.Fatalf("720p 含中字应因分辨率不符被拒绝: err=%v dec=%+v", err, d720Sub)
	}
}

// 6. 取反 AND（!(A & B)）无损表达：拒绝同时命中项，保留仅命中单项的合法种子
func TestMigratorNegatedAndConjunctionPreserved(t *testing.T) {
	ctx := context.Background()
	store := &memConfigStore{
		data: map[string]any{
			ConfigKeyCustomFilterRules: []LegacyCustomRule{},
			ConfigKeyUserFilterRuleGroups: []LegacyRuleGroup{
				{Name: "全局取反AND", RuleString: "4K & !(REMUX & DVP5)"},
				{Name: "局部取反AND", RuleString: "4K & !(REMUX & DVP5) > 1080P"},
			},
		},
	}

	rep, err := MigrateFromStore(ctx, store)
	if err != nil {
		t.Fatalf("MigrateFromStore 失败: %v", err)
	}
	if rep.AlreadyMigrated || len(rep.Profiles) != 2 || len(rep.Warnings) != 0 {
		t.Fatalf("迁移报告异常: %+v", rep)
	}
	assertMigratedProfilesValidAndSafe(t, rep.Profiles)

	eng := NewEngine(rep.Profiles)

	// 全局取反 AND 反例 1：同时命中 REMUX 与 DVP5 的 2160p 必须被拒绝
	dBoth, err := eng.Evaluate(ctx, "全局取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.DV5-GRP", Seeders: 10},
	)
	if err != nil || dBoth.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) 必须拒绝 2160p REMUX DV5: err=%v dec=%+v", err, dBoth)
	}

	// 全局取反 AND 反例 2：跨行标题/副标题分别出现 REMUX 与 DVP5 也必须拒绝
	dMultiline, err := eng.Evaluate(ctx, "全局取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{
			Title:       "Sample.2026.2160p.UHD.BluRay.REMUX-GRP",
			Description: "第一行简介\n第二行注明 DVP5 音轨封装",
			Seeders:     10,
		},
	)
	if err != nil || dMultiline.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) 必须拒绝跨行组合命中 REMUX 与 DVP5 的种子: err=%v dec=%+v", err, dMultiline)
	}

	// 全局取反 AND 正例 1：2160p WEB-DL DVP5（非 REMUX）放行
	dWebDVP5, err := eng.Evaluate(ctx, "全局取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL.DV5.H265-GRP", Seeders: 10},
	)
	if err != nil || !dWebDVP5.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) 应放行 2160p WEB-DL DVP5: err=%v dec=%+v", err, dWebDVP5)
	}

	// 全局取反 AND 正例 2：2160p REMUX HDR（非 DVP5）放行
	dRemuxHDR, err := eng.Evaluate(ctx, "全局取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.HDR10-GRP", Seeders: 10},
	)
	if err != nil || !dRemuxHDR.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) 应放行 2160p REMUX HDR10: err=%v dec=%+v", err, dRemuxHDR)
	}

	// 全局取反 AND 反例 3：1080p 不满足 4K 拒绝
	d1080, err := eng.Evaluate(ctx, "全局取反AND",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.WEB-DL.H265-GRP", Seeders: 10},
	)
	if err != nil || d1080.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) 应拒绝 1080p: err=%v dec=%+v", err, d1080)
	}

	// 多层级局部取反 AND：4K & !(REMUX & DVP5) > 1080P
	// 2160p REMUX DV5 不命中 Tier 0 且非 1080p，必须被拒绝；2160p REMUX HDR 命中 Tier 0；1080p 命中 Tier 1
	dLocalRej, err := eng.Evaluate(ctx, "局部取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.DV5-GRP", Seeders: 10},
	)
	if err != nil || dLocalRej.Passed {
		t.Fatalf("4K & !(REMUX & DVP5) > 1080P 应拒绝 2160p REMUX DV5: err=%v dec=%+v", err, dLocalRej)
	}
	dLocalT0, err := eng.Evaluate(ctx, "局部取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.HDR10-GRP", Seeders: 10},
	)
	if err != nil || !dLocalT0.Passed || dLocalT0.TierIndex != 0 {
		t.Fatalf("4K & !(REMUX & DVP5) > 1080P 应令 2160p REMUX HDR 命中 Tier 0: err=%v dec=%+v", err, dLocalT0)
	}
	dLocalT1, err := eng.Evaluate(ctx, "局部取反AND",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.WEB-DL.H265-GRP", Seeders: 10},
	)
	if err != nil || !dLocalT1.Passed || dLocalT1.TierIndex != 1 {
		t.Fatalf("4K & !(REMUX & DVP5) > 1080P 应令 1080p WEB-DL 命中 Tier 1: err=%v dec=%+v", err, dLocalT1)
	}
}

// 7. 嵌套取反 AND、跨层级局部否定与自定义规则联动
func TestMigratorNestedNegatedAndLocalNegationAndCustomRule(t *testing.T) {
	ctx := context.Background()
	customRules := []LegacyCustomRule{
		{
			ID:      "MYGRP",
			Name:    "示例制作组",
			Include: `DemoGrpA|DemoGrpB`,
		},
	}
	profiles, warnings := MigrateLegacyGroups([]LegacyRuleGroup{
		{Name: "嵌套取反AND", RuleString: "4K & !(REMUX & (DVP5 | AV1))"},
		{Name: "局部单否定", RuleString: "4K & !AV1 > 1080P"},
		{Name: "自定义组OR与取反AND", RuleString: "4K & !(REMUX & MYGRP) & (MYGRP | CNSUB)"},
	}, customRules)
	if len(warnings) != 0 {
		t.Fatalf("预期无告警，实际: %v", warnings)
	}
	assertMigratedProfilesValidAndSafe(t, profiles)

	eng := NewEngine(profiles)

	// 嵌套取反 AND：拒绝 4K REMUX AV1 与 4K REMUX DV5，放行 4K WEB-DL AV1 与 4K REMUX HDR10
	if dec, err := eng.Evaluate(ctx, "嵌套取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX", VideoEncode: "AV1"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX.AV1-GRP", Seeders: 10},
	); err != nil || dec.Passed {
		t.Fatalf("嵌套取反 AND 应拒绝 4K REMUX AV1: err=%v dec=%+v", err, dec)
	}
	if dec, err := eng.Evaluate(ctx, "嵌套取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", VideoEncode: "AV1"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL.AV1-GRP", Seeders: 10},
	); err != nil || !dec.Passed {
		t.Fatalf("嵌套取反 AND 应放行 4K WEB-DL AV1: err=%v dec=%+v", err, dec)
	}

	// 局部单否定：4K & !AV1 > 1080P，拒绝 4K AV1，放行 4K H265（Tier 0）与 1080p AV1（Tier 1）
	if dec, err := eng.Evaluate(ctx, "局部单否定",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", VideoEncode: "AV1"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL.AV1-GRP", Seeders: 10},
	); err != nil || dec.Passed {
		t.Fatalf("4K & !AV1 > 1080P 应拒绝 4K AV1: err=%v dec=%+v", err, dec)
	}
	if dec, err := eng.Evaluate(ctx, "局部单否定",
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "AV1"},
		&domain.TorrentInfo{Title: "Sample.2026.1080p.WEB-DL.AV1-GRP", Seeders: 10},
	); err != nil || !dec.Passed || dec.TierIndex != 1 {
		t.Fatalf("4K & !AV1 > 1080P 应放行 1080p AV1 至 Tier 1: err=%v dec=%+v", err, dec)
	}

	// 自定义规则联动：拒绝 4K REMUX DemoGrpA，拒绝无中字非 MYGRP 的 4K WEB-DL，放行 4K WEB-DL DemoGrpA 与 4K REMUX 中字
	if dec, err := eng.Evaluate(ctx, "自定义组OR与取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX-DemoGrpA", Description: "简繁中字", Seeders: 10},
	); err != nil || dec.Passed {
		t.Fatalf("应拒绝同时命中 REMUX 与 MYGRP 的种子: err=%v dec=%+v", err, dec)
	}
	if dec, err := eng.Evaluate(ctx, "自定义组OR与取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL-OtherGrp", Seeders: 10},
	); err != nil || dec.Passed {
		t.Fatalf("既非 MYGRP 又无中字应被拒绝: err=%v dec=%+v", err, dec)
	}
	if dec, err := eng.Evaluate(ctx, "自定义组OR与取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.WEB-DL-DemoGrpA", Seeders: 10},
	); err != nil || !dec.Passed {
		t.Fatalf("4K WEB-DL DemoGrpA 应放行: err=%v dec=%+v", err, dec)
	}
	if dec, err := eng.Evaluate(ctx, "自定义组OR与取反AND",
		&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX"},
		&domain.TorrentInfo{Title: "Sample.2026.2160p.UHD.BluRay.REMUX-OtherGrp", Description: "简繁中字", Seeders: 10},
	); err != nil || !dec.Passed {
		t.Fatalf("4K REMUX 非 MYGRP 且含中字应放行: err=%v dec=%+v", err, dec)
	}
}
