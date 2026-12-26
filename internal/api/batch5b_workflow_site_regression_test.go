package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// TestBatch5B_PreserveWorkflowActionsSecrets_NoIndexFallback 验证 H20-R19-03：
// preserveWorkflowActionsSecrets 仅按稳定 action.id 匹配保留原密钥，严禁按下标回退串用他节点密钥。
func TestBatch5B_PreserveWorkflowActionsSecrets_NoIndexFallback(t *testing.T) {
	existing := []any{
		map[string]any{
			"id":   "rss-1",
			"type": "FetchRssAction",
			"name": "主站RSS",
			"data": map[string]any{
				"url":   "https://rss.example.com/feed?passkey=secret-alpha-111",
				"token": "tok-alpha-111",
			},
		},
		map[string]any{
			"id":   "rss-2",
			"type": "FetchRssAction",
			"name": "辅站RSS",
			"data": map[string]any{
				"url":   "https://rss2.example.org/feed?passkey=secret-beta-222",
				"token": "tok-beta-222",
			},
		},
	}

	// 新复制节点（新 ID）被前移到下标 0，原 rss-1 移至下标 1；
	// 严禁新节点通过下标 0 串用 rss-1 的密钥，而 rss-1 仍应按 id 正确还原自身密钥。
	incoming := []any{
		map[string]any{
			"id":   "rss-dup-new",
			"type": "FetchRssAction",
			"name": "主站RSS (副本)",
			"data": map[string]any{
				"url":   "https://rss.example.com/feed?passkey=******",
				"token": "******",
			},
		},
		map[string]any{
			"id":   "rss-1",
			"type": "FetchRssAction",
			"name": "主站RSS",
			"data": map[string]any{
				"url":   "https://rss.example.com/feed?passkey=******",
				"token": "******",
			},
		},
		map[string]any{
			"type": "FetchRssAction",
			"name": "无ID节点",
			"data": map[string]any{
				"token": "******",
			},
		},
	}

	merged := preserveWorkflowActionsSecrets(existing, incoming)
	if len(merged) != 3 {
		t.Fatalf("expected 3 actions, got %d", len(merged))
	}

	dupData := merged[0].(map[string]any)["data"].(map[string]any)
	if dupData["url"] == "https://rss.example.com/feed?passkey=secret-alpha-111" {
		t.Fatalf("new action ID must not inherit existing[0] secret via index fallback")
	}
	if dupData["token"] == "tok-alpha-111" {
		t.Fatalf("new action ID must not inherit existing[0] token via index fallback")
	}

	orig1Data := merged[1].(map[string]any)["data"].(map[string]any)
	if orig1Data["url"] != "https://rss.example.com/feed?passkey=secret-alpha-111" {
		t.Fatalf("existing action rss-1 should preserve its own passkey, got %v", orig1Data["url"])
	}
	if orig1Data["token"] != "tok-alpha-111" {
		t.Fatalf("existing action rss-1 should preserve its own token, got %v", orig1Data["token"])
	}

	noIDData := merged[2].(map[string]any)["data"].(map[string]any)
	if noIDData["token"] == "tok-beta-222" || noIDData["token"] == "tok-alpha-111" {
		t.Fatalf("action without id must not inherit secret via index fallback, got %v", noIDData["token"])
	}
}

// TestBatch5B_WorkflowAPI_RejectsLiteralMasksOnCreateAndUpdate 验证 H20-R19-02 与 H20-R19-03 后端纵深防御：
// 1. 创建/导入工作流含字面 ****** 凭据返回 422 拒绝落库；
// 2. 更新工作流时，原 ID 节点可安全还原数据库真实凭据，但新 ID 节点携带 ****** 返回 422 拒绝落库；
// 3. 复制节点清空凭据字段（空串）后保存成功，且原节点凭据保持完好。
func TestBatch5B_WorkflowAPI_RejectsLiteralMasksOnCreateAndUpdate(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()

	authHeader := map[string]string{"Authorization": "Bearer " + env.adminJWT}

	// 1. 创建工作流直接提交字面掩码 passkey=****** -> 422 拒绝
	resp, body := env.doJSON(t, http.MethodPost, "/api/v1/workflow", authHeader, map[string]any{
		"name":         "导入脱敏工作流",
		"trigger_type": "manual",
		"actions": []any{
			map[string]any{
				"id":   "rss-import",
				"type": "FetchRssAction",
				"name": "私密RSS",
				"data": map[string]any{
					"url": "https://rss.example.com/feed?passkey=******",
				},
			},
		},
		"flows": []any{},
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when creating workflow with masked passkey, got %d: %s", resp.StatusCode, string(body))
	}

	// 2. 合法明文创建工作流
	resp, body = env.doJSON(t, http.MethodPost, "/api/v1/workflow", authHeader, map[string]any{
		"name":         "含密钥工作流",
		"trigger_type": "manual",
		"actions": []any{
			map[string]any{
				"id":   "rss-orig",
				"type": "FetchRssAction",
				"name": "私密RSS",
				"data": map[string]any{
					"url":   "https://rss.example.com/feed?passkey=real-secret-999",
					"token": "real-token-999",
				},
			},
		},
		"flows": []any{},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create workflow failed: %d %s", resp.StatusCode, string(body))
	}
	var created struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Data.ID <= 0 {
		t.Fatalf("decode created workflow failed: %v body=%s", err, string(body))
	}
	wfPath := fmt.Sprintf("/api/v1/workflow/%d", created.Data.ID)

	// 3. 更新工作流时，把带字面 ****** 的新 ID 副本节点放在下标 0 -> 422 拒绝（既不串用密钥，也不落库字面掩码）
	resp, body = env.doJSON(t, http.MethodPut, wfPath, authHeader, map[string]any{
		"name":         "含密钥工作流",
		"trigger_type": "manual",
		"actions": []any{
			map[string]any{
				"id":   "rss-dup-front",
				"type": "FetchRssAction",
				"name": "私密RSS (副本)",
				"data": map[string]any{
					"url":   "https://rss.example.com/feed?passkey=******",
					"token": "******",
				},
			},
			map[string]any{
				"id":   "rss-orig",
				"type": "FetchRssAction",
				"name": "私密RSS",
				"data": map[string]any{
					"url":   "https://rss.example.com/feed?passkey=******",
					"token": "******",
				},
			},
		},
		"flows": []any{},
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when updating workflow with unmatched masked action, got %d: %s", resp.StatusCode, string(body))
	}

	// 4. 前端清空副本节点脱敏凭据后保存，应成功保留原节点真实凭据且副本凭据为空串
	resp, body = env.doJSON(t, http.MethodPut, wfPath, authHeader, map[string]any{
		"name":         "含密钥工作流",
		"trigger_type": "manual",
		"actions": []any{
			map[string]any{
				"id":   "rss-dup-clean",
				"type": "FetchRssAction",
				"name": "私密RSS (副本)",
				"data": map[string]any{
					"url":   "",
					"token": "",
				},
			},
			map[string]any{
				"id":   "rss-orig",
				"type": "FetchRssAction",
				"name": "私密RSS",
				"data": map[string]any{
					"url":   "https://rss.example.com/feed?passkey=******",
					"token": "******",
				},
			},
		},
		"flows": []any{},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when saving cleared duplicate node, got %d: %s", resp.StatusCode, string(body))
	}

	stored, err := env.db.GetWorkflowByID(context.Background(), created.Data.ID)
	if err != nil || stored == nil {
		t.Fatalf("load stored workflow failed: err=%v", err)
	}
	if len(stored.Actions) != 2 {
		t.Fatalf("expected 2 stored actions, got %d", len(stored.Actions))
	}
	dupStored := stored.Actions[0].(map[string]any)["data"].(map[string]any)
	origStored := stored.Actions[1].(map[string]any)["data"].(map[string]any)
	if dupStored["url"] != "" || dupStored["token"] != "" {
		t.Fatalf("duplicate node should store empty credentials, got %#v", dupStored)
	}
	if origStored["url"] != "https://rss.example.com/feed?passkey=real-secret-999" || origStored["token"] != "real-token-999" {
		t.Fatalf("original node should preserve real secrets, got %#v", origStored)
	}
}

// TestBatch5B_UpdateSiteURLResyncsAutoDomainPreservesCustomDomain 验证 H20-R19-07 后端兼容逻辑：
// 站点修改 URL 且携带陈旧未改 domain（且原 domain 派生自原 URL）时自动重算 domain；
// 若原站点使用了自定义 domain，则保留自定义 domain 不误覆盖。
func TestBatch5B_UpdateSiteURLResyncsAutoDomainPreservesCustomDomain(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()

	authHeader := map[string]string{"Authorization": "Bearer " + env.adminJWT}

	// 1. 创建自动派生 domain 的站点
	resp, body := env.doJSON(t, http.MethodPost, "/api/v1/site/", authHeader, map[string]any{
		"name":      "AutoDomainSite",
		"url":       "https://old-domain.example.com",
		"pri":       1,
		"is_active": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create site failed: %d %s", resp.StatusCode, string(body))
	}
	var createRes struct {
		Data struct {
			ID     int64  `json:"id"`
			Domain string `json:"domain"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &createRes); err != nil || createRes.Data.ID <= 0 {
		t.Fatalf("decode create site response failed: %v body=%s", err, string(body))
	}
	if createRes.Data.Domain != "old-domain.example.com" {
		t.Fatalf("unexpected initial domain: %q", createRes.Data.Domain)
	}

	// 2. 更新 URL 为新域名，同时像旧客户端一样携带未改动的陈旧 domain -> 应自动重算为 new-domain.example.net
	resp, body = env.doJSON(t, http.MethodPut, "/api/v1/site/", authHeader, map[string]any{
		"id":        createRes.Data.ID,
		"name":      "AutoDomainSite",
		"url":       "https://new-domain.example.net",
		"domain":    "old-domain.example.com",
		"pri":       1,
		"is_active": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update site failed: %d %s", resp.StatusCode, string(body))
	}
	updated, err := env.db.GetSiteByID(context.Background(), createRes.Data.ID)
	if err != nil || updated == nil {
		t.Fatalf("get updated site failed: %v", err)
	}
	if updated.Domain != "new-domain.example.net" {
		t.Fatalf("expected domain recalculated to new-domain.example.net, got %q", updated.Domain)
	}

	// 3. 创建带自定义 domain（与 URL 主机名不同）的站点，修改 URL 时应保留自定义 domain
	resp, body = env.doJSON(t, http.MethodPost, "/api/v1/site/", authHeader, map[string]any{
		"name":      "CustomDomainSite",
		"url":       "https://mirror-a.example.org",
		"domain":    "custom-canonical.example.org",
		"pri":       2,
		"is_active": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create custom domain site failed: %d %s", resp.StatusCode, string(body))
	}
	var customCreateRes struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &customCreateRes); err != nil || customCreateRes.Data.ID <= 0 {
		t.Fatalf("decode custom site response failed: %v body=%s", err, string(body))
	}

	resp, body = env.doJSON(t, http.MethodPut, "/api/v1/site/", authHeader, map[string]any{
		"id":        customCreateRes.Data.ID,
		"name":      "CustomDomainSite",
		"url":       "https://mirror-b.example.org",
		"domain":    "custom-canonical.example.org",
		"pri":       2,
		"is_active": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update custom domain site failed: %d %s", resp.StatusCode, string(body))
	}
	updatedCustom, err := env.db.GetSiteByID(context.Background(), customCreateRes.Data.ID)
	if err != nil || updatedCustom == nil {
		t.Fatalf("get updated custom site failed: %v", err)
	}
	if updatedCustom.Domain != "custom-canonical.example.org" {
		t.Fatalf("expected custom domain preserved, got %q", updatedCustom.Domain)
	}
}
