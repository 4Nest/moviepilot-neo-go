package db

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue613_QueryMediaServerPresenceWithExternalIdentityAndAntiCrossMatch(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue613_snapshot.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	err = database.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:     "Emby",
			Library:    "动画",
			ItemID:     "item-other-tmdb",
			ItemType:   "电视剧",
			Title:      "同名动画",
			Year:       "2024",
			TMDBID:     999999,
			SeasonInfo: map[int][]int{1: {1, 2}},
		},
		{
			Server:     "Emby",
			Library:    "动画",
			ItemID:     "item-bgm-ext",
			ItemType:   "电视剧",
			Title:      "另一标题",
			Year:       "2024",
			SeasonInfo: map[int][]int{1: {1, 2, 3}},
			Note:       `{"ext_ids":{"bangumi":"424242","anilist":"154587"}}`,
		},
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "item-douban-ext",
			ItemType: "电影",
			Title:    "豆瓣存档片",
			Year:     "2024",
			Note:     `{"ext_ids":{"douban":"36902212"}}`,
		},
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "item-unscraped",
			ItemType: "电影",
			Title:    "未刮削电影",
			Year:     "2024",
		},
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "item-tvdb",
			ItemType: "电影",
			Title:    "TVDB影片",
			Year:     "2024",
			TVDBID:   "765432",
		},
	})
	if err != nil {
		t.Fatalf("UpsertMediaServerItems failed: %v", err)
	}

	// 1. 携带 bangumi 外部身份查同名异作品（库内行带 tmdbid=999999）-> 必须防串台返回空
	cross, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeTV,
		ExternalSource: "bangumi",
		ExternalID:     "777777",
		Title:          "同名动画",
		Year:           "2024",
	})
	if err != nil {
		t.Fatalf("QueryMediaServerPresenceWithIdentity cross err=%v", err)
	}
	if cross.HasRows || cross.MovieExists || len(cross.SeasonEpisodes) != 0 {
		t.Fatalf("离线快照严禁把带其他 TMDB 的同名异作品误判为存在: %+v", cross)
	}

	// 2. 纯标题查询（无外部身份）仍向后兼容命中同名行
	titleOnly, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:  domain.MediaTypeTV,
		Title: "同名动画",
		Year:  "2024",
	})
	if err != nil || !titleOnly.HasRows || !reflect.DeepEqual(titleOnly.SeasonEpisodes[1], []int{1, 2}) {
		t.Fatalf("纯标题离线快照查询应保持向后兼容: res=%+v err=%v", titleOnly, err)
	}

	// 3. 无标题仅凭 note.ext_ids（bangumi / anilist / douban）精确命中
	bgmHit, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeTV,
		ExternalSource: "bangumi",
		ExternalID:     "424242",
	})
	if err != nil || !bgmHit.HasRows || !reflect.DeepEqual(bgmHit.SeasonEpisodes[1], []int{1, 2, 3}) {
		t.Fatalf("期望通过 note.ext_ids 精确命中 bangumi:424242: res=%+v err=%v", bgmHit, err)
	}

	aniHit, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeTV,
		ExternalSource: "anilist",
		ExternalID:     "154587",
	})
	if err != nil || !aniHit.HasRows || !reflect.DeepEqual(aniHit.SeasonEpisodes[1], []int{1, 2, 3}) {
		t.Fatalf("期望通过 note.ext_ids 精确命中 anilist:154587: res=%+v err=%v", aniHit, err)
	}

	dbHit, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeMovie,
		ExternalSource: "douban",
		ExternalID:     "36902212",
	})
	if err != nil || !dbHit.MovieExists {
		t.Fatalf("期望通过 note.ext_ids 精确命中 douban:36902212: res=%+v err=%v", dbHit, err)
	}

	// 4. 按 tvdb 精确命中
	tvdbHit, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeMovie,
		ExternalSource: "tvdb",
		ExternalID:     "765432",
	})
	if err != nil || !tvdbHit.MovieExists {
		t.Fatalf("期望按 tvdb 精确命中: res=%+v err=%v", tvdbHit, err)
	}

	// 5. 完全未刮削行允许标题+年份兜底命中
	unscrapedHit, err := database.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:           domain.MediaTypeMovie,
		ExternalSource: "douban",
		ExternalID:     "999888",
		Title:          "未刮削电影",
		Year:           "2024",
	})
	if err != nil || !unscrapedHit.MovieExists {
		t.Fatalf("期望未刮削条目仍可按标题+年份兜底命中: res=%+v err=%v", unscrapedHit, err)
	}
}

func TestIssue613_TransferHistoryExternalIdentityLookupAndRecentPresence(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue613_transfer.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	// 1. 写入带 doubanid + tmdbid 的电影整理记录
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, imdbid, doubanid, media_source, media_id, status, date)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, "/downloads/a.mkv", "/media/a.mkv", "电影", "测试片", "2024", 693134, "tt15239678", "36902212", "douban", "36902212", true, nowStr); err != nil {
		t.Fatalf("insert movie transferhistory failed: %v", err)
	}
	// 2. 写入纯 bangumi（无 tmdbid）的剧集整理记录（含一条正片与一条衍生变体）
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, bangumiid, media_source, media_id, seasons, episodes, status, date)
		VALUES
		(?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?),
		(?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)
	`,
		"/downloads/show.s01e01.mkv", "/media/Show/S01E01.mkv", "电视剧", "纯Bangumi番剧", "2024", 424242, "bangumi", "424242", "S01", "E01-E02", true, nowStr,
		"/downloads/show.s01e03.pure.mkv", "/media/Show/Show - S01E03 纯享版.mkv", "电视剧", "纯Bangumi番剧", "2024", 424242, "bangumi", "424242", "S01", "E03", true, nowStr,
	); err != nil {
		t.Fatalf("insert tv transferhistory failed: %v", err)
	}

	gotTMDB, gotIMDB, err := database.LookupTransferHistoryStandardIDs(ctx, domain.MediaTypeMovie, "douban", "36902212")
	if err != nil || gotTMDB != 693134 || gotIMDB != "tt15239678" {
		t.Fatalf("LookupTransferHistoryStandardIDs 结果异常: tmdb=%d imdb=%q err=%v", gotTMDB, gotIMDB, err)
	}

	presTV, err := database.QueryRecentTransferPresenceByIdentity(
		ctx,
		domain.MediaTypeTV,
		0,
		"",
		"bangumi",
		"424242",
		time.Now().Add(-2*time.Hour),
	)
	if err != nil {
		t.Fatalf("QueryRecentTransferPresenceByIdentity failed: %v", err)
	}
	if !presTV.HasRows || !reflect.DeepEqual(presTV.SeasonEpisodes[1], []int{1, 2}) {
		t.Fatalf("期望近期整理记录命中 bangumi:424242 正片 S01E01-E02 且排除纯享变体 E03，实际=%+v", presTV)
	}
}
