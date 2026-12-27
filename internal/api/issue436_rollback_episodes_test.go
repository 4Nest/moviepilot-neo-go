package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue436PluginSubscribeAdapterRollbackEpisodesAndStrictPUT(t *testing.T) {
	env := newIssue392TestEnv(t)

	modCh := make(chan struct{}, 4)
	unsub := env.srv.deps.Bus.Subscribe(domain.EventSubscribeModified, func(_ context.Context, _ domain.Event) {
		select {
		case modCh <- struct{}{}:
		default:
		}
	})
	defer unsub()

	// 1. 创建 3 集洗版电视剧订阅，回填并全部标顶档，再通过 RollbackSubscribeEpisodes 回退第 2 集
	tvID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "测试回退剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436101,
		Season:       1,
		TotalEpisode: 3,
		BestVersion:  true,
		FilterGroups: []string{"default"},
		Username:     "admin",
		State:        chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe TV failed: %v", err)
	}

	if _, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: tvID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("mark_satisfied [1,2,3] failed: %v", err)
	}

	// 排空前置操作可能产生的历史事件
	for len(modCh) > 0 {
		<-modCh
	}
	rb1, err := env.adapter.RollbackSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    []int{2},
	})
	if err != nil || rb1 == nil || !rb1.Success || !rb1.Changed || rb1.Subscribe == nil {
		t.Fatalf("RollbackSubscribeEpisodes [2] 失败: res=%+v err=%v", rb1, err)
	}
	if !reflect.DeepEqual(rb1.RemovedEpisodes, []int{2}) {
		t.Fatalf("RemovedEpisodes 应为 [2]，实际=%v", rb1.RemovedEpisodes)
	}
	if !reflect.DeepEqual(rb1.Subscribe.CompletedEpisodes, []int{1, 3}) || rb1.Subscribe.LackEpisode == nil || *rb1.Subscribe.LackEpisode != 1 {
		t.Fatalf("回退第 2 集后进度异常: completed=%v lack=%v", rb1.Subscribe.CompletedEpisodes, rb1.Subscribe.LackEpisode)
	}
	if rb1.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(rb1.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 3}) {
		t.Fatalf("回退第 2 集后洗版达标集应仅剩 [1,3]: sat=%v eps=%v", rb1.Subscribe.BestVersionSatisfied, rb1.Subscribe.BestVersionSatisfiedEpisodes)
	}
	select {
	case <-modCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("有实质变更时应广播 subscribe.modified，但等待超时")
	}

	persisted, err := env.subRepo.GetSubscribe(env.ctx, tvID)
	if err != nil || persisted == nil {
		t.Fatalf("GetSubscribe 失败: %v", err)
	}
	if !reflect.DeepEqual(persisted.CompletedEpisodes, []int{1, 3}) || persisted.LackEpisode != 1 {
		t.Fatalf("落库后已完成集与缺集数不符: completed=%v lack=%d", persisted.CompletedEpisodes, persisted.LackEpisode)
	}
	if !reflect.DeepEqual(persisted.MissingEpisodes["1"], []int{2}) {
		t.Fatalf("落库后 missing_episodes 应为 [2]，实际=%v", persisted.MissingEpisodes)
	}
	if persisted.EpisodePriority["2"] != 0 || persisted.EpisodePriority["1"] == 0 || persisted.EpisodePriority["3"] == 0 {
		t.Fatalf("落库后应仅清理第 2 集优先级并保留第 1/3 集: %+v", persisted.EpisodePriority)
	}

	// 2. 幂等重复回退第 2 集：不报错、Changed=false、不再广播 subscribe.modified
	rbDup, err := env.adapter.RollbackSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    []int{2},
	})
	if err != nil || rbDup == nil || !rbDup.Success || rbDup.Changed || len(rbDup.RemovedEpisodes) != 0 {
		t.Fatalf("幂等重复回退应返回 Changed=false: res=%+v err=%v", rbDup, err)
	}
	select {
	case <-modCh:
		t.Fatalf("幂等无变更回退不应重复广播 subscribe.modified")
	case <-time.After(80 * time.Millisecond):
	}

	// 3. 异常入参错误映射
	if _, err := env.adapter.RollbackSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    []int{99},
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("越界集号应返回 ErrSubscribeBadRequest，实际=%v", err)
	}
	if _, err := env.adapter.RollbackSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 999436,
		Episodes:    []int{1},
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeNotFound) {
		t.Fatalf("不存在订阅应返回 ErrSubscribeNotFound，实际=%v", err)
	}

	// 4. 回归确认：PUT /api/v1/subscribe/{id} 写 completed_episodes 仍严格返回 422
	code, body := env.doJSON(t, http.MethodPut, "/api/v1/subscribe/"+strconv.FormatInt(tvID, 10), env.adminToken, map[string]any{
		"completed_episodes": []int{1},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /api/v1/subscribe/{id} 写 completed_episodes 应返回 422，实际=%d body=%s", code, string(body))
	}
	var errResp struct {
		Success        bool     `json:"success"`
		RejectedFields []string `json:"rejected_fields"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("解析 422 响应失败: %v", err)
	}
	if errResp.Success || !reflect.DeepEqual(errResp.RejectedFields, []string{"completed_episodes"}) {
		t.Fatalf("rejected_fields 应为 [completed_episodes]，实际=%v", errResp.RejectedFields)
	}
}
