package cloudguangya

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudGuangya_QRLogin_AutoRefresh_FileOps_DualRapidUpload_OSS_Offline(t *testing.T) {
	ctx := context.Background()

	var (
		mu              sync.Mutex
		pollCalls       int
		refreshCalls    atomic.Int32
		tokenExpired    atomic.Bool
		ossPartsCount   atomic.Int32
		ossCompleted    atomic.Bool
		flashMode       string // "md5" | "gcid" | "oss"
		offlineTasks    []map[string]any
		persistedCred   Credential
		persistCalls    atomic.Int32
	)

	// Mock OSS server
	ossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.RawQuery == "uploads":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>up-123</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && strings.Contains(r.URL.RawQuery, "partNumber="):
			_, _ = io.Copy(io.Discard, r.Body)
			ossPartsCount.Add(1)
			w.Header().Set("ETag", `"etag-part-1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploadId="):
			_, _ = io.Copy(io.Discard, r.Body)
			ossCompleted.Store(true)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>gy-bucket</Bucket><Key>u/demo.mkv</Key><ETag>"etag-complete"</ETag></CompleteMultipartUploadResult>`)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ossSrv.Close()

	// Mock Account server
	accSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-code-001",
				"verification_uri_complete": "https://www.guangyapan.com/verify?user_code=ABC123",
				"expires_in":                120,
				"interval":                  2,
			})
		case "/v1/auth/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["grant_type"] == "refresh_token" {
				refreshCalls.Add(1)
				tokenExpired.Store(false)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-refreshed-2",
					"refresh_token": "rt-refreshed-2",
					"sub":           "gy_user_889900",
				})
				return
			}
			mu.Lock()
			pollCalls++
			cur := pollCalls
			mu.Unlock()
			if cur == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-initial-1",
				"refresh_token": "rt-initial-1",
				"sub":           "gy_user_889900",
			})
		case "/v1/user/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "gy_user_889900"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer accSrv.Close()

	// Mock API server
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if tokenExpired.Load() && r.Header.Get("Authorization") == "Bearer tok-initial-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "msg": "token expired"})
			return
		}
		switch r.URL.Path {
		case "/nd.bizassets.s/v1/get_assets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"totalSpaceSize": int64(2 << 40), "usedSpaceSize": int64(100 << 30)},
			})
		case "/userres/v1/file/get_file_list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["parentId"] == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "dir-movies", "parentId": "", "fileName": "Movies", "resType": 2},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{"fileId": "file-101", "parentId": "dir-movies", "fileName": "Demo.2026.2160p.mkv", "fileSize": 102400, "resType": 1},
					},
				},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"signedURL": "https://cdn.guangyapan.com/dl/file-101?sig=ok"},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"taskId": "del-task-1"},
			})
		case "/nd.bizuserres.s/v1/get_task_status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"status": 2},
			})
		case "/nd.bizuserres.s/v1/get_res_center_token":
			mu.Lock()
			mode := flashMode
			mu.Unlock()
			if mode == "md5" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 156, "msg": "上传已完成",
					"data": map[string]any{"taskId": "up-task-md5"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"taskId":          "up-task-" + mode,
					"objectPath":      "u/demo.mkv",
					"bucketName":      "gy-bucket",
					"endPoint":        ossSrv.URL,
					"accessKeyID":     "ak",
					"secretAccessKey": "sk",
					"sessionToken":    "sts",
				},
			})
		case "/userres/v1/check_can_flash_upload":
			mu.Lock()
			mode := flashMode
			mu.Unlock()
			if mode == "gcid" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 156, "msg": "秒传成功",
					"data": map[string]any{"canFlashUpload": true, "fileId": "fid-gcid-99"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"canFlashUpload": false},
			})
		case "/nd.bizuserres.s/v1/file/get_info_by_task_id":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"fileId": "fid-uploaded-88"},
			})
		case "/cloudcollection/v1/resolve_res":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"resType": 1,
					"url":     "magnet:?xt=urn:btih:1234567890abcdef",
					"btResInfo": map[string]any{
						"infoHash": "1234567890abcdef",
						"fileName": "Test.Show.S01",
						"fileSize": 88888,
						"subfiles": []map[string]any{{"fileName": "E01.mkv", "fileIndex": 0, "fileSize": 88888}},
					},
				},
			})
		case "/cloudcollection/v1/create_task":
			mu.Lock()
			offlineTasks = append(offlineTasks, map[string]any{
				"taskId": "off-1", "fileName": "Test.Show.S01", "totalSize": 88888, "status": 1, "progress": 50,
			})
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"taskId": "off-1"},
			})
		case "/cloudcollection/v1/list_task":
			mu.Lock()
			listCopy := append([]map[string]any(nil), offlineTasks...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": len(listCopy), "list": listCopy},
			})
		case "/cloudcollection/v2/delete_task":
			mu.Lock()
			offlineTasks = nil
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	cli := NewClient(Config{
		AccountBaseURL: accSrv.URL,
		APIBaseURL:     apiSrv.URL,
		HTTPClient:     apiSrv.Client(),
		AllowAnyHost:   true,
		OnCredentialUpdate: func(cred Credential) {
			mu.Lock()
			persistedCred = cred
			mu.Unlock()
			persistCalls.Add(1)
		},
	})

	// 1. OAuth2 Device Flow 扫码授权：先 waiting 后 confirmed 并触发持久化回调
	sess, err := cli.StartQRLogin(ctx, "")
	if err != nil || sess.LoginID == "" || !strings.Contains(sess.QRURL, "verify") {
		t.Fatalf("StartQRLogin failed: err=%v sess=%+v", err, sess)
	}
	p1, err := cli.PollQRLogin(ctx, sess.LoginID)
	if err != nil || p1.Status != "waiting" {
		t.Fatalf("expected waiting on poll 1, got err=%v res=%+v", err, p1)
	}
	p2, err := cli.PollQRLogin(ctx, sess.LoginID)
	if err != nil || p2.Status != "confirmed" {
		t.Fatalf("expected confirmed on poll 2, got err=%v res=%+v", err, p2)
	}
	if persistCalls.Load() != 1 || persistedCred.AccessToken != "tok-initial-1" {
		t.Fatalf("expected credential persisted once, calls=%d cred=%+v", persistCalls.Load(), persistedCred)
	}

	// 2. 并发 401 自动通过 singleflight 刷新令牌（多协程只刷 1 次）
	tokenExpired.Store(true)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, qerr := cli.Quota(ctx); qerr != nil {
				t.Errorf("concurrent Quota after 401 failed: %v", qerr)
			}
		}()
	}
	wg.Wait()
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected singleflight refresh once, got %d", refreshCalls.Load())
	}

	// 3. 路径定位 + 302 直链签发 + 根目录删除护栏
	item, err := cli.GetItemStrict(ctx, "/Movies/Demo.2026.2160p.mkv")
	if err != nil || item.FileID != "file-101" {
		t.Fatalf("GetItemStrict failed: err=%v item=%+v", err, item)
	}
	link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "file-101"})
	if err != nil || !strings.Contains(link.URL, "cdn.guangyapan.com") {
		t.Fatalf("ResolveDirectLink failed: err=%v link=%+v", err, link)
	}
	if err := cli.Delete(ctx, []string{"/"}); !errors.Is(err, ErrRootProtected) {
		t.Fatalf("expected ErrRootProtected when deleting root, got %v", err)
	}
	if err := cli.Delete(ctx, []string{"file-101"}); err != nil {
		t.Fatalf("Delete file failed: %v", err)
	}

	// 4. 三段式上传验证：MD5 秒传 -> GCID 秒传 -> RapidOnly 拒传 -> 纯 Go OSS 分片上传
	sampleFile := filepath.Join(t.TempDir(), "sample.mkv")
	if err := os.WriteFile(sampleFile, []byte(strings.Repeat("ABCD1234", 16384)), 0o644); err != nil {
		t.Fatal(err)
	}
	parent := FileItem{FileID: "dir-movies", Path: "/Movies", IsDir: true}

	mu.Lock()
	flashMode = "md5"
	mu.Unlock()
	rMD5, err := cli.UploadWithOptions(ctx, parent, sampleFile, "sample.mkv", UploadOptions{RapidOnly: true})
	if err != nil || !rMD5.Rapid || rMD5.RapidBy != "md5" {
		t.Fatalf("MD5 rapid upload failed: err=%v res=%+v", err, rMD5)
	}

	mu.Lock()
	flashMode = "gcid"
	mu.Unlock()
	rGCID, err := cli.UploadWithOptions(ctx, parent, sampleFile, "sample.mkv", UploadOptions{RapidOnly: true})
	if err != nil || !rGCID.Rapid || rGCID.RapidBy != "gcid" || rGCID.FileID != "fid-gcid-99" {
		t.Fatalf("GCID rapid upload failed: err=%v res=%+v", err, rGCID)
	}

	mu.Lock()
	flashMode = "oss"
	mu.Unlock()
	if _, err := cli.UploadWithOptions(ctx, parent, sampleFile, "sample.mkv", UploadOptions{RapidOnly: true}); !errors.Is(err, ErrRapidUploadMiss) {
		t.Fatalf("RapidOnly miss expected ErrRapidUploadMiss, got %v", err)
	}
	rOSS, err := cli.UploadWithOptions(ctx, parent, sampleFile, "sample.mkv", UploadOptions{})
	if err != nil || rOSS.Rapid || ossPartsCount.Load() == 0 || !ossCompleted.Load() {
		t.Fatalf("OSS multipart upload failed: err=%v res=%+v parts=%d completed=%v", err, rOSS, ossPartsCount.Load(), ossCompleted.Load())
	}

	// 5. 光鸭云添加（离线下载）
	task, err := cli.CreateOfflineTask(ctx, "magnet:?xt=urn:btih:1234567890abcdef", "dir-movies", "")
	if err != nil || task.TaskID != "off-1" {
		t.Fatalf("CreateOfflineTask failed: err=%v task=%+v", err, task)
	}
	tasks, total, err := cli.ListOfflineTasks(ctx, 0, 20, nil)
	if err != nil || total != 1 || len(tasks) != 1 {
		t.Fatalf("ListOfflineTasks failed: err=%v total=%d len=%d", err, total, len(tasks))
	}
	if err := cli.DeleteOfflineTasks(ctx, []string{"off-1"}, false); err != nil {
		t.Fatalf("DeleteOfflineTasks failed: %v", err)
	}
}

func TestListDirWithEmptyParentIDResolvesPathAndNeverPoisonsCache(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/userres/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		pid, _ := req["parentId"].(string)
		switch pid {
		case "":
			_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"total":2,"list":[{"fileId":"dir-sub","parentId":"","fileName":"SubFolder","resType":2},{"fileId":"dir-vault","parentId":"","fileName":"保险箱","resType":2}]}}`))
		case "dir-sub":
			_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"total":1,"list":[{"fileId":"file-in-sub","parentId":"dir-sub","fileName":"video.mp4","fileSize":1234,"resType":1}]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"total":0,"list":[]}}`))
		}
	}))
	defer upstream.Close()

	cli := NewClient(Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 1. 仅传 path="/SubFolder" 且 parentID="" 时，必须解析出 dir-sub 并返回子目录真实文件，绝不返回根目录
	items, err := cli.ListDir(context.Background(), "", "/SubFolder")
	if err != nil {
		t.Fatalf("ListDir empty parentID failed: %v", err)
	}
	if len(items) != 1 || items[0].FileID != "file-in-sub" || items[0].Path != "/SubFolder/video.mp4" {
		t.Fatalf("expected child file in /SubFolder, got %+v", items)
	}

	// 2. 再次带 fileid="dir-sub" 查询，不得命中污染缓存
	items2, err := cli.ListDir(context.Background(), "dir-sub", "/SubFolder")
	if err != nil || len(items2) != 1 || items2[0].FileID != "file-in-sub" {
		t.Fatalf("second ListDir with fileid failed: err=%v items=%+v", err, items2)
	}

	// 3. 不存在的子目录应返回 ErrNotFound 而不是返回根目录
	if _, err := cli.ListDir(context.Background(), "", "/NotExistDir"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing dir, got %v", err)
	}
}

func TestSetRateLimitsAndAllowedOSSHosts(t *testing.T) {
	cli := NewClient(Config{AllowAnyHost: true})
	cli.SetRateLimits(4.0, 2.0)
	apiQPS, dlQPS := cli.RateLimits()
	if apiQPS < 3.9 || apiQPS > 4.1 || dlQPS < 1.9 || dlQPS > 2.1 {
		t.Fatalf("unexpected rate limits: api=%.2f downurl=%.2f", apiQPS, dlQPS)
	}
	for _, host := range []string{
		"oss-cn-shanghai.aliyuncs.com",
		"aliyuncs.com",
		"sh03-httpdown.guangyacdn.com",
		"guangyacdn.com",
		"upload.guangyapan.com",
		"guangyapan.com",
		"guangyapan.com.",
	} {
		if !isAllowedOSSHost(host) {
			t.Fatalf("expected OSS host allowed: %s", host)
		}
	}
	for _, badHost := range []string{
		"evil.example.com",
		"fakeguangyapan.com",
		"evil.com@guangyapan.com",
	} {
		if isAllowedOSSHost(badHost) {
			t.Fatalf("unexpectedly allowed untrusted OSS host: %s", badHost)
		}
	}
	// 验证 <bucket>.guangyapan.com 经 normalizeOSSEndpoint 剥离前缀得到裸域 guangyapan.com 时不再被误拦截，且能还原出完整上传 URL
	for _, tc := range []struct {
		endpoint string
		bucket   string
		wantURL  string
	}{
		{
			endpoint: "https://gy-upload.guangyapan.com",
			bucket:   "gy-upload",
			wantURL:  "https://gy-upload.guangyapan.com/obj/demo.mkv",
		},
		{
			endpoint: "https://guangyapan.com",
			bucket:   "gy-upload",
			wantURL:  "https://gy-upload.guangyapan.com/obj/demo.mkv",
		},
		{
			endpoint: "https://gy-bucket.oss-cn-shanghai.aliyuncs.com",
			bucket:   "gy-bucket",
			wantURL:  "https://gy-bucket.oss-cn-shanghai.aliyuncs.com/obj/demo.mkv",
		},
	} {
		oc, err := newOSSClient(ossCredentials{
			Endpoint:        tc.endpoint,
			Bucket:          tc.bucket,
			AccessKeyID:     "ak",
			AccessKeySecret: "sk",
		}, nil, false)
		if err != nil {
			t.Fatalf("newOSSClient(%q, %q) failed: %v", tc.endpoint, tc.bucket, err)
		}
		if got := oc.buildURL("obj/demo.mkv", ""); got != tc.wantURL {
			t.Fatalf("buildURL mismatch for %q: got=%q want=%q", tc.endpoint, got, tc.wantURL)
		}
	}
	// 恶意 bucket 注入必须被拒绝
	if _, err := newOSSClient(ossCredentials{
		Endpoint: "https://guangyapan.com",
		Bucket:   "evil.com@",
	}, nil, false); err == nil {
		t.Fatal("expected malicious bucket with '@' rejected")
	}
}
