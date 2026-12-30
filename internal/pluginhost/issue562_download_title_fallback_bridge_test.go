package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue562_DownloadAddedTitleFallbackCapabilityAndSanitize(t *testing.T) {
	t.Run("advertises_capability_in_host_features_and_endpoint", func(t *testing.T) {
		tmpDir := t.TempDir()
		mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
		if err != nil {
			t.Fatalf("NewManager failed: %v", err)
		}
		defer mgr.Shutdown(context.Background())

		if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureEventDownloadAddedTitleFallback) {
			t.Fatalf("HostFeatures() missing %q: %v", pluginsdk.HostFeatureEventDownloadAddedTitleFallback, mgr.HostFeatures())
		}

		const tok = "tok-issue562-cap"
		registerBridgeTestPlugin(mgr, "dl-tagger-562", tok, nil, nil)
		handler := mgr.buildHostBridgeHandler()

		req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("capabilities status=%d body=%s", rec.Code, rec.Body.String())
		}
		var capsResp pluginsdk.HostCapabilitiesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &capsResp); err != nil {
			t.Fatalf("unmarshal capabilities failed: %v", err)
		}
		if !capsResp.HasFeature(pluginsdk.HostFeatureEventDownloadAddedTitleFallback) {
			t.Fatalf("/host/v1/capabilities missing %q: %v", pluginsdk.HostFeatureEventDownloadAddedTitleFallback, capsResp.Features)
		}
	})

	t.Run("real_title_omits_title_is_fallback", func(t *testing.T) {
		clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash": "1111111111111111111111111111111111111562",
			"title":         "星际示例",
			"torrent_title": "Example.Space.Show.S01E01.1080p.WEB-DL",
		})
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"title_is_fallback"`) {
			t.Fatalf("real title must omit title_is_fallback: %s", string(raw))
		}
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Title != "星际示例" || dto.TitleIsFallback || dto.TorrentTitle != "Example.Space.Show.S01E01.1080p.WEB-DL" {
			t.Fatalf("unexpected dto: %+v", dto)
		}
	})

	t.Run("explicit_title_is_fallback_true_passthrough", func(t *testing.T) {
		clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash":     "2222222222222222222222222222222222222562",
			"title":             "Example Show",
			"title_is_fallback": true,
			"torrent_title":     "Example.Show.S01E01.1080p.WEB-DL",
		})
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"title_is_fallback":true`) {
			t.Fatalf("explicit title_is_fallback=true must be preserved: %s", string(raw))
		}
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Title != "Example Show" || !dto.TitleIsFallback || dto.TorrentTitle != "Example.Show.S01E01.1080p.WEB-DL" {
			t.Fatalf("unexpected dto: %+v", dto)
		}
	})

	t.Run("missing_title_falls_back_to_torrent_title_and_sets_flag_true", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload map[string]any
			want    string
		}{
			{
				name: "missing_title_uses_torrent_title",
				payload: map[string]any{
					"download_hash": "3333333333333333333333333333333333333562",
					"torrent_title": "Example.Show.S01E01.1080p.WEB-DL",
				},
				want: "Example.Show.S01E01.1080p.WEB-DL",
			},
			{
				name: "control_chars_title_uses_original_name",
				payload: map[string]any{
					"download_hash": "4444444444444444444444444444444444444562",
					"title":         "\x00\t\n ",
					"original_name": "Example.Show.S01E02.1080p.WEB-DL",
				},
				want: "Example.Show.S01E02.1080p.WEB-DL",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, tc.payload)
				raw, err := json.Marshal(clean)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(raw), `"title_is_fallback":true`) {
					t.Fatalf("torrent_title fallback must set title_is_fallback=true: %s", string(raw))
				}
				var dto pluginsdk.DownloadAddedEventData
				if err := json.Unmarshal(raw, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.Title != tc.want || dto.TorrentTitle != tc.want || !dto.TitleIsFallback {
					t.Fatalf("unexpected dto: %+v", dto)
				}
			})
		}
	})

	t.Run("title_year_only_or_all_empty_does_not_force_fallback", func(t *testing.T) {
		cleanYear, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash": "5555555555555555555555555555555555555562",
			"title_year":    "示例电影 (2026)",
		})
		rawYear, _ := json.Marshal(cleanYear)
		if strings.Contains(string(rawYear), `"title_is_fallback"`) {
			t.Fatalf("title_year fallback without torrent_title should not force title_is_fallback: %s", string(rawYear))
		}

		cleanEmpty, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash": "6666666666666666666666666666666666666562",
		})
		rawEmpty, _ := json.Marshal(cleanEmpty)
		if strings.Contains(string(rawEmpty), `"title_is_fallback"`) {
			t.Fatalf("all-empty title should omit title_is_fallback: %s", string(rawEmpty))
		}
	})

	t.Run("end_to_end_event_bus_delivery_preserves_title_is_fallback", func(t *testing.T) {
		mgr := newBatchH08Manager(t, nil)
		bus := &stubIssue366EventBus{}
		unsub := mgr.BindEventBus(bus)
		defer unsub()

		ch := make(chan string, 4)
		const token = "scoped-token-issue562"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/_internal/event" || r.Header.Get(pluginsdk.HeaderPluginToken) != token {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			body, _ := io.ReadAll(r.Body)
			ch <- string(body)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		mp := &managedPlugin{
			manifest: pluginsdk.Manifest{
				ID:      "DownloadTitleFallbackWatcher",
				Name:    "Download Title Fallback Watcher",
				Version: "1.0.0",
				Events:  []string{pluginsdk.EventDownloadAdded},
			},
			state:   StateRunning,
			enabled: true,
			runtime: newStubHTTPPluginRuntime(srv, token),
		}
		evCh, evCancel, evDone := mgr.startPluginEventWorker(mp)
		mp.eventCh = evCh
		mp.eventCancel = evCancel
		mp.eventDone = evDone
		defer func() {
			evCancel()
			<-evDone
		}()
		mgr.mu.Lock()
		mgr.plugins[mp.manifest.ID] = mp
		mgr.mu.Unlock()

		bus.Publish(context.Background(), domain.EventDownloadAdded, map[string]any{
			"download_hash":     "7777777777777777777777777777777777777562",
			"title":             "Example Show",
			"title_is_fallback": true,
			"torrent_title":     "Example.Show.S01E01.1080p.WEB-DL",
		})
		bus.Publish(context.Background(), domain.EventDownloadAdded, map[string]any{
			"download_hash": "8888888888888888888888888888888888888562",
			"title":         "真实剧集",
			"torrent_title": "Example.Show.S01E02.1080p.WEB-DL",
		})

		got := make([]string, 0, 2)
		for len(got) < 2 {
			select {
			case raw := <-ch:
				got = append(got, raw)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for delivered events, got=%d", len(got))
			}
		}
		if !strings.Contains(got[0], `"title_is_fallback":true`) || !strings.Contains(got[0], `"title":"Example Show"`) {
			t.Fatalf("first event should carry title_is_fallback=true: %s", got[0])
		}
		if strings.Contains(got[1], `"title_is_fallback"`) || !strings.Contains(got[1], `"title":"真实剧集"`) {
			t.Fatalf("second event should omit title_is_fallback: %s", got[1])
		}
	})
}
