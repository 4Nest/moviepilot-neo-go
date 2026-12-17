package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/net/html"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestHTMLSpider_NexusPHPThumbnailAndTruncatedTitleFidelity(t *testing.T) {
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "qingwapt.com",
			Name:   "青蛙",
			URL:    "https://www.qingwapt.com/",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents > tbody > tr:has(table.torrentname)"},
				Fields: map[string]FieldConfig{
					"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
					"description": {Selector: "table.torrentname td.embedded"},
					"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
					"size":        {Selector: "td:nth-child(5)"},
					"seeders":     {Selector: "td:nth-child(6)"},
					"leechers":    {Selector: "td:nth-child(7)"},
					"grabs":       {Selector: "td:nth-child(8)"},
				},
			},
		},
		Runtime: RuntimeSiteConfig{
			ID:   10,
			Name: "青蛙",
			URL:  "https://www.qingwapt.com/",
		},
	}

	// 场景 1：青蛙真实结构（第 1 个 td.embedded 为 46x46 封面缩略图，第 2 个 td.embedded 为标题+副标题）
	// 场景 2：彩虹岛真实结构（<a> 可见文本截断为 `...S01E1..`，伴随促销倒计时与截断副标题 `..`）
	sampleHTML := `<html><body><table class="torrents"><tbody>
<tr>
  <td class="rowfollow">动漫</td>
  <td class="rowfollow">
    <table class="torrentname"><tr>
      <td class="embedded" style="width:46px"><img class="nexus-lazy-load" src="cover.jpg"/></td>
      <td class="embedded">
        <a title="The Apothecary Diaries S01 2023 1080p NF WEB-DL H.264 AAC-FROGWeb" href="details.php?id=9901"><b>The Apothecary Diaries S01 2023 1080p NF WEB-DL H.264 AAC-FROGWeb</b></a>
        <br/>
        <span class="tag">官方</span><span class="tag">中字</span>
        药屋少女的呢喃 / 薬屋のひとりごと / 药师少女的独语 / 类型: 动画 / 古装 / 第1季 完结 全24集
      </td>
    </tr></table>
  </td>
  <td>0</td><td>2025-01-06</td><td>19.66 GB</td><td>28</td><td>1</td><td>100</td>
</tr>
<tr>
  <td class="rowfollow">动画</td>
  <td class="rowfollow">
    <table class="torrentname"><tr>
      <td class="embedded">
        <a title="A Mortal's Journey S01E18 2020 2160p WEB-DL H264 AAC-CHDWEB" href="details.php?id=579608"><b>A Mortal's Journey S01E1..</b></a>
        <b>[<font class="hot">热门</font>]</b>
        <span title="2026-07-27">剩余时间：47时59分</span>
        <br/>
        <span class="tag tag-gf">官方</span><span class="tag tag-gy">国语</span><span class="tag tag-zz">中字</span>
        凡人修仙传/凡人修仙传之慕兰之战/A Record of Mortal's Journey to Immortality ..
      </td>
    </tr></table>
  </td>
  <td>0</td><td>2026-07-25</td><td>2.31 GB</td><td>36</td><td>2</td><td>88</td>
</tr>
</tbody></table></body></html>`

	sp := NewHTMLSpider(site, nil, nil)
	items, err := sp.ParseHTML(sampleHTML, false)
	if err != nil {
		t.Fatalf("ParseHTML 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望解析 2 条种子，实际 %d", len(items))
	}

	// 验证青蛙：完整保留副标题（含 `全24集`）、标签与正文以空格分隔不粘连、自动采集标签
	frog := items[0]
	if !strings.Contains(frog.Description, "药屋少女的呢喃") || !strings.Contains(frog.Description, "全24集") {
		t.Fatalf("青蛙副标题丢失或不全: %q", frog.Description)
	}
	if strings.Contains(frog.Description, "官方中字") || strings.Contains(frog.Description, "中字药屋") {
		t.Fatalf("标签与副标题正文不应粘连: %q", frog.Description)
	}
	if len(frog.Labels) < 2 {
		t.Fatalf("青蛙标签未自动采集: %v", frog.Labels)
	}

	// 验证彩虹岛：绝不混入被截断的英文主标题 `...S01E1..` 和 `剩余时间`
	chd := items[1]
	if strings.Contains(chd.Description, "S01E1..") || strings.Contains(chd.Description, "A Mortal's Journey") {
		t.Fatalf("彩虹岛截断主标题污染了副标题: %q", chd.Description)
	}
	if strings.Contains(chd.Description, "剩余时间") {
		t.Fatalf("促销倒计时未从副标题剥离: %q", chd.Description)
	}
	if !strings.Contains(chd.Description, "凡人修仙传") || !LooksTruncatedSubtitle(chd.Description) {
		t.Fatalf("彩虹岛副标题异常: %q", chd.Description)
	}
}

func TestSpiderRegistry_FetchDetailSubtitleAndCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.Header.Get("Cookie") != "c_secure_uid=1" {
			http.Error(w, "unauthorized", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`<html><body><table>
<tr><td class="rowhead">下载</td><td class="rowfollow">test.torrent</td></tr>
<tr><td class="rowhead">副标题</td><td class="rowfollow">凡人修仙传/凡人修仙传之慕兰之战/A Record of Mortal's Journey to Immortality | 第18集 | 4K | 类型:动画/奇幻/武侠</td></tr>
</table></body></html>`))
	}))
	defer srv.Close()

	reg := NewSpiderRegistry(srv.Client(), nil)
	tor := domain.TorrentInfo{
		PageURL:    srv.URL + "/details.php?id=565974",
		SiteCookie: "c_secure_uid=1",
	}

	sub1, err := reg.FetchDetailSubtitle(context.Background(), tor)
	if err != nil {
		t.Fatalf("FetchDetailSubtitle 首次失败: %v", err)
	}
	if !strings.Contains(sub1, "第18集") || !strings.Contains(sub1, "凡人修仙传") {
		t.Fatalf("详情页副标题提取异常: %q", sub1)
	}

	// 二次调用应直接命中缓存，不再请求站点
	sub2, err := reg.FetchDetailSubtitle(context.Background(), tor)
	if err != nil || sub2 != sub1 {
		t.Fatalf("缓存读取失败: sub2=%q err=%v", sub2, err)
	}
	if gotHits := atomic.LoadInt32(&hits); gotHits != 1 {
		t.Fatalf("期望详情页只请求 1 次（二次走缓存），实际请求 %d 次", gotHits)
	}
}

func TestHTMLSpider_SpringSundayAndU2PromoSubtitleDateCategory(t *testing.T) {
	// 1. 春天 springsunday.net：torrent-pro-free 促销 + 限时倒计时 + torrent-smalldescr 副标题（拒绝误抓 "中字"）+ 分类
	ssdSite := &ResolvedSite{
		Def: SiteDefinition{
			Name:   "春天",
			Domain: "springsunday.net",
			URL:    "https://springsunday.net/",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents > tbody > tr"},
				Fields: map[string]FieldConfig{
					"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
					"description": {Selector: "div.torrent-smalldescr span"},
					"labels":      {Selector: "div.torrent-smalldescr span.torrent-tag"},
					"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
					"size":        {Selector: "td:nth-child(5)"},
					"seeders":     {Selector: "td:nth-child(6)"},
					"leechers":    {Selector: "td:nth-child(7)"},
					"grabs":       {Selector: "td:nth-child(8)"},
				},
			},
		},
	}
	ssdHTML := `<html><body><table class="torrents"><tbody>
	<tr class="sticky_bg">
		<td class="rowfollow nowrap"><a href="?cat=501"><img alt="Movies(电影)" title="Movies(电影)" /></a></td>
		<td class="rowfollow"><table class="torrentname"><tr><td class="embedded">
			<div class="torrent-title">
				<a title="Beautiful.Creatures.2013.1080p.Blu-ray-CMCT" href="details.php?id=635205&amp;hit=1">Beautiful.Creatures.2013</a>
				<span class="torrent-pro-icon torrent-pro-free" title="免费">Free</span>
				<span>(限时<span title="2026-12-14 08:11:45">19时17分</span>)</span>
			</div>
			<div class="torrent-smalldescr">
				<a href="/torrents.php?subtitlezh=1"><span class="torrent-tag torrent-subtitlezh"><span title="中文字幕">中字</span></span></a>
				<span title="美丽生灵 Beautiful Creatures (2013) 港版原盘">美丽生灵 Beautiful Creatures (2013) 港版原盘</span>
			</div>
		</td><td><a href="download.php?id=635205">dl</a></td></tr></table></td>
		<td>0</td><td><span title="2026-12-13 10:00:00">2时</span></td><td>15.2 GB</td><td>88</td><td>2</td><td>100</td>
	</tr>
	</tbody></table></body></html>`

	ssdSpider := NewHTMLSpider(ssdSite, nil, nil)
	ssdItems, err := ssdSpider.ParseHTML(ssdHTML, false)
	if err != nil || len(ssdItems) != 1 {
		t.Fatalf("春天解析失败: len=%d err=%v", len(ssdItems), err)
	}
	ssd := ssdItems[0]
	if ssd.DownloadVolumeFactor != 0 || ssd.Freeleech != "免费" {
		t.Fatalf("春天 Free 促销未识别: dl=%v label=%q", ssd.DownloadVolumeFactor, ssd.Freeleech)
	}
	if ssd.FreeDateDiff != "19时17分" {
		t.Fatalf("春天促销限时未识别: %q", ssd.FreeDateDiff)
	}
	if !strings.Contains(ssd.Description, "美丽生灵") || ssd.Description == "中字" {
		t.Fatalf("春天副标题抓错: %q", ssd.Description)
	}
	if ssd.Category != "Movies(电影)" {
		t.Fatalf("春天分类未提取: %q", ssd.Category)
	}

	// 2. 幼儿园 u2.dmhy.org：span.halfdown 50% + <time title="2026-12-13 12:01:30"> 带 &shy; 清洗 + BDRip 分类
	u2Site := &ResolvedSite{
		Def: SiteDefinition{
			Name:   "幼儿园",
			Domain: "u2.dmhy.org",
			URL:    "https://u2.dmhy.org/",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents > tbody > tr"},
				Fields: map[string]FieldConfig{
					"title":      {Selector: "table.torrentname a[href*='details.php']"},
					"details":    {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":   {Selector: "a[href*='download.php']", Attribute: "href"},
					"date_added": {Selector: "td:nth-child(4)"},
					"size":       {Selector: "td:nth-child(5)"},
					"seeders":    {Selector: "td:nth-child(6)"},
					"leechers":   {Selector: "td:nth-child(7)"},
					"grabs":      {Selector: "td:nth-child(8)"},
				},
			},
		},
	}
	u2HTML := `<html><body><table class="torrents"><tbody>
	<tr>
		<td class="rowfollow nowrap"><a href="?cat=12">BDRip</a></td>
		<td class="rowfollow"><table class="torrentname">
			<tr><td class="embedded"><a href="details.php?id=66869">[乌鸦不择主][BDRip][1920x1080]</a></td><td><a href="download.php?id=66869">dl</a></td></tr>
			<tr><td class="embedded"><b>[<span class="halfdown">50%</span>]</b></td><td>7.75</td></tr>
		</table></td>
		<td>1</td>
		<td class="rowfollow nowrap"><time title="2026-12-13 12:01:30">52&shy;分钟<br />41&shy;秒</time></td>
		<td class="rowfollow">41.713<br />GiB</td>
		<td>38</td><td>6</td><td>41</td>
	</tr>
	</tbody></table></body></html>`

	u2Spider := NewHTMLSpider(u2Site, nil, nil)
	u2Items, err := u2Spider.ParseHTML(u2HTML, false)
	if err != nil || len(u2Items) != 1 {
		t.Fatalf("U2 解析失败: len=%d err=%v", len(u2Items), err)
	}
	u2 := u2Items[0]
	if u2.DownloadVolumeFactor != 0.5 || u2.Freeleech != "50%" {
		t.Fatalf("U2 50%% 促销未识别: dl=%v label=%q", u2.DownloadVolumeFactor, u2.Freeleech)
	}
	if u2.PubDate != "2026-12-13 12:01:30" {
		t.Fatalf("U2 标准时间未从 <time title> 恢复: %q", u2.PubDate)
	}
	if strings.Contains(u2.DateElapsed, "\u00ad") {
		t.Fatalf("U2 相对时间仍含软连字符: %q", u2.DateElapsed)
	}
	if u2.Category != "BDRip" {
		t.Fatalf("U2 分类未提取: %q", u2.Category)
	}
}

func TestHTMLSpider_PtchdbitsTagsAndHRBadgeExtraction(t *testing.T) {
	// 贴合彩虹岛（ptchdbits.co）真实列表 DOM：
	// font.subtitle 内嵌 div[style] > div.tag（官方/中字/限转）+ 真实副标题 + div.circle > div.circle-text（h3/h5）
	chdHTML := `<html><body><table class="torrents"><tbody>
	<tr>
		<td class="rowfollow"><a href="?cat=401"><img alt="Movies" title="Movies"/></a></td>
		<td class="rowfollow">
			<table class="torrentname"><tr><td class="embedded">
				<a title="The.Long.Walk.2025.2160p.WEB-DL.H265.HDR.DDP5.1-CHDWEB" href="details.php?id=601001"><b>The.Long.Walk.2025.2160p.WEB-DL.H265.HDR.DDP5.1-CHDWEB</b></a>
				<br/>
				<font class="subtitle">
					<div style="display:inline-flex;gap:4px;">
						<div class="tag tag-gf">官方</div>
						<div class="tag tag-zz">中字</div>
						<div class="tag tag-xz">限转</div>
					</div>
					漫漫长路 / 大竞走 / 2025 惊悚科幻 4K 中文字幕
					<div class="circle"><div class="circle-text">h3</div></div>
				</font>
			</td></tr></table>
		</td>
		<td>0</td><td><span title="2026-12-16 20:00:00">1时</span></td><td>12.4 GB</td><td>52</td><td>3</td><td>140</td>
	</tr>
	<tr>
		<td class="rowfollow"><a href="?cat=402"><img alt="TV Series" title="TV Series"/></a></td>
		<td class="rowfollow">
			<table class="torrentname"><tr><td class="embedded">
				<a title="Severance.S02.2025.2160p.ATVP.WEB-DL.H265.DV-CHDWEB" href="details.php?id=601002"><b>Severance.S02.2025.2160p.ATVP.WEB-DL.H265.DV-CHDWEB</b></a>
				<br/>
				<font class="subtitle">
					<div style="display:inline-flex;">
						<div class="tag">官方</div>
						<div class="tag">中字</div>
						<div class="tag">限转</div>
					</div>
					人生切割术 第二季 全10集 杜比视界
					<div class="circle"><div class="circle-text">h5</div></div>
				</font>
			</td></tr></table>
		</td>
		<td>0</td><td><span title="2026-12-16 19:00:00">2时</span></td><td>42.8 GB</td><td>91</td><td>5</td><td>320</td>
	</tr>
	</tbody></table></body></html>`

	cases := []struct {
		name       string
		descField  FieldConfig
		labelField *FieldConfig
	}{
		{
			name:      "default_NexusPhp_without_remove",
			descField: FieldConfig{Selector: "table.torrentname td.embedded"},
		},
		{
			name:      "explicit_font_subtitle_with_remove_div",
			descField: FieldConfig{Selector: "table.torrentname font.subtitle", Remove: "div"},
		},
		{
			name:      "explicit_font_subtitle_without_remove",
			descField: FieldConfig{Selector: "table.torrentname font.subtitle"},
		},
	}

	wantDescs := []string{
		"漫漫长路 / 大竞走 / 2025 惊悚科幻 4K 中文字幕",
		"人生切割术 第二季 全10集 杜比视界",
	}
	wantLabels := []string{"官方", "中字", "限转"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]FieldConfig{
				"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
				"description": tc.descField,
				"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
				"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
				"size":        {Selector: "td:nth-child(5)"},
				"seeders":     {Selector: "td:nth-child(6)"},
				"leechers":    {Selector: "td:nth-child(7)"},
				"grabs":       {Selector: "td:nth-child(8)"},
				"hr":          {Selector: "img.hitandrun, span.hitandrun, img[title*='H&R']"},
			}
			if tc.labelField != nil {
				fields["labels"] = *tc.labelField
			}
			site := &ResolvedSite{
				Def: SiteDefinition{
					Name:   "彩虹岛",
					Domain: "ptchdbits.co",
					URL:    "https://ptchdbits.co/",
					Torrents: &TorrentsConfig{
						List:   ListSelectorConfig{Selector: "table.torrents > tbody > tr:has(table.torrentname)"},
						Fields: fields,
					},
				},
			}
			sp := NewHTMLSpider(site, nil, nil)
			items, err := sp.ParseHTML(chdHTML, false)
			if err != nil {
				t.Fatalf("ParseHTML 失败: %v", err)
			}
			if len(items) != 2 {
				t.Fatalf("期望 2 条种子，实际 %d", len(items))
			}

			for i, it := range items {
				if it.Description != wantDescs[i] {
					t.Fatalf("row[%d] 副标题不干净: got=%q want=%q", i, it.Description, wantDescs[i])
				}
				for _, bad := range []string{"官方", "中字", "限转", "h3", "h5"} {
					if strings.Contains(strings.ToLower(it.Description), bad) {
						t.Fatalf("row[%d] 副标题混入标签/HR %q: %q", i, bad, it.Description)
					}
				}
				if !reflect.DeepEqual(it.Labels, wantLabels) {
					t.Fatalf("row[%d] 标签提取异常: got=%v want=%v", i, it.Labels, wantLabels)
				}
				for _, lb := range it.Labels {
					low := strings.ToLower(lb)
					if low == "h3" || low == "h5" {
						t.Fatalf("row[%d] H&R 徽章不应混入 Labels: %v", i, it.Labels)
					}
				}
				if !it.HitAndRun {
					t.Fatalf("row[%d] 未识别 div.circle H&R 徽章: HitAndRun=%v", i, it.HitAndRun)
				}
			}
		})
	}
}

func TestFieldConfigRemove_SingleAndMultiSelectorNonDestructive(t *testing.T) {
	rawHTML := `<div class="row">
		<font class="subtitle">
			<div style="display:flex"><div class="tag">官方</div><div class="tag">中字</div></div>
			<span class="badge">限时</span>
			纯净副标题正文
			<a class="extra" href="#x">附加链接</a>
			<div class="circle"><div class="circle-text">h3</div></div>
		</font>
	</div>`
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		t.Fatalf("html.Parse 失败: %v", err)
	}
	row := queryFirstCSS(doc, "div.row")
	if row == nil {
		t.Fatal("未找到 div.row")
	}

	fields := map[string]FieldConfig{
		"desc_single": {Selector: "font.subtitle", Remove: "div"},
		"desc_multi":  {Selector: "font.subtitle", Remove: "div.tag, div.circle, span.badge, a.extra"},
		"tag_after":   {Selector: "font.subtitle div.tag"},
		"hr_after":    {Selector: "font.subtitle div.circle > div.circle-text"},
		"badge_after": {Selector: "font.subtitle span.badge"},
	}

	// 1. 单选择器 Remove="div" 仅剔除 div 子树，保留正文与 span/a
	gotSingle := normalizeInlineWhitespace(extractFieldValue(row, fields, "desc_single"))
	if strings.Contains(gotSingle, "官方") || strings.Contains(gotSingle, "中字") || strings.Contains(gotSingle, "h3") {
		t.Fatalf("单选择器 Remove=div 未剔除 div 子树: %q", gotSingle)
	}
	if !strings.Contains(gotSingle, "纯净副标题正文") || !strings.Contains(gotSingle, "限时") {
		t.Fatalf("单选择器 Remove=div 误删非 div 文本: %q", gotSingle)
	}

	// 2. 逗号分隔多选择器 Remove="div.tag, div.circle, span.badge, a.extra" 精准剥离全部噪声节点
	gotMulti := normalizeInlineWhitespace(extractFieldValue(row, fields, "desc_multi"))
	if gotMulti != "纯净副标题正文" {
		t.Fatalf("多选择器 Remove 结果异常: got=%q want=%q", gotMulti, "纯净副标题正文")
	}

	// 3. 验证原始 DOM 未被修改破坏，后续字段提取均仍可命中原节点
	if got := extractFieldValue(row, fields, "tag_after"); got != "官方" {
		t.Fatalf("Remove 破坏了原 DOM 中的 div.tag: got=%q", got)
	}
	if got := extractFieldValue(row, fields, "hr_after"); got != "h3" {
		t.Fatalf("Remove 破坏了原 DOM 中的 div.circle-text: got=%q", got)
	}
	if got := extractFieldValue(row, fields, "badge_after"); got != "限时" {
		t.Fatalf("Remove 破坏了原 DOM 中的 span.badge: got=%q", got)
	}
}

func TestHTMLSpider_HitAndRunNegativeNoFalsePositiveOnH265HDR(t *testing.T) {
	site := &ResolvedSite{
		Def: SiteDefinition{
			Name:   "彩虹岛",
			Domain: "ptchdbits.co",
			URL:    "https://ptchdbits.co/",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents > tbody > tr:has(table.torrentname)"},
				Fields: map[string]FieldConfig{
					"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
					"description": {Selector: "table.torrentname td.embedded"},
					"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
					"size":        {Selector: "td:nth-child(5)"},
					"seeders":     {Selector: "td:nth-child(6)"},
					"leechers":    {Selector: "td:nth-child(7)"},
					"grabs":       {Selector: "td:nth-child(8)"},
					"hr":          {Selector: "img.hitandrun, span.hitandrun, img[title*='H&R']"},
				},
			},
		},
	}

	// 标题、标签与副标题均含 H264 / H265 / HDR，但行内无任何 H&R 徽章（含普通非 H&R circle 数字）
	sampleHTML := `<html><body><table class="torrents"><tbody>
	<tr>
		<td class="rowfollow"><a href="?cat=401">Movies</a></td>
		<td class="rowfollow">
			<table class="torrentname"><tr><td class="embedded">
				<a title="Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HEVC.H265.HDR10+.TrueHD.Atmos-CHD" href="details.php?id=602001">
					<b>Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HEVC.H265.HDR10+.TrueHD.Atmos-CHD</b>
				</a>
				<br/>
				<font class="subtitle">
					<div style="display:inline-flex;">
						<div class="tag">官方</div>
						<div class="tag">HDR</div>
						<div class="tag">H265</div>
					</div>
					沙丘2 / 4K H265 HDR10+ 原盘压制 无HR考核
					<div class="circle"><div class="circle-text">H265</div></div>
				</font>
			</td></tr></table>
		</td>
		<td>0</td><td><span title="2026-12-16 18:00:00">3时</span></td><td>68.5 GB</td><td>120</td><td>8</td><td>500</td>
	</tr>
	</tbody></table></body></html>`

	sp := NewHTMLSpider(site, nil, nil)
	items, err := sp.ParseHTML(sampleHTML, false)
	if err != nil {
		t.Fatalf("ParseHTML 失败: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("期望 1 条种子，实际 %d", len(items))
	}
	if items[0].HitAndRun {
		t.Fatalf("标题/标签含 H265/HDR 但无 H&R 徽章时不应误判为 HitAndRun=true")
	}
	if !strings.Contains(items[0].Description, "沙丘2") {
		t.Fatalf("副标题异常: %q", items[0].Description)
	}
}
