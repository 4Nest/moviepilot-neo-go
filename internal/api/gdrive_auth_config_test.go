package api

import (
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
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func genTestGDriveSAJSON(t *testing.T, email string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	raw, _ := json.Marshal(map[string]any{
		"type":           "service_account",
		"project_id":     "demo-proj",
		"private_key_id": "kid-1",
		"private_key":    string(pemBytes),
		"client_email":   email,
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	return string(raw)
}

func TestGDriveAPI_ConfigMasking_OAuthStateReplay_ProxyFailClosed_UsageUnlimited(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gdrive_api.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// Mock Google API + OAuth2 端点
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-oauth-exchanged-secret",
				"refresh_token": "rt-oauth-exchanged-secret",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/about":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"displayName":  "Workspace Unlimited",
					"emailAddress": "alice@example.org",
				},
				"storageQuota": map[string]any{
					"limit": "0", // Shared Drive / Workspace 无限容量
					"usage": "5368709120",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/drives":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"drives": []map[string]any{
					{"id": "0ADriveTeam1", "name": "4K 媒体共享盘"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{
		APIBaseURL:   mockGoogle.URL,
		TokenURL:     mockGoogle.URL + "/token",
		AllowAnyHost: true,
		SessionDir:   filepath.Join(t.TempDir(), "sessions"),
		APIQPS:       -1,
	})

	// 预置一条 gdrive Storages 槽位以验证双向同步与掩码回填
	_ = database.SetConfig(ctx, "Storages", []map[string]any{
		{"id": "st-gd-1", "type": "gdrive", "name": "Google Drive", "config": map[string]any{}},
	})

	srv := NewServer(Dependencies{
		DB:          database,
		CloudGDrive: gdCli,
	})

	// 1. 非法自定义代理必须 Fail-Closed 拒绝
	rrBadProxy := httptest.NewRecorder()
	srv.handleCloudGDriveConfigSave(rrBadProxy, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/config", strings.NewReader(`{
		"auth_mode":"oauth2","client_id":"cid-1","client_secret":"sec-secret-real","proxy_mode":"custom","proxy_url":"ftp://bad.proxy:21"
	}`)))
	if !strings.Contains(rrBadProxy.Body.String(), `"success":false`) {
		t.Fatalf("expected custom bad proxy rejected, got %s", rrBadProxy.Body.String())
	}

	// 2. 正常保存 OAuth2 ClientID/Secret + 自定义代理（含账密）-> 响应必须脱敏绝不含明文
	rrSave := httptest.NewRecorder()
	srv.handleCloudGDriveConfigSave(rrSave, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/config", strings.NewReader(`{
		"auth_mode":"oauth2",
		"client_id":"cid-real-1",
		"client_secret":"cs-super-secret-xyz",
		"refresh_token":"rt-initial-real-999",
		"proxy_mode":"custom",
		"proxy_url":"http://admin:proxypass123@127.0.0.1:7890",
		"delivery_mode":"proxy_stream"
	}`)))
	if !strings.Contains(rrSave.Body.String(), `"success":true`) {
		t.Fatalf("save config failed: %s", rrSave.Body.String())
	}
	if strings.Contains(rrSave.Body.String(), "cs-super-secret-xyz") ||
		strings.Contains(rrSave.Body.String(), "rt-initial-real-999") ||
		strings.Contains(rrSave.Body.String(), "proxypass123") {
		t.Fatalf("response leaked plaintext secret: %s", rrSave.Body.String())
	}

	// 3. 再次保存仅改 root_id 且提交脱敏掩码 "******" -> 原 client_secret / refresh_token / proxy_url 必须完好保留
	rrMask := httptest.NewRecorder()
	srv.handleCloudGDriveConfigSave(rrMask, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/config", strings.NewReader(`{
		"client_secret":"******",
		"refresh_token":"******",
		"proxy_url":"http://admin:****@127.0.0.1:7890",
		"root_id":"folder-root-123"
	}`)))
	if !strings.Contains(rrMask.Body.String(), `"success":true`) {
		t.Fatalf("masked update failed: %s", rrMask.Body.String())
	}
	snap := gdCli.SnapshotCredential()
	if snap.ClientSecret != "cs-super-secret-xyz" || snap.RefreshToken != "rt-initial-real-999" || snap.ProxyURL != "http://admin:proxypass123@127.0.0.1:7890" || snap.RootID != "folder-root-123" {
		t.Fatalf("masked save corrupted stored secrets: %+v", snap)
	}

	// 4. OAuth URL 签发 + Callback 换取 Token + 同一 state 重放必须拒绝
	rrURL := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthURL(rrURL, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/oauth/url", strings.NewReader(`{
		"proxy_mode":"direct"
	}`)))
	var urlResp struct {
		Success bool `json:"success"`
		Data    struct {
			AuthURL string `json:"auth_url"`
			State   string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrURL.Body.Bytes(), &urlResp); err != nil || !urlResp.Success || urlResp.Data.State == "" {
		t.Fatalf("oauth url failed: %s", rrURL.Body.String())
	}
	rrCB := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthCallback(rrCB, httptest.NewRequest(http.MethodGet, "/api/v1/cloud/gdrive/oauth/callback?code=auth-code-1&state="+urlResp.Data.State, nil))
	if rrCB.Code != http.StatusOK || !strings.Contains(rrCB.Body.String(), "授权成功") {
		t.Fatalf("oauth callback failed: code=%d body=%s", rrCB.Code, rrCB.Body.String())
	}
	// 重放同一 state 必须返回 400
	rrReplay := httptest.NewRecorder()
	srv.handleCloudGDriveOAuthCallback(rrReplay, httptest.NewRequest(http.MethodGet, "/api/v1/cloud/gdrive/oauth/callback?code=auth-code-1&state="+urlResp.Data.State, nil))
	if rrReplay.Code != http.StatusBadRequest {
		t.Fatalf("replayed oauth state must be rejected with 400, got %d", rrReplay.Code)
	}

	// 5. /storage/usage/gdrive 对 limit=0 返回 unlimited=true & "无限制"（防前端 NaN%）
	reqUsage := httptest.NewRequest(http.MethodGet, "/api/v1/storage/usage/gdrive", nil)
	reqUsage.SetPathValue("name", "gdrive")
	rrUsage := httptest.NewRecorder()
	srv.handleStorageUsage(rrUsage, reqUsage)
	var usageDoc map[string]any
	if err := json.Unmarshal(rrUsage.Body.Bytes(), &usageDoc); err != nil {
		t.Fatal(err)
	}
	if usageDoc["configured"] != true || usageDoc["unlimited"] != true || usageDoc["total_format"] != "无限制" {
		t.Fatalf("unexpected unlimited usage response: %+v", usageDoc)
	}

	// 6. 列举 Shared Drives 返回 My Drive + 共享云端硬盘
	rrDrives := httptest.NewRecorder()
	srv.handleCloudGDriveListDrives(rrDrives, httptest.NewRequest(http.MethodGet, "/api/v1/cloud/gdrive/drives", nil))
	if !strings.Contains(rrDrives.Body.String(), "0ADriveTeam1") || !strings.Contains(rrDrives.Body.String(), "My Drive") {
		t.Fatalf("unexpected drives response: %s", rrDrives.Body.String())
	}

	// 7. Service Account 池导入保存 -> 状态接口不得泄露 private_key
	saJSON := genTestGDriveSAJSON(t, "worker1@demo-proj.iam.gserviceaccount.com")
	payloadSA, _ := json.Marshal(map[string]any{
		"auth_mode":             "service_account",
		"service_accounts_json": saJSON,
		"proxy_mode":            "direct",
	})
	rrSA := httptest.NewRecorder()
	srv.handleCloudGDriveConfigSave(rrSA, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/config", strings.NewReader(string(payloadSA))))
	if !strings.Contains(rrSA.Body.String(), `"service_account_count":1`) || strings.Contains(rrSA.Body.String(), "PRIVATE KEY") {
		t.Fatalf("SA config response invalid or leaked private key: %s", rrSA.Body.String())
	}

	// 8. 断开连接清空凭据
	rrDisc := httptest.NewRecorder()
	srv.handleCloudGDriveDisconnect(rrDisc, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/gdrive/disconnect", nil))
	if !strings.Contains(rrDisc.Body.String(), `"configured":false`) || gdCli.HasAuth() {
		t.Fatalf("disconnect failed: %s hasAuth=%v", rrDisc.Body.String(), gdCli.HasAuth())
	}

	// 验证 Reload 不会把已清空的凭据复活
	LoadCloudGDriveCredentialsFromDB(ctx, database, gdCli)
	if gdCli.HasAuth() {
		t.Fatal("credentials resurrected after disconnect + reload")
	}
	_ = time.Now()
}
