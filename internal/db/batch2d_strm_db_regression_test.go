package db_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type batch2DStaticResolver struct {
	url string
}

func (r *batch2DStaticResolver) ResolveDirectLink(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	return &domain.CloudDirectLink{URL: r.url, FileSize: 987654}, nil
}
func (r *batch2DStaticResolver) PrewarmDirectLink(_ context.Context, _ domain.CloudLinkRequest) error {
	return nil
}
func (r *batch2DStaticResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

// TestBatch2D_H20R0603_GeneratorBatchVsLifeEventAndRenameOrphan 验证 H20-R06-03：
// 1. Generator 批量扫描（SkipDBWrite:true）与并发 LifeEvent MoveOrRenameStrm 竞争时，
//    flushDBBatches 绝不复活已删旧行，也绝不删除活跃迁移新行；
// 2. 非 sync_clean（incremental）模式下云端同 RemoteFileID 改名，批量提交淘汰旧 DB 行后同步清理旧磁盘 .strm，不留永久孤儿。
func TestBatch2D_H20R0603_GeneratorBatchVsLifeEventAndRenameOrphan(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "h20_r06_03.db")
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	strmRoot := filepath.Join(tmpDir, "strm")
	writer := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		SigningSecret:    "batch2d-r06-03-secret",
		AllowedStrmRoots: []string{strmRoot},
		Store:            d,
	})

	// 场景 1：Generator 扫完 DirA 写盘但未 flushDBBatches 期间，并发 LifeEvent 将同 RemoteFileID 文件移至 DirB
	enteredDirB := make(chan struct{})
	releaseDirB := make(chan struct{})
	var closeEnteredOnce sync.Once

	lister := func(_ context.Context, _ string, _ string, cloudPath string) ([]strm.CloudEntry, error) {
		switch cloudPath {
		case "/media":
			return []strm.CloudEntry{
				{FileID: "cid_a", Name: "DirA", Path: "/media/DirA", IsDir: true},
				{FileID: "cid_b", Name: "DirB", Path: "/media/DirB", IsDir: true},
			}, nil
		case "/media/DirA":
			return []strm.CloudEntry{
				{FileID: "fid_same_1", ParentCID: "cid_a", Name: "Movie.mkv", Path: "/media/DirA/Movie.mkv", PickCode: "pc_same_1", Size: 1024},
			}, nil
		case "/media/DirB":
			closeEnteredOnce.Do(func() { close(enteredDirB) })
			<-releaseDirB
			return nil, nil
		default:
			return nil, nil
		}
	}
	resolver := func(_ context.Context, _ string, _ string) (string, error) { return "0", nil }
	gen := strm.NewGenerator(writer, d, lister, resolver, nil, nil)

	var genErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, genErr = gen.RunSync(ctx, strm.GenerateRequest{
			Mode: strm.GenerateModeIncremental,
			Mappings: []strm.SyncMapping{{
				ID:          "m1",
				StorageSlug: "u115",
				CloudDir:    "/media",
				StrmDir:     strmRoot,
				Enabled:     true,
				AutoSync:    true,
			}},
		})
	}()

	select {
	case <-enteredDirB:
	case <-time.After(5 * time.Second):
		close(releaseDirB)
		t.Fatal("等待 Generator 进入 DirB 超时")
	}

	oldStrm := filepath.Join(strmRoot, "DirA/Movie.strm")
	newRel, err := domain.NewMediaRelPath("DirB/MovieRenamed.mkv")
	if err != nil {
		close(releaseDirB)
		t.Fatal(err)
	}
	newStrm := filepath.Join(strmRoot, "DirB/MovieRenamed.strm")
	if _, err := writer.MoveOrRenameStrm(ctx, oldStrm, strm.WriteInput{
		MediaRelPath:   newRel,
		TargetStrmPath: newStrm,
		StorageSlug:    "u115",
		RemoteFileID:   "fid_same_1",
		PickCode:       "pc_same_1",
		CloudPath:      "/media/DirB/MovieRenamed.mkv",
		FileSize:       1024,
		Source:         "life_event",
		CloudUploaded:  true,
	}, false); err != nil {
		close(releaseDirB)
		t.Fatalf("MoveOrRenameStrm 失败: %v", err)
	}

	close(releaseDirB)
	wg.Wait()
	if genErr != nil {
		t.Fatalf("RunSync 失败: %v", genErr)
	}

	if _, statErr := os.Stat(oldStrm); !os.IsNotExist(statErr) {
		t.Fatalf("盘面 oldStrm 应不存在，实际=%v", statErr)
	}
	if _, statErr := os.Stat(newStrm); statErr != nil {
		t.Fatalf("盘面 newStrm 应存在，实际=%v", statErr)
	}
	recOld, err := d.GetStrmByPath(ctx, oldStrm)
	if err != nil {
		t.Fatal(err)
	}
	recNew, err := d.GetStrmByPath(ctx, newStrm)
	if err != nil {
		t.Fatal(err)
	}
	if recOld != nil || recNew == nil {
		t.Fatalf("并发 flushDBBatches 不得复活旧行或覆盖新行: recOld=%+v recNew=%+v", recOld, recNew)
	}

	// 场景 2：单线程云端改名后执行 incremental 批量扫描 -> 新 .strm 落盘落库，旧 .strm 磁盘与 DB 均被收敛清理
	soloOldStrm := filepath.Join(strmRoot, "Solo/OldSolo.strm")
	soloOldRel, _ := domain.NewMediaRelPath("Solo/OldSolo.mkv")
	if _, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:   soloOldRel,
		TargetStrmPath: soloOldStrm,
		StorageSlug:    "u115",
		RemoteFileID:   "fid_solo",
		PickCode:       "pc_solo",
		CloudPath:      "/media/Solo/OldSolo.mkv",
		FileSize:       2048,
	}); err != nil {
		t.Fatal(err)
	}
	listerRenamed := func(_ context.Context, _ string, _ string, cloudPath string) ([]strm.CloudEntry, error) {
		if cloudPath == "/media/Solo" {
			return []strm.CloudEntry{
				{FileID: "fid_solo", Name: "NewSolo.mkv", Path: "/media/Solo/NewSolo.mkv", PickCode: "pc_solo", Size: 2048},
			}, nil
		}
		return nil, nil
	}
	gen2 := strm.NewGenerator(writer, d, listerRenamed, resolver, nil, nil)
	if _, err := gen2.RunSync(ctx, strm.GenerateRequest{
		Mode: strm.GenerateModeIncremental,
		Mappings: []strm.SyncMapping{{
			ID:          "m2",
			StorageSlug: "u115",
			CloudDir:    "/media/Solo",
			StrmDir:     filepath.Join(strmRoot, "Solo"),
			Enabled:     true,
			AutoSync:    true,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	soloNewStrm := filepath.Join(strmRoot, "Solo/NewSolo.strm")
	if _, err := os.Stat(soloNewStrm); err != nil {
		t.Fatalf("NewSolo.strm 应存在: %v", err)
	}
	if rec, _ := d.GetStrmByPath(ctx, soloNewStrm); rec == nil {
		t.Fatalf("NewSolo.strm DB 记录缺失")
	}
	if soloOldDB, _ := d.GetStrmByPath(ctx, soloOldStrm); soloOldDB != nil {
		t.Fatalf("OldSolo.strm DB 记录应已淘汰: %+v", soloOldDB)
	}
	if _, diskErr := os.Stat(soloOldStrm); !os.IsNotExist(diskErr) {
		t.Fatalf("OldSolo.strm 磁盘文件应同步清理，不得残留孤儿: err=%v", diskErr)
	}
}

// TestBatch2D_H20R0607_EnsurePendingPreservesPermanentFailed 验证 H20-R06-07：
// 确定性损坏已落库为 failed 的条目，在文件未变时增量扫描后必须保持 failed 且不重回 pending 队列；
// 仅当云端文件大小变更（修复重传）时才重置回 pending。
func TestBatch2D_H20R0607_EnsurePendingPreservesPermanentFailed(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "h20_r06_07.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	strmRoot := filepath.Join(tmpDir, "strm")
	writer := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		SigningSecret:    "batch2d-r06-07-secret",
		AllowedStrmRoots: []string{strmRoot},
		Store:            d,
	})

	rel, _ := domain.NewMediaRelPath("Movies/Broken.mkv")
	strmPath := filepath.Join(strmRoot, "Movies/Broken.strm")
	if _, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:   rel,
		TargetStrmPath: strmPath,
		StorageSlug:    "u115",
		RemoteFileID:   "fid_broken_1",
		PickCode:       "pc_broken_1",
		CloudPath:      "/media/Movies/Broken.mkv",
		FileSize:       0,
		Source:         "full_scan",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_broken_1",
		MediaRelPath: rel.String(),
		PickCode:     "pc_broken_1",
		FileSize:     0,
		ProbedSource: "cloud_head",
		ProbeStatus:  "failed",
		LastError:    "云端文件为空（0 字节）",
	}); err != nil {
		t.Fatal(err)
	}

	curSize := int64(0)
	lister := func(_ context.Context, _ string, _ string, cloudPath string) ([]strm.CloudEntry, error) {
		if cloudPath == "/media/Movies" {
			return []strm.CloudEntry{
				{FileID: "fid_broken_1", Name: "Broken.mkv", Path: "/media/Movies/Broken.mkv", PickCode: "pc_broken_1", Size: curSize},
			}, nil
		}
		return nil, nil
	}
	resolver := func(_ context.Context, _ string, _ string) (string, error) { return "0", nil }
	gen := strm.NewGenerator(writer, d, lister, resolver, nil, nil)
	req := strm.GenerateRequest{
		Mode: strm.GenerateModeIncremental,
		Mappings: []strm.SyncMapping{{
			ID:          "m1",
			StorageSlug: "u115",
			CloudDir:    "/media/Movies",
			StrmDir:     filepath.Join(strmRoot, "Movies"),
			Enabled:     true,
			AutoSync:    true,
		}},
	}

	// 1. 文件未变时增量扫描 -> 保持 failed 且不重回 pending 队列
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatal(err)
	}
	miAfter, _ := d.GetStrmMediaInfo(ctx, "u115", "pc_broken_1")
	if miAfter == nil || miAfter.ProbeStatus != "failed" || miAfter.LastError == "" {
		t.Fatalf("未变文件的确定性 failed 不应被重置回 pending: %+v", miAfter)
	}
	pendingList, err := d.ListPendingMediaInfoStrmsForStorages(ctx, []string{"u115"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range pendingList {
		if item.PickCode == "pc_broken_1" {
			t.Fatalf("未变 failed 记录不应重回 pending 队列")
		}
	}

	// 2. 文件大小变化后再次扫描 -> 正常重置为 pending 等待重新探测
	curSize = 4096
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatal(err)
	}
	miChanged, _ := d.GetStrmMediaInfo(ctx, "u115", "pc_broken_1")
	if miChanged == nil || miChanged.ProbeStatus != "pending" || miChanged.FileSize != 4096 {
		t.Fatalf("文件大小变更后应重置为 pending，实际=%+v", miChanged)
	}
}

// TestBatch2D_H20R0608_And_H20R0609_DBBackfill403AndReadyStreamProtection 验证 H20-R06-08 与 H20-R06-09 真实 SQLite DB 闭环：
// 1. CDN HTTP 403 保持 pending 且保留在默认 backfill 队列；
// 2. 已 ready 的多流 MediaInfo 遇到瞬时 502 失败时，绝不清空 media_streams_zst 也不降级状态。
func TestBatch2D_H20R0608_And_H20R0609_DBBackfill403AndReadyStreamProtection(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "probe_db.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// H20-R06-08: 403 保持 pending 且留在默认补全列表
	cdn403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer cdn403.Close()

	rec403 := &domain.StrmRecord{
		StrmPath:     filepath.Join(t.TempDir(), "m403.strm"),
		MediaRelPath: "Movies/M403.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid403",
		PickCode:     "pc403",
		CloudPath:    "/media/M403.mkv",
		FileSize:     123456,
	}
	if err := database.UpsertStrmRecord(ctx, rec403); err != nil {
		t.Fatal(err)
	}
	prober403 := strm.NewMediaInfoProber(database, &batch2DStaticResolver{url: cdn403.URL})
	if _, perr := prober403.BackfillCloudMediaInfo(ctx, rec403); perr == nil {
		t.Fatal("HTTP 403 期望返回探测错误")
	}
	mi403, err := database.GetStrmMediaInfo(ctx, "u115", "pc403")
	if err != nil || mi403 == nil || mi403.ProbeStatus != "pending" {
		t.Fatalf("HTTP 403 期望保持 pending，实际 mi=%+v err=%v", mi403, err)
	}
	if !prober403.IsInProbeBackoff(rec403) {
		t.Fatal("HTTP 403 后应处于退避冷却")
	}
	pend, err := database.ListMediaInfoBackfillStrms(ctx, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	found403 := false
	for _, r := range pend {
		if r.PickCode == "pc403" {
			found403 = true
			break
		}
	}
	if !found403 {
		t.Fatal("HTTP 403 瞬时失败记录应留在默认后台补全列表")
	}

	// H20-R06-09: 瞬时 502 不得清空已 ready 流信息或降级状态
	cdn502 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer cdn502.Close()

	recReady := &domain.StrmRecord{
		StrmPath:     filepath.Join(t.TempDir(), "mwipe.strm"),
		MediaRelPath: "Movies/MWipe.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fidwipe",
		PickCode:     "pcwipe",
		CloudPath:    "/media/MWipe.mkv",
		FileSize:     987654,
	}
	if err := database.UpsertStrmRecord(ctx, recReady); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pcwipe",
		MediaRelPath: recReady.MediaRelPath,
		PickCode:     recReady.PickCode,
		FileSize:     recReady.FileSize,
		Container:    "mkv",
		VideoRange:   "HDR10",
		RuntimeTicks: 6000000000,
		ProbeStatus:  "ready",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160},
			{Index: 1, Type: "Audio", Codec: "eac3"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	prober502 := strm.NewMediaInfoProber(database, &batch2DStaticResolver{url: cdn502.URL})
	if _, perr := prober502.BackfillCloudMediaInfo(ctx, recReady); perr == nil {
		t.Fatal("HTTP 502 期望返回探测错误")
	}
	after, err := database.GetStrmMediaInfo(ctx, "u115", "pcwipe")
	if err != nil || after == nil {
		t.Fatalf("读取缓存失败: %+v err=%v", after, err)
	}
	if after.ProbeStatus != "ready" || len(after.Streams) != 2 || after.Container != "mkv" || after.VideoRange != "HDR10" {
		t.Fatalf("瞬时 502 不得抹除已 ready 流信息或降级状态: %+v", after)
	}
	// 直接调用 DB.UpsertStrmMediaInfo 尝试以空流 pending 覆盖，同样受到 SQL 层防护
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pcwipe",
		MediaRelPath: recReady.MediaRelPath,
		PickCode:     recReady.PickCode,
		ProbeStatus:  "pending",
		LastError:    "transient",
	}); err != nil {
		t.Fatal(err)
	}
	afterDirect, _ := database.GetStrmMediaInfo(ctx, "u115", "pcwipe")
	if afterDirect == nil || afterDirect.ProbeStatus != "ready" || len(afterDirect.Streams) != 2 {
		t.Fatalf("DB SQL 层应阻止空流 pending 覆盖已 ready 缓存: %+v", afterDirect)
	}
	readyCnt, _, _, _ := database.CountStrmRecordMediaInfoStats(ctx)
	if readyCnt != 1 {
		t.Fatalf("strm_record.mediainfo_status 不应被降级，期望 ready=1，实际=%d", readyCnt)
	}
}
