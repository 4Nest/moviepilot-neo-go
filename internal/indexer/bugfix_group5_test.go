package indexer

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestBug183_RSS304CacheIsolatedBySiteAndCookie 验证同 RSS URL 不同站点/Cookie 收到 304 时绝不跨站点复用条目与站点身份。
func TestBug183_RSS304CacheIsolatedBySiteAndCookie(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel>
  <item><title>Shared.Movie.2026.1080p</title><link>https://example.test/1</link></item>
</channel></rss>`))
	}))
	defer srv.Close()

	rssURL := srv.URL + "/rss.xml?bug183=1"
	siteA := &ResolvedSite{
		Def: SiteDefinition{Name: "SiteA", Domain: "a.example.test", URL: "https://a.example.test"},
		Runtime: RuntimeSiteConfig{
			ID: 101, Name: "SiteA", Domain: "a.example.test", URL: "https://a.example.test",
			RSS: rssURL, Cookie: "uid=A; pass=secretA", UA: "Agent-A",
		},
	}
	siteB := &ResolvedSite{
		Def: SiteDefinition{Name: "SiteB", Domain: "b.example.test", URL: "https://b.example.test"},
		Runtime: RuntimeSiteConfig{
			ID: 102, Name: "SiteB", Domain: "b.example.test", URL: "https://b.example.test",
			RSS: rssURL, Cookie: "uid=B; pass=secretB", UA: "Agent-B",
		},
	}

	itemsA1, err := FetchSiteRSS(context.Background(), srv.Client(), siteA)
	if err != nil || len(itemsA1) != 1 || itemsA1[0].SiteID != 101 || itemsA1[0].SiteCookie != "uid=A; pass=secretA" {
		t.Fatalf("站点 A 首次拉取异常: err=%v items=%+v", err, itemsA1)
	}

	// 站点 B 首次拉取同 URL 不应命中站点 A 的条件缓存，且必须返回站点 B 自身身份与 Cookie
	itemsB, err := FetchSiteRSS(context.Background(), srv.Client(), siteB)
	if err != nil || len(itemsB) != 1 {
		t.Fatalf("站点 B 拉取失败: err=%v items=%+v", err, itemsB)
	}
	if itemsB[0].SiteID != 102 || itemsB[0].SiteName != "SiteB" || itemsB[0].SiteCookie != "uid=B; pass=secretB" {
		t.Fatalf("站点 B 被站点 A 缓存污染: %+v", itemsB[0])
	}
	if hits.Load() != 2 {
		t.Fatalf("站点 B 不应复用站点 A 缓存，期望请求上游 2 次，实际=%d", hits.Load())
	}

	// 站点 A 二次拉取命中自身 304 缓存
	itemsA2, err := FetchSiteRSS(context.Background(), srv.Client(), siteA)
	if err != nil || len(itemsA2) != 1 || itemsA2[0].SiteID != 101 {
		t.Fatalf("站点 A 304 复用失败: err=%v items=%+v", err, itemsA2)
	}
}

// TestBug111_FetchSiteRSSRejectsOversizedBody 验证超过 8MiB 的 RSS 响应返回 ErrRSSBodyTooLarge 而不是静默截断。
func TestBug111_FetchSiteRSSRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel>`))
		chunk := bytes.Repeat([]byte("<!--pad-->"), 1024)
		for written := 0; written <= maxRSSBodyBytes+1024; written += len(chunk) {
			_, _ = w.Write(chunk)
		}
		_, _ = w.Write([]byte(`<item><title>TailItem</title></item></channel></rss>`))
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Runtime: RuntimeSiteConfig{ID: 201, Name: "HugeRSS", Domain: "huge.test", RSS: srv.URL + "/huge.xml"},
	}
	_, err := FetchSiteRSS(context.Background(), srv.Client(), site)
	if !errors.Is(err, ErrRSSBodyTooLarge) {
		t.Fatalf("超 8MiB RSS 应返回 ErrRSSBodyTooLarge，实际 err=%v", err)
	}
}

// TestBug184_NormalizeRSSPubDateNamedTimezones 验证 EST/PST/JST/HKT 等命名时区缩写不再被当作 0 偏移。
func TestBug184_NormalizeRSSPubDateNamedTimezones(t *testing.T) {
	cases := []struct {
		name string
		in   string
		loc  *time.Location
		want string
	}{
		{"est_to_utc", "Mon, 02 Jan 2006 15:04:05 EST", time.UTC, "2006-01-02 20:04:05"},
		{"edt_to_utc", "Mon, 02 Jan 2006 15:04:05 EDT", time.UTC, "2006-01-02 19:04:05"},
		{"pst_to_utc", "Mon, 02 Jan 2006 15:04:05 PST", time.UTC, "2006-01-02 23:04:05"},
		{"jst_to_utc", "Mon, 02 Jan 2006 15:04:05 JST", time.UTC, "2006-01-02 06:04:05"},
		{"hkt_to_utc", "Mon, 02 Jan 2006 15:04:05 HKT", time.UTC, "2006-01-02 07:04:05"},
		{"gmt_to_utc", "Mon, 02 Jan 2006 15:04:05 GMT", time.UTC, "2006-01-02 15:04:05"},
		{"rfc1123z_with_paren_unchanged", "Mon, 02 Jan 2006 15:04:05 -0500 (EST)", time.UTC, "2006-01-02 20:04:05"},
		{"sql_with_est", "2026-01-02 15:04:05 EST", time.UTC, "2026-01-02 20:04:05"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeRSSPubDateInLocation(tc.in, tc.loc)
			if got != tc.want {
				t.Fatalf("NormalizeRSSPubDateInLocation(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBug185_SentinelDisabledDoesNotAlertOrPublishAndResetsOnToggle 验证哨兵关闭后不累计失败/不告警/不发布事件，切换状态重置计数。
func TestBug185_SentinelDisabledDoesNotAlertOrPublishAndResetsOnToggle(t *testing.T) {
	ev := &memEventPublisher{}
	s := NewSiteHealthSentinel(ev)
	s.Configure(false, 2, 5*time.Minute)

	ctx := context.Background()
	if s.RecordFailure(ctx, "demo.test", "err1", false) {
		t.Fatalf("disabled 时第 1 次失败不应告警")
	}
	if s.RecordFailure(ctx, "demo.test", "err2", false) {
		t.Fatalf("disabled 时第 2 次失败不应告警")
	}
	if s.RecordFailure(ctx, "demo.test", "auth", true) {
		t.Fatalf("disabled 时鉴权失败也不应告警")
	}
	if len(ev.events) != 0 {
		t.Fatalf("disabled 时不应发布任何熔断事件，实际=%d", len(ev.events))
	}
	if st := s.GetStatus("demo.test"); st.ConsecutiveFails != 0 || st.CircuitOpen {
		t.Fatalf("disabled 时不应累计失败计数或打开熔断: %+v", st)
	}

	// 开启哨兵后应从 0 开始计次；先失败 1 次，再关闭重新开启，计数必须被重置
	s.Configure(true, 2, 5*time.Minute)
	if s.RecordFailure(ctx, "demo.test", "e1", false) {
		t.Fatalf("第 1 次失败未达阈值不应告警")
	}
	s.Configure(false, 2, 5*time.Minute)
	s.Configure(true, 2, 5*time.Minute)
	if s.RecordFailure(ctx, "demo.test", "e1-after-reset", false) {
		t.Fatalf("切换开关重置后第 1 次失败不应告警")
	}
	if !s.RecordFailure(ctx, "demo.test", "e2-after-reset", false) {
		t.Fatalf("达到阈值第 2 次失败应触发告警")
	}
	if len(ev.events) != 1 || !strings.Contains(string(ev.events[0].Type), "site") {
		t.Fatalf("期望发布 1 次熔断事件，实际=%+v", ev.events)
	}
}
