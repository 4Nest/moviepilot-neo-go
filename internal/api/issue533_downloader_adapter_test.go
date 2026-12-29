package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue533_PluginDownloaderAdapterTagInventoryUnusedOnlyAndSync(t *testing.T) {
	ctx := context.Background()
	const hash1 = "1234567890abcdef1234567890abcdef12345678"

	var (
		mu             sync.Mutex
		qbTags         = []string{"KeepTag", "unused-a", "unused-b"}
		deleteRequests []string
		syncRid        int64
		removePending  bool
		torrentAlive   = true
		trCalls        int
	)

	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/tags":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(qbTags)
		case "/api/v2/torrents/deleteTags":
			_ = r.ParseForm()
			raw := r.FormValue("tags")
			deleteRequests = append(deleteRequests, raw)
			rmSet := make(map[string]struct{})
			for _, p := range strings.Split(raw, ",") {
				rmSet[p] = struct{}{}
			}
			var next []string
			for _, tag := range qbTags {
				if _, hit := rmSet[tag]; !hit {
					next = append(next, tag)
				}
			}
			qbTags = next
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			if torrentAlive {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash": hash1,
						"name": "Demo.Release",
						"tags": "keeptag",
					},
				})
			} else {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		case "/api/v2/sync/maindata":
			syncRid++
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("rid") == "0" {
				torrents := map[string]any{}
				if torrentAlive {
					torrents[hash1] = map[string]any{"hash": hash1, "name": "Demo.Release", "tags": "keeptag"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         syncRid,
					"full_update": true,
					"torrents":    torrents,
				})
				return
			}
			if removePending {
				removePending = false
				torrentAlive = false
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":              syncRid,
					"torrents_removed": []string{hash1},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rid": syncRid,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer qbSrv.Close()

	trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		trCalls++
		mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrents":[]}}`))
	}))
	defer trSrv.Close()

	dlMgr := downloader.NewMultiManager(qbSrv.Client())
	dlMgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "qb-main",
		Type:    downloader.TypeQBittorrent,
		BaseURL: qbSrv.URL,
	}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "tr-main",
		Type:    downloader.TypeTransmission,
		BaseURL: trSrv.URL,
	}); err != nil {
		t.Fatalf("register tr failed: %v", err)
	}

	adapter := &pluginDownloaderAdapter{dl: dlMgr}

	// 1. qB 标签清册
	listResp, err := adapter.ListDownloaderTags(ctx, "qb-main", 2000)
	if err != nil {
		t.Fatalf("ListDownloaderTags qb failed: %v", err)
	}
	if listResp.Type != downloader.TypeQBittorrent || !slices.Equal(listResp.Tags, []string{"KeepTag", "unused-a", "unused-b"}) {
		t.Fatalf("unexpected ListDownloaderTags resp: %+v", listResp)
	}

	// 2. qB unused_only=true：跳过大小写不敏感命中的 KeepTag，仅删 unused-a
	delResp, err := adapter.DeleteDownloaderTags(ctx, pluginsdk.DeleteDownloaderTagsRequest{
		Downloader: "qb-main",
		Tags:       []string{"KeepTag", "unused-a"},
		UnusedOnly: true,
	})
	if err != nil {
		t.Fatalf("DeleteDownloaderTags unused_only failed: %v", err)
	}
	if !delResp.Success || !slices.Equal(delResp.Deleted, []string{"unused-a"}) || !slices.Equal(delResp.Skipped, []string{"KeepTag"}) {
		t.Fatalf("unexpected DeleteDownloaderTags unused_only resp: %+v", delResp)
	}

	// 3. qB unused_only=true 且全部在用：不调用 deleteTags
	delAllUsed, err := adapter.DeleteDownloaderTags(ctx, pluginsdk.DeleteDownloaderTagsRequest{
		Downloader: "qb-main",
		Tags:       []string{"KeepTag"},
		UnusedOnly: true,
	})
	if err != nil {
		t.Fatalf("DeleteDownloaderTags all-used failed: %v", err)
	}
	if !delAllUsed.Success || len(delAllUsed.Deleted) != 0 || !slices.Equal(delAllUsed.Skipped, []string{"KeepTag"}) {
		t.Fatalf("unexpected all-used resp: %+v", delAllUsed)
	}
	mu.Lock()
	delReqs := append([]string(nil), deleteRequests...)
	mu.Unlock()
	if len(delReqs) != 1 || delReqs[0] != "unused-a" {
		t.Fatalf("expected only 1 deleteTags call for unused-a, got %v", delReqs)
	}

	// 4. qB unused_only=false 直接删除指定标签
	delDirect, err := adapter.DeleteDownloaderTags(ctx, pluginsdk.DeleteDownloaderTagsRequest{
		Downloader: "qb-main",
		Tags:       []string{"unused-b"},
		UnusedOnly: false,
	})
	if err != nil {
		t.Fatalf("DeleteDownloaderTags direct failed: %v", err)
	}
	if !delDirect.Success || !slices.Equal(delDirect.Deleted, []string{"unused-b"}) || len(delDirect.Skipped) != 0 {
		t.Fatalf("unexpected direct delete resp: %+v", delDirect)
	}

	// 5. qB SyncDownloaderChanges：首轮建基线，删种后次轮增量捕获 removed_hashes
	sync0, err := adapter.SyncDownloaderChanges(ctx, pluginsdk.SyncDownloaderChangesRequest{Downloader: "qb-main", Cursor: 0, Limit: 500})
	if err != nil {
		t.Fatalf("SyncDownloaderChanges 0 failed: %v", err)
	}
	if !sync0.FullUpdate || sync0.NextCursor <= 0 {
		t.Fatalf("unexpected sync0: %+v", sync0)
	}
	mu.Lock()
	removePending = true
	mu.Unlock()
	sync1, err := adapter.SyncDownloaderChanges(ctx, pluginsdk.SyncDownloaderChangesRequest{Downloader: "qb-main", Cursor: sync0.NextCursor, Limit: 500})
	if err != nil {
		t.Fatalf("SyncDownloaderChanges 1 failed: %v", err)
	}
	if sync1.FullUpdate || !slices.Equal(sync1.RemovedHashes, []string{hash1}) {
		t.Fatalf("unexpected sync1: %+v", sync1)
	}

	// 5. Transmission（经过 loggedDownloader 包装）：全部返回 ErrDownloaderUnsupported，且 unused_only=true 绝不发起无意义的 RPC 调用
	if _, err := adapter.ListDownloaderTags(ctx, "tr-main", 2000); !errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
		t.Fatalf("tr ListDownloaderTags expected ErrDownloaderUnsupported, got %v", err)
	}
	if _, err := adapter.DeleteDownloaderTags(ctx, pluginsdk.DeleteDownloaderTagsRequest{
		Downloader: "tr-main",
		Tags:       []string{"unused"},
		UnusedOnly: true,
	}); !errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
		t.Fatalf("tr DeleteDownloaderTags(unused_only=true) expected ErrDownloaderUnsupported, got %v", err)
	}
	if _, err := adapter.SyncDownloaderChanges(ctx, pluginsdk.SyncDownloaderChangesRequest{Downloader: "tr-main", Cursor: 0, Limit: 500}); !errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
		t.Fatalf("tr SyncDownloaderChanges expected ErrDownloaderUnsupported, got %v", err)
	}
	mu.Lock()
	gotTRCalls := trCalls
	mu.Unlock()
	if gotTRCalls != 0 {
		t.Fatalf("expected 0 HTTP calls to unsupported Transmission client, got %d", gotTRCalls)
	}

	// 6. 不存在的下载器返回 ErrDownloaderNotFound
	if _, err := adapter.ListDownloaderTags(ctx, "unknown-dl", 2000); !errors.Is(err, pluginhost.ErrDownloaderNotFound) {
		t.Fatalf("unknown ListDownloaderTags expected ErrDownloaderNotFound, got %v", err)
	}
	if _, err := adapter.DeleteDownloaderTags(ctx, pluginsdk.DeleteDownloaderTagsRequest{Downloader: "unknown-dl", Tags: []string{"a"}}); !errors.Is(err, pluginhost.ErrDownloaderNotFound) {
		t.Fatalf("unknown DeleteDownloaderTags expected ErrDownloaderNotFound, got %v", err)
	}
	if _, err := adapter.SyncDownloaderChanges(ctx, pluginsdk.SyncDownloaderChangesRequest{Downloader: "unknown-dl", Cursor: 0, Limit: 500}); !errors.Is(err, pluginhost.ErrDownloaderNotFound) {
		t.Fatalf("unknown SyncDownloaderChanges expected ErrDownloaderNotFound, got %v", err)
	}
}
