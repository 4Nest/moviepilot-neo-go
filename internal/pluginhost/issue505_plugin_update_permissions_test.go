package pluginhost_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue505_PluginUpdatePermissionsDiffValidationAndPartialGrants(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	platformKey, err := pluginhost.CurrentPlatformKey()
	if err != nil {
		t.Skipf("当前平台不支持: %v", err)
	}

	offPub, offPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// 编译一个极简通用插件二进制，可在不同 manifest 版本间复用（v1.0.0 / v1.0.1 / v1.1.0）
	plugSrc := `package main

import (
	"context"
	"net/http"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type updatePermPlug struct {
	host *pluginsdk.HostClient
}

func (p *updatePermPlug) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     "binary",
		ID:          "UpdatePermDemo",
		Name:        "更新权限演示插件",
		Version:     "1.0.0",
		Binary:      "updateperm",
		Permissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove},
	}
}

func (p *updatePermPlug) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *updatePermPlug) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/ping":
		return pluginsdk.OK(map[string]any{"pong": true})
	case "/net-check":
		_, err := p.host.NetFetch(ctx, pluginsdk.NetFetchRequest{
			URL:    "http://127.0.0.1:1/unreachable",
			Method: http.MethodGet,
		})
		if err != nil {
			if strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "未声明") || strings.Contains(err.Error(), "未授权") {
				return pluginsdk.JSON(http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			}
			// 权限放行后命中 SSRF/连接失败，表明并非权限 403 拦截
			return pluginsdk.OK(map[string]any{"perm_allowed": true, "err": err.Error()})
		}
		return pluginsdk.OK(map[string]any{"perm_allowed": true})
	}
	return nil
}

func (p *updatePermPlug) Stop(_ context.Context) error { return nil }

func main() { _ = pluginsdk.Serve(&updatePermPlug{}) }
`
	// 引入 strings 包
	plugSrc = strings.Replace(plugSrc, `"net/http"`, "\"net/http\"\n\t\"strings\"", 1)

	artDir := t.TempDir()
	binPath := filepath.Join(artDir, "updateperm")
	buildTempGoPlugin(t, repoRoot, plugSrc, binPath)
	rawBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}

	makeArchive := func(ver string, perms []string) (string, string, int64) {
		var permsYAML strings.Builder
		for _, p := range perms {
			permsYAML.WriteString("  - ")
			permsYAML.WriteString(p)
			permsYAML.WriteByte('\n')
		}
		manifest := fmt.Sprintf(`api_version: 1
runtime: binary
id: UpdatePermDemo
name: 更新权限演示插件
version: %s
min_core_version: 1.0.15
binary: updateperm
permissions:
%s`, ver, permsYAML.String())
		out := filepath.Join(artDir, fmt.Sprintf("updateperm-%s.tar.gz", ver))
		sha := createTarGzFromFiles(t, out, map[string][]byte{
			"manifest.yaml": []byte(manifest),
			"updateperm":    rawBin,
		}, map[string]bool{"updateperm": true})
		st, _ := os.Stat(out)
		return out, sha, st.Size()
	}

	tar100, sha100, size100 := makeArchive("1.0.0", []string{pluginsdk.PermMetadataRead})
	tar101, sha101, size101 := makeArchive("1.0.1", []string{pluginsdk.PermMetadataRead})
	tar110, sha110, size110 := makeArchive("1.1.0", []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove})

	var activeVer atomic.Value
	activeVer.Store("1.0.0")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ver := activeVer.Load().(string)
		buildOfficialIndex := func() []byte {
			var (
				perms []string
				sha   string
				size  int64
				dlURL string
			)
			switch ver {
			case "1.0.0":
				perms = []string{pluginsdk.PermMetadataRead}
				sha, size, dlURL = sha100, size100, srv.URL+"/artifacts/1.0.0.tar.gz"
			case "1.0.1":
				perms = []string{pluginsdk.PermMetadataRead}
				sha, size, dlURL = sha101, size101, srv.URL+"/artifacts/1.0.1.tar.gz"
			default:
				perms = []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove}
				sha, size, dlURL = sha110, size110, srv.URL+"/artifacts/1.1.0.tar.gz"
			}
			idx := pluginsdk.RegistryIndex{
				SchemaVersion: 1,
				Name:          "Official Test Registry",
				UpdatedAt:     "2026-12-29T00:00:00Z",
				Plugins: []pluginsdk.RegistryPlugin{
					{
						ID:             "UpdatePermDemo",
						Name:           "更新权限演示插件",
						Version:        ver,
						APIVersion:     1,
						Runtime:        "binary",
						MinCoreVersion: "1.0.15",
						Permissions:    perms,
						Artifacts: map[string]pluginsdk.RegistryArtifact{
							platformKey: {URL: dlURL, SHA256: sha, Size: size},
						},
					},
				},
			}
			b, _ := json.Marshal(idx)
			return b
		}

		switch r.URL.Path {
		case "/official/registry.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(buildOfficialIndex())
		case "/official/registry.json.sig":
			raw := buildOfficialIndex()
			sig := ed25519.Sign(offPriv, raw)
			_, _ = w.Write([]byte(hex.EncodeToString(sig)))
		case "/artifacts/1.0.0.tar.gz":
			http.ServeFile(w, r, tar100)
		case "/artifacts/1.0.1.tar.gz":
			http.ServeFile(w, r, tar101)
		case "/artifacts/1.1.0.tar.gz":
			http.ServeFile(w, r, tar110)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	pluginsDir := filepath.Join(cfgDir, "plugins")
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                pluginsDir,
		ConfigDir:                 cfgDir,
		CoreVersion:               "1.0.16",
		Superuser:                 "admin",
		OfficialRegistryURL:       srv.URL + "/official/registry.json",
		OfficialPublicKey:         hex.EncodeToString(offPub),
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()

	// 1. 首次安装 v1.0.0（仅声明 metadata:read）
	det100, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "UpdatePermDemo",
		ConfirmedPermissions: []string{pluginsdk.PermMetadataRead},
		Actor:                "admin",
	})
	if err != nil {
		t.Fatalf("安装 v1.0.0 失败: %v", err)
	}
	if det100.GrantStatus != pluginhost.GrantStatusGranted {
		t.Fatalf("安装 v1.0.0 后应为 granted，实际 %s", det100.GrantStatus)
	}

	// 2. 无新增权限升级（v1.0.1 仅需 metadata:read）：Catalog 与 Inspect 均不得报告新增权限
	activeVer.Store("1.0.1")
	cat101, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("FetchCatalog v1.0.1 失败: %v", err)
	}
	if len(cat101.Plugins) != 1 || !cat101.Plugins[0].Upgradable {
		t.Fatalf("目录应发现 v1.0.1 可升级: %+v", cat101.Plugins)
	}
	if len(cat101.Plugins[0].AddedPermissions) != 0 || len(cat101.Plugins[0].AddedRisks) != 0 {
		t.Fatalf("无新增权限版本不得返回 added_permissions: %+v", cat101.Plugins[0])
	}
	if !reflect.DeepEqual(cat101.Plugins[0].CurrentGranted, []string{pluginsdk.PermMetadataRead}) {
		t.Fatalf("current_granted 不符: %+v", cat101.Plugins[0].CurrentGranted)
	}

	// 3. 新增权限版本（v1.1.0 新增 net:fetch + storage:move）：Catalog 与 Inspect 准确返回增量与中文说明
	activeVer.Store("1.1.0")
	cat110, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("FetchCatalog v1.1.0 失败: %v", err)
	}
	wantAdded := []string{pluginsdk.PermNetFetch, pluginsdk.PermStorageMove}
	if !reflect.DeepEqual(cat110.Plugins[0].AddedPermissions, wantAdded) {
		t.Fatalf("Catalog added_permissions 不符: got=%v want=%v", cat110.Plugins[0].AddedPermissions, wantAdded)
	}
	if len(cat110.Plugins[0].AddedRisks) != 2 || cat110.Plugins[0].AddedRisks[0].Label == "" || cat110.Plugins[0].AddedRisks[1].Label == "" {
		t.Fatalf("Catalog added_risks 应包含中文说明: %+v", cat110.Plugins[0].AddedRisks)
	}

	// 4. 越权/非法权限拦截：未声明权限与非法权限在默认模式与部分授权模式下均必须拒绝
	for _, allowPartial := range []bool{false, true} {
		if _, err := mgr.Install(ctx, pluginhost.InstallRequest{
			RegistryID:           "official",
			PluginID:             "UpdatePermDemo",
			ConfirmedPermissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove, pluginsdk.PermDownloaderWrite},
			AllowPartialGrants:   allowPartial,
		}); err == nil || !strings.Contains(err.Error(), "未在插件 manifest.yaml 中声明") {
			t.Fatalf("allowPartial=%v 提交未声明权限 downloader:write 必须拒绝，实际 err=%v", allowPartial, err)
		}
		if _, err := mgr.Install(ctx, pluginhost.InstallRequest{
			RegistryID:           "official",
			PluginID:             "UpdatePermDemo",
			ConfirmedPermissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove, "plugin:call:*"},
			AllowPartialGrants:   allowPartial,
		}); err == nil || !strings.Contains(err.Error(), "非法权限") {
			t.Fatalf("allowPartial=%v 提交非法通配符权限必须拒绝，实际 err=%v", allowPartial, err)
		}
	}

	// 5. 仅更新暂不授权新增权限（AllowPartialGrants=true，仅保留既有 metadata:read）：
	//    升级后版本为 1.1.0，但 net:fetch 与 storage:move 保留为 pending_grant，调用 /net-check 被 403 拦截
	detPartial, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "UpdatePermDemo",
		ConfirmedPermissions: []string{pluginsdk.PermMetadataRead},
		AllowPartialGrants:   true,
		Actor:                "admin",
	})
	if err != nil {
		t.Fatalf("部分授权升级至 v1.1.0 失败: %v", err)
	}
	if detPartial.Version != "1.1.0" || detPartial.GrantStatus != pluginhost.GrantStatusPendingGrant {
		t.Fatalf("部分授权升级后状态应为 v1.1.0 + pending_grant，实际: %+v", detPartial)
	}
	if !reflect.DeepEqual(detPartial.GrantedPermissions, []string{pluginsdk.PermMetadataRead}) {
		t.Fatalf("部分授权后已授权限应仅含 metadata:read，实际: %v", detPartial.GrantedPermissions)
	}
	if !reflect.DeepEqual(detPartial.PendingPermissions, wantAdded) {
		t.Fatalf("部分授权后待授权应为 %v，实际: %v", wantAdded, detPartial.PendingPermissions)
	}
	statusDenied, _, _, err := mgr.InvokeAction(ctx, "UpdatePermDemo", "/net-check", http.MethodGet, nil, nil)
	if err != nil || statusDenied != http.StatusForbidden {
		t.Fatalf("暂未授权 net:fetch 时调用 /net-check 必须 403，实际 status=%d err=%v", statusDenied, err)
	}

	// 6. 空子集部分授权（0 权限）验证持久化 JSON 为 [] 而非 null（PG17/SQLite JSON 数组类型安全）
	if _, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "UpdatePermDemo",
		ConfirmedPermissions: []string{},
		AllowPartialGrants:   true,
		Actor:                "admin",
	}); err != nil {
		t.Fatalf("空权限子集更新失败: %v", err)
	}
	grantRec, err := mgr.GetPluginGrants(ctx, "UpdatePermDemo")
	if err != nil {
		t.Fatalf("读取授权快照失败: %v", err)
	}
	rawJSON, err := json.Marshal(grantRec)
	if err != nil {
		t.Fatalf("序列化授权快照失败: %v", err)
	}
	if !strings.Contains(string(rawJSON), `"granted":[]`) {
		t.Fatalf("空授权快照必须序列化为 JSON 空数组 [] 而非 null: %s", string(rawJSON))
	}

	// 7. 确认授予新增权限（metadata:read + net:fetch + storage:move）升级/重装：立即生效不再 403
	detFull, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "UpdatePermDemo",
		ConfirmedPermissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermStorageMove},
		Actor:                "admin",
	})
	if err != nil {
		t.Fatalf("全量确认新增权限升级失败: %v", err)
	}
	if detFull.GrantStatus != pluginhost.GrantStatusGranted || len(detFull.PendingPermissions) != 0 {
		t.Fatalf("确认全部新增权限后应为 granted 且零待授权: %+v", detFull)
	}
	statusAllowed, _, _, err := mgr.InvokeAction(ctx, "UpdatePermDemo", "/net-check", http.MethodGet, nil, nil)
	if err != nil || statusAllowed != http.StatusOK {
		t.Fatalf("授予 net:fetch 后 /net-check 应不再返回 403，实际 status=%d err=%v", statusAllowed, err)
	}
}

func TestIssue505_StaleCatalogPermDoesNotBlockArchiveDeclaredNewPerm(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	platformKey, err := pluginhost.CurrentPlatformKey()
	if err != nil {
		t.Skipf("当前平台不支持: %v", err)
	}

	offPub, offPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	plugSrc := `package main

import (
	"context"
	"net/http"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type staleCatPlug struct {
	host *pluginsdk.HostClient
}

func (p *staleCatPlug) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     "binary",
		ID:          "StaleCatDemo",
		Name:        "滞后目录演示插件",
		Version:     "1.1.0",
		Binary:      "stalecat",
		Permissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch},
	}
}

func (p *staleCatPlug) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *staleCatPlug) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	if req.Action == "/net-check" {
		_, err := p.host.NetFetch(ctx, pluginsdk.NetFetchRequest{
			URL:    "http://127.0.0.1:1/unreachable",
			Method: http.MethodGet,
		})
		if err != nil && (strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "未声明") || strings.Contains(err.Error(), "未授权")) {
			return pluginsdk.JSON(http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		return pluginsdk.OK(map[string]any{"perm_allowed": true})
	}
	return nil
}

func (p *staleCatPlug) Stop(_ context.Context) error { return nil }

func main() { _ = pluginsdk.Serve(&staleCatPlug{}) }
`

	artDir := t.TempDir()
	binPath := filepath.Join(artDir, "stalecat")
	buildTempGoPlugin(t, repoRoot, plugSrc, binPath)
	rawBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}

	// 真实归档内 manifest.yaml 声明了 metadata:read + net:fetch，但目录索引 rp.Permissions 滞后仅列出 metadata:read
	tar110 := filepath.Join(artDir, "stalecat-1.1.0.tar.gz")
	sha110 := createTarGzFromFiles(t, tar110, map[string][]byte{
		"manifest.yaml": []byte(`api_version: 1
runtime: binary
id: StaleCatDemo
name: 滞后目录演示插件
version: 1.1.0
min_core_version: 1.0.15
binary: stalecat
permissions:
  - metadata:read
  - net:fetch
`),
		"stalecat": rawBin,
	}, map[string]bool{"stalecat": true})
	st110, _ := os.Stat(tar110)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buildIndex := func() []byte {
			idx := pluginsdk.RegistryIndex{
				SchemaVersion: 1,
				Name:          "Official Stale Catalog Registry",
				UpdatedAt:     "2026-12-29T01:00:00Z",
				Plugins: []pluginsdk.RegistryPlugin{
					{
						ID:             "StaleCatDemo",
						Name:           "滞后目录演示插件",
						Version:        "1.1.0",
						APIVersion:     1,
						Runtime:        "binary",
						MinCoreVersion: "1.0.15",
						// 模拟滞后目录：未列出归档新增的 net:fetch
						Permissions: []string{pluginsdk.PermMetadataRead},
						Artifacts: map[string]pluginsdk.RegistryArtifact{
							platformKey: {
								URL:    srv.URL + "/artifacts/1.1.0.tar.gz",
								SHA256: sha110,
								Size:   st110.Size(),
							},
						},
					},
				},
			}
			b, _ := json.Marshal(idx)
			return b
		}
		switch r.URL.Path {
		case "/official/registry.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(buildIndex())
		case "/official/registry.json.sig":
			raw := buildIndex()
			sig := ed25519.Sign(offPriv, raw)
			_, _ = w.Write([]byte(hex.EncodeToString(sig)))
		case "/artifacts/1.1.0.tar.gz":
			http.ServeFile(w, r, tar110)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                filepath.Join(cfgDir, "plugins"),
		ConfigDir:                 cfgDir,
		CoreVersion:               "1.0.16",
		Superuser:                 "admin",
		OfficialRegistryURL:       srv.URL + "/official/registry.json",
		OfficialPublicKey:         hex.EncodeToString(offPub),
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()

	// 1. 提交真实归档未声明的权限 downloader:write，解包后权威校验仍必须拒绝
	if _, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "StaleCatDemo",
		ConfirmedPermissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch, pluginsdk.PermDownloaderWrite},
		Actor:                "admin",
	}); err == nil || !strings.Contains(err.Error(), "未在插件 manifest.yaml 中声明") {
		t.Fatalf("提交真实归档未声明的 downloader:write 必须被拒绝，实际 err=%v", err)
	}

	// 2. 提交真实归档声明的 ["metadata:read", "net:fetch"]，即使目录索引滞后未列出 net:fetch 也必须安装并授权成功
	det, err := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID:           "official",
		PluginID:             "StaleCatDemo",
		ConfirmedPermissions: []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch},
		Actor:                "admin",
	})
	if err != nil {
		t.Fatalf("滞后目录但真实归档声明 net:fetch 时提交确认权限应安装成功，实际失败: %v", err)
	}
	if det.GrantStatus != pluginhost.GrantStatusGranted {
		t.Fatalf("安装后应为 granted，实际: %+v", det)
	}
	wantGranted := []string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch}
	if !reflect.DeepEqual(det.GrantedPermissions, wantGranted) {
		t.Fatalf("已授权限应为 %v，实际: %v", wantGranted, det.GrantedPermissions)
	}
	statusOK, _, _, err := mgr.InvokeAction(ctx, "StaleCatDemo", "/net-check", http.MethodGet, nil, nil)
	if err != nil || statusOK != http.StatusOK {
		t.Fatalf("授权 net:fetch 后 /net-check 应放行，实际 status=%d err=%v", statusOK, err)
	}
}
