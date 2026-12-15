package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// ErrSourceRateLimited 标识数据源触发风控/限流，供豆瓣等来源按配置立即中止本轮抓取。
var ErrSourceRateLimited = errors.New("数据源触发访问限流或风控")

// RankMediaItem 是 7 大数据源输出给统一管线的标准化候选条目。
type RankMediaItem struct {
	SourceID         string  `json:"source_id"`
	RuleID           string  `json:"rule_id"`
	RuleName         string  `json:"rule_name"`
	Title            string  `json:"title"`
	OriginalTitle    string  `json:"original_title,omitempty"`
	Year             string  `json:"year,omitempty"`
	MediaType        string  `json:"media_type,omitempty"` // "" | "电影" | "电视剧"
	Season           *int    `json:"season,omitempty"`
	ExplicitSeason   bool    `json:"explicit_season,omitempty"` // 来源标题/字段是否明确给出了季号
	TMDBID           int     `json:"tmdb_id,omitempty"`
	DoubanID         string  `json:"douban_id,omitempty"`
	BangumiID        int     `json:"bangumi_id,omitempty"`
	AniListID        int     `json:"anilist_id,omitempty"`
	Poster           string  `json:"poster,omitempty"`
	Vote             float64 `json:"vote,omitempty"`
	Rank             int     `json:"rank,omitempty"`
	OverrideSavePath string  `json:"override_save_path,omitempty"` // 兼容 DoubanRankPlus `;save_path` 语法
}

// FetchContext 封装 Provider 执行所需的网络代发客户端与缓存能力。
type FetchContext struct {
	Host       *pluginsdk.HostClient
	Store      *RankStore
	SourceCfg  SourceConfig
	HTTPClient *http.Client // 单测可注入本地 httptest 客户端；生产默认走宿主 /host/v1/net/fetch
	SkipSleep  bool         // 连通测试或单测跳过随机休眠
}

// FetchURL 统一发起 HTTP 请求：优先委托宿主 /host/v1/net/fetch（安全复用宿主全局代理，凭据零外泄），
// 单测或自定义局域网 RSS 时优雅回退直接 HTTP。
func (fc *FetchContext) FetchURL(ctx context.Context, method, rawURL string, headers map[string]string, body string, useProxy bool) (int, string, error) {
	if fc.HTTPClient != nil {
		var br io.Reader
		if body != "" {
			br = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, br)
		if err != nil {
			return 0, "", err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := fc.HTTPClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return resp.StatusCode, string(b), rerr
	}
	if fc.Host != nil {
		res, err := fc.Host.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:         method,
			URL:            rawURL,
			Headers:        headers,
			Body:           body,
			UseProxy:       useProxy,
			TimeoutSeconds: 20,
		})
		if err == nil && res != nil {
			return res.StatusCode, res.Body, nil
		}
		// 若宿主 SSRF 拦截局域网自建 RSSHub（且未要求走代理），允许插件直连兜底
		if err != nil && !useProxy && strings.Contains(err.Error(), "禁止访问") {
			// 继续往下直连
		} else if err != nil {
			return 0, "", err
		}
	}
	cli := &http.Client{Timeout: 20 * time.Second}
	var br io.Reader
	if body != "" {
		br = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, br)
	if err != nil {
		return 0, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, string(b), rerr
}

// ProviderSpec 描述供前端动态展示的数据源元信息。
type ProviderSpec struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	DefaultCron string            `json:"default_cron"`
	Boards      []BoardOptionSpec `json:"boards"`
}

// BoardOptionSpec 描述某数据源下的内置榜单选项。
type BoardOptionSpec struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	MediaType string `json:"media_type,omitempty"` // "" | "movie" | "tv"
}

// ListProviderSpecs 返回全部 7 大内置影视动漫数据源规范（供前端配置页动态渲染）。
func ListProviderSpecs() []ProviderSpec {
	return []ProviderSpec{
		{
			ID:          SourceDouban,
			Name:        "豆瓣榜单",
			Description: "直连豆瓣热榜优先，支持自定义豆列 / RSSHub 地址（兼容 ;保存路径;@类型@ 语法）、随机休眠防限流与限流即停",
			DefaultCron: "0 8 * * *",
			Boards: []BoardOptionSpec{
				{Key: "movie_hot", Label: "豆瓣热门电影", MediaType: "movie"},
				{Key: "movie_showing", Label: "豆瓣正在热映", MediaType: "movie"},
				{Key: "movie_weekly", Label: "豆瓣一周口碑电影榜", MediaType: "movie"},
				{Key: "movie_top250", Label: "豆瓣电影 Top250", MediaType: "movie"},
				{Key: "tv_hot", Label: "豆瓣热门剧集", MediaType: "tv"},
				{Key: "tv_domestic", Label: "豆瓣热门国产剧", MediaType: "tv"},
				{Key: "tv_american", Label: "豆瓣热门美剧", MediaType: "tv"},
				{Key: "tv_japanese", Label: "豆瓣热门日剧", MediaType: "tv"},
				{Key: "tv_korean", Label: "豆瓣热门韩剧", MediaType: "tv"},
				{Key: "tv_animation", Label: "豆瓣热门动画", MediaType: "tv"},
				{Key: "show_hot", Label: "豆瓣热门综艺", MediaType: "tv"},
				{Key: "custom_rss", Label: "自定义 RSS / 豆瓣豆列"},
			},
		},
		{
			ID:          SourceMaoyan,
			Name:        "猫眼榜单",
			Description: "直抓猫眼专业版电影票房榜与全网/腾讯/爱奇艺/芒果/优酷 5 平台网播热度榜",
			DefaultCron: "0 9 * * *",
			Boards: []BoardOptionSpec{
				{Key: "box_office", Label: "电影实时票房榜", MediaType: "movie"},
				{Key: "web_heat", Label: "网播热度榜（可选 5 平台）", MediaType: "tv"},
			},
		},
		{
			ID:          SourceBangumi,
			Name:        "Bangumi 番组计划",
			Description: "官方 API 直连每日放送、季度新番与高分动画排行，原生自带精准 Bangumi ID",
			DefaultCron: "30 9 * * *",
			Boards: []BoardOptionSpec{
				{Key: "calendar", Label: "每日放送（当季全部放送）", MediaType: "tv"},
				{Key: "season", Label: "季度新番热度榜", MediaType: "tv"},
				{Key: "top", Label: "动画高分排行榜", MediaType: "tv"},
			},
		},
		{
			ID:          SourceMikan,
			Name:        "Mikan 季度新番",
			Description: "抓取蜜柑计划（mikanani.me）季度番剧表，支持本季/上季/下季/指定季与自动补全 Bangumi ID",
			DefaultCron: "0 10 * * 1",
			Boards: []BoardOptionSpec{
				{Key: "season", Label: "季度新番表", MediaType: "tv"},
			},
		},
		{
			ID:          SourceNetflix,
			Name:        "Netflix Top10",
			Description: "直抓 Netflix Tudum 官方 Top10 数据集，支持全球周榜、史上最热与地区周榜，内置周更缓存",
			DefaultCron: "0 11 * * 3",
			Boards: []BoardOptionSpec{
				{Key: "global_weekly", Label: "全球 Top10 周榜"},
				{Key: "global_popular", Label: "全球史上最热 Top10"},
				{Key: "country_weekly", Label: "国家/地区 Top10 周榜"},
			},
		},
		{
			ID:          SourceAniList,
			Name:        "AniList 动漫榜",
			Description: "直连 AniList GraphQL API，支持当季热门、实时趋势与高分动漫榜",
			DefaultCron: "30 11 * * 1",
			Boards: []BoardOptionSpec{
				{Key: "seasonal", Label: "当季热门番剧", MediaType: "tv"},
				{Key: "trending", Label: "实时趋势动漫榜", MediaType: "tv"},
				{Key: "score", Label: "高分动漫排行榜", MediaType: "tv"},
			},
		},
		{
			ID:          SourceCustomRSS,
			Name:        "自定义 RSS 榜单",
			Description: "支持任意第三方 RSS / Atom / RSSHub 影视榜单订阅源，自动提取豆瓣/TMDB/Bangumi ID 与覆写语法",
			DefaultCron: "0 12 * * *",
			Boards: []BoardOptionSpec{
				{Key: "custom_rss", Label: "自定义 RSS / Atom 地址"},
			},
		},
	}
}

// FetchRuleItems 根据数据源与规则执行抓取。
func FetchRuleItems(ctx context.Context, fc *FetchContext, sourceID string, rule RankRule) ([]RankMediaItem, error) {
	if rule.Limit <= 0 {
		return nil, nil
	}
	switch sourceID {
	case SourceDouban:
		return fetchDoubanRule(ctx, fc, rule)
	case SourceMaoyan:
		return fetchMaoyanRule(ctx, fc, rule)
	case SourceBangumi:
		return fetchBangumiRule(ctx, fc, rule)
	case SourceMikan:
		return fetchMikanRule(ctx, fc, rule)
	case SourceNetflix:
		return fetchNetflixRule(ctx, fc, rule)
	case SourceAniList:
		return fetchAniListRule(ctx, fc, rule)
	case SourceCustomRSS:
		return fetchCustomRSSRule(ctx, fc, SourceCustomRSS, rule)
	default:
		return nil, fmt.Errorf("未知数据源: %s", sourceID)
	}
}

// ==================== 1. 豆瓣榜单（直连优先 + RSSHub 回退/自定义豆列 + 防限流） ====================

var doubanCollectionMap = map[string]struct {
	collection string
	rssPath    string
	mediaType  string
}{
	"movie_hot":     {"movie_hot_gaia", "/douban/movie/weekly/movie_hot_gaia", "电影"},
	"movie_showing": {"movie_showing", "/douban/movie/playing", "电影"},
	"movie_weekly":  {"movie_weekly_best", "/douban/movie/weekly", "电影"},
	"movie_top250":  {"movie_top250", "/douban/list/movie_top250", "电影"},
	"tv_hot":        {"tv_hot", "/douban/movie/weekly/tv_hot", "电视剧"},
	"tv_domestic":   {"tv_domestic", "/douban/movie/weekly/tv_domestic", "电视剧"},
	"tv_american":   {"tv_american", "/douban/movie/weekly/tv_american", "电视剧"},
	"tv_japanese":   {"tv_japanese", "/douban/movie/weekly/tv_japanese", "电视剧"},
	"tv_korean":     {"tv_korean", "/douban/movie/weekly/tv_korean", "电视剧"},
	"tv_animation":  {"tv_animation", "/douban/movie/weekly/tv_animation", "电视剧"},
	"show_hot":      {"show_hot", "/douban/movie/weekly/show_domestic", "电视剧"},
}

func maybeDoubanSleep(ctx context.Context, fc *FetchContext) error {
	if fc.SkipSleep {
		return nil
	}
	minS := fc.SourceCfg.SleepMinSec
	maxS := fc.SourceCfg.SleepMaxSec
	if minS <= 0 && maxS <= 0 {
		return nil
	}
	if maxS < minS {
		maxS = minS
	}
	sec := minS
	if maxS > minS {
		sec = minS + rand.Intn(maxS-minS+1)
	}
	if sec <= 0 {
		return nil
	}
	t := time.NewTimer(time.Duration(sec) * time.Second)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func fetchDoubanRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	if rule.BoardKey == "custom_rss" || strings.TrimSpace(rule.CustomURL) != "" {
		return fetchCustomRSSRule(ctx, fc, SourceDouban, rule)
	}
	info, ok := doubanCollectionMap[rule.BoardKey]
	if !ok {
		info = doubanCollectionMap["movie_hot"]
	}

	limit := rule.Limit
	if limit > 100 {
		limit = 100
	}
	apiURL := fmt.Sprintf("https://m.douban.com/rexxar/api/v2/subject_collection/%s/items?start=0&count=%d", info.collection, limit)
	headers := map[string]string{
		"Referer":    "https://m.douban.com/",
		"Accept":     "application/json, text/plain, */*",
		"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1",
	}
	code, body, err := fc.FetchURL(ctx, http.MethodGet, apiURL, headers, "", fc.SourceCfg.UseProxy)
	if err == nil && (code == 403 || code == 418 || code == 429 || strings.Contains(body, "sec.douban.com") || strings.Contains(body, "检测到有异常请求")) {
		if fc.SourceCfg.StopOnRateLimit {
			return nil, fmt.Errorf("%w: 豆瓣返回 HTTP %d", ErrSourceRateLimited, code)
		}
		// 尝试回退至配置的 RSSHub 实例
		return fetchDoubanViaRSSHub(ctx, fc, rule, info.rssPath, info.mediaType)
	}
	if err != nil || code != 200 {
		// 直连不可达时自动尝试 RSSHub 回退
		if rssItems, rerr := fetchDoubanViaRSSHub(ctx, fc, rule, info.rssPath, info.mediaType); rerr == nil && len(rssItems) > 0 {
			return rssItems, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("豆瓣接口返回 HTTP %d", code)
	}

	var parsed struct {
		Items []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Type        string `json:"type"`
			Year        string `json:"year"`
			CardSub     string `json:"card_subtitle"`
			ReleaseDate string `json:"release_date"`
			Rating      struct {
				Value float64 `json:"value"`
			} `json:"rating"`
			Cover struct {
				URL string `json:"url"`
			} `json:"cover"`
		} `json:"subject_collection_items"`
	}
	if jerr := json.Unmarshal([]byte(body), &parsed); jerr != nil {
		return nil, fmt.Errorf("解析豆瓣 JSON 失败: %w", jerr)
	}

	out := make([]RankMediaItem, 0, len(parsed.Items))
	for i, it := range parsed.Items {
		title := strings.TrimSpace(it.Title)
		if title == "" {
			continue
		}
		mt := info.mediaType
		if it.Type == "movie" {
			mt = "电影"
		} else if it.Type == "tv" {
			mt = "电视剧"
		}
		year := extractFourDigitYear(it.Year, it.CardSub, it.ReleaseDate)
		season, explicit := extractSeasonFromTitle(title)
		out = append(out, RankMediaItem{
			SourceID:       SourceDouban,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          title,
			Year:           year,
			MediaType:      mt,
			Season:         season,
			ExplicitSeason: explicit,
			DoubanID:       strings.TrimSpace(it.ID),
			Poster:         strings.TrimSpace(it.Cover.URL),
			Vote:           it.Rating.Value,
			Rank:           i + 1,
		})
	}
	return out, nil
}

func fetchDoubanViaRSSHub(ctx context.Context, fc *FetchContext, rule RankRule, rssPath, defaultType string) ([]RankMediaItem, error) {
	base := strings.TrimRight(strings.TrimSpace(fc.SourceCfg.RSSHubBaseURL), "/")
	if base == "" {
		return nil, errors.New("未配置 RSSHub 回退地址")
	}
	copyRule := rule
	copyRule.CustomURL = base + rssPath
	if copyRule.MediaType == "" {
		if defaultType == "电影" {
			copyRule.MediaType = "movie"
		} else if defaultType == "电视剧" {
			copyRule.MediaType = "tv"
		}
	}
	return fetchCustomRSSRule(ctx, fc, SourceDouban, copyRule)
}

// ==================== 2. 猫眼榜单（票房榜 + 5 平台网播热度榜） ====================

var maoyanPlatformCode = map[string]int{
	"all":     0,
	"tencent": 1,
	"iqiyi":   2,
	"youku":   3,
	"mango":   4,
}

func fetchMaoyanRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	headers := map[string]string{
		"Referer": "https://piaofang.maoyan.com/dashboard",
		"Accept":  "application/json, text/plain, */*",
	}
	if rule.BoardKey == "web_heat" {
		pCode := maoyanPlatformCode[strings.ToLower(strings.TrimSpace(rule.Platform))]
		seriesType := 0
		switch strings.ToLower(strings.TrimSpace(rule.WebType)) {
		case "tv":
			seriesType = 0
		case "variety":
			seriesType = 1
		case "anime":
			seriesType = 2
		}
		today := time.Now().Format("20060102")
		apiURL := fmt.Sprintf("https://piaofang.maoyan.com/dashboard-ajax/web?showDate=%s&platformType=%d&seriesType=%d", today, pCode, seriesType)
		code, body, err := fc.FetchURL(ctx, http.MethodGet, apiURL, headers, "", fc.SourceCfg.UseProxy)
		if err != nil {
			return nil, err
		}
		if code != 200 {
			return nil, fmt.Errorf("猫眼网播热度榜返回 HTTP %d", code)
		}
		return parseMaoyanWebHeatJSON(body, rule)
	}

	apiURL := "https://piaofang.maoyan.com/dashboard-ajax/movie?orderType=0&uuid=1"
	code, body, err := fc.FetchURL(ctx, http.MethodGet, apiURL, headers, "", fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("猫眼票房榜返回 HTTP %d", code)
	}
	return parseMaoyanBoxOfficeJSON(body, rule)
}

func parseMaoyanBoxOfficeJSON(body string, rule RankRule) ([]RankMediaItem, error) {
	var resp struct {
		MovieList struct {
			List []struct {
				MovieInfo struct {
					MovieName   string `json:"movieName"`
					ReleaseInfo string `json:"releaseInfo"`
				} `json:"movieInfo"`
			} `json:"list"`
		} `json:"movieList"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("解析猫眼票房 JSON 失败: %w", err)
	}
	out := make([]RankMediaItem, 0, rule.Limit)
	curYear := strconv.Itoa(time.Now().Year())
	for i, it := range resp.MovieList.List {
		if len(out) >= rule.Limit {
			break
		}
		name := strings.TrimSpace(it.MovieInfo.MovieName)
		if name == "" {
			continue
		}
		year := extractFourDigitYear(it.MovieInfo.ReleaseInfo)
		if year == "" {
			year = curYear
		}
		out = append(out, RankMediaItem{
			SourceID:  SourceMaoyan,
			RuleID:    rule.ID,
			RuleName:  rule.Name,
			Title:     name,
			Year:      year,
			MediaType: "电影",
			Rank:      i + 1,
		})
	}
	return out, nil
}

func parseMaoyanWebHeatJSON(body string, rule RankRule) ([]RankMediaItem, error) {
	var resp struct {
		WebList struct {
			Data struct {
				List []struct {
					SeriesInfo struct {
						Name        string `json:"name"`
						ReleaseInfo string `json:"releaseInfo"`
					} `json:"seriesInfo"`
				} `json:"list"`
			} `json:"data"`
		} `json:"webList"`
		Data struct {
			List []struct {
				SeriesInfo struct {
					Name        string `json:"name"`
					ReleaseInfo string `json:"releaseInfo"`
				} `json:"seriesInfo"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("解析猫眼网播 JSON 失败: %w", err)
	}
	list := resp.Data.List
	if len(list) == 0 {
		list = resp.WebList.Data.List
	}
	out := make([]RankMediaItem, 0, rule.Limit)
	curYear := strconv.Itoa(time.Now().Year())
	for i, it := range list {
		if len(out) >= rule.Limit {
			break
		}
		name := strings.TrimSpace(it.SeriesInfo.Name)
		if name == "" {
			continue
		}
		year := extractFourDigitYear(it.SeriesInfo.ReleaseInfo)
		if year == "" {
			year = curYear
		}
		season, explicit := extractSeasonFromTitle(name)
		out = append(out, RankMediaItem{
			SourceID:       SourceMaoyan,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          name,
			Year:           year,
			MediaType:      "电视剧",
			Season:         season,
			ExplicitSeason: explicit,
			Rank:           i + 1,
		})
	}
	return out, nil
}

// ==================== 3. Bangumi 番组计划 ====================

func fetchBangumiRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	headers := map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
		"User-Agent":   "MoviePilot-Neo-Go/2.0 (RankSubscribe)",
	}
	if rule.BoardKey == "calendar" || rule.BoardKey == "" {
		code, body, err := fc.FetchURL(ctx, http.MethodGet, "https://api.bgm.tv/calendar", headers, "", fc.SourceCfg.UseProxy)
		if err != nil {
			return nil, err
		}
		if code != 200 {
			return nil, fmt.Errorf("Bangumi 每日放送返回 HTTP %d", code)
		}
		var days []struct {
			Items []struct {
				ID      int    `json:"id"`
				Name    string `json:"name"`
				NameCN  string `json:"name_cn"`
				AirDate string `json:"air_date"`
				Rating  struct {
					Score float64 `json:"score"`
				} `json:"rating"`
				Images struct {
					Large  string `json:"large"`
					Common string `json:"common"`
				} `json:"images"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(body), &days); err != nil {
			return nil, fmt.Errorf("解析 Bangumi 每日放送失败: %w", err)
		}
		seen := make(map[int]bool)
		var out []RankMediaItem
		rank := 0
		for _, day := range days {
			for _, it := range day.Items {
				if it.ID <= 0 || seen[it.ID] {
					continue
				}
				seen[it.ID] = true
				rank++
				if len(out) >= rule.Limit {
					break
				}
				title := strings.TrimSpace(it.NameCN)
				if title == "" {
					title = strings.TrimSpace(it.Name)
				}
				poster := strings.TrimSpace(it.Images.Large)
				if poster == "" {
					poster = strings.TrimSpace(it.Images.Common)
				}
				season, explicit := extractSeasonFromTitle(title)
				if !explicit {
					season, explicit = extractSeasonFromTitle(it.Name)
				}
				out = append(out, RankMediaItem{
					SourceID:       SourceBangumi,
					RuleID:         rule.ID,
					RuleName:       rule.Name,
					Title:          title,
					OriginalTitle:  strings.TrimSpace(it.Name),
					Year:           extractFourDigitYear(it.AirDate),
					MediaType:      "电视剧",
					Season:         season,
					ExplicitSeason: explicit,
					BangumiID:      it.ID,
					Poster:         poster,
					Vote:           it.Rating.Score,
					Rank:           rank,
				})
			}
		}
		return out, nil
	}

	// season / top 走 Bangumi v0 搜索排行 API
	limit := rule.Limit
	if limit > 50 {
		limit = 50
	}
	payload := map[string]any{
		"sort": "rank",
		"filter": map[string]any{
			"type": []int{2}, // 2 = 动画
		},
	}
	if rule.BoardKey == "season" {
		y, q := resolveSeasonYearQuarter(rule.SeasonMode, rule.Year, rule.Quarter, time.Now())
		startDate, endDate := quarterDateRange(y, q)
		payload["sort"] = "heat"
		payload["filter"].(map[string]any)["air_date"] = []string{">=" + startDate, "<" + endDate}
	}
	b, _ := json.Marshal(payload)
	apiURL := fmt.Sprintf("https://api.bgm.tv/v0/search/subjects?limit=%d&offset=0", limit)
	code, body, err := fc.FetchURL(ctx, http.MethodPost, apiURL, headers, string(b), fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Bangumi 检索接口返回 HTTP %d", code)
	}
	var resp struct {
		Data []struct {
			ID     int    `json:"id"`
			Name   string `json:"name"`
			NameCN string `json:"name_cn"`
			Date   string `json:"date"`
			Score  float64 `json:"score"`
			Image  string `json:"image"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("解析 Bangumi 检索响应失败: %w", err)
	}
	out := make([]RankMediaItem, 0, len(resp.Data))
	for i, it := range resp.Data {
		title := strings.TrimSpace(it.NameCN)
		if title == "" {
			title = strings.TrimSpace(it.Name)
		}
		if title == "" {
			continue
		}
		season, explicit := extractSeasonFromTitle(title)
		if !explicit {
			season, explicit = extractSeasonFromTitle(it.Name)
		}
		out = append(out, RankMediaItem{
			SourceID:       SourceBangumi,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          title,
			OriginalTitle:  strings.TrimSpace(it.Name),
			Year:           extractFourDigitYear(it.Date),
			MediaType:      "电视剧",
			Season:         season,
			ExplicitSeason: explicit,
			BangumiID:      it.ID,
			Poster:         strings.TrimSpace(it.Image),
			Vote:           it.Score,
			Rank:           i + 1,
		})
	}
	return out, nil
}

// ==================== 4. Mikan 季度新番 ====================

var (
	reMikanCard    = regexp.MustCompile(`(?is)data-bangumiid="(\d+)"[^>]*>.*?class="an-text"[^>]*title="([^"]+)"`)
	reMikanAnchor  = regexp.MustCompile(`(?is)href="/Home/Bangumi/(\d+)"[^>]*title="([^"]+)"`)
	reMikanBgmLink = regexp.MustCompile(`https?://(?:bgm\.tv|bangumi\.tv|chii\.in)/subject/(\d+)`)
)

func fetchMikanRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	y, q := resolveSeasonYearQuarter(rule.SeasonMode, rule.Year, rule.Quarter, time.Now())
	seasonCN := map[string]string{
		"winter": "冬",
		"spring": "春",
		"summer": "夏",
		"autumn": "秋",
	}[q]
	if seasonCN == "" {
		seasonCN = "冬"
	}
	apiURL := fmt.Sprintf("https://mikanani.me/Home/BangumiCoverFlowByDayOfWeek?year=%d&seasonStr=%s", y, url.QueryEscape(seasonCN))
	code, body, err := fc.FetchURL(ctx, http.MethodGet, apiURL, nil, "", fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Mikan 季度番剧表返回 HTTP %d", code)
	}
	matches := reMikanCard.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		matches = reMikanAnchor.FindAllStringSubmatch(body, -1)
	}
	seen := make(map[string]bool)
	out := make([]RankMediaItem, 0, rule.Limit)
	for _, m := range matches {
		if len(out) >= rule.Limit {
			break
		}
		mikanID := strings.TrimSpace(m[1])
		title := html.UnescapeString(strings.TrimSpace(m[2]))
		if mikanID == "" || title == "" || seen[mikanID] {
			continue
		}
		seen[mikanID] = true
		bgmID := 0
		if fc.SourceCfg.ResolveBangumi && !fc.SkipSleep {
			dCode, dBody, derr := fc.FetchURL(ctx, http.MethodGet, "https://mikanani.me/Home/Bangumi/"+mikanID, nil, "", fc.SourceCfg.UseProxy)
			if derr == nil && dCode == 200 {
				if bm := reMikanBgmLink.FindStringSubmatch(dBody); len(bm) >= 2 {
					bgmID, _ = strconv.Atoi(bm[1])
				}
			}
		}
		season, explicit := extractSeasonFromTitle(title)
		out = append(out, RankMediaItem{
			SourceID:       SourceMikan,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          title,
			Year:           strconv.Itoa(y),
			MediaType:      "电视剧",
			Season:         season,
			ExplicitSeason: explicit,
			BangumiID:      bgmID,
			Rank:           len(out) + 1,
		})
	}
	return out, nil
}

// ==================== 5. Netflix Tudum Top10（官方 TSV + 周更缓存） ====================

func fetchNetflixRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	tsvURL := "https://www.netflix.com/tudum/top10/data/all-weeks-global.tsv"
	cacheKey := fmt.Sprintf("%s:%s:%s", rule.BoardKey, strings.ToLower(strings.TrimSpace(rule.Country)), strings.ToLower(strings.TrimSpace(rule.MediaType)))
	switch rule.BoardKey {
	case "global_popular":
		tsvURL = "https://www.netflix.com/tudum/top10/data/most-popular.tsv"
	case "country_weekly":
		tsvURL = "https://www.netflix.com/tudum/top10/data/all-weeks-countries.tsv"
	}

	y, w := time.Now().ISOWeek()
	weekKey := fmt.Sprintf("%04d-W%02d", y, w)
	if fc.SourceCfg.WeeklyCache && fc.Store != nil {
		if savedWeek, savedMap := fc.Store.LoadNetflixCache(ctx); savedWeek == weekKey && len(savedMap[cacheKey]) > 0 {
			cached := savedMap[cacheKey]
			if len(cached) > rule.Limit {
				cached = cached[:rule.Limit]
			}
			for i := range cached {
				cached[i].RuleID = rule.ID
				cached[i].RuleName = rule.Name
			}
			return cached, nil
		}
	}

	code, body, err := fc.FetchURL(ctx, http.MethodGet, tsvURL, nil, "", fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Netflix Top10 数据集返回 HTTP %d", code)
	}
	items := parseNetflixTSV(body, rule)

	if fc.SourceCfg.WeeklyCache && fc.Store != nil && len(items) > 0 {
		_, savedMap := fc.Store.LoadNetflixCache(ctx)
		if savedMap == nil {
			savedMap = make(map[string][]RankMediaItem)
		}
		savedMap[cacheKey] = items
		fc.Store.SaveNetflixCache(ctx, weekKey, savedMap)
	}
	if len(items) > rule.Limit {
		items = items[:rule.Limit]
	}
	return items, nil
}

func parseNetflixTSV(body string, rule RankRule) []RankMediaItem {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return nil
	}
	header := strings.Split(lines[0], "\t")
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	get := func(cols []string, name string) string {
		idx, ok := col[name]
		if !ok || idx < 0 || idx >= len(cols) {
			return ""
		}
		return strings.TrimSpace(cols[idx])
	}

	// 找到最新 week（周榜模式）
	latestWeek := ""
	if _, hasWeek := col["week"]; hasWeek {
		for _, ln := range lines[1:] {
			if strings.TrimSpace(ln) == "" {
				continue
			}
			cols := strings.Split(ln, "\t")
			wk := get(cols, "week")
			if wk > latestWeek {
				latestWeek = wk
			}
		}
	}

	wantCountry := strings.ToLower(strings.TrimSpace(rule.Country))
	wantType := strings.ToLower(strings.TrimSpace(rule.MediaType))
	var out []RankMediaItem
	seen := make(map[string]bool)
	for _, ln := range lines[1:] {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		cols := strings.Split(ln, "\t")
		if latestWeek != "" && get(cols, "week") != latestWeek {
			continue
		}
		if rule.BoardKey == "country_weekly" && wantCountry != "" {
			cName := strings.ToLower(get(cols, "country_name"))
			cISO := strings.ToLower(get(cols, "country_iso2"))
			if cISO != wantCountry && cName != wantCountry && strings.ReplaceAll(cName, " ", "-") != wantCountry {
				continue
			}
		}
		cat := strings.ToLower(get(cols, "category"))
		mt := "电影"
		if strings.Contains(cat, "tv") {
			mt = "电视剧"
		}
		if wantType == "movie" && mt != "电影" {
			continue
		}
		if wantType == "tv" && mt != "电视剧" {
			continue
		}

		showTitle := get(cols, "show_title")
		seasonTitle := get(cols, "season_title")
		if showTitle == "" {
			continue
		}
		season, explicit := extractSeasonFromTitle(seasonTitle)
		if !explicit {
			season, explicit = extractSeasonFromTitle(showTitle)
		}
		if mt == "电视剧" && !explicit && (seasonTitle == "" || strings.EqualFold(seasonTitle, "N/A")) {
			// Netflix 无 season_title 标记通常代表独立单季剧集（第一季）
			s1 := 1
			season = &s1
			explicit = true
		}
		dedupKey := mt + ":" + strings.ToLower(showTitle) + ":" + strings.ToLower(seasonTitle)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		rank, _ := strconv.Atoi(get(cols, "weekly_rank"))
		if rank <= 0 {
			rank, _ = strconv.Atoi(get(cols, "rank"))
		}
		if rank <= 0 {
			rank = len(out) + 1
		}
		out = append(out, RankMediaItem{
			SourceID:       SourceNetflix,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          showTitle,
			MediaType:      mt,
			Season:         season,
			ExplicitSeason: explicit,
			Rank:           rank,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Rank < out[j].Rank
	})
	return out
}

// ==================== 6. AniList GraphQL 动漫榜 ====================

func fetchAniListRule(ctx context.Context, fc *FetchContext, rule RankRule) ([]RankMediaItem, error) {
	limit := rule.Limit
	if limit > 50 {
		limit = 50
	}
	vars := map[string]any{"perPage": limit}
	sortBy := "POPULARITY_DESC"
	query := `query ($perPage: Int, $season: MediaSeason, $seasonYear: Int, $sort: [MediaSort]) {
  Page(page: 1, perPage: $perPage) {
    media(type: ANIME, season: $season, seasonYear: $seasonYear, sort: $sort) {
      id
      format
      averageScore
      startDate { year }
      title { native romaji english }
      coverImage { large }
    }
  }
}`
	switch rule.BoardKey {
	case "trending":
		sortBy = "TRENDING_DESC"
	case "score":
		sortBy = "SCORE_DESC"
	default:
		y, q := resolveSeasonYearQuarter(rule.SeasonMode, rule.Year, rule.Quarter, time.Now())
		seasonEnum := map[string]string{
			"winter": "WINTER",
			"spring": "SPRING",
			"summer": "SUMMER",
			"autumn": "FALL",
		}[q]
		vars["season"] = seasonEnum
		vars["seasonYear"] = y
		sortBy = "POPULARITY_DESC"
	}
	vars["sort"] = []string{sortBy}
	bodyBytes, _ := json.Marshal(map[string]any{
		"query":     query,
		"variables": vars,
	})
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	code, body, err := fc.FetchURL(ctx, http.MethodPost, "https://graphql.anilist.co", headers, string(bodyBytes), fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code == 429 {
		return nil, fmt.Errorf("%w: AniList 返回 HTTP 429", ErrSourceRateLimited)
	}
	if code != 200 {
		return nil, fmt.Errorf("AniList API 返回 HTTP %d", code)
	}
	var resp struct {
		Data struct {
			Page struct {
				Media []struct {
					ID           int    `json:"id"`
					Format       string `json:"format"`
					AverageScore int    `json:"averageScore"`
					StartDate    struct {
						Year int `json:"year"`
					} `json:"startDate"`
					Title struct {
						Native  string `json:"native"`
						Romaji  string `json:"romaji"`
						English string `json:"english"`
					} `json:"title"`
					CoverImage struct {
						Large string `json:"large"`
					} `json:"coverImage"`
				} `json:"media"`
			} `json:"Page"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("解析 AniList 响应失败: %w", err)
	}
	out := make([]RankMediaItem, 0, len(resp.Data.Page.Media))
	for i, it := range resp.Data.Page.Media {
		title := firstNonEmpty(it.Title.Native, it.Title.Romaji, it.Title.English)
		if title == "" {
			continue
		}
		mt := "电视剧"
		if strings.EqualFold(it.Format, "MOVIE") {
			mt = "电影"
		}
		year := ""
		if it.StartDate.Year > 0 {
			year = strconv.Itoa(it.StartDate.Year)
		}
		season, explicit := extractSeasonFromTitle(title)
		if !explicit {
			season, explicit = extractSeasonFromTitle(it.Title.English)
		}
		if !explicit {
			season, explicit = extractSeasonFromTitle(it.Title.Romaji)
		}
		out = append(out, RankMediaItem{
			SourceID:       SourceAniList,
			RuleID:         rule.ID,
			RuleName:       rule.Name,
			Title:          title,
			OriginalTitle:  firstNonEmpty(it.Title.Romaji, it.Title.English),
			Year:           year,
			MediaType:      mt,
			Season:         season,
			ExplicitSeason: explicit,
			AniListID:      it.ID,
			Poster:         strings.TrimSpace(it.CoverImage.Large),
			Vote:           float64(it.AverageScore) / 10.0,
			Rank:           i + 1,
		})
	}
	return out, nil
}

// ==================== 7. 通用自定义 RSS / Atom（兼容 DoubanRankPlus 覆写语法） ====================

var (
	reDoubanSubjectURL = regexp.MustCompile(`douban\.com/subject/(\d+)`)
	reTMDBURL          = regexp.MustCompile(`themoviedb\.org/(movie|tv)/(\d+)`)
	reBangumiURL       = regexp.MustCompile(`(?:bgm\.tv|bangumi\.tv)/subject/(\d+)`)
	reDoubanRatingText = regexp.MustCompile(`评分[:：]?\s*(\d(?:\.\d)?)`)
	reYear4            = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reSeasonCN         = regexp.MustCompile(`第\s*([0-9一二三四五六七八九十]+)\s*[季期部]`)
	reSeasonEN         = regexp.MustCompile(`(?i)(?:\bSeason\s*|\bS)(\d{1,2})\b`)
	rePartNum          = regexp.MustCompile(`(?i)\b(\d)(?:nd|rd|th)\s+Season\b`)
)

// parseCustomRSSLine 兼容 DoubanRankPlus 语法：`https://rsshub.app/douban/doulist/123;/download/tv;@tv@`
func parseCustomRSSLine(raw string) (feedURL, savePath, typeOverride string) {
	parts := strings.Split(strings.TrimSpace(raw), ";")
	feedURL = strings.TrimSpace(parts[0])
	if len(parts) >= 2 {
		savePath = strings.TrimSpace(parts[1])
	}
	if len(parts) >= 3 {
		tag := strings.ToLower(strings.Trim(strings.TrimSpace(parts[2]), "@"))
		switch tag {
		case "movie", "movies", "电影":
			typeOverride = "电影"
		case "tv", "show", "anime", "电视剧":
			typeOverride = "电视剧"
		}
	}
	return
}

func fetchCustomRSSRule(ctx context.Context, fc *FetchContext, sourceID string, rule RankRule) ([]RankMediaItem, error) {
	raw := strings.TrimSpace(rule.CustomURL)
	if raw == "" {
		return nil, errors.New("未填写自定义 RSS 地址")
	}
	feedURL, savePathOverride, typeOverride := parseCustomRSSLine(raw)
	if feedURL == "" {
		return nil, errors.New("自定义 RSS 地址为空")
	}
	code, body, err := fc.FetchURL(ctx, http.MethodGet, feedURL, map[string]string{
		"Accept": "application/rss+xml, application/atom+xml, application/xml, text/xml, */*",
	}, "", fc.SourceCfg.UseProxy)
	if err != nil {
		return nil, err
	}
	if code == 403 || code == 429 {
		return nil, fmt.Errorf("%w: RSS 源返回 HTTP %d", ErrSourceRateLimited, code)
	}
	if code != 200 {
		return nil, fmt.Errorf("RSS 源返回 HTTP %d", code)
	}
	items, err := parseRSSOrAtom(body)
	if err != nil {
		return nil, err
	}
	out := make([]RankMediaItem, 0, min(rule.Limit, len(items)))
	for i, it := range items {
		if len(out) >= rule.Limit {
			break
		}
		title := cleanRSSTitle(it.Title)
		if title == "" {
			continue
		}
		combined := it.Link + " " + it.Description
		doubanID := ""
		if m := reDoubanSubjectURL.FindStringSubmatch(combined); len(m) >= 2 {
			doubanID = m[1]
		}
		tmdbID := 0
		mt := typeOverride
		if m := reTMDBURL.FindStringSubmatch(combined); len(m) >= 3 {
			tmdbID, _ = strconv.Atoi(m[2])
			if mt == "" {
				if m[1] == "movie" {
					mt = "电影"
				} else {
					mt = "电视剧"
				}
			}
		}
		bgmID := 0
		if m := reBangumiURL.FindStringSubmatch(combined); len(m) >= 2 {
			bgmID, _ = strconv.Atoi(m[1])
		}
		if mt == "" {
			if rule.MediaType == "movie" {
				mt = "电影"
			} else if rule.MediaType == "tv" {
				mt = "电视剧"
			}
		}
		var vote float64
		if rm := reDoubanRatingText.FindStringSubmatch(it.Description); len(rm) >= 2 {
			vote, _ = strconv.ParseFloat(rm[1], 64)
		}
		year := extractFourDigitYear(it.Title, it.Description)
		season, explicit := extractSeasonFromTitle(title)
		out = append(out, RankMediaItem{
			SourceID:         sourceID,
			RuleID:           rule.ID,
			RuleName:         rule.Name,
			Title:            title,
			Year:             year,
			MediaType:        mt,
			Season:           season,
			ExplicitSeason:   explicit,
			TMDBID:           tmdbID,
			DoubanID:         doubanID,
			BangumiID:        bgmID,
			Vote:             vote,
			Rank:             i + 1,
			OverrideSavePath: savePathOverride,
		})
	}
	return out, nil
}

type genericFeedItem struct {
	Title       string
	Link        string
	Description string
}

func parseRSSOrAtom(rawXML string) ([]genericFeedItem, error) {
	var rss struct {
		Channel struct {
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal([]byte(rawXML), &rss); err == nil && len(rss.Channel.Items) > 0 {
		out := make([]genericFeedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
			out = append(out, genericFeedItem{
				Title:       strings.TrimSpace(it.Title),
				Link:        strings.TrimSpace(it.Link),
				Description: strings.TrimSpace(it.Description),
			})
		}
		return out, nil
	}

	var atom struct {
		Entries []struct {
			Title string `xml:"title"`
			Link  struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
			Summary string `xml:"summary"`
			Content string `xml:"content"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal([]byte(rawXML), &atom); err == nil && len(atom.Entries) > 0 {
		out := make([]genericFeedItem, 0, len(atom.Entries))
		for _, it := range atom.Entries {
			out = append(out, genericFeedItem{
				Title:       strings.TrimSpace(it.Title),
				Link:        strings.TrimSpace(it.Link.Href),
				Description: strings.TrimSpace(it.Summary + " " + it.Content),
			})
		}
		return out, nil
	}
	return nil, errors.New("无法解析 RSS/Atom XML 内容")
}

// ==================== 通用文本/季度辅助函数 ====================

func cleanRSSTitle(raw string) string {
	s := html.UnescapeString(strings.TrimSpace(raw))
	// 去除类似 "1. 影片名" / "Top1 影片名" 排名序号前缀
	s = regexp.MustCompile(`^\s*(?:Top\s*)?\d+[.、\s]+`).ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func extractFourDigitYear(inputs ...string) string {
	for _, s := range inputs {
		if m := reYear4.FindStringSubmatch(s); len(m) >= 2 {
			return m[1]
		}
	}
	return ""
}

func extractSeasonFromTitle(title string) (*int, bool) {
	if m := reSeasonCN.FindStringSubmatch(title); len(m) >= 2 {
		if n := parseCNOrArabicInt(m[1]); n >= 0 {
			return &n, true
		}
	}
	if m := reSeasonEN.FindStringSubmatch(title); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
			return &n, true
		}
	}
	if m := rePartNum.FindStringSubmatch(title); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
			return &n, true
		}
	}
	return nil, false
}

func parseCNOrArabicInt(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{
		'零': 0, '一': 1, '二': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	rs := []rune(s)
	if len(rs) == 1 {
		if rs[0] == '十' {
			return 10
		}
		if v, ok := digits[rs[0]]; ok {
			return v
		}
		return -1
	}
	// 支持 十一..九十九（如 第十七季 -> 17）
	for i, r := range rs {
		if r == '十' {
			tens := 1
			if i > 0 {
				if v, ok := digits[rs[i-1]]; ok {
					tens = v
				} else {
					return -1
				}
			}
			ones := 0
			if i+1 < len(rs) {
				if v, ok := digits[rs[i+1]]; ok {
					ones = v
				} else {
					return -1
				}
			}
			return tens*10 + ones
		}
	}
	return -1
}

func resolveSeasonYearQuarter(mode string, customYear int, customQuarter string, now time.Time) (int, string) {
	y := now.Year()
	m := int(now.Month())
	idx := (m - 1) / 3 // 0=winter,1=spring,2=summer,3=autumn
	quarters := []string{"winter", "spring", "summer", "autumn"}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "prev":
		idx--
		if idx < 0 {
			idx = 3
			y--
		}
		return y, quarters[idx]
	case "next":
		idx++
		if idx > 3 {
			idx = 0
			y++
		}
		return y, quarters[idx]
	case "custom":
		if customYear >= 1990 && customYear <= 2100 {
			y = customYear
		}
		q := strings.ToLower(strings.TrimSpace(customQuarter))
		if q == "winter" || q == "spring" || q == "summer" || q == "autumn" {
			return y, q
		}
		return y, quarters[idx]
	default:
		return y, quarters[idx]
	}
}

func quarterDateRange(year int, quarter string) (string, string) {
	switch quarter {
	case "spring":
		return fmt.Sprintf("%04d-04-01", year), fmt.Sprintf("%04d-07-01", year)
	case "summer":
		return fmt.Sprintf("%04d-07-01", year), fmt.Sprintf("%04d-10-01", year)
	case "autumn":
		return fmt.Sprintf("%04d-10-01", year), fmt.Sprintf("%04d-01-01", year+1)
	default:
		return fmt.Sprintf("%04d-01-01", year), fmt.Sprintf("%04d-04-01", year)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
