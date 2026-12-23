package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func openTestSQLiteForStrmFixes(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "user.db"),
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

// TestR4_04_PartA_WatchRootMatchesTrailingSlashDirCache 回归验证：
// cloud_file_cache 目录以 "/Media/" 尾斜杠落盘时，applyStrmRuntimeConfig 查询 "/Media" 必须成功命中 CID。
func TestR4_04_PartA_WatchRootMatchesTrailingSlashDirCache(t *testing.T) {
	ctx := context.Background()
	database := openTestSQLiteForStrmFixes(t)

	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "1001",
		ParentCID:    "0",
		CloudPath:    "/Media/",
		IsDir:        true,
	}); err != nil {
		t.Fatalf("seed cloud_file_cache failed: %v", err)
	}

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": t.TempDir(),
		"custom_mappings": []map[string]any{
			{
				"storage_slug": "u115",
				"cloud_dir":    "/Media",
				"strm_dir":     filepath.Join(t.TempDir(), "Media"),
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}); err != nil {
		t.Fatalf("save U115StrmConfig failed: %v", err)
	}

	treeSync := cloud115.NewTreeSynchronizer(nil, nil)
	applyStrmRuntimeConfig(ctx, database, t.TempDir(), "http://127.0.0.1:3801", "", nil, nil, treeSync, nil)

	roots := treeSync.WatchRoots()
	if len(roots) != 1 || roots[0].CID != "1001" {
		t.Fatalf("期望 WatchRoot 命中尾斜杠目录缓存 CID=1001，实际=%+v", roots)
	}
}

// TestR4_05_SyncDeleteEmptyTargetsProtectsSharedCloudPathAndFileID 回归验证：
// 当旧确认单对应的 strm_record 已不在表内（len(targets)==0），但同一云端路径或实态 file_id 已被其他有效 .strm 引用时，
// 同步删除必须拦截云端删除，绝不盲删。
func TestR4_05_SyncDeleteEmptyTargetsProtectsSharedCloudPathAndFileID(t *testing.T) {
	ctx := context.Background()
	database := openTestSQLiteForStrmFixes(t)
	strmRoot := t.TempDir()

	activeStrm := filepath.Join(strmRoot, "Movies", "MovieA (2160p).strm")
	if err := os.MkdirAll(filepath.Dir(activeStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeStrm, []byte("http://127.0.0.1:3801/redirect/p/pc_new/MovieA.mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      activeStrm,
		MediaRelPath:  "Movies/MovieA (2160p).mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "fid-brand-new-2",
		PickCode:      "pc_new",
		CloudPath:     "/media/Movies/MovieA.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	var deleteCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/open/folder/get_info"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"file_id":   "fid-brand-new-2",
					"file_name": "MovieA.mkv",
					"pick_code": "pc_new",
					"file_type": "1",
				},
			})
		case strings.Contains(r.URL.Path, "/open/ufile/delete"):
			deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)

	exec := buildSyncDeleteExecutor(database, c115, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801")
	oldStrm := filepath.Join(strmRoot, "Movies", "MovieA (1080p).strm")
	if err := exec(ctx, &mediaserver.DeleteConfirmRecord{
		StrmPath:  oldStrm,
		CloudPath: "/media/Movies/MovieA.mkv",
	}, true); err != nil {
		t.Fatalf("sync_delete 返回意外错误: %v", err)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("R4-05 回归：有效新 STRM 仍引用该云端文件，不应调用云端删除，实际 deleteCalls=%d", deleteCalls.Load())
	}
}

// TestSTRM01_SamePathOverwriteFileIDHealsAndDoesNotDeleteValidStrm 回归验证：
// 云端同路径覆写更换 file_id + pick_code 时，PlayHealth.Heal 应原地原子重建为新凭据，
// Auditor.Run 绝不能当死链删除有效 .strm。
func TestSTRM01_SamePathOverwriteFileIDHealsAndDoesNotDeleteValidStrm(t *testing.T) {
	ctx := context.Background()
	database := openTestSQLiteForStrmFixes(t)
	strmRoot := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/open/folder/get_info"):
			if r.URL.Query().Get("file_id") == "fid_old" {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 430004, "message": "文件不存在"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"file_id":   "fid_new",
					"file_name": "Overwrite.mkv",
					"pick_code": "pc_new",
					"file_type": "1",
					"size":      "1048576",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)

	strmPath := filepath.Join(strmRoot, "Movies", "Overwrite.strm")
	ovRel, _ := domain.NewMediaRelPath("Movies/Overwrite.mkv")
	if _, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:   ovRel,
		TargetStrmPath: strmPath,
		StorageSlug:    "u115",
		RemoteFileID:   "fid_old",
		PickCode:       "pc_old",
		CloudPath:      "/media/Movies/Overwrite.mkv",
		FileSize:       1048576,
		CloudUploaded:  true,
	}); err != nil {
		t.Fatal(err)
	}

	healCheckerEx := newCloudExistenceCheckerEx(database, c115, nil, false)
	playHealth := strm.NewPlayHealthMonitor(writer, database, newCloudExistenceChecker(database, c115, nil, false), 1)
	playHealth.SetCheckerEx(healCheckerEx)

	hres, err := playHealth.Heal(ctx, strmPath)
	if err != nil {
		t.Fatalf("Heal 失败: %v", err)
	}
	if hres == nil || hres.Action != "refreshed_pickcode" || hres.NewPickCode != "pc_new" || hres.NewRemoteFileID != "fid_new" {
		t.Fatalf("期望同路径覆写自愈成功 refreshed_pickcode(fid_new/pc_new)，实际=%+v", hres)
	}

	auditor := strm.NewAuditor(writer, database, proj, strm.DefaultLibraryPartitions, newCloudExistenceChecker(database, c115, nil, true))
	auditor.SetExistenceCheckerEx(newCloudExistenceCheckerEx(database, c115, nil, true))
	auditor.SetCloudBatchChecker(newBatchCloudExistenceChecker(database, c115, nil))
	report, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run 失败: %v", err)
	}
	if report.TotalClean != 0 {
		t.Fatalf("有效覆写 STRM 不应被巡检误删，TotalClean=%d", report.TotalClean)
	}
	raw, err := os.ReadFile(strmPath)
	if err != nil || !strings.Contains(string(raw), "pc_new") {
		t.Fatalf("自愈后 .strm 应存在且包含 pc_new，err=%v content=%q", err, string(raw))
	}
}

// TestWARP09_NeoWarpControllerSanitizesUpstreamURL 回归验证：
// neoWarpController.Status() 必须脱敏 upstream_url 中的凭据与敏感 query 参数。
func TestWARP09_NeoWarpControllerSanitizesUpstreamURL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	rawURL := strings.Replace(upstream.URL, "http://", "http://admin:supersecret@", 1) + "/?api_key=leak123"
	ctrl := newNeoWarpController("sec-warp09", &mockDirectResolver{}, nil, nil, nil)
	if err := ctrl.Start(context.Background(), mediaproxy.Config{
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "emby",
		UpstreamURL: rawURL,
	}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = ctrl.Stop(context.Background()) }()

	gotURL, _ := ctrl.Status()["upstream_url"].(string)
	if strings.Contains(gotURL, "supersecret") || strings.Contains(gotURL, "leak123") {
		t.Fatalf("WARP-09 回归：Status upstream_url 未脱敏: %q", gotURL)
	}
}
