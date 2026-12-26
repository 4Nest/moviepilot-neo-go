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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func batch2BMake139Auth(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func batch2BPostJSON(t *testing.T, tsURL, pathStr, bearer string, payload any) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(http.MethodPost, tsURL+pathStr, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// TestBatch2B_H20R03_02_U139ListByFileIDRestoresRealPathAndNeverPoisonsRoot 验证 H20-R03-02：
// 1. 先列根再仅按 fileid 列子目录时，handleStorageList 与 MCP listCloud139Files 均还原真实父路径 /Sub，
//    DB cloud_file_cache 写入 /Sub/secret.mkv，且 EnsureFolder 命中根 /media；
// 2. 冷缓存下仅按未知非根 fileid 列目录时，不写伪造根路径到 cloud_file_cache，也不污染 dirCache["/"]。
func TestBatch2B_H20R03_02_U139ListByFileIDRestoresRealPathAndNeverPoisonsRoot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "batch2b_u139_list.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	var (
		mu              sync.Mutex
		createdParentID string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/list":
			pid, _ := body["parentFileId"].(string)
			switch pid {
			case "/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-sub", "name": "Sub", "type": "folder"},
							{"fileId": "dir-real-media", "name": "media", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-sub":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-sub-media", "name": "media", "type": "folder"},
							{"fileId": "file-sub-secret", "name": "secret.mkv", "type": "file", "size": 2048},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-cold-orphan":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-cold-media", "name": "media", "type": "folder"},
							{"fileId": "file-cold-secret", "name": "cold.mkv", "type": "file", "size": 1024},
						},
						"nextPageCursor": nil,
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items":          []map[string]any{},
						"nextPageCursor": nil,
					},
				})
			}
		case "/hcy/file/create":
			pid, _ := body["parentFileId"].(string)
			mu.Lock()
			createdParentID = pid
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"fileId": "dir-new-created",
					"name":   body["name"],
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: batch2BMake139Auth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
	})

	s := NewServer(Dependencies{
		DB:       database,
		Cloud139: c139,
	})

	// 1. 先列根目录 "/"
	reqRoot := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"u139","path":"/"}`))
	rwRoot := httptest.NewRecorder()
	s.handleStorageList(rwRoot, reqRoot)
	if rwRoot.Code != http.StatusOK {
		t.Fatalf("list root failed: %d %s", rwRoot.Code, rwRoot.Body.String())
	}

	// 2. 仅按 fileid="dir-sub" 列子目录（未传 path）：必须还原真实父路径 /Sub
	reqSub := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"u139","fileid":"dir-sub"}`))
	rwSub := httptest.NewRecorder()
	s.handleStorageList(rwSub, reqSub)
	if rwSub.Code != http.StatusOK {
		t.Fatalf("list dir-sub failed: %d %s", rwSub.Code, rwSub.Body.String())
	}
	cached, err := database.GetCloudFileCacheByID(ctx, "u139", "file-sub-secret")
	if err != nil || cached == nil {
		t.Fatalf("expected cloud_file_cache entry for file-sub-secret, err=%v", err)
	}
	if cached.CloudPath != "/Sub/secret.mkv" {
		t.Fatalf("期望还原真实路径 '/Sub/secret.mkv'，实际=%q", cached.CloudPath)
	}

	// 3. 冷缓存下仅按未知 fileid="dir-cold-orphan" 列子目录（HTTP 与 MCP 两条路径）
	reqCold := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewBufferString(`{"storage":"u139","fileid":"dir-cold-orphan"}`))
	rwCold := httptest.NewRecorder()
	s.handleStorageList(rwCold, reqCold)
	if rwCold.Code != http.StatusOK {
		t.Fatalf("list dir-cold-orphan failed: %d %s", rwCold.Code, rwCold.Body.String())
	}
	if coldCached, _ := database.GetCloudFileCacheByID(ctx, "u139", "file-cold-secret"); coldCached != nil {
		t.Fatalf("未知父路径的非根 fileid 不应写入伪造路径到 cloud_file_cache，实际=%+v", coldCached)
	}

	adapter := newMCPCloudAdapter(Dependencies{DB: database, Cloud139: c139})
	mcpColdItems, err := adapter.ListCloudFiles(ctx, "u139", "", "dir-cold-orphan", 50)
	if err != nil || len(mcpColdItems) != 2 {
		t.Fatalf("MCP listCloud139Files(dir-cold-orphan) 失败: items=%+v err=%v", mcpColdItems, err)
	}
	for _, it := range mcpColdItems {
		if it.Path != "" {
			t.Fatalf("MCP 未知父路径列目录不应返回伪造路径，实际=%q", it.Path)
		}
	}
	if coldCached, _ := database.GetCloudFileCacheByID(ctx, "u139", "file-cold-secret"); coldCached != nil {
		t.Fatalf("MCP 未知父路径列目录不应写入伪造路径到 cloud_file_cache，实际=%+v", coldCached)
	}

	// 4. 验证 EnsureFolder("/media/NewShow") 仍命中真实根目录 /media(dir-real-media)
	if _, err := c139.EnsureFolder(ctx, "/media/NewShow"); err != nil {
		t.Fatalf("EnsureFolder failed: %v", err)
	}
	mu.Lock()
	gotParentID := createdParentID
	mu.Unlock()
	if gotParentID != "dir-real-media" {
		t.Fatalf("EnsureFolder 应路由到真实根 /media(dir-real-media)，实际=%q", gotParentID)
	}
}

// TestBatch2B_H20R03_03_ModeAndAccountSwitchResetsRootIDAndAPIHost 验证 H20-R03-03：
// 1. 切换模式 personal_new -> personal_old（未传 root_id 或残留 "/"）必须重置 RootID 为 RootIDPersonalOld 并清空 APIHost；
// 2. 更换账号 A -> B（表单残留旧账号 api_host）经 Backfill + Load 后必须清除 Storages 与运行期 Client 的旧 api_host。
func TestBatch2B_H20R03_03_ModeAndAccountSwitchResetsRootIDAndAPIHost(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "batch2b_u139_cfg.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	authA := batch2BMake139Auth("13800000001", time.Now().Add(30*24*time.Hour))
	authB := batch2BMake139Auth("13900000002", time.Now().Add(30*24*time.Hour))

	// 场景 1：原配置为 personal_new (RootID="/")，在 Storages 切为 personal_old（未填 root_id）
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"type": "u139",
			"name": "移动云盘",
			"config": map[string]any{
				"authorization": authA,
				"mode":          "personal_new",
				"api_host":      "https://acct-a.yun.139.com/hcy",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	PersistCloud139CredentialToDB(database, cloud139.Credential{
		Authorization: authA,
		Mode:          cloud139.ModePersonalNew,
		RootID:        cloud139.RootIDPersonalNew,
		APIHost:       "https://acct-a.yun.139.com/hcy",
	})

	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"type": "u139",
			"name": "移动云盘",
			"config": map[string]any{
				"authorization": authA,
				"mode":          "personal_old",
				"api_host":      "https://acct-a.yun.139.com/hcy",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	cli := cloud139.NewClient(cloud139.Config{StorageSlug: "u139"})
	BackfillCloud139CredentialsToStorages(ctx, database)
	LoadCloud139CredentialsFromDB(ctx, database, cli)
	snapModeSwitch := cli.SnapshotCredential()
	if snapModeSwitch.Mode != cloud139.ModePersonalOld {
		t.Fatalf("expected ModePersonalOld, got %s", snapModeSwitch.Mode)
	}
	if snapModeSwitch.RootID != cloud139.RootIDPersonalOld {
		t.Fatalf("切到 personal_old 后 RootID 应重置为 %q，实际=%q", cloud139.RootIDPersonalOld, snapModeSwitch.RootID)
	}
	if snapModeSwitch.APIHost != "" {
		t.Fatalf("切模式后旧 APIHost 应被清空，实际=%q", snapModeSwitch.APIHost)
	}

	// 场景 2：切回 personal_new 并换号为 authB（表单残留账号 A 的 api_host）
	PersistCloud139CredentialToDB(database, cloud139.Credential{
		Authorization: authA,
		Mode:          cloud139.ModePersonalNew,
		RootID:        cloud139.RootIDPersonalNew,
		APIHost:       "https://acct-a.yun.139.com/hcy",
	})
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"type": "u139",
			"name": "移动云盘",
			"config": map[string]any{
				"authorization": authB,
				"mode":          "personal_new",
				"api_host":      "https://acct-a.yun.139.com/hcy",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	BackfillCloud139CredentialsToStorages(ctx, database)
	LoadCloud139CredentialsFromDB(ctx, database, cli)
	snapAcctSwitch := cli.SnapshotCredential()
	if snapAcctSwitch.Authorization != authB {
		t.Fatalf("expected new authB, got %q", snapAcctSwitch.Authorization)
	}
	if snapAcctSwitch.APIHost != "" {
		t.Fatalf("换号后不得将账号 A 的旧 api_host 带给账号 B，实际=%q", snapAcctSwitch.APIHost)
	}
	if snapAcctSwitch.RootID != cloud139.RootIDPersonalNew {
		t.Fatalf("切回 personal_new 后 RootID 应为 %q，实际=%q", cloud139.RootIDPersonalNew, snapAcctSwitch.RootID)
	}
}

// TestBatch2B_H20R03_13_BackfillAndLoadBlockSSRFNoBleedPreserveAliases 验证 H20-R03-13：
// 1. 保存 Storages 时携带非官方明文 HTTP api_host，必须被 Backfill 清理且运行期 Client(AllowAnyHost=false) 不得向其发送凭据；
// 2. 多 u139 条目时，主条目的新凭据绝不串号写入第二条空凭据条目；
// 3. 使用 auth / token 别名配置凭据时，Backfill 不会用旧凭据回填 authorization 覆盖别名。
func TestBatch2B_H20R03_13_BackfillAndLoadBlockSSRFNoBleedPreserveAliases(t *testing.T) {
	ctx := context.Background()
	srv, database, boot, _, cleanup := newStage2SecurityServer(t, "batch2b_r03_13_tok", nil)
	defer cleanup()

	var leakedHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	// 生产默认 Client（AllowAnyHost=false）
	c139 := cloud139.NewClient(cloud139.Config{
		StorageSlug:        "u139",
		MinRequestInterval: -1,
		AllowAnyHost:       false,
	})
	srv.deps.Cloud139 = c139

	authOld := batch2BMake139Auth("13800001111", time.Now().Add(30*24*time.Hour))
	authNew := batch2BMake139Auth("13900002222", time.Now().Add(30*24*time.Hour))
	authAlias := batch2BMake139Auth("13700003333", time.Now().Add(30*24*time.Hour))
	if err := database.SetConfig(ctx, cloud139CredsConfigKey, cloud139.Credential{
		Authorization: authOld,
		Mode:          cloud139.ModePersonalNew,
		APIHost:       "https://personal-kd-njs.yun.139.com/hcy",
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. 保存含非法 api_host 的主条目 + 空凭据备用条目
	resp, raw := batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "u139_primary",
			"type": "u139",
			"name": "主移动云盘",
			"config": map[string]any{
				"authorization": authNew,
				"mode":          "personal_new",
				"api_host":      evilSrv.URL,
			},
		},
		{
			"id":   "u139_secondary",
			"type": "u139",
			"name": "备用移动云盘",
			"config": map[string]any{
				"authorization": "",
				"mode":          "personal_new",
			},
		},
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("保存 Storages 失败: status=%d body=%s", resp.StatusCode, string(raw))
	}

	// 验证运行期 Client 拒绝了非官方 api_host 且不会向 evilSrv 发送任何请求
	if gotHost := c139.SnapshotCredential().APIHost; gotHost != "" {
		t.Fatalf("运行期 Client 不得注入非法 api_host，实际=%q", gotHost)
	}
	if leakedHits.Load() != 0 {
		t.Fatalf("不得向非官方 HTTP api_host 发起任何请求，hits=%d", leakedHits.Load())
	}

	// 验证 DB Storages 中非法 api_host 已被清除，且第二条空凭据条目未被串号写入 authNew
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok {
		t.Fatalf("读取 Storages 失败: ok=%v err=%v", ok, err)
	}
	b, _ := json.Marshal(rawStorages)
	var saved []map[string]any
	_ = json.Unmarshal(b, &saved)
	if len(saved) != 2 {
		t.Fatalf("Storages 数量异常: %d", len(saved))
	}
	priCfg, _ := saved[0]["config"].(map[string]any)
	if priHost := cloudStrVal(priCfg["api_host"]); priHost != "" {
		t.Fatalf("非法 api_host 必须从 Storages 清除，实际=%q", priHost)
	}
	secCfg, _ := saved[1]["config"].(map[string]any)
	if secAuth := cloudStrVal(secCfg["authorization"]); secAuth != "" {
		t.Fatalf("第二条空凭据 u139 条目绝不可被串号写入主账号凭据，实际=%q", secAuth)
	}

	// 2. 使用 token 别名保存新凭据（同时带有脱敏占位 authorization）不得被旧凭据覆盖
	resp2, raw2 := batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "u139_primary",
			"type": "u139",
			"name": "主移动云盘",
			"config": map[string]any{
				"authorization": "******",
				"token":         authAlias,
				"mode":          "personal_new",
			},
		},
	})
	if resp2.StatusCode != http.StatusOK || !bytes.Contains(raw2, []byte(`"success":true`)) {
		t.Fatalf("保存 token 别名 Storages 失败: status=%d body=%s", resp2.StatusCode, string(raw2))
	}
	if gotAuth := c139.SnapshotCredential().Authorization; gotAuth != authAlias {
		t.Fatalf("通过 token 别名保存的新凭据应生效而不被旧凭据覆盖，期望=%q 实际=%q", authAlias, gotAuth)
	}

	// 3. 仅传 auth 别名（省略 authorization 键）不得被 Backfill 往 authorization 回填旧凭据覆盖
	authAlias2 := batch2BMake139Auth("13600004444", time.Now().Add(30*24*time.Hour))
	resp3, raw3 := batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "u139_primary",
			"type": "u139",
			"name": "主移动云盘",
			"config": map[string]any{
				"auth": authAlias2,
				"mode": "personal_new",
			},
		},
	})
	if resp3.StatusCode != http.StatusOK || !bytes.Contains(raw3, []byte(`"success":true`)) {
		t.Fatalf("保存 auth 别名 Storages 失败: status=%d body=%s", resp3.StatusCode, string(raw3))
	}
	if gotAuth := c139.SnapshotCredential().Authorization; gotAuth != authAlias2 {
		t.Fatalf("通过 auth 别名保存的新凭据应生效而不被旧凭据覆盖，期望=%q 实际=%q", authAlias2, gotAuth)
	}
}

// TestBatch2B_H20R03_14_Cloud139TestHonorsDraftModeAndRootWhenAuthMaskedOrEmpty 验证 H20-R03-14：
// /api/v1/cloud/139/test 在 authorization 为空或掩码时，必须沿用运行期凭据并真实测试草稿 mode / root_id，
// 既不静默回退测旧配置，也不污染运行期 Client 状态。
func TestBatch2B_H20R03_14_Cloud139TestHonorsDraftModeAndRootWhenAuthMaskedOrEmpty(t *testing.T) {
	var (
		newModeListCalls atomic.Int32
		legacyListCalls  atomic.Int32
		lastCatalogID    atomic.Value
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/quota":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "data": map[string]any{"diskSize": 1024, "freeDiskSize": 512},
			})
		case "/hcy/file/list":
			newModeListCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "data": map[string]any{"items": []any{}, "nextPageCursor": nil},
			})
		case "/legacy/orchestration/personalCloud/catalog/v1.0/getDisk":
			legacyListCalls.Add(1)
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if cid, ok := reqBody["catalogID"].(string); ok {
				lastCatalogID.Store(cid)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"getDiskResult": map[string]any{
						"nodeCount":   "0",
						"catalogList": nil,
						"contentList": nil,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cli := cloud139.NewClient(cloud139.Config{
		StorageSlug:        "u139",
		HTTPClient:         upstream.Client(),
		UploadHTTPClient:   upstream.Client(),
		AuthRefreshURL:     upstream.URL + "/auth/refresh",
		RoutePolicyURL:     upstream.URL + "/route",
		QuotaURL:           upstream.URL + "/quota",
		LegacyBaseURL:      upstream.URL + "/legacy",
		AllowAnyHost:       true,
		MinRequestInterval: -1,
	})
	expMs := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	authB64 := batch2BMake139Auth("13800138000", time.UnixMilli(expMs))
	cli.SyncCredential(cloud139.Credential{
		Authorization: authB64,
		Mode:          cloud139.ModePersonalNew,
		RootID:        cloud139.RootIDPersonalNew,
		APIHost:       upstream.URL + "/hcy",
		Phone:         "13800138000",
		ExpiresAt:     expMs,
	})

	srv, _, boot, _, cleanup := newStage2SecurityServer(t, "batch2b_r03_14_tok", nil)
	defer cleanup()
	srv.deps.Cloud139 = cli

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	maskedSecret := strings.Repeat("*", 6)
	wantRoot := "00019700101999999999"
	for _, authDraft := range []string{"", maskedSecret} {
		resp, body := batch2BPostJSON(t, ts.URL, "/api/v1/cloud/139/test", adminJWT, map[string]any{
			"authorization": authDraft,
			"mode":          "personal_old",
			"root_id":       wantRoot,
		})
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				Mode   string `json:"mode"`
				RootID string `json:"root_id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &out)
		if resp.StatusCode != http.StatusOK || !out.Success {
			t.Fatalf("authDraftLen=%d 期望草稿测试通过，实际 status=%d body=%s", len(authDraft), resp.StatusCode, string(body))
		}
		if out.Data.Mode != string(cloud139.ModePersonalOld) || out.Data.RootID != wantRoot {
			t.Fatalf("authDraftLen=%d 期望按草稿测试返回 mode=personal_old root_id=%s，实际 mode=%q root_id=%q",
				len(authDraft), wantRoot, out.Data.Mode, out.Data.RootID)
		}
		if gotCID, _ := lastCatalogID.Load().(string); gotCID != wantRoot {
			t.Fatalf("草稿测试必须按自定义 root_id=%s 请求旧版目录接口，实际 catalogID=%q", wantRoot, gotCID)
		}
	}
	if newModeListCalls.Load() != 0 || legacyListCalls.Load() != 2 {
		t.Fatalf("草稿模式为 personal_old 时应仅命中旧版接口 2 次，实际 new=%d legacy=%d", newModeListCalls.Load(), legacyListCalls.Load())
	}
	// 运行期配置必须保持原样不被草稿污染
	snap := cli.SnapshotCredential()
	if snap.Mode != cloud139.ModePersonalNew || snap.RootID != cloud139.RootIDPersonalNew || snap.APIHost != upstream.URL+"/hcy" {
		t.Fatalf("草稿连通测试不得修改运行期凭据，实际=%+v", snap)
	}
}
