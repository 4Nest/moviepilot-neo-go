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
	"sync/atomic"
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

func TestIssue645_ParseTelegramMediaLinkOrID(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantKind    parsedMediaRefKind
		wantSource  string
		wantTMDB    int
		wantIMDB    string
		wantDouban  string
		wantBangumi int
		wantAniList int
		wantType    domain.MediaType
		wantSeason  int
		wantEpisode int
	}{
		{
			name:       "TMDB 电影标准链接",
			input:      "https://www.themoviedb.org/movie/693134",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   693134,
			wantType:   domain.MediaTypeMovie,
		},
		{
			name:       "TMDB 电影带 slug 与 query 和 fragment",
			input:      "http://themoviedb.org/movie/693134-dune-part-two/?language=zh-CN#cast",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   693134,
			wantType:   domain.MediaTypeMovie,
		},
		{
			name:       "TMDB 剧集无季号",
			input:      "https://themoviedb.org/tv/95559?language=zh-CN",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   95559,
			wantType:   domain.MediaTypeTV,
		},
		{
			name:       "TMDB 剧集带季号",
			input:      "https://www.themoviedb.org/tv/95559/season/2",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   95559,
			wantType:   domain.MediaTypeTV,
			wantSeason: 2,
		},
		{
			name:        "TMDB 剧集带 slug 季号与集号",
			input:       "https://www.themoviedb.org/tv/95559-joy-of-life/season/2/episode/3?language=zh-CN",
			wantKind:    mediaRefSupported,
			wantSource:  metadata.SourceTMDB,
			wantTMDB:    95559,
			wantType:    domain.MediaTypeTV,
			wantSeason:  2,
			wantEpisode: 3,
		},
		{
			name:       "IMDb 标准链接",
			input:      "https://www.imdb.com/title/tt0133093/",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceIMDB,
			wantIMDB:   "tt0133093",
		},
		{
			name:       "IMDb 移动端带 query 与子路径",
			input:      "https://m.imdb.com/title/tt0133093/episodes/?ref_=fn_al_tt_1",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceIMDB,
			wantIMDB:   "tt0133093",
		},
		{
			name:       "豆瓣电影链接",
			input:      "https://movie.douban.com/subject/1292052/",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceDouban,
			wantDouban: "1292052",
		},
		{
			name:       "豆瓣移动端链接",
			input:      "https://m.douban.com/movie/subject/1292052/?from=showing",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceDouban,
			wantDouban: "1292052",
		},
		{
			name:       "文本 ID tmdb",
			input:      "tmdb:693134",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   693134,
		},
		{
			name:       "文本 ID themoviedb",
			input:      "themoviedb:95559",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceTMDB,
			wantTMDB:   95559,
		},
		{
			name:       "文本 ID douban",
			input:      "douban:1292052",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceDouban,
			wantDouban: "1292052",
		},
		{
			name:        "文本 ID bangumi",
			input:       "bangumi:12345",
			wantKind:    mediaRefSupported,
			wantSource:  metadata.SourceBangumi,
			wantBangumi: 12345,
		},
		{
			name:        "文本 ID anilist",
			input:       "anilist:67890",
			wantKind:    mediaRefSupported,
			wantSource:  metadata.SourceAniList,
			wantAniList: 67890,
		},
		{
			name:       "文本 ID IMDb",
			input:      "tt0133093",
			wantKind:   mediaRefSupported,
			wantSource: metadata.SourceIMDB,
			wantIMDB:   "tt0133093",
		},
		{
			name:     "安全拒绝 伪装域名带协议",
			input:    "https://themoviedb.org.evil.example/movie/1",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 伪装域名不带协议",
			input:    "themoviedb.org.evil.example/movie/1",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 伪装后缀域名",
			input:    "https://evilthemoviedb.org/movie/693134",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 userinfo 混淆",
			input:    "https://www.themoviedb.org@evil.example/movie/693134",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 javascript scheme",
			input:    "javascript:alert(1)",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 file scheme",
			input:    "file:///etc/passwd",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 ftp scheme",
			input:    "ftp://www.themoviedb.org/movie/693134",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝普通网页 URL",
			input:    "https://example.com/news/123",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝 TMDB 非影视路径",
			input:    "https://www.themoviedb.org/person/12345",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "安全拒绝豆瓣图书子域",
			input:    "https://book.douban.com/subject/1292052/",
			wantKind: mediaRefUnsupportedURL,
		},
		{
			name:     "普通中文片名不误伤",
			input:    "庆余年 第2季",
			wantKind: mediaRefNone,
		},
		{
			name:     "含斜杠英文片名不误伤",
			input:    "Face/Off",
			wantKind: mediaRefNone,
		},
		{
			name:     "含冒号英文片名不误伤",
			input:    "Spider-Man: No Way Home",
			wantKind: mediaRefNone,
		},
		{
			name:     "含点号英文片名不误伤",
			input:    "Mr. Robot",
			wantKind: mediaRefNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTelegramMediaLinkOrID(tc.input)
			if got.Kind != tc.wantKind {
				t.Fatalf("input=%q: Kind=%q, want %q (got=%+v)", tc.input, got.Kind, tc.wantKind, got)
			}
			if tc.wantKind != mediaRefSupported {
				return
			}
			if got.Source != tc.wantSource ||
				got.Query.TMDBID != tc.wantTMDB ||
				got.Query.IMDBID != tc.wantIMDB ||
				got.Query.DoubanID != tc.wantDouban ||
				got.Query.BangumiID != tc.wantBangumi ||
				got.Query.AniListID != tc.wantAniList ||
				got.Query.MediaType != tc.wantType ||
				got.HintSeason != tc.wantSeason ||
				got.HintEpisode != tc.wantEpisode {
				t.Fatalf("input=%q: 解析结果不符\ngot =%+v\nwant=source:%s tmdb:%d imdb:%s douban:%s bgm:%d ani:%d type:%s s:%d e:%d",
					tc.input, got,
					tc.wantSource, tc.wantTMDB, tc.wantIMDB, tc.wantDouban, tc.wantBangumi, tc.wantAniList, tc.wantType, tc.wantSeason, tc.wantEpisode)
			}
		})
	}
}

type issue645Harness struct {
	t           *testing.T
	ctx         context.Context
	db          *db.DB
	subRepo     *chain.DBSubscribeRepository
	tgCli       *notify.TelegramClient
	rt          *tgBotRuntime
	handler     *notify.TelegramInteractionHandler
	dlMain      *issue643MockDownloader
	callsMu     sync.Mutex
	calls       []tgMockCall
	tmdbMu      sync.Mutex
	tmdbPaths   []string
	doubanMu    sync.Mutex
	doubanPaths []string
}

func newIssue645Harness(t *testing.T) *issue645Harness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "issue645.db")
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

	h := &issue645Harness{
		t:   t,
		ctx: ctx,
		db:  database,
	}

	// Mock 合成站点（提供 S02E03 与 S02 整季包，验证 /season/2/episode/3 下载搜种）
	validBencode := []byte("d8:announce27:http://tracker.example.test4:infod6:lengthi1048576e4:name12:sample.video12:piece lengthi16384e6:pieces20:01234567890123456789ee")
	var rssSrv *httptest.Server
	rssSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download.php") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validBencode)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>ExampleTracker</title>
<item><title>Joy.of.Life.S02E03.1080p.WEB-DL.H265-DEMO</title><enclosure url="%s/download.php?id=301" length="2147483648" type="application/x-bittorrent"/><description>庆余年 第二季 第3集</description></item>
<item><title>Joy.of.Life.S02E01.1080p.WEB-DL.H265-DEMO</title><enclosure url="%s/download.php?id=302" length="2147483648" type="application/x-bittorrent"/><description>庆余年 第二季 第1集</description></item>
<item><title>Joy.of.Life.S02.Complete.2160p.WEB-DL.H265-DEMO</title><enclosure url="%s/download.php?id=303" length="42949672960" type="application/x-bittorrent"/><description>庆余年 第二季 整季</description></item>
</channel></rss>`, rssSrv.URL, rssSrv.URL, rssSrv.URL)))
	}))
	t.Cleanup(rssSrv.Close)

	sitesDir := filepath.Join(tmpDir, "sites")
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll sites 失败: %v", err)
	}
	overlayJSON := fmt.Sprintf(`{
		"overrides": {
			"tracker.example.test": {
				"id": "synth_tracker_645",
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

	// Mock TMDB server：记录所有路径，支持 /movie/693134, /tv/95559, /find/tt0133093 -> /movie/603, /movie/278, 404
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.tmdbMu.Lock()
		h.tmdbPaths = append(h.tmdbPaths, r.URL.Path)
		h.tmdbMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/693134":
			_, _ = w.Write([]byte(`{"id":693134,"title":"沙丘2","original_title":"Dune: Part Two","release_date":"2024-02-27","vote_average":8.3,"overview":"沙漠史诗"}`))
		case "/3/tv/95559":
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
		case "/3/tv/95559/season/2":
			_, _ = w.Write([]byte(`{"season_number":2,"episodes":[{"episode_number":1,"name":"第1集"},{"episode_number":2,"name":"第2集"},{"episode_number":3,"name":"第3集"}]}`))
		case "/3/find/tt0133093":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":603,"title":"黑客帝国","original_title":"The Matrix","release_date":"1999-03-30","vote_average":8.2}],"tv_results":[]}`))
		case "/3/movie/603":
			_, _ = w.Write([]byte(`{"id":603,"title":"黑客帝国","original_title":"The Matrix","release_date":"1999-03-30","vote_average":8.2,"imdb_id":"tt0133093"}`))
		case "/3/find/tt0111161":
			_, _ = w.Write([]byte(`{"movie_results":[{"id":278,"title":"肖申克的救赎","original_title":"The Shawshank Redemption","release_date":"1994-09-23","vote_average":8.7}],"tv_results":[]}`))
		case "/3/movie/278":
			_, _ = w.Write([]byte(`{"id":278,"title":"肖申克的救赎","original_title":"The Shawshank Redemption","release_date":"1994-09-23","vote_average":8.7,"imdb_id":"tt0111161"}`))
		case "/3/find/tt9999999":
			_, _ = w.Write([]byte(`{"movie_results":[],"tv_results":[]}`))
		case "/3/movie/999999999", "/3/tv/999999999":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code":34,"status_message":"The resource you requested could not be found."}`))
		default:
			if strings.HasPrefix(r.URL.Path, "/3/search/") {
				q := strings.TrimSpace(r.URL.Query().Get("query"))
				if strings.Contains(q, "肖申克") {
					_, _ = w.Write([]byte(`{"results":[{"id":278,"media_type":"movie","title":"肖申克的救赎","original_title":"The Shawshank Redemption","release_date":"1994-09-23","vote_average":8.7}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"results":[]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code":34,"status_message":"not found"}`))
		}
	}))
	t.Cleanup(tmdbSrv.Close)

	// Mock Douban server：
	// - subject/1292052：正常豆瓣条目（无 TMDBID，但通过标题/IMDb 可补齐 TMDB#278）
	// - subject/9990001：豆瓣冷门条目（缺 TMDBID 且 TMDB 侧无匹配，用于验证无法补齐原因提示）
	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.doubanMu.Lock()
		h.doubanPaths = append(h.doubanPaths, r.URL.Path)
		h.doubanMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rexxar/api/v2/subject/1292052":
			_, _ = w.Write([]byte(`{"id":"1292052","title":"肖申克的救赎","original_title":"The Shawshank Redemption","year":"1994","type":"movie","rating":{"value":9.7}}`))
		case "/rexxar/api/v2/subject/9990001":
			_, _ = w.Write([]byte(`{"id":"9990001","title":"冷门无映射测试片","year":"2026","type":"movie","rating":{"value":7.0}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"msg":"not found"}`))
		}
	}))
	t.Cleanup(doubanSrv.Close)

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "issue645-test-key",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{
		RexxarBaseURL: doubanSrv.URL + "/rexxar/api/v2",
		WebBaseURL:    doubanSrv.URL,
		HTTPClient:    doubanSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:   tmdbCli,
		Douban: doubanCli,
	})
	metaGW := chain.NewMetadataAggregatorAdapter(metaAgg, tmdbCli)
	mediaChain := chain.NewMediaChain(nil, metaGW)

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
	})
	h.subRepo = subRepo

	dlMain := &issue643MockDownloader{name: "MainQB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "MainQB", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, dlMain)
	h.dlMain = dlMain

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
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":645}}`))
	}))
	t.Cleanup(tgSrv.Close)

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "645000:TEST_TOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001", "20002"},
		AdminUserIDs:       []string{"10001"},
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

func (h *issue645Harness) sendTextAs(updateID, userID int64, username, text string) {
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

func (h *issue645Harness) sendCallbackAs(updateID, userID int64, username, data string) {
	h.t.Helper()
	if err := h.tgCli.DispatchUpdate(h.ctx, notify.TelegramUpdate{
		UpdateID: updateID,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      fmt.Sprintf("cb-%d", updateID),
			From:    notify.TelegramUser{ID: userID, Username: username},
			Message: &notify.TelegramMessage{MessageID: 645, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    data,
		},
	}, *h.handler); err != nil {
		h.t.Fatalf("发送回调 %q (uid=%d) 失败: %v", data, userID, err)
	}
}

func (h *issue645Harness) lastCall(method string) *tgMockCall {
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

func (h *issue645Harness) recentSendMessages(n int) []tgMockCall {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	var msgs []tgMockCall
	for _, c := range h.calls {
		if c.Method == "sendMessage" {
			msgs = append(msgs, c)
		}
	}
	if len(msgs) <= n {
		return msgs
	}
	return msgs[len(msgs)-n:]
}

func (h *issue645Harness) resetTMDBPaths() {
	h.tmdbMu.Lock()
	h.tmdbPaths = nil
	h.tmdbMu.Unlock()
}

func (h *issue645Harness) snapshotTMDBPaths() []string {
	h.tmdbMu.Lock()
	defer h.tmdbMu.Unlock()
	cp := make([]string, len(h.tmdbPaths))
	copy(cp, h.tmdbPaths)
	return cp
}

func (h *issue645Harness) assertNoTMDBSearchPath(contextDesc string) {
	h.t.Helper()
	for _, p := range h.snapshotTMDBPaths() {
		if strings.Contains(p, "/search/") {
			h.t.Fatalf("%s 不得触发 TMDB /search/ 关键词搜索，实际请求路径=%v", contextDesc, h.snapshotTMDBPaths())
		}
	}
}

func (h *issue645Harness) waitForEditContains(substr string, timeout time.Duration) *tgMockCall {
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
	h.t.Fatalf("等待 editMessageText 包含 %q 超时", substr)
	return nil
}

func TestIssue645_TMDBLinks_IntentsAndSeasonEpisodeRouting(t *testing.T) {
	h := newIssue645Harness(t)

	// 1. 裸发 TMDB 电影链接 → 走 /3/movie/693134，绝不走 /search/，返回 tgIntentBare 中性卡片（含订阅与下载双入口）
	h.resetTMDBPaths()
	h.sendTextAs(1, 10001, "owner", "https://www.themoviedb.org/movie/693134")
	h.assertNoTMDBSearchPath("裸发 TMDB 电影链接")
	if paths := h.snapshotTMDBPaths(); !containsString(paths, "/3/movie/693134") {
		t.Fatalf("期望直达 /3/movie/693134，实际路径=%v", paths)
	}
	bareMsg := h.lastCall("sendMessage")
	if bareMsg == nil || !strings.Contains(fmt.Sprint(bareMsg.Payload["text"]), "沙丘2") {
		t.Fatalf("裸发 TMDB 电影链接应返回沙丘2卡片，实际=%+v", bareMsg)
	}
	bareCBs := extractInlineCallbacks(bareMsg.Payload)
	if findCallbackWithSuffix(bareCBs, ":m:0:s") == "" || findCallbackWithSuffix(bareCBs, ":m:0:d") == "" {
		t.Fatalf("裸发链接中性卡片应同时提供订阅与下载入口，实际=%v", bareCBs)
	}

	// 2. 订阅 + TMDB TV /season/2 → 直达 S02 订阅（不弹出默认 S01 选季键盘）
	h.resetTMDBPaths()
	h.sendTextAs(2, 10001, "owner", "订阅 https://www.themoviedb.org/tv/95559/season/2")
	h.assertNoTMDBSearchPath("订阅 TMDB TV season/2 链接")
	if paths := h.snapshotTMDBPaths(); !containsString(paths, "/3/tv/95559") {
		t.Fatalf("期望直达 /3/tv/95559，实际路径=%v", paths)
	}
	s2Msg := h.lastCall("sendMessage")
	if s2Msg == nil || !strings.Contains(fmt.Sprint(s2Msg.Payload["text"]), "S02") {
		t.Fatalf("带 /season/2 链接卡片应标注 S02，实际=%+v", s2Msg)
	}
	s2SubCB := findCallbackWithSuffix(extractInlineCallbacks(s2Msg.Payload), ":m:0:s")
	if s2SubCB == "" {
		t.Fatalf("订阅链接卡片应包含 :m:0:s，实际=%v", extractInlineCallbacks(s2Msg.Payload))
	}
	h.sendCallbackAs(3, 10001, "owner", s2SubCB)
	subs, _ := h.subRepo.ListAllSubscribes(h.ctx)
	if len(subs) != 1 || subs[0].TMDBID != 95559 || subs[0].Season != 2 || subs[0].BestVersion {
		t.Fatalf("带 /season/2 链接点订阅应直达落库 Season=2，实际=%+v", subs)
	}

	// 3. 洗版 + 无 /season/ 的 TV 链接（含 query）→ 点洗版弹出选季键盘，不默认锁 S01
	h.resetTMDBPaths()
	h.sendTextAs(4, 10001, "owner", "洗版 https://themoviedb.org/tv/95559?language=zh-CN")
	h.assertNoTMDBSearchPath("洗版无季号 TMDB TV 链接")
	resubMsg := h.lastCall("sendMessage")
	resubCB := findCallbackWithSuffix(extractInlineCallbacks(resubMsg.Payload), ":m:0:r")
	if resubCB == "" {
		t.Fatalf("洗版链接卡片应包含 :m:0:r，实际=%v", extractInlineCallbacks(resubMsg.Payload))
	}
	h.sendCallbackAs(5, 10001, "owner", resubCB)
	pickerEdit := h.lastCall("editMessageText")
	if pickerEdit == nil || !strings.Contains(fmt.Sprint(pickerEdit.Payload["text"]), "选择季数") {
		t.Fatalf("无 /season/ 的 TV 链接点洗版应弹出选季键盘，实际=%+v", pickerEdit)
	}
	s3CB := findCallbackWithSuffix(extractInlineCallbacks(pickerEdit.Payload), ":s:3")
	if s3CB == "" {
		t.Fatalf("选季键盘应包含 :s:3，实际=%v", extractInlineCallbacks(pickerEdit.Payload))
	}
	h.sendCallbackAs(6, 10001, "owner", s3CB)
	subs, _ = h.subRepo.ListAllSubscribes(h.ctx)
	foundS3Resub := false
	for _, s := range subs {
		if s.TMDBID == 95559 && s.Season == 3 && s.BestVersion {
			foundS3Resub = true
			break
		}
	}
	if !foundS3Resub {
		t.Fatalf("选择 S03 洗版后应落库 Season=3 BestVersion=true，实际=%+v", subs)
	}

	// 4. 下载 + /season/2/episode/3 链接 → 卡片标注 S02E03，点击进入站点搜种仅保留覆盖 E03 的资源（S02E03 与 S02 整季包，剔除 S02E01）
	h.resetTMDBPaths()
	h.sendTextAs(7, 10001, "owner", "下载 https://www.themoviedb.org/tv/95559/season/2/episode/3")
	h.assertNoTMDBSearchPath("下载 TMDB TV season/2/episode/3 链接")
	epMsg := h.lastCall("sendMessage")
	if epMsg == nil || !strings.Contains(fmt.Sprint(epMsg.Payload["text"]), "S02E03") {
		t.Fatalf("带 /season/2/episode/3 的下载卡片应体现 S02E03，实际=%+v", epMsg)
	}
	epDLCB := findCallbackWithSuffix(extractInlineCallbacks(epMsg.Payload), ":m:0:d")
	if epDLCB == "" {
		t.Fatalf("下载链接卡片应包含 :m:0:d，实际=%v", extractInlineCallbacks(epMsg.Payload))
	}
	h.sendCallbackAs(8, 10001, "owner", epDLCB)
	torEdit := h.waitForEditContains("Joy.of.Life.S02E03", 3*time.Second)
	torText := fmt.Sprint(torEdit.Payload["text"])
	if !strings.Contains(torText, "S02E03") {
		t.Fatalf("搜种结果卡片应包含目标集 S02E03，实际=%s", torText)
	}
	if strings.Contains(torText, "S02E01") {
		t.Fatalf("指定 episode/3 时不应混入无关单集 S02E01，实际=%s", torText)
	}

	// 5. 斜杠命令 /subscribe、/download、/dl 带链接参数
	for i, tc := range []struct {
		text       string
		wantSuffix string
	}{
		{"/subscribe https://www.themoviedb.org/movie/693134-dune-part-two", ":m:0:s"},
		{"/download https://www.themoviedb.org/movie/693134", ":m:0:d"},
		{"/dl https://www.themoviedb.org/movie/693134", ":m:0:d"},
	} {
		h.resetTMDBPaths()
		h.sendTextAs(int64(20+i), 10001, "owner", tc.text)
		h.assertNoTMDBSearchPath(tc.text)
		msg := h.lastCall("sendMessage")
		if msg == nil || findCallbackWithSuffix(extractInlineCallbacks(msg.Payload), tc.wantSuffix) == "" {
			t.Fatalf("%q 应返回含 %s 按钮的卡片，实际=%+v", tc.text, tc.wantSuffix, msg)
		}
	}

	// 6. 权限校验：非管理员发动作前缀或斜杠命令带链接必须拦截；裸发中性卡片点击按钮同样拒绝
	h.sendTextAs(30, 20002, "viewer", "订阅 https://www.themoviedb.org/movie/693134")
	if deny := h.lastCall("sendMessage"); deny == nil || !strings.Contains(fmt.Sprint(deny.Payload["text"]), "仅管理员") {
		t.Fatalf("非管理员发订阅链接应被拒绝，实际=%+v", deny)
	}
	h.sendTextAs(31, 20002, "viewer", "https://www.themoviedb.org/movie/693134")
	viewerBare := h.lastCall("sendMessage")
	viewerCB := findCallbackWithSuffix(extractInlineCallbacks(viewerBare.Payload), ":m:0:s")
	if viewerCB == "" {
		t.Fatalf("非管理员裸发链接应能看到中性卡片，实际=%+v", viewerBare)
	}
	h.sendCallbackAs(32, 20002, "viewer", viewerCB)
	ans := h.lastCall("answerCallbackQuery")
	if ans == nil || !strings.Contains(fmt.Sprint(ans.Payload["text"]), "仅管理员") {
		t.Fatalf("非管理员点击裸发链接卡片按钮应被拒绝，实际=%+v", ans)
	}
}

func TestIssue645_IMDbDoubanAndTextIDs(t *testing.T) {
	h := newIssue645Harness(t)

	// 1. IMDb URL：先剥离路径提取纯 tt0133093 再走 /3/find/tt0133093，绝不触发 /search/
	h.resetTMDBPaths()
	h.sendTextAs(1, 10001, "owner", "https://www.imdb.com/title/tt0133093/?ref_=nv_sr_srsg_0")
	h.assertNoTMDBSearchPath("IMDb 链接")
	paths := h.snapshotTMDBPaths()
	if !containsString(paths, "/3/find/tt0133093") || !containsString(paths, "/3/movie/603") {
		t.Fatalf("IMDb 链接应直达 /3/find/tt0133093 与 /3/movie/603，实际=%v", paths)
	}
	imdbMsg := h.lastCall("sendMessage")
	if imdbMsg == nil || !strings.Contains(fmt.Sprint(imdbMsg.Payload["text"]), "黑客帝国") {
		t.Fatalf("IMDb 链接应识别为黑客帝国，实际=%+v", imdbMsg)
	}

	// 2. 文本 ID：tmdb:693134 / themoviedb:95559 / tt0133093
	for i, tc := range []struct {
		text      string
		wantTitle string
	}{
		{"tmdb:693134", "沙丘2"},
		{"themoviedb:95559", "庆余年"},
		{"tt0133093", "黑客帝国"},
	} {
		h.resetTMDBPaths()
		h.sendTextAs(int64(10+i), 10001, "owner", tc.text)
		h.assertNoTMDBSearchPath(tc.text)
		msg := h.lastCall("sendMessage")
		if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), tc.wantTitle) {
			t.Fatalf("文本 ID %q 应识别出 %q，实际=%+v", tc.text, tc.wantTitle, msg)
		}
	}

	// 3. 豆瓣 URL 正常补齐 TMDBID（subject/1292052 → 补齐 TMDB#278，出可点击卡片）
	h.sendTextAs(20, 10001, "owner", "https://movie.douban.com/subject/1292052/")
	dbOKMsg := h.lastCall("sendMessage")
	dbOKTxt := ""
	if dbOKMsg != nil {
		dbOKTxt = fmt.Sprint(dbOKMsg.Payload["text"])
	}
	if dbOKMsg == nil || !strings.Contains(dbOKTxt, "肖申克的救赎") || (!strings.Contains(dbOKTxt, "TMDB#278") && !strings.Contains(dbOKTxt, "/movie/278")) {
		t.Fatalf("豆瓣链接补齐 TMDBID 后应展示肖申克的救赎与 TMDB 278 链接，实际=%+v", dbOKMsg)
	}
	if findCallbackWithSuffix(extractInlineCallbacks(dbOKMsg.Payload), ":m:0:s") == "" {
		t.Fatalf("豆瓣补齐 TMDBID 后应提供订阅按钮，实际=%v", extractInlineCallbacks(dbOKMsg.Payload))
	}

	// 3.1 豆瓣文本 ID douban:1292052
	h.sendTextAs(21, 10001, "owner", "douban:1292052")
	dbIDMsg := h.lastCall("sendMessage")
	if dbIDMsg == nil || !strings.Contains(fmt.Sprint(dbIDMsg.Payload["text"]), "肖申克的救赎") {
		t.Fatalf("douban:1292052 应识别出肖申克的救赎，实际=%+v", dbIDMsg)
	}

	// 4. 豆瓣 URL 缺 TMDBID 且无法补齐（subject/9990001）→ 明确回复无法补齐原因，不出无按钮的死卡片
	h.sendTextAs(22, 10001, "owner", "https://m.douban.com/movie/subject/9990001/")
	dbFailMsg := h.lastCall("sendMessage")
	if dbFailMsg == nil {
		t.Fatal("豆瓣无法补齐 TMDBID 时应有明确回复")
	}
	failText := fmt.Sprint(dbFailMsg.Payload["text"])
	if !strings.Contains(failText, "未能匹配到有效的 TMDB ID") || !strings.Contains(failText, "冷门无映射测试片") {
		t.Fatalf("豆瓣缺 TMDBID 且补齐失败时应明确提示原因，实际=%s", failText)
	}
	if cbs := extractInlineCallbacks(dbFailMsg.Payload); len(cbs) > 0 {
		t.Fatalf("无法补齐 TMDBID 时不应渲染交互死卡片按钮，实际=%v", cbs)
	}
}

func TestIssue645_SecurityNotFoundAndMixedIngest(t *testing.T) {
	h := newIssue645Harness(t)

	// 1. SSRF / 安全边界：启动陷阱 HTTP 服务确认绝不对用户 URL 发起任何网页抓取，也不走 TMDB /search/
	var trapHits atomic.Int32
	trapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		trapHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><title>trap</title></html>"))
	}))
	t.Cleanup(trapSrv.Close)

	badInputs := []string{
		trapSrv.URL + "/movie/693134",
		"https://themoviedb.org.evil.example/movie/1",
		"themoviedb.org.evil.example/movie/1",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://example.com/news/123",
		"订阅 https://themoviedb.org.evil.example/movie/1",
	}
	for i, bad := range badInputs {
		h.resetTMDBPaths()
		h.sendTextAs(int64(1+i), 10001, "owner", bad)
		if trapHits.Load() != 0 {
			t.Fatalf("严禁对用户 URL %q 发起任何网页 HTTP 请求，trapHits=%d", bad, trapHits.Load())
		}
		if paths := h.snapshotTMDBPaths(); len(paths) != 0 {
			t.Fatalf("非法/非支持 URL %q 不得触发任何 TMDB 请求，实际=%v", bad, paths)
		}
		msg := h.lastCall("sendMessage")
		if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "支持直接发送 TMDB / IMDb / 豆瓣链接") {
			t.Fatalf("非法/非支持 URL %q 应返回友好格式提示，实际=%+v", bad, msg)
		}
	}

	// 2. 不存在的 ID（404 / 空结果）→ 明确回复未找到，绝不静默回退关键词搜索
	notFoundInputs := []struct {
		text      string
		wantToken string
	}{
		{"https://www.themoviedb.org/movie/999999999", "TMDB#999999999"},
		{"tmdb:999999999", "TMDB#999999999"},
		{"https://www.imdb.com/title/tt9999999/", "IMDb tt9999999"},
	}
	for i, tc := range notFoundInputs {
		h.resetTMDBPaths()
		h.sendTextAs(int64(20+i), 10001, "owner", tc.text)
		h.assertNoTMDBSearchPath(tc.text)
		msg := h.lastCall("sendMessage")
		if msg == nil {
			t.Fatalf("404 用例 %q 应有回复", tc.text)
		}
		txt := fmt.Sprint(msg.Payload["text"])
		if !strings.Contains(txt, "未找到该链接/ID 对应的影片") || !strings.Contains(txt, tc.wantToken) {
			t.Fatalf("404 用例 %q 应明确提示未找到并含 %q，实际=%s", tc.text, tc.wantToken, txt)
		}
	}

	// 3. 磁力链接与 TMDB 链接混发（管理员）→ 两者都生效，不静默丢弃媒体链接
	h.resetTMDBPaths()
	h.sendTextAs(40, 10001, "owner", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567 https://www.themoviedb.org/movie/693134")
	h.assertNoTMDBSearchPath("磁力+TMDB 混发")
	lastTwo := h.recentSendMessages(2)
	if len(lastTwo) < 2 {
		t.Fatalf("磁力+TMDB 混发应同时回复入库结果与影片识别卡片，实际仅 %d 条", len(lastTwo))
	}
	firstTxt := fmt.Sprint(lastTwo[0].Payload["text"])
	secondTxt := fmt.Sprint(lastTwo[1].Payload["text"])
	if !strings.Contains(firstTxt, "入库链接已接收") && !strings.Contains(firstTxt, "识别到 1 条链接") {
		t.Fatalf("混发第一条消息应为入库链接回执，实际=%s", firstTxt)
	}
	if !strings.Contains(secondTxt, "沙丘2") || findCallbackWithSuffix(extractInlineCallbacks(lastTwo[1].Payload), ":m:0:s") == "" {
		t.Fatalf("混发第二条消息应为沙丘2交互卡片，实际=%s", secondTxt)
	}

	// 3.1 115 分享链接与 TMDB TV /season/2 混发（管理员）
	h.resetTMDBPaths()
	h.sendTextAs(41, 10001, "owner", "https://115.com/s/sw3abc123 https://www.themoviedb.org/tv/95559/season/2")
	h.assertNoTMDBSearchPath("115+TMDB 混发")
	lastTwo = h.recentSendMessages(2)
	if !strings.Contains(fmt.Sprint(lastTwo[1].Payload["text"]), "庆余年") || !strings.Contains(fmt.Sprint(lastTwo[1].Payload["text"]), "S02") {
		t.Fatalf("115+TMDB 混发应保留并识别庆余年 S02，实际=%+v", lastTwo[1])
	}

	// 3.2 非管理员混发磁力+TMDB 链接 → 严守入库权限护栏，且明确提示单独发送媒体链接不静默丢弃
	h.resetTMDBPaths()
	h.sendTextAs(42, 20002, "viewer", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567 https://www.themoviedb.org/movie/693134")
	nonAdminMix := h.lastCall("sendMessage")
	if nonAdminMix == nil {
		t.Fatal("非管理员混发应有明确回复")
	}
	mixTxt := fmt.Sprint(nonAdminMix.Payload["text"])
	if !strings.Contains(mixTxt, "仅管理员") || !strings.Contains(mixTxt, "单独发送") {
		t.Fatalf("非管理员混发应拦截入库并提示单独发送媒体链接，实际=%s", mixTxt)
	}

	// 4. 帮助文案包含链接识别与带动作前缀示例
	h.sendTextAs(50, 10001, "owner", "/help")
	helpMsg := h.lastCall("sendMessage")
	if helpMsg == nil {
		t.Fatal("/help 应返回帮助信息")
	}
	helpTxt := fmt.Sprint(helpMsg.Payload["text"])
	if !strings.Contains(helpTxt, "TMDB / IMDb / 豆瓣链接") || !strings.Contains(helpTxt, "https://www.themoviedb.org/tv/95559/season/2") {
		t.Fatalf("帮助文案应包含 TMDB / IMDb / 豆瓣链接与带动作前缀示例，实际=%s", helpTxt)
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
