package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// 七大标准榜单数据源标识。
const (
	SourceDouban    = "douban"
	SourceMaoyan    = "maoyan"
	SourceBangumi   = "bangumi"
	SourceMikan     = "mikan"
	SourceNetflix   = "netflix"
	SourceAniList   = "anilist"
	SourceCustomRSS = "custom_rss"
)

// AllSourceIDs 定义固定展示与调度顺序。
var AllSourceIDs = []string{
	SourceDouban,
	SourceMaoyan,
	SourceBangumi,
	SourceMikan,
	SourceNetflix,
	SourceAniList,
	SourceCustomRSS,
}

// SubscribePolicyConfig 表示某媒体类型（电影或电视剧）的订阅参数覆盖配置。
// 遵循两级整块选择：规则级开启 > 来源默认开启 > 主程序全局默认。
type SubscribePolicyConfig struct {
	Enabled             bool     `json:"enabled"`
	Sites               []int64  `json:"sites,omitempty"`
	FilterGroups        []string `json:"filter_groups,omitempty"`
	Downloader          string   `json:"downloader,omitempty"`
	TargetStorage       string   `json:"target_storage,omitempty"`
	SavePath            string   `json:"save_path,omitempty"`
	Quality             string   `json:"quality,omitempty"`
	Resolution          string   `json:"resolution,omitempty"`
	Effect              string   `json:"effect,omitempty"`
	ReleaseGroup        string   `json:"release_group,omitempty"`
	Include             string   `json:"include,omitempty"`
	Exclude             string   `json:"exclude,omitempty"`
	CustomWords         string   `json:"custom_words,omitempty"`
	BestVersion         bool     `json:"best_version,omitempty"`
	BestVersionFull     bool     `json:"best_version_full,omitempty"`
	HoldForBestVersion  bool     `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade bool     `json:"replace_old_on_upgrade,omitempty"`
	SearchIMDBID        bool     `json:"search_imdbid,omitempty"`
	SkipLibraryCheck    bool     `json:"skip_library_check,omitempty"`
	UserNote            string   `json:"user_note,omitempty"`
}

// TypedSubscribePolicies 按媒体类型分别存储电影与电视剧订阅规则覆盖。
type TypedSubscribePolicies struct {
	Movie SubscribePolicyConfig `json:"movie"`
	TV    SubscribePolicyConfig `json:"tv"`
}

// RankRule 表示单个数据源下的一条榜单监听规则卡片。
type RankRule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`

	// 榜单定位参数（按数据源含义不同）
	BoardKey   string `json:"board_key,omitempty"`   // douban: movie_hot/tv_hot/... | maoyan: box_office/web_heat | bangumi: calendar/season/top | netflix: global_weekly/global_popular/country_weekly | anilist: seasonal/trending/score
	Platform   string `json:"platform,omitempty"`    // maoyan 网播平台: all/tencent/iqiyi/mango/youku
	WebType    string `json:"web_type,omitempty"`    // maoyan 网播类型: tv/variety/anime/all
	Country    string `json:"country,omitempty"`     // netflix 地区代码: united-states/japan/south-korea/hong-kong/taiwan/united-kingdom 等
	SeasonMode string `json:"season_mode,omitempty"` // mikan/bangumi/anilist: current/prev/next/custom
	Year       int    `json:"year,omitempty"`        // 指定季度年份（如 2026）
	Quarter    string `json:"quarter,omitempty"`     // winter/spring/summer/autumn
	CustomURL  string `json:"custom_url,omitempty"`  // douban 自定义 RSSHub/豆列或 custom_rss 完整地址（兼容 ;save_path;@movie|tv@ 语法）

	// 通用筛选与抓取限制
	MediaType  string  `json:"media_type,omitempty"`  // ""(全部) | "movie"(电影) | "tv"(电视剧)
	Limit      int     `json:"limit,omitempty"`       // 每榜抓取上限，0 表示暂停该规则（默认 20）
	MinVote    float64 `json:"min_vote,omitempty"`    // 最低评分（0 不限）
	MinYear    int     `json:"min_year,omitempty"`    // 最早年份（0 不限）
	AllSeasons bool    `json:"all_seasons,omitempty"` // 剧集季号未明确时订阅全部正片季（DoubanRankPlus 特色）

	// 单条规则级订阅覆盖（优先级高于来源默认）
	SubscribePolicy TypedSubscribePolicies `json:"subscribe_policy"`
}

// SourceConfig 表示单个数据源的完整配置。
type SourceConfig struct {
	Enabled         bool                   `json:"enabled"`
	Cron            string                 `json:"cron"`
	Notify          bool                   `json:"notify"`
	UseProxy        bool                   `json:"use_proxy"`
	RSSHubBaseURL   string                 `json:"rsshub_base_url,omitempty"`  // 仅 douban
	SleepMinSec     int                    `json:"sleep_min_sec,omitempty"`    // 仅 douban 随机休眠下限
	SleepMaxSec     int                    `json:"sleep_max_sec,omitempty"`    // 仅 douban 随机休眠上限
	StopOnRateLimit bool                   `json:"stop_on_rate_limit"`         // 仅 douban 遇限流立即中止
	ResolveBangumi  bool                   `json:"resolve_bangumi,omitempty"`  // 仅 mikan 抓详情页补 bangumi_id
	WeeklyCache     bool                   `json:"weekly_cache,omitempty"`     // 仅 netflix 周更缓存
	Rules           []RankRule             `json:"rules"`
	DefaultPolicy   TypedSubscribePolicies `json:"default_policy"`
}

// GlobalConfig 全局设置，作用于全部数据源。
type GlobalConfig struct {
	Enabled             bool   `json:"enabled"`
	Username            string `json:"username"`
	ExistLibraryOK      bool   `json:"exist_library_ok"`      // 媒体库已存在时是否仍然添加订阅
	RequireLibraryCheck bool   `json:"require_library_check"` // 强制确认媒体库可用：未连接媒体服且快照为空时中止订阅防爆订
	SkipPartialLibrary  bool   `json:"skip_partial_library"`  // 剧集目标季在媒体库已有部分入库集时也跳过防重复订阅
	MaxSubscribePerRun  int    `json:"max_subscribe_per_run"` // 单次运行单源新增订阅上限（0 不限，默认 10 防一次性爆订）
	HistoryRetention    int    `json:"history_retention"`
	RunOnSave           bool   `json:"run_on_save,omitempty"`
}

// Config 是 RankSubscribe 的完整配置对象（持久化于 PluginConfig:RankSubscribe）。
type Config struct {
	Version int                     `json:"version"`
	Global  GlobalConfig            `json:"global"`
	Sources map[string]SourceConfig `json:"sources"`
}

// RuleShareBundle 是规则 JSON 分享/导入标准格式。
type RuleShareBundle struct {
	SourceID      string     `json:"source_id"`
	PluginVersion string     `json:"plugin_version"`
	ExportedAt    string     `json:"exported_at"`
	Rules         []RankRule `json:"rules"`
}

// DefaultConfig 返回开箱即用但默认安全关闭的初始配置（避免未调规则前误下单）。
func DefaultConfig() Config {
	return Config{
		Version: 1,
		Global: GlobalConfig{
			Enabled:             false,
			Username:            "榜单自动订阅",
			ExistLibraryOK:      false,
			RequireLibraryCheck: true,
			SkipPartialLibrary:  true,
			MaxSubscribePerRun:  10,
			HistoryRetention:    500,
		},
		Sources: map[string]SourceConfig{
			SourceDouban: {
				Enabled:         false,
				Cron:            "0 8 * * *",
				Notify:          true,
				UseProxy:        false,
				RSSHubBaseURL:   "https://rsshub.app",
				SleepMinSec:     3,
				SleepMaxSec:     8,
				StopOnRateLimit: true,
				Rules: []RankRule{
					{
						ID:        "douban-movie-hot",
						Name:      "豆瓣热门电影",
						Enabled:   true,
						BoardKey:  "movie_hot",
						MediaType: "movie",
						Limit:     20,
						MinVote:   7.5,
						MinYear:   2024,
					},
					{
						ID:        "douban-tv-hot",
						Name:      "豆瓣热门剧集",
						Enabled:   false,
						BoardKey:  "tv_hot",
						MediaType: "tv",
						Limit:     20,
						MinVote:   8.0,
						MinYear:   2024,
					},
				},
			},
			SourceMaoyan: {
				Enabled: false,
				Cron:    "0 9 * * *",
				Notify:  true,
				Rules: []RankRule{
					{
						ID:        "maoyan-box-office",
						Name:      "猫眼电影票房榜",
						Enabled:   true,
						BoardKey:  "box_office",
						MediaType: "movie",
						Limit:     10,
					},
					{
						ID:        "maoyan-web-all",
						Name:      "猫眼全网剧集热度榜",
						Enabled:   false,
						BoardKey:  "web_heat",
						Platform:  "all",
						WebType:   "tv",
						MediaType: "tv",
						Limit:     10,
					},
				},
			},
			SourceBangumi: {
				Enabled:  false,
				Cron:     "30 9 * * *",
				Notify:   true,
				UseProxy: false,
				Rules: []RankRule{
					{
						ID:         "bgm-calendar",
						Name:       "Bangumi 每日放送",
						Enabled:    true,
						BoardKey:   "calendar",
						MediaType:  "tv",
						Limit:      30,
						MinVote:    7.0,
						SeasonMode: "current",
					},
				},
			},
			SourceMikan: {
				Enabled:        false,
				Cron:           "0 10 * * 1",
				Notify:         true,
				UseProxy:       true,
				ResolveBangumi: true,
				Rules: []RankRule{
					{
						ID:         "mikan-current",
						Name:       "Mikan 当季新番",
						Enabled:    true,
						BoardKey:   "season",
						SeasonMode: "current",
						MediaType:  "tv",
						Limit:      30,
					},
				},
			},
			SourceNetflix: {
				Enabled:     false,
				Cron:        "0 11 * * 3",
				Notify:      true,
				UseProxy:    true,
				WeeklyCache: true,
				Rules: []RankRule{
					{
						ID:        "netflix-global-tv",
						Name:      "Netflix 全球剧集周榜",
						Enabled:   true,
						BoardKey:  "global_weekly",
						MediaType: "tv",
						Limit:     10,
					},
				},
			},
			SourceAniList: {
				Enabled:  false,
				Cron:     "30 11 * * 1",
				Notify:   true,
				UseProxy: true,
				Rules: []RankRule{
					{
						ID:         "anilist-seasonal",
						Name:       "AniList 当季热门番剧",
						Enabled:    true,
						BoardKey:   "seasonal",
						SeasonMode: "current",
						MediaType:  "tv",
						Limit:      20,
						MinVote:    7.5,
					},
				},
			},
			SourceCustomRSS: {
				Enabled:  false,
				Cron:     "0 12 * * *",
				Notify:   true,
				UseProxy: false,
				Rules:    []RankRule{},
			},
		},
	}
}

// mergeConfigFromMap 安全合并宿主存储的配置字典，并填充缺失数据源默认值。
func mergeConfigFromMap(base Config, raw map[string]any) Config {
	if len(raw) == 0 {
		return base
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return base
	}
	var parsed Config
	if err := json.Unmarshal(b, &parsed); err != nil {
		return base
	}
	if parsed.Version <= 0 {
		parsed.Version = base.Version
	}
	if strings.TrimSpace(parsed.Global.Username) == "" {
		parsed.Global.Username = base.Global.Username
	}
	if parsed.Global.HistoryRetention < 0 {
		parsed.Global.HistoryRetention = base.Global.HistoryRetention
	}
	// 兼容老版本未持久化新增防误订安全字段的配置：缺失键时自动补全安全默认值，显式传入 false/0 时尊重用户设置
	rawGlobal, _ := raw["global"].(map[string]any)
	if _, hasKey := rawGlobal["require_library_check"]; !hasKey {
		parsed.Global.RequireLibraryCheck = base.Global.RequireLibraryCheck
	}
	if _, hasKey := rawGlobal["skip_partial_library"]; !hasKey {
		parsed.Global.SkipPartialLibrary = base.Global.SkipPartialLibrary
	}
	if _, hasKey := rawGlobal["max_subscribe_per_run"]; !hasKey {
		parsed.Global.MaxSubscribePerRun = base.Global.MaxSubscribePerRun
	}
	if parsed.Global.MaxSubscribePerRun < 0 {
		parsed.Global.MaxSubscribePerRun = 0
	}
	rawSources, _ := raw["sources"].(map[string]any)
	if parsed.Sources == nil {
		parsed.Sources = make(map[string]SourceConfig)
	}
	for _, sid := range AllSourceIDs {
		def := base.Sources[sid]
		cur, exists := parsed.Sources[sid]
		if !exists {
			parsed.Sources[sid] = def
			continue
		}
		rawSrcMap, _ := rawSources[sid].(map[string]any)
		if _, hasCron := rawSrcMap["cron"]; !hasCron && strings.TrimSpace(cur.Cron) == "" {
			cur.Cron = def.Cron
		}
		if sid == SourceDouban {
			if strings.TrimSpace(cur.RSSHubBaseURL) == "" {
				cur.RSSHubBaseURL = def.RSSHubBaseURL
			}
			if cur.SleepMinSec < 0 {
				cur.SleepMinSec = 0
			}
			if cur.SleepMaxSec < cur.SleepMinSec {
				cur.SleepMaxSec = cur.SleepMinSec
			}
		}
		if cur.Rules == nil {
			cur.Rules = []RankRule{}
		}
		for i := range cur.Rules {
			if strings.TrimSpace(cur.Rules[i].ID) == "" {
				cur.Rules[i].ID = fmt.Sprintf("%s-rule-%d", sid, i+1)
			}
		}
		parsed.Sources[sid] = cur
	}
	return parsed
}

// toConfigMap 转换为宿主 /host/v1/config 可持久化的 map。
func (c Config) toConfigMap() map[string]any {
	b, _ := json.Marshal(c)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// hasActiveRule 判断指定数据源是否存在至少一条有效启用规则。
func hasActiveRule(sid string, sc SourceConfig) bool {
	for _, r := range sc.Rules {
		if !r.Enabled {
			continue
		}
		if r.Limit == 0 {
			// Limit==0 表示暂停该规则
			continue
		}
		if (sid == SourceCustomRSS || r.BoardKey == "custom_rss") && strings.TrimSpace(r.CustomURL) == "" {
			continue
		}
		return true
	}
	return false
}

// SanitizeAndDetectIdle 执行防空转状态检测：自动关闭「已启但没有任何有效监听规则」的数据源并返回提示列表。
func (c *Config) SanitizeAndDetectIdle() []string {
	var warnings []string
	if c.Sources == nil {
		c.Sources = DefaultConfig().Sources
	}
	for _, sid := range AllSourceIDs {
		sc := c.Sources[sid]
		if sc.Enabled && !hasActiveRule(sid, sc) {
			sc.Enabled = false
			c.Sources[sid] = sc
			warnings = append(warnings, fmt.Sprintf("来源[%s]未配置任何有效启用规则（或抓取条数为 0），已自动关闭以防空转", SourceDisplayName(sid)))
		}
	}
	return warnings
}

// SourceDisplayName 返回数据源中文名称。
func SourceDisplayName(sid string) string {
	switch sid {
	case SourceDouban:
		return "豆瓣榜单"
	case SourceMaoyan:
		return "猫眼榜单"
	case SourceBangumi:
		return "Bangumi 番组计划"
	case SourceMikan:
		return "Mikan 季度新番"
	case SourceNetflix:
		return "Netflix Top10"
	case SourceAniList:
		return "AniList 动漫榜"
	case SourceCustomRSS:
		return "自定义 RSS 榜单"
	default:
		return sid
	}
}

// ResolveEffectivePolicy 按「规则级覆盖 > 来源默认 > 主程序全局默认」整块解析目标媒体类型的订阅策略。
func ResolveEffectivePolicy(sc SourceConfig, rule RankRule, mediaType string) (SubscribePolicyConfig, bool) {
	isMovie := mediaType == "电影" || strings.EqualFold(mediaType, "movie")
	if isMovie {
		if rule.SubscribePolicy.Movie.Enabled {
			return rule.SubscribePolicy.Movie, true
		}
		if sc.DefaultPolicy.Movie.Enabled {
			return sc.DefaultPolicy.Movie, true
		}
		return SubscribePolicyConfig{}, false
	}
	if rule.SubscribePolicy.TV.Enabled {
		return rule.SubscribePolicy.TV, true
	}
	if sc.DefaultPolicy.TV.Enabled {
		return sc.DefaultPolicy.TV, true
	}
	return SubscribePolicyConfig{}, false
}

var (
	rsCronMonthAliases = map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}
	rsCronDowAliases = map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}
	rsCronMaxDaysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
)

// ValidateStandardCron5 使用纯标准库校验标准 5 段 Cron 表达式（分 0-59、时 0-23、日 1-31、月 1-12、周 0-7）。
func ValidateStandardCron5(expr string) error {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return fmt.Errorf("无效的 5 段 Cron 表达式 %q（期望 5 段，实际 %d 段）", expr, len(fields))
	}
	if _, _, err := rsParseCronField5(fields[0], 0, 59, nil, false); err != nil {
		return fmt.Errorf("Cron 分钟段无效 (%q): %w", fields[0], err)
	}
	if _, _, err := rsParseCronField5(fields[1], 0, 23, nil, false); err != nil {
		return fmt.Errorf("Cron 小时段无效 (%q): %w", fields[1], err)
	}
	domBits, domWild, err := rsParseCronField5(fields[2], 1, 31, nil, false)
	if err != nil {
		return fmt.Errorf("Cron 日期段无效 (%q): %w", fields[2], err)
	}
	monBits, _, err := rsParseCronField5(fields[3], 1, 12, rsCronMonthAliases, false)
	if err != nil {
		return fmt.Errorf("Cron 月份段无效 (%q): %w", fields[3], err)
	}
	_, dowWild, err := rsParseCronField5(fields[4], 0, 7, rsCronDowAliases, true)
	if err != nil {
		return fmt.Errorf("Cron 星期段无效 (%q): %w", fields[4], err)
	}
	if !domWild && dowWild {
		reachable := false
		for m := 1; m <= 12 && !reachable; m++ {
			if monBits&(uint64(1)<<uint(m)) == 0 {
				continue
			}
			for d := 1; d <= rsCronMaxDaysInMonth[m]; d++ {
				if domBits&(uint64(1)<<uint(d)) != 0 {
					reachable = true
					break
				}
			}
		}
		if !reachable {
			return fmt.Errorf("Cron 表达式 %q 指定的月/日组合永远无法命中", expr)
		}
	}
	return nil
}

func rsParseCronField5(field string, minVal, maxVal int, aliases map[string]int, wrapDow7 bool) (uint64, bool, error) {
	if field == "*" {
		var mask uint64
		for i := minVal; i <= maxVal; i++ {
			v := i
			if wrapDow7 && v == 7 {
				v = 0
			}
			mask |= uint64(1) << uint(v)
		}
		return mask, true, nil
	}
	isWild := strings.HasPrefix(field, "*/") && !strings.Contains(field, ",")
	var mask uint64
	for _, rawPart := range strings.Split(field, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			return 0, false, errors.New("包含空子项")
		}
		step := 1
		rangePart := part
		if slashIdx := strings.IndexByte(part, '/'); slashIdx >= 0 {
			rangePart = part[:slashIdx]
			stepStr := part[slashIdx+1:]
			if strings.Contains(stepStr, "/") || stepStr == "" {
				return 0, false, fmt.Errorf("非法步长 %q", part)
			}
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 || n > maxVal {
				return 0, false, fmt.Errorf("步长超出范围 %q", stepStr)
			}
			step = n
		}
		var start, end int
		if rangePart == "*" {
			start, end = minVal, maxVal
		} else if dashIdx := strings.IndexByte(rangePart, '-'); dashIdx >= 0 {
			lo, err1 := rsParseCronAtom5(rangePart[:dashIdx], minVal, maxVal, aliases)
			hi, err2 := rsParseCronAtom5(rangePart[dashIdx+1:], minVal, maxVal, aliases)
			if err1 != nil || err2 != nil || lo > hi {
				return 0, false, fmt.Errorf("非法区间 %q", rangePart)
			}
			start, end = lo, hi
		} else {
			v, err := rsParseCronAtom5(rangePart, minVal, maxVal, aliases)
			if err != nil {
				return 0, false, err
			}
			if strings.Contains(part, "/") {
				start, end = v, maxVal
			} else {
				start, end = v, v
			}
		}
		for i := start; i <= end; i += step {
			v := i
			if wrapDow7 && v == 7 {
				v = 0
			}
			mask |= uint64(1) << uint(v)
		}
	}
	if mask == 0 {
		return 0, false, errors.New("未命中任何有效时刻")
	}
	return mask, isWild, nil
}

func rsParseCronAtom5(raw string, minVal, maxVal int, aliases map[string]int) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, errors.New("空数值")
	}
	if aliases != nil {
		if v, ok := aliases[s]; ok {
			return v, nil
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < minVal || n > maxVal {
		return 0, fmt.Errorf("数值 %q 超出允许范围 [%d, %d]", raw, minVal, maxVal)
	}
	return n, nil
}

// ValidateRankRule 校验单条榜单规则的数值参数边界（禁止负数上限/评分/年份）。
func ValidateRankRule(sourceID string, r RankRule, idx int) error {
	if r.Limit < 0 {
		return fmt.Errorf("来源[%s]规则 #%d limit 不能为负数 (%d)", sourceID, idx+1, r.Limit)
	}
	if math.IsNaN(r.MinVote) || math.IsInf(r.MinVote, 0) || r.MinVote < 0 || r.MinVote > 10 {
		return fmt.Errorf("来源[%s]规则 #%d min_vote 必须在 [0, 10] 之间 (%v)", sourceID, idx+1, r.MinVote)
	}
	if r.MinYear < 0 {
		return fmt.Errorf("来源[%s]规则 #%d min_year 不能为负数 (%d)", sourceID, idx+1, r.MinYear)
	}
	if r.Year < 0 {
		return fmt.Errorf("来源[%s]规则 #%d year 不能为负数 (%d)", sourceID, idx+1, r.Year)
	}
	return nil
}

// ValidateRawConfigPayload 在 mergeConfigFromMap 钳位前严格校验负数参数与各榜单源 5 段 Cron 表达式。
func ValidateRawConfigPayload(raw map[string]any, current Config) error {
	if raw == nil {
		return errors.New("配置 JSON 不能为空")
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("编码配置失败: %w", err)
	}
	var unclamped Config
	if err := json.Unmarshal(b, &unclamped); err != nil {
		return fmt.Errorf("配置字段类型无效: %w", err)
	}
	if unclamped.Global.MaxSubscribePerRun < 0 {
		return fmt.Errorf("global.max_subscribe_per_run 不能为负数 (%d)", unclamped.Global.MaxSubscribePerRun)
	}
	if unclamped.Global.HistoryRetention < 0 {
		return fmt.Errorf("global.history_retention 不能为负数 (%d)", unclamped.Global.HistoryRetention)
	}

	knownSources := make(map[string]struct{}, len(AllSourceIDs))
	for _, sid := range AllSourceIDs {
		knownSources[sid] = struct{}{}
	}
	rawSources, hasSources := raw["sources"]
	if hasSources && rawSources != nil {
		srcMap, ok := rawSources.(map[string]any)
		if !ok {
			return errors.New("sources 必须为对象")
		}
		for sid, rawSrc := range srcMap {
			if _, known := knownSources[sid]; !known {
				return fmt.Errorf("未知的数据源标识: %s", sid)
			}
			srcObj, ok := rawSrc.(map[string]any)
			if !ok {
				return fmt.Errorf("sources.%s 必须为对象", sid)
			}
			sc := unclamped.Sources[sid]
			if sc.SleepMinSec < 0 || sc.SleepMaxSec < 0 {
				return fmt.Errorf("sources.%s 休眠秒数不能为负数", sid)
			}

			_, hasCronKey := srcObj["cron"]
			trimmedCron := strings.TrimSpace(sc.Cron)
			if !hasCronKey && trimmedCron == "" {
				if baseSc, ok := current.Sources[sid]; ok && strings.TrimSpace(baseSc.Cron) != "" {
					trimmedCron = strings.TrimSpace(baseSc.Cron)
				} else if defSc, ok := DefaultConfig().Sources[sid]; ok {
					trimmedCron = strings.TrimSpace(defSc.Cron)
				}
			}
			if trimmedCron != "" {
				if err := ValidateStandardCron5(trimmedCron); err != nil {
					return fmt.Errorf("来源[%s] Cron 表达式无效: %w", SourceDisplayName(sid), err)
				}
			} else if sc.Enabled {
				return fmt.Errorf("来源[%s]启用时必须配置有效的 5 段 Cron 表达式", SourceDisplayName(sid))
			}

			for i, r := range sc.Rules {
				if err := ValidateRankRule(sid, r, i); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
