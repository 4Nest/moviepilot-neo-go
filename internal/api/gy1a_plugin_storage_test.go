package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestGY1A_GY04_PluginStorageAdapterGuangyaIsolationAndCRUD 验证 pluginStorageAdapter：
// 1) WriteFile 传 storage=guangya/guangyapan 时严格路由至光鸭（含 overwrite 删旧与上传），0 次触碰 115；
// 2) 未配置光鸭客户端或传入未知存储时 Fail-Closed 报错拒绝，绝不回退 115；
// 3) ListFiles 与 OpenRead(mode=stream) 正确支持光鸭且 0 次触碰 115，OpenRead(mode=url) 明确 Fail-Closed 拒绝。
func TestGY1A_GY04_PluginStorageAdapterGuangyaIsolationAndCRUD(t *testing.T) {
	ctx := context.Background()

	var (
		mu115    sync.Mutex
		u115Reqs []string
	)
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu115.Lock()
		u115Reqs = append(u115Reqs, r.Method+" "+r.URL.Path)
		mu115.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": map[string]any{}})
	}))
	defer u115Srv.Close()

	// 模拟光鸭直链下载内容服务
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("GUANGYA_SUBTITLE_STREAM_DATA"))
	}))
	defer dlSrv.Close()

	var (
		muGy         sync.Mutex
		gyDeletedIDs []string
		gyUploaded   []string
		gyListCalls  int
	)
	gySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			muGy.Lock()
			gyListCalls++
			muGy.Unlock()
			parentID, _ := reqBody["parentId"].(string)
			switch parentID {
			case "", "0":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "gy-dir-root", "fileName": "GuangYaOnly", "resType": 2, "fileSize": 0},
						},
					},
				})
			case "gy-dir-root":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 2,
						"list": []map[string]any{
							{"fileId": "gy-dir-movies", "fileName": "Movies", "resType": 2, "fileSize": 0},
							{"fileId": "gy-file-movie", "fileName": "movie.srt", "resType": 1, "fileSize": 28},
						},
					},
				})
			case "gy-dir-movies":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "gy-old-sub", "fileName": "sub.srt", "resType": 1, "fileSize": 10},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": 0, "list": []any{}}})
			}

		case "/nd.bizuserres.s/v1/file/delete_file":
			if ids, ok := reqBody["fileIds"].([]any); ok {
				muGy.Lock()
				for _, raw := range ids {
					if s, ok := raw.(string); ok {
						gyDeletedIDs = append(gyDeletedIDs, s)
					}
				}
				muGy.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})

		case "/nd.bizuserres.s/v1/get_res_center_token":
			fileName, _ := reqBody["name"].(string)
			muGy.Lock()
			gyUploaded = append(gyUploaded, fileName)
			muGy.Unlock()
			// 返回 code=156 走 MD5 秒传命中完成上传闭环
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 156,
				"msg":  "success",
				"data": map[string]any{
					"taskId": "gy-task-sub-1",
				},
			})

		case "/nd.bizuserres.s/v1/file/get_info_by_task_id":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"fileId": "gy-new-sub-1",
				},
			})

		case "/nd.bizuserres.s/v1/get_res_download_url":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"signedURL": dlSrv.URL + "/file/movie.srt",
				},
			})

		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer gySrv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "gy1a-115-tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	cGy := cloudguangya.NewClient(cloudguangya.Config{
		AccountBaseURL: gySrv.URL,
		APIBaseURL:     gySrv.URL,
		HTTPClient:     gySrv.Client(),
		AllowAnyHost:   true,
	})
	cGy.SyncCredential(cloudguangya.Credential{
		AccessToken:  "gy1a-gy-access",
		RefreshToken: "gy1a-gy-refresh",
		UpdatedAt:    time.Now().Unix(),
		RootID:       "0",
	})

	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		Cloud115:     c115,
		CloudGuangya: cGy,
	})
	if caps.Storage == nil {
		t.Fatal("caps.Storage 未装配")
	}

	// 1. WriteFile(storage="guangya", overwrite=true) 走光鸭删旧 + 上传，0 次 115 请求
	wRes, err := caps.Storage.WriteFile(ctx, pluginhost.StorageWriteFileRequest{
		Target:    pluginsdk.StorageWriteTargetCloud,
		Storage:   "guangya",
		Path:      "/GuangYaOnly/Movies/sub.srt",
		Overwrite: true,
	}, bytes.NewReader([]byte("new-subtitle")))
	if err != nil || wRes == nil || !wRes.Success {
		t.Fatalf("光鸭 WriteFile 应成功，实际 res=%+v err=%v", wRes, err)
	}
	if strings.Contains(wRes.Message, "115") {
		t.Fatalf("光鸭写入响应消息不得宣称 115，实际=%q", wRes.Message)
	}

	muGy.Lock()
	gotDeleted := append([]string(nil), gyDeletedIDs...)
	gotUploaded := append([]string(nil), gyUploaded...)
	muGy.Unlock()
	if len(gotDeleted) != 1 || gotDeleted[0] != "gy-old-sub" {
		t.Fatalf("光鸭 overwrite 应删除光鸭旧文件 gy-old-sub，实际=%v", gotDeleted)
	}
	if len(gotUploaded) != 1 || gotUploaded[0] != "sub.srt" {
		t.Fatalf("光鸭应收到 sub.srt 上传请求，实际=%v", gotUploaded)
	}

	// 2. ListFiles(storage="guangyapan") 返回光鸭目录项
	entries, err := caps.Storage.ListFiles(ctx, "guangyapan", "/GuangYaOnly")
	if err != nil || len(entries) != 2 {
		t.Fatalf("光鸭 ListFiles 应返回 2 项，实际 len=%d err=%v", len(entries), err)
	}
	for _, ent := range entries {
		if ent.Storage != "guangya" {
			t.Fatalf("光鸭 ListFiles 条目 Storage 应为 guangya，实际=%+v", ent)
		}
	}

	// 3. OpenRead(storage="guangya", mode="stream") 透传光鸭直链流
	readRes, err := caps.Storage.OpenRead(ctx, pluginhost.StorageReadRequest{
		Storage: "guangya",
		Path:    "/GuangYaOnly/movie.srt",
		Mode:    "stream",
	})
	if err != nil || readRes == nil || readRes.Stream == nil {
		t.Fatalf("光鸭 OpenRead(stream) 应成功，实际 res=%+v err=%v", readRes, err)
	}
	streamBytes, rErr := io.ReadAll(readRes.Stream)
	_ = readRes.Stream.Close()
	if rErr != nil || string(streamBytes) != "GUANGYA_SUBTITLE_STREAM_DATA" {
		t.Fatalf("光鸭流读取内容不符，got=%q err=%v", string(streamBytes), rErr)
	}

	// 4. OpenRead(storage="guangya", mode="url") 必须 Fail-Closed 拒绝，避免签发错路由到 115 的短时流 URL
	if _, err := caps.Storage.OpenRead(ctx, pluginhost.StorageReadRequest{
		Storage: "guangya",
		Path:    "/GuangYaOnly/movie.srt",
		Mode:    "url",
	}); err == nil || !strings.Contains(err.Error(), "暂不支持 mode=url") {
		t.Fatalf("光鸭 OpenRead(mode=url) 应明确报错拒绝，实际 err=%v", err)
	}

	// 5. 未知存储 WriteFile 必须 Fail-Closed 拒绝
	if _, err := caps.Storage.WriteFile(ctx, pluginhost.StorageWriteFileRequest{
		Target:    pluginsdk.StorageWriteTargetCloud,
		Storage:   "alipan",
		Path:      "/GuangYaOnly/Movies/sub.srt",
		Overwrite: true,
	}, bytes.NewReader([]byte("x"))); err == nil || !strings.Contains(err.Error(), "不支持的云端写入存储类型") {
		t.Fatalf("未知存储 WriteFile 应 Fail-Closed 拒绝，实际 err=%v", err)
	}

	// 6. 未装配光鸭客户端时 WriteFile(storage="guangya") 必须 Fail-Closed 拒绝，绝不回落 115
	capsNoGy := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		Cloud115: c115,
	})
	if _, err := capsNoGy.Storage.WriteFile(ctx, pluginhost.StorageWriteFileRequest{
		Target:    pluginsdk.StorageWriteTargetCloud,
		Storage:   "guangya",
		Path:      "/GuangYaOnly/Movies/sub.srt",
		Overwrite: true,
	}, bytes.NewReader([]byte("x"))); err == nil || !strings.Contains(err.Error(), "光鸭云盘上传网关未配置") {
		t.Fatalf("未配置光鸭客户端时 WriteFile 应拒绝且不落入 115，实际 err=%v", err)
	}

	// 终极断言：全程 115 服务端收到 0 次请求
	mu115.Lock()
	got115 := append([]string(nil), u115Reqs...)
	mu115.Unlock()
	if len(got115) != 0 {
		t.Fatalf("光鸭/未知存储全流程绝不允许触碰 115 客户端，实际 115 请求=%v", got115)
	}
}
