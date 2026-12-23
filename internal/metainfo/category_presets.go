package metainfo

// CategoryOption 描述单个可用于前端可视化勾选的 TMDB 分类条件候选项。
type CategoryOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Hint  string `json:"hint,omitempty"`
}

// CategoryPreset 描述一套内置二级分类策略预设。
type CategoryPreset struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Config      CategoryConfig `json:"config"`
}

// CategoryMetadataCatalog 统一向前端提供内置预设与 TMDB 条件中文元字典（单一权威真源）。
type CategoryMetadataCatalog struct {
	Presets     []CategoryPreset `json:"presets"`
	MovieGenres []CategoryOption `json:"movie_genres"`
	TVGenres    []CategoryOption `json:"tv_genres"`
	Countries   []CategoryOption `json:"countries"`
	Languages   []CategoryOption `json:"languages"`
}

// standardCategoryConfig 对齐仓库标准默认策略（configs/category.default.yaml）。
var standardCategoryConfig = CategoryConfig{
	Movie: []CategoryRule{
		{Name: "动画电影", Conditions: map[string]string{"genre_ids": "16"}},
		{Name: "华语电影", Conditions: map[string]string{"original_language": "zh,cn,bo,za"}},
		{Name: "现场", Conditions: map[string]string{"genre_ids": "10402"}},
		{Name: "外语电影"},
	},
	TV: []CategoryRule{
		{Name: "国漫", Conditions: map[string]string{"genre_ids": "16", "origin_country": "CN,TW,HK"}},
		{Name: "日番", Conditions: map[string]string{"genre_ids": "16", "origin_country": "JP"}},
		{Name: "欧美漫", Conditions: map[string]string{"genre_ids": "16", "origin_country": "US,FR,GB,DE,ES,IT,NL,PT,RU,UK"}},
		{Name: "纪录片", Conditions: map[string]string{"genre_ids": "99"}},
		{Name: "综艺", Conditions: map[string]string{"genre_ids": "10764,10767"}},
		{Name: "国产剧", Conditions: map[string]string{"origin_country": "CN,TW,HK"}},
		{Name: "日韩剧", Conditions: map[string]string{"origin_country": "JP,KP,KR,TH,IN,SG"}},
		{Name: "欧美剧"},
	},
}

// animeCategoryConfig 对齐仓库动漫精细预设（configs/category.anime.yaml）。
var animeCategoryConfig = CategoryConfig{
	Movie: []CategoryRule{
		{Name: "日本剧场版", Conditions: map[string]string{"genre_ids": "16", "original_language": "ja"}},
		{Name: "国产动画电影", Conditions: map[string]string{"genre_ids": "16", "original_language": "zh,cn"}},
		{Name: "欧美动画电影", Conditions: map[string]string{"genre_ids": "16", "original_language": "!ja,!zh,!cn"}},
		{Name: "华语电影", Conditions: map[string]string{"original_language": "zh,cn,bo,za"}},
		{Name: "外语电影"},
	},
	TV: []CategoryRule{
		{Name: "日番", Conditions: map[string]string{"genre_ids": "16", "origin_country": "JP"}},
		{Name: "国漫", Conditions: map[string]string{"genre_ids": "16", "origin_country": "CN,TW,HK"}},
		{Name: "欧美动画", Conditions: map[string]string{"genre_ids": "16", "origin_country": "!JP,!CN,!TW,!HK"}},
		{Name: "纪录片", Conditions: map[string]string{"genre_ids": "99"}},
		{Name: "综艺", Conditions: map[string]string{"genre_ids": "10764,10767"}},
		{Name: "日韩剧", Conditions: map[string]string{"origin_country": "JP,KP,KR"}},
		{Name: "国产剧", Conditions: map[string]string{"origin_country": "CN,TW,HK"}},
		{Name: "欧美剧"},
	},
}

var builtinMovieGenres = []CategoryOption{
	{Value: "16", Label: "动画"},
	{Value: "28", Label: "动作"},
	{Value: "12", Label: "冒险"},
	{Value: "35", Label: "喜剧"},
	{Value: "80", Label: "犯罪"},
	{Value: "99", Label: "纪录片"},
	{Value: "18", Label: "剧情"},
	{Value: "10751", Label: "家庭"},
	{Value: "14", Label: "奇幻"},
	{Value: "36", Label: "历史"},
	{Value: "27", Label: "恐怖"},
	{Value: "10402", Label: "音乐 / 现场"},
	{Value: "9648", Label: "悬疑"},
	{Value: "10749", Label: "爱情"},
	{Value: "878", Label: "科幻"},
	{Value: "53", Label: "惊悚"},
	{Value: "10752", Label: "战争"},
	{Value: "37", Label: "西部"},
}

var builtinTVGenres = []CategoryOption{
	{Value: "16", Label: "动画"},
	{Value: "99", Label: "纪录片"},
	{Value: "10764", Label: "真人秀 / 综艺"},
	{Value: "10767", Label: "脱口秀 / 综艺"},
	{Value: "10759", Label: "动作冒险"},
	{Value: "35", Label: "喜剧"},
	{Value: "80", Label: "犯罪"},
	{Value: "18", Label: "剧情"},
	{Value: "10751", Label: "家庭"},
	{Value: "10762", Label: "儿童"},
	{Value: "9648", Label: "悬疑"},
	{Value: "10763", Label: "新闻"},
	{Value: "10765", Label: "科幻奇幻"},
	{Value: "10766", Label: "肥皂剧"},
	{Value: "10768", Label: "战争政治"},
	{Value: "37", Label: "西部"},
}

var builtinCountries = []CategoryOption{
	{Value: "CN", Label: "中国大陆"},
	{Value: "HK", Label: "中国香港"},
	{Value: "TW", Label: "中国台湾"},
	{Value: "JP", Label: "日本"},
	{Value: "KR", Label: "韩国"},
	{Value: "KP", Label: "朝鲜"},
	{Value: "US", Label: "美国"},
	{Value: "GB", Label: "英国"},
	{Value: "UK", Label: "英国 (UK)", Hint: "兼容别名"},
	{Value: "FR", Label: "法国"},
	{Value: "DE", Label: "德国"},
	{Value: "CA", Label: "加拿大"},
	{Value: "AU", Label: "澳大利亚"},
	{Value: "ES", Label: "西班牙"},
	{Value: "IT", Label: "意大利"},
	{Value: "RU", Label: "俄罗斯"},
	{Value: "NL", Label: "荷兰"},
	{Value: "PT", Label: "葡萄牙"},
	{Value: "TH", Label: "泰国"},
	{Value: "IN", Label: "印度"},
	{Value: "SG", Label: "新加坡"},
}

var builtinLanguages = []CategoryOption{
	{Value: "zh", Label: "中文 (zh)"},
	{Value: "cn", Label: "粤语 / 汉语 (cn)"},
	{Value: "bo", Label: "藏语 (bo)"},
	{Value: "za", Label: "壮语 (za)"},
	{Value: "ja", Label: "日语 (ja)"},
	{Value: "ko", Label: "韩语 (ko)"},
	{Value: "en", Label: "英语 (en)"},
	{Value: "fr", Label: "法语 (fr)"},
	{Value: "de", Label: "德语 (de)"},
	{Value: "es", Label: "西班牙语 (es)"},
	{Value: "it", Label: "意大利语 (it)"},
	{Value: "ru", Label: "俄语 (ru)"},
	{Value: "th", Label: "泰语 (th)"},
	{Value: "hi", Label: "印地语 (hi)"},
}

// CloneCategoryConfig 返回 CategoryConfig 的深拷贝，防止调用方修改污染内置预设或内存快照。
func CloneCategoryConfig(cfg CategoryConfig) CategoryConfig {
	cloneRules := func(src []CategoryRule) []CategoryRule {
		if len(src) == 0 {
			return []CategoryRule{}
		}
		out := make([]CategoryRule, len(src))
		for i, r := range src {
			var conds map[string]string
			if len(r.Conditions) > 0 {
				conds = make(map[string]string, len(r.Conditions))
				for k, v := range r.Conditions {
					conds[k] = v
				}
			}
			out[i] = CategoryRule{
				Name:       r.Name,
				Conditions: conds,
			}
		}
		return out
	}
	return CategoryConfig{
		Movie: cloneRules(cfg.Movie),
		TV:    cloneRules(cfg.TV),
	}
}

// DefaultCategoryConfig 返回内置标准默认二级分类配置的深拷贝。
func DefaultCategoryConfig() CategoryConfig {
	return CloneCategoryConfig(standardCategoryConfig)
}

// DefaultCategoryYAML 返回由内置标准默认策略实时渲染的规范 YAML 文本（全仓唯一权威默认模板）。
func DefaultCategoryYAML() string {
	return RenderCategoryYAML(standardCategoryConfig)
}

// BuiltinCategoryPresets 返回内置的全部二级分类策略预设（标准默认、动漫精细）。
func BuiltinCategoryPresets() []CategoryPreset {
	return []CategoryPreset{
		{
			ID:          "standard",
			Name:        "标准默认",
			Description: "通用影视库推荐配置，内置动画电影、华语/外语电影、国漫、日番、欧美漫、纪录片、综艺与中/日韩/欧美剧",
			Config:      CloneCategoryConfig(standardCategoryConfig),
		},
		{
			ID:          "anime",
			Name:        "动漫精细",
			Description: "细化区分日本剧场版、国产/欧美动画电影以及日番、国漫、欧美动画，适合重度动漫收藏库",
			Config:      CloneCategoryConfig(animeCategoryConfig),
		},
	}
}

func cloneCategoryOptions(src []CategoryOption) []CategoryOption {
	out := make([]CategoryOption, len(src))
	copy(out, src)
	return out
}

// BuiltinCategoryMetadata 返回内置预设与 TMDB 类型/国家/语言中文元字典快照。
func BuiltinCategoryMetadata() CategoryMetadataCatalog {
	return CategoryMetadataCatalog{
		Presets:     BuiltinCategoryPresets(),
		MovieGenres: cloneCategoryOptions(builtinMovieGenres),
		TVGenres:    cloneCategoryOptions(builtinTVGenres),
		Countries:   cloneCategoryOptions(builtinCountries),
		Languages:   cloneCategoryOptions(builtinLanguages),
	}
}
