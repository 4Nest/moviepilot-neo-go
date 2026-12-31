package conformance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk/conformance"
)

func TestConformanceSuiteRealBinary(t *testing.T) {
	sdkRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	plugDir := t.TempDir()
	srcDir := t.TempDir()

	mainSrc := `package main

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type demo struct{}

func (d *demo) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "ConfDemo",
		Name:       "一致性演示插件",
		Version:    "1.0.0",
		Binary:     "confdemo",
		Events:     []string{pluginsdk.EventTransferComplete},
		HTTPProxy:  pluginsdk.HTTPProxySpec{Enabled: true},
	}
}

func (d *demo) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	if req.Reason != pluginsdk.InitReasonStartup {
		return &pluginsdk.InitResponse{OK: false, Message: "unexpected init reason: " + req.Reason}, nil
	}
	for _, feat := range []string{
		pluginsdk.HostFeatureNetFetchCookies,
		pluginsdk.HostFeatureNetFetchRedirectLocation,
	} {
		if !req.HasHostFeature(feat) {
			return &pluginsdk.InitResponse{OK: false, Message: "missing init host feature: " + feat}, nil
		}
	}
	caps, err := host.GetHostCapabilities(ctx)
	if err != nil {
		return &pluginsdk.InitResponse{OK: false, Message: "get capabilities failed: " + err.Error()}, nil
	}
	for _, feat := range []string{
		pluginsdk.HostFeatureNetFetchCookies,
		pluginsdk.HostFeatureNetFetchRedirectLocation,
	} {
		if !caps.HasFeature(feat) {
			return &pluginsdk.InitResponse{OK: false, Message: "missing capabilities feature: " + feat}, nil
		}
	}
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (d *demo) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(map[string]any{"ok": true})
}

func (d *demo) ServeProxyHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"echo": r.URL.Path})
}

func (d *demo) OnEvent(_ context.Context, _ pluginsdk.PluginEvent) error { return nil }
func (d *demo) Stop(_ context.Context) error                             { return nil }

func main() {
	_ = pluginsdk.Serve(&demo{})
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	goMod := "module confdemo\n\ngo 1.27\n\nrequire (\n\tgithub.com/4Nest/moviepilot-neo-go/pkg/pluginsdk v0.0.0\n\tgopkg.in/yaml.v3 v3.0.1 // indirect\n)\n\nreplace github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk => " + sdkRoot + "\n"
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	// 复制 go.sum 避免离线环境拉网
	if rawSum, err := os.ReadFile(filepath.Join(sdkRoot, "go.sum")); err == nil {
		_ = os.WriteFile(filepath.Join(srcDir, "go.sum"), rawSum, 0o644)
	}

	buildCmd := exec.Command("go", "build", "-o", filepath.Join(plugDir, "confdemo"), ".")
	buildCmd.Dir = srcDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("编译一致性测试插件失败: %v\n%s", err, string(out))
	}

	manifestYAML := `api_version: 1
runtime: binary
id: ConfDemo
name: 一致性演示插件
version: 1.0.0
min_core_version: 1.0.16
binary: confdemo
permissions:
  - kv:read
  - storage:read
events:
  - transfer.complete
http_proxy:
  enabled: true
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	report := conformance.Assert(t, plugDir, conformance.Options{CoreVersion: "v1.0.16"})
	if !report.Passed || len(report.PermissionRisks) != 2 {
		raw, _ := json.MarshalIndent(report, "", "  ")
		t.Fatalf("期望一致性测试全通过，实际:\n%s", string(raw))
	}
	// 验证不兼容正式版被捕获
	badRep, err := conformance.Run(context.Background(), plugDir, conformance.Options{CoreVersion: "v1.0.15", SkipProcess: true})
	if err != nil {
		t.Fatal(err)
	}
	if badRep.Passed {
		t.Fatalf("v1.0.15 不应通过 min_core_version 1.0.16 检查")
	}
	// 验证裸编译默认 CoreVersion("dev") 放行本地开发调试
	devRep, err := conformance.Run(context.Background(), plugDir, conformance.Options{SkipProcess: true})
	if err != nil {
		t.Fatal(err)
	}
	if !devRep.Passed {
		t.Fatalf("默认 CoreVersion=dev 应放行本地开发验证，实际失败: %+v", devRep.Checks)
	}
	_ = http.StatusOK
}
