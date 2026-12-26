package strm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch2D_H20R0602_PathSigTemplateAndU139Redirect 验证 H20-R06-02：
// 1. 路径段含 {{sig}} 且定位符在 query 的自定义模板；
// 2. 路径前缀 /p/{{pick_code}}/{{sig}}/{{filename}} 模板用于无 pick_code 的 u139；
// 3. 同时含路径段 {{sig}} 与 {{path}} 的自定义模板；
// 均应正确签名、验签通过返回 302，且篡改签名时仍严格返回 403。
func TestBatch2D_H20R0602_PathSigTemplateAndU139Redirect(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	store := NewMemoryStore()

	rel, err := domain.NewMediaRelPath("Movies/Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		template string
		writeIn  WriteInput
		record   *domain.StrmRecord
		wantLoc  string
	}{
		{
			name:     "path_sig_with_query_pick_code",
			template: "{{redirect_base}}/{{sig}}/{{filename}}?pick_code={{pick_code}}",
			writeIn: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				PickCode:     "pc_b2d_01",
				RemoteFileID: "fid_b2d_01",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			record: &domain.StrmRecord{
				StrmPath:     filepath.Join(strmRoot, "Movies/Dune (2024)/Dune (2024).strm"),
				MediaRelPath: rel.String(),
				StorageSlug:  "u115",
				PickCode:     "pc_b2d_01",
				RemoteFileID: "fid_b2d_01",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			wantLoc: "https://cdn.example.com/u115/pc_b2d_01.mkv",
		},
		{
			name:     "path_prefix_pick_code_template_on_u139_without_pick_code",
			template: "{{redirect_base}}/p/{{pick_code}}/{{sig}}/{{filename}}",
			writeIn: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u139",
				RemoteFileID: "fid_u139_b2d_01",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			record: &domain.StrmRecord{
				StrmPath:     filepath.Join(strmRoot, "Movies/Dune (2024)/Dune (2024).u139.strm"),
				MediaRelPath: rel.String(),
				StorageSlug:  "u139",
				RemoteFileID: "fid_u139_b2d_01",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			wantLoc: "https://cdn.example.com/u139/fid_u139_b2d_01.mkv",
		},
		{
			name:     "path_sig_and_path_with_query_pick_code",
			template: "{{redirect_base}}/{{sig}}/{{path}}?pick_code={{pick_code}}",
			writeIn: WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				PickCode:     "pc_b2d_02",
				RemoteFileID: "fid_b2d_02",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			record: &domain.StrmRecord{
				StrmPath:     filepath.Join(strmRoot, "Movies/Dune (2024)/Dune2.strm"),
				MediaRelPath: rel.String(),
				StorageSlug:  "u115",
				PickCode:     "pc_b2d_02",
				RemoteFileID: "fid_b2d_02",
				CloudPath:    "/media/Movies/Dune (2024)/Dune (2024).mkv",
			},
			wantLoc: "https://cdn.example.com/u115/pc_b2d_02.mkv",
		},
	}

	const secret = "batch2d-redirect-secret"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateURLTemplate(tc.template, true); err != nil {
				t.Fatalf("合法模板应通过 ValidateURLTemplate 校验: %v", err)
			}
			_ = store.UpsertStrmRecord(ctx, tc.record)

			resolver := &mockCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				id := req.PickCode
				if id == "" {
					id = req.RemoteFileID
				}
				return &domain.CloudDirectLink{
					URL:       "https://cdn.example.com/" + req.StorageSlug + "/" + id + ".mkv",
					ExpiresAt: time.Now().Add(time.Hour),
				}, nil
			}}
			handler := NewRedirectHandler(resolver, store, nil, secret)
			redirectSrv := httptest.NewServer(handler)
			defer redirectSrv.Close()

			writer := NewWriter(WriterConfig{
				Projector: domain.PathProjector{
					LocalRoot: filepath.Join(tmpDir, "local"),
					CloudRoot: "/media",
					StrmRoot:  strmRoot,
				},
				RedirectBaseURL: redirectSrv.URL + "/redirect",
				URLTemplate:     tc.template,
				SigningSecret:   secret,
				Store:           store,
			})
			generatedURL := writer.BuildRedirectURL(tc.writeIn)
			if strings.Contains(generatedURL, "0000000000000000") {
				t.Fatalf("生成的 URL 不应残留哨兵签名: %s", generatedURL)
			}

			cli := redirectSrv.Client()
			cli.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			resp, reqErr := cli.Get(generatedURL)
			if reqErr != nil {
				t.Fatalf("请求失败: %v url=%s", reqErr, generatedURL)
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != tc.wantLoc {
				t.Fatalf("期望验签通过返回 302 -> %q，实际 code=%d loc=%q url=%s body=%s",
					tc.wantLoc, resp.StatusCode, resp.Header.Get("Location"), generatedURL, string(bodyBytes))
			}

			// 篡改签名必须返回 403
			tampered := strings.Replace(generatedURL, "/redirect/", "/redirect/deadbeefcafebabe/", 1)
			if tampered == generatedURL {
				tampered = generatedURL + "&sig=deadbeefcafebabe"
			}
			respBad, err := cli.Get(tampered)
			if err != nil {
				t.Fatal(err)
			}
			_ = respBad.Body.Close()
			if respBad.StatusCode != http.StatusForbidden {
				t.Fatalf("篡改签名期望 403，实际=%d url=%s", respBad.StatusCode, tampered)
			}
		})
	}
}

// TestBatch2D_H20R0606_ProbeFileTimeoutDoesNotFallbackToReadyShell 验证 H20-R06-06：
// 外部 ffprobe 超时或 ctx 取消时，ProbeFile 必须透传超时/取消错误，绝不吞错降级为魔数空壳并永久标为 "ready"。
func TestBatch2D_H20R0606_ProbeFileTimeoutDoesNotFallbackToReadyShell(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	fakeFFprobe := filepath.Join(tmpDir, "fake_ffprobe.sh")
	script := "#!/bin/sh\nsleep 2\n"
	if err := os.WriteFile(fakeFFprobe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mkvHead := append(
		[]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81, 0x01, 0x42, 0xF2, 0x81, 0x04},
		[]byte("matroskaV_MPEGH/ISO/HEVC")...,
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-40/104857600")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mkvHead)
	}))
	defer srv.Close()

	store := NewMemoryStore()
	prober := &MediaInfoProber{
		Store: store,
		CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:       srv.URL + "/movie.mkv",
				FileSize:  104857600,
				ExpiresAt: time.Now().Add(time.Hour),
			}, nil
		}},
		FFprobeBin:     fakeFFprobe,
		ProbeTimeout:   50 * time.Millisecond,
		CloudHeadBytes: 4096,
		HTTPClient:     srv.Client(),
	}

	rec := &domain.StrmRecord{
		StrmPath:     filepath.Join(tmpDir, "strm/TimeoutMovie.strm"),
		MediaRelPath: "Movies/TimeoutMovie.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_timeout_b2d",
		CloudPath:    "/media/Movies/TimeoutMovie.mkv",
		FileSize:     104857600,
	}

	mi, err := prober.BackfillCloudMediaInfo(ctx, rec)
	if err == nil || mi != nil {
		t.Fatalf("ffprobe 超时必须返回错误而不得返回空壳 MediaInfo: mi=%+v err=%v", mi, err)
	}
	stored, serr := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
	if serr != nil || stored == nil {
		t.Fatalf("读取缓存失败: stored=%+v err=%v", stored, serr)
	}
	if stored.ProbeStatus != "pending" {
		t.Fatalf("超时属于瞬时错误，期望状态保持 pending 待重试，实际=%q", stored.ProbeStatus)
	}
	if !prober.IsInProbeBackoff(rec) {
		t.Fatalf("超时失败后应进入内存退避冷却窗口")
	}
}

// TestBatch2D_H20R0608_ExpiredLinkHTTP401And403StayPendingWithBackoff 验证 H20-R06-08：
// MediaInfo 下载阶段 CDN 返回 HTTP 401/403（直链签名过期）应归类为瞬时错误，保持 pending 并进入退避冷却。
func TestBatch2D_H20R0608_ExpiredLinkHTTP401And403StayPendingWithBackoff(t *testing.T) {
	ctx := context.Background()
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte("expired direct link"))
			}))
			defer cdn.Close()

			store := NewMemoryStore()
			rec := &domain.StrmRecord{
				StrmPath:     filepath.Join(t.TempDir(), "m_auth.strm"),
				MediaRelPath: "Movies/MAuth.mkv",
				StorageSlug:  "u115",
				RemoteFileID: "fid_auth",
				PickCode:     "pc_auth",
				CloudPath:    "/media/MAuth.mkv",
				FileSize:     123456,
			}
			_ = store.UpsertStrmRecord(ctx, rec)

			prober := NewMediaInfoProber(store, &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				return &domain.CloudDirectLink{URL: cdn.URL, FileSize: 123456}, nil
			}})
			if _, perr := prober.BackfillCloudMediaInfo(ctx, rec); perr == nil {
				t.Fatalf("HTTP %d 期望返回错误", code)
			}
			mi, err := store.GetStrmMediaInfo(ctx, "u115", "pc_auth")
			if err != nil || mi == nil {
				t.Fatalf("读取缓存失败: mi=%+v err=%v", mi, err)
			}
			if mi.ProbeStatus != "pending" {
				t.Fatalf("HTTP %d 应保持 pending 以便刷新直链重试，实际=%q", code, mi.ProbeStatus)
			}
			if !prober.IsInProbeBackoff(rec) {
				t.Fatalf("HTTP %d 失败后应进入内存退避冷却", code)
			}
		})
	}
}
