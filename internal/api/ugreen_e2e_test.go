package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type ugreenTestCloudResolver struct {
	mu       sync.Mutex
	requests []domain.CloudLinkRequest
}

func (r *ugreenTestCloudResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	cdn := "https://cdn-115.example.com/stream/" + req.PickCode + "?ua=" + url.QueryEscape(req.UserAgent)
	if req.StorageSlug == "u139" {
		cdn = "https://cdn-139.example.com/stream/" + req.RemoteFileID
	}
	return &domain.CloudDirectLink{
		URL:        cdn,
		ExpiresAt:  time.Now().Add(30 * time.Minute),
		FileName:   "video.mkv",
		FromCache:  false,
		PickCode:   req.PickCode,
		ResolvedAt: time.Now(),
	}, nil
}

func (r *ugreenTestCloudResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := r.ResolveDirectLink(ctx, req)
	return err
}

func (r *ugreenTestCloudResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

// TestUgreenEndToEndLocalStrmAnd302 完整端到端验收绿联播放器四大链路：
// 1. 媒体服务器配置落盘 + 密码掩码保留 + 向导连通测试 + 全套 /api/v1/mediaserver/* 接口；
// 2. 本地媒体库整理路径映射（PathMappings）-> 绿联防抖精准局部刷新（命中电影库 101）；
// 3. 115 / 139 云盘 STRM 生成（含 Disney+ & HDR10+ 特殊字符与 HMAC 签名）-> 绿联 STRM 库 103 精准刷新 -> 绿联播放器 /redirect 302 播放与签名防篡改；
// 4. Neo-Warp 302 反代对接自签 HTTPS 绿联 9443 媒体库服务：STRM 云盘片源 302 秒跳直链 + 本地原片透明回源直放 + Plex 红线守护。
func TestUgreenEndToEndLocalStrmAnd302(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// ========== 1. 启动 Mock 绿联内部加密服务（9999） ==========
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 密钥失败: %v", err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: x509.MarshalPKCS1PublicKey(&priv.PublicKey),
	}))
	decryptRSA := func(b64 string) string {
		raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		bs := priv.Size()
		var out []byte
		for off := 0; off < len(raw); off += bs {
			c, decErr := rsa.DecryptPKCS1v15(rand.Reader, priv, raw[off:off+bs])
			if decErr != nil {
				t.Fatalf("mock ugreen RSA decrypt: %v", decErr)
			}
			out = append(out, c...)
		}
		return string(out)
	}

	var (
		ugMu          sync.Mutex
		scannedLibIDs []string
	)
	ugInternalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ugreen/v1/verify/check":
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{}})
			return
		case "/ugreen/v1/verify/login":
			var req struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Username != "ugadmin" || decryptRSA(req.Password) != "TopSecret#99" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "msg": "bad auth"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"token_id":   "ug-e2e-tok",
					"public_key": base64.StdEncoding.EncodeToString([]byte(pubPEM)),
				},
			})
			return
		}

		aesKey := decryptRSA(r.Header.Get("X-Ugreen-Security-Code"))
		plainQ, _ := mediaserver.UgreenAESGCMDecrypt(r.URL.Query().Get("encrypt_query"), aesKey)
		qVals, _ := url.ParseQuery(plainQ)
		reply := func(payload any) {
			b, _ := json.Marshal(payload)
			enc, _ := mediaserver.UgreenAESGCMEncrypt(string(b), aesKey)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
		}

		switch r.URL.Path {
		case "/ugreen/v1/user/current/user":
			reply(map[string]any{"code": 200, "data": map[string]any{"uid": 1, "username": "ugadmin"}})
		case "/ugreen/v1/video/homepage/media_list":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"media_lib_info_list": []map[string]any{
						{"media_lib_set_id": 101, "media_name": "本地电影", "video_count": 1},
						{"media_lib_set_id": 103, "media_name": "云盘STRM", "video_count": 1},
					},
				},
			})
		case "/ugreen/v1/video/poster_wall/media_lib/get_folder":
			switch qVals.Get("path") {
			case "":
				reply(map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"folder_arr": []map[string]any{
							{"media_lib_set_id": 101, "path": "/volume1/video/movies"},
							{"media_lib_set_id": 103, "path": "/volume1/video/strm"},
						},
					},
				})
			case "/volume1/video/movies":
				reply(map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{"ug_video_info_id": 5001, "media_lib_set_id": 101, "type": 1, "name": "盗梦空间", "year": 2010, "tmdb_id": 27205, "path": "/volume1/video/movies/Inception (2010)/Inception.mkv"},
						},
					},
				})
			case "/volume1/video/strm":
				reply(map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{"ug_video_info_id": 5002, "media_lib_set_id": 103, "type": 2, "name": "辐射 第 1 季", "year": 2024, "tmdb_id": 106379, "path": "/volume1/video/strm/Fallout (2024)"},
						},
					},
				})
			default:
				reply(map[string]any{"code": 200, "data": map[string]any{"is_last_page": true}})
			}
		case "/ugreen/v1/video/media_lib/scan":
			ugMu.Lock()
			scannedLibIDs = append(scannedLibIDs, qVals.Get("media_lib_set_id"))
			ugMu.Unlock()
			reply(map[string]any{"code": 200, "msg": "ok"})
		case "/ugreen/v1/video/search":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"movies_list": map[string]any{
						"video_arr": []map[string]any{
							{"video_info": map[string]any{"ug_video_info_id": 5001, "media_lib_set_id": 101, "type": 1, "name": "盗梦空间", "year": 2010, "tmdb_id": 27205}},
						},
					},
					"tv_list": map[string]any{
						"video_arr": []map[string]any{
							{"video_info": map[string]any{"ug_video_info_id": 5002, "media_lib_set_id": 103, "type": 2, "name": "辐射 第 1 季", "year": 2024, "tmdb_id": 106379}},
						},
					},
				},
			})
		case "/ugreen/v2/video/details/getTV":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"season_info": []map[string]any{{"category_id": "c1", "season_num": 1}},
					"tv_info":     []map[string]any{{"category_id": "c1", "episode": 1}, {"category_id": "c1", "episode": 2}},
				},
			})
		case "/ugreen/v1/video/recently_update/get":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"video_arr": []map[string]any{
						{"video_info": map[string]any{"ug_video_info_id": 5001, "type": 1, "name": "盗梦空间", "year": 2010, "tmdb_id": 27205}},
					},
				},
			})
		case "/ugreen/v1/video/recently_played/get":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"video_arr": []map[string]any{
						{"video_info": map[string]any{"ug_video_info_id": 5002, "type": 2, "name": "辐射", "year": 2024, "tmdb_id": 106379}, "play_status": map[string]any{"progress": 0.5, "tv_name": "S01E01"}},
					},
				},
			})
		case "/ugreen/v1/video/recently_played/info":
			reply(map[string]any{
				"code": 200,
				"data": map[string]any{
					"video_info": map[string]any{"ug_video_info_id": 5001, "type": 1, "name": "盗梦空间", "tmdb_id": 27205},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ugInternalSrv.Close()

	// ========== 2. 启动测试数据库、认证、STRM Writer + RedirectHandler 与 API Server ==========
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "ugreen_e2e.db"),
		DBWALEnable:                      true,
		SecretKey:                        "ugreen-e2e-jwt-secret",
		ResourceSecretKey:                "ugreen-e2e-res-secret",
		APIToken:                         "ugreen-e2e-api-token",
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("初始化日志管理器失败: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("创建管理员失败: %v", err)
	}

	bus := eventbus.New(64)
	defer bus.Close()
	msMgr := mediaserver.NewManager(25*time.Millisecond, bus)
	defer msMgr.Close(ctx)

	localMediaRoot := filepath.Join(tmpDir, "local_media")
	strmRoot := filepath.Join(tmpDir, "strm_root")
	_ = os.MkdirAll(localMediaRoot, 0o755)
	_ = os.MkdirAll(strmRoot, 0o755)

	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:     "绿联NAS",
		Type:     mediaserver.ServerTypeUgreen,
		Host:     ugInternalSrv.URL,
		PlayHost: "https://ugreen.lan:9443",
		Username: "ugadmin",
		Password: "TopSecret#99",
		Mode:     mediaserver.UgreenModeInternal,
		PathMappings: []mediaserver.PathMapping{
			{LocalPrefix: localMediaRoot, RemotePrefix: "/volume1/video/movies"},
			{LocalPrefix: strmRoot, RemotePrefix: "/volume1/video/strm"},
		},
		Enabled: true,
	}); err != nil {
		t.Fatalf("注册绿联实例失败: %v", err)
	}

	resolver := &ugreenTestCloudResolver{}
	const signingSecret = "ugreen-strm-sign-secret"
	redirectHandler := strm.NewRedirectHandler(resolver, database, nil, signingSecret)

	srv := api.NewServer(api.Dependencies{
		DB:              database,
		Auth:            authSvc,
		Config:          cfgMgr,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(256, 4),
		Bus:             bus,
		MediaServer:     msMgr,
		RedirectHandler: redirectHandler,
	})
	apiHTTP := httptest.NewServer(srv.Handler())
	defer apiHTTP.Close()

	loginForm := url.Values{}
	loginForm.Set("username", "admin")
	loginForm.Set("password", "AdminPass123!")
	loginResp, err := http.PostForm(apiHTTP.URL+"/api/v1/login/access-token", loginForm)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("管理员登录失败: status=%v err=%v", loginResp, err)
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginBody)
	loginResp.Body.Close()
	jwtTok := loginBody.AccessToken

	doAuthReq := func(method, path string, body any) *http.Response {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, apiHTTP.URL+path, r)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, reqErr := http.DefaultClient.Do(req)
		if reqErr != nil {
			t.Fatalf("请求 %s %s 失败: %v", method, path, reqErr)
		}
		return resp
	}

	// --- 子测试 1：配置落盘 + 密码掩码保留 + 向导连通探测 + 媒体服全 API ---
	t.Run("ConfigMaskingAndMediaServerAPIs", func(t *testing.T) {
		msPayload := []map[string]any{{
			"name":           "绿联NAS",
			"type":           "ugreen",
			"enabled":        true,
			"sync_libraries": []string{"all"},
			"config": map[string]any{
				"host":       ugInternalSrv.URL,
				"play_host":  "https://ugreen.lan:9443",
				"username":   "ugadmin",
				"password":   "TopSecret#99",
				"mode":       "internal",
				"scan_mode":  "supplement_missing",
				"verify_ssl": true,
			},
		}}
		r1 := doAuthReq(http.MethodPost, "/api/v1/system/setting/MediaServers", msPayload)
		r1.Body.Close()
		if r1.StatusCode != http.StatusOK {
			t.Fatalf("保存 MediaServers 失败: HTTP %d", r1.StatusCode)
		}

		// 读取应返回掩码后的密码
		rGet := doAuthReq(http.MethodGet, "/api/v1/system/setting/MediaServers", nil)
		rawGet, _ := io.ReadAll(rGet.Body)
		rGet.Body.Close()
		if strings.Contains(string(rawGet), "TopSecret#99") {
			t.Fatalf("GET MediaServers 泄漏明文密码: %s", string(rawGet))
		}

		// 回传掩码密码应保留真实密码不覆盖
		msPayload[0]["config"].(map[string]any)["password"] = "To******99"
		r2 := doAuthReq(http.MethodPost, "/api/v1/system/setting/MediaServers", msPayload)
		r2.Body.Close()
		if r2.StatusCode != http.StatusOK {
			t.Fatalf("掩码回写 MediaServers 失败: HTTP %d", r2.StatusCode)
		}

		// 向导连通测试（传掩码密码，后端应从 DB 回填真实密码并成功探测 2 个库）
		rTest := doAuthReq(http.MethodPost, "/api/v1/system/setup-wizard/test", map[string]any{
			"kind":     "mediaserver",
			"name":     "绿联NAS",
			"type":     "ugreen",
			"host":     ugInternalSrv.URL,
			"username": "ugadmin",
			"password": "To******99",
		})
		var testResp struct {
			Success bool           `json:"success"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		}
		_ = json.NewDecoder(rTest.Body).Decode(&testResp)
		rTest.Body.Close()
		if !testResp.Success || testResp.Data["libraries"] != float64(2) {
			t.Fatalf("绿联连通测试异常: %+v", testResp)
		}

		// /api/v1/mediaserver/library / latest / playing / exists / play/{id}
		rLib := doAuthReq(http.MethodGet, "/api/v1/mediaserver/library?server=绿联NAS", nil)
		var libs []map[string]any
		_ = json.NewDecoder(rLib.Body).Decode(&libs)
		rLib.Body.Close()
		if len(libs) != 2 || libs[0]["server_type"] != "ugreen" {
			t.Fatalf("/mediaserver/library 返回异常: %+v", libs)
		}

		rLatest := doAuthReq(http.MethodGet, "/api/v1/mediaserver/latest", nil)
		var latest []map[string]any
		_ = json.NewDecoder(rLatest.Body).Decode(&latest)
		rLatest.Body.Close()
		if len(latest) == 0 || latest[0]["server_type"] != "ugreen" {
			t.Fatalf("/mediaserver/latest 返回异常: %+v", latest)
		}

		rPlaying := doAuthReq(http.MethodGet, "/api/v1/mediaserver/playing?server=绿联NAS", nil)
		var playing []map[string]any
		_ = json.NewDecoder(rPlaying.Body).Decode(&playing)
		rPlaying.Body.Close()
		if len(playing) != 1 || playing[0]["title"] != "辐射" {
			t.Fatalf("/mediaserver/playing 返回异常: %+v", playing)
		}

		rExists := doAuthReq(http.MethodGet, "/api/v1/mediaserver/exists?tmdbid=27205&title=盗梦空间&mtype=电影", nil)
		var existsResp struct {
			Item map[string]any `json:"item"`
		}
		_ = json.NewDecoder(rExists.Body).Decode(&existsResp)
		rExists.Body.Close()
		if existsResp.Item == nil || existsResp.Item["server_type"] != "ugreen" || existsResp.Item["play_url"] != "https://ugreen.lan:9443/" {
			t.Fatalf("/mediaserver/exists 返回异常: %+v", existsResp)
		}

		rPlay := doAuthReq(http.MethodGet, "/api/v1/mediaserver/play/5001?server=绿联NAS", nil)
		var playResp struct {
			Success bool           `json:"success"`
			Data    map[string]any `json:"data"`
		}
		_ = json.NewDecoder(rPlay.Body).Decode(&playResp)
		rPlay.Body.Close()
		if !playResp.Success || playResp.Data["url"] != "https://ugreen.lan:9443/" {
			t.Fatalf("/mediaserver/play/5001 返回异常: %+v", playResp)
		}
	})

	// --- 子测试 2：本地整理入库 -> PathMappings -> 绿联精准刷新本地电影库 101 ---
	t.Run("LocalTransferRefreshUgreenLibrary", func(t *testing.T) {
		ugMu.Lock()
		scannedLibIDs = nil
		ugMu.Unlock()

		localMovieFile := filepath.Join(localMediaRoot, "Inception (2010)", "Inception.mkv")
		if err := msMgr.ScheduleRefresh(ctx, "绿联NAS", localMovieFile, domain.MediaTypeMovie); err != nil {
			t.Fatalf("本地整理调度绿联刷新失败: %v", err)
		}
		if err := msMgr.FlushRefreshes(ctx); err != nil {
			t.Fatalf("FlushRefreshes 失败: %v", err)
		}
		ugMu.Lock()
		got := append([]string(nil), scannedLibIDs...)
		ugMu.Unlock()
		if len(got) != 1 || got[0] != "101" {
			t.Fatalf("本地整理刷新期望精准命中本地电影库 101，实际 %v", got)
		}
	})

	// --- 子测试 3：115/139 STRM 生成 -> 绿联 STRM 库 103 刷新 -> 绿联播放器 /redirect 302 直链 ---
	t.Run("StrmWriteRefreshAnd302RedirectPlayback", func(t *testing.T) {
		ugMu.Lock()
		scannedLibIDs = nil
		ugMu.Unlock()

		writer := strm.NewWriter(strm.WriterConfig{
			Projector:       domain.PathProjector{LocalRoot: localMediaRoot, CloudRoot: "/cloud", StrmRoot: strmRoot},
			RedirectBaseURL: apiHTTP.URL + "/redirect",
			SigningSecret:   signingSecret,
			ServerName:      "绿联NAS",
			Store:           database,
			Refresher:       msMgr,
		})
		// 写入 115 云盘 STRM（含 Disney+ & HDR10+ 特殊字符）
		rel115, err := domain.NewMediaRelPath("Fallout/Season 1/Fallout S01E01 Disney+ & HDR10+.mkv")
		if err != nil {
			t.Fatalf("构造 MediaRelPath 失败: %v", err)
		}
		rec115, err := writer.WriteAtomic(ctx, strm.WriteInput{
			MediaRelPath:  rel115,
			StorageSlug:   "u115",
			RemoteFileID:  "fid-115-1",
			PickCode:      "pcugreen115",
			CloudPath:     "/cloud/Fallout/Season 1/Fallout S01E01 Disney+ & HDR10+.mkv",
			FileSize:      2 << 30,
			Source:        "organize",
			CloudUploaded: true,
		})
		if err != nil {
			t.Fatalf("生成 115 STRM 失败: %v", err)
		}

		// 写入移动云盘 u139 STRM
		rel139, _ := domain.NewMediaRelPath("Movies/Dune (2024)/Dune.mkv")
		rec139, err := writer.WriteAtomic(ctx, strm.WriteInput{
			MediaRelPath:  rel139,
			StorageSlug:   "u139",
			RemoteFileID:  "fid-139-88",
			CloudPath:     "/cloud/Movies/Dune (2024)/Dune.mkv",
			FileSize:      3 << 30,
			Source:        "organize",
			CloudUploaded: true,
		})
		if err != nil {
			t.Fatalf("生成 139 STRM 失败: %v", err)
		}

		// 验证 STRM 写出已自动触发绿联 STRM 媒体库 103 刷新
		if err := msMgr.FlushRefreshes(ctx); err != nil {
			t.Fatalf("FlushRefreshes 失败: %v", err)
		}
		ugMu.Lock()
		gotScans := append([]string(nil), scannedLibIDs...)
		ugMu.Unlock()
		if len(gotScans) == 0 || gotScans[0] != "103" {
			t.Fatalf("STRM 写入期望精准命中绿联 STRM 库 103，实际 %v", gotScans)
		}

		// 读取 .strm 真实内容并模拟绿联播放器发 GET + HEAD + Range 请求 /redirect 获取 302 直链
		noRedirectClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}

		for _, tc := range []struct {
			name     string
			strmPath string
			wantHost string
		}{
			{"115 STRM 302", rec115.StrmPath, "cdn-115.example.com/stream/pcugreen115"},
			{"139 STRM 302", rec139.StrmPath, "cdn-139.example.com/stream/fid-139-88"},
		} {
			contentBytes, rerr := os.ReadFile(tc.strmPath)
			if rerr != nil {
				t.Fatalf("%s 读取 .strm 失败: %v", tc.name, rerr)
			}
			strmURL := strings.TrimSpace(string(contentBytes))
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, _ := http.NewRequestWithContext(ctx, method, strmURL, nil)
				req.Header.Set("User-Agent", "UGREEN-Player/2.0 (AndroidTV)")
				req.Header.Set("Client-Id", "ugreen-tv-01")
				req.Header.Set("Range", "bytes=0-65535")
				resp, perr := noRedirectClient.Do(req)
				if perr != nil {
					t.Fatalf("%s %s 失败: %v", tc.name, method, perr)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusFound {
					t.Fatalf("%s %s 期望 302，实际 %d (url=%s)", tc.name, method, resp.StatusCode, strmURL)
				}
				loc := resp.Header.Get("Location")
				if !strings.Contains(loc, tc.wantHost) {
					t.Fatalf("%s %s Location 不符: got=%q want contains %q", tc.name, method, loc, tc.wantHost)
				}
				if resp.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("%s 缺少 Cache-Control: no-store", tc.name)
				}
			}

			// 篡改签名必须被 403 阻断
			tampered := strings.Replace(strmURL, "pcugreen115", "pcHACKED115", 1)
			if tampered == strmURL {
				tampered = strings.Replace(strmURL, "fid-139-88", "fid-139-99", 1)
			}
			reqBad, _ := http.NewRequestWithContext(ctx, http.MethodGet, tampered, nil)
			respBad, _ := noRedirectClient.Do(reqBad)
			respBad.Body.Close()
			if respBad.StatusCode != http.StatusForbidden {
				t.Fatalf("%s 篡改签名期望 403，实际 %d", tc.name, respBad.StatusCode)
			}
		}

		// 验证绿联播放器 DeviceId 与 User-Agent 均正确透传给云盘直链解析器
		resolver.mu.Lock()
		lastReq := resolver.requests[len(resolver.requests)-1]
		resolver.mu.Unlock()
		if lastReq.DeviceID != "ugreen-tv-01" || !strings.Contains(lastReq.UserAgent, "UGREEN-Player") {
			t.Fatalf("绿联播放器标识未透传至直链解析器: %+v", lastReq)
		}
	})

	// --- 子测试 4：Neo-Warp 302 反代对接自签 HTTPS 绿联 9443 媒体库服务（STRM 302 秒播 + 本地直放透传 + Plex 红线守护） ---
	t.Run("NeoWarp302ProxyWithUgreen9443StrmAndLocal", func(t *testing.T) {
		// 1. 确认 Plex 依然严格被 ErrPlexProxyForbidden 阻断
		if _, err := mediaproxy.NewProxy(mediaproxy.Config{
			ServerType:  "plex",
			UpstreamURL: "http://127.0.0.1:32400",
		}); err != mediaproxy.ErrPlexProxyForbidden {
			t.Fatalf("Plex 反代红线必须保留，期望 ErrPlexProxyForbidden，实际 %v", err)
		}

		// 2. 启动自签 HTTPS 绿联 9443 上游（含 1 个 STRM 云盘影片 + 1 个本地直放影片）
		strmFilePath := filepath.Join(strmRoot, "Fallout", "Season 1", "Fallout S01E01 Disney+ & HDR10+.strm")
		localVideoPath := "/volume1/video/movies/Inception (2010)/Inception.mkv"
		var upstreamStreamHits int

		ug9443 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Items/strm-item-1/PlaybackInfo":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ug-ps-1",
					"MediaSources": []map[string]any{{
						"Id":                 "ms-strm-1",
						"Path":               strmFilePath,
						"Protocol":           "File",
						"Container":          "mkv",
						"SupportsDirectPlay": false,
						"MediaStreams":       []any{},
					}},
				})
			case "/emby/Items/local-item-2/PlaybackInfo":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ug-ps-2",
					"MediaSources": []map[string]any{{
						"Id":                 "ms-local-2",
						"Path":               localVideoPath,
						"Protocol":           "File",
						"Container":          "mkv",
						"SupportsDirectPlay": true,
					}},
				})
			case "/emby/Videos/local-item-2/stream.mkv":
				upstreamStreamHits++
				w.Header().Set("Content-Type", "video/x-matroska")
				w.Header().Set("Accept-Ranges", "bytes")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("LOCAL-UGREEN-MKV-BYTES"))
			case "/emby/Videos/strm-item-1/stream.mkv":
				t.Errorf("STRM 走 302 秒播时不应穿透回源拉取绿联视频流")
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ug9443.Close()

		proxy, err := mediaproxy.NewProxy(mediaproxy.Config{
			Enabled:                    true,
			ListenAddr:                 "127.0.0.1:0",
			ServerName:                 "绿联9443",
			ServerType:                 "ugreen",
			UpstreamURL:                ug9443.URL,
			UpstreamInsecureSkipVerify: true,
			DefaultStorage:             "u115",
			SigningSecret:              "neowarp-ugreen-secret",
			BlockFFprobeOnHit:          true,
			DisableTranscodeForStrm:    true,
			HeadDirect302:              true,
			StrmRoots:                  []string{strmRoot},
			CloudResolver:              resolver,
			StrmStore:                  database,
			MediaReader:                msMgr,
		})
		if err != nil {
			t.Fatalf("启动绿联 Neo-Warp Proxy 失败: %v", err)
		}
		defer proxy.Close()

		warpSrv := httptest.NewServer(proxy)
		defer warpSrv.Close()

		noRedirectClient := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}

		// 3. STRM 云盘片源：PlaybackInfo 强制 DirectPlay + 签发 neo_sig -> stream.mkv 毫秒级 302 跳转 115 直链
		pbReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, warpSrv.URL+"/emby/Items/strm-item-1/PlaybackInfo?api_key=ug-tok", strings.NewReader(`{}`))
		pbResp, err := http.DefaultClient.Do(pbReq)
		if err != nil {
			t.Fatalf("Neo-Warp PlaybackInfo 失败: %v", err)
		}
		var pbBody struct {
			MediaSources []struct {
				DirectStreamURL    string `json:"DirectStreamUrl"`
				SupportsDirectPlay bool   `json:"SupportsDirectPlay"`
			} `json:"MediaSources"`
		}
		_ = json.NewDecoder(pbResp.Body).Decode(&pbBody)
		pbResp.Body.Close()
		if len(pbBody.MediaSources) != 1 || !pbBody.MediaSources[0].SupportsDirectPlay || !strings.Contains(pbBody.MediaSources[0].DirectStreamURL, "neo_sig=") {
			t.Fatalf("绿联 STRM PlaybackInfo 改写失败: %+v", pbBody)
		}

		streamURL := warpSrv.URL + pbBody.MediaSources[0].DirectStreamURL
		if !strings.HasPrefix(pbBody.MediaSources[0].DirectStreamURL, "/") {
			streamURL = warpSrv.URL + "/emby/Videos/strm-item-1/stream.mkv?MediaSourceId=ms-strm-1&" + pbBody.MediaSources[0].DirectStreamURL
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			sReq, _ := http.NewRequestWithContext(ctx, method, streamURL, nil)
			sReq.Header.Set("User-Agent", "Infuse/8.0 UGREEN")
			sResp, serr := noRedirectClient.Do(sReq)
			if serr != nil {
				t.Fatalf("Neo-Warp STRM %s 失败: %v", method, serr)
			}
			sResp.Body.Close()
			if sResp.StatusCode != http.StatusFound {
				t.Fatalf("Neo-Warp 绿联 STRM %s 期望 302，实际 %d", method, sResp.StatusCode)
			}
			if !strings.Contains(sResp.Header.Get("Location"), "cdn-115.example.com/stream/pcugreen115") {
				t.Fatalf("Neo-Warp 绿联 STRM Location 不符: %s", sResp.Header.Get("Location"))
			}
		}

		// 4. 本地原片：PlaybackInfo + stream.mkv 透明回源绿联直放 206（绝不误拦本地视频）
		lpbReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, warpSrv.URL+"/emby/Items/local-item-2/PlaybackInfo?api_key=ug-tok", strings.NewReader(`{}`))
		lpbResp, err := http.DefaultClient.Do(lpbReq)
		if err != nil {
			t.Fatalf("本地原片 PlaybackInfo 失败: %v", err)
		}
		lpbResp.Body.Close()

		lsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, warpSrv.URL+"/emby/Videos/local-item-2/stream.mkv?MediaSourceId=ms-local-2", nil)
		lsReq.Header.Set("Range", "bytes=0-21")
		lsResp, err := noRedirectClient.Do(lsReq)
		if err != nil {
			t.Fatalf("本地原片直放请求失败: %v", err)
		}
		lsBody, _ := io.ReadAll(lsResp.Body)
		lsResp.Body.Close()
		if lsResp.StatusCode != http.StatusPartialContent || string(lsBody) != "LOCAL-UGREEN-MKV-BYTES" || upstreamStreamHits != 1 {
			t.Fatalf("绿联本地原片透传失败: status=%d body=%q hits=%d", lsResp.StatusCode, string(lsBody), upstreamStreamHits)
		}

		// 5. 校验 Neo-Warp 实时统计指标真实累加
		m := proxy.Metrics()
		if m.Redirect302Total < 1 || m.NeoSigFastPath < 1 {
			t.Fatalf("Neo-Warp 指标未正确记录绿联 302 命中: %+v", m)
		}
	})
}
