package chain

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
)

type gy1aCloudFile struct {
	id    string
	path  string
	size  int64
	isDir bool
}

type gy1aCloudExec struct {
	mu                     sync.Mutex
	filesByID              map[string]*gy1aCloudFile
	uploadCalls            int
	lastUploadStorage      string
	uploadErr              error
	uploadResult           *CloudUploadResult
	moveCalls              int
	renameCalls            int
	deleteCalls            []string
	failBackupRename       bool
	failDeleteFileID       string
	deletedCacheFileIDs    []string
}

func newGY1ACloudExec(initial ...gy1aCloudFile) *gy1aCloudExec {
	m := make(map[string]*gy1aCloudFile, len(initial))
	for _, f := range initial {
		cp := f
		cp.path = path.Clean("/" + strings.TrimLeft(cp.path, "/"))
		m[cp.id] = &cp
	}
	return &gy1aCloudExec{filesByID: m}
}

func (e *gy1aCloudExec) findByPathLocked(cloudPath string) *gy1aCloudFile {
	norm := path.Clean("/" + strings.TrimLeft(cloudPath, "/"))
	for _, f := range e.filesByID {
		if f.path == norm {
			return f
		}
	}
	return nil
}

func (e *gy1aCloudExec) StatCloudPath(_ context.Context, _ string, cloudPath string) (*CloudFileStat, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.findByPathLocked(cloudPath); f != nil {
		return &CloudFileStat{
			RemoteFileID: f.id,
			Size:         f.size,
			IsDir:        f.isDir,
		}, nil
	}
	return nil, errors.New("not found")
}

func (e *gy1aCloudExec) DeleteCloudFile(_ context.Context, _ string, remoteFileID, _ string, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deleteCalls = append(e.deleteCalls, remoteFileID)
	if e.failDeleteFileID != "" && remoteFileID == e.failDeleteFileID {
		return errors.New("simulated delete failure")
	}
	delete(e.filesByID, remoteFileID)
	return nil
}

func (e *gy1aCloudExec) UploadToCloud(ctx context.Context, storageSlug, localPath, targetCloudPath string) (*CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, storageSlug, localPath, targetCloudPath, CloudUploadOptions{})
}

func (e *gy1aCloudExec) UploadToCloudWithOptions(_ context.Context, storageSlug, _ string, targetCloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uploadCalls++
	e.lastUploadStorage = storageSlug
	if e.uploadErr != nil {
		return nil, e.uploadErr
	}
	norm := path.Clean("/" + strings.TrimLeft(targetCloudPath, "/"))
	if opts.RapidOnly {
		fid := "fid-rapid-1"
		if e.uploadResult != nil && e.uploadResult.RemoteFileID != "" {
			fid = e.uploadResult.RemoteFileID
		}
		e.filesByID[fid] = &gy1aCloudFile{id: fid, path: norm, size: 128}
		return &CloudUploadResult{
			RemoteFileID: fid,
			CloudPath:    norm,
			FileSize:     128,
			Rapid:        true,
		}, nil
	}
	if e.uploadResult != nil {
		fid := e.uploadResult.RemoteFileID
		e.filesByID[fid] = &gy1aCloudFile{id: fid, path: norm, size: e.uploadResult.FileSize}
		cp := *e.uploadResult
		if cp.CloudPath == "" {
			cp.CloudPath = norm
		}
		return &cp, nil
	}
	fid := "fid-upload-1"
	e.filesByID[fid] = &gy1aCloudFile{id: fid, path: norm, size: 128}
	return &CloudUploadResult{
		RemoteFileID: fid,
		CloudPath:    norm,
		FileSize:     128,
	}, nil
}

func (e *gy1aCloudExec) RenameCloudFile(_ context.Context, _ string, remoteFileID, newFileName string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.renameCalls++
	if e.failBackupRename && strings.HasPrefix(newFileName, ".mp_bak_") {
		return errors.New("backup rename rejected")
	}
	f, ok := e.filesByID[remoteFileID]
	if !ok {
		return errors.New("not found")
	}
	f.path = path.Join(path.Dir(f.path), newFileName)
	return nil
}

func (e *gy1aCloudExec) MoveCloudFile(_ context.Context, _ string, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.moveCalls++
	f, ok := e.filesByID[remoteFileID]
	if !ok {
		return nil, errors.New("not found")
	}
	normDir := path.Clean("/" + strings.TrimLeft(targetCloudDir, "/"))
	f.path = path.Join(normDir, path.Base(f.path))
	return &CloudUploadResult{
		RemoteFileID: f.id,
		CloudPath:    f.path,
		FileSize:     f.size,
	}, nil
}

type gy1aLocalExec struct {
	mu    sync.Mutex
	calls []string
}

func (l *gy1aLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, mode TransferMode) error {
	l.mu.Lock()
	l.calls = append(l.calls, string(mode)+":"+srcPath+"->"+destPath)
	l.mu.Unlock()
	return nil
}

type gy1aHistoryStore struct {
	mu      sync.Mutex
	err     error
	records []*TransferHistoryRecord
}

func (h *gy1aHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return 0, h.err
	}
	cp := *rec
	h.records = append(h.records, &cp)
	return int64(len(h.records)), nil
}

type gy1aStrmWriter struct {
	mu     sync.Mutex
	err    error
	writes int
}

func (w *gy1aStrmWriter) WriteAtomicStrm(_ context.Context, strmPath string, _ *domain.StrmRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.writes++
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("http://example.invalid/strm\n"), 0o644)
}

type gy1aStrmStore struct {
	domain.StrmMetaStore
	mu             sync.Mutex
	upsertErr      error
	records        map[string]*domain.StrmRecord
	deletedCaches  []string
}

func (s *gy1aStrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upsertErr != nil {
		return s.upsertErr
	}
	if s.records == nil {
		s.records = make(map[string]*domain.StrmRecord)
	}
	cp := *rec
	s.records[rec.StrmPath] = &cp
	return nil
}

func (s *gy1aStrmStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return nil
}

func (s *gy1aStrmStore) GetStrmByPath(_ context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records[strmPath], nil
}

func (s *gy1aStrmStore) DeleteCloudFileCache(_ context.Context, storageSlug, remoteFileID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletedCaches = append(s.deletedCaches, storageSlug+":"+remoteFileID)
	return nil
}

// TestGY1A_GY01_GuangyaUploadAndRapidModesRouteToCloudAndRejectNonLocalSrc 验证：
// 1) upload_guangya / rapid_guangya / upload_115+StorageSlug=guangya 均进入云上传管线而非本地复制；
// 2) 非 local 源存储搭配 upload_guangya / rapid_guangya 在前置合法矩阵即被 Fail-Closed 拒绝，绝不落入 LocalExec。
func TestGY1A_GY01_GuangyaUploadAndRapidModesRouteToCloudAndRejectNonLocalSrc(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Dune.2024.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("guangya-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}

	cloud := newGY1ACloudExec()
	localExec := &gy1aLocalExec{}
	hist := &gy1aHistoryStore{}
	strmWriter := &gy1aStrmWriter{}
	strmStore := &gy1aStrmStore{}
	bus := eventbus.New(8)
	defer bus.Close()

	var (
		evMu      sync.Mutex
		evRecords []TransferCompleteEventPayload
	)
	bus.Subscribe(domain.EventTransferComplete, func(_ context.Context, ev domain.Event) {
		if payload, ok := ev.Payload.(TransferCompleteEventPayload); ok {
			evMu.Lock()
			evRecords = append(evRecords, payload)
			evMu.Unlock()
		}
	})

	pol := domain.DefaultCloud115UploadPolicy()
	pol.CheckInstantUpload = false
	pol.NonRapidStrategy = domain.NonRapidDirect

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local_lib"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:    localExec,
		CloudExec:    cloud,
		StrmWriter:   strmWriter,
		StrmStore:    strmStore,
		HistoryStore: hist,
		Events:       bus,
		UploadPolicy: &pol,
	})
	defer tc.Close()

	// 1. upload_guangya 正常本地->光鸭上传
	out1, err1 := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "guangya",
		StorageSlug:  "guangya",
		Mode:         TransferModeLocalUploadGuangya,
		MediaRelPath: rel,
	})
	if err1 != nil || out1 == nil || !out1.Status || !out1.CloudUploaded {
		t.Fatalf("upload_guangya 应走云端上传成功，实际 out=%+v err=%v", out1, err1)
	}
	if out1.ActualMode != TransferModeLocalUploadGuangya || out1.DestStorage != "guangya" || out1.CloudPath != "/media/Dune (2024)/Dune (2024).mkv" {
		t.Fatalf("upload_guangya 返回元数据异常: %+v", out1)
	}

	// 2. rapid_guangya 正常本地->光鸭秒传
	out2, err2 := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "guangya",
		StorageSlug:  "guangya",
		Mode:         TransferModeLocalRapidGuangya,
		MediaRelPath: rel,
	})
	if err2 != nil || out2 == nil || !out2.Status || !out2.CloudUploaded || !out2.Rapid {
		t.Fatalf("rapid_guangya 应走光鸭秒传成功，实际 out=%+v err=%v", out2, err2)
	}
	if out2.ActualMode != TransferModeLocalRapidGuangya || out2.DestStorage != "guangya" {
		t.Fatalf("rapid_guangya 返回模式异常: %+v", out2)
	}

	// 3. upload_115 + StorageSlug=guangya 经规范化后同样走光鸭云端上传
	out3, err3 := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "guangya",
		StorageSlug:  "guangya",
		Mode:         TransferModeLocalUpload115,
		MediaRelPath: rel,
	})
	if err3 != nil || out3 == nil || !out3.Status || !out3.CloudUploaded || out3.ActualMode != TransferModeLocalUploadGuangya {
		t.Fatalf("upload_115+guangya 应归一化为 upload_guangya 并上传光鸭，实际 out=%+v err=%v", out3, err3)
	}

	// 4. 伪造云盘源存储 SrcStorage=guangya / u115 搭配 upload_guangya / rapid_guangya 必须被前置矩阵拒绝
	for _, tcCase := range []struct {
		srcStorage string
		mode       TransferMode
	}{
		{"guangya", TransferModeLocalUploadGuangya},
		{"guangya", TransferModeLocalRapidGuangya},
		{"u115", TransferModeLocalUploadGuangya},
		{"u115", TransferModeLocalRapidGuangya},
	} {
		outBad, errBad := tc.Execute(ctx, TransferTask{
			SrcStorage:   tcCase.srcStorage,
			SrcPath:      srcFile,
			DestStorage:  "guangya",
			StorageSlug:  "guangya",
			Mode:         tcCase.mode,
			MediaRelPath: rel,
		})
		if errBad == nil || (outBad != nil && outBad.Status) {
			t.Fatalf("非 local 源(%s)+%s 必须被拒绝，实际 out=%+v err=%v", tcCase.srcStorage, tcCase.mode, outBad, errBad)
		}
		if !strings.Contains(errBad.Error(), "要求源存储为 local") {
			t.Fatalf("期望命中源存储矩阵拒绝错误，实际=%v", errBad)
		}
	}

	if len(localExec.calls) != 0 {
		t.Fatalf("任何光鸭上传/拒绝用例均不得触发 LocalExec，实际=%v", localExec.calls)
	}
	if cloud.uploadCalls != 3 || cloud.lastUploadStorage != "guangya" {
		t.Fatalf("期望触发 3 次光鸭云上传，实际 calls=%d storage=%s", cloud.uploadCalls, cloud.lastUploadStorage)
	}
	if strmWriter.writes != 3 {
		t.Fatalf("期望写入 3 次 STRM，实际=%d", strmWriter.writes)
	}
	for i := 0; i < 3; i++ {
		if hist.records[i].DestStorage != "guangya" {
			t.Fatalf("第 %d 条成功历史 DestStorage 应为 guangya，实际=%s", i, hist.records[i].DestStorage)
		}
	}
}

// TestGY1A_GY52_CloudUploadPostCommitFailureRollsBackBackupAndCleansPartial 验证覆盖上传后
// STRM 写盘、strm_record 持久化、历史写库任一失败时，均会删除未提交新云文件并把 .mp_bak_* 还原回原名；
// 若删除未提交新文件失败则先改名隔离再还原旧目标。
func TestGY1A_GY52_CloudUploadPostCommitFailureRollsBackBackupAndCleansPartial(t *testing.T) {
	ctx := context.Background()
	rel, err := domain.NewMediaRelPath("Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	targetCloudPath := "/media/Dune (2024)/Dune (2024).mkv"

	cases := []struct {
		name             string
		strmErr          error
		storeErr         error
		histErr          error
		failDeleteNewFID bool
	}{
		{name: "strm_write_failed", strmErr: errors.New("disk full")},
		{name: "strm_store_failed", storeErr: errors.New("db locked")},
		{name: "history_insert_failed", histErr: errors.New("history insert failed")},
		{name: "strm_write_failed_delete_new_fallback_quarantine", strmErr: errors.New("disk full"), failDeleteNewFID: true},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			srcFile := filepath.Join(tmpDir, "Dune.2024.2160p.mkv")
			if err := os.WriteFile(srcFile, []byte("new-4k-payload"), 0o644); err != nil {
				t.Fatal(err)
			}

			cloud := newGY1ACloudExec(gy1aCloudFile{
				id:   "fid-old-target",
				path: targetCloudPath,
				size: 100,
			})
			cloud.uploadResult = &CloudUploadResult{
				RemoteFileID: "fid-new-uncommitted",
				CloudPath:    targetCloudPath,
				FileSize:     14,
			}
			if tcCase.failDeleteNewFID {
				cloud.failDeleteFileID = "fid-new-uncommitted"
			}

			pol := domain.DefaultCloud115UploadPolicy()
			pol.CheckInstantUpload = false
			pol.NonRapidStrategy = domain.NonRapidDirect

			strmStore := &gy1aStrmStore{upsertErr: tcCase.storeErr}
			tc := NewTransferChain(TransferChainDeps{
				Projector: domain.PathProjector{
					CloudRoot: "/media",
					StrmRoot:  filepath.Join(tmpDir, "strm"),
				},
				CloudExec:    cloud,
				StrmWriter:   &gy1aStrmWriter{err: tcCase.strmErr},
				StrmStore:    strmStore,
				HistoryStore: &gy1aHistoryStore{err: tcCase.histErr},
				UploadPolicy: &pol,
			})
			defer tc.Close()

			out, execErr := tc.Execute(ctx, TransferTask{
				SrcStorage:    "local",
				SrcPath:       srcFile,
				DestStorage:   "guangya",
				StorageSlug:   "guangya",
				Mode:          TransferModeLocalUploadGuangya,
				OverwriteMode: "always",
				MediaRelPath:  rel,
			})
			if execErr == nil || out == nil || out.Status {
				t.Fatalf("期望后置提交失败返回错误，实际 out=%+v err=%v", out, execErr)
			}

			cloud.mu.Lock()
			oldFile := cloud.filesByID["fid-old-target"]
			newFile := cloud.filesByID["fid-new-uncommitted"]
			cloud.mu.Unlock()

			if oldFile == nil || oldFile.path != targetCloudPath {
				t.Fatalf("旧目标备份应已恢复回正式路径 %s，实际=%+v", targetCloudPath, oldFile)
			}
			if tcCase.failDeleteNewFID {
				if newFile == nil || !strings.HasPrefix(path.Base(newFile.path), ".mp_failed_") {
					t.Fatalf("删除新文件失败时应将其改名隔离为 .mp_failed_* 让出正式路径，实际=%+v", newFile)
				}
			} else {
				if newFile != nil {
					t.Fatalf("未提交的新上传文件应已删除，实际残留=%+v", newFile)
				}
			}
		})
	}
}

// TestGY1A_GY53_CloudMoveFromRootRollbackRestoresFileAndBackup 验证位于云盘根目录 "/" 的主文件与伴生文件
// 在 cloud_rename_move 覆盖失败回滚时，能够完整移回 "/" 并恢复原名，同时还原旧目标 .mp_bak_* 备份。
func TestGY1A_GY53_CloudMoveFromRootRollbackRestoresFileAndBackup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	rel, err := domain.NewMediaRelPath("Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	targetCloudPath := "/media/Dune (2024)/Dune (2024).mkv"
	cloud := newGY1ACloudExec(
		gy1aCloudFile{id: "fid-root-src", path: "/Dune.2024.raw.mkv", size: 2048},
		gy1aCloudFile{id: "fid-root-sub", path: "/Dune.2024.raw.chs.ass", size: 128},
		gy1aCloudFile{id: "fid-old-dest", path: targetCloudPath, size: 1024},
	)

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:    cloud,
		StrmWriter:   &gy1aStrmWriter{err: errors.New("disk full")},
		StrmStore:    &gy1aStrmStore{},
		HistoryStore: &gy1aHistoryStore{},
	})
	defer tc.Close()

	out, execErr := tc.Execute(ctx, TransferTask{
		SrcStorage:      "guangya",
		SrcPath:         "/Dune.2024.raw.mkv",
		SrcRemoteFileID: "fid-root-src",
		DestStorage:     "guangya",
		StorageSlug:     "guangya",
		Mode:            TransferModeCloud115Move,
		OverwriteMode:   "always",
		MediaRelPath:    rel,
		CompanionFiles: []CompanionFile{
			{
				SrcPath:      "/Dune.2024.raw.chs.ass",
				RemoteFileID: "fid-root-sub",
				TargetName:   "Dune (2024).chs.ass",
			},
		},
	})
	if execErr == nil || out == nil || out.Status {
		t.Fatalf("STRM 写入失败应返回错误，实际 out=%+v err=%v", out, execErr)
	}

	cloud.mu.Lock()
	srcFinalPath := cloud.filesByID["fid-root-src"].path
	subFinalPath := cloud.filesByID["fid-root-sub"].path
	oldFinalPath := cloud.filesByID["fid-old-dest"].path
	cloud.mu.Unlock()

	if srcFinalPath != "/Dune.2024.raw.mkv" {
		t.Fatalf("根目录源主文件回滚后应恢复至 /Dune.2024.raw.mkv，实际=%s", srcFinalPath)
	}
	if subFinalPath != "/Dune.2024.raw.chs.ass" {
		t.Fatalf("根目录伴生字幕回滚后应恢复至 /Dune.2024.raw.chs.ass，实际=%s", subFinalPath)
	}
	if oldFinalPath != targetCloudPath {
		t.Fatalf("旧目标 .mp_bak_* 备份应已还原回 %s，实际=%s", targetCloudPath, oldFinalPath)
	}
}

// TestGY1A_GY55_CloudMoveBackupRenameFailDeletesReplaceCloudFileID 验证云内覆盖移动在备份改名失败、
// 记下 ReplaceCloudFileID 后，主文件移动与 STRM/历史成功落盘时必须删除旧文件 ID 并清理缓存。
func TestGY1A_GY55_CloudMoveBackupRenameFailDeletesReplaceCloudFileID(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	rel, err := domain.NewMediaRelPath("Interstellar (2014)/Interstellar (2014).mkv")
	if err != nil {
		t.Fatal(err)
	}
	targetCloudPath := "/media/Interstellar (2014)/Interstellar (2014).mkv"
	cloud := newGY1ACloudExec(
		gy1aCloudFile{id: "fid-src-new", path: "/inbox/Interstellar.2014.mkv", size: 4096},
		gy1aCloudFile{id: "fid-old-111", path: targetCloudPath, size: 1024},
	)
	cloud.failBackupRename = true
	strmStore := &gy1aStrmStore{}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:    cloud,
		StrmWriter:   &gy1aStrmWriter{},
		StrmStore:    strmStore,
		HistoryStore: &gy1aHistoryStore{},
	})
	defer tc.Close()

	out, execErr := tc.Execute(ctx, TransferTask{
		SrcStorage:      "guangya",
		SrcPath:         "/inbox/Interstellar.2014.mkv",
		SrcRemoteFileID: "fid-src-new",
		DestStorage:     "guangya",
		StorageSlug:     "guangya",
		Mode:            TransferModeCloud115Move,
		OverwriteMode:   "always",
		MediaRelPath:    rel,
	})
	if execErr != nil || out == nil || !out.Status {
		t.Fatalf("备份改名失败但主移动成功时应完成整理，实际 out=%+v err=%v", out, execErr)
	}

	cloud.mu.Lock()
	deletedIDs := append([]string(nil), cloud.deleteCalls...)
	_, oldStillExists := cloud.filesByID["fid-old-111"]
	_, newStillExists := cloud.filesByID["fid-src-new"]
	cloud.mu.Unlock()

	if oldStillExists || len(deletedIDs) != 1 || deletedIDs[0] != "fid-old-111" {
		t.Fatalf("应清理旧目标 ReplaceCloudFileID=fid-old-111，实际 deleted=%v oldStillExists=%v", deletedIDs, oldStillExists)
	}
	if !newStillExists {
		t.Fatalf("新移动主文件 fid-src-new 不得被误删")
	}
	strmStore.mu.Lock()
	caches := append([]string(nil), strmStore.deletedCaches...)
	strmStore.mu.Unlock()
	if len(caches) != 1 || caches[0] != "guangya:fid-old-111" {
		t.Fatalf("应同步清理旧文件 cloud_file_cache，实际=%v", caches)
	}
}

// TestGY1A_GY56_CloudMoveRejectsMismatchedSrcRemoteFileID 验证直接调用 TransferChain.Execute 执行云内移动时，
// 若传入的 SrcRemoteFileID 与 SrcPath 在云端的真实 FileID 不一致，必须直接拒绝且不执行任何改名或移动。
func TestGY1A_GY56_CloudMoveRejectsMismatchedSrcRemoteFileID(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	rel, err := domain.NewMediaRelPath("Interstellar (2014)/Interstellar (2014).mkv")
	if err != nil {
		t.Fatal(err)
	}
	cloud := newGY1ACloudExec(
		gy1aCloudFile{id: "fid-A", path: "/src/A.2026.mkv", size: 2048},
		gy1aCloudFile{id: "fid-B", path: "/other/Unrelated.Personal.mkv", size: 9999},
	)

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:    cloud,
		StrmWriter:   &gy1aStrmWriter{},
		StrmStore:    &gy1aStrmStore{},
		HistoryStore: &gy1aHistoryStore{},
	})
	defer tc.Close()

	out, execErr := tc.Execute(ctx, TransferTask{
		SrcStorage:      "guangya",
		SrcPath:         "/src/A.2026.mkv",
		SrcRemoteFileID: "fid-B",
		DestStorage:     "guangya",
		StorageSlug:     "guangya",
		Mode:            TransferModeCloud115Move,
		MediaRelPath:    rel,
	})
	if execErr == nil || (out != nil && out.Status) {
		t.Fatalf("SrcRemoteFileID 与 SrcPath 实际 ID 不一致时必须拒绝移动，实际 out=%+v err=%v", out, execErr)
	}
	if !strings.Contains(execErr.Error(), "文件 ID 与路径不一致") {
		t.Fatalf("期望返回文件 ID 与路径不一致错误，实际=%v", execErr)
	}

	cloud.mu.Lock()
	renameCalls := cloud.renameCalls
	moveCalls := cloud.moveCalls
	pathA := cloud.filesByID["fid-A"].path
	pathB := cloud.filesByID["fid-B"].path
	cloud.mu.Unlock()

	if renameCalls != 0 || moveCalls != 0 {
		t.Fatalf("被拦截后绝不允许发起改名或移动，实际 rename=%d move=%d", renameCalls, moveCalls)
	}
	if pathA != "/src/A.2026.mkv" || pathB != "/other/Unrelated.Personal.mkv" {
		t.Fatalf("文件 A 与无关文件 B 均应保持原位，实际 A=%s B=%s", pathA, pathB)
	}
}

// TestGY1A_GY01_CloudUploadModesRejectLocalOrUnknownDestStorage 验证：
// 1) normalizeCloudTransferMode 面对 "local" 或未知非云标识时绝不静默降级为 upload_115；
// 2) SrcStorage="local" 搭配 DestStorage="local" / "unknown_cloud" 或 StorageSlug="local"/"unknown_cloud"
//    执行 upload_guangya / rapid_guangya 时，在 normalizeCloudTransferMode 之前即 Fail-Closed 拒绝，
//    绝不调用 CloudExec/LocalExec，且绝不写入 mode=upload_115 的脏历史。
func TestGY1A_GY01_CloudUploadModesRejectLocalOrUnknownDestStorage(t *testing.T) {
	// 1. 单元测试 normalizeCloudTransferMode 绝不对非云 slug 降级为 upload_115
	for _, nonCloud := range []string{"", "local", "LOCAL", "unknown_cloud", "webdav"} {
		if got := normalizeCloudTransferMode(TransferModeLocalUploadGuangya, nonCloud); got != TransferModeLocalUploadGuangya {
			t.Fatalf("normalizeCloudTransferMode(upload_guangya, %q) 不应降级，实际=%s", nonCloud, got)
		}
		if got := normalizeCloudTransferMode(TransferModeLocalRapidGuangya, nonCloud); got != TransferModeLocalRapidGuangya {
			t.Fatalf("normalizeCloudTransferMode(rapid_guangya, %q) 不应降级，实际=%s", nonCloud, got)
		}
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Dune.2024.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}

	cloud := newGY1ACloudExec()
	localExec := &gy1aLocalExec{}
	hist := &gy1aHistoryStore{}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local_lib"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:    localExec,
		CloudExec:    cloud,
		StrmWriter:   &gy1aStrmWriter{},
		StrmStore:    &gy1aStrmStore{},
		HistoryStore: hist,
	})
	defer tc.Close()

	badCases := []struct {
		name        string
		destStorage string
		storageSlug string
		mode        TransferMode
	}{
		{name: "local_dest_empty_slug_upload_guangya", destStorage: "local", storageSlug: "", mode: TransferModeLocalUploadGuangya},
		{name: "local_dest_u115_slug_upload_guangya", destStorage: "local", storageSlug: "u115", mode: TransferModeLocalUploadGuangya},
		{name: "local_dest_empty_slug_rapid_guangya", destStorage: "local", storageSlug: "", mode: TransferModeLocalRapidGuangya},
		{name: "unknown_dest_upload_guangya", destStorage: "unknown_cloud", storageSlug: "", mode: TransferModeLocalUploadGuangya},
		{name: "empty_dest_unknown_slug_upload_guangya", destStorage: "", storageSlug: "unknown_cloud", mode: TransferModeLocalUploadGuangya},
		{name: "empty_dest_local_slug_upload_guangya", destStorage: "", storageSlug: "local", mode: TransferModeLocalUploadGuangya},
	}

	for _, bc := range badCases {
		t.Run(bc.name, func(t *testing.T) {
			out, execErr := tc.Execute(ctx, TransferTask{
				SrcStorage:   "local",
				SrcPath:      srcFile,
				DestStorage:  bc.destStorage,
				StorageSlug:  bc.storageSlug,
				Mode:         bc.mode,
				MediaRelPath: rel,
			})
			if execErr == nil || (out != nil && out.Status) {
				t.Fatalf("期望 Fail-Closed 拒绝 (%+v)，实际 out=%+v err=%v", bc, out, execErr)
			}
		})
	}

	if cloud.uploadCalls != 0 {
		t.Fatalf("非法目标存储组合不得调用 CloudExec，实际 uploadCalls=%d", cloud.uploadCalls)
	}
	if len(localExec.calls) != 0 {
		t.Fatalf("非法目标存储组合不得调用 LocalExec，实际 calls=%v", localExec.calls)
	}
	for _, rec := range hist.records {
		if rec.Mode == string(TransferModeLocalUpload115) || rec.Mode == string(TransferModeLocalRapid115) {
			t.Fatalf("失败历史不得被静默改写为 upload_115/rapid_115，实际=%+v", rec)
		}
	}
}
