package chain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// buildTestMultiFileTorrent 构造合法最小 bencode 多文件 .torrent 字节供单测解析。
func buildTestMultiFileTorrent(name string, files []struct {
	pathParts []string
	length    int64
}) []byte {
	var buf bytes.Buffer
	writeStr := func(s string) {
		fmt.Fprintf(&buf, "%d:%s", len(s), s)
	}
	writeInt := func(n int64) {
		fmt.Fprintf(&buf, "i%de", n)
	}
	buf.WriteString("d")
	writeStr("info")
	buf.WriteString("d")
	writeStr("files")
	buf.WriteString("l")
	for _, f := range files {
		buf.WriteString("d")
		writeStr("length")
		writeInt(f.length)
		writeStr("path")
		buf.WriteString("l")
		for _, seg := range f.pathParts {
			writeStr(seg)
		}
		buf.WriteString("e")
		buf.WriteString("e")
	}
	buf.WriteString("e")
	writeStr("name")
	writeStr(name)
	writeStr("piece length")
	writeInt(262144)
	writeStr("pieces")
	writeStr("01234567890123456789")
	buf.WriteString("ee")
	return buf.Bytes()
}

type partialWantedStubDriver struct {
	mu                 sync.Mutex
	addOpts            []downloader.AddOptions
	filesByAttempt     [][]downloader.TorrentFile
	getFilesCalls      int
	wantedCalls        []struct{ wanted, unwanted []int }
	setWantedErr       error
	startedHashes      []string
	returnedHash       string
	alreadyExists      bool
}

func (d *partialWantedStubDriver) Name() string { return "qb" }
func (d *partialWantedStubDriver) Type() string { return downloader.TypeQBittorrent }
func (d *partialWantedStubDriver) Ping(context.Context) (string, error) { return "4.6", nil }
func (d *partialWantedStubDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *partialWantedStubDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addOpts = append(d.addOpts, opts)
	return &downloader.AddResult{Hash: d.returnedHash, AlreadyExists: d.alreadyExists, Name: opts.FileName}, nil
}
func (d *partialWantedStubDriver) StartTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startedHashes = append(d.startedHashes, hashes...)
	return nil
}
func (d *partialWantedStubDriver) StopTorrents(context.Context, []string) error { return nil }
func (d *partialWantedStubDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *partialWantedStubDriver) SetTorrentTags(context.Context, []string, []string, bool) error { return nil }
func (d *partialWantedStubDriver) SetTorrentCategory(context.Context, []string, string) error    { return nil }
func (d *partialWantedStubDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error   { return nil }
func (d *partialWantedStubDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *partialWantedStubDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	idx := d.getFilesCalls
	d.getFilesCalls++
	if idx < len(d.filesByAttempt) {
		return d.filesByAttempt[idx], nil
	}
	if len(d.filesByAttempt) > 0 {
		return d.filesByAttempt[len(d.filesByAttempt)-1], nil
	}
	return nil, nil
}
func (d *partialWantedStubDriver) SetWantedFiles(_ context.Context, _ string, wantedIDs []int, unwantedIDs []int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wantedCalls = append(d.wantedCalls, struct{ wanted, unwanted []int }{
		wanted:   append([]int(nil), wantedIDs...),
		unwanted: append([]int(nil), unwantedIDs...),
	})
	return d.setWantedErr
}
func (d *partialWantedStubDriver) Reannounce(context.Context, []string) error { return nil }

func TestDownloaderDispatcherAdapter_PartialCoveredMultiEpisodeSelectsOnlyMissingFiles(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "partial.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	const packName = "Frieren.S01.E01-E04.1080p.WEB-DL"
	torrentBytes := buildTestMultiFileTorrent(packName, []struct {
		pathParts []string
		length    int64
	}{
		{[]string{"Frieren.S01E01.1080p.mkv"}, 500 * 1024 * 1024},
		{[]string{"Frieren.S01E02.1080p.mkv"}, 500 * 1024 * 1024},
		{[]string{"Frieren.S01E03.1080p.mkv"}, 500 * 1024 * 1024},
		{[]string{"Frieren.S01E04.1080p.mkv"}, 500 * 1024 * 1024},
		{[]string{"Frieren.S01E03.chs.ass"}, 120 * 1024},
		{[]string{"Sample", "sample.mkv"}, 2 * 1024 * 1024},
	})
	dlFiles := []downloader.TorrentFile{
		{Index: 0, Name: packName + "/Frieren.S01E01.1080p.mkv", Size: 500 * 1024 * 1024, Wanted: true},
		{Index: 1, Name: packName + "/Frieren.S01E02.1080p.mkv", Size: 500 * 1024 * 1024, Wanted: true},
		{Index: 2, Name: packName + "/Frieren.S01E03.1080p.mkv", Size: 500 * 1024 * 1024, Wanted: true},
		{Index: 3, Name: packName + "/Frieren.S01E04.1080p.mkv", Size: 500 * 1024 * 1024, Wanted: true},
		{Index: 4, Name: packName + "/Frieren.S01E03.chs.ass", Size: 120 * 1024, Wanted: true},
		{Index: 5, Name: packName + "/Sample/sample.mkv", Size: 2 * 1024 * 1024, Wanted: true},
	}

	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentBytes)
	}))
	defer torrentSrv.Close()
	torrentURL := torrentSrv.URL + "/pack.torrent"

	sub := &SubscribeRecord{
		ID:     101,
		Name:   "葬送的芙莉莲",
		Year:   "2023",
		Type:   domain.MediaTypeTV,
		TMDBID: 209867,
		Season: 1,
	}

	// 1. 默认开启开关：媒体库已有 E01-E02，缺 E03-E04 -> 暂停添加 -> 轮询文件 -> 排除 E01/E02 -> 恢复启动 -> 历史仅记 E03-E04
	t.Run("partial_skip_default_enabled", func(t *testing.T) {
		drv := &partialWantedStubDriver{
			returnedHash:   "aaaa111122223333444455556666777788889999",
			filesByAttempt: [][]downloader.TorrentFile{nil, dlFiles}, // 模拟首次查询尚未就绪，第二次就绪
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())

		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			CompletedSet: map[int]bool{1: true, 2: true},
			MissingSet:   map[int]bool{3: true, 4: true},
		})
		tor := domain.TorrentInfo{
			Title:     packName,
			Enclosure: torrentURL,
			SiteName:  "Audiences",
		}
		hash, err := adapter.DispatchDownload(dCtx, sub, tor, "")
		if err != nil {
			t.Fatalf("DispatchDownload failed: %v", err)
		}
		if hash != drv.returnedHash {
			t.Fatalf("hash=%q want %q", hash, drv.returnedHash)
		}
		if len(drv.addOpts) != 1 || !drv.addOpts[0].Paused {
			t.Fatalf("部分覆盖多集包应先以 Paused=true 添加，实际 addOpts=%+v", drv.addOpts)
		}
		if drv.getFilesCalls < 2 {
			t.Fatalf("应轮询等待 GetTorrentFiles 就绪，实际调用 %d 次", drv.getFilesCalls)
		}
		if len(drv.wantedCalls) != 1 {
			t.Fatalf("期望调用 1 次 SetWantedFiles，实际 %d 次", len(drv.wantedCalls))
		}
		if !reflect.DeepEqual(drv.wantedCalls[0].unwanted, []int{0, 1}) {
			t.Fatalf("unwanted=%v want [0 1]", drv.wantedCalls[0].unwanted)
		}
		if !reflect.DeepEqual(drv.wantedCalls[0].wanted, []int{2, 3, 4, 5}) {
			t.Fatalf("wanted=%v want [2 3 4 5]（保留缺集与字幕/未识别附属文件）", drv.wantedCalls[0].wanted)
		}
		if !reflect.DeepEqual(drv.startedHashes, []string{drv.returnedHash}) {
			t.Fatalf("选文件完成后必须调用 StartTorrents 恢复下载，实际 started=%v", drv.startedHashes)
		}
		hists, err := database.GetDownloadHistoryByHashes(ctx, []string{drv.returnedHash})
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hists[drv.returnedHash]; !ok || row.Episodes != "E03-E04" {
			t.Fatalf("downloadhistory.episodes 应仅记录实际下载的缺集 E03-E04，实际 ok=%v row=%+v", ok, row)
		}
	})

	// 2. 洗版模式（BestVersion=true）：严禁跳过已存在集数，整包直接非暂停下载
	t.Run("best_version_downloads_full_pack", func(t *testing.T) {
		drv := &partialWantedStubDriver{returnedHash: "bbbb111122223333444455556666777788889999", filesByAttempt: [][]downloader.TorrentFile{dlFiles}}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHTTPClient(torrentSrv.Client())

		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			BestVersion:  true,
			CompletedSet: map[int]bool{1: true, 2: true},
			MissingSet:   map[int]bool{3: true, 4: true},
		})
		if _, err := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{Title: packName, Enclosure: torrentURL}, ""); err != nil {
			t.Fatalf("DispatchDownload failed: %v", err)
		}
		if drv.addOpts[0].Paused || len(drv.wantedCalls) != 0 {
			t.Fatalf("洗版订阅不应暂停或调用 SetWantedFiles: paused=%v wantedCalls=%d", drv.addOpts[0].Paused, len(drv.wantedCalls))
		}
	})

	// 3. 关闭开关（H&R 整包保种）：直接整包下载
	t.Run("disabled_by_strategy_toggle", func(t *testing.T) {
		if err := database.SetConfig(ctx, "FilterSubscribeStrategy", map[string]any{
			"subscribe_skip_existing_episodes": false,
		}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = database.SetConfig(ctx, "FilterSubscribeStrategy", map[string]any{
				"subscribe_skip_existing_episodes": true,
			})
		}()

		drv := &partialWantedStubDriver{returnedHash: "cccc111122223333444455556666777788889999", filesByAttempt: [][]downloader.TorrentFile{dlFiles}}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())

		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			CompletedSet: map[int]bool{1: true, 2: true},
			MissingSet:   map[int]bool{3: true, 4: true},
		})
		if _, err := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{Title: packName, Enclosure: torrentURL}, ""); err != nil {
			t.Fatalf("DispatchDownload failed: %v", err)
		}
		if drv.addOpts[0].Paused || len(drv.wantedCalls) != 0 {
			t.Fatalf("关闭跳过开关后不应暂停或调用 SetWantedFiles: paused=%v wantedCalls=%d", drv.addOpts[0].Paused, len(drv.wantedCalls))
		}
	})

	// 4. SetWantedFiles 失败时必须仍调用 StartTorrents 避免种子永久卡死在暂停态，且历史如实记录全包 E01-E04
	t.Run("set_wanted_failure_still_resumes_and_records_full_episodes", func(t *testing.T) {
		drv := &partialWantedStubDriver{
			returnedHash:   "dddd111122223333444455556666777788889999",
			filesByAttempt: [][]downloader.TorrentFile{dlFiles},
			setWantedErr:   errors.New("qb temporary 500"),
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())

		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			CompletedSet: map[int]bool{1: true, 2: true},
			MissingSet:   map[int]bool{3: true, 4: true},
		})
		if _, err := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{Title: packName, Enclosure: torrentURL}, ""); err != nil {
			t.Fatalf("DispatchDownload failed: %v", err)
		}
		if !reflect.DeepEqual(drv.startedHashes, []string{drv.returnedHash}) {
			t.Fatalf("SetWantedFiles 失败时也必须调用 StartTorrents 恢复下载，实际 started=%v", drv.startedHashes)
		}
		hists, _ := database.GetDownloadHistoryByHashes(ctx, []string{drv.returnedHash})
		if row, ok := hists[drv.returnedHash]; !ok || row.Episodes != "E01-E04" {
			t.Fatalf("回退整包时 downloadhistory.episodes 应记录 E01-E04，实际 ok=%v row=%+v", ok, row)
		}
	})
}
