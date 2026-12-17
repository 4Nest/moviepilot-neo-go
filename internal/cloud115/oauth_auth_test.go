package cloud115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthOfficialFlowPendingCompletedExpired(t *testing.T) {
	var pollStep atomic.Int32
	var persisted atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/u115/auth_url":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"auth_url": "https://passportapi.115.com/open/authorize?client_id=100197847&state=state_abc",
					"state":    "state_abc",
				},
			})
		case "/u115/token":
			state := r.URL.Query().Get("state")
			if state == "state_expired" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"status":  "expired",
					"message": "授权已超时",
				})
				return
			}
			step := pollStep.Add(1)
			if step == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"status":  "pending",
					"message": "等待用户授权",
				})
				return
			}
			// 刻意使用字符串形式的 expires_in，验证弹性解析
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"status":  "completed",
				"data": map[string]any{
					"access_token":  "oauth_acc_123",
					"refresh_token": "oauth_ref_456",
					"expires_in":    "7200",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OAuthServerURL: srv.URL,
		OnOpenAPITokenUpdate: func(cred OpenAPICredential) {
			persisted.Store(cred)
		},
	})
	defer cli.Close()

	sess, err := cli.GenerateOAuthURL(context.Background())
	if err != nil {
		t.Fatalf("GenerateOAuthURL failed: %v", err)
	}
	if sess.State != "state_abc" || sess.AuthURL == "" {
		t.Fatalf("unexpected oauth session: %+v", sess)
	}

	// 第 1 次轮询：pending
	res1, err := cli.PollOAuthStatus(context.Background(), sess.State)
	if err != nil || res1.Status != 0 || res1.Authenticated {
		t.Fatalf("expected pending status=0, got res=%+v err=%v", res1, err)
	}

	// 第 2 次轮询：completed -> 自动触发持久化并激活 OpenAPI 通道
	res2, err := cli.PollOAuthStatus(context.Background(), sess.State)
	if err != nil || res2.Status != 2 || !res2.Authenticated {
		t.Fatalf("expected completed status=2, got res=%+v err=%v", res2, err)
	}
	if !cli.HasOpenAPIChannel() {
		t.Fatalf("expected client OpenAPI channel to be active")
	}
	gotCred, ok := persisted.Load().(OpenAPICredential)
	if !ok || gotCred.AccessToken != "oauth_acc_123" || gotCred.RefreshToken != "oauth_ref_456" || gotCred.ExpiresIn != 7200 {
		t.Fatalf("unexpected persisted cred: %+v", gotCred)
	}

	// 过期场景
	resExp, err := cli.PollOAuthStatus(context.Background(), "state_expired")
	if err != nil || resExp.Status != -1 {
		t.Fatalf("expected expired status=-1, got res=%+v err=%v", resExp, err)
	}
}

func TestPKCEAndCookiePollResilientToEmptyArrayDataAndStringNumbers(t *testing.T) {
	var pkceStep atomic.Int32
	var cookieStep atomic.Int32
	var gotClientID atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/authDeviceCode":
			_ = r.ParseForm()
			gotClientID.Store(r.FormValue("client_id"))
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"uid":"pkce_u1","time":"1700000100","sign":"sig1","qrcode":"https://115.com/scan/dg-pkce_u1"}}`))
		case "/api/1.0/web/1.0/token":
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"uid":"ck_u1","time":"1700000200","sign":"sig2","qrcode":""}}`))
		case "/get/status/":
			uid := r.URL.Query().Get("uid")
			if uid == "pkce_u1" {
				switch pkceStep.Add(1) {
				case 1:
					// 模拟 PHP 返回 data: []
					_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":[]}`))
				case 2:
					// 模拟已扫码待确认 status=1
					_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"status":"1","msg":"已扫码"}}`))
				default:
					_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"status":2,"msg":"已确认"}}`))
				}
				return
			}
			if uid == "ck_u1" {
				if cookieStep.Add(1) == 1 {
					// 模拟 30s 长轮询无事件返回空对象 {}
					_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{}}`))
					return
				}
				_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"status":2,"msg":"确认成功"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/open/deviceCodeToToken":
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"access_token":"pkce_acc","refresh_token":"pkce_ref","expires_in":"7200"}}`))
		case "/app/1.0/web/1.0/login/qrcode":
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"cookie":{"UID":123456,"CID":"cid_ok","SEID":"seid_ok"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		PassportBaseURL: srv.URL,
		QRCodeBaseURL:   srv.URL,
		RequestTimeout:  5 * time.Second,
	})
	defer cli.Close()

	// PKCE 自定义 AppID + data: [] / status: "1" / status: 2
	pkceSess, err := cli.GeneratePKCEQRCodeWithAppID(context.Background(), "99887766")
	if err != nil || pkceSess.UID != "pkce_u1" || pkceSess.AppID != "99887766" {
		t.Fatalf("GeneratePKCEQRCodeWithAppID failed: sess=%+v err=%v", pkceSess, err)
	}
	if cid, _ := gotClientID.Load().(string); cid != "99887766" {
		t.Fatalf("client_id=%q, want 99887766", cid)
	}
	p1, err := cli.PollPKCEStatusWithUID(context.Background(), "pkce_u1")
	if err != nil || p1.Status != 0 {
		t.Fatalf("data:[] should return status=0 without error, got p1=%+v err=%v", p1, err)
	}
	p2, err := cli.PollPKCEStatusWithUID(context.Background(), "pkce_u1")
	if err != nil || p2.Status != 1 {
		t.Fatalf("expected status=1 scanned, got p2=%+v err=%v", p2, err)
	}
	p3, err := cli.PollPKCEStatusWithUID(context.Background(), "pkce_u1")
	if err != nil || p3.Status != 2 || !p3.Authenticated {
		t.Fatalf("expected status=2 authenticated, got p3=%+v err=%v", p3, err)
	}

	// Cookie data: {} 与数字 UID 混排 map[string]any 容错
	ckSess, err := cli.GenerateCookieQRCode(context.Background(), AppWeb)
	if err != nil || ckSess.UID != "ck_u1" {
		t.Fatalf("GenerateCookieQRCode failed: %+v %v", ckSess, err)
	}
	c1, err := cli.PollCookieQRCode(context.Background(), "ck_u1")
	if err != nil || c1.Status != 0 {
		t.Fatalf("data:{} should return status=0, got c1=%+v err=%v", c1, err)
	}
	c2, err := cli.PollCookieQRCode(context.Background(), "ck_u1")
	if err != nil || c2.Status != 2 || !c2.Authenticated || !cli.HasCookieChannel() {
		t.Fatalf("expected cookie authenticated, got c2=%+v err=%v", c2, err)
	}
}

func TestAccountInfoAndListDirLimited(t *testing.T) {
	var userInfoCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/user/info":
			n := userInfoCalls.Add(1)
			name := "Alice115"
			if n > 1 {
				name = "Bob115"
			}
			_, _ = w.Write([]byte(`{
				"state": true,
				"code": 0,
				"data": {
					"user_id": 8888115,
					"user_name": "` + name + `",
					"user_face_m": "https://img.115.test/avatar.jpg",
					"vip_info": {"level_name": "年费VIP", "expire": 2017414400},
					"rt_space_info": {
						"all_total": {"size": 223698002903040, "size_format": "203.45TB"},
						"all_remain": {"size": 144512171112276, "size_format": "131.43TB"},
						"all_use": {"size": 79185831790764, "size_format": "72.02TB"}
					}
				}
			}`))
		case "/open/ufile/files":
			_, _ = w.Write([]byte(`{
				"state": true,
				"code": 0,
				"data": [
					{"fid": "3049440173814466540", "fn": "media", "fc": "0", "fs": 0, "pc": "pc_media", "upt": 1700000100},
					{"fid": "3579535024325658264", "fn": "BT", "fc": "0", "fs": 0, "pc": "pc_bt", "upt": 1700000200},
					{"fid": "999999999", "fn": "demo.mkv", "fc": "1", "fs": 1048576, "ico": "mkv", "pc": "pc_mkv", "upt": 1700000300}
				]
			}`))
		case "/open/folder/get_info":
			// 模拟不存在路径返回业务码 430004 且 PHP 空数组 data: []
			_, _ = w.Write([]byte(`{"state": false, "code": 430004, "message": "not found", "data": []}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI: OpenAPICredential{
			AccessToken: "tok_1",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		APIQPS: 50,
	})
	defer cli.Close()

	info, err := cli.AccountInfo(context.Background())
	if err != nil {
		t.Fatalf("AccountInfo failed: %v", err)
	}
	if info.UserID != "8888115" || info.UserName != "Alice115" || info.VIPLevel != "年费VIP" || info.Total != 223698002903040 || info.Used != 79185831790764 {
		t.Fatalf("unexpected account info: %+v", info)
	}

	// 再次调用应命中 300s 缓存，不发新请求
	if _, err := cli.AccountInfo(context.Background()); err != nil {
		t.Fatalf("cached AccountInfo failed: %v", err)
	}
	if userInfoCalls.Load() != 1 {
		t.Fatalf("expected 1 cached user/info call, got %d", userInfoCalls.Load())
	}

	// 更新令牌后立即清空缓存，下次拉到新账号信息
	cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "tok_2", ExpiresIn: 7200, RefreshTime: time.Now().Unix()})
	info2, err := cli.AccountInfo(context.Background())
	if err != nil || info2.UserName != "Bob115" {
		t.Fatalf("expected refreshed account info Bob115, got %+v err=%v", info2, err)
	}

	// ListDirLimited 正常返回目录与文件
	items, err := cli.ListDirLimited(context.Background(), 0, "0", "/", 100)
	if err != nil || len(items) != 3 || !items[0].IsDir || items[0].Name != "media" || items[2].Extension != "mkv" {
		t.Fatalf("unexpected ListDirLimited items: %+v err=%v", items, err)
	}

	// GetItemStrict 容错 data: [] 不报错，返回 nil
	missing, err := cli.GetItemStrict(context.Background(), "/nonexistent")
	if err != nil || missing != nil {
		t.Fatalf("expected nil, nil for data:[], got item=%+v err=%v", missing, err)
	}
}

func TestUploadInitHandlesEmptyArrayCallback(t *testing.T) {
	tmpFile := t.TempDir() + "/rapid_sample.mkv"
	if err := os.WriteFile(tmpFile, []byte("hello-115-rapid-upload-sample"), 0o644); err != nil {
		t.Fatal(err)
	}

	var initStep atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/upload/init":
			if initStep.Add(1) == 1 {
				// 真实 115 700 二次认证响应：callback 为 PHP 空数组 []
				_, _ = w.Write([]byte(`{
					"state": true,
					"code": 0,
					"data": {
						"status": 0,
						"code": 700,
						"pick_code": "pc_700",
						"sign_key": "sk_1",
						"sign_check": "0-5",
						"callback": []
					}
				}`))
				return
			}
			// 真实 115 秒传成功响应：callback 同样为 PHP 空数组 []
			_, _ = w.Write([]byte(`{
				"state": true,
				"code": 0,
				"data": {
					"status": 2,
					"code": 0,
					"file_id": "7788990011",
					"pick_code": "pc_done",
					"callback": []
				}
			}`))
		case "/open/folder/get_info":
			_, _ = w.Write([]byte(`{
				"state": true,
				"code": 0,
				"data": {
					"file_id": "7788990011",
					"file_name": "rapid_sample.mkv",
					"file_category": "1",
					"pick_code": "pc_done",
					"size_byte": 29
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:        "u115",
		OpenAPIBaseURL:     srv.URL,
		OpenAPI:            OpenAPICredential{AccessToken: "tok_ok", ExpiresIn: 7200, RefreshTime: time.Now().Unix()},
		APIQPS:             50,
		RapidConfirmDelays: []time.Duration{5 * time.Millisecond},
	})
	defer cli.Close()

	item, err := cli.Upload(context.Background(), FileItem{FileID: "3049440173814466540", Path: "/media/Test"}, tmpFile, "rapid_sample.mkv", nil)
	if err != nil {
		t.Fatalf("Upload with callback:[] should succeed, got err: %v", err)
	}
	if item.FileID != "7788990011" || item.PickCode != "pc_done" {
		t.Fatalf("unexpected uploaded item: %+v", item)
	}
}

func TestCookieQRCodeTVUsesWebTokenEndpointAndTVLoginExchange(t *testing.T) {
	var webTokenCalls atomic.Int32
	var tvLoginCalls atomic.Int32
	var gotLoginApp atomic.Value
	var persistedApp atomic.Value
	var persistedCookie atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/1.0/web/1.0/token":
			webTokenCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"uid":"tv_session_uid","time":1790000100,"sign":"tv_sign","qrcode":"https://115.com/scan/dg-tv_session_uid"}}`))
		case "/api/1.0/tv/1.0/token":
			t.Errorf("TV 端扫码不得请求 /api/1.0/tv/1.0/token（115 服务端会判二维码已过期）")
			w.WriteHeader(http.StatusBadRequest)
		case "/get/status/":
			if r.URL.Query().Get("uid") != "tv_session_uid" {
				t.Errorf("unexpected poll uid: %s", r.URL.Query().Get("uid"))
			}
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"status":2,"msg":"确认登录"}}`))
		case "/app/1.0/tv/1.0/login/qrcode":
			tvLoginCalls.Add(1)
			_ = r.ParseForm()
			gotLoginApp.Store(r.FormValue("app"))
			if r.FormValue("account") != "tv_session_uid" {
				t.Errorf("unexpected account: %s", r.FormValue("account"))
			}
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":"","data":{"cookie":{"UID":"654321_I1_1790000200","CID":"cid_tv","SEID":"seid_tv","KID":"kid_tv"}}}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:     "u115",
		QRCodeBaseURL:   srv.URL,
		PassportBaseURL: srv.URL,
		OnCookieUpdate: func(app CookieChannelApp, cookie string) {
			persistedApp.Store(app)
			persistedCookie.Store(cookie)
		},
	})
	defer cli.Close()

	sess, err := cli.GenerateCookieQRCode(context.Background(), AppTV)
	if err != nil {
		t.Fatalf("GenerateCookieQRCode(AppTV) failed: %v", err)
	}
	if sess.App != AppTV || sess.UID != "tv_session_uid" || sess.QRCode != "https://115.com/scan/dg-tv_session_uid" {
		t.Fatalf("unexpected TV QR session: %+v", sess)
	}
	if webTokenCalls.Load() != 1 {
		t.Fatalf("expected 1 call to /api/1.0/web/1.0/token, got %d", webTokenCalls.Load())
	}

	poll, err := cli.PollCookieQRCode(context.Background(), sess.UID)
	if err != nil || poll.Status != 2 || !poll.Authenticated || poll.App != string(AppTV) {
		t.Fatalf("PollCookieQRCode(AppTV) failed: poll=%+v err=%v", poll, err)
	}
	if tvLoginCalls.Load() != 1 {
		t.Fatalf("expected 1 call to /app/1.0/tv/1.0/login/qrcode, got %d", tvLoginCalls.Load())
	}
	if appVal, _ := gotLoginApp.Load().(string); appVal != "tv" {
		t.Fatalf("login form app=%q, want tv", appVal)
	}
	if pApp, _ := persistedApp.Load().(CookieChannelApp); pApp != AppTV {
		t.Fatalf("persistedApp=%q, want tv", pApp)
	}
	if pCk, _ := persistedCookie.Load().(string); pCk != "UID=654321_I1_1790000200; CID=cid_tv; SEID=seid_tv; KID=kid_tv" {
		t.Fatalf("persistedCookie=%q", pCk)
	}
}

func TestParseAndNormalizeCookieAndInferApp(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantNorm  string
		wantApp   CookieChannelApp
		wantError string
	}{
		{
			name:     "browser_full_cookie_with_prefix_and_extra_fields",
			raw:      `  "Cookie: acw_tc=xyz; uid=10086_A1_1700000000; CID=cid001; foo=bar; seid=seid001; KID=kid001"  `,
			wantNorm: "UID=10086_A1_1700000000; CID=cid001; SEID=seid001; KID=kid001",
			wantApp:  AppWeb,
		},
		{
			name:     "tv_cookie_multiline_without_kid",
			raw:      "UID=10086_I1_1700000001\nCID=cid_tv\r\nSEID=seid_tv",
			wantNorm: "UID=10086_I1_1700000001; CID=cid_tv; SEID=seid_tv",
			wantApp:  AppTV,
		},
		{
			name:     "android_f2_single_quoted",
			raw:      `'UID=10086_F2_1700000002; CID=cid_and; SEID=seid_and'`,
			wantNorm: "UID=10086_F2_1700000002; CID=cid_and; SEID=seid_and",
			wantApp:  AppAndroid,
		},
		{
			name:     "alipaymini_r2",
			raw:      "UID=10086_R2_1700000003; CID=cid_ali; SEID=seid_ali",
			wantNorm: "UID=10086_R2_1700000003; CID=cid_ali; SEID=seid_ali",
			wantApp:  AppAlipayMini,
		},
		{
			name:     "unknown_ssoent_returns_empty_inferred_app",
			raw:      "UID=10086_Z9_1700000004; CID=cid_x; SEID=seid_x",
			wantNorm: "UID=10086_Z9_1700000004; CID=cid_x; SEID=seid_x",
			wantApp:  "",
		},
		{
			name:      "missing_seid_and_cid",
			raw:       "UID=10086_A1_1700000000",
			wantError: "缺少必需字段：CID、SEID",
		},
		{
			name:      "masked_cookie_rejected",
			raw:       "UID=10086_A1_1700000000; CID=******; SEID=seid_x",
			wantError: "脱敏占位符",
		},
		{
			name:      "empty_cookie",
			raw:       "   ",
			wantError: "请输入 115 Cookie",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			norm, app, err := ParseAndNormalizeCookie(tc.raw)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected error containing %q, got err=%v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if norm != tc.wantNorm {
				t.Fatalf("normalized=%q, want %q", norm, tc.wantNorm)
			}
			if app != tc.wantApp {
				t.Fatalf("inferredApp=%q, want %q", app, tc.wantApp)
			}
		})
	}
}

func TestSetManualCookieVerifyAndFallbackAndPersist(t *testing.T) {
	var userInfoMode atomic.Value
	userInfoMode.Store("ok")
	var verifyCalls atomic.Int32
	var ssoCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/info":
			verifyCalls.Add(1)
			mode, _ := userInfoMode.Load().(string)
			switch mode {
			case "ok":
				_, _ = w.Write([]byte(`{"state":true,"data":{"user_id":8888115,"user_name":"NeoUser","vip_name":"VIP"}}`))
			case "errno99":
				_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"当前客户端不支持此接口"}`))
			default:
				_, _ = w.Write([]byte(`{"state":false,"errno":990001,"error":"登录超时，请重新登录。"}`))
			}
		case "/app/1.0/tv/1.0/check/sso":
			ssoCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":1,"code":0,"message":""}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var persistCount atomic.Int32
	var lastPersistedApp atomic.Value
	var lastPersistedCookie atomic.Value

	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   srv.URL,
		PassportBaseURL: srv.URL,
		Cookies: []CookieCredential{
			{ID: "ck-web", App: AppWeb, Cookie: "UID=old_A1_1; CID=old_cid; SEID=old_seid", Disabled: true},
		},
		OnCookieUpdate: func(app CookieChannelApp, cookie string) {
			persistCount.Add(1)
			lastPersistedApp.Store(app)
			lastPersistedCookie.Store(cookie)
		},
	})
	defer cli.Close()
	cli.QoS().CoolChannel("cookie:ck-web", 10*time.Minute)

	// 1. 验活失败：拒绝保存，不污染已有 Cookie 池，不触发持久化回调
	userInfoMode.Store("expired")
	_, _, err := cli.SetManualCookie(context.Background(), AppWeb, "UID=new_A1_2; CID=bad_cid; SEID=bad_seid", true)
	if err == nil || !strings.Contains(err.Error(), "登录超时") {
		t.Fatalf("expected verify failure, got err=%v", err)
	}
	if persistCount.Load() != 0 {
		t.Fatalf("failed verify must not persist, got %d calls", persistCount.Load())
	}
	if cli.HasCookieChannel() {
		t.Fatalf("old disabled cookie must remain unchanged after failed verify")
	}

	// 2. 验活成功：更新 web 槽位、重置 Disabled 与冷却、触发持久化回调
	userInfoMode.Store("ok")
	savedApp, acc, err := cli.SetManualCookie(context.Background(), "auto", "Cookie: UID=8888115_A1_1700; CID=cid_ok; SEID=seid_ok; KID=kid_ok", true)
	if err != nil {
		t.Fatalf("SetManualCookie verify=true failed: %v", err)
	}
	if savedApp != AppWeb || acc == nil || acc.UserName != "NeoUser" || acc.UserID != "8888115" {
		t.Fatalf("unexpected result: app=%s acc=%+v", savedApp, acc)
	}
	if !cli.HasHealthyCookieChannel() {
		t.Fatalf("expected web cookie slot to be enabled and cooldown cleared")
	}
	if persistCount.Load() != 1 || lastPersistedApp.Load() != AppWeb ||
		lastPersistedCookie.Load() != "UID=8888115_A1_1700; CID=cid_ok; SEID=seid_ok; KID=kid_ok" {
		t.Fatalf("unexpected persist callback: count=%d app=%v ck=%v", persistCount.Load(), lastPersistedApp.Load(), lastPersistedCookie.Load())
	}

	// 3. TV 端 Cookie 在 webapi 返回 errno=99 时自动回退 /app/1.0/tv/1.0/check/sso 验活成功
	userInfoMode.Store("errno99")
	savedApp2, acc2, err := cli.SetManualCookie(context.Background(), "auto", "UID=8888115_I1_1701; CID=cid_tv; SEID=seid_tv", true)
	if err != nil {
		t.Fatalf("TV fallback verify failed: %v", err)
	}
	if savedApp2 != AppTV || ssoCalls.Load() != 1 || acc2 == nil || acc2.UserID != "8888115" {
		t.Fatalf("unexpected TV fallback result: app=%s ssoCalls=%d acc=%+v", savedApp2, ssoCalls.Load(), acc2)
	}

	// 4. verify=false 跳过在线验活直接保存，零远端调用
	beforeCalls := verifyCalls.Load()
	savedApp3, acc3, err := cli.SetManualCookie(context.Background(), "auto", "UID=8888115_F1_1702; CID=cid_and; SEID=seid_and", false)
	if err != nil {
		t.Fatalf("SetManualCookie verify=false failed: %v", err)
	}
	if savedApp3 != AppAndroid || acc3 != nil {
		t.Fatalf("unexpected verify=false result: app=%s acc=%+v", savedApp3, acc3)
	}
	if verifyCalls.Load() != beforeCalls {
		t.Fatalf("verify=false should not make remote verify calls")
	}
}
