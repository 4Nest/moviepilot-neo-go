package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func gy2bOpenDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gy2b.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func gy2bReadStoredCred(t *testing.T, database *db.DB) cloudguangya.Credential {
	t.Helper()
	raw, ok, err := database.GetConfig(context.Background(), cloudGuangyaCredsConfigKey)
	if err != nil || !ok || raw == nil {
		return cloudguangya.Credential{}
	}
	b, _ := json.Marshal(raw)
	var cred cloudguangya.Credential
	_ = json.Unmarshal(b, &cred)
	return cred
}

func gy2bDoReq(handler func(http.ResponseWriter, *http.Request), method, target string, payload any) *httptest.ResponseRecorder {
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

// TestGY2B_GY16_SwitchRefreshTokenClearsOldAccessTokenAndUserMeta 验证 GY-16：
// 换绑新 refresh_token 时（无论 access_token 留空或传脱敏掩码），必须清空旧账号 access_token 及 user_id/user_name，
// 严禁把旧账号 AT 回填进 Storages 或注入运行期 Client 造成跨账号静默串号。
func TestGY2B_GY16_SwitchRefreshTokenClearsOldAccessTokenAndUserMeta(t *testing.T) {
	ctx := context.Background()
	database := gy2bOpenDB(t)

	var (
		mu          sync.Mutex
		authHeaders []string
		refreshedRT string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			refreshedRT = body["refresh_token"]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-account-B-fresh",
				"refresh_token": "rt-account-B-2222",
				"sub":           "uid-account-B",
			})
		case "/nd.bizassets.s/v1/get_assets":
			mu.Lock()
			authHeaders = append(authHeaders, r.Header.Get("Authorization"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(2048), "usedSpaceSize": int64(128)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: upstream.URL,
		APIBaseURL:     upstream.URL,
		HTTPClient:     upstream.Client(),
		AllowAnyHost:   true,
	})

	// 1. 先落库账号 A 凭据（含旧 user_id / user_name）
	PersistCloudGuangyaCredentialToDB(database, cloudguangya.Credential{
		RefreshToken: "rt-account-A-1111",
		AccessToken:  "at-account-A-1111",
		UserID:       "uid-account-A",
		UserName:     "AccountA",
	})
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id": "st_gy_1", "type": "guangya", "name": "光鸭云盘",
			"config": map[string]any{
				"refresh_token": "rt-account-A-1111",
				"access_token":  "at-account-A-1111",
				"user_id":       "uid-account-A",
				"user_name":     "AccountA",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	LoadCloudGuangyaCredentialsFromDB(ctx, database, gyCli)

	// 2. 分别验证 access_token 留空与保留掩码 ****** 两种换绑场景
	for _, draftAT := range []string{"", "at******11"} {
		newRT := "rt-account-B-2222"
		if draftAT != "" {
			newRT = "rt-account-C-3333"
		}
		if err := database.SetConfig(ctx, "Storages", []map[string]any{
			{
				"id": "st_gy_1", "type": "guangya", "name": "光鸭云盘",
				"config": map[string]any{
					"refresh_token": newRT,
					"access_token":  draftAT,
					"user_id":       "uid-account-A",
					"user_name":     "AccountA",
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		BackfillCloudGuangyaCredentialsToStorages(ctx, database)
		LoadCloudGuangyaCredentialsFromDB(ctx, database, gyCli)

		snap := gyCli.SnapshotCredential()
		if snap.RefreshToken != newRT {
			t.Fatalf("draftAT=%q: expected RefreshToken=%q, got %q", draftAT, newRT, snap.RefreshToken)
		}
		if snap.AccessToken != "" {
			t.Fatalf("draftAT=%q: old access_token must be cleared on RT switch, got %q", draftAT, snap.AccessToken)
		}
		if snap.UserID != "" || snap.UserName != "" {
			t.Fatalf("draftAT=%q: old user meta must be cleared on RT switch, got uid=%q name=%q", draftAT, snap.UserID, snap.UserName)
		}
		rawStorages, _, _ := database.GetConfig(ctx, "Storages")
		b, _ := json.Marshal(rawStorages)
		if strings.Contains(string(b), "at-account-A-1111") || strings.Contains(string(b), "uid-account-A") {
			t.Fatalf("draftAT=%q: Storages must not retain old AT/user_id, got %s", draftAT, string(b))
		}
	}

	// 3. 发起真实 Quota 请求，必须用新 RT 刷新换得账号 B 的新 AT，绝不携带旧账号 A 的 Bearer token
	if _, err := gyCli.Quota(ctx); err != nil {
		t.Fatalf("Quota after RT switch failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshedRT != "rt-account-C-3333" {
		t.Fatalf("expected refresh using new RT rt-account-C-3333, got %q", refreshedRT)
	}
	if len(authHeaders) == 0 || authHeaders[len(authHeaders)-1] != "Bearer at-account-B-fresh" {
		t.Fatalf("expected fresh bearer token for switched account, got %v", authHeaders)
	}
}

// TestGY2B_GY17_TestConnectionDraftMaskedAndPlainTokens 验证 GY-17：
// 1. 前端回传掩码/空 token 叠加非空 client_id/root_id 时，保留已存有效凭据并叠加草稿测试；
// 2. 已存 AT 过期（401）但有 RT 时自动使用 RT 换新 AT 完成草稿测试；
// 3. 带明文 token 测试时尊重并回显本次草稿 root_id / client_id。
func TestGY2B_GY17_TestConnectionDraftMaskedAndPlainTokens(t *testing.T) {
	var (
		mu              sync.Mutex
		quotaAuths      []string
		refreshClientID string
		expireStoredAT  atomic.Bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			refreshClientID = body["client_id"]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "at-refreshed-for-draft",
			})
		case "/nd.bizassets.s/v1/get_assets":
			auth := r.Header.Get("Authorization")
			if expireStoredAT.Load() && auth == "Bearer stored-at-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "msg": "expired"})
				return
			}
			mu.Lock()
			quotaAuths = append(quotaAuths, auth)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(4096), "usedSpaceSize": int64(1024)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: upstream.URL,
		APIBaseURL:     upstream.URL,
		HTTPClient:     upstream.Client(),
		AllowAnyHost:   true,
	})
	cli.SyncCredential(cloudguangya.Credential{
		AccessToken:  "stored-at-1",
		RefreshToken: "stored-rt-1",
		ClientID:     "stored-cid",
		RootID:       "old-root-id",
		UserID:       "uid-stored",
	})
	srv := NewServer(Dependencies{CloudGuangya: cli})

	// 1. 掩码 / 空 token + 草稿 client_id / root_id 均测试通过并回显草稿值
	maskedCases := []struct {
		at, rt, cid, rootID string
		wantCID, wantRootID string
	}{
		{"st******t-1", "st******t-1", "draft-cid-2", "draft-root-2", "draft-cid-2", "draft-root-2"},
		{"******", "******", "stored-cid", "", "stored-cid", "old-root-id"},
		{"", "", "draft-cid-3", "draft-root-3", "draft-cid-3", "draft-root-3"},
	}
	for i, tc := range maskedCases {
		rec := gy2bDoReq(srv.handleCloudGuangyaTest, http.MethodPost, "/api/v1/cloud/guangya/test", map[string]any{
			"access_token":  tc.at,
			"refresh_token": tc.rt,
			"client_id":     tc.cid,
			"root_id":       tc.rootID,
		})
		var out struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
			Data    struct {
				RootID   string `json:"root_id"`
				ClientID string `json:"client_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("case %d decode failed: %v", i, err)
		}
		if !out.Success {
			t.Fatalf("case %d expected success, got %s", i, rec.Body.String())
		}
		if out.Data.RootID != tc.wantRootID || out.Data.ClientID != tc.wantCID {
			t.Fatalf("case %d want root_id=%q client_id=%q, got %+v", i, tc.wantRootID, tc.wantCID, out.Data)
		}
	}

	// 2. 已存 AT 401 过期时，掩码草稿测试自动以草稿 client_id + 已存 RT 换新 AT 完成测试
	expireStoredAT.Store(true)
	rec := gy2bDoReq(srv.handleCloudGuangyaTest, http.MethodPost, "/api/v1/cloud/guangya/test", map[string]any{
		"access_token":  "******",
		"refresh_token": "******",
		"client_id":     "draft-cid-refresh",
		"root_id":       "draft-root-refresh",
	})
	if !strings.Contains(rec.Body.String(), `"success":true`) || !strings.Contains(rec.Body.String(), `"draft-root-refresh"`) {
		t.Fatalf("expected auto-refresh retry on expired stored AT, got %s", rec.Body.String())
	}
	mu.Lock()
	gotRefreshCID := refreshClientID
	mu.Unlock()
	if gotRefreshCID != "draft-cid-refresh" {
		t.Fatalf("expected refresh to use draft client_id, got %q", gotRefreshCID)
	}

	// 3. 明文 token + 草稿 root_id / client_id：使用明文 token 发起请求并回显草稿值
	expireStoredAT.Store(false)
	rec = gy2bDoReq(srv.handleCloudGuangyaTest, http.MethodPost, "/api/v1/cloud/guangya/test", map[string]any{
		"access_token": "plain-new-at",
		"client_id":    "plain-draft-cid",
		"root_id":      "plain-draft-root",
	})
	var plainOut struct {
		Success bool `json:"success"`
		Data    struct {
			RootID   string `json:"root_id"`
			ClientID string `json:"client_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &plainOut)
	if !plainOut.Success || plainOut.Data.RootID != "plain-draft-root" || plainOut.Data.ClientID != "plain-draft-cid" {
		t.Fatalf("expected plain draft echo root_id=plain-draft-root client_id=plain-draft-cid, got %s", rec.Body.String())
	}
	mu.Lock()
	lastAuth := quotaAuths[len(quotaAuths)-1]
	mu.Unlock()
	if lastAuth != "Bearer plain-new-at" {
		t.Fatalf("expected plain token sent to upstream, got %q", lastAuth)
	}
}

// TestGY2B_GY19_MultiStoragesTokenRotationPersistsToPrimaryWithoutRollback 验证 GY-19：
// 多 Storages 条目（含别名 guangyapan 且主条目原无 user_id）下，token 自动轮换后精确写回主条目，
// 热重载/重启 LoadCloudGuangyaCredentialsFromDB 不再回滚为旧 token。
func TestGY2B_GY19_MultiStoragesTokenRotationPersistsToPrimaryWithoutRollback(t *testing.T) {
	ctx := context.Background()
	database := gy2bOpenDB(t)

	if err := database.SetConfig(ctx, cloudGuangyaCredsConfigKey, cloudguangya.Credential{
		RefreshToken: "rt-primary-old",
		AccessToken:  "at-primary-old",
		ClientID:     "cid-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id": "gy-1", "type": "guangyapan", "name": "主光鸭别名",
			"config": map[string]any{
				"refresh_token": "rt-primary-old",
				"access_token":  "at-primary-old",
				"client_id":     "cid-1",
			},
		},
		{
			"id": "gy-2", "type": "guangya", "name": "次光鸭",
			"config": map[string]any{
				"refresh_token": "rt-secondary",
				"access_token":  "at-secondary",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-rotated-new",
				"refresh_token": "rt-rotated-new",
				"sub":           "uid-888888",
			})
		case "/nd.bizassets.s/v1/get_assets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(10000), "usedSpaceSize": int64(1000)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cli := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: upstream.URL,
		APIBaseURL:     upstream.URL,
		HTTPClient:     upstream.Client(),
		AllowAnyHost:   true,
		OnCredentialUpdate: func(cred cloudguangya.Credential) {
			PersistCloudGuangyaCredentialToDB(database, cred)
		},
	})
	cli.SyncCredential(cloudguangya.Credential{RefreshToken: "rt-primary-old", ClientID: "cid-1"})

	if _, err := cli.Quota(ctx); err != nil {
		t.Fatalf("Quota triggering rotation failed: %v", err)
	}

	// 热重载 / 重启加载：必须保持新轮换后的 RT/AT，绝不回滚旧 token，且次条目不被误改
	LoadCloudGuangyaCredentialsFromDB(ctx, database, cli)
	after := cli.SnapshotCredential()
	if after.RefreshToken != "rt-rotated-new" || after.AccessToken != "at-rotated-new" {
		t.Fatalf("expected rotated tokens preserved after reload, got %+v", after)
	}

	rawStorages, _, _ := database.GetConfig(ctx, "Storages")
	b, _ := json.Marshal(rawStorages)
	var list []map[string]any
	_ = json.Unmarshal(b, &list)
	cfg0, _ := list[0]["config"].(map[string]any)
	cfg1, _ := list[1]["config"].(map[string]any)
	if cfg0["refresh_token"] != "rt-rotated-new" || cfg0["access_token"] != "at-rotated-new" {
		t.Fatalf("primary storage not updated with rotated tokens: %+v", cfg0)
	}
	if cfg1["refresh_token"] != "rt-secondary" {
		t.Fatalf("secondary storage must stay untouched: %+v", cfg1)
	}
}

// TestGY2B_GY20_SystemSettingGuangyaCredentialsHotReloadAndBackfillSafe 验证 GY-20：
// POST /api/v1/system/setting/GuangyaCredentials（含大小写变体）保存后，先同步写入主 Storages，
// 再执行 LoadCloudGuangyaCredentialsFromDB 立即生效，后续 Storages Backfill 不会把新 token 反向覆写回旧值。
func TestGY2B_GY20_SystemSettingGuangyaCredentialsHotReloadAndBackfillSafe(t *testing.T) {
	ctx := context.Background()
	database := gy2bOpenDB(t)

	if err := database.SetConfig(ctx, cloudGuangyaCredsConfigKey, cloudguangya.Credential{
		AccessToken: "old-at-1", RefreshToken: "old-rt-1", ClientID: "cid-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id": "gy-1", "type": "guangya", "name": "gy",
			"config": map[string]any{
				"access_token": "old-at-1", "refresh_token": "old-rt-1", "client_id": "cid-1",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cli := cloudguangya.NewClient(cloudguangya.Config{})
	LoadCloudGuangyaCredentialsFromDB(ctx, database, cli)
	srv := NewServer(Dependencies{DB: database, CloudGuangya: cli})

	payload := []byte(`{"access_token":"new-at-1","refresh_token":"new-rt-1","client_id":"cid-2","root_id":"root-2"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/setting/guangyacredentials", bytes.NewReader(payload))
	req.SetPathValue("key", "guangyacredentials")
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyPrincipal, &Principal{
		AuthMethod: "jwt", Interactive: true,
	}))
	rec := httptest.NewRecorder()
	srv.handleSetSetting(rec, req)

	var apiResp APIResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &apiResp)
	if rec.Code != http.StatusOK || !apiResp.Success {
		t.Fatalf("POST guangyacredentials failed: %d %s", rec.Code, rec.Body.String())
	}

	// 运行态立即生效
	snap := cli.SnapshotCredential()
	if snap.RefreshToken != "new-rt-1" || snap.AccessToken != "new-at-1" || snap.ClientID != "cid-2" || snap.RootID != "root-2" {
		t.Fatalf("expected runtime credential immediately updated, got %+v", snap)
	}

	// 后续 Backfill + 重新加载不得回滚为旧值
	BackfillCloudGuangyaCredentialsToStorages(ctx, database)
	LoadCloudGuangyaCredentialsFromDB(ctx, database, cli)
	if dbCred := gy2bReadStoredCred(t, database); dbCred.RefreshToken != "new-rt-1" || dbCred.AccessToken != "new-at-1" {
		t.Fatalf("Backfill reverted GuangyaCredentials: %+v", dbCred)
	}
	if snap2 := cli.SnapshotCredential(); snap2.RefreshToken != "new-rt-1" || snap2.AccessToken != "new-at-1" {
		t.Fatalf("Reload after Backfill reverted runtime credential: %+v", snap2)
	}
}

// TestGY2B_GY44_AccessTokenOnlyCredentialPersistsCleanly 验证 GY-44：
// 仅含合法 AccessToken（RefreshToken 为空）的凭据可正常持久化并重载，掩码占位符与全空凭据仍被拦截。
func TestGY2B_GY44_AccessTokenOnlyCredentialPersistsCleanly(t *testing.T) {
	ctx := context.Background()
	database := gy2bOpenDB(t)

	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"id": "st_gy_at", "type": "guangya", "name": "光鸭云盘", "config": map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}

	PersistCloudGuangyaCredentialToDB(database, cloudguangya.Credential{
		AccessToken:  "gy-at-only-valid-token",
		RefreshToken: "",
		UserID:       "uid-at-only",
	})

	cli := cloudguangya.NewClient(cloudguangya.Config{})
	LoadCloudGuangyaCredentialsFromDB(ctx, database, cli)
	if !cli.HasAuth() || cli.SnapshotCredential().AccessToken != "gy-at-only-valid-token" {
		t.Fatalf("expected AT-only credential persisted and reloaded, got %+v", cli.SnapshotCredential())
	}

	// 掩码占位符不得覆盖真实凭据
	PersistCloudGuangyaCredentialToDB(database, cloudguangya.Credential{
		AccessToken:  "gy******en",
		RefreshToken: "",
	})
	if dbCred := gy2bReadStoredCred(t, database); dbCred.AccessToken != "gy-at-only-valid-token" {
		t.Fatalf("masked placeholder must not overwrite stored credential, got %+v", dbCred)
	}
}

// TestGY2B_GY26_GY27_OfflineTasksPaginationStateAndRetryAPI 验证 GY-26 与 GY-27：
// 1. GET /offline/tasks 将 1-based page 正确转为 0-based 传给上游，第 0 页首页任务完整返回；
// 2. 响应包含规范化 state / status_label / status_text / retryable；
// 3. POST /offline/retry 支持 task_ids/task_id 精确重试与空体按 [3,5] 自动查询重试，上游 code!=0 返回失败。
func TestGY2B_GY26_GY27_OfflineTasksPaginationStateAndRetryAPI(t *testing.T) {
	var (
		mu             sync.Mutex
		requestedPages []int
		retryCalls     [][]string
		forceErrCode   atomic.Bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if forceErrCode.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 128, "msg": ""})
			return
		}
		switch r.URL.Path {
		case "/cloudcollection/v1/list_task":
			var body struct {
				Page   int   `json:"page"`
				Status []int `json:"status"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if len(body.Status) == 0 {
				requestedPages = append(requestedPages, body.Page)
			}
			mu.Unlock()
			if body.Page == 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 4,
						"list": []map[string]any{
							{"taskId": "t-done", "fileName": "done.mkv", "status": 2, "progress": 100},
							{"taskId": "t-fail", "fileName": "fail.mkv", "status": 3, "progress": 10},
							{"taskId": "t-cancel", "fileName": "cancel.mkv", "status": 4, "progress": 40},
							{"taskId": "t-partial", "fileName": "partial.mkv", "status": 5, "progress": 80},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": 4, "list": []any{}},
			})
		case "/cloudcollection/v2/retry_task":
			var body struct {
				TaskIDs []string `json:"taskIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			retryCalls = append(retryCalls, append([]string(nil), body.TaskIDs...))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cli := cloudguangya.NewClient(cloudguangya.Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(cloudguangya.Credential{AccessToken: "at", RefreshToken: "rt"})
	srv := NewServer(Dependencies{CloudGuangya: cli})

	// 1. 分页校验：默认 / page=1 / page=0 均访问上游 page=0；page=2 访问上游 page=1
	for _, target := range []string{
		"/api/v1/cloud/guangya/offline/tasks",
		"/api/v1/cloud/guangya/offline/tasks?page=1",
		"/api/v1/cloud/guangya/offline/tasks?page=0",
	} {
		rec := gy2bDoReq(srv.handleCloudGuangyaOfflineTasks, http.MethodGet, target, nil)
		var out struct {
			Success bool `json:"success"`
			Total   int  `json:"total"`
			Page    int  `json:"page"`
			Tasks   []struct {
				TaskID      string `json:"task_id"`
				Status      int    `json:"status"`
				StatusText  string `json:"status_text"`
				StatusLabel string `json:"status_label"`
				State       string `json:"state"`
				Retryable   bool   `json:"retryable"`
			} `json:"tasks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s failed: %v", target, err)
		}
		if !out.Success || out.Total != 4 || out.Page != 1 || len(out.Tasks) != 4 {
			t.Fatalf("expected 4 tasks on page 1 for %s, got %+v", target, out)
		}
		byID := map[string]struct {
			state, label, text string
			retryable          bool
		}{}
		for _, task := range out.Tasks {
			byID[task.TaskID] = struct {
				state, label, text string
				retryable          bool
			}{task.State, task.StatusLabel, task.StatusText, task.Retryable}
		}
		if byID["t-done"].state != "completed" || byID["t-done"].label != "已完成" || byID["t-done"].retryable {
			t.Fatalf("unexpected t-done mapping: %+v", byID["t-done"])
		}
		if byID["t-fail"].state != "failed" || byID["t-fail"].label != "失败" || !byID["t-fail"].retryable {
			t.Fatalf("unexpected t-fail mapping: %+v", byID["t-fail"])
		}
		if byID["t-cancel"].state != "cancelled" || byID["t-cancel"].label != "已取消" || byID["t-cancel"].retryable {
			t.Fatalf("unexpected t-cancel mapping: %+v", byID["t-cancel"])
		}
		if byID["t-partial"].state != "partial" || byID["t-partial"].label != "部分完成" || !byID["t-partial"].retryable {
			t.Fatalf("unexpected t-partial mapping: %+v", byID["t-partial"])
		}
	}
	_ = gy2bDoReq(srv.handleCloudGuangyaOfflineTasks, http.MethodGet, "/api/v1/cloud/guangya/offline/tasks?page=2", nil)

	mu.Lock()
	gotPages := append([]int(nil), requestedPages...)
	mu.Unlock()
	if !reflect.DeepEqual(gotPages, []int{0, 0, 0, 1}) {
		t.Fatalf("expected upstream 0-based pages [0 0 0 1], got %v", gotPages)
	}

	// 2. 重试：显式 task_ids + task_id 与空 body {}
	rec1 := gy2bDoReq(srv.handleCloudGuangyaOfflineRetry, http.MethodPost, "/api/v1/cloud/guangya/offline/retry", map[string]any{
		"task_ids": []string{"t-a", "t-b"},
		"task_id":  "t-c",
	})
	if !strings.Contains(rec1.Body.String(), `"success":true`) {
		t.Fatalf("explicit retry failed: %s", rec1.Body.String())
	}

	rec2 := gy2bDoReq(srv.handleCloudGuangyaOfflineRetry, http.MethodPost, "/api/v1/cloud/guangya/offline/retry", map[string]any{})
	if !strings.Contains(rec2.Body.String(), `"success":true`) {
		t.Fatalf("default retry failed: %s", rec2.Body.String())
	}

	mu.Lock()
	gotRetries := append([][]string(nil), retryCalls...)
	mu.Unlock()
	if len(gotRetries) != 2 ||
		!reflect.DeepEqual(gotRetries[0], []string{"t-a", "t-b", "t-c"}) ||
		!reflect.DeepEqual(gotRetries[1], []string{"t-fail", "t-partial"}) {
		t.Fatalf("unexpected retry taskIds: %v", gotRetries)
	}

	// 3. 上游 code=128 msg="" 时返回 success:false
	forceErrCode.Store(true)
	recErr := gy2bDoReq(srv.handleCloudGuangyaOfflineRetry, http.MethodPost, "/api/v1/cloud/guangya/offline/retry", map[string]any{
		"task_ids": []string{"t-a"},
	})
	if !strings.Contains(recErr.Body.String(), `"success":false`) {
		t.Fatalf("expected success:false on code=128, got %s", recErr.Body.String())
	}
}

// TestGY2B_GY47_GY48_OfflineSubmitResolveValidationBatchCtxAndURLResInfo 验证 GY-47 与 GY-48：
// 1. /offline/resolve 与 /offline/submit 拦截非法协议、拦截超过 50 条的批量提交；
// 2. 合法 HTTP / ed2k 链接保留 urlResInfo / emuleResInfo 文件名与大小；
// 3. 请求上下文取消时批量循环立即退出。
func TestGY2B_GY47_GY48_OfflineSubmitResolveValidationBatchCtxAndURLResInfo(t *testing.T) {
	var (
		mu          sync.Mutex
		resolvedURL []string
		createdURL  []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cloudcollection/v1/resolve_res":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			resolvedURL = append(resolvedURL, body.URL)
			mu.Unlock()
			if strings.HasPrefix(strings.ToLower(body.URL), "ed2k://") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"resType":      3,
						"url":          body.URL,
						"emuleResInfo": map[string]any{"fileName": "ED2K.Real.Name.mkv", "fileSize": int64(734003200)},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"resType":    2,
					"url":        body.URL,
					"urlResInfo": map[string]any{"fileName": "Movie.2026.1080p.mkv", "fileSize": int64(2147483648)},
				},
			})
		case "/cloudcollection/v1/create_task":
			var body struct {
				URL string `json:"url"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdURL = append(createdURL, body.URL)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"taskId": "task-ok", "url": body.URL},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cli := cloudguangya.NewClient(cloudguangya.Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(cloudguangya.Credential{AccessToken: "at", RefreshToken: "rt"})
	srv := NewServer(Dependencies{CloudGuangya: cli})

	// 1. /offline/resolve 拒绝非法协议（400，0 上游请求）
	rec := gy2bDoReq(srv.handleCloudGuangyaOfflineResolve, http.MethodPost, "/api/v1/cloud/guangya/offline/resolve", map[string]any{
		"url": "file:///etc/passwd",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for file:// in resolve, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. /offline/submit 超出 50 条批量上限直接 400（0 上游请求）
	tooMany := make([]string, 0, 55)
	for i := range 55 {
		tooMany = append(tooMany, fmt.Sprintf("https://example.com/files/m-%02d.mkv", i))
	}
	rec = gy2bDoReq(srv.handleCloudGuangyaOfflineSubmit, http.MethodPost, "/api/v1/cloud/guangya/offline/submit", map[string]any{
		"urls": tooMany,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for batch >50, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. 全部为非法协议时直接 400（0 上游请求）
	rec = gy2bDoReq(srv.handleCloudGuangyaOfflineSubmit, http.MethodPost, "/api/v1/cloud/guangya/offline/submit", map[string]any{
		"urls": []string{"file:///etc/passwd", "ftp://127.0.0.1/a.mkv", "bare-invalid-token"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when all links invalid, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. 混合非法与合法（HTTP + ed2k）：非法链接 0 到达上游记入 failed，合法链接正确返回真实文件名与大小
	ed2kLink := "ed2k://|file|ED2K.Real.Name.mkv|734003200|0123456789ABCDEF0123456789ABCDEF|/"
	rec = gy2bDoReq(srv.handleCloudGuangyaOfflineSubmit, http.MethodPost, "/api/v1/cloud/guangya/offline/submit", map[string]any{
		"urls": []string{
			"file:///etc/passwd",
			"https://cdn.example.com/dl/",
			ed2kLink,
		},
	})
	var submitOut struct {
		Success bool `json:"success"`
		Data    struct {
			Submitted []struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
			} `json:"submitted"`
			Failed []map[string]any `json:"failed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &submitOut); err != nil {
		t.Fatalf("decode submit failed: %v", err)
	}
	if rec.Code != http.StatusOK || !submitOut.Success || len(submitOut.Data.Submitted) != 2 || len(submitOut.Data.Failed) != 1 {
		t.Fatalf("expected 2 submitted + 1 local failed, got %d %s", rec.Code, rec.Body.String())
	}
	if submitOut.Data.Submitted[0].Name != "Movie.2026.1080p.mkv" || submitOut.Data.Submitted[0].Size != 2147483648 {
		t.Fatalf("HTTP urlResInfo lost: %+v", submitOut.Data.Submitted[0])
	}
	if submitOut.Data.Submitted[1].Name != "ED2K.Real.Name.mkv" || submitOut.Data.Submitted[1].Size != 734003200 {
		t.Fatalf("ed2k emuleResInfo lost: %+v", submitOut.Data.Submitted[1])
	}

	mu.Lock()
	if len(resolvedURL) != 2 || len(createdURL) != 2 {
		t.Fatalf("illegal URLs must never hit upstream: resolved=%v created=%v", resolvedURL, createdURL)
	}
	mu.Unlock()

	// 5. 上下文取消后批量循环立即中止，不发任何上游请求
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	bodyBytes, _ := json.Marshal(map[string]any{
		"urls": []string{"https://cdn.example.com/1.mkv", "https://cdn.example.com/2.mkv"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/guangya/offline/submit", bytes.NewReader(bodyBytes)).WithContext(canceledCtx)
	req.Header.Set("Content-Type", "application/json")
	recCancel := httptest.NewRecorder()
	srv.handleCloudGuangyaOfflineSubmit(recCancel, req)
	mu.Lock()
	afterCancelCount := len(resolvedURL)
	mu.Unlock()
	if afterCancelCount != 2 {
		t.Fatalf("expected 0 additional upstream calls after ctx cancel, got %d", afterCancelCount-2)
	}
}

// TestGY2B_GY10_GY49_StorageListAndMCPCachePoisonGuardAndOfflineFallback 验证 GY-10 与 GY-49：
// 1. handleStorageList 仅传未缓存 fileid 或伪造 path+fileid 时严禁拼凑根路径写入 cloud_file_cache；
// 2. 真实 path+fileid 经核验后正常写入缓存并支持按 fid 删除目录同步清理 STRM；
// 3. MCP listCloudGuangyaFiles 未解析父路径时不返回伪造根路径、不污染缓存、PreviewDeleteCloudFile 不绕过保护根；
// 4. MCP listCloudGuangyaFiles 离线/异常回退按 path 先查 GetCloudFileCacheByPath 解析真实 RemoteFileID 再查子项。
func TestGY2B_GY10_GY49_StorageListAndMCPCachePoisonGuardAndOfflineFallback(t *testing.T) {
	ctx := context.Background()
	database := gy2bOpenDB(t)

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "光鸭电影库",
			"library_storage": "guangya",
			"library_path":    "/Media/Movies",
		},
	}); err != nil {
		t.Fatal(err)
	}

	var listShouldFail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			if listShouldFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "upstream down"})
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
			switch pid {
			case "0":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 2,
						"list": []map[string]any{
							{"fileId": "dir-rp", "parentId": "0", "fileName": "RealParent", "resType": 2},
							{"fileId": "dir-movies", "parentId": "0", "fileName": "Movies", "resType": 2},
						},
					},
				})
			case "dir-rp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "dir-sub", "parentId": "dir-rp", "fileName": "DirA", "resType": 2},
						},
					},
				})
			case "dir-movies":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "file-m1", "parentId": "dir-movies", "fileName": "Cached.Movie.mkv", "resType": 1, "fileSize": 8192},
						},
					},
				})
			case "dir-protected":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "file-protected-1", "parentId": "dir-protected", "fileName": "Protected.Film.mkv", "resType": 1, "fileSize": 4096},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": 0, "list": []any{}}})
			}
		case "/nd.bizuserres.s/v1/file/delete_file":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"taskId": "del-ok"},
			})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"status": 2},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	gyCli.SyncCredential(cloudguangya.Credential{AccessToken: "at", RefreshToken: "rt", RootID: "0"})

	strmRoot := t.TempDir()
	strmFile := filepath.Join(strmRoot, "Ep01.strm")
	if err := os.WriteFile(strmFile, []byte("http://127.0.0.1/redirect/ep01.strm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     strmFile,
		MediaRelPath: "DirA/Ep01.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "file-in-dir",
		CloudPath:    "/RealParent/DirA/Ep01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:        domain.PathProjector{CloudRoot: "/", StrmRoot: strmRoot},
		AllowedStrmRoots: []string{strmRoot},
		Store:            database,
	})
	strmWriter.SetPathGuard([]string{strmRoot}, nil, nil)

	srv := NewServer(Dependencies{DB: database, CloudGuangya: gyCli, StrmWriter: strmWriter})

	// 1. handleStorageList 仅传未缓存 fileid（不传 path）：不返回伪造根路径、不写入 DB cloud_file_cache
	rec := gy2bDoReq(srv.handleStorageList, http.MethodPost, "/api/v1/storage/list", map[string]any{
		"storage": "guangya",
		"fileid":  "dir-protected",
	})
	var listItems []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &listItems); err != nil || len(listItems) != 1 {
		t.Fatalf("storage list by fid failed: %d %s", rec.Code, rec.Body.String())
	}
	if gotPath, _ := listItems[0]["path"].(string); gotPath != "" {
		t.Fatalf("unverified fid-only list must not forge root path, got %q", gotPath)
	}
	if cached, _ := database.GetCloudFileCacheByID(ctx, "guangya", "file-protected-1"); cached != nil {
		t.Fatalf("unverified fid-only list must not poison DB cache, got %+v", cached)
	}

	// 2. handleStorageList 传 fileid + 伪造 path="/BogusPath"：交叉核验失败，绝不污染 dir-sub 缓存
	rec = gy2bDoReq(srv.handleStorageList, http.MethodPost, "/api/v1/storage/list", map[string]any{
		"storage": "guangya",
		"fileid":  "dir-rp",
		"path":    "/BogusPath",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("list with bogus path failed: %d %s", rec.Code, rec.Body.String())
	}
	if cachedDir, _ := database.GetCloudFileCacheByID(ctx, "guangya", "dir-sub"); cachedDir != nil {
		t.Fatalf("bogus path must not poison dir-sub cache, got %+v", cachedDir)
	}

	// 3. 传真实 path="/RealParent" + fileid="dir-rp"：核验通过，正常缓存 /RealParent/DirA 并正确联动删 STRM
	rec = gy2bDoReq(srv.handleStorageList, http.MethodPost, "/api/v1/storage/list", map[string]any{
		"storage": "guangya",
		"fileid":  "dir-rp",
		"path":    "/RealParent",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("list with real path failed: %d %s", rec.Code, rec.Body.String())
	}
	if cachedDir, _ := database.GetCloudFileCacheByID(ctx, "guangya", "dir-sub"); cachedDir == nil || cachedDir.CloudPath != "/RealParent/DirA" {
		t.Fatalf("verified real path should cache /RealParent/DirA, got %+v", cachedDir)
	}
	delRec := gy2bDoReq(srv.handleStorageDelete, http.MethodPost, "/api/v1/storage/delete", map[string]any{
		"storage": "guangya",
		"fileid":  "dir-sub",
	})
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"success":true`) {
		t.Fatalf("delete dir-sub failed: %d %s", delRec.Code, delRec.Body.String())
	}
	if _, err := os.Stat(strmFile); !os.IsNotExist(err) {
		t.Fatalf("expected STRM cleaned on verified dir delete, stat err=%v", err)
	}

	// 4. MCP listCloudGuangyaFiles 未解析父路径时严禁写缓存且 PreviewDeleteCloudFile 不得绕过保护目录
	adapter := newMCPCloudAdapter(Dependencies{DB: database, CloudGuangya: gyCli})
	mcpItems, err := adapter.ListCloudFiles(ctx, "guangya", "/", "dir-protected", 50)
	if err != nil || len(mcpItems) != 1 {
		t.Fatalf("MCP ListCloudFiles by fid failed: err=%v items=%+v", err, mcpItems)
	}
	if mcpItems[0].Path != "" {
		t.Fatalf("MCP list by uncached fid must not forge root path, got %q", mcpItems[0].Path)
	}
	if cached, _ := database.GetCloudFileCacheByID(ctx, "guangya", "file-protected-1"); cached != nil {
		t.Fatalf("MCP list must not poison cloud_file_cache, got %+v", cached)
	}
	if preview, perr := adapter.PreviewDeleteCloudFile(ctx, "guangya", "", "file-protected-1", false); perr == nil {
		t.Fatalf("PreviewDeleteCloudFile must refuse unverified forged path, got preview=%+v", preview)
	}

	// 5. GY-49：先在线填充 "/" 与 "/Movies" 缓存，随后分别验证远端报错回退与未授权离线回退
	if _, err := adapter.ListCloudFiles(ctx, "guangya", "/", "", 50); err != nil {
		t.Fatalf("seed root cache failed: %v", err)
	}
	if live, err := adapter.ListCloudFiles(ctx, "guangya", "/Movies", "", 50); err != nil || len(live) != 1 {
		t.Fatalf("seed /Movies cache failed: err=%v items=%+v", err, live)
	}

	// 5a. 远端异常时回退 DB 缓存（先通过 GetCloudFileCacheByPath 解析 dir-movies）
	listShouldFail.Store(true)
	gyCli.InvalidateCache()
	errFallback, err := adapter.ListCloudFiles(ctx, "guangya", "/Movies", "", 50)
	if err != nil || len(errFallback) != 1 || errFallback[0].FileID != "file-m1" {
		t.Fatalf("expected error fallback to hit cached /Movies child file-m1, got err=%v items=%+v", err, errFallback)
	}

	// 5b. 未授权离线模式回退 DB 缓存（子目录 "/Movies" 与根目录 "/" 均命中）
	gyCli.SyncCredential(cloudguangya.Credential{})
	offlineSub, err := adapter.ListCloudFiles(ctx, "guangya", "/Movies", "", 50)
	if err != nil || len(offlineSub) != 1 || offlineSub[0].FileID != "file-m1" {
		t.Fatalf("expected offline fallback to hit cached /Movies child file-m1, got err=%v items=%+v", err, offlineSub)
	}
	offlineRoot, err := adapter.ListCloudFiles(ctx, "guangya", "/", "", 50)
	if err != nil || len(offlineRoot) < 2 {
		t.Fatalf("expected offline fallback on root '/' to return cached dirs, got err=%v items=%+v", err, offlineRoot)
	}
}
