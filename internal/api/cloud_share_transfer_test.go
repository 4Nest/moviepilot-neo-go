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
		gotCID     string
		gotFileIDs string
		gotPath    string
	)
	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = r.ParseForm()
			gotPath = r.FormValue("path")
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

	// 5. 显式传 target_cid 直接透传
	gotCID = ""
	resp = call(map[string]any{
		"share_url":  "https://115cdn.com/s/sw3abc123?password=9x8y",
		"file_ids":   []string{"f301"},
		"target_cid": "600",
	})
	if !resp.Success || gotCID != "600" {
		t.Fatalf("显式 target_cid 转存失败: resp=%+v cid=%q", resp, gotCID)
	}
}
