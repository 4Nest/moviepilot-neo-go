package filter

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// LegacyCustomRule 对应存量 systemconfig.CustomFilterRules 的单条自定义规则结构。
type LegacyCustomRule struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	Include              string   `json:"include,omitempty"`
	Exclude              string   `json:"exclude,omitempty"`
	SizeRange            string   `json:"size_range,omitempty"`
	Seeders              string   `json:"seeders,omitempty"`
	PublishTime          string   `json:"publish_time,omitempty"`
	DownloadVolumeFactor *float64 `json:"downloadvolumefactor,omitempty"`
}

// LegacyRuleGroup 对应存量 systemconfig.UserFilterRuleGroups 的单条旧规则组。
type LegacyRuleGroup struct {
	Name       string `json:"name"`
	RuleString string `json:"rule_string"`
	MediaType  string `json:"media_type,omitempty"`
	Category   string `json:"category,omitempty"`
}

// LegacyFilterBackup 对应自动备份写入 systemconfig.LegacyFilterBackup 的完整存量快照。
type LegacyFilterBackup struct {
	BackedUpAt  time.Time          `json:"backed_up_at"`
	CustomRules []LegacyCustomRule `json:"custom_rules,omitempty"`
	RuleGroups  []LegacyRuleGroup  `json:"rule_groups,omitempty"`
}

// MigrationReport 总结 FilterMigrator 转换结果。
type MigrationReport struct {
	AlreadyMigrated bool                             `json:"already_migrated"`
	BackupSaved     bool                             `json:"backup_saved"`
	MigratedCount   int                              `json:"migrated_count"`
	Profiles        []domain.StructuredFilterProfile `json:"profiles"`
	Warnings        []string                         `json:"warnings,omitempty"`
}

const (
	ConfigKeyCustomFilterRules        = "CustomFilterRules"
	ConfigKeyUserFilterRuleGroups     = "UserFilterRuleGroups"
	ConfigKeyLegacyFilterBackup       = "LegacyFilterBackup"
	ConfigKeyStructuredFilterProfiles = "StructuredFilterProfiles"
)

// MigrateFromStore 从 L0 SystemConfigStore 读取存量 CustomFilterRules / UserFilterRuleGroups，
// 自动备份至 LegacyFilterBackup，并将全部规则组同名无损转换为 StructuredFilterProfiles 写回存储。
func MigrateFromStore(ctx context.Context, store domain.SystemConfigStore) (*MigrationReport, error) {
	if store == nil {
		return nil, fmt.Errorf("SystemConfigStore 不能为空")
	}

	// 若已存在 StructuredFilterProfiles 且非空，跳过重复迁移
	if existingRaw, ok, err := store.GetConfig(ctx, ConfigKeyStructuredFilterProfiles); err == nil && ok && existingRaw != nil {
		var existing []domain.StructuredFilterProfile
		if decodeAnyJSON(existingRaw, &existing) == nil && len(existing) > 0 {
			return &MigrationReport{
				AlreadyMigrated: true,
				MigratedCount:   len(existing),
				Profiles:        existing,
			}, nil
		}
	}

	var customRules []LegacyCustomRule
	if raw, ok, err := store.GetConfig(ctx, ConfigKeyCustomFilterRules); err == nil && ok && raw != nil {
		_ = decodeAnyJSON(raw, &customRules)
	}
	var legacyGroups []LegacyRuleGroup
	if raw, ok, err := store.GetConfig(ctx, ConfigKeyUserFilterRuleGroups); err == nil && ok && raw != nil {
		_ = decodeAnyJSON(raw, &legacyGroups)
	}

	report := &MigrationReport{}
	if len(legacyGroups) == 0 && len(customRules) == 0 {
		return report, nil
	}

	// 1. 写入原样快照备份至 LegacyFilterBackup
	backup := LegacyFilterBackup{
		BackedUpAt:  time.Now().UTC(),
		CustomRules: customRules,
		RuleGroups:  legacyGroups,
	}
	if err := store.SetConfig(ctx, ConfigKeyLegacyFilterBackup, backup); err != nil {
		return nil, fmt.Errorf("备份存量过滤规则失败: %w", err)
	}
	report.BackupSaved = true

	// 2. 同名无损转换每一条规则组
	profiles, warnings := MigrateLegacyGroups(legacyGroups, customRules)
	report.Profiles = profiles
	report.MigratedCount = len(profiles)
	report.Warnings = warnings

	if err := store.SetConfig(ctx, ConfigKeyStructuredFilterProfiles, profiles); err != nil {
		return nil, fmt.Errorf("保存迁移后 StructuredFilterProfiles 失败: %w", err)
	}
	return report, nil
}

// MigrateLegacyGroups 纯函数转换旧 UserFilterRuleGroups + CustomFilterRules 为同名 StructuredFilterProfiles。
func MigrateLegacyGroups(groups []LegacyRuleGroup, customRules []LegacyCustomRule) ([]domain.StructuredFilterProfile, []string) {
	customMap := make(map[string]LegacyCustomRule, len(customRules))
	for _, r := range customRules {
		if id := strings.TrimSpace(r.ID); id != "" {
			customMap[strings.ToUpper(id)] = r
		}
	}

	profiles := make([]domain.StructuredFilterProfile, 0, len(groups))
	var warnings []string

	for _, g := range groups {
		name := strings.TrimSpace(g.Name)
		if name == "" {
			continue
		}
		p, warns := ConvertSingleLegacyGroup(g, customMap)
		profiles = append(profiles, p)
		warnings = append(warnings, warns...)
	}
	return profiles, warnings
}

const (
	maxDNFBranchesPerLevel = 32
	maxTotalMigratedTiers  = 64
	maxNegAndTerms         = 3
)

// ConvertSingleLegacyGroup 将单个旧规则组（形如 `4K & DVP8 & !BLU & CNSUB > 1080P & !DVP5 & CNSUB`）
// 通过 `! > & > |` 递归下降解析器与受限 DNF 规范化拆解为 L1 硬门槛 + L2 品质分档 + L3 特征权重打分，
// 严格沿用原组名并透传媒体范围（MediaType / Category）。
func ConvertSingleLegacyGroup(group LegacyRuleGroup, customMap map[string]LegacyCustomRule) (domain.StructuredFilterProfile, []string) {
	profile := domain.StructuredFilterProfile{
		Name:            strings.TrimSpace(group.Name),
		Description:     fmt.Sprintf("自动无损迁移自旧规则组: %s", strings.TrimSpace(group.RuleString)),
		Enabled:         true,
		MediaType:       strings.TrimSpace(group.MediaType),
		Category:        strings.TrimSpace(group.Category),
		UpgradeMinDelta: 10,
	}
	var warnings []string

	rawLevels := strings.Split(group.RuleString, ">")
	type levelPlan struct {
		raw      string
		branches []dnfClause
		posUnion map[string]struct{}
		negUnion map[string]struct{}
	}
	var levels []levelPlan
	var allBranches []dnfClause

	for _, lv := range rawLevels {
		lv = strings.TrimSpace(lv)
		if lv == "" {
			continue
		}
		expr, err := parseBoolRuleExpr(lv)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("规则组 %q 层级 %q 解析警告: %v", group.Name, lv, err))
			continue
		}
		branches, truncated := expandExprToDNF(expr, false, maxDNFBranchesPerLevel)
		if truncated {
			warnings = append(warnings, fmt.Sprintf("规则组 %q 层级 %q 布尔展开超过分支上限(%d)，已按顺位截断保留前 %d 支", group.Name, lv, maxDNFBranchesPerLevel, maxDNFBranchesPerLevel))
		}
		if len(branches) == 0 {
			warnings = append(warnings, fmt.Sprintf("规则组 %q 层级 %q 化简后为永假分支，已跳过", group.Name, lv))
			continue
		}
		lp := levelPlan{
			raw:      lv,
			branches: branches,
			posUnion: make(map[string]struct{}),
			negUnion: make(map[string]struct{}),
		}
		for _, br := range branches {
			for _, id := range br.posIDs {
				lp.posUnion[id] = struct{}{}
			}
			for _, id := range br.negIDs {
				lp.negUnion[id] = struct{}{}
			}
		}
		levels = append(levels, lp)
		allBranches = append(allBranches, branches...)
	}

	if len(levels) == 0 {
		return profile, warnings
	}

	// 1. 提取全部层级、全部分支共同的全局否定（!X）、全局合取否定（!(A & B)）与全局必含特征作为 L1 硬门槛
	commonNeg := intersectBranchIDs(allBranches, func(b dnfClause) []string { return b.negIDs })
	commonPos := intersectBranchIDs(allBranches, func(b dnfClause) []string { return b.posIDs })
	commonNegAnds := intersectBranchNegAnds(allBranches)

	handledCommonNeg := make(map[string]struct{}, len(commonNeg))
	for _, id := range sortedSetKeys(commonNeg) {
		if applyNegIDToL1(id, customMap, &profile.L1) {
			handledCommonNeg[id] = struct{}{}
		} else {
			warnings = append(warnings, fmt.Sprintf("规则组 %q 全局否定词 !%s 无法映射至 L1 硬门槛", group.Name, id))
		}
	}

	handledCommonPosHard := make(map[string]struct{}, len(commonPos))
	for _, id := range sortedSetKeys(commonPos) {
		if applyPosIDToL1IfHardGate(id, customMap, &profile.L1) {
			handledCommonPosHard[id] = struct{}{}
		}
	}

	handledCommonNegAnds := make(map[string]struct{}, len(commonNegAnds))
	for _, na := range commonNegAnds {
		key := negAndKey(na)
		if applyNegAndToL1(na, customMap, &profile.L1) {
			handledCommonNegAnds[key] = struct{}{}
		} else {
			warnings = append(warnings, fmt.Sprintf("规则组 %q 全局复合否定 !(%s) 无法生成安全排除正则", group.Name, strings.Join(na, " & ")))
		}
	}

	// 2. 为每个 `>` 顺位层级生成有序 L2 品质分档（复合 OR / 跨维 OR 自动展开多档，同维 OR 自动合并）
	weightAdded := make(map[string]int) // feature/regex key -> max weight
	tierSeq := 0
	tierTruncated := false

	for idx, lp := range levels {
		drafts := make([]tierDraft, 0, len(lp.branches))
		for _, br := range lp.branches {
			d, warns := buildTierDraftFromBranch(br, handledCommonPosHard, handledCommonNeg, handledCommonNegAnds, customMap, group.Name)
			warnings = append(warnings, warns...)
			drafts = append(drafts, d)
		}
		mergedDrafts := mergeCompatibleTierDrafts(drafts)

		for dIdx, d := range mergedDrafts {
			if len(profile.L2Tiers) >= maxTotalMigratedTiers {
				if !tierTruncated {
					tierTruncated = true
					warnings = append(warnings, fmt.Sprintf("规则组 %q 展开后的 L2 档位数量超过上限(%d)，已截断后续低优档位", group.Name, maxTotalMigratedTiers))
				}
				break
			}
			tierSeq++
			label := summarizeLevelName(lp.raw)
			if len(mergedDrafts) > 1 {
				label = fmt.Sprintf("%s #%d", label, dIdx+1)
			}
			tier, warns := finalizeTierDraft(fmt.Sprintf("Tier %d (%s)", tierSeq, label), d, customMap, group.Name)
			warnings = append(warnings, warns...)
			profile.L2Tiers = append(profile.L2Tiers, tier)
		}

		// 层级顺位越高，其独有差异特征在 L3 获得更高加分（按顺位线性衰减）
		tierBonus := max(50-idx*10, 10)
		for _, id := range sortedSetKeys(lp.posUnion) {
			if _, isGlobalL1 := commonPos[id]; isGlobalL1 {
				continue
			}
			if rule, ok := buildL3WeightFromID(id, tierBonus, customMap); ok {
				key := rule.Feature + "|" + rule.Regex
				if prev, exists := weightAdded[key]; !exists || rule.Weight > prev {
					weightAdded[key] = rule.Weight
					upsertL3Weight(&profile.L3Weights, rule)
				}
			}
		}
		// 非全局的局部否定项转化为 L3 负向扣分
		for _, id := range sortedSetKeys(lp.negUnion) {
			if _, isGlobalL1 := commonNeg[id]; isGlobalL1 {
				continue
			}
			if rule, ok := buildL3WeightFromID(id, -tierBonus, customMap); ok {
				rule.Label = "避免 " + rule.Label
				upsertL3Weight(&profile.L3Weights, rule)
			}
		}
	}

	return profile, warnings
}

func summarizeLevelName(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 36 {
		return s[:36] + "..."
	}
	return s
}

func applyNegIDToL1(id string, customMap map[string]LegacyCustomRule, l1 *domain.L1HardGates) bool {
	up := strings.ToUpper(strings.TrimSpace(id))
	switch up {
	case "DVP5":
		l1.BlockDVP5 = true
		return true
	case "BLU":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "BLU")
		return true
	case "BLURAY":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "BLURAY")
		return true
	case "REMUX":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "REMUX")
		return true
	case "WEBDL", "WEB-DL":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "WEBDL")
		return true
	case "PUREWEBDL", "PURE_WEBDL":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "PUREWEBDL")
		return true
	case "BDRIP", "BRRIP":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "BDRIP")
		return true
	case "WEBRIP":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "WEBRIP")
		return true
	case "HDTV":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "HDTV")
		return true
	case "DVD":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "DVD")
		return true
	case "DVDRIP":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "DVDRIP")
		return true
	case "HDDVD":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "HDDVD")
		return true
	case "TVRIP":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "TVRIP")
		return true
	case "HDRIP":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "HDRIP")
		return true
	case "CAM", "TS", "TC", "SCR":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, up)
		return true
	case "ENCODE":
		l1.BlockedSources = appendUniqueStr(l1.BlockedSources, "ENCODE")
		return true
	case "4K", "2160P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "4K")
		return true
	case "1440P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "1440P")
		return true
	case "1080P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "1080P")
		return true
	case "720P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "720P")
		return true
	case "540P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "540P")
		return true
	case "576P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "576P")
		return true
	case "480P", "SD":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "480P")
		return true
	case "360P":
		l1.BlockedResolutions = appendUniqueStr(l1.BlockedResolutions, "360P")
		return true
	default:
		if pat, ok := featureRegexForID(up, customMap); ok {
			wrapped := wrapCaseInsensitivePattern(pat)
			if _, err := CompileSafeRegex(wrapped); err == nil {
				l1.ExcludePatterns = appendUniqueStr(l1.ExcludePatterns, wrapped)
				return true
			}
		}
		return false
	}
}

// applyPosIDToL1IfHardGate 将全局必含硬门槛词写入 L1；返回值表示该 ID 是否已由 L1 完全满足、无需再写入 L2 档位。
func applyPosIDToL1IfHardGate(id string, customMap map[string]LegacyCustomRule, l1 *domain.L1HardGates) bool {
	up := strings.ToUpper(strings.TrimSpace(id))
	switch up {
	case "CNSUB":
		l1.RequireChineseSub = true
		return true
	case "CNVOI":
		l1.RequireMandarin = true
		return true
	case "FREE":
		l1.RequireFreeleech = true
		return true
	default:
		if cr, ok := customMap[up]; ok {
			if strings.TrimSpace(cr.Exclude) != "" {
				l1.ExcludePatterns = appendUniqueStr(l1.ExcludePatterns, strings.TrimSpace(cr.Exclude))
			}
			if cr.Seeders != "" {
				if n, err := strconv.Atoi(strings.TrimSpace(cr.Seeders)); err == nil && n > l1.MinSeeders {
					l1.MinSeeders = n
				}
			}
			if cr.DownloadVolumeFactor != nil && *cr.DownloadVolumeFactor == 0 {
				l1.RequireFreeleech = true
			}
			if cr.SizeRange != "" {
				minGB, maxGB := parseLegacySizeRangeToGB(cr.SizeRange)
				if minGB > 0 {
					l1.MinSizeGBPerEpisode = minGB
				}
				if maxGB > 0 {
					l1.MaxSizeGBPerEpisode = maxGB
				}
			}
			// 若自定义规则不含 Include 正则，则其约束已全部下沉至 L1；含 Include 时仍需保留给 L2 匹配
			return strings.TrimSpace(cr.Include) == ""
		}
		return false
	}
}

func applyNegAndToL1(ids []string, customMap map[string]LegacyCustomRule, l1 *domain.L1HardGates) bool {
	pat, ok := buildConjunctionMatchPattern(ids, customMap)
	if !ok {
		return false
	}
	if _, err := CompileSafeRegex(pat); err != nil {
		return false
	}
	l1.ExcludePatterns = appendUniqueStr(l1.ExcludePatterns, pat)
	return true
}

func assignIDToL2TierFields(id string, d *tierDraft) bool {
	up := strings.ToUpper(strings.TrimSpace(id))
	switch up {
	case "4K", "2160P":
		d.resolutions = appendUniqueStr(d.resolutions, "2160p")
	case "1440P":
		d.resolutions = appendUniqueStr(d.resolutions, "1440p")
	case "1080P":
		d.resolutions = appendUniqueStr(d.resolutions, "1080p")
	case "720P":
		d.resolutions = appendUniqueStr(d.resolutions, "720p")
	case "540P":
		d.resolutions = appendUniqueStr(d.resolutions, "540p")
	case "480P", "576P", "SD":
		d.resolutions = appendUniqueStr(d.resolutions, "480p")
	case "360P":
		d.resolutions = appendUniqueStr(d.resolutions, "360p")
	case "BLU":
		d.sources = appendUniqueStr(d.sources, "BLU")
	case "BLURAY":
		d.sources = appendUniqueStr(d.sources, "BLURAY")
	case "REMUX":
		d.sources = appendUniqueStr(d.sources, "REMUX")
	case "WEBDL", "WEB-DL":
		d.sources = appendUniqueStr(d.sources, "WEBDL")
	case "PUREWEBDL", "PURE_WEBDL":
		d.sources = appendUniqueStr(d.sources, "PUREWEBDL")
	case "BDRIP", "BRRIP":
		d.sources = appendUniqueStr(d.sources, "BDRIP")
	case "WEBRIP":
		d.sources = appendUniqueStr(d.sources, "WEBRIP")
	case "HDTV":
		d.sources = appendUniqueStr(d.sources, "HDTV")
	case "DVD":
		d.sources = appendUniqueStr(d.sources, "DVD")
	case "DVDRIP":
		d.sources = appendUniqueStr(d.sources, "DVDRIP")
	case "HDDVD":
		d.sources = appendUniqueStr(d.sources, "HDDVD")
	case "TVRIP":
		d.sources = appendUniqueStr(d.sources, "TVRIP")
	case "HDRIP":
		d.sources = appendUniqueStr(d.sources, "HDRIP")
	case "ENCODE":
		d.sources = appendUniqueStr(d.sources, "ENCODE")
	case "H265", "HEVC", "X265":
		d.videoCodecs = appendUniqueStr(d.videoCodecs, "H265")
	case "H264", "AVC", "X264":
		d.videoCodecs = appendUniqueStr(d.videoCodecs, "H264")
	case "AV1", "VP9":
		d.videoCodecs = appendUniqueStr(d.videoCodecs, up)
	case "DVP8", "DVP7", "DVP5", "DOLBY", "HDR", "SDR", "HDR10+", "HLG", "HDRVIVID", "EDR":
		d.dynamic = appendUniqueStr(d.dynamic, up)
	case "DV", "DOVI":
		d.dynamic = appendUniqueStr(d.dynamic, "DOLBY")
	case "HDR10":
		d.dynamic = appendUniqueStr(d.dynamic, "HDR")
	case "HDR10P", "HDR10PLUS":
		d.dynamic = appendUniqueStr(d.dynamic, "HDR10+")
	default:
		return false
	}
	return true
}

func buildL3WeightFromID(id string, weight int, customMap map[string]LegacyCustomRule) (domain.L3WeightRule, bool) {
	up := strings.ToUpper(id)
	builtinMap := map[string][2]string{
		"DVP8":    {"dvp8", "杜比视界 P8"},
		"DVP7":    {"dvp7", "杜比视界 P7"},
		"DVP5":    {"dvp5", "杜比视界 P5"},
		"DOLBY":   {"dolby", "杜比视界"},
		"HDR":     {"hdr", "HDR"},
		"SPECSUB": {"effect_sub", "特效字幕"},
		"CNSUB":   {"chinese_sub", "中文字幕"},
		"CNVOI":   {"mandarin", "国语配音"},
		"HKVOI":   {"cantonese", "粤语配音"},
		"ATMOS":   {"atmos", "杜比全景声"},
		"GZ":      {"official", "官种"},
		"FREE":    {"freeleech", "免费"},
		"60FPS":   {"60fps", "60FPS 高帧率"},
		"3D":      {"3d", "3D"},
		"REMUX":   {"remux", "REMUX"},
	}
	if meta, ok := builtinMap[up]; ok {
		return domain.L3WeightRule{
			ID:      "mig_" + strings.ToLower(up),
			Label:   meta[1],
			Feature: meta[0],
			Weight:  weight,
		}, true
	}
	if cr, ok := customMap[up]; ok && strings.TrimSpace(cr.Include) != "" {
		lbl := cr.Name
		if lbl == "" {
			lbl = cr.ID
		}
		return domain.L3WeightRule{
			ID:     "mig_custom_" + strings.ToLower(cr.ID),
			Label:  lbl,
			Regex:  strings.TrimSpace(cr.Include),
			Weight: weight,
		}, true
	}
	return domain.L3WeightRule{}, false
}

func upsertL3Weight(list *[]domain.L3WeightRule, item domain.L3WeightRule) {
	for i := range *list {
		if (*list)[i].Feature == item.Feature && (*list)[i].Regex == item.Regex {
			(*list)[i].Weight = item.Weight
			return
		}
	}
	*list = append(*list, item)
}

func parseLegacySizeRangeToGB(expr string) (minGB, maxGB float64) {
	// 存量 size_range 默认单位 MB，支持 "100-400"、"2G-10G"、">500M"、"<5G"
	s := strings.TrimSpace(expr)
	if s == "" {
		return 0, 0
	}
	if strings.HasPrefix(s, ">=") || strings.HasPrefix(s, ">") {
		return parseSingleSizeGB(strings.TrimLeft(s, ">=")), 0
	}
	if strings.HasPrefix(s, "<=") || strings.HasPrefix(s, "<") {
		return 0, parseSingleSizeGB(strings.TrimLeft(s, "<="))
	}
	parts := strings.Split(s, "-")
	if len(parts) == 2 {
		return parseSingleSizeGB(parts[0]), parseSingleSizeGB(parts[1])
	}
	return parseSingleSizeGB(s), 0
}

func parseSingleSizeGB(tok string) float64 {
	t := strings.ToUpper(strings.TrimSpace(tok))
	if t == "" {
		return 0
	}
	mult := 1.0 / 1024.0 // 默认 MB -> GB
	switch {
	case strings.HasSuffix(t, "TB") || strings.HasSuffix(t, "T"):
		mult = 1024.0
		t = strings.TrimRight(t, "TB")
	case strings.HasSuffix(t, "GB") || strings.HasSuffix(t, "G"):
		mult = 1.0
		t = strings.TrimRight(t, "GB")
	case strings.HasSuffix(t, "MB") || strings.HasSuffix(t, "M"):
		mult = 1.0 / 1024.0
		t = strings.TrimRight(t, "MB")
	case strings.HasSuffix(t, "KB") || strings.HasSuffix(t, "K"):
		mult = 1.0 / (1024.0 * 1024.0)
		t = strings.TrimRight(t, "KB")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v * mult
}

func appendUniqueStr(xs []string, item string) []string {
	for _, x := range xs {
		if strings.EqualFold(x, item) {
			return xs
		}
	}
	return append(xs, item)
}

func decodeAnyJSON(raw any, dst any) error {
	if raw == nil {
		return nil
	}
	if b, ok := raw.([]byte); ok {
		return json.Unmarshal(b, dst)
	}
	if s, ok := raw.(string); ok {
		return json.Unmarshal([]byte(s), dst)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// =========================================================================
// 存量规则布尔表达式递归下降解析器（严格遵循优先级：! > & > |，支持括号）
// =========================================================================

type boolExprKind int

const (
	exprIdent boolExprKind = iota
	exprNot
	exprAnd
	exprOr
)

type boolExpr struct {
	kind  boolExprKind
	ident string
	left  *boolExpr
	right *boolExpr
}

type ruleTokKind int

const (
	rtEOF ruleTokKind = iota
	rtIdent
	rtNot
	rtAnd
	rtOr
	rtLParen
	rtRParen
)

type ruleTok struct {
	kind ruleTokKind
	text string
}

func tokenizeBoolRule(s string) ([]ruleTok, error) {
	var toks []ruleTok
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		switch c {
		case '!':
			toks = append(toks, ruleTok{kind: rtNot, text: "!"})
			i++
		case '&':
			toks = append(toks, ruleTok{kind: rtAnd, text: "&"})
			i++
		case '|':
			toks = append(toks, ruleTok{kind: rtOr, text: "|"})
			i++
		case '(':
			toks = append(toks, ruleTok{kind: rtLParen, text: "("})
			i++
		case ')':
			toks = append(toks, ruleTok{kind: rtRParen, text: ")"})
			i++
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(" \t\n\r!&|()", rune(s[j])) {
				j++
			}
			toks = append(toks, ruleTok{kind: rtIdent, text: s[i:j]})
			i = j
		}
	}
	toks = append(toks, ruleTok{kind: rtEOF})
	return toks, nil
}

type boolRuleParser struct {
	toks []ruleTok
	pos  int
}

func parseBoolRuleExpr(s string) (*boolExpr, error) {
	toks, err := tokenizeBoolRule(s)
	if err != nil {
		return nil, err
	}
	p := &boolRuleParser{toks: toks}
	node, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != rtEOF {
		return nil, fmt.Errorf("未预期的多余标记: %s", p.peek().text)
	}
	return node, nil
}

func (p *boolRuleParser) peek() ruleTok { return p.toks[p.pos] }
func (p *boolRuleParser) next() ruleTok { t := p.toks[p.pos]; p.pos++; return t }

func (p *boolRuleParser) parseOr() (*boolExpr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == rtOr {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &boolExpr{kind: exprOr, left: left, right: right}
	}
	return left, nil
}

func (p *boolRuleParser) parseAnd() (*boolExpr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == rtAnd {
		p.next()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &boolExpr{kind: exprAnd, left: left, right: right}
	}
	return left, nil
}

func (p *boolRuleParser) parseNot() (*boolExpr, error) {
	if p.peek().kind == rtNot {
		p.next()
		inner, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &boolExpr{kind: exprNot, left: inner}, nil
	}
	return p.parseAtom()
}

func (p *boolRuleParser) parseAtom() (*boolExpr, error) {
	t := p.next()
	switch t.kind {
	case rtIdent:
		return &boolExpr{kind: exprIdent, ident: t.text}, nil
	case rtLParen:
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.next().kind != rtRParen {
			return nil, fmt.Errorf("缺少右括号")
		}
		return inner, nil
	default:
		return nil, fmt.Errorf("非法规则表达式标记: %q", t.text)
	}
}

// =========================================================================
// 规范化布尔降维引擎（受限 DNF 展开 + 同维 OR 合并 + 合取否定保真 + 安全正则编译）
// =========================================================================

// dnfClause 表示单个合取分支（posIDs 全部为真、negIDs 全部为假、negAnds 中每组不同时为真）。
type dnfClause struct {
	posIDs  []string
	negIDs  []string
	negAnds [][]string
}

// tierDraft 表示待合并与渲染的单个 L2 品质档位草稿。
type tierDraft struct {
	resolutions  []string
	sources      []string
	videoCodecs  []string
	dynamic      []string
	posRegexOr   []string
	localNegIDs  []string
	localNegAnds [][]string
}

func expandExprToDNF(e *boolExpr, negated bool, limit int) ([]dnfClause, bool) {
	if e == nil {
		return nil, false
	}
	if limit <= 0 {
		limit = maxDNFBranchesPerLevel
	}

	switch e.kind {
	case exprIdent:
		id := strings.ToUpper(strings.TrimSpace(e.ident))
		if id == "" {
			return nil, false
		}
		if negated {
			return []dnfClause{{negIDs: []string{id}}}, false
		}
		return []dnfClause{{posIDs: []string{id}}}, false

	case exprNot:
		return expandExprToDNF(e.left, !negated, limit)

	case exprAnd:
		if !negated {
			left, lTrunc := expandExprToDNF(e.left, false, limit)
			right, rTrunc := expandExprToDNF(e.right, false, limit)
			merged, mTrunc := andClauseLists(left, right, limit)
			return merged, lTrunc || rTrunc || mTrunc
		}
		// !(A & B)：先展开内部 A & B 为 DNF（C1 | C2 | ...），再按德摩根律合取 !C1 & !C2 & ...
		inner, iTrunc := expandExprToDNF(e, false, limit)
		if len(inner) == 0 {
			return nil, iTrunc
		}
		acc := []dnfClause{{}}
		trunc := iTrunc
		for _, ci := range inner {
			negatedBranches := negateSingleClause(ci)
			var mTrunc bool
			acc, mTrunc = andClauseLists(acc, negatedBranches, limit)
			if mTrunc {
				trunc = true
			}
			if len(acc) == 0 {
				return nil, trunc
			}
		}
		return acc, trunc

	case exprOr:
		if negated {
			// !(A | B) = !A & !B（德摩根律，保持合取）
			left, lTrunc := expandExprToDNF(e.left, true, limit)
			right, rTrunc := expandExprToDNF(e.right, true, limit)
			merged, mTrunc := andClauseLists(left, right, limit)
			return merged, lTrunc || rTrunc || mTrunc
		}
		left, lTrunc := expandExprToDNF(e.left, false, limit)
		right, rTrunc := expandExprToDNF(e.right, false, limit)
		merged, mTrunc := unionClauseLists(left, right, limit)
		return merged, lTrunc || rTrunc || mTrunc
	}
	return nil, false
}

func negateSingleClause(c dnfClause) []dnfClause {
	// 纯正向合取且项数在 [2, maxNegAndTerms] 区间内时，无损保留为单个合取否定约束 !(A & B)，
	// 避免退化为多分支 OR 且能编译为 L1 精确组合排除正则。
	if len(c.negIDs) == 0 && len(c.negAnds) == 0 && len(c.posIDs) >= 2 && len(c.posIDs) <= maxNegAndTerms {
		cp := append([]string(nil), c.posIDs...)
		sort.Strings(cp)
		return []dnfClause{{negAnds: [][]string{cp}}}
	}
	// 否则按德摩根律逐项取反展开为 OR 分支
	var out []dnfClause
	for _, p := range c.posIDs {
		out = append(out, dnfClause{negIDs: []string{p}})
	}
	for _, n := range c.negIDs {
		out = append(out, dnfClause{posIDs: []string{n}})
	}
	for _, na := range c.negAnds {
		if len(na) > 0 {
			cp := append([]string(nil), na...)
			if norm, ok := normalizeDNFClause(dnfClause{posIDs: cp}); ok {
				out = append(out, norm)
			}
		}
	}
	return out
}

func andClauseLists(left, right []dnfClause, limit int) ([]dnfClause, bool) {
	if len(left) == 0 || len(right) == 0 {
		return nil, false
	}
	out := make([]dnfClause, 0, min(len(left)*len(right), limit))
	seen := make(map[string]struct{}, min(len(left)*len(right), limit))
	truncated := false
	for _, l := range left {
		for _, r := range right {
			merged := dnfClause{
				posIDs:  append(append([]string(nil), l.posIDs...), r.posIDs...),
				negIDs:  append(append([]string(nil), l.negIDs...), r.negIDs...),
				negAnds: append(append([][]string(nil), l.negAnds...), r.negAnds...),
			}
			norm, ok := normalizeDNFClause(merged)
			if !ok {
				continue
			}
			key := dnfClauseKey(norm)
			if _, dup := seen[key]; dup {
				continue
			}
			if len(out) >= limit {
				truncated = true
				return out, truncated
			}
			seen[key] = struct{}{}
			out = append(out, norm)
		}
	}
	return out, truncated
}

func unionClauseLists(left, right []dnfClause, limit int) ([]dnfClause, bool) {
	out := make([]dnfClause, 0, min(len(left)+len(right), limit))
	seen := make(map[string]struct{}, min(len(left)+len(right), limit))
	truncated := false
	addList := func(list []dnfClause) {
		for _, c := range list {
			norm, ok := normalizeDNFClause(c)
			if !ok {
				continue
			}
			key := dnfClauseKey(norm)
			if _, dup := seen[key]; dup {
				continue
			}
			if len(out) >= limit {
				truncated = true
				return
			}
			seen[key] = struct{}{}
			out = append(out, norm)
		}
	}
	addList(left)
	if !truncated {
		addList(right)
	}
	return out, truncated
}

func normalizeDNFClause(c dnfClause) (dnfClause, bool) {
	posSet := make(map[string]struct{}, len(c.posIDs))
	for _, p := range c.posIDs {
		p = strings.ToUpper(strings.TrimSpace(p))
		if p != "" {
			posSet[p] = struct{}{}
		}
	}
	negSet := make(map[string]struct{}, len(c.negIDs))
	for _, n := range c.negIDs {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n != "" {
			negSet[n] = struct{}{}
		}
	}

	// 去重并排序 negAnds（当某项已在 negSet 中时，该合取否定已由单否定满足可消去）
	seenNA := make(map[string]struct{}, len(c.negAnds))
	finalNegAnds := make([][]string, 0, len(c.negAnds))
	for _, na := range c.negAnds {
		termSet := make(map[string]struct{}, len(na))
		satisfied := false
		for _, t := range na {
			t = strings.ToUpper(strings.TrimSpace(t))
			if t == "" {
				continue
			}
			if _, alreadyNeg := negSet[t]; alreadyNeg {
				satisfied = true
				break
			}
			termSet[t] = struct{}{}
		}
		if satisfied || len(termSet) == 0 {
			continue
		}
		if len(termSet) == 1 {
			for only := range termSet {
				negSet[only] = struct{}{}
			}
			continue
		}
		terms := sortedSetKeys(termSet)
		k := negAndKey(terms)
		if _, dup := seenNA[k]; dup {
			continue
		}
		seenNA[k] = struct{}{}
		finalNegAnds = append(finalNegAnds, terms)
	}

	sort.Slice(finalNegAnds, func(i, j int) bool {
		return negAndKey(finalNegAnds[i]) < negAndKey(finalNegAnds[j])
	})

	return dnfClause{
		posIDs:  sortedSetKeys(posSet),
		negIDs:  sortedSetKeys(negSet),
		negAnds: finalNegAnds,
	}, true
}

func negAndKey(ids []string) string {
	return strings.Join(ids, "&")
}

func dnfClauseKey(c dnfClause) string {
	var b strings.Builder
	b.WriteString("P:")
	b.WriteString(strings.Join(c.posIDs, ","))
	b.WriteString("|N:")
	b.WriteString(strings.Join(c.negIDs, ","))
	b.WriteString("|NA:")
	for i, na := range c.negAnds {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(negAndKey(na))
	}
	return b.String()
}

func sortedSetKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func intersectBranchIDs(branches []dnfClause, getter func(dnfClause) []string) map[string]struct{} {
	if len(branches) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for _, id := range getter(branches[0]) {
		out[id] = struct{}{}
	}
	for _, br := range branches[1:] {
		if len(out) == 0 {
			break
		}
		cur := make(map[string]struct{}, len(getter(br)))
		for _, id := range getter(br) {
			cur[id] = struct{}{}
		}
		for id := range out {
			if _, ok := cur[id]; !ok {
				delete(out, id)
			}
		}
	}
	return out
}

func intersectBranchNegAnds(branches []dnfClause) [][]string {
	if len(branches) == 0 {
		return nil
	}
	common := make(map[string][]string, len(branches[0].negAnds))
	for _, na := range branches[0].negAnds {
		common[negAndKey(na)] = na
	}
	for _, br := range branches[1:] {
		if len(common) == 0 {
			break
		}
		cur := make(map[string]struct{}, len(br.negAnds))
		for _, na := range br.negAnds {
			cur[negAndKey(na)] = struct{}{}
		}
		for k := range common {
			if _, ok := cur[k]; !ok {
				delete(common, k)
			}
		}
	}
	keys := make([]string, 0, len(common))
	for k := range common {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, common[k])
	}
	return out
}

func buildTierDraftFromBranch(
	br dnfClause,
	handledCommonPosHard map[string]struct{},
	handledCommonNeg map[string]struct{},
	handledCommonNegAnds map[string]struct{},
	customMap map[string]LegacyCustomRule,
	groupName string,
) (tierDraft, []string) {
	var d tierDraft
	var warns []string
	var posPats []string

	for _, id := range br.posIDs {
		if assignIDToL2TierFields(id, &d) {
			continue
		}
		if _, doneByL1 := handledCommonPosHard[id]; doneByL1 {
			continue
		}
		if pat, ok := featureRegexForID(id, customMap); ok {
			posPats = append(posPats, pat)
		} else {
			warns = append(warns, fmt.Sprintf("规则组 %q 分支中正向条件 %s 无法直接映射到 L2 档位，已保留其余维度", groupName, id))
		}
	}
	if len(posPats) > 0 {
		if combined, ok := combinePositivePatternsAND(posPats); ok {
			d.posRegexOr = []string{combined}
		} else {
			warns = append(warns, fmt.Sprintf("规则组 %q 分支正向组合正则触发安全守卫，已降级为首个条件", groupName))
			d.posRegexOr = []string{posPats[0]}
		}
	}

	for _, id := range br.negIDs {
		if _, doneByL1 := handledCommonNeg[id]; doneByL1 {
			continue
		}
		d.localNegIDs = appendUniqueStr(d.localNegIDs, id)
	}
	sort.Strings(d.localNegIDs)

	for _, na := range br.negAnds {
		if _, doneByL1 := handledCommonNegAnds[negAndKey(na)]; doneByL1 {
			continue
		}
		d.localNegAnds = append(d.localNegAnds, na)
	}
	return d, warns
}

// mergeCompatibleTierDrafts 将同一优先级层级内仅在单一非空维度上存在差异的同构分支合并为同一 L2 档位，
// 既消除同维 OR（如 4K | 1080P、CNSUB | CNVOI）的冗余档位，又严格保持跨维 OR（4K | REMUX）和复合 OR 的多档等价性。
func mergeCompatibleTierDrafts(drafts []tierDraft) []tierDraft {
	if len(drafts) <= 1 {
		return drafts
	}
	cur := append([]tierDraft(nil), drafts...)
	for {
		mergedAny := false
		for i := 0; i < len(cur); i++ {
			for j := i + 1; j < len(cur); j++ {
				if merged, ok := tryMergeTwoTierDrafts(cur[i], cur[j]); ok {
					cur[i] = merged
					cur = append(cur[:j], cur[j+1:]...)
					mergedAny = true
					break
				}
			}
			if mergedAny {
				break
			}
		}
		if !mergedAny {
			break
		}
	}
	return cur
}

func tryMergeTwoTierDrafts(a, b tierDraft) (tierDraft, bool) {
	if !equalStringSlices(a.localNegIDs, b.localNegIDs) || !equalNegAndSlices(a.localNegAnds, b.localNegAnds) {
		return tierDraft{}, false
	}

	diffDim := 0 // 1=res, 2=src, 3=codec, 4=dyn, 5=posRegex
	diffCount := 0
	checkDim := func(dim int, sa, sb []string) bool {
		if equalStringSlicesFold(sa, sb) {
			return true
		}
		// 仅当两分支在该维度均非空时才允许合并（防止把通配空集与限定集合并丢失原语义）
		if len(sa) == 0 || len(sb) == 0 {
			return false
		}
		diffCount++
		diffDim = dim
		return diffCount <= 1
	}

	if !checkDim(1, a.resolutions, b.resolutions) ||
		!checkDim(2, a.sources, b.sources) ||
		!checkDim(3, a.videoCodecs, b.videoCodecs) ||
		!checkDim(4, a.dynamic, b.dynamic) ||
		!checkDim(5, a.posRegexOr, b.posRegexOr) {
		return tierDraft{}, false
	}

	out := a
	switch diffDim {
	case 0:
		return out, true
	case 1:
		out.resolutions = unionUniqueStrs(a.resolutions, b.resolutions)
	case 2:
		out.sources = unionUniqueStrs(a.sources, b.sources)
	case 3:
		out.videoCodecs = unionUniqueStrs(a.videoCodecs, b.videoCodecs)
	case 4:
		out.dynamic = unionUniqueStrs(a.dynamic, b.dynamic)
	case 5:
		// 合并正则 OR 之前校验合并长度不超限
		mergedPats := unionUniqueStrsExact(a.posRegexOr, b.posRegexOr)
		if len(strings.Join(mergedPats, "|"))+16 > MaxRegexPatternLength {
			return tierDraft{}, false
		}
		out.posRegexOr = mergedPats
	}
	return out, true
}

func finalizeTierDraft(name string, d tierDraft, customMap map[string]LegacyCustomRule, groupName string) (domain.L2QualityTier, []string) {
	tier := domain.L2QualityTier{
		Name:        name,
		Resolutions: d.resolutions,
		Sources:     d.sources,
		VideoCodecs: d.videoCodecs,
		Dynamic:     d.dynamic,
	}
	var warns []string

	posExpr := ""
	if len(d.posRegexOr) == 1 {
		posExpr = d.posRegexOr[0]
	} else if len(d.posRegexOr) > 1 {
		wrapped := make([]string, len(d.posRegexOr))
		for i, p := range d.posRegexOr {
			wrapped[i] = "(?:" + p + ")"
		}
		posExpr = strings.Join(wrapped, "|")
	}

	// 构造局部否定前瞻（所有单否定合并为一条 (?!.*(?:A|B))，仅耗 1 个通配符；每个局部 !(A & B) 为一条前瞻）
	var negLookaheads []string
	var singleNegPats []string
	for _, id := range d.localNegIDs {
		if pat, ok := featureRegexForID(id, customMap); ok {
			singleNegPats = append(singleNegPats, "(?:"+pat+")")
		} else {
			warns = append(warns, fmt.Sprintf("规则组 %q 档位 %q 局部否定词 !%s 无法映射为安全正则", groupName, name, id))
		}
	}
	if len(singleNegPats) > 0 {
		negLookaheads = append(negLookaheads, "(?!.*(?:"+strings.Join(singleNegPats, "|")+"))")
	}
	for _, na := range d.localNegAnds {
		if la, ok := buildNegAndLookahead(na, customMap); ok {
			negLookaheads = append(negLookaheads, la)
		} else {
			warns = append(warns, fmt.Sprintf("规则组 %q 档位 %q 局部复合否定 !(%s) 无法生成安全正则", groupName, name, strings.Join(na, " & ")))
		}
	}

	var matchRegex string
	switch {
	case len(negLookaheads) == 0 && posExpr == "":
		matchRegex = ""
	case len(negLookaheads) == 0:
		matchRegex = wrapCaseInsensitiveDotAll(posExpr)
	case posExpr == "":
		matchRegex = "(?is)^" + strings.Join(negLookaheads, "")
	default:
		matchRegex = "(?is)^" + strings.Join(negLookaheads, "") + ".*(?:" + posExpr + ")"
	}

	if matchRegex != "" {
		if _, err := CompileSafeRegex(matchRegex); err == nil {
			tier.MatchRegex = matchRegex
		} else if posExpr != "" {
			fallback := wrapCaseInsensitiveDotAll(posExpr)
			if _, ferr := CompileSafeRegex(fallback); ferr == nil {
				tier.MatchRegex = fallback
			}
			warns = append(warns, fmt.Sprintf("规则组 %q 档位 %q 组合匹配正则未通过安全守卫（%v），已保守回退", groupName, name, err))
		} else {
			warns = append(warns, fmt.Sprintf("规则组 %q 档位 %q 局部排除正则未通过安全守卫（%v），已跳过", groupName, name, err))
		}
	}

	return tier, warns
}

func buildConjunctionMatchPattern(ids []string, customMap map[string]LegacyCustomRule) (string, bool) {
	if len(ids) < 2 || len(ids) > maxNegAndTerms {
		return "", false
	}
	pats := make([]string, 0, len(ids))
	for _, id := range ids {
		p, ok := featureRegexForID(id, customMap)
		if !ok {
			return "", false
		}
		pats = append(pats, p)
	}
	return combinePositivePatternsAND(pats)
}

func buildNegAndLookahead(ids []string, customMap map[string]LegacyCustomRule) (string, bool) {
	if len(ids) < 2 || len(ids) > maxNegAndTerms {
		return "", false
	}
	var b strings.Builder
	b.WriteString("(?!")
	for _, id := range ids {
		p, ok := featureRegexForID(id, customMap)
		if !ok {
			return "", false
		}
		b.WriteString("(?=.*(?:")
		b.WriteString(p)
		b.WriteString("))")
	}
	b.WriteByte(')')
	cand := "(?is)^" + b.String()
	if _, err := CompileSafeRegex(cand); err != nil {
		return "", false
	}
	return b.String(), true
}

func combinePositivePatternsAND(pats []string) (string, bool) {
	if len(pats) == 0 {
		return "", false
	}
	if len(pats) == 1 {
		return pats[0], true
	}
	// 使用锚定开头的零宽正向前瞻组合合取条件，既确保相邻词元（如 REMUX.DV5）不互相抢吃分隔符、
	// 支持跨行与任意词序，又避免正则引擎逐字符滑窗重试；项数上限 maxNegAndTerms=3 确保通配符计数安全。
	var b strings.Builder
	b.WriteString("(?is)^")
	for _, p := range pats {
		b.WriteString("(?=.*(?:")
		b.WriteString(p)
		b.WriteString("))")
	}
	cand := b.String()
	if len(cand) <= MaxRegexPatternLength {
		if _, err := CompileSafeRegex(cand); err == nil {
			return cand, true
		}
	}
	// 若自定义正则内部含额外通配符导致 PCRE 计数触及守卫，对两项 RE2 兼容片段回退至纯 RE2 双向合取
	if len(pats) == 2 && isRE2Pattern(pats[0]) && isRE2Pattern(pats[1]) {
		re2Cand := fmt.Sprintf("(?is)(?:(?:%s).*(?:%s)|(?:%s).*(?:%s))", pats[0], pats[1], pats[1], pats[0])
		if len(re2Cand) <= MaxRegexPatternLength {
			if _, err := CompileSafeRegex(re2Cand); err == nil {
				return re2Cand, true
			}
		}
	}
	return "", false
}

func isRE2Pattern(pat string) bool {
	_, err := syntax.Parse(pat, syntax.Perl)
	return err == nil
}

func wrapCaseInsensitivePattern(pat string) string {
	trimmed := strings.TrimSpace(pat)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "(?i)") || strings.HasPrefix(trimmed, "(?is)") || strings.HasPrefix(trimmed, "(?si)") {
		return trimmed
	}
	return "(?i)" + trimmed
}

func wrapCaseInsensitiveDotAll(pat string) string {
	trimmed := strings.TrimSpace(pat)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "(?is)") || strings.HasPrefix(trimmed, "(?si)") {
		return trimmed
	}
	return "(?is)" + trimmed
}

// featureRegexForID 返回内建规则 ID 或自定义规则 ID 的零无界量词安全原子正则片段（不含顶层 (?i)）。
func featureRegexForID(id string, customMap map[string]LegacyCustomRule) (string, bool) {
	up := strings.ToUpper(strings.TrimSpace(id))
	switch up {
	// 编码
	case "AV1":
		return `(?:^|[^A-Za-z0-9])AV1(?:$|[^A-Za-z0-9])`, true
	case "H264", "AVC", "X264":
		return `(?:^|[^A-Za-z0-9])(?:[HhXx][._\-]?264|AVC)(?:$|[^A-Za-z0-9])`, true
	case "H265", "HEVC", "X265":
		return `(?:^|[^A-Za-z0-9])(?:[HhXx][._\-]?265|HEVC)(?:$|[^A-Za-z0-9])`, true
	case "VP9":
		return `(?:^|[^A-Za-z0-9])VP9(?:$|[^A-Za-z0-9])`, true

	// 动态范围 / HDR / 杜比视界
	case "HDR", "HDR10":
		return `(?:^|[^A-Za-z0-9])(?:HDR10\+|HDR10P(?:lus)?|HDR10|HDR[\s._\-]?Vivid|HDR)(?:$|[^A-Za-z0-9])|菁彩HDR`, true
	case "HDR10+", "HDR10P", "HDR10PLUS":
		return `(?:^|[^A-Za-z0-9])(?:HDR10\+|HDR10P(?:lus)?)(?:$|[^A-Za-z0-9])`, true
	case "HDRVIVID":
		return `(?:^|[^A-Za-z0-9])HDR[\s._\-]?Vivid(?:$|[^A-Za-z0-9])|菁彩HDR`, true
	case "HLG":
		return `(?:^|[^A-Za-z0-9])HLG(?:$|[^A-Za-z0-9])`, true
	case "EDR":
		return `(?:^|[^A-Za-z0-9])EDR(?:$|[^A-Za-z0-9])`, true
	case "SDR":
		return `(?:^|[^A-Za-z0-9])SDR(?:$|[^A-Za-z0-9])`, true
	case "DOLBY", "DV", "DOVI":
		return `(?:^|[^A-Za-z0-9])(?:Dolby[\s._\-]?Vision|DOVI|DV(?:P?[578])?)(?:$|[^A-Za-z0-9])|(?:^|[^A-Za-z0-9])DVHDR|杜比[视視]界`, true
	case "DVP8":
		return `(?:^|[^A-Za-z0-9])(?:DVP8|DV[\s._\-]?P?8(?:\.[014])?|Profile[\s._\-]?8(?:\.[014])?|dv(?:he|h1)[._\-]08)(?:$|[^A-Za-z0-9])|(?:单层|單層)[\s._/\-]?(?:杜比|DV|DoVi)`, true
	case "DVP7":
		return `(?:^|[^A-Za-z0-9])(?:DVP7|DV[\s._\-]?P?7(?:\.6)?|Profile[\s._\-]?7(?:\.6)?|dv(?:he|h1)[._\-]07|BL\+EL\+RPU)(?:$|[^A-Za-z0-9])|(?:双层|雙層)[\s._/\-]?(?:杜比|DV|DoVi)`, true
	case "DVP5":
		return `(?:^|[^A-Za-z0-9])(?:DVP5|DV[\s._\-]?P?5(?:\.0)?|Profile[\s._\-]?5(?:\.0)?|dv(?:he|h1)[._\-]05)(?:$|[^A-Za-z0-9])`, true

	// 字幕 / 音轨 / 其他内建特征（均避免无界量词且带否定前缀后顾防护）
	case "CNSUB":
		return `(?<!(?:无|無|非|不含|没有|沒有|未带|未帶|未含|缺|禁))(?<!(?:无|無|非|不含|没有|沒有)\s)(?:[中繁简](?:/|\s|\\|\|)?[繁简英粤]|[英繁简](?:/|\s|\\|\|)?[中繁简]|繁體|简体|簡體|中文|中字|简中|繁中|简日|繁日|简繁|簡繁|繁体|双语字幕|雙語字幕|内封中字|內封中字|内嵌中字|內嵌中字)|(?:^|[^A-Za-z0-9])(?<!(?:no|not|non)[\s._\-]|无|無|不含)(?:chs|cht|jpsc|jptc|big5|zh[-._]?(?:cn|tw|hans|hant))(?:$|[^A-Za-z0-9])`, true
	case "CNVOI":
		return `(?<!(?:无|無|非|不含|没有|沒有|缺|禁))(?<!(?:无|無|非|不含|没有|沒有)\s)(?:[国國][语語]配音|[国國]配|[国國][语語])|(?:^|[^A-Za-z0-9])(?<!(?:no|not|non)[\s._\-])Mandarin(?:$|[^A-Za-z0-9])`, true
	case "HKVOI":
		return `(?<!(?:无|無|非|不含|没有|沒有|缺|禁))(?:粤语配音|粤语|粵語配音|粵語|粤配|粵配)|(?:^|[^A-Za-z0-9])Cantonese(?:$|[^A-Za-z0-9])`, true
	case "SPECSUB":
		return `(?<!(?:无|無|非|不含|没有|沒有|缺|禁))(?:特效字幕|(?:简繁|简体|簡體|繁体|繁體|双语|雙語|中英)特效)`, true
	case "ATMOS":
		return `(?:^|[^A-Za-z0-9])(?:(?:Dolby[\s.+]?Atmos|Atmos)(?:$|[^A-Za-z0-9])|DDPA(?:$|[^A-Za-z]))|杜比全景[声聲]`, true
	case "60FPS":
		return `(?:^|[^A-Za-z0-9])60fps(?:$|[^A-Za-z0-9])|(?:\D|^)60帧`, true
	case "3D":
		return `(?:^|[^A-Za-z0-9])3D(?:$|[^A-Za-z0-9])`, true
	case "DIY":
		return `(?:^|[^A-Za-z0-9])DIY(?:$|[^A-Za-z0-9])`, true

	// 分辨率与片源（用于复合取反如 !(REMUX & DVP5) 或局部排除）
	case "4K", "2160P":
		return `(?:^|[^A-Za-z0-9])(?:2160p|4K|UHD|4320p|8K)(?:$|[^A-Za-z0-9])`, true
	case "1440P":
		return `(?:^|[^A-Za-z0-9])(?:1440[pi]|2560x1440)(?:$|[^A-Za-z0-9])`, true
	case "1080P":
		return `(?:^|[^A-Za-z0-9])1080[pi](?:$|[^A-Za-z0-9])`, true
	case "720P":
		return `(?:^|[^A-Za-z0-9])720[pi](?:$|[^A-Za-z0-9])`, true
	case "540P":
		return `(?:^|[^A-Za-z0-9])540[pi](?:$|[^A-Za-z0-9])`, true
	case "480P", "576P", "SD":
		return `(?:^|[^A-Za-z0-9])(?:480[pi]|576[pi]|SD)(?:$|[^A-Za-z0-9])`, true
	case "360P":
		return `(?:^|[^A-Za-z0-9])360[pi](?:$|[^A-Za-z0-9])`, true
	case "REMUX":
		return `(?:^|[^A-Za-z0-9])(?:BD)?REMUX(?:$|[^A-Za-z0-9])`, true
	case "BLU", "BLURAY":
		return `(?:^|[^A-Za-z0-9])(?:UHD[\s._\-]?)?Blu[\s._\-]?Ray(?:$|[^A-Za-z0-9])`, true
	case "WEBDL", "WEB-DL", "PUREWEBDL", "PURE_WEBDL":
		return `(?:^|[^A-Za-z0-9])WEB[\s._\-]?DL(?:$|[^A-Za-z0-9])`, true
	case "WEBRIP":
		return `(?:^|[^A-Za-z0-9])WEB[\s._\-]?Rip(?:$|[^A-Za-z0-9])`, true
	case "BDRIP", "BRRIP":
		return `(?:^|[^A-Za-z0-9])B[DR][\s._\-]?Rip(?:$|[^A-Za-z0-9])`, true
	case "HDTV":
		return `(?:^|[^A-Za-z0-9])HDTV(?:$|[^A-Za-z0-9])`, true
	case "DVD":
		return `(?:^|[^A-Za-z0-9])(?:DVD[59]?|VIDEO_TS)(?:$|[^A-Za-z0-9])`, true
	case "DVDRIP":
		return `(?:^|[^A-Za-z0-9])DVD[\s._\-]?Rip(?:$|[^A-Za-z0-9])`, true
	case "HDDVD":
		return `(?:^|[^A-Za-z0-9])HD[\s._\-]?DVD(?:$|[^A-Za-z0-9])`, true
	case "TVRIP":
		return `(?:^|[^A-Za-z0-9])TV[\s._\-]?Rip(?:$|[^A-Za-z0-9])`, true
	case "HDRIP":
		return `(?:^|[^A-Za-z0-9])HD[\s._\-]?Rip(?:$|[^A-Za-z0-9])`, true
	case "CAM", "TS", "TC", "SCR":
		return `(?:^|[^A-Za-z0-9])(?:HD)?(?:CAM|TS|TC|SCR|TELESYNC|TELECINE)(?:$|[^A-Za-z0-9])`, true
	}

	if cr, ok := customMap[up]; ok {
		if inc := strings.TrimSpace(cr.Include); inc != "" {
			return inc, true
		}
	}
	return "", false
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalStringSlicesFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func equalNegAndSlices(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equalStringSlices(a[i], b[i]) {
			return false
		}
	}
	return true
}

func unionUniqueStrs(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, s := range b {
		out = appendUniqueStr(out, s)
	}
	return out
}

func unionUniqueStrsExact(a, b []string) []string {
	out := append([]string(nil), a...)
	seen := make(map[string]struct{}, len(out))
	for _, s := range out {
		seen[s] = struct{}{}
	}
	for _, s := range b {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
