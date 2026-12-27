package pluginsdk_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue430_InitAndHealthResponseCronJobsJSONSemantics(t *testing.T) {
	sampleJob := pluginsdk.CronJobSpec{
		ID:   "sync_task",
		Name: "定时同步",
		Expr: "*/5 * * * *",
	}

	t.Run("InitResponse_NilVsEmptyVsNonEmptyVsOmitted", func(t *testing.T) {
		// 1. nil 切片 -> "cron_jobs":null -> 反序列化为 nil
		rawNil, err := json.Marshal(pluginsdk.InitResponse{
			OK:       true,
			Enabled:  true,
			CronJobs: nil,
		})
		if err != nil {
			t.Fatalf("marshal InitResponse(nil) 失败: %v", err)
		}
		if !strings.Contains(string(rawNil), `"cron_jobs":null`) {
			t.Fatalf("InitResponse(CronJobs: nil) 应序列化为 \"cron_jobs\":null，实际: %s", string(rawNil))
		}
		var decNil pluginsdk.InitResponse
		if err := json.Unmarshal(rawNil, &decNil); err != nil {
			t.Fatalf("unmarshal InitResponse(null) 失败: %v", err)
		}
		if decNil.CronJobs != nil {
			t.Fatalf("InitResponse(null) 反序列化后 CronJobs 应为 nil，实际: %#v", decNil.CronJobs)
		}

		// 2. 非 nil 空切片 []CronJobSpec{} -> "cron_jobs":[] -> 反序列化为非 nil 空切片
		rawEmpty, err := json.Marshal(pluginsdk.InitResponse{
			OK:       true,
			Enabled:  true,
			CronJobs: []pluginsdk.CronJobSpec{},
		})
		if err != nil {
			t.Fatalf("marshal InitResponse(empty) 失败: %v", err)
		}
		if !strings.Contains(string(rawEmpty), `"cron_jobs":[]`) {
			t.Fatalf("InitResponse(CronJobs: []) 应序列化为 \"cron_jobs\":[]，实际: %s", string(rawEmpty))
		}
		var decEmpty pluginsdk.InitResponse
		if err := json.Unmarshal(rawEmpty, &decEmpty); err != nil {
			t.Fatalf("unmarshal InitResponse([]) 失败: %v", err)
		}
		if decEmpty.CronJobs == nil || len(decEmpty.CronJobs) != 0 {
			t.Fatalf("InitResponse([]) 反序列化后 CronJobs 应为非 nil 空切片，实际: %#v", decEmpty.CronJobs)
		}

		// 3. 非空切片 -> 正常序列化与反序列化
		rawNonEmpty, err := json.Marshal(pluginsdk.InitResponse{
			OK:       true,
			Enabled:  true,
			CronJobs: []pluginsdk.CronJobSpec{sampleJob},
		})
		if err != nil {
			t.Fatalf("marshal InitResponse(non-empty) 失败: %v", err)
		}
		var decNonEmpty pluginsdk.InitResponse
		if err := json.Unmarshal(rawNonEmpty, &decNonEmpty); err != nil {
			t.Fatalf("unmarshal InitResponse(non-empty) 失败: %v", err)
		}
		if len(decNonEmpty.CronJobs) != 1 || decNonEmpty.CronJobs[0] != sampleJob {
			t.Fatalf("InitResponse(non-empty) 反序列化不匹配: got=%#v want=%#v", decNonEmpty.CronJobs, sampleJob)
		}

		// 4. 兼容旧插件：JSON 缺省 cron_jobs 字段 -> 反序列化为 nil
		var decLegacy pluginsdk.InitResponse
		if err := json.Unmarshal([]byte(`{"ok":true,"enabled":true}`), &decLegacy); err != nil {
			t.Fatalf("unmarshal legacy InitResponse 失败: %v", err)
		}
		if decLegacy.CronJobs != nil {
			t.Fatalf("旧插件缺省 cron_jobs 时反序列化应为 nil，实际: %#v", decLegacy.CronJobs)
		}
	})

	t.Run("HealthResponse_NilVsEmptyVsNonEmptyVsOmitted", func(t *testing.T) {
		// 1. nil 切片 -> "cron_jobs":null -> 反序列化为 nil
		rawNil, err := json.Marshal(pluginsdk.HealthResponse{
			OK:       true,
			PluginID: "DemoPlugin",
			Version:  "1.0.0",
			Enabled:  true,
			CronJobs: nil,
		})
		if err != nil {
			t.Fatalf("marshal HealthResponse(nil) 失败: %v", err)
		}
		if !strings.Contains(string(rawNil), `"cron_jobs":null`) {
			t.Fatalf("HealthResponse(CronJobs: nil) 应序列化为 \"cron_jobs\":null，实际: %s", string(rawNil))
		}
		var decNil pluginsdk.HealthResponse
		if err := json.Unmarshal(rawNil, &decNil); err != nil {
			t.Fatalf("unmarshal HealthResponse(null) 失败: %v", err)
		}
		if decNil.CronJobs != nil {
			t.Fatalf("HealthResponse(null) 反序列化后 CronJobs 应为 nil，实际: %#v", decNil.CronJobs)
		}

		// 2. 非 nil 空切片 []CronJobSpec{} -> "cron_jobs":[] -> 反序列化为非 nil 空切片
		rawEmpty, err := json.Marshal(pluginsdk.HealthResponse{
			OK:       true,
			PluginID: "DemoPlugin",
			Version:  "1.0.0",
			Enabled:  true,
			CronJobs: []pluginsdk.CronJobSpec{},
		})
		if err != nil {
			t.Fatalf("marshal HealthResponse(empty) 失败: %v", err)
		}
		if !strings.Contains(string(rawEmpty), `"cron_jobs":[]`) {
			t.Fatalf("HealthResponse(CronJobs: []) 应序列化为 \"cron_jobs\":[]，实际: %s", string(rawEmpty))
		}
		var decEmpty pluginsdk.HealthResponse
		if err := json.Unmarshal(rawEmpty, &decEmpty); err != nil {
			t.Fatalf("unmarshal HealthResponse([]) 失败: %v", err)
		}
		if decEmpty.CronJobs == nil || len(decEmpty.CronJobs) != 0 {
			t.Fatalf("HealthResponse([]) 反序列化后 CronJobs 应为非 nil 空切片，实际: %#v", decEmpty.CronJobs)
		}

		// 3. 非空切片 -> 正常序列化与反序列化
		rawNonEmpty, err := json.Marshal(pluginsdk.HealthResponse{
			OK:       true,
			PluginID: "DemoPlugin",
			Version:  "1.0.0",
			Enabled:  true,
			CronJobs: []pluginsdk.CronJobSpec{sampleJob},
		})
		if err != nil {
			t.Fatalf("marshal HealthResponse(non-empty) 失败: %v", err)
		}
		var decNonEmpty pluginsdk.HealthResponse
		if err := json.Unmarshal(rawNonEmpty, &decNonEmpty); err != nil {
			t.Fatalf("unmarshal HealthResponse(non-empty) 失败: %v", err)
		}
		if len(decNonEmpty.CronJobs) != 1 || decNonEmpty.CronJobs[0] != sampleJob {
			t.Fatalf("HealthResponse(non-empty) 反序列化不匹配: got=%#v want=%#v", decNonEmpty.CronJobs, sampleJob)
		}

		// 4. 兼容旧插件：JSON 缺省 cron_jobs 字段 -> 反序列化为 nil
		var decLegacy pluginsdk.HealthResponse
		if err := json.Unmarshal([]byte(`{"ok":true,"plugin_id":"DemoPlugin","version":"1.0.0","enabled":true,"uptime_sec":1}`), &decLegacy); err != nil {
			t.Fatalf("unmarshal legacy HealthResponse 失败: %v", err)
		}
		if decLegacy.CronJobs != nil {
			t.Fatalf("旧插件缺省 cron_jobs 时反序列化应为 nil，实际: %#v", decLegacy.CronJobs)
		}
	})
}

type dynamicCronSDKPlugin struct {
	mu       sync.RWMutex
	initJobs []pluginsdk.CronJobSpec
	rtJobs   []pluginsdk.CronJobSpec
}

func (p *dynamicCronSDKPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: pluginsdk.CurrentAPIVersion,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "DynCronSDK",
		Name:       "Dynamic Cron SDK Demo",
		Version:    "1.0.0",
		Binary:     "dyn-cron-sdk",
		CronJobs: []pluginsdk.CronJobSpec{
			{ID: "manifest_default", Name: "默认任务", Expr: "0 * * * *"},
		},
	}
}

func (p *dynamicCronSDKPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.mu.RLock()
	jobs := p.initJobs
	p.mu.RUnlock()
	return &pluginsdk.InitResponse{
		OK:       true,
		Enabled:  true,
		CronJobs: jobs,
	}, nil
}

func (p *dynamicCronSDKPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return nil
}

func (p *dynamicCronSDKPlugin) Stop(_ context.Context) error {
	return nil
}

func (p *dynamicCronSDKPlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	jobs := p.rtJobs
	p.mu.RUnlock()
	return true, nil, jobs
}

func TestIssue430_ServeWithOptionsPreservesEmptyVsNilCronJobs(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "mp-sdk-430-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	sock := filepath.Join(tmpDir, "plug.sock")
	const token = "tok-issue-430"

	plug := &dynamicCronSDKPlugin{
		initJobs: []pluginsdk.CronJobSpec{},
		rtJobs:   []pluginsdk.CronJobSpec{},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- pluginsdk.ServeWithOptions(ctx, pluginsdk.ServeOptions{
			PluginID:     "DynCronSDK",
			PluginSocket: sock,
			HostToken:    token,
		}, plug)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}()

	for i := 0; i < 50; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sock)
			},
		},
		Timeout: 3 * time.Second,
	}

	callInit := func() pluginsdk.InitResponse {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/init", strings.NewReader(`{"plugin_id":"DynCronSDK"}`))
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("调用 /_internal/init 失败: %v", err)
		}
		defer resp.Body.Close()
		var out pluginsdk.InitResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("解码 InitResponse 失败: %v", err)
		}
		return out
	}

	callHealth := func() pluginsdk.HealthResponse {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("调用 /_internal/health 失败: %v", err)
		}
		defer resp.Body.Close()
		var out pluginsdk.HealthResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("解码 HealthResponse 失败: %v", err)
		}
		return out
	}

	// 空切片 []CronJobSpec{} 必须经 HTTP 完整保真为非 nil 空切片
	initResp := callInit()
	if initResp.CronJobs == nil || len(initResp.CronJobs) != 0 {
		t.Fatalf("/_internal/init 返回空切片后应反序列化为非 nil 空切片，实际: %#v", initResp.CronJobs)
	}
	healthResp := callHealth()
	if healthResp.CronJobs == nil || len(healthResp.CronJobs) != 0 {
		t.Fatalf("/_internal/health 返回空切片后应反序列化为非 nil 空切片，实际: %#v", healthResp.CronJobs)
	}

	// nil 切片必须经 HTTP 完整保真为 nil
	plug.mu.Lock()
	plug.initJobs = nil
	plug.rtJobs = nil
	plug.mu.Unlock()

	initResp = callInit()
	if initResp.CronJobs != nil {
		t.Fatalf("/_internal/init 返回 nil 后应反序列化为 nil，实际: %#v", initResp.CronJobs)
	}
	healthResp = callHealth()
	if healthResp.CronJobs != nil {
		t.Fatalf("/_internal/health 返回 nil 后应反序列化为 nil，实际: %#v", healthResp.CronJobs)
	}
}
