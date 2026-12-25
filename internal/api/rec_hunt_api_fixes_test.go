package api

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestRecC05_And_RecC10_WordsSyncSourcesPreservesWordsAndMergesTables(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: t.TempDir() + "/test.db"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 预置已同步的远程词表（含 words 与 releaseGroups/customization 表）
	initial := []metainfo.WordsSyncSource{
		{
			ID:           "src-1",
			Name:         "RemotePack",
			URL:          "https://example.com/words.txt",
			Enabled:      true,
			IntervalDays: 3,
			LastSyncAt:   "2026-12-24T00:00:00Z",
			Tables:       []string{"identifiers", "releaseGroups", "customization"},
			Words:        []string{"CustomRemoteGrp", "CustomMarkerTag"},
		},
	}
	if err := database.SetConfig(ctx, "WordsSyncSources", initial); err != nil {
		t.Fatalf("seed WordsSyncSources: %v", err)
	}

	// REC-C05: 模拟旧版前端仅提交 4 个元数据字段（缺失 words），必须保留 DB 中已同步的 words
	editorPayload := []map[string]any{
		{
			"url":           "https://example.com/words.txt",
			"enabled":       true,
			"interval_days": 5,
			"tables":        []string{"identifiers", "releaseGroups", "customization"},
		},
	}
	merged := mergePreservedWordsSyncSources(ctx, database, editorPayload)
	if err := database.SetConfig(ctx, "WordsSyncSources", merged); err != nil {
		t.Fatalf("save merged WordsSyncSources: %v", err)
	}

	// REC-C10: LoadNeoLexOptions 必须将勾选了 releaseGroups/customization 的同步源词条合并进对应选项
	opts := LoadNeoLexOptions(ctx, database)
	if len(opts.WordsSyncSources) != 1 || len(opts.WordsSyncSources[0].Words) != 2 {
		t.Fatalf("expected preserved 2 synced words after editor save, got %+v", opts.WordsSyncSources)
	}
	if opts.WordsSyncSources[0].IntervalDays != 5 {
		t.Fatalf("expected interval_days=5 preserved, got %d", opts.WordsSyncSources[0].IntervalDays)
	}
	hasGroup := false
	for _, g := range opts.CustomReleaseGroups {
		if g == "CustomRemoteGrp" {
			hasGroup = true
		}
	}
	hasMarker := false
	for _, m := range opts.CustomizationMarkers {
		if m == "CustomMarkerTag" {
			hasMarker = true
		}
	}
	if !hasGroup || !hasMarker {
		t.Fatalf("expected releaseGroups and customization merged from WordsSyncSources: groups=%v markers=%v", opts.CustomReleaseGroups, opts.CustomizationMarkers)
	}
}
