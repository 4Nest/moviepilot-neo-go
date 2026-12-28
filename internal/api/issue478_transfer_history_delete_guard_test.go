package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue478TestEnv struct {
	ctx        context.Context
	tmp        string
	logDir     string
	logMgr     *logging.Manager
	dlRoot     string
	libRoot    string
	strmRoot   string
	outsideDir string
	database   *db.DB
	stubDL     *issue158StubDownloader
	srv        *api.Server
	caps       pluginhost.Capabilities
	tfDelGW    pluginhost.TransferHistoryDeleter
	ts         *httptest.Server
	webToken   string
}

func setupIssue478TestEnv(t *testing.T) *issue478TestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "logs")
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3878,
		ConfigDir:                tmp,
		LogDir:                   logDir,
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "issue478.db"),
		DBWALEnable:              true,
		SecretKey:                "issue478_secret_key_001",
		ResourceSecretKey:        "issue478_res_key_001",
		APIToken:                 "issue478_api_token_001",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	mediaTmp := t.TempDir()
	dlRoot := filepath.Join(mediaTmp, "downloads")
	libRoot := filepath.Join(mediaTmp, "library")
	strmRoot := filepath.Join(mediaTmp, "strm")
	outsideDir := filepath.Join(mediaTmp, "outside")
	for _, d := range []string{dlRoot, libRoot, strmRoot, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "MainRule",
			"download_path": dlRoot,
			"library_path":  libRoot,
			"transfer_type": "move",
		},
	}); err != nil {
		t.Fatal(err)
	}

	stubDL := &issue158StubDownloader{
		name:  "qb-main",
		files: make(map[string][]downloader.TorrentFile),
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, stubDL)

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: logDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{
		DB:              database,
		Config:          cfgMgr,
		Auth:            authSvc,
		Logs:            logMgr,
		Downloader:      dlMgr,
		DefaultStrmRoot: strmRoot,
	})
	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:         database,
		Downloader: dlMgr,
	})
	api.BindPluginAPIServer(caps, srv)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	return &issue478TestEnv{
		ctx:        ctx,
		tmp:        tmp,
		logDir:     logDir,
		logMgr:     logMgr,
		dlRoot:     dlRoot,
		libRoot:    libRoot,
		strmRoot:   strmRoot,
		outsideDir: outsideDir,
		database:   database,
		stubDL:     stubDL,
		srv:        srv,
		caps:       caps,
		tfDelGW:    caps.TransferHistory.(pluginhost.TransferHistoryDeleter),
		ts:         ts,
		webToken:   token,
	}
}

func (e *issue478TestEnv) queryTransferLogs(t *testing.T) []domain.LogRecord {
	t.Helper()
	res, err := e.logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeTransfer, Limit: 100})
	if err != nil {
		t.Fatalf("查询 transfer 审计日志失败: %v", err)
	}
	return res.Items
}

func TestIssue478_ProductionWiringAdvertisesTransferHistoryDeleteGuard(t *testing.T) {
	env := setupIssue478TestEnv(t)
	mgrDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{PluginsDir: mgrDir, ConfigDir: mgrDir}, env.caps)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(env.ctx)

	features := mgr.HostFeatures()
	if !slices.Contains(features, "transfer.history_delete_guard.v1") {
		t.Fatalf("生产装配未宣告 transfer.history_delete_guard.v1: %v", features)
	}
}

func TestIssue478_PluginDeleteSrcSkipsLinkedTorrentsWhileWebPreservesBehavior(t *testing.T) {
	env := setupIssue478TestEnv(t)

	// 1. 插件桥 delete_src=true：仅删源文件，绝不调用下载器 RemoveTorrents（即使存在同 hash 主种与同路径辅种）
	pluginTorDir := filepath.Join(env.dlRoot, "PluginGuard.S01E01")
	if err := os.MkdirAll(pluginTorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pluginSrc := filepath.Join(pluginTorDir, "PluginGuard.S01E01.mkv")
	if err := os.WriteFile(pluginSrc, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainHash := strings.Repeat("1", 40)
	crossHash := strings.Repeat("2", 40)
	env.stubDL.torrents = []downloader.TorrentItem{
		{Hash: mainHash, Name: "PluginGuard.S01E01", SavePath: env.dlRoot, ContentPath: pluginTorDir},
		{Hash: crossHash, Name: "PluginGuard.S01E01.Cross", SavePath: env.dlRoot, ContentPath: pluginTorDir},
	}

	res1, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Plugin Guard Show', 4781, ?, ?, '2026-12-28 12:00:00')`,
		pluginSrc, filepath.Join(env.libRoot, "Plugin Guard Show", "S01E01.mkv"), mainHash, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := res1.LastInsertId()

	delRes, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:        id1,
		DeleteSrc: true,
	})
	if err != nil || delRes == nil || !delRes.Success || !delRes.RecordDeleted || !delRes.SrcDeleted {
		t.Fatalf("插件桥删源失败: res=%+v err=%v", delRes, err)
	}
	if delRes.TorrentsDeleted != 0 {
		t.Fatalf("插件桥 delete_src=true 严禁联动删种，期望 torrents_deleted=0，实际 %d", delRes.TorrentsDeleted)
	}
	if len(env.stubDL.removed) != 0 {
		t.Fatalf("插件桥 delete_src=true 绝不得调用下载器 RemoveTorrents，实际被删=%v", env.stubDL.removed)
	}
	if _, err := os.Stat(pluginSrc); !os.IsNotExist(err) {
		t.Fatalf("插件桥应已删除本地源文件: %v", err)
	}

	// 2. Web 端整理历史删除 deletesrc=true：仍保留既有联动删种行为（主种 + 同路径辅种），零回归
	webTorDir := filepath.Join(env.dlRoot, "WebKeep.S01E01")
	if err := os.MkdirAll(webTorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	webSrc := filepath.Join(webTorDir, "WebKeep.S01E01.mkv")
	if err := os.WriteFile(webSrc, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	webMainHash := strings.Repeat("3", 40)
	webCrossHash := strings.Repeat("4", 40)
	env.stubDL.torrents = []downloader.TorrentItem{
		{Hash: webMainHash, Name: "WebKeep.S01E01", SavePath: env.dlRoot, ContentPath: webTorDir},
		{Hash: webCrossHash, Name: "WebKeep.S01E01.Cross", SavePath: env.dlRoot, ContentPath: webTorDir},
	}

	res2, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Web Keep Show', 4782, ?, ?, '2026-12-28 12:05:00')`,
		webSrc, filepath.Join(env.libRoot, "Web Keep Show", "S01E01.mkv"), webMainHash, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := res2.LastInsertId()

	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/api/v1/history/transfer?id=%d&deletesrc=true&deletedest=false", env.ts.URL, id2), nil)
	req.Header.Set("Authorization", "Bearer "+env.webToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var apiResp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil || !apiResp.Success {
		t.Fatalf("Web 端删除整理历史失败: code=%d resp=%+v err=%v", resp.StatusCode, apiResp, err)
	}
	if !slices.Contains(env.stubDL.removed, webMainHash) || !slices.Contains(env.stubDL.removed, webCrossHash) {
		t.Fatalf("Web 端 deletesrc=true 应保留联动删种（主种+同路径辅种），实际 removed=%v", env.stubDL.removed)
	}

	// 3. 审计日志明确区分插件桥与 Web 端的 skip_linked_torrents 与 delete_src/delete_dest/delete_strm 维度
	logs := env.queryTransferLogs(t)
	var sawPluginAudit, sawWebAudit bool
	for _, rec := range logs {
		if !strings.Contains(rec.Message, "已删除整理历史记录") {
			continue
		}
		if rec.Fields["delete_src"] == true && rec.Fields["delete_dest"] == false && rec.Fields["delete_strm"] == false {
			if rec.Fields["skip_linked_torrents"] == true {
				sawPluginAudit = true
			}
			if rec.Fields["skip_linked_torrents"] == false {
				sawWebAudit = true
			}
		}
	}
	if !sawPluginAudit || !sawWebAudit {
		t.Fatalf("审计日志应同时区分插件桥(skip_linked_torrents=true)与 Web 端(skip_linked_torrents=false): sawPlugin=%v sawWeb=%v logs=%+v", sawPluginAudit, sawWebAudit, logs)
	}
}

func TestIssue478_PluginDeleteSTRMSemanticsAndGuards(t *testing.T) {
	env := setupIssue478TestEnv(t)

	// 场景 A：delete_strm=false（且 delete_dest=true）-> 删本地目标媒体文件，绝不删关联 .strm，仅解绑 strm_record.transfer_id
	destDirA := filepath.Join(env.libRoot, "Show A (2026)", "Season 01")
	strmDirA := filepath.Join(env.strmRoot, "Show A (2026)", "Season 01")
	if err := os.MkdirAll(destDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strmDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	destFileA := filepath.Join(destDirA, "Show A - S01E01.mkv")
	strmFileA := filepath.Join(strmDirA, "Show A - S01E01.strm")
	if err := os.WriteFile(destFileA, []byte("media-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmFileA, []byte("http://example.invalid/strm/a"), 0o644); err != nil {
		t.Fatal(err)
	}
	rA, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Show A', 4783, ?, '2026-12-28 12:10:00')`,
		filepath.Join(env.dlRoot, "ShowA.S01E01.mkv"), destFileA, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idA, _ := rA.LastInsertId()
	if err := env.database.UpsertStrmRecord(env.ctx, &domain.StrmRecord{
		StrmPath:     strmFileA,
		MediaRelPath: "Show A (2026)/Season 01/Show A - S01E01.mkv",
		StorageSlug:  "local",
		Source:       "transfer",
		TransferID:   &idA,
	}); err != nil {
		t.Fatal(err)
	}

	resA, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:         idA,
		DeleteDest: true,
		DeleteSTRM: false,
	})
	if err != nil || !resA.Success || !resA.RecordDeleted || !resA.DestDeleted || resA.StrmDeleted {
		t.Fatalf("delete_strm=false 结果异常: res=%+v err=%v", resA, err)
	}
	if _, err := os.Stat(destFileA); !os.IsNotExist(err) {
		t.Fatalf("delete_dest=true 应已删除目标文件: %v", err)
	}
	if _, err := os.Stat(strmFileA); err != nil {
		t.Fatalf("delete_strm=false 绝不得删除磁盘 .strm 文件: %v", err)
	}
	recA, err := env.database.GetStrmByPath(env.ctx, strmFileA)
	if err != nil || recA == nil {
		t.Fatalf("delete_strm=false 应保留 strm_record 本体: rec=%+v err=%v", recA, err)
	}
	if recA.TransferID != nil {
		t.Fatalf("delete_strm=false 应解绑 strm_record.transfer_id 为 NULL，实际=%v", *recA.TransferID)
	}

	// 场景 B：delete_strm=true -> 按权威 strm_record 删除 .strm、伴生、空目录并同步删 strm_record
	strmDirB := filepath.Join(env.strmRoot, "Show B (2026)", "Season 01")
	if err := os.MkdirAll(strmDirB, 0o755); err != nil {
		t.Fatal(err)
	}
	destFileB := filepath.Join(env.libRoot, "Show B (2026)", "Season 01", "Show B - S01E01.mkv")
	strmFileB := filepath.Join(strmDirB, "Show B - S01E01.strm")
	strmSubB := filepath.Join(strmDirB, "Show B - S01E01.zh.srt")
	if err := os.WriteFile(strmFileB, []byte("http://example.invalid/strm/b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmSubB, []byte("subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	rB, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Show B', 4784, ?, '2026-12-28 12:15:00')`,
		filepath.Join(env.dlRoot, "ShowB.S01E01.mkv"), destFileB, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idB, _ := rB.LastInsertId()
	if err := env.database.UpsertStrmRecord(env.ctx, &domain.StrmRecord{
		StrmPath:     strmFileB,
		MediaRelPath: "Show B (2026)/Season 01/Show B - S01E01.mkv",
		StorageSlug:  "local",
		Source:       "transfer",
		TransferID:   &idB,
	}); err != nil {
		t.Fatal(err)
	}

	resB, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:         idB,
		DeleteSTRM: true,
	})
	if err != nil || !resB.Success || !resB.RecordDeleted || !resB.StrmDeleted {
		t.Fatalf("delete_strm=true 删除失败: res=%+v err=%v", resB, err)
	}
	if _, err := os.Stat(strmFileB); !os.IsNotExist(err) {
		t.Fatalf("delete_strm=true 应已删除磁盘 .strm 文件: %v", err)
	}
	if _, err := os.Stat(strmSubB); !os.IsNotExist(err) {
		t.Fatalf("delete_strm=true 应同步清理同 stem 伴生字幕: %v", err)
	}
	if recB, err := env.database.GetStrmByPath(env.ctx, strmFileB); err != nil || recB != nil {
		t.Fatalf("delete_strm=true 应同步删除 strm_record，实际 rec=%+v err=%v", recB, err)
	}

	// 场景 C：无权威 strm_record 时，绝不靠目标路径猜测删除同名 .strm
	guessDir := filepath.Join(env.libRoot, "NoRecordShow")
	if err := os.MkdirAll(guessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	guessDest := filepath.Join(guessDir, "NoRecordShow.S01E01.mkv")
	unrelatedStrm := filepath.Join(guessDir, "NoRecordShow.S01E01.strm")
	if err := os.WriteFile(unrelatedStrm, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	rC, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'NoRecordShow', 4785, ?, '2026-12-28 12:18:00')`,
		filepath.Join(env.dlRoot, "NoRecordShow.S01E01.mkv"), guessDest, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idC, _ := rC.LastInsertId()
	resC, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:         idC,
		DeleteSTRM: true,
	})
	if err != nil || !resC.Success || !resC.RecordDeleted || resC.StrmDeleted {
		t.Fatalf("无权威 strm_record 时结果异常: res=%+v err=%v", resC, err)
	}
	if _, err := os.Stat(unrelatedStrm); err != nil {
		t.Fatalf("无权威 strm_record 时严禁靠目标路径猜测删除 .strm: %v", err)
	}

	// 场景 D：越界 STRM 路径 -> fail-closed 拒绝，文件、strm_record 与 transferhistory 全部保留
	outsideStrm := filepath.Join(env.outsideDir, "Show D (2026)", "Show D - S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(outsideStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideStrm, []byte("outside-protected"), 0o644); err != nil {
		t.Fatal(err)
	}
	rD, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Show D', 4786, ?, '2026-12-28 12:20:00')`,
		filepath.Join(env.dlRoot, "ShowD.S01E01.mkv"), filepath.Join(env.libRoot, "Show D (2026)", "Show D - S01E01.mkv"), true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idD, _ := rD.LastInsertId()
	if err := env.database.UpsertStrmRecord(env.ctx, &domain.StrmRecord{
		StrmPath:     outsideStrm,
		MediaRelPath: "Show D (2026)/Show D - S01E01.mkv",
		StorageSlug:  "local",
		Source:       "transfer",
		TransferID:   &idD,
	}); err != nil {
		t.Fatal(err)
	}

	resD, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:         idD,
		DeleteSTRM: true,
	})
	if err != nil || resD == nil || resD.Success || resD.RecordDeleted || resD.StrmDeleted || len(resD.Warnings) == 0 {
		t.Fatalf("越界 STRM 路径必须 fail-closed 拒绝并保留记录: res=%+v err=%v", resD, err)
	}
	if _, err := os.Stat(outsideStrm); err != nil {
		t.Fatalf("越界 STRM 文件绝不得被删除: %v", err)
	}
	if recD, err := env.database.GetStrmByPath(env.ctx, outsideStrm); err != nil || recD == nil {
		t.Fatalf("越界拦截后 strm_record 必须保留: rec=%+v err=%v", recD, err)
	}

	// 场景 E：受控目录内指向根外的符号链接 STRM -> fail-closed 拒绝，符号链接与目标文件均保留
	escapeTarget := filepath.Join(env.outsideDir, "secret-target.strm")
	if err := os.WriteFile(escapeTarget, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLinkDir := filepath.Join(env.strmRoot, "Show E (2026)")
	if err := os.MkdirAll(escapeLinkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(escapeLinkDir, "Show E - S01E01.strm")
	if err := os.Symlink(escapeTarget, escapeLink); err != nil {
		t.Fatal(err)
	}
	rE, err := env.database.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date)
		VALUES (?, 'local', ?, 'local', 'hardlink', '电视剧', 'Show E', 4787, ?, '2026-12-28 12:25:00')`,
		filepath.Join(env.dlRoot, "ShowE.S01E01.mkv"), filepath.Join(env.libRoot, "Show E (2026)", "Show E - S01E01.mkv"), true,
	)
	if err != nil {
		t.Fatal(err)
	}
	idE, _ := rE.LastInsertId()
	if err := env.database.UpsertStrmRecord(env.ctx, &domain.StrmRecord{
		StrmPath:     escapeLink,
		MediaRelPath: "Show E (2026)/Show E - S01E01.mkv",
		StorageSlug:  "local",
		Source:       "transfer",
		TransferID:   &idE,
	}); err != nil {
		t.Fatal(err)
	}

	resE, err := env.tfDelGW.DeleteTransferHistory(env.ctx, "HardDiskGuard", pluginsdk.DeleteTransferHistoryRequest{
		ID:         idE,
		DeleteSTRM: true,
	})
	if err != nil || resE == nil || resE.Success || resE.RecordDeleted || resE.StrmDeleted || len(resE.Warnings) == 0 {
		t.Fatalf("符号链接逃逸 STRM 必须 fail-closed 拒绝: res=%+v err=%v", resE, err)
	}
	if _, err := os.Lstat(escapeLink); err != nil {
		t.Fatalf("符号链接拦截后链接自身不得被删: %v", err)
	}
	if _, err := os.Stat(escapeTarget); err != nil {
		t.Fatalf("符号链接拦截后目标文件不得被删: %v", err)
	}
	if recE, err := env.database.GetStrmByPath(env.ctx, escapeLink); err != nil || recE == nil {
		t.Fatalf("符号链接拦截后 strm_record 必须保留: rec=%+v err=%v", recE, err)
	}

	// 校验审计日志明确包含 delete_strm=false/true 与 strm_deleted=false/true 区分
	logs := env.queryTransferLogs(t)
	var sawStrmKeptAudit, sawStrmDeletedAudit bool
	for _, rec := range logs {
		if !strings.Contains(rec.Message, "已删除整理历史记录") {
			continue
		}
		if rec.Fields["delete_dest"] == true && rec.Fields["delete_strm"] == false && rec.Fields["strm_deleted"] == false && rec.Fields["skip_linked_torrents"] == true {
			sawStrmKeptAudit = true
		}
		if rec.Fields["delete_strm"] == true && rec.Fields["strm_deleted"] == true && rec.Fields["skip_linked_torrents"] == true {
			sawStrmDeletedAudit = true
		}
	}
	if !sawStrmKeptAudit || !sawStrmDeletedAudit {
		t.Fatalf("审计日志应明确区分 delete_strm=false 与 delete_strm=true: sawKept=%v sawDeleted=%v logs=%+v", sawStrmKeptAudit, sawStrmDeletedAudit, logs)
	}
}
