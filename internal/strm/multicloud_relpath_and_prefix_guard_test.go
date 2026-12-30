package strm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestStripCloudRootPrefix_BoundaryEnforcement(t *testing.T) {
	cases := []struct {
		name      string
		cloudPath string
		cloudRoot string
		wantRel   string
		wantOK    bool
	}{
		{
			name:      "root_slash_strips_leading_slash",
			cloudPath: "/media/Tv/日韩剧/ep.mkv",
			cloudRoot: "/",
			wantRel:   "media/Tv/日韩剧/ep.mkv",
			wantOK:    true,
		},
		{
			name:      "sub_root_exact_boundary_match",
			cloudPath: "/media/Tv/日韩剧/ep.mkv",
			cloudRoot: "/media/Tv",
			wantRel:   "日韩剧/ep.mkv",
			wantOK:    true,
		},
		{
			name:      "sibling_prefix_collision_rejected",
			cloudPath: "/media/Tv2/a.mkv",
			cloudRoot: "/media/Tv",
			wantRel:   "",
			wantOK:    false,
		},
		{
			name:      "case_drift_rejected",
			cloudPath: "/media/tv/a.mkv",
			cloudRoot: "/media/Tv",
			wantRel:   "",
			wantOK:    false,
		},
		{
			name:      "equal_to_root_rejected",
			cloudPath: "/media/Tv",
			cloudRoot: "/media/Tv",
			wantRel:   "",
			wantOK:    false,
		},
		{
			name:      "dotdot_traversal_rejected",
			cloudPath: "/media/Tv/../secret.mkv",
			cloudRoot: "/media/Tv",
			wantRel:   "",
			wantOK:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRel, gotOK := stripCloudRootPrefix(tc.cloudPath, tc.cloudRoot)
			if gotOK != tc.wantOK || gotRel != tc.wantRel {
				t.Fatalf("stripCloudRootPrefix(%q, %q) = (%q, %v), want (%q, %v)",
					tc.cloudPath, tc.cloudRoot, gotRel, gotOK, tc.wantRel, tc.wantOK)
			}
		})
	}
}

func TestMultiCloudStrmRelPathAlignment_DifferentCloudDirs(t *testing.T) {
	ctx := context.Background()
	strmRoot := filepath.Join(t.TempDir(), "strm")

	store := NewMemoryStore()
	// 模拟 applyStrmRuntimeConfig：全局 Projector.CloudRoot 取自首条启用映射 u115 ("/media")
	proj := domain.PathProjector{
		CloudRoot: "/media",
		StrmRoot:  strmRoot,
	}
	writer := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            store,
	})

	mappings := []SyncMapping{
		{ID: "m-u115", StorageSlug: "u115", CloudDir: "/media", StrmDir: strmRoot, Enabled: true, AutoSync: true},
		{ID: "m-guangya", StorageSlug: "guangya", CloudDir: "/", StrmDir: strmRoot, Enabled: true, AutoSync: true},
	}

	// 1. 扫描光鸭映射 (cloud_dir="/" -> strm_dir="/strm") 下的 /media/Tv/日韩剧/ep.mkv：
	//    写盘 strm_path 为 /strm/media/Tv/日韩剧/ep.strm，写库 media_rel_path 必须同步为 "media/Tv/日韩剧/ep.mkv"，
	//    严禁被全局 proj.CloudRoot="/media" 跨映射截断为 "Tv/日韩剧/ep.mkv"。
	gen := NewGenerator(
		writer,
		store,
		func(_ context.Context, slug, cid, cloudPath string) ([]CloudEntry, error) {
			if slug == "guangya" && cloudPath == "/" {
				return []CloudEntry{
					{
						FileID: "gy-f1",
						Name:   "ep.mkv",
						Path:   "/media/Tv/日韩剧/ep.mkv",
						Size:   1024,
					},
				}, nil
			}
			return nil, nil
		},
		func(_ context.Context, _, _ string) (string, error) { return "root", nil },
		nil,
		nil,
	)

	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode:        GenerateModeIncremental,
		Mappings:    []SyncMapping{mappings[1]},
		AllMappings: mappings,
	})
	if err != nil {
		t.Fatalf("光鸭映射 RunSync 失败: %v", err)
	}
	if st.Created != 1 || st.Errors != 0 {
		t.Fatalf("期望新建 1 条且 0 错误，实际 st=%+v", st)
	}

	wantGYStrm := filepath.Join(strmRoot, "media", "Tv", "日韩剧", "ep.strm")
	if _, serr := os.Stat(wantGYStrm); serr != nil {
		t.Fatalf("期望落盘 %s: %v", wantGYStrm, serr)
	}
	recGY, rerr := store.GetStrmByPath(ctx, wantGYStrm)
	if rerr != nil || recGY == nil {
		t.Fatalf("期望 DB 存在光鸭记录(%s): rec=%+v err=%v", wantGYStrm, recGY, rerr)
	}
	const wantGYRel = "media/Tv/日韩剧/ep.mkv"
	if recGY.MediaRelPath != wantGYRel {
		t.Fatalf("光鸭 strm_record.media_rel_path 应与落盘相对路径一致为 %q，实际=%q", wantGYRel, recGY.MediaRelPath)
	}

	// 2. MatchMappingForCloudPathForStorage 与 Generator 产出 100% 口径一致
	matchedStrm, matchedRel, matchedMap, ok := MatchMappingForCloudPathForStorage("guangya", "/media/Tv/日韩剧/ep.mkv", mappings, proj)
	if !ok || matchedMap == nil || matchedMap.ID != "m-guangya" {
		t.Fatalf("期望命中 m-guangya，实际 ok=%v map=%+v", ok, matchedMap)
	}
	if filepath.Clean(matchedStrm) != filepath.Clean(wantGYStrm) {
		t.Fatalf("MatchMappingForCloudPathForStorage strmPath=%q, want %q", matchedStrm, wantGYStrm)
	}
	if matchedRel.String() != wantGYRel {
		t.Fatalf("MatchMappingForCloudPathForStorage mediaRel=%q, want %q", matchedRel.String(), wantGYRel)
	}

	// 3. 单映射 / u115 (cloud_dir="/media" -> strm_dir="/strm") 保持 100% 向后兼容
	gen115 := NewGenerator(
		writer,
		store,
		func(_ context.Context, slug, cid, cloudPath string) ([]CloudEntry, error) {
			if slug == "u115" && cloudPath == "/media" {
				return []CloudEntry{
					{
						FileID:   "u115-f1",
						PickCode: "pc115",
						Name:     "ep.mkv",
						Path:     "/media/Tv/日韩剧/ep.mkv",
						Size:     2048,
					},
				}, nil
			}
			return nil, nil
		},
		func(_ context.Context, _, _ string) (string, error) { return "cid-media", nil },
		nil,
		nil,
	)
	st115, err := gen115.RunSync(ctx, GenerateRequest{
		Mode:     GenerateModeIncremental,
		Mappings: []SyncMapping{mappings[0]},
	})
	if err != nil {
		t.Fatalf("u115 单映射 RunSync 失败: %v", err)
	}
	if st115.Created != 1 || st115.Errors != 0 {
		t.Fatalf("期望 u115 新建 1 条且 0 错误，实际 st=%+v", st115)
	}
	want115Strm := filepath.Join(strmRoot, "Tv", "日韩剧", "ep.strm")
	rec115, err := store.GetStrmByPath(ctx, want115Strm)
	if err != nil || rec115 == nil {
		t.Fatalf("期望 DB 存在 u115 记录(%s): rec=%+v err=%v", want115Strm, rec115, err)
	}
	if rec115.MediaRelPath != "Tv/日韩剧/ep.mkv" {
		t.Fatalf("u115 单映射 media_rel_path 期望 Tv/日韩剧/ep.mkv，实际=%q", rec115.MediaRelPath)
	}
}

func TestGenerator_RejectsOutOfBoundaryCloudPathPrefix(t *testing.T) {
	ctx := context.Background()
	strmRoot := filepath.Join(t.TempDir(), "strm_tv")

	store := NewMemoryStore()
	proj := domain.PathProjector{
		CloudRoot: "/media/Tv",
		StrmRoot:  strmRoot,
	}
	writer := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            store,
	})

	gen := NewGenerator(
		writer,
		store,
		func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
			return []CloudEntry{
				{FileID: "bad-sibling", PickCode: "pc-bad-1", Name: "a.mkv", Path: "/media/Tv2/a.mkv", Size: 100},
				{FileID: "bad-case", PickCode: "pc-bad-2", Name: "b.mkv", Path: "/media/tv/b.mkv", Size: 100},
			}, nil
		},
		func(_ context.Context, _, _ string) (string, error) { return "cid-tv", nil },
		nil,
		nil,
	)

	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode: GenerateModeIncremental,
		Mappings: []SyncMapping{
			{ID: "m-tv", StorageSlug: "u115", CloudDir: "/media/Tv", StrmDir: strmRoot, Enabled: true},
		},
	})
	if err == nil {
		t.Fatalf("越界/不匹配云端路径必须返回明确错误，实际 err=nil st=%+v", st)
	}
	if st.Created != 0 || st.Updated != 0 {
		t.Fatalf("不匹配云端路径不得静默生成任何 .strm，实际 st=%+v", st)
	}
	if st.Errors < 2 {
		t.Fatalf("期望两条不匹配路径均计入 Errors(>=2)，实际=%d lastErr=%q", st.Errors, st.LastError)
	}
	if !strings.Contains(st.LastError, "边界") {
		t.Fatalf("错误信息应明确指出目录边界不匹配，实际=%q", st.LastError)
	}

	// 确认磁盘上绝无嵌套生成的错位 .strm
	for _, forbidden := range []string{
		filepath.Join(strmRoot, "media", "Tv2", "a.strm"),
		filepath.Join(strmRoot, "Tv2", "a.strm"),
		filepath.Join(strmRoot, "media", "tv", "b.strm"),
	} {
		if _, serr := os.Stat(forbidden); !os.IsNotExist(serr) {
			t.Fatalf("不应生成错位文件 %s (stat err=%v)", forbidden, serr)
		}
	}
	allRecs, _ := store.ListStrmRecordsAfterID(ctx, 0, 100)
	if len(allRecs) != 0 {
		t.Fatalf("不匹配路径拒绝后 DB 应为 0 条记录，实际=%d", len(allRecs))
	}
}
