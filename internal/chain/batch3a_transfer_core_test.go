package chain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
)

type batch3aLocalMoveExec struct{}

func (batch3aLocalMoveExec) TransferLocal(_ context.Context, srcPath, destPath string, mode TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if mode == TransferModeLocalMove {
		return os.Rename(srcPath, destPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func TestBatch3A_H20R0405_CompanionExcludesLongerVideoStem(t *testing.T) {
	t.Run("LocalCollectPreservesLongerStemSidecars", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		srcDir := filepath.Join(tmpDir, "downloads", "Show")
		libDir := filepath.Join(tmpDir, "library")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}

		shortVideo := filepath.Join(srcDir, "Show.S01E01.mkv")
		longVideo := filepath.Join(srcDir, "Show.S01E01.Director.Cut.mkv")
		shortSub := filepath.Join(srcDir, "Show.S01E01.chs.ass")
		longSub := filepath.Join(srcDir, "Show.S01E01.Director.Cut.chs.ass")
		longAudio := filepath.Join(srcDir, "Show.S01E01.Director.Cut.jpn.mka")

		for _, p := range []string{shortVideo, longVideo, shortSub, longSub, longAudio} {
			if err := os.WriteFile(p, []byte("data:"+filepath.Base(p)), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		relShort, err := domain.NewMediaRelPath("Show (2024)/Season 01/Show - S01E01.mkv")
		if err != nil {
			t.Fatal(err)
		}
		shortComps := CollectLocalCompanionFiles(shortVideo, srcDir, relShort.Base(), make(map[string]bool))
		if len(shortComps) != 1 || filepath.Clean(shortComps[0].SrcPath) != filepath.Clean(shortSub) {
			t.Fatalf("短主干视频仅应匹配自身伴生字幕，实际=%+v", shortComps)
		}

		relLong, err := domain.NewMediaRelPath("Show (2024)/Season 01/Show - S01E01 - Director Cut.mkv")
		if err != nil {
			t.Fatal(err)
		}
		longComps := CollectLocalCompanionFiles(longVideo, srcDir, relLong.Base(), make(map[string]bool))
		if len(longComps) != 2 {
			t.Fatalf("长主干视频应完整认领自身的 2 个伴生文件，实际=%+v", longComps)
		}

		tc := NewTransferChain(TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libDir},
			LocalExec: batch3aLocalMoveExec{},
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:     "local",
			SrcPath:        shortVideo,
			DestStorage:    "local",
			MediaRelPath:   relShort,
			Mode:           TransferModeLocalMove,
			SourceRoot:     filepath.Join(tmpDir, "downloads"),
			CompanionFiles: shortComps,
		})
		if err != nil || out == nil || !out.Status {
			t.Fatalf("TransferChain.Execute failed: out=%+v err=%v", out, err)
		}

		for _, untouched := range []string{longVideo, longSub, longAudio} {
			if _, statErr := os.Stat(untouched); statErr != nil {
				t.Fatalf("长主干视频及其伴生文件 %s 应保持原位不受短主干 move 影响: %v", untouched, statErr)
			}
		}
		if _, statErr := os.Stat(filepath.Join(libDir, "Show (2024)", "Season 01", "Show - S01E01.chs.ass")); statErr != nil {
			t.Fatalf("短主干自身字幕应正常落盘: %v", statErr)
		}
	})

	t.Run("CloudCollectPreservesLongerStemSidecars", func(t *testing.T) {
		dirItems := []CloudCompanionEntry{
			{Name: "Show.S01E01.mkv", Path: "/Offline/Show.S01E01.mkv", RemoteFileID: "vid-short"},
			{Name: "Show.S01E01.Director.Cut.mkv", Path: "/Offline/Show.S01E01.Director.Cut.mkv", RemoteFileID: "vid-long"},
			{Name: "Show.S01E01.chs.ass", Path: "/Offline/Show.S01E01.chs.ass", RemoteFileID: "sub-short"},
			{Name: "Show.S01E01.Director.Cut.chs.ass", Path: "/Offline/Show.S01E01.Director.Cut.chs.ass", RemoteFileID: "sub-long"},
		}
		shortComps := CollectCloudCompanionFiles("/Offline/Show.S01E01.mkv", "Show - S01E01.mkv", dirItems, make(map[string]bool))
		if len(shortComps) != 1 || shortComps[0].RemoteFileID != "sub-short" {
			t.Fatalf("云端短主干视频仅应匹配 sub-short，实际=%+v", shortComps)
		}
		longComps := CollectCloudCompanionFiles("/Offline/Show.S01E01.Director.Cut.mkv", "Show - S01E01 - DC.mkv", dirItems, make(map[string]bool))
		if len(longComps) != 1 || longComps[0].RemoteFileID != "sub-long" {
			t.Fatalf("云端长主干视频应匹配 sub-long，实际=%+v", longComps)
		}
	})
}

type batch3aStatefulCloudFile struct {
	fileID string
	path   string
	size   int64
	isDir  bool
}

type batch3aStatefulCloudExec struct {
	mu      sync.Mutex
	byID    map[string]*batch3aStatefulCloudFile
	deleted []string
}

func newBatch3aStatefulCloudExec(initial ...batch3aStatefulCloudFile) *batch3aStatefulCloudExec {
	m := make(map[string]*batch3aStatefulCloudFile, len(initial))
	for i := range initial {
		cp := initial[i]
		m[cp.fileID] = &cp
	}
	return &batch3aStatefulCloudExec{byID: m}
}

func (e *batch3aStatefulCloudExec) findByPathLocked(p string) *batch3aStatefulCloudFile {
	clean := path.Clean("/" + strings.TrimLeft(p, "/"))
	for _, f := range e.byID {
		if path.Clean("/"+strings.TrimLeft(f.path, "/")) == clean {
			return f
		}
	}
	return nil
}

func (e *batch3aStatefulCloudExec) UploadToCloud(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

func (e *batch3aStatefulCloudExec) RenameCloudFile(_ context.Context, _, remoteFileID, newName string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.byID[remoteFileID]
	if !ok {
		return errors.New("not found")
	}
	target := path.Join(path.Dir(f.path), newName)
	for otherID, other := range e.byID {
		if otherID != remoteFileID && path.Clean(other.path) == path.Clean(target) {
			return fmt.Errorf("duplicate name conflict at %s", target)
		}
	}
	f.path = target
	return nil
}

func (e *batch3aStatefulCloudExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.byID[remoteFileID]
	if !ok {
		return nil, errors.New("not found")
	}
	target := path.Join(targetCloudDir, path.Base(f.path))
	for otherID, other := range e.byID {
		if otherID != remoteFileID && path.Clean(other.path) == path.Clean(target) {
			return nil, fmt.Errorf("duplicate name conflict at %s", target)
		}
	}
	f.path = target
	return &CloudUploadResult{
		RemoteFileID: f.fileID,
		PickCode:     "pc-" + f.fileID,
		CloudPath:    f.path,
		FileSize:     f.size,
	}, nil
}

func (e *batch3aStatefulCloudExec) StatCloudPath(_ context.Context, _, cloudPath string) (*CloudFileStat, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f := e.findByPathLocked(cloudPath)
	if f == nil {
		return nil, errors.New("not found")
	}
	return &CloudFileStat{
		RemoteFileID: f.fileID,
		Size:         f.size,
		IsDir:        f.isDir,
	}, nil
}

func (e *batch3aStatefulCloudExec) DeleteCloudFile(_ context.Context, _, remoteFileID, _ string, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.byID, remoteFileID)
	e.deleted = append(e.deleted, remoteFileID)
	return nil
}

func TestBatch3A_H20R0408_CloudMoveFailStrmPostCommitRollbacks(t *testing.T) {
	ctx := context.Background()
	rel, err := domain.NewMediaRelPath("Test (2026)/Test (2026).mkv")
	if err != nil {
		t.Fatal(err)
	}

	strmRoot := filepath.Join(t.TempDir(), "strm")
	cloud := newBatch3aStatefulCloudExec(
		batch3aStatefulCloudFile{fileID: "fid-src-move", path: "/BT/Test.2026.mkv", size: 2048},
		batch3aStatefulCloudFile{fileID: "fid-src-sub", path: "/BT/Test.2026.chs.ass", size: 128},
		batch3aStatefulCloudFile{fileID: "fid-old-target", path: "/movies/Test (2026)/Test (2026).mkv", size: 1024},
	)
	hist := &h03FaultHistoryStore{}
	strmStore := newH03FaultStrmStore(nil)
	bus := eventbus.New(4)
	defer bus.Close()

	tc := NewTransferChain(TransferChainDeps{
		CloudExec:    cloud,
		HistoryStore: hist,
		StrmStore:    strmStore,
		StrmWriter:   &h03FaultStrmWriter{err: errors.New("disk full")},
		Events:       bus,
		Projector:    domain.PathProjector{CloudRoot: "/movies", StrmRoot: strmRoot},
	})
	defer tc.Close()

	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:      "u115",
		SrcPath:         "/BT/Test.2026.mkv",
		SrcRemoteFileID: "fid-src-move",
		DestStorage:     "u115",
		StorageSlug:     "u115",
		Mode:            TransferModeCloud115Move,
		OverwriteMode:   "always",
		MediaRelPath:    rel,
		ReplaceLogIDs:   []int64{99},
		CompanionFiles: []CompanionFile{
			{
				SrcPath:      "/BT/Test.2026.chs.ass",
				RemoteFileID: "fid-src-sub",
				TargetName:   "Test (2026).chs.ass",
			},
		},
	})
	if err == nil || out.Status {
		t.Fatalf("expected failStrmPostCommit failure, got out=%+v err=%v", out, err)
	}

	cloud.mu.Lock()
	srcFinalPath := cloud.byID["fid-src-move"].path
	subFinalPath := cloud.byID["fid-src-sub"].path
	oldFinalPath := cloud.byID["fid-old-target"].path
	deletedCount := len(cloud.deleted)
	cloud.mu.Unlock()

	if srcFinalPath != "/BT/Test.2026.mkv" {
		t.Fatalf("STRM 失败后源主文件应回滚至原路径 /BT/Test.2026.mkv，实际=%s", srcFinalPath)
	}
	if subFinalPath != "/BT/Test.2026.chs.ass" {
		t.Fatalf("STRM 失败后源伴生字幕应回滚至原路径 /BT/Test.2026.chs.ass，实际=%s", subFinalPath)
	}
	if oldFinalPath != "/movies/Test (2026)/Test (2026).mkv" {
		t.Fatalf("STRM 失败后旧目标备份应还原至正式路径，实际=%s", oldFinalPath)
	}
	if deletedCount != 0 {
		t.Fatalf("STRM 失败后绝不应删除任何云端文件，实际 deleted=%d", deletedCount)
	}
	if len(hist.records) != 1 || hist.records[0].Status {
		t.Fatalf("应仅写入 1 条失败历史，实际=%+v", hist.records)
	}
}

type batch3aConcurrent2ACloudExec struct {
	task2EnteredUpload chan struct{}
	allowTask2Read     chan struct{}
	task2Once          sync.Once
}

func (e *batch3aConcurrent2ACloudExec) UploadToCloud(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

func (e *batch3aConcurrent2ACloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return nil
}

func (e *batch3aConcurrent2ACloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

func (e *batch3aConcurrent2ACloudExec) UploadToCloudWithOptions(
	_ context.Context,
	storageSlug, localPath, cloudPath string,
	opts CloudUploadOptions,
) (*CloudUploadResult, error) {
	if storageSlug == "u139" {
		if opts.RapidOnly {
			return &CloudUploadResult{Rapid: false, NeedUpload: true}, nil
		}
		e.task2Once.Do(func() { close(e.task2EnteredUpload) })
		<-e.allowTask2Read
		data, err := os.ReadFile(localPath)
		if err != nil {
			return nil, err
		}
		return &CloudUploadResult{
			RemoteFileID: "fid-u139-2",
			PickCode:     "pc-u139-2",
			CloudPath:    cloudPath,
			FileSize:     int64(len(data)),
		}, nil
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return nil, err
	}
	return &CloudUploadResult{
		RemoteFileID: "fid-u115-1",
		PickCode:     "pc-u115-1",
		CloudPath:    cloudPath,
		FileSize:     int64(len(data)),
	}, nil
}

func TestBatch3A_H20R0409_SrcPathMutexPrevents2AConcurrentSrcDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	base := t.TempDir()
	libRoot := filepath.Join(base, "library")
	strmRoot := filepath.Join(base, "strm")
	oldLocalDest := filepath.Join(libRoot, "Movies", "Demo (2025)", "Demo (2025).mkv")
	if err := os.MkdirAll(filepath.Dir(oldLocalDest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldLocalDest, []byte("unique-copy"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloud := &batch3aConcurrent2ACloudExec{
		task2EnteredUpload: make(chan struct{}),
		allowTask2Read:     make(chan struct{}),
	}
	hist := &h03FaultHistoryStore{}
	strmStore := newH03FaultStrmStore(nil)
	bus := eventbus.New(8)
	defer bus.Close()

	tc := NewTransferChain(TransferChainDeps{
		CloudExec:    cloud,
		HistoryStore: hist,
		StrmStore:    strmStore,
		StrmWriter:   &h03FaultStrmWriter{},
		Events:       bus,
		Projector: domain.PathProjector{
			LocalRoot: libRoot,
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
	})
	defer tc.Close()

	rel1, err := domain.NewMediaRelPath("Movies/Demo (2025)/Demo (2025) [115].mkv")
	if err != nil {
		t.Fatal(err)
	}
	rel2, err := domain.NewMediaRelPath("Movies/Demo (2025)/Demo (2025) [139].mkv")
	if err != nil {
		t.Fatal(err)
	}

	type taskResult struct {
		out *TransferOutcome
		err error
	}
	ch2 := make(chan taskResult, 1)
	go func() {
		o, e := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalUpload139,
			SrcStorage:   "local",
			SrcPath:      oldLocalDest,
			DestStorage:  "u139",
			StorageSlug:  "u139",
			MediaRelPath: rel2,
		})
		ch2 <- taskResult{out: o, err: e}
	}()

	<-cloud.task2EnteredUpload

	// 并发发起 2A 接管任务（共享同一 SrcPath，不同 MediaRelPath），应被 srcMutex 阻塞等待 Task 2 读完
	ch1 := make(chan taskResult, 1)
	go func() {
		o, e := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalUpload115,
			SrcStorage:   "local",
			SrcPath:      oldLocalDest,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			MediaRelPath: rel1,
			ReplaceOldTargets: []ReplacedTargetSnapshot{
				{
					LogID:        101,
					Dest:         oldLocalDest,
					DestStorage:  "local",
					AdoptedAsSrc: true,
				},
			},
		})
		ch1 <- taskResult{out: o, err: e}
	}()

	// 给 Task 1 足够时间进入等待 srcMutex，确认它绝不会抢先删除 oldLocalDest
	select {
	case res1 := <-ch1:
		t.Fatalf("Task 1 不应在 Task 2 仍在读取共享源文件时提前完成: out=%+v err=%v", res1.out, res1.err)
	case <-time.After(120 * time.Millisecond):
	}
	if _, statErr := os.Stat(oldLocalDest); statErr != nil {
		t.Fatalf("Task 2 读取期间唯一本地副本应保持存在: %v", statErr)
	}

	close(cloud.allowTask2Read)
	res2 := <-ch2
	res1 := <-ch1

	if res2.err != nil || res2.out == nil || !res2.out.Status {
		t.Fatalf("并发读取同源的 Task 2 应成功完成: out=%+v err=%v", res2.out, res2.err)
	}
	if res1.err != nil || res1.out == nil || !res1.out.Status {
		t.Fatalf("2A 接管任务 Task 1 应排队后成功完成: out=%+v err=%v", res1.out, res1.err)
	}
	if _, statErr := os.Stat(oldLocalDest); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("两任务均成功后，2A 接管的旧本地目标应已被清理，statErr=%v", statErr)
	}
}

type batch3aCloudDirNode struct {
	id       string
	parentID string
	name     string
	isDir    bool
}

type batch3aBDMVCloudMock struct {
	mu                    sync.Mutex
	nodes                 map[string]batch3aCloudDirNode
	rootID                string
	targetCloudPath       string
	nextID                int
	partialRootID         string
	partialDeleteFailed   bool
	restoreRenameConflict bool
}

func newBatch3aBDMVCloudMock(targetCloudPath string) *batch3aBDMVCloudMock {
	return &batch3aBDMVCloudMock{
		nodes: map[string]batch3aCloudDirNode{
			"dir-movies": {id: "dir-movies", parentID: "", name: "movies", isDir: true},
			"fid-old-bdmv": {
				id:       "fid-old-bdmv",
				parentID: "dir-movies",
				name:     path.Base(targetCloudPath),
				isDir:    true,
			},
		},
		rootID:          "dir-movies",
		targetCloudPath: targetCloudPath,
		nextID:          100,
	}
}

func (m *batch3aBDMVCloudMock) fullPathUnlocked(id string) string {
	n, ok := m.nodes[id]
	if !ok {
		return ""
	}
	if n.parentID == "" {
		return "/" + n.name
	}
	return path.Join(m.fullPathUnlocked(n.parentID), n.name)
}

func (m *batch3aBDMVCloudMock) findByPathUnlocked(p string) (string, bool) {
	p = path.Clean(p)
	if p == m.fullPathUnlocked(m.rootID) {
		return m.rootID, true
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(p, "/movies"), "/")
	if rel == "" || rel == "/movies" {
		return m.rootID, true
	}
	cur := m.rootID
	for _, seg := range strings.Split(rel, "/") {
		found := ""
		for id, n := range m.nodes {
			if n.parentID == cur && n.name == seg {
				found = id
				break
			}
		}
		if found == "" {
			return "", false
		}
		cur = found
	}
	return cur, true
}

func (m *batch3aBDMVCloudMock) StatCloudPath(_ context.Context, _, cloudPath string) (*CloudFileStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.findByPathUnlocked(cloudPath)
	if !ok {
		return nil, nil
	}
	n := m.nodes[id]
	return &CloudFileStat{RemoteFileID: id, IsDir: n.isDir}, nil
}

func (m *batch3aBDMVCloudMock) EnsureCloudFolder(_ context.Context, _, cloudDir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.findByPathUnlocked(cloudDir); ok {
		return nil
	}
	rel := strings.TrimPrefix(path.Clean(cloudDir), "/movies/")
	cur := m.rootID
	for _, seg := range strings.Split(rel, "/") {
		next := ""
		for id, n := range m.nodes {
			if n.parentID == cur && n.name == seg {
				next = id
				break
			}
		}
		if next == "" {
			m.nextID++
			next = fmt.Sprintf("fid-new-dir-%d", m.nextID)
			m.nodes[next] = batch3aCloudDirNode{id: next, parentID: cur, name: seg, isDir: true}
		}
		cur = next
	}
	if path.Clean(cloudDir) == path.Clean(m.targetCloudPath) {
		m.partialRootID = cur
	}
	return nil
}

func (m *batch3aBDMVCloudMock) UploadToCloud(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return nil, errors.New("simulated 115 BDMV file upload outage")
}

func (m *batch3aBDMVCloudMock) RenameCloudFile(_ context.Context, _, remoteFileID, newFileName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[remoteFileID]
	if !ok {
		return errors.New("file not found")
	}
	for otherID, other := range m.nodes {
		if otherID != remoteFileID && other.parentID == n.parentID && other.name == newFileName {
			if remoteFileID == "fid-old-bdmv" && otherID == m.partialRootID {
				m.restoreRenameConflict = true
			}
			return errors.New("cloud115 重命名未确认成功")
		}
	}
	n.name = newFileName
	m.nodes[remoteFileID] = n
	return nil
}

func (m *batch3aBDMVCloudMock) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return nil, errors.New("not implemented")
}

func (m *batch3aBDMVCloudMock) DeleteCloudFile(_ context.Context, _, remoteFileID, _ string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if remoteFileID == m.partialRootID && m.partialRootID != "" {
		m.partialDeleteFailed = true
		return errors.New("simulated transient 115 delete failure for partial directory")
	}
	delete(m.nodes, remoteFileID)
	return nil
}

func TestBatch3A_H20R0410_CloudBDMVRollbackQuarantinesUndeletablePartial(t *testing.T) {
	ctx := context.Background()
	cloudPath := "/movies/MovieBD (2024)"
	cloud := newBatch3aBDMVCloudMock(cloudPath)
	srcBD := filepath.Join(t.TempDir(), "MovieBD")
	if err := os.MkdirAll(filepath.Join(srcBD, "BDMV", "STREAM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcBD, "BDMV", "STREAM", "00001.m2ts"), []byte("m2ts-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := domain.NewMediaRelPath("MovieBD (2024)")
	if err != nil {
		t.Fatal(err)
	}
	tc := NewTransferChain(TransferChainDeps{
		CloudExec: cloud,
		Projector: domain.PathProjector{CloudRoot: "/movies"},
	})
	defer tc.Close()

	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcBD,
		DestStorage:   "u115",
		StorageSlug:   "u115",
		Mode:          TransferModeLocalUpload115,
		OverwriteMode: "always",
		MediaRelPath:  rel,
	})
	if err == nil || (out != nil && out.Status) {
		t.Fatalf("expected BDMV upload failure, got out=%+v err=%v", out, err)
	}

	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if !cloud.partialDeleteFailed {
		t.Fatal("expected rollback to attempt deleting partial dir first")
	}
	if cloud.restoreRenameConflict {
		t.Fatal("半成品已改名让位后，恢复旧原盘绝不应触发同名冲突")
	}
	restoredID, ok := cloud.findByPathUnlocked(cloudPath)
	if !ok || restoredID != "fid-old-bdmv" {
		t.Fatalf("旧原盘应已无损恢复至原路径 %q，实际 id=%q ok=%v nodes=%+v", cloudPath, restoredID, ok, cloud.nodes)
	}
	if partialNode, exists := cloud.nodes[cloud.partialRootID]; exists {
		if !strings.HasPrefix(partialNode.name, ".mp_failed_") {
			t.Fatalf("删除失败的半成品应被隔离为 .mp_failed_*，实际=%+v", partialNode)
		}
	}
}

func TestBatch3A_H20R0413_LatestCleanupPreservesUnicodeMultiEpisodeRanges(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "library")
	seasonDir := filepath.Join(libRoot, "TV", "Range Show (2025)", "Season 01")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	protectedMultiFiles := []string{
		filepath.Join(seasonDir, "Range Show - S01E01～E02 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01—E02 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01–E02 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01〜02 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01－E02 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01-E03 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E02 - 1080p.mkv"),
	}
	oldSingleSameEp := []string{
		filepath.Join(seasonDir, "Range Show - S01E01 - 1080p.mkv"),
		filepath.Join(seasonDir, "Range Show - S01E01 - 2025.mkv"),
	}
	for _, f := range append(append([]string{}, protectedMultiFiles...), oldSingleSameEp...) {
		if err := os.WriteFile(f, []byte("old-video-"+filepath.Base(f)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	srcNew := filepath.Join(dlDir, "Range.Show.S01E01.2160p.WEB-DL.mkv")
	if err := os.WriteFile(srcNew, []byte("new-2160p-single-e01"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("TV/Range Show (2025)/Season 01/Range Show - S01E01 - 2160p WEB-DL.mkv")
	if err != nil {
		t.Fatal(err)
	}
	s1, e1 := 1, 1
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: libRoot, StrmRoot: filepath.Join(tmp, "strm"), CloudRoot: "/media"},
		LocalExec: batch3aLocalMoveExec{},
	})
	defer tc.Close()

	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:    "local",
		SrcPath:       srcNew,
		DestStorage:   "local",
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "latest",
		MediaRelPath:  rel,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Range Show", Year: "2025", TMDBID: 882211},
		Parsed:        &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1},
		Season:        1,
		HasSeason:     true,
		Episodes:      []int{1},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("latest single-episode transfer should succeed: out=%+v err=%v", out, err)
	}

	for _, mustKeep := range protectedMultiFiles {
		if _, statErr := os.Stat(mustKeep); statErr != nil {
			t.Fatalf("多集区间或其他集文件应被保护保留 (%s): %v", mustKeep, statErr)
		}
	}
	for _, mustClean := range oldSingleSameEp {
		if _, statErr := os.Stat(mustClean); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("旧版同单集文件应被 latest 正常清理 (%s), statErr=%v", mustClean, statErr)
		}
	}
	newDest := filepath.Join(seasonDir, "Range Show - S01E01 - 2160p WEB-DL.mkv")
	if _, statErr := os.Stat(newDest); statErr != nil {
		t.Fatalf("新版单集目标应成功落盘: %v", statErr)
	}
}
