package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type cookieCaptureDriver struct {
	opts []downloader.AddOptions
	hash string
}

func (d *cookieCaptureDriver) Name() string                         { return "cookie-cap" }
func (d *cookieCaptureDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *cookieCaptureDriver) Ping(context.Context) (string, error) { return "v5.2.0", nil }
func (d *cookieCaptureDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *cookieCaptureDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.opts = append(d.opts, opts)
	h := d.hash
	if h == "" {
		h, _ = downloader.ExtractInfoHash(opts.TorrentBytes, opts.Magnet)
	}
	return &downloader.AddResult{Hash: h}, nil
}
func (d *cookieCaptureDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *cookieCaptureDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *cookieCaptureDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *cookieCaptureDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *cookieCaptureDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *cookieCaptureDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *cookieCaptureDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *cookieCaptureDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *cookieCaptureDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *cookieCaptureDriver) Reannounce(context.Context, []string) error { return nil }

func TestDispatchDownload_BackfillsSiteProxyAndDropsDownloaderCookie(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "proxy_cookie.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	torrentBytes, wantHash := buildIssue107TestTorrent(t, "Proxy.Backfill.2026.1080p.mkv")
	var directHits, proxyHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentBytes)
	}))
	defer directSrv.Close()

	var factoryCalledWith []bool
	proxySiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "c_secure_uid=supersecret" {
			http.Error(w, "missing cookie", http.StatusForbidden)
			return
		}
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentBytes)
	}))
	defer proxySiteSrv.Close()

	siteProxyRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "ProxyPrivatePT",
		Domain:   "proxy-pt.example",
		URL:      "https://proxy-pt.example",
		Cookie:   "c_secure_uid=supersecret",
		Proxy:    1,
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	siteIDProxy := siteProxyRow.ID
	siteDirectRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "DirectPrivatePT",
		Domain:   "direct-pt.example",
		URL:      "https://direct-pt.example",
		Cookie:   "c_secure_uid=directsecret",
		Proxy:    0,
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	siteIDDirect := siteDirectRow.ID

	mgr := downloader.NewMultiManager(nil)
	capDrv := &cookieCaptureDriver{}
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "cookie-cap", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, capDrv)

	adapter := NewDownloaderDispatcherAdapter(mgr).
		WithHistoryDB(database).
		WithHTTPClientFactory(func(_ context.Context, useProxy bool) *http.Client {
			factoryCalledWith = append(factoryCalledWith, useProxy)
			if useProxy {
				return proxySiteSrv.Client()
			}
			return directSrv.Client()
		})

	sub := &SubscribeRecord{
		ID:       901,
		Name:     "代理测试片",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   901001,
		Username: "admin",
	}

	// 1. 传入 SiteProxy=false，但 DB 中 Proxy=1 -> 必须回补为 useProxy=true，且绝不透传 Cookie 给下载器
	gotHash, err := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteID:    siteIDProxy,
		SiteName:  "ProxyPrivatePT",
		SiteProxy: false,
		Title:     "Proxy.Backfill.2026.1080p",
		Enclosure: proxySiteSrv.URL + "/download.php?id=1",
	}, "default")
	if err != nil || gotHash != wantHash {
		t.Fatalf("代理站预拉失败: hash=%q err=%v", gotHash, err)
	}
	if len(factoryCalledWith) != 1 || !factoryCalledWith[0] {
		t.Fatalf("期望回补 Proxy=1 并以 useProxy=true 调用 factory，实际=%v", factoryCalledWith)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("期望命中代理客户端请求 1 次，实际=%d", proxyHits.Load())
	}
	if len(capDrv.opts) != 1 || capDrv.opts[0].Cookie != "" {
		t.Fatalf("下载器 AddOptions.Cookie 必须为空，实际=%q", capDrv.opts[0].Cookie)
	}

	// 2. DB 中 Proxy=0 -> 必须以 useProxy=false 调用 factory，且磁力/直链同样不透传 Cookie
	gotHash, err = adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteID:     siteIDDirect,
		SiteName:   "DirectPrivatePT",
		SiteCookie: "c_secure_uid=directsecret",
		Title:      "Direct.Backfill.2026.1080p",
		Enclosure:  directSrv.URL + "/download.php?id=2",
	}, "default")
	if err != nil || gotHash != wantHash {
		t.Fatalf("直连站预拉失败: hash=%q err=%v", gotHash, err)
	}
	if len(factoryCalledWith) != 2 || factoryCalledWith[1] {
		t.Fatalf("期望以 useProxy=false 调用 factory，实际=%v", factoryCalledWith)
	}
	if directHits.Load() != 1 {
		t.Fatalf("期望命中直连客户端请求 1 次，实际=%d", directHits.Load())
	}
	if len(capDrv.opts) != 2 || capDrv.opts[1].Cookie != "" {
		t.Fatalf("下载器 AddOptions.Cookie 必须为空，实际=%q", capDrv.opts[1].Cookie)
	}

	// 3. 磁力链接同样不向下载器透传站点登录 Cookie
	const magHash = "9999999999999999999999999999999999999999"
	gotHash, err = adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteID:     siteIDProxy,
		SiteName:   "ProxyPrivatePT",
		SiteCookie: "c_secure_uid=supersecret",
		Title:      "Magnet.NoCookie.2026.1080p",
		Enclosure:  "magnet:?xt=urn:btih:" + magHash,
	}, "default")
	if err != nil || gotHash != magHash {
		t.Fatalf("磁力推送失败: hash=%q err=%v", gotHash, err)
	}
	if len(capDrv.opts) != 3 || capDrv.opts[2].Cookie != "" {
		t.Fatalf("磁力推送时下载器 AddOptions.Cookie 必须为空，实际=%q", capDrv.opts[2].Cookie)
	}
}
