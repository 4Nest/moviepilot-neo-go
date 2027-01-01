package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type issue643RecordedAdd struct {
	DLName string
	Opts   downloader.AddOptions
}

type issue643MockDownloader struct {
	mu         sync.Mutex
	name       string
	added      []issue643RecordedAdd
	torrents   []downloader.TorrentItem
	addHitCh   chan struct{}
	addBlockCh chan struct{}
}

func (d *issue643MockDownloader) Name() string { return d.name }
func (d *issue643MockDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *issue643MockDownloader) Ping(context.Context) (string, error) {
	return "mock-qb", nil
}
func (d *issue643MockDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]downloader.TorrentItem, len(d.torrents))
	copy(out, d.torrents)
	return out, nil
}
func (d *issue643MockDownloader) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	hitCh := d.addHitCh
	blockCh := d.addBlockCh
	d.mu.Unlock()
	if hitCh != nil {
		select {
		case hitCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		<-blockCh
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.added = append(d.added, issue643RecordedAdd{DLName: d.name, Opts: opts})
	return &downloader.AddResult{
		Hash: fmt.Sprintf("64300000000000000000000000000000000000%02d", len(d.added)),
		Name: opts.FileName,
	}, nil
}
func (d *issue643MockDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *issue643MockDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue643MockDownloader) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue643MockDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue643MockDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue643MockDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue643MockDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue643MockDownloader) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue643MockDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue643MockDownloader) Reannounce(context.Context, []string) error { return nil }
func (d *issue643MockDownloader) AddedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.added)
}
func (d *issue643MockDownloader) LastAdded() *issue643RecordedAdd {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.added) == 0 {
		return nil
	}
	cp := d.added[len(d.added)-1]
	return &cp
}

type issue643Harness struct {
	t           *testing.T
	ctx         context.Context
	db          *db.DB
	cfgMgr      *config.Manager
	subRepo     *chain.DBSubscribeRepository
	subChain    *chain.SubscribeChain
	searchChain *chain.SearchChain
	dlMgr       *downloader.MultiManager
	dlMain      *issue643MockDownloader
	dlSecond    *issue643MockDownloader
	apiServer   *Server
	tgCli       *notify.TelegramClient
	rt          *tgBotRuntime
	handler     *notify.TelegramInteractionHandler

	nowMu sync.Mutex
	now   time.Time

	callsMu        sync.Mutex
	calls          []tgMockCall
	fetchedTorURLs []string
	rssBlockCh     chan struct{}
	rssHitCh       chan struct{}
}

const issue643SecretPasskey = "PASSKEY_EXAMPLE_643_SECRET"

func newIssue643Harness(t *testing.T) *issue643Harness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "issue643.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	boot := &config.BootstrapConfig{
		ConfigDir:    tmpDir,
		DBType:       "sqlite",
		DBSQLitePath: dbPath,
		Superuser:    "admin",
	}
	cfgMgr := config.NewManager(boot, database)

	// 预置服务端下载目录配置（放在独立临时目录，避免命中 ConfigDir 受保护路径校验）
	downloadsRoot := t.TempDir()
	moviesDir := filepath.Join(downloadsRoot, "movies")
	tvDir := filepath.Join(downloadsRoot, "tv")
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "电影库",
			"download_path": moviesDir,
			"media_type":    string(domain.MediaTypeMovie),
			"monitor_type":  "downloader",
			"enabled":       true,
			"priority":      1,
		},
		map[string]any{
			"name":          "剧集库",
			"download_path": tvDir,
			"media_type":    string(domain.MediaTypeTV),
			"monitor_type":  "downloader",
			"enabled":       true,
			"priority":      2,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 配置失败: %v", err)
	}

	h := &issue643Harness{
		t:      t,
		ctx:    ctx,
		db:     database,
		cfgMgr: cfgMgr,
		now:    time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}

	// Mock 合成站点（RFC 2606 占位域名 tracker.example.test），提供 6 条种子（触发分页 + 整季包标识 + passkey 校验）
	validBencode := []byte("d8:announce27:http://tracker.example.test4:infod6:lengthi1048576e4:name12:sample.video12:piece lengthi16384e6:pieces20:01234567890123456789ee")
	var rssSrv *httptest.Server
	rssSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download.php") {
			h.callsMu.Lock()
			h.fetchedTorURLs = append(h.fetchedTorURLs, r.URL.String())
			h.callsMu.Unlock()
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validBencode)
			return
		}
		if h.rssHitCh != nil {
			select {
			case h.rssHitCh <- struct{}{}:
			default:
			}
		}
		if h.rssBlockCh != nil {
			<-h.rssBlockCh
		}
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		w.Header().Set("Content-Type", "application/xml")
		if strings.Contains(q, "庆余年") || strings.Contains(q, "joy") {
			_, _ = w.Write([]byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Synthetic Tracker</title>
<item><title>Joy.of.Life.S02.Complete.2160p.WEB-DL.H265-DEMO</title><enclosure url="%s/download.php?id=201&amp;passkey=%s" length="42949672960" type="application/x-bittorrent"/><description>庆余年 第二季 全季合集 4K</description></item>
<item><title>Joy.of.Life.S02E01.1080p.WEB-DL.H264-DEMO</title><enclosure url="%s/download.php?id=202&amp;passkey=%s" length="2147483648" type="application/x-bittorrent"/><description>庆余年 第二季 第1集</description></item>
</channel></rss>`, rssSrv.URL, issue643SecretPasskey, rssSrv.URL, issue643SecretPasskey)))
			return
		}
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Synthetic Tracker</title>`)
		for i := 1; i <= 6; i++ {
			sb.WriteString(fmt.Sprintf(
				`<item><title>Dune.Part.Two.2024.2160p.WEB-DL.H265-DEMO%d</title><enclosure url="%s/download.php?id=%d&amp;passkey=%s" length="%d" type="application/x-bittorrent"/><description>沙丘2 4K 资源 #%d</description></item>`,
				i, rssSrv.URL, 100+i, issue643SecretPasskey, int64(i)*10*1024*1024*1024, i,
			))
		}
		sb.WriteString(`</channel></rss>`)
		_, _ = w.Write([]byte(sb.String()))
	}))
	t.Cleanup(rssSrv.Close)

	sitesDir := filepath.Join(tmpDir, "sites")
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll sites 失败: %v", err)
	}
	overlayJSON := fmt.Sprintf(`{
		"overrides": {
			"tracker.example.test": {
				"id": "synth_tracker_643",
				"name": "ExampleTracker",
				"domain": "tracker.example.test",
				"url": %q,
				"rss_search_url": %q,
				"public": true
			}
		}
	}`, rssSrv.URL, rssSrv.URL+"/rss.xml?q={keyword}")
	if err := os.WriteFile(filepath.Join(sitesDir, "neo.sites.json"), []byte(overlayJSON), 0o600); err != nil {
		t.Fatalf("写入 neo.sites.json 失败: %v", err)
	}
	reg, err := indexer.NewBundleRegistry(tmpDir)
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "ExampleTracker",
		Domain:   "tracker.example.test",
		URL:      rssSrv.URL,
		RSS:      rssSrv.URL + "/rss.xml",
		Public:   1,
		IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertSite 失败: %v", err)
	}

	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, nil, nil, nil, siteRepo)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	spiders := indexer.NewSpiderRegistry(rssSrv.Client(), nil)
	searchEng := indexer.NewSearchEngine(spiders, nil)
	searchChain := chain.NewSearchChain(siteChain, searchEng, rec, nil)
	h.searchChain = searchChain

	// Mock TMDB（电影 沙丘2 + 剧集 庆余年 3 季含 S00 特别篇）
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.TrimSpace(r.URL.Query().Get("query"))
		switch {
		case strings.Contains(r.URL.Path, "/search/") && strings.Contains(q, "沙丘"):
			_, _ = w.Write([]byte(`{"results":[{"id":693134,"media_type":"movie","title":"沙丘2","original_title":"Dune: Part Two","release_date":"2024-02-27","vote_average":8.3}]}`))
		case strings.Contains(r.URL.Path, "/movie/693134"):
			_, _ = w.Write([]byte(`{"id":693134,"title":"沙丘2","original_title":"Dune: Part Two","release_date":"2024-02-27","vote_average":8.3,"overview":"沙漠史诗"}`))
		case strings.Contains(r.URL.Path, "/search/") && strings.Contains(q, "庆余年"):
			_, _ = w.Write([]byte(`{"results":[{"id":95559,"media_type":"tv","name":"庆余年","original_name":"Joy of Life","first_air_date":"2019-11-26","vote_average":8.2}]}`))
		case strings.Contains(r.URL.Path, "/tv/95559"):
			_, _ = w.Write([]byte(`{
				"id":95559,
				"name":"庆余年",
				"original_name":"Joy of Life",
				"first_air_date":"2019-11-26",
				"vote_average":8.2,
				"number_of_seasons":3,
				"seasons":[
					{"season_number":0,"episode_count":2,"name":"特别篇"},
					{"season_number":1,"episode_count":46,"name":"第一季"},
					{"season_number":2,"episode_count":36,"name":"第二季"},
					{"season_number":3,"episode_count":30,"name":"第三季"}
				]
			}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	t.Cleanup(tmdbSrv.Close)

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "issue643-test-key",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	metaGW := chain.NewMetadataAggregatorAdapter(metaAgg, tmdbCli)
	mediaChain := chain.NewMediaChain(nil, metaGW)

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
	})
	h.subRepo = subRepo
	h.subChain = subChain

	dlMain := &issue643MockDownloader{
		name: "MainQB",
		torrents: []downloader.TorrentItem{
			{Hash: "1111222233334444", Name: "Active.Task.2026.1080p", Progress: 50, Size: 2 << 30, DownloadSpeed: 5 << 20},
		},
	}
	dlSecond := &issue643MockDownloader{name: "BackupTR"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "MainQB", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, dlMain)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "BackupTR", Type: downloader.TypeTransmission, Enabled: true, Default: false}, dlSecond)
	h.dlMgr = dlMgr
	h.dlMain = dlMain
	h.dlSecond = dlSecond

	// 真实组装 api.Server，复用 SubmitTelegramDownload -> submitAddDownload 完整链路
	apiServer := NewServer(Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Recognizer:  rec,
		Downloader:  dlMgr,
		Metadata:    metaAgg,
		MediaChain:  mediaChain,
		SiteChain:   siteChain,
		SearchChain: searchChain,
	})
	h.apiServer = apiServer

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		h.callsMu.Lock()
		h.calls = append(h.calls, tgMockCall{Method: method, Payload: payload})
		h.callsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":643}}`))
	}))
	t.Cleanup(tgSrv.Close)

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "643000:TEST_TOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001", "10002", "20002"},
		AdminUserIDs:       []string{"10001", "10002"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})
	h.tgCli = tgCli

	rt := &tgBotRuntime{
		deps: TelegramBotDeps{
			ClientProvider: func() *notify.TelegramClient { return tgCli },
			DB:             database,
			Config:         cfgMgr,
			Downloader:     dlMgr,
			Metadata:       metaAgg,
			Recognizer:     rec,
			MediaChain:     mediaChain,
			SearchChain:    searchChain,
			SubscribeRepo:  subRepo,
			SubscribeChain: subChain,
			SiteChain:      siteChain,
			SubmitDownload: apiServer.SubmitTelegramDownload,
			Superuser:      "admin",
		},
		searchTimeout: 5 * time.Second,
		nowFn: func() time.Time {
			h.nowMu.Lock()
			defer h.nowMu.Unlock()
			return h.now
		},
	}
	h.rt = rt
	h.handler = &notify.TelegramInteractionHandler{
		OnIngestLink:      rt.handleIngestLink,
		OnDeleteConfirm:   rt.handleDeleteConfirm,
		OnRequestApproval: rt.handleRequestApproval,
		OnTextMessage:     rt.handleTextMessage,
		OnCallback:        rt.handleCallback,
	}
	return h
}

func (h *issue643Harness) advanceTime(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

func (h *issue643Harness) sendTextAs(updateID, userID int64, username, text string) {
	h.t.Helper()
	if err := h.tgCli.DispatchUpdate(h.ctx, notify.TelegramUpdate{
		UpdateID: updateID,
		Message: &notify.TelegramMessage{
			MessageID: updateID,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: userID, Username: username},
			Text:      text,
		},
	}, *h.handler); err != nil {
		h.t.Fatalf("发送文本 %q (uid=%d) 失败: %v", text, userID, err)
	}
}

func (h *issue643Harness) sendCallbackAs(updateID, userID int64, username, data string) {
	h.t.Helper()
	if err := h.tgCli.DispatchUpdate(h.ctx, notify.TelegramUpdate{
		UpdateID: updateID,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      fmt.Sprintf("cb-%d", updateID),
			From:    notify.TelegramUser{ID: userID, Username: username},
			Message: &notify.TelegramMessage{MessageID: 643, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    data,
		},
	}, *h.handler); err != nil {
		h.t.Fatalf("发送回调 %q (uid=%d) 失败: %v", data, userID, err)
	}
}

func (h *issue643Harness) lastCall(method string) *tgMockCall {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for i := len(h.calls) - 1; i >= 0; i-- {
		if h.calls[i].Method == method {
			cp := h.calls[i]
			return &cp
		}
	}
	return nil
}

func (h *issue643Harness) callCount(method string) int {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	cnt := 0
	for _, c := range h.calls {
		if c.Method == method {
			cnt++
		}
	}
	return cnt
}

func (h *issue643Harness) waitForEditContains(substr string, timeout time.Duration) *tgMockCall {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.callsMu.Lock()
		for i := len(h.calls) - 1; i >= 0; i-- {
			if h.calls[i].Method == "editMessageText" && strings.Contains(fmt.Sprint(h.calls[i].Payload["text"]), substr) {
				cp := h.calls[i]
				h.callsMu.Unlock()
				return &cp
			}
		}
		h.callsMu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	var seen []string
	h.callsMu.Lock()
	for _, c := range h.calls {
		if c.Method == "editMessageText" || c.Method == "answerCallbackQuery" || c.Method == "sendMessage" {
			seen = append(seen, fmt.Sprintf("%s:%v", c.Method, c.Payload["text"]))
		}
	}
	h.callsMu.Unlock()
	h.t.Fatalf("等待 editMessageText 包含 %q 超时；已记录调用=%q", substr, strings.Join(seen, " | "))
	return nil
}

func (h *issue643Harness) assertAllOutboundSafe() {
	h.t.Helper()
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for idx, c := range h.calls {
		raw, _ := json.Marshal(c.Payload)
		s := string(raw)
		if strings.Contains(s, issue643SecretPasskey) || strings.Contains(s, "download.php") {
			h.t.Fatalf("出站调用 #%d (%s) 泄露了 passkey 或 enclosure URL: %s", idx, c.Method, s)
		}
		for _, cb := range extractInlineCallbacks(c.Payload) {
			if len(cb) > 64 {
				h.t.Fatalf("出站调用 #%d (%s) callback_data 超过 64 字节 (%d): %q", idx, c.Method, len(cb), cb)
			}
			if strings.Contains(cb, issue643SecretPasskey) || strings.Contains(cb, "http") || strings.Contains(cb, "magnet:") {
				h.t.Fatalf("出站调用 #%d (%s) callback_data 包含敏感链接或 passkey: %q", idx, c.Method, cb)
			}
		}
	}
}

func TestIssue643_OneOffDownloadFlow_NoSubscribeAndPasskeySafe(t *testing.T) {
	h := newIssue643Harness(t)

	// 1. 发送「下载 沙丘2」→ 返回一次性下载候选卡片（不含订阅按钮）
	h.sendTextAs(1, 10001, "owner", "下载 沙丘2")
	msg := h.lastCall("sendMessage")
	if msg == nil {
		t.Fatal("未收到下载搜索卡片")
	}
	cbs := extractInlineCallbacks(msg.Payload)
	pickDL := findCallbackWithSuffix(cbs, ":m:0:d")
	if pickDL == "" {
		t.Fatalf("「下载 沙丘2」应返回下载选择按钮 :m:0:d，实际=%v", cbs)
	}
	if findCallbackWithSuffix(cbs, ":m:0:s") != "" {
		t.Fatalf("「下载 沙丘2」不应混入订阅按钮，实际=%v", cbs)
	}

	// 2. 点击媒体 → 快速返回占位卡片并后台异步调用 SearchChain.SearchStream，完成后原地编辑卡片
	h.sendCallbackAs(2, 10001, "owner", pickDL)
	torEdit := h.waitForEditContains("选择种子", 3*time.Second)
	torText := fmt.Sprint(torEdit.Payload["text"])
	if !strings.Contains(torText, "ExampleTracker") || !strings.Contains(torText, "1/2 页") {
		t.Fatalf("种子候选卡片应包含站点名与分页信息，实际 text=%s", torText)
	}

	// 3. 验证种子列表分页（翻到第 2 页再翻回第 1 页）
	torCBs := extractInlineCallbacks(torEdit.Payload)
	nextPageCB := findCallbackWithSuffix(torCBs, ":tp:2")
	if nextPageCB == "" {
		t.Fatalf("6 条种子应出现下一页按钮 :tp:2，实际=%v", torCBs)
	}
	h.sendCallbackAs(3, 10001, "owner", nextPageCB)
	page2Edit := h.lastCall("editMessageText")
	if page2Edit == nil || !strings.Contains(fmt.Sprint(page2Edit.Payload["text"]), "2/2 页") {
		t.Fatalf("翻页后应展示第 2/2 页，实际=%+v", page2Edit)
	}
	page2CBs := extractInlineCallbacks(page2Edit.Payload)
	pickTor6 := findCallbackWithSuffix(page2CBs, ":t:5")
	if pickTor6 == "" {
		t.Fatalf("第 2 页应包含第 6 条种子按钮 :t:5，实际=%v", page2CBs)
	}

	// 4. 选中第 6 条种子 → 展示下载器与服务端目录确认卡片
	h.sendCallbackAs(4, 10001, "owner", pickTor6)
	confirmEdit := h.lastCall("editMessageText")
	if confirmEdit == nil || !strings.Contains(fmt.Sprint(confirmEdit.Payload["text"]), "确认一次性下载") {
		t.Fatalf("选种后应进入下载确认卡片，实际=%+v", confirmEdit)
	}
	confirmCBs := extractInlineCallbacks(confirmEdit.Payload)
	// 切换至第 0 个下载器（BackupTR，因为按字母排序 BackupTR=0, MainQB=1）和第 0 个服务端目录（电影库）
	dl0CB := findCallbackWithSuffix(confirmCBs, ":dl:0")
	dir0CB := findCallbackWithSuffix(confirmCBs, ":dir:0")
	goCB := findCallbackWithSuffix(confirmCBs, ":go")
	if dl0CB == "" || dir0CB == "" || goCB == "" {
		t.Fatalf("下载确认卡片缺少下载器/目录/确认按钮: %v", confirmCBs)
	}
	h.sendCallbackAs(5, 10001, "owner", dl0CB)
	h.sendCallbackAs(6, 10001, "owner", dir0CB)
	h.sendCallbackAs(7, 10001, "owner", goCB)

	// 5. 验证结果回执包含「查看下载队列」按钮
	doneEdit := h.lastCall("editMessageText")
	if doneEdit == nil || !strings.Contains(fmt.Sprint(doneEdit.Payload["text"]), "已提交下载任务") {
		t.Fatalf("提交下载后应展示成功回执，lastAnswer=%+v, lastEdit=%+v", h.lastCall("answerCallbackQuery"), doneEdit)
	}
	doneCBs := extractInlineCallbacks(doneEdit.Payload)
	if findCallbackWithSuffix(doneCBs, "tg_nav:dl") == "" {
		t.Fatalf("下载回执应附带查看下载队列按钮 tg_nav:dl，实际=%v", doneCBs)
	}

	// 6. 验证确实走通真实下载提交链路：BackupTR 收到 .torrent，服务端预拉取使用了带 passkey 的 enclosure，
	//    downloadhistory 落库且 Channel == "Telegram"，且零 SubscribeRecord 创建
	if h.dlSecond.AddedCount() != 1 {
		t.Fatalf("期望 BackupTR 收到 1 次 AddTorrent，实际=%d (MainQB=%d)", h.dlSecond.AddedCount(), h.dlMain.AddedCount())
	}
	recAdd := h.dlSecond.LastAdded()
	if len(recAdd.Opts.TorrentBytes) == 0 {
		t.Fatalf("期望服务端预拉 .torrent 字节并推送下载器，实际 TorrentBytes 为空: %+v", recAdd.Opts)
	}
	if !strings.HasSuffix(recAdd.Opts.SavePath, "movies") {
		t.Fatalf("期望保存目录为服务端配置的电影库路径，实际=%q", recAdd.Opts.SavePath)
	}
	h.callsMu.Lock()
	fetched := append([]string(nil), h.fetchedTorURLs...)
	h.callsMu.Unlock()
	if len(fetched) == 0 || !strings.Contains(fetched[0], issue643SecretPasskey) {
		t.Fatalf("服务端预拉种子链接应取自会话缓存（含原始 passkey），实际=%v", fetched)
	}

	hist, err := h.db.ListDownloadHistory(h.ctx, 1, 10)
	if err != nil || len(hist) != 1 || hist[0].Channel != "Telegram" || hist[0].Downloader != "BackupTR" {
		t.Fatalf("期望写入 1 条 Channel=Telegram 的下载历史，实际 err=%v hist=%+v", err, hist)
	}
	subs, err := h.subRepo.ListAllSubscribes(h.ctx)
	if err != nil || len(subs) != 0 {
		t.Fatalf("一次性下载严禁创建任何 SubscribeRecord，实际 err=%v subs=%+v", err, subs)
	}

	// 7. 校验全部出站 callback_data ≤ 64 字节且绝无 passkey / enclosure 泄露
	h.assertAllOutboundSafe()
}

func TestIssue643_TVSeasonSelection_ExplicitSeasonAndAllSeasons(t *testing.T) {
	h := newIssue643Harness(t)

	// 1. TV 未写季号：「订阅 庆余年」→ 选媒体后进入选季键盘（S01/S02/S03 + 单独 S00 特别篇 + 全部季）
	h.sendTextAs(10, 10001, "owner", "订阅 庆余年")
	msg := h.lastCall("sendMessage")
	pickSub := findCallbackWithSuffix(extractInlineCallbacks(msg.Payload), ":m:0:s")
	if pickSub == "" {
		t.Fatalf("「订阅 庆余年」应返回媒体订阅按钮，实际=%v", extractInlineCallbacks(msg.Payload))
	}
	h.sendCallbackAs(11, 10001, "owner", pickSub)

	seasonEdit := h.lastCall("editMessageText")
	if seasonEdit == nil || !strings.Contains(fmt.Sprint(seasonEdit.Payload["text"]), "选择季数") {
		t.Fatalf("TV 未写季号点击后应进入选季键盘，实际=%+v", seasonEdit)
	}
	seasonCBs := extractInlineCallbacks(seasonEdit.Payload)
	s01CB := findCallbackWithSuffix(seasonCBs, ":s:1")
	s02CB := findCallbackWithSuffix(seasonCBs, ":s:2")
	s03CB := findCallbackWithSuffix(seasonCBs, ":s:3")
	s00CB := findCallbackWithSuffix(seasonCBs, ":s:0")
	allCB := findCallbackWithSuffix(seasonCBs, ":sa")
	if s01CB == "" || s02CB == "" || s03CB == "" || s00CB == "" || allCB == "" {
		t.Fatalf("选季键盘应包含 S01/S02/S03/S00/全部季按钮，实际=%v", seasonCBs)
	}
	// 确认 S00 特别篇单独一行展示，不与正片季混在同一行
	rm, _ := seasonEdit.Payload["reply_markup"].(map[string]any)
	kb, _ := rm["inline_keyboard"].([]any)
	for _, rowRaw := range kb {
		row, _ := rowRaw.([]any)
		hasS00 := false
		hasRegular := false
		for _, btnRaw := range row {
			btn, _ := btnRaw.(map[string]any)
			cb, _ := btn["callback_data"].(string)
			if strings.HasSuffix(cb, ":s:0") {
				hasS00 = true
			} else if strings.Contains(cb, ":s:") {
				hasRegular = true
			}
		}
		if hasS00 && hasRegular {
			t.Fatalf("S00 特别篇不得与正片季混在同一行: %+v", row)
		}
	}

	// 2. 点击 S02 → 落库 Season=2（绝不静默订 S01）
	h.sendCallbackAs(12, 10001, "owner", s02CB)
	subs, _ := h.subRepo.ListAllSubscribes(h.ctx)
	if len(subs) != 1 || subs[0].TMDBID != 95559 || subs[0].Season != 2 {
		t.Fatalf("点击 S02 应仅创建 Season=2 订阅，实际=%+v", subs)
	}

	// 3. 点击「更换季」重新进入选季键盘，再点「全部季」→ 逐季创建 S01/S03，跳过已存在的 S02，且不创建 Season=0
	afterS02 := h.lastCall("editMessageText")
	changeSeasonCB := findCallbackWithSuffix(extractInlineCallbacks(afterS02.Payload), ":cs")
	if changeSeasonCB == "" {
		t.Fatalf("剧集订阅成功后应保留更换季入口 :cs，实际=%v", extractInlineCallbacks(afterS02.Payload))
	}
	h.sendCallbackAs(13, 10001, "owner", changeSeasonCB)
	reSeasonEdit := h.lastCall("editMessageText")
	reAllCB := findCallbackWithSuffix(extractInlineCallbacks(reSeasonEdit.Payload), ":sa")
	if reAllCB == "" {
		t.Fatalf("更换季后选季键盘应含全部季按钮 :sa")
	}
	h.sendCallbackAs(14, 10001, "owner", reAllCB)
	allDoneEdit := h.lastCall("editMessageText")
	allDoneText := fmt.Sprint(allDoneEdit.Payload["text"])
	if !strings.Contains(allDoneText, "新增 2 条 / 已存在跳过 1 条 / 失败 0 条") {
		t.Fatalf("全部季汇总回执不符合预期，实际=%s", allDoneText)
	}
	subs, _ = h.subRepo.ListAllSubscribes(h.ctx)
	if len(subs) != 3 {
		t.Fatalf("全部季订阅应为 S01/S02/S03 共 3 条独立单季记录，实际=%d (%+v)", len(subs), subs)
	}
	gotSeasons := map[int]bool{}
	for _, s := range subs {
		if s.Season == 0 {
			t.Fatalf("全部季严禁使用 Season=0 表达全季: %+v", s)
		}
		gotSeasons[s.Season] = true
	}
	if !gotSeasons[1] || !gotSeasons[2] || !gotSeasons[3] {
		t.Fatalf("期望分别存在 S01/S02/S03 订阅，实际=%v", gotSeasons)
	}

	// 3.5 验证单独选择 S00 特别篇能显式落库 Season=0（不被静默改为 S01）
	h.sendTextAs(141, 10001, "owner", "订阅 庆余年")
	pickSubS00 := findCallbackWithSuffix(extractInlineCallbacks(h.lastCall("sendMessage").Payload), ":m:0:s")
	h.sendCallbackAs(142, 10001, "owner", pickSubS00)
	s00Btn := findCallbackWithSuffix(extractInlineCallbacks(h.lastCall("editMessageText").Payload), ":s:0")
	if s00Btn == "" {
		t.Fatal("选季键盘应提供 S00 特别篇按钮 :s:0")
	}
	h.sendCallbackAs(143, 10001, "owner", s00Btn)
	subsAfterS00, _ := h.subRepo.ListAllSubscribes(h.ctx)
	foundS00 := false
	for _, s := range subsAfterS00 {
		if s.TMDBID == 95559 && s.Season == 0 {
			foundS00 = true
			break
		}
	}
	if !foundS00 {
		t.Fatalf("显式点击 S00 特别篇后应落库 Season=0 订阅，实际=%+v", subsAfterS00)
	}

	// 4. 显式指定季号一次性下载：「下载 庆余年 S02」→ 点媒体直达 S02 搜种（不强制多点选季），且种子卡片含 [整季] 与 [更换季]
	h.sendTextAs(15, 10001, "owner", "下载 庆余年 S02")
	dlTVMsg := h.lastCall("sendMessage")
	dlTVCB := findCallbackWithSuffix(extractInlineCallbacks(dlTVMsg.Payload), ":m:0:d")
	if dlTVCB == "" {
		t.Fatalf("「下载 庆余年 S02」应返回下载媒体按钮 :m:0:d")
	}
	h.sendCallbackAs(16, 10001, "owner", dlTVCB)
	tvTorEdit := h.waitForEditContains("Joy.of.Life.S02", 3*time.Second)
	tvTorText := fmt.Sprint(tvTorEdit.Payload["text"])
	if !strings.Contains(tvTorText, "[整季]") {
		t.Fatalf("整季包种子应明确标注 [整季]，实际 text=%s", tvTorText)
	}
	if findCallbackWithSuffix(extractInlineCallbacks(tvTorEdit.Payload), ":cs") == "" {
		t.Fatalf("显式指定季号进入搜种后应保留更换季入口 :cs，实际=%v", extractInlineCallbacks(tvTorEdit.Payload))
	}

	h.assertAllOutboundSafe()
}

func TestIssue643_SlashCommandsAndNeutralSearchCard(t *testing.T) {
	h := newIssue643Harness(t)

	if _, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:     "已有演示剧",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		TMDBID:   643999,
		Season:   1,
		State:    "R",
		Username: "admin",
	}); err != nil {
		t.Fatalf("预置订阅失败: %v", err)
	}

	// 1. /subscribe 无参 → 兼容现状返回订阅列表
	h.sendTextAs(20, 10001, "owner", "/subscribe")
	if msg := h.lastCall("sendMessage"); msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "已有演示剧") {
		t.Fatalf("/subscribe 无参应返回订阅列表，实际=%+v", msg)
	}

	// 2. /subscribes 演示 → 筛选已有订阅列表
	h.sendTextAs(21, 10001, "owner", "/subscribes 演示")
	if msg := h.lastCall("sendMessage"); msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "已有演示剧") {
		t.Fatalf("/subscribes 关键词应筛选已有订阅列表，实际=%+v", msg)
	}

	// 3. /subscribe 沙丘2 → 进入新增订阅交互（不返回订阅列表）
	h.sendTextAs(22, 10001, "owner", "/subscribe 沙丘2")
	subSearchMsg := h.lastCall("sendMessage")
	if subSearchMsg == nil || findCallbackWithSuffix(extractInlineCallbacks(subSearchMsg.Payload), ":m:0:s") == "" {
		t.Fatalf("/subscribe 沙丘2 应进入新增订阅交互，实际=%+v", subSearchMsg)
	}

	// 4. /download 无参、/dl 无参、/downloading → 返回下载队列
	for i, cmd := range []string{"/download", "/dl", "/downloading"} {
		h.sendTextAs(int64(23+i), 10001, "owner", cmd)
		dlMsg := h.lastCall("sendMessage")
		if dlMsg == nil || !strings.Contains(fmt.Sprint(dlMsg.Payload["text"]), "Active.Task.2026") {
			t.Fatalf("%s 应返回下载队列，实际=%+v", cmd, dlMsg)
		}
	}

	// 5. /download 沙丘2 与 /dl 沙丘2 → 进入一次性下载交互
	for i, cmd := range []string{"/download 沙丘2", "/dl 沙丘2"} {
		h.sendTextAs(int64(26+i), 10001, "owner", cmd)
		dlSearchMsg := h.lastCall("sendMessage")
		if dlSearchMsg == nil || findCallbackWithSuffix(extractInlineCallbacks(dlSearchMsg.Payload), ":m:0:d") == "" {
			t.Fatalf("%s 应进入一次性下载交互，实际=%+v", cmd, dlSearchMsg)
		}
	}

	// 6. 「搜索 沙丘2」与裸片名「沙丘2」→ 中性搜索卡片，同时提供 [订阅] 与 [下载] 双入口
	for i, txt := range []string{"搜索 沙丘2", "沙丘2"} {
		h.sendTextAs(int64(28+i), 10001, "owner", txt)
		neutralMsg := h.lastCall("sendMessage")
		cbs := extractInlineCallbacks(neutralMsg.Payload)
		if findCallbackWithSuffix(cbs, ":m:0:s") == "" || findCallbackWithSuffix(cbs, ":m:0:d") == "" {
			t.Fatalf("%q 应返回含 [订阅] 与 [下载] 双入口的中性卡片，实际=%v", txt, cbs)
		}
	}

	// 7. 验证 DefaultTelegramCommands 与 /help 均写清区别
	cmds := DefaultTelegramCommands()
	cmdSet := map[string]string{}
	for _, c := range cmds {
		cmdSet[c.Command] = c.Description
	}
	if cmdSet["subscribe"] == "" || cmdSet["download"] == "" || cmdSet["subscribes"] == "" || cmdSet["downloading"] == "" {
		t.Fatalf("DefaultTelegramCommands 应包含 subscribes/subscribe/downloading/download，实际=%+v", cmdSet)
	}
	h.sendTextAs(30, 10001, "owner", "/help")
	helpText := fmt.Sprint(h.lastCall("sendMessage").Payload["text"])
	for _, kw := range []string{"/subscribe", "/download", "一次性下载", "退出"} {
		if !strings.Contains(helpText, kw) {
			t.Fatalf("/help 应包含 %q，实际=%s", kw, helpText)
		}
	}
}

func TestIssue643_SecurityGuardsExpiryVersionCancelAndConcurrency(t *testing.T) {
	h := newIssue643Harness(t)

	// 1. 非管理员（20002）文本入口发「下载 沙丘2」/「/download 沙丘2」/「订阅 沙丘2」被拒绝
	for i, txt := range []string{"下载 沙丘2", "/download 沙丘2", "订阅 沙丘2", "/subscribe 沙丘2"} {
		h.sendTextAs(int64(40+i), 20002, "guest", txt)
		msg := h.lastCall("sendMessage")
		if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "权限不足") {
			t.Fatalf("非管理员发送 %q 应被拒绝，实际=%+v", txt, msg)
		}
	}

	// 2. 管理员 10001 发起中性搜索「沙丘2」
	h.sendTextAs(45, 10001, "owner", "沙丘2")
	card1 := h.lastCall("sendMessage")
	card1CBs := extractInlineCallbacks(card1.Payload)
	card1SubCB := findCallbackWithSuffix(card1CBs, ":m:0:s")
	card1DLCB := findCallbackWithSuffix(card1CBs, ":m:0:d")
	if card1SubCB == "" || card1DLCB == "" {
		t.Fatalf("卡片 1 缺少订阅/下载按钮: %v", card1CBs)
	}

	// 2a. 非管理员（20002）点击按钮被拒绝
	h.sendCallbackAs(46, 20002, "guest", card1DLCB)
	ans := h.lastCall("answerCallbackQuery")
	if ans == nil || ans.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(ans.Payload["text"]), "仅管理员") {
		t.Fatalf("非管理员点击下载按钮应被拒绝，实际=%+v", ans)
	}

	// 2b. 另一名管理员（10002）非会话发起人代点被拒绝
	h.sendCallbackAs(47, 10002, "other_admin", card1SubCB)
	ans = h.lastCall("answerCallbackQuery")
	if ans == nil || ans.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(ans.Payload["text"]), "发起人") {
		t.Fatalf("非会话发起人代点应被拒绝，实际=%+v", ans)
	}

	// 3. 同一用户（10001）发起新搜索后，旧卡片按钮因版本过期被拒绝
	h.sendTextAs(48, 10001, "owner", "下载 沙丘2")
	card2 := h.lastCall("sendMessage")
	card2DLCB := findCallbackWithSuffix(extractInlineCallbacks(card2.Payload), ":m:0:d")
	h.sendCallbackAs(49, 10001, "owner", card1SubCB)
	ans = h.lastCall("answerCallbackQuery")
	if ans == nil || ans.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(ans.Payload["text"]), "过期") {
		t.Fatalf("旧卡片按钮在发起新搜索后应被版本校验拒绝，实际=%+v", ans)
	}

	// 4. 伪造/越界下载器索引与目录索引被拒绝
	tok2 := strings.Split(card2DLCB, ":")[1]
	h.sendCallbackAs(50, 10001, "owner", card2DLCB)
	_ = h.waitForEditContains("选择种子", 3*time.Second)
	h.sendCallbackAs(51, 10001, "owner", fmt.Sprintf("tg_act:%s:t:0", tok2))
	for i, badCB := range []string{
		fmt.Sprintf("tg_act:%s:dl:99", tok2),
		fmt.Sprintf("tg_act:%s:dl:-2", tok2),
		fmt.Sprintf("tg_act:%s:dir:99", tok2),
		fmt.Sprintf("tg_act:%s:dir:/etc/passwd", tok2),
		fmt.Sprintf("tg_act:%s:t:99", tok2),
	} {
		h.sendCallbackAs(int64(52+i), 10001, "owner", badCB)
		badAns := h.lastCall("answerCallbackQuery")
		if badAns == nil || badAns.Payload["show_alert"] != true {
			t.Fatalf("伪造/越界回调 %q 应返回 show_alert=true 拒绝，实际=%+v", badCB, badAns)
		}
	}

	// 5. 发送「退出」主动清理会话，原卡片确认按钮全部失效
	h.sendTextAs(60, 10001, "owner", "退出")
	exitMsg := h.lastCall("sendMessage")
	if exitMsg == nil || !strings.Contains(fmt.Sprint(exitMsg.Payload["text"]), "已取消并清理") {
		t.Fatalf("发送「退出」应确认已清理会话，实际=%+v", exitMsg)
	}
	h.sendCallbackAs(61, 10001, "owner", fmt.Sprintf("tg_act:%s:go", tok2))
	afterExitAns := h.lastCall("answerCallbackQuery")
	if afterExitAns == nil || afterExitAns.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(afterExitAns.Payload["text"]), "过期") {
		t.Fatalf("退出会话后旧确认按钮应被拒绝，实际=%+v", afterExitAns)
	}

	// 6. 会话 TTL 过期后点击按钮被拒绝
	h.sendTextAs(62, 10001, "owner", "订阅 沙丘2")
	expCard := h.lastCall("sendMessage")
	expCB := findCallbackWithSuffix(extractInlineCallbacks(expCard.Payload), ":m:0:s")
	h.advanceTime(tgInteractSessionTTL + time.Minute)
	h.sendCallbackAs(63, 10001, "owner", expCB)
	expAns := h.lastCall("answerCallbackQuery")
	if expAns == nil || expAns.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(expAns.Payload["text"]), "过期") {
		t.Fatalf("超时会话点击按钮应被拒绝，实际=%+v", expAns)
	}

	// 7. 单用户并发搜种上限保护：使用未命中搜索缓存的剧集触发阻塞，期间第二次搜种立即拒绝；放行后第一个正常完成
	h.rssBlockCh = make(chan struct{})
	h.rssHitCh = make(chan struct{}, 2)
	h.sendTextAs(70, 10001, "owner", "下载 庆余年 S02")
	cA := findCallbackWithSuffix(extractInlineCallbacks(h.lastCall("sendMessage").Payload), ":m:0:d")
	h.sendCallbackAs(71, 10001, "owner", cA)
	select {
	case <-h.rssHitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("第一次异步搜种未命中 mock 站点")
	}
	// 连点再次触发搜种应被单用户并发上限（1）拦截
	h.sendCallbackAs(72, 10001, "owner", cA)
	concAns := h.lastCall("answerCallbackQuery")
	if concAns == nil || concAns.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(concAns.Payload["text"]), "正在进行") {
		t.Fatalf("并发搜种超限应被拦截并返回提示，实际=%+v", concAns)
	}
	close(h.rssBlockCh)
	_ = h.waitForEditContains("Joy.of.Life.S02", 3*time.Second)

	// 确认整个安全测试过程中零误建订阅、零误提交下载
	if subs, _ := h.subRepo.ListAllSubscribes(h.ctx); len(subs) != 0 {
		t.Fatalf("安全拒绝用例不应产生任何订阅，实际=%+v", subs)
	}
	if h.dlMain.AddedCount() != 0 || h.dlSecond.AddedCount() != 0 {
		t.Fatalf("安全拒绝用例不应提交任何下载，实际 main=%d second=%d", h.dlMain.AddedCount(), h.dlSecond.AddedCount())
	}
	h.assertAllOutboundSafe()
}

func TestIssue643_ConcurrentDoubleSubmitGuardedBySubmittingFlag(t *testing.T) {
	h := newIssue643Harness(t)

	// 1. 走到确认一次性下载卡片
	h.sendTextAs(80, 10001, "owner", "下载 沙丘2")
	pickDL := findCallbackWithSuffix(extractInlineCallbacks(h.lastCall("sendMessage").Payload), ":m:0:d")
	if pickDL == "" {
		t.Fatal("未找到下载媒体按钮 :m:0:d")
	}
	tok := strings.Split(pickDL, ":")[1]
	h.sendCallbackAs(81, 10001, "owner", pickDL)
	_ = h.waitForEditContains("选择种子", 3*time.Second)
	h.sendCallbackAs(82, 10001, "owner", fmt.Sprintf("tg_act:%s:t:0", tok))
	confirmEdit := h.lastCall("editMessageText")
	if confirmEdit == nil || !strings.Contains(fmt.Sprint(confirmEdit.Payload["text"]), "确认一次性下载") {
		t.Fatalf("应进入确认下载卡片，实际=%+v", confirmEdit)
	}

	// 2. 在默认下载器 MainQB 上安装阻塞钩子，模拟首次确认下载仍在执行 AddTorrent 期间用户连点第二次
	hitCh := make(chan struct{}, 2)
	blockCh := make(chan struct{})
	h.dlMain.mu.Lock()
	h.dlMain.addHitCh = hitCh
	h.dlMain.addBlockCh = blockCh
	h.dlMain.mu.Unlock()

	goCB := fmt.Sprintf("tg_act:%s:go", tok)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		h.sendCallbackAs(83, 10001, "owner", goCB)
	}()

	select {
	case <-hitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("首次确认下载未进入 AddTorrent")
	}

	// 并发连点第二次确认下载：应被 submitting 护栏立即拦截并返回 show_alert=true
	h.sendCallbackAs(84, 10001, "owner", goCB)
	dupAns := h.lastCall("answerCallbackQuery")
	if dupAns == nil || dupAns.Payload["show_alert"] != true || !strings.Contains(fmt.Sprint(dupAns.Payload["text"]), "正在提交中") {
		t.Fatalf("并发连点确认下载应被 submitting 护栏拦截，实际=%+v", dupAns)
	}

	// 放行首次 AddTorrent 并等待完成
	close(blockCh)
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("首次确认下载完成超时")
	}

	// 3. 断言仅提交了 1 次 AddTorrent、写入 1 条下载历史、未创建任何订阅
	if h.dlMain.AddedCount() != 1 || h.dlSecond.AddedCount() != 0 {
		t.Fatalf("并发连点确认下载应仅提交 1 次 AddTorrent，实际 main=%d second=%d", h.dlMain.AddedCount(), h.dlSecond.AddedCount())
	}
	hist, err := h.db.ListDownloadHistory(h.ctx, 1, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("期望仅落库 1 条下载历史，实际 err=%v count=%d", err, len(hist))
	}
	if subs, _ := h.subRepo.ListAllSubscribes(h.ctx); len(subs) != 0 {
		t.Fatalf("一次性下载不应创建订阅，实际=%+v", subs)
	}
	h.assertAllOutboundSafe()
}
