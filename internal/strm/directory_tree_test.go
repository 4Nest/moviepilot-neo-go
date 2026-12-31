package strm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestGeneratorDirectoryTreeModeWritesAndSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})

	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return nil, nil
	}
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{
			{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024},
			{FileID: "f2", PickCode: "pc2", Name: "B.mkv", Path: cloudRoot + "/Sub/B.mkv", Size: 2048},
		}, nil
	})
	req := GenerateRequest{Mode: GenerateModeDirectoryTree, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("directory_tree run: %v", err)
	}
	if listerCalled {
		t.Fatal("directory_tree 模式不应调用逐目录 ListDir")
	}
	if st.Created != 2 {
		t.Fatalf("created=%d want 2 (%+v)", st.Created, st)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "A.strm")); err != nil {
		t.Fatalf("missing A.strm: %v", err)
	}
	st2, err := gen.RunSync(ctx, req)
	if err != nil || st2.Unchanged != 2 || st2.Created != 0 {
		t.Fatalf("second run want unchanged=2: err=%v st=%+v", err, st2)
	}
}

func TestResolveExportDirTreeRelPath(t *testing.T) {
	const root = "/媒体库/已整理/动漫原创"
	cases := []struct {
		raw     string
		want    string
		matched bool
	}{
		{"动漫原创", "", true},                // 根目录自身节点：跳过，不是 unmatched
		{"已整理", "", true},                 // cloudRoot 祖先节点：跳过
		{"已整理/动漫原创", "", true},            // 含祖先前缀的根节点：跳过
		{"已整理/动漫原创/A.mkv", "A.mkv", true}, // 导出自更上层根
		{"动漫原创/Sub/B.mkv", "Sub/B.mkv", true},
		{"媒体库/已整理/动漫原创/A.mkv", "A.mkv", true},
		{"其他目录/A.mkv", "", false},
		{"动漫原创/../../etc/passwd", "", false},
	}
	for _, tc := range cases {
		got, matched := ResolveExportDirTreeRelPath(tc.raw, root)
		if got != tc.want || matched != tc.matched {
			t.Errorf("ResolveExportDirTreeRelPath(%q)=%q,%v want=%q,%v", tc.raw, got, matched, tc.want, tc.matched)
		}
	}
}

type dirTreeLoaderStore struct {
	*MemoryStore
}

func (s *dirTreeLoaderStore) LoadStrmRecordsByPathPrefixes(_ context.Context, prefixes []string) (map[string]*domain.StrmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*domain.StrmRecord)
	for p, r := range s.byStrmPath {
		for _, pref := range prefixes {
			if p == pref || strings.HasPrefix(p, strings.TrimRight(pref, "/")+"/") {
				cp := *r
				out[p] = &cp
				break
			}
		}
	}
	return out, nil
}

func (s *dirTreeLoaderStore) LoadAllStrmRecords(_ context.Context) ([]domain.StrmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]domain.StrmRecord, 0, len(s.byStrmPath))
	for _, r := range s.byStrmPath {
		out = append(out, *r)
	}
	return out, nil
}

func TestGeneratorDirectoryTreeInheritsPickCodeFromExistingRecord(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	baseStore := NewMemoryStore()
	store := &dirTreeLoaderStore{MemoryStore: baseStore}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) { return nil, nil }, nil, nil, nil)
	req := GenerateRequest{Mode: GenerateModeDirectoryTree, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	})
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatalf("first directory_tree run: %v", err)
	}
	strmPath := filepath.Join(strmRoot, "A.strm")
	first, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("read first strm: %v", err)
	}
	if !strings.Contains(string(first), "/p/pc1/") {
		t.Fatalf("first strm missing pick_code URL: %q", string(first))
	}
	// 模拟目录树缓存返回空 pick_code：应继承旧记录的 pick_code，不重写 /p/ 链接也不清空 DB。
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	})
	st2, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("second directory_tree run: %v", err)
	}
	if st2.Created != 0 || st2.Updated != 0 || st2.Unchanged != 1 {
		t.Fatalf("second run want unchanged=1: %+v", st2)
	}
	second, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("read second strm: %v", err)
	}
	if string(second) != string(first) {
		t.Fatalf("pick_code empty should inherit existing URL, got %q want %q", string(second), string(first))
	}
	rec, err := store.GetStrmByPath(ctx, strmPath)
	if err != nil || rec == nil || rec.PickCode != "pc1" {
		t.Fatalf("db pick_code not preserved: rec=%+v err=%v", rec, err)
	}
}

func TestGeneratorIncrementalRoutesToTreeListerWhenSupported(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return nil, nil
	}
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	})
	req := GenerateRequest{Mode: GenerateModeIncremental, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("incremental tree run: %v", err)
	}
	if listerCalled {
		t.Fatal("incremental 模式在 treeLister 可用时不应调用逐目录 ListDir")
	}
	if st.Created != 1 {
		t.Fatalf("created=%d want 1 (%+v)", st.Created, st)
	}
}

func TestGeneratorIncrementalTreeExportPartialErrorDoesNotFallbackToListDir(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return nil, nil
	}
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, errors.New("export partial failed")
	})
	req := GenerateRequest{Mode: GenerateModeIncremental, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err == nil {
		t.Fatal("部分导出错误必须返回错误")
	}
	if listerCalled {
		t.Fatal("目录树导出失败时不得回退逐目录 ListDir")
	}
	if st.Created != 1 {
		t.Fatalf("已确认条目应继续写入，created=%d want 1 (%+v)", st.Created, st)
	}
	if _, statErr := os.Stat(filepath.Join(strmRoot, "A.strm")); statErr != nil {
		t.Fatalf("已确认条目应生成 A.strm: %v", statErr)
	}
}

func TestGeneratorSyncCleanRoutesToTreeListerAndCleansOrphan(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(strmRoot, "Orphan.strm")
	if err := os.WriteFile(orphan, []byte("http://127.0.0.1:8080/redirect/p/old/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return nil, nil
	}
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	})
	req := GenerateRequest{Mode: GenerateModeSyncClean, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("sync_clean tree run: %v", err)
	}
	if listerCalled {
		t.Fatal("sync_clean 模式在 treeLister 可用时不应调用逐目录 ListDir")
	}
	if st.CleanedOrphans != 1 {
		t.Fatalf("cleaned_orphans=%d want 1 (%+v)", st.CleanedOrphans, st)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan strm should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "A.strm")); err != nil {
		t.Fatalf("generated A.strm missing: %v", err)
	}
}

func TestGeneratorDirectoryTreeUsesMappingEmbyServerAndSkipsHiddenStaging(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	spy := &syncCleanRefreshSpy{}
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:8080/redirect",
		Store:           store,
		Refresher:       spy,
		ServerName:      "Emby",
	})
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) { return nil, nil }, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{
			{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024},
			{FileID: "f2", PickCode: "pc2", Name: "B.mkv", Path: cloudRoot + "/.hidden/B.mkv", Size: 1024},
			{FileID: "f3", PickCode: "pc3", Name: "C.mkv", Path: cloudRoot + "/Staging/C.mkv", Size: 1024},
		}, nil
	})
	req := GenerateRequest{
		Mode:            GenerateModeDirectoryTree,
		Mappings:        []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true, EmbyServer: "StrmOnlyEmby"}},
		StagingPrefixes: []string{cloudRoot + "/Staging"},
	}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("directory_tree run: %v", err)
	}
	if st.Created != 1 {
		t.Fatalf("created=%d want 1 (%+v)", st.Created, st)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "A.strm")); err != nil {
		t.Fatalf("A.strm missing: %v", err)
	}
	for _, rel := range []string{".hidden/B.strm", "Staging/C.strm"} {
		if _, err := os.Stat(filepath.Join(strmRoot, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s should be skipped, stat err=%v", rel, err)
		}
	}
	if len(spy.servers) != 1 || spy.servers[0] != "StrmOnlyEmby" {
		t.Fatalf("目录树写入刷新应使用映射 EmbyServer=StrmOnlyEmby，实际=%v", spy.servers)
	}
}

func TestGeneratorOverwriteRoutesToTreeListerAndForcesRewrite(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(strmRoot, "A.strm")
	if err := os.WriteFile(target, []byte("http://127.0.0.1:8080/redirect/p/pc1/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 先写入与目标一致的 DB 记录，确保 pick_code 可继承；本轮 overwrite 必须强制重写。
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath: target, MediaRelPath: "A.mkv", StorageSlug: "u115",
		RemoteFileID: "f1", PickCode: "pc1", CloudPath: cloudRoot + "/A.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return nil, nil
	}
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	})
	req := GenerateRequest{Mode: GenerateModeOverwrite, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("overwrite tree run: %v", err)
	}
	if listerCalled {
		t.Fatal("overwrite 模式在 treeLister 可用时不应调用逐目录 ListDir")
	}
	if st.Updated != 1 || st.Unchanged != 0 {
		t.Fatalf("overwrite should force rewrite: %+v", st)
	}
}

func TestGeneratorSyncCleanSkipsCleanupWhenTreeListerReturnsPartialError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(strmRoot, "Orphan.strm")
	if err := os.WriteFile(orphan, []byte("http://127.0.0.1:8080/redirect/p/old/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) { return nil, nil }, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, errors.New("export partial failed")
	})
	req := GenerateRequest{Mode: GenerateModeSyncClean, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err == nil {
		t.Fatal("部分导出错误必须返回错误")
	}
	if st.CleanedOrphans != 0 {
		t.Fatalf("部分导出错误时禁止清理孤儿，实际 cleaned=%d", st.CleanedOrphans)
	}
	if _, statErr := os.Stat(orphan); statErr != nil {
		t.Fatalf("残缺导出时孤儿 strm 不应被删除: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(strmRoot, "A.strm")); statErr != nil {
		t.Fatalf("已确认条目应继续写入: %v", statErr)
	}
}

func TestGeneratorCapabilityFalseFallsBackToListDir(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	listerCalled := false
	lister := func(context.Context, string, string, string) ([]CloudEntry, error) {
		listerCalled = true
		return []CloudEntry{{FileID: "f1", PickCode: "pc1", Name: "A.mkv", Path: cloudRoot + "/A.mkv", Size: 1024}}, nil
	}
	treeCalled := false
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		treeCalled = true
		return nil, errors.New("tree lister should not be called")
	})
	gen.SetTreeCapability(func(string) bool { return false })
	req := GenerateRequest{Mode: GenerateModeIncremental, Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("无目录树通道能力时应回退 ListDir: %v", err)
	}
	if !listerCalled || treeCalled {
		t.Fatalf("能力不足时应调用 ListDir 且不调用 treeLister: lister=%v tree=%v", listerCalled, treeCalled)
	}
	if st.Created != 1 {
		t.Fatalf("created=%d want 1 (%+v)", st.Created, st)
	}
}

func TestGeneratorSyncCleanResolverErrorBlocksSharedRootCleanup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: "/Media", StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	healthyBad := filepath.Join(strmRoot, "Bad.strm")
	if err := os.WriteFile(healthyBad, []byte("http://127.0.0.1:8080/redirect/p/old/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolver := func(_ context.Context, _, cloudPath string) (string, error) {
		if strings.Contains(cloudPath, "Bad") {
			return "", errors.New("resolve bad root failed")
		}
		return "cid-good", nil
	}
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) { return nil, nil }, resolver, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "g1", PickCode: "pcg1", Name: "Good.mkv", Path: "/Media/Good/Good.mkv", Size: 1024}}, nil
	})
	req := GenerateRequest{Mode: GenerateModeSyncClean, Mappings: []SyncMapping{
		{ID: "good", StorageSlug: "u115", CloudDir: "/Media/Good", StrmDir: strmRoot, Enabled: true},
		{ID: "bad", StorageSlug: "u115", CloudDir: "/Media/Bad", StrmDir: strmRoot, Enabled: true},
	}}
	if _, err := gen.RunSync(ctx, req); err == nil {
		t.Fatal("目录解析失败必须返回错误")
	}
	if _, err := os.Stat(healthyBad); err != nil {
		t.Fatalf("目录解析失败的共享映射下健康 .strm 不得被误删: %v", err)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "Good.strm")); err != nil {
		t.Fatalf("正常映射应继续生成 Good.strm: %v", err)
	}
}

func TestGeneratorDirectoryTreeSkipsDisabledMappings(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: "/Media", StrmRoot: strmRoot}
	store := &dirTreeLoaderStore{MemoryStore: NewMemoryStore()}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})
	resolverCalls := 0
	resolver := func(_ context.Context, _, cloudPath string) (string, error) {
		resolverCalls++
		if strings.Contains(cloudPath, "Disabled") {
			return "", errors.New("disabled mapping must not be resolved")
		}
		return "cid-good", nil
	}
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) { return nil, nil }, resolver, nil, nil)
	gen.SetTreeLister(func(context.Context, string, string, string) ([]CloudEntry, error) {
		return []CloudEntry{{FileID: "g1", PickCode: "pcg1", Name: "Good.mkv", Path: "/Media/Good/Good.mkv", Size: 1024}}, nil
	})
	req := GenerateRequest{Mode: GenerateModeDirectoryTree, Mappings: []SyncMapping{
		{ID: "good", StorageSlug: "u115", CloudDir: "/Media/Good", StrmDir: strmRoot, Enabled: true},
		{ID: "off", StorageSlug: "u115", CloudDir: "/Media/Disabled", StrmDir: strmRoot, Enabled: false},
	}}
	st, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("disabled mapping should be skipped: %v", err)
	}
	if resolverCalls != 1 {
		t.Fatalf("disabled mapping 不应解析云端目录，resolver calls=%d", resolverCalls)
	}
	if st.Created != 1 {
		t.Fatalf("created=%d want 1 (%+v)", st.Created, st)
	}
}
