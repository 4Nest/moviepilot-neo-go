package api

import (
	"context"
	"fmt"
	"html"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const tgSubscribePageSize = 5

// DefaultTelegramCommands 返回需通过 Bot API setMyCommands 注册的内置斜杠命令菜单。
func DefaultTelegramCommands() []notify.TelegramBotCommand {
	return []notify.TelegramBotCommand{
		{Command: "subscribes", Description: "查看与管理当前订阅列表"},
		{Command: "downloading", Description: "查看正在下载的任务与速率"},
		{Command: "sites", Description: "查看站点启用状态与概览"},
		{Command: "cookiecloud", Description: "触发 CookieCloud 站点同步"},
		{Command: "mediaserver_sync", Description: "触发媒体服务器数据同步"},
		{Command: "transfer", Description: "触发下载文件立即整理"},
		{Command: "clear_cache", Description: "清理系统运行缓存"},
		{Command: "version", Description: "查看版本与运行状态"},
		{Command: "help", Description: "查看交互命令帮助"},
	}
}

// TelegramBotDeps 汇总 Telegram Bot 双向交互与命令管理所需的运行时依赖。
type TelegramBotDeps struct {
	ClientProvider  func() *notify.TelegramClient
	DB              *db.DB
	Config          *config.Manager
	Logs            *logging.Manager
	Cache           *cache.ShardedLRU
	Bus             domain.EventPublisher
	WebhookProc     *mediaserver.WebhookProcessor
	Cloud115        *cloud115.Client
	PluginMgr       *pluginhost.Manager
	Downloader      *downloader.MultiManager
	MediaServer     *mediaserver.Manager
	Metadata        *metadata.Aggregator
	SubscribeRepo   *chain.DBSubscribeRepository
	SubscribeChain  *chain.SubscribeChain
	SiteChain       *chain.SiteChain
	Scheduler            *scheduler.Scheduler
	TriggerMediaSync     func()
	RetryTransferHistory func(ctx context.Context, historyID int64) (string, error)
	OnClearCache         func() int
	Superuser            string
}

type tgBotRuntime struct {
	deps TelegramBotDeps
}

// NewTelegramBotHandler 构建完整的 Telegram Bot 双向交互分发器：
// - 支持内置斜杠命令（/subscribes /downloading /sites /cookiecloud /mediaserver_sync /transfer /clear_cache /version /help /start）
// - 支持自然文字直接搜片并展示内联一键订阅按钮
// - 支持订阅翻页/暂停/恢复/搜索/删除与下载任务暂停/恢复内联回调
// - 完整保留磁力/ed2k/115 入库链接、Emby 删片确认、求片审批与插件事件回调
func NewTelegramBotHandler(deps TelegramBotDeps) *notify.TelegramInteractionHandler {
	rt := &tgBotRuntime{deps: deps}
	return &notify.TelegramInteractionHandler{
		OnIngestLink:      rt.handleIngestLink,
		OnDeleteConfirm:   rt.handleDeleteConfirm,
		OnRequestApproval: rt.handleRequestApproval,
		OnTextMessage:     rt.handleTextMessage,
		OnCallback:        rt.handleCallback,
	}
}

func (rt *tgBotRuntime) client() *notify.TelegramClient {
	if rt.deps.ClientProvider != nil {
		return rt.deps.ClientProvider()
	}
	return nil
}

func (rt *tgBotRuntime) isAdmin(from *notify.TelegramUser) bool {
	cli := rt.client()
	if cli == nil {
		return true
	}
	return cli.IsAdminUser(from)
}

func (rt *tgBotRuntime) reply(ctx context.Context, chatID, title, text string, buttons [][]domain.ActionButton) error {
	cli := rt.client()
	if cli == nil {
		return nil
	}
	_, err := cli.Send(ctx, domain.NotificationMessage{
		Channel:    cli.Name(),
		UserID:     chatID,
		Title:      title,
		Text:       text,
		Buttons:    buttons,
		ForcePlain: true,
	})
	return err
}

func (rt *tgBotRuntime) handleIngestLink(ctx context.Context, ev notify.IngestEvent) error {
	if rt.deps.Logs != nil {
		rt.deps.Logs.Logger(domain.ScopeNotification).InfoContext(ctx, "收到 Telegram 入库链接指令", "link_count", len(ev.Links))
	}
	submitted := 0
	var failedMsgs []string
	for _, lk := range ev.Links {
		if rt.deps.Cloud115 != nil && (lk.Kind == "magnet" || lk.Kind == "ed2k") {
			if _, err := rt.deps.Cloud115.AddOfflineTask(ctx, lk.RawURL, "", ""); err != nil {
				failedMsgs = append(failedMsgs, err.Error())
			} else {
				submitted++
			}
		}
	}
	if rt.deps.Bus != nil {
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, map[string]any{"source": "telegram_ingest", "count": len(ev.Links)})
	}
	if ev.ChatID != "" && rt.client() != nil {
		var lines []string
		lines = append(lines, fmt.Sprintf("识别到 %d 条链接。", len(ev.Links)))
		if submitted > 0 {
			lines = append(lines, fmt.Sprintf("已提交 %d 条离线下载任务至 115 云盘。", submitted))
		}
		if len(failedMsgs) > 0 {
			lines = append(lines, "部分提交失败："+strings.Join(failedMsgs, "；"))
		}
		if submitted == 0 && len(failedMsgs) == 0 {
			lines = append(lines, "已广播入库链接事件，等待关联处理器接管。")
		}
		_ = rt.reply(ctx, ev.ChatID, "🔗 入库链接已接收", strings.Join(lines, "\n"), nil)
	}
	return nil
}

func (rt *tgBotRuntime) handleDeleteConfirm(ctx context.Context, ev notify.DeleteConfirmEvent) (*notify.CallbackResponse, error) {
	action := "reject"
	if ev.Confirmed {
		action = "strm"
	}
	return dispatchEmbyDeleteCallback(ctx, rt.deps.WebhookProc, ev.ItemID, action)
}

func (rt *tgBotRuntime) handleRequestApproval(ctx context.Context, ev notify.RequestApprovalEvent) (*notify.CallbackResponse, error) {
	action := "reject"
	if ev.Approved {
		action = "approve"
	}
	payload := map[string]any{
		"channel":       "telegram",
		"callback_data": fmt.Sprintf("req_approve:%s:%s", ev.RequestID, action),
		"request_id":    ev.RequestID,
		"action":        action,
		"chat_id":       ev.ChatID,
		"message_id":    ev.MessageID,
		"userid":        ev.UserID,
		"username":      ev.Username,
	}
	if rt.deps.Bus != nil {
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, payload)
	}
	if rt.deps.PluginMgr != nil {
		rt.deps.PluginMgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
			Type:    string(domain.EventMessageAction),
			Source:  "telegram",
			Payload: payload,
		})
	}
	return &notify.CallbackResponse{
		ToastText:    "已提交审批动作: " + action,
		UpdateCard:   true,
		UpdatedTitle: "求片审批已处理",
		UpdatedText:  fmt.Sprintf("求片审批单 %s 已由 %s 处理（动作：%s）", ev.RequestID, ev.Username, action),
	}, nil
}

// parseTelegramCommand 解析 /cmd@botname arg1 arg2 格式命令。
func parseTelegramCommand(text string) (cmd string, args string, isCmd bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	head := trimmed
	if idx := strings.IndexAny(trimmed, " \t\r\n"); idx >= 0 {
		head = trimmed[:idx]
		args = strings.TrimSpace(trimmed[idx+1:])
	}
	head = strings.TrimPrefix(head, "/")
	if at := strings.IndexByte(head, '@'); at >= 0 {
		head = head[:at]
	}
	cmd = strings.ToLower(strings.TrimSpace(head))
	if cmd == "" {
		return "", "", false
	}
	return cmd, args, true
}

func (rt *tgBotRuntime) handleTextMessage(ctx context.Context, msg *notify.TelegramMessage) error {
	if msg == nil {
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}
	if text == "" {
		return nil
	}
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if rt.deps.Logs != nil {
		var fromID int64
		if msg.From != nil {
			fromID = msg.From.ID
		}
		rt.deps.Logs.Logger(domain.ScopeNotification).InfoContext(ctx, "收到 Telegram 交互消息",
			"chat_id", chatID,
			"from_id", fromID,
			"is_command", strings.HasPrefix(text, "/"),
		)
	}

	if cmd, args, isCmd := parseTelegramCommand(text); isCmd {
		switch cmd {
		case "start", "help":
			title, body, btns := rt.buildHelpView()
			return rt.reply(ctx, chatID, title, body, btns)
		case "version":
			title, body, btns := rt.buildVersionView(ctx)
			return rt.reply(ctx, chatID, title, body, btns)
		case "subscribes", "subscribe", "subs":
			title, body, btns := rt.buildSubscribesView(ctx, 1, args, rt.isAdmin(msg.From))
			return rt.reply(ctx, chatID, title, body, btns)
		case "downloading", "download", "dl":
			title, body, btns := rt.buildDownloadingView(ctx)
			return rt.reply(ctx, chatID, title, body, btns)
		case "sites", "site":
			title, body, btns := rt.buildSitesView(ctx)
			return rt.reply(ctx, chatID, title, body, btns)
		case "cookiecloud":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行 CookieCloud 同步命令。", nil)
			}
			title, body := rt.triggerSchedulerJob(ctx, scheduler.JobCookieCloud, "CookieCloud 站点同步")
			return rt.reply(ctx, chatID, title, body, nil)
		case "mediaserver_sync":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行媒体服务器同步命令。", nil)
			}
			title, body := rt.triggerMediaServerSync(ctx)
			return rt.reply(ctx, chatID, title, body, nil)
		case "transfer":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行下载文件整理命令。", nil)
			}
			title, body := rt.triggerSchedulerJob(ctx, scheduler.JobTransfer, "下载文件整理")
			return rt.reply(ctx, chatID, title, body, nil)
		case "clear_cache":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行清理缓存命令。", nil)
			}
			removed := rt.performClearCache()
			return rt.reply(ctx, chatID, "🧹 缓存清理完成", fmt.Sprintf("已清理 %d 条运行内存缓存、识别缓存与订阅日历缓存。", removed), nil)
		default:
			return rt.reply(ctx, chatID, "❓ 未知命令", fmt.Sprintf("未识别的命令 /%s，可点击下方按钮或发送 /help 查看可用指令。", cmd), [][]domain.ActionButton{
				{
					{Text: "📖 查看帮助", CallbackData: "tg_nav:help"},
					{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
				},
			})
		}
	}

	// 非斜杠自然文字：执行影视搜索并提供一键订阅内联按钮
	return rt.handleSearchText(ctx, chatID, text)
}

func (rt *tgBotRuntime) handleCallback(ctx context.Context, cb *notify.TelegramCallbackQuery) (*notify.CallbackResponse, error) {
	if cb == nil {
		return nil, nil
	}
	data := strings.TrimSpace(cb.Data)
	fromCopy := cb.From

	// 1. Emby 删片三按钮
	if strings.HasPrefix(data, "emby_del:") {
		parts := strings.Split(data, ":")
		if len(parts) >= 3 {
			return dispatchEmbyDeleteCallback(ctx, rt.deps.WebhookProc, parts[1], parts[2])
		}
	}

	// 2. 快捷导航按钮
	if strings.HasPrefix(data, "tg_nav:") {
		target := strings.TrimPrefix(data, "tg_nav:")
		switch target {
		case "help":
			t, b, btns := rt.buildHelpView()
			return &notify.CallbackResponse{ToastText: "已打开帮助", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
		case "sub":
			t, b, btns := rt.buildSubscribesView(ctx, 1, "", rt.isAdmin(&fromCopy))
			return &notify.CallbackResponse{ToastText: "已刷新订阅列表", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
		case "dl":
			t, b, btns := rt.buildDownloadingView(ctx)
			return &notify.CallbackResponse{ToastText: "已刷新下载队列", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
		case "sites":
			t, b, btns := rt.buildSitesView(ctx)
			return &notify.CallbackResponse{ToastText: "已刷新站点概览", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
		case "ver":
			t, b, btns := rt.buildVersionView(ctx)
			return &notify.CallbackResponse{ToastText: "已刷新系统状态", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
		}
	}

	// 3. 订阅分页与内联控制
	if strings.HasPrefix(data, "tg_sub:") {
		return rt.handleSubscribeCallback(ctx, data, &fromCopy)
	}

	// 4. 下载任务实时控制
	if strings.HasPrefix(data, "tg_dl:") {
		return rt.handleDownloadCallback(ctx, data, &fromCopy)
	}

	// 5. 搜片结果一键订阅
	if strings.HasPrefix(data, "tg_add:") {
		return rt.handleQuickSubscribeCallback(ctx, data, &fromCopy)
	}

	// 6. 整理失败通知一键重试
	if strings.HasPrefix(data, "tg_retry:") {
		return rt.handleTransferRetryCallback(ctx, cb, data, &fromCopy)
	}

	// 7. 其余回调透传给 EventBus + PluginHost
	payload := map[string]any{
		"channel":       "telegram",
		"callback_id":   cb.ID,
		"callback_data": data,
		"text":          data,
		"userid":        strconv.FormatInt(cb.From.ID, 10),
		"username":      cb.From.Username,
	}
	if cb.Message != nil {
		payload["message_id"] = strconv.FormatInt(cb.Message.MessageID, 10)
		payload["chat_id"] = strconv.FormatInt(cb.Message.Chat.ID, 10)
	}
	if rt.deps.Bus != nil {
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, payload)
	}
	if rt.deps.PluginMgr != nil {
		rt.deps.PluginMgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
			Type:    string(domain.EventMessageAction),
			Source:  "telegram",
			Payload: payload,
		})
	}
	return &notify.CallbackResponse{ToastText: "指令已接收"}, nil
}

func (rt *tgBotRuntime) buildHelpView() (string, string, [][]domain.ActionButton) {
	lines := []string{
		"可用斜杠命令：",
		"• /subscribes [关键词] — 查看与管理订阅（暂停/恢复/搜索）",
		"• /downloading — 查看正在下载的任务与实时速率",
		"• /sites — 查看站点启用状态概览",
		"• /cookiecloud — 立即触发 CookieCloud 同步（管理员）",
		"• /mediaserver_sync — 触发媒体服务器数据同步（管理员）",
		"• /transfer — 触发下载文件立即整理（管理员）",
		"• /clear_cache — 清理系统运行缓存（管理员）",
		"• /version — 查看当前版本与系统运行概览",
		"",
		"💡 快捷交互：",
		"• 直接发送影视名称即可搜索并点击按钮一键订阅",
		"• 直接发送磁力 / ed2k / 115 分享链接将自动提交入库",
	}
	btns := [][]domain.ActionButton{
		{
			{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
			{Text: "⬇️ 正在下载", CallbackData: "tg_nav:dl"},
		},
		{
			{Text: "🌐 站点状态", CallbackData: "tg_nav:sites"},
			{Text: "ℹ️ 版本状态", CallbackData: "tg_nav:ver"},
		},
	}
	return "🤖 MoviePilot-Neo-Go 交互指南", strings.Join(lines, "\n"), btns
}

func (rt *tgBotRuntime) buildVersionView(ctx context.Context) (string, string, [][]domain.ActionButton) {
	ver := strings.TrimSpace(config.AppVersion)
	if ver == "" {
		ver = "dev"
	}
	sha := strings.TrimSpace(config.BuildSHA)
	if len(sha) > 8 {
		sha = sha[:8]
	}
	subCount := 0
	if rt.deps.SubscribeRepo != nil {
		if subs, err := rt.deps.SubscribeRepo.ListActiveSubscribes(ctx); err == nil {
			subCount = len(subs)
		}
	}
	dlCount := 0
	if rt.deps.Downloader != nil {
		dlCount = len(rt.deps.Downloader.ListNames())
	}
	msCount := 0
	if rt.deps.MediaServer != nil {
		msCount = len(rt.deps.MediaServer.ListClients())
	}
	siteCount := 0
	if rt.deps.DB != nil {
		if sites, err := rt.deps.DB.ListSites(ctx); err == nil {
			for _, st := range sites {
				if st.IsActive {
					siteCount++
				}
			}
		}
	}
	cacheSize := 0
	if rt.deps.Cache != nil {
		cacheSize = rt.deps.Cache.Stats().Size
	}
	lines := []string{
		fmt.Sprintf("版本：%s", ver),
	}
	if sha != "" && sha != "dev" {
		lines = append(lines, fmt.Sprintf("构建：%s", sha))
	}
	if bt := strings.TrimSpace(config.BuildTime); bt != "" && bt != "unknown" {
		lines = append(lines, fmt.Sprintf("时间：%s", bt))
	}
	lines = append(lines,
		fmt.Sprintf("运行环境：%s (%s/%s)", runtime.Version(), runtime.GOOS, runtime.GOARCH),
		fmt.Sprintf("活跃订阅：%d · 启用站点：%d", subCount, siteCount),
		fmt.Sprintf("下载器：%d · 媒体服务器：%d · 缓存条目：%d", dlCount, msCount, cacheSize),
	)
	btns := [][]domain.ActionButton{
		{
			{Text: "🔄 刷新", CallbackData: "tg_nav:ver"},
			{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
			{Text: "⬇️ 正在下载", CallbackData: "tg_nav:dl"},
		},
	}
	return "ℹ️ MoviePilot-Neo-Go 系统状态", strings.Join(lines, "\n"), btns
}

func tgSubStateBadge(state string) string {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "R":
		return "🟢 运行中"
	case "N":
		return "🆕 新建"
	case "P":
		return "⏳ 等待中"
	case "S":
		return "⏸️ 已暂停"
	case "H":
		return "✨ 洗版待机"
	default:
		return "⚪ " + strings.TrimSpace(state)
	}
}

func tgSubProgressText(sub *chain.SubscribeRecord) string {
	if sub == nil {
		return ""
	}
	if sub.Type == domain.MediaTypeMovie {
		if sub.BestVersion {
			return "电影 · 洗版"
		}
		return "电影"
	}
	seasonStr := ""
	if sub.Season > 0 {
		seasonStr = fmt.Sprintf("S%02d", sub.Season)
	}
	if sub.TotalEpisode > 0 {
		lack := sub.LackEpisode
		if lack < 0 {
			lack = 0
		}
		completed := sub.TotalEpisode - lack
		if completed < 0 {
			completed = 0
		}
		if len(sub.CompletedEpisodes) > completed {
			completed = len(sub.CompletedEpisodes)
		}
		if seasonStr != "" {
			return fmt.Sprintf("%s · %d/%d集", seasonStr, completed, sub.TotalEpisode)
		}
		return fmt.Sprintf("%d/%d集", completed, sub.TotalEpisode)
	}
	if seasonStr != "" {
		return seasonStr
	}
	return "剧集"
}

func (rt *tgBotRuntime) loadSubscribesSorted(ctx context.Context, keyword string) ([]*chain.SubscribeRecord, error) {
	if rt.deps.SubscribeRepo == nil {
		return nil, nil
	}
	subs, err := rt.deps.SubscribeRepo.ListAllSubscribes(ctx)
	if err != nil {
		return nil, err
	}
	kw := strings.ToLower(strings.TrimSpace(keyword))
	filtered := make([]*chain.SubscribeRecord, 0, len(subs))
	for _, s := range subs {
		if s == nil {
			continue
		}
		if kw != "" {
			nameLow := strings.ToLower(s.Name)
			kwLow := strings.ToLower(s.Keyword)
			if !strings.Contains(nameLow, kw) && !strings.Contains(kwLow, kw) && strconv.FormatInt(s.ID, 10) != kw {
				continue
			}
		}
		filtered = append(filtered, s)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].ID > filtered[j].ID
	})
	return filtered, nil
}

func (rt *tgBotRuntime) buildSubscribesView(ctx context.Context, page int, keyword string, isAdmin bool) (string, string, [][]domain.ActionButton) {
	if rt.deps.SubscribeRepo == nil {
		return "📋 订阅列表", "订阅仓库未就绪。", nil
	}
	subs, err := rt.loadSubscribesSorted(ctx, keyword)
	if err != nil {
		return "📋 订阅列表", "读取订阅失败：" + err.Error(), nil
	}
	total := len(subs)
	if total == 0 {
		msg := "当前暂无订阅记录，直接发送片名即可快速搜索并订阅。"
		if strings.TrimSpace(keyword) != "" {
			msg = fmt.Sprintf("未找到匹配「%s」的订阅。", strings.TrimSpace(keyword))
		}
		return "📋 订阅列表", msg, [][]domain.ActionButton{
			{{Text: "🔄 刷新", CallbackData: "tg_sub:page:1"}},
		}
	}
	totalPages := (total + tgSubscribePageSize - 1) / tgSubscribePageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * tgSubscribePageSize
	end := start + tgSubscribePageSize
	if end > total {
		end = total
	}
	pageItems := subs[start:end]

	var lines []string
	if strings.TrimSpace(keyword) != "" {
		lines = append(lines, fmt.Sprintf("筛选「%s」：共 %d 条（第 %d/%d 页）", strings.TrimSpace(keyword), total, page, totalPages))
	} else {
		lines = append(lines, fmt.Sprintf("共 %d 条订阅（第 %d/%d 页）", total, page, totalPages))
	}
	lines = append(lines, "")

	var buttons [][]domain.ActionButton
	for idx, sub := range pageItems {
		yearPart := ""
		if strings.TrimSpace(sub.Year) != "" {
			yearPart = " (" + strings.TrimSpace(sub.Year) + ")"
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s  #%d\n   %s · %s",
			start+idx+1,
			sub.Name,
			yearPart,
			sub.ID,
			tgSubStateBadge(sub.State),
			tgSubProgressText(sub),
		))
		shortTitle := truncateRunes(sub.Name, 10)
		toggleLabel := fmt.Sprintf("⏸ 暂停 %s", shortTitle)
		if strings.EqualFold(sub.State, "S") {
			toggleLabel = fmt.Sprintf("▶️ 恢复 %s", shortTitle)
		}
		row := []domain.ActionButton{
			{Text: toggleLabel, CallbackData: fmt.Sprintf("tg_sub:toggle:%d:%d", sub.ID, page)},
			{Text: "🔍 搜片", CallbackData: fmt.Sprintf("tg_sub:search:%d:%d", sub.ID, page)},
		}
		if isAdmin {
			row = append(row, domain.ActionButton{
				Text:         "🗑 删除",
				CallbackData: fmt.Sprintf("tg_sub:del:%d:%d", sub.ID, page),
			})
		}
		buttons = append(buttons, row)
	}

	navRow := make([]domain.ActionButton, 0, 3)
	if page > 1 {
		navRow = append(navRow, domain.ActionButton{Text: "⬅️ 上一页", CallbackData: fmt.Sprintf("tg_sub:page:%d", page-1)})
	}
	navRow = append(navRow, domain.ActionButton{Text: "🔄 刷新", CallbackData: fmt.Sprintf("tg_sub:page:%d", page)})
	if page < totalPages {
		navRow = append(navRow, domain.ActionButton{Text: "下一页 ➡️", CallbackData: fmt.Sprintf("tg_sub:page:%d", page+1)})
	}
	buttons = append(buttons, navRow)

	return fmt.Sprintf("📋 订阅列表（%d）", total), strings.Join(lines, "\n"), buttons
}

func (rt *tgBotRuntime) handleSubscribeCallback(ctx context.Context, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	parts := strings.Split(data, ":")
	if len(parts) < 3 {
		return &notify.CallbackResponse{ToastText: "无效的订阅指令"}, nil
	}
	action := parts[1]
	isAdmin := rt.isAdmin(from)
	switch action {
	case "page":
		page, _ := strconv.Atoi(parts[2])
		t, b, btns := rt.buildSubscribesView(ctx, page, "", isAdmin)
		return &notify.CallbackResponse{ToastText: fmt.Sprintf("第 %d 页", maxInt(page, 1)), UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	case "toggle":
		if len(parts) < 4 || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅服务未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		page, _ := strconv.Atoi(parts[3])
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		toast := "已暂停订阅"
		if strings.EqualFold(sub.State, "S") {
			sub.State = "R"
			toast = "已恢复订阅：" + truncateRunes(sub.Name, 14)
		} else {
			sub.State = "S"
			toast = "已暂停订阅：" + truncateRunes(sub.Name, 14)
		}
		if err := rt.deps.SubscribeRepo.SaveSubscribe(ctx, sub); err != nil {
			return &notify.CallbackResponse{ToastText: "状态更新失败: " + err.Error(), ShowAlert: true}, nil
		}
		t, b, btns := rt.buildSubscribesView(ctx, page, "", isAdmin)
		return &notify.CallbackResponse{ToastText: toast, UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	case "search":
		if len(parts) < 4 || rt.deps.SubscribeChain == nil || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅搜索引擎未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		go func(subID int64) {
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			_, _ = rt.deps.SubscribeChain.ExecuteSubscribeSearch(sctx, subID, "manual", nil)
		}(id)
		return &notify.CallbackResponse{ToastText: "已在后台触发搜索：" + truncateRunes(sub.Name, 14)}, nil
	case "del":
		if !isAdmin {
			return &notify.CallbackResponse{ToastText: "仅管理员可删除订阅", ShowAlert: true}, nil
		}
		if len(parts) < 4 || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅服务未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		page, _ := strconv.Atoi(parts[3])
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		if rt.deps.SubscribeChain != nil {
			rt.deps.SubscribeChain.ReleaseLeasesBySubscribeID(id)
		}
		if err := rt.deps.SubscribeRepo.ArchiveSubscribe(ctx, sub); err != nil {
			return &notify.CallbackResponse{ToastText: "删除订阅失败: " + err.Error(), ShowAlert: true}, nil
		}
		t, b, btns := rt.buildSubscribesView(ctx, page, "", isAdmin)
		return &notify.CallbackResponse{ToastText: "已删除订阅：" + truncateRunes(sub.Name, 14), UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	default:
		return &notify.CallbackResponse{ToastText: "未知订阅操作"}, nil
	}
}

type tgDownloadingItem struct {
	DLName string
	DLIdx  int
	Item   downloader.TorrentItem
}

func (rt *tgBotRuntime) collectDownloadingItems(ctx context.Context) ([]string, []tgDownloadingItem, int64, int64) {
	if rt.deps.Downloader == nil {
		return nil, nil, 0, 0
	}
	names := rt.deps.Downloader.ListNames()
	sort.Strings(names)
	var items []tgDownloadingItem
	var totalDown, totalUp int64
	for idx, name := range names {
		drv, err := rt.deps.Downloader.Get(name)
		if err != nil || drv == nil {
			continue
		}
		if stats, serr := drv.GetTransferStats(ctx); serr == nil && stats != nil {
			totalDown += stats.DownloadSpeed
			totalUp += stats.UploadSpeed
		}
		torrents, terr := rt.deps.Downloader.ListTorrents(ctx, name, downloader.ListFilter{})
		if terr != nil {
			continue
		}
		for _, tor := range torrents {
			if tor.IsCompleted && tor.Progress >= 99.9 {
				continue
			}
			items = append(items, tgDownloadingItem{
				DLName: name,
				DLIdx:  idx,
				Item:   tor,
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Item.DownloadSpeed != items[j].Item.DownloadSpeed {
			return items[i].Item.DownloadSpeed > items[j].Item.DownloadSpeed
		}
		return items[i].Item.Progress > items[j].Item.Progress
	})
	return names, items, totalDown, totalUp
}

func (rt *tgBotRuntime) buildDownloadingView(ctx context.Context) (string, string, [][]domain.ActionButton) {
	if rt.deps.Downloader == nil {
		return "⬇️ 正在下载", "未配置下载器管理器。", nil
	}
	names, items, totalDown, totalUp := rt.collectDownloadingItems(ctx)
	if len(names) == 0 {
		return "⬇️ 正在下载", "当前未配置任何已启用的下载器。", nil
	}
	header := fmt.Sprintf("全局速率：↓ %s/s · ↑ %s/s（下载器 %d 台）", formatBytesHuman(totalDown), formatBytesHuman(totalUp), len(names))
	if len(items) == 0 {
		return "⬇️ 正在下载（0）", header + "\n\n当前没有进行中的下载任务。", [][]domain.ActionButton{
			{
				{Text: "🔄 刷新", CallbackData: "tg_dl:refresh"},
				{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
			},
		}
	}
	limit := len(items)
	if limit > 8 {
		limit = 8
	}
	lines := []string{header, ""}
	var buttons [][]domain.ActionButton
	for i := 0; i < limit; i++ {
		entry := items[i]
		tor := entry.Item
		statusIcon := "⬇️"
		if tor.IsPaused {
			statusIcon = "⏸️"
		} else if tor.IsStalled {
			statusIcon = "⚠️"
		}
		lines = append(lines, fmt.Sprintf("%d. %s %s\n   [%s] %.1f%% · %s · ↓ %s/s",
			i+1,
			statusIcon,
			truncateRunes(tor.Name, 36),
			entry.DLName,
			tor.Progress,
			formatBytesHuman(tor.Size),
			formatBytesHuman(tor.DownloadSpeed),
		))
		hashKey := strings.ToLower(strings.TrimSpace(tor.Hash))
		if len(hashKey) > 12 {
			hashKey = hashKey[:12]
		}
		if hashKey != "" {
			if tor.IsPaused {
				buttons = append(buttons, []domain.ActionButton{
					{Text: fmt.Sprintf("▶️ 恢复 #%d %s", i+1, truncateRunes(tor.Name, 14)), CallbackData: fmt.Sprintf("tg_dl:resume:%d:%s", entry.DLIdx, hashKey)},
				})
			} else {
				buttons = append(buttons, []domain.ActionButton{
					{Text: fmt.Sprintf("⏸ 暂停 #%d %s", i+1, truncateRunes(tor.Name, 14)), CallbackData: fmt.Sprintf("tg_dl:pause:%d:%s", entry.DLIdx, hashKey)},
				})
			}
		}
	}
	if len(items) > limit {
		lines = append(lines, fmt.Sprintf("\n…其余 %d 条未展开，请前往 Web 下载页查看。", len(items)-limit))
	}
	buttons = append(buttons, []domain.ActionButton{
		{Text: "🔄 刷新进度", CallbackData: "tg_dl:refresh"},
		{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
	})
	return fmt.Sprintf("⬇️ 正在下载（%d）", len(items)), strings.Join(lines, "\n"), buttons
}

func (rt *tgBotRuntime) handleDownloadCallback(ctx context.Context, data string, _ *notify.TelegramUser) (*notify.CallbackResponse, error) {
	if data == "tg_dl:refresh" {
		t, b, btns := rt.buildDownloadingView(ctx)
		return &notify.CallbackResponse{ToastText: "已刷新下载任务", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	}
	parts := strings.Split(data, ":")
	if len(parts) < 4 || rt.deps.Downloader == nil {
		return &notify.CallbackResponse{ToastText: "无效的下载控制指令"}, nil
	}
	action := parts[1]
	dlIdx, err := strconv.Atoi(parts[2])
	hashPrefix := strings.ToLower(strings.TrimSpace(parts[3]))
	if err != nil || hashPrefix == "" {
		return &notify.CallbackResponse{ToastText: "无效的任务参数"}, nil
	}
	names := rt.deps.Downloader.ListNames()
	sort.Strings(names)
	if dlIdx < 0 || dlIdx >= len(names) {
		return &notify.CallbackResponse{ToastText: "下载器索引已过期，请刷新"}, nil
	}
	dlName := names[dlIdx]
	drv, err := rt.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		return &notify.CallbackResponse{ToastText: "下载器不可用"}, nil
	}
	torrents, err := rt.deps.Downloader.ListTorrents(ctx, dlName, downloader.ListFilter{})
	if err != nil {
		return &notify.CallbackResponse{ToastText: "读取任务失败: " + err.Error(), ShowAlert: true}, nil
	}
	fullHash := ""
	torName := ""
	for _, tor := range torrents {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tor.Hash)), hashPrefix) {
			fullHash = tor.Hash
			torName = tor.Name
			break
		}
	}
	if fullHash == "" {
		t, b, btns := rt.buildDownloadingView(ctx)
		return &notify.CallbackResponse{ToastText: "任务已不存在或已完成", UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	}
	switch action {
	case "pause":
		if err := drv.StopTorrents(ctx, []string{fullHash}); err != nil {
			return &notify.CallbackResponse{ToastText: "暂停失败: " + err.Error(), ShowAlert: true}, nil
		}
		t, b, btns := rt.buildDownloadingView(ctx)
		return &notify.CallbackResponse{ToastText: "已暂停：" + truncateRunes(torName, 14), UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	case "resume":
		if err := drv.StartTorrents(ctx, []string{fullHash}); err != nil {
			return &notify.CallbackResponse{ToastText: "恢复失败: " + err.Error(), ShowAlert: true}, nil
		}
		t, b, btns := rt.buildDownloadingView(ctx)
		return &notify.CallbackResponse{ToastText: "已恢复：" + truncateRunes(torName, 14), UpdateCard: true, UpdatedTitle: t, UpdatedText: b, Buttons: btns}, nil
	default:
		return &notify.CallbackResponse{ToastText: "未知下载动作"}, nil
	}
}

func (rt *tgBotRuntime) buildSitesView(ctx context.Context) (string, string, [][]domain.ActionButton) {
	if rt.deps.DB == nil {
		return "🌐 站点概览", "数据库未就绪。", nil
	}
	sites, err := rt.deps.DB.ListSites(ctx)
	if err != nil {
		return "🌐 站点概览", "读取站点列表失败：" + err.Error(), nil
	}
	active := make([]db.SiteRow, 0, len(sites))
	for _, st := range sites {
		if st.IsActive {
			active = append(active, st)
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Pri != active[j].Pri {
			return active[i].Pri < active[j].Pri
		}
		return active[i].ID < active[j].ID
	})
	lines := []string{
		fmt.Sprintf("站点总数：%d · 已启用：%d", len(sites), len(active)),
	}
	if len(active) > 0 {
		lines = append(lines, "")
		limit := len(active)
		if limit > 15 {
			limit = 15
		}
		for i := 0; i < limit; i++ {
			st := active[i]
			tag := "PT"
			if st.Public != 0 {
				tag = "公开"
			} else if strings.TrimSpace(st.RSS) != "" {
				tag = "RSS"
			}
			lines = append(lines, fmt.Sprintf("%d. %s [%s] (%s)", i+1, st.Name, tag, st.Domain))
		}
		if len(active) > limit {
			lines = append(lines, fmt.Sprintf("…其余 %d 个已启用站点已折叠", len(active)-limit))
		}
	}
	btns := [][]domain.ActionButton{
		{
			{Text: "🔄 刷新", CallbackData: "tg_nav:sites"},
			{Text: "📋 订阅列表", CallbackData: "tg_nav:sub"},
		},
	}
	return "🌐 站点状态概览", strings.Join(lines, "\n"), btns
}

func (rt *tgBotRuntime) triggerSchedulerJob(_ context.Context, jobID, label string) (string, string) {
	if rt.deps.Scheduler == nil {
		return "⚠️ 调度器未就绪", fmt.Sprintf("无法触发「%s」：系统定时调度器未初始化。", label)
	}
	if err := rt.deps.Scheduler.TriggerAsync(jobID); err != nil {
		return "⚠️ 触发失败", fmt.Sprintf("触发「%s」失败：%s", label, err.Error())
	}
	return "✅ 任务已触发", fmt.Sprintf("已在后台启动「%s」，执行进度与详情可在 Web 控制台或日志查看。", label)
}

func (rt *tgBotRuntime) triggerMediaServerSync(ctx context.Context) (string, string) {
	if rt.deps.TriggerMediaSync != nil {
		rt.deps.TriggerMediaSync()
		return "✅ 媒体库同步已触发", "已在后台触发全量媒体服务器快照同步。"
	}
	if rt.deps.MediaServer == nil || len(rt.deps.MediaServer.ListClients()) == 0 {
		return "⚠️ 未配置媒体服务器", "当前未配置任何已启用的媒体服务器。"
	}
	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, cli := range rt.deps.MediaServer.ListClients() {
			if cli != nil {
				_ = cli.RefreshRoot(rctx)
			}
		}
	}()
	return "✅ 媒体库同步已触发", fmt.Sprintf("已向 %d 台媒体服务器发起刷新请求。", len(rt.deps.MediaServer.ListClients()))
}

func (rt *tgBotRuntime) performClearCache() int {
	removed := 0
	if rt.deps.Cache != nil {
		removed += rt.deps.Cache.Stats().Size
		rt.deps.Cache.Clear()
	}
	if rt.deps.Metadata != nil {
		rt.deps.Metadata.ClearRecognizeCache()
	}
	if rt.deps.OnClearCache != nil {
		removed += rt.deps.OnClearCache()
	}
	return removed
}

func (rt *tgBotRuntime) handleSearchText(ctx context.Context, chatID, query string) error {
	if rt.deps.Metadata == nil {
		return rt.reply(ctx, chatID, "🔍 影视搜索", "元数据搜索引擎未就绪，请先检查 TMDB / 豆瓣配置。", nil)
	}
	source := ""
	if rt.deps.Config != nil {
		source = strings.TrimSpace(rt.deps.Config.GetString(ctx, "RECOGNIZE_SOURCE", ""))
	}
	items, err := rt.deps.Metadata.SearchBySource(ctx, source, query, domain.MediaTypeUnknown, 1)
	if (err != nil || len(items) == 0) && source != "" {
		// 主源失败或无结果时自动回退默认探测顺序
		items, err = rt.deps.Metadata.SearchBySource(ctx, "", query, domain.MediaTypeUnknown, 1)
	}
	if err != nil {
		return rt.reply(ctx, chatID, "🔍 影视搜索失败", fmt.Sprintf("搜索「%s」失败：%s", query, err.Error()), nil)
	}
	if len(items) == 0 {
		return rt.reply(ctx, chatID, "🔍 未找到匹配影视", fmt.Sprintf("未搜索到与「%s」相关的电影或剧集，请尝试更精确的片名或年份。", query), nil)
	}
	limit := len(items)
	if limit > 5 {
		limit = 5
	}
	lines := []string{fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮一键添加订阅：", query, limit), ""}
	var buttons [][]domain.ActionButton
	for i := 0; i < limit; i++ {
		m := items[i]
		typeTag := "电影"
		typeCode := "m"
		season := 0
		if m.Type == domain.MediaTypeTV {
			typeTag = "剧集"
			typeCode = "t"
			season = 1
		}
		yearPart := ""
		if strings.TrimSpace(m.Year) != "" {
			yearPart = " (" + strings.TrimSpace(m.Year) + ")"
		}
		votePart := ""
		if m.VoteAverage > 0 {
			votePart = fmt.Sprintf(" · ⭐ %.1f", m.VoteAverage)
		}
		idPart := ""
		if m.TMDBID > 0 {
			idPart = fmt.Sprintf(" · TMDB#%d", m.TMDBID)
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s\n   %s%s%s", i+1, m.Title, yearPart, typeTag, votePart, idPart))
		if m.TMDBID > 0 {
			btnLabel := fmt.Sprintf("➕ 订阅 #%d %s", i+1, truncateRunes(m.Title, 16))
			buttons = append(buttons, []domain.ActionButton{
				{
					Text:         btnLabel,
					CallbackData: fmt.Sprintf("tg_add:%s:%d:%d", typeCode, m.TMDBID, season),
				},
			})
		}
	}
	return rt.reply(ctx, chatID, "🔍 影视搜索结果", strings.Join(lines, "\n"), buttons)
}

func (rt *tgBotRuntime) handleQuickSubscribeCallback(ctx context.Context, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	parts := strings.Split(data, ":")
	if len(parts) < 4 {
		return &notify.CallbackResponse{ToastText: "无效的订阅参数"}, nil
	}
	if rt.deps.SubscribeChain == nil {
		return &notify.CallbackResponse{ToastText: "订阅引擎未就绪", ShowAlert: true}, nil
	}
	mtype := domain.MediaTypeMovie
	if parts[1] == "t" {
		mtype = domain.MediaTypeTV
	}
	tmdbID, err := strconv.Atoi(parts[2])
	season, _ := strconv.Atoi(parts[3])
	if err != nil || tmdbID <= 0 {
		return &notify.CallbackResponse{ToastText: "无效的 TMDB ID"}, nil
	}
	if mtype == domain.MediaTypeTV && season <= 0 {
		season = 1
	}

	title := fmt.Sprintf("TMDB#%d", tmdbID)
	year := ""
	poster := ""
	backdrop := ""
	overview := ""
	vote := 0.0
	imdbID := ""
	if rt.deps.Metadata != nil {
		if scraped, derr := rt.deps.Metadata.Scrape(ctx, metadata.ScrapeQuery{
			TMDBID:    tmdbID,
			MediaType: mtype,
		}); derr == nil && scraped != nil && scraped.Media != nil {
			detail := scraped.Media
			if strings.TrimSpace(detail.Title) != "" {
				title = detail.Title
			}
			year = detail.Year
			poster = detail.PosterPath
			backdrop = detail.BackdropPath
			overview = detail.Overview
			vote = detail.VoteAverage
			imdbID = detail.IMDBID
		}
	}
	username := strings.TrimSpace(rt.deps.Superuser)
	if username == "" {
		username = "admin"
	}
	if from != nil && strings.TrimSpace(from.Username) != "" {
		username = strings.TrimSpace(from.Username)
	}
	rec := &chain.SubscribeRecord{
		Name:        title,
		Year:        year,
		Type:        mtype,
		TMDBID:      tmdbID,
		IMDBID:      imdbID,
		Season:      season,
		Poster:      poster,
		Backdrop:    backdrop,
		Description: overview,
		Vote:        vote,
		State:       "N",
		Username:    username,
	}
	isAdmin := rt.isAdmin(from)
	subID, err := rt.deps.SubscribeChain.AddSubscribe(ctx, rec, isAdmin, true)
	if err != nil {
		return &notify.CallbackResponse{ToastText: "添加订阅失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
	}
	seasonDesc := ""
	if mtype == domain.MediaTypeTV && season > 0 {
		seasonDesc = fmt.Sprintf(" S%02d", season)
	}
	return &notify.CallbackResponse{
		ToastText:    fmt.Sprintf("已添加订阅：%s%s (#%d)", truncateRunes(title, 16), seasonDesc, subID),
		UpdateCard:   true,
		UpdatedTitle: "✅ 订阅添加成功",
		UpdatedText:  fmt.Sprintf("片名：%s%s\n类型：%s · TMDB #%d\n订阅编号：#%d\n\n已加入订阅队列并触发首次搜索。", html.UnescapeString(title), seasonDesc, mtype, tmdbID, subID),
		Buttons: [][]domain.ActionButton{
			{
				{Text: "📋 查看订阅列表", CallbackData: "tg_nav:sub"},
			},
		},
	}, nil
}

func (rt *tgBotRuntime) handleTransferRetryCallback(ctx context.Context, cb *notify.TelegramCallbackQuery, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	if !rt.isAdmin(from) {
		return &notify.CallbackResponse{ToastText: "仅管理员可执行整理重试", ShowAlert: true}, nil
	}
	spec := strings.TrimSpace(strings.TrimPrefix(data, "tg_retry:"))
	nowStr := time.Now().Format("15:04:05")

	if spec == "" || spec == "job" || spec == "all" {
		if rt.deps.Scheduler == nil {
			return &notify.CallbackResponse{ToastText: "调度器未就绪，无法触发重新整理", ShowAlert: true}, nil
		}
		if err := rt.deps.Scheduler.TriggerAsync(scheduler.JobTransfer); err != nil {
			return &notify.CallbackResponse{ToastText: "触发失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已触发后台重新整理任务",
			UpdateCard:   true,
			UpdatedTitle: "🔄 已触发重新整理",
			UpdatedText:  fmt.Sprintf("已于 %s 触发后台下载文件整理任务，请留意最新入库通知。", nowStr),
			Buttons: [][]domain.ActionButton{
				{{Text: "🔄 再次触发整理", CallbackData: "tg_retry:job"}},
			},
		}, nil
	}

	if rt.deps.RetryTransferHistory == nil {
		return &notify.CallbackResponse{ToastText: "整理重试服务未就绪", ShowAlert: true}, nil
	}
	rawIDs := strings.Split(spec, ",")
	ids := make([]int64, 0, len(rawIDs))
	for _, tok := range rawIDs {
		if id, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return &notify.CallbackResponse{ToastText: "无效的整理历史编号"}, nil
	}

	var (
		queued    int
		skipped   int
		failed    int
		details   []string
		retryBtns [][]domain.ActionButton
	)
	for _, id := range ids {
		msg, err := rt.deps.RetryTransferHistory(ctx, id)
		if err != nil {
			failed++
			details = append(details, fmt.Sprintf("• #%d 失败：%s", id, err.Error()))
			continue
		}
		if strings.Contains(msg, "无需重试") {
			skipped++
			details = append(details, "• "+msg)
			continue
		}
		queued++
		details = append(details, "• "+msg)
	}
	if failed > 0 || queued > 0 {
		btnLabel := "🔄 再次重试"
		if len(ids) > 1 {
			btnLabel = fmt.Sprintf("🔄 再次重试 (%d)", len(ids))
		}
		retryBtns = [][]domain.ActionButton{
			{{Text: btnLabel, CallbackData: data}},
		}
	}

	toastMsg := fmt.Sprintf("已提交重试 %d 条", queued)
	if queued == 0 && skipped > 0 && failed == 0 {
		toastMsg = "对应记录已整理成功，无需重试"
	} else if failed > 0 {
		toastMsg = fmt.Sprintf("重试完成：成功入队 %d 条，失败 %d 条", queued, failed)
	}

	origText := ""
	if cb != nil && cb.Message != nil {
		origText = strings.TrimSpace(cb.Message.Text)
	}
	var cardLines []string
	if origText != "" {
		// 保留原失败卡片摘要（剔除之前附加的重试状态段避免重复堆叠）
		if idx := strings.Index(origText, "\n\n─── 重试状态"); idx >= 0 {
			origText = strings.TrimSpace(origText[:idx])
		}
		cardLines = append(cardLines, origText, "")
	}
	cardLines = append(cardLines, fmt.Sprintf("─── 重试状态 (%s) ───", nowStr))
	cardLines = append(cardLines, details...)

	title := "🔄 已发起整理重试"
	if queued == 0 && failed > 0 {
		title = "⚠️ 整理重试失败"
	} else if queued == 0 && skipped > 0 {
		title = "✅ 整理已完成"
	}
	return &notify.CallbackResponse{
		ToastText:    toastMsg,
		ShowAlert:    failed > 0 && queued == 0,
		UpdateCard:   true,
		UpdatedTitle: title,
		UpdatedText:  strings.Join(cardLines, "\n"),
		Buttons:      retryBtns,
	}, nil
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	if max <= 1 {
		return string(rs[:max])
	}
	return string(rs[:max-1]) + "…"
}

func formatBytesHuman(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	return fmt.Sprintf("%.1f %s", float64(b)/float64(div), units[exp])
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
