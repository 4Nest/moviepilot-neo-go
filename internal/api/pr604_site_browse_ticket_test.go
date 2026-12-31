package api

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestPR604_DownloadTicketSiteBoundAndExpiry(t *testing.T) {
	a := &pluginSiteAdapter{}
	token := a.issueSiteBrowseDownloadTicket(7, "https://site.example/download.php?id=42&passkey=secret-passkey")
	if token == "" {
		t.Fatal("应签发下载票据")
	}
	if got, ok := a.ResolveSiteBrowseDownloadTicket(token, 7); !ok || got == "" {
		t.Fatalf("同站票据应解析成功，got=%q ok=%v", got, ok)
	}
	if _, ok := a.ResolveSiteBrowseDownloadTicket(token, 8); ok {
		t.Fatal("票据必须绑定站点，跨站解析应失败")
	}
	if _, ok := a.ResolveSiteBrowseDownloadTicket("not-issued", 7); ok {
		t.Fatal("未签发票据应解析失败")
	}

	a.ticketMu.Lock()
	entry := a.tickets[token]
	entry.expiresAt = time.Now().Add(-time.Second)
	a.tickets[token] = entry
	a.ticketMu.Unlock()
	if _, ok := a.ResolveSiteBrowseDownloadTicket(token, 7); ok {
		t.Fatal("过期票据应解析失败")
	}
}

func TestPR604_DownloadTicketEvictionKeepsActive(t *testing.T) {
	a := &pluginSiteAdapter{}
	base := time.Now()
	a.tickets = make(map[string]siteBrowseDownloadTicket, 2048)
	for i := 0; i < 2048; i++ {
		a.tickets[fmt.Sprintf("t%04d", i)] = siteBrowseDownloadTicket{
			siteID:    1,
			url:       "https://site.example/download.php?id=1",
			expiresAt: base.Add(time.Duration(i+1) * time.Minute),
		}
	}
	token := a.issueSiteBrowseDownloadTicket(1, "https://site.example/download.php?id=99")
	if token == "" {
		t.Fatal("满额驱逐后仍应成功签发新票据")
	}
	a.ticketMu.Lock()
	defer a.ticketMu.Unlock()
	if len(a.tickets) != 2048 {
		t.Fatalf("驱逐后票据总量应保持 2048，实际 %d", len(a.tickets))
	}
	if _, ok := a.tickets["t0000"]; ok {
		t.Fatal("应优先驱逐最早过期的票据")
	}
	if _, ok := a.tickets["t2047"]; !ok {
		t.Fatal("最近签发的活跃票据不应被清空")
	}
	if _, ok := a.tickets[token]; !ok {
		t.Fatal("新签发票据应存在")
	}
}

func TestPR604_SanitizeSiteBrowsePageURLStripsSignAndSecret(t *testing.T) {
	raw := "https://" + "u" + ":" + "p" + "@site.example/download.php?id=42&sign=abc&signature=def&secret=ghi&passkey=pp&token=tt&key=k&keep=yes"
	got := sanitizeSiteBrowsePageURL(raw)
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("sanitized URL invalid: %q", got)
	}
	if u.User != nil {
		t.Fatalf("userinfo 应被剥离: %q", got)
	}
	q := u.Query()
	for _, k := range []string{"sign", "signature", "secret", "passkey", "token", "key"} {
		if q.Get(k) != "" {
			t.Fatalf("敏感参数 %s 应被剥离: %q", k, got)
		}
	}
	if q.Get("id") != "42" || q.Get("keep") != "yes" {
		t.Fatalf("非敏感参数被误删: %q", got)
	}
}

func TestPR604_ExtractSiteBrowseTorrentIDBoundary(t *testing.T) {
	cases := []struct {
		name string
		t    domain.TorrentInfo
		want string
	}{
		{name: "download.php 末段不可作 ID", t: domain.TorrentInfo{Enclosure: "https://site.example/download.php?t=1&sign=s"}, want: ""},
		{name: "download 末段不可作 ID", t: domain.TorrentInfo{Enclosure: "https://site.example/download"}, want: ""},
		{name: "viewtopic.php 末段不可作 ID", t: domain.TorrentInfo{PageURL: "https://site.example/viewtopic.php"}, want: ""},
		{name: "details 查询 id 提取", t: domain.TorrentInfo{PageURL: "https://site.example/details.php?id=555"}, want: "555"},
		{name: "torrent 路径数字提取", t: domain.TorrentInfo{Enclosure: "https://site.example/torrent/98765"}, want: "98765"},
		{name: "torrent 文件扩展提取", t: domain.TorrentInfo{Enclosure: "https://site.example/dl/abc123.torrent"}, want: "abc123"},
	}
	for _, tc := range cases {
		if got := extractSiteBrowseTorrentID(tc.t); got != tc.want {
			t.Errorf("%s: extractSiteBrowseTorrentID = %q, want %q", tc.name, got, tc.want)
		}
	}
}
