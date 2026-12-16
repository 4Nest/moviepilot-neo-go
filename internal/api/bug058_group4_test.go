package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type g4Env struct {
	ts           *httptest.Server
	srv          *api.Server
	database     *db.DB
	adminToken   string
	userToken    string
	mediaRoot    string
	strmRoot     string
	downloadRoot string
	cleanup      func()
}

type g4StubCloudTransferExec struct {
	renamed map[string]string
	moved   map[string]string
}

func (e *g4StubCloudTransferExec) UploadToCloud(_ context.Context, _, _, targetCloudPath string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{RemoteFileID: "up1", CloudPath: targetCloudPath}, nil
}

func (e *g4StubCloudTransferExec) RenameCloudFile(_ context.Context, _, remoteFileID, newFileName string) error {
	if remoteFileID == "" || newFileName == "" {
		return context.DeadlineExceeded
	}
	e.renamed[remoteFileID] = newFileName
	return nil
}

func (e *g4StubCloudTransferExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*chain.CloudUploadResult, error) {
	if remoteFileID == "" {
		return nil, context.DeadlineExceeded
	}
	e.moved[remoteFileID] = targetCloudDir
	name := e.renamed[remoteFileID]
	if name == "" {
		name = "moved.mkv"
	}
	return &chain.CloudUploadResult{
		RemoteFileID: remoteFileID,
		CloudPath:    strings.TrimRight(targetCloudDir, "/") + "/" + name,
		FileSize:     2048,
	}, nil
}

type g4StubDownloader struct {
	addCalls atomic.Int32
}

func (d *g4StubDownloader) Name() string { return "MockQB" }
func (d *g4StubDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *g4StubDownloader) Ping(context.Context) (string, error) {
	return "v5.0", nil
}
func (d *g4StubDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *g4StubDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	d.addCalls.Add(1)
	return &downloader.AddResult{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "ok"}, nil
}
func (d *g4StubDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *g4StubDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *g4StubDownloader) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *g4StubDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *g4StubDownloader) SetTorrentCategory(context.Context, []string, string) error { return nil }
func (d *g4StubDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error { return nil }
func (d *g4StubDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *g4StubDownloader) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *g4StubDownloader) SetWantedFiles(context.Context, string, []int, []int) error { return nil }
func (d *g4StubDownloader) Reannounce(context.Context, []string) error                 { return nil }

func newGroup4Env(t *testing.T, customize func(deps *api.Dependencies)) *g4Env {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	mediaRoot := filepath.Join(root, "media")
	strmRoot := filepath.Join(root, "strm")
	downloadRoot := filepath.Join(root, "downloads")
	for _, d := range []string{cfgDir, mediaRoot, strmRoot, downloadRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "g4_secret_key_001",
		ResourceSecretKey:                "g4_res_key_001",
		APIToken:                         "g4_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	userHash, _ := auth.HashPassword("User@2026!")
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "alice",
		HashedPassword: userHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}
	adminUser, _ := database.GetUserByName(ctx, "admin")
	aliceUser, _ := database.GetUserByName(ctx, "alice")
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, adminUser.IsSuperuser, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	userJWT, err := authSvc.CreateToken(aliceUser.ID, aliceUser.Name, aliceUser.IsSuperuser, 1, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, aliceUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	strmStore := strm.NewMemoryStore()
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			LocalRoot: mediaRoot,
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		SigningSecret:   "g4_strm_sig_secret",
		Store:           strmStore,
	})
	strmGen := strm.NewGenerator(strmWriter, strmStore, func(_ context.Context, _, _, _ string) ([]strm.CloudEntry, error) {
		return nil, nil
	}, func(_ context.Context, _, _ string) (string, error) { return "0", nil }, nil, nil)

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(`
movie:
  外语电影: {}
tv:
  欧美剧: {}
`)
	if err != nil {
		t.Fatal(err)
	}
	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	deps := api.Dependencies{
		Config:                 cfgMgr,
		DB:                     database,
		Logs:                   logMgr,
		Auth:                   authSvc,
		Recognizer:             lexEng,
		CategoryMatcher:        catMatcher,
		StrmWriter:             strmWriter,
		StrmGenerator:          strmGen,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
	}
	if customize != nil {
		customize(&deps)
	}
	srv := api.NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	return &g4Env{
		ts:           ts,
		srv:          srv,
		database:     database,
		adminToken:   adminJWT,
		userToken:    userJWT,
		mediaRoot:    mediaRoot,
		strmRoot:     strmRoot,
		downloadRoot: downloadRoot,
		cleanup: func() {
			ts.Close()
			_ = logMgr.Close(context.Background())
			_ = database.Close()
		},
	}
}

// TestBug058Group4_StorageValidationRenameSymlinkAndCloud 覆盖 BUG-145, BUG-071, BUG-179, BUG-095, BUG-096。
func TestBug058Group4_StorageValidationRenameSymlinkAndCloud(t *testing.T) {
	ctx := context.Background()

	// 准备 mock 115（用于 BUG-095）与 mock 移动云盘旧版个人云（用于 BUG-096）
	var u115InfoCalls atomic.Int32
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/open/ufile/files"):
			cid := r.URL.Query().Get("cid")
			if cid == "10001" || cid == "10002" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": []map[string]any{
						{"fid": "10003", "pid": cid, "fn": "Anime", "fc": "0", "pc": "pcA", "fs": 0},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": []any{}})
		case strings.Contains(r.URL.Path, "/open/folder/get_info"):
			u115InfoCalls.Add(1)
			fid := r.URL.Query().Get("file_id")
			if fid == "10001" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"file_id":   "10001",
						"file_name": "media",
						"paths": []map[string]any{
							{"file_id": "0", "file_name": "根目录"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "message": "not found"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
		}
	}))
	defer u115Srv.Close()

	var u139CatalogRenamed, u139ContentRenamed atomic.Int32
	u139Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "catalog/v1.0/getDisk"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"getDiskResult": map[string]any{
						"nodeCount":   "0",
						"catalogList": []any{},
						"contentList": []any{},
					},
				},
			})
		case strings.Contains(r.URL.Path, "catalog/v1.0/updateCatalogInfo"):
			u139CatalogRenamed.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case strings.Contains(r.URL.Path, "content/v1.0/updateContentInfo"):
			u139ContentRenamed.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		}
	}))
	defer u139Srv.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "test-access-token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	futureMs := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	authB64 := base64.StdEncoding.EncodeToString([]byte("web:13800001111:tok|a|b|" + strconvFormatInt(futureMs)))
	c139 := cloud139.NewClient(cloud139.Config{
		LegacyBaseURL:      u139Srv.URL,
		AllowAnyHost:       true,
		MinRequestInterval: -1,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: authB64,
		Mode:          cloud139.ModePersonalOld,
	})

	env := newGroup4Env(t, func(deps *api.Dependencies) {
		deps.Cloud115 = c115
		deps.Cloud139 = c139
	})
	defer env.cleanup()

	// BUG-145：未知存储 BT4CUnknown 必须返回 400，不得静默在本地创建目录或返回 local 条目
	unknownDir := filepath.Join(env.mediaRoot, "bt4c_should_not_exist")
	for _, ep := range []struct {
		url  string
		body map[string]any
	}{
		{"/api/v1/storage/list", map[string]any{"storage": "BT4CUnknown", "path": env.mediaRoot}},
		{"/api/v1/storage/mkdir", map[string]any{"storage": "BT4CUnknown", "path": unknownDir}},
		{"/api/v1/storage/delete", map[string]any{"storage": "BT4CUnknown", "path": unknownDir}},
		{"/api/v1/storage/rename", map[string]any{"storage": "BT4CUnknown", "path": unknownDir, "new_name": "x"}},
	} {
		resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+ep.url, env.adminToken, ep.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-145 %s 未知存储应返回 400，实际=%d body=%s", ep.url, resp.StatusCode, string(body))
		}
	}
	if _, err := os.Stat(unknownDir); !os.IsNotExist(err) {
		t.Fatalf("BUG-145：未知存储 mkdir 不得在本地创建目录 %s", unknownDir)
	}

	// BUG-071：本地 storage/rename 目标已存在返回 409 且不覆盖原文件内容
	fileA := filepath.Join(env.mediaRoot, "A.txt")
	fileB := filepath.Join(env.mediaRoot, "B.txt")
	_ = os.WriteFile(fileA, []byte("AAA"), 0o644)
	_ = os.WriteFile(fileB, []byte("BBBBB"), 0o644)
	resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/rename", env.adminToken, map[string]any{
		"storage":  "local",
		"path":     fileA,
		"new_name": "B.txt",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("BUG-071：重命名覆盖已有目标应返回 409，实际=%d body=%s", resp.StatusCode, string(body))
	}
	if gotB, _ := os.ReadFile(fileB); string(gotB) != "BBBBB" {
		t.Fatalf("BUG-071：已有目标 B.txt 内容被破坏: %q", string(gotB))
	}

	// BUG-179：本地 storage/list 对软链接返回目标文件真实大小（3 字节而非链接文本长度）
	realTarget := filepath.Join(env.mediaRoot, "Fight.Club.1999.1080p.BluRay.x264.mkv")
	_ = os.WriteFile(realTarget, []byte("XYZ"), 0o644)
	symPath := filepath.Join(env.mediaRoot, "BT4FRange.mkv")
	if err := os.Symlink(realTarget, symPath); err != nil {
		t.Fatal(err)
	}
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/list", env.adminToken, map[string]any{
		"storage": "local",
		"path":    env.mediaRoot,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("storage/list 失败: %d %s", resp.StatusCode, string(body))
	}
	var listItems []map[string]any
	if err := json.Unmarshal(body, &listItems); err != nil {
		t.Fatal(err)
	}
	foundSym := false
	for _, it := range listItems {
		if it["name"] == "BT4FRange.mkv" {
			foundSym = true
			if int64(it["size"].(float64)) != 3 {
				t.Fatalf("BUG-179：软链接 size 应为目标文件真实 3 字节，实际=%v", it["size"])
			}
		}
	}
	if !foundSym {
		t.Fatalf("storage/list 未找到软链接条目")
	}

	// BUG-095：115 仅传 fileid 列目录时先还原父目录真实路径；无法还原时不写错路径到 cloud_file_cache
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/list", env.adminToken, map[string]any{
		"storage": "u115",
		"fileid":  "10001",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-095 115 list 失败: %d %s", resp.StatusCode, string(body))
	}
	var u115Items []map[string]any
	_ = json.Unmarshal(body, &u115Items)
	if len(u115Items) != 1 || u115Items[0]["path"] != "/media/Anime" {
		t.Fatalf("BUG-095：按 fileid 列目录应还原父路径拼出 /media/Anime，实际=%+v", u115Items)
	}
	// 无法还原父路径的 10002 绝不得把错误路径 /Anime 写入 cloud_file_cache
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/list", env.adminToken, map[string]any{
		"storage": "u115",
		"fileid":  "10002",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cid-unknown list 异常: %d %s", resp.StatusCode, string(body))
	}
	if badCached, _ := env.database.GetCloudFileCacheByPath(ctx, "u115", "/Anime"); badCached != nil {
		t.Fatalf("BUG-095：无法还原父路径时绝不得把错误路径 /Anime 写入 cloud_file_cache: %+v", badCached)
	}

	// BUG-096：u139 旧模式带 fileid 重命名目录必须识别 IsDir=true 并调用 catalog/v1.0/updateCatalogInfo
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/storage/rename", env.adminToken, map[string]any{
		"storage":  "u139",
		"fileid":   "cat-dir-001",
		"new_name": "RenamedFolder",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-096 u139 rename 失败: %d %s", resp.StatusCode, string(body))
	}
	if u139CatalogRenamed.Load() != 1 || u139ContentRenamed.Load() != 0 {
		t.Fatalf("BUG-096：旧模式 u139 带 fileid 重命名目录必须走 catalogID 接口，实际 catalog=%d content=%d",
			u139CatalogRenamed.Load(), u139ContentRenamed.Load())
	}
}

// TestBug058Group4_ManualTransferPreviewHistoryAndPolicy 覆盖 BUG-066, 067, 097, 154, 167, 177, 205, 206, 209。
func TestBug058Group4_ManualTransferPreviewHistoryAndPolicy(t *testing.T) {
	ctx := context.Background()
	cloudExec := &g4StubCloudTransferExec{
		renamed: make(map[string]string),
		moved:   make(map[string]string),
	}
	dlStub := &g4StubDownloader{}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "MockQB",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, dlStub)

	// mock u139 服务端（用于 BUG-097 仅传路径反查 FileID、size 与伴生字幕）
	u139Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/file/list"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"nextPageCursor": nil,
					"items": []map[string]any{
						{"fileId": "u139-video-1", "name": "Fight.Club.1999.1080p.BluRay.mkv", "type": "file", "size": 4096},
						{"fileId": "u139-sub-1", "name": "Fight.Club.1999.1080p.BluRay.zh.ass", "type": "file", "size": 256},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		}
	}))
	defer u139Srv.Close()
	futureMs := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	authB64 := base64.StdEncoding.EncodeToString([]byte("web:13800001111:tok|a|b|" + strconvFormatInt(futureMs)))
	c139 := cloud139.NewClient(cloud139.Config{
		AllowAnyHost:       true,
		MinRequestInterval: -1,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: authB64,
		Mode:          cloud139.ModePersonalNew,
		APIHost:       u139Srv.URL,
	})

	var tc *chain.TransferChain
	env := newGroup4Env(t, func(deps *api.Dependencies) {
		deps.Downloader = dlMgr
		deps.Cloud139 = c139
		tc = chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{
				LocalRoot: filepath.Join(t.TempDir(), "lib"),
				CloudRoot: "/media",
				StrmRoot:  deps.DefaultStrmRoot,
			},
			PathMutex:    keylock.NewPathMutex(),
			CloudExec:    cloudExec,
			HistoryStore: chain.NewDBTransferHistoryStore(deps.DB),
		})
		deps.TransferChain = tc
	})
	defer func() {
		if tc != nil {
			tc.Close()
		}
		env.cleanup()
	}()

	srcFile := filepath.Join(env.downloadRoot, "Fight.Club.1999.1080p.BluRay.mkv")
	_ = os.WriteFile(srcFile, []byte("video"), 0o644)

	// BUG-066：未知 target_storage 返回 400
	resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.adminToken, map[string]any{
		"path":           srcFile,
		"target_storage": "bt3-unknown",
		"tmdbid":         550,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-066：未知 target_storage 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-067：非法 transfer_type 返回 400
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.adminToken, map[string]any{
		"path":          srcFile,
		"transfer_type": "bogus",
		"tmdbid":        550,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-067：非法 transfer_type 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-206：season 超过 100 或负数在 transfer/name 与 manual 均返回 400
	for _, badSeason := range []string{"999", "-1", "abc"} {
		resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/transfer/name?filename=BT4H.Show.S01E01.mkv&filetype=tv&season="+badSeason, env.adminToken, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-206：transfer/name season=%s 应返回 400，实际=%d body=%s", badSeason, resp.StatusCode, string(body))
		}
	}
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.adminToken, map[string]any{
		"path":      srcFile,
		"type_name": "tv",
		"season":    999,
		"dry_run":   true,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-206：manual season=999 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-205：transfer/name 尊重显式 target_storage=u115
	resp, body = doAuthedJSON(t, http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename=Fight.Club.1999.1080p.BluRay.mkv&dest_root=/BT4H_preview&target_storage=u115",
		env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-205 transfer/name 失败: %d %s", resp.StatusCode, string(body))
	}
	var nameOut struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &nameOut)
	if nameOut.Data["dest_storage"] != "u115" {
		t.Fatalf("BUG-205：transfer/name 应尊重显式 target_storage=u115，实际 dest_storage=%v", nameOut.Data["dest_storage"])
	}

	// BUG-154：电影强制覆写 filetype=tv 时，media.type 与 category 同步切换，绝不出现 电视剧/外语电影/...
	resp, body = doAuthedJSON(t, http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename=Fight.Club.1999.1080p.BluRay.mkv&filetype=tv&library_type_folder=true&library_category_folder=true",
		env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-154 transfer/name 失败: %d %s", resp.StatusCode, string(body))
	}
	_ = json.Unmarshal(body, &nameOut)
	previewName, _ := nameOut.Data["name"].(string)
	if strings.Contains(previewName, "外语电影") {
		t.Fatalf("BUG-154：强制剧集类型不得生成混合电影分类路径，实际=%q", previewName)
	}
	if !strings.HasPrefix(previewName, "电视剧/欧美剧/") {
		t.Fatalf("BUG-154：强制剧集类型应匹配电视剧分类，实际=%q", previewName)
	}

	// BUG-097：u139→u139 手动整理仅传路径（无 fileid）时反查 FileID、size 与伴生字幕并成功执行
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.adminToken, map[string]any{
		"src_storage":    "u139",
		"path":           "/Fight.Club.1999.1080p.BluRay.mkv",
		"target_storage": "u139",
		"dest_root":      "/media",
		"tmdbid":         550,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-097 u139 manual 失败: %d %s", resp.StatusCode, string(body))
	}
	var manualRes api.APIResponse
	_ = json.Unmarshal(body, &manualRes)
	if !manualRes.Success {
		t.Fatalf("BUG-097：u139 仅传路径整理应反查 FileID 成功，实际=%+v", manualRes)
	}
	if cloudExec.renamed["u139-video-1"] == "" || cloudExec.moved["u139-video-1"] == "" {
		t.Fatalf("BUG-097：未反查到主视频 u139-video-1 的 FileID: renamed=%v moved=%v", cloudExec.renamed, cloudExec.moved)
	}
	if cloudExec.renamed["u139-sub-1"] == "" || cloudExec.moved["u139-sub-1"] == "" {
		t.Fatalf("BUG-097：未反查并迁移伴生字幕 u139-sub-1: renamed=%v moved=%v", cloudExec.renamed, cloudExec.moved)
	}

	// BUG-167：整理历史 status 大小写不敏感解析，非法值返回 400
	_, _ = chain.NewDBTransferHistoryStore(env.database).InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src: "/downloads/ok.mkv", Dest: "/media/ok.mkv", Status: true, Title: "OKMovie",
	})
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/history/transfer?status=TRUE", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-167 status=TRUE 应 200，实际=%d %s", resp.StatusCode, string(body))
	}
	var histOut struct {
		Data struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &histOut)
	if histOut.Data.Total < 1 {
		t.Fatalf("BUG-167 status=TRUE 应命中成功记录，实际 total=%d", histOut.Data.Total)
	}
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/history/transfer?status=BOGUS", env.adminToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-167 非法 status=BOGUS 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-209：115 上传策略拒绝未知 non_rapid_strategy
	resp, body = doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/cloud115/upload-policy", env.adminToken, map[string]any{
		"non_rapid_strategy": "BT4H_BOGUS",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-209：未知 non_rapid_strategy 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-177：POST /api/v1/download 显式指定不存在下载器返回 400 且绝不回退提交给 MockQB
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/download", env.adminToken, map[string]any{
		"downloader": "BT4D-DoesNotExist",
		"enclosure":  "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-177：不存在下载器应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}
	if dlStub.addCalls.Load() != 0 {
		t.Fatalf("BUG-177：不存在下载器不得回退真实提交到 MockQB，实际 addCalls=%d", dlStub.addCalls.Load())
	}
}

// TestBug058Group4_StrmManageAPIValidation 覆盖 BUG-150, 151, 152, 153, 180, 181。
func TestBug058Group4_StrmManageAPIValidation(t *testing.T) {
	env := newGroup4Env(t, nil)
	defer env.cleanup()

	// BUG-150：staging_prefixes 先写入 ["/BT4CStaging"] 再显式提交 [] 必须清空
	resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/mappings", env.adminToken, map[string]any{
		"staging_prefixes": []string{"/BT4CStaging"},
		"custom_mappings":  []any{},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("设置 staging_prefixes 失败: %d %s", resp.StatusCode, string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/mappings", env.adminToken, map[string]any{
		"staging_prefixes": []string{},
		"custom_mappings":  []any{},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清空 staging_prefixes 失败: %d %s", resp.StatusCode, string(body))
	}
	if strings.Contains(string(body), "/BT4CStaging") {
		t.Fatalf("BUG-150：提交 [] 后响应仍残留旧值: %s", string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/cloud/strm/overview", env.adminToken, nil)
	var ov struct {
		Data struct {
			Config struct {
				StagingPrefixes []string `json:"staging_prefixes"`
			} `json:"config"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &ov)
	if len(ov.Data.Config.StagingPrefixes) != 0 {
		t.Fatalf("BUG-150：GET overview 应为空数组，实际=%v", ov.Data.Config.StagingPrefixes)
	}

	// BUG-151：自定义映射拒绝未知 storage_slug
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/mappings", env.adminToken, map[string]any{
		"custom_mappings": []map[string]any{
			{"storage_slug": "BT4CUnknown", "cloud_dir": "/media/Movies", "strm_dir": env.strmRoot, "enabled": true},
		},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-151：未知 storage_slug 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-152：generate 非法 mode 返回 400
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/generate", env.adminToken, map[string]any{
		"mode": "BT4C_INVALID",
		"sync": true,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-152：非法 mode 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-153：generate JSON 字段类型错误返回 400 且不启动任务
	resp, body = doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/generate", env.adminToken, "application/json", []byte(`{"sync":"BT4C"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-153：JSON 类型错误应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-180 & BUG-181：模板含换行符或开启签名时缺少 {{sig}} 均返回 400
	badTemplates := []string{
		"{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}\nBT4F_SECOND_LINE",
		"{{redirect_base}}/{{filename}}?pick_code={{pick_code}}",
	}
	for _, badTpl := range badTemplates {
		resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/cloud/strm/rewrite", env.adminToken, map[string]any{
			"strm_url_template": badTpl,
			"save_template":     true,
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-180/181 rewrite 应拒绝模板 %q 返回 400，实际=%d body=%s", badTpl, resp.StatusCode, string(body))
		}
		resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/cloud/strm/overview?template="+url.QueryEscape(badTpl), env.adminToken, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-180/181 overview 预览应拒绝模板 %q 返回 400，实际=%d body=%s", badTpl, resp.StatusCode, string(body))
		}
	}
}

// TestBug058Group4_MediaServerExistsRefreshAndRBAC 覆盖 BUG-146, BUG-147, BUG-211。
func TestBug058Group4_MediaServerExistsRefreshAndRBAC(t *testing.T) {
	ctx := context.Background()
	var refreshHits atomic.Int32

	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/Library/Refresh"):
			refreshHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/Users/u1/Views"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"Id":             "lib-movies",
						"ServerId":       "secret-emby-server-id-999",
						"Name":           "Movies",
						"Type":           "CollectionFolder",
						"CollectionType": "movies",
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/Users"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}},
			})
		case strings.Contains(r.URL.Path, "/Library/VirtualFolders"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ItemId":         "lib-movies",
					"Name":           "Movies",
					"CollectionType": "movies",
					"Locations":      []string{"/media/library/movies"},
				},
			})
		case strings.Contains(r.URL.Path, "/System/Info"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "secret-emby-server-id-999",
				"ServerName": "test-emby",
				"Version":    "4.10.0",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(time.Second, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "test-emby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "test-api-key",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	env := newGroup4Env(t, func(deps *api.Dependencies) {
		deps.MediaServer = msMgr
	})
	defer env.cleanup()

	_ = env.database.SetConfig(ctx, "MediaServers", []map[string]any{
		{"name": "test-emby", "type": "emby", "enabled": true},
	})
	_ = env.database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:   "test-emby",
			Library:  "lib-movies",
			ItemID:   "64",
			ItemType: "Movie",
			Title:    "黑客帝国",
			Year:     "1999",
			TMDBID:   603,
			Path:     "/media/library/movies/The Matrix (1999).mkv",
		},
	})

	// BUG-146：exists 显式传不匹配 year=1900 严禁退化为仅按 title 命中
	resp, body := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/exists?title="+url.QueryEscape("黑客帝国")+"&year=1900", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exists 失败: %d %s", resp.StatusCode, string(body))
	}
	var exOut map[string]any
	_ = json.Unmarshal(body, &exOut)
	if exOut["item"] != nil {
		t.Fatalf("BUG-146：year=1900 不匹配时必须返回 item=null，实际=%+v", exOut["item"])
	}
	// 年份匹配 1999 应正常命中
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/exists?title="+url.QueryEscape("黑客帝国")+"&year=1999", env.adminToken, nil)
	_ = json.Unmarshal(body, &exOut)
	if exOut["item"] == nil {
		t.Fatalf("year=1999 匹配时应命中，实际=%s", string(body))
	}

	// BUG-147：Emby 全库刷新接受 server 别名
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/mediaserver/refresh", env.adminToken, map[string]any{
		"server": "test-emby",
	})
	if resp.StatusCode != http.StatusOK || refreshHits.Load() != 1 {
		t.Fatalf("BUG-147：refresh {server: test-emby} 应 200 并触发全库刷新，实际 status=%d hits=%d body=%s",
			resp.StatusCode, refreshHits.Load(), string(body))
	}

	// BUG-211：普通用户调用 library / latest / play 脱敏移除物理 path、内部 link、server_id；管理员保留
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/library", env.userToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("user library 失败: %d %s", resp.StatusCode, string(body))
	}
	var userLibs []map[string]any
	_ = json.Unmarshal(body, &userLibs)
	if len(userLibs) == 0 {
		t.Fatalf("user library 返回空")
	}
	if _, hasPath := userLibs[0]["path"]; hasPath {
		t.Fatalf("BUG-211：普通用户 library 不得返回内部物理 path: %+v", userLibs[0])
	}
	if _, hasSID := userLibs[0]["server_id"]; hasSID {
		t.Fatalf("BUG-211：普通用户 library 不得返回 server_id: %+v", userLibs[0])
	}
	if _, hasLink := userLibs[0]["link"]; hasLink {
		t.Fatalf("BUG-211：无外网 play_host 时普通用户 library 不得返回内部 link: %+v", userLibs[0])
	}

	// 管理员调用 library 保留完整字段
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/library", env.adminToken, nil)
	var adminLibs []map[string]any
	_ = json.Unmarshal(body, &adminLibs)
	if _, hasPath := adminLibs[0]["path"]; !hasPath {
		t.Fatalf("管理员 library 应保留 path: %+v", adminLibs[0])
	}
	if _, hasLink := adminLibs[0]["link"]; !hasLink {
		t.Fatalf("管理员 library 应保留 link: %+v", adminLibs[0])
	}

	// 普通用户 latest 与 play 脱敏内部 link
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/latest", env.userToken, nil)
	var userLatest []map[string]any
	_ = json.Unmarshal(body, &userLatest)
	if len(userLatest) == 0 {
		t.Fatalf("latest 返回空")
	}
	if _, hasLink := userLatest[0]["link"]; hasLink {
		t.Fatalf("BUG-211：普通用户 latest 不得返回内部 link: %+v", userLatest[0])
	}

	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/play/64?server=test-emby", env.userToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("user play 失败: %d %s", resp.StatusCode, string(body))
	}
	var playOut struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &playOut)
	if _, hasURL := playOut.Data["url"]; hasURL {
		t.Fatalf("BUG-211：无外网 play_host 时普通用户 play 不得泄露内部 url: %+v", playOut.Data)
	}
	// 管理员 play 保留完整 url
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/mediaserver/play/64?server=test-emby", env.adminToken, nil)
	_ = json.Unmarshal(body, &playOut)
	if playOut.Data["url"] == nil || playOut.Data["url"] == "" {
		t.Fatalf("管理员 play 应保留完整 url: %+v", playOut.Data)
	}
}

func strconvFormatInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

var _ = metainfo.MovieLibraryFormat
