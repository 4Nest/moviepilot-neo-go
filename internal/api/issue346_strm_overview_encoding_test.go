package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestIssue346_StrmOverviewPreviewAllPresetsStrictRFC3986(t *testing.T) {
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: t.TempDir()},
		RedirectBaseURL: "https://media.example.com:18888/redirect",
		SigningSecret:   "overview_issue346_secret",
	})
	s := NewServer(Dependencies{
		StrmWriter:             writer,
		DefaultRedirectBaseURL: "https://media.example.com:18888/redirect",
	})

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "default_minimal_u115",
			query: "",
		},
		{
			name:  "default_minimal_u139",
			query: "storage=u139",
		},
		{
			name:  "explicit_minimal",
			query: "template=" + url.QueryEscape("{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}"),
		},
		{
			name:  "full_compat",
			query: "template=" + url.QueryEscape("{{redirect_base}}/{{filename}}?storage={{storage}}&pick_code={{pick_code}}&path={{path}}&sig={{sig}}"),
		},
	}

	const wantSampleFilename = "沙丘2 (2024) - [2160p] WEB-DL.H265.mkv"
	const forbiddenASCII = " []{}<>\"\\^|`#"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := "/api/v1/cloud/strm/overview"
			if tc.query != "" {
				target += "?" + tc.query
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			s.handleCloudStrmOverview(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("overview 状态码异常: %d body=%s", rec.Code, rec.Body.String())
			}
			var out struct {
				Success bool `json:"success"`
				Data    struct {
					SampleStrmURL string `json:"sample_strm_url"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析 overview JSON 失败: %v", err)
			}
			sampleURL := out.Data.SampleStrmURL
			if sampleURL == "" {
				t.Fatalf("sample_strm_url 不应为空")
			}
			for i := 0; i < len(sampleURL); i++ {
				c := sampleURL[i]
				if c <= 0x20 || c >= 0x7f || strings.IndexByte(forbiddenASCII, c) >= 0 {
					t.Fatalf("overview 预览 URL 含非法字符 0x%02X (%q): url=%q", c, c, sampleURL)
				}
			}
			u, err := url.Parse(sampleURL)
			if err != nil {
				t.Fatalf("url.Parse 失败: %v url=%q", err, sampleURL)
			}
			if !strings.HasSuffix(u.Path, "/"+wantSampleFilename) {
				t.Fatalf("解码后路径未还原样例文件名: path=%q url=%q", u.Path, sampleURL)
			}
			if _, err := http.NewRequest(http.MethodGet, sampleURL, nil); err != nil {
				t.Fatalf("http.NewRequest 失败: %v url=%q", err, sampleURL)
			}
		})
	}
}
