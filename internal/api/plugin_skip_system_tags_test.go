package api

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestPluginAddTorrentTags_SkipSystemTags 验证插件加种标签策略：
// 默认合并系统必需标签 TORRENT_TAG；插件显式声明 SkipSystemTags（刷流 / 保种任务）时仅保留自身标签，
// 不会被自动整理（整理巡检按 TORRENT_TAG 筛种子）或死种巡检接管。
func TestPluginAddTorrentTags_SkipSystemTags(t *testing.T) {
	hash := strings.Repeat("b", 40)
	stub := &batch6cStubDriver{name: "qb-brush", kind: downloader.TypeQBittorrent, hash: hash}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetRequiredTags([]string{"MP_NEO_REQUIRED"})
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-brush", Type: downloader.TypeQBittorrent}, stub)
	ad := &pluginDownloaderAdapter{dl: dlMgr}

	// 1. SkipSystemTags=true：只保留插件自己的标签，不得混入系统必需标签。
	resp, err := ad.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
		Downloader:     "qb-brush",
		Magnet:         "magnet:?xt=urn:btih:" + hash,
		Tags:           []string{"brush-only"},
		SkipSystemTags: true,
	}, nil)
	if err != nil || resp == nil || !resp.Success {
		t.Fatalf("SkipSystemTags AddTorrent failed: resp=%+v err=%v", resp, err)
	}
	if len(stub.addOpts) != 1 || !reflect.DeepEqual(stub.addOpts[0].Tags, []string{"brush-only"}) {
		t.Fatalf("SkipSystemTags 标签应仅为插件标签，实际=%v", stub.addOpts)
	}

	// 2. 默认（SkipSystemTags=false）：仍合并系统必需标签，保持既有插件行为。
	resp2, err := ad.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
		Downloader: "qb-brush",
		Magnet:     "magnet:?xt=urn:btih:" + hash,
		Tags:       []string{"custom"},
	}, nil)
	if err != nil || resp2 == nil || !resp2.Success {
		t.Fatalf("默认 AddTorrent failed: resp=%+v err=%v", resp2, err)
	}
	wantMerged := dlMgr.MergeTorrentTags([]string{"custom"})
	if len(stub.addOpts) != 2 || !reflect.DeepEqual(stub.addOpts[1].Tags, wantMerged) {
		t.Fatalf("默认标签应合并系统必需标签，实际=%v want=%v", stub.addOpts, wantMerged)
	}
}
