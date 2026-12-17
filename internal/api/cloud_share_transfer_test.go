package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestHandleCloudShareTransferTargetResolutionAndValidation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "share_transfer.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	var (
		gotCID         string
		gotFileIDs     string
		gotReceiveCode string
		gotPath        string
	)
	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = r.ParseForm()
			gotPath = r.FormValue("path")
			if gotPath == "/云下载/同名文件" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"file_id":       "999001",
						"file_name":     "同名文件",
						"file_category": "1",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"file_id":       "778899",
					"file_name":     "转存",
					"file_category": "0",
				},
			})
		case "/share/receive":
			_ = r.ParseForm()
			gotCID = r.FormValue("cid")
			gotFileIDs = r.FormValue("file_id")
			gotReceiveCode = r.FormValue("receive_code")
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok"},
		Cookies:        []cloud115.CookieCredential{{ID: "c1", App: cloud115.AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
		APIQPS:         100,
	})
	defer cli.Close()

	srv := &Server{deps: Dependencies{DB: database, Cloud115: cli}}

	call := func(payload map[string]any) APIResponse {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/share/transfer", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		srv.handleCloudShareTransfer(rec, req)
		var resp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response failed: err=%v body=%s", err, rec.Body.String())
		}
		return resp
	}

	// 1. 缺少 target_cid 与 target_path 且未配置默认 115 目录 -> 返回可读提示而非“非法云端路径”
	resp := call(map[string]any{
		"share_url":    "https://115cdn.com/s/sw3abc123?password=9x8y",
		"receive_code": "9x8y",
		"file_ids":     []string{"f101"},
	})
	if resp.Success || !strings.Contains(resp.Message, "请先选择转存目标目录") {
		t.Fatalf("缺目标目录应提示选择目标目录，实际=%+v", resp)
	}

	// 2. 禁止转存到根目录 / 或 cid=0
	for _, bad := range []map[string]any{
		{"share_url": "https://115cdn.com/s/sw3abc123?password=9x8y", "file_ids": []string{"f101"}, "target_path": "/"},
		{"share_url": "https://115cdn.com/s/sw3abc123?password=9x8y", "file_ids": []string{"f101"}, "target_cid": "0"},
	} {
		r := call(bad)
		if r.Success || !strings.Contains(r.Message, "根目录") {
			t.Fatalf("根目录应被拒绝: payload=%v resp=%+v", bad, r)
		}
	}

	// 3. 显式传入 target_path -> 自动 EnsureFolder 解析 CID 并转存
	resp = call(map[string]any{
		"share_url": "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":  []string{"f101", "f102"},
		"target_path": "/云下载/转存",
	})
	if !resp.Success || gotPath != "/云下载/转存" || gotCID != "778899" || gotFileIDs != "f101,f102" {
		t.Fatalf("按 target_path 转存失败: resp=%+v path=%q cid=%q ids=%q", resp, gotPath, gotCID, gotFileIDs)
	}

	// 4. 配置 Directories 默认 115 目录后，未传 target_cid/target_path 自动回退该目录
	gotCID, gotPath = "", ""
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "115待整理", "storage": "u115", "download_path": "/影视/待整理"},
	}); err != nil {
		t.Fatalf("seed Directories: %v", err)
	}
	resp = call(map[string]any{
		"share_url": "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":  []string{"f201"},
	})
	if !resp.Success || gotPath != "/影视/待整理" || gotCID != "778899" {
		t.Fatalf("默认 115 目录回退转存失败: resp=%+v path=%q cid=%q", resp, gotPath, gotCID)
	}

	// 5. 显式传 target_cid 直接透传，且传 share_code + share_url 时仍从 share_url 提取 receive_code
	gotCID, gotReceiveCode = "", ""
	resp = call(map[string]any{
		"share_code": "sw3abc123",
		"share_url":  "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":   []string{"f301"},
		"target_cid": "600",
	})
	if !resp.Success || gotCID != "600" || gotReceiveCode != "9x8y" {
		t.Fatalf("显式 target_cid 转存或提取码解析失败: resp=%+v cid=%q rc=%q", resp, gotCID, gotReceiveCode)
	}

	// 6. 严格拦截变体根目录 CID（00 / -0）与非法 CID（-1 / abc）
	for _, rootCID := range []string{"00", "000", "-0", "+0"} {
		r := call(map[string]any{
			"share_url":  "https://115cdn.com/s/sw3abc123?password=9x8y",
			"file_ids":   []string{"f301"},
			"target_cid": rootCID,
		})
		if r.Success || !strings.Contains(r.Message, "根目录") {
			t.Fatalf("变体根目录 target_cid=%q 应被拒绝: resp=%+v", rootCID, r)
		}
	}
	for _, badCID := range []string{"-1", "abc", "+123"} {
		r := call(map[string]any{
			"share_url":  "https://115cdn.com/s/sw3abc123?password=9x8y",
			"file_ids":   []string{"f301"},
			"target_cid": badCID,
		})
		if r.Success || !strings.Contains(r.Message, "CID 无效") {
			t.Fatalf("非法 target_cid=%q 应被拒绝: resp=%+v", badCID, r)
		}
	}

	// 7. 拦截 URL、空白段、目录穿越与已存在同名普通文件
	for _, badPath := range []string{"https://115cdn.com/s/abc", "/   /sub", "/a/../b"} {
		r := call(map[string]any{
			"share_url":   "https://115cdn.com/s/sw3abc123?password=9x8y",
			"file_ids":    []string{"f301"},
			"target_path": badPath,
		})
		if r.Success || !strings.Contains(r.Message, "路径非法") {
			t.Fatalf("非法 target_path=%q 应被拒绝: resp=%+v", badPath, r)
		}
	}
	if r := call(map[string]any{
		"share_url":   "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":    []string{"f301"},
		"target_path": "/   ",
	}); r.Success || !strings.Contains(r.Message, "根目录") {
		t.Fatalf("纯空白根目录 target_path 应被拒绝: resp=%+v", r)
	}
	fileConflictResp := call(map[string]any{
		"share_url":   "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":    []string{"f301"},
		"target_path": "/云下载/同名文件",
	})
	if fileConflictResp.Success || !strings.Contains(fileConflictResp.Message, "同名文件") {
		t.Fatalf("目标路径存在同名普通文件时应拒绝作为目录 CID: resp=%+v", fileConflictResp)
	}

	// 8. Directories 中 library_storage 留空时继承 storage=u115
	gotCID, gotPath = "", ""
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "115媒体库", "storage": "u115", "download_path": "/", "library_storage": "", "library_path": "/媒体库/剧集"},
	}); err != nil {
		t.Fatalf("seed inherited Directories: %v", err)
	}
	resp = call(map[string]any{
		"share_url": "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":  []string{"f401"},
	})
	if !resp.Success || gotPath != "/媒体库/剧集" {
		t.Fatalf("library_storage 继承 u115 回退失败: resp=%+v path=%q", resp, gotPath)
	}

	// 9. 纯 Cookie 通道用户（未配置 OpenAPI）可通过本地 cloud_file_cache 解析目录 CID 完成转存
	cookieOnlyCli := cloud115.NewClient(cloud115.Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: mock115.URL,
		Cookies:       []cloud115.CookieCredential{{ID: "c1", App: cloud115.AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
		APIQPS:        100,
	})
	defer cookieOnlyCli.Close()
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "554433",
		ParentCID:    "0",
		CloudPath:    "/云下载/缓存目录",
		IsDir:        true,
	}); err != nil {
		t.Fatalf("seed cloud file cache: %v", err)
	}
	cookieSrv := &Server{deps: Dependencies{DB: database, Cloud115: cookieOnlyCli}}
	gotCID = ""
	b, _ := json.Marshal(map[string]any{
		"share_url":   "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":    []string{"f501"},
		"target_path": "/云下载/缓存目录",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/share/transfer", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	cookieSrv.handleCloudShareTransfer(rec, req)
	var cookieResp APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &cookieResp); err != nil {
		t.Fatalf("decode cookie-only resp: %v", err)
	}
	if !cookieResp.Success || gotCID != "554433" {
		t.Fatalf("纯 Cookie 通道回退缓存目录 CID 转存失败: resp=%+v cid=%q", cookieResp, gotCID)
	}
}
