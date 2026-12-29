package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type gy1cMoveCall struct {
	FileIDs  []string `json:"fileIds"`
	ParentID string   `json:"parentId"`
}

type gy1cGuangyaAPIMock struct {
	mu          sync.Mutex
	children    map[string][]map[string]any
	moves       []gy1cMoveCall
	deletes     [][]string
	renameCalls []map[string]string
}

func newGY1CGuangyaAPIMock() *gy1cGuangyaAPIMock {
	return &gy1cGuangyaAPIMock{children: make(map[string][]map[string]any)}
}

func (m *gy1cGuangyaAPIMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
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
		case "/nd.bizuserres.s/v1/file/move_file":
			var body gy1cMoveCall
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.moves = append(m.moves, body)
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success", "data": map[string]any{"taskId": "task-move-gy1c"},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			var body struct {
				FileIDs []string `json:"fileIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.deletes = append(m.deletes, append([]string{}, body.FileIDs...))
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success", "data": map[string]any{"taskId": "task-del-gy1c"},
			})
		case "/nd.bizuserres.s/v1/file/rename":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.renameCalls = append(m.renameCalls, body)
			fid := body["fileId"]
			newName := body["fileName"]
			for pid, items := range m.children {
				for idx := range items {
					if items[idx]["fileId"] == fid {
						cp := make(map[string]any, len(items[idx]))
						for k, v := range items[idx] {
							cp[k] = v
						}
						cp["fileName"] = newName
						m.children[pid][idx] = cp
					}
				}
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success", "data": map[string]any{"status": 2},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "msg": "unknown endpoint"})
		}
	})
}

func (m *gy1cGuangyaAPIMock) moveSnapshot() []gy1cMoveCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]gy1cMoveCall(nil), m.moves...)
}

func (m *gy1cGuangyaAPIMock) renameSnapshot() []map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]string(nil), m.renameCalls...)
}

func gy1cSetupGuangya(t *testing.T, mock *gy1cGuangyaAPIMock, rootID string) *cloudguangya.Client {
	t.Helper()
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)
	cli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: srv.URL,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		AllowAnyHost:   true,
	})
	cli.SyncCredential(cloudguangya.Credential{
		AccessToken:  "gy1c-test-at",
		RefreshToken: "gy1c-test-rt",
		RootID:       rootID,
	})
	return cli
}

func gy1cOpenDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gy1c.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func gy1cDoReq(handler func(http.ResponseWriter, *http.Request), method, target string, payload any) *httptest.ResponseRecorder {
	var body bytes.Buffer
	if payload != nil {
		_ = json.NewEncoder(&body).Encode(payload)
	}
	req := httptest.NewRequest(method, target, &body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// TestGY1C_GY33_GuangyaRecursiveRenameByFileIDPreservesAndMigratesStrm 回归验证 GY-33：
//  1. 仅传 fileid（冷缓存、无 path）对光鸭目录发起 recursive=true 重命名时，先在线解析真实父路径，
//     重命名后精准迁移 .strm 与 strm_record，绝不伪造根路径误删有效 .strm；
//  2. 无法解析真实路径的目录开启 recursive=true 时 Fail-Closed 拒绝，严禁用 "/" 伪造路径批量删除。
func TestGY1C_GY33_GuangyaRecursiveRenameByFileIDPreservesAndMigratesStrm(t *testing.T) {
	t.Run("cold_cache_fileid_only_resolves_real_path_and_migrates_strm", func(t *testing.T) {
		ctx := context.Background()
		mock := newGY1CGuangyaAPIMock()
		mock.children["0"] = []map[string]any{
			{"fileId": "gy-root-media", "parentId": "0", "fileName": "GuangyaMedia", "resType": 2},
		}
		mock.children["gy-root-media"] = []map[string]any{
			{"fileId": "dir-show-1", "parentId": "gy-root-media", "fileName": "Show.2024", "resType": 2},
		}
		mock.children["dir-show-1"] = []map[string]any{
			{"fileId": "file-ep1", "parentId": "dir-show-1", "fileName": "Show.2024.S01E01.1080p.WEB-DL.mkv", "resType": 1, "fileSize": 2048},
		}

		gyCli := gy1cSetupGuangya(t, mock, "")
		database := gy1cOpenDB(t)
		strmRoot := t.TempDir()

		if err := database.SetConfig(ctx, "Directories", []map[string]any{
			{
				"name":            "光鸭剧集",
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
		if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
			t.Fatal(err)
		}

		oldStrmFile := filepath.Join(strmRoot, "Show.2024", "Show.2024.S01E01.1080p.WEB-DL.strm")
		if err := os.MkdirAll(filepath.Dir(oldStrmFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(oldStrmFile, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/file-ep1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      oldStrmFile,
			MediaRelPath:  "Show.2024/Show.2024.S01E01.1080p.WEB-DL.mkv",
			StorageSlug:   "guangya",
			RemoteFileID:  "file-ep1",
			CloudPath:     "/GuangyaMedia/Show.2024/Show.2024.S01E01.1080p.WEB-DL.mkv",
			FileSize:      2048,
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		writer := strm.NewWriter(strm.WriterConfig{
			Projector: domain.PathProjector{
				LocalRoot: strmRoot,
				CloudRoot: "/GuangyaMedia",
				StrmRoot:  strmRoot,
			},
			RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
			SigningSecret:    "gy1c_secret",
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)

		srv := NewServer(Dependencies{
			DB:                     database,
			CloudGuangya:           gyCli,
			StrmWriter:             writer,
			DefaultStrmRoot:        strmRoot,
			DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		})

		rec := gy1cDoReq(srv.handleStorageRename, http.MethodPost, "/api/v1/storage/rename", map[string]any{
			"storage":   "guangya",
			"fileid":    "dir-show-1",
			"type":      "dir",
			"new_name":  "Show (2024)",
			"recursive": true,
		})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
			t.Fatalf("expected rename success, got status=%d body=%s", rec.Code, rec.Body.String())
		}

		// 验证 strm_record 与本地 .strm 文件仍存在且已正确迁移到 /GuangyaMedia/Show (2024)/... 下
		recs, err := database.ListStrmsByRemoteFileID(ctx, "guangya", "file-ep1")
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != 1 {
			t.Fatalf("expected 1 preserved/migrated strm_record for file-ep1, got %+v", recs)
		}
		if !strings.HasPrefix(recs[0].CloudPath, "/GuangyaMedia/Show (2024)/") {
			t.Fatalf("expected CloudPath migrated under /GuangyaMedia/Show (2024)/, got %q", recs[0].CloudPath)
		}
		if _, err := os.Stat(recs[0].StrmPath); err != nil {
			t.Fatalf("expected migrated local .strm file to exist at %s, err=%v", recs[0].StrmPath, err)
		}
	})

	t.Run("unresolvable_fileid_fail_closed_preserves_strm", func(t *testing.T) {
		ctx := context.Background()
		mock := newGY1CGuangyaAPIMock()
		mock.children["0"] = []map[string]any{}

		gyCli := gy1cSetupGuangya(t, mock, "0")
		database := gy1cOpenDB(t)
		strmRoot := t.TempDir()

		if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
			t.Fatal(err)
		}
		strmFile := filepath.Join(strmRoot, "Keep.strm")
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/file-keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      strmFile,
			MediaRelPath:  "Keep.mkv",
			StorageSlug:   "guangya",
			RemoteFileID:  "file-keep",
			CloudPath:     "/GuangyaMedia/GhostDir/Keep.mkv",
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/GuangyaMedia", StrmRoot: strmRoot},
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)

		srv := NewServer(Dependencies{
			DB:              database,
			CloudGuangya:    gyCli,
			StrmWriter:      writer,
			DefaultStrmRoot: strmRoot,
		})

		rec := gy1cDoReq(srv.handleStorageRename, http.MethodPost, "/api/v1/storage/rename", map[string]any{
			"storage":   "guangya",
			"fileid":    "dir-ghost-unknown",
			"type":      "dir",
			"new_name":  "RenamedGhost",
			"recursive": true,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 Fail-Closed for unresolvable recursive rename, got status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(mock.renameSnapshot()) != 0 {
			t.Fatalf("must not call cloud rename when recursive dir path is unresolved, got %+v", mock.renameSnapshot())
		}
		if _, err := os.Stat(strmFile); err != nil {
			t.Fatalf("local strm must be preserved, err=%v", err)
		}
	})
}

// TestGY1C_GY34_GuangyaDeleteCrossCloudProtectsU115AndU139Strm 回归验证 GY-34：
// 共享 StrmDir 时删除光鸭同名路径文件，绝不跨云误删归属 u115 或 u139 的 .strm 与 strm_record；
// 同时仍正常清理归属 guangya 自身的 .strm 与 strm_record。
func TestGY1C_GY34_GuangyaDeleteCrossCloudProtectsU115AndU139Strm(t *testing.T) {
	ctx := context.Background()
	mock := newGY1CGuangyaAPIMock()
	mock.children["0"] = []map[string]any{
		{"fileId": "gy-d-media", "parentId": "0", "fileName": "media", "resType": 2},
	}
	mock.children["gy-d-media"] = []map[string]any{
		{"fileId": "gy-d-movies", "parentId": "gy-d-media", "fileName": "Movies", "resType": 2},
	}
	mock.children["gy-d-movies"] = []map[string]any{
		{"fileId": "gy-f-inc", "parentId": "gy-d-movies", "fileName": "Inception.mkv", "resType": 1},
		{"fileId": "gy-f-mat", "parentId": "gy-d-movies", "fileName": "Matrix.mkv", "resType": 1},
		{"fileId": "gy-f-own", "parentId": "gy-d-movies", "fileName": "OwnGuangya.mkv", "resType": 1},
	}

	gyCli := gy1cSetupGuangya(t, mock, "0")
	database := gy1cOpenDB(t)
	strmRoot := t.TempDir()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "115电影",
			"storage":         "local",
			"download_path":   t.TempDir(),
			"library_storage": "u115",
			"library_path":    "/media/Movies",
			"enabled":         true,
		},
		{
			"name":            "139电影",
			"storage":         "local",
			"download_path":   t.TempDir(),
			"library_storage": "u139",
			"library_path":    "/media/Movies",
			"enabled":         true,
		},
		{
			"name":            "光鸭电影",
			"storage":         "local",
			"download_path":   t.TempDir(),
			"library_storage": "guangya",
			"library_path":    "/media/Movies",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}

	moviesDir := filepath.Join(strmRoot, "Movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	u115Strm := filepath.Join(moviesDir, "Inception.strm")
	u139Strm := filepath.Join(moviesDir, "Matrix.strm")
	gyStrm := filepath.Join(moviesDir, "OwnGuangya.strm")
	for _, f := range []struct {
		path string
		body string
		rec  domain.StrmRecord
	}{
		{
			path: u115Strm,
			body: "http://127.0.0.1:3801/redirect?pick_code=u115pc\n",
			rec: domain.StrmRecord{
				StrmPath: u115Strm, MediaRelPath: "Movies/Inception.mkv",
				StorageSlug: "u115", RemoteFileID: "115-fid-inc", PickCode: "u115pc",
				CloudPath: "/media/Movies/Inception.mkv", CloudUploaded: true,
			},
		},
		{
			path: u139Strm,
			body: "http://127.0.0.1:3801/redirect/s/u139/f/139-fid-mat\n",
			rec: domain.StrmRecord{
				StrmPath: u139Strm, MediaRelPath: "Movies/Matrix.mkv",
				StorageSlug: "u139", RemoteFileID: "139-fid-mat",
				CloudPath: "/media/Movies/Matrix.mkv", CloudUploaded: true,
			},
		},
		{
			path: gyStrm,
			body: "http://127.0.0.1:3801/redirect/s/guangya/f/gy-f-own\n",
			rec: domain.StrmRecord{
				StrmPath: gyStrm, MediaRelPath: "Movies/OwnGuangya.mkv",
				StorageSlug: "guangya", RemoteFileID: "gy-f-own",
				CloudPath: "/media/Movies/OwnGuangya.mkv", CloudUploaded: true,
			},
		},
	} {
		if err := os.WriteFile(f.path, []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &f.rec); err != nil {
			t.Fatal(err)
		}
	}

	writer := strm.NewWriter(strm.WriterConfig{
		Projector:        domain.PathProjector{LocalRoot: strmRoot, CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)

	srv := NewServer(Dependencies{
		DB:              database,
		CloudGuangya:    gyCli,
		StrmWriter:      writer,
		DefaultStrmRoot: strmRoot,
	})

	// 1. 删除光鸭 /media/Movies/Inception.mkv -> 保护 u115 的 Inception.strm
	rec := gy1cDoReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{
		"storage": "guangya",
		"path":    "/media/Movies/Inception.mkv",
		"fileid":  "gy-f-inc",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete Inception failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(u115Strm); err != nil {
		t.Fatalf("u115 strm must be protected when deleting guangya file, err=%v", err)
	}
	if got, err := database.GetStrmByPath(ctx, u115Strm); err != nil || got == nil {
		t.Fatalf("u115 strm_record must be protected, got=%+v err=%v", got, err)
	}

	// 2. 删除光鸭 /media/Movies/Matrix.mkv -> 保护 u139 的 Matrix.strm
	rec = gy1cDoReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{
		"storage": "guangya",
		"path":    "/media/Movies/Matrix.mkv",
		"fileid":  "gy-f-mat",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete Matrix failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(u139Strm); err != nil {
		t.Fatalf("u139 strm must be protected when deleting guangya file, err=%v", err)
	}
	if got, err := database.GetStrmByPath(ctx, u139Strm); err != nil || got == nil {
		t.Fatalf("u139 strm_record must be protected, got=%+v err=%v", got, err)
	}

	// 3. 对照组：删除光鸭自有文件 /media/Movies/OwnGuangya.mkv -> 正常清理 guangya STRM
	rec = gy1cDoReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{
		"storage": "guangya",
		"path":    "/media/Movies/OwnGuangya.mkv",
		"fileid":  "gy-f-own",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete OwnGuangya failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(gyStrm); !os.IsNotExist(err) {
		t.Fatalf("own guangya strm should be deleted, stat err=%v", err)
	}
	if got, err := database.GetStrmByPath(ctx, gyStrm); err != nil || got != nil {
		t.Fatalf("own guangya strm_record should be deleted, got=%+v err=%v", got, err)
	}
}

// TestGY1C_GY35_GuangyaMoveTargetValidationAndSelfSubdirGuard 回归验证 GY-35：
// 1. target_fileid 与 target_path 不一致时直接返回 400 拒绝，防止绕过自包含护栏将目录移入自身子目录；
// 2. 仅传 target_fileid 指向源目录子目录时在线解析权威路径并触发自包含护栏返回 400；
// 3. target_fileid 指向普通文件而非目录时返回 400 拒绝；
// 4. 合法且一致的目标目录正常移动。
func TestGY1C_GY35_GuangyaMoveTargetValidationAndSelfSubdirGuard(t *testing.T) {
	setup := func(t *testing.T) (*Server, *gy1cGuangyaAPIMock) {
		mock := newGY1CGuangyaAPIMock()
		mock.children["0"] = []map[string]any{
			{"fileId": "dirA", "parentId": "0", "fileName": "A", "resType": 2},
			{"fileId": "dirB", "parentId": "0", "fileName": "B", "resType": 2},
			{"fileId": "filePlain", "parentId": "0", "fileName": "Plain.mkv", "resType": 1, "fileSize": 100},
		}
		mock.children["dirA"] = []map[string]any{
			{"fileId": "dirSub", "parentId": "dirA", "fileName": "Sub", "resType": 2},
		}
		mock.children["dirSub"] = []map[string]any{}
		mock.children["dirB"] = []map[string]any{}

		gyCli := gy1cSetupGuangya(t, mock, "0")
		database := gy1cOpenDB(t)
		return NewServer(Dependencies{DB: database, CloudGuangya: gyCli}), mock
	}

	t.Run("target_fileid_path_mismatch_rejected_400", func(t *testing.T) {
		srv, mock := setup(t)
		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          "/A",
			"fileid":        "dirA",
			"target_path":   "/B",
			"target_fileid": "dirSub",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 on target_path/target_fileid mismatch, got %d body=%s", rec.Code, rec.Body.String())
		}
		if len(mock.moveSnapshot()) != 0 {
			t.Fatalf("expected 0 cloud move_file calls, got %+v", mock.moveSnapshot())
		}
	})

	t.Run("target_fileid_only_self_subdir_rejected_400", func(t *testing.T) {
		srv, mock := setup(t)
		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          "/A",
			"fileid":        "dirA",
			"target_fileid": "dirSub",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 on moving dir into self subdir via target_fileid only, got %d body=%s", rec.Code, rec.Body.String())
		}
		if len(mock.moveSnapshot()) != 0 {
			t.Fatalf("expected 0 cloud move_file calls, got %+v", mock.moveSnapshot())
		}
	})

	t.Run("target_fileid_is_file_not_dir_rejected_400", func(t *testing.T) {
		srv, mock := setup(t)
		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          "/A",
			"fileid":        "dirA",
			"target_fileid": "filePlain",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 when target_fileid is a file, got %d body=%s", rec.Code, rec.Body.String())
		}
		if len(mock.moveSnapshot()) != 0 {
			t.Fatalf("expected 0 cloud move_file calls, got %+v", mock.moveSnapshot())
		}
	})

	t.Run("valid_consistent_target_succeeds", func(t *testing.T) {
		srv, mock := setup(t)
		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          "/A",
			"fileid":        "dirA",
			"target_path":   "/B",
			"target_fileid": "dirB",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200 on valid move, got %d body=%s", rec.Code, rec.Body.String())
		}
		var resp storageBatchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.Success || resp.Succeeded != 1 || len(resp.Results) != 1 || resp.Results[0].NewPath != "/B/A" {
			t.Fatalf("unexpected move response: %+v", resp)
		}
		moves := mock.moveSnapshot()
		if len(moves) != 1 || moves[0].ParentID != "dirB" {
			t.Fatalf("expected move to dirB, got %+v", moves)
		}
	})
}

// TestGY1C_GY36_GuangyaMoveUncachedTargetFileIDResolvesPathAndMigratesStrm 回归验证 GY-36：
// 1. 仅传未缓存 target_fileid 移动光鸭文件时，在线解析真实目录路径，正确迁移本地 .strm 与 strm_record（绝不回退 "/" 误删）；
// 2. target_fileid 无法在线解析时 Fail-Closed 返回 400，严禁回退 "/" 发起移动或误删本地 .strm。
func TestGY1C_GY36_GuangyaMoveUncachedTargetFileIDResolvesPathAndMigratesStrm(t *testing.T) {
	t.Run("uncached_target_fileid_resolves_real_path_and_migrates_strm", func(t *testing.T) {
		ctx := context.Background()
		strmRoot := t.TempDir()
		database := gy1cOpenDB(t)
		if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
			"strm_output_dir": strmRoot,
			"custom_mappings": []map[string]any{
				{
					"storage_slug": "guangya",
					"cloud_dir":    "/Movies",
					"strm_dir":     strmRoot,
					"enabled":      true,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		srcPath := "/Movies/Movie (2026).mkv"
		oldStrmPath := filepath.Join(strmRoot, "Movie (2026).strm")
		if err := os.WriteFile(oldStrmPath, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/file-src\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      oldStrmPath,
			MediaRelPath:  "Movie (2026).mkv",
			StorageSlug:   "guangya",
			RemoteFileID:  "file-src",
			CloudPath:     srcPath,
			Source:        "organize",
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		mock := newGY1CGuangyaAPIMock()
		mock.children["0"] = []map[string]any{
			{"fileId": "dir-movies", "parentId": "0", "fileName": "Movies", "resType": 2},
		}
		mock.children["dir-movies"] = []map[string]any{
			{"fileId": "dir-subtarget", "parentId": "dir-movies", "fileName": "SubTarget", "resType": 2},
			{"fileId": "file-src", "parentId": "dir-movies", "fileName": "Movie (2026).mkv", "resType": 1, "fileSize": 1024},
		}
		mock.children["dir-subtarget"] = []map[string]any{
			{"fileId": "dir-dest", "parentId": "dir-subtarget", "fileName": "Dest", "resType": 2},
		}
		mock.children["dir-dest"] = []map[string]any{}

		gyCli := gy1cSetupGuangya(t, mock, "0")
		if _, ok := gyCli.LookupCachedItemByID("dir-dest"); ok {
			t.Fatal("precondition failed: dir-dest must start uncached")
		}

		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/Movies", StrmRoot: strmRoot},
			RedirectBaseURL:  "http://127.0.0.1:3801/redirect",
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)

		srv := NewServer(Dependencies{
			DB:              database,
			CloudGuangya:    gyCli,
			StrmWriter:      writer,
			DefaultStrmRoot: strmRoot,
		})

		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          srcPath,
			"fileid":        "file-src",
			"target_fileid": "dir-dest",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var resp storageBatchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		wantNewCloud := "/Movies/SubTarget/Dest/Movie (2026).mkv"
		if !resp.Success || resp.Succeeded != 1 || len(resp.Results) != 1 || resp.Results[0].NewPath != wantNewCloud {
			t.Fatalf("expected NewPath=%q, got %+v", wantNewCloud, resp)
		}

		wantNewStrm := filepath.Join(strmRoot, "SubTarget", "Dest", "Movie (2026).strm")
		if _, err := os.Stat(wantNewStrm); err != nil {
			t.Fatalf("expected migrated .strm at %s, err=%v", wantNewStrm, err)
		}
		gotRec, err := database.GetStrmByPath(ctx, wantNewStrm)
		if err != nil || gotRec == nil || gotRec.CloudPath != wantNewCloud {
			t.Fatalf("expected updated strm_record at %s with CloudPath=%q, got=%+v err=%v", wantNewStrm, wantNewCloud, gotRec, err)
		}
	})

	t.Run("unresolvable_target_fileid_fail_closed_preserves_strm", func(t *testing.T) {
		ctx := context.Background()
		strmRoot := t.TempDir()
		database := gy1cOpenDB(t)
		if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
			"strm_output_dir": strmRoot,
			"custom_mappings": []map[string]any{
				{
					"storage_slug": "guangya",
					"cloud_dir":    "/Movies",
					"strm_dir":     strmRoot,
					"enabled":      true,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		srcPath := "/Movies/Stay.mkv"
		strmPath := filepath.Join(strmRoot, "Stay.strm")
		if err := os.WriteFile(strmPath, []byte("http://127.0.0.1:3801/redirect/s/guangya/f/file-stay\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      strmPath,
			MediaRelPath:  "Stay.mkv",
			StorageSlug:   "guangya",
			RemoteFileID:  "file-stay",
			CloudPath:     srcPath,
			Source:        "organize",
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		mock := newGY1CGuangyaAPIMock()
		mock.children["0"] = []map[string]any{
			{"fileId": "dir-movies", "parentId": "0", "fileName": "Movies", "resType": 2},
		}
		mock.children["dir-movies"] = []map[string]any{
			{"fileId": "file-stay", "parentId": "dir-movies", "fileName": "Stay.mkv", "resType": 1, "fileSize": 1024},
		}

		gyCli := gy1cSetupGuangya(t, mock, "0")
		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/Movies", StrmRoot: strmRoot},
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)

		srv := NewServer(Dependencies{
			DB:              database,
			CloudGuangya:    gyCli,
			StrmWriter:      writer,
			DefaultStrmRoot: strmRoot,
		})

		rec := gy1cDoReq(srv.handleStorageMove, http.MethodPost, "/api/v1/storage/move", map[string]any{
			"storage":       "guangya",
			"path":          srcPath,
			"fileid":        "file-stay",
			"target_fileid": "dir-nonexistent",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 Fail-Closed for unresolvable target_fileid, got %d body=%s", rec.Code, rec.Body.String())
		}
		if len(mock.moveSnapshot()) != 0 {
			t.Fatalf("must not invoke move_file on unresolvable target_fileid, got %+v", mock.moveSnapshot())
		}
		if _, err := os.Stat(strmPath); err != nil {
			t.Fatalf("local strm must be preserved, err=%v", err)
		}
		if got, _ := database.GetStrmByPath(ctx, strmPath); got == nil {
			t.Fatal("strm_record must be preserved")
		}
	})
}
