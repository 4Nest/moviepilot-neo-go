package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBundleRegistryMatchCatalogSite(t *testing.T) {
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}

	cases := []struct {
		input      string
		wantOK     bool
		wantDomain string
		wantPublic bool
	}{
		{input: "audiences.me", wantOK: true, wantDomain: "audiences.me", wantPublic: false},
		{input: "https://www.audiences.me/index.php", wantOK: true, wantDomain: "audiences.me", wantPublic: false},
		// 精确三级目录键优先，不能误匹配到父域公开站 dmhy.org
		{input: "u2.dmhy.org", wantOK: true, wantDomain: "u2.dmhy.org", wantPublic: false},
		// 父域回退：share.dmhy.org -> dmhy.org
		{input: "share.dmhy.org", wantOK: true, wantDomain: "dmhy.org", wantPublic: true},
		// URL 主机名精确映射：pt.0ff.cc -> 0ff.cc, club.hares.top -> hares.top
		{input: "pt.0ff.cc", wantOK: true, wantDomain: "0ff.cc", wantPublic: false},
		{input: "club.hares.top", wantOK: true, wantDomain: "hares.top", wantPublic: false},
		// 多别名共用 URL 主机名：xp.m-team.io -> m-team.io
		{input: "xp.m-team.io", wantOK: true, wantDomain: "m-team.io", wantPublic: false},
		// 任意子域回退到已知二级目录键
		{input: "img.btschool.club", wantOK: true, wantDomain: "btschool.club", wantPublic: false},
		// 非目录网站与公共后缀严禁误匹配
		{input: "github.com", wantOK: false},
		{input: "random.edu.cn", wantOK: false},
		{input: "foo.us.kg", wantOK: false},
	}

	for _, tc := range cases {
		def, ok := reg.MatchCatalogSite(tc.input)
		if ok != tc.wantOK {
			t.Fatalf("MatchCatalogSite(%q) ok=%v want=%v (def=%+v)", tc.input, ok, tc.wantOK, def)
		}
		if !tc.wantOK {
			continue
		}
		if def.Domain != tc.wantDomain || def.Public != tc.wantPublic {
			t.Fatalf("MatchCatalogSite(%q) got=(domain=%q, public=%v) want=(domain=%q, public=%v)",
				tc.input, def.Domain, def.Public, tc.wantDomain, tc.wantPublic)
		}
	}
}

func TestCookieCloudDownloadInheritsParentCFClearance(t *testing.T) {
	uuid := "sub-cf-uuid"
	pass := "sub-cf-pass"
	plainJSON := `{
		"user_agent": "Mozilla/5.0 SubTest/1.0",
		"cookie_data": {
			"0ff.cc": [
				{"domain": ".0ff.cc", "name": "cf_clearance", "value": "cf_from_parent"}
			],
			"pt.0ff.cc": [
				{"domain": "pt.0ff.cc", "name": "c_secure_uid", "value": "10086"}
			]
		}
	}`
	enc, err := EncryptCryptoJSAESCBC([]byte(plainJSON), deriveCookieCloudKey(uuid, pass), []byte("12345678"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": enc})
	}))
	defer srv.Close()

	cc := NewCookieCloudClient(CookieCloudConfig{
		ServerURL: srv.URL,
		UUID:      uuid,
		Password:  pass,
	}, srv.Client())
	downloaded, err := cc.Download(context.Background())
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if _, exists := downloaded["0ff.cc"]; exists {
		t.Fatal("仅含 cf_clearance 的父域不应作为独立站点输出")
	}
	sub, ok := downloaded["pt.0ff.cc"]
	if !ok {
		t.Fatalf("期望包含 pt.0ff.cc，实际 keys=%+v", downloaded)
	}
	if sub.CFClearance != "cf_from_parent" || !strings.Contains(sub.Cookie, "cf_clearance=cf_from_parent") || !strings.Contains(sub.Cookie, "c_secure_uid=10086") {
		t.Fatalf("子域 pt.0ff.cc 应自动继承父域 .0ff.cc 的 cf_clearance，实际=%+v", sub)
	}

	// 验证 LookupCookieCloudForSite 对二级根域站点也能准确命中子域并隔离不同子站
	matched, ok := LookupCookieCloudForSite(downloaded, "0ff.cc", "https://pt.0ff.cc/", &SiteDefinition{Domain: "0ff.cc", URL: "https://pt.0ff.cc/"}, nil)
	if !ok || !strings.Contains(matched.Cookie, "c_secure_uid=10086") || matched.CFClearance != "cf_from_parent" {
		t.Fatalf("LookupCookieCloudForSite 未正确匹配 0ff.cc -> pt.0ff.cc: ok=%v data=%+v", ok, matched)
	}

	// 隔离测试：u2.dmhy.org 不应被当作 dmhy.org 匹配
	dl2 := map[string]CookieCloudDomainData{
		"u2.dmhy.org": {Domain: "u2.dmhy.org", Cookie: "nexusphp_u2=secret"},
	}
	if _, leaked := LookupCookieCloudForSite(dl2, "dmhy.org", "https://dmhy.org/", nil, func(ccDom string) bool {
		return ccDom == "u2.dmhy.org"
	}); leaked {
		t.Fatal("不同目录子站 u2.dmhy.org 不应串用到父域 dmhy.org")
	}
}

func TestIsSiteLoggedInHTMLAndUnderChallenge(t *testing.T) {
	if !IsSiteLoggedInHTML(`<html><body><a href="logout.php">退出</a></body></html>`) {
		t.Fatal("含 logout.php 链接的页面应判定已登录")
	}
	if !IsSiteLoggedInHTML(`<html><body><div data-uploader-stats="ok">hi</div></body></html>`) {
		t.Fatal("含新版 data-uploader-stats 的页面应判定已登录")
	}
	if !IsSiteLoggedInHTML(`<html><body><form action="/logout" method="post"></form></body></html>`) {
		t.Fatal("含 logout 表单的页面应判定已登录")
	}
	if IsSiteLoggedInHTML(`<html><body><form action="takelogin.php"><input type="password" name="password"/></form><a href="usercp.php">x</a></body></html>`) {
		t.Fatal("含 password 输入框的登录页绝不能误判已登录")
	}
	if IsSiteLoggedInHTML(`<html><body><div id="root"></div></body></html>`) {
		t.Fatal("空 SPA 外壳不应误判已登录")
	}

	hdr := http.Header{"CF-Ray": []string{"123456"}}
	if !IsUnderChallengeHTML(http.StatusForbidden, hdr, `<html><head><title>Just a moment...</title></head><body>cloudflare</body></html>`) {
		t.Fatal("Cloudflare 质询页应被识别")
	}
	if !IsUnderChallengeHTML(http.StatusOK, nil, `<html><head><title>请稍候…</title></head><body><div id="cf-challenge-running"></div></body></html>`) {
		t.Fatal("中文 Cloudflare 质询页应被识别")
	}
	if IsUnderChallengeHTML(http.StatusOK, nil, `<html><body><a href="logout.php">ok</a></body></html>`) {
		t.Fatal("正常已登录页面不应误判为人机验证")
	}
	// 换行 title、ASCII 省略号与单引号选择器均应准确识别
	if !IsUnderChallengeHTML(http.StatusOK, nil, "<html><head><title>\n  Just a moment...  \n</title></head><body></body></html>") {
		t.Fatal("带换行的 Just a moment... 标题应被识别为质询页")
	}
	if !IsUnderChallengeHTML(http.StatusOK, nil, `<html><head><title>请稍候...</title></head><body></body></html>`) {
		t.Fatal("ASCII 省略号 请稍候... 标题应被识别为质询页")
	}
	if !IsUnderChallengeHTML(http.StatusOK, nil, `<html><body><div id='cf-challenge-running'></div></body></html>`) {
		t.Fatal("单引号 cf-challenge-running 选择器应被识别为质询页")
	}
	if st := DetectSiteLoginStateHTML(`<html><body><input type="password" name="pwd"></body></html>`); st != SiteLoginFormDetected {
		t.Fatalf("密码输入框应返回 SiteLoginFormDetected，实际=%v", st)
	}
	if st := DetectSiteLoginStateHTML(`<html><body><div id="app"></div></body></html>`); st != SiteLoginUnknown {
		t.Fatalf("未知页面应返回 SiteLoginUnknown，实际=%v", st)
	}
}

func TestNormalizeDomainPSLAndPerCookieSanitization(t *testing.T) {
	if got := NormalizeDomain(" .www.Audiences.Me. "); got != "audiences.me" {
		t.Fatalf("NormalizeDomain 未裁剪首尾点号与 www.，实际=%q", got)
	}
	if parents := parentDomains("192.168.1.10"); len(parents) != 0 {
		t.Fatalf("IPv4 不应拆出父域名，实际=%v", parents)
	}
	if parents := parentDomains("demo.github.io"); len(parents) != 0 {
		t.Fatalf("PSL 公共后缀 github.io 不应作为父域返回，实际=%v", parents)
	}
	if parents := parentDomains("pt.ying.us.kg"); len(parents) != 1 || parents[0] != "ying.us.kg" {
		t.Fatalf("us.kg 公共后缀应停在 ying.us.kg，实际=%v", parents)
	}

	// 验证单条非法控制字符 Cookie 被丢弃但不清空同站其他合法 Cookie，且多条 cf_clearance 保持一致
	uuid := "sanitize-uuid"
	pass := "sanitize-pass"
	plainJSON := `{
		"user_agent": "Valid-UA/1.0",
		"cookie_data": {
			"z_group": [
				{"domain": ".audiences.me", "name": "c_secure_uid", "value": "good_uid"},
				{"domain": ".audiences.me", "name": "dirty_key", "value": "bad\r\nInject: 1"},
				{"domain": ".audiences.me", "name": "cf_clearance", "value": "cf_first"}
			],
			"a_group": [
				{"domain": "www.audiences.me", "name": "cf_clearance", "value": "cf_alpha"}
			]
		}
	}`
	enc, err := EncryptCryptoJSAESCBC([]byte(plainJSON), deriveCookieCloudKey(uuid, pass), []byte("12345678"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": enc})
	}))
	defer srv.Close()

	cc := NewCookieCloudClient(CookieCloudConfig{ServerURL: srv.URL, UUID: uuid, Password: pass}, srv.Client())
	dl, err := cc.Download(context.Background())
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	aud := dl["audiences.me"]
	if !strings.Contains(aud.Cookie, "c_secure_uid=good_uid") {
		t.Fatalf("单条非法 Cookie 不应清空同站有效 Cookie，实际=%+v", aud)
	}
	if strings.Contains(aud.Cookie, "dirty_key") || strings.Contains(aud.Cookie, "\r") || strings.Contains(aud.Cookie, "\n") {
		t.Fatalf("含 CR/LF 控制字符的 Cookie 必须被过滤，实际=%+v", aud)
	}
	if aud.CFClearance != "cf_alpha" || !strings.Contains(aud.Cookie, "cf_clearance=cf_alpha") {
		t.Fatalf("排序确定性与 CFClearance/Cookie 一致性校验失败: %+v", aud)
	}
}
