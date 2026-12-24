package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type spyDirectoryMonitorStateForgetter struct {
	mu           sync.Mutex
	forgotten    [][]string
	clearedCount int
}

func (s *spyDirectoryMonitorStateForgetter) ForgetProcessedPaths(_ context.Context, paths []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]string, len(paths))
	copy(cp, paths)
	s.forgotten = append(s.forgotten, cp)
	return nil
}

func (s *spyDirectoryMonitorStateForgetter) ClearProcessedState(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearedCount++
	return nil
}

func TestIssue318_HistoryTransferDeleteAndEmptyForgetMonitorState(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	const testToken = "issue318_api_token"
	boot := &config.BootstrapConfig{
		ConfigDir:         tmpDir,
		LogDir:            filepath.Join(tmpDir, "logs"),
		DBType:            "sqlite",
		DBSQLitePath:      filepath.Join(tmpDir, "issue318.db"),
		DBWALEnable:       true,
		SecretKey:         "issue318_secret",
		ResourceSecretKey: "issue318_res_secret",
		APIToken:          testToken,
		Superuser:         "admin",
		SuperuserPassword: "Admin@2026!",
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	mediaBase := t.TempDir()
	watchDir := filepath.Join(mediaBase, "watch")
	libDir := filepath.Join(mediaBase, "library")
	if err := os.MkdirAll(watchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "watch",
			"download_path":   watchDir,
			"library_storage": "local",
			"library_path":    libDir,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
		},
	}); err != nil {
		t.Fatal(err)
	}

	spy := &spyDirectoryMonitorStateForgetter{}
	srv := NewServer(Dependencies{
		Config:                config.NewManager(boot, database),
		DB:                    database,
		Auth:                  authSvc,
		Logs:                  logMgr,
		DirectoryMonitorState: spy,
	})

	src1 := filepath.Join(watchDir, "Sample.Show.S01E01.mkv")
	src2 := filepath.Join(watchDir, "Sample.Show.S01E02.mkv")
	src3 := filepath.Join(watchDir, "Sample.Show.S01E03.mkv")
	if err := os.WriteFile(src2, []byte("dummy-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	insertHist := func(src string) int64 {
		t.Helper()
		res, err := database.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Sample Show', ?, '2026-12-24 10:00:00')`,
			src, filepath.Join(libDir, filepath.Base(src)), true,
		)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	id1 := insertHist(src1)
	id2 := insertHist(src2)
	_ = insertHist(src3)

	// 1. 删除不存在的记录（404）不应触发 ForgetProcessedPaths
	notFoundReq := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id=999999&token="+testToken, nil)
	notFoundRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("不存在的记录应返回 404，实际 status=%d body=%s", notFoundRec.Code, notFoundRec.Body.String())
	}
	if len(spy.forgotten) != 0 {
		t.Fatalf("404 时不应调用 ForgetProcessedPaths，实际=%v", spy.forgotten)
	}

	// 2. 仅删单条历史记录（不勾选 deletesrc/deletedest）必须触发 ForgetProcessedPaths(src1)
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&token="+testToken, nil)
	delRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/transfer 应返回 200，实际 status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	if len(spy.forgotten) != 1 || len(spy.forgotten[0]) != 1 || spy.forgotten[0][0] != src1 {
		t.Fatalf("单条删除应联动清理 src1 指纹，实际 forgotten=%v", spy.forgotten)
	}

	// 3. 勾选 deletesrc=true 删除历史记录时同样复用 snap.Src 并触发 ForgetProcessedPaths(src2)
	delSrcReq := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(id2, 10)+"&deletesrc=true&token="+testToken, nil)
	delSrcRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delSrcRec, delSrcReq)
	var delSrcResp APIResponse
	if delSrcRec.Code != http.StatusOK || json.Unmarshal(delSrcRec.Body.Bytes(), &delSrcResp) != nil || !delSrcResp.Success {
		t.Fatalf("DELETE /api/v1/history/transfer?deletesrc=true 应成功，实际 status=%d body=%s", delSrcRec.Code, delSrcRec.Body.String())
	}
	if len(spy.forgotten) != 2 || len(spy.forgotten[1]) != 1 || spy.forgotten[1][0] != src2 {
		t.Fatalf("deletesrc=true 删除应联动清理 src2 指纹，实际 forgotten=%v", spy.forgotten)
	}

	// 4. 清空全部整理历史必须触发 ClearProcessedState
	emptyReq := httptest.NewRequest(http.MethodDelete, "/api/v1/history/empty/transfer?token="+testToken, nil)
	emptyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/empty/transfer 应返回 200，实际 status=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	if spy.clearedCount != 1 {
		t.Fatalf("清空整理历史应触发 1 次 ClearProcessedState，实际=%d", spy.clearedCount)
	}
}

func TestIssue318_TransferNowTriggersBothTransferAndDirectoryMonitor(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	sched := scheduler.New(scheduler.Options{})
	transferTriggered := make(chan struct{}, 4)
	monitorTriggered := make(chan struct{}, 4)

	if err := sched.Register(scheduler.JobConfig{
		ID:               scheduler.JobTransfer,
		Name:             "下载文件整理",
		Provider:         "[系统]",
		LogScope:         domain.ScopeTransfer,
		CoalesceTriggers: true,
		Fn: func(_ context.Context, _ scheduler.ProgressReporter) error {
			select {
			case transferTriggered <- struct{}{}:
			default:
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sched.Register(scheduler.JobConfig{
		ID:               scheduler.JobDirectoryMonitor,
		Name:             "目录监控整理",
		Provider:         "[系统]",
		LogScope:         domain.ScopeTransfer,
		CoalesceTriggers: true,
		Fn: func(_ context.Context, _ scheduler.ProgressReporter) error {
			select {
			case monitorTriggered <- struct{}{}:
			default:
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop(ctx)

	const testToken = "issue318_transfer_now_token"
	boot := &config.BootstrapConfig{
		ConfigDir:         tmpDir,
		LogDir:            filepath.Join(tmpDir, "logs"),
		DBType:            "sqlite",
		DBSQLitePath:      filepath.Join(tmpDir, "transfer_now.db"),
		DBWALEnable:       true,
		SecretKey:         "issue318_tn_secret",
		ResourceSecretKey: "issue318_tn_res_secret",
		APIToken:          testToken,
		Superuser:         "admin",
		SuperuserPassword: "Admin@2026!",
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{
		Config:    config.NewManager(boot, database),
		DB:        database,
		Auth:      authSvc,
		Logs:      logMgr,
		Scheduler: sched,
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/transfer/now?token="+testToken, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/transfer/now 应返回 200，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("POST /api/v1/transfer/now 响应异常: %s", rec.Body.String())
	}

	select {
	case <-transferTriggered:
	case <-time.After(2 * time.Second):
		t.Fatalf("POST /api/v1/transfer/now 未在 2s 内触发 JobTransfer")
	}
	select {
	case <-monitorTriggered:
	case <-time.After(2 * time.Second):
		t.Fatalf("POST /api/v1/transfer/now 未在 2s 内触发 JobDirectoryMonitor")
	}
}
