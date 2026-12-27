package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue437_SubscribeItemReadOnlyPriorityAndVersionProgressProjection(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue437.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       filepath.Join(tmpDir, "logs"),
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatalf("logging manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(32)
	t.Cleanup(bus.Close)

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		SubLock: keylock.NewSubscribeLock(),
		Events:  bus,
	})

	caps := NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	crud, ok := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 SubscribeCRUDGateway")
	}

	// 1. 单版本电影：仅设置 current_priority，无 episode_priority / version_progress
	movieID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "单版本示例电影",
		Year:            "2026",
		Type:            domain.MediaTypeMovie,
		TMDBID:          437001,
		State:           chain.SubscribeStateRunning,
		Username:        "alice",
		BestVersion:     true,
		CurrentPriority: 200,
		ExistingRelPaths: map[int]string{
			0: "Movies/SampleMovie (2026)/SampleMovie.mkv",
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(movie): %v", err)
	}

	// 2. 空优先级单版本电影：验证 omitempty
	emptyMovieID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "零优先级电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   437002,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(emptyMovie): %v", err)
	}

	// 3. 电视剧多档位 episode_priority（含 100 / 200 档位与异常负值/非法键安全过滤）
	tvID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "多档位剧集",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            437003,
		Season:            1,
		TotalEpisode:      4,
		LackEpisode:       1,
		CompletedEpisodes: []int{1, 2, 3},
		State:             chain.SubscribeStateRunning,
		Username:          "alice",
		BestVersion:       true,
		CurrentPriority:   200,
		EpisodePriority: map[string]int{
			"1":      100,
			"2":      200,
			"3":      3499,
			"4":      0,
			"badkey": 999,
			"-1":     500,
			"99999":  800,
		},
		ExistingRelPaths: map[int]string{
			1: "TV/MultiTier/Season 01/S01E01.mkv",
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tv): %v", err)
	}

	// 4. 多版本电视剧：v1（部分完成 + 100/200 档位）与 v2（全集顶档达标），各自包含敏感 existing_rel_paths
	topEnc := domain.EncodePriority(1, 0, 1499)
	mvID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "多版本示例剧集",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            437004,
		Season:            1,
		TotalEpisode:      2,
		LackEpisode:       0,
		CompletedEpisodes: []int{1, 2},
		State:             chain.SubscribeStateHold,
		Username:          "alice",
		BestVersion:       true,
		VersionMode:       "all",
		CurrentPriority:   topEnc,
		EpisodePriority: map[string]int{
			"1": topEnc,
			"2": topEnc,
		},
		VersionRules: []chain.VersionRule{
			{VersionID: "v1", Name: "1080P", BestVersion: true},
			{VersionID: "v2", Name: "4K", BestVersion: true},
		},
		VersionProgress: map[string]chain.VersionProgress{
			"v1": {
				CurrentPriority:   200,
				EpisodePriority:   map[string]int{"1": 100, "bad": 500},
				CompletedEpisodes: []int{1},
				ExistingRelPaths:  map[int]string{1: "TV/MultiVer/1080p/S01E01.mkv"},
				LackEpisode:       1,
				Completed:         false,
				State:             chain.SubscribeStateRunning,
			},
			"v2": {
				CurrentPriority:   topEnc,
				EpisodePriority:   map[string]int{"1": topEnc, "2": topEnc},
				CompletedEpisodes: []int{1, 2},
				ExistingRelPaths:  map[int]string{1: "TV/MultiVer/4K/S01E01.mkv", 2: "TV/MultiVer/4K/S01E02.mkv"},
				LackEpisode:       0,
				Completed:         true,
				State:             chain.SubscribeStateHold,
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(mv): %v", err)
	}

	// 5. 异常坏 JSON 数据安全降级：模拟存量库损坏 episode_priority / version_progress
	corruptID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "坏JSON降级剧集",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          437005,
		Season:          1,
		State:           chain.SubscribeStateRunning,
		Username:        "alice",
		CurrentPriority: -50,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(corrupt): %v", err)
	}
	if _, err := database.Exec(ctx, `UPDATE subscribe SET episode_priority = ?, version_progress = ? WHERE id = ?`,
		"{not-valid-json", "{broken-vp", corruptID); err != nil {
		t.Fatalf("corrupt json update: %v", err)
	}

	// 验证 ListSubscribes 与 GetSubscribe 投影一致
	list, err := caps.Subscribes.ListSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	byID := make(map[int64]pluginsdk.SubscribeItem, len(list))
	for _, it := range list {
		byID[it.ID] = it
	}

	assertBoth := func(id int64, fn func(src string, it pluginsdk.SubscribeItem)) {
		t.Helper()
		listIt, ok := byID[id]
		if !ok {
			t.Fatalf("ListSubscribes 缺少 id=%d", id)
		}
		gotIt, err := crud.GetSubscribe(ctx, id)
		if err != nil || gotIt == nil {
			t.Fatalf("GetSubscribe(%d) 失败: err=%v", id, err)
		}
		fn("ListSubscribes", listIt)
		fn("GetSubscribe", *gotIt)
	}

	// 校验单版本电影
	assertBoth(movieID, func(src string, it pluginsdk.SubscribeItem) {
		if it.CurrentPriority != 200 || it.EpisodePriority != nil || it.VersionProgress != nil {
			t.Fatalf("[%s] 电影投影异常: %+v", src, it)
		}
		raw, _ := json.Marshal(it)
		rawStr := string(raw)
		for _, forbidden := range []string{"existing_rel_paths", "SampleMovie.mkv", `"episode_priority"`, `"version_progress"`} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("[%s] 电影 JSON 不应包含 %q: %s", src, forbidden, rawStr)
			}
		}
	})

	// 校验空值 omitempty
	assertBoth(emptyMovieID, func(src string, it pluginsdk.SubscribeItem) {
		raw, _ := json.Marshal(it)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		for _, key := range []string{"current_priority", "episode_priority", "version_progress"} {
			if _, exists := m[key]; exists {
				t.Fatalf("[%s] 空优先级订阅 JSON 不应含 %q: %s", src, key, string(raw))
			}
		}
	})

	// 校验剧集多档位 episode_priority 与脏键过滤
	assertBoth(tvID, func(src string, it pluginsdk.SubscribeItem) {
		wantEP := map[string]int{"1": 100, "2": 200, "3": 3499}
		if it.CurrentPriority != 200 || !reflect.DeepEqual(it.EpisodePriority, wantEP) {
			t.Fatalf("[%s] 剧集优先级投影异常: cur=%d ep=%+v want=%+v", src, it.CurrentPriority, it.EpisodePriority, wantEP)
		}
		if it.VersionProgress != nil {
			t.Fatalf("[%s] 单版本剧集不应有 VersionProgress: %+v", src, it.VersionProgress)
		}
	})

	// 校验多版本 version_progress 隔离、洗版状态与不泄露 existing_rel_paths
	assertBoth(mvID, func(src string, it pluginsdk.SubscribeItem) {
		raw, _ := json.Marshal(it)
		rawStr := string(raw)
		for _, forbidden := range []string{"existing_rel_paths", "TV/MultiVer", "S01E01.mkv", "S01E02.mkv"} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("[%s] 多版本 JSON 泄露路径 %q: %s", src, forbidden, rawStr)
			}
		}
		if len(it.VersionProgress) != 2 {
			t.Fatalf("[%s] VersionProgress len=%d, want 2", src, len(it.VersionProgress))
		}
		v1 := it.VersionProgress["v1"]
		if v1.CurrentPriority != 200 ||
			!reflect.DeepEqual(v1.EpisodePriority, map[string]int{"1": 100}) ||
			!reflect.DeepEqual(v1.CompletedEpisodes, []int{1}) ||
			!reflect.DeepEqual(v1.MissingEpisodes, []int{2}) ||
			v1.LackEpisode != 1 || v1.Completed || v1.State != "R" ||
			v1.BestVersionSatisfied || len(v1.BestVersionSatisfiedEpisodes) != 0 {
			t.Fatalf("[%s] v1 摘要异常: %+v", src, v1)
		}
		v2 := it.VersionProgress["v2"]
		if v2.CurrentPriority != topEnc ||
			!reflect.DeepEqual(v2.EpisodePriority, map[string]int{"1": topEnc, "2": topEnc}) ||
			!reflect.DeepEqual(v2.CompletedEpisodes, []int{1, 2}) ||
			len(v2.MissingEpisodes) != 0 ||
			v2.LackEpisode != 0 || !v2.Completed || v2.State != "H" ||
			!v2.BestVersionSatisfied || !reflect.DeepEqual(v2.BestVersionSatisfiedEpisodes, []int{1, 2}) {
			t.Fatalf("[%s] v2 摘要异常: %+v", src, v2)
		}
	})

	// 校验损坏 JSON 与负优先级安全降级
	assertBoth(corruptID, func(src string, it pluginsdk.SubscribeItem) {
		if it.CurrentPriority != 0 || it.EpisodePriority != nil || it.VersionProgress != nil {
			t.Fatalf("[%s] 异常数据降级异常: %+v", src, it)
		}
	})

	// 深拷贝隔离校验：修改返回 DTO 的 map/slice 不影响后续查询
	got1, err := crud.GetSubscribe(ctx, mvID)
	if err != nil || got1 == nil {
		t.Fatalf("GetSubscribe(mvID) 1st failed: %v", err)
	}
	got1.EpisodePriority["1"] = 1
	got1.EpisodePriority["99"] = 9999
	vp1 := got1.VersionProgress["v1"]
	vp1.EpisodePriority["1"] = 1
	vp1.CompletedEpisodes[0] = 99
	got1.VersionProgress["v1"] = vp1
	got1.VersionProgress["injected"] = pluginsdk.SubscribeVersionProgress{CurrentPriority: 999}

	got2, err := crud.GetSubscribe(ctx, mvID)
	if err != nil || got2 == nil {
		t.Fatalf("GetSubscribe(mvID) 2nd failed: %v", err)
	}
	if got2.EpisodePriority["1"] != topEnc || got2.EpisodePriority["99"] != 0 {
		t.Fatalf("顶层 EpisodePriority 未隔离: %+v", got2.EpisodePriority)
	}
	if _, injected := got2.VersionProgress["injected"]; injected {
		t.Fatalf("VersionProgress map 未隔离: %+v", got2.VersionProgress)
	}
	if got2.VersionProgress["v1"].EpisodePriority["1"] != 100 || !reflect.DeepEqual(got2.VersionProgress["v1"].CompletedEpisodes, []int{1}) {
		t.Fatalf("v1 内部 map/slice 未隔离: %+v", got2.VersionProgress["v1"])
	}
}

func TestIssue437_StrictPut422BoundaryUnchanged(t *testing.T) {
	env := newIssue392TestEnv(t)

	subID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:            "受保护写边界验证剧",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          437099,
		Season:          1,
		TotalEpisode:    2,
		BestVersion:     true,
		Username:        "admin",
		State:           chain.SubscribeStateRunning,
		CurrentPriority: 100,
		EpisodePriority: map[string]int{"1": 100},
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	subPath := "/api/v1/subscribe/" + strconv.FormatInt(subID, 10)
	code, body := env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"current_priority": 200,
		"episode_priority": map[string]int{"1": 200},
		"version_progress": map[string]any{"v1": map[string]any{"current_priority": 200}},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /api/v1/subscribe/{id} 修改只读运行态优先级必须保持 422，实际=%d body=%s", code, string(body))
	}
	for _, field := range []string{"current_priority", "episode_priority", "version_progress"} {
		if !strings.Contains(string(body), field) {
			t.Fatalf("422 rejected_fields 应包含 %q: %s", field, string(body))
		}
	}

	// 验证 REST GET /api/v1/subscribe/{id} 与 SubscribeItem 顶层 JSON 键对齐
	getCode, getBody := env.doJSON(t, http.MethodGet, subPath, env.adminToken, nil)
	if getCode != http.StatusOK {
		t.Fatalf("GET /api/v1/subscribe/{id} 应返回 200，实际=%d body=%s", getCode, string(getBody))
	}
	var restMap map[string]any
	if err := json.Unmarshal(getBody, &restMap); err != nil {
		t.Fatalf("unmarshal REST subscribe: %v", err)
	}
	if gotPri, ok := restMap["current_priority"].(float64); !ok || int(gotPri) != 100 {
		t.Fatalf("REST current_priority 应为 100，实际=%v", restMap["current_priority"])
	}
	if restEpMap, ok := restMap["episode_priority"].(map[string]any); !ok || int(restEpMap["1"].(float64)) != 100 {
		t.Fatalf("REST episode_priority 应包含 1:100，实际=%v", restMap["episode_priority"])
	}

	// 验证不绑定 SubscribeChain 时（fallback 路径）与受控 mutation 返回的 SubscribeItem 均准确投影只读优先级
	capsFallback := NewPluginCapabilities(env.db, nil, nil, nil, nil, nil, env.subRepo, nil)
	crudFallback := capsFallback.Subscribes.(pluginhost.SubscribeCRUDGateway)
	fbItem, err := crudFallback.GetSubscribe(env.ctx, subID)
	if err != nil || fbItem == nil {
		t.Fatalf("fallback GetSubscribe failed: err=%v", err)
	}
	if fbItem.CurrentPriority != 100 || !reflect.DeepEqual(fbItem.EpisodePriority, map[string]int{"1": 100}) {
		t.Fatalf("fallback SubscribeItem 优先级投影异常: %+v", fbItem)
	}

	// 受控 mutation 回填第 2 集并标顶档后，返回与再读 SubscribeItem 同步反映最新优先级
	capsFull := NewPluginCapabilities(env.db, nil, nil, nil, nil, env.subChain, env.subRepo, nil)
	mutator := capsFull.Subscribes.(pluginhost.SubscribeMutationGateway)
	backfilled, err := mutator.BackfillSubscribeEpisodes(env.ctx, "TestPlugin", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID:       subID,
		Episodes:          []int{2},
		MarkBestSatisfied: true,
	})
	if err != nil || backfilled == nil || backfilled.Subscribe == nil {
		t.Fatalf("BackfillSubscribeEpisodes failed: res=%+v err=%v", backfilled, err)
	}
	if backfilled.Subscribe.EpisodePriority["1"] != 100 || backfilled.Subscribe.EpisodePriority["2"] <= 100 {
		t.Fatalf("受控回填标顶档后 EpisodePriority 异常: %+v", backfilled.Subscribe.EpisodePriority)
	}
}
