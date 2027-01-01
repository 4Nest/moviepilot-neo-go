package api

import (
	"context"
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

	// 1. LoadStrmRuntimeConfig：generate_strm=false 的 GD 目录不得自动同步进 EffectiveMappings
	rtCfg := LoadStrmRuntimeConfig(ctx, database, "/media/strm", "http://127.0.0.1:3801/redirect")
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
}
