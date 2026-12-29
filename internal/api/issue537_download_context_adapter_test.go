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
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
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

func TestIssue560_ListDownloadersQB51IncludeTrackersAndLegacyFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("qb_5_1_snapshot_returns_all_sanitized_trackers_without_history_and_zero_n_plus_1", func(t *testing.T) {
		database := openIssue537TestDB(t, "issue560_qb51.db")

		const (
			hashCrossSeed = "5555555555555555555555555555555555555555"
			hashPaused    = "6666666666666666666666666666666666666666"
		)
		var infoCalls atomic.Int32
		var includeTrackersCalls atomic.Int32
		var trackerEndpointCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/transfer/info":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"dl_info_speed":     1024,
					"up_info_speed":     4096,
					"connection_status": "connected",
				})
			case "/api/v2/sync/maindata":
				// 模拟真实 qB 5.1：GetTransferStats 先访问 sync/maindata（仅单条 tracker，无 trackers 列表）
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         1,
					"full_update": true,
					"torrents": map[string]any{
						hashCrossSeed: map[string]any{
							"name":    "CrossSeed.NoHistory.S01.mkv",
							"size":    10000,
							"state":   "uploading",
							"tracker": "https://tracker1.example.com/announce?passkey=SECRET_PK_1",
						},
					},
					"server_state": map[string]any{
						"free_space_on_disk": int64(500_000_000),
					},
				})
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				if r.URL.Query().Get("includeTrackers") == "true" {
					includeTrackersCalls.Add(1)
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":    hashCrossSeed,
						"name":    "CrossSeed.NoHistory.S01.mkv",
						"size":    10000,
						"state":   "uploading",
						"tracker": "https://tracker1.example.com/announce?passkey=SECRET_PK_1",
						"trackers": []map[string]any{
							{"url": "** [DHT] **", "msg": "working"},
							{"url": "** [PeX] **", "msg": ""},
							{"url": "** [LSD] **", "msg": ""},
							{"url": "https://tracker1.example.com/custom/announce?passkey=SECRET_PK_1", "msg": ""},
							{"url": "https://tracker2.example.org:8443/announce?authkey=SECRET_AK_2", "msg": "Unregistered torrent"},
							{"url": "https://TRACKER1.EXAMPLE.COM/dup/announce?token=SECRET_TK_DUP", "msg": ""},
							{"url": "udp://tracker3.example.net:6969/announce?token=SECRET_TK_3", "msg": ""},
						},
					},
					{
						"hash":    hashPaused,
						"name":    "CrossSeed.Paused.NoHistory.mkv",
						"size":    20000,
						"state":   "stoppedUP",
						"tracker": "",
						"trackers": []map[string]any{
							{"url": "** [DHT] **", "msg": ""},
							{"url": "https://tracker2.example.org:8443/announce?passkey=SECRET_PK_PAUSED", "msg": ""},
							{"url": "https://tracker1.example.com/announce?passkey=SECRET_PK_1", "msg": ""},
						},
					},
				})
			case "/api/v2/torrents/trackers":
				trackerEndpointCalls.Add(1)
				http.Error(w, "snapshot must not invoke /api/v2/torrents/trackers", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qbClient, err := downloader.NewQBittorrentClient(downloader.InstanceConfig{
			Name:    "qb-560-v51",
			Type:    downloader.TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-560-v51", Type: downloader.TypeQBittorrent, Enabled: true, Default: true,
		}, qbClient)

		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			DB:         database,
			Downloader: dlMgr,
		})

		snaps, err := caps.Downloader.ListDownloaders(ctx)
		if err != nil {
			t.Fatalf("ListDownloaders failed: %v", err)
		}
		if trackerEndpointCalls.Load() != 0 {
			t.Fatalf("ListDownloaders must not invoke /api/v2/torrents/trackers (got %d calls)", trackerEndpointCalls.Load())
		}
		if infoCalls.Load() != 1 || includeTrackersCalls.Load() != 1 {
			t.Fatalf("expected 1 /torrents/info?includeTrackers=true call, got info=%d withFlag=%d",
				infoCalls.Load(), includeTrackersCalls.Load())
		}

		rawSnaps, err := json.Marshal(snaps)
		if err != nil {
			t.Fatalf("marshal snapshots failed: %v", err)
		}
		for _, secret := range []string{"SECRET_PK_1", "SECRET_AK_2", "SECRET_TK_DUP", "SECRET_TK_3", "SECRET_PK_PAUSED", "announce", "passkey", "authkey", "token", "[DHT]"} {
			if strings.Contains(string(rawSnaps), secret) {
				t.Fatalf("ListDownloaders leaked %q: %s", secret, string(rawSnaps))
			}
		}

		var decoded []struct {
			Name     string                        `json:"name"`
			Torrents []pluginsdk.DownloaderTorrent `json:"torrents"`
		}
		if err := json.Unmarshal(rawSnaps, &decoded); err != nil {
			t.Fatalf("unmarshal snapshots failed: %v", err)
		}
		if len(decoded) != 1 || len(decoded[0].Torrents) != 2 {
			t.Fatalf("unexpected decoded snapshots: %+v", decoded)
		}
		byHash := map[string]pluginsdk.DownloaderTorrent{}
		for _, tor := range decoded[0].Torrents {
			byHash[tor.Hash] = tor
		}

		wantCross := []string{
			"https://tracker1.example.com",
			"https://tracker2.example.org:8443",
			"udp://tracker3.example.net:6969",
		}
		if got := byHash[hashCrossSeed]; got.Tracker != "https://tracker1.example.com" || !slices.Equal(got.Trackers, wantCross) || got.TrackerMsg != "Unregistered torrent" {
			t.Fatalf("cross-seed snapshot mismatch: tracker=%q trackers=%v msg=%q", got.Tracker, got.Trackers, got.TrackerMsg)
		}

		wantPaused := []string{
			"https://tracker2.example.org:8443",
			"https://tracker1.example.com",
		}
		if got := byHash[hashPaused]; got.Tracker != "https://tracker2.example.org:8443" || !slices.Equal(got.Trackers, wantPaused) {
			t.Fatalf("paused cross-seed snapshot mismatch: tracker=%q trackers=%v", got.Tracker, got.Trackers)
		}

		// 无下载历史辅种调用 GetDownloadContext 仍返回 NotFound，确认全量 trackers 已由快照直接覆盖
		if _, err := caps.DownloadContext.GetDownloadContext(ctx, hashCrossSeed); !errors.Is(err, pluginhost.ErrDownloadContextNotFound) {
			t.Fatalf("expected ErrDownloadContextNotFound for cross-seed without history, got %v", err)
		}
	})

	t.Run("legacy_qb_snapshot_falls_back_to_single_sanitized_tracker_without_extra_requests", func(t *testing.T) {
		database := openIssue537TestDB(t, "issue560_legacy.db")

		const hashLegacy = "7777777777777777777777777777777777777777"
		var infoCalls atomic.Int32
		var includeTrackersCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/transfer/info":
				_ = json.NewEncoder(w).Encode(map[string]any{"connection_status": "connected"})
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				if r.URL.Query().Has("includeTrackers") {
					includeTrackersCalls.Add(1)
				}
				// 旧版 qB < 5.1 忽略未知参数，不返回 trackers 字段
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":    hashLegacy,
						"name":    "Legacy.QB.NoTrackersField.mkv",
						"size":    4096,
						"state":   "uploading",
						"tracker": "https://tracker1.example.com:8443/secretpath/announce?passkey=LEGACY_SECRET",
					},
				})
			case "/api/v2/torrents/trackers":
				// 仅返回空数组，模拟旧版 qB 无 tracker 错误消息；不应影响快照单条回退语义
				_, _ = w.Write([]byte("[]"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qbClient, err := downloader.NewQBittorrentClient(downloader.InstanceConfig{
			Name:    "qb-560-legacy",
			Type:    downloader.TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-560-legacy", Type: downloader.TypeQBittorrent, Enabled: true, Default: true,
		}, qbClient)

		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			DB:         database,
			Downloader: dlMgr,
		})

		snaps, err := caps.Downloader.ListDownloaders(ctx)
		if err != nil {
			t.Fatalf("ListDownloaders(legacy) failed: %v", err)
		}
		if infoCalls.Load() != 1 || includeTrackersCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 /torrents/info call without extra retry, got info=%d withFlag=%d",
				infoCalls.Load(), includeTrackersCalls.Load())
		}
		rawSnaps, _ := json.Marshal(snaps)
		for _, secret := range []string{"LEGACY_SECRET", "secretpath", "announce", "passkey"} {
			if strings.Contains(string(rawSnaps), secret) {
				t.Fatalf("legacy ListDownloaders leaked %q: %s", secret, string(rawSnaps))
			}
		}
		var decoded []struct {
			Torrents []pluginsdk.DownloaderTorrent `json:"torrents"`
		}
		if err := json.Unmarshal(rawSnaps, &decoded); err != nil {
			t.Fatalf("unmarshal legacy snapshots failed: %v", err)
		}
		if len(decoded) != 1 || len(decoded[0].Torrents) != 1 {
			t.Fatalf("unexpected legacy snapshot: %+v", decoded)
		}
		got := decoded[0].Torrents[0]
		if got.Tracker != "https://tracker1.example.com:8443" || !slices.Equal(got.Trackers, []string{"https://tracker1.example.com:8443"}) {
			t.Fatalf("legacy fallback trackers mismatch: tracker=%q trackers=%v", got.Tracker, got.Trackers)
		}
	})
}

type issue561StubMetaGW struct {
	detail *domain.MediaInfo
}

func (g *issue561StubMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *issue561StubMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g *issue561StubMetaGW) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g *issue561StubMetaGW) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *issue561StubMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *issue561StubMetaGW) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue561_WebAndMCPDownloadAddGenreIDsTriState(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue561_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue561.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue561_secret_001",
		ResourceSecretKey:                "issue561_res_secret_001",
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

	bus := eventbus.New(32)
	defer bus.Close()

	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			mu.Lock()
			payloads = append(payloads, m)
			mu.Unlock()
		}
	})
	defer unsub()

	waitPayload := func(wantCount int) map[string]any {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(payloads)
			var last map[string]any
			if n >= wantCount {
				last = payloads[wantCount-1]
			}
			mu.Unlock()
			if last != nil {
				return last
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for EventDownloadAdded #%d", wantCount)
		return nil
	}

	drv := &h03ConcurrentQBStubDriver{name: "Issue561QB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "Issue561QB",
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

	postWeb := func(hash string, mediaIn map[string]any) {
		t.Helper()
		body := map[string]any{
			"downloader": "Issue561QB",
			"save_path":  "/downloads/test",
			"torrent_in": map[string]any{
				"title":     "Sample.561." + hash[:6],
				"enclosure": "magnet:?xt=urn:btih:" + hash,
				"site_name": "ExampleSite",
			},
			"media_in": mediaIn,
		}
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(raw))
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
	}

	// 1. Web: 显式空数组 genre_ids: [] -> 保留非 nil 空切片
	postWeb("1111111111111111111111111111111111111561", map[string]any{
		"title":     "无题材样本",
		"type":      "电影",
		"genre_ids": []int{},
	})
	p1 := waitPayload(1)
	if got, ok := p1["genre_ids"].([]int); !ok || got == nil || len(got) != 0 {
		t.Fatalf("Web empty genre_ids should be non-nil []int{}, got %#v", p1["genre_ids"])
	}

	// 2. Web: 未传 genre_ids -> 省略该键
	postWeb("2222222222222222222222222222222222222561", map[string]any{
		"title": "未知题材样本",
		"type":  "电影",
	})
	p2 := waitPayload(2)
	if _, exists := p2["genre_ids"]; exists {
		t.Fatalf("Web omitted genre_ids must not set key, got %#v", p2["genre_ids"])
	}

	// 3. Web: 全非法非正数 genre_ids -> 不误当已知空列表，省略该键
	postWeb("3333333333333333333333333333333333333561", map[string]any{
		"title":     "脏题材样本",
		"type":      "电影",
		"genre_ids": []int{0, -5},
	})
	p3 := waitPayload(3)
	if _, exists := p3["genre_ids"]; exists {
		t.Fatalf("Web invalid-only genre_ids must not set key, got %#v", p3["genre_ids"])
	}

	// 4. MCP: 有题材、已知空列表、未知三态
	metaGW := &issue561StubMetaGW{}
	mcpBackend := NewMCPBackend(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Downloader: dlMgr,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		MediaChain: chain.NewMediaChain(nil, metaGW),
		Bus:        bus,
	})

	metaGW.detail = &domain.MediaInfo{Title: "MCP 动漫", Type: domain.MediaTypeTV, TMDBID: 5611, GenreIDs: []int{16, 18}}
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:4444444444444444444444444444444444444561",
		"downloader": "Issue561QB",
		"save_path":  "/downloads/mcp",
		"title":      "MCP.Anime.S01E01",
		"tmdbid":     5611,
	}); !ok || err != nil {
		t.Fatalf("MCP add (non-empty) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	p4 := waitPayload(4)
	if got, ok := p4["genre_ids"].([]int); !ok || !slices.Equal(got, []int{16, 18}) {
		t.Fatalf("MCP non-empty genre_ids = %#v, want [16 18]", p4["genre_ids"])
	}

	metaGW.detail = &domain.MediaInfo{Title: "MCP 无题材", Type: domain.MediaTypeMovie, TMDBID: 5612, GenreIDs: []int{}}
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:5555555555555555555555555555555555555561",
		"downloader": "Issue561QB",
		"save_path":  "/downloads/mcp",
		"title":      "MCP.NoGenre.2026",
		"tmdbid":     5612,
	}); !ok || err != nil {
		t.Fatalf("MCP add (empty) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	p5 := waitPayload(5)
	if got, ok := p5["genre_ids"].([]int); !ok || got == nil || len(got) != 0 {
		t.Fatalf("MCP empty genre_ids should be non-nil []int{}, got %#v", p5["genre_ids"])
	}

	metaGW.detail = &domain.MediaInfo{Title: "MCP 未知题材", Type: domain.MediaTypeMovie, TMDBID: 5613, GenreIDs: nil}
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:6666666666666666666666666666666666666561",
		"downloader": "Issue561QB",
		"save_path":  "/downloads/mcp",
		"title":      "MCP.UnknownGenre.2026",
		"tmdbid":     5613,
	}); !ok || err != nil {
		t.Fatalf("MCP add (unknown) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	p6 := waitPayload(6)
	if _, exists := p6["genre_ids"]; exists {
		t.Fatalf("MCP unknown genre_ids must omit key, got %#v", p6["genre_ids"])
	}
}
