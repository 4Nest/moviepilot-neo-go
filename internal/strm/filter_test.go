package strm

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestNormalizeStrmFilterConfigValidation(t *testing.T) {
	if _, err := NormalizeStrmFilterConfig(StrmFilterConfig{Blacklist: []string{"("}}); err == nil {
		t.Fatalf("非法黑名单正则应返回错误")
	}
	if _, err := NormalizeStrmFilterConfig(StrmFilterConfig{Whitelist: []string{"["}}); err == nil {
		t.Fatalf("非法白名单正则应返回错误")
	}
	if _, err := NormalizeStrmFilterConfig(StrmFilterConfig{MinSizeMB: 10, MaxSizeMB: 5}); err == nil {
		t.Fatalf("max_size_mb < min_size_mb 应返回错误")
	}
	if _, err := NormalizeStrmFilterConfig(StrmFilterConfig{MinSizeMB: 1 << 60}); err == nil {
		t.Fatalf("体积过大应返回错误（防 MB→bytes 乘 1<<20 溢出）")
	}
	norm, err := NormalizeStrmFilterConfig(StrmFilterConfig{
		ExcludeWords: []string{" Sample ", "sample", ""},
		Blacklist:    []string{"^trailer"},
		Whitelist:    []string{"\\.mkv$"},
		MinSizeMB:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(norm.ExcludeWords) != 1 || norm.ExcludeWords[0] != "Sample" {
		t.Fatalf("屏蔽词应 trim 并去重: %+v", norm.ExcludeWords)
	}
}

func TestCompiledStrmFilterAllow(t *testing.T) {
	f, err := newCompiledStrmFilter(StrmFilterConfig{
		ExcludeWords: []string{"sample"},
		Blacklist:    []string{"^trailer"},
		Whitelist:    []string{"\\.(mkv|mp4)$"},
		MinSizeMB:    10,
		MaxSizeMB:    1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !f.allow("Good.Movie.mkv", "/media/Good.Movie.mkv", 100*1024*1024) {
		t.Fatalf("正常文件应放行")
	}
	if f.allow("Good.Movie.SAMPLE.mkv", "/media/Good.Movie.SAMPLE.mkv", 100*1024*1024) {
		t.Fatalf("命中屏蔽词（大小写不敏感）应跳过")
	}
	if f.allow("trailer.mkv", "/media/trailer.mkv", 100*1024*1024) {
		t.Fatalf("命中黑名单正则应跳过")
	}
	if f.allow("Good.Movie.avi", "/media/Good.Movie.avi", 100*1024*1024) {
		t.Fatalf("未命中非空白名单应跳过")
	}
	if f.allow("Good.Movie.mkv", "/media/Good.Movie.mkv", 1*1024*1024) {
		t.Fatalf("小于 min_size_mb 应跳过")
	}
	if f.allow("Good.Movie.mkv", "/media/Good.Movie.mkv", 2000*1024*1024) {
		t.Fatalf("大于 max_size_mb 应跳过")
	}
}

func TestGeneratorFilterSkipsAndCounts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{LocalRoot: filepath.Join(tmp, "local"), CloudRoot: cloudRoot, StrmRoot: strmRoot}
	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "http://127.0.0.1:8080/redirect", Store: store})

	entries := []CloudEntry{
		{FileID: "f1", PickCode: "p1", Name: "Good.Movie.mkv", Path: cloudRoot + "/Good.Movie.mkv", Size: 100 << 20, SHA1: "s1"},
		{FileID: "f2", PickCode: "p2", Name: "Good.Movie.sample.mkv", Path: cloudRoot + "/Good.Movie.sample.mkv", Size: 100 << 20, SHA1: "s2"},
		{FileID: "f3", PickCode: "p3", Name: "trailer.mkv", Path: cloudRoot + "/trailer.mkv", Size: 100 << 20, SHA1: "s3"},
		{FileID: "f4", PickCode: "p4", Name: "Small.mkv", Path: cloudRoot + "/Small.mkv", Size: 1 << 20, SHA1: "s4"},
		{FileID: "f5", PickCode: "p5", Name: "Huge.mkv", Path: cloudRoot + "/Huge.mkv", Size: 2000 << 20, SHA1: "s5"},
	}
	lister := func(_ context.Context, _, _, _ string) ([]CloudEntry, error) { return entries, nil }
	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode:     GenerateModeIncremental,
		Mappings: []SyncMapping{{ID: "m1", StorageSlug: "u115", CloudDir: cloudRoot, StrmDir: strmRoot, Enabled: true}},
		Filter:   StrmFilterConfig{ExcludeWords: []string{"sample"}, Blacklist: []string{"^trailer"}, MinSizeMB: 10, MaxSizeMB: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Created != 1 || st.SkippedFiltered != 4 {
		t.Fatalf("过滤结果异常: created=%d skipped_filtered=%d status=%+v", st.Created, st.SkippedFiltered, st)
	}
	if _, err := writer.ValidateTargetPath(filepath.Join(strmRoot, "Good.Movie.strm")); err != nil {
		t.Fatalf("未过滤文件应生成 STRM: %v", err)
	}
}

func TestCompiledStrmFilterUppercaseRegex(t *testing.T) {
	f, err := newCompiledStrmFilter(StrmFilterConfig{Blacklist: []string{"SAMPLE"}, Whitelist: []string{"1080P"}})
	if err != nil {
		t.Fatal(err)
	}
	if !f.allow("Movie.1080P.mkv", "/media/Movie.1080P.mkv", 100<<20) {
		t.Fatalf("含大写白名单 1080P 应能命中")
	}
	if f.allow("Movie.1080P.SAMPLE.mkv", "/media/Movie.1080P.SAMPLE.mkv", 100<<20) {
		t.Fatalf("含大写黑名单 SAMPLE 应能命中并跳过")
	}
	if f.allow("Movie.720p.mkv", "/media/Movie.720p.mkv", 100<<20) {
		t.Fatalf("白名单 1080P 未命中的文件应跳过")
	}
}
