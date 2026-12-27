package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type phase3FullHookPlugin struct {
	manifest          Manifest
	returnErr         bool
	completionRes     SubscribeCompletionCheckResponse
	episodesRefresh   SubscribeEpisodesRefreshResponse
	resourceSelection ResourceSelectionResponse
	resourceSubmit    ResourceSubmitResponse
	resourceDownload  ResourceDownloadResponse
	transferIntercept TransferInterceptResponse
	pluginDataReset   PluginDataResetResponse
}

func (p *phase3FullHookPlugin) Manifest() Manifest { return p.manifest }
func (p *phase3FullHookPlugin) Init(_ context.Context, _ *HostClient, _ InitRequest) (*InitResponse, error) {
	return &InitResponse{OK: true, Enabled: true}, nil
}
func (p *phase3FullHookPlugin) HandleAction(_ context.Context, _ *ActionRequest) *ActionResponse {
	return OK(nil)
}
func (p *phase3FullHookPlugin) Stop(_ context.Context) error { return nil }

func (p *phase3FullHookPlugin) OnSubscribeCompletionCheck(_ context.Context, _ SubscribeCompletionCheckRequest) (SubscribeCompletionCheckResponse, error) {
	if p.returnErr {
		return SubscribeCompletionCheckResponse{}, errors.New("mock completion check err")
	}
	return p.completionRes, nil
}

func (p *phase3FullHookPlugin) OnSubscribeEpisodesRefresh(_ context.Context, _ SubscribeEpisodesRefreshRequest) (SubscribeEpisodesRefreshResponse, error) {
	if p.returnErr {
		return SubscribeEpisodesRefreshResponse{}, errors.New("mock episodes refresh err")
	}
	return p.episodesRefresh, nil
}

func (p *phase3FullHookPlugin) OnResourceSelection(_ context.Context, _ ResourceSelectionRequest) (ResourceSelectionResponse, error) {
	if p.returnErr {
		return ResourceSelectionResponse{}, errors.New("mock resource selection err")
	}
	return p.resourceSelection, nil
}

func (p *phase3FullHookPlugin) OnResourceSubmit(_ context.Context, _ ResourceSubmitRequest) (ResourceSubmitResponse, error) {
	if p.returnErr {
		return ResourceSubmitResponse{}, errors.New("mock resource submit err")
	}
	return p.resourceSubmit, nil
}

func (p *phase3FullHookPlugin) OnResourceDownload(_ context.Context, _ ResourceDownloadRequest) (ResourceDownloadResponse, error) {
	if p.returnErr {
		return ResourceDownloadResponse{}, errors.New("mock resource download err")
	}
	return p.resourceDownload, nil
}

func (p *phase3FullHookPlugin) OnTransferIntercept(_ context.Context, _ TransferInterceptRequest) (TransferInterceptResponse, error) {
	if p.returnErr {
		return TransferInterceptResponse{}, errors.New("mock transfer intercept err")
	}
	return p.transferIntercept, nil
}

func (p *phase3FullHookPlugin) OnPluginDataReset(_ context.Context, _ PluginDataResetRequest) (PluginDataResetResponse, error) {
	if p.returnErr {
		return PluginDataResetResponse{}, errors.New("mock plugin reset err")
	}
	return p.pluginDataReset, nil
}

func TestIssue387Phase3_KnownHooksAndServerRoutes(t *testing.T) {
	allHooks := []string{
		HookSubscribeCompletionCheck,
		HookSubscribeEpisodesRefresh,
		HookResourceSelection,
		HookResourceSubmit,
		HookResourceDownload,
		HookTransferIntercept,
		HookPluginDataReset,
	}
	for _, h := range allHooks {
		if !IsKnownHook(h) {
			t.Fatalf("Hook %q 必须已注册在 knownHooks 白名单中", h)
		}
	}

	rawManifest := []byte(`
api_version: 1
runtime: binary
id: Phase3HooksTest
name: Phase3 Hooks Test
version: 1.0.0
binary: bin/phase3
hooks:
  - subscribe.completion_check
  - subscribe.episodes_refresh
  - resource.selection
  - resource.submit
  - resource.download
  - transfer.intercept
  - plugin.data.reset
`)
	m, err := ParseManifest(rawManifest)
	if err != nil {
		t.Fatalf("解析包含 Phase 3 hooks 的 manifest 失败: %v", err)
	}
	if len(m.Hooks) != len(allHooks) {
		t.Fatalf("解析 hooks 数量不符: got=%d want=%d", len(m.Hooks), len(allHooks))
	}

	total24 := 24
	plug := &phase3FullHookPlugin{
		manifest: *m,
		completionRes: SubscribeCompletionCheckResponse{
			Cancel:    true,
			Source:    "Phase3HooksTest",
			Reason:    "still airing",
			NextState: "P",
		},
		episodesRefresh: SubscribeEpisodesRefreshResponse{
			Override:     true,
			TotalEpisode: &total24,
			Source:       "Phase3HooksTest",
			Reason:       "site evidence",
			LeaseHours:   12,
		},
		resourceSelection: ResourceSelectionResponse{
			RejectIDs:   map[string]string{"c2": "deleted fingerprint"},
			SelectedIDs: []string{"c3", "c1"},
			Source:      "Phase3HooksTest",
		},
		resourceSubmit: ResourceSubmitResponse{
			Cancel: true,
			Source: "Phase3HooksTest",
			Reason: "hash matched blacklist",
		},
		resourceDownload: ResourceDownloadResponse{
			Cancel:      false,
			MarkPending: true,
			Source:      "Phase3HooksTest",
			Reason:      "no hash pending",
		},
		transferIntercept: TransferInterceptResponse{
			Cancel: true,
			Source: "Phase3HooksTest",
			Reason: "await cleanup",
		},
		pluginDataReset: PluginDataResetResponse{
			OK:            true,
			Message:       "restored",
			RestoredCount: 3,
		},
	}

	// macOS Unix Socket 路径上限 104 字节，使用短临时目录避免超长测试名导致 bind 失败
	sockDir, err := os.MkdirTemp("/tmp", "mp-p3-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "p3.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeWithOptions(ctx, ServeOptions{
			PluginID:     m.ID,
			PluginSocket: sock,
			HostToken:    "phase3-tok",
		}, plug)
	}()

	cli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", sock)
			},
		},
	}
	ready := false
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		req.Header.Set(HeaderPluginToken, "phase3-tok")
		if resp, rerr := cli.Do(req); rerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("插件 UDS 服务未就绪")
	}

	postHook := func(path string, tok string, body any, dst any) int {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, "http://plugin"+path, bytes.NewReader(raw))
		if tok != "" {
			req.Header.Set(HeaderPluginToken, tok)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, rerr := cli.Do(req)
		if rerr != nil {
			t.Fatalf("POST %s 失败: %v", path, rerr)
		}
		defer resp.Body.Close()
		if dst != nil && resp.StatusCode == http.StatusOK {
			if derr := json.NewDecoder(resp.Body).Decode(dst); derr != nil {
				t.Fatalf("解码 %s 响应失败: %v", path, derr)
			}
		}
		return resp.StatusCode
	}

	endpoints := []string{
		"/_internal/hook/subscribe-completion-check",
		"/_internal/hook/subscribe-episodes-refresh",
		"/_internal/hook/resource-selection",
		"/_internal/hook/resource-submit",
		"/_internal/hook/resource-download",
		"/_internal/hook/transfer-intercept",
		"/_internal/hook/plugin-data-reset",
	}
	for _, ep := range endpoints {
		if code := postHook(ep, "", map[string]any{}, nil); code != http.StatusUnauthorized {
			t.Fatalf("%s 未带令牌期望 401，实际 %d", ep, code)
		}
	}

	var compResp SubscribeCompletionCheckResponse
	if code := postHook("/_internal/hook/subscribe-completion-check", "phase3-tok", SubscribeCompletionCheckRequest{
		Subscribe: SubscribeLifecycleEventData{SubscribeID: 10, Name: "Demo"},
	}, &compResp); code != http.StatusOK || !compResp.Cancel || compResp.NextState != "P" {
		t.Fatalf("completion_check 响应异常: code=%d resp=%+v", code, compResp)
	}

	var epResp SubscribeEpisodesRefreshResponse
	if code := postHook("/_internal/hook/subscribe-episodes-refresh", "phase3-tok", SubscribeEpisodesRefreshRequest{
		Subscribe: SubscribeLifecycleEventData{SubscribeID: 10}, TotalEpisode: 12,
	}, &epResp); code != http.StatusOK || !epResp.Override || epResp.TotalEpisode == nil || *epResp.TotalEpisode != 24 || epResp.LeaseHours != 12 {
		t.Fatalf("episodes_refresh 响应异常: code=%d resp=%+v", code, epResp)
	}

	var selResp ResourceSelectionResponse
	if code := postHook("/_internal/hook/resource-selection", "phase3-tok", ResourceSelectionRequest{
		Candidates: []ResourceSelectionCandidate{{CandidateID: "c1", Title: "A"}},
	}, &selResp); code != http.StatusOK || len(selResp.SelectedIDs) != 2 || selResp.RejectIDs["c2"] != "deleted fingerprint" {
		t.Fatalf("resource_selection 响应异常: code=%d resp=%+v", code, selResp)
	}

	var subResp ResourceSubmitResponse
	if code := postHook("/_internal/hook/resource-submit", "phase3-tok", ResourceSubmitRequest{
		SubscribeID: 10, InfoHash: "0123456789abcdef0123456789abcdef01234567",
	}, &subResp); code != http.StatusOK || !subResp.Cancel {
		t.Fatalf("resource_submit 响应异常: code=%d resp=%+v", code, subResp)
	}

	var dlResp ResourceDownloadResponse
	if code := postHook("/_internal/hook/resource-download", "phase3-tok", ResourceDownloadRequest{
		SubscribeID: 10, HasHash: false,
	}, &dlResp); code != http.StatusOK || dlResp.Cancel || !dlResp.MarkPending {
		t.Fatalf("resource_download 响应异常: code=%d resp=%+v", code, dlResp)
	}

	var tfResp TransferInterceptResponse
	if code := postHook("/_internal/hook/transfer-intercept", "phase3-tok", TransferInterceptRequest{
		Src: "/downloads/a.mkv", Dest: "/media/a.mkv",
	}, &tfResp); code != http.StatusOK || !tfResp.Cancel {
		t.Fatalf("transfer_intercept 响应异常: code=%d resp=%+v", code, tfResp)
	}

	var resetResp PluginDataResetResponse
	if code := postHook("/_internal/hook/plugin-data-reset", "phase3-tok", PluginDataResetRequest{
		PluginID: "Phase3HooksTest", ResetScope: "reset",
	}, &resetResp); code != http.StatusOK || !resetResp.OK || resetResp.RestoredCount != 3 {
		t.Fatalf("plugin_data_reset 响应异常: code=%d resp=%+v", code, resetResp)
	}

	// 插件处理器返回 error 时 SDK 应 fail-open 返回零值放行响应
	plug.returnErr = true
	compResp = SubscribeCompletionCheckResponse{Cancel: true}
	if code := postHook("/_internal/hook/subscribe-completion-check", "phase3-tok", SubscribeCompletionCheckRequest{}, &compResp); code != http.StatusOK || compResp.Cancel {
		t.Fatalf("handler 报错时 completion_check 应 fail-open 放行: code=%d resp=%+v", code, compResp)
	}
	subResp = ResourceSubmitResponse{Cancel: true}
	if code := postHook("/_internal/hook/resource-submit", "phase3-tok", ResourceSubmitRequest{}, &subResp); code != http.StatusOK || subResp.Cancel {
		t.Fatalf("handler 报错时 resource_submit 应 fail-open 放行: code=%d resp=%+v", code, subResp)
	}
	tfResp = TransferInterceptResponse{Cancel: true}
	if code := postHook("/_internal/hook/transfer-intercept", "phase3-tok", TransferInterceptRequest{}, &tfResp); code != http.StatusOK || tfResp.Cancel {
		t.Fatalf("handler 报错时 transfer_intercept 应 fail-open 放行: code=%d resp=%+v", code, tfResp)
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("ServeWithOptions 退出异常: %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("ServeWithOptions 未按期退出")
	}
}
