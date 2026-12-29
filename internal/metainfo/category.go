package metainfo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
	"gopkg.in/yaml.v3"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxCategoryRangeSpan = 1000

	// CategorySourceDB 表示当前生效配置来源于数据库 systemconfig("CategoryConfig")。
	CategorySourceDB = "db"
	// CategorySourceMigratedYAML 表示本次启动从存量磁盘 category.yaml 自动一次性迁移入库。
	CategorySourceMigratedYAML = "migrated_yaml"
	// CategorySourceBuiltin 表示当前生效配置直接来源于内置标准预设（无 DB 与磁盘覆写）。
	CategorySourceBuiltin = "builtin"
)

// CategoryRule 描述单个二级分类及其多维度匹配条件（保序存储）。
type CategoryRule struct {
	Name       string            `json:"name"`
	Conditions map[string]string `json:"conditions,omitempty"`
}

// CategoryConfig 描述有序电影/剧集二级分类策略。
type CategoryConfig struct {
	Movie []CategoryRule `json:"movie"`
	TV    []CategoryRule `json:"tv"`
}

// CategoryConfigPayload 描述落库到 systemconfig("CategoryConfig") 的结构化 JSON 载荷。
type CategoryConfigPayload struct {
	Version int            `json:"version"`
	Movie   []CategoryRule `json:"movie"`
	TV      []CategoryRule `json:"tv"`
}

// CategoryMatcher 负责加载、校验、原子保存并执行多维度二级分类。
type CategoryMatcher struct {
	mu       sync.RWMutex
	filePath string
	rawYAML  string
	source   string
	config   CategoryConfig
}

// NewCategoryMatcherFromConfig 从结构化有序配置构造纯内存二级分类器。
func NewCategoryMatcherFromConfig(cfg CategoryConfig, source string) (*CategoryMatcher, error) {
	clean, err := ValidateAndNormalizeCategoryConfig(cfg)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(source) == "" {
		source = CategorySourceBuiltin
	}
	return &CategoryMatcher{
		rawYAML: RenderCategoryYAML(clean),
		source:  source,
		config:  clean,
	}, nil
}

// NewCategoryMatcherFromYAML 从 YAML 原文构造二级分类器。
func NewCategoryMatcherFromYAML(rawYAML string) (*CategoryMatcher, error) {
	cfg, err := ParseCategoryYAML(rawYAML)
	if err != nil {
		return nil, err
	}
	return &CategoryMatcher{
		rawYAML: rawYAML,
		source:  CategorySourceDB,
		config:  cfg,
	}, nil
}

// NewCategoryMatcherFromFile 从文件路径加载二级分类策略（保留用于文件级单测与显式磁盘模式兼容）。
func NewCategoryMatcherFromFile(filePath string, defaultYAML string) (*CategoryMatcher, error) {
	m := &CategoryMatcher{filePath: filePath, source: CategorySourceMigratedYAML}
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) && defaultYAML != "" {
			if werr := atomicWriteWithBackup(filePath, []byte(defaultYAML)); werr != nil {
				return nil, werr
			}
			data = []byte(defaultYAML)
			m.source = CategorySourceBuiltin
		} else {
			return nil, err
		}
	}
	cfg, err := ParseCategoryYAML(string(data))
	if err != nil {
		return nil, err
	}
	m.rawYAML = string(data)
	m.config = cfg
	return m, nil
}

// ValidateAndNormalizeCategoryConfig 对结构化二级分类配置执行路径安全、条件键与同分区重名校验，并返回干净的深拷贝。
func ValidateAndNormalizeCategoryConfig(cfg CategoryConfig) (CategoryConfig, error) {
	if len(cfg.Movie)+len(cfg.TV) == 0 {
		return CategoryConfig{}, fmt.Errorf("二级分类策略至少需要定义 1 个分类")
	}
	validateSection := func(section string, in []CategoryRule) ([]CategoryRule, error) {
		out := make([]CategoryRule, 0, len(in))
		seen := make(map[string]struct{}, len(in))
		for _, r := range in {
			name, _, err := domain.ValidateCategoryPath(r.Name)
			if err != nil {
				return nil, fmt.Errorf("%s 下的%w", section, err)
			}
			if _, dup := seen[name]; dup {
				return nil, fmt.Errorf("%s 下存在重复的二级分类名称 %q", section, name)
			}
			seen[name] = struct{}{}
			var cleanConds map[string]string
			if len(r.Conditions) > 0 {
				for rawK, rawV := range r.Conditions {
					ck := strings.TrimSpace(rawK)
					if !isValidCategoryConditionKey(ck) {
						return nil, fmt.Errorf("二级分类 %q 包含非法的条件键 %q", name, ck)
					}
					cv := strings.TrimSpace(rawV)
					if cv == "" {
						continue
					}
					if ck == "title" {
						if _, _, rerr := compileCategoryTitleRegex(cv); rerr != nil {
							return nil, fmt.Errorf("二级分类 %q 的 title 正则 %q 无效: %w", name, cv, rerr)
						}
					}
					if cleanConds == nil {
						cleanConds = make(map[string]string, len(r.Conditions))
					}
					cleanConds[ck] = cv
				}
			}
			out = append(out, CategoryRule{
				Name:       name,
				Conditions: cleanConds,
			})
		}
		return out, nil
	}
	movie, err := validateSection("movie", cfg.Movie)
	if err != nil {
		return CategoryConfig{}, err
	}
	tv, err := validateSection("tv", cfg.TV)
	if err != nil {
		return CategoryConfig{}, err
	}
	return CategoryConfig{Movie: movie, TV: tv}, nil
}

// ParseCategoryConfigFromAny 将数据库 systemconfig 读取到的任意 JSON 对象解析并校验为有序 CategoryConfig。
func ParseCategoryConfigFromAny(raw any) (CategoryConfig, bool, error) {
	if raw == nil {
		return CategoryConfig{}, false, nil
	}
	var payload struct {
		Version    int            `json:"version"`
		Movie      []CategoryRule `json:"movie"`
		TV         []CategoryRule `json:"tv"`
		MovieRules []CategoryRule `json:"movie_rules"`
		TVRules    []CategoryRule `json:"tv_rules"`
	}
	switch v := raw.(type) {
	case CategoryConfig:
		clean, err := ValidateAndNormalizeCategoryConfig(v)
		return clean, err == nil, err
	case CategoryConfigPayload:
		clean, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{Movie: v.Movie, TV: v.TV})
		return clean, err == nil, err
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return CategoryConfig{}, false, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return CategoryConfig{}, false, err
		}
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return CategoryConfig{}, false, err
		}
		if err := json.Unmarshal(b, &payload); err != nil {
			return CategoryConfig{}, false, err
		}
	}
	movie := payload.Movie
	if len(movie) == 0 && len(payload.MovieRules) > 0 {
		movie = payload.MovieRules
	}
	tv := payload.TV
	if len(tv) == 0 && len(payload.TVRules) > 0 {
		tv = payload.TVRules
	}
	if len(movie)+len(tv) == 0 {
		return CategoryConfig{}, false, nil
	}
	clean, err := ValidateAndNormalizeCategoryConfig(CategoryConfig{Movie: movie, TV: tv})
	if err != nil {
		return CategoryConfig{}, false, err
	}
	return clean, true, nil
}

// RenderCategoryYAML 将有序 CategoryConfig 渲染为严格保序、兼容 V2 的规范 YAML 文本。
func RenderCategoryYAML(cfg CategoryConfig) string {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	appendSection := func(sectionName string, rules []CategoryRule) {
		secNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, rule := range rules {
			nameNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: rule.Name}
			if len(rule.Conditions) == 0 {
				secNode.Content = append(secNode.Content, nameNode, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"})
				continue
			}
			condMap := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			keys := orderedCategoryConditionKeys(rule.Conditions)
			for _, k := range keys {
				v := strings.TrimSpace(rule.Conditions[k])
				if v == "" {
					continue
				}
				valNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
				if shouldSingleQuoteCategoryValue(v) {
					valNode.Style = yaml.SingleQuotedStyle
				}
				condMap.Content = append(condMap.Content,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
					valNode,
				)
			}
			if len(condMap.Content) == 0 {
				secNode.Content = append(secNode.Content, nameNode, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"})
			} else {
				secNode.Content = append(secNode.Content, nameNode, condMap)
			}
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: sectionName},
			secNode,
		)
	}
	if len(cfg.Movie) > 0 || len(cfg.TV) == 0 {
		appendSection("movie", cfg.Movie)
	}
	if len(cfg.TV) > 0 || len(cfg.Movie) == 0 {
		appendSection("tv", cfg.TV)
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(doc)
	_ = enc.Close()
	return buf.String()
}

func orderedCategoryConditionKeys(conds map[string]string) []string {
	priority := map[string]int{
		"genre_ids":            1,
		"origin_country":       2,
		"production_countries": 3,
		"original_language":    4,
		"release_year":         5,
		"keywords":             6,
		"title":                7,
	}
	keys := make([]string, 0, len(conds))
	for k := range conds {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		pi, oki := priority[keys[i]]
		pj, okj := priority[keys[j]]
		if oki && okj {
			return pi < pj
		}
		if oki != okj {
			return oki
		}
		return keys[i] < keys[j]
	})
	return keys
}

func shouldSingleQuoteCategoryValue(v string) bool {
	if v == "" {
		return false
	}
	if isAllASCIIDigits(v) {
		return true
	}
	if strings.ContainsAny(v, ",!:#{}[]&*?|-<>=%@`") {
		return true
	}
	low := strings.ToLower(v)
	return low == "true" || low == "false" || low == "null" || low == "yes" || low == "no"
}

// ParseCategoryYAML 使用 yaml.Node 严格保序解析并深度校验 movie / tv 二级分类定义。
func ParseCategoryYAML(raw string) (CategoryConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return CategoryConfig{}, fmt.Errorf("category.yaml 内容不能为空")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return CategoryConfig{}, fmt.Errorf("解析 category.yaml 失败: %w", err)
	}
	if len(doc.Content) == 0 {
		return CategoryConfig{}, fmt.Errorf("category.yaml 内容为空或不包含有效映射")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return CategoryConfig{}, fmt.Errorf("category.yaml 顶层必须为 YAML 映射")
	}
	var cfg CategoryConfig
	hasMovieOrTV := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		val := root.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return CategoryConfig{}, fmt.Errorf("category.yaml 顶层键必须为标量字符串")
		}
		key := strings.TrimSpace(keyNode.Value)
		switch key {
		case "movie":
			hasMovieOrTV = true
			rules, err := parseOrderedCategorySectionStrict("movie", val)
			if err != nil {
				return CategoryConfig{}, err
			}
			cfg.Movie = rules
		case "tv":
			hasMovieOrTV = true
			rules, err := parseOrderedCategorySectionStrict("tv", val)
			if err != nil {
				return CategoryConfig{}, err
			}
			cfg.TV = rules
		default:
			return CategoryConfig{}, fmt.Errorf("category.yaml 包含不支持的顶层键 %q（仅允许 movie 和 tv）", key)
		}
	}
	if !hasMovieOrTV {
		return CategoryConfig{}, fmt.Errorf("category.yaml 顶层必须至少包含 movie 或 tv 节点")
	}
	if len(cfg.Movie)+len(cfg.TV) == 0 {
		return CategoryConfig{}, fmt.Errorf("category.yaml 至少需要定义 1 个二级分类")
	}
	return cfg, nil
}

func isValidCategoryConditionKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func parseOrderedCategorySectionStrict(section string, node *yaml.Node) ([]CategoryRule, error) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("category.yaml 中 %q 节点值必须为 YAML 映射", section)
	}
	rules := make([]CategoryRule, 0, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		nameNode := node.Content[i]
		condNode := node.Content[i+1]
		if nameNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("category.yaml 中 %s 下的二级分类名称必须为字符串", section)
		}
		if strings.TrimSpace(nameNode.Value) == "" {
			return nil, fmt.Errorf("category.yaml 中 %s 下的二级分类名称不能为空", section)
		}
		name, _, err := domain.ValidateCategoryPath(nameNode.Value)
		if err != nil {
			return nil, fmt.Errorf("category.yaml 中 %s 下的%w", section, err)
		}
		rule := CategoryRule{Name: name}
		switch {
		case condNode == nil || (condNode.Kind == yaml.ScalarNode && condNode.Tag == "!!null"):
			// 空条件兜底分类（如 外语电影: / 外语电影: null / 外语电影: ~）
		case condNode.Kind == yaml.MappingNode:
			if len(condNode.Content) > 0 {
				rule.Conditions = make(map[string]string, len(condNode.Content)/2)
				for j := 0; j+1 < len(condNode.Content); j += 2 {
					ckNode := condNode.Content[j]
					cvNode := condNode.Content[j+1]
					if ckNode.Kind != yaml.ScalarNode {
						return nil, fmt.Errorf("二级分类 %q 的条件键必须为字符串", name)
					}
					ck := strings.TrimSpace(ckNode.Value)
					if !isValidCategoryConditionKey(ck) {
						return nil, fmt.Errorf("二级分类 %q 包含非法的条件键 %q", name, ck)
					}
					if cvNode == nil || (cvNode.Kind != yaml.ScalarNode && cvNode.Kind != yaml.SequenceNode) {
						return nil, fmt.Errorf("二级分类 %q 条件 %q 的值必须为字符串/标量或列表", name, ck)
					}
					if cvNode.Kind == yaml.SequenceNode {
						for _, ch := range cvNode.Content {
							if ch.Kind != yaml.ScalarNode {
								return nil, fmt.Errorf("二级分类 %q 条件 %q 的列表元素必须为标量", name, ck)
							}
						}
					}
					valStr := formatYAMLValue(cvNode)
					if ck == "title" && valStr != "" {
						if _, _, rerr := compileCategoryTitleRegex(valStr); rerr != nil {
							return nil, fmt.Errorf("二级分类 %q 的 title 正则 %q 无效: %w", name, valStr, rerr)
						}
					}
					rule.Conditions[ck] = valStr
				}
			}
		default:
			return nil, fmt.Errorf("二级分类 %q 的条件定义必须为 YAML 映射（或留空作为兜底分类）", name)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func formatYAMLValue(node *yaml.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind {
	case yaml.SequenceNode:
		var items []string
		for _, ch := range node.Content {
			if v := strings.TrimSpace(ch.Value); v != "" {
				items = append(items, v)
			}
		}
		return strings.Join(items, ",")
	default:
		return strings.TrimSpace(node.Value)
	}
}

// Config 返回当前只读分类配置深拷贝快照。
func (m *CategoryMatcher) Config() CategoryConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return CloneCategoryConfig(m.config)
}

// Source 返回当前生效配置的来源标识（db | migrated_yaml | builtin）。
func (m *CategoryMatcher) Source() string {
	if m == nil {
		return CategorySourceBuiltin
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if strings.TrimSpace(m.source) == "" {
		return CategorySourceBuiltin
	}
	return m.source
}

// SetSource 更新当前配置来源标识（例如迁移或持久化后刷新）。
func (m *CategoryMatcher) SetSource(source string) {
	if m == nil || strings.TrimSpace(source) == "" {
		return
	}
	m.mu.Lock()
	m.source = strings.TrimSpace(source)
	m.mu.Unlock()
}

// RenderYAML 基于当前内存有序配置实时渲染规范保序 YAML。
func (m *CategoryMatcher) RenderYAML() string {
	if m == nil {
		return DefaultCategoryYAML()
	}
	m.mu.RLock()
	cfg := CloneCategoryConfig(m.config)
	m.mu.RUnlock()
	return RenderCategoryYAML(cfg)
}

// RawYAML 返回当前 YAML 文本（若通过原始 YAML 写入则保留注释，否则实时渲染规范 YAML）。
func (m *CategoryMatcher) RawYAML() string {
	if m == nil {
		return DefaultCategoryYAML()
	}
	m.mu.RLock()
	raw := m.rawYAML
	cfg := m.config
	m.mu.RUnlock()
	if strings.TrimSpace(raw) != "" {
		return raw
	}
	return RenderCategoryYAML(cfg)
}

// SaveConfig 校验、归一化并原子热重载结构化二级分类配置（不写入磁盘文件）。
func (m *CategoryMatcher) SaveConfig(cfg CategoryConfig) error {
	clean, err := ValidateAndNormalizeCategoryConfig(cfg)
	if err != nil {
		return err
	}
	rendered := RenderCategoryYAML(clean)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config = clean
	m.rawYAML = rendered
	m.source = CategorySourceDB
	return nil
}

// SaveRawYAML 校验、原子保存并热重载 YAML 格式二级分类（若显式绑定了磁盘文件则保留 .bak 原子写盘兼容）。
func (m *CategoryMatcher) SaveRawYAML(raw string) error {
	cfg, err := ParseCategoryYAML(raw)
	if err != nil {
		return err
	}
	clean, err := ValidateAndNormalizeCategoryConfig(cfg)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filePath != "" {
		if err := atomicWriteWithBackup(m.filePath, []byte(raw)); err != nil {
			return err
		}
	}
	m.rawYAML = raw
	m.config = clean
	m.source = CategorySourceDB
	return nil
}

func atomicWriteWithBackup(filePath string, data []byte) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if old, err := os.ReadFile(filePath); err == nil {
		_ = os.WriteFile(filePath+".bak", old, 0o644)
	}
	tmp := filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filePath)
}

// Match 根据媒体类型与 TMDB 信息字典匹配首个命中的二级分类目录名。
func (m *CategoryMatcher) Match(mediaType domain.MediaType, tmdbInfo map[string]any) string {
	if m == nil || len(tmdbInfo) == 0 {
		return ""
	}
	m.mu.RLock()
	var rules []CategoryRule
	switch mediaType {
	case domain.MediaTypeMovie:
		rules = m.config.Movie
	case domain.MediaTypeTV:
		rules = m.config.TV
	default:
		m.mu.RUnlock()
		return ""
	}
	m.mu.RUnlock()
	return matchCategoryRules(rules, tmdbInfo)
}

// MatchMediaInfo 直接基于 domain.MediaInfo 匹配二级分类目录名。
func (m *CategoryMatcher) MatchMediaInfo(info *domain.MediaInfo) string {
	if m == nil || info == nil {
		return ""
	}
	dict := make(map[string]any, 8)
	for k, v := range info.Extra {
		dict[k] = v
	}
	if info.OriginalLanguage != "" {
		dict["original_language"] = info.OriginalLanguage
	}
	if info.ReleaseDate != "" {
		dict["release_date"] = info.ReleaseDate
		dict["first_air_date"] = info.ReleaseDate
	} else if info.Year != "" {
		dict["release_date"] = info.Year
		dict["first_air_date"] = info.Year
	}
	if len(info.OriginCountry) > 0 {
		if dict["origin_country"] == nil {
			dict["origin_country"] = info.OriginCountry
		}
		if dict["production_countries"] == nil {
			dict["production_countries"] = info.OriginCountry
		}
	}
	if len(info.GenreIDs) > 0 {
		dict["genre_ids"] = info.GenreIDs
	} else if len(info.Genres) > 0 && dict["genre_ids"] == nil {
		dict["genre_ids"] = info.Genres
	}
	if len(info.Keywords) > 0 && dict["keywords"] == nil {
		dict["keywords"] = info.Keywords
	}
	var titles []string
	for _, t := range []string{info.Title, info.OriginalTitle, info.EnTitle} {
		if s := strings.TrimSpace(t); s != "" {
			titles = append(titles, s)
		}
	}
	if len(titles) > 0 && dict["title"] == nil {
		dict["title"] = titles
	}
	return m.Match(info.Type, dict)
}

func compileCategoryTitleRegex(expr string) (*regexp2.Regexp, bool, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, false, nil
	}
	negated := false
	if strings.HasPrefix(trimmed, "!") {
		negated = true
		trimmed = strings.TrimSpace(trimmed[1:])
	}
	if trimmed == "" {
		return nil, negated, fmt.Errorf("标题正则不能为空")
	}
	if hasOverlayReDoSRisk(trimmed) {
		return nil, negated, fmt.Errorf("标题正则存在 ReDoS 回溯风险，请简化量词")
	}
	re, err := compileSafeRegexp2(trimmed, regexp2.IgnoreCase)
	if err != nil {
		return nil, negated, err
	}
	return re, negated, nil
}

func matchCategoryTitleCondition(condExpr string, info map[string]any) bool {
	re, negated, err := compileCategoryTitleRegex(condExpr)
	if err != nil {
		return false
	}
	if re == nil {
		return true
	}
	candidates := extractCategoryTitleCandidates(info)
	if len(candidates) == 0 {
		return negated
	}
	matched := false
	for _, cand := range candidates {
		ok, merr := re.MatchString(cand)
		if merr == nil && ok {
			matched = true
			break
		}
	}
	if negated {
		return !matched
	}
	return matched
}

func extractCategoryTitleCandidates(info map[string]any) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	addStr := func(raw any) {
		if raw == nil {
			return
		}
		switch v := raw.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				if _, ok := seen[s]; !ok {
					seen[s] = struct{}{}
					out = append(out, s)
				}
			}
		case []string:
			for _, item := range v {
				if s := strings.TrimSpace(item); s != "" {
					if _, ok := seen[s]; !ok {
						seen[s] = struct{}{}
						out = append(out, s)
					}
				}
			}
		case []any:
			for _, item := range v {
				if item == nil {
					continue
				}
				if s := strings.TrimSpace(fmt.Sprint(item)); s != "" && s != "<nil>" {
					if _, ok := seen[s]; !ok {
						seen[s] = struct{}{}
						out = append(out, s)
					}
				}
			}
		}
	}
	for _, k := range []string{"title", "name", "original_title", "original_name", "en_title"} {
		addStr(info[k])
	}
	return out
}

func matchCategoryRules(rules []CategoryRule, info map[string]any) string {
	for _, rule := range rules {
		if len(rule.Conditions) == 0 {
			// 空条件为默认兜底分类（如 外语电影 / 欧美剧）
			return rule.Name
		}
		matchedAll := true
		for attr, condExpr := range rule.Conditions {
			if attr == "title" {
				if !matchCategoryTitleCondition(condExpr, info) {
					matchedAll = false
					break
				}
				continue
			}
			includes, excludes := parseCategoryRuleValues(condExpr)
			actuals := extractCategoryAttrValues(attr, info)
			if len(actuals) == 0 {
				// 有正向条件但字段缺失 -> 不匹配
				if len(includes) > 0 {
					matchedAll = false
					break
				}
				continue
			}
			// 任一实际值命中排除列表则淘汰
			excluded := false
			for _, act := range actuals {
				if containsUpper(excludes, act) {
					excluded = true
					break
				}
			}
			if excluded {
				matchedAll = false
				break
			}
			// 若配置了正向值，至少有一个实际值命中
			if len(includes) > 0 {
				hit := false
				for _, act := range actuals {
					if containsUpper(includes, act) {
						hit = true
						break
					}
				}
				if !hit {
					matchedAll = false
					break
				}
			}
		}
		if matchedAll {
			return rule.Name
		}
	}
	return ""
}

func parseCategoryRuleValues(expr string) (includes []string, excludes []string) {
	trimmedExpr := strings.TrimSpace(expr)
	// MoviePilot 兼容语法：整体以 `!` 开头（如 `!zh,cn,bo,za`）表示排除列表中的所有项
	wholeNeg := strings.HasPrefix(trimmedExpr, "!")
	if wholeNeg {
		trimmedExpr = strings.TrimSpace(trimmedExpr[1:])
	}
	for _, raw := range strings.Split(trimmedExpr, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		isNeg := wholeNeg
		if strings.HasPrefix(tok, "!") {
			isNeg = true
			tok = strings.TrimSpace(tok[1:])
		}
		if tok == "" {
			continue
		}
		// 支持年份/数字区间 YYYY-YYYY（受 maxCategoryRangeSpan 保护）
		var expanded []string
		if parts := strings.Split(tok, "-"); len(parts) == 2 && isAllASCIIDigits(strings.TrimSpace(parts[0])) && isAllASCIIDigits(strings.TrimSpace(parts[1])) {
			b, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
			e, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
			if e >= b && e-b <= maxCategoryRangeSpan {
				for v := b; v <= e; v++ {
					expanded = append(expanded, strconv.Itoa(v))
				}
			} else {
				expanded = append(expanded, strings.ToUpper(tok))
			}
		} else {
			expanded = append(expanded, strings.ToUpper(tok))
		}
		if isNeg {
			excludes = append(excludes, expanded...)
		} else {
			includes = append(includes, expanded...)
		}
	}
	return includes, excludes
}

func extractCategoryAttrValues(attr string, info map[string]any) []string {
	var raw any
	if attr == "release_year" {
		raw = info["release_date"]
		if raw == nil || fmt.Sprint(raw) == "" {
			raw = info["first_air_date"]
		}
		if raw != nil {
			s := strings.TrimSpace(fmt.Sprint(raw))
			if len(s) >= 4 {
				return []string{strings.ToUpper(s[:4])}
			}
		}
		return nil
	}
	if attr == "keywords" {
		return extractCategoryKeywordValues(info["keywords"])
	}
	raw = info[attr]
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case bool:
		if v {
			return []string{"TRUE"}
		}
		return []string{"FALSE"}
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		return []string{strings.ToUpper(s)}
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, strings.ToUpper(s))
			}
		}
		return out
	case []int:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, strconv.Itoa(item))
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if item == nil {
				continue
			}
			if attr == "production_countries" {
				if mp, ok := item.(map[string]any); ok {
					if iso := strings.TrimSpace(fmt.Sprint(mp["iso_3166_1"])); iso != "" && iso != "<nil>" {
						out = append(out, strings.ToUpper(iso))
					}
					continue
				}
			}
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, strings.ToUpper(s))
			}
		}
		return out
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			return nil
		}
		return []string{strings.ToUpper(s)}
	}
}

func extractCategoryKeywordValues(raw any) []string {
	if raw == nil {
		return nil
	}
	out := make([]string, 0, 8)
	addToken := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && s != "<nil>" {
			out = append(out, strings.ToUpper(s))
		}
	}
	switch v := raw.(type) {
	case string:
		for _, p := range strings.Split(v, ",") {
			addToken(p)
		}
	case []string:
		for _, item := range v {
			addToken(item)
		}
	case []any:
		for _, item := range v {
			if item == nil {
				continue
			}
			if mp, ok := item.(map[string]any); ok {
				if name := strings.TrimSpace(fmt.Sprint(mp["name"])); name != "" && name != "<nil>" {
					addToken(name)
				}
				continue
			}
			addToken(fmt.Sprint(item))
		}
	case map[string]any:
		// 兼容原始 TMDB 字典：movie={"keywords":[...]} / tv={"results":[...]}
		if kws, ok := v["keywords"]; ok {
			out = append(out, extractCategoryKeywordValues(kws)...)
		}
		if res, ok := v["results"]; ok {
			out = append(out, extractCategoryKeywordValues(res)...)
		}
	default:
		addToken(fmt.Sprint(v))
	}
	return out
}

func containsUpper(list []string, target string) bool {
	for _, x := range list {
		if x == target {
			return true
		}
	}
	return false
}
