package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestTransferNotifyAggregator_MergesFullSeasonAndWaitsForPendingUploads(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferBatch
		pending atomic.Bool
	)
	pending.Store(true)

	agg := newTransferNotifyAggregator(
		40*time.Millisecond,
		30*time.Millisecond,
		2*time.Second,
		func(tmdbID int, title string, season int, downloadHash string) bool {
			return pending.Load()
		},
		func(_ context.Context, b *aggregatedTransferBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)
	defer agg.CloseAndFlush()

	// 1. 模拟 115 慢速排队上传整季：E07 完成 -> 等待 120ms（远超 40ms debounce，但同季仍有在途上传）-> E08 完成 -> E09 完成
	base := chain.TransferCompleteEventPayload{
		TMDBID:        900101,
		Title:         "爱上草莓的季节",
		Year:          "2026",
		Category:      "日韩剧",
		MediaType:     domain.MediaTypeTV,
		Season:        1,
		ResourceTerm:  "1080p WEB-DL H264 AAC 2.0",
		DownloadHash:  "hash_strawberry_s01",
		CloudUploaded: true,
	}
	p7 := base
	p7.Episodes = []int{7}
	p7.FileSize = 1600 * 1024 * 1024
	agg.Add(p7)

	time.Sleep(110 * time.Millisecond)
	mu.Lock()
	midCount := len(emitted)
	mu.Unlock()
	if midCount != 0 {
		t.Fatalf("同季仍有在途 115 上传时不应提前发单集刷屏通知，实际已发 %d 条", midCount)
	}

	p8 := base
	p8.Episodes = []int{8}
	p8.FileSize = 1790 * 1024 * 1024
	agg.Add(p8)

	p9 := base
	p9.Episodes = []int{9}
	p9.FileSize = 1620 * 1024 * 1024
	agg.Add(p9)

	// 队列全部传完，pending 归零 -> 聚合器应在极短时间内合并发出唯一 1 条通知
	pending.Store(false)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(emitted)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("期望整季 3 集合并成 1 条通知，实际发出 %d 条", len(emitted))
	}
	b := emitted[0]
	if b.FileCount != 3 {
		t.Fatalf("期望 FileCount=3，实际 %d", b.FileCount)
	}
	wantEps := []int{7, 8, 9}
	if !reflect.DeepEqual(b.sortedEpisodes(), wantEps) {
		t.Fatalf("期望合并集数 %v，实际 %v", wantEps, b.sortedEpisodes())
	}
	if gotSE := formatCompactSeasonEpisode(b.Season, b.sortedEpisodes()); gotSE != "S01E07-E09" {
		t.Fatalf("期望 season_episode=S01E07-E09，实际 %q", gotSE)
	}
	wantSize := int64(1600+1790+1620) * 1024 * 1024
	if b.TotalSize != wantSize {
		t.Fatalf("期望累加大小 %d，实际 %d", wantSize, b.TotalSize)
	}
}

func TestTransferNotifyAggregator_SeparatesDifferentSeasonsAndFlushesOnClose(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferBatch
	)
	agg := newTransferNotifyAggregator(
		5*time.Second, // 故意设置长防抖，验证 CloseAndFlush 停机不丢消息
		time.Second,
		time.Minute,
		nil,
		func(_ context.Context, b *aggregatedTransferBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)

	agg.Add(chain.TransferCompleteEventPayload{TMDBID: 1001, Title: "药屋少女", MediaType: domain.MediaTypeTV, Season: 1, Episodes: []int{1}})
	agg.Add(chain.TransferCompleteEventPayload{TMDBID: 1001, Title: "药屋少女", MediaType: domain.MediaTypeTV, Season: 1, Episodes: []int{2}})
	agg.Add(chain.TransferCompleteEventPayload{TMDBID: 1001, Title: "药屋少女", MediaType: domain.MediaTypeTV, Season: 2, Episodes: []int{1}})

	agg.CloseAndFlush()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 {
		t.Fatalf("不同季（S01 与 S02）应各自合并，共发出 2 条通知，实际 %d 条", len(emitted))
	}
	gotBySeason := map[int]int{}
	for _, b := range emitted {
		gotBySeason[b.Season] = b.FileCount
	}
	if gotBySeason[1] != 2 || gotBySeason[2] != 1 {
		t.Fatalf("各季聚合数量不符: %+v", gotBySeason)
	}
}

func TestTransferFailNotifyAggregator_CoalescesAndUnfoldsReason(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferFailBatch
	)
	agg := newTransferFailNotifyAggregator(
		40*time.Millisecond,
		2*time.Second,
		func(_ context.Context, b *aggregatedTransferFailBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)
	defer agg.CloseAndFlush()

	// 模拟整季 13 集因 115 风控冷却连续失败
	for ep := 1; ep <= 13; ep++ {
		agg.Add(chain.TransferFailedEventPayload{
			TMDBID:    285574,
			Title:     "与你相恋到生命尽头",
			MediaType: domain.MediaTypeTV,
			Season:    1,
			Episodes:  []int{ep},
			SrcPath:   fmt.Sprintf("/media/Raw/Anime/Kimi.S01E%02d.mkv", ep),
			Reason:    "115 接口触发限流或风控冷却中 token=secret123",
		})
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(emitted)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("期望 13 集连续失败合并为 1 条汇总通知，实际发出 %d 条", len(emitted))
	}

	msg := buildTransferFailedNotification(emitted[0], time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC))
	if !strings.Contains(msg.Title, "与你相恋到生命尽头") || !strings.Contains(msg.Title, "S01E01-E13") || !strings.Contains(msg.Title, "共 13 个文件") {
		t.Fatalf("汇总失败标题不符合预期: %s", msg.Title)
	}
	if strings.Contains(msg.RichHTML, "<details") || strings.Contains(msg.RichHTML, "<summary") {
		t.Fatalf("整理失败原因必须直接外显，严禁折叠进 <details>: %s", msg.RichHTML)
	}
	for _, forbidden := range []string{"<h1", "<h2", "<h3", "<blockquote"} {
		if strings.Contains(strings.ToLower(msg.RichHTML), forbidden) {
			t.Fatalf("RichHTML 包含禁止标签 %q: %s", forbidden, msg.RichHTML)
		}
	}
	if !strings.Contains(msg.RichHTML, "115 接口触发限流或风控冷却中") {
		t.Fatalf("RichHTML 缺少明文失败原因: %s", msg.RichHTML)
	}
	if strings.Contains(msg.RichHTML, "secret123") || strings.Contains(msg.Text, "secret123") {
		t.Fatalf("失败通知严禁泄漏凭据明文: text=%s html=%s", msg.Text, msg.RichHTML)
	}
	// 无 TransferID 时提供兜底触发整理按钮
	if len(msg.Buttons) == 0 || len(msg.Buttons[0]) == 0 || msg.Buttons[0][0].CallbackData != "tg_retry:job" {
		t.Fatalf("无 TransferID 时应附带 tg_retry:job 兜底重试按钮，实际=%+v", msg.Buttons)
	}
}

func TestTransferFailedRetryButtons(t *testing.T) {
	// 单条记录 -> tg_retry:4821
	single := buildTransferFailedRetryButtons([]int64{4821})
	if len(single) != 1 || len(single[0]) != 1 || single[0][0].CallbackData != "tg_retry:4821" || !strings.Contains(single[0][0].Text, "重试") {
		t.Fatalf("单条重试按钮不符合预期: %+v", single)
	}

	// 多条记录 -> tg_retry:101,102,103
	multi := buildTransferFailedRetryButtons([]int64{101, 102, 103})
	if len(multi) != 1 || len(multi[0]) != 1 || multi[0][0].CallbackData != "tg_retry:101,102,103" || !strings.Contains(multi[0][0].Text, "(3)") {
		t.Fatalf("多条重试按钮不符合预期: %+v", multi)
	}

	// 超大批量 -> 保证每条 callback_data <= 64 字节并提供整理全部按钮
	manyIDs := make([]int64, 0, 20)
	for i := int64(100001); i < 100021; i++ {
		manyIDs = append(manyIDs, i)
	}
	overflow := buildTransferFailedRetryButtons(manyIDs)
	if len(overflow) != 1 || len(overflow[0]) != 2 || overflow[0][1].CallbackData != "tg_retry:job" {
		t.Fatalf("超限批次应提供前 N 条重试 + 整理全部双按钮: %+v", overflow)
	}
	if len(overflow[0][0].CallbackData) > 64 {
		t.Fatalf("callback_data 超过 Telegram 64 字节限制: len=%d val=%q", len(overflow[0][0].CallbackData), overflow[0][0].CallbackData)
	}
}

func TestTransferNotifyAggregator_PreservesWebSourceAndVariant(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferBatch
	)
	agg := newTransferNotifyAggregator(
		5*time.Second,
		time.Second,
		time.Minute,
		nil,
		func(_ context.Context, b *aggregatedTransferBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)

	// 首集缺失 WebSource/Variant，次集补齐，验证聚合批次可自动回填且忽略 main 默认变体
	agg.Add(chain.TransferCompleteEventPayload{
		TMDBID:         297921,
		Title:          "雪中悍刀行",
		Year:           "2026",
		MediaType:      domain.MediaTypeTV,
		Season:         1,
		Episodes:       []int{4},
		ContentVariant: domain.VariantMain,
		ResourceTerm:   "2160p WEB-DL H265 DDP 2.0",
	})
	agg.Add(chain.TransferCompleteEventPayload{
		TMDBID:         297921,
		Title:          "雪中悍刀行",
		Year:           "2026",
		MediaType:      domain.MediaTypeTV,
		Season:         1,
		Episodes:       []int{5},
		WebSource:      "TX",
		ContentVariant: domain.ContentVariant("Pure"),
		ResourceTerm:   "2160p WEB-DL H265 DDP 2.0",
	})

	agg.CloseAndFlush()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("期望合并为 1 批，实际 %d", len(emitted))
	}
	if emitted[0].WebSource != "TX" {
		t.Fatalf("期望 WebSource=TX，实际 %q", emitted[0].WebSource)
	}
	if emitted[0].Variant != "Pure" {
		t.Fatalf("期望 Variant=Pure，实际 %q", emitted[0].Variant)
	}
}

func TestTransferNotifyAggregator_MergesStaggeredSingleEpisodeTorrentsWhileDownloaderActive(t *testing.T) {
	var (
		mu       sync.Mutex
		emitted  []*aggregatedTransferBatch
		dlActive atomic.Bool
	)
	dlActive.Store(true)

	// 模拟《新聊斋》场景：整理队列早已清空（pendingChecker=false），但下载器里同剧同季其余单集种子仍在下载中
	agg := newTransferNotifyAggregator(
		30*time.Millisecond,
		20*time.Millisecond,
		3*time.Second,
		func(tmdbID int, title string, season int, downloadHash string) bool {
			return false
		},
		func(_ context.Context, b *aggregatedTransferBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)
	agg.SetDownloaderPendingChecker(
		25*time.Millisecond,
		500*time.Millisecond,
		func(tmdbID int, title string, season int, completedHashes map[string]struct{}) bool {
			if tmdbID != 284200 || season != 1 {
				return false
			}
			return dlActive.Load()
		},
	)
	defer agg.CloseAndFlush()

	// 21 集分 3 波错峰入库，每波间隔超过 idleDebounce（30ms），但下载器仍活跃
	for ep := 1; ep <= 21; ep++ {
		agg.Add(chain.TransferCompleteEventPayload{
			TMDBID:        284200,
			Title:         "新聊斋",
			Year:          "2026",
			Category:      "国产剧",
			MediaType:     domain.MediaTypeTV,
			Season:        1,
			Episodes:      []int{ep},
			FileSize:      1200 * 1024 * 1024,
			DownloadHash:  fmt.Sprintf("hash_liaozhai_e%02d", ep),
			CloudUploaded: true,
		})
		if ep == 7 || ep == 14 {
			time.Sleep(60 * time.Millisecond)
			mu.Lock()
			got := len(emitted)
			mu.Unlock()
			if got != 0 {
				t.Fatalf("第 %d 集入库时下载器仍有同剧活跃下载，不应提前拆分通知，已发 %d 条", ep, got)
			}
		}
	}

	// 全部 21 集下载并整理完毕，下载器同组活跃任务归零 -> 应立即合并发出唯一 1 条通知
	dlActive.Store(false)
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(emitted)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("期望 21 集错峰入库合并为 1 条通知，实际发出 %d 条", len(emitted))
	}
	b := emitted[0]
	if b.FileCount != 21 {
		t.Fatalf("期望 FileCount=21，实际 %d", b.FileCount)
	}
	if se := formatCompactSeasonEpisode(b.Season, b.sortedEpisodes()); se != "S01E01-E21" {
		t.Fatalf("期望 season_episode=S01E01-E21，实际 %q", se)
	}
}

func TestTransferNotifyAggregator_DownloaderStallTimeoutPreventsIndefiniteHold(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferBatch
	)
	agg := newTransferNotifyAggregator(
		25*time.Millisecond,
		20*time.Millisecond,
		5*time.Second,
		nil,
		func(_ context.Context, b *aggregatedTransferBatch) {
			mu.Lock()
			emitted = append(emitted, b)
			mu.Unlock()
		},
	)
	// 下载器一直报 pending，但无新集入库达到 stallWait(120ms) 后必须阶段性刷出，绝不憋死
	agg.SetDownloaderPendingChecker(
		25*time.Millisecond,
		120*time.Millisecond,
		func(tmdbID int, title string, season int, completedHashes map[string]struct{}) bool {
			return true
		},
	)
	defer agg.CloseAndFlush()

	agg.Add(chain.TransferCompleteEventPayload{
		TMDBID:    284200,
		Title:     "新聊斋",
		MediaType: domain.MediaTypeTV,
		Season:    1,
		Episodes:  []int{1},
	})

	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(emitted)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("超过静默无进展上限后应阶段性发出通知，实际 %d 条", len(emitted))
	}
}

func TestIsCandidatePendingTorrentAndGroupMatch(t *testing.T) {
	now := int64(1800000000)

	cases := []struct {
		name string
		item downloader.TorrentItem
		want bool
	}{
		{
			name: "活跃下载中有速度",
			item: downloader.TorrentItem{Hash: "a1", State: "downloading", RawState: "downloading", Progress: 45, DownloadSpeed: 1024 * 1024, AddedOn: now - 60},
			want: true,
		},
		{
			name: "排队下载中 queuedDL",
			item: downloader.TorrentItem{Hash: "a2", State: "downloading", RawState: "queuedDL", Progress: 0, DownloadSpeed: 0, AddedOn: now - 300},
			want: true,
		},
		{
			name: "近期刚完成待整理且无已整理标签",
			item: downloader.TorrentItem{Hash: "a3", State: "seeding", RawState: "uploading", Progress: 100, IsCompleted: true, CompletionOn: now - 60},
			want: true,
		},
		{
			name: "已贴已整理标签忽略",
			item: downloader.TorrentItem{Hash: "a4", State: "seeding", Progress: 100, IsCompleted: true, CompletionOn: now - 10, Tags: []string{"MOVIEPILOT", downloader.TransferredTag}},
			want: false,
		},
		{
			name: "暂停态忽略",
			item: downloader.TorrentItem{Hash: "a5", State: "paused", RawState: "pausedDL", Progress: 20, IsPaused: true, AddedOn: now - 30},
			want: false,
		},
		{
			name: "超过2分钟死种 stalledDL 忽略",
			item: downloader.TorrentItem{Hash: "a6", State: "stalled", RawState: "stalledDL", Progress: 10, IsStalled: true, DownloadSpeed: 0, AddedOn: now - 180},
			want: false,
		},
		{
			name: "刚添加1分钟内 stalledDL 给予起跑宽限",
			item: downloader.TorrentItem{Hash: "a7", State: "stalled", RawState: "stalledDL", Progress: 0, IsStalled: true, DownloadSpeed: 0, AddedOn: now - 45},
			want: true,
		},
		{
			name: "错误态 error 忽略",
			item: downloader.TorrentItem{Hash: "a8", State: "downloading", RawState: "error", Progress: 30, AddedOn: now - 30},
			want: false,
		},
		{
			name: "历史老旧未标已完成种子忽略",
			item: downloader.TorrentItem{Hash: "a9", State: "seeding", Progress: 100, IsCompleted: true, CompletionOn: now - 3600},
			want: false,
		},
	}
	for _, tc := range cases {
		if got := isCandidatePendingTorrent(tc.item, now); got != tc.want {
			t.Errorf("%s: got=%v want=%v", tc.name, got, tc.want)
		}
	}

	// 同组匹配：排除刚入库完成的自身 completedHash，避免自己等自己
	entries := []downloaderPendingEntry{
		{Hash: "self_hash", TMDBID: 284200, Title: "新聊斋", NormTitle: normalizeNotifyMatchTitle("新聊斋"), Season: 1, IsTV: true, IsCompleted: true},
	}
	if matchDownloaderPendingGroup(entries, 284200, "新聊斋", 1, map[string]struct{}{"self_hash": {}}) {
		t.Fatalf("仅剩本批次已完成整理的自身种子时不应判定为 pending")
	}
	// 同剧 S02 不应阻塞 S01
	entriesOtherSeason := []downloaderPendingEntry{
		{Hash: "s2_hash", TMDBID: 284200, Title: "新聊斋", NormTitle: normalizeNotifyMatchTitle("新聊斋"), Season: 2, IsTV: true, IsCompleted: false},
	}
	if matchDownloaderPendingGroup(entriesOtherSeason, 284200, "新聊斋", 1, nil) {
		t.Fatalf("不同季（S02）不应阻塞 S01 入库通知")
	}
	// 同剧 S01 活跃下载 -> 命中 pending
	entriesSameSeason := []downloaderPendingEntry{
		{Hash: "e02_hash", TMDBID: 284200, Title: "新聊斋", NormTitle: normalizeNotifyMatchTitle("新聊斋"), Season: 1, IsTV: true, IsCompleted: false},
	}
	if !matchDownloaderPendingGroup(entriesSameSeason, 284200, "新聊斋", 1, map[string]struct{}{"e01_hash": {}}) {
		t.Fatalf("同剧同季仍有活跃下载时应返回 pending=true")
	}
}

func TestDownloadAddedNotifyAggregator_MergesBatchAndKeepsSingleIntact(t *testing.T) {
	type emittedItem struct {
		merged map[string]any
		count  int
	}
	var (
		mu      sync.Mutex
		emitted []emittedItem
	)
	agg := newDownloadAddedNotifyAggregator(
		40*time.Millisecond,
		2*time.Second,
		func(_ context.Context, merged map[string]any, count int) {
			mu.Lock()
			emitted = append(emitted, emittedItem{merged: merged, count: count})
			mu.Unlock()
		},
	)
	defer agg.CloseAndFlush()

	// 1. 连续推送 21 集《新聊斋》S01
	for ep := 1; ep <= 21; ep++ {
		agg.Add(map[string]any{
			"tmdbid":            284200,
			"title_year":        "新聊斋 (2026)",
			"type":              "电视剧",
			"season_fmt":        "S01",
			"season_episode":    fmt.Sprintf("S01E%02d", ep),
			"download_episodes": fmt.Sprintf("E%02d", ep),
			"site_name":         "Audiences",
			"size":              "1.00 GB",
			"torrent_title":     fmt.Sprintf("新聊斋.S01E%02d.2160p", ep),
			"username":          "admin",
		})
	}
	// 2. 同时推送 1 部独立电影（应单独原样保留）
	agg.Add(map[string]any{
		"tmdbid":        99999,
		"title_year":    "测试电影 (2026)",
		"type":          "电影",
		"site_name":     "MTeam",
		"size":          "12.50 GB",
		"torrent_title": "Test.Movie.2026.2160p",
		"seeders":       88,
		"username":      "admin",
	})

	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(emitted)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 {
		t.Fatalf("期望发出 2 条通知（1 条 21 集汇总 + 1 条电影单条），实际 %d 条", len(emitted))
	}

	var tvItem, movieItem *emittedItem
	for i := range emitted {
		if emitted[i].merged["title_year"] == "新聊斋 (2026)" {
			tvItem = &emitted[i]
		} else if emitted[i].merged["title_year"] == "测试电影 (2026)" {
			movieItem = &emitted[i]
		}
	}
	if tvItem == nil || tvItem.count != 21 {
		t.Fatalf("剧集汇总缺失或数量不对: %+v", tvItem)
	}
	if tvItem.merged["season_episode"] != "S01E01-E21" || tvItem.merged["download_episodes"] != "E01-E21" {
		t.Fatalf("剧集集号合并错误: se=%v dl=%v", tvItem.merged["season_episode"], tvItem.merged["download_episodes"])
	}
	if tvItem.merged["size"] != "21.00 GB" {
		t.Fatalf("期望累加大小 21.00 GB，实际 %v", tvItem.merged["size"])
	}
	if movieItem == nil || movieItem.count != 1 || movieItem.merged["seeders"] != 88 {
		t.Fatalf("单条电影通知应原样保留全部字段: %+v", movieItem)
	}
}
