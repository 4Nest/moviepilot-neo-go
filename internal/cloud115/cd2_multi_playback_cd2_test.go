package cloud115

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCD2MultiPlaybackCopyUsesCookieListForPickCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("offset") != "0" {
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[{"fid":"copy-1","n":"Movie.mkv","pc":"copy_pc","s":1024}]}`))
	}))
	defer srv.Close()

	fb := newFakeCD2Backend()
	fb.entries["/TempStream"] = CD2Entry{ID: "temp-root", Name: "TempStream", Path: "/TempStream", IsDir: true}
	fb.entries["/媒体库"] = CD2Entry{ID: "media-root", Name: "媒体库", Path: "/媒体库", IsDir: true}
	fb.entries["/媒体库/Movie.mkv"] = CD2Entry{ID: "1001", Name: "Movie.mkv", Path: "/媒体库/Movie.mkv", Size: 1024}

	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          50,
		DownURLQPS:      50,
		Cookies:         []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 10,
			SessionTTL:     10 * time.Minute,
			ImmediateDelay: time.Minute,
		},
	})
	cli.cd2Mu.Lock()
	cli.cd2 = fb
	cli.cd2Err = nil
	cli.cd2Config = CD2Config{Enabled: true, DirectLink: CD2DirectLinkCookie}
	cli.cd2Mu.Unlock()

	ctx := context.Background()
	policy := cli.multiPlay.policy.normalized()
	entry, err := cli.createTempPlaybackCopy(ctx, "orig_pc", domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		CloudPath:    "/媒体库/Movie.mkv",
		ClientIP:     "10.0.0.2",
		DeviceID:     "client-b",
	}, "client-b", policy)
	if err != nil {
		t.Fatalf("createTempPlaybackCopy: %v", err)
	}
	if entry.CleanupTimer != nil {
		entry.CleanupTimer.Stop()
	}
	if entry.CopyPickCode != "copy_pc" {
		t.Fatalf("CD2 模式应通过 Cookie 列目录补回副本 pick_code，实际=%q", entry.CopyPickCode)
	}
	if entry.CopyFileID != "copy-1" {
		t.Fatalf("CopyFileID=%q want copy-1", entry.CopyFileID)
	}
	if !strings.HasPrefix(entry.CopyCloudPath, "/TempStream/mp-") || !strings.HasSuffix(entry.CopyCloudPath, "/Movie.mkv") {
		t.Fatalf("CopyCloudPath=%q 应为临时副本路径", entry.CopyCloudPath)
	}
}

func TestRouteMultiPlaybackUsesCopyCloudPath(t *testing.T) {
	cli := NewClient(Config{
		StorageSlug: "u115",
		APIQPS:      50,
		DownURLQPS:  50,
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:    true,
			TempDir:    "/TempStream",
			SessionTTL: time.Hour,
		},
	})
	cli.multiPlay.policy = cli.multiPlay.policy.normalized()
	req := domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		CloudPath:    "/媒体库/Movie.mkv",
		ClientIP:     "10.0.0.2",
		DeviceID:     "client-b",
		UserAgent:    "UA/1.0",
	}
	clientKey := buildPlaybackClientKey(req.ClientIP, req.DeviceID, req.UserAgent)
	now := time.Now()
	cli.multiPlay.files["orig_pc"] = &multiPlaybackFileState{
		PrimaryClient:     "primary",
		PrimaryLastActive: now,
		Copies: map[string]*multiPlaybackCopyEntry{
			clientKey: {
				CopyPickCode:  "copy_pc",
				CopyFileID:    "copy-1",
				CopyCloudPath: "/TempStream/mp-test/Movie.mkv",
				LastActive:    now,
			},
		},
	}
	eff, isCopy := cli.routeMultiPlayback(context.Background(), req)
	if !isCopy {
		t.Fatal("路由应命中已有分身副本")
	}
	if eff.CloudPath != "/TempStream/mp-test/Movie.mkv" || eff.PickCode != "copy_pc" {
		t.Fatalf("副本直链路由未携带副本 CloudPath/PickCode: %+v", eff)
	}
}
