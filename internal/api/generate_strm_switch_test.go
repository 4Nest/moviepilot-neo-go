package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestGenerateStrmDirectorySwitch_MappingsAndManualResolution(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "GD 冷备番剧（不生成STRM）",
			"storage":         "local",
			"download_path":   "/dl/gd-backup",
			"library_storage": "gdrive",
			"library_path":    "/Aniup",
			"media_type":      "电视剧",
			"generate_strm":   false,
		},
		{
			"name":            "115 正常观影（默认生成STRM）",
			"storage":         "local",
			"download_path":   "/dl/115-watch",
			"library_storage": "u115",
			"library_path":    "/media",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. LoadStrmRuntimeConfig：generate_strm=false 的 GD 目录不得自动同步进 EffectiveMappings，且保留 defaultStrmRoot 回退
	defaultStrmRoot := filepath.Join(tmpDir, "config", "strm")
	rtCfg := LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, "http://127.0.0.1:3801/redirect")
	if rtCfg.StrmOutputDir != defaultStrmRoot {
		t.Fatalf("开启状态下应保留 defaultStrmRoot 默认回退，期望=%q 实际=%q", defaultStrmRoot, rtCfg.StrmOutputDir)
	}
	found115 := false
	for _, m := range rtCfg.EffectiveMappings {
		if m.StorageSlug == "gdrive" && m.CloudDir == "/Aniup" {
			t.Fatalf("generate_strm=false 的目录规则不应被自动同步进 EffectiveMappings: %+v", m)
		}
		if m.StorageSlug == "u115" && m.CloudDir == "/media" {
			found115 = true
		}
	}
	if !found115 {
		t.Fatalf("默认未关闭 generate_strm 的 115 目录规则应保留在 EffectiveMappings 中，实际=%+v", rtCfg.EffectiveMappings)
	}

	// 2. 手动整理策略解析：命中 generate_strm=false 的规则返回 false，未命中或默认规则返回 true
	srv := NewServer(Dependencies{DB: database})
	if got := srv.resolveManualItemGenerateStrmForStorage(ctx, "/dl/gd-backup/Ep01.mkv", "local", domain.MediaTypeTV, "日番", "gdrive", "/Aniup"); got {
		t.Fatalf("命中 generate_strm=false 的 GD 规则应返回 false")
	}
	if got := srv.resolveManualItemGenerateStrmForStorage(ctx, "/dl/115-watch/Ep01.mkv", "local", domain.MediaTypeTV, "日番", "u115", "/media"); !got {
		t.Fatalf("未设置 generate_strm 的 115 规则默认应返回 true")
	}
	if got := srv.resolveManualItemGenerateStrmForStorage(ctx, "/dl/other/Ep01.mkv", "local", domain.MediaTypeMovie, "", "gdrive", "/Other"); !got {
		t.Fatalf("未命中任何规则时默认应返回 true")
	}

	// 3. 全局 CloudSuiteEnabled=false 时：
	//    - resolveManualItemGenerateStrmForStorage 对所有规则与未命中路径均返回 false；
	//    - LoadStrmRuntimeConfig 不再自动派生云盘目录映射或 default-media 兜底映射；
	if err := database.SetConfig(ctx, CloudSuiteEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	if got := srv.resolveManualItemGenerateStrmForStorage(ctx, "/dl/115-watch/Ep01.mkv", "local", domain.MediaTypeTV, "日番", "u115", "/media"); got {
		t.Fatalf("CloudSuiteEnabled=false 时 115 规则也应返回 false")
	}
	if got := srv.resolveManualItemGenerateStrmForStorage(ctx, "/dl/other/Ep01.mkv", "local", domain.MediaTypeMovie, "", "gdrive", "/Other"); got {
		t.Fatalf("CloudSuiteEnabled=false 时未命中规则也应返回 false")
	}
	rtCfgOff := LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, "http://127.0.0.1:3801/redirect")
	if len(rtCfgOff.EffectiveMappings) != 0 {
		t.Fatalf("CloudSuiteEnabled=false 且无自定义映射时不应自动合成同步目录，实际=%+v", rtCfgOff.EffectiveMappings)
	}
	if rtCfgOff.StrmOutputDir != defaultStrmRoot {
		t.Fatalf("CloudSuiteEnabled=false 仍应保留 defaultStrmRoot 回退字段语义，期望=%q 实际=%q", defaultStrmRoot, rtCfgOff.StrmOutputDir)
	}
}

func TestHistoryTransferList_DerivesGenerateStrmWithoutSchemaChange(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "hist.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "GD 冷备番剧",
			"storage":         "local",
			"download_path":   "/dl/gd-backup",
			"library_storage": "gdrive",
			"library_path":    "/Aniup",
			"media_type":      "电视剧",
			"generate_strm":   false,
		},
		{
			"name":            "本地电影",
			"storage":         "local",
			"download_path":   "/dl/local-movies",
			"library_storage": "local",
			"library_path":    "/media/movies",
			"media_type":      "电影",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 插入三条历史记录：
	// 1. GD 冷备（目录 generate_strm=false，无 strm_path）
	// 2. 本地电影（默认目录规则，无 strm_path）
	// 3. 115 观影（已有 strm_record）
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"/dl/gd-backup/Show.S01E01.mkv", "local", "/Aniup/Show (2026)/Season 1/Show S01E01.mkv", "gdrive",
		"upload_gdrive", "电视剧", "GD冷备测试", true, "2026-12-30 10:00:00",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"/dl/local-movies/Demo.2026.mkv", "local", "/media/movies/Demo (2026)/Demo (2026).mkv", "local",
		"move", "电影", "本地普通入库测试", true, "2026-12-30 10:01:00",
	); err != nil {
		t.Fatal(err)
	}
	resWithStrm, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"/dl/115/Frieren.S01E01.mkv", "local", "/media/Anime/Frieren/S01E01.mkv", "u115",
		"rapid_115", "电视剧", "带STRM测试", true, "2026-12-30 10:02:00",
	)
	if err != nil {
		t.Fatal(err)
	}
	idWithStrm, err := resWithStrm.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		TransferID:    &idWithStrm,
		StrmPath:      filepath.Join(tmpDir, "strm", "Frieren", "S01E01.strm"),
		MediaRelPath:  "Anime/Frieren/S01E01.mkv",
		StorageSlug:   "u115",
		CloudPath:     "/media/Anime/Frieren/S01E01.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{DB: database})

	fetchItems := func() map[string]struct {
		GenerateStrm *bool  `json:"generate_strm"`
		StrmPath     string `json:"strm_path"`
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/history/transfer?page=1&count=20", nil)
		rec := httptest.NewRecorder()
		srv.handleHistoryTransferList(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				List []struct {
					Title        string `json:"title"`
					GenerateStrm *bool  `json:"generate_strm"`
					StrmPath     string `json:"strm_path"`
				} `json:"list"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		out := make(map[string]struct {
			GenerateStrm *bool  `json:"generate_strm"`
			StrmPath     string `json:"strm_path"`
		}, len(resp.Data.List))
		for _, it := range resp.Data.List {
			out[it.Title] = struct {
				GenerateStrm *bool  `json:"generate_strm"`
				StrmPath     string `json:"strm_path"`
			}{GenerateStrm: it.GenerateStrm, StrmPath: it.StrmPath}
		}
		return out
	}

	// 全局开启时：GD 冷备推导为 false，本地普通入库与带 STRM 记录均为 true
	onMap := fetchItems()
	if onMap["GD冷备测试"].GenerateStrm == nil || *onMap["GD冷备测试"].GenerateStrm {
		t.Fatalf("目录级 generate_strm=false 且无 strm_path 时应推导 generate_strm=false，实际=%+v", onMap["GD冷备测试"])
	}
	if onMap["本地普通入库测试"].GenerateStrm == nil || !*onMap["本地普通入库测试"].GenerateStrm {
		t.Fatalf("本地普通入库默认应推导 generate_strm=true，实际=%+v", onMap["本地普通入库测试"])
	}
	if onMap["带STRM测试"].GenerateStrm == nil || !*onMap["带STRM测试"].GenerateStrm || onMap["带STRM测试"].StrmPath == "" {
		t.Fatalf("已有 strm_path 的记录应推导 generate_strm=true，实际=%+v", onMap["带STRM测试"])
	}

	// 全局关闭时：所有条目 generate_strm 推导均为 false，且存量 strm_record 未被删除
	if err := database.SetConfig(ctx, CloudSuiteEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	offMap := fetchItems()
	for title, item := range offMap {
		if item.GenerateStrm == nil || *item.GenerateStrm {
			t.Fatalf("CloudSuiteEnabled=false 时 %q 应推导 generate_strm=false，实际=%+v", title, item)
		}
	}
	if offMap["带STRM测试"].StrmPath == "" {
		t.Fatalf("关闭开关不得删除存量 strm_record")
	}
}
