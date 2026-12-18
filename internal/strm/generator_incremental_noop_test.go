package strm

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type noopTrackStore struct {
	*MemoryStore
	mu              sync.Mutex
	strmBatchCalls  int
	strmBatchItems  int
	miBatchCalls    int
	miBatchItems    int
	lastStrmBatch   []*domain.StrmRecord
}

func newNoopTrackStore() *noopTrackStore {
	return &noopTrackStore{MemoryStore: NewMemoryStore()}
}

func (s *noopTrackStore) LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error) {
	s.MemoryStore.mu.RLock()
	defer s.MemoryStore.mu.RUnlock()
	out := make([]domain.StrmRecord, 0, len(s.MemoryStore.byStrmPath))
	for _, rec := range s.MemoryStore.byStrmPath {
		if rec != nil {
			cp := *rec
			out = append(out, cp)
		}
	}
	return out, nil
}

func (s *noopTrackStore) UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error {
	s.mu.Lock()
	s.strmBatchCalls++
	s.strmBatchItems += len(recs)
	s.lastStrmBatch = append([]*domain.StrmRecord(nil), recs...)
	s.mu.Unlock()
	for _, r := range recs {
		if err := s.MemoryStore.UpsertStrmRecord(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (s *noopTrackStore) EnsurePendingStrmMediaInfoBatch(ctx context.Context, items []*domain.StrmMediaInfo) error {
	s.mu.Lock()
	s.miBatchCalls++
	s.miBatchItems += len(items)
	s.mu.Unlock()
	for _, it := range items {
		existing, _ := s.MemoryStore.GetStrmMediaInfo(ctx, it.StorageSlug, it.MediaKey)
		if existing != nil && existing.ProbeStatus == "ready" {
			continue
		}
		if err := s.MemoryStore.UpsertStrmMediaInfo(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

func (s *noopTrackStore) resetCounters() {
	s.mu.Lock()
	s.strmBatchCalls = 0
	s.strmBatchItems = 0
	s.miBatchCalls = 0
	s.miBatchItems = 0
	s.lastStrmBatch = nil
	s.mu.Unlock()
}

func TestGeneratorIncrementalNoopSkipsUnchangedWritesAndKeepsRepair(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"

	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmp, "local"),
		CloudRoot: cloudRoot,
		StrmRoot:  strmRoot,
	}
	store := newNoopTrackStore()
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:8080/redirect",
		Store:           store,
	})

	entries := make([]CloudEntry, 0, 500)
	for i := 1; i <= 500; i++ {
		name := fmt.Sprintf("movie_%03d.mkv", i)
		entries = append(entries, CloudEntry{
			FileID:   fmt.Sprintf("fid_%03d", i),
			PickCode: fmt.Sprintf("pc_%03d", i),
			Name:     name,
			Path:     fmt.Sprintf("%s/%s", cloudRoot, name),
			Size:     int64(1024 * 1024 * i),
			SHA1:     fmt.Sprintf("sha1_%03d", i),
		})
	}

	lister := func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
		out := make([]CloudEntry, len(entries))
		copy(out, entries)
		return out, nil
	}

	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	req := GenerateRequest{
		Mode: GenerateModeIncremental,
		Mappings: []SyncMapping{{
			ID:          "m1",
			StorageSlug: "u115",
			CloudDir:    cloudRoot,
			StrmDir:     strmRoot,
			Enabled:     true,
		}},
	}

	// 第 1 轮：新建 500 个 .strm 并批量写入 500 条索引
	st1, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 1 轮扫描失败: %v", err)
	}
	if st1.Created != 500 || st1.Unchanged != 0 {
		t.Fatalf("第 1 轮计数异常: %+v", st1)
	}
	if store.strmBatchItems != 500 {
		t.Fatalf("第 1 轮期望批量提交 500 条 strm_record，实际=%d", store.strmBatchItems)
	}

	// 第 2 轮：500 个文件全部 unchanged，生成器应跳过向 UpsertStrmRecordsBatch 提交未变化项
	store.resetCounters()
	st2, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 2 轮扫描失败: %v", err)
	}
	if st2.Unchanged != 500 || st2.Created != 0 || st2.Updated != 0 {
		t.Fatalf("第 2 轮计数异常: %+v", st2)
	}
	if store.strmBatchCalls != 0 || store.strmBatchItems != 0 {
		t.Fatalf("第 2 轮 unchanged 不应提交 strm_record 写库: calls=%d items=%d", store.strmBatchCalls, store.strmBatchItems)
	}

	// 边界修复 1：删除 2 条索引行后重跑，仅补回缺失的 2 条
	target1 := filepath.Join(strmRoot, "movie_001.strm")
	target2 := filepath.Join(strmRoot, "movie_500.strm")
	_ = store.DeleteStrmByPath(ctx, target1)
	_ = store.DeleteStrmByPath(ctx, target2)

	store.resetCounters()
	st3, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 3 轮补写失败: %v", err)
	}
	if st3.Unchanged != 500 {
		t.Fatalf("第 3 轮物理 .strm 未变应计为 unchanged=500，实际=%+v", st3)
	}
	if store.strmBatchItems != 2 {
		t.Fatalf("第 3 轮期望仅补写缺失的 2 条索引，实际=%d", store.strmBatchItems)
	}
	if r1, _ := store.GetStrmByPath(ctx, target1); r1 == nil {
		t.Fatalf("movie_001.strm 索引未自动补回")
	}

	// 边界修复 2：某文件业务字段（Size）发生漂移但 .strm URL 未变，应触发该条索引更新
	entries[9].Size = 999999999
	store.resetCounters()
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatalf("第 4 轮漂移修复失败: %v", err)
	}
	if store.strmBatchItems != 1 {
		t.Fatalf("第 4 轮期望仅更新漂移的 1 条索引，实际=%d", store.strmBatchItems)
	}
	r10, _ := store.GetStrmByPath(ctx, filepath.Join(strmRoot, "movie_010.strm"))
	if r10 == nil || r10.FileSize != 999999999 {
		t.Fatalf("movie_010.strm FileSize 未更新: %+v", r10)
	}
}
