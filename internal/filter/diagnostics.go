package filter

import (
	"fmt"
	"sort"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// FilterDiagnosticSeverity 定义过滤规则体检问题严重级别。
type FilterDiagnosticSeverity string

const (
	DiagnosticSeverityError   FilterDiagnosticSeverity = "error"
	DiagnosticSeverityWarning FilterDiagnosticSeverity = "warning"
	DiagnosticSeverityInfo    FilterDiagnosticSeverity = "info"
)

// FilterDiagnosticIssue 描述单条静态体检检出的规则冲突、重复或潜在误拦隐患。
type FilterDiagnosticIssue struct {
	Code           string                   `json:"code"`
	Severity       FilterDiagnosticSeverity `json:"severity"`
	Profile        string                   `json:"profile"`
	RelatedProfile string                   `json:"related_profile,omitempty"`
	Scope          string                   `json:"scope"` // L1 | L2 | L3 | Routing
	Title          string                   `json:"title"`
	Detail         string                   `json:"detail"`
	Suggestion     string                   `json:"suggestion,omitempty"`
}

// FilterDiagnosticSummary 汇总本次体检的统计计数。
type FilterDiagnosticSummary struct {
	Total        int `json:"total"`
	Errors       int `json:"errors"`
	Warnings     int `json:"warnings"`
	Infos        int `json:"infos"`
	ProfileCount int `json:"profile_count"`
	EnabledCount int `json:"enabled_count"`
}

// FilterDiagnosticReport 是过滤规则组静态冲突体检的完整输出报告。
type FilterDiagnosticReport struct {
	Summary FilterDiagnosticSummary `json:"summary"`
	Issues  []FilterDiagnosticIssue `json:"issues"`
}

// DiagnoseStructuredFilterProfiles 对一组三层过滤规则组执行全面静态体检，
// 识别前置门禁冲突、L1 封死 L2 档位、同组档位前序遮蔽、排除正则与结构化屏蔽重复、
// 高误杀 DIY 正则、分类路由重叠、非法体积/正则以及悬空自定义规则引用。
func DiagnoseStructuredFilterProfiles(
	profiles []domain.StructuredFilterProfile,
	customRules []domain.CustomFilterRule,
) FilterDiagnosticReport {
	report := FilterDiagnosticReport{
		Summary: FilterDiagnosticSummary{
			ProfileCount: len(profiles),
		},
		Issues: make([]FilterDiagnosticIssue, 0),
	}

	validRuleIDs := make(map[string]struct{}, len(customRules))
	for _, r := range customRules {
		if id := strings.TrimSpace(r.ID); id != "" {
			validRuleIDs[id] = struct{}{}
		}
	}

	addIssue := func(issue FilterDiagnosticIssue) {
		report.Issues = append(report.Issues, issue)
		report.Summary.Total++
		switch issue.Severity {
		case DiagnosticSeverityError:
			report.Summary.Errors++
		case DiagnosticSeverityWarning:
			report.Summary.Warnings++
		default:
			report.Summary.Infos++
		}
	}

	// 0. 收集启用前置规则组与名称唯一性检查
	seenNames := make(map[string]string, len(profiles))
	enabledPreFilters := make([]domain.StructuredFilterProfile, 0)
	for idx, p := range profiles {
		name := strings.TrimSpace(p.Name)
		displayName := name
		if displayName == "" {
			displayName = fmt.Sprintf("第 %d 条未命名规则组", idx+1)
			addIssue(FilterDiagnosticIssue{
				Code:       "EMPTY_PROFILE_NAME",
				Severity:   DiagnosticSeverityError,
				Profile:    displayName,
				Scope:      "Routing",
				Title:      "规则组名称为空",
				Detail:     fmt.Sprintf("第 %d 条规则组未填写名称，保存或路由引用时将失败。", idx+1),
				Suggestion: "请为该规则组填写唯一的中文或英文名称。",
			})
		} else {
			low := strings.ToLower(name)
			if prev, dup := seenNames[low]; dup {
				addIssue(FilterDiagnosticIssue{
					Code:           "DUPLICATE_PROFILE_NAME",
					Severity:       DiagnosticSeverityError,
					Profile:        name,
					RelatedProfile: prev,
					Scope:          "Routing",
					Title:          "规则组名称重复",
					Detail:         fmt.Sprintf("规则组「%s」与「%s」重名（不区分大小写），引擎加载时后一条会被忽略。", name, prev),
					Suggestion:     "重命名或合并其中一条规则组。",
				})
			} else {
				seenNames[low] = name
			}
		}
		if p.Enabled {
			report.Summary.EnabledCount++
			if isPreFilterProfile(p) {
				enabledPreFilters = append(enabledPreFilters, p)
			}
		}
	}

	// 1. 逐规则组深度静态体检
	for idx, p := range profiles {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = fmt.Sprintf("第 %d 条未命名规则组", idx+1)
		}
		isPre := isPreFilterProfile(p)

		// 1a. L1 体积区间合法性
		if p.L1.MinSizeGBPerEpisode > 0 && p.L1.MaxSizeGBPerEpisode > 0 && p.L1.MinSizeGBPerEpisode > p.L1.MaxSizeGBPerEpisode {
			addIssue(FilterDiagnosticIssue{
				Code:       "INVALID_SIZE_RANGE",
				Severity:   DiagnosticSeverityError,
				Profile:    name,
				Scope:      "L1",
				Title:      "L1 单集体积上下限倒挂",
				Detail:     fmt.Sprintf("最小体积 %.2f GB 大于最大体积 %.2f GB，所有种子均无法通过。", p.L1.MinSizeGBPerEpisode, p.L1.MaxSizeGBPerEpisode),
				Suggestion: "调小最小体积或增大最大体积上限。",
			})
		}

		// 1b. L1/L2/L3 正则合法性与 ReDoS 体检
		checkRegex := func(scope, fieldLabel, pat string) {
			trimmed := strings.TrimSpace(pat)
			if trimmed == "" {
				return
			}
			if _, err := CompileSafeRegex(trimmed); err != nil {
				addIssue(FilterDiagnosticIssue{
					Code:       "INVALID_REGEX",
					Severity:   DiagnosticSeverityError,
					Profile:    name,
					Scope:      scope,
					Title:      fieldLabel + "正则表达式无效或存在高耗时风险",
					Detail:     fmt.Sprintf("表达式 %q 校验未通过：%v", trimmed, err),
					Suggestion: "修正正则语法或避免嵌套回溯量词。",
				})
			}
		}
		for _, pat := range p.L1.IncludePatterns {
			checkRegex("L1", "L1 必含正则", pat)
		}
		for _, pat := range p.L1.ExcludePatterns {
			checkRegex("L1", "L1 排除正则", pat)
		}
		for tIdx, tier := range p.L2Tiers {
			checkRegex("L2", fmt.Sprintf("L2 档位「%s」", tierDisplayName(tier, tIdx)), tier.MatchRegex)
		}
		for wIdx, w := range p.L3Weights {
			label := strings.TrimSpace(w.Label)
			if label == "" {
				label = fmt.Sprintf("权重项 #%d", wIdx+1)
			}
			checkRegex("L3", "L3 "+label, w.Regex)
		}

		// 1c. 悬空自定义规则 ID 引用
		checkCustomRuleRef := func(scope, fieldLabel, rid string) {
			trimmed := strings.TrimSpace(rid)
			if trimmed == "" {
				return
			}
			if _, ok := validRuleIDs[trimmed]; !ok {
				addIssue(FilterDiagnosticIssue{
					Code:       "MISSING_CUSTOM_RULE",
					Severity:   DiagnosticSeverityError,
					Profile:    name,
					Scope:      scope,
					Title:      fieldLabel + "引用了不存在的自定义规则",
					Detail:     fmt.Sprintf("自定义规则 ID %q 已不存在，保存配置时会被拦截。", trimmed),
					Suggestion: "移除该失效引用，或重新创建对应自定义规则。",
				})
			}
		}
		for _, rid := range p.L1.IncludeRuleIDs {
			checkCustomRuleRef("L1", "L1 必含规则", rid)
		}
		for _, rid := range p.L1.ExcludeRuleIDs {
			checkCustomRuleRef("L1", "L1 排除规则", rid)
		}
		for tIdx, tier := range p.L2Tiers {
			for _, rid := range tier.CustomRuleIDs {
				checkCustomRuleRef("L2", fmt.Sprintf("L2 档位「%s」", tierDisplayName(tier, tIdx)), rid)
			}
		}
		for wIdx, w := range p.L3Weights {
			rid := strings.TrimSpace(w.RuleID)
			if rid == "" {
				feat := strings.TrimSpace(w.Feature)
				if len(feat) >= 5 && strings.EqualFold(feat[:5], "rule:") {
					rid = strings.TrimSpace(feat[5:])
				}
			}
			if rid != "" {
				label := strings.TrimSpace(w.Label)
				if label == "" {
					label = fmt.Sprintf("权重项 #%d", wIdx+1)
				}
				checkCustomRuleRef("L3", "L3 "+label, rid)
			}
		}

		// 以下冲突与效率体检仅针对启用中的规则组展开，避免对已停用草稿制造噪音
		if !p.Enabled {
			continue
		}

		// 计算会叠加在当前规则组之前的启用前置规则组
		var applicablePre []domain.StructuredFilterProfile
		if !isPre {
			pMedia := normalizeProfileMediaType(p.MediaType)
			for _, pre := range enabledPreFilters {
				if strings.EqualFold(strings.TrimSpace(pre.Name), name) {
					continue
				}
				preMedia := normalizeProfileMediaType(pre.MediaType)
				if preMedia == "" || pMedia == "" || preMedia == pMedia {
					applicablePre = append(applicablePre, pre)
				}
			}
		}

		// 1d. 前置门禁与后续业务规则组的字幕/国语冲突与重复约束检测
		if !isPre {
			for _, pre := range applicablePre {
				if pre.L1.RequireChineseSub {
					if p.L1.RequireChineseSub {
						addIssue(FilterDiagnosticIssue{
							Code:           "PREFILTER_GATE_REDUNDANT",
							Severity:       DiagnosticSeverityInfo,
							Profile:        name,
							RelatedProfile: pre.Name,
							Scope:          "L1",
							Title:          "「必须中字」与前置门禁重复",
							Detail:         fmt.Sprintf("前置规则组「%s」已开启「必须中文字幕」，本规则组再次开启属于重复约束。", pre.Name),
							Suggestion:     "若希望不同分类按需控制中字门槛，建议关闭前置门禁的中字开关，改由各外语分类单独开启。",
						})
					} else if isDomesticOrChineseProfile(p) {
						addIssue(FilterDiagnosticIssue{
							Code:           "PREFILTER_SUB_CONFLICT",
							Severity:       DiagnosticSeverityWarning,
							Profile:        name,
							RelatedProfile: pre.Name,
							Scope:          "L1",
							Title:          "前置「必须中字」可能误拦华语 / 国产资源",
							Detail:         fmt.Sprintf("前置规则组「%s」开启了全局「必须中文字幕」，会叠加作用于「%s」，导致未显式标注「中字」的国语华语片、国产剧或国漫被一刀切拦截。", pre.Name, name),
							Suggestion:     "关闭前置规则组的「必须中文字幕」，仅在欧美/日韩等外语规则组中开启。",
						})
					}
				}
				if pre.L1.RequireMandarin {
					if p.L1.RequireMandarin {
						addIssue(FilterDiagnosticIssue{
							Code:           "PREFILTER_GATE_REDUNDANT",
							Severity:       DiagnosticSeverityInfo,
							Profile:        name,
							RelatedProfile: pre.Name,
							Scope:          "L1",
							Title:          "「必须国语」与前置门禁重复",
							Detail:         fmt.Sprintf("前置规则组「%s」已开启「必须国语音轨」，本规则组重复开启该门禁。", pre.Name),
							Suggestion:     "保留其中一处即可。",
						})
					} else if isForeignProfile(p) {
						addIssue(FilterDiagnosticIssue{
							Code:           "PREFILTER_MANDARIN_CONFLICT",
							Severity:       DiagnosticSeverityWarning,
							Profile:        name,
							RelatedProfile: pre.Name,
							Scope:          "L1",
							Title:          "前置「必须国语」会拦截外语原声资源",
							Detail:         fmt.Sprintf("前置规则组「%s」开启了「必须国语音轨」，会拦截「%s」下绝大多数外语原声种子。", pre.Name, name),
							Suggestion:     "关闭前置规则组的「必须国语音轨」，仅在确实需要配音的分类规则组中开启。",
						})
					}
				}
			}
		}

		// 汇总当前生效的 L1 屏蔽集合（自身 + 适用前置），同时保留来源用于可读提示
		blockedRes := make(map[resTokenKind]string)
		blockedSrc := make(map[sourceTokenKind]string)
		blockDVP5Source := ""
		registerL1 := func(srcName string, gates domain.L1HardGates) {
			for _, r := range gates.BlockedResolutions {
				tok := classifyResToken(r)
				if tok.kind != resCustom {
					if _, exists := blockedRes[tok.kind]; !exists {
						blockedRes[tok.kind] = srcName
					}
				}
			}
			for _, s := range gates.BlockedSources {
				tok := classifySourceToken(s)
				if tok.kind != srcCustom {
					if _, exists := blockedSrc[tok.kind]; !exists {
						blockedSrc[tok.kind] = srcName
					}
				}
			}
			if gates.BlockDVP5 && blockDVP5Source == "" {
				blockDVP5Source = srcName
			}
		}
		registerL1(name, p.L1)
		for _, pre := range applicablePre {
			registerL1(pre.Name, pre.L1)
		}

		// 1e. L1 排除正则与结构化屏蔽重复 / 高误杀 DIY 正则检测
		redundantMap := make(map[string]string) // token -> description
		riskyDIYHits := make([]string, 0)
		for _, pat := range p.L1.ExcludePatterns {
			for _, alt := range splitTopLevelAlternations(pat) {
				cleanAlt := stripRegexAnchorsAndInlineFlags(alt)
				if cleanAlt == "" {
					continue
				}
				if isRiskyDIYExcludeToken(cleanAlt) {
					riskyDIYHits = append(riskyDIYHits, cleanAlt)
				}
				if desc, ok := matchRedundantExcludeToken(cleanAlt, blockedSrc, blockedRes); ok {
					redundantMap[cleanAlt] = desc
				}
			}
		}
		if len(redundantMap) > 0 {
			tokens := make([]string, 0, len(redundantMap))
			for tok := range redundantMap {
				tokens = append(tokens, tok)
			}
			sort.Strings(tokens)
			samples := make([]string, 0, min(6, len(tokens)))
			for _, tok := range tokens[:min(6, len(tokens))] {
				samples = append(samples, fmt.Sprintf("%s（%s）", tok, redundantMap[tok]))
			}
			addIssue(FilterDiagnosticIssue{
				Code:       "REDUNDANT_EXCLUDE_REGEX",
				Severity:   DiagnosticSeverityWarning,
				Profile:    name,
				Scope:      "L1",
				Title:      "排除正则与结构化屏蔽项重复",
				Detail:     fmt.Sprintf("L1 排除正则中的词元已由结构化屏蔽项覆盖：%s。", strings.Join(samples, "、")),
				Suggestion: "移除排除正则中重复的片源/分辨率词元，统一由结构化勾选维护。",
			})
		}
		if len(riskyDIYHits) > 0 {
			sort.Strings(riskyDIYHits)
			addIssue(FilterDiagnosticIssue{
				Code:       "RISKY_DIY_REGEX",
				Severity:   DiagnosticSeverityWarning,
				Profile:    name,
				Scope:      "L1",
				Title:      "排除正则含易误杀压制种的 DIY 关键词",
				Detail:     fmt.Sprintf("检测到排除词元 %s；许多高质量压制种会在副标题注明「源自原盘DIY / DIY简繁字幕」，正则匹配容易误伤正常压制种。", strings.Join(dedupeStrings(riskyDIYHits), "、")),
				Suggestion: "如需排除蓝光原盘，请优先在 L1「屏蔽片源」勾选 BLU（蓝光原盘），而非用正则拦截原盘DIY字样。",
			})
		}

		// 1f. 非前置规则组 L2 档位体检：空档位、被 L1 封死、前序档位遮蔽
		if !isPre {
			if len(p.L2Tiers) == 0 {
				addIssue(FilterDiagnosticIssue{
					Code:       "EMPTY_L2_TIERS",
					Severity:   DiagnosticSeverityInfo,
					Profile:    name,
					Scope:      "L2",
					Title:      "未配置 L2 品质分档",
					Detail:     fmt.Sprintf("规则组「%s」没有定义任何 L2 品质分档，候选种子将无法按画质档次执行跨档洗版。", name),
					Suggestion: "建议至少配置 1 个画质档位及兜底档。",
				})
			}

			for tIdx, tier := range p.L2Tiers {
				tName := tierDisplayName(tier, tIdx)

				// 分辨率冲突检查
				if len(tier.Resolutions) > 0 {
					var blockedList []string
					var sources []string
					for _, r := range tier.Resolutions {
						tok := classifyResToken(r)
						if tok.kind == resCustom {
							continue
						}
						if src, blocked := blockedRes[tok.kind]; blocked {
							blockedList = append(blockedList, r)
							sources = append(sources, src)
						}
					}
					if len(blockedList) > 0 {
						sev := DiagnosticSeverityWarning
						title := fmt.Sprintf("L2 档位「%s」部分分辨率被 L1 屏蔽", tName)
						if len(blockedList) == len(tier.Resolutions) {
							sev = DiagnosticSeverityError
							title = fmt.Sprintf("L2 档位「%s」被 L1 分辨率屏蔽完全封死", tName)
						}
						rel := firstOtherProfile(sources, name)
						addIssue(FilterDiagnosticIssue{
							Code:           "TIER_BLOCKED_BY_L1",
							Severity:       sev,
							Profile:        name,
							RelatedProfile: rel,
							Scope:          "L2",
							Title:          title,
							Detail:         fmt.Sprintf("档位要求的分辨率 %s 已被规则组「%s」的 L1 屏蔽，命中候选无法进入此档。", strings.Join(blockedList, "/"), strings.Join(dedupeStrings(sources), "、")),
							Suggestion:     "取消对应 L1 分辨率屏蔽，或从该 L2 档位移除被屏蔽分辨率。",
						})
					}
				}

				// 片源冲突检查
				if len(tier.Sources) > 0 {
					var blockedList []string
					var sources []string
					for _, s := range tier.Sources {
						tok := classifySourceToken(s)
						if tok.kind == srcCustom {
							continue
						}
						if src, blocked := blockedSrc[tok.kind]; blocked {
							blockedList = append(blockedList, s)
							sources = append(sources, src)
						}
					}
					if len(blockedList) > 0 {
						sev := DiagnosticSeverityWarning
						title := fmt.Sprintf("L2 档位「%s」部分片源被 L1 屏蔽", tName)
						if len(blockedList) == len(tier.Sources) {
							sev = DiagnosticSeverityError
							title = fmt.Sprintf("L2 档位「%s」被 L1 片源屏蔽完全封死", tName)
						}
						rel := firstOtherProfile(sources, name)
						addIssue(FilterDiagnosticIssue{
							Code:           "TIER_BLOCKED_BY_L1",
							Severity:       sev,
							Profile:        name,
							RelatedProfile: rel,
							Scope:          "L2",
							Title:          title,
							Detail:         fmt.Sprintf("档位要求的片源 %s 已被规则组「%s」的 L1 屏蔽，命中候选无法进入此档。", strings.Join(blockedList, "/"), strings.Join(dedupeStrings(sources), "、")),
							Suggestion:     "取消对应 L1 片源屏蔽，或调整该 L2 档位片源范围。",
						})
					}
				}

				// DVP5 冲突检查
				if blockDVP5Source != "" && len(tier.Dynamic) > 0 {
					allDVP5 := true
					for _, d := range tier.Dynamic {
						if classifyDynamicToken(d) != dynDVP5 {
							allDVP5 = false
							break
						}
					}
					if allDVP5 {
						rel := ""
						if blockDVP5Source != name {
							rel = blockDVP5Source
						}
						addIssue(FilterDiagnosticIssue{
							Code:           "TIER_BLOCKED_BY_L1",
							Severity:       DiagnosticSeverityError,
							Profile:        name,
							RelatedProfile: rel,
							Scope:          "L2",
							Title:          fmt.Sprintf("L2 档位「%s」仅匹配 DVP5 但已被 L1 禁用", tName),
							Detail:         fmt.Sprintf("规则组「%s」已开启「屏蔽杜比视界 Profile 5」，导致该档位永不可达。", blockDVP5Source),
							Suggestion:     "关闭「屏蔽 DVP5」或将该档位调整为 DVP8 / HDR10。",
						})
					}
				}

				// 同组前序档位遮蔽检测（仅当 prev 无自定义正则与自定义规则 ID，确保零误报）
				for prevIdx := 0; prevIdx < tIdx; prevIdx++ {
					prev := p.L2Tiers[prevIdx]
					if tierSubsumes(prev, tier) {
						addIssue(FilterDiagnosticIssue{
							Code:       "TIER_SHADOWED_BY_PREV",
							Severity:   DiagnosticSeverityWarning,
							Profile:    name,
							Scope:      "L2",
							Title:      fmt.Sprintf("L2 档位「%s」被前序档位遮蔽", tName),
							Detail:     fmt.Sprintf("排在前面的档位「%s」条件范围更宽且无附加正则限制，所有符合「%s」的种子都会先被前者接管，后者永不命中。", tierDisplayName(prev, prevIdx), tName),
							Suggestion: "将条件更精细的档位上移到宽泛档位之前，或合并重复档位。",
						})
						break
					}
				}
			}
		}
	}

	// 2. 跨规则组自动分类路由重叠体检（仅检查启用中的非前置规则组）
	type routeKey struct {
		mediaType domain.MediaType
		category  string
	}
	routeOwners := make(map[routeKey]string)
	for _, p := range profiles {
		if !p.Enabled || isPreFilterProfile(p) {
			continue
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		cats := domain.SplitProfileCategories(p.Category)
		if len(cats) == 0 {
			continue
		}
		mt := normalizeProfileMediaType(p.MediaType)
		mediaScopes := []domain.MediaType{mt}
		if mt == "" {
			mediaScopes = []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeTV}
		}
		var overlapped []string
		var ownerNames []string
		for _, c := range cats {
			lowCat := strings.ToLower(c)
			for _, ms := range mediaScopes {
				rk := routeKey{mediaType: ms, category: lowCat}
				if prevOwner, exists := routeOwners[rk]; exists && prevOwner != name {
					overlapped = append(overlapped, c)
					ownerNames = append(ownerNames, prevOwner)
				} else if !exists {
					routeOwners[rk] = name
				}
			}
		}
		if len(overlapped) > 0 {
			uniqCats := dedupeStrings(overlapped)
			uniqOwners := dedupeStrings(ownerNames)
			addIssue(FilterDiagnosticIssue{
				Code:           "CATEGORY_ROUTING_OVERLAP",
				Severity:       DiagnosticSeverityWarning,
				Profile:        name,
				RelatedProfile: uniqOwners[0],
				Scope:          "Routing",
				Title:          "二级分类自动路由与其他规则组重叠",
				Detail:         fmt.Sprintf("分类「%s」已被排在前面的规则组「%s」接管，按二级分类自动路由时本规则组不会生效。", strings.Join(uniqCats, "、"), strings.Join(uniqOwners, "、")),
				Suggestion:     "从其中一条规则组移除重叠分类，或调整规则组先后顺序。",
			})
		}
	}

	// 按严重度（error > warning > info）稳定排序
	severityRank := func(s FilterDiagnosticSeverity) int {
		switch s {
		case DiagnosticSeverityError:
			return 0
		case DiagnosticSeverityWarning:
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(report.Issues, func(i, j int) bool {
		return severityRank(report.Issues[i].Severity) < severityRank(report.Issues[j].Severity)
	})
	return report
}

func tierDisplayName(tier domain.L2QualityTier, idx int) string {
	if n := strings.TrimSpace(tier.Name); n != "" {
		return n
	}
	return fmt.Sprintf("Tier %d", idx)
}

func firstOtherProfile(sources []string, self string) string {
	for _, s := range sources {
		if s != "" && s != self {
			return s
		}
	}
	return ""
}

func isDomesticOrChineseProfile(p domain.StructuredFilterProfile) bool {
	hay := strings.ToLower(p.Name + " " + p.Category)
	for _, kw := range []string{"华语", "華語", "国产", "國產", "国漫", "國漫", "国综", "國綜", "中剧", "港剧", "台剧"} {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	return false
}

func isForeignProfile(p domain.StructuredFilterProfile) bool {
	hay := strings.ToLower(p.Name + " " + p.Category)
	for _, kw := range []string{"欧美", "歐美", "日韩", "日韓", "日番", "外语", "外語", "美剧", "英剧", "韩剧", "日剧"} {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	return false
}

// tierSubsumes 判断前序档位 prev 是否在所有结构化维度上完全包含后续档位 next（prev 命中集合 ⊇ next 命中集合）。
// 若 prev 带 MatchRegex 或 CustomRuleIDs，无法做严格包含判定，保守返回 false 避免误报。
func tierSubsumes(prev, next domain.L2QualityTier) bool {
	if strings.TrimSpace(prev.MatchRegex) != "" || len(prev.CustomRuleIDs) > 0 {
		return false
	}
	if !resSetSubsumes(prev.Resolutions, next.Resolutions) {
		return false
	}
	if !sourceSetSubsumes(prev.Sources, next.Sources) {
		return false
	}
	if !codecSetSubsumes(prev.VideoCodecs, next.VideoCodecs) {
		return false
	}
	if !dynamicSetSubsumes(prev.Dynamic, next.Dynamic) {
		return false
	}
	return true
}

func resSetSubsumes(prev, next []string) bool {
	if len(prev) == 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	prevSet := make(map[resTokenKind]bool, len(prev))
	for _, r := range prev {
		tok := classifyResToken(r)
		if tok.kind == resCustom {
			return false
		}
		prevSet[tok.kind] = true
	}
	for _, r := range next {
		tok := classifyResToken(r)
		if tok.kind == resCustom || !prevSet[tok.kind] {
			return false
		}
	}
	return true
}

func sourceSetSubsumes(prev, next []string) bool {
	if len(prev) == 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	prevSet := make(map[sourceTokenKind]bool, len(prev))
	for _, s := range prev {
		tok := classifySourceToken(s)
		if tok.kind == srcCustom {
			return false
		}
		prevSet[tok.kind] = true
	}
	for _, s := range next {
		tok := classifySourceToken(s)
		if tok.kind == srcCustom {
			return false
		}
		if prevSet[tok.kind] {
			continue
		}
		// WEB-DL 宽口径包含 PureWEB-DL
		if tok.kind == srcPureWebDL && prevSet[srcWebDL] {
			continue
		}
		return false
	}
	return true
}

func codecSetSubsumes(prev, next []string) bool {
	if len(prev) == 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	prevSet := make(map[codecTokenKind]bool, len(prev))
	for _, c := range prev {
		tok := classifyCodecToken(c)
		if tok.kind == codecCustom {
			return false
		}
		prevSet[tok.kind] = true
	}
	for _, c := range next {
		tok := classifyCodecToken(c)
		if tok.kind == codecCustom || !prevSet[tok.kind] {
			return false
		}
	}
	return true
}

func dynamicSetSubsumes(prev, next []string) bool {
	if len(prev) == 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	prevSet := make(map[dynamicTokenKind]bool, len(prev))
	for _, d := range prev {
		k := classifyDynamicToken(d)
		if k == dynUnknown {
			return false
		}
		prevSet[k] = true
	}
	for _, d := range next {
		k := classifyDynamicToken(d)
		if k == dynUnknown {
			return false
		}
		if prevSet[k] {
			continue
		}
		// 宽口径 Dolby 包含 DVP5/7/8；宽口径 HDR 包含 HDR10+/HDRVivid
		if (k == dynDVP8 || k == dynDVP7 || k == dynDVP5) && prevSet[dynDolby] {
			continue
		}
		if (k == dynHDR10P || k == dynHDRVivid) && prevSet[dynHDR] {
			continue
		}
		return false
	}
	return true
}

// splitTopLevelAlternations 将简单排除正则拆分为顶层 `|` 分支（兼容外层 `(?i)(?:a|b|c)` 包装）。
func splitTopLevelAlternations(pat string) []string {
	s := strings.TrimSpace(pat)
	if s == "" {
		return nil
	}
	// 剥离前置内联标志 (?i) / (?im) 等
	for strings.HasPrefix(s, "(?") {
		end := strings.IndexByte(s, ')')
		if end <= 2 {
			break
		}
		flags := s[2:end]
		isSimpleFlag := true
		for i := 0; i < len(flags); i++ {
			c := flags[i]
			if !((c >= 'a' && c <= 'z') || c == '-') {
				isSimpleFlag = false
				break
			}
		}
		if !isSimpleFlag {
			break
		}
		s = strings.TrimSpace(s[end+1:])
	}
	// 剥离最外层整体分组 (?:...) 或 (...)
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		if !matchesClosingParenAtEnd(s) {
			break
		}
		if strings.HasPrefix(s, "(?:") {
			s = strings.TrimSpace(s[3 : len(s)-1])
		} else if !strings.HasPrefix(s, "(?") {
			s = strings.TrimSpace(s[1 : len(s)-1])
		} else {
			break
		}
	}

	parts := make([]string, 0, 8)
	depth := 0
	inClass := false
	escaped := false
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		switch ch {
		case '[':
			inClass = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '|':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func matchesClosingParenAtEnd(s string) bool {
	depth := 0
	inClass := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return i == len(s)-1
			}
		}
	}
	return false
}

func stripRegexAnchorsAndInlineFlags(tok string) string {
	s := strings.TrimSpace(tok)
	for strings.HasPrefix(s, `\b`) {
		s = s[2:]
	}
	for strings.HasSuffix(s, `\b`) {
		s = s[:len(s)-2]
	}
	s = strings.Trim(s, "^$")
	s = strings.TrimSpace(s)
	return s
}

func isRiskyDIYExcludeToken(tok string) bool {
	low := strings.ToLower(strings.TrimSpace(tok))
	switch low {
	case "diy原盘", "原盘diy", "原盤diy", "diy原盤":
		return true
	default:
		return false
	}
}

func matchRedundantExcludeToken(
	tok string,
	blockedSrc map[sourceTokenKind]string,
	blockedRes map[resTokenKind]string,
) (string, bool) {
	// 仅对纯字面量词元（不含复杂正则元字符，允许连字符/空格）做重复判定，杜绝误报复杂正则
	if strings.ContainsAny(tok, `.*+?[]{}()^$\`) {
		return "", false
	}
	low := strings.ToLower(strings.TrimSpace(tok))
	if low == "" {
		return "", false
	}

	// 检查片源覆盖映射
	var srcKind sourceTokenKind
	var srcLabel string
	switch low {
	case "cam", "ts", "tc", "hdtc", "hdts", "telesync", "telecine", "hdcam", "scr", "dvdscr", "r5", "r6", "抢版", "枪版":
		srcKind = srcCamTS
		srcLabel = "已勾选屏蔽枪版 CAM/TS"
	case "bdmv", "iso", "bluray iso", "bd-iso", "原盘", "蓝光原盘":
		srcKind = srcBluDisc
		srcLabel = "已勾选屏蔽蓝光原盘 BLU"
	case "remux":
		srcKind = srcRemux
		srcLabel = "已勾选屏蔽 REMUX"
	case "dvdrip":
		srcKind = srcDVDRip
		srcLabel = "已勾选屏蔽 DVDRip"
	case "dvd", "dvd5", "dvd9":
		srcKind = srcDVDDisc
		srcLabel = "已勾选屏蔽 DVD"
	case "hdrip":
		srcKind = srcHDRip
		srcLabel = "已勾选屏蔽 HDRip"
	case "tvrip":
		srcKind = srcTVRip
		srcLabel = "已勾选屏蔽 TVRip"
	case "hdtv":
		srcKind = srcHDTV
		srcLabel = "已勾选屏蔽 HDTV"
	}
	if srcKind != srcCustom {
		if owner, ok := blockedSrc[srcKind]; ok {
			return fmt.Sprintf("「%s」%s", owner, srcLabel), true
		}
	}

	// 检查分辨率覆盖映射
	resTok := classifyResToken(low)
	if resTok.kind != resCustom {
		if owner, ok := blockedRes[resTok.kind]; ok {
			return fmt.Sprintf("「%s」已勾选屏蔽分辨率 %s", owner, strings.ToUpper(low)), true
		}
	}
	return "", false
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
