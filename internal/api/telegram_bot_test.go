package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type tgMockCall struct {
	Method  string
	Payload map[string]any
}

type tgMockDownloader struct {
	mu       sync.Mutex
	name     string
	torrents []downloader.TorrentItem
}

func (d *tgMockDownloader) Name() string { return d.name }
func (d *tgMockDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *tgMockDownloader) Ping(context.Context) (string, error) {
	return "mock-qb", nil
}
func (d *tgMockDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]downloader.TorrentItem, len(d.torrents))
	copy(out, d.torrents)
	return out, nil
}
func (d *tgMockDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *tgMockDownloader) StartTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.torrents {
		for _, h := range hashes {
			if strings.EqualFold(d.torrents[i].Hash, h) {
				d.torrents[i].IsPaused = false
				d.torrents[i].State = "downloading"
			}
		}
	}
	return nil
}
func (d *tgMockDownloader) StopTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.torrents {
		for _, h := range hashes {
			if strings.EqualFold(d.torrents[i].Hash, h) {
				d.torrents[i].IsPaused = true
				d.torrents[i].State = "paused"
			}
		}
	}
	return nil
}
func (d *tgMockDownloader) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *tgMockDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *tgMockDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *tgMockDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *tgMockDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{DownloadSpeed: 12 * 1024 * 1024, UploadSpeed: 2 * 1024 * 1024}, nil
}
func (d *tgMockDownloader) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *tgMockDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *tgMockDownloader) Reannounce(context.Context, []string) error { return nil }

func TestTelegramBot_CommandsCallbacksSearchAndAuth(t *testing.T) {
	ctx := context.Background()

	// 1. 初始化临时 SQLite DB + 订阅/缓存/下载器/调度器/TMDB Mock
	dbPath := filepath.Join(t.TempDir(), "tg_bot_test.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "药屋少女的呢喃",
		Year:         "2023",
		Type:         domain.MediaTypeTV,
		TMDBID:       220542,
		Season:       2,
		TotalEpisode: 24,
		LackEpisode:  3,
		State:        "R",
		Username:     "admin",
	})
	if err != nil {
		t.Fatalf("预置订阅失败: %v", err)
	}
	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "TestPT",
		Domain:   "testpt.example.com",
		URL:      "https://testpt.example.com",
		IsActive: true,
		Pri:      1,
	}); err != nil {
		t.Fatalf("预置站点失败: %v", err)
	}

	lruCache := cache.NewShardedLRU(128, 4)
	lruCache.Set("recog:demo", "cached", time.Minute)
	extraCleared := 0

	mockDL := &tgMockDownloader{
		name: "MainQB",
		torrents: []downloader.TorrentItem{
			{
				Hash:          "abcdef1234567890abcdef1234567890abcdef12",
				Name:          "Dune.Part.Two.2024.2160p.WEB-DL.mkv",
				Size:          20 << 30,
				Progress:      42.5,
				DownloadSpeed: 12 * 1024 * 1024,
				State:         "downloading",
				IsPaused:      false,
			},
		},
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "MainQB", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, mockDL)

	var ccTriggered atomic.Int32
	sched := scheduler.New(scheduler.Options{})
	if err := sched.Register(scheduler.JobConfig{
		ID:   scheduler.JobCookieCloud,
		Name: "CookieCloud",
		Fn: func(context.Context, scheduler.ProgressReporter) error {
			ccTriggered.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("注册测试定时任务失败: %v", err)
	}
	sched.Start()
	defer func() { _ = sched.Stop(context.Background()) }()

	// Mock TMDB 搜索与详情服务
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/search/multi"):
			_, _ = w.Write([]byte(`{"results":[{"id":693134,"media_type":"movie","title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}]}`))
		case strings.Contains(r.URL.Path, "/movie/693134"):
			_, _ = w.Write([]byte(`{"id":693134,"title":"沙丘2","release_date":"2024-02-27","vote_average":8.3,"overview":"沙漠星球史诗"}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer tmdbSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "test-tmdb-key",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo: subRepo,
	})

	// 2. Mock Telegram Bot API（支持 setMyCommands / deleteWebhook / getUpdates / sendMessage / editMessageText / answerCallbackQuery）
	var (
		callsMu    sync.Mutex
		calls      []tgMockCall
		pollServed atomic.Int32
	)
	recordCall := func(method string, payload map[string]any) {
		callsMu.Lock()
		calls = append(calls, tgMockCall{Method: method, Payload: payload})
		callsMu.Unlock()
	}
	lastCall := func(method string) *tgMockCall {
		callsMu.Lock()
		defer callsMu.Unlock()
		for i := len(calls) - 1; i >= 0; i-- {
			if calls[i].Method == method {
				c := calls[i]
				return &c
			}
		}
		return nil
	}

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		recordCall(method, payload)

		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getUpdates":
			if pollServed.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":101,"message":{"message_id":10,"chat":{"id":10001,"type":"private"},"from":{"id":10001,"username":"owner"},"text":"/version@mp_neo_bot"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case "sendMessage", "editMessageText":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":88}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tgSrv.Close()

	var tgCli *notify.TelegramClient
	tgCli = notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "123456:TESTTOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001", "20002"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		PollTimeoutSec:     1,
		HTTPClient:         tgSrv.Client(),
	})

	var retriedIDs []int64
	handler := NewTelegramBotHandler(TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		DB:             database,
		Cache:          lruCache,
		Downloader:     dlMgr,
		Metadata:       metaAgg,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		Scheduler:      sched,
		RetryTransferHistory: func(_ context.Context, historyID int64) (string, error) {
			retriedIDs = append(retriedIDs, historyID)
			return "已重新入队整理 #4821（火场追凶）", nil
		},
		OnClearCache: func() int {
			extraCleared++
			return 2
		},
		Superuser: "admin",
	})

	// 3. 验证 SetMyCommands 与 DeleteWebhook
	if err := tgCli.DeleteWebhook(ctx, false); err != nil {
		t.Fatalf("DeleteWebhook 失败: %v", err)
	}
	if err := tgCli.SetMyCommands(ctx, DefaultTelegramCommands()); err != nil {
		t.Fatalf("SetMyCommands 失败: %v", err)
	}
	cmdCall := lastCall("setMyCommands")
	if cmdCall == nil {
		t.Fatal("未收到 setMyCommands 调用")
	}
	cmdsArr, _ := cmdCall.Payload["commands"].([]any)
	if len(cmdsArr) < 8 {
		t.Fatalf("注册命令数不足，实际=%d", len(cmdsArr))
	}

	// 4. 验证 PollOnce 拉取 /version@mp_neo_bot 并自动回复版本信息
	nextOffset, err := tgCli.PollOnce(ctx, 0, *handler)
	if err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	if nextOffset != 102 {
		t.Fatalf("期望 nextOffset=102，实际=%d", nextOffset)
	}
	verMsg := lastCall("sendMessage")
	if verMsg == nil || !strings.Contains(verMsg.Payload["text"].(string), "系统状态") {
		t.Fatalf("/version 回复内容不符合预期: %+v", verMsg)
	}

	// 5. 验证 /subscribes 与内联暂停回调 tg_sub:toggle
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 102,
		Message: &notify.TelegramMessage{
			MessageID: 11,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      "/subscribes 药屋",
		},
	}, *handler); err != nil {
		t.Fatalf("/subscribes 处理失败: %v", err)
	}
	subMsg := lastCall("sendMessage")
	if subMsg == nil || !strings.Contains(subMsg.Payload["text"].(string), "药屋少女的呢喃") || !strings.Contains(subMsg.Payload["text"].(string), "21/24集") {
		t.Fatalf("/subscribes 响应不符合预期: %+v", subMsg)
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 103,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-sub-pause",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 88, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "tg_sub:toggle:1:1",
		},
	}, *handler); err != nil {
		t.Fatalf("tg_sub:toggle 回调失败: %v", err)
	}
	updatedSub, _ := subRepo.GetSubscribe(ctx, subID)
	if updatedSub == nil || updatedSub.State != "S" {
		t.Fatalf("期望订阅被暂停为 S，实际=%+v", updatedSub)
	}

	// 6. 验证 /downloading 与内联暂停下载回调 tg_dl:pause
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 104,
		Message: &notify.TelegramMessage{
			MessageID: 12,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      "/downloading",
		},
	}, *handler); err != nil {
		t.Fatalf("/downloading 处理失败: %v", err)
	}
	dlMsg := lastCall("sendMessage")
	if dlMsg == nil || !strings.Contains(dlMsg.Payload["text"].(string), "Dune.Part.Two") {
		t.Fatalf("/downloading 响应未包含活跃任务: %+v", dlMsg)
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 105,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-dl-pause",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 88, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "tg_dl:pause:0:abcdef123456",
		},
	}, *handler); err != nil {
		t.Fatalf("tg_dl:pause 回调失败: %v", err)
	}
	if !mockDL.torrents[0].IsPaused {
		t.Fatal("点击暂停按钮后下载任务应处于 IsPaused=true 状态")
	}

	// 7. 验证 /clear_cache 与 /cookiecloud（管理员权限 vs 非管理员拦截）
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 106,
		Message: &notify.TelegramMessage{
			MessageID: 13,
			Chat:      notify.TelegramChat{ID: 10001, Type: "group"},
			From:      &notify.TelegramUser{ID: 20002, Username: "guest"},
			Text:      "/clear_cache",
		},
	}, *handler); err != nil {
		t.Fatalf("非管理员 /clear_cache 处理失败: %v", err)
	}
	if lruCache.Stats().Size == 0 {
		t.Fatal("非管理员不应能清空运行缓存")
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 107,
		Message: &notify.TelegramMessage{
			MessageID: 14,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      "/clear_cache",
		},
	}, *handler); err != nil {
		t.Fatalf("管理员 /clear_cache 处理失败: %v", err)
	}
	if lruCache.Stats().Size != 0 || extraCleared != 1 {
		t.Fatalf("管理员清理缓存未生效: cacheSize=%d extraCleared=%d", lruCache.Stats().Size, extraCleared)
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 108,
		Message: &notify.TelegramMessage{
			MessageID: 15,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      "/cookiecloud",
		},
	}, *handler); err != nil {
		t.Fatalf("/cookiecloud 处理失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for ccTriggered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ccTriggered.Load() == 0 {
		t.Fatal("/cookiecloud 未成功触发定时任务")
	}

	// 8. 验证自然文字搜片 + 一键订阅按钮回调
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 109,
		Message: &notify.TelegramMessage{
			MessageID: 16,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      "沙丘2",
		},
	}, *handler); err != nil {
		t.Fatalf("自然文字搜片失败: %v", err)
	}
	searchMsg := lastCall("sendMessage")
	if searchMsg == nil || !strings.Contains(searchMsg.Payload["text"].(string), "沙丘2") {
		t.Fatalf("搜片回复未命中沙丘2: %+v", searchMsg)
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 110,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-add-dune",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 88, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "tg_add:m:693134:0",
		},
	}, *handler); err != nil {
		t.Fatalf("一键订阅回调失败: %v", err)
	}
	allSubs, _ := subRepo.ListAllSubscribes(ctx)
	foundDune := false
	for _, s := range allSubs {
		if s.TMDBID == 693134 {
			foundDune = true
			break
		}
	}
	if !foundDune {
		t.Fatal("点击 tg_add 按钮后未在数据库中找到新增的沙丘2订阅")
	}

	// 9. 验证整理失败内联重试按钮回调（非管理员被拦截，管理员精准重试并原地更新卡片）
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 111,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-retry-guest",
			From:    notify.TelegramUser{ID: 20002, Username: "guest"},
			Message: &notify.TelegramMessage{MessageID: 89, Chat: notify.TelegramChat{ID: 10001, Type: "group"}, Text: "整理失败：火场追凶 S01E10"},
			Data:    "tg_retry:4821",
		},
	}, *handler); err != nil {
		t.Fatalf("非管理员重试回调失败: %v", err)
	}
	if len(retriedIDs) != 0 {
		t.Fatalf("非管理员不应触发整理重试，实际=%v", retriedIDs)
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 112,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-retry-admin",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 89, Chat: notify.TelegramChat{ID: 10001, Type: "private"}, Text: "整理失败：火场追凶 S01E10"},
			Data:    "tg_retry:4821",
		},
	}, *handler); err != nil {
		t.Fatalf("管理员重试回调失败: %v", err)
	}
	if len(retriedIDs) != 1 || retriedIDs[0] != 4821 {
		t.Fatalf("管理员重试未精准命中历史 #4821，实际=%v", retriedIDs)
	}
	editCall := lastCall("editMessageText")
	if editCall == nil || !strings.Contains(editCall.Payload["text"].(string), "已重新入队整理 #4821") {
		t.Fatalf("重试后未原地更新 Telegram 卡片: %+v", editCall)
	}

	// 10. 验证未授权陌生人发命令被 fail-closed 拦截
	err = tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 113,
		Message: &notify.TelegramMessage{
			MessageID: 17,
			Chat:      notify.TelegramChat{ID: 99999, Type: "private"},
			From:      &notify.TelegramUser{ID: 99999, Username: "stranger"},
			Text:      "/subscribes",
		},
	}, *handler)
	if err != notify.ErrUnauthorizedTelegramSender {
		t.Fatalf("未授权陌生人应被拒绝，实际 err=%v", err)
	}
}

func TestTelegramBotIssue32RichMessageAndCommandScopedButtons(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tg_issue32_test.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	defer database.Close()
	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "北洋园",
		Domain:   "tjupt.org",
		URL:      "https://www.tjupt.org/",
		IsActive: true,
		Pri:      1,
	}); err != nil {
		t.Fatalf("写入站点失败: %v", err)
	}

	subRepo := chain.NewDBSubscribeRepository(database)
	for i := 1; i <= 6; i++ {
		if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:         fmt.Sprintf("测试番剧%d", i),
			Year:         "2026",
			Type:         domain.MediaTypeTV,
			TMDBID:       300000 + i,
			Season:       1,
			TotalEpisode: 12,
			LackEpisode:  2,
			State:        "R",
			Username:     "admin",
		}); err != nil {
			t.Fatalf("写入订阅失败: %v", err)
		}
	}

	dlMgr := downloader.NewMultiManager(nil)
	mockDL := &tgMockDownloader{
		name: "qB-Main",
		torrents: []downloader.TorrentItem{
			{Hash: "1111111111111111", Name: "Show.A.S01E01.2160p", Progress: 35.0, Size: 2 << 30, DownloadSpeed: 10 << 20, IsPaused: false},
			{Hash: "2222222222222222", Name: "Show.B.S01E02.2160p", Progress: 70.0, Size: 3 << 30, DownloadSpeed: 0, IsPaused: true},
		},
	}
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qB-Main", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, mockDL)

	type tgCall struct {
		Method  string
		Payload map[string]any
	}
	var (
		mu             sync.Mutex
		calls          []tgCall
		rejectRichEdit bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botrich-token/")
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		calls = append(calls, tgCall{Method: method, Payload: payload})
		failEdit := rejectRichEdit && method == "editMessageText" && payload["rich_message"] != nil
		mu.Unlock()
		if failEdit {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: unknown field rich_message"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":777}}`))
	}))
	defer srv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "tg-rich-bot",
		BotToken:           "rich-token",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         srv.URL,
		RichMessageEnabled: true,
		HTTPClient:         srv.Client(),
	})

	handler := NewTelegramBotHandler(TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		DB:             database,
		Cache:          cache.NewShardedLRU(64, 4),
		Downloader:     dlMgr,
		SubscribeRepo:  subRepo,
	})

	lastCall := func(method string) *tgCall {
		mu.Lock()
		defer mu.Unlock()
		for i := len(calls) - 1; i >= 0; i-- {
			if calls[i].Method == method {
				cp := calls[i]
				return &cp
			}
		}
		return nil
	}
	extractButtonCallbacks := func(payload map[string]any) []string {
		var out []string
		if rm, ok := payload["reply_markup"].(map[string]any); ok {
			if kb, ok := rm["inline_keyboard"].([]any); ok {
				for _, rowRaw := range kb {
					row, _ := rowRaw.([]any)
					for _, btnRaw := range row {
						btn, _ := btnRaw.(map[string]any)
						if cb, _ := btn["callback_data"].(string); cb != "" {
							out = append(out, cb)
						}
					}
				}
			}
		}
		if richObj, ok := payload["rich_message"].(map[string]any); ok {
			if h, ok := richObj["html"].(string); ok && h != "" {
				// 从 Rich HTML 原生 <tg-button type="callback" data="..."> 提取回调标识
				rest := h
				for {
					idx := strings.Index(rest, `data="`)
					if idx < 0 {
						break
					}
					rest = rest[idx+len(`data="`):]
					end := strings.IndexByte(rest, '"')
					if end < 0 {
						break
					}
					if cb := rest[:end]; cb != "" {
						out = append(out, cb)
					}
					rest = rest[end+1:]
				}
			}
		}
		return out
	}
	extractRichHTML := func(payload map[string]any) string {
		rm, _ := payload["rich_message"].(map[string]any)
		h, _ := rm["html"].(string)
		return h
	}

	sendCmd := func(uid int64, cmd string) {
		t.Helper()
		if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
			UpdateID: uid,
			Message: &notify.TelegramMessage{
				MessageID: uid,
				Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
				From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
				Text:      cmd,
			},
		}, *handler); err != nil {
			t.Fatalf("命令 %s 失败: %v", cmd, err)
		}
	}

	// 1. /version：走 sendRichMessage 表格卡片，仅保留「刷新」按钮（无订阅列表/正在下载）
	sendCmd(201, "/version")
	verCall := lastCall("sendRichMessage")
	if verCall == nil {
		t.Fatal("/version 应通过 sendRichMessage 发送 Rich 卡片")
	}
	verHTML := extractRichHTML(verCall.Payload)
	if !strings.Contains(verHTML, "<table bordered striped compact>") || !strings.Contains(verHTML, "<p><b>") || strings.Contains(verHTML, "<blockquote") || strings.Contains(verHTML, "<footer>") {
		t.Fatalf("/version Rich HTML 应采用 <table bordered striped compact> 且不含冗余 footer: %s", verHTML)
	}
	verBtns := extractButtonCallbacks(verCall.Payload)
	if strings.Join(verBtns, ",") != "tg_nav:ver" {
		t.Fatalf("/version 按钮应仅有 tg_nav:ver，实际=%v", verBtns)
	}

	// 2. /downloading（有活跃+暂停任务）：底部含 刷新 + 暂停全部 + 恢复全部，且不含 订阅列表
	sendCmd(202, "/downloading")
	dlCall := lastCall("sendRichMessage")
	if dlCall == nil || !strings.Contains(extractRichHTML(dlCall.Payload), "Show.A.S01E01") {
		t.Fatalf("/downloading 应发送包含任务的 Rich 卡片: %+v", dlCall)
	}
	dlBtns := extractButtonCallbacks(dlCall.Payload)
	joinedDL := strings.Join(dlBtns, ",")
	if strings.Contains(joinedDL, "tg_nav:sub") || !strings.Contains(joinedDL, "tg_dl:refresh") ||
		!strings.Contains(joinedDL, "tg_dl:pause_all") || !strings.Contains(joinedDL, "tg_dl:resume_all") {
		t.Fatalf("/downloading 按钮应含刷新/暂停全部/恢复全部且不含订阅列表，实际=%v", dlBtns)
	}

	// 2b. 点击「暂停全部」回调：批量暂停并走 editMessageText(rich_message) 原地刷新
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 203,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-pause-all",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 777, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "tg_dl:pause_all",
		},
	}, *handler); err != nil {
		t.Fatalf("tg_dl:pause_all 失败: %v", err)
	}
	if !mockDL.torrents[0].IsPaused || !mockDL.torrents[1].IsPaused {
		t.Fatalf("暂停全部后所有任务应处于 IsPaused=true: %+v", mockDL.torrents)
	}
	editRich := lastCall("editMessageText")
	if editRich == nil || editRich.Payload["rich_message"] == nil {
		t.Fatalf("启用 Rich 时回调刷新应优先通过 editMessageText(rich_message) 更新: %+v", editRich)
	}
	// 全暂停后按钮不应再出现「暂停全部」，应保留「刷新 + 恢复全部」
	afterPauseBtns := strings.Join(extractButtonCallbacks(editRich.Payload), ",")
	if strings.Contains(afterPauseBtns, "tg_dl:pause_all") || !strings.Contains(afterPauseBtns, "tg_dl:resume_all") {
		t.Fatalf("全暂停后按钮应切换为刷新+恢复全部，实际=%s", afterPauseBtns)
	}

	// 2c. 点击「恢复全部」回调并模拟旧网关拒绝 rich_message -> 自动降级传统 editMessageText(text)
	mu.Lock()
	rejectRichEdit = true
	mu.Unlock()
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 204,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-resume-all",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 777, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "tg_dl:resume_all",
		},
	}, *handler); err != nil {
		t.Fatalf("tg_dl:resume_all 降级编辑失败: %v", err)
	}
	if mockDL.torrents[0].IsPaused || mockDL.torrents[1].IsPaused {
		t.Fatalf("恢复全部后任务应全部运行中: %+v", mockDL.torrents)
	}
	fallbackEdit := lastCall("editMessageText")
	if fallbackEdit == nil || fallbackEdit.Payload["text"] == nil {
		t.Fatalf("网关不支持 rich_message 编辑时应自动降级为 text 编辑: %+v", fallbackEdit)
	}
	mu.Lock()
	rejectRichEdit = false
	mu.Unlock()

	// 2d. 无下载任务时：仅显示「刷新」按钮
	mockDL.torrents = nil
	sendCmd(205, "/downloading")
	emptyDLCall := lastCall("sendRichMessage")
	emptyDLBtns := extractButtonCallbacks(emptyDLCall.Payload)
	if strings.Join(emptyDLBtns, ",") != "tg_dl:refresh" {
		t.Fatalf("无下载任务时 /downloading 应仅显示刷新按钮，实际=%v", emptyDLBtns)
	}

	// 3. /subscribes（6条分2页）：无 <th> 灰表头、无大绿球、仅 2 行紧凑按钮（序号快选 + 翻页刷新）
	sendCmd(206, "/subscribes")
	subCall := lastCall("sendRichMessage")
	subHTML := extractRichHTML(subCall.Payload)
	if !strings.Contains(subHTML, "<table bordered striped compact>") || strings.Contains(subHTML, "<th") || strings.Contains(subHTML, "🟢") || strings.Contains(subHTML, "<footer>") || !strings.Contains(subHTML, "第 1/2 页") {
		t.Fatalf("/subscribes 应采用无 <th>/无 <footer> 的 <table bordered striped compact> 并在顶部显示页码: %s", subHTML)
	}
	subBtns := extractButtonCallbacks(subCall.Payload)
	joinedSub := strings.Join(subBtns, ",")
	if !strings.Contains(joinedSub, "tg_sub:detail:") || !strings.Contains(joinedSub, "tg_sub:page:1") || !strings.Contains(joinedSub, "tg_sub:page:2") {
		t.Fatalf("/subscribes 应为序号快选+分页按钮，实际=%v", subBtns)
	}
	// 点击序号快选进入单条详情管理卡，并验证暂停/恢复按钮原地刷新详情卡
	var firstDetailCB string
	for _, cb := range subBtns {
		if strings.HasPrefix(cb, "tg_sub:detail:") {
			firstDetailCB = cb
			break
		}
	}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 2061,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-sub-detail",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 777, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    firstDetailCB,
		},
	}, *handler); err != nil {
		t.Fatalf("tg_sub:detail 回调失败: %v", err)
	}
	detailEdit := lastCall("editMessageText")
	detailHTML := extractRichHTML(detailEdit.Payload)
	detailBtns := strings.Join(extractButtonCallbacks(detailEdit.Payload), ",")
	if !strings.Contains(detailBtns, "tg_sub:toggle:") || !strings.Contains(detailBtns, "tg_sub:search:") ||
		!strings.Contains(detailBtns, "tg_sub:del:") || !strings.Contains(detailBtns, "tg_sub:page:1") ||
		!strings.Contains(detailHTML, `style="danger"`) {
		t.Fatalf("订阅详情卡按钮与危险样式不完整: btns=%s html=%s", detailBtns, detailHTML)
	}

	// 4. /sites：仅保留「刷新」按钮
	sendCmd(207, "/sites")
	sitesCall := lastCall("sendRichMessage")
	sitesBtns := extractButtonCallbacks(sitesCall.Payload)
	if strings.Join(sitesBtns, ",") != "tg_nav:sites" {
		t.Fatalf("/sites 按钮应仅有 tg_nav:sites，实际=%v", sitesBtns)
	}

	// 5. /clear_cache：无需快捷按钮
	sendCmd(208, "/clear_cache")
	ccCall := lastCall("sendRichMessage")
	ccBtns := extractButtonCallbacks(ccCall.Payload)
	if len(ccBtns) != 0 {
		t.Fatalf("/clear_cache 不应携带底部快捷按钮，实际=%v", ccBtns)
	}
}
