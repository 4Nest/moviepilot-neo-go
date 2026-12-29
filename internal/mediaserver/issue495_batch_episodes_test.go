package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIssue495_GetLibraryEpisodesBatch_BoundedConcurrencyAndFields(t *testing.T) {
	SetEpisodeVariantPathMatcher(nil)
	t.Cleanup(func() { SetEpisodeVariantPathMatcher(nil) })

	const libCount = 4
	var (
		inFlight      atomic.Int32
		maxInFlight   atomic.Int32
		batchRequests atomic.Int32
		mu            sync.Mutex
		seenQueries   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			views := make([]map[string]any, 0, libCount)
			for i := 1; i <= libCount; i++ {
				views = append(views, map[string]any{
					"Id":             fmt.Sprintf("lib-%d", i),
					"Name":           fmt.Sprintf("TVLib-%d", i),
					"CollectionType": "tvshows",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": views})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			parentID := r.URL.Query().Get("ParentId")
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				batchRequests.Add(1)
				mu.Lock()
				seenQueries = append(seenQueries, r.URL.RawQuery)
				mu.Unlock()
				time.Sleep(40 * time.Millisecond)
				inFlight.Add(-1)

				// 保留多版本衍生变体兼容语义：主 Path 为 [Pure] 但 MediaSources 含正片 -> 必须保留 E01；仅变体 -> 过滤 E02
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{
							"Type":              "Episode",
							"SeriesId":          "tv-" + parentID,
							"ParentIndexNumber": 1,
							"IndexNumber":       1,
							"LocationType":      "FileSystem",
							"Path":              "/media/Show/Season 01/Show - S01E01 [Pure].mkv",
							"MediaSources": []map[string]any{
								{"Path": "/media/Show/Season 01/Show - S01E01.mkv"},
							},
						},
						{
							"Type":              "Episode",
							"SeriesId":          "tv-" + parentID,
							"ParentIndexNumber": 1,
							"IndexNumber":       2,
							"LocationType":      "FileSystem",
							"Path":              "/media/Show/Season 01/Show - S01E02 [Pure].mkv",
							"MediaSources": []map[string]any{
								{"Path": "/media/Show/Season 01/Show - S01E02 [Plus].mkv"},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":                 "tv-" + parentID,
						"ParentId":           parentID,
						"Type":               "Series",
						"Name":               "Show " + parentID,
						"ProductionYear":     2025,
						"DateLastMediaAdded": "2026-01-01T00:00:00Z",
						"ChildCount":         1,
						"RecursiveItemCount": 1,
						"Etag":               "etag-" + parentID,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "test-emby-concurrent-libs",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "synthetic-key",
		Enabled: true,
	})

	items, err := cli.ListAllMediaItemsIncremental(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("ListAllMediaItemsIncremental 失败: %v", err)
	}
	if len(items) != libCount {
		t.Fatalf("剧集数量异常: got %d, want %d", len(items), libCount)
	}
	for _, it := range items {
		if !reflect.DeepEqual(it.SeasonInfo[1], []int{1}) {
			t.Fatalf("剧集 %s 季集映射异常（应保留多版本正片 E01 并过滤纯变体 E02）: got %+v", it.ItemID, it.SeasonInfo)
		}
	}
	if batchRequests.Load() != libCount {
		t.Fatalf("批量 Episodes 请求次数异常: got %d, want %d", batchRequests.Load(), libCount)
	}
	peak := maxInFlight.Load()
	if peak < 2 || peak > maxLibraryEpisodesBatchConcurrency {
		t.Fatalf("单服跨库批量并发峰值应为 [2, %d]，实际=%d", maxLibraryEpisodesBatchConcurrency, peak)
	}
	for _, rawQ := range seenQueries {
		if !strings.Contains(rawQ, "EnableImages=false") || !strings.Contains(rawQ, "EnableUserData=false") {
			t.Fatalf("getLibraryEpisodesBatch 应关闭无用 Images/UserData: query=%s", rawQ)
		}
		if !strings.Contains(rawQ, "Fields=Path%2CMediaSources") && !strings.Contains(rawQ, "Fields=Path,MediaSources") {
			t.Fatalf("getLibraryEpisodesBatch 必须保留 Fields=Path,MediaSources: query=%s", rawQ)
		}
	}
}

func TestIssue495_GetLibraryEpisodesBatch_CancelPropagation(t *testing.T) {
	var (
		batchEntered = make(chan struct{}, 2)
		perShowReqs  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-1", "Name": "Lib1", "CollectionType": "tvshows"},
					{"Id": "lib-2", "Name": "Lib2", "CollectionType": "tvshows"},
					{"Id": "lib-3", "Name": "Lib3", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			parentID := r.URL.Query().Get("ParentId")
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				select {
				case batchEntered <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(3 * time.Second):
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "tv-" + parentID, "ParentId": parentID, "Type": "Series", "Name": "Show " + parentID},
				},
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/emby/Shows/") {
				perShowReqs.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "test-emby-cancel",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "synthetic-key",
		Enabled: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-batchEntered
		cancel()
	}()

	_, err := cli.ListAllMediaItemsIncremental(ctx, nil, true)
	if err == nil {
		t.Fatalf("上下文取消时 ListAllMediaItemsIncremental 必须返回错误")
	}
	if perShowReqs.Load() != 0 {
		t.Fatalf("上下文取消时不得降级为逐剧 N+1 请求，实际 perShowReqs=%d", perShowReqs.Load())
	}
}

func TestIssue495_LargeLibrarySmallIncrementalUsesDirectSeriesFetch(t *testing.T) {
	const totalShows = 220
	var (
		batchReqs   atomic.Int32
		perShowReqs atomic.Int32
		changed     atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-big", "Name": "BigTV", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				batchReqs.Add(1)
				eps := make([]map[string]any, 0, totalShows+2)
				for i := 1; i <= totalShows; i++ {
					eps = append(eps, map[string]any{
						"Type":              "Episode",
						"SeriesId":          fmt.Sprintf("tv-%03d", i),
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
					})
					if changed.Load() && i <= 2 {
						eps = append(eps, map[string]any{
							"Type":              "Episode",
							"SeriesId":          fmt.Sprintf("tv-%03d", i),
							"ParentIndexNumber": 1,
							"IndexNumber":       2,
							"LocationType":      "FileSystem",
						})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": len(eps),
					"Items":            eps,
				})
				return
			}
			start := 0
			limit := 200
			_, _ = fmt.Sscanf(r.URL.Query().Get("StartIndex"), "%d", &start)
			_, _ = fmt.Sscanf(r.URL.Query().Get("Limit"), "%d", &limit)
			end := start + limit
			if end > totalShows {
				end = totalShows
			}
			items := make([]map[string]any, 0, max(0, end-start))
			for i := start + 1; i <= end; i++ {
				etag := fmt.Sprintf("etag-%03d-v1", i)
				cc := 1
				if changed.Load() && i <= 2 {
					etag = fmt.Sprintf("etag-%03d-v2", i)
					cc = 2
				}
				items = append(items, map[string]any{
					"Id":                 fmt.Sprintf("tv-%03d", i),
					"ParentId":           "lib-big",
					"Type":               "Series",
					"Name":               fmt.Sprintf("Big Show %03d", i),
					"DateLastMediaAdded": "2026-01-01T00:00:00Z",
					"ChildCount":         cc,
					"RecursiveItemCount": cc,
					"Etag":               etag,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": totalShows,
				"Items":            items,
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/emby/Shows/") && strings.HasSuffix(r.URL.Path, "/Episodes") {
				perShowReqs.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
						{"ParentIndexNumber": 1, "IndexNumber": 2, "LocationType": "FileSystem"},
					},
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "test-emby-large-inc",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "synthetic-key",
		Enabled: true,
	})

	// 1. 首次全量同步建立基线（应走批量 Episodes）
	items1, err := cli.ListAllMediaItemsIncremental(context.Background(), nil, true)
	if err != nil || len(items1) != totalShows {
		t.Fatalf("首次全量失败: len=%d err=%v", len(items1), err)
	}
	if batchReqs.Load() != 1 || perShowReqs.Load() != 0 {
		t.Fatalf("首次全量应走批量模式: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}

	known := make(map[string]MediaSeriesSnapshot, len(items1))
	for _, it := range items1 {
		known[it.ItemID] = MediaSeriesSnapshot{
			Fingerprint: it.SyncFingerprint,
			SeasonInfo:  it.SeasonInfo,
		}
	}

	// 2. 大库（220 部剧）仅 2 部剧更新：增量同步应直查 2 次单剧接口，跳过整库批量 Episodes 扫描
	changed.Store(true)
	batchReqs.Store(0)
	perShowReqs.Store(0)
	items2, err := cli.ListAllMediaItemsIncremental(context.Background(), known, false)
	if err != nil || len(items2) != totalShows {
		t.Fatalf("大库小增量同步失败: len=%d err=%v", len(items2), err)
	}
	if batchReqs.Load() != 0 || perShowReqs.Load() != 2 {
		t.Fatalf("大库仅 2 部剧变更应走 2 次单剧直查而非整库批量: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}
	byID := make(map[string]MediaItem, len(items2))
	for _, it := range items2 {
		byID[it.ItemID] = it
	}
	if !reflect.DeepEqual(byID["tv-001"].SeasonInfo[1], []int{1, 2}) || !reflect.DeepEqual(byID["tv-002"].SeasonInfo[1], []int{1, 2}) {
		t.Fatalf("变更剧集季集未刷新: tv-001=%+v tv-002=%+v", byID["tv-001"].SeasonInfo, byID["tv-002"].SeasonInfo)
	}
	if !reflect.DeepEqual(byID["tv-220"].SeasonInfo[1], []int{1}) {
		t.Fatalf("未变更剧集应复用本地季集: tv-220=%+v", byID["tv-220"].SeasonInfo)
	}

	// 3. 强制全量校准仍应走批量模式
	batchReqs.Store(0)
	perShowReqs.Store(0)
	items3, err := cli.ListAllMediaItemsIncremental(context.Background(), known, true)
	if err != nil || len(items3) != totalShows {
		t.Fatalf("强制全量校准失败: len=%d err=%v", len(items3), err)
	}
	if batchReqs.Load() != 1 || perShowReqs.Load() != 0 {
		t.Fatalf("强制全量校准应走批量模式: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}
}

func TestIssue495_BuildMediaItemNoteJSON_SeriesSyncFingerprint(t *testing.T) {
	tvNote := BuildMediaItemNoteJSON(MediaItem{
		ItemType:        "电视剧",
		Overview:        "测试简介",
		SyncFingerprint: "dla=2026-01-01T00:00:00Z|cc=1|rc=12|etag=e1",
	})
	var parsedTV map[string]any
	if err := json.Unmarshal([]byte(tvNote), &parsedTV); err != nil {
		t.Fatalf("剧集 note 非合法 JSON: %v raw=%s", err, tvNote)
	}
	if parsedTV["sync_fp"] != "dla=2026-01-01T00:00:00Z|cc=1|rc=12|etag=e1" {
		t.Fatalf("剧集 note 缺少或错误写入 sync_fp: %+v", parsedTV)
	}

	movieNote := BuildMediaItemNoteJSON(MediaItem{
		ItemType:        "电影",
		Overview:        "电影简介",
		SyncFingerprint: "dla=2026-01-01T00:00:00Z|cc=0|rc=0|etag=m1",
	})
	var parsedMovie map[string]any
	if err := json.Unmarshal([]byte(movieNote), &parsedMovie); err != nil {
		t.Fatalf("电影 note 非合法 JSON: %v raw=%s", err, movieNote)
	}
	if _, exists := parsedMovie["sync_fp"]; exists {
		t.Fatalf("电影 note 不应写入 sync_fp: %+v", parsedMovie)
	}
}
