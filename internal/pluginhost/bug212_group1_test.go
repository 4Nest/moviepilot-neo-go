package pluginhost

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
	"gopkg.in/yaml.v3"
)

// group1TestBehavior 通过插件目录内 behavior.json 控制通用测试插件二进制的真实运行行为。
type group1TestBehavior struct {
	InitEnabled       *bool  `json:"init_enabled,omitempty"`
	InitOK            *bool  `json:"init_ok,omitempty"`
	InitMessage       string `json:"init_message,omitempty"`
	InitError         string `json:"init_error,omitempty"`
	InitStartedFile   string `json:"init_started_file,omitempty"`
	InitReleaseFile   string `json:"init_release_file,omitempty"`
	PIDLogDir         string `json:"pid_log_dir,omitempty"`
	EventLogFile      string `json:"event_log_file,omitempty"`
	CronStartedFile   string `json:"cron_started_file,omitempty"`
	CronReleaseFile   string `json:"cron_release_file,omitempty"`
	CronStatsFile     string `json:"cron_stats_file,omitempty"`
	RejectConfigKey   string `json:"reject_config_key,omitempty"`
	RejectConfigOK    bool   `json:"reject_config_ok,omitempty"` // true 时通过 HTTP 200 {ok:false} 拒绝，false 时返回 error
	RejectConfigMsg   string `json:"reject_config_msg,omitempty"`
	LargePayloadExtra int    `json:"large_payload_extra,omitempty"`
}

const group1UniversalPluginSrc = `package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type testBehavior struct {
	InitEnabled       *bool  ` + "`json:\"init_enabled,omitempty\"`" + `
	InitOK            *bool  ` + "`json:\"init_ok,omitempty\"`" + `
	InitMessage       string ` + "`json:\"init_message,omitempty\"`" + `
	InitError         string ` + "`json:\"init_error,omitempty\"`" + `
	InitStartedFile   string ` + "`json:\"init_started_file,omitempty\"`" + `
	InitReleaseFile   string ` + "`json:\"init_release_file,omitempty\"`" + `
	PIDLogDir         string ` + "`json:\"pid_log_dir,omitempty\"`" + `
	EventLogFile      string ` + "`json:\"event_log_file,omitempty\"`" + `
	CronStartedFile   string ` + "`json:\"cron_started_file,omitempty\"`" + `
	CronReleaseFile   string ` + "`json:\"cron_release_file,omitempty\"`" + `
	CronStatsFile     string ` + "`json:\"cron_stats_file,omitempty\"`" + `
	RejectConfigKey   string ` + "`json:\"reject_config_key,omitempty\"`" + `
	RejectConfigOK    bool   ` + "`json:\"reject_config_ok,omitempty\"`" + `
	RejectConfigMsg   string ` + "`json:\"reject_config_msg,omitempty\"`" + `
	LargePayloadExtra int    ` + "`json:\"large_payload_extra,omitempty\"`" + `
}

type uniPlugin struct {
	mu           sync.RWMutex
	manifest     pluginsdk.Manifest
	behavior     testBehavior
	host         *pluginsdk.HostClient
	lastCfg      map[string]any
	enabled      bool
	cronCalls    atomic.Int32
	cronActive   atomic.Int32
	cronMaxAct   atomic.Int32
}

func loadBehavior(dir string) testBehavior {
	var b testBehavior
	raw, err := os.ReadFile(filepath.Join(dir, "behavior.json"))
	if err == nil {
		_ = json.Unmarshal(raw, &b)
	}
	return b
}

func (p *uniPlugin) Manifest() pluginsdk.Manifest {
	return p.manifest
}

func (p *uniPlugin) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	b := loadBehavior(os.Getenv(pluginsdk.EnvPluginDir))
	p.mu.Lock()
	p.host = host
	p.behavior = b
	p.mu.Unlock()

	if b.PIDLogDir != "" {
		_ = os.MkdirAll(b.PIDLogDir, 0o755)
		_ = os.WriteFile(filepath.Join(b.PIDLogDir, fmt.Sprintf("pid-%d", os.Getpid())), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}

	if b.InitStartedFile != "" {
		_ = os.WriteFile(b.InitStartedFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	if b.InitReleaseFile != "" {
		for {
			if _, err := os.Stat(b.InitReleaseFile); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
	}

	if b.RejectConfigKey != "" && req.Config != nil {
		if v, ok := req.Config[b.RejectConfigKey]; ok && v == true {
			msg := b.RejectConfigMsg
			if msg == "" {
				msg = "injected config rejection"
			}
			if b.RejectConfigOK {
				return &pluginsdk.InitResponse{OK: false, Enabled: true, Message: msg}, nil
			}
			return nil, errors.New(msg)
		}
	}

	if b.InitError != "" {
		return nil, errors.New(b.InitError)
	}

	okVal := true
	if b.InitOK != nil {
		okVal = *b.InitOK
	}
	enabledVal := true
	if b.InitEnabled != nil {
		enabledVal = *b.InitEnabled
	}
	if req.Config != nil {
		if ev, ok := req.Config["enabled"].(bool); ok {
			enabledVal = ev
		}
	}

	p.mu.Lock()
	p.lastCfg = req.Config
	p.enabled = enabledVal
	p.mu.Unlock()

	return &pluginsdk.InitResponse{
		OK:      okVal,
		Enabled: enabledVal,
		Message: b.InitMessage,
	}, nil
}

func (p *uniPlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.enabled, p.manifest.SidebarNav, p.manifest.CronJobs
}

func (p *uniPlugin) Stop(_ context.Context) error { return nil }

var (
	_ pluginsdk.AuthInterceptPlugin      = (*uniPlugin)(nil)
	_ pluginsdk.SubscribeInterceptPlugin = (*uniPlugin)(nil)
	_ pluginsdk.TransferRenamePlugin     = (*uniPlugin)(nil)
	_ pluginsdk.EventPlugin              = (*uniPlugin)(nil)
	_ pluginsdk.CronPlugin               = (*uniPlugin)(nil)
	_ pluginsdk.RuntimeStatusPlugin      = (*uniPlugin)(nil)
)

func (p *uniPlugin) OnAuthIntercept(_ context.Context, _ pluginsdk.AuthInterceptRequest) (pluginsdk.HookResponse, error) {
	return pluginsdk.HookResponse{Allow: false, Reason: "plugin intercepted auth"}, nil
}

func (p *uniPlugin) OnSubscribeIntercept(_ context.Context, _ pluginsdk.SubscribeInterceptRequest) (pluginsdk.HookResponse, error) {
	return pluginsdk.HookResponse{Allow: false, Reason: "plugin intercepted subscribe"}, nil
}

func (p *uniPlugin) OnTransferRename(_ context.Context, _ pluginsdk.TransferRenameRequest) (pluginsdk.TransferRenameResponse, error) {
	return pluginsdk.TransferRenameResponse{Updated: true, UpdatedStr: "plugin-renamed", Source: p.manifest.ID}, nil
}

func (p *uniPlugin) OnEvent(_ context.Context, ev pluginsdk.PluginEvent) error {
	p.mu.RLock()
	logFile := p.behavior.EventLogFile
	p.mu.RUnlock()
	if logFile != "" {
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.WriteString(ev.Type + "\n")
			_ = f.Close()
		}
	}
	return nil
}

func (p *uniPlugin) OnCron(ctx context.Context, jobID string) error {
	p.mu.RLock()
	b := p.behavior
	p.mu.RUnlock()

	calls := p.cronCalls.Add(1)
	cur := p.cronActive.Add(1)
	for {
		prev := p.cronMaxAct.Load()
		if cur <= prev || p.cronMaxAct.CompareAndSwap(prev, cur) {
			break
		}
	}
	writeStats := func() {
		if b.CronStatsFile != "" {
			raw, _ := json.Marshal(map[string]int32{
				"calls":      p.cronCalls.Load(),
				"active":     p.cronActive.Load(),
				"max_active": p.cronMaxAct.Load(),
			})
			_ = os.WriteFile(b.CronStatsFile, raw, 0o644)
		}
	}
	writeStats()
	if b.CronStartedFile != "" {
		_ = os.WriteFile(b.CronStartedFile, []byte(fmt.Sprintf("%s:%d", jobID, calls)), 0o644)
	}
	defer func() {
		p.cronActive.Add(-1)
		writeStats()
	}()
	if b.CronReleaseFile != "" {
		for {
			if _, err := os.Stat(b.CronReleaseFile); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
	}
	return nil
}

func (p *uniPlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/pid":
		return pluginsdk.OK(map[string]any{"pid": os.Getpid(), "version": p.manifest.Version})
	case "/config":
		p.mu.RLock()
		cfg := p.lastCfg
		p.mu.RUnlock()
		return pluginsdk.OK(cfg)
	case "/kv-put":
		var body struct {
			Key   string ` + "`json:\"key\"`" + `
			Value any    ` + "`json:\"value\"`" + `
		}
		_ = req.DecodeJSON(&body)
		if err := p.host.KVSet(ctx, body.Key, body.Value); err != nil {
			return pluginsdk.JSON(http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		return pluginsdk.OK(map[string]any{"saved": true})
	case "/kv-get":
		key := req.Query["key"]
		var val any
		found, err := p.host.KVGet(ctx, key, &val)
		if err != nil {
			return pluginsdk.JSON(http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		return pluginsdk.OK(map[string]any{"found": found, "value": val})
	case "/large":
		p.mu.RLock()
		extra := p.behavior.LargePayloadExtra
		p.mu.RUnlock()
		if extra <= 0 {
			extra = 123
		}
		const base = 16 << 20
		buf := bytes.Repeat([]byte("A"), base+extra)
		copy(buf[len(buf)-len("CORE50D_TRUNCATION_MARK"):], []byte("CORE50D_TRUNCATION_MARK"))
		return &pluginsdk.ActionResponse{
			StatusCode:  http.StatusOK,
			ContentType: "application/octet-stream",
			Body:        buf,
		}
	case "/exact":
		const base = 16 << 20
		buf := bytes.Repeat([]byte("B"), base)
		copy(buf[len(buf)-len("EXACT_END_MARK"):], []byte("EXACT_END_MARK"))
		return &pluginsdk.ActionResponse{
			StatusCode:  http.StatusOK,
			ContentType: "application/octet-stream",
			Body:        buf,
		}
	case "/cron-stats":
		return pluginsdk.OK(map[string]any{
			"calls":      p.cronCalls.Load(),
			"active":     p.cronActive.Load(),
			"max_active": p.cronMaxAct.Load(),
		})
	default:
		return pluginsdk.OK(map[string]any{"action": req.Action, "version": p.manifest.Version})
	}
}

func main() {
	dir := os.Getenv(pluginsdk.EnvPluginDir)
	m, err := pluginsdk.LoadManifestFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "load manifest failed: %v\n", err)
		os.Exit(2)
	}
	if err := pluginsdk.Serve(&uniPlugin{manifest: *m}); err != nil {
		os.Exit(1)
	}
}
`

var (
	group1BinOnce sync.Once
	group1BinPath string
	group1BinErr  error
)

func buildGroup1UniversalBinary(t *testing.T) string {
	t.Helper()
	group1BinOnce.Do(func() {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			group1BinErr = err
			return
		}
		buildDir, err := os.MkdirTemp("", "mp-bug212-uni-bin-*")
		if err != nil {
			group1BinErr = err
			return
		}
		srcFile := filepath.Join(buildDir, "main.go")
		if err := os.WriteFile(srcFile, []byte(group1UniversalPluginSrc), 0o644); err != nil {
			group1BinErr = err
			return
		}
		outBin := filepath.Join(buildDir, "uniplugin")
		cmd := exec.Command("go", "build", "-o", outBin, srcFile)
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			group1BinErr = fmt.Errorf("编译测试插件失败: %v\n%s", err, string(out))
			return
		}
		group1BinPath = outBin
	})
	if group1BinErr != nil {
		t.Fatalf("构建通用测试插件失败: %v", group1BinErr)
	}
	return group1BinPath
}

func copyExecBinary(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeGroup1PluginDir(t *testing.T, dir string, m pluginsdk.Manifest, beh group1TestBehavior) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if m.APIVersion == 0 {
		m.APIVersion = 1
	}
	if m.Runtime == "" {
		m.Runtime = "binary"
	}
	if m.Version == "" {
		m.Version = "1.0.0"
	}
	if m.Binary == "" {
		m.Binary = "uniplugin"
	}
	rawM, err := yaml.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), rawM, 0o644); err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(&beh)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "behavior.json"), rawB, 0o644); err != nil {
		t.Fatal(err)
	}
	copyExecBinary(t, buildGroup1UniversalBinary(t), filepath.Join(dir, m.Binary))
}

func buildGroup1PluginArchive(t *testing.T, m pluginsdk.Manifest, beh group1TestBehavior) string {
	t.Helper()
	stage := t.TempDir()
	writeGroup1PluginDir(t, stage, m, beh)
	archivePath := filepath.Join(t.TempDir(), fmt.Sprintf("%s-%s.tar.gz", m.ID, m.Version))
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, name := range []string{"manifest.yaml", "behavior.json", "uniplugin"} {
		full := filepath.Join(stage, name)
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatal(err)
		}
		mode := int64(0o644)
		if name == "uniplugin" {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return archivePath
}

func boolPtr(v bool) *bool { return &v }

// ---------------- 故障注入测试存储 ----------------

type faultSysConfigStore struct {
	mu      sync.Mutex
	data    map[string]any
	getHook func(key string) error
	setHook func(key string, val any) error
	delHook func(key string) error
}

func newFaultSysConfigStore() *faultSysConfigStore {
	return &faultSysConfigStore{data: make(map[string]any)}
}

func (s *faultSysConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getHook != nil {
		if err := s.getHook(key); err != nil {
			return nil, false, err
		}
	}
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *faultSysConfigStore) SetConfig(_ context.Context, key string, val any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setHook != nil {
		if err := s.setHook(key, val); err != nil {
			return err
		}
	}
	s.data[key] = val
	return nil
}

func (s *faultSysConfigStore) DeleteConfig(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delHook != nil {
		if err := s.delHook(key); err != nil {
			return err
		}
	}
	delete(s.data, key)
	return nil
}

func (s *faultSysConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

type faultKVConfigStore struct {
	mu         sync.Mutex
	kv         map[string]map[string]any
	configs    map[string]map[string]any
	getCfgHook func(ns string) error
	saveCfgErr error
	delCfgErr  error
	delAllKV   error
}

func newFaultKVConfigStore() *faultKVConfigStore {
	return &faultKVConfigStore{
		kv:      make(map[string]map[string]any),
		configs: make(map[string]map[string]any),
	}
}

func (s *faultKVConfigStore) GetPluginData(_ context.Context, ns, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[ns][key]
	return v, ok, nil
}

func (s *faultKVConfigStore) SetPluginData(_ context.Context, ns, key string, val any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kv[ns] == nil {
		s.kv[ns] = make(map[string]any)
	}
	s.kv[ns][key] = val
	return nil
}

func (s *faultKVConfigStore) DeletePluginData(_ context.Context, ns, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kv[ns], key)
	return nil
}

func (s *faultKVConfigStore) DeleteAllPluginData(_ context.Context, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delAllKV != nil {
		return s.delAllKV
	}
	delete(s.kv, ns)
	return nil
}

func (s *faultKVConfigStore) GetPluginConfig(_ context.Context, ns string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getCfgHook != nil {
		if err := s.getCfgHook(ns); err != nil {
			return nil, err
		}
	}
	raw := s.configs[ns]
	if raw == nil {
		return nil, nil
	}
	return deepCloneJSONMap(raw), nil
}

func (s *faultKVConfigStore) SavePluginConfig(_ context.Context, ns string, cfg map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveCfgErr != nil {
		return s.saveCfgErr
	}
	s.configs[ns] = deepCloneJSONMap(cfg)
	return nil
}

func (s *faultKVConfigStore) DeletePluginConfig(_ context.Context, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delCfgErr != nil {
		return s.delCfgErr
	}
	delete(s.configs, ns)
	return nil
}

type faultWorkflowRefFinder struct {
	err  error
	refs []WorkflowReference
}

func (f *faultWorkflowRefFinder) FindPluginWorkflowRefs(_ context.Context, _ string) ([]WorkflowReference, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.refs, nil
}

type recordingEventPublisher struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (r *recordingEventPublisher) Publish(_ context.Context, eventType domain.EventType, _ any) {
	r.mu.Lock()
	r.events = append(r.events, eventType)
	r.mu.Unlock()
}

func (r *recordingEventPublisher) DispatchChain(_ context.Context, eventType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Type: eventType, Payload: payload}, nil
}

func (r *recordingEventPublisher) list() []domain.EventType {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.EventType(nil), r.events...)
}

func waitForFile(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && len(raw) > 0 {
			return strings.TrimSpace(string(raw))
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待文件 %s 超时 (%s)", path, timeout)
	return ""
}

func waitProcessDead(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return !isProcessAlive(pid)
}

// ---------------- 14 项 Bug 确定性回归测试 ----------------

// TestBug212_ConcurrentStartSingleProcessAndSingleStopReapsAll 验证 BUG-212：
// 20 路并发 StartPlugin 仅拉起 1 个真实进程，全部幂等返回 nil，单次 StopPlugin 后彻底回收。
func TestBug212_ConcurrentStartSingleProcessAndSingleStopReapsAll(t *testing.T) {
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	pidLogDir := filepath.Join(t.TempDir(), "pids_seen")

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "ConcStart"), pluginsdk.Manifest{
		ID:      "ConcStart",
		Name:    "ConcStart",
		Version: "1.0.0",
	}, group1TestBehavior{
		PIDLogDir: pidLogDir,
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- mgr.StartPlugin(ctx, "ConcStart")
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("并发 StartPlugin 应全部幂等成功，实际报错: %v", e)
		}
	}

	entries, err := os.ReadDir(pidLogDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("20 路并发启动只允许拉起 1 个插件进程，实际拉起 %d 个", len(entries))
	}
	pidBytes, _ := os.ReadFile(filepath.Join(pidLogDir, entries[0].Name()))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if pid <= 1 || !isProcessAlive(pid) {
		t.Fatalf("启动后的唯一进程应存活，pid=%d", pid)
	}

	if err := mgr.StopPlugin(ctx, "ConcStart"); err != nil {
		t.Fatalf("StopPlugin 失败: %v", err)
	}
	if !waitProcessDead(pid, 5*time.Second) {
		t.Fatalf("单次 StopPlugin 后进程 %d 仍存活", pid)
	}
}

// TestBug213_UpgradeAndFirstInstallTransactionalCompensation 验证 BUG-213：
// 升级与首次安装过程中 Grant/Meta 持久化失败时，完整事务补偿恢复旧目录、旧授权/元数据、旧内存与旧运行态。
func TestBug213_UpgradeAndFirstInstallTransactionalCompensation(t *testing.T) {
	ctx := context.Background()

	t.Run("upgrade_meta_write_failure_rolls_back_all", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		sysCfg := newFaultSysConfigStore()

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{SystemConfig: sysCfg})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		v1Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
			ID:          "CoreBugMeta",
			Name:        "CoreBugMeta",
			Version:     "1.0.0",
			Permissions: []string{pluginsdk.PermKVRead},
		}, group1TestBehavior{})
		v2Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
			ID:          "CoreBugMeta",
			Name:        "CoreBugMeta",
			Version:     "2.0.0",
			Permissions: []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite},
		}, group1TestBehavior{})

		det1, err := mgr.InstallFromArchive(ctx, v1Archive, "v1.tar.gz", []string{pluginsdk.PermKVRead}, "admin")
		if err != nil || det1.State != StateRunning || det1.Version != "1.0.0" {
			t.Fatalf("安装 v1 失败: det=%+v err=%v", det1, err)
		}

		// 注入 PluginMeta 写失败（仅拦截 v2 安装写入，不拦截补偿恢复）
		sysCfg.mu.Lock()
		sysCfg.setHook = func(key string, val any) error {
			if key == "PluginMeta:CoreBugMeta" {
				return errors.New("injected PluginMeta write failure")
			}
			return nil
		}
		sysCfg.mu.Unlock()

		_, err = mgr.InstallFromArchive(ctx, v2Archive, "v2.tar.gz", []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite}, "admin")
		if err == nil || !strings.Contains(err.Error(), "injected PluginMeta write failure") {
			t.Fatalf("期望返回注入的 PluginMeta 写失败错误，实际: %v", err)
		}

		// 验证内存、磁盘、运行进程、Grant 与 Meta 全部已回滚到 v1
		detAfter := mgr.GetPluginDetail("CoreBugMeta")
		if detAfter == nil || detAfter.Version != "1.0.0" || detAfter.State != StateRunning {
			t.Fatalf("升级失败后内存与运行态应恢复 v1 running，实际: %+v", detAfter)
		}
		diskM, err := pluginsdk.LoadManifestFile(filepath.Join(pluginsDir, "CoreBugMeta", "manifest.yaml"))
		if err != nil || diskM.Version != "1.0.0" {
			t.Fatalf("磁盘 manifest 应恢复为 1.0.0，实际: m=%+v err=%v", diskM, err)
		}
		grantAfter, err := mgr.GetPluginGrants(ctx, "CoreBugMeta")
		if err != nil || grantAfter.Version != "1.0.0" || len(grantAfter.Granted) != 1 || grantAfter.Granted[0] != pluginsdk.PermKVRead {
			t.Fatalf("授权快照应回滚回 v1，实际: %+v err=%v", grantAfter, err)
		}
		st, body, _, err := mgr.InvokeAction(ctx, "CoreBugMeta", "/pid", http.MethodGet, nil, nil)
		if err != nil || st != http.StatusOK || !strings.Contains(string(body), `"1.0.0"`) {
			t.Fatalf("旧版 v1 进程应已恢复响应，st=%d body=%s err=%v", st, string(body), err)
		}
	})

	t.Run("first_install_meta_failure_cleans_dir_and_partial_grant", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		sysCfg := newFaultSysConfigStore()
		sysCfg.setHook = func(key string, _ any) error {
			if key == "PluginMeta:FreshFail" {
				return errors.New("injected fresh meta error")
			}
			return nil
		}

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{SystemConfig: sysCfg})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		arc := buildGroup1PluginArchive(t, pluginsdk.Manifest{
			ID:          "FreshFail",
			Name:        "FreshFail",
			Version:     "1.0.0",
			Permissions: []string{pluginsdk.PermKVRead},
		}, group1TestBehavior{})

		if _, err := mgr.InstallFromArchive(ctx, arc, "fresh.tar.gz", []string{pluginsdk.PermKVRead}, "admin"); err == nil {
			t.Fatal("首次安装 meta 写失败必须返回错误")
		}
		if mgr.GetPluginDetail("FreshFail") != nil {
			t.Fatal("首次安装失败后内存中不应残留插件")
		}
		if _, err := os.Stat(filepath.Join(pluginsDir, "FreshFail")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("首次安装失败后新目录应已清理，stat err=%v", err)
		}
		sysCfg.mu.Lock()
		_, hasGrant := sysCfg.data["PluginGrants:FreshFail"]
		sysCfg.mu.Unlock()
		if hasGrant {
			t.Fatal("首次安装失败后部分写入的授权记录应已清理")
		}
	})

	t.Run("compensation_write_failure_surfaces_error_and_restores_disk_and_process", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		sysCfg := newFaultSysConfigStore()

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{SystemConfig: sysCfg})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		v1Arc := buildGroup1PluginArchive(t, pluginsdk.Manifest{
			ID:      "CompErrPlug",
			Name:    "CompErrPlug",
			Version: "1.0.0",
		}, group1TestBehavior{})
		v2Arc := buildGroup1PluginArchive(t, pluginsdk.Manifest{
			ID:      "CompErrPlug",
			Name:    "CompErrPlug",
			Version: "2.0.0",
		}, group1TestBehavior{})

		if _, err := mgr.InstallFromArchive(ctx, v1Arc, "v1.tar.gz", nil, "admin"); err != nil {
			t.Fatal(err)
		}

		// 模拟先写入 v2 grant 成功，随后 DB 彻底宕机导致 meta 写失败且回滚 grant 也失败
		metaFailed := false
		sysCfg.mu.Lock()
		sysCfg.setHook = func(key string, _ any) error {
			if key == "PluginMeta:CompErrPlug" {
				metaFailed = true
				return errors.New("db down on meta")
			}
			if metaFailed && key == "PluginGrants:CompErrPlug" {
				return errors.New("db down on grant rollback")
			}
			return nil
		}
		sysCfg.mu.Unlock()

		_, err = mgr.InstallFromArchive(ctx, v2Arc, "v2.tar.gz", nil, "admin")
		if err == nil || !strings.Contains(err.Error(), "db down on meta") || !strings.Contains(err.Error(), "db down on grant rollback") {
			t.Fatalf("补偿失败必须显式合并报错，实际: %v", err)
		}
		det := mgr.GetPluginDetail("CompErrPlug")
		if det == nil || det.Version != "1.0.0" || det.State != StateRunning {
			t.Fatalf("即使 DB 补偿失败，磁盘与运行态仍应恢复 v1 running，实际: %+v", det)
		}
		diskM, err := pluginsdk.LoadManifestFile(filepath.Join(pluginsDir, "CompErrPlug", "manifest.yaml"))
		if err != nil || diskM.Version != "1.0.0" {
			t.Fatalf("磁盘应恢复为 v1，实际: %+v %v", diskM, err)
		}
	})
}

// TestBug245_StorageNamespaceUniqueOwnershipIsolation 验证 BUG-245：
// 不同插件声明相同 storage_namespace 时在 Discover / Install / Reload 均被拒绝，卸载释放后可重新归属。
func TestBug245_StorageNamespaceUniqueOwnershipIsolation(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")

	// 目录按字母序：01_Victim 先被扫描占有 Core50DShared，02_Reader 声明同一 namespace 应被拒绝
	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "01_Victim"), pluginsdk.Manifest{
		ID:               "Core50DVictim",
		Name:             "Victim",
		Version:          "1.0.0",
		StorageNamespace: "Core50DShared",
		Permissions:      []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite},
	}, group1TestBehavior{})
	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "02_Reader"), pluginsdk.Manifest{
		ID:               "Core50DReader",
		Name:             "Reader",
		Version:          "1.0.0",
		StorageNamespace: "Core50DShared",
		Permissions:      []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite},
	}, group1TestBehavior{})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	discovered, err := mgr.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(discovered) != 1 || discovered[0].ID != "Core50DVictim" {
		t.Fatalf("namespace 冲突插件必须被 Discover 拒绝加载，实际 discovered=%+v", discovered)
	}
	if mgr.GetPluginDetail("Core50DReader") != nil {
		t.Fatal("冲突插件 Core50DReader 不得注册进 Manager")
	}

	// 授权并启动 Victim 写入私有 KV
	if _, err := mgr.UpdatePluginGrants(ctx, "Core50DVictim", []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartPlugin(ctx, "Core50DVictim"); err != nil {
		t.Fatal(err)
	}
	st, body, _, err := mgr.InvokeAction(ctx, "Core50DVictim", "/kv-put", http.MethodPost, []byte(`{"key":"private","value":"victim-secret"}`), nil)
	if err != nil || st != http.StatusOK {
		t.Fatalf("Victim 写 KV 失败: st=%d body=%s err=%v", st, string(body), err)
	}

	// 尝试通过归档安装另一 ID 但共享 Core50DShared（含大小写变体）的插件，必须直接拒绝
	conflictArc := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:               "Core50DAttacker",
		Name:             "Attacker",
		Version:          "1.0.0",
		StorageNamespace: "core50dshared",
		Permissions:      []string{pluginsdk.PermKVRead},
	}, group1TestBehavior{})
	if _, err := mgr.InstallFromArchive(ctx, conflictArc, "attacker.tar.gz", []string{pluginsdk.PermKVRead}, "admin"); err == nil || !strings.Contains(err.Error(), "storage_namespace") {
		t.Fatalf("安装冲突 storage_namespace 插件必须被拒绝，实际 err=%v", err)
	}

	// 同一插件自身升级允许保持相同 storage_namespace
	selfUpgradeArc := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:               "Core50DVictim",
		Name:             "Victim",
		Version:          "1.1.0",
		StorageNamespace: "Core50DShared",
		Permissions:      []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite},
	}, group1TestBehavior{})
	detUp, err := mgr.InstallFromArchive(ctx, selfUpgradeArc, "v11.tar.gz", []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite}, "admin")
	if err != nil || detUp.Version != "1.1.0" {
		t.Fatalf("同一插件升级应保留原 storage_namespace 归属，实际: det=%+v err=%v", detUp, err)
	}

	// 卸载 Victim 后，释放命名空间归属，新插件方可合法安装
	if _, err := mgr.Uninstall(ctx, "Core50DVictim", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InstallFromArchive(ctx, conflictArc, "attacker.tar.gz", []string{pluginsdk.PermKVRead}, "admin"); err != nil {
		t.Fatalf("原插件卸载释放命名空间后，新插件应可合法占用，实际 err=%v", err)
	}
}

// TestBug246_DisabledPluginSkipsHooksAndEventsButAllowsConfig 验证 BUG-246：
// Init 返回 {OK:true, Enabled:false} 后，不执行登录/订阅拦截、重命名与事件分发，同时保留配置接口可重新启用。
func TestBug246_DisabledPluginSkipsHooksAndEventsButAllowsConfig(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	eventLog := filepath.Join(t.TempDir(), "events.log")

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "DisabledHook"), pluginsdk.Manifest{
		ID:      "DisabledHook",
		Name:    "DisabledHook",
		Version: "1.0.0",
		Hooks: []string{
			pluginsdk.HookAuthIntercept,
			pluginsdk.HookSubscribeIntercept,
			pluginsdk.HookTransferRename,
		},
		Events: []string{pluginsdk.EventTransferComplete},
	}, group1TestBehavior{
		InitOK:       boolPtr(true),
		InitEnabled:  boolPtr(false),
		EventLogFile: eventLog,
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}
	det := mgr.GetPluginDetail("DisabledHook")
	if det == nil || det.State != StateRunning || det.Enabled {
		t.Fatalf("期望 state=running enabled=false，实际: %+v", det)
	}

	// 禁用态下所有自动 Hook 和事件均不得执行
	if dec := mgr.InvokeAuthIntercept(ctx, "bob", false, "1.2.3.4", nil); !dec.Allow {
		t.Fatalf("禁用插件不得拦截登录，实际: %+v", dec)
	}
	if dec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{"title": "Test"}); !dec.Allow {
		t.Fatalf("禁用插件不得拦截订阅，实际: %+v", dec)
	}
	if res := mgr.InvokeTransferRename(ctx, domain.TransferRenameHookInput{RenderStr: "Movie.mkv"}); res.Updated {
		t.Fatalf("禁用插件不得改写重命名，实际: %+v", res)
	}
	mgr.DispatchEvent(ctx, pluginsdk.PluginEvent{Type: pluginsdk.EventTransferComplete})
	mgr.EnqueueEvent(pluginsdk.PluginEvent{Type: pluginsdk.EventTransferComplete})
	time.Sleep(150 * time.Millisecond)
	if raw, err := os.ReadFile(eventLog); err == nil && len(raw) > 0 {
		t.Fatalf("禁用插件不得收到任何事件，实际收到: %q", string(raw))
	}

	// 管理配置接口仍可用：通过 SavePluginConfig 重新启用后，Hook 与事件立即恢复工作
	if err := mgr.SavePluginConfig(ctx, "DisabledHook", map[string]any{"enabled": true}); err != nil {
		t.Fatalf("禁用态保存配置重新启用失败: %v", err)
	}
	if dec := mgr.InvokeAuthIntercept(ctx, "bob", false, "1.2.3.4", nil); dec.Allow {
		t.Fatalf("重新启用后登录拦截应生效，实际: %+v", dec)
	}
	if dec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{"title": "Test"}); dec.Allow {
		t.Fatalf("重新启用后订阅拦截应生效，实际: %+v", dec)
	}
	if res := mgr.InvokeTransferRename(ctx, domain.TransferRenameHookInput{RenderStr: "Movie.mkv"}); !res.Updated || res.UpdatedStr != "plugin-renamed" {
		t.Fatalf("重新启用后重命名 Hook 应生效，实际: %+v", res)
	}
	mgr.DispatchEvent(ctx, pluginsdk.PluginEvent{Type: pluginsdk.EventTransferComplete})
	if got := waitForFile(t, eventLog, 2*time.Second); !strings.Contains(got, pluginsdk.EventTransferComplete) {
		t.Fatalf("重新启用后应收到事件，实际: %q", got)
	}
}

// TestBug247_ReapOrphanProcessesRefusesBlindStalePGIDKill 验证 BUG-247：
// 当主 PID 不存在时，绝不对 stale PGID 盲目 SIGTERM/SIGKILL 误杀无关进程组；同时校验 Linux /proc 成员归属逻辑。
func TestBug247_ReapOrphanProcessesRefusesBlindStalePGIDKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}

	t.Run("stale_pgid_never_kills_unrelated_process_group", func(t *testing.T) {
		pidDir := t.TempDir()
		sleepBin, err := exec.LookPath("sleep")
		if err != nil {
			t.Skip("sleep binary not found")
		}
		cmd := exec.Command(sleepBin, "30")
		configureCmdProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		unrelatedPGID := cmd.Process.Pid
		defer func() {
			_ = killPGID(unrelatedPGID)
			_ = cmd.Wait()
		}()

		// 伪造主 PID 已不存在但 PGID 恰好指向无关 sleep 进程组的陈旧 pidfile
		if err := writePIDRecord(pidDir, pidRecord{
			PluginID:  "StalePlug",
			PID:       99999999,
			PGID:      unrelatedPGID,
			ExePath:   "/nonexistent/plugins/StalePlug/staleplug",
			StartedAt: time.Now().UTC().Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		reaped := ReapOrphanProcesses(pidDir, nil)
		if reaped != 0 {
			t.Fatalf("无法验证归属的 stale PGID 严禁回收，期望 reaped=0，实际 %d", reaped)
		}
		if !isProcessAlive(unrelatedPGID) || !isProcessGroupAlive(unrelatedPGID) {
			t.Fatalf("无关进程组 %d 被误杀", unrelatedPGID)
		}
		if _, err := os.Stat(pidFilePath(pidDir, "StalePlug")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("陈旧 pidfile 应被清理，stat err=%v", err)
		}
	})

	t.Run("linux_proc_group_ownership_verification", func(t *testing.T) {
		procRoot := t.TempDir()
		// 构造无关成员：exe=/bin/sleep，environ 无 MP_PLUGIN_ID
		pUnrelated := filepath.Join(procRoot, "4001")
		_ = os.MkdirAll(pUnrelated, 0o755)
		// /proc/<pid>/stat: pid (comm) state ppid pgrp(2) ... starttime(19)
		_ = os.WriteFile(filepath.Join(pUnrelated, "stat"), []byte("4001 (sleep) S 1 5555 5555 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5000 0 0\n"), 0o644)
		_ = os.Symlink("/bin/sleep", filepath.Join(pUnrelated, "exe"))
		_ = os.WriteFile(filepath.Join(pUnrelated, "environ"), []byte("PATH=/usr/bin\x00HOME=/root\x00"), 0o644)

		ok, _ := verifyLinuxProcGroupOwnership(procRoot, pidRecord{
			PluginID:   "TargetPlug",
			PID:        5555,
			PGID:       5555,
			ExePath:    "/config/plugins/TargetPlug/targetplug",
			StartTicks: 4000,
		})
		if ok {
			t.Fatal("无关 /bin/sleep 成员绝不应通过归属校验")
		}

		// 若成员包含 MP_PLUGIN_ID=TargetPlug 且启动时间晚于主进程，则确认归属可安全回收
		_ = os.WriteFile(filepath.Join(pUnrelated, "environ"), []byte("PATH=/usr/bin\x00MP_PLUGIN_ID=TargetPlug\x00"), 0o644)
		ok, reason := verifyLinuxProcGroupOwnership(procRoot, pidRecord{
			PluginID:   "TargetPlug",
			PID:        5555,
			PGID:       5555,
			ExePath:    "/config/plugins/TargetPlug/targetplug",
			StartTicks: 4000,
		})
		if !ok {
			t.Fatalf("继承 MP_PLUGIN_ID 且启动时间合法的孙进程应通过归属校验，reason=%s", reason)
		}

		// 若成员启动时间早于主进程 StartTicks，即使环境偶合也不得回收
		ok, _ = verifyLinuxProcGroupOwnership(procRoot, pidRecord{
			PluginID:   "TargetPlug",
			PID:        5555,
			PGID:       5555,
			ExePath:    "/config/plugins/TargetPlug/targetplug",
			StartTicks: 9000,
		})
		if ok {
			t.Fatal("早于插件启动时间的成员必须拒绝回收")
		}
	})

	t.Run("live_matching_leader_is_reaped", func(t *testing.T) {
		pidDir := t.TempDir()
		sleepBin, err := exec.LookPath("sleep")
		if err != nil {
			t.Skip("sleep binary not found")
		}
		cmd := exec.Command(sleepBin, "30")
		configureCmdProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		go func() { _ = cmd.Wait() }()

		if err := writePIDRecord(pidDir, pidRecord{
			PluginID:  "LiveOrphan",
			PID:       pid,
			PGID:      pid,
			ExePath:   sleepBin,
			StartedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		reaped := ReapOrphanProcesses(pidDir, nil)
		if reaped != 1 {
			t.Fatalf("主进程存活且 exe 精确匹配时应安全回收，实际 reaped=%d", reaped)
		}
		if !waitProcessDead(pid, 3*time.Second) {
			t.Fatalf("合法孤儿主进程 %d 应已被终止", pid)
		}
	})
}

// TestBug248_ManualRollbackStartFailureRestoresCurrentVersion 验证 BUG-248：
// 手动回滚到坏备份启动失败时，自动恢复当前可用版本目录、内存 manifest 并重启当前版本进程。
func TestBug248_ManualRollbackStartFailureRestoresCurrentVersion(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")

	// 当前运行 v2.0.0
	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "RollPlug"), pluginsdk.Manifest{
		ID:      "RollPlug",
		Name:    "RollPlug",
		Version: "2.0.0",
	}, group1TestBehavior{})

	// 历史备份 0.0.9 在 Init 时返回错误
	writeGroup1PluginDir(t, filepath.Join(configDir, "plugin_backups", "RollPlug", "0.0.9"), pluginsdk.Manifest{
		ID:      "RollPlug",
		Name:    "RollPlug",
		Version: "0.0.9",
	}, group1TestBehavior{
		InitError: "injected old rollback version init failure",
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}

	_, err = mgr.Rollback(ctx, "RollPlug", "0.0.9")
	if err == nil || !strings.Contains(err.Error(), "injected old rollback version init failure") {
		t.Fatalf("坏备份回滚应返回启动失败错误，实际: %v", err)
	}

	// 验证磁盘、内存和运行态已完整恢复为 v2.0.0
	diskM, err := pluginsdk.LoadManifestFile(filepath.Join(pluginsDir, "RollPlug", "manifest.yaml"))
	if err != nil || diskM.Version != "2.0.0" {
		t.Fatalf("磁盘 manifest 必须恢复为 2.0.0，实际: m=%+v err=%v", diskM, err)
	}
	det := mgr.GetPluginDetail("RollPlug")
	if det == nil || det.Version != "2.0.0" || det.State != StateRunning {
		t.Fatalf("内存与运行态必须恢复为 2.0.0 running，实际: %+v", det)
	}
	st, body, _, err := mgr.InvokeAction(ctx, "RollPlug", "/pid", http.MethodGet, nil, nil)
	if err != nil || st != http.StatusOK || !strings.Contains(string(body), `"2.0.0"`) {
		t.Fatalf("恢复后的 v2.0.0 应正常响应动作，st=%d body=%s err=%v", st, string(body), err)
	}
}

// TestBug249_StopAndUninstallDuringSlowStartCancelAndReap 验证 BUG-249：
// StartPlugin 卡在慢 /init 期间调用 StopPlugin 或 Uninstall，立即中断启动、回收进程，绝不留下运行/无主进程。
func TestBug249_StopAndUninstallDuringSlowStartCancelAndReap(t *testing.T) {
	ctx := context.Background()

	t.Run("stop_during_slow_start", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		startedFile := filepath.Join(t.TempDir(), "init-started")
		releaseFile := filepath.Join(t.TempDir(), "init-release")

		writeGroup1PluginDir(t, filepath.Join(pluginsDir, "SlowStop"), pluginsdk.Manifest{
			ID:      "SlowStop",
			Name:    "SlowStop",
			Version: "1.0.0",
		}, group1TestBehavior{
			InitStartedFile: startedFile,
			InitReleaseFile: releaseFile,
		})

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		if _, err := mgr.Discover(ctx); err != nil {
			t.Fatal(err)
		}

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- mgr.StartPlugin(ctx, "SlowStop")
		}()

		pidStr := waitForFile(t, startedFile, 5*time.Second)
		pid, _ := strconv.Atoi(pidStr)

		if err := mgr.StopPlugin(ctx, "SlowStop"); err != nil {
			t.Fatalf("StopPlugin 返回错误: %v", err)
		}
		// 即使此时释放 releaseFile，start 亦不得成功登记
		_ = os.WriteFile(releaseFile, []byte("go"), 0o644)

		startErr := <-startErrCh
		if startErr == nil {
			t.Fatal("被 StopPlugin 中断的 StartPlugin 不得返回 nil")
		}
		det := mgr.GetPluginDetail("SlowStop")
		if det == nil || det.State != StateStopped {
			t.Fatalf("最终状态必须为 stopped，实际: %+v", det)
		}
		if !waitProcessDead(pid, 5*time.Second) {
			t.Fatalf("StopPlugin 完成后被取消的子进程 %d 仍存活", pid)
		}
	})

	t.Run("uninstall_during_slow_start", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		startedFile := filepath.Join(t.TempDir(), "init-started")
		releaseFile := filepath.Join(t.TempDir(), "init-release")

		writeGroup1PluginDir(t, filepath.Join(pluginsDir, "SlowUninst"), pluginsdk.Manifest{
			ID:      "SlowUninst",
			Name:    "SlowUninst",
			Version: "1.0.0",
		}, group1TestBehavior{
			InitStartedFile: startedFile,
			InitReleaseFile: releaseFile,
		})

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		if _, err := mgr.Discover(ctx); err != nil {
			t.Fatal(err)
		}

		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- mgr.StartPlugin(ctx, "SlowUninst")
		}()

		pidStr := waitForFile(t, startedFile, 5*time.Second)
		pid, _ := strconv.Atoi(pidStr)

		if _, err := mgr.Uninstall(ctx, "SlowUninst", true); err != nil {
			t.Fatalf("Uninstall 返回错误: %v", err)
		}
		_ = os.WriteFile(releaseFile, []byte("go"), 0o644)

		if startErr := <-startErrCh; startErr == nil {
			t.Fatal("被 Uninstall 中断的 StartPlugin 不得返回 nil")
		}
		if det := mgr.GetPluginDetail("SlowUninst"); det != nil {
			t.Fatalf("卸载后内存中不得残留插件详情: %+v", det)
		}
		if !waitProcessDead(pid, 5*time.Second) {
			t.Fatalf("卸载后不得留下无主运行进程 %d", pid)
		}
	})
}

// TestBug250_ShutdownRejectsSubsequentLifecycleAndWaitsInFlight 验证 BUG-250：
// Shutdown 置 closed=true 后所有生命周期入口拒绝并返回 ErrManagerClosed，并回收进行中的启动进程。
func TestBug250_ShutdownRejectsSubsequentLifecycleAndWaitsInFlight(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	startedFile := filepath.Join(t.TempDir(), "init-started")
	releaseFile := filepath.Join(t.TempDir(), "init-release")

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "ShutPlug"), pluginsdk.Manifest{
		ID:      "ShutPlug",
		Name:    "ShutPlug",
		Version: "1.0.0",
	}, group1TestBehavior{
		InitStartedFile: startedFile,
		InitReleaseFile: releaseFile,
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	// 在途慢启动期间调用 Shutdown，应取消并回收进程
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- mgr.StartPlugin(ctx, "ShutPlug")
	}()
	pidStr := waitForFile(t, startedFile, 5*time.Second)
	pid, _ := strconv.Atoi(pidStr)

	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("首次 Shutdown 失败: %v", err)
	}
	if startErr := <-startErrCh; startErr == nil {
		t.Fatal("Shutdown 中断的 StartPlugin 应返回错误")
	}
	if !waitProcessDead(pid, 5*time.Second) {
		t.Fatalf("Shutdown 后在途启动进程 %d 仍存活", pid)
	}

	// Shutdown 后再次调用各类生命周期接口必须返回 ErrManagerClosed
	if err := mgr.StartPlugin(ctx, "ShutPlug"); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 StartPlugin 应返回 ErrManagerClosed，实际: %v", err)
	}
	if err := mgr.ReloadPlugin(ctx, "ShutPlug"); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 ReloadPlugin 应返回 ErrManagerClosed，实际: %v", err)
	}
	if err := mgr.ResetPlugin(ctx, "ShutPlug"); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 ResetPlugin 应返回 ErrManagerClosed，实际: %v", err)
	}
	if _, err := mgr.Uninstall(ctx, "ShutPlug", false); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 Uninstall 应返回 ErrManagerClosed，实际: %v", err)
	}
	if _, err := mgr.Rollback(ctx, "ShutPlug", ""); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 Rollback 应返回 ErrManagerClosed，实际: %v", err)
	}
	if _, err := mgr.Discover(ctx); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Shutdown 后 Discover 应返回 ErrManagerClosed，实际: %v", err)
	}
	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("二次 Shutdown 应幂等返回 nil，实际: %v", err)
	}
}

// TestBug251_ResetAndUninstallSurfacePrecheckAndDeleteErrors 验证 BUG-251：
// ResetPlugin 与 Uninstall 绝不吞掉预检、Grant/Meta/Config/KV 删除错误，也不在失败时谎称 PurgedData=true。
func TestBug251_ResetAndUninstallSurfacePrecheckAndDeleteErrors(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	kvStore := newFaultKVConfigStore()
	sysCfg := newFaultSysConfigStore()
	wfFinder := &faultWorkflowRefFinder{}

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "ErrPlug"), pluginsdk.Manifest{
		ID:          "ErrPlug",
		Name:        "ErrPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermKVRead},
	}, group1TestBehavior{})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{
		KV:           kvStore,
		Config:       kvStore,
		SystemConfig: sysCfg,
		WorkflowRefs: wfFinder,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}
	_, _ = mgr.UpdatePluginGrants(ctx, "ErrPlug", []string{pluginsdk.PermKVRead}, "admin")
	_ = kvStore.SavePluginConfig(ctx, "ErrPlug", map[string]any{"secret": "must-be-deleted"})
	_ = kvStore.SetPluginData(ctx, "ErrPlug", "k1", "v1")

	// 1. ResetPlugin 删除 Config 与 KV 失败时必须返回明确错误，不静默重启
	kvStore.delCfgErr = errors.New("injected config delete error")
	kvStore.delAllKV = errors.New("injected kv delete error")
	err = mgr.ResetPlugin(ctx, "ErrPlug")
	if err == nil || !strings.Contains(err.Error(), "injected config delete error") || !strings.Contains(err.Error(), "injected kv delete error") {
		t.Fatalf("ResetPlugin 必须暴露 Config 与 KV 删除错误，实际: %v", err)
	}
	kvStore.delCfgErr = nil
	kvStore.delAllKV = nil

	// 重启以测试 Uninstall 预检失败
	if err := mgr.StartPlugin(ctx, "ErrPlug"); err != nil {
		t.Fatal(err)
	}

	// 2. Uninstall 预检工作流引用失败必须立即中止，不停止插件也不删文件
	wfFinder.err = errors.New("workflow db unavailable")
	if _, err := mgr.Uninstall(ctx, "ErrPlug", true); err == nil || !strings.Contains(err.Error(), "workflow db unavailable") {
		t.Fatalf("Uninstall 预检失败必须中止并报错，实际: %v", err)
	}
	if det := mgr.GetPluginDetail("ErrPlug"); det == nil || det.State != StateRunning {
		t.Fatalf("预检失败中止后插件应保持 running，实际: %+v", det)
	}
	wfFinder.err = nil

	// 3. Uninstall 删除 Grant/Config/KV 失败时返回非 nil 错误且 PurgedData=false
	sysCfg.delHook = func(key string) error {
		if key == "PluginGrants:ErrPlug" {
			return errors.New("injected grant delete error")
		}
		return nil
	}
	kvStore.delAllKV = errors.New("injected uninstall kv error")
	res, err := mgr.Uninstall(ctx, "ErrPlug", true)
	if err == nil || !strings.Contains(err.Error(), "injected grant delete error") || !strings.Contains(err.Error(), "injected uninstall kv error") {
		t.Fatalf("Uninstall 必须收集并返回全部删除错误，实际: res=%+v err=%v", res, err)
	}
	if res == nil || res.PurgedData {
		t.Fatalf("KV 清理失败时不得谎称 PurgedData=true，实际: %+v", res)
	}

	// 4. 撤除故障后幂等重试 Uninstall 应成功完成并清除内存登记
	sysCfg.delHook = nil
	kvStore.delAllKV = nil
	res2, err := mgr.Uninstall(ctx, "ErrPlug", true)
	if err != nil || res2 == nil || !res2.PurgedData {
		t.Fatalf("撤除故障后幂等重试 Uninstall 应成功，实际: res=%+v err=%v", res2, err)
	}
	if mgr.GetPluginDetail("ErrPlug") != nil {
		t.Fatal("卸载完全成功后内存应已清理")
	}
}

// TestBug252_ConfigAndRegistryReadFailureFailClosed 验证 BUG-252：
// 配置读取失败时启动 fail-closed、SavePluginConfig 读取旧快照失败不覆写且不抹旧配置、
// AddRegistry/RemoveRegistry/ListRegistries 读取失败均 fail-closed 不覆盖已有源。
func TestBug252_ConfigAndRegistryReadFailureFailClosed(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	kvStore := newFaultKVConfigStore()
	sysCfg := newFaultSysConfigStore()

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "CfgFailPlug"), pluginsdk.Manifest{
		ID:      "CfgFailPlug",
		Name:    "CfgFailPlug",
		Version: "1.0.0",
	}, group1TestBehavior{
		RejectConfigKey: "fail_init",
		RejectConfigMsg: "injected plugin init rejection",
	})

	mgr, err := NewManager(Config{
		PluginsDir:                pluginsDir,
		ConfigDir:                 configDir,
		StartTimeout:              10 * time.Second,
		AllowLocalRegistryForTest: true,
	}, Capabilities{
		KV:           kvStore,
		Config:       kvStore,
		SystemConfig: sysCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. 启动时 GetPluginConfig 失败必须 fail-closed，绝不以空配置拉起插件
	kvStore.getCfgHook = func(ns string) error { return errors.New("temp config db read error") }
	if err := mgr.StartPlugin(ctx, "CfgFailPlug"); err == nil || !strings.Contains(err.Error(), "temp config db read error") {
		t.Fatalf("启动读取配置失败必须中止启动，实际 err=%v", err)
	}
	if det := mgr.GetPluginDetail("CfgFailPlug"); det == nil || det.State == StateRunning {
		t.Fatalf("配置读取失败时插件不得处于 running，实际: %+v", det)
	}

	// 恢复配置读取并存入原始有效配置，正常启动
	kvStore.getCfgHook = nil
	_ = kvStore.SavePluginConfig(ctx, "CfgFailPlug", map[string]any{"mode": "safe", "token": "original"})
	if err := mgr.StartPlugin(ctx, "CfgFailPlug"); err != nil {
		t.Fatal(err)
	}

	// 2. SavePluginConfig 读取旧配置快照失败时必须中止，不得覆盖原持久化配置
	kvStore.getCfgHook = func(ns string) error { return errors.New("snapshot read failed") }
	if err := mgr.SavePluginConfig(ctx, "CfgFailPlug", map[string]any{"fail_init": true}); err == nil || !strings.Contains(err.Error(), "snapshot read failed") {
		t.Fatalf("读取旧配置快照失败必须 fail-closed，实际: %v", err)
	}
	kvStore.getCfgHook = nil
	persisted, _ := kvStore.GetPluginConfig(ctx, "CfgFailPlug")
	if persisted["mode"] != "safe" || persisted["token"] != "original" {
		t.Fatalf("原配置不应被破坏，实际: %+v", persisted)
	}

	// 3. AddRegistry / RemoveRegistry / ListRegistries 读取系统配置失败必须 fail-closed，不覆盖既有源
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:   "existing",
		Name: "Existing",
		URL:  "http://127.0.0.1:18080/existing.json",
	}); err != nil {
		t.Fatal(err)
	}
	sysCfg.getHook = func(key string) error {
		if key == sysCfgPluginRegistries {
			return errors.New("sysconfig read failure")
		}
		return nil
	}
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:   "new-source",
		Name: "New",
		URL:  "http://127.0.0.1:18080/new.json",
	}); err == nil || !strings.Contains(err.Error(), "sysconfig read failure") {
		t.Fatalf("AddRegistry 读取失败必须 fail-closed，实际: %v", err)
	}
	if err := mgr.RemoveRegistry(ctx, "existing"); err == nil || !strings.Contains(err.Error(), "sysconfig read failure") {
		t.Fatalf("RemoveRegistry 读取失败必须 fail-closed，实际: %v", err)
	}
	if _, _, err := mgr.ListRegistries(ctx); err == nil || !strings.Contains(err.Error(), "sysconfig read failure") {
		t.Fatalf("ListRegistries 读取失败必须 fail-closed，实际: %v", err)
	}
	sysCfg.getHook = nil
	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundExisting := false
	for _, r := range regs {
		if r.ID == "existing" {
			foundExisting = true
		}
		if r.ID == "new-source" {
			t.Fatal("失败的 AddRegistry 不得写入 new-source")
		}
	}
	if !foundExisting {
		t.Fatalf("既有插件源 existing 绝不能丢失，实际: %+v", regs)
	}
}

// TestBug253_InvokeActionRejectsOversizedResponseWithoutTruncation 验证 BUG-253：
// 插件响应超过 16MiB 时明确返回错误（HTTP 502），绝不静默截断返回 HTTP 200；恰好 16MiB 正常通过。
func TestBug253_InvokeActionRejectsOversizedResponseWithoutTruncation(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "LargeResp"), pluginsdk.Manifest{
		ID:      "LargeResp",
		Name:    "LargeResp",
		Version: "1.0.0",
	}, group1TestBehavior{
		LargePayloadExtra: 123,
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}

	// 超过 16MiB 必须报错且不能返回 200
	status, body, _, err := mgr.InvokeAction(ctx, "LargeResp", "/large", http.MethodGet, nil, nil)
	if err == nil || status == http.StatusOK {
		t.Fatalf("超过 16MiB 响应必须报错且不得返回 200，实际 status=%d bytes=%d err=%v", status, len(body), err)
	}

	// 恰好 16MiB 应完整返回 200 且尾部标记完整
	status2, body2, _, err2 := mgr.InvokeAction(ctx, "LargeResp", "/exact", http.MethodGet, nil, nil)
	if err2 != nil || status2 != http.StatusOK || len(body2) != MaxActionResponseBytes || !bytes.HasSuffix(body2, []byte("EXACT_END_MARK")) {
		t.Fatalf("恰好 16MiB 响应应完整返回 200，实际 status=%d len=%d err=%v", status2, len(body2), err2)
	}
}

// TestBug254_ReloadBrokenOrMutatedManifestPreservesRunningPlugin 验证 BUG-254：
// ReloadPlugin 读到损坏 manifest 或变更 ID 时，保持原运行进程不动、返回错误且不发布 plugin.reloaded。
func TestBug254_ReloadBrokenOrMutatedManifestPreservesRunningPlugin(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	evPub := &recordingEventPublisher{}

	plugDir := filepath.Join(pluginsDir, "ReloadPlug")
	writeGroup1PluginDir(t, plugDir, pluginsdk.Manifest{
		ID:      "ReloadPlug",
		Name:    "ReloadPlug",
		Version: "1.0.0",
	}, group1TestBehavior{})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{Events: evPub})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}

	// 记录原进程 PID
	st, body, _, err := mgr.InvokeAction(ctx, "ReloadPlug", "/pid", http.MethodGet, nil, nil)
	if err != nil || st != http.StatusOK {
		t.Fatalf("读取初始 PID 失败: st=%d err=%v", st, err)
	}
	var pidResp1 struct {
		Data struct {
			PID int `json:"pid"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &pidResp1)
	origPID := pidResp1.Data.PID

	// 1. 写入非法 YAML manifest
	manifestPath := filepath.Join(plugDir, "manifest.yaml")
	if err := os.WriteFile(manifestPath, []byte("api_version: [this-is-not-valid"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReloadPlugin(ctx, "ReloadPlug"); err == nil {
		t.Fatal("损坏的 manifest.yaml 必须导致 ReloadPlugin 报错")
	}

	// 原进程 PID 不变且未广播 plugin.reloaded
	st2, body2, _, err := mgr.InvokeAction(ctx, "ReloadPlug", "/pid", http.MethodGet, nil, nil)
	if err != nil || st2 != http.StatusOK {
		t.Fatalf("Reload 失败后原进程应继续存活，st=%d err=%v", st2, err)
	}
	var pidResp2 struct {
		Data struct {
			PID int `json:"pid"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body2, &pidResp2)
	if pidResp2.Data.PID != origPID {
		t.Fatalf("Reload 校验失败不得重启原进程，orig=%d got=%d", origPID, pidResp2.Data.PID)
	}
	if len(evPub.list()) != 0 {
		t.Fatalf("Reload 失败不得发布 plugin.reloaded，实际发布: %+v", evPub.list())
	}

	// 2. 篡改 manifest.id 也必须拒绝重载
	mutatedM, _ := yaml.Marshal(&pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "AnotherID",
		Name:       "AnotherID",
		Version:    "1.1.0",
		Binary:     "uniplugin",
	})
	if err := os.WriteFile(manifestPath, mutatedM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReloadPlugin(ctx, "ReloadPlug"); err == nil || !strings.Contains(err.Error(), "manifest.id") {
		t.Fatalf("变更 manifest.id 必须被 ReloadPlugin 拒绝，实际: %v", err)
	}
	if len(evPub.list()) != 0 {
		t.Fatalf("ID 变更被拒时不得发布 plugin.reloaded，实际: %+v", evPub.list())
	}
}

// TestBug255_InitResponseOKFalseTreatedAsFailure 验证 BUG-255：
// InitResponse.OK=false 在首次启动与配置热更新中均明确视为失败（清理进程/回滚配置并返回 Message）。
func TestBug255_InitResponseOKFalseTreatedAsFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("launch_init_ok_false_fails_and_cleans_process", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		pidLogDir := filepath.Join(t.TempDir(), "pids")

		writeGroup1PluginDir(t, filepath.Join(pluginsDir, "RejectStart"), pluginsdk.Manifest{
			ID:      "RejectStart",
			Name:    "RejectStart",
			Version: "1.0.0",
		}, group1TestBehavior{
			InitOK:      boolPtr(false),
			InitEnabled: boolPtr(true),
			InitMessage: "initialization explicitly rejected",
			PIDLogDir:   pidLogDir,
		})

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		if _, err := mgr.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		err = mgr.StartPlugin(ctx, "RejectStart")
		if err == nil || !strings.Contains(err.Error(), "initialization explicitly rejected") {
			t.Fatalf("InitResponse.OK=false 必须返回含 Message 的启动失败错误，实际: %v", err)
		}
		det := mgr.GetPluginDetail("RejectStart")
		if det == nil || det.State == StateRunning {
			t.Fatalf("初始化被拒绝后状态不得为 running，实际: %+v", det)
		}
		if st, _, _, actErr := mgr.InvokeAction(ctx, "RejectStart", "/pid", http.MethodGet, nil, nil); actErr == nil || st == http.StatusOK {
			t.Fatalf("初始化被拒绝后不得接受动作调用，st=%d err=%v", st, actErr)
		}
		entries, _ := os.ReadDir(pidLogDir)
		for _, e := range entries {
			raw, _ := os.ReadFile(filepath.Join(pidLogDir, e.Name()))
			pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid > 1 && !waitProcessDead(pid, 3*time.Second) {
				t.Fatalf("初始化被拒绝的进程 %d 未被清理", pid)
			}
		}
	})

	t.Run("hot_config_init_ok_false_rolls_back_config", func(t *testing.T) {
		configDir := t.TempDir()
		pluginsDir := filepath.Join(configDir, "plugins")
		kvStore := newFaultKVConfigStore()

		writeGroup1PluginDir(t, filepath.Join(pluginsDir, "RejectHotCfg"), pluginsdk.Manifest{
			ID:      "RejectHotCfg",
			Name:    "RejectHotCfg",
			Version: "1.0.0",
		}, group1TestBehavior{
			RejectConfigKey: "reject_me",
			RejectConfigOK:  true,
			RejectConfigMsg: "bad config rejected via ok=false",
		})

		mgr, err := NewManager(Config{
			PluginsDir:   pluginsDir,
			ConfigDir:    configDir,
			StartTimeout: 10 * time.Second,
		}, Capabilities{KV: kvStore, Config: kvStore})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		_ = kvStore.SavePluginConfig(ctx, "RejectHotCfg", map[string]any{"mode": "good"})
		if err := mgr.StartAll(ctx); err != nil {
			t.Fatal(err)
		}

		err = mgr.SavePluginConfig(ctx, "RejectHotCfg", map[string]any{"mode": "bad", "reject_me": true})
		if err == nil || !strings.Contains(err.Error(), "bad config rejected via ok=false") {
			t.Fatalf("热更新 OK=false 必须返回含 Message 的错误，实际: %v", err)
		}
		persisted, _ := kvStore.GetPluginConfig(ctx, "RejectHotCfg")
		if persisted["mode"] != "good" {
			t.Fatalf("热更新 OK=false 后持久化配置必须回滚为旧值，实际: %+v", persisted)
		}
	})
}

// TestBug256_InternalCronSingleFlightPreventsOverlap 验证 BUG-256：
// 同一 (pluginID, jobID) 在长任务执行期间跨分钟触发或并发 TriggerCron 均被单飞跳过，不并发重入；停止/重启后清理状态。
func TestBug256_InternalCronSingleFlightPreventsOverlap(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	startedFile := filepath.Join(t.TempDir(), "cron-started")
	releaseFile := filepath.Join(t.TempDir(), "cron-release")
	statsFile := filepath.Join(t.TempDir(), "cron-stats.json")

	writeGroup1PluginDir(t, filepath.Join(pluginsDir, "CronSF"), pluginsdk.Manifest{
		ID:      "CronSF",
		Name:    "CronSF",
		Version: "1.0.0",
		CronJobs: []pluginsdk.CronJobSpec{
			{ID: "overlap", Name: "Overlap", Expr: "* * * * *"},
		},
	}, group1TestBehavior{
		CronStartedFile: startedFile,
		CronReleaseFile: releaseFile,
		CronStatsFile:   statsFile,
	})

	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}

	lastFired := make(map[string]string)
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// 第 1 分钟触发：长任务进入执行并等待 releaseFile
	mgr.tickCronOnce(ctx, t0, lastFired)
	_ = waitForFile(t, startedFile, 5*time.Second)

	// 第 2 分钟触发：上一轮仍在运行，应被单飞跳过
	mgr.tickCronOnce(ctx, t0.Add(time.Minute), lastFired)
	// 手动 TriggerCron 并发重入也应返回 ErrCronJobRunning
	if err := mgr.TriggerCron(ctx, "CronSF", "overlap"); !errors.Is(err, ErrCronJobRunning) {
		t.Fatalf("执行中的定时任务调用 TriggerCron 应返回 ErrCronJobRunning，实际: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	readStats := func() (calls, active, maxActive int32) {
		raw, err := os.ReadFile(statsFile)
		if err != nil {
			t.Fatalf("读取 cron 统计失败: %v", err)
		}
		var m map[string]int32
		_ = json.Unmarshal(raw, &m)
		return m["calls"], m["active"], m["max_active"]
	}
	calls, active, maxAct := readStats()
	if calls != 1 || active != 1 || maxAct != 1 {
		t.Fatalf("长任务跨分钟期间不得并发重入，期望 calls=1 active=1 max_active=1，实际 calls=%d active=%d max_active=%d", calls, active, maxAct)
	}

	// 释放第一轮长任务
	_ = os.WriteFile(releaseFile, []byte("go"), 0o644)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mgr.cronInFlightMu.Lock()
		busy := len(mgr.cronInFlight) > 0
		mgr.cronInFlightMu.Unlock()
		if !busy {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 第 3 分钟触发：第一轮已完成，应正常执行第 2 次且 max_active 仍为 1
	mgr.tickCronOnce(ctx, t0.Add(2*time.Minute), lastFired)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		calls, active, maxAct = readStats()
		if calls == 2 && active == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if calls != 2 || maxAct != 1 {
		t.Fatalf("首轮完成后下一分钟应正常执行第 2 次且无并发，实际 calls=%d active=%d max_active=%d", calls, active, maxAct)
	}

	// 停止插件应清理残留 in-flight 并在重启后恢复可调度
	_ = os.Remove(releaseFile)
	_ = os.Remove(startedFile)
	mgr.tickCronOnce(ctx, t0.Add(3*time.Minute), lastFired)
	_ = waitForFile(t, startedFile, 5*time.Second)

	if err := mgr.StopPlugin(ctx, "CronSF"); err != nil {
		t.Fatal(err)
	}
	mgr.cronInFlightMu.Lock()
	leftInFlight := len(mgr.cronInFlight)
	mgr.cronInFlightMu.Unlock()
	if leftInFlight != 0 {
		t.Fatalf("停止插件后应清理全部 cron in-flight 标记，残留=%d", leftInFlight)
	}
	if err := mgr.StartPlugin(ctx, "CronSF"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(releaseFile, []byte("go"), 0o644)
	if err := mgr.TriggerCron(ctx, "CronSF", "overlap"); err != nil {
		t.Fatalf("重启后 TriggerCron 应正常执行，实际: %v", err)
	}
}
