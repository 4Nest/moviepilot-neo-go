package mediaproxy

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestNeoWarp_GDriveProxyStream_RangeRetryAndZeroTokenLeak(t *testing.T) {
	payload := bytes.Repeat([]byte("GDRIVE-VIDEO-CHUNK"), 2048)
	var (
		authEpoch      atomic.Int32
		retryHookCalls atomic.Int32
	)
	authEpoch.Store(1)

	gdriveUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer stale-gd-token" {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-gd-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Set-Cookie", "GD_SECRET=1")
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		rng := r.Header.Get("Range")
		if rng != "" {
			var s, e int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &s, &e); err == nil && s >= 0 && s < len(payload) {
				if e >= len(payload) {
					e = len(payload) - 1
				}
				sub := payload[s : e+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(sub)))
				w.WriteHeader(http.StatusPartialContent)
				if r.Method != http.MethodHead {
					_, _ = w.Write(sub)
				}
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(payload)
		}
	}))
	defer gdriveUpstream.Close()

	embyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer embyUpstream.Close()

	const secret = "neowarp-gdrive-secret"
	proxy, err := NewProxy(Config{
		ListenAddr:     "127.0.0.1:0",
		ServerType:     "emby",
		UpstreamURL:    embyUpstream.URL,
		DefaultStorage: "u115",
		SigningSecret:  secret,
		CloudResolver: &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			tok := "stale-gd-token"
			if authEpoch.Load() >= 2 {
				tok = "fresh-gd-token"
			}
			return &domain.CloudDirectLink{
				URL:         gdriveUpstream.URL + "/download",
				ProxyStream: true,
				MimeType:    "video/mp4",
				ExpiresAt:   time.Now().Add(30 * time.Minute),
				Headers:     map[string]string{"Authorization": "Bearer " + tok},
			}, nil
		}},
		StreamHTTPClientProvider: func(_ context.Context, storageSlug string) (*http.Client, error) {
			if storageSlug != "gdrive" {
				return nil, fmt.Errorf("unexpected storage %s", storageSlug)
			}
			return gdriveUpstream.Client(), nil
		},
		StreamAuthRetryHook: func(_ context.Context, storageSlug string, statusCode int) bool {
			if storageSlug == "gdrive" && statusCode == http.StatusUnauthorized {
				retryHookCalls.Add(1)
				authEpoch.Store(2)
				return true
			}
			return false
		},
	})
	if err != nil {
		t.Fatalf("NewProxy failed: %v", err)
	}
	defer proxy.Close()

	sig, err := SignNeoSig(secret, NeoSigPayload{
		ItemID:        "9001",
		MediaSourceID: "ms-gd-1",
		StorageSlug:   "gdrive",
		RemoteFileID:  "gd-fid-stream-1",
		CloudPath:     "/Movies/Dune.mp4",
		FileSize:      int64(len(payload)),
		Container:     "mp4",
		ExpiresAt:     time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("SignNeoSig failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/9001/stream.mp4?MediaSourceId=ms-gd-1&neo_sig="+sig, nil)
	req.Header.Set("Range", "bytes=0-31")
	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, req)

	if rr.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !bytes.Equal(rr.Body.Bytes(), payload[:32]) {
		t.Fatalf("range bytes mismatch")
	}
	if rr.Header().Get("X-Neo-Warp-Mode") != "PROXY-STREAM" {
		t.Fatalf("expected X-Neo-Warp-Mode=PROXY-STREAM, got %q", rr.Header().Get("X-Neo-Warp-Mode"))
	}
	if rr.Header().Get("Location") != "" || rr.Header().Get("Authorization") != "" || rr.Header().Get("Set-Cookie") != "" {
		t.Fatalf("must not leak Location or sensitive headers: %+v", rr.Header())
	}
	if retryHookCalls.Load() != 1 {
		t.Fatalf("expected 1 retry hook call after initial 401, got %d", retryHookCalls.Load())
	}
}
