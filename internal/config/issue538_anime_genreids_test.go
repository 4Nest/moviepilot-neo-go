package config_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

// TestIssue538_AnimeGenreIDsBlockedAcrossConfigLifecycle 验证 Issue #538 决策：
// Neo 固定采用默认 TMDB 动漫类型 ID [16]，不提供 ANIME_GENREIDS 配置亦不向插件暴露；
// ANIME_GENREIDS 必须持续留在废弃拦截黑名单中，确保老用户 app.env / 进程环境变量 / 历史 DB 残留
// 不会导致启动报错，也不会被吸收落库、投影回显或通过更新接口写入。
func TestIssue538_AnimeGenreIDsBlockedAcrossConfigLifecycle(t *testing.T) {
	ctx := context.Background()

	for _, variant := range []string{"ANIME_GENREIDS", "anime_genreids", " ANIME_GENREIDS "} {
		if !config.IsDeprecatedKey(variant) {
			t.Fatalf("期望 %q 保持在废弃拦截黑名单中", variant)
		}
	}

	// 1. 老用户 app.env 与进程环境变量中残留 ANIME_GENREIDS 时，加载与吸收必须平滑无报错且绝不落库
	t.Setenv("ANIME_GENREIDS", "16,10762")
	cfgDir := t.TempDir()
	envContent := "ANIME_GENREIDS=16,10762\nTMDB_LOCALE=zh-CN\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatalf("write app.env: %v", err)
	}

	boot, err := config.LoadBootstrap(cfgDir)
	if err != nil {
		t.Fatalf("含残留 ANIME_GENREIDS 的 app.env 不应导致 LoadBootstrap 失败: %v", err)
	}

	store := &memConfigStore{data: map[string]any{}}
	mgr := config.NewManager(boot, store)

	report, err := mgr.AbsorbLegacyEnv(ctx)
	if err != nil {
		t.Fatalf("AbsorbLegacyEnv 不应因残留 ANIME_GENREIDS 失败: %v", err)
	}
	if len(report.IgnoredDeprecated) != 1 || report.IgnoredDeprecated[0] != "ANIME_GENREIDS" {
		t.Fatalf("期望 IgnoredDeprecated=[ANIME_GENREIDS]，实际=%v", report.IgnoredDeprecated)
	}
	if _, exists := store.data[config.EnvConfigKeyPrefix+"ANIME_GENREIDS"]; exists {
		t.Fatalf("ANIME_GENREIDS 不应被吸收写入 systemconfig")
	}
	if store.data[config.EnvConfigKeyPrefix+"TMDB_LOCALE"] != "zh-CN" {
		t.Fatalf("同批活键 TMDB_LOCALE 应正常吸收，实际=%v", store.data[config.EnvConfigKeyPrefix+"TMDB_LOCALE"])
	}

	// 2. 即使历史库中已存在 Env:ANIME_GENREIDS 或裸键 ANIME_GENREIDS，GetRuntimeEnv 与 EnvProjection 均严格屏蔽
	store.data[config.EnvConfigKeyPrefix+"ANIME_GENREIDS"] = "16,10762"
	store.data["ANIME_GENREIDS"] = "16,10762"

	if val, ok := mgr.GetRuntimeEnv(ctx, "ANIME_GENREIDS"); ok || val != nil {
		t.Fatalf("GetRuntimeEnv 不应返回已废弃键 ANIME_GENREIDS: ok=%v val=%v", ok, val)
	}
	for _, maskSecrets := range []bool{true, false} {
		proj, err := mgr.EnvProjection(ctx, maskSecrets)
		if err != nil {
			t.Fatalf("EnvProjection(mask=%v) failed: %v", maskSecrets, err)
		}
		if _, exists := proj["ANIME_GENREIDS"]; exists {
			t.Fatalf("EnvProjection(mask=%v) 不应回显 ANIME_GENREIDS", maskSecrets)
		}
	}

	// 3. UpdateEnv 必须拒绝写入 ANIME_GENREIDS 并归入 ignoredDeprecated，同时放行同批活键
	delete(store.data, config.EnvConfigKeyPrefix+"ANIME_GENREIDS")
	delete(store.data, "ANIME_GENREIDS")

	succeeded, blocked, ignored, err := mgr.UpdateEnv(ctx, map[string]any{
		"ANIME_GENREIDS": "16,99",
		"TMDB_LOCALE":    "en-US",
	})
	if err != nil {
		t.Fatalf("UpdateEnv failed: %v", err)
	}
	if len(blocked) != 0 {
		t.Fatalf("unexpected blocked keys: %v", blocked)
	}
	if len(ignored) != 1 || ignored[0] != "ANIME_GENREIDS" {
		t.Fatalf("期望 UpdateEnv 忽略 ANIME_GENREIDS，实际 ignored=%v", ignored)
	}
	if succeeded["TMDB_LOCALE"] != "ok" || len(succeeded) != 1 {
		t.Fatalf("仅活键 TMDB_LOCALE 应更新成功，实际=%v", succeeded)
	}
	if _, exists := store.data[config.EnvConfigKeyPrefix+"ANIME_GENREIDS"]; exists {
		t.Fatalf("UpdateEnv 不应将 ANIME_GENREIDS 写入 systemconfig")
	}
}
