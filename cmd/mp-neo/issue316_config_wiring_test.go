package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func openIssue316AppDB(t *testing.T) (*db.DB, *config.Manager) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue316_app.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	boot := &config.BootstrapConfig{ProjectName: "MoviePilot"}
	return database, config.NewManager(boot, database)
}

func TestIssue316_TMDBLocaleDebounceProbeAndStrmFallback(t *testing.T) {
	ctx := context.Background()
	database, cfgMgr := openIssue316AppDB(t)

	// 1. TMDB_LOCALE 初始化默认 zh-CN，修改后经 applyMetadataHTTPAndDomainConfig 热更新立即生效
	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", Language: "zh-CN"})
	applyMetadataHTTPAndDomainConfig(ctx, cfgMgr, database, tmdbCli, nil, nil, nil, nil)
	if got := tmdbCli.Language(); got != "zh-CN" {
		t.Fatalf("默认 TMDB_LOCALE 应为 zh-CN，实际=%q", got)
	}
	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-TW"); err != nil {
		t.Fatal(err)
	}
	applyMetadataHTTPAndDomainConfig(ctx, cfgMgr, database, tmdbCli, nil, nil, nil, nil)
	if got := tmdbCli.Language(); got != "zh-TW" {
		t.Fatalf("热更新 TMDB_LOCALE 后应为 zh-TW，实际=%q", got)
	}
	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", ""); err != nil {
		t.Fatal(err)
	}
	applyMetadataHTTPAndDomainConfig(ctx, cfgMgr, database, tmdbCli, nil, nil, nil, nil)
	if got := tmdbCli.Language(); got != "zh-CN" {
		t.Fatalf("清空 TMDB_LOCALE 后应回退 zh-CN，实际=%q", got)
	}

	// 2. EMBY_REFRESH_DEBOUNCE_SEC 解析与范围限幅 [1, 300]，默认 3s
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != mediaserver.DefaultRefreshDebounce {
		t.Fatalf("默认防抖窗口应为 %v，实际=%v", mediaserver.DefaultRefreshDebounce, got)
	}
	_ = database.SetConfig(ctx, "Env:EMBY_REFRESH_DEBOUNCE_SEC", 45)
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != 45*time.Second {
		t.Fatalf("设置 45s 后应返回 45s，实际=%v", got)
	}
	_ = database.SetConfig(ctx, "Env:EMBY_REFRESH_DEBOUNCE_SEC", 999)
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != 300*time.Second {
		t.Fatalf("超出上限 999s 应限幅为 300s，实际=%v", got)
	}
	_ = database.SetConfig(ctx, "Env:EMBY_REFRESH_DEBOUNCE_SEC", 0)
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != mediaserver.DefaultRefreshDebounce {
		t.Fatalf("非法值 0 应回退默认值 %v，实际=%v", mediaserver.DefaultRefreshDebounce, got)
	}

	// 3. TransferMediaInfoProbe 门控默认 true，显式 false 时立即关闭
	if !resolveTransferMediaInfoProbeEnabled(ctx, database) {
		t.Fatalf("未配置 TransferMediaInfoProbe 时应默认 true")
	}
	_ = database.SetConfig(ctx, "TransferMediaInfoProbe", false)
	if resolveTransferMediaInfoProbeEnabled(ctx, database) {
		t.Fatalf("TransferMediaInfoProbe=false 时必须返回 false")
	}
	_ = database.SetConfig(ctx, "TransferMediaInfoProbe", true)
	if !resolveTransferMediaInfoProbeEnabled(ctx, database) {
		t.Fatalf("TransferMediaInfoProbe=true 时必须返回 true")
	}

	// 4. loadMediaServersFromDB 优先从 U115StrmConfig.strm_output_dir 构造回退路径映射，再回退 StrmPolicyConfig
	_ = database.SetConfig(ctx, api.SyncDeleteConfigKey, map[string]any{
		"emby_path_prefix": "/emby_strm",
	})
	_ = database.SetConfig(ctx, "StrmPolicyConfig", map[string]any{
		"strm_output_dir": "/legacy_strm",
	})
	_ = database.SetConfig(ctx, api.U115StrmConfigKey, map[string]any{
		"strm_output_dir": "/new_u115_strm",
	})
	_ = database.SetConfig(ctx, "MediaServers", []map[string]any{
		{
			"name":    "EmbyMain",
			"type":    "emby",
			"enabled": true,
			"config": map[string]any{
				"host":   "http://127.0.0.1:8096",
				"apikey": "emby_key_123",
			},
		},
	})
	msMgr := mediaserver.NewManager(mediaserver.DefaultRefreshDebounce, nil)
	defer msMgr.Close(ctx)
	loadMediaServersFromDB(ctx, database, msMgr, nil)
	cli, err := msMgr.GetClient("EmbyMain")
	if err != nil {
		t.Fatalf("GetClient EmbyMain failed: %v", err)
	}
	mappings := cli.Config().PathMappings
	if len(mappings) != 1 || mappings[0].LocalPrefix != "/new_u115_strm" || mappings[0].RemotePrefix != "/emby_strm" {
		t.Fatalf("应优先采用 U115StrmConfig.strm_output_dir 作为路径映射回退，实际=%+v", mappings)
	}

	// 清空 U115StrmConfig 后应回退 StrmPolicyConfig
	_ = database.SetConfig(ctx, api.U115StrmConfigKey, map[string]any{})
	loadMediaServersFromDB(ctx, database, msMgr, nil)
	cli, _ = msMgr.GetClient("EmbyMain")
	mappings = cli.Config().PathMappings
	if len(mappings) != 1 || mappings[0].LocalPrefix != "/legacy_strm" || mappings[0].RemotePrefix != "/emby_strm" {
		t.Fatalf("U115StrmConfig 无 strm_output_dir 时应回退 StrmPolicyConfig，实际=%+v", mappings)
	}
}

// TestEmbyRefreshDebounceResetClearsBareKeyShadow 验证：
// 1. 历史裸键 EMBY_REFRESH_DEBOUNCE_SEC=45 存在时，经 UpdateEnv 置空后恢复默认 3s 且同步清理裸键阴影；
// 2. 即使存量库已同时存在 Env:EMBY_REFRESH_DEBOUNCE_SEC="" 与历史残留裸键 45，读取层亦直接恢复默认 3s。
func TestEmbyRefreshDebounceResetClearsBareKeyShadow(t *testing.T) {
	ctx := context.Background()
	database, cfgMgr := openIssue316AppDB(t)

	// 1. 仅存在历史裸键 45 -> 生效 45s
	if err := database.SetConfig(ctx, "EMBY_REFRESH_DEBOUNCE_SEC", 45); err != nil {
		t.Fatal(err)
	}
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != 45*time.Second {
		t.Fatalf("期望重置前防抖为 45s，实际=%v", got)
	}

	// 2. 通过 UpdateEnv 清空恢复默认 -> 同步清裸键阴影并立即恢复默认 3s
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"EMBY_REFRESH_DEBOUNCE_SEC": ""}); err != nil {
		t.Fatal(err)
	}
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != mediaserver.DefaultRefreshDebounce {
		t.Fatalf("清空 EMBY_REFRESH_DEBOUNCE_SEC 后应恢复默认 %v，实际=%v", mediaserver.DefaultRefreshDebounce, got)
	}

	// 3. 存量脏库场景：Env:EMBY_REFRESH_DEBOUNCE_SEC="" 与历史裸键 45 并存时，显式 Env: 键优先恢复默认 3s
	if err := database.SetConfig(ctx, "EMBY_REFRESH_DEBOUNCE_SEC", 45); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, config.EnvConfigKeyPrefix+"EMBY_REFRESH_DEBOUNCE_SEC", ""); err != nil {
		t.Fatal(err)
	}
	if got := resolveMediaServerRefreshDebounce(ctx, cfgMgr, database); got != mediaserver.DefaultRefreshDebounce {
		t.Fatalf("存量脏库 Env:EMBY_REFRESH_DEBOUNCE_SEC=\"\" 与裸键共存时应恢复默认 %v，实际=%v", mediaserver.DefaultRefreshDebounce, got)
	}
}
