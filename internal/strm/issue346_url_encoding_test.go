package strm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// assertStrictRFC3986URL 校验生成的 STRM URL 严格符合 RFC 3986：
// 不含裸空格、控制字符、非 ASCII 字节或破坏严格 URL 解析器（curl/Yamby/Dart Uri/Java URI/Apple NSURL）的字符，
// 且可直接通过 url.Parse、http.NewRequest 与 httptest.NewRequest。
func assertStrictRFC3986URL(t *testing.T, rawURL string) *url.URL {
	t.Helper()
	if rawURL == "" {
		t.Fatalf("生成的 STRM URL 为空")
	}
	const forbiddenASCII = " []{}<>\"\\^|`#"
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c >= 0x7f {
			t.Fatalf("URL 包含控制字符、裸空格或未编码非 ASCII 字节 0x%02X: url=%q", c, rawURL)
		}
		if strings.IndexByte(forbiddenASCII, c) >= 0 {
			t.Fatalf("URL 包含未编码的 RFC 3986 非法字符 %q: url=%q", c, rawURL)
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse 失败: err=%v url=%q", err, rawURL)
	}
	if u.Scheme == "" || u.Host == "" {
		t.Fatalf("URL 缺少 scheme 或 host: url=%q", rawURL)
	}
	if u.Fragment != "" {
		t.Fatalf("URL 不应包含 fragment: fragment=%q url=%q", u.Fragment, rawURL)
	}
	if _, err := http.NewRequest(http.MethodGet, rawURL, nil); err != nil {
		t.Fatalf("http.NewRequest 校验失败: err=%v url=%q", err, rawURL)
	}
	_ = httptest.NewRequest(http.MethodGet, rawURL, nil)
	return u
}

func TestIssue346_AllPresetsAndComplexFilenamesRFC3986Encoding(t *testing.T) {
	const secret = "issue346_sig_secret"
	presets := []struct {
		name string
		tpl  string
	}{
		{
			name: "default_minimal_empty",
			tpl:  "",
		},
		{
			name: "explicit_minimal",
			tpl:  "{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}",
		},
		{
			name: "full_compat",
			tpl:  "{{redirect_base}}/{{filename}}?storage={{storage}}&pick_code={{pick_code}}&path={{path}}&sig={{sig}}",
		},
		{
			name: "custom_encoded_filename",
			tpl:  "{{redirect_base}}/{{encoded_filename}}?pick_code={{pick_code}}&sig={{sig}}",
		},
		{
			name: "custom_raw_filename",
			tpl:  "{{redirect_base}}/{{raw_filename}}?pick_code={{pick_code}}&sig={{sig}}",
		},
		{
			name: "custom_path_segment",
			tpl:  "{{redirect_base}}/p/{{pick_code}}/{{sig}}/{{path}}",
		},
	}

	filenames := []string{
		"龙与地下城：侠盗荣耀 (2023) - 2160p.UHD BluRay REMUX.DoVi P8.H.265.10-bit.24fps.TrueHD 7.1 Atmos.mkv",
		"沙丘2 (2024) - [2160p] WEB-DL.H265.mkv",
		"Mission: Impossible - Dead Reckoning [2160p] {tmdb-575264}.mkv",
		"Disney+ Fast & Furious #1 100% What? (2024).mkv",
		"Edge <1> \"2\" ^3|4 `5` [HEVC].mkv",
	}

	var captured domain.CloudLinkRequest
	resolver := &mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			captured = req
			return &domain.CloudDirectLink{URL: "https://cdn.example.com/stream/ok.mkv"}, nil
		},
	}
	handler := NewRedirectHandler(resolver, NewMemoryStore(), nil, secret)

	for _, preset := range presets {
		for _, fname := range filenames {
			t.Run(preset.name+"/"+fname, func(t *testing.T) {
				rel, err := domain.NewMediaRelPath("电影/外语电影/合集 (2024) {tmdb-1}/" + fname)
				if err != nil {
					t.Fatalf("NewMediaRelPath 失败: %v", err)
				}
				w := NewWriter(WriterConfig{
					RedirectBaseURL: "https://media.example.com:18888/redirect",
					URLTemplate:     preset.tpl,
					SigningSecret:   secret,
				})
				gotURL := w.BuildRedirectURL(WriteInput{
					MediaRelPath:  rel,
					StorageSlug:   "u115",
					PickCode:      "ea1b2c3d4e5f",
					CloudPath:     "/media/" + rel.String(),
					CloudUploaded: true,
				})

				u := assertStrictRFC3986URL(t, gotURL)
				if !strings.HasSuffix(u.Path, "/"+fname) {
					t.Fatalf("解码后的 URL Path 应还原原始文件名 %q，实际 path=%q url=%q", fname, u.Path, gotURL)
				}
				if !strings.HasSuffix(u.EscapedPath(), ".mkv") {
					t.Fatalf("编码后路径仍应保留 .mkv 扩展名后缀，实际 escapedPath=%q", u.EscapedPath())
				}

				captured = domain.CloudLinkRequest{}
				req := httptest.NewRequest(http.MethodGet, gotURL, nil)
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				if rr.Code != http.StatusFound {
					t.Fatalf("RedirectHandler 应通过验签返回 302，实际=%d body=%q url=%q", rr.Code, rr.Body.String(), gotURL)
				}
				if captured.PickCode != "ea1b2c3d4e5f" || captured.StorageSlug != "u115" {
					t.Fatalf("解析参数不符: %+v", captured)
				}
			})
		}
	}
}

func TestIssue346_AllStorageModesAndFilenameFallbackEndToEnd(t *testing.T) {
	const secret = "issue346_modes_secret"
	ctx := context.Background()
	store := NewMemoryStore()

	fname := "沙丘2 (2024) - [2160p] Disney+ & HDR10+.mkv"
	rel, err := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024) {tmdb-693134}/" + fname)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(WriterConfig{
		RedirectBaseURL: "https://media.example.com/redirect",
		SigningSecret:   secret,
		Store:           store,
	})

	var lastReq domain.CloudLinkRequest
	handler := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			lastReq = req
			return &domain.CloudDirectLink{URL: "https://cdn.example.com/ok.mkv"}, nil
		},
	}, store, nil, secret)

	cases := []struct {
		name      string
		in        WriteInput
		wantSlug  string
		wantPick  string
		wantFID   string
		wantShare string
	}{
		{
			name: "u115_pick_code",
			in: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				PickCode:     "pc_dune2_346",
				CloudPath:    "/media/" + rel.String(),
			},
			wantSlug: "u115",
			wantPick: "pc_dune2_346",
		},
		{
			name: "u139_file_id",
			in: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u139",
				RemoteFileID: "fid_u139_346",
				CloudPath:    "/media/" + rel.String(),
			},
			wantSlug: "u139",
			wantFID:  "fid_u139_346",
		},
		{
			name: "u115_share_mount",
			in: WriteInput{
				MediaRelPath:     rel,
				StorageSlug:      "u115",
				ShareCode:        "sc_demo_346",
				ShareReceiveCode: "a1b2",
				RemoteFileID:     "sfid_346",
				CloudPath:        "/media/" + rel.String(),
			},
			wantSlug:  "u115",
			wantShare: "sc_demo_346",
			wantFID:   "sfid_346",
		},
		{
			name: "pure_path_fallback",
			in: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				CloudPath:    "/media/" + rel.String(),
			},
			wantSlug: "u115",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL := w.BuildRedirectURL(tc.in)
			u := assertStrictRFC3986URL(t, gotURL)
			if strings.Contains(u.RawQuery, "+") {
				t.Fatalf("query 中不应包含裸 '+' 空格编码: rawQuery=%q", u.RawQuery)
			}
			lastReq = domain.CloudLinkRequest{}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, gotURL, nil))
			if rr.Code != http.StatusFound {
				t.Fatalf("%s 期望 302，实际=%d body=%q url=%q", tc.name, rr.Code, rr.Body.String(), gotURL)
			}
			if lastReq.StorageSlug != tc.wantSlug || lastReq.PickCode != tc.wantPick ||
				lastReq.RemoteFileID != tc.wantFID || lastReq.ShareCode != tc.wantShare {
				t.Fatalf("%s 解析参数不符: got=%+v", tc.name, lastReq)
			}
		})
	}

	// 验证复杂编码文件名在旧 pick_code 漂移时仍可通过 GetStrmByFilename 精准反查并切换至最新 pick_code
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/电影/沙丘2.strm",
		MediaRelPath: rel.String(),
		StorageSlug:  "u115",
		RemoteFileID: "fid_fresh",
		PickCode:     "pc_fresh_346",
		CloudPath:    "/media/" + rel.String(),
	}); err != nil {
		t.Fatal(err)
	}
	staleURL := w.BuildRedirectURL(WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_stale_346",
		CloudPath:    "/media/" + rel.String(),
	})
	assertStrictRFC3986URL(t, staleURL)
	lastReq = domain.CloudLinkRequest{}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, staleURL, nil))
	if rr.Code != http.StatusFound || lastReq.PickCode != "pc_fresh_346" {
		t.Fatalf("复杂编码尾部文件名兜底反查失败: status=%d pick=%q url=%q", rr.Code, lastReq.PickCode, staleURL)
	}
}

func TestIssue346_RedirectBackwardCompatibilityWithLegacyStrmURLs(t *testing.T) {
	const secret = "issue346_compat_secret"
	handler := NewRedirectHandler(&mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.example.com/" + req.PickCode}, nil
		},
	}, NewMemoryStore(), nil, secret)

	sigPick := SignRedirectParams(secret, "u115", "pc_compat_1", "", "", "")
	relPath := "电影/外语电影/沙丘2 (2024)/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv"
	sigWithPath := SignRedirectParams(secret, "u115", "pc_compat_1", "", "", relPath)

	legacyTargets := []struct {
		name   string
		target string
	}{
		{
			name:   "legacy_utf8_chinese_percent20_space",
			target: "/redirect/p/pc_compat_1/" + sigPick + "/沙丘2%20(2024)%20-%20%5B2160p%5D%20WEB-DL.H265.mkv",
		},
		{
			name:   "legacy_explicit_minimal_query",
			target: "/redirect/沙丘2%20(2024).mkv?pick_code=pc_compat_1&sig=" + sigPick,
		},
		{
			name:   "legacy_full_compat_plus_spaces",
			target: "/redirect/沙丘2%20(2024).mkv?storage=u115&pick_code=pc_compat_1&path=" + url.QueryEscape(relPath) + "&sig=" + sigWithPath,
		},
		{
			name:   "new_full_rfc3986_encoded",
			target: "/redirect/p/pc_compat_1/" + sigPick + "/" + escapeStrmPathSegment("沙丘2 (2024) - [2160p] WEB-DL.H265.mkv"),
		},
	}

	for _, tc := range legacyTargets {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rr.Code != http.StatusFound {
				t.Fatalf("%s 应保持 100%% 向后兼容返回 302，实际=%d body=%q target=%q", tc.name, rr.Code, rr.Body.String(), tc.target)
			}
			if loc := rr.Header().Get("Location"); loc != "https://cdn.example.com/pc_compat_1" {
				t.Fatalf("%s Location 异常: %q", tc.name, loc)
			}
		})
	}
}
