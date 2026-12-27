package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue437_HostBridgeSubscribePriorityEndToEndAndPermissions(t *testing.T) {
	s1 := 1
	sourceMovie := pluginsdk.SubscribeItem{
		ID:              43721,
		Name:            "单版本电影",
		Type:            "电影",
		CurrentPriority: 200,
	}
	sourceTV := pluginsdk.SubscribeItem{
		ID:              43722,
		Name:            "多版本剧集",
		Type:            "电视剧",
		Season:          &s1,
		BestVersion:     true,
		CurrentPriority: 200,
		EpisodePriority: map[string]int{
			"1":               100,
			"2":               200,
			"bad_key":         999,
			"-2":              300,
			"3":               0,
			"passkey=secret1": 400,
		},
		VersionProgress: map[string]pluginsdk.SubscribeVersionProgress{
			"v1": {
				CurrentPriority:              100,
				EpisodePriority:              map[string]int{"1": 100, "invalid": 999},
				CompletedEpisodes:            []int{1, -1, 1},
				MissingEpisodes:              []int{2, 0},
				LackEpisode:                  1,
				Completed:                    false,
				State:                        "R",
				BestVersionSatisfied:         false,
				BestVersionSatisfiedEpisodes: nil,
			},
			"v2": {
				CurrentPriority:              3499,
				EpisodePriority:              map[string]int{"1": 3499, "2": 3499},
				CompletedEpisodes:            []int{2, 1},
				LackEpisode:                  0,
				Completed:                    true,
				State:                        "H",
				BestVersionSatisfied:         true,
				BestVersionSatisfiedEpisodes: []int{2, 1},
			},
			"http://example.invalid:8080/evil": {
				CurrentPriority: 999,
			},
			"/var/tmp/secret": {
				CurrentPriority: 999,
			},
			"v_bad?token=secret": {
				CurrentPriority: 999,
			},
		},
	}
	sourceEmpty := pluginsdk.SubscribeItem{
		ID:              43723,
		Name:            "空优先级订阅",
		Type:            "电影",
		CurrentPriority: -10,
	}

	gw := &issue440StubSubGW{
		items: []pluginsdk.SubscribeItem{sourceMovie, sourceTV, sourceEmpty},
	}

	// 1. 拥有 subscribe:read 的插件可正常经 HostClient 读取并反序列化
	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: gw},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite},
	)

	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	list, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListSubscribes len=%d, want 3", len(list))
	}

	// 电影
	if list[0].CurrentPriority != 200 || list[0].EpisodePriority != nil || list[0].VersionProgress != nil {
		t.Fatalf("ListSubscribes[0] 电影异常: %+v", list[0])
	}

	// 多版本剧集（校验脏键/危险 versionID 脱敏、多版本隔离与升序归一化）
	tvGot := list[1]
	if tvGot.CurrentPriority != 200 || !reflect.DeepEqual(tvGot.EpisodePriority, map[string]int{"1": 100, "2": 200}) {
		t.Fatalf("ListSubscribes[1] 优先级脱敏异常: cur=%d ep=%+v", tvGot.CurrentPriority, tvGot.EpisodePriority)
	}
	if len(tvGot.VersionProgress) != 2 {
		t.Fatalf("ListSubscribes[1] 危险 versionID 未被过滤: %+v", tvGot.VersionProgress)
	}
	wantV1 := pluginsdk.SubscribeVersionProgress{
		CurrentPriority:   100,
		EpisodePriority:   map[string]int{"1": 100},
		CompletedEpisodes: []int{1},
		MissingEpisodes:   []int{2},
		LackEpisode:       1,
		Completed:         false,
		State:             "R",
	}
	wantV2 := pluginsdk.SubscribeVersionProgress{
		CurrentPriority:              3499,
		EpisodePriority:              map[string]int{"1": 3499, "2": 3499},
		CompletedEpisodes:            []int{1, 2},
		LackEpisode:                  0,
		Completed:                    true,
		State:                        "H",
		BestVersionSatisfied:         true,
		BestVersionSatisfiedEpisodes: []int{1, 2},
	}
	if !reflect.DeepEqual(tvGot.VersionProgress["v1"], wantV1) {
		t.Fatalf("v1 mismatch:\ngot =%+v\nwant=%+v", tvGot.VersionProgress["v1"], wantV1)
	}
	if !reflect.DeepEqual(tvGot.VersionProgress["v2"], wantV2) {
		t.Fatalf("v2 mismatch:\ngot =%+v\nwant=%+v", tvGot.VersionProgress["v2"], wantV2)
	}

	// 空优先级订阅负值降级为 0 且 JSON omitempty
	if list[2].CurrentPriority != 0 || list[2].EpisodePriority != nil || list[2].VersionProgress != nil {
		t.Fatalf("ListSubscribes[2] 异常: %+v", list[2])
	}

	// 2. GetSubscribe 单条读取验证与原始 JSON 检查（无 existing_rel_paths、无泄露、空值 omitempty）
	gotTV, err := cli.GetSubscribe(ctx, 43722)
	if err != nil || gotTV == nil {
		t.Fatalf("GetSubscribe(43722) failed: err=%v", err)
	}
	if !reflect.DeepEqual(gotTV.EpisodePriority, map[string]int{"1": 100, "2": 200}) ||
		!reflect.DeepEqual(gotTV.VersionProgress["v1"], wantV1) ||
		!reflect.DeepEqual(gotTV.VersionProgress["v2"], wantV2) {
		t.Fatalf("GetSubscribe(43722) 结果异常: %+v", gotTV)
	}

	rawClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	rawReqEmpty, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://host.local/host/v1/subscribes/43723", nil)
	rawReqEmpty.Header.Set(pluginsdk.HeaderPluginToken, token)
	rawRespEmpty, err := rawClient.Do(rawReqEmpty)
	if err != nil {
		t.Fatalf("raw GET /host/v1/subscribes/43723 failed: %v", err)
	}
	var emptyMap map[string]any
	if err := json.NewDecoder(rawRespEmpty.Body).Decode(&emptyMap); err != nil {
		_ = rawRespEmpty.Body.Close()
		t.Fatalf("decode raw empty subscribe: %v", err)
	}
	_ = rawRespEmpty.Body.Close()
	for _, key := range []string{"current_priority", "episode_priority", "version_progress", "existing_rel_paths"} {
		if _, exists := emptyMap[key]; exists {
			t.Fatalf("空优先级 GET /host/v1/subscribes/{id} 不应含 %q: %+v", key, emptyMap)
		}
	}

	// 3. 验证 PUT /host/v1/subscribes/{id} 仍然严格拒绝只读运行态优先级字段（HTTP 422）
	putBody, _ := json.Marshal(map[string]any{
		"current_priority": 200,
		"episode_priority": map[string]int{"1": 200},
		"version_progress": map[string]any{"v1": map[string]any{"current_priority": 200}},
	})
	putReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, "http://host.local/host/v1/subscribes/43722", bytes.NewReader(putBody))
	putReq.Header.Set(pluginsdk.HeaderPluginToken, token)
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := rawClient.Do(putReq)
	if err != nil {
		t.Fatalf("raw PUT /host/v1/subscribes/43722 failed: %v", err)
	}
	var putErrMap map[string]any
	_ = json.NewDecoder(putResp.Body).Decode(&putErrMap)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /host/v1/subscribes/{id} 携带只读优先级字段应返回 422，实际=%d body=%+v", putResp.StatusCode, putErrMap)
	}

	// 4. 验证 sanitizePluginSubscribeItem 深拷贝隔离（修改输出不影响原结构体）
	sanitized := sanitizePluginSubscribeItem(sourceTV)
	sanitized.EpisodePriority["1"] = 1
	vpCopy := sanitized.VersionProgress["v1"]
	vpCopy.EpisodePriority["1"] = 1
	vpCopy.CompletedEpisodes[0] = 99
	sanitized.VersionProgress["v1"] = vpCopy
	if sourceTV.EpisodePriority["1"] != 100 ||
		sourceTV.VersionProgress["v1"].EpisodePriority["1"] != 100 ||
		sourceTV.VersionProgress["v1"].CompletedEpisodes[0] != 1 {
		t.Fatalf("sanitizePluginSubscribeItem 未做到深拷贝，原结构体被篡改: %+v", sourceTV)
	}

	// 5. 缺少 subscribe:read 权限的插件访问 GET /host/v1/subscribes 与 GET /host/v1/subscribes/{id} 返回 403
	noPermSock, noPermToken, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: gw},
		[]string{pluginsdk.PermKVRead},
		[]string{pluginsdk.PermKVRead},
	)
	noPermCli := pluginsdk.NewHostClient(noPermSock, noPermToken)

	if _, err := noPermCli.ListSubscribes(ctx, ""); err == nil {
		t.Fatalf("无 subscribe:read 权限调用 ListSubscribes 应被 403 拒绝")
	} else if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
		t.Fatalf("无权限 ListSubscribes 应返回 403 ErrForbidden，实际=%v", err)
	}

	if _, err := noPermCli.GetSubscribe(ctx, 43722); err == nil {
		t.Fatalf("无 subscribe:read 权限调用 GetSubscribe 应被 403 拒绝")
	} else if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
		t.Fatalf("无权限 GetSubscribe 应返回 403 ErrForbidden，实际=%v", err)
	}
}

func TestIssue437_SanitizeVersionProgressNoLeak(t *testing.T) {
	in := pluginsdk.SubscribeItem{
		ID:   43730,
		Name: "敏感字段防泄露检查",
		Type: "电视剧",
		VersionProgress: map[string]pluginsdk.SubscribeVersionProgress{
			"v_ok": {
				CurrentPriority:   100,
				EpisodePriority:   map[string]int{"1": 100},
				CompletedEpisodes: []int{1},
				State:             "passkey=secret-state",
			},
		},
	}
	out := sanitizePluginSubscribeItem(in)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal sanitized SubscribeItem: %v", err)
	}
	if strings.Contains(string(raw), "secret-state") || strings.Contains(string(raw), "existing_rel_paths") {
		t.Fatalf("脱敏后仍包含敏感内容: %s", string(raw))
	}
}
