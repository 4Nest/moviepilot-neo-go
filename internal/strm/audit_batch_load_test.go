package strm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type syntheticBatchAuditStore struct {
	*MemoryStore
	cloudFiles map[string]string // "slug|id" or "slug|path" -> pickCode

	batchLookupCalls atomic.Int64
	singleGetCalls   atomic.Int64
}

func (s *syntheticBatchAuditStore) GetStrmByPath(ctx context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.singleGetCalls.Add(1)
	return s.MemoryStore.GetStrmByPath(ctx, strmPath)
}

func (s *syntheticBatchAuditStore) LookupStrmAuditBatch(_ context.Context, strmPaths []string) (map[string]domain.StrmAuditEntry, error) {
	s.batchLookupCalls.Add(1)
	s.MemoryStore.mu.RLock()
	defer s.MemoryStore.mu.RUnlock()
	out := make(map[string]domain.StrmAuditEntry, len(strmPaths))
	for _, p := range strmPaths {
		if r, ok := s.MemoryStore.byStrmPath[p]; ok && r != nil {
			out[p] = domain.StrmAuditEntry{
				StrmPath:     r.StrmPath,
				StorageSlug:  r.StorageSlug,
				RemoteFileID: r.RemoteFileID,
				PickCode:     r.PickCode,
				ShareCode:    r.ShareCode,
				CloudPath:    r.CloudPath,
			}
		}
	}
	return out, nil
}

func TestAuditBatchLoad_35kStrm100kCloudEmptyDirMemoryBudget(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/cloud"}

	store := &syntheticBatchAuditStore{
		MemoryStore: NewMemoryStore(),
		cloudFiles:  make(map[string]string, 100_000),
	}
	for i := 0; i < 35_000; i++ {
		rel := fmt.Sprintf("电影/外语电影/Movie_%05d/Movie_%05d.mkv", i, i)
		sp := filepath.Join(strmRoot, fmt.Sprintf("电影/外语电影/Movie_%05d/Movie_%05d.strm", i, i))
		rec := &domain.StrmRecord{
			ID:           int64(i + 1),
			StrmPath:     sp,
			MediaRelPath: rel,
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid-%06d", i),
			PickCode:     fmt.Sprintf("pc-%06d", i),
			CloudPath:    fmt.Sprintf("/cloud/movies/item_%05d.mkv", i),
		}
		store.byStrmPath[sp] = rec
	}
	for i := 0; i < 100_000; i++ {
		store.cloudFiles[fmt.Sprintf("u115|fid-%06d", i)] = fmt.Sprintf("pc-%06d", i)
	}

	var cloudBatchCalls atomic.Int64
	writer := NewWriter(WriterConfig{Projector: proj, Store: store})
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		cloudBatchCalls.Add(1)
		res := make([]CloudBatchCheckResult, len(entries))
		for i, e := range entries {
			if pc, ok := store.cloudFiles[e.StorageSlug+"|"+e.RemoteFileID]; ok {
				res[i] = CloudBatchCheckResult{Exists: true, NewPickCode: pc}
			}
		}
		return res, nil
	})

	// 预热一次后连续执行 3 轮，测量每轮 TotalAlloc 增量与 NumGC 增量
	if _, err := auditor.Run(ctx, true); err != nil {
		t.Fatal(err)
	}

	const maxAllocPerRound = 1 << 20 // 1 MiB（基线为 248 MiB）
	for round := 1; round <= 3; round++ {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rep, err := auditor.Run(ctx, true)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("round %d Run failed: %v", round, err)
		}
		if rep.TotalStrm != 0 {
			t.Fatalf("round %d expected TotalStrm=0, got %d", round, rep.TotalStrm)
		}
		allocDelta := after.TotalAlloc - before.TotalAlloc
		gcDelta := after.NumGC - before.NumGC
		t.Logf("round %d: TotalAlloc delta = %d bytes, NumGC delta = %d", round, allocDelta, gcDelta)
		if allocDelta > maxAllocPerRound {
			t.Fatalf("round %d TotalAlloc delta too high: %d bytes > %d", round, allocDelta, maxAllocPerRound)
		}
		if gcDelta > 1 {
			t.Fatalf("round %d NumGC delta too high: %d", round, gcDelta)
		}
	}
	if store.batchLookupCalls.Load() != 0 || store.singleGetCalls.Load() != 0 || cloudBatchCalls.Load() != 0 {
		t.Fatalf("empty dir should trigger 0 DB/cloud queries, got batch=%d single=%d cloud=%d",
			store.batchLookupCalls.Load(), store.singleGetCalls.Load(), cloudBatchCalls.Load())
	}
}

func TestAuditBatchLoad_MultiRootMultiCloudAndBatchQueryComplexity(t *testing.T) {
	ctx := context.Background()
	root1 := t.TempDir()
	root2 := t.TempDir()
	proj := domain.PathProjector{StrmRoot: root1, CloudRoot: "/cloud"}

	store := &syntheticBatchAuditStore{
		MemoryStore: NewMemoryStore(),
		cloudFiles:  make(map[string]string, 1500),
	}
	writer := NewWriter(WriterConfig{Projector: proj, Store: store})

	const totalFiles = 1250 // 跨 3 个 500 条批次
	for i := 0; i < totalFiles; i++ {
		slug := "u115"
		baseRoot := root1
		partDir := "电影/华语电影"
		if i%2 == 1 {
			slug = "u139"
			baseRoot = root2
			partDir = "电视剧/欧美剧"
		}
		relStr := fmt.Sprintf("%s/Show_%04d/Item_%04d.mkv", partDir, i, i)
		strmPath := filepath.Join(baseRoot, partDir, fmt.Sprintf("Show_%04d", i), fmt.Sprintf("Item_%04d.strm", i))
		if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(strmPath, []byte("https://example.com/redirect\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 特殊样本：
		// i == 10: 真孤儿（无 strm_record）
		// i == 20: 云端缺失（有 strm_record，无 cloudFiles）
		// i == 30: pick_code 漂移自愈（u115）
		if i == 10 {
			continue
		}
		fid := fmt.Sprintf("fid-%04d", i)
		pc := fmt.Sprintf("pc-%04d", i)
		if slug == "u139" {
			pc = ""
		}
		cloudPath := fmt.Sprintf("/cloud/%s/item_%04d.mkv", slug, i)
		_ = store.MemoryStore.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     strmPath,
			MediaRelPath: relStr,
			StorageSlug:  slug,
			RemoteFileID: fid,
			PickCode:     pc,
			CloudPath:    cloudPath,
			Source:       "organize",
		})
		if i == 20 {
			continue
		}
		if i == 30 {
			store.cloudFiles[slug+"|"+fid] = "pc-healed-30"
		} else {
			store.cloudFiles[slug+"|"+fid] = pc
		}
	}

	var cloudBatchCalls atomic.Int64
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.UpdateConfig(proj, []string{root2}, DefaultLibraryPartitions)
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		cloudBatchCalls.Add(1)
		res := make([]CloudBatchCheckResult, len(entries))
		for i, e := range entries {
			if pc, ok := store.cloudFiles[e.StorageSlug+"|"+e.RemoteFileID]; ok {
				res[i] = CloudBatchCheckResult{Exists: true, NewPickCode: pc}
			}
		}
		return res, nil
	})

	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run failed: %v", err)
	}
	if rep.TotalStrm != totalFiles {
		t.Fatalf("expected TotalStrm=%d, got %d", totalFiles, rep.TotalStrm)
	}
	if rep.TotalDead != 2 || rep.TotalClean != 2 || rep.TotalHealed != 1 {
		t.Fatalf("unexpected audit counts: dead=%d clean=%d healed=%d", rep.TotalDead, rep.TotalClean, rep.TotalHealed)
	}
	// 1250 个文件（root1 625 个分 2 批 + root2 625 个分 2 批 = 4 批），远小于 1250 次 N+1
	if got := store.batchLookupCalls.Load(); got > 4 {
		t.Fatalf("expected O(batches) <= 4 LookupStrmAuditBatch calls, got %d", got)
	}
	if got := cloudBatchCalls.Load(); got > 4 {
		t.Fatalf("expected O(batches) <= 4 cloudBatchCalls, got %d", got)
	}
	// singleGetCalls 仅用于 1 个真孤儿复核 + 1 个自愈读取完整记录（= 2 次）
	if got := store.singleGetCalls.Load(); got > 4 {
		t.Fatalf("expected minimal singleGetCalls (orphan recheck + heal), got %d", got)
	}
}
