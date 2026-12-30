package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// protectedPluginSubscribeUpdateTopFields 列出插件通过 PUT /host/v1/subscribes/{id} 严禁修改的归属与运行态只读顶层字段，
// 与 internal/api/routes_subscribe.go 中 PR #411 的严格 PUT 保护清单完全对齐。
var protectedPluginSubscribeUpdateTopFields = map[string]struct{}{
	"username":                        {},
	"decision_summary":                {},
	"completed_episodes":              {},
	"completed_variants":              {},
	"missing_episodes":                {},
	"existing_rel_paths":              {},
	"episode_priority":                {},
	"current_priority":                {},
	"version_progress":                {},
	"last_update":                     {},
	"in_flight_episodes":              {},
	"search_status":                   {},
	"best_version_satisfied":          {},
	"best_version_satisfied_episodes": {},
	"archive_reason":                  {},
	"date":                            {},
	"lack_episode":                    {},
}

// protectedPluginSubscribeUpdateNoteKeys 列出 note 对象内禁止插件篡改的运行态子键。
var protectedPluginSubscribeUpdateNoteKeys = map[string]struct{}{
	"missing_episodes":                           {},
	"completed_episodes":                         {},
	"completed_variants":                         {},
	"existing_rel_paths":                         {},
	"rss_unlocked_episodes":                      {},
	"early_release":                              {},
	"early_release_days":                         {},
	"main_completed_at":                          {},
	"top_tier_reached":                           {},
	"backfill_fields":                            {},
	"best_version_satisfied_episodes":            {},
	"best_version_satisfied_episodes_by_version": {},
	"best_version_started_at":                    {},
	"best_version_last_upgrade_at":               {},
	"best_version_elapsed_seconds":               {},
	"best_version_paused_at":                     {},
	"archive_reason":                             {},
}

// systemSensitiveDeletePrefixes 列出无论目录配置如何都绝对禁止插件访问或操作的宿主机系统敏感目录前缀。
var systemSensitiveDeletePrefixes = []string{
	"/etc",
	"/proc",
	"/sys",
	"/dev",
	"/root",
	"/boot",
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/var",
	"/run",
	"/opt",
	"/app",
	"/config",
	"/System",
	"/Library",
	"/Applications",
	"/private/etc",
	"/private/var",
}

var (
	rePrivateIPForBridge        = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[0-1])\.\d{1,3}\.\d{1,3}|127\.\d{1,3}\.\d{1,3}\.\d{1,3})\b`)
	reRawURLForBridge           = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	reAuthHeaderSchemeForBridge = regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*(?:bearer|basic|token)\s+)[^\s&;,"'<>()\[\]{}]+`)
	reBearerTokenForBridge      = regexp.MustCompile(`(?i)\bbearer\s+[^\s&;,"'<>()\[\]{}]+`)
)

// downloadHistoryNoteAllowedKeys 列出下载历史 note 允许暴露给插件的严格白名单非敏感键：
//   - source: 归档/下单来源标识（如旧归档匹配分支依赖的 Subscribe|123 / Search / RSS 等）
//   - episode_group: TMDB 剧集组 ID（兼容历史记录写在 note 中的分集组信息）
// 严禁放行任何凭据、cookie、passkey、token、authorization、下载链接/URL、私有站点敏感字段、内网 IP 或本机路径键。
var downloadHistoryNoteAllowedKeys = map[string]struct{}{
	"source":        {},
	"episode_group": {},
}

func sanitizePluginReadText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reRawURLForBridge.ReplaceAllString(s, "[redacted-url]")
	s = reAuthHeaderSchemeForBridge.ReplaceAllString(s, "${1}******")
	s = reBearerTokenForBridge.ReplaceAllString(s, "Bearer ******")
	s = sanitizeBridgeErrorText(s)
	s = rePrivateIPForBridge.ReplaceAllString(s, "[redacted-ip]")
	return s
}

func sanitizeDownloadHistoryFieldText(raw string, maxRunes int) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	if containsLocalAbsPathInConfig(s) {
		return ""
	}
	// 先掩码 Authorization Bearer/Basic/Token 凭据，防止 reSensitiveKVInText 先替换 scheme 导致真实令牌残留
	s = reAuthHeaderSchemeForBridge.ReplaceAllString(s, "${1}******")
	s = reBearerTokenForBridge.ReplaceAllString(s, "Bearer ******")
	s = SanitizeDownloadContextText(s)
	s = sanitizePluginReadText(s)
	s = reSubscribeExtraLocalIP.ReplaceAllString(s, "[redacted-ip]")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if maxRunes > 0 {
		s = truncateRunes(s, maxRunes)
	}
	return strings.TrimSpace(s)
}

// normalizePluginMediaSource 规范化媒体来源标识（如 themoviedb -> tmdb），拒绝非法/敏感字符串。
func normalizePluginMediaSource(raw string) string {
	s := strings.ToLower(sanitizePluginEventMeta(raw))
	if s == "" || strings.Contains(s, "://") || strings.Contains(s, "..") {
		return ""
	}
	switch s {
	case "themoviedb", "tmdb":
		return "tmdb"
	case "douban":
		return "douban"
	case "bangumi":
		return "bangumi"
	case "anilist":
		return "anilist"
	case "imdb":
		return "imdb"
	case "tvdb":
		return "tvdb"
	}
	if len(s) > 64 || s[0] == '.' || s[len(s)-1] == '.' {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return ""
		}
	}
	return s
}

func containsASCIIControlChar(raw string) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return true
		}
	}
	return false
}

// parseTransferHistoryFilterMediaIdentity 校验并归一化整理历史过滤模式下的 (media_source, media_id) 成对参数。
// 规则：
//  1. 任一字段含控制字符返回 400；
//  2. media_source 与 media_id 必须成对提供（单传其一返回 400）；
//  3. media_source 支持内置来源（themoviedb 归一化为 tmdb）与合法动态来源（对齐 ValidateDynamicMediaSource）；
//  4. media_id 拒绝空白、URL、路径/查询字符、".." 与超长（>128 runes），支持同源 "source:id" 前缀并拒绝前缀冲突。
func parseTransferHistoryFilterMediaIdentity(rawSource, rawID string) (string, string, string) {
	if containsASCIIControlChar(rawSource) || containsASCIIControlChar(rawID) {
		return "", "", "media_source 或 media_id 包含非法控制字符"
	}
	srcTrim := strings.TrimSpace(rawSource)
	idTrim := strings.TrimSpace(rawID)
	if srcTrim == "" && idTrim == "" {
		return "", "", ""
	}
	if srcTrim == "" || idTrim == "" {
		return "", "", "media_source 与 media_id 必须同时提供"
	}

	if strings.Contains(srcTrim, "://") || strings.Contains(srcTrim, "..") || strings.ContainsAny(srcTrim, "/\\?#&=") {
		return "", "", "media_source 格式无效"
	}
	for _, r := range srcTrim {
		if unicode.IsSpace(r) {
			return "", "", "media_source 格式无效"
		}
	}
	lowerSrc := strings.ToLower(srcTrim)
	var normSrc string
	switch lowerSrc {
	case "tmdb", "themoviedb":
		normSrc = "tmdb"
	case "douban", "bangumi", "anilist", "imdb", "tvdb":
		normSrc = lowerSrc
	default:
		if err := pluginsdk.ValidateDynamicMediaSource(lowerSrc); err != nil {
			return "", "", "media_source 格式无效（仅支持内置来源或合法动态来源标识）"
		}
		normSrc = lowerSrc
	}

	if strings.Contains(idTrim, "://") || strings.Contains(idTrim, "..") || strings.ContainsAny(idTrim, "/\\?#&=") {
		return "", "", "media_id 格式无效"
	}
	for _, r := range idTrim {
		if unicode.IsSpace(r) {
			return "", "", "media_id 格式无效"
		}
	}
	if utf8.RuneCountInString(idTrim) > 128 {
		return "", "", "media_id 长度不能超过 128 个字符"
	}
	if idx := strings.IndexByte(idTrim, ':'); idx >= 0 {
		if idx == 0 || idx == len(idTrim)-1 {
			return "", "", "media_id 格式无效"
		}
		prefix := normalizePluginMediaSource(idTrim[:idx])
		if prefix == "" {
			return "", "", "media_id 格式无效"
		}
		if prefix != normSrc {
			return "", "", "media_id 前缀与 media_source 不一致"
		}
		idTrim = idTrim[idx+1:]
		if idTrim == "" || strings.Contains(idTrim, ":") {
			return "", "", "media_id 格式无效"
		}
	}
	if sanitizePluginMediaIDToken(idTrim) != idTrim {
		return "", "", "media_id 格式无效"
	}
	return normSrc, idTrim, ""
}

func parseTransferHistoryFilterTMDBID(raw string) (int, string) {
	if containsASCIIControlChar(raw) {
		return 0, "tmdbid 必须为正整数"
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, ""
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil || v <= 0 {
		return 0, "tmdbid 必须为正整数"
	}
	return v, ""
}

func parseTransferHistoryFilterType(raw string) (string, string) {
	if containsASCIIControlChar(raw) {
		return "", "type 仅支持 movie 或 tv"
	}
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", ""
	}
	switch trimmed {
	case "movie", "tv":
		return trimmed, ""
	default:
		return "", "type 仅支持 movie 或 tv"
	}
}

func sanitizePluginMediaIDToken(raw string) string {
	s := sanitizePluginEventMeta(raw)
	if s == "" || strings.Contains(s, "://") || strings.ContainsAny(s, " \t\r\n/?#&=") {
		return ""
	}
	return truncateRunes(s, 128)
}

// ResolvePluginMediaIdentity 基于宿主持久化/内存已有媒体字段确定性地投影规范的 (media_source, media_id)：
//  1. 优先透传显式持久化/传入的 (media_source, media_id)（支持 media_id 携带 "source:id" 前缀，保证非 TMDB 主身份不被辅助 tmdbid 覆盖）；
//  2. 仅给出显式 media_source 时，尝试提取对应来源的外部 ID；
//  3. 均未显式提供时，按宿主既有主身份优先级回退：tmdbid > doubanid > bangumiid > anilistid > imdbid。
func ResolvePluginMediaIdentity(
	rawSource, rawID string,
	tmdbID int,
	doubanID string,
	bangumiID, anilistID int,
	imdbID string,
) (string, string) {
	source := normalizePluginMediaSource(rawSource)
	idBody := sanitizePluginMediaIDToken(rawID)
	if idx := strings.IndexByte(idBody, ':'); idx > 0 {
		if prefix := normalizePluginMediaSource(idBody[:idx]); prefix != "" {
			if source == "" {
				source = prefix
			}
			idBody = sanitizePluginMediaIDToken(idBody[idx+1:])
		}
	}
	if source != "" && idBody != "" {
		return source, idBody
	}

	cleanDouban := sanitizePluginMediaIDToken(doubanID)
	cleanIMDB := sanitizePluginMediaIDToken(imdbID)

	if source != "" {
		switch source {
		case "tmdb":
			if tmdbID > 0 {
				return "tmdb", strconv.Itoa(tmdbID)
			}
		case "douban":
			if cleanDouban != "" {
				return "douban", cleanDouban
			}
		case "bangumi":
			if bangumiID > 0 {
				return "bangumi", strconv.Itoa(bangumiID)
			}
		case "anilist":
			if anilistID > 0 {
				return "anilist", strconv.Itoa(anilistID)
			}
		case "imdb":
			if cleanIMDB != "" {
				return "imdb", cleanIMDB
			}
		}
	}

	if tmdbID > 0 {
		return "tmdb", strconv.Itoa(tmdbID)
	}
	if cleanDouban != "" {
		return "douban", cleanDouban
	}
	if bangumiID > 0 {
		return "bangumi", strconv.Itoa(bangumiID)
	}
	if anilistID > 0 {
		return "anilist", strconv.Itoa(anilistID)
	}
	if cleanIMDB != "" {
		return "imdb", cleanIMDB
	}
	return "", ""
}

// SanitizeDownloadHistoryEpisodeGroup 对下载历史 episode_group 字段执行去空白、脱敏与限长清洗。
func SanitizeDownloadHistoryEpisodeGroup(raw string) string {
	return sanitizeDownloadHistoryFieldText(raw, maxDownloadMetaRunes)
}

// SanitizePluginEpisodeGroup 对整理历史与 transfer.complete 暴露的公开 episode_group 标识执行安全清洗：
// 去首尾空白与控制字符，拒绝 URL、本机绝对路径、内网 IP 与凭据污染（脱敏后残留占位符时 Fail-Closed 置空）。
func SanitizePluginEpisodeGroup(raw string) string {
	clean := SanitizeDownloadHistoryEpisodeGroup(raw)
	if clean == "" || strings.Contains(clean, "[redacted-") || strings.Contains(clean, "******") {
		return ""
	}
	return clean
}

func sanitizeTransferHistoryEntries(items []pluginsdk.TransferHistoryEntry) []pluginsdk.TransferHistoryEntry {
	if len(items) == 0 {
		return []pluginsdk.TransferHistoryEntry{}
	}
	out := make([]pluginsdk.TransferHistoryEntry, len(items))
	for i, it := range items {
		cleanMediaSource, cleanMediaID := ResolvePluginMediaIdentity(
			it.MediaSource, it.MediaID, it.TMDBID, "", 0, 0, it.IMDBID,
		)
		it.MediaSource = cleanMediaSource
		it.MediaID = cleanMediaID
		it.EpisodeGroup = SanitizePluginEpisodeGroup(it.EpisodeGroup)
		out[i] = it
	}
	return out
}

// SanitizeDownloadHistoryNote 对下载历史 note 对象执行严格白名单过滤与值脱敏（供 Adapter 与 Host Bridge 双重守卫复用）。
// 仅保留 downloadHistoryNoteAllowedKeys 中允许的非空字符串值，其余非白名单键、空值或非法类型一律丢弃；
// 若脱敏后无任何合法键，返回 nil（配合 json omitempty 避免输出空对象 {}）。
func SanitizeDownloadHistoryNote(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	// 先按规范小写键读取，再兼容非规范大小写键（规范小写键优先，避免 map 遍历顺序引起非确定性）
	out := make(map[string]any, len(downloadHistoryNoteAllowedKeys))
	for canonicalKey := range downloadHistoryNoteAllowedKeys {
		if rawVal, exists := in[canonicalKey]; exists {
			if strVal, ok := rawVal.(string); ok {
				if clean := sanitizeDownloadHistoryFieldText(strVal, maxDownloadMetaRunes); clean != "" {
					out[canonicalKey] = clean
				}
			}
		}
	}
	// 按字典序处理可能存在的大小写变体键，确保完全确定性
	extraKeys := make([]string, 0, len(in))
	for k := range in {
		if _, exact := downloadHistoryNoteAllowedKeys[k]; exact {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, allowed := downloadHistoryNoteAllowedKeys[lk]; allowed {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, already := out[lk]; already {
			continue
		}
		if strVal, ok := in[k].(string); ok {
			if clean := sanitizeDownloadHistoryFieldText(strVal, maxDownloadMetaRunes); clean != "" {
				out[lk] = clean
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseAndSanitizeDownloadHistoryNote 安全解析数据库 downloadhistory.note 文本（兼容 SQLite TEXT 与 PG17 CAST(note AS TEXT)）
// 并执行白名单脱敏。面对 NULL/空串/"null"/非对象或非法 JSON 时安全降级返回 nil，绝不中断列表查询。
func ParseAndSanitizeDownloadHistoryNote(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") || !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	return SanitizeDownloadHistoryNote(parsed)
}

// ResolveDownloadHistoryEpisodeGroup 解析并清洗下载历史最终的 episode_group 字段：
// 与订阅事件/查询的既有语义一致，优先使用数据库 episode_group 列清洗后的非空值；
// 仅当列值为空且已脱敏的 note["episode_group"] 为非空合法分集组标识（不含脱敏占位符）时安全回填兜底。
func ResolveDownloadHistoryEpisodeGroup(columnValue string, sanitizedNote map[string]any) string {
	if clean := SanitizeDownloadHistoryEpisodeGroup(columnValue); clean != "" {
		return clean
	}
	if len(sanitizedNote) == 0 {
		return ""
	}
	if noteEG, ok := sanitizedNote["episode_group"].(string); ok {
		clean := SanitizeDownloadHistoryEpisodeGroup(noteEG)
		if clean != "" && !strings.Contains(clean, "[redacted-") {
			return clean
		}
	}
	return ""
}

func collectProtectedSubscribeUpdateFields(raw map[string]any) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	for k := range raw {
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, bad := protectedPluginSubscribeUpdateTopFields[lk]; bad {
			seen[lk] = struct{}{}
		}
	}
	if rawNote, exists := raw["note"]; exists && rawNote != nil {
		switch nv := rawNote.(type) {
		case map[string]any:
			for nk := range nv {
				lnk := strings.ToLower(strings.TrimSpace(nk))
				if _, bad := protectedPluginSubscribeUpdateNoteKeys[lnk]; bad {
					seen["note."+lnk] = struct{}{}
				}
			}
		case []any:
			seen["note"] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (m *Manager) checkExtraPermission(w http.ResponseWriter, r *http.Request, mp *managedPlugin, requiredPerm string) bool {
	if requiredPerm == "" {
		return true
	}
	manifest := mp.getManifest()
	if !manifest.HasPermission(requiredPerm) {
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未声明附加高危权限的能力调用", map[string]any{
			"required_perm": requiredPerm,
			"path":          r.URL.Path,
		})
		w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
			Success: false,
			Message: "插件 " + manifest.ID + " 未在 manifest.yaml 中声明权限: " + requiredPerm,
		})
		return false
	}
	if !m.isPermissionGranted(mp, requiredPerm) {
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获用户授权的附加高危权限调用（待授权）", map[string]any{
			"required_perm": requiredPerm,
			"path":          r.URL.Path,
		})
		w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
			Success: false,
			Message: "插件 " + manifest.ID + " 的权限 " + requiredPerm + " 尚未获得用户授权（待授权）",
		})
		return false
	}
	return true
}

func (m *Manager) registerPhase2HostRoutes(
	mux *http.ServeMux,
	withAuth func(requiredPerm string, handler func(w http.ResponseWriter, r *http.Request, mp *managedPlugin)) http.HandlerFunc,
) {
	// ==================== #8：订阅缺集口径只读查询 ====================
	mux.HandleFunc("/host/v1/subscribes/resolve-missing", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		resolver, ok := m.caps.Subscribes.(SubscribeMissingResolver)
		if !ok || resolver == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
			return
		}
		var req pluginsdk.ResolveSubscribeMissingRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		res, err := resolver.ResolveSubscribeMissing(r.Context(), req)
		if err != nil {
			switch {
			case errors.Is(err, ErrLibraryQueryFailed):
				msg := sanitizeBridgeErrorText(err.Error())
				writeBridgeJSON(w, http.StatusBadGateway, map[string]any{
					"success":      false,
					"query_failed": true,
					"query_error":  msg,
					"message":      msg,
				})
			default:
				writeSubscribeMutationBridgeError(w, err)
			}
			return
		}
		if res == nil {
			res = &pluginsdk.ResolveSubscribeMissingResponse{}
		}
		if req.RaiseOnQueryFailure && res.QueryFailed {
			msg := sanitizeBridgeErrorText(res.QueryError)
			if msg == "" {
				msg = ErrLibraryQueryFailed.Error()
			}
			writeBridgeJSON(w, http.StatusBadGateway, map[string]any{
				"success":      false,
				"query_failed": true,
				"query_error":  msg,
				"message":      msg,
			})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== #9：默认电视剧订阅配置只读查询 ====================
	mux.HandleFunc("/host/v1/subscribes/default-tv-config", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway)
		if !ok || crud == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.DefaultTVSubscribeConfigResponse{Found: false, Config: map[string]any{}})
			return
		}
		res, err := crud.GetDefaultTVSubscribeConfig(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		if res == nil {
			res = &pluginsdk.DefaultTVSubscribeConfigResponse{Found: false, Config: map[string]any{}}
		}
		if res.Config == nil {
			res.Config = map[string]any{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== #9 & #11：单订阅详情 / 受控更新 / 强制搜索 / 决策摘要 / 候选证据 ====================
	mux.HandleFunc("/host/v1/subscribes/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/host/v1/subscribes/"), "/")
		if rest == "" {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "无效的订阅路径"})
			return
		}
		parts := strings.Split(rest, "/")
		subID, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil || subID <= 0 {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "无效的订阅 ID"})
			return
		}

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
					crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway)
					if !ok || crud == nil {
						writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
						return
					}
					item, gerr := crud.GetSubscribe(r.Context(), subID)
					if gerr != nil {
						writeSubscribeMutationBridgeError(w, gerr)
						return
					}
					if item == nil {
						writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeNotFound.Error()})
						return
					}
					cleanItem := sanitizePluginSubscribeItem(*item)
					writeBridgeJSON(w, http.StatusOK, &cleanItem)
				})(w, r)
				return
			case http.MethodPut:
				withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
					m.handleHostUpdateSubscribe(w, r, mp, subID)
				})(w, r)
				return
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
				return
			}
		}

		if len(parts) == 2 {
			action := strings.ToLower(strings.TrimSpace(parts[1]))
			switch action {
			case "force-search":
				if r.Method != http.MethodPost {
					writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
					return
				}
				withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
					crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway)
					if !ok || crud == nil {
						writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
						return
					}
					pluginID := mp.getManifest().ID
					res, ferr := crud.ForceSearchSubscribe(r.Context(), pluginID, subID)
					if ferr != nil {
						m.logHost("WARN", "plugin:"+pluginID, "插件触发订阅强制搜索失败", map[string]any{
							"plugin_id":    pluginID,
							"action":       "force_search",
							"subscribe_id": subID,
							"error":        sanitizeBridgeErrorText(ferr.Error()),
						})
						writeSubscribeMutationBridgeError(w, ferr)
						return
					}
					if res == nil {
						res = &pluginsdk.ForceSearchSubscribeResponse{Success: true, SubscribeID: subID, Status: "queued"}
					}
					m.logHost("INFO", "plugin:"+pluginID, "插件触发订阅强制搜索", map[string]any{
						"plugin_id":    pluginID,
						"action":       "force_search",
						"subscribe_id": subID,
						"status":       res.Status,
					})
					writeBridgeJSON(w, http.StatusOK, res)
				})(w, r)
				return

			case "decisions":
				if r.Method != http.MethodGet {
					writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
					return
				}
				withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
					crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway)
					if !ok || crud == nil {
						writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
						return
					}
					res, derr := crud.GetSubscribeDecisions(r.Context(), subID)
					if derr != nil {
						writeSubscribeMutationBridgeError(w, derr)
						return
					}
					if res == nil {
						res = &pluginsdk.SubscribeDecisionsResponse{SubscribeID: subID, Rounds: []pluginsdk.SubscribeDecisionRound{}}
					}
					if res.Rounds == nil {
						res.Rounds = []pluginsdk.SubscribeDecisionRound{}
					}
					// 二次脱敏清洗候选文本，确保零敏感凭据/内网地址
					for rIdx := range res.Rounds {
						for cIdx := range res.Rounds[rIdx].Candidates {
							c := &res.Rounds[rIdx].Candidates[cIdx]
							c.Title = sanitizePluginReadText(c.Title)
							c.Description = sanitizePluginReadText(c.Description)
							c.SiteName = sanitizePluginReadText(c.SiteName)
							c.Reason = sanitizePluginReadText(c.Reason)
						}
					}
					writeBridgeJSON(w, http.StatusOK, res)
				})(w, r)
				return

			case "candidate-evidence":
				if r.Method != http.MethodGet {
					writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
					return
				}
				withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
					evGW, ok := m.caps.Subscribes.(SubscribeCandidateEvidenceGateway)
					if !ok || evGW == nil {
						writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
						return
					}
					res, eerr := evGW.ListSubscribeCandidateEvidence(r.Context(), subID)
					if eerr != nil {
						writeSubscribeMutationBridgeError(w, eerr)
						return
					}
					if res == nil {
						res = &pluginsdk.SubscribeCandidateEvidenceResponse{SubscribeID: subID, Items: []pluginsdk.SubscribeCandidateEvidenceItem{}}
					}
					cleanItems := make([]pluginsdk.SubscribeCandidateEvidenceItem, 0, len(res.Items))
					for _, it := range res.Items {
						cleanItems = append(cleanItems, pluginsdk.SubscribeCandidateEvidenceItem{
							Title:           sanitizePluginReadText(it.Title),
							Description:     sanitizePluginReadText(it.Description),
							SiteName:        sanitizePluginReadText(it.SiteName),
							Episodes:        append([]int(nil), it.Episodes...),
							BeginSeason:     it.BeginSeason,
							EndSeason:       it.EndSeason,
							SeasonList:      append([]int(nil), it.SeasonList...),
							TotalEpisode:    it.TotalEpisode,
							IsSeasonPack:    it.IsSeasonPack,
							IsCompletedHint: it.IsCompletedHint,
							MatchSource:     strings.TrimSpace(it.MatchSource),
							ResourceSource:  strings.TrimSpace(it.ResourceSource),
							Size:            it.Size,
							Seeders:         it.Seeders,
							PubDate:         strings.TrimSpace(it.PubDate),
							Outcome:         strings.TrimSpace(it.Outcome),
							Reason:          sanitizePluginReadText(it.Reason),
							VersionID:       strings.TrimSpace(it.VersionID),
							ContentVariant:  strings.TrimSpace(it.ContentVariant),
						})
					}
					writeBridgeJSON(w, http.StatusOK, pluginsdk.SubscribeCandidateEvidenceResponse{
						SubscribeID: subID,
						Items:       cleanItems,
						Total:       len(cleanItems),
					})
				})(w, r)
				return
			}
		}

		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未找到对应订阅能力端点"})
	})

	// ==================== #9：下载历史只读脱敏查询 ====================
	mux.HandleFunc("/host/v1/download/history", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		gw := m.caps.DownloadHistory
		if gw == nil {
			if alt, ok := m.caps.DownloadContext.(DownloadHistoryGateway); ok {
				gw = alt
			}
		}
		if gw == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.DownloadHistoryPage{
				Items: []pluginsdk.DownloadHistoryItem{},
				Page:  1,
				Count: 30,
			})
			return
		}
		q := r.URL.Query()
		req := pluginsdk.ListDownloadHistoryRequest{
			Page:         1,
			Count:        30,
			DownloadHash: strings.TrimSpace(q.Get("download_hash")),
			Type:         strings.TrimSpace(q.Get("type")),
		}
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			v, err := strconv.Atoi(rawPage)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			req.Page = v
		}
		if rawCount := strings.TrimSpace(q.Get("count")); rawCount != "" {
			v, err := strconv.Atoi(rawCount)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "count 必须为正整数"})
				return
			}
			if v > 200 {
				v = 200
			}
			req.Count = v
		}
		if rawSubID := strings.TrimSpace(q.Get("subscribe_id")); rawSubID != "" {
			v, err := strconv.ParseInt(rawSubID, 10, 64)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
				return
			}
			req.SubscribeID = v
		}
		if req.DownloadHash != "" && !validDownloadContextHashRe.MatchString(req.DownloadHash) {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "download_hash 格式无效"})
			return
		}
		res, err := gw.ListDownloadHistory(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		if res == nil {
			res = &pluginsdk.DownloadHistoryPage{Items: []pluginsdk.DownloadHistoryItem{}, Page: req.Page, Count: req.Count}
		}
		cleanItems := make([]pluginsdk.DownloadHistoryItem, 0, len(res.Items))
		for _, it := range res.Items {
			cleanNote := SanitizeDownloadHistoryNote(it.Note)
			cleanEpisodeGroup := ResolveDownloadHistoryEpisodeGroup(it.EpisodeGroup, cleanNote)
			cleanMediaSource, cleanMediaID := ResolvePluginMediaIdentity(it.MediaSource, it.MediaID, it.TMDBID, "", 0, 0, "")
			cleanItems = append(cleanItems, pluginsdk.DownloadHistoryItem{
				ID:                 it.ID,
				Type:               strings.TrimSpace(it.Type),
				Title:              sanitizePluginReadText(it.Title),
				Year:               strings.TrimSpace(it.Year),
				TMDBID:             it.TMDBID,
				MediaSource:        cleanMediaSource,
				MediaID:            cleanMediaID,
				Seasons:            strings.TrimSpace(it.Seasons),
				Episodes:           strings.TrimSpace(it.Episodes),
				EpisodeGroup:       cleanEpisodeGroup,
				Downloader:         strings.TrimSpace(it.Downloader),
				DownloadHash:       strings.TrimSpace(it.DownloadHash),
				TorrentName:        sanitizePluginReadText(it.TorrentName),
				TorrentDescription: sanitizePluginReadText(it.TorrentDescription),
				TorrentSite:        sanitizePluginReadText(it.TorrentSite),
				Username:           strings.TrimSpace(it.Username),
				Channel:            strings.TrimSpace(it.Channel),
				Date:               strings.TrimSpace(it.Date),
				SubscribeID:        it.SubscribeID,
				VersionRuleID:      strings.TrimSpace(it.VersionRuleID),
				Note:               cleanNote,
			})
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DownloadHistoryPage{
			Items:   cleanItems,
			Total:   res.Total,
			Page:    res.Page,
			Count:   res.Count,
			HasMore: res.HasMore,
		})
	}))

	// ==================== #9：最近搜索结果严格脱敏只读查询 ====================
	mux.HandleFunc("/host/v1/search/last", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.LastSearch == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.LastSearchResultsResponse{Items: []pluginsdk.LastSearchResultItem{}, Total: 0})
			return
		}
		res, err := m.caps.LastSearch.GetLastSearchResults(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		if res == nil {
			res = &pluginsdk.LastSearchResultsResponse{Items: []pluginsdk.LastSearchResultItem{}}
		}
		cleanItems := make([]pluginsdk.LastSearchResultItem, 0, len(res.Items))
		for _, it := range res.Items {
			cleanItems = append(cleanItems, pluginsdk.LastSearchResultItem{
				SiteName:       sanitizePluginReadText(it.SiteName),
				Title:          sanitizePluginReadText(it.Title),
				Description:    sanitizePluginReadText(it.Description),
				MediaType:      strings.TrimSpace(it.MediaType),
				MediaTitle:     sanitizePluginReadText(it.MediaTitle),
				Year:           strings.TrimSpace(it.Year),
				TMDBID:         it.TMDBID,
				Season:         it.Season,
				SeasonList:     append([]int(nil), it.SeasonList...),
				Episodes:       append([]int(nil), it.Episodes...),
				TotalEpisode:   it.TotalEpisode,
				IsSeasonPack:   it.IsSeasonPack,
				Size:           it.Size,
				Seeders:        it.Seeders,
				Peers:          it.Peers,
				Grabs:          it.Grabs,
				PubDate:        strings.TrimSpace(it.PubDate),
				Resolution:     strings.TrimSpace(it.Resolution),
				VideoCodec:     strings.TrimSpace(it.VideoCodec),
				Effect:         strings.TrimSpace(it.Effect),
				ReleaseGroup:   strings.TrimSpace(it.ReleaseGroup),
				DownloadFactor: it.DownloadFactor,
				UploadFactor:   it.UploadFactor,
				HitAndRun:      it.HitAndRun,
				Labels:         append([]string(nil), it.Labels...),
			})
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.LastSearchResultsResponse{
			Items: cleanItems,
			Total: len(cleanItems),
		})
	}))

	// ==================== #10：高危受控文件/目录删除（独立 storage:delete 权限 + 路径边界 + 审计日志） ====================
	mux.HandleFunc("/host/v1/storage/delete-file", withAuth(pluginsdk.PermStorageDelete, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		m.handleHostStorageDeleteFile(w, r, mp)
	}))

	mux.HandleFunc("/host/v1/storage/delete-dir", withAuth(pluginsdk.PermStorageDelete, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		m.handleHostStorageDeleteDirectory(w, r, mp)
	}))

	// ==================== #469：高危受控本地存储移动（独立 storage:move 权限 + 白名单根目录 + 防覆盖同盘/跨盘原子替换 + 审计日志） ====================
	mux.HandleFunc("/host/v1/storage/move", withAuth(pluginsdk.PermStorageMove, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		m.handleHostStorageMove(w, r, mp)
	}))

	// ==================== #10：整理历史联动删除（transfer:write；删源/目标/关联 STRM 须叠加 storage:delete） ====================
	mux.HandleFunc("/host/v1/transfer/history/delete", withAuth(pluginsdk.PermTransferWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req pluginsdk.DeleteTransferHistoryRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		if req.ID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "id 必须为正整数"})
			return
		}
		// 联动删除源文件、目标文件或关联 STRM 时，必须额外具备独立高危 storage:delete 权限（缺任一权限返回 403）
		if req.DeleteSrc || req.DeleteDest || req.DeleteSTRM {
			if !m.checkExtraPermission(w, r, mp, pluginsdk.PermStorageDelete) {
				return
			}
		}
		deleter, ok := m.caps.TransferHistory.(TransferHistoryDeleter)
		if !ok || deleter == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "整理历史删除网关未配置"})
			return
		}
		// 网关未实现显式安全删除守卫时，遇 delete_src=true 或 delete_strm=true 必须 501 fail-closed，
		// 绝不降级调用可能隐式删种或静默忽略 delete_strm 的旧实现。
		if (req.DeleteSrc || req.DeleteSTRM) && !m.transferHistoryGuardsDelete() {
			writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{
				Success: false,
				Message: "当前整理历史删除网关不支持安全删除守卫（transfer.history_delete_guard.v1），已拒绝带 delete_src/delete_strm 的删除请求",
			})
			return
		}
		pluginID := mp.getManifest().ID
		res, err := deleter.DeleteTransferHistory(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件删除整理历史记录失败", map[string]any{
				"plugin_id":            pluginID,
				"action":               "delete_transfer_history",
				"transfer_id":          req.ID,
				"delete_src":           req.DeleteSrc,
				"delete_dest":          req.DeleteDest,
				"delete_strm":          req.DeleteSTRM,
				"skip_linked_torrents": true,
				"error":                sanitizeBridgeErrorText(err.Error()),
			})
			switch {
			case errors.Is(err, ErrTransferNotFound):
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			case errors.Is(err, ErrStoragePolicyDenied):
				writeBridgePolicyDenied(w, err.Error())
			default:
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			}
			return
		}
		if res == nil {
			res = &pluginsdk.DeleteTransferHistoryResponse{Success: true, ID: req.ID}
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件删除整理历史记录完成", map[string]any{
			"plugin_id":            pluginID,
			"action":               "delete_transfer_history",
			"transfer_id":          req.ID,
			"delete_src":           req.DeleteSrc,
			"delete_dest":          req.DeleteDest,
			"delete_strm":          req.DeleteSTRM,
			"skip_linked_torrents": true,
			"record_deleted":       res.RecordDeleted,
			"src_deleted":          res.SrcDeleted,
			"dest_deleted":         res.DestDeleted,
			"strm_deleted":         res.StrmDeleted,
			"torrents_deleted":     res.TorrentsDeleted,
			"event_emitted":        res.EventEmitted,
			"success":              res.Success,
		})
		writeBridgeJSON(w, http.StatusOK, res)
	}))
}

func (m *Manager) handleHostCreateSubscribe(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
	if m.caps.Subscribes == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
		return
	}
	var req pluginsdk.CreateSubscribeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
		return
	}
	pluginID := mp.getManifest().ID
	if crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway); ok && crud != nil {
		res, err := crud.CreateSubscribe(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控创建订阅失败", map[string]any{
				"plugin_id": pluginID,
				"action":    "create_subscribe",
				"title":     req.Title,
				"error":     sanitizeBridgeErrorText(err.Error()),
			})
			writeSubscribeMutationBridgeError(w, err)
			return
		}
		if res == nil {
			res = &pluginsdk.CreateSubscribeResponse{Success: true}
		} else if res.Subscribe != nil {
			clean := sanitizePluginSubscribeItem(*res.Subscribe)
			cp := *res
			cp.Subscribe = &clean
			res = &cp
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控创建订阅完成", map[string]any{
			"plugin_id":    pluginID,
			"action":       "create_subscribe",
			"subscribe_id": res.SubscribeID,
			"success":      res.Success,
		})
		writeBridgeJSON(w, http.StatusOK, res)
		return
	}

	// 兼容仅实现基础 SubscribeGateway 的测试/旧适配器
	addRes, err := m.caps.Subscribes.AddSubscribe(r.Context(), req)
	if err != nil {
		writeBridgeJSON(w, http.StatusOK, pluginsdk.CreateSubscribeResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
		return
	}
	m.logHost("INFO", "plugin:"+pluginID, "插件受控创建订阅完成", map[string]any{
		"plugin_id":    pluginID,
		"action":       "create_subscribe",
		"subscribe_id": addRes.SubscribeID,
		"success":      addRes.Success,
	})
	writeBridgeJSON(w, http.StatusOK, pluginsdk.CreateSubscribeResponse{
		Success:     addRes.Success,
		SubscribeID: addRes.SubscribeID,
		Message:     addRes.Message,
	})
}

func (m *Manager) handleHostUpdateSubscribe(w http.ResponseWriter, r *http.Request, mp *managedPlugin, subID int64) {
	crud, ok := m.caps.Subscribes.(SubscribeCRUDGateway)
	if !ok || crud == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "读取请求体失败: " + err.Error()})
		return
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体 JSON 解析失败: " + err.Error()})
		return
	}
	pluginID := mp.getManifest().ID
	if rejected := collectProtectedSubscribeUpdateFields(rawMap); len(rejected) > 0 {
		detail := fmt.Sprintf("不允许修改受保护的订阅运行态或归属字段: %s", strings.Join(rejected, ", "))
		m.logHost("WARN", "plugin:"+pluginID, "拦截插件修改受保护订阅字段", map[string]any{
			"plugin_id":       pluginID,
			"action":          "update_subscribe",
			"subscribe_id":    subID,
			"rejected_fields": rejected,
		})
		writeBridgeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success":         false,
			"message":         detail,
			"detail":          detail,
			"rejected_fields": rejected,
		})
		return
	}

	var req pluginsdk.UpdateSubscribeRequest
	if err := json.NewDecoder(bytes.NewReader(rawBody)).Decode(&req); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
		return
	}
	if req.ID > 0 && req.ID != subID {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "路径订阅 ID 与请求体 ID 不一致"})
		return
	}
	req.ID = subID
	if _, exists := rawMap["sites"]; exists {
		req.SitesSet = true
	}
	if _, exists := rawMap["filter_groups"]; exists {
		req.FilterGroupsSet = true
	}
	if _, exists := rawMap["best_version_timeout_days"]; exists {
		req.BestVersionTimeoutDaysSet = true
	}

	res, err := crud.UpdateSubscribe(r.Context(), pluginID, subID, req)
	if err != nil {
		m.logHost("WARN", "plugin:"+pluginID, "插件受控更新订阅失败", map[string]any{
			"plugin_id":    pluginID,
			"action":       "update_subscribe",
			"subscribe_id": subID,
			"error":        sanitizeBridgeErrorText(err.Error()),
		})
		var pfErr *SubscribeProtectedFieldsError
		if errors.As(err, &pfErr) {
			detail := pfErr.Error()
			writeBridgeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"success":         false,
				"message":         detail,
				"detail":          detail,
				"rejected_fields": pfErr.Fields,
			})
			return
		}
		if errors.Is(err, ErrSubscribeProtectedFields) {
			writeBridgeJSON(w, http.StatusUnprocessableEntity, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeSubscribeMutationBridgeError(w, err)
		return
	}
	if res == nil {
		res = &pluginsdk.UpdateSubscribeResponse{Success: true}
	} else if res.Subscribe != nil {
		clean := sanitizePluginSubscribeItem(*res.Subscribe)
		cp := *res
		cp.Subscribe = &clean
		res = &cp
	}
	m.logHost("INFO", "plugin:"+pluginID, "插件受控更新订阅完成", map[string]any{
		"plugin_id":    pluginID,
		"action":       "update_subscribe",
		"subscribe_id": subID,
		"success":      res.Success,
	})
	writeBridgeJSON(w, http.StatusOK, res)
}

func (m *Manager) handleHostGetSubscribeHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mtype := strings.TrimSpace(q.Get("type"))
	rawPage := strings.TrimSpace(q.Get("page"))
	rawCount := strings.TrimSpace(q.Get("count"))
	rawLimit := strings.TrimSpace(q.Get("limit"))

	usePaged := mtype != "" || rawPage != "" || rawCount != ""
	if pageReader, ok := m.caps.Subscribes.(SubscribeHistoryPageReader); ok && pageReader != nil && (usePaged || rawLimit == "") {
		page := 1
		if rawPage != "" {
			v, err := strconv.Atoi(rawPage)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			page = v
		}
		count := 30
		if rawCount != "" {
			v, err := strconv.Atoi(rawCount)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "count 必须为正整数"})
				return
			}
			if v > 500 {
				v = 500
			}
			count = v
		} else if !usePaged {
			count = 200
		}
		res, err := pageReader.ListSubscribeHistoryPage(r.Context(), pluginsdk.ListSubscribeHistoryRequest{
			Type:  mtype,
			Page:  page,
			Count: count,
		})
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		if res == nil {
			res = &pluginsdk.SubscribeHistoryPage{Items: []pluginsdk.SubscribeHistoryItem{}, Page: page, Count: count}
		}
		if res.Items == nil {
			res.Items = []pluginsdk.SubscribeHistoryItem{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
		return
	}

	reader, ok := m.caps.Subscribes.(SubscribeHistoryReader)
	if !ok || reader == nil {
		writeBridgeJSON(w, http.StatusOK, pluginsdk.SubscribeHistoryPage{Items: []pluginsdk.SubscribeHistoryItem{}, Page: 1, Count: 0})
		return
	}
	limit := 200
	if rawLimit != "" {
		v, perr := strconv.Atoi(rawLimit)
		if perr != nil || v <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
			return
		}
		limit = v
	}
	if limit > 500 {
		limit = 500
	}
	items, err := reader.ListSubscribeHistory(r.Context(), limit)
	if err != nil {
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
		return
	}
	if items == nil {
		items = []pluginsdk.SubscribeHistoryItem{}
	}
	writeBridgeJSON(w, http.StatusOK, pluginsdk.SubscribeHistoryPage{
		Items: items,
		Total: len(items),
		Page:  1,
		Count: limit,
	})
}

func (m *Manager) handleHostTransferHistory(w http.ResponseWriter, r *http.Request) {
	if m.caps.TransferHistory == nil {
		writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferHistoryPage{Items: []pluginsdk.TransferHistoryEntry{}})
		return
	}
	q := r.URL.Query()
	rawSubID := strings.TrimSpace(q.Get("subscribe_id"))
	rawHash := strings.TrimSpace(q.Get("download_hash"))
	rawStatus := strings.TrimSpace(q.Get("status"))
	rawTitle := strings.TrimSpace(q.Get("title"))
	rawMediaSource := q.Get("media_source")
	rawMediaID := q.Get("media_id")
	rawTMDBID := q.Get("tmdbid")
	rawType := q.Get("type")
	rawPage := strings.TrimSpace(q.Get("page"))
	rawCount := strings.TrimSpace(q.Get("count"))

	hasIdentityParam := strings.TrimSpace(rawMediaSource) != "" || strings.TrimSpace(rawMediaID) != "" ||
		containsASCIIControlChar(rawMediaSource) || containsASCIIControlChar(rawMediaID)
	hasTMDBParam := strings.TrimSpace(rawTMDBID) != "" || containsASCIIControlChar(rawTMDBID)
	hasTypeParam := strings.TrimSpace(rawType) != "" || containsASCIIControlChar(rawType)

	hasFilter := rawSubID != "" || rawHash != "" || rawStatus != "" || rawTitle != "" ||
		hasIdentityParam || hasTMDBParam || hasTypeParam ||
		rawPage != "" || rawCount != ""
	if hasFilter {
		filterGW, ok := m.caps.TransferHistory.(TransferHistoryFilterGateway)
		if !ok || filterGW == nil {
			writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{Success: false, Message: "当前宿主整理历史网关不支持过滤查询"})
			return
		}
		req := pluginsdk.ListTransferHistoryRequest{
			DownloadHash: rawHash,
			Title:        rawTitle,
			Page:         1,
			Count:        50,
		}
		if rawSubID != "" {
			v, err := strconv.ParseInt(rawSubID, 10, 64)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
				return
			}
			req.SubscribeID = v
		}
		if rawHash != "" && !validDownloadContextHashRe.MatchString(rawHash) {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "download_hash 格式无效"})
			return
		}
		if rawStatus != "" {
			switch strings.ToLower(rawStatus) {
			case "true", "1":
				b := true
				req.Status = &b
			case "false", "0":
				b := false
				req.Status = &b
			default:
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "status 仅支持 true 或 false"})
				return
			}
		}
		if hasIdentityParam {
			normSource, normID, errMsg := parseTransferHistoryFilterMediaIdentity(rawMediaSource, rawMediaID)
			if errMsg != "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: errMsg})
				return
			}
			req.MediaSource = normSource
			req.MediaID = normID
		}
		if hasTMDBParam {
			tmdbID, errMsg := parseTransferHistoryFilterTMDBID(rawTMDBID)
			if errMsg != "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: errMsg})
				return
			}
			req.TMDBID = tmdbID
		}
		if hasTypeParam {
			normType, errMsg := parseTransferHistoryFilterType(rawType)
			if errMsg != "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: errMsg})
				return
			}
			req.Type = normType
		}
		if rawPage != "" {
			v, err := strconv.Atoi(rawPage)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			req.Page = v
		}
		if rawCount != "" {
			v, err := strconv.Atoi(rawCount)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "count 必须为正整数"})
				return
			}
			if v > 200 {
				v = 200
			}
			req.Count = v
		} else if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
			if v, err := strconv.Atoi(rawLimit); err == nil && v > 0 {
				if v > 200 {
					v = 200
				}
				req.Count = v
			}
		}
		if rawSince := strings.TrimSpace(q.Get("since_id")); rawSince != "" {
			v, err := strconv.ParseInt(rawSince, 10, 64)
			if err != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "since_id 必须为非负整数"})
				return
			}
			req.SinceID = v
		}
		res, err := filterGW.ListTransferHistoryFiltered(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		if res == nil {
			res = &pluginsdk.TransferHistoryPage{Items: []pluginsdk.TransferHistoryEntry{}}
		}
		res.Items = sanitizeTransferHistoryEntries(res.Items)
		writeBridgeJSON(w, http.StatusOK, res)
		return
	}

	var sinceID int64
	if rawSince := strings.TrimSpace(q.Get("since_id")); rawSince != "" {
		v, err := strconv.ParseInt(rawSince, 10, 64)
		if err != nil || v < 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "since_id 必须为非负整数"})
			return
		}
		sinceID = v
	}
	limit := 50
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
			return
		}
		if v > 200 {
			v = 200
		}
		limit = v
	}
	items, hasMore, err := m.caps.TransferHistory.ListTransferHistorySince(r.Context(), sinceID, limit)
	if err != nil {
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
		return
	}
	items = sanitizeTransferHistoryEntries(items)
	lastID := sinceID
	for _, it := range items {
		if it.ID > lastID {
			lastID = it.ID
		}
	}
	writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferHistoryPage{
		Items:   items,
		LastID:  lastID,
		HasMore: hasMore,
	})
}

// ---------------- #10：受控存储文件/目录删除安全守卫 ----------------

// validateLocalDeletePath 严格校验本地删除路径：
// 1) 拒绝空路径、NUL、..、非绝对路径、根路径、系统敏感目录及宿主配置/数据库/插件目录；
// 2) 本地允许根目录白名单与 storage/list、storage/read、storage/move 对齐（collectReadableLocalAllowedRoots），
//    覆盖 Directories 本地目录与已启用下载器本地根，并在根收集阶段经 normalizeAllowedLocalRoot 过滤危险根；
// 3) 校验目标（含存在性前预检与 Lstat/EvalSymlinks 后复检）绝不能等于任一允许根目录本身，且必须严格位于至少一个允许根目录内；
// 4) 拒绝符号链接本身（os.Lstat ModeSymlink）及父目录/目标 EvalSymlinks 逃逸。
func (m *Manager) validateLocalDeletePath(ctx context.Context, rawPath string, expectDir bool) (string, os.FileInfo, error) {
	if err := rejectUnsafePath(rawPath); err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrStoragePolicyDenied, err)
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(rawPath))
	if !filepath.IsAbs(cleanTarget) {
		return "", nil, fmt.Errorf("%w: 必须提供绝对路径", ErrStoragePolicyDenied)
	}
	if err := m.isForbiddenLocalStoragePath(cleanTarget); err != nil {
		return "", nil, err
	}

	roots, err := m.collectReadableLocalAllowedRoots(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(roots) == 0 {
		return "", nil, fmt.Errorf("%w: 宿主未配置允许删除的本地下载/媒体/转移根目录", ErrStoragePolicyDenied)
	}

	checkStrictSubpathOfAllowedRoots := func(candidate string) error {
		insideStrictSubpath := false
		for _, root := range roots {
			realRoot, rErr := resolvePathForRootCheck(root, false)
			if rErr != nil {
				continue
			}
			realRoot = filepath.Clean(realRoot)
			if realRoot == "/" {
				continue
			}
			rel, relErr := filepath.Rel(realRoot, candidate)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
				continue
			}
			if rel == "." {
				return fmt.Errorf("%w: 禁止删除已授权根目录本身 %q", ErrStoragePolicyDenied, rawPath)
			}
			insideStrictSubpath = true
		}
		if !insideStrictSubpath {
			return fmt.Errorf("%w: 目标路径 %q 不在已授权下载/媒体/转移根目录的严格子路径范围内", ErrStoragePolicyDenied, rawPath)
		}
		return nil
	}

	// 先按最近已存在祖先/符号链接展开做存在性前白名单与敏感路径预检，
	// 既防止白名单外路径被 404 存在性探测，也在 Lstat 前拦截等于允许根本身及越界路径。
	preResolved, preErr := resolvePathForRootCheck(cleanTarget, false)
	if preErr != nil {
		return "", nil, fmt.Errorf("%w: 解析路径真实位置失败: %v", ErrStoragePolicyDenied, preErr)
	}
	preResolved = filepath.Clean(preResolved)
	if err := m.isForbiddenLocalStoragePath(preResolved); err != nil {
		return "", nil, err
	}
	if err := checkStrictSubpathOfAllowedRoots(preResolved); err != nil {
		return "", nil, err
	}

	// 先对目标本身做 Lstat，严禁跟随符号链接
	linfo, lerr := os.Lstat(cleanTarget)
	if lerr != nil {
		if os.IsNotExist(lerr) {
			return "", nil, fmt.Errorf("%w: %s", ErrStorageNotFound, cleanTarget)
		}
		return "", nil, fmt.Errorf("%w: 无法访问目标路径: %v", ErrStoragePolicyDenied, lerr)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%w: 禁止通过符号链接执行删除操作", ErrStoragePolicyDenied)
	}
	if expectDir && !linfo.IsDir() {
		return "", nil, fmt.Errorf("%w: 目标路径不是目录", ErrStoragePolicyDenied)
	}
	if !expectDir && linfo.IsDir() {
		return "", nil, fmt.Errorf("%w: 目标路径是目录，请使用目录删除接口", ErrStoragePolicyDenied)
	}

	// 对父目录与目标本身执行 EvalSymlinks 防逃逸
	realParent, perr := filepath.EvalSymlinks(filepath.Dir(cleanTarget))
	if perr != nil {
		return "", nil, fmt.Errorf("%w: 解析父目录真实路径失败: %v", ErrStoragePolicyDenied, perr)
	}
	realTarget := filepath.Clean(filepath.Join(realParent, filepath.Base(cleanTarget)))
	if evalTarget, terr := filepath.EvalSymlinks(cleanTarget); terr == nil {
		realTarget = filepath.Clean(evalTarget)
	}
	if err := m.isForbiddenLocalStoragePath(realTarget); err != nil {
		return "", nil, err
	}
	if err := checkStrictSubpathOfAllowedRoots(realTarget); err != nil {
		return "", nil, err
	}

	return realTarget, linfo, nil
}

// validateCloudDeletePath 校验云端删除路径必须落在已授权云盘根目录的严格子路径内（绝不删根）。
func (m *Manager) validateCloudDeletePath(ctx context.Context, storage, rawPath string) (string, error) {
	if err := rejectUnsafePath(rawPath); err != nil {
		return "", fmt.Errorf("%w: %v", ErrStoragePolicyDenied, err)
	}
	trimmed := strings.TrimSpace(rawPath)
	if strings.Contains(trimmed, "\\") || !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: 云端路径必须为以 '/' 开头的绝对路径", ErrStoragePolicyDenied)
	}
	cleanTarget := path.Clean(trimmed)
	if cleanTarget == "/" {
		return "", fmt.Errorf("%w: 禁止删除云端根目录", ErrStoragePolicyDenied)
	}
	cloudRoots, err := m.collectAllowedCloudRoots(ctx, storage, "")
	if err != nil {
		return "", err
	}
	if len(cloudRoots) == 0 {
		return "", fmt.Errorf("%w: 宿主未配置允许删除的云盘目录根", ErrStoragePolicyDenied)
	}
	for _, root := range cloudRoots {
		if root == "/" {
			continue
		}
		if cleanTarget != root && strings.HasPrefix(cleanTarget, root+"/") {
			return cleanTarget, nil
		}
	}
	return "", fmt.Errorf("%w: 云端路径 %q 不在已授权云盘根目录的严格子路径范围内", ErrStoragePolicyDenied, rawPath)
}

func (m *Manager) handleHostStorageDeleteFile(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
	if r.Method != http.MethodPost {
		writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
		return
	}
	var req pluginsdk.DeleteStorageFileRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
		return
	}
	pluginID := mp.getManifest().ID
	storage := normalizeStorageSlug(req.Storage)
	rawPath := strings.TrimSpace(req.Path)

	var (
		validatedPath string
		err           error
	)
	if storage == "local" {
		validatedPath, _, err = m.validateLocalDeletePath(r.Context(), rawPath, false)
	} else {
		validatedPath, err = m.validateCloudDeletePath(r.Context(), storage, rawPath)
	}
	if err != nil {
		m.logHost("WARN", "plugin:"+pluginID, "安全拦截插件删除文件请求", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_file",
			"storage":   storage,
			"path":      rawPath,
			"result":    "blocked",
			"error":     err.Error(),
		})
		switch {
		case errors.Is(err, ErrStorageNotFound):
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		case errors.Is(err, ErrStoragePolicyDenied):
			writeBridgePolicyDenied(w, err.Error())
		default:
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
		}
		return
	}

	if delGW, ok := m.caps.Storage.(StorageDeleteGateway); ok && delGW != nil {
		res, derr := delGW.DeleteFile(r.Context(), storage, validatedPath)
		if derr != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控删除存储文件失败", map[string]any{
				"plugin_id": pluginID,
				"action":    "delete_storage_file",
				"storage":   storage,
				"path":      validatedPath,
				"result":    "error",
				"error":     sanitizeBridgeErrorText(derr.Error()),
			})
			switch {
			case errors.Is(derr, ErrStorageNotFound):
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: derr.Error()})
			case errors.Is(derr, ErrStoragePolicyDenied):
				writeBridgePolicyDenied(w, derr.Error())
			default:
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(derr.Error())})
			}
			return
		}
		if res == nil {
			res = &pluginsdk.StorageDeleteResponse{Success: true, Deleted: true, Storage: storage, Path: validatedPath}
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控删除存储文件完成", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_file",
			"storage":   storage,
			"path":      validatedPath,
			"result":    "deleted",
		})
		writeBridgeJSON(w, http.StatusOK, res)
		return
	}

	if storage != "local" {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "云端存储删除网关未配置"})
		return
	}
	if err := os.Remove(validatedPath); err != nil {
		m.logHost("WARN", "plugin:"+pluginID, "插件受控删除本地文件失败", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_file",
			"storage":   storage,
			"path":      validatedPath,
			"result":    "error",
			"error":     err.Error(),
		})
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		return
	}
	m.logHost("INFO", "plugin:"+pluginID, "插件受控删除本地文件完成", map[string]any{
		"plugin_id": pluginID,
		"action":    "delete_storage_file",
		"storage":   storage,
		"path":      validatedPath,
		"result":    "deleted",
	})
	writeBridgeJSON(w, http.StatusOK, pluginsdk.StorageDeleteResponse{
		Success: true,
		Deleted: true,
		Storage: storage,
		Path:    validatedPath,
		Message: "已安全删除文件",
	})
}

func (m *Manager) handleHostStorageDeleteDirectory(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
	if r.Method != http.MethodPost {
		writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
		return
	}
	var req pluginsdk.DeleteStorageDirectoryRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
		return
	}
	pluginID := mp.getManifest().ID
	storage := normalizeStorageSlug(req.Storage)
	rawPath := strings.TrimSpace(req.Path)

	var (
		validatedPath string
		err           error
	)
	if storage == "local" {
		validatedPath, _, err = m.validateLocalDeletePath(r.Context(), rawPath, true)
	} else {
		validatedPath, err = m.validateCloudDeletePath(r.Context(), storage, rawPath)
	}
	if err != nil {
		m.logHost("WARN", "plugin:"+pluginID, "安全拦截插件删除目录请求", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_dir",
			"storage":   storage,
			"path":      rawPath,
			"recursive": req.Recursive,
			"result":    "blocked",
			"error":     err.Error(),
		})
		switch {
		case errors.Is(err, ErrStorageNotFound):
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		case errors.Is(err, ErrStoragePolicyDenied):
			writeBridgePolicyDenied(w, err.Error())
		default:
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
		}
		return
	}

	// 递归删除必须携带匹配的二次确认令牌（兼容基于请求路径或规范化真实路径生成的令牌）
	if req.Recursive {
		tok := strings.TrimSpace(req.ConfirmToken)
		expectedRaw := pluginsdk.BuildStorageDeleteConfirmToken(storage, rawPath)
		expectedReal := pluginsdk.BuildStorageDeleteConfirmToken(storage, validatedPath)
		if tok == "" || (tok != expectedRaw && tok != expectedReal) {
			m.logHost("WARN", "plugin:"+pluginID, "拦截缺少或无效 confirm_token 的目录递归删除请求", map[string]any{
				"plugin_id": pluginID,
				"action":    "delete_storage_dir",
				"storage":   storage,
				"path":      validatedPath,
				"recursive": true,
				"result":    "blocked_confirm_token",
			})
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "目录递归删除必须提供匹配的 confirm_token（请使用 pluginsdk.BuildStorageDeleteConfirmToken 生成）",
			})
			return
		}
	} else if storage == "local" {
		entries, rerr := os.ReadDir(validatedPath)
		if rerr != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: rerr.Error()})
			return
		}
		if len(entries) > 0 {
			m.logHost("WARN", "plugin:"+pluginID, "拦截非空目录的非递归删除请求", map[string]any{
				"plugin_id": pluginID,
				"action":    "delete_storage_dir",
				"storage":   storage,
				"path":      validatedPath,
				"recursive": false,
				"result":    "blocked_non_empty",
			})
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "目标目录非空，删除非空目录必须显式设置 recursive=true 并提供匹配的 confirm_token",
			})
			return
		}
	}

	if delGW, ok := m.caps.Storage.(StorageDeleteGateway); ok && delGW != nil {
		res, derr := delGW.DeleteDirectory(r.Context(), storage, validatedPath, req.Recursive)
		if derr != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控删除存储目录失败", map[string]any{
				"plugin_id": pluginID,
				"action":    "delete_storage_dir",
				"storage":   storage,
				"path":      validatedPath,
				"recursive": req.Recursive,
				"result":    "error",
				"error":     sanitizeBridgeErrorText(derr.Error()),
			})
			switch {
			case errors.Is(derr, ErrStorageNotFound):
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: derr.Error()})
			case errors.Is(derr, ErrStoragePolicyDenied):
				writeBridgePolicyDenied(w, derr.Error())
			default:
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(derr.Error())})
			}
			return
		}
		if res == nil {
			res = &pluginsdk.StorageDeleteResponse{Success: true, Deleted: true, Storage: storage, Path: validatedPath}
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控删除存储目录完成", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_dir",
			"storage":   storage,
			"path":      validatedPath,
			"recursive": req.Recursive,
			"result":    "deleted",
		})
		writeBridgeJSON(w, http.StatusOK, res)
		return
	}

	if storage != "local" {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "云端存储删除网关未配置"})
		return
	}
	var rmErr error
	if req.Recursive {
		rmErr = os.RemoveAll(validatedPath)
	} else {
		rmErr = os.Remove(validatedPath)
	}
	if rmErr != nil {
		m.logHost("WARN", "plugin:"+pluginID, "插件受控删除本地目录失败", map[string]any{
			"plugin_id": pluginID,
			"action":    "delete_storage_dir",
			"storage":   storage,
			"path":      validatedPath,
			"recursive": req.Recursive,
			"result":    "error",
			"error":     rmErr.Error(),
		})
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: rmErr.Error()})
		return
	}
	m.logHost("INFO", "plugin:"+pluginID, "插件受控删除本地目录完成", map[string]any{
		"plugin_id": pluginID,
		"action":    "delete_storage_dir",
		"storage":   storage,
		"path":      validatedPath,
		"recursive": req.Recursive,
		"result":    "deleted",
	})
	writeBridgeJSON(w, http.StatusOK, pluginsdk.StorageDeleteResponse{
		Success: true,
		Deleted: true,
		Storage: storage,
		Path:    validatedPath,
		Message: "已安全删除目录",
	})
}
