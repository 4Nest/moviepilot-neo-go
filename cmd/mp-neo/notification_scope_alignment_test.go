package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

// TestLoadGlobalNotificationScopesLegacyEnabledTrueAndScopeAliases 验证：
// 1. 全部后端别名（含 emby/jellyfin/plex、u139/cloud139、alert/告警）准确归一化生效；
// 2. 旧格式 {type, enabled: true} 无 action/scope 时：
//    - 默认公开的常规用户业务类（资源下载/整理入库/订阅）正确恢复为 all（可覆盖前序 off/admin）；
//    - 默认仅管理员类（站点/115风控/媒体服务器/系统）与插件类严守 Fail-Closed admin 基线（不静默升级为 all，且可从前序 off 恢复为 admin）；
// 3. 显式指定 action 或 scope（如 scope="all" / action="off"）优先按显式配置生效。
func TestLoadGlobalNotificationScopesLegacyEnabledTrueAndScopeAliases(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "notif_scope_compat.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer database.Close()

	// 场景 1：旧格式 {type, enabled: true} 紧跟在 off 之后，检验业务类恢复 all 与系统/运维类严守 admin 基线
	if err := database.SetConfig(ctx, "NotificationSwitchs", []map[string]any{
		{"type": "资源下载", "enabled": false},
		{"type": "资源下载", "enabled": true},
		{"mtype": "整理入库", "action": "admin"},
		{"type": "整理入库", "enabled": true},
		{"type": "订阅", "enabled": false},
		{"type": "订阅", "enabled": true},
		{"type": "站点", "enabled": false},
		{"type": "站点", "enabled": true},
		{"type": "115风控", "enabled": true},
		{"type": "媒体服务器", "enabled": false},
		{"type": "媒体服务器", "enabled": true},
		{"type": "系统", "enabled": false},
		{"type": "系统", "enabled": true},
		{"type": "插件", "enabled": true},
		{"type": "Agent", "enabled": true},
		{"type": "Manual", "enabled": true},
	}); err != nil {
		t.Fatalf("seed NotificationSwitchs: %v", err)
	}

	scopes := loadGlobalNotificationScopes(ctx, database)
	for _, cat := range []string{"资源下载", "整理入库", "订阅"} {
		if scopes[cat] != notify.NotificationScopeAll {
			t.Fatalf("常规用户业务类 %q 旧格式 enabled:true 应恢复 all，实际=%q", cat, scopes[cat])
		}
	}
	for _, cat := range []string{"站点", "115风控", "媒体服务器", "系统", "插件", "智能体", "手动处理"} {
		if scopes[cat] != notify.NotificationScopeAdmin {
			t.Fatalf("运维/系统/插件类 %q 仅有旧格式 enabled:true 时应严守 Fail-Closed admin 基线，实际=%q", cat, scopes[cat])
		}
	}

	// 场景 2：显式 action/scope 字段与各类别名（emby/u139/alert/Plugin/Agent/Manual/Other）均按显式配置生效
	if err := database.SetConfig(ctx, "NotificationSwitchs", []map[string]any{
		{"type": "emby", "enabled": false},
		{"mtype": "u139", "scope": "all"},
		{"type": "alert", "enabled": false},
		{"type": "站点", "enabled": true, "scope": "all"},
		{"mtype": "Plugin", "action": "all"},
		{"mtype": "Agent", "action": "off"},
		{"mtype": "Manual", "scope": "all"},
	}); err != nil {
		t.Fatalf("seed alias NotificationSwitchs: %v", err)
	}

	aliasScopes := loadGlobalNotificationScopes(ctx, database)
	if aliasScopes["媒体服务器"] != notify.NotificationScopeOff {
		t.Fatalf("emby enabled:false 应映射为 媒体服务器=off，实际=%q", aliasScopes["媒体服务器"])
	}
	if aliasScopes["115风控"] != notify.NotificationScopeAll {
		t.Fatalf("u139 scope:all 应映射为 115风控=all，实际=%q", aliasScopes["115风控"])
	}
	if aliasScopes["系统"] != notify.NotificationScopeOff {
		t.Fatalf("alert enabled:false 应映射为 系统=off，实际=%q", aliasScopes["系统"])
	}
	if aliasScopes["站点"] != notify.NotificationScopeAll {
		t.Fatalf("站点同时带 enabled:true 与显式 scope:all 时应尊重显式 scope=all，实际=%q", aliasScopes["站点"])
	}
	if aliasScopes["插件"] != notify.NotificationScopeAll {
		t.Fatalf("Plugin action:all 应映射为 插件=all，实际=%q", aliasScopes["插件"])
	}
	if aliasScopes["智能体"] != notify.NotificationScopeOff {
		t.Fatalf("Agent action:off 应映射为 智能体=off，实际=%q", aliasScopes["智能体"])
	}
	if aliasScopes["手动处理"] != notify.NotificationScopeAll {
		t.Fatalf("Manual scope:all 应映射为 手动处理=all，实际=%q", aliasScopes["手动处理"])
	}
}

// TestBackendAndFrontendNotificationCategoryAliasesSynced 直接解析前端 settingsTypes.ts 的
// normalizeNotificationMType 与后端 notify.NormalizeNotificationCategory 的全部 case 别名，
// 强制保证前后端通知分类归一化表 100% 对称，杜绝 UI 与后端作用域错位。
func TestBackendAndFrontendNotificationCategoryAliasesSynced(t *testing.T) {
	tsPath := filepath.Join("..", "..", "web", "src", "features", "settings", "settingsTypes.ts")
	tsBytes, err := os.ReadFile(tsPath)
	if err != nil {
		t.Fatalf("读取前端 settingsTypes.ts 失败: %v", err)
	}
	goPath := filepath.Join("..", "..", "internal", "notify", "queue.go")
	goBytes, err := os.ReadFile(goPath)
	if err != nil {
		t.Fatalf("读取后端 internal/notify/queue.go 失败: %v", err)
	}

	feAliases := extractTSNormalizeAliases(t, string(tsBytes))
	beAliases := extractGoNormalizeAliases(t, string(goBytes))

	if len(feAliases) == 0 || len(beAliases) == 0 {
		t.Fatalf("解析前后端别名表为空: fe=%d be=%d", len(feAliases), len(beAliases))
	}

	for alias, beTarget := range beAliases {
		feTarget, ok := feAliases[alias]
		if !ok {
			t.Errorf("后端别名 %q (-> %q) 在前端 normalizeNotificationMType 中缺失", alias, beTarget)
			continue
		}
		if feTarget != beTarget {
			t.Errorf("别名 %q 前后端映射不一致: 后端=%q 前端=%q", alias, beTarget, feTarget)
		}
		if got := notify.NormalizeNotificationCategory(alias); got != beTarget {
			t.Errorf("后端 NormalizeNotificationCategory(%q) = %q, want %q", alias, got, beTarget)
		}
	}
	for alias, feTarget := range feAliases {
		if _, ok := beAliases[alias]; !ok {
			t.Errorf("前端别名 %q (-> %q) 在后端 NormalizeNotificationCategory 中缺失", alias, feTarget)
		}
	}
}

func extractTSNormalizeAliases(t *testing.T, src string) map[string]string {
	t.Helper()
	start := strings.Index(src, "export function normalizeNotificationMType(")
	if start < 0 {
		t.Fatalf("未在 settingsTypes.ts 中找到 normalizeNotificationMType")
	}
	end := strings.Index(src[start:], "\n}")
	if end < 0 {
		t.Fatalf("未找到 normalizeNotificationMType 结束边界")
	}
	body := src[start : start+end]

	caseRe := regexp.MustCompile(`case '([^']+)':`)
	retRe := regexp.MustCompile(`return '([^']+)'`)

	out := make(map[string]string)
	var pending []string
	for _, line := range strings.Split(body, "\n") {
		if m := caseRe.FindStringSubmatch(line); len(m) == 2 {
			pending = append(pending, strings.ToLower(strings.TrimSpace(m[1])))
			continue
		}
		if m := retRe.FindStringSubmatch(line); len(m) == 2 && len(pending) > 0 {
			target := m[1]
			for _, alias := range pending {
				out[alias] = target
			}
			pending = nil
		}
	}
	return out
}

func extractGoNormalizeAliases(t *testing.T, src string) map[string]string {
	t.Helper()
	start := strings.Index(src, "func NormalizeNotificationCategory(")
	if start < 0 {
		t.Fatalf("未在 queue.go 中找到 NormalizeNotificationCategory")
	}
	end := strings.Index(src[start:], "\n}")
	if end < 0 {
		t.Fatalf("未找到 NormalizeNotificationCategory 结束边界")
	}
	body := src[start : start+end]

	quotedRe := regexp.MustCompile(`"([^"]+)"`)
	out := make(map[string]string)
	var pending []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "case ") {
			for _, m := range quotedRe.FindAllStringSubmatch(trimmed, -1) {
				if len(m) == 2 {
					pending = append(pending, strings.ToLower(strings.TrimSpace(m[1])))
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "return ") && len(pending) > 0 {
			m := quotedRe.FindStringSubmatch(trimmed)
			if len(m) == 2 {
				target := m[1]
				for _, alias := range pending {
					out[alias] = target
				}
				pending = nil
			}
		}
	}
	return out
}
