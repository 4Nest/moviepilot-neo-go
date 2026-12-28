package pluginhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type issue488CapturedLog struct {
	Scope  string
	Level  string
	Msg    string
	Fields map[string]any
}

type issue488LogSink struct {
	mu      sync.Mutex
	entries []issue488CapturedLog
}

func (c *issue488LogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	c.entries = append(c.entries, issue488CapturedLog{
		Scope:  scope,
		Level:  level,
		Msg:    msg,
		Fields: cp,
	})
}

func (c *issue488LogSink) snapshot() []issue488CapturedLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]issue488CapturedLog, len(c.entries))
	copy(out, c.entries)
	return out
}

func (c *issue488LogSink) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

func writeValidNeoPluginManifest(t *testing.T, dir, id, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "api_version: 1\n" +
		"runtime: binary\n" +
		"id: " + id + "\n" +
		"name: " + name + "\n" +
		"version: 1.0.0\n" +
		"binary: ./plugin-bin\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertNoHostPathLeak(t *testing.T, text string, forbiddenPaths ...string) {
	t.Helper()
	for _, p := range forbiddenPaths {
		if p == "" {
			continue
		}
		if strings.Contains(text, p) {
			t.Fatalf("诊断或日志泄露了宿主机路径 %q: %s", p, text)
		}
		if realP, err := filepath.EvalSymlinks(p); err == nil && realP != "" && strings.Contains(text, realP) {
			t.Fatalf("诊断或日志泄露了宿主机真实路径 %q: %s", realP, text)
		}
	}
}

func TestDiscoverReportsIncompatibleMissingAndInvalidPluginDirectories(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	pluginsDir := filepath.Join(tmpRoot, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 合法 Neo-Go 插件
	writeValidNeoPluginManifest(t, filepath.Join(pluginsDir, "ValidBinaryPlug"), "ValidBinaryPlug", "Valid Binary Plugin")

	// 2. 不兼容生态目录：含 manifest.json（api_version: 2, Python entrypoint, frontend_module）
	incompatDir := filepath.Join(pluginsDir, "LegacyScriptPlug")
	if err := os.MkdirAll(incompatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	incompatJSON := `{
  "id": "legacy_script_plug",
  "name": "Legacy Script Plugin",
  "api_version": 2,
  "runtime": "python",
  "entrypoint": "main:ScriptPlugin",
  "frontend_module": "ui/panel.js"
}`
	if err := os.WriteFile(filepath.Join(incompatDir, "manifest.json"), []byte(incompatJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. 缺少 manifest.yaml 且无 manifest.json 的空/畸形目录
	emptyDir := filepath.Join(pluginsDir, "EmptyMalformedDir")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 4. manifest.yaml 存在但 YAML 语法错误
	badSyntaxDir := filepath.Join(pluginsDir, "BrokenSyntaxPlug")
	if err := os.MkdirAll(badSyntaxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badSyntaxDir, "manifest.yaml"), []byte("api_version: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. manifest.yaml 存在但 Manifest.Validate() 失败（例如用户将 v2 脚本清单直接改名为 manifest.yaml）
	badContractDir := filepath.Join(pluginsDir, "InvalidContractPlug")
	if err := os.MkdirAll(badContractDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badContractYAML := "api_version: 2\nruntime: python\nid: InvalidContractPlug\nversion: 1.0.0\nentrypoint: plugin.py\nfrontend_module: dist/index.js\n"
	if err := os.WriteFile(filepath.Join(badContractDir, "manifest.yaml"), []byte(badContractYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 6. 常规应静默忽略的目录与文件：隐藏目录、普通文件、宿主自用目录
	for _, ignored := range []string{".git", ".DS_Store", ".staging-123", "plugin_data", "plugin_tmp", "plugin_backups", "__pycache__"} {
		if err := os.MkdirAll(filepath.Join(pluginsDir, ignored), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pluginsDir, "README.txt"), []byte("host note"), 0o644); err != nil {
		t.Fatal(err)
	}

	sink := &issue488LogSink{}
	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpRoot,
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	manifests, err := mgr.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}

	// 仅合法 Neo-Go 插件被发现加载
	if len(manifests) != 1 || manifests[0].ID != "ValidBinaryPlug" {
		t.Fatalf("期望仅加载 ValidBinaryPlug，实际: %+v", manifests)
	}

	diags := mgr.ListDiscoveryDiagnostics()
	if len(diags) != 4 {
		t.Fatalf("期望产出 4 条诊断（不含隐藏/宿主目录与普通文件），实际 %d: %+v", len(diags), diags)
	}

	byDir := make(map[string]DiscoveryDiagnostic, len(diags))
	for _, d := range diags {
		byDir[d.Directory] = d
		rawDiag, _ := json.Marshal(d)
		assertNoHostPathLeak(t, string(rawDiag), tmpRoot, pluginsDir)
	}

	// 校验不兼容 manifest.json 目录诊断
	inc, ok := byDir["LegacyScriptPlug"]
	if !ok {
		t.Fatalf("缺少 LegacyScriptPlug 诊断: %+v", diags)
	}
	if inc.Code != DiagnosticCodeIncompatibleManifest {
		t.Fatalf("期望 code=%s，实际=%s", DiagnosticCodeIncompatibleManifest, inc.Code)
	}
	if !strings.Contains(inc.Expected, "manifest.yaml") || !strings.Contains(inc.Expected, "API v1") {
		t.Fatalf("expected 应明确指出 manifest.yaml 与 Plugin API v1，实际: %q", inc.Expected)
	}
	for _, wantSig := range []string{"manifest.json", "api_version=2", "python_entrypoint", "frontend_module"} {
		if !slices.Contains(inc.Detected, wantSig) {
			t.Fatalf("detected 应包含 %q，实际: %v", wantSig, inc.Detected)
		}
	}
	if !strings.Contains(inc.Reason, "manifest.json") || !strings.Contains(inc.Reason, "manifest.yaml") {
		t.Fatalf("reason 应同时指出检测到 manifest.json 与需要 manifest.yaml，实际: %q", inc.Reason)
	}

	// 校验缺少 manifest.yaml 的空目录诊断
	emp, ok := byDir["EmptyMalformedDir"]
	if !ok {
		t.Fatalf("缺少 EmptyMalformedDir 诊断: %+v", diags)
	}
	if emp.Code != DiagnosticCodeMissingManifest {
		t.Fatalf("期望 code=%s，实际=%s", DiagnosticCodeMissingManifest, emp.Code)
	}
	if !strings.Contains(emp.Reason, "manifest.yaml") {
		t.Fatalf("reason 应指出缺少 manifest.yaml，实际: %q", emp.Reason)
	}

	// 校验 YAML 语法损坏目录诊断
	bs, ok := byDir["BrokenSyntaxPlug"]
	if !ok {
		t.Fatalf("缺少 BrokenSyntaxPlug 诊断: %+v", diags)
	}
	if bs.Code != DiagnosticCodeInvalidManifest {
		t.Fatalf("期望 code=%s，实际=%s", DiagnosticCodeInvalidManifest, bs.Code)
	}
	if !strings.Contains(bs.Reason, "manifest.yaml") {
		t.Fatalf("reason 应说明 manifest.yaml 解析失败，实际: %q", bs.Reason)
	}

	// 校验 Validate() 失败目录诊断
	bc, ok := byDir["InvalidContractPlug"]
	if !ok {
		t.Fatalf("缺少 InvalidContractPlug 诊断: %+v", diags)
	}
	if bc.Code != DiagnosticCodeInvalidManifest {
		t.Fatalf("期望 code=%s，实际=%s", DiagnosticCodeInvalidManifest, bc.Code)
	}
	if !strings.Contains(bc.Reason, "api_version") {
		t.Fatalf("reason 应包含 Validate 失败原因（api_version），实际: %q", bc.Reason)
	}
	if !slices.Contains(bc.Detected, "api_version=2") || !slices.Contains(bc.Detected, "python_entrypoint") {
		t.Fatalf("detected 应补充提取不兼容特征，实际: %v", bc.Detected)
	}

	// 校验结构化 WARN 日志已输出且无宿主机绝对路径、无忽略目录误报
	logs := sink.snapshot()
	warnDirs := make(map[string]bool)
	for _, entry := range logs {
		if entry.Scope != "plugin" {
			continue
		}
		rawLog, _ := json.Marshal(entry)
		assertNoHostPathLeak(t, string(rawLog), tmpRoot, pluginsDir)
		if entry.Level == "WARN" {
			if d, ok := entry.Fields["dir"].(string); ok {
				warnDirs[d] = true
			}
		}
	}
	for _, wantDir := range []string{"LegacyScriptPlug", "EmptyMalformedDir", "BrokenSyntaxPlug", "InvalidContractPlug"} {
		if !warnDirs[wantDir] {
			t.Fatalf("未在结构化 WARN 日志中记录目录 %q，实际日志: %+v", wantDir, logs)
		}
	}
	for _, ignored := range []string{".git", ".DS_Store", ".staging-123", "plugin_data", "plugin_tmp", "plugin_backups", "__pycache__", "README.txt", "ValidBinaryPlug"} {
		if warnDirs[ignored] {
			t.Fatalf("不应为 %q 输出告警日志", ignored)
		}
	}

	// 移除不兼容与异常目录后再次 Discover，旧诊断必须被彻底清除且正常插件不受影响
	for _, rmDir := range []string{incompatDir, emptyDir, badSyntaxDir, badContractDir} {
		if err := os.RemoveAll(rmDir); err != nil {
			t.Fatal(err)
		}
	}
	sink.reset()

	manifests2, err := mgr.Discover(ctx)
	if err != nil {
		t.Fatalf("第二次 Discover 失败: %v", err)
	}
	if len(manifests2) != 1 || manifests2[0].ID != "ValidBinaryPlug" {
		t.Fatalf("清理异常目录后合法插件仍应保留，实际: %+v", manifests2)
	}
	if got := mgr.ListDiscoveryDiagnostics(); len(got) != 0 {
		t.Fatalf("清理异常目录后诊断应清空，实际残留: %+v", got)
	}
}

func TestDiscoverBlocksSymlinkEscapeAndOversizedManifests(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	pluginsDir := filepath.Join(tmpRoot, "plugins")
	outsideDir := filepath.Join(tmpRoot, "outside-secret")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	secretSentinel := "OUTSIDE_SECRET_SENTINEL_987654"
	outsideJSON := filepath.Join(outsideDir, "secret.json")
	if err := os.WriteFile(outsideJSON, []byte(`{"api_version":99,"entrypoint":"`+secretSentinel+`.py","frontend_module":"`+secretSentinel+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideYAML := filepath.Join(outsideDir, "secret.yaml")
	if err := os.WriteFile(outsideYAML, []byte("api_version: 99\nid: "+secretSentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. manifest.json 为指向插件目录外部的 symlink
	symJSONDir := filepath.Join(pluginsDir, "SymlinkJSONPlug")
	if err := os.MkdirAll(symJSONDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideJSON, filepath.Join(symJSONDir, "manifest.json")); err != nil {
		t.Fatal(err)
	}

	// 2. manifest.yaml 为指向插件目录外部的 symlink
	symYAMLDir := filepath.Join(pluginsDir, "SymlinkYAMLPlug")
	if err := os.MkdirAll(symYAMLDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideYAML, filepath.Join(symYAMLDir, "manifest.yaml")); err != nil {
		t.Fatal(err)
	}

	// 3. 插件目录本身是指向外部目录的 symlink
	if err := os.Symlink(outsideDir, filepath.Join(pluginsDir, "SymlinkOutsideDir")); err != nil {
		t.Fatal(err)
	}

	// 4. 超大 manifest.json（> 64 KiB），确认限流拦截且不 OOM
	hugeJSONDir := filepath.Join(pluginsDir, "OversizedJSONPlug")
	if err := os.MkdirAll(hugeJSONDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hugePayload := `{"api_version":2,"pad":"` + strings.Repeat("A", 128*1024) + `","tail":"` + secretSentinel + `"}`
	if err := os.WriteFile(filepath.Join(hugeJSONDir, "manifest.json"), []byte(hugePayload), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. 超大 manifest.yaml（> 256 KiB），确认限流拦截且不 OOM
	hugeYAMLDir := filepath.Join(pluginsDir, "OversizedYAMLPlug")
	if err := os.MkdirAll(hugeYAMLDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hugeYAML := "api_version: 1\n# " + strings.Repeat("B", 300*1024) + "\n"
	if err := os.WriteFile(filepath.Join(hugeYAMLDir, "manifest.yaml"), []byte(hugeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sink := &issue488LogSink{}
	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpRoot,
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	manifests, err := mgr.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if len(manifests) != 0 {
		t.Fatalf("不安全与超大目录不应加载任何插件，实际: %+v", manifests)
	}

	diags := mgr.ListDiscoveryDiagnostics()
	if len(diags) != 5 {
		t.Fatalf("期望 5 条诊断，实际 %d: %+v", len(diags), diags)
	}

	byDir := make(map[string]DiscoveryDiagnostic, len(diags))
	for _, d := range diags {
		byDir[d.Directory] = d
		raw, _ := json.Marshal(d)
		s := string(raw)
		if strings.Contains(s, secretSentinel) {
			t.Fatalf("诊断泄露了外部或被截断文件内容: %s", s)
		}
		assertNoHostPathLeak(t, s, tmpRoot, pluginsDir, outsideDir)
	}

	if byDir["SymlinkJSONPlug"].Code != DiagnosticCodeManifestUnsafePath {
		t.Fatalf("SymlinkJSONPlug 期望 %s，实际 %+v", DiagnosticCodeManifestUnsafePath, byDir["SymlinkJSONPlug"])
	}
	if byDir["SymlinkYAMLPlug"].Code != DiagnosticCodeManifestUnsafePath {
		t.Fatalf("SymlinkYAMLPlug 期望 %s，实际 %+v", DiagnosticCodeManifestUnsafePath, byDir["SymlinkYAMLPlug"])
	}
	if byDir["SymlinkOutsideDir"].Code != DiagnosticCodeManifestUnsafePath {
		t.Fatalf("SymlinkOutsideDir 期望 %s，实际 %+v", DiagnosticCodeManifestUnsafePath, byDir["SymlinkOutsideDir"])
	}
	if byDir["OversizedJSONPlug"].Code != DiagnosticCodeIncompatibleManifest || !slices.Contains(byDir["OversizedJSONPlug"].Detected, "manifest.json_oversized") {
		t.Fatalf("OversizedJSONPlug 应被 64 KiB 限流拦截，实际 %+v", byDir["OversizedJSONPlug"])
	}
	if byDir["OversizedYAMLPlug"].Code != DiagnosticCodeInvalidManifest || !slices.Contains(byDir["OversizedYAMLPlug"].Detected, "manifest.yaml_oversized") {
		t.Fatalf("OversizedYAMLPlug 应被 256 KiB 限流拦截，实际 %+v", byDir["OversizedYAMLPlug"])
	}

	// 验证并发调用 Discover 与 ListDiscoveryDiagnostics 无数据竞争
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = mgr.Discover(ctx)
		}()
		go func() {
			defer wg.Done()
			snap := mgr.ListDiscoveryDiagnostics()
			if len(snap) > 0 {
				// 修改返回副本不应影响宿主内部状态
				snap[0].Directory = "mutated"
			}
		}()
	}
	wg.Wait()
	for _, d := range mgr.ListDiscoveryDiagnostics() {
		if d.Directory == "mutated" {
			t.Fatal("ListDiscoveryDiagnostics 未返回深拷贝")
		}
	}
}
