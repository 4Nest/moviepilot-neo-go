package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestIssue591_MediaServerLibraryFeatureConstantsAndSDK(t *testing.T) {
	if HostFeatureMediaServerLibraryMedia != "mediaserver.library_media.v1" {
		t.Fatalf("unexpected HostFeatureMediaServerLibraryMedia: %q", HostFeatureMediaServerLibraryMedia)
	}
	if HostFeatureMediaServerLibraryArtworkWrite != "mediaserver.library_artwork.write.v1" {
		t.Fatalf("unexpected HostFeatureMediaServerLibraryArtworkWrite: %q", HostFeatureMediaServerLibraryArtworkWrite)
	}

	ctx := context.Background()
	const token = "sdk-test-token-591"
	samplePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x01, 0x02}

	t.Run("happy_path_all_5_endpoints", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/mediaserver/servers", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"servers": []MediaServerSummary{
					{ID: "s1", Name: "Emby", Type: "emby", Enabled: true},
				},
			})
		})
		mux.HandleFunc("/host/v1/mediaserver/servers/s1/libraries", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []MediaServerLibrary{
					{ID: "lib1", Name: "电影", CollectionType: "movies", Type: "CollectionFolder"},
				},
			})
		})
		mux.HandleFunc("/host/v1/mediaserver/servers/s1/libraries/lib1/items", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("limit") != "50" || r.URL.Query().Get("sort_by") != "DateCreated" {
				t.Errorf("unexpected query: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(MediaServerLibraryItemsResponse{
				LibraryID: "lib1",
				Total:     1,
				SortBy:    "DateCreated",
				Items: []MediaServerLibraryItem{
					{ID: "item1", Name: "Film", HasPrimary: true, PrimaryTag: "t1", BackdropCount: 2, BackdropTag: "b1"},
				},
			})
		})
		mux.HandleFunc("/host/v1/mediaserver/servers/s1/items/item1/image", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("type") != "Primary" || r.URL.Query().Get("tag") != "t1" || r.URL.Query().Get("max_width") != "600" {
				t.Errorf("unexpected image query: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_, _ = w.Write(samplePNG)
		})
		mux.HandleFunc("/host/v1/mediaserver/servers/s1/libraries/lib1/primary-image", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "image/png" {
				t.Errorf("unexpected upload req: method=%s ct=%q", r.Method, r.Header.Get("Content-Type"))
			}
			b, _ := io.ReadAll(r.Body)
			if !bytes.Equal(b, samplePNG) {
				t.Errorf("uploaded body mismatch")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(SetMediaServerLibraryPrimaryImageResponse{
				Success:     true,
				Server:      "s1",
				LibraryID:   "lib1",
				ContentType: "image/png",
				SizeBytes:   int64(len(b)),
			})
		})

		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()
		cli := NewHostClient(sockPath, token)

		srvs, err := cli.ListMediaServers(ctx)
		if err != nil || len(srvs) != 1 || srvs[0].ID != "s1" {
			t.Fatalf("ListMediaServers failed: %+v err=%v", srvs, err)
		}
		libs, err := cli.ListMediaServerLibraries(ctx, "s1")
		if err != nil || len(libs) != 1 || libs[0].CollectionType != "movies" {
			t.Fatalf("ListMediaServerLibraries failed: %+v err=%v", libs, err)
		}
		items, err := cli.ListMediaServerLibraryItems(ctx, "s1", "lib1", MediaServerLibraryItemsQuery{
			Limit:        50,
			IncludeTypes: []string{"Movie"},
			SortBy:       "DateCreated",
		})
		if err != nil || items.Total != 1 || len(items.Items) != 1 {
			t.Fatalf("ListMediaServerLibraryItems failed: %+v err=%v", items, err)
		}
		img, err := cli.GetMediaServerItemImage(ctx, "s1", "item1", MediaServerItemImageQuery{
			Type:     "Primary",
			Tag:      "t1",
			MaxWidth: 600,
		})
		if err != nil || img.ContentType != "image/png" || !bytes.Equal(img.Data, samplePNG) {
			t.Fatalf("GetMediaServerItemImage failed: %+v err=%v", img, err)
		}
		up, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "s1", "lib1", samplePNG, "image/png")
		if err != nil || !up.Success || up.SizeBytes != int64(len(samplePNG)) {
			t.Fatalf("SetMediaServerLibraryPrimaryImage failed: %+v err=%v", up, err)
		}
	})

	t.Run("legacy_host_404_405_501_wrap_unsupported_capability", func(t *testing.T) {
		for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusNotFound {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(status)
			})
			sockPath, cleanup := startMockHostUDS(t, mux)
			cli := NewHostClient(sockPath, token)

			if _, err := cli.ListMediaServers(ctx); !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("status=%d ListMediaServers expected ErrUnsupportedCapability, got=%v", status, err)
			}
			if _, err := cli.ListMediaServerLibraries(ctx, "s1"); !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("status=%d ListMediaServerLibraries expected ErrUnsupportedCapability, got=%v", status, err)
			}
			if _, err := cli.ListMediaServerLibraryItems(ctx, "s1", "lib1", MediaServerLibraryItemsQuery{}); !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("status=%d ListMediaServerLibraryItems expected ErrUnsupportedCapability, got=%v", status, err)
			}
			if _, err := cli.GetMediaServerItemImage(ctx, "s1", "item1", MediaServerItemImageQuery{}); !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("status=%d GetMediaServerItemImage expected ErrUnsupportedCapability, got=%v", status, err)
			}
			if _, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "s1", "lib1", samplePNG, "image/png"); !errors.Is(err, ErrUnsupportedCapability) {
				t.Fatalf("status=%d SetMediaServerLibraryPrimaryImage expected ErrUnsupportedCapability, got=%v", status, err)
			}
			cleanup()
		}
	})

	t.Run("business_404_not_misclassified_as_unsupported_capability", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/mediaserver/servers/missing/libraries", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "目标媒体服务器、媒体库或条目不存在"})
		})
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)
		_, err := cli.ListMediaServerLibraries(ctx, "missing")
		if err == nil {
			t.Fatal("expected error for missing server")
		}
		if errors.Is(err, ErrUnsupportedCapability) {
			t.Fatalf("business JSON 404 must NOT be wrapped as ErrUnsupportedCapability: %v", err)
		}
		if !IsHostStatus(err, http.StatusNotFound) {
			t.Fatalf("expected IsHostStatus(404), got=%v", err)
		}
	})
}
