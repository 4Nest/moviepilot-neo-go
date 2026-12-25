package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
)

// TestIssue339MediaServerExistsSemantics 验证新增片名优先复合索引后，
// GET /api/v1/mediaserver/exists 在各类查询组合与边界场景下的查重语义完全一致。
func TestIssue339MediaServerExistsSemantics(t *testing.T) {
	ctx := context.Background()
	bus := eventbus.New(16)
	defer bus.Close()

	// 不注册外部媒体服，确保全链路仅走本地 mediaserveritem 快照查询
	srv, database, jwtTok, _ := setupMediaServerFixesTestServer(t, nil, bus, nil)
	handler := srv.Handler()

	seed := []db.MediaServerItemRow{
		{Server: "Emby", Library: "Movies", ItemID: "dune-2021", ItemType: "Movie", Title: "Dune", Year: "2021", TMDBID: 438631, Path: "/media/movies/Dune.2021.mkv"},
		{Server: "Emby", Library: "Movies", ItemID: "dune-1984", ItemType: "电影", Title: "Dune", Year: "1984", TMDBID: 841, Path: "/media/movies/Dune.1984.mkv"},
		{Server: "Emby", Library: "Movies", ItemID: "clash-movie", ItemType: "Movie", Title: "ClashTitle", Year: "2024", TMDBID: 77001, Path: "/media/movies/Clash.2024.mkv"},
		{Server: "Emby", Library: "TV", ItemID: "clash-tv", ItemType: "Series", Title: "ClashTitle", Year: "2024", TMDBID: 77002, Path: "/media/tv/Clash.2024"},
		{Server: "Emby", Library: "TV", ItemID: "tv-only-55555", ItemType: "电视剧", Title: "OnlySeriesTitle", Year: "2023", TMDBID: 55555, Path: "/media/tv/OnlySeries"},
		{Server: "Emby", Library: "Movies", ItemID: "solo-no-year", ItemType: "电影", Title: "SoloUntimed", Year: "", TMDBID: 0, Path: "/media/movies/SoloUntimed.mkv"},
	}
	if err := database.UpsertMediaServerItems(ctx, seed); err != nil {
		t.Fatalf("预置 mediaserveritem 失败: %v", err)
	}

	queryExists := func(params url.Values) map[string]any {
		t.Helper()
		target := "/api/v1/mediaserver/exists"
		if encoded := params.Encode(); encoded != "" {
			target += "?" + encoded
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("GET %s 返回状态码 %d, body=%s", target, rw.Code, rw.Body.String())
		}
		var payload struct {
			Item map[string]any `json:"item"`
		}
		if err := json.Unmarshal(rw.Body.Bytes(), &payload); err != nil {
			t.Fatalf("解析响应失败 (%s): %v, body=%s", target, err, rw.Body.String())
		}
		return payload.Item
	}

	cases := []struct {
		name       string
		params     url.Values
		wantNil    bool
		wantItemID string
	}{
		{
			name:       "same_title_different_year_2021",
			params:     url.Values{"title": {"Dune"}, "year": {"2021"}, "mtype": {"movie"}},
			wantItemID: "dune-2021",
		},
		{
			name:       "same_title_different_year_1984_zh_item_type",
			params:     url.Values{"title": {"Dune"}, "year": {"1984"}, "mtype": {"电影"}},
			wantItemID: "dune-1984",
		},
		{
			name:    "same_title_mismatched_year_must_not_fallback",
			params:  url.Values{"title": {"Dune"}, "year": {"2026"}, "mtype": {"movie"}},
			wantNil: true,
		},
		{
			name:       "same_title_same_year_movie_isolated_from_tv",
			params:     url.Values{"title": {"ClashTitle"}, "year": {"2024"}, "mtype": {"movie"}},
			wantItemID: "clash-movie",
		},
		{
			name:       "same_title_same_year_tv_isolated_from_movie",
			params:     url.Values{"title": {"ClashTitle"}, "year": {"2024"}, "mtype": {"tv"}},
			wantItemID: "clash-tv",
		},
		{
			name:       "no_year_with_movie_type",
			params:     url.Values{"title": {"SoloUntimed"}, "mtype": {"movie"}},
			wantItemID: "solo-no-year",
		},
		{
			name:    "no_year_with_wrong_type_must_not_match",
			params:  url.Values{"title": {"OnlySeriesTitle"}, "mtype": {"movie"}},
			wantNil: true,
		},
		{
			name:       "no_year_with_tv_type",
			params:     url.Values{"title": {"OnlySeriesTitle"}, "mtype": {"电视剧"}},
			wantItemID: "tv-only-55555",
		},
		{
			name:       "no_type_with_year",
			params:     url.Values{"title": {"Dune"}, "year": {"1984"}},
			wantItemID: "dune-1984",
		},
		{
			name:       "title_only_without_year_or_type",
			params:     url.Values{"title": {"SoloUntimed"}},
			wantItemID: "solo-no-year",
		},
		{
			name:    "missing_title_with_year_and_type",
			params:  url.Values{"title": {"MissingTitle"}, "year": {"2026"}, "mtype": {"movie"}},
			wantNil: true,
		},
		{
			name:    "missing_title_only",
			params:  url.Values{"title": {"MissingTitle"}},
			wantNil: true,
		},
		{
			name:    "empty_query_returns_nil",
			params:  url.Values{},
			wantNil: true,
		},
		{
			name:       "tmdbid_takes_priority_even_with_different_title",
			params:     url.Values{"tmdbid": {"438631"}, "title": {"AnotherName"}, "year": {"1999"}, "mtype": {"movie"}},
			wantItemID: "dune-2021",
		},
		{
			name:    "tmdbid_still_isolates_item_type",
			params:  url.Values{"tmdbid": {"55555"}, "title": {"OnlySeriesTitle"}, "mtype": {"movie"}},
			wantNil: true,
		},
		{
			name:       "tmdbid_matches_matching_type",
			params:     url.Values{"tmdbid": {"55555"}, "mtype": {"tv"}},
			wantItemID: "tv-only-55555",
		},
		{
			name:       "tmdbid_without_type_matches_any_type",
			params:     url.Values{"tmdbid": {"55555"}},
			wantItemID: "tv-only-55555",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := queryExists(tc.params)
			if tc.wantNil {
				if item != nil {
					t.Fatalf("期望 item 为 nil，实际=%+v", item)
				}
				return
			}
			if item == nil {
				t.Fatalf("期望命中 item_id=%q，实际返回 nil", tc.wantItemID)
			}
			if gotID, _ := item["id"].(string); gotID != tc.wantItemID {
				t.Fatalf("命中 item_id=%q，期望=%q (item=%+v)", gotID, tc.wantItemID, item)
			}
		})
	}
}
