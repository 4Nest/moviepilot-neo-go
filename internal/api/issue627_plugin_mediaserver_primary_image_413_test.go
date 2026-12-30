package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue627_AdapterPrimaryImageErrorMappingAndReadImageRegression(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	const (
		apiKey       = "secret-api-key-627"
		upstreamLeak = "UPSTREAM_INTERNAL_SECRET_BODY_627"
	)

	var (
		uploadStatus    atomic.Int32
		uploadCloseConn atomic.Bool
		uploadCalls     atomic.Int32
	)
	uploadStatus.Store(http.StatusRequestEntityTooLarge)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-emby", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case r.URL.Path == "/emby/Users/u-emby/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-movies-1", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
				},
			})
		case r.URL.Path == "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case r.URL.Path == "/emby/Items/item-huge/Images/Primary":
			w.Header().Set("Content-Type", "image/png")
			buf := make([]byte, int(mediaserver.MaxItemImageBytes)+64)
			copy(buf, apiTestPNG)
			_, _ = w.Write(buf)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/lib-movies-1/Images/Primary":
			uploadCalls.Add(1)
			if uploadCloseConn.Load() {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, herr := hj.Hijack(); herr == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.WriteHeader(int(uploadStatus.Load()))
			_, _ = w.Write([]byte(upstreamLeak))
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{"id": "srv-emby-id", "name": "EmbyProd", "type": "emby", "enabled": true, "config": map[string]any{"host": embySrv.URL, "apikey": apiKey}},
	}); err != nil {
		t.Fatalf("SetConfig MediaServers failed: %v", err)
	}

	msMgr := mediaserver.NewManager(0, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "EmbyProd",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  apiKey,
		Enabled: true,
	}); err != nil {
		t.Fatalf("register emby failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:          database,
		MediaServer: msMgr,
	})
	writer, ok := caps.MediaServerLibrary.(pluginhost.MediaServerLibraryArtworkWriter)
	if !ok || writer == nil {
		t.Fatal("MediaServerLibrary should implement MediaServerLibraryArtworkWriter")
	}

	t.Run("upstream_413_maps_to_ErrMediaServerPrimaryImageTooLarge", func(t *testing.T) {
		uploadCloseConn.Store(false)
		uploadStatus.Store(http.StatusRequestEntityTooLarge)

		err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "lib-movies-1", apiTestPNG, "image/png")
		if !errors.Is(err, pluginhost.ErrMediaServerPrimaryImageTooLarge) {
			t.Fatalf("upstream 413 should map to ErrMediaServerPrimaryImageTooLarge, got=%v", err)
		}
		if errors.Is(err, pluginhost.ErrMediaServerImageTooLarge) || errors.Is(err, pluginhost.ErrMediaServerUpstream) {
			t.Fatalf("upstream 413 must not map to ErrMediaServerImageTooLarge or ErrMediaServerUpstream: %v", err)
		}
	})

	t.Run("local_ErrImageTooLarge_maps_to_ErrMediaServerPrimaryImageTooLarge", func(t *testing.T) {
		before := uploadCalls.Load()
		oversized := make([]byte, int(mediaserver.MaxLibraryPrimaryImageBytes)+1)
		copy(oversized, apiTestPNG)

		err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "lib-movies-1", oversized, "image/png")
		if !errors.Is(err, pluginhost.ErrMediaServerPrimaryImageTooLarge) {
			t.Fatalf("local >20MiB ErrImageTooLarge should map to ErrMediaServerPrimaryImageTooLarge, got=%v", err)
		}
		if errors.Is(err, pluginhost.ErrMediaServerImageTooLarge) {
			t.Fatalf("upload ErrImageTooLarge must never map to read-side ErrMediaServerImageTooLarge: %v", err)
		}
		if uploadCalls.Load() != before {
			t.Fatalf("oversized upload should not invoke upstream: before=%d after=%d", before, uploadCalls.Load())
		}
	})

	for _, code := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("upstream_%d_maps_to_MediaServerUpstreamStatusError", code), func(t *testing.T) {
			uploadCloseConn.Store(false)
			uploadStatus.Store(int32(code))

			err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "lib-movies-1", apiTestPNG, "image/png")
			var upstreamErr *pluginhost.MediaServerUpstreamStatusError
			if !errors.As(err, &upstreamErr) {
				t.Fatalf("upstream %d should map to *MediaServerUpstreamStatusError, got=%T (%v)", code, err, err)
			}
			if upstreamErr.StatusCode != code {
				t.Fatalf("upstreamErr.StatusCode=%d, want %d", upstreamErr.StatusCode, code)
			}
			if !errors.Is(err, pluginhost.ErrMediaServerUpstream) {
				t.Fatalf("upstream %d should unwrap to ErrMediaServerUpstream, got=%v", code, err)
			}
			if errors.Is(err, pluginhost.ErrMediaServerPrimaryImageTooLarge) || errors.Is(err, pluginhost.ErrMediaServerImageTooLarge) {
				t.Fatalf("upstream %d must not match image-too-large sentinels: %v", code, err)
			}
			for _, secret := range []string{upstreamLeak, apiKey, embySrv.URL} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("adapter error leaked sensitive value %q: %q", secret, err.Error())
				}
			}
		})
	}

	t.Run("upstream_network_failure_maps_to_sanitized_ErrMediaServerUpstream", func(t *testing.T) {
		uploadCloseConn.Store(true)
		defer uploadCloseConn.Store(false)

		err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "lib-movies-1", apiTestPNG, "image/png")
		if !errors.Is(err, pluginhost.ErrMediaServerUpstream) {
			t.Fatalf("network error should map to ErrMediaServerUpstream, got=%v", err)
		}
		var upstreamErr *pluginhost.MediaServerUpstreamStatusError
		if errors.As(err, &upstreamErr) {
			t.Fatalf("network error must not be *MediaServerUpstreamStatusError: %v", err)
		}
		for _, secret := range []string{embySrv.URL, apiKey, "127.0.0.1", "EOF"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("network error leaked sensitive detail %q: %q", secret, err.Error())
			}
		}
	})

	t.Run("read_item_image_over_8MiB_still_maps_to_ErrMediaServerImageTooLarge", func(t *testing.T) {
		_, _, err := caps.MediaServerLibrary.FetchMediaServerItemImage(ctx, "srv-emby-id", "item-huge", pluginsdk.MediaServerItemImageQuery{
			Type: "Primary",
		})
		if !errors.Is(err, pluginhost.ErrMediaServerImageTooLarge) {
			t.Fatalf("read image >8MiB should still return ErrMediaServerImageTooLarge, got=%v", err)
		}
		if errors.Is(err, pluginhost.ErrMediaServerPrimaryImageTooLarge) {
			t.Fatalf("read image >8MiB must not return ErrMediaServerPrimaryImageTooLarge, got=%v", err)
		}
	})
}
