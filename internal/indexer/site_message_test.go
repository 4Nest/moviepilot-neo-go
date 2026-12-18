package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseNexusPHPUnreadMessagesHTML_FiltersReadRows(t *testing.T) {
	rawHTML := `
	<html><body>
	<table>
	  <tr><th>状态</th><th>标题</th><th>发件人</th><th>时间</th></tr>
	  <tr>
	    <td><img class="unreadpm" src="pic/trans.gif" alt="Unread" title="未读" /></td>
	    <td><a href="messages.php?action=viewmessage&amp;id=1001&amp;passkey=secret123"><b>H&amp;R 警告通知</b></a></td>
	    <td><a href="userdetails.php?id=0">系统</a></td>
	    <td><span title="2026-12-18 19:30:00">10分钟前</span></td>
	  </tr>
	  <tr>
	    <td><img class="readpm" src="pic/trans.gif" alt="Read" title="已读" /></td>
	    <td><a href="messages.php?action=viewmessage&amp;id=1000">旧的已读欢迎信</a></td>
	    <td><a href="userdetails.php?id=0">系统</a></td>
	    <td><span title="2026-10-01 08:00:00">2个月前</span></td>
	  </tr>
	</table>
	</body></html>`

	msgs := ParseNexusPHPUnreadMessagesHTML([]byte(rawHTML), "https://demo.example.org", "demo.example.org", "示例站", false)
	if len(msgs) != 1 {
		t.Fatalf("应仅提取 1 条未读站内信，实际 %d: %+v", len(msgs), msgs)
	}
	if msgs[0].ID != "1001" {
		t.Fatalf("ID 应为 1001，实际 %q", msgs[0].ID)
	}
	if msgs[0].Title != "H&R 警告通知" {
		t.Fatalf("标题解析异常: %q", msgs[0].Title)
	}
	if msgs[0].Sender != "系统" {
		t.Fatalf("发件人解析异常: %q", msgs[0].Sender)
	}
	if msgs[0].Time != "2026-12-18 19:30:00" {
		t.Fatalf("时间解析异常: %q", msgs[0].Time)
	}
	if strings.Contains(msgs[0].URL, "secret123") {
		t.Fatalf("URL 未脱敏 passkey: %q", msgs[0].URL)
	}
}

func TestFetchUnreadMessagesAndDetail_NexusPHPAndSSRFGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmailbox":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`
				<table>
					<tr>
						<td><img class="unreadpm" title="未读" /></td>
						<td><a href="messages.php?action=viewmessage&amp;id=2026"><b>考核提醒</b></a></td>
						<td>系统</td>
						<td>2026-12-18 20:00:00</td>
					</tr>
				</table>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmessage":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`
				<html><body>
				<table><tr><td class="text">请在 [b]7天内[/b] 完成做种考核。<br/>详情访问 https://demo.example.org/test?token=mysecret&amp;a=1</td></tr></table>
				<form><textarea>回复框内容不应被提取</textarea></form>
				</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := NewUserDataEngine(srv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Schema: "NexusPhp",
		},
		Runtime: RuntimeSiteConfig{
			Name:   "测试站",
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Cookie: "c_secure_uid=123",
		},
	}

	res, err := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchUnreadMessages 失败: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != "2026" {
		t.Fatalf("未读列表结果异常: %+v", res)
	}

	detail, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, res.Messages[0])
	if err != nil {
		t.Fatalf("FetchMessageDetail 失败: %v", err)
	}
	if !strings.Contains(detail, "请在 7天内 完成做种考核") {
		t.Fatalf("正文未正确剥离 BBCode: %q", detail)
	}
	if strings.Contains(detail, "mysecret") {
		t.Fatalf("正文未脱敏 token: %q", detail)
	}
	if strings.Contains(detail, "回复框内容") {
		t.Fatalf("正文不应混入回复表单: %q", detail)
	}

	// 同源护栏验证：跨站详情 URL 必须被拒绝
	badMsg := res.Messages[0]
	badMsg.URL = "https://evil.invalid/messages.php?action=viewmessage&id=1"
	if _, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, badMsg); err == nil {
		t.Fatalf("跨站详情链接应被同源护栏拒绝")
	}
}

func TestFetchUnreadMessages_MTeamJSONAndAuthFail(t *testing.T) {
	var mode string // "", "msg_denied_profile_ok", "all_auth_fail"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/member/profile":
			if mode == "all_auth_fail" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "data": map[string]any{"id": "1"}})
			return
		case "/api/msg/search":
			if mode == "msg_denied_profile_ok" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "data": nil, "message": "Access Denied"})
				return
			}
			if mode == "all_auth_fail" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "0",
			"data": map[string]any{
				"data": []map[string]any{
					{
						"id":          "901",
						"title":       "魔力奖励发放",
						"context":     "恭喜获得 [b]500[/b] 魔力",
						"createdDate": "2026-12-18 19:50:00",
						"sender":      "0",
						"unread":      true,
					},
					{
						"id":     "900",
						"title":  "已读历史消息",
						"unread": false,
					},
				},
			},
		})
	}))
	defer srv.Close()

	eng := NewUserDataEngine(srv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "m-team.example",
			URL:    srv.URL,
			APIURL: srv.URL + "/api",
			Schema: "MTorrent",
		},
		Runtime: RuntimeSiteConfig{
			Name:   "MTeam测试",
			Domain: "m-team.example",
			URL:    srv.URL,
			APIKey: "fake-api-key",
		},
	}

	res, err := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("M-Team FetchUnreadMessages 失败: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != "901" || res.Messages[0].Sender != "系统" {
		t.Fatalf("M-Team 解析结果异常: %+v", res.Messages)
	}
	if !strings.Contains(res.Messages[0].Content, "500 魔力") {
		t.Fatalf("M-Team 正文提取异常: %q", res.Messages[0].Content)
	}

	// API Key 有效但无 /msg/search 权限：应标 Unsupported，绝不触发 AuthFailed 误熔断
	mode = "msg_denied_profile_ok"
	resDenied, errDenied := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if errDenied != nil || resDenied == nil || !resDenied.Unsupported || resDenied.AuthFailed {
		t.Fatalf("M-Team API Key 正常但无站内信权限应跳过而非报 AuthFailed: res=%+v err=%v", resDenied, errDenied)
	}

	// profile 与 msg 均返回 401：真正凭据失效
	mode = "all_auth_fail"
	res2, err2 := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err2 == nil || res2 == nil || !res2.AuthFailed {
		t.Fatalf("HTTP 401 应返回 AuthFailed=true，实际 res=%+v err=%v", res2, err2)
	}
}

func TestUserDataParser_InboxTotalVsUnreadCount(t *testing.T) {
	eng := NewUserDataEngine(nil)
	zeroHTML := `<div id="info_block"><a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 41 (0 新)</div>`
	ud0, err := eng.ParsePayload("NexusPhp", []byte(zeroHTML), nil)
	if err != nil || ud0.MessageUnread != 0 {
		t.Fatalf("41 (0 新) 不应将总短讯 41 误判为未读，实际 %d err=%v", ud0.MessageUnread, err)
	}

	threeHTML := `<div id="info_block"><a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (有新短讯)" /></a> 41 (3 新)</div>`
	ud3, err := eng.ParsePayload("NexusPhp", []byte(threeHTML), nil)
	if err != nil || ud3.MessageUnread != 3 {
		t.Fatalf("41 (3 新) 应精准解析为 3 条未读，实际 %d err=%v", ud3.MessageUnread, err)
	}
}

type captureEventPub struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (c *captureEventPub) Publish(_ context.Context, ev domain.EventType, _ any) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *captureEventPub) DispatchChain(_ context.Context, ev domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: ev, Payload: payload}}, nil
}

func TestSentinel_PublishesRecoveredOnlyAfterAlerted(t *testing.T) {
	pub := &captureEventPub{}
	s := NewSiteHealthSentinel(pub)

	// 从未触发告警时 RecordSuccess 不发布恢复事件
	s.RecordSuccess("healthy.example.org")
	if len(pub.events) != 0 {
		t.Fatalf("健康站点 RecordSuccess 不应发事件，实际 %v", pub.events)
	}

	// 触发鉴权熔断告警 -> 再恢复应依次产生 tripped + recovered
	s.RecordFailure(context.Background(), "broken.example.org", "HTTP 403", true)
	s.RecordSuccess("broken.example.org")
	if len(pub.events) != 2 || pub.events[0] != domain.EventSiteHealthTripped || pub.events[1] != domain.EventSiteHealthRecovered {
		t.Fatalf("事件序列不符预期: %v", pub.events)
	}
}
