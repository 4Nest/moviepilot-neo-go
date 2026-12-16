package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// ==================== 测试辅助：构造标准 WebAuthn CBOR attestationObject ====================

func cborUint(major byte, n uint64) []byte {
	hdr := major << 5
	switch {
	case n < 24:
		return []byte{hdr | byte(n)}
	case n <= 0xff:
		return []byte{hdr | 24, byte(n)}
	case n <= 0xffff:
		b := []byte{hdr | 25, 0, 0}
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b
	default:
		b := []byte{hdr | 26, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	}
}

func cborInt(v int64) []byte {
	if v >= 0 {
		return cborUint(0, uint64(v))
	}
	return cborUint(1, uint64(-1-v))
}

func cborBytes(b []byte) []byte {
	out := cborUint(2, uint64(len(b)))
	return append(out, b...)
}

func cborText(s string) []byte {
	out := cborUint(3, uint64(len(s)))
	return append(out, []byte(s)...)
}

func pad32(b []byte) []byte {
	if len(b) >= 32 {
		return b[len(b)-32:]
	}
	out := make([]byte, 32)
	copy(out[32-len(b):], b)
	return out
}

func buildEC2COSEKey(pub *ecdsa.PublicKey) []byte {
	var buf bytes.Buffer
	buf.Write(cborUint(5, 5)) // map(5)
	buf.Write(cborInt(1))
	buf.Write(cborInt(2)) // kty=EC2
	buf.Write(cborInt(3))
	buf.Write(cborInt(-7)) // alg=ES256
	buf.Write(cborInt(-1))
	buf.Write(cborInt(1)) // crv=P-256
	buf.Write(cborInt(-2))
	buf.Write(cborBytes(pad32(pub.X.Bytes())))
	buf.Write(cborInt(-3))
	buf.Write(cborBytes(pad32(pub.Y.Bytes())))
	return buf.Bytes()
}

func buildRSACOSEKey(pub *rsa.PublicKey) []byte {
	eBytes := []byte{0x01, 0x00, 0x01} // 65537
	var buf bytes.Buffer
	buf.Write(cborUint(5, 4)) // map(4)
	buf.Write(cborInt(1))
	buf.Write(cborInt(3)) // kty=RSA
	buf.Write(cborInt(3))
	buf.Write(cborInt(-257)) // alg=RS256
	buf.Write(cborInt(-1))
	buf.Write(cborBytes(pub.N.Bytes()))
	buf.Write(cborInt(-2))
	buf.Write(cborBytes(eBytes))
	return buf.Bytes()
}

func buildAttestationObjectB64(rpID string, credID, coseKey []byte, flags byte, signCount uint32) string {
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(flags)
	var sc [4]byte
	binary.BigEndian.PutUint32(sc[:], signCount)
	authData.Write(sc[:])
	authData.Write(make([]byte, 16)) // AAGUID
	var cidLen [2]byte
	binary.BigEndian.PutUint16(cidLen[:], uint16(len(credID)))
	authData.Write(cidLen[:])
	authData.Write(credID)
	authData.Write(coseKey)

	var att bytes.Buffer
	att.Write(cborUint(5, 3)) // map(3)
	att.Write(cborText("fmt"))
	att.Write(cborText("none"))
	att.Write(cborText("attStmt"))
	att.Write(cborUint(5, 0))
	att.Write(cborText("authData"))
	att.Write(cborBytes(authData.Bytes()))
	return base64.RawURLEncoding.EncodeToString(att.Bytes())
}

func buildSignedAssertion(t *testing.T, rpID, origin, challenge string, flags byte, signCount uint32, signer any) (cdB64, authB64, sigB64 string) {
	t.Helper()
	cdRaw, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    origin,
	})
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = flags
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	clientHash := sha256.Sum256(cdRaw)
	payload := append(append([]byte{}, authData...), clientHash[:]...)
	digest := sha256.Sum256(payload)

	var sig []byte
	var err error
	switch k := signer.(type) {
	case *ecdsa.PrivateKey:
		sig, err = ecdsa.SignASN1(rand.Reader, k, digest[:])
	case *rsa.PrivateKey:
		sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, digest[:])
	default:
		t.Fatalf("unsupported signer %T", signer)
	}
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(cdRaw),
		base64.RawURLEncoding.EncodeToString(authData),
		base64.RawURLEncoding.EncodeToString(sig)
}

func newAuthTestService(t *testing.T) (*Service, *db.DB) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "user.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	cfg := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		SecretKey:                        "secret_key_group1_test",
		ResourceSecretKey:                "resource_secret_group1_test",
		APIToken:                         "api_token_group1_test",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	svc := NewService(cfg, d, nil, nil, nil)
	if err := svc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	return svc, d
}

// BUG-099: 不存在/禁用用户同样执行固定成本 dummy bcrypt，消除明显时间差。
func TestBug099_DummyBcryptTimingGuardForMissingAndDisabledUsers(t *testing.T) {
	svc, d := newAuthTestService(t)
	ctx := context.Background()

	// 预热 dummy hash 初始化
	VerifyDummyPassword("warmup")

	// 创建禁用用户
	h, _ := HashPassword("Disabled@123!")
	if _, err := d.CreateUser(ctx, &db.User{Name: "disabled_user", HashedPassword: h, IsActive: false}); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	if _, err := svc.Authenticate(ctx, "nonexistent_user_xyz", "wrong_pass", "", "127.0.0.1"); err == nil {
		t.Fatal("不存在用户应认证失败")
	}
	missingElapsed := time.Since(t0)

	t1 := time.Now()
	if _, err := svc.Authenticate(ctx, "disabled_user", "Disabled@123!", "", "127.0.0.1"); err == nil {
		t.Fatal("禁用用户应认证失败")
	}
	disabledElapsed := time.Since(t1)

	t2 := time.Now()
	if _, err := svc.Authenticate(ctx, "admin", "wrong_pass", "", "127.0.0.1"); err == nil {
		t.Fatal("错误密码应认证失败")
	}
	existingElapsed := time.Since(t2)

	// cost=12 bcrypt 耗时通常 >= 40ms；不存在/禁用用户绝不应以 <10ms 的毫秒级短路返回
	if missingElapsed < existingElapsed/4 {
		t.Fatalf("不存在用户耗时过短（未执行 dummy bcrypt）: missing=%v existing=%v", missingElapsed, existingElapsed)
	}
	if disabledElapsed < existingElapsed/4 {
		t.Fatalf("禁用用户耗时过短（未执行 dummy bcrypt）: disabled=%v existing=%v", disabledElapsed, existingElapsed)
	}
}

// BUG-100: 同一 TOTP 动态码在同时间窗内严禁重复消费，且拒绝更旧 counter 重放。
func TestBug100_TOTPReplayPrevention(t *testing.T) {
	svc, d := newAuthTestService(t)
	ctx := context.Background()

	secret, _, err := GenerateOTPSecret("admin", "MoviePilot")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateUserOTP(ctx, "admin", true, secret); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)
	codeNow, err := ComputeTOTP(secret, baseTime)
	if err != nil {
		t.Fatal(err)
	}
	codePrev, err := ComputeTOTP(secret, baseTime.Add(-30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	codeNext, err := ComputeTOTP(secret, baseTime.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	admin, _ := d.GetUserByName(ctx, "admin")
	if !svc.VerifyAndConsumeTOTP(ctx, admin.ID, admin.Name, secret, codeNow, baseTime) {
		t.Fatal("首次有效 TOTP 必须验证成功")
	}
	// 同窗口重放必须拒绝
	if svc.VerifyAndConsumeTOTP(ctx, admin.ID, admin.Name, secret, codeNow, baseTime) {
		t.Fatal("同一时间窗 TOTP 重放必须被拒绝")
	}
	// 更旧 counter（前一个 30s 窗口）也必须拒绝
	if svc.VerifyAndConsumeTOTP(ctx, admin.ID, admin.Name, secret, codePrev, baseTime) {
		t.Fatal("更旧时间步 TOTP 必须被拒绝")
	}
	// 下一个 30s 窗口的新 counter 允许通过
	if !svc.VerifyAndConsumeTOTP(ctx, admin.ID, admin.Name, secret, codeNext, baseTime) {
		t.Fatal("更新的下一个时间步 TOTP 应允许通过")
	}
	// 新建 Service 实例模拟重启，验证持久化防重放仍然生效
	svc2 := NewService(svc.cfg, d, nil, nil, nil)
	if svc2.VerifyAndConsumeTOTP(ctx, admin.ID, admin.Name, secret, codeNext, baseTime) {
		t.Fatal("重启后同一 TOTP counter 仍必须被持久化记录拒绝")
	}
}

// BUG-102: 限流桶满时严禁随机淘汰活跃锁定桶，容量被活跃锁定桶占满时 fail-closed 拒绝。
func TestBug102_RateLimiterNeverEvictsActiveLockedBucketsAndFailsClosed(t *testing.T) {
	rl := NewRateLimiter(5*time.Minute, 2, 2)
	rl.maxBuckets = 2

	// 锁定 victim 账号与 10.0.0.1 IP（恰好填满 maxBuckets=2 且均为活跃锁定桶）
	rl.RecordFailure("login", "10.0.0.1", "victim")
	rl.RecordFailure("login", "10.0.0.1", "victim")

	if ok, _ := rl.Check("login", "10.0.0.1", "victim"); ok {
		t.Fatal("victim 应当已进入锁定状态")
	}

	// 大量新账号/IP 试图挤掉活跃锁定桶
	for i := 0; i < 20; i++ {
		rl.RecordFailure("login", "10.0.1.99", "attacker_flood")
	}

	// victim 必须仍然被锁定，绝不可被淘汰解封
	if ok, wait := rl.Check("login", "", "victim"); ok || wait <= 0 {
		t.Fatalf("活跃锁定账号被错误淘汰解封: ok=%v wait=%d", ok, wait)
	}
	// 全满且全是活跃锁定桶时，未知新来源 Check 必须 fail-closed
	if ok, wait := rl.Check("login", "10.0.9.9", "brand_new_user"); ok || wait <= 0 {
		t.Fatalf("活跃锁定桶占满容量时新请求应 fail-closed: ok=%v wait=%d", ok, wait)
	}

	// 验证存在非锁定空闲桶时，优先淘汰最旧空闲桶而非活跃锁定桶
	rl2 := NewRateLimiter(5*time.Minute, 2, 5)
	rl2.maxBuckets = 2
	rl2.RecordFailure("login", "", "locked_acc")
	rl2.RecordFailure("login", "", "locked_acc") // 已锁定
	rl2.RecordFailure("login", "", "idle_acc")   // 未锁定（1/2）
	// 插入新账号应淘汰 idle_acc，保留 locked_acc
	rl2.RecordFailure("login", "", "third_acc")
	if ok, _ := rl2.Check("login", "", "locked_acc"); ok {
		t.Fatal("淘汰空闲桶时绝不能误删活跃锁定桶")
	}
}

// BUG-116: ClearResourceCookie 必须下发 MaxAge=-1 且 HttpOnly 的过期 Set-Cookie。
func TestBug116_ClearResourceCookie(t *testing.T) {
	svc, _ := newAuthTestService(t)
	req := httptest.NewRequest(http.MethodPost, "https://mp.local/api/v1/login/logout", nil)
	rec := httptest.NewRecorder()
	svc.ClearResourceCookie(req, rec)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "MoviePilot" || cookies[0].MaxAge != -1 || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("ClearResourceCookie 属性不符合要求: %+v", cookies)
	}
}

// BUG-117 & BUG-136: signCount 归零克隆检测 + 免密码登录强制 UV bit。
func TestBug117And136_PasskeySignCountZeroRegressionAndUVRequired(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spkiBytes, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(spkiBytes)

	rpID := "localhost"
	origin := "https://localhost"
	ch := "challenge_bug117_136"

	// BUG-136: 仅有 UP (0x01) 而无 UV (0x04) 必须拒绝
	cd, ad, sig := buildSignedAssertion(t, rpID, origin, ch, 0x01, 1, priv)
	if _, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 0); err == nil {
		t.Fatal("缺少 UV bit (flags=0x01) 的免密码断言必须被拒绝")
	}

	// 含 UP|UV (0x05) 且 signCount 0 -> 1 成功
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, ch, 0x05, 1, priv)
	newCnt, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 0)
	if err != nil || newCnt != 1 {
		t.Fatalf("合法 UP|UV 断言 (0->1) 应通过: cnt=%d err=%v", newCnt, err)
	}

	// BUG-117: currentSignCount=1 时提交 signCount=0 归零必须拒绝！
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, ch, 0x05, 0, priv)
	if _, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 1); err == nil {
		t.Fatal("signCount 从 1 归零为 0 必须被克隆检测拒绝")
	}
	// 同计数 1 -> 1 也必须拒绝
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, ch, 0x05, 1, priv)
	if _, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 1); err == nil {
		t.Fatal("signCount 未严格递增 (1->1) 必须被拒绝")
	}
	// 递增 1 -> 2 应通过
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, ch, 0x05, 2, priv)
	if cnt2, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 1); err != nil || cnt2 != 2 {
		t.Fatalf("递增计数 (1->2) 应通过: cnt=%d err=%v", cnt2, err)
	}
	// 双侧均为 0（无计数器认证器）应通过
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, ch, 0x05, 0, priv)
	if cnt0, err := VerifyPasskeyAssertion(cd, ad, sig, ch, origin, rpID, pubB64, 0); err != nil || cnt0 != 0 {
		t.Fatalf("双侧 signCount=0 应通过: cnt=%d err=%v", cnt0, err)
	}
}

// BUG-118: 标准 WebAuthn CBOR attestationObject (EC2 P-256 与 RSA RS256) 提取公钥并完整完成断言验签。
func TestBug118_AttestationObjectCBORParsingEC2AndRSA(t *testing.T) {
	rpID := "mp.example.com"
	origin := "https://mp.example.com"
	credIDBytes := []byte("cred-id-ec2-123456")

	// 1. EC2 P-256
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	attB64 := buildAttestationObjectB64(rpID, credIDBytes, buildEC2COSEKey(&ecPriv.PublicKey), 0x45, 3) // UP|UV|AT
	attData, err := ParseAttestationObject(attB64, rpID)
	if err != nil {
		t.Fatalf("解析 EC2 attestationObject 失败: %v", err)
	}
	if attData.SignCount != 3 || attData.CredentialID != base64.RawURLEncoding.EncodeToString(credIDBytes) {
		t.Fatalf("EC2 attestationObject 元数据异常: %+v", attData)
	}
	cd, ad, sig := buildSignedAssertion(t, rpID, origin, "ch-ec2", 0x05, 4, ecPriv)
	if cnt, err := VerifyPasskeyAssertion(cd, ad, sig, "ch-ec2", origin, rpID, attData.PublicKeySPKI, attData.SignCount); err != nil || cnt != 4 {
		t.Fatalf("使用 attestationObject 提取的 EC2 公钥验签失败: cnt=%d err=%v", cnt, err)
	}

	// 2. RSA 2048 RS256
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaCredID := []byte("cred-id-rsa-987654")
	rsaAttB64 := buildAttestationObjectB64(rpID, rsaCredID, buildRSACOSEKey(&rsaPriv.PublicKey), 0x45, 0)
	rsaAttData, err := ParseAttestationObject(rsaAttB64, rpID)
	if err != nil {
		t.Fatalf("解析 RSA attestationObject 失败: %v", err)
	}
	cd, ad, sig = buildSignedAssertion(t, rpID, origin, "ch-rsa", 0x05, 1, rsaPriv)
	if cnt, err := VerifyPasskeyAssertion(cd, ad, sig, "ch-rsa", origin, rpID, rsaAttData.PublicKeySPKI, rsaAttData.SignCount); err != nil || cnt != 1 {
		t.Fatalf("使用 attestationObject 提取的 RSA 公钥验签失败: cnt=%d err=%v", cnt, err)
	}

	// 3. 不支持的 COSE kty 必须在解析阶段即失败
	var badCOSE bytes.Buffer
	badCOSE.Write(cborUint(5, 2))
	badCOSE.Write(cborInt(1))
	badCOSE.Write(cborInt(1)) // OKP (unsupported)
	badCOSE.Write(cborInt(3))
	badCOSE.Write(cborInt(-8))
	badAttB64 := buildAttestationObjectB64(rpID, []byte("bad-cred"), badCOSE.Bytes(), 0x45, 0)
	if _, err := ParseAttestationObject(badAttB64, rpID); err == nil {
		t.Fatal("不支持的 COSE 算法必须在 ParseAttestationObject 阶段失败")
	}
}
