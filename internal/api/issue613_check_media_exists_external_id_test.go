package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue613StubMetadataGateway struct {
	details map[string]*domain.MediaInfo
	delay   time.Duration
}

func (g *issue613StubMetadataGateway) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue613StubMetadataGateway) RecognizeMedia(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue613StubMetadataGateway) GetMediaDetail(ctx context.Context, source, mediaID string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if g.delay > 0 {
		select {
		case <-time.After(g.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if info, ok := g.details[source+":"+mediaID]; ok && info != nil {
		cp := *info
		return &cp, nil
	}
	return nil, nil
}

func (g *issue613StubMetadataGateway) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue613StubMetadataGateway) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue613StubMetadataGateway) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue613_CheckMediaExistsExternalIDExactAntiCrossMatchAndConversion(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue613_adapter.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-emby", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case "/emby/Users/u-emby/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "emby-lib-movies", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
					{"Id": "emby-lib-anime", "Name": "动画", "Type": "CollectionFolder", "CollectionType": "tvshows"},
					{"Id": "emby-lib-wrong", "Name": "错误库", "Type": "CollectionFolder", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u-emby/Items":
			prov := r.URL.Query().Get("AnyProviderIdEquals")
			search := r.URL.Query().Get("SearchTerm")
			switch prov {
			case "douban.36902212":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-douban",
							"ParentId":       "emby-lib-movies",
							"Type":           "Movie",
							"Name":           "豆瓣直连片",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Douban": "36902212"},
						},
					},
				})
				return
			case "anilist.154587":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-anilist",
							"ParentId":       "emby-lib-anime",
							"Type":           "Series",
							"Name":           "AniList直连番",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"AniList": "154587"},
						},
					},
				})
				return
			case "tmdb.209867":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-converted",
							"ParentId":       "emby-lib-anime",
							"Type":           "Series",
							"Name":           "换算命中番剧",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "209867"},
						},
					},
				})
				return
			case "tmdb.693134":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m-history-mapped",
							"ParentId":       "emby-lib-movies",
							"Type":           "Movie",
							"Name":           "整理历史换算片",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "693134"},
						},
					},
				})
				return
			}
			if search == "某动画" {
				// 复现 Issue #613：媒体库里只有同名异作品（Tmdb=999999）
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv-wrong",
							"ParentId":       "emby-lib-wrong",
							"Type":           "Series",
							"Name":           "某动画",
							"ProductionYear": 2024,
							"ProviderIds":    map[string]string{"Tmdb": "999999"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Shows/tv-anilist/Episodes", "/emby/Shows/tv-converted/Episodes", "/emby/Shows/tv-wrong/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "e1", "ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
					{"Id": "e2", "ParentIndexNumber": 1, "IndexNumber": 2, "LocationType": "FileSystem"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{"id": "emby-prod", "name": "Emby主服", "type": "emby", "enabled": true, "config": map[string]any{"host": embySrv.URL, "apikey": "test-key"}},
	}); err != nil {
		t.Fatalf("SetConfig MediaServers failed: %v", err)
	}

	msMgr := mediaserver.NewManager(0, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "Emby主服",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  "test-key",
		Enabled: true,
	}); err != nil {
		t.Fatalf("register emby failed: %v", err)
	}
	defer func() { _ = msMgr.Close(ctx) }()

	// 写入一条本地 transferhistory 映射（douban:888001 -> tmdb:693134）用于验证零外网快路
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, doubanid, media_source, media_id, status, date)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, "/dl/x.mkv", "/lib/x.mkv", "电影", "整理历史换算片", "2024", 693134, "888001", "douban", "888001", true, nowStr); err != nil {
		t.Fatalf("insert transferhistory failed: %v", err)
	}

	metaGW := &issue613StubMetadataGateway{
		details: map[string]*domain.MediaInfo{
			"bangumi:505050": {
				Title:     "换算命中番剧",
				Type:      domain.MediaTypeTV,
				TMDBID:    209867,
				BangumiID: 505050,
			},
		},
	}
	mc := chain.NewMediaChain(nil, metaGW)
	adapter := &pluginMediaPresenceAdapter{
		db:         database,
		ms:         msMgr,
		mediaChain: mc,
	}

	// 1. Douban 直接命中 Emby ProviderId，返回精准 Locations
	resDouban, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "movie",
		MediaSource: "douban",
		MediaID:     "36902212",
		Title:       "豆瓣直连片",
		Year:        "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists douban failed: %v", err)
	}
	if !resDouban.Exists || !resDouban.MovieExists || resDouban.ServerID != "emby-prod" || !slices.Equal(resDouban.LibraryIDs, []string{"emby-lib-movies"}) {
		t.Fatalf("douban 精确命中结果异常: %+v", resDouban)
	}

	// 2. AniList 直接命中 Emby ProviderId（使用 source:id 前缀），返回精准 Locations 与季集
	resAni, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		MediaType: "tv",
		MediaID:   "anilist:154587",
		Title:     "AniList直连番",
		Year:      "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists anilist failed: %v", err)
	}
	if !resAni.Exists || !slices.Equal(resAni.SeasonEpisodes[1], []int{1, 2}) || resAni.ServerID != "emby-prod" || !slices.Equal(resAni.LibraryIDs, []string{"emby-lib-anime"}) {
		t.Fatalf("anilist 精确命中结果异常: %+v", resAni)
	}

	// 3. Issue #613 复现：bangumi:424242 无 TMDB 换算结果，库内仅有同名异作品（Tmdb=999999）-> 绝不误判 exists/Locations
	resCross, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaType:   "tv",
		MediaSource: "bangumi",
		MediaID:     "424242",
		Title:       "某动画",
		Year:        "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists cross-match failed: %v", err)
	}
	if resCross.Exists || resCross.MovieExists || len(resCross.SeasonEpisodes) != 0 || len(resCross.Locations) != 0 || resCross.ServerID != "" {
		t.Fatalf("同名异作品必须被防串台拦截且不返回错误 Locations，实际=%+v", resCross)
	}

	// 4. Emby 仅存 TMDB=209867（无 Bangumi ProviderId）：通过宿主 MediaChain 换算后自动复查命中正确动画库
	resConverted, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaSource: "bangumi",
		MediaID:     "505050",
		Title:       "换算命中番剧",
		Year:        "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists converted failed: %v", err)
	}
	if !resConverted.Exists || !slices.Equal(resConverted.SeasonEpisodes[1], []int{1, 2}) || resConverted.ServerID != "emby-prod" || !slices.Equal(resConverted.LibraryIDs, []string{"emby-lib-anime"}) {
		t.Fatalf("经宿主身份换算后应精准命中 emby-lib-anime，实际=%+v", resConverted)
	}

	// 5. 本地 transferhistory 映射快路：douban:888001 自动补齐 tmdb:693134 命中 Emby（无需外网 MediaChain）
	adapterNoChain := &pluginMediaPresenceAdapter{db: database, ms: msMgr}
	resHistoryMap, err := adapterNoChain.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "movie",
		MediaSource: "douban",
		MediaID:     "888001",
		Title:       "整理历史换算片",
		Year:        "2024",
	})
	if err != nil {
		t.Fatalf("CheckMediaExists history fast-path failed: %v", err)
	}
	if !resHistoryMap.Exists || !resHistoryMap.MovieExists || !slices.Equal(resHistoryMap.LibraryIDs, []string{"emby-lib-movies"}) {
		t.Fatalf("本地整理历史映射快路应精准命中 emby-lib-movies，实际=%+v", resHistoryMap)
	}

	// 6. 纯标题查询（无外部身份）仍向后兼容命中 Emby 条目
	resTitleOnly, err := adapterNoChain.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:  "tv",
		Title: "某动画",
		Year:  "2024",
	})
	if err != nil || !resTitleOnly.Exists || !slices.Equal(resTitleOnly.LibraryIDs, []string{"emby-lib-wrong"}) {
		t.Fatalf("纯标题查询应保持向后兼容: res=%+v err=%v", resTitleOnly, err)
	}
}

func TestIssue613_CheckMediaExistsOfflineSnapshotAntiCrossMatchAndConversion(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue613_offline.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:     "Emby",
			Library:    "动画",
			ItemID:     "snap-wrong",
			ItemType:   "电视剧",
			Title:      "离线同名番",
			Year:       "2024",
			TMDBID:     999999,
			SeasonInfo: map[int][]int{1: {1}},
		},
		{
			Server:     "Emby",
			Library:    "动画",
			ItemID:     "snap-target",
			ItemType:   "电视剧",
			Title:      "离线换算番",
			Year:       "2024",
			TMDBID:     314159,
			SeasonInfo: map[int][]int{1: {1, 2, 3}},
		},
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "snap-douban",
			ItemType: "电影",
			Title:    "离线豆瓣片",
			Year:     "2024",
			Note:     `{"ext_ids":{"douban":"36902212"}}`,
		},
	}); err != nil {
		t.Fatalf("UpsertMediaServerItems failed: %v", err)
	}

	metaGW := &issue613StubMetadataGateway{
		details: map[string]*domain.MediaInfo{
			"bangumi:606060": {
				Title:     "离线换算番",
				Type:      domain.MediaTypeTV,
				TMDBID:    314159,
				BangumiID: 606060,
			},
		},
	}
	adapter := &pluginMediaPresenceAdapter{
		db:         database,
		mediaChain: chain.NewMediaChain(nil, metaGW),
	}

	// 1. 离线快照防串台：bangumi:111111 绝不误命中 tmdbid=999999 的同名番
	resCross, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaSource: "bangumi",
		MediaID:     "111111",
		Title:       "离线同名番",
		Year:        "2024",
	})
	if err != nil || resCross.Exists || len(resCross.SeasonEpisodes) != 0 {
		t.Fatalf("离线快照同名异作品必须被防串台拦截: res=%+v err=%v", resCross, err)
	}

	// 2. 离线快照经宿主元数据换算命中 tmdbid=314159
	resConv, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaSource: "bangumi",
		MediaID:     "606060",
		Title:       "离线换算番",
		Year:        "2024",
	})
	if err != nil || !resConv.Exists || !slices.Equal(resConv.SeasonEpisodes[1], []int{1, 2, 3}) {
		t.Fatalf("离线快照经宿主换算应精准命中 S01E01-E03: res=%+v err=%v", resConv, err)
	}

	// 3. 离线快照直接命中 note.ext_ids（无标题传入）
	resExt, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "movie",
		MediaSource: "douban",
		MediaID:     "36902212",
	})
	if err != nil || !resExt.Exists || !resExt.MovieExists {
		t.Fatalf("离线快照应直接命中 note.ext_ids douban:36902212: res=%+v err=%v", resExt, err)
	}

	// 4. 近期纯 bangumi 整理记录命中（无 tmdbid）
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, bangumiid, media_source, media_id, seasons, episodes, status, date)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)
	`, "/dl/ep1.mkv", "/lib/ep1.mkv", "电视剧", "近期整理番", "2024", 707070, "bangumi", "707070", "S01", "E01-E04", true, nowStr); err != nil {
		t.Fatalf("insert recent bangumi transferhistory failed: %v", err)
	}
	resRecent, err := adapter.CheckMediaExists(ctx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaSource: "bangumi",
		MediaID:     "707070",
	})
	if err != nil || !resRecent.Exists || !slices.Equal(resRecent.SeasonEpisodes[1], []int{1, 2, 3, 4}) {
		t.Fatalf("近期纯 bangumi 整理记录应精准补全剧集存在性: res=%+v err=%v", resRecent, err)
	}

	// 5. 换算受调用方 ctx 超时控制，不会无限阻塞，超时后安全降级不串台
	slowAdapter := &pluginMediaPresenceAdapter{
		db: database,
		mediaChain: chain.NewMediaChain(nil, &issue613StubMetadataGateway{
			delay: 2 * time.Second,
		}),
	}
	shortCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	resSlow, err := slowAdapter.CheckMediaExists(shortCtx, pluginsdk.MediaExistsRequest{
		Type:        "tv",
		MediaSource: "bangumi",
		MediaID:     "808080",
		Title:       "离线同名番",
		Year:        "2024",
	})
	if time.Since(start) > time.Second {
		t.Fatalf("外部身份换算未遵守 ctx 超时控制，耗时=%v", time.Since(start))
	}
	if err != nil || resSlow.Exists {
		t.Fatalf("超时降级后不应误判同名异作品存在: res=%+v err=%v", resSlow, err)
	}
}
