package chain

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type issue327SpyProber struct {
	calls atomic.Int32
}

func (p *issue327SpyProber) ProbeLocal(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	p.calls.Add(1)
	return &domain.StrmMediaInfo{Container: "mkv"}, nil
}

type issue327SpyRefresher struct {
	mu      sync.Mutex
	targets []string
}

func (r *issue327SpyRefresher) ScheduleRefresh(_ context.Context, _, targetPath string, _ domain.MediaType) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, targetPath)
	return nil
}

type issue327SpyScraper struct {
	mu      sync.Mutex
	targets []string
}

func (s *issue327SpyScraper) ScrapeAfterTransfer(_ context.Context, _ TransferTask, outcome *TransferOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if outcome != nil {
		s.targets = append(s.targets, outcome.DestPath)
	}
	return nil
}

type issue327SpyCloudExec struct {
	uploadCalls atomic.Int32
}

func (e *issue327SpyCloudExec) UploadToCloud(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	e.uploadCalls.Add(1)
	return &CloudUploadResult{RemoteFileID: "fid-unexpected"}, nil
}

func (e *issue327SpyCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return nil
}

func (e *issue327SpyCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

type issue327SpyStrmWriter struct {
	writeCalls atomic.Int32
}

func (w *issue327SpyStrmWriter) WriteAtomicStrm(_ context.Context, _ string, _ *domain.StrmRecord) error {
	w.writeCalls.Add(1)
	return nil
}

type issue327LocalExec struct{}

func (issue327LocalExec) TransferLocal(_ context.Context, srcPath, destPath string, mode TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	switch mode {
	case TransferModeLocalMove:
		return os.Rename(srcPath, destPath)
	case TransferModeLocalSoftlink:
		return os.Symlink(srcPath, destPath)
	case TransferModeLocalLink:
		return os.Link(srcPath, destPath)
	default:
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		return os.WriteFile(destPath, data, 0o644)
	}
}

func TestIssue327_ExtSemanticsIsolation(t *testing.T) {
	if IsSupportedLocalVideoExt(".strm") || IsSupportedLocalVideoExt(".STRM") {
		t.Fatal("IsSupportedLocalVideoExt 必须保持不含 .strm，以严格隔离云盘监控与真实音视频流链路")
	}
	if !IsSupportedLocalVideoExt(".mkv") || !IsSupportedLocalVideoExt(".MP4") {
		t.Fatal("IsSupportedLocalVideoExt 应继续支持真实视频扩展名")
	}
	if !IsStrmExt(".strm") || !IsStrmExt(" .STRM ") || IsStrmExt(".mkv") {
		t.Fatal("IsStrmExt 判定异常")
	}
	if !IsSupportedLocalOrganizeMediaExt(".strm") || !IsSupportedLocalOrganizeMediaExt(".STRM") || !IsSupportedLocalOrganizeMediaExt(".mkv") {
		t.Fatal("IsSupportedLocalOrganizeMediaExt 应同时支持真实视频与 .strm")
	}
	if IsSupportedLocalOrganizeMediaExt(".nfo") || IsSupportedLocalOrganizeMediaExt(".ass") {
		t.Fatal("IsSupportedLocalOrganizeMediaExt 不应包含字幕或元数据扩展名")
	}
}

func TestIssue327_LocalStrmTransferSkipsProbeAndTriggersScrapeAndRefresh(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srcRoot := filepath.Join(tmpDir, "strm_src")
	libRoot := filepath.Join(tmpDir, "library")
	srcFile := filepath.Join(srcRoot, "Demo Movie (2024)", "Demo.Movie.2024.2160p.strm")
	srcSub := filepath.Join(srcRoot, "Demo Movie (2024)", "Demo.Movie.2024.2160p.zh.ass")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	const strmPayload = "https://example.invalid/stream/demo-movie-2024"
	if err := os.WriteFile(srcFile, []byte(strmPayload), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcSub, []byte("[Script Info]\nTitle: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prober := &issue327SpyProber{}
	refresher := &issue327SpyRefresher{}
	scraper := &issue327SpyScraper{}
	cloudExec := &issue327SpyCloudExec{}
	strmWriter := &issue327SpyStrmWriter{}

	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm_out")},
		LocalExec:    issue327LocalExec{},
		CloudExec:    cloudExec,
		StrmWriter:   strmWriter,
		Prober:       prober,
		StrmStore:    database,
		HistoryStore: NewDBTransferHistoryStore(database),
		Refresher:    refresher,
		Scraper:      scraper,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("Movies/Demo Movie (2024)/Demo Movie (2024) - 2160p.strm")
	if err != nil {
		t.Fatal(err)
	}
	companions := CollectLocalCompanionFiles(srcFile, srcRoot, rel.Base(), make(map[string]bool))
	if len(companions) != 1 || companions[0].TargetName != "Demo Movie (2024) - 2160p.zh.ass" {
		t.Fatalf("期望收集到 1 个对齐目标 stem 的伴生字幕，实际=%+v", companions)
	}

	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:     "local",
		SrcPath:        srcFile,
		DestStorage:    "local",
		DestRoot:       libRoot,
		MediaRelPath:   rel,
		Mode:           TransferModeLocalCopy,
		SourceRoot:     srcRoot,
		Scraping:       true,
		CompanionFiles: companions,
		Media:          &domain.MediaInfo{Title: "Demo Movie", Year: "2024", Type: domain.MediaTypeMovie, TMDBID: 12345},
		Parsed:         &domain.ParsedMedia{Title: "Demo Movie", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil {
		t.Fatalf("本地 .strm copy 整理失败: %v", err)
	}
	if !out.Status || out.MediaProbed {
		t.Fatalf("期望整理成功且跳过探测，实际 out=%+v", out)
	}
	if prober.calls.Load() != 0 {
		t.Fatalf("本地 .strm 整理严禁调用 ProbeLocal，实际调用次数=%d", prober.calls.Load())
	}
	if cloudExec.uploadCalls.Load() != 0 || strmWriter.writeCalls.Load() != 0 {
		t.Fatalf("本地 .strm 整理严禁触发云端上传或二次写 .strm，upload=%d strmWrite=%d", cloudExec.uploadCalls.Load(), strmWriter.writeCalls.Load())
	}

	gotBytes, err := os.ReadFile(out.DestPath)
	if err != nil || string(gotBytes) != strmPayload {
		t.Fatalf("目标 .strm 内容不匹配: err=%v got=%q", err, string(gotBytes))
	}
	gotSub := filepath.Join(filepath.Dir(out.DestPath), "Demo Movie (2024) - 2160p.zh.ass")
	if _, err := os.Stat(gotSub); err != nil {
		t.Fatalf("期望伴生字幕同步落盘 %s: %v", gotSub, err)
	}

	if len(scraper.targets) != 1 || scraper.targets[0] != out.DestPath {
		t.Fatalf("期望刮削收到目标 .strm 路径 %q，实际=%+v", out.DestPath, scraper.targets)
	}
	if len(refresher.targets) != 1 || refresher.targets[0] != out.DestPath {
		t.Fatalf("期望媒体服局部刷新收到目标 .strm 路径 %q，实际=%+v", out.DestPath, refresher.targets)
	}
}

func TestIssue327_LocalStrmForbiddenFromCloudUpload(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "test_block.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srcFile := filepath.Join(tmpDir, "strm_src", "Demo.Movie.2024.strm")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("https://example.invalid/stream/demo"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloudExec := &issue327SpyCloudExec{}
	strmWriter := &issue327SpyStrmWriter{}
	prober := &issue327SpyProber{}

	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "lib"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		LocalExec:    issue327LocalExec{},
		CloudExec:    cloudExec,
		StrmWriter:   strmWriter,
		Prober:       prober,
		StrmStore:    database,
		HistoryStore: NewDBTransferHistoryStore(database),
	})
	defer tc.Close()

	rel, _ := domain.NewMediaRelPath("Movies/Demo Movie (2024)/Demo Movie (2024).strm")
	cases := []struct {
		name        string
		destStorage string
		mode        TransferMode
	}{
		{name: "upload_115", destStorage: "u115", mode: TransferModeLocalUpload115},
		{name: "rapid_115", destStorage: "u115", mode: TransferModeLocalRapid115},
		{name: "upload_139", destStorage: "u139", mode: TransferModeLocalUpload139},
		{name: "cloud_dest_with_copy_mode", destStorage: "u115", mode: TransferModeLocalCopy},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			_, err := tc.Execute(ctx, TransferTask{
				SrcStorage:   "local",
				SrcPath:      srcFile,
				DestStorage:  tcCase.destStorage,
				MediaRelPath: rel,
				Mode:         tcCase.mode,
			})
			if err == nil || !strings.Contains(err.Error(), "禁止上传云盘") {
				t.Fatalf("期望拒绝本地 .strm 上传云盘，实际 err=%v", err)
			}
		})
	}
	if cloudExec.uploadCalls.Load() != 0 || strmWriter.writeCalls.Load() != 0 || prober.calls.Load() != 0 {
		t.Fatalf("本地 .strm 被拦截后严禁触发上传/写STRM/探测: upload=%d strm=%d probe=%d",
			cloudExec.uploadCalls.Load(), strmWriter.writeCalls.Load(), prober.calls.Load())
	}
}

func TestIssue327_LocalStrmMultiEpisodeCompanionsAndMoveCleanupGuard(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcRoot := filepath.Join(tmpDir, "strm_src")
	showDir := filepath.Join(srcRoot, "Demo.Show.S01")
	subDir := filepath.Join(showDir, "Subs", "SharedPack")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ep1 := filepath.Join(showDir, "Demo.Show.S01E01.strm")
	ep2 := filepath.Join(showDir, "Demo.Show.S01E02.strm")
	ep1Sub := filepath.Join(showDir, "Demo.Show.S01E01.zh.srt")
	ep2Sub := filepath.Join(showDir, "Demo.Show.S01E02.zh.srt")
	sharedSub := filepath.Join(subDir, "Chinese.srt")
	for p, body := range map[string]string{
		ep1:       "https://example.invalid/stream/s01e01",
		ep2:       "https://example.invalid/stream/s01e02",
		ep1Sub:    "1\n00:00:01,000 --> 00:00:02,000\nep1\n",
		ep2Sub:    "1\n00:00:01,000 --> 00:00:02,000\nep2\n",
		sharedSub: "1\n00:00:01,000 --> 00:00:02,000\nshared\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 多集 .strm 同目录时，countVideosInSingleDir 必须计入 .strm，避免把 Subs/SharedPack 下无前缀字幕错绑到单集
	comps := CollectLocalCompanionFiles(ep1, srcRoot, "Demo Show - S01E01.strm", make(map[string]bool))
	if len(comps) != 1 || comps[0].SrcPath != ep1Sub {
		t.Fatalf("多集 .strm 同目录时只应收集本集严格同 stem 字幕，实际=%+v", comps)
	}

	// FindSiblingLocalCompanions 也应支持 .strm
	siblings := FindSiblingLocalCompanions(ep1)
	if len(siblings) != 1 || siblings[0] != ep1Sub {
		t.Fatalf("FindSiblingLocalCompanions 应支持 .strm 同 stem 伴生字幕，实际=%+v", siblings)
	}

	// 移走 S01E01.strm 后，父目录仍存在 S01E02.strm，无论起点是 ShowDir、ShowDir/Subs 还是 ShowDir/Subs/SharedPack，
	// 均必须保护邻集字幕不被提前清理
	if err := os.Remove(ep1); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ep1Sub); err != nil {
		t.Fatal(err)
	}
	for _, start := range []string{showDir, filepath.Join(showDir, "Subs"), subDir} {
		removed := CleanupHarmlessSourceDirParents(start, []string{srcRoot}, nil)
		if len(removed) != 0 {
			t.Fatalf("父目录尚有存活 S01E02.strm 时起点 %s 不应提前删除任何目录，实际 removed=%+v", start, removed)
		}
	}
	if _, err := os.Stat(sharedSub); err != nil {
		t.Fatalf("邻集字幕应保留: %v", err)
	}

	// 移走最后一集 S01E02.strm 后，以媒体宿主目录 ShowDir 为起点同样应彻底回收 ShowDir 与残余 Subs/
	if err := os.Remove(ep2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ep2Sub); err != nil {
		t.Fatal(err)
	}
	removed := CleanupHarmlessSourceDirParents(showDir, []string{srcRoot}, nil)
	if len(removed) == 0 {
		t.Fatal("最后一集 .strm 移走后应安全回收空残余目录")
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("期望空源目录 %s 被回收，err=%v", showDir, err)
	}
	_ = ctx
}

func TestIssue327_CollectionSiblingMovieDoesNotBlockSourceCleanup(t *testing.T) {
	t.Run("direct_subs", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcRoot := filepath.Join(tmpDir, "strm_src")
		collectionDir := filepath.Join(srcRoot, "Collection")
		movieADir := filepath.Join(collectionDir, "MovieA (2024)")
		movieASubs := filepath.Join(movieADir, "Subs")
		movieBDir := filepath.Join(collectionDir, "MovieB (2024)")
		if err := os.MkdirAll(movieASubs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(movieBDir, 0o755); err != nil {
			t.Fatal(err)
		}
		movieASub := filepath.Join(movieASubs, "Chinese.srt")
		movieBStrm := filepath.Join(movieBDir, "MovieB (2024).strm")
		if err := os.WriteFile(movieASub, []byte("1\n00:00:01,000 --> 00:00:02,000\nmovieA\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(movieBStrm, []byte("https://example.invalid/stream/movie-b"), 0o644); err != nil {
			t.Fatal(err)
		}

		removed := CleanupHarmlessSourceDirParents(movieASubs, []string{srcRoot}, nil)
		if len(removed) < 2 {
			t.Fatalf("期望彻底回收 MovieA/Subs 与 MovieA，实际 removed=%+v", removed)
		}
		for _, gone := range []string{movieASubs, movieADir} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("合集内已移空的兄弟作品目录 %s 不应被 MovieB.strm 阻塞残留: err=%v", gone, err)
			}
		}
		if _, err := os.Stat(movieBStrm); err != nil {
			t.Fatalf("未移走的同级兄弟作品 MovieB.strm 必须保持完好: %v", err)
		}
	})

	t.Run("nested_subs_pack", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcRoot := filepath.Join(tmpDir, "strm_src")
		collectionDir := filepath.Join(srcRoot, "Collection")
		movieADir := filepath.Join(collectionDir, "MovieA (2024)")
		movieASubs := filepath.Join(movieADir, "Subs")
		movieAPack := filepath.Join(movieASubs, "ChinesePack")
		movieBDir := filepath.Join(collectionDir, "MovieB (2024)")
		if err := os.MkdirAll(movieAPack, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(movieBDir, 0o755); err != nil {
			t.Fatal(err)
		}
		movieASub := filepath.Join(movieASubs, "Chinese.srt")
		movieAPackSub := filepath.Join(movieAPack, "Extra.ass")
		movieBStrm := filepath.Join(movieBDir, "MovieB (2024).strm")
		for p, body := range map[string]string{
			movieASub:     "1\n00:00:01,000 --> 00:00:02,000\nmovieA\n",
			movieAPackSub: "[Script Info]\nTitle: extra\n",
			movieBStrm:    "https://example.invalid/stream/movie-b",
		} {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		removed := CleanupHarmlessSourceDirParents(movieAPack, []string{srcRoot}, nil)
		if len(removed) < 3 {
			t.Fatalf("期望彻底回收 MovieA/Subs/ChinesePack、MovieA/Subs 与 MovieA，实际 removed=%+v", removed)
		}
		for _, gone := range []string{movieAPack, movieASubs, movieADir} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("合集内已移空的兄弟作品目录 %s 不应被 MovieB.strm 阻塞残留: err=%v", gone, err)
			}
		}
		if _, err := os.Stat(movieBStrm); err != nil {
			t.Fatalf("未移走的同级兄弟作品 MovieB.strm 必须保持完好: %v", err)
		}
	})

	t.Run("media_host_dir_start_with_sibling_dir_and_flat_strm", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcRoot := filepath.Join(tmpDir, "strm_src")
		collectionDir := filepath.Join(srcRoot, "Collection")
		movieADir := filepath.Join(collectionDir, "MovieA (2024)")
		movieASubs := filepath.Join(movieADir, "Subs")
		movieANested := filepath.Join(movieASubs, "NestedPack")
		movieBDir := filepath.Join(collectionDir, "MovieB (2024)")
		if err := os.MkdirAll(movieANested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(movieBDir, 0o755); err != nil {
			t.Fatal(err)
		}

		movieASub := filepath.Join(movieASubs, "Chinese.srt")
		movieANestedSub := filepath.Join(movieANested, "Extra.ass")
		movieBStrm := filepath.Join(movieBDir, "MovieB (2024).strm")
		movieCStrm := filepath.Join(collectionDir, "MovieC (2024).strm")
		for p, body := range map[string]string{
			movieASub:       "1\n00:00:01,000 --> 00:00:02,000\nmovieA\n",
			movieANestedSub: "[Script Info]\nTitle: nested\n",
			movieBStrm:      "https://example.invalid/stream/movie-b",
			movieCStrm:      "https://example.invalid/stream/movie-c",
		} {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// 直接以媒体宿主目录 MovieA (2024) 为起点（与 transfer.go 本地 move 后传入 filepath.Dir(cleanSrc) 一致）
		removed := CleanupHarmlessSourceDirParents(movieADir, []string{srcRoot}, nil)
		if len(removed) != 1 || removed[0] != movieADir {
			t.Fatalf("期望回收媒体宿主目录 MovieA (2024) 且止步于 Collection，实际 removed=%+v", removed)
		}
		for _, gone := range []string{movieANested, movieASubs, movieADir} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("媒体宿主目录 %s 及其残余 Subs 不应被兄弟作品阻塞残留: err=%v", gone, err)
			}
		}
		for _, keep := range []string{collectionDir, movieBStrm, movieCStrm} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("合集目录与未移走的兄弟作品 %s 必须保持完好: %v", keep, err)
			}
		}
	})

	t.Run("transfer_chain_local_move_end_to_end_cleans_movie_host_dir", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "move_e2e.db"), WALEnable: true})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()

		srcRoot := filepath.Join(tmpDir, "strm_src")
		libRoot := filepath.Join(tmpDir, "library")
		collectionDir := filepath.Join(srcRoot, "Collection")
		movieADir := filepath.Join(collectionDir, "MovieA (2024)")
		movieASubs := filepath.Join(movieADir, "Subs")
		movieANested := filepath.Join(movieASubs, "NestedPack")
		movieBDir := filepath.Join(collectionDir, "MovieB (2024)")
		if err := os.MkdirAll(movieANested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(movieBDir, 0o755); err != nil {
			t.Fatal(err)
		}

		movieAStrm := filepath.Join(movieADir, "MovieA (2024).strm")
		movieASub := filepath.Join(movieASubs, "Chinese.srt")
		movieANestedSub := filepath.Join(movieANested, "Extra.ass")
		movieBStrm := filepath.Join(movieBDir, "MovieB (2024).strm")
		movieCStrm := filepath.Join(collectionDir, "MovieC (2024).strm")
		for p, body := range map[string]string{
			movieAStrm:      "https://example.invalid/stream/movie-a",
			movieASub:       "1\n00:00:01,000 --> 00:00:02,000\nmovieA\n",
			movieANestedSub: "[Script Info]\nTitle: nested\n",
			movieBStrm:      "https://example.invalid/stream/movie-b",
			movieCStrm:      "https://example.invalid/stream/movie-c",
		} {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		tc := NewTransferChain(TransferChainDeps{
			PathMutex:    keylock.NewPathMutex(),
			Projector:    domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm_out")},
			LocalExec:    issue327LocalExec{},
			StrmStore:    database,
			HistoryStore: NewDBTransferHistoryStore(database),
		})
		defer tc.Close()

		rel, err := domain.NewMediaRelPath("Movies/MovieA (2024)/MovieA (2024).strm")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      movieAStrm,
			DestStorage:  "local",
			DestRoot:     libRoot,
			SourceRoot:   srcRoot,
			MediaRelPath: rel,
			Mode:         TransferModeLocalMove,
			Media:        &domain.MediaInfo{Title: "MovieA", Year: "2024", Type: domain.MediaTypeMovie},
			Parsed:       &domain.ParsedMedia{Title: "MovieA", Year: "2024", Type: domain.MediaTypeMovie},
		})
		if err != nil || !out.Status {
			t.Fatalf("TransferChain 本地 move 整理 MovieA.strm 失败: out=%+v err=%v", out, err)
		}
		if _, err := os.Stat(out.DestPath); err != nil {
			t.Fatalf("目标 MovieA.strm 应已落盘: %v", err)
		}
		for _, gone := range []string{movieAStrm, movieANested, movieASubs, movieADir} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("本地 move 完成后应彻底回收 %s（含未匹配伴生 Subs/），实际 err=%v", gone, err)
			}
		}
		for _, keep := range []string{collectionDir, movieBStrm, movieCStrm} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("合集目录与未移走的兄弟作品 %s 必须保持完好: %v", keep, err)
			}
		}
	})
}

func TestIssue327_LocalStrmLatestOverwriteAndLinkedCleanup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "latest.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	libRoot := filepath.Join(tmpDir, "library")
	movieDir := filepath.Join(libRoot, "Movies", "Demo Movie (2024)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldStrm := filepath.Join(movieDir, "Demo Movie (2024).1080p.strm")
	oldNFO := filepath.Join(movieDir, "Demo Movie (2024).1080p.nfo")
	oldSub := filepath.Join(movieDir, "Demo Movie (2024).1080p.zh.ass")
	oldThumb := filepath.Join(movieDir, "Demo Movie (2024).1080p-thumb.jpg")
	unrelatedMKV := filepath.Join(movieDir, "Demo Movie (2024).1080p.mkv")
	for _, p := range []string{oldStrm, oldNFO, oldSub, oldThumb, unrelatedMKV} {
		if err := os.WriteFile(p, []byte("placeholder"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	srcStrm := filepath.Join(tmpDir, "src", "Demo Movie (2024).2160p.strm")
	if err := os.MkdirAll(filepath.Dir(srcStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcStrm, []byte("https://example.invalid/stream/demo-2160p"), 0o644); err != nil {
		t.Fatal(err)
	}

	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    issue327LocalExec{},
		StrmStore:    database,
		HistoryStore: NewDBTransferHistoryStore(database),
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("Movies/Demo Movie (2024)/Demo Movie (2024).2160p.strm")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcStrm,
		DestStorage:   "local",
		DestRoot:      libRoot,
		MediaRelPath:  rel,
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "latest",
		Media:         &domain.MediaInfo{Title: "Demo Movie", Year: "2024", Type: domain.MediaTypeMovie},
		Parsed:        &domain.ParsedMedia{Title: "Demo Movie", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil || !out.Status {
		t.Fatalf("latest 模式整理本地 .strm 失败: out=%+v err=%v", out, err)
	}

	// 旧版 .strm 及其同 stem 伴生应被清理
	for _, gone := range []string{oldStrm, oldNFO, oldSub, oldThumb} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("期望 latest 模式清理旧版 .strm 及伴生 %s，实际 err=%v", gone, err)
		}
	}
	// 本地真实 .mkv 不应被 .strm 的 latest 替换误删
	if _, err := os.Stat(unrelatedMKV); err != nil {
		t.Fatalf("本地 .strm 的 latest 清理不应误删真实视频文件 %s: %v", unrelatedMKV, err)
	}

	// 验证联动删除：写入新版 .strm 的同 stem .nfo/海报/字幕后，移除真实 mkv 与新版 strm，linked_cleanup 应彻底清理残留与空目录
	if err := os.Remove(unrelatedMKV); err != nil {
		t.Fatal(err)
	}
	newNFO := filepath.Join(movieDir, "Demo Movie (2024).2160p.nfo")
	newSub := filepath.Join(movieDir, "Demo Movie (2024).2160p.zh.ass")
	poster := filepath.Join(movieDir, "poster.jpg")
	for _, p := range []string{newNFO, newSub, poster} {
		if err := os.WriteFile(p, []byte("asset"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sidecars := FindSiblingMediaSidecars(out.DestPath, true)
	if len(sidecars) != 2 {
		t.Fatalf("期望 FindSiblingMediaSidecars 命中新版 .strm 的 .nfo 与 .ass，实际=%+v", sidecars)
	}
	for _, sc := range sidecars {
		_ = os.Remove(sc)
	}
	_ = os.Remove(out.DestPath)
	removedDirs := CleanupOrphanLibraryParents(movieDir, []string{filepath.Join(libRoot, "Movies")})
	if len(removedDirs) != 1 || removedDirs[0] != movieDir {
		t.Fatalf("期望删除最后 .strm 后回收含孤立海报的影片目录，实际 removedDirs=%+v", removedDirs)
	}
}
