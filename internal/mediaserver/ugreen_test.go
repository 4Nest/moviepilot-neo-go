package mediaserver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func generateTestRSAKeyPair(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试 RSA 密钥失败: %v", err)
	}
	pubDER := x509.MarshalPKCS1PublicKey(&priv.PublicKey)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: pubDER,
	}))
	return priv, pubPEM
}

func rsaDecryptLongForTest(t *testing.T, priv *rsa.PrivateKey, b64 string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		t.Fatalf("Base64 解码 RSA 密文失败: %v", err)
	}
	blockSize := priv.Size()
	if len(raw)%blockSize != 0 {
		t.Fatalf("RSA 密文长度 %d 不是密钥块 %d 的整数倍", len(raw), blockSize)
	}
	var out []byte
	for off := 0; off < len(raw); off += blockSize {
		chunk, err := rsa.DecryptPKCS1v15(rand.Reader, priv, raw[off:off+blockSize])
		if err != nil {
			t.Fatalf("RSA 解密失败: %v", err)
		}
		out = append(out, chunk...)
	}
	return string(out)
}

func TestUgreenCryptoRoundTrip(t *testing.T) {
	priv, pubPEM := generateTestRSAKeyPair(t)
	// 兼容 Base64 包裹的 PEM
	b64PEM := base64.StdEncoding.EncodeToString([]byte(pubPEM))
	decoded := DecodeUgreenPublicKey(b64PEM)
	if !strings.Contains(decoded, "BEGIN RSA PUBLIC KEY") {
		t.Fatalf("DecodeUgreenPublicKey 未正确解开 Base64 PEM: %q", decoded)
	}

	cr, err := NewUgreenCrypto(decoded, "tok-secret-123", "cid-test-WEB", "76363", "PC/WEB", "zh-CN")
	if err != nil {
		t.Fatalf("NewUgreenCrypto 失败: %v", err)
	}

	// 1. 长明文分块 RSA 加密 (> 245 字节)
	longText := strings.Repeat("ugreen-long-password-测试块-", 20)
	encLong, err := cr.RSAEncryptLong(longText)
	if err != nil {
		t.Fatalf("RSAEncryptLong 失败: %v", err)
	}
	if got := rsaDecryptLongForTest(t, priv, encLong); got != longText {
		t.Fatalf("RSA 分块解密不一致: got len=%d want len=%d", len(got), len(longText))
	}

	// 2. 嵌套查询参数展平与 %20 编码
	qStr := EncodeUgreenQuery(map[string]any{
		"keyword": "Fast & Furious + 2025",
		"flag":    true,
		"filter":  map[string]any{"type": 2},
		"ids":     []string{"a", "b"},
	})
	if !strings.Contains(qStr, "keyword=Fast%20%26%20Furious%20%2B%202025") ||
		!strings.Contains(qStr, "flag=true") ||
		!strings.Contains(qStr, "filter%5Btype%5D=2") ||
		!strings.Contains(qStr, "ids%5B%5D=a&ids%5B%5D=b") {
		t.Fatalf("EncodeUgreenQuery 格式异常: %s", qStr)
	}

	// 3. 完整加密请求 + 服务端解密 + 响应加密回传解密
	encReq, err := cr.BuildEncryptedRequest(
		"http://127.0.0.1:9999/ugreen/v1/video/search?extra=1",
		http.MethodPost,
		map[string]any{"keyword": "盗梦空间"},
		map[string]any{"page": 1},
		true,
	)
	if err != nil {
		t.Fatalf("BuildEncryptedRequest 失败: %v", err)
	}
	if encReq.Headers["X-Ugreen-Security-Key"] != BuildUgreenSecurityKey("tok-secret-123") {
		t.Fatalf("X-Ugreen-Security-Key 不匹配")
	}
	serverAESKey := rsaDecryptLongForTest(t, priv, encReq.Headers["X-Ugreen-Security-Code"])
	if serverAESKey != encReq.AESKey {
		t.Fatalf("AESKey RSA 传输不匹配")
	}
	serverToken := rsaDecryptLongForTest(t, priv, encReq.Headers["X-Ugreen-Token"])
	if serverToken != "tok-secret-123" {
		t.Fatalf("Token RSA 传输不匹配: %s", serverToken)
	}
	plainQ, err := UgreenAESGCMDecrypt(encReq.Params.Get("encrypt_query"), serverAESKey)
	if err != nil || !strings.Contains(plainQ, "extra=1") || !strings.Contains(plainQ, "keyword=") {
		t.Fatalf("encrypt_query 解密异常: plain=%q err=%v", plainQ, err)
	}

	respEnc, err := UgreenAESGCMEncrypt(`{"code":200,"msg":"ok","data":{"ok":true}}`, serverAESKey)
	if err != nil {
		t.Fatalf("加密响应失败: %v", err)
	}
	rawResp, _ := json.Marshal(map[string]string{"encrypt_resp_body": respEnc})
	plainResp, err := cr.DecryptResponse(rawResp, encReq.AESKey)
	if err != nil || !strings.Contains(string(plainResp), `"ok":true`) {
		t.Fatalf("DecryptResponse 失败: %q err=%v", string(plainResp), err)
	}
}

func TestUgreenInternalFullLifecycle(t *testing.T) {
	priv, pubPEM := generateTestRSAKeyPair(t)
	const wantUser = "ugadmin"
	const wantPass = "UgreenPass!2026"

	var (
		mu             sync.Mutex
		loginCount     int
		activeToken    string
		expireOnceDone bool
		scannedLibIDs  []string
		scannedTypes   []string
	)

	writeEncrypted := func(w http.ResponseWriter, aesKey string, payload any) {
		plain, _ := json.Marshal(payload)
		enc, err := UgreenAESGCMEncrypt(string(plain), aesKey)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ugreen/v1/verify/check":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "ok", "data": map[string]any{}})
			return
		case "/ugreen/v1/verify/login":
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			plainPass := rsaDecryptLongForTest(t, priv, body.Password)
			if body.Username != wantUser || plainPass != wantPass {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "msg": "invalid credentials"})
				return
			}
			mu.Lock()
			loginCount++
			activeToken = "ug-session-token-" + string(rune('0'+loginCount))
			tok := activeToken
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"msg":  "ok",
				"data": map[string]any{
					"token_id":     tok,
					"static_token": "static-" + tok,
					"is_ugk":       false,
					"public_key":   base64.StdEncoding.EncodeToString([]byte(pubPEM)),
				},
			})
			return
		case "/ugreen/v2/video/getImaStream":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nUGREENIMG"))
			return
		}

		// 校验加密头并解密 query
		mu.Lock()
		tok := activeToken
		shouldExpire := !expireOnceDone && r.URL.Path == "/ugreen/v1/video/media_lib/get_user_list"
		if shouldExpire {
			expireOnceDone = true
		}
		mu.Unlock()

		if shouldExpire {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Ugreen-Security-Key") != BuildUgreenSecurityKey(tok) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		aesKey := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
		gotTok := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Token"))
		if gotTok != tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		plainQ, err := UgreenAESGCMDecrypt(r.URL.Query().Get("encrypt_query"), aesKey)
		if err != nil {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		qVals, _ := url.ParseQuery(plainQ)

		switch r.URL.Path {
		case "/ugreen/v1/user/current/user":
			writeEncrypted(w, aesKey, map[string]any{"code": 200, "data": map[string]any{"uid": 1, "username": wantUser}})
		case "/ugreen/v1/video/media_lib/get_user_list":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"user_info_arr": []map[string]any{
						{"uid": 1, "username": wantUser, "role": "admin"},
						{"uid": 2, "username": "guest", "role": "user"},
					},
				},
			})
		case "/ugreen/v1/video/homepage/media_list":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"media_lib_info_list": []map[string]any{
						{"media_lib_set_id": 101, "media_name": "本地电影", "video_count": 1, "poster_paths": []string{"https://scraper.ugnas.com/p1.jpg"}},
						{"media_lib_set_id": 102, "media_name": "综合媒体", "video_count": 1},
						{"media_lib_set_id": 103, "media_name": "云盘STRM剧集", "video_count": 1},
					},
				},
			})
		case "/ugreen/v1/video/poster_wall/media_lib/get_folder":
			p := qVals.Get("path")
			switch p {
			case "":
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"folder_arr": []map[string]any{
							{"media_lib_set_id": 101, "path": "/volume1/video/movies"},
							{"media_lib_set_id": 102, "path": "/volume1/video/strm"},
							{"media_lib_set_id": 103, "path": "/volume1/video/strm/tv"},
						},
					},
				})
			case "/volume1/video/movies":
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{
								"ug_video_info_id": 9001,
								"media_lib_set_id": 101,
								"type":             1,
								"name":             "盗梦空间",
								"original_name":    "Inception",
								"year":             2010,
								"tmdb_id":          27205,
								"path":             "/volume1/video/movies/Inception (2010)/Inception.mkv",
								"poster_path":      "https://scraper.ugnas.com/inception.jpg",
							},
						},
					},
				})
			case "/volume1/video/strm/tv":
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{
								"ug_video_info_id": 9002,
								"media_lib_set_id": 103,
								"type":             2,
								"name":             "药屋少女的呢喃 第 1 季",
								"original_name":    "Kusuriya no Hitorigoto",
								"year":             2023,
								"tmdb_id":          220542,
								"path":             "/volume1/video/strm/tv/药屋少女的呢喃 (2023)",
							},
						},
					},
				})
			default:
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{"is_last_page": true, "video_arr": []any{}, "folder_arr": []any{}},
				})
			}
		case "/ugreen/v1/video/media_lib/scan":
			mu.Lock()
			scannedLibIDs = append(scannedLibIDs, qVals.Get("media_lib_set_id"))
			scannedTypes = append(scannedTypes, qVals.Get("media_lib_scan_type"))
			mu.Unlock()
			writeEncrypted(w, aesKey, map[string]any{"code": 200, "msg": "ok"})
		case "/ugreen/v1/video/search":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"movies_list": map[string]any{
						"video_arr": []map[string]any{
							{"video_info": map[string]any{
								"ug_video_info_id": 9001,
								"media_lib_set_id": 101,
								"type":             1,
								"name":             "盗梦空间",
								"original_name":    "Inception",
								"year":             2010,
								"tmdb_id":          27205,
							}},
						},
					},
					"tv_list": map[string]any{
						"video_arr": []map[string]any{
							{"video_info": map[string]any{
								"ug_video_info_id": 9002,
								"media_lib_set_id": 103,
								"type":             2,
								"name":             "药屋少女的呢喃 第 1 季",
								"year":             2023,
								"tmdb_id":          220542,
							}},
						},
					},
				},
			})
		case "/ugreen/v2/video/details/getTV":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"season_info": []map[string]any{
						{"category_id": "cat-s1", "season_num": 1},
						{"category_id": "cat-s2", "season_num": 2},
					},
					"tv_info": []map[string]any{
						{"category_id": "cat-s1", "episode": 1},
						{"category_id": "cat-s1", "episode": 2},
						{"category_id": "cat-s2", "episode": 1},
					},
				},
			})
		case "/ugreen/v1/video/recently_update/get":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"video_arr": []map[string]any{
						{"video_info": map[string]any{"ug_video_info_id": 9001, "type": 1, "name": "盗梦空间", "year": 2010, "tmdb_id": 27205}},
					},
				},
			})
		case "/ugreen/v1/video/recently_played/get":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"video_arr": []map[string]any{
						{
							"video_info":  map[string]any{"ug_video_info_id": 9002, "type": 2, "name": "药屋少女的呢喃", "year": 2023, "tmdb_id": 220542},
							"play_status": map[string]any{"progress": 0.65, "tv_name": "S01E02"},
						},
					},
				},
			})
		case "/ugreen/v1/video/recently_played/info":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 1303,
				"data": map[string]any{
					"video_info": map[string]any{
						"ug_video_info_id": 9001,
						"type":             1,
						"name":             "盗梦空间",
						"tmdb_id":          27205,
						"path":             "/volume1/video/movies/Inception (2010)/Inception.mkv",
						"poster_path":      "https://scraper.ugnas.com/inception.jpg",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. 构造期不发网络请求（懒登录，杜绝阻塞主程序启动）
	cli := NewUgreenClient(ServerConfig{
		Name:          "绿联主库",
		Type:          ServerTypeUgreen,
		Host:          srv.URL,
		PlayHost:      "https://ugreen.example.com:9443",
		Username:      wantUser,
		Password:      wantPass,
		ScanMode:      "new_and_modified",
		SyncLibraries: []string{"101", "103"},
		Enabled:       true,
	})
	mu.Lock()
	if loginCount != 0 {
		t.Fatalf("NewUgreenClient 构造期不应发起网络登录，实际 loginCount=%d", loginCount)
	}
	mu.Unlock()

	ctx := context.Background()
	if err := cli.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection 失败: %v", err)
	}
	if cli.ActiveMode() != UgreenModeInternal {
		t.Fatalf("期望 internal 模式，实际 %s", cli.ActiveMode())
	}

	// 2. 媒体库枚举与路径加载
	libs, err := cli.GetLibraries(ctx)
	if err != nil || len(libs) != 3 {
		t.Fatalf("GetLibraries 异常: len=%d err=%v", len(libs), err)
	}

	// 3. 最长前缀匹配精准局部刷新：/volume1/video/strm/tv/Show/S01E01.strm 应命中 103 而非父目录 102
	if err := cli.RefreshByPaths(ctx, []string{"/volume1/video/strm/tv/Show/S01E01.strm"}); err != nil {
		t.Fatalf("RefreshByPaths 失败: %v", err)
	}
	mu.Lock()
	if len(scannedLibIDs) != 1 || scannedLibIDs[0] != "103" || scannedTypes[0] != "1" {
		t.Fatalf("最长前缀精准刷新异常: ids=%v types=%v", scannedLibIDs, scannedTypes)
	}
	scannedLibIDs = nil
	mu.Unlock()

	// 未命中任何库路径应自动回退全库刷新
	if err := cli.RefreshByPaths(ctx, []string{"/unmapped/other/a.mkv"}); err != nil {
		t.Fatalf("RefreshByPaths 回退失败: %v", err)
	}
	mu.Lock()
	if len(scannedLibIDs) != 3 {
		t.Fatalf("未命中路径应回退刷新全部 3 个库，实际 %v", scannedLibIDs)
	}
	mu.Unlock()

	// 4. 实时查重：支持分季标题去后缀 + TMDB 防串台
	presTV, err := cli.FindMediaPresence(ctx, domain.MediaTypeTV, 220542, "", "药屋少女的呢喃", "2023")
	if err != nil || !presTV.QueriedAny || len(presTV.SeasonEpisodes[1]) != 2 || len(presTV.SeasonEpisodes[2]) != 1 {
		t.Fatalf("剧集实时查重异常: pres=%+v err=%v", presTV, err)
	}
	presConflict, err := cli.FindMediaPresence(ctx, domain.MediaTypeMovie, 999999, "", "盗梦空间", "2010")
	if err != nil || presConflict.MovieExists {
		t.Fatalf("TMDB 冲突电影不应误判已存在: pres=%+v err=%v", presConflict, err)
	}

	// 5. 全库同步（SyncLibraries 仅同步 101 与 103）
	items, err := cli.ListAllMediaItemsWithSeasons(ctx)
	if err != nil || len(items) != 2 {
		t.Fatalf("ListAllMediaItemsWithSeasons 异常: len=%d err=%v", len(items), err)
	}

	// 6. Token 过期 401 自动重登重试（ListUsers 首次故意返 401）
	users, err := cli.ListUsers(ctx)
	if err != nil || len(users) != 2 {
		t.Fatalf("401 自动重登后 ListUsers 失败: len=%d err=%v", len(users), err)
	}
	mu.Lock()
	if loginCount < 2 {
		t.Fatalf("期望 401 触发二次登录，实际 loginCount=%d", loginCount)
	}
	mu.Unlock()

	// 7. 最近入库 / 继续观看 / 单条目 / 图片中转 / 播放根地址
	latest, err := cli.GetLatestItems(ctx, 10)
	if err != nil || len(latest) != 1 || latest[0].ItemID != "9001" {
		t.Fatalf("GetLatestItems 异常: %+v err=%v", latest, err)
	}
	playing, err := cli.GetPlayingItems(ctx, 10)
	if err != nil || len(playing) != 1 || playing[0].Percent != 65 {
		t.Fatalf("GetPlayingItems 异常: %+v err=%v", playing, err)
	}
	meta, err := cli.GetItemMeta(ctx, "9001")
	if err != nil || meta == nil || meta.ItemID != "9001" {
		t.Fatalf("GetItemMeta 异常: %+v err=%v", meta, err)
	}
	imgBody, imgCT, imgCode, err := cli.FetchImage(ctx, "9001", "Primary", 360)
	if err != nil || imgCode != http.StatusOK || imgCT != "image/png" || !strings.Contains(string(imgBody), "UGREENIMG") {
		t.Fatalf("FetchImage getImaStream 中转异常: code=%d ct=%s err=%v", imgCode, imgCT, err)
	}
	if got := cli.BuildPlayURL("9001"); got != "https://ugreen.example.com:9443/" {
		t.Fatalf("BuildPlayURL 期望使用 PlayHost 根地址，实际 %q", got)
	}
}

func TestUgreenMediaService9443AndFallback(t *testing.T) {
	// 1. 自签名 HTTPS 绿联 9443 媒体库服务（Emby 兼容模式）
	var authHeaderSeen atomic.Value
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			authHeaderSeen.Store(r.Header.Get("X-Emby-Authorization"))
			var req struct {
				Username string `json:"Username"`
				Pw       string `json:"Pw"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Username != "uguser" || req.Pw != "ugpass" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "ug-emby-tok-9443",
				"ServerId":    "ug-srv-01",
				"User":        map[string]any{"Id": "u-9443", "Name": "uguser"},
			})
		case "/emby/Users/u-9443":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "u-9443", "Name": "uguser"})
		case "/emby/Users/u-9443/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-mv", "Name": "电影库", "CollectionType": "movies", "Path": "/volume1/movies"},
					{"Id": "lib-tv", "Name": "剧集STRM", "CollectionType": "tvshows", "Locations": []string{"/volume1/strm/tv"}},
				},
			})
		case "/emby/Users/u-9443/Items/ep-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":                "ep-1",
				"Name":              "第 1 集",
				"Type":              "Episode",
				"Path":              "/volume1/strm/tv/Show/Season 1/Show S01E01.strm",
				"SeriesId":          "ser-1",
				"SeasonId":          "sea-1",
				"ParentIndexNumber": 1,
				"IndexNumber":       1,
				"ProviderIds":       map[string]string{"Tmdb": "88888"},
			})
		case "/emby/Shows/ser-1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "ep-1", "Name": "第 1 集", "Type": "Episode", "SeriesId": "ser-1", "ParentIndexNumber": 1, "IndexNumber": 1, "Path": "/volume1/strm/tv/Show/S01E01.strm"},
					{"Id": "ep-2", "Name": "第 2 集", "Type": "Episode", "SeriesId": "ser-1", "ParentIndexNumber": 1, "IndexNumber": 2, "Path": "/volume1/strm/tv/Show/S01E02.strm"},
					{"Id": "ep-3", "Name": "第 3 集", "Type": "Episode", "SeriesId": "ser-1", "ParentIndexNumber": 1, "IndexNumber": 3, "Path": "/volume1/strm/tv/Show/S01E03.strm"},
				},
			})
		case "/emby/Users/u-9443/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":             "ser-1",
						"ParentId":       "lib-tv",
						"Type":           "Series",
						"Name":           "测试番剧 第 1 季",
						"ProductionYear": 2025,
						"Path":           "/volume1/strm/tv/Show",
						"ProviderIds":    map[string]string{"Tmdb": "88888"},
					},
				},
			})
		case "/emby/Items/ep-1/Images/Primary":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("JPEG-UGREEN-9443"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tlsSrv.Close()

	verifyFalse := false
	cli := NewUgreenClient(ServerConfig{
		Name:           "绿联9443",
		Type:           ServerTypeUgreen,
		Host:           tlsSrv.URL,
		Username:       "uguser",
		Password:       "ugpass",
		Mode:           UgreenModeMediaService,
		VerifySSL:      &verifyFalse,
		Enabled:        true,
		RequestTimeout: 5 * time.Second,
	})
	ctx := context.Background()
	if err := cli.TestConnection(ctx); err != nil {
		t.Fatalf("9443 自签 HTTPS TestConnection 失败: %v", err)
	}
	if h, _ := authHeaderSeen.Load().(string); !strings.Contains(h, "moviepilot-ugreen-") {
		t.Fatalf("X-Emby-Authorization 未携带独立 DeviceId: %q", h)
	}
	libs, err := cli.GetLibraries(ctx)
	if err != nil || len(libs) != 2 {
		t.Fatalf("9443 GetLibraries 异常: len=%d err=%v", len(libs), err)
	}
	meta, err := cli.GetItemMeta(ctx, "ep-1")
	if err != nil || meta.SeriesID != "ser-1" || !strings.HasSuffix(meta.Path, ".strm") {
		t.Fatalf("9443 GetItemMeta 异常: %+v err=%v", meta, err)
	}
	nextEps, err := cli.GetNextEpisodes(ctx, "ep-1", 2)
	if err != nil || len(nextEps) != 2 || nextEps[0].ItemID != "ep-2" || nextEps[1].ItemID != "ep-3" {
		t.Fatalf("9443 GetNextEpisodes（Neo-Warp 预热依赖）异常: %+v err=%v", nextEps, err)
	}
	pres, err := cli.FindMediaPresence(ctx, domain.MediaTypeTV, 88888, "", "测试番剧", "2025")
	if err != nil || len(pres.SeasonEpisodes[1]) != 3 {
		t.Fatalf("9443 FindMediaPresence 异常: %+v err=%v", pres, err)
	}
	imgBytes, ct, code, err := cli.FetchImage(ctx, "ep-1", "Primary", 360)
	if err != nil || code != http.StatusOK || ct != "image/jpeg" || string(imgBytes) != "JPEG-UGREEN-9443" {
		t.Fatalf("9443 FetchImage 异常: code=%d ct=%s err=%v", code, ct, err)
	}

	// 2. auto 模式回退验证：9443 端口 Emby 兼容认证返回 404 时自动回退内部加密登录
	priv, pubPEM := generateTestRSAKeyPair(t)
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			w.WriteHeader(http.StatusNotFound)
		case "/ugreen/v1/verify/check":
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{}})
		case "/ugreen/v1/verify/login":
			var body struct {
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = rsaDecryptLongForTest(t, priv, body.Password)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"token": "fallback-tok"}})
		case "/ugreen/v1/user/current/user":
			aesKey := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
			enc, _ := UgreenAESGCMEncrypt(`{"code":200,"data":{"uid":1}}`, aesKey)
			_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallbackSrv.Close()

	fbCli := NewUgreenClient(ServerConfig{
		Name:     "绿联回退测试",
		Type:     ServerTypeUgreen,
		Host:     fallbackSrv.URL,
		Username: "u",
		Password: "p",
		Mode:     UgreenModeAuto,
		Enabled:  true,
	})
	// 强制模拟 auto 识别到 9443 初始走 media_service，再触发 404 自动回退 internal
	fbCli.activeMode = UgreenModeMediaService
	fbCli.explicitMode = false
	if err := fbCli.TestConnection(ctx); err != nil {
		t.Fatalf("auto 模式 404 回退 internal 失败: %v", err)
	}
	if fbCli.ActiveMode() != UgreenModeInternal {
		t.Fatalf("期望回退后为 internal 模式，实际 %s", fbCli.ActiveMode())
	}

	// 验证 Manager.Register 支持 ServerTypeUgreen
	mgr := NewManager(20*time.Millisecond, nil)
	defer mgr.Close(ctx)
	if _, err := mgr.Register(ServerConfig{
		Name:     "绿联管理器测试",
		Type:     ServerTypeUgreen,
		Host:     fallbackSrv.URL,
		Username: "u",
		Password: "p",
		Enabled:  true,
	}); err != nil {
		t.Fatalf("Manager.Register(ugreen) 失败: %v", err)
	}
	if got, err := mgr.GetClient("绿联管理器测试"); err != nil || got.Config().Type != ServerTypeUgreen {
		t.Fatalf("Manager.GetClient(ugreen) 失败: %v", err)
	}
}
