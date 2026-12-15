package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type multiCloudDeleteCall struct {
	StorageSlug  string
	RemoteFileID string
	CloudPath    string
	IsDir        bool
}

type multiCloudCacheDeleteCall struct {
	StorageSlug  string
	RemoteFileID string
}

type multiCloudSpyExec struct {
	mu          sync.Mutex
	uploadRes   *CloudUploadResult
	deleteCalls []multiCloudDeleteCall
}

func (m *multiCloudSpyExec) UploadToCloud(_ context.Context, _, _, targetCloudPath string) (*CloudUploadResult, error) {
	cp := *m.uploadRes
	if cp.CloudPath == "" {
		cp.CloudPath = targetCloudPath
	}
	return &cp, nil
}
func (m *multiCloudSpyExec) RenameCloudFile(context.Context, string, string, string) error { return nil }
func (m *multiCloudSpyExec) MoveCloudFile(_ context.Context, _, fid, dir string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: fid, CloudPath: dir}, nil
}
func (m *multiCloudSpyExec) StatCloudPath(context.Context, string, string) (*CloudFileStat, error) {
	return nil, nil
}
func (m *multiCloudSpyExec) DeleteCloudFile(_ context.Context, storageSlug, remoteFileID, cloudPath string, isDir bool) error {
	m.mu.Lock()
	m.deleteCalls = append(m.deleteCalls, multiCloudDeleteCall{
		StorageSlug:  storageSlug,
		RemoteFileID: remoteFileID,
		CloudPath:    cloudPath,
		IsDir:        isDir,
	})
	m.mu.Unlock()
	return nil
}

type multiCloudCacheSpyStore struct {
	*reorgMockStrmStore
	mu         sync.Mutex
	cacheDels  []multiCloudCacheDeleteCall
}

func (s *multiCloudCacheSpyStore) DeleteCloudFileCache(_ context.Context, storageSlug, remoteFileID string) error {
	s.mu.Lock()
	s.cacheDels = append(s.cacheDels, multiCloudCacheDeleteCall{
		StorageSlug:  storageSlug,
		RemoteFileID: remoteFileID,
	})
	s.mu.Unlock()
	return nil
}

// TestCrossCloudUpgradeCleanupRoutesToOldStorageAndPreservesIsDir 验证：
// 1. u115 -> u139 同云端路径迁移时，不把旧 u115 RemoteFileID 错赋给新 u139 ReplaceCloudFileID，且正确按 u115 路由删旧云与清缓存；
// 2. u139 -> local 跨存储重新整理时，按 u139 路由删除旧云端目标（含 BDMV 目录 IsDir=true）并清理 u139 缓存。
func TestCrossCloudUpgradeCleanupRoutesToOldStorageAndPreservesIsDir(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	rawDir := filepath.Join(tmpDir, "raw")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(rawDir, "Demo.2025.2160p.mkv")
	if err := os.WriteFile(srcFile, []byte("video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := domain.NewMediaRelPath("电影/Demo (2025)/Demo (2025).mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 场景 A：旧目标在 u115，新目标在 u139，且云端相对路径完全相同
	spyA := &multiCloudSpyExec{
		uploadRes: &CloudUploadResult{
			RemoteFileID: "u139_new_fid",
			PickCode:     "u139_new_pc",
			Rapid:        true,
			FileSize:     13,
		},
	}
	storeA := &multiCloudCacheSpyStore{reorgMockStrmStore: newReorgMockStrmStore()}
	tcA := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:  &reorgLocalExec{},
		CloudExec:  spyA,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  storeA,
	})
	defer tcA.Close()

	outA, err := tcA.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalUpload115,
		SrcStorage:    "local",
		SrcPath:       srcFile,
		DestStorage:   "u139",
		StorageSlug:   "u139",
		MediaRelPath:  rel,
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				Dest:         "/media/电影/Demo (2025)/Demo (2025).mkv",
				DestStorage:  "u115",
				RemoteFileID: "u115_old_fid",
				CloudPath:    "/media/电影/Demo (2025)/Demo (2025).mkv",
			},
		},
	})
	if err != nil || !outA.Status {
		t.Fatalf("场景 A 整理失败: err=%v out=%+v", err, outA)
	}
	if len(spyA.deleteCalls) != 1 {
		t.Fatalf("场景 A 应仅向旧云 u115 发起 1 次删除，实际=%+v", spyA.deleteCalls)
	}
	if spyA.deleteCalls[0].StorageSlug != "u115" || spyA.deleteCalls[0].RemoteFileID != "u115_old_fid" {
		t.Fatalf("场景 A 删旧路由错误: %+v", spyA.deleteCalls[0])
	}
	if len(storeA.cacheDels) != 1 || storeA.cacheDels[0].StorageSlug != "u115" || storeA.cacheDels[0].RemoteFileID != "u115_old_fid" {
		t.Fatalf("场景 A 清旧云缓存路由错误: %+v", storeA.cacheDels)
	}

	// 场景 B：旧目标为 u139 云端 BDMV 目录，新目标落本地 local
	spyB := &multiCloudSpyExec{uploadRes: &CloudUploadResult{}}
	storeB := &multiCloudCacheSpyStore{reorgMockStrmStore: newReorgMockStrmStore()}
	tcB := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "localB"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strmB"),
		},
		LocalExec:  &reorgLocalExec{},
		CloudExec:  spyB,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  storeB,
	})
	defer tcB.Close()

	outB, err := tcB.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       srcFile,
		DestStorage:   "local",
		MediaRelPath:  rel,
		ReplaceReason: "reorganize",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				Dest:         "/media/电影/Demo (2025)",
				DestStorage:  "u139",
				RemoteFileID: "u139_bdmv_dir_fid",
				CloudPath:    "/media/电影/Demo (2025)",
				IsDir:        true,
			},
		},
	})
	if err != nil || !outB.Status {
		t.Fatalf("场景 B 整理失败: err=%v out=%+v", err, outB)
	}
	if len(spyB.deleteCalls) != 1 {
		t.Fatalf("场景 B 应向 u139 发起 1 次删旧，实际=%+v", spyB.deleteCalls)
	}
	gotB := spyB.deleteCalls[0]
	if gotB.StorageSlug != "u139" || gotB.RemoteFileID != "u139_bdmv_dir_fid" || !gotB.IsDir {
		t.Fatalf("场景 B 删旧路由或 isDir 不符预期: %+v", gotB)
	}
	if len(storeB.cacheDels) != 1 || storeB.cacheDels[0].StorageSlug != "u139" {
		t.Fatalf("场景 B 清缓存存储域应为 u139，实际=%+v", storeB.cacheDels)
	}
}

type blockingProgressCloudExec struct {
	mu          sync.Mutex
	callCount   int
	firstStart  chan struct{}
	firstUnblk  chan struct{}
	secondStart chan struct{}
	secondUnblk chan struct{}
}

func (b *blockingProgressCloudExec) UploadToCloud(context.Context, string, string, string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: "f1", PickCode: "p1", Rapid: true}, nil
}
func (b *blockingProgressCloudExec) RenameCloudFile(context.Context, string, string, string) error {
	return nil
}
func (b *blockingProgressCloudExec) MoveCloudFile(context.Context, string, string, string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}
func (b *blockingProgressCloudExec) UploadToCloudWithOptions(ctx context.Context, _, _, targetCloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		return &CloudUploadResult{NeedUpload: true}, nil
	}
	b.mu.Lock()
	b.callCount++
	n := b.callCount
	b.mu.Unlock()
	if n == 1 {
		close(b.firstStart)
		select {
		case <-b.firstUnblk:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &CloudUploadResult{RemoteFileID: "fid1", PickCode: "pc1", CloudPath: targetCloudPath, FileSize: 10}, nil
	}
	close(b.secondStart)
	select {
	case <-b.secondUnblk:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &CloudUploadResult{RemoteFileID: "fid2", PickCode: "pc2", CloudPath: targetCloudPath, FileSize: 10}, nil
}

// TestAsyncUploadDeferOrderKeepsQueuedSuccessorTracked 验证 runAsyncCloud115Upload 先 trackEnd 后 unlock，
// 确保同一 MediaRelPath 排队的后续任务不会被前一个异步协程退出时误删 active/controls 状态。
func TestAsyncUploadDeferOrderKeepsQueuedSuccessorTracked(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "AsyncRace.S01E01.mkv")
	if err := os.WriteFile(srcFile, []byte("async-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("剧集/AsyncRace (2025)/Season 01/AsyncRace - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	exec := &blockingProgressCloudExec{
		firstStart:  make(chan struct{}),
		firstUnblk:  make(chan struct{}),
		secondStart: make(chan struct{}),
		secondUnblk: make(chan struct{}),
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:  exec,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  newReorgMockStrmStore(),
		UploadPolicy: &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
			MaxUploadTasks:     2,
		},
	})
	defer tc.Close()

	firstDone := make(chan struct{})
	out1, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
		OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
			close(firstDone)
		},
	})
	if err != nil || !out1.Queued {
		t.Fatalf("首个异步任务应入队: err=%v out=%+v", err, out1)
	}
	<-exec.firstStart

	// 启动第二个同路径任务：它将阻塞在 PathMutex 上等待第一个任务解锁
	secondQueued := make(chan *TransferOutcome, 1)
	secondErr := make(chan error, 1)
	go func() {
		o, e := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalUpload115,
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			MediaRelPath: rel,
			AsyncUpload:  true,
		})
		secondQueued <- o
		secondErr <- e
	}()

	time.Sleep(40 * time.Millisecond)
	close(exec.firstUnblk)
	<-firstDone

	select {
	case e := <-secondErr:
		o := <-secondQueued
		if e != nil || o == nil || !o.Queued {
			t.Fatalf("第二个同路径异步任务应成功入队: err=%v out=%+v", e, o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待第二个异步任务入队超时")
	}

	<-exec.secondStart
	// 关键断言：第二个任务此时必须仍在活跃队列与控制表中（未被第一个协程的 defer 误删）
	q := tc.ActiveTasks()
	if len(q) != 1 || q[0].Key != rel.String() {
		t.Fatalf("第二个异步任务应保持在队列中，实际=%+v", q)
	}
	if !tc.CancelTask(rel.String()) {
		t.Fatalf("第二个异步任务应可被正常取消（说明 controls 未被误删）")
	}
	close(exec.secondUnblk)
}

// TestHandleIngestEventMatchesDefaultSeasonZeroWithoutSubscribeID 验证无 SubscribeID 入库回消时，
// 存量 Season==0（非显式 SP）的剧集订阅可被 Season==1 入库事件正确匹配并回消。
func TestHandleIngestEventMatchesDefaultSeasonZeroWithoutSubscribeID(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sub_season0.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "无季号默认第一季番剧",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       334455,
		Season:       0,
		TotalEpisode: 12,
		LackEpisode:  12,
		State:        SubscribeStateRunning,
	})
	if err != nil || subID <= 0 {
		t.Fatalf("创建订阅失败: id=%d err=%v", subID, err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		TransferID: 9001,
		TMDBID:     334455,
		Season:     1,
		Episodes:   []int{1, 2},
	}); err != nil {
		t.Fatalf("HandleIngestEvent 失败: %v", err)
	}

	updated, err := repo.GetSubscribe(ctx, subID)
	if err != nil || updated == nil {
		t.Fatalf("回读订阅失败: %v", err)
	}
	if updated.LackEpisode != 10 {
		t.Fatalf("期望回消 2 集后 LackEpisode=10，实际=%d（说明 Season==0 订阅未命中回消）", updated.LackEpisode)
	}
}
