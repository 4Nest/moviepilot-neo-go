package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func doHistoryCloudGuardJSON(t *testing.T, baseURL, token, method, pathStr string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, baseURL+pathStr, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func TestHistoryTransferDeleteCloudProtectedRootAndStaleSrcFileID(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	strmRoot := filepath.Join(tmpRoot, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var deleted115FIDs []string
	var trashed139FIDs []string

	// 115 云端当前状态：/Movies、/Downloads 为受保护根目录；
	// /Downloads/MovedMovie.mkv 已通过 cloud_rename_move 迁走（NotFound）；
	// /Downloads/SharedActive.mkv 仍存在但与目标库活跃 STRM 共用 fid-shared-active；
	// /Downloads/ReplacedSrc.mkv 已被同名新文件 fid-replaced-new 替换；
	// /Downloads/NormalSrc.mkv 与 /Movies/Normal (2026)/Normal (2026).mkv 为独立合法文件。
	u115Items := map[string]map[string]any{
		"/Movies": {
			"file_id":   "fid-movies-root",
			"file_name": "Movies",
			"file_type": "0",
			"paths":     []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		},
		"/Downloads": {
			"file_id":   "fid-downloads-root",
			"file_name": "Downloads",
			"file_type": "0",
			"paths":     []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		},
		"/Downloads/SharedActive.mkv": {
			"file_id":   "fid-shared-active",
			"file_name": "SharedActive.mkv",
			"file_type": "1",
			"paths": []map[string]any{
				{"file_id": "0", "file_name": "根目录"},
				{"file_id": "fid-downloads-root", "file_name": "Downloads"},
			},
		},
		"/Downloads/ReplacedSrc.mkv": {
			"file_id":   "fid-replaced-new",
			"file_name": "ReplacedSrc.mkv",
			"file_type": "1",
			"paths": []map[string]any{
				{"file_id": "0", "file_name": "根目录"},
				{"file_id": "fid-downloads-root", "file_name": "Downloads"},
			},
		},
		"/Downloads/NormalSrc.mkv": {
			"file_id":   "fid-normal-src",
			"file_name": "NormalSrc.mkv",
			"file_type": "1",
			"paths": []map[string]any{
				{"file_id": "0", "file_name": "根目录"},
				{"file_id": "fid-downloads-root", "file_name": "Downloads"},
			},
		},
		"/Movies/Normal (2026)/Normal (2026).mkv": {
			"file_id":   "fid-normal-dest",
			"file_name": "Normal (2026).mkv",
			"file_type": "1",
			"paths": []map[string]any{
				{"file_id": "0", "file_name": "根目录"},
				{"file_id": "fid-movies-root", "file_name": "Movies"},
				{"file_id": "fid-normal-dir", "file_name": "Normal (2026)"},
			},
		},
	}

	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = r.ParseForm()
			reqPath := r.FormValue("path")
			if item, ok := u115Items[reqPath]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": item})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 430004, "message": "not found"})
		case "/open/ufile/delete":
			_ = r.ParseForm()
			fid := r.FormValue("file_ids")
			mu.Lock()
			deleted115FIDs = append(deleted115FIDs, fid)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
		}
	}))
	defer u115Srv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "synthetic-token-guard",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	defer c115.Close()

	// 移动云盘 mock：/Media/Movies、/Media/Downloads 为受保护根；
	// /Media/Downloads/Normal139.mkv 存在，/Media/Downloads/Moved139.mkv 已不存在。
	var u139Srv *httptest.Server
	u139Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": u139Srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/list":
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			parentID, _ := reqBody["parentFileId"].(string)
			var items []map[string]any
			switch parentID {
			case "/":
				items = []map[string]any{
					{"fileId": "fid-139-media", "name": "Media", "type": "folder"},
				}
			case "fid-139-media":
				items = []map[string]any{
					{"fileId": "fid-139-movies", "name": "Movies", "type": "folder"},
					{"fileId": "fid-139-downloads", "name": "Downloads", "type": "folder"},
				}
			case "fid-139-downloads":
				items = []map[string]any{
					{"fileId": "fid-139-normal-src", "name": "Normal139.mkv", "type": "file"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"items":          items,
					"nextPageCursor": nil,
				},
			})
		case "/hcy/recyclebin/batchTrash":
			var reqBody struct {
				FileIDs []string `json:"fileIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			mu.Lock()
			trashed139FIDs = append(trashed139FIDs, reqBody.FileIDs...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer u139Srv.Close()

	c139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     u139Srv.URL + "/route",
		AllowAnyHost:       true,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: makeSynthetic139Auth("13800138001", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
		RootID:        "/",
	})

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3896,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "history_cloud_guard_secret_0123456789abcdef01",
		ResourceSecretKey:                "history_cloud_guard_res_0123456789abcdef01234",
		APIToken:                         "history_cloud_guard_tok",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "115电影库",
			"storage":         "u115",
			"download_path":   "/Downloads",
			"library_storage": "u115",
			"library_path":    "/Movies",
			"monitor_type":    "downloader",
		},
		{
			"name":            "139电影库",
			"storage":         "u139",
			"download_path":   "/Media/Downloads",
			"library_storage": "u139",
			"library_path":    "/Media/Movies",
			"monitor_type":    "downloader",
		},
	}); err != nil {
		t.Fatal(err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	bus := eventbus.New(8)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(32, 2),
		Bus:             bus,
		Auth:            authSvc,
		Cloud115:        c115,
		Cloud139:        c139,
		DefaultStrmRoot: strmRoot,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 通过 API 登录获取管理员 JWT
	loginCode, loginRaw := doHistoryCloudGuardJSON(t, ts.URL, "", http.MethodPost, "/api/v1/login/access-token", map[string]any{
		"username": "admin",
		"password": "AdminPass123!",
	})
	if loginCode != http.StatusOK {
		t.Fatalf("admin login failed: status=%d body=%s", loginCode, string(loginRaw))
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRaw, &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("decode login token failed: err=%v body=%s", err, string(loginRaw))
	}
	adminJWT := loginResp.AccessToken
	store := chain.NewDBTransferHistoryStore(database)

	deleteHistory := func(pathStr string) APIResponse {
		t.Helper()
		code, raw := doHistoryCloudGuardJSON(t, ts.URL, adminJWT, http.MethodDelete, pathStr, nil)
		if code != http.StatusOK {
			t.Fatalf("expected HTTP 200 for %s, got %d body=%s", pathStr, code, string(raw))
		}
		var out APIResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode APIResponse failed: %v body=%s", err, string(raw))
		}
		return out
	}

	// Case 1: deletedest=true 尝试删除受保护的云盘媒体库根目录 /Movies -> 必须拦截拒绝
	hidProtectedDest, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:          "/Downloads/Movie.mkv",
		SrcStorage:   "u115",
		Dest:         "/Movies",
		DestStorage:  "u115",
		DestFileItem: map[string]any{"fileid": "fid-movies-root"},
		Mode:         "cloud_rename_move",
		Type:         domain.MediaTypeMovie,
		Title:        "ProtectedRootDest",
		Status:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp1 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidProtectedDest, 10) + "&deletedest=true")
	if resp1.Success || !strings.Contains(resp1.Message, "受保护") {
		t.Fatalf("expected protected cloud root dest delete blocked, got success=%v msg=%q", resp1.Success, resp1.Message)
	}

	// Case 2: deletesrc=true 尝试删除受保护的云盘下载根目录 /Downloads -> 必须拦截拒绝
	hidProtectedSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Downloads",
		SrcStorage:  "u115",
		SrcFileItem: map[string]any{"fileid": "fid-downloads-root"},
		Dest:        "/Movies/Sub/Movie.mkv",
		DestStorage: "u115",
		Mode:        "cloud_rename_move",
		Type:        domain.MediaTypeMovie,
		Title:       "ProtectedRootSrc",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp2 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidProtectedSrc, 10) + "&deletesrc=true&deletedest=false")
	if resp2.Success || !strings.Contains(resp2.Message, "受保护") {
		t.Fatalf("expected protected cloud root src delete blocked, got success=%v msg=%q", resp2.Success, resp2.Message)
	}

	// Case 3: cloud_rename_move 后源路径已迁走，src_fileitem 残留陈旧 fid-moved-dest；
	// 仅传 deletesrc=true&deletedest=false 时，GetItemStrict 确认源路径不存在，绝不按陈旧 fid 删掉目标正片
	hidStaleSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Downloads/MovedMovie.mkv",
		SrcStorage:  "u115",
		SrcFileItem: map[string]any{"fileid": "fid-moved-dest"},
		Dest:        "/Movies/MovedMovie (2025)/MovedMovie (2025).mkv",
		DestStorage: "u115",
		Mode:        "cloud_rename_move",
		Type:        domain.MediaTypeMovie,
		Title:       "MovedMovie",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp3 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidStaleSrc, 10) + "&deletesrc=true&deletedest=false")
	if !resp3.Success {
		t.Fatalf("expected stale moved src skip gracefully with success=true, got msg=%q", resp3.Message)
	}

	// Case 4: deletesrc=true&deletedest=false 且源路径存在，但其 fileid 与活跃目标 STRM 共享 -> 必须触发 shared_remote_file_id_protected 拦截
	activeStrm := filepath.Join(strmRoot, "SharedActive (2026)", "SharedActive (2026).strm")
	if err := os.MkdirAll(filepath.Dir(activeStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeStrm, []byte("https://example.invalid/strm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     activeStrm,
		MediaRelPath: "SharedActive (2026)/SharedActive (2026).mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared-active",
		PickCode:     "pc-shared",
		CloudPath:    "/Movies/SharedActive (2026)/SharedActive (2026).mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	hidSharedSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Downloads/SharedActive.mkv",
		SrcStorage:  "u115",
		SrcFileItem: map[string]any{"fileid": "fid-shared-active"},
		Dest:        "/Movies/SharedActive (2026)/SharedActive (2026).mkv",
		DestStorage: "u115",
		Mode:        "cloud_rename_move",
		Type:        domain.MediaTypeMovie,
		Title:       "SharedActive",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp4 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidSharedSrc, 10) + "&deletesrc=true&deletedest=false")
	if resp4.Success {
		t.Fatalf("expected shared_remote_file_id_protected to block src delete, got success=true")
	}

	// Case 5: deletesrc=true 源路径已被同名新文件替换（GetItemStrict 返回 fid-replaced-new != fid-old-src）-> 必须拦截
	hidReplacedSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Downloads/ReplacedSrc.mkv",
		SrcStorage:  "u115",
		SrcFileItem: map[string]any{"fileid": "fid-old-src"},
		Dest:        "/Movies/Replaced (2026)/Replaced (2026).mkv",
		DestStorage: "u115",
		Mode:        "cloud_rename_move",
		Type:        domain.MediaTypeMovie,
		Title:       "ReplacedSrc",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp5 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidReplacedSrc, 10) + "&deletesrc=true&deletedest=false")
	if resp5.Success || !strings.Contains(resp5.Message, "不符") {
		t.Fatalf("expected replaced src file_id mismatch blocked, got success=%v msg=%q", resp5.Success, resp5.Message)
	}

	// Case 6: 正常合法子文件（独立 fileid，非受保护根目录，无共享引用）联动删源+删目标应 100% 正常工作
	hidNormal115, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:          "/Downloads/NormalSrc.mkv",
		SrcStorage:   "u115",
		SrcFileItem:  map[string]any{"fileid": "fid-normal-src"},
		Dest:         "/Movies/Normal (2026)/Normal (2026).mkv",
		DestStorage:  "u115",
		DestFileItem: map[string]any{"fileid": "fid-normal-dest"},
		Mode:         "copy",
		Type:         domain.MediaTypeMovie,
		Title:        "Normal115",
		Status:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp6 := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hidNormal115, 10) + "&deletesrc=true&deletedest=true")
	if !resp6.Success {
		t.Fatalf("expected normal u115 src+dest delete to succeed, got msg=%q", resp6.Message)
	}

	// Case 7 (u139): 受保护祖先目录 /Media 拦截 + 已移走旧源不盲删 + 正常独立子文件可删
	hid139Ancestor, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:          "/Media/Downloads/Any.mkv",
		SrcStorage:   "u139",
		Dest:         "/Media",
		DestStorage:  "u139",
		DestFileItem: map[string]any{"fileid": "fid-139-media"},
		Mode:         "cloud_rename_move",
		Type:         domain.MediaTypeMovie,
		Title:        "Protected139Ancestor",
		Status:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp7a := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hid139Ancestor, 10) + "&deletedest=true")
	if resp7a.Success || !strings.Contains(resp7a.Message, "受保护") {
		t.Fatalf("expected u139 protected ancestor /Media blocked, got success=%v msg=%q", resp7a.Success, resp7a.Message)
	}

	hid139StaleSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Media/Downloads/Moved139.mkv",
		SrcStorage:  "u139",
		SrcFileItem: map[string]any{"fileid": "fid-139-moved"},
		Dest:        "/Media/Movies/Moved139 (2026)/Moved139 (2026).mkv",
		DestStorage: "u139",
		Mode:        "cloud_rename_move",
		Type:        domain.MediaTypeMovie,
		Title:       "Stale139Src",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp7b := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hid139StaleSrc, 10) + "&deletesrc=true&deletedest=false")
	if !resp7b.Success {
		t.Fatalf("expected u139 stale moved src skip gracefully, got msg=%q", resp7b.Message)
	}

	hid139NormalSrc, err := store.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         "/Media/Downloads/Normal139.mkv",
		SrcStorage:  "u139",
		SrcFileItem: map[string]any{"fileid": "fid-139-normal-src"},
		Dest:        "/Media/Movies/Normal139 (2026)/Normal139 (2026).mkv",
		DestStorage: "u139",
		Mode:        "copy",
		Type:        domain.MediaTypeMovie,
		Title:       "Normal139Src",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp7c := deleteHistory("/api/v1/history/transfer?id=" + strconv.FormatInt(hid139NormalSrc, 10) + "&deletesrc=true&deletedest=false")
	if !resp7c.Success {
		t.Fatalf("expected normal u139 src delete to succeed, got msg=%q", resp7c.Message)
	}

	mu.Lock()
	got115 := append([]string(nil), deleted115FIDs...)
	got139 := append([]string(nil), trashed139FIDs...)
	mu.Unlock()

	if len(got115) != 2 || got115[0] != "fid-normal-src" || got115[1] != "fid-normal-dest" {
		t.Fatalf("unexpected u115 deleted fids: got=%v want=[fid-normal-src fid-normal-dest]", got115)
	}
	if len(got139) != 1 || got139[0] != "fid-139-normal-src" {
		t.Fatalf("unexpected u139 trashed fids: got=%v want=[fid-139-normal-src]", got139)
	}
}
