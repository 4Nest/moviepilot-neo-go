package mediaserver

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseHTTPWebhook_Issue93_UnencodedFormJSON(t *testing.T) {
	t.Run("issue93 exact reproduction with percent semicolon plus", func(t *testing.T) {
		body := `data={"Event":"playback.start","Item":{"Id":"fixture-1","Name":"100% Complete; A+B"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("期望解析成功，实际失败: %v", err)
		}
		if ev == nil {
			t.Fatal("期望返回非空 WebhookEvent")
		}
		if ev.Event != "playback.start" || ev.ItemID != "fixture-1" || ev.ItemName != "100% Complete; A+B" {
			t.Fatalf("解析结果字段异常: %+v", ev)
		}
	})

	t.Run("unencoded data with ampersand and plus", func(t *testing.T) {
		body := `data={"Event":"library.deleted","Item":{"Id":"fixture-2","Name":"Tom & Jerry + Bonus"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("期望解析成功，实际失败: %v", err)
		}
		if ev == nil {
			t.Fatal("期望返回非空 WebhookEvent")
		}
		if ev.Event != "library.deleted" || ev.ItemID != "fixture-2" || ev.ItemName != "Tom & Jerry + Bonus" {
			t.Fatalf("解析结果未完整保留 & 与 +: %+v", ev)
		}
	})

	t.Run("unencoded payload field raw json", func(t *testing.T) {
		body := `payload={"event":"media.play","Metadata":{"ratingKey":"fixture-3","type":"movie","title":"100% Pure; A+B & C"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("期望 payload= 原样 JSON 解析成功，实际失败: %v", err)
		}
		if ev == nil || ev.Channel != ServerTypePlex || ev.ItemID != "fixture-3" || ev.ItemName != "100% Pure; A+B & C" {
			t.Fatalf("payload= 原样 JSON 解析结果异常: %+v", ev)
		}
	})

	t.Run("raw json body with form content-type fallback", func(t *testing.T) {
		body := `{"Event":"playback.start","Item":{"Id":"fixture-4","Name":"100% Raw; A+B & C"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("期望裸 JSON 正文兼容解析成功，实际失败: %v", err)
		}
		if ev == nil || ev.ItemID != "fixture-4" || ev.ItemName != "100% Raw; A+B & C" {
			t.Fatalf("裸 JSON 兼容解析结果异常: %+v", ev)
		}
	})
}

func TestParseHTTPWebhook_Issue93_ControlsAndErrors(t *testing.T) {
	t.Run("standard urlencoded form data", func(t *testing.T) {
		rawJSON := `{"Event":"playback.start","Item":{"Id":"fixture-5","Name":"100% Complete; A+B"}}`
		form := url.Values{}
		form.Set("data", rawJSON)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("标准 URL 编码表单解析失败: %v", err)
		}
		if ev == nil || ev.ItemID != "fixture-5" || ev.ItemName != "100% Complete; A+B" {
			t.Fatalf("标准 URL 编码表单结果异常: %+v", ev)
		}
	})

	t.Run("multi-field standard urlencoded form", func(t *testing.T) {
		rawJSON := `{"Event":"playback.start","Item":{"Id":"fixture-6","Name":"Multi & Field + Test"}}`
		form := url.Values{}
		form.Set("foo", "1")
		form.Set("data", rawJSON)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("多字段标准表单解析失败: %v", err)
		}
		if ev == nil || ev.ItemID != "fixture-6" || ev.ItemName != "Multi & Field + Test" {
			t.Fatalf("多字段标准表单结果异常: %+v", ev)
		}
	})

	t.Run("application json body", func(t *testing.T) {
		body := `{"Event":"playback.start","Item":{"Id":"fixture-7","Name":"100% Complete; A+B"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("application/json 解析失败: %v", err)
		}
		if ev == nil || ev.ItemID != "fixture-7" || ev.ItemName != "100% Complete; A+B" {
			t.Fatalf("application/json 结果异常: %+v", ev)
		}
	})

	t.Run("multipart form-data body", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if err := mw.WriteField("data", `{"Event":"playback.start","Item":{"Id":"fixture-8","Name":"100% Complete; A+B"}}`); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())

		ev, err := ParseHTTPWebhook(req)
		if err != nil {
			t.Fatalf("multipart/form-data 解析失败: %v", err)
		}
		if ev == nil || ev.ItemID != "fixture-8" || ev.ItemName != "100% Complete; A+B" {
			t.Fatalf("multipart/form-data 结果异常: %+v", ev)
		}
	})

	t.Run("malformed form returns clear error instead of invalid character d", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{name: "bad percent escape", body: `data=%ZZ`},
			{name: "truncated json", body: `data={"Event":`},
			{name: "truncated json with percent and semicolon", body: `data={"Event":"100%;`},
			{name: "missing data or payload field", body: `foo=bar`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

				ev, err := ParseHTTPWebhook(req)
				if err == nil {
					t.Fatalf("期望返回错误，实际成功: ev=%+v", ev)
				}
				if strings.Contains(err.Error(), "invalid character 'd'") || strings.Contains(err.Error(), "invalid character 'f'") {
					t.Fatalf("不应返回误导性的 JSON 首字符错误，实际: %v", err)
				}
			})
		}
	})
}
