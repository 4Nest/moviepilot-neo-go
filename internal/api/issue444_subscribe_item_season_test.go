package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue444_SubscribeItemSeasonEffectiveSemantics(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue444.db"),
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

	caps := api.NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	crud, ok := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 SubscribeCRUDGateway")
	}

	// 1. TV 默认季（DB 原始 season=0 且无显式 S00 标记）-> 有效季号应为 &1
	tvDefaultID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "默认季剧集",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   444001,
		Season:   0,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tvDefault): %v", err)
	}

	// 2. TV 显式 S00（Note["explicit_season_zero"]=true）-> 有效季号应为 &0
	tvS00NoteID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "特别篇剧集A",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   444002,
		Season:   0,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
		Note:     map[string]any{"explicit_season_zero": true},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tvS00Note): %v", err)
	}

	// 3. TV 显式 S00（Note["special_season"]=true）-> 有效季号应为 &0
	tvS00SpecialID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "特别篇剧集B",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   444003,
		Season:   0,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
		Note:     map[string]any{"special_season": true},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tvS00Special): %v", err)
	}

	// 4. TV 显式 S00（仅 MissingEpisodes["0"] 存在）-> 有效季号应为 &0
	tvS00MissingID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "特别篇剧集C",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          444004,
		Season:          0,
		State:           chain.SubscribeStateRunning,
		Username:        "alice",
		MissingEpisodes: map[string][]int{"0": {1, 2}},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tvS00Missing): %v", err)
	}

	// 5. TV 常规季（season=2）-> 有效季号应为 &2
	tvS02ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "常规第二季剧集",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   444005,
		Season:   2,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(tvS02): %v", err)
	}

	// 6. Movie 订阅（DB 原始 season=0）-> 有效季号应为 nil（JSON 省略 season）
	movieID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "示例电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   444006,
		Season:   0,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(movie): %v", err)
	}

	// 7. 通过插件 CreateSubscribe 显式传入 Season=&0 创建 TV S00 订阅 -> 应自动打标并读回 &0
	s0 := 0
	tmdbS00Plugin := 444007
	totalS00 := 4
	createdS00, err := crud.CreateSubscribe(ctx, "TestPlugin", pluginsdk.CreateSubscribeRequest{
		Title:         "插件建订特别篇",
		Year:          "2026",
		Type:          "电视剧",
		TMDBID:        &tmdbS00Plugin,
		Season:        &s0,
		TotalEpisode:  &totalS00,
		Username:      "alice",
		SkipIntercept: true,
		SkipNotify:    true,
	})
	if err != nil || !createdS00.Success || createdS00.Subscribe == nil {
		t.Fatalf("CreateSubscribe(plugin S00) 失败: res=%+v err=%v", createdS00, err)
	}
	if createdS00.Subscribe.Season == nil || *createdS00.Subscribe.Season != 0 {
		t.Fatalf("插件建订显式 S00 返回 Season=%v, want &0", createdS00.Subscribe.Season)
	}

	// 校验 ListSubscribes 与 GetSubscribe 全部场景
	items, err := caps.Subscribes.ListSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListSubscribes: %v", err)
	}
	byID := make(map[int64]pluginsdk.SubscribeItem, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}

	assertSeason := func(label string, id int64, wantNil bool, wantVal int) {
		t.Helper()
		listIt, ok := byID[id]
		if !ok {
			t.Fatalf("%s: ListSubscribes 未返回 id=%d", label, id)
		}
		gotIt, err := crud.GetSubscribe(ctx, id)
		if err != nil || gotIt == nil {
			t.Fatalf("%s: GetSubscribe(%d) 失败: err=%v", label, id, err)
		}
		for _, pair := range []struct {
			src string
			it  pluginsdk.SubscribeItem
		}{
			{"ListSubscribes", listIt},
			{"GetSubscribe", *gotIt},
		} {
			if wantNil {
				if pair.it.Season != nil {
					t.Fatalf("%s [%s]: Season=%d, want nil", label, pair.src, *pair.it.Season)
				}
				raw, err := json.Marshal(pair.it)
				if err != nil {
					t.Fatalf("marshal SubscribeItem: %v", err)
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatalf("unmarshal map: %v", err)
				}
				if _, exists := m["season"]; exists {
					t.Fatalf("%s [%s]: 电影订阅 JSON 不应包含 season 键: %s", label, pair.src, string(raw))
				}
			} else {
				if pair.it.Season == nil || *pair.it.Season != wantVal {
					t.Fatalf("%s [%s]: Season=%v, want &%d", label, pair.src, pair.it.Season, wantVal)
				}
			}
		}
	}

	assertSeason("TV默认季(DB=0非显式)", tvDefaultID, false, 1)
	assertSeason("TV显式S00(explicit_season_zero)", tvS00NoteID, false, 0)
	assertSeason("TV显式S00(special_season)", tvS00SpecialID, false, 0)
	assertSeason("TV显式S00(missing_episodes[0])", tvS00MissingID, false, 0)
	assertSeason("TV常规季(S02)", tvS02ID, false, 2)
	assertSeason("Movie订阅", movieID, true, 0)
	assertSeason("插件创建TV显式S00", createdS00.SubscribeID, false, 0)

	// 校验 UpdateSubscribe 在 S02 <-> S00 切换时导出季号同步更新
	updToS00, err := crud.UpdateSubscribe(ctx, "TestPlugin", tvS02ID, pluginsdk.UpdateSubscribeRequest{
		ID:     tvS02ID,
		Season: &s0,
	})
	if err != nil || updToS00.Subscribe == nil || updToS00.Subscribe.Season == nil || *updToS00.Subscribe.Season != 0 {
		t.Fatalf("UpdateSubscribe(->S00) 失败: res=%+v err=%v", updToS00, err)
	}
	s3 := 3
	updToS03, err := crud.UpdateSubscribe(ctx, "TestPlugin", tvS02ID, pluginsdk.UpdateSubscribeRequest{
		ID:     tvS02ID,
		Season: &s3,
	})
	if err != nil || updToS03.Subscribe == nil || updToS03.Subscribe.Season == nil || *updToS03.Subscribe.Season != 3 {
		t.Fatalf("UpdateSubscribe(->S03) 失败: res=%+v err=%v", updToS03, err)
	}

	// 校验 UserHasSubscribe 精确区分 TV 默认季（S1）与 TV 显式 S00
	tmdbDefault := 444001
	tmdbS00 := 444002
	s1 := 1
	hasDefaultAsS1, err := caps.Subscribes.UserHasSubscribe(ctx, pluginsdk.SubscribeExistsRequest{
		Username: "alice", Type: "电视剧", TMDBID: &tmdbDefault, Season: &s1,
	})
	if err != nil || !hasDefaultAsS1 {
		t.Fatalf("UserHasSubscribe(默认季查S1) 应命中: got=%v err=%v", hasDefaultAsS1, err)
	}
	hasDefaultAsNil, err := caps.Subscribes.UserHasSubscribe(ctx, pluginsdk.SubscribeExistsRequest{
		Username: "alice", Type: "电视剧", TMDBID: &tmdbDefault, Season: nil,
	})
	if err != nil || !hasDefaultAsNil {
		t.Fatalf("UserHasSubscribe(默认季查nil) 应按S1命中: got=%v err=%v", hasDefaultAsNil, err)
	}
	hasDefaultAsS00, err := caps.Subscribes.UserHasSubscribe(ctx, pluginsdk.SubscribeExistsRequest{
		Username: "alice", Type: "电视剧", TMDBID: &tmdbDefault, Season: &s0,
	})
	if err != nil || hasDefaultAsS00 {
		t.Fatalf("UserHasSubscribe(默认季查S00) 不应误判命中: got=%v err=%v", hasDefaultAsS00, err)
	}
	hasS00AsS00, err := caps.Subscribes.UserHasSubscribe(ctx, pluginsdk.SubscribeExistsRequest{
		Username: "alice", Type: "电视剧", TMDBID: &tmdbS00, Season: &s0,
	})
	if err != nil || !hasS00AsS00 {
		t.Fatalf("UserHasSubscribe(显式S00查S00) 应命中: got=%v err=%v", hasS00AsS00, err)
	}
	hasS00AsS1, err := caps.Subscribes.UserHasSubscribe(ctx, pluginsdk.SubscribeExistsRequest{
		Username: "alice", Type: "电视剧", TMDBID: &tmdbS00, Season: &s1,
	})
	if err != nil || hasS00AsS1 {
		t.Fatalf("UserHasSubscribe(显式S00查S1) 不应误判命中: got=%v err=%v", hasS00AsS1, err)
	}
}
