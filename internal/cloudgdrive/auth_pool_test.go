package cloudgdrive

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func generateTestServiceAccount(t *testing.T, email, kid, tokenURI string) ServiceAccountKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return ServiceAccountKey{
		Type:         "service_account",
		ClientEmail:  email,
		PrivateKeyID: kid,
		PrivateKey:   string(pemBytes),
		TokenURI:     tokenURI,
	}
}

func TestCloudGDrive_AuthOAuth2_SAPoolRotation_CredGenIsolation(t *testing.T) {
	ctx := context.Background()

	// 1. ParseServiceAccountsJSON 支持单对象、JSON 数组与多段拼接 JSON，并拒绝无效私钥
	sa1 := generateTestServiceAccount(t, "sa1@proj.iam.gserviceaccount.com", "k1", "")
	sa2 := generateTestServiceAccount(t, "sa2@proj.iam.gserviceaccount.com", "k2", "")
	arrRaw, _ := json.Marshal([]ServiceAccountKey{sa1, sa2})
	parsedArr, err := ParseServiceAccountsJSON(string(arrRaw))
	if err != nil || len(parsedArr) != 2 {
		t.Fatalf("ParseServiceAccountsJSON array failed: len=%d err=%v", len(parsedArr), err)
	}
	single1, _ := json.Marshal(sa1)
	single2, _ := json.Marshal(sa2)
	parsedConcat, err := ParseServiceAccountsJSON(string(single1) + "\n" + string(single2))
	if err != nil || len(parsedConcat) != 2 {
		t.Fatalf("ParseServiceAccountsJSON concat failed: len=%d err=%v", len(parsedConcat), err)
	}
	if _, err := ParseServiceAccountsJSON(`{"client_email":"bad@x.com","private_key":"not-pem"}`); err == nil {
		t.Fatal("expected invalid private key rejected")
	}

	// 2. Service Account 池遇 403 userRateLimitExceeded 自动冷却 SA#1 并平滑切换至 SA#2 重试成功
	var (
		tokenCalls atomic.Int32
		apiCalls   atomic.Int32
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			n := tokenCalls.Add(1)
			tok := "tok-sa-1"
			if n >= 2 {
				tok = "tok-sa-2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": tok,
				"expires_in":   3600,
				"token_type":   "Bearer",
			})
		case "/drive/v3/about":
			apiCalls.Add(1)
			if r.Header.Get("Authorization") == "Bearer tok-sa-1" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    403,
						"message": "User rate limit exceeded",
						"errors":  []map[string]any{{"reason": "userRateLimitExceeded"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":         map[string]any{"displayName": "SA2", "emailAddress": "sa2@proj.iam.gserviceaccount.com"},
				"storageQuota": map[string]any{"limit": "0", "usage": "1048576"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sa1.TokenURI = srv.URL + "/token"
	sa2.TokenURI = srv.URL + "/token"
	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		TokenURL:     srv.URL + "/token",
		AllowAnyHost: true,
		APIQPS:       -1,
	})
	cli.SyncCredential(Credential{
		AuthMode:        AuthModeServiceAccount,
		ServiceAccounts: []ServiceAccountKey{sa1, sa2},
		DriveID:         "sd-team-1",
	})

	q, err := cli.Quota(ctx)
	if err != nil {
		t.Fatalf("expected SA rotation succeed on SA2, got err=%v", err)
	}
	if q.UserEmail != "sa2@proj.iam.gserviceaccount.com" || !q.Unlimited || q.TotalBytes != 0 {
		t.Fatalf("unexpected quota after rotation: %+v", q)
	}
	total, avail, cooling := cli.PoolStatus()
	if total != 2 || avail != 1 || cooling != 1 {
		t.Fatalf("unexpected pool status: total=%d avail=%d cooling=%d", total, avail, cooling)
	}

	// 3. CK-03 / CK-04 切号代际隔离：账号 A ListDir 与 ResolveDirectLink 阻塞期间切换至账号 B，旧响应严禁污染账号 B 缓存
	subEntered := make(chan struct{})
	releaseSub := make(chan struct{})
	var enterOnce sync.Once
	var bListCalls atomic.Int32

	srvIso := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/drive/v3/files" {
			if auth == "Bearer tok-acct-B" {
				bListCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
				return
			}
			enterOnce.Do(func() { close(subEntered) })
			<-releaseSub
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "fileA-secret", "name": "SecretA.mkv", "mimeType": "video/x-matroska", "size": "1024", "parents": []string{"root"}},
				},
			})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/drive/v3/files/") {
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       fid,
				"name":     fid + ".mkv",
				"mimeType": "video/x-matroska",
				"size":     "2048",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srvIso.Close()

	cliIso := NewClient(Config{APIBaseURL: srvIso.URL, AllowAnyHost: true, APIQPS: -1})
	cliIso.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		ClientID:    "cid-A",
		AccessToken: "tok-acct-A",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
	})

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		_, _ = cliIso.ListDir(ctx, "root", "/")
	}()
	<-subEntered
	// 切号至账号 B，随后放行账号 A
	cliIso.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		ClientID:    "cid-B",
		AccessToken: "tok-acct-B",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
	})
	close(releaseSub)
	<-doneA

	if _, leaked := cliIso.LookupCachedItemByID("fileA-secret"); leaked {
		t.Fatal("CK-03: account A item leaked into account B idIndex")
	}
	if _, err := cliIso.GetCloudItem(ctx, "/SecretA.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CK-03: account B GetCloudItem should query upstream and return ErrNotFound, got err=%v", err)
	}
	if bListCalls.Load() == 0 {
		t.Fatal("CK-03: expected upstream call for account B")
	}

	// 校验 ResolveDirectLink 返回的 ProxyStream 携带当前账号 B 的 Bearer Token（不含 A 的 token）
	linkB, err := cliIso.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-b-1"})
	if err != nil || !linkB.ProxyStream || linkB.Headers["Authorization"] != "Bearer tok-acct-B" {
		t.Fatalf("CK-04: unexpected linkB=%+v err=%v", linkB, err)
	}
	if strings.Contains(linkB.URL, "tok-acct-B") {
		t.Fatalf("security: access_token must NEVER appear in URL: %s", linkB.URL)
	}
}
