package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue570_TMDBTVDetailStatusAndNextLastEpisodeParsing(t *testing.T) {
	ctx := context.Background()
	var ended atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/57001":
			payload := map[string]any{
				"id":                 57001,
				"name":               "星海回响",
				"original_name":      "Starlight Echo",
				"first_air_date":     "2026-01-05",
				"status":             "Returning Series",
				"in_production":      true,
				"number_of_seasons":  1,
				"number_of_episodes": 12,
				"last_episode_to_air": map[string]any{
					"id":             91011,
					"season_number":  1,
					"episode_number": 11,
					"name":           "第十一话",
					"overview":       "<p>倒数第二集简介</p>",
					"air_date":       "2026-03-16",
					"runtime":        24,
					"still_path":     "/still_11.jpg",
					"vote_average":   8.6,
					"episode_type":   "standard",
				},
				"next_episode_to_air": map[string]any{
					"id":             91012,
					"season_number":  1,
					"episode_number": 12,
					"name":           "最终话",
					"overview":       "大结局",
					"air_date":       "2026-03-23",
					"runtime":        26,
					"still_path":     "/still_12.jpg",
					"vote_average":   0,
					"episode_type":   "finale",
				},
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 12, "name": "第 1 季"},
				},
			}
			if ended.Load() {
				payload["status"] = "Ended"
				payload["in_production"] = false
				payload["next_episode_to_air"] = nil
				payload["last_episode_to_air"] = map[string]any{
					"id":             91012,
					"season_number":  1,
					"episode_number": 12,
					"name":           "最终话",
					"air_date":       "2026-03-23",
					"episode_type":   "finale",
				}
			}
			_ = json.NewEncoder(w).Encode(payload)
		case "/tv/57002":
			// 边界空值容错：next_episode_to_air 为 null，last_episode_to_air 为空对象 {}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  57002,
				"name":                "空字段测试剧",
				"first_air_date":      "2026-02-01",
				"status":              "Ended",
				"next_episode_to_air": nil,
				"last_episode_to_air": map[string]any{},
			})
		case "/movie/57003":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           57003,
				"title":        "示例电影",
				"release_date": "2026-01-15",
				"status":       "Released",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	// 1. Full 详情解析 status / next_episode_to_air / last_episode_to_air
	full, err := cli.GetDetail(ctx, domain.MediaTypeTV, 57001, 0, "")
	if err != nil {
		t.Fatalf("GetDetail TV failed: %v", err)
	}
	if full.Status != "Returning Series" || full.Media.Extra["status"] != "Returning Series" {
		t.Fatalf("unexpected status: detail=%q extra=%#v", full.Status, full.Media.Extra["status"])
	}
	if full.NextEpisodeToAir == nil || full.NextEpisodeToAir.TMDBID != 91012 || full.NextEpisodeToAir.Season != 1 || full.NextEpisodeToAir.Episode != 12 || full.NextEpisodeToAir.EpisodeType != "finale" || full.NextEpisodeToAir.AirDate != "2026-03-23" {
		t.Fatalf("unexpected next_episode_to_air: %+v", full.NextEpisodeToAir)
	}
	if full.LastEpisodeToAir == nil || full.LastEpisodeToAir.TMDBID != 91011 || full.LastEpisodeToAir.Episode != 11 || full.LastEpisodeToAir.Overview != "倒数第二集简介" || full.LastEpisodeToAir.EpisodeType != "standard" {
		t.Fatalf("unexpected last_episode_to_air: %+v", full.LastEpisodeToAir)
	}

	// 验证缓存深拷贝隔离：修改返回对象不得污染缓存
	full.NextEpisodeToAir.EpisodeType = "mutated"
	liteFromCache, err := cli.GetDetailLite(ctx, domain.MediaTypeTV, 57001, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite from cache failed: %v", err)
	}
	if liteFromCache.NextEpisodeToAir == nil || liteFromCache.NextEpisodeToAir.EpisodeType != "finale" {
		t.Fatalf("cache isolation violated: %+v", liteFromCache.NextEpisodeToAir)
	}
	extraNext, ok := liteFromCache.Media.Extra["next_episode_to_air"].(*EpisodeAirInfo)
	if !ok || extraNext == nil || extraNext.EpisodeType != "finale" {
		t.Fatalf("expected Media.Extra[next_episode_to_air] preserved in lite clone, got %#v", liteFromCache.Media.Extra["next_episode_to_air"])
	}

	// 2. 强刷后剧集完结，next_episode_to_air 变为 nil 时必须清除 fullCache 中的陈旧字段
	ended.Store(true)
	refreshedLite, err := cli.getDetailWithOptions(ctx, domain.MediaTypeTV, 57001, 0, "", true, false, true)
	if err != nil {
		t.Fatalf("forceRefresh lite failed: %v", err)
	}
	if refreshedLite.Status != "Ended" || refreshedLite.NextEpisodeToAir != nil || refreshedLite.LastEpisodeToAir == nil || refreshedLite.LastEpisodeToAir.Episode != 12 {
		t.Fatalf("unexpected refreshed lite detail: status=%q next=%+v last=%+v", refreshedLite.Status, refreshedLite.NextEpisodeToAir, refreshedLite.LastEpisodeToAir)
	}
	syncedFull, err := cli.GetDetail(ctx, domain.MediaTypeTV, 57001, 0, "")
	if err != nil {
		t.Fatalf("GetDetail after forceRefresh failed: %v", err)
	}
	if syncedFull.Status != "Ended" || syncedFull.NextEpisodeToAir != nil {
		t.Fatalf("expected full cache synced with nil next_episode_to_air, got status=%q next=%+v", syncedFull.Status, syncedFull.NextEpisodeToAir)
	}
	if _, exists := syncedFull.Media.Extra["next_episode_to_air"]; exists {
		t.Fatalf("expected stale next_episode_to_air removed from Media.Extra, got %#v", syncedFull.Media.Extra["next_episode_to_air"])
	}

	// 3. 空值容错（null 与空对象 {} 均解析为 nil）
	nullRes, err := cli.GetDetail(ctx, domain.MediaTypeTV, 57002, 0, "")
	if err != nil {
		t.Fatalf("GetDetail TV null fields failed: %v", err)
	}
	if nullRes.Status != "Ended" || nullRes.NextEpisodeToAir != nil || nullRes.LastEpisodeToAir != nil {
		t.Fatalf("expected nil episodes for null/empty payload, got status=%q next=%+v last=%+v", nullRes.Status, nullRes.NextEpisodeToAir, nullRes.LastEpisodeToAir)
	}

	// 4. 电影条目保留 status，不产生单集摘要
	movieRes, err := cli.GetDetail(ctx, domain.MediaTypeMovie, 57003, 0, "")
	if err != nil {
		t.Fatalf("GetDetail movie failed: %v", err)
	}
	if movieRes.Status != "Released" || movieRes.NextEpisodeToAir != nil || movieRes.LastEpisodeToAir != nil {
		t.Fatalf("unexpected movie detail: status=%q next=%+v last=%+v", movieRes.Status, movieRes.NextEpisodeToAir, movieRes.LastEpisodeToAir)
	}

	// 5. 旧缓存 JSON 反序列化兼容（缺少新字段时不报错）
	var legacyDetail TMDBDetailResult
	if err := json.Unmarshal([]byte(`{"media":{"title":"LegacyShow","tmdb_id":1}}`), &legacyDetail); err != nil {
		t.Fatalf("legacy TMDBDetailResult unmarshal failed: %v", err)
	}
	if legacyDetail.Status != "" || legacyDetail.NextEpisodeToAir != nil || legacyDetail.LastEpisodeToAir != nil {
		t.Fatalf("unexpected legacy detail values: %+v", legacyDetail)
	}
}

func TestIssue570_TMDBSeasonAndEpisodeGroupEpisodeType(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/57010/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第 1 季",
				"air_date":      "2026-01-01",
				"episodes": []map[string]any{
					{"id": 1001, "season_number": 1, "episode_number": 1, "name": "第 1 集", "air_date": "2026-01-01", "episode_type": "standard"},
					{"id": 1002, "season_number": 1, "episode_number": 2, "name": "季中集", "air_date": "2026-01-08", "episode_type": "mid_season"},
					{"id": 1003, "season_number": 1, "episode_number": 3, "name": "季终集", "air_date": "2026-01-15", "episode_type": "finale"},
					{"id": 1004, "season_number": 1, "episode_number": 4, "name": "旧数据无类型", "air_date": "2026-01-22"},
				},
			})
		case "/tv/episode_group/grp570":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "grp570",
				"name": "分篇顺序",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "前半篇",
						"episodes": []map[string]any{
							{"id": 1001, "show_id": 57010, "order": 0, "season_number": 1, "episode_number": 1, "name": "开篇", "air_date": "2026-01-01", "episode_type": "standard"},
							{"id": 1002, "show_id": 57010, "order": 1, "season_number": 1, "episode_number": 2, "name": "季中收官", "air_date": "2026-01-08", "episode_type": "mid_season"},
						},
					},
					{
						"order": 2,
						"name":  "后半篇",
						"episodes": []map[string]any{
							// 同 order 联播合并：standard + finale 应保留 finale
							{"id": 1003, "show_id": 57010, "order": 0, "season_number": 1, "episode_number": 3, "name": "最终回上", "air_date": "2026-01-15", "episode_type": "standard"},
							{"id": 1004, "show_id": 57010, "order": 0, "season_number": 1, "episode_number": 4, "name": "最终回下", "air_date": "2026-01-15", "episode_type": "finale"},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	// 1. 季逐集解析 episode_type
	sc, err := cli.GetSeasonCalendar(ctx, 57010, 1)
	if err != nil {
		t.Fatalf("GetSeasonCalendar failed: %v", err)
	}
	if len(sc.Episodes) != 4 {
		t.Fatalf("expected 4 episodes, got %d", len(sc.Episodes))
	}
	wantTypes := []string{"standard", "mid_season", "finale", ""}
	for i, want := range wantTypes {
		if sc.Episodes[i].EpisodeType != want {
			t.Fatalf("season episode[%d].EpisodeType = %q, want %q", i, sc.Episodes[i].EpisodeType, want)
		}
	}

	// 2. 剧集组解析 episode_type（含 mid_season 与同 order 合并保留 finale）
	grpCal, err := cli.GetEpisodeGroupCalendarWithLanguage(ctx, "grp570", "")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendarWithLanguage failed: %v", err)
	}
	if len(grpCal.Seasons) != 2 || len(grpCal.Episodes) != 3 {
		t.Fatalf("unexpected group calendar: %+v", grpCal)
	}
	if grpCal.Seasons[0].Episodes[0].EpisodeType != "standard" || grpCal.Seasons[0].Episodes[1].EpisodeType != "mid_season" {
		t.Fatalf("unexpected group season 1 episode types: %+v", grpCal.Seasons[0].Episodes)
	}
	if grpCal.Seasons[1].Episodes[0].EpisodeType != "finale" {
		t.Fatalf("expected merged group finale episode_type=finale, got %+v", grpCal.Seasons[1].Episodes[0])
	}
}
