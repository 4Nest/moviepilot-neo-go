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

func TestIssue462_HostBridgePreservesAndNormalizesInfoHashFields(t *testing.T) {
	const (
		secretPK      = "ISSUE462_SYNTH_PASSKEY_999"
		hybridV1      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa11"
		hybridV2Full  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb220123456789abcdef01234567"
		hybridV2Trunc = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb22"
		legacyHash    = "cccccccccccccccccccccccccccccccccccccc33"
	)

	gw := &batch3dPasskeyDownloaderGateway{
		snaps: []pluginsdk.DownloaderSnapshot{
			{
				Name: "qb-main",
				Type: "qbittorrent",
				Torrents: []map[string]any{
					{
						"hash":        hybridV2Trunc,
						"infohash_v1": " " + strings.ToUpper(hybridV1) + " ",
						"infohash_v2": " " + strings.ToUpper(hybridV2Full) + " ",
						"name":        "Hybrid.Movie.2026.2160p",
						"state":       "seeding",
						"tracker":     "https://tracker.example.test/announce?passkey=" + secretPK,
					},
					{
						"hash":        legacyHash,
						"infohash_v1": "   ",
						"infohash_v2": "",
						"name":        "Empty.Optional.Hashes.2026",
						"state":       "seeding",
					},
					{
						"hash":  "dddddddddddddddddddddddddddddddddddddd44",
						"name":  "Legacy.Without.V1V2.2026",
						"state": "paused",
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

	const token = "tok-issue462-bridge"
	registerBridgeTestPlugin(mgr, "torrenttransfer", token, []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})

	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/downloaders", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	mgr.buildHostBridgeHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretPK) {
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
	if rows[0]["hash"] != hybridV2Trunc || rows[0]["infohash_v1"] != hybridV1 || rows[0]["infohash_v2"] != hybridV2Full {
		t.Fatalf("row[0] hybrid hash normalization mismatch: %+v", rows[0])
	}
	if rows[0]["tracker"] != "https://tracker.example.test" {
		t.Fatalf("row[0] tracker not sanitized: %v", rows[0]["tracker"])
	}

	if _, exists := rows[1]["infohash_v1"]; exists {
		t.Fatalf("row[1] blank infohash_v1 should be stripped: %+v", rows[1])
	}
	if _, exists := rows[1]["infohash_v2"]; exists {
		t.Fatalf("row[1] empty infohash_v2 should be stripped: %+v", rows[1])
	}

	if _, exists := rows[2]["infohash_v1"]; exists {
		t.Fatalf("row[2] legacy row should not fabricate infohash_v1: %+v", rows[2])
	}
	if _, exists := rows[2]["infohash_v2"]; exists {
		t.Fatalf("row[2] legacy row should not fabricate infohash_v2: %+v", rows[2])
	}
}
