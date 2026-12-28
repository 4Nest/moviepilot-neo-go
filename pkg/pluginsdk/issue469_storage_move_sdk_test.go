package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newIssue469TestUDSClient(t *testing.T, handler http.Handler) *HostClient {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mp469-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return NewHostClient(sockPath, "issue469-token")
}

func TestIssue469_StorageMovePermissionCatalogAndIsolation(t *testing.T) {
	if !IsValidPermission(PermStorageMove) {
		t.Fatalf("期望 %s 为合法权限", PermStorageMove)
	}
	if HostFeatureStorageMove != "storage.move.v1" {
		t.Fatalf("HostFeatureStorageMove = %q, want %q", HostFeatureStorageMove, "storage.move.v1")
	}

	info := DescribePermission(PermStorageMove)
	if info.Permission != PermStorageMove || !info.HighRisk || info.RiskLevel != RiskLevelHigh {
		t.Fatalf("storage:move 必须登记为高危权限: %+v", info)
	}
	if strings.TrimSpace(info.Label) == "" || !strings.Contains(info.Description, "storage:write") || !strings.Contains(info.Description, "storage:delete") {
		t.Fatalf("storage:move 描述信息不完整: %+v", info)
	}

	// 验证 PermissionRiskCatalog 已收录且与 DescribePermission 一致
	found := false
	for _, item := range PermissionRiskCatalog() {
		if item.Permission == PermStorageMove {
			found = true
			if item != info {
				t.Fatalf("PermissionRiskCatalog 与 DescribePermission 不一致: catalog=%+v describe=%+v", item, info)
			}
			break
		}
	}
	if !found {
		t.Fatal("PermissionRiskCatalog 缺少 storage:move")
	}

	// 严格隔离：即使同时声明 storage:write 与 storage:delete，也绝不隐式包含 storage:move
	mWriteDelete := Manifest{
		APIVersion:  CurrentAPIVersion,
		Runtime:     RuntimeBinary,
		ID:          "MoveIsoTest",
		Version:     "1.0.0",
		Binary:      "bin/demo",
		Permissions: []string{PermStorageWrite, PermStorageDelete},
	}
	mWriteDelete.Normalize()
	if err := mWriteDelete.Validate(); err != nil {
		t.Fatalf("校验 manifest 失败: %v", err)
	}
	if mWriteDelete.HasPermission(PermStorageMove) {
		t.Fatal("storage:write / storage:delete 严禁隐式包含 storage:move")
	}

	mMoveOnly := Manifest{
		APIVersion:  CurrentAPIVersion,
		Runtime:     RuntimeBinary,
		ID:          "MoveOnlyTest",
		Version:     "1.0.0",
		Binary:      "bin/demo",
		Permissions: []string{PermStorageMove},
	}
	mMoveOnly.Normalize()
	if err := mMoveOnly.Validate(); err != nil {
		t.Fatalf("校验仅含 storage:move 的 manifest 失败: %v", err)
	}
	if !mMoveOnly.HasPermission(PermStorageMove) {
		t.Fatal("显式声明 storage:move 应满足 HasPermission(PermStorageMove)")
	}
	if mMoveOnly.HasPermission(PermStorageWrite) || mMoveOnly.HasPermission(PermStorageDelete) {
		t.Fatal("storage:move 严禁反向隐式包含 storage:write 或 storage:delete")
	}
}

func TestIssue469_MoveStorageClientContractTimeoutAndUnsupported(t *testing.T) {
	// 1. 正常调用与超时预算检查
	var gotMethod, gotPath string
	var gotReq StorageMoveRequest
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/storage/move", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(StorageMoveResponse{
			Success:      true,
			Storage:      "local",
			DryRun:       gotReq.DryRun,
			TargetPath:   gotReq.TargetPath,
			Total:        1,
			PlannedCount: 1,
			Items: []StorageMoveItemResult{{
				SourcePath: gotReq.Items[0].Path,
				TargetPath: gotReq.TargetPath + "/demo.mkv",
				Status:     StorageMoveStatusPlanned,
				Method:     StorageMoveMethodDryRun,
			}},
		})
	})

	cli := newIssue469TestUDSClient(t, mux)
	if budget := cli.effectiveStorageMoveTimeout(); budget < DefaultStorageMoveTimeout {
		t.Fatalf("MoveStorage 默认超时预算过短: got=%v want>=%v", budget, DefaultStorageMoveTimeout)
	}
	cli.SetTimeout(45 * time.Minute)
	if budget := cli.effectiveStorageMoveTimeout(); budget != 45*time.Minute {
		t.Fatalf("SetTimeout 更大时 MoveStorage 预算应随之放大: got=%v want=45m", budget)
	}
	cli.SetTimeout(5 * time.Second)
	if budget := cli.effectiveStorageMoveTimeout(); budget != DefaultStorageMoveTimeout {
		t.Fatalf("常规短 SetTimeout 不应截断 MoveStorage 默认长超时预算: got=%v want=%v", budget, DefaultStorageMoveTimeout)
	}

	resp, err := cli.MoveStorage(context.Background(), StorageMoveRequest{
		Storage:    "local",
		Items:      []StorageMoveItem{{Path: "/downloads/a.mkv", Name: "demo.mkv"}},
		TargetPath: "/upload/115",
		SourceRoot: "/downloads",
		DryRun:     true,
		OnConflict: StorageMoveConflictSkip,
	})
	if err != nil {
		t.Fatalf("MoveStorage 调用失败: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/host/v1/storage/move" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if !resp.Success || !resp.DryRun || resp.PlannedCount != 1 || len(resp.Items) != 1 || resp.Items[0].Status != StorageMoveStatusPlanned {
		t.Fatalf("unexpected MoveStorage response: %+v", resp)
	}

	// 2. 调用方显式 ctx deadline 必须立即生效
	slowMux := http.NewServeMux()
	slowMux.HandleFunc("/host/v1/storage/move", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		}
	})
	slowCli := newIssue469TestUDSClient(t, slowMux)
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := slowCli.MoveStorage(shortCtx, StorageMoveRequest{
		Items:      []StorageMoveItem{{Path: "/downloads/a.mkv"}},
		TargetPath: "/upload/115",
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("期望尊重调用方 ctx deadline 返回 DeadlineExceeded，实际: %v", err)
	}

	// 3. 老宿主不支持端点（路由 404）映射为 ErrUnsupportedCapability；业务 404 不误判；409 保留冲突状态码
	oldMux := http.NewServeMux()
	oldCli := newIssue469TestUDSClient(t, oldMux)
	if _, err := oldCli.MoveStorage(context.Background(), StorageMoveRequest{
		Items:      []StorageMoveItem{{Path: "/downloads/a.mkv"}},
		TargetPath: "/upload/115",
	}); !IsUnsupportedCapability(err) {
		t.Fatalf("旧宿主未注册 /host/v1/storage/move 必须返回 ErrUnsupportedCapability，实际: %v", err)
	}

	bizMux := http.NewServeMux()
	bizMux.HandleFunc("/host/v1/storage/move", func(w http.ResponseWriter, r *http.Request) {
		var req StorageMoveRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.TargetPath == "/conflict" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(StorageMoveResponse{
				Success:       false,
				ConflictCount: 1,
				Message:       "存在同名目标冲突",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "目标存储文件或目录不存在"})
	})
	bizCli := newIssue469TestUDSClient(t, bizMux)
	if _, err := bizCli.MoveStorage(context.Background(), StorageMoveRequest{
		Items:      []StorageMoveItem{{Path: "/downloads/missing.mkv"}},
		TargetPath: "/upload/115",
	}); err == nil || IsUnsupportedCapability(err) || !IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("业务 404 不得误判为 ErrUnsupportedCapability，实际: %v", err)
	}
	if _, err := bizCli.MoveStorage(context.Background(), StorageMoveRequest{
		Items:      []StorageMoveItem{{Path: "/downloads/a.mkv"}},
		TargetPath: "/conflict",
	}); err == nil || !IsHostStatus(err, http.StatusConflict) {
		t.Fatalf("409 冲突必须保留 HTTP 409 状态码，实际: %v", err)
	}
}

func TestIssue475_StorageMoveCleanupEmptyParentsSDKContract(t *testing.T) {
	// 1. 默认值零值 omitempty 序列化，100% 向后兼容旧版协议
	baseReq := StorageMoveRequest{
		Items:      []StorageMoveItem{{Path: "/downloads/task1/a.mkv"}},
		TargetPath: "/upload/115",
	}
	rawBase, err := json.Marshal(baseReq)
	if err != nil {
		t.Fatalf("marshal baseReq: %v", err)
	}
	if strings.Contains(string(rawBase), "cleanup_empty_parents") || strings.Contains(string(rawBase), "preserve_dirs") {
		t.Fatalf("默认关闭时请求 JSON 不应包含 cleanup_empty_parents/preserve_dirs: %s", string(rawBase))
	}

	// 2. 开启 cleanup_empty_parents 与 preserve_dirs 后正确往返编解码响应中的 cleaned_empty_dirs 与 cleanup_warnings
	var gotReq StorageMoveRequest
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/storage/move", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(StorageMoveResponse{
			Success:          true,
			Storage:          "local",
			TargetPath:       gotReq.TargetPath,
			Total:            1,
			MovedCount:       1,
			CleanedEmptyDirs: 2,
			Items: []StorageMoveItemResult{{
				SourcePath:       gotReq.Items[0].Path,
				TargetPath:       gotReq.TargetPath + "/a.mkv",
				Status:           StorageMoveStatusMoved,
				Method:           StorageMoveMethodRename,
				CleanedEmptyDirs: 2,
				CleanupWarnings:  []string{"跳过空父目录清理：检测到符号链接父目录"},
			}},
		})
	})

	cli := newIssue469TestUDSClient(t, mux)
	resp, err := cli.MoveStorage(context.Background(), StorageMoveRequest{
		Storage:             "local",
		Items:               []StorageMoveItem{{Path: "/downloads/seed/task1/sub/a.mkv"}},
		TargetPath:          "/upload/115",
		SourceRoot:          "/downloads",
		CleanupEmptyParents: true,
		PreserveDirs:        []string{"/downloads/seed"},
	})
	if err != nil {
		t.Fatalf("MoveStorage 失败: %v", err)
	}
	if !gotReq.CleanupEmptyParents || len(gotReq.PreserveDirs) != 1 || gotReq.PreserveDirs[0] != "/downloads/seed" {
		t.Fatalf("服务端收到的清理参数异常: %+v", gotReq)
	}
	if !resp.Success || resp.CleanedEmptyDirs != 2 || len(resp.Items) != 1 || resp.Items[0].CleanedEmptyDirs != 2 || len(resp.Items[0].CleanupWarnings) != 1 {
		t.Fatalf("客户端解析清理响应字段异常: %+v", resp)
	}
}
