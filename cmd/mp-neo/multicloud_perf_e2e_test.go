package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestMultiCloud_E2E_GuangyaTreeSync_DetailAudit_PooledMediaInfo_Registry(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "e2e.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	var (
		gyDetailCalls atomic.Int32
		gyListCalls   atomic.Int32
		rangeReqBytes atomic.Int64
		mediaServeCnt atomic.Int32
	)
	nowTS := time.Now().Unix()

	// 构造最小合法 MKV 魔数头（256 KiB 内即可识别，验证两段式最小 Range 探测不拉 4 MiB！）
	mkvHead := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, bytes.Repeat([]byte("V_MPEGH/ISO/HEVC"), 64)...)
	mkvPayload := append(mkvHead, make([]byte, 512*1024)...)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/media/") {
			mediaServeCnt.Add(1)
			rng := r.Header.Get("Range")
			// 校验首轮 Range 请求上限不超过 256 KiB（bytes=0-262143）
			if rng == "bytes=0-262143" {
				rangeReqBytes.Add(262144)
				w.Header().Set("Content-Type", "video/x-matroska")
				w.Header().Set("Content-Range", "bytes 0-262143/525316")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(mkvPayload[:262144])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mkvPayload)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			gyListCalls.Add(1)
			pid, _ := body["parentId"].(string)
			if pid == "*" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 3,
						"list": []map[string]any{
							{"fileId": "d-gy-media", "parentId": "", "fileName": "gy-media", "resType": 2, "utime": nowTS},
							{"fileId": "f-gy-1", "parentId": "d-gy-media", "fileName": "Demo.2026.mkv", "fileSize": 525316, "resType": 1, "utime": nowTS},
							{"fileId": "f-gy-2", "parentId": "d-gy-media", "fileName": "Demo2.2026.mkv", "fileSize": 525316, "resType": 1, "utime": nowTS},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": 1, "list": []map[string]any{
					{"fileId": "d-gy-media", "parentId": "", "fileName": "gy-media", "resType": 2},
				}},
			})
		case "/userres/v1/file/get_file_detail":
			gyDetailCalls.Add(1)
			fid, _ := body["fileId"].(string)
			if fid == "f-gy-moved" {
				// 模拟文件已迁移到新路径，触发 stale_moved 检测
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"location": "OtherDir",
						"fileInfo": map[string]any{
							"fileId": "f-gy-moved", "parentId": "d-other", "fileName": "Demo.2026.mkv", "fileSize": 525316, "resType": 1,
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"location": "gy-media",
					"fileInfo": map[string]any{
						"fileId": fid, "parentId": "d-gy-media", "fileName": "Demo.2026.mkv", "fileSize": 525316, "resType": 1,
					},
				},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			fid, _ := body["fileId"].(string)
			exp := time.Now().Add(30 * time.Minute).Unix()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"signedURL": srv.URL + "/media/" + fid + ".mkv?Expires=" + time.Unix(exp, 0).Format("20060102")},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{APIBaseURL: srv.URL, AllowAnyHost: true, RateInterval: -1})
	gyCli.SyncCredential(cloudguangya.Credential{AccessToken: "gy-at-e2e"})

	c139Cli := cloud139.NewClient(cloud139.Config{MinRequestInterval: -1, AllowAnyHost: true})

	// 1. 验证 CloudRegistry 统一调度
	reg := &multiCloudLinkResolver{c139: c139Cli, cGuangya: gyCli}
	if drv, derr := reg.Driver("guangyapan"); derr != nil || drv.Slug() != domain.CloudSlugGuangya {
		t.Fatalf("CloudRegistry alias resolve failed: drv=%v err=%v", drv, derr)
	}

	// 2. 验证光鸭开放 GenerateModeDirectoryTree 端到端 STRM 生成 + cloud_file_cache 批量落库
	strmRoot := filepath.Join(tmpDir, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/gy-media",
			StrmRoot:  strmRoot,
		},
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           database,
	})
	gen := newStrmGenerator(writer, database, nil, c139Cli, nil, gyCli)

	status, err := gen.RunSync(ctx, strm.GenerateRequest{
		Mode: strm.GenerateModeDirectoryTree,
		Mappings: []strm.SyncMapping{
			{ID: "m-gy", StorageSlug: "guangya", CloudDir: "/gy-media", StrmDir: strmRoot, Enabled: true},
		},
		NumThreads: 2,
	})
	if err != nil {
		t.Fatalf("guangya directory_tree RunSync failed: %v", err)
	}
	if status.Created != 2 {
		t.Fatalf("expected 2 strm files created via guangya directory_tree, got %+v", status)
	}
	if _, statErr := os.Stat(filepath.Join(strmRoot, "Demo.2026.strm")); statErr != nil {
		t.Fatalf("expected Demo.2026.strm generated: %v", statErr)
	}
	// 验证已同步回写 cloud_file_cache
	if cached, cerr := database.GetCloudFileCacheByID(ctx, "guangya", "f-gy-1"); cerr != nil || cached == nil {
		t.Fatalf("expected cloud_file_cache populated by guangya directory_tree, cached=%+v err=%v", cached, cerr)
	}

	// 3. 验证光鸭存在性核验优先走 O(1) GetFileDetail（零额外 ListDir 回源）
	checker := newCloudExistenceCheckerEx(database, nil, c139Cli, false, gyCli)
	listBefore := gyListCalls.Load()
	res, err := checker(ctx, &domain.StrmRecord{
		StorageSlug:  "guangya",
		RemoteFileID: "f-gy-1",
		CloudPath:    "/gy-media/Demo.2026.mkv",
	})
	if err != nil || !res.Exists || gyDetailCalls.Load() != 1 || gyListCalls.Load() != listBefore {
		t.Fatalf("expected O(1) GetFileDetail hit without ListDir, res=%+v detail=%d list=%d->%d err=%v",
			res, gyDetailCalls.Load(), listBefore, gyListCalls.Load(), err)
	}

	// 4. 验证三云 MediaInfo 分池并发补全 + 256 KiB 最小 Range 探头
	prober := strm.NewMediaInfoProber(database, reg)
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""
	probed, failed := runPendingMediaInfoBackfill(ctx, database, prober, nil, c139Cli, 20, nil, gyCli)
	if probed != 2 || failed != 0 {
		t.Fatalf("expected 2 guangya MediaInfo probed via pooled backfill, got probed=%d failed=%d", probed, failed)
	}
	if rangeReqBytes.Load() != 2*262144 || mediaServeCnt.Load() != 2 {
		t.Fatalf("expected 2 minimal 256KiB Range probes (total 512KiB, not 8MiB), bytes=%d reqs=%d",
			rangeReqBytes.Load(), mediaServeCnt.Load())
	}
}

func TestCloudGuangya_CK09_MoveCloudFilePreservesRelativePathUnderRootID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{"fileId": "dir-movies", "parentId": "safe-root", "fileName": "Movies", "resType": 2},
					},
				},
			})
		case "/nd.bizuserres.s/v1/file/move_file":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"taskId": "task-1"}})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"status": 2}})
		case "/userres/v1/file/get_file_detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"location": "/MediaRoot/Movies",
					"fileInfo": map[string]any{
						"fileId": "file-moved-1", "parentId": "dir-movies",
						"fileName": "Demo.2026.mkv", "fileSize": 4096, "resType": 1,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{APIBaseURL: srv.URL, AllowAnyHost: true, RateInterval: -1})
	gyCli.SyncCredential(cloudguangya.Credential{AccessToken: "gy-at", RootID: "safe-root"})
	ts := cloud115.NewMemoryTreeStore()
	adapter := &cloudExecAdapter{cGuangya: gyCli, treeStore: ts}

	ctx := context.Background()
	res, err := adapter.MoveCloudFile(ctx, "guangya", "file-moved-1", "/Movies")
	if err != nil {
		t.Fatalf("CK-09: MoveCloudFile failed: %v", err)
	}
	if res.CloudPath != "/Movies/Demo.2026.mkv" {
		t.Fatalf("CK-09: expected relative CloudPath /Movies/Demo.2026.mkv, got %q", res.CloudPath)
	}
	node, err := ts.GetByFileID(ctx, "guangya", "file-moved-1")
	if err != nil || node == nil || node.CloudPath != "/Movies/Demo.2026.mkv" {
		t.Fatalf("CK-09: treeStore must store relative CloudPath /Movies/Demo.2026.mkv, got=%+v err=%v", node, err)
	}
}
