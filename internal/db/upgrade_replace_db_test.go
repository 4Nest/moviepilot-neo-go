package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestFindSuccessfulTransferHistoryByMediaEpisode_ExcludesMultiEpisodeAndFailures(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	insertHist := func(src, dest, destStorage, destItem, mtype, title string, tmdb int, seasons, episodes string, status bool) int64 {
		t.Helper()
		res, ierr := database.Exec(ctx, `
			INSERT INTO transferhistory (
				src, src_storage, dest, dest_storage, dest_fileitem,
				mode, type, title, year, tmdbid, seasons, episodes, status, date
			) VALUES (?, 'local', ?, ?, ?, 'upload_115', ?, ?, '2026', ?, ?, ?, ?, '2026-03-01 12:00:00')`,
			src, dest, destStorage, destItem, mtype, title, tmdb, seasons, episodes, status,
		)
		if ierr != nil {
			t.Fatalf("插入 transferhistory 失败: %v", ierr)
		}
		id, _ := res.LastInsertId()
		return id
	}

	// 同剧同季单集 E11 成功记录 #1（工作流先入库 CR）
	idCR := insertHist(
		"/media/Raw/CR/Frieren.S01E11.CR.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E11 - 1080p CR.mkv",
		"u115",
		`{"fileid":"fid_cr_011","storage":"u115","size":1024000}`,
		"电视剧", "葬送的芙莉莲", 209867, "S01", "E11", true,
	)
	// 同剧同季单集 E11 成功记录 #2
	idOldSub := insertHist(
		"/media/Raw/OldSub/Frieren.S01E11.OldSub.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E11 - 1080p OldSub.mkv",
		"u115",
		`{"fileid":"fid_old_011","storage":"u115","size":2048000}`,
		"电视剧", "葬送的芙莉莲", 209867, "S01", "E11", true,
	)
	// 连集包 E01-E12（绝不能被单集 E11 查出！）
	insertHist(
		"/media/Raw/Pack/Frieren.S01E01-E12.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E01-E12.mkv",
		"u115", `{"fileid":"fid_pack"}`, "电视剧", "葬送的芙莉莲", 209867, "S01", "E01-E12", true,
	)
	// 逗号多集 E11,E12（绝不能被单集 E11 查出！）
	insertHist(
		"/media/Raw/Multi/Frieren.S01E11E12.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E11E12.mkv",
		"u115", `{"fileid":"fid_multi"}`, "电视剧", "葬送的芙莉莲", 209867, "S01", "E11,E12", true,
	)
	// 失败记录 status=false（绝不能查出）
	insertHist(
		"/media/Raw/Fail/Frieren.S01E11.Fail.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E11 - Fail.mkv",
		"u115", `{"fileid":"fid_fail"}`, "电视剧", "葬送的芙莉莲", 209867, "S01", "E11", false,
	)
	// 邻集 E12 与不同季 S02（绝不能查出）
	insertHist(
		"/media/Raw/E12/Frieren.S01E12.mkv",
		"/media/Anime/Frieren (2026)/Season 01/Frieren - S01E12.mkv",
		"u115", `{"fileid":"fid_e12"}`, "电视剧", "葬送的芙莉莲", 209867, "S01", "E12", true,
	)
	insertHist(
		"/media/Raw/S02/Frieren.S02E11.mkv",
		"/media/Anime/Frieren (2026)/Season 02/Frieren - S02E11.mkv",
		"u115", `{"fileid":"fid_s02e11"}`, "电视剧", "葬送的芙莉莲", 209867, "S02", "E11", true,
	)

	// 关联 strm_record 并校验 LEFT JOIN 与 GetStrmByCloudPath
	crCloudPath := "/media/Anime/Frieren (2026)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
	crStrmPath := "/strm/Anime/Frieren (2026)/Season 01/Frieren - S01E11 - 1080p CR.strm"
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      crStrmPath,
		MediaRelPath:  "Anime/Frieren (2026)/Season 01/Frieren - S01E11 - 1080p CR.mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "fid_cr_011",
		PickCode:      "pc_cr_011",
		CloudPath:     crCloudPath,
		FileSize:      1024000,
		TransferID:    &idCR,
		CloudUploaded: true,
	}); err != nil {
		t.Fatalf("写入 strm_record 失败: %v", err)
	}

	got, err := database.FindSuccessfulTransferHistoryByMediaEpisode(ctx, 209867, "电视剧", "S01", "E11", 20)
	if err != nil {
		t.Fatalf("查询单集成功历史失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("期望精确命中 2 条 S01E11 成功记录，实际=%d (%+v)", len(got), got)
	}
	if got[0].ID != idOldSub || got[1].ID != idCR {
		t.Fatalf("期望按 id DESC 排序 [%d, %d]，实际=[%d, %d]", idOldSub, idCR, got[0].ID, got[1].ID)
	}
	if got[1].StrmPath != crStrmPath || got[1].CloudPath != crCloudPath {
		t.Fatalf("LEFT JOIN strm_record 投影异常: %+v", got[1])
	}

	// 入参为连集时直接返回空，绝不误查
	multiArg, err := database.FindSuccessfulTransferHistoryByMediaEpisode(ctx, 209867, "电视剧", "S01", "E01-E12", 20)
	if err != nil || len(multiArg) != 0 {
		t.Fatalf("连集入参应返回空，实际 len=%d err=%v", len(multiArg), err)
	}

	// 验证 GetStrmByCloudPath
	byCloud, err := database.GetStrmByCloudPath(ctx, "u115", crCloudPath)
	if err != nil || byCloud == nil || byCloud.RemoteFileID != "fid_cr_011" || byCloud.StrmPath != crStrmPath {
		t.Fatalf("GetStrmByCloudPath 异常: rec=%+v err=%v", byCloud, err)
	}

	// 验证电影单文件查询（含历史误写 E00 占位）
	idMovie1 := insertHist(
		"/media/Raw/Movie/Dune.2024.1080p.mkv",
		"/media/Movie/Dune (2024)/Dune (2024) - 1080p.mkv",
		"u115", `{"fileid":"fid_mv_1"}`, "电影", "沙丘2", 693134, "", "", true,
	)
	idMovieLegacy := insertHist(
		"/media/Raw/Movie/Dune.2024.720p.mkv",
		"/media/Movie/Dune (2024)/Dune (2024) - 720p.mkv",
		"u115", `{"fileid":"fid_mv_0"}`, "电影", "沙丘2", 693134, "", "E00", true,
	)
	movieRows, err := database.FindSuccessfulTransferHistoryByMediaEpisode(ctx, 693134, "电影", "", "", 20)
	if err != nil {
		t.Fatalf("查询电影历史失败: %v", err)
	}
	if len(movieRows) != 2 || movieRows[0].ID != idMovieLegacy || movieRows[1].ID != idMovie1 {
		t.Fatalf("期望返回 2 条电影记录且 id DESC，实际=%+v", movieRows)
	}
	if movieRows[0].Episodes != "" {
		t.Fatalf("电影历史占位 E00 应清洗为空字符串，实际=%q", movieRows[0].Episodes)
	}
}
