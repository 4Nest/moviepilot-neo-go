package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// 目录监控先完成，下载器随后接管同一目录，工作流最后展开整季。旧集不能重复输出或丢失下载关联。
func TestLocalTransferMonitorThenDownloaderAndWorkflow(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	src, dest := filepath.Join(root, "downloads"), filepath.Join(root, "library")
	const pack = "Concurrent.Show.S02"
	dir := filepath.Join(src, pack)
	check(os.MkdirAll(dir, 0755))
	check(os.MkdirAll(dest, 0755))
	add := func(ep string) {
		t.Helper()
		file := filepath.Join(dir, pack+"E"+ep+".1080p.mkv")
		check(os.WriteFile(file, []byte("video "+ep), 0644))
		old := time.Now().Add(-time.Hour)
		check(os.Chtimes(file, old, old))
	}
	add("01")
	add("02")
	check(app.DB.SetConfig(ctx, "Directories", []any{map[string]any{
		"download_path": src, "library_storage": "local", "library_path": dest, "monitor_type": "all",
		"transfer_type": "copy", "overwrite_mode": "always", "media_type": "电视剧", "scraping": false,
	}}))
	const hash = "aaaa1111bbbb2222cccc3333dddd4444eeee5555"
	driver := &tagRecordingDriver{stubDownloaderDriver: &stubDownloaderDriver{name: "qb", torrents: []downloader.TorrentItem{{
		Hash: hash, Name: pack, Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/" + pack, Tags: []string{"MoviePilot"},
	}}}}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
		PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: src}}}, driver)
	rec := app.APIServer.Deps().Recognizer
	mc := chain.NewMediaChain(rec, &wfDirTestMetaGW{media: &domain.MediaInfo{Title: "Concurrent Show", Type: domain.MediaTypeTV, TMDBID: 950301, Year: "2026"}})
	deps := transferJobDeps{DB: app.DB, Config: app.Config, Downloader: mgr, MediaChain: mc, Recognizer: rec, TransferChain: app.TransferChain, DefaultMediaRoot: dest}
	check(runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{StableWindow: 30 * time.Second, SizeRecheckInterval: -1}))
	rows, n, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	check(err)
	if n != 2 || !rows[0].Status || !rows[1].Status {
		t.Fatalf("预期监控先完成两集: %+v", rows)
	}
	// 模拟旧版历史：只有大小，目录监控成功指纹仍在。
	_, err = app.DB.Exec(ctx, `UPDATE transferhistory SET
		src_fileitem = json_remove(src_fileitem, '$.mtime_unix_nano'),
		dest_fileitem = json_remove(dest_fileitem, '$.mtime_unix_nano') WHERE id = ?`, rows[0].ID)
	check(err)
	check(runTransferJob(ctx, deps, nil))
	if !driver.hasTag(hash, "已整理") {
		t.Fatal("复用成功历史后仍应给种子打标")
	}
	add("03")
	gw := workflowTransferGateway{database: app.DB, transferChain: app.TransferChain, mediaChain: mc, recognizer: rec, defaultMediaRoot: dest}
	outs, err := gw.TransferWithOutcomes(ctx, workflow.FileItem{Storage: "local", Type: "dir", Path: dir, Name: pack})
	check(err)
	if len(outs) != 1 || !strings.Contains(outs[0].Path, "S02E03") {
		t.Fatalf("工作流应只输出新增一集: %+v", outs)
	}
	for _, before := range rows {
		got, err := app.DB.GetTransferHistoryByID(ctx, before.ID)
		check(err)
		if got == nil || got.Date != before.Date || got.DownloadHash != hash {
			t.Fatalf("未保留旧记录 ID=%d 或下载关联: %+v", before.ID, got)
		}
	}
}
