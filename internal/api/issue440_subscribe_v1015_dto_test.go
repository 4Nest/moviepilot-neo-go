package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func setupIssue440SubscribeEnv(t *testing.T) (
	context.Context,
	pluginhost.Capabilities,
	pluginhost.SubscribeCRUDGateway,
	*chain.DBSubscribeRepository,
	*eventbus.Bus,
) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:  "MoviePilot",
		ConfigDir:    tmpDir,
		LogDir:       filepath.Join(tmpDir, "logs"),
		DBType:       "sqlite",
		DBSQLitePath: filepath.Join(tmpDir, "issue440.db"),
		DBWALEnable:  true,
		SecretKey:    "issue440_secret_key",
		Superuser:    "admin",
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(32)
	t.Cleanup(bus.Close)

	subLock := keylock.NewSubscribeLock()
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		SubLock: subLock,
		Events:  bus,
	})

	caps := api.NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	crud, ok := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 SubscribeCRUDGateway")
	}
	return ctx, caps, crud, subRepo, bus
}

func TestIssue440_CreateSubscribeV1015FieldsAndValidation(t *testing.T) {
	ctx, caps, crud, subRepo, bus := setupIssue440SubscribeEnv(t)

	var (
		mu     sync.Mutex
		events []domain.Event
	)
	unsub := bus.SubscribeAll(func(_ context.Context, ev domain.Event) {
		switch ev.Type {
		case domain.EventSubscribeAdded, domain.EventSubscribeModified, domain.EventSubscribeComplete, domain.EventSubscribeDeleted:
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	})
	defer unsub()

	drainEvents := func() []domain.Event {
		_ = bus.WaitIdle(ctx)
		mu.Lock()
		defer mu.Unlock()
		out := append([]domain.Event(nil), events...)
		events = nil
		return out
	}

	// 1. 通过 JSON 反序列化（模拟包含受保护运行态字段的请求体）验证 CreateSubscribe 一步写入 v1.0.15 新字段，
	// 且严格忽略运行态字段（写保护边界）。
	rawCreateJSON := `{
		"title": "多版本洗版测试剧",
		"year": "2026",
		"type": "电视剧",
		"tmdbid": 440101,
		"season": 1,
		"total_episode": 12,
		"poster": "https://image.tmdb.org/t/p/w500/poster440.jpg",
		"backdrop": "https://image.tmdb.org/t/p/w780/backdrop440.jpg",
		"description": "这是一段用于回归测试的剧情简介。",
		"best_version": 1,
		"upgrade_min_delta": 25,
		"skip_library_check": true,
		"include_variants": true,
		"include_variant_types": ["Plus", "plus", "Special"],
		"version_mode": "ALL",
		"media_category": " 日番 ",
		"username": "alice",
		"skip_intercept": true,
		"current_priority": 9999,
		"episode_priority": {"1": 9999},
		"best_version_satisfied": true,
		"existing_rel_paths": {"1": "Season 01/fake.mkv"}
	}`
	var createReq pluginsdk.CreateSubscribeRequest
	if err := json.Unmarshal([]byte(rawCreateJSON), &createReq); err != nil {
		t.Fatalf("unmarshal CreateSubscribeRequest: %v", err)
	}

	res, err := crud.CreateSubscribe(ctx, "TestPlugin", createReq)
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}
	if !res.Success || res.SubscribeID <= 0 || res.Subscribe == nil {
		t.Fatalf("CreateSubscribe 响应异常: %+v", res)
	}

	assertSubscribeItemFields := func(label string, item *pluginsdk.SubscribeItem) {
		t.Helper()
		if item.UpgradeMinDelta != 25 ||
			!item.SkipLibraryCheck ||
			!item.IncludeVariants ||
			!slices.Equal(item.IncludeVariantTypes, []string{"Plus", "Special"}) ||
			item.VersionMode != "all" ||
			item.MediaCategory != "日番" ||
			item.Poster != "https://image.tmdb.org/t/p/w500/poster440.jpg" ||
			item.Backdrop != "https://image.tmdb.org/t/p/w780/backdrop440.jpg" ||
			item.Description != "这是一段用于回归测试的剧情简介。" {
			t.Fatalf("%s 字段回读异常: %+v", label, item)
		}
		if item.BestVersionSatisfied || len(item.BestVersionSatisfiedEpisodes) > 0 {
			t.Fatalf("%s 写保护边界被突破: best_version_satisfied=%v eps=%v",
				label, item.BestVersionSatisfied, item.BestVersionSatisfiedEpisodes)
		}
	}

	// 返回值立即反映全部新字段与 backdrop/description
	assertSubscribeItemFields("CreateSubscribe.Subscribe", res.Subscribe)

	// GetSubscribe 与 ListSubscribes 回读一致
	got, err := crud.GetSubscribe(ctx, res.SubscribeID)
	if err != nil {
		t.Fatalf("GetSubscribe: %v", err)
	}
	assertSubscribeItemFields("GetSubscribe", got)

	list, err := caps.Subscribes.ListSubscribes(ctx, "alice")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSubscribes err=%v len=%d", err, len(list))
	}
	assertSubscribeItemFields("ListSubscribes[0]", &list[0])

	// 校验数据库记录未被写入任何运行态字段
	dbRec, err := subRepo.GetSubscribe(ctx, res.SubscribeID)
	if err != nil || dbRec == nil {
		t.Fatalf("GetSubscribe(db): %v", err)
	}
	if dbRec.CurrentPriority != 0 || len(dbRec.EpisodePriority) != 0 ||
		len(dbRec.VersionProgress) != 0 || len(dbRec.ExistingRelPaths) != 0 {
		t.Fatalf("运行态只读字段不应在创建时写入: curPri=%d epPri=%v verProg=%v relPaths=%v",
			dbRec.CurrentPriority, dbRec.EpisodePriority, dbRec.VersionProgress, dbRec.ExistingRelPaths)
	}

	// 验证 subscribe.added 事件载荷包含 5 个新字段
	evs := drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeAdded {
		t.Fatalf("应发布 1 条 subscribe.added，实际=%+v", evs)
	}
	rawEv, _ := json.Marshal(evs[0].Payload)
	var evMap map[string]any
	_ = json.Unmarshal(rawEv, &evMap)
	if evMap["upgrade_min_delta"] != float64(25) ||
		evMap["skip_library_check"] != true ||
		evMap["include_variants"] != true ||
		evMap["version_mode"] != "all" {
		t.Fatalf("subscribe.added 载荷缺少 v1.0.15 新字段: %s", string(rawEv))
	}

	// 2. 省略 upgrade_min_delta 时应按默认语义落库为 10
	tmdb2 := 440102
	season2 := 1
	resDefault, err := crud.CreateSubscribe(ctx, "TestPlugin", pluginsdk.CreateSubscribeRequest{
		Title:         "默认阈值测试剧",
		Year:          "2026",
		Type:          "电视剧",
		TMDBID:        &tmdb2,
		Season:        &season2,
		Username:      "alice",
		SkipIntercept: true,
	})
	if err != nil || !resDefault.Success || resDefault.Subscribe == nil {
		t.Fatalf("默认阈值 CreateSubscribe 失败: res=%+v err=%v", resDefault, err)
	}
	if resDefault.Subscribe.UpgradeMinDelta != 10 {
		t.Fatalf("默认 upgrade_min_delta 应为 10，实际=%d", resDefault.Subscribe.UpgradeMinDelta)
	}
	_ = drainEvents()

	// 3. 非法值与边界校验（CreateSubscribe 返回 ErrSubscribeBadRequest；AddSubscribe 返回 Success=false）
	tmdbBad := 440199
	invalidCases := []struct {
		name string
		req  pluginsdk.CreateSubscribeRequest
	}{
		{
			name: "negative_upgrade_min_delta",
			req: pluginsdk.CreateSubscribeRequest{
				Title: "负阈值", Type: "电影", TMDBID: &tmdbBad,
				UpgradeMinDelta: -5, Username: "alice", SkipIntercept: true,
			},
		},
		{
			name: "invalid_version_mode",
			req: pluginsdk.CreateSubscribeRequest{
				Title: "非法模式", Type: "电影", TMDBID: &tmdbBad,
				VersionMode: "bogus", Username: "alice", SkipIntercept: true,
			},
		},
		{
			name: "invalid_variant_type",
			req: pluginsdk.CreateSubscribeRequest{
				Title: "非法变体", Type: "电视剧", TMDBID: &tmdbBad,
				IncludeVariants: true, IncludeVariantTypes: []string{"unknown_variant"},
				Username: "alice", SkipIntercept: true,
			},
		},
		{
			name: "control_char_media_category",
			req: pluginsdk.CreateSubscribeRequest{
				Title: "非法分类控制符", Type: "电影", TMDBID: &tmdbBad,
				MediaCategory: "电影\x00注入", Username: "alice", SkipIntercept: true,
			},
		},
		{
			name: "too_long_media_category",
			req: pluginsdk.CreateSubscribeRequest{
				Title: "超长分类", Type: "电影", TMDBID: &tmdbBad,
				MediaCategory: strings.Repeat("番", 129), Username: "alice", SkipIntercept: true,
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run("create_invalid_"+tc.name, func(t *testing.T) {
			if _, err := crud.CreateSubscribe(ctx, "TestPlugin", tc.req); !errors.Is(err, pluginhost.ErrSubscribeBadRequest) {
				t.Fatalf("CreateSubscribe(%s) err=%v, want ErrSubscribeBadRequest", tc.name, err)
			}
			addRes, err := caps.Subscribes.AddSubscribe(ctx, tc.req)
			if err != nil {
				t.Fatalf("AddSubscribe(%s) unexpected error: %v", tc.name, err)
			}
			if addRes.Success {
				t.Fatalf("AddSubscribe(%s) 应拒绝非法参数，实际 Success=true", tc.name)
			}
		})
	}

	// 4. UpdateSubscribe 同样执行一致的校验与归一化
	badDelta := -1
	if _, err := crud.UpdateSubscribe(ctx, "TestPlugin", res.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:              res.SubscribeID,
		UpgradeMinDelta: &badDelta,
	}); !errors.Is(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("UpdateSubscribe 负 upgrade_min_delta err=%v, want ErrSubscribeBadRequest", err)
	}
	badMode := "invalid_mode"
	if _, err := crud.UpdateSubscribe(ctx, "TestPlugin", res.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:          res.SubscribeID,
		VersionMode: &badMode,
	}); !errors.Is(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("UpdateSubscribe 非法 version_mode err=%v, want ErrSubscribeBadRequest", err)
	}
	if _, err := crud.UpdateSubscribe(ctx, "TestPlugin", res.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:                  res.SubscribeID,
		IncludeVariantTypes: []string{"bogus_type"},
	}); !errors.Is(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("UpdateSubscribe 非法 include_variant_types err=%v, want ErrSubscribeBadRequest", err)
	}

	// 合法更新应归一化并同步体现在返回的 SubscribeItem 与 subscribe.modified 事件中
	modeAny := "ANY"
	newDelta := 30
	newBackdrop := "https://image.tmdb.org/t/p/w780/updated440.jpg"
	newDesc := "更新后的剧情简介"
	updRes, err := crud.UpdateSubscribe(ctx, "TestPlugin", res.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:                  res.SubscribeID,
		UpgradeMinDelta:     &newDelta,
		VersionMode:         &modeAny,
		IncludeVariantTypes: []string{"OVA", "ova", "Extra"},
		Backdrop:            &newBackdrop,
		Description:         &newDesc,
	})
	if err != nil || updRes.Subscribe == nil {
		t.Fatalf("UpdateSubscribe 合法更新失败: res=%+v err=%v", updRes, err)
	}
	if updRes.Subscribe.UpgradeMinDelta != 30 ||
		updRes.Subscribe.VersionMode != "any" ||
		!slices.Equal(updRes.Subscribe.IncludeVariantTypes, []string{"OVA", "Extra"}) ||
		updRes.Subscribe.Backdrop != newBackdrop ||
		updRes.Subscribe.Description != newDesc {
		t.Fatalf("UpdateSubscribe 归一化结果异常: %+v", updRes.Subscribe)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("UpdateSubscribe 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}
	rawMod, _ := json.Marshal(evs[0].Payload)
	var modWrap map[string]any
	_ = json.Unmarshal(rawMod, &modWrap)
	modInfo, _ := modWrap["subscribe_info"].(map[string]any)
	if modInfo["upgrade_min_delta"] != float64(30) || modInfo["version_mode"] != "any" || modInfo["skip_library_check"] != true {
		t.Fatalf("subscribe.modified 缺少更新后的 v1.0.15 字段: %s", string(rawMod))
	}
}
