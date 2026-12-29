package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue534_TMDBClientEpisodeGroupCalendarWithLanguageAndValidation(t *testing.T) {
	ctx := context.Background()
	const fakeAPIKey = "0123456789abcdef0123456789abcdef"

	var zhCalls atomic.Int32
	var jaCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/episode_group/5e9f63150020110018a0c7f2":
			lang := r.URL.Query().Get("language")
			if lang == "ja-JP" {
				jaCalls.Add(1)
			} else {
				zhCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "5e9f63150020110018a0c7f2",
				"name":        "DVD 分篇 (" + lang + ")",
				"description": "按光盘收录顺序分组",
				"groups": []map[string]any{
					{
						"order": 2,
						"name":  "第二篇",
						"episodes": []map[string]any{
							{"id": 5022, "show_id": 53401, "order": 1, "season_number": 1, "episode_number": 4, "name": "二篇二话", "air_date": "2025-02-09", "runtime": 24},
							{"id": 5021, "show_id": 53401, "order": 0, "season_number": 1, "episode_number": 3, "name": "二篇一话 (" + lang + ")", "air_date": "2025-02-02", "runtime": 24},
						},
					},
					{
						"order": 1,
						"name":  "第一篇",
						"episodes": []map[string]any{
							{"id": 5011, "show_id": 53401, "order": 0, "season_number": 1, "episode_number": 1, "name": "序章上", "air_date": "2025-01-05", "runtime": 24},
							{"id": 5012, "show_id": 53401, "order": 0, "season_number": 1, "episode_number": 2, "name": "序章下", "air_date": "2025-01-12", "runtime": 24},
						},
					},
				},
			})
		case "/tv/episode_group/missing-group":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 34, "status_message": "not found"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: fakeAPIKey,
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	// 1. 默认语言拉取 + 缓存复用 + 稳定排序 + 同 order 合并 + 分组名/ShowID 保留
	cal, err := cli.GetEpisodeGroupCalendarWithLanguage(ctx, " 5e9f63150020110018a0c7f2 ", "")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendarWithLanguage failed: %v", err)
	}
	if cal.ShowID != 53401 || len(cal.Seasons) != 2 || len(cal.Episodes) != 3 {
		t.Fatalf("unexpected group calendar: %+v", cal)
	}
	if cal.Seasons[0].Season != 1 || cal.Seasons[0].Name != "第一篇" || cal.Seasons[0].AirDate != "2025-01-05" || len(cal.Seasons[0].Episodes) != 1 {
		t.Fatalf("unexpected season 1: %+v", cal.Seasons[0])
	}
	if cal.Seasons[0].Episodes[0].Episode != 1 || cal.Seasons[0].Episodes[0].Name != "序章上 / 序章下" || cal.Seasons[0].Episodes[0].Runtime != 48 {
		t.Fatalf("unexpected merged episode in season 1: %+v", cal.Seasons[0].Episodes[0])
	}
	if cal.Seasons[1].Season != 2 || cal.Seasons[1].Name != "第二篇" || len(cal.Seasons[1].Episodes) != 2 {
		t.Fatalf("unexpected season 2: %+v", cal.Seasons[1])
	}
	if cal.Seasons[1].Episodes[0].Episode != 1 || cal.Seasons[1].Episodes[0].AirDate != "2025-02-02" || cal.Seasons[1].Episodes[1].Episode != 2 || cal.Seasons[1].Episodes[1].AirDate != "2025-02-09" {
		t.Fatalf("unexpected season 2 episodes order: %+v", cal.Seasons[1].Episodes)
	}

	// 兼容旧方法 GetEpisodeGroupCalendar 且命中同一份缓存
	flatEps, err := cli.GetEpisodeGroupCalendar(ctx, "5e9f63150020110018a0c7f2")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendar failed: %v", err)
	}
	if len(flatEps) != 3 || zhCalls.Load() != 1 {
		t.Fatalf("expected cache reuse with 1 zh upstream call and 3 episodes, calls=%d len=%d", zhCalls.Load(), len(flatEps))
	}

	// 2. 指定 language=ja-JP 走独立缓存键
	jaCal, err := cli.GetEpisodeGroupCalendarWithLanguage(ctx, "5e9f63150020110018a0c7f2", "ja-JP")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendarWithLanguage(ja-JP) failed: %v", err)
	}
	if jaCalls.Load() != 1 || !strings.Contains(jaCal.Seasons[1].Episodes[0].Name, "ja-JP") {
		t.Fatalf("expected ja-JP override, calls=%d ep=%+v", jaCalls.Load(), jaCal.Seasons[1].Episodes[0])
	}

	// 3. 分组不存在返回明确错误，绝不静默吞掉
	if _, err := cli.GetEpisodeGroupCalendarWithLanguage(ctx, "missing-group", ""); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 error for missing group, got %v", err)
	}

	// 4. 非法 groupID 拒绝（防路径穿越/注入）
	for _, bad := range []string{
		"",
		"   ",
		"../tv/1",
		"grp/evil",
		"grp?api_key=1",
		"grp#frag",
		"grp space",
		"-leading-dash",
		"_leading_under",
		strings.Repeat("a", 65),
	} {
		if _, err := cli.GetEpisodeGroupCalendarWithLanguage(ctx, bad, ""); err == nil {
			t.Fatalf("expected validation error for bad groupID %q", bad)
		}
	}
}
