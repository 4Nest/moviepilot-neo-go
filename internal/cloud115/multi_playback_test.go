package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMultiPlaybackCreatesIsolatedCopyAndCleansUp(t *testing.T) {
	var (
		copyCalls   atomic.Int32
		deleteCalls atomic.Int32
		mu          sync.Mutex
		deletedIDs  []string
		subDirSeq   int
		subDirs     = map[string]string{} // subDirCID -> copyPickCode
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.URL.Query().Get("path")
			if p == "/TempStream" {
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"9000","file_name":"TempStream","is_dir":1}}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":false,"code":404,"message":"not found"}`))
		case "/open/folder/add":
			_ = r.ParseForm()
			if r.FormValue("file_name") == "TempStream" {
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"9000"}}`))
				return
			}
			mu.Lock()
			subDirSeq++
			cid := fmt.Sprintf("910%d", subDirSeq)
			subDirs[cid] = fmt.Sprintf("copy_pc_%d", subDirSeq)
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":{"file_id":%q}}`, cid)
		case "/open/ufile/copy":
			_ = r.ParseForm()
			if r.FormValue("file_id") != "1001" || r.FormValue("pid") == "" {
				t.Errorf("copy 参数错误: file_id=%q pid=%q", r.FormValue("file_id"), r.FormValue("pid"))
			}
			copyCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":true,"code":0}`))
		case "/open/ufile/files":
			cid := r.URL.Query().Get("cid")
			mu.Lock()
			copyPC := subDirs[cid]
			mu.Unlock()
			if copyPC == "" {
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":[{"fid":"2001","fc":"1","fn":"Movie.mkv","pc":%q,"fs":1024}]}`, copyPC)
		case "/open/ufile/downurl":
			_ = r.ParseForm()
			pc := r.FormValue("pick_code")
			exp := time.Now().Add(1 * time.Hour).Unix()
			resp := map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"f1": map[string]any{
						"file_name": "Movie.mkv",
						"file_size": 1024,
						"pick_code": pc,
						"url":       map[string]any{"url": fmt.Sprintf("https://cdn.115.example/%s?t=%d", pc, exp)},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/open/ufile/delete":
			_ = r.ParseForm()
			fid := r.FormValue("file_ids")
			deleteCalls.Add(1)
			mu.Lock()
			deletedIDs = append(deletedIDs, fid)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"state":true,"code":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          50,
		DownURLQPS:      50,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 0,
			SessionTTL:     10 * time.Minute,
			ImmediateDelay: 120 * time.Millisecond,
		},
	})
	ctx := context.Background()

	// 1. 预热请求绝不占主端槽位、绝不触发复制
	if err := cli.PrewarmDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "10.0.0.1",
	}); err != nil {
		t.Fatalf("PrewarmDirectLink 失败: %v", err)
	}
	if copyCalls.Load() != 0 {
		t.Fatalf("预热不应触发复制，实际 copyCalls=%d", copyCalls.Load())
	}

	// 2. 端 A 首次播放与同端拖拽：走原 pick_code，0 复制
	linkA1, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "10.0.0.10",
		DeviceID:     "appletv-living",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil {
		t.Fatalf("端 A 播放失败: %v", err)
	}
	if linkA1.MultiPlaybackCopy || !strings.Contains(linkA1.URL, "/orig_pc?") {
		t.Fatalf("端 A 应走原直链，实际=%+v", linkA1)
	}
	linkA2, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		PickCode:     "orig_pc",
		RemoteFileID: "1001",
		UserAgent:    "Infuse/8.0",
		ClientIP:     "10.0.0.10",
		DeviceID:     "appletv-living",
		Priority:     domain.QoSP0Realtime,
	})
	if err != nil || !linkA2.FromCache || copyCalls.Load() != 0 {
		t.Fatalf("端 A 拖拽应复用原缓存且 0 复制: link=%+v err=%v copyCalls=%d", linkA2, err, copyCalls.Load())
	}

	// 3. 端 B（相同 UA，但不同 DeviceID/IP）4 并发 Range 突发请求：singleflight 折叠仅复制 1 次，拿到独立直链
	var wg sync.WaitGroup
	linksB := make([]*domain.CloudDirectLink, 4)
	errsB := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			linksB[idx], errsB[idx] = cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
				StorageSlug:  "u115",
				PickCode:     "orig_pc",
				RemoteFileID: "1001",
				UserAgent:    "Infuse/8.0",
				ClientIP:     "10.0.0.20",
				DeviceID:     "appletv-bedroom",
				Priority:     domain.QoSP0Realtime,
			})
		}(i)
	}
	wg.Wait()
	for i := 0; i < 4; i++ {
		if errsB[i] != nil {
			t.Fatalf("端 B 并发[%d] 失败: %v", i, errsB[i])
		}
		if !linksB[i].MultiPlaybackCopy || !strings.Contains(linksB[i].URL, "/copy_pc_1?") {
			t.Fatalf("端 B[%d] 应获得独立分身直链，实际=%+v", i, linksB[i])
		}
	}
	if copyCalls.Load() != 1 {
		t.Fatalf("端 B 4 并发 Range 应折叠为仅 1 次复制，实际 copyCalls=%d", copyCalls.Load())
	}

	// 4. 等待延迟清理生效：自动删除临时子目录并完成统计更新（避免在 mock handler 返回前读到未递增的 CopiesDeleted）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (deleteCalls.Load() == 0 || cli.MultiPlaybackStatus().CopiesDeleted == 0) {
		time.Sleep(20 * time.Millisecond)
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("到期应自动删除临时副本目录，实际 deleteCalls=%d", deleteCalls.Load())
	}
	mu.Lock()
	gotDeleted := append([]string(nil), deletedIDs...)
	mu.Unlock()
	if len(gotDeleted) != 1 || gotDeleted[0] != "9101" {
		t.Fatalf("应删除临时子目录 9101，实际=%+v", gotDeleted)
	}
	st := cli.MultiPlaybackStatus()
	if st.CopiesCreated != 1 || st.CopiesDeleted != 1 {
		t.Fatalf("状态统计异常: %+v", st)
	}
}

func TestMultiPlaybackGracefulFallbackWhenCopyFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			_, _ = w.Write([]byte(`{"state":false,"code":500,"message":"temporary error"}`))
		case "/open/ufile/downurl":
			_ = r.ParseForm()
			pc := r.FormValue("pick_code")
			exp := time.Now().Add(1 * time.Hour).Unix()
			_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":{"f1":{"file_name":"M.mkv","file_size":100,"pick_code":%q,"url":{"url":"https://cdn.115.example/%s?t=%d"}}}}`, pc, pc, exp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		OpenAPIBaseURL:  srv.URL,
		ChannelPriority: PriorityOpenAPIOnly,
		APIQPS:          50,
		DownURLQPS:      50,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 0,
		},
	})
	ctx := context.Background()
	_, _ = cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug: "u115", PickCode: "orig_pc", RemoteFileID: "1001", UserAgent: "UA", ClientIP: "10.0.0.1", Priority: domain.QoSP0Realtime,
	})
	linkB, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug: "u115", PickCode: "orig_pc", RemoteFileID: "1001", UserAgent: "UA", ClientIP: "10.0.0.2", Priority: domain.QoSP0Realtime,
	})
	if err != nil {
		t.Fatalf("复制失败时应优雅降级复用原直链，不应报错: %v", err)
	}
	if linkB.MultiPlaybackCopy || !strings.Contains(linkB.URL, "/orig_pc?") {
		t.Fatalf("降级后应返回原直链，实际=%+v", linkB)
	}
}

func TestCleanupExpiredTempStreamsCookieOnlyAndActiveChannelRace(t *testing.T) {
	var deletedIDs []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/files/getid":
			_, _ = w.Write([]byte(`{"state":true,"id":"9000"}`))
		case r.URL.Path == "/files":
			oldTS := time.Now().Add(-3 * time.Hour).Unix()
			_, _ = fmt.Fprintf(w, `{"state":true,"count":1,"data":[{"cid":"9001","pid":"9000","n":"mp-deadbeef","te":"%d"}]}`, oldTS)
		case r.URL.Path == "/rb/delete":
			_ = r.ParseForm()
			mu.Lock()
			deletedIDs = append(deletedIDs, r.FormValue("fid[0]"))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"state":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		ChannelPriority: PriorityCookieOnly,
		APIQPS:          50,
		DownURLQPS:      50,
		Cookies: []CookieCredential{
			{ID: "ck-1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
		MultiPlayback: &MultiPlaybackPolicy{
			Enabled:        true,
			TempDir:        "/TempStream",
			DeleteDelayMin: 0,
		},
	})
	defer cli.Close()

	// 1. 纯 Cookie 通道（无 OpenAPI）下也能正常兜底清理 /TempStream 过期 mp-* 子目录
	cleaned, err := cli.CleanupExpiredTempStreams(context.Background(), 2*time.Hour)
	if err != nil {
		t.Fatalf("纯 Cookie 通道 CleanupExpiredTempStreams 失败: %v", err)
	}
	if cleaned != 1 {
		t.Fatalf("期望清理 1 个过期临时目录，实际=%d", cleaned)
	}
	mu.Lock()
	gotDel := append([]string(nil), deletedIDs...)
	mu.Unlock()
	if len(gotDel) != 1 || gotDel[0] != "9001" {
		t.Fatalf("期望删除过期目录 CID=9001，实际=%v", gotDel)
	}

	// 2. 并发读写 ChannelPriority 与 ActiveChannelLabel 验证 -race 零数据竞争
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if i%2 == 0 {
				cli.UpdateRuntimePolicy(PriorityCookieFirst, 5, 2, time.Minute)
			} else {
				cli.UpdateRuntimePolicy(PriorityOpenAPIFirst, 5, 2, time.Minute)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = cli.ActiveChannelLabel()
		}
	}()
	wg.Wait()
}
