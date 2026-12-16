package config_test

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

// TestBug264_EnsureStructuredItemIDsAndRenamePreservesSecret 回归验证 BUG-264 与 BUG-119 协同契约：
// 1. 存量无 id 结构化配置项自动补齐不可变稳定 id；
// 2. 带 id 改名后 PreserveMaskedSecrets 优先按 id 精确还原真实凭据；
// 3. 丢失 id 改名或新增项传掩码时严禁按下标回退继承旧项凭据（保住 BUG-119），且 HasUnresolvedMaskedSecrets 精准检出。
func TestBug264_EnsureStructuredItemIDsAndRenamePreservesSecret(t *testing.T) {
	orig := []any{
		map[string]any{
			"name": "qB-Main",
			"type": "qbittorrent",
			"config": map[string]any{
				"host":   "http://127.0.0.1:8080",
				"apikey": "real-24-byte-apikey-9999",
			},
		},
	}

	withIDsAny, changed := config.EnsureStructuredItemIDs("Downloaders", orig)
	if !changed {
		t.Fatal("存量无 id 的 Downloaders 项应被自动补齐稳定 id")
	}
	withIDs := withIDsAny.([]any)
	item0 := withIDs[0].(map[string]any)
	stableID, _ := item0["id"].(string)
	if stableID == "" {
		t.Fatal("补齐后的 Downloaders[0] 必须携带非空 id")
	}

	// 再次调用应幂等且保持原 id 不变
	againAny, changed2 := config.EnsureStructuredItemIDs("Downloaders", withIDs)
	if changed2 {
		t.Fatal("已存在 id 的结构化项再次调用 EnsureStructuredItemIDs 不应产生变更")
	}
	if againAny.([]any)[0].(map[string]any)["id"] != stableID {
		t.Fatalf("稳定 id 发生变化: want=%s got=%v", stableID, againAny.([]any)[0].(map[string]any)["id"])
	}

	// 场景 1：默认脱敏后原地改名并保留 id，PreserveMaskedSecrets 应按 id 还原 24 字节真实密钥
	masked := config.MaskStructuredValue("Downloaders", withIDs).([]any)
	maskedItem := masked[0].(map[string]any)
	maskedCfg := maskedItem["config"].(map[string]any)
	renamedWithID := []any{
		map[string]any{
			"id":   maskedItem["id"],
			"name": "qB-Renamed",
			"type": "qbittorrent",
			"config": map[string]any{
				"host":   "http://127.0.0.1:8080",
				"apikey": maskedCfg["apikey"],
			},
		},
	}
	mergedOK := config.PreserveMaskedSecrets(withIDs, renamedWithID).([]any)
	gotKey := mergedOK[0].(map[string]any)["config"].(map[string]any)["apikey"]
	if gotKey != "real-24-byte-apikey-9999" {
		t.Fatalf("带稳定 id 改名后真实 apikey 应被保留，实际=%v", gotKey)
	}
	if config.HasUnresolvedMaskedSecrets(mergedOK) {
		t.Fatalf("已成功还原凭据的配置不应被误判为含未解析掩码: %+v", mergedOK)
	}

	// 场景 2：去掉 id 改名并传入掩码，严禁按下标继承旧凭据，且 HasUnresolvedMaskedSecrets 必须返回 true
	renamedNoID := []any{
		map[string]any{
			"name": "qB-Renamed-NoID",
			"type": "qbittorrent",
			"config": map[string]any{
				"host":   "http://127.0.0.1:8080",
				"apikey": maskedCfg["apikey"],
			},
		},
	}
	mergedNoID := config.PreserveMaskedSecrets(withIDs, renamedNoID).([]any)
	if mergedNoID[0].(map[string]any)["config"].(map[string]any)["apikey"] == "real-24-byte-apikey-9999" {
		t.Fatal("无 id 改名绝不能按下标回退继承旧项密钥（BUG-119 红线）")
	}
	if !config.HasUnresolvedMaskedSecrets(mergedNoID) {
		t.Fatalf("未匹配的掩码 apikey 必须被 HasUnresolvedMaskedSecrets 检出: %+v", mergedNoID)
	}

	// 场景 3：非敏感顶层字符串不应被 HasUnresolvedMaskedSecretsForKey 误拦截，敏感顶层字符串必须拦截
	if config.HasUnresolvedMaskedSecretsForKey("MOVIE_RENAME_FORMAT", "******") {
		t.Fatal("非敏感字符串配置键不应被 HasUnresolvedMaskedSecretsForKey 误判")
	}
	if !config.HasUnresolvedMaskedSecretsForKey("TMDB_API_KEY", "ab******yz") {
		t.Fatal("敏感顶层配置键残留掩码占位符必须被检出")
	}
}
