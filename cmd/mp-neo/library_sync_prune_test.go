package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestSyncAllMediaServersToDBPrunesDeletedAndProtectsOnTimeout(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sync_prune.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	// 预埋已停用旧服的孤儿残留数据
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: "DeprecatedEmby", ItemID: "old-1", ItemType: "电影", Title: "旧服电影", TMDBID: 777001},
	}); err != nil {
		t.Fatal(err)
	}

	var phase atomic.Int32
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/emby/Users/u1/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib1","Name":"媒体库","CollectionType":"mixed"}]}`))
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case "/emby/Users/u1/Items":
			if phase.Load() == 0 {
				_, _ = w.Write([]byte(`{"TotalRecordCount":2,"Items":[
					{"Id":"m1","Type":"Movie","Name":"电影一","ProductionYear":2024,"ProviderIds":{"Tmdb":"101"}},
					{"Id":"tv1","Type":"Series","Name":"剧集一","ProductionYear":2026,"ProviderIds":{"Tmdb":"201"}}
				]}`))
			} else {
				// 阶段 1/2：电影一已从 Emby 删除，仅剩剧集一
				_, _ = w.Write([]byte(`{"TotalRecordCount":1,"Items":[
					{"Id":"tv1","Type":"Series","Name":"剧集一","ProductionYear":2026,"ProviderIds":{"Tmdb":"201"}}
				]}`))
			}
		case "/emby/Shows/tv1/Episodes":
			if phase.Load() == 2 {
				// 模拟大库拉取季集时触发超时
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			_, _ = w.Write([]byte(`{"Items":[{"ParentIndexNumber":1,"IndexNumber":1},{"ParentIndexNumber":1,"IndexNumber":2},{"ParentIndexNumber":1,"IndexNumber":3}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "ActiveEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 首次全量同步：写入 1 电影 + 1 剧集（3 集），并自动清除已停用服 DeprecatedEmby 的孤儿行
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != 2 {
		t.Fatalf("首次同步条数异常: got %d, want 2", synced)
	}
	st1, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st1.MovieCount != 1 || st1.TVCount != 1 || st1.EpisodeCount != 3 {
		t.Fatalf("首次同步统计异常: got %+v err=%v", st1, err)
	}

	// 2. 删片后再次同步：已删电影 m1 被清理，不再虚高
	phase.Store(1)
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != 1 {
		t.Fatalf("二次同步条数异常: got %d, want 1", synced)
	}
	st2, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st2.MovieCount != 0 || st2.TVCount != 1 || st2.EpisodeCount != 3 {
		t.Fatalf("删片后应实时回落电影数为 0 且保留剧集 3 集: got %+v err=%v", st2, err)
	}

	// 3. 季集拉取超时：ListAllMediaItemsWithSeasons 必须返回错误，绝不写入空季集也不误删存量条目
	phase.Store(2)
	shortCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if synced := syncAllMediaServersToDB(shortCtx, msMgr, database, nil); synced != 0 {
		t.Fatalf("超时同步不应计为成功写入: got %d", synced)
	}
	st3, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st3.TVCount != 1 || st3.EpisodeCount != 3 {
		t.Fatalf("超时后不应丢失原有 3 集季集数据: got %+v err=%v", st3, err)
	}
}
