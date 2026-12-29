package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type gy1cU115Mock struct {
	mu           sync.Mutex
	getInfoPaths []string
	deletedFIDs  []string
	filesByPath  map[string]map[string]any
}

func (m *gy1cU115Mock) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.FormValue("path")
			m.mu.Lock()
			m.getInfoPaths = append(m.getInfoPaths, p)
			item := m.filesByPath[p]
			m.mu.Unlock()
			if item == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": false, "code": 430004, "message": "not found",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true, "code": 0, "data": item,
			})
		case "/open/ufile/delete":
			fid := r.FormValue("file_ids")
			m.mu.Lock()
			m.deletedFIDs = append(m.deletedFIDs, fid)
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type gy1cGuangyaMock struct {
	mu           sync.Mutex
	children     map[string][]map[string]any
	deletedBatch [][]string
	failList500  atomic.Bool
}

func (m *gy1cGuangyaMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			if m.failList500.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "upstream unavailable"})
				return
			}
			var body struct {
				ParentID string `json:"parentId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			pid := body.ParentID
			if pid == "" {
				pid = "0"
			}
			m.mu.Lock()
			list := append([]map[string]any{}, m.children[pid]...)
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": len(list), "list": list},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			var body struct {
				FileIDs []string `json:"fileIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.deletedBatch = append(m.deletedBatch, append([]string{}, body.FileIDs...))
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success", "data": map[string]any{"taskId": "gy1c-del-task"},
			})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success", "data": map[string]any{"status": 2},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func gy1cNewBaseEnv(t *testing.T) (context.Context, *db.DB, *strm.Writer, string) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	strmRoot := filepath.Join(base, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(base, "gy1c_sync.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:        domain.PathProjector{CloudRoot: "/gy", StrmRoot: strmRoot},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            database,
	})
	return ctx, database, writer, strmRoot
}

func gy1cNewU115Client(t *testing.T, m *gy1cU115Mock) *cloud115.Client {
	t.Helper()
	srv := m.server(t)
	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic-115-at",
			RefreshToken: "synthetic-115-rt",
		},
	})
	t.Cleanup(cli.Close)
	return cli
}

func gy1cNewGuangyaClient(t *testing.T, m *gy1cGuangyaMock) *cloudguangya.Client {
	t.Helper()
	srv := m.server(t)
	cli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: srv.URL,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		AllowAnyHost:   true,
	})
	cli.SyncCredential(cloudguangya.Credential{
		AccessToken:  "synthetic-gy-at",
		RefreshToken: "synthetic-gy-rt",
		RootID:       "0",
	})
	return cli
}

// TestGY1C_GY02_SyncDeleteFallbackGuangya 回归验证 GY-02：
// 1. 纯光鸭映射兜底必须真正删除光鸭云端文件，绝不静默跳过；
// 2. 双云环境下命中光鸭 cloud_file_cache 时删除光鸭云端文件并清缓存，绝不探测或误删同名 115 文件；
// 3. 本地 .strm URL 携带光鸭别名（如 ?storage=guangyapan 或 /s/guangya/）时精准路由至光鸭，绝不误删同名 115 文件；
// 4. 多云并存且无唯一归属证据时 Fail-Closed 返回错误（严禁默认 u115），保护两端云盘与本地 .strm；
// 5. cloudGuangyaClient == nil 或 GetItemStrict 返回非 NotFound 错误时 Fail-Closed 返回错误，严禁删除本地 .strm。
func TestGY1C_GY02_SyncDeleteFallbackGuangya(t *testing.T) {
	t.Run("mapped_guangya_deletes_cloud_and_strm", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		if err := database.SetConfig(ctx, "Directories", []map[string]any{
			{
				"name":            "光鸭电影",
				"storage":         "local",
				"download_path":   t.TempDir(),
				"library_storage": "guangya",
				"library_path":    "/GuangyaMedia",
				"strm_output_dir": strmRoot,
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}

		gyMock := &gy1cGuangyaMock{
			children: map[string][]map[string]any{
				"0": {
					{"fileId": "gy-dir-media", "parentId": "0", "fileName": "GuangyaMedia", "resType": 2},
				},
				"gy-dir-media": {
					{"fileId": "gy-file-1", "parentId": "gy-dir-media", "fileName": "Demo.mkv", "resType": 1, "fileSize": 1024},
				},
			},
		}
		gyCli := gy1cNewGuangyaClient(t, gyMock)

		strmFile := filepath.Join(strmRoot, "Demo.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/Demo.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := buildSyncDeleteExecutor(database, nil, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", gyCli)
		if err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/GuangyaMedia/Demo.mkv",
		}, true); err != nil {
			t.Fatalf("expected mapped guangya fallback delete to succeed, got %v", err)
		}
		gyMock.mu.Lock()
		deleted := append([][]string(nil), gyMock.deletedBatch...)
		gyMock.mu.Unlock()
		if len(deleted) != 1 || len(deleted[0]) != 1 || deleted[0][0] != "gy-file-1" {
			t.Fatalf("expected guangya file gy-file-1 to be deleted, got %+v", deleted)
		}
		if _, err := os.Stat(strmFile); !os.IsNotExist(err) {
			t.Fatalf("expected local strm removed after cloud delete, stat err=%v", err)
		}
	})

	t.Run("unmapped_guangya_cache_deletes_guangya_not_115", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		u115Mock := &gy1cU115Mock{
			filesByPath: map[string]map[string]any{
				"/SharedPath/Movie.mkv": {
					"file_id":       "115-fid-innocent",
					"file_name":     "Movie.mkv",
					"file_category": "1",
				},
			},
		}
		c115 := gy1cNewU115Client(t, u115Mock)

		gyMock := &gy1cGuangyaMock{
			children: map[string][]map[string]any{
				"0": {
					{"fileId": "gy-dir-shared", "parentId": "0", "fileName": "SharedPath", "resType": 2},
				},
				"gy-dir-shared": {
					{"fileId": "gy-fid-777", "parentId": "gy-dir-shared", "fileName": "Movie.mkv", "resType": 1, "fileSize": 2048},
				},
			},
		}
		gyCli := gy1cNewGuangyaClient(t, gyMock)

		if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug:  "guangya",
			RemoteFileID: "gy-fid-777",
			ParentCID:    "gy-dir-shared",
			CloudPath:    "/SharedPath/Movie.mkv",
			IsDir:        false,
			FileSize:     2048,
		}); err != nil {
			t.Fatal(err)
		}

		strmFile := filepath.Join(strmRoot, "Movie.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/Movie.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := buildSyncDeleteExecutor(database, c115, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", gyCli)
		if err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/SharedPath/Movie.mkv",
		}, true); err != nil {
			t.Fatalf("expected guangya cache fallback delete to succeed, got %v", err)
		}

		u115Mock.mu.Lock()
		u115Probes := append([]string(nil), u115Mock.getInfoPaths...)
		u115Del := append([]string(nil), u115Mock.deletedFIDs...)
		u115Mock.mu.Unlock()
		if len(u115Probes) != 0 || len(u115Del) != 0 {
			t.Fatalf("u115 must not be probed or deleted, probes=%v deleted=%v", u115Probes, u115Del)
		}

		gyMock.mu.Lock()
		gyDel := append([][]string(nil), gyMock.deletedBatch...)
		gyMock.mu.Unlock()
		if len(gyDel) != 1 || len(gyDel[0]) != 1 || gyDel[0][0] != "gy-fid-777" {
			t.Fatalf("expected guangya file gy-fid-777 deleted, got %+v", gyDel)
		}
		if cached, _ := database.GetCloudFileCacheByPath(ctx, "guangya", "/SharedPath/Movie.mkv"); cached != nil {
			t.Fatalf("expected guangya cloud_file_cache cleaned, still got %+v", cached)
		}
	})

	t.Run("url_slug_guangya_alias_outside_mapping_protects_115", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		u115Mock := &gy1cU115Mock{
			filesByPath: map[string]map[string]any{
				"/outside-gy/Movie.mkv": {
					"file_id":       "115-fid-victim",
					"file_name":     "Movie.mkv",
					"file_category": "1",
				},
			},
		}
		c115 := gy1cNewU115Client(t, u115Mock)

		gyMock := &gy1cGuangyaMock{
			children: map[string][]map[string]any{
				"0": {
					{"fileId": "gy-dir-out", "parentId": "0", "fileName": "outside-gy", "resType": 2},
				},
				"gy-dir-out": {
					{"fileId": "gy-fid-out", "parentId": "gy-dir-out", "fileName": "Movie.mkv", "resType": 1, "fileSize": 100},
				},
			},
		}
		gyCli := gy1cNewGuangyaClient(t, gyMock)

		// .strm 使用光鸭别名 storage=guangyapan
		strmFile := filepath.Join(strmRoot, "OutsideMovie.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/Movie.mkv?storage=guangyapan&file_id=gy-fid-out\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := buildSyncDeleteExecutor(database, c115, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", gyCli)
		if err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/outside-gy/Movie.mkv",
		}, true); err != nil {
			t.Fatalf("expected guangyapan alias URL fallback delete to succeed, got %v", err)
		}

		u115Mock.mu.Lock()
		u115Del := append([]string(nil), u115Mock.deletedFIDs...)
		u115Mock.mu.Unlock()
		if len(u115Del) != 0 {
			t.Fatalf("must not cross-cloud delete u115, got %v", u115Del)
		}
		gyMock.mu.Lock()
		gyDel := append([][]string(nil), gyMock.deletedBatch...)
		gyMock.mu.Unlock()
		if len(gyDel) != 1 || len(gyDel[0]) != 1 || gyDel[0][0] != "gy-fid-out" {
			t.Fatalf("expected guangya file gy-fid-out deleted, got %+v", gyDel)
		}
	})

	t.Run("ambiguous_multi_cloud_fail_closed_never_defaults_u115", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		u115Mock := &gy1cU115Mock{
			filesByPath: map[string]map[string]any{
				"/Ambiguous/Movie.mkv": {
					"file_id":       "115-fid-ambig",
					"file_name":     "Movie.mkv",
					"file_category": "1",
				},
			},
		}
		c115 := gy1cNewU115Client(t, u115Mock)

		gyMock := &gy1cGuangyaMock{
			children: map[string][]map[string]any{
				"0": {
					{"fileId": "gy-dir-ambig", "parentId": "0", "fileName": "Ambiguous", "resType": 2},
				},
				"gy-dir-ambig": {
					{"fileId": "gy-fid-ambig", "parentId": "gy-dir-ambig", "fileName": "Movie.mkv", "resType": 1, "fileSize": 100},
				},
			},
		}
		gyCli := gy1cNewGuangyaClient(t, gyMock)

		// .strm 无 storage 线索，无映射、无缓存，双云并存 -> 必须 Fail-Closed
		strmFile := filepath.Join(strmRoot, "Ambiguous.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/Movie.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := buildSyncDeleteExecutor(database, c115, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", gyCli)
		err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/Ambiguous/Movie.mkv",
		}, true)
		if err == nil {
			t.Fatalf("expected Fail-Closed error when multi-cloud ownership is ambiguous, got nil")
		}

		u115Mock.mu.Lock()
		u115Del := append([]string(nil), u115Mock.deletedFIDs...)
		u115Mock.mu.Unlock()
		gyMock.mu.Lock()
		gyDel := append([][]string(nil), gyMock.deletedBatch...)
		gyMock.mu.Unlock()
		if len(u115Del) != 0 || len(gyDel) != 0 {
			t.Fatalf("no cloud must be deleted on ambiguous multi-cloud fallback, u115=%v gy=%v", u115Del, gyDel)
		}
		if _, statErr := os.Stat(strmFile); statErr != nil {
			t.Fatalf("local strm must be preserved on Fail-Closed error, statErr=%v", statErr)
		}
	})

	t.Run("guangya_client_nil_fail_closed_preserves_local_strm", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		if err := database.SetConfig(ctx, "Directories", []map[string]any{
			{
				"name":            "光鸭电影",
				"storage":         "local",
				"download_path":   t.TempDir(),
				"library_storage": "guangya",
				"library_path":    "/GuangyaMedia",
				"strm_output_dir": strmRoot,
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}

		strmFile := filepath.Join(strmRoot, "NilClient.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/gy-file-nil/NilClient.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// cloudGuangyaClient == nil
		exec := buildSyncDeleteExecutor(database, nil, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", nil)
		err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/GuangyaMedia/NilClient.mkv",
		}, true)
		if err == nil {
			t.Fatalf("expected Fail-Closed error when cloudGuangyaClient is nil, got nil")
		}
		if _, statErr := os.Stat(strmFile); statErr != nil {
			t.Fatalf("local strm must NOT be deleted when cloudGuangyaClient is nil, statErr=%v", statErr)
		}
	})

	t.Run("guangya_non_notfound_error_fail_closed_preserves_local_strm", func(t *testing.T) {
		ctx, database, writer, strmRoot := gy1cNewBaseEnv(t)
		gyMock := &gy1cGuangyaMock{}
		gyMock.failList500.Store(true)
		gyCli := gy1cNewGuangyaClient(t, gyMock)

		strmFile := filepath.Join(strmRoot, "Err500.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/gy-file-500/Err500.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := buildSyncDeleteExecutor(database, nil, nil, writer, "", "", strmRoot, "http://127.0.0.1:3801", gyCli)
		err := exec(ctx, &mediaserver.DeleteConfirmRecord{
			StrmPath:  strmFile,
			CloudPath: "/GuangyaMedia/Err500.mkv",
		}, true)
		if err == nil {
			t.Fatalf("expected Fail-Closed error on guangya upstream 500, got nil")
		}
		if _, statErr := os.Stat(strmFile); statErr != nil {
			t.Fatalf("local strm must NOT be deleted on guangya non-NotFound error, statErr=%v", statErr)
		}
	})
}
