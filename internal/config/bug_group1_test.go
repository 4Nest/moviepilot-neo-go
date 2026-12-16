package config_test

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

// BUG-079: 清空 API_TOKEN（空串/空白/nil）必须立即清空运行期 Bootstrap.APIToken 并在投影中生效。
func TestBug079_ClearAPITokenImmediatelyRevokesRuntimeToken(t *testing.T) {
	tmpDir := t.TempDir()
	boot, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	boot.SetAPIToken("initial_secret_api_token_123")
	store := &memConfigStore{data: map[string]any{}}
	mgr := config.NewManager(boot, store)
	ctx := context.Background()

	// 1. 清空为空白字符串
	if _, blocked, _, err := mgr.UpdateEnv(ctx, map[string]any{"API_TOKEN": "   "}); err != nil || len(blocked) > 0 {
		t.Fatalf("清空 API_TOKEN 失败: blocked=%v err=%v", blocked, err)
	}
	if got := boot.GetAPIToken(); got != "" {
		t.Fatalf("清空 API_TOKEN 后运行期 token 必须为空，实际=%q", got)
	}
	proj, err := mgr.EnvProjection(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if proj["API_TOKEN"] != "" {
		t.Fatalf("EnvProjection 应回显清空后的空 API_TOKEN，实际=%v", proj["API_TOKEN"])
	}

	// 2. 先恢复再传 nil 清空
	_, _, _, _ = mgr.UpdateEnv(ctx, map[string]any{"API_TOKEN": "token_second_456"})
	if boot.GetAPIToken() != "token_second_456" {
		t.Fatalf("恢复 API_TOKEN 失败: got=%q", boot.GetAPIToken())
	}
	if _, _, _, err := mgr.UpdateEnv(ctx, map[string]any{"API_TOKEN": nil}); err != nil {
		t.Fatalf("传 nil 清空 API_TOKEN 失败: %v", err)
	}
	if got := boot.GetAPIToken(); got != "" {
		t.Fatalf("传 nil 清空 API_TOKEN 后运行期 token 必须为空，实际=%q", got)
	}
}

// BUG-119: PreserveMaskedSecrets 对象数组插入新对象时，按 id/name 匹配失败严禁按下标回退继承旧项密钥。
func TestBug119_PreserveMaskedSecretsDoesNotCopyOldSecretToNewArrayItem(t *testing.T) {
	existing := []any{
		map[string]any{
			"name": "Existing-One",
			"config": map[string]any{
				"token": "BT4A_SECRET_ONE",
			},
		},
		map[string]any{
			"name": "Existing-Two",
			"config": map[string]any{
				"token": "BT4A_SECRET_TWO",
			},
		},
	}

	// 在首位插入新渠道，其 token 传掩码 "******"
	incoming := []any{
		map[string]any{
			"name": "BT4A-New",
			"config": map[string]any{
				"token": "******",
			},
		},
		map[string]any{
			"name": "Existing-One",
			"config": map[string]any{
				"token": "******",
			},
		},
	}

	merged := config.PreserveMaskedSecrets(existing, incoming).([]any)
	newItemTok := merged[0].(map[string]any)["config"].(map[string]any)["token"]
	if newItemTok == "BT4A_SECRET_ONE" || newItemTok == "BT4A_SECRET_TWO" {
		t.Fatalf("新对象绝不能按数组下标回退继承已有渠道密钥: got=%v", newItemTok)
	}
	existingOneTok := merged[1].(map[string]any)["config"].(map[string]any)["token"]
	if existingOneTok != "BT4A_SECRET_ONE" {
		t.Fatalf("已有同名对象仍应正常保留原密钥: got=%v", existingOneTok)
	}
}
