package notify

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue387Phase4_StructuredContentSanitizeAndMultiChannelRender(t *testing.T) {
	raw := &domain.NotificationContent{
		Title:    "订阅诊断 <script>alert(1)</script>",
		Subtitle: "发现 *潜在* 增集信号",
		Fields: []domain.NotificationField{
			{Label: "片名", Value: "示例剧集 (2025)", Short: true},
			{Label: "季数", Value: "S01", Inline: true},
			{Label: "当前总集", Value: "12", Short: true},
			{Label: "证据总集", Value: "16", Short: true},
			{Label: "说明", Value: "命中站点标题 <b>E16</b> & 完结标签"},
		},
		Blocks: []domain.NotificationBlock{
			{
				Title:     "诊断明细",
				Lines:     []string{"信号1: M=12", "信号2: S=16", "信号3: L=12", "信号4: 被截断行"},
				Collapsed: true,
				MaxLines:  3,
			},
		},
		Links: []domain.NotificationLink{
			{Label: "安全详情", URL: "https://example.com/item/42"},
			{Label: "XSS拦截", URL: "javascript:alert(1)"},
			{Label: "本地文件拦截", URL: "file:///etc/passwd"},
			{Label: "Data协议拦截", URL: "data:text/html,<script>1</script>"},
		},
		Footer:      "来自示例插件",
		ImagePolicy: "omit",
	}

	rendered := RenderNotificationContent(raw)
	if rendered == nil {
		t.Fatal("RenderNotificationContent 返回 nil")
	}
	if !rendered.OmitImage {
		t.Fatal("image_policy=omit 应设置 OmitImage=true")
	}
	if len(rendered.Sanitized.Links) != 1 || rendered.Sanitized.Links[0].URL != "https://example.com/item/42" {
		t.Fatalf("链接白名单拦截不符合预期: %+v", rendered.Sanitized.Links)
	}

	// 1. Rich HTML 校验：无 <h1>/<blockquote>，严格转义 HTML，含双栏表与 <details> 折叠诊断块，仅保留安全链接
	if strings.Contains(rendered.RichHTML, "<script>") {
		t.Fatalf("RichHTML 未转义脚本标签: %s", rendered.RichHTML)
	}
	if strings.Contains(strings.ToLower(rendered.RichHTML), "<blockquote") || strings.Contains(strings.ToLower(rendered.RichHTML), "<h1") {
		t.Fatalf("RichHTML 违反 Neo 规范含 blockquote/h1: %s", rendered.RichHTML)
	}
	if !strings.Contains(rendered.RichHTML, "<table bordered striped compact>") {
		t.Fatalf("RichHTML 未渲染紧凑双栏表格: %s", rendered.RichHTML)
	}
	if !strings.Contains(rendered.RichHTML, "<details><summary>诊断明细</summary>") {
		t.Fatalf("RichHTML 未渲染折叠诊断块: %s", rendered.RichHTML)
	}
	if strings.Contains(rendered.RichHTML, "信号4") {
		t.Fatalf("RichHTML 未按 max_lines 截断超长诊断行: %s", rendered.RichHTML)
	}
	if strings.Contains(rendered.RichHTML, "javascript:") || strings.Contains(rendered.RichHTML, "file://") {
		t.Fatalf("RichHTML 泄露危险链接: %s", rendered.RichHTML)
	}
	if !strings.Contains(rendered.RichHTML, `href="https://example.com/item/42"`) {
		t.Fatalf("RichHTML 缺少安全链接: %s", rendered.RichHTML)
	}

	// 2. Markdown 校验：转义特殊字符、折叠块缩进引用、仅保留安全链接
	if !strings.Contains(rendered.Markdown, `\*潜在\*`) {
		t.Fatalf("Markdown 未转义控制字符: %s", rendered.Markdown)
	}
	if !strings.Contains(rendered.Markdown, "> 信号1: M=12") {
		t.Fatalf("Markdown 未渲染折叠块引用段落: %s", rendered.Markdown)
	}
	if !strings.Contains(rendered.Markdown, "[安全详情](https://example.com/item/42)") || strings.Contains(rendered.Markdown, "javascript:") {
		t.Fatalf("Markdown 链接渲染异常: %s", rendered.Markdown)
	}

	// 3. 纯文本回退校验：无损保留关键字段、块、安全链接、页脚
	for _, want := range []string{"片名：示例剧集 (2025)", "▸ 诊断明细", "信号1: M=12", "https://example.com/item/42", "来自示例插件"} {
		if !strings.Contains(rendered.PlainText, want) {
			t.Fatalf("PlainText 丢失关键内容 %q:\n%s", want, rendered.PlainText)
		}
	}
	if strings.Contains(rendered.PlainText, "javascript:") || strings.Contains(rendered.PlainText, "信号4") {
		t.Fatalf("PlainText 未过滤危险链接或未截断行:\n%s", rendered.PlainText)
	}

	// 4. 端到端 Webhook 渠道：同时输出纯文本 title/text 与结构化 content JSON，且遵循 image_policy=omit 抑图
	var (
		mu       sync.Mutex
		gotBody  map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		gotBody = m
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"wh-1"}`))
	}))
	defer srv.Close()

	webhookCli := NewAppPushClient(AppPushConfig{
		Name:                "test-webhook",
		Provider:            AppPushProviderWebhook,
		ServerURL:           srv.URL,
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if _, err := webhookCli.Send(context.Background(), domain.NotificationMessage{
		MType:      "插件",
		NoticeType: "plugin:SubAssist:pending",
		Image:      "https://example.com/poster.jpg",
		Content:    raw,
	}); err != nil {
		t.Fatalf("Webhook 发送结构化通知失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBody["image"] != "" {
		t.Fatalf("image_policy=omit 应清空 image，实际: %v", gotBody["image"])
	}
	if gotBody["notice_type"] != "plugin:SubAssist:pending" {
		t.Fatalf("Webhook 缺少 notice_type: %v", gotBody["notice_type"])
	}
	contentObj, ok := gotBody["content"].(map[string]any)
	if !ok || contentObj["footer"] != "来自示例插件" {
		t.Fatalf("Webhook 缺少结构化 content 字段: %#v", gotBody["content"])
	}
	if textStr, _ := gotBody["text"].(string); !strings.Contains(textStr, "片名：示例剧集 (2025)") {
		t.Fatalf("Webhook 纯文本回退缺失字段: %q", textStr)
	}
}

func TestIssue387Phase4_SanitizeTemplateVarsGuardrails(t *testing.T) {
	input := map[string]any{
		"title":        "正常标题",
		"episode":      12,
		"score":        8.5,
		"ok":           true,
		"__proto__":    "bad",
		"constructor":  "bad",
		"prototype":    "bad",
		"__class__":    "bad",
		"__globals__":  "bad",
		"__builtins__": "bad",
		"_internal":    "bad",
		"config":       "bad",
		"secret":       "bad",
		"api_token":    "bad",
		"botToken":     "bad",
		"cookie":       "bad",
		"passkey":      "bad",
		"password":     "bad",
		"nan_val":      math.NaN(),
		"pos_inf":      math.Inf(1),
		"neg_inf":      math.Inf(-1),
		"fn_val":       func() {},
		"struct_val":   struct{ A int }{A: 1},
		"nested": map[string]any{
			"l2": map[string]any{
				"l3": map[string]any{
					"l4": map[string]any{
						"l5_should_drop": "too_deep",
					},
					"ok_l3": "kept",
				},
				"secret_key": "must_strip",
			},
		},
		"nums": []float64{1.5, math.NaN(), math.Inf(1), 2.5},
	}

	got := SanitizeTemplateVars(input)

	for _, blocked := range []string{
		"__proto__", "constructor", "prototype", "__class__", "__globals__", "__builtins__",
		"_internal", "config", "secret", "api_token", "botToken", "cookie", "passkey", "password",
		"nan_val", "pos_inf", "neg_inf", "fn_val", "struct_val",
	} {
		if _, exists := got[blocked]; exists {
			t.Fatalf("危险键或非法类型 %q 未被过滤: %#v", blocked, got[blocked])
		}
	}

	if got["title"] != "正常标题" || got["episode"] != 12 || got["score"] != 8.5 || got["ok"] != true {
		t.Fatalf("合法基础 JSON 字段丢失: %#v", got)
	}
	nested := got["nested"].(map[string]any)["l2"].(map[string]any)
	if _, hasSecret := nested["secret_key"]; hasSecret {
		t.Fatal("嵌套层敏感键 secret_key 未被剥离")
	}
	l3 := nested["l3"].(map[string]any)
	if l3["ok_l3"] != "kept" {
		t.Fatalf("深度 3 合法值丢失: %#v", l3)
	}
	if _, hasL4 := l3["l4"]; hasL4 {
		t.Fatalf("超过最大嵌套深度 4 的节点应被截断，实际保留: %#v", l3["l4"])
	}
	nums := got["nums"].([]any)
	if len(nums) != 2 || nums[0] != 1.5 || nums[1] != 2.5 {
		t.Fatalf("浮点切片未正确剔除 NaN/Inf: %#v", nums)
	}
}

func TestIssue387Phase4_ValidatePluginNotificationTemplateDraft(t *testing.T) {
	meta := PluginNoticeTypeMeta{
		FullType:    "plugin:SubAssist:pending",
		ShortType:   "pending",
		PluginID:    "SubAssist",
		PluginName:  "订阅助手",
		Name:        "待定观察通知",
		Description: "完成被否决时触发",
		Variables: []PluginNoticeVarMeta{
			{Name: "title_year", Description: "影片", Example: "示例剧集 (2025)"},
			{Name: "reason", Description: "原因", Example: "总集数滞后"},
		},
		SampleContent: &domain.NotificationContent{
			Title: "示例剧集 (2025) 进入待定",
			Fields: []domain.NotificationField{
				{Label: "原因", Value: "总集数滞后", Short: true},
			},
		},
	}

	res := ValidatePluginNotificationTemplateDraft(
		meta,
		"{'title': '{{ title_year }} 待定', 'text': '原因：{{ reason }}'}",
		"",
	)
	if !res.Valid {
		t.Fatalf("期望插件模板校验通过，实际错误: plain=%+v rich=%+v", res.PlainErrors, res.RichErrors)
	}
	prev := res.Previews["plugin"]
	if prev.PlainTitle != "示例剧集 (2025) 待定" || prev.PlainText != "原因：总集数滞后" {
		t.Fatalf("插件模板示例渲染异常: %+v", prev)
	}
	if !strings.Contains(prev.RichHTML, "总集数滞后") {
		t.Fatalf("插件模板 Rich 预览异常: %s", prev.RichHTML)
	}

	// SSTI 危险语法仍被沙箱拒绝
	bad := ValidatePluginNotificationTemplateDraft(
		meta,
		"{'title': '{{ config.__class__ }}', 'text': 'ok'}",
		"",
	)
	if bad.Valid || len(bad.PlainErrors) == 0 {
		t.Fatal("期望拦截插件模板中的 SSTI 危险表达式")
	}
}

func TestIssue387Phase4_SanitizeNotificationContentIdempotentAndNoDuplicateLines(t *testing.T) {
	input := &domain.NotificationContent{
		Title: "幂等性校验",
		Blocks: []domain.NotificationBlock{
			{
				Title:     "诊断步骤",
				Lines:     []string{"step=1 ok", "step=2 verified"},
				Collapsed: true,
			},
			{
				Title:    "截断步骤",
				Text:     "row-1\nrow-2",
				Lines:    []string{"row-3", "row-4"},
				MaxLines: 2,
			},
			{
				Title: "同名去重块",
				Text:  "alpha\nbeta",
				Lines: []string{"alpha", "beta"},
			},
		},
		Links: []domain.NotificationLink{
			{Label: "详情", URL: "https://example.com/check"},
		},
		Footer: "QA",
	}

	first := SanitizeNotificationContent(input)
	second := SanitizeNotificationContent(first)
	third := SanitizeNotificationContent(second)

	if !reflect.DeepEqual(first, second) {
		t.Fatalf("SanitizeNotificationContent 第 2 次调用不幂等:\nfirst =%#v\nsecond=%#v", first, second)
	}
	if !reflect.DeepEqual(second, third) {
		t.Fatalf("SanitizeNotificationContent 第 3 次调用不幂等:\nsecond=%#v\nthird =%#v", second, third)
	}
	wantLines0 := []string{"step=1 ok", "step=2 verified"}
	if !reflect.DeepEqual(first.Blocks[0].Lines, wantLines0) || first.Blocks[0].Text != "step=1 ok\nstep=2 verified" {
		t.Fatalf("blocks[0] 不应重复拼接: lines=%#v text=%q", first.Blocks[0].Lines, first.Blocks[0].Text)
	}
	wantLines1 := []string{"row-1", "row-2", "…"}
	if !reflect.DeepEqual(first.Blocks[1].Lines, wantLines1) || first.Blocks[1].Text != "row-1\nrow-2\n…" {
		t.Fatalf("blocks[1] 截断结果异常: lines=%#v text=%q", first.Blocks[1].Lines, first.Blocks[1].Text)
	}
	wantLines2 := []string{"alpha", "beta"}
	if !reflect.DeepEqual(first.Blocks[2].Lines, wantLines2) || first.Blocks[2].Text != "alpha\nbeta" {
		t.Fatalf("blocks[2] 同内容 Text+Lines 不应重复拼接: lines=%#v text=%q", first.Blocks[2].Lines, first.Blocks[2].Text)
	}

	// 端到端验证 AppPush Webhook 与 PushPlus Markdown 均只出现一次，无二次重复拼接
	var (
		mu         sync.Mutex
		webhookReq map[string]any
		ppReq      map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		switch r.URL.Path {
		case "/webhook":
			webhookReq = body
		case "/pushplus":
			ppReq = body
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/pushplus" {
			_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":"pp-1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"wh-idempotent"}`))
	}))
	defer srv.Close()

	blockContent := &domain.NotificationContent{
		Title: "幂等推送",
		Blocks: []domain.NotificationBlock{
			{
				Title:     "诊断明细",
				Lines:     []string{"step=1 ok", "step=2 verified"},
				Collapsed: true,
			},
		},
	}

	whCli := NewAppPushClient(AppPushConfig{
		Name:                "wh-idempotent",
		Provider:            AppPushProviderWebhook,
		ServerURL:           srv.URL + "/webhook",
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if _, err := whCli.Send(context.Background(), domain.NotificationMessage{
		MType:   "插件",
		Content: blockContent,
	}); err != nil {
		t.Fatalf("Webhook 发送失败: %v", err)
	}

	ppCli := NewAppPushClient(AppPushConfig{
		Name:                "pp-idempotent",
		Provider:            AppPushProviderPushPlus,
		ServerURL:           srv.URL + "/pushplus",
		TokenOrKey:          "demo-token",
		Template:            "markdown",
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})
	if _, err := ppCli.Send(context.Background(), domain.NotificationMessage{
		MType:   "插件",
		Content: blockContent,
	}); err != nil {
		t.Fatalf("PushPlus Markdown 发送失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	contentObj, ok := webhookReq["content"].(map[string]any)
	if !ok {
		t.Fatalf("Webhook 缺少 content 对象: %#v", webhookReq)
	}
	blocks, ok := contentObj["blocks"].([]any)
	if !ok || len(blocks) != 1 {
		t.Fatalf("Webhook content.blocks 异常: %#v", contentObj["blocks"])
	}
	blk0, _ := blocks[0].(map[string]any)
	linesRaw, _ := blk0["lines"].([]any)
	if len(linesRaw) != 2 || linesRaw[0] != "step=1 ok" || linesRaw[1] != "step=2 verified" {
		t.Fatalf("Webhook content.blocks[0].lines 出现重复拼接: %#v", linesRaw)
	}
	if blk0["text"] != "step=1 ok\nstep=2 verified" {
		t.Fatalf("Webhook content.blocks[0].text 出现重复拼接: %q", blk0["text"])
	}
	if whText, _ := webhookReq["text"].(string); strings.Count(whText, "step=1 ok") != 1 || strings.Count(whText, "step=2 verified") != 1 {
		t.Fatalf("Webhook 顶层 text 出现重复行: %q", whText)
	}
	if ppBody, _ := ppReq["content"].(string); strings.Count(ppBody, "step=1 ok") != 1 || strings.Count(ppBody, "step=2 verified") != 1 {
		t.Fatalf("PushPlus Markdown 正文出现重复行: %q", ppBody)
	}
}
