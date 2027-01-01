package api

import (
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
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestTransferNamePreview_ExpandDirSamplesFirstFeatureVideo(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	containerDir := filepath.Join(tmpDir, "Link", "Tv", "国产剧")
	showDir := filepath.Join(containerDir, "淬火年代 (2025)", "Season 1")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 故意先放一个字典序靠前的 Sample 噪音文件，验证展开抽样跳过噪音命中正片
	sampleNoise := filepath.Join(containerDir, "00_Sample.mkv")
	if err := os.WriteFile(sampleNoise, []byte("noise"), 0o600); err != nil {
		t.Fatal(err)
	}
	realEp := filepath.Join(showDir, "淬火年代 - S01E17 - 2160p - WEB-DL - H265 - AAC - ADWeb.mkv")
	if err := os.WriteFile(realEp, []byte("real-video"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":                    "电影库",
			"storage":                 "local",
			"download_path":           filepath.Join(tmpDir, "Link", "Movies"),
			"library_storage":         "local",
			"library_path":            filepath.Join(tmpDir, "Lib", "Movies"),
			"media_type":              "电影",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		{
			"name":                    "剧集115",
			"storage":                 "local",
			"download_path":           containerDir,
			"library_storage":         "u115",
			"library_path":            "/Link/NeoMedia",
			"media_type":              "电视剧",
			"library_type_folder":     true,
			"library_category_folder": true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{
		DB:         database,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
	})

	// 1. 手动整理大文件夹预览（expand_dir=true）：应自动抽样首个正片视频而非把「国产剧」误判成电影
	q := url.Values{}
	q.Set("filename", containerDir)
	q.Set("src_storage", "local")
	q.Set("target_storage", "u115")
	q.Set("dest_root", "/Link/NeoMedia")
	q.Set("is_dir", "true")
	q.Set("expand_dir", "true")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	srv.handleTransferNamePreview(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Name                  string `json:"name"`
			IsDir                 bool   `json:"is_dir"`
			ExpandedFromDir       bool   `json:"expanded_from_dir"`
			SampleSource          string `json:"sample_source"`
			LibraryTypeFolder     bool   `json:"library_type_folder"`
			LibraryCategoryFolder bool   `json:"library_category_folder"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Success || !resp.Data.ExpandedFromDir || resp.Data.IsDir {
		t.Fatalf("期望 expand_dir=true 展开抽样正片，实际=%+v", resp.Data)
	}
	if resp.Data.SampleSource != realEp {
		t.Fatalf("期望跳过 Sample 命中正片 %q，实际=%q", realEp, resp.Data.SampleSource)
	}
	if !resp.Data.LibraryTypeFolder {
		t.Fatalf("展开正片后应按剧集目录规则回填 library_type_folder=true，实际=%+v", resp.Data)
	}
	if !strings.Contains(resp.Data.Name, "电视剧/") || !strings.Contains(resp.Data.Name, "Season 01/") {
		t.Fatalf("展开正片后的预览路径应包含类型前缀与季目录，实际=%q", resp.Data.Name)
	}

	// 2. 对照：原地重命名文件夹（不传 expand_dir，仅 is_dir=true）仍保持纯目录名首段语义
	q2 := url.Values{}
	q2.Set("filename", filepath.Join(containerDir, "淬火年代 (2025)"))
	q2.Set("src_storage", "local")
	q2.Set("is_dir", "true")
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q2.Encode(), nil)
	rec2 := httptest.NewRecorder()
	srv.handleTransferNamePreview(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unexpected status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 struct {
		Success bool `json:"success"`
		Data    struct {
			Name            string `json:"name"`
			IsDir           bool   `json:"is_dir"`
			ExpandedFromDir bool   `json:"expanded_from_dir"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.Success || !resp2.Data.IsDir || resp2.Data.ExpandedFromDir || strings.Contains(resp2.Data.Name, "/") {
		t.Fatalf("原地重命名文件夹预览必须保持单段目录名语义，实际=%+v", resp2.Data)
	}
}
