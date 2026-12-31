package strm

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestAuditRegression_GD11_HMACCollisionAndLegacyCompat 回归覆盖 GD-11：
// 1. 长度前缀 HMAC 杜绝含 '|' 路径伪造同存储跨文件签名；
// 2. 无 '|' 的历史存量 .strm 签名仍向后兼容。
func TestAuditRegression_GD11_HMACCollisionAndLegacyCompat(t *testing.T) {
	secret := "gd11-unit-secret"

	// 合法含 '|' 路径签名：storage="gdrive", fileID="", relPath="a|b.mkv"
	legitSig := SignRedirectParams(secret, "gdrive", "", "", "", "a|b.mkv")
	if !VerifyRedirectSignature(secret, legitSig, "gdrive", "", "", "", "a|b.mkv") {
		t.Fatal("legitimate pipe-containing relPath signature should verify")
	}
	// 攻击者重切分：把 "a" 放进 fileID、"b.mkv" 放进 relPath（旧裸 '|' 拼接会产生完全一致的签名！）
	if VerifyRedirectSignature(secret, legitSig, "gdrive", "", "", "a", "b.mkv") {
		t.Fatal("GD-11: HMAC pipe delimiter collision bypass MUST be rejected")
	}
	// 向后兼容：不含 '|' 的存量旧签名继续通过校验
	legacyPayload := "u115|pc123||fid456|/Movies/Demo.mkv"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(legacyPayload))
	legacySig := hex.EncodeToString(mac.Sum(nil))[:16]
	if !VerifyRedirectSignature(secret, legacySig, "u115", "pc123", "", "fid456", "/Movies/Demo.mkv") {
		t.Fatal("GD-11: legacy non-pipe signature must remain backward compatible")
	}
}

type gd18StubResolver struct {
	calls atomic.Int32
	url   string
}

func (r *gd18StubResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (r *gd18StubResolver) PrewarmDirectLink(_ context.Context, _ domain.CloudLinkRequest) error {
	return nil
}

func (r *gd18StubResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	n := r.calls.Add(1)
	tok := "Bearer stale-tok"
	if req.ForceRefresh || n >= 2 {
		tok = "Bearer fresh-tok"
	}
	return &domain.CloudDirectLink{
		URL:         r.url,
		ProxyStream: true,
		Headers:     map[string]string{"Authorization": tok},
		FileSize:    4096,
		ExpiresAt:   time.Now().Add(time.Hour),
	}, nil
}

// TestAuditRegression_GD18_MediaInfoAuthRetry 回归覆盖 GD-18：
// MediaInfoProber 遇 401/403 触发 StreamAuthRetryHookEx 并以 ForceRefresh 重解析直链重试成功。
func TestAuditRegression_GD18_MediaInfoAuthRetry(t *testing.T) {
	// 构造最小有效 MP4 魔数头（触发轻量头解析）
	mp4Bytes := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'}, bytes.Repeat([]byte{0x01}, 1024)...)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Header.Get("Authorization") != "Bearer fresh-tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mp4Bytes)
	}))
	defer srv.Close()

	resolver := &gd18StubResolver{url: srv.URL + "/video.mp4"}
	prober := NewMediaInfoProber(nil, resolver)
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""
	var gotFailedAuth string
	prober.StreamAuthRetryHookEx = func(_ context.Context, slug string, statusCode int, failedAuth string) bool {
		if slug == "gdrive" && statusCode == http.StatusForbidden {
			gotFailedAuth = failedAuth
			return true
		}
		return false
	}

	rec := &domain.StrmRecord{
		StorageSlug:  "gdrive",
		RemoteFileID: "f-mi-1",
		MediaRelPath: "Movies/Demo.mp4",
		FileSize:     int64(len(mp4Bytes)),
	}
	info, err := prober.backfillCloudMediaInfo(context.Background(), rec, false)
	if err != nil || info == nil || info.ProbeStatus != "ready" {
		t.Fatalf("GD-18: expected MediaInfo auth retry to succeed, info=%+v err=%v", info, err)
	}
	if gotFailedAuth != "Bearer stale-tok" || attempts.Load() != 2 {
		t.Fatalf("GD-18: expected 2 upstream attempts with failedAuth='Bearer stale-tok', got attempts=%d failedAuth=%q", attempts.Load(), gotFailedAuth)
	}
}

// TestAuditRegression_GD43_NormSyncSlugAlias 回归覆盖 GD-43：
// normSyncSlug 统一委托 canonicalSyncStorageSlug 收敛 GoogleDrive / gd 等别名。
func TestAuditRegression_GD43_NormSyncSlugAlias(t *testing.T) {
	for _, alias := range []string{"gdrive", "GoogleDrive", "google_drive", "google-drive", "gd", "谷歌云盘"} {
		if got := normSyncSlug(alias); got != "gdrive" {
			t.Fatalf("GD-43: normSyncSlug(%q) = %q, want gdrive", alias, got)
		}
	}
	if got := normSyncSlug(""); got != "u115" {
		t.Fatalf("GD-43: empty slug must default to u115, got %q", got)
	}
	// 验证 resolveSyncCleanScopes 对别名映射归属匹配一致
	tmpRoot := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmpRoot, "Movies"), 0o755)
	scanned := []SyncMapping{{StorageSlug: "GoogleDrive", CloudDir: "/Movies", StrmDir: tmpRoot, Enabled: true}}
	all := []SyncMapping{{StorageSlug: "gdrive", CloudDir: "/Movies", StrmDir: tmpRoot, Enabled: true}}
	_, reqStoreMatch := resolveSyncCleanScopes(tmpRoot, scanned, all, "/")
	if reqStoreMatch {
		t.Fatal("GD-43: GoogleDrive alias and canonical gdrive mapping must match same key without sibling mismatch")
	}
}
