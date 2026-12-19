package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubCloudBackend struct {
	mu           sync.Mutex
	lastLinks    []string
	lastWPPathID string
	lastSavePath string
	lastTarget   string
	submitRes    *CloudOfflineSubmitResult

	tasks          []CloudOfflineTask
	listTasksCount atomic.Int32

	files []CloudFileItem

	previewFn   func(storage, path, fileID string, allowDir bool) (*CloudDeletePreview, error)
	deleteCalls atomic.Int32
	lastDelID   string
	lastDelPath string
}

func (s *stubCloudBackend) SubmitOffline(_ context.Context, links []string, wpPathID, savePath, targetCID string) (*CloudOfflineSubmitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastLinks = append([]string(nil), links...)
	s.lastWPPathID = wpPathID
	s.lastSavePath = savePath
	s.lastTarget = targetCID
	if s.submitRes != nil {
		return s.submitRes, nil
	}
	return &CloudOfflineSubmitResult{
		Submitted: []CloudOfflineSubmitItem{{URL: links[0], InfoHash: "0123456789abcdef0123456789abcdef01234567", WPPathID: wpPathID, TargetCID: targetCID}},
		WPPathID:  wpPathID,
		TargetCID: targetCID,
	}, nil
}

func (s *stubCloudBackend) ListOfflineTasks(_ context.Context, status string, refresh bool, limit int) ([]CloudOfflineTask, bool, map[string]any, error) {
	s.listTasksCount.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CloudOfflineTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		if status != "" && t.TransferState != status {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, refresh, map[string]any{"total": 500, "surplus": 499}, nil
}

func (s *stubCloudBackend) ListCloudFiles(_ context.Context, storage, _, _ string, limit int) ([]CloudFileItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CloudFileItem, 0, len(s.files))
	for _, f := range s.files {
		cp := f
		cp.Storage = storage
		out = append(out, cp)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *stubCloudBackend) PreviewDeleteCloudFile(_ context.Context, storage, path, fileID string, allowDir bool) (*CloudDeletePreview, error) {
	if s.previewFn != nil {
		return s.previewFn(storage, path, fileID, allowDir)
	}
	if fileID == "" {
		fileID = "9001"
	}
	if path == "" {
		path = "/Downloads/sample.mkv"
	}
	return &CloudDeletePreview{
		Storage: storage,
		FileID:  fileID,
		Name:    "sample.mkv",
		Path:    path,
		IsDir:   false,
		Size:    1024,
	}, nil
}

func (s *stubCloudBackend) DeleteCloudFile(_ context.Context, _, _, storage, fileID, path string, isDir bool) (*CloudDeleteResult, error) {
	s.deleteCalls.Add(1)
	s.mu.Lock()
	s.lastDelID = fileID
	s.lastDelPath = path
	s.mu.Unlock()
	return &CloudDeleteResult{
		Success:    true,
		Storage:    storage,
		FileID:     fileID,
		Path:       path,
		IsDir:      isDir,
		RecycleBin: true,
		Message:    "已移入回收站",
	}, nil
}

func TestMCPCloudOfflineAndFilesList(t *testing.T) {
	env := newTestEnv(t)
	cloud := &stubCloudBackend{
		tasks: []CloudOfflineTask{
			{InfoHash: "aaa", Name: "Sample A", Status: 0, Percent: 20, TransferState: "pending"},
			{InfoHash: "bbb", Name: "Sample B", Status: 2, Percent: 100, TransferState: "transferred"},
		},
		files: []CloudFileItem{
			{Type: "file", FileID: "1001", Name: "movie.mkv", Path: "/Movies/movie.mkv", Size: 2048},
		},
	}
	env.server.backend.Cloud = cloud

	// 1. cloud_offline_submit 拒绝 HTTP/PT 种子链并引导 download_add
	rrHTTP := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_offline_submit",
			"arguments": map[string]any{"url": "https://private.example.test/download.php?id=123"},
		},
	}, "")
	if rrHTTP.Code != http.StatusBadRequest || !strings.Contains(rrHTTP.Body.String(), "download_add") {
		t.Fatalf("HTTP .torrent 链接提交 115 离线必须拒绝并引导 download_add，实际 code=%d body=%s", rrHTTP.Code, rrHTTP.Body.String())
	}

	// 2. cloud_offline_submit 超过 20 条硬拒绝
	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
	}
	rrTooMany := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_offline_submit",
			"arguments": map[string]any{"urls": tooMany},
		},
	}, "")
	if rrTooMany.Code != http.StatusBadRequest {
		t.Fatalf("单次超过 20 条离线链接必须拒绝，实际 code=%d body=%s", rrTooMany.Code, rrTooMany.Body.String())
	}

	// 3. cloud_offline_submit 正常提交 magnet 并透传 wp_path_id / target_cid
	rrOK := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_offline_submit",
			"arguments": map[string]any{
				"url":        "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
				"wp_path_id": "5501",
				"target_cid": "8801",
			},
		},
	}, "")
	if rrOK.Code != http.StatusOK || cloud.lastWPPathID != "5501" || cloud.lastTarget != "8801" {
		t.Fatalf("cloud_offline_submit 透传失败: code=%d wp=%q target=%q body=%s", rrOK.Code, cloud.lastWPPathID, cloud.lastTarget, rrOK.Body.String())
	}

	// 4. cloud_offline_tasks 状态过滤与 refresh
	rrTasks := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_offline_tasks",
			"arguments": map[string]any{"status": "transferred", "refresh": true, "limit": 10},
		},
	}, "")
	if rrTasks.Code != http.StatusOK || !strings.Contains(rrTasks.Body.String(), `"Sample B"`) || strings.Contains(rrTasks.Body.String(), `"Sample A"`) {
		t.Fatalf("cloud_offline_tasks 过滤异常: code=%d body=%s", rrTasks.Code, rrTasks.Body.String())
	}

	// 5. cloud_files_list 严禁 local 与 .. 路径穿越
	rrLocal := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_list",
			"arguments": map[string]any{"storage": "local", "path": "/"},
		},
	}, "")
	if rrLocal.Code != http.StatusBadRequest {
		t.Fatalf("cloud_files_list 必须硬拒 local 存储，实际 code=%d body=%s", rrLocal.Code, rrLocal.Body.String())
	}
	rrTrav := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_list",
			"arguments": map[string]any{"storage": "u115", "path": "/Movies/../../etc"},
		},
	}, "")
	if rrTrav.Code != http.StatusBadRequest {
		t.Fatalf("cloud_files_list 必须硬拒 .. 路径穿越，实际 code=%d body=%s", rrTrav.Code, rrTrav.Body.String())
	}
	rrListOK := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_list",
			"arguments": map[string]any{"storage": "u115", "path": "/Movies", "limit": 50},
		},
	}, "")
	if rrListOK.Code != http.StatusOK || !strings.Contains(rrListOK.Body.String(), `"movie.mkv"`) {
		t.Fatalf("cloud_files_list 正常查询失败: code=%d body=%s", rrListOK.Code, rrListOK.Body.String())
	}
}

func TestMCPCloudFilesDeleteFiveLayerGuards(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	env := newTestEnv(t)
	env.server.backend.Clock = func() time.Time { return now }

	// 再签发第二把管理员密钥，测试 confirm_token 严格绑定 principal.KeyID
	admin2ID, admin2Prefix, admin2Plain, admin2Hash, err := GeneratePersonalKey()
	if err != nil {
		t.Fatalf("生成第二把管理员密钥失败: %v", err)
	}
	env.keyStore.Put(&PersonalKeyAuthRecord{
		KeyID: admin2ID, KeyHash: admin2Hash, KeyPrefix: admin2Prefix, Name: "Admin2",
		UserID: 1, Username: "admin", UserActive: true, UserSuperuser: true,
		Scopes: []string{ScopeRead, ScopeSubscribe, ScopeDownload, ScopeAdmin},
	})
	// 仅带 download scope（无 admin scope）的管理员密钥必须无法调用 cloud_files_delete
	dlOnlyID, dlOnlyPrefix, dlOnlyPlain, dlOnlyHash, _ := GeneratePersonalKey()
	env.keyStore.Put(&PersonalKeyAuthRecord{
		KeyID: dlOnlyID, KeyHash: dlOnlyHash, KeyPrefix: dlOnlyPrefix, Name: "AdminDownloadOnly",
		UserID: 1, Username: "admin", UserActive: true, UserSuperuser: true,
		Scopes: []string{ScopeRead, ScopeDownload},
	})

	cloud := &stubCloudBackend{}
	env.server.backend.Cloud = cloud

	extractToken := func(body []byte) string {
		var resp struct {
			Result struct {
				StructuredContent struct {
					ConfirmToken string `json:"confirm_token"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("解析 dry_run 响应失败: %v body=%s", err, string(body))
		}
		return resp.Result.StructuredContent.ConfirmToken
	}

	// 护栏 1：无 admin scope 必须 403；严禁 local；严禁批量数组；严禁 / 与 0
	rrScopeDeny := doRPC(t, env.server, "X-API-KEY", dlOnlyPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "9001"},
		},
	}, "")
	if rrScopeDeny.Code != http.StatusForbidden {
		t.Fatalf("无 admin scope 调用 cloud_files_delete 必须 403，实际 %d", rrScopeDeny.Code)
	}
	for _, badArgs := range []map[string]any{
		{"storage": "local", "path": "/tmp/a.mkv"},
		{"storage": "u115", "fileids": []string{"1", "2"}},
		{"storage": "u115", "fileid": "0"},
		{"storage": "u115", "path": "/"},
		{"storage": "u115", "path": "/Downloads/../etc"},
	} {
		rr := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": "cloud_files_delete", "arguments": badArgs},
		}, "")
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("非法删除参数 %+v 必须返回 400，实际 code=%d body=%s", badArgs, rr.Code, rr.Body.String())
		}
	}

	// 护栏 3：默认 allow_dir=false 禁删目录
	cloud.previewFn = func(storage, _, _ string, _ bool) (*CloudDeletePreview, error) {
		return &CloudDeletePreview{
			Storage: storage, FileID: "7777", Name: "ShowDir", Path: "/Downloads/ShowDir",
			IsDir: true, ChildCount: 12,
		}, nil
	}
	rrDirDeny := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "7777"},
		},
	}, "")
	if rrDirDeny.Code != http.StatusBadRequest {
		t.Fatalf("默认 allow_dir=false 必须拒绝目录删除，实际 code=%d body=%s", rrDirDeny.Code, rrDirDeny.Body.String())
	}
	// 显式 allow_dir=true 预览返回 child_count
	rrDirPreview := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "7777", "allow_dir": true},
		},
	}, "")
	if rrDirPreview.Code != http.StatusOK || !strings.Contains(rrDirPreview.Body.String(), `"child_count":12`) {
		t.Fatalf("显式 allow_dir=true 预览应返回 child_count=12，实际 code=%d body=%s", rrDirPreview.Code, rrDirPreview.Body.String())
	}

	// 恢复单文件预览
	cloud.previewFn = nil

	// 护栏 2：未带 confirm_token 直接 dry_run=false 必拒
	rrNoTok := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "9001", "dry_run": false},
		},
	}, "")
	if rrNoTok.Code != http.StatusBadRequest {
		t.Fatalf("缺少 confirm_token 执行删除必须返回 400，实际 code=%d body=%s", rrNoTok.Code, rrNoTok.Body.String())
	}

	// 第一阶段预览签发 confirm_token
	rrPreview := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "9001", "path": "/Downloads/sample.mkv"},
		},
	}, "")
	if rrPreview.Code != http.StatusOK {
		t.Fatalf("dry_run 预览失败: code=%d body=%s", rrPreview.Code, rrPreview.Body.String())
	}
	tok := extractToken(rrPreview.Body.Bytes())
	if !strings.HasPrefix(tok, "mpcd_") {
		t.Fatalf("应签发 mpcd_ 确认令牌，实际 %q", tok)
	}

	// 错绑校验：跨密钥（admin2）使用 -> 403；错 fileid -> 400；错 storage -> 400；错 path -> 400
	rrCrossKey := doRPC(t, env.server, "X-API-KEY", admin2Plain, "", map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u115", "fileid": "9001", "dry_run": false, "confirm_token": tok,
			},
		},
	}, "")
	if rrCrossKey.Code != http.StatusForbidden {
		t.Fatalf("跨 MCP 密钥复用 confirm_token 必须返回 403，实际 code=%d body=%s", rrCrossKey.Code, rrCrossKey.Body.String())
	}
	rrWrongID := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u115", "fileid": "9002", "dry_run": false, "confirm_token": tok,
			},
		},
	}, "")
	if rrWrongID.Code != http.StatusBadRequest {
		t.Fatalf("错配 fileid 必须返回 400，实际 code=%d body=%s", rrWrongID.Code, rrWrongID.Body.String())
	}
	rrWrongStorage := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u139", "fileid": "9001", "dry_run": false, "confirm_token": tok,
			},
		},
	}, "")
	if rrWrongStorage.Code != http.StatusBadRequest {
		t.Fatalf("错配 storage 必须返回 400，实际 code=%d body=%s", rrWrongStorage.Code, rrWrongStorage.Body.String())
	}

	// 正常二阶段执行成功
	rrExec := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u115", "fileid": "9001", "path": "/Downloads/sample.mkv", "dry_run": false, "confirm_token": tok,
			},
		},
	}, "")
	if rrExec.Code != http.StatusOK || cloud.deleteCalls.Load() != 1 {
		t.Fatalf("合法二阶段删除应成功: code=%d calls=%d body=%s", rrExec.Code, cloud.deleteCalls.Load(), rrExec.Body.String())
	}

	// 重放攻击：同一 confirm_token 第二次使用必须被拒
	rrReplay := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u115", "fileid": "9001", "dry_run": false, "confirm_token": tok,
			},
		},
	}, "")
	if rrReplay.Code != http.StatusBadRequest || cloud.deleteCalls.Load() != 1 {
		t.Fatalf("confirm_token 重放必须被拒且不重复调用删除，实际 code=%d calls=%d", rrReplay.Code, cloud.deleteCalls.Load())
	}

	// 过期校验：重新预览签发后时钟快进 121 秒，执行删除必拒
	rrPreview2 := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{
			"name":      "cloud_files_delete",
			"arguments": map[string]any{"storage": "u115", "fileid": "9001"},
		},
	}, "")
	tok2 := extractToken(rrPreview2.Body.Bytes())
	now = now.Add(121 * time.Second)
	rrExpired := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0", "id": 13, "method": "tools/call",
		"params": map[string]any{
			"name": "cloud_files_delete",
			"arguments": map[string]any{
				"storage": "u115", "fileid": "9001", "dry_run": false, "confirm_token": tok2,
			},
		},
	}, "")
	if rrExpired.Code != http.StatusBadRequest || cloud.deleteCalls.Load() != 1 {
		t.Fatalf("过期 confirm_token 必须被拒，实际 code=%d calls=%d body=%s", rrExpired.Code, cloud.deleteCalls.Load(), rrExpired.Body.String())
	}
}
