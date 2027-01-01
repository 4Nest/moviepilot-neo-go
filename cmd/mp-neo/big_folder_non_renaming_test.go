package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBigFolder_NonRenamingPreservesSubdirsAndDedupsCategory(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	tvParsed := &domain.ParsedMedia{Title: "淬火年代", Year: "2025", Type: domain.MediaTypeTV}
	tvMedia := &domain.MediaInfo{Title: "淬火年代", Year: "2025", Type: domain.MediaTypeTV, Category: "国产剧"}

	srcFile := "/volume4/PT-4/Link/Tv/国产剧/淬火年代 (2025)/Season 1/淬火年代 - S01E17 - 2160p - WEB-DL - H265 - AAC - ADWeb.mkv"
	want := "电视剧/国产剧/淬火年代 (2025)/Season 1/淬火年代 - S01E17 - 2160p - WEB-DL - H265 - AAC - ADWeb.mkv"

	t.Run("local_monitor_renaming_false_under_category_root_preserves_show_and_season", func(t *testing.T) {
		pol := resolvedDirectoryPolicy{
			DestStorage:    "u115",
			DestRoot:       "/Link/NeoMedia",
			SourceRoot:     "/volume4/PT-4/Link/Tv/国产剧",
			Renaming:       false,
			HasFolderFlags: true,
			UseTypeFolder:  true,
			UseCatFolder:   true,
		}
		rel, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMedia, srcFile, pol)
		if err != nil {
			t.Fatalf("buildMediaRelPathForPolicyWithMeta failed: %v", err)
		}
		if rel.String() != want {
			t.Fatalf("renaming=false 必须保留剧名与季目录\ngot:  %q\nwant: %q", rel.String(), want)
		}
	})

	t.Run("local_monitor_renaming_false_under_parent_tv_root_dedups_category_segment", func(t *testing.T) {
		pol := resolvedDirectoryPolicy{
			DestStorage:    "u115",
			DestRoot:       "/Link/NeoMedia",
			SourceRoot:     "/volume4/PT-4/Link/Tv",
			Renaming:       false,
			HasFolderFlags: true,
			UseTypeFolder:  true,
			UseCatFolder:   true,
		}
		rel, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMedia, srcFile, pol)
		if err != nil {
			t.Fatalf("buildMediaRelPathForPolicyWithMeta failed: %v", err)
		}
		if rel.String() != want {
			t.Fatalf("上级大目录含国产剧段时应自动去重且保留剧名/季目录\ngot:  %q\nwant: %q", rel.String(), want)
		}
	})

	t.Run("local_monitor_renaming_false_flat_file_in_source_root_keeps_compat", func(t *testing.T) {
		pol := resolvedDirectoryPolicy{
			DestStorage:    "local",
			DestRoot:       "/media/Tv",
			SourceRoot:     "/downloads",
			Renaming:       false,
			HasFolderFlags: true,
			UseTypeFolder:  false,
			UseCatFolder:   true,
		}
		rel, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMedia, "/downloads/淬火年代 - S01E17.mkv", pol)
		if err != nil {
			t.Fatalf("buildMediaRelPathForPolicyWithMeta failed: %v", err)
		}
		if rel.String() != "国产剧/淬火年代 - S01E17.mkv" {
			t.Fatalf("源根平铺单文件应保持原行为，got=%q", rel.String())
		}
	})

	t.Run("u115_monitor_renaming_false_preserves_cloud_subdirs", func(t *testing.T) {
		mon := &u115DirectoryMonitor{
			deps: transferJobDeps{DB: database},
		}
		pol := resolvedDirectoryPolicy{
			DestStorage:    "u115",
			DestRoot:       "/Link/NeoMedia",
			SourceRoot:     "/待整理/国产剧",
			Renaming:       false,
			HasFolderFlags: true,
			UseTypeFolder:  true,
			UseCatFolder:   true,
		}
		cand := u115VideoCandidate{
			ScanRoot: "/待整理/国产剧",
			Path:     "/待整理/国产剧/淬火年代 (2025)/Season 1/淬火年代 - S01E17 - 2160p - WEB-DL - H265 - AAC - ADWeb.mkv",
			Name:     "淬火年代 - S01E17 - 2160p - WEB-DL - H265 - AAC - ADWeb.mkv",
		}
		rel, err := mon.buildTargetRelPath(ctx, tvParsed, tvMedia, cand, pol)
		if err != nil {
			t.Fatalf("u115 buildTargetRelPath failed: %v", err)
		}
		if rel.String() != want {
			t.Fatalf("115 目录监控 renaming=false 必须保留源云盘子目录\ngot:  %q\nwant: %q", rel.String(), want)
		}
	})
}
