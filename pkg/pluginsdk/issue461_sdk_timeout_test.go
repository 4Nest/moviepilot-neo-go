package pluginsdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"
)

func TestIssue461_ProxyFetchTimeoutBudgetsAndSetTimeoutInteraction(t *testing.T) {
	cli := NewHostClient("/tmp/unused-issue461.sock", "tok")

	// 1. FetchSiteTorrent：宿主上限 60s，无 deadline 时默认预算必须覆盖 60s + 10s 余量
	cases := []struct {
		name              string
		setTimeout        time.Duration
		requestedSec      int
		defaultHostBudget time.Duration
		maxHostBudget     time.Duration
		want              time.Duration
	}{
		{
			name:              "FetchSiteTorrent 默认无 TimeoutSeconds 覆盖宿主 60s 上限+余量",
			requestedSec:      0,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent 负值 TimeoutSeconds 回退宿主 60s 上限+余量",
			requestedSec:      -10,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent TimeoutSeconds=20 保留常规默认 35s",
			requestedSec:      20,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              DefaultHostClientTimeout,
		},
		{
			name:              "FetchSiteTorrent TimeoutSeconds=45 放宽至 55s",
			requestedSec:      45,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              55 * time.Second,
		},
		{
			name:              "FetchSiteTorrent TimeoutSeconds=60 对齐 70s",
			requestedSec:      60,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent 超出宿主上限封顶至 60s+10s",
			requestedSec:      180,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent 极大 TimeoutSeconds 防溢出封顶至 70s",
			requestedSec:      math.MaxInt,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent 在 SetTimeout 调小时仍保护 70s 预算",
			setTimeout:        10 * time.Second,
			requestedSec:      60,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchSiteTorrent 在 SetTimeout 增大时不截短",
			setTimeout:        2 * time.Minute,
			requestedSec:      60,
			defaultHostBudget: siteFetchTorrentHostMaxTimeout,
			maxHostBudget:     siteFetchTorrentHostMaxTimeout,
			want:              2 * time.Minute,
		},
		{
			name:              "SiteFetch 默认覆盖宿主 30s 上限+流控余量",
			requestedSec:      0,
			defaultHostBudget: siteFetchHostMaxTimeout,
			maxHostBudget:     siteFetchHostMaxTimeout,
			want:              40 * time.Second,
		},
		{
			name:              "SiteFetch TimeoutSeconds=30 对齐 40s",
			requestedSec:      30,
			defaultHostBudget: siteFetchHostMaxTimeout,
			maxHostBudget:     siteFetchHostMaxTimeout,
			want:              40 * time.Second,
		},
		{
			name:              "SiteFetch 超出宿主上限封顶至 40s",
			requestedSec:      90,
			defaultHostBudget: siteFetchHostMaxTimeout,
			maxHostBudget:     siteFetchHostMaxTimeout,
			want:              40 * time.Second,
		},
		{
			name:              "NetFetch 无 TimeoutSeconds 维持 35s 默认",
			requestedSec:      0,
			defaultHostBudget: netFetchHostDefaultTimeout,
			maxHostBudget:     netFetchHostMaxTimeout,
			want:              DefaultHostClientTimeout,
		},
		{
			name:              "NetFetch TimeoutSeconds=30 放宽至 40s",
			requestedSec:      30,
			defaultHostBudget: netFetchHostDefaultTimeout,
			maxHostBudget:     netFetchHostMaxTimeout,
			want:              40 * time.Second,
		},
		{
			name:              "NetFetch 超出宿主上限封顶至 40s",
			requestedSec:      90,
			defaultHostBudget: netFetchHostDefaultTimeout,
			maxHostBudget:     netFetchHostMaxTimeout,
			want:              40 * time.Second,
		},
		{
			name:              "FetchRSSFeed 默认 60s+10s=70s",
			requestedSec:      0,
			defaultHostBudget: rssFetchHostDefaultTimeout,
			maxHostBudget:     rssFetchHostMaxTimeout,
			want:              70 * time.Second,
		},
		{
			name:              "FetchRSSFeed 超出宿主 240s 上限封顶至 250s",
			requestedSec:      600,
			defaultHostBudget: rssFetchHostDefaultTimeout,
			maxHostBudget:     rssFetchHostMaxTimeout,
			want:              250 * time.Second,
		},
		{
			name:              "FetchRSSFeed 在 SetTimeout 增大至 5m 时不截短",
			setTimeout:        5 * time.Minute,
			requestedSec:      60,
			defaultHostBudget: rssFetchHostDefaultTimeout,
			maxHostBudget:     rssFetchHostMaxTimeout,
			want:              5 * time.Minute,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli.SetTimeout(tc.setTimeout)
			got := cli.effectiveProxyFetchTimeout(tc.requestedSec, tc.defaultHostBudget, tc.maxHostBudget)
			if got != tc.want {
				t.Fatalf("effectiveProxyFetchTimeout(%d, %v, %v) = %v, want %v",
					tc.requestedSec, tc.defaultHostBudget, tc.maxHostBudget, got, tc.want)
			}
		})
	}
}

func TestIssue461_ListDownloadersUsesLongDefaultAndRespectsContextDeadline(t *testing.T) {
	const token = "tok-issue-461-dl"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/downloaders", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !sleepWithContext(r.Context(), 140*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"downloaders": []DownloaderSnapshot{
				{Name: "qb-main", Type: "qbittorrent"},
				{Name: "tr-archive", Type: "transmission"},
			},
		})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)
	// 常规默认超时设为 50ms，长耗时默认超时设为 500ms，验证 ListDownloaders 走长耗时默认预算不被常规 35s 误杀
	cli.SetTimeout(50 * time.Millisecond)
	cli.longOpTimeoutNs.Store(int64(500 * time.Millisecond))

	list, err := cli.ListDownloaders(context.Background())
	if err != nil || len(list) != 2 {
		t.Fatalf("无 ctx deadline 时 ListDownloaders 应走长耗时默认预算并成功返回，got len=%d err=%v", len(list), err)
	}

	// 显式更短 ctx deadline 优先：40ms 提前超时并保留 context.DeadlineExceeded 语义
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	_, err = cli.ListDownloaders(shortCtx)
	assertClientTimeoutError(t, err)

	// 无 ctx deadline 且超过长耗时兜底预算时，触发可识别的客户端超时
	cli.longOpTimeoutNs.Store(int64(50 * time.Millisecond))
	_, err = cli.ListDownloaders(context.Background())
	assertClientTimeoutError(t, err)

	// 显式更长 ctx deadline 优先：600ms 可覆盖 50ms 长耗时兜底预算成功返回
	longCtx, longCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer longCancel()
	list, err = cli.ListDownloaders(longCtx)
	if err != nil || len(list) != 2 {
		t.Fatalf("带更长 ctx deadline 时 ListDownloaders 应成功返回，got len=%d err=%v", len(list), err)
	}
}

func TestIssue461_ProxyFetchRPCsHonorBudgetAndContextDeadline(t *testing.T) {
	const token = "tok-issue-461-fetch"
	rawTorrent := []byte("d8:announce34:https://tracker.example.test/ann4:infod6:lengthi512e4:name8:demo.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee")

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/sites/fetch-torrent", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 140*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SiteFetchTorrentResponse{
			DataBase64:  base64.StdEncoding.EncodeToString(rawTorrent),
			Filename:    "demo.torrent",
			ContentType: "application/x-bittorrent",
			StatusCode:  http.StatusOK,
		})
	})
	mux.HandleFunc("/host/v1/sites/fetch", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 140*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SiteFetchResponse{
			StatusCode:   http.StatusOK,
			Body:         "ok",
			BodyEncoding: SiteFetchBodyEncodingText,
		})
	})
	mux.HandleFunc("/host/v1/net/fetch", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 140*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(NetFetchResponse{
			StatusCode: http.StatusOK,
			Body:       "ok",
		})
	})
	mux.HandleFunc("/host/v1/metadata/rss-fetch", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 140*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RSSFetchResponse{
			StatusCode: http.StatusOK,
			Body:       "<rss/>",
		})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)
	// 常规默认超时设为 50ms，验证携带宿主超时预算的抓取 RPC 不受常规短默认截断
	cli.SetTimeout(50 * time.Millisecond)

	tResp, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{
		SiteID:         1,
		TorrentID:      "42",
		TimeoutSeconds: 60,
	})
	if err != nil || !bytes.Equal(tResp.Data, rawTorrent) {
		t.Fatalf("FetchSiteTorrent(TimeoutSeconds=60) 无 deadline 应成功，resp=%+v err=%v", tResp, err)
	}

	sResp, err := cli.SiteFetch(context.Background(), SiteFetchRequest{
		SiteID:         1,
		TimeoutSeconds: 30,
	})
	if err != nil || sResp == nil || sResp.StatusCode != http.StatusOK {
		t.Fatalf("SiteFetch(TimeoutSeconds=30) 无 deadline 应成功，resp=%+v err=%v", sResp, err)
	}

	nResp, err := cli.NetFetch(context.Background(), NetFetchRequest{
		URL:            "https://example.test/api",
		TimeoutSeconds: 30,
	})
	if err != nil || nResp == nil || nResp.StatusCode != http.StatusOK {
		t.Fatalf("NetFetch(TimeoutSeconds=30) 无 deadline 应成功，resp=%+v err=%v", nResp, err)
	}

	rResp, err := cli.FetchRSSFeed(context.Background(), RSSFetchRequest{
		URL:        "https://example.test/rss.xml",
		TimeoutSec: 60,
	})
	if err != nil || rResp == nil || rResp.StatusCode != http.StatusOK {
		t.Fatalf("FetchRSSFeed(TimeoutSec=60) 无 deadline 应成功，resp=%+v err=%v", rResp, err)
	}

	// 验证兜底预算生效（50ms 超时）以及显式 ctx deadline 优先（缩短与延长）
	cli.proxyFetchTimeoutNs.Store(int64(50 * time.Millisecond))

	_, err = cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1, TorrentID: "42", TimeoutSeconds: 60})
	assertClientTimeoutError(t, err)

	_, err = cli.FetchRSSFeed(context.Background(), RSSFetchRequest{URL: "https://example.test/rss.xml", TimeoutSec: 60})
	assertClientTimeoutError(t, err)

	// 显式更长 ctx deadline 覆盖 50ms 兜底（含 FetchRSSFeed，避免 http.Client.Timeout 截断）
	longCtx, longCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer longCancel()
	if rResp, err = cli.FetchRSSFeed(longCtx, RSSFetchRequest{URL: "https://example.test/rss.xml", TimeoutSec: 60}); err != nil || rResp.StatusCode != http.StatusOK {
		t.Fatalf("FetchRSSFeed 带更长 ctx deadline 应成功，resp=%+v err=%v", rResp, err)
	}
	if tResp, err = cli.FetchSiteTorrent(longCtx, SiteFetchTorrentRequest{SiteID: 1, TorrentID: "42", TimeoutSeconds: 60}); err != nil || !bytes.Equal(tResp.Data, rawTorrent) {
		t.Fatalf("FetchSiteTorrent 带更长 ctx deadline 应成功，resp=%+v err=%v", tResp, err)
	}

	// 显式更短 ctx deadline 优先于长默认预算
	cli.proxyFetchTimeoutNs.Store(0)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	_, err = cli.FetchSiteTorrent(shortCtx, SiteFetchTorrentRequest{SiteID: 1, TorrentID: "42", TimeoutSeconds: 60})
	assertClientTimeoutError(t, err)
	_, err = cli.SiteFetch(shortCtx, SiteFetchRequest{SiteID: 1, TimeoutSeconds: 30})
	assertClientTimeoutError(t, err)
	_, err = cli.NetFetch(shortCtx, NetFetchRequest{URL: "https://example.test/api", TimeoutSeconds: 30})
	assertClientTimeoutError(t, err)
	_, err = cli.FetchRSSFeed(shortCtx, RSSFetchRequest{URL: "https://example.test/rss.xml", TimeoutSec: 60})
	assertClientTimeoutError(t, err)
}
