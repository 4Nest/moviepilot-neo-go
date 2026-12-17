package api_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

func TestIssue60_SubscribeCreateDecodesTMDBIDAliasesAndMediaSource(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()

	cases := []struct {
		name    string
		payload map[string]any
		want    int
	}{
		{
			name: "tmdb_id snake_case alias",
			payload: map[string]any{
				"name":    "测试剧集A",
				"type":    "电视剧",
				"season":  1,
				"tmdb_id": 311842,
			},
			want: 311842,
		},
		{
			name: "media_source themoviedb + media_id",
			payload: map[string]any{
				"name":         "测试剧集B",
				"type":         "电视剧",
				"season":       1,
				"media_source": "themoviedb",
				"media_id":     "311843",
			},
			want: 311843,
		},
		{
			name: "mediaid_prefix tmdb + prefixed media_id",
			payload: map[string]any{
				"name":           "测试剧集C",
				"type":           "电视剧",
				"season":         1,
				"mediaid_prefix": "tmdb",
				"media_id":       "tmdb:311844",
			},
			want: 311844,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe/", env.token, tc.payload)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("创建订阅失败: status=%d body=%s", resp.StatusCode, string(body))
			}
			var createRes struct {
				Success bool `json:"success"`
				Data    struct {
					ID int64 `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &createRes); err != nil || createRes.Data.ID <= 0 {
				t.Fatalf("解析创建响应失败: err=%v body=%s", err, string(body))
			}

			getResp, getBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(createRes.Data.ID, 10), env.token, nil)
			if getResp.StatusCode != http.StatusOK {
				t.Fatalf("查询订阅失败: status=%d body=%s", getResp.StatusCode, string(getBody))
			}
			var sub struct {
				TMDBID      int    `json:"tmdbid"`
				MediaSource string `json:"media_source"`
				MediaID     string `json:"media_id"`
			}
			if err := json.Unmarshal(getBody, &sub); err != nil {
				t.Fatalf("解析订阅详情失败: %v", err)
			}
			if sub.TMDBID != tc.want {
				t.Fatalf("预期 tmdbid=%d，实际=%d", tc.want, sub.TMDBID)
			}
			if sub.MediaSource != "themoviedb" || sub.MediaID != strconv.Itoa(tc.want) {
				t.Fatalf("预期 media_source=themoviedb media_id=%d，实际=%q/%q", tc.want, sub.MediaSource, sub.MediaID)
			}
		})
	}
}
