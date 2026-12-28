package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDeleteRecorder struct {
	stubDownloaderBasicOnly
	seen []pluginsdk.DeleteTorrentRequest
}

func (s *stubDeleteRecorder) DeleteTorrent(_ context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	s.seen = append(s.seen, req)
	return true, "ok", nil
}

type stubGuardedDownloader struct {
	stubDeleteRecorder
}

func (*stubGuardedDownloader) GuardsDeleteByAddedOn() bool { return true }

func newIssue470Handler(t *testing.T, dl DownloaderGateway) (*Manager, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: dir, ConfigDir: dir}, Capabilities{Downloader: dl})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	perms := []string{pluginsdk.PermDownloaderWrite}
	registerBridgeTestPlugin(mgr, "SeedGuard", "tok-470", perms, perms)
	return mgr, mgr.buildHostBridgeHandler()
}

func postIssue470Delete(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/downloaders/delete", strings.NewReader(body))
	req.Header.Set(pluginsdk.HeaderPluginToken, "tok-470")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestIssue470_BridgeAdvertisesAndForwardsAddedOn(t *testing.T) {
	dl := &stubGuardedDownloader{}
	mgr, h := newIssue470Handler(t, dl)
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloaderDeleteGuard) {
		t.Fatalf("应宣告 %q，实际 %v", pluginsdk.HostFeatureDownloaderDeleteGuard, mgr.HostFeatures())
	}

	rec := postIssue470Delete(h, `{"downloader":"qb","hash":"abc","added_on":1700000000}`)
	var out pluginsdk.DeleteTorrentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || !out.Deleted {
		t.Fatalf("code=%d body=%s err=%v", rec.Code, rec.Body.String(), err)
	}
	if len(dl.seen) != 1 || dl.seen[0].AddedOn == nil || *dl.seen[0].AddedOn != 1700000000 {
		t.Fatalf("added_on 未透传至网关: %+v", dl.seen)
	}
}

func TestIssue470_BridgeRejectsAddedOnWithoutGuard(t *testing.T) {
	dl := &stubDeleteRecorder{}
	mgr, h := newIssue470Handler(t, dl)
	if slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloaderDeleteGuard) {
		t.Fatalf("网关不支持代际校验时不得宣告 %q", pluginsdk.HostFeatureDownloaderDeleteGuard)
	}

	if rec := postIssue470Delete(h, `{"downloader":"qb","hash":"abc","added_on":1700000000}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("期望 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if len(dl.seen) != 0 {
		t.Fatalf("拒绝时不得调用网关删除: %+v", dl.seen)
	}

	// 不带 added_on 的既有调用保持兼容
	if rec := postIssue470Delete(h, `{"downloader":"qb","hash":"abc"}`); rec.Code != http.StatusOK || len(dl.seen) != 1 {
		t.Fatalf("既有删种应兼容，实际 code=%d seen=%+v", rec.Code, dl.seen)
	}
}
