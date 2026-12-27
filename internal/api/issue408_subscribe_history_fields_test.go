package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue408_AddSubscribeHistoryPreservesAllFields(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	defer database.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	adapter := &pluginSubscribeAdapter{
		db:   database,
		repo: subRepo,
	}

	season := 2
	totalEp := 12
	startEp := 3
	vote := 8.6
	req := pluginsdk.AddSubscribeRequest{
		Title:           "星海追光",
		Year:            "2025",
		Type:            "tv",
		Keyword:         "星海",
		IMDBID:          "tt7654321",
		DoubanID:        "12345678",
		MediaSource:     "douban",
		MediaID:         "douban:12345678",
		EpisodeGroup:    "  grp-demo-01  ",
		Season:          &season,
		Poster:          "  https://example.invalid/posters/show-a.jpg  ",
		Backdrop:        "  https://example.invalid/backdrops/show-a.jpg  ",
		Vote:            &vote,
		Description:     "  虚构剧集完整归档简介  ",
		TotalEpisode:    &totalEp,
		StartEpisode:    &startEp,
		Sites:           []int64{101, 202},
		FilterGroups:    []string{"HDR-Prefer", "CN-Sub"},
		Downloader:      "qb-demo",
		SavePath:        "  /media/tv/demo-show  ",
		Quality:         "WEB-DL",
		Resolution:      "2160p",
		Effect:          "HDR",
		ReleaseGroup:    "DemoGrp",
		Include:         "国语|双语",
		Exclude:         "CAM|TS",
		CustomWords:     "第2季 => S02",
		BestVersion:     1,
		BestVersionFull: true,
		SearchIMDBID:    true,
		UserNote:        "分集洗版转全集前归档",
		Username:        "demo_user",
	}

	if err := adapter.AddSubscribeHistory(ctx, req); err != nil {
		t.Fatalf("AddSubscribeHistory 失败: %v", err)
	}

	// 1. 直接查库核验 subscribehistory 全部持久化列
	var (
		name, year, mtype, keyword, imdbID, doubanID, mediaSource, mediaID string
		poster, backdrop, desc, inc, exc, quality, resolution, effect      string
		username, sitesRaw, savePath, customWords, filterGroupsRaw, epGrp  string
		tmdbID, bangumiID, gotSeason, gotTotal, gotStart                   int
		gotBestVer, gotBestVerFull, gotSearchIMDB                          int
		gotVote                                                            float64
	)
	err = database.QueryRow(ctx, `
		SELECT name, COALESCE(year,''), COALESCE(type,''), COALESCE(keyword,''),
		       COALESCE(tmdbid,0), COALESCE(imdbid,''), COALESCE(doubanid,''), COALESCE(bangumiid,0),
		       COALESCE(media_source,''), COALESCE(media_id,''), COALESCE(season,0),
		       COALESCE(poster,''), COALESCE(backdrop,''), COALESCE(vote,0), COALESCE(description,''),
		       COALESCE(include,''), COALESCE(exclude,''), COALESCE(quality,''), COALESCE(resolution,''), COALESCE(effect,''),
		       COALESCE(total_episode,0), COALESCE(start_episode,0), COALESCE(username,''),
		       COALESCE(sites,''), COALESCE(best_version,0), COALESCE(best_version_full,0),
		       COALESCE(save_path,''), COALESCE(search_imdbid,0), COALESCE(custom_words,''),
		       COALESCE(filter_groups,''), COALESCE(episode_group,'')
		FROM subscribehistory ORDER BY id DESC LIMIT 1`).Scan(
		&name, &year, &mtype, &keyword,
		&tmdbID, &imdbID, &doubanID, &bangumiID,
		&mediaSource, &mediaID, &gotSeason,
		&poster, &backdrop, &gotVote, &desc,
		&inc, &exc, &quality, &resolution, &effect,
		&gotTotal, &gotStart, &username,
		&sitesRaw, &gotBestVer, &gotBestVerFull,
		&savePath, &gotSearchIMDB, &customWords,
		&filterGroupsRaw, &epGrp,
	)
	if err != nil {
		t.Fatalf("查询 subscribehistory 失败: %v", err)
	}
	if name != "星海追光" || year != "2025" || mtype != string(domain.MediaTypeTV) || keyword != "星海" {
		t.Fatalf("基础信息不符: name=%q year=%q type=%q keyword=%q", name, year, mtype, keyword)
	}
	if tmdbID != 0 || imdbID != "tt7654321" || doubanID != "12345678" || bangumiID != 0 {
		t.Fatalf("外部 ID 不符: tmdb=%d imdb=%q douban=%q bangumi=%d", tmdbID, imdbID, doubanID, bangumiID)
	}
	if mediaSource != "douban" || mediaID != "12345678" {
		t.Fatalf("媒体身份不符: media_source=%q media_id=%q", mediaSource, mediaID)
	}
	if gotSeason != 2 || gotTotal != 12 || gotStart != 3 || epGrp != "grp-demo-01" {
		t.Fatalf("范围与集数不符: season=%d total=%d start=%d ep_group=%q", gotSeason, gotTotal, gotStart, epGrp)
	}
	if poster != "https://example.invalid/posters/show-a.jpg" ||
		backdrop != "https://example.invalid/backdrops/show-a.jpg" ||
		gotVote != 8.6 || desc != "虚构剧集完整归档简介" {
		t.Fatalf("展示字段不符: poster=%q backdrop=%q vote=%v desc=%q", poster, backdrop, gotVote, desc)
	}
	if inc != "国语|双语" || exc != "CAM|TS" || quality != "WEB-DL" || resolution != "2160p" || effect != "HDR" || customWords != "第2季 => S02" {
		t.Fatalf("过滤与画质规则不符: include=%q exclude=%q quality=%q resolution=%q effect=%q custom_words=%q",
			inc, exc, quality, resolution, effect, customWords)
	}
	if username != "demo_user" || savePath != "/media/tv/demo-show" ||
		gotBestVer != 1 || gotBestVerFull != 1 || gotSearchIMDB != 1 {
		t.Fatalf("模式与归属不符: user=%q save_path=%q best=%d best_full=%d search_imdb=%d",
			username, savePath, gotBestVer, gotBestVerFull, gotSearchIMDB)
	}
	if sitesRaw != "[101,202]" || filterGroupsRaw != `["HDR-Prefer","CN-Sub"]` {
		t.Fatalf("JSON 切片列不符: sites=%q filter_groups=%q", sitesRaw, filterGroupsRaw)
	}

	// 2. 通过 GET /api/v1/subscribe/history/tv 验证 HTTP 读取路径完整回传
	srv := NewServer(Dependencies{
		DB:            database,
		Config:        &config.Manager{Store: database},
		SubscribeRepo: subRepo,
	})
	adminCtx := context.WithValue(ctx, ctxKeyPrincipal, &Principal{
		Payload:     &auth.TokenPayload{Sub: 1, Username: "admin", SuperUser: true},
		User:        &db.User{ID: 1, Name: "admin", IsSuperuser: true, IsActive: true},
		AuthMethod:  "jwt",
		Interactive: true,
	})
	httpReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/history/tv?page=1&count=20", nil).WithContext(adminCtx)
	rec := httptest.NewRecorder()
	srv.handleListSubscribeHistoryType(rec, httpReq, "tv")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/subscribe/history/tv 状态异常: code=%d body=%s", rec.Code, rec.Body.String())
	}

	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("解析订阅历史 JSON 失败: %v body=%s", err, rec.Body.String())
	}
	if len(rows) != 1 {
		t.Fatalf("期望返回 1 条历史记录，实际 %d", len(rows))
	}
	item := rows[0]
	if item["total_episode"] != float64(12) || item["start_episode"] != float64(3) {
		t.Fatalf("API 返回集数字段异常: total=%v start=%v", item["total_episode"], item["start_episode"])
	}
	if item["poster"] != "https://example.invalid/posters/show-a.jpg" ||
		item["backdrop"] != "https://example.invalid/backdrops/show-a.jpg" {
		t.Fatalf("API 返回海报/背景图异常: poster=%v backdrop=%v", item["poster"], item["backdrop"])
	}
	if item["doubanid"] != "12345678" || item["imdbid"] != "tt7654321" ||
		item["media_source"] != "douban" || item["media_id"] != "12345678" {
		t.Fatalf("API 返回媒体身份异常: doubanid=%v imdbid=%v source=%v id=%v",
			item["doubanid"], item["imdbid"], item["media_source"], item["media_id"])
	}
	if item["best_version"] != true || item["best_version_full"] != true || item["search_imdbid"] != true {
		t.Fatalf("API 返回布尔标志异常: best=%v best_full=%v search_imdb=%v",
			item["best_version"], item["best_version_full"], item["search_imdbid"])
	}
	if item["save_path"] != "/media/tv/demo-show" || item["episode_group"] != "grp-demo-01" ||
		item["include"] != "国语|双语" || item["exclude"] != "CAM|TS" ||
		item["quality"] != "WEB-DL" || item["resolution"] != "2160p" || item["effect"] != "HDR" ||
		item["custom_words"] != "第2季 => S02" || item["keyword"] != "星海" || item["vote"] != 8.6 {
		t.Fatalf("API 返回规则/展示字段异常: %+v", item)
	}
	if !reflect.DeepEqual(item["sites"], []any{float64(101), float64(202)}) {
		t.Fatalf("API 返回 sites 异常: %#v", item["sites"])
	}
	if !reflect.DeepEqual(item["filter_groups"], []any{"HDR-Prefer", "CN-Sub"}) {
		t.Fatalf("API 返回 filter_groups 异常: %#v", item["filter_groups"])
	}

	// 3. 通过插件侧 SubscribeHistoryReader 核验关键摘要字段
	pluginItems, err := adapter.ListSubscribeHistory(ctx, 10)
	if err != nil || len(pluginItems) != 1 {
		t.Fatalf("ListSubscribeHistory 失败: len=%d err=%v", len(pluginItems), err)
	}
	if pluginItems[0].TotalEpisode != 12 ||
		pluginItems[0].Poster != "https://example.invalid/posters/show-a.jpg" ||
		pluginItems[0].Backdrop != "https://example.invalid/backdrops/show-a.jpg" ||
		pluginItems[0].EpisodeGroup != "grp-demo-01" {
		t.Fatalf("插件侧订阅历史摘要不符: %+v", pluginItems[0])
	}
}

func TestIssue408_AddSubscribeHistoryCustomMediaAndNilBoundaries(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	defer database.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	adapter := &pluginSubscribeAdapter{
		db:   database,
		repo: subRepo,
	}

	// 1. repo == nil 不 panic
	nilAdapter := &pluginSubscribeAdapter{}
	if err := nilAdapter.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{Title: "空仓储"}); err != nil {
		t.Fatalf("repo==nil 不应报错: %v", err)
	}

	// 2. save_path 含空字节应拒绝
	if err := adapter.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title:    "非法路径",
		Type:     "电影",
		SavePath: "/media/movies/\x00bad",
	}); err == nil {
		t.Fatalf("含空字节 save_path 应返回错误")
	}

	// 3. 指针/切片全 nil 边界 + 非 TMDB/豆瓣/Bangumi 自定义来源透传
	if err := adapter.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title:       "自定义来源动画",
		Type:        "电视剧",
		MediaSource: "anilist",
		MediaID:     "99887",
		Username:    "demo_user",
	}); err != nil {
		t.Fatalf("自定义来源归档失败: %v", err)
	}

	// 4. 仅通过 media_id 带前缀传入豆瓣身份，应自动回填 doubanid 并归一化 media_source/media_id
	if err := adapter.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title:       "仅前缀豆瓣剧集",
		Type:        "电视剧",
		MediaSource: "douban",
		MediaID:     "douban:87654321",
	}); err != nil {
		t.Fatalf("仅前缀豆瓣归档失败: %v", err)
	}

	// 5. 完全最小空字段请求（全 nil 指针）不 panic
	if err := adapter.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title: "最小空字段电影",
		Type:  "电影",
	}); err != nil {
		t.Fatalf("最小空字段归档失败: %v", err)
	}

	tvRows, err := database.ListSubscribeHistory(ctx, "电视剧", 1, 20)
	if err != nil || len(tvRows) != 2 {
		t.Fatalf("查询电视剧历史失败: len=%d err=%v", len(tvRows), err)
	}
	byName := make(map[string]map[string]any, len(tvRows))
	for _, row := range tvRows {
		byName[row["name"].(string)] = row
	}
	aniRow := byName["自定义来源动画"]
	if aniRow["media_source"] != "anilist" || aniRow["media_id"] != "99887" {
		t.Fatalf("自定义来源未保留: %+v", aniRow)
	}
	if !reflect.DeepEqual(aniRow["sites"], []int64{}) || !reflect.DeepEqual(aniRow["filter_groups"], []string{}) {
		t.Fatalf("空 JSON 切片应返回空 slice: sites=%#v filter_groups=%#v", aniRow["sites"], aniRow["filter_groups"])
	}
	if aniRow["best_version"] != false || aniRow["best_version_full"] != false || aniRow["total_episode"] != 0 {
		t.Fatalf("默认值不符: %+v", aniRow)
	}

	doubanRow := byName["仅前缀豆瓣剧集"]
	if doubanRow["doubanid"] != "87654321" || doubanRow["media_source"] != "douban" || doubanRow["media_id"] != "87654321" {
		t.Fatalf("前缀豆瓣身份回填异常: %+v", doubanRow)
	}

	// 6. 验证 buildSubscribeRecordFromPluginRequest 拷贝切片不共享底层数组
	origSites := []int64{1, 2}
	origGroups := []string{"g1"}
	built := buildSubscribeRecordFromPluginRequest(pluginsdk.AddSubscribeRequest{
		Title:        "切片隔离测试",
		Sites:        origSites,
		FilterGroups: origGroups,
	}, "/media/demo")
	origSites[0] = 999
	origGroups[0] = "mutated"
	if built.Sites[0] != 1 || built.FilterGroups[0] != "g1" {
		t.Fatalf("切片未独立拷贝: sites=%v groups=%v", built.Sites, built.FilterGroups)
	}
}
