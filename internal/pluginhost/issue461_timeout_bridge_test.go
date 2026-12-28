package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type slowListDownloaderGateway struct {
	listFn func(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error)
}

func (g *slowListDownloaderGateway) ListDownloaders(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return g.listFn(ctx)
}

func (g *slowListDownloaderGateway) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return true, "ok", nil
}

func TestIssue461_HostBridgeEndToEndListDownloadersAndFetchSiteTorrentTimeout(t *testing.T) {
	origAllow := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	t.Cleanup(func() {
		siteFetchAllowLoopbackForTest = origAllow
	})

	rawTorrent := buildValidMockTorrentBytes()
	siteCanceledCh := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(150 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="slow-site.torrent"`)
			_, _ = w.Write(rawTorrent)
		case <-r.Context().Done():
			select {
			case siteCanceledCh <- struct{}{}:
			default:
			}
		}
	}))
	defer upstream.Close()

	dlCanceledCh := make(chan struct{}, 1)
	dlGW := &slowListDownloaderGateway{
		listFn: func(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
			timer := time.NewTimer(150 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return []pluginsdk.DownloaderSnapshot{
					{Name: "qb-main", Type: "qbittorrent"},
					{Name: "tr-archive", Type: "transmission"},
				}, nil
			case <-ctx.Done():
				select {
				case dlCanceledCh <- struct{}{}:
				default:
				}
				return nil, ctx.Err()
			}
		},
	}

	siteProvider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "MockSlowSite",
				Domain:  "mock-slow.example.test",
				URL:     upstream.URL,
				Enabled: true,
				Schema:  "NexusPhp",
				Timeout: 60,
			},
		},
	}

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Downloader: dlGW,
		Sites:      siteProvider,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	const token = "tok-issue-461-bridge"
	registerBridgeTestPlugin(
		mgr,
		"TimeoutBridgeTest",
		token,
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermSiteFetch},
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermSiteFetch},
	)

	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, token)
	// 将常规默认超时调短为 50ms，验证 ListDownloaders 与 FetchSiteTorrent 在无 ctx deadline 时均不被常规短默认截断
	cli.SetTimeout(50 * time.Millisecond)

	dls, err := cli.ListDownloaders(context.Background())
	if err != nil || len(dls) != 2 {
		t.Fatalf("ListDownloaders over UDS failed: len=%d err=%v", len(dls), err)
	}

	torResp, err := cli.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
		SiteID:         1,
		TorrentID:      "1001",
		TimeoutSeconds: 60,
	})
	if err != nil || torResp == nil || !bytes.Equal(torResp.Data, rawTorrent) {
		t.Fatalf("FetchSiteTorrent over UDS failed: resp=%+v err=%v", torResp, err)
	}

	// 客户端传入更短 ctx deadline 时，两接口均返回 context.DeadlineExceeded 且取消信号透传至宿主端
	shortDLCtx, cancelDL := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelDL()
	if _, err := cli.ListDownloaders(shortDLCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded for ListDownloaders on short ctx, got %v", err)
	}
	select {
	case <-dlCanceledCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected ListDownloaders host ctx canceled after client timeout")
	}

	shortSiteCtx, cancelSite := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelSite()
	if _, err := cli.FetchSiteTorrent(shortSiteCtx, pluginsdk.SiteFetchTorrentRequest{
		SiteID:         1,
		TorrentID:      "1001",
		TimeoutSeconds: 60,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded for FetchSiteTorrent on short ctx, got %v", err)
	}
	select {
	case <-siteCanceledCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected FetchSiteTorrent upstream request ctx canceled after client timeout")
	}
}
