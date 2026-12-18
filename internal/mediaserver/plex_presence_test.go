package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestPlexFindMediaPresenceAndSyncAndEmbySuffixDedup(t *testing.T) {
	// 1. 模拟 Plex 服务端（sections + includeGuids + allLeaves）
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "plex-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/library/sections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "1", "title": "电影", "type": "movie"},
						{"key": "2", "title": "国漫", "type": "show"},
					},
				},
			})
		case r.URL.Path == "/library/sections/2/all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"totalSize": 1,
					"size":      1,
					"Metadata": []map[string]any{
						{
							"ratingKey":     "888",
							"type":          "show",
							"title":         "凡人修仙传",
							"originalTitle": "A Mortal's Journey",
							"year":          2020,
							"Guid": []map[string]any{
								{"id": "tmdb://106449"},
								{"id": "imdb://tt12748084"},
							},
						},
					},
				},
			})
		case r.URL.Path == "/library/sections/1/all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{"totalSize": 0, "size": 0, "Metadata": []any{}},
			})
		case r.URL.Path == "/library/metadata/888/allLeaves":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{"type": "episode", "parentIndex": 1, "index": 1},
						{"type": "episode", "parentIndex": 1, "index": 18},
						{"type": "episode", "parentIndex": 1, "index": 211},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	mgr := NewManager(time.Second, nil)
	if _, err := mgr.Register(ServerConfig{
		Name:    "PlexMain",
		Type:    ServerTypePlex,
		Host:    plexSrv.URL,
		APIKey:  "plex-secret",
		Enabled: true,
	}); err != nil {
		t.Fatalf("注册 Plex 失败: %v", err)
	}

	pres := mgr.FindMediaPresence(context.Background(), domain.MediaTypeTV, 106449, "", "凡人修仙传", "2020")
	if !pres.QueriedAny {
		t.Fatalf("Manager.FindMediaPresence 未能查询 Plex 实例")
	}
	wantEps := []int{1, 18, 211}
	if !reflect.DeepEqual(pres.SeasonEpisodes[1], wantEps) {
		t.Fatalf("Plex 实时剧集查重季集不匹配: got %v, want %v", pres.SeasonEpisodes[1], wantEps)
	}

	// 全库同步拉取验证
	cli, _ := mgr.GetClient("PlexMain")
	syncer, ok := cli.(MediaLibrarySyncer)
	if !ok {
		t.Fatalf("PlexClient 必须实现 MediaLibrarySyncer")
	}
	items, err := syncer.ListAllMediaItemsWithSeasons(context.Background())
	if err != nil {
		t.Fatalf("Plex ListAllMediaItemsWithSeasons 失败: %v", err)
	}
	if len(items) != 1 || items[0].TMDBID != 106449 || !reflect.DeepEqual(items[0].SeasonInfo[1], wantEps) {
		t.Fatalf("Plex 全库同步条目不符: %+v", items)
	}

	// 2. 验证 Emby Host 末尾已带 `/emby` 时自动去重，不拼 `/emby/emby/...`
	var seenPath string
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		if r.URL.Path == "/emby/Users" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer embySrv.Close()

	ec := NewEmbyClient(ServerConfig{
		Name:    "EmbyDupPrefix",
		Host:    embySrv.URL + "/emby/",
		APIKey:  "k",
		Enabled: true,
	})
	if err := ec.TestConnection(context.Background()); err != nil {
		t.Fatalf("带 /emby 尾缀的 Emby Host 应自动去重并连通成功，实际 err=%v (seenPath=%q)", err, seenPath)
	}
	if strings.Contains(seenPath, "/emby/emby") {
		t.Fatalf("出现了重复的 /emby/emby 路径: %q", seenPath)
	}
}

func TestPlexClientGetLatestItemsUsesRecentlyAdded(t *testing.T) {
	var mu sync.Mutex
	var seenPath string
	var fullLibraryHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPath = r.URL.RequestURI()
		if strings.HasPrefix(r.URL.Path, "/library/sections") {
			fullLibraryHits++
		}
		mu.Unlock()
		if r.URL.Path == "/library/recentlyAdded" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey":           "101",
							"type":                "movie",
							"title":               "Dune: Part Two",
							"year":                2024,
							"librarySectionTitle": "Movies",
							"librarySectionID":    "1",
							"Guid":                []map[string]any{{"id": "tmdb://693134"}},
						},
						{
							"ratingKey":            "202",
							"grandparentRatingKey": "200",
							"grandparentTitle":     "Frieren",
							"type":                 "episode",
							"title":                "Episode 1",
							"year":                 2023,
							"librarySectionTitle":  "Anime",
							"librarySectionID":     "2",
							// 分集级 tmdb://999999 绝不能污染剧集级 TMDBID
							"Guid": []map[string]any{{"id": "tmdb://999999"}},
						},
						{
							// 同剧第 2 集应去重
							"ratingKey":            "203",
							"grandparentRatingKey": "200",
							"grandparentTitle":     "Frieren",
							"type":                 "episode",
							"title":                "Episode 2",
							"year":                 2023,
							"librarySectionTitle":  "Anime",
							"librarySectionID":     "2",
						},
						{
							// 音乐专辑必须被过滤，不可误标为电影
							"ratingKey":           "301",
							"type":                "album",
							"title":               "OST Album",
							"librarySectionTitle": "Music",
							"librarySectionID":    "3",
						},
						{
							// 不在 SyncLibraries 白名单内的媒体库应被跳过
							"ratingKey":           "401",
							"type":                "movie",
							"title":               "Excluded Movie",
							"librarySectionTitle": "Private",
							"librarySectionID":    "4",
						},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	px := NewPlexClient(ServerConfig{
		Name:          "PlexMain",
		Host:          srv.URL,
		APIKey:        "tok",
		Enabled:       true,
		SyncLibraries: []string{"Movies", "Anime"},
	})
	items, err := px.GetLatestItems(context.Background(), 20)
	if err != nil {
		t.Fatalf("Plex GetLatestItems 失败: %v", err)
	}
	mu.Lock()
	gotPath := seenPath
	gotFull := fullLibraryHits
	mu.Unlock()
	if gotFull != 0 || !strings.HasPrefix(gotPath, "/library/recentlyAdded?") {
		t.Fatalf("Plex GetLatestItems 应走轻量 /library/recentlyAdded 而非全库拉取: seen=%q fullHits=%d", gotPath, gotFull)
	}
	if len(items) != 2 {
		t.Fatalf("期望去重并过滤非视频与未同步媒体库后剩 2 条，实际=%d (%+v)", len(items), items)
	}
	if items[0].TMDBID != 693134 || items[1].ItemID != "200" || items[1].Title != "Frieren" || items[1].TMDBID != 0 {
		t.Fatalf("Plex GetLatestItems 解析或分集 GUID 隔离异常: %+v", items)
	}
}

func TestPlexFindMediaPresenceSingleflightAndSectionsCache(t *testing.T) {
	var (
		mu          sync.Mutex
		sectionHits int
		allItemHits int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			sectionHits++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "1", "title": "Movies", "type": "movie"},
					},
				},
			})
		case "/library/sections/1/all":
			time.Sleep(40 * time.Millisecond)
			mu.Lock()
			allItemHits++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"totalSize": 2,
					"size":      2,
					"Metadata": []map[string]any{
						{
							"ratingKey": "m1",
							"type":      "movie",
							"title":     "Dune",
							"year":      2021,
							"Guid":      []map[string]any{{"id": "tmdb://438631"}, {"id": "imdb://tt1160419"}},
						},
						{
							"ratingKey": "m2",
							"type":      "movie",
							"title":     "Arrival",
							"year":      2016,
							"Guid":      []map[string]any{{"id": "tmdb://329865"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	px := NewPlexClient(ServerConfig{
		Name:    "PlexSF",
		Host:    srv.URL,
		APIKey:  "tok",
		Enabled: true,
	})

	// 8 路并发冷启 FindMediaPresence：/library/sections 与 /library/sections/1/all 各只应发 1 次 HTTP
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tmdb := 438631
			if idx%2 == 1 {
				tmdb = 329865
			}
			pres, err := px.FindMediaPresence(context.Background(), domain.MediaTypeMovie, tmdb, "", "", "")
			if err != nil {
				errs <- err
				return
			}
			if !pres.MovieExists {
				errs <- context.DeadlineExceeded
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发 Plex FindMediaPresence 失败: %v", err)
	}

	// 再串行查一次 IMDb 索引命中：也必须全部命中缓存，不增加 HTTP 次数
	presIMDB, err := px.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 0, "TT1160419", "", "")
	if err != nil || !presIMDB.MovieExists {
		t.Fatalf("Plex IMDb O(1) 索引命中失败: pres=%+v err=%v", presIMDB, err)
	}

	mu.Lock()
	gotSec := sectionHits
	gotAll := allItemHits
	mu.Unlock()
	if gotSec != 1 || gotAll != 1 {
		t.Fatalf("Plex singleflight + sections 缓存应将 9 次查询合并为 1+1 次 HTTP，实际 sections=%d all=%d", gotSec, gotAll)
	}
}

func TestPlexFindMediaPresencePropagatesOutageErrorsWhenSectionsCached(t *testing.T) {
	var failSectionsAll bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "1", "title": "Movies", "type": "movie"},
					},
				},
			})
		case "/library/sections/1/all":
			mu.Lock()
			fail := failSectionsAll
			mu.Unlock()
			if fail {
				http.Error(w, "plex unavailable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{"totalSize": 0, "size": 0, "Metadata": []any{}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	px := NewPlexClient(ServerConfig{
		Name:    "PlexOutage",
		Host:    srv.URL,
		APIKey:  "tok",
		Enabled: true,
	})
	// 先预热 /library/sections 5m 缓存
	if _, err := px.getSectionsCached(context.Background()); err != nil {
		t.Fatalf("预热 sections 缓存失败: %v", err)
	}
	// 随后模拟 Plex 分区请求故障：FindMediaPresence 必须向上返回错误，绝不能返回 QueriedAny=true, MovieExists=false 的假阴性！
	mu.Lock()
	failSectionsAll = true
	mu.Unlock()
	pres, err := px.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 693134, "", "Dune", "2024")
	if err == nil || pres.QueriedAny {
		t.Fatalf("sections 缓存命中但分区拉取失败时必须返回错误且 QueriedAny=false，实际 pres=%+v err=%v", pres, err)
	}
}
