package cloudgdrive

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuth2_Transient403UserRateLimitBackoffRetriesAndSucceeds(t *testing.T) {
	var (
		listCalls  atomic.Int32
		initCalls  atomic.Int32
		chunkCalls atomic.Int32
	)

	payload := []byte(strings.Repeat("GDRIVE-BACKOFF-DATA-", 2048))
	sum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(sum[:])

	tmpDir := t.TempDir()
	localPath := filepath.Join(tmpDir, "episode.mkv")
	if err := os.WriteFile(localPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			// 查重前 2 次返回 403 userRateLimitExceeded，第 3 次成功
			if listCalls.Add(1) <= 2 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"User rate limit exceeded.","errors":[{"reason":"userRateLimitExceeded"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"files":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
			// 初始化会话前 2 次返回 403 userRateLimitExceeded，第 3 次返回 Location
			if initCalls.Add(1) <= 2 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"User rate limit exceeded.","errors":[{"reason":"userRateLimitExceeded"}]}}`))
				return
			}
			w.Header().Set("Location", srv.URL+"/upload/session/abc")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/upload/session/abc":
			_, _ = io.Copy(io.Discard, r.Body)
			// 分片上传前 2 次返回 403 userRateLimitExceeded，第 3 次成功完成
			if chunkCalls.Add(1) <= 2 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"User rate limit exceeded.","errors":[{"reason":"userRateLimitExceeded"}]}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "fid-ok-1",
				"name":        "episode.mkv",
				"size":        fmt.Sprintf("%d", len(payload)),
				"md5Checksum": wantMD5,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:     srv.URL,
		UploadBaseURL:  srv.URL,
		AllowAnyHost:   true,
		SessionDir:     tmpDir,
		APIQPS:         -1,
		UploadQPS:      -1,
		RetryBaseDelay: 5 * time.Millisecond,
		HTTPClient:     srv.Client(),
	})
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "valid-oauth-token",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
	})

	res, err := cli.UploadWithOptions(context.Background(), FileItem{FileID: "root", Path: "/"}, localPath, "episode.mkv", UploadOptions{})
	if err != nil {
		t.Fatalf("OAuth2 遇瞬时 403 userRateLimitExceeded 应退避重试成功，实际失败: %v", err)
	}
	if res.FileID != "fid-ok-1" || res.Size != int64(len(payload)) {
		t.Fatalf("上传结果异常: %+v", res)
	}
	if listCalls.Load() != 3 || initCalls.Load() != 3 || chunkCalls.Load() != 3 {
		t.Fatalf("期望三阶段均重试至第 3 次成功，实际 list=%d init=%d chunk=%d", listCalls.Load(), initCalls.Load(), chunkCalls.Load())
	}
}

func TestOAuth2_PermanentStorageQuotaExceededDoesNotRetryAndCancelAbortsBackoff(t *testing.T) {
	t.Run("storageQuotaExceeded_fast_fail_without_retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"The user's Drive storage quota has been exceeded.","errors":[{"reason":"storageQuotaExceeded"}]}}`))
		}))
		defer srv.Close()

		cli := NewClient(Config{
			APIBaseURL:     srv.URL,
			AllowAnyHost:   true,
			APIQPS:         -1,
			RetryBaseDelay: 5 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		cli.SyncCredential(Credential{
			AuthMode:    AuthModeOAuth2,
			AccessToken: "tok",
			TokenExpiry: time.Now().Add(time.Hour).Unix(),
		})

		err := cli.doAPIJSON(context.Background(), "api", http.MethodGet, "/drive/v3/files", nil, nil, nil)
		if err == nil {
			t.Fatal("storageQuotaExceeded 必须返回错误")
		}
		if calls.Load() != 1 {
			t.Fatalf("永久存储满 storageQuotaExceeded 不应盲目退避重试，期望 calls=1，实际=%d", calls.Load())
		}
	})

	t.Run("cancel_aborts_rate_limit_backoff_immediately", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"User rate limit exceeded.","errors":[{"reason":"userRateLimitExceeded"}]}}`))
		}))
		defer srv.Close()

		cli := NewClient(Config{
			APIBaseURL:     srv.URL,
			AllowAnyHost:   true,
			APIQPS:         -1,
			RetryBaseDelay: 5 * time.Second, // 故意设置长退避，验证取消时毫秒级退出
			HTTPClient:     srv.Client(),
		})
		cli.SyncCredential(Credential{
			AuthMode:    AuthModeOAuth2,
			AccessToken: "tok",
			TokenExpiry: time.Now().Add(time.Hour).Unix(),
		})

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := cli.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/files", nil, nil, nil)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("退避期间取消应立即返回 DeadlineExceeded，实际=%v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("取消退避响应过慢: %v", elapsed)
		}
	})
}
