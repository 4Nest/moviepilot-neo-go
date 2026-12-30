package pluginhost

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	mediaServerLibraryItemsDefaultLimit = 50
	mediaServerLibraryItemsMaxLimit     = 200
	mediaServerItemImageMaxWidth        = 4096
	mediaServerMultipartOverheadBytes   = 1 << 20 // 为 multipart 边界与头部预留 1 MiB
)

var (
	reSafeMediaServerItemID   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reSafeMediaServerImageTag = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

	allowedMediaServerIncludeTypes = map[string]string{
		"movie":      "Movie",
		"series":     "Series",
		"boxset":     "BoxSet",
		"musicalbum": "MusicAlbum",
		"musicvideo": "MusicVideo",
		"video":      "Video",
		"playlist":   "Playlist",
	}

	allowedMediaServerImageExtToMIME = map[string]string{
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".png":  "image/png",
		".webp": "image/webp",
		".gif":  "image/gif",
	}
)

type bridgeAuthMiddleware func(requiredPerm string, handler func(w http.ResponseWriter, r *http.Request, mp *managedPlugin)) http.HandlerFunc

// registerMediaServerLibraryBridgeRoutes 注册 Issue #591 媒体服务器媒体库素材读取与库主封面上传 5 个受控桥接端点：
//   - GET  /host/v1/mediaserver/servers                                           (mediaserver:read)
//   - GET  /host/v1/mediaserver/servers/{server}/libraries                        (mediaserver:read)
//   - GET  /host/v1/mediaserver/servers/{server}/libraries/{library}/items        (mediaserver:read)
//   - GET  /host/v1/mediaserver/servers/{server}/items/{item}/image               (mediaserver:read)
//   - POST /host/v1/mediaserver/servers/{server}/libraries/{library}/primary-image (mediaserver:write)
func (m *Manager) registerMediaServerLibraryBridgeRoutes(mux *http.ServeMux, withAuth bridgeAuthMiddleware) {
	mux.HandleFunc("/host/v1/mediaserver/servers", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaServerLibrary == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
			return
		}
		servers, err := m.caps.MediaServerLibrary.ListMediaServers(r.Context())
		if err != nil {
			writeMediaServerLibraryBridgeError(w, err, "获取媒体服务器列表失败")
			return
		}
		if servers == nil {
			servers = []pluginsdk.MediaServerSummary{}
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": servers})
	}))

	mux.HandleFunc("/host/v1/mediaserver/servers/", withAuth("", func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		m.dispatchMediaServerLibrarySubroute(w, r, mp)
	}))
}

func (m *Manager) requireBridgePermission(w http.ResponseWriter, r *http.Request, mp *managedPlugin, requiredPerm string) bool {
	if requiredPerm == "" {
		return true
	}
	manifest := mp.getManifest()
	if !manifest.HasPermission(requiredPerm) {
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未声明权限的能力调用", map[string]any{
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
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获用户授权的能力调用（待授权）", map[string]any{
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

func (m *Manager) dispatchMediaServerLibrarySubroute(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
	const prefix = "/host/v1/mediaserver/servers/"
	rawEscaped := r.URL.EscapedPath()
	if !strings.HasPrefix(rawEscaped, prefix) {
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/mediaserver/servers/{server}/..."})
		return
	}
	rest := strings.TrimPrefix(rawEscaped, prefix)
	if rest == "" {
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/mediaserver/servers/{server}/..."})
		return
	}
	rawParts := strings.Split(rest, "/")
	if len(rawParts) == 0 {
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/mediaserver/servers/{server}/..."})
		return
	}

	// 1. 识别动作路由并先执行权限守卫（绝不让未授权插件在 403 前探测到 400/404）
	lastSeg := rawParts[len(rawParts)-1]
	switch {
	case len(rawParts) == 2 && rawParts[1] == "libraries":
		if !m.requireBridgePermission(w, r, mp, pluginsdk.PermMediaServerRead) {
			return
		}
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		server, ok := decodeSafeMediaServerSegment(rawParts[0])
		if !ok {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体服务器标识"})
			return
		}
		m.handleHostMediaServerLibraries(w, r, server)
		return

	case len(rawParts) >= 4 && rawParts[1] == "libraries" && lastSeg == "items":
		if !m.requireBridgePermission(w, r, mp, pluginsdk.PermMediaServerRead) {
			return
		}
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if len(rawParts) != 4 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体库 ID"})
			return
		}
		server, ok := decodeSafeMediaServerSegment(rawParts[0])
		if !ok {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体服务器标识"})
			return
		}
		libraryID, ok := decodeSafeMediaServerItemID(rawParts[2])
		if !ok {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体库 ID"})
			return
		}
		m.handleHostMediaServerLibraryItems(w, r, server, libraryID)
		return

	case len(rawParts) >= 4 && rawParts[1] == "items" && lastSeg == "image":
		if !m.requireBridgePermission(w, r, mp, pluginsdk.PermMediaServerRead) {
			return
		}
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if len(rawParts) != 4 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体条目 ID"})
			return
		}
		server, ok := decodeSafeMediaServerSegment(rawParts[0])
		if !ok {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体服务器标识"})
			return
		}
		itemID, ok := decodeSafeMediaServerItemID(rawParts[2])
		if !ok {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体条目 ID"})
			return
		}
		m.handleHostMediaServerItemImage(w, r, server, itemID)
		return

	case len(rawParts) >= 4 && rawParts[1] == "libraries" && lastSeg == "primary-image":
		if !m.requireBridgePermission(w, r, mp, pluginsdk.PermMediaServerWrite) {
			return
		}
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		pluginID := mp.getManifest().ID
		if len(rawParts) != 4 {
			m.auditLibraryPrimaryImage(pluginID, "", "", "", 0, "rejected", "invalid_library_id")
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体库 ID"})
			return
		}
		server, ok := decodeSafeMediaServerSegment(rawParts[0])
		if !ok {
			m.auditLibraryPrimaryImage(pluginID, "", "", "", 0, "rejected", "invalid_server")
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体服务器标识"})
			return
		}
		libraryID, ok := decodeSafeMediaServerItemID(rawParts[2])
		if !ok {
			m.auditLibraryPrimaryImage(pluginID, server, "", "", 0, "rejected", "invalid_library_id")
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的媒体库 ID"})
			return
		}
		m.handleHostMediaServerLibraryPrimaryImage(w, r, pluginID, server, libraryID)
		return

	default:
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{
			Success: false,
			Message: "路径格式应为 /host/v1/mediaserver/servers/{server}/libraries|libraries/{library}/items|items/{item}/image|libraries/{library}/primary-image",
		})
	}
}

func (m *Manager) handleHostMediaServerLibraries(w http.ResponseWriter, r *http.Request, server string) {
	if m.caps.MediaServerLibrary == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
		return
	}
	items, err := m.caps.MediaServerLibrary.ListMediaServerLibraries(r.Context(), server)
	if err != nil {
		writeMediaServerLibraryBridgeError(w, err, "获取媒体库列表失败")
		return
	}
	if items == nil {
		items = []pluginsdk.MediaServerLibrary{}
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Manager) handleHostMediaServerLibraryItems(w http.ResponseWriter, r *http.Request, server, libraryID string) {
	if m.caps.MediaServerLibrary == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
		return
	}
	q := r.URL.Query()

	start := 0
	if rawStart := strings.TrimSpace(q.Get("start")); rawStart != "" {
		v, err := strconv.Atoi(rawStart)
		if err != nil || v < 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "start 必须为非负整数"})
			return
		}
		start = v
	}

	limit := mediaServerLibraryItemsDefaultLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v < 1 || v > mediaServerLibraryItemsMaxLimit {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("limit 必须为 1..%d 之间的整数", mediaServerLibraryItemsMaxLimit),
			})
			return
		}
		limit = v
	}

	var includeTypes []string
	if rawTypes := strings.TrimSpace(q.Get("include_types")); rawTypes != "" {
		seen := make(map[string]struct{})
		for _, tok := range strings.Split(rawTypes, ",") {
			s := strings.TrimSpace(tok)
			if s == "" {
				continue
			}
			canon, ok := allowedMediaServerIncludeTypes[strings.ToLower(s)]
			if !ok {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
					Success: false,
					Message: "include_types 包含不支持的条目类型",
				})
				return
			}
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			includeTypes = append(includeTypes, canon)
		}
	}

	// sort_by 支持 Random|DateCreated|PremiereDate；不支持的值显式忽略并在响应 sort_by 标注实际排序（""）
	sortBy := normalizeBridgeLibrarySortBy(q.Get("sort_by"))

	res, err := m.caps.MediaServerLibrary.ListMediaServerLibraryItems(r.Context(), server, libraryID, pluginsdk.MediaServerLibraryItemsQuery{
		Start:        start,
		Limit:        limit,
		IncludeTypes: includeTypes,
		SortBy:       sortBy,
	})
	if err != nil {
		writeMediaServerLibraryBridgeError(w, err, "获取媒体库条目列表失败")
		return
	}
	if res == nil {
		res = &pluginsdk.MediaServerLibraryItemsResponse{
			LibraryID: libraryID,
			SortBy:    sortBy,
			Items:     []pluginsdk.MediaServerLibraryItem{},
		}
	}
	if res.Items == nil {
		res.Items = []pluginsdk.MediaServerLibraryItem{}
	}
	writeBridgeJSON(w, http.StatusOK, res)
}

func (m *Manager) handleHostMediaServerItemImage(w http.ResponseWriter, r *http.Request, server, itemID string) {
	if m.caps.MediaServerLibrary == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
		return
	}
	q := r.URL.Query()

	imgType := "Primary"
	if rawType := strings.TrimSpace(q.Get("type")); rawType != "" {
		switch strings.ToLower(rawType) {
		case "primary":
			imgType = "Primary"
		case "backdrop":
			imgType = "Backdrop"
		case "thumb":
			imgType = "Thumb"
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "type 仅支持 Primary、Backdrop 或 Thumb",
			})
			return
		}
	}

	tag := strings.TrimSpace(q.Get("tag"))
	if tag != "" && !isSafeMediaServerImageTag(tag) {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
			Success: false,
			Message: "非法的图片 tag 参数",
		})
		return
	}

	maxWidth := 0
	if rawWidth := strings.TrimSpace(q.Get("max_width")); rawWidth != "" {
		v, err := strconv.Atoi(rawWidth)
		if err != nil || v < 0 || v > mediaServerItemImageMaxWidth {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("max_width 必须为 0..%d 之间的整数", mediaServerItemImageMaxWidth),
			})
			return
		}
		maxWidth = v
	}

	data, contentType, err := m.caps.MediaServerLibrary.FetchMediaServerItemImage(r.Context(), server, itemID, pluginsdk.MediaServerItemImageQuery{
		Type:     imgType,
		Tag:      tag,
		MaxWidth: maxWidth,
	})
	if err != nil {
		writeMediaServerLibraryBridgeError(w, err, "获取媒体条目图片失败")
		return
	}
	if int64(len(data)) > pluginsdk.MaxMediaServerItemImageBytes {
		writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{
			Success: false,
			Code:    pluginsdk.HostErrorCodeResponseTooLarge,
			Message: "媒体服务器图片响应体超过 8 MiB 上限",
		})
		return
	}
	safeCT, valid := validateBridgeRasterImage(data, contentType, true)
	if !valid {
		writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{
			Success: false,
			Message: "上游返回非安全位图图片响应",
		})
		return
	}

	w.Header().Set("Content-Type", safeCT)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *Manager) handleHostMediaServerLibraryPrimaryImage(w http.ResponseWriter, r *http.Request, pluginID, server, libraryID string) {
	writer, ok := m.caps.MediaServerLibrary.(MediaServerLibraryArtworkWriter)
	if !ok || writer == nil {
		m.auditLibraryPrimaryImage(pluginID, server, libraryID, "", 0, "error", "gateway_unavailable")
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
		return
	}

	data, safeCT, httpStatus, reason, msg := readLibraryPrimaryImageUpload(w, r)
	if httpStatus != 0 {
		m.auditLibraryPrimaryImage(pluginID, server, libraryID, safeCT, int64(len(data)), "rejected", reason)
		writeBridgeJSON(w, httpStatus, pluginsdk.APIResponse{Success: false, Message: msg})
		return
	}

	if err := writer.SetMediaServerLibraryPrimaryImage(r.Context(), server, libraryID, data, safeCT); err != nil {
		// 上传路由中即使底层实现返回读图超限哨兵，也统一归并为上传超限（HTTP 413，不带 response_too_large）
		if errors.Is(err, ErrMediaServerImageTooLarge) {
			err = ErrMediaServerPrimaryImageTooLarge
		}
		errStatus, errReason := classifyMediaServerLibraryErrorForAudit(err)
		m.auditLibraryPrimaryImage(pluginID, server, libraryID, safeCT, int64(len(data)), errStatus, errReason)
		writeMediaServerLibraryBridgeError(w, err, "更新媒体库主封面失败")
		return
	}

	m.auditLibraryPrimaryImage(pluginID, server, libraryID, safeCT, int64(len(data)), "ok", "")
	writeBridgeJSON(w, http.StatusOK, pluginsdk.SetMediaServerLibraryPrimaryImageResponse{
		Success:     true,
		Server:      server,
		LibraryID:   libraryID,
		ContentType: safeCT,
		SizeBytes:   int64(len(data)),
		Message:     "媒体库主封面已更新",
	})
}

func (m *Manager) auditLibraryPrimaryImage(pluginID, server, libraryID, contentType string, sizeBytes int64, result, reason string) {
	level := "INFO"
	msg := "插件更新媒体库主封面完成"
	if result != "ok" {
		level = "WARN"
		msg = "插件更新媒体库主封面失败或被拒绝"
	}
	fields := map[string]any{
		"plugin_id":    strings.TrimSpace(pluginID),
		"server":       strings.TrimSpace(server),
		"library":      strings.TrimSpace(libraryID),
		"content_type": strings.TrimSpace(contentType),
		"size_bytes":   sizeBytes,
		"result":       result,
	}
	if reason != "" {
		fields["reason"] = reason
	}
	m.logHost(level, "plugin:"+strings.TrimSpace(pluginID), msg, fields)
}

func readLibraryPrimaryImageUpload(w http.ResponseWriter, r *http.Request) (data []byte, contentType string, errStatus int, auditReason string, errMsg string) {
	rawCT := strings.TrimSpace(r.Header.Get("Content-Type"))
	if rawCT == "" {
		return nil, "", http.StatusBadRequest, "missing_content_type", "缺少 Content-Type 请求头，仅支持 image/jpeg|image/png|image/webp|image/gif 或 multipart/form-data"
	}
	mediaType, _, err := mime.ParseMediaType(rawCT)
	if err != nil {
		return nil, "", http.StatusBadRequest, "invalid_content_type", "无效的 Content-Type 请求头"
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	if mediaType == "multipart/form-data" {
		return readLibraryPrimaryImageMultipart(w, r)
	}

	normDecl, allowed := normalizeBridgeRasterMIME(mediaType)
	if !allowed {
		return nil, mediaType, http.StatusBadRequest, "unsupported_content_type", "不支持的图片类型，仅允许 image/jpeg、image/png、image/webp 或 image/gif"
	}
	if r.ContentLength > pluginsdk.MaxMediaServerLibraryPrimaryImageBytes {
		return nil, normDecl, http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
	}
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, pluginsdk.MaxMediaServerLibraryPrimaryImageBytes+1))
	if readErr != nil {
		return nil, normDecl, http.StatusBadRequest, "read_body_failed", "读取封面图片请求体失败"
	}
	if int64(len(raw)) > pluginsdk.MaxMediaServerLibraryPrimaryImageBytes {
		return nil, normDecl, http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
	}
	if len(raw) == 0 {
		return nil, normDecl, http.StatusBadRequest, "empty_body", "封面图片内容不能为空"
	}
	safeCT, ok := validateBridgeRasterImage(raw, normDecl, true)
	if !ok {
		return nil, normDecl, http.StatusBadRequest, "magic_mismatch", "图片内容魔数与声明的 Content-Type 不匹配或非受支持位图格式"
	}
	return raw, safeCT, 0, "", ""
}

func readLibraryPrimaryImageMultipart(w http.ResponseWriter, r *http.Request) (data []byte, contentType string, errStatus int, auditReason string, errMsg string) {
	maxTotal := pluginsdk.MaxMediaServerLibraryPrimaryImageBytes + mediaServerMultipartOverheadBytes
	if r.ContentLength > maxTotal {
		return nil, "", http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTotal)
	mr, err := r.MultipartReader()
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, "", http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
		}
		return nil, "", http.StatusBadRequest, "invalid_multipart", "解析 multipart/form-data 表单失败"
	}

	var (
		found        bool
		raw          []byte
		partCT       string
		partFilename string
	)
	for {
		part, perr := mr.NextPart()
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(perr, &maxErr) {
				return nil, "", http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
			}
			return nil, "", http.StatusBadRequest, "invalid_multipart", "读取 multipart/form-data 表单失败"
		}
		fieldName := strings.ToLower(strings.TrimSpace(part.FormName()))
		if fieldName != "file" && fieldName != "image" {
			_ = part.Close()
			continue
		}
		partCT = strings.TrimSpace(part.Header.Get("Content-Type"))
		partFilename = strings.TrimSpace(part.FileName())
		b, rerr := io.ReadAll(io.LimitReader(part, pluginsdk.MaxMediaServerLibraryPrimaryImageBytes+1))
		_ = part.Close()
		if rerr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(rerr, &maxErr) {
				return nil, "", http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
			}
			return nil, "", http.StatusBadRequest, "read_multipart_failed", "读取封面图片文件字段失败"
		}
		if int64(len(b)) > pluginsdk.MaxMediaServerLibraryPrimaryImageBytes {
			return nil, partCT, http.StatusRequestEntityTooLarge, "payload_too_large", "封面图片体积超过 20 MiB 上限"
		}
		found = true
		raw = b
		break
	}
	if !found {
		return nil, "", http.StatusBadRequest, "missing_file_field", "multipart 表单缺少 file 或 image 图片字段"
	}
	if len(raw) == 0 {
		return nil, partCT, http.StatusBadRequest, "empty_body", "封面图片内容不能为空"
	}

	// 检测真实字节魔数（仅允许 JPEG/PNG/WebP/GIF）
	detected, ok := detectBridgeRasterImageMIME(raw)
	if !ok {
		return nil, partCT, http.StatusBadRequest, "unsupported_image_magic", "图片内容非受支持的 JPEG/PNG/WebP/GIF 位图格式"
	}

	// 若 part 显式声明了非 application/octet-stream 的 Content-Type，必须属于白名单且与魔数一致
	if partCT != "" {
		parsedPartCT, _, perr := mime.ParseMediaType(partCT)
		if perr != nil {
			return nil, partCT, http.StatusBadRequest, "invalid_part_content_type", "multipart 文件字段 Content-Type 无效"
		}
		parsedPartCT = strings.ToLower(strings.TrimSpace(parsedPartCT))
		if parsedPartCT != "" && parsedPartCT != "application/octet-stream" {
			normDecl, allowed := normalizeBridgeRasterMIME(parsedPartCT)
			if !allowed || normDecl != detected {
				return nil, parsedPartCT, http.StatusBadRequest, "magic_mismatch", "图片内容魔数与声明的 Content-Type 不匹配或非受支持位图格式"
			}
		}
	}

	// 若上传文件名携带扩展名，校验扩展名属于白名单且与真实字节魔数一致，防止伪造扩展名绕过
	if partFilename != "" {
		if ext := strings.ToLower(strings.TrimSpace(filepath.Ext(partFilename))); ext != "" {
			expectedMIME, allowedExt := allowedMediaServerImageExtToMIME[ext]
			if !allowedExt || expectedMIME != detected {
				return nil, detected, http.StatusBadRequest, "extension_mismatch", "图片文件扩展名不被允许或与实际图片格式不匹配"
			}
		}
	}

	return raw, detected, 0, "", ""
}

func writeMediaServerLibraryBridgeError(w http.ResponseWriter, err error, fallbackMsg string) {
	switch {
	case errors.Is(err, ErrMediaServerBadRequest):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerBadRequest.Error()})
	case errors.Is(err, ErrMediaServerDisabled):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerDisabled.Error()})
	case errors.Is(err, ErrMediaServerUnsupported):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnsupported.Error()})
	case errors.Is(err, ErrMediaServerNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerNotFound.Error()})
	case errors.Is(err, ErrMediaServerPrimaryImageTooLarge):
		writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
			Success: false,
			Message: ErrMediaServerPrimaryImageTooLarge.Error(),
		})
	case errors.Is(err, ErrMediaServerImageTooLarge):
		writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{
			Success: false,
			Code:    pluginsdk.HostErrorCodeResponseTooLarge,
			Message: "媒体服务器图片响应体超过 8 MiB 上限",
		})
	case errors.Is(err, ErrMediaServerUnavailable):
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaServerUnavailable.Error()})
	default:
		msg := strings.TrimSpace(fallbackMsg)
		if msg == "" {
			msg = ErrMediaServerUpstream.Error()
		}
		var upstreamStatusErr *MediaServerUpstreamStatusError
		if errors.As(err, &upstreamStatusErr) && upstreamStatusErr != nil && upstreamStatusErr.StatusCode >= 100 && upstreamStatusErr.StatusCode <= 599 {
			msg = fmt.Sprintf("%s（媒体服务器返回 HTTP %d）", msg, upstreamStatusErr.StatusCode)
		}
		writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: msg})
	}
}

func classifyMediaServerLibraryErrorForAudit(err error) (result, reason string) {
	switch {
	case errors.Is(err, ErrMediaServerBadRequest):
		return "rejected", "bad_request"
	case errors.Is(err, ErrMediaServerDisabled):
		return "rejected", "server_disabled"
	case errors.Is(err, ErrMediaServerUnsupported):
		return "rejected", "server_unsupported"
	case errors.Is(err, ErrMediaServerNotFound):
		return "rejected", "not_found"
	case errors.Is(err, ErrMediaServerPrimaryImageTooLarge):
		return "rejected", "payload_too_large"
	case errors.Is(err, ErrMediaServerImageTooLarge):
		return "rejected", "image_too_large"
	case errors.Is(err, ErrMediaServerUnavailable):
		return "error", "gateway_unavailable"
	default:
		var upstreamStatusErr *MediaServerUpstreamStatusError
		if errors.As(err, &upstreamStatusErr) && upstreamStatusErr != nil && upstreamStatusErr.StatusCode >= 100 && upstreamStatusErr.StatusCode <= 599 {
			return "error", fmt.Sprintf("upstream_http_%d", upstreamStatusErr.StatusCode)
		}
		return "error", "upstream_error"
	}
}

func decodeSafeMediaServerSegment(rawEscaped string) (string, bool) {
	if rawEscaped == "" {
		return "", false
	}
	lower := strings.ToLower(rawEscaped)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return "", false
	}
	decoded, err := url.PathUnescape(rawEscaped)
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(decoded)
	if s == "" || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '?' || c == '#' {
			return "", false
		}
	}
	return s, true
}

func decodeSafeMediaServerItemID(rawEscaped string) (string, bool) {
	s, ok := decodeSafeMediaServerSegment(rawEscaped)
	if !ok {
		return "", false
	}
	if !reSafeMediaServerItemID.MatchString(s) {
		return "", false
	}
	return s, true
}

func isSafeMediaServerImageTag(tag string) bool {
	s := strings.TrimSpace(tag)
	if s == "" || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	return reSafeMediaServerImageTag.MatchString(s)
}

func normalizeBridgeLibrarySortBy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "random":
		return "Random"
	case "datecreated":
		return "DateCreated"
	case "premieredate":
		return "PremiereDate"
	default:
		return ""
	}
}

func normalizeBridgeRasterMIME(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return strings.ToLower(strings.TrimSpace(mediaType)), true
	default:
		return "", false
	}
}

func detectBridgeRasterImageMIME(data []byte) (string, bool) {
	if len(data) < 3 {
		return "", false
	}
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg", true
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}) {
		return "image/png", true
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "image/gif", true
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	return "", false
}

func validateBridgeRasterImage(data []byte, declaredContentType string, requireDeclared bool) (string, bool) {
	detected, ok := detectBridgeRasterImageMIME(data)
	if !ok {
		return "", false
	}
	decl := strings.TrimSpace(declaredContentType)
	if decl == "" {
		if requireDeclared {
			return "", false
		}
		return detected, true
	}
	normDecl, validDecl := normalizeBridgeRasterMIME(decl)
	if !validDecl || normDecl != detected {
		return "", false
	}
	return detected, true
}
