package config_test

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

func TestIssue316_DeprecatedKeysAndMetadataAlignment(t *testing.T) {
	ctx := context.Background()
	store := &memConfigStore{data: map[string]any{}}

	deprecatedKeys := []string{
		"FANART_ENABLE",
		"USAGE_STATISTIC_SHARE",
		"WORKFLOW_STATISTIC_SHARE",
		"PLEX_LOCAL_REFRESH",
		"SEARCH_MULTIPLE_NAME",
		"META_CACHE_EXPIRE",
		"SCRAP_SOURCE",
		"SEARCH_SOURCE",
		"USER_AGENT",
		"MESSAGER_TIME_RANGE",
		"LOG_LEVEL",
		"DEBUG",
		"GLOBAL_IMAGE_CACHE",
	}

	// 预设存量 DB 脏键，验证 EnvProjection / GetRuntimeEnv 严格屏蔽
	for _, k := range deprecatedKeys {
		if !config.IsDeprecatedKey(k) {
			t.Fatalf("期望 %s 被标记为废弃键", k)
		}
		store.data[config.EnvConfigKeyPrefix+k] = "legacy_val"
	}

	mgr := config.NewManager(&config.BootstrapConfig{ProjectName: "MoviePilot"}, store)

	// UpdateEnv 必须拒绝写入全部新增废弃键并归入 ignoredDeprecated
	updates := make(map[string]any, len(deprecatedKeys)+1)
	for _, k := range deprecatedKeys {
		updates[k] = "new_val"
	}
	updates["TMDB_LOCALE"] = "en-US"
	succeeded, blocked, ignored, err := mgr.UpdateEnv(ctx, updates)
	if err != nil {
		t.Fatalf("UpdateEnv failed: %v", err)
	}
	if len(blocked) != 0 {
		t.Fatalf("unexpected blocked keys: %v", blocked)
	}
	if len(ignored) != len(deprecatedKeys) {
		t.Fatalf("期望忽略 %d 个废弃键，实际=%d (%v)", len(deprecatedKeys), len(ignored), ignored)
	}
	if succeeded["TMDB_LOCALE"] != "ok" || len(succeeded) != 1 {
		t.Fatalf("仅活键 TMDB_LOCALE 应更新成功，实际=%v", succeeded)
	}

	// EnvProjection 与 GetRuntimeEnv 不应回显任何废弃键或 OCR_HOST，同时保留活键与新增默认值
	proj, err := mgr.EnvProjection(ctx, true)
	if err != nil {
		t.Fatalf("EnvProjection failed: %v", err)
	}
	for _, k := range append(deprecatedKeys, "OCR_HOST") {
		if _, exists := proj[k]; exists {
			t.Fatalf("EnvProjection 不应回显已移除/废弃键 %s", k)
		}
		if _, ok := mgr.GetRuntimeEnv(ctx, k); ok {
			t.Fatalf("GetRuntimeEnv 不应返回已移除/废弃键 %s", k)
		}
	}
	if proj["TMDB_LOCALE"] != "en-US" {
		t.Fatalf("TMDB_LOCALE 应为 en-US，实际=%v", proj["TMDB_LOCALE"])
	}
	if proj["EMBY_REFRESH_DEBOUNCE_SEC"] != 3 {
		t.Fatalf("EMBY_REFRESH_DEBOUNCE_SEC 默认应为 3，实际=%v", proj["EMBY_REFRESH_DEBOUNCE_SEC"])
	}
	// 有效活键不得误伤
	for _, aliveKey := range []string{"RECOGNIZE_SOURCE", "ADVANCED_MODE", "TMDB_IMAGE_DOMAIN"} {
		if _, ok := proj[aliveKey]; !ok {
			t.Fatalf("活键 %s 不应从 EnvProjection 中缺失", aliveKey)
		}
	}

	// SettingsDomainsMeta 键名拼写与指向核查
	badMetaKeys := map[string]bool{
		"NeoWarpPrewarmConfig":     true,
		"NeoWarpEdgeConfig":        true,
		"SearchFilterRuleGroup":    true,
		"SubscribeFilterRuleGroup": true,
		"StrmPolicyConfig":         true,
		"Cloud115Config":           true,
		"LOG_LEVEL":                true,
	}
	foundRequired := map[string]bool{
		"NeoWarpConfig":             false,
		"SearchFilterRuleGroups":    false,
		"SubscribeFilterRuleGroups": false,
		"U115StrmConfig":            false,
	}
	for _, dom := range config.SettingsDomainsMeta() {
		for _, mod := range dom.Modules {
			for _, ck := range mod.ConfigKeys {
				if badMetaKeys[ck] {
					t.Fatalf("SettingsDomainsMeta 模块 %s 仍含已修正/过时键 %s", mod.ID, ck)
				}
				if _, want := foundRequired[ck]; want {
					foundRequired[ck] = true
				}
			}
		}
	}
	for k, seen := range foundRequired {
		if !seen {
			t.Fatalf("SettingsDomainsMeta 缺少真实主存储键 %s", k)
		}
	}
}
