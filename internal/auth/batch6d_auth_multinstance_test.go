package auth

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func openBatch6DTwoHandles(t *testing.T, ctx context.Context) (*db.DB, *db.DB) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "batch6d_shared.db")
	d1, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d1.Close() })
	d2, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d2.Close() })
	return d1, d2
}

func batch6DTestCfg() *config.BootstrapConfig {
	return &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		SecretKey:                        "batch6d-secret-key-0123456789abcdef",
		ResourceSecretKey:                "batch6d-res-secret-key-0123456789ab",
		Superuser:                        "admin",
		AccessTokenExpireMinutes:         120,
		ResourceAccessTokenExpireSeconds: 1800,
	}
}

// TestBatch6D_H10R22_07_CrossInstanceRevocationSync 回归验证 H10-R22-07：
// 实例 A 已预热吊销表后，实例 B 登出吊销令牌并落库，实例 A 必须实时感知并拒绝该令牌。
func TestBatch6D_H10R22_07_CrossInstanceRevocationSync(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoHandles(t, ctx)
	bcfg := batch6DTestCfg()

	u, err := dbA.CreateUser(ctx, &db.User{Name: "alice", HashedPassword: "hash-1", IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	svcA := NewService(bcfg, dbA, nil, nil, nil)
	svcB := NewService(bcfg, dbB, nil, nil, nil)

	tok, err := svcA.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// 预热 A 实例吊销表
	if _, _, err := svcA.ValidateToken(ctx, tok, PurposeAuthentication, false); err != nil {
		t.Fatalf("初始验证令牌失败: %v", err)
	}
	// B 实例登出吊销
	if !svcB.RevokeToken(ctx, tok, PurposeAuthentication) {
		t.Fatal("实例 B RevokeToken 应返回 true")
	}

	// 已预热的实例 A 必须立即返回 ErrTokenRevoked
	if _, _, err := svcA.ValidateToken(ctx, tok, PurposeAuthentication, false); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("H10-R22-07: 已预热实例 A 必须感知实例 B 吊销并返回 ErrTokenRevoked，实际=%v", err)
	}
}

// TestBatch6D_H10R22_08_CrossInstanceRevocationMergeNoLostUpdate 回归验证 H10-R22-08：
// 多实例预热后先后及并发登出不同令牌时，持久化必须与 DB 最新未过期吊销集原子合并，绝不丢失先写吊销项。
func TestBatch6D_H10R22_08_CrossInstanceRevocationMergeNoLostUpdate(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoHandles(t, ctx)
	bcfg := batch6DTestCfg()

	u, err := dbA.CreateUser(ctx, &db.User{Name: "carol", HashedPassword: "hash-c", IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	svcC := NewService(bcfg, dbA, nil, nil, nil)
	svcD := NewService(bcfg, dbB, nil, nil, nil)

	tok1, err := svcC.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tok2, err := svcC.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := svcC.DecodeToken(tok1, PurposeAuthentication)
	if err != nil {
		t.Fatal(err)
	}
	// 两实例均先预热吊销快照
	svcC.IsTokenRevoked(ctx, tok1, p1)
	svcD.IsTokenRevoked(ctx, tok1, p1)

	if !svcC.RevokeToken(ctx, tok1, PurposeAuthentication) {
		t.Fatal("svcC.RevokeToken(tok1) 失败")
	}
	if !svcD.RevokeToken(ctx, tok2, PurposeAuthentication) {
		t.Fatal("svcD.RevokeToken(tok2) 失败")
	}

	// 并发从两实例再各吊销 6 张令牌，验证无并发丢更新
	const perInst = 6
	extraTokens := make([]string, 0, perInst*2)
	for range perInst * 2 {
		tk, terr := svcC.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, "", time.Hour)
		if terr != nil {
			t.Fatal(terr)
		}
		extraTokens = append(extraTokens, tk)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range perInst {
		wg.Add(2)
		go func(tk string) {
			defer wg.Done()
			<-start
			svcC.RevokeToken(ctx, tk, PurposeAuthentication)
		}(extraTokens[i])
		go func(tk string) {
			defer wg.Done()
			<-start
			svcD.RevokeToken(ctx, tk, PurposeAuthentication)
		}(extraTokens[perInst+i])
	}
	close(start)
	wg.Wait()

	// 模拟重启：全新实例必须拒绝 tok1、tok2 及全部并发吊销令牌
	fresh := NewService(bcfg, dbA, nil, nil, nil)
	for idx, tk := range append([]string{tok1, tok2}, extraTokens...) {
		if _, _, verr := fresh.ValidateToken(ctx, tk, PurposeAuthentication, false); !errors.Is(verr, ErrTokenRevoked) {
			t.Fatalf("H10-R22-08: 重启后令牌[%d]吊销记录丢失，期望 ErrTokenRevoked，实际=%v", idx, verr)
		}
	}
}

// TestBatch6D_H10R25_07_RevocationNeverEvictsUnexpiredJWT 回归验证 H10-R25-07：
// 1. 吊销表达到 4096 上限后再新增吊销，严禁按最小 exp 驱逐任何未过期受害者令牌；
// 2. 单用户滥刷超过 256 条登出时自动折叠为该用户水位线控制内存，不影响其他受害者用户。
func TestBatch6D_H10R25_07_RevocationNeverEvictsUnexpiredJWT(t *testing.T) {
	ctx := context.Background()
	dbA, _ := openBatch6DTwoHandles(t, ctx)
	bcfg := batch6DTestCfg()

	pwHash, err := HashPassword("DavePass123!")
	if err != nil {
		t.Fatal(err)
	}
	dave, err := dbA.CreateUser(ctx, &db.User{Name: "dave", HashedPassword: pwHash, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(bcfg, dbA, nil, nil, nil)
	davePwdVer := ComputePasswordFingerprint(bcfg.SecretKey, dave.HashedPassword)
	atkPwdVer := davePwdVer

	// 1. 受害者 30 分钟 TTL 令牌先吊销
	victimTok, err := svc.CreateToken(dave.ID, dave.Name, false, 1, PurposeAuthentication, davePwdVer, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !svc.RevokeToken(ctx, victimTok, PurposeAuthentication) {
		t.Fatal("受害者令牌吊销失败")
	}
	vPayload, err := svc.DecodeToken(victimTok, PurposeAuthentication)
	if err != nil {
		t.Fatal(err)
	}
	victimKey := tokenRevocationKey(victimTok, vPayload)

	// 2. 填满 4095 条更晚过期的未过期条目，再通过公开 API 吊销新令牌触发超限
	nowUnix := time.Now().UTC().Unix()
	svc.tokenRevokeMu.Lock()
	svc.revokedTokensLoaded = true
	for i := range maxRevokedTokensEntries - 1 {
		svc.revokedTokens[fmt.Sprintf("jti:other-session-%d", i)] = nowUnix + 7200
	}
	svc.tokenRevokeMu.Unlock()

	atkTok, err := svc.CreateToken(dave.ID, dave.Name, false, 1, PurposeAuthentication, davePwdVer, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !svc.RevokeToken(ctx, atkTok, PurposeAuthentication) {
		t.Fatal("新增令牌吊销失败")
	}

	if !svc.IsTokenRevoked(ctx, victimTok, vPayload) {
		t.Fatal("H10-R25-07: 未过期的受害者吊销项绝不能被驱逐")
	}
	if _, _, verr := svc.ValidateToken(ctx, victimTok, PurposeAuthentication, false); !errors.Is(verr, ErrTokenRevoked) {
		t.Fatalf("H10-R25-07: 受害者已登出 JWT 复活，期望 ErrTokenRevoked，实际=%v", verr)
	}
	diskRaw, found, err := dbA.GetConfig(ctx, RevokedTokensConfigKey)
	if err != nil || !found {
		t.Fatalf("持久化吊销表缺失: found=%v err=%v", found, err)
	}
	if diskMap, ok := diskRaw.(map[string]any); !ok {
		t.Fatalf("持久化吊销表类型异常: %T", diskRaw)
	} else if _, stillThere := diskMap[victimKey]; !stillThere {
		t.Fatal("H10-R25-07: 受害者吊销键在持久化快照中被驱逐丢失")
	}

	// 3. 单用户滥刷 >256 次登出：自动折叠该攻击者自身条目为单条水位线，
	//    内存条目数被压缩，攻击者全部旧令牌仍被吊销，且受害者 dave 的吊销条目完好无损。
	dbFold, _ := openBatch6DTwoHandles(t, ctx)
	dave2, err := dbFold.CreateUser(ctx, &db.User{Name: "dave2", HashedPassword: pwHash, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	attacker2, err := dbFold.CreateUser(ctx, &db.User{Name: "spammer2", HashedPassword: pwHash, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	svc2 := NewService(bcfg, dbFold, nil, nil, nil)
	victimTok2, err := svc2.CreateToken(dave2.ID, dave2.Name, false, 1, PurposeAuthentication, davePwdVer, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !svc2.RevokeToken(ctx, victimTok2, PurposeAuthentication) {
		t.Fatal("受害者令牌吊销失败")
	}
	var firstSpamTok string
	for i := range maxPerUserRevokedEntries + 5 {
		spTok, serr := svc2.CreateToken(attacker2.ID, attacker2.Name, false, 1, PurposeAuthentication, atkPwdVer, 2*time.Hour)
		if serr != nil {
			t.Fatal(serr)
		}
		if i == 0 {
			firstSpamTok = spTok
		}
		if !svc2.RevokeToken(ctx, spTok, PurposeAuthentication) {
			t.Fatalf("spammer 第 %d 次 RevokeToken 失败", i)
		}
	}
	if cnt := svc2.RevokedTokenCount(); cnt > 16 {
		t.Fatalf("单用户滥刷折叠后条目数应收敛至极小值，实际=%d", cnt)
	}
	if _, _, verr := svc2.ValidateToken(ctx, firstSpamTok, PurposeAuthentication, false); !errors.Is(verr, ErrTokenRevoked) {
		t.Fatalf("折叠后攻击者首张已登出令牌仍须返回 ErrTokenRevoked，实际=%v", verr)
	}
	if _, _, verr := svc2.ValidateToken(ctx, victimTok2, PurposeAuthentication, false); !errors.Is(verr, ErrTokenRevoked) {
		t.Fatalf("攻击者刷登出折叠不得影响受害者吊销状态，实际=%v", verr)
	}
}

// TestBatch6D_H10R22_09_CrossInstancePasswordAndDisableRevocation 回归验证 H10-R22-09：
// 实例 A 预热用户缓存后，实例 B 修改密码或禁用用户，实例 A 的 ValidateToken 必须立即拒绝旧令牌。
func TestBatch6D_H10R22_09_CrossInstancePasswordAndDisableRevocation(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoHandles(t, ctx)
	bcfg := batch6DTestCfg()

	u, err := dbA.CreateUser(ctx, &db.User{Name: "erin", HashedPassword: "hash-v1", IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	pwdVer1 := ComputePasswordFingerprint(bcfg.SecretKey, "hash-v1")
	svcA := NewService(bcfg, dbA, nil, nil, nil)
	tok, err := svcA.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, pwdVer1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// 预热 A 的用户缓存与令牌校验
	if _, err := dbA.GetUserByID(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svcA.ValidateToken(ctx, tok, PurposeAuthentication, false); err != nil {
		t.Fatalf("初始 A ValidateToken 失败: %v", err)
	}

	// 1. B 实例改密：A 必须立即返回 ErrTokenRevoked
	newHash := "hash-v2"
	if err := dbB.UpdateUserProfile(ctx, u.ID, nil, &newHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svcA.ValidateToken(ctx, tok, PurposeAuthentication, false); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("H10-R22-09: 实例 B 改密后实例 A 必须返回 ErrTokenRevoked，实际=%v", err)
	}

	// 2. B 实例禁用账号：即使换新密码指纹令牌，A 也必须立即返回 ErrUserInactive
	pwdVer2 := ComputePasswordFingerprint(bcfg.SecretKey, newHash)
	tok2, err := svcA.CreateToken(u.ID, u.Name, false, 1, PurposeAuthentication, pwdVer2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbB.SetUserActive(ctx, "erin", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svcA.ValidateToken(ctx, tok2, PurposeAuthentication, false); !errors.Is(err, ErrUserInactive) {
		t.Fatalf("H10-R22-09: 实例 B 禁用账号后实例 A 必须返回 ErrUserInactive，实际=%v", err)
	}
}

// TestBatch6D_H10R25_06_MultiInstanceTOTPAtomicCASNoReplay 回归验证 H10-R25-06：
// 1. 多实例共享 DB 时，实例 B 缓存旧 counter 后，实例 A 消费的新窗口 TOTP 在实例 B 重放必须被拒绝；
// 2. 多实例并发重放同一有效 TOTP，有且仅有 1 次消费成功。
func TestBatch6D_H10R25_06_MultiInstanceTOTPAtomicCASNoReplay(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoHandles(t, ctx)
	secret, _, err := GenerateOTPSecret("frank", "MoviePilot")
	if err != nil {
		t.Fatal(err)
	}
	u, err := dbA.CreateUser(ctx, &db.User{
		Name: "frank", HashedPassword: "x", IsActive: true, IsOTP: true, OTPSecret: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := batch6DTestCfg()
	instA := NewService(cfg, dbA, nil, nil, nil)
	instB := NewService(cfg, dbB, nil, nil, nil)

	t0 := time.Unix(1700000010, 0).UTC()
	t1 := t0.Add(totpPeriodSec * time.Second)
	t2 := t1.Add(totpPeriodSec * time.Second)

	code0, err := ComputeTOTP(secret, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !instB.VerifyAndConsumeTOTP(ctx, u.ID, u.Name, secret, code0, t0) {
		t.Fatal("instB 首次消费 code0 失败")
	}

	code1, err := ComputeTOTP(secret, t1)
	if err != nil {
		t.Fatal(err)
	}
	if !instA.VerifyAndConsumeTOTP(ctx, u.ID, u.Name, secret, code1, t1) {
		t.Fatal("instA 消费新窗口 code1 失败")
	}

	// 实例 B 重放已在实例 A 消费的 code1 必须被原子拒绝
	if instB.VerifyAndConsumeTOTP(ctx, u.ID, u.Name, secret, code1, t1) {
		t.Fatal("H10-R25-06: 实例 B 不得接受已在实例 A 消费的 TOTP 口令重放")
	}
	if instA.VerifyAndConsumeTOTP(ctx, u.ID, u.Name, secret, code1, t1) {
		t.Fatal("实例 A 不得接受已消费 TOTP 重放")
	}

	// 跨双实例高并发竞态重放同一有效 code2：有且仅有 1 个成功
	code2, err := ComputeTOTP(secret, t2)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 24
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			svc := instA
			if idx%2 == 1 {
				svc = instB
			}
			if svc.VerifyAndConsumeTOTP(ctx, u.ID, u.Name, secret, code2, t2) {
				wins.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("H10-R25-06: 跨实例并发消费同一 TOTP 期望恰好 1 次成功，实际=%d", got)
	}
}
