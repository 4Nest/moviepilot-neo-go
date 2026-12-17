package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	maxHistoryRecords = 30
	kvHistoryKey      = "rename_history"
	kvStatsKey        = "rename_stats"
)

// RenameHistoryRecord 记录单次真实整理中 SmartRename 生效改写的审计摘要。
type RenameHistoryRecord struct {
	ID                string            `json:"id"`
	Time              string            `json:"time"`
	Category          string            `json:"category,omitempty"`
	TMDBID            int               `json:"tmdb_id,omitempty"`
	Before            string            `json:"before"`
	After             string            `json:"after"`
	TemplateMatchedBy string            `json:"template_matched_by,omitempty"`
	ChangedFields     map[string]string `json:"changed_fields,omitempty"`
	AppliedWords      []string          `json:"applied_words,omitempty"`
}

// RenameStats 统计累计拦截与实际改写次数。
type RenameStats struct {
	TotalCalls   int64  `json:"total_calls"`
	UpdatedCalls int64  `json:"updated_calls"`
	LastHitAt    string `json:"last_hit_at,omitempty"`
}

// SmartRenamePlugin 实现智能重命名 Go 原生外挂插件。
type SmartRenamePlugin struct {
	mu      sync.RWMutex
	cfg     Config
	rules   *CompiledRules
	host    *pluginsdk.HostClient
	history []RenameHistoryRecord
	stats   RenameStats
	histSeq atomic.Uint64
	nowFunc func() time.Time
}

// NewPlugin 创建默认未启用的 SmartRename 插件实例。
func NewPlugin() *SmartRenamePlugin {
	def := DefaultConfig()
	compiled, _ := CompileConfig(def)
	return &SmartRenamePlugin{
		cfg:     def,
		rules:   compiled,
		history: make([]RenameHistoryRecord, 0, maxHistoryRecords),
	}
}

func (p *SmartRenamePlugin) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

func (p *SmartRenamePlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:       1,
		Runtime:          pluginsdk.RuntimeBinary,
		ID:               "SmartRename",
		StorageNamespace: "SmartRename",
		Name:             "智能重命名",
		Version:          "2.0.1",
		MinCoreVersion:   "1.0.2",
		Description:      "自定义适配多场景重命名：按二级分类与 TMDB ID 覆写重命名模板、字段级分隔符统一、customization 自定义占位符分隔符与正则前后瞻词替换。",
		Author:           "InfinityPacer (Go port)",
		AuthorURL:        "https://github.com/InfinityPacer/MoviePilot-Plugins",
		Icon:             "icon.png",
		Label:            "文件整理,重命名,正则替换",
		Order:            43,
		AuthLevel:        1,
		Binary:           "smartrename",
		Permissions: []string{
			pluginsdk.PermConfigRead,
			pluginsdk.PermConfigWrite,
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
			pluginsdk.PermUIESM,
		},
		Hooks: []string{
			pluginsdk.HookTransferRename,
		},
		SidebarNav: []pluginsdk.SidebarNavItem{
			{
				NavKey:     "main",
				Title:      "智能重命名",
				Icon:       "sparkles",
				Section:    "automation",
				Permission: "manage",
				Order:      34,
			},
		},
		UI: pluginsdk.UISpec{
			Mode:          pluginsdk.RenderModeHybrid,
			ESMEntry:      "ui/dist/index.mjs",
			MountProtocol: "legacy_react",
		},
	}
}

func (p *SmartRenamePlugin) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	cfg, cfgErr := ConfigFromMap(req.Config)
	if cfgErr != nil {
		cfg = DefaultConfig()
		cfg.Enabled = false
		pluginsdk.LogWarn("初始化配置解析失败，已暂缓启用请检查配置字段类型: " + cfgErr.Error())
	}
	compiled, err := CompileConfig(cfg)
	if err != nil {
		// 配置存在历史非法正则时不阻断插件启动，降级为禁用并记录告警方便用户进 UI 修正
		cfg.Enabled = false
		compiled, _ = CompileConfig(DefaultConfig())
		pluginsdk.LogWarn("初始化配置编译失败，已暂缓启用请检查规则: " + err.Error())
	}

	p.mu.Lock()
	p.host = host
	p.cfg = cfg
	p.rules = compiled
	p.mu.Unlock()

	if host != nil {
		p.loadPersistedState(ctx, host)
	}

	return &pluginsdk.InitResponse{
		OK:         true,
		Enabled:    cfg.Enabled,
		SidebarNav: p.Manifest().SidebarNav,
	}, nil
}

func (p *SmartRenamePlugin) Stop(_ context.Context) error {
	p.mu.Lock()
	p.cfg.Enabled = false
	p.mu.Unlock()
	return nil
}

func (p *SmartRenamePlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	enabled := p.cfg.Enabled
	p.mu.RUnlock()
	return enabled, p.Manifest().SidebarNav, nil
}

func (p *SmartRenamePlugin) UISchema(_ context.Context) (*pluginsdk.UISchema, error) {
	m := p.Manifest()
	return &pluginsdk.UISchema{
		SchemaVersion: pluginsdk.UISchemaVersion,
		PluginID:      m.ID,
		Title:         m.Name,
		Subtitle:      m.Description,
		RenderMode:    m.UI.Mode,
		ESMEntry:      m.UI.ESMEntry,
	}, nil
}

// OnTransferRename 实现 pluginsdk.TransferRenamePlugin，同步链式拦截主程序媒体整理重命名。
func (p *SmartRenamePlugin) OnTransferRename(ctx context.Context, req pluginsdk.TransferRenameRequest) (pluginsdk.TransferRenameResponse, error) {
	p.mu.RLock()
	rules := p.rules
	host := p.host
	p.mu.RUnlock()

	if rules == nil || !rules.Config.Enabled {
		return pluginsdk.TransferRenameResponse{Updated: false}, nil
	}

	trace := rules.Apply(req)
	isPreviewOrDryRun := req.DryRun || strings.EqualFold(strings.TrimSpace(req.Stage), "preview") || strings.EqualFold(strings.TrimSpace(req.Stage), "dry_run")
	if !isPreviewOrDryRun {
		p.recordHit(ctx, host, req, trace)
	}

	if trace.Warning != "" {
		pluginsdk.LogWarn(trace.Warning, map[string]any{"base": trace.BaseStr, "stage": req.Stage})
	}
	if !trace.Updated {
		return pluginsdk.TransferRenameResponse{Updated: false}, nil
	}
	if !isPreviewOrDryRun {
		pluginsdk.LogInfo(fmt.Sprintf("智能重命名生效：%s -> %s", trace.BaseStr, trace.FinalStr), map[string]any{
			"template_matched_by": trace.TemplateMatchedBy,
			"applied_words":       len(trace.AppliedWords),
		})
	}
	return pluginsdk.TransferRenameResponse{
		Updated:    true,
		UpdatedStr: trace.FinalStr,
		Source:     "智能重命名",
	}, nil
}

func (p *SmartRenamePlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	if req == nil {
		return pluginsdk.Fail("请求为空")
	}
	switch {
	case req.Action == "/overview" && req.Method == http.MethodGet:
		return p.handleOverview()
	case req.Action == "/config" && req.Method == http.MethodPost:
		return p.handleSaveConfig(ctx, req)
	case req.Action == "/reset-defaults" && req.Method == http.MethodPost:
		return p.handleResetDefaults(ctx)
	case req.Action == "/simulate" && req.Method == http.MethodPost:
		return p.handleSimulate(req)
	case req.Action == "/history/clear" && req.Method == http.MethodPost:
		return p.handleClearHistory(ctx)
	default:
		return pluginsdk.JSON(http.StatusNotFound, pluginsdk.APIResponse{
			Success: false,
			Message: "未知插件动作: " + req.Action,
		})
	}
}

func (p *SmartRenamePlugin) handleOverview() *pluginsdk.ActionResponse {
	p.mu.RLock()
	cfg := p.cfg.Clone()
	rules := p.rules
	hist := append([]RenameHistoryRecord(nil), p.history...)
	stats := p.stats
	p.mu.RUnlock()

	replCount := 0
	tplCount := 0
	if rules != nil {
		replCount = len(rules.Replacements)
		tplCount = len(rules.TemplateGroups)
	}
	return pluginsdk.OK(map[string]any{
		"config":            cfg,
		"default_config":    DefaultConfig(),
		"field_options":     AllSeparatorFieldOptions,
		"stats":             stats,
		"replacement_count": replCount,
		"template_count":    tplCount,
		"history":           hist,
	})
}

func (p *SmartRenamePlugin) handleSaveConfig(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	var rawMap map[string]any
	if err := req.DecodeJSON(&rawMap); err != nil {
		return pluginsdk.Fail("配置 JSON 解析失败: " + err.Error())
	}
	nextCfg, err := ConfigFromMap(rawMap)
	if err != nil {
		return pluginsdk.Fail("配置字段类型无效: " + err.Error())
	}
	compiled, err := CompileConfig(nextCfg)
	if err != nil {
		return pluginsdk.Fail(err.Error())
	}

	p.mu.RLock()
	host := p.host
	p.mu.RUnlock()
	if host != nil {
		if err := host.ConfigSave(ctx, nextCfg.ToMap()); err != nil {
			return pluginsdk.Fail("保存插件配置失败: " + err.Error())
		}
	}

	p.mu.Lock()
	p.cfg = nextCfg
	p.rules = compiled
	p.mu.Unlock()

	return pluginsdk.OK(map[string]any{
		"config":            nextCfg,
		"replacement_count": len(compiled.Replacements),
		"template_count":    len(compiled.TemplateGroups),
	}, "智能重命名配置已保存并即时生效")
}

func (p *SmartRenamePlugin) handleResetDefaults(ctx context.Context) *pluginsdk.ActionResponse {
	p.mu.RLock()
	keepEnabled := p.cfg.Enabled
	host := p.host
	p.mu.RUnlock()

	def := DefaultConfig()
	def.Enabled = keepEnabled
	compiled, err := CompileConfig(def)
	if err != nil {
		return pluginsdk.Fail("恢复默认配置失败: " + err.Error())
	}
	if host != nil {
		if err := host.ConfigSave(ctx, def.ToMap()); err != nil {
			return pluginsdk.Fail("持久化默认配置失败: " + err.Error())
		}
	}
	p.mu.Lock()
	p.cfg = def
	p.rules = compiled
	p.mu.Unlock()

	return pluginsdk.OK(map[string]any{
		"config":            def,
		"replacement_count": len(compiled.Replacements),
		"template_count":    len(compiled.TemplateGroups),
	}, "已恢复原版默认示例配置")
}

func (p *SmartRenamePlugin) handleSimulate(req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	var body struct {
		Config         *Config        `json:"config,omitempty"`
		TemplateString string         `json:"template_string"`
		RenameDict     map[string]any `json:"rename_dict"`
		RenderStr      string         `json:"render_str"`
		Category       string         `json:"category"`
		TMDBID         int            `json:"tmdb_id"`
		MediaType      string         `json:"media_type"`
	}
	if err := req.DecodeJSON(&body); err != nil {
		return pluginsdk.Fail("沙盒参数解析失败: " + err.Error())
	}

	var rules *CompiledRules
	if body.Config != nil {
		simCfg := body.Config.Normalize()
		simCfg.Enabled = true // 沙盒试跑始终按启用态推演
		var err error
		rules, err = CompileConfig(simCfg)
		if err != nil {
			return pluginsdk.Fail("配置校验失败: " + err.Error())
		}
	} else {
		p.mu.RLock()
		curCfg := p.cfg.Clone()
		p.mu.RUnlock()
		curCfg.Enabled = true
		var err error
		rules, err = CompileConfig(curCfg)
		if err != nil {
			return pluginsdk.Fail("当前配置校验失败: " + err.Error())
		}
	}

	tpl := strings.TrimSpace(body.TemplateString)
	renderStr := strings.TrimSpace(body.RenderStr)
	// SR-005：拒绝全空沙盒请求（保留“仅 render_str”或“仅 rename_dict”的合法试跑）
	if tpl == "" && renderStr == "" && len(body.RenameDict) == 0 {
		return pluginsdk.Fail("沙盒试跑参数不能为空：请至少提供重命名字段或原始渲染字符串")
	}
	if tpl == "" && len(body.RenameDict) > 0 {
		tpl = "{{title}}{% if year %} ({{year}}){% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if season_episode %} - {{season_episode}}{% endif %}{% if videoFormat %} - {{videoFormat}}{% endif %}{% if edition %} {{edition}}{% endif %}{% if effect %} {{effect}}{% endif %}{% if videoCodec %} {{videoCodec}}{% endif %}{% if audioCodec %} {{audioCodec}}{% endif %}{% if customization %} [{{customization}}]{% endif %}{{fileExt}}"
	}
	if renderStr == "" {
		if r, err := RenderRenameTemplate(tpl, body.RenameDict); err == nil {
			renderStr = r
		}
	}

	trace := rules.Apply(pluginsdk.TransferRenameRequest{
		TemplateString: tpl,
		RenameDict:     body.RenameDict,
		RenderStr:      renderStr,
		Category:       body.Category,
		TMDBID:         body.TMDBID,
		MediaType:      body.MediaType,
	})
	return pluginsdk.OK(trace)
}

func (p *SmartRenamePlugin) handleClearHistory(ctx context.Context) *pluginsdk.ActionResponse {
	p.mu.Lock()
	p.history = make([]RenameHistoryRecord, 0, maxHistoryRecords)
	host := p.host
	p.mu.Unlock()

	if host != nil {
		_ = host.KVSet(ctx, kvHistoryKey, []RenameHistoryRecord{})
	}
	return pluginsdk.OK(map[string]any{"cleared": true}, "已清空重命名命中记录")
}

func (p *SmartRenamePlugin) recordHit(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.TransferRenameRequest, trace ApplyTrace) {
	nowStr := p.now().Format("2006-01-02 15:04:05")
	p.mu.Lock()
	p.stats.TotalCalls++
	var statsSnap RenameStats
	var histSnap []RenameHistoryRecord
	if trace.Updated {
		p.stats.UpdatedCalls++
		p.stats.LastHitAt = nowStr
		rec := RenameHistoryRecord{
			ID:                fmt.Sprintf("sr-%d", p.histSeq.Add(1)),
			Time:              nowStr,
			Category:          strings.TrimSpace(req.Category),
			TMDBID:            req.TMDBID,
			Before:            trace.BaseStr,
			After:             trace.FinalStr,
			TemplateMatchedBy: trace.TemplateMatchedBy,
			ChangedFields:     trace.ChangedFields,
			AppliedWords:      trace.AppliedWords,
		}
		p.history = append([]RenameHistoryRecord{rec}, p.history...)
		if len(p.history) > maxHistoryRecords {
			p.history = p.history[:maxHistoryRecords]
		}
		histSnap = append([]RenameHistoryRecord(nil), p.history...)
	}
	statsSnap = p.stats
	p.mu.Unlock()

	// 异步落盘至插件隔离 KV，绝不拖慢同步 transfer.rename 800ms Hook 预算
	if host != nil && trace.Updated {
		go func() {
			pCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = host.KVSet(pCtx, kvStatsKey, statsSnap)
			_ = host.KVSet(pCtx, kvHistoryKey, histSnap)
		}()
	}
}

func (p *SmartRenamePlugin) loadPersistedState(ctx context.Context, host *pluginsdk.HostClient) {
	var st RenameStats
	if found, err := host.KVGet(ctx, kvStatsKey, &st); err == nil && found {
		p.mu.Lock()
		p.stats = st
		p.mu.Unlock()
	}
	var hist []RenameHistoryRecord
	if found, err := host.KVGet(ctx, kvHistoryKey, &hist); err == nil && found {
		if len(hist) > maxHistoryRecords {
			hist = hist[:maxHistoryRecords]
		}
		p.mu.Lock()
		p.history = hist
		p.mu.Unlock()
	}
}
