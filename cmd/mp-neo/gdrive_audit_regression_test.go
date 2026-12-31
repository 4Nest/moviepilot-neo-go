package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
)

// TestAuditRegression_GDriveL4Wiring 回归覆盖 GD-24 / GD-23 / GD-39 / GD-15。
func TestAuditRegression_GDriveL4Wiring(t *testing.T) {
	ctx := context.Background()

	// 1. GD-24：isCloudStorageLabel 必须将 gdrive 及其别名识别为云存储
	for _, slug := range []string{"gdrive", "GoogleDrive", "google_drive", "gd", "u115", "u139", "guangya"} {
		if !isCloudStorageLabel(slug) {
			t.Fatalf("GD-24: isCloudStorageLabel(%q) must return true", slug)
		}
	}
	if isCloudStorageLabel("local") || isCloudStorageLabel("") {
		t.Fatal("GD-24: local/empty must not be cloud storage label")
	}

	// 2. GD-23 & GD-39：newCloudExistenceCheckerEx 严格拦截越出 RootID（OutOfRoot）、死链快捷方式（TargetTrashed）以及 CloudPath=="" 上游 500
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "l4_gd.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			q := r.URL.Query().Get("q")
			if strings.Contains(q, `name = 'DeadShortcut.mkv'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{
						"id": "sc-dead-1", "name": "DeadShortcut.mkv", "mimeType": cloudgdrive.ShortcutMimeType, "parents": []string{"safe-root"},
						"shortcutDetails": map[string]any{"targetId": "f-trashed-target", "targetMimeType": "video/x-matroska"},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "f-moved-out":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-moved-out", "name": "Alpha.mkv", "mimeType": "video/x-matroska", "parents": []string{"other-root"}})
			case "other-root":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "other-root", "name": "Other", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{}})
			case "sc-dead-1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "sc-dead-1", "name": "DeadShortcut.mkv", "mimeType": cloudgdrive.ShortcutMimeType, "parents": []string{"safe-root"},
					"shortcutDetails": map[string]any{"targetId": "f-trashed-target", "targetMimeType": "video/x-matroska"},
				})
			case "f-trashed-target":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-trashed-target", "name": "Dead.mkv", "trashed": true})
			case "f-upstream-500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"internal error"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{APIBaseURL: srv.URL, AllowAnyHost: true, APIQPS: -1})
	gdCli.SyncCredential(cloudgdrive.Credential{
		AuthMode:    cloudgdrive.AuthModeOAuth2,
		AccessToken: "at-l4",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		RootID:      "safe-root",
	})
	checker := newCloudExistenceCheckerEx(database, nil, nil, false, nil, gdCli)

	// GD-39a：文件移出 RootID 且旧路径无文件，必须判 Exists=false (stale_moved)，绝不回写脏缓存
	resOut, err := checker(ctx, &domain.StrmRecord{
		StorageSlug:  "gdrive",
		RemoteFileID: "f-moved-out",
		CloudPath:    "/Alpha.mkv",
	})
	if err != nil || resOut.Exists {
		t.Fatalf("GD-39: file moved outside RootID must be detected as Exists=false, got res=%+v err=%v", resOut, err)
	}
	if cached, _ := database.GetCloudFileCacheByID(ctx, "gdrive", "f-moved-out"); cached != nil {
		t.Fatalf("GD-39: moved-outside file must not poison cloud_file_cache, got %+v", cached)
	}

	// GD-23：快捷方式目标已进回收站，无论按 FileID 还是回退路径核验都必须判 Exists=false
	resDeadSC, err := checker(ctx, &domain.StrmRecord{
		StorageSlug:  "gdrive",
		RemoteFileID: "sc-dead-1",
		CloudPath:    "/DeadShortcut.mkv",
	})
	if err != nil || resDeadSC.Exists {
		t.Fatalf("GD-23: shortcut with trashed target must be Exists=false, got res=%+v err=%v", resDeadSC, err)
	}

	// GD-39b：CloudPath=="" 且上游返回 500 时，严禁静默吞错返 Exists=true, err=nil
	if _, err := checker(ctx, &domain.StrmRecord{
		StorageSlug:  "gdrive",
		RemoteFileID: "f-upstream-500",
		CloudPath:    "",
	}); err == nil {
		t.Fatal("GD-39: upstream 500 with empty CloudPath must return error (Fail-Closed)")
	}

	// 3. GD-15：neoWarpController.InvalidateStorageLinkCache 联动清空运行中实例的 gdrive 缓存
	ctrl := newNeoWarpController("sec", nil, nil, nil, nil)
	p, err := mediaproxy.NewProxy(mediaproxy.Config{
		Enabled:       true,
		ListenAddr:    "127.0.0.1:0",
		ServerType:    "emby",
		UpstreamURL:   "http://127.0.0.1:8096",
		SigningSecret: "sec",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctrl.instances["inst-1"] = &neoWarpInstance{id: "inst-1", proxy: p, running: true}
	// 调用无 panic 且安全透传到内部 Proxy
	ctrl.InvalidateStorageLinkCache(domain.CloudSlugGDrive)
}
