package config_test

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

// TestUpdateEnvSyncsExistingBareKeyShadow 验证：
// 1. 若历史曾通过 /system/setting/<UPPER> 写入同名全大写裸键，UpdateEnv 更新或清空为 "" 时会同步覆写裸键消除双键阴影；
// 2. 若原本不存在该历史裸键，UpdateEnv 仅写 Env:<UPPER>，不凭空新增裸键。
func TestUpdateEnvSyncsExistingBareKeyShadow(t *testing.T) {
	ctx := context.Background()
	store := &memConfigStore{
		data: map[string]any{
			"EMBY_REFRESH_DEBOUNCE_SEC": 45,
			"TMDB_LOCALE":               "en-US",
		},
	}
	mgr := config.NewManager(&config.BootstrapConfig{ProjectName: "MoviePilot"}, store)

	if _, blocked, _, err := mgr.UpdateEnv(ctx, map[string]any{
		"EMBY_REFRESH_DEBOUNCE_SEC": "",
		"TMDB_LOCALE":               "zh-TW",
		"GITHUB_PROXY":              "https://mirror.example.com",
	}); err != nil || len(blocked) > 0 {
		t.Fatalf("UpdateEnv failed: blocked=%v err=%v", blocked, err)
	}

	if got, ok, _ := store.GetConfig(ctx, "Env:EMBY_REFRESH_DEBOUNCE_SEC"); !ok || got != "" {
		t.Fatalf("Env:EMBY_REFRESH_DEBOUNCE_SEC 应为空串，实际=%v ok=%v", got, ok)
	}
	if got, ok, _ := store.GetConfig(ctx, "EMBY_REFRESH_DEBOUNCE_SEC"); !ok || got != "" {
		t.Fatalf("历史裸键 EMBY_REFRESH_DEBOUNCE_SEC 应同步清空为 \"\" 消除阴影，实际=%v ok=%v", got, ok)
	}
	if got, ok, _ := store.GetConfig(ctx, "TMDB_LOCALE"); !ok || got != "zh-TW" {
		t.Fatalf("历史裸键 TMDB_LOCALE 应同步更新为 zh-TW，实际=%v ok=%v", got, ok)
	}
	if _, bareExists, _ := store.GetConfig(ctx, "GITHUB_PROXY"); bareExists {
		t.Fatalf("原本不存在的裸键 GITHUB_PROXY 不应被凭空创建")
	}
	if got, ok, _ := store.GetConfig(ctx, "Env:GITHUB_PROXY"); !ok || got != "https://mirror.example.com" {
		t.Fatalf("Env:GITHUB_PROXY 应写入新值，实际=%v ok=%v", got, ok)
	}
}
