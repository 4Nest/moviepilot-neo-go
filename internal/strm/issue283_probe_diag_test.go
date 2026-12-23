package strm

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue283_BackfillCloudMediaInfo_ZeroFilledHeader(t *testing.T) {
	ctx := context.Background()
	const secretToken = "sig_secret_token_do_not_leak_987654"
	const secretQuery = "t=1890000000&k=" + secretToken

	cases := []struct {
		name      string
		payload   []byte
		wantHex   string
		wantBytes string
	}{
		{
			name:      "zero_filled_4096_bytes",
			payload:   make([]byte, 4096),
			wantHex:   strings.Repeat("00", 16),
			wantBytes: "bytes_read=4096",
		},
		{
			name:      "zero_filled_small_16_bytes",
			payload:   make([]byte, 16),
			wantHex:   strings.Repeat("00", 16),
			wantBytes: "bytes_read=16",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqCount atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqCount.Add(1)
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", "bytes 0-4095/104857600")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(tc.payload)
			}))
			defer srv.Close()

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			store := NewMemoryStore()
			prober := &MediaInfoProber{
				Store: store,
				CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					return &domain.CloudDirectLink{
						URL:       srv.URL + "/download/video.mkv?" + secretQuery,
						FileSize:  104857600,
						ExpiresAt: time.Now().Add(time.Hour),
					}, nil
				}},
				HTTPClient:     srv.Client(),
				CloudHeadBytes: 4096,
				Logger:         logger,
			}

			rec := &domain.StrmRecord{
				StorageSlug:  "u115",
				PickCode:     "pc_zero_" + tc.name,
				MediaRelPath: "Movies/Sample/ZeroHeader.mkv",
				FileSize:     104857600,
			}

			_, err := prober.BackfillCloudMediaInfo(ctx, rec)
			if err == nil {
				t.Fatalf("期望首段全零探测返回错误")
			}
			// 严禁追加多段 Range 请求消耗云盘 QPS
			if got := reqCount.Load(); got != 1 {
				t.Fatalf("首段全零应直接快速失败仅发 1 次请求，实际请求次数=%d", got)
			}

			errMsg := err.Error()
			for _, want := range []string{
				"远端文件首段全为零字节",
				"HTTP 206",
				"content_type=application/octet-stream",
				"content_range=bytes 0-4095/104857600",
				tc.wantBytes,
				"head_hex=" + tc.wantHex,
			} {
				if !strings.Contains(errMsg, want) {
					t.Fatalf("错误信息缺少 %q，实际=%q", want, errMsg)
				}
			}
			// 脱敏校验：错误文本与结构化日志均严禁泄露直链 URL 或签名 token
			for _, forbidden := range []string{srv.URL, secretToken, secretQuery} {
				if strings.Contains(errMsg, forbidden) {
					t.Fatalf("错误信息泄露敏感直链内容 %q: %q", forbidden, errMsg)
				}
				if strings.Contains(logBuf.String(), forbidden) {
					t.Fatalf("结构化日志泄露敏感直链内容 %q: %s", forbidden, logBuf.String())
				}
			}

			// 校验结构化日志携带脱敏诊断字段
			var logRec map[string]any
			if jerr := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &logRec); jerr != nil {
				t.Fatalf("解析结构化日志失败: %v raw=%s", jerr, logBuf.String())
			}
			if logRec["stage"] != "zero_filled_header" || logRec["head_hex"] != tc.wantHex || logRec["content_range"] != "bytes 0-4095/104857600" {
				t.Fatalf("结构化日志缺少脱敏诊断字段: %+v", logRec)
			}

			// 校验状态落库为 failed 且不进入瞬时退避窗
			stored, serr := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
			if serr != nil || stored == nil || stored.ProbeStatus != "failed" {
				t.Fatalf("首段全零应落库 failed，实际 stored=%+v err=%v", stored, serr)
			}
			if prober.IsInProbeBackoff(rec) {
				t.Fatalf("首段全零属于确定性失败，不应进入瞬时退避窗")
			}
		})
	}
}

func TestIssue283_BackfillCloudMediaInfo_NonVideoResponse(t *testing.T) {
	ctx := context.Background()
	const secretToken = "cdn_auth_token_secret_12345"

	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{
			name:        "html_error_page_200",
			status:      http.StatusOK,
			contentType: "text/html; charset=utf-8",
			body:        "<!DOCTYPE html><html><body>403 Forbidden</body></html>",
		},
		{
			name:        "json_error_body_206",
			status:      http.StatusPartialContent,
			contentType: "application/json",
			body:        `{"code":403,"message":"access denied"}`,
		},
		{
			name:        "xml_error_body_200",
			status:      http.StatusOK,
			contentType: "application/xml",
			body:        `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code></Error>`,
		},
		{
			name:        "plain_text_body_200",
			status:      http.StatusOK,
			contentType: "text/plain",
			body:        "rate limit exceeded by cdn edge",
		},
		{
			name:        "octet_stream_but_html_payload",
			status:      http.StatusPartialContent,
			contentType: "application/octet-stream",
			body:        "  \r\n<html><head><title>Blocked</title></head></html>",
		},
		{
			name:        "octet_stream_but_json_payload",
			status:      http.StatusPartialContent,
			contentType: "application/octet-stream",
			body:        `{"errno":990001,"error":"expired"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			store := NewMemoryStore()
			prober := &MediaInfoProber{
				Store: store,
				CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					return &domain.CloudDirectLink{
						URL:       srv.URL + "/edge/item.mkv?token=" + secretToken,
						FileSize:  2048,
						ExpiresAt: time.Now().Add(time.Hour),
					}, nil
				}},
				HTTPClient:     srv.Client(),
				CloudHeadBytes: 4096,
			}

			rec := &domain.StrmRecord{
				StorageSlug:  "u115",
				PickCode:     "pc_nonvideo_" + tc.name,
				MediaRelPath: "Movies/Sample/" + tc.name + ".mkv",
			}

			_, err := prober.BackfillCloudMediaInfo(ctx, rec)
			if err == nil {
				t.Fatalf("期望非视频响应体探测失败")
			}
			errMsg := err.Error()
			if !strings.Contains(errMsg, "远端返回非视频响应体") {
				t.Fatalf("应归类为非视频响应体，实际=%q", errMsg)
			}
			if !strings.Contains(errMsg, "bytes_read=") || !strings.Contains(errMsg, "head_hex=") {
				t.Fatalf("缺少 bytes_read 或 head_hex 脱敏摘要: %q", errMsg)
			}
			if strings.Contains(errMsg, srv.URL) || strings.Contains(errMsg, secretToken) {
				t.Fatalf("错误信息泄露直链 URL 或 token: %q", errMsg)
			}

			// 即使报错包含“风控拦截”提示语，也必须落库 failed 而非误归类为瞬时 pending
			stored, serr := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
			if serr != nil || stored == nil || stored.ProbeStatus != "failed" {
				t.Fatalf("非视频响应体应落库 failed，实际 stored=%+v err=%v", stored, serr)
			}
		})
	}
}

func TestIssue283_BackfillCloudMediaInfo_UnknownMagicAndValidMKVRecovery(t *testing.T) {
	ctx := context.Background()
	const secretToken = "sign_secret_recovery_42"

	unknownBytes := []byte{
		0xDE, 0xAD, 0xBE, 0xEF, 0x91, 0x82, 0x73, 0x64,
		0x55, 0x46, 0x37, 0x28, 0x19, 0xFA, 0xEB, 0xDC,
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
	}
	validMKVHead := append(
		[]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81, 0x01, 0x42, 0xF2, 0x81, 0x04},
		[]byte("matroskaV_MPEGH/ISO/HEVC")...,
	)

	var serveValid atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-127/52428800")
		w.WriteHeader(http.StatusPartialContent)
		if serveValid.Load() {
			_, _ = w.Write(validMKVHead)
			return
		}
		_, _ = w.Write(unknownBytes)
	}))
	defer srv.Close()

	store := NewMemoryStore()
	prober := &MediaInfoProber{
		Store: store,
		CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:       srv.URL + "/stream/test.mkv?sign=" + secretToken,
				FileSize:  52428800,
				ExpiresAt: time.Now().Add(time.Hour),
			}, nil
		}},
		HTTPClient:     srv.Client(),
		CloudHeadBytes: 4096,
	}

	rec := &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_mkv_recover",
		MediaRelPath: "Movies/Sample/Recover.mkv",
		FileSize:     52428800,
	}

	// 1. 首次返回未知随机字节：应归类为未识别到有效视频容器魔数头，并带 head_hex 摘要且无 URL 泄露
	_, err := prober.BackfillCloudMediaInfo(ctx, rec)
	if err == nil {
		t.Fatalf("未知魔数头应返回错误")
	}
	wantHeadHex := hex.EncodeToString(unknownBytes[:16])
	for _, want := range []string{"未识别到有效的视频容器魔数头", "HTTP 206", "bytes_read=24", "head_hex=" + wantHeadHex} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息缺少 %q，实际=%q", want, err.Error())
		}
	}
	if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("错误信息泄露直链 URL 或 token: %q", err.Error())
	}
	failedStored, _ := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
	if failedStored == nil || failedStored.ProbeStatus != "failed" || failedStored.LastError == "" {
		t.Fatalf("未知魔数头应落库 failed 且记录 last_error，实际=%+v", failedStored)
	}

	// 2. 切换为正常 MKV EBML 头再次探测：应成功更新为 ready 且清空旧错误
	serveValid.Store(true)
	info, err := prober.BackfillCloudMediaInfo(ctx, rec)
	if err != nil {
		t.Fatalf("正常 MKV EBML 头重探应成功，实际错误=%v", err)
	}
	if info.Container != "mkv" || info.ProbeStatus != "ready" || info.LastError != "" {
		t.Fatalf("重探成功结果异常: %+v", info)
	}
	readyStored, _ := store.GetStrmMediaInfo(ctx, "u115", MediaKeyForRecord(rec))
	if readyStored == nil || readyStored.ProbeStatus != "ready" || readyStored.LastError != "" {
		t.Fatalf("重探成功后缓存应刷新为 ready 且清空 last_error，实际=%+v", readyStored)
	}
}

func TestIssue283_SanitizeProbeHTTPErrorPreservesTransientWithoutURL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const secretToken = "top_secret_query_token_abc"
	store := NewMemoryStore()
	prober := &MediaInfoProber{
		Store: store,
		CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.invalid/file.mkv?token=" + secretToken,
				ExpiresAt: time.Now().Add(time.Hour),
			}, nil
		}},
		HTTPClient:     &http.Client{Timeout: time.Second},
		CloudHeadBytes: 1024,
	}
	rec := &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_canceled",
		MediaRelPath: "Movies/Sample/Canceled.mkv",
	}

	_, err := prober.BackfillCloudMediaInfo(ctx, rec)
	if err == nil {
		t.Fatalf("已取消 context 应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("脱敏后仍应保留 context.Canceled 错误链，实际=%v", err)
	}
	if strings.Contains(err.Error(), "cdn.example.invalid") || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("HTTP 错误不应泄露直链 URL 或 token: %q", err.Error())
	}
	stored, _ := store.GetStrmMediaInfo(context.Background(), "u115", MediaKeyForRecord(rec))
	if stored == nil || stored.ProbeStatus != "pending" {
		t.Fatalf("context.Canceled 瞬时错误应保持 pending，实际=%+v", stored)
	}
}

func TestIssue283_DetectVideoContainerMagic_WebMAndASF(t *testing.T) {
	webmHdr := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F}, []byte("webm")...)
	if got := detectVideoContainerMagic(webmHdr); got != "webm" {
		t.Fatalf("WebM 魔数识别失败，got=%q", got)
	}
	if got := detectVideoContainerMagic(asfHeaderMagic); got != "asf" {
		t.Fatalf("ASF 魔数识别失败，got=%q", got)
	}
}
