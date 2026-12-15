package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// RankSubscribePlugin 是 MoviePilot-Neo-Go 官方融合榜单自动订阅插件。
type RankSubscribePlugin struct {
	mu       sync.RWMutex
	cfg      Config
	host     *pluginsdk.HostClient
	store    *RankStore
	testHTTP *http.Client // 仅单测注入

	runMu       sync.Mutex
	runningSrc  map[string]bool
	testCoolMu  sync.Mutex
	lastTestAt  map[string]time.Time
}

func NewPlugin() *RankSubscribePlugin {
	return &RankSubscribePlugin{
		cfg:        DefaultConfig(),
		store:      NewRankStore(),
		runningSrc: make(map[string]bool),
		lastTestAt: make(map[string]time.Time),
	}
}

func (p *RankSubscribePlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:       pluginsdk.CurrentAPIVersion,
		Runtime:          pluginsdk.RuntimeBinary,
		ID:               "RankSubscribe",
		StorageNamespace: "RankSubscribe",
		Name:             "榜单自动订阅助手",
		Version:          "1.0.0",
		MinCoreVersion:   "2.0.0",
		Description:      "融合豆瓣、猫眼、Bangumi、Mikan、Netflix、AniList 与自定义 RSS 七大影视动漫榜单，提供独立 Cron 调度、防限流、严格季号与全季订阅、两级规则覆写、四重查重与黑名单闭环。",
		Author:           "4Nest",
		AuthorURL:        "https://github.com/4Nest",
		Icon:             "rss.png",
		Label:            "订阅,榜单,豆瓣,猫眼,番剧,自动化",
		Order:            15,
		AuthLevel:        1,
		Binary:           "ranksubscribe",
		Permissions: []string{
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
			pluginsdk.PermConfigRead,
			pluginsdk.PermConfigWrite,
			pluginsdk.PermMediaRecognize,
			pluginsdk.PermMetadataRead,
			pluginsdk.PermSiteRead,
			pluginsdk.PermDownloaderRead,
			pluginsdk.PermStorageRead,
			pluginsdk.PermMediaServerRead,
			pluginsdk.PermSubscribeRead,
			pluginsdk.PermSubscribeWrite,
			pluginsdk.PermNotifySend,
			pluginsdk.PermUIESM,
		},
		Resources: pluginsdk.ResourcesSpec{MaxMemoryMB: 512},
		WorkflowActions: []pluginsdk.WorkflowActionSpec{
			{
				ID:          "run_source",
				Name:        "执行榜单自动订阅",
				Description: "触发指定数据源（或全部已启用来源）抓取榜单并执行自动订阅",
			},
		},
		MCPTools: []pluginsdk.MCPToolSpec{
			{
				Name:        "status",
				Description: "查询榜单自动订阅助手的各数据源状态、黑名单与历史统计",
				ReadOnly:    true,
			},
		},
		UI: pluginsdk.UISpec{
			Mode:          pluginsdk.RenderModeHybrid,
			ESMEntry:      "ui/dist/index.mjs",
			MountProtocol: pluginsdk.MountProtocolLegacyReact,
		},
	}
}

func (p *RankSubscribePlugin) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.mu.Lock()
	p.host = host
	p.cfg = mergeConfigFromMap(DefaultConfig(), req.Config)
	enabled := p.cfg.Global.Enabled
	nav := p.sidebarNavLocked()
	crons := p.cronJobsLocked()
	p.mu.Unlock()

	p.store.BindHost(ctx, host)

	pluginsdk.LogInfo("RankSubscribe 插件已初始化", map[string]any{
		"enabled":   enabled,
		"cron_jobs": len(crons),
	})
	return &pluginsdk.InitResponse{
		OK:         true,
		Enabled:    enabled,
		SidebarNav: nav,
		CronJobs:   crons,
	}, nil
}

func (p *RankSubscribePlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg.Global.Enabled, p.sidebarNavLocked(), p.cronJobsLocked()
}

func (p *RankSubscribePlugin) sidebarNavLocked() []pluginsdk.SidebarNavItem {
	if !p.cfg.Global.Enabled {
		return nil
	}
	return []pluginsdk.SidebarNavItem{
		{
			NavKey:     "main",
			Title:      "榜单订阅",
			Icon:       "rss",
			Section:    "automation",
			Permission: "manage",
			Order:      15,
		},
	}
}

// cronJobsLocked 为每个「总开关开启 + 来源开启 + 配置了非空 Cron + 有有效规则」的数据源注册独立定时任务。
func (p *RankSubscribePlugin) cronJobsLocked() []pluginsdk.CronJobSpec {
	if !p.cfg.Global.Enabled {
		return nil
	}
	var jobs []pluginsdk.CronJobSpec
	for _, sid := range AllSourceIDs {
		sc := p.cfg.Sources[sid]
		if !sc.Enabled || strings.TrimSpace(sc.Cron) == "" || !hasActiveRule(sid, sc) {
			continue
		}
		jobs = append(jobs, pluginsdk.CronJobSpec{
			ID:          "RankSubscribe_" + sid,
			Name:        "榜单自动订阅 · " + SourceDisplayName(sid),
			Expr:        strings.TrimSpace(sc.Cron),
			Action:      "/cron/" + sid,
			Description: fmt.Sprintf("按独立定时抓取 %s 并执行过滤去重自动订阅", SourceDisplayName(sid)),
		})
	}
	return jobs
}

func (p *RankSubscribePlugin) Stop(_ context.Context) error { return nil }

func (p *RankSubscribePlugin) UISchema(_ context.Context) (*pluginsdk.UISchema, error) {
	return &pluginsdk.UISchema{
		SchemaVersion: "1",
		PluginID:      "RankSubscribe",
		Title:         "榜单自动订阅助手",
		Subtitle:      "豆瓣 / 猫眼 / Bangumi / Mikan / Netflix / AniList / 自定义 RSS 七源聚合自动订阅",
		RenderMode:    pluginsdk.RenderModeHybrid,
		ESMEntry:      "ui/dist/index.mjs",
	}, nil
}

func (p *RankSubscribePlugin) getConfig() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func (p *RankSubscribePlugin) getHost() *pluginsdk.HostClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.host
}

// OnCron 响应宿主定时调度触发（每源独立 job_id: RankSubscribe_<sourceID>）。
func (p *RankSubscribePlugin) OnCron(ctx context.Context, jobID string) error {
	sid := strings.TrimPrefix(strings.TrimSpace(jobID), "RankSubscribe_")
	if sid == "" || sid == jobID {
		_, err := p.runSources(ctx, "all", false)
		return err
	}
	_, err := p.runSources(ctx, sid, false)
	return err
}

func (p *RankSubscribePlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	status, payload, err := p.dispatchAction(ctx, req.Action, req.Method, req.Body)
	if err != nil {
		return pluginsdk.JSON(http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
	}
	return pluginsdk.JSON(status, payload)
}

func (p *RankSubscribePlugin) dispatchAction(ctx context.Context, actionPath, method string, body []byte) (int, any, error) {
	clean := "/" + strings.Trim(strings.TrimSpace(actionPath), "/")

	switch {
	// 工作流节点入口：/workflow/run_source
	case clean == "/workflow/run_source" && method == http.MethodPost:
		var req struct {
			Params struct {
				SourceID string `json:"source_id"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		sid := strings.TrimSpace(req.Params.SourceID)
		if sid == "" {
			sid = "all"
		}
		res, err := p.runSources(ctx, sid, true)
		if err != nil {
			return http.StatusOK, map[string]any{"success": false, "message": err.Error()}, nil
		}
		return http.StatusOK, res, nil

	// MCP 只读查询工具：/mcp/status
	case clean == "/mcp/status" && method == http.MethodPost:
		var req struct {
			SourceID string `json:"source_id"`
		}
		_ = json.Unmarshal(body, &req)
		return http.StatusOK, p.buildStatusPayload(strings.TrimSpace(req.SourceID)), nil

	// 动态 Cron 动作路由：/cron/<sourceID>
	case strings.HasPrefix(clean, "/cron/") && method == http.MethodPost:
		sid := strings.TrimPrefix(clean, "/cron/")
		res, err := p.runSources(ctx, sid, false)
		if err != nil {
			return http.StatusOK, map[string]any{"success": false, "message": err.Error()}, nil
		}
		return http.StatusOK, res, nil

	case clean == "/providers" && method == http.MethodGet:
		return http.StatusOK, map[string]any{"providers": ListProviderSpecs()}, nil

	case clean == "/options" && method == http.MethodGet:
		return http.StatusOK, p.loadHostOptions(ctx), nil

	case clean == "/config" && method == http.MethodGet:
		return http.StatusOK, p.getConfig(), nil

	case clean == "/config" && (method == http.MethodPost || method == http.MethodPut):
		return p.handleSaveConfig(ctx, body)

	case clean == "/config/reset" && method == http.MethodPost:
		return p.handleResetConfig(ctx, body)

	case clean == "/status" && method == http.MethodGet:
		return http.StatusOK, p.buildStatusPayload(""), nil

	case clean == "/run" && method == http.MethodPost:
		var req struct {
			SourceID string `json:"source_id"`
			DryRun   bool   `json:"dry_run"`
		}
		_ = json.Unmarshal(body, &req)
		sid := strings.TrimSpace(req.SourceID)
		if sid == "" {
			sid = "all"
		}
		res, err := p.runSourcesWithOptions(ctx, sid, true, RunPipelineOptions{DryRun: req.DryRun})
		if err != nil {
			return http.StatusOK, map[string]any{"success": false, "message": err.Error()}, nil
		}
		return http.StatusOK, res, nil

	case clean == "/test" && method == http.MethodPost:
		return p.handleTestConnectivity(ctx, body)

	case clean == "/rules/export" && method == http.MethodPost:
		return p.handleExportRules(body)

	case clean == "/rules/import" && method == http.MethodPost:
		return p.handleImportRules(ctx, body)

	// 历史管理
	case clean == "/history" && method == http.MethodGet:
		return http.StatusOK, map[string]any{"items": p.store.ListHistory()}, nil

	case clean == "/history/delete" && method == http.MethodPost:
		var req struct {
			Uniques []string `json:"uniques"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
		}
		n := p.store.DeleteHistory(ctx, req.Uniques)
		return http.StatusOK, map[string]any{"success": true, "deleted": n}, nil

	case clean == "/history/clear-unrecognized" && method == http.MethodPost:
		n := p.store.ClearHistoryByStatus(ctx, map[string]bool{
			StatusUnrecognized: true,
			StatusError:        true,
		})
		return http.StatusOK, map[string]any{"success": true, "deleted": n}, nil

	case clean == "/history/clear-all" && method == http.MethodPost:
		p.store.ClearAllHistoryAndLedger(ctx)
		return http.StatusOK, map[string]any{"success": true, "message": "已清空全部订阅历史与成功账本（黑名单保留）"}, nil

	case clean == "/history/recognize" && method == http.MethodPost:
		return p.handleHistoryReRecognize(ctx, body)

	case clean == "/history/supplement" && method == http.MethodPost:
		return p.handleHistorySupplement(ctx, body)

	// 订阅管理
	case clean == "/subscribes" && method == http.MethodGet:
		return p.handleListSubscribes(ctx)

	case clean == "/subscribes/state" && method == http.MethodPost:
		return p.handleSubscribesState(ctx, body)

	case clean == "/subscribes/delete" && method == http.MethodPost:
		return p.handleSubscribesDelete(ctx, body)

	case clean == "/subscribes/block" && method == http.MethodPost:
		return p.handleSubscribesBlock(ctx, body)

	// 黑名单管理
	case clean == "/blacklist" && method == http.MethodGet:
		return http.StatusOK, map[string]any{"items": p.store.ListBlacklist()}, nil

	case clean == "/blacklist/add" && method == http.MethodPost:
		return p.handleBlacklistAdd(ctx, body)

	case clean == "/blacklist/delete" && method == http.MethodPost:
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
		}
		n := p.store.DeleteBlacklist(ctx, req.IDs)
		return http.StatusOK, map[string]any{"success": true, "deleted": n}, nil
	}

	return http.StatusNotFound, map[string]any{"success": false, "message": "未知动作: " + clean}, nil
}

func (p *RankSubscribePlugin) loadHostOptions(ctx context.Context) map[string]any {
	host := p.getHost()
	out := map[string]any{
		"filter_groups":      []string{},
		"downloaders":        []string{},
		"target_storages":    []string{"local", "u115"},
		"sites":              []pluginsdk.SiteSummary{},
		"proxy_enabled":      false,
		"library_ready":      false,
		"library_item_count": int64(0),
		"media_server_count": 0,
	}
	if host == nil {
		return out
	}
	if opts, err := host.GetMetadataOptions(ctx); err == nil && opts != nil {
		if len(opts.FilterGroups) > 0 {
			out["filter_groups"] = opts.FilterGroups
		}
		if len(opts.Downloaders) > 0 {
			out["downloaders"] = opts.Downloaders
		}
		if len(opts.TargetStorages) > 0 {
			out["target_storages"] = opts.TargetStorages
		}
		out["proxy_enabled"] = opts.ProxyEnabled
		out["library_ready"] = opts.LibraryReady
		out["library_item_count"] = opts.LibraryItemCount
		out["media_server_count"] = opts.MediaServerCount
	}
	if sites, err := host.ListSites(ctx); err == nil && sites != nil {
		out["sites"] = sites
	}
	return out
}

func (p *RankSubscribePlugin) handleSaveConfig(ctx context.Context, body []byte) (int, any, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		msg := "配置 JSON 格式无效"
		if err != nil {
			msg += ": " + err.Error()
		}
		return http.StatusBadRequest, map[string]any{"success": false, "message": msg}, nil
	}
	if verr := ValidateRawConfigPayload(raw, p.getConfig()); verr != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": verr.Error()}, nil
	}
	next := mergeConfigFromMap(DefaultConfig(), raw)
	warnings := next.SanitizeAndDetectIdle()
	runNow := next.Global.RunOnSave
	next.Global.RunOnSave = false // 一次性标志保存后自动复位

	p.mu.Lock()
	p.cfg = next
	host := p.host
	p.mu.Unlock()

	if host != nil {
		if err := host.ConfigSave(ctx, next.toConfigMap()); err != nil {
			return http.StatusInternalServerError, map[string]any{"success": false, "message": "保存配置失败: " + err.Error()}, nil
		}
	}
	if runNow && next.Global.Enabled {
		go func() {
			_, _ = p.runSources(context.Background(), "all", false)
		}()
	}
	return http.StatusOK, map[string]any{
		"success":  true,
		"config":   next,
		"warnings": warnings,
		"message":  "配置已保存并更新调度",
	}, nil
}

func (p *RankSubscribePlugin) handleResetConfig(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		SourceID string `json:"source_id"`
	}
	_ = json.Unmarshal(body, &req)
	def := DefaultConfig()
	p.mu.Lock()
	if sid := strings.TrimSpace(req.SourceID); sid != "" {
		if dsc, ok := def.Sources[sid]; ok {
			p.cfg.Sources[sid] = dsc
		}
	} else {
		p.cfg = def
	}
	cur := p.cfg
	host := p.host
	p.mu.Unlock()
	if host != nil {
		_ = host.ConfigSave(ctx, cur.toConfigMap())
	}
	return http.StatusOK, map[string]any{
		"success": true,
		"config":  cur,
		"message": "已还原默认配置（历史与黑名单保留）",
	}, nil
}

func (p *RankSubscribePlugin) buildStatusPayload(filterSourceID string) map[string]any {
	cfg := p.getConfig()
	runMap := p.store.GetAllRunStatus()
	sources := make([]map[string]any, 0, len(AllSourceIDs))
	for _, sid := range AllSourceIDs {
		if filterSourceID != "" && sid != filterSourceID {
			continue
		}
		sc := cfg.Sources[sid]
		enabledRules := 0
		for _, r := range sc.Rules {
			if r.Enabled && r.Limit > 0 {
				enabledRules++
			}
		}
		st := runMap[sid]
		st.SourceID = sid
		sources = append(sources, map[string]any{
			"id":            sid,
			"name":          SourceDisplayName(sid),
			"enabled":       sc.Enabled,
			"cron":          sc.Cron,
			"notify":        sc.Notify,
			"rule_count":    len(sc.Rules),
			"enabled_rules": enabledRules,
			"run_status":    st,
		})
	}
	recent := p.store.ListHistory()
	var recentSubscribed []HistoryRecord
	for _, r := range recent {
		if r.Status == StatusSubscribed {
			recentSubscribed = append(recentSubscribed, r)
			if len(recentSubscribed) >= 5 {
				break
			}
		}
	}
	return map[string]any{
		"enabled":           cfg.Global.Enabled,
		"username":          cfg.Global.Username,
		"stats":             p.store.Stats(),
		"sources":           sources,
		"recent_subscribed": recentSubscribed,
	}
}

func (p *RankSubscribePlugin) runSources(ctx context.Context, sourceID string, allowDisabled bool) (map[string]any, error) {
	return p.runSourcesWithOptions(ctx, sourceID, allowDisabled, RunPipelineOptions{})
}

func (p *RankSubscribePlugin) runSourcesWithOptions(ctx context.Context, sourceID string, allowDisabled bool, opts RunPipelineOptions) (map[string]any, error) {
	cfg := p.getConfig()
	if !allowDisabled && !cfg.Global.Enabled {
		return map[string]any{"success": false, "message": "插件总开关未启用"}, nil
	}
	var targets []string
	if sourceID == "all" || sourceID == "" {
		for _, sid := range AllSourceIDs {
			if cfg.Sources[sid].Enabled {
				targets = append(targets, sid)
			}
		}
	} else {
		if _, ok := cfg.Sources[sourceID]; !ok {
			return nil, fmt.Errorf("未知数据源: %s", sourceID)
		}
		targets = []string{sourceID}
	}
	if len(targets) == 0 {
		return map[string]any{
			"success":          true,
			"dry_run":          opts.DryRun,
			"subscribed_count": 0,
			"processed_count":  0,
			"summary":          "暂无已启用的榜单数据源",
			"results":          []RunSourceResult{},
		}, nil
	}

	var results []RunSourceResult
	totalSub, totalProc := 0, 0
	var abortMessages []string
	for _, sid := range targets {
		p.runMu.Lock()
		if p.runningSrc[sid] {
			p.runMu.Unlock()
			continue
		}
		p.runningSrc[sid] = true
		p.runMu.Unlock()

		res, err := RunSourcePipelineWithOptions(ctx, p.getHost(), p.store, cfg, sid, p.testHTTP, opts)

		p.runMu.Lock()
		delete(p.runningSrc, sid)
		p.runMu.Unlock()

		if err != nil {
			pluginsdk.LogWarn("榜单数据源执行异常", map[string]any{"source_id": sid, "error": err.Error()})
			continue
		}
		if res != nil {
			results = append(results, *res)
			totalSub += res.Summary.Subscribed
			totalProc += res.Summary.Processed
			if res.AbortedReason != "" {
				abortMessages = append(abortMessages, fmt.Sprintf("[%s] %s", SourceDisplayName(sid), res.AbortedReason))
			}
		}
	}
	summaryText := fmt.Sprintf("已运行 %d 个来源，处理 %d 项，新增订阅 %d 项", len(results), totalProc, totalSub)
	if opts.DryRun {
		summaryText = fmt.Sprintf("核验试跑 %d 个来源，处理 %d 项，预计新增订阅 %d 项（未实际下单）", len(results), totalProc, totalSub)
	}
	if len(abortMessages) > 0 {
		summaryText += "；" + strings.Join(abortMessages, "；")
	}
	return map[string]any{
		"success":          len(abortMessages) == 0,
		"dry_run":          opts.DryRun,
		"aborted_reason":   strings.Join(abortMessages, "；"),
		"subscribed_count": totalSub,
		"processed_count":  totalProc,
		"summary":          summaryText,
		"results":          results,
	}, nil
}

func (p *RankSubscribePlugin) handleTestConnectivity(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		SourceID string        `json:"source_id"`
		Source   *SourceConfig `json:"source,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"ok": false, "message": err.Error()}, nil
	}
	sid := strings.TrimSpace(req.SourceID)
	cfg := p.getConfig()
	sc, ok := cfg.Sources[sid]
	if !ok {
		return http.StatusBadRequest, map[string]any{"ok": false, "message": "未知数据源: " + sid}, nil
	}
	if req.Source != nil {
		sc = *req.Source
	}

	// 防抖：单源连通测试 3 秒冷却（单测注入 testHTTP 时免防抖）
	if p.testHTTP == nil {
		p.testCoolMu.Lock()
		if last, ok := p.lastTestAt[sid]; ok && time.Since(last) < 3*time.Second {
			p.testCoolMu.Unlock()
			return http.StatusTooManyRequests, map[string]any{"ok": false, "message": "操作过于频繁，请 3 秒后再试"}, nil
		}
		p.lastTestAt[sid] = time.Now()
		p.testCoolMu.Unlock()
	}

	res, err := TestSourceConnectivity(ctx, p.getHost(), p.store, sc, sid, p.testHTTP)
	if err != nil {
		return http.StatusOK, map[string]any{"ok": false, "message": err.Error()}, nil
	}
	return http.StatusOK, res, nil
}

func (p *RankSubscribePlugin) handleExportRules(body []byte) (int, any, error) {
	var req struct {
		SourceID string `json:"source_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	cfg := p.getConfig()
	sc, ok := cfg.Sources[req.SourceID]
	if !ok {
		return http.StatusBadRequest, map[string]any{"success": false, "message": "未知数据源"}, nil
	}
	return http.StatusOK, RuleShareBundle{
		SourceID:      req.SourceID,
		PluginVersion: "1.0.0",
		ExportedAt:    time.Now().Format("2006-01-02 15:04:05"),
		Rules:         sc.Rules,
	}, nil
}

func (p *RankSubscribePlugin) handleImportRules(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		SourceID string          `json:"source_id"`
		Mode     string          `json:"mode"` // append | replace
		Bundle   RuleShareBundle `json:"bundle"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": "导入 JSON 解析失败: " + err.Error()}, nil
	}
	if req.SourceID == "" || req.Bundle.SourceID != req.SourceID {
		return http.StatusBadRequest, map[string]any{"success": false, "message": fmt.Sprintf("仅允许导入同源规则（当前 %s，导入包 %s）", req.SourceID, req.Bundle.SourceID)}, nil
	}
	for i, r := range req.Bundle.Rules {
		if verr := ValidateRankRule(req.SourceID, r, i); verr != nil {
			return http.StatusBadRequest, map[string]any{"success": false, "message": verr.Error()}, nil
		}
	}
	p.mu.Lock()
	sc := p.cfg.Sources[req.SourceID]
	if strings.EqualFold(req.Mode, "replace") {
		sc.Rules = append([]RankRule(nil), req.Bundle.Rules...)
	} else {
		existing := make(map[string]bool, len(sc.Rules))
		for _, r := range sc.Rules {
			existing[r.ID] = true
		}
		for _, r := range req.Bundle.Rules {
			if existing[r.ID] {
				continue
			}
			sc.Rules = append(sc.Rules, r)
		}
	}
	p.cfg.Sources[req.SourceID] = sc
	cur := p.cfg
	host := p.host
	p.mu.Unlock()
	if host != nil {
		_ = host.ConfigSave(ctx, cur.toConfigMap())
	}
	return http.StatusOK, map[string]any{"success": true, "config": cur, "rule_count": len(sc.Rules)}, nil
}

func (p *RankSubscribePlugin) handleHistoryReRecognize(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		Unique string `json:"unique"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	rec, ok := p.store.GetHistory(req.Unique)
	if !ok {
		return http.StatusNotFound, map[string]any{"success": false, "message": "历史记录不存在"}, nil
	}
	cfg := p.getConfig()
	sc := cfg.Sources[rec.SourceID]
	rule := RankRule{ID: rec.RuleID, Name: rec.RuleName, Enabled: true, Limit: 1}
	for _, r := range sc.Rules {
		if r.ID == rec.RuleID {
			rule = r
			break
		}
	}
	item := RankMediaItem{
		SourceID:       rec.SourceID,
		RuleID:         rec.RuleID,
		RuleName:       rec.RuleName,
		Title:          rec.Title,
		Year:           rec.Year,
		MediaType:      rec.MediaType,
		Season:         rec.Season,
		ExplicitSeason: rec.Season != nil,
		TMDBID:         rec.TMDBID,
		DoubanID:       rec.DoubanID,
		BangumiID:      rec.BangumiID,
		Poster:         rec.Poster,
		Vote:           rec.Vote,
	}
	created, status, subID := processSingleCandidate(ctx, p.getHost(), p.store, cfg, sc, rule, item, false)
	return http.StatusOK, map[string]any{
		"success":      true,
		"created":      len(created) > 0,
		"status":       status,
		"subscribe_id": subID,
		"titles":       created,
	}, nil
}

func (p *RankSubscribePlugin) handleHistorySupplement(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		Unique       string                 `json:"unique"`
		Title        string                 `json:"title"`
		MediaType    string                 `json:"media_type"`
		Year         string                 `json:"year"`
		TMDBID       int                    `json:"tmdb_id"`
		DoubanID     string                 `json:"douban_id"`
		BangumiID    int                    `json:"bangumi_id"`
		Season       *int                   `json:"season"`
		ExistOK      *bool                  `json:"exist_ok,omitempty"`
		Policy       *SubscribePolicyConfig `json:"policy,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	cfg := p.getConfig()
	if req.ExistOK != nil {
		cfg.Global.ExistLibraryOK = *req.ExistOK
	}
	sourceID := SourceDouban
	ruleName := "历史补充编辑"
	if old, ok := p.store.GetHistory(req.Unique); ok {
		sourceID = old.SourceID
		if old.RuleName != "" {
			ruleName = old.RuleName
		}
	}
	sc := cfg.Sources[sourceID]
	rule := RankRule{ID: "manual-supplement", Name: ruleName, Enabled: true, Limit: 1}
	if req.Policy != nil {
		pol := *req.Policy
		pol.Enabled = true
		if normalizeCNMediaType(req.MediaType) == "电影" {
			rule.SubscribePolicy.Movie = pol
		} else {
			rule.SubscribePolicy.TV = pol
		}
	}
	item := RankMediaItem{
		SourceID:       sourceID,
		RuleID:         rule.ID,
		RuleName:       ruleName,
		Title:          strings.TrimSpace(req.Title),
		Year:           strings.TrimSpace(req.Year),
		MediaType:      normalizeCNMediaType(req.MediaType),
		Season:         req.Season,
		ExplicitSeason: req.Season != nil,
		TMDBID:         req.TMDBID,
		DoubanID:       strings.TrimSpace(req.DoubanID),
		BangumiID:      req.BangumiID,
	}
	created, status, subID := processSingleCandidate(ctx, p.getHost(), p.store, cfg, sc, rule, item, true)
	return http.StatusOK, map[string]any{
		"success":      true,
		"created":      len(created) > 0,
		"status":       status,
		"subscribe_id": subID,
		"titles":       created,
	}, nil
}

func (p *RankSubscribePlugin) handleListSubscribes(ctx context.Context) (int, any, error) {
	host := p.getHost()
	if host == nil {
		return http.StatusOK, map[string]any{"items": []any{}}, nil
	}
	cfg := p.getConfig()
	all, err := host.ListSubscribes(ctx, cfg.Global.Username)
	if err != nil {
		return http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()}, nil
	}
	type managedSub struct {
		pluginsdk.SubscribeItem
		SourceID   string `json:"source_id"`
		SourceName string `json:"source_name"`
		RuleName   string `json:"rule_name,omitempty"`
	}
	out := make([]managedSub, 0, len(all))
	for _, s := range all {
		srcID := "unknown"
		srcName := "未知来源"
		ruleName := ""
		if own, ok := p.store.GetOwnership(s.ID); ok {
			srcID = own.SourceID
			srcName = SourceDisplayName(own.SourceID)
			ruleName = own.RuleName
		}
		out = append(out, managedSub{
			SubscribeItem: s,
			SourceID:      srcID,
			SourceName:    srcName,
			RuleName:      ruleName,
		})
	}
	return http.StatusOK, map[string]any{"items": out}, nil
}

func (p *RankSubscribePlugin) handleSubscribesState(ctx context.Context, body []byte) (int, any, error) {
	host := p.getHost()
	if host == nil {
		return http.StatusServiceUnavailable, map[string]any{"success": false, "message": "宿主未就绪"}, nil
	}
	var req pluginsdk.SetSubscribeStateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	res, err := host.SetSubscribeState(ctx, req)
	if err != nil {
		return http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()}, nil
	}
	return http.StatusOK, map[string]any{"success": true, "result": res}, nil
}

func (p *RankSubscribePlugin) handleSubscribesDelete(ctx context.Context, body []byte) (int, any, error) {
	host := p.getHost()
	if host == nil {
		return http.StatusServiceUnavailable, map[string]any{"success": false, "message": "宿主未就绪"}, nil
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	res, err := host.RemoveSubscribes(ctx, req.IDs)
	if err != nil {
		return http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()}, nil
	}
	p.store.DeleteOwnership(ctx, res.DeletedIDs)
	return http.StatusOK, map[string]any{"success": true, "result": res}, nil
}

// handleSubscribesBlock 先写黑名单再取消订阅（遵循 ASA 原子防漏拉黑原则）。
func (p *RankSubscribePlugin) handleSubscribesBlock(ctx context.Context, body []byte) (int, any, error) {
	host := p.getHost()
	if host == nil {
		return http.StatusServiceUnavailable, map[string]any{"success": false, "message": "宿主未就绪"}, nil
	}
	var req struct {
		IDs   []int64 `json:"ids"`
		Scope string  `json:"scope"` // all | season
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	if req.Scope == "" {
		req.Scope = "all"
	}
	all, err := host.ListSubscribes(ctx, "")
	if err != nil {
		return http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()}, nil
	}
	byID := make(map[int64]pluginsdk.SubscribeItem, len(all))
	for _, s := range all {
		byID[s.ID] = s
	}
	var toDelete []int64
	for _, id := range req.IDs {
		sub, ok := byID[id]
		if !ok {
			continue
		}
		p.store.AddBlacklist(ctx, BlacklistRule{
			Title:     sub.Name,
			Year:      sub.Year,
			MediaType: sub.Type,
			Scope:     req.Scope,
			Season:    sub.Season,
			TMDBID:    sub.TMDBID,
			DoubanID:  sub.DoubanID,
			BangumiID: sub.BangumiID,
			Note:      "取消订阅并拉黑",
		})
		toDelete = append(toDelete, id)
	}
	res, derr := host.RemoveSubscribes(ctx, toDelete)
	if derr != nil {
		return http.StatusInternalServerError, map[string]any{"success": false, "message": derr.Error()}, nil
	}
	p.store.DeleteOwnership(ctx, res.DeletedIDs)
	return http.StatusOK, map[string]any{"success": true, "result": res}, nil
}

func (p *RankSubscribePlugin) handleBlacklistAdd(ctx context.Context, body []byte) (int, any, error) {
	var req struct {
		Kind   string        `json:"kind"` // manual | history
		Unique string        `json:"unique,omitempty"`
		Scope  string        `json:"scope,omitempty"`
		Rule   BlacklistRule `json:"rule"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()}, nil
	}
	rule := req.Rule
	if req.Kind == "history" && strings.TrimSpace(req.Unique) != "" {
		rec, ok := p.store.GetHistory(req.Unique)
		if !ok {
			return http.StatusNotFound, map[string]any{"success": false, "message": "历史记录不存在"}, nil
		}
		rule = BlacklistRule{
			Title:     rec.Title,
			Year:      rec.Year,
			MediaType: rec.MediaType,
			Scope:     firstNonEmpty(req.Scope, "all"),
			Season:    rec.Season,
			TMDBID:    rec.TMDBID,
			DoubanID:  rec.DoubanID,
			BangumiID: rec.BangumiID,
			Note:      "从历史加入黑名单",
		}
	}
	if strings.TrimSpace(rule.Title) == "" && rule.TMDBID == 0 && rule.DoubanID == "" && rule.BangumiID == 0 {
		return http.StatusBadRequest, map[string]any{"success": false, "message": "请至少填写名称或媒体 ID"}, nil
	}
	saved := p.store.AddBlacklist(ctx, rule)
	return http.StatusOK, map[string]any{"success": true, "rule": saved}, nil
}
