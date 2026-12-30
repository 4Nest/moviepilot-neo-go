package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue584_TMDBTVDetailSeasonAirDatesPreAirAndCacheRoundTrip(t *testing.T) {
	ctx := context.Background()
	var (
		tvHits        atomic.Int32
		seasonHits    atomic.Int32
		clearAllDates atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/season/") {
			seasonHits.Add(1)
		}
		switch r.URL.Path {
		case "/tv/58401":
			tvHits.Add(1)
			seasons := []map[string]any{
				{"season_number": 0, "episode_count": 1, "name": "特别篇", "air_date": "2023-01-15"},
				{"season_number": 1, "episode_count": 12, "name": "第 1 季", "air_date": "2022-04-01"},
				// 预播/待开播新季：episode_count 为 0，但已有 air_date
				{"season_number": 2, "episode_count": 0, "name": "第 2 季", "air_date": "2026-07-01"},
				// 未公布开播日期的新季
				{"season_number": 3, "episode_count": 0, "name": "第 3 季", "air_date": ""},
			}
			if clearAllDates.Load() {
				seasons = []map[string]any{
					{"season_number": 1, "episode_count": 12, "name": "第 1 季"},
					{"season_number": 2, "episode_count": 0, "name": "第 2 季"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                58401,
				"name":              "星尘纪元",
				"original_name":     "Stardust Chronicle",
				"first_air_date":    "2022-04-01",
				"status":            "Returning Series",
				"number_of_seasons": 3,
				"seasons":           seasons,
				"external_ids":      map[string]any{"imdb_id": "tt5840001"},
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

	// 1. Full 详情解析逐季 air_date，含 S00 与预播季 S02（episode_count=0），零额外 /season/ 请求
	full, err := cli.GetDetail(ctx, domain.MediaTypeTV, 58401, 0, "")
	if err != nil {
		t.Fatalf("GetDetail TV failed: %v", err)
	}
	if seasonHits.Load() != 0 {
		t.Fatalf("expected 0 extra /season/ HTTP calls, got %d", seasonHits.Load())
	}
	if tvHits.Load() != 1 {
		t.Fatalf("expected 1 /tv/{id} HTTP call, got %d", tvHits.Load())
	}
	if _, ok := full.Media.Seasons[2]; !ok {
		t.Fatalf("expected pre-air season 2 preserved in Media.Seasons, got %+v", full.Media.Seasons)
	}
	if full.Media.Seasons[2] == nil || len(full.Media.Seasons[2]) != 0 {
		t.Fatalf("expected pre-air season 2 empty non-nil slice, got %#v", full.Media.Seasons[2])
	}
	dates, ok := full.Media.Extra["seasons_air_dates"].(map[int]string)
	if !ok {
		t.Fatalf("expected map[int]string seasons_air_dates, got %#v", full.Media.Extra["seasons_air_dates"])
	}
	if dates[0] != "2023-01-15" || dates[1] != "2022-04-01" || dates[2] != "2026-07-01" {
		t.Fatalf("unexpected seasons_air_dates: %+v", dates)
	}
	if _, hasS3 := dates[3]; hasS3 {
		t.Fatalf("season 3 with empty air_date should be omitted, got %+v", dates)
	}

	// 2. 缓存深拷贝隔离：篡改返回对象不得污染缓存，且 Lite 投影完整保留 seasons_air_dates 与预播季
	dates[2] = "1999-01-01"
	full.Media.Seasons[2] = []int{99}

	lite, err := cli.GetDetailLite(ctx, domain.MediaTypeTV, 58401, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite from cache failed: %v", err)
	}
	if tvHits.Load() != 1 {
		t.Fatalf("expected cache hit without extra HTTP call, got %d", tvHits.Load())
	}
	liteDates, ok := lite.Media.Extra["seasons_air_dates"].(map[int]string)
	if !ok || liteDates[2] != "2026-07-01" {
		t.Fatalf("cache isolation violated for seasons_air_dates: %#v", lite.Media.Extra["seasons_air_dates"])
	}
	if eps, exists := lite.Media.Seasons[2]; !exists || len(eps) != 0 {
		t.Fatalf("cache isolation violated for pre-air season 2: exists=%v eps=%#v", exists, eps)
	}

	// 3. JSON 序列化/反序列化 round-trip（模拟持久化缓存）后逐季 air_date 与预播季不丢失
	rawJSON, err := json.Marshal(lite.Media)
	if err != nil {
		t.Fatalf("marshal MediaInfo failed: %v", err)
	}
	var restored domain.MediaInfo
	if err := json.Unmarshal(rawJSON, &restored); err != nil {
		t.Fatalf("unmarshal MediaInfo failed: %v", err)
	}
	if _, exists := restored.Seasons[2]; !exists {
		t.Fatalf("pre-air season 2 lost after JSON round-trip: %+v", restored.Seasons)
	}
	restoredDates, ok := restored.Extra["seasons_air_dates"].(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any seasons_air_dates after JSON round-trip, got %T %#v", restored.Extra["seasons_air_dates"], restored.Extra["seasons_air_dates"])
	}
	if restoredDates["0"] != "2023-01-15" || restoredDates["1"] != "2022-04-01" || restoredDates["2"] != "2026-07-01" {
		t.Fatalf("unexpected restored seasons_air_dates: %+v", restoredDates)
	}
	// 验证 cloneMediaInfo 深拷贝 map[string]string 与 map[string]any 均安全隔离
	restored.Extra["str_map"] = map[string]string{"2": "2026-07-01"}
	clonedRestored := cloneMediaInfo(restored)
	restored.Extra["str_map"].(map[string]string)["2"] = "mutated"
	if clonedRestored.Extra["str_map"].(map[string]string)["2"] != "2026-07-01" {
		t.Fatalf("cloneMediaInfo failed to isolate map[string]string")
	}

	// 4. forceRefresh 后上游清空季开播日期时，必须清理 fullCache 中残留的旧 seasons_air_dates
	clearAllDates.Store(true)
	_, err = cli.getDetailWithOptions(ctx, domain.MediaTypeTV, 58401, 0, "", true, false, true)
	if err != nil {
		t.Fatalf("forceRefresh lite failed: %v", err)
	}
	syncedFull, err := cli.GetDetail(ctx, domain.MediaTypeTV, 58401, 0, "")
	if err != nil {
		t.Fatalf("GetDetail after forceRefresh failed: %v", err)
	}
	if _, exists := syncedFull.Media.Extra["seasons_air_dates"]; exists {
		t.Fatalf("expected stale seasons_air_dates removed from synced fullCache, got %#v", syncedFull.Media.Extra["seasons_air_dates"])
	}
}
