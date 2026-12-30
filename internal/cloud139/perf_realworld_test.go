package cloud139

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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloud139_RealWorld_LinkCacheSingleflight_Quota_SelectiveInvalidate_ConcurrentUpload(t *testing.T) {
	var (
		dlCalls    atomic.Int32
		quotaCalls atomic.Int32
		listCalls  atomic.Int32
		partMu     sync.Mutex
		partData   = make(map[string][]byte)
		maxConc    atomic.Int32
		curConc    atomic.Int32
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/quota":
			quotaCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"diskSize":     102400,
					"freeDiskSize": 51200,
				},
			})
		case r.URL.Path == "/hcy/file/getDownloadUrl":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			fid, _ := body["fileId"].(string)
			dlCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
			exp := time.Now().Add(45 * time.Minute).Unix()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"url": fmt.Sprintf("https://cdn.yun.139.com/dl/%s.mkv?Expires=%d", fid, exp),
				},
			})
		case r.URL.Path == "/hcy/file/list":
			listCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			// 验证不再请求冗余缩略图
			if thumbs, ok := body["imageThumbnailStyleList"].([]any); ok && len(thumbs) > 0 {
				t.Errorf("expected empty imageThumbnailStyleList, got %+v", thumbs)
			}
			pid, _ := body["parentFileId"].(string)
			items := []map[string]any{}
			switch pid {
			case "/":
				items = []map[string]any{
					{"fileId": "d-movies", "name": "Movies", "type": "folder"},
					{"fileId": "d-anime", "name": "Anime", "type": "folder"},
					{"fileId": "d-tv", "name": "TV", "type": "folder"},
				}
			case "d-movies":
				items = []map[string]any{
					{"fileId": "f-movie-a", "name": "A.mkv", "type": "file", "size": 1000},
				}
			case "d-anime":
				items = []map[string]any{
					{"fileId": "f-anime-b", "name": "B.mkv", "type": "file", "size": 2000},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"items": items, "nextPageCursor": ""},
			})
		case r.URL.Path == "/hcy/file/batchMove":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case r.URL.Path == "/hcy/file/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			partInfos, _ := body["partInfos"].([]any)
			respParts := make([]map[string]any, 0, len(partInfos))
			for i := range partInfos {
				pn := i + 1
				respParts = append(respParts, map[string]any{
					"partNumber": pn,
					"uploadUrl":  fmt.Sprintf("%s/oss/part/%d", srv.URL, pn),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"fileId":    "f-uploaded-1",
					"uploadId":  "up-1",
					"name":      body["name"],
					"partInfos": respParts,
				},
			})
		case r.URL.Path == "/hcy/file/complete":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case len(r.URL.Path) > len("/oss/part/") && r.URL.Path[:len("/oss/part/")] == "/oss/part/":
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
			partMu.Lock()
			partData[r.URL.Path] = b
			partMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		QuotaURL:           srv.URL + "/quota",
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})
	ctx := context.Background()

	// 1. 并发 8 路播放 Range/HEAD 302 签发应折叠为 1 次上游调用，随后命中缓存
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
				StorageSlug:  "u139",
				RemoteFileID: "f-movie-a",
			})
			if err != nil || link == nil || link.URL == "" {
				t.Errorf("concurrent ResolveDirectLink failed: link=%+v err=%v", link, err)
			}
		}()
	}
	wg.Wait()
	if dlCalls.Load() != 1 {
		t.Fatalf("expected 8 concurrent ResolveDirectLink collapsed to 1 upstream call, got %d", dlCalls.Load())
	}

	// PrewarmDirectLink 真实预热 f-anime-b，紧接播放应 0 上游命中缓存
	if err := cli.PrewarmDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u139", RemoteFileID: "f-anime-b"}); err != nil {
		t.Fatalf("PrewarmDirectLink failed: %v", err)
	}
	if dlCalls.Load() != 2 {
		t.Fatalf("expected 2 total dlCalls after prewarm, got %d", dlCalls.Load())
	}
	linkB, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u139", RemoteFileID: "f-anime-b"})
	if err != nil || !linkB.FromCache || dlCalls.Load() != 2 {
		t.Fatalf("expected f-anime-b hit linkCache after prewarm, link=%+v calls=%d err=%v", linkB, dlCalls.Load(), err)
	}

	// 2. 10 并发 Quota 折叠为 1 次上游请求
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cli.Quota(ctx); err != nil {
				t.Errorf("concurrent Quota failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if quotaCalls.Load() != 1 {
		t.Fatalf("expected 10 concurrent Quota calls collapsed to 1, got %d", quotaCalls.Load())
	}

	// 3. 精细化缓存失效：先缓存 /Movies 与 /Anime，再 Move f-movie-a 至 d-tv，无关文件 f-anime-b 的直链缓存不得被砸空
	if _, err := cli.ListDir(ctx, "d-movies", "/Movies"); err != nil {
		t.Fatalf("list /Movies: %v", err)
	}
	if _, err := cli.ListDir(ctx, "d-anime", "/Anime"); err != nil {
		t.Fatalf("list /Anime: %v", err)
	}
	if _, err := cli.ListDir(ctx, "/", "/"); err != nil {
		t.Fatalf("list /: %v", err)
	}
	// O(1) idIndex 反查验证
	if cached, ok := cli.LookupCachedItemByID("f-movie-a"); !ok || cached.Path != "/Movies/A.mkv" {
		t.Fatalf("expected O(1) idIndex hit for f-movie-a, got=%+v ok=%v", cached, ok)
	}
	if err := cli.Move(ctx, []string{"f-movie-a"}, "d-tv"); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	// f-anime-b 直链缓存应保留命中（零上游请求）
	beforeCalls := dlCalls.Load()
	linkBAfter, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u139", RemoteFileID: "f-anime-b"})
	if err != nil || !linkBAfter.FromCache || dlCalls.Load() != beforeCalls {
		t.Fatalf("unrelated f-anime-b linkCache must survive Move of f-movie-a, link=%+v calls=%d->%d", linkBAfter, beforeCalls, dlCalls.Load())
	}
	// f-movie-a 自身直链应已精确失效并重新签发
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u139", RemoteFileID: "f-movie-a"}); err != nil {
		t.Fatalf("re-resolve moved f-movie-a failed: %v", err)
	}
	if dlCalls.Load() != beforeCalls+1 {
		t.Fatalf("moved f-movie-a should be invalidated and re-fetched once, got calls %d->%d", beforeCalls, dlCalls.Load())
	}

	// 4. 切号后严禁复用旧账号 linkCache
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13900139000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})
	beforeSwitch := dlCalls.Load()
	linkAfterSwitch, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u139", RemoteFileID: "f-anime-b"})
	if err != nil || linkAfterSwitch.FromCache || dlCalls.Load() != beforeSwitch+1 {
		t.Fatalf("account switch must invalidate old linkCache, link=%+v calls=%d->%d", linkAfterSwitch, beforeSwitch, dlCalls.Load())
	}

	// 5. 多分片并发上传测试（校验内容完整性）
	tmpFile := filepath.Join(t.TempDir(), "demo.mkv")
	payload := bytes.Repeat([]byte("139-MULTIPART-DATA"), 1024)
	if err := os.WriteFile(tmpFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	upRes, err := cli.UploadWithOptions(ctx, FileItem{FileID: "d-movies", Path: "/Movies"}, tmpFile, "demo.mkv", UploadOptions{})
	if err != nil || upRes == nil || upRes.Item == nil || upRes.Item.FileID != "f-uploaded-1" {
		t.Fatalf("UploadWithOptions failed: res=%+v err=%v", upRes, err)
	}
	if !bytes.Equal(partData["/oss/part/1"], payload) {
		t.Fatalf("uploaded part bytes mismatch")
	}

	// 6. 验证统一 domain.CloudDriver 契约可用
	var drv domain.CloudDriver = cli
	if drv.Slug() != domain.CloudSlug139 || !drv.HasAuth() {
		t.Fatalf("unexpected CloudDriver meta: slug=%s auth=%v", drv.Slug(), drv.HasAuth())
	}
	qSum, err := drv.QuotaSummary(ctx)
	if err != nil || qSum.TotalBytes <= 0 {
		t.Fatalf("QuotaSummary failed: %+v err=%v", qSum, err)
	}
}
