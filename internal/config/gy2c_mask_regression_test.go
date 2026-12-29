package config_test

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

// TestGY2C_GY43_ExactMaskPlaceholderMatching 验证 IsMaskedPlaceholder / PreserveMaskedSecrets /
// HasUnresolvedMaskedSecretsForKey / UpdateEnv 仅精确匹配本系统产出的脱敏占位符，
// 放行含连续星号的合法新密钥与代理密码，同时保留真实脱敏占位符的保护契约。
func TestGY2C_GY43_ExactMaskPlaceholderMatching(t *testing.T) {
	for _, mask := range []string{
		"******",
		"  ******  ",
		"ab******yz",
		config.MaskSecretValue("short"),
		config.MaskSecretValue("very_long_real_secret_token_12345"),
		"http://user:******@127.0.0.1:7890",
		"socks5://admin:******@proxy.example:1080",
		"https://pt.example.com/rss.php?passkey=******&cat=1",
	} {
		if !config.IsMaskedPlaceholder(mask) {
			t.Fatalf("IsMaskedPlaceholder(%q) = false, want true", mask)
		}
	}

	for _, plain := range []string{
		"",
		"   ",
		"gy_live******secret_token_999",
		"prefix******",
		"******suffix",
		"a******b",
		"ab******123",
		"http://user:my******realpwd@127.0.0.1:7890",
		"http://user:plainpwd@127.0.0.1:7890",
		"https://pt.example.com/rss.php?passkey=real******key&cat=1",
	} {
		if config.IsMaskedPlaceholder(plain) {
			t.Fatalf("IsMaskedPlaceholder(%q) = true, want false for valid star-containing credential", plain)
		}
	}

	// PreserveMaskedSecrets：真实含星号新凭据必须覆盖旧值，真实掩码仍还原旧值
	existing := map[string]any{
		"refresh_token": "gy_old_refresh_token_123456",
		"access_token":  "gy_old_access_token_654321",
		"PROXY_HOST":    "http://user:oldpass@127.0.0.1:7890",
	}
	incoming := map[string]any{
		"refresh_token": "gy_live******secret_token_999",
		"access_token":  config.MaskSecretValue("gy_old_access_token_654321"),
		"PROXY_HOST":    "http://user:new******pass@127.0.0.1:7890",
	}
	merged := config.PreserveMaskedSecrets(existing, incoming).(map[string]any)
	if merged["refresh_token"] != "gy_live******secret_token_999" {
		t.Fatalf("star-containing new refresh_token should overwrite old value, got %v", merged["refresh_token"])
	}
	if merged["access_token"] != "gy_old_access_token_654321" {
		t.Fatalf("masked access_token should preserve existing value, got %v", merged["access_token"])
	}
	if merged["PROXY_HOST"] != "http://user:new******pass@127.0.0.1:7890" {
		t.Fatalf("star-containing new proxy password should overwrite old value, got %v", merged["PROXY_HOST"])
	}
	if config.HasUnresolvedMaskedSecretsForKey("Storages", merged) {
		t.Fatalf("valid star-containing credentials must not trigger HasUnresolvedMaskedSecretsForKey: %+v", merged)
	}

	// 代理 URL 密码为精确 ****** 时仍保留旧值并被未解析检测捕获
	mergedProxyMask := config.PreserveMaskedSecrets(existing, map[string]any{
		"PROXY_HOST": "http://user:******@127.0.0.1:7890",
	}).(map[string]any)
	if mergedProxyMask["PROXY_HOST"] != "http://user:oldpass@127.0.0.1:7890" {
		t.Fatalf("masked proxy URL should preserve existing proxy password, got %v", mergedProxyMask["PROXY_HOST"])
	}
	if !config.HasUnresolvedMaskedSecretsForKey("PROXY_HOST", "http://user:******@127.0.0.1:7890") {
		t.Fatal("unresolved masked proxy URL should be detected")
	}

	// UpdateEnv：含星号合法新密钥必须成功写入，真实掩码占位符继续跳过
	boot, err := config.LoadBootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &memConfigStore{data: map[string]any{}}
	mgr := config.NewManager(boot, store)
	ctx := context.Background()

	starAPIKey := "tmdb_live******key_987654321"
	if _, _, _, err := mgr.UpdateEnv(ctx, map[string]any{"TMDB_API_KEY": starAPIKey}); err != nil {
		t.Fatal(err)
	}
	if got := mgr.GetString(ctx, "TMDB_API_KEY", ""); got != starAPIKey {
		t.Fatalf("UpdateEnv dropped valid star-containing TMDB_API_KEY: got %q want %q", got, starAPIKey)
	}
	if _, _, _, err := mgr.UpdateEnv(ctx, map[string]any{"TMDB_API_KEY": config.MaskSecretValue(starAPIKey)}); err != nil {
		t.Fatal(err)
	}
	if got := mgr.GetString(ctx, "TMDB_API_KEY", ""); got != starAPIKey {
		t.Fatalf("UpdateEnv overwrote TMDB_API_KEY with real mask: got %q want %q", got, starAPIKey)
	}
}
