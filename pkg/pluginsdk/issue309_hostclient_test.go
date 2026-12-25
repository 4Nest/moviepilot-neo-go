package pluginsdk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestIssue309_HostFeatureAndPermissionsCompatibility(t *testing.T) {
	if HostFeatureDownloaderControl != "downloader.control.v1" {
		t.Fatalf("unexpected HostFeatureDownloaderControl: %q", HostFeatureDownloaderControl)
	}
	// 复用现有 downloader:write，不新增冗余权限枚举
	if !IsValidPermission(PermDownloaderWrite) {
		t.Fatal("downloader:write must remain valid")
	}
	if IsValidPermission("downloader:export") || IsValidPermission("downloader:transfer") {
		t.Fatal("must not introduce redundant downloader:export or downloader:transfer permissions")
	}
}

func TestIssue309_HostClientDownloaderBridgeRoundTrip(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-309"
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	var (
		seenControl  ControlTorrentsRequest
		seenTagsRaw  map[string]any
		seenAdd      AddTorrentRequest
		seenTransfer TransferTorrentRequest
	)

	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少 downloader:write 权限"})
			return false
		}
		return true
	}

	mux.HandleFunc("/host/v1/downloaders", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"downloaders": []DownloaderSnapshot{{Name: "qb-main", Type: "qbittorrent"}},
		})
	})
	mux.HandleFunc("/host/v1/downloaders/delete", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(DeleteTorrentResponse{Deleted: true, Message: "ok"})
	})
	mux.HandleFunc("/host/v1/downloaders/control", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seenControl)
		_ = json.NewEncoder(w).Encode(ControlTorrentsResponse{
			Success:    true,
			Downloader: seenControl.Downloader,
			Action:     seenControl.Action,
			Affected:   len(seenControl.Hashes),
			Message:    "ok",
		})
	})
	mux.HandleFunc("/host/v1/downloaders/tags", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		seenTagsRaw = nil
		_ = json.NewDecoder(r.Body).Decode(&seenTagsRaw)
		_ = json.NewEncoder(w).Encode(SetTorrentTagsResponse{
			Success:    true,
			Downloader: "qb-main",
			Affected:   1,
			Message:    "ok",
		})
	})
	mux.HandleFunc("/host/v1/downloaders/add", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seenAdd)
		_ = json.NewEncoder(w).Encode(AddTorrentResponse{
			Success:    true,
			Downloader: seenAdd.Downloader,
			Hash:       sampleHash,
			Name:       "Sample.2026",
			Message:    "ok",
		})
	})
	mux.HandleFunc("/host/v1/downloaders/transfer", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seenTransfer)
		if seenTransfer.SourceDownloader == "tr-unsupported" {
			w.WriteHeader(http.StatusNotImplemented)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: "当前下载器不支持远端导出原始 .torrent 文件",
				Data:    map[string]any{"code": "unsupported_operation"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(TransferTorrentResponse{
			Success:          true,
			SourceDownloader: seenTransfer.SourceDownloader,
			TargetDownloader: seenTransfer.TargetDownloader,
			SourceHash:       seenTransfer.Hash,
			Hash:             sampleHash,
			SourceStopped:    seenTransfer.StopSource,
			Rechecked:        seenTransfer.Recheck,
			Message:          "ok",
		})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, validToken)
	deniedCli := NewHostClient(sockPath, "wrong-token")

	// 0. 回归验证：既有 ListDownloaders / DeleteTorrent 100% 兼容
	dls, err := cli.ListDownloaders(ctx)
	if err != nil || len(dls) != 1 || dls[0].Name != "qb-main" {
		t.Fatalf("ListDownloaders compatibility failed: dls=%+v err=%v", dls, err)
	}
	deleted, msg, err := cli.DeleteTorrent(ctx, DeleteTorrentRequest{Downloader: "qb-main", Hash: sampleHash})
	if err != nil || !deleted || msg != "ok" {
		t.Fatalf("DeleteTorrent compatibility failed: deleted=%v msg=%q err=%v", deleted, msg, err)
	}

	// 1. ControlTorrents
	ctrlResp, err := cli.ControlTorrents(ctx, ControlTorrentsRequest{
		Downloader: "qb-main",
		Hashes:     []string{sampleHash},
		Action:     DownloaderActionRecheck,
	})
	if err != nil || !ctrlResp.Success || ctrlResp.Affected != 1 || seenControl.Action != DownloaderActionRecheck {
		t.Fatalf("ControlTorrents failed: resp=%+v seen=%+v err=%v", ctrlResp, seenControl, err)
	}
	if _, err := deniedCli.ControlTorrents(ctx, ControlTorrentsRequest{Downloader: "qb-main", Hashes: []string{sampleHash}, Action: DownloaderActionStart}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for ControlTorrents, got %v", err)
	}

	// 2. SetTorrentTags：验证 Category nil 省略 vs 非 nil 空串显式序列化
	if _, err := cli.SetTorrentTags(ctx, SetTorrentTagsRequest{
		Downloader: "qb-main",
		Hashes:     []string{sampleHash},
		Tags:       []string{"seed"},
		Mode:       TorrentTagModeAppend,
	}); err != nil {
		t.Fatalf("SetTorrentTags without category failed: %v", err)
	}
	if _, exists := seenTagsRaw["category"]; exists {
		t.Fatalf("nil Category must be omitted from JSON, got %+v", seenTagsRaw)
	}
	emptyCat := ""
	if _, err := cli.SetTorrentTags(ctx, SetTorrentTagsRequest{
		Downloader: "qb-main",
		Hashes:     []string{sampleHash},
		Category:   &emptyCat,
	}); err != nil {
		t.Fatalf("SetTorrentTags clear category failed: %v", err)
	}
	if catVal, exists := seenTagsRaw["category"]; !exists || catVal != "" {
		t.Fatalf("empty non-nil Category must serialize as empty string, got %+v", seenTagsRaw)
	}

	// 3. AddTorrent
	autoTMM := false
	b64 := base64.StdEncoding.EncodeToString([]byte("d4:infod4:name4:demoee"))
	addResp, err := cli.AddTorrent(ctx, AddTorrentRequest{
		Downloader:    "qb-main",
		TorrentBase64: b64,
		SavePath:      "/downloads/movies",
		Paused:        true,
		SkipChecking:  true,
		Tags:          []string{"seed"},
		Category:      "movies",
		AutoTMM:       &autoTMM,
	})
	if err != nil || !addResp.Success || addResp.Hash != sampleHash || seenAdd.AutoTMM == nil || *seenAdd.AutoTMM {
		t.Fatalf("AddTorrent failed: resp=%+v seen=%+v err=%v", addResp, seenAdd, err)
	}

	// 4. TransferTorrent 正常与 501 错误传播
	txResp, err := cli.TransferTorrent(ctx, TransferTorrentRequest{
		SourceDownloader: "qb-main",
		TargetDownloader: "tr-backup",
		Hash:             sampleHash,
		SavePath:         "/downloads/tr",
		Paused:           true,
		Recheck:          true,
		StopSource:       true,
	})
	if err != nil || !txResp.Success || !txResp.Rechecked || !txResp.SourceStopped || seenTransfer.TargetDownloader != "tr-backup" {
		t.Fatalf("TransferTorrent failed: resp=%+v seen=%+v err=%v", txResp, seenTransfer, err)
	}
	if _, err := cli.TransferTorrent(ctx, TransferTorrentRequest{
		SourceDownloader: "tr-unsupported",
		TargetDownloader: "qb-main",
		Hash:             sampleHash,
	}); err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("expected 501 error for unsupported transfer source, got %v", err)
	}
}
