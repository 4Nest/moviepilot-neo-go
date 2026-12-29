package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAudiencesModernPMListDetailAndUnreadBadge(t *testing.T) {
	listHTML := `<!doctype html><html><body>
<table id="info_block"><tr><td>
  <a class="site-userbar__compact-tool site-userbar__compact-tool--has-unread" href="messages.php" title="收件箱 1033/1">
    <span class="site-userbar__compact-tool-badge site-userbar__compact-tool-badge--unread">1033/1</span>
  </a>
</td></tr></table>
<div class="pm-page">
  <form action="messages.php" method="post">
    <div class="pm-item-row is-unread">
      <div class="pm-item">
        <input class="pm-item__check" type="checkbox" name="messages[]" value="5335261">
        <span class="pm-item__status pm-item__status--unread" title="未读"></span>
        <a class="pm-item__subject" href="messages.php?action=viewmessage&amp;id=5335261">新评论</a>
        <span class="pm-item__user"><i class="fas fa-user" aria-hidden="true"></i>系统</span>
        <span class="pm-item__time">2026-12-29 08:33:08</span>
      </div>
      <div class="pm-item__preview">你发布的种子收到了新评论 Signal S02</div>
    </div>
    <div class="pm-item-row">
      <div class="pm-item">
        <input class="pm-item__check" type="checkbox" name="messages[]" value="5333987">
        <span class="pm-item__status pm-item__status--read" title="已读"></span>
        <a class="pm-item__subject" href="messages.php?action=viewmessage&amp;id=5333987">历史已读消息</a>
        <span class="pm-item__user"><i class="fas fa-user" aria-hidden="true"></i>系统</span>
        <span class="pm-item__time">2026-12-20 12:00:00</span>
      </div>
    </div>
  </form>
</div>
</body></html>`

	msgs := ParseNexusPHPUnreadMessagesHTML([]byte(listHTML), "https://audiences.me", "audiences.me", "观众", false)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 unread message, got %d: %+v", len(msgs), msgs)
	}
	m := msgs[0]
	if m.ID != "5335261" || m.Title != "新评论" || m.Sender != "系统" || m.Time != "2026-12-29 08:33:08" {
		t.Fatalf("unexpected parsed modern PM: %+v", m)
	}
	if m.URL != "https://audiences.me/messages.php?action=viewmessage&id=5335261" {
		t.Fatalf("unexpected message URL: %q", m.URL)
	}

	detailHTML := `<!doctype html><html><body>
<div class="pm-page">
  <div class="pm-hero">
    <div class="pm-hero__text"><h1 class="pm-hero__title">新评论</h1><p class="pm-hero__sub">自 系统</p></div>
  </div>
  <nav class="pm-nav"><a class="pm-nav__tab is-active" href="messages.php">收件箱</a></nav>
  <article class="pm-view">
    <header class="pm-view__head"><div class="pm-view__meta">2026-12-29 08:33:08</div></header>
    <div class="pm-view__body">你发布的种子收到了新评论 Signal S02.<br/>评论者：tester<br/>评论内容：感谢压制分享！</div>
    <footer class="pm-view__foot"><a class="pm-btn pm-btn--danger" href="messages.php?action=deletemessage&id=5335261">删除</a></footer>
  </article>
</div>
</body></html>`

	detail := ExtractNexusPHPMessageDetail([]byte(detailHTML))
	if !strings.Contains(detail, "你发布的种子收到了新评论 Signal S02.") || !strings.Contains(detail, "感谢压制分享！") {
		t.Fatalf("unexpected extracted detail body: %q", detail)
	}
	if strings.Contains(detail, "收件箱") || strings.Contains(detail, "删除") {
		t.Fatalf("detail body leaked nav/footer noise: %q", detail)
	}

	// 验证顶部用户栏 1033/1 格式未读数解析
	parser := &htmlUserDataParser{schemaName: "NexusAudiences"}
	ud, err := parser.ParseHTMLOrJSON([]byte(listHTML), &ResolvedSite{
		Def: SiteDefinition{Domain: "audiences.me", Name: "观众"},
	})
	if err != nil {
		t.Fatalf("ParseHTMLOrJSON failed: %v", err)
	}
	if ud.MessageUnread != 1 {
		t.Fatalf("MessageUnread = %d, want 1", ud.MessageUnread)
	}
}

func TestFetchMessageDetailEnrichesCommentContent(t *testing.T) {
	var detailsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("id") == "5335261":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body>
<article class="pm-view">
  <div class="pm-view__body">你发布的种子收到了新评论 &nbsp;<a class="faqlink" href="/details.php?id=764966"> Signal S02 2026 1080p AMZN WEB-DL H264 DDP2.0-BiVerse@ADWeb</a>.</div>
</article></body></html>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("id") == "5335262":
			// 非评论普通系统通知，不应请求 details.php
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body>
<article class="pm-view">
  <div class="pm-view__body">你的邮箱地址已变更，参考 <a href="/details.php?id=764966">链接</a></div>
</article></body></html>`))
		case r.URL.Path == "/details.php" && r.URL.Query().Get("id") == "764966":
			detailsHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body>
<div class="torrent-comments-list">
  <div class="forum-post-shell torrent-comment-shell" id="22870">
    <div class="forum-post-head torrent-comment-head">
      <a href="userdetails.php?id=1001"><b>OldUser</b></a>
      <span class="forum-post-head__time torrent-comment-head__time">2026-12-28 10:00:00</span>
    </div>
    <table class="main forum-post-card"><tr><td class="torrent-comment-body"><div class="torrent-comment-body__content">旧评论不应被误选</div></td></tr></table>
  </div>
  <div class="forum-post-shell torrent-comment-shell" id="22875">
    <div class="forum-post-head torrent-comment-head">
      <i class="anon-name">匿名</i>
      <span class="anon-admin-reveal"><a href="userdetails.php?id=29716"><b>RealAdminHidden</b></a></span>
      <span class="forum-post-head__time torrent-comment-head__time">2026-12-29 08:33:08</span>
    </div>
    <table class="main forum-post-card"><tr><td class="torrent-comment-body"><div class="torrent-comment-body__content">神速，感谢~</div></td></tr></table>
  </div>
</div></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "127.0.0.1",
			Name:   "观众",
			URL:    srv.URL,
			Schema: "NexusAudiences",
		},
	}

	// 1. 新评论站内信：按时间戳精确命中 #22875，隐藏 anon-admin-reveal，拼出评论者与评论内容
	commentDetail, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, SiteMessage{
		ID:     "5335261",
		Title:  "新评论",
		Time:   "2026-12-29 08:33:08",
		SentAt: parseSiteMessageTime("2026-12-29 08:33:08"),
		URL:    srv.URL + "/messages.php?action=viewmessage&id=5335261",
	})
	if err != nil {
		t.Fatalf("FetchMessageDetail failed: %v", err)
	}
	for _, want := range []string{
		"你发布的种子收到了新评论 Signal S02 2026 1080p AMZN WEB-DL H264 DDP2.0-BiVerse@ADWeb.",
		"评论者：匿名",
		"评论内容：\n神速，感谢~",
	} {
		if !strings.Contains(commentDetail, want) {
			t.Fatalf("commentDetail missing %q:\n%s", want, commentDetail)
		}
	}
	if strings.Contains(commentDetail, "RealAdminHidden") || strings.Contains(commentDetail, "旧评论不应被误选") {
		t.Fatalf("commentDetail leaked hidden admin identity or wrong comment:\n%s", commentDetail)
	}
	if detailsHits.Load() != 1 {
		t.Fatalf("expected 1 details.php hit, got %d", detailsHits.Load())
	}

	// 2. 非评论站内信：不得发起额外 details.php 请求
	plainDetail, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, SiteMessage{
		ID:    "5335262",
		Title: "邮箱地址改变",
		URL:   srv.URL + "/messages.php?action=viewmessage&id=5335262",
	})
	if err != nil {
		t.Fatalf("FetchMessageDetail plain failed: %v", err)
	}
	if strings.Contains(plainDetail, "评论内容") {
		t.Fatalf("non-comment PM should not be enriched: %s", plainDetail)
	}
	if detailsHits.Load() != 1 {
		t.Fatalf("non-comment PM should not hit details.php, hits=%d", detailsHits.Load())
	}
}
