package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue613_EmbyFindMediaPresenceWithExternalProviderIDsAndAntiCrossMatch(t *testing.T) {
	var lastSearchLimit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			prov := r.URL.Query().Get("AnyProviderIdEquals")
			search := r.URL.Query().Get("SearchTerm")
			if search != "" {
				if lim, err := strconv.Atoi(r.URL.Query().Get("Limit")); err == nil {
					lastSearchLimit.Store(int32(lim))
				}
			}
			switch prov {
			case "douban.36902212":
				// 同时返回一条无关条目，验证客户端会严格校验 ProviderIds
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-noise",
							"ParentId":       "lib-other",
							"Type":           "Movie",
							"Name":           "无关影片",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Douban": "11111111"},
						},
						{
							"Id":             "m-douban",
							"ParentId":       "lib-mv",
							"Type":           "Movie",
							"Name":           "豆瓣测试电影",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"douban_id": "36902212"},
						},
					},
				})
				return
			case "bangumi.424242":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-bgm",
							"ParentId":       "lib-anime",
							"Type":           "Series",
							"Name":           "番剧甲",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Bangumi": "424242"},
						},
					},
				})
				return
			case "anilist.154587":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-ani",
							"ParentId":       "lib-anime",
							"Type":           "Series",
							"Name":           "番剧乙",
							"ProductionYear": 2023,
							"ProviderIds":    map[string]string{"AniList": "154587"},
						},
					},
				})
				return
			}

			switch search {
			case "别名番剧":
				// AnyProviderIdEquals=bangumi.777001 未命中，但在 SearchTerm 返回中携带别名键 Bgm=777001 与同名异作品
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-wrong-tmdb",
							"ParentId":       "lib-wrong",
							"Type":           "Series",
							"Name":           "别名番剧",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "999999"},
						},
						{
							"Id":             "tv-bgm-alias",
							"ParentId":       "lib-anime",
							"Type":           "Series",
							"Name":           "别名番剧",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Bgm": "777001"},
						},
					},
				})
				return
			case "同名动画":
				// 仅存在带其他权威 TMDB ID 或不同 Bangumi ID 的同名异作品，必须被防串台拦截
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-other-tmdb",
							"ParentId":       "lib-wrong",
							"Type":           "Series",
							"Name":           "同名动画",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "999999"},
						},
						{
							"Id":             "tv-other-bgm",
							"ParentId":       "lib-wrong-2",
							"Type":           "Series",
							"Name":           "同名动画",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Bangumi": "888888"},
						},
					},
				})
				return
			case "未刮削同名":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-other-tmdb",
							"ParentId":       "lib-wrong",
							"Type":           "Movie",
							"Name":           "未刮削同名",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "888888"},
						},
						{
							"Id":             "m-unscraped",
							"ParentId":       "lib-unscraped",
							"Type":           "Movie",
							"Name":           "未刮削同名",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{},
						},
					},
				})
				return
			case "高频同名电影":
				// 生成 30 条前导近似条目，目标条目排在第 26 条，检验 Limit 放宽后避免截断假阴性
				lim, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
				all := make([]map[string]any, 0, 30)
				for i := 1; i <= 25; i++ {
					all = append(all, map[string]any{
						"Id":             fmt.Sprintf("m-pad-%d", i),
						"ParentId":       "lib-mv",
						"Type":           "Movie",
						"Name":           fmt.Sprintf("高频同名电影 番外%d", i),
						"ProductionYear": 2020,
						"ProviderIds":    map[string]string{"Tmdb": strconv.Itoa(10000 + i)},
					})
				}
				all = append(all, map[string]any{
					"Id":             "m-target-26",
					"ParentId":       "lib-mv",
					"Type":           "Movie",
					"Name":           "高频同名电影",
					"ProductionYear": 2024,
					"ProviderIds":    map[string]string{},
				})
				if lim > 0 && lim < len(all) {
					all = all[:lim]
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": all})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Shows/tv-bgm/Episodes", "/emby/Shows/tv-ani/Episodes", "/emby/Shows/tv-bgm-alias/Episodes", "/emby/Shows/tv-other-tmdb/Episodes", "/emby/Shows/tv-other-bgm/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
					{"ParentIndexNumber": 1, "IndexNumber": 2, "LocationType": "FileSystem"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: srv.URL, APIKey: "test-key", Enabled: true}); err != nil {
		t.Fatalf("注册 Emby 失败: %v", err)
	}
	defer func() { _ = mgr.Close(context.Background()) }()
	ctx := context.Background()

	// 1. Douban 精确匹配（含键名别名 douban_id 并剔除噪声项）
	dbPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "douban", ID: "36902212"},
		Title:      "豆瓣测试电影",
		Year:       "2024",
	})
	if !dbPres.MovieExists || len(dbPres.MatchedItems) != 1 || dbPres.MatchedItems[0].ItemID != "m-douban" {
		t.Fatalf("期望 douban 精确命中 m-douban 且过滤噪声项，实际=%+v", dbPres)
	}

	// 2. Bangumi 精确匹配剧集
	bgmPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeTV,
		ExternalID: ExternalMediaID{Source: "Bangumi", ID: "424242"},
		Title:      "番剧甲",
		Year:       "2024",
	})
	if len(bgmPres.MatchedItems) != 1 || bgmPres.MatchedItems[0].ItemID != "tv-bgm" || !reflect.DeepEqual(bgmPres.SeasonEpisodes[1], []int{1, 2}) {
		t.Fatalf("期望 bangumi 精确命中 tv-bgm 及 S01E01-E02，实际=%+v", bgmPres)
	}

	// 3. AniList 精确匹配（含 source:id 前缀归一化）
	aniPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeTV,
		ExternalID: ExternalMediaID{ID: "anilist:154587"},
		Title:      "番剧乙",
		Year:       "2023",
	})
	if len(aniPres.MatchedItems) != 1 || aniPres.MatchedItems[0].ItemID != "tv-ani" {
		t.Fatalf("期望 anilist 精确命中 tv-ani，实际=%+v", aniPres)
	}

	// 4. AnyProviderIdEquals 未命中时，标题搜索结果内通过别名键 Bgm 精确命中且不混入异片
	aliasPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeTV,
		ExternalID: ExternalMediaID{Source: "bangumi", ID: "777001"},
		Title:      "别名番剧",
		Year:       "2024",
	})
	if len(aliasPres.MatchedItems) != 1 || aliasPres.MatchedItems[0].ItemID != "tv-bgm-alias" {
		t.Fatalf("期望别名键 Bgm 精确命中 tv-bgm-alias，实际=%+v", aliasPres)
	}

	// 5. 同名异作品防串台拦截：携带 bangumi 外部身份但库内仅有其他 Tmdb/Bangumi 条目 -> 绝不误判存在
	crossPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeTV,
		ExternalID: ExternalMediaID{Source: "bangumi", ID: "424243"},
		Title:      "同名动画",
		Year:       "2024",
	})
	if crossPres.MovieExists || len(crossPres.SeasonEpisodes) != 0 || len(crossPres.MatchedItems) != 0 {
		t.Fatalf("携带明确外部身份时严禁把同名异作品误判为已存在，实际=%+v", crossPres)
	}

	// 6. 纯标题查询（不带任何外部身份）向后兼容无回归：仍可命中带 TMDB 的同名条目
	titleOnlyPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:  domain.MediaTypeTV,
		Title: "同名动画",
		Year:  "2024",
	})
	if len(titleOnlyPres.MatchedItems) != 2 || len(titleOnlyPres.SeasonEpisodes[1]) != 2 {
		t.Fatalf("纯标题查询应保持既有兼容行为，实际=%+v", titleOnlyPres)
	}

	// 7. 存在未刮削条目时：仅命中未刮削条目，跳过带其他 TMDB 的同名异作品
	unscrapedPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "douban", ID: "555555"},
		Title:      "未刮削同名",
		Year:       "2024",
	})
	if !unscrapedPres.MovieExists || len(unscrapedPres.MatchedItems) != 1 || unscrapedPres.MatchedItems[0].ItemID != "m-unscraped" {
		t.Fatalf("期望仅命中未刮削条目 m-unscraped 且排除异片，实际=%+v", unscrapedPres)
	}

	// 8. SearchTerm Limit 放宽至 100，第 26 条目标不再因旧 Limit=20 截断导致假阴性
	limitPres := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "douban", ID: "666666"},
		Title:      "高频同名电影",
		Year:       "2024",
	})
	if !limitPres.MovieExists || len(limitPres.MatchedItems) != 1 || limitPres.MatchedItems[0].ItemID != "m-target-26" {
		t.Fatalf("期望放宽 SearchTerm Limit 后命中第 26 条目标，实际=%+v", limitPres)
	}
	if gotLim := lastSearchLimit.Load(); gotLim < 100 {
		t.Fatalf("期望 SearchTerm 请求 Limit >= 100，实际=%d", gotLim)
	}
}

func TestIssue613_ManagerPresenceNegCacheSeparatesExternalIDs(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			reqCount.Add(1)
			if r.URL.Query().Get("AnyProviderIdEquals") == "bangumi.2002" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-2002",
							"ParentId":       "lib-mv",
							"Type":           "Movie",
							"Name":           "缓存隔离测试片",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Bangumi": "2002"},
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
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: srv.URL, APIKey: "test-key", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close(context.Background()) }()
	ctx := context.Background()

	// 先查 bangumi:2001 未命中并写入短时负缓存
	miss := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "bangumi", ID: "2001"},
		Title:      "缓存隔离测试片",
		Year:       "2024",
	})
	if miss.MovieExists {
		t.Fatalf("bangumi:2001 不应命中: %+v", miss)
	}
	before := reqCount.Load()

	// 再次查同标题但不同外部身份 bangumi:2002，绝不得撞上 bangumi:2001 的负缓存
	hit := mgr.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "bangumi", ID: "2002"},
		Title:      "缓存隔离测试片",
		Year:       "2024",
	})
	if !hit.MovieExists || len(hit.MatchedItems) != 1 || hit.MatchedItems[0].ItemID != "m-2002" {
		t.Fatalf("不同外部身份 bangumi:2002 必须穿透负缓存并命中 m-2002，实际=%+v", hit)
	}
	if reqCount.Load() <= before {
		t.Fatalf("期望为 bangumi:2002 发起新的上游查询，请求次数未增长")
	}
}

func TestIssue613_PlexAntiCrossMatchAndBuildNoteExtIDs(t *testing.T) {
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"ratingKey": "plex-other",
							"title":     "同名测试片",
							"year":      2024,
							"type":      "movie",
							"Guid":      []map[string]any{{"id": "tmdb://999999"}},
						},
						{
							"ratingKey": "plex-tvdb",
							"title":     "另一部片",
							"year":      2024,
							"type":      "movie",
							"Guid":      []map[string]any{{"id": "tvdb://54321"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	px := NewPlexClient(ServerConfig{Name: "Plex", Type: ServerTypePlex, Host: plexSrv.URL, APIKey: "token", Enabled: true})
	ctx := context.Background()

	// 1. 携带 douban 外部身份查同名异片（Plex 条目已绑定 tmdb://999999）-> 必须防串台拦截
	cross, err := px.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "douban", ID: "36902212"},
		Title:      "同名测试片",
		Year:       "2024",
	})
	if err != nil {
		t.Fatalf("Plex FindMediaPresenceWithQuery err=%v", err)
	}
	if cross.MovieExists || len(cross.MatchedItems) != 0 {
		t.Fatalf("Plex 携带明确外部身份时不应把不同 TMDB 的同名片误判为存在: %+v", cross)
	}

	// 2. 携带 tvdb 外部身份可直接命中 Plex tvdb://54321
	tvdbHit, err := px.FindMediaPresenceWithQuery(ctx, MediaPresenceQuery{
		Type:       domain.MediaTypeMovie,
		ExternalID: ExternalMediaID{Source: "tvdb", ID: "54321"},
	})
	if err != nil || !tvdbHit.MovieExists || len(tvdbHit.MatchedItems) != 1 || tvdbHit.MatchedItems[0].ItemID != "plex-tvdb" {
		t.Fatalf("Plex 应支持按 tvdb 精确命中: pres=%+v err=%v", tvdbHit, err)
	}

	// 3. BuildMediaItemNoteJSON 仅提取合法 douban/bangumi/anilist 写入 ext_ids；无这些键时不写入 ext_ids
	noteWithExt := BuildMediaItemNoteJSON(MediaItem{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"Tmdb": "123", "Douban": "36902212", "Bgm": "424242", "AniList": "154587"},
	})
	if !strings.Contains(noteWithExt, `"ext_ids"`) || !strings.Contains(noteWithExt, `"douban":"36902212"`) ||
		!strings.Contains(noteWithExt, `"bangumi":"424242"`) || !strings.Contains(noteWithExt, `"anilist":"154587"`) {
		t.Fatalf("BuildMediaItemNoteJSON 未正确写入 ext_ids: %s", noteWithExt)
	}
	noteTMDBOnly := BuildMediaItemNoteJSON(MediaItem{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"Tmdb": "123", "Imdb": "tt0123456"},
	})
	if strings.Contains(noteTMDBOnly, `"ext_ids"`) {
		t.Fatalf("仅含 TMDB/IMDb 时不应写入冗余 ext_ids: %s", noteTMDBOnly)
	}
}
