package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestSyncAllMediaServersToDBIssue74AC9EndToEnd(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue74_ac9.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	const totalShows = 120
	var (
		totalHTTPReqs   atomic.Int32
		perShowEpReqs   atomic.Int32
		batchEpReqs     atomic.Int32
		changedShowEp2  atomic.Bool
		injectFault     atomic.Bool
		listDelayMillis atomic.Int32
	)

	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHTTPReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			if injectFault.Load() {
				http.Error(w, "upstream error", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-tv", "Name": "电视剧", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if d := listDelayMillis.Load(); d > 0 {
				time.Sleep(time.Duration(d) * time.Millisecond)
			}
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				batchEpReqs.Add(1)
				eps := make([]map[string]any, 0, totalShows+1)
				for i := 1; i <= totalShows; i++ {
					eps = append(eps, map[string]any{
						"Id":                fmt.Sprintf("ep-%03d-1", i),
						"Type":              "Episode",
						"SeriesId":          fmt.Sprintf("tv-%03d", i),
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
					})
					if i == 1 && changedShowEp2.Load() {
						eps = append(eps, map[string]any{
							"Id":                "ep-001-2",
							"Type":              "Episode",
							"SeriesId":          "tv-001",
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

			items := make([]map[string]any, 0, totalShows)
			for i := 1; i <= totalShows; i++ {
				childCnt := 1
				etag := fmt.Sprintf("etag-%03d-1", i)
				lastAdded := "2026-01-01T00:00:00Z"
				if i == 1 && changedShowEp2.Load() {
					childCnt = 2
					etag = "etag-001-2"
					lastAdded = "2026-01-02T00:00:00Z"
				}
				items = append(items, map[string]any{
					"Id":                 fmt.Sprintf("tv-%03d", i),
					"ParentId":           "lib-tv",
					"Type":               "Series",
					"Name":               fmt.Sprintf("测试剧集 %03d", i),
					"ProductionYear":     2025,
					"ProviderIds":        map[string]string{"Tmdb": fmt.Sprintf("%d", 60000+i)},
					"DateLastMediaAdded": lastAdded,
					"ChildCount":         childCnt,
					"RecursiveItemCount": childCnt,
					"Etag":               etag,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": totalShows,
				"Items":            items,
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/emby/Shows/") && strings.HasSuffix(r.URL.Path, "/Episodes") {
				perShowEpReqs.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"ParentIndexNumber": 1, "IndexNumber": 1}},
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "MockEmby120",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "synthetic-api-key",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 首次全量同步：120 部剧各 1 集，走批量 Episodes，0 次逐剧请求
	synced1 := syncAllMediaServersToDB(ctx, msMgr, database, nil)
	if synced1 != totalShows {
		t.Fatalf("首次同步条数异常: got %d, want %d", synced1, totalShows)
	}
	round1Total := totalHTTPReqs.Load()
	round1PerShow := perShowEpReqs.Load()
	if round1PerShow != 0 {
		t.Fatalf("首次同步逐剧 Episodes 请求应为 0，实际=%d", round1PerShow)
	}
	if round1Total > 10 {
		t.Fatalf("首次同步总 HTTP 请求数应大幅低于 124 次，实际=%d", round1Total)
	}

	// 2. 第二轮同步（未变化）：直接命中指纹复用本地 seasoninfo，0 次批量也 0 次逐剧 Episodes 请求
	totalHTTPReqs.Store(0)
	perShowEpReqs.Store(0)
	batchEpReqs.Store(0)
	synced2 := syncAllMediaServersToDB(ctx, msMgr, database, nil)
	if synced2 != totalShows {
		t.Fatalf("二次同步条数异常: got %d, want %d", synced2, totalShows)
	}
	round2Total := totalHTTPReqs.Load()
	t.Logf("120 shows HTTP requests: round1=%d (perShow=%d), round2=%d (perShow=%d, batch=%d)",
		round1Total, round1PerShow, round2Total, perShowEpReqs.Load(), batchEpReqs.Load())
	if perShowEpReqs.Load() != 0 || batchEpReqs.Load() != 0 {
		t.Fatalf("未变化二次同步不应发起任何 Episodes 请求: perShow=%d batch=%d", perShowEpReqs.Load(), batchEpReqs.Load())
	}
	if round2Total > 5 {
		t.Fatalf("未变化二次同步总 HTTP 请求数应 <=5（对比旧版 123 次），实际=%d", round2Total)
	}

	// 校验数据库内 120 部剧 seasoninfo 完整准确
	st, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st.TVCount != totalShows || st.EpisodeCount != totalShows {
		t.Fatalf("DB 剧集统计异常: got %+v err=%v", st, err)
	}

	// 3. 并发合并验证：5 个 goroutine 同时触发 syncAllMediaServersToDB，应合并为单次执行
	totalHTTPReqs.Store(0)
	listDelayMillis.Store(40)
	var wg sync.WaitGroup
	results := make([]int, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = syncAllMediaServersToDB(ctx, msMgr, database, nil)
		}(i)
	}
	wg.Wait()
	listDelayMillis.Store(0)
	for i, r := range results {
		if r != totalShows {
			t.Fatalf("并发同步第 %d 个返回条数异常: got %d, want %d", i, r, totalShows)
		}
	}
	if got := totalHTTPReqs.Load(); got != round2Total {
		t.Fatalf("并发触发应合并为单次同步（期望请求数=%d），实际请求数=%d", round2Total, got)
	}

	// 4. 剧集新增第 2 集：指纹变更后应刷新 tv-001 的 seasoninfo
	changedShowEp2.Store(true)
	batchEpReqs.Store(0)
	if synced3 := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced3 != totalShows {
		t.Fatalf("增量变更同步条数异常: got %d", synced3)
	}
	if batchEpReqs.Load() != 1 {
		t.Fatalf("指纹变更时应触发 1 次批量 Episodes 刷新，实际=%d", batchEpReqs.Load())
	}
	pres, err := database.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 60001, "", "", "")
	if err != nil || len(pres.SeasonEpisodes[1]) != 2 || pres.SeasonEpisodes[1][1] != 2 {
		t.Fatalf("tv-001 新增第 2 集后 DB seasoninfo 未刷新: %+v err=%v", pres, err)
	}

	// 5. 服务端故障保护：返回 500 时不得清理/误删存量 120 部剧记录
	injectFault.Store(true)
	if syncedErr := syncAllMediaServersToDB(ctx, msMgr, database, nil); syncedErr != 0 {
		t.Fatalf("服务端失败时应返回 0，实际=%d", syncedErr)
	}
	stAfterErr, err := database.CountMediaServerItemStats(ctx)
	if err != nil || stAfterErr.TVCount != totalShows || stAfterErr.EpisodeCount != totalShows+1 {
		t.Fatalf("服务端失败后不得误删存量快照: got %+v err=%v", stAfterErr, err)
	}
	injectFault.Store(false)

	// 6. 定期全量校准路径验证：强制全量校准时仍能完整拉取 Episodes 并收敛
	batchEpReqs.Store(0)
	if syncedFull := syncAllMediaServersToDBWithOptions(ctx, msMgr, database, nil, defaultFullReconcileInterval, true); syncedFull != totalShows {
		t.Fatalf("强制全量校准同步条数异常: got %d", syncedFull)
	}
	if batchEpReqs.Load() != 1 || perShowEpReqs.Load() != 0 {
		t.Fatalf("全量校准应走批量 Episodes（1 次）且 0 次逐剧请求: batch=%d perShow=%d", batchEpReqs.Load(), perShowEpReqs.Load())
	}
}
