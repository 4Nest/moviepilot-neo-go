package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue592_ManualScrapePublishesSanitizedMediaScrapedDetails(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "issue592_scrape.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	bus := eventbus.New(16)
	defer bus.Close()

	var (
		mu        sync.Mutex
		gotEvents []domain.Event
	)
	unsub := bus.Subscribe(domain.EventMediaScraped, func(_ context.Context, ev domain.Event) {
		mu.Lock()
		gotEvents = append(gotEvents, ev)
		mu.Unlock()
	})
	defer unsub()

	mediaFile := filepath.Join(tmpDir, "Movies", "Interstellar (2014)", "Interstellar (2014).mkv")
	if err := os.MkdirAll(filepath.Dir(mediaFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaFile, []byte("fake-movie"), 0o644); err != nil {
		t.Fatal(err)
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/157336":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             157336,
				"title":          "星际穿越",
				"original_title": "Interstellar",
				"release_date":   "2014-11-05",
				"overview":       "Interstellar journey.",
				"poster_path":    "/interstellar.jpg",
			})
		case "/img/original/interstellar.jpg", "/img/w500/interstellar.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		ImageBaseURL:  tmdbSrv.URL + "/img",
		Language:      "zh-CN",
		HTTPClient:    tmdbSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	t.Cleanup(agg.Close)

	srv := &Server{
		deps: Dependencies{
			DB:       database,
			Bus:      bus,
			Metadata: agg,
			LocalScraper: metadata.NewLocalScraper(metadata.LocalScraperDeps{
				Aggregator:            agg,
				TMDB:                  tmdbCli,
				HTTPClient:            tmdbSrv.Client(),
				AllowPrivateImageURLs: true,
			}),
		},
	}

	reqBody, _ := json.Marshal(map[string]any{
		"path":      mediaFile,
		"storage":   "local",
		"title":     "星际穿越",
		"year":      "2014",
		"type_name": "电影",
		"tmdbid":    157336,
	})
	rec := httptest.NewRecorder()
	srv.handleMediaScrape(rec, httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleMediaScrape 应返回 200，实际=%d body=%s", rec.Code, rec.Body.String())
	}
	var apiResp APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil || !apiResp.Success {
		t.Fatalf("handleMediaScrape 应返回 success=true，body=%s err=%v", rec.Body.String(), err)
	}

	bus.WaitIdle(ctx)
	mu.Lock()
	captured := append([]domain.Event(nil), gotEvents...)
	mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("期望发布 1 条 media.scraped 事件，实际=%d", len(captured))
	}
	raw, _ := json.Marshal(captured[0].Payload)
	var dto pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatalf("反序列化 media.scraped 载荷失败: %v", err)
	}
	if dto.TargetPath != mediaFile || dto.Title != "星际穿越" || dto.Year != "2014" || dto.TMDBID != 157336 {
		t.Fatalf("既有字段不符预期: %+v", dto)
	}
	if dto.MediaSource != "tmdb" || dto.MediaID != "157336" {
		t.Fatalf("规范媒体身份缺失: %+v", dto)
	}
	if len(dto.GeneratedFiles) == 0 {
		t.Fatalf("期望 generated_files 非空: %+v", dto)
	}
	for _, gf := range dto.GeneratedFiles {
		if strings.ContainsAny(gf, `/\`) || strings.Contains(gf, tmpDir) {
			t.Fatalf("generated_files 严禁包含宿主机路径，实际=%q", gf)
		}
	}
	if len(dto.Items) != 1 || dto.Items[0].MediaSource != "tmdb" || dto.Items[0].MediaID != "157336" || dto.Items[0].Title != "星际穿越" {
		t.Fatalf("items 脱敏摘要不符预期: %+v", dto.Items)
	}
}

func TestIssue592_MediaPresenceAdapterEmbyJellyfinLocateLibraries(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue592_presence.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 1. 健康 Emby 服务器：同一部电影命中 2 个媒体库（1 个直接命中 ParentId，1 个经路径前缀命中 4K 库），剧集经 Ancestors 命中动画库
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-emby", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case "/emby/Users/u-emby/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "emby-lib-movies", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
					{"Id": "emby-lib-4k", "Name": "4K电影", "Type": "CollectionFolder", "CollectionType": "movies"},
					{"Id": "emby-lib-anime", "Name": "动画", "Type": "CollectionFolder", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ItemId": "emby-lib-movies", "Name": "电影", "Locations": []string{"/secret/emby/movies"}},
					{"ItemId": "emby-lib-4k", "Name": "4K电影", "Locations": []string{"/secret/emby/movies/4k"}},
				},
			})
		case "/emby/Users/u-emby/Items":
			prov := r.URL.Query().Get("AnyProviderIdEquals")
			switch prov {
			case "tmdb.693134":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-std",
							"ParentId":       "emby-lib-movies",
							"Type":           "Movie",
							"Name":           "沙丘2",
							"ProductionYear": 2024,
							"Path":           "/secret/emby/movies/Dune2/Dune2.mkv",
							"ProviderIds":    map[string]string{"Tmdb": "693134"},
						},
						{
							"Id":             "m-4k",
							"ParentId":       "folder-dune-4k",
							"Type":           "Movie",
							"Name":           "沙丘2",
							"ProductionYear": 2024,
							"Path":           "/secret/emby/movies/4k/Dune2/Dune2.2160p.mkv",
							"ProviderIds":    map[string]string{"Tmdb": "693134"},
						},
					},
				})
			case "tmdb.209867":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-frieren",
							"ParentId":       "folder-anime-sub",
							"Type":           "Series",
							"Name":           "葬送的芙莉莲",
							"ProductionYear": 2023,
							"Path":           "/unmapped/anime/Frieren",
							"ProviderIds":    map[string]string{"Tmdb": "209867"},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
			}
		case "/emby/Shows/tv-frieren/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "ep1", "ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
					{"Id": "ep2", "ParentIndexNumber": 1, "IndexNumber": 2, "LocationType": "FileSystem"},
				},
			})
		case "/emby/Items/tv-frieren/Ancestors":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "folder-anime-sub", "Type": "Folder"},
				{"Id": "emby-lib-anime", "Type": "CollectionFolder"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	// 2. 健康 Jellyfin 服务器：同时命中同一部电影
	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-jf", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case "/Users/u-jf/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "jf-lib-movies", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
				},
			})
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/Users/u-jf/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") == "tmdb.693134" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "jf-m-1",
							"ParentId":       "jf-lib-movies",
							"Type":           "Movie",
							"Name":           "沙丘2",
							"ProductionYear": 2024,
							"Path":           "/secret/jf/movies/Dune2.mkv",
							"ProviderIds":    map[string]string{"Tmdb": "693134"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	// 3. 故障离线的 Emby 服务器（返回 500），验证不拖垮其他健康服务器定位
	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer downSrv.Close()

	// 4. Plex 服务器（仅用于验证非 Emby/Jellyfin 绝不进入库定位 locations）
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "1", "title": "Movies", "type": "movie"},
					},
				},
			})
		case "/library/sections/1/all":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "plex-1",
							"title":     "仅在Plex存在的影片",
							"year":      2022,
							"type":      "movie",
							"Guid":      []map[string]any{{"id": "tmdb://777888"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{"id": "emby-prod", "name": "Emby主服", "type": "emby", "enabled": true, "config": map[string]any{"host": embySrv.URL, "apikey": "secret-emby-api-key-592"}},
		{"id": "jf-prod", "name": "Jellyfin备服", "type": "jellyfin", "enabled": true, "config": map[string]any{"host": jfSrv.URL, "apikey": "secret-jf-api-key-592"}},
		{"id": "emby-offline", "name": "Emby离线服", "type": "emby", "enabled": true, "config": map[string]any{"host": downSrv.URL, "apikey": "secret-down-api-key-592"}},
		{"id": "plex-prod", "name": "Plex服", "type": "plex", "enabled": true, "config": map[string]any{"host": plexSrv.URL, "token": "secret-plex-token-592"}},
	}); err != nil {
		t.Fatalf("SetConfig MediaServers failed: %v", err)
	}

	msMgr := mediaserver.NewManager(0, nil)
	for _, cfg := range []mediaserver.ServerConfig{
		{Name: "Emby主服", Type: mediaserver.ServerTypeEmby, Host: embySrv.URL, APIKey: "secret-emby-api-key-592", Enabled: true},
		{Name: "Jellyfin备服", Type: mediaserver.ServerTypeJellyfin, Host: jfSrv.URL, APIKey: "secret-jf-api-key-592", Enabled: true},
		{Name: "Emby离线服", Type: mediaserver.ServerTypeEmby, Host: downSrv.URL, APIKey: "secret-down-api-key-592", Enabled: true},
		{Name: "Plex服", Type: mediaserver.ServerTypePlex, Host: plexSrv.URL, APIKey: "secret-plex-token-592", Enabled: true},
	} {
		if _, err := msMgr.Register(cfg); err != nil {
			t.Fatalf("msMgr.Register(%s) failed: %v", cfg.Name, err)
		}
	}

	adapter := &pluginMediaPresenceAdapter{db: database, ms: msMgr}
	libAdapter := &pluginMediaServerLibraryAdapter{db: database, ms: msMgr}
	listedServers, err := libAdapter.ListMediaServers(ctx)
	if err != nil {
		t.Fatalf("ListMediaServers failed: %v", err)
	}
	listedIDs := make(map[string]struct{}, len(listedServers))
	for _, s := range listedServers {
		listedIDs[s.ID] = struct{}{}
	}

	// 场景 A：多服 + 多库命中（通过 media_source/media_id/media_type 传入），且离线服不拖垮健康服定位
	mvRes, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		MediaType:   "movie",
		MediaSource: "tmdb",
		MediaID:     "693134",
		Title:       "沙丘2",
		Year:        "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists movie failed: %v", err)
	}
	if !mvRes.Exists || !mvRes.MovieExists || mvRes.QueryFailed {
		t.Fatalf("电影命中状态异常: %+v", mvRes)
	}
	if mvRes.ServerID != "emby-prod" || !slices.Equal(mvRes.LibraryIDs, []string{"emby-lib-4k", "emby-lib-movies"}) {
		t.Fatalf("顶层 server_id/library_ids 不符预期: %+v", mvRes)
	}
	if len(mvRes.Locations) != 2 ||
		mvRes.Locations[0].ServerID != "emby-prod" ||
		!slices.Equal(mvRes.Locations[0].LibraryIDs, []string{"emby-lib-4k", "emby-lib-movies"}) ||
		mvRes.Locations[1].ServerID != "jf-prod" ||
		!slices.Equal(mvRes.Locations[1].LibraryIDs, []string{"jf-lib-movies"}) {
		t.Fatalf("多服 locations 不符预期: %+v", mvRes.Locations)
	}
	for _, loc := range mvRes.Locations {
		if _, ok := listedIDs[loc.ServerID]; !ok {
			t.Fatalf("server_id=%q 必须与 #591 ListMediaServers 返回的 id 一致，实际 listed=%v", loc.ServerID, listedIDs)
		}
	}

	rawMV, _ := json.Marshal(mvRes)
	rawMVStr := string(rawMV)
	for _, leak := range []string{"/secret/", "127.0.0.1", "http://", "secret-emby-api-key-592", "secret-jf-api-key-592", "secret-down-api-key-592", "folder-dune-4k"} {
		if strings.Contains(rawMVStr, leak) {
			t.Fatalf("电影存在性响应泄露敏感内容 %q: %s", leak, rawMVStr)
		}
	}

	// 场景 B：剧集通过 source:id 前缀命中，并经 /Ancestors 解析顶层媒体库 ID
	tvRes, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		MediaType: "tv",
		MediaID:   "tmdb:209867",
		Title:     "葬送的芙莉莲",
		Year:      "2023",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists tv failed: %v", err)
	}
	if !tvRes.Exists || !slices.Equal(tvRes.SeasonEpisodes[1], []int{1, 2}) ||
		tvRes.ServerID != "emby-prod" || !slices.Equal(tvRes.LibraryIDs, []string{"emby-lib-anime"}) {
		t.Fatalf("剧集命中与库定位不符预期: %+v", tvRes)
	}

	// 场景 C：仅 Plex 命中的电影 -> 保持向后兼容 movie_exists=true，但 Emby/Jellyfin 定位必须为空
	plexOnlyRes, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:   "movie",
		TMDBID: 777888,
		Title:  "仅在Plex存在的影片",
		Year:   "2022",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists plex-only failed: %v", err)
	}
	if !plexOnlyRes.MovieExists || !plexOnlyRes.Exists || plexOnlyRes.ServerID != "" || len(plexOnlyRes.LibraryIDs) != 0 || len(plexOnlyRes.Locations) != 0 {
		t.Fatalf("仅 Plex 命中不应混入 Emby/Jellyfin 库定位: %+v", plexOnlyRes)
	}

	// 场景 D：未命中条目 -> exists:false、空 library_ids、空 locations，不报错
	missRes, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "movie",
		MediaSource: "tmdb",
		MediaID:     "9999999",
		Title:       "不存在的影片",
		Year:        "2026",
	})
	if err != nil {
		t.Fatalf("未命中不应返回 error: %v", err)
	}
	if missRes.Exists || missRes.MovieExists || missRes.ServerID != "" || missRes.LibraryIDs == nil || len(missRes.LibraryIDs) != 0 || missRes.Locations == nil || len(missRes.Locations) != 0 {
		t.Fatalf("未命中响应不符预期: %+v", missRes)
	}
}
