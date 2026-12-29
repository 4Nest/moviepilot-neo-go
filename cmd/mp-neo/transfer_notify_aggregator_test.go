package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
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
	if msg.MType != "整理入库" {
		t.Fatalf("整理失败通知应复用 MType=整理入库，实际=%q", msg.MType)
	}
	if !msg.AdminOnly {
		t.Fatalf("整理失败通知必须标记 AdminOnly=true 以防止泄露到公开频道")
	}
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

type stubPendingGroupRecognizer struct {
	parseCalls atomic.Int64
	ctxErrCnt  atomic.Int64
}

func (s *stubPendingGroupRecognizer) Parse(ctx context.Context, title, _ string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	s.parseCalls.Add(1)
	if ctx != nil && ctx.Err() != nil {
		s.ctxErrCnt.Add(1)
		return nil, ctx.Err()
	}
	season := 1
	return &domain.ParsedMedia{
		Type:        domain.MediaTypeTV,
		Title:       strings.TrimSuffix(strings.TrimSpace(title), ".S01E02.1080p"),
		BeginSeason: &season,
	}, nil
}

func (s *stubPendingGroupRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		p, err := s.Parse(ctx, it.Title, it.Subtitle, it.DirChain, it.IsFile)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

func TestDownloaderPendingGroupChecker_MultiDownloaderOrderIndependent(t *testing.T) {
	for _, slowFirst := range []bool{true, false} {
		name := "fast_first"
		if slowFirst {
			name = "slow_first"
		}
		t.Run(name, func(t *testing.T) {
			var healthyHits atomic.Int64
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(600 * time.Millisecond):
					_, _ = fmt.Fprint(w, "[]")
				}
			}))
			defer slow.Close()

			fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/torrents/info" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				healthyHits.Add(1)
				_, _ = fmt.Fprint(w, `[{"hash":"1234567890123456789012345678901234567890","name":"ActiveShow.S01E02.1080p","state":"downloading","progress":0.2,"dlspeed":600}]`)
			}))
			defer fast.Close()

			mgr := downloader.NewMultiManager(fast.Client())
			reg := func(instName, url string) {
				t.Helper()
				if _, err := mgr.Register(downloader.InstanceConfig{
					Name:    instName,
					Type:    downloader.TypeQBittorrent,
					BaseURL: url,
					Enabled: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if slowFirst {
				reg("a", slow.URL)
				reg("b", fast.URL)
			} else {
				reg("b", slow.URL)
				reg("a", fast.URL)
			}

			rec := &stubPendingGroupRecognizer{}
			c := newDownloaderPendingGroupChecker(mgr, nil, rec)
			if c.cacheTTL != defaultDownloaderPendingCacheTTL || c.queryTimeout != defaultDownloaderPendingQueryTimeout || c.maxConcurrency != defaultDownloaderPendingMaxConcurrency {
				t.Fatalf("默认配置不符合预期: ttl=%v timeout=%v maxConc=%d", c.cacheTTL, c.queryTimeout, c.maxConcurrency)
			}
			c.queryTimeout = 120 * time.Millisecond

			start := time.Now()
			active := c.HasPending(0, "ActiveShow", 1, nil)
			firstElapsed := time.Since(start)

			recheckStart := time.Now()
			again := c.HasPending(0, "ActiveShow", 1, nil)
			recheckElapsed := time.Since(recheckStart)

			if !active || !again {
				t.Fatalf("期望两种实例顺序下冷查与复查均发现活跃任务: active=%v again=%v", active, again)
			}
			if healthyHits.Load() != 1 {
				t.Fatalf("期望健康实例仅被查询 1 次（复查直接命中缓存短路），实际 %d 次", healthyHits.Load())
			}
			if firstElapsed >= 450*time.Millisecond {
				t.Fatalf("冷查耗时过长（未受总预算封顶）: %v", firstElapsed)
			}
			if recheckElapsed >= 80*time.Millisecond {
				t.Fatalf("健康快照命中后复查不应再次同步等待慢实例: %v", recheckElapsed)
			}
			if rec.parseCalls.Load() != 1 || rec.ctxErrCnt.Load() != 0 {
				t.Fatalf("慢实例超时不应连带取消健康实例元数据解析: parseCalls=%d ctxErrCnt=%d", rec.parseCalls.Load(), rec.ctxErrCnt.Load())
			}
		})
	}
}

func TestDownloaderPendingGroupChecker_PartialFailureDoesNotPolluteAndRecoversPromptly(t *testing.T) {
	var (
		fastHits atomic.Int64
		slowHits atomic.Int64
		// 0=超时, 1=HTTP 500 错误, 2=健康且有 SlowShow, 3=健康且确认空列表
		slowMode atomic.Int32
	)
	slowMode.Store(0)

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fastHits.Add(1)
		_, _ = fmt.Fprint(w, `[{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"FastShow","state":"downloading","progress":0.3,"dlspeed":1024}]`)
	}))
	defer fast.Close()

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		slowHits.Add(1)
		switch slowMode.Load() {
		case 0:
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
				_, _ = fmt.Fprint(w, "[]")
			}
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, "backend error")
		case 2:
			_, _ = fmt.Fprint(w, `[{"hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"SlowShow","state":"downloading","progress":0.4,"dlspeed":2048}]`)
		default:
			_, _ = fmt.Fprint(w, "[]")
		}
	}))
	defer slow.Close()

	mgr := downloader.NewMultiManager(fast.Client())
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "a_slow", Type: downloader.TypeQBittorrent, BaseURL: slow.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "b_fast", Type: downloader.TypeQBittorrent, BaseURL: fast.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	c := newDownloaderPendingGroupChecker(mgr, nil, nil)
	c.cacheTTL = 3 * time.Second
	c.queryTimeout = 100 * time.Millisecond
	c.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	// 1. slow 超时，fast 健康返回 FastShow -> 必须保留 fast 结果
	if !c.HasPending(0, "FastShow", 0, nil) {
		t.Fatalf("慢端超时不应影响健康实例 FastShow 的活跃判定")
	}
	if fastHits.Load() != 1 {
		t.Fatalf("期望 fastHits=1，实际 %d", fastHits.Load())
	}

	// 2. 查 SlowShow 时仅重查失败的 slow（不重查仍在 TTL 内的 fast），且失败不得覆盖 fast 有效快照
	if c.HasPending(0, "SlowShow", 0, nil) {
		t.Fatalf("slow 尚未恢复时 SlowShow 应返回 false")
	}
	if fastHits.Load() != 1 {
		t.Fatalf("fast 仍在 TTL 内，重查失败实例不应重复请求 fast，实际 fastHits=%d", fastHits.Load())
	}
	if !c.HasPending(0, "FastShow", 0, nil) {
		t.Fatalf("slow 超时后不得覆盖 fast 已有快照，FastShow 仍应返回 true")
	}

	// 3. slow 报 HTTP 500 同样不覆盖 fast 快照
	slowMode.Store(1)
	if c.HasPending(0, "SlowShow", 0, nil) {
		t.Fatalf("slow 报 500 时 SlowShow 应返回 false")
	}
	if !c.HasPending(0, "FastShow", 0, nil) {
		t.Fatalf("slow 报 500 后 fast 快照仍应有效")
	}

	// 4. slow 恢复健康（无需推进时钟跨过 3s cacheTTL），立即刷新发现 SlowShow 且保留 FastShow
	slowMode.Store(2)
	if !c.HasPending(0, "SlowShow", 0, nil) {
		t.Fatalf("慢端恢复健康后应立即重新查询并发现 SlowShow")
	}
	if fastHits.Load() != 1 {
		t.Fatalf("慢端恢复刷新时 fast 仍应命中缓存，实际 fastHits=%d", fastHits.Load())
	}
	if !c.HasPending(0, "FastShow", 0, nil) {
		t.Fatalf("慢端恢复后健康端 FastShow 仍应命中缓存")
	}

	// 5. 推进时钟过 cacheTTL，slow 成功返回空列表 -> 确认空列表被正常缓存，后续复查不再重复请求 slow
	slowMode.Store(3)
	clockMu.Lock()
	curTime = curTime.Add(4 * time.Second)
	clockMu.Unlock()

	if c.HasPending(0, "SlowShow", 0, nil) {
		t.Fatalf("slow 成功返回空列表后 SlowShow 应更新为 false")
	}
	slowHitsAfterEmpty := slowHits.Load()
	if c.HasPending(0, "SlowShow", 0, nil) {
		t.Fatalf("空列表缓存期内复查 SlowShow 应保持 false")
	}
	if slowHits.Load() != slowHitsAfterEmpty {
		t.Fatalf("成功返回空列表应在 TTL 内被缓存，不应重复请求 slow: before=%d after=%d", slowHitsAfterEmpty, slowHits.Load())
	}
}

func TestDownloaderPendingGroupChecker_AllUnavailableBoundedByTotalBudget(t *testing.T) {
	const (
		instanceCount = 6
		maxConc       = 3
		queryTimeout  = 140 * time.Millisecond
	)

	var (
		inFlight    atomic.Int32
		maxObserved atomic.Int32
		servers     []*httptest.Server
	)

	mgr := downloader.NewMultiManager(&http.Client{})
	for i := 0; i < instanceCount; i++ {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := inFlight.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
				_, _ = fmt.Fprint(w, "[]")
			}
		}))
		servers = append(servers, srv)
		if _, err := mgr.Register(downloader.InstanceConfig{
			Name:    fmt.Sprintf("dl_%02d", i),
			Type:    downloader.TypeQBittorrent,
			BaseURL: srv.URL,
			Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, srv := range servers {
			srv.Close()
		}
	}()

	c := newDownloaderPendingGroupChecker(mgr, nil, nil)
	c.queryTimeout = queryTimeout
	c.maxConcurrency = maxConc

	start := time.Now()
	got := c.HasPending(0, "AnyShow", 1, nil)
	elapsed := time.Since(start)

	if got {
		t.Fatalf("全部下载器不可用时应 fail-open 返回 false")
	}
	// 若按实例数累加为 6*140ms=840ms；受统一总预算封顶应接近 140ms，留宽裕调度余量至 450ms
	if elapsed >= 450*time.Millisecond {
		t.Fatalf("全部实例不可用时总耗时应受总预算封顶，实际 %v（timeout=%v, instances=%d）", elapsed, queryTimeout, instanceCount)
	}
	if peak := maxObserved.Load(); peak > maxConc {
		t.Fatalf("并发查询未受有界并发上限约束: observed=%d limit=%d", peak, maxConc)
	}
}

func TestDownloaderPendingGroupChecker_ConcurrentCallersAndCompletedHashExclusion(t *testing.T) {
	var (
		fastHits atomic.Int64
		slowHits atomic.Int64
	)

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowHits.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(400 * time.Millisecond):
			_, _ = fmt.Fprint(w, "[]")
		}
	}))
	defer slow.Close()

	// 健康实例含 1 个本批次刚完成整理的种子 + 1 个另一集活跃下载种子
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fastHits.Add(1)
		_, _ = fmt.Fprint(w, `[
			{"hash":"1111111111111111111111111111111111111111","name":"DoneOnlyShow","state":"uploading","progress":1.0,"dlspeed":0},
			{"hash":"2222222222222222222222222222222222222222","name":"MultiEpShow","state":"uploading","progress":1.0,"dlspeed":0},
			{"hash":"3333333333333333333333333333333333333333","name":"MultiEpShow","state":"downloading","progress":0.5,"dlspeed":1024}
		]`)
	}))
	defer fast.Close()

	mgr := downloader.NewMultiManager(fast.Client())
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "a_slow", Type: downloader.TypeQBittorrent, BaseURL: slow.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(downloader.InstanceConfig{Name: "b_fast", Type: downloader.TypeQBittorrent, BaseURL: fast.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	c := newDownloaderPendingGroupChecker(mgr, nil, nil)
	c.queryTimeout = 100 * time.Millisecond

	// 并发多调用方同时冷查，验证单飞合并、无数据竞争且总耗时不倍增
	const callers = 6
	results := make([]bool, callers)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				// 排除自身已完成 hash 后，仅剩本批次已完成种子 -> 应返回 false
				results[idx] = c.HasPending(0, "DoneOnlyShow", 0, map[string]struct{}{
					"1111111111111111111111111111111111111111": {},
				})
			} else {
				// 排除本批次已完成 hash 后，仍有同组另一颗活跃下载种子 -> 应返回 true
				results[idx] = c.HasPending(0, "MultiEpShow", 0, map[string]struct{}{
					"2222222222222222222222222222222222222222": {},
				})
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, got := range results {
		want := i%2 == 1
		if got != want {
			t.Fatalf("caller[%d]: got=%v want=%v", i, got, want)
		}
	}
	if fastHits.Load() != 1 {
		t.Fatalf("并发冷查应单飞合并，期望 fastHits=1，实际 %d", fastHits.Load())
	}
	if elapsed >= 450*time.Millisecond {
		t.Fatalf("并发调用方不应串行累加等待慢实例超时: %v", elapsed)
	}
}

func TestIsSchedulerDisabledByEnv(t *testing.T) {
	t.Setenv("MP_DISABLE_SCHEDULER", "")
	if isSchedulerDisabledByEnv(context.Background(), nil) {
		t.Fatal("未设置 MP_DISABLE_SCHEDULER 时不应禁用调度器")
	}
	for _, v := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Setenv("MP_DISABLE_SCHEDULER", v)
		if !isSchedulerDisabledByEnv(context.Background(), nil) {
			t.Fatalf("MP_DISABLE_SCHEDULER=%q 时应禁用后台调度器", v)
		}
	}
	t.Setenv("MP_DISABLE_SCHEDULER", "false")
	if isSchedulerDisabledByEnv(context.Background(), nil) {
		t.Fatal("MP_DISABLE_SCHEDULER=false 时不应禁用调度器")
	}
}

func TestDownloadAddedNotifyAggregator_BatchMergeContract(t *testing.T) {
	t.Run("exact_size_bytes_description_no_wrapper_hr_labels_and_backfill", func(t *testing.T) {
		var (
			mu      sync.Mutex
			emitted []map[string]any
		)
		agg := newDownloadAddedNotifyAggregator(
			30*time.Millisecond,
			2*time.Second,
			func(_ context.Context, merged map[string]any, _ int) {
				mu.Lock()
				emitted = append(emitted, merged)
				mu.Unlock()
			},
		)
		defer agg.CloseAndFlush()

		// 首颗：缺 webSource / resource_term / resource_effect / volume_factor / variant / description / H&R，带 page_url / link
		agg.Add(map[string]any{
			"tmdbid":            300101,
			"title_year":        "示例剧集 (2026)",
			"type":              "电视剧",
			"season_fmt":        "S01",
			"season_episode":    "S01E27",
			"download_episodes": "",
			"site_name":         "SiteA",
			"size":              "1.46 GB",
			"size_bytes":        int64(1567663063), // 约 1.4600 GB
			"torrent_title":     "Sample.Show.S01E27.2026.2160p.WEB-DL.H265.DV.DDP5.1-GroupA",
			"page_url":          "https://example.test/details?id=1",
			"link":              "https://example.test/details?id=1",
			"seeders":           50,
			"pubdate":           "2026-12-27 00:00:00",
			"freedate":          "2026-12-28 00:00:00",
			"description":       "",
			"webSource":         "",
			"resource_term":     "",
			"resource_effect":   "",
			"volume_factor":     "",
			"variant":           "",
			"hit_and_run":       "",
			"labels":            "国语, 中字, Dolby Vision",
			"username":          "tester",
		})
		// 次颗：带有效 description、webSource、resource_term、resource_effect、volume_factor、variant、H&R、重叠+新增 labels
		agg.Add(map[string]any{
			"tmdbid":            300101,
			"title_year":        "示例剧集 (2026)",
			"type":              "电视剧",
			"season_fmt":        "S01",
			"season_episode":    "S01E28",
			"download_episodes": "",
			"site_name":         "SiteB",
			"size":              "1.46 GB",
			"size_bytes":        int64(1567663063),
			"torrent_title":     "Sample.Show.S01E28.2026.2160p.WEB-DL.H265.DV.DDP5.1-GroupA",
			"page_url":          "https://example.test/details?id=2",
			"link":              "https://example.test/details?id=2",
			"description":       "示例剧集 第28集 | 类型: 剧情 奇幻",
			"webSource":         "TX",
			"resource_term":     "2160p WEB-DL H265 DV DDP 5.1",
			"resource_effect":   "DV",
			"volume_factor":     "免费",
			"variant":           "Pure",
			"hit_and_run":       "是",
			"labels":            "中字, dolby vision, 官方, HDR10+",
			"username":          "tester",
		})

		agg.CloseAndFlush()

		mu.Lock()
		defer mu.Unlock()
		if len(emitted) != 1 {
			t.Fatalf("期望合并为 1 条通知，实际 %d 条", len(emitted))
		}
		m := emitted[0]

		// 1. 描述不得带「已批量推送」外壳，首颗空时回退次颗原样文本
		if gotDesc, _ := m["description"].(string); gotDesc != "示例剧集 第28集 | 类型: 剧情 奇幻" {
			t.Fatalf("description 未按新契约原样保留/回退: got=%q", gotDesc)
		}
		// 2. 精确 size_bytes 累加
		wantTotal := int64(1567663063) * 2
		if gotBytes, _ := m["size_bytes"].(int64); gotBytes != wantTotal {
			t.Fatalf("size_bytes 累加不精确: got=%v want=%d", m["size_bytes"], wantTotal)
		}
		if m["size"] != formatHumanBytes(wantTotal) || m["total_size"] != formatHumanBytes(wantTotal) {
			t.Fatalf("size/total_size 渲染不一致: size=%v total_size=%v want=%s", m["size"], m["total_size"], formatHumanBytes(wantTotal))
		}
		// 3. 补删 page_url / link 及原有单条字段
		for _, deletedKey := range []string{"seeders", "pubdate", "freedate", "page_url", "link"} {
			if _, exists := m[deletedKey]; exists {
				t.Fatalf("批量合并后必须删除单条字段 %q，实际残留=%v", deletedKey, m[deletedKey])
			}
		}
		// 4. H&R 合并不得因首颗为空而被吞掉
		if m["hit_and_run"] != "是" {
			t.Fatalf("hit_and_run 合并失败: got=%v", m["hit_and_run"])
		}
		// 5. labels 保序去重（大小写不敏感）且含空格标签不拆词
		if m["labels"] != "国语, 中字, Dolby Vision, 官方, HDR10+" {
			t.Fatalf("labels 合并去重错误: got=%v", m["labels"])
		}
		// 6. 空字段回填
		if m["webSource"] != "TX" || m["resource_term"] != "2160p WEB-DL H265 DV DDP 5.1" ||
			m["resource_effect"] != "DV" || m["volume_factor"] != "免费" || m["variant"] != "Pure" {
			t.Fatalf("缺失字段未自动回填: webSource=%v resource_term=%v resource_effect=%v volume_factor=%v variant=%v",
				m["webSource"], m["resource_term"], m["resource_effect"], m["volume_factor"], m["variant"])
		}
		// 7. 站点与季集汇总
		if m["site_name"] != "SiteA / SiteB" || m["season_episode"] != "S01E27-E28" || m["download_episodes"] != "E27-E28" {
			t.Fatalf("站点或季集汇总错误: site=%v se=%v dl=%v", m["site_name"], m["season_episode"], m["download_episodes"])
		}
	})

	t.Run("missing_size_drops_size_fields_and_empty_description_stays_empty_and_bool_hr", func(t *testing.T) {
		var (
			mu      sync.Mutex
			emitted []map[string]any
		)
		agg := newDownloadAddedNotifyAggregator(
			30*time.Millisecond,
			2*time.Second,
			func(_ context.Context, merged map[string]any, _ int) {
				mu.Lock()
				emitted = append(emitted, merged)
				mu.Unlock()
			},
		)
		defer agg.CloseAndFlush()

		agg.Add(map[string]any{
			"tmdbid":         300102,
			"title_year":     "缺体积剧集 (2026)",
			"type":           "电视剧",
			"season_fmt":     "S01",
			"season_episode": "S01E01",
			"site_name":      "SiteA",
			"size":           "1.50 GB",
			"size_bytes":     int64(1610612736),
			"torrent_title":  "MissingSize.S01E01.2160p",
			"description":    "",
			"hit_and_run":    false,
			"username":       "tester",
		})
		// 第二颗缺少有效体积，但携带布尔 H&R=true
		agg.Add(map[string]any{
			"tmdbid":         300102,
			"title_year":     "缺体积剧集 (2026)",
			"type":           "电视剧",
			"season_fmt":     "S01",
			"season_episode": "S01E02",
			"site_name":      "SiteA",
			"size":           "",
			"torrent_title":  "MissingSize.S01E02.2160p",
			"description":    "",
			"hit_and_run":    true,
			"username":       "tester",
		})

		agg.CloseAndFlush()

		mu.Lock()
		defer mu.Unlock()
		if len(emitted) != 1 {
			t.Fatalf("期望 1 条通知，实际 %d 条", len(emitted))
		}
		m := emitted[0]
		for _, k := range []string{"size", "total_size", "size_bytes"} {
			if _, exists := m[k]; exists {
				t.Fatalf("存在缺体积种子时（HasAllBytes=false）不得输出不完整的 %q 字段，实际=%v", k, m[k])
			}
		}
		if desc, _ := m["description"].(string); desc != "" {
			t.Fatalf("全批次描述为空时应保持空串而非套壳，实际=%q", desc)
		}
		if m["hit_and_run"] != true {
			t.Fatalf("布尔 H&R 合并后应保留 true，实际=%v", m["hit_and_run"])
		}
	})
}

func TestTransferNotifyAggregator_PreservesResourceEffect(t *testing.T) {
	var (
		mu      sync.Mutex
		emitted []*aggregatedTransferBatch
	)
	agg := newTransferNotifyAggregator(20*time.Millisecond, 20*time.Millisecond, time.Second, nil, func(_ context.Context, b *aggregatedTransferBatch) {
		mu.Lock()
		emitted = append(emitted, b)
		mu.Unlock()
	})
	agg.Add(chain.TransferCompleteEventPayload{
		TMDBID:    400101,
		Title:     "特效剧集",
		MediaType: domain.MediaTypeTV,
		Season:    1,
		Episodes:  []int{1},
	})
	agg.Add(chain.TransferCompleteEventPayload{
		TMDBID:         400101,
		Title:          "特效剧集",
		MediaType:      domain.MediaTypeTV,
		Season:         1,
		Episodes:       []int{2},
		ResourceTerm:   "2160p WEB-DL H265 DV DDP 5.1",
		ResourceEffect: "DV",
	})
	agg.CloseAndFlush()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("期望 1 个汇总批次，实际 %d", len(emitted))
	}
	if emitted[0].ResourceEffect != "DV" || emitted[0].ResourceTerm != "2160p WEB-DL H265 DV DDP 5.1" {
		t.Fatalf("入库聚合未回填 ResourceEffect/ResourceTerm: eff=%q term=%q", emitted[0].ResourceEffect, emitted[0].ResourceTerm)
	}
}

type syncLogBuf571 struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf571) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf571) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestIssue571_TransferFailAdminOnlyAndSuccessPublicChannelEndToEnd(t *testing.T) {
	type capturedTG struct {
		ChatID string
		Text   string
		HasBtn bool
	}
	var (
		mu          sync.Mutex
		tgCalls     []capturedTG
		webhookHits int
		observed    []domain.NotificationMessage
		logBuf      syncLogBuf571
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		chatID := strings.TrimSpace(fmt.Sprint(body["chat_id"]))
		text := strings.TrimSpace(fmt.Sprint(body["text"]))
		_, hasMarkup := body["reply_markup"]
		mu.Lock()
		tgCalls = append(tgCalls, capturedTG{
			ChatID: chatID,
			Text:   text,
			HasBtn: hasMarkup,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":9001}}`))
	}))
	defer tgSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		webhookHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"wh-9001"}`))
	}))
	defer webhookSrv.Close()

	reset := func() {
		mu.Lock()
		tgCalls = nil
		webhookHits = 0
		observed = nil
		mu.Unlock()
	}

	const publicChannelID = "-100999888777"
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	disp := notify.NewDispatcher(notify.QueueOptions{
		Capacity:       32,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
		Logger:         logger,
		OnDispatch: func(msg domain.NotificationMessage) {
			mu.Lock()
			observed = append(observed, msg)
			mu.Unlock()
		},
	})
	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "tg-public",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      publicChannelID,
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	webhookCli := notify.NewAppPushClient(notify.AppPushConfig{
		Name:                "webhook-public",
		Provider:            notify.AppPushProviderWebhook,
		ServerURL:           webhookSrv.URL,
		AllowPrivateNetwork: true,
		HTTPClient:          webhookSrv.Client(),
	})

	disp.ReplaceAllWithScopes([]notify.ChannelRegistration{
		{Driver: tgCli, Type: "telegram", Switches: []string{"整理入库"}},
		{Driver: webhookCli, Type: "webhook", Switches: []string{"整理入库"}},
	}, notify.DefaultGlobalNotificationScopes()) // 默认 整理入库 = all
	disp.SetAdminRecipientsResolver(func(context.Context) notify.AdminRecipients {
		return notify.AdminRecipients{TelegramUserIDs: []string{"10002"}}
	})
	disp.Start(context.Background())
	defer func() { _ = disp.Close(context.Background()) }()

	// 1. 真实 bindNotificationEvents 链路：同一 整理入库=all 下同时发布整理成功与整理失败事件
	bus := eventbus.New(4)
	unbind := bindNotificationEvents(bus, nil, disp, nil, nil, nil, nil, nil)
	bus.Publish(context.Background(), domain.EventTransferComplete, chain.TransferCompleteEventPayload{
		TMDBID:        57101,
		Title:         "入库成功影片",
		Year:          "2026",
		MediaType:     domain.MediaTypeMovie,
		MediaRelPath:  domain.MediaRelPath("Movies/入库成功影片 (2026)/入库成功影片.mkv"),
		CloudUploaded: true,
	})
	bus.Publish(context.Background(), domain.EventTransferFailed, chain.TransferFailedEventPayload{
		TransferID: 57188,
		TMDBID:     57102,
		Title:      "风控失败剧集",
		MediaType:  domain.MediaTypeTV,
		Season:     1,
		Episodes:   []int{1},
		SrcPath:    "/media/Raw/FailShow.S01E01.mkv",
		Reason:     "115 接口触发限流或风控冷却中",
	})
	// 立即等待事件总线消费完毕再关闭聚合器刷出两批通知，零延迟且零竞态
	if err := bus.WaitIdle(context.Background()); err != nil {
		t.Fatalf("等待事件总线空闲失败: %v", err)
	}
	unbind()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ready := len(tgCalls) >= 3 && webhookHits >= 1
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	var (
		publicTexts []string
		adminChats  []string
		adminBtnCnt int
	)
	for _, c := range tgCalls {
		switch c.ChatID {
		case publicChannelID:
			publicTexts = append(publicTexts, c.Text)
		default:
			adminChats = append(adminChats, c.ChatID)
			if c.HasBtn {
				adminBtnCnt++
			}
			if !strings.Contains(c.Text, "整理失败") || !strings.Contains(c.Text, "风控失败剧集") {
				t.Fatalf("管理员私聊收到非预期消息: %+v", c)
			}
		}
	}
	gotWH := webhookHits
	gotObs := len(observed)
	mu.Unlock()

	if len(publicTexts) != 1 || !strings.Contains(publicTexts[0], "入库成功影片") || strings.Contains(publicTexts[0], "整理失败") || strings.Contains(publicTexts[0], "风控失败剧集") {
		t.Fatalf("公开频道 %s 应仅收到 1 条整理成功通知且严禁出现整理失败告警，实际=%+v", publicChannelID, publicTexts)
	}
	if !reflect.DeepEqual(adminChats, []string{"10001", "10002"}) || adminBtnCnt != 2 {
		t.Fatalf("整理失败通知（含重试按钮）应仅定向投递管理员 [10001 10002]，实际 chats=%v btnCnt=%d", adminChats, adminBtnCnt)
	}
	if gotWH != 1 || gotObs != 1 {
		t.Fatalf("整理成功应触发 1 次 Webhook 与 1 次 OnDispatch，失败不得触发，实际 webhook=%d obs=%d", gotWH, gotObs)
	}

	// 2. 无有效管理员目标时（仍为 整理入库=all）：整理失败必须 Fail-Closed 跳过，绝不回退公开频道
	reset()
	tgNoAdmin := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "tg-public-noadmin",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      publicChannelID,
		AdminUserIDs:       []string{"-100111222", "@public_only"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	disp.ReplaceAllWithScopes([]notify.ChannelRegistration{
		{Driver: tgNoAdmin, Type: "telegram", Switches: []string{"整理入库"}},
		{Driver: webhookCli, Type: "webhook", Switches: []string{"整理入库"}},
	}, map[string]notify.NotificationScope{
		"整理入库": notify.NotificationScopeAll,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) notify.AdminRecipients {
		return notify.AdminRecipients{}
	})

	unbind2 := bindNotificationEvents(bus, nil, disp, nil, nil, nil, nil, nil)
	bus.Publish(context.Background(), domain.EventTransferFailed, chain.TransferFailedEventPayload{
		TransferID: 57189,
		TMDBID:     57103,
		Title:      "无管理员失败剧集",
		MediaType:  domain.MediaTypeTV,
		Season:     1,
		Episodes:   []int{2},
		SrcPath:    "/media/Raw/NoAdmin.S01E02.mkv",
		Reason:     "目标路径非法",
	})
	if err := bus.WaitIdle(context.Background()); err != nil {
		t.Fatalf("等待事件总线空闲失败: %v", err)
	}
	unbind2()
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	if len(tgCalls) != 0 || webhookHits != 0 || len(observed) != 0 {
		t.Fatalf("无有效管理员目标时整理失败严禁泄露公开频道或公共渠道: tg=%+v wh=%d obs=%d", tgCalls, webhookHits, len(observed))
	}
	mu.Unlock()
	if !strings.Contains(logBuf.String(), "admin_only_no_valid_recipients") {
		t.Fatalf("期望记录 admin_only_no_valid_recipients 日志，实际=%s", logBuf.String())
	}

	// 3. 整理入库=off 时：即便配置了有效管理员，整理失败同样遵守全局关闭开关不发送
	reset()
	disp.ReplaceAllWithScopes([]notify.ChannelRegistration{
		{Driver: tgCli, Type: "telegram", Switches: []string{"整理入库"}},
	}, map[string]notify.NotificationScope{
		"整理入库": notify.NotificationScopeOff,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) notify.AdminRecipients {
		return notify.AdminRecipients{TelegramUserIDs: []string{"10002"}}
	})

	unbind3 := bindNotificationEvents(bus, nil, disp, nil, nil, nil, nil, nil)
	bus.Publish(context.Background(), domain.EventTransferFailed, chain.TransferFailedEventPayload{
		TransferID: 57190,
		TMDBID:     57104,
		Title:      "关闭分类失败剧集",
		MediaType:  domain.MediaTypeTV,
		Season:     1,
		Episodes:   []int{3},
		SrcPath:    "/media/Raw/OffCat.S01E03.mkv",
		Reason:     "手动整理拦截",
	})
	if err := bus.WaitIdle(context.Background()); err != nil {
		t.Fatalf("等待事件总线空闲失败: %v", err)
	}
	unbind3()
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	if len(tgCalls) != 0 || len(observed) != 0 {
		t.Fatalf("整理入库=off 时整理失败应遵守开关不发送，实际 tg=%+v obs=%d", tgCalls, len(observed))
	}
	mu.Unlock()
}
