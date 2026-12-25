package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue342_ManualTransferDirRuleUnmatchedPenalty(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue342_manual.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	srv := &Server{deps: Dependencies{DB: database}}

	rules := []any{
		map[string]any{
			"name":            "动漫目录",
			"priority":        1,
			"download_path":   "/downloads/tv",
			"media_type":      "电视剧",
			"media_category":  "动漫",
			"library_storage": "local",
			"library_path":    "/media/anime",
			"monitor_type":    "downloader",
			"transfer_type":   "link",
		},
		map[string]any{
			"name":            "普通剧集通配目录",
			"priority":        2,
			"download_path":   "/downloads/tv",
			"media_type":      "电视剧",
			"media_category":  "",
			"library_storage": "local",
			"library_path":    "/media/tv",
			"monitor_type":    "downloader",
			"transfer_type":   "link",
		},
	}
	if err := database.SetConfig(ctx, "Directories", rules); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 1. 共享 download_path + mediaCategory == "" -> 命中通配规则 /media/tv
	if _, root, _, ok := srv.matchDirectoryRuleWithTransferTypeForManual(ctx, "/downloads/tv/Drama.S01E01.mkv", domain.MediaTypeTV, ""); !ok || root != "/media/tv" {
		t.Fatalf("手动整理共享源目录空分类应命中 /media/tv，实际 ok=%v root=%q", ok, root)
	}

	// 2. 未命中 download_path 落入 mediaFallback + mediaCategory == "" -> 命中通配规则 /media/tv
	if _, root, _, ok := srv.matchDirectoryRuleWithTransferTypeForManual(ctx, "/downloads/other/Drama.S01E01.mkv", domain.MediaTypeTV, ""); !ok || root != "/media/tv" {
		t.Fatalf("手动整理 mediaFallback 空分类应命中 /media/tv，实际 ok=%v root=%q", ok, root)
	}

	// 3. 精准命中动漫分类 -> 命中 /media/anime
	if _, root, _, ok := srv.matchDirectoryRuleWithTransferTypeForManual(ctx, "/downloads/tv/Anime.S01E01.mkv", domain.MediaTypeTV, "动漫"); !ok || root != "/media/anime" {
		t.Fatalf("手动整理精准动漫分类应命中 /media/anime，实际 ok=%v root=%q", ok, root)
	}

	// 4. 非空且不匹配分类 -> 命中通配规则 /media/tv
	if _, root, _, ok := srv.matchDirectoryRuleWithTransferTypeForManual(ctx, "/downloads/tv/Doc.S01E01.mkv", domain.MediaTypeTV, "纪录片"); !ok || root != "/media/tv" {
		t.Fatalf("手动整理非空不匹配分类应命中 /media/tv，实际 ok=%v root=%q", ok, root)
	}

	// 5. 无通配规则且 mediaCategory == "" -> 兼容兜底命中限定规则
	if err := database.SetConfig(ctx, "Directories", rules[:1]); err != nil {
		t.Fatalf("set single rule: %v", err)
	}
	if _, root, _, ok := srv.matchDirectoryRuleWithTransferTypeForManual(ctx, "/downloads/tv/Drama.S01E01.mkv", domain.MediaTypeTV, ""); !ok || root != "/media/anime" {
		t.Fatalf("手动整理无通配规则空分类应兜底命中 /media/anime，实际 ok=%v root=%q", ok, root)
	}
}
