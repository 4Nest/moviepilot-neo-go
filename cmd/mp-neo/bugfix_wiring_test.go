package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func TestBugfixWiring_LocalExecAndWorkflowPathGuards(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	cfgDir := app.Bootstrap.ConfigDir
	probeDir := filepath.Join(cfgDir, "bt-wf-probe2")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	probeVideo := filepath.Join(probeDir, "Fight.Club.1999.1080p.BluRay.mkv")
	if err := os.WriteFile(probeVideo, []byte("probe-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. localTransferExecutor 必须拒绝从 ConfigDir 读取或向 ConfigDir 写入视频文件，但允许伴生字幕写入默认 StrmRoot
	safeTmp := t.TempDir()
	safeSrc := filepath.Join(safeTmp, "safe.mkv")
	safeSub := filepath.Join(safeTmp, "safe.chs.ass")
	if err := os.WriteFile(safeSrc, []byte("safe-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(safeSub, []byte("safe-sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &localTransferExecutor{
		configDir: cfgDir,
		dbPath:    app.Bootstrap.DBSQLitePath,
		allowedSubDestDirs: func() []string {
			return []string{filepath.Join(cfgDir, "strm")}
		},
	}
	if err := exec.TransferLocal(ctx, probeVideo, filepath.Join(safeTmp, "out.mkv"), chain.TransferModeLocalCopy); err == nil {
		t.Fatalf("localTransferExecutor 必须拦截 ConfigDir 源路径读取")
	}
	if err := exec.TransferLocal(ctx, safeSrc, filepath.Join(cfgDir, "media", "out.mkv"), chain.TransferModeLocalCopy); err == nil {
		t.Fatalf("localTransferExecutor 必须拦截向 ConfigDir/media 写入视频文件")
	}
	if err := exec.TransferLocal(ctx, safeSub, filepath.Join(cfgDir, "strm", "safe.chs.ass"), chain.TransferModeLocalCopy); err != nil {
		t.Fatalf("localTransferExecutor 应放行外挂字幕同步至合法默认 StrmRoot: %v", err)
	}

	// 2. BUG-029: workflowStorageGateway 与 workflowTransferGateway 必须拦截扫描或整理 ConfigDir / /etc
	wfStorage := &workflowStorageGateway{
		configDir: cfgDir,
		dbPath:    app.Bootstrap.DBSQLitePath,
	}
	if _, err := wfStorage.GetFileItem(ctx, "local", probeDir); err == nil {
		t.Fatalf("workflowStorageGateway.GetFileItem 必须拒绝访问 ConfigDir 子目录")
	}
	if _, err := wfStorage.GetFileItem(ctx, "local", "/etc"); err == nil {
		t.Fatalf("workflowStorageGateway.GetFileItem 必须拒绝访问 /etc")
	}
	if _, err := wfStorage.ListFiles(ctx, workflow.FileItem{Storage: "local", Path: probeDir}, true); err == nil {
		t.Fatalf("workflowStorageGateway.ListFiles 必须拒绝扫描 ConfigDir 子目录")
	}

	wfTransfer := &workflowTransferGateway{
		database:         app.DB,
		transferChain:    app.TransferChain,
		mediaChain:       app.APIServer.Deps().MediaChain,
		recognizer:       app.APIServer.Deps().Recognizer,
		catMatcher:       app.APIServer.Deps().CategoryMatcher,
		defaultMediaRoot: filepath.Join(cfgDir, "media"),
		configDir:        cfgDir,
		dbPath:           app.Bootstrap.DBSQLitePath,
	}
	if err := wfTransfer.Transfer(ctx, workflow.FileItem{Storage: "local", Path: probeVideo}); err == nil {
		t.Fatalf("workflowTransferGateway.Transfer 必须拒绝整理 ConfigDir 下的源文件")
	}

	// 3. BUG-005: 验证 mediaserver_sync 定时任务已注册并在调度面板可见
	schedRes := authReq(http.MethodGet, "/api/v1/dashboard/schedule", nil)
	var schedList []map[string]any
	_ = json.NewDecoder(schedRes.Body).Decode(&schedList)
	schedRes.Body.Close()
	foundMSSync := false
	for _, item := range schedList {
		if item["id"] == "mediaserver_sync" {
			foundMSSync = true
			break
		}
	}
	if !foundMSSync {
		t.Fatalf("内置调度器应注册独立可观测的 mediaserver_sync 定时任务，实际=%+v", schedList)
	}
}

func TestBugfixWiring_Bug011_ApproveDeleteDoesNotSwallowUnlinkErrorAndHotReloadSyncsMediaServer(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	// 1. BUG-011: 当待删 STRM 路径越界（不在合法 StrmRoot 内）时，ApproveDelete 必须返回错误并保持状态为 pending
	webhookProc := app.APIServer.Deps().WebhookProc
	if webhookProc == nil {
		t.Fatal("WebhookProc 未初始化")
	}
	outsideStrm := filepath.Join(t.TempDir(), "readonly_outside", "unremovable.strm")
	if err := os.MkdirAll(filepath.Dir(outsideStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideStrm, []byte("http://127.0.0.1:3801/redirect/p/pc1/a.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recID, err := webhookProc.ConfirmStore.Create(ctx, &mediaserver.DeleteConfirmRecord{
		ServerName: "Emby",
		ItemID:     "999",
		ItemName:   "OutOfBounds",
		ItemPath:   outsideStrm,
		StrmPath:   outsideStrm,
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webhookProc.ApproveDelete(ctx, recID, false); err == nil {
		t.Fatalf("SafeDeleteStrm 失败时 ApproveDelete 必须返回错误，严禁静默吞错")
	}
	afterRec, err := webhookProc.ConfirmStore.GetByID(ctx, recID)
	if err != nil || afterRec == nil || afterRec.Status != "pending" {
		t.Fatalf("删除失败后确认单状态必须保持 pending，实际=%+v err=%v", afterRec, err)
	}

	// 1b. 合法 STRM 根目录内已不存在的剧集目录（历史确认单 StrmPath 为空，ItemPath 位于 StrmRoot 下）应幂等审批通过，不再误报未映射
	validStrmRoot := app.APIServer.Deps().DefaultStrmRoot
	goneSeriesDir := filepath.Join(validStrmRoot, "Anime", "日番", "灵境行者 (2026) {tmdb-297923}")
	recID2, err := webhookProc.ConfirmStore.Create(ctx, &mediaserver.DeleteConfirmRecord{
		ServerName: "Emby",
		ItemID:     "1000",
		ItemName:   "灵境行者",
		ItemPath:   goneSeriesDir,
		StrmPath:   "",
		CloudPath:  "",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webhookProc.ApproveDelete(ctx, recID2, true); err != nil {
		t.Fatalf("合法 STRM 根目录内已不存在的残余目录应幂等通过审批，实际失败: %v", err)
	}
	afterRec2, err := webhookProc.ConfirmStore.GetByID(ctx, recID2)
	if err != nil || afterRec2 == nil || afterRec2.Status != "executed" {
		t.Fatalf("合法目录幂等清理后状态应为 executed，实际=%+v err=%v", afterRec2, err)
	}

	// 1c. 合法 STRM 根目录内若存在真实本地视频文件（.mkv），安全护栏必须拒绝删除
	protectedDir := filepath.Join(validStrmRoot, "Anime", "日番", "本地真视频保护")
	if err := os.MkdirAll(protectedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protectedDir, "ep01.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	recID3, err := webhookProc.ConfirmStore.Create(ctx, &mediaserver.DeleteConfirmRecord{
		ServerName: "Emby",
		ItemID:     "1001",
		ItemName:   "本地真视频保护",
		ItemPath:   protectedDir,
		StrmPath:   "",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webhookProc.ApproveDelete(ctx, recID3, false); err == nil {
		t.Fatalf("包含本地 .mkv 视频文件的目录必须拒绝删除")
	}

	// 2. BUG-005: 热更新 MediaServers 配置后自动异步触发媒体库快照同步写入 mediaserveritem
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib1", "Name": "Movies", "CollectionType": "movies"}},
			})
		case "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"ItemId": "lib1", "Name": "Movies", "CollectionType": "movies", "Locations": []string{"/media"}},
			})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":             "emby_item_550",
						"ParentId":       "lib1",
						"Type":           "Movie",
						"Name":           "搏击俱乐部",
						"ProductionYear": 1999,
						"ProviderIds":    map[string]string{"Tmdb": "550"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	if err := app.DB.SetConfig(ctx, "MediaServers", []map[string]any{
		{
			"name":    "test-emby",
			"type":    "emby",
			"enabled": true,
			"config": map[string]any{
				"host":   embySrv.URL,
				"apikey": "emby_key",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	app.Bus.Publish(ctx, "config.updated", map[string]any{"key": "MediaServers"})

	waitUntil(t, 3*time.Second, "等待 MediaServers 热重载触发自动快照同步", func() bool {
		var syncedID string
		err := app.DB.QueryRow(ctx, `SELECT COALESCE(item_id,'') FROM mediaserveritem WHERE tmdbid = 550 LIMIT 1`).Scan(&syncedID)
		return err == nil && syncedID == "emby_item_550"
	})
}
