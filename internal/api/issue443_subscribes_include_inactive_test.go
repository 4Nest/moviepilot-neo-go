package api_test

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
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

func TestIssue443_PluginSubscribeAdapterListAllSubscribes(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue443.db"),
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
	allLister, ok := caps.Subscribes.(pluginhost.SubscribeAllLister)
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 pluginhost.SubscribeAllLister")
	}
	crud, ok := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 pluginhost.SubscribeCRUDGateway")
	}

	epGrp := "ep-group-443"
	newID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "新建状态剧集",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   443001,
		Season:   1,
		State:    chain.SubscribeStateNew,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(N): %v", err)
	}

	runningID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "运行状态电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   443002,
		State:    chain.SubscribeStateRunning,
		Username: "alice",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(R): %v", err)
	}

	holdID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "洗版待机剧集",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             443003,
		Season:             2,
		State:              chain.SubscribeStateHold,
		BestVersion:        true,
		HoldForBestVersion: true,
		Username:           "bob",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(H): %v", err)
	}

	pausedID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:                "暂停状态剧集",
		Year:                "2026",
		Type:                domain.MediaTypeTV,
		Keyword:             "PausedShow",
		TMDBID:              443004,
		IMDBID:              "tt4430004",
		Season:              0,
		EpisodeGroup:        &epGrp,
		Poster:              "https://image.tmdb.org/t/p/w500/p443s.jpg",
		Backdrop:            "https://image.tmdb.org/t/p/w780/b443s.jpg",
		Description:         "暂停订阅完整字段投影校验",
		Vote:                8.7,
		State:               chain.SubscribeStatePaused,
		TotalEpisode:        12,
		ManualTotalEpisode:  true,
		StartEpisode:        1,
		LackEpisode:         4,
		CompletedEpisodes:   []int{1, 2, 3, 4, 5, 6, 7, 8},
		Sites:               []int64{1, 3},
		Downloader:          "qb-main",
		SavePath:            "/media/tv/paused",
		TargetStorage:       "local",
		Filter:              "4K-HDR",
		FilterGroups:        []string{"4K-HDR", "Remux"},
		Include:             "WEB-DL|BluRay",
		Exclude:             "CAM",
		Quality:             "WEB-DL",
		Resolution:          "2160p",
		Effect:              "HDR",
		ReleaseGroup:        "TestGrp",
		EpisodeOffset:       "EP+0",
		CustomWords:         "Foo => Bar",
		UpgradeMinDelta:     15,
		BestVersion:         true,
		BestVersionFull:     true,
		ReplaceOldOnUpgrade: true,
		HoldForBestVersion:  true,
		SkipLibraryCheck:    true,
		SearchIMDBID:        true,
		MediaCategory:       "欧美剧",
		IncludeVariants:     true,
		IncludeVariantTypes: []string{"Special", "OVA"},
		VersionMode:         "all",
		UserNote:            "手动暂停备注",
		Username:            "alice",
		Note: map[string]any{
			"explicit_season_zero": true,
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(S): %v", err)
	}

	pendingID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "待定状态剧集",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       443005,
		Season:       0,
		State:        chain.SubscribeStatePending,
		TotalEpisode: 10,
		StartEpisode: 1,
		LackEpisode:  10,
		UserNote:     "待开播订阅",
		Username:     "bob",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(P): %v", err)
	}

	// 1. 默认 ListSubscribes 仅返回活跃状态 N/R/H，严禁包含 S/P
	activeItems, err := caps.Subscribes.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes(\"\"): %v", err)
	}
	activeIDs := make([]int64, 0, len(activeItems))
	for _, it := range activeItems {
		activeIDs = append(activeIDs, it.ID)
		if it.State == chain.SubscribeStatePaused || it.State == chain.SubscribeStatePending {
			t.Fatalf("ListSubscribes 不应返回非活跃状态: id=%d state=%s", it.ID, it.State)
		}
	}
	wantActiveIDs := []int64{newID, runningID, holdID}
	if !slices.Equal(activeIDs, wantActiveIDs) {
		t.Fatalf("ListSubscribes(\"\") ids=%v, want %v", activeIDs, wantActiveIDs)
	}

	// 按 username 过滤活跃订阅
	aliceActive, err := caps.Subscribes.ListSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListSubscribes(alice): %v", err)
	}
	aliceActiveIDs := make([]int64, 0, len(aliceActive))
	for _, it := range aliceActive {
		aliceActiveIDs = append(aliceActiveIDs, it.ID)
	}
	if !slices.Equal(aliceActiveIDs, []int64{newID, runningID}) {
		t.Fatalf("ListSubscribes(alice) ids=%v, want [%d %d]", aliceActiveIDs, newID, runningID)
	}

	// 2. ListAllSubscribes 返回全部未归档状态 N/R/H/S/P
	allItems, err := allLister.ListAllSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListAllSubscribes(\"\"): %v", err)
	}
	byID := make(map[int64]pluginsdk.SubscribeItem, len(allItems))
	gotAllIDs := make([]int64, 0, len(allItems))
	for _, it := range allItems {
		byID[it.ID] = it
		gotAllIDs = append(gotAllIDs, it.ID)
	}
	wantAllIDs := []int64{newID, runningID, holdID, pausedID, pendingID}
	if !slices.Equal(gotAllIDs, wantAllIDs) {
		t.Fatalf("ListAllSubscribes(\"\") ids=%v, want %v", gotAllIDs, wantAllIDs)
	}

	// 验证全部 5 种状态值映射准确
	wantStates := map[int64]string{
		newID:     chain.SubscribeStateNew,
		runningID: chain.SubscribeStateRunning,
		holdID:    chain.SubscribeStateHold,
		pausedID:  chain.SubscribeStatePaused,
		pendingID: chain.SubscribeStatePending,
	}
	for id, wantState := range wantStates {
		if got := byID[id].State; got != wantState {
			t.Fatalf("id=%d state=%q, want %q", id, got, wantState)
		}
	}

	// 验证按 username 过滤全部未归档订阅
	aliceAll, err := allLister.ListAllSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListAllSubscribes(alice): %v", err)
	}
	aliceAllIDs := make([]int64, 0, len(aliceAll))
	for _, it := range aliceAll {
		aliceAllIDs = append(aliceAllIDs, it.ID)
	}
	if !slices.Equal(aliceAllIDs, []int64{newID, runningID, pausedID}) {
		t.Fatalf("ListAllSubscribes(alice) ids=%v, want [%d %d %d]", aliceAllIDs, newID, runningID, pausedID)
	}

	bobAll, err := allLister.ListAllSubscribes(ctx, "bob")
	if err != nil {
		t.Fatalf("ListAllSubscribes(bob): %v", err)
	}
	bobAllIDs := make([]int64, 0, len(bobAll))
	for _, it := range bobAll {
		bobAllIDs = append(bobAllIDs, it.ID)
	}
	if !slices.Equal(bobAllIDs, []int64{holdID, pendingID}) {
		t.Fatalf("ListAllSubscribes(bob) ids=%v, want [%d %d]", bobAllIDs, holdID, pendingID)
	}

	// 3. 逐字段比对 S/P 订阅在 ListAllSubscribes 与 GetSubscribe 中的投影完全一致（含显式 S00、默认季 1 与所有 v1.0.15 字段）
	for _, id := range []int64{pausedID, pendingID} {
		gotSingle, err := crud.GetSubscribe(ctx, id)
		if err != nil || gotSingle == nil {
			t.Fatalf("GetSubscribe(%d) failed: item=%+v err=%v", id, gotSingle, err)
		}
		listItem := byID[id]
		if !reflect.DeepEqual(listItem, *gotSingle) {
			t.Fatalf("id=%d ListAllSubscribes 与 GetSubscribe 投影不一致:\nlist=%+v\nget =%+v", id, listItem, *gotSingle)
		}
	}
	if byID[pausedID].Season == nil || *byID[pausedID].Season != 0 {
		t.Fatalf("pausedID 显式 S00 有效季号异常: %v", byID[pausedID].Season)
	}
	if byID[pendingID].Season == nil || *byID[pendingID].Season != 1 {
		t.Fatalf("pendingID 默认季有效季号异常: %v", byID[pendingID].Season)
	}

	// 4. 已归档订阅（从 subscribe 删除后）不再出现在 ListAllSubscribes 中
	if err := database.DeleteSubscribeByID(ctx, pausedID); err != nil {
		t.Fatalf("DeleteSubscribeByID(pausedID): %v", err)
	}
	afterDelete, err := allLister.ListAllSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListAllSubscribes after delete: %v", err)
	}
	for _, it := range afterDelete {
		if it.ID == pausedID {
			t.Fatalf("已删除/归档订阅 id=%d 不应出现在 ListAllSubscribes 中", pausedID)
		}
	}
}
