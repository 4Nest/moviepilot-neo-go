package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestApplyFolderPrefixesForRoot_DedupAndGuards(t *testing.T) {
	// 1. library_path="/media/Tv" + 分类 "Tv/日韩剧" -> 去重 Tv
	got1 := applyFolderPrefixesForRoot("/media/Tv", "Goblin (2016)/Season 01/Goblin - S01E01.mkv", domain.MediaTypeTV, "Tv/日韩剧", false, true)
	if got1 != "日韩剧/Goblin (2016)/Season 01/Goblin - S01E01.mkv" {
		t.Fatalf("got=%q", got1)
	}
	// 2. 大小写不敏感
	got2 := applyFolderPrefixesForRoot("/media/tv", "Goblin (2016)/Season 01/Goblin - S01E01.mkv", domain.MediaTypeTV, "TV/日韩剧", false, true)
	if got2 != "日韩剧/Goblin (2016)/Season 01/Goblin - S01E01.mkv" {
		t.Fatalf("got=%q", got2)
	}
	// 3. 模板首段 Tv/ 与 library_path="/media/Tv" 重叠
	got3 := applyFolderPrefixesForRoot("/media/Tv", "Tv/Goblin (2016)/Season 01/Goblin - S01E01.mkv", domain.MediaTypeTV, "", false, false)
	if got3 != "Goblin (2016)/Season 01/Goblin - S01E01.mkv" {
		t.Fatalf("got=%q", got3)
	}
	// 4. 默认行为不变：/media/Tv + 电视剧 + 日韩剧
	got4 := applyFolderPrefixesForRoot("/media/Tv", "Goblin (2016)/Season 01/Goblin - S01E01.mkv", domain.MediaTypeTV, "日韩剧", true, true)
	if got4 != "电视剧/日韩剧/Goblin (2016)/Season 01/Goblin - S01E01.mkv" {
		t.Fatalf("got=%q", got4)
	}
	// 5. 防误伤负例：/media/Movies + 单层 Movies/Movies.mkv 绝不剥离
	got5 := applyFolderPrefixesForRoot("/media/Movies", "Movies/Movies.mkv", domain.MediaTypeMovie, "", false, false)
	if got5 != "Movies/Movies.mkv" {
		t.Fatalf("单层同名电影目录不应被剥离，got=%q", got5)
	}
}

func TestTransferPreviewAndManualDryRun_RootOverlapDedupConsistent(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlDir := filepath.Join(tmpDir, "downloads")
	tvLib := filepath.Join(tmpDir, "media", "Tv")
	movieLib := filepath.Join(tmpDir, "media", "Movies")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tvLib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(movieLib, 0o755); err != nil {
		t.Fatal(err)
	}
	srcTV := filepath.Join(dlDir, "Goblin.2016.S01E01.mkv")
	if err := os.WriteFile(srcTV, []byte("tv-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcMovie := filepath.Join(dlDir, "Movies.2024.mkv")
	if err := os.WriteFile(srcMovie, []byte("movie-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "api_dedup.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "剧集库",
			"storage":                 "local",
			"download_path":           dlDir,
			"media_type":              "电视剧",
			"library_storage":         "local",
			"library_path":            tvLib,
			"library_type_folder":     false,
			"library_category_folder": true,
		},
		map[string]any{
			"name":                    "电影库",
			"storage":                 "local",
			"download_path":           dlDir,
			"media_type":              "电影",
			"library_storage":         "local",
			"library_path":            movieLib,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML("tv:\n  Tv/日韩剧:\n    {}\n")
	if err != nil {
		t.Fatal(err)
	}
	recEngine := metainfo.NewEngine(metainfo.ParseOptions{})

	srv := NewServer(Dependencies{
		DB:              database,
		Recognizer:      recEngine,
		CategoryMatcher: catMatcher,
	})

	// 1. /api/v1/transfer/name 命名预览：library_path=.../media/Tv + 分类 Tv/日韩剧 -> 返回 日韩剧/...（无 Tv/Tv）
	q := url.Values{}
	q.Set("path", srcTV)
	q.Set("filetype", "电视剧")
	q.Set("dest_root", tvLib)
	nameReq := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q.Encode(), nil)
	nameRec := httptest.NewRecorder()
	srv.handleTransferNamePreview(nameRec, nameReq)
	if nameRec.Code != http.StatusOK {
		t.Fatalf("name preview code=%d body=%s", nameRec.Code, nameRec.Body.String())
	}
	var nameResp struct {
		Success bool `json:"success"`
		Data    struct {
			Name     string `json:"name"`
			DestRoot string `json:"dest_root"`
		} `json:"data"`
	}
	if err := json.Unmarshal(nameRec.Body.Bytes(), &nameResp); err != nil {
		t.Fatalf("unmarshal name preview failed: %v", err)
	}
	if !nameResp.Success || !strings.HasPrefix(nameResp.Data.Name, "日韩剧/") || strings.HasPrefix(nameResp.Data.Name, "Tv/") {
		t.Fatalf("命名预览应去重 Tv 首段，实际 name=%q dest_root=%q", nameResp.Data.Name, nameResp.Data.DestRoot)
	}

	// 2. /api/v1/transfer/manual dry_run=true 与 /api/v1/transfer/name 结果 100% 一致
	manualPayload, _ := json.Marshal(map[string]any{
		"src":            srcTV,
		"src_storage":    "local",
		"target_storage": "local",
		"dest_root":      tvLib,
		"media_type":     "电视剧",
		"dry_run":        true,
	})
	manReq := httptest.NewRequest(http.MethodPost, "/api/v1/transfer/manual", bytes.NewReader(manualPayload))
	manRec := httptest.NewRecorder()
	srv.handleManualTransfer(manRec, manReq)
	if manRec.Code != http.StatusOK {
		t.Fatalf("manual dry_run code=%d body=%s", manRec.Code, manRec.Body.String())
	}
	var manResp struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				TargetPath string `json:"target_path"`
				Target     string `json:"target"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(manRec.Body.Bytes(), &manResp); err != nil {
		t.Fatalf("unmarshal manual dry_run failed: %v", err)
	}
	if !manResp.Success || len(manResp.Data.Items) != 1 {
		t.Fatalf("manual dry_run unexpected resp: %s", manRec.Body.String())
	}
	if manResp.Data.Items[0].TargetPath != nameResp.Data.Name {
		t.Fatalf("手动整理 dry_run target_path(%q) 应与命名预览(%q) 100%% 一致", manResp.Data.Items[0].TargetPath, nameResp.Data.Name)
	}
	if strings.Contains(manResp.Data.Items[0].Target, "/Tv/Tv/") {
		t.Fatalf("手动整理 dry_run target 仍出现重复 /Tv/Tv/: %q", manResp.Data.Items[0].Target)
	}

	// 3. TV_RENAME_FORMAT 首段包含 Tv/ 且关闭分类目录 -> 命名预览与 manual dry_run 同步剥离首段 Tv/
	if err := database.SetConfig(ctx, "TV_RENAME_FORMAT", "Tv/{{title}} ({{year}})/Season {{season}}/{{title}} - {{season_episode}}{{fileExt}}"); err != nil {
		t.Fatal(err)
	}
	q2 := url.Values{}
	q2.Set("path", srcTV)
	q2.Set("filetype", "电视剧")
	q2.Set("dest_root", tvLib)
	q2.Set("library_category_folder", "false")
	nameReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q2.Encode(), nil)
	nameRec2 := httptest.NewRecorder()
	srv.handleTransferNamePreview(nameRec2, nameReq2)
	var nameResp2 struct {
		Success bool `json:"success"`
		Data    struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(nameRec2.Body.Bytes(), &nameResp2); err != nil {
		t.Fatal(err)
	}
	if !nameResp2.Success || strings.HasPrefix(nameResp2.Data.Name, "Tv/") {
		t.Fatalf("模板首段 Tv/ 在命名预览应被剥离，实际=%q", nameResp2.Data.Name)
	}

	// 4. 防误伤负例：library_path=.../media/Movies + 单层模板 Movies/Movies.mkv 绝不被剥离
	if err := database.SetConfig(ctx, "MOVIE_RENAME_FORMAT", "{{title}}/{{title}}{{fileExt}}"); err != nil {
		t.Fatal(err)
	}
	q3 := url.Values{}
	q3.Set("path", srcMovie)
	q3.Set("filetype", "电影")
	q3.Set("dest_root", movieLib)
	q3.Set("library_category_folder", "false")
	nameReq3 := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q3.Encode(), nil)
	nameRec3 := httptest.NewRecorder()
	srv.handleTransferNamePreview(nameRec3, nameReq3)
	var nameResp3 struct {
		Success bool `json:"success"`
		Data    struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(nameRec3.Body.Bytes(), &nameResp3); err != nil {
		t.Fatal(err)
	}
	if !nameResp3.Success || nameResp3.Data.Name != "Movies/Movies.mkv" {
		t.Fatalf("单层同名电影目录 Movies/Movies.mkv 绝不可被误剥离，实际=%q", nameResp3.Data.Name)
	}
}
