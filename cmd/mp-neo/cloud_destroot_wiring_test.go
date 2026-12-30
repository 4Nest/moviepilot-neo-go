package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestResolveDirectoryRuleForAutoTransfer_CloudEmptyLibraryPathResolvesOrderIndependent(t *testing.T) {
	ctx := context.Background()

	orders := []struct {
		name     string
		mappings []any
	}{
		{
			name: "order_Movie_then_Tv",
			mappings: []any{
				map[string]any{"id": "gy-movie", "name": "电影库", "storage_slug": "guangya", "cloud_dir": "/media/Movie", "strm_dir": "/strm/Movie", "enabled": true},
				map[string]any{"id": "gy-tv", "name": "电视剧", "storage_slug": "guangya", "cloud_dir": "/media/Tv", "strm_dir": "/strm/Tv", "enabled": true},
			},
		},
		{
			name: "order_Tv_then_Movie",
			mappings: []any{
				map[string]any{"id": "gy-tv", "name": "电视剧", "storage_slug": "guangya", "cloud_dir": "/media/Tv", "strm_dir": "/strm/Tv", "enabled": true},
				map[string]any{"id": "gy-movie", "name": "电影库", "storage_slug": "guangya", "cloud_dir": "/media/Movie", "strm_dir": "/strm/Movie", "enabled": true},
			},
		},
	}

	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			database, err := db.Open(ctx, db.Config{
				Type:       "sqlite",
				SQLitePath: filepath.Join(t.TempDir(), "auto_cloud_destroot.db"),
				WALEnable:  true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()

			if err := database.SetConfig(ctx, api.U115StrmConfigKey, map[string]any{
				"strm_output_dir": "/strm",
				"custom_mappings": ord.mappings,
			}); err != nil {
				t.Fatal(err)
			}
			// 云盘目录规则的 library_path 留空，自动整理必须按媒体类型从 STRM 同步映射精确推导 DestRoot
			if err := database.SetConfig(ctx, "Directories", []any{
				map[string]any{
					"name":            "光鸭自动上传",
					"storage":         "local",
					"download_path":   "/downloads",
					"library_storage": "guangya",
					"library_path":    "",
					"monitor_type":    "all",
					"enabled":         true,
				},
			}); err != nil {
				t.Fatal(err)
			}

			tvPol := resolveDirectoryRuleForMediaSource(ctx, database, "/downloads/Goblin.S01E15.mkv", domain.MediaTypeTV, "日韩剧", "/local_fallback")
			if tvPol.DestStorage != "guangya" || tvPol.DestRoot != "/media/Tv" {
				t.Fatalf("自动整理剧集策略不符: dest_storage=%q dest_root=%q, want guangya /media/Tv", tvPol.DestStorage, tvPol.DestRoot)
			}

			moviePol := resolveDirectoryRuleForMediaSource(ctx, database, "/downloads/Eight.Immortals.2026.mkv", domain.MediaTypeMovie, "动画电影", "/local_fallback")
			if moviePol.DestStorage != "guangya" || moviePol.DestRoot != "/media/Movie" {
				t.Fatalf("自动整理电影策略不符: dest_storage=%q dest_root=%q, want guangya /media/Movie", moviePol.DestStorage, moviePol.DestRoot)
			}
		})
	}
}
