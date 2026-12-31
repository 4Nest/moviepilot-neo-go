package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// DirectoryPickerScopeConfiguredRoots 是社区 iframe Bridge v2 pickDirectory 唯一允许的作用域。
// 严禁开放 host_local 等任意宿主机浏览作用域，确保沙箱边界与 /host/v1/storage/list 白名单严格一致。
const DirectoryPickerScopeConfiguredRoots = "configured_roots"

// PluginDirectoryPickerRoot 描述受限白名单作用域下允许插件浏览的单个授权根目录。
type PluginDirectoryPickerRoot struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Storage string `json:"storage"`
}

// PluginDirectoryPickerEntry 描述宿主目录选择器返回给前端 StoragePathPickerDialog 的只读目录项。
type PluginDirectoryPickerEntry struct {
	Storage string `json:"storage"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	FileID  string `json:"fileid,omitempty"`
	IsRoot  bool   `json:"is_root,omitempty"`
}

// PluginDirectoryPickerListRequest 描述宿主后端列举受限目录选择器内容的入参。
type PluginDirectoryPickerListRequest struct {
	PluginID string `json:"plugin_id"`
	Storage  string `json:"storage,omitempty"`
	Scope    string `json:"scope,omitempty"`
	Path     string `json:"path,omitempty"`
}

// PluginDirectoryPickerListResponse 描述宿主后端返回的受限目录列表与授权根目录元数据。
type PluginDirectoryPickerListResponse struct {
	PluginID string                       `json:"plugin_id"`
	Storage  string                       `json:"storage"`
	Scope    string                       `json:"scope"`
	Path     string                       `json:"path"`
	Roots    []PluginDirectoryPickerRoot  `json:"roots"`
	Entries  []PluginDirectoryPickerEntry `json:"entries"`
}

// PluginDirectoryPickerConfirmRequest 描述用户确认选择目录后的宿主后端裁决入参。
type PluginDirectoryPickerConfirmRequest struct {
	PluginID string `json:"plugin_id"`
	Storage  string `json:"storage,omitempty"`
	Scope    string `json:"scope,omitempty"`
	Path     string `json:"path"`
}

// PluginDirectoryPickerConfirmResponse 描述后端校验通过并记录审计日志后的最终目录选择结果。
type PluginDirectoryPickerConfirmResponse struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
	Scope   string `json:"scope"`
}

func normalizeDirectoryPickerScope(raw string) (string, error) {
	scope := strings.TrimSpace(raw)
	if scope == "" {
		return DirectoryPickerScopeConfiguredRoots, nil
	}
	if scope != DirectoryPickerScopeConfiguredRoots {
		return "", fmt.Errorf("%w: 不支持的目录选择器作用域 %q（仅允许 %s）", ErrDirectoryPickerPolicyDenied, scope, DirectoryPickerScopeConfiguredRoots)
	}
	return scope, nil
}

func normalizeDirectoryPickerStorage(raw string) (string, error) {
	slug := normalizeStorageSlug(raw)
	switch slug {
	case "local", "u115", "u139", "guangya", "gdrive":
		return slug, nil
	case "strm":
		return "", fmt.Errorf("%w: 不支持 storage=strm，本地 STRM 目录已纳入 storage=local 范围", ErrDirectoryPickerBadRequest)
	default:
		return "", fmt.Errorf("%w: 不支持的存储类型 %q", ErrDirectoryPickerBadRequest, strings.TrimSpace(raw))
	}
}

func sanitizePickerAuditPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 512 {
		trimmed = trimmed[:512]
	}
	return trimmed
}

func (m *Manager) authorizeDirectoryPickerPlugin(pluginID, actor, action, storage, scope, reqPath string) (string, error) {
	cleanID := strings.TrimSpace(pluginID)
	if err := ValidatePluginID(cleanID); err != nil {
		return "", fmt.Errorf("%w: plugin_id 无效", ErrDirectoryPickerBadRequest)
	}
	mp := m.findPlugin(cleanID)
	if mp == nil {
		return "", fmt.Errorf("%w: %s", ErrDirectoryPickerPluginNotFound, cleanID)
	}
	manifest := mp.getManifest()
	canonicalID := strings.TrimSpace(manifest.ID)
	if canonicalID == "" {
		canonicalID = cleanID
	}

	if !manifest.HasPermission(pluginsdk.PermStorageRead) {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, action, storage, scope, reqPath, "denied", "undeclared_storage_read")
		return canonicalID, fmt.Errorf("%w: 插件 %s 未在 manifest.yaml 中声明权限 %s", ErrDirectoryPickerPermissionDenied, canonicalID, pluginsdk.PermStorageRead)
	}
	if !m.isPermissionGranted(mp, pluginsdk.PermStorageRead) {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, action, storage, scope, reqPath, "denied", "ungranted_storage_read")
		return canonicalID, fmt.Errorf("%w: 插件 %s 的权限 %s 尚未获得用户授权", ErrDirectoryPickerPermissionDenied, canonicalID, pluginsdk.PermStorageRead)
	}
	return canonicalID, nil
}

func (m *Manager) logDirectoryPickerAudit(level, pluginID, actor, action, storage, scope, targetPath, outcome, reason string) {
	fields := map[string]any{
		"event":     "plugin.bridge.pick_directory",
		"action":    action,
		"plugin_id": strings.TrimSpace(pluginID),
		"storage":   strings.TrimSpace(storage),
		"scope":     strings.TrimSpace(scope),
		"path":      sanitizePickerAuditPath(targetPath),
		"outcome":   outcome,
	}
	if cleanActor := strings.TrimSpace(actor); cleanActor != "" {
		fields["actor"] = cleanActor
	}
	if cleanReason := strings.TrimSpace(reason); cleanReason != "" {
		fields["reason"] = cleanReason
	}
	msg := "插件目录选择器操作"
	if outcome == "confirmed" {
		msg = "插件目录选择器确认目录"
	} else if outcome == "denied" {
		msg = "拦截插件目录选择器越权或非法请求"
	}
	m.logHost(level, "plugin:"+strings.TrimSpace(pluginID), msg, fields)
}

func (m *Manager) collectDirectoryPickerRoots(ctx context.Context, storage string) ([]PluginDirectoryPickerRoot, error) {
	if storage == "local" {
		dirs, err := m.listReadablePluginDirectories(ctx)
		if err != nil {
			return nil, err
		}
		seenReal := make(map[string]struct{})
		seenClean := make(map[string]struct{})
		roots := make([]PluginDirectoryPickerRoot, 0, len(dirs)*2)
		addLocalRoot := func(raw, label string) {
			realRoot, cleanRoot, ok := m.normalizeAllowedLocalRoot(raw)
			if !ok {
				return
			}
			if _, dup := seenReal[realRoot]; dup {
				return
			}
			if _, dup := seenClean[cleanRoot]; dup {
				return
			}
			seenReal[realRoot] = struct{}{}
			seenClean[cleanRoot] = struct{}{}
			displayName := strings.TrimSpace(label)
			if displayName == "" || displayName == cleanRoot {
				displayName = cleanRoot
			} else {
				displayName = fmt.Sprintf("%s (%s)", displayName, cleanRoot)
			}
			roots = append(roots, PluginDirectoryPickerRoot{
				Path:    cleanRoot,
				Name:    displayName,
				Storage: "local",
			})
		}

		for _, d := range dirs {
			baseLabel := strings.TrimSpace(d.Name)
			if baseLabel == "downloader" {
				baseLabel = "下载器保存目录"
			}
			if d.Storage == "" || strings.EqualFold(strings.TrimSpace(d.Storage), "local") {
				addLocalRoot(d.DownloadPath, baseLabel)
			}
			if d.LibraryStorage == "" || strings.EqualFold(strings.TrimSpace(d.LibraryStorage), "local") {
				addLocalRoot(d.LibraryPath, baseLabel)
			}
			addLocalRoot(d.StrmPath, baseLabel)
		}

		// 兜底补充 collectReadableLocalAllowedRoots 中可能存在但 listReadablePluginDirectories 未涵盖的合法根，
		// 确保目录选择器根目录白名单与 /host/v1/storage/list 完全同源一致。
		readableRoots, err := m.collectReadableLocalAllowedRoots(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range readableRoots {
			addLocalRoot(r, "")
		}

		sort.Slice(roots, func(i, j int) bool {
			return roots[i].Path < roots[j].Path
		})
		return roots, nil
	}

	cloudRoots, err := m.collectAllowedCloudRoots(ctx, storage, "")
	if err != nil {
		return nil, err
	}
	roots := make([]PluginDirectoryPickerRoot, 0, len(cloudRoots))
	for _, r := range cloudRoots {
		clean := path.Clean(strings.TrimSpace(r))
		if clean == "" || clean == "/" || !strings.HasPrefix(clean, "/") {
			continue
		}
		roots = append(roots, PluginDirectoryPickerRoot{
			Path:    clean,
			Name:    clean,
			Storage: storage,
		})
	}
	sort.Slice(roots, func(i, j int) bool {
		return roots[i].Path < roots[j].Path
	})
	return roots, nil
}

func mapLocalStorageValidationError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errStorageReadBadRequest):
		return fmt.Errorf("%w: %s", ErrDirectoryPickerBadRequest, sanitizeBridgeErrorText(err.Error()))
	case errors.Is(err, ErrStorageNotFound):
		return fmt.Errorf("%w: %s", ErrDirectoryPickerNotFound, sanitizeBridgeErrorText(err.Error()))
	case errors.Is(err, ErrStoragePolicyDenied):
		return fmt.Errorf("%w: %s", ErrDirectoryPickerPolicyDenied, sanitizeBridgeErrorText(err.Error()))
	default:
		return err
	}
}

// ListPluginPickerDirectories 在宿主侧为社区 iframe 目录选择器列举受限白名单（configured_roots）目录。
// - 强制校验插件已声明并获授权 storage:read；
// - 仅支持 scope=configured_roots，严禁开放 host_local；
// - path 为空或 "/" 时不列举宿主机根目录，而是返回授权根目录清单作为虚拟根视图；
// - 非 "/" 路径严格复刻 /host/v1/storage/list 本地/云盘白名单、敏感路径与符号链接逃逸防护，且仅返回子目录项。
func (m *Manager) ListPluginPickerDirectories(
	ctx context.Context,
	req PluginDirectoryPickerListRequest,
	actor string,
) (*PluginDirectoryPickerListResponse, error) {
	if m == nil {
		return nil, ErrDirectoryPickerUnavailable
	}
	rawScope := strings.TrimSpace(req.Scope)
	rawStorage := strings.TrimSpace(req.Storage)
	rawPath := strings.TrimSpace(req.Path)

	canonicalID, err := m.authorizeDirectoryPickerPlugin(req.PluginID, actor, "list", rawStorage, rawScope, rawPath)
	if err != nil {
		return nil, err
	}

	scope, err := normalizeDirectoryPickerScope(rawScope)
	if err != nil {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "list", rawStorage, rawScope, rawPath, "denied", "unsupported_scope")
		return nil, err
	}

	storage, err := normalizeDirectoryPickerStorage(rawStorage)
	if err != nil {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "list", rawStorage, scope, rawPath, "denied", "unsupported_storage")
		return nil, err
	}

	if storage != "local" && m.caps.Storage == nil {
		return nil, fmt.Errorf("%w: 存储网关未配置", ErrDirectoryPickerUnavailable)
	}

	roots, err := m.collectDirectoryPickerRoots(ctx, storage)
	if err != nil {
		return nil, err
	}

	if rawPath == "" || rawPath == "/" {
		entries := make([]PluginDirectoryPickerEntry, 0, len(roots))
		for _, root := range roots {
			if storage == "local" {
				// 虚拟根视图仅展示真实存在且经安全复核的目录根，避免点击不存在根报错
				if _, vErr := m.validateLocalStorageReadPath(ctx, root.Path, true); vErr != nil {
					continue
				}
			}
			entries = append(entries, PluginDirectoryPickerEntry{
				Storage: storage,
				Type:    "dir",
				Name:    root.Name,
				Path:    root.Path,
				IsRoot:  true,
			})
		}
		return &PluginDirectoryPickerListResponse{
			PluginID: canonicalID,
			Storage:  storage,
			Scope:    scope,
			Path:     "/",
			Roots:    roots,
			Entries:  entries,
		}, nil
	}

	if storage == "local" {
		realPath, vErr := m.validateLocalStorageReadPath(ctx, rawPath, true)
		if vErr != nil {
			mapped := mapLocalStorageValidationError(vErr)
			if errors.Is(mapped, ErrDirectoryPickerPolicyDenied) {
				m.logDirectoryPickerAudit("WARN", canonicalID, actor, "list", storage, scope, rawPath, "denied", "path_outside_scope")
			}
			return nil, mapped
		}
		cleanDisplayDir := filepath.Clean(rawPath)
		var rawEntries []pluginsdk.StorageEntry
		if m.caps.Storage != nil {
			listed, lErr := m.caps.Storage.ListFiles(ctx, storage, realPath)
			if lErr != nil {
				if os.IsNotExist(lErr) {
					return nil, fmt.Errorf("%w: 目标目录不存在", ErrDirectoryPickerNotFound)
				}
				return nil, lErr
			}
			rawEntries = m.filterSafeLocalStorageEntries(listed)
		} else {
			listed, lErr := m.listLocalDirectorySafe(realPath)
			if lErr != nil {
				if os.IsNotExist(lErr) {
					return nil, fmt.Errorf("%w: 目标目录不存在", ErrDirectoryPickerNotFound)
				}
				return nil, lErr
			}
			rawEntries = listed
		}

		entries := make([]PluginDirectoryPickerEntry, 0, len(rawEntries))
		for _, item := range rawEntries {
			if !item.IsDir {
				continue
			}
			name := strings.TrimSpace(item.Name)
			if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
				continue
			}
			childPath := filepath.Join(cleanDisplayDir, name)
			if m.isForbiddenLocalStoragePath(childPath) != nil {
				continue
			}
			entries = append(entries, PluginDirectoryPickerEntry{
				Storage: "local",
				Type:    "dir",
				Name:    name,
				Path:    childPath,
			})
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name < entries[j].Name
		})
		return &PluginDirectoryPickerListResponse{
			PluginID: canonicalID,
			Storage:  storage,
			Scope:    scope,
			Path:     cleanDisplayDir,
			Roots:    roots,
			Entries:  entries,
		}, nil
	}

	// 云盘受限白名单目录列举
	if err := validateRequestPathSyntax(rawPath); err != nil {
		mapped := mapLocalStorageValidationError(err)
		if errors.Is(mapped, ErrDirectoryPickerPolicyDenied) {
			m.logDirectoryPickerAudit("WARN", canonicalID, actor, "list", storage, scope, rawPath, "denied", "path_traversal")
		}
		return nil, mapped
	}
	allowedCloudPaths := make([]string, 0, len(roots))
	for _, r := range roots {
		allowedCloudPaths = append(allowedCloudPaths, r.Path)
	}
	cleanCloudPath, err := validateCloudPathInAllowedRoots(rawPath, allowedCloudPaths)
	if err != nil {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "list", storage, scope, rawPath, "denied", "cloud_path_outside_scope")
		return nil, fmt.Errorf("%w: %s", ErrDirectoryPickerPolicyDenied, err.Error())
	}
	listed, err := m.caps.Storage.ListFiles(ctx, storage, cleanCloudPath)
	if err != nil {
		return nil, err
	}
	entries := make([]PluginDirectoryPickerEntry, 0, len(listed))
	for _, item := range listed {
		if !item.IsDir {
			continue
		}
		name := strings.TrimSpace(item.Name)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		childPath := strings.TrimSpace(item.Path)
		if childPath == "" {
			childPath = path.Join(cleanCloudPath, name)
		}
		childPath = path.Clean(childPath)
		if _, checkErr := validateCloudPathInAllowedRoots(childPath, allowedCloudPaths); checkErr != nil {
			continue
		}
		entries = append(entries, PluginDirectoryPickerEntry{
			Storage: storage,
			Type:    "dir",
			Name:    name,
			Path:    childPath,
			FileID:  strings.TrimSpace(item.FileID),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return &PluginDirectoryPickerListResponse{
		PluginID: canonicalID,
		Storage:  storage,
		Scope:    scope,
		Path:     cleanCloudPath,
		Roots:    roots,
		Entries:  entries,
	}, nil
}

// ConfirmPluginPickedDirectory 在宿主后端执行最终目录选择校验并写入脱敏结构化审计日志。
// 仅校验完全通过后返回规范化的 {storage, path, scope}，严防前端或 iframe 伪造白名单外路径绕过。
func (m *Manager) ConfirmPluginPickedDirectory(
	ctx context.Context,
	req PluginDirectoryPickerConfirmRequest,
	actor string,
) (*PluginDirectoryPickerConfirmResponse, error) {
	if m == nil {
		return nil, ErrDirectoryPickerUnavailable
	}
	rawScope := strings.TrimSpace(req.Scope)
	rawStorage := strings.TrimSpace(req.Storage)
	rawPath := strings.TrimSpace(req.Path)

	canonicalID, err := m.authorizeDirectoryPickerPlugin(req.PluginID, actor, "confirm", rawStorage, rawScope, rawPath)
	if err != nil {
		return nil, err
	}

	scope, err := normalizeDirectoryPickerScope(rawScope)
	if err != nil {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", rawStorage, rawScope, rawPath, "denied", "unsupported_scope")
		return nil, err
	}

	storage, err := normalizeDirectoryPickerStorage(rawStorage)
	if err != nil {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", rawStorage, scope, rawPath, "denied", "unsupported_storage")
		return nil, err
	}

	if rawPath == "" {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, rawPath, "denied", "empty_path")
		return nil, fmt.Errorf("%w: 所选目录路径不能为空", ErrDirectoryPickerBadRequest)
	}
	if rawPath == "/" {
		m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, rawPath, "denied", "root_path_forbidden")
		return nil, fmt.Errorf("%w: 禁止选择根目录 \"/\"，请选择已授权白名单目录或其子目录", ErrDirectoryPickerPolicyDenied)
	}

	var confirmedPath string
	if storage == "local" {
		if _, vErr := m.validateLocalStorageReadPath(ctx, rawPath, true); vErr != nil {
			mapped := mapLocalStorageValidationError(vErr)
			reason := "invalid_path"
			if errors.Is(mapped, ErrDirectoryPickerPolicyDenied) {
				reason = "path_outside_scope"
			} else if errors.Is(mapped, ErrDirectoryPickerNotFound) {
				reason = "not_found"
			}
			m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, rawPath, "denied", reason)
			return nil, mapped
		}
		confirmedPath = filepath.Clean(rawPath)
	} else {
		if m.caps.Storage == nil {
			return nil, fmt.Errorf("%w: 存储网关未配置", ErrDirectoryPickerUnavailable)
		}
		if err := validateRequestPathSyntax(rawPath); err != nil {
			mapped := mapLocalStorageValidationError(err)
			m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, rawPath, "denied", "invalid_cloud_path")
			return nil, mapped
		}
		roots, err := m.collectDirectoryPickerRoots(ctx, storage)
		if err != nil {
			return nil, err
		}
		allowedCloudPaths := make([]string, 0, len(roots))
		for _, r := range roots {
			allowedCloudPaths = append(allowedCloudPaths, r.Path)
		}
		cleanCloudPath, err := validateCloudPathInAllowedRoots(rawPath, allowedCloudPaths)
		if err != nil || cleanCloudPath == "/" {
			m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, rawPath, "denied", "cloud_path_outside_scope")
			if err != nil {
				return nil, fmt.Errorf("%w: %s", ErrDirectoryPickerPolicyDenied, err.Error())
			}
			return nil, fmt.Errorf("%w: 禁止选择根目录 \"/\"", ErrDirectoryPickerPolicyDenied)
		}
		// 复核目标云盘目录真实存在且可列举
		if _, lErr := m.caps.Storage.ListFiles(ctx, storage, cleanCloudPath); lErr != nil {
			m.logDirectoryPickerAudit("WARN", canonicalID, actor, "confirm", storage, scope, cleanCloudPath, "denied", "cloud_dir_unreadable")
			return nil, fmt.Errorf("%w: 无法校验云盘目录: %s", ErrDirectoryPickerBadRequest, sanitizeBridgeErrorText(lErr.Error()))
		}
		confirmedPath = cleanCloudPath
	}

	m.logDirectoryPickerAudit("INFO", canonicalID, actor, "confirm", storage, scope, confirmedPath, "confirmed", "")
	return &PluginDirectoryPickerConfirmResponse{
		Storage: storage,
		Path:    confirmedPath,
		Scope:   scope,
	}, nil
}
