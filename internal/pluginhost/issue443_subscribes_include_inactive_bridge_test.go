package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue443StubSubGW struct {
	issue392BasicSubscribeGW
	items []pluginsdk.SubscribeItem
}

func (g *issue443StubSubGW) ListSubscribes(_ context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	out := make([]pluginsdk.SubscribeItem, 0, len(g.items))
	for _, it := range g.items {
		if it.State != "N" && it.State != "R" && it.State != "H" {
			continue
		}
		if username != "" && it.Username != username {
			continue
		}
		out = append(out, it)
	}
	return out, nil
}

func (g *issue443StubSubGW) ListAllSubscribes(_ context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	out := make([]pluginsdk.SubscribeItem, 0, len(g.items))
	for _, it := range g.items {
		if username != "" && it.Username != username {
			continue
		}
		out = append(out, it)
	}
	return out, nil
}

func TestIssue443_HostBridgeSubscribesIncludeInactive(t *testing.T) {
	s1, s0, s2 := 1, 0, 2
	gw := &issue443StubSubGW{
		items: []pluginsdk.SubscribeItem{
			{ID: 1, Name: "新建订阅", Type: "电视剧", Season: &s1, State: "N", Username: "alice"},
			{ID: 2, Name: "运行订阅", Type: "电影", State: "R", Username: "alice"},
			{ID: 3, Name: "洗版待机订阅", Type: "电视剧", Season: &s2, State: "H", Username: "bob", BestVersion: true, HoldForBestVersion: true},
			{
				ID:          4,
				Name:        "暂停订阅",
				Type:        "电视剧",
				Season:      &s0,
				State:       "S",
				Username:    "alice",
				Backdrop:    "https://user:pass@example.com/bad.jpg?api_key=leak",
				Description: "安全描述\npasskey=secret123",
			},
			{ID: 5, Name: "待定订阅", Type: "电视剧", Season: &s1, State: "P", Username: "bob"},
		},
	}

	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: gw},
		[]string{pluginsdk.PermSubscribeRead},
		[]string{pluginsdk.PermSubscribeRead},
	)

	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	// 1. HostClient.ListSubscribes（默认不传 include_inactive）仅返回 N/R/H
	activeItems, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	if got := collectSubscribeStates(activeItems); !slices.Equal(got, []string{"N", "R", "H"}) {
		t.Fatalf("ListSubscribes states=%v, want [N R H]", got)
	}

	// 2. HostClient.ListAllSubscribes 携带 include_inactive=true 返回 N/R/H/S/P 且脱敏护栏生效
	allItems, err := cli.ListAllSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListAllSubscribes failed: %v", err)
	}
	if got := collectSubscribeStates(allItems); !slices.Equal(got, []string{"N", "R", "H", "S", "P"}) {
		t.Fatalf("ListAllSubscribes states=%v, want [N R H S P]", got)
	}
	if allItems[3].ID != 4 || allItems[3].State != "S" || allItems[3].Season == nil || *allItems[3].Season != 0 {
		t.Fatalf("暂停订阅字段异常: %+v", allItems[3])
	}
	if allItems[3].Backdrop != "" || allItems[3].Description != "安全描述" {
		t.Fatalf("include_inactive=true 返回项未执行脱敏护栏: backdrop=%q desc=%q", allItems[3].Backdrop, allItems[3].Description)
	}

	// 按 username 过滤
	aliceAll, err := cli.ListAllSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListAllSubscribes(alice) failed: %v", err)
	}
	if got := collectSubscribeStates(aliceAll); !slices.Equal(got, []string{"N", "R", "S"}) {
		t.Fatalf("ListAllSubscribes(alice) states=%v, want [N R S]", got)
	}

	// 3. 原始 HTTP 校验：false/0 同默认，true/1/大小写返回全态，非法值返回 400
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	doGet := func(rawPath string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://host"+rawPath, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", rawPath, err)
		}
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("Do(%s): %v", rawPath, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}

	for _, q := range []string{"/host/v1/subscribes", "/host/v1/subscribes?include_inactive=false", "/host/v1/subscribes?include_inactive=0", "/host/v1/subscribes?include_inactive=FALSE"} {
		code, body := doGet(q)
		if code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", q, code, string(body))
		}
		var out struct {
			Items []pluginsdk.SubscribeItem `json:"items"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", q, err)
		}
		if got := collectSubscribeStates(out.Items); !slices.Equal(got, []string{"N", "R", "H"}) {
			t.Fatalf("GET %s states=%v, want [N R H]", q, got)
		}
	}

	for _, q := range []string{"/host/v1/subscribes?include_inactive=true", "/host/v1/subscribes?include_inactive=1", "/host/v1/subscribes?include_inactive=TRUE"} {
		code, body := doGet(q)
		if code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", q, code, string(body))
		}
		var out struct {
			Items []pluginsdk.SubscribeItem `json:"items"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", q, err)
		}
		if got := collectSubscribeStates(out.Items); !slices.Equal(got, []string{"N", "R", "H", "S", "P"}) {
			t.Fatalf("GET %s states=%v, want [N R H S P]", q, got)
		}
	}

	for _, badVal := range []string{"yes", "no", "2", "abc", "on"} {
		q := "/host/v1/subscribes?include_inactive=" + badVal
		code, body := doGet(q)
		if code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d, want 400 (body=%s)", q, code, string(body))
		}
		var errResp pluginsdk.APIResponse
		if err := json.Unmarshal(body, &errResp); err != nil {
			t.Fatalf("unmarshal 400 response: %v", err)
		}
		if errResp.Success || !strings.Contains(errResp.Message, "include_inactive") {
			t.Fatalf("GET %s 400 响应不符合预期: %+v", q, errResp)
		}
	}
}

func TestIssue443_HostBridgeSubscribesIncludeInactivePermissionAndFallback(t *testing.T) {
	ctx := context.Background()

	// 1. 缺少 subscribe:read 权限时，默认请求与 include_inactive=true 均应被 403 拒绝
	noPermSock, noPermTok, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: &issue443StubSubGW{}},
		nil,
		nil,
	)
	noPermCli := pluginsdk.NewHostClient(noPermSock, noPermTok)
	if _, err := noPermCli.ListAllSubscribes(ctx, ""); !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
		t.Fatalf("无 subscribe:read 权限调用 ListAllSubscribes 应返回 403，实际 err=%v", err)
	}
	if _, err := noPermCli.ListSubscribes(ctx, ""); !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
		t.Fatalf("无 subscribe:read 权限调用 ListSubscribes 应返回 403，实际 err=%v", err)
	}

	// 2. 仅实现基础 SubscribeGateway（未实现 SubscribeAllLister）时，默认返回 200，include_inactive=true 返回 501
	basicSock, basicTok, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: issue392BasicSubscribeGW{}},
		[]string{pluginsdk.PermSubscribeRead},
		[]string{pluginsdk.PermSubscribeRead},
	)
	basicCli := pluginsdk.NewHostClient(basicSock, basicTok)
	if _, err := basicCli.ListSubscribes(ctx, ""); err != nil {
		t.Fatalf("基础网关 ListSubscribes 应成功: %v", err)
	}
	if _, err := basicCli.ListAllSubscribes(ctx, ""); !pluginsdk.IsHostStatus(err, http.StatusNotImplemented) {
		t.Fatalf("基础网关 ListAllSubscribes 应返回 501，实际 err=%v", err)
	}
}

func collectSubscribeStates(items []pluginsdk.SubscribeItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.State)
	}
	return out
}
