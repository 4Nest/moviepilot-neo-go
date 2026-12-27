package pluginsdk

import (
	"strings"
	"testing"
)

func TestIssue387Phase4_ManifestCommandsValidation(t *testing.T) {
	validYAML := `
api_version: 1
runtime: binary
id: SubAssistDemo
name: 订阅助手示例
version: 1.0.0
binary: subassist
events:
  - plugin.action
commands:
  - cmd: Subscribe_Toggle
    title: 切换暂停
    desc: 暂停或恢复指定订阅
    category: subscribe
    data:
      mode: toggle
  - cmd: /sa:diag-check
    action: diag_check
    desc: 运行诊断检查
`
	m, err := ParseManifest([]byte(validYAML))
	if err != nil {
		t.Fatalf("合法命令清单解析失败: %v", err)
	}
	if len(m.Commands) != 2 {
		t.Fatalf("期望 2 条命令，实际 %d", len(m.Commands))
	}
	if m.Commands[0].Cmd != "/subscribe_toggle" || m.Commands[0].Action != "subscribe_toggle" {
		t.Fatalf("命令规范化不符合预期: %+v", m.Commands[0])
	}
	if m.Commands[1].Cmd != "/sa:diag-check" || m.Commands[1].Action != "diag_check" {
		t.Fatalf("第二条命令解析不符合预期: %+v", m.Commands[1])
	}

	// 拒绝覆盖核心内置保留命令
	for _, reserved := range []string{"/start", "/help", "/subscribe", "/search", "/transfer", "/version"} {
		badYAML := strings.Replace(validYAML, "Subscribe_Toggle", reserved, 1)
		if _, err := ParseManifest([]byte(badYAML)); err == nil {
			t.Fatalf("期望拒绝覆盖内置保留命令 %s，但解析成功", reserved)
		}
	}

	// 拒绝非法命令字符（含空格、注入字符等）
	for _, bad := range []string{"/bad cmd", "/bad$cmd", "/bad;rm", "/../etc"} {
		badYAML := strings.Replace(validYAML, "Subscribe_Toggle", bad, 1)
		if _, err := ParseManifest([]byte(badYAML)); err == nil {
			t.Fatalf("期望拒绝非法命令 %q，但解析成功", bad)
		}
	}

	// 拒绝同插件重复命令碰撞
	dupYAML := `
api_version: 1
runtime: binary
id: DupCmdPlug
name: Dup
version: 1.0.0
binary: dup
commands:
  - cmd: /sa_ping
  - cmd: sa_ping
`
	if _, err := ParseManifest([]byte(dupYAML)); err == nil {
		t.Fatal("期望拒绝同插件重名命令，但解析成功")
	}
}

func TestIssue387Phase4_ManifestNoticeTypesValidation(t *testing.T) {
	validYAML := `
api_version: 1
runtime: binary
id: SubAssistDemo
name: 订阅助手示例
version: 1.0.0
binary: subassist
notice_types:
  - type: subscribe_pending
    name: 订阅待定观察
    description: 订阅完成被否决进入待定状态时通知
    variables:
      - name: title_year
        description: 影片标题
        example: 示例剧集 (2025)
      - name: reason
        description: 待定原因
        example: 站点存在更新集数
    sample:
      content:
        title: 示例剧集 (2025) 进入待定观察
        fields:
          - label: 原因
            value: 站点存在更新集数
            short: true
        links:
          - label: 查看详情
            url: https://example.com/sub/1
        footer: 订阅助手示例
        image_policy: auto
`
	m, err := ParseManifest([]byte(validYAML))
	if err != nil {
		t.Fatalf("合法 notice_types 清单解析失败: %v", err)
	}
	if len(m.NoticeTypes) != 1 || m.NoticeTypes[0].Type != "subscribe_pending" {
		t.Fatalf("notice_types 解析异常: %+v", m.NoticeTypes)
	}

	// 拒绝覆盖内置系统通知类型
	for _, builtin := range []string{"downloadAdded", "organizeSuccess", "subscribeAdded", "subscribeComplete"} {
		bad := strings.Replace(validYAML, "subscribe_pending", builtin, 1)
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Fatalf("期望拒绝覆盖内置通知类型 %s", builtin)
		}
	}

	// 拒绝不安全外链协议
	for _, badURL := range []string{"javascript:alert(1)", "data:text/html,xss", "file:///etc/passwd"} {
		bad := strings.Replace(validYAML, "https://example.com/sub/1", badURL, 1)
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Fatalf("期望拒绝示例中的危险链接协议 %q", badURL)
		}
	}

	// 拒绝下划线开头的非法变量名
	badVar := strings.Replace(validYAML, "name: reason", "name: __proto__", 1)
	if _, err := ParseManifest([]byte(badVar)); err == nil {
		t.Fatal("期望拒绝 __proto__ 变量名")
	}
}

func TestIssue387Phase4_EventsAndStructuredPlainText(t *testing.T) {
	if !IsKnownPluginEvent(EventPluginAction) {
		t.Fatal("plugin.action 必须纳入 IsKnownPluginEvent")
	}
	found := false
	for _, ev := range KnownPluginEvents() {
		if ev == EventPluginAction {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("KnownPluginEvents 必须包含 plugin.action")
	}

	full := FormatPluginNoticeType("SubAssist", "pending")
	if full != "plugin:SubAssist:pending" {
		t.Fatalf("FormatPluginNoticeType 结果异常: %s", full)
	}
	pid, st, ok := ParsePluginNoticeType(full)
	if !ok || pid != "SubAssist" || st != "pending" {
		t.Fatalf("ParsePluginNoticeType 解析异常: pid=%q st=%q ok=%v", pid, st, ok)
	}

	c := &NotificationContent{
		Title:    "诊断报告",
		Subtitle: "已完成第 1 轮检查",
		Fields: []NotificationField{
			{Label: "状态", Value: "待定", Short: true},
		},
		Blocks: []NotificationBlock{
			{Title: "诊断明细", Lines: []string{"line1", "line2", "line3"}, MaxLines: 2, Collapsed: true},
		},
		Links: []NotificationLink{
			{Label: "安全链接", URL: "https://example.com/ok"},
			{Label: "危险链接", URL: "javascript:alert(1)"},
		},
		Footer: "SubAssist",
	}
	plain := c.PlainText()
	if !strings.Contains(plain, "状态：待定") || !strings.Contains(plain, "line1\nline2\n…") {
		t.Fatalf("PlainText 未正确渲染字段与截断行: %s", plain)
	}
	if !strings.Contains(plain, "https://example.com/ok") {
		t.Fatalf("PlainText 丢失安全链接: %s", plain)
	}
	if strings.Contains(plain, "javascript:") {
		t.Fatalf("PlainText 未过滤危险协议链接: %s", plain)
	}
}
