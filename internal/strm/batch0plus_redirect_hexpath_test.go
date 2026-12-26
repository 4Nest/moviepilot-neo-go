package strm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch0Plus_H10R2102_HexDirectoryPreservedWhenQuerySigOrUnsigned 验证 H10-R21-02：
// 1. 当 query 已携带 sig 时，非结构化路径中任意 16-hex 普通目录名不被误剥，合法签名请求稳定返回 302；
// 2. 模板将 sig 置于 query 且路径含 16-hex 目录时，Writer 与 RedirectHandler 验签 100% 对称；
// 3. 无签名模式（SigningSecret == ""）下，含 16-hex 目录名的非结构化路径同样不被误剥；
// 4. 内联路径签名模板（{{redirect_base}}/{{sig}}/{{path}}?pick_code={{pick_code}}）搭配 16-hex 目录名仍正常通过且篡改返回 403。
func TestBatch0Plus_H10R2102_HexDirectoryPreservedWhenQuerySigOrUnsigned(t *testing.T) {
	ctx := context.Background()
	const secret = "batch0plus-redirect-hexpath-secret"
	const hexDirRel = "Movies/0123456789abcdef/movie.mkv"

	// 1. query 已携带 sig：16-hex 目录名必须完整保留在 pathCands 并通过验签返回 302
	hexDirSig := SignRedirectParams(secret, "u115", "", "", "", hexDirRel)
	parsed := parseRedirectRequestFields("/redirect/"+hexDirRel, "/redirect/"+hexDirRel, "sig="+hexDirSig, "u115")
	if parsed.sig != hexDirSig {
		t.Fatalf("parsed.sig 应保留 query 签名 %q，实际=%q", hexDirSig, parsed.sig)
	}
	foundFull := false
	for _, pc := range parsed.pathCands {
		if pc == hexDirRel {
			foundFull = true
			break
		}
	}
	if !foundFull {
		t.Fatalf("query 已携带 sig 时 pathCands 必须保留含 16-hex 目录的原始路径 %q，实际=%v", hexDirRel, parsed.pathCands)
	}

	var gotCloudPath string
	resolver := &mockCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
		gotCloudPath = req.CloudPath
		return &domain.CloudDirectLink{
			URL:       "https://cdn.example.invalid/stream.mkv",
			ExpiresAt: time.Now().Add(time.Hour),
		}, nil
	}}
	h := NewRedirectHandler(resolver, nil, nil, secret)

	reqHex := httptest.NewRequest(http.MethodGet, "/redirect/"+hexDirRel+"?sig="+hexDirSig, nil)
	recHex := httptest.NewRecorder()
	h.ServeHTTP(recHex, reqHex)
	if recHex.Code != http.StatusFound {
		t.Fatalf("含 16-hex 目录的有效签名请求期望 302，实际=%d body=%s", recHex.Code, recHex.Body.String())
	}
	if gotCloudPath != hexDirRel {
		t.Fatalf("解析器收到的 CloudPath 应为完整路径 %q，实际=%q", hexDirRel, gotCloudPath)
	}

	// 篡改签名必须返回 403
	reqBadSig := httptest.NewRequest(http.MethodGet, "/redirect/"+hexDirRel+"?sig=deadbeefcafebabe", nil)
	recBadSig := httptest.NewRecorder()
	h.ServeHTTP(recBadSig, reqBadSig)
	if recBadSig.Code != http.StatusForbidden {
		t.Fatalf("篡改签名期望 403，实际=%d", recBadSig.Code)
	}

	// 2. 无签名模式（SigningSecret == ""）：16-hex 目录同样不得被误剥
	store := NewMemoryStore()
	_ = store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     filepath.Join(t.TempDir(), "Movies/0123456789abcdef/movie.strm"),
		MediaRelPath: hexDirRel,
		StorageSlug:  "u115",
		PickCode:     "pc_hex_dir_01",
		CloudPath:    "/media/" + hexDirRel,
	})
	var unsignedPick string
	hUnsigned := NewRedirectHandler(&mockCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
		unsignedPick = req.PickCode
		return &domain.CloudDirectLink{
			URL:       "https://cdn.example.invalid/unsigned.mkv",
			ExpiresAt: time.Now().Add(time.Hour),
		}, nil
	}}, store, nil, "")
	reqUnsigned := httptest.NewRequest(http.MethodGet, "/redirect/"+hexDirRel, nil)
	recUnsigned := httptest.NewRecorder()
	hUnsigned.ServeHTTP(recUnsigned, reqUnsigned)
	if recUnsigned.Code != http.StatusFound || unsignedPick != "pc_hex_dir_01" {
		t.Fatalf("无签名模式下含 16-hex 目录名应命中 Store 并返回 302，实际 code=%d pick=%q", recUnsigned.Code, unsignedPick)
	}

	// 3. Writer + RedirectHandler 端到端对称验证（query sig 与 inline path sig 两种模板 + 16-hex 目录）
	rel, err := domain.NewMediaRelPath(hexDirRel)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		template string
	}{
		{
			name:     "query_sig_template_with_hex_dir",
			template: "{{redirect_base}}/{{path}}?pick_code={{pick_code}}&sig={{sig}}",
		},
		{
			name:     "inline_sig_template_with_hex_dir",
			template: "{{redirect_base}}/{{sig}}/{{path}}?pick_code={{pick_code}}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(NewRedirectHandler(&mockCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				return &domain.CloudDirectLink{
					URL:       "https://cdn.example.invalid/" + req.PickCode + ".mkv",
					ExpiresAt: time.Now().Add(time.Hour),
				}, nil
			}}, store, nil, secret))
			defer srv.Close()

			w := NewWriter(WriterConfig{
				Projector: domain.PathProjector{
					LocalRoot: filepath.Join(t.TempDir(), "local"),
					CloudRoot: "/media",
					StrmRoot:  filepath.Join(t.TempDir(), "strm"),
				},
				RedirectBaseURL: srv.URL + "/redirect",
				URLTemplate:     tc.template,
				SigningSecret:   secret,
				Store:           store,
			})
			genURL := w.BuildRedirectURL(WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				PickCode:     "pc_hex_dir_01",
				CloudPath:    "/media/" + hexDirRel,
			})

			cli := srv.Client()
			cli.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			resp, err := cli.Get(genURL)
			if err != nil {
				t.Fatalf("GET %s failed: %v", genURL, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("期望 302，实际=%d url=%s body=%s", resp.StatusCode, genURL, string(body))
			}
		})
	}
}
