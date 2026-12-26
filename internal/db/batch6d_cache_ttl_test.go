package db_test

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func openBatch6DTwoDBs(t *testing.T, ctx context.Context) (*db.DB, *db.DB) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "batch6d_cache.db")
	dbA, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbA.Close() })
	dbB, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbB.Close() })
	return dbA, dbB
}

// TestBatch6D_H10R22_10_ConfigCacheShortTTLExpiryAndAPITokenDirect 回归验证 H10-R22-10：
// 1. Env:API_TOKEN 单键直查跨句柄零延迟实时生效；
// 2. 常规配置缓存引入短 TTL，跨句柄更新后在 TTL 到期时 GetConfig / GetString / ListConfigsByPrefix 全部自动刷新。
func TestBatch6D_H10R22_10_ConfigCacheShortTTLExpiryAndAPITokenDirect(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoDBs(t, ctx)

	// 缩短 TTL 以便单测快速确定性验证，同时保持单实例热命中
	dbA.SetConfigCacheTTL(30 * time.Millisecond)

	if err := dbA.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	if err := dbA.SetConfig(ctx, config.EnvConfigKeyPrefix+"API_TOKEN", "tok-old"); err != nil {
		t.Fatal(err)
	}

	cfgMgrA := config.NewManager(&config.BootstrapConfig{}, dbA)
	if v := cfgMgrA.GetString(ctx, "TMDB_LOCALE", ""); v != "zh-CN" {
		t.Fatalf("初始 TMDB_LOCALE = %q, want zh-CN", v)
	}

	// 实例 B 更新常规配置与 API_TOKEN
	if err := dbB.SetConfig(ctx, "Env:TMDB_LOCALE", "en-US"); err != nil {
		t.Fatal(err)
	}
	if err := dbB.SetConfig(ctx, config.EnvConfigKeyPrefix+"API_TOKEN", "tok-new"); err != nil {
		t.Fatal(err)
	}

	// Env:API_TOKEN 必须零延迟实时可见（无需等待 TTL）
	if tokVal, ok := cfgMgrA.GetRuntimeEnv(ctx, "API_TOKEN"); !ok || tokVal != "tok-new" {
		t.Fatalf("H10-R22-10: Env:API_TOKEN 应跨句柄实时可见，got=(%v, %v)", tokVal, ok)
	}

	// 等待短 TTL 过期后，常规配置所有读入口均须自动刷新看到新值
	time.Sleep(45 * time.Millisecond)

	gotVal, ok, err := dbA.GetConfig(ctx, "Env:TMDB_LOCALE")
	if err != nil || !ok || gotVal != "en-US" {
		t.Fatalf("H10-R22-10: TTL 过期后 GetConfig 应返回 en-US，实际=(%v, %v, %v)", gotVal, ok, err)
	}
	if gotStr := cfgMgrA.GetString(ctx, "TMDB_LOCALE", ""); gotStr != "en-US" {
		t.Fatalf("H10-R22-10: TTL 过期后 Manager.GetString 应返回 en-US，实际=%q", gotStr)
	}
	prefixList, err := dbA.ListConfigsByPrefix(ctx, "Env:")
	if err != nil {
		t.Fatal(err)
	}
	if prefixList["Env:TMDB_LOCALE"] != "en-US" {
		t.Fatalf("H10-R22-10: TTL 过期后 ListConfigsByPrefix 应返回 en-US，实际=%v", prefixList["Env:TMDB_LOCALE"])
	}
}

// TestBatch6D_H10R22_09_UserCacheShortTTLRefresh 回归验证 H10-R22-09：
// 1. GetUserByIDDirect 绕过缓存，跨句柄修改密码与禁用状态零延迟实时可见；
// 2. userCache 引入短 TTL 后，跨句柄更新在 TTL 到期后 GetUserByID / GetUserByName 自动刷新。
func TestBatch6D_H10R22_09_UserCacheShortTTLRefresh(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoDBs(t, ctx)
	dbA.SetUserCacheTTL(30 * time.Millisecond)

	u, err := dbA.CreateUser(ctx, &db.User{Name: "grace", HashedPassword: "h1", IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	// 预热 dbA userCache
	if got, err := dbA.GetUserByID(ctx, u.ID); err != nil || got == nil || got.HashedPassword != "h1" {
		t.Fatalf("预热 userCache 异常: got=%+v err=%v", got, err)
	}

	// dbB 改密并禁用
	h2 := "h2"
	if err := dbB.UpdateUserProfile(ctx, u.ID, nil, &h2, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := dbB.SetUserActive(ctx, "grace", false); err != nil {
		t.Fatal(err)
	}

	// GetUserByIDDirect 零延迟直查最新状态
	direct, err := dbA.GetUserByIDDirect(ctx, u.ID)
	if err != nil || direct == nil || direct.HashedPassword != "h2" || direct.IsActive {
		t.Fatalf("GetUserByIDDirect 应实时反映改密与禁用: got=%+v err=%v", direct, err)
	}

	// 短 TTL 过期后常规缓存接口自动刷新
	time.Sleep(45 * time.Millisecond)
	refreshed, err := dbA.GetUserByID(ctx, u.ID)
	if err != nil || refreshed == nil || refreshed.HashedPassword != "h2" || refreshed.IsActive {
		t.Fatalf("H10-R22-09: TTL 过期后 userCache 应自动刷新，实际=%+v err=%v", refreshed, err)
	}
}

// TestBatch6D_ConcurrentAdvanceCounterAndMergeConfig 验证跨双句柄并发 CAS 计数器推进与 JSON Map 合并持久化无丢更新。
func TestBatch6D_ConcurrentAdvanceCounterAndMergeConfig(t *testing.T) {
	ctx := context.Background()
	dbA, dbB := openBatch6DTwoDBs(t, ctx)

	// 1. 跨双句柄 20 协程并发争抢同一 counter=100，仅允许 1 次成功
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			h := dbA
			if idx%2 == 1 {
				h = dbB
			}
			ok, err := h.AdvanceUserConfigInt64Counter(ctx, "alice", "__last_totp_counter__", 100)
			if err == nil && ok {
				wins.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("并发 AdvanceUserConfigInt64Counter 期望 1 次胜出，实际=%d", got)
	}

	// 2. 跨双句柄并发 MergeJSONInt64MapConfig 写入不同键，所有未过期键均须完整保留
	now := time.Now().Unix()
	var mwg sync.WaitGroup
	mStart := make(chan struct{})
	for i := range 16 {
		mwg.Add(1)
		go func(idx int) {
			defer mwg.Done()
			<-mStart
			h := dbA
			if idx%2 == 1 {
				h = dbB
			}
			key := "k-" + string(rune('a'+idx))
			if _, _, _, err := h.MergeJSONInt64MapConfig(ctx, "__revoked_jwt_tokens__", map[string]int64{key: now + 3600}, nil, now, false); err != nil {
				t.Errorf("MergeJSONInt64MapConfig[%d] 失败: %v", idx, err)
			}
		}(i)
	}
	close(mStart)
	mwg.Wait()

	raw, ok, err := dbA.GetConfig(ctx, "__revoked_jwt_tokens__")
	if err != nil || !ok {
		t.Fatalf("读取合并结果失败: ok=%v err=%v", ok, err)
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 16 {
		t.Fatalf("跨句柄并发合并应保留全部 16 个键，实际 len=%d (%#v)", len(m), raw)
	}
}
