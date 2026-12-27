package api

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue387Phase2_EndToEndSubscribeHistoryTransferAndEvidence(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "media")
	_ = os.MkdirAll(dlRoot, 0o755)
	_ = os.MkdirAll(libRoot, 0o755)

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "phase2.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "default",
			"storage":         "local",
			"library_storage": "local",
			"download_path":   dlRoot,
			"library_path":    libRoot,
		},
	})
	_ = database.SetConfig(ctx, "DefaultTvSubscribeConfig", map[string]any{
		"quality":       "1080p",
		"resolution":    "1080p",
		"best_version":  true,
		"secret_cookie": "should_be_stripped",
	})

	bus := eventbus.New(64)
	var (
		evMu          sync.Mutex
		addedEvents   int
		modEvents     int
		deletedEvents []domain.Event
	)
	unsubAdd := bus.Subscribe(domain.EventSubscribeAdded, func(_ context.Context, _ domain.Event) {
		evMu.Lock()
		addedEvents++
		evMu.Unlock()
	})
	defer unsubAdd()
	unsubMod := bus.Subscribe(domain.EventSubscribeModified, func(_ context.Context, _ domain.Event) {
		evMu.Lock()
		modEvents++
		evMu.Unlock()
	})
	defer unsubMod()
	unsubDel := bus.Subscribe(domain.EventDownloadFileDeleted, func(_ context.Context, ev domain.Event) {
		evMu.Lock()
		deletedEvents = append(deletedEvents, ev)
		evMu.Unlock()
	})
	defer unsubDel()

	logs, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmp, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	defer logs.Close(ctx)

	subRepo := chain.NewDBSubscribeRepository(database)
	libChk := &issue392StubLibChecker{
		byTMDB: map[int]chain.LibraryPresence{
			556677: {
				LiveQueried:    true,
				LibrarySource:  "mediaserver_live",
				SeasonEpisodes: map[int][]int{1: {1, 2}},
			},
		},
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:           subRepo,
		LibraryChecker: libChk,
		Events:         bus,
		Logger:         logs.Logger(domain.ScopeSubscribe),
	})

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:             database,
		Logs:           logs,
		Bus:            bus,
		SubscribeChain: subChain,
		SubscribeRepo:  subRepo,
	})
	BindPluginSubscribeChain(caps, subChain)
	BindPluginLibraryChecker(caps, libChk)

	srv := NewServer(Dependencies{
		DB:             database,
		Bus:            bus,
		Logs:           logs,
		SubscribeChain: subChain,
		SubscribeRepo:  subRepo,
	})
	BindPluginAPIServer(caps, srv)

	crudGW := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	missingGW := caps.Subscribes.(pluginhost.SubscribeMissingResolver)
	histPageGW := caps.Subscribes.(pluginhost.SubscribeHistoryPageReader)
	evGW := caps.Subscribes.(pluginhost.SubscribeCandidateEvidenceGateway)
	dlHistGW := caps.DownloadHistory
	tfFilterGW := caps.TransferHistory.(pluginhost.TransferHistoryFilterGateway)
	tfDelGW := caps.TransferHistory.(pluginhost.TransferHistoryDeleter)

	// 1. CreateSubscribe -> GetSubscribe -> UpdateSubscribe（保留 username 与运行态）
	tmdbID := 556677
	season := 1
	totalEp := 6
	manualTrue := true
	createRes, err := crudGW.CreateSubscribe(ctx, "TestPlugin", pluginsdk.CreateSubscribeRequest{
		Title:              "Phase2 Integration Show",
		Year:               "2025",
		Type:               "电视剧",
		TMDBID:             &tmdbID,
		Season:             &season,
		TotalEpisode:       &totalEp,
		ManualTotalEpisode: &manualTrue,
		SavePath:           filepath.Join(dlRoot, "show"),
		Username:           "alice",
		SkipIntercept:      true,
		SkipNotify:         true,
	})
	if err != nil || !createRes.Success || createRes.SubscribeID <= 0 {
		t.Fatalf("CreateSubscribe 失败: res=%+v err=%v", createRes, err)
	}
	subID := createRes.SubscribeID

	gotSub, err := crudGW.GetSubscribe(ctx, subID)
	if err != nil || gotSub.ID != subID || gotSub.Username != "alice" || !gotSub.ManualTotalEpisode {
		t.Fatalf("GetSubscribe 返回异常: %+v err=%v", gotSub, err)
	}

	// 预回填一集运行态进度，验证 UpdateSubscribe 绝不破坏已完成集与 username
	mutGW := caps.Subscribes.(pluginhost.SubscribeMutationGateway)
	if _, err := mutGW.BackfillSubscribeEpisodes(ctx, "TestPlugin", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID: subID,
		Episodes:    []int{3},
	}); err != nil {
		t.Fatalf("BackfillSubscribeEpisodes 失败: %v", err)
	}

	newTotal := 8
	newQuality := "2160p"
	newState := "S"
	updRes, err := crudGW.UpdateSubscribe(ctx, "TestPlugin", subID, pluginsdk.UpdateSubscribeRequest{
		ID:           subID,
		TotalEpisode: &newTotal,
		Quality:      &newQuality,
		State:        &newState,
	})
	if err != nil || !updRes.Success || updRes.Subscribe == nil {
		t.Fatalf("UpdateSubscribe 失败: res=%+v err=%v", updRes, err)
	}
	if updRes.Subscribe.Username != "alice" || updRes.Subscribe.Quality != "2160p" || updRes.Subscribe.State != "S" {
		t.Fatalf("UpdateSubscribe 结果不符: %+v", updRes.Subscribe)
	}
	if !reflect.DeepEqual(updRes.Subscribe.CompletedEpisodes, []int{1, 2, 3}) && !reflect.DeepEqual(updRes.Subscribe.CompletedEpisodes, []int{3}) {
		t.Fatalf("UpdateSubscribe 不应清空已完成集数: %v", updRes.Subscribe.CompletedEpisodes)
	}

	// 2. ResolveSubscribeMissing 端到端：因 DefaultTvSubscribeConfig 开启了 best_version=true，
	// 严格口径(accept=false)下 {1,2,3} 尚未达洗版顶档故计入 pending 与 missing；
	// 放宽口径(accept=true)下已入库/回填的 {1,2,3} 不缺，仅缺 [4,5,6,7,8]
	missStrict, err := missingGW.ResolveSubscribeMissing(ctx, pluginsdk.ResolveSubscribeMissingRequest{
		SubscribeID:                 subID,
		BestVersionAcceptDownloaded: false,
	})
	if err != nil {
		t.Fatalf("ResolveSubscribeMissing(strict) 失败: %v", err)
	}
	if missStrict.QueryFailed || !reflect.DeepEqual(missStrict.BestVersionPendingEpisodes, []int{1, 2, 3}) || missStrict.LackEpisode != 8 {
		t.Fatalf("ResolveSubscribeMissing(strict) 结果不符: %+v", missStrict)
	}
	missRes, err := missingGW.ResolveSubscribeMissing(ctx, pluginsdk.ResolveSubscribeMissingRequest{
		SubscribeID:                 subID,
		BestVersionAcceptDownloaded: true,
	})
	if err != nil {
		t.Fatalf("ResolveSubscribeMissing(accept) 失败: %v", err)
	}
	if missRes.QueryFailed || !reflect.DeepEqual(missRes.MissingEpisodes, []int{4, 5, 6, 7, 8}) || missRes.LackEpisode != 5 {
		t.Fatalf("ResolveSubscribeMissing(accept) 结果不符: %+v", missRes)
	}

	// 2.5 ForceSearchSubscribe 端到端验证
	fsRes, err := crudGW.ForceSearchSubscribe(ctx, "TestPlugin", subID)
	if err != nil || !fsRes.Success || fsRes.SubscribeID != subID {
		t.Fatalf("ForceSearchSubscribe 失败: %+v err=%v", fsRes, err)
	}

	// 3. GetDefaultTVSubscribeConfig 脱敏校验
	tvCfg, err := crudGW.GetDefaultTVSubscribeConfig(ctx)
	if err != nil || !tvCfg.Found || tvCfg.Config["quality"] != "1080p" {
		t.Fatalf("GetDefaultTVSubscribeConfig 失败: %+v err=%v", tvCfg, err)
	}
	if _, leaked := tvCfg.Config["secret_cookie"]; leaked {
		t.Fatalf("DefaultTvSubscribeConfig 不应暴露敏感字段: %+v", tvCfg.Config)
	}

	// 4. ListSubscribeCandidateEvidence 与 GetSubscribeDecisions
	s1 := 1
	subChain.RecordSubscribeCandidateEvidence(subID, chain.SubscribeCandidateEvidence{
		Title:           "Phase2.Integration.Show.S01E08.1080p",
		Description:     "https://private.example.test/download.php?passkey=hidden123",
		SiteName:        "SampleSite",
		Episodes:        []int{8},
		BeginSeason:     &s1,
		EndSeason:       &s1,
		SeasonList:      []int{1},
		TotalEpisode:    8,
		IsCompletedHint: true,
		MatchSource:     "rss",
		ResourceSource:  "rss",
	})
	evRes, err := evGW.ListSubscribeCandidateEvidence(ctx, subID)
	if err != nil || len(evRes.Items) != 1 || strings.Contains(evRes.Items[0].Description, "hidden123") {
		t.Fatalf("ListSubscribeCandidateEvidence 异常: %+v err=%v", evRes, err)
	}
	decRes, err := crudGW.GetSubscribeDecisions(ctx, subID)
	if err != nil || decRes.SubscribeID != subID {
		t.Fatalf("GetSubscribeDecisions 失败: %+v err=%v", decRes, err)
	}

	// 5. SubscribeHistory 分页按类型过滤
	if err := caps.Subscribes.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title:    "Archived Movie",
		Year:     "2023",
		Type:     "电影",
		Username: "alice",
	}); err != nil {
		t.Fatalf("AddSubscribeHistory(movie): %v", err)
	}
	if err := caps.Subscribes.AddSubscribeHistory(ctx, pluginsdk.AddSubscribeRequest{
		Title:    "Archived TV",
		Year:     "2024",
		Type:     "电视剧",
		Season:   &season,
		Username: "alice",
	}); err != nil {
		t.Fatalf("AddSubscribeHistory(tv): %v", err)
	}
	tvHist, err := histPageGW.ListSubscribeHistoryPage(ctx, pluginsdk.ListSubscribeHistoryRequest{Type: "tv", Page: 1, Count: 10})
	if err != nil || tvHist.Total != 1 || len(tvHist.Items) != 1 || tvHist.Items[0].Name != "Archived TV" {
		t.Fatalf("ListSubscribeHistoryPage(tv) 异常: %+v err=%v", tvHist, err)
	}

	// 6. DownloadHistory 与 TransferHistory 按 subscribe_id / download_hash / status 过滤 + 脱敏
	const dlHash = "111122223333444455556666777788889999aaaa"
	if _, err := database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:               dlRoot,
		Type:               "电视剧",
		Title:              "Phase2 Integration Show",
		Year:               "2025",
		TMDBID:             tmdbID,
		Seasons:            "S01",
		Episodes:           "E01",
		Downloader:         "qb",
		DownloadHash:       dlHash,
		TorrentName:        "Phase2.S01E01.1080p",
		TorrentDescription: "https://site.example.test/dl?passkey=dlpass999",
		TorrentSite:        "SampleSite",
		Username:           "alice",
		Date:               time.Now().Format("2006-01-02 15:04:05"),
		SubscribeID:        &subID,
	}); err != nil {
		t.Fatalf("InsertDownloadHistory: %v", err)
	}
	dlPage, err := dlHistGW.ListDownloadHistory(ctx, pluginsdk.ListDownloadHistoryRequest{SubscribeID: subID})
	if err != nil || dlPage.Total != 1 || len(dlPage.Items) != 1 {
		t.Fatalf("ListDownloadHistory 失败: %+v err=%v", dlPage, err)
	}
	if strings.Contains(dlPage.Items[0].TorrentDescription, "dlpass999") {
		t.Fatalf("DownloadHistory 泄露 passkey: %+v", dlPage.Items[0])
	}

	srcFile := filepath.Join(dlRoot, "Phase2.S01E01.mkv")
	destFile := filepath.Join(libRoot, "Phase2.S01E01.mkv")
	_ = os.WriteFile(srcFile, []byte("src"), 0o644)
	_ = os.WriteFile(destFile, []byte("dest"), 0o644)
	resExec, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, download_hash, status, type, title, tmdbid)
		VALUES (?, 'local', ?, 'local', ?, 1, '电视剧', 'Phase2 Integration Show', ?)`,
		srcFile, destFile, dlHash, tmdbID)
	if err != nil {
		t.Fatalf("insert transferhistory: %v", err)
	}
	tfID, _ := resExec.LastInsertId()

	stTrue := true
	tfPage, err := tfFilterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		SubscribeID:  subID,
		DownloadHash: dlHash,
		Status:       &stTrue,
		Page:         1,
		Count:        10,
	})
	if err != nil || tfPage.Total != 1 || len(tfPage.Items) != 1 || tfPage.Items[0].ID != tfID {
		t.Fatalf("ListTransferHistoryFiltered 失败: %+v err=%v", tfPage, err)
	}

	// 7. GetLastSearchResults 严格脱敏（零 enclosure/passkey/cookie）
	srv.setLastSearch(ctx, []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:    "SampleSite",
				Title:       "Phase2.Integration.Show.S01E04.1080p",
				Description: "cookie=xyz passkey=secret_search_key",
				Enclosure:   "https://site.example.test/download.php?passkey=ENCLOSURE_SECRET",
				PageURL:     "https://site.example.test/details.php?token=PAGE_SECRET",
				Size:        1024,
				Seeders:     20,
			},
		},
	})
	lsRes, err := caps.LastSearch.GetLastSearchResults(ctx)
	if err != nil || len(lsRes.Items) != 1 {
		t.Fatalf("GetLastSearchResults 失败: %+v err=%v", lsRes, err)
	}
	if strings.Contains(lsRes.Items[0].Description, "secret_search_key") || strings.Contains(lsRes.Items[0].Description, "xyz") {
		t.Fatalf("GetLastSearchResults 泄露敏感字段: %+v", lsRes.Items[0])
	}

	// 8. DeleteTransferHistory 联动删源+目标文件并广播 EventDownloadFileDeleted
	delRes, err := tfDelGW.DeleteTransferHistory(ctx, "TestPlugin", pluginsdk.DeleteTransferHistoryRequest{
		ID:         tfID,
		DeleteSrc:  true,
		DeleteDest: true,
	})
	if err != nil || !delRes.Success || !delRes.RecordDeleted || !delRes.SrcDeleted || !delRes.DestDeleted || !delRes.EventEmitted {
		t.Fatalf("DeleteTransferHistory 联动删除失败: res=%+v err=%v", delRes, err)
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("源文件应已被联动删除: %v", err)
	}
	if _, err := os.Stat(destFile); !os.IsNotExist(err) {
		t.Fatalf("目标文件应已被联动删除: %v", err)
	}

	// 等待异步事件总线投递
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		evMu.Lock()
		ok := addedEvents >= 1 && modEvents >= 1 && len(deletedEvents) >= 1
		evMu.Unlock()
		if ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	evMu.Lock()
	defer evMu.Unlock()
	if addedEvents < 1 || modEvents < 1 || len(deletedEvents) < 1 {
		t.Fatalf("事件广播不足: added=%d mod=%d file_deleted=%d", addedEvents, modEvents, len(deletedEvents))
	}
}
