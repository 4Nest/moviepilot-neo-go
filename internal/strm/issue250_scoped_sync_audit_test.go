package strm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue250ScopedMemoryStore struct {
	*MemoryStore
	scopedPreloadCalls atomic.Int64
	lastPrefixes       []string
	scopedAuditCalls   atomic.Int64
	scopedAuditRows    atomic.Int64
}

func newIssue250ScopedMemoryStore() *issue250ScopedMemoryStore {
	return &issue250ScopedMemoryStore{MemoryStore: NewMemoryStore()}
}

func (s *issue250ScopedMemoryStore) UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error {
	for _, r := range recs {
		if err := s.MemoryStore.UpsertStrmRecord(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (s *issue250ScopedMemoryStore) LoadStrmRecordsByPathPrefixes(_ context.Context, pathPrefixes []string) (map[string]*domain.StrmRecord, error) {
	s.scopedPreloadCalls.Add(1)
	s.lastPrefixes = append([]string(nil), pathPrefixes...)
	s.MemoryStore.mu.RLock()
	defer s.MemoryStore.mu.RUnlock()
	out := make(map[string]*domain.StrmRecord)
	for p, r := range s.MemoryStore.byStrmPath {
		if r == nil {
			continue
		}
		cleanP := filepath.Clean(p)
		for _, prefix := range pathPrefixes {
			cp := filepath.Clean(prefix)
			if cleanP == cp || strings.HasPrefix(cleanP, cp+string(filepath.Separator)) {
				cpRec := *r
				out[cleanP] = &cpRec
				break
			}
		}
	}
	return out, nil
}

func (s *issue250ScopedMemoryStore) ListStrmAuditEntriesByPathPrefixAfter(_ context.Context, pathPrefix, afterStrmPath string, limit int) ([]domain.StrmAuditEntry, error) {
	s.scopedAuditCalls.Add(1)
	cp := filepath.Clean(pathPrefix)
	sep := string(filepath.Separator)
	s.MemoryStore.mu.RLock()
	var matched []domain.StrmAuditEntry
	for p, r := range s.MemoryStore.byStrmPath {
		if r == nil {
			continue
		}
		if !(p == cp || strings.HasPrefix(p, cp+sep)) {
			continue
		}
		if afterStrmPath != "" && p <= afterStrmPath {
			continue
		}
		matched = append(matched, domain.StrmAuditEntry{
			StrmPath:     r.StrmPath,
			StorageSlug:  r.StorageSlug,
			RemoteFileID: r.RemoteFileID,
			PickCode:     r.PickCode,
			ShareCode:    r.ShareCode,
			CloudPath:    r.CloudPath,
		})
	}
	s.MemoryStore.mu.RUnlock()
	sort.Slice(matched, func(i, j int) bool { return matched[i].StrmPath < matched[j].StrmPath })
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	s.scopedAuditRows.Add(int64(len(matched)))
	return matched, nil
}

func TestIssue250_GeneratorPreloadRootDedupeAndDisabledSkip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "lib")
	libChild := filepath.Join(libRoot, "movies")
	lib2Root := filepath.Join(tmp, "lib2")

	store := newIssue250ScopedMemoryStore()
	proj := domain.PathProjector{StrmRoot: libRoot, CloudRoot: "/u115"}
	writer := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://test.example/redirect",
		AllowedStrmRoots: []string{libRoot, lib2Root},
		Store:            store,
	})
	gen := NewGenerator(writer, store, func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
		return nil, nil
	}, nil, nil, nil)

	// 1. 全禁用或无效根目录（. / "/"）时跳过 DB 预加载
	_, err := gen.RunSync(ctx, GenerateRequest{
		Mode: GenerateModeIncremental,
		Mappings: []SyncMapping{
			{ID: "disabled", StorageSlug: "u115", CloudDir: "/u115/a", StrmDir: libRoot, Enabled: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.scopedPreloadCalls.Load() != 0 {
		t.Fatalf("全部映射禁用时应跳过 DB 预加载，实际调用=%d", store.scopedPreloadCalls.Load())
	}

	// 2. 验证 collectPreloadRoots：仅保留启用映射，去重且父目录覆盖子目录，严格目录边界区分 /lib 与 /lib2
	roots := gen.collectPreloadRoots([]SyncMapping{
		{ID: "child", StrmDir: libChild, Enabled: true},
		{ID: "parent", StrmDir: libRoot + string(filepath.Separator), Enabled: true},
		{ID: "sibling", StrmDir: lib2Root, Enabled: true},
		{ID: "disabled", StrmDir: filepath.Join(tmp, "disabled"), Enabled: false},
		{ID: "dot", StrmDir: ".", Enabled: true},
		{ID: "sysroot", StrmDir: "/", Enabled: true},
	})
	want := []string{libRoot, lib2Root}
	slices.Sort(want)
	gotSorted := append([]string(nil), roots...)
	slices.Sort(gotSorted)
	if !slices.Equal(gotSorted, want) {
		t.Fatalf("collectPreloadRoots 异常: got=%v want=%v", roots, want)
	}
}

func TestIssue250_AuditScopedNestedUnhealthyChildFailClosedAndCrossRootDupKey(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	parentRoot := filepath.Join(tmp, "library")
	unhealthyChild := filepath.Join(parentRoot, "broken-sub")
	healthyPeer := filepath.Join(tmp, "library-peer")

	// 1. parentRoot 健康（有活文件）；unhealthyChild 存在但为空目录（Fail-Closed）；healthyPeer 健康
	liveInParent := filepath.Join(parentRoot, "电影", "华语电影", "LiveParent.strm")
	if err := os.MkdirAll(filepath.Dir(liveInParent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveInParent, []byte("http://test.example/redirect/p/pc1/LiveParent.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unhealthyChild, 0o755); err != nil {
		t.Fatal(err)
	}
	liveInPeer := filepath.Join(healthyPeer, "电影", "外语电影", "LivePeerDup.strm")
	if err := os.MkdirAll(filepath.Dir(liveInPeer), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveInPeer, []byte("http://test.example/redirect/p/pc1/LivePeerDup.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	zombieInParent := filepath.Join(parentRoot, "电影", "华语电影", "ZombieParent.strm")
	protectedInBadChild := filepath.Join(unhealthyChild, "电影", "华语电影", "ProtectedChild.strm")
	outsideStrm := filepath.Join(tmp, "outside", "u139", "KeepOutside.strm")

	store := newIssue250ScopedMemoryStore()
	for idx, rec := range []*domain.StrmRecord{
		{
			StrmPath: liveInParent, MediaRelPath: "电影/华语电影/LiveParent.mkv",
			StorageSlug: "u115", RemoteFileID: "fid-shared", PickCode: "pc1", CloudPath: "/u115/LiveParent.mkv",
		},
		{
			StrmPath: zombieInParent, MediaRelPath: "电影/华语电影/ZombieParent.mkv",
			StorageSlug: "u115", RemoteFileID: "fid-zombie", PickCode: "pc-z", CloudPath: "/u115/ZombieParent.mkv",
		},
		{
			StrmPath: protectedInBadChild, MediaRelPath: "电影/华语电影/ProtectedChild.mkv",
			StorageSlug: "u115", RemoteFileID: "fid-bad-child", PickCode: "pc-bc", CloudPath: "/u115/ProtectedChild.mkv",
		},
		{
			StrmPath: liveInPeer, MediaRelPath: "电影/外语电影/LivePeerDup.mkv",
			StorageSlug: "u115", RemoteFileID: "fid-shared", PickCode: "pc1", CloudPath: "/u115/OldPeer.mkv",
		},
		{
			StrmPath: outsideStrm, MediaRelPath: "Outside.mkv",
			StorageSlug: "u139", RemoteFileID: "fid-outside", CloudPath: "/u139/Outside.mkv",
		},
	} {
		rec.ID = int64(idx + 1)
		store.MemoryStore.byStrmPath[rec.StrmPath] = rec
	}

	// 将 unhealthyChild 设为 mainRoot，parentRoot 与 healthyPeer 设为 extraRoots，使 scanRoots 同时保留子根与父根
	proj := domain.PathProjector{StrmRoot: unhealthyChild, CloudRoot: "/u115"}
	writer := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://test.example/redirect",
		AllowedStrmRoots: []string{parentRoot, healthyPeer},
		Store:            store,
	})
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.UpdateConfig(proj, []string{parentRoot, healthyPeer}, DefaultLibraryPartitions)
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		res := make([]CloudBatchCheckResult, len(entries))
		for i, e := range entries {
			if e.StrmPath == liveInPeer {
				// 模拟旧路径在云端不存在，仅 liveInParent 为权威活记录
				res[i] = CloudBatchCheckResult{Exists: false}
			} else {
				res[i] = CloudBatchCheckResult{Exists: true, NewPickCode: e.PickCode}
			}
		}
		return res, nil
	})

	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run 失败: %v", err)
	}
	// 应检出并清理：1) zombieInParent (disk_missing) 2) liveInPeer (跨健康根 duplicate_remote_file_id)
	if rep.TotalDead != 2 || rep.TotalClean != 2 {
		t.Fatalf("期望清理 1 僵尸 + 1 跨根重复旧路径，实际=%+v", rep)
	}
	if rec, _ := store.GetStrmByPath(ctx, zombieInParent); rec != nil {
		t.Fatalf("健康父根僵尸行应被清理: %+v", rec)
	}
	if rec, _ := store.GetStrmByPath(ctx, liveInPeer); rec != nil {
		t.Fatalf("跨健康根重复旧路径应被清理: %+v", rec)
	}
	if rec, _ := store.GetStrmByPath(ctx, protectedInBadChild); rec == nil {
		t.Fatalf("嵌套异常子根下记录必须受 resolveRootRel 最长根匹配 Fail-Closed 保护，不得误删")
	}
	if rec, _ := store.GetStrmByPath(ctx, outsideStrm); rec == nil {
		t.Fatalf("作用域外记录绝不可被触碰")
	}
	if store.scopedAuditCalls.Load() != 2 {
		t.Fatalf("仅应针对 2 个健康根各发 1 次游标查询，实际 calls=%d", store.scopedAuditCalls.Load())
	}
}

func BenchmarkIssue250_MemoryScopedVsFull_100kOutside(b *testing.B) {
	ctx := context.Background()
	for _, outside := range []int{0, 35_000, 100_000} {
		b.Run(fmt.Sprintf("outside=%d", outside), func(b *testing.B) {
			tmp := b.TempDir()
			strmRoot := filepath.Join(tmp, "library", "u115")
			cloudRoot := "/u115/Movies"
			proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: cloudRoot}
			store := newIssue250ScopedMemoryStore()
			writer := NewWriter(WriterConfig{
				Projector:       proj,
				RedirectBaseURL: "http://test.example/redirect",
				Store:           store,
			})
			lister := func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
				return []CloudEntry{{
					FileID:   "fid-1",
					PickCode: "pc-1",
					Name:     "Demo.mkv",
					Path:     cloudRoot + "/Demo.mkv",
					Size:     4096,
					SHA1:     "sha1-1",
				}}, nil
			}
			gen := NewGenerator(writer, store, lister, nil, nil, nil)
			req := GenerateRequest{
				Mode: GenerateModeIncremental,
				Mappings: []SyncMapping{{
					ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true,
				}},
			}
			if st, err := gen.RunSync(ctx, req); err != nil || st.Created != 1 {
				b.Fatalf("init RunSync failed: st=%+v err=%v", st, err)
			}
			for i := 1; i <= outside; i++ {
				sp := fmt.Sprintf("/outside/u139/Series_%d/S01E01.strm", i)
				store.MemoryStore.byStrmPath[sp] = &domain.StrmRecord{
					ID:           int64(i + 10),
					StrmPath:     sp,
					MediaRelPath: fmt.Sprintf("Series_%d/S01E01.mkv", i),
					StorageSlug:  "u139",
					RemoteFileID: fmt.Sprintf("fid-out-%d", i),
					CloudPath:    fmt.Sprintf("/u139/Series_%d/S01E01.mkv", i),
				}
			}

			b.Run("ScopedGenerator", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if st, err := gen.RunSync(ctx, req); err != nil || st.Unchanged != 1 {
						b.Fatalf("unexpected st=%+v err=%v", st, err)
					}
				}
			})
			auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
			b.Run("ScopedAudit", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if rep, err := auditor.Run(ctx, true); err != nil || rep.TotalStrm != 1 {
						b.Fatalf("unexpected rep=%+v err=%v", rep, err)
					}
				}
			})
		})
	}
}
