package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue416_HostBridgePreservesSnapshotStateFieldsAndSanitizesTracker(t *testing.T) {
	const secretPK = "ISSUE416_TEST_PASSKEY_XYZ"
	gw := &batch3dPasskeyDownloaderGateway{
		snaps: []pluginsdk.DownloaderSnapshot{
			{
				Name: "qb-main",
				Type: "qbittorrent",
				Torrents: []map[string]any{
					{
						"hash":          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01",
						"name":          "Queued.Movie.2026.mkv",
						"state":         "downloading",
						"raw_state":     " queuedDL ",
						"completed":     false,
						"queue_waiting": true,
						"tracker":       "https://pt.example.com/announce?passkey=" + secretPK,
						"tracker_msg":   "",
					},
					{
						"hash":          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02",
						"name":          "Stalled.Seed.2026.mkv",
						"state":         "stalled",
						"raw_state":     "stalledUP",
						"completed":     true,
						"queue_waiting": false,
						"tracker":       "https://tracker.example.org:8443/secret/announce?authkey=" + secretPK,
						"tracker_msg":   "Unregistered torrent",
					},
					{
						// 模拟旧宿主或最小快照（不含新字段），确认兼容无异常
						"hash":  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa03",
						"name":  "Legacy.Minimal.2026.mkv",
						"state": "seeding",
					},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	const token = "tok-issue416-bridge"
	registerBridgeTestPlugin(mgr, "subassistant", token, []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})

	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/downloaders", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	mgr.buildHostBridgeHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretPK) || strings.Contains(rec.Body.String(), "/secret/announce") {
		t.Fatalf("GET /host/v1/downloaders leaked tracker secret: %s", rec.Body.String())
	}

	var parsed struct {
		Downloaders []pluginsdk.DownloaderSnapshot `json:"downloaders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if len(parsed.Downloaders) != 1 || len(parsed.Downloaders[0].Torrents) != 3 {
		t.Fatalf("unexpected response shape: %+v", parsed.Downloaders)
	}

	rows := parsed.Downloaders[0].Torrents
	if rows[0]["state"] != "downloading" || rows[0]["raw_state"] != "queuedDL" || rows[0]["completed"] != false || rows[0]["queue_waiting"] != true {
		t.Fatalf("row[0] mismatch: %+v", rows[0])
	}
	if rows[0]["tracker"] != "https://pt.example.com" {
		t.Fatalf("row[0] tracker not sanitized: %v", rows[0]["tracker"])
	}

	if rows[1]["state"] != "stalled" || rows[1]["raw_state"] != "stalledUP" || rows[1]["completed"] != true || rows[1]["queue_waiting"] != false {
		t.Fatalf("row[1] mismatch: %+v", rows[1])
	}
	if rows[1]["tracker"] != "https://tracker.example.org:8443" {
		t.Fatalf("row[1] tracker not sanitized: %v", rows[1]["tracker"])
	}

	if rows[2]["state"] != "seeding" {
		t.Fatalf("row[2] legacy state mismatch: %+v", rows[2])
	}
	if _, exists := rows[2]["raw_state"]; exists {
		t.Fatalf("row[2] legacy snapshot should not fabricate raw_state: %+v", rows[2])
	}
}
