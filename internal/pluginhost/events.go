package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// EventQueueCapacity 是每个插件的异步事件有界队列容量（超出直接丢弃，不阻塞 L1 EventBus）。
	EventQueueCapacity = 64
	// EventDeliveryTimeout 是单次向插件 /_internal/event 投递事件的硬超时上限。
	EventDeliveryTimeout = 2 * time.Second

	maxNoticeTitleRunes   = 512
	maxNoticeTextRunes    = 8192
	maxNoticeURLRunes     = 2048
	maxNoticeMetaRunes    = 256
	maxPrimaryKeyRunes    = 128
	maxDownloadTitleRunes = 512
	maxDownloadMetaRunes  = 256

	maxEmitEventSuffixLen = 64
	maxEmitPayloadKeys    = 64
	maxEmitPayloadDepth   = 4
	maxEmitStringRunes    = 2048

	maxDefaultEventPayloadDepth = 8
)

// isHostReservedEvent 标记宿主保留的内部安全/通知/业务事件（严禁无特权插件通过 events/emit 伪造）。
func isHostReservedEvent(evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	if lower == "" {
		return true
	}
	switch lower {
	case strings.ToLower(string(domain.EventNoticeMessage)),
		strings.ToLower(string(domain.EventAuthIntercept)),
		strings.ToLower(string(domain.EventSubscribeIntercept)),
		strings.ToLower(string(domain.EventMessageAction)),
		strings.ToLower(string(domain.EventPluginAction)),
		strings.ToLower(string(domain.EventPluginReloaded)),
		strings.ToLower(string(domain.EventConfigUpdated)),
		strings.ToLower(string(domain.EventSystemError)),
		strings.ToLower(string(domain.EventTransferComplete)),
		strings.ToLower(string(domain.EventTransferFailed)),
		strings.ToLower(string(domain.EventMediaScraped)),
		strings.ToLower(string(domain.EventDownloadAdded)),
		strings.ToLower(string(domain.EventDownloadFailed)),
		strings.ToLower(string(domain.EventDownloadFileDeleted)),
		strings.ToLower(string(domain.EventSubscribeAdded)),
		strings.ToLower(string(domain.EventSubscribeMatched)),
		strings.ToLower(string(domain.EventSubscribeModified)),
		strings.ToLower(string(domain.EventSubscribeComplete)),
		strings.ToLower(string(domain.EventSubscribeDeleted)),
		strings.ToLower(string(domain.EventWebhookReceived)):
		return true
	}
	for _, prefix := range []string{"mediaserver.", "cloud.", "strm.", "site."} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// validatePluginEmitEvent 严格校验插件可发布的事件白名单与命名空间隔离：
// 1. 允许插件发布自身命名空间下的自定义事件 plugin.<pluginID>.<event>（禁止跨插件冒充或路径段污染）；
// 2. 仅对同时具备 subscribe:write 权限的插件放行受控非通知事件 subscribe.deleted（用于释放删除订阅的下载租约）；
// 3. 禁止发布所有宿主核心业务/通知事件及任意未命名空间隔离的自定义事件名。
func (m *Manager) validatePluginEmitEvent(mp *managedPlugin, evType string) (string, error) {
	trimmed := strings.TrimSpace(evType)
	if trimmed == "" {
		return "", errors.New("事件类型不能为空")
	}
	lower := strings.ToLower(trimmed)

	// 受控白名单：仅允许已获授 subscribe:write 的插件发布 subscribe.deleted（无通知扇出，仅用于清理订阅租约）
	if lower == strings.ToLower(string(domain.EventSubscribeDeleted)) {
		if m.pluginHasEffectivePermission(mp, pluginsdk.PermSubscribeWrite) {
			return string(domain.EventSubscribeDeleted), nil
		}
		return "", fmt.Errorf("发布事件 %q 需要同时获得 %s 权限", trimmed, pluginsdk.PermSubscribeWrite)
	}

	// 命名空间隔离：仅允许 plugin.<pluginID>.<suffix>
	pid := strings.TrimSpace(mp.getManifest().ID)
	expectedPrefix := "plugin." + strings.ToLower(pid) + "."
	if pid == "" || !strings.HasPrefix(lower, expectedPrefix) {
		return "", fmt.Errorf("禁止通过 events/emit 发布非本插件命名空间事件 %q（仅允许 %s<event>）", trimmed, expectedPrefix)
	}
	suffix := lower[len(expectedPrefix):]
	if !isValidPluginEventSuffix(suffix) {
		return "", fmt.Errorf("插件自定义事件名 %q 格式非法", trimmed)
	}
	return expectedPrefix + suffix, nil
}

func (m *Manager) pluginHasEffectivePermission(mp *managedPlugin, perm string) bool {
	if mp == nil || strings.TrimSpace(perm) == "" {
		return false
	}
	mp.mu.RLock()
	manifest := mp.manifest
	grants := mp.grants
	mp.mu.RUnlock()
	return manifest.HasPermission(perm) && isPermissionInRecord(grants, perm)
}

func isValidPluginEventSuffix(suffix string) bool {
	if suffix == "" || len(suffix) > maxEmitEventSuffixLen {
		return false
	}
	if strings.HasPrefix(suffix, ".") || strings.HasSuffix(suffix, ".") || strings.Contains(suffix, "..") {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// sanitizePluginEmitPayload 对插件通过 /host/v1/events/emit 提交的载荷进行字段裁剪、脱敏与来源标记。
func sanitizePluginEmitPayload(evType, pluginID string, in map[string]any) map[string]any {
	if strings.EqualFold(evType, string(domain.EventSubscribeDeleted)) {
		out := map[string]any{
			"_source":    "plugin",
			"_plugin_id": pluginID,
		}
		if in != nil {
			if sid := anyToInt64(firstAny(in["subscribe_id"], in["id"])); sid > 0 {
				out["subscribe_id"] = sid
			}
			if uname := truncateRunes(strings.TrimSpace(anyToString(in["username"])), maxNoticeMetaRunes); uname != "" {
				out["username"] = uname
			}
			if src := truncateRunes(strings.TrimSpace(anyToString(in["source"])), maxNoticeMetaRunes); src != "" {
				out["source"] = src
			}
		}
		return out
	}

	cleaned := sanitizeEmitMap(in, 0)
	cleaned["_source"] = "plugin"
	cleaned["_plugin_id"] = pluginID
	return cleaned
}

func sanitizeEmitMap(in map[string]any, depth int) map[string]any {
	out := make(map[string]any)
	if in == nil || depth >= maxEmitPayloadDepth {
		return out
	}
	count := 0
	for k, v := range in {
		if count >= maxEmitPayloadKeys {
			break
		}
		key := strings.TrimSpace(k)
		if key == "" || strings.HasPrefix(key, "_") {
			continue
		}
		if isSensitiveEventPayloadKey(key) {
			continue
		}
		out[key] = sanitizeEmitValue(v, depth+1)
		count++
	}
	return out
}

func sanitizeEmitValue(v any, depth int) any {
	switch x := v.(type) {
	case nil, bool, int, int64, float64, json.Number:
		return x
	case string:
		return truncateRunes(x, maxEmitStringRunes)
	case map[string]any:
		return sanitizeEmitMap(x, depth)
	case []any:
		if depth >= maxEmitPayloadDepth {
			return []any{}
		}
		limit := len(x)
		if limit > maxEmitPayloadKeys {
			limit = maxEmitPayloadKeys
		}
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			arr = append(arr, sanitizeEmitValue(x[i], depth+1))
		}
		return arr
	default:
		return truncateRunes(fmt.Sprintf("%v", v), maxEmitStringRunes)
	}
}

func requiredPermissionForEvent(evType string) string {
	if evType == pluginsdk.EventNoticeMessage {
		return pluginsdk.PermNotifyRead
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for idx := range s {
		if n == maxRunes {
			return s[:idx]
		}
		n++
	}
	return s
}

// BindEventBus 订阅 L1 EventBus 并按 manifest.events 白名单将标准事件扇出到各运行中插件。
// 投递语义为「至多一次（at-most-once）」：每插件有界队列 64、单次 2s 超时，队列满或重启期间事件不阻塞主流程。
func (m *Manager) BindEventBus(bus domain.EventBus) func() {
	if bus == nil {
		return func() {}
	}
	unsub := bus.SubscribeAll(func(_ context.Context, ev domain.Event) {
		pluginEv, ok := m.convertDomainEvent(ev)
		if !ok {
			return
		}
		m.EnqueueEvent(pluginEv)
	})
	return unsub
}

// convertDomainEvent 将宿主 L1 domain.Event 转换为脱敏、稳定的 pluginsdk.PluginEvent DTO，不直接暴露内部结构体。
func (m *Manager) convertDomainEvent(ev domain.Event) (pluginsdk.PluginEvent, bool) {
	evType := strings.TrimSpace(string(ev.Type))
	// 仅转换 Plugin API v1 白名单事件（由 pluginsdk.IsKnownPluginEvent 统一维护）
	if !pluginsdk.IsKnownPluginEvent(evType) {
		return pluginsdk.PluginEvent{}, false
	}

	payloadMap := toPayloadMap(ev.Payload)
	cleanPayload, primaryKey := sanitizeEventPayload(evType, payloadMap)
	if evType == pluginsdk.EventNoticeMessage {
		if strings.TrimSpace(anyToString(cleanPayload["title"])) == "" && strings.TrimSpace(anyToString(cleanPayload["text"])) == "" {
			return pluginsdk.PluginEvent{}, false
		}
	}

	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return pluginsdk.PluginEvent{
		Seq:        m.eventSeq.Add(1),
		ID:         ev.ID,
		Type:       evType,
		PrimaryKey: truncateRunes(primaryKey, maxPrimaryKeyRunes),
		Source:     ev.Source,
		TraceID:    ev.TraceID,
		Timestamp:  ts,
		Payload:    cleanPayload,
	}, true
}

// EnqueueEvent 将事件非阻塞扇出至所有订阅该事件且正在运行的插件有界队列（容量 64，满则丢弃）。
func (m *Manager) EnqueueEvent(ev pluginsdk.PluginEvent) {
	if ev.Type == "" {
		return
	}
	if ev.Seq == 0 {
		ev.Seq = m.eventSeq.Add(1)
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	targets := m.runningEventPlugins(ev.Type)
	for _, mp := range targets {
		mp.mu.RLock()
		ch := mp.eventCh
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if ch == nil {
			continue
		}
		select {
		case ch <- ev:
		default:
			m.logHost("WARN", "plugin:"+pid, "插件异步事件队列已满，按至多一次语义丢弃事件", map[string]any{
				"event_type":  ev.Type,
				"seq":         ev.Seq,
				"primary_key": ev.PrimaryKey,
			})
		}
	}
}

// enqueueEventToPlugin 将事件非阻塞定向投递至单一目标运行中插件的有界队列（用于 plugin.action 精准路由，绝不广播给无关插件）。
func (m *Manager) enqueueEventToPlugin(pluginID string, ev pluginsdk.PluginEvent) bool {
	if m == nil || strings.TrimSpace(pluginID) == "" || ev.Type == "" {
		return false
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return false
	}
	if ev.Seq == 0 {
		ev.Seq = m.eventSeq.Add(1)
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	mp.mu.RLock()
	state := mp.state
	enabled := mp.enabled
	ch := mp.eventCh
	pid := mp.manifest.ID
	mp.mu.RUnlock()
	if state != StateRunning || !enabled || ch == nil {
		return false
	}
	select {
	case ch <- ev:
		return true
	default:
		m.logHost("WARN", "plugin:"+pid, "插件异步事件队列已满，按至多一次语义丢弃定向事件", map[string]any{
			"event_type":  ev.Type,
			"seq":         ev.Seq,
			"primary_key": ev.PrimaryKey,
		})
		return false
	}
}

// startPluginEventWorker 为运行中的插件启动独立事件消费协程（随插件停止干净退出）。
func (m *Manager) startPluginEventWorker(mp *managedPlugin) (chan pluginsdk.PluginEvent, context.CancelFunc, chan struct{}) {
	ch := make(chan pluginsdk.PluginEvent, EventQueueCapacity)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-ch:
				mp.mu.RLock()
				rt := mp.runtime
				state := mp.state
				enabled := mp.enabled
				pid := mp.manifest.ID
				mp.mu.RUnlock()
				if state != StateRunning || !enabled || rt == nil || rt.Client() == nil {
					continue
				}
				evCtx, evCancel := context.WithTimeout(ctx, EventDeliveryTimeout)
				err := callPluginJSON(evCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/event", ev, nil)
				evCancel()
				if err != nil {
					m.logHost("WARN", "plugin:"+pid, "异步投递插件事件失败", map[string]any{
						"event_type":  ev.Type,
						"seq":         ev.Seq,
						"primary_key": ev.PrimaryKey,
						"error":       err.Error(),
					})
				}
			}
		}
	}()
	return ch, cancel, done
}

func (m *Manager) runningEventPlugins(eventType string) []*managedPlugin {
	reqPerm := requiredPermissionForEvent(eventType)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var targets []*managedPlugin
	for _, mp := range m.plugins {
		mp.mu.RLock()
		ok := mp.state == StateRunning && mp.enabled && mp.runtime != nil && mp.manifest.SubscribesEvent(eventType)
		if ok && reqPerm != "" {
			if !mp.manifest.HasPermission(reqPerm) || mp.grants == nil {
				ok = false
			} else {
				granted := false
				for _, g := range mp.grants.Granted {
					if g == reqPerm {
						granted = true
						break
					}
				}
				ok = granted
			}
		}
		mp.mu.RUnlock()
		if ok {
			targets = append(targets, mp)
		}
	}
	return targets
}

func toPayloadMap(v any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[k] = val
		}
		return out
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func sanitizeEventPayload(evType string, in map[string]any) (map[string]any, string) {
	switch evType {
	case pluginsdk.EventTransferComplete:
		episodes := anyToIntSlice(in["episodes"])
		episodePtr := anyToIntPtr(in["episode"])
		if episodePtr == nil && len(episodes) == 1 {
			epVal := episodes[0]
			episodePtr = &epVal
		}
		if len(episodes) == 0 {
			episodes = nil
		}
		srcPath := sanitizePluginSavePath(anyToString(in["src_path"]))
		cloudPath := sanitizePluginSavePath(anyToString(in["cloud_path"]))
		strmPath := sanitizePluginSavePath(anyToString(in["strm_path"]))
		relPath := sanitizePluginSavePath(anyToString(in["media_rel_path"]))
		rawDestPath := strings.TrimSpace(anyToString(in["dest_path"]))
		destPath := ""
		if rawDestPath != "" {
			destPath = sanitizePluginSavePath(rawDestPath)
		} else {
			destPath = sanitizePluginSavePath(anyToString(firstAny(in["cloud_path"], in["media_rel_path"])))
		}
		subID := anyToInt64(firstAny(in["subscribe_id"], in["sub_id"]))
		if subID < 0 {
			subID = 0
		}
		dto := pluginsdk.TransferCompleteEventData{
			TransferID:   anyToInt64(firstAny(in["transfer_id"], in["id"])),
			SubscribeID:  subID,
			DownloadHash: strings.ToLower(strings.TrimSpace(anyToString(firstAny(in["download_hash"], in["hash"], in["info_hash"])))),
			Mode:         strings.ToLower(strings.TrimSpace(anyToString(in["mode"]))),
			SrcPath:      srcPath,
			DestPath:     destPath,
			DestStorage:  anyToString(in["dest_storage"]),
			CloudPath:    cloudPath,
			StrmPath:     strmPath,
			Title:        anyToString(in["title"]),
			Year:         anyToString(in["year"]),
			MediaType:    anyToString(firstAny(in["media_type"], in["type"])),
			TMDBID:       int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"]))),
			Season:       anyToIntPtr(in["season"]),
			Episode:      episodePtr,
			Episodes:     episodes,
			Success:      anyToBoolDefault(in["success"], anyToBoolDefault(in["status"], true)),
		}
		pk := ""
		if dto.TransferID > 0 {
			pk = fmt.Sprintf("%d", dto.TransferID)
		} else if dto.DestPath != "" {
			pk = dto.DestPath
		}
		out := toPayloadMap(dto)
		if relPath != "" {
			out["media_rel_path"] = relPath
		}
		return out, pk

	case pluginsdk.EventSubscribeAdded,
		pluginsdk.EventSubscribeModified,
		pluginsdk.EventSubscribeComplete,
		pluginsdk.EventSubscribeDeleted:
		return sanitizeSubscribeLifecyclePayload(in)

	case pluginsdk.EventSubscribeMatched:
		dto := pluginsdk.SubscribeMatchedEventData{
			SubscribeID:  anyToInt64(firstAny(in["subscribe_id"], in["sub_id"], in["id"])),
			Title:        strings.TrimSpace(anyToString(firstAny(in["title"], in["name"], in["title_year"]))),
			Year:         strings.TrimSpace(anyToString(in["year"])),
			MediaType:    strings.TrimSpace(anyToString(firstAny(in["media_type"], in["type"]))),
			TMDBID:       int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"]))),
			Season:       anyToIntPtr(in["season"]),
			TorrentTitle: strings.TrimSpace(anyToString(firstAny(in["torrent_title"], in["original_name"]))),
			Site:         strings.TrimSpace(anyToString(firstAny(in["site"], in["site_name"]))),
		}
		pk := ""
		if dto.SubscribeID > 0 {
			pk = fmt.Sprintf("%d", dto.SubscribeID)
		} else if dto.TorrentTitle != "" {
			pk = dto.TorrentTitle
		}
		return toPayloadMap(dto), pk

	case pluginsdk.EventDownloadAdded:
		titleYear := sanitizePluginEventText(anyToString(in["title_year"]), maxDownloadTitleRunes)
		torrentTitle := sanitizePluginEventText(anyToString(in["torrent_title"]), maxDownloadTitleRunes)
		if torrentTitle == "" {
			torrentTitle = sanitizePluginEventText(anyToString(in["original_name"]), maxDownloadTitleRunes)
		}
		title := sanitizePluginEventText(anyToString(in["title"]), maxDownloadTitleRunes)
		if title == "" {
			title = sanitizePluginEventText(anyToString(in["name"]), maxDownloadTitleRunes)
		}
		if title == "" {
			title = titleYear
		}
		if title == "" {
			title = torrentTitle
		}
		seasonEpisode := sanitizePluginEventToken(anyToString(in["season_episode"]), maxDownloadMetaRunes)
		downloadEpisodes := sanitizeDownloadEpisodes(in["download_episodes"])
		tmdbID := int(anyToInt64(firstAny(in["tmdbid"], in["tmdb_id"])))
		if tmdbID < 0 {
			tmdbID = 0
		}
		subscribeID := anyToInt64(firstAny(in["subscribe_id"], in["sub_id"]))
		if subscribeID < 0 {
			subscribeID = 0
		}
		dto := pluginsdk.DownloadAddedEventData{
			DownloadHash:     sanitizePluginEventToken(anyToString(firstAny(in["download_hash"], in["hash"], in["info_hash"])), maxDownloadMetaRunes),
			Downloader:       sanitizePluginEventToken(anyToString(firstAny(in["downloader"], in["downloader_name"])), maxDownloadMetaRunes),
			Title:            title,
			TitleYear:        titleYear,
			TorrentTitle:     torrentTitle,
			SeasonEpisode:    seasonEpisode,
			DownloadEpisodes: downloadEpisodes,
			TMDBID:           tmdbID,
			SavePath:         sanitizePluginSavePath(anyToString(in["save_path"])),
			Size:             anyToByteSize(in["size_bytes"], in["size"]),
			SubscribeID:      subscribeID,
		}
		pk := dto.DownloadHash
		if pk == "" {
			pk = dto.Title
		}
		return toPayloadMap(dto), pk

	case pluginsdk.EventDownloadFileDeleted:
		return sanitizeDownloadFileDeletedPayload(in)

	case pluginsdk.EventMediaScraped:
		episodes := anyToIntSlice(in["episodes"])
		episodePtr := anyToIntPtr(in["episode"])
		if episodePtr == nil && len(episodes) == 1 {
			epVal := episodes[0]
			episodePtr = &epVal
		}
		dto := pluginsdk.MediaScrapedEventData{
			TargetPath: anyToString(firstAny(in["target_path"], in["path"], in["dest_path"])),
			Title:      anyToString(in["title"]),
			Year:       anyToString(in["year"]),
			MediaType:  anyToString(firstAny(in["media_type"], in["type"])),
			TMDBID:     int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"]))),
			Season:     anyToIntPtr(in["season"]),
			Episode:    episodePtr,
		}
		return toPayloadMap(dto), dto.TargetPath

	case pluginsdk.EventPluginAction:
		dto := pluginsdk.PluginActionEventData{
			PluginID: truncateRunes(strings.TrimSpace(anyToString(in["plugin_id"])), maxNoticeMetaRunes),
			Command:  truncateRunes(strings.TrimSpace(anyToString(in["command"])), maxNoticeMetaRunes),
			Action:   truncateRunes(strings.TrimSpace(anyToString(in["action"])), maxNoticeMetaRunes),
			Args:     truncateRunes(SanitizeDownloadContextText(strings.TrimSpace(anyToString(in["args"]))), maxPluginCommandArgsRunes),
			RawText:  truncateRunes(SanitizeDownloadContextText(strings.TrimSpace(anyToString(in["raw_text"]))), maxPluginCommandRawTextRunes),
			Channel:  truncateRunes(strings.TrimSpace(anyToString(in["channel"])), maxNoticeMetaRunes),
			UserID:   truncateRunes(strings.TrimSpace(anyToString(in["userid"])), maxNoticeMetaRunes),
			Username: truncateRunes(strings.TrimSpace(anyToString(in["username"])), maxNoticeMetaRunes),
			ChatID:   truncateRunes(strings.TrimSpace(anyToString(in["chat_id"])), maxNoticeMetaRunes),
		}
		if dataMap, ok := in["data"].(map[string]any); ok && len(dataMap) > 0 {
			dto.Data = SanitizeTemplateVars(dataMap)
		}
		pk := dto.Command
		if pk == "" {
			pk = dto.Action
		}
		return toPayloadMap(dto), truncateRunes(pk, maxPrimaryKeyRunes)

	case pluginsdk.EventNoticeMessage:
		channel := truncateRunes(strings.TrimSpace(anyToString(in["channel"])), maxNoticeMetaRunes)
		mtype := truncateRunes(strings.TrimSpace(anyToString(in["mtype"])), maxNoticeMetaRunes)
		title := truncateRunes(anyToString(in["title"]), maxNoticeTitleRunes)
		text := truncateRunes(anyToString(in["text"]), maxNoticeTextRunes)
		image := truncateRunes(strings.TrimSpace(anyToString(in["image"])), maxNoticeURLRunes)
		link := truncateRunes(strings.TrimSpace(anyToString(in["link"])), maxNoticeURLRunes)
		userid := truncateRunes(strings.TrimSpace(anyToString(in["userid"])), maxNoticeMetaRunes)
		username := truncateRunes(strings.TrimSpace(anyToString(firstAny(in["username"], in["user"]))), maxNoticeMetaRunes)

		out := make(map[string]any, 8)
		if channel != "" {
			out["channel"] = channel
		}
		if mtype != "" {
			out["mtype"] = mtype
		}
		if title != "" {
			out["title"] = title
		}
		if text != "" {
			out["text"] = text
		}
		if image != "" {
			out["image"] = image
		}
		if link != "" {
			out["link"] = link
		}
		if userid != "" {
			out["userid"] = userid
		}
		if username != "" {
			out["username"] = username
		}
		pk := title
		if pk == "" {
			pk = mtype
		}
		return out, truncateRunes(pk, maxPrimaryKeyRunes)

	default:
		// message.action 等默认分支：有界深度递归剥离敏感凭据键并脱敏字符串值中的凭据参数
		clean := sanitizeDefaultEventMap(in, 0)
		return clean, anyToString(firstAny(clean["original_message_id"], clean["id"]))
	}
}

// splitKeyTokens 将字段名按分隔符及驼峰边界拆分为小写词元，用于精确识别敏感键。
func splitKeyTokens(key string) []string {
	var tokens []string
	var cur []rune
	runes := []rune(key)
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextIsLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

// isSensitiveEventPayloadKey 判断事件载荷键名是否属于敏感凭据键（覆盖 snake_case/kebab-case/camelCase 变体）。
func isSensitiveEventPayloadKey(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk == "" {
		return false
	}
	compact := strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(lk)
	for _, frag := range []string{
		"cookie",
		"password",
		"passwd",
		"passkey",
		"authkey",
		"rsskey",
		"apikey",
		"secret",
		"credential",
		"authorization",
		"privatekey",
		"accesskey",
		"accesstoken",
		"refreshtoken",
		"authtoken",
		"csrftoken",
		"apitoken",
		"bearertoken",
		"sessiontoken",
		"bottoken",
	} {
		if strings.Contains(compact, frag) {
			return true
		}
	}
	for _, tok := range splitKeyTokens(key) {
		switch tok {
		case "token", "tokens", "pwd":
			return true
		}
	}
	return false
}

// sanitizeDefaultEventMap 对走 default 分支的事件载荷执行有界深度递归清洗：
// 1. 剥离任意层级的敏感凭据键；
// 2. 递归清洗嵌套 map / slice 及非基础结构；
// 3. 脱敏字符串值中夹带的凭据查询参数与私有下载链接；
// 4. 超过 maxDefaultEventPayloadDepth 层时直接截断丢弃，防止深嵌套导致栈溢出。
func sanitizeDefaultEventMap(in map[string]any, depth int) map[string]any {
	if in == nil || depth >= maxDefaultEventPayloadDepth {
		return map[string]any{}
	}
	clean := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveEventPayloadKey(k) {
			continue
		}
		sv, keep := sanitizeDefaultEventValue(v, depth+1)
		if !keep {
			continue
		}
		clean[k] = sv
	}
	return clean
}

func sanitizeDefaultEventValue(v any, depth int) (any, bool) {
	switch x := v.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return x, true
	case string:
		return SanitizeDownloadContextText(x), true
	case map[string]any:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		return sanitizeDefaultEventMap(x, depth), true
	case map[string]string:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSensitiveEventPayloadKey(k) {
				continue
			}
			out[k] = SanitizeDownloadContextText(val)
		}
		return out, true
	case []any:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		out := make([]any, 0, len(x))
		for _, item := range x {
			sv, keep := sanitizeDefaultEventValue(item, depth+1)
			if !keep {
				continue
			}
			out = append(out, sv)
		}
		return out, true
	case []map[string]any:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		out := make([]any, 0, len(x))
		for _, item := range x {
			if depth+1 >= maxDefaultEventPayloadDepth {
				continue
			}
			out = append(out, sanitizeDefaultEventMap(item, depth+1))
		}
		return out, true
	case []string:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		out := make([]string, len(x))
		for i, item := range x {
			out[i] = SanitizeDownloadContextText(item)
		}
		return out, true
	default:
		if depth >= maxDefaultEventPayloadDepth {
			return nil, false
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return SanitizeDownloadContextText(fmt.Sprintf("%v", v)), true
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err != nil {
			return SanitizeDownloadContextText(fmt.Sprintf("%v", v)), true
		}
		return sanitizeDefaultEventValue(decoded, depth)
	}
}

func firstAny(vals ...any) any {
	for _, v := range vals {
		if v == nil {
			continue
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		return v
	}
	return nil
}

func anyToIntSlice(v any) []int {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case []int:
		if len(x) == 0 {
			return nil
		}
		out := make([]int, 0, len(x))
		for _, n := range x {
			if n >= 0 {
				out = append(out, n)
			}
		}
		return out
	case []any:
		if len(x) == 0 {
			return nil
		}
		out := make([]int, 0, len(x))
		for _, item := range x {
			if p := anyToIntPtr(item); p != nil && *p >= 0 {
				out = append(out, *p)
			}
		}
		return out
	default:
		return nil
	}
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x >= -9007199254740992 && x <= 9007199254740992 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

// stripControlChars 清理控制字符（将换行/制表折叠为单空格，剔除其余不可见控制字符）并裁剪首尾空白。
func stripControlChars(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// sanitizePluginEventToken 清理发往插件的短标识字段（去控制字符、去首尾空白与长度截断）。
func sanitizePluginEventToken(raw string, maxRunes int) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	return truncateRunes(s, maxRunes)
}

// sanitizePluginEventText 清理发往插件的脱敏媒体文本字段（去控制字符、掩码可能夹带的凭据/私有下载链接与长度截断）。
func sanitizePluginEventText(raw string, maxRunes int) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimSpace(SanitizeDownloadContextText(s))
	return truncateRunes(s, maxRunes)
}

// formatEpisodeRangesForPlugin 将正整数集号切片去重排序并格式化为标准紧凑范围字符串（如 E01、E01-E03、E01,E03,E05）。
func formatEpisodeRangesForPlugin(eps []int) string {
	if len(eps) == 0 {
		return ""
	}
	seen := make(map[int]struct{}, len(eps))
	uniq := make([]int, 0, len(eps))
	for _, ep := range eps {
		if ep <= 0 {
			continue
		}
		if _, ok := seen[ep]; ok {
			continue
		}
		seen[ep] = struct{}{}
		uniq = append(uniq, ep)
	}
	if len(uniq) == 0 {
		return ""
	}
	sort.Ints(uniq)
	var parts []string
	start, prev := uniq[0], uniq[0]
	flush := func(s, e int) {
		if s == e {
			parts = append(parts, fmt.Sprintf("E%02d", s))
		} else {
			parts = append(parts, fmt.Sprintf("E%02d-E%02d", s, e))
		}
	}
	for i := 1; i < len(uniq); i++ {
		if uniq[i] == prev+1 {
			prev = uniq[i]
			continue
		}
		flush(start, prev)
		start, prev = uniq[i], uniq[i]
	}
	flush(start, prev)
	return strings.Join(parts, ",")
}

// sanitizeDownloadEpisodes 兼容上游 string（如 "E01-E12"）与 []int / []any / []string 集数切片，统一输出脱敏紧凑字符串。
func sanitizeDownloadEpisodes(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return sanitizePluginEventToken(x, maxDownloadMetaRunes)
	case []int:
		return truncateRunes(formatEpisodeRangesForPlugin(x), maxDownloadMetaRunes)
	case []string:
		if len(x) == 0 {
			return ""
		}
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if clean := sanitizePluginEventToken(item, maxDownloadMetaRunes); clean != "" {
				parts = append(parts, clean)
			}
		}
		return truncateRunes(strings.Join(parts, ","), maxDownloadMetaRunes)
	case []any:
		if len(x) == 0 {
			return ""
		}
		if ints := anyToIntSlice(x); len(ints) > 0 {
			if formatted := formatEpisodeRangesForPlugin(ints); formatted != "" {
				return truncateRunes(formatted, maxDownloadMetaRunes)
			}
		}
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if clean := sanitizePluginEventToken(anyToString(item), maxDownloadMetaRunes); clean != "" {
				parts = append(parts, clean)
			}
		}
		return truncateRunes(strings.Join(parts, ","), maxDownloadMetaRunes)
	default:
		return sanitizePluginEventToken(anyToString(v), maxDownloadMetaRunes)
	}
}

// sanitizePluginSavePath 对发往插件的下载保存路径做基础脱敏：剥离存储前缀并阻断凭据 URL、UNC 内网路径与敏感宿主系统路径。
func sanitizePluginSavePath(raw string) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	if len(s) >= 6 && strings.EqualFold(s[:6], "local:") {
		s = strings.TrimSpace(s[6:])
		if s == "" {
			return ""
		}
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "://") || strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//") {
		return ""
	}
	for _, secretKey := range []string{"passkey=", "token=", "cookie=", "apikey=", "api_key=", "secret=", "password="} {
		if strings.Contains(lower, secretKey) {
			return ""
		}
	}
	norm := strings.ReplaceAll(lower, `\`, "/")
	for _, sensitivePrefix := range []string{"/etc/", "/root/", "/proc/", "/sys/", "/var/run/", "/private/etc/"} {
		if strings.HasPrefix(norm, sensitivePrefix) || norm == strings.TrimSuffix(sensitivePrefix, "/") {
			return ""
		}
	}
	for _, sensitiveFrag := range []string{"/.ssh/", "/.ssh", "/id_rsa", "/id_ed25519", "/.env", "/app.env"} {
		if strings.Contains(norm, sensitiveFrag) {
			return ""
		}
	}
	return truncateRunes(s, maxDownloadTitleRunes)
}

// sanitizePluginEventMeta 清洗事件中的短元数据字符串，阻断疑似凭据片段与 URL 凭据并限长。
func sanitizePluginEventMeta(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	for _, secretKey := range []string{"passkey=", "token=", "cookie=", "apikey=", "api_key=", "secret=", "password="} {
		if strings.Contains(lower, secretKey) {
			return ""
		}
	}
	return truncateRunes(s, maxNoticeMetaRunes)
}

// sanitizeSubscribeLifecyclePayload 将订阅生命周期事件（支持顶层记录、嵌套 subscribe_info/subscribe 与最小 ID 负载）转换为脱敏 DTO。
func sanitizeSubscribeLifecyclePayload(in map[string]any) (map[string]any, string) {
	src := in
	if nested, ok := in["subscribe_info"].(map[string]any); ok && len(nested) > 0 {
		src = nested
	} else if nested, ok := in["subscribe"].(map[string]any); ok && len(nested) > 0 {
		src = nested
	}

	seasonPtr := anyToIntPtr(firstAny(src["season"], in["season"]))
	if seasonPtr == nil {
		if note, ok := src["note"].(map[string]any); ok && anyToBoolDefault(note["explicit_season_zero"], false) {
			zero := 0
			seasonPtr = &zero
		}
	}

	dto := pluginsdk.SubscribeLifecycleEventData{
		SubscribeID:         anyToInt64(firstAny(in["subscribe_id"], in["sub_id"], src["subscribe_id"], src["sub_id"], src["id"], in["id"])),
		Name:                truncateRunes(strings.TrimSpace(anyToString(firstAny(src["name"], src["title"], in["name"], in["title"]))), maxNoticeTitleRunes),
		Year:                sanitizePluginEventMeta(anyToString(firstAny(src["year"], in["year"]))),
		Type:                sanitizePluginEventMeta(anyToString(firstAny(src["type"], src["media_type"], in["type"], in["media_type"]))),
		TMDBID:              int(anyToInt64(firstAny(src["tmdbid"], src["tmdb_id"], in["tmdbid"], in["tmdb_id"]))),
		DoubanID:            sanitizePluginEventMeta(anyToString(firstAny(src["doubanid"], src["douban_id"], in["doubanid"], in["douban_id"]))),
		BangumiID:           int(anyToInt64(firstAny(src["bangumiid"], src["bangumi_id"], in["bangumiid"], in["bangumi_id"]))),
		IMDBID:              sanitizePluginEventMeta(anyToString(firstAny(src["imdbid"], src["imdb_id"], in["imdbid"], in["imdb_id"]))),
		MediaSource:         sanitizePluginEventMeta(anyToString(firstAny(src["media_source"], in["media_source"]))),
		MediaID:             sanitizePluginEventMeta(anyToString(firstAny(src["mediaid"], src["media_id"], in["mediaid"], in["media_id"]))),
		Season:              seasonPtr,
		EpisodeGroup:        sanitizePluginEventMeta(anyToString(firstAny(src["episode_group"], in["episode_group"]))),
		State:               sanitizePluginEventMeta(anyToString(firstAny(src["state"], in["state"]))),
		TotalEpisode:        anyToIntPtr(firstAny(src["total_episode"], in["total_episode"])),
		StartEpisode:        anyToIntPtr(firstAny(src["start_episode"], in["start_episode"])),
		LackEpisode:         anyToIntPtr(firstAny(src["lack_episode"], in["lack_episode"])),
		ManualTotalEpisode:  anyToBoolDefault(firstAny(src["manual_total_episode"], in["manual_total_episode"]), false),
		SavePath:            sanitizePluginSavePath(anyToString(firstAny(src["save_path"], in["save_path"]))),
		Downloader:          sanitizePluginEventMeta(anyToString(firstAny(src["downloader"], src["downloader_name"], in["downloader"], in["downloader_name"]))),
		TargetStorage:       sanitizePluginEventMeta(anyToString(firstAny(src["target_storage"], in["target_storage"]))),
		BestVersion:         anyToBoolDefault(firstAny(src["best_version"], in["best_version"]), false),
		BestVersionFull:     anyToBoolDefault(firstAny(src["best_version_full"], in["best_version_full"]), false),
		HoldForBestVersion:  anyToBoolDefault(firstAny(src["hold_for_best_version"], in["hold_for_best_version"]), false),
		ReplaceOldOnUpgrade: anyToBoolDefault(firstAny(src["replace_old_on_upgrade"], in["replace_old_on_upgrade"]), false),
		MediaCategory:       sanitizePluginEventMeta(anyToString(firstAny(src["media_category"], in["media_category"]))),
		Username:            sanitizePluginEventMeta(anyToString(firstAny(src["username"], in["username"]))),
		Source:              sanitizePluginEventMeta(anyToString(firstAny(in["source"], src["source"]))),
		Date:                sanitizePluginEventMeta(anyToString(firstAny(src["date"], in["date"]))),
		LastUpdate:          sanitizePluginEventMeta(anyToString(firstAny(src["last_update"], in["last_update"]))),
	}

	pk := ""
	if dto.SubscribeID > 0 {
		pk = strconv.FormatInt(dto.SubscribeID, 10)
	} else if dto.Name != "" {
		pk = dto.Name
	} else if dto.MediaID != "" {
		pk = dto.MediaID
	}
	return toPayloadMap(dto), pk
}

// sanitizeDownloadFileDeletedPayload 将 download.file_deleted 事件转换为脱敏 DTO，保留清理联动字段并剥离敏感凭据与危险路径。
func sanitizeDownloadFileDeletedPayload(in map[string]any) (map[string]any, string) {
	hash := sanitizePluginEventMeta(anyToString(firstAny(in["download_hash"], in["hash"], in["info_hash"])))
	srcPath := sanitizePluginSavePath(anyToString(firstAny(in["src"], in["src_path"])))
	destPath := sanitizePluginSavePath(anyToString(firstAny(in["dest"], in["dest_path"])))
	filePath := sanitizePluginSavePath(anyToString(firstAny(in["file_path"], in["path"])))
	if filePath == "" {
		filePath = srcPath
	}

	dto := pluginsdk.DownloadFileDeletedEventData{
		DownloadHash:      hash,
		Hash:              hash,
		Downloader:        sanitizePluginEventMeta(anyToString(firstAny(in["downloader"], in["downloader_name"]))),
		Storage:           sanitizePluginEventMeta(anyToString(firstAny(in["storage"], in["src_storage"]))),
		Src:               srcPath,
		Dest:              destPath,
		FilePath:          filePath,
		MediaType:         sanitizePluginEventMeta(anyToString(firstAny(in["media_type"], in["type"]))),
		Reason:            sanitizePluginEventMeta(anyToString(in["reason"])),
		TransferID:        anyToInt64(in["transfer_id"]),
		DownloadHistoryID: anyToInt64(in["download_history_id"]),
		TorrentsDeleted:   int(anyToInt64(in["torrents_deleted"])),
		RemovedFiles:      anyToInt64(in["removed_files"]),
	}

	pk := dto.DownloadHash
	if pk == "" && dto.TransferID > 0 {
		pk = strconv.FormatInt(dto.TransferID, 10)
	}
	if pk == "" && dto.DownloadHistoryID > 0 {
		pk = strconv.FormatInt(dto.DownloadHistoryID, 10)
	}
	if pk == "" {
		pk = dto.FilePath
	}
	return toPayloadMap(dto), pk
}

// anyToByteSize 优先提取原始字节整数，兼容纯数字字符串与带单位的展示文本（如 "4.20 GB" / "512 MB"）。
func anyToByteSize(vals ...any) int64 {
	for _, v := range vals {
		if v == nil {
			continue
		}
		if n := anyToInt64(v); n > 0 {
			return n
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" || s == "-" {
			continue
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return n
		}
		if n, ok := parseHumanByteSize(s); ok && n > 0 {
			return n
		}
	}
	return 0
}

func parseHumanByteSize(s string) (int64, bool) {
	i := 0
	for i < len(s) {
		ch := s[i]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			i++
			continue
		}
		break
	}
	if i == 0 || i >= len(s) {
		return 0, false
	}
	numStr := s[:i]
	unit := strings.ToUpper(strings.TrimSpace(s[i:]))
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	var mul float64
	switch unit {
	case "B":
		mul = 1
	case "K", "KB", "KIB":
		mul = 1024
	case "M", "MB", "MIB":
		mul = 1024 * 1024
	case "G", "GB", "GIB":
		mul = 1024 * 1024 * 1024
	case "T", "TB", "TIB":
		mul = 1024 * 1024 * 1024 * 1024
	case "P", "PB", "PIB":
		mul = 1024 * 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	product := val * mul
	if math.IsNaN(product) || math.IsInf(product, 0) || product > float64(math.MaxInt64) {
		return 0, false
	}
	return int64(math.Round(product)), true
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return int64(x)
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		return int64(f)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
		return 0
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		return 0
	default:
		return 0
	}
}

func anyToIntPtr(v any) *int {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case int:
		i := x
		return &i
	case int8:
		i := int(x)
		return &i
	case int16:
		i := int(x)
		return &i
	case int32:
		i := int(x)
		return &i
	case int64:
		i := int(x)
		return &i
	case uint:
		i := int(x)
		return &i
	case uint8:
		i := int(x)
		return &i
	case uint16:
		i := int(x)
		return &i
	case uint32:
		i := int(x)
		return &i
	case uint64:
		i := int(x)
		return &i
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		i := int(f)
		return &i
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		i := int(x)
		return &i
	case json.Number:
		if n, err := x.Int64(); err == nil {
			i := int(n)
			return &i
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			i := int(f)
			return &i
		}
		return nil
	case *int:
		if x == nil {
			return nil
		}
		i := *x
		return &i
	case *int32:
		if x == nil {
			return nil
		}
		i := int(*x)
		return &i
	case *int64:
		if x == nil {
			return nil
		}
		i := int(*x)
		return &i
	default:
		return nil
	}
}

func anyToBoolDefault(v any, def bool) bool {
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "ok", "success", "succeeded", "completed", "done":
			return true
		case "false", "0", "no", "failed", "fail", "error", "err", "aborted", "cancelled", "canceled":
			return false
		default:
			return def
		}
	case int:
		return x != 0
	case int8:
		return x != 0
	case int16:
		return x != 0
	case int32:
		return x != 0
	case int64:
		return x != 0
	case uint:
		return x != 0
	case uint8:
		return x != 0
	case uint16:
		return x != 0
	case uint32:
		return x != 0
	case uint64:
		return x != 0
	case float32:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n != 0
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f != 0
		}
		return def
	default:
		return def
	}
}
