package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue537TrackersStubDriver struct {
	batch3dTrackerMsgDriver
	singleTrackers    map[string][]string
	singleErr         error
	singleTrackerHits atomic.Int32
}

func (d *issue537TrackersStubDriver) FetchTorrentTrackers(_ context.Context, hash string) ([]string, error) {
	d.singleTrackerHits.Add(1)
	if d.singleErr != nil {
		return nil, d.singleErr
	}
	return d.singleTrackers[strings.ToLower(strings.TrimSpace(hash))], nil
}

func openIssue537TestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("database.Migrate failed: %v", err)
	}
	return database
}

func TestIssue537_ListDownloadersTrackersNoNPlus1AndGetDownloadContextOnDemand(t *testing.T) {
	ctx := context.Background()
	database := openIssue537TestDB(t, "issue537.db")

	const hashQB = "1111111111111111111111111111111111111111"
	const hashTR = "2222222222222222222222222222222222222222"

	qbDrv := &issue537TrackersStubDriver{
		batch3dTrackerMsgDriver: batch3dTrackerMsgDriver{
			name: "qb-537",
			items: []downloader.TorrentItem{
				{
					Hash:       hashQB,
					Name:       "QB.Anime.S01.mkv",
					Tracker:    "https://qb1.example.test:8443/announce?passkey=QB_PK_1",
					Trackers:   []string{"https://qb1.example.test:8443/announce?passkey=QB_PK_1"},
					TrackerMsg: "Working",
				},
			},
		},
		singleTrackers: map[string][]string{
			hashQB: {
				"https://qb1.example.test:8443/announce?passkey=QB_PK_1",
				"udp://qb2.example.test:6969/announce?authkey=QB_AK_2",
				"** [DHT] **",
			},
		},
	}
	trDrv := &issue537TrackersStubDriver{
		batch3dTrackerMsgDriver: batch3dTrackerMsgDriver{
			name: "tr-537",
			items: []downloader.TorrentItem{
				{
					Hash:    hashTR,
					Name:    "TR.Movie.2025.mkv",
					Tracker: "https://tr1.example.test/announce?passkey=TR_PK_1",
					Trackers: []string{
						"https://tr1.example.test/announce?passkey=TR_PK_1",
						"http://[2001:db8::9]:8080/announce?token=TR_TK_2",
						"https://TR1.EXAMPLE.TEST/dup/announce?passkey=TR_PK_DUP",
					},
					TrackerMsg: "OK",
				},
			},
		},
	}

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-537", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, qbDrv)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "tr-537", Type: downloader.TypeTransmission, Enabled: true}, trDrv)

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:         database,
		Downloader: dlMgr,
	})

	// 1. 全量快照：严禁调用 FetchTorrentTrackers（零 N+1），且全部 tracker 均严格脱敏去重保序
	snaps, err := caps.Downloader.ListDownloaders(ctx)
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if qbDrv.singleTrackerHits.Load() != 0 || trDrv.singleTrackerHits.Load() != 0 {
		t.Fatalf("ListDownloaders must not invoke FetchTorrentTrackers (qb=%d, tr=%d)",
			qbDrv.singleTrackerHits.Load(), trDrv.singleTrackerHits.Load())
	}
	rawSnaps, _ := json.Marshal(snaps)
	for _, secret := range []string{"QB_PK_1", "QB_AK_2", "TR_PK_1", "TR_TK_2", "TR_PK_DUP", "announce"} {
		if strings.Contains(string(rawSnaps), secret) {
			t.Fatalf("ListDownloaders leaked %q: %s", secret, string(rawSnaps))
		}
	}
	var decodedSnaps []struct {
		Name     string                        `json:"name"`
		Torrents []pluginsdk.DownloaderTorrent `json:"torrents"`
	}
	if err := json.Unmarshal(rawSnaps, &decodedSnaps); err != nil {
		t.Fatalf("unmarshal snapshots failed: %v", err)
	}
	snapByName := map[string][]pluginsdk.DownloaderTorrent{}
	for _, s := range decodedSnaps {
		snapByName[s.Name] = s.Torrents
	}
	if !slices.Equal(snapByName["qb-537"][0].Trackers, []string{"https://qb1.example.test:8443"}) {
		t.Fatalf("qb snapshot trackers mismatch: %v", snapByName["qb-537"][0].Trackers)
	}
	if !slices.Equal(snapByName["tr-537"][0].Trackers, []string{"https://tr1.example.test", "http://[2001:db8::9]:8080"}) {
		t.Fatalf("tr snapshot trackers mismatch: %v", snapByName["tr-537"][0].Trackers)
	}

	// 2. 写入下载历史（含显式非 TMDB 主身份 + 辅助 TMDBID，以及仅 Douban/TMDB 存量记录）
	_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads/anime",
		Type:         "电视剧",
		Title:        "邦邦示例番",
		Year:         "2025",
		TMDBID:       900537,
		BangumiID:    400537,
		MediaSource:  "bangumi",
		MediaID:      "400537",
		Downloader:   "qb-537",
		DownloadHash: hashQB,
		TorrentName:  "Bangumi.Sample.S01.mkv",
		TorrentSite:  "ExamplePT",
		Date:         "2026-01-02 10:00:00",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory(qb) failed: %v", err)
	}
	_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads/movies",
		Type:         "电影",
		Title:        "仅豆瓣电影",
		Year:         "2024",
		DoubanID:     "35123456",
		Downloader:   "tr-537",
		DownloadHash: hashTR,
		TorrentName:  "Douban.Movie.2024.mkv",
		TorrentSite:  "ExamplePT2",
		Date:         "2026-01-01 10:00:00",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory(tr) failed: %v", err)
	}
	_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads/movies2",
		Type:         "电影",
		Title:        "仅 TMDB 电影",
		Year:         "2023",
		TMDBID:       550,
		DownloadHash: "3333333333333333333333333333333333333333",
		TorrentName:  "TMDB.Movie.2023.mkv",
		Date:         "2025-12-31 10:00:00",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory(tmdb) failed: %v", err)
	}

	// 3. 验证 ListDownloadHistory 媒体身份映射
	page, err := caps.DownloadHistory.ListDownloadHistory(ctx, pluginsdk.ListDownloadHistoryRequest{Page: 1, Count: 10})
	if err != nil {
		t.Fatalf("ListDownloadHistory failed: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("expected 3 history items, got %d", len(page.Items))
	}
	if page.Items[0].MediaSource != "bangumi" || page.Items[0].MediaID != "400537" {
		t.Fatalf("item[0] expected bangumi/400537, got %+v", page.Items[0])
	}
	if page.Items[1].MediaSource != "douban" || page.Items[1].MediaID != "35123456" {
		t.Fatalf("item[1] expected douban/35123456, got %+v", page.Items[1])
	}
	if page.Items[2].MediaSource != "tmdb" || page.Items[2].MediaID != "550" {
		t.Fatalf("item[2] expected tmdb/550, got %+v", page.Items[2])
	}

	// 4. 验证 GetDownloadContext 单种按需拉取完整脱敏 trackers（单次调用）与媒体身份投影
	dlCtx, err := caps.DownloadContext.GetDownloadContext(ctx, hashQB)
	if err != nil {
		t.Fatalf("GetDownloadContext(qb) failed: %v", err)
	}
	if qbDrv.singleTrackerHits.Load() != 1 {
		t.Fatalf("expected 1 on-demand single tracker fetch, got %d", qbDrv.singleTrackerHits.Load())
	}
	if dlCtx.MediaSource != "bangumi" || dlCtx.MediaID != "400537" {
		t.Fatalf("GetDownloadContext media identity mismatch: %+v", dlCtx)
	}
	wantCtxTrackers := []string{"https://qb1.example.test:8443", "udp://qb2.example.test:6969"}
	if !slices.Equal(dlCtx.Trackers, wantCtxTrackers) {
		t.Fatalf("GetDownloadContext trackers = %v, want %v", dlCtx.Trackers, wantCtxTrackers)
	}

	// 5. 当单种 FetchTorrentTrackers 失败时优雅回退到快照单 tracker
	qbDrv.singleErr = errors.New("temporary timeout")
	dlCtxFallback, err := caps.DownloadContext.GetDownloadContext(ctx, hashQB)
	if err != nil {
		t.Fatalf("GetDownloadContext fallback failed: %v", err)
	}
	if !slices.Equal(dlCtxFallback.Trackers, []string{"https://qb1.example.test:8443"}) {
		t.Fatalf("expected fallback to snapshot single tracker, got %v", dlCtxFallback.Trackers)
	}
}

func TestIssue537_WebDownloadAddPropagatesContextWithoutExtraExternalIO(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue537_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3898,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue537_web.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue537_secret_001",
		ResourceSecretKey:                "issue537_res_secret_001",
		APIToken:                         apiKey,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("database.Migrate failed: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging.NewManager failed: %v", err)
	}
	defer func() { _ = logMgr.Close(ctx) }()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}

	bus := eventbus.New(16)
	defer bus.Close()

	var (
		mu         sync.Mutex
		gotPayload map[string]any
	)
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			mu.Lock()
			gotPayload = m
			mu.Unlock()
		}
	})
	defer unsub()

	drv := &h03ConcurrentQBStubDriver{name: "Issue537QB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "Issue537QB",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, drv)

	srv := NewServer(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Bus:        bus,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const targetHash = "4444444444444444444444444444444444444444"
	reqBody := map[string]any{
		"downloader": "Issue537QB",
		"save_path":  "/downloads/anime",
		"torrent_in": map[string]any{
			"title":     "Sample.Anime.S01E01.1080p",
			"enclosure": "magnet:?xt=urn:btih:" + targetHash,
			"site_name": "ExampleAnimeSite",
		},
		"media_in": map[string]any{
			"title":        "测试动漫",
			"year":         "2026",
			"type":         "电视剧",
			"tmdbid":       250537,
			"bangumiid":    450537,
			"media_source": "bangumi",
			"media_id":     "450537",
			"genre_ids":    []int{16, 10759},
			"seasons":      "S01",
			"episodes":     "E01",
		},
	}
	rawBody, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/download/add failed: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/download/add status=%d body=%s", resp.StatusCode, string(respBody))
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ready := gotPayload != nil
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	payload := gotPayload
	mu.Unlock()
	if payload == nil {
		t.Fatalf("expected EventDownloadAdded payload")
	}
	if payload["site_name"] != "ExampleAnimeSite" {
		t.Fatalf("site_name = %v, want ExampleAnimeSite", payload["site_name"])
	}
	if payload["type"] != "电视剧" {
		t.Fatalf("type = %v, want 电视剧", payload["type"])
	}
	if payload["media_source"] != "bangumi" || payload["media_id"] != "450537" {
		t.Fatalf("media identity mismatch: source=%v id=%v", payload["media_source"], payload["media_id"])
	}
	if gotGenres, ok := payload["genre_ids"].([]int); !ok || !slices.Equal(gotGenres, []int{16, 10759}) {
		t.Fatalf("genre_ids = %#v, want [16 10759]", payload["genre_ids"])
	}
}
