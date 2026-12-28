package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newStorageMoveCleanupTestEnv(t *testing.T) (base, dlRoot, monRoot string, cli *pluginsdk.HostClient, mgr *Manager, sink *issue392MemLogSink) {
	t.Helper()
	base = newStorageMoveTestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	dlRoot = filepath.Join(base, "downloads")
	monRoot = filepath.Join(base, "monitor_upload")
	for _, d := range []string{cfgDir, dlRoot, monRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	sock, tok, m, s := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Downloader: &stubDownloaderLocalRootGW{roots: []string{dlRoot}},
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{{
					Name:         "upload-monitor",
					Storage:      "local",
					DownloadPath: monRoot,
					MonitorType:  "monitor",
				}},
			},
		},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	return base, dlRoot, monRoot, pluginsdk.NewHostClient(sock, tok), m, s
}

func assertPathExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("期望路径保留存在 %s，但 Lstat 失败: %v", p, err)
	}
}

func assertPathNotExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("期望路径已被清理 %s，但 Lstat err=%v", p, err)
	}
}

// 场景 1：默认 cleanup_empty_parents=false 不删除任何空父目录。
func TestStorageMoveCleanupEmptyParents_DefaultDisabled(t *testing.T) {
	_, dlRoot, monRoot, cli, _, sink := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	taskDir := filepath.Join(dlRoot, "task_default_keep", "nested")
	srcFile := filepath.Join(taskDir, "movie.mkv")
	mustWriteMoveFile(t, srcFile, []byte("payload"))

	res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: srcFile}},
		TargetPath: monRoot,
		SourceRoot: dlRoot,
	})
	if err != nil {
		t.Fatalf("MoveStorage 失败: %v", err)
	}
	if !res.Success || res.MovedCount != 1 || res.CleanedEmptyDirs != 0 || res.Items[0].CleanedEmptyDirs != 0 || len(res.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("默认关闭清理时结果异常: %+v", res)
	}
	assertPathNotExists(t, srcFile)
	assertPathExists(t, taskDir)
	assertPathExists(t, filepath.Dir(taskDir))

	// 验证审计日志包含 cleanup_empty_parents=false 与 cleaned_empty_dirs=0
	found := false
	for _, entry := range sink.snapshot() {
		if entry.Fields["action"] == "move_storage" && entry.Fields["result"] == "moved" {
			if entry.Fields["cleanup_empty_parents"] != false || entry.Fields["cleaned_empty_dirs"] != 0 {
				t.Fatalf("审计日志清理字段异常: %+v", entry.Fields)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("未找到 move_storage 成功审计日志")
	}
}

// 场景 2：单文件移走后逐级清理多层空父目录，命中 preserve_dirs（含其祖先）或 source_root/白名单根时立即停止且绝不删除它们本身。
func TestStorageMoveCleanupEmptyParents_MultiLevelStopAtPreserveAndRoots(t *testing.T) {
	base, dlRoot, monRoot, cli, _, sink := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	// 2a. 命中 preserve_dirs 立即停止，绝不删除 preserve_dirs 本身
	seedRoot := filepath.Join(dlRoot, "seed_root")
	deepDir := filepath.Join(seedRoot, "task_a", "sub_1", "sub_2")
	srcA := filepath.Join(deepDir, "ep01.mkv")
	mustWriteMoveFile(t, srcA, []byte("ep01"))

	// 同时传入一个指向白名单外的合法绝对路径与敏感目录作为 preserve_dirs，确保绝不报错也不越界删除
	outsideDir := filepath.Join(base, "outside_preserve")
	_ = os.MkdirAll(outsideDir, 0o755)

	resA, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcA}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
		PreserveDirs:        []string{seedRoot, outsideDir, "/etc"},
	})
	if err != nil {
		t.Fatalf("带 preserve_dirs 移动失败: %v", err)
	}
	if !resA.Success || resA.MovedCount != 1 || resA.CleanedEmptyDirs != 3 || resA.Items[0].CleanedEmptyDirs != 3 || len(resA.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("期望清理 3 层空父目录（sub_2/sub_1/task_a），实际: %+v", resA)
	}
	assertPathNotExists(t, deepDir)
	assertPathNotExists(t, filepath.Join(seedRoot, "task_a", "sub_1"))
	assertPathNotExists(t, filepath.Join(seedRoot, "task_a"))
	assertPathExists(t, seedRoot)
	assertPathExists(t, dlRoot)
	assertPathExists(t, outsideDir)

	// 验证审计日志记录 cleanup_empty_parents=true 与 cleaned_empty_dirs=3
	foundAudit := false
	for _, entry := range sink.snapshot() {
		if entry.Fields["action"] == "move_storage" && entry.Fields["cleaned_empty_dirs"] == 3 {
			if entry.Fields["cleanup_empty_parents"] != true {
				t.Fatalf("审计日志 cleanup_empty_parents 字段应为 true: %+v", entry.Fields)
			}
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("未在审计日志中找到 cleanup_empty_parents=true, cleaned_empty_dirs=3")
	}

	// 2b. 未传 preserve_dirs 时止步于显式 source_root（且绝不删除 source_root 本身）
	customSourceRoot := filepath.Join(dlRoot, "pt_pool")
	srcB := filepath.Join(customSourceRoot, "job_b", "inner", "ep02.mkv")
	mustWriteMoveFile(t, srcB, []byte("ep02"))

	resB, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcB}},
		TargetPath:          monRoot,
		SourceRoot:          customSourceRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("止步 source_root 移动失败: %v", err)
	}
	if !resB.Success || resB.CleanedEmptyDirs != 2 || resB.Items[0].CleanedEmptyDirs != 2 {
		t.Fatalf("期望清理 2 层并在 source_root 停止，实际: %+v", resB)
	}
	assertPathNotExists(t, filepath.Join(customSourceRoot, "job_b"))
	assertPathExists(t, customSourceRoot)

	// 2c. 未传 source_root 与 preserve_dirs 时止步于命中的白名单根目录 dlRoot 本身
	srcC := filepath.Join(dlRoot, "job_c", "ep03.mkv")
	mustWriteMoveFile(t, srcC, []byte("ep03"))
	resC, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcC}},
		TargetPath:          monRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("止步白名单根移动失败: %v", err)
	}
	if !resC.Success || resC.CleanedEmptyDirs != 1 {
		t.Fatalf("期望清理 1 层并在白名单根停止，实际: %+v", resC)
	}
	assertPathNotExists(t, filepath.Join(dlRoot, "job_c"))
	assertPathExists(t, dlRoot)

	// 2d. 候选父目录是某个 preserve_dir 的祖先目录（即使该 preserve_dir 暂不存在），绝不删除该祖先
	ancestorDir := filepath.Join(dlRoot, "keep_ancestor")
	srcD := filepath.Join(ancestorDir, "ep04.mkv")
	mustWriteMoveFile(t, srcD, []byte("ep04"))
	resD, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcD}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
		PreserveDirs:        []string{filepath.Join(ancestorDir, "reserved_child")},
	})
	if err != nil {
		t.Fatalf("祖先保护用例失败: %v", err)
	}
	if !resD.Success || resD.CleanedEmptyDirs != 0 || len(resD.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("候选父目录为 preserve_dir 祖先时不应删除，实际: %+v", resD)
	}
	assertPathExists(t, ancestorDir)
}

// 场景 3：同一父目录下多文件移动（同批与分次），前序因非空静默保留，最后一个移走后安全回收空父目录。
func TestStorageMoveCleanupEmptyParents_MultiFileSameParentBatchAndSequential(t *testing.T) {
	_, dlRoot, monRoot, cli, _, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	// 3a. 同批多文件在同一父目录
	batchTaskDir := filepath.Join(dlRoot, "batch_multi_file")
	f1 := filepath.Join(batchTaskDir, "disc1.mkv")
	f2 := filepath.Join(batchTaskDir, "disc2.mkv")
	mustWriteMoveFile(t, f1, []byte("d1"))
	mustWriteMoveFile(t, f2, []byte("d2"))

	resBatch, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: f1}, {Path: f2}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("同批多文件移动失败: %v", err)
	}
	if !resBatch.Success || resBatch.MovedCount != 2 || resBatch.CleanedEmptyDirs != 1 {
		t.Fatalf("同批多文件清理汇总异常: %+v", resBatch)
	}
	if resBatch.Items[0].CleanedEmptyDirs != 0 || len(resBatch.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("同批首文件移动时父目录非空应静默保留无告警，实际: %+v", resBatch.Items[0])
	}
	if resBatch.Items[1].CleanedEmptyDirs != 1 || len(resBatch.Items[1].CleanupWarnings) != 0 {
		t.Fatalf("同批末文件移动后应回收空父目录，实际: %+v", resBatch.Items[1])
	}
	assertPathNotExists(t, batchTaskDir)
	assertPathExists(t, dlRoot)

	// 3b. 分次多文件移动
	seqTaskDir := filepath.Join(dlRoot, "seq_multi_file", "season1")
	s1 := filepath.Join(seqTaskDir, "s01e01.mkv")
	s2 := filepath.Join(seqTaskDir, "s01e02.mkv")
	mustWriteMoveFile(t, s1, []byte("e1"))
	mustWriteMoveFile(t, s2, []byte("e2"))

	r1, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: s1}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("分次首文件移动失败: %v", err)
	}
	if !r1.Success || r1.CleanedEmptyDirs != 0 || len(r1.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("分次首文件移动后父目录仍非空，应静默保留无告警，实际: %+v", r1)
	}
	assertPathExists(t, seqTaskDir)

	r2, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: s2}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("分次末文件移动失败: %v", err)
	}
	if !r2.Success || r2.CleanedEmptyDirs != 2 || r2.Items[0].CleanedEmptyDirs != 2 || len(r2.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("分次末文件移动后应回收 2 层空父目录，实际: %+v", r2)
	}
	assertPathNotExists(t, filepath.Join(dlRoot, "seq_multi_file"))
	assertPathExists(t, dlRoot)
}

// 场景 4：源为目录移动成功后（同盘与跨盘 EXDEV）回收其变空的任务父目录，且不越过 preserve_dirs / source_root。
func TestStorageMoveCleanupEmptyParents_DirectorySourceSameFSAndCrossDevice(t *testing.T) {
	_, dlRoot, monRoot, cli, mgr, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	// 4a. 同盘目录移动
	saveRoot := filepath.Join(dlRoot, "save_path_keep")
	taskWrapper := filepath.Join(saveRoot, "task_wrapper_samefs")
	srcDirA := filepath.Join(taskWrapper, "ShowPackA")
	mustWriteMoveFile(t, filepath.Join(srcDirA, "E01.mkv"), []byte("show-a-1"))

	resA, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcDirA}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
		PreserveDirs:        []string{saveRoot},
	})
	if err != nil {
		t.Fatalf("同盘目录移动失败: %v", err)
	}
	if !resA.Success || resA.MovedCount != 1 || resA.CleanedEmptyDirs != 1 || resA.Items[0].CleanedEmptyDirs != 1 {
		t.Fatalf("同盘目录移动后应清理 task_wrapper_samefs 并在 saveRoot 停止，实际: %+v", resA)
	}
	assertPathNotExists(t, srcDirA)
	assertPathNotExists(t, taskWrapper)
	assertPathExists(t, saveRoot)
	assertPathExists(t, filepath.Join(monRoot, "ShowPackA", "E01.mkv"))

	// 4b. 跨盘（EXDEV）目录移动
	mgr.storageMoveHooks = &storageMoveHooks{
		rename: func(_, _ string) error {
			return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
		},
	}
	defer func() { mgr.storageMoveHooks = nil }()

	taskWrapperCross := filepath.Join(saveRoot, "task_wrapper_exdev")
	srcDirB := filepath.Join(taskWrapperCross, "ShowPackB")
	mustWriteMoveFile(t, filepath.Join(srcDirB, "S01", "E02.mkv"), []byte("show-b-2"))

	resB, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: srcDirB}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
		PreserveDirs:        []string{saveRoot},
	})
	if err != nil {
		t.Fatalf("跨盘目录移动失败: %v", err)
	}
	if !resB.Success || resB.MovedCount != 1 || resB.Items[0].Method != pluginsdk.StorageMoveMethodCopyDelete || resB.CleanedEmptyDirs != 1 {
		t.Fatalf("跨盘目录移动后清理结果异常: %+v", resB)
	}
	assertPathNotExists(t, srcDirB)
	assertPathNotExists(t, taskWrapperCross)
	assertPathExists(t, saveRoot)
	assertPathExists(t, filepath.Join(monRoot, "ShowPackB", "S01", "E02.mkv"))
}

// 场景 5：dry_run=true、on_conflict=skip、移动失败与 source_remaining 场景绝不触发空父目录删除。
func TestStorageMoveCleanupEmptyParents_NeverDeletesOnNonMovedOutcomes(t *testing.T) {
	_, dlRoot, monRoot, cli, mgr, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	forceEXDEV := func(_, _ string) error {
		return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
	}

	// 5a. dry_run=true（即使父目录中还有同级空目录也不得碰触文件系统）
	dryParent := filepath.Join(dlRoot, "dry_parent")
	dryFile := filepath.Join(dryParent, "dry.mkv")
	mustWriteMoveFile(t, dryFile, []byte("dry"))
	resDry, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: dryFile}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		DryRun:              true,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("dry_run 失败: %v", err)
	}
	if !resDry.Success || !resDry.DryRun || resDry.CleanedEmptyDirs != 0 || resDry.Items[0].CleanedEmptyDirs != 0 {
		t.Fatalf("dry_run 不应清理任何目录: %+v", resDry)
	}
	assertPathExists(t, dryFile)
	assertPathExists(t, dryParent)

	// 5b. on_conflict=skip
	skipParent := filepath.Join(dlRoot, "skip_parent")
	skipFile := filepath.Join(skipParent, "conflict.mkv")
	mustWriteMoveFile(t, skipFile, []byte("new"))
	mustWriteMoveFile(t, filepath.Join(monRoot, "conflict.mkv"), []byte("existing"))
	resSkip, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: skipFile}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		OnConflict:          pluginsdk.StorageMoveConflictSkip,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("on_conflict=skip 失败: %v", err)
	}
	if !resSkip.Success || resSkip.SkippedCount != 1 || resSkip.CleanedEmptyDirs != 0 {
		t.Fatalf("skip 场景不应清理目录: %+v", resSkip)
	}
	assertPathExists(t, skipFile)
	assertPathExists(t, skipParent)

	// 5c. 移动失败（跨盘复制失败）
	failParent := filepath.Join(dlRoot, "fail_parent")
	failFile := filepath.Join(failParent, "fail.mkv")
	mustWriteMoveFile(t, failFile, []byte("fail"))
	removeEmptyCalled := false
	mgr.storageMoveHooks = &storageMoveHooks{
		rename: forceEXDEV,
		copyFileHook: func(_, _ string) error {
			return errors.New("simulated copy failure")
		},
		removeEmptyDir: func(dir string) error {
			removeEmptyCalled = true
			return os.Remove(dir)
		},
	}
	resFail, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: failFile}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	mgr.storageMoveHooks = nil
	if err != nil {
		t.Fatalf("复制失败用例调用异常: %v", err)
	}
	if resFail.Success || resFail.ErrorCount != 1 || resFail.CleanedEmptyDirs != 0 || removeEmptyCalled {
		t.Fatalf("移动失败绝不应触发空父目录清理: res=%+v called=%v", resFail, removeEmptyCalled)
	}
	assertPathExists(t, failParent)

	// 5d. source_remaining（目标已落位但删源失败）
	remParent := filepath.Join(dlRoot, "rem_parent")
	remFile := filepath.Join(remParent, "rem.mkv")
	mustWriteMoveFile(t, remFile, []byte("rem"))
	removeEmptyCalled = false
	mgr.storageMoveHooks = &storageMoveHooks{
		rename: forceEXDEV,
		removeSource: func(_ string, _ bool) error {
			return errors.New("simulated remove source error")
		},
		removeEmptyDir: func(dir string) error {
			removeEmptyCalled = true
			return os.Remove(dir)
		},
	}
	resRem, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: remFile}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	mgr.storageMoveHooks = nil
	if err != nil {
		t.Fatalf("source_remaining 用例调用异常: %v", err)
	}
	if resRem.Success || resRem.SourceRemainingCount != 1 || resRem.CleanedEmptyDirs != 0 || removeEmptyCalled {
		t.Fatalf("source_remaining 绝不应触发空父目录清理: res=%+v called=%v", resRem, removeEmptyCalled)
	}
	assertPathExists(t, remFile)
	assertPathExists(t, remParent)
}

// 场景 6：preserve_dirs 非法输入（空串/纯空白/相对路径/../NUL）fail-closed 返回 400。
func TestStorageMoveCleanupEmptyParents_InvalidPreserveDirsReturns400(t *testing.T) {
	_, dlRoot, monRoot, cli, _, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	srcFile := filepath.Join(dlRoot, "task_bad_preserve", "ok.mkv")
	mustWriteMoveFile(t, srcFile, []byte("ok"))

	badCases := []struct {
		name         string
		preserveDirs []string
		cleanup      bool
	}{
		{"empty_string", []string{""}, true},
		{"whitespace_only", []string{"   "}, true},
		{"relative_path", []string{"downloads/seed"}, true},
		{"dot_relative", []string{"./seed"}, true},
		{"dotdot_traversal", []string{dlRoot + "/../outside"}, true},
		{"dotdot_only", []string{".."}, true},
		{"nul_byte", []string{dlRoot + "/bad\x00dir"}, true},
		{"invalid_even_when_cleanup_disabled", []string{"relative/path"}, false},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
				Items:               []pluginsdk.StorageMoveItem{{Path: srcFile}},
				TargetPath:          monRoot,
				SourceRoot:          dlRoot,
				CleanupEmptyParents: tc.cleanup,
				PreserveDirs:        tc.preserveDirs,
			})
			if err == nil || !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
				t.Fatalf("用例 %s 期望 400 BadRequest，实际: %v", tc.name, err)
			}
		})
	}
	// 非法参数被 fail-closed 拦截后，源文件必须毫发无损
	assertPathExists(t, srcFile)
}

// 场景 7：符号链接父目录拦截不删除（直接父目录为 symlink、祖先父目录为 symlink），且不影响已成功的 moved 状态。
func TestStorageMoveCleanupEmptyParents_SymlinkParentBlocked(t *testing.T) {
	_, dlRoot, monRoot, cli, _, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	// 7a. 直接父目录是白名单内部符号链接
	realTaskA := filepath.Join(dlRoot, "real_task_a")
	srcInRealA := filepath.Join(realTaskA, "sym_a.mkv")
	mustWriteMoveFile(t, srcInRealA, []byte("sym-a"))

	symParentA := filepath.Join(dlRoot, "sym_parent_a")
	if err := os.Symlink(realTaskA, symParentA); err != nil {
		t.Fatalf("创建符号链接父目录失败: %v", err)
	}

	resA, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: filepath.Join(symParentA, "sym_a.mkv")}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("直接符号链接父目录移动失败: %v", err)
	}
	if !resA.Success || resA.MovedCount != 1 || resA.CleanedEmptyDirs != 0 {
		t.Fatalf("符号链接父目录不应被删除且不应破坏 moved 状态，实际: %+v", resA)
	}
	if len(resA.Items[0].CleanupWarnings) == 0 {
		t.Fatalf("拦截符号链接父目录时应记录脱敏告警，实际: %+v", resA.Items[0])
	}
	assertPathExists(t, symParentA)
	assertPathExists(t, realTaskA)
	assertPathExists(t, filepath.Join(monRoot, "sym_a.mkv"))

	// 7b. 多级路径中上层父目录是符号链接：清理完真实的直接子目录后，遇符号链接祖先立即拦截并停止
	realTaskB := filepath.Join(dlRoot, "real_task_b")
	subDirB := filepath.Join(realTaskB, "inner_real")
	mustWriteMoveFile(t, filepath.Join(subDirB, "sym_b.mkv"), []byte("sym-b"))

	symParentB := filepath.Join(dlRoot, "sym_parent_b")
	if err := os.Symlink(realTaskB, symParentB); err != nil {
		t.Fatalf("创建符号链接祖先目录失败: %v", err)
	}

	resB, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: filepath.Join(symParentB, "inner_real", "sym_b.mkv")}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	if err != nil {
		t.Fatalf("符号链接祖先目录移动失败: %v", err)
	}
	if !resB.Success || resB.MovedCount != 1 || resB.CleanedEmptyDirs != 1 {
		t.Fatalf("期望仅清理真实子目录 inner_real 并在符号链接祖先停止，实际: %+v", resB)
	}
	if len(resB.Items[0].CleanupWarnings) == 0 {
		t.Fatalf("遇到符号链接祖先时应记录脱敏告警，实际: %+v", resB.Items[0])
	}
	assertPathNotExists(t, subDirB)
	assertPathExists(t, symParentB)
	assertPathExists(t, realTaskB)
}

// 场景 8：清理遇到并发写入非空时不报错无告警；遇到只读权限失败时不改变 moved 状态并记录脱敏 cleanup_warnings。
func TestStorageMoveCleanupEmptyParents_ConcurrentNonEmptyAndReadOnlyPermissionWarning(t *testing.T) {
	_, dlRoot, monRoot, cli, mgr, _ := newStorageMoveCleanupTestEnv(t)
	ctx := context.Background()

	// 8a. 并发写入竞态：在原子 Remove 执行前一瞬向目录写入新文件，内核返回 ENOTEMPTY，应静默保留目录、无报错无告警
	raceDir := filepath.Join(dlRoot, "race_parent")
	raceSrc := filepath.Join(raceDir, "ep_race.mkv")
	mustWriteMoveFile(t, raceSrc, []byte("race"))

	concurrentFile := filepath.Join(raceDir, "late_arrival.part")
	mgr.storageMoveHooks = &storageMoveHooks{
		removeEmptyDir: func(dir string) error {
			// 模拟其他进程在移动完成后、rmdir 前并发写入新文件
			if err := os.WriteFile(concurrentFile, []byte("new-data"), 0o644); err != nil {
				return err
			}
			return os.Remove(dir)
		},
	}
	resRace, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: raceSrc}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	mgr.storageMoveHooks = nil
	if err != nil {
		t.Fatalf("并发非空场景调用失败: %v", err)
	}
	if !resRace.Success || resRace.MovedCount != 1 || resRace.CleanedEmptyDirs != 0 || len(resRace.Items[0].CleanupWarnings) != 0 {
		t.Fatalf("并发非空目录应静默停止且无告警，实际: %+v", resRace)
	}
	assertPathExists(t, raceDir)
	assertPathExists(t, concurrentFile)
	assertPathExists(t, filepath.Join(monRoot, "ep_race.mkv"))

	// 8b. 权限不足失败（钩子注入带敏感凭据的错误，验证不改变 moved 状态且 cleanup_warnings 严格脱敏）
	permDir := filepath.Join(dlRoot, "perm_hook_parent", "leaf")
	permSrc := filepath.Join(permDir, "ep_perm_hook.mkv")
	mustWriteMoveFile(t, permSrc, []byte("perm-hook"))

	mgr.storageMoveHooks = &storageMoveHooks{
		removeEmptyDir: func(_ string) error {
			return errors.New("permission denied token=secret_cleanup_tok&passkey=secret_pk")
		},
	}
	resPermHook, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:               []pluginsdk.StorageMoveItem{{Path: permSrc}},
		TargetPath:          monRoot,
		SourceRoot:          dlRoot,
		CleanupEmptyParents: true,
	})
	mgr.storageMoveHooks = nil
	if err != nil {
		t.Fatalf("权限失败钩子用例调用异常: %v", err)
	}
	if !resPermHook.Success || resPermHook.MovedCount != 1 || resPermHook.ErrorCount != 0 || resPermHook.CleanedEmptyDirs != 0 {
		t.Fatalf("权限失败绝不能改变已成功的 moved 状态，实际: %+v", resPermHook)
	}
	if resPermHook.Items[0].Status != pluginsdk.StorageMoveStatusMoved || len(resPermHook.Items[0].CleanupWarnings) != 1 {
		t.Fatalf("期望保持 moved 状态并记录 1 条告警，实际: %+v", resPermHook.Items[0])
	}
	warn := resPermHook.Items[0].CleanupWarnings[0]
	if strings.Contains(warn, "secret_cleanup_tok") || strings.Contains(warn, "secret_pk") {
		t.Fatalf("cleanup_warnings 泄露敏感信息: %q", warn)
	}
	assertPathExists(t, permDir)
	assertPathExists(t, filepath.Join(monRoot, "ep_perm_hook.mkv"))

	// 8c. 真实文件系统只读目录权限失败（非 root 环境下生效）
	if os.Geteuid() != 0 {
		roParent := filepath.Join(dlRoot, "readonly_parent")
		roChild := filepath.Join(roParent, "writable_task")
		roSrc := filepath.Join(roChild, "ep_ro.mkv")
		mustWriteMoveFile(t, roSrc, []byte("ro-data"))

		if err := os.Chmod(roParent, 0o555); err != nil {
			t.Fatalf("chmod readonly_parent: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roParent, 0o755) })

		resRO, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:               []pluginsdk.StorageMoveItem{{Path: roSrc}},
			TargetPath:          monRoot,
			SourceRoot:          dlRoot,
			CleanupEmptyParents: true,
		})
		if err != nil {
			t.Fatalf("真实只读父目录用例调用异常: %v", err)
		}
		if !resRO.Success || resRO.MovedCount != 1 || resRO.ErrorCount != 0 || resRO.CleanedEmptyDirs != 0 {
			t.Fatalf("只读父目录清理失败不应改变 moved 状态，实际: %+v", resRO)
		}
		if resRO.Items[0].Status != pluginsdk.StorageMoveStatusMoved || len(resRO.Items[0].CleanupWarnings) != 1 {
			t.Fatalf("只读父目录清理失败应记录 1 条脱敏告警，实际: %+v", resRO.Items[0])
		}
		// 确认告警未泄露完整底层目录路径
		if strings.Contains(resRO.Items[0].CleanupWarnings[0], roChild) {
			t.Fatalf("cleanup_warnings 不应暴露完整宿主机路径: %q", resRO.Items[0].CleanupWarnings[0])
		}
		assertPathExists(t, roChild)
		assertPathExists(t, filepath.Join(monRoot, "ep_ro.mkv"))
	}
}
