package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestWordsSyncSources_URLChangeResetsCachedWordsAndCooldown(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "words_sync_reset.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer database.Close()

	recentSync := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)
	seed := []metainfo.WordsSyncSource{
		{
			ID:           "src-1",
			Name:         "RemotePack",
			URL:          "https://old.example.invalid/words-v1.txt",
			Enabled:      true,
			IntervalDays: 7,
			LastSyncAt:   recentSync,
			Tables:       []string{"identifiers"},
			Words:        []string{"OldWordA => NewWordA", "OLD_RULE => 1080p"},
		},
	}
	if err := database.SetConfig(ctx, "WordsSyncSources", seed); err != nil {
		t.Fatalf("seed WordsSyncSources: %v", err)
	}

	t.Run("URLChangedWithoutCachedFieldsClearsWordsAndCooldown", func(t *testing.T) {
		incoming := []map[string]any{
			{
				"id":            "src-1",
				"name":          "RemotePack",
				"url":           "https://new.example.invalid/words-v2.txt",
				"enabled":       true,
				"interval_days": 7,
				"tables":        []string{"identifiers"},
			},
		}
		merged := mergePreservedWordsSyncSources(ctx, database, incoming)
		if err := database.SetConfig(ctx, "WordsSyncSources", merged); err != nil {
			t.Fatalf("save merged: %v", err)
		}
		opts := LoadNeoLexOptions(ctx, database)
		if len(opts.WordsSyncSources) != 1 {
			t.Fatalf("expected 1 sync source, got %d", len(opts.WordsSyncSources))
		}
		got := opts.WordsSyncSources[0]
		if got.URL != "https://new.example.invalid/words-v2.txt" {
			t.Fatalf("unexpected url: %q", got.URL)
		}
		if len(got.Words) != 0 {
			t.Fatalf("修改 URL 后必须清空旧词条，实际 words=%v", got.Words)
		}
		if got.LastSyncAt != "" {
			t.Fatalf("修改 URL 后必须清空旧 last_sync_at 冷却期，实际 last_sync_at=%q", got.LastSyncAt)
		}
	})

	// 恢复基线种子以测其余场景
	if err := database.SetConfig(ctx, "WordsSyncSources", seed); err != nil {
		t.Fatalf("reseed WordsSyncSources: %v", err)
	}

	t.Run("URLChangedWithStaleClientPayloadAlsoClearsWordsAndCooldown", func(t *testing.T) {
		incoming := []map[string]any{
			{
				"id":            "src-1",
				"url":           "https://old.example.invalid/Words-V1.txt", // 路径大小写不同，属于不同资源
				"enabled":       true,
				"interval_days": 7,
				"words":         []string{"OldWordA => NewWordA"},
				"last_sync_at":  recentSync,
			},
		}
		merged := mergePreservedWordsSyncSources(ctx, database, incoming)
		if err := database.SetConfig(ctx, "WordsSyncSources", merged); err != nil {
			t.Fatalf("save merged: %v", err)
		}
		opts := LoadNeoLexOptions(ctx, database)
		got := opts.WordsSyncSources[0]
		if len(got.Words) != 0 || got.LastSyncAt != "" {
			t.Fatalf("客户端带回旧缓存但 URL 已变更时仍须清空 words 与 last_sync_at，实际=%+v", got)
		}
		if got.Name != "RemotePack" {
			t.Fatalf("缺失 name 时应保留旧名称 RemotePack，实际=%q", got.Name)
		}
	})

	if err := database.SetConfig(ctx, "WordsSyncSources", seed); err != nil {
		t.Fatalf("reseed WordsSyncSources: %v", err)
	}

	t.Run("NormalizedEquivalentURLPreservesWordsAndCooldown", func(t *testing.T) {
		incoming := []map[string]any{
			{
				"id":            "src-1",
				"name":          "RemotePack",
				"url":           "  HTTPS://OLD.EXAMPLE.INVALID:443/words-v1.txt  ",
				"enabled":       true,
				"interval_days": 3,
				"tables":        []string{"identifiers"},
			},
		}
		merged := mergePreservedWordsSyncSources(ctx, database, incoming)
		if err := database.SetConfig(ctx, "WordsSyncSources", merged); err != nil {
			t.Fatalf("save merged: %v", err)
		}
		opts := LoadNeoLexOptions(ctx, database)
		got := opts.WordsSyncSources[0]
		if len(got.Words) != 2 || got.LastSyncAt != recentSync {
			t.Fatalf("规范化等价 URL（仅 scheme/host 大小写与默认端口差异）应保留旧 words 与 last_sync_at，实际=%+v", got)
		}
	})
}
