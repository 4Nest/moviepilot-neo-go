package cloud139

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBatch2B_H20R03_07_RapidOnlyCleansUpOrphanSession 验证 H20-R03-07：
// RapidOnly 秒传探测未命中时必须主动回收 /file/create 产生的孤儿会话，
// 避免云端残留并确保紧随其后的正式上传不因 fileRenameMode=refuse 撞车失败。
func TestBatch2B_H20R03_07_RapidOnlyCleansUpOrphanSession(t *testing.T) {
	var mu sync.Mutex
	createdNames := make(map[string]string) // name -> fileId
	fileIDToName := make(map[string]string)
	createCalls := 0
	trashCalls := 0
	putCalls := 0
	completeCalls := 0

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/part1" {
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			putCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/create":
			createCalls++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			name, _ := body["name"].(string)
			if existingID, exists := createdNames[name]; exists && existingID != "" {
				_ = json.NewEncoder(w).Encode(object{
					"success": false, "code": "FILE_EXISTS", "message": "目录下已存在同名文件",
				})
				return
			}
			fid := fmt.Sprintf("file-%d", createCalls)
			createdNames[name] = fid
			fileIDToName[fid] = name
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"fileId":      fid,
					"uploadId":    fmt.Sprintf("upload-%d", createCalls),
					"rapidUpload": false,
					"name":        name,
					"partInfos": []object{
						{"partNumber": 1, "uploadUrl": srv.URL + "/upload/part1"},
					},
				},
			})
		case "/hcy/recyclebin/batchTrash":
			trashCalls++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, rawID := range arrVal(body["fileIds"]) {
				fid := strVal(rawID)
				if name, ok := fileIDToName[fid]; ok && createdNames[name] == fid {
					delete(createdNames, name)
				}
			}
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		case "/hcy/file/complete":
			completeCalls++
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:        "u139",
		HTTPClient:         srv.Client(),
		UploadHTTPClient:   srv.Client(),
		AllowAnyHost:       true,
		MinRequestInterval: -1,
	})
	expMs := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.UnixMilli(expMs)),
		Mode:          ModePersonalNew,
		RootID:        "/",
		APIHost:       srv.URL + "/hcy",
	})

	localPath := filepath.Join(t.TempDir(), "RapidOnlyDemo (2025).mkv")
	if err := os.WriteFile(localPath, []byte("rapid-only-local-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	parent := FileItem{FileID: "/", Path: "/", IsDir: true}

	// 1. RapidOnly 探测未命中：必须返回 NeedUpload=true 并通过 batchTrash 回收孤儿条目
	res1, err1 := cli.UploadWithOptions(ctx, parent, localPath, "RapidOnlyDemo (2025).mkv", UploadOptions{RapidOnly: true})
	if err1 != nil {
		t.Fatalf("RapidOnly 探测失败: %v", err1)
	}
	if !res1.NeedUpload || res1.Rapid || res1.Item != nil {
		t.Fatalf("预期 NeedUpload=true Rapid=false Item=nil，实际 %+v", res1)
	}
	mu.Lock()
	if trashCalls != 1 || len(createdNames) != 0 {
		mu.Unlock()
		t.Fatalf("RapidOnly 未命中必须回收临时创建条目：trashCalls=%d active=%v", trashCalls, createdNames)
	}
	mu.Unlock()

	// 2. 紧跟正式上传 RapidOnly=false 必须顺利成功完成
	res2, err2 := cli.UploadWithOptions(ctx, parent, localPath, "RapidOnlyDemo (2025).mkv", UploadOptions{RapidOnly: false})
	if err2 != nil || res2 == nil || res2.Item == nil || res2.Item.FileID != "file-2" {
		t.Fatalf("紧随 RapidOnly 的正式上传应成功，实际 res=%+v err=%v", res2, err2)
	}
	mu.Lock()
	defer mu.Unlock()
	if createCalls != 2 || putCalls != 1 || completeCalls != 1 || trashCalls != 1 {
		t.Fatalf("调用次数不符合预期: create=%d put=%d complete=%d trash=%d", createCalls, putCalls, completeCalls, trashCalls)
	}
}

// TestBatch2B_H20R03_11_ListDirAcceptsOmittedCursorAndNullLegacyLists 验证 H20-R03-11：
// 1. personal_new 空目录省略 nextPageCursor（或 items:null）正常返回空列表；
// 2. personal_old catalogList/contentList 为 JSON null 时正常返回结果，且 ProbeIsDirByID 正确识别目录；
// 3. 游标或列表字段类型非法时仍严格报错。
func TestBatch2B_H20R03_11_ListDirAcceptsOmittedCursorAndNullLegacyLists(t *testing.T) {
	ctx := context.Background()
	var modeCase atomic.Value
	modeCase.Store("empty_omit_cursor")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/list":
			switch modeCase.Load().(string) {
			case "empty_omit_cursor":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{},
					},
				})
			case "null_items_omit_cursor":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": nil,
					},
				})
			case "invalid_cursor_type":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items":          []object{},
						"nextPageCursor": 12345,
					},
				})
			}
		case "/orchestration/personalCloud/catalog/v1.0/getDisk":
			switch modeCase.Load().(string) {
			case "old_null_catalog":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"getDiskResult": object{
							"nodeCount":   "1",
							"catalogList": nil,
							"contentList": []object{
								{"contentID": "f-1", "contentName": "demo.mkv", "contentSize": 1024},
							},
						},
					},
				})
			case "old_both_null":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"getDiskResult": object{
							"nodeCount":   "0",
							"catalogList": nil,
							"contentList": nil,
						},
					},
				})
			case "old_bad_type":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"getDiskResult": object{
							"nodeCount":   "0",
							"catalogList": "not-a-slice",
							"contentList": nil,
						},
					},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		LegacyBaseURL:      srv.URL,
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})

	items, err := cli.ListDir(ctx, "/", "/")
	if err != nil || len(items) != 0 {
		t.Fatalf("personal_new 省略 nextPageCursor 的空目录应返回空列表，实际 items=%+v err=%v", items, err)
	}

	modeCase.Store("null_items_omit_cursor")
	items, err = cli.ListDir(ctx, "/", "/")
	if err != nil || len(items) != 0 {
		t.Fatalf("personal_new items:null 且省略游标应返回空列表，实际 items=%+v err=%v", items, err)
	}

	modeCase.Store("invalid_cursor_type")
	_, err = cli.ListDir(ctx, "/", "/")
	var ce *CloudError
	if !errors.As(err, &ce) || ce.Code != "invalid_cursor" {
		t.Fatalf("非法类型游标仍应报 invalid_cursor，实际 err=%v", err)
	}

	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalOld,
	})
	modeCase.Store("old_null_catalog")
	oldItems, err := cli.ListDir(ctx, RootIDPersonalOld, "/")
	if err != nil || len(oldItems) != 1 || oldItems[0].FileID != "f-1" {
		t.Fatalf("personal_old catalogList=null 应正常返回文件列表，实际 items=%+v err=%v", oldItems, err)
	}
	if isDir, known := cli.ProbeIsDirByID(ctx, "cat-dir-1"); !known || !isDir {
		t.Fatalf("ProbeIsDirByID 对 catalogList=null 的合法目录应返回 (true, true)，实际 (%v, %v)", isDir, known)
	}

	modeCase.Store("old_both_null")
	oldItems, err = cli.ListDir(ctx, RootIDPersonalOld, "/")
	if err != nil || len(oldItems) != 0 {
		t.Fatalf("personal_old 空目录双 null 应正常返回空列表，实际 items=%+v err=%v", oldItems, err)
	}

	modeCase.Store("old_bad_type")
	_, err = cli.ListDir(ctx, RootIDPersonalOld, "/")
	ce = nil
	if !errors.As(err, &ce) || ce.Code != "missing_disk_list" {
		t.Fatalf("personal_old 列表字段类型非法时应报 missing_disk_list，实际 err=%v", err)
	}
}

// TestBatch2B_H20R03_12_InvalidateCacheGenBlocksStaleListDirBackfill 验证 H20-R03-12：
// 并发在途 ListDir 晚于 Trash/Rename/Move 的 InvalidateCache() 返回时，
// cacheGen 代次机制必须阻止其将陈旧快照写回 dirCache 与 pathIndex。
func TestBatch2B_H20R03_12_InvalidateCacheGenBlocksStaleListDirBackfill(t *testing.T) {
	ctx := context.Background()
	listInFlight := make(chan struct{})
	releaseList := make(chan struct{})
	var once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/list":
			once.Do(func() {
				close(listInFlight)
				<-releaseList
			})
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"items": []object{
						{"fileId": "file-stale-1", "name": "StaleMovie.mkv", "type": "file", "size": 2048},
					},
					"nextPageCursor": nil,
				},
			})
		case "/hcy/recyclebin/batchTrash":
			_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})

	var (
		listItems []FileItem
		listErr   error
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		listItems, listErr = cli.ListDir(ctx, "dir-movies", "/Movies")
	}()

	<-listInFlight
	if err := cli.Trash(ctx, []string{"file-stale-1"}, false); err != nil {
		close(releaseList)
		t.Fatalf("Trash 失败: %v", err)
	}
	close(releaseList)
	wg.Wait()

	if listErr != nil || len(listItems) != 1 {
		t.Fatalf("在途 ListDir 自身应返回请求结果: err=%v items=%+v", listErr, listItems)
	}
	if cachedDir, hitDir := cli.cachedDirItems("/Movies"); hitDir || len(cachedDir) != 0 {
		t.Fatalf("InvalidateCache 后的陈旧在途 ListDir 不得回填 dirCache，实际 hit=%v items=%+v", hitDir, cachedDir)
	}
	if cachedItem, hitItem := cli.LookupCachedItemByID("file-stale-1"); hitItem || cachedItem != nil {
		t.Fatalf("InvalidateCache 后的陈旧在途 ListDir 不得回填 pathIndex，实际 hit=%v item=%+v", hitItem, cachedItem)
	}
}

// TestBatch2B_H20R03_02_ListDirNonRootFileIDDoesNotPoisonRootCache 验证 H20-R03-02 (Client 侧)：
// 仅按未知非根 fileid（无 path 或误传 "/"）列目录时，绝不污染 dirCache["/"] 与 pathIndex，也不伪造根路径。
func TestBatch2B_H20R03_02_ListDirNonRootFileIDDoesNotPoisonRootCache(t *testing.T) {
	ctx := context.Background()
	var (
		mu              sync.Mutex
		createdParentID string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/list":
			pid := strVal(body["parentFileId"])
			switch pid {
			case "/":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-real-media", "name": "media", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-unknown-sub":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-sub-media", "name": "media", "type": "folder"},
							{"fileId": "file-sub-only", "name": "secret.mkv", "type": "file", "size": 512},
						},
						"nextPageCursor": nil,
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(object{"success": true, "data": object{"items": []object{}, "nextPageCursor": nil}})
			}
		case "/hcy/file/create":
			mu.Lock()
			createdParentID = strVal(body["parentFileId"])
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data":    object{"fileId": "dir-created", "name": body["name"]},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       srv.URL + "/hcy",
	})

	// 即使调用方对未知非根 fileid 误传 "/" 或 ""，也不得伪造根路径或污染 dirCache["/"]
	for _, badPath := range []string{"", "/"} {
		items, err := cli.ListDir(ctx, "dir-unknown-sub", badPath)
		if err != nil || len(items) != 2 {
			t.Fatalf("ListDir(dir-unknown-sub, %q) 失败: items=%+v err=%v", badPath, items, err)
		}
		for _, it := range items {
			if it.Path != "" {
				t.Fatalf("未知父路径下不应伪造子项路径，期望空，实际 %q", it.Path)
			}
		}
	}
	if _, hit := cli.cachedDirItems("/"); hit {
		t.Fatalf("非根 fileid 列目录不得写入 dirCache[\"/\"]")
	}
	if _, hit := cli.LookupCachedItemByID("file-sub-only"); hit {
		t.Fatalf("非根 fileid 列目录不得写入伪造路径到 pathIndex")
	}

	if _, err := cli.EnsureFolder(ctx, "/media/NewShow"); err != nil {
		t.Fatalf("EnsureFolder 失败: %v", err)
	}
	mu.Lock()
	gotParent := createdParentID
	mu.Unlock()
	if gotParent != "dir-real-media" {
		t.Fatalf("EnsureFolder 应命中真实根目录 /media(dir-real-media)，实际=%q", gotParent)
	}
}

// TestBatch2B_H20R03_13_ClientRejectsUntrustedAPIHostAndUploadRedirect 验证 H20-R03-13 (Client 侧)：
// 1. 生产模式(AllowAnyHost=false)下 SyncCredential 自动丢弃非官方/HTTP api_host，mobileDoOnce 拒绝非官方 URL；
// 2. uploadHTTPClient 默认禁止自动跟随 307/302 重定向，防止分片数据与请求头跨源/内网泄露；
// 3. 安全拨号层拦截回环与私网/元数据 IP。
func TestBatch2B_H20R03_13_ClientRejectsUntrustedAPIHostAndUploadRedirect(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	// 1. 生产默认 Client（AllowAnyHost=false）不得保留或请求非官方 api_host
	prodCli := NewClient(Config{
		MinRequestInterval: -1,
		AllowAnyHost:       false,
	})
	prodCli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
		APIHost:       evilSrv.URL,
	})
	if got := prodCli.SnapshotCredential().APIHost; got != "" {
		t.Fatalf("AllowAnyHost=false 时 SyncCredential 必须丢弃非法 api_host，实际保留=%q", got)
	}
	if _, err := prodCli.mobileDoOnce(context.Background(), "dummy", evilSrv.URL+"/file/list", []byte(`{}`)); err == nil {
		t.Fatalf("AllowAnyHost=false 时 mobileDoOnce 必须拒绝非官方 URL")
	}
	if evilHits.Load() != 0 {
		t.Fatalf("不得向非官方服务器发出任何请求，hits=%d", evilHits.Load())
	}

	// 2. uploadHTTPClient 必须具备 CheckRedirect 且拒绝跟随 307 重定向
	if prodCli.uploadHTTPClient == nil || prodCli.uploadHTTPClient.CheckRedirect == nil {
		t.Fatalf("默认 uploadHTTPClient 必须配置 CheckRedirect")
	}
	redirectTargetHits := atomic.Int32{}
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	// 即使外部注入的 UploadHTTPClient 未设 CheckRedirect，NewClient 也应补齐禁止跟随策略
	injectedNoCheckCli := &http.Client{Timeout: 5 * time.Second}
	uploadCli := NewClient(Config{
		MinRequestInterval: -1,
		UploadHTTPClient:   injectedNoCheckCli,
		AllowAnyHost:       true,
	})
	tmpFile := filepath.Join(t.TempDir(), "part.bin")
	if err := os.WriteFile(tmpFile, []byte("chunk-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	err = uploadCli.putPartWithRetry(context.Background(), redirector.URL+"/part1", f, 0, int64(len("chunk-payload")), nil)
	if err == nil {
		t.Fatalf("分片 PUT 收到 307 重定向应被拒绝报错")
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("uploadHTTPClient 不得自动跟随 307 重定向，targetHits=%d", redirectTargetHits.Load())
	}

	// 3. 安全拨号层 IP 判定覆盖回环/私网/元数据/IPv4-mapped IPv6
	for _, rawIP := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "::ffff:127.0.0.1"} {
		if !isRestrictedCloud139IP(net.ParseIP(rawIP)) {
			t.Fatalf("受限 IP %s 应被识别拦截", rawIP)
		}
	}
	if isRestrictedCloud139IP(net.ParseIP("111.13.100.91")) {
		t.Fatalf("正常公网 IP 不应被误拦截")
	}
}
