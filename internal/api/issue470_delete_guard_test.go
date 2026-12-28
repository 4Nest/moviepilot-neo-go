package api_test

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestIssue470_DeleteTorrentAddedOnGuard 验证插件删种携带 added_on 时按代际精确校验并 fail-closed。
func TestIssue470_DeleteTorrentAddedOnGuard(t *testing.T) {
	const (
		hash    = "4700000000000000000000000000000000000001"
		addedOn = int64(1700000000)
	)
	ptr := func(v int64) *int64 { return &v }

	cases := []struct {
		name       string
		current    int64
		expected   *int64
		wantDelete bool
		wantMsg    string
	}{
		{name: "匹配时删除", current: addedOn, expected: ptr(addedOn), wantDelete: true, wantMsg: "ok"},
		{name: "省略时保持旧语义", current: addedOn, expected: nil, wantDelete: true, wantMsg: "ok"},
		{name: "省略且下载器无 added_on 时保持旧语义", current: 0, expected: nil, wantDelete: true, wantMsg: "ok"},
		{name: "同 hash 任务已重新添加", current: addedOn + 1, expected: ptr(addedOn), wantMsg: "added_on 不匹配"},
		{name: "下载器未提供 added_on", current: 0, expected: ptr(addedOn), wantMsg: "下载器未提供"},
		{name: "零值不得匹配缺失值", current: 0, expected: ptr(0), wantMsg: "必须为正整数"},
		{name: "负值非法", current: addedOn, expected: ptr(-1), wantMsg: "必须为正整数"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qb := newMockQBLenientServer([]mockQBTorrentEntry{
				{Hash: hash, InfohashV1: hash, Name: "Guard.mkv", State: "stalledUP", AddedOn: tc.current},
			})
			defer qb.Close()
			dlMgr := downloader.NewMultiManager(nil)
			if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "MainQB", Type: downloader.TypeQBittorrent, BaseURL: qb.srv.URL, Enabled: true, Default: true}); err != nil {
				t.Fatal(err)
			}
			subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{})
			caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{Downloader: dlMgr, SubscribeChain: subChain})
			subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
				Key:          chain.EpisodeLeaseKey{SubscribeID: 470, Season: 1, Episode: 1},
				DownloadHash: hash,
				Downloader:   "MainQB",
			})

			deleted, msg, err := caps.Downloader.DeleteTorrent(context.Background(), pluginsdk.DeleteTorrentRequest{
				Downloader: "MainQB", Hash: hash, AddedOn: tc.expected,
			})
			if err != nil || deleted != tc.wantDelete || !strings.Contains(msg, tc.wantMsg) {
				t.Fatalf("deleted=%v msg=%q err=%v，期望 deleted=%v msg 含 %q", deleted, msg, err, tc.wantDelete, tc.wantMsg)
			}
			wantCalls, wantLeases := 0, 1
			if tc.wantDelete {
				wantCalls, wantLeases = 1, 0
			}
			if _, _, n := qb.counts(); n != wantCalls {
				t.Fatalf("下载器删除接口调用 %d 次，期望 %d 次", n, wantCalls)
			}
			if n := len(subChain.ActiveLeasesSnapshot()); n != wantLeases {
				t.Fatalf("剩余订阅租约 %d 条，期望 %d 条（拒绝删除时不得释放租约）", n, wantLeases)
			}
		})
	}
}
