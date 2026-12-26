package api_test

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
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archive/tar"
	"compress/gzip"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newBatch0PlusAPIEnv(t *testing.T) (*api.Server, *db.DB, *auth.Service, *config.BootstrapConfig) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "batch0plus.db"),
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
		SecretKey:                        "batch0plus-secret-key-0123456789abcdef",
		ResourceSecretKey:                "batch0plus-res-secret-0123456789abcdef",
		APIToken:                         "batch0plus-api-token",
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass!2026",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging.NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}

	srv := api.NewServer(api.Dependencies{
		Config: cfgMgr,
		DB:     database,
		Auth:   authSvc,
		Cache:  cache.NewShardedLRU(64, 2),
		Logs:   logMgr,
	})
	return srv, database, authSvc, boot
}

func buildBatch0PlusPasskeyAssertion(
	t *testing.T,
	priv *ecdsa.PrivateKey,
	txToken, challenge, origin, rpID, credID string,
	signCount uint32,
) string {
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
	body, err := json.Marshal(map[string]any{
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
	return string(body)
}

func registerBatch0PlusPasskey(
	t *testing.T,
	handler http.Handler,
	jwtToken, credID, deviceName, host, origin string,
) *ecdsa.PrivateKey {
	t.Helper()
	regStartReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/register/start", nil)
	regStartReq.Host = host
	regStartReq.Header.Set("Origin", origin)
	regStartReq.Header.Set("Authorization", "Bearer "+jwtToken)
	regStartRec := httptest.NewRecorder()
	handler.ServeHTTP(regStartRec, regStartReq)
	if regStartRec.Code != http.StatusOK {
		t.Fatalf("register/start status=%d body=%s", regStartRec.Code, regStartRec.Body.String())
	}
	var regStartOut struct {
		Success bool `json:"success"`
		Data    struct {
			TransactionToken string `json:"transaction_token"`
			Options          struct {
				Challenge string `json:"challenge"`
			} `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(regStartRec.Body.Bytes(), &regStartOut); err != nil || !regStartOut.Success {
		t.Fatalf("register/start unexpected body=%s err=%v", regStartRec.Body.String(), err)
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	createCD, _ := json.Marshal(map[string]any{
		"type":      "webauthn.create",
		"challenge": regStartOut.Data.Options.Challenge,
		"origin":    origin,
	})
	regFinishBody, _ := json.Marshal(map[string]any{
		"transaction_token": regStartOut.Data.TransactionToken,
		"name":              deviceName,
		"credential": map[string]any{
			"id":    credID,
			"rawId": credID,
			"response": map[string]any{
				"clientDataJSON": base64.RawURLEncoding.EncodeToString(createCD),
				"publicKey":      base64.StdEncoding.EncodeToString(spki),
			},
		},
	})
	regFinishReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/register/finish", bytes.NewReader(regFinishBody))
	regFinishReq.Host = host
	regFinishReq.Header.Set("Origin", origin)
	regFinishReq.Header.Set("Content-Type", "application/json")
	regFinishReq.Header.Set("Authorization", "Bearer "+jwtToken)
	regFinishRec := httptest.NewRecorder()
	handler.ServeHTTP(regFinishRec, regFinishReq)
	if regFinishRec.Code != http.StatusOK || !strings.Contains(regFinishRec.Body.String(), `"success":true`) {
		t.Fatalf("register/finish failed: status=%d body=%s", regFinishRec.Code, regFinishRec.Body.String())
	}
	return priv
}

// TestBatch0Plus_H10R2501_PasskeyDeleteCascadeAndOwnerBindingDefense 验证 H10-R25-01 端到端防接管与纵深防御：
// 1. 删除用户 bob 后其 Passkey 被级联删除，新建 charlie 获得递增 UID（绝不复用 bob.ID）；
// 2. 即使手工向数据库注入一条 user_id=charlie.ID 但 owner_identity 不匹配或为空的遗留孤儿 Passkey：
//    - passkey/list 与 authenticate/start 绝不下发该凭据；
//    - authenticate/finish 使用该孤儿凭据签名提交时被 owner_identity 强校验拒绝返回 401；
// 3. charlie 自己注册的合法 Passkey 仍可正常完成登录。
func TestBatch0Plus_H10R2501_PasskeyDeleteCascadeAndOwnerBindingDefense(t *testing.T) {
	ctx := context.Background()
	srv, database, authSvc, boot := newBatch0PlusAPIEnv(t)
	handler := srv.Handler()

	const host = "127.0.0.1:3801"
	const origin = "http://127.0.0.1:3801"
	const rpID = "127.0.0.1"

	bobHash, err := auth.HashPassword("BobPass!2026")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := database.CreateUser(ctx, &db.User{
		Name:           "bob",
		HashedPassword: bobHash,
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	bobJWT, err := authSvc.CreateToken(
		bob.ID, bob.Name, false, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, bob.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	bobCredID := base64.RawURLEncoding.EncodeToString([]byte("batch0plus-bob-cred-01"))
	bobPriv := registerBatch0PlusPasskey(t, handler, bobJWT, bobCredID, "BobKey", host, origin)

	storedBobPK, err := database.GetPassKeyByCredentialID(ctx, bobCredID)
	if err != nil || storedBobPK == nil || !storedBobPK.MatchesOwner(bob) {
		t.Fatalf("注册后 passkey 必须落盘与 bob 一致的 owner_identity，got=%+v err=%v", storedBobPK, err)
	}

	// 删除 bob，随后创建完全无关用户 charlie
	if err := database.DeleteUserByName(ctx, "bob"); err != nil {
		t.Fatalf("DeleteUserByName(bob) failed: %v", err)
	}
	charlieHash, err := auth.HashPassword("CharliePass!2026")
	if err != nil {
		t.Fatal(err)
	}
	charlie, err := database.CreateUser(ctx, &db.User{
		Name:           "charlie",
		HashedPassword: charlieHash,
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if charlie.ID <= bob.ID {
		t.Fatalf("charlie.ID(%d) 必须严格大于已删 bob.ID(%d)，不得复用旧 UID", charlie.ID, bob.ID)
	}
	if pks, _ := database.ListPassKeysByUserID(ctx, bob.ID); len(pks) != 0 {
		t.Fatalf("bob 删除后不应残留任何 passkey，实际=%d", len(pks))
	}

	// 1. charlie 尚未绑定 Passkey：authenticate/start 必须返回 success=false
	startReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", strings.NewReader(`{"username":"charlie"}`))
	startReq.Host = host
	startReq.Header.Set("Content-Type", "application/json")
	startReq.Header.Set("Origin", origin)
	startRec := httptest.NewRecorder()
	handler.ServeHTTP(startRec, startReq)
	if strings.Contains(startRec.Body.String(), `"success":true`) || strings.Contains(startRec.Body.String(), bobCredID) {
		t.Fatalf("未绑定 Passkey 的 charlie 不应拿到挑战或 bob 凭证: %s", startRec.Body.String())
	}

	// 2. 纵深防御测试：手工向 DB 注入两条 user_id=charlie.ID 但 owner_identity 错配/为空的孤儿 passkey
	bobSPKI, _ := x509.MarshalPKIXPublicKey(&bobPriv.PublicKey)
	injectedMismatchCred := base64.RawURLEncoding.EncodeToString([]byte("batch0plus-injected-mismatch-cred"))
	injectedEmptyCred := base64.RawURLEncoding.EncodeToString([]byte("batch0plus-injected-empty-cred"))
	if _, err := database.Exec(ctx,
		`INSERT INTO passkey (user_id, owner_identity, credential_id, public_key, sign_count, name, is_active) VALUES (?, ?, ?, ?, 0, 'OrphanMismatch', 1)`,
		charlie.ID, db.UserOwnerIdentity(bob), injectedMismatchCred, base64.StdEncoding.EncodeToString(bobSPKI),
	); err != nil {
		t.Fatalf("inject mismatch passkey failed: %v", err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO passkey (user_id, owner_identity, credential_id, public_key, sign_count, name, is_active) VALUES (?, '', ?, ?, 0, 'OrphanEmpty', 1)`,
		charlie.ID, injectedEmptyCred, base64.StdEncoding.EncodeToString(bobSPKI),
	); err != nil {
		t.Fatalf("inject empty-owner passkey failed: %v", err)
	}

	// charlie 列表与 authenticate/start 均不得返回这两条未绑定/错绑凭据
	charlieJWT, err := authSvc.CreateToken(
		charlie.ID, charlie.Name, false, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, charlie.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/mfa/passkey/list", nil)
	listReq.Header.Set("Authorization", "Bearer "+charlieJWT)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if strings.Contains(listRec.Body.String(), injectedMismatchCred) || strings.Contains(listRec.Body.String(), injectedEmptyCred) {
		t.Fatalf("passkey/list 不应暴露 owner_identity 不匹配的孤儿凭据: %s", listRec.Body.String())
	}

	startInjectedReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", strings.NewReader(`{"username":"charlie"}`))
	startInjectedReq.Host = host
	startInjectedReq.Header.Set("Content-Type", "application/json")
	startInjectedReq.Header.Set("Origin", origin)
	startInjectedRec := httptest.NewRecorder()
	handler.ServeHTTP(startInjectedRec, startInjectedReq)
	if strings.Contains(startInjectedRec.Body.String(), `"success":true`) {
		t.Fatalf("仅有 owner_identity 不匹配凭据时 authenticate/start 应拒绝签发挑战: %s", startInjectedRec.Body.String())
	}

	// 3. charlie 注册自己的合法 Passkey 后：
	//    - 使用注入的错绑/空绑孤儿凭据提交 authenticate/finish 必须返回 401；
	//    - 使用 charlie 自己的合法 Passkey 正常返回 200 并签发 charlie JWT。
	charlieCredID := base64.RawURLEncoding.EncodeToString([]byte("batch0plus-charlie-legit-cred"))
	charliePriv := registerBatch0PlusPasskey(t, handler, charlieJWT, charlieCredID, "CharlieKey", host, origin)

	startLegit := func() (string, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", strings.NewReader(`{"username":"charlie"}`))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				TransactionToken string `json:"transaction_token"`
				Options          struct {
					Challenge        string `json:"challenge"`
					AllowCredentials []struct {
						ID string `json:"id"`
					} `json:"allowCredentials"`
				} `json:"options"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.Success {
			t.Fatalf("charlie authenticate/start failed: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(out.Data.Options.AllowCredentials) != 1 || out.Data.Options.AllowCredentials[0].ID != charlieCredID {
			t.Fatalf("allowCredentials 应仅含 charlie 合法凭据，实际=%+v", out.Data.Options.AllowCredentials)
		}
		return out.Data.TransactionToken, out.Data.Options.Challenge
	}

	for _, badCred := range []string{injectedMismatchCred, injectedEmptyCred} {
		txTok, ch := startLegit()
		payload := buildBatch0PlusPasskeyAssertion(t, bobPriv, txTok, ch, origin, rpID, badCred, 1)
		finReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/authenticate/finish", strings.NewReader(payload))
		finReq.Host = host
		finReq.Header.Set("Content-Type", "application/json")
		finRec := httptest.NewRecorder()
		handler.ServeHTTP(finRec, finReq)
		if finRec.Code != http.StatusUnauthorized {
			t.Fatalf("使用错绑/空绑凭据 %s 登录必须返回 401，实际=%d body=%s", badCred, finRec.Code, finRec.Body.String())
		}
	}

	// charlie 合法 Passkey 登录应成功
	txTok, ch := startLegit()
	goodPayload := buildBatch0PlusPasskeyAssertion(t, charliePriv, txTok, ch, origin, rpID, charlieCredID, 1)
	goodReq := httptest.NewRequest(http.MethodPost, "/api/v1/mfa/passkey/authenticate/finish", strings.NewReader(goodPayload))
	goodReq.Host = host
	goodReq.Header.Set("Content-Type", "application/json")
	goodRec := httptest.NewRecorder()
	handler.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusOK || !strings.Contains(goodRec.Body.String(), `"user_name":"charlie"`) {
		t.Fatalf("charlie 合法 Passkey 登录应成功返回 200，实际=%d body=%s", goodRec.Code, goodRec.Body.String())
	}
}

// TestBatch0Plus_H10R2701_HostBridgeDeleteEmptyUsernameRejectedAndCleansState 验证 H10-R27-01：
// 1. 直接调用 DeleteUserSubscribes("") / DeleteUserSubscribes("   ") 必须报错，绝不误删全系统订阅；
// 2. 通过真实 UDS Host Bridge (/host/v1/subscribes/delete) 传入空/空白 username 返回明确错误，全系统订阅零误删；
// 3. 传入有效 username("alice") 时仅删除 alice 的订阅，保留 bob 的订阅，并同步失效紧凑决策缓存与释放租约/RSS seen。
func TestBatch0Plus_H10R2701_HostBridgeDeleteEmptyUsernameRejectedAndCleansState(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "h10_r27_01.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	bus := eventbus.New(32)
	defer bus.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:   subRepo,
		Events: bus,
	})

	aliceSub := &chain.SubscribeRecord{
		Name:     "AliceMovie",
		Year:     "2024",
		Type:     domain.MediaTypeMovie,
		TMDBID:   20001,
		State:    chain.SubscribeStateNew,
		Username: "alice",
	}
	aliceID, err := subRepo.CreateSubscribe(ctx, aliceSub)
	if err != nil || aliceID <= 0 {
		t.Fatalf("CreateSubscribe alice failed: id=%d err=%v", aliceID, err)
	}
	aliceSub.ID = aliceID
	bobSub := &chain.SubscribeRecord{
		Name:     "BobShow",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		TMDBID:   20002,
		Season:   1,
		State:    chain.SubscribeStateNew,
		Username: "bob",
	}
	bobID, err := subRepo.CreateSubscribe(ctx, bobSub)
	if err != nil || bobID <= 0 {
		t.Fatalf("CreateSubscribe bob failed: id=%d err=%v", bobID, err)
	}
	bobSub.ID = bobID
	if initList, err := subRepo.ListActiveSubscribesLite(ctx); err != nil || len(initList) != 2 {
		t.Fatalf("测试前置异常: 预期 2 条活跃订阅，实际=%d err=%v", len(initList), err)
	}
	// 预热 alice 紧凑决策缓存
	_, _ = subRepo.GetSubscribeCompactDecision(ctx, aliceSub.ID)

	caps := api.NewPluginCapabilities(database, nil, bus, nil, nil, nil, subRepo, nil)
	api.BindPluginSubscribeChain(caps, subChain)

	// 1. 直接调用适配器入口传入空串与纯空白串：必须返回错误且零误删
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := caps.Subscribes.DeleteUserSubscribes(ctx, blank); err == nil {
			t.Fatalf("DeleteUserSubscribes(%q) 应返回错误而非静默放行", blank)
		}
	}
	remaining, err := subRepo.ListActiveSubscribesLite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 {
		t.Fatalf("空 username 拦截后应完整保留 2 条订阅，实际=%d", len(remaining))
	}

	// 2. 启动真实插件经 UDS Host Bridge (/host/v1/subscribes/delete) 验证 HTTP 400 拦截与定向清理
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  tmpDir,
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	plugSrcDir := t.TempDir()
	plugCode := `package main

import (
	"context"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type bridgeTestPlug struct{ host *pluginsdk.HostClient }
func (bridgeTestPlug) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     pluginsdk.RuntimeBinary,
		ID:          "SubDeleteGuardPlug",
		Version:     "1.0.0",
		Binary:      "plugbin",
		Permissions: []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite},
	}
}
func (p *bridgeTestPlug) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}
func (p *bridgeTestPlug) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/delete-empty":
		res, err := p.host.DeleteUserSubscribes(ctx, "")
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(res)
	case "/delete-spaces":
		res, err := p.host.DeleteUserSubscribes(ctx, "   ")
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(res)
	case "/delete-alice":
		res, err := p.host.DeleteUserSubscribes(ctx, "alice")
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(res)
	}
	return pluginsdk.OK(nil)
}
func (bridgeTestPlug) Stop(_ context.Context) error { return nil }
func main() { _ = pluginsdk.Serve(&bridgeTestPlug{}) }
`
	mainGo := filepath.Join(plugSrcDir, "main.go")
	if err := os.WriteFile(mainGo, []byte(plugCode), 0o644); err != nil {
		t.Fatal(err)
	}
	binOut := filepath.Join(plugSrcDir, "plugbin")
	cmd := exec.Command("go", "build", "-o", binOut, mainGo)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("build test plugin failed: %v\n%s", bErr, string(out))
	}
	binBytes, err := os.ReadFile(binOut)
	if err != nil {
		t.Fatal(err)
	}

	archPath := filepath.Join(tmpDir, "SubDeleteGuardPlug.tar.gz")
	f, err := os.Create(archPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	manifestYAML := "api_version: 1\nruntime: binary\nid: SubDeleteGuardPlug\nname: SubDeleteGuardPlug\nversion: 1.0.0\nbinary: plugbin\npermissions:\n  - subscribe:read\n  - subscribe:write\n"
	writeEnt := func(name string, mode int64, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(data)
	}
	writeEnt("manifest.yaml", 0o644, []byte(manifestYAML))
	writeEnt("plugbin", 0o755, binBytes)
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if _, err := mgr.InstallFromArchive(ctx, archPath, "SubDeleteGuardPlug.tar.gz", []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite}, "admin"); err != nil {
		t.Fatalf("InstallFromArchive failed: %v", err)
	}

	for _, action := range []string{"/delete-empty", "/delete-spaces"} {
		_, body, _, err := mgr.InvokeAction(ctx, "SubDeleteGuardPlug", action, http.MethodPost, nil, nil)
		if err != nil {
			t.Fatalf("InvokeAction %s err=%v", action, err)
		}
		if !strings.Contains(string(body), `"success":false`) || !strings.Contains(string(body), "400") {
			t.Fatalf("Host Bridge 收到空 username(%s) 应返回 HTTP 400 错误，实际 body=%s", action, string(body))
		}
	}

	remaining, err = subRepo.ListActiveSubscribesLite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 {
		t.Fatalf("空 username 请求被拒后 alice 与 bob 的 2 条订阅必须全部保留，实际=%d", len(remaining))
	}

	// 3. 传入合法 username="alice"：仅删除 alice，完整保留 bob
	status, body, _, err := mgr.InvokeAction(ctx, "SubDeleteGuardPlug", "/delete-alice", http.MethodPost, nil, nil)
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("定向删除 alice 订阅应成功: status=%d err=%v body=%s", status, err, string(body))
	}
	remaining, err = subRepo.ListActiveSubscribesLite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].Username != "bob" || remaining[0].ID != bobSub.ID {
		t.Fatalf("定向删除 alice 后应仅余 bob 订阅，实际=%+v", remaining)
	}
	// 验证 alice 紧凑决策缓存已同步失效
	if cached, err := subRepo.GetSubscribeCompactDecision(ctx, aliceSub.ID); err != nil || cached != nil {
		t.Fatalf("删除 alice 订阅后紧凑决策缓存应已清空，实际=%+v err=%v", cached, err)
	}
}
