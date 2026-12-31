package chain

import (
	"context"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// TestDownloaderDispatcherAdapter_ListActiveDownloadsExcludesTransferTags 验证活跃下载列表
// 会排除命中 TransferExcludeTags 的种子（例如刷流 / 保种标签），避免死种巡检误删非系统任务。
func TestDownloaderDispatcherAdapter_ListActiveDownloadsExcludesTransferTags(t *testing.T) {
	now := time.Now().UTC()
	mgr := downloader.NewMultiManager(nil)
	mgr.SetRequiredTags([]string{"MOVIEPILOT"})
	mgr.SetGlobalExcludeTags([]string{"brush"})
	drv := &stubReaperDriver{
		items: []downloader.TorrentItem{
			{Hash: "1111111111111111111111111111111111111111", Name: "BrushSeed", Tags: []string{"MOVIEPILOT", "brush", "brush-demo"}, Progress: 0, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "stalledDL"},
			{Hash: "2222222222222222222222222222222222222222", Name: "SystemSeed", Tags: []string{"MOVIEPILOT"}, Progress: 0, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "stalledDL"},
		},
	}
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-reaper-test", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

	adapter := NewDownloaderDispatcherAdapter(mgr)
	got, err := adapter.ListActiveDownloads(context.Background())
	if err != nil {
		t.Fatalf("ListActiveDownloads 失败: %v", err)
	}
	if len(got) != 1 || got[0].DownloadHash != "2222222222222222222222222222222222222222" {
		t.Fatalf("命中 TransferExcludeTags 的种子不应出现在活跃下载列表，实际=%+v", got)
	}
}
