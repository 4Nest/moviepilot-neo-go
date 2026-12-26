package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func batch2eOpenTestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// TestBatch2ESyncDeletePreservesProtectedCategoryBoundaryDirs 验证 H20-R16-01：
// 同步删除删光某分类最后一个 .strm 后，会回收空影片/季目录，但必须严格保留 ProtectedBoundaryDirs 中的分类边界目录。
func TestBatch2ESyncDeletePreservesProtectedCategoryBoundaryDirs(t *testing.T) {
	ctx := context.Background()
	database := batch2eOpenTestDB(t, "batch2e_boundary.db")

	baseDir := t.TempDir()
	strmRoot := filepath.Join(baseDir, "strm")
	categoryDir := filepath.Join(strmRoot, "电视剧")
	subCategoryDir := filepath.Join(categoryDir, "国产剧")
	customCategoryDir := filepath.Join(strmRoot, "自定义分类")

	showDir := filepath.Join(subCategoryDir, "Show (2024)")
	strmFile := filepath.Join(showDir, "Season 1", "Show.S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(strmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmFile, []byte("https://example.com/redirect/x.strm\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	customMovieDir := filepath.Join(customCategoryDir, "DemoMovie (2025)")
	customStrmFile := filepath.Join(customMovieDir, "DemoMovie.strm")
	if err := os.MkdirAll(customMovieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customStrmFile, []byte("https://example.com/redirect/m.strm\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []domain.StrmRecord{
		{
			StrmPath:     strmFile,
			MediaRelPath: "Show/Season 1/Show.S01E01.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-batch2e-cat-01",
			CloudPath:    "/media/Show/Season 1/Show.S01E01.mkv",
			Source:       "organize",
		},
		{
			StrmPath:     customStrmFile,
			MediaRelPath: "DemoMovie/DemoMovie.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-batch2e-cat-02",
			CloudPath:    "/media/DemoMovie/DemoMovie.mkv",
			Source:       "organize",
		},
	} {
		r := rec
		if err := database.UpsertStrmRecord(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}

	writer := strm.NewWriter(strm.WriterConfig{
		AllowedStrmRoots:      []string{strmRoot},
		ProtectedBoundaryDirs: []string{categoryDir, subCategoryDir, customCategoryDir},
	})
	writer.SetProtectedBoundaryDirs([]string{categoryDir, subCategoryDir, customCategoryDir})

	exec := buildSyncDeleteExecutor(database, nil, nil, writer, baseDir, "", strmRoot, "http://127.0.0.1:3801")

	// 1. 单集 .strm 删除：回收 Season 1 与 Show (2024)，但保留 国产剧 与 电视剧
	if err := exec(ctx, &mediaserver.DeleteConfirmRecord{StrmPath: strmFile}, false); err != nil {
		t.Fatalf("execute sync delete failed: %v", err)
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("空剧集目录 %s 应被回收，实际 err=%v", showDir, err)
	}
	if _, err := os.Stat(subCategoryDir); err != nil {
		t.Fatalf("受保护子分类目录 %s 不得被误删: %v", subCategoryDir, err)
	}
	if _, err := os.Stat(categoryDir); err != nil {
		t.Fatalf("受保护一级分类目录 %s 不得被误删: %v", categoryDir, err)
	}

	// 2. 目录级同步删除：回收 DemoMovie (2025)，但保留通过 ProtectedBoundaryDirs 注入的 自定义分类
	if err := exec(ctx, &mediaserver.DeleteConfirmRecord{StrmPath: customMovieDir}, false); err != nil {
		t.Fatalf("execute dir sync delete failed: %v", err)
	}
	if _, err := os.Stat(customMovieDir); !os.IsNotExist(err) {
		t.Fatalf("空电影目录 %s 应被回收，实际 err=%v", customMovieDir, err)
	}
	if _, err := os.Stat(customCategoryDir); err != nil {
		t.Fatalf("自定义受保护分类目录 %s 不得被误删: %v", customCategoryDir, err)
	}
}

// TestBatch2ELastMediaServerRemovalDoesNotResurrectSnapshot 验证 H20-R16-05：
// 在途 doSyncAllMediaServersToDB 拉取期间若最后一台媒体服被删除/停用，
// 放行在途 HTTP 响应后绝不将已注销服务器的快照复活写回 mediaserveritem。
func TestBatch2ELastMediaServerRemovalDoesNotResurrectSnapshot(t *testing.T) {
	ctx := context.Background()
	database := batch2eOpenTestDB(t, "batch2e_resurrect.db")

	itemsEntered := make(chan struct{})
	itemsRelease := make(chan struct{})
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib1", "Name": "电影", "CollectionType": "movies"}},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			close(itemsEntered)
			<-itemsRelease
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "m-ghost", "Type": "Movie", "Name": "幽灵电影", "ProductionYear": 2025, "ProviderIds": map[string]string{"Tmdb": "888001"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{
			"name":    "LastEmby",
			"type":    "emby",
			"enabled": true,
			"config": map[string]any{
				"host":   embyMock.URL,
				"apikey": "k1",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	loadMediaServersFromDB(ctx, database, msMgr, nil)

	syncDone := make(chan int, 1)
	go func() {
		syncDone <- syncAllMediaServersToDB(ctx, msMgr, database, nil)
	}()
	<-itemsEntered

	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{}); err != nil {
		t.Fatal(err)
	}
	loadMediaServersFromDB(ctx, database, msMgr, nil)
	if len(msMgr.ListClients()) != 0 {
		t.Fatalf("注销最后一台服务器后客户端数应为 0，实际=%d", len(msMgr.ListClients()))
	}
	if _, err := database.ClearMediaServerItems(ctx); err != nil {
		t.Fatal(err)
	}

	close(itemsRelease)
	synced := <-syncDone

	st, err := database.CountMediaServerItemStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if synced != 0 || st.MovieCount != 0 || st.TVCount != 0 {
		t.Fatalf("注销最后一台媒体服后在途同步不得复活快照: synced=%d stats=%+v", synced, st)
	}
}

// TestBatch2EEmptyMediaServerSnapshotPrunesStaleAndProtectsError 验证 H20-R16-06：
// 1) 上游报错或分页异常（Items 空但 TotalRecordCount > 0）时严格 Fail-Closed 保护旧快照不删；
// 2) 上游 HTTP 200 明确返回空库（Items: [], TotalRecordCount: 0, err == nil）时精准清空该服陈旧快照。
func TestBatch2EEmptyMediaServerSnapshotPrunesStaleAndProtectsError(t *testing.T) {
	ctx := context.Background()
	database := batch2eOpenTestDB(t, "batch2e_empty_snapshot.db")

	var mode atomic.Int32 // 0=上游 500，1=分页异常空页(total>0)，2=明确 200 空库(total=0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib1", "Name": "电影", "CollectionType": "movies"}},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"upstream_500"}`))
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 5})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 0})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	const srvName = "emby-batch2e-empty"
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: srvName, Library: "电影", ItemID: "stale-item-1", ItemType: "电影", Title: "已从媒体库删除的电影"},
	}); err != nil {
		t.Fatal(err)
	}

	mgr := mediaserver.NewManager(3*time.Second, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(mediaserver.ServerConfig{
		Name:    srvName,
		Type:    mediaserver.ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "emby-demo-token",
		Enabled: true,
	}); err != nil {
		t.Fatalf("register media server failed: %v", err)
	}

	countRows := func() int {
		var n int
		if err := database.QueryRow(ctx, "SELECT COUNT(*) FROM mediaserveritem WHERE server = ?", srvName).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. 上游 500：Fail-Closed 必须保留旧快照
	mode.Store(0)
	_ = doSyncAllMediaServersToDB(ctx, mgr, database, nil, time.Hour, true)
	if got := countRows(); got != 1 {
		t.Fatalf("上游 500 时必须 Fail-Closed 保留旧快照，实际 rows=%d", got)
	}

	// 2. 分页异常（Items 空但 TotalRecordCount=5）：Fail-Closed 必须保留旧快照
	mode.Store(1)
	_ = doSyncAllMediaServersToDB(ctx, mgr, database, nil, time.Hour, true)
	if got := countRows(); got != 1 {
		t.Fatalf("分页异常空页时必须 Fail-Closed 保留旧快照，实际 rows=%d", got)
	}

	// 3. 请求 200 成功且明确返回空库（TotalRecordCount=0）：清空该服陈旧快照
	mode.Store(2)
	_ = doSyncAllMediaServersToDB(ctx, mgr, database, nil, time.Hour, true)
	if got := countRows(); got != 0 {
		t.Fatalf("200 成功返回空快照后应清空该服陈旧条目，实际 rows=%d", got)
	}

	// 4. 直接调用 PruneMediaServerItemsForServer(nil) 验证空库清空与幂等零写
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: srvName, Library: "电影", ItemID: "stale-item-2", ItemType: "电影", Title: "陈旧电影2"},
	}); err != nil {
		t.Fatal(err)
	}
	pruned, err := database.PruneMediaServerItemsForServer(ctx, srvName, nil)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneMediaServerItemsForServer(nil) 应清空 1 条陈旧记录，实际 pruned=%d err=%v", pruned, err)
	}
	prunedAgain, err := database.PruneMediaServerItemsForServer(ctx, srvName, nil)
	if err != nil || prunedAgain != 0 {
		t.Fatalf("空库二次 PruneMediaServerItemsForServer(nil) 应返回 0，实际 pruned=%d err=%v", prunedAgain, err)
	}
}
