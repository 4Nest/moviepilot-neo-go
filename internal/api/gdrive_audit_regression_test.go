package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func makeTestRSAPEM(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func withAdminPrincipal(req *http.Request) *http.Request {
	p := &Principal{
		Interactive: true,
		AuthMethod:  "jwt",
		Payload:     &auth.TokenPayload{Sub: 1, Username: "admin", SuperUser: true},
		User:        &db.User{ID: 1, Name: "admin", IsActive: true, IsSuperuser: true},
	}
	return req.WithContext(context.WithValue(req.Context(), ctxKeyPrincipal, p))
}

// TestAuditRegression_GDriveSettingsAndAuthAPI 回归覆盖 GD-02 / GD-03 / GD-04 / GD-05 / GD-08 / GD-09 / GD-10 / GD-45。
func TestAuditRegression_GDriveSettingsAndAuthAPI(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "gd_api.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var (
		mu             sync.Mutex
		tokenCalls     int
		seenAboutAuths []string
		seenExchangeID string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			mu.Lock()
			tokenCalls++
			seenExchangeID = r.Form.Get("client_id")
			mu.Unlock()
			if r.Form.Get("client_id") == "bad-draft-cid" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client", "error_description": "wrong client"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-at-from-token-ep",
				"refresh_token": "fresh-rt-from-token-ep",
				"expires_in":    3600,
			})
		case "/drive/v3/about":
			mu.Lock()
			seenAboutAuths = append(seenAboutAuths, r.Header.Get("Authorization"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":         map[string]any{"displayName": "User", "emailAddress": "u@example.com"},
				"storageQuota": map[string]any{"limit": "1000000", "usage": "1000"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{
		APIBaseURL:   upstream.URL,
		TokenURL:     upstream.URL + "/token",
		AllowAnyHost: true,
		APIQPS:       -1,
		OnTokenRefreshed: func(cred cloudgdrive.Credential) {
			PersistCloudGDriveCredentialToDB(database, cred)
		},
	})
	srv := NewServer(Dependencies{DB: database, CloudGDrive: gdCli})

	doSetting := func(method, key string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, "/api/v1/system/setting/"+key, &buf)
		req.SetPathValue("key", key)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req = withAdminPrincipal(req)
		rec := httptest.NewRecorder()
		if method == http.MethodGet {
			srv.handleGetSetting(rec, req)
		} else {
			srv.handleSetSetting(rec, req)
		}
		return rec
	}

	// 1. GD-02：SA 模式下读取脱敏 Storages 与 GoogleDriveCredentials 后保存，不得返回 422 且私钥无损保留
	pemKey := makeTestRSAPEM(t)
	saCred := cloudgdrive.Credential{
		AuthMode: cloudgdrive.AuthModeServiceAccount,
		ServiceAccounts: []cloudgdrive.ServiceAccountKey{{
			Type:         "service_account",
			ClientEmail:  "sa1@proj.iam.gserviceaccount.com",
			PrivateKeyID: "kid-1",
			PrivateKey:   pemKey,
			TokenURI:     "https://oauth2.googleapis.com/token",
		}},
		ProxyMode: cloudgdrive.ProxyModeCustom,
		ProxyURL:  "http://alice:superSecret@127.0.0.1:7890",
	}
	_ = database.SetConfig(ctx, "Storages", []map[string]any{
		{"id": "st-local", "name": "本地存储", "type": "local", "config": map[string]any{}},
		{"id": "st-gd", "name": "Google Drive", "type": "gdrive", "config": map[string]any{}},
	})
	PersistCloudGDriveCredentialToDB(database, saCred)
	LoadCloudGDriveCredentialsFromDB(ctx, database, gdCli)

	// 读取脱敏 Storages 并回传保存（仅修改 local 名称）
	recGet := doSetting(http.MethodGet, "Storages", nil)
	var getStoragesResp struct {
		Data struct {
			Value []map[string]any `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &getStoragesResp); err != nil {
		t.Fatalf("decode Storages failed: %v", err)
	}
	getStoragesResp.Data.Value[0]["name"] = "本地存储-新"
	recSave := doSetting(http.MethodPost, "Storages", getStoragesResp.Data.Value)
	if recSave.Code != http.StatusOK {
		t.Fatalf("GD-02: saving Storages in SA mode must succeed 200, got %d body=%s", recSave.Code, recSave.Body.String())
	}
	if got := gdCli.SnapshotCredential(); len(got.ServiceAccounts) != 1 || got.ServiceAccounts[0].PrivateKey != pemKey {
		t.Fatalf("GD-02: SA private key must be preserved intact after Storages roundtrip")
	}
	// GD-08：代理密码同样不能被脱敏串覆盖
	if got := gdCli.SnapshotCredential(); got.ProxyURL != "http://alice:superSecret@127.0.0.1:7890" {
		t.Fatalf("GD-08: proxy password must be preserved, got %q", got.ProxyURL)
	}
	if masked := config.MaskProxyURL("http://u:bad#pass@127.0.0.1:7890"); masked != "******" {
		t.Fatalf("GD-08: config.MaskProxyURL must fail-closed on #, got %q", masked)
	}

	// 2. GD-03 / GD-04 / GD-05 / GD-10：
	// 先授权 OAuth2 账号 A
	oauthCred := cloudgdrive.Credential{
		AuthMode:     cloudgdrive.AuthModeOAuth2,
		ClientID:     "oauth-cid-A",
		ClientSecret: "oauth-csec-A",
		RefreshToken: "oauth-rt-A",
		AccessToken:  "oauth-at-A-stale",
		TokenExpiry:  time.Now().Add(time.Hour).Unix(),
		RootID:       "root-A",
	}
	PersistCloudGDriveCredentialToDB(database, oauthCred)
	LoadCloudGDriveCredentialsFromDB(ctx, database, gdCli)

	// GD-03：保存省略 client_id 的空 gdrive Storages 槽位绝不抹空已授权 ClientID
	recEmptySlot := doSetting(http.MethodPost, "Storages", []map[string]any{
		{"id": "st-gd", "name": "Google Drive", "type": "gdrive", "config": map[string]any{}},
	})
	if recEmptySlot.Code != http.StatusOK {
		t.Fatalf("GD-03: save empty gdrive slot failed: %d %s", recEmptySlot.Code, recEmptySlot.Body.String())
	}
	if gotCID := gdCli.SnapshotCredential().ClientID; gotCID != "oauth-cid-A" {
		t.Fatalf("GD-03: empty gdrive Storages slot wiped ClientID, got %q", gotCID)
	}

	// GD-04 + GD-10：通过别名 GDriveCredentials 部分字段更新 root_id，必须生效且不抹除既有密钥
	recPartial := doSetting(http.MethodPost, "GDriveCredentials", map[string]any{"root_id": "root-B"})
	if recPartial.Code != http.StatusOK {
		t.Fatalf("GD-04/10: partial GDriveCredentials save failed: %d %s", recPartial.Code, recPartial.Body.String())
	}
	snapAfterPartial := gdCli.SnapshotCredential()
	if snapAfterPartial.RootID != "root-B" || snapAfterPartial.ClientSecret != "oauth-csec-A" || snapAfterPartial.RefreshToken != "oauth-rt-A" {
		t.Fatalf("GD-04/10: partial alias save must preserve secrets & update root_id, got %+v", snapAfterPartial)
	}

	// GD-05：通过 GoogleDriveCredentials 换绑 refresh_token（保留脱敏 access_token），必须清空旧账号 AT 并向 /token 换新
	recRebind := doSetting(http.MethodPost, "GoogleDriveCredentials", map[string]any{
		"refresh_token": "oauth-rt-B-new",
		"access_token":  "oa******le",
	})
	if recRebind.Code != http.StatusOK {
		t.Fatalf("GD-05: rebind refresh_token failed: %d %s", recRebind.Code, recRebind.Body.String())
	}
	if snapRebind := gdCli.SnapshotCredential(); snapRebind.AccessToken != "" {
		t.Fatalf("GD-05: rebinding refresh_token must clear stale access_token, got %q", snapRebind.AccessToken)
	}
	if _, err := gdCli.Quota(ctx); err != nil {
		t.Fatalf("GD-05: Quota after rebind failed: %v", err)
	}
	mu.Lock()
	lastAuth := seenAboutAuths[len(seenAboutAuths)-1]
	mu.Unlock()
	if lastAuth != "Bearer fresh-at-from-token-ep" {
		t.Fatalf("GD-05: expected fresh token from /token endpoint, got %q", lastAuth)
	}

	// 3. GD-09：handleCloudGDriveTest 修改草稿 client_id 时绝不复用旧 AT；/oauth/exchange 拒绝非法 state 且采纳 state 绑定凭据
	testBody, _ := json.Marshal(map[string]any{"client_id": "bad-draft-cid"})
	reqTest := withAdminPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/test", bytes.NewReader(testBody)))
	recTest := httptest.NewRecorder()
	srv.handleCloudGDriveTest(recTest, reqTest)
	if !strings.Contains(recTest.Body.String(), `"success":false`) {
		t.Fatalf("GD-09: test connection with bad draft client_id must fail instead of reusing old AT, got %s", recTest.Body.String())
	}

	// 非法 state 必须被 /oauth/exchange 拒绝
	badExBody, _ := json.Marshal(map[string]any{"code": "auth-code-1", "state": "forged-state"})
	reqBadEx := withAdminPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/oauth/exchange", bytes.NewReader(badExBody)))
	recBadEx := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthExchange(recBadEx, reqBadEx)
	if !strings.Contains(recBadEx.Body.String(), `"success":false`) {
		t.Fatalf("GD-09: /oauth/exchange must reject forged state, got %s", recBadEx.Body.String())
	}

	// 合法 state 绑定的 client_id 必须优先覆盖旧 snap 并消费一次后拒绝重放
	validState, err := issueGDriveOAuthState(gdriveOAuthStateEntry{
		ClientID:     "state-bound-cid",
		ClientSecret: "state-bound-sec",
		RedirectURI:  "http://127.0.0.1/cb",
	})
	if err != nil {
		t.Fatal(err)
	}
	okExBody, _ := json.Marshal(map[string]any{"code": "auth-code-ok", "state": validState})
	reqOkEx := withAdminPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/oauth/exchange", bytes.NewReader(okExBody)))
	recOkEx := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthExchange(recOkEx, reqOkEx)
	if !strings.Contains(recOkEx.Body.String(), `"success":true`) {
		t.Fatalf("GD-09: valid state exchange failed: %s", recOkEx.Body.String())
	}
	mu.Lock()
	gotExCID := seenExchangeID
	mu.Unlock()
	if gotExCID != "state-bound-cid" {
		t.Fatalf("GD-09: exchange must use state-bound client_id, got %q", gotExCID)
	}
	// 重放同一 state 必须失败
	reqReplay := withAdminPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/oauth/exchange", bytes.NewReader(okExBody)))
	recReplay := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthExchange(recReplay, reqReplay)
	if !strings.Contains(recReplay.Body.String(), `"success":false`) {
		t.Fatalf("GD-09: replayed state must be rejected, got %s", recReplay.Body.String())
	}

	// 4. GD-45：OAuth 回调 HTML 的 postMessage 目标必须为 window.location.origin，严禁通配 '*'
	reqCB := httptest.NewRequest(http.MethodGet, "/api/v1/cloud/gdrive/oauth/callback?error=access_denied", nil)
	recCB := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthCallback(recCB, reqCB)
	cbHTML := recCB.Body.String()
	if !strings.Contains(cbHTML, "window.location.origin") || strings.Contains(cbHTML, ",'*')") {
		t.Fatalf("GD-45: OAuth callback postMessage must target window.location.origin, got %s", cbHTML)
	}
}

// TestAuditRegression_GD35_GD40_StorageOpsGDrive 回归覆盖 GD-35 与 GD-40。
func TestAuditRegression_GD35_GD40_StorageOpsGDrive(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "gd_ops.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var patchCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			// 冷缓存场景模拟伪造路径查不到
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "root":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "0ARoot", "name": "My Drive", "mimeType": cloudgdrive.FolderMimeType})
			case "d-secret":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-secret", "name": "RealSecretDir", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"0ARoot"}})
			case "f-ok-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-ok-1", "name": "A.mkv", "mimeType": "video/x-matroska", "parents": []string{"0ARoot"}})
			case "f-fail-2":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-fail-2", "name": "B.mkv", "mimeType": "video/x-matroska", "parents": []string{"0ARoot"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			patchCalls.Add(1)
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			if fid == "f-fail-2" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"partial fail"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"0ARoot"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{APIBaseURL: upstream.URL, AllowAnyHost: true, APIQPS: -1})
	gdCli.SyncCredential(cloudgdrive.Credential{AuthMode: cloudgdrive.AuthModeOAuth2, AccessToken: "at-ops", TokenExpiry: time.Now().Add(time.Hour).Unix()})
	srv := NewServer(Dependencies{DB: database, CloudGDrive: gdCli})

	// GD-40：冷缓存下同时传 fileid=d-secret 与伪造 path=/Fake/File.mkv 必须调 GetFileDetail 校验并标记 PathIDConflict=true
	resolved := srv.resolveCloudItemForOp(ctx, "gdrive", "d-secret", "/Fake/File.mkv", "file", "File.mkv")
	if !resolved.ServerDirKnown || !resolved.ServerIsDir || !resolved.PathIDConflict {
		t.Fatalf("GD-40: fake path with real dir fileid must be caught via GetFileDetail, got %+v", resolved)
	}

	// GD-35：批量删除 2 项（第 1 项成功、第 2 项失败）必须精确汇报 succeeded=1, failed=1
	delBody, _ := json.Marshal(storageDeleteRequest{
		Storage: "gdrive",
		Items: []storageOpItem{
			{Storage: "gdrive", FileID: "f-ok-1", Path: "/A.mkv", Type: "file", Name: "A.mkv"},
			{Storage: "gdrive", FileID: "f-fail-2", Path: "/B.mkv", Type: "file", Name: "B.mkv"},
		},
	})
	// 预先插入云文件缓存使路径与 ID 一致通过校验
	_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{StorageSlug: "gdrive", RemoteFileID: "f-ok-1", CloudPath: "/A.mkv"})
	_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{StorageSlug: "gdrive", RemoteFileID: "f-fail-2", CloudPath: "/B.mkv"})
	reqDel := withAdminPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/storage/delete", bytes.NewReader(delBody)))
	reqDel.Header.Set("Content-Type", "application/json")
	recDel := httptest.NewRecorder()
	srv.handleStorageDelete(recDel, reqDel)
	var delResp storageBatchResponse
	if err := json.Unmarshal(recDel.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete resp failed: %v body=%s", err, recDel.Body.String())
	}
	if delResp.Succeeded != 1 || delResp.Failed != 1 {
		t.Fatalf("GD-35: partial batch delete must report succeeded=1 failed=1, got %+v", delResp)
	}
}
