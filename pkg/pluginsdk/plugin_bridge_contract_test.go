package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestHostClientAddTorrentSkipSystemTagsCapabilityGate 验证 SkipSystemTags 在旧宿主上 Fail-Closed：
// 未宣告 downloader.add.skip_system_tags.v1 时不得发出加种请求；新宿主则必须收到 skip_system_tags=true。
func TestHostClientAddTorrentSkipSystemTagsCapabilityGate(t *testing.T) {
	t.Run("old_host_fail_closed", func(t *testing.T) {
		var addCalled atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.HostCapabilitiesResponse{
				CoreVersion: "v1.0.0",
				APIVersion:  pluginsdk.CurrentAPIVersion,
				Features:    []string{pluginsdk.HostFeatureCapabilitiesEndpoint},
			})
		})
		mux.HandleFunc("/host/v1/downloaders/add", func(w http.ResponseWriter, r *http.Request) {
			addCalled.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		_, err := client.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
			Downloader:     "qb",
			Magnet:         "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
			SkipSystemTags: true,
		})
		if err == nil || !errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
			t.Fatalf("旧宿主应返回 ErrUnsupportedCapability，实际: %v", err)
		}
		if addCalled.Load() {
			t.Fatal("旧宿主未宣告能力时不应发出加种请求")
		}
	})

	t.Run("new_host_sends_skip_system_tags", func(t *testing.T) {
		var got pluginsdk.AddTorrentRequest
		var addCalled atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.HostCapabilitiesResponse{
				CoreVersion: "v1.0.0",
				APIVersion:  pluginsdk.CurrentAPIVersion,
				Features: []string{
					pluginsdk.HostFeatureCapabilitiesEndpoint,
					pluginsdk.HostFeatureDownloaderAddSkipSystemTags,
				},
			})
		})
		mux.HandleFunc("/host/v1/downloaders/add", func(w http.ResponseWriter, r *http.Request) {
			addCalled.Store(true)
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.AddTorrentResponse{Success: true, Downloader: "qb", Hash: "abc"})
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		resp, err := client.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
			Downloader:     "qb",
			Magnet:         "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
			SkipSystemTags: true,
		})
		if err != nil {
			t.Fatalf("新宿主加种失败: %v", err)
		}
		if resp == nil || !resp.Success {
			t.Fatalf("加种响应异常: %+v", resp)
		}
		if !addCalled.Load() || !got.SkipSystemTags {
			t.Fatalf("宿主应收到 skip_system_tags=true，实际请求: %+v", got)
		}
	})
}

// TestHostClientListDownloaderFiles 验证 downloader.files.v1 的请求透传、响应解析与老宿主 404 降级。
func TestHostClientListDownloaderFiles(t *testing.T) {
	t.Run("supported_host", func(t *testing.T) {
		var got pluginsdk.DownloaderFilesRequest
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/downloaders/files", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.DownloaderFilesResponse{
				Downloader: "qb",
				Hash:       "abcdef",
				Files:      []pluginsdk.DownloaderFileItem{{Index: 1, Name: "movie.mkv", Size: 1024}},
			})
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		resp, err := client.ListDownloaderFiles(context.Background(), " qb ", " abcdef ")
		if err != nil {
			t.Fatalf("ListDownloaderFiles 失败: %v", err)
		}
		if got.Downloader != "qb" || got.Hash != "abcdef" {
			t.Fatalf("请求参数未去空格透传: %+v", got)
		}
		if resp == nil || len(resp.Files) != 1 || resp.Files[0].Name != "movie.mkv" || resp.Files[0].Size != 1024 {
			t.Fatalf("响应解析异常: %+v", resp)
		}
	})

	t.Run("old_host_404_wrapped", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/downloaders/files", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		_, err := client.ListDownloaderFiles(context.Background(), "qb", "abcdef")
		if err == nil || !errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
			t.Fatalf("旧宿主应返回 ErrUnsupportedCapability，实际: %v", err)
		}
	})
}
