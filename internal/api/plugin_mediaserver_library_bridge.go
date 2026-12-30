package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// 编译期接口断言：适配器同时满足只读素材桥与库主封面写桥。
var (
	_ pluginhost.MediaServerLibraryGateway       = (*pluginMediaServerLibraryAdapter)(nil)
	_ pluginhost.MediaServerLibraryArtworkWriter = (*pluginMediaServerLibraryAdapter)(nil)
)

type pluginMediaServerLibraryAdapter struct {
	ms *mediaserver.Manager
	db *db.DB
}

type configuredMediaServerEntry struct {
	ID      string
	Name    string
	Type    string
	Enabled bool
}

func loadConfiguredMediaServerEntries(ctx context.Context, database *db.DB) []configuredMediaServerEntry {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "MediaServers")
	if err != nil || !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var arr []map[string]any
	if err := json.Unmarshal(b, &arr); err != nil {
		return nil
	}
	out := make([]configuredMediaServerEntry, 0, len(arr))
	for _, m := range arr {
		if m == nil {
			continue
		}
		name := strings.TrimSpace(firstNonEmptyMapStr(m, "name"))
		tp := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "type")))
		if name == "" || tp == "" {
			continue
		}
		id := strings.TrimSpace(firstNonEmptyMapStr(m, "id"))
		if id == "" {
			id = name
		}
		enabled := true
		if v, exists := m["enabled"]; exists {
			if bv, ok := coerceFlexBool(v); ok {
				enabled = bv
			}
		}
		out = append(out, configuredMediaServerEntry{
			ID:      id,
			Name:    name,
			Type:    tp,
			Enabled: enabled,
		})
	}
	return out
}

func (a *pluginMediaServerLibraryAdapter) loadConfiguredServers(ctx context.Context) []configuredMediaServerEntry {
	if a == nil {
		return nil
	}
	return loadConfiguredMediaServerEntries(ctx, a.db)
}

// ListMediaServers 列出宿主已配置的 Emby/Jellyfin 媒体服务器脱敏摘要（严禁包含地址、API Key、Cookie 或凭据）。
func (a *pluginMediaServerLibraryAdapter) ListMediaServers(ctx context.Context) ([]pluginsdk.MediaServerSummary, error) {
	if a == nil || (a.ms == nil && a.db == nil) {
		return []pluginsdk.MediaServerSummary{}, nil
	}
	out := make([]pluginsdk.MediaServerSummary, 0)
	seenNames := make(map[string]struct{})

	for _, entry := range a.loadConfiguredServers(ctx) {
		if entry.Type != mediaserver.ServerTypeEmby && entry.Type != mediaserver.ServerTypeJellyfin {
			continue
		}
		out = append(out, pluginsdk.MediaServerSummary{
			ID:      entry.ID,
			Name:    entry.Name,
			Type:    entry.Type,
			Enabled: entry.Enabled,
		})
		seenNames[entry.Name] = struct{}{}
	}

	if a.ms != nil {
		clients := a.ms.ListClients()
		sort.Slice(clients, func(i, j int) bool {
			return clients[i].Config().Name < clients[j].Config().Name
		})
		for _, cli := range clients {
			if cli == nil {
				continue
			}
			cfg := cli.Config()
			st := strings.ToLower(strings.TrimSpace(cfg.Type))
			name := strings.TrimSpace(cfg.Name)
			if name == "" || (st != mediaserver.ServerTypeEmby && st != mediaserver.ServerTypeJellyfin) {
				continue
			}
			if _, exists := seenNames[name]; exists {
				continue
			}
			out = append(out, pluginsdk.MediaServerSummary{
				ID:      name,
				Name:    name,
				Type:    st,
				Enabled: cfg.Enabled,
			})
			seenNames[name] = struct{}{}
		}
	}
	return out, nil
}

func (a *pluginMediaServerLibraryAdapter) resolveEnabledEmbyJellyfinClient(ctx context.Context, server string) (*mediaserver.EmbyJellyfinClient, error) {
	if a == nil || a.ms == nil {
		return nil, pluginhost.ErrMediaServerUnavailable
	}
	target := strings.TrimSpace(server)
	if target == "" {
		return nil, pluginhost.ErrMediaServerBadRequest
	}

	// 优先按配置数组解析（支持稳定 id 或 name 寻址，并显式区分「已停用」「类型不支持」与「不存在」）
	for _, entry := range a.loadConfiguredServers(ctx) {
		if entry.ID != target && entry.Name != target {
			continue
		}
		if entry.Type != mediaserver.ServerTypeEmby && entry.Type != mediaserver.ServerTypeJellyfin {
			return nil, pluginhost.ErrMediaServerUnsupported
		}
		if !entry.Enabled {
			return nil, pluginhost.ErrMediaServerDisabled
		}
		cli, err := a.ms.GetClient(entry.Name)
		if err != nil || cli == nil {
			return nil, pluginhost.ErrMediaServerDisabled
		}
		ejCli, ok := cli.(*mediaserver.EmbyJellyfinClient)
		if !ok || ejCli == nil {
			return nil, pluginhost.ErrMediaServerUnsupported
		}
		if !ejCli.Config().Enabled {
			return nil, pluginhost.ErrMediaServerDisabled
		}
		return ejCli, nil
	}

	// 回退按 mediaserver.Manager 实例名精确查找
	cli, err := a.ms.GetClient(target)
	if err != nil || cli == nil {
		return nil, pluginhost.ErrMediaServerNotFound
	}
	cfg := cli.Config()
	st := strings.ToLower(strings.TrimSpace(cfg.Type))
	if st != mediaserver.ServerTypeEmby && st != mediaserver.ServerTypeJellyfin {
		return nil, pluginhost.ErrMediaServerUnsupported
	}
	if !cfg.Enabled {
		return nil, pluginhost.ErrMediaServerDisabled
	}
	ejCli, ok := cli.(*mediaserver.EmbyJellyfinClient)
	if !ok || ejCli == nil {
		return nil, pluginhost.ErrMediaServerUnsupported
	}
	return ejCli, nil
}

func (a *pluginMediaServerLibraryAdapter) verifyLibraryID(ctx context.Context, cli *mediaserver.EmbyJellyfinClient, libraryID string) (mediaserver.Library, error) {
	cleanID := strings.TrimSpace(libraryID)
	if _, err := mediaserver.SanitizeItemID(cleanID); err != nil {
		return mediaserver.Library{}, pluginhost.ErrMediaServerBadRequest
	}
	libs, err := cli.GetLibraries(ctx)
	if err != nil {
		return mediaserver.Library{}, pluginhost.ErrMediaServerUpstream
	}
	for _, lib := range libs {
		if strings.TrimSpace(lib.ID) == cleanID {
			return lib, nil
		}
	}
	return mediaserver.Library{}, pluginhost.ErrMediaServerNotFound
}

// ListMediaServerLibraries 列出指定已启用 Emby/Jellyfin 服务器的脱敏媒体库目录（严禁返回物理路径）。
func (a *pluginMediaServerLibraryAdapter) ListMediaServerLibraries(ctx context.Context, server string) ([]pluginsdk.MediaServerLibrary, error) {
	cli, err := a.resolveEnabledEmbyJellyfinClient(ctx, server)
	if err != nil {
		return nil, err
	}
	libs, err := cli.GetLibraries(ctx)
	if err != nil {
		return nil, pluginhost.ErrMediaServerUpstream
	}
	out := make([]pluginsdk.MediaServerLibrary, 0, len(libs))
	for _, lib := range libs {
		rawType := strings.TrimSpace(lib.RawType)
		if rawType == "" {
			rawType = strings.TrimSpace(lib.CollectionType)
		}
		if rawType == "" {
			rawType = strings.TrimSpace(lib.Type)
		}
		out = append(out, pluginsdk.MediaServerLibrary{
			ID:             strings.TrimSpace(lib.ID),
			Name:           lib.Name,
			CollectionType: mediaserver.NormalizeLibraryCollectionType(lib.CollectionType),
			Type:           rawType,
		})
	}
	return out, nil
}

// ListMediaServerLibraryItems 校验目标库属于指定启用服务器后分页读取脱敏条目及图片标签摘要。
func (a *pluginMediaServerLibraryAdapter) ListMediaServerLibraryItems(ctx context.Context, server, libraryID string, query pluginsdk.MediaServerLibraryItemsQuery) (*pluginsdk.MediaServerLibraryItemsResponse, error) {
	cli, err := a.resolveEnabledEmbyJellyfinClient(ctx, server)
	if err != nil {
		return nil, err
	}
	matchedLib, err := a.verifyLibraryID(ctx, cli, libraryID)
	if err != nil {
		return nil, err
	}
	res, err := cli.QueryLibraryItems(ctx, matchedLib.ID, mediaserver.LibraryItemsQuery{
		StartIndex:       query.Start,
		Limit:            query.Limit,
		IncludeItemTypes: query.IncludeTypes,
		SortBy:           query.SortBy,
	})
	if err != nil {
		if errors.Is(err, mediaserver.ErrInvalidItemID) || errors.Is(err, mediaserver.ErrInvalidQueryParam) {
			return nil, pluginhost.ErrMediaServerBadRequest
		}
		return nil, pluginhost.ErrMediaServerUpstream
	}
	items := make([]pluginsdk.MediaServerLibraryItem, 0, len(res.Items))
	for _, it := range res.Items {
		items = append(items, pluginsdk.MediaServerLibraryItem{
			ID:            it.ID,
			Name:          it.Name,
			HasPrimary:    it.HasPrimary,
			PrimaryTag:    it.PrimaryTag,
			BackdropCount: it.BackdropCount,
			BackdropTag:   it.BackdropTag,
		})
	}
	return &pluginsdk.MediaServerLibraryItemsResponse{
		LibraryID: res.LibraryID,
		Total:     res.Total,
		SortBy:    res.SortBy,
		Items:     items,
	}, nil
}

// FetchMediaServerItemImage 读取指定已启用 Emby/Jellyfin 媒体条目的原始安全位图图片字节（单图上限 8 MiB）。
func (a *pluginMediaServerLibraryAdapter) FetchMediaServerItemImage(ctx context.Context, server, itemID string, query pluginsdk.MediaServerItemImageQuery) ([]byte, string, error) {
	cli, err := a.resolveEnabledEmbyJellyfinClient(ctx, server)
	if err != nil {
		return nil, "", err
	}
	data, ct, statusCode, err := cli.FetchRawImageWithOptions(
		ctx,
		itemID,
		query.Type,
		query.Tag,
		query.MaxWidth,
		mediaserver.MaxItemImageBytes,
	)
	if err != nil {
		switch {
		case errors.Is(err, mediaserver.ErrInvalidItemID),
			errors.Is(err, mediaserver.ErrInvalidImageTag),
			errors.Is(err, mediaserver.ErrInvalidQueryParam):
			return nil, "", pluginhost.ErrMediaServerBadRequest
		case errors.Is(err, mediaserver.ErrImageTooLarge):
			return nil, "", pluginhost.ErrMediaServerImageTooLarge
		case statusCode == http.StatusNotFound:
			return nil, "", pluginhost.ErrMediaServerNotFound
		default:
			return nil, "", pluginhost.ErrMediaServerUpstream
		}
	}
	return data, ct, nil
}

// SetMediaServerLibraryPrimaryImage 强校验服务器启用且 libraryID 确属合法媒体库后，上传并设置该媒体库主封面。
func (a *pluginMediaServerLibraryAdapter) SetMediaServerLibraryPrimaryImage(ctx context.Context, server, libraryID string, data []byte, contentType string) error {
	cli, err := a.resolveEnabledEmbyJellyfinClient(ctx, server)
	if err != nil {
		return err
	}
	matchedLib, err := a.verifyLibraryID(ctx, cli, libraryID)
	if err != nil {
		return err
	}
	if err := cli.SetLibraryPrimaryImage(ctx, matchedLib.ID, data, contentType); err != nil {
		var statusErr *mediaserver.UpstreamStatusError
		switch {
		case errors.Is(err, mediaserver.ErrInvalidItemID),
			errors.Is(err, mediaserver.ErrInvalidQueryParam),
			errors.Is(err, mediaserver.ErrUnsupportedImageType):
			return pluginhost.ErrMediaServerBadRequest
		case errors.Is(err, mediaserver.ErrImageTooLarge):
			return pluginhost.ErrMediaServerPrimaryImageTooLarge
		case errors.As(err, &statusErr):
			if statusErr.StatusCode == http.StatusRequestEntityTooLarge {
				return pluginhost.ErrMediaServerPrimaryImageTooLarge
			}
			if statusErr.StatusCode >= 100 && statusErr.StatusCode <= 599 {
				return &pluginhost.MediaServerUpstreamStatusError{StatusCode: statusErr.StatusCode}
			}
			return pluginhost.ErrMediaServerUpstream
		default:
			return pluginhost.ErrMediaServerUpstream
		}
	}
	return nil
}
