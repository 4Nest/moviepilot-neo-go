package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestIssue446_ErrorPredicateEdgeCases(t *testing.T) {
	if IsUnsupportedCapability(nil) {
		t.Fatal("nil error must not match IsUnsupportedCapability")
	}
	if IsHostStatus(nil, http.StatusNotFound) {
		t.Fatal("nil error must not match IsHostStatus")
	}
	plainErr := errors.New("plain error")
	if IsUnsupportedCapability(plainErr) {
		t.Fatal("plain error must not match IsUnsupportedCapability")
	}
	if IsHostStatus(plainErr, http.StatusNotFound) {
		t.Fatal("plain error must not match IsHostStatus")
	}

	stErr := &hostStatusError{statusCode: http.StatusNotFound, message: "not found"}
	if IsHostStatus(stErr) {
		t.Fatal("IsHostStatus with empty codes must return false")
	}
	if !IsHostStatus(stErr, http.StatusBadRequest, http.StatusNotFound) {
		t.Fatal("IsHostStatus must match any listed status code")
	}
	if IsHostStatus(stErr, http.StatusBadRequest, http.StatusInternalServerError) {
		t.Fatal("IsHostStatus must return false when no listed code matches")
	}

	wrappedUnsupported := fmt.Errorf("outer: %w", fmt.Errorf("%w: %w", ErrUnsupportedCapability, stErr))
	if !errors.Is(wrappedUnsupported, ErrUnsupportedCapability) {
		t.Fatal("wrapped error must match errors.Is(err, ErrUnsupportedCapability)")
	}
	if !IsUnsupportedCapability(wrappedUnsupported) {
		t.Fatal("wrapped error must match IsUnsupportedCapability")
	}
	if !IsHostStatus(wrappedUnsupported, http.StatusNotFound) {
		t.Fatal("wrapped error must preserve underlying *hostStatusError for IsHostStatus")
	}
	if IsHostStatus(wrappedUnsupported, http.StatusMethodNotAllowed) {
		t.Fatal("wrapped error must not match unrelated status code")
	}
}

func TestIssue446_SubscribeMutationAndCapabilityEndpoints(t *testing.T) {
	type callSpec struct {
		name             string
		path             string
		method           string
		businessNotFound string // 若非空，验证结构化业务 404 不被误判为 ErrUnsupportedCapability
		call             func(cli *HostClient) error
	}

	stateR := "R"
	cases := []callSpec{
		// Issue #446 重点点名的 4 个订阅能力端点
		{
			name:             "RollbackSubscribeEpisodes",
			path:             "/host/v1/subscribes/rollback-episodes",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.RollbackSubscribeEpisodes(context.Background(), RollbackSubscribeEpisodesRequest{
					SubscribeID: 42,
					Episodes:    []int{1},
				})
				return err
			},
		},
		{
			name:             "MutateSubscribeBestVersion",
			path:             "/host/v1/subscribes/best-version",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.MutateSubscribeBestVersion(context.Background(), MutateSubscribeBestVersionRequest{
					SubscribeID: 42,
					Action:      SubscribeBestVersionActionRollback,
				})
				return err
			},
		},
		{
			name:             "BackfillSubscribeEpisodes",
			path:             "/host/v1/subscribes/backfill-episodes",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.BackfillSubscribeEpisodes(context.Background(), BackfillSubscribeEpisodesRequest{
					SubscribeID: 42,
					Episodes:    []int{1, 2},
				})
				return err
			},
		},
		{
			name:             "RefreshSubscribeProgress",
			path:             "/host/v1/subscribes/refresh-progress",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.RefreshSubscribeProgress(context.Background(), 42)
				return err
			},
		},

		// 其余 HostFeature 能力型端点全覆盖
		{
			name:             "ResolveSubscribeMissing",
			path:             "/host/v1/subscribes/resolve-missing",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.ResolveSubscribeMissing(context.Background(), ResolveSubscribeMissingRequest{SubscribeID: 42})
				return err
			},
		},
		{
			name:             "CreateSubscribe",
			path:             "/host/v1/subscribes",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.CreateSubscribe(context.Background(), CreateSubscribeRequest{Title: "Demo", Type: "电视剧"})
				return err
			},
		},
		{
			name:             "GetSubscribe",
			path:             "/host/v1/subscribes/42",
			method:           http.MethodGet,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.GetSubscribe(context.Background(), 42)
				return err
			},
		},
		{
			name:             "UpdateSubscribe",
			path:             "/host/v1/subscribes/42",
			method:           http.MethodPut,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.UpdateSubscribe(context.Background(), UpdateSubscribeRequest{ID: 42, State: &stateR})
				return err
			},
		},
		{
			name:             "ForceSearchSubscribe",
			path:             "/host/v1/subscribes/42/force-search",
			method:           http.MethodPost,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.ForceSearchSubscribe(context.Background(), 42)
				return err
			},
		},
		{
			name:             "GetSubscribeDecisions",
			path:             "/host/v1/subscribes/42/decisions",
			method:           http.MethodGet,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.GetSubscribeDecisions(context.Background(), 42)
				return err
			},
		},
		{
			name:             "ListSubscribeCandidateEvidence",
			path:             "/host/v1/subscribes/42/candidate-evidence",
			method:           http.MethodGet,
			businessNotFound: "订阅不存在",
			call: func(cli *HostClient) error {
				_, err := cli.ListSubscribeCandidateEvidence(context.Background(), 42)
				return err
			},
		},
		{
			name:   "GetDefaultTVSubscribeConfig",
			path:   "/host/v1/subscribes/default-tv-config",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetDefaultTVSubscribeConfig(context.Background())
				return err
			},
		},
		{
			name:   "GetLastSearchResults",
			path:   "/host/v1/search/last",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetLastSearchResults(context.Background())
				return err
			},
		},
		{
			name:   "SetSubscribeState",
			path:   "/host/v1/subscribes/state",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.SetSubscribeState(context.Background(), SetSubscribeStateRequest{IDs: []int64{42}, State: "S"})
				return err
			},
		},
		{
			name:   "RemoveSubscribes",
			path:   "/host/v1/subscribes/remove",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.RemoveSubscribes(context.Background(), []int64{42})
				return err
			},
		},
		{
			name:   "ListSubscribeHistoryPage",
			path:   "/host/v1/subscribes/history",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListSubscribeHistoryPage(context.Background(), ListSubscribeHistoryRequest{Page: 1, Count: 10})
				return err
			},
		},
		{
			name:   "ListDownloadHistory",
			path:   "/host/v1/download/history",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListDownloadHistory(context.Background(), ListDownloadHistoryRequest{Page: 1, Count: 10})
				return err
			},
		},
		{
			name:   "ListTransferHistory",
			path:   "/host/v1/transfer/history",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListTransferHistory(context.Background(), ListTransferHistoryRequest{SubscribeID: 42})
				return err
			},
		},
		{
			name:             "DeleteTransferHistory",
			path:             "/host/v1/transfer/history/delete",
			method:           http.MethodPost,
			businessNotFound: "整理历史记录不存在",
			call: func(cli *HostClient) error {
				_, err := cli.DeleteTransferHistory(context.Background(), DeleteTransferHistoryRequest{ID: 99})
				return err
			},
		},
		{
			name:   "ListTransferSafetyPage",
			path:   "/host/v1/transfer/safety-index",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListTransferSafetyPage(context.Background(), "", "0", 10, 0)
				return err
			},
		},
		{
			name:             "ControlTorrents",
			path:             "/host/v1/downloaders/control",
			method:           http.MethodPost,
			businessNotFound: "未找到对应下载器或种子任务",
			call: func(cli *HostClient) error {
				_, err := cli.ControlTorrents(context.Background(), ControlTorrentsRequest{Downloader: "qb", Action: DownloaderActionStart})
				return err
			},
		},
		{
			name:             "SetTorrentTags",
			path:             "/host/v1/downloaders/tags",
			method:           http.MethodPost,
			businessNotFound: "未找到对应下载器或种子任务",
			call: func(cli *HostClient) error {
				_, err := cli.SetTorrentTags(context.Background(), SetTorrentTagsRequest{Downloader: "qb"})
				return err
			},
		},
		{
			name:             "AddTorrent",
			path:             "/host/v1/downloaders/add",
			method:           http.MethodPost,
			businessNotFound: "未找到对应下载器或种子任务",
			call: func(cli *HostClient) error {
				_, err := cli.AddTorrent(context.Background(), AddTorrentRequest{Downloader: "qb"})
				return err
			},
		},
		{
			name:             "TransferTorrent",
			path:             "/host/v1/downloaders/transfer",
			method:           http.MethodPost,
			businessNotFound: "未找到对应下载器或种子任务",
			call: func(cli *HostClient) error {
				_, err := cli.TransferTorrent(context.Background(), TransferTorrentRequest{SourceDownloader: "qb", TargetDownloader: "tr"})
				return err
			},
		},
		{
			name:             "GetDownloadContext",
			path:             "/host/v1/download/context",
			method:           http.MethodGet,
			businessNotFound: "未找到对应下载上下文记录",
			call: func(cli *HostClient) error {
				_, err := cli.GetDownloadContext(context.Background(), "abcdef0123456789")
				return err
			},
		},
		{
			name:   "ListSiteUserData",
			path:   "/host/v1/sites/user-data",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListSiteUserData(context.Background())
				return err
			},
		},
		{
			name:             "SiteFetch",
			path:             "/host/v1/sites/fetch",
			method:           http.MethodPost,
			businessNotFound: "站点 1 不存在",
			call: func(cli *HostClient) error {
				_, err := cli.SiteFetch(context.Background(), SiteFetchRequest{SiteID: 1})
				return err
			},
		},
		{
			name:             "FetchSiteTorrent",
			path:             "/host/v1/sites/fetch-torrent",
			method:           http.MethodPost,
			businessNotFound: "站点 1 不存在",
			call: func(cli *HostClient) error {
				_, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1})
				return err
			},
		},
		{
			name:             "GetTMDBTVEpisodes",
			path:             "/host/v1/metadata/tmdb/tv/42/episodes",
			method:           http.MethodGet,
			businessNotFound: "未找到对应元数据条目",
			call: func(cli *HostClient) error {
				_, err := cli.GetTMDBTVEpisodes(context.Background(), 42, nil)
				return err
			},
		},
		{
			name:   "NetFetch",
			path:   "/host/v1/net/fetch",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.NetFetch(context.Background(), NetFetchRequest{URL: "https://example.com"})
				return err
			},
		},
		{
			name:   "ListLibraryMedia",
			path:   "/host/v1/library/media",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListLibraryMedia(context.Background(), LibraryMediaQuery{Page: 1})
				return err
			},
		},
		{
			name:   "ListLibraryTargets",
			path:   "/host/v1/library/media/tv-42/targets",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListLibraryTargets(context.Background(), LibraryTargetQuery{MediaID: "tv-42"})
				return err
			},
		},
		{
			name:   "ResolveLibraryArtwork",
			path:   "/host/v1/library/artwork/resolve",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.ResolveLibraryArtwork(context.Background(), ResolveLibraryArtworkRequest{ArtworkRef: "tmdb:1"})
				return err
			},
		},
		{
			name:   "ListDirectories",
			path:   "/host/v1/directories",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListDirectories(context.Background())
				return err
			},
		},
		{
			name:   "ListStorageFiles",
			path:   "/host/v1/storage/list",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListStorageFiles(context.Background(), "local", "/media")
				return err
			},
		},
		{
			name:             "ReadStorageStream",
			path:             "/host/v1/storage/read",
			method:           http.MethodGet,
			businessNotFound: "未找到目标文件",
			call: func(cli *HostClient) error {
				resp, err := cli.ReadStorageStream(context.Background(), "local", "/media/a.mkv", "", "")
				if resp != nil && resp.Body != nil {
					_ = resp.Body.Close()
				}
				return err
			},
		},
		{
			name:             "GetStorageReadURL",
			path:             "/host/v1/storage/read",
			method:           http.MethodGet,
			businessNotFound: "未找到目标文件",
			call: func(cli *HostClient) error {
				_, err := cli.GetStorageReadURL(context.Background(), "u115", "/media/a.mkv", "")
				return err
			},
		},
		{
			name:   "WriteStorageFile",
			path:   "/host/v1/storage/write",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.WriteStorageFile(context.Background(), StorageWriteTargetLibraryLocal, "local", "/media/a.srt", []byte("1\n"), true)
				return err
			},
		},
		{
			name:             "DeleteStorageFile",
			path:             "/host/v1/storage/delete-file",
			method:           http.MethodPost,
			businessNotFound: "目标存储文件或目录不存在",
			call: func(cli *HostClient) error {
				_, err := cli.DeleteStorageFile(context.Background(), DeleteStorageFileRequest{Storage: "local", Path: "/media/a.mkv"})
				return err
			},
		},
		{
			name:             "DeleteStorageDirectory",
			path:             "/host/v1/storage/delete-dir",
			method:           http.MethodPost,
			businessNotFound: "目标存储文件或目录不存在",
			call: func(cli *HostClient) error {
				_, err := cli.DeleteStorageDirectory(context.Background(), DeleteStorageDirectoryRequest{Storage: "local", Path: "/media/show"})
				return err
			},
		},
		{
			name:             "MoveStorage",
			path:             "/host/v1/storage/move",
			method:           http.MethodPost,
			businessNotFound: "目标存储文件或目录不存在",
			call: func(cli *HostClient) error {
				_, err := cli.MoveStorage(context.Background(), StorageMoveRequest{
					Storage:    "local",
					Items:      []StorageMoveItem{{Path: "/downloads/a.mkv"}},
					TargetPath: "/upload/115",
				})
				return err
			},
		},
		{
			name:   "RecognizeMedia",
			path:   "/host/v1/media/recognize",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.RecognizeMedia(context.Background(), MediaRecognizeRequest{Title: "Demo.S01E01"})
				return err
			},
		},
		{
			name:   "RefreshMediaServer",
			path:   "/host/v1/mediaserver/refresh",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.RefreshMediaServer(context.Background(), MediaServerRefreshRequest{Mode: "by_path"})
				return err
			},
		},
		{
			name:             "CallPlugin",
			path:             "/host/v1/plugins/target-demo/call/ping",
			method:           http.MethodPost,
			businessNotFound: "目标插件不存在: target-demo",
			call: func(cli *HostClient) error {
				return cli.CallPlugin(context.Background(), "target-demo", "ping", map[string]any{}, nil)
			},
		},
		{
			name:   "ListAnnualMediaServers",
			path:   "/host/v1/stats/mediaservers",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.ListAnnualMediaServers(context.Background())
				return err
			},
		},
		{
			name:   "GetMPAnnualStats",
			path:   "/host/v1/stats/mp-annual",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.GetMPAnnualStats(context.Background(), MPAnnualStatsQuery{StartDate: "2026-01-01", EndDate: "2026-12-31"})
				return err
			},
		},
		{
			name:   "GetEmbyAnnualStats",
			path:   "/host/v1/mediaserver/emby/annual",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.GetEmbyAnnualStats(context.Background(), EmbyAnnualStatsQuery{StartDate: "2026-01-01", EndDate: "2026-12-31"})
				return err
			},
		},
		{
			name:   "GetPlexAnnualStats",
			path:   "/host/v1/mediaserver/plex/annual",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.GetPlexAnnualStats(context.Background(), PlexAnnualStatsQuery{StartDate: "2026-01-01", EndDate: "2026-12-31"})
				return err
			},
		},
		{
			name:             "MatchTMDBMetadata",
			path:             "/host/v1/metadata/tmdb/match",
			method:           http.MethodPost,
			businessNotFound: "未匹配到 TMDB 条目",
			call: func(cli *HostClient) error {
				_, err := cli.MatchTMDBMetadata(context.Background(), TMDBMatchRequest{Name: "Demo"})
				return err
			},
		},
		{
			name:   "GetTMDBMetadata",
			path:   "/host/v1/metadata/tmdb/tv/42",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetTMDBMetadata(context.Background(), "tv", 42, "zh-CN")
				return err
			},
		},
		{
			name:   "GetDoubanMetadata",
			path:   "/host/v1/metadata/douban/12345",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetDoubanMetadata(context.Background(), "12345", "tv")
				return err
			},
		},
		{
			name:   "FetchRSSFeed",
			path:   "/host/v1/metadata/rss-fetch",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.FetchRSSFeed(context.Background(), RSSFetchRequest{URL: "https://example.com/rss"})
				return err
			},
		},
		{
			name:   "GetMetadataOptions",
			path:   "/host/v1/metadata/options",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetMetadataOptions(context.Background())
				return err
			},
		},
		{
			name:   "SearchMedia",
			path:   "/host/v1/metadata/search",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.SearchMedia(context.Background(), MediaSearchRequest{Keyword: "Demo"})
				return err
			},
		},
		{
			name:   "CheckMediaLibraryExists",
			path:   "/host/v1/mediaserver/exists",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.CheckMediaLibraryExists(context.Background(), MediaLibraryExistsRequest{TMDBID: 42})
				return err
			},
		},
		{
			name:   "CheckMediaExists",
			path:   "/host/v1/media/exists",
			method: http.MethodPost,
			call: func(cli *HostClient) error {
				_, err := cli.CheckMediaExists(context.Background(), MediaExistsRequest{TMDBID: 42})
				return err
			},
		},
		{
			name:   "GetHostCapabilities",
			path:   "/host/v1/capabilities",
			method: http.MethodGet,
			call: func(cli *HostClient) error {
				_, err := cli.GetHostCapabilities(context.Background())
				return err
			},
		},
	}

	var (
		mu         sync.Mutex
		mode       string
		bizMsg     string
		wantMethod string
		wantPath   string
	)
	setState := func(m, msg, method, path string) {
		mu.Lock()
		mode = m
		bizMsg = msg
		wantMethod = method
		wantPath = path
		mu.Unlock()
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curMode, curBizMsg, expMethod, expPath := mode, bizMsg, wantMethod, wantPath
		mu.Unlock()

		if r.Method != expMethod || r.URL.Path != expPath {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: fmt.Sprintf("unexpected request %s %s (want %s %s)", r.Method, r.URL.Path, expMethod, expPath),
			})
			return
		}
		switch curMode {
		case "unregistered_404_text":
			http.NotFound(w, r)
		case "unregistered_404_empty":
			w.WriteHeader(http.StatusNotFound)
		case "405_json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "method not allowed"})
		case "501_json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "当前宿主暂未实现该能力"})
		case "business_404_json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: curBizMsg})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	sockPath, cleanup := startMockHostUDS(t, handler)
	defer cleanup()
	cli := NewHostClient(sockPath, "test-token")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. 404 未注册路由（标准 http.NotFound 文本）
			setState("unregistered_404_text", "", tc.method, tc.path)
			err := tc.call(cli)
			if !errors.Is(err, ErrUnsupportedCapability) || !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
				t.Fatalf("404 text: expected ErrUnsupportedCapability + status 404, got: %v", err)
			}
			wrapped := fmt.Errorf("wrap: %w", err)
			if !IsUnsupportedCapability(wrapped) || !IsHostStatus(wrapped, http.StatusNotFound) {
				t.Fatalf("404 text wrapped: expected predicates true, got: %v", wrapped)
			}

			// 2. 404 未注册路由（空响应体）
			setState("unregistered_404_empty", "", tc.method, tc.path)
			err = tc.call(cli)
			if !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
				t.Fatalf("404 empty: expected ErrUnsupportedCapability + status 404, got: %v", err)
			}

			// 3. 405 Method Not Allowed
			setState("405_json", "", tc.method, tc.path)
			err = tc.call(cli)
			if !errors.Is(err, ErrUnsupportedCapability) || !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusMethodNotAllowed) {
				t.Fatalf("405: expected ErrUnsupportedCapability + status 405, got: %v", err)
			}
			if IsHostStatus(err, http.StatusNotFound) {
				t.Fatalf("405: must not match status 404")
			}

			// 4. 501 Not Implemented
			setState("501_json", "", tc.method, tc.path)
			err = tc.call(cli)
			if !errors.Is(err, ErrUnsupportedCapability) || !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotImplemented) {
				t.Fatalf("501: expected ErrUnsupportedCapability + status 501, got: %v", err)
			}

			// 5. 业务资源 404（结构化 JSON）：保留 IsHostStatus(404)，绝不误报为 ErrUnsupportedCapability
			if tc.businessNotFound != "" {
				setState("business_404_json", tc.businessNotFound, tc.method, tc.path)
				err = tc.call(cli)
				if !IsHostStatus(err, http.StatusNotFound) {
					t.Fatalf("business 404: expected IsHostStatus(404)=true, got: %v", err)
				}
				if IsUnsupportedCapability(err) || errors.Is(err, ErrUnsupportedCapability) {
					t.Fatalf("business 404 (%q): must NOT be wrapped as ErrUnsupportedCapability, got: %v", tc.businessNotFound, err)
				}
			}
		})
	}
}

func TestIssue446_WildcardFallbackNotFoundJSONVsBusiness404(t *testing.T) {
	// 模拟已包含 Phase 2 通配路由 /host/v1/subscribes/ 但尚未注册 rollback-episodes 等静态路由与 candidate-evidence 子动作的旧宿主
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/subscribes/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/host/v1/subscribes/"), "/")
		parts := strings.Split(rest, "/")
		if parts[0] == "rollback-episodes" || parts[0] == "backfill-episodes" || parts[0] == "best-version" || parts[0] == "refresh-progress" {
			// 旧宿主 /host/v1/subscribes/ 通配路由按数字解析首段失败的真实响应
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "无效的订阅 ID"})
			return
		}
		if len(parts) == 2 && parts[1] == "candidate-evidence" {
			// 旧宿主 /host/v1/subscribes/{id}/{unknown} 真实兜底响应
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "未找到对应订阅能力端点"})
			return
		}
		// 真实业务资源不存在
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "订阅不存在"})
	})
	mux.HandleFunc("/host/v1/library/media/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "路径格式应为 /host/v1/library/media/{id}/targets"})
	})
	mux.HandleFunc("/host/v1/plugins/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "路径格式应为 /host/v1/plugins/{target}/call/{action}"})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()
	cli := NewHostClient(sockPath, "test-token")
	ctx := context.Background()

	// 静态路由掉入旧宿主 /host/v1/subscribes/ 通配兜底 -> ErrUnsupportedCapability
	if _, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}}); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on wildcard fallback for RollbackSubscribeEpisodes, got: %v", err)
	}
	if _, err := cli.BackfillSubscribeEpisodes(ctx, BackfillSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}}); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on wildcard fallback for BackfillSubscribeEpisodes, got: %v", err)
	}
	if _, err := cli.MutateSubscribeBestVersion(ctx, MutateSubscribeBestVersionRequest{SubscribeID: 1, Action: SubscribeBestVersionActionRollback}); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on wildcard fallback for MutateSubscribeBestVersion, got: %v", err)
	}
	if _, err := cli.RefreshSubscribeProgress(ctx, 1); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on wildcard fallback for RefreshSubscribeProgress, got: %v", err)
	}

	// 动态子动作未注册兜底 -> ErrUnsupportedCapability
	if _, err := cli.ListSubscribeCandidateEvidence(ctx, 42); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on unknown subscribe sub-action, got: %v", err)
	}

	// /host/v1/library/media/ 与 /host/v1/plugins/ 通配路由格式兜底 -> ErrUnsupportedCapability
	if _, err := cli.ListLibraryTargets(ctx, LibraryTargetQuery{MediaID: "tv-1"}); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on library wildcard fallback, got: %v", err)
	}
	if err := cli.CallPlugin(ctx, "target-a", "run", map[string]any{}, nil); !IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("expected ErrUnsupportedCapability on plugins wildcard fallback, got: %v", err)
	}

	// 真实业务订阅不存在 -> 仅 IsHostStatus(404)，非 ErrUnsupportedCapability
	if _, err := cli.GetSubscribe(ctx, 42); !IsHostStatus(err, http.StatusNotFound) || IsUnsupportedCapability(err) {
		t.Fatalf("expected business 404 without ErrUnsupportedCapability for GetSubscribe, got: %v", err)
	}
}

func TestIssue446_NonCapabilityErrorsAndCoreEndpoints(t *testing.T) {
	var (
		mu           sync.Mutex
		respCode     int
		rejectReason string
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		code, reason := respCode, rejectReason
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if reason != "" {
			w.Header().Set(HeaderHostRejectReason, reason)
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: fmt.Sprintf("error %d", code)})
	})

	sockPath, cleanup := startMockHostUDS(t, handler)
	defer cleanup()
	cli := NewHostClient(sockPath, "test-token")
	ctx := context.Background()

	// 普通状态码（400/401/403 auth/403 policy/422/500/502/503）：均不触发 ErrUnsupportedCapability，且 IsHostStatus 精确匹配
	normalCases := []struct {
		name         string
		code         int
		rejectReason string
		wantForbid   bool
		wantPolicy   bool
	}{
		{name: "400_bad_request", code: http.StatusBadRequest},
		{name: "401_unauthorized", code: http.StatusUnauthorized, rejectReason: HostRejectReasonAuth, wantForbid: true},
		{name: "403_forbidden_auth", code: http.StatusForbidden, rejectReason: HostRejectReasonAuth, wantForbid: true},
		{name: "403_forbidden_policy", code: http.StatusForbidden, rejectReason: HostRejectReasonPolicy, wantForbid: true, wantPolicy: true},
		{name: "422_unprocessable", code: http.StatusUnprocessableEntity},
		{name: "500_internal", code: http.StatusInternalServerError},
		{name: "502_bad_gateway", code: http.StatusBadGateway},
		{name: "503_unavailable", code: http.StatusServiceUnavailable},
	}

	for _, tc := range normalCases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			respCode = tc.code
			rejectReason = tc.rejectReason
			mu.Unlock()
			_, err := cli.RollbackSubscribeEpisodes(ctx, RollbackSubscribeEpisodesRequest{SubscribeID: 1, Episodes: []int{1}})
			if err == nil {
				t.Fatalf("expected error for status %d", tc.code)
			}
			if IsUnsupportedCapability(err) {
				t.Fatalf("status %d must not match IsUnsupportedCapability: %v", tc.code, err)
			}
			if !IsHostStatus(err, tc.code) {
				t.Fatalf("expected IsHostStatus(err, %d)=true, got false (err=%v)", tc.code, err)
			}
			if IsHostStatus(err, http.StatusNotFound) {
				t.Fatalf("status %d must not match IsHostStatus(404)", tc.code)
			}
			if errors.Is(err, ErrForbidden) != tc.wantForbid {
				t.Fatalf("status %d ErrForbidden mismatch: got %v want %v", tc.code, errors.Is(err, ErrForbidden), tc.wantForbid)
			}
			if errors.Is(err, ErrPolicyBlocked) != tc.wantPolicy {
				t.Fatalf("status %d ErrPolicyBlocked mismatch: got %v want %v", tc.code, errors.Is(err, ErrPolicyBlocked), tc.wantPolicy)
			}
			wrapped := fmt.Errorf("layer: %w", err)
			if !IsHostStatus(wrapped, tc.code) || IsUnsupportedCapability(wrapped) {
				t.Fatalf("wrapped status %d predicate mismatch: %v", tc.code, wrapped)
			}
		})
	}

	// 核心基础端点（非能力型）：即使返回 404/405 也不应包装为 ErrUnsupportedCapability，但保留 IsHostStatus
	coreMux := http.NewServeMux()
	coreMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	coreSock, coreCleanup := startMockHostUDS(t, coreMux)
	defer coreCleanup()
	coreCli := NewHostClient(coreSock, "test-token")

	if _, err := coreCli.KVGet(ctx, "k", nil); !IsHostStatus(err, http.StatusNotFound) || IsUnsupportedCapability(err) {
		t.Fatalf("core KVGet 404 should not be ErrUnsupportedCapability, got: %v", err)
	}
	if _, err := coreCli.ConfigGet(ctx); !IsHostStatus(err, http.StatusNotFound) || IsUnsupportedCapability(err) {
		t.Fatalf("core ConfigGet 404 should not be ErrUnsupportedCapability, got: %v", err)
	}
	if _, err := coreCli.ListDownloaders(ctx); !IsHostStatus(err, http.StatusNotFound) || IsUnsupportedCapability(err) {
		t.Fatalf("core ListDownloaders 404 should not be ErrUnsupportedCapability, got: %v", err)
	}
	if _, err := coreCli.ListMPUsers(ctx); !IsHostStatus(err, http.StatusNotFound) || IsUnsupportedCapability(err) {
		t.Fatalf("core ListMPUsers 404 should not be ErrUnsupportedCapability, got: %v", err)
	}
}
