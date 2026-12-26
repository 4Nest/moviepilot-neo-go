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

type batch3dPasskeyDownloaderGateway struct {
	snaps []pluginsdk.DownloaderSnapshot
}

func (g *batch3dPasskeyDownloaderGateway) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return g.snaps, nil
}

func (g *batch3dPasskeyDownloaderGateway) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return false, "", nil
}

func TestBatch3D_H20R0703_PluginDownloadersBridgeSanitizesTrackerPasskey(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://pt.example.com/announce?passkey=TESTSECRET123", "https://pt.example.com"},
		{"https://user:pass@pt.example.com:8443/deadbeef01/announce?authkey=XYZ#frag", "https://pt.example.com:8443"},
		{"udp://tracker.example.org:6969/announce?token=TK999", "udp://tracker.example.org:6969"},
		{"http://[2001:db8::1]:8080/announce?passkey=V6SEC", "http://[2001:db8::1]:8080"},
		{"tracker.example.net/announce?passkey=NOPREFIX", "tracker.example.net"},
		{"tracker.example.net:6969", "tracker.example.net:6969"},
		{"", ""},
		{"not a valid tracker passkey=LEAK", ""},
	}
	for _, tc := range cases {
		if got := SanitizePluginTrackerURL(tc.in); got != tc.want {
			t.Fatalf("SanitizePluginTrackerURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	const secretPK = "TEST_BRIDGE_PASSKEY_9988"
	const secretAuth = "TEST_AUTHKEY_7766"
	gw := &batch3dPasskeyDownloaderGateway{
		snaps: []pluginsdk.DownloaderSnapshot{
			{
				Name: "qb-main",
				Type: "qbittorrent",
				Torrents: []map[string]any{
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						"name":        "Demo.Movie.mkv",
						"tracker":     "https://pt.example.com:8443/secretpath/announce?passkey=" + secretPK + "&authkey=" + secretAuth,
						"tracker_msg": "Torrent not registered with this tracker",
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

	const token = "tok-batch3d-r0703"
	registerBridgeTestPlugin(mgr, "seedcleaner", token, []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})

	handler := mgr.buildHostBridgeHandler()
	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/downloaders", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, secret := range []string{secretPK, secretAuth, "secretpath", "announce"} {
		if strings.Contains(body, secret) {
			t.Fatalf("GET /host/v1/downloaders leaked %q in response: %s", secret, body)
		}
	}

	var parsed struct {
		Downloaders []pluginsdk.DownloaderSnapshot `json:"downloaders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if len(parsed.Downloaders) != 1 || len(parsed.Downloaders[0].Torrents) != 1 {
		t.Fatalf("unexpected snapshots: %+v", parsed.Downloaders)
	}
	gotTracker, _ := parsed.Downloaders[0].Torrents[0]["tracker"].(string)
	gotMsg, _ := parsed.Downloaders[0].Torrents[0]["tracker_msg"].(string)
	if gotTracker != "https://pt.example.com:8443" {
		t.Fatalf("expected sanitized tracker=https://pt.example.com:8443, got=%q", gotTracker)
	}
	if gotMsg != "Torrent not registered with this tracker" {
		t.Fatalf("expected tracker_msg preserved, got=%q", gotMsg)
	}
}
