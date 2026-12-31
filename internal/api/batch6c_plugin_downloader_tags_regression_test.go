package api

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type batch6cStubDriver struct {
	downloader.Downloader
	name        string
	kind        string
	hash        string
	items       []downloader.TorrentItem
	exportBytes []byte
	addOpts     []downloader.AddOptions
}

func (s *batch6cStubDriver) Name() string { return s.name }
func (s *batch6cStubDriver) Type() string { return s.kind }
func (s *batch6cStubDriver) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return s.items, nil
}
func (s *batch6cStubDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	s.addOpts = append(s.addOpts, opts)
	return &downloader.AddResult{Hash: s.hash}, nil
}
func (s *batch6cStubDriver) ExportTorrent(_ context.Context, _ string) ([]byte, error) {
	return s.exportBytes, nil
}
func (s *batch6cStubDriver) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	return []downloader.TorrentFile{{Index: 0, Name: "tag-merge-test.mkv", Size: 2048, Progress: 100, Priority: 1, Wanted: true}}, nil
}

func TestBatch6C_H10R24_07_PluginAddAndTransferMergeRequiredTorrentTags(t *testing.T) {
	srcHash := strings.Repeat("a", 40)
	rawTor, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"name":   "tag-merge-test.mkv",
			"length": int64(2048),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srcStub := &batch6cStubDriver{
		name:        "qb-src",
		kind:        downloader.TypeQBittorrent,
		hash:        srcHash,
		items:       []downloader.TorrentItem{{Hash: srcHash, Name: "tag-merge-test.mkv"}},
		exportBytes: rawTor,
	}
	dstStub := &batch6cStubDriver{
		name: "tr-dst",
		kind: downloader.TypeTransmission,
		hash: srcHash,
	}

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetRequiredTags([]string{"MP_NEO_REQUIRED"})
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, srcStub)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission}, dstStub)

	ad := &pluginDownloaderAdapter{dl: dlMgr}
	wantMerged := dlMgr.MergeTorrentTags([]string{"custom", "MP_NEO_REQUIRED", "custom"})

	// 1. AddTorrent 必须通过 MergeTorrentTags 合并并去重系统必需标签 TORRENT_TAG
	addResp, err := ad.AddTorrent(t.Context(), pluginsdk.AddTorrentRequest{
		Downloader: "qb-src",
		Magnet:     "magnet:?xt=urn:btih:" + srcHash,
		Tags:       []string{" custom ", "MP_NEO_REQUIRED", "custom"},
	}, nil)
	if err != nil || addResp == nil || !addResp.Success {
		t.Fatalf("AddTorrent failed: resp=%+v err=%v", addResp, err)
	}
	if len(srcStub.addOpts) != 1 || !reflect.DeepEqual(srcStub.addOpts[0].Tags, wantMerged) {
		t.Fatalf("AddTorrent tags=%v, want %v", srcStub.addOpts, wantMerged)
	}

	// 2. TransferTorrent 必须通过 MergeTorrentTags 合并并去重系统必需标签 TORRENT_TAG
	xferResp, err := ad.TransferTorrent(t.Context(), pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             srcHash,
		Tags:             []string{"custom", "MP_NEO_REQUIRED", " custom "},
	})
	if err != nil || xferResp == nil || !xferResp.Success {
		t.Fatalf("TransferTorrent failed: resp=%+v err=%v", xferResp, err)
	}
	if len(dstStub.addOpts) != 1 || !reflect.DeepEqual(dstStub.addOpts[0].Tags, wantMerged) {
		t.Fatalf("TransferTorrent tags=%v, want %v", dstStub.addOpts, wantMerged)
	}
}
