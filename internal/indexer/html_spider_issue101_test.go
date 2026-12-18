package indexer

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

const issue101SharedStyleBlock = `<style>
.promotion-tag { display: inline-flex; font-size: 12px; }
.promotion-tag-free { background-color: #2563eb; color: #fff; }
.promotion-tag-2xfree { background-color: #109e61; color: #fff; }
.promotion-tag-50 { background-color: #d97706; }
.promotion-tag-2x50 { background-color: #b45309; }
.promotion-tag-30 { background-color: #7c3aed; }
.promotion-tag-2x { background-color: #0891b2; }
</style>`

func newIssue101TestSite() *ResolvedSite {
	return &ResolvedSite{
		Def: SiteDefinition{
			Name:   "TestSite",
			Domain: "testsite.example.com",
			Schema: "NexusPhp",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{
					Selector: "table.torrents > tbody > tr",
				},
			},
		},
		Runtime: RuntimeSiteConfig{
			ID:     1,
			Name:   "TestSite",
			Domain: "testsite.example.com",
			URL:    "https://testsite.example.com",
		},
	}
}

func TestIssue101ModernCardStyleDoesNotPollutePromoFactors(t *testing.T) {
	site := newIssue101TestSite()
	sp := NewHTMLSpider(site, nil, nil)

	htmlDoc := `<html><body><div class="torrent-list">
	  <div class="torrent-card">
	    ` + issue101SharedStyleBlock + `
	    <div class="title-col">
	      <a href="details.php?id=1001" title="Example Show S01 2026 1080p NF WEB-DL H.264 AAC-TestGroup">Example Show S01</a>
	      <span class="promotion-tag promotion-tag-free">免费</span>
	      <span class="tag">官方</span>
	      <div class="torrent-subtitle">示例剧集 第一季 <style>.hidden-css { content: "99.9 GB"; }</style>中字</div>
	    </div>
	    <div class="metrics-col">
	      <span class="size">12.50 GB</span>
	      <span class="seeders">42</span>
	      <span class="leechers">3</span>
	      <a href="download.php?id=1001">下载</a>
	    </div>
	  </div>
	  <div class="torrent-card">
	    ` + issue101SharedStyleBlock + `
	    <div class="title-col">
	      <a href="details.php?id=1002" title="Example Show S01E02 2026 1080p NF WEB-DL H.264 AAC-TestGroup">Example Show S01E02</a>
	      <span class="tag">官方</span>
	      <span class="tag">中字</span>
	      <div class="torrent-subtitle">示例剧集 第02集</div>
	    </div>
	    <div class="metrics-col">
	      <span class="size">2.10 GB</span>
	      <span class="seeders">18</span>
	      <span class="leechers">1</span>
	      <a href="download.php?id=1002">下载</a>
	    </div>
	  </div>
	  <div class="torrent-card">
	    ` + issue101SharedStyleBlock + `
	    <div class="title-col">
	      <a href="details.php?id=1003" title="Example Show S01E03 2026 2160p NF WEB-DL H.264 AAC-TestGroup">Example Show S01E03</a>
	      <span class="promotion-tag promotion-tag-2xfree">2X免费</span>
	      <div class="torrent-subtitle">示例剧集 第03集</div>
	    </div>
	    <div class="metrics-col">
	      <span class="size">4.80 GB</span>
	      <span class="seeders">66</span>
	      <span class="leechers">2</span>
	      <a href="download.php?id=1003">下载</a>
	    </div>
	  </div>
	</div></body></html>`

	items, err := sp.ParseHTML(htmlDoc, false)
	if err != nil {
		t.Fatalf("ParseHTML failed: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d: %+v", len(items), items)
	}

	// 1. 普通免费徽章 + 内嵌 <style> 包含 .promotion-tag-2xfree：必须识别为「免费」(0, 1)，绝非「2X免费」
	if items[0].DownloadVolumeFactor != 0.0 || items[0].UploadVolumeFactor != 1.0 || items[0].Freeleech != "免费" {
		t.Fatalf("item[0] promo mismatch: dl=%v ul=%v factor=%q", items[0].DownloadVolumeFactor, items[0].UploadVolumeFactor, items[0].Freeleech)
	}
	if strings.Contains(items[0].Description, "hidden-css") || strings.Contains(items[0].Description, "99.9") {
		t.Fatalf("item[0] description polluted by <style>: %q", items[0].Description)
	}

	// 2. 无任何促销徽章 + 相同 <style>：必须保持普通种子 (1, 1, "普通")
	if items[1].DownloadVolumeFactor != 1.0 || items[1].UploadVolumeFactor != 1.0 || items[1].Freeleech != "普通" {
		t.Fatalf("item[1] promo mismatch: dl=%v ul=%v factor=%q", items[1].DownloadVolumeFactor, items[1].UploadVolumeFactor, items[1].Freeleech)
	}

	// 3. 真实带有 promotion-tag-2xfree 徽章：识别为「2X免费」(0, 2)
	if items[2].DownloadVolumeFactor != 0.0 || items[2].UploadVolumeFactor != 2.0 || items[2].Freeleech != "2X免费" {
		t.Fatalf("item[2] promo mismatch: dl=%v ul=%v factor=%q", items[2].DownloadVolumeFactor, items[2].UploadVolumeFactor, items[2].Freeleech)
	}

	// 直接验证 parseModernNexusFallbackRows 一致性
	doc, parseErr := html.Parse(strings.NewReader(htmlDoc))
	if parseErr != nil {
		t.Fatalf("html.Parse failed: %v", parseErr)
	}
	fbItems := parseModernNexusFallbackRows(doc, htmlDoc, site, "https://testsite.example.com")
	if len(fbItems) != 3 {
		t.Fatalf("expected 3 fallback items, got %d", len(fbItems))
	}
	if fbItems[0].Freeleech != "免费" || fbItems[1].Freeleech != "普通" || fbItems[2].Freeleech != "2X免费" {
		t.Fatalf("fallback items promo mismatch: [0]=%q [1]=%q [2]=%q", fbItems[0].Freeleech, fbItems[1].Freeleech, fbItems[2].Freeleech)
	}
}

func TestIssue101PromotionTagVariants(t *testing.T) {
	cases := []struct {
		name   string
		cls    string
		wantDL float64
		wantUL float64
		wantOK bool
	}{
		{name: "2xfree", cls: "promotion-tag promotion-tag-2xfree", wantDL: 0.0, wantUL: 2.0, wantOK: true},
		{name: "twoupfree", cls: "promotion-tag promotion-tag-twoupfree", wantDL: 0.0, wantUL: 2.0, wantOK: true},
		{name: "free", cls: "promotion-tag promotion-tag-free", wantDL: 0.0, wantUL: 1.0, wantOK: true},
		{name: "2x50", cls: "promotion-tag promotion-tag-2x50", wantDL: 0.5, wantUL: 2.0, wantOK: true},
		{name: "2x50pctdown", cls: "promotion-tag promotion-tag-2x50pctdown", wantDL: 0.5, wantUL: 2.0, wantOK: true},
		{name: "twouphalfdown", cls: "promotion-tag promotion-tag-twouphalfdown", wantDL: 0.5, wantUL: 2.0, wantOK: true},
		{name: "50", cls: "promotion-tag promotion-tag-50", wantDL: 0.5, wantUL: 1.0, wantOK: true},
		{name: "50pctdown", cls: "promotion-tag promotion-tag-50pctdown", wantDL: 0.5, wantUL: 1.0, wantOK: true},
		{name: "halfdown", cls: "promotion-tag promotion-tag-halfdown", wantDL: 0.5, wantUL: 1.0, wantOK: true},
		{name: "30", cls: "promotion-tag promotion-tag-30", wantDL: 0.3, wantUL: 1.0, wantOK: true},
		{name: "30pctdown", cls: "promotion-tag promotion-tag-30pctdown", wantDL: 0.3, wantUL: 1.0, wantOK: true},
		{name: "thirtypercent", cls: "promotion-tag promotion-tag-thirtypercent", wantDL: 0.3, wantUL: 1.0, wantOK: true},
		{name: "2x", cls: "promotion-tag promotion-tag-2x", wantDL: 1.0, wantUL: 2.0, wantOK: true},
		{name: "2xup", cls: "promotion-tag promotion-tag-2xup", wantDL: 1.0, wantUL: 2.0, wantOK: true},
		{name: "twoup", cls: "promotion-tag promotion-tag-twoup", wantDL: 1.0, wantUL: 2.0, wantOK: true},
		{name: "substring-must-not-match", cls: "promotion-tag promotion-tag-free-custom", wantDL: 1.0, wantUL: 1.0, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rowHTML := `<div class="row"><span class="` + tc.cls + `">badge</span></div>`
			doc, err := html.Parse(strings.NewReader(rowHTML))
			if err != nil {
				t.Fatalf("html.Parse failed: %v", err)
			}
			row := queryFirstCSS(doc, "div.row")
			dl, ul, ok := detectSemanticVolumeFactor(row)
			if ok != tc.wantOK || dl != tc.wantDL || ul != tc.wantUL {
				t.Fatalf("detectSemanticVolumeFactor(%q) = (%v, %v, %v), want (%v, %v, %v)", tc.cls, dl, ul, ok, tc.wantDL, tc.wantUL, tc.wantOK)
			}
			if tc.wantOK {
				fbDL, fbUL := detectFallbackPromoFactors(row)
				if fbDL != tc.wantDL || fbUL != tc.wantUL {
					t.Fatalf("detectFallbackPromoFactors(%q) = (%v, %v), want (%v, %v)", tc.cls, fbDL, fbUL, tc.wantDL, tc.wantUL)
				}
			}
		})
	}
}

func TestIssue101IgnoresNonContentElements(t *testing.T) {
	rowHTML := `<div class="row">
	  <style>.promotion-tag-2xfree { color: red; } .pro_free2up { display: none; }</style>
	  <script>const badge = "2xfree pro_free2up 50% 30%"; const size = "99.00 GB";</script>
	  <noscript><span class="promotion-tag promotion-tag-2xfree">2xfree</span></noscript>
	  <template><span class="pro_free2up">50%</span></template>
	  <a href="details.php?id=1004">Example Show S01 2026 1080p NF WEB-DL H.264 AAC-TestGroup</a>
	  <span class="size">8.00 GB</span>
	  <span class="seeders">12</span>
	</div>`
	doc, err := html.Parse(strings.NewReader(rowHTML))
	if err != nil {
		t.Fatalf("html.Parse failed: %v", err)
	}
	row := queryFirstCSS(doc, "div.row")
	anchor := queryFirstCSS(row, "a")

	if dl, ul, ok := detectSemanticVolumeFactor(row); ok || dl != 1.0 || ul != 1.0 {
		t.Fatalf("detectSemanticVolumeFactor should ignore non-content elements, got (%v, %v, %v)", dl, ul, ok)
	}
	if dl, ul := detectFallbackPromoFactors(row); dl != 1.0 || ul != 1.0 {
		t.Fatalf("detectFallbackPromoFactors should ignore non-content elements, got (%v, %v)", dl, ul)
	}
	sizeBytes, seeders, _, _, _ := extractModernDivMetrics(row, anchor)
	if seeders != 12 || sizeBytes <= 0 {
		t.Fatalf("extractModernDivMetrics unexpected result: sizeBytes=%d seeders=%d", sizeBytes, seeders)
	}
	txt := nodeText(row)
	if strings.Contains(txt, "const badge") || strings.Contains(txt, "color: red") || strings.Contains(txt, "pro_free2up") {
		t.Fatalf("nodeText leaked non-content element text: %q", txt)
	}
}

func TestIssue101ClassicAndModernProRegression(t *testing.T) {
	cases := []struct {
		name   string
		html   string
		wantDL float64
		wantUL float64
	}{
		{
			name:   "classic-pro_free",
			html:   `<table><tr class="row"><td class="embedded"><img class="pro_free" alt="Free" /></td></tr></table>`,
			wantDL: 0.0,
			wantUL: 1.0,
		},
		{
			name:   "classic-pro_free2up",
			html:   `<table><tr class="row"><td class="embedded"><img class="pro_free2up" alt="2X Free" /></td></tr></table>`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "modern-torrent-pro-twoupfree",
			html:   `<table><tr class="row"><td><span class="torrent-pro-twoupfree">2X免费</span></td></tr></table>`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "modern-torrent-pro-free",
			html:   `<table><tr class="row"><td><span class="torrent-pro-free">免费</span></td></tr></table>`,
			wantDL: 0.0,
			wantUL: 1.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := html.Parse(strings.NewReader(tc.html))
			if err != nil {
				t.Fatalf("html.Parse failed: %v", err)
			}
			row := queryFirstCSS(doc, "tr.row")
			dl, ul, ok := detectSemanticVolumeFactor(row)
			if !ok || dl != tc.wantDL || ul != tc.wantUL {
				t.Fatalf("%s: got (%v, %v, %v), want (%v, %v, true)", tc.name, dl, ul, ok, tc.wantDL, tc.wantUL)
			}
		})
	}
}

func TestIssue101FallbackPromoNegativeFalsePositiveMatrix(t *testing.T) {
	site := newIssue101TestSite()
	cases := []struct {
		name string
		row  string
	}{
		{
			name: "inline-style-width-50-and-30",
			row: `<div class="torrent-card">
			  <a href="details.php?id=2001">Example Show S01E01 1080p-TestGroup</a>
			  <div class="progress-bar" style="width: 50%"></div>
			  <div style="width: 30%"></div>
			  <span class="size">1.50 GB</span><span class="seeders">10</span>
			  <a href="download.php?id=2001">下载</a>
			</div>`,
		},
		{
			name: "retina-icon-srcset-and-scale-2x-class",
			row: `<div class="torrent-card">
			  <a href="details.php?id=2002">Example Show S01E02 1080p-TestGroup</a>
			  <img src="/static/icon@2x.png" srcset="/static/icon@2x.png 2x" class="scale-2x" alt="icon" />
			  <span class="size">2.00 GB</span><span class="seeders">12</span>
			  <a href="download.php?id=2002">下载</a>
			</div>`,
		},
		{
			name: "anchor-title-and-text-with-2x-50-30",
			row: `<div class="torrent-card">
			  <a href="details.php?id=2003" title="Example Show 02x01 2xDVD 50% 30% Special 1080p-TestGroup">Example Show 02x01 2xDVD</a>
			  <span class="size">4.20 GB</span><span class="seeders">22</span>
			  <a href="download.php?id=2003" title="Download 50%">下载</a>
			</div>`,
		},
		{
			name: "subtitle-and-container-text-boundaries",
			row: `<div class="torrent-card">
			  <a href="details.php?id=2004">Example Show S01E04 1080p-TestGroup</a>
			  <div class="grid-2x2">
			    <span class="sub">150%</span>
			    <span class="sub">130%</span>
			    <span class="sub">2x1080p</span>
			    <span class="sub">已完成 50%</span>
			    <span class="sub">非免费</span>
			  </div>
			  <span class="size">3.10 GB</span><span class="seeders">8</span>
			  <a href="download.php?id=2004">下载</a>
			</div>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			htmlDoc := `<html><body><div class="torrent-list">` + tc.row + `</div></body></html>`
			doc, err := html.Parse(strings.NewReader(htmlDoc))
			if err != nil {
				t.Fatalf("html.Parse failed: %v", err)
			}
			row := queryFirstCSS(doc, "div.torrent-card")
			anchor := queryFirstCSS(row, `a[href*="details.php?id="]`)

			if dl, ul := detectFallbackPromoFactorsWithAnchor(row, anchor); dl != 1.0 || ul != 1.0 {
				t.Fatalf("detectFallbackPromoFactorsWithAnchor = (%v, %v), want (1.0, 1.0)", dl, ul)
			}
			if dl, ul := detectFallbackPromoFactors(row); dl != 1.0 || ul != 1.0 {
				t.Fatalf("detectFallbackPromoFactors = (%v, %v), want (1.0, 1.0)", dl, ul)
			}

			items := parseModernNexusFallbackRows(doc, htmlDoc, site, "https://testsite.example.com")
			if len(items) != 1 {
				t.Fatalf("expected 1 fallback item, got %d", len(items))
			}
			if items[0].DownloadVolumeFactor != 1.0 || items[0].UploadVolumeFactor != 1.0 || items[0].Freeleech != "普通" {
				t.Fatalf("item promo mismatch: dl=%v ul=%v factor=%q", items[0].DownloadVolumeFactor, items[0].UploadVolumeFactor, items[0].Freeleech)
			}
		})
	}
}

func TestIssue101FallbackPromoPositiveCompatibilityMatrix(t *testing.T) {
	cases := []struct {
		name   string
		badge  string
		wantDL float64
		wantUL float64
	}{
		{
			name:   "split-free-and-2x",
			badge:  `<span class="badge">Free</span><span>2X</span>`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "2x-free-space-cn",
			badge:  `<span class="badge">2X 免费</span>`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "2-times-free-cn",
			badge:  `<span class="badge">2×免费</span>`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "50-percent",
			badge:  `<span class="badge">50%</span>`,
			wantDL: 0.5,
			wantUL: 1.0,
		},
		{
			name:   "2x-50-percent",
			badge:  `<span class="badge">2X 50%</span>`,
			wantDL: 0.5,
			wantUL: 2.0,
		},
		{
			name:   "30-percent",
			badge:  `<span class="badge">30%</span>`,
			wantDL: 0.3,
			wantUL: 1.0,
		},
		{
			name:   "classic-icon-pro_free2up-src-and-alt",
			badge:  `<img src="/pic/pro_free2up.gif" alt="2X Free">`,
			wantDL: 0.0,
			wantUL: 2.0,
		},
		{
			name:   "classic-icon-pro_free-src-and-alt",
			badge:  `<img src="/pic/pro_free.gif" alt="Free">`,
			wantDL: 0.0,
			wantUL: 1.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rowHTML := `<div class="torrent-card"><a href="details.php?id=3001">Example Show S01 1080p-TestGroup</a>` + tc.badge + `<a href="download.php?id=3001">下载</a></div>`
			doc, err := html.Parse(strings.NewReader(rowHTML))
			if err != nil {
				t.Fatalf("html.Parse failed: %v", err)
			}
			row := queryFirstCSS(doc, "div.torrent-card")
			anchor := queryFirstCSS(row, `a[href*="details.php?id="]`)

			dl, ul := detectFallbackPromoFactorsWithAnchor(row, anchor)
			if dl != tc.wantDL || ul != tc.wantUL {
				t.Fatalf("%s: detectFallbackPromoFactorsWithAnchor = (%v, %v), want (%v, %v)", tc.name, dl, ul, tc.wantDL, tc.wantUL)
			}
			dl2, ul2 := detectFallbackPromoFactors(row)
			if dl2 != tc.wantDL || ul2 != tc.wantUL {
				t.Fatalf("%s: detectFallbackPromoFactors = (%v, %v), want (%v, %v)", tc.name, dl2, ul2, tc.wantDL, tc.wantUL)
			}
		})
	}
}
