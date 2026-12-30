package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

var (
	apiTestPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00, 0x00, 0x0D}
	apiTestGIF = []byte{'G', 'I', 'F', '8', '9', 'a', 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00}
)

func TestIssue591_PluginMediaServerLibraryAdapterEndToEndAndFailClosed(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	var (
		embyUploadCount atomic.Int32
		jfUploadCount   atomic.Int32
		embyLastBody    string
		embyLastCT      string
		jfLastBody      string
		jfLastCT        string
	)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-emby", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case r.URL.Path == "/emby/Users/u-emby/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-movies-1", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
					{"Id": "lib-misc-2", "Name": "杂项", "Type": "CollectionFolder", "CollectionType": "weird_type"},
				},
			})
		case r.URL.Path == "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ItemId": "lib-movies-1", "Name": "电影", "Locations": []string{"/secret/physical/movies"}},
				},
			})
		case r.URL.Path == "/emby/Users/u-emby/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":                "movie-item-999",
						"Name":              "Inception",
						"Path":              "/secret/physical/movies/Inception.mkv",
						"ImageTags":         map[string]string{"Primary": "emby-ptag"},
						"BackdropImageTags": []string{"emby-btag"},
					},
				},
			})
		case r.URL.Path == "/emby/Items/movie-item-999/Images/Primary":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(apiTestPNG)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/emby/Items/") && strings.HasSuffix(r.URL.Path, "/Images/Primary"):
			embyUploadCount.Add(1)
			embyLastCT = r.Header.Get("Content-Type")
			b, _ := io.ReadAll(r.Body)
			embyLastBody = string(b)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u-jf", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case r.URL.Path == "/Users/u-jf/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "jf-lib-tv", "Name": "剧集", "Type": "CollectionFolder", "CollectionType": "tvshows"},
				},
			})
		case r.URL.Path == "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/jf-lib-tv/Images/Primary":
			jfUploadCount.Add(1)
			jfLastCT = r.Header.Get("Content-Type")
			b, _ := io.ReadAll(r.Body)
			jfLastBody = string(b)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	// 配置 4 台服务器：启用 Emby、启用 Jellyfin、停用 Emby、启用 Plex
	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{"id": "srv-emby-id", "name": "EmbyProd", "type": "emby", "enabled": true, "config": map[string]any{"host": embySrv.URL, "apikey": "emby-secret"}},
		{"id": "srv-jf-id", "name": "JellyfinProd", "type": "jellyfin", "enabled": true, "config": map[string]any{"host": jfSrv.URL, "apikey": "jf-secret"}},
		{"id": "srv-emby-off", "name": "EmbyDisabled", "type": "emby", "enabled": false, "config": map[string]any{"host": embySrv.URL, "apikey": "off-secret"}},
		{"id": "srv-plex-id", "name": "PlexServer", "type": "plex", "enabled": true, "config": map[string]any{"host": "http://plex.example.test:32400", "token": "plex-secret"}},
	}); err != nil {
		t.Fatalf("SetConfig MediaServers failed: %v", err)
	}

	msMgr := mediaserver.NewManager(0, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{Name: "EmbyProd", Type: mediaserver.ServerTypeEmby, Host: embySrv.URL, APIKey: "emby-secret", Enabled: true}); err != nil {
		t.Fatalf("register emby failed: %v", err)
	}
	if _, err := msMgr.Register(mediaserver.ServerConfig{Name: "JellyfinProd", Type: mediaserver.ServerTypeJellyfin, Host: jfSrv.URL, APIKey: "jf-secret", Enabled: true}); err != nil {
		t.Fatalf("register jellyfin failed: %v", err)
	}
	if _, err := msMgr.Register(mediaserver.ServerConfig{Name: "PlexServer", Type: mediaserver.ServerTypePlex, Host: "http://plex.example.test:32400", APIKey: "plex-secret", Enabled: true}); err != nil {
		t.Fatalf("register plex failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:          database,
		MediaServer: msMgr,
	})
	if caps.MediaServerLibrary == nil {
		t.Fatal("NewFullPluginCapabilities 应装配 MediaServerLibrary")
	}

	// 1. ListMediaServers：仅返回 Emby/Jellyfin（含启用与停用），自动排除 Plex，绝不泄露凭据或 host
	servers, err := caps.MediaServerLibrary.ListMediaServers(ctx)
	if err != nil {
		t.Fatalf("ListMediaServers failed: %v", err)
	}
	if len(servers) != 3 {
		t.Fatalf("expected 3 emby/jellyfin servers, got=%+v", servers)
	}
	rawServersJSON, _ := json.Marshal(servers)
	for _, secret := range []string{"emby-secret", "jf-secret", "plex-secret", embySrv.URL, jfSrv.URL, "PlexServer"} {
		if strings.Contains(string(rawServersJSON), secret) {
			t.Fatalf("ListMediaServers leaked unexpected value %q: %s", secret, string(rawServersJSON))
		}
	}

	// 2. 按稳定 id 寻址 Emby，验证 collection_type 归一与屏蔽物理路径
	libs, err := caps.MediaServerLibrary.ListMediaServerLibraries(ctx, "srv-emby-id")
	if err != nil {
		t.Fatalf("ListMediaServerLibraries failed: %v", err)
	}
	if len(libs) != 2 || libs[0].CollectionType != "movies" || libs[0].Type != "CollectionFolder" || libs[1].CollectionType != "mixed" {
		t.Fatalf("unexpected libraries: %+v", libs)
	}
	rawLibsJSON, _ := json.Marshal(libs)
	if strings.Contains(string(rawLibsJSON), "/secret/physical") {
		t.Fatalf("ListMediaServerLibraries must not leak physical path: %s", string(rawLibsJSON))
	}

	// 3. 列出库条目：不泄露物理路径
	itemsResp, err := caps.MediaServerLibrary.ListMediaServerLibraryItems(ctx, "srv-emby-id", "lib-movies-1", pluginsdk.MediaServerLibraryItemsQuery{
		Limit:  10,
		SortBy: "Random",
	})
	if err != nil {
		t.Fatalf("ListMediaServerLibraryItems failed: %v", err)
	}
	if itemsResp.LibraryID != "lib-movies-1" || itemsResp.Total != 1 || itemsResp.SortBy != "Random" || len(itemsResp.Items) != 1 {
		t.Fatalf("unexpected itemsResp: %+v", itemsResp)
	}
	rawItemsJSON, _ := json.Marshal(itemsResp)
	if strings.Contains(string(rawItemsJSON), "/secret/physical") {
		t.Fatalf("ListMediaServerLibraryItems must not leak physical path: %s", string(rawItemsJSON))
	}

	// 4. 拉取条目图片原始字节
	imgData, imgCT, err := caps.MediaServerLibrary.FetchMediaServerItemImage(ctx, "srv-emby-id", "movie-item-999", pluginsdk.MediaServerItemImageQuery{
		Type: "Primary",
	})
	if err != nil || imgCT != "image/png" || !bytes.Equal(imgData, apiTestPNG) {
		t.Fatalf("FetchMediaServerItemImage unexpected: ct=%q len=%d err=%v", imgCT, len(imgData), err)
	}

	// 5. 安全红线：拿普通电影 Item ID (movie-item-999) 冒充 Library ID 上传主封面必须被拒绝且上游零调用
	writer := caps.MediaServerLibrary.(pluginhost.MediaServerLibraryArtworkWriter)
	if err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "movie-item-999", apiTestPNG, "image/png"); err != pluginhost.ErrMediaServerNotFound {
		t.Fatalf("using normal movie item ID as library ID must fail with ErrMediaServerNotFound, got=%v", err)
	}
	if embyUploadCount.Load() != 0 {
		t.Fatalf("rejected item-as-library upload must not call upstream, calls=%d", embyUploadCount.Load())
	}

	// 6. 合法库主封面上传（Emby 静态 PNG + Jellyfin 动态 GIF，验证上游收到正确 Base64 Body）
	if err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-emby-id", "lib-movies-1", apiTestPNG, "image/png"); err != nil {
		t.Fatalf("Emby SetMediaServerLibraryPrimaryImage failed: %v", err)
	}
	if embyUploadCount.Load() != 1 || embyLastCT != "image/png" {
		t.Fatalf("Emby upload mismatch: calls=%d ct=%q", embyUploadCount.Load(), embyLastCT)
	}
	if dec, err := base64.StdEncoding.DecodeString(embyLastBody); err != nil || !bytes.Equal(dec, apiTestPNG) {
		t.Fatalf("Emby base64 body mismatch: err=%v dec=%x", err, dec)
	}

	if err := writer.SetMediaServerLibraryPrimaryImage(ctx, "srv-jf-id", "jf-lib-tv", apiTestGIF, "image/gif"); err != nil {
		t.Fatalf("Jellyfin SetMediaServerLibraryPrimaryImage failed: %v", err)
	}
	if jfUploadCount.Load() != 1 || jfLastCT != "image/gif" {
		t.Fatalf("Jellyfin upload mismatch: calls=%d ct=%q", jfUploadCount.Load(), jfLastCT)
	}
	if dec, err := base64.StdEncoding.DecodeString(jfLastBody); err != nil || !bytes.Equal(dec, apiTestGIF) {
		t.Fatalf("Jellyfin base64 body mismatch: err=%v dec=%x", err, dec)
	}

	// 7. Fail-Closed：停用服务器 / Plex / 不存在服务器 / 不存在库 ID
	if _, err := caps.MediaServerLibrary.ListMediaServerLibraries(ctx, "srv-emby-off"); err != pluginhost.ErrMediaServerDisabled {
		t.Fatalf("disabled server should return ErrMediaServerDisabled, got=%v", err)
	}
	if _, err := caps.MediaServerLibrary.ListMediaServerLibraries(ctx, "srv-plex-id"); err != pluginhost.ErrMediaServerUnsupported {
		t.Fatalf("plex server should return ErrMediaServerUnsupported, got=%v", err)
	}
	if _, err := caps.MediaServerLibrary.ListMediaServerLibraries(ctx, "non-existent"); err != pluginhost.ErrMediaServerNotFound {
		t.Fatalf("missing server should return ErrMediaServerNotFound, got=%v", err)
	}
	if _, err := caps.MediaServerLibrary.ListMediaServerLibraryItems(ctx, "srv-emby-id", "movie-item-999", pluginsdk.MediaServerLibraryItemsQuery{}); err != pluginhost.ErrMediaServerNotFound {
		t.Fatalf("non-library item ID in ListMediaServerLibraryItems should return ErrMediaServerNotFound, got=%v", err)
	}

	// 8. 既有 ListEmbyServers（emby-only）零回归
	legacyEmby, err := caps.EmbyUsers.ListEmbyServers(ctx)
	if err != nil || len(legacyEmby) != 1 || legacyEmby[0].Name != "EmbyProd" {
		t.Fatalf("legacy ListEmbyServers regression: got=%+v err=%v", legacyEmby, err)
	}
}
