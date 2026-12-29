package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type cronCapturingLogEntry struct {
	Scope  string
	Level  string
	Msg    string
	Fields map[string]any
}

type cronCapturingLogSink struct {
	mu      sync.Mutex
	entries []cronCapturingLogEntry
}

func (s *cronCapturingLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	s.entries = append(s.entries, cronCapturingLogEntry{
		Scope:  scope,
		Level:  level,
		Msg:    msg,
		Fields: cp,
	})
}

func (s *cronCapturingLogSink) Snapshot() []cronCapturingLogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]cronCapturingLogEntry, len(s.entries))
	copy(out, s.entries)
	return out
}

func newCronTestManager(t *testing.T, sink LogSink) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		Superuser:   "admin",
		CoreVersion: "test",
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Shutdown(context.Background())
	})
	return mgr
}

func TestCron_ParseAndMatch_StandardVixie(t *testing.T) {
	t.Run("month_and_dow_english_names_case_insensitive", func(t *testing.T) {
		// 2026-01-05 是周一，2026-02-07 是周六，2026-03-08 是周日，2026-04-06 是周一
		sched, err := parseCronExpr("30 9 * JaN-mAr MON-FRI")
		if err != nil {
			t.Fatalf("parseCronExpr 失败: %v", err)
		}
		if !sched.Matches(time.Date(2026, 1, 5, 9, 30, 0, 0, time.UTC)) {
			t.Fatal("1 月周一 09:30 应命中 JaN-mAr MON-FRI")
		}
		if !sched.Matches(time.Date(2026, 3, 6, 9, 30, 0, 0, time.UTC)) {
			t.Fatal("3 月周五 09:30 应命中 JaN-mAr MON-FRI")
		}
		if sched.Matches(time.Date(2026, 2, 7, 9, 30, 0, 0, time.UTC)) {
			t.Fatal("2 月周六不应命中 MON-FRI")
		}
		if sched.Matches(time.Date(2026, 3, 8, 9, 30, 0, 0, time.UTC)) {
			t.Fatal("3 月周日不应命中 MON-FRI")
		}
		if sched.Matches(time.Date(2026, 4, 6, 9, 30, 0, 0, time.UTC)) {
			t.Fatal("4 月周一不应命中 JaN-mAr")
		}

		// 逗号列表与步长
		listSched, err := parseCronExpr("0 8 * jan,apr,JUL,oct mon,wed,FRI")
		if err != nil {
			t.Fatalf("parseCronExpr 列表失败: %v", err)
		}
		// 2026-07-01 周三，2026-07-02 周四，2026-08-03 周一
		if !listSched.Matches(time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)) {
			t.Fatal("7 月周三 08:00 应命中")
		}
		if listSched.Matches(time.Date(2026, 7, 2, 8, 0, 0, 0, time.UTC)) {
			t.Fatal("7 月周四不应命中 mon,wed,FRI")
		}
		if listSched.Matches(time.Date(2026, 8, 3, 8, 0, 0, 0, time.UTC)) {
			t.Fatal("8 月不应命中 jan,apr,JUL,oct")
		}

		stepNameSched, err := parseCronExpr("0 10 * jan-dec/3 mon-fri/2")
		if err != nil {
			t.Fatalf("parseCronExpr 英文范围步长失败: %v", err)
		}
		// 2026-04-01 周三（4 月命中 jan-dec/3=1,4,7,10；周三命中 mon-fri/2=1,3,5）
		if !stepNameSched.Matches(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)) {
			t.Fatal("4 月周三 10:00 应命中 jan-dec/3 mon-fri/2")
		}
		// 2026-04-02 周四 不应命中
		if stepNameSched.Matches(time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)) {
			t.Fatal("4 月周四不应命中 mon-fri/2")
		}
	})

	t.Run("weekend_ranges_and_sunday_zero_or_seven", func(t *testing.T) {
		// 2026-06-19 周五，2026-06-20 周六，2026-06-21 周日，2026-06-22 周一
		fri := time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)
		sat := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
		sun := time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC)
		mon := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)

		satSun, err := parseCronExpr("0 12 * * sat-sun")
		if err != nil {
			t.Fatalf("sat-sun 应合法: %v", err)
		}
		if satSun.Matches(fri) || !satSun.Matches(sat) || !satSun.Matches(sun) || satSun.Matches(mon) {
			t.Fatalf("sat-sun 匹配结果异常: fri=%v sat=%v sun=%v mon=%v",
				satSun.Matches(fri), satSun.Matches(sat), satSun.Matches(sun), satSun.Matches(mon))
		}

		friSun, err := parseCronExpr("0 12 * * FRI-SUN")
		if err != nil {
			t.Fatalf("FRI-SUN 应合法: %v", err)
		}
		if !friSun.Matches(fri) || !friSun.Matches(sat) || !friSun.Matches(sun) || friSun.Matches(mon) {
			t.Fatalf("FRI-SUN 匹配结果异常")
		}

		monSun, err := parseCronExpr("0 12 * * mon-sun")
		if err != nil {
			t.Fatalf("mon-sun 应合法: %v", err)
		}
		for d := 0; d < 7; d++ {
			day := time.Date(2026, 6, 15+d, 12, 0, 0, 0, time.UTC)
			if !monSun.Matches(day) {
				t.Fatalf("mon-sun 应覆盖全周每一天，漏掉 %s", day.Weekday())
			}
		}

		sunTue, err := parseCronExpr("0 12 * * sun-tue")
		if err != nil {
			t.Fatalf("sun-tue 应合法: %v", err)
		}
		tue := time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)
		wed := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
		if !sunTue.Matches(sun) || !sunTue.Matches(mon) || !sunTue.Matches(tue) || sunTue.Matches(wed) || sunTue.Matches(sat) {
			t.Fatalf("sun-tue 应精确命中周日~周二")
		}

		// 0 与 7 均代表周日（而非 APScheduler 的 0=周一）
		sunZero, err := parseCronExpr("0 12 * * 0")
		if err != nil {
			t.Fatal(err)
		}
		sunSeven, err := parseCronExpr("0 12 * * 7")
		if err != nil {
			t.Fatal(err)
		}
		if !sunZero.Matches(sun) || sunZero.Matches(mon) {
			t.Fatal("dow=0 必须代表周日且不匹配周一")
		}
		if !sunSeven.Matches(sun) || sunSeven.Matches(mon) {
			t.Fatal("dow=7 必须代表周日且不匹配周一")
		}
	})

	t.Run("dom_and_dow_or_semantics_with_names", func(t *testing.T) {
		sched, err := parseCronExpr("0 12 15 * mon")
		if err != nil {
			t.Fatal(err)
		}
		// 2026-07-15 为周三（仅命中 dom）-> Vixie OR 应为 true
		if !sched.Matches(time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)) {
			t.Fatal("仅命中 dom(15日/周三) 按 Vixie OR 应为 true")
		}
		// 2026-06-22 为周一（仅命中 dow）-> Vixie OR 应为 true
		if !sched.Matches(time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)) {
			t.Fatal("仅命中 dow(22日/周一) 按 Vixie OR 应为 true")
		}
		// 2026-06-16 为周二（两者均不命中）-> false
		if sched.Matches(time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)) {
			t.Fatal("dom 与 dow 均不命中应为 false")
		}
	})
}

func TestCron_RejectInvalidExprs_AndParityWithSDK(t *testing.T) {
	matrix := []struct {
		expr      string
		wantValid bool
	}{
		{"* * * * *", true},
		{"*/5 * * * *", true},
		{"0 12 15 * 0", true},
		{"0 12 15 * 7", true},
		{"0 9 * jan-mar mon-fri", true},
		{"0 9 * * sat-sun", true},
		{"0 9 * * fri-sun", true},
		{"0 9 * * sun-tue", true},
		{"0 9 * * sun-sun", true},
		{"*/59 */23 */30 */11 */6", true},
		{"", false},
		{"   ", false},
		{"0 12 * *", false},
		{"0 0 12 * * *", false},
		{"0 0 last * *", false},
		{"0 0 ? * mon", false},
		{"0 9 * * mon-5", false},
		{"0 9 * * 1-fri", false},
		{"0 9 * jan-3 *", false},
		{"0 9 * 1-mar *", false},
		{"0 9 * * sat-mon", false},
		{"0 9 * * 5-1", false},
		{"0 9 * dec-jan *", false},
		{"*/0 * * * *", false},
		{"*/-1 * * * *", false},
		{"*/60 * * * *", false},
		{"0 */24 * * *", false},
		{"0 0 */31 * *", false},
		{"0 0 1 */12 *", false},
		{"0 0 * * */7", false},
		{"1-3/5 * * * *", false},
		{"0 9 * * mon-tue/5", false},
		{"0 9 * * 7/2", false},
		{"*/5/2 * * * *", false},
		{"0 0 * * 8", false},
		{"0 0 1 mon *", false},
		{"0 0 1 * jan", false},
		{"+5 * * * *", false},
	}

	for _, tc := range matrix {
		_, hostErr := parseCronExpr(tc.expr)
		sdkErr := pluginsdk.ValidateCronExpr(tc.expr)
		if (hostErr == nil) != tc.wantValid {
			t.Errorf("parseCronExpr(%q) err=%v, wantValid=%v", tc.expr, hostErr, tc.wantValid)
		}
		if (sdkErr == nil) != tc.wantValid {
			t.Errorf("pluginsdk.ValidateCronExpr(%q) err=%v, wantValid=%v", tc.expr, sdkErr, tc.wantValid)
		}
	}
}

func TestCron_DynamicInitValidationRejectsInvalidAndRollsBack(t *testing.T) {
	ctx := context.Background()
	sink := &cronCapturingLogSink{}
	mgr := newCronTestManager(t, sink)

	const (
		pluginID    = "CronValidateDemo"
		pluginToken = "tok-cron-validate"
	)

	initialCron := pluginsdk.CronJobSpec{
		ID:   "initial_job",
		Name: "Initial Valid Job",
		Expr: "*/10 * * * *",
	}
	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             "Cron Validate Demo",
		Version:          "1.0.0",
		StorageNamespace: pluginID,
		CronJobs:         []pluginsdk.CronJobSpec{initialCron},
	})

	var (
		mu            sync.Mutex
		initResp      = pluginsdk.InitResponse{OK: true, Enabled: true}
		healthResp    = pluginsdk.HealthResponse{OK: true, PluginID: pluginID, Version: "1.0.0", Enabled: true}
		cronTriggered = make(chan string, 8)
	)

	rt := &mockProxyRuntime{
		token: pluginToken,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/_internal/init":
				mu.Lock()
				payload := initResp
				mu.Unlock()
				raw, _ := json.Marshal(payload)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Request:    req,
				}, nil
			case req.URL.Path == "/_internal/health":
				mu.Lock()
				payload := healthResp
				mu.Unlock()
				raw, _ := json.Marshal(payload)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Request:    req,
				}, nil
			case strings.HasPrefix(req.URL.Path, "/_internal/cron/"):
				cronTriggered <- strings.TrimPrefix(req.URL.Path, "/_internal/cron/")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					Request:    req,
				}, nil
			}
		}),
	}

	mp.state = StateRunning
	mp.enabled = true
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(pluginID)] = mp
	mgr.namespaceOwners[normalizeNamespaceKey(pluginID)] = pluginID
	mgr.mu.Unlock()

	// 先落盘合法初始配置
	mu.Lock()
	initResp = pluginsdk.InitResponse{
		OK:       true,
		Enabled:  true,
		CronJobs: []pluginsdk.CronJobSpec{initialCron},
	}
	mu.Unlock()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"cron": "*/10 * * * *"}); err != nil {
		t.Fatalf("合法配置保存失败: %v", err)
	}

	// 1. 动态注册非法表达式（last / mon-5 / */60 / 空表达式）必须立即返回含 job ID 的错误、不写入 mp.cronJobs 并回滚旧配置
	badJobs := []struct {
		name string
		job  pluginsdk.CronJobSpec
	}{
		{"apscheduler_last", pluginsdk.CronJobSpec{ID: "job_last", Name: "Last", Expr: "0 0 last * *"}},
		{"mixed_mon_5", pluginsdk.CronJobSpec{ID: "job_mix", Name: "Mix", Expr: "0 9 * * mon-5"}},
		{"bad_step_60", pluginsdk.CronJobSpec{ID: "job_step", Name: "Step", Expr: "*/60 * * * *"}},
		{"empty_expr", pluginsdk.CronJobSpec{ID: "job_empty", Name: "Empty", Expr: ""}},
	}
	for _, tc := range badJobs {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			initResp = pluginsdk.InitResponse{
				OK:       true,
				Enabled:  true,
				CronJobs: []pluginsdk.CronJobSpec{tc.job},
			}
			mu.Unlock()

			err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"cron": tc.job.Expr})
			if err == nil {
				t.Fatalf("用例 %s 期望 SavePluginConfig 返回错误，实际为 nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.job.ID) {
				t.Fatalf("错误应包含 job ID %q，实际: %v", tc.job.ID, err)
			}
			// 确认原合法 cronJobs 未被非法任务覆盖
			det := mgr.GetPluginDetail(pluginID)
			if det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != initialCron.ID {
				t.Fatalf("非法动态 cron 不应入表，应保持原 %s，实际: %+v", initialCron.ID, det)
			}
			// 确认持久化配置已回滚至合法旧值
			cfg, cfgErr := mgr.GetPluginConfig(ctx, pluginID)
			if cfgErr != nil || cfg["cron"] != "*/10 * * * *" {
				t.Fatalf("配置未回滚至旧值: cfg=%+v err=%v", cfg, cfgErr)
			}
		})
	}

	// 2. 动态注册合法英文名称表达式 -> 成功入表并按 Vixie 语义触发
	mu.Lock()
	initResp = pluginsdk.InitResponse{
		OK:      true,
		Enabled: true,
		CronJobs: []pluginsdk.CronJobSpec{
			{ID: "job_weekend", Name: "Weekend", Expr: "30 8 * jun sat-sun"},
		},
	}
	mu.Unlock()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"cron": "30 8 * jun sat-sun"}); err != nil {
		t.Fatalf("合法英文名称动态 cron 保存失败: %v", err)
	}
	lastFired := make(map[string]string)
	// 2026-06-21 为周日 08:30 -> 命中
	mgr.tickCronOnce(ctx, time.Date(2026, 6, 21, 8, 30, 0, 0, time.UTC), lastFired)
	select {
	case got := <-cronTriggered:
		if got != "job_weekend" {
			t.Fatalf("期望触发 job_weekend，实际: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待 job_weekend 触发超时")
	}

	// 3. 心跳上报非空非法表达式 -> 拒绝覆盖既有合法 cronJobs，并记录去重告警
	mu.Lock()
	healthResp = pluginsdk.HealthResponse{
		OK:       true,
		PluginID: pluginID,
		Version:  "1.0.0",
		Enabled:  true,
		CronJobs: []pluginsdk.CronJobSpec{
			{ID: "job_bad_health", Name: "Bad Health", Expr: "0 0 last * *"},
		},
	}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	mgr.syncPluginRuntimeStatus(ctx, mp, rt) // 第二次应被去重不重复刷屏

	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job_weekend" {
		t.Fatalf("心跳上报非法表达式不应覆盖已有合法 cronJobs，实际: %+v", det)
	}
	healthWarns := 0
	for _, entry := range sink.Snapshot() {
		if entry.Level == "WARN" && entry.Fields["source"] == "health" && entry.Fields["job_id"] == "job_bad_health" {
			healthWarns++
		}
	}
	if healthWarns != 1 {
		t.Fatalf("心跳非法 cron 连续上报两次应去重仅记录 1 次告警，实际 %d 次: %+v", healthWarns, sink.Snapshot())
	}
}

func TestCron_TickCronOnce_InvalidExprWarnDedupAndCooldown(t *testing.T) {
	ctx := context.Background()
	sink := &cronCapturingLogSink{}
	mgr := newCronTestManager(t, sink)
	mgr.cronWarnCooldown = 10 * time.Minute

	const pluginID = "CronTickWarnDemo"
	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             "Cron Tick Warn Demo",
		Version:          "1.0.0",
		StorageNamespace: pluginID,
	})
	mp.state = StateRunning
	mp.enabled = true
	// 模拟绕过前置校验直接残留于内存中的非法表达式
	mp.cronJobs = []pluginsdk.CronJobSpec{
		{ID: "broken_job", Name: "Broken", Expr: "0 0 last * *"},
	}
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(pluginID)] = mp
	mgr.mu.Unlock()

	lastFired := make(map[string]string)
	t0 := time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC)

	countTickWarns := func() int {
		n := 0
		for _, entry := range sink.Snapshot() {
			if entry.Level == "WARN" && entry.Fields["source"] == "tick" && entry.Fields["job_id"] == "broken_job" {
				n++
			}
		}
		return n
	}

	// 连续 5 次每 30 秒扫描：只应告警 1 次（防刷屏）
	for i := 0; i < 5; i++ {
		mgr.tickCronOnce(ctx, t0.Add(time.Duration(i)*30*time.Second), lastFired)
	}
	if got := countTickWarns(); got != 1 {
		t.Fatalf("冷却期内连续 5 次 tickCronOnce 期望去重为 1 次告警，实际 %d 次", got)
	}

	// 超过冷却窗口（10m）后再次告警：累计 2 次
	mgr.tickCronOnce(ctx, t0.Add(11*time.Minute), lastFired)
	if got := countTickWarns(); got != 2 {
		t.Fatalf("超过冷却窗口后应再次告警（期望 2 次），实际 %d 次", got)
	}

	// 非法表达式变更为另一种非法表达式 -> 立即告警：累计 3 次
	mp.mu.Lock()
	mp.cronJobs = []pluginsdk.CronJobSpec{
		{ID: "broken_job", Name: "Broken2", Expr: "0 9 * * mon-5"},
	}
	mp.mu.Unlock()
	mgr.tickCronOnce(ctx, t0.Add(12*time.Minute), lastFired)
	if got := countTickWarns(); got != 3 {
		t.Fatalf("非法表达式变更后应立即告警（期望 3 次），实际 %d 次", got)
	}

	// 恢复合法表达式后清理告警状态；随后若再次变为同一非法表达式，即使在冷却窗口内也应立即重新告警（累计 4 次）
	mp.mu.Lock()
	mp.cronJobs = []pluginsdk.CronJobSpec{
		{ID: "broken_job", Name: "Fixed", Expr: "0 0 1 1 *"},
	}
	mp.mu.Unlock()
	mgr.tickCronOnce(ctx, t0.Add(13*time.Minute), lastFired)

	mp.mu.Lock()
	mp.cronJobs = []pluginsdk.CronJobSpec{
		{ID: "broken_job", Name: "BrokenAgain", Expr: "0 9 * * mon-5"},
	}
	mp.mu.Unlock()
	mgr.tickCronOnce(ctx, t0.Add(14*time.Minute), lastFired)
	if got := countTickWarns(); got != 4 {
		t.Fatalf("恢复合法后再次出现非法表达式应立即告警（期望 4 次），实际 %d 次", got)
	}
}

func TestCron_ReloadPlugin_RejectsInvalidManifestCron(t *testing.T) {
	ctx := context.Background()
	mgr := newCronTestManager(t, nil)

	const pluginID = "ReloadCronDemo"
	plugDir := filepath.Join(mgr.cfg.PluginsDir, pluginID)
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	validYAML := `api_version: 1
runtime: binary
id: ReloadCronDemo
name: Reload Cron Demo
version: 1.0.0
binary: demo
cron_jobs:
  - id: sync_job
    name: Sync
    expr: "0 9 * * mon-fri"
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(validYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := pluginsdk.LoadManifestFile(filepath.Join(plugDir, "manifest.yaml"))
	if err != nil {
		t.Fatalf("合法 manifest 加载失败: %v", err)
	}
	if _, err := mgr.registerOrUpdateManagedPlugin(plugDir, *manifest, nil, InstalledPluginMeta{}); err != nil {
		t.Fatalf("registerOrUpdateManagedPlugin 失败: %v", err)
	}

	// 将磁盘 manifest.yaml 改为包含非法 cron 表达式 -> ReloadPlugin 必须报错拒绝
	invalidYAML := `api_version: 1
runtime: binary
id: ReloadCronDemo
name: Reload Cron Demo
version: 1.0.0
binary: demo
cron_jobs:
  - id: bad_reload_job
    name: Bad Reload
    expr: "0 0 * * */7"
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(invalidYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	reloadErr := mgr.ReloadPlugin(ctx, pluginID)
	if reloadErr == nil {
		t.Fatal("ReloadPlugin 遇到非法 manifest.cron_jobs 应报错拒绝")
	}
	if !strings.Contains(reloadErr.Error(), "bad_reload_job") {
		t.Fatalf("ReloadPlugin 错误应包含 job ID，实际: %v", reloadErr)
	}
	// 确认内存中的旧合法 cron_jobs 未被覆盖
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "sync_job" {
		t.Fatalf("ReloadPlugin 失败后内存 cron_jobs 应保持原 sync_job，实际: %+v", det)
	}
}

func TestCron_DiscoverAndWatchdog_RejectsInvalidCron(t *testing.T) {
	ctx := context.Background()
	sink := &cronCapturingLogSink{}
	mgr := newCronTestManager(t, sink)
	mgr.cfg.HealthInterval = 20 * time.Millisecond
	mgr.cfg.ResourceCheckInterval = time.Hour

	// 1. Discover 遇非法静态 manifest.cron_jobs 必须拒绝加载并记录诊断
	badDir := filepath.Join(mgr.cfg.PluginsDir, "BadDiscoverCron")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badManifest := `api_version: 1
runtime: binary
id: BadDiscoverCron
name: Bad Discover Cron
version: 1.0.0
binary: demo
cron_jobs:
  - id: bad_static_job
    name: Bad Static
    expr: "0 0 last * *"
`
	if err := os.WriteFile(filepath.Join(badDir, "manifest.yaml"), []byte(badManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 不应因单个坏插件整体失败: %v", err)
	}
	if det := mgr.GetPluginDetail("BadDiscoverCron"); det != nil {
		t.Fatalf("包含非法 manifest.cron_jobs 的插件不应被加载，实际: %+v", det)
	}
	foundDiag := false
	for _, d := range mgr.ListDiscoveryDiagnostics() {
		if strings.Contains(d.Reason, "bad_static_job") {
			foundDiag = true
			break
		}
	}
	if !foundDiag {
		t.Fatalf("Discover 诊断应包含非法 job ID，实际: %+v", mgr.ListDiscoveryDiagnostics())
	}

	// 2. Watchdog 周期心跳上报非法非空表达式 -> 拒绝覆盖原有合法 cronJobs 且只记 1 次去重告警
	const pluginID = "WatchdogBadCron"
	goodJob := pluginsdk.CronJobSpec{ID: "good_job", Name: "Good", Expr: "*/5 * * * *"}
	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             "Watchdog Bad Cron",
		Version:          "1.0.0",
		StorageNamespace: pluginID,
		CronJobs:         []pluginsdk.CronJobSpec{goodJob},
	})
	var healthHits int
	var hitMu sync.Mutex
	rt := &mockProxyRuntime{
		token: "tok-wd-bad-cron",
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hitMu.Lock()
			healthHits++
			hitMu.Unlock()
			raw, _ := json.Marshal(pluginsdk.HealthResponse{
				OK:       true,
				PluginID: pluginID,
				Version:  "1.0.0",
				Enabled:  true,
				CronJobs: []pluginsdk.CronJobSpec{
					{ID: "bad_wd_job", Name: "Bad WD", Expr: "0 9 * * mon-5"},
				},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Request:    req,
			}, nil
		}),
	}
	mp.state = StateRunning
	mp.enabled = true
	mp.startedAt = time.Now()
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(pluginID)] = mp
	mgr.mu.Unlock()

	wdCtx, wdCancel := context.WithCancel(ctx)
	wdDone := make(chan struct{})
	waitCh := make(chan error)
	go mgr.runWatchdog(wdCtx, mp, waitCh, wdDone)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hitMu.Lock()
		n := healthHits
		hitMu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	wdCancel()
	select {
	case <-wdDone:
	case <-time.After(2 * time.Second):
		t.Fatal("等待 runWatchdog 退出超时")
	}

	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != goodJob.ID {
		t.Fatalf("Watchdog 心跳非法 cron 不应覆盖既有 good_job，实际: %+v", det)
	}
	wdWarns := 0
	for _, entry := range sink.Snapshot() {
		if entry.Level == "WARN" && entry.Fields["source"] == "health" && entry.Fields["job_id"] == "bad_wd_job" {
			wdWarns++
		}
	}
	if wdWarns != 1 {
		t.Fatalf("Watchdog 多次心跳返回同一非法 cron 应去重仅记录 1 次告警，实际 %d 次", wdWarns)
	}
}
