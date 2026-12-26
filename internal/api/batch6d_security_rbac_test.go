package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

type batch6DAuthInterceptHook struct {
	blockUser string
	reason    string
	calls     atomic.Int32
}

func (h *batch6DAuthInterceptHook) InvokeAuthIntercept(_ context.Context, username string, isSuperuser bool, _ string, _ map[string]any) domain.HookDecision {
	h.calls.Add(1)
	if !isSuperuser && strings.EqualFold(strings.TrimSpace(username), strings.TrimSpace(h.blockUser)) {
		return domain.HookDecision{Allow: false, Reason: h.reason}
	}
	return domain.HookDecision{Allow: true}
}

func (h *batch6DAuthInterceptHook) InvokeSubscribeIntercept(_ context.Context, _ string, _ bool, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

type batch6DBlockingMSAuth struct {
	entered   atomic.Int32
	allIn     chan struct{}
	release   chan struct{}
	allInOnce sync.Once
	target    int32
}

func (m *batch6DBlockingMSAuth) AuthenticateUser(ctx context.Context, _, _ string) (*domain.MediaServerAuthResult, error) {
	if m.entered.Add(1) >= m.target {
		m.allInOnce.Do(func() { close(m.allIn) })
	}
	select {
	case <-m.release:
	case <-ctx.Done():
	}
	return nil, errors.New("mock media server rejected password")
}

func newBatch6DServer(t *testing.T, superPass string, hooks domain.PluginHookInvoker, msAuth domain.MediaServerAuthenticator) (*Server, *db.DB, *auth.Service, *config.BootstrapConfig) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "batch6d_api.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "batch6d_test_secret_key_abcdef123456",
		ResourceSecretKey:                "batch6d_test_res_key_abcdef12345678",
		APIToken:                         "batch6d_test_api_token_123456",
		Superuser:                        "admin",
		SuperuserPassword:                superPass,
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, nil, hooks, nil)
	if msAuth != nil {
		authSvc.SetMediaServerAuth(msAuth)
	}
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}
	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Auth:   authSvc,
		Cache:  cache.NewShardedLRU(64, 2),
	})
	return srv, database, authSvc, boot
}

func batch6DDoReq(srv *Server, method, target, remoteAddr string, headers map[string]string, body []byte) (*httptest.ResponseRecorder, []byte) {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

func batch6DBuildPasskeyAssertion(t *testing.T, priv *ecdsa.PrivateKey, txToken, challenge, origin, rpID, credID string, signCount uint32) []byte {
	t.Helper()
	cdJSON, err := json.Marshal(map[string]any{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    origin,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05 // UP | UV
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	cdHash := sha256.Sum256(cdJSON)
	signed := append(append([]byte{}, authData...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"transaction_token": txToken,
		"credential": map[string]any{
			"id":    credID,
			"rawId": credID,
			"response": map[string]any{
				"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdJSON),
				"authenticatorData": base64.RawURLEncoding.EncodeToString(authData),
				"signature":         base64.RawURLEncoding.EncodeToString(sig),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// TestBatch6D_H10R25_02_PasskeyEnforcesAuthIntercept 回归验证 H10-R25-02：
// 1. 被 auth.intercept 拉黑的非超管用户通过 Passkey 登录同样返回 403 且不推进 sign_count；
// 2. 规范超管豁免 auth.intercept 仍可正常完成 Passkey 登录。
func TestBatch6D_H10R25_02_PasskeyEnforcesAuthIntercept(t *testing.T) {
	ctx := context.Background()
	hook := &batch6DAuthInterceptHook{
		blockUser: "alice",
		reason:    "user blocked by auth.intercept policy",
	}
	srv, database, _, _ := newBatch6DServer(t, "AdminPass!2026", hook, nil)

	aliceHash, err := auth.HashPassword("AlicePass!2026")
	if err != nil {
		t.Fatal(err)
	}
	alice, err := database.CreateUser(ctx, &db.User{
		Name: "alice", HashedPassword: aliceHash, IsActive: true, IsSuperuser: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := database.GetUserByName(ctx, "admin")
	if err != nil || admin == nil {
		t.Fatalf("查询超管失败: %v", err)
	}

	makePK := func(u *db.User, credRaw string) (*ecdsa.PrivateKey, string) {
		priv, kerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if kerr != nil {
			t.Fatal(kerr)
		}
		spki, serr := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		if serr != nil {
			t.Fatal(serr)
		}
		cid := base64.RawURLEncoding.EncodeToString([]byte(credRaw))
		if _, cerr := database.CreatePassKey(ctx, &db.PassKey{
			UserID:        u.ID,
			OwnerIdentity: db.UserOwnerIdentity(u),
			CredentialID:  cid,
			PublicKey:     base64.StdEncoding.EncodeToString(spki),
			SignCount:     0,
			Name:          u.Name + "-key",
		}); cerr != nil {
			t.Fatal(cerr)
		}
		return priv, cid
	}

	alicePriv, aliceCred := makePK(alice, "batch6d-alice-cred-1")
	adminPriv, adminCred := makePK(admin, "batch6d-admin-cred-1")

	// 1. 密码登录被 auth.intercept 拦截 -> 403
	form := url.Values{}
	form.Set("username", "alice")
	form.Set("password", "AlicePass!2026")
	pwRec, pwBody := batch6DDoReq(srv, http.MethodPost, "http://127.0.0.1:3801/api/v1/login/access-token", "203.0.113.10:1111",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if pwRec.Code != http.StatusForbidden {
		t.Fatalf("密码登录应返回 403，实际=%d body=%s", pwRec.Code, pwBody)
	}

	const host = "127.0.0.1:3801"
	const origin = "http://127.0.0.1:3801"
	const rpID = "127.0.0.1"
	pkHdr := map[string]string{"Content-Type": "application/json", "Origin": origin, "Host": host}

	// 2. Alice Passkey 登录必须走 auth.intercept 并被 403 拒绝，且 sign_count 不被污染
	stRec, stBody := batch6DDoReq(srv, http.MethodPost, origin+"/api/v1/mfa/passkey/authenticate/start", "203.0.113.10:1111",
		pkHdr, []byte(`{"username":"alice"}`))
	if stRec.Code != http.StatusOK {
		t.Fatalf("alice passkey start 失败: %d %s", stRec.Code, stBody)
	}
	var stOut struct {
		Data struct {
			TransactionToken string `json:"transaction_token"`
			Options          struct {
				Challenge string `json:"challenge"`
			} `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stBody, &stOut); err != nil {
		t.Fatal(err)
	}
	finPayload := batch6DBuildPasskeyAssertion(t, alicePriv, stOut.Data.TransactionToken, stOut.Data.Options.Challenge, origin, rpID, aliceCred, 1)
	finRec, finBody := batch6DDoReq(srv, http.MethodPost, origin+"/api/v1/mfa/passkey/authenticate/finish", "203.0.113.10:1111", pkHdr, finPayload)
	if finRec.Code != http.StatusForbidden {
		t.Fatalf("H10-R25-02: Passkey 登录必须被 auth.intercept 拦截返回 403，实际=%d body=%s", finRec.Code, finBody)
	}
	pkRow, err := database.GetPassKeyByCredentialID(ctx, aliceCred)
	if err != nil || pkRow == nil || pkRow.SignCount != 0 {
		t.Fatalf("被 auth.intercept 拦截后不应推进 Passkey sign_count: row=%+v err=%v", pkRow, err)
	}

	// 3. 规范超管豁免 auth.intercept 正常通过 Passkey 登录
	hook.blockUser = "admin"
	admStRec, admStBody := batch6DDoReq(srv, http.MethodPost, origin+"/api/v1/mfa/passkey/authenticate/start", "203.0.113.11:1111",
		pkHdr, []byte(`{"username":"admin"}`))
	if admStRec.Code != http.StatusOK {
		t.Fatalf("admin passkey start 失败: %d %s", admStRec.Code, admStBody)
	}
	if err := json.Unmarshal(admStBody, &stOut); err != nil {
		t.Fatal(err)
	}
	admFinPayload := batch6DBuildPasskeyAssertion(t, adminPriv, stOut.Data.TransactionToken, stOut.Data.Options.Challenge, origin, rpID, adminCred, 1)
	admFinRec, admFinBody := batch6DDoReq(srv, http.MethodPost, origin+"/api/v1/mfa/passkey/authenticate/finish", "203.0.113.11:1111", pkHdr, admFinPayload)
	if admFinRec.Code != http.StatusOK {
		t.Fatalf("规范超管应豁免 auth.intercept 正常通过 Passkey 登录，实际=%d body=%s", admFinRec.Code, admFinBody)
	}
}

// TestBatch6D_H10R25_03_AdminPluginAssetsSignAndReadRBAC 回归验证 H10-R25-03：
// 管理员专属插件（GetPluginMemberView == nil）获授 ui:esm 后：
// 1. 普通成员调用 /api/v1/plugin/assets-sign 与 /api/v1/plugin/assets/{id}/... 均必须返回 403；
// 2. 管理员调用上述两接口均正常放行 200。
func TestBatch6D_H10R25_03_AdminPluginAssetsSignAndReadRBAC(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	mediaRoot := filepath.Join(tmpDir, "media")
	strmRoot := filepath.Join(tmpDir, "strm")
	_ = os.MkdirAll(pluginsDir, 0o755)
	_ = os.MkdirAll(mediaRoot, 0o755)
	_ = os.MkdirAll(strmRoot, 0o755)

	plugDir := filepath.Join(pluginsDir, "AdminOnlyUI")
	uiDir := filepath.Join(plugDir, "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	starterDir, err := filepath.Abs(filepath.Join("..", "..", "docs", "plugin-sdk", "templates", "hyrule-starter"))
	if err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "hyrule-starter")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Dir = starterDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("build hyrule-starter failed: %v\n%s", bErr, string(out))
	}

	manifestYAML := `api_version: 1
id: AdminOnlyUI
name: AdminOnlyUI
version: 1.0.0
runtime: binary
binary: ./hyrule-starter
storage_namespace: AdminOnlyUI
permissions:
  - ui:esm
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "admin-panel.js"), []byte("export const adminSecret = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "batch6d_plugin.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "batch6d-plugin-secret-key-0123456789ab",
		ResourceSecretKey:                "batch6d-plugin-res-secret-0123456789ab",
		APIToken:                         "batch6d-plugin-api-token",
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass!2026",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	bus := eventbus.New(32)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	adminUser, _ := database.GetUserByName(ctx, "admin")
	adminJWT, err := authSvc.CreateToken(
		adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}
	memberHash, err := auth.HashPassword("MemberPass!2026")
	if err != nil {
		t.Fatal(err)
	}
	member, err := database.CreateUser(ctx, &db.User{
		Name: "alice", HashedPassword: memberHash, IsActive: true, IsSuperuser: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberJWT, err := authSvc.CreateToken(
		member.ID, member.Name, false, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, member.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "PluginGrants:AdminOnlyUI", map[string]any{
		"plugin_id":  "AdminOnlyUI",
		"version":    "1.0.0",
		"granted":    []string{"ui:esm"},
		"granted_by": "admin",
	}); err != nil {
		t.Fatal(err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:                     database,
		Logs:                   logMgr,
		Bus:                    bus,
		DefaultMediaRoot:       mediaRoot,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		StreamSignSecret:       boot.ResourceSecretKey,
	})
	proxySecret := make([]byte, 32)
	_, _ = rand.Read(proxySecret)
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:      pluginsDir,
		ConfigDir:       tmpDir,
		RunDir:          filepath.Join(tmpDir, "run"),
		ProxySignSecret: proxySecret,
		Superuser:       boot.Superuser,
		CoreVersion:     "test",
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()
	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Auth:          authSvc,
		Cache:         cache.NewShardedLRU(64, 2),
		Bus:           bus,
		Logs:          logMgr,
		PluginManager: mgr,
		PluginHost:    mgr,
	})

	signPayload := []byte(`{"plugin_id":"AdminOnlyUI","path":"ui/admin-panel.js"}`)

	// 1. 普通成员预签名管理员专属插件资产 -> 403
	mSignRec, mSignBody := batch6DDoReq(srv, http.MethodPost, "/api/v1/plugin/assets-sign", "203.0.113.20:1111",
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + memberJWT}, signPayload)
	if mSignRec.Code != http.StatusForbidden {
		t.Fatalf("H10-R25-03: 普通成员调用 assets-sign 必须返回 403，实际=%d body=%s", mSignRec.Code, mSignBody)
	}

	// 2. 普通成员直访管理员专属插件静态资产 -> 403
	mDirectRec, mDirectBody := batch6DDoReq(srv, http.MethodGet, "/api/v1/plugin/assets/AdminOnlyUI/ui/admin-panel.js", "203.0.113.20:1111",
		map[string]string{"Authorization": "Bearer " + memberJWT}, nil)
	if mDirectRec.Code != http.StatusForbidden {
		t.Fatalf("H10-R25-03: 普通成员直访管理员插件静态资产必须返回 403，实际=%d body=%s", mDirectRec.Code, mDirectBody)
	}

	// 3. 管理员预签名与直访均正常放行 200
	aSignRec, aSignBody := batch6DDoReq(srv, http.MethodPost, "/api/v1/plugin/assets-sign", "203.0.113.20:1111",
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + adminJWT}, signPayload)
	if aSignRec.Code != http.StatusOK {
		t.Fatalf("管理员调用 assets-sign 应返回 200，实际=%d body=%s", aSignRec.Code, aSignBody)
	}
	var signOut struct {
		Success bool `json:"success"`
		Data    struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(aSignBody, &signOut); err != nil || !signOut.Success || signOut.Data.URL == "" {
		t.Fatalf("管理员 assets-sign 响应异常: %s", aSignBody)
	}
	signedRec, signedBody := batch6DDoReq(srv, http.MethodGet, signOut.Data.URL, "203.0.113.20:1111", nil, nil)
	if signedRec.Code != http.StatusOK || !bytes.Contains(signedBody, []byte("adminSecret")) {
		t.Fatalf("管理员签名 URL 应可读取资产 200，实际=%d body=%s", signedRec.Code, signedBody)
	}
	aDirectRec, _ := batch6DDoReq(srv, http.MethodGet, "/api/v1/plugin/assets/AdminOnlyUI/ui/admin-panel.js", "203.0.113.20:1111",
		map[string]string{"Authorization": "Bearer " + adminJWT}, nil)
	if aDirectRec.Code != http.StatusOK {
		t.Fatalf("管理员直访资产应返回 200，实际=%d", aDirectRec.Code)
	}
}

// TestBatch6D_H10R25_04_LoginRateLimiterAtomicReserveBlocksConcurrentBurst 回归验证 H10-R25-04：
// 64 并发登录突发请求中，最多仅放行单账号限额（8 次）进入凭据校验，其余 56 次必须直接 429 拦截。
func TestBatch6D_H10R25_04_LoginRateLimiterAtomicReserveBlocksConcurrentBurst(t *testing.T) {
	const (
		N             = 64
		maxAccountCap = 8
	)
	ms := &batch6DBlockingMSAuth{
		allIn:   make(chan struct{}),
		release: make(chan struct{}),
		target:  maxAccountCap,
	}
	srv, _, _, _ := newBatch6DServer(t, "AdminPass123!", nil, ms)

	codes := make([]int, N)
	var wg sync.WaitGroup
	startBarrier := make(chan struct{})
	for i := range N {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			payload := []byte(fmt.Sprintf(`{"username":"msvictim","password":"wrong-%d"}`, idx))
			rec, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", "203.0.113.200:3333",
				map[string]string{"Content-Type": "application/json"}, payload)
			codes[idx] = rec.Code
		}(i)
	}
	close(startBarrier)

	select {
	case <-ms.allIn:
	case <-time.After(5 * time.Second):
	}
	// 短暂等待其余 56 个并发请求在限流阶段直接返回 429
	time.Sleep(20 * time.Millisecond)
	close(ms.release)
	wg.Wait()

	n401, n429 := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusUnauthorized:
			n401++
		case http.StatusTooManyRequests:
			n429++
		}
	}
	if int(ms.entered.Load()) != maxAccountCap || n401 != maxAccountCap || n429 != N-maxAccountCap {
		t.Fatalf("H10-R25-04: 并发突发应严格限制在 %d 次进入校验、%d 次 429，实际 entered=%d 401=%d 429=%d",
			maxAccountCap, N-maxAccountCap, ms.entered.Load(), n401, n429)
	}

	// 突发结束后后续请求仍持续处于 429 锁定态
	rec, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", "203.0.113.200:3333",
		map[string]string{"Content-Type": "application/json"}, []byte(`{"username":"msvictim","password":"wrong-after"}`))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("突发结束后后续请求应仍为 429，实际=%d", rec.Code)
	}

	// 正常单次登录（不同账号与 IP）不受影响，且登录成功后不泄漏 inFlight
	okRec, okBody := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", "203.0.113.201:3333",
		map[string]string{"Content-Type": "application/json"}, []byte(`{"username":"admin","password":"AdminPass123!"}`))
	if okRec.Code != http.StatusOK {
		t.Fatalf("正常单次登录应返回 200，实际=%d body=%s", okRec.Code, okBody)
	}
}

// TestBatch6D_H10R25_05_PasskeyAuthStartOnlyRateLimitsIPNotAccount 回归验证 H10-R25-05：
// 匿名攻击者从单 IP 刷 Passkey authenticate/start 只会消耗自身 IP 桶（第 26 次起 429），
// 绝不污染目标账号失败桶，合法受害者从其他 IP 仍可正常发起 Passkey 登录。
func TestBatch6D_H10R25_05_PasskeyAuthStartOnlyRateLimitsIPNotAccount(t *testing.T) {
	ctx := context.Background()
	srv, database, _, _ := newBatch6DServer(t, "AdminPass123!", nil, nil)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	hash, _ := auth.HashPassword("VictimPass123!")
	victim, err := database.CreateUser(ctx, &db.User{
		Name: "victimuser", HashedPassword: hash, IsActive: true, IsSuperuser: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreatePassKey(ctx, &db.PassKey{
		UserID:        victim.ID,
		OwnerIdentity: db.UserOwnerIdentity(victim),
		CredentialID:  base64.RawURLEncoding.EncodeToString([]byte("batch6d-victim-pk-1")),
		PublicKey:     base64.StdEncoding.EncodeToString(spki),
		Name:          "victim-key",
	}); err != nil {
		t.Fatal(err)
	}

	hdr := map[string]string{"Content-Type": "application/json", "Origin": "http://localhost:8080", "Host": "localhost:8080"}
	// 攻击者从单 IP 刷满 12 次（超过原本第 8 次即可锁死账号的次数）
	for i := range 12 {
		rec, body := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/mfa/passkey/authenticate/start", "203.0.113.77:4000",
			hdr, []byte(`{"username":"victimuser"}`))
		if rec.Code != http.StatusOK || !bytes.Contains(body, []byte(`"success":true`)) {
			t.Fatalf("单 IP 第 %d 次 start 应正常 200，实际=%d body=%s", i, rec.Code, body)
		}
	}
	// 攻击者同 IP 第 13 次必须被 IP 限流 429 拦截
	atkBlocked, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/mfa/passkey/authenticate/start", "203.0.113.77:4000",
		hdr, []byte(`{"username":"victimuser"}`))
	if atkBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("攻击者同 IP 第 13 次应触发 429 限流，实际=%d", atkBlocked.Code)
	}

	// 来自其他 IP 的合法受害者必须正常获得挑战 200 OK
	victimRec, victimBody := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/mfa/passkey/authenticate/start", "198.51.100.88:5000",
		hdr, []byte(`{"username":"victimuser"}`))
	if victimRec.Code != http.StatusOK || !bytes.Contains(victimBody, []byte(`"success":true`)) {
		t.Fatalf("H10-R25-05: 合法受害者从其他 IP 发起 Passkey start 不得被锁死，实际=%d body=%s", victimRec.Code, victimBody)
	}
}

// TestBatch6D_H10R25_08_ClientIPTrustedProxyAndDirectSpoofProtection 回归验证 H10-R25-08：
// 1. 本机可信反代（127.0.0.1）转发不同真实客户端 XFF 时独立分桶，25 次失败不会锁死其他真实客户端；
// 2. 多跳 XFF 取最右首个非可信合法 IP，攻击者前置伪造跳被忽略；
// 3. 公网直连与未授权私网直连客户端伪造 X-Forwarded-For / X-Real-IP 必须被彻底忽略，不得绕过限流；
// 4. 显式配置 TRUSTED_PROXIES CIDR 后正确识别容器/局域网可信反代，配置 none 时完全关闭代理头信任。
func TestBatch6D_H10R25_08_ClientIPTrustedProxyAndDirectSpoofProtection(t *testing.T) {
	ctx := context.Background()
	const adminPassword = "AdminPass123!"
	srv, database, _, _ := newBatch6DServer(t, adminPassword, nil, nil)

	// 场景 A：本机反向代理（127.0.0.1）转发 25 个不同公网 IP 的坏密码后，合法管理员从新公网 IP 仍可正常登录 200
	proxyPeer := "127.0.0.1:44123"
	for i := range 25 {
		payload := []byte(fmt.Sprintf(`{"username":"attacker_dummy_%d","password":"WrongPass123!"}`, i))
		rec, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", proxyPeer,
			map[string]string{"Content-Type": "application/json", "X-Forwarded-For": fmt.Sprintf("203.0.113.%d", i+1)}, payload)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("反代坏登录[%d] 期望 401，实际=%d", i, rec.Code)
		}
	}
	adminRec, adminBody := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", proxyPeer,
		map[string]string{"Content-Type": "application/json", "X-Forwarded-For": "198.51.100.250"},
		[]byte(fmt.Sprintf(`{"username":"admin","password":%q}`, adminPassword)))
	if adminRec.Code != http.StatusOK {
		t.Fatalf("H10-R25-08: 可信反代下新客户端 IP 正确密码登录应返回 200，实际=%d body=%s", adminRec.Code, adminBody)
	}

	// 场景 B：直连公网客户端伪造不同 X-Forwarded-For / X-Real-IP 必须被忽略，25 次失败后第 26 次触发 429
	directPeer := "203.0.113.99:55123"
	for i := range 25 {
		payload := []byte(fmt.Sprintf(`{"username":"spoof_user_%d","password":"WrongPass123!"}`, i))
		rec, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", directPeer,
			map[string]string{
				"Content-Type":    "application/json",
				"X-Forwarded-For": fmt.Sprintf("198.51.100.%d", i+1),
				"X-Real-IP":       fmt.Sprintf("198.51.100.%d", i+100),
			}, payload)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("直连伪造[%d] 期望 401，实际=%d", i, rec.Code)
		}
	}
	spoofBlocked, _ := batch6DDoReq(srv, http.MethodPost, "http://localhost:8080/api/v1/login/access-token", directPeer,
		map[string]string{
			"Content-Type":    "application/json",
			"X-Forwarded-For": "198.51.100.249",
			"X-Real-IP":       "198.51.100.249",
		},
		[]byte(`{"username":"spoof_user_final","password":"WrongPass123!"}`))
	if spoofBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("H10-R25-08: 公网直连客户端伪造 XFF/X-Real-IP 不得绕过限流，期望 429，实际=%d", spoofBlocked.Code)
	}

	// 场景 C：客户端 IP 提取细节验证（多跳最右非可信跳、未配置私网直连防伪造、显式 TRUSTED_PROXIES CIDR 与 none）
	reqMultiHop := httptest.NewRequest(http.MethodGet, "/", nil)
	reqMultiHop.RemoteAddr = "127.0.0.1:44123"
	reqMultiHop.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.7, 127.0.0.1")
	if got := srv.clientIPFromRequest(reqMultiHop); got != "198.51.100.7" {
		t.Fatalf("多跳 XFF 应取最右非可信跳 198.51.100.7，实际=%q", got)
	}

	reqMalformedTail := httptest.NewRequest(http.MethodGet, "/", nil)
	reqMalformedTail.RemoteAddr = "127.0.0.1:44123"
	reqMalformedTail.Header.Set("X-Forwarded-For", "1.1.1.1, not-an-ip")
	if got := srv.clientIPFromRequest(reqMalformedTail); got != "127.0.0.1" {
		t.Fatalf("畸形尾段 XFF 必须 fail-closed 回退 127.0.0.1，实际=%q", got)
	}

	reqUntrustedLAN := httptest.NewRequest(http.MethodGet, "/", nil)
	reqUntrustedLAN.RemoteAddr = "192.168.1.50:12345"
	reqUntrustedLAN.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := srv.clientIPFromRequest(reqUntrustedLAN); got != "192.168.1.50" {
		t.Fatalf("未配置 TRUSTED_PROXIES 时局域网直连客户端伪造 XFF 必须被忽略，期望 192.168.1.50，实际=%q", got)
	}

	// 显式配置 TRUSTED_PROXIES=172.17.0.0/16 后信任该网段反代
	if err := database.SetConfig(ctx, config.EnvConfigKeyPrefix+"TRUSTED_PROXIES", "172.17.0.0/16"); err != nil {
		t.Fatal(err)
	}
	reqDockerProxy := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDockerProxy.RemoteAddr = "172.17.0.2:44321"
	reqDockerProxy.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.9, 172.17.0.1")
	if got := srv.clientIPFromRequest(reqDockerProxy); got != "198.51.100.9" {
		t.Fatalf("配置 TRUSTED_PROXIES=172.17.0.0/16 后应提取 198.51.100.9，实际=%q", got)
	}

	// 配置 TRUSTED_PROXIES=none 时即使 loopback 也不采纳 XFF
	if err := database.SetConfig(ctx, config.EnvConfigKeyPrefix+"TRUSTED_PROXIES", "none"); err != nil {
		t.Fatal(err)
	}
	if got := srv.clientIPFromRequest(reqMultiHop); got != "127.0.0.1" {
		t.Fatalf("TRUSTED_PROXIES=none 时应完全忽略 XFF 返回 127.0.0.1，实际=%q", got)
	}
}
