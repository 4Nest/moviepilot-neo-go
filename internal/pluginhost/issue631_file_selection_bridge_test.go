package pluginhost

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue631BridgeDownloaderStub struct {
	snaps    []pluginsdk.DownloaderSnapshot
	xferResp *pluginsdk.TransferTorrentResponse
	xferErr  error
}

func (s *issue631BridgeDownloaderStub) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return s.snaps, nil
}
func (s *issue631BridgeDownloaderStub) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return false, "", nil
}
func (s *issue631BridgeDownloaderStub) ControlTorrents(context.Context, pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error) {
	return &pluginsdk.ControlTorrentsResponse{Success: true}, nil
}
func (s *issue631BridgeDownloaderStub) SetTorrentTags(context.Context, pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error) {
	return &pluginsdk.SetTorrentTagsResponse{Success: true}, nil
}
func (s *issue631BridgeDownloaderStub) AddTorrent(context.Context, pluginsdk.AddTorrentRequest, []byte) (*pluginsdk.AddTorrentResponse, error) {
	return &pluginsdk.AddTorrentResponse{Success: true}, nil
}
func (s *issue631BridgeDownloaderStub) TransferTorrent(context.Context, pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
	return s.xferResp, s.xferErr
}

func TestIssue631_HostFeaturesAndUDSBridgeFileSelection(t *testing.T) {
	// 1. 无 Downloader 网关时不宣告 downloader.file_selection.v1
	bareDir := t.TempDir()
	bareMgr, err := NewManager(Config{
		PluginsDir: filepath.Join(bareDir, "plugins"),
		ConfigDir:  filepath.Join(bareDir, "config"),
		RunDir:     filepath.Join(bareDir, "run"),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())

	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureDownloaderFileSelection) {
		t.Fatalf("bare HostFeatures must not advertise %q: %v", pluginsdk.HostFeatureDownloaderFileSelection, bareMgr.HostFeatures())
	}

	// 2. 装配 Downloader 网关后经真实 UDS Host Bridge 验证能力宣告、快照保留 0/false 与转种脱敏透传
	const (
		pluginToken = "tok-issue-631-uds"
		hPartial    = "1111111111111111111111111111111111111101"
		hAllUnwant  = "1111111111111111111111111111111111111102"
		hFullDone   = "1111111111111111111111111111111111111103"
		hFailSafe   = "1111111111111111111111111111111111111104"
	)

	stub := &issue631BridgeDownloaderStub{
		snaps: []pluginsdk.DownloaderSnapshot{{
			Name: "qb",
			Type: "qbittorrent",
			Torrents: []map[string]any{
				{
					"hash":               hPartial,
					"name":               "Partial.Done",
					"size":               int64(1000),
					"total_size":         int64(2000),
					"selected_size":      int64(1000),
					"has_unwanted_files": true,
					"all_files_complete": false,
					"completed":          true,
					"progress":           100.0,
					"tracker":            "https://tracker.example.invalid/announce?passkey=SECRET_631",
				},
				{
					"hash":               hAllUnwant,
					"name":               "All.Unwanted",
					"size":               int64(2000),
					"total_size":         int64(2000),
					"selected_size":      int64(0),
					"has_unwanted_files": true,
					"all_files_complete": false,
					"completed":          true,
					"progress":           100.0,
				},
				{
					"hash":               hFullDone,
					"name":               "Full.Complete",
					"size":               int64(2000),
					"total_size":         int64(2000),
					"selected_size":      int64(2000),
					"has_unwanted_files": false,
					"all_files_complete": true,
					"completed":          true,
					"progress":           100.0,
				},
				{
					"hash":          hFailSafe,
					"name":          "Hybrid.Pad.FailSafe",
					"size":          int64(3000),
					"total_size":    int64(3512),
					"selected_size": int64(3000),
					"completed":     true,
					"progress":      100.0,
				},
			},
		}},
		xferResp: &pluginsdk.TransferTorrentResponse{
			Success:          true,
			SourceDownloader: "qb",
			TargetDownloader: "tr",
			SourceHash:       hPartial,
			Hash:             hPartial,
			Rechecked:        false,
			Message:          "种子已添加至目标下载器 tr，但应用源端文件勾选失败（http://admin:SECRET_P@10.0.0.9:8080/api），目标种子已保持暂停、未自动启动",
		},
	}

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Downloader: stub,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloaderFileSelection) {
		t.Fatalf("HostFeatures missing %q: %v", pluginsdk.HostFeatureDownloaderFileSelection, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(
		mgr,
		"FileSelectionPlug",
		pluginToken,
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
	)

	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, pluginToken)
	ctx := context.Background()

	// 2a. 验证 GET /host/v1/capabilities 宣告 downloader.file_selection.v1
	caps, err := cli.GetHostCapabilities(ctx)
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureDownloaderFileSelection) {
		t.Fatalf("capabilities missing %q: %v", pluginsdk.HostFeatureDownloaderFileSelection, caps.Features)
	}

	// 2b. 验证 GET /host/v1/downloaders 经 sanitizePluginDownloaderSnapshots 完整保留 0 与 false 且脱敏 tracker
	snaps, err := cli.ListDownloaders(ctx)
	if err != nil {
		t.Fatalf("ListDownloaders via UDS failed: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Torrents) != 4 {
		t.Fatalf("unexpected snapshots: %+v", snaps)
	}
	rawSnap, _ := json.Marshal(snaps)
	if strings.Contains(string(rawSnap), "SECRET_631") {
		t.Fatalf("tracker passkey leaked via UDS: %s", string(rawSnap))
	}

	var decoded []pluginsdk.DownloaderTorrent
	torBytes, _ := json.Marshal(snaps[0].Torrents)
	if err := json.Unmarshal(torBytes, &decoded); err != nil {
		t.Fatalf("unmarshal into DownloaderTorrent failed: %v", err)
	}
	if decoded[0].TotalSize != 2000 || decoded[0].SelectedSize == nil || *decoded[0].SelectedSize != 1000 ||
		decoded[0].HasUnwantedFiles == nil || !*decoded[0].HasUnwantedFiles ||
		decoded[0].AllFilesComplete == nil || *decoded[0].AllFilesComplete {
		t.Fatalf("partial torrent fields lost through UDS: %+v", decoded[0])
	}
	if decoded[1].SelectedSize == nil || *decoded[1].SelectedSize != 0 ||
		decoded[1].HasUnwantedFiles == nil || !*decoded[1].HasUnwantedFiles {
		t.Fatalf("zero selected_size lost through UDS: %+v", decoded[1])
	}
	if decoded[2].HasUnwantedFiles == nil || *decoded[2].HasUnwantedFiles ||
		decoded[2].AllFilesComplete == nil || !*decoded[2].AllFilesComplete {
		t.Fatalf("false has_unwanted_files or true all_files_complete lost through UDS: %+v", decoded[2])
	}
	if decoded[3].TotalSize != 3512 || decoded[3].SelectedSize == nil || *decoded[3].SelectedSize != 3000 ||
		decoded[3].HasUnwantedFiles != nil || decoded[3].AllFilesComplete != nil {
		t.Fatalf("fail-safe unknown torrent fields must omit booleans while preserving sizes: %+v", decoded[3])
	}
	if _, exists := snaps[0].Torrents[3]["has_unwanted_files"]; exists {
		t.Fatalf("fail-safe row must omit has_unwanted_files key: %+v", snaps[0].Torrents[3])
	}
	if _, exists := snaps[0].Torrents[3]["all_files_complete"]; exists {
		t.Fatalf("fail-safe row must omit all_files_complete key: %+v", snaps[0].Torrents[3])
	}

	// 2c. 验证 POST /host/v1/downloaders/transfer 经 UDS 脱敏并透传目标暂停部分成功告警
	txResp, err := cli.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		Hash:             hPartial,
	})
	if err != nil {
		t.Fatalf("TransferTorrent via UDS failed: %v", err)
	}
	if txResp == nil || !txResp.Success || txResp.Hash != hPartial || !strings.Contains(txResp.Message, "目标种子已保持暂停、未自动启动") {
		t.Fatalf("unexpected transfer response: %+v", txResp)
	}
	if strings.Contains(txResp.Message, "SECRET_P") || strings.Contains(txResp.Message, "10.0.0.9") {
		t.Fatalf("transfer message leaked secret: %q", txResp.Message)
	}
}
