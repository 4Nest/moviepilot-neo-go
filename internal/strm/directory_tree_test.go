package strm

import (
	"context"
	"os"
	"path/filepath"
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
