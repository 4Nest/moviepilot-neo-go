package filter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/dlclark/regexp2"
)

func TestRequireChineseSubRejectsNegatedZhCompoundLabels(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "require-cn-sub",
			Enabled: true,
			L1:      domain.L1HardGates{RequireChineseSub: true},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
	})

	negatedCases := []struct {
		name  string
		title string
		desc  string
	}{
		{name: "zh_cn_wu", title: "Sample.Movie.2024.1080p.WEB-DL.无zh-cn.mkv"},
		{name: "zh_cn_buhan", title: "Sample.Movie.2024.1080p.WEB-DL.不含zh-cn.mkv"},
		{name: "zh_cn_no_dot", title: "Sample.Movie.2024.1080p.WEB-DL.No.zh-cn.mkv"},
		{name: "zh_hans_wu", title: "Sample.Movie.2024.1080p.WEB-DL.无zh-hans.mkv"},
		{name: "zh_tw_buhan", title: "Sample.Movie.2024.1080p.WEB-DL.不含zh-tw.mkv"},
		{name: "zh_hant_no_space", title: "Sample.Movie.2024.1080p.WEB-DL.no zh-hant.mkv"},
		{name: "zh_cn_without_dot", title: "Sample.Movie.2024.1080p.WEB-DL.without.zh-cn.mkv"},
		{name: "zh_hans_without_space", title: "Sample.Movie.2024.1080p.WEB-DL.without zh-hans.mkv"},
		{name: "zh_hant_no_underscore", title: "Sample.Movie.2024.1080p.WEB-DL.No_zh-hant.mkv"},
		{name: "zh_dot_cn_wu", title: "Sample.Movie.2024.1080p.WEB-DL.无zh.cn.mkv"},
		{name: "zh_underscore_hans_wu", title: "Sample.Movie.2024.1080p.WEB-DL.无zh_hans.mkv"},
		{name: "zh_compound_pair_wu", title: "Sample.Movie.2024.1080p.WEB-DL.无zh-cn/zh-tw.mkv"},
		{name: "desc_negated_zh_cn", title: "Sample.Movie.2024.1080p.WEB-DL.mkv", desc: "纯原盘 无zh-cn"},
	}
	for _, tc := range negatedCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "require-cn-sub", &domain.ParsedMedia{}, &domain.TorrentInfo{
				Title:       tc.title,
				Description: tc.desc,
			})
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if dec.Passed {
				t.Fatalf("否定中字标签应被 RequireChineseSub 拒绝: title=%q desc=%q dec=%+v", tc.title, tc.desc, dec)
			}
		})
	}

	positiveCases := []struct {
		name  string
		title string
		desc  string
	}{
		{name: "zh_cn", title: "Sample.Movie.2024.1080p.WEB-DL.zh-cn.mkv"},
		{name: "zh_hans", title: "Sample.Movie.2024.1080p.WEB-DL.zh-hans.mkv"},
		{name: "zh_tw", title: "Sample.Movie.2024.1080p.WEB-DL.zh-tw.mkv"},
		{name: "zh_hant", title: "Sample.Movie.2024.1080p.WEB-DL.zh-hant.mkv"},
		{name: "zh_dot_cn", title: "Sample.Movie.2024.1080p.WEB-DL.zh.cn.mkv"},
		{name: "zh_underscore_hant", title: "Sample.Movie.2024.1080p.WEB-DL.zh_hant.mkv"},
		{name: "word_ending_with_no_casino", title: "Casino.2024.1080p.WEB-DL.zh-cn.mkv"},
		{name: "word_ending_with_no_piano", title: "Piano.2024.1080p.WEB-DL.zh-hans.mkv"},
		{name: "negated_cn_but_has_tw", title: "Sample.Movie.2024.1080p.WEB-DL.无zh-cn.但含zh-tw.mkv"},
	}
	for _, tc := range positiveCases {
		t.Run("pass_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "require-cn-sub", &domain.ParsedMedia{}, &domain.TorrentInfo{
				Title:       tc.title,
				Description: tc.desc,
			})
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if !dec.Passed {
				t.Fatalf("正向中字标签不应被误杀: title=%q desc=%q reject=%s", tc.title, tc.desc, dec.RejectReason)
			}
		})
	}
}

func TestPCREStaticReDoSGuardBlocksNestedAndAmbiguousPatterns(t *testing.T) {
	dangerousPCREPatterns := []string{
		`((?:a+))+(?=!)`,
		`(((a+)))+(?=!)`,
		`(?:foo(a+))+(?=!)`,
		`((?:a?)){2,}(?=!)`,
		`([a-z]+)*(?=foo)`,
		`(a|a)+(?=!)`,
		`((?:a|aa))+(?=!)`,
		`(\w|\d)+(?=!)`,
		`a{101}(?=!)`,
		`.*.*.*.*(?=!)`,
		`(?=.*.*.*.*a)`,
		`(?:.*)(?:.*)(?:.*)(?:.*)(?=!)`,
	}
	for _, pat := range dangerousPCREPatterns {
		if !HasReDoSRisk(pat) {
			t.Errorf("高危 PCRE 正则 %q 应被 HasReDoSRisk 静态拦截", pat)
		}
		if _, err := CompileSafeRegex(pat); err == nil {
			t.Errorf("高危 PCRE 正则 %q 应被 CompileSafeRegex 拒绝", pat)
		}
		if err := ValidateCustomFilterRule(domain.CustomFilterRule{
			ID:      "REDOS_BLOCK_TEST",
			Name:    "ReDoSBlockTest",
			Exclude: pat,
		}); err == nil {
			t.Errorf("高危 PCRE 正则 %q 应被 ValidateCustomFilterRule 拒绝", pat)
		}
	}
}

func TestPCREStaticReDoSGuardAllowsValidLookaroundPatterns(t *testing.T) {
	validPCREPatterns := []string{
		`^(?=.*2160p)(?=.*HEVC)(?=.*WEB-DL)(?!.*CAM)`,
		`(?<=S\d+\s*)\d+\s*\[\w+\]\s*\[\w+\]`,
		`^(?=.*(?:2160p|4K))(?=.*(?:HEVC|H\.?265))(?=.*(?:HDR|DV))(?!.*(?:CAM|TS|TC))`,
		`(?i)(?=.*HDR10\+)(?=.*Atmos)(?=.*TrueHD)(?=.*REMUX)`,
		`\(a+\)+(?=!)`,
		`[a+]+(?=!)`,
	}
	for _, pat := range validPCREPatterns {
		if HasReDoSRisk(pat) {
			t.Errorf("合法 PCRE 正则 %q 不应被 HasReDoSRisk 误杀", pat)
		}
		if _, err := CompileSafeRegex(pat); err != nil {
			t.Errorf("合法 PCRE 正则 %q 不应被 CompileSafeRegex 拒绝: %v", pat, err)
		}
		err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{
			Name:    "pcre-valid-profile",
			Enabled: true,
			L1:      domain.L1HardGates{IncludePatterns: []string{pat}},
		})
		if err != nil {
			t.Errorf("合法 PCRE 正则 %q 不应被 ValidateStructuredFilterProfile 拒绝: %v", pat, err)
		}
	}

	// 端到端验证多前瞻/负前瞻 PCRE 规则在引擎中的真实匹配行为
	ctx := context.Background()
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "pcre-lookaround-e2e",
			Enabled: true,
			L1: domain.L1HardGates{
				IncludePatterns: []string{`^(?=.*2160p)(?=.*HEVC)(?=.*WEB-DL)(?!.*CAM)`},
			},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
	})
	passDec, err := eng.Evaluate(ctx, "pcre-lookaround-e2e", &domain.ParsedMedia{}, &domain.TorrentInfo{
		Title: "Sample.Movie.2024.2160p.WEB-DL.HEVC-GRP",
	})
	if err != nil || !passDec.Passed {
		t.Fatalf("符合多前瞻规则的种子应通过: err=%v dec=%+v", err, passDec)
	}
	rejDec, err := eng.Evaluate(ctx, "pcre-lookaround-e2e", &domain.ParsedMedia{}, &domain.TorrentInfo{
		Title: "Sample.Movie.2024.2160p.WEB-DL.HEVC.CAM-GRP",
	})
	if err != nil || rejDec.Passed {
		t.Fatalf("触发负前瞻 CAM 的种子应被拦截: err=%v dec=%+v", err, rejDec)
	}
}

func TestExcludeRuleIDsTimeoutFailClosed(t *testing.T) {
	// 直接构造绕过静态守卫的 *pcreSafeRegex，验证运行期 MatchTimeout 触发时 L1.ExcludeRuleIDs 严格 Fail-Closed
	rawRE, err := regexp2.Compile(`((?:a+))+(?=!)`, regexp2.IgnoreCase)
	if err != nil {
		t.Fatalf("regexp2.Compile failed: %v", err)
	}
	rawRE.MatchTimeout = 10 * time.Millisecond
	timeoutMatcher := &pcreSafeRegex{re: rawRE}

	pathologicalTitle := strings.Repeat("a", 36) + "x"
	if m, mErr := timeoutMatcher.MatchString(pathologicalTitle); mErr == nil {
		t.Fatalf("测试前置条件未触发 MatchTimeout: matched=%v", m)
	}
	if m, mErr := timeoutMatcher.MatchString("aaa!"); mErr != nil || !m {
		t.Fatalf("正常命中输入校验失败: matched=%v err=%v", m, mErr)
	}
	if m, mErr := timeoutMatcher.MatchString("clean-title"); mErr != nil || m {
		t.Fatalf("正常不命中输入校验失败: matched=%v err=%v", m, mErr)
	}

	okInclude, err := CompileSafeRegex(`^a+`)
	if err != nil {
		t.Fatalf("CompileSafeRegex failed: %v", err)
	}

	cases := []struct {
		name      string
		ruleID    string
		rule      *compiledCustomRule
		cleanText string
		hitText   string
		seeders   int
	}{
		{
			name:   "exclude_only_timeout",
			ruleID: "EXC_ONLY_TIMEOUT",
			rule: &compiledCustomRule{
				label:       "PureExcludeTimeout",
				excludeOnly: true,
				excludeRe:   &compiledPattern{raw: "timeout_re", matcher: timeoutMatcher},
			},
			cleanText: "clean-title",
			hitText:   "aaa!",
			seeders:   5,
		},
		{
			name:   "composite_include_timeout",
			ruleID: "EXC_COMP_INC_TIMEOUT",
			rule: &compiledCustomRule{
				label:      "CompositeIncludeTimeout",
				includeRe:  &compiledPattern{raw: "timeout_re", matcher: timeoutMatcher},
				minSeeders: 1,
			},
			cleanText: "clean-title",
			hitText:   "aaa!",
			seeders:   5,
		},
		{
			name:   "composite_exclude_timeout",
			ruleID: "EXC_COMP_EXC_TIMEOUT",
			rule: &compiledCustomRule{
				label:     "CompositeExcludeTimeout",
				includeRe: &compiledPattern{raw: "^a+", matcher: okInclude},
				excludeRe: &compiledPattern{raw: "timeout_re", matcher: timeoutMatcher},
			},
			cleanText: "clean-title",
			hitText:   "aaa", // Include 命中且 Exclude 不命中 -> 整条规则命中排除
			seeders:   5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := compileProfile(domain.StructuredFilterProfile{
				Name:    "exclude-timeout-profile",
				Enabled: true,
				L1: domain.L1HardGates{
					ExcludeRuleIDs: []string{tc.ruleID},
				},
				L2Tiers: []domain.L2QualityTier{{Name: "All"}},
			})
			rules := map[string]*compiledCustomRule{tc.ruleID: tc.rule}

			// 1. 确定未命中输入应放行
			cleanDec := evaluateCompiledChain(nil, cp, &domain.ParsedMedia{Title: tc.cleanText}, &domain.TorrentInfo{Title: tc.cleanText, Seeders: tc.seeders}, rules)
			if !cleanDec.Passed {
				t.Fatalf("正常未命中输入应放行，实际被拒: %s", cleanDec.RejectReason)
			}

			// 2. 确定命中排除规则输入应拦截
			hitDec := evaluateCompiledChain(nil, cp, &domain.ParsedMedia{Title: tc.hitText}, &domain.TorrentInfo{Title: tc.hitText, Seeders: tc.seeders}, rules)
			if hitDec.Passed {
				t.Fatalf("正常命中排除规则的输入应被拦截，实际 Passed=true")
			}

			// 3. 运行期 MatchTimeout 必须 Fail-Closed 拦截，严禁放行
			timeoutDec := evaluateCompiledChain(nil, cp, &domain.ParsedMedia{Title: pathologicalTitle}, &domain.TorrentInfo{Title: pathologicalTitle, Seeders: tc.seeders}, rules)
			if timeoutDec.Passed {
				t.Fatalf("L1.ExcludeRuleIDs 正则超时必须 Fail-Closed 拦截，实际 Passed=true")
			}
			if timeoutDec.RejectReason == "" {
				t.Fatalf("L1.ExcludeRuleIDs 超时拦截应记录明确 RejectReason")
			}
		})
	}
}
