package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestBatch3A_H20R0403_CloudUploadOverwriteBacksUpAndDeletesOld(t *testing.T) {
	t.Run("u115_rename_backup_then_upload_and_delete_backup", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "Movie.2024.2160p.mkv")
		payload := []byte("new-version-movie-payload-for-rapid-overwrite")
		if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()

		const (
			targetDir   = "/media/电影/测试影片 (2024)"
			targetCloud = "/media/电影/测试影片 (2024)/测试影片 (2024).mkv"
			oldFileID   = "115000111"
			newFileID   = "115000222"
		)

		var (
			mu         sync.Mutex
			files      = map[string]string{oldFileID: targetCloud}
			renamedBak string
			deletedIDs []string
			uploadSeen bool
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = r.ParseForm()
			mu.Lock()
			defer mu.Unlock()

			switch r.URL.Path {
			case "/open/folder/get_info":
				p := r.FormValue("path")
				fid := r.FormValue("file_id")
				if p == targetDir {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"state": true, "code": 0,
						"data": map[string]any{
							"file_id": "99001", "file_name": "测试影片 (2024)", "file_category": "0",
						},
					})
					return
				}
				if p != "" {
					for id, curPath := range files {
						if curPath == p {
							_ = json.NewEncoder(w).Encode(map[string]any{
								"state": true, "code": 0,
								"data": map[string]any{
									"file_id": id, "file_name": path.Base(curPath), "file_category": "1",
									"size_byte": len(payload), "pick_code": "pc-" + id,
								},
							})
							return
						}
					}
				}
				if fid != "" {
					if curPath, ok := files[fid]; ok {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"state": true, "code": 0,
							"data": map[string]any{
								"file_id": fid, "file_name": path.Base(curPath), "file_category": "1",
								"size_byte": len(payload), "pick_code": "pc-" + fid,
							},
						})
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": false, "code": 430004, "message": "not found", "data": []any{},
				})
			case "/open/ufile/update":
				fid := r.FormValue("file_id")
				newName := r.FormValue("file_name")
				curPath, ok := files[fid]
				if !ok {
					_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 430004, "message": "not found"})
					return
				}
				nextPath := path.Join(path.Dir(curPath), newName)
				files[fid] = nextPath
				if fid == oldFileID && strings.HasPrefix(newName, ".mp_bak_") {
					renamedBak = nextPath
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": map[string]any{"file_name": newName}})
			case "/open/upload/init":
				// 校验上传前旧目标已被改名为 .mp_bak_* 腾出正式路径
				if files[oldFileID] == targetCloud {
					_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 409, "message": "old target was not backed up before upload"})
					return
				}
				uploadSeen = true
				files[newFileID] = targetCloud
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"status":  2,
						"file_id": newFileID,
					},
				})
			case "/open/ufile/delete":
				fid := r.FormValue("file_ids")
				delete(files, fid)
				deletedIDs = append(deletedIDs, fid)
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli := cloud115.NewClient(cloud115.Config{
			StorageSlug:    "u115",
			OpenAPIBaseURL: srv.URL,
			WebAPIBaseURL:  srv.URL,
			APIQPS:         100,
			OpenAPI: cloud115.OpenAPICredential{
				AccessToken:  "synthetic_access_batch3a",
				RefreshToken: "synthetic_refresh_batch3a",
			},
		})
		defer cli.Close()

		adapter := &cloudExecAdapter{client: cli, database: database}
		rel, err := domain.NewMediaRelPath("电影/测试影片 (2024)/测试影片 (2024).mkv")
		if err != nil {
			t.Fatal(err)
		}
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{
				LocalRoot: filepath.Join(tmpDir, "local"),
				CloudRoot: "/media",
				StrmRoot:  filepath.Join(tmpDir, "strm"),
			},
			CloudExec: adapter,
			StrmStore: database,
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "u115",
			StorageSlug:   "u115",
			MediaRelPath:  rel,
			Mode:          chain.TransferModeLocalUpload115,
			OverwriteMode: "always",
		})
		if err != nil || out == nil || !out.Status || out.RemoteFileID != newFileID {
			t.Fatalf("云端覆盖上传应成功: out=%+v err=%v", out, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if !uploadSeen || renamedBak == "" {
			t.Fatalf("应先将旧目标改名备份再上传: uploadSeen=%v renamedBak=%q", uploadSeen, renamedBak)
		}
		if len(deletedIDs) != 1 || deletedIDs[0] != oldFileID {
			t.Fatalf("应按备份路径通过 Fail-Closed 校验删除旧文件 %s，实际 deletedIDs=%v", oldFileID, deletedIDs)
		}
		if _, oldStillExists := files[oldFileID]; oldStillExists {
			t.Fatalf("旧文件 %s 应已物理删除", oldFileID)
		}
		if files[newFileID] != targetCloud {
			t.Fatalf("新文件 %s 应保留在 %s，实际=%q", newFileID, targetCloud, files[newFileID])
		}
	})

	t.Run("u139_refuse_conflict_avoided_and_restored_on_upload_error", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "Movie.2024.mkv")
		if err := os.WriteFile(srcFile, []byte("u139-payload"), 0o644); err != nil {
			t.Fatal(err)
		}

		const targetCloud = "/media/Movie (2024)/Movie (2024).mkv"
		var failUpload atomic.Bool
		var mu sync.Mutex
		files := map[string]string{"139-old": targetCloud}
		var deleted []string

		exec := &batch3aRefuseCloudExec{
			mu:         &mu,
			files:      files,
			failUpload: &failUpload,
			deleted:    &deleted,
		}
		rel, err := domain.NewMediaRelPath("Movie (2024)/Movie (2024).mkv")
		if err != nil {
			t.Fatal(err)
		}
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: tmpDir, CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
			CloudExec: exec,
		})
		defer tc.Close()

		// 1. 上传失败时，旧目标必须从 .mp_bak_* 自动恢复原名
		failUpload.Store(true)
		if _, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "u139",
			StorageSlug:   "u139",
			MediaRelPath:  rel,
			Mode:          chain.TransferModeLocalUpload139,
			OverwriteMode: "always",
		}); err == nil {
			t.Fatal("预期上传失败返回 error")
		}
		mu.Lock()
		if files["139-old"] != targetCloud {
			mu.Unlock()
			t.Fatalf("上传失败时旧目标应恢复原名 %s，实际=%q", targetCloud, files["139-old"])
		}
		mu.Unlock()

		// 2. 上传成功时，因已先改名备份，不再触发 139 refuse 冲突，且成功后删除备份旧文件
		failUpload.Store(false)
		out, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcFile,
			DestStorage:   "u139",
			StorageSlug:   "u139",
			MediaRelPath:  rel,
			Mode:          chain.TransferModeLocalUpload139,
			OverwriteMode: "always",
		})
		if err != nil || out == nil || !out.Status {
			t.Fatalf("u139 覆盖上传应成功避开 refuse 冲突: out=%+v err=%v", out, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deleted) != 1 || deleted[0] != "139-old" {
			t.Fatalf("u139 覆盖成功后应删除旧目标备份，实际 deleted=%v", deleted)
		}
		if files["139-new"] != targetCloud {
			t.Fatalf("u139 新文件应位于 %s，实际=%q", targetCloud, files["139-new"])
		}
	})
}

type batch3aRefuseCloudExec struct {
	mu         *sync.Mutex
	files      map[string]string
	failUpload *atomic.Bool
	deleted    *[]string
}

func (e *batch3aRefuseCloudExec) UploadToCloud(ctx context.Context, slug, localPath, cloudPath string) (*chain.CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, slug, localPath, cloudPath, chain.CloudUploadOptions{})
}

func (e *batch3aRefuseCloudExec) UploadToCloudWithOptions(_ context.Context, _, _, cloudPath string, opts chain.CloudUploadOptions) (*chain.CloudUploadResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.files {
		if path.Clean(p) == path.Clean(cloudPath) {
			return nil, errors.New("cloud139 fileRenameMode=refuse: duplicate target exists")
		}
	}
	if opts.RapidOnly {
		return &chain.CloudUploadResult{Rapid: false, NeedUpload: true, CloudPath: cloudPath}, nil
	}
	if e.failUpload.Load() {
		return nil, errors.New("simulated u139 upload outage")
	}
	e.files["139-new"] = cloudPath
	return &chain.CloudUploadResult{RemoteFileID: "139-new", CloudPath: cloudPath, FileSize: 12}, nil
}

func (e *batch3aRefuseCloudExec) RenameCloudFile(_ context.Context, _, fid, newName string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.files[fid]
	if !ok {
		return errors.New("not found")
	}
	next := path.Join(path.Dir(cur), newName)
	for otherID, p := range e.files {
		if otherID != fid && path.Clean(p) == path.Clean(next) {
			return errors.New("duplicate name")
		}
	}
	e.files[fid] = next
	return nil
}

func (e *batch3aRefuseCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	return nil, errors.New("not implemented")
}

func (e *batch3aRefuseCloudExec) StatCloudPath(_ context.Context, _, cloudPath string) (*chain.CloudFileStat, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for fid, p := range e.files {
		if path.Clean(p) == path.Clean(cloudPath) {
			return &chain.CloudFileStat{RemoteFileID: fid, Size: 10}, nil
		}
	}
	return nil, nil
}

func (e *batch3aRefuseCloudExec) DeleteCloudFile(_ context.Context, _, fid, cloudPath string, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	// 严格模拟 Fail-Closed 路径归属校验
	cur, ok := e.files[fid]
	if !ok || path.Clean(cur) != path.Clean(cloudPath) {
		return errors.New("fail-closed path/file_id mismatch")
	}
	delete(e.files, fid)
	*e.deleted = append(*e.deleted, fid)
	return nil
}

func TestBatch3A_H20R0404_TransferLocalLinkCopyReplacesTargetSymlink(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "downloads")
	libDir := filepath.Join(tmpDir, "library")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(srcDir, "Show.S01E01.mkv")
	wantContent := []byte("video-content-batch3a-h20r0404")
	if err := os.WriteFile(srcFile, wantContent, 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &localTransferExecutor{}
	dstLink := filepath.Join(libDir, "Show - S01E01 (link).mkv")
	dstCopy := filepath.Join(libDir, "Show - S01E01 (copy).mkv")

	if _, _, err := exec.TransferLocalWithOutcome(ctx, srcFile, dstLink, chain.TransferModeLocalSoftlink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := exec.TransferLocalWithOutcome(ctx, srcFile, dstCopy, chain.TransferModeLocalSoftlink); err != nil {
		t.Fatal(err)
	}

	if _, _, err := exec.TransferLocalWithOutcome(ctx, srcFile, dstLink, chain.TransferModeLocalLink); err != nil {
		t.Fatalf("TransferLocalWithOutcome(link) failed: %v", err)
	}
	if _, _, err := exec.TransferLocalWithOutcome(ctx, srcFile, dstCopy, chain.TransferModeLocalCopy); err != nil {
		t.Fatalf("TransferLocalWithOutcome(copy) failed: %v", err)
	}

	for _, dst := range []string{dstLink, dstCopy} {
		fi, err := os.Lstat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("目标 %s 不应仍为软链，实际 mode=%v", dst, fi.Mode())
		}
	}

	// 删除源文件后，硬链与复制的媒体库文件均必须完好可读
	if err := os.Remove(srcFile); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{dstLink, dstCopy} {
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("删除源文件后目标 %s 应仍可读: %v", dst, err)
		}
		if !bytes.Equal(got, wantContent) {
			t.Fatalf("目标 %s 内容不匹配: got=%q want=%q", dst, got, wantContent)
		}
	}
}

func TestBatch3A_H20R0405_OfflineCloudCompanionExcludesLongerVideoStem(t *testing.T) {
	siblings := []cloud115.FileItem{
		{FileID: "vid-short", Name: "Show.S01E01.mkv", Path: "/Offline/Show.S01E01.mkv"},
		{FileID: "vid-long", Name: "Show.S01E01.Director.Cut.mkv", Path: "/Offline/Show.S01E01.Director.Cut.mkv"},
		{FileID: "sub-short", Name: "Show.S01E01.chs.ass", Path: "/Offline/Show.S01E01.chs.ass"},
		{FileID: "sub-long", Name: "Show.S01E01.Director.Cut.chs.ass", Path: "/Offline/Show.S01E01.Director.Cut.chs.ass"},
	}
	shortComps := matchOfflineCloudCompanions(
		offlineVideoCandidate{FileID: "vid-short", Name: "Show.S01E01.mkv", Path: "/Offline/Show.S01E01.mkv"},
		"Show - S01E01.mkv",
		siblings,
	)
	if len(shortComps) != 1 || shortComps[0].RemoteFileID != "sub-short" {
		t.Fatalf("离线整理短主干视频仅应匹配 sub-short，实际=%+v", shortComps)
	}
	longComps := matchOfflineCloudCompanions(
		offlineVideoCandidate{FileID: "vid-long", Name: "Show.S01E01.Director.Cut.mkv", Path: "/Offline/Show.S01E01.Director.Cut.mkv"},
		"Show - S01E01 - DC.mkv",
		siblings,
	)
	if len(longComps) != 1 || longComps[0].RemoteFileID != "sub-long" {
		t.Fatalf("离线整理长主干视频应匹配 sub-long，实际=%+v", longComps)
	}
}

func TestBatch3A_H20R0406_RenamingFalseRespectedByMonitorAndTransferJob(t *testing.T) {
	t.Run("DirectoryMonitorPreservesOriginalFilename", func(t *testing.T) {
		ctx := context.Background()
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		dlDir := filepath.Join(base, "downloads")
		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := app.DB.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":                    "no_rename_monitor",
				"priority":                0,
				"download_path":           dlDir,
				"library_storage":         "local",
				"library_path":            libDir,
				"monitor_type":            "monitor",
				"transfer_type":           "copy",
				"media_type":              "电影",
				"renaming":                false,
				"scraping":                false,
				"library_type_folder":     false,
				"library_category_folder": false,
			},
		}); err != nil {
			t.Fatal(err)
		}

		origName := "My.Custom.Untouched.Movie.2024.1080p.x265-GRP.mkv"
		srcPath := filepath.Join(dlDir, origName)
		if err := os.WriteFile(srcPath, []byte("movie-payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldMod := time.Now().Add(-2 * time.Minute)
		if err := os.Chtimes(srcPath, oldMod, oldMod); err != nil {
			t.Fatal(err)
		}

		mc := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"my custom untouched movie": {Type: domain.MediaTypeMovie, Title: "Renamed Movie", Year: "2024", TMDBID: 950401},
				},
			},
		)
		deps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			MediaChain:       mc,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    app.TransferChain,
			DefaultMediaRoot: libDir,
		}
		if err := runDirectoryMonitorWithOptions(ctx, deps, func(float64, string, map[string]any) {}, directoryMonitorOptions{
			StableWindow: time.Millisecond,
			NowFn:        time.Now,
		}); err != nil {
			t.Fatalf("runDirectoryMonitorWithOptions failed: %v", err)
		}

		expectedUntouched := filepath.Join(libDir, origName)
		if _, err := os.Stat(expectedUntouched); err != nil {
			t.Fatalf("renaming=false 时目录监控应精确保留原文件名落盘至 %s: %v", expectedUntouched, err)
		}
	})

	t.Run("DownloadTransferJobPreservesOriginalFilename", func(t *testing.T) {
		ctx := context.Background()
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		dlDir := filepath.Join(base, "downloads")
		libDir := filepath.Join(base, "library")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}

		origName := "Raw.Downloader.Release.2024.2160p.REMUX-GRP.mkv"
		srcPath := filepath.Join(dlDir, origName)
		if err := os.WriteFile(srcPath, []byte("dl-movie-payload"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := app.DB.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":                    "no_rename_dl",
				"priority":                0,
				"download_path":           dlDir,
				"library_storage":         "local",
				"library_path":            libDir,
				"monitor_type":            "downloader",
				"transfer_type":           "copy",
				"media_type":              "电影",
				"renaming":                false,
				"scraping":                false,
				"library_type_folder":     true,
				"library_category_folder": false,
			},
		}); err != nil {
			t.Fatal(err)
		}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-batch3a", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
			PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlDir}},
		}, &stubDownloaderDriver{
			name: "qb-batch3a",
			torrents: []downloader.TorrentItem{
				{
					Hash:        "1234567890abcdef1234567890abcdef12345678",
					Name:        origName,
					Progress:    100,
					IsCompleted: true,
					SavePath:    "/dl",
					ContentPath: "/dl/" + origName,
					Tags:        []string{"MoviePilot"},
				},
			},
		})

		mc := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"raw downloader release": {Type: domain.MediaTypeMovie, Title: "Renamed DL Movie", Year: "2024", TMDBID: 950402},
				},
			},
		)
		deps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			Downloader:       dlMgr,
			MediaChain:       mc,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    app.TransferChain,
			DefaultMediaRoot: libDir,
		}
		if err := runTransferJob(ctx, deps, nil); err != nil {
			t.Fatalf("runTransferJob failed: %v", err)
		}

		expectedUntouched := filepath.Join(libDir, "电影", origName)
		if _, err := os.Stat(expectedUntouched); err != nil {
			t.Fatalf("renaming=false 时下载整理应保留原文件名并仅附加类型目录 %s: %v", expectedUntouched, err)
		}
	})
}

func TestBatch3A_H20R0411_LocalBDMVOverwriteAtomicPreserveOldAndSourceOnFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("mid_copy_permission_failure_preserves_old_bdmv_and_leaves_no_partial", func(t *testing.T) {
		tmp := t.TempDir()
		libRoot := filepath.Join(tmp, "library")
		srcBD := filepath.Join(tmp, "downloads", "MovieBD (2024)")
		dstBD := filepath.Join(libRoot, "MovieBD (2024)")

		if err := os.MkdirAll(filepath.Join(srcBD, "BDMV", "STREAM"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcBD, "BDMV", "STREAM", "00000.m2ts"), []byte(strings.Repeat("N", 4096)), 0o644); err != nil {
			t.Fatal(err)
		}
		unreadable := filepath.Join(srcBD, "BDMV", "STREAM", "zzzz.m2ts")
		if err := os.WriteFile(unreadable, []byte(strings.Repeat("Z", 4096)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })

		oldStream := filepath.Join(dstBD, "BDMV", "STREAM", "old.m2ts")
		if err := os.MkdirAll(filepath.Dir(oldStream), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(oldStream, []byte("OLD_INTACT_DISC_STREAM"), 0o644); err != nil {
			t.Fatal(err)
		}
		poster := filepath.Join(dstBD, "poster.jpg")
		if err := os.WriteFile(poster, []byte("POSTER"), 0o644); err != nil {
			t.Fatal(err)
		}

		rel, err := domain.NewMediaRelPath("MovieBD (2024)")
		if err != nil {
			t.Fatal(err)
		}
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/movies"},
			LocalExec: &localTransferExecutor{},
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       srcBD,
			DestStorage:   "local",
			Mode:          chain.TransferModeLocalCopy,
			OverwriteMode: "always",
			MediaRelPath:  rel,
		})
		if err == nil || (out != nil && out.Status) {
			t.Fatalf("expected mid-copy permission failure, got out=%+v err=%v", out, err)
		}

		oldData, rerr := os.ReadFile(oldStream)
		if rerr != nil || string(oldData) != "OLD_INTACT_DISC_STREAM" {
			t.Fatalf("拷贝失败时旧 BDMV 原盘必须完好无损，实际 err=%v data=%q", rerr, oldData)
		}
		if _, statErr := os.Stat(filepath.Join(dstBD, "BDMV", "STREAM", "00000.m2ts")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("拷贝失败时目标绝不能残留半成品 00000.m2ts，statErr=%v", statErr)
		}
		if _, statErr := os.Stat(poster); statErr != nil {
			t.Fatalf("同目录非 BDMV 海报应完好保留: %v", statErr)
		}
		entries, err := os.ReadDir(libRoot)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".mp-dir-tmp-") {
				t.Fatalf("不应残留临时 staging 目录: %s", ent.Name())
			}
		}
	})

	runConflictSub := func(t *testing.T, mode chain.TransferMode) {
		t.Helper()
		tmp := t.TempDir()
		libRoot := filepath.Join(tmp, "media_lib")
		rel, err := domain.NewMediaRelPath("外语电影/星际穿越 (2014) {tmdb-157336}")
		if err != nil {
			t.Fatal(err)
		}
		destDir := filepath.Join(libRoot, filepath.FromSlash(rel.String()))

		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/movies"},
			LocalExec: &localTransferExecutor{},
		})
		defer tc.Close()

		oldSrc := filepath.Join(tmp, "Interstellar.Old.BluRay")
		createMinimalBlurayDisc(t, oldSrc, bytes.Repeat([]byte("OLD-STREAM"), 64))
		if _, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:   "local",
			SrcPath:      oldSrc,
			DestStorage:  "local",
			DestRoot:     libRoot,
			MediaRelPath: rel,
			Mode:         chain.TransferModeLocalCopy,
		}); err != nil {
			t.Fatalf("预置旧原盘失败: %v", err)
		}
		oldMarkerFile := filepath.Join(destDir, "BDMV", "STREAM", "00099.m2ts")
		if err := os.WriteFile(oldMarkerFile, []byte("old-unique-m2ts"), 0o644); err != nil {
			t.Fatal(err)
		}
		extraKeepDir := filepath.Join(destDir, "ZZ_EXTRA")
		if err := os.MkdirAll(extraKeepDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extraKeepDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		newSrc := filepath.Join(tmp, "Interstellar.New.BluRay")
		createMinimalBlurayDisc(t, newSrc, bytes.Repeat([]byte("NEW-STREAM"), 128))
		if err := os.WriteFile(filepath.Join(newSrc, "ZZ_EXTRA"), []byte("conflict-file"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, execErr := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       newSrc,
			DestStorage:   "local",
			DestRoot:      libRoot,
			MediaRelPath:  rel,
			Mode:          mode,
			OverwriteMode: "always",
		}); execErr == nil {
			t.Fatalf("预期文件/目录冲突覆盖失败(mode=%s)，但返回成功", mode)
		}

		if got, err := os.ReadFile(oldMarkerFile); err != nil || string(got) != "old-unique-m2ts" {
			t.Fatalf("mode=%s 覆盖失败后旧原盘 00099.m2ts 必须完好保留: err=%v got=%q", mode, err, got)
		}
		if got, err := os.ReadFile(filepath.Join(destDir, "BDMV", "STREAM", "00001.m2ts")); err != nil || !bytes.Equal(got, bytes.Repeat([]byte("OLD-STREAM"), 64)) {
			t.Fatalf("mode=%s 覆盖失败后目标 00001.m2ts 必须仍为旧内容而非新半成品: err=%v len=%d", mode, err, len(got))
		}
		if _, err := os.Stat(filepath.Join(extraKeepDir, "keep.txt")); err != nil {
			t.Fatalf("共存目录 ZZ_EXTRA/keep.txt 应完好保留: %v", err)
		}
		if mode == chain.TransferModeLocalMove {
			if got, err := os.ReadFile(filepath.Join(newSrc, "BDMV", "STREAM", "00001.m2ts")); err != nil || !bytes.Equal(got, bytes.Repeat([]byte("NEW-STREAM"), 128)) {
				t.Fatalf("mode=move 覆盖失败后源目录文件必须完整保留不撕裂: err=%v len=%d", err, len(got))
			}
		}
	}

	t.Run("copy_conflict_atomic_rollback", func(t *testing.T) {
		runConflictSub(t, chain.TransferModeLocalCopy)
	})
	t.Run("move_conflict_atomic_rollback_and_source_intact", func(t *testing.T) {
		runConflictSub(t, chain.TransferModeLocalMove)
	})

	t.Run("normal_bdmv_overwrite_replaces_old_and_keeps_poster", func(t *testing.T) {
		tmp := t.TempDir()
		libRoot := filepath.Join(tmp, "library")
		rel, err := domain.NewMediaRelPath("MovieBD (2024)")
		if err != nil {
			t.Fatal(err)
		}
		dstBD := filepath.Join(libRoot, "MovieBD (2024)")
		if err := os.MkdirAll(filepath.Join(dstBD, "BDMV", "STREAM"), 0o755); err != nil {
			t.Fatal(err)
		}
		oldMarker := filepath.Join(dstBD, "BDMV", "STREAM", "old.m2ts")
		if err := os.WriteFile(oldMarker, []byte("OLD"), 0o644); err != nil {
			t.Fatal(err)
		}
		poster := filepath.Join(dstBD, "poster.jpg")
		if err := os.WriteFile(poster, []byte("POSTER"), 0o644); err != nil {
			t.Fatal(err)
		}

		newSrc := filepath.Join(tmp, "downloads", "MovieBD.New")
		createMinimalBlurayDisc(t, newSrc, []byte("NEW_DISC_DATA"))

		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/movies"},
			LocalExec: &localTransferExecutor{},
		})
		defer tc.Close()

		out, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:    "local",
			SrcPath:       newSrc,
			DestStorage:   "local",
			Mode:          chain.TransferModeLocalMove,
			OverwriteMode: "always",
			MediaRelPath:  rel,
		})
		if err != nil || out == nil || !out.Status {
			t.Fatalf("正常 BDMV move 覆盖应成功: out=%+v err=%v", out, err)
		}
		if _, err := os.Stat(oldMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("覆盖成功后旧 BDMV 流 old.m2ts 应被干净替换，statErr=%v", err)
		}
		if got, err := os.ReadFile(filepath.Join(dstBD, "BDMV", "STREAM", "00001.m2ts")); err != nil || string(got) != "NEW_DISC_DATA" {
			t.Fatalf("新 BDMV 主流应落盘，err=%v got=%q", err, got)
		}
		if _, err := os.Stat(poster); err != nil {
			t.Fatalf("共存 poster.jpg 应完整保留: %v", err)
		}
		if _, err := os.Stat(newSrc); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("move 成功后源目录应已清空删除，statErr=%v", err)
		}
	})
}
