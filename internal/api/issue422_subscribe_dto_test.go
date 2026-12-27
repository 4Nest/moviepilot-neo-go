package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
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

func TestIssue422_SubscribeAdapterDTOAndLifecyclePayloadCompleteness(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName: "MoviePilot",
		ConfigDir:   tmpDir,
		LogDir:      filepath.Join(tmpDir, "logs"),
		DBType:      "sqlite",
		DBSQLitePath: filepath.Join(tmpDir, "issue422.db"),
		DBWALEnable: true,
		SecretKey:   "issue422_secret_key",
		Superuser:   "admin",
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
	ctrl, ok := caps.Subscribes.(interface {
		RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error)
	})
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 RemoveSubscribes")
	}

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

	// 1. 创建自定义非 TMDB 媒体源订阅（含完整检索/过滤/入库配置）
	subID1, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:          "自定义媒体源剧集",
		Year:          "2026",
		Type:          domain.MediaTypeTV,
		Keyword:       "CustomShow",
		MediaSource:   "tvdb",
		MediaID:       "tvdb-7001",
		Season:        1,
		Poster:        "https://image.tmdb.org/t/p/w500/custom7001.jpg",
		State:         chain.SubscribeStateRunning,
		TotalEpisode:  12,
		StartEpisode:  1,
		LackEpisode:   12,
		Sites:         []int64{1, 4},
		Downloader:    "qb",
		SavePath:      "/downloads/tv/custom",
		TargetStorage: "local",
		Filter:        "单规则优先",
		FilterGroups:  []string{"4K-HDR", "Remux"},
		Include:       "2160p|HDR",
		Exclude:       "CAM",
		Quality:       "WEB-DL",
		Resolution:    "2160p",
		Effect:        "Dolby Vision",
		ReleaseGroup:  "DemoGroup",
		EpisodeOffset: "EP-12",
		CustomWords:   "原词 => 替换词",
		SearchIMDBID:  true,
		Username:      "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(1): %v", err)
	}

	// 2. 创建单规则组 TMDB 订阅（未显式设置 filter，应自动回填单规则 filter 且归一化 media_source/media_id）
	subID2, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "TMDB单规则剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       88002,
		Season:       2,
		State:        chain.SubscribeStateRunning,
		TotalEpisode: 10,
		FilterGroups: []string{"国产剧优选"},
		Username:     "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(2): %v", err)
	}

	// 验证 ListSubscribes 返回完整 media_source / media_id / filter
	items, err := caps.Subscribes.ListSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListSubscribes: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListSubscribes count=%d, want 2", len(items))
	}
	if items[0].ID != subID1 || items[0].MediaSource != "tvdb" || items[0].MediaID != "tvdb-7001" ||
		items[0].Filter != "单规则优先" || !slices.Equal(items[0].FilterGroups, []string{"4K-HDR", "Remux"}) ||
		!slices.Equal(items[0].Sites, []int64{1, 4}) || items[0].ReleaseGroup != "DemoGroup" ||
		items[0].EpisodeOffset != "EP-12" {
		t.Fatalf("ListSubscribes[0] 异常: %+v", items[0])
	}
	if items[1].ID != subID2 || items[1].MediaSource != "themoviedb" || items[1].MediaID != "88002" ||
		items[1].Filter != "国产剧优选" {
		t.Fatalf("ListSubscribes[1] 异常: %+v", items[1])
	}

	// 验证 GetSubscribe 返回完整 media_source / media_id / filter
	got1, err := crud.GetSubscribe(ctx, subID1)
	if err != nil {
		t.Fatalf("GetSubscribe(1): %v", err)
	}
	if got1.MediaSource != "tvdb" || got1.MediaID != "tvdb-7001" || got1.Filter != "单规则优先" {
		t.Fatalf("GetSubscribe(1) 异常: %+v", got1)
	}

	// 验证 UpdateSubscribe 修改 filter 并发布完整 subscribe.modified 事件
	newFilter := "新单规则"
	updRes, err := crud.UpdateSubscribe(ctx, "TestPlugin", subID1, pluginsdk.UpdateSubscribeRequest{
		ID:     subID1,
		Filter: &newFilter,
	})
	if err != nil {
		t.Fatalf("UpdateSubscribe: %v", err)
	}
	if updRes.Subscribe == nil || updRes.Subscribe.Filter != "新单规则" || updRes.Subscribe.MediaID != "tvdb-7001" {
		t.Fatalf("UpdateSubscribe 返回摘要异常: %+v", updRes.Subscribe)
	}
	evs := drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("UpdateSubscribe 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}
	modPayload, _ := json.Marshal(evs[0].Payload)
	var modCheck map[string]any
	_ = json.Unmarshal(modPayload, &modCheck)
	subInfo, _ := modCheck["subscribe_info"].(map[string]any)
	if subInfo["media_source"] != "tvdb" || subInfo["media_id"] != "tvdb-7001" ||
		subInfo["filter"] != "新单规则" || subInfo["release_group"] != "DemoGroup" ||
		subInfo["episode_offset"] != "EP-12" || subInfo["keyword"] != "CustomShow" {
		t.Fatalf("subscribe.modified 载荷缺少完整非敏感配置字段: %s", string(modPayload))
	}

	// 验证 RemoveSubscribes 删除前读取完整记录并随 subscribe.deleted 发布
	if _, err := ctrl.RemoveSubscribes(ctx, []int64{subID1}); err != nil {
		t.Fatalf("RemoveSubscribes: %v", err)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeDeleted {
		t.Fatalf("RemoveSubscribes 应发布 1 条 subscribe.deleted，实际=%+v", evs)
	}
	delPayload, _ := json.Marshal(evs[0].Payload)
	var delCheck map[string]any
	_ = json.Unmarshal(delPayload, &delCheck)
	delSubInfo, _ := delCheck["subscribe_info"].(map[string]any)
	if delSubInfo["media_source"] != "tvdb" || delSubInfo["media_id"] != "tvdb-7001" ||
		delSubInfo["filter"] != "新单规则" || delSubInfo["release_group"] != "DemoGroup" ||
		delSubInfo["episode_offset"] != "EP-12" || delSubInfo["poster"] != "https://image.tmdb.org/t/p/w500/custom7001.jpg" {
		t.Fatalf("subscribe.deleted 载荷缺少完整非敏感配置字段: %s", string(delPayload))
	}

	// 验证 DeleteUserSubscribes 发布的 subscribe.deleted 同样携带 media_source / media_id / filter
	if _, err := caps.Subscribes.DeleteUserSubscribes(ctx, "alice"); err != nil {
		t.Fatalf("DeleteUserSubscribes: %v", err)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeDeleted {
		t.Fatalf("DeleteUserSubscribes 应发布 1 条 subscribe.deleted，实际=%+v", evs)
	}
	delUserPayload, _ := json.Marshal(evs[0].Payload)
	var delUserCheck map[string]any
	_ = json.Unmarshal(delUserPayload, &delUserCheck)
	delUserInfo, _ := delUserCheck["subscribe_info"].(map[string]any)
	if delUserInfo["media_source"] != "themoviedb" || delUserInfo["media_id"] != "88002" ||
		delUserInfo["filter"] != "国产剧优选" {
		t.Fatalf("DeleteUserSubscribes subscribe.deleted 缺少规范身份或 filter: %s", string(delUserPayload))
	}
}
