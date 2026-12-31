package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestGDrive_E2E_TreeSync_MediaInfoPool_SyncDeleteIsolation_RootIDMove(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmp, "gdrive_e2e.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mkvPayload := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01}, []byte("matroskaV_MPEGH/ISO/HEVC")...)
	mkvPayload = append(mkvPayload, bytes.Repeat([]byte{0x02}, 4096)...)

	var (
		mu        sync.Mutex
		trashedID []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qStr := r.URL.Query().Get("q")
		if r.URL.Query().Get("alt") == "media" {
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(mkvPayload)-1, len(mkvPayload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(mkvPayload)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			if strings.Contains(qStr, `name = 'gd-media'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "d-gd-media", "name": "gd-media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"safe-root"}},
				}})
				return
			}
			if strings.Contains(qStr, `name = 'Movies'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "d-movies", "name": "Movies", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"d-gd-media"}},
				}})
				return
			}
			if strings.Contains(qStr, `name = 'Alpha.mkv'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
					{"id": "f-gd-1", "name": "Alpha.mkv", "mimeType": "video/x-matroska", "size": "4120", "parents": []string{"d-movies"}},
				}})
				return
			}
			// 全盘目录树导出响应
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "d-gd-media", "name": "gd-media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"safe-root"}},
					{"id": "d-movies", "name": "Movies", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"d-gd-media"}},
					{"id": "f-gd-1", "name": "Alpha.mkv", "mimeType": "video/x-matroska", "size": "4120", "parents": []string{"d-movies"}, "modifiedTime": "2026-06-01T00:00:00Z"},
					{"id": "f-gd-2", "name": "Beta.mkv", "mimeType": "video/x-matroska", "size": "4120", "parents": []string{"d-movies"}, "modifiedTime": "2026-06-02T00:00:00Z"},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "d-gd-media":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-gd-media", "name": "gd-media", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"safe-root"}})
			case "d-movies":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-movies", "name": "Movies", "mimeType": cloudgdrive.FolderMimeType, "parents": []string{"d-gd-media"}})
			case "f-gd-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-gd-1", "name": "Alpha.mkv", "mimeType": "video/x-matroska", "size": "4120", "parents": []string{"d-movies"}})
			case "f-gd-2":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-gd-2", "name": "Beta.mkv", "mimeType": "video/x-matroska", "size": "4120", "parents": []string{"d-movies"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if tr, ok := body["trashed"].(bool); ok && tr {
				mu.Lock()
				trashedID = append(trashedID, fid)
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"d-movies"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gdCli := cloudgdrive.NewClient(cloudgdrive.Config{
		APIBaseURL:   srv.URL,
		AllowAnyHost: true,
		APIQPS:       -1,
	})
	gdCli.SyncCredential(cloudgdrive.Credential{
		AuthMode:    cloudgdrive.AuthModeOAuth2,
		AccessToken: "at-e2e-gdrive",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		RootID:      "safe-root",
		ProxyMode:   cloudgdrive.ProxyModeDirect,
	})

	// 1. Registry 路由校验
	reg := &multiCloudLinkResolver{cGDrive: gdCli}
	if drv, derr := reg.Driver("GoogleDrive"); derr != nil || drv.Slug() != domain.CloudSlugGDrive {
		t.Fatalf("registry failed for GoogleDrive: drv=%v err=%v", drv, derr)
	}

	// 2. STRM directory_tree 全盘树同步生成 .strm 并写 cloud_file_cache
	proj := domain.PathProjector{CloudRoot: "/gd-media", StrmRoot: strmRoot}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)
	gen := newStrmGenerator(writer, database, nil, nil, nil, gdCli)
	status, err := gen.RunSync(ctx, strm.GenerateRequest{
		Mode: strm.GenerateModeDirectoryTree,
		Mappings: []strm.SyncMapping{
			{ID: "m-gd", StorageSlug: "gdrive", CloudDir: "/gd-media", StrmDir: strmRoot, Enabled: true},
		},
		NumThreads: 2,
	})
	if err != nil || status.Created != 2 {
		t.Fatalf("gdrive directory_tree sync failed: status=%+v err=%v", status, err)
	}
	alphaStrm := filepath.Join(strmRoot, "Movies", "Alpha.strm")
	if _, statErr := os.Stat(alphaStrm); statErr != nil {
		t.Fatalf("expected Alpha.strm generated, err=%v", statErr)
	}

	// 3. O(1) GetFileDetail 存在性核验
	checker := newCloudExistenceCheckerEx(database, nil, nil, false, gdCli)
	exRes, exErr := checker(ctx, &domain.StrmRecord{
		StorageSlug:  "gdrive",
		RemoteFileID: "f-gd-1",
		CloudPath:    "/gd-media/Movies/Alpha.mkv",
	})
	if exErr != nil || !exRes.Exists || exRes.NewRemoteFileID != "f-gd-1" {
		t.Fatalf("O(1) existence check failed: res=%+v err=%v", exRes, exErr)
	}

	// 4. 分池 4 并发 MediaInfo 云端探测补全（透传 ProbeHTTPClient + Bearer Header）
	prober := strm.NewMediaInfoProber(database, reg)
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""
	prober.HTTPClientForStorage = func(pctx context.Context, slug string) (*http.Client, error) {
		if normalizeCloudStorageSlug(slug) == domain.CloudSlugGDrive {
			return gdCli.ProbeHTTPClient(pctx)
		}
		return nil, nil
	}
	probed, failed := runPendingMediaInfoBackfill(ctx, database, prober, nil, nil, 10, nil, gdCli)
	if probed != 2 || failed != 0 {
		t.Fatalf("expected 2 gdrive MediaInfo probed, got probed=%d failed=%d", probed, failed)
	}

	// 5. Emby 三路同步删除仅移入 Google Drive 回收站并删对应 .strm，不影响 Beta.strm
	delExec := buildSyncDeleteExecutor(database, nil, nil, writer, tmp, filepath.Join(tmp, "gdrive_e2e.db"), strmRoot, "http://127.0.0.1:3801", gdCli)
	if err := delExec(ctx, &mediaserver.DeleteConfirmRecord{
		StrmPath:  alphaStrm,
		CloudPath: "/gd-media/Movies/Alpha.mkv",
	}, true); err != nil {
		t.Fatalf("sync delete for gdrive failed: %v", err)
	}
	mu.Lock()
	gotTrashed := append([]string(nil), trashedID...)
	mu.Unlock()
	if len(gotTrashed) != 1 || gotTrashed[0] != "f-gd-1" {
		t.Fatalf("expected f-gd-1 moved to Google Drive trash, got %v", gotTrashed)
	}
	if _, statErr := os.Stat(alphaStrm); !os.IsNotExist(statErr) {
		t.Fatalf("expected Alpha.strm deleted after sync delete, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(strmRoot, "Movies", "Beta.strm")); statErr != nil {
		t.Fatalf("expected Beta.strm untouched, statErr=%v", statErr)
	}

	// 6. MoveCloudFile 在 RootID 下保持相对路径写入 cloud_file_cache（防 CK-09）
	ts := api.NewDBCloudTreeStore(database)
	adapter := &cloudExecAdapter{cGDrive: gdCli, treeStore: ts, database: database}
	mvRes, mvErr := adapter.MoveCloudFile(ctx, "gdrive", "f-gd-2", "/gd-media/Movies")
	if mvErr != nil || mvRes.CloudPath != "/gd-media/Movies/Beta.mkv" {
		t.Fatalf("MoveCloudFile failed: res=%+v err=%v", mvRes, mvErr)
	}
}
