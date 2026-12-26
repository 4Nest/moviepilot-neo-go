package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch2CLocalExec struct {
	mu    sync.Mutex
	calls [][2]string
}

func (e *batch2CLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, mode chain.TransferMode) error {
	e.mu.Lock()
	e.calls = append(e.calls, [2]string{srcPath, destPath})
	e.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if mode == chain.TransferModeLocalMove {
		return os.Rename(srcPath, destPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func (e *batch2CLocalExec) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func batch2CMakeCloud139Auth(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func batch2CDoJSON(t *testing.T, method, targetURL, bearer, apiKey string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// TestBatch2C_H20R0305_APITokenManualTransferBlocksLocal 验证 H20-R03-05：
// 全局 API_TOKEN 禁止借 /transfer/manual 绕过本地存储禁止移动/写入的显式 ACL 限制；
// 管理员交互 JWT 仍可正常执行本地手动整理。
func TestBatch2C_H20R0305_APITokenManualTransferBlocksLocal(t *testing.T) {
	ctx := context.Background()
	const apiToken = "batch2c_api_token_local_acl_01"
	srv, database, boot, tmpRoot, cleanup := newStage2SecurityServer(t, apiToken, nil)
	defer cleanup()

	dlRoot := filepath.Join(tmpRoot, "downloads")
	libRoot := filepath.Join(tmpRoot, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name": "LocalRule", "download_path": dlRoot, "library_path": libRoot,
			"library_storage": "local", "transfer_type": "move", "scraping": false, "library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	localExec := &batch2CLocalExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    localExec,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	defer tc.Close()
	srv.deps.TransferChain = tc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	srcFile := filepath.Join(dlRoot, "ACLMovie (2025).mkv")
	if err := os.WriteFile(srcFile, []byte("synthetic-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 控制组：/storage/move 拒绝 API_TOKEN 操作本地存储
	codeMove, bodyMove := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/move", "", apiToken, map[string]any{
		"storage": "local", "path": srcFile, "target_storage": "local", "target_path": libRoot,
	})
	if codeMove != http.StatusForbidden {
		t.Fatalf("expected /storage/move 403 for API_TOKEN local, got %d body=%s", codeMove, string(bodyMove))
	}

	// 2. 修复验证：API_TOKEN 调用 /transfer/manual 涉及 local 源或目标（move/copy/link/upload）均返回 403
	for _, tcCase := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "local_move",
			payload: map[string]any{
				"path": srcFile, "src_storage": "local", "target_storage": "local",
				"dest_root": libRoot, "target_path": "ACLMovie (2025).mkv",
				"transfer_type": "move", "tmdbid": 990101, "media_type": "电影", "type_name": "电影",
			},
		},
		{
			name: "local_copy_default_storage",
			payload: map[string]any{
				"path": srcFile, "dest_root": libRoot, "target_path": "ACLMovie (2025).mkv",
				"transfer_type": "copy", "tmdbid": 990101, "media_type": "电影", "type_name": "电影",
			},
		},
		{
			name: "local_link",
			payload: map[string]any{
				"path": srcFile, "src_storage": "local", "target_storage": "local",
				"dest_root": libRoot, "target_path": "ACLMovie (2025).mkv",
				"transfer_type": "link", "tmdbid": 990101, "media_type": "电影", "type_name": "电影",
			},
		},
		{
			name: "local_to_u115_upload",
			payload: map[string]any{
				"path": srcFile, "src_storage": "local", "target_storage": "u115",
				"dest_root": "/media", "transfer_type": "move", "tmdbid": 990101, "media_type": "电影", "type_name": "电影",
			},
		},
	} {
		code, body := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", "", apiToken, tcCase.payload)
		if code != http.StatusForbidden {
			t.Fatalf("case %s: expected 403 for API_TOKEN local manual transfer, got %d body=%s", tcCase.name, code, string(body))
		}
	}
	if localExec.callCount() != 0 {
		t.Fatalf("expected 0 LocalExec calls for API_TOKEN, got %d", localExec.callCount())
	}
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("expected source file untouched after API_TOKEN 403, stat err=%v", err)
	}

	// 3. 对照组：交互式管理员 JWT 调用 /transfer/manual 正常完成移动
	codeAdmin, bodyAdmin := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", adminJWT, "", map[string]any{
		"path": srcFile, "src_storage": "local", "target_storage": "local",
		"dest_root": libRoot, "target_path": "ACLMovie (2025).mkv",
		"transfer_type": "move", "tmdbid": 990101, "media_type": "电影", "type_name": "电影", "background": false,
	})
	if codeAdmin != http.StatusOK || !bytes.Contains(bodyAdmin, []byte(`"success":true`)) {
		t.Fatalf("expected admin JWT local manual transfer 200 success, got %d body=%s", codeAdmin, string(bodyAdmin))
	}
	if localExec.callCount() != 1 {
		t.Fatalf("expected 1 LocalExec call for admin JWT, got %d", localExec.callCount())
	}
}

// TestBatch2C_H20R0306_CloudSourceSpoofBlockedAtAPIAndChain 验证 H20-R03-06：
// 伪造 src_storage="u139" 不可绕过 ConfigDir 本地敏感源路径护栏，且云盘->本地或跨云组合在 API 层与 TransferChain 层均被拒绝。
func TestBatch2C_H20R0306_CloudSourceSpoofBlockedAtAPIAndChain(t *testing.T) {
	ctx := context.Background()
	srv, database, boot, tmpRoot, cleanup := newStage2SecurityServer(t, "batch2c_spoof_tok", nil)
	defer cleanup()

	secretDir := filepath.Join(boot.ConfigDir, "secrets")
	libRoot := filepath.Join(tmpRoot, "library")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(secretDir, "ProtectedVault (2025).mkv")
	if err := os.WriteFile(secretFile, []byte("protected-config-dir-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name": "LocalLibRule", "download_path": filepath.Join(tmpRoot, "downloads"), "library_path": libRoot,
			"library_storage": "local", "transfer_type": "copy", "scraping": false, "library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	localExec := &batch2CLocalExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    localExec,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	defer tc.Close()
	srv.deps.TransferChain = tc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. 显式 src_storage="u139" + target_storage="local" 必须 400 拒绝
	code1, body1 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", adminJWT, "", map[string]any{
		"path": secretFile, "src_storage": "u139", "target_storage": "local",
		"dest_root": libRoot, "target_path": "Leaked (2025).mkv",
		"transfer_type": "copy", "tmdbid": 990102, "media_type": "电影", "type_name": "电影", "background": false,
	})
	if code1 != http.StatusBadRequest {
		t.Fatalf("expected 400 for u139->local manual transfer, got %d body=%s", code1, string(body1))
	}

	// 2. 隐式 target_storage=""（由 Directories 回退到 local）同样必须被拒绝，严禁落入 LocalExec
	code2, body2 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", adminJWT, "", map[string]any{
		"path": secretFile, "src_storage": "u139",
		"transfer_type": "copy", "tmdbid": 990102, "media_type": "电影", "type_name": "电影", "background": false,
	})
	var parsed2 APIResponse
	_ = json.Unmarshal(body2, &parsed2)
	if code2 == http.StatusOK && parsed2.Success {
		t.Fatalf("expected implicit u139->local manual transfer rejected, got success=true body=%s", string(body2))
	}

	// 3. 跨云 u139->u115 必须 400 拒绝
	code3, body3 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", adminJWT, "", map[string]any{
		"path": "/Cloud/Movie.mkv", "src_storage": "u139", "target_storage": "u115",
		"dest_root": "/media", "tmdbid": 990102, "media_type": "电影", "type_name": "电影",
	})
	if code3 != http.StatusBadRequest {
		t.Fatalf("expected 400 for cross-cloud u139->u115 manual transfer, got %d body=%s", code3, string(body3))
	}

	// 4. TransferChain.Execute 领域底线护栏：直接传入云盘 SrcStorage + 本地模式或上传模式均报错且零 LocalExec 调用
	rel, err := domain.NewMediaRelPath("Leaked (2025)/Leaked (2025).mkv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tc.Execute(ctx, chain.TransferTask{
		Mode:         chain.TransferModeLocalCopy,
		SrcStorage:   "u139",
		SrcPath:      secretFile,
		DestStorage:  "local",
		DestRoot:     libRoot,
		MediaRelPath: rel,
	}); err == nil {
		t.Fatalf("expected TransferChain.Execute to reject u139->local TransferModeLocalCopy")
	}
	if _, err := tc.Execute(ctx, chain.TransferTask{
		Mode:         chain.TransferModeLocalUpload115,
		SrcStorage:   "u139",
		SrcPath:      secretFile,
		DestStorage:  "u115",
		DestRoot:     "/media",
		MediaRelPath: rel,
	}); err == nil {
		t.Fatalf("expected TransferChain.Execute to reject cross-cloud TransferModeLocalUpload115")
	}

	if localExec.callCount() != 0 {
		t.Fatalf("expected 0 LocalExec calls for all spoofed cloud sources, got %d", localExec.callCount())
	}
}

// TestBatch2C_H20R0308_StrmMappingsAndRewriteRequireInteractiveAdminAndValidateStaging 验证 H20-R03-08：
// POST /cloud/strm/mappings 与 POST /cloud/strm/rewrite 收口到 RequireInteractiveAdmin，
// 且严格拒绝非法 staging_prefixes（如 "/"、"///"、".."）。
func TestBatch2C_H20R0308_StrmMappingsAndRewriteRequireInteractiveAdminAndValidateStaging(t *testing.T) {
	ctx := context.Background()
	const apiToken = "batch2c_strm_acl_token_01"
	srv, database, boot, tmpRoot, cleanup := newStage2SecurityServer(t, apiToken, nil)
	defer cleanup()

	strmOut := filepath.Join(tmpRoot, "strm")
	srv.deps.DefaultStrmRoot = strmOut
	if err := database.SetConfig(ctx, U115StrmConfigKey, map[string]any{
		"strm_url_template": "http://trusted.local/{path}",
		"strm_output_dir":   strmOut,
		"staging_prefixes":  []string{"/BT"},
		"custom_mappings":   []any{},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. API_TOKEN 调用 POST /cloud/strm/mappings 必须 403
	codeMap, bodyMap := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/cloud/strm/mappings", "", apiToken, map[string]any{
		"custom_mappings": []map[string]any{
			{"id": "evil-map", "name": "evil", "cloud_dir": "/media/movies", "strm_dir": filepath.Join(strmOut, "evil"), "storage_slug": "u115", "enabled": true},
		},
		"staging_prefixes": []string{"/CustomTmp"},
	})
	if codeMap != http.StatusForbidden {
		t.Fatalf("expected 403 for API_TOKEN POST /cloud/strm/mappings, got %d body=%s", codeMap, string(bodyMap))
	}

	// 2. API_TOKEN 调用 POST /cloud/strm/rewrite 必须 403
	codeRewrite, bodyRewrite := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/cloud/strm/rewrite", "", apiToken, map[string]any{
		"strm_url_template": "http://evil.invalid/{path}",
		"save_template":     true,
	})
	if codeRewrite != http.StatusForbidden {
		t.Fatalf("expected 403 for API_TOKEN POST /cloud/strm/rewrite, got %d body=%s", codeRewrite, string(bodyRewrite))
	}

	// 3. 交互管理员传入非法 staging_prefixes（"/"、"///"、含 ".."）在 /cloud/strm/mappings 与 /system/setting/U115StrmConfig 均返回 400
	for _, bad := range [][]string{{"/"}, {"///"}, {"/."}, {"/../BT"}, {"/BT", "/"}} {
		codeBad, bodyBad := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/cloud/strm/mappings", adminJWT, "", map[string]any{
			"staging_prefixes": bad,
		})
		if codeBad != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid staging_prefixes=%v on /cloud/strm/mappings, got %d body=%s", bad, codeBad, string(bodyBad))
		}
	}
	codeSetBad, bodySetBad := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/system/setting/U115StrmConfig", adminJWT, "", map[string]any{
		"staging_prefixes": []string{"/"},
	})
	if codeSetBad != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid staging_prefixes on /system/setting/U115StrmConfig, got %d body=%s", codeSetBad, string(bodySetBad))
	}

	// 验证原配置未被污染
	cfgAfterReject := LoadStrmRuntimeConfig(ctx, database, strmOut, "http://127.0.0.1:3001")
	if len(cfgAfterReject.CustomMappings) != 0 {
		t.Fatalf("expected custom_mappings unchanged after 403/400, got %+v", cfgAfterReject.CustomMappings)
	}
	for _, sp := range cfgAfterReject.StagingPrefixes {
		if sp == "/" {
			t.Fatalf("expected staging_prefixes not containing \"/\", got %+v", cfgAfterReject.StagingPrefixes)
		}
	}

	// 4. 对照组：交互管理员传入合法 staging_prefixes 与 custom_mappings 正常保存成功
	validDir := filepath.Join(strmOut, "movies")
	codeOK, bodyOK := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/cloud/strm/mappings", adminJWT, "", map[string]any{
		"staging_prefixes": []string{"/CustomStaging"},
		"custom_mappings": []map[string]any{
			{"id": "ok-map", "name": "ok", "cloud_dir": "/media/movies", "strm_dir": validDir, "storage_slug": "u115", "enabled": true},
		},
	})
	if codeOK != http.StatusOK || !bytes.Contains(bodyOK, []byte(`"success":true`)) {
		t.Fatalf("expected interactive admin valid mappings 200 success, got %d body=%s", codeOK, string(bodyOK))
	}
}

// TestBatch2C_H20R0309_CloudProtectedRootFailClosedOnLookupError 验证 H20-R03-09：
// 当受保护云盘目录的 GetItemStrict/GetItem 查询因上游 500 失败且目标缺少服务端权威路径时，
// delete/move/rename 均 Fail-Closed 拒绝仅传 fileid（或伪造假 path+fileid）的请求。
func TestBatch2C_H20R0309_CloudProtectedRootFailClosedOnLookupError(t *testing.T) {
	ctx := context.Background()

	var (
		u139FailList atomic.Bool
		u139Trashed  atomic.Int32
		u139Moved    atomic.Int32
		u139Renamed  atomic.Int32
	)
	u139FailList.Store(true)

	var u139Srv *httptest.Server
	u139Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/list":
			if u139FailList.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "500", "message": "upstream unavailable"})
				return
			}
			// 正常返回空目录（保护根未在云端创建 -> ErrNotFound）
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"items": []any{}, "nextPageCursor": nil}})
		case "/hcy/recyclebin/batchTrash":
			u139Trashed.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/file/batchMove":
			u139Moved.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/file/update":
			u139Renamed.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer u139Srv.Close()

	var u115Deleted atomic.Int32
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 500, "message": "upstream error"})
		case "/open/ufile/delete":
			u115Deleted.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer u115Srv.Close()

	c139 := cloud139.NewClient(cloud139.Config{MinRequestInterval: -1, AllowAnyHost: true})
	c139.SyncCredential(cloud139.Credential{
		Authorization: batch2CMakeCloud139Auth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
		APIHost:       u139Srv.URL + "/hcy",
	})
	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "batch2c-u115-tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})

	srv, database, boot, _, cleanup := newStage2SecurityServer(t, "batch2c_h09_tok", nil)
	defer cleanup()
	srv.deps.Cloud139 = c139
	srv.deps.Cloud115 = c115

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{"name": "Protected139", "library_storage": "u139", "library_path": "/ProtectedMedia/Movies"},
		map[string]any{"name": "Protected115", "library_storage": "u115", "library_path": "/Protected115/Movies"},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. u139 仅传 fileid 或伪造假 path，在 GetItemStrict 500 失败时 delete/move/rename 均必须 403 Fail-Closed
	codeDel139, bodyDel139 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
		"storage": "u139", "fileid": "id-protected-movies",
	})
	if codeDel139 != http.StatusForbidden {
		t.Fatalf("expected 403 Fail-Closed for u139 delete by fileid when GetItemStrict fails, got %d body=%s", codeDel139, string(bodyDel139))
	}
	codeDel139Fake, bodyDel139Fake := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
		"storage": "u139", "fileid": "id-protected-movies", "path": "/SafeFake/demo.mkv",
	})
	if codeDel139Fake != http.StatusForbidden {
		t.Fatalf("expected 403 Fail-Closed for u139 delete with fake path+fileid when GetItemStrict fails, got %d body=%s", codeDel139Fake, string(bodyDel139Fake))
	}
	codeMove139, bodyMove139 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/move", adminJWT, "", map[string]any{
		"storage": "u139", "fileid": "id-protected-movies", "target_fileid": "dest-dir-id", "target_path": "/Archive",
	})
	if codeMove139 != http.StatusForbidden {
		t.Fatalf("expected 403 Fail-Closed for u139 move by fileid when GetItemStrict fails, got %d body=%s", codeMove139, string(bodyMove139))
	}
	codeRen139, bodyRen139 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/rename", adminJWT, "", map[string]any{
		"storage": "u139", "fileid": "id-protected-movies", "new_name": "RenamedMovies",
	})
	if codeRen139 != http.StatusForbidden {
		t.Fatalf("expected 403 Fail-Closed for u139 rename by fileid when GetItemStrict fails, got %d body=%s", codeRen139, string(bodyRen139))
	}
	if u139Trashed.Load() != 0 || u139Moved.Load() != 0 || u139Renamed.Load() != 0 {
		t.Fatalf("expected 0 u139 write calls under Fail-Closed, got trash=%d move=%d rename=%d", u139Trashed.Load(), u139Moved.Load(), u139Renamed.Load())
	}

	// 2. u115 仅传 fileid，在 GetItem 500 失败时同样必须 403 Fail-Closed
	codeDel115, bodyDel115 := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
		"storage": "u115", "fileid": "115-protected-movies",
	})
	if codeDel115 != http.StatusForbidden {
		t.Fatalf("expected 403 Fail-Closed for u115 delete by fileid when GetItem fails, got %d body=%s", codeDel115, string(bodyDel115))
	}
	if u115Deleted.Load() != 0 {
		t.Fatalf("expected 0 u115 delete calls under Fail-Closed, got %d", u115Deleted.Load())
	}

	// 3. 对照组：保护根查询返回明确不存在（ErrNotFound）时，正常文件删除应成功放行
	u139FailList.Store(false)
	codeCtrl, bodyCtrl := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
		"storage": "u139", "fileid": "id-normal-file",
	})
	if codeCtrl != http.StatusOK || !bytes.Contains(bodyCtrl, []byte(`"success":true`)) || u139Trashed.Load() != 1 {
		t.Fatalf("expected normal u139 delete succeed when protected root is confirmed absent, got %d body=%s trashed=%d", codeCtrl, string(bodyCtrl), u139Trashed.Load())
	}
}

// TestBatch2C_H20R0310_LocalPathGuardSymlinkRootAndCaseInsensitiveProtectedRoot 验证 H20-R03-10：
// matchProtectedLocalConfiguredRoot 大小写不敏感且拦截指向 "/" 的符号链接，
// /api/v1/storage/delete 拒绝删除指向 "/" 的软链接及受保护配置目录的异大小写路径。
func TestBatch2C_H20R0310_LocalPathGuardSymlinkRootAndCaseInsensitiveProtectedRoot(t *testing.T) {
	ctx := context.Background()
	srv, database, boot, tmpRoot, cleanup := newStage2SecurityServer(t, "batch2c_h10_tok", nil)
	defer cleanup()

	protectedCaseDir := filepath.Join(tmpRoot, "ProtectedCaseMedia", "Movies")
	if err := os.MkdirAll(protectedCaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lowerCaseTarget := filepath.Join(tmpRoot, "protectedcasemedia", "movies")
	lowerCaseAncestor := filepath.Join(tmpRoot, "protectedcasemedia")

	if _, blocked := matchProtectedLocalConfiguredRoot(lowerCaseTarget, []string{protectedCaseDir}); !blocked {
		t.Fatalf("expected matchProtectedLocalConfiguredRoot to block case-variant protected root")
	}
	if _, blocked := matchProtectedLocalConfiguredRoot(lowerCaseAncestor, []string{protectedCaseDir}); !blocked {
		t.Fatalf("expected matchProtectedLocalConfiguredRoot to block case-variant ancestor of protected root")
	}

	symToRoot := filepath.Join(tmpRoot, "sym_to_root")
	if err := os.Symlink("/", symToRoot); err != nil {
		t.Fatalf("create symlink to / failed: %v", err)
	}
	if _, blocked := matchProtectedLocalConfiguredRoot(symToRoot, []string{protectedCaseDir}); !blocked {
		t.Fatalf("expected matchProtectedLocalConfiguredRoot to block symlink pointing to /")
	}

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name": "LocalProtectedCase", "library_storage": "local", "library_path": protectedCaseDir,
		},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. 删除指向 "/" 的符号链接必须返回 403
	codeSym, bodySym := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
		"storage": "local", "path": symToRoot,
	})
	if codeSym != http.StatusForbidden {
		t.Fatalf("expected 403 when deleting symlink to /, got %d body=%s", codeSym, string(bodySym))
	}

	// 2. macOS 大小写不敏感文件系统下，异大小写路径调用 /storage/delete 必须 403 且原目录未被删除
	if runtime.GOOS == "darwin" {
		codeDel, bodyDel := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", map[string]any{
			"storage": "local", "path": lowerCaseTarget,
		})
		if codeDel != http.StatusForbidden {
			t.Fatalf("expected 403 for case-variant protected dir delete on macOS, got %d body=%s", codeDel, string(bodyDel))
		}
		if _, err := os.Stat(protectedCaseDir); err != nil {
			t.Fatalf("protected dir must remain intact after case-variant delete attempt: %v", err)
		}
	}
}

// TestBatch2C_RA03_Cloud115BatchMoveAndDeletePartialAtomicity 验证 [RA-03] 115 端：
// 21 项（20+1 分块）批量移动与批量删除在首块成功、次块失败时，
// 准确汇报 succeeded=20 / failed=1，且对首块已成功项执行 cloud_file_cache 与 STRM 同步/清理，未成功项保持原状。
func TestBatch2C_RA03_Cloud115BatchMoveAndDeletePartialAtomicity(t *testing.T) {
	ctx := context.Background()
	srv, database, ts, _, _, adminJWT, cleanup := newIssue165Env(t, "batch2c-ra03-115-tok")
	defer cleanup()
	strmRoot := t.TempDir()
	srv.deps.DefaultStrmRoot = strmRoot

	const (
		totalFiles = 21
		srcDirID   = "200"
		dstDirID   = "300"
	)

	var (
		mu          sync.Mutex
		moveCalls   int
		deleteCalls int
	)
	nameForFID := func(fid string) string { return "mov_" + fid + ".mkv" }

	u115Mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			fid := r.URL.Query().Get("file_id")
			if fid == "" {
				switch r.FormValue("path") {
				case "/Archive":
					fid = dstDirID
				case "/Inbox":
					fid = srcDirID
				}
			}
			switch fid {
			case dstDirID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"file_id": dstDirID, "file_name": "Archive", "file_category": "0",
						"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}},
					},
				})
			case srcDirID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"file_id": srcDirID, "file_name": "Inbox", "file_category": "0",
						"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"file_id": fid, "file_name": nameForFID(fid), "file_category": "1",
						"paths": []map[string]any{
							{"file_id": "0", "file_name": "根目录"},
							{"file_id": srcDirID, "file_name": "Inbox"},
						},
					},
				})
			}
		case "/open/ufile/files":
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": []map[string]any{}})
		case "/open/ufile/move":
			mu.Lock()
			moveCalls++
			call := moveCalls
			mu.Unlock()
			if call == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 400, "message": "chunk2 move failed"})
		case "/open/ufile/delete":
			mu.Lock()
			deleteCalls++
			call := deleteCalls
			mu.Unlock()
			if call == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 400, "message": "chunk2 delete failed"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer u115Mock.Close()

	srv.deps.Cloud115 = cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Mock.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "batch2c-115-tok",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})

	// 1. 115 批量移动部分失败：20 项成功 + 1 项失败
	moveItems := make([]map[string]any, 0, totalFiles)
	for i := 1; i <= totalFiles; i++ {
		fid := fmt.Sprintf("%d", 1000+i)
		cloudP := fmt.Sprintf("/Inbox/%s", nameForFID(fid))
		if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug: "u115", RemoteFileID: fid, ParentCID: srcDirID, CloudPath: cloudP, IsDir: false, FileSize: 100,
		}); err != nil {
			t.Fatal(err)
		}
		moveItems = append(moveItems, map[string]any{
			"fileid": fid, "path": cloudP, "name": nameForFID(fid), "type": "file",
		})
	}
	codeMove, bodyMove := doIssue165Req(t, ts.URL, "/api/v1/storage/move", map[string]any{
		"storage": "u115", "target_storage": "u115", "target_path": "/Archive", "target_fileid": dstDirID,
		"on_conflict": "error", "items": moveItems,
	}, "jwt", adminJWT)
	var moveResp storageBatchResponse
	if err := json.Unmarshal(bodyMove, &moveResp); err != nil {
		t.Fatalf("decode move resp failed: %v body=%s", err, string(bodyMove))
	}
	if codeMove != http.StatusOK || moveResp.Success || moveResp.Succeeded != 20 || moveResp.Failed != 1 {
		t.Fatalf("expected 115 partial move succeeded=20 failed=1 success=false, got code=%d resp=%+v", codeMove, moveResp)
	}
	for i := 0; i < 20; i++ {
		if moveResp.Results[i].Status != "moved" {
			t.Fatalf("expected item %d status=moved, got %+v", i, moveResp.Results[i])
		}
		fid := fmt.Sprintf("%d", 1001+i)
		if cached, err := database.GetCloudFileCacheByID(ctx, "u115", fid); err != nil || cached != nil {
			t.Fatalf("expected moved item %s cache invalidated, got rec=%v err=%v", fid, cached, err)
		}
	}
	if moveResp.Results[20].Status != "failed" {
		t.Fatalf("expected item 20 status=failed, got %+v", moveResp.Results[20])
	}
	if cached, err := database.GetCloudFileCacheByID(ctx, "u115", "1021"); err != nil || cached == nil {
		t.Fatalf("expected failed item 1021 cache preserved, got rec=%v err=%v", cached, err)
	}

	// 2. 115 批量删除部分失败：20 项成功清理 .strm + strm_record + cloud_file_cache，1 项失败完整保留
	delItems := make([]storageOpItem, 0, totalFiles)
	delStrms := make([]string, 0, totalFiles)
	for i := 1; i <= totalFiles; i++ {
		fid := fmt.Sprintf("%d", 2000+i)
		cloudP := fmt.Sprintf("/Inbox/%s", nameForFID(fid))
		strmP := filepath.Join(strmRoot, "u115_"+fid+".strm")
		if err := os.WriteFile(strmP, []byte("http://example.invalid/"+fid+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		delStrms = append(delStrms, strmP)
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: strmP, MediaRelPath: "u115_" + nameForFID(fid), StorageSlug: "u115",
			RemoteFileID: fid, CloudPath: cloudP, FileSize: 100,
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug: "u115", RemoteFileID: fid, ParentCID: srcDirID, CloudPath: cloudP, IsDir: false, FileSize: 100,
		}); err != nil {
			t.Fatal(err)
		}
		delItems = append(delItems, storageOpItem{Storage: "u115", FileID: fid, Path: cloudP, Name: nameForFID(fid), Type: "file"})
	}
	codeDel, bodyDel := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", storageDeleteRequest{
		Storage: "u115", Items: delItems,
	})
	var delResp storageBatchResponse
	if err := json.Unmarshal(bodyDel, &delResp); err != nil {
		t.Fatalf("decode delete resp failed: %v body=%s", err, string(bodyDel))
	}
	if codeDel != http.StatusOK || delResp.Success || delResp.Succeeded != 20 || delResp.Failed != 1 {
		t.Fatalf("expected 115 partial delete succeeded=20 failed=1 success=false, got code=%d resp=%+v", codeDel, delResp)
	}
	for i := 0; i < 20; i++ {
		fid := fmt.Sprintf("%d", 2001+i)
		if delResp.Results[i].Status != "deleted" {
			t.Fatalf("expected item %d status=deleted, got %+v", i, delResp.Results[i])
		}
		if _, err := os.Stat(delStrms[i]); !os.IsNotExist(err) {
			t.Fatalf("expected deleted item %s .strm removed, stat err=%v", fid, err)
		}
		if cached, err := database.GetCloudFileCacheByID(ctx, "u115", fid); err != nil || cached != nil {
			t.Fatalf("expected deleted item %s cache removed, got %v err=%v", fid, cached, err)
		}
		if rec, err := database.GetStrmByRemoteFileID(ctx, "u115", fid); err != nil || rec != nil {
			t.Fatalf("expected deleted item %s strm_record removed, got %v err=%v", fid, rec, err)
		}
	}
	if delResp.Results[20].Status != "failed" {
		t.Fatalf("expected item 20 status=failed, got %+v", delResp.Results[20])
	}
	if _, err := os.Stat(delStrms[20]); err != nil {
		t.Fatalf("expected failed item 2021 .strm preserved, stat err=%v", err)
	}
	if cached, err := database.GetCloudFileCacheByID(ctx, "u115", "2021"); err != nil || cached == nil {
		t.Fatalf("expected failed item 2021 cache preserved, got %v err=%v", cached, err)
	}
	if rec, err := database.GetStrmByRemoteFileID(ctx, "u115", "2021"); err != nil || rec == nil {
		t.Fatalf("expected failed item 2021 strm_record preserved, got %v err=%v", rec, err)
	}
}

// TestBatch2C_RA03_Cloud139BatchDeletePartialAtomicity 验证 [RA-03] 139 端：
// 文件批次成功回收 + 目录批次失败时，API 如实汇报 succeeded=2 / failed=1，
// 且立即清理已成功回收文件的 cloud_file_cache、strm_record 与本地 .strm，未成功目录完整保留。
func TestBatch2C_RA03_Cloud139BatchDeletePartialAtomicity(t *testing.T) {
	ctx := context.Background()
	var (
		mu        sync.Mutex
		failDirID = "dir-fail-0"
	)

	u139Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/hcy/recyclebin/batchTrash" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			FileIDs []string `json:"fileIds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, id := range body.FileIDs {
			if id == failDirID {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false, "code": "MOCK_DIR_TRASH_FAIL", "message": "simulated dir trash failure",
				})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
	}))
	defer u139Srv.Close()

	c139 := cloud139.NewClient(cloud139.Config{MinRequestInterval: -1, AllowAnyHost: true})
	c139.SyncCredential(cloud139.Credential{
		Authorization: batch2CMakeCloud139Auth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
		RootID:        cloud139.RootIDPersonalNew,
		APIHost:       u139Srv.URL + "/hcy",
	})

	srv, database, boot, _, cleanup := newStage2SecurityServer(t, "batch2c_ra03_139_tok", nil)
	defer cleanup()
	srv.deps.Cloud139 = c139
	strmRoot := t.TempDir()
	srv.deps.DefaultStrmRoot = strmRoot

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	type fixture struct {
		id       string
		cloudP   string
		strmPath string
		isDir    bool
	}
	fixtures := []fixture{
		{id: "file-ok-0", cloudP: "/srcdir/file-ok-0.mkv", strmPath: filepath.Join(strmRoot, "file-ok-0.strm"), isDir: false},
		{id: "file-ok-1", cloudP: "/srcdir/file-ok-1.mkv", strmPath: filepath.Join(strmRoot, "file-ok-1.strm"), isDir: false},
		{id: "dir-fail-0", cloudP: "/srcdir/dir-fail-0", strmPath: filepath.Join(strmRoot, "dir-fail-0.strm"), isDir: true},
	}
	reqItems := make([]storageOpItem, 0, len(fixtures))
	for _, f := range fixtures {
		if err := os.WriteFile(f.strmPath, []byte("http://example.invalid/"+f.id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: f.strmPath, MediaRelPath: filepath.Base(f.cloudP), StorageSlug: "u139",
			RemoteFileID: f.id, CloudPath: f.cloudP, FileSize: 100,
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug: "u139", RemoteFileID: f.id, ParentCID: "dir-src-139", CloudPath: f.cloudP, IsDir: f.isDir, FileSize: 100,
		}); err != nil {
			t.Fatal(err)
		}
		typ := "file"
		if f.isDir {
			typ = "dir"
		}
		reqItems = append(reqItems, storageOpItem{
			Storage: "u139", FileID: f.id, Name: strings.TrimSuffix(filepath.Base(f.cloudP), filepath.Ext(f.cloudP)), Type: typ,
		})
	}

	code, body := batch2CDoJSON(t, http.MethodPost, ts.URL+"/api/v1/storage/delete", adminJWT, "", storageDeleteRequest{
		Storage: "u139", Items: reqItems,
	})
	var resp storageBatchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response failed: %v body=%s", err, string(body))
	}
	if code != http.StatusOK || resp.Success || resp.Succeeded != 2 || resp.Failed != 1 {
		t.Fatalf("expected 139 partial delete succeeded=2 failed=1 success=false, got code=%d resp=%+v", code, resp)
	}

	// 前 2 个文件已成功回收：status=deleted，且 .strm / cloud_file_cache / strm_record 全部清除
	for i := 0; i < 2; i++ {
		if resp.Results[i].Status != "deleted" {
			t.Fatalf("expected file %d status=deleted, got %+v", i, resp.Results[i])
		}
		f := fixtures[i]
		if _, err := os.Stat(f.strmPath); !os.IsNotExist(err) {
			t.Fatalf("expected trashed file %s .strm removed, stat err=%v", f.id, err)
		}
		if cached, err := database.GetCloudFileCacheByID(ctx, "u139", f.id); err != nil || cached != nil {
			t.Fatalf("expected trashed file %s cache removed, got %v err=%v", f.id, cached, err)
		}
		if rec, err := database.GetStrmByRemoteFileID(ctx, "u139", f.id); err != nil || rec != nil {
			t.Fatalf("expected trashed file %s strm_record removed, got %v err=%v", f.id, rec, err)
		}
	}

	// 失败目录：status=failed，且 .strm / cloud_file_cache / strm_record 完整保留
	if resp.Results[2].Status != "failed" {
		t.Fatalf("expected dir status=failed, got %+v", resp.Results[2])
	}
	fDir := fixtures[2]
	if _, err := os.Stat(fDir.strmPath); err != nil {
		t.Fatalf("expected failed dir %s .strm preserved, stat err=%v", fDir.id, err)
	}
	if cached, err := database.GetCloudFileCacheByID(ctx, "u139", fDir.id); err != nil || cached == nil {
		t.Fatalf("expected failed dir %s cache preserved, got %v err=%v", fDir.id, cached, err)
	}
	if rec, err := database.GetStrmByRemoteFileID(ctx, "u139", fDir.id); err != nil || rec == nil {
		t.Fatalf("expected failed dir %s strm_record preserved, got %v err=%v", fDir.id, rec, err)
	}
}
