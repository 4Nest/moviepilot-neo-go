package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestLibraryRecommendAndMediaServerTVDBCompat(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "recommend_compat.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	// 1. Upsert 写入数字/字符串/空 TVDBID，并验证空 TVDBID 二次同步不会抹除既有值
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "剧集",
			ItemID:   "tv-num",
			ItemType: "电视剧",
			Title:    "三体",
			Year:     "2023",
			TMDBID:   201834,
			TVDBID:   "421520",
			Path:     "/media/TV/三体",
		},
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "mv-empty",
			ItemType: "电影",
			Title:    "鲸口脱险",
			Year:     "2026",
			TMDBID:   123456,
			TVDBID:   "",
			Path:     "/media/Movie/鲸口脱险.mkv",
		},
	}); err != nil {
		t.Fatalf("首次 UpsertMediaServerItems 失败: %v", err)
	}

	// 二次局部同步不带 TVDBID，且变更标题，验证 COALESCE(excluded.tvdbid, mediaserveritem.tvdbid) 保留原 TVDBID
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "剧集",
			ItemID:   "tv-num",
			ItemType: "电视剧",
			Title:    "三体（国产版）",
			Year:     "2023",
			TMDBID:   201834,
			TVDBID:   "",
			Path:     "/media/TV/三体",
		},
	}); err != nil {
		t.Fatalf("二次局部 UpsertMediaServerItems 失败: %v", err)
	}

	// 2. 模拟存量 Python 库写入整型 tvdbid 与 NULL/JSON note，验证 ListMediaServerLibraryCandidates 的 CAST(... AS TEXT) 读取
	if _, err := d.Exec(ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, year, tmdbid, tvdbid, path, note, lst_mod_date)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, "Emby", "动漫", "legacy-int", "电视剧", "葬送的芙莉莲", "2023", 209867, 424536, "/media/Anime/Frieren", `{"poster":"https://img.example/1.jpg"}`, "2026-12-19 12:00:00"); err != nil {
		t.Fatalf("写入模拟存量整型 tvdbid 记录失败: %v", err)
	}
	if _, err := d.Exec(ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, year, tmdbid, tvdbid, path, note, lst_mod_date)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, NULL, ?)
	`, "Emby", "电影", "legacy-null", "电影", "星际穿越", "2014", 157336, "/media/Movie/Interstellar.mkv", "2026-12-19 11:00:00"); err != nil {
		t.Fatalf("写入 NULL tvdbid/note 记录失败: %v", err)
	}

	cands, err := d.ListMediaServerLibraryCandidates(ctx, 50)
	if err != nil {
		t.Fatalf("ListMediaServerLibraryCandidates 失败: %v", err)
	}
	byID := make(map[string]MediaServerLibraryCandidate, len(cands))
	for _, c := range cands {
		byID[c.ItemID] = c
	}

	if got, ok := byID["tv-num"]; !ok || got.Title != "三体（国产版）" || got.TVDBID != "421520" {
		t.Fatalf("期望 tv-num 保留原 tvdbid=421520 且更新标题，实际=%+v", got)
	}
	if got, ok := byID["mv-empty"]; !ok || got.TVDBID != "" {
		t.Fatalf("期望 mv-empty 读取到空 tvdbid，实际=%+v", got)
	}
	if got, ok := byID["legacy-int"]; !ok || got.TVDBID != "424536" || got.Note != `{"poster":"https://img.example/1.jpg"}` {
		t.Fatalf("期望 legacy-int 正确转换整型 tvdbid 与 JSON note，实际=%+v", got)
	}
	if got, ok := byID["legacy-null"]; !ok || got.TVDBID != "" || got.Note != "" {
		t.Fatalf("期望 legacy-null 安全兜底为空字符串，实际=%+v", got)
	}

	// 3. 验证非 PG 方言直接返回 false 且不污染三态缓存
	if d.isPGMediaServerTVDBInteger(ctx) {
		t.Fatalf("SQLite 方言不应判定为 PG 整型 tvdbid")
	}
	if d.pgTVDBIsIntState.Load() != 0 {
		t.Fatalf("SQLite 方言不应写入 PG 缓存状态，实际=%d", d.pgTVDBIsIntState.Load())
	}

	// 4. 验证 Issue #133：UpsertMediaServerItems 正常持久化轻量 note，且局部空 note 同步绝不覆盖库内已有 note
	richNote := `{"overview":"库内中文简介","backdrop_image_tags":["bg1"],"primary_image_tag":"p1"}`
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "动漫",
			ItemID:   "tv-note-1",
			ItemType: "电视剧",
			Title:    "星尘物语",
			Year:     "2026",
			Path:     "/media/Anime/星尘物语",
			Note:     richNote,
		},
	}); err != nil {
		t.Fatalf("写入带 Note 的 MediaServerItem 失败: %v", err)
	}
	// 局部同步不携带 Note（空串），不应抹除库内已有 note
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "动漫",
			ItemID:   "tv-note-1",
			ItemType: "电视剧",
			Title:    "星尘物语（修订）",
			Year:     "2026",
			Path:     "/media/Anime/星尘物语",
			Note:     "",
		},
	}); err != nil {
		t.Fatalf("局部空 Note Upsert 失败: %v", err)
	}
	candsAfter, err := d.ListMediaServerLibraryCandidates(ctx, 50)
	if err != nil {
		t.Fatalf("ListMediaServerLibraryCandidates 二次查询失败: %v", err)
	}
	var gotNoteItem *MediaServerLibraryCandidate
	for i := range candsAfter {
		if candsAfter[i].ItemID == "tv-note-1" {
			gotNoteItem = &candsAfter[i]
			break
		}
	}
	if gotNoteItem == nil || gotNoteItem.Title != "星尘物语（修订）" || gotNoteItem.Note != richNote {
		t.Fatalf("期望保留原有 richNote 且更新标题，实际=%+v", gotNoteItem)
	}
}
