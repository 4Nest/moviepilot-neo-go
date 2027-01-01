package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue651_CustomBonusCurrencyAndInboxNoMisread(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "site-a.example.test", Name: "SiteA", Schema: "NexusPhp"},
		Runtime: RuntimeSiteConfig{ID: 101, Domain: "site-a.example.test", Name: "SiteA"},
	}

	t.Run("custom currency in color_bonus with variants", func(t *testing.T) {
		cases := []struct {
			name      string
			html      string
			wantBonus float64
		}{
			{
				name: "single quotes spaces around equals and mybonus link",
				html: `<html><body>
					<table id="info_block"><tr><td>
						欢迎回来, <a href="userdetails.php?id=10001"><b>demo_user</b></a>
						<font class = 'color_bonus'>星币 </font>[<a href="mybonus.php">使用</a>]: 50,754.9
						<a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 4 (0 新)
					</td></tr></table>
				</body></html>`,
				wantBonus: 50754.9,
			},
			{
				name: "multi class double quotes query param and chinese colon",
				html: `<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=10002"><b>demo_user_b</b></a>
						<span class="badge color_bonus primary">星尘</span>[<a href="./mybonus.php?tab=exchange&amp;src=bar">兑换</a>]：<b>77,447.1</b>
					</td></tr></table>
				</body></html>`,
				wantBonus: 77447.1,
			},
			{
				name: "skips color_bonus level and seeding bonus labels",
				html: `<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=10003"><b>demo_user_c</b></a>
						<span class="color_bonus">等级:</span> [<a href="classes.php#5">Elite User</a>]
						<font class="color_bonus">邀请</font>[<a href="invite.php">发送</a>]: 3
						<font class="color_bonus">做种积分</font>: 999,999.5
						<font class="color_bonus">云币</font>[<a href="/mybonus.php?do=use">使用</a>]: <a href="bonus.php?log=1">12,345.6</a>
					</td></tr></table>
				</body></html>`,
				wantBonus: 12345.6,
			},
			{
				name: "explicit zero custom bonus is parsed cleanly",
				html: `<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=10004"><b>demo_zero</b></a>
						<font class='color_bonus'>光珠 </font>[<a href="mybonus.php">使用</a>]: 0.0
					</td></tr></table>
				</body></html>`,
				wantBonus: 0,
			},
			{
				name: "numeric value inside mybonus anchor without colon",
				html: `<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=10006"><b>demo_anchor_num</b></a>
						<font class="color_bonus">月石</font> <a href="mybonus.php?tab=1"><b>24,680.5</b></a>
					</td></tr></table>
				</body></html>`,
				wantBonus: 24680.5,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ud, meta, err := eng.parsePayloadWithMeta("NexusPhp", []byte(tc.html), site, "")
				if err != nil {
					t.Fatalf("parsePayloadWithMeta failed: %v", err)
				}
				if !meta.bonusParsed {
					t.Fatalf("expected bonusParsed=true, got false (ud=%+v)", ud)
				}
				if ud.Bonus != tc.wantBonus {
					t.Fatalf("Bonus = %.2f, want %.2f", ud.Bonus, tc.wantBonus)
				}
			})
		}
	})

	t.Run("missing bonus must not misread inbox count or body text", func(t *testing.T) {
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=10005"><b>demo_no_bonus</b></a>
				上传量: 2.50 TB 下载量: 100.00 GB 分享率: 25.60
				<font class="color_bonus">做种积分</font>: 8,888.5
				<a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 4 (0 新)
			</td></tr></table>
			<div class="announcement">新手指引：积分 4 即可兑换体验券，Bonus 99 活动说明。</div>
		</body></html>`
		ud, meta, err := eng.parsePayloadWithMeta("NexusPhp", []byte(rawHTML), site, "")
		if err != nil {
			t.Fatalf("parsePayloadWithMeta failed: %v", err)
		}
		if meta.bonusParsed {
			t.Fatalf("expected bonusParsed=false when userbar has no bonus currency, got bonus=%.2f", ud.Bonus)
		}
		if ud.Bonus != 0 {
			t.Fatalf("must not misread inbox count 4 or body bonus, got Bonus=%.2f", ud.Bonus)
		}
		if ud.MessageUnread != 0 {
			t.Fatalf("expected MessageUnread=0 for 4 (0 新), got %d", ud.MessageUnread)
		}
	})
}

func TestIssue651_BonusZeroVsMissingDetailsFallback(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	t.Run("confirmed zero bonus on index does not trigger extra userdetails request", func(t *testing.T) {
		var detailHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=20001" class="PowerUser_Name"><b>zero_bonus_user</b></a>
						<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 0
						上传量: 100 GB 下载量: 10 GB
						加入日期: 2024-01-01
						<font class="color_active">当前活动:</font>
						<img class="arrowup" alt="Torrents seeding" title="当前做种" src="pic/trans.gif" />0
						<img class="arrowdown" alt="Torrents leeching" title="当前下载" src="pic/trans.gif" />0
					</td></tr></table>
				</body></html>`))
			case "/userdetails.php":
				detailHits.Add(1)
				_, _ = w.Write([]byte(`<table><tr><td>星币</td><td>999.9</td></tr></table>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "site-b.example.test", Name: "SiteB", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 102, Domain: "site-b.example.test", Name: "SiteB", URL: srv.URL, Cookie: "c=ok"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		if detailHits.Load() != 0 {
			t.Fatalf("confirmed zero bonus must not trigger extra userdetails request, got %d hits", detailHits.Load())
		}
		if ud.Bonus != 0 {
			t.Fatalf("expected Bonus=0, got %.2f", ud.Bonus)
		}
	})

	t.Run("missing bonus on index triggers userdetails and fills custom bonus", func(t *testing.T) {
		var detailHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=20002" class="EliteUser_Name"><b>missing_bonus_user</b></a>
						<font class="color_bonus">星尘</font>[<a href="mybonus.php">查看</a>]
						上传量: 500 GB 下载量: 50 GB
						<font class="color_active">当前活动:</font>
						<img class="arrowup" alt="Torrents seeding" title="当前做种" src="pic/trans.gif" />0
						<img class="arrowdown" alt="Torrents leeching" title="当前下载" src="pic/trans.gif" />0
					</td></tr></table>
				</body></html>`))
			case "/userdetails.php":
				detailHits.Add(1)
				_, _ = w.Write([]byte(`<html><body>
					<table id="info_block"><tr><td><a href="userdetails.php?id=20002"><b>missing_bonus_user</b></a></td></tr></table>
					<table>
						<tr><td class="rowhead">加入日期</td><td class="rowfollow">2023-05-06 10:20:30</td></tr>
						<tr><td class="rowhead">星尘</td><td class="rowfollow">68,420.5</td></tr>
					</table>
				</body></html>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "site-c.example.test", Name: "SiteC", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 103, Domain: "site-c.example.test", Name: "SiteC", URL: srv.URL, Cookie: "c=ok"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		if detailHits.Load() != 1 {
			t.Fatalf("expected exactly 1 userdetails fetch (reused for join_at + bonus), got %d", detailHits.Load())
		}
		if ud.Bonus != 68420.5 {
			t.Fatalf("expected Bonus=68420.5 from userdetails fallback, got %.2f", ud.Bonus)
		}
		if ud.JoinAt != "2023-05-06 10:20:30" {
			t.Fatalf("expected JoinAt populated, got %q", ud.JoinAt)
		}
	})
}

func TestIssue651_UsernameWithHashParamAndUserbarIsolation(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "site-d.example.test", Name: "SiteD", Schema: "NexusPhp"},
		Runtime: RuntimeSiteConfig{ID: 104, Domain: "site-d.example.test", Name: "SiteD"},
	}

	rawHTML := `<html><body>
		<div class="top-banner">
			今日之星: <a href="userdetails.php?id=1&amp;hash=top_hash" class="SysOp_Name"><b>other_uploader</b></a>
		</div>
		<table id="info_block"><tr><td>
			<a href="userdetails.php?id=30042&amp;hash=abc_999"><img src="avatar.png" alt="avatar" /></a>
			欢迎回来, <a href="https://site-d.example.test/userdetails.php?id=30042&amp;hash=demo_hash_token_01#profile" class='PowerUser_Name'><b><span>9876543210</span></b></a>
			<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 12,345.0
			上传量: 3.20 TB 下载量: 120.00 GB
		</td></tr></table>
		<table class="torrents">
			<tr><td><a href="userdetails.php?id=99999&amp;hash=row_hash"><b>torrent_author</b></a></td></tr>
		</table>
	</body></html>`

	ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), site)
	if err != nil {
		t.Fatalf("ParsePayload failed: %v", err)
	}
	if ud.UserID != "30042" {
		t.Fatalf("UserID must come from userbar (not top-banner id=1): got=%q want=%q", ud.UserID, "30042")
	}
	if ud.Username != "9876543210" {
		t.Fatalf("Username with &hash and nested tags mismatch: got=%q want=%q", ud.Username, "9876543210")
	}
	if ud.UserLevel != "Power User" {
		t.Fatalf("UserLevel from PowerUser_Name class mismatch: got=%q want=%q", ud.UserLevel, "Power User")
	}

	// 无引号 href 带 &hash 参数与单引号混用兼容
	unquotedHTML := `<html><body><table id="info_block"><tr><td>
		<a href=userdetails.php?id=30099&hash=raw_token class="EliteUser_Name"><b>demo_unquoted</b></a>
		上传量: 1 TB 下载量: 100 GB
	</td></tr></table></body></html>`
	ud2, err := eng.ParsePayload("NexusPhp", []byte(unquotedHTML), site)
	if err != nil {
		t.Fatalf("ParsePayload unquoted href failed: %v", err)
	}
	if ud2.UserID != "30099" || ud2.Username != "demo_unquoted" {
		t.Fatalf("unquoted href identity mismatch: uid=%q name=%q", ud2.UserID, ud2.Username)
	}
}

func TestIssue651_TransGifArrowSeedingAnnouncementGuardAndAjaxSummary(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	t.Run("trans.gif arrowup/arrowdown parsed and immune to announcement noise", func(t *testing.T) {
		eng := NewUserDataEngine(nil)
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=40001"><b>demo_seeder</b></a>
				<font class='color_bonus'>星币 </font>[<a href="mybonus.php">使用</a>]: 50,754.9
				上传量: 8.50 TB 下载量: 500.00 GB
				<font class='color_active'>当前活动:</font>
				<img class="arrowup" alt="Torrents seeding" title="当前做种" src="pic/trans.gif" />121
				<img class="arrowdown" alt="Torrents leeching" title="当前下载" src="pic/trans.gif" />3
			</td></tr></table>
			<div class="news">
				公告：做种积分增量：3000；积极做种 167 天可领做种奖励 500；要求做种时间 240 小时、做种体积 10 TB。
			</div>
		</body></html>`
		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), &ResolvedSite{Def: SiteDefinition{Domain: "site-e.example.test", Schema: "NexusPhp"}})
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if ud.Seeding != 121 || ud.Leeching != 3 {
			t.Fatalf("active counts mismatch: got seeding=%d leeching=%d, want 121/3", ud.Seeding, ud.Leeching)
		}
	})

	t.Run("zero active seeding in userbar is never overwritten by body text", func(t *testing.T) {
		eng := NewUserDataEngine(nil)
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=40002"><b>demo_idle</b></a>
				上传量: 1.00 TB 下载量: 100.00 GB 魔力值: 100
				<font class='color_active'>当前活动:</font>
				<img class="arrowup" alt="Torrents seeding" title="当前做种" src="pic/trans.gif" />0
				<img class="arrowdown" alt="Torrents leeching" title="当前下载" src="pic/trans.gif" />0
			</td></tr></table>
			<div class="news">全站公告：做种: 167，当前做种: 88，积极做种 300 天</div>
		</body></html>`
		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), &ResolvedSite{Def: SiteDefinition{Domain: "site-e.example.test", Schema: "NexusPhp"}})
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if ud.Seeding != 0 || ud.Leeching != 0 {
			t.Fatalf("zero seeding in userbar must not be overwritten by body text: seeding=%d leeching=%d", ud.Seeding, ud.Leeching)
		}
	})

	t.Run("body announcement keywords without userbar active counts do not misread", func(t *testing.T) {
		eng := NewUserDataEngine(nil)
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=40003"><b>demo_no_active</b></a>
				上传量: 1.00 TB 下载量: 100.00 GB 魔力值: 100
			</td></tr></table>
			<div class="news">
				活动规则：做种积分 3000，做种时间 100 小时，积极做种 167 天，做种奖励 500，做种体积 12.5 TB。
			</div>
		</body></html>`
		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), &ResolvedSite{Def: SiteDefinition{Domain: "site-e.example.test", Schema: "NexusPhp"}})
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if ud.Seeding != 0 {
			t.Fatalf("announcement noise must not produce fake seeding count, got %d", ud.Seeding)
		}
	})

	t.Run("ajax summary line parses total size and reconciles explicit total count", func(t *testing.T) {
		cases := []struct {
			name        string
			indexSeed   string
			ajaxBody    string
			wantSeeding int
			wantSize    int64
		}{
			{
				name:        "simplified chinese summary fills missing seeding count",
				indexSeed:   "",
				ajaxBody:    `<div><b>121 条记录 | 总大小：3.271 TB</b></div><table><tr><th>标题</th><th>大小</th></tr><tr><td>SinglePageRow</td><td>10 GB</td></tr></table>`,
				wantSeeding: 121,
				wantSize:    ParseFileSizeBytes("3.271 TB"),
			},
			{
				name:        "traditional chinese summary corrects mismatched count",
				indexSeed:   `<img class="arrowup" title="當前做種" src="pic/trans.gif" />80`,
				ajaxBody:    `<div>84 條記錄 | 總大小: 2.140 TiB</div><table><tr><th>標題</th><th>大小</th></tr><tr><td>Row1</td><td>20 GiB</td></tr></table>`,
				wantSeeding: 84,
				wantSize:    ParseFileSizeBytes("2.140 TiB"),
			},
			{
				name:        "english records total size summary",
				indexSeed:   `<img class="arrowup" alt="Torrents seeding" src="pic/trans.gif" />42`,
				ajaxBody:    `<p>42 records | Total Size: 512.50 GiB</p>`,
				wantSeeding: 42,
				wantSize:    ParseFileSizeBytes("512.50 GiB"),
			},
			{
				name:        "separate chinese total count header without ascii boundary",
				indexSeed:   "",
				ajaxBody:    `<div>共 84 条记录</div><div>总大小：2.140 TB</div><table><tr><th>标题</th><th>大小</th></tr><tr><td>Row1</td><td>10 GB</td></tr></table>`,
				wantSeeding: 84,
				wantSize:    ParseFileSizeBytes("2.140 TB"),
			},
			{
				name:        "chinese per-page hint must not overwrite index seeding count",
				indexSeed:   `<img class="arrowup" title="当前做种" src="pic/trans.gif" />95`,
				ajaxBody:    `<div>每页显示 20 条记录 | 总大小：1.500 TB</div><table><tr><th>标题</th><th>大小</th></tr><tr><td>Row1</td><td>10 GB</td></tr></table>`,
				wantSeeding: 95,
				wantSize:    ParseFileSizeBytes("1.500 TB"),
			},
			{
				name:        "english per-page hint must not overwrite index seeding count",
				indexSeed:   `<img class="arrowup" alt="Torrents seeding" src="pic/trans.gif" />64`,
				ajaxBody:    `<div>Showing 20 records per page</div><table><tr><th>Title</th><th>Size</th></tr><tr><td>Row1</td><td>10 GB</td></tr><tr><td>Row2</td><td>15 GB</td></tr></table>`,
				wantSeeding: 64,
				wantSize:    ParseFileSizeBytes("25 GB"),
			},
			{
				name:        "current-page total hint must not overwrite index seeding count",
				indexSeed:   `<img class="arrowup" title="当前做种" src="pic/trans.gif" />72`,
				ajaxBody:    `<div>本页共 20 条记录</div><table><tr><th>标题</th><th>大小</th></tr><tr><td>Row1</td><td>12 GB</td></tr></table>`,
				wantSeeding: 72,
				wantSize:    ParseFileSizeBytes("12 GB"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					switch r.URL.Path {
					case "/index.php":
						_, _ = fmt.Fprintf(w, `<html><body><table id="info_block"><tr><td>
							<a href="userdetails.php?id=40010"><b>demo_ajax</b></a>
							<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 5,000.0
							上传量: 5 TB 下载量: 100 GB %s
						</td></tr></table></body></html>`, tc.indexSeed)
					case "/userdetails.php":
						_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2022-02-02</td></tr></table>`))
					case "/getusertorrentlistajax.php":
						_, _ = w.Write([]byte(tc.ajaxBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				site := &ResolvedSite{
					Def:     SiteDefinition{Domain: "site-f.example.test", Schema: "NexusPhp", URL: srv.URL},
					Runtime: RuntimeSiteConfig{ID: 105, Domain: "site-f.example.test", URL: srv.URL, Cookie: "c=ok"},
				}
				ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
				if err != nil {
					t.Fatalf("FetchAndParseWithClient failed: %v", err)
				}
				if ud.Seeding != tc.wantSeeding {
					t.Fatalf("Seeding = %d, want %d", ud.Seeding, tc.wantSeeding)
				}
				if ud.SeedingSize != tc.wantSize || ud.SeedingSizeUnknown {
					t.Fatalf("SeedingSize = %d (unknown=%v), want %d", ud.SeedingSize, ud.SeedingSizeUnknown, tc.wantSize)
				}
			})
		}
	})

	t.Run("truncated single page ajax rows never overwrite seeding count", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<html><body><table id="info_block"><tr><td>
					<a href="userdetails.php?id=40011"><b>demo_trunc_count</b></a>
					魔力值: 100 上传量: 5 TB 下载量: 100 GB
					<img class="arrowup" title="当前做种" src="pic/trans.gif" />250
				</td></tr></table></body></html>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2022-02-02</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				// 模拟一直存在下一页触发分页上限截断，且无顶部总条数汇总行
				p, _ := strconv.Atoi(r.URL.Query().Get("page"))
				_, _ = fmt.Fprintf(w, `<table><tr><th>标题</th><th>大小</th></tr><tr><td>T-%d</td><td>10 GB</td></tr></table><a href="getusertorrentlistajax.php?userid=40011&type=seeding&page=%d">下一页</a>`, p, p+1)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "site-g.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 106, Domain: "site-g.example.test", URL: srv.URL, Cookie: "c=ok"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		if ud.Seeding != 250 {
			t.Fatalf("Seeding must remain 250 (not overwritten by single-page rows), got %d", ud.Seeding)
		}
		if ud.SeedingSize != 0 || !ud.SeedingSizeUnknown {
			t.Fatalf("truncated ajax must fail closed: size=%d unknown=%v", ud.SeedingSize, ud.SeedingSizeUnknown)
		}
	})
}

func TestIssue651_EmptyAjaxFallbackToStructuredSeedingListAndFailClosed(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	t.Run("empty ajax reuses userbar mytorrent=seeding link with pagination dedup and progress filter", func(t *testing.T) {
		var listRequests []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<html><body>
					<div class="site-userbar"
						data-uploader-label="demo_modern"
						data-uploader-badge="Power User"
						data-uploader-meta-primary="UID 50001"
						data-uploader-stats="[{&quot;label&quot;:&quot;上传量&quot;,&quot;value&quot;:&quot;10.00 TB&quot;,&quot;tone&quot;:&quot;uploaded&quot;},{&quot;label&quot;:&quot;下载量&quot;,&quot;value&quot;:&quot;1.00 TB&quot;,&quot;tone&quot;:&quot;downloaded&quot;},{&quot;label&quot;:&quot;星币&quot;,&quot;value&quot;:&quot;88,888.5&quot;,&quot;tone&quot;:&quot;bonus&quot;},{&quot;label&quot;:&quot;活跃&quot;,&quot;value&quot;:&quot;↑ 4 / ↓ 1&quot;,&quot;tone&quot;:&quot;active&quot;}]">
						<a href="/torrents.php?mytorrent=seeding&amp;custom=1">↑ 4</a>
					</div>
				</body></html>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2021-11-11</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				// HTTP 200 空响应体触发做种列表页回退
				w.WriteHeader(http.StatusOK)
			case "/torrents.php":
				listRequests = append(listRequests, r.URL.RequestURI())
				page := r.URL.Query().Get("page")
				switch page {
				case "", "0":
					_, _ = w.Write([]byte(`<html><body><table>
						<tr data-torrent-row="1" data-torrent-id="9001" data-size-bytes="1000000000" data-seeders="12" data-progress="100.00"></tr>
						<tr data-torrent-row="1" data-torrent-id="9002" data-size-bytes="2000000000" data-seeders="8" data-progress="100"></tr>
						<tr data-torrent-row="1" data-torrent-id="9003" data-size-bytes="500000000" data-seeders="3" data-progress="45.50"></tr>
					</table>
					<div class="pager">
						<a href="https://evil.example.net/torrents.php?mytorrent=seeding&amp;page=1">跨站诱饵</a>
						<a href="/torrents.php?mytorrent=seeding&amp;custom=1&amp;page=1">下一页</a>
					</div></body></html>`))
				case "1":
					_, _ = w.Write([]byte(`<html><body><table>
						<tr data-torrent-row="1" data-torrent-id="9002" data-size-bytes="2000000000" data-seeders="8" data-progress="100.00"></tr>
						<tr data-torrent-row="1" data-torrent-id="9004" data-size-bytes="3000000000" data-seeders="25"></tr>
						<tr data-torrent-row="1" data-torrent-id="9005" data-size-bytes="4000000000" data-seeders="5" data-progress="100.00%"></tr>
					</table>
					<div class="pager">
						<a href="/torrents.php?mytorrent=seeding&amp;custom=1&amp;page=0">上一页</a>
					</div></body></html>`))
				default:
					http.NotFound(w, r)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "site-h.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 107, Domain: "site-h.example.test", URL: srv.URL, Cookie: "c=ok"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		// 期望累加：9001(1e9) + 9002(2e9, 去重) + 9004(3e9, 无progress默认计入) + 9005(4e9) = 10,000,000,000；9003(45.50%)被排除
		const wantBytes int64 = 10000000000
		if ud.SeedingSize != wantBytes || ud.SeedingSizeUnknown {
			t.Fatalf("SeedingSize = %d (unknown=%v), want %d", ud.SeedingSize, ud.SeedingSizeUnknown, wantBytes)
		}
		if len(ud.SeedingInfo) != 4 {
			t.Fatalf("expected 4 deduplicated completed rows in SeedingInfo, got %d", len(ud.SeedingInfo))
		}
		if len(listRequests) != 2 || !strings.Contains(listRequests[0], "custom=1") || !strings.Contains(listRequests[1], "page=1") {
			t.Fatalf("expected userbar link reuse & pagination, got requests=%v", listRequests)
		}
	})

	t.Run("no userbar seeding link falls back to standard path and incremental paging until empty", func(t *testing.T) {
		var listRequests []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<html><body>
					<table id="info_block"><tr><td>
						<a href="userdetails.php?id=50002"><b>demo_fallback_std</b></a>
						魔力值: 200 上传量: 2 TB 下载量: 100 GB
						<a href="https://evil.example.net/torrents.php?mytorrent=seeding">cross-origin-ignored</a>
						<img class="arrowup" title="当前做种" src="pic/trans.gif" />3
					</td></tr></table>
				</body></html>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2023-01-01</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				// HTTP 200 但仅返回无关空白/占位符，触发回退
				_, _ = w.Write([]byte("   \n\t  "))
			case "/torrents.php":
				listRequests = append(listRequests, r.URL.RequestURI())
				if r.URL.Query().Get("mytorrent") != "seeding" {
					http.Error(w, "missing mytorrent=seeding", http.StatusBadRequest)
					return
				}
				switch r.URL.Query().Get("page") {
				case "0":
					_, _ = w.Write([]byte(`<table>
						<tr data-torrent-row="1" data-torrent-id="1" data-size-bytes="1500" data-progress="100.00"></tr>
						<tr data-torrent-row="1" data-torrent-id="2" data-size-bytes="2500" data-progress="100.00"></tr>
					</table>`))
				case "1":
					_, _ = w.Write([]byte(`<table>
						<tr data-torrent-row="1" data-torrent-id="3" data-size-bytes="3500" data-progress="100.00"></tr>
					</table>`))
				default:
					_, _ = w.Write([]byte(`<table></table>`))
				}
			}
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Domain: "site-i.example.test", Schema: "NexusPhp", URL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 108, Domain: "site-i.example.test", URL: srv.URL, Cookie: "c=ok"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		if ud.SeedingSize != 7500 || ud.SeedingSizeUnknown {
			t.Fatalf("SeedingSize = %d (unknown=%v), want 7500", ud.SeedingSize, ud.SeedingSizeUnknown)
		}
		if len(listRequests) < 2 || !strings.Contains(listRequests[0], "incldead=0") || !strings.Contains(listRequests[0], "spstate=0") {
			t.Fatalf("expected standard fallback query params, got %v", listRequests)
		}
	})

	t.Run("fail-closed on mid-page error unexpected page and max page limit", func(t *testing.T) {
		modes := []string{"mid_page_error", "unexpected_page", "max_page_exceeded"}
		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				var pageHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					switch r.URL.Path {
					case "/index.php":
						_, _ = w.Write([]byte(`<html><body>
							<table id="info_block"><tr><td>
								<a href="userdetails.php?id=50003"><b>demo_failclosed</b></a>
								魔力值: 200 上传量: 2 TB 下载量: 100 GB
								<img class="arrowup" title="当前做种" src="pic/trans.gif" />50
							</td></tr></table>
						</body></html>`))
					case "/userdetails.php":
						_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2023-01-01</td></tr></table>`))
					case "/getusertorrentlistajax.php":
						w.WriteHeader(http.StatusOK)
					case "/torrents.php":
						n := int(pageHits.Add(1))
						switch mode {
						case "mid_page_error":
							if r.URL.Query().Get("page") == "1" {
								http.Error(w, "gateway error", http.StatusBadGateway)
								return
							}
							_, _ = w.Write([]byte(`<table><tr data-torrent-row="1" data-torrent-id="10" data-size-bytes="999999" data-progress="100"></tr></table><a href="/torrents.php?mytorrent=seeding&amp;page=1">下一页</a>`))
						case "unexpected_page":
							// 返回无 data-torrent-row="1" 的普通全站种子列表，绝不可误累加
							_, _ = w.Write([]byte(`<table><tr><th>标题</th><th>大小</th></tr><tr><td>AllSiteTorrent</td><td>99.00 TB</td></tr></table>`))
						case "max_page_exceeded":
							_, _ = fmt.Fprintf(w, `<table><tr data-torrent-row="1" data-torrent-id="%d" data-size-bytes="100000" data-progress="100"></tr></table><a href="/torrents.php?mytorrent=seeding&amp;page=%d">下一页</a>`, n, n)
						}
					}
				}))
				defer srv.Close()

				site := &ResolvedSite{
					Def:     SiteDefinition{Domain: "site-j.example.test", Schema: "NexusPhp", URL: srv.URL},
					Runtime: RuntimeSiteConfig{ID: 109, Domain: "site-j.example.test", URL: srv.URL, Cookie: "c=ok"},
				}
				ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
				if err != nil {
					t.Fatalf("FetchAndParseWithClient failed: %v", err)
				}
				if ud.SeedingSize != 0 || !ud.SeedingSizeUnknown {
					t.Fatalf("mode=%s must fail closed (size=0, unknown=true), got size=%d unknown=%v", mode, ud.SeedingSize, ud.SeedingSizeUnknown)
				}
				if mode == "max_page_exceeded" && pageHits.Load() != nexusPHPMaxSeedingListPages {
					t.Fatalf("expected exactly %d list fetches before fail-closed cap, got %d", nexusPHPMaxSeedingListPages, pageHits.Load())
				}
			})
		}
	})
}
