package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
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
	maxNoticeTypeRunes    = 128
	maxPrimaryKeyRunes           = 128
	maxDownloadTitleRunes        = 512
	maxDownloadMetaRunes         = 256
	maxTransferFailedReasonRunes = 512

	// 结构化通知事件清洗硬上限（与宿主 notify.SanitizeNotificationContent 对齐）
	noticeContentMaxFields          = 32
	noticeContentMaxBlocks          = 12
	noticeContentMaxLinks           = 10
	noticeContentMaxBlockLines      = 30
	noticeContentMaxBlockChars      = 1500
	noticeContentMaxTitleRunes      = 256
	noticeContentMaxSubtitleRunes   = 512
	noticeContentMaxFieldLabelRunes = 64
	noticeContentMaxFieldValueRunes = 512
	noticeContentMaxLinkLabelRunes  = 128
	noticeContentMaxLinkURLRunes    = 2048
	noticeContentMaxFooterRunes     = 256

	// 通知按钮摘要清洗硬上限
	maxNoticeButtonRows      = 8
	maxNoticeButtonsPerRow   = 6
	maxNoticeButtonsTotal    = 24
	maxNoticeButtonTextRunes = 64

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
		strings.ToLower(string(domain.EventSiteUserDataRefreshed)),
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
	switch evType {
	case pluginsdk.EventNoticeMessage:
		return pluginsdk.PermNotifyRead
	case pluginsdk.EventSiteUserDataRefreshed:
		return pluginsdk.PermSiteUserDataRead
	default:
		return ""
	}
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
		if strings.TrimSpace(anyToString(cleanPayload["title"])) == "" &&
			strings.TrimSpace(anyToString(cleanPayload["text"])) == "" &&
			cleanPayload["content"] == nil {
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
		tmdbID := int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"])))
		if tmdbID < 0 {
			tmdbID = 0
		}
		bangumiID := int(anyToInt64(firstAny(in["bangumi_id"], in["bangumiid"])))
		if bangumiID < 0 {
			bangumiID = 0
		}
		anilistID := int(anyToInt64(firstAny(in["anilist_id"], in["anilistid"])))
		if anilistID < 0 {
			anilistID = 0
		}
		mediaSource, mediaID := ResolvePluginMediaIdentity(
			anyToString(in["media_source"]),
			anyToString(firstAny(in["media_id"], in["mediaid"])),
			tmdbID,
			anyToString(firstAny(in["douban_id"], in["doubanid"])),
			bangumiID,
			anilistID,
			anyToString(firstAny(in["imdb_id"], in["imdbid"])),
		)
		episodeGroup := SanitizePluginEpisodeGroup(anyToString(in["episode_group"]))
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
			TMDBID:       tmdbID,
			MediaSource:  mediaSource,
			MediaID:      mediaID,
			Season:       anyToIntPtr(in["season"]),
			Episode:      episodePtr,
			Episodes:     episodes,
			EpisodeGroup: episodeGroup,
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

	case pluginsdk.EventTransferFailed:
		return sanitizeTransferFailedPayload(in)

	case pluginsdk.EventSubscribeAdded,
		pluginsdk.EventSubscribeModified,
		pluginsdk.EventSubscribeComplete,
		pluginsdk.EventSubscribeDeleted:
		return sanitizeSubscribeLifecyclePayload(in)

	case pluginsdk.EventSubscribeMatched:
		mediaTypeStr := strings.TrimSpace(anyToString(firstAny(in["media_type"], in["type"])))
		var matchedSeason *int
		if domain.NormalizeMediaType(mediaTypeStr) != domain.MediaTypeMovie {
			matchedSeason = anyToIntPtr(in["season"])
		}
		dto := pluginsdk.SubscribeMatchedEventData{
			SubscribeID:  anyToInt64(firstAny(in["subscribe_id"], in["sub_id"], in["id"])),
			Title:        strings.TrimSpace(anyToString(firstAny(in["title"], in["name"], in["title_year"]))),
			Year:         strings.TrimSpace(anyToString(in["year"])),
			MediaType:    mediaTypeStr,
			TMDBID:       int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"]))),
			Season:       matchedSeason,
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
		titleIsFallback := anyToBoolDefault(in["title_is_fallback"], false)
		title := sanitizePluginEventText(anyToString(in["title"]), maxDownloadTitleRunes)
		if title == "" {
			title = sanitizePluginEventText(anyToString(in["name"]), maxDownloadTitleRunes)
		}
		if title == "" {
			title = titleYear
		}
		if title == "" && torrentTitle != "" {
			title = torrentTitle
			titleIsFallback = true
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
		bangumiID := int(anyToInt64(firstAny(in["bangumiid"], in["bangumi_id"])))
		if bangumiID < 0 {
			bangumiID = 0
		}
		anilistID := int(anyToInt64(firstAny(in["anilistid"], in["anilist_id"])))
		if anilistID < 0 {
			anilistID = 0
		}
		mediaSource, mediaID := ResolvePluginMediaIdentity(
			anyToString(in["media_source"]),
			anyToString(firstAny(in["media_id"], in["mediaid"])),
			tmdbID,
			anyToString(firstAny(in["doubanid"], in["douban_id"])),
			bangumiID,
			anilistID,
			anyToString(firstAny(in["imdbid"], in["imdb_id"])),
		)
		dto := pluginsdk.DownloadAddedEventData{
			DownloadHash:     sanitizePluginEventToken(anyToString(firstAny(in["download_hash"], in["hash"], in["info_hash"])), maxDownloadMetaRunes),
			Downloader:       sanitizePluginEventToken(anyToString(firstAny(in["downloader"], in["downloader_name"])), maxDownloadMetaRunes),
			SiteName:         sanitizePluginDownloadSiteName(anyToString(firstAny(in["site_name"], in["site"]))),
			Title:            title,
			TitleIsFallback:  titleIsFallback,
			TitleYear:        titleYear,
			MediaType:        sanitizePluginEventMeta(anyToString(firstAny(in["media_type"], in["type"]))),
			GenreIDs:         sanitizeGenreIDs(in["genre_ids"]),
			MediaSource:      mediaSource,
			MediaID:          mediaID,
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

	case pluginsdk.EventSiteUserDataRefreshed:
		return sanitizeSiteUserDataRefreshedPayload(in)

	case pluginsdk.EventMediaScraped:
		episodes := anyToIntSlice(in["episodes"])
		episodePtr := anyToIntPtr(in["episode"])
		if episodePtr == nil && len(episodes) == 1 {
			epVal := episodes[0]
			episodePtr = &epVal
		}
		tmdbID := int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"])))
		if tmdbID < 0 {
			tmdbID = 0
		}
		bangumiID := int(anyToInt64(firstAny(in["bangumi_id"], in["bangumiid"])))
		if bangumiID < 0 {
			bangumiID = 0
		}
		anilistID := int(anyToInt64(firstAny(in["anilist_id"], in["anilistid"])))
		if anilistID < 0 {
			anilistID = 0
		}
		mediaSource, mediaID := ResolvePluginMediaIdentity(
			anyToString(in["media_source"]),
			anyToString(firstAny(in["media_id"], in["mediaid"])),
			tmdbID,
			anyToString(firstAny(in["douban_id"], in["doubanid"])),
			bangumiID,
			anilistID,
			anyToString(firstAny(in["imdb_id"], in["imdbid"])),
		)
		title := sanitizePluginEventMeta(anyToString(in["title"]))
		year := sanitizePluginEventMeta(anyToString(in["year"]))
		mediaType := sanitizePluginEventMeta(anyToString(firstAny(in["media_type"], in["type"])))
		targetPath := sanitizePluginSavePath(anyToString(firstAny(in["target_path"], in["path"], in["dest_path"])))
		generatedFiles := sanitizeMediaScrapedGeneratedFiles(in["generated_files"])
		fallbackItem := pluginsdk.MediaScrapedItem{
			MediaSource: mediaSource,
			MediaID:     mediaID,
			TMDBID:      tmdbID,
			Title:       title,
			Year:        year,
			MediaType:   mediaType,
		}
		items := sanitizeMediaScrapedItems(in["items"], fallbackItem)
		dto := pluginsdk.MediaScrapedEventData{
			TargetPath:     targetPath,
			Title:          title,
			Year:           year,
			MediaType:      mediaType,
			TMDBID:         tmdbID,
			MediaSource:    mediaSource,
			MediaID:        mediaID,
			Season:         anyToIntPtr(in["season"]),
			Episode:        episodePtr,
			GeneratedFiles: generatedFiles,
			Items:          items,
		}
		pk := dto.TargetPath
		if pk == "" && dto.MediaSource != "" && dto.MediaID != "" {
			pk = dto.MediaSource + ":" + dto.MediaID
		} else if pk == "" {
			pk = dto.Title
		}
		return toPayloadMap(dto), truncateRunes(pk, maxPrimaryKeyRunes)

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
		noticeType := sanitizeNoticeType(anyToString(in["notice_type"]))
		title := truncateRunes(anyToString(in["title"]), maxNoticeTitleRunes)
		text := truncateRunes(anyToString(in["text"]), maxNoticeTextRunes)
		content := sanitizeNoticeContent(in["content"])
		image := truncateRunes(strings.TrimSpace(anyToString(in["image"])), maxNoticeURLRunes)
		link := truncateRunes(strings.TrimSpace(anyToString(in["link"])), maxNoticeURLRunes)
		userid := truncateRunes(strings.TrimSpace(anyToString(in["userid"])), maxNoticeMetaRunes)
		username := truncateRunes(strings.TrimSpace(anyToString(firstAny(in["username"], in["user"]))), maxNoticeMetaRunes)
		buttons := sanitizeNoticeButtons(in["buttons"])

		dto := pluginsdk.NoticeMessageEventData{
			Channel:    channel,
			MType:      mtype,
			NoticeType: noticeType,
			Title:      title,
			Text:       text,
			Content:    content,
			Image:      image,
			Link:       link,
			UserID:     userid,
			Username:   username,
			Buttons:    buttons,
		}
		pk := title
		if pk == "" && content != nil && content.Title != "" {
			pk = content.Title
		}
		if pk == "" {
			pk = noticeType
		}
		if pk == "" {
			pk = mtype
		}
		return toPayloadMap(dto), truncateRunes(pk, maxPrimaryKeyRunes)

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

// sanitizePluginDownloadSiteName 对 download.added 中透传的站点展示名执行安全清洗：
// 保留正常展示名（去控制字符与限长），若误混入 URL（含 ://）、下载链特征或凭据键值对则 Fail-Closed 返回空串。
func sanitizePluginDownloadSiteName(raw string) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "://") ||
		strings.Contains(lower, "download.php") ||
		strings.Contains(lower, ".torrent") {
		return ""
	}
	for _, secretKey := range []string{"passkey=", "authkey=", "token=", "cookie=", "apikey=", "api_key=", "secret=", "password=", "sign="} {
		if strings.Contains(lower, secretKey) {
			return ""
		}
	}
	return truncateRunes(s, maxDownloadMetaRunes)
}

// sanitizeGenreIDs 提取并清洗正整数题材 ID 切片（去重保序，上限 32 项），并严格保留三态语义：
//   - 键缺失 / nil / typed-nil 切片 / 非数组脏值 / 非空但全为非法元素的数组：返回 nil（序列化省略 "genre_ids" 键）；
//   - 显式传入的非 nil 空数组（[]int{} / []int64{} / []any{}）：返回非 nil 空切片 []int{}（序列化输出 "genre_ids":[]）；
//   - 包含有效正整数的数组：返回去重保序后的正整数切片。
func sanitizeGenreIDs(v any) []int {
	if v == nil {
		return nil
	}
	const maxGenres = 32
	seen := make(map[int]struct{})
	var out []int
	add := func(id int) {
		if id <= 0 || len(out) >= maxGenres {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	switch x := v.(type) {
	case []int:
		if x == nil {
			return nil
		}
		if len(x) == 0 {
			return []int{}
		}
		for _, id := range x {
			add(id)
		}
	case []int64:
		if x == nil {
			return nil
		}
		if len(x) == 0 {
			return []int{}
		}
		for _, id := range x {
			if id > 0 && id <= math.MaxInt32 {
				add(int(id))
			}
		}
	case []any:
		if x == nil {
			return nil
		}
		if len(x) == 0 {
			return []int{}
		}
		for _, elem := range x {
			if iv := anyToInt64(elem); iv > 0 && iv <= math.MaxInt32 {
				add(int(iv))
			}
		}
	default:
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
	s := stripControlChars(raw)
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

const (
	maxMediaScrapedGeneratedFiles = 64
	maxMediaScrapedItems          = 64
)

// sanitizeMediaScrapedGeneratedFiles 将 media.scraped 中的 generated_files 严格脱敏为纯文件 basename 列表：
// 强制剥离任意 Unix/Windows 目录路径前缀，阻断 URL、凭据与敏感系统文件名，去重保序并限制数量。
func sanitizeMediaScrapedGeneratedFiles(raw any) []string {
	var rawList []string
	switch v := raw.(type) {
	case []string:
		rawList = v
	case []any:
		rawList = make([]string, 0, len(v))
		for _, item := range v {
			rawList = append(rawList, anyToString(item))
		}
	default:
		return nil
	}
	if len(rawList) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(rawList), maxMediaScrapedGeneratedFiles))
	seen := make(map[string]struct{}, len(rawList))
	for _, entry := range rawList {
		if len(out) >= maxMediaScrapedGeneratedFiles {
			break
		}
		s := stripControlChars(entry)
		if s == "" {
			continue
		}
		low := strings.ToLower(s)
		if strings.Contains(low, "://") {
			continue
		}
		for _, secretKey := range []string{"passkey=", "token=", "cookie=", "apikey=", "api_key=", "secret=", "password="} {
			if strings.Contains(low, secretKey) {
				s = ""
				break
			}
		}
		if s == "" {
			continue
		}
		if idx := strings.LastIndexAny(s, `/\`); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		}
		if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || strings.ContainsAny(s, `/\:`) {
			continue
		}
		lowBase := strings.ToLower(s)
		if lowBase == ".env" || lowBase == "app.env" || lowBase == "passwd" || lowBase == "shadow" ||
			strings.HasPrefix(lowBase, "id_rsa") || strings.HasPrefix(lowBase, "id_ed25519") {
			continue
		}
		s = truncateRunes(s, maxNoticeMetaRunes)
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizeMediaScrapedItems 清洗 media.scraped 的受影响媒体身份摘要数组（仅白名单脱敏字段，零本地路径与凭据）。
// 当输入未提供有效 items 但顶层存在媒体身份时，按一致语义生成单元素切片。
func sanitizeMediaScrapedItems(raw any, fallback pluginsdk.MediaScrapedItem) []pluginsdk.MediaScrapedItem {
	normalizeItem := func(in pluginsdk.MediaScrapedItem, doubanID string, bangumiID, anilistID int, imdbID string) (pluginsdk.MediaScrapedItem, bool) {
		if in.TMDBID < 0 {
			in.TMDBID = 0
		}
		if bangumiID < 0 {
			bangumiID = 0
		}
		if anilistID < 0 {
			anilistID = 0
		}
		src, mid := ResolvePluginMediaIdentity(in.MediaSource, in.MediaID, in.TMDBID, doubanID, bangumiID, anilistID, imdbID)
		title := sanitizePluginEventMeta(in.Title)
		if containsLocalAbsPathInConfig(title) || strings.Contains(strings.ToLower(title), "://") {
			title = ""
		}
		year := sanitizePluginEventMeta(in.Year)
		mtype := sanitizePluginEventMeta(in.MediaType)
		if src == "" && mid == "" && in.TMDBID <= 0 && title == "" {
			return pluginsdk.MediaScrapedItem{}, false
		}
		return pluginsdk.MediaScrapedItem{
			MediaSource: src,
			MediaID:     mid,
			TMDBID:      in.TMDBID,
			Title:       title,
			Year:        year,
			MediaType:   mtype,
		}, true
	}

	var out []pluginsdk.MediaScrapedItem
	seen := make(map[string]struct{})
	appendItem := func(it pluginsdk.MediaScrapedItem) {
		if len(out) >= maxMediaScrapedItems {
			return
		}
		key := fmt.Sprintf("%s|%s|%d|%s|%s|%s", it.MediaSource, it.MediaID, it.TMDBID, it.Title, it.Year, it.MediaType)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, it)
	}

	parseMap := func(m map[string]any) {
		if m == nil {
			return
		}
		rawItem := pluginsdk.MediaScrapedItem{
			MediaSource: anyToString(m["media_source"]),
			MediaID:     anyToString(firstAny(m["media_id"], m["mediaid"])),
			TMDBID:      int(anyToInt64(firstAny(m["tmdb_id"], m["tmdbid"]))),
			Title:       anyToString(m["title"]),
			Year:        anyToString(m["year"]),
			MediaType:   anyToString(firstAny(m["media_type"], m["type"])),
		}
		if cleaned, ok := normalizeItem(
			rawItem,
			anyToString(firstAny(m["douban_id"], m["doubanid"])),
			int(anyToInt64(firstAny(m["bangumi_id"], m["bangumiid"]))),
			int(anyToInt64(firstAny(m["anilist_id"], m["anilistid"]))),
			anyToString(firstAny(m["imdb_id"], m["imdbid"])),
		); ok {
			appendItem(cleaned)
		}
	}

	switch v := raw.(type) {
	case []pluginsdk.MediaScrapedItem:
		for _, it := range v {
			if cleaned, ok := normalizeItem(it, "", 0, 0, ""); ok {
				appendItem(cleaned)
			}
		}
	case []map[string]any:
		for _, m := range v {
			parseMap(m)
		}
	case []any:
		for _, elem := range v {
			switch x := elem.(type) {
			case map[string]any:
				parseMap(x)
			case pluginsdk.MediaScrapedItem:
				if cleaned, ok := normalizeItem(x, "", 0, 0, ""); ok {
					appendItem(cleaned)
				}
			}
		}
	}

	if len(out) == 0 {
		if cleaned, ok := normalizeItem(fallback, "", 0, 0, ""); ok {
			appendItem(cleaned)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var (
	reSubscribeWinAbsPath   = regexp.MustCompile(`(?i)(?:^|[\s"'(=,;])[a-z]:[/\\]`)
	reSubscribeExtraLocalIP = regexp.MustCompile(`(?i)(?:\b169\.254\.\d{1,3}\.\d{1,3}\b|\b100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3}\b|\b0\.0\.0\.0\b|\[::1\]|(?:^|[^0-9a-f:])::1(?:$|[^0-9a-f:])|\bfe80:[0-9a-f:]*|\bf[cd][0-9a-f]{2}:[0-9a-f:]*|\blocalhost(?::\d+|/|$))`)
	reSubscribeEmbeddedURL  = regexp.MustCompile(`(?i)(?:https?|ftp|file)://`)
)

// isPrivateOrLocalSubscribeHost 判断主机名/IP 字面量是否指向回环、内网、链路本地或本机保留域名。
func isPrivateOrLocalSubscribeHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "" || h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") {
		return true
	}
	if zoneIdx := strings.IndexByte(h, '%'); zoneIdx > 0 {
		h = h[:zoneIdx]
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
			addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
			return true
		}
		if addr.Is4() {
			b := addr.As4()
			if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
				return true
			}
		}
	}
	return false
}

// containsForbiddenSubscribeHostOrIP 检测文本中是否夹带回环/私网 IP 或 localhost 地址。
func containsForbiddenSubscribeHostOrIP(s string) bool {
	return rePrivateIPForBridge.MatchString(s) || reSubscribeExtraLocalIP.MatchString(s)
}

// containsLocalAbsPathInConfig 检测配置字符串中是否夹带宿主机本机绝对路径或敏感文件片段。
func containsLocalAbsPathInConfig(s string) bool {
	if strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//") {
		return true
	}
	if reSubscribeWinAbsPath.MatchString(s) {
		return true
	}
	norm := strings.ReplaceAll(strings.ToLower(s), `\`, "/")
	if strings.Contains(norm, "file://") {
		return true
	}
	for _, sensitiveFrag := range []string{"/.ssh/", "/.ssh", "/id_rsa", "/id_ed25519", "/.env", "/app.env"} {
		if strings.Contains(norm, sensitiveFrag) {
			return true
		}
	}
	for _, prefix := range []string{
		"/users/", "/home/", "/root/", "/etc/", "/var/", "/tmp/",
		"/proc/", "/sys/", "/dev/", "/private/", "/volumes/",
		"/library/", "/system/", "/applications/", "/opt/", "/usr/",
		"/bin/", "/sbin/", "/mnt/",
	} {
		idx := strings.Index(norm, prefix)
		for idx >= 0 {
			if idx == 0 {
				return true
			}
			prev := norm[idx-1]
			if prev == ' ' || prev == '\t' || prev == '\n' || prev == '"' || prev == '\'' || prev == '(' || prev == '=' || prev == ',' || prev == ';' || prev == ':' || prev >= 0x80 {
				return true
			}
			next := strings.Index(norm[idx+len(prefix):], prefix)
			if next < 0 {
				break
			}
			idx = idx + len(prefix) + next
		}
	}
	return false
}

// containsForbiddenSubscribeConfigValue 判断非 URL 订阅配置字段是否夹带凭据参数、URL、内网 IP 或本机绝对路径。
func containsForbiddenSubscribeConfigValue(s string) bool {
	if s == "" {
		return false
	}
	if reSensitiveKVInText.MatchString(s) || reURLUserInfoInText.MatchString(s) || reSubscribeEmbeddedURL.MatchString(s) {
		return true
	}
	lower := strings.ToLower(s)
	for _, secretFrag := range []string{
		"passkey=", "authkey=", "rsskey=", "token=", "cookie=",
		"apikey=", "api_key=", "secret=", "password=", "authorization=", "bearer ",
	} {
		if strings.Contains(lower, secretFrag) {
			return true
		}
	}
	if containsForbiddenSubscribeHostOrIP(s) || containsLocalAbsPathInConfig(s) {
		return true
	}
	return false
}

// sanitizeSubscribeConfigString 清洗订阅检索/过滤/入库配置文本，阻断凭据参数、嵌入 URL、内网 IP 与本机绝对路径。
// allowNewlines 为 true 时按行保留合法多行配置（供 custom_words 使用），仅剔除命中安全护栏的危险行。
func sanitizeSubscribeConfigString(raw string, maxRunes int, allowNewlines bool) string {
	if raw == "" {
		return ""
	}
	if !allowNewlines {
		s := stripControlChars(raw)
		if s == "" || containsForbiddenSubscribeConfigValue(s) {
			return ""
		}
		return truncateRunes(s, maxRunes)
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	b.Grow(len(norm))
	for _, r := range norm {
		if r == '\n' {
			b.WriteByte('\n')
			continue
		}
		if r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	lines := strings.Split(b.String(), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		cleanLine := strings.TrimSpace(line)
		if cleanLine == "" || containsForbiddenSubscribeConfigValue(cleanLine) {
			continue
		}
		kept = append(kept, cleanLine)
	}
	if len(kept) == 0 {
		return ""
	}
	return truncateRunes(strings.Join(kept, "\n"), maxRunes)
}

// sanitizeSubscribePoster 清洗订阅海报地址：仅放行不含凭据/内网主机的公网 http(s) URL 或安全的 TMDB 相对图片路径。
func sanitizeSubscribePoster(raw string) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	if reSensitiveKVInText.MatchString(s) || reURLUserInfoInText.MatchString(s) ||
		containsForbiddenSubscribeHostOrIP(s) || containsLocalAbsPathInConfig(s) {
		return ""
	}
	lower := strings.ToLower(s)
	for _, secretFrag := range []string{
		"passkey=", "authkey=", "rsskey=", "token=", "cookie=",
		"apikey=", "api_key=", "secret=", "password=", "sign=", "signature=",
	} {
		if strings.Contains(lower, secretFrag) {
			return ""
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" {
			return ""
		}
		if u.User != nil {
			return ""
		}
		host := strings.TrimSpace(u.Hostname())
		if host == "" || isPrivateOrLocalSubscribeHost(host) {
			return ""
		}
		for qk := range u.Query() {
			if isSensitiveEventPayloadKey(qk) || strings.EqualFold(qk, "sign") || strings.EqualFold(qk, "signature") {
				return ""
			}
		}
		return truncateRunes(s, maxNoticeURLRunes)
	}
	// 仅允许相对海报路径（如 /abc123.jpg 或 /t/p/w500/abc.jpg），拒绝协议相对 URL、路径穿越与本机绝对路径
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") ||
		strings.Contains(s, "..") || strings.ContainsAny(s, " \t\r\n\\@") {
		return ""
	}
	if qIdx := strings.IndexByte(s, '?'); qIdx >= 0 {
		if vals, err := url.ParseQuery(s[qIdx+1:]); err == nil {
			for qk := range vals {
				if isSensitiveEventPayloadKey(qk) || strings.EqualFold(qk, "sign") || strings.EqualFold(qk, "signature") {
					return ""
				}
			}
		} else {
			return ""
		}
	}
	return truncateRunes(s, maxNoticeURLRunes)
}

func extractSubscribeNoteMap(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		trimmed := strings.TrimSpace(x)
		if !strings.HasPrefix(trimmed, "{") {
			return nil
		}
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var out map[string]any
		if err := dec.Decode(&out); err == nil && out != nil {
			return out
		}
	}
	return nil
}

// extractSubscribeEpisodeOffset 兼容字符串表达式（如 EP-12 / +12）与数值型偏移（数值 0 视为无偏移返回空串）。
func extractSubscribeEpisodeOffset(vals ...any) string {
	for _, v := range vals {
		if v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			trimmed := strings.TrimSpace(x)
			if trimmed == "" {
				continue
			}
			return sanitizeSubscribeConfigString(trimmed, maxNoticeMetaRunes, false)
		case int:
			if x == 0 {
				continue
			}
			return strconv.Itoa(x)
		case int64:
			if x == 0 {
				continue
			}
			return strconv.FormatInt(x, 10)
		case float64:
			if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
				continue
			}
			return strconv.FormatInt(int64(x), 10)
		case json.Number:
			if n, err := x.Int64(); err == nil {
				if n == 0 {
					continue
				}
				return strconv.FormatInt(n, 10)
			}
		}
	}
	return ""
}

// anyToPositiveInt64Slice 严格提取正整数站点 ID 列表（去重保序），彻底丢弃域名/URL/凭据等非法字符串项。
func anyToPositiveInt64Slice(v any, maxItems int) []int64 {
	if v == nil {
		return nil
	}
	if maxItems <= 0 {
		maxItems = 256
	}
	seen := make(map[int64]struct{})
	var out []int64
	addID := func(id int64) {
		if id <= 0 || len(out) >= maxItems {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	parseItem := func(item any) {
		switch x := item.(type) {
		case int:
			addID(int64(x))
		case int8:
			addID(int64(x))
		case int16:
			addID(int64(x))
		case int32:
			addID(int64(x))
		case int64:
			addID(x)
		case uint:
			addID(int64(x))
		case uint8:
			addID(int64(x))
		case uint16:
			addID(int64(x))
		case uint32:
			addID(int64(x))
		case uint64:
			if x <= math.MaxInt64 {
				addID(int64(x))
			}
		case float64:
			if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x > 0 && x <= 9007199254740992 {
				addID(int64(x))
			}
		case json.Number:
			if n, err := x.Int64(); err == nil {
				addID(n)
			}
		case string:
			s := strings.TrimSpace(x)
			if s == "" {
				return
			}
			for i := 0; i < len(s); i++ {
				if s[i] < '0' || s[i] > '9' {
					return
				}
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				addID(n)
			}
		}
	}
	switch x := v.(type) {
	case []int64:
		for _, id := range x {
			addID(id)
		}
	case []int:
		for _, id := range x {
			addID(int64(id))
		}
	case []any:
		for _, item := range x {
			parseItem(item)
		}
	case string:
		trimmed := strings.TrimSpace(x)
		if strings.HasPrefix(trimmed, "[") {
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.UseNumber()
			var arr []any
			if err := dec.Decode(&arr); err == nil {
				for _, item := range arr {
					parseItem(item)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizeSubscribeFilterGroups 兼容 []string / []any / JSON 数组字符串提取脱敏过滤规则组列表。
func sanitizeSubscribeFilterGroups(v any) []string {
	if v == nil {
		return nil
	}
	const maxGroups = 64
	seen := make(map[string]struct{})
	var out []string
	addGroup := func(raw string) {
		if len(out) >= maxGroups {
			return
		}
		clean := sanitizeSubscribeConfigString(raw, maxNoticeMetaRunes, false)
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	switch x := v.(type) {
	case []string:
		for _, g := range x {
			addGroup(g)
		}
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok {
				addGroup(s)
			} else if item != nil {
				addGroup(anyToString(item))
			}
		}
	case string:
		trimmed := strings.TrimSpace(x)
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if json.Unmarshal([]byte(trimmed), &arr) == nil {
				for _, g := range arr {
					addGroup(g)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizeSubscribeDescription 清洗订阅简介文本：按行阻断凭据、嵌入 URL、私网 IP 与本机绝对路径，并做长度限制。
func sanitizeSubscribeDescription(raw string) string {
	return sanitizeSubscribeConfigString(raw, maxEmitStringRunes, true)
}

// sanitizeSubscribeVersionMode 清洗并校验多版本聚合模式枚举，仅放行 all / any（忽略大小写）。
func sanitizeSubscribeVersionMode(v any) string {
	clean := sanitizeSubscribeConfigString(anyToString(v), 32, false)
	switch strings.ToLower(strings.TrimSpace(clean)) {
	case "all":
		return "all"
	case "any":
		return "any"
	default:
		return ""
	}
}

var canonicalSubscribeVariantTypes = map[string]string{
	"plus":      string(domain.VariantPlus),
	"pure":      string(domain.VariantPure),
	"preview":   string(domain.VariantPreview),
	"special":   string(domain.VariantSpecial),
	"pilot":     string(domain.VariantPilot),
	"extra":     string(domain.VariantExtra),
	"egg":       string(domain.VariantEgg),
	"sidestory": string(domain.VariantSideStory),
	"ova":       string(domain.VariantOVA),
	"oad":       string(domain.VariantOAD),
	"sp":        string(domain.VariantSP),
	"ncop":      string(domain.VariantNCOP),
	"nced":      string(domain.VariantNCED),
}

// sanitizeSubscribeVariantTypes 兼容 []string / []any / JSON 数组字符串提取脱敏且规范化的衍生变体类型列表。
func sanitizeSubscribeVariantTypes(v any) []string {
	if v == nil {
		return nil
	}
	const maxTypes = 32
	seen := make(map[string]struct{})
	var out []string
	addType := func(raw string) {
		if len(out) >= maxTypes {
			return
		}
		clean := sanitizeSubscribeConfigString(raw, maxNoticeMetaRunes, false)
		if clean == "" {
			return
		}
		key := strings.ToLower(strings.TrimSpace(clean))
		if key == "" {
			return
		}
		canon := strings.TrimSpace(clean)
		if mapped, ok := canonicalSubscribeVariantTypes[key]; ok {
			canon = mapped
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, canon)
	}
	switch x := v.(type) {
	case []string:
		for _, item := range x {
			addType(item)
		}
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok {
				addType(s)
			} else if item != nil {
				addType(anyToString(item))
			}
		}
	case string:
		trimmed := strings.TrimSpace(x)
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if json.Unmarshal([]byte(trimmed), &arr) == nil {
				for _, item := range arr {
					addType(item)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// anyToNonNegativeInt 提取非负整数（负值与非法输入返回 0）。
func anyToNonNegativeInt(v any) int {
	n := anyToInt64(v)
	if n <= 0 {
		return 0
	}
	if n > math.MaxInt {
		return math.MaxInt
	}
	return int(n)
}

const maxPluginSubscribeEpisodeNumber = 5000

func sanitizePluginEpisodePriority(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int, len(src))
	for rawKey, val := range src {
		if val <= 0 {
			continue
		}
		ep, err := strconv.Atoi(strings.TrimSpace(rawKey))
		if err != nil || ep < 0 || ep > maxPluginSubscribeEpisodeNumber {
			continue
		}
		key := strconv.Itoa(ep)
		if prev, exists := out[key]; !exists || val > prev {
			out[key] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizePluginEpisodeNumbers(src []int, allowZero bool) []int {
	if len(src) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(src))
	out := make([]int, 0, len(src))
	for _, ep := range src {
		if allowZero {
			if ep < 0 || ep > maxPluginSubscribeEpisodeNumber {
				continue
			}
		} else if ep <= 0 || ep > maxPluginSubscribeEpisodeNumber {
			continue
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		out = append(out, ep)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	return out
}

func sanitizePluginVersionProgress(src map[string]pluginsdk.SubscribeVersionProgress, allowZeroCompleted bool) map[string]pluginsdk.SubscribeVersionProgress {
	if len(src) == 0 {
		return nil
	}
	const maxVersionEntries = 64
	out := make(map[string]pluginsdk.SubscribeVersionProgress, len(src))
	for rawVID, vp := range src {
		if len(out) >= maxVersionEntries {
			break
		}
		vid := sanitizeSubscribeConfigString(rawVID, 64, false)
		if vid == "" {
			continue
		}
		curPri := vp.CurrentPriority
		if curPri < 0 {
			curPri = 0
		}
		lack := vp.LackEpisode
		if lack < 0 {
			lack = 0
		}
		state := sanitizeSubscribeConfigString(vp.State, 16, false)
		out[vid] = pluginsdk.SubscribeVersionProgress{
			CurrentPriority:              curPri,
			EpisodePriority:              sanitizePluginEpisodePriority(vp.EpisodePriority),
			CompletedEpisodes:            sanitizePluginEpisodeNumbers(vp.CompletedEpisodes, allowZeroCompleted),
			MissingEpisodes:              sanitizePluginEpisodeNumbers(vp.MissingEpisodes, false),
			LackEpisode:                  lack,
			Completed:                    vp.Completed,
			State:                        state,
			BestVersionSatisfied:         vp.BestVersionSatisfied,
			BestVersionSatisfiedEpisodes: sanitizePluginEpisodeNumbers(vp.BestVersionSatisfiedEpisodes, false),
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizePluginSubscribeItem 对宿主能力桥返回的 SubscribeItem 执行统一脱敏护栏，
// 确保规范媒体身份（media_source/media_id）、只读运行态优先级与非敏感订阅配置安全输出，
// 阻断凭据、内网 IP 与本机绝对路径，并对 map/slice 字段做深拷贝避免共享底层引用。
func sanitizePluginSubscribeItem(item pluginsdk.SubscribeItem) pluginsdk.SubscribeItem {
	out := item
	out.MediaSource = sanitizePluginEventMeta(item.MediaSource)
	out.MediaID = sanitizePluginEventMeta(item.MediaID)
	out.Keyword = sanitizeSubscribeConfigString(item.Keyword, maxDownloadTitleRunes, false)
	out.Poster = sanitizeSubscribePoster(item.Poster)
	out.Backdrop = sanitizeSubscribePoster(item.Backdrop)
	out.Description = sanitizeSubscribeDescription(item.Description)
	out.SavePath = sanitizePluginSavePath(item.SavePath)
	out.Sites = anyToPositiveInt64Slice(item.Sites, 256)
	out.FilterGroups = sanitizeSubscribeFilterGroups(item.FilterGroups)
	rawFilter := strings.TrimSpace(item.Filter)
	out.Filter = sanitizeSubscribeConfigString(rawFilter, maxNoticeMetaRunes, false)
	if rawFilter == "" && len(out.FilterGroups) == 1 {
		out.Filter = out.FilterGroups[0]
	}
	out.Include = sanitizeSubscribeConfigString(item.Include, maxDownloadTitleRunes, false)
	out.Exclude = sanitizeSubscribeConfigString(item.Exclude, maxDownloadTitleRunes, false)
	out.Quality = sanitizeSubscribeConfigString(item.Quality, maxNoticeMetaRunes, false)
	out.Resolution = sanitizeSubscribeConfigString(item.Resolution, maxNoticeMetaRunes, false)
	out.Effect = sanitizeSubscribeConfigString(item.Effect, maxNoticeMetaRunes, false)
	out.ReleaseGroup = sanitizeSubscribeConfigString(item.ReleaseGroup, maxNoticeMetaRunes, false)
	out.EpisodeOffset = sanitizeSubscribeConfigString(item.EpisodeOffset, maxNoticeMetaRunes, false)
	out.CustomWords = sanitizeSubscribeConfigString(item.CustomWords, maxEmitStringRunes, true)
	if out.UpgradeMinDelta < 0 {
		out.UpgradeMinDelta = 0
	}
	if item.BestVersionTimeoutDays != nil {
		v := *item.BestVersionTimeoutDays
		if v < 0 {
			v = 0
		}
		out.BestVersionTimeoutDays = &v
	}
	if out.CurrentPriority < 0 {
		out.CurrentPriority = 0
	}
	out.EpisodePriority = sanitizePluginEpisodePriority(item.EpisodePriority)
	allowZeroCompleted := domain.NormalizeMediaType(item.Type) == domain.MediaTypeMovie
	out.VersionProgress = sanitizePluginVersionProgress(item.VersionProgress, allowZeroCompleted)
	out.MediaCategory = sanitizeSubscribeConfigString(item.MediaCategory, maxNoticeMetaRunes, false)
	out.IncludeVariantTypes = sanitizeSubscribeVariantTypes(item.IncludeVariantTypes)
	out.VersionMode = sanitizeSubscribeVersionMode(item.VersionMode)
	return out
}

// hasExplicitSeasonZeroMap 与宿主 isExplicitSpecialSeason 判定保持一致，识别 note 与 missing_episodes 中的显式 S00 标记。
func hasExplicitSeasonZeroMap(src, in, noteMap map[string]any) bool {
	if noteMap != nil {
		if anyToBoolDefault(noteMap["explicit_season_zero"], false) || anyToBoolDefault(noteMap["special_season"], false) {
			return true
		}
	}
	for _, candidate := range []any{
		src["missing_episodes"],
		in["missing_episodes"],
		func() any {
			if noteMap == nil {
				return nil
			}
			return noteMap["missing_episodes"]
		}(),
	} {
		if m, ok := candidate.(map[string]any); ok {
			if _, exists := m["0"]; exists {
				return true
			}
		}
		if m, ok := candidate.(map[string][]int); ok {
			if _, exists := m["0"]; exists {
				return true
			}
		}
	}
	return false
}

// resolveSubscribeLifecycleSeason 将订阅事件载荷中的季号归一化为与 SubscribeItem.Season 一致的有效季号指针：
//   - 电影恒返回 nil；
//   - 电视剧常规季返回 &season，显式 S00 返回 &0，非显式 0/缺省（默认季）返回 &1；
//   - 未知类型（如最小 subscribe.deleted 载荷）仅在存在正季号或显式 S00 标记时返回对应指针，否则返回 nil。
func resolveSubscribeLifecycleSeason(src, in, noteMap map[string]any, mediaType domain.MediaType) *int {
	rawSeason := anyToIntPtr(firstAny(src["season"], in["season"]))
	explicitS0 := hasExplicitSeasonZeroMap(src, in, noteMap)
	switch mediaType {
	case domain.MediaTypeMovie:
		return nil
	case domain.MediaTypeTV:
		if rawSeason != nil && *rawSeason > 0 {
			return rawSeason
		}
		if explicitS0 && (rawSeason == nil || *rawSeason == 0) {
			zero := 0
			return &zero
		}
		one := 1
		return &one
	default:
		if rawSeason != nil && *rawSeason > 0 {
			return rawSeason
		}
		if explicitS0 && (rawSeason == nil || *rawSeason == 0) {
			zero := 0
			return &zero
		}
		return nil
	}
}

// sanitizeSubscribeLifecyclePayload 将订阅生命周期事件（支持顶层记录、嵌套 subscribe_info/subscribe 与最小 ID 负载）转换为脱敏 DTO。
func sanitizeSubscribeLifecyclePayload(in map[string]any) (map[string]any, string) {
	src := in
	if nested, ok := in["subscribe_info"].(map[string]any); ok && len(nested) > 0 {
		src = nested
	} else if nested, ok := in["subscribe"].(map[string]any); ok && len(nested) > 0 {
		src = nested
	}

	noteMap := extractSubscribeNoteMap(firstAny(src["note"], in["note"]))
	mediaTypeStr := sanitizePluginEventMeta(anyToString(firstAny(src["type"], src["media_type"], in["type"], in["media_type"])))
	seasonPtr := resolveSubscribeLifecycleSeason(src, in, noteMap, domain.NormalizeMediaType(mediaTypeStr))

	filterGroups := sanitizeSubscribeFilterGroups(firstAny(src["filter_groups"], in["filter_groups"]))
	rawFilter := strings.TrimSpace(anyToString(firstAny(src["filter"], in["filter"])))
	cleanFilter := sanitizeSubscribeConfigString(rawFilter, maxNoticeMetaRunes, false)
	if rawFilter == "" && len(filterGroups) == 1 {
		cleanFilter = filterGroups[0]
	}

	dto := pluginsdk.SubscribeLifecycleEventData{
		SubscribeID:         anyToInt64(firstAny(in["subscribe_id"], in["sub_id"], src["subscribe_id"], src["sub_id"], src["id"], in["id"])),
		Name:                truncateRunes(strings.TrimSpace(anyToString(firstAny(src["name"], src["title"], in["name"], in["title"]))), maxNoticeTitleRunes),
		Year:                sanitizePluginEventMeta(anyToString(firstAny(src["year"], in["year"]))),
		Type:                mediaTypeStr,
		Keyword:             sanitizeSubscribeConfigString(anyToString(firstAny(src["keyword"], in["keyword"])), maxDownloadTitleRunes, false),
		TMDBID:              int(anyToInt64(firstAny(src["tmdbid"], src["tmdb_id"], in["tmdbid"], in["tmdb_id"]))),
		DoubanID:            sanitizePluginEventMeta(anyToString(firstAny(src["doubanid"], src["douban_id"], in["doubanid"], in["douban_id"]))),
		BangumiID:           int(anyToInt64(firstAny(src["bangumiid"], src["bangumi_id"], in["bangumiid"], in["bangumi_id"]))),
		IMDBID:              sanitizePluginEventMeta(anyToString(firstAny(src["imdbid"], src["imdb_id"], in["imdbid"], in["imdb_id"]))),
		MediaSource:         sanitizePluginEventMeta(anyToString(firstAny(src["media_source"], in["media_source"]))),
		MediaID:             sanitizePluginEventMeta(anyToString(firstAny(src["media_id"], src["mediaid"], in["media_id"], in["mediaid"]))),
		Season:              seasonPtr,
		EpisodeGroup:        sanitizePluginEventMeta(anyToString(firstAny(src["episode_group"], in["episode_group"]))),
		Poster:              sanitizeSubscribePoster(anyToString(firstAny(src["poster"], in["poster"]))),
		State:               sanitizePluginEventMeta(anyToString(firstAny(src["state"], in["state"]))),
		TotalEpisode:        anyToIntPtr(firstAny(src["total_episode"], in["total_episode"])),
		StartEpisode:        anyToIntPtr(firstAny(src["start_episode"], in["start_episode"])),
		LackEpisode:         anyToIntPtr(firstAny(src["lack_episode"], in["lack_episode"])),
		ManualTotalEpisode:  anyToBoolDefault(firstAny(src["manual_total_episode"], in["manual_total_episode"], noteMap["manual_total_episode"]), false),
		Sites:               anyToPositiveInt64Slice(firstAny(src["sites"], in["sites"]), 256),
		SavePath:            sanitizePluginSavePath(anyToString(firstAny(src["save_path"], in["save_path"]))),
		Downloader:          sanitizePluginEventMeta(anyToString(firstAny(src["downloader"], src["downloader_name"], in["downloader"], in["downloader_name"]))),
		TargetStorage:       sanitizePluginEventMeta(anyToString(firstAny(src["target_storage"], in["target_storage"], noteMap["target_storage"]))),
		Filter:              cleanFilter,
		FilterGroups:        filterGroups,
		Include:             sanitizeSubscribeConfigString(anyToString(firstAny(src["include"], in["include"])), maxDownloadTitleRunes, false),
		Exclude:             sanitizeSubscribeConfigString(anyToString(firstAny(src["exclude"], in["exclude"])), maxDownloadTitleRunes, false),
		Quality:             sanitizeSubscribeConfigString(anyToString(firstAny(src["quality"], in["quality"])), maxNoticeMetaRunes, false),
		Resolution:          sanitizeSubscribeConfigString(anyToString(firstAny(src["resolution"], in["resolution"])), maxNoticeMetaRunes, false),
		Effect:              sanitizeSubscribeConfigString(anyToString(firstAny(src["effect"], in["effect"])), maxNoticeMetaRunes, false),
		ReleaseGroup:        sanitizeSubscribeConfigString(anyToString(firstAny(src["release_group"], in["release_group"], noteMap["release_group"])), maxNoticeMetaRunes, false),
		EpisodeOffset:       extractSubscribeEpisodeOffset(src["episode_offset"], in["episode_offset"], noteMap["episode_offset"]),
		CustomWords:         sanitizeSubscribeConfigString(anyToString(firstAny(src["custom_words"], in["custom_words"])), maxEmitStringRunes, true),
		UpgradeMinDelta:     anyToNonNegativeInt(firstAny(src["upgrade_min_delta"], in["upgrade_min_delta"], noteMap["upgrade_min_delta"])),
		SearchIMDBID:        anyToBoolDefault(firstAny(src["search_imdbid"], in["search_imdbid"]), false),
		SkipLibraryCheck:    anyToBoolDefault(firstAny(src["skip_library_check"], in["skip_library_check"]), false),
		BestVersion:            anyToBoolDefault(firstAny(src["best_version"], in["best_version"]), false),
		BestVersionFull:        anyToBoolDefault(firstAny(src["best_version_full"], in["best_version_full"]), false),
		BestVersionTimeoutDays: func() *int {
			if p := anyToIntPtr(firstAny(src["best_version_timeout_days"], in["best_version_timeout_days"])); p != nil && *p >= 0 {
				v := *p
				return &v
			}
			return nil
		}(),
		ArchiveReason:       sanitizePluginEventMeta(anyToString(firstAny(src["archive_reason"], in["archive_reason"], noteMap["archive_reason"]))),
		HoldForBestVersion:  anyToBoolDefault(firstAny(src["hold_for_best_version"], in["hold_for_best_version"], noteMap["hold_for_best_version"]), false),
		ReplaceOldOnUpgrade: anyToBoolDefault(firstAny(src["replace_old_on_upgrade"], in["replace_old_on_upgrade"], noteMap["replace_old_on_upgrade"]), false),
		MediaCategory:       sanitizePluginEventMeta(anyToString(firstAny(src["media_category"], in["media_category"]))),
		IncludeVariants:     anyToBoolDefault(firstAny(src["include_variants"], in["include_variants"]), false),
		IncludeVariantTypes: sanitizeSubscribeVariantTypes(firstAny(src["include_variant_types"], in["include_variant_types"])),
		VersionMode:         sanitizeSubscribeVersionMode(firstAny(src["version_mode"], in["version_mode"])),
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

var (
	reTransferReasonURL           = regexp.MustCompile(`(?i)(?:https?|udp|ftp|socks5h?)://[^\s"'<>()\[\]{}]+`)
	reTransferReasonCookie        = regexp.MustCompile(`(?i)\b((?:set-)?cookie)\s*([:=])\s*([^\s;"'<>()\[\]{}]+(?:\s*;\s*[^\s;"'<>()\[\]{}]+)*)`)
	reTransferReasonBasic         = regexp.MustCompile(`(?i)\bbasic\s+[A-Za-z0-9+/=]{6,}`)
	reTransferReasonSensitivePath = regexp.MustCompile(`(?i)(?:/etc/(?:passwd|shadow)|/private/etc/[^\s"'<>]*|/root/[^\s"'<>]*|[^\s"'<>]*/\.ssh(?:/[^\s"'<>]*)?|[^\s"'<>]*/(?:id_rsa|id_ed25519|app\.env|\.env)\b)`)
	reTransferStackFrameLine      = regexp.MustCompile(`(?i)^(?:\S+\.go:\d+(?:\s+\+0x[0-9a-f]+)?|[a-z0-9_./-]+\.\([^)]+\)\.[a-z0-9_]+\(|at\s+\S+\s+\([^)]+:\d+:\d+\)|file\s+"[^"]+",\s+line\s+\d+|0x[0-9a-f]+(?:\s+0x[0-9a-f]+)*)$`)
)

// stripTransferErrorStackTrace 截断原始调用栈与 panic trace，仅保留前序可读错误摘要并折叠为单行文本。
func stripTransferErrorStackTrace(raw string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	const maxSummaryLines = 4
	kept := make([]string, 0, maxSummaryLines)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		if (strings.HasPrefix(low, "goroutine ") && strings.Contains(low, "[")) ||
			strings.HasPrefix(low, "created by ") ||
			strings.HasPrefix(low, "stack trace:") ||
			low == "stack trace" ||
			strings.HasPrefix(low, "stacktrace:") ||
			strings.HasPrefix(low, "traceback (most recent call last)") ||
			strings.HasPrefix(low, "runtime/debug.") ||
			strings.HasPrefix(low, "runtime.gopanic(") ||
			reTransferStackFrameLine.MatchString(trimmed) {
			break
		}
		kept = append(kept, trimmed)
		if len(kept) >= maxSummaryLines {
			break
		}
	}
	return stripControlChars(strings.Join(kept, " "))
}

// sanitizeTransferFailedReason 对 transfer.failed 的失败原因文本执行堆栈剥离、凭据/URL/内网 IP/敏感路径脱敏与长度截断。
func sanitizeTransferFailedReason(raw string) string {
	s := stripTransferErrorStackTrace(raw)
	if s == "" {
		return ""
	}
	s = reTransferReasonURL.ReplaceAllString(s, "[redacted-url]")
	s = reTransferReasonCookie.ReplaceAllString(s, "${1}${2} ******")
	s = reAuthHeaderSchemeForBridge.ReplaceAllString(s, "${1}******")
	s = reBearerTokenForBridge.ReplaceAllString(s, "Bearer ******")
	s = reTransferReasonBasic.ReplaceAllString(s, "Basic ******")
	s = sanitizePluginReadText(s)
	s = reSubscribeExtraLocalIP.ReplaceAllString(s, "[redacted-ip]")
	s = reTransferReasonSensitivePath.ReplaceAllString(s, "[redacted-path]")
	s = strings.Join(strings.Fields(s), " ")
	return truncateNoticeRunesEllipsis(s, maxTransferFailedReasonRunes)
}

// sanitizeTransferFailedPayload 将宿主 transfer.failed 事件转换为标准脱敏 DTO：
// 复用 transfer.complete 的白名单路径与媒体字段规则，强制 success=false，并对 reason 做凭据/堆栈脱敏与截断。
func sanitizeTransferFailedPayload(in map[string]any) (map[string]any, string) {
	episodes := anyToIntSlice(in["episodes"])
	episodePtr := anyToIntPtr(in["episode"])
	if episodePtr == nil && len(episodes) == 1 {
		epVal := episodes[0]
		episodePtr = &epVal
	}
	if len(episodes) == 0 {
		episodes = nil
	}
	srcPath := sanitizePluginSavePath(anyToString(firstAny(in["src_path"], in["src"])))
	cloudPath := sanitizePluginSavePath(anyToString(in["cloud_path"]))
	strmPath := sanitizePluginSavePath(anyToString(in["strm_path"]))
	relPath := sanitizePluginSavePath(anyToString(in["media_rel_path"]))
	rawDestPath := strings.TrimSpace(anyToString(firstAny(in["dest_path"], in["dest"])))
	destPath := ""
	if rawDestPath != "" {
		destPath = sanitizePluginSavePath(rawDestPath)
	} else {
		destPath = sanitizePluginSavePath(anyToString(firstAny(in["cloud_path"], in["media_rel_path"])))
	}
	transferID := anyToInt64(firstAny(in["transfer_id"], in["id"]))
	if transferID < 0 {
		transferID = 0
	}
	subID := anyToInt64(firstAny(in["subscribe_id"], in["sub_id"]))
	if subID < 0 {
		subID = 0
	}
	tmdbID := int(anyToInt64(firstAny(in["tmdb_id"], in["tmdbid"])))
	if tmdbID < 0 {
		tmdbID = 0
	}
	dto := pluginsdk.TransferFailedEventData{
		TransferID:   transferID,
		SubscribeID:  subID,
		DownloadHash: strings.ToLower(sanitizePluginEventToken(anyToString(firstAny(in["download_hash"], in["hash"], in["info_hash"])), maxDownloadMetaRunes)),
		Mode:         strings.ToLower(sanitizePluginEventMeta(anyToString(in["mode"]))),
		SrcPath:      srcPath,
		DestPath:     destPath,
		DestStorage:  sanitizePluginEventMeta(anyToString(in["dest_storage"])),
		CloudPath:    cloudPath,
		StrmPath:     strmPath,
		Title:        sanitizePluginEventText(anyToString(in["title"]), maxDownloadTitleRunes),
		Year:         sanitizePluginEventMeta(anyToString(in["year"])),
		MediaType:    sanitizePluginEventMeta(anyToString(firstAny(in["media_type"], in["type"]))),
		TMDBID:       tmdbID,
		Season:       anyToIntPtr(in["season"]),
		Episode:      episodePtr,
		Episodes:     episodes,
		Success:      false,
		Reason:       sanitizeTransferFailedReason(anyToString(firstAny(in["reason"], in["error"], in["errmsg"]))),
	}

	pk := ""
	if dto.TransferID > 0 {
		pk = strconv.FormatInt(dto.TransferID, 10)
	} else if dto.DestPath != "" {
		pk = dto.DestPath
	} else if dto.SrcPath != "" {
		pk = dto.SrcPath
	} else if dto.DownloadHash != "" {
		pk = dto.DownloadHash
	} else if dto.Title != "" {
		pk = dto.Title
	}
	out := toPayloadMap(dto)
	if relPath != "" {
		out["media_rel_path"] = relPath
	}
	return out, pk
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

func sanitizeSiteUserDataRefreshedPayload(in map[string]any) (map[string]any, string) {
	scope := strings.ToLower(strings.TrimSpace(anyToString(in["scope"])))
	switch scope {
	case "all", "site", "sites":
	default:
		scope = "all"
	}

	siteID := anyToInt64(in["site_id"])
	if siteID < 0 {
		siteID = 0
	}

	var siteIDs []int64
	if rawList, ok := in["site_ids"]; ok && rawList != nil {
		seen := make(map[int64]struct{})
		appendID := func(v any) {
			if len(siteIDs) >= 500 {
				return
			}
			id := anyToInt64(v)
			if id <= 0 {
				return
			}
			if _, exists := seen[id]; exists {
				return
			}
			seen[id] = struct{}{}
			siteIDs = append(siteIDs, id)
		}
		switch arr := rawList.(type) {
		case []int64:
			for _, v := range arr {
				appendID(v)
			}
		case []int:
			for _, v := range arr {
				appendID(v)
			}
		case []any:
			for _, v := range arr {
				appendID(v)
			}
		}
		sort.Slice(siteIDs, func(i, j int) bool { return siteIDs[i] < siteIDs[j] })
	}

	if scope == "site" && siteID == 0 && len(siteIDs) == 1 {
		siteID = siteIDs[0]
		siteIDs = nil
	}
	if scope != "site" {
		siteID = 0
	}

	succeeded := int(anyToInt64(in["succeeded_count"]))
	if succeeded < 0 {
		succeeded = 0
	}
	failed := int(anyToInt64(in["failed_count"]))
	if failed < 0 {
		failed = 0
	}

	trigger := strings.ToLower(strings.TrimSpace(anyToString(in["trigger"])))
	switch trigger {
	case "scheduler", "manual", "plugin":
	default:
		trigger = "manual"
	}

	refreshedAt := strings.TrimSpace(anyToString(in["refreshed_at"]))
	if refreshedAt != "" {
		if ts, err := time.Parse(time.RFC3339Nano, refreshedAt); err == nil {
			refreshedAt = ts.UTC().Format(time.RFC3339)
		} else {
			refreshedAt = ""
		}
	}
	if refreshedAt == "" {
		refreshedAt = time.Now().UTC().Format(time.RFC3339)
	}

	dto := pluginsdk.SiteUserDataRefreshedEventData{
		Scope:          scope,
		SiteID:         siteID,
		SiteIDs:        siteIDs,
		SucceededCount: succeeded,
		FailedCount:    failed,
		Trigger:        trigger,
		RefreshedAt:    refreshedAt,
	}
	pk := scope
	if scope == "site" && siteID > 0 {
		pk = strconv.FormatInt(siteID, 10)
	}
	return toPayloadMap(dto), pk
}
