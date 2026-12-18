package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeTextResp(req *http.Request, status int, contentType, body string, hdrs map[string]string) *http.Response {
	h := make(http.Header)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	for k, v := range hdrs {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewBufferString(body)),
		Request:    req,
	}
}

func TestNeedsAutoRSSDiscoveryAndValidation(t *testing.T) {
	needs := []string{
		"",
		"   ",
		"not-a-url",
		"https://tracker-b.example/attendance.php",
		"https://example.org/login.php?returnto=getrss.php",
		"https://example.org/getrss.php",
		"https://example.org/",
		"https://example.org/torrents.php",
	}
	for _, raw := range needs {
		if !NeedsAutoRSSDiscovery(raw) {
			t.Errorf("期望 NeedsAutoRSSDiscovery(%q)=true，实际 false", raw)
		}
	}

	validExisting := []string{
		"https://tracker-a.example/torrentrss.php?rows=50&cat401=1&linktype=dl&rsskey=mock_key",
		"https://tracker-c.example/putrssde.php?par=mock_b64",
		"https://rss.tracker-m.example/api/rss/fetch?dl=1&pageSize=25&sign=mock_sig",
		"https://mikanani.me/RSS/Classic",
		"https://nyaa.si/?page=rss&c=1_0",
		"https://api.tracker-d.example/rss?token=mock_tok&categories=0",
	}
	for _, raw := range validExisting {
		if NeedsAutoRSSDiscovery(raw) {
			t.Errorf("已有合法 RSS(%q) 不应被自动覆写，实际 NeedsAutoRSSDiscovery=true", raw)
		}
	}

	allowed := map[string]struct{}{"example.org": {}, "tracker-m.example": {}}
	if !IsValidDiscoveredRSSURL("https://example.org/torrentrss.php?rows=50&linktype=dl&passkey=pk", allowed) {
		t.Fatal("同域标准 torrentrss.php 应通过校验")
	}
	if !IsValidDiscoveredRSSURL("https://rss.tracker-m.example/api/rss/fetch?dl=1&sign=abc", allowed) {
		t.Fatal("同主域 rss.tracker-m.example 应通过校验")
	}
	badURLs := []string{
		"https://example.org/attendance.php",
		"https://evil.other.com/torrentrss.php?passkey=pk",
		"http://127.0.0.1/torrentrss.php?passkey=pk",
		"http://192.168.1.10/torrentrss.php?passkey=pk",
		"http://localhost/rss.xml",
	}
	for _, bad := range badURLs {
		if IsValidDiscoveredRSSURL(bad, allowed) {
			t.Errorf("非法/跨站/内网 URL(%q) 必须被拦截", bad)
		}
	}
}

func TestDiscoverSiteRSS_NexusPHPWithCSRFAndLinktypeDL(t *testing.T) {
	var sawPOST atomic.Bool
	cli := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "pt-csrf.example.org" || req.URL.Path != "/getrss.php" {
				return makeTextResp(req, 404, "text/html", "not found", nil), nil
			}
			if req.Method == http.MethodGet {
				html := `<html><body>
					<a href="attendance.php" class="faqlink">签到得魔力</a>
					<form action="getrss.php" method="post">
						<input type="hidden" name="csrf_token" value="tok_csrf_12345">
						<input type="checkbox" name="cat401" value="yes">
						<input type="checkbox" name="cat402" value="yes">
						<input type="radio" name="inclbookmarked" value="0" checked>
						<input type="radio" name="inclbookmarked" value="1">
						<input type="checkbox" name="itemcategory" value="1">
						<input type="checkbox" name="itemsmalldescr" value="1">
						<input type="checkbox" name="itemsize" value="1">
						<select name="showrows"><option value="10">10</option><option value="50">50</option></select>
						<input type="submit" value="生成RSS链接">
					</form>
				</body></html>`
				return makeTextResp(req, 200, "text/html", html, map[string]string{
					"Set-Cookie": "csrf_sess=jar_val_99; Path=/",
				}), nil
			}
			if req.Method == http.MethodPost {
				sawPOST.Store(true)
				if req.Header.Get("Referer") != "https://pt-csrf.example.org/getrss.php" {
					t.Errorf("POST 必须携带 Referer，实际=%q", req.Header.Get("Referer"))
				}
				if !strings.Contains(req.Header.Get("Cookie"), "csrf_sess=jar_val_99") ||
					!strings.Contains(req.Header.Get("Cookie"), "c_secure_uid=1001") {
					t.Errorf("POST 必须合并原 Cookie 与 CookieJar 会话 Cookie，实际=%q", req.Header.Get("Cookie"))
				}
				rawBody, _ := io.ReadAll(req.Body)
				bodyStr := string(rawBody)
				if !strings.Contains(bodyStr, "csrf_token=tok_csrf_12345") {
					t.Errorf("POST 缺少 csrf_token: %s", bodyStr)
				}
				if !strings.Contains(bodyStr, "showrows=50") || !strings.Contains(bodyStr, "inclbookmarked=0") {
					t.Errorf("POST 缺少标准全资源参数: %s", bodyStr)
				}
				if strings.Contains(bodyStr, "cat401=") {
					t.Errorf("首次提交不应勾选单个分类以遵循 NexusPHP 默认全资源规范: %s", bodyStr)
				}
				respHTML := `<html><body>
					<a href="attendance.php" class="faqlink">签到得魔力</a>
					<p>RSS阅读器: <a class="faqlink" href="https://pt-csrf.example.org/torrentrss.php?rows=50&amp;icat=1&amp;ismalldescr=1&amp;isize=1&amp;passkey=mock_pk_abc">阅读</a></p>
					<p>下载链接: <a class="faqlink" href="https://pt-csrf.example.org/torrentrss.php?rows=50&amp;icat=1&amp;ismalldescr=1&amp;isize=1&amp;linktype=dl&amp;passkey=mock_pk_abc">下载</a></p>
				</body></html>`
				return makeTextResp(req, 200, "text/html", respHTML, nil), nil
			}
			return makeTextResp(req, 405, "text/plain", "method not allowed", nil), nil
		}),
	}

	res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Name:   "CSRF-PT",
			Domain: "pt-csrf.example.org",
			URL:    "https://pt-csrf.example.org/",
			Cookie: "c_secure_uid=1001",
			UA:     "TestUA/1.0",
		},
		Def: &SiteDefinition{
			Domain: "pt-csrf.example.org",
			URL:    "https://pt-csrf.example.org/",
			Schema: "NexusPhp",
		},
	})
	if !sawPOST.Load() {
		t.Fatal("预期触发 POST getrss.php")
	}
	want := "https://pt-csrf.example.org/torrentrss.php?rows=50&icat=1&ismalldescr=1&isize=1&linktype=dl&passkey=mock_pk_abc"
	if res.RSSURL != want {
		t.Fatalf("期望优先提取 linktype=dl 且解码 &amp; 的链接:\nwant=%s\ngot =%s (reason=%s)", want, res.RSSURL, res.Reason)
	}
	if res.Strategy != "nexusphp_post" {
		t.Fatalf("期望策略 nexusphp_post，实际 %s", res.Strategy)
	}
}

func TestDiscoverSiteRSS_NexusPHPClientJSFormVerifiedXML(t *testing.T) {
	var verifiedRSSQuery string
	cli := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/getrss.php":
				// 模拟客户端 JS 拼链：无 submit 按钮，含隐藏 passkey 与 JS gen_link()
				html := `<html><body>
					<form method="post" action="getrss.php" id="getrss_form">
						<input type="checkbox" name="cat[]" value="401">
						<input type="checkbox" name="cat[]" value="402">
						<input type="radio" name="inclbookmarked" value="0" checked>
						<input type="checkbox" name="https" value="1" checked>
						<input type="checkbox" name="icat" value="1">
						<input type="checkbox" name="ismalldescr" value="1">
						<input type="checkbox" name="isize" value="1">
						<select name="rows"><option value="10">10</option><option value="50">50</option></select>
						<input style="display:none" name="passkey" value="mock_client_pk">
						<a href="#" id="dl_link" class="gen_rsslink"></a>
					</form>
					<script>const url_prefix = location.origin + '/torrentrss.php?';</script>
				</body></html>`
				return makeTextResp(req, 200, "text/html", html, nil), nil
			case "/torrentrss.php":
				verifiedRSSQuery = req.URL.RawQuery
				xmlBody := `<?xml version="1.0" encoding="utf-8"?><rss version="2.0"><channel><title>TestSite</title></channel></rss>`
				return makeTextResp(req, 200, "application/rss+xml", xmlBody, nil), nil
			default:
				return makeTextResp(req, 404, "text/plain", "not found", nil), nil
			}
		}),
	}

	res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "client-js.example.org",
			URL:    "https://client-js.example.org/",
			Cookie: "c_secure_uid=2002",
		},
		Def: &SiteDefinition{
			Domain: "client-js.example.org",
			URL:    "https://client-js.example.org/",
			Schema: "NexusPhp",
		},
	})
	if res.RSSURL == "" || !res.VerifiedXML || res.Strategy != "nexusphp_client_form" {
		t.Fatalf("期望客户端表单策略并通过 XML 实测校验，实际: %+v", res)
	}
	for _, mustContain := range []string{"passkey=mock_client_pk", "rows=50", "icat=1", "ismalldescr=1", "isize=1", "linktype=dl", "inclbookmarked=0"} {
		if !strings.Contains(verifiedRSSQuery, mustContain) {
			t.Errorf("生成的全资源 RSS 缺少 %s，实际 query=%s", mustContain, verifiedRSSQuery)
		}
	}
	if strings.Contains(verifiedRSSQuery, "cat") && strings.Contains(verifiedRSSQuery, "401") {
		t.Errorf("不应限定单个分类，实际 query=%s", verifiedRSSQuery)
	}
}

func TestDiscoverSiteRSS_NexusPHPFallbackSelectAllCats(t *testing.T) {
	var postCount atomic.Int32
	cli := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				html := `<html><body><form action="getrss.php" method="post">
					<input type="checkbox" name="cat401" value="yes">
					<input type="checkbox" name="cat402" value="yes">
					<input type="checkbox" name="itemsmalldescr" value="1">
					<select name="showrows"><option value="50">50</option></select>
					<input type="submit" value="生成">
				</form></body></html>`
				return makeTextResp(req, 200, "text/html", html, nil), nil
			}
			n := postCount.Add(1)
			rawBody, _ := io.ReadAll(req.Body)
			bodyStr := string(rawBody)
			if n == 1 {
				return makeTextResp(req, 200, "text/html", "<html><body>请至少选择一个分类</body></html>", nil), nil
			}
			if !strings.Contains(bodyStr, "cat401=yes") || !strings.Contains(bodyStr, "cat402=yes") {
				t.Errorf("第二次回退提交应全选所有 cat* 分类，实际: %s", bodyStr)
			}
			return makeTextResp(req, 200, "text/html",
				`<input readonly data-rss-copy-url="1" value="https://strict-cat.example.org/torrentrss.php?rows=50&cat401=1&cat402=1&linktype=dl&rsskey=rk_ok">`, nil), nil
		}),
	}

	res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "strict-cat.example.org",
			URL:    "https://strict-cat.example.org/",
			Cookie: "uid=1",
		},
	})
	if postCount.Load() != 2 {
		t.Fatalf("期望自动回退全选分类共 POST 2 次，实际 %d", postCount.Load())
	}
	if !strings.Contains(res.RSSURL, "rsskey=rk_ok") {
		t.Fatalf("期望拿到 data-rss-copy-url 链接，实际: %+v", res)
	}
}

func TestDiscoverSiteRSS_MTorrentAPIAndUnsupportedSchemaNeverGuess(t *testing.T) {
	cli := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://api.tracker-m.example/api/rss/genlink" {
				return makeTextResp(req, 404, "application/json", `{}`, nil), nil
			}
			if req.Header.Get("x-api-key") != "mock_mt_apikey" {
				return makeTextResp(req, 401, "application/json", `{"code":"401"}`, nil), nil
			}
			respBytes, _ := json.Marshal(map[string]any{
				"code":    "0",
				"message": "SUCCESS",
				"data": map[string]string{
					"dlUrl":   "https://rss.tracker-m.example/api/rss/fetch?dl=1&pageSize=50&sign=mock_sig&t=1700000000&uid=100",
					"readUrl": "https://rss.tracker-m.example/api/rss/fetch?pageSize=50&sign=mock_sig&t=1700000000&uid=100",
				},
			})
			return makeTextResp(req, 200, "application/json", string(respBytes), nil), nil
		}),
	}

	// 1. 有 APIKey 时通过 MTorrent /api/rss/genlink 精准拿到 dlUrl（通过 Schema + APIURL 驱动）
	res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "tracker-m.example",
			URL:    "https://portal.tracker-m.example/",
			APIKey: "mock_mt_apikey",
		},
		Def: &SiteDefinition{
			Domain: "tracker-m.example",
			Schema: "MTorrent",
			APIURL: "https://api.tracker-m.example/api",
		},
	})
	if res.Strategy != "mtorrent_api" || !strings.Contains(res.RSSURL, "rss.tracker-m.example/api/rss/fetch?dl=1") {
		t.Fatalf("MTorrent API 生成失败: %+v", res)
	}

	// 2. 无 APIKey 时安全跳过，绝不瞎生成
	resNoKey := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "tracker-m.example",
			URL:    "https://portal.tracker-m.example/",
		},
		Def: &SiteDefinition{Domain: "tracker-m.example", Schema: "MTorrent"},
	})
	if resNoKey.RSSURL != "" {
		t.Fatalf("MTorrent 缺 APIKey 不应瞎生成 RSS，实际: %+v", resNoKey)
	}

	// 3. 无官方自动 RSS 接口的 API 专站必须安全跳过，绝不瞎拼
	resUnsupported := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "tracker-api.example",
			URL:    "https://tracker-api.example/",
			APIKey: "some_key",
			Cookie: "some_ck=1",
		},
		Def: &SiteDefinition{Domain: "tracker-api.example", Schema: "SunnyPT"},
	})
	if resUnsupported.RSSURL != "" {
		t.Fatalf("无官方自动生成接口的 API 专站绝不能瞎拼 RSS，实际: %+v", resUnsupported)
	}
}

func TestDiscoverSiteRSS_TTGAndPublicDefaults(t *testing.T) {
	cli := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "totheglory.im" && req.URL.Path == "/rsstools.php" {
				if req.URL.RawQuery == "" {
					html := `<html><body><form action="rsstools.php" method="get">
						<input type="checkbox" name="c28" value="28">
						<input type="checkbox" name="c47" value="47">
						<select name="showrows"><option value="50">50</option></select>
					</form></body></html>`
					return makeTextResp(req, 200, "text/html", html, nil), nil
				}
				if !strings.Contains(req.URL.RawQuery, "c28=28") || !strings.Contains(req.URL.RawQuery, "c47=47") {
					t.Errorf("TTG 应勾选全部分类，实际 query=%s", req.URL.RawQuery)
				}
				return makeTextResp(req, 200, "text/html",
					`<textarea>https://totheglory.im/putrssde.php?par=mock_base64_payload</textarea>`, nil), nil
			}
			return makeTextResp(req, 404, "text/plain", "not found", nil), nil
		}),
	}

	resTTG := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "totheglory.im",
			URL:    "https://totheglory.im/",
			Cookie: "uid=99",
		},
	})
	if resTTG.Strategy != "ttg_rsstools" || resTTG.RSSURL != "https://totheglory.im/putrssde.php?par=mock_base64_payload" {
		t.Fatalf("TTG RSS 获取失败: %+v", resTTG)
	}

	resPub := DiscoverSiteRSS(context.Background(), nil, RSSDiscoverInput{
		Site: RuntimeSiteConfig{
			Domain: "mikanani.me",
			URL:    "https://mikanani.me/",
			Public: true,
		},
	})
	if resPub.Strategy != "public_default" || resPub.RSSURL != "https://mikanani.me/RSS/Classic" {
		t.Fatalf("公开站默认 RSS 异常: %+v", resPub)
	}
}
