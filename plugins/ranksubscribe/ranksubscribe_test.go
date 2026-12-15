package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// mockUDSHost 在临时 Unix Socket 上完整模拟宿主 /host/v1/* 能力桥，用于端到端 -race 验收。
type mockUDSHost struct {
	mu           sync.Mutex
	kv           map[string]any
	cfg          map[string]any
	candidates   map[string]pluginsdk.MediaCandidate
	libExists    map[int]bool
	libPartial   map[int][]int
	libVerified  bool
	libErr       bool
	activeSubs   map[int64]pluginsdk.SubscribeItem
	addedReqs    []pluginsdk.AddSubscribeRequest
	notified     []pluginsdk.NotifyMessageRequest
	nextSubID    int64
	sockPath     string
	srv          *http.Server
	hostClient   *pluginsdk.HostClient
}

func newMockUDSHost(t *testing.T) *mockUDSHost {
	t.Helper()
	h := &mockUDSHost{
		kv:          make(map[string]any),
		cfg:         make(map[string]any),
		candidates:  make(map[string]pluginsdk.MediaCandidate),
		libExists:   make(map[int]bool),
		libPartial:  make(map[int][]int),
		libVerified: true,
		activeSubs:  make(map[int64]pluginsdk.SubscribeItem),
		nextSubID:   100,
	}
	sock := filepath.Join(os.TempDir(), "rs-test-"+time.Now().Format("150405.000000")+".sock")
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix sock: %v", err)
	}
	h.sockPath = sock

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/kv/", func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/host/v1/kv/")
		h.mu.Lock()
		defer h.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			v, ok := h.kv[key]
			_ = json.NewEncoder(w).Encode(map[string]any{"key": key, "found": ok, "value": v})
		case http.MethodPut:
			var body struct {
				Value any `json:"value"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.kv[key] = body.Value
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case http.MethodDelete:
			delete(h.kv, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		}
	})
	mux.HandleFunc("/host/v1/config", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.Method == http.MethodPut {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.cfg = body
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
			return
		}
		_ = json.NewEncoder(w).Encode(h.cfg)
	})
	mux.HandleFunc("/host/v1/metadata/options", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(pluginsdk.MetadataOptionsResponse{
			FilterGroups:   []string{"全局前置", "日番", "外语电影"},
			Downloaders:    []string{"Main"},
			TargetStorages: []string{"local", "u115"},
			ProxyEnabled:   true,
		})
	})
	mux.HandleFunc("/host/v1/sites", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sites": []pluginsdk.SiteSummary{{ID: 1, Name: "Mikan", Domain: "mikanani.me", Enabled: true}},
		})
	})
	mux.HandleFunc("/host/v1/metadata/search", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaSearchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		defer h.mu.Unlock()
		var items []pluginsdk.MediaCandidate
		for _, c := range h.candidates {
			if (req.TMDBID > 0 && c.TMDBID == req.TMDBID) ||
				(req.DoubanID != "" && c.DoubanID == req.DoubanID) ||
				(req.BangumiID > 0 && c.BangumiID == req.BangumiID) ||
				(req.Keyword != "" && strings.EqualFold(c.Title, req.Keyword)) {
				items = append(items, c)
			}
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaSearchResponse{Items: items})
	})
	mux.HandleFunc("/host/v1/mediaserver/exists", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaLibraryExistsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		if h.libErr {
			h.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"message":"mock library error"}`))
			return
		}
		verified := h.libVerified
		ex := h.libExists[req.TMDBID]
		partial := append([]int(nil), h.libPartial[req.TMDBID]...)
		h.mu.Unlock()
		if !verified {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaLibraryExistsResponse{
				Verified:      false,
				LibrarySource: "unavailable",
				Reason:        "未连接可用媒体服务器且本地媒体库快照为空",
			})
			return
		}
		if len(partial) > 0 {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaLibraryExistsResponse{
				Exists:           true,
				Complete:         false,
				ExistingEpisodes: partial,
				Verified:         true,
				LibrarySource:    "mediaserver_live",
				Reason:           "第 1 季已入库部分集",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaLibraryExistsResponse{
			Exists:        ex,
			Complete:      ex,
			Verified:      true,
			LibrarySource: "mediaserver_live",
		})
	})
	mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, _ *http.Request) {
		h.mu.Lock()
		items := make([]pluginsdk.SubscribeItem, 0, len(h.activeSubs))
		for _, s := range h.activeSubs {
			items = append(items, s)
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	mux.HandleFunc("/host/v1/subscribes/exists", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.SubscribeExistsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		found := false
		for _, s := range h.activeSubs {
			if req.TMDBID != nil && *req.TMDBID > 0 && s.TMDBID == *req.TMDBID {
				if req.Type == "电影" || req.Season == nil || (s.Season != nil && *s.Season == *req.Season) {
					found = true
					break
				}
			}
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"exists": found})
	})
	mux.HandleFunc("/host/v1/subscribes/add", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.AddSubscribeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		h.nextSubID++
		id := h.nextSubID
		h.addedReqs = append(h.addedReqs, req)
		tmdbID := 0
		if req.TMDBID != nil {
			tmdbID = *req.TMDBID
		}
		h.activeSubs[id] = pluginsdk.SubscribeItem{
			ID:       id,
			Name:     req.Title,
			Year:     req.Year,
			Type:     req.Type,
			TMDBID:   tmdbID,
			DoubanID: req.DoubanID,
			Season:   req.Season,
			State:    "R",
			Username: req.Username,
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(pluginsdk.AddSubscribeResponse{Success: true, SubscribeID: id})
	})
	mux.HandleFunc("/host/v1/subscribes/state", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.SetSubscribeStateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		var updated []int64
		for _, id := range req.IDs {
			if s, ok := h.activeSubs[id]; ok {
				s.State = req.State
				h.activeSubs[id] = s
				updated = append(updated, id)
			}
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(pluginsdk.SetSubscribeStateResponse{UpdatedIDs: updated})
	})
	mux.HandleFunc("/host/v1/subscribes/remove", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.RemoveSubscribesRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		var deleted []int64
		for _, id := range req.IDs {
			if _, ok := h.activeSubs[id]; ok {
				delete(h.activeSubs, id)
				deleted = append(deleted, id)
			}
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(pluginsdk.RemoveSubscribesResponse{DeletedIDs: deleted})
	})
	mux.HandleFunc("/host/v1/notify/send", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.NotifyMessageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		h.notified = append(h.notified, req)
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(pluginsdk.NotifySendResponse{Success: true})
	})

	h.srv = &http.Server{Handler: mux}
	go func() { _ = h.srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = h.srv.Close()
		_ = os.Remove(sock)
	})
	h.hostClient = pluginsdk.NewHostClient(sock, "test-token")
	return h
}

// roundTripFunc 将任意外站 URL 重定向到本地 httptest 处理函数，彻底离线零外网依赖。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAllSevenProvidersParsingAndRateLimitStop(t *testing.T) {
	ctx := context.Background()
	store := NewRankStore()

	fakeTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case strings.Contains(r.URL.Host, "m.douban.com") && strings.Contains(r.URL.Path, "movie_hot_gaia"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"subject_collection_items":[{"id":"3600001","title":"流浪地球3","type":"movie","year":"2026","rating":{"value":8.6},"cover":{"url":"https://img/1.jpg"}}]}`)
		case strings.Contains(r.URL.Host, "m.douban.com") && strings.Contains(r.URL.Path, "tv_hot"):
			rec.WriteHeader(403)
			_, _ = rec.WriteString(`检测到有异常请求`)
		case strings.Contains(r.URL.Host, "piaofang.maoyan.com") && strings.Contains(r.URL.Path, "dashboard-ajax/movie"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"movieList":{"list":[{"movieInfo":{"movieName":"哪吒之魔童闹海","releaseInfo":"2025上映"}}]}}`)
		case strings.Contains(r.URL.Host, "piaofang.maoyan.com") && strings.Contains(r.URL.Path, "dashboard-ajax/web"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"data":{"list":[{"seriesInfo":{"name":"庆余年 第二季","releaseInfo":"2026上线"}}]}}`)
		case strings.Contains(r.URL.Host, "api.bgm.tv") && r.URL.Path == "/calendar":
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`[{"items":[{"id":512345,"name":"Sousou no Frieren","name_cn":"葬送的芙莉莲 第二季","air_date":"2026-01-10","rating":{"score":9.1}}]}]`)
		case strings.Contains(r.URL.Host, "mikanani.me") && strings.Contains(r.URL.Path, "BangumiCoverFlow"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`<span data-bangumiid="3456"><a class="an-text" title="药屋少女的呢喃 第2季"></a></span>`)
		case strings.Contains(r.URL.Host, "mikanani.me") && strings.Contains(r.URL.Path, "/Home/Bangumi/3456"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`<a href="https://bgm.tv/subject/498765">BGM</a>`)
		case strings.Contains(r.URL.Host, "netflix.com"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString("week\tcategory\tweekly_rank\tshow_title\tseason_title\n2026-12-08\tTV (English)\t1\tStranger Things\tStranger Things: Season 5\n2026-12-08\tFilms (English)\t1\tCarry-On\tN/A\n")
		case strings.Contains(r.URL.Host, "graphql.anilist.co"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"data":{"Page":{"media":[{"id":177001,"format":"TV","averageScore":85,"startDate":{"year":2026},"title":{"native":"火旺","romaji":"Huowang","english":"Huowang"}}]}}}`)
		case strings.Contains(r.URL.Host, "rss.example.com"):
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`<rss><channel><item><title>1. 进击的巨人 第4季</title><link>https://movie.douban.com/subject/3500009/</link><description>评分: 9.2 2023</description></item></channel></rss>`)
		default:
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	})
	httpCli := &http.Client{Transport: fakeTransport}

	// 1. 豆瓣直连 + 403 限流即停
	fc := &FetchContext{Store: store, HTTPClient: httpCli, SkipSleep: true, SourceCfg: SourceConfig{StopOnRateLimit: true}}
	dbItems, err := FetchRuleItems(ctx, fc, SourceDouban, RankRule{ID: "d1", Name: "热门电影", Enabled: true, BoardKey: "movie_hot", Limit: 5})
	if err != nil || len(dbItems) != 1 || dbItems[0].DoubanID != "3600001" {
		t.Fatalf("豆瓣直连解析异常: items=%+v err=%v", dbItems, err)
	}
	if _, rerr := FetchRuleItems(ctx, fc, SourceDouban, RankRule{ID: "d2", Name: "热门剧", Enabled: true, BoardKey: "tv_hot", Limit: 5}); rerr == nil || !strings.Contains(rerr.Error(), "限流") {
		t.Fatalf("豆瓣 403 应返回限流错误，实际 %v", rerr)
	}

	// 2. 猫眼票房 + 网播热度
	myBox, err := FetchRuleItems(ctx, fc, SourceMaoyan, RankRule{ID: "m1", BoardKey: "box_office", Limit: 5})
	if err != nil || len(myBox) != 1 || myBox[0].Title != "哪吒之魔童闹海" {
		t.Fatalf("猫眼票房解析失败: %+v err=%v", myBox, err)
	}
	myWeb, err := FetchRuleItems(ctx, fc, SourceMaoyan, RankRule{ID: "m2", BoardKey: "web_heat", Platform: "tencent", WebType: "tv", Limit: 5})
	if err != nil || len(myWeb) != 1 || myWeb[0].Season == nil || *myWeb[0].Season != 2 {
		t.Fatalf("猫眼网播与季号提取失败: %+v err=%v", myWeb, err)
	}

	// 3. Bangumi 每日放送
	bgmItems, err := FetchRuleItems(ctx, fc, SourceBangumi, RankRule{ID: "b1", BoardKey: "calendar", Limit: 10})
	if err != nil || len(bgmItems) != 1 || bgmItems[0].BangumiID != 512345 || bgmItems[0].Season == nil || *bgmItems[0].Season != 2 {
		t.Fatalf("Bangumi 解析失败: %+v err=%v", bgmItems, err)
	}

	// 4. Mikan 季度新番 + Bangumi ID 补全
	fcMikan := &FetchContext{Store: store, HTTPClient: httpCli, SkipSleep: false, SourceCfg: SourceConfig{ResolveBangumi: true}}
	mkItems, err := FetchRuleItems(ctx, fcMikan, SourceMikan, RankRule{ID: "mk1", BoardKey: "season", SeasonMode: "current", Limit: 10})
	if err != nil || len(mkItems) != 1 || mkItems[0].BangumiID != 498765 {
		t.Fatalf("Mikan + BangumiID 解析失败: %+v err=%v", mkItems, err)
	}

	// 5. Netflix TSV 解析（含季号提取）
	nfItems, err := FetchRuleItems(ctx, fc, SourceNetflix, RankRule{ID: "n1", BoardKey: "global_weekly", MediaType: "tv", Limit: 10})
	if err != nil || len(nfItems) != 1 || nfItems[0].Title != "Stranger Things" || nfItems[0].Season == nil || *nfItems[0].Season != 5 {
		t.Fatalf("Netflix TSV 解析失败: %+v err=%v", nfItems, err)
	}

	// 6. AniList GraphQL
	alItems, err := FetchRuleItems(ctx, fc, SourceAniList, RankRule{ID: "a1", BoardKey: "seasonal", Limit: 10})
	if err != nil || len(alItems) != 1 || alItems[0].AniListID != 177001 || alItems[0].Vote != 8.5 {
		t.Fatalf("AniList 解析失败: %+v err=%v", alItems, err)
	}

	// 7. 自定义 RSS（含 DoubanRankPlus `;save_path;@tv@` 覆写语法）
	rssItems, err := FetchRuleItems(ctx, fc, SourceCustomRSS, RankRule{
		ID: "r1", BoardKey: "custom_rss", Limit: 5,
		CustomURL: "https://rss.example.com/douban/doulist/1;/media/Anime;@tv@",
	})
	if err != nil || len(rssItems) != 1 || rssItems[0].DoubanID != "3500009" || rssItems[0].OverrideSavePath != "/media/Anime" || rssItems[0].Season == nil || *rssItems[0].Season != 4 {
		t.Fatalf("自定义 RSS 解析与覆写语法失败: %+v err=%v", rssItems, err)
	}
}

func TestPipelineEndToEnd_DedupPoliciesSeasonGuardBlacklistWorkflowAndMCP(t *testing.T) {
	ctx := context.Background()
	host := newMockUDSHost(t)

	// 构造 4 部候选元数据：
	// 1) 多季剧集「怪奇物语」（2 季，未明确季号）：关闭 all_seasons 时必须拦截为 unrecognized；开启 all_seasons 时订 2 季
	// 2) 高分电影「沙丘2」：正常走规则级覆写（filter_groups=["外语电影"], replace_old_on_upgrade=true）订阅成功
	// 3) 已在媒体库的电影「星际穿越」：命中媒体库查重记 library_exists 跳过
	// 4) 黑名单电影「不想看的片」：命中黑名单记 blacklisted 跳过
	host.candidates["怪奇物语"] = pluginsdk.MediaCandidate{
		Title: "怪奇物语", Year: "2024", Type: "电视剧", TMDBID: 66732, DoubanID: "d_st",
		Seasons: map[int][]int{1: {1, 2, 3}, 2: {1, 2, 3}},
	}
	host.candidates["沙丘2"] = pluginsdk.MediaCandidate{
		Title: "沙丘2", Year: "2024", Type: "电影", TMDBID: 693134, DoubanID: "d_dune2", Vote: 8.4,
	}
	host.candidates["星际穿越"] = pluginsdk.MediaCandidate{
		Title: "星际穿越", Year: "2024", Type: "电影", TMDBID: 157336, DoubanID: "d_inter", Vote: 9.3,
	}
	host.candidates["不想看的片"] = pluginsdk.MediaCandidate{
		Title: "不想看的片", Year: "2025", Type: "电影", TMDBID: 999001, DoubanID: "d_bad", Vote: 8.1,
	}
	host.libExists[157336] = true

	fakeHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"subject_collection_items":[
				{"id":"d_st","title":"怪奇物语","type":"tv","year":"2024","rating":{"value":8.8}},
				{"id":"d_dune2","title":"沙丘2","type":"movie","year":"2024","rating":{"value":8.4}},
				{"id":"d_inter","title":"星际穿越","type":"movie","year":"2024","rating":{"value":9.3}},
				{"id":"d_bad","title":"不想看的片","type":"movie","year":"2025","rating":{"value":8.1}}
			]}`)
			return rec.Result(), nil
		}),
	}

	p := NewPlugin()
	p.testHTTP = fakeHTTP
	cfg := DefaultConfig()
	cfg.Global.Enabled = true
	cfg.Global.Username = "榜单助手"
	// 同时故意把 maoyan 置为启用但无规则，检验防空转自动关闭
	my := cfg.Sources[SourceMaoyan]
	my.Enabled = true
	my.Rules = nil
	cfg.Sources[SourceMaoyan] = my

	dbSrc := cfg.Sources[SourceDouban]
	dbSrc.Enabled = true
	dbSrc.Notify = true
	dbSrc.DefaultPolicy.Movie = SubscribePolicyConfig{
		Enabled:      true,
		FilterGroups: []string{"来源默认组"},
		Downloader:   "DefaultDL",
	}
	dbSrc.Rules = []RankRule{
		{
			ID:        "r-mix",
			Name:      "豆瓣综合测试榜",
			Enabled:   true,
			BoardKey:  "movie_hot",
			Limit:     10,
			MinVote:   7.5,
			AllSeasons: false,
			SubscribePolicy: TypedSubscribePolicies{
				Movie: SubscribePolicyConfig{
					Enabled:             true,
					FilterGroups:        []string{"外语电影"},
					BestVersion:         true,
					ReplaceOldOnUpgrade: true,
					TargetStorage:       "u115",
				},
			},
		},
	}
	cfg.Sources[SourceDouban] = dbSrc

	if _, err := p.Init(ctx, host.hostClient, pluginsdk.InitRequest{Config: cfg.toConfigMap()}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	// 1. 保存配置触发防空转：maoyan 应被自动关闭
	saveBody, _ := json.Marshal(cfg)
	saveResp := p.HandleAction(ctx, &pluginsdk.ActionRequest{Action: "/config", Method: http.MethodPost, Body: saveBody})
	if saveResp.StatusCode != 200 {
		t.Fatalf("保存配置失败: %+v", saveResp)
	}
	if p.getConfig().Sources[SourceMaoyan].Enabled {
		t.Fatalf("无有效规则的 maoyan 应被防空转自动关闭")
	}

	// 2. 预先把「不想看的片」加入黑名单
	p.store.AddBlacklist(ctx, BlacklistRule{
		Title: "不想看的片", MediaType: "电影", Scope: "all", TMDBID: 999001,
	})

	// 3. 通过工作流节点触发 douban 运行
	wfResp := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Action: "/workflow/run_source",
		Method: http.MethodPost,
		Body:   []byte(`{"params":{"source_id":"douban"}}`),
	})
	if wfResp.StatusCode != 200 {
		t.Fatalf("工作流触发失败: %+v", wfResp)
	}

	// 校验结果：
	// - 沙丘2 成功订阅，且应用了单条规则覆写（FilterGroups=["外语电影"], ReplaceOldOnUpgrade=true, BestVersion=1）
	// - 怪奇物语因多季未明季号被拦截为 unrecognized
	// - 星际穿越命中媒体库记 library_exists
	// - 不想看的片命中黑名单记 blacklisted
	// - 汇总通知仅发 1 条
	host.mu.Lock()
	added := append([]pluginsdk.AddSubscribeRequest(nil), host.addedReqs...)
	notifs := len(host.notified)
	host.mu.Unlock()
	if len(added) != 1 || added[0].Title != "沙丘2" {
		t.Fatalf("期望仅订阅沙丘2，实际=%+v", added)
	}
	if len(added[0].FilterGroups) != 1 || added[0].FilterGroups[0] != "外语电影" || !added[0].ReplaceOldOnUpgrade || added[0].BestVersion != 1 {
		t.Fatalf("规则级订阅参数覆写未正确生效（优先级应高于来源默认）: %+v", added[0])
	}
	if notifs != 1 {
		t.Fatalf("期望每源仅发送 1 条汇总通知，实际 %d 条", notifs)
	}

	// 验证历史状态分布
	byTitle := map[string]HistoryRecord{}
	for _, r := range p.store.ListHistory() {
		byTitle[r.Title] = r
	}
	if byTitle["怪奇物语"].Status != StatusUnrecognized {
		t.Fatalf("多季剧集未明季号应记 unrecognized，实际 %+v", byTitle["怪奇物语"])
	}
	if byTitle["星际穿越"].Status != StatusLibraryExists {
		t.Fatalf("已在库电影应记 library_exists，实际 %+v", byTitle["星际穿越"])
	}
	if byTitle["不想看的片"].Status != StatusBlacklisted {
		t.Fatalf("黑名单电影应记 blacklisted，实际 %+v", byTitle["不想看的片"])
	}

	// 4. 开启「订阅剧集全季度」后重跑：沙丘2 应走成功账本去重跳过，怪奇物语自动补订 S01 + S02 共 2 季
	curCfg := p.getConfig()
	curSrc := curCfg.Sources[SourceDouban]
	curSrc.Rules[0].AllSeasons = true
	curCfg.Sources[SourceDouban] = curSrc
	raw2, _ := json.Marshal(curCfg)
	_ = p.HandleAction(ctx, &pluginsdk.ActionRequest{Action: "/config", Method: http.MethodPost, Body: raw2})
	_ = p.HandleAction(ctx, &pluginsdk.ActionRequest{Action: "/run", Method: http.MethodPost, Body: []byte(`{"source_id":"douban"}`)})

	host.mu.Lock()
	added2 := append([]pluginsdk.AddSubscribeRequest(nil), host.addedReqs...)
	host.mu.Unlock()
	if len(added2) != 3 {
		t.Fatalf("开启全季度后期望累计订阅 3 项（沙丘2 + 怪奇物语 S01/S02），实际 %d: %+v", len(added2), added2)
	}

	// 5. 测试「取消订阅并拉黑」：对沙丘2 执行 block -> 宿主删除订阅且写入黑名单
	var duneSubID int64
	host.mu.Lock()
	for id, s := range host.activeSubs {
		if s.Name == "沙丘2" {
			duneSubID = id
		}
	}
	host.mu.Unlock()
	blkBody, _ := json.Marshal(map[string]any{"ids": []int64{duneSubID}, "scope": "all"})
	blkResp := p.HandleAction(ctx, &pluginsdk.ActionRequest{Action: "/subscribes/block", Method: http.MethodPost, Body: blkBody})
	if blkResp.StatusCode != 200 {
		t.Fatalf("取消并拉黑失败: %+v", blkResp)
	}
	if _, hit := p.store.MatchBlacklist("电影", 693134, "", 0, "沙丘2", "2024", nil); !hit {
		t.Fatalf("取消并拉黑后黑名单应命中沙丘2")
	}

	// 6. 测试只读 MCP 工具与动态 Cron 注册
	mcpResp := p.HandleAction(ctx, &pluginsdk.ActionRequest{Action: "/mcp/status", Method: http.MethodPost, Body: []byte(`{"source_id":"douban"}`)})
	if mcpResp.StatusCode != 200 {
		t.Fatalf("MCP status 工具失败: %+v", mcpResp)
	}
	enabled, nav, crons := p.RuntimeStatus(ctx)
	if !enabled || len(nav) != 1 || len(crons) != 1 || crons[0].ID != "RankSubscribe_douban" {
		t.Fatalf("RuntimeStatus 动态侧边栏与 Cron 不符: enabled=%v nav=%+v crons=%+v", enabled, nav, crons)
	}

	// 7. 测试规则跨源导入拦截
	badImport := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Action: "/rules/import",
		Method: http.MethodPost,
		Body:   []byte(`{"source_id":"douban","mode":"append","bundle":{"source_id":"maoyan","rules":[]}}`),
	})
	if badImport.StatusCode != http.StatusBadRequest {
		t.Fatalf("跨源规则导入应返回 400 拒绝，实际 %d", badImport.StatusCode)
	}
}

func TestLibraryGuardFailClosedPartialSkipBudgetAndDryRun(t *testing.T) {
	ctx := context.Background()
	host := newMockUDSHost(t)

	host.candidates["新番A"] = pluginsdk.MediaCandidate{
		Title: "新番A", Year: "2026", Type: "电视剧", TMDBID: 50001, DoubanID: "d_a",
		Seasons: map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
	}
	host.candidates["新番B"] = pluginsdk.MediaCandidate{
		Title: "新番B", Year: "2026", Type: "电视剧", TMDBID: 50002, DoubanID: "d_b",
		Seasons: map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
	}
	host.candidates["电影C"] = pluginsdk.MediaCandidate{
		Title: "电影C", Year: "2026", Type: "电影", TMDBID: 50003, DoubanID: "d_c",
	}
	host.candidates["电影D"] = pluginsdk.MediaCandidate{
		Title: "电影D", Year: "2026", Type: "电影", TMDBID: 50004, DoubanID: "d_d",
	}
	// 新番A 在媒体库中已有前 6 集（未全集）
	host.libPartial[50001] = []int{1, 2, 3, 4, 5, 6}

	fakeHTTP := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(200)
			_, _ = rec.WriteString(`{"subject_collection_items":[
				{"id":"d_a","title":"新番A","type":"tv","year":"2026","rating":{"value":8.5}},
				{"id":"d_b","title":"新番B","type":"tv","year":"2026","rating":{"value":8.5}},
				{"id":"d_c","title":"电影C","type":"movie","year":"2026","rating":{"value":8.5}},
				{"id":"d_d","title":"电影D","type":"movie","year":"2026","rating":{"value":8.5}}
			]}`)
			return rec.Result(), nil
		}),
	}

	p := NewPlugin()
	p.testHTTP = fakeHTTP
	cfg := DefaultConfig()
	cfg.Global.Enabled = true
	cfg.Global.RequireLibraryCheck = true
	cfg.Global.SkipPartialLibrary = true
	cfg.Global.MaxSubscribePerRun = 2
	dbSrc := cfg.Sources[SourceDouban]
	dbSrc.Enabled = true
	dbSrc.Rules = []RankRule{{ID: "r1", Name: "防爆订测试榜", Enabled: true, BoardKey: "movie_hot", Limit: 10}}
	cfg.Sources[SourceDouban] = dbSrc
	if _, err := p.Init(ctx, host.hostClient, pluginsdk.InitRequest{Config: cfg.toConfigMap()}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	// 场景 1：媒体库未连接且本地快照为空（Verified=false）-> 必须 Fail-Closed 熔断中止，0 新增订阅！
	host.mu.Lock()
	host.libVerified = false
	host.mu.Unlock()

	res1, err := p.runSourcesWithOptions(ctx, SourceDouban, true, RunPipelineOptions{})
	if err != nil {
		t.Fatalf("runSources error: %v", err)
	}
	if res1["success"] != false || res1["subscribed_count"] != 0 {
		t.Fatalf("媒体库不可用时必须熔断中止且 0 订阅，实际=%+v", res1)
	}
	host.mu.Lock()
	if len(host.addedReqs) != 0 {
		t.Fatalf("媒体库不可用时严禁调用 AddSubscribe，实际=%+v", host.addedReqs)
	}
	host.libVerified = true
	host.mu.Unlock()

	// 场景 2：演习试跑（DryRun=true）-> 完整走媒体库核验与上限计算，绝不实际创建订阅、不写账本！
	dryRes, err := p.runSourcesWithOptions(ctx, SourceDouban, true, RunPipelineOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run error: %v", err)
	}
	if dryRes["dry_run"] != true || dryRes["subscribed_count"] != 2 {
		t.Fatalf("演习试跑期望预计新增 2 项（跳过部分入库新番A、预算上限拦截电影D），实际=%+v", dryRes)
	}
	host.mu.Lock()
	if len(host.addedReqs) != 0 {
		t.Fatalf("演习试跑严禁调用 AddSubscribe，实际=%+v", host.addedReqs)
	}
	host.mu.Unlock()
	if len(p.store.ListHistory()) != 1 {
		// 仅保留场景 1 熔断时写的 1 条错误记录，演习试跑不得新增历史
		t.Fatalf("演习试跑不得写入历史，实际历史条数=%d", len(p.store.ListHistory()))
	}

	// 场景 3：正式运行 -> 新番A 因媒体库已有 6 集跳过；新番B & 电影C 订阅成功；电影D 因达单次上限 2 被截断为 filtered！
	res3, err := p.runSourcesWithOptions(ctx, SourceDouban, true, RunPipelineOptions{})
	if err != nil {
		t.Fatalf("formal run error: %v", err)
	}
	if res3["subscribed_count"] != 2 {
		t.Fatalf("期望新增订阅 2 项（触发单次上限保护），实际=%+v", res3)
	}
	byTitle := map[string]HistoryRecord{}
	for _, r := range p.store.ListHistory() {
		byTitle[r.Title] = r
	}
	if byTitle["新番A"].Status != StatusLibraryExists {
		t.Fatalf("媒体库已有部分集且 SkipPartialLibrary=true 应记 library_exists，实际=%+v", byTitle["新番A"])
	}
	if byTitle["电影D"].Status != StatusFiltered {
		t.Fatalf("超出单次上限应记 filtered 暂停下单，实际=%+v", byTitle["电影D"])
	}
}

func TestSaveConfigRejectsNegativeBudgetAndInvalidCron(t *testing.T) {
	ctx := context.Background()
	host := newMockUDSHost(t)
	p := NewPlugin()
	initCfg := DefaultConfig()
	if _, err := p.Init(ctx, host.hostClient, pluginsdk.InitRequest{Config: initCfg.toConfigMap()}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	badPayloads := []struct {
		name string
		body string
	}{
		{"negative_max_subscribe_per_run", `{"global":{"max_subscribe_per_run":-5}}`},
		{"negative_history_retention", `{"global":{"history_retention":-1}}`},
		{"bogus_source_cron", `{"sources":{"douban":{"enabled":true,"cron":"bogus"}}}`},
		{"six_field_source_cron", `{"sources":{"maoyan":{"enabled":false,"cron":"0 0 8 * * *"}}}`},
		{"empty_cron_on_enabled_source", `{"sources":{"bangumi":{"enabled":true,"cron":""}}}`},
		{"unknown_source_id", `{"sources":{"evil_src":{"enabled":true,"cron":"0 8 * * *"}}}`},
		{"negative_rule_limit", `{"sources":{"douban":{"cron":"0 8 * * *","rules":[{"id":"r1","limit":-10}]}}}`},
		{"negative_rule_min_vote", `{"sources":{"douban":{"cron":"0 8 * * *","rules":[{"id":"r1","min_vote":-1}]}}}`},
		{"out_of_range_rule_min_vote", `{"sources":{"douban":{"cron":"0 8 * * *","rules":[{"id":"r1","min_vote":11}]}}}`},
		{"negative_sleep_sec", `{"sources":{"douban":{"cron":"0 8 * * *","sleep_min_sec":-2}}}`},
	}

	for _, tc := range badPayloads {
		resp := p.HandleAction(ctx, &pluginsdk.ActionRequest{
			Action: "/config",
			Method: http.MethodPost,
			Body:   []byte(tc.body),
		})
		if resp == nil || resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("[%s] 非法配置 POST /config 必须返回 HTTP 400，实际 resp=%+v", tc.name, resp)
		}
		if p.getConfig().Global.MaxSubscribePerRun != initCfg.Global.MaxSubscribePerRun ||
			p.getConfig().Sources[SourceDouban].Cron != initCfg.Sources[SourceDouban].Cron {
			t.Fatalf("[%s] 非法配置被拒后严禁覆盖内存配置", tc.name)
		}
		host.mu.Lock()
		savedLen := len(host.cfg)
		host.mu.Unlock()
		if savedLen != 0 {
			t.Fatalf("[%s] 非法配置严禁调用宿主 ConfigSave 落盘", tc.name)
		}
	}

	// 合法配置正常返回 200 并持久化
	okResp := p.HandleAction(ctx, &pluginsdk.ActionRequest{
		Action: "/config",
		Method: http.MethodPost,
		Body:   []byte(`{"global":{"max_subscribe_per_run":5},"sources":{"douban":{"enabled":false,"cron":"30 7 * * 1-5"}}}`),
	})
	if okResp == nil || okResp.StatusCode != http.StatusOK {
		t.Fatalf("合法配置 POST /config 应返回 200，实际 %+v", okResp)
	}
	if p.getConfig().Global.MaxSubscribePerRun != 5 || p.getConfig().Sources[SourceDouban].Cron != "30 7 * * 1-5" {
		t.Fatalf("合法配置未生效: %+v", p.getConfig())
	}
}
