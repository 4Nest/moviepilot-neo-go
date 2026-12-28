package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type phase2StubDirectoryGW struct {
	dirs []pluginsdk.DirectoryMapping
}

func (g *phase2StubDirectoryGW) ListDirectories(context.Context) ([]pluginsdk.DirectoryMapping, error) {
	return g.dirs, nil
}

type phase2StubSubGW struct {
	issue392BasicSubscribeGW
	updateCalled bool
	resolveFn    func(context.Context, pluginsdk.ResolveSubscribeMissingRequest) (*pluginsdk.ResolveSubscribeMissingResponse, error)
	evidenceFn   func(context.Context, int64) (*pluginsdk.SubscribeCandidateEvidenceResponse, error)
}

func (g *phase2StubSubGW) ResolveSubscribeMissing(ctx context.Context, req pluginsdk.ResolveSubscribeMissingRequest) (*pluginsdk.ResolveSubscribeMissingResponse, error) {
	if g.resolveFn != nil {
		return g.resolveFn(ctx, req)
	}
	return &pluginsdk.ResolveSubscribeMissingResponse{SubscribeID: req.SubscribeID, Type: "电视剧", LackEpisode: 1}, nil
}
func (g *phase2StubSubGW) GetSubscribe(_ context.Context, id int64) (*pluginsdk.SubscribeItem, error) {
	return &pluginsdk.SubscribeItem{ID: id, Name: "Stub Show", Type: "电视剧", BestVersionSatisfied: true}, nil
}
func (g *phase2StubSubGW) CreateSubscribe(_ context.Context, _ string, req pluginsdk.CreateSubscribeRequest) (*pluginsdk.CreateSubscribeResponse, error) {
	return &pluginsdk.CreateSubscribeResponse{Success: true, SubscribeID: 99, Subscribe: &pluginsdk.SubscribeItem{ID: 99, Name: req.Title}}, nil
}
func (g *phase2StubSubGW) UpdateSubscribe(_ context.Context, _ string, id int64, _ pluginsdk.UpdateSubscribeRequest) (*pluginsdk.UpdateSubscribeResponse, error) {
	g.updateCalled = true
	return &pluginsdk.UpdateSubscribeResponse{Success: true, Subscribe: &pluginsdk.SubscribeItem{ID: id, Name: "Updated"}}, nil
}
func (g *phase2StubSubGW) ForceSearchSubscribe(_ context.Context, _ string, id int64) (*pluginsdk.ForceSearchSubscribeResponse, error) {
	return &pluginsdk.ForceSearchSubscribeResponse{Success: true, SubscribeID: id, Status: "queued"}, nil
}
func (g *phase2StubSubGW) GetSubscribeDecisions(_ context.Context, id int64) (*pluginsdk.SubscribeDecisionsResponse, error) {
	return &pluginsdk.SubscribeDecisionsResponse{SubscribeID: id, Rounds: []pluginsdk.SubscribeDecisionRound{}}, nil
}
func (g *phase2StubSubGW) GetDefaultTVSubscribeConfig(_ context.Context) (*pluginsdk.DefaultTVSubscribeConfigResponse, error) {
	return &pluginsdk.DefaultTVSubscribeConfigResponse{Found: true, Config: map[string]any{"resolution": "1080p"}}, nil
}
func (g *phase2StubSubGW) ListSubscribeHistoryPage(_ context.Context, req pluginsdk.ListSubscribeHistoryRequest) (*pluginsdk.SubscribeHistoryPage, error) {
	return &pluginsdk.SubscribeHistoryPage{Items: []pluginsdk.SubscribeHistoryItem{}, Page: req.Page, Count: req.Count}, nil
}
func (g *phase2StubSubGW) ListSubscribeCandidateEvidence(ctx context.Context, id int64) (*pluginsdk.SubscribeCandidateEvidenceResponse, error) {
	if g.evidenceFn != nil {
		return g.evidenceFn(ctx, id)
	}
	return &pluginsdk.SubscribeCandidateEvidenceResponse{SubscribeID: id, Items: []pluginsdk.SubscribeCandidateEvidenceItem{}}, nil
}

type phase2StubTransferGW struct {
	deleteCalled bool
	lastReq      pluginsdk.DeleteTransferHistoryRequest
}

func (g *phase2StubTransferGW) ListTransferHistorySince(context.Context, int64, int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	return []pluginsdk.TransferHistoryEntry{}, false, nil
}
func (g *phase2StubTransferGW) ListTransferHistoryFiltered(_ context.Context, req pluginsdk.ListTransferHistoryRequest) (*pluginsdk.TransferHistoryPage, error) {
	return &pluginsdk.TransferHistoryPage{Items: []pluginsdk.TransferHistoryEntry{}, Page: req.Page, Count: req.Count}, nil
}
func (g *phase2StubTransferGW) GuardsTransferHistoryDelete() bool { return true }

func (g *phase2StubTransferGW) DeleteTransferHistory(_ context.Context, _ string, req pluginsdk.DeleteTransferHistoryRequest) (*pluginsdk.DeleteTransferHistoryResponse, error) {
	g.deleteCalled = true
	g.lastReq = req
	return &pluginsdk.DeleteTransferHistoryResponse{
		Success:       true,
		ID:            req.ID,
		RecordDeleted: true,
		SrcDeleted:    req.DeleteSrc,
		DestDeleted:   req.DeleteDest,
		StrmDeleted:   req.DeleteSTRM,
		EventEmitted:  req.DeleteSrc || req.DeleteDest,
	}, nil
}

type phase2StubMediaPresenceGW struct {
	resp *pluginsdk.MediaExistsResponse
	err  error
}

func (g *phase2StubMediaPresenceGW) CheckMediaExists(context.Context, pluginsdk.MediaExistsRequest) (*pluginsdk.MediaExistsResponse, error) {
	return g.resp, g.err
}

type phase2StubLastSearchGW struct {
	items []pluginsdk.LastSearchResultItem
}

func (g *phase2StubLastSearchGW) GetLastSearchResults(context.Context) (*pluginsdk.LastSearchResultsResponse, error) {
	return &pluginsdk.LastSearchResultsResponse{Items: g.items, Total: len(g.items)}, nil
}

func startPhase2BridgeTestServer(t *testing.T, cfgDir string, caps Capabilities, declared, granted []string) (string, string, *Manager, *issue392MemLogSink) {
	t.Helper()
	sink := &issue392MemLogSink{}
	caps.LogSink = sink
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(cfgDir, "plugins"),
		ConfigDir:  cfgDir,
	}, caps)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	token := "p2-test-token-0123456789"
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  1,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "Phase2TestPlugin",
			Version:     "1.0.0",
			Binary:      "bin/plugin",
			Permissions: declared,
		},
		grants: &PluginGrantRecord{
			PluginID: "Phase2TestPlugin",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins[mp.manifest.ID] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()

	sockDir, err := os.MkdirTemp("/tmp", "mp-ph-p2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "bridge.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: mgr.buildHostBridgeHandler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	return sockPath, token, mgr, sink
}

func doPhase2RawUDS(t *testing.T, sockPath, token, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	cli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	req, err := http.NewRequest(method, "http://plugin-host"+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, rawResp
}

func TestIssue387Phase2_BridgeAuthProtectedFieldsAndFeatures(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	_ = os.MkdirAll(cfgDir, 0o755)
	subGW := &phase2StubSubGW{}
	tfGW := &phase2StubTransferGW{}
	mpGW := &phase2StubMediaPresenceGW{
		resp: &pluginsdk.MediaExistsResponse{QueryFailed: true, QueryError: "emby timeout"},
	}

	sockPath, token, mgr, sink := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Subscribes:      subGW,
			TransferHistory: tfGW,
			MediaPresence:   mpGW,
			Directories:     &phase2StubDirectoryGW{},
			LastSearch: &phase2StubLastSearchGW{
				items: []pluginsdk.LastSearchResultItem{{
					Title:       "Sample.S01E01",
					Description: "https://private.example.test/dl?passkey=secret999 10.1.2.3",
					SiteName:    "SiteA",
				}},
			},
		},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite, pluginsdk.PermMediaServerRead, pluginsdk.PermTransferWrite},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite, pluginsdk.PermMediaServerRead, pluginsdk.PermTransferWrite},
	)

	// 1. 宿主特性探测宣告 Phase 2 特性
	features := mgr.HostFeatures()
	for _, want := range []string{
		pluginsdk.HostFeatureSubscribeResolveMissing,
		pluginsdk.HostFeatureSubscribeCRUD,
		pluginsdk.HostFeatureSubscribeCandidateEvidence,
		pluginsdk.HostFeatureStorageDelete,
		pluginsdk.HostFeatureTransferHistoryDelete,
		pluginsdk.HostFeatureHistoryRead,
	} {
		if !slices.Contains(features, want) {
			t.Fatalf("HostFeatures 缺少 %s，实际=%v", want, features)
		}
	}

	// 2. 401 无效 Token 拦截
	if code, _ := doPhase2RawUDS(t, sockPath, "invalid-token", http.MethodGet, "/host/v1/subscribes/10", nil); code != http.StatusUnauthorized {
		t.Fatalf("无效 token 应返回 401，实际 %d", code)
	}

	// 3. PUT /host/v1/subscribes/{id} 422 拦截受保护运行态字段与 username，绝不触达 Gateway
	code, raw := doPhase2RawUDS(t, sockPath, token, http.MethodPut, "/host/v1/subscribes/10", map[string]any{
		"username":           "attacker",
		"episode_priority":   map[string]int{"1": 9999},
		"completed_episodes": []int{1, 2},
		"note":               map[string]any{"missing_episodes": []int{3}},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("修改受保护字段必须返回 422，实际 %d body=%s", code, string(raw))
	}
	if subGW.updateCalled {
		t.Fatal("命中受保护字段时严禁调用底层 UpdateSubscribe")
	}
	for _, field := range []string{"username", "episode_priority", "completed_episodes", "note.missing_episodes"} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("422 响应应包含被拒字段 %q，实际=%s", field, string(raw))
		}
	}

	// 4. DeleteTransferHistory 权限矩阵：仅授 transfer:write 时允许删记录，但删源/目标文件必须 403（缺 storage:delete）
	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()
	if res, err := cli.DeleteTransferHistory(ctx, pluginsdk.DeleteTransferHistoryRequest{ID: 5}); err != nil || !res.RecordDeleted {
		t.Fatalf("仅删整理记录且具备 transfer:write 应成功: res=%+v err=%v", res, err)
	}
	if _, err := cli.DeleteTransferHistory(ctx, pluginsdk.DeleteTransferHistoryRequest{ID: 6, DeleteSrc: true}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("delete_src=true 但未授 storage:delete 必须返回 403 ErrForbidden，实际: %v", err)
	}
	if _, err := cli.DeleteTransferHistory(ctx, pluginsdk.DeleteTransferHistoryRequest{ID: 6, DeleteDest: true}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("delete_dest=true 但未授 storage:delete 必须返回 403 ErrForbidden，实际: %v", err)
	}

	// 5. CheckMediaExists 与 ResolveSubscribeMissing 在 raise_on_query_failure=true 返回 502
	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/media/exists", pluginsdk.MediaExistsRequest{
		Type:                "电影",
		TMDBID:              1,
		RaiseOnQueryFailure: true,
	}); code != http.StatusBadGateway {
		t.Fatalf("CheckMediaExists raise_on_query_failure=true 应返回 502，实际 %d", code)
	}
	subGW.resolveFn = func(context.Context, pluginsdk.ResolveSubscribeMissingRequest) (*pluginsdk.ResolveSubscribeMissingResponse, error) {
		return nil, fmt.Errorf("%w: emby unreachable", ErrLibraryQueryFailed)
	}
	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/subscribes/resolve-missing", pluginsdk.ResolveSubscribeMissingRequest{
		SubscribeID:         10,
		RaiseOnQueryFailure: true,
	}); code != http.StatusBadGateway {
		t.Fatalf("ResolveSubscribeMissing raise_on_query_failure=true 应返回 502，实际 %d", code)
	}

	// 6. GetLastSearchResults 与 CandidateEvidence 二次脱敏
	ls, err := cli.GetLastSearchResults(ctx)
	if err != nil || len(ls.Items) != 1 {
		t.Fatalf("GetLastSearchResults 失败: ls=%+v err=%v", ls, err)
	}
	if strings.Contains(ls.Items[0].Description, "secret999") || strings.Contains(ls.Items[0].Description, "10.1.2.3") {
		t.Fatalf("GetLastSearchResults 泄露敏感内容: %+v", ls.Items[0])
	}

	// 审计日志已记录 422 拦截
	logs := sink.snapshot()
	foundWarn := false
	for _, l := range logs {
		if l.Level == "WARN" && strings.Contains(l.Msg, "受保护订阅字段") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("期望写入受保护字段拦截 WARN 审计日志，实际=%+v", logs)
	}
}

func TestIssue387Phase2_StorageDeleteSecurityGuards(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	mediaRoot := filepath.Join(tmp, "media")
	outsideDir := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(filepath.Join(mediaRoot, "ShowA"), 0o755)
	_ = os.MkdirAll(outsideDir, 0o755)

	targetFile := filepath.Join(mediaRoot, "ShowA", "ep01.mkv")
	_ = os.WriteFile(targetFile, []byte("video"), 0o644)
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("keep"), 0o644)
	cfgFile := filepath.Join(cfgDir, "app.yaml")
	_ = os.WriteFile(cfgFile, []byte("keep"), 0o644)

	// 在授权根目录内构造指向外部文件的符号链接（测试符号链接逃逸防线）
	symlinkEscape := filepath.Join(mediaRoot, "ShowA", "escape.mkv")
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	dirGW := &phase2StubDirectoryGW{
		dirs: []pluginsdk.DirectoryMapping{{
			Name:           "lib",
			Storage:        "local",
			LibraryStorage: "local",
			LibraryPath:    mediaRoot,
		}},
	}

	// A. 仅授权 storage:write（无 storage:delete）必须被 403 拒绝
	sockNoDel, tokNoDel, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{Directories: dirGW},
		[]string{pluginsdk.PermStorageWrite},
		[]string{pluginsdk.PermStorageWrite},
	)
	cliNoDel := pluginsdk.NewHostClient(sockNoDel, tokNoDel)
	if _, err := cliNoDel.DeleteStorageFile(context.Background(), pluginsdk.DeleteStorageFileRequest{
		Storage: "local",
		Path:    targetFile,
	}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("仅具备 storage:write 时调用 DeleteStorageFile 必须返回 403，实际: %v", err)
	}

	// B. 显式授权 storage:delete 后，逐项校验路径安全防线
	sockPath, token, _, sink := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{Directories: dirGW},
		[]string{pluginsdk.PermStorageDelete},
		[]string{pluginsdk.PermStorageDelete},
	)
	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	blockedCases := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"nul", filepath.Join(mediaRoot, "ShowA\x00bad")},
		{"traversal", filepath.Join(mediaRoot, "ShowA", "..", "..", "outside", "secret.txt")},
		{"root", "/"},
		{"system_etc", "/etc/hosts"},
		{"config_dir", cfgFile},
		{"outside_root", outsideFile},
		{"allowed_root_itself", mediaRoot},
		{"symlink_escape", symlinkEscape},
	}
	for _, tc := range blockedCases {
		_, err := cli.DeleteStorageFile(ctx, pluginsdk.DeleteStorageFileRequest{Storage: "local", Path: tc.path})
		if err == nil || !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("用例 %s (%q) 应触发策略拦截 ErrPolicyBlocked，实际: %v", tc.name, tc.path, err)
		}
	}
	// 确认外部文件与配置文件完好无损
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("外部文件不应被删除: %v", err)
	}
	if _, err := os.Stat(cfgFile); err != nil {
		t.Fatalf("配置目录文件不应被删除: %v", err)
	}

	// C. 合法删除授权根目录内的普通文件
	res, err := cli.DeleteStorageFile(ctx, pluginsdk.DeleteStorageFileRequest{Storage: "local", Path: targetFile})
	if err != nil || !res.Deleted {
		t.Fatalf("合法删除文件失败: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(targetFile); !os.IsNotExist(err) {
		t.Fatalf("文件应已被删除，stat err=%v", err)
	}

	// D. 目录递归删除：非空且 recursive=false 被拒；错误 confirm_token 被拒；正确 confirm_token 成功删除
	showDir := filepath.Join(mediaRoot, "ShowB")
	_ = os.MkdirAll(showDir, 0o755)
	_ = os.WriteFile(filepath.Join(showDir, "child.mkv"), []byte("x"), 0o644)

	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:   "local",
		Path:      showDir,
		Recursive: false,
	}); code != http.StatusBadRequest {
		t.Fatalf("非空目录 recursive=false 应返回 400，实际 %d", code)
	}
	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:      "local",
		Path:         showDir,
		Recursive:    true,
		ConfirmToken: "wrong_token",
	}); code != http.StatusBadRequest {
		t.Fatalf("错误 confirm_token 应返回 400，实际 %d", code)
	}
	dirRes, err := cli.DeleteStorageDirectory(ctx, pluginsdk.DeleteStorageDirectoryRequest{
		Storage:      "local",
		Path:         showDir,
		Recursive:    true,
		ConfirmToken: pluginsdk.BuildStorageDeleteConfirmToken("local", showDir),
	})
	if err != nil || !dirRes.Deleted {
		t.Fatalf("合法递归删除目录失败: res=%+v err=%v", dirRes, err)
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("目录应已被删除，stat err=%v", err)
	}

	// 审计日志记录校验
	logs := sink.snapshot()
	foundDelAudit := false
	for _, l := range logs {
		if l.Fields["plugin_id"] == "Phase2TestPlugin" && l.Fields["result"] == "deleted" {
			foundDelAudit = true
			break
		}
	}
	if !foundDelAudit {
		t.Fatalf("缺少成功删除审计日志: %+v", logs)
	}
}
