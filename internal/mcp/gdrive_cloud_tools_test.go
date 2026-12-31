package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestMCP_CloudFiles_GDriveListAndTwoPhaseTrash(t *testing.T) {
	if slug, err := normalizeMCPCloudStorage("GoogleDrive"); err != nil || slug != "gdrive" {
		t.Fatalf("normalizeMCPCloudStorage(GoogleDrive) = %q, %v", slug, err)
	}
	if _, err := normalizeMCPCloudStorage("local"); err == nil {
		t.Fatal("local storage must remain rejected")
	}

	env := newTestEnv(t)
	cloud := &stubCloudBackend{
		files: []CloudFileItem{
			{Storage: "gdrive", Type: "file", FileID: "gd-f-101", Name: "Demo.mkv", Path: "/Movies/Demo.mkv", Size: 4096},
		},
		previewFn: func(storage, path, fileID string, allowDir bool) (*CloudDeletePreview, error) {
			return &CloudDeletePreview{
				Storage: storage,
				FileID:  "gd-f-101",
				Name:    "Demo.mkv",
				Path:    "/Movies/Demo.mkv",
				IsDir:   false,
				Size:    4096,
			}, nil
		},
	}
	env.server.backend.Cloud = cloud

	// 1. 只读浏览 gdrive 目录
	rrList := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_list",
			"arguments": map[string]any{
				"storage": "gdrive",
				"path":    "/Movies",
				"limit":   20,
			},
		},
	}, "")
	if rrList.Code != http.StatusOK || !strings.Contains(rrList.Body.String(), "gd-f-101") || !strings.Contains(rrList.Body.String(), "gdrive") {
		t.Fatalf("cloud_files_list(gdrive) failed: code=%d body=%s", rrList.Code, rrList.Body.String())
	}

	// 2. 第一阶段 dry_run=true 签发 confirm_token
	rrDry := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "gdrive",
				"fileid":  "gd-f-101",
				"path":    "/Movies/Demo.mkv",
				"dry_run": true,
			},
		},
	}, "")
	if rrDry.Code != http.StatusOK {
		t.Fatalf("dry_run delete failed: code=%d body=%s", rrDry.Code, rrDry.Body.String())
	}
	var rpcEnv struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rrDry.Body.Bytes(), &rpcEnv); err != nil || len(rpcEnv.Result.Content) == 0 {
		t.Fatalf("parse dry_run rpc failed: %v body=%s", err, rrDry.Body.String())
	}
	var dryDoc struct {
		ConfirmToken string `json:"confirm_token"`
		Storage      string `json:"storage"`
	}
	if err := json.Unmarshal([]byte(rpcEnv.Result.Content[0].Text), &dryDoc); err != nil || dryDoc.ConfirmToken == "" || dryDoc.Storage != "gdrive" {
		t.Fatalf("unexpected dry_run payload: %s", rpcEnv.Result.Content[0].Text)
	}

	// 3. 第二阶段携带 confirm_token 移入回收站
	rrExec := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage":       "gdrive",
				"fileid":        "gd-f-101",
				"dry_run":       false,
				"confirm_token": dryDoc.ConfirmToken,
			},
		},
	}, "")
	if rrExec.Code != http.StatusOK || !strings.Contains(rrExec.Body.String(), "gd-f-101") {
		t.Fatalf("exec delete failed: code=%d body=%s", rrExec.Code, rrExec.Body.String())
	}
	if cloud.deleteCalls.Load() != 1 || cloud.lastDelID != "gd-f-101" {
		t.Fatalf("expected trash called once for gd-f-101, got calls=%d id=%q", cloud.deleteCalls.Load(), cloud.lastDelID)
	}
}
