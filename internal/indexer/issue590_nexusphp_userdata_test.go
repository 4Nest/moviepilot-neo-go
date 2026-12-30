package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue590_NexusPHPHTML_JoinAtSeedingSizeAndMultiPage(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	var detailHits, ajaxHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body>
				<table id="info_block"><tr><td>
					欢迎回来, <a href="userdetails.php?id=8848" class="PowerUser_Name"><b>mock_alice</b></a>
					分享率: 4.50 上传量: 1.50 TB 下载量: 340.00 GB 魔力值: 12345.6
					当前做种: 3 当前下载: 1
				</td></tr></table>
			</body></html>`))
		case "/userdetails.php":
			detailHits.Add(1)
			if r.URL.Query().Get("id") != "8848" {
				http.Error(w, "bad id", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`<html><body>
				<table>
					<tr><td class="rowhead">加入日期</td><td class="rowfollow">2021-05-03 08:09:10 (5年前)</td></tr>
					<tr><td class="rowhead">等级</td><td class="rowfollow"><img alt="Elite User" title="Elite User" src="/pic/class/elite.gif" /></td></tr>
				</table>
			</body></html>`))
		case "/getusertorrentlistajax.php":
			ajaxHits.Add(1)
			if r.URL.Query().Get("userid") != "8848" || r.URL.Query().Get("type") != "seeding" {
				http.Error(w, "bad params", http.StatusBadRequest)
				return
			}
			page := r.URL.Query().Get("page")
			if page == "" || page == "0" {
				_, _ = w.Write([]byte(`
					<table border="1">
						<tr><th>类型</th><th>标题</th><th>大小</th><th>做种</th></tr>
						<tr><td>Movie</td><td>Mock.Title.1</td><td>10.00 GB</td><td>12</td></tr>
						<tr><td>Movie</td><td>Mock.Title.2</td><td>5.00 GB</td><td>6</td></tr>
					</table>
					<div><a href="getusertorrentlistajax.php?userid=8848&type=seeding&page=1">下一页</a></div>
				`))
				return
			}
			if page == "1" {
				_, _ = w.Write([]byte(`
					<table border="1">
						<tr><th>类型</th><th>标题</th><th>大小</th><th>做种</th></tr>
						<tr><td>TV</td><td>Mock.Title.3</td><td>2.00 GB</td><td>3</td></tr>
					</table>
				`))
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "nexus-demo.example.test",
			Name:   "NexusDemo",
			Schema: "NexusPhp",
			URL:    srv.URL,
		},
		Runtime: RuntimeSiteConfig{
			ID:       1,
			Name:     "NexusDemo",
			Domain:   "nexus-demo.example.test",
			URL:      srv.URL,
			Cookie:   "uid=mock; pass=mock",
			IsActive: true,
		},
	}

	eng := NewUserDataEngine(srv.Client())

	// 1. 完整刷新补齐 join_at、seeding_size（2 页求和 17 GB）与 user_level
	ud, err := eng.FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchAndParseWithClient failed: %v", err)
	}
	if ud.JoinAt != "2021-05-03 08:09:10" {
		t.Fatalf("JoinAt mismatch: got=%q want=%q", ud.JoinAt, "2021-05-03 08:09:10")
	}
	wantSize := ParseFileSizeBytes("10.00 GB") + ParseFileSizeBytes("5.00 GB") + ParseFileSizeBytes("2.00 GB")
	if ud.SeedingSize != wantSize {
		t.Fatalf("SeedingSize mismatch: got=%d want=%d", ud.SeedingSize, wantSize)
	}
	if ud.SeedingSizeUnknown {
		t.Fatalf("SeedingSizeUnknown should be false after full pagination")
	}
	if len(ud.SeedingInfo) != 3 {
		t.Fatalf("SeedingInfo len mismatch: got=%d want=3", len(ud.SeedingInfo))
	}
	if ud.UserLevel != "Power User" {
		t.Fatalf("UserLevel from PowerUser_Name expected %q, got=%q", "Power User", ud.UserLevel)
	}
	if detailHits.Load() != 1 || ajaxHits.Load() != 2 {
		t.Fatalf("unexpected aux hit counts: detail=%d ajax=%d", detailHits.Load(), ajaxHits.Load())
	}

	// 2. 测活探针模式严禁触发 userdetails / ajax 次级请求
	beforeDetail, beforeAjax := detailHits.Load(), ajaxHits.Load()
	probeUD, err := eng.FetchAndParseProbeWithClient(context.Background(), srv.Client(), site, true)
	if err != nil || probeUD == nil || probeUD.Username != "mock_alice" {
		t.Fatalf("FetchAndParseProbeWithClient failed: ud=%+v err=%v", probeUD, err)
	}
	if detailHits.Load() != beforeDetail || ajaxHits.Load() != beforeAjax {
		t.Fatalf("probe mode must not call aux endpoints: detailDelta=%d ajaxDelta=%d", detailHits.Load()-beforeDetail, ajaxHits.Load()-beforeAjax)
	}
}

func TestIssue590_NexusPHPHTML_SeedingSizeProtection_SummaryZeroTruncatedAndError(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	t.Run("summary on userdetails skips ajax", func(t *testing.T) {
		var ajaxHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=101">mock_user</a> 上传量: 100 GB 下载量: 10 GB 魔力值: 50 当前做种: 5</div>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table>
					<tr><td>加入日期</td><td>2022/1/9</td></tr>
					<tr><td>做种体积</td><td>250.00 GB</td></tr>
				</table>`))
			case "/getusertorrentlistajax.php":
				ajaxHits.Add(1)
				http.Error(w, "should not be called", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "summary.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 2, Domain: "summary.example.test", URL: srv.URL, Cookie: "c=1"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ud.JoinAt != "2022-01-09" {
			t.Fatalf("normalized JoinAt mismatch: got=%q", ud.JoinAt)
		}
		if ud.SeedingSize != ParseFileSizeBytes("250.00 GB") || ud.SeedingSizeUnknown {
			t.Fatalf("SeedingSize summary mismatch: size=%d unknown=%v", ud.SeedingSize, ud.SeedingSizeUnknown)
		}
		if ajaxHits.Load() != 0 {
			t.Fatalf("should skip ajax when userdetails already contains seeding size, got %d hits", ajaxHits.Load())
		}
	})

	t.Run("zero seeding does not call ajax and marks known", func(t *testing.T) {
		var ajaxHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=102">zero_user</a> 上传量: 50 GB 下载量: 10 GB 魔力值: 20 当前做种: 0</div>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>注册日期</td><td>2024-03-15 12:00:00</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				ajaxHits.Add(1)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "zero.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 3, Domain: "zero.example.test", URL: srv.URL, Cookie: "c=1"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ud.Seeding != 0 || ud.SeedingSize != 0 || ud.SeedingSizeUnknown {
			t.Fatalf("zero seeding should be known 0: seeding=%d size=%d unknown=%v", ud.Seeding, ud.SeedingSize, ud.SeedingSizeUnknown)
		}
		if ajaxHits.Load() != 0 {
			t.Fatalf("zero seeding must skip ajax, got %d hits", ajaxHits.Load())
		}
	})

	t.Run("pagination truncation must not write partial seeding_size", func(t *testing.T) {
		var ajaxHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=103">big_seeder</a> 上传量: 10 TB 下载量: 1 TB 魔力值: 100 当前做种: 300</div>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>Join date</td><td>2020-07-01</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				n := int(ajaxHits.Add(1))
				// 始终宣告下一页，触发超出 nexusPHPMaxSeedingPages 截断
				_, _ = fmt.Fprintf(w, `<table><tr><th>Title</th><th>Size</th></tr><tr><td>Item %d</td><td>10.00 GB</td></tr></table><a href="getusertorrentlistajax.php?userid=103&type=seeding&page=%d">Next</a>`, n, n)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "trunc.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 4, Domain: "trunc.example.test", URL: srv.URL, Cookie: "c=1"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ajaxHits.Load() != nexusPHPMaxSeedingPages {
			t.Fatalf("expected exactly %d page fetches before truncation, got %d", nexusPHPMaxSeedingPages, ajaxHits.Load())
		}
		if ud.SeedingSize != 0 || !ud.SeedingSizeUnknown {
			t.Fatalf("truncated seeding list must not write partial value: size=%d unknown=%v", ud.SeedingSize, ud.SeedingSizeUnknown)
		}
	})

	t.Run("mid-page failure must not write partial seeding_size", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=104">partial_fail</a> 上传量: 1 TB 下载量: 100 GB 魔力值: 100 当前做种: 8</div>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2023-08-08</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				if r.URL.Query().Get("page") == "1" {
					http.Error(w, "upstream gateway error", http.StatusBadGateway)
					return
				}
				_, _ = w.Write([]byte(`<table><tr><th>标题</th><th>大小</th></tr><tr><td>T1</td><td>50.00 GB</td></tr></table><a href="getusertorrentlistajax.php?userid=104&type=seeding&page=1">Next</a>`))
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "midfail.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 5, Domain: "midfail.example.test", URL: srv.URL, Cookie: "c=1"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ud.SeedingSize != 0 || !ud.SeedingSizeUnknown {
			t.Fatalf("mid-page failure must not write partial size: size=%d unknown=%v", ud.SeedingSize, ud.SeedingSizeUnknown)
		}
	})

	t.Run("cross-origin redirect on aux endpoint is blocked", func(t *testing.T) {
		var externalHits atomic.Int32
		extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			externalHits.Add(1)
			_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2019-01-01</td></tr></table>`))
		}))
		defer extSrv.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=105">redir_user</a> 上传量: 500 GB 下载量: 50 GB 魔力值: 10 当前做种: 1</div>`))
			case "/userdetails.php":
				http.Redirect(w, r, extSrv.URL+"/steal", http.StatusFound)
			case "/getusertorrentlistajax.php":
				http.Redirect(w, r, extSrv.URL+"/steal-ajax", http.StatusFound)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "redir.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 6, Domain: "redir.example.test", URL: srv.URL, Cookie: "secret=mock"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if externalHits.Load() != 0 {
			t.Fatalf("cross-origin aux redirect must be blocked, got %d hits", externalHits.Load())
		}
		if ud.JoinAt != "" || !ud.SeedingSizeUnknown {
			t.Fatalf("blocked aux endpoints should leave join_at empty and seeding_size unknown: join=%q unknown=%v", ud.JoinAt, ud.SeedingSizeUnknown)
		}
	})

	t.Run("unrelated Total Size on userdetails must not be misread as seeding_size", func(t *testing.T) {
		var ajaxHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=106">total_size_user</a> 上传量: 1 TB 下载量: 100 GB 魔力值: 20 当前做种: 2</div>`))
			case "/userdetails.php":
				// 含无关的 "Total Size: 999 GB"（例如已发种/已下载总量），但无明确做种体积标签
				_, _ = w.Write([]byte(`<table>
					<tr><td>Join date</td><td>2023-04-05</td></tr>
					<tr><td>Total Size</td><td>999.00 GB</td></tr>
				</table>`))
			case "/getusertorrentlistajax.php":
				ajaxHits.Add(1)
				_, _ = w.Write([]byte(`<table><tr><th>Title</th><th>Size</th></tr><tr><td>A</td><td>12.00 GB</td></tr><tr><td>B</td><td>8.00 GB</td></tr></table>`))
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "totalsize.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 7, Domain: "totalsize.example.test", URL: srv.URL, Cookie: "c=1"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ajaxHits.Load() != 1 {
			t.Fatalf("unrelated Total Size must not skip ajax lookup, got ajaxHits=%d", ajaxHits.Load())
		}
		wantSize := ParseFileSizeBytes("12.00 GB") + ParseFileSizeBytes("8.00 GB")
		if ud.SeedingSize != wantSize || ud.SeedingSizeUnknown {
			t.Fatalf("expected real seeding size %d (not 999 GB), got size=%d unknown=%v", wantSize, ud.SeedingSize, ud.SeedingSizeUnknown)
		}
	})

	t.Run("generic schema detection without hardcoded private site names", func(t *testing.T) {
		eng := NewUserDataEngine(nil)
		htmlWithDetails := []byte(`<a href="userdetails.php?id=1">u</a>`)
		if !eng.isNexusPHPHTMLFamily("", htmlWithDetails) ||
			!eng.isNexusPHPHTMLFamily("NexusPhp", htmlWithDetails) ||
			!eng.isNexusPHPHTMLFamily("NexusCustomVariant", htmlWithDetails) ||
			!eng.isNexusPHPHTMLFamily("UnknownCustomHTML", htmlWithDetails) {
			t.Fatal("expected NexusPHP / empty / unknown custom HTML schemas to enable NexusPHP enrichment")
		}
		for _, nonNexus := range []string{"MTorrent", "Unit3d", "Gazelle", "Torznab", "DiscuzX", "IPTorrents", "TorrentLeech", "FileList", "NexusPhp_API"} {
			if eng.isNexusPHPHTMLFamily(nonNexus, htmlWithDetails) {
				t.Fatalf("non-NexusPHP/API schema %q should not enable NexusPHP HTML enrichment", nonNexus)
			}
		}
	})
}

func TestIssue590_NexusPHPHTML_UserLevelVariants(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "levels.example.test", Schema: "NexusPhp"},
		Runtime: RuntimeSiteConfig{Name: "LevelsSite", Domain: "levels.example.test"},
	}

	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "table_img_alt_title",
			html: `<html><body><table><tr><td class="rowhead">等级</td><td class="rowfollow"><img alt="Crazy User" title="Crazy User" src="/pic/crazy.gif"/></td></tr></table></body></html>`,
			want: "Crazy User",
		},
		{
			name: "table_span_chinese_level",
			html: `<html><body><table><tr><td>用户组</td><td><span class="badge">养老族 (退休)</span></td></tr></table></body></html>`,
			want: "养老族",
		},
		{
			name: "userbar_link_css_class",
			html: `<html><body><div id="info_block">欢迎 <a class="NexusMaster_Name" href="userdetails.php?id=9"><b>neo</b></a> 上传量: 1 TB</div></body></html>`,
			want: "Nexus Master",
		},
		{
			name: "plain_text_stops_before_next_metric",
			html: `<html><body><div id="info_block"><a href="userdetails.php?id=10">bob</a> 等级: Power User 上传量: 2.5 TB 下载量: 100 GB</div></body></html>`,
			want: "Power User",
		},
		{
			name: "plain_text_english_class_with_plus",
			html: `<html><body><div id="info_block"><a href="userdetails.php?id=11">carl</a> Class: User+ | Uploaded: 500 GB Ratio: 2.0</div></body></html>`,
			want: "User+",
		},
		{
			name: "modern_data_uploader_badge",
			html: `<html><body><div data-uploader-label="modern" data-uploader-badge="神兽" data-uploader-meta-primary="UID 12"></div></body></html>`,
			want: "神兽",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ud, err := eng.ParsePayload("NexusPhp", []byte(tc.html), site)
			if err != nil {
				t.Fatalf("ParsePayload failed: %v", err)
			}
			if ud.UserLevel != tc.want {
				t.Fatalf("UserLevel = %q, want %q", ud.UserLevel, tc.want)
			}
			if strings.Contains(ud.UserLevel, "上传") || strings.Contains(ud.UserLevel, "Uploaded") {
				t.Fatalf("UserLevel leaked adjacent metric text: %q", ud.UserLevel)
			}
		})
	}
}
