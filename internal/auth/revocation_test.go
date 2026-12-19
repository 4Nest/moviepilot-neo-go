package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/golang-jwt/jwt/v5"
)

func newRevocationTestFixture(t *testing.T) (*Service, *db.DB, *config.BootstrapConfig, *db.User) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "revocation.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfg := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		SecretKey:                        "unit_test_secret_key_revocation_123456",
		ResourceSecretKey:                "unit_test_resource_secret_key_123456",
		APIToken:                         "unit_test_api_token_123456",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	svc := NewService(cfg, database, nil, nil, nil)
	if err := svc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化默认管理员失败: %v", err)
	}
	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询管理员失败: user=%v err=%v", adminUser, err)
	}
	return svc, database, cfg, adminUser
}

func TestBugP1_03_JWTRevocationLegacyCompatibilityRestartAndExpiryPrune(t *testing.T) {
	ctx := context.Background()
	svc, database, cfg, adminUser := newRevocationTestFixture(t)

	var clockMu sync.RWMutex
	now := time.Now().UTC().Truncate(time.Second)
	svc.nowFn = func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	// 1. 两次签发均带唯一 jti 且互不相同
	tokA, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken A 失败: %v", err)
	}
	tokB, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 30*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken B 失败: %v", err)
	}
	payA, err := svc.DecodeToken(tokA, PurposeAuthentication)
	if err != nil || payA.JTI == "" {
		t.Fatalf("新签发 JWT 必须包含非空 jti: payload=%+v err=%v", payA, err)
	}
	payB, err := svc.DecodeToken(tokB, PurposeAuthentication)
	if err != nil || payB.JTI == "" || payB.JTI == payA.JTI {
		t.Fatalf("两次签发 JWT 的 jti 必须唯一: a=%q b=%q err=%v", payA.JTI, payB.JTI, err)
	}

	// 2. 吊销 tokA 仅拦截 tokA，不影响同用户的另一会话 tokB
	if !svc.RevokeToken(ctx, tokA, PurposeAuthentication) {
		t.Fatalf("RevokeToken(tokA) 应返回 true")
	}
	if _, _, err := svc.ValidateToken(ctx, tokA, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("已吊销 tokA 应返回 ErrTokenRevoked，实际=%v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, tokB, PurposeAuthentication, true); err != nil {
		t.Fatalf("同用户另一活跃会话 tokB 不应被误杀: %v", err)
	}

	// 3. 伪造/非法令牌不得污染吊销表
	beforeCnt := svc.RevokedTokenCount()
	if svc.RevokeToken(ctx, "not.a.valid.jwt", PurposeAuthentication) {
		t.Fatalf("非法 JWT 不应被写入吊销表")
	}
	if svc.RevokedTokenCount() != beforeCnt {
		t.Fatalf("非法 JWT 污染了吊销表计数: before=%d after=%d", beforeCnt, svc.RevokedTokenCount())
	}

	// 4. 兼容无 jti 的存量旧 JWT：按 SHA-256 指纹吊销直至其 exp
	legacyClaims := jwtClaims{
		Username:  adminUser.Name,
		SuperUser: true,
		Level:     2,
		Purpose:   PurposeAuthentication,
		PwdVer:    pwdVer,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   strconv.FormatInt(adminUser.ID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
		},
	}
	legacyTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, legacyClaims).SignedString([]byte(cfg.SecretKey))
	if err != nil {
		t.Fatalf("签发无 jti 旧 JWT 失败: %v", err)
	}
	legacyPay, err := svc.DecodeToken(legacyTok, PurposeAuthentication)
	if err != nil || legacyPay.JTI != "" {
		t.Fatalf("旧 JWT 应成功解码且 jti 为空: payload=%+v err=%v", legacyPay, err)
	}
	if !svc.RevokeToken(ctx, legacyTok, PurposeAuthentication) {
		t.Fatalf("吊销无 jti 旧 JWT 失败")
	}
	if _, _, err := svc.ValidateToken(ctx, legacyTok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("已吊销无 jti 旧 JWT 应返回 ErrTokenRevoked，实际=%v", err)
	}

	// 5. 模拟服务重启（新建 Service 共享同一 DB）：已吊销的 tokA 与 legacyTok 仍不可复活，tokB 仍有效
	restartedSvc := NewService(cfg, database, nil, nil, nil)
	restartedSvc.nowFn = svc.nowFn
	if _, _, err := restartedSvc.ValidateToken(ctx, tokA, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("重启后已吊销 tokA 不得复活，实际=%v", err)
	}
	if _, _, err := restartedSvc.ValidateToken(ctx, legacyTok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("重启后已吊销无 jti 旧 JWT 不得复活，实际=%v", err)
	}
	if _, _, err := restartedSvc.ValidateToken(ctx, tokB, PurposeAuthentication, true); err != nil {
		t.Fatalf("重启后未登出 tokB 应继续有效: %v", err)
	}

	// 6. 推进时钟越过 tokA 与 legacyTok 的 exp，验证过期条目自动回收且不无限增长
	advanceClock(20 * time.Minute)
	if got := restartedSvc.PruneRevokedTokens(ctx); got != 2 {
		t.Fatalf("应回收 2 条已过期吊销记录，实际=%d", got)
	}
	if restartedSvc.RevokedTokenCount() != 0 {
		t.Fatalf("过期回收后内存吊销表应为空，实际=%d", restartedSvc.RevokedTokenCount())
	}
	if _, exists, err := database.GetConfig(ctx, RevokedTokensConfigKey); err != nil || exists {
		t.Fatalf("全部吊销条目过期清理后持久化键应被移除，实际 exists=%v err=%v", exists, err)
	}

	// 7. 验证改密 pwd_ver 机制不受破坏：改密后未显式登出的 tokB 仍立即失效
	newHash, err := HashPassword("UpdatedAdmin@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateUserProfile(ctx, adminUser.ID, nil, &newHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	restartedSvc.RevokeUserTokens(ctx, adminUser.ID, adminUser.Name)
	if _, _, err := restartedSvc.ValidateToken(ctx, tokB, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("改密后旧会话 tokB 必须因 pwd_ver 变更被吊销，实际=%v", err)
	}
}

func TestBugP1_03_ConcurrentRevokeAndValidateRace(t *testing.T) {
	ctx := context.Background()
	svc, _, cfg, adminUser := newRevocationTestFixture(t)
	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	const workers = 16
	tokens := make([]string, workers)
	for i := 0; i < workers; i++ {
		tok, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, time.Hour)
		if err != nil {
			t.Fatalf("CreateToken[%d] 失败: %v", i, err)
		}
		tokens[i] = tok
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			svc.RevokeToken(ctx, tokens[idx], PurposeAuthentication)
			_, _, _ = svc.ValidateToken(ctx, tokens[idx], PurposeAuthentication, true)
			_ = svc.PruneRevokedTokens(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, tok := range tokens {
		if _, _, err := svc.ValidateToken(ctx, tok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
			t.Fatalf("并发吊销后 tokens[%d] 应返回 ErrTokenRevoked，实际=%v", i, err)
		}
	}
	if svc.RevokedTokenCount() != workers {
		t.Fatalf("并发吊销计数异常: got=%d want=%d", svc.RevokedTokenCount(), workers)
	}
}
