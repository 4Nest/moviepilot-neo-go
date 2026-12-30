package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue627_PrimaryImageUploadErrorMappingAndReadImageRegression(t *testing.T) {
	ctx := context.Background()

	gw := &mockMediaServerLibraryFullGateway{
		mockMediaServerLibraryReadOnlyGateway: mockMediaServerLibraryReadOnlyGateway{
			imgData: bridgeSamplePNG,
			imgCT:   "image/png",
		},
	}
	mgr, cli, sink, token := newTestMediaServerLibraryManager(t, gw, nil,
		[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
		[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
	)
	handler := mgr.buildHostBridgeHandler()

	sendPrimaryUploadHTTP := func() (*httptest.ResponseRecorder, pluginsdk.APIResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/host/v1/mediaserver/servers/emby-1/libraries/lib-1/primary-image", bytes.NewReader(bridgeSampleJPEG))
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		req.Header.Set("Content-Type", "image/jpeg")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var resp pluginsdk.APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal bridge response failed: %v body=%s", err, rec.Body.String())
		}
		return rec, resp
	}

	t.Run("upstream_413_or_ErrMediaServerPrimaryImageTooLarge_returns_413_without_response_too_large", func(t *testing.T) {
		gw.uploadErr = ErrMediaServerPrimaryImageTooLarge

		rec, resp := sendPrimaryUploadHTTP()
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("HTTP status=%d, want 413 body=%s", rec.Code, rec.Body.String())
		}
		if resp.Code != "" {
			t.Fatalf("upload 413 APIResponse.Code=%q, want empty", resp.Code)
		}
		if strings.Contains(resp.Message, "8 MiB") || strings.Contains(resp.Message, "响应体") {
			t.Fatalf("upload 413 message must not mention 8 MiB response body: %q", resp.Message)
		}

		// SDK 联动验证
		_, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSampleJPEG, "image/jpeg")
		if err == nil {
			t.Fatal("expected error from HostClient, got nil")
		}
		if !pluginsdk.IsHostStatus(err, http.StatusRequestEntityTooLarge) {
			t.Fatalf("IsHostStatus(err, 413) should be true, got err=%v", err)
		}
		if pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("IsResponseTooLarge(err) must be false for upload 413, got err=%v", err)
		}
	})

	t.Run("upload_returning_ErrMediaServerImageTooLarge_maps_to_413_not_502_or_8MiB", func(t *testing.T) {
		gw.uploadErr = ErrMediaServerImageTooLarge

		rec, resp := sendPrimaryUploadHTTP()
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("HTTP status=%d, want 413 body=%s", rec.Code, rec.Body.String())
		}
		if resp.Code != "" {
			t.Fatalf("upload ErrMediaServerImageTooLarge APIResponse.Code=%q, want empty", resp.Code)
		}
		if strings.Contains(resp.Message, "8 MiB") || strings.Contains(resp.Message, "响应体") {
			t.Fatalf("upload error message must not say 8 MiB response body: %q", resp.Message)
		}

		_, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSampleJPEG, "image/jpeg")
		if !pluginsdk.IsHostStatus(err, http.StatusRequestEntityTooLarge) {
			t.Fatalf("IsHostStatus(err, 413) should be true, got err=%v", err)
		}
		if pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("IsResponseTooLarge(err) must be false, got err=%v", err)
		}
	})

	for _, upstreamCode := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("upstream_non_2xx_%d_returns_502_with_safe_status_code", upstreamCode), func(t *testing.T) {
			gw.uploadErr = &MediaServerUpstreamStatusError{StatusCode: upstreamCode}
			if !errors.Is(gw.uploadErr, ErrMediaServerUpstream) {
				t.Fatalf("MediaServerUpstreamStatusError should unwrap to ErrMediaServerUpstream")
			}

			rec, resp := sendPrimaryUploadHTTP()
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("HTTP status=%d, want 502 body=%s", rec.Code, rec.Body.String())
			}
			if resp.Code != "" {
				t.Fatalf("upstream %d APIResponse.Code=%q, want empty", upstreamCode, resp.Code)
			}
			wantTag := fmt.Sprintf("HTTP %d", upstreamCode)
			if !strings.Contains(resp.Message, wantTag) {
				t.Fatalf("message should contain %q, got=%q", wantTag, resp.Message)
			}

			_, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSampleJPEG, "image/jpeg")
			if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
				t.Fatalf("IsHostStatus(err, 502) should be true, got=%v", err)
			}
			if pluginsdk.IsHostStatus(err, http.StatusRequestEntityTooLarge) || pluginsdk.IsResponseTooLarge(err) {
				t.Fatalf("upstream %d must not look like 413 or response_too_large: %v", upstreamCode, err)
			}
			if !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("SDK error should contain %q, got=%v", wantTag, err)
			}
		})
	}

	t.Run("upstream_network_error_returns_502_without_leaking_url_or_secret", func(t *testing.T) {
		gw.uploadErr = fmt.Errorf("Post http://emby-secret.example.test:8096/emby/Items/lib-1?api_key=LEAK_KEY_627: dial tcp timeout")

		rec, resp := sendPrimaryUploadHTTP()
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("HTTP status=%d, want 502 body=%s", rec.Code, rec.Body.String())
		}
		if resp.Code != "" {
			t.Fatalf("network error APIResponse.Code=%q, want empty", resp.Code)
		}
		if resp.Message != "更新媒体库主封面失败" {
			t.Fatalf("network error message=%q, want generic safe message", resp.Message)
		}
		for _, forbidden := range []string{"emby-secret.example.test", "8096", "LEAK_KEY_627", "dial tcp"} {
			if strings.Contains(rec.Body.String(), forbidden) {
				t.Fatalf("bridge response leaked %q: %s", forbidden, rec.Body.String())
			}
		}
	})

	t.Run("read_item_image_over_8MiB_keeps_502_and_response_too_large", func(t *testing.T) {
		gw.imgData = nil
		gw.imgErr = ErrMediaServerImageTooLarge

		req := httptest.NewRequest(http.MethodGet, "/host/v1/mediaserver/servers/emby-1/items/item-1/image", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("read image >8MiB HTTP status=%d, want 502 body=%s", rec.Code, rec.Body.String())
		}
		var resp pluginsdk.APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if resp.Code != pluginsdk.HostErrorCodeResponseTooLarge {
			t.Fatalf("read image >8MiB Code=%q, want %q", resp.Code, pluginsdk.HostErrorCodeResponseTooLarge)
		}
		if !strings.Contains(resp.Message, "8 MiB") {
			t.Fatalf("read image >8MiB Message=%q, want 8 MiB text", resp.Message)
		}

		_, err := cli.GetMediaServerItemImage(ctx, "emby-1", "item-1", pluginsdk.MediaServerItemImageQuery{})
		if !pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("read image >8MiB IsResponseTooLarge should be true, got=%v", err)
		}
		if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("read image >8MiB IsHostStatus(502) should be true, got=%v", err)
		}
	})

	// 审计日志检查：包含 payload_too_large 与 upstream_http_500，且零泄露
	entries := sink.snapshot()
	var sawPayloadTooLarge, sawUpstreamHTTP500 bool
	for _, e := range entries {
		raw, _ := json.Marshal(e.fields)
		if strings.Contains(string(raw), "LEAK_KEY_627") || strings.Contains(string(raw), "emby-secret.example.test") {
			t.Fatalf("audit log leaked sensitive info: %s", string(raw))
		}
		if e.fields["result"] == "rejected" && e.fields["reason"] == "payload_too_large" {
			sawPayloadTooLarge = true
		}
		if e.fields["result"] == "error" && e.fields["reason"] == "upstream_http_500" {
			sawUpstreamHTTP500 = true
		}
	}
	if !sawPayloadTooLarge || !sawUpstreamHTTP500 {
		t.Fatalf("missing expected audit reasons: payload_too_large=%v upstream_http_500=%v", sawPayloadTooLarge, sawUpstreamHTTP500)
	}
}
