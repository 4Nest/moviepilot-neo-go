package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestCloudGuangyaAPI_StatusQRStrmOfflineAndStorageOps(t *testing.T) {
	var (
		mu             sync.Mutex
		deletedIDs     []string
		createdOffURLs []string
		offlineDeleted []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-code-001",
				"expires_in":                120,
				"interval":                  2,
				"verification_uri_complete": "https://account.guangyapan.com/qr?code=dev-code-001",
			})
		case "/v1/auth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "gy-live-access-token",
				"refresh_token": "gy-live-refresh-token",
				"expires_in":    7200,
			})
		case "/v1/user/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "uid99887766",
				"name":     "光鸭测试号",
				"sub":      "uid99887766",
				"nickname": "光鸭测试号",
			})
		case "/nd.bizassets.s/v1/get_assets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"storageTotal": int64(2 * 1024 * 1024 * 1024 * 1024),
					"storageUsed":  int64(512 * 1024 * 1024 * 1024),
				},
			})
		case "/userres/v1/file/get_file_list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			pid, _ := body["parentId"].(string)
			if pid == "" || pid == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "dir-movies", "parentId": "0", "fileName": "Movies", "isFolder": true, "fileSize": 0},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{"fileId": "file-ep1", "parentId": "dir-movies", "fileName": "Demo.2026.mkv", "isFolder": false, "fileSize": 1048576},
					},
				},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"downloadUrl": "https://cdn.guangyapan.com/Demo.2026.mkv?sig=ok",
				},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			var body struct {
				FileIDs []string `json:"fileIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			deletedIDs = append(deletedIDs, body.FileIDs...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "del-task-1"},
			})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"status": 2},
			})
		case "/cloudcollection/v1/resolve_res":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"resType": 1,
					"url":     body.URL,
					"btResInfo": map[string]any{
						"infoHash": "0123456789abcdef0123456789abcdef01234567",
						"fileName": "Demo.Pack.2026.mkv",
						"fileSize": 2048000,
					},
				},
			})
		case "/cloudcollection/v1/create_task":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdOffURLs = append(createdOffURLs, body.URL)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "off-task-88"},
			})
		case "/cloudcollection/v1/list_task":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{
							"taskId":    "off-task-88",
							"fileName":  "Demo.Pack.2026.mkv",
							"totalSize": 2048000,
							"status":    4,
							"progress":  100,
							"fileId":    "file-off-88",
						},
					},
				},
			})
		case "/cloudcollection/v2/delete_task":
			var body struct {
				TaskIDs []string `json:"taskIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			offlineDeleted = append(offlineDeleted, body.TaskIDs...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	gyCli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: upstream.URL,
		APIBaseURL:     upstream.URL,
		HTTPClient:     upstream.Client(),
		OnCredentialUpdate: func(cred cloudguangya.Credential) {
			PersistCloudGuangyaCredentialToDB(database, cred)
		},
	})
	srv := NewServer(Dependencies{
		DB:           database,
		CloudGuangya: gyCli,
	})

	doReq := func(handler func(http.ResponseWriter, *http.Request), method, target string, payload any) *httptest.ResponseRecorder {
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

	// 1. 未授权状态检查
	rec := doReq(srv.handleCloudGuangyaStatus, http.MethodGet, "/api/v1/cloud/guangya/status", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("expected unconfigured status, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Storages 原生放行 guangya
	if status, msg := srv.validateStoragesSetting(context.Background(), []any{
		map[string]any{"name": "光鸭云盘", "type": "guangya", "config": map[string]any{}},
	}); status != 0 || msg != "" {
		t.Fatalf("validateStoragesSetting rejected guangya: %d %s", status, msg)
	}
	_ = database.SetConfig(context.Background(), "Storages", []map[string]any{
		{"name": "光鸭云盘", "type": "guangya", "config": map[string]any{}},
	})

	// 3. 发起扫码与轮询确认
	rec = doReq(srv.handleCloudGuangyaQRStart, http.MethodPost, "/api/v1/cloud/guangya/qr/start", map[string]any{})
	var startResp struct {
		Success bool `json:"success"`
		Data    struct {
			LoginID   string `json:"login_id"`
			QRContent string `json:"qr_content"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)
	if !startResp.Success || startResp.Data.LoginID == "" || startResp.Data.QRContent == "" {
		t.Fatalf("unexpected qr start resp: %s", rec.Body.String())
	}

	rec = doReq(srv.handleCloudGuangyaQRPoll, http.MethodGet, "/api/v1/cloud/guangya/qr/poll?login_id="+startResp.Data.LoginID, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"confirmed"`) {
		t.Fatalf("expected qr confirmed, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. 状态接口不得泄露明文 Token
	rec = doReq(srv.handleCloudGuangyaStatus, http.MethodGet, "/api/v1/cloud/guangya/status", nil)
	bodyStr := rec.Body.String()
	if strings.Contains(bodyStr, "gy-live-access-token") || strings.Contains(bodyStr, "gy-live-refresh-token") {
		t.Fatalf("status leaked raw token: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, `"configured":true`) || !strings.Contains(bodyStr, `"healthy":true`) {
		t.Fatalf("expected healthy configured status: %s", bodyStr)
	}

	// 5. STRM 写入与 /redirect/s/guangya/f/<file_id>/<sig>/<filename> 302 播放
	memStore := strm.NewMemoryStore()
	secret := "test-sign-secret-guangya"
	rel, err := domain.NewMediaRelPath("Movies/Demo (2026)/Demo.2026.mkv")
	if err != nil {
		t.Fatal(err)
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: t.TempDir()},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		SigningSecret:   secret,
		Store:           memStore,
	})
	wRes, err := writer.WriteAtomic(context.Background(), strm.WriteInput{
		MediaRelPath:  rel,
		StorageSlug:   "guangya",
		RemoteFileID:  "file-ep1",
		CloudPath:     "/Movies/Demo.2026.mkv",
		FileSize:      1048576,
		Source:        "organize",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic failed: %v", err)
	}
	strmURL := strings.TrimSpace(wRes.Content)
	if !strings.Contains(strmURL, "/redirect/s/guangya/f/file-ep1/") {
		t.Fatalf("unexpected guangya strm url: %q", strmURL)
	}
	rh := strm.NewRedirectHandler(gyCli, memStore, nil, secret)
	rRec := httptest.NewRecorder()
	rh.ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(strmURL, "http://127.0.0.1:4500"), nil))
	if rRec.Code != http.StatusFound || !strings.HasPrefix(rRec.Header().Get("Location"), "https://cdn.guangyapan.com/Demo.2026.mkv") {
		t.Fatalf("expected 302 redirect to guangya cdn, got %d loc=%q body=%s", rRec.Code, rRec.Header().Get("Location"), rRec.Body.String())
	}

	// 6. 文件列表、容量查询与根目录删除保护
	rec = doReq(srv.handleStorageList, http.MethodPost, "/api/v1/storage/list", map[string]any{"storage": "guangya", "path": "/"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Movies"`) {
		t.Fatalf("storage list root failed: %d %s", rec.Code, rec.Body.String())
	}

	usageReq := httptest.NewRequest(http.MethodGet, "/api/v1/storage/usage/guangya", nil)
	usageReq.SetPathValue("name", "guangya")
	usageRec := httptest.NewRecorder()
	srv.handleStorageUsage(usageRec, usageReq)
	if usageRec.Code != http.StatusOK || !strings.Contains(usageRec.Body.String(), `"configured":true`) {
		t.Fatalf("storage usage failed: %d %s", usageRec.Code, usageRec.Body.String())
	}

	rec = doReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{"storage": "guangya", "path": "/"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting root, got %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{
		"storage": "guangya",
		"path":    "/Movies/Demo.2026.mkv",
		"fileid":  "file-ep1",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("storage delete file failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(deletedIDs) != 1 || deletedIDs[0] != "file-ep1" {
		t.Fatalf("expected file-ep1 deleted, got %v", deletedIDs)
	}
	mu.Unlock()

	// 7. 光鸭云添加离线下载：提交 / 列表 / 删除
	rec = doReq(srv.handleCloudGuangyaOfflineSubmit, http.MethodPost, "/api/v1/cloud/guangya/offline/submit", map[string]any{
		"urls": []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"off-task-88"`) {
		t.Fatalf("offline submit failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(srv.handleCloudGuangyaOfflineTasks, http.MethodGet, "/api/v1/cloud/guangya/offline/tasks", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Demo.Pack.2026.mkv"`) {
		t.Fatalf("offline list failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(srv.handleCloudGuangyaOfflineDelete, http.MethodPost, "/api/v1/cloud/guangya/offline/delete", map[string]any{
		"task_ids":    []string{"off-task-88"},
		"delete_file": false,
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("offline delete failed: %d %s", rec.Code, rec.Body.String())
	}

	// 8. 清除凭据后恢复未配置态
	rec = doReq(srv.handleCloudGuangyaAuthDelete, http.MethodDelete, "/api/v1/cloud/guangya/auth", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("delete auth failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(createdOffURLs) != 1 || len(offlineDeleted) != 1 {
		t.Fatalf("unexpected offline call counts: created=%v deleted=%v", createdOffURLs, offlineDeleted)
	}
	mu.Unlock()
}

func TestMultiCloudRateLimitsSyncToCloud139AndGuangya(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "rate_sync.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"api_qps":     3.5,
		"downurl_qps": 1.5,
	}); err != nil {
		t.Fatalf("set U115StrmConfig: %v", err)
	}

	c139 := cloud139.NewClient(cloud139.Config{StorageSlug: "u139"})
	cGy := cloudguangya.NewClient(cloudguangya.Config{})

	LoadCloud139CredentialsFromDB(ctx, database, c139)
	LoadCloudGuangyaCredentialsFromDB(ctx, database, cGy)

	api139, dl139 := c139.RateLimits()
	if api139 < 3.4 || api139 > 3.6 || dl139 < 1.4 || dl139 > 1.6 {
		t.Fatalf("cloud139 rate limits not synced: api=%.2f downurl=%.2f", api139, dl139)
	}
	apiGy, dlGy := cGy.RateLimits()
	if apiGy < 3.4 || apiGy > 3.6 || dlGy < 1.4 || dlGy > 1.6 {
		t.Fatalf("cloudguangya rate limits not synced: api=%.2f downurl=%.2f", apiGy, dlGy)
	}
}
