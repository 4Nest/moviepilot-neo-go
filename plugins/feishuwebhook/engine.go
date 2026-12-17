package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const kvKeyHistory = "delivery_history"

// DeliveryRecord 记录单次推送历史（持久化于插件 KV）。
type DeliveryRecord struct {
	ID         string `json:"id"`
	Time       string `json:"time"`
	BotID      string `json:"bot_id"`
	BotName    string `json:"bot_name"`
	EventType  string `json:"event_type"`
	MType      string `json:"mtype,omitempty"`
	MsgFormat  string `json:"msg_format"`
	Title      string `json:"title"`
	Text       string `json:"text,omitempty"`
	Kind       string `json:"kind"` // event | test | workflow | mcp | approval
	Success    bool   `json:"success"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Code       int    `json:"code,omitempty"`
	ErrMsg     string `json:"err_msg,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
}

// SimulationBotMatch 描述规则推演中单个机器人的评估结论。
type SimulationBotMatch struct {
	BotID     string `json:"bot_id"`
	BotName   string `json:"bot_name"`
	Matched   bool   `json:"matched"`
	Reason    string `json:"reason"`
	MsgFormat string `json:"msg_format"`
	Template  string `json:"template"`
}

// SimulationResponse 描述规则推演的完整结果。
type SimulationResponse struct {
	EventType    string               `json:"event_type"`
	MType        string               `json:"mtype,omitempty"`
	InTimeRange  bool                 `json:"in_time_range"`
	MatchedCount int                  `json:"matched_count"`
	Results      []SimulationBotMatch `json:"results"`
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return ""
		}
		if math.Trunc(t) == t && t >= math.MinInt64 && t <= math.MaxInt64 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		f := float64(t)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return ""
		}
		if math.Trunc(f) == f {
			return strconv.FormatInt(int64(f), 10)
		}
		return strconv.FormatFloat(f, 'f', -1, 32)
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

func anyToInt64(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int32:
		return int64(t), true
	case int64:
		return t, true
	case uint:
		return int64(t), true
	case uint64:
		return int64(t), true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return int64(t), true
	case float32:
		return int64(t), true
	case json.Number:
		if iv, err := t.Int64(); err == nil {
			return iv, true
		}
		if fv, err := t.Float64(); err == nil {
			return int64(fv), true
		}
		return 0, false
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		iv, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false
		}
		return iv, true
	default:
		return 0, false
	}
}

func anyToBool(v any, def bool) bool {
	if v == nil {
		return def
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		default:
			return def
		}
	case float64:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	default:
		return def
	}
}

func formatByteSize(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	const (
		kb = 1024.0
		mb = kb * 1024.0
		gb = mb * 1024.0
		tb = gb * 1024.0
	)
	b := float64(bytes)
	switch {
	case b >= tb:
		return fmt.Sprintf("%.2f TB", b/tb)
	case b >= gb:
		return fmt.Sprintf("%.2f GB", b/gb)
	case b >= mb:
		return fmt.Sprintf("%.2f MB", b/mb)
	case b >= kb:
		return fmt.Sprintf("%.1f KB", b/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatSeasonEpisode(season int64, hasSeason bool, episode int64, hasEpisode bool) string {
	switch {
	case hasSeason && season > 0 && hasEpisode && episode > 0:
		return fmt.Sprintf("S%02dE%02d", season, episode)
	case hasSeason && season > 0:
		return fmt.Sprintf("第 %d 季", season)
	case hasEpisode && episode > 0:
		return fmt.Sprintf("第 %d 集", episode)
	default:
		return ""
	}
}

func inferMType(evType, rawMType, title string) string {
	m := strings.TrimSpace(rawMType)
	if m != "" {
		return m
	}
	switch evType {
	case "transfer.complete":
		return "整理入库"
	case "download.added":
		return "资源下载"
	case "subscribe.matched":
		return "订阅"
	}
	t := strings.ToLower(title)
	switch {
	case strings.Contains(t, "求片") || strings.Contains(t, "审批"):
		return "求片审批"
	case strings.Contains(t, "入库") || strings.Contains(t, "整理"):
		return "整理入库"
	case strings.Contains(t, "下载"):
		return "资源下载"
	case strings.Contains(t, "订阅"):
		return "订阅"
	case strings.Contains(t, "115") || strings.Contains(t, "风控"):
		return "115风控"
	case strings.Contains(t, "站点") || strings.Contains(t, "签到"):
		return "站点"
	case strings.Contains(t, "emby") || strings.Contains(t, "jellyfin") || strings.Contains(t, "媒体服"):
		return "媒体服务器"
	default:
		return "系统"
	}
}

// BuildMessageFromEvent 将 MoviePilot 宿主事件转换为统一的飞书消息结构。
func BuildMessageFromEvent(evType string, payload map[string]any, now time.Time) FeishuMessage {
	msg := FeishuMessage{
		EventType: evType,
		Timestamp: now,
	}
	if len(payload) == 0 {
		return msg
	}

	switch evType {
	case "notice.message":
		msg.Channel = strings.TrimSpace(anyToString(payload["channel"]))
		msg.Title = strings.TrimSpace(anyToString(payload["title"]))
		msg.MType = inferMType(evType, anyToString(payload["mtype"]), msg.Title)
		msg.Text = strings.TrimSpace(anyToString(payload["text"]))
		msg.Image = strings.TrimSpace(anyToString(payload["image"]))
		msg.Link = strings.TrimSpace(anyToString(payload["link"]))
		msg.Username = strings.TrimSpace(anyToString(payload["username"]))
		if msg.Username == "" {
			msg.Username = strings.TrimSpace(anyToString(payload["userid"]))
		}

	case "transfer.complete":
		// 对齐 pluginsdk.TransferCompleteEventData 标准字段
		title := strings.TrimSpace(anyToString(payload["title"]))
		year := strings.TrimSpace(anyToString(payload["year"]))
		mediaType := normalizeMediaTypeLabel(anyToString(payload["media_type"]))
		destPath := strings.TrimSpace(anyToString(payload["dest_path"]))
		if destPath == "" {
			destPath = strings.TrimSpace(anyToString(payload["cloud_path"]))
		}
		if destPath == "" {
			destPath = strings.TrimSpace(anyToString(payload["strm_path"]))
		}
		storage := strings.TrimSpace(anyToString(payload["dest_storage"]))
		season, hasSeason := anyToInt64(payload["season"])
		episode, hasEpisode := anyToInt64(payload["episode"])
		success := anyToBool(payload["success"], true)

		msg.MType = "整理入库"
		displayTitle := title
		if year != "" && !strings.Contains(displayTitle, year) {
			displayTitle = fmt.Sprintf("%s (%s)", displayTitle, year)
		}
		if displayTitle == "" {
			displayTitle = "媒体文件"
		}
		if success {
			msg.Title = fmt.Sprintf("入库完成：%s", displayTitle)
		} else {
			msg.Title = fmt.Sprintf("入库失败：%s", displayTitle)
		}

		var lines []string
		if !success {
			lines = append(lines, "**状态**：整理失败，请前往 MoviePilot 历史记录排查")
		}
		if mediaType != "" {
			lines = append(lines, fmt.Sprintf("**类型**：%s", mediaType))
		}
		if se := formatSeasonEpisode(season, hasSeason, episode, hasEpisode); se != "" {
			lines = append(lines, fmt.Sprintf("**季集**：%s", se))
		}
		if destPath != "" {
			lines = append(lines, fmt.Sprintf("**入库路径**：`%s`", destPath))
		}
		if storage != "" {
			lines = append(lines, fmt.Sprintf("**目标存储**：%s", storage))
		}
		msg.Text = strings.Join(lines, "\n")

	case "download.added":
		// 对齐 pluginsdk.DownloadAddedEventData 标准字段
		title := strings.TrimSpace(anyToString(payload["title"]))
		downloader := strings.TrimSpace(anyToString(payload["downloader"]))
		savePath := strings.TrimSpace(anyToString(payload["save_path"]))
		var sizeDisplay string
		if szBytes, ok := anyToInt64(payload["size"]); ok && szBytes > 0 {
			sizeDisplay = formatByteSize(szBytes)
		} else if rawSize, ok := payload["size"].(string); ok {
			sizeDisplay = strings.TrimSpace(rawSize)
		}

		msg.MType = "资源下载"
		if title == "" {
			title = "新下载任务"
		}
		msg.Title = fmt.Sprintf("开始下载：%s", title)

		var lines []string
		if sizeDisplay != "" {
			lines = append(lines, fmt.Sprintf("**体积**：%s", sizeDisplay))
		}
		if downloader != "" {
			lines = append(lines, fmt.Sprintf("**下载器**：%s", downloader))
		}
		if savePath != "" {
			lines = append(lines, fmt.Sprintf("**保存路径**：`%s`", savePath))
		}
		msg.Text = strings.Join(lines, "\n")

	case "subscribe.matched":
		// 对齐 pluginsdk.SubscribeMatchedEventData 标准字段
		title := strings.TrimSpace(anyToString(payload["title"]))
		year := strings.TrimSpace(anyToString(payload["year"]))
		mediaType := normalizeMediaTypeLabel(anyToString(payload["media_type"]))
		season, hasSeason := anyToInt64(payload["season"])
		site := strings.TrimSpace(anyToString(payload["site"]))
		torrentTitle := strings.TrimSpace(anyToString(payload["torrent_title"]))

		msg.MType = "订阅"
		displayTitle := title
		if year != "" && !strings.Contains(displayTitle, year) {
			displayTitle = fmt.Sprintf("%s (%s)", displayTitle, year)
		}
		if displayTitle == "" {
			displayTitle = "订阅任务"
		}
		msg.Title = fmt.Sprintf("订阅命中：%s", displayTitle)

		var lines []string
		if mediaType != "" {
			lines = append(lines, fmt.Sprintf("**类型**：%s", mediaType))
		}
		if hasSeason && season > 0 {
			lines = append(lines, fmt.Sprintf("**季数**：第 %d 季", season))
		}
		if site != "" {
			lines = append(lines, fmt.Sprintf("**站点**：%s", site))
		}
		if torrentTitle != "" {
			lines = append(lines, fmt.Sprintf("**命中资源**：%s", torrentTitle))
		}
		msg.Text = strings.Join(lines, "\n")

	default:
		msg.Title = strings.TrimSpace(anyToString(payload["title"]))
		msg.Text = strings.TrimSpace(anyToString(payload["text"]))
		msg.MType = inferMType(evType, anyToString(payload["mtype"]), msg.Title)
		if msg.Title == "" {
			msg.Title = fmt.Sprintf("事件通知 (%s)", evType)
		}
	}
	return msg
}

func evaluateBotMatch(cb compiledBot, msg FeishuMessage) (bool, string) {
	if !cb.Bot.Enabled {
		return false, "机器人已停用"
	}
	evType := strings.ToLower(strings.TrimSpace(msg.EventType))
	if evType != "workflow" && evType != "mcp" && evType != "test" && evType != "approval" {
		if !cb.AllowAllEv && !cb.EventSet[evType] {
			return false, fmt.Sprintf("未订阅事件 %s", evType)
		}
		mtype := inferMType(evType, msg.MType, msg.Title)
		if !cb.AllowAllSwitch && mtype != "" && !cb.SwitchSet[mtype] {
			return false, fmt.Sprintf("场景开关未勾选「%s」", mtype)
		}
	} else if evType == "approval" {
		if !cb.AllowAllSwitch && !cb.SwitchSet["求片审批"] {
			return false, "场景开关未勾选「求片审批」"
		}
	}

	haystack := strings.TrimSpace(msg.Title + "\n" + msg.Text + "\n" + msg.MType + "\n" + msg.Username)
	if cb.IncludeRe != nil && !cb.IncludeRe.MatchString(haystack) {
		return false, fmt.Sprintf("未命中包含正则 (%s)", cb.Bot.IncludeRegex)
	}
	if cb.ExcludeRe != nil && cb.ExcludeRe.MatchString(haystack) {
		return false, fmt.Sprintf("命中排除正则 (%s)", cb.Bot.ExcludeRegex)
	}
	return true, "命中规则"
}

func dedupFingerprint(botID string, msg FeishuMessage) string {
	h := sha256.New()
	_, _ = h.Write([]byte(botID))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(strings.TrimSpace(msg.Title)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(strings.TrimSpace(msg.Text)))
	return hex.EncodeToString(h.Sum(nil))
}

func (p *FeishuWebhookPlugin) shouldSkipDedup(botID string, msg FeishuMessage, windowSec int) bool {
	if windowSec <= 0 {
		return false
	}
	fp := dedupFingerprint(botID, msg)
	now := p.now()
	cutoff := now.Add(-time.Duration(windowSec) * time.Second)

	p.dedupMu.Lock()
	defer p.dedupMu.Unlock()
	if p.dedup == nil {
		p.dedup = make(map[string]time.Time)
	}
	if len(p.dedup) > 512 {
		for k, ts := range p.dedup {
			if ts.Before(cutoff) {
				delete(p.dedup, k)
			}
		}
	}
	if prev, ok := p.dedup[fp]; ok && prev.After(cutoff) {
		return true
	}
	p.dedup[fp] = now
	return false
}

// DispatchMessage 按场景开关、发送时段与正则规则向匹配的飞书 Webhook 机器人投递消息。
func (p *FeishuWebhookPlugin) DispatchMessage(ctx context.Context, msg FeishuMessage, targetBotID, kind string) (sent int, failed int, records []DeliveryRecord) {
	cfg, compiled := p.snapshotConfig()
	if !cfg.Enabled && kind == "event" {
		return 0, 0, nil
	}
	if kind == "event" && !inAllowedTimeRange(cfg.TimeRange, p.now()) {
		return 0, 0, nil
	}

	targetBotID = strings.TrimSpace(targetBotID)
	for _, cb := range compiled {
		if targetBotID != "" {
			if cb.Bot.ID != targetBotID || !cb.Bot.Enabled {
				continue
			}
		} else {
			matched, _ := evaluateBotMatch(cb, msg)
			if !matched {
				continue
			}
		}

		if kind == "event" && p.shouldSkipDedup(cb.Bot.ID, msg, cfg.DedupWindowSec) {
			continue
		}

		res := p.feishu.Send(ctx, cb.Bot, msg, cfg.WebBaseURL, cfg.TimeoutSec, cfg.MaxRetries)
		rec := DeliveryRecord{
			ID:         fmt.Sprintf("fsh-%d-%d", p.now().UnixMilli(), p.histSeq.Add(1)),
			Time:       p.now().Format("2006-01-02 15:04:05"),
			BotID:      cb.Bot.ID,
			BotName:    cb.Bot.Name,
			EventType:  msg.EventType,
			MType:      msg.MType,
			MsgFormat:  cb.Bot.MsgFormat,
			Title:      msg.Title,
			Text:       truncateText(msg.Text, 300),
			Kind:       kind,
			Success:    res.Success,
			HTTPStatus: res.HTTPStatus,
			Code:       res.Code,
			LatencyMs:  res.LatencyMs,
		}
		if !res.Success {
			rec.ErrMsg = res.Msg
			failed++
		} else {
			sent++
		}
		records = append(records, rec)
		p.appendHistory(ctx, rec)
	}
	return sent, failed, records
}

// Simulate 对给定消息做只读 Dry-Run 规则推演（含时段与场景开关检查）。
func (p *FeishuWebhookPlugin) Simulate(msg FeishuMessage) SimulationResponse {
	cfg, compiled := p.snapshotConfig()
	inWindow := inAllowedTimeRange(cfg.TimeRange, p.now())
	mtype := inferMType(msg.EventType, msg.MType, msg.Title)
	msg.MType = mtype

	resp := SimulationResponse{
		EventType:   msg.EventType,
		MType:       mtype,
		InTimeRange: inWindow,
		Results:     make([]SimulationBotMatch, 0, len(compiled)),
	}
	for _, cb := range compiled {
		matched, reason := evaluateBotMatch(cb, msg)
		if matched && !inWindow {
			matched = false
			reason = fmt.Sprintf("当前处于免打扰时段外（允许：%s）", cfg.TimeRange)
		}
		if matched {
			resp.MatchedCount++
		}
		resp.Results = append(resp.Results, SimulationBotMatch{
			BotID:     cb.Bot.ID,
			BotName:   cb.Bot.Name,
			Matched:   matched,
			Reason:    reason,
			MsgFormat: cb.Bot.MsgFormat,
			Template:  pickCardTemplate(cb.Bot, msg),
		})
	}
	return resp
}

func truncateText(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return b
}
