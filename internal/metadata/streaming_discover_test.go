package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestStreamingDiscoverBilibiliTencentMangguoAndFilters(t *testing.T) {
	var biliQuery string
	var tencentReqCount int
	var lastTencentCtx map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/pgc/season/index/result"):
			biliQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"list": []map[string]any{
						{
							"media_id":     28229899,
							"title":        "名侦探柯南（中配）",
							"subTitle":     "真相永远只有一个",
							"index_show":   "更新至1190话",
							"cover":        "http://i0.hdslb.com/bfs/bangumi/test.png",
							"score":        "9.8",
							"release_date": "2026-01-01",
						},
						{
							"media_id": 99999999,
							"title":    "霸道总裁爱上我动态漫",
							"subTitle": "AI漫剧合集",
							"cover":    "http://i0.hdslb.com/bfs/bangumi/short.png",
						},
					},
				},
			})

		case strings.HasPrefix(r.URL.Path, "/pgc/review/user"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"media": map[string]any{
						"title":     "葬送的芙莉莲 第二季",
						"type":      1,
						"type_name": "番剧",
						"cover":     "http://i0.hdslb.com/bfs/bangumi/frieren.png",
						"publish":   map[string]any{"pub_date": "2026-01-10"},
					},
				},
			})

		case strings.HasPrefix(r.URL.Path, "/tencent-rpc"):
			tencentReqCount++
			var body struct {
				PageContext map[string]any `json:"page_context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastTencentCtx = body.PageContext
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"next_page_context": map[string]any{"page_index": "1", "cursor": "tok_p2"},
					"module_list_datas": []map[string]any{
						{
							"module_datas": []map[string]any{
								{
									"item_data_lists": map[string]any{
										"item_datas": []map[string]any{
											{
												"item_id":   "mzc001",
												"item_type": "2",
												"item_params": map[string]any{
													"cid":           "mzc001",
													"title":         "庆余年 第二季",
													"second_title":  "权谋爽剧天花板",
													"main_genre":    "古装",
													"area_name":     "内地",
													"year":          "2024",
													"new_pic_vt":    "http://puui.qpic.cn/vcover/mzc001.jpg",
													"opinion_score": "9.1",
													"leading_actor": "张若昀 李沁",
												},
											},
											{
												"item_id":   "short002",
												"item_type": "2",
												"item_params": map[string]any{
													"cid":          "short002",
													"title":        "闪婚娇妻：战神归来",
													"second_title": "十分剧场",
													"main_genre":   "短剧",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})

		case strings.HasPrefix(r.URL.Path, "/tencent-detail"):
			_, _ = w.Write([]byte(`QZOutputJson={"c":{"title":"[独播]三体","type":2,"year":"2023","pic":"//puui.qpic.cn/santi.jpg"}};`))

		case strings.HasPrefix(r.URL.Path, "/rider/list/pcweb/v3"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"hitDocs": []map[string]any{
						{
							"clipId":     "680001",
							"title":      "国色芳华",
							"story":      "盛唐牡丹匠心成长记",
							"subtitle":   "杨紫,李现",
							"leader":     "杨紫 李现",
							"kind":       []string{"古装", "爱情", "芒果出品"},
							"year":       "2025",
							"img":        "https://2img.hitv.com/test/gshf.jpg",
							"zhihuScore": "8.7",
						},
						{
							"clipId":   "680002",
							"title":    "无名买量微短剧",
							"story":    "无主演信息",
							"subtitle": "",
							"leader":   "",
							"kind":     []string{"都市"},
							"year":     "2026",
						},
					},
				},
			})
		}
	}))
	defer ts.Close()

	cli := NewStreamingDiscoverClient(ts.Client())
	cli.bilibiliBaseURL = ts.URL
	cli.tencentRPCURL = ts.URL + "/tencent-rpc"
	cli.tencentDetailURL = ts.URL + "/tencent-detail"
	cli.mangguoBaseURL = ts.URL

	ctx := context.Background()

	// 1. 哔哩哔哩：过滤 AI 漫剧/动态漫，格式化番剧年份 [2026,2027)
	biliItems, err := cli.DiscoverBilibili(ctx, DiscoverRequest{
		Channel:           "bangumi",
		SortBy:            "2",
		YearRaw:           "2026",
		ExcludeShortDrama: true,
		Page:              1,
		Limit:             30,
	})
	if err != nil {
		t.Fatalf("DiscoverBilibili failed: %v", err)
	}
	if len(biliItems) != 1 || biliItems[0].Title != "名侦探柯南（中配）" {
		t.Fatalf("expected 1 filtered bilibili item, got %+v", biliItems)
	}
	if !strings.Contains(biliQuery, "year=%5B2026%2C2027%29") {
		t.Fatalf("unexpected bilibili year query: %s", biliQuery)
	}
	if biliItems[0].PosterPath != "https://i0.hdslb.com/bfs/bangumi/test.png" {
		t.Fatalf("expected https upgraded poster, got %s", biliItems[0].PosterPath)
	}

	// 2. 腾讯视频：屏蔽短剧频道 + 过滤短剧条目 + 第二页复用 next_page_context
	if blocked, err := cli.DiscoverTencentVideo(ctx, DiscoverRequest{Channel: "110755"}); err != nil || len(blocked) != 0 {
		t.Fatalf("expected blocked channel 110755 to return empty, got len=%d err=%v", len(blocked), err)
	}
	txItems, err := cli.DiscoverTencentVideo(ctx, DiscoverRequest{
		Channel:           "tv",
		SortBy:            "75",
		ExcludeShortDrama: true,
		Page:              1,
		Limit:             30,
	})
	if err != nil {
		t.Fatalf("DiscoverTencentVideo failed: %v", err)
	}
	if len(txItems) != 1 || txItems[0].MediaID != "mzc001" || txItems[0].Season != 2 {
		t.Fatalf("unexpected tencent items: %+v", txItems)
	}
	_, _ = cli.DiscoverTencentVideo(ctx, DiscoverRequest{
		Channel:           "tv",
		SortBy:            "75",
		ExcludeShortDrama: true,
		Page:              2,
		Limit:             30,
	})
	if tencentReqCount != 2 || lastTencentCtx["cursor"] != "tok_p2" {
		t.Fatalf("expected page 2 to reuse cached cursor tok_p2, got count=%d ctx=%+v", tencentReqCount, lastTencentCtx)
	}

	// 3. 芒果TV：过滤电视剧频道缺失主演的买量微短剧
	mgItems, err := cli.DiscoverMangguo(ctx, DiscoverRequest{
		Channel:           "tv",
		SortBy:            "c2",
		ExcludeShortDrama: true,
		Page:              1,
		Limit:             30,
	})
	if err != nil {
		t.Fatalf("DiscoverMangguo failed: %v", err)
	}
	if len(mgItems) != 1 || mgItems[0].Title != "国色芳华" || mgItems[0].Type != domain.MediaTypeTV {
		t.Fatalf("unexpected mangguo items: %+v", mgItems)
	}

	// 4. 详情回查（未命中缓存自动回查 B 站与腾讯视频并清洗标题/季号）
	biliDetail, ok := cli.ResolveItem(ctx, SourceBilibili, "9990001")
	if !ok || biliDetail.CleanTitle != "葬送的芙莉莲" || biliDetail.Season != 2 {
		t.Fatalf("unexpected bilibili detail resolve: ok=%v item=%+v", ok, biliDetail)
	}
	txDetail, ok := cli.ResolveItem(ctx, SourceTencentVideo, "santi001")
	if !ok || txDetail.CleanTitle != "三体" || txDetail.Year != "2023" {
		t.Fatalf("unexpected tencent detail resolve: ok=%v item=%+v", ok, txDetail)
	}
}
