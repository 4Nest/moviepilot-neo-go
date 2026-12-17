package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	eventQueueCap = 256
	kvKeyRequests = "media_requests"
)

// HostAPI 抽象插件对宿主能力桥的最小依赖，由 *pluginsdk.HostClient 直接实现，便于单测替换。
type HostAPI interface {
	KVGet(ctx context.Context, key string, dst any) (bool, error)
	KVSet(ctx context.Context, key string, value any) error
	ConfigSave(ctx context.Context, cfg map[string]any) error
	AddSubscribe(ctx context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error)
}

// MediaRequestRecord 记录一条 Web 端普通用户提交的求片审批单（持久化于插件 KV）。
type MediaRequestRecord struct {
	ID            string  `json:"id"`
	Status        string  `json:"status"` // pending | approved | rejected
	Source        string  `json:"source"` // web
	RequesterName string  `json:"requester_name,omitempty"`
	Title         string  `json:"title"`
	Year          string  `json:"year,omitempty"`
	MediaType     string  `json:"media_type"` // 电影 | 电视剧
	TMDBID        int     `json:"tmdb_id,omitempty"`
	DoubanID      string  `json:"douban_id,omitempty"`
	BangumiID     int     `json:"bangumi_id,omitempty"`
	Season        int     `json:"season,omitempty"`
	Vote          float64 `json:"vote,omitempty"`
	CreatedAt     string  `json:"created_at"`
	ReviewedAt    string  `json:"reviewed_at,omitempty"`
	ReviewedBy    string  `json:"reviewed_by,omitempty"`
	ReviewNote    string  `json:"review_note,omitempty"`
	SubscribeID   int64   `json:"subscribe_id,omitempty"`
}

// FeishuWebhookPlugin 实现飞书 Webhook 机器人官方 Go 原生插件。
type FeishuWebhookPlugin struct {
	mu       sync.RWMutex
	saveMu   sync.Mutex
	cfg      Config
	compiled []compiledBot
	host     HostAPI
	feishu   *FeishuClient
	nowFunc  func() time.Time

	dedupMu sync.Mutex
	dedup   map[string]time.Time

	histMu     sync.Mutex
	histLoaded bool
	history    []DeliveryRecord
	histSeq    atomic.Uint64

	reqMu     sync.Mutex
	approveMu sync.Mutex
	reqLoaded bool
	requests  []MediaRequestRecord
	reqSeq    atomic.Uint64

	workerMu      sync.Mutex
	workerStarted bool
	workerStopped bool
	workerCtx     context.Context
	workerCancel  context.CancelFunc
	eventCh       chan FeishuMessage
	workerWg      sync.WaitGroup
}

// NewPlugin 创建 FeishuWebhook 插件实例。
func NewPlugin() *FeishuWebhookPlugin {
	def := DefaultConfig()
	return &FeishuWebhookPlugin{
		cfg:      def,
		compiled: compileBots(def.Bots),
		feishu:   &FeishuClient{},
		dedup:    make(map[string]time.Time),
		eventCh:  make(chan FeishuMessage, eventQueueCap),
	}
}

func (p *FeishuWebhookPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:       pluginsdk.CurrentAPIVersion,
		Runtime:          pluginsdk.RuntimeBinary,
		ID:               pluginID,
		StorageNamespace: pluginID,
		Name:             pluginName,
		Version:          pluginVersion,
		MinCoreVersion:   "1.0.0",
		Description:      "飞书自定义群机器人 Webhook 插件：对齐内置通知场景开关矩阵与免打扰时段，支持多群分流、HMAC-SHA256 加签验签、飞书交互卡片/富文本/纯文本、@提醒、正则过滤、Web 端普通用户求片审批提醒、规则推演测试、工作流节点与 MCP 工具。",
		Author:           "EchoLab",
		AuthorURL:        "https://github.com/4Nest/moviepilot-neo-go",
		Icon:             "icon.png",
		Label:            "消息通知,飞书,Webhook,场景开关,求片审批",
		Order:            18,
		AuthLevel:        1,
		Binary:           "feishuwebhook",
		Permissions: []string{
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
			pluginsdk.PermConfigRead,
			pluginsdk.PermConfigWrite,
			pluginsdk.PermNotifyRead,
			pluginsdk.PermSubscribeWrite,
			pluginsdk.PermUIESM,
		},
		Events: []string{
			pluginsdk.EventNoticeMessage,
			pluginsdk.EventTransferComplete,
			pluginsdk.EventDownloadAdded,
			pluginsdk.EventSubscribeMatched,
		},
		Hooks:     []string{pluginsdk.HookSubscribeIntercept},
		Resources: pluginsdk.ResourcesSpec{MaxMemoryMB: 128},
		HTTPProxy: pluginsdk.HTTPProxySpec{
			Enabled:        true,
			MaxBodyMB:      4,
			MaxConcurrency: 8,
		},
		UI: pluginsdk.UISpec{
			Mode:          pluginsdk.RenderModeHybrid,
			ESMEntry:      "ui/dist/index.mjs",
			MountProtocol: pluginsdk.MountProtocolLegacyReact,
		},
	}
}

func (p *FeishuWebhookPlugin) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

func (p *FeishuWebhookPlugin) snapshotConfig() (Config, []compiledBot) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg.Clone(), append([]compiledBot(nil), p.compiled...)
}

func (p *FeishuWebhookPlugin) getHost() HostAPI {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.host
}

func (p *FeishuWebhookPlugin) ensureWorker() {
	p.workerMu.Lock()
	defer p.workerMu.Unlock()
	if p.workerStarted || p.workerStopped {
		return
	}
	if p.eventCh == nil {
		p.eventCh = make(chan FeishuMessage, eventQueueCap)
	}
	p.workerCtx, p.workerCancel = context.WithCancel(context.Background())
	p.workerStarted = true
	p.workerWg.Add(1)
	go func(ctx context.Context) {
		defer p.workerWg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-p.eventCh:
				evCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				p.DispatchMessage(evCtx, msg, "", "event")
				cancel()
			}
		}
	}(p.workerCtx)
}

func (p *FeishuWebhookPlugin) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()

	prevCfg, _ := p.snapshotConfig()
	cfg := configFromMap(req.Config)
	if norm, err := NormalizeAndValidate(cfg, prevCfg); err == nil {
		cfg = norm
	} else {
		pluginsdk.LogWarn("解析持久化配置出现异常，已按原样保留以便后台修正", map[string]any{"error": err.Error()})
	}

	p.mu.Lock()
	if host != nil {
		p.host = host
	}
	p.cfg = cfg
	p.compiled = compileBots(cfg.Bots)
	enabled := p.cfg.Enabled
	nav := p.sidebarNavLocked()
	p.mu.Unlock()

	p.ensureWorker()
	p.loadHistoryOnce(ctx)
	p.loadRequestsOnce(ctx)

	pluginsdk.LogInfo("FeishuWebhook 插件已初始化", map[string]any{
		"enabled": enabled,
		"bots":    len(cfg.Bots),
	})

	return &pluginsdk.InitResponse{
		OK:         true,
		Enabled:    enabled,
		SidebarNav: nav,
	}, nil
}

func (p *FeishuWebhookPlugin) Stop(ctx context.Context) error {
	p.workerMu.Lock()
	p.workerStopped = true
	cancel := p.workerCancel
	p.workerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		p.workerWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(500 * time.Millisecond):
	}
	return nil
}

func (p *FeishuWebhookPlugin) sidebarNavLocked() []pluginsdk.SidebarNavItem {
	return []pluginsdk.SidebarNavItem{
		{
			NavKey:     "main",
			Title:      "飞书机器人",
			Icon:       "send",
			Section:    "automation",
			Permission: "manage",
			Order:      33,
		},
	}
}

func (p *FeishuWebhookPlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg.Enabled, p.sidebarNavLocked(), nil
}

func (p *FeishuWebhookPlugin) UISchema(_ context.Context) (*pluginsdk.UISchema, error) {
	return buildPluginUISchema(), nil
}

// OnEvent 异步接收宿主派发事件并立即入队（<1ms 返回，绝不触发 2s 事件投递超时）。
func (p *FeishuWebhookPlugin) OnEvent(_ context.Context, ev pluginsdk.PluginEvent) error {
	cfg, _ := p.snapshotConfig()
	if !cfg.Enabled {
		return nil
	}
	msg := BuildMessageFromEvent(ev.Type, ev.Payload, p.now())
	if strings.TrimSpace(msg.Title) == "" && strings.TrimSpace(msg.Text) == "" {
		return nil
	}
	p.ensureWorker()

	p.workerMu.Lock()
	stopped := p.workerStopped
	ch := p.eventCh
	p.workerMu.Unlock()
	if stopped || ch == nil {
		return nil
	}
	select {
	case ch <- msg:
	default:
		pluginsdk.LogWarn("飞书事件队列已满，丢弃本次推送", map[string]any{"event": ev.Type, "title": msg.Title})
	}
	return nil
}

// OnSubscribeIntercept 同步拦截 Web 端普通用户求片订阅并推送飞书审批卡片（800ms 硬超时内完成）。
func (p *FeishuWebhookPlugin) OnSubscribeIntercept(ctx context.Context, req pluginsdk.SubscribeInterceptRequest) (pluginsdk.HookResponse, error) {
	if req.IsSuperuser {
		return pluginsdk.HookResponse{Allow: true}, nil
	}
	cfg, _ := p.snapshotConfig()
	if !cfg.Enabled || !cfg.InterceptWebSub {
		return pluginsdk.HookResponse{Allow: true}, nil
	}

	title := strings.TrimSpace(anyToString(req.Payload["name"]))
	if title == "" {
		title = strings.TrimSpace(anyToString(req.MediaInfo["title"]))
	}
	year := strings.TrimSpace(anyToString(req.Payload["year"]))
	if year == "" {
		year = strings.TrimSpace(anyToString(req.MediaInfo["year"]))
	}
	mtype := strings.TrimSpace(anyToString(req.Payload["type"]))
	if mtype == "" {
		mtype = strings.TrimSpace(anyToString(req.MediaInfo["type"]))
	}
	if mtype == "" {
		mtype = "电影"
	}
	var tmdbID int
	if v, ok := req.Payload["tmdbid"].(float64); ok {
		tmdbID = int(v)
	} else if v, ok := req.MediaInfo["tmdb_id"].(float64); ok {
		tmdbID = int(v)
	}
	doubanID := strings.TrimSpace(anyToString(req.Payload["doubanid"]))
	season := 0
	if req.Season != nil {
		season = *req.Season
	}

	rec := p.CreateMediaRequest(ctx, MediaRequestRecord{
		Source:        "web",
		RequesterName: req.Username,
		Title:         nonEmpty(title, "未命名媒体"),
		Year:          year,
		MediaType:     mtype,
		TMDBID:        tmdbID,
		DoubanID:      doubanID,
		Season:        season,
	})

	go func(r MediaRequestRecord) {
		pushCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, _ := p.snapshotConfig()
		approvalLink := c.WebBaseURL
		if approvalLink != "" {
			approvalLink = approvalLink + "/plugins/" + pluginID
		}
		p.DispatchMessage(pushCtx, FeishuMessage{
			EventType: "approval",
			MType:     "求片审批",
			Title:     fmt.Sprintf("🎬 新求片待审批：%s %s", r.Title, r.Year),
			Text:      fmt.Sprintf("**单号**：`%s`\n**类型**：%s\n**提交人**：%s\n点击下方按钮前往 MoviePilot 飞书插件「求片审批队列」一键批准或拒绝。", r.ID, r.MediaType, r.RequesterName),
			Link:      approvalLink,
			Username:  r.RequesterName,
			Timestamp: p.now(),
		}, "", "approval")
	}(rec)

	return pluginsdk.HookResponse{
		Allow:  false,
		Source: pluginID,
		Reason: fmt.Sprintf("求片已提交审核（单号 %s），已通过飞书通知管理员审批", rec.ID),
	}, nil
}

func (p *FeishuWebhookPlugin) loadHistoryOnce(ctx context.Context) {
	p.histMu.Lock()
	if p.histLoaded {
		p.histMu.Unlock()
		return
	}
	p.histMu.Unlock()

	host := p.getHost()
	if host == nil {
		return
	}
	var list []DeliveryRecord
	found, err := host.KVGet(ctx, kvKeyHistory, &list)
	p.histMu.Lock()
	defer p.histMu.Unlock()
	if !p.histLoaded {
		p.histLoaded = true
		if err == nil && found && len(list) > 0 {
			p.history = list
		}
	}
}

func (p *FeishuWebhookPlugin) appendHistory(ctx context.Context, rec DeliveryRecord) {
	p.loadHistoryOnce(ctx)
	p.histMu.Lock()
	p.history = append([]DeliveryRecord{rec}, p.history...)
	if len(p.history) > maxHistoryRecords {
		p.history = p.history[:maxHistoryRecords]
	}
	snapshot := append([]DeliveryRecord(nil), p.history...)
	p.histMu.Unlock()

	if host := p.getHost(); host != nil {
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = host.KVSet(saveCtx, kvKeyHistory, snapshot)
	}
}

func (p *FeishuWebhookPlugin) getHistory(ctx context.Context) []DeliveryRecord {
	p.loadHistoryOnce(ctx)
	p.histMu.Lock()
	defer p.histMu.Unlock()
	out := make([]DeliveryRecord, len(p.history))
	copy(out, p.history)
	return out
}

func (p *FeishuWebhookPlugin) clearHistory(ctx context.Context) error {
	p.histMu.Lock()
	p.history = nil
	p.histLoaded = true
	p.histMu.Unlock()
	if host := p.getHost(); host != nil {
		return host.KVSet(ctx, kvKeyHistory, []DeliveryRecord{})
	}
	return nil
}

func (p *FeishuWebhookPlugin) loadRequestsOnce(ctx context.Context) {
	p.reqMu.Lock()
	if p.reqLoaded {
		p.reqMu.Unlock()
		return
	}
	p.reqMu.Unlock()

	host := p.getHost()
	if host == nil {
		return
	}
	var list []MediaRequestRecord
	found, err := host.KVGet(ctx, kvKeyRequests, &list)
	p.reqMu.Lock()
	defer p.reqMu.Unlock()
	if !p.reqLoaded {
		p.reqLoaded = true
		if err == nil && found && len(list) > 0 {
			p.requests = list
		}
	}
}

func (p *FeishuWebhookPlugin) ListMediaRequests(ctx context.Context) []MediaRequestRecord {
	p.loadRequestsOnce(ctx)
	p.reqMu.Lock()
	defer p.reqMu.Unlock()
	out := make([]MediaRequestRecord, len(p.requests))
	copy(out, p.requests)
	return out
}

func (p *FeishuWebhookPlugin) CreateMediaRequest(ctx context.Context, rec MediaRequestRecord) MediaRequestRecord {
	p.loadRequestsOnce(ctx)
	if rec.ID == "" {
		rec.ID = fmt.Sprintf("req-%d-%d", p.now().Unix(), p.reqSeq.Add(1))
	}
	if rec.Status == "" {
		rec.Status = "pending"
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = p.now().Format("2006-01-02 15:04:05")
	}

	p.reqMu.Lock()
	p.requests = append([]MediaRequestRecord{rec}, p.requests...)
	if len(p.requests) > maxRequestRecords {
		p.requests = p.requests[:maxRequestRecords]
	}
	snapshot := append([]MediaRequestRecord(nil), p.requests...)
	p.reqMu.Unlock()

	if host := p.getHost(); host != nil {
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = host.KVSet(saveCtx, kvKeyRequests, snapshot)
	}
	return rec
}

func (p *FeishuWebhookPlugin) ReviewMediaRequest(ctx context.Context, reqID string, approve bool, reviewer, note string) (MediaRequestRecord, string, bool) {
	p.loadRequestsOnce(ctx)
	p.approveMu.Lock()
	defer p.approveMu.Unlock()

	p.reqMu.Lock()
	idx := -1
	for i := range p.requests {
		if p.requests[i].ID == reqID {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.reqMu.Unlock()
		return MediaRequestRecord{}, "未找到求片审批单: " + reqID, false
	}
	rec := p.requests[idx]
	if rec.Status != "pending" {
		p.reqMu.Unlock()
		return rec, fmt.Sprintf("该审批单已处理（当前状态：%s）", rec.Status), false
	}
	p.reqMu.Unlock()

	if approve {
		host := p.getHost()
		if host == nil {
			return rec, "宿主订阅能力桥未就绪", false
		}
		addReq := pluginsdk.AddSubscribeRequest{
			Title:         rec.Title,
			Year:          rec.Year,
			Type:          nonEmpty(rec.MediaType, "电影"),
			DoubanID:      rec.DoubanID,
			Username:      rec.RequesterName,
			UserNote:      fmt.Sprintf("求片审批通过(%s by %s)", rec.ID, reviewer),
			SkipIntercept: true,
		}
		if rec.TMDBID > 0 {
			tid := rec.TMDBID
			addReq.TMDBID = &tid
		}
		if rec.BangumiID > 0 {
			bid := rec.BangumiID
			addReq.BangumiID = &bid
		}
		if rec.MediaType == "电视剧" && rec.Season > 0 {
			s := rec.Season
			addReq.Season = &s
		}
		if rec.Vote > 0 {
			v := rec.Vote
			addReq.Vote = &v
		}
		resp, err := host.AddSubscribe(ctx, addReq)
		if err != nil {
			return rec, "创建订阅失败: " + err.Error(), false
		}
		if !resp.Success {
			return rec, nonEmpty(resp.Message, "订阅未能创建（可能已存在）"), false
		}
		rec.Status = "approved"
		rec.SubscribeID = resp.SubscribeID
	} else {
		rec.Status = "rejected"
	}

	rec.ReviewedAt = p.now().Format("2006-01-02 15:04:05")
	rec.ReviewedBy = reviewer
	rec.ReviewNote = note

	p.reqMu.Lock()
	for i := range p.requests {
		if p.requests[i].ID == reqID {
			p.requests[i] = rec
			break
		}
	}
	snapshot := append([]MediaRequestRecord(nil), p.requests...)
	p.reqMu.Unlock()

	if host := p.getHost(); host != nil {
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = host.KVSet(saveCtx, kvKeyRequests, snapshot)
	}

	go func(r MediaRequestRecord) {
		notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cfg, _ := p.snapshotConfig()
		if r.Status == "approved" {
			p.DispatchMessage(notifyCtx, FeishuMessage{
				EventType: "approval",
				MType:     "求片审批",
				Title:     fmt.Sprintf("✅ 求片已批准：%s %s", r.Title, r.Year),
				Text:      fmt.Sprintf("**类型**：%s\n**提交人**：%s\n**订阅 ID**：`#%d`\n**审批备注**：%s", r.MediaType, r.RequesterName, r.SubscribeID, nonEmpty(r.ReviewNote, "已通过并自动开始订阅")),
				Link:      cfg.WebBaseURL,
				Timestamp: p.now(),
			}, "", "approval")
		} else {
			p.DispatchMessage(notifyCtx, FeishuMessage{
				EventType: "approval",
				MType:     "求片审批",
				Title:     fmt.Sprintf("❌ 求片已拒绝：%s %s", r.Title, r.Year),
				Text:      fmt.Sprintf("**类型**：%s\n**提交人**：%s\n**原因**：%s", r.MediaType, r.RequesterName, nonEmpty(r.ReviewNote, "管理员未批准")),
				Link:      cfg.WebBaseURL,
				Timestamp: p.now(),
			}, "", "approval")
		}
	}(rec)

	if approve {
		return rec, fmt.Sprintf("已批准《%s》并自动创建订阅 #%d", rec.Title, rec.SubscribeID), true
	}
	return rec, fmt.Sprintf("已拒绝求片《%s》", rec.Title), true
}

func (p *FeishuWebhookPlugin) ServeProxyHTTP(w http.ResponseWriter, r *http.Request) {
	path := "/" + strings.TrimPrefix(r.URL.Path, "/")
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeProxyResp(w, pluginsdk.JSON(http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "读取请求体失败"}))
		return
	}
	resp := p.handleRoute(r.Context(), r.Method, path, body)
	writeProxyResp(w, resp)
}

func writeProxyResp(w http.ResponseWriter, resp *pluginsdk.ActionResponse) {
	if resp == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ct := resp.ContentType
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	code := resp.StatusCode
	if code == 0 {
		code = http.StatusOK
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(code)
	_, _ = w.Write(resp.Body)
}

func (p *FeishuWebhookPlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	if req == nil {
		return pluginsdk.Fail("请求为空")
	}
	return p.handleRoute(ctx, req.Method, req.Action, req.Body)
}

func (p *FeishuWebhookPlugin) handleRoute(ctx context.Context, method, path string, body []byte) *pluginsdk.ActionResponse {
	switch {
	case method == http.MethodGet && (path == "/status" || path == "/overview"):
		cfg, _ := p.snapshotConfig()
		hist := p.getHistory(ctx)
		reqs := p.ListMediaRequests(ctx)
		activeBots := 0
		for _, b := range cfg.Bots {
			if b.Enabled {
				activeBots++
			}
		}
		okCount, failCount := 0, 0
		for _, h := range hist {
			if h.Success {
				okCount++
			} else {
				failCount++
			}
		}
		pendingReqs := 0
		for _, r := range reqs {
			if r.Status == "pending" {
				pendingReqs++
			}
		}
		return pluginsdk.OK(map[string]any{
			"plugin_id":       pluginID,
			"version":         pluginVersion,
			"enabled":         cfg.Enabled,
			"bot_count":       len(cfg.Bots),
			"active_bots":     activeBots,
			"sent_count":      okCount,
			"failed_count":    failCount,
			"pending_reqs":    pendingReqs,
			"history_count":   len(hist),
			"config":          cfg.MaskedCopy(),
			"history":         hist,
			"requests":        reqs,
			"secret_sentinel": secretMaskSentinel,
		})

	case method == http.MethodGet && path == "/config":
		cfg, _ := p.snapshotConfig()
		return pluginsdk.OK(map[string]any{"config": cfg.MaskedCopy(), "secret_sentinel": secretMaskSentinel})

	case (method == http.MethodPost || method == http.MethodPut) && path == "/config":
		var incoming Config
		if err := json.Unmarshal(body, &incoming); err != nil {
			return pluginsdk.Fail("配置 JSON 解析失败: " + err.Error())
		}
		norm, err := p.persistConfig(ctx, incoming)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(map[string]any{"config": norm.MaskedCopy(), "secret_sentinel": secretMaskSentinel}, "飞书 Webhook 配置已保存并热生效")

	case method == http.MethodGet && path == "/config/primary":
		cfg, _ := p.snapshotConfig()
		m := cfg.MaskedCopy()
		out := map[string]any{
			"enabled":                 m.Enabled,
			"web_base_url":            m.WebBaseURL,
			"time_range":              m.TimeRange,
			"intercept_web_subscribe": m.InterceptWebSub,
			"dedup_window_sec":        m.DedupWindowSec,
			"timeout_sec":             m.TimeoutSec,
			"max_retries":             m.MaxRetries,
			"bot_enabled":             true,
			"bot_name":                "飞书影视通知群",
			"bot_id":                  "feishu-main",
			"webhook_url":             "",
			"secret":                  "",
			"keyword_hint":            "",
			"msg_format":              "interactive",
			"card_template":           "auto",
			"switches":                []string{"全部"},
			"event_types":             []string{"all"},
			"include_regex":           "",
			"exclude_regex":           "",
			"at_all":                  false,
			"at_user_ids":             "",
			"show_link_btn":           true,
		}
		if len(m.Bots) > 0 {
			b := m.Bots[0]
			out["bot_enabled"] = b.Enabled
			out["bot_name"] = b.Name
			out["bot_id"] = b.ID
			out["webhook_url"] = b.WebhookURL
			out["keyword_hint"] = b.KeywordHint
			out["msg_format"] = b.MsgFormat
			out["card_template"] = b.CardTemplate
			out["switches"] = b.Switches
			out["event_types"] = b.EventTypes
			out["include_regex"] = b.IncludeRegex
			out["exclude_regex"] = b.ExcludeRegex
			out["at_all"] = b.AtAll
			out["at_user_ids"] = b.AtUserIDs
			out["show_link_btn"] = b.ShowLinkBtn
		}
		return pluginsdk.OK(out)

	case (method == http.MethodPost || method == http.MethodPut) && path == "/config/primary":
		return p.handleSavePrimaryConfig(ctx, body)

	case method == http.MethodGet && path == "/bots":
		cfg, _ := p.snapshotConfig()
		m := cfg.MaskedCopy()
		items := make([]map[string]any, 0, len(m.Bots))
		for _, b := range m.Bots {
			statusLabel := "已停用"
			if b.Enabled {
				statusLabel = "已启用"
			}
			signLabel := "未加签"
			if b.HasSecret {
				signLabel = "已加签"
			}
			regexParts := []string{}
			if b.IncludeRegex != "" {
				regexParts = append(regexParts, "+"+b.IncludeRegex)
			}
			if b.ExcludeRegex != "" {
				regexParts = append(regexParts, "-"+b.ExcludeRegex)
			}
			regexLabel := "-"
			if len(regexParts) > 0 {
				regexLabel = strings.Join(regexParts, " ")
			}
			items = append(items, map[string]any{
				"id":             b.ID,
				"name":           b.Name,
				"status_label":   statusLabel,
				"msg_format":     b.MsgFormat,
				"sign_label":     signLabel,
				"switches_label": strings.Join(b.Switches, ", "),
				"regex_label":    regexLabel,
				"webhook_masked": maskWebhookURL(b.WebhookURL),
			})
		}
		return pluginsdk.OK(map[string]any{"items": items})

	case method == http.MethodPost && path == "/bots/upsert":
		return p.handleUpsertBot(ctx, body)

	case method == http.MethodPost && path == "/bots/op":
		return p.handleBotOp(ctx, body)

	case method == http.MethodGet && path == "/requests":
		reqs := p.ListMediaRequests(ctx)
		items := make([]map[string]any, 0, len(reqs))
		for _, r := range reqs {
			stLabel := "待审批"
			if r.Status == "approved" {
				stLabel = "已批准"
			} else if r.Status == "rejected" {
				stLabel = "已拒绝"
			}
			items = append(items, map[string]any{
				"id":             r.ID,
				"status":         r.Status,
				"status_label":   stLabel,
				"title":          r.Title,
				"year":           r.Year,
				"media_type":     r.MediaType,
				"requester_name": r.RequesterName,
				"created_at":     r.CreatedAt,
				"reviewed_by":    nonEmpty(r.ReviewedBy, "-"),
				"subscribe_id":   r.SubscribeID,
			})
		}
		return pluginsdk.OK(map[string]any{"items": items})

	case method == http.MethodPost && path == "/requests/review":
		return p.handleReviewRequestAction(ctx, body)

	case method == http.MethodPost && path == "/test":
		return p.handleTestSend(ctx, body)

	case method == http.MethodPost && path == "/simulate":
		var req struct {
			EventType string `json:"event_type"`
			MType     string `json:"mtype"`
			Title     string `json:"title"`
			Text      string `json:"text"`
			Username  string `json:"username"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return pluginsdk.Fail("推演参数解析失败: " + err.Error())
		}
		if strings.TrimSpace(req.EventType) == "" {
			req.EventType = pluginsdk.EventNoticeMessage
		}
		res := p.Simulate(FeishuMessage{
			EventType: req.EventType,
			MType:     req.MType,
			Title:     req.Title,
			Text:      req.Text,
			Username:  req.Username,
			Timestamp: p.now(),
		})
		summary := fmt.Sprintf("推演完成（场景=%s，时段内=%v）：共评估 %d 个机器人，命中 %d 个", res.MType, res.InTimeRange, len(res.Results), res.MatchedCount)
		return pluginsdk.OK(res, summary)

	case method == http.MethodGet && path == "/history":
		hist := p.getHistory(ctx)
		items := make([]map[string]any, 0, len(hist))
		for _, h := range hist {
			st := "失败"
			if h.Success {
				st = "成功"
			}
			items = append(items, map[string]any{
				"id":           h.ID,
				"time":         h.Time,
				"bot_id":       h.BotID,
				"bot_name":     h.BotName,
				"event_type":   nonEmpty(h.MType, h.EventType),
				"msg_format":   h.MsgFormat,
				"title":        h.Title,
				"text":         h.Text,
				"kind":         h.Kind,
				"success":      h.Success,
				"status_label": st,
				"http_status":  h.HTTPStatus,
				"code":         h.Code,
				"err_msg":      h.ErrMsg,
				"latency_ms":   h.LatencyMs,
			})
		}
		return pluginsdk.OK(map[string]any{"items": items})

	case (method == http.MethodDelete || method == http.MethodPost) && (path == "/history" || path == "/history/clear"):
		if err := p.clearHistory(ctx); err != nil {
			return pluginsdk.Fail("清空历史失败: " + err.Error())
		}
		return pluginsdk.OK(map[string]any{"cleared": true}, "推送历史已清空")

	case method == http.MethodPost && path == "/workflow/send_message":
		return p.handleExternalSend(ctx, body, "workflow", true)

	case method == http.MethodPost && path == "/mcp/send_message":
		return p.handleExternalSend(ctx, body, "mcp", false)

	default:
		return pluginsdk.JSON(http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未找到插件接口: " + path})
	}
}

func maskWebhookURL(u string) string {
	u = strings.TrimSpace(u)
	if len(u) <= 44 {
		return u
	}
	return u[:36] + "..." + u[len(u)-6:]
}

func (p *FeishuWebhookPlugin) persistConfig(ctx context.Context, incoming Config) (Config, error) {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()

	cur, _ := p.snapshotConfig()
	norm, err := NormalizeAndValidate(incoming, cur)
	if err != nil {
		return Config{}, err
	}
	if host := p.getHost(); host != nil {
		if err := host.ConfigSave(ctx, configToMap(norm)); err != nil {
			return Config{}, fmt.Errorf("保存配置到宿主失败: %w", err)
		}
	}
	p.mu.Lock()
	p.cfg = norm
	p.compiled = compileBots(norm.Bots)
	p.mu.Unlock()
	return norm, nil
}

func (p *FeishuWebhookPlugin) handleSavePrimaryConfig(ctx context.Context, body []byte) *pluginsdk.ActionResponse {
	var req struct {
		Enabled         *bool    `json:"enabled"`
		WebBaseURL      string   `json:"web_base_url"`
		TimeRange       string   `json:"time_range"`
		InterceptWebSub *bool    `json:"intercept_web_subscribe"`
		DedupWindowSec  *int     `json:"dedup_window_sec"`
		TimeoutSec      *int     `json:"timeout_sec"`
		MaxRetries      *int     `json:"max_retries"`
		BotEnabled      *bool    `json:"bot_enabled"`
		BotID           string   `json:"bot_id"`
		BotName         string   `json:"bot_name"`
		WebhookURL      string   `json:"webhook_url"`
		Secret          string   `json:"secret"`
		KeywordHint     string   `json:"keyword_hint"`
		MsgFormat       string   `json:"msg_format"`
		CardTemplate    string   `json:"card_template"`
		Switches        []string `json:"switches"`
		EventTypes      []string `json:"event_types"`
		IncludeRegex    string   `json:"include_regex"`
		ExcludeRegex    string   `json:"exclude_regex"`
		AtAll           bool     `json:"at_all"`
		AtUserIDs       string   `json:"at_user_ids"`
		ShowLinkBtn     *bool    `json:"show_link_btn"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return pluginsdk.Fail("主配置参数解析失败: " + err.Error())
	}

	cur, _ := p.snapshotConfig()
	next := cur.Clone()
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	next.WebBaseURL = req.WebBaseURL
	next.TimeRange = req.TimeRange
	if req.InterceptWebSub != nil {
		next.InterceptWebSub = *req.InterceptWebSub
	}
	if req.DedupWindowSec != nil {
		next.DedupWindowSec = *req.DedupWindowSec
	}
	if req.TimeoutSec != nil {
		next.TimeoutSec = *req.TimeoutSec
	}
	if req.MaxRetries != nil {
		next.MaxRetries = *req.MaxRetries
	}

	if strings.TrimSpace(req.WebhookURL) != "" {
		botEnabled := true
		if req.BotEnabled != nil {
			botEnabled = *req.BotEnabled
		}
		showLink := true
		if req.ShowLinkBtn != nil {
			showLink = *req.ShowLinkBtn
		}
		botID := nonEmpty(req.BotID, "feishu-main")
		secretVal := strings.TrimSpace(req.Secret)
		if secretVal == "" && len(cur.Bots) > 0 && cur.Bots[0].Secret != "" {
			secretVal = cur.Bots[0].Secret
		}
		primary := BotConfig{
			ID:           botID,
			Name:         req.BotName,
			Enabled:      botEnabled,
			WebhookURL:   req.WebhookURL,
			Secret:       secretVal,
			HasSecret:    secretVal != "",
			KeywordHint:  req.KeywordHint,
			MsgFormat:    req.MsgFormat,
			CardTemplate: req.CardTemplate,
			Switches:     req.Switches,
			EventTypes:   req.EventTypes,
			IncludeRegex: req.IncludeRegex,
			ExcludeRegex: req.ExcludeRegex,
			AtAll:        req.AtAll,
			AtUserIDs:    req.AtUserIDs,
			ShowLinkBtn:  showLink,
		}
		if len(next.Bots) == 0 {
			next.Bots = []BotConfig{primary}
		} else {
			next.Bots[0] = primary
		}
	}

	norm, err := p.persistConfig(ctx, next)
	if err != nil {
		return pluginsdk.Fail(err.Error())
	}
	return pluginsdk.OK(norm.MaskedCopy(), "飞书 Webhook 配置已保存并生效")
}

func (p *FeishuWebhookPlugin) handleUpsertBot(ctx context.Context, body []byte) *pluginsdk.ActionResponse {
	var b BotConfig
	if err := json.Unmarshal(body, &b); err != nil {
		return pluginsdk.Fail("机器人参数解析失败: " + err.Error())
	}
	if strings.TrimSpace(b.ID) == "" {
		return pluginsdk.Fail("机器人 ID 不能为空")
	}
	b.ShowLinkBtn = true

	cur, _ := p.snapshotConfig()
	next := cur.Clone()
	replaced := false
	for i := range next.Bots {
		if next.Bots[i].ID == strings.TrimSpace(b.ID) {
			if (strings.TrimSpace(b.Secret) == "" || strings.TrimSpace(b.Secret) == secretMaskSentinel) && next.Bots[i].Secret != "" {
				b.Secret = next.Bots[i].Secret
				b.HasSecret = true
			}
			next.Bots[i] = b
			replaced = true
			break
		}
	}
	if !replaced {
		next.Bots = append(next.Bots, b)
	}
	norm, err := p.persistConfig(ctx, next)
	if err != nil {
		return pluginsdk.Fail(err.Error())
	}
	verb := "新增"
	if replaced {
		verb = "更新"
	}
	return pluginsdk.OK(norm.MaskedCopy(), fmt.Sprintf("已%s飞书群机器人「%s」", verb, b.Name))
}

func (p *FeishuWebhookPlugin) handleBotOp(ctx context.Context, body []byte) *pluginsdk.ActionResponse {
	var req struct {
		BotID     string `json:"bot_id"`
		Operation string `json:"operation"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return pluginsdk.Fail("操作参数解析失败: " + err.Error())
	}
	botID := strings.TrimSpace(req.BotID)
	if botID == "" {
		return pluginsdk.Fail("请填写目标机器人 ID")
	}
	switch strings.ToLower(strings.TrimSpace(req.Operation)) {
	case "test":
		raw, _ := json.Marshal(map[string]any{"bot_id": botID})
		return p.handleTestSend(ctx, raw)
	case "toggle":
		cur, _ := p.snapshotConfig()
		next := cur.Clone()
		found := false
		newState := false
		for i := range next.Bots {
			if next.Bots[i].ID == botID {
				next.Bots[i].Enabled = !next.Bots[i].Enabled
				newState = next.Bots[i].Enabled
				found = true
				break
			}
		}
		if !found {
			return pluginsdk.Fail("未找到机器人 ID: " + botID)
		}
		norm, err := p.persistConfig(ctx, next)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		st := "停用"
		if newState {
			st = "启用"
		}
		return pluginsdk.OK(norm.MaskedCopy(), fmt.Sprintf("已将机器人 %s 切换为%s", botID, st))
	case "delete":
		cur, _ := p.snapshotConfig()
		next := cur.Clone()
		filtered := make([]BotConfig, 0, len(next.Bots))
		found := false
		for _, b := range next.Bots {
			if b.ID == botID {
				found = true
				continue
			}
			filtered = append(filtered, b)
		}
		if !found {
			return pluginsdk.Fail("未找到机器人 ID: " + botID)
		}
		next.Bots = filtered
		norm, err := p.persistConfig(ctx, next)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(norm.MaskedCopy(), "已删除机器人: "+botID)
	default:
		return pluginsdk.Fail("未知操作类型: " + req.Operation)
	}
}

func (p *FeishuWebhookPlugin) handleTestSend(ctx context.Context, body []byte) *pluginsdk.ActionResponse {
	var req struct {
		BotID string     `json:"bot_id"`
		Bot   *BotConfig `json:"bot,omitempty"`
		Title string     `json:"title"`
		Text  string     `json:"text"`
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &req)
	}

	cfg, _ := p.snapshotConfig()
	var target BotConfig
	found := false
	if req.Bot != nil {
		normCfg, err := NormalizeAndValidate(Config{
			Enabled:        true,
			WebBaseURL:     cfg.WebBaseURL,
			DedupWindowSec: cfg.DedupWindowSec,
			TimeoutSec:     cfg.TimeoutSec,
			MaxRetries:     cfg.MaxRetries,
			Bots:           []BotConfig{*req.Bot},
		}, cfg)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		target = normCfg.Bots[0]
		found = true
	} else if strings.TrimSpace(req.BotID) != "" {
		for _, b := range cfg.Bots {
			if b.ID == strings.TrimSpace(req.BotID) {
				target = b
				found = true
				break
			}
		}
	} else if len(cfg.Bots) > 0 {
		target = cfg.Bots[0]
		found = true
	}
	if !found {
		return pluginsdk.Fail("请先填写飞书 Webhook URL 并点击保存，再发送测试消息")
	}

	title := nonEmpty(req.Title, fmt.Sprintf("MoviePilot-Neo 飞书连通性测试 (%s)", target.Name))
	text := nonEmpty(req.Text, fmt.Sprintf("飞书 Webhook 机器人 **%s** 连接正常！\n- 消息样式：`%s`\n- 加签校验：`%v`\n- 通知场景：`%s`\n- 发送时间：`%s`",
		target.Name, target.MsgFormat, target.Secret != "", strings.Join(target.Switches, ", "), p.now().Format("2006-01-02 15:04:05")))

	res := p.feishu.Send(ctx, target, FeishuMessage{
		EventType: "test",
		MType:     "系统",
		Title:     title,
		Text:      text,
		Timestamp: p.now(),
	}, cfg.WebBaseURL, cfg.TimeoutSec, 0)

	rec := DeliveryRecord{
		ID:         fmt.Sprintf("fsh-%d-%d", p.now().UnixMilli(), p.histSeq.Add(1)),
		Time:       p.now().Format("2006-01-02 15:04:05"),
		BotID:      target.ID,
		BotName:    target.Name,
		EventType:  "test",
		MType:      "系统",
		MsgFormat:  target.MsgFormat,
		Title:      title,
		Text:       truncateText(text, 300),
		Kind:       "test",
		Success:    res.Success,
		HTTPStatus: res.HTTPStatus,
		Code:       res.Code,
		LatencyMs:  res.LatencyMs,
	}
	if !res.Success {
		rec.ErrMsg = res.Msg
	}
	p.appendHistory(ctx, rec)

	if !res.Success {
		return pluginsdk.Fail(res.Msg, res)
	}
	return pluginsdk.OK(res, fmt.Sprintf("测试卡片已成功发送到「%s」（耗时 %dms）", target.Name, res.LatencyMs))
}

func (p *FeishuWebhookPlugin) handleReviewRequestAction(ctx context.Context, body []byte) *pluginsdk.ActionResponse {
	var req struct {
		RequestID string `json:"request_id"`
		Action    string `json:"action"` // approve | reject
		Note      string `json:"note"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return pluginsdk.Fail("审批参数解析失败: " + err.Error())
	}
	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		return pluginsdk.Fail("请填写目标求片单号")
	}
	approve := strings.EqualFold(strings.TrimSpace(req.Action), "approve")
	rec, msg, ok := p.ReviewMediaRequest(ctx, reqID, approve, "admin", req.Note)
	if !ok {
		return pluginsdk.Fail(msg, rec)
	}
	return pluginsdk.OK(rec, msg)
}

func (p *FeishuWebhookPlugin) handleExternalSend(ctx context.Context, body []byte, kind string, isWorkflow bool) *pluginsdk.ActionResponse {
	var raw map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &raw); err != nil {
			return pluginsdk.Fail("请求参数 JSON 解析失败: " + err.Error())
		}
	}
	params := raw
	if isWorkflow {
		if nested, ok := raw["params"].(map[string]any); ok && nested != nil {
			params = nested
		}
	}
	botID := strings.TrimSpace(anyToString(params["bot_id"]))
	title := strings.TrimSpace(anyToString(params["title"]))
	text := strings.TrimSpace(anyToString(params["text"]))
	link := strings.TrimSpace(anyToString(params["link"]))
	if title == "" && text == "" {
		return pluginsdk.Fail("title 与 text 不能同时为空")
	}
	sent, failed, records := p.DispatchMessage(ctx, FeishuMessage{
		EventType: kind,
		MType:     "系统",
		Title:     title,
		Text:      text,
		Link:      link,
		Timestamp: p.now(),
	}, botID, kind)
	if sent == 0 && failed == 0 {
		return pluginsdk.Fail("没有匹配的已启用飞书机器人，请先配置并启用至少一个 Webhook 机器人")
	}
	if sent == 0 && failed > 0 {
		errMsg := "发送失败"
		if len(records) > 0 && records[0].ErrMsg != "" {
			errMsg = records[0].ErrMsg
		}
		return pluginsdk.Fail(errMsg, map[string]any{"sent_count": sent, "failed_count": failed, "records": records})
	}
	return pluginsdk.OK(map[string]any{"sent_count": sent, "failed_count": failed, "records": records}, fmt.Sprintf("飞书消息已发送（成功 %d，失败 %d）", sent, failed))
}
