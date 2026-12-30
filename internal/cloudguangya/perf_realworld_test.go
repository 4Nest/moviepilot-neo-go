package cloudguangya

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudGuangya_RealWorld_ExportTree_Incremental_Detail_VOD254_Create159_SelectiveCache(t *testing.T) {
	var (
		listReqPages sync.Map
		quotaCalls   atomic.Int32
		dlCalls      atomic.Int32
		vodCalls     atomic.Int32
		detailCalls  atomic.Int32
	)

	nowTS := time.Now().Unix()

	// 构造 2 页全盘数据（模拟 pageSize=500），包含：
	// - 目标隔离根 safe-root 下的 /Movies/Film.mkv
	// - 根外普通文件 outside.mkv（必须被 RootID 剪枝过滤，严禁泄露！）
	// - 悬空父目录 orphan.mkv（parentId 不存在，必须安全跳过不误拼到根目录）
	// - 环引用目录 loop-a <-> loop-b（必须防死循环安全跳过）
	page0 := []map[string]any{
		{"fileId": "safe-root", "parentId": "", "fileName": "MediaRoot", "resType": 2, "utime": nowTS - 100},
		{"fileId": "dir-movies", "parentId": "safe-root", "fileName": "Movies", "resType": 2, "utime": nowTS - 50},
		{"fileId": "f-film-1", "parentId": "dir-movies", "fileName": "Film1.mkv", "fileSize": 1024000, "resType": 1, "utime": nowTS - 10},
		{"fileId": "f-outside", "parentId": "", "fileName": "OutsideSecret.mkv", "fileSize": 999, "resType": 1, "utime": nowTS - 5},
		{"fileId": "f-orphan", "parentId": "missing-parent", "fileName": "Orphan.mkv", "fileSize": 888, "resType": 1, "utime": nowTS - 5},
		{"fileId": "loop-a", "parentId": "loop-b", "fileName": "LoopA", "resType": 2, "utime": nowTS - 5},
		{"fileId": "loop-b", "parentId": "loop-a", "fileName": "LoopB", "resType": 2, "utime": nowTS - 5},
	}
	page1 := []map[string]any{
		{"fileId": "dir-season", "parentId": "dir-movies", "fileName": "Season 1", "resType": 2, "utime": nowTS - 40},
		{"fileId": "f-film-2", "parentId": "dir-season", "fileName": "Film2.mkv", "fileSize": 2048000, "resType": 1, "utime": nowTS - 2},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			pid, _ := body["parentId"].(string)
			page := int(body["page"].(float64))
			if pid == "*" {
				listReqPages.Store(page, true)
				if page == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "msg": "success",
						"data": map[string]any{"total": len(page0) + len(page1), "list": page0},
					})
					return
				}
				if page == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "msg": "success",
						"data": map[string]any{"total": len(page0) + len(page1), "list": page1},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": len(page0) + len(page1), "list": []any{}}})
				return
			}
			// 普通目录列举（用于精细化缓存失效测试）
			if pid == "safe-root" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"total": 2, "list": []map[string]any{
						{"fileId": "dir-movies", "parentId": "safe-root", "fileName": "Movies", "resType": 2},
						{"fileId": "dir-other", "parentId": "safe-root", "fileName": "Other", "resType": 2},
					}},
				})
				return
			}
			if pid == "dir-movies" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"total": 1, "list": []map[string]any{
						{"fileId": "f-film-1", "parentId": "dir-movies", "fileName": "Film1.mkv", "fileSize": 100, "resType": 1},
					}},
				})
				return
			}
			if pid == "dir-other" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{"total": 1, "list": []map[string]any{
						{"fileId": "f-other-1", "parentId": "dir-other", "fileName": "Keep.mkv", "fileSize": 200, "resType": 1},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": 0, "list": []any{}}})
		case "/userres/v1/file/get_file_detail":
			detailCalls.Add(1)
			fid, _ := body["fileId"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"location": "Movies",
					"sizeInfo": map[string]any{"totalSize": 9999999},
					"fileInfo": map[string]any{
						"fileId":   fid,
						"parentId": "dir-movies",
						"fileName": "Big4K.mkv",
						"fileSize": 50000000000,
						"resType":  1,
						"gcid":     "ABCDEF1234567890ABCDEF1234567890ABCDEF12",
					},
				},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			dlCalls.Add(1)
			fid, _ := body["fileId"].(string)
			if fid == "f-big-254" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 254, "msg": "web non-vip size limit"})
				return
			}
			exp := time.Now().Add(50 * time.Minute).Unix()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"signedURL": fmt.Sprintf("https://cdn.guangyapan.com/%s.mkv?Expires=%d", fid, exp)},
			})
		case "/userres/v1/file/get_vod_download_url":
			vodCalls.Add(1)
			exp := time.Now().Add(50 * time.Minute).Unix()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"signedURL": fmt.Sprintf("https://vod.guangyapan.com/big4k.mkv?Expires=%d", exp)},
			})
		case "/nd.bizuserres.s/v1/file/create_dir":
			// 模拟 code=159 已存在目录直接返回 fileId 复用
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 159, "msg": "文件夹名称重复",
				"data": map[string]any{"fileId": "dir-existing-159", "fileName": body["dirName"]},
			})
		case "/nd.bizuserres.s/v1/file/move_file":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"taskId": "task-mv-1"}})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"status": 2}})
		case "/nd.bizassets.s/v1/get_assets":
			quotaCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(10 << 40), "usedSpaceSize": int64(1 << 40)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		AllowAnyHost: true,
		RateInterval: -1,
	})
	cli.SyncCredential(Credential{
		AccessToken: "gy-at-realworld",
		RootID:      "safe-root",
	})
	ctx := context.Background()

	// 1. ExportCloudTree 全盘并发分页 + RootID 剪枝 + 悬空/环防护
	items, err := cli.ExportCloudTree(ctx, "", "/")
	if err != nil {
		t.Fatalf("ExportCloudTree failed: %v", err)
	}
	byPath := make(map[string]domain.CloudItem, len(items))
	for _, it := range items {
		byPath[it.Path] = it
	}
	if _, ok := byPath["/Movies/Film1.mkv"]; !ok {
		t.Fatalf("missing /Movies/Film1.mkv in exported tree: %+v", byPath)
	}
	if _, ok := byPath["/Movies/Season 1/Film2.mkv"]; !ok {
		t.Fatalf("missing /Movies/Season 1/Film2.mkv (from concurrent page 1): %+v", byPath)
	}
	for _, forbidden := range []string{"/OutsideSecret.mkv", "/Orphan.mkv", "/LoopA", "/LoopB"} {
		if _, leaked := byPath[forbidden]; leaked {
			t.Fatalf("forbidden/outside/orphan/loop node leaked into exported tree: %s", forbidden)
		}
	}

	// 2. PollCloudChanges 增量短路验证（游标大于全部 utime 时应只拉 1 页且返回 0 变更）
	changes, _, _, err := cli.PollCloudChanges(ctx, nowTS+100)
	if err != nil {
		t.Fatalf("PollCloudChanges zero-change failed: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("expected 0 changes when cursor ahead, got %d", len(changes))
	}
	// 游标落后时应捕获新增并识别目录变更触发 needFullResync
	changes2, nextCur, needFull, err := cli.PollCloudChanges(ctx, nowTS-60)
	if err != nil || len(changes2) == 0 || !needFull || nextCur < nowTS-10 {
		t.Fatalf("unexpected incremental changes: len=%d nextCur=%d needFull=%v err=%v", len(changes2), nextCur, needFull, err)
	}

	// 3. 大文件 code=254 自动降级 get_vod_download_url
	vodLink, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "guangya", RemoteFileID: "f-big-254"})
	if err != nil || !strings.Contains(vodLink.URL, "vod.guangyapan.com") {
		t.Fatalf("expected code=254 fallback to VOD url, got link=%+v err=%v", vodLink, err)
	}
	if vodCalls.Load() != 1 || detailCalls.Load() != 1 {
		t.Fatalf("expected 1 detail + 1 vod call, got detail=%d vod=%d", detailCalls.Load(), vodCalls.Load())
	}

	// 4. create_dir code=159 直接幂等复用已有 fileId
	created, err := cli.createSingleFolder(ctx, "safe-root", "/", "ExistingDir")
	if err != nil || created.FileID != "dir-existing-159" {
		t.Fatalf("expected code=159 reuse fileId dir-existing-159, got %+v err=%v", created, err)
	}

	// 5. QuotaCached 并发折叠（8 并发只打 1 次上游）
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cli.QuotaCached(ctx); err != nil {
				t.Errorf("QuotaCached failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if quotaCalls.Load() != 1 {
		t.Fatalf("expected 8 concurrent QuotaCached collapsed to 1, got %d", quotaCalls.Load())
	}

	// 6. 精细化缓存失效：Move f-film-1 后，无关文件 f-other-1 的 linkCache 必须保持命中
	if _, err := cli.ListDir(ctx, "dir-movies", "/Movies"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ListDir(ctx, "dir-other", "/Other"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "guangya", RemoteFileID: "f-other-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "guangya", RemoteFileID: "f-film-1"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Move(ctx, []string{"f-film-1"}, "dir-other"); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	callsBefore := dlCalls.Load()
	otherLink, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "guangya", RemoteFileID: "f-other-1"})
	if err != nil || !otherLink.FromCache || dlCalls.Load() != callsBefore {
		t.Fatalf("unrelated f-other-1 linkCache must survive Move, link=%+v calls=%d->%d", otherLink, callsBefore, dlCalls.Load())
	}
}

func TestCloudGuangya_RealWorld_ConcurrentOSSMultipartUploadIntegrity(t *testing.T) {
	// 构造 9 MiB 文件（> 4 MiB 分片），触发 3 分片并发 OSS 上传并校验拼接后的完整字节与 MD5/GCID
	tmpFile := filepath.Join(t.TempDir(), "movie_9mb.mkv")
	raw := bytes.Repeat([]byte("GUANGYA-OSS-CONCURRENT-PART-1234"), 294912) // 9,437,184 bytes (9 MiB)
	if err := os.WriteFile(tmpFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		partsGot = make(map[string][]byte)
		maxConc  atomic.Int32
		curConc  atomic.Int32
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nd.bizuserres.s/v1/get_res_center_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"taskId":          "up-task-9mb",
					"objectPath":      "obj/movie_9mb.mkv",
					"bucketName":      "gy-bucket",
					"endPoint":        srv.URL,
					"accessKeyID":     "ak",
					"secretAccessKey": "sk",
					"sessionToken":    "sts",
				},
			})
		case "/userres/v1/check_can_flash_upload":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"canFlash": false}})
		case "/nd.bizuserres.s/v1/file/get_info_by_task_id":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"fileId": "fid-9mb-ok"}})
		case "/gy-bucket/obj/movie_9mb.mkv":
			if r.Method == http.MethodPost && r.URL.RawQuery == "uploads" {
				_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>uid-9mb</UploadId></InitiateMultipartUploadResult>`))
				return
			}
			if r.Method == http.MethodPut {
				c := curConc.Add(1)
				for {
					m := maxConc.Load()
					if c <= m || maxConc.CompareAndSwap(m, c) {
						break
					}
				}
				defer curConc.Add(-1)
				b, _ := io.ReadAll(r.Body)
				time.Sleep(15 * time.Millisecond)
				pn := r.URL.Query().Get("partNumber")
				mu.Lock()
				partsGot[pn] = b
				mu.Unlock()
				w.Header().Set("ETag", `"etag-`+pn+`"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploadId=") {
				_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Key>obj/movie_9mb.mkv</Key></CompleteMultipartUploadResult>`))
				return
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, AllowAnyHost: true, RateInterval: -1})
	cli.SyncCredential(Credential{AccessToken: "gy-at"})
	res, err := cli.UploadWithOptions(context.Background(), FileItem{FileID: "dir-1", Path: "/Movies"}, tmpFile, "movie_9mb.mkv", UploadOptions{})
	if err != nil {
		t.Fatalf("concurrent OSS upload failed: %v", err)
	}
	if res.FileID != "fid-9mb-ok" || res.MD5 == "" || res.GCID == "" {
		t.Fatalf("unexpected upload result: %+v", res)
	}
	if maxConc.Load() < 2 {
		t.Fatalf("expected concurrent OSS upload >=2 workers, got %d", maxConc.Load())
	}
	var assembled bytes.Buffer
	for p := 1; p <= 3; p++ {
		assembled.Write(partsGot[fmt.Sprintf("%d", p)])
	}
	if !bytes.Equal(assembled.Bytes(), raw) {
		t.Fatalf("assembled OSS multipart bytes mismatch: got=%d want=%d", assembled.Len(), len(raw))
	}
}
