package chain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type unconfirmedStubDriver struct {
	calls atomic.Int32
}

func (d *unconfirmedStubDriver) Name() string                         { return "qb-unconfirmed-stub" }
func (d *unconfirmedStubDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *unconfirmedStubDriver) Ping(context.Context) (string, error) { return "v4.6.7", nil }
func (d *unconfirmedStubDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *unconfirmedStubDriver) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	d.calls.Add(1)
	return &downloader.AddResult{Hash: "", AlreadyExists: false, Unconfirmed: true}, nil
}
func (d *unconfirmedStubDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *unconfirmedStubDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *unconfirmedStubDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *unconfirmedStubDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *unconfirmedStubDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *unconfirmedStubDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *unconfirmedStubDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *unconfirmedStubDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *unconfirmedStubDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *unconfirmedStubDriver) Reannounce(context.Context, []string) error { return nil }

func buildIssue107TestTorrent(t *testing.T, name string) ([]byte, string) {
	t.Helper()
	raw, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example/announce",
		"info": map[string]any{
			"name":         name,
			"length":       int64(2048),
			"piece length": int64(16384),
			"pieces":       "01234567890123456789",
		},
	})
	if err != nil {
		t.Fatalf("构造测试种子失败: %v", err)
	}
	h, err := downloader.ComputeTorrentInfoHash(raw)
	if err != nil {
		t.Fatalf("计算测试种子 InfoHash 失败: %v", err)
	}
	return raw, h
}

func TestIssue107_DispatchDownload_MTorrentGenDlTokenAndNoFallback(t *testing.T) {
	ctx := context.Background()
	const testAPIKey = "test_api_key_placeholder"
	torrentBytes, wantHash := buildIssue107TestTorrent(t, "Demo.Movie.2026.2160p.mkv")

	// 独立下载节点：校验绝不携带 x-api-key
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			http.Error(w, "x-api-key leaked", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/dl/10001.torrent" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentBytes)
	}))
	defer dlSrv.Close()

	// MTorrent 换票服务
	var failMode atomic.Int32 // 0=ok, 1=403, 2=biz_err, 3=empty_data
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/torrent/genDlToken" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != testAPIKey {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_ = r.ParseForm()
		if r.PostForm.Get("id") != "10001" {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		switch failMode.Load() {
		case 1:
			http.Error(w, "forbidden "+testAPIKey, http.StatusForbidden)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "1002", "message": "token rejected " + testAPIKey, "data": nil})
		case 3:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "message": "SUCCESS", "data": ""})
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "0",
				"message": "SUCCESS",
				"data":    dlSrv.URL + "/dl/10001.torrent?sign=test_sig_placeholder",
			})
		}
	}))
	defer apiSrv.Close()

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "sub_issue107.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 写入仅配置 API Key、Cookie 为空的私有站 TestMTorrent
	_, err = database.Exec(ctx, `
		INSERT INTO site (id, name, domain, url, cookie, apikey, public, is_active)
		VALUES (101, 'TestMTorrent', 'tracker.example', ?, '', ?, 0, 1)`,
		apiSrv.URL, testAPIKey)
	if err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}

	mgr := downloader.NewMultiManager(nil)
	capDrv := &captureDownloaderDriver{name: "qb-main"}
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, capDrv)

	adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(apiSrv.Client())
	sub := &SubscribeRecord{
		ID:       107,
		Name:     "示例电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   107001,
		SavePath: "/downloads/movies",
		Username: "admin",
	}

	// 1. 正常换票 -> 必须以 TorrentBytes 提交，opts.URL 为空，绝不把 genDlToken 传给下载器
	gotHash, err := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteID:     101,
		SiteName:   "TestMTorrent",
		SiteDomain: "tracker.example",
		Title:      "Demo.Movie.2026.2160p",
		Enclosure:  apiSrv.URL + "/api/torrent/genDlToken?id=10001",
	}, "default")
	if err != nil {
		t.Fatalf("MTorrent 订阅分发下载失败: %v", err)
	}
	if gotHash != wantHash {
		t.Fatalf("期望返回真实 InfoHash=%s，实际=%q", wantHash, gotHash)
	}
	if len(capDrv.opts) != 1 || len(capDrv.opts[0].TorrentBytes) != len(torrentBytes) || capDrv.opts[0].URL != "" {
		t.Fatalf("下载器必须收到预拉取的 TorrentBytes 且 URL 为空，实际=%+v", capDrv.opts)
	}

	// 2. 私有站仅配置 API Key（Cookie 为空）在 403 / 业务错误码 / 空数据时必须报错且绝不调用 AddTorrent
	for _, tc := range []struct {
		name string
		mode int32
	}{
		{"HTTP 403", 1},
		{"业务错误码", 2},
		{"空 data", 3},
	} {
		failMode.Store(tc.mode)
		_, derr := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
			SiteID:     101,
			SiteName:   "TestMTorrent",
			SiteDomain: "tracker.example",
			Title:      "Demo.Movie.2026.2160p",
			Enclosure:  apiSrv.URL + "/api/torrent/genDlToken?id=10001",
		}, "default")
		if derr == nil {
			t.Fatalf("%s: 期望报错拦截，但返回 nil", tc.name)
		}
		if strings.Contains(derr.Error(), testAPIKey) {
			t.Fatalf("%s: 错误信息严禁泄露 API Key: %s", tc.name, derr.Error())
		}
		if len(capDrv.opts) != 1 {
			t.Fatalf("%s: 预拉取失败严禁回退调用 AddTorrent，实际调用次数=%d", tc.name, len(capDrv.opts))
		}
	}
}

func TestIssue107_DispatchDownload_UnconfirmedURLRejectsSuccess(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "sub_unconfirmed.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 公开直链但预拉取遇到网络失败 -> 回退 opts.URL 后下载器返回 Unconfirmed（空 Hash）
	unreachSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachURL := unreachSrv.URL + "/public/10002.torrent"
	unreachSrv.Close()
	if _, err := database.Exec(ctx, `
		INSERT INTO site (id, name, domain, url, public, is_active)
		VALUES (102, 'TestPublicSite', 'public.tracker.example', ?, 1, 1)`, unreachSrv.URL); err != nil {
		t.Fatalf("写入公开测试站点失败: %v", err)
	}

	mgr := downloader.NewMultiManager(nil)
	stubDrv := &unconfirmedStubDriver{}
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-unconfirmed-stub", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, stubDrv)

	adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database)
	sub := &SubscribeRecord{
		ID:       108,
		Name:     "公开测试片",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   108001,
		Username: "admin",
	}

	gotHash, err := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteName:   "TestPublicSite",
		SitePublic: true,
		Title:      "Public.Demo.2026.1080p",
		Enclosure:  unreachURL,
	}, "default")
	if err == nil || gotHash != "" {
		t.Fatalf("未确认下载任务创建时必须报错而非静默成功: hash=%q err=%v", gotHash, err)
	}
	if stubDrv.calls.Load() != 1 {
		t.Fatalf("公开直链网络超时应允许尝试回退下载器 1 次，实际=%d", stubDrv.calls.Load())
	}
	hist, herr := database.ListDownloadHistory(ctx, 1, 10)
	if herr != nil || len(hist) != 0 {
		t.Fatalf("未确认创建任务不得写入下载历史: err=%v hist=%+v", herr, hist)
	}
}
