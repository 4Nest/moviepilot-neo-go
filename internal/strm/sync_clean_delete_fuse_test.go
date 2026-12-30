package strm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSyncCleanDeleteFuseExcludesNonOwnedSiblingFromDenominator(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		Store:           store,
	})

	for i := 1; i <= 2; i++ {
		p := filepath.Join(strmRoot, fmt.Sprintf("orphan%d.strm", i))
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: p, StorageSlug: "u115", RemoteFileID: fmt.Sprintf("fid%d", i),
			PickCode: fmt.Sprintf("pc%d", i), MediaRelPath: fmt.Sprintf("orphan%d.mkv", i),
			CloudPath: fmt.Sprintf("/media/A/orphan%d.mkv", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 同一 strmRoot 下未被本轮扫描的兄弟映射遗留大量 .strm：不得计入本映射的归属分母。
	for i := 0; i < 100; i++ {
		p := filepath.Join(strmRoot, fmt.Sprintf("sibling%03d.strm", i))
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) {
		return nil, nil
	}, nil, nil, nil)

	m1 := SyncMapping{ID: "m1", StorageSlug: "u115", CloudDir: "/media/A", StrmDir: strmRoot, Enabled: true}
	m2 := SyncMapping{ID: "m2", StorageSlug: "u115", CloudDir: "/media/B", StrmDir: strmRoot, Enabled: true}
	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode:        GenerateModeSyncClean,
		Mappings:    []SyncMapping{m1},
		AllMappings: []SyncMapping{m1, m2},
		DeleteFuse:  StrmDeleteFuseConfig{Enabled: true, MaxCount: 1, MaxPercent: 5, Mode: "both"},
	})
	if err == nil {
		t.Fatal("删除熔断触发时 RunSync 应返回错误")
	}
	if !st.DeleteFuseTripped || st.CleanedOrphans != 0 {
		t.Fatalf("分母只应计本映射归属 .strm（2 条）并触发熔断，实际 st=%+v", st)
	}
	for i := 1; i <= 2; i++ {
		if _, err := os.Stat(filepath.Join(strmRoot, fmt.Sprintf("orphan%d.strm", i))); err != nil {
			t.Fatalf("熔断后孤儿文件应保留: %v", err)
		}
	}
}

func TestSyncCleanDeleteFuseAggregatesAcrossCleanDirs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	if err := os.MkdirAll(filepath.Join(strmRoot, "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(strmRoot, "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		Store:           store,
	})
	for i, sub := range []string{"A", "B"} {
		p := filepath.Join(strmRoot, sub, "orphan.strm")
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: p, StorageSlug: "u115", RemoteFileID: fmt.Sprintf("fidx%d", i),
			PickCode: fmt.Sprintf("pcx%d", i), MediaRelPath: fmt.Sprintf("%s/orphan.mkv", sub),
			CloudPath: fmt.Sprintf("/media/%s/orphan.mkv", sub),
		}); err != nil {
			t.Fatal(err)
		}
	}
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) {
		return nil, nil
	}, nil, nil, nil)
	m1 := SyncMapping{ID: "m1", StorageSlug: "u115", CloudDir: "/media/A", StrmDir: strmRoot, Enabled: true}
	m2 := SyncMapping{ID: "m2", StorageSlug: "u115", CloudDir: "/media/B", StrmDir: strmRoot, Enabled: true}
	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode:        GenerateModeSyncClean,
		Mappings:    []SyncMapping{m1, m2},
		AllMappings: []SyncMapping{m1, m2},
		DeleteFuse:  StrmDeleteFuseConfig{Enabled: true, MaxCount: 1, MaxPercent: 5, Mode: "both"},
	})
	if err == nil {
		t.Fatal("删除熔断触发时 RunSync 应返回错误")
	}
	// 单个 cleanDir 各 1 条候选（1/1 未超过 count 阈值），跨 cleanDirs 汇总为 2/2 才应触发熔断。
	if !st.DeleteFuseTripped || st.CleanedOrphans != 0 {
		t.Fatalf("跨 cleanDirs 汇总后应触发删除熔断，实际 st=%+v", st)
	}
	for _, sub := range []string{"A", "B"} {
		if _, err := os.Stat(filepath.Join(strmRoot, sub, "orphan.strm")); err != nil {
			t.Fatalf("熔断后 %s 孤儿文件应保留: %v", sub, err)
		}
	}
}
