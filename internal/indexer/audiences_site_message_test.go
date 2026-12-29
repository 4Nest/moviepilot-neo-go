package indexer

import (
	"strings"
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
