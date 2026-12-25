package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	// 最小合法魔数图片载荷（用于测试 DetectImageMeta 与 multipart 上传）
	samplePNGBytes  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	sampleJPGBytes  = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	sampleWEBPBytes = []byte{'R', 'I', 'F', 'F', 0x14, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	sampleGIFBytes  = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
)

func TestDetectImageMetaMagicNumbers(t *testing.T) {
	cases := []struct {
		name     string
		data     []byte
		wantName string
		wantMIME string
		wantOK   bool
	}{
		{"png", samplePNGBytes, "cover.png", "image/png", true},
		{"jpg", sampleJPGBytes, "cover.jpg", "image/jpeg", true},
		{"webp", sampleWEBPBytes, "cover.webp", "image/webp", true},
		{"gif", sampleGIFBytes, "cover.gif", "image/gif", true},
		{"html_not_image", []byte("<html><body>404</body></html>"), "", "", false},
		{"empty", nil, "", "", false},
	}
	for _, tc := range cases {
		fn, mime, ok := DetectImageMeta(tc.data)
		if fn != tc.wantName || mime != tc.wantMIME || ok != tc.wantOK {
			t.Errorf("%s: got (%q,%q,%v), want (%q,%q,%v)", tc.name, fn, mime, ok, tc.wantName, tc.wantMIME, tc.wantOK)
		}
	}
}

func TestTelegramRichMultipartCoverUploadAndCustomRichHTML(t *testing.T) {
	ctx := context.Background()

	// 本地图片服务器返回 PNG 字节
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer imgSrv.Close()

	var (
		mu             sync.Mutex
		gotContentType string
		gotRichJSON    string
		gotFileName    string
		gotFileBytes   []byte
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ct := r.Header.Get("Content-Type")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("解析 multipart 失败: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, hdr, err := r.FormFile("cover")
		if err != nil {
			t.Errorf("缺少 cover 文件字段: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fb, _ := io.ReadAll(f)
		_ = f.Close()

		mu.Lock()
		gotContentType = ct
		gotRichJSON = r.FormValue("rich_message")
		gotFileName = hdr.Filename
		gotFileBytes = fb
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":777}}`))
	}))
	defer tgSrv.Close()

	tg := NewTelegramClient(TelegramConfig{
		BotToken:           "987654:SECRET-TOKEN-ABC",
		DefaultChatID:      "555001",
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: true,
		AllowPrivateCover:  true,
		HTTPClient:         tgSrv.Client(),
	})

	// 自定义 RichHTML 不含 <img>，且含应被净化的 <h1> 和 <blockquote>
	id, err := tg.Send(ctx, domain.NotificationMessage{
		Title:    "自定义标题",
		Text:     "备用普通正文",
		Image:    imgSrv.URL + "/poster.png",
		RichHTML: "<h1>大标题</h1><p>正文内容</p><blockquote>引用块</blockquote>",
	})
	if err != nil || id != "777" {
		t.Fatalf("multipart Rich 发送失败: id=%q err=%v", id, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.HasPrefix(gotContentType, "multipart/form-data;") {
		t.Fatalf("期望 multipart/form-data，实际=%q", gotContentType)
	}
	if gotFileName != "cover.png" || !bytes.Equal(gotFileBytes, samplePNGBytes) {
		t.Fatalf("封面文件不匹配: name=%q len=%d", gotFileName, len(gotFileBytes))
	}
	var rm map[string]any
	if err := json.Unmarshal([]byte(gotRichJSON), &rm); err != nil {
		t.Fatalf("rich_message JSON 解析失败: %v (%s)", err, gotRichJSON)
	}
	htmlStr, _ := rm["html"].(string)
	if !strings.Contains(htmlStr, `<img src="tg://photo?id=cover"/>`) {
		t.Fatalf("未自动前置 tg://photo?id=cover 封面标签: %s", htmlStr)
	}
	if strings.Contains(strings.ToLower(htmlStr), "<h1") || strings.Contains(strings.ToLower(htmlStr), "blockquote") {
		t.Fatalf("自定义 RichHTML 未净化 h1/blockquote: %s", htmlStr)
	}
	mediaList, _ := rm["media"].([]any)
	if len(mediaList) != 1 {
		t.Fatalf("期望附带 1 项 cover media，实际=%v", rm["media"])
	}
}

func TestTelegramThreeLayerFallbackAndRateLimitProtection(t *testing.T) {
	ctx := context.Background()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(sampleJPGBytes)
	}))
	defer imgSrv.Close()

	// 场景 A：第 1 次扩展按钮被拒 -> 剥离扩展按钮重试；第 2 次含图被拒 -> 剥离图片/media 重试纯 Rich 成功
	t.Run("extended_button_then_strip_media_retry", func(t *testing.T) {
		var calls int
		var sawMultipart, sawNoMedia bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/form-data") {
				sawMultipart = true
			}
			w.Header().Set("Content-Type", "application/json")
			switch calls {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: inline keyboard button style not supported"}`))
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: wrong photo media"}`))
			default:
				raw, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(raw), "tg://photo") && !strings.Contains(string(raw), `"media"`) {
					sawNoMedia = true
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":808}}`))
			}
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:TOKEN_A",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			AllowPrivateCover:  true,
			HTTPClient:         srv.Client(),
		})
		id, err := tg.Send(ctx, domain.NotificationMessage{
			Title:   "测试三层降级",
			Text:    "站点：示例站点\n大小：1.2 GB",
			Image:   imgSrv.URL + "/a.jpg",
			Buttons: BuildDeleteConfirmButtons("item-1"),
		})
		if err != nil || id != "808" {
			t.Fatalf("期望第 3 次去图纯 Rich 重试成功，实际 id=%q err=%v calls=%d", id, err, calls)
		}
		if !sawMultipart || !sawNoMedia || calls != 3 {
			t.Fatalf("重试链路异常: calls=%d sawMultipart=%v sawNoMedia=%v", calls, sawMultipart, sawNoMedia)
		}
		if tg.IsRichCircuitOpen() {
			t.Fatalf("按钮/图片局部重试成功不应触发熔断")
		}
	})

	// 场景 B：sendRichMessage 返回其他非 429 错误（如 400 无效 HTML）-> 不熔断，仅本条自动降级传统通道必达
	t.Run("non_429_error_fallback_without_circuit_trip", func(t *testing.T) {
		var richCalls, legacyCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
				richCalls++
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: invalid rich html syntax"}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				legacyCalls++
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":909}}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:TOKEN_B",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			HTTPClient:         srv.Client(),
		})
		id, err := tg.Send(ctx, domain.NotificationMessage{
			Title:    "降级必达测试",
			Text:     "普通文本正文",
			RichHTML: "<p>自定义富文本</p>",
		})
		if err != nil || id != "909" {
			t.Fatalf("非 429 Rich 错误应无缝降级传统通道必达: id=%q err=%v", id, err)
		}
		if richCalls != 1 || legacyCalls != 1 {
			t.Fatalf("期望 richCalls=1 legacyCalls=1，实际 rich=%d legacy=%d", richCalls, legacyCalls)
		}
		if tg.IsRichCircuitOpen() {
			t.Fatalf("非 404/501/unsupported 错误不应触发 10 分钟熔断")
		}
	})

	// 场景 C：429 限流严禁降级（避免重复轰炸），且不泄露 token
	t.Run("rate_limit_429_no_fallback", func(t *testing.T) {
		var legacyCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 12 (token 111:SECRET_429_TOK)","parameters":{"retry_after":12}}`))
				return
			}
			legacyCalls++
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:SECRET_429_TOK",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			HTTPClient:         srv.Client(),
		})
		_, err := tg.Send(ctx, domain.NotificationMessage{Title: "限流测试", Text: "内容"})
		if err == nil {
			t.Fatalf("429 应返回限流错误")
		}
		if legacyCalls != 0 {
			t.Fatalf("429 严禁降级传统发送，实际 legacyCalls=%d", legacyCalls)
		}
		var se *HTTPStatusError
		if !errors.As(err, &se) || se.StatusCode != 429 || se.RetryAfter != 12*time.Second {
			t.Fatalf("期望 429 HTTPStatusError(RetryAfter=12s)，实际=%v", err)
		}
		if strings.Contains(err.Error(), "SECRET_429_TOK") {
			t.Fatalf("错误信息泄露 Bot Token: %v", err)
		}
	})
}

func TestTelegramForcePlainAndSendPhotoWithOverflowAndFallback(t *testing.T) {
	ctx := context.Background()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/webp")
		_, _ = w.Write(sampleWEBPBytes)
	}))
	defer imgSrv.Close()

	// 1. ForcePlain=true 跳过 sendRichMessage，走 sendPhoto（超 1024 字符首段 caption + 续段 sendMessage）
	t.Run("force_plain_send_photo_and_overflow_message", func(t *testing.T) {
		var richCalls, photoCalls, msgCalls int
		var photoFileName, photoCaption string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
				richCalls++
				w.WriteHeader(http.StatusInternalServerError)
			case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
				photoCalls++
				if err := r.ParseMultipartForm(4 << 20); err != nil {
					t.Errorf("sendPhoto multipart 解析失败: %v", err)
				}
				_, hdr, err := r.FormFile("photo")
				if err == nil {
					photoFileName = hdr.Filename
				}
				photoCaption = r.FormValue("caption")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":301}}`))
			case strings.HasSuffix(r.URL.Path, "/sendMessage"):
				msgCalls++
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":302}}`))
			}
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:PLAIN_TOK",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			AllowPrivateCover:  true,
			HTTPClient:         srv.Client(),
		})
		longBody := strings.Repeat("这是一段较长的电影简介内容行用于验证超过1024字符的分段。\n", 45)
		id, err := tg.Send(ctx, domain.NotificationMessage{
			Title:      "示例电影 (2024) 已入库",
			Text:       longBody,
			Image:      imgSrv.URL + "/cover.webp",
			RichHTML:   "<p>不应在ForcePlain发送</p>",
			ForcePlain: true,
		})
		if err != nil || id != "302" {
			t.Fatalf("ForcePlain sendPhoto+续段发送失败: id=%q err=%v", id, err)
		}
		if richCalls != 0 {
			t.Fatalf("ForcePlain=true 严禁调用 sendRichMessage，实际=%d", richCalls)
		}
		if photoCalls != 1 || msgCalls < 1 {
			t.Fatalf("期望 1 次 sendPhoto + >=1 次 sendMessage，实际 photo=%d msg=%d", photoCalls, msgCalls)
		}
		if photoFileName != "cover.webp" {
			t.Fatalf("期望 multipart 文件名 cover.webp，实际=%q", photoFileName)
		}
		if telegramUTF16Len(photoCaption) > 1024 {
			t.Fatalf("sendPhoto caption 超出 1024 UTF-16 码元: %d", telegramUTF16Len(photoCaption))
		}
	})

	// 2. sendPhoto 失败时自动回退纯 sendMessage 发送全部段落
	t.Run("send_photo_failure_fallbacks_to_send_message", func(t *testing.T) {
		var photoCalls, msgCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/sendPhoto") {
				photoCalls++
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: PHOTO_INVALID_DIMENSIONS"}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				msgCalls++
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":404}}`))
				return
			}
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:FALLBACK_TOK",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: false,
			AllowPrivateCover:  true,
			HTTPClient:         srv.Client(),
		})
		id, err := tg.Send(ctx, domain.NotificationMessage{
			Title: "海报失败回退",
			Text:  "站点：示例站点",
			Image: imgSrv.URL + "/bad.webp",
		})
		if err != nil || id != "404" {
			t.Fatalf("sendPhoto 失败后回退 sendMessage 应成功: id=%q err=%v", id, err)
		}
		if photoCalls != 1 || msgCalls != 1 {
			t.Fatalf("期望 photoCalls=1 msgCalls=1，实际 photo=%d msg=%d", photoCalls, msgCalls)
		}
	})

	// 3. 自定义 RichMarkdown 走 {"markdown": ...}
	t.Run("custom_rich_markdown_payload", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":505}}`))
		}))
		defer srv.Close()

		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:MD_TOK",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: true,
			HTTPClient:         srv.Client(),
		})
		id, err := tg.Send(ctx, domain.NotificationMessage{
			RichMarkdown: "**示例电影** 开始下载\n- 4K REMUX",
		})
		if err != nil || id != "505" {
			t.Fatalf("RichMarkdown 发送失败: id=%q err=%v", id, err)
		}
		rm, _ := gotBody["rich_message"].(map[string]any)
		if md, _ := rm["markdown"].(string); !strings.Contains(md, "**示例电影**") {
			t.Fatalf("期望 rich_message.markdown，实际=%v", rm)
		}
	})
}

func TestTelegramIssue332PlainTemplateConsistencyAndRegressions(t *testing.T) {
	ctx := context.Background()

	type capturedReq struct {
		path    string
		payload map[string]any
	}
	newMockTG := func(richEnabled bool) (*TelegramClient, *[]capturedReq, *sync.Mutex, func()) {
		var (
			mu   sync.Mutex
			reqs []capturedReq
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reqs = append(reqs, capturedReq{path: r.URL.Path, payload: body})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":33201}}`))
		}))
		tg := NewTelegramClient(TelegramConfig{
			BotToken:           "111:ISSUE332_TOK",
			DefaultChatID:      "222",
			APIBaseURL:         srv.URL,
			RichMessageEnabled: richEnabled,
			HTTPClient:         srv.Client(),
		})
		return tg, &reqs, &mu, srv.Close
	}

	plainKVText := strings.Join([]string{
		"🎯 *季集：* S01E01",
		"📊 总集：未知",
		"🖥️ 分辨率：2160p",
		"🌈 画质：2160p WEB-DL",
		"⭐ 评分：8.5",
		"🎬 片源：WEB-DL",
		"🔊 音频：未知",
		"> 这是一段剧情引用",
	}, "\n")

	// 1. TELEGRAM_RICH_MESSAGE=false + 普通模板（无 parse_mode、无 RichHTML/RichMarkdown）：
	//    实际事件推送（ForcePlain=false）必须与模板测试（ForcePlain=true）输出逐字节一致，不发生两两拼行或丢行。
	t.Run("rich_disabled_plain_template_matches_force_plain", func(t *testing.T) {
		tg, reqs, mu, closeSrv := newMockTG(false)
		defer closeSrv()

		baseMsg := domain.NotificationMessage{
			Title: "示例剧集 (2024) S01E01 已入库",
			Text:  plainKVText,
		}
		testMsg := baseMsg
		testMsg.ForcePlain = true

		if _, err := tg.Send(ctx, testMsg); err != nil {
			t.Fatalf("ForcePlain 测试发送失败: %v", err)
		}
		if _, err := tg.Send(ctx, baseMsg); err != nil {
			t.Fatalf("实际事件发送失败: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*reqs) != 2 {
			t.Fatalf("期望 2 次 sendMessage，实际=%d", len(*reqs))
		}
		for i, r := range *reqs {
			if !strings.HasSuffix(r.path, "/sendMessage") {
				t.Fatalf("第 %d 次请求应走 sendMessage，实际=%q", i, r.path)
			}
		}
		testText, _ := (*reqs)[0].payload["text"].(string)
		prodText, _ := (*reqs)[1].payload["text"].(string)
		if prodText != testText {
			t.Fatalf("实际推送与普通模板测试渲染不一致:\n--- test (ForcePlain=true) ---\n%s\n--- prod (ForcePlain=false) ---\n%s", testText, prodText)
		}
		if strings.Contains(prodText, " · ") {
			t.Fatalf("普通模板在 TELEGRAM_RICH_MESSAGE=false 下不应被两两拼行:\n%s", prodText)
		}
		if !strings.Contains(prodText, "🎯 *季集：* S01E01") || !strings.Contains(prodText, "&gt; 这是一段剧情引用") {
			t.Fatalf("普通模板正文行内容被破坏或丢失:\n%s", prodText)
		}
		if strings.Contains(prodText, "<code>") {
			t.Fatalf("普通模板不应被启发式包裹 <code> 标签:\n%s", prodText)
		}
	})

	// 2. 显式 parse_mode=html 在 TELEGRAM_RICH_MESSAGE=false 下：保留合法 HTML 标签且一行一条、净化禁止标签。
	t.Run("explicit_parse_mode_html_preserved", func(t *testing.T) {
		tg, reqs, mu, closeSrv := newMockTG(false)
		defer closeSrv()

		if _, err := tg.Send(ctx, domain.NotificationMessage{
			Title:     "示例电影 (2024) 已入库",
			Text:      "<b>分辨率：</b><code>2160p</code>\n<b>评分：</b>8.5\n<blockquote>引用内容</blockquote>",
			ParseMode: "html",
		}); err != nil {
			t.Fatalf("显式 parse_mode=html 发送失败: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		gotText, _ := (*reqs)[0].payload["text"].(string)
		if !strings.Contains(gotText, "<b>分辨率：</b><code>2160p</code>\n<b>评分：</b>8.5") {
			t.Fatalf("显式 HTML 标签或逐行排版未保留:\n%s", gotText)
		}
		if strings.Contains(strings.ToLower(gotText), "blockquote") {
			t.Fatalf("显式 HTML 未净化禁止标签 blockquote:\n%s", gotText)
		}
	})

	// 3. 显式 parse_mode=markdown / markdownv2 在 TELEGRAM_RICH_MESSAGE=false 下：与 ForcePlain 测试一致，不触发键值拼行。
	t.Run("explicit_parse_mode_markdown_consistent_with_force_plain", func(t *testing.T) {
		for _, pm := range []string{"markdown", "MarkdownV2"} {
			tg, reqs, mu, closeSrv := newMockTG(false)
			msg := domain.NotificationMessage{
				Title:     "示例剧集 (2024) 已入库",
				Text:      plainKVText,
				ParseMode: pm,
			}
			testMsg := msg
			testMsg.ForcePlain = true
			if _, err := tg.Send(ctx, testMsg); err != nil {
				closeSrv()
				t.Fatalf("parse_mode=%s ForcePlain 发送失败: %v", pm, err)
			}
			if _, err := tg.Send(ctx, msg); err != nil {
				closeSrv()
				t.Fatalf("parse_mode=%s 实发失败: %v", pm, err)
			}
			mu.Lock()
			tText, _ := (*reqs)[0].payload["text"].(string)
			pText, _ := (*reqs)[1].payload["text"].(string)
			mu.Unlock()
			closeSrv()
			if pText != tText || strings.Contains(pText, " · ") {
				t.Fatalf("parse_mode=%s 实发与测试不一致或发生拼行:\ntest=%s\nprod=%s", pm, tText, pText)
			}
		}
	})

	// 4. 显式包含 RichHTML / RichMarkdown 的富文本模板在 TELEGRAM_RICH_MESSAGE=false 下：继续走既有降级渲染。
	t.Run("explicit_rich_html_and_markdown_still_downgraded", func(t *testing.T) {
		tg, reqs, mu, closeSrv := newMockTG(false)
		defer closeSrv()

		if _, err := tg.Send(ctx, domain.NotificationMessage{
			Title:    "普通备用标题",
			Text:     "普通备用正文",
			RichHTML: "<p><b>显式Rich卡片</b></p><table striped compact><tr><td>画质</td><td><code>2160p</code></td></tr></table>",
		}); err != nil {
			t.Fatalf("显式 RichHTML 降级发送失败: %v", err)
		}
		if _, err := tg.Send(ctx, domain.NotificationMessage{
			Title:        "普通备用标题",
			Text:         "普通备用正文",
			RichMarkdown: "**显式RichMD**\n- 4K REMUX",
		}); err != nil {
			t.Fatalf("显式 RichMarkdown 降级发送失败: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*reqs) != 2 {
			t.Fatalf("期望 2 次 sendMessage，实际=%d", len(*reqs))
		}
		richHTMLText, _ := (*reqs)[0].payload["text"].(string)
		if !strings.Contains(richHTMLText, "<b>显式Rich卡片</b>") || !strings.Contains(richHTMLText, "画质：<code>2160p</code>") {
			t.Fatalf("显式 RichHTML 在 Rich 关闭时应保留既有降级输出:\n%s", richHTMLText)
		}
		richMDText, _ := (*reqs)[1].payload["text"].(string)
		if !strings.Contains(richMDText, "<b>显式RichMD</b>") || !strings.Contains(richMDText, "4K REMUX") {
			t.Fatalf("显式 RichMarkdown 在 Rich 关闭时应保留既有降级输出:\n%s", richMDText)
		}
	})

	// 5. TELEGRAM_RICH_MESSAGE=true 下默认内置通知：继续走 sendRichMessage 自动卡片（BuildRichHTMLCard）。
	t.Run("rich_enabled_builtin_notification_keeps_rich_card", func(t *testing.T) {
		tg, reqs, mu, closeSrv := newMockTG(true)
		defer closeSrv()

		if _, err := tg.Send(ctx, domain.NotificationMessage{
			Title: "示例剧集 (2024) 开始下载",
			Text:  "站点：示例站点\n大小：2.45 GB\n质量：2160p\n做种数：42",
		}); err != nil {
			t.Fatalf("Rich 模式内置通知发送失败: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*reqs) != 1 || !strings.HasSuffix((*reqs)[0].path, "/sendRichMessage") {
			t.Fatalf("TELEGRAM_RICH_MESSAGE=true 应继续走 sendRichMessage，实际=%+v", *reqs)
		}
		rm, _ := (*reqs)[0].payload["rich_message"].(map[string]any)
		htmlStr, _ := rm["html"].(string)
		if !strings.Contains(htmlStr, "<table") {
			t.Fatalf("TELEGRAM_RICH_MESSAGE=true 下自动卡片应保留结构化表格渲染:\n%s", htmlStr)
		}
	})
}
