package chain

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	DefaultMovieSubscribeConfigKey = "DefaultMovieSubscribeConfig"
	DefaultTvSubscribeConfigKey    = "DefaultTvSubscribeConfig"
)

type explicitSubscribeFieldsCtxKey struct{}

// WithExplicitSubscribeFields 将 HTTP/API 请求中显式传入的字段掩码附着到上下文，
// 使后端在合并默认订阅模板时严格遵守「用户显式传参（含显式 false/空值）优先覆盖默认模板」。
func WithExplicitSubscribeFields(ctx context.Context, present map[string]bool) context.Context {
	if ctx == nil || len(present) == 0 {
		return ctx
	}
	cp := make(map[string]bool, len(present))
	for k, v := range present {
		if v {
			cp[k] = true
		}
	}
	return context.WithValue(ctx, explicitSubscribeFieldsCtxKey{}, cp)
}

func explicitSubscribeFieldsFromContext(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(explicitSubscribeFieldsCtxKey{}).(map[string]bool)
	return m
}

func defaultConfigString(cfg map[string]any, key string) string {
	if cfg == nil {
		return ""
	}
	v, ok := cfg[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func defaultConfigBool(cfg map[string]any, key string) (bool, bool) {
	if cfg == nil {
		return false, false
	}
	v, ok := cfg[key]
	if !ok || v == nil {
		return false, false
	}
	switch x := v.(type) {
	case bool:
		return x, true
	case float64:
		return x != 0, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		if s == "true" || s == "1" || s == "yes" || s == "on" {
			return true, true
		}
		if s == "false" || s == "0" || s == "no" || s == "off" {
			return false, true
		}
	}
	return false, false
}

func defaultConfigStringSlice(cfg map[string]any, key string) []string {
	if cfg == nil {
		return nil
	}
	v, ok := cfg[key]
	if !ok || v == nil {
		return nil
	}
	var out []string
	switch arr := v.(type) {
	case []string:
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
	case []any:
		for _, it := range arr {
			if s, ok := it.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
	}
	return out
}

func defaultConfigInt64Slice(cfg map[string]any, key string) []int64 {
	if cfg == nil {
		return nil
	}
	v, ok := cfg[key]
	if !ok || v == nil {
		return nil
	}
	var out []int64
	seen := make(map[int64]struct{})
	add := func(n int64) {
		if n <= 0 {
			return
		}
		if _, dup := seen[n]; dup {
			return
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	switch arr := v.(type) {
	case []int64:
		for _, n := range arr {
			add(n)
		}
	case []int:
		for _, n := range arr {
			add(int64(n))
		}
	case []any:
		for _, it := range arr {
			switch x := it.(type) {
			case float64:
				add(int64(x))
			case int:
				add(int64(x))
			case int64:
				add(x)
			case json.Number:
				if n, err := x.Int64(); err == nil {
					add(n)
				}
			case string:
				if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
					add(n)
				}
			}
		}
	}
	return out
}

// ApplyDefaultSubscribeConfig 将 DefaultMovieSubscribeConfig / DefaultTvSubscribeConfig 按空字段兜底语义合并进新建订阅：
// - 凡 explicit[field] == true（调用方显式传入该字段，含显式 false 或空值）一律不覆盖；
// - 凡订阅中已有非空值（如用户传入或二级分类规则已填充）一律不覆盖。
func ApplyDefaultSubscribeConfig(sub *SubscribeRecord, cfg map[string]any, explicit map[string]bool) bool {
	if sub == nil || len(cfg) == 0 {
		return false
	}
	isExplicit := func(field string) bool {
		return explicit != nil && explicit[field]
	}
	applied := false

	if !isExplicit("quality") && strings.TrimSpace(sub.Quality) == "" {
		if v := defaultConfigString(cfg, "quality"); v != "" {
			sub.Quality = v
			applied = true
		}
	}
	if !isExplicit("resolution") && strings.TrimSpace(sub.Resolution) == "" {
		if v := defaultConfigString(cfg, "resolution"); v != "" {
			sub.Resolution = v
			applied = true
		}
	}
	if !isExplicit("effect") && strings.TrimSpace(sub.Effect) == "" {
		if v := defaultConfigString(cfg, "effect"); v != "" {
			sub.Effect = v
			applied = true
		}
	}
	if !isExplicit("include") && strings.TrimSpace(sub.Include) == "" {
		if v := defaultConfigString(cfg, "include"); v != "" {
			sub.Include = v
			applied = true
		}
	}
	if !isExplicit("exclude") && strings.TrimSpace(sub.Exclude) == "" {
		if v := defaultConfigString(cfg, "exclude"); v != "" {
			sub.Exclude = v
			applied = true
		}
	}
	if !isExplicit("sites") && len(sub.Sites) == 0 {
		if v := defaultConfigInt64Slice(cfg, "sites"); len(v) > 0 {
			sub.Sites = v
			applied = true
		}
	}
	if !isExplicit("downloader") && strings.TrimSpace(sub.Downloader) == "" {
		if v := defaultConfigString(cfg, "downloader"); v != "" {
			sub.Downloader = v
			applied = true
		}
	}
	if !isExplicit("target_storage") && strings.TrimSpace(sub.TargetStorage) == "" {
		if v := defaultConfigString(cfg, "target_storage"); v != "" {
			sub.TargetStorage = v
			applied = true
		}
	}
	if !isExplicit("save_path") && strings.TrimSpace(sub.SavePath) == "" {
		if v := defaultConfigString(cfg, "save_path"); v != "" {
			expanded := ExpandSubscribeSavePath(v, sub.Name, sub.Year)
			if strings.HasPrefix(strings.ToLower(expanded), "local:") {
				expanded = strings.TrimSpace(expanded[len("local:"):])
			}
			if expanded != "" {
				sub.SavePath = expanded
				applied = true
			}
		}
	}
	if !isExplicit("filter_groups") && len(sub.FilterGroups) == 0 {
		if v := defaultConfigStringSlice(cfg, "filter_groups"); len(v) > 0 {
			sub.FilterGroups = v
			applied = true
		}
	}
	if !isExplicit("release_group") && strings.TrimSpace(sub.ReleaseGroup) == "" {
		if v := defaultConfigString(cfg, "release_group"); v != "" {
			sub.ReleaseGroup = v
			applied = true
		}
	}
	if !isExplicit("custom_words") && strings.TrimSpace(sub.CustomWords) == "" {
		if v := defaultConfigString(cfg, "custom_words"); v != "" {
			sub.CustomWords = v
			applied = true
		}
	}
	if !isExplicit("best_version") && !sub.BestVersion {
		if b, ok := defaultConfigBool(cfg, "best_version"); ok && b {
			sub.BestVersion = true
			applied = true
		}
	}
	if !isExplicit("best_version_full") && !sub.BestVersionFull && sub.Type != domain.MediaTypeMovie && sub.BestVersion {
		if b, ok := defaultConfigBool(cfg, "best_version_full"); ok && b {
			sub.BestVersionFull = true
			applied = true
		}
	}
	if !isExplicit("replace_old_on_upgrade") && !sub.ReplaceOldOnUpgrade && sub.BestVersion {
		if b, ok := defaultConfigBool(cfg, "replace_old_on_upgrade"); ok && b {
			sub.ReplaceOldOnUpgrade = true
			applied = true
		}
	}
	if !isExplicit("hold_for_best_version") && !sub.HoldForBestVersion {
		if b, ok := defaultConfigBool(cfg, "hold_for_best_version"); ok && b {
			sub.HoldForBestVersion = true
			applied = true
		}
	}
	if !isExplicit("search_imdbid") && !sub.SearchIMDBID {
		if b, ok := defaultConfigBool(cfg, "search_imdbid"); ok && b {
			sub.SearchIMDBID = true
			applied = true
		}
	}
	if !isExplicit("skip_library_check") && !sub.SkipLibraryCheck {
		if b, ok := defaultConfigBool(cfg, "skip_library_check"); ok && b {
			sub.SkipLibraryCheck = true
			applied = true
		}
	}
	if !isExplicit("include_variants") && !sub.IncludeVariants {
		if b, ok := defaultConfigBool(cfg, "include_variants"); ok && b {
			sub.IncludeVariants = true
			applied = true
		}
	}
	if !isExplicit("include_variant_types") && len(sub.IncludeVariantTypes) == 0 && sub.IncludeVariants {
		if v := defaultConfigStringSlice(cfg, "include_variant_types"); len(v) > 0 {
			if norm, err := ValidateIncludeVariantTypes(v); err == nil && len(norm) > 0 {
				sub.IncludeVariantTypes = norm
				applied = true
			}
		}
	}
	// best_version_timeout_days 故意保持 nil（留空沿用对应媒体类型全局默认），不固化拷贝默认值到单订阅，
	// 确保修改全局默认洗版时限时可动态对未显式覆盖的订阅生效；显式 0 或正数覆盖由调用方直接写入。
	return applied
}

// SubscribeBackfillFields 定义下载后自动回填支持的 6 个标准字段（与原版 SubscribeDownloadBackfill 100% 对齐）。
var SubscribeBackfillFields = []string{
	"resolution",
	"quality",
	"effect",
	"web_source",
	"include",
	"sites",
}

// IsValidSubscribeBackfillField 判断字段名是否属于合法的下载后回填字段。
func IsValidSubscribeBackfillField(field string) bool {
	f := strings.TrimSpace(field)
	for _, allowed := range SubscribeBackfillFields {
		if f == allowed {
			return true
		}
	}
	return false
}

// RuleEnabled 返回分类自动填充规则是否启用（未显式传 enabled 时默认为 true）。
func (r SubscribeCategoryRule) RuleEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

// EffectiveType 返回归一化后的媒体类型（优先读原版 type，向下兼容旧 media_type；空表示不限）。
func (r SubscribeCategoryRule) EffectiveType() domain.MediaType {
	raw := strings.TrimSpace(r.Type)
	if raw == "" {
		raw = strings.TrimSpace(r.MediaType)
	}
	if raw == "" {
		return ""
	}
	return domain.NormalizeMediaType(raw)
}

// EffectiveCategories 返回去重后的适用二级分类列表（优先读原版 categories 切片，向下兼容旧单字符串 category）。
func (r SubscribeCategoryRule) EffectiveCategories() []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		key := strings.ToLower(v)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, v)
	}
	for _, c := range r.Categories {
		add(c)
	}
	if len(out) == 0 && strings.TrimSpace(r.Category) != "" {
		for _, part := range strings.FieldsFunc(r.Category, func(ch rune) bool {
			return ch == ',' || ch == '，' || ch == '、' || ch == ';' || ch == '；' || ch == '|' || ch == '｜'
		}) {
			add(part)
		}
	}
	return out
}

// MatchSubscribeCategoryRule 按规则顺序查找首条匹配当前媒体类型与二级分类的启用规则。
func MatchSubscribeCategoryRule(mtype domain.MediaType, category string, rules []SubscribeCategoryRule) *SubscribeCategoryRule {
	cat := strings.TrimSpace(category)
	if cat == "" || len(rules) == 0 {
		return nil
	}
	normType := ""
	if mtype != "" {
		normType = string(domain.NormalizeMediaType(string(mtype)))
	}
	for i := range rules {
		rule := rules[i]
		if !rule.RuleEnabled() {
			continue
		}
		if rt := rule.EffectiveType(); rt != "" && normType != "" && string(rt) != normType {
			continue
		}
		for _, rc := range rule.EffectiveCategories() {
			if strings.EqualFold(rc, cat) {
				matched := rule
				return &matched
			}
		}
	}
	return nil
}

// ExpandSubscribeSavePath 将保存路径中的 {name} 占位符替换为「片名 (年份)」或「片名」。
func ExpandSubscribeSavePath(tpl, name, year string) string {
	path := strings.TrimSpace(tpl)
	if path == "" {
		return ""
	}
	title := strings.TrimSpace(name)
	if title == "" || !strings.Contains(path, "{name}") {
		return path
	}
	yr := strings.TrimSpace(year)
	displayName := title
	if yr != "" && !strings.Contains(title, "("+yr+")") {
		displayName = title + " (" + yr + ")"
	}
	// 防止路径穿越符污染替换结果
	displayName = strings.NewReplacer("/", "_", "\\", "_", ":", "：", "*", "", "?", "", "\"", "", "<", "", ">", "", "|", "").Replace(displayName)
	return strings.ReplaceAll(path, "{name}", strings.TrimSpace(displayName))
}

// ApplySubscribeCategoryRule 按“只填充空字段、不覆盖用户显式传入”的原则，把命中的分类规则写入订阅对象。
func ApplySubscribeCategoryRule(sub *SubscribeRecord, rule *SubscribeCategoryRule) bool {
	if sub == nil || rule == nil {
		return false
	}
	applied := false
	if strings.TrimSpace(sub.Resolution) == "" && strings.TrimSpace(rule.Resolution) != "" {
		sub.Resolution = strings.TrimSpace(rule.Resolution)
		applied = true
	}
	if strings.TrimSpace(sub.Quality) == "" && strings.TrimSpace(rule.Quality) != "" {
		sub.Quality = strings.TrimSpace(rule.Quality)
		applied = true
	}
	if strings.TrimSpace(sub.Effect) == "" && strings.TrimSpace(rule.Effect) != "" {
		sub.Effect = strings.TrimSpace(rule.Effect)
		applied = true
	}
	if strings.TrimSpace(sub.Include) == "" && strings.TrimSpace(rule.Include) != "" {
		sub.Include = strings.TrimSpace(rule.Include)
		applied = true
	}
	if strings.TrimSpace(sub.Exclude) == "" && strings.TrimSpace(rule.Exclude) != "" {
		sub.Exclude = strings.TrimSpace(rule.Exclude)
		applied = true
	}
	if len(sub.Sites) == 0 && len(rule.Sites) > 0 {
		sub.Sites = append([]int64(nil), rule.Sites...)
		applied = true
	}
	if len(sub.FilterGroups) == 0 && len(rule.FilterGroups) > 0 {
		sub.FilterGroups = append([]string(nil), rule.FilterGroups...)
		applied = true
	}
	if strings.TrimSpace(sub.Downloader) == "" && strings.TrimSpace(rule.Downloader) != "" {
		sub.Downloader = strings.TrimSpace(rule.Downloader)
		applied = true
	}
	if strings.TrimSpace(sub.SavePath) == "" && strings.TrimSpace(rule.SavePath) != "" {
		sub.SavePath = ExpandSubscribeSavePath(rule.SavePath, sub.Name, sub.Year)
		applied = true
	}
	if !sub.BestVersion && rule.BestVersion {
		sub.BestVersion = true
		applied = true
	}
	if !sub.HoldForBestVersion && rule.HoldForBest {
		sub.HoldForBestVersion = true
		applied = true
	}
	return applied
}

type backfillOptionRule struct {
	re    *regexp.Regexp
	value string
}

var (
	backfillResolutions = []backfillOptionRule{
		{re: regexp.MustCompile(`(?i)4K|2160p|x2160`), value: `4K|2160p|x2160`},
		{re: regexp.MustCompile(`(?i)1080[pi]|x1080`), value: `1080[pi]|x1080`},
		{re: regexp.MustCompile(`(?i)720[pi]|x720`), value: `720[pi]|x720`},
	}
	backfillQualities = []backfillOptionRule{
		{re: regexp.MustCompile(`(?i)Remux`), value: `Remux`},
		{re: regexp.MustCompile(`(?i)Blu-?Ray`), value: `Blu-?Ray`},
		{re: regexp.MustCompile(`(?i)UHD|UltraHD`), value: `UHD|UltraHD`},
		{re: regexp.MustCompile(`(?i)WEB-?DL|WEB-?RIP`), value: `WEB-?DL|WEB-?RIP`},
		{re: regexp.MustCompile(`(?i)HDTV`), value: `HDTV`},
	}
	backfillEffects = []backfillOptionRule{
		{re: regexp.MustCompile(`(?i)Dolby[\s.-]*Vision|DOVI|(?:^|[^A-Za-z0-9])DV(?:$|[^A-Za-z0-9])`), value: `Dolby[\s.]+Vision|DOVI|[\s.]+DV[\s.]+`},
		{re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])HDR(?:$|[^A-Za-z0-9])|HDR10\+?`), value: `[\s.]+HDR[\s.]+|HDR10|HDR10\+`},
		{re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])SDR(?:$|[^A-Za-z0-9])`), value: `[\s.]+SDR[\s.]+`},
	}
	reHDRVividTitle = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])HDR[\s._-]*Vivid(?:$|[^A-Za-z0-9])`)
	reBackfillWeb   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(CR|Crunchyroll|NF|Netflix|AMZN|Amazon|DSNP|ATVP|HMAX|MAX|HULU|B-Global|B-Intl|Bilibili|Baha|Bahamut|KKTV|ABEMA|MyVideo|friDay|IQ|iQIYI|YOUKU|MGTV|WeTV|Viu|Disney\+|AppleTV\+)(?:$|[^A-Za-z0-9])`)
	reControlChars  = regexp.MustCompile(`[\x00-\x1f\x7f]+`)
	reRegexMeta     = regexp.MustCompile(`([.^$*+?{}\[\]\\|()])`)
)

func matchBackfillOption(raw string, rules []backfillOptionRule) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, r := range rules {
		if r.re.MatchString(s) {
			return r.value
		}
	}
	return ""
}

func matchesBackfillSource(pattern, rawTitle, rawContent string) bool {
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return false
	}
	if rawTitle != "" && re.MatchString(rawTitle) {
		return true
	}
	return rawContent != "" && re.MatchString(rawContent)
}

func cleanBackfillToken(raw string) string {
	s := reControlChars.ReplaceAllString(strings.TrimSpace(raw), " ")
	return strings.TrimSpace(s)
}

func extractBackfillWebSource(rawTitle, rawContent string) string {
	if rawTitle != "" {
		if m := reBackfillWeb.FindStringSubmatch(rawTitle); len(m) > 1 {
			return cleanBackfillToken(m[1])
		}
	}
	if rawContent != "" {
		if m := reBackfillWeb.FindStringSubmatch(rawContent); len(m) > 1 {
			return cleanBackfillToken(m[1])
		}
	}
	return ""
}

// BackfillSubscribeFromDownload 按原版 SubscribeDownloadBackfill 契约，在非洗版剧集下载后将指定空字段回填至订阅：
// 1. 仅填充订阅中原本为空的字段，绝不覆盖用户手填规则；
// 2. 分辨率/质量/特效映射为与订阅编辑下拉完全一致的正则选项，并验证与源种子标题自洽；
// 3. web_source 与 include 同时启用时按源标题中出现的先后顺序以 `.+` 拼接写入 sub.Include；
// 4. sites 仅在全局 RssSites 为空或包含当前下载站点时回填；
// 5. 返回实际发生回填的字段名列表，同步记录至 sub.Note["backfill_fields"]。
func BackfillSubscribeFromDownload(
	sub *SubscribeRecord,
	tor domain.TorrentInfo,
	parsed *domain.ParsedMedia,
	fields []string,
	rssSites []int64,
) []string {
	if sub == nil || parsed == nil || len(fields) == 0 {
		return nil
	}
	// 洗版订阅或非剧集跳过下载后回填，避免锁死升级范围
	if sub.BestVersion || sub.Type != domain.MediaTypeTV {
		return nil
	}

	fieldSet := make(map[string]bool, len(fields))
	for _, f := range fields {
		if k := strings.TrimSpace(f); k != "" {
			fieldSet[k] = true
		}
	}
	if len(fieldSet) == 0 {
		return nil
	}

	rawTitle := strings.TrimSpace(tor.Title)
	if rawTitle == "" {
		rawTitle = strings.TrimSpace(parsed.Title)
	}
	rawDesc := strings.TrimSpace(tor.Description)
	rawContent := rawTitle
	if rawDesc != "" {
		rawContent = strings.TrimSpace(rawTitle + " " + rawDesc)
	}

	var updated []string
	markBackfilled := func(field string) {
		updated = append(updated, field)
		if sub.Note == nil {
			sub.Note = make(map[string]any)
		}
		var list []string
		switch raw := sub.Note["backfill_fields"].(type) {
		case []string:
			list = append(list, raw...)
		case []any:
			for _, it := range raw {
				if s, ok := it.(string); ok && s != "" {
					list = append(list, s)
				}
			}
		}
		list = appendUniqueStr(list, field)
		sub.Note["backfill_fields"] = list
	}

	if fieldSet["resolution"] && strings.TrimSpace(sub.Resolution) == "" {
		if val := matchBackfillOption(parsed.ResourcePix, backfillResolutions); val != "" && matchesBackfillSource(val, rawTitle, rawContent) {
			sub.Resolution = val
			markBackfilled("resolution")
		}
	}

	if fieldSet["quality"] && strings.TrimSpace(sub.Quality) == "" {
		if val := matchBackfillOption(parsed.ResourceType, backfillQualities); val != "" && matchesBackfillSource(val, rawTitle, rawContent) {
			sub.Quality = val
			markBackfilled("quality")
		}
	}

	if fieldSet["effect"] && strings.TrimSpace(sub.Effect) == "" {
		val := matchBackfillOption(parsed.ResourceEffect, backfillEffects)
		// 二次防线：若原标题仅包含 HDR Vivid 拆词而无独立普通 HDR，禁止误填普通 HDR
		if val == `[\s.]+HDR[\s.]+|HDR10|HDR10\+` && rawTitle != "" && reHDRVividTitle.MatchString(rawTitle) {
			stripped := reHDRVividTitle.ReplaceAllString(rawTitle, " ")
			if !matchesBackfillSource(val, stripped, stripped) {
				val = ""
			}
		}
		if val != "" && matchesBackfillSource(val, rawTitle, rawContent) {
			sub.Effect = val
			markBackfilled("effect")
		}
	}

	if (fieldSet["web_source"] || fieldSet["include"]) && strings.TrimSpace(sub.Include) == "" {
		type tokenItem struct {
			text string
			pos  int
		}
		contentFolded := strings.ToLower(rawContent)
		titleFolded := strings.ToLower(rawTitle)
		var candidates []string
		if fieldSet["web_source"] {
			if ws := extractBackfillWebSource(rawTitle, rawContent); ws != "" {
				candidates = append(candidates, ws)
			}
		}
		if fieldSet["include"] {
			group := cleanBackfillToken(firstNonEmptyStr(parsed.ReleaseGroupSource, parsed.ResourceTeam))
			if group != "" {
				if strings.Contains(group, "@") && contentFolded != "" && !strings.Contains(contentFolded, strings.ToLower(group)) {
					for _, seg := range strings.Split(group, "@") {
						if cs := cleanBackfillToken(seg); cs != "" {
							candidates = append(candidates, cs)
						}
					}
				} else {
					candidates = append(candidates, group)
				}
			}
		}

		// 去重 + 校验存在于源标题/描述中，并按在源标题中的先后顺序拼接
		var tokens []tokenItem
		seen := make(map[string]struct{})
		for _, tok := range candidates {
			low := strings.ToLower(tok)
			if _, ok := seen[low]; ok {
				continue
			}
			if contentFolded != "" && !strings.Contains(contentFolded, low) {
				continue
			}
			// 若已被另一个更长 token 包含则跳过，避免重复片段
			pos := strings.Index(titleFolded, low)
			if pos < 0 {
				pos = strings.Index(contentFolded, low)
			}
			if pos < 0 {
				pos = len(tokens)
			}
			seen[low] = struct{}{}
			tokens = append(tokens, tokenItem{text: tok, pos: pos})
		}
		if len(tokens) > 1 {
			sort.SliceStable(tokens, func(i, j int) bool { return tokens[i].pos < tokens[j].pos })
		}
		if len(tokens) > 0 {
			escaped := make([]string, 0, len(tokens))
			for _, tk := range tokens {
				escaped = append(escaped, reRegexMeta.ReplaceAllString(tk.text, `\$1`))
			}
			pattern := strings.Join(escaped, ".+")
			if matchesBackfillSource(pattern, rawTitle, rawContent) {
				sub.Include = pattern
				markBackfilled("include")
			}
		}
	}

	if fieldSet["sites"] && len(sub.Sites) == 0 && tor.SiteID > 0 {
		allowed := len(rssSites) == 0
		for _, sid := range rssSites {
			if sid == tor.SiteID {
				allowed = true
				break
			}
		}
		if allowed {
			sub.Sites = []int64{tor.SiteID}
			markBackfilled("sites")
		}
	}

	return updated
}
