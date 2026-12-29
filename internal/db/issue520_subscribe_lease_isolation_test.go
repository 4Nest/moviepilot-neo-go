package db

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// TestIssue520_SubscribeInFlightLeasesIsolatedFromConfigSnapshot 验证 Issue #520 问题 2：
// 1. SubscribeInFlightLeases 已列入运行状态键，写入与删除不再失效常规系统配置缓存；
// 2. 写入大批租约后读取无关普通配置不再重建整份配置快照；
// 3. SubscribeInFlightLeases 仍可通过 GetConfig / GetConfigRaw 完整读写且不污染 ListConfigs。
func TestIssue520_SubscribeInFlightLeasesIsolatedFromConfigSnapshot(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue520_leases_iso.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "UnrelatedSetting", map[string]any{"enabled": true}); err != nil {
		t.Fatal(err)
	}

	// 预热常规配置快照
	val, ok, err := database.GetConfig(ctx, "Env:TMDB_LOCALE")
	if err != nil || !ok || val != "zh-CN" {
		t.Fatalf("首次读取常规配置失败: val=%#v ok=%v err=%v", val, ok, err)
	}
	genAfterWarm := database.configCacheGen.Load()
	loadsAfterWarm := database.configSnapshotLoads.Load()

	// 构造 1,100 条在途租约写入 SubscribeInFlightLeases
	type mockLease struct {
		SubID int64  `json:"sub_id"`
		Ep    int    `json:"episode"`
		Hash  string `json:"download_hash"`
		Title string `json:"torrent_title"`
	}
	leases := make([]mockLease, 0, 1100)
	for i := 1; i <= 1100; i++ {
		leases = append(leases, mockLease{
			SubID: int64(i/100 + 1),
			Ep:    i%100 + 1,
			Hash:  fmt.Sprintf("%040x", i),
			Title: fmt.Sprintf("Show.S01E%03d.2160p.WEB-DL", i),
		})
	}
	if err := database.SetConfig(ctx, "SubscribeInFlightLeases", leases); err != nil {
		t.Fatalf("写入 SubscribeInFlightLeases 失败: %v", err)
	}

	// 写入后常规配置缓存不得失效，读取无关配置不得重建整份快照
	if gotGen := database.configCacheGen.Load(); gotGen != genAfterWarm {
		t.Fatalf("写入 SubscribeInFlightLeases 不应递增 configCacheGen: before=%d after=%d", genAfterWarm, gotGen)
	}
	if database.configCache.Load() == nil {
		t.Fatal("写入 SubscribeInFlightLeases 不应清空 configCache")
	}
	unrelated, ok, err := database.GetConfig(ctx, "UnrelatedSetting")
	if err != nil || !ok || unrelated == nil {
		t.Fatalf("读取无关配置失败: val=%#v ok=%v err=%v", unrelated, ok, err)
	}
	if gotLoads := database.configSnapshotLoads.Load(); gotLoads != loadsAfterWarm {
		t.Fatalf("写入 SubscribeInFlightLeases 后读取无关配置不应重建快照: before=%d after=%d", loadsAfterWarm, gotLoads)
	}

	// GetConfigRaw 与 GetConfig 均可正常读取 SubscribeInFlightLeases
	raw, ok, err := database.GetConfigRaw(ctx, "SubscribeInFlightLeases")
	if err != nil || !ok {
		t.Fatalf("GetConfigRaw(SubscribeInFlightLeases) 失败: ok=%v err=%v", ok, err)
	}
	var decoded []mockLease
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil || len(decoded) != 1100 {
		t.Fatalf("反序列化 SubscribeInFlightLeases 异常: len=%d err=%v", len(decoded), err)
	}
	if directVal, directOK, derr := database.GetConfig(ctx, "SubscribeInFlightLeases"); derr != nil || !directOK || directVal == nil {
		t.Fatalf("GetConfig(SubscribeInFlightLeases) 失败: ok=%v err=%v", directOK, derr)
	}

	// 即使常规快照失效重建，ListConfigs 也不应包含 SubscribeInFlightLeases
	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "en-US"); err != nil {
		t.Fatal(err)
	}
	allCfg, err := database.ListConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := allCfg["SubscribeInFlightLeases"]; leaked {
		t.Fatal("常规配置快照 ListConfigs 不应包含 SubscribeInFlightLeases")
	}

	// 删除 SubscribeInFlightLeases 同样不失效常规配置缓存
	genBeforeDel := database.configCacheGen.Load()
	loadsBeforeDel := database.configSnapshotLoads.Load()
	if err := database.DeleteConfig(ctx, "SubscribeInFlightLeases"); err != nil {
		t.Fatal(err)
	}
	if gotGen := database.configCacheGen.Load(); gotGen != genBeforeDel {
		t.Fatalf("删除 SubscribeInFlightLeases 不应递增 configCacheGen: before=%d after=%d", genBeforeDel, gotGen)
	}
	if _, ok, err := database.GetConfig(ctx, "Env:TMDB_LOCALE"); err != nil || !ok {
		t.Fatalf("删除运行状态键后读取常规配置异常: ok=%v err=%v", ok, err)
	}
	if gotLoads := database.configSnapshotLoads.Load(); gotLoads != loadsBeforeDel {
		t.Fatalf("删除 SubscribeInFlightLeases 后不应重建常规配置快照: before=%d after=%d", loadsBeforeDel, gotLoads)
	}
}
