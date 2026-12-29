package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
)

func TestIssue533_FeaturesAndPermissionReuse(t *testing.T) {
	if HostFeatureDownloaderTagInventory != "downloader.tag_inventory.v1" {
		t.Fatalf("unexpected HostFeatureDownloaderTagInventory: %q", HostFeatureDownloaderTagInventory)
	}
	if HostFeatureDownloaderSyncChanges != "downloader.sync_changes.v1" {
		t.Fatalf("unexpected HostFeatureDownloaderSyncChanges: %q", HostFeatureDownloaderSyncChanges)
	}
	if !IsValidPermission(PermDownloaderRead) || !IsValidPermission(PermDownloaderWrite) {
		t.Fatal("downloader:read and downloader:write must remain valid")
	}
	for _, redundant := range []string{"downloader:tags", "downloader:sync", "downloader:tag_inventory"} {
		if IsValidPermission(redundant) {
			t.Fatalf("must not introduce redundant permission %q", redundant)
		}
	}
}

func TestIssue533_HostClientTagInventoryAndSyncChanges(t *testing.T) {
	ctx := context.Background()
	const (
		validToken = "sdk-test-token-533"
		hash1      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	var (
		seenListDL   string
		seenDelReq   DeleteDownloaderTagsRequest
		seenSyncPath string
	)

	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "权限不足"})
			return false
		}
		return true
	}

	mux.HandleFunc("/host/v1/downloaders/tags/list", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		dl := r.URL.Query().Get("downloader")
		seenListDL = dl
		switch dl {
		case "tr-main":
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "当前下载器不支持该操作"})
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "下载器 missing 不存在"})
		default:
			_ = json.NewEncoder(w).Encode(ListDownloaderTagsResponse{
				Downloader: dl,
				Type:       "qbittorrent",
				Tags:       []string{"alpha", "beta"},
				Total:      2,
			})
		}
	})

	mux.HandleFunc("/host/v1/downloaders/tags/delete", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seenDelReq)
		switch seenDelReq.Downloader {
		case "tr-main":
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "当前下载器不支持该操作"})
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "下载器 missing 不存在"})
		default:
			_ = json.NewEncoder(w).Encode(DeleteDownloaderTagsResponse{
				Success:    true,
				Downloader: seenDelReq.Downloader,
				Deleted:    []string{"beta"},
				Skipped:    []string{"alpha"},
				Message:    "ok",
			})
		}
	})

	mux.HandleFunc("/host/v1/downloaders/changes", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		seenSyncPath = r.URL.RequestURI()
		dl := r.URL.Query().Get("downloader")
		switch dl {
		case "tr-main":
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "当前下载器不支持该操作"})
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "下载器 missing 不存在"})
		default:
			_ = json.NewEncoder(w).Encode(SyncDownloaderChangesResponse{
				Downloader:    dl,
				Type:          "qbittorrent",
				NextCursor:    12,
				FullUpdate:    false,
				RemovedHashes: []string{hash1},
			})
		}
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, validToken)
	deniedCli := NewHostClient(sockPath, "wrong-token")

	// 1. 正常 round-trip
	listResp, err := cli.ListDownloaderTags(ctx, "qb-main")
	if err != nil {
		t.Fatalf("ListDownloaderTags failed: %v", err)
	}
	if seenListDL != "qb-main" || !slices.Equal(listResp.Tags, []string{"alpha", "beta"}) || listResp.Total != 2 {
		t.Fatalf("unexpected ListDownloaderTags result: seen=%q resp=%+v", seenListDL, listResp)
	}

	delResp, err := cli.DeleteDownloaderTags(ctx, DeleteDownloaderTagsRequest{
		Downloader: "qb-main",
		Tags:       []string{"alpha", "beta"},
		UnusedOnly: true,
	})
	if err != nil {
		t.Fatalf("DeleteDownloaderTags failed: %v", err)
	}
	if !seenDelReq.UnusedOnly || !delResp.Success || !slices.Equal(delResp.Deleted, []string{"beta"}) || !slices.Equal(delResp.Skipped, []string{"alpha"}) {
		t.Fatalf("unexpected DeleteDownloaderTags result: req=%+v resp=%+v", seenDelReq, delResp)
	}

	syncResp, err := cli.SyncDownloaderChanges(ctx, SyncDownloaderChangesRequest{
		Downloader: "qb-main",
		Cursor:     10,
		Limit:      250,
	})
	if err != nil {
		t.Fatalf("SyncDownloaderChanges failed: %v", err)
	}
	if seenSyncPath != "/host/v1/downloaders/changes?cursor=10&downloader=qb-main&limit=250" {
		t.Fatalf("unexpected sync request URI: %q", seenSyncPath)
	}
	if syncResp.NextCursor != 12 || syncResp.FullUpdate || !slices.Equal(syncResp.RemovedHashes, []string{hash1}) {
		t.Fatalf("unexpected SyncDownloaderChanges resp: %+v", syncResp)
	}

	// 2. 非 qB 返回 501 时统一包装为 ErrUnsupportedCapability 且保留 501 状态码
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ListDownloaderTags", func() error { _, err := cli.ListDownloaderTags(ctx, "tr-main"); return err }()},
		{"DeleteDownloaderTags", func() error {
			_, err := cli.DeleteDownloaderTags(ctx, DeleteDownloaderTagsRequest{Downloader: "tr-main", Tags: []string{"a"}})
			return err
		}()},
		{"SyncDownloaderChanges", func() error {
			_, err := cli.SyncDownloaderChanges(ctx, SyncDownloaderChangesRequest{Downloader: "tr-main", Cursor: 0})
			return err
		}()},
	} {
		if !errors.Is(tc.err, ErrUnsupportedCapability) || !IsUnsupportedCapability(tc.err) {
			t.Fatalf("%s 501 expected ErrUnsupportedCapability, got %v", tc.name, tc.err)
		}
		if !IsHostStatus(tc.err, http.StatusNotImplemented) {
			t.Fatalf("%s 501 expected IsHostStatus(501), got %v", tc.name, tc.err)
		}
	}

	// 3. 业务 404（下载器不存在）绝不误判为 ErrUnsupportedCapability
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ListDownloaderTags", func() error { _, err := cli.ListDownloaderTags(ctx, "missing"); return err }()},
		{"DeleteDownloaderTags", func() error {
			_, err := cli.DeleteDownloaderTags(ctx, DeleteDownloaderTagsRequest{Downloader: "missing", Tags: []string{"a"}})
			return err
		}()},
		{"SyncDownloaderChanges", func() error {
			_, err := cli.SyncDownloaderChanges(ctx, SyncDownloaderChangesRequest{Downloader: "missing", Cursor: 0})
			return err
		}()},
	} {
		if errors.Is(tc.err, ErrUnsupportedCapability) {
			t.Fatalf("%s business 404 must not wrap ErrUnsupportedCapability: %v", tc.name, tc.err)
		}
		if !IsHostStatus(tc.err, http.StatusNotFound) {
			t.Fatalf("%s business 404 expected IsHostStatus(404), got %v", tc.name, tc.err)
		}
	}

	// 4. 权限拒绝返回 ErrForbidden
	if _, err := deniedCli.ListDownloaderTags(ctx, "qb-main"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("denied ListDownloaderTags expected ErrForbidden, got %v", err)
	}
	if _, err := deniedCli.DeleteDownloaderTags(ctx, DeleteDownloaderTagsRequest{Downloader: "qb-main", Tags: []string{"a"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("denied DeleteDownloaderTags expected ErrForbidden, got %v", err)
	}
	if _, err := deniedCli.SyncDownloaderChanges(ctx, SyncDownloaderChangesRequest{Downloader: "qb-main", Cursor: 0}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("denied SyncDownloaderChanges expected ErrForbidden, got %v", err)
	}

	// 5. 老宿主未注册路由返回 404 page not found 时包装为 ErrUnsupportedCapability
	legacySock, legacyCleanup := startMockHostUDS(t, http.NewServeMux())
	defer legacyCleanup()
	legacyCli := NewHostClient(legacySock, validToken)
	if _, err := legacyCli.ListDownloaderTags(ctx, "qb-main"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("legacy host ListDownloaderTags expected ErrUnsupportedCapability, got %v", err)
	}
	if _, err := legacyCli.DeleteDownloaderTags(ctx, DeleteDownloaderTagsRequest{Downloader: "qb-main", Tags: []string{"a"}}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("legacy host DeleteDownloaderTags expected ErrUnsupportedCapability, got %v", err)
	}
	if _, err := legacyCli.SyncDownloaderChanges(ctx, SyncDownloaderChangesRequest{Downloader: "qb-main", Cursor: 0}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("legacy host SyncDownloaderChanges expected ErrUnsupportedCapability, got %v", err)
	}
}
