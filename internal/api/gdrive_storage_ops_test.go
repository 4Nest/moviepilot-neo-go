package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestGDriveAPI_StorageOps_And_MCPCloudAdapter(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gdrive_ops.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 配置受保护媒体库根 /Media，验证 MCP 禁删保护根
	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "gd-lib", "library_storage": "gdrive", "library_path": "/Media"},
	})

	var (
		mu        sync.Mutex
		trashedID []string
		renamedTo string
	)
	srvMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qStr := r.URL.Query().Get("q")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			switch {
			case strings.Contains(qStr, `name = 'Media'`):
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "d-media", "name": "Media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"root"}},
				}})
			case strings.Contains(qStr, `name = 'Sample.mkv'`):
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "f-sample", "name": "Sample.mkv", "mimeType": "video/x-matroska", "size": "4096", "parents": []string{"d-media"}},
				}})
			case strings.Contains(qStr, `'d-media' in parents`):
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "f-sample", "name": "Sample.mkv", "mimeType": "video/x-matroska", "size": "4096", "parents": []string{"d-media"}},
				}})
			case strings.Contains(qStr, `'root' in parents`):
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "d-media", "name": "Media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"root"}},
				}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "root":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "root", "name": "My Drive", "mimeType": cloudgdrive.FolderMimeType})
			case "d-media":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-media", "name": "Media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"root"}})
			case "f-sample":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-sample", "name": "Sample.mkv", "mimeType": "video/x-matroska", "size": "4096", "parents": []string{"d-media"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if tr, ok := body["trashed"].(bool); ok && tr {
				trashedID = append(trashedID, fid)
			}
			if nm, ok := body["name"].(string); ok && nm != "" {
				renamedTo = nm
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"d-media"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvMock.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{
		APIBaseURL:   srvMock.URL,
		AllowAnyHost: true,
		APIQPS:       -1,
	})
	gdCli.SyncCredential(cloudgdrive.Credential{
		AuthMode:    cloudgdrive.AuthModeOAuth2,
		AccessToken: "at-ops-test",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		ProxyMode:   cloudgdrive.ProxyModeDirect,
	})

	deps := Dependencies{DB: database, CloudGDrive: gdCli}
	adapter := &mcpCloudAdapter{deps: deps}

	// 1. MCP ListCloudFiles 浏览 /Media
	items, err := adapter.ListCloudFiles(ctx, "googledrive", "/Media", "", 50)
	if err != nil || len(items) != 1 || items[0].Storage != "gdrive" || items[0].FileID != "f-sample" {
		t.Fatalf("MCP ListCloudFiles(gdrive) failed: items=%+v err=%v", items, err)
	}

	// 2. MCP PreviewDeleteCloudFile 拦截受保护库根 /Media
	if _, err := adapter.PreviewDeleteCloudFile(ctx, "gdrive", "/Media", "d-media", true); err == nil || !strings.Contains(err.Error(), "受保护") {
		t.Fatalf("expected protected root /Media blocked, got %v", err)
	}

	// 3. MCP 正常预览并移入 Google Drive 回收站 /Media/Sample.mkv
	prev, err := adapter.PreviewDeleteCloudFile(ctx, "gdrive", "/Media/Sample.mkv", "f-sample", false)
	if err != nil || prev.FileID != "f-sample" {
		t.Fatalf("preview delete failed: prev=%+v err=%v", prev, err)
	}
	res, err := adapter.DeleteCloudFile(ctx, "admin", "k1", "gdrive", "f-sample", "/Media/Sample.mkv", false)
	if err != nil || !res.Success || !res.RecycleBin {
		t.Fatalf("delete gdrive file failed: res=%+v err=%v", res, err)
	}
	mu.Lock()
	gotTrash := append([]string(nil), trashedID...)
	mu.Unlock()
	if len(gotTrash) != 1 || gotTrash[0] != "f-sample" {
		t.Fatalf("expected f-sample trashed, got %v", gotTrash)
	}

	// 4. resolveManualTransferMode 对 gdrive 强制收口到 upload_gdrive（跳过秒传）
	if m := resolveManualTransferMode("local", "gdrive", "rapid_115"); m != "upload_gdrive" {
		t.Fatalf("expected upload_gdrive for gdrive dest, got %s", m)
	}
	if m := resolveManualTransferMode("gdrive", "gdrive", "move"); m != "cloud_rename_move" {
		t.Fatalf("expected cloud_rename_move for gdrive->gdrive, got %s", m)
	}
	_ = renamedTo
}
