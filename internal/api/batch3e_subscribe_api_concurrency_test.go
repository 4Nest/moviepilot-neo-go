package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func batch3EDoJSON(t *testing.T, method, rawURL, token string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

type batch3EAPIMetaGW struct {
	details  map[string]*domain.MediaInfo
	airDates map[string][]chain.EpisodeAirDate
}

func (g *batch3EAPIMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *batch3EAPIMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *batch3EAPIMetaGW) GetMediaDetail(_ context.Context, _, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if d := g.details[id]; d != nil {
		cp := *d
		return &cp, nil
	}
	return nil, nil
}
func (g *batch3EAPIMetaGW) RefreshMediaDetail(ctx context.Context, source, id string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return g.GetMediaDetail(ctx, source, id, mtype)
}
func (g *batch3EAPIMetaGW) GetEpisodeAirDates(_ context.Context, tmdbID, _, _ int, episodeGroup string) ([]chain.EpisodeAirDate, error) {
	if g.airDates != nil {
		if eps, ok := g.airDates[strconv.Itoa(tmdbID)+"|"+episodeGroup]; ok {
			return eps, nil
		}
	}
	return nil, nil
}
func (g *batch3EAPIMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *batch3EAPIMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type batch3EAPIPassFilter struct{}

func (f *batch3EAPIPassFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	return &domain.FilterDecision{
		Passed:          true,
		TierCount:       1,
		TierIndex:       0,
		TierName:        "Standard",
		L3Score:         100,
		EncodedPriority: 2500,
	}, nil
}

type batch3EBlockingDispatcher struct {
	mu         sync.Mutex
	startedCh  chan struct{}
	releaseCh  chan struct{}
	dispatched int
	canceled   []string
}

func (d *batch3EBlockingDispatcher) DispatchDownload(_ context.Context, _ *chain.SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	d.dispatched++
	d.mu.Unlock()
	if d.startedCh != nil {
		close(d.startedCh)
	}
	if d.releaseCh != nil {
		<-d.releaseCh
	}
	if tor.InfoHash != "" {
		return tor.InfoHash, nil
	}
	return "batch3ehash0001", nil
}

func (d *batch3EBlockingDispatcher) CancelDownload(_ context.Context, _ string, hash string, _ bool) error {
	d.mu.Lock()
	d.canceled = append(d.canceled, hash)
	d.mu.Unlock()
	return nil
}

func (d *batch3EBlockingDispatcher) ListActiveDownloads(_ context.Context) ([]chain.StalledDownloadItem, error) {
	return nil, nil
}

func newBatch3EAPIServer(t *testing.T, metaGW chain.MetadataGateway, disp chain.SubscribeDownloadDispatcher) (*db.DB, *chain.DBSubscribeRepository, *chain.SubscribeChain, *httptest.Server, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "batch3e_api.db"),
		DBWALEnable:                      true,
		SecretKey:                        "batch3e_secret_0001",
		ResourceSecretKey:                "batch3e_res_0001",
		APIToken:                         "batch3e_token_0001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, _ := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	t.Cleanup(func() { logMgr.Close(ctx) })
	bus := eventbus.New(64)
	t.Cleanup(bus.Close)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	_ = authSvc.EnsureDefaultAdmin(ctx)

	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	subRepo := chain.NewDBSubscribeRepository(database)
	var mediaChain *chain.MediaChain
	if metaGW != nil {
		mediaChain = chain.NewMediaChain(engine, metaGW)
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
		Recognizer: engine,
		Filter:     &batch3EAPIPassFilter{},
		Dispatcher: disp,
		Events:     bus,
		NowFunc:    time.Now,
	})
	unbind := subChain.BindEvents(bus)
	t.Cleanup(unbind)

	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          cache.NewShardedLRU(256, 4),
		Bus:            bus,
		Auth:           authSvc,
		Recognizer:     engine,
		MediaChain:     mediaChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	tok, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	return database, subRepo, subChain, ts, tok
}

// TestBatch3E_R14_03_UpdateSubscribeReconcilesVersionAndEpisodeGroupAndClearsDecision 验证：
// 1) State=="H" 下 PUT 新增多版本规则并切 version_mode="all" -> 重算缺集并退回 R 态；
// 2) PUT 切换 episode_group -> 清空旧完成集并按新剧集组重算集数；
// 3) PUT 切换 tmdbid -> 落盘清空旧剧 DecisionSummary 与决策缓存。
func TestBatch3E_R14_03_UpdateSubscribeReconcilesVersionAndEpisodeGroupAndClearsDecision(t *testing.T) {
	ctx := context.Background()
	metaGW := &batch3EAPIMetaGW{
		details: map[string]*domain.MediaInfo{
			"940302": {
				TMDBID: 940302,
				Title:  "Switched Target Show",
				Year:   "2026",
				Type:   domain.MediaTypeTV,
				Seasons: map[int][]int{
					1: {1, 2, 3, 4, 5, 6},
				},
			},
		},
		airDates: map[string][]chain.EpisodeAirDate{
			"940303|eg-split-cour-2": {
				{SeasonNumber: 1, EpisodeNumber: 1},
				{SeasonNumber: 1, EpisodeNumber: 2},
				{SeasonNumber: 1, EpisodeNumber: 3},
				{SeasonNumber: 1, EpisodeNumber: 4},
				{SeasonNumber: 1, EpisodeNumber: 5},
			},
		},
	}
	_, subRepo, _, ts, tok := newBatch3EAPIServer(t, metaGW, nil)

	// 子场景 A：State=="H" 下 PUT 添加多版本规则 -> 退回 R 态并重算缺集=4
	subAID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "Hold MultiVer Add Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             940301,
		Season:             1,
		TotalEpisode:       4,
		StartEpisode:       1,
		CompletedEpisodes:  []int{1, 2, 3, 4},
		LackEpisode:        0,
		HoldForBestVersion: true,
		State:              chain.SubscribeStateHold,
		DecisionSummary:    &chain.SubscribeDecisionHistory{HoldMode: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	codeA, bodyA := batch3EDoJSON(t, http.MethodPut, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subAID, 10), tok, map[string]any{
		"version_mode": "all",
		"version_rules": []map[string]any{
			{"version_id": "v1", "name": "4K", "include": "2160p"},
			{"version_id": "v2", "name": "1080P", "include": "1080p"},
		},
	})
	if codeA != http.StatusOK {
		t.Fatalf("PUT subA failed: status=%d body=%s", codeA, string(bodyA))
	}
	afterA, _ := subRepo.GetSubscribe(ctx, subAID)
	if afterA.State != chain.SubscribeStateRunning || afterA.LackEpisode != 4 {
		t.Fatalf("期望新增多版本后退回 R 态且 lack=4，实际 state=%s lack=%d", afterA.State, afterA.LackEpisode)
	}
	if afterA.DecisionSummary != nil && afterA.DecisionSummary.HoldMode {
		t.Fatalf("退回 R 态后 DecisionSummary.HoldMode 应清为 false: %+v", afterA.DecisionSummary)
	}

	// 子场景 B：切换 episode_group -> 清空旧完成集并按剧集组日历重算为 5 集
	subBID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "EpisodeGroup Switch Show",
		Type:              domain.MediaTypeTV,
		TMDBID:            940303,
		Season:            1,
		TotalEpisode:      12,
		StartEpisode:      1,
		CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		LackEpisode:       0,
		State:             chain.SubscribeStateHold,
	})
	if err != nil {
		t.Fatal(err)
	}
	codeB, bodyB := batch3EDoJSON(t, http.MethodPut, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subBID, 10), tok, map[string]any{
		"episode_group": "eg-split-cour-2",
	})
	if codeB != http.StatusOK {
		t.Fatalf("PUT subB failed: status=%d body=%s", codeB, string(bodyB))
	}
	afterB, _ := subRepo.GetSubscribe(ctx, subBID)
	if len(afterB.CompletedEpisodes) != 0 || afterB.TotalEpisode != 5 || afterB.LackEpisode != 5 || afterB.State != chain.SubscribeStateRunning {
		t.Fatalf("期望切换 episode_group 清空旧进度并按新剧集组重算 total=5 lack=5 state=R，实际 total=%d lack=%d state=%s comp=%v",
			afterB.TotalEpisode, afterB.LackEpisode, afterB.State, afterB.CompletedEpisodes)
	}

	// 子场景 C：R 态切换 TMDBID -> 落盘清空旧剧 DecisionSummary 与决策接口缓存
	subCID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Old Show Title",
		Type:         domain.MediaTypeTV,
		TMDBID:       940304,
		Season:       1,
		TotalEpisode: 4,
		StartEpisode: 1,
		LackEpisode:  4,
		State:        chain.SubscribeStateRunning,
		DecisionSummary: &chain.SubscribeDecisionHistory{
			Rounds: []chain.DecisionRoundSummary{
				{
					RoundID: "old-show-round-1",
					Trigger: "manual",
					Candidates: []chain.CandidateDecisionRecord{
						{CandidateID: "old-c1", Title: "Old.Show.S01E01.1080p", Outcome: "rejected_l1"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	codeC, bodyC := batch3EDoJSON(t, http.MethodPut, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subCID, 10), tok, map[string]any{
		"tmdbid": 940302,
		"name":   "Switched Target Show",
	})
	if codeC != http.StatusOK {
		t.Fatalf("PUT subC failed: status=%d body=%s", codeC, string(bodyC))
	}
	afterC, _ := subRepo.GetSubscribe(ctx, subCID)
	if afterC.DecisionSummary != nil && len(afterC.DecisionSummary.Rounds) > 0 {
		t.Fatalf("切换媒体后数据库 DecisionSummary 必须清空，实际=%+v", afterC.DecisionSummary)
	}
	decCode, decBody := batch3EDoJSON(t, http.MethodGet, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subCID, 10)+"/decisions", tok, nil)
	if decCode != http.StatusOK {
		t.Fatalf("GET decisions failed: %d", decCode)
	}
	var decOut struct {
		Success bool                            `json:"success"`
		Data    *chain.SubscribeDecisionHistory `json:"data"`
	}
	_ = json.Unmarshal(decBody, &decOut)
	if decOut.Data != nil && len(decOut.Data.Rounds) > 0 {
		t.Fatalf("切换媒体后 GET decisions 不得残留旧剧记录: %s", string(decBody))
	}
}

// TestBatch3E_R14_04_DeleteSubscribeRaceSafeNoGhostArchiveOrLeakedLease 验证：
// 1) DELETE 后并发 ArchiveSubscribe 返回 ErrSubscribeNotFound 且零幽灵历史；
// 2) DispatchDownload 耗时窗口内并发 DELETE /subscribe/{id} 后零孤儿租约泄露，且新推下载被回滚取消。
func TestBatch3E_R14_04_DeleteSubscribeRaceSafeNoGhostArchiveOrLeakedLease(t *testing.T) {
	ctx := context.Background()

	// 子场景 A：DELETE 与 ArchiveSubscribe 并发 -> 零幽灵归档
	databaseA, subRepoA, _, tsA, tokA := newBatch3EAPIServer(t, nil, nil)
	subAID, err := subRepoA.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:   "Delete vs Archive Safe",
		Year:   "2026",
		Type:   domain.MediaTypeMovie,
		TMDBID: 940401,
		State:  chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	subARec, _ := subRepoA.GetSubscribe(ctx, subAID)
	delCode, delBody := batch3EDoJSON(t, http.MethodDelete, tsA.URL+"/api/v1/subscribe/"+strconv.FormatInt(subAID, 10), tokA, nil)
	if delCode != http.StatusOK {
		t.Fatalf("DELETE /subscribe/%d failed: status=%d body=%s", subAID, delCode, string(delBody))
	}
	if aerr := subRepoA.ArchiveSubscribe(ctx, subARec); !errors.Is(aerr, chain.ErrSubscribeNotFound) {
		t.Fatalf("期望对已删除订阅归档返回 ErrSubscribeNotFound，实际=%v", aerr)
	}
	var ghostHist int
	if err := databaseA.QueryRow(ctx, `SELECT COUNT(*) FROM subscribehistory WHERE tmdbid = 940401`).Scan(&ghostHist); err != nil {
		t.Fatal(err)
	}
	if ghostHist != 0 {
		t.Fatalf("已删订阅不得产生幽灵归档行，实际=%d", ghostHist)
	}

	// 子场景 B：DispatchDownload 窗口内并发 DELETE -> 零孤儿租约泄露且自动 CancelDownload 回滚
	dispB := &batch3EBlockingDispatcher{
		startedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	_, subRepoB, subChainB, tsB, tokB := newBatch3EAPIServer(t, nil, dispB)
	subBID, err := subRepoB.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "Delete During Dispatch",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          940402,
		Season:          1,
		TotalEpisode:    2,
		StartEpisode:    1,
		LackEpisode:     2,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	targetHash := "dead040000000000000000000000000000000001"
	searchDone := make(chan error, 1)
	go func() {
		_, serr := subChainB.ExecuteSubscribeSearch(ctx, subBID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "example.invalid",
					Title:      "Delete.During.Dispatch.S01E01.2026.1080p.WEB-DL-DEMO",
					InfoHash:   targetHash,
					Size:       1 << 30,
					Seeders:    20,
				},
			},
		})
		searchDone <- serr
	}()

	<-dispB.startedCh
	delCodeB, delBodyB := batch3EDoJSON(t, http.MethodDelete, tsB.URL+"/api/v1/subscribe/"+strconv.FormatInt(subBID, 10), tokB, nil)
	if delCodeB != http.StatusOK {
		t.Fatalf("DELETE /subscribe/%d failed: status=%d body=%s", subBID, delCodeB, string(delBodyB))
	}
	close(dispB.releaseCh)
	if serr := <-searchDone; serr != nil {
		t.Fatalf("ExecuteSubscribeSearch returned error: %v", serr)
	}

	if leaked := subChainB.ActiveLeasesSnapshot(); len(leaked) != 0 {
		t.Fatalf("并发删除后不得泄露孤儿租约，实际=%+v", leaked)
	}
	dispB.mu.Lock()
	canceled := append([]string(nil), dispB.canceled...)
	dispB.mu.Unlock()
	if !reflect.DeepEqual(canceled, []string{targetHash}) {
		t.Fatalf("期望回滚取消孤儿下载 %s，实际 canceled=%v", targetHash, canceled)
	}
}

// TestBatch3E_R14_07_CrossUserDuplicateIsolationAndNoPeerLeak 验证：
// 不同普通用户可为同一媒体各自创建独立订阅，互不锁死也不泄露他人订阅 ID 与名称；
// 同一用户重复订阅仍精准判重。
func TestBatch3E_R14_07_CrossUserDuplicateIsolationAndNoPeerLeak(t *testing.T) {
	srv, database, _, _, cleanup := newStage2SecurityServer(t, "batch3e_dup_apitok", nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()

	const passA = "Batch3EAlicePass123!"
	const passB = "Batch3EBobPass123!"
	hA, _ := auth.HashPassword(passA)
	hB, _ := auth.HashPassword(passB)
	uA, err := database.CreateUser(ctx, &db.User{Name: "batch3e_alice", HashedPassword: hA, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	uB, err := database.CreateUser(ctx, &db.User{Name: "batch3e_bob", HashedPassword: hB, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	tokA, _ := loginUserTokens(t, ts.URL, uA.Name, passA)
	tokB, _ := loginUserTokens(t, ts.URL, uB.Name, passB)

	movie := map[string]any{
		"name":   "CrossUserMovie",
		"type":   "电影",
		"year":   "2026",
		"tmdbid": 884201,
		"poster": "/batch3e_crossuser.jpg",
	}
	codeA, bodyA := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", tokA, movie)
	var addA struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(bodyA, &addA)
	if codeA != http.StatusOK || !addA.Success || addA.Data.ID <= 0 {
		t.Fatalf("alice create failed: code=%d body=%s", codeA, string(bodyA))
	}

	// Bob 订阅同一部电影应成功创建独立订阅
	codeB, bodyB := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", tokB, movie)
	var addB struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(bodyB, &addB)
	if codeB != http.StatusOK || !addB.Success || addB.Data.ID <= 0 || addB.Data.ID == addA.Data.ID {
		t.Fatalf("bob 应能独立订阅同媒体且互不阻塞: code=%d body=%s", codeB, string(bodyB))
	}

	// Alice 再次提交同一媒体仍应被同用户防重拦截，且仅提示本人订阅 ID
	codeA2, bodyA2 := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", tokA, movie)
	var addA2 struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(bodyA2, &addA2)
	if codeA2 != http.StatusOK || addA2.Success || addA2.Message != fmt.Sprintf("该媒体已存在订阅（#%d CrossUserMovie）", addA.Data.ID) {
		t.Fatalf("同用户重复订阅应被拦截并仅返回本人 ID: code=%d body=%s", codeA2, string(bodyA2))
	}
}

// TestBatch3E_R14_08_DefaultSubscribeTemplateConsumedAndOverridable 验证：
// DefaultTvSubscribeConfig / DefaultMovieSubscribeConfig 在后端新建订阅时真实消费，
// 且用户显式传参（含显式 false）优先覆盖默认模板。
func TestBatch3E_R14_08_DefaultSubscribeTemplateConsumedAndOverridable(t *testing.T) {
	srv, _, boot, _, cleanup := newStage2SecurityServer(t, "batch3e_tpl_apitok", nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()

	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	tvTpl := map[string]any{
		"include":               "DefaultTVInclude",
		"exclude":               "DefaultTVExclude",
		"resolution":            "1080p",
		"quality":               "WEB-DL",
		"best_version":          true,
		"hold_for_best_version": true,
		"custom_words":          "Foo => Bar",
	}
	if code, body := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/system/setting/DefaultTvSubscribeConfig", adminJWT, tvTpl); code != http.StatusOK {
		t.Fatalf("save tv default template failed: code=%d body=%s", code, string(body))
	}
	movieTpl := map[string]any{
		"include":    "DefaultMovieInclude",
		"resolution": "2160p",
	}
	if code, body := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/system/setting/DefaultMovieSubscribeConfig", adminJWT, movieTpl); code != http.StatusOK {
		t.Fatalf("save movie default template failed: code=%d body=%s", code, string(body))
	}

	// 1. TV 新建不传规则字段 -> 自动应用 DefaultTvSubscribeConfig
	code1, body1 := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", adminJWT, map[string]any{
		"name":          "DefaultTplTVShow",
		"type":          "电视剧",
		"year":          "2026",
		"tmdbid":        885301,
		"season":        1,
		"total_episode": 12,
	})
	var res1 struct {
		Success bool `json:"success"`
		Data    struct{ ID int64 `json:"id"` } `json:"data"`
	}
	_ = json.Unmarshal(body1, &res1)
	if code1 != http.StatusOK || !res1.Success || res1.Data.ID <= 0 {
		t.Fatalf("add tv sub failed: code=%d body=%s", code1, string(body1))
	}
	got1, err := srv.deps.SubscribeRepo.GetSubscribe(ctx, res1.Data.ID)
	if err != nil || got1 == nil {
		t.Fatalf("GetSubscribe 1: %v", err)
	}
	if got1.Include != "DefaultTVInclude" || got1.Exclude != "DefaultTVExclude" || got1.Resolution != "1080p" ||
		got1.Quality != "WEB-DL" || !got1.BestVersion || !got1.HoldForBestVersion || got1.CustomWords != "Foo => Bar" {
		t.Fatalf("未按预期消费 DefaultTvSubscribeConfig: %+v", got1)
	}

	// 2. TV 新建显式覆盖部分字段（含显式 best_version=false）-> 显式入参优先，未传字段仍走默认模板
	code2, body2 := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", adminJWT, map[string]any{
		"name":          "OverrideTplTVShow",
		"type":          "电视剧",
		"year":          "2026",
		"tmdbid":        885302,
		"season":        1,
		"total_episode": 12,
		"include":       "ExplicitInclude",
		"best_version":  false,
	})
	var res2 struct {
		Success bool `json:"success"`
		Data    struct{ ID int64 `json:"id"` } `json:"data"`
	}
	_ = json.Unmarshal(body2, &res2)
	if code2 != http.StatusOK || !res2.Success || res2.Data.ID <= 0 {
		t.Fatalf("add override tv sub failed: code=%d body=%s", code2, string(body2))
	}
	got2, err := srv.deps.SubscribeRepo.GetSubscribe(ctx, res2.Data.ID)
	if err != nil || got2 == nil {
		t.Fatalf("GetSubscribe 2: %v", err)
	}
	if got2.Include != "ExplicitInclude" || got2.BestVersion || got2.Resolution != "1080p" || got2.Exclude != "DefaultTVExclude" {
		t.Fatalf("显式覆写与默认兜底不符合预期: include=%q best=%v res=%q exclude=%q",
			got2.Include, got2.BestVersion, got2.Resolution, got2.Exclude)
	}

	// 3. Movie 新建独立消费 DefaultMovieSubscribeConfig
	code3, body3 := batch3EDoJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe", adminJWT, map[string]any{
		"name":   "DefaultTplMovie",
		"type":   "电影",
		"year":   "2026",
		"tmdbid": 885303,
	})
	var res3 struct {
		Success bool `json:"success"`
		Data    struct{ ID int64 `json:"id"` } `json:"data"`
	}
	_ = json.Unmarshal(body3, &res3)
	if code3 != http.StatusOK || !res3.Success || res3.Data.ID <= 0 {
		t.Fatalf("add movie sub failed: code=%d body=%s", code3, string(body3))
	}
	got3, _ := srv.deps.SubscribeRepo.GetSubscribe(ctx, res3.Data.ID)
	if got3 == nil || got3.Include != "DefaultMovieInclude" || got3.Resolution != "2160p" {
		t.Fatalf("未按预期消费 DefaultMovieSubscribeConfig: %+v", got3)
	}
}

// TestBatch3E_R14_10_ClearProgressResetsHoldDecisionAndManualTotalLock 验证：
// clear-progress 将 H 态退回 R 态、清空 DecisionSummary（含 HoldMode）与 manual_total_episode 锁，同时保留 S 暂停态。
func TestBatch3E_R14_10_ClearProgressResetsHoldDecisionAndManualTotalLock(t *testing.T) {
	srv, _, boot, _, cleanup := newStage2SecurityServer(t, "batch3e_clr_apitok", nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()

	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	holdID, err := srv.deps.SubscribeRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "ClearHoldShow",
		Type:               domain.MediaTypeTV,
		Year:               "2026",
		TMDBID:             886401,
		Season:             1,
		TotalEpisode:       10,
		StartEpisode:       1,
		LackEpisode:        0,
		CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
		State:              chain.SubscribeStateHold,
		Username:           boot.Superuser,
		ManualTotalEpisode: true,
		HoldForBestVersion: true,
		DecisionSummary: &chain.SubscribeDecisionHistory{
			HoldMode: true,
			Rounds:   []chain.DecisionRoundSummary{{RoundID: "old-hold-round", Trigger: "schedule"}},
		},
	})
	if err != nil || holdID <= 0 {
		t.Fatalf("seed hold sub failed: id=%d err=%v", holdID, err)
	}

	code, body := batch3EDoJSON(t, http.MethodPost, fmt.Sprintf("%s/api/v1/subscribe/%d/clear-progress", ts.URL, holdID), adminJWT, nil)
	if code != http.StatusOK {
		t.Fatalf("clear-progress status=%d body=%s", code, string(body))
	}
	after, err := srv.deps.SubscribeRepo.GetSubscribe(ctx, holdID)
	if err != nil || after == nil {
		t.Fatalf("read after failed: %v", err)
	}
	holdModeLeft := after.DecisionSummary != nil && after.DecisionSummary.HoldMode
	if after.State != chain.SubscribeStateRunning || after.LackEpisode != 10 || after.ManualTotalEpisode || holdModeLeft {
		t.Fatalf("期望 clear-progress 重置为 state=R lack=10 manual=false hold_mode=false，实际 state=%s lack=%d manual=%v ds=%+v",
			after.State, after.LackEpisode, after.ManualTotalEpisode, after.DecisionSummary)
	}
	if after.DecisionSummary == nil || len(after.DecisionSummary.Rounds) != 1 {
		t.Fatalf("期望 clear-progress 清除 HoldMode 同时保留历史决策 Rounds，实际 ds=%+v", after.DecisionSummary)
	}

	// 回归校验：暂停态 S 调用 clear-progress 仍保留 S
	pausedID, err := srv.deps.SubscribeRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "ClearPausedShow",
		Type:              domain.MediaTypeTV,
		Year:              "2026",
		TMDBID:            886402,
		Season:            1,
		TotalEpisode:      6,
		StartEpisode:      1,
		LackEpisode:       0,
		CompletedEpisodes: []int{1, 2, 3, 4, 5, 6},
		State:             chain.SubscribeStatePaused,
		Username:          boot.Superuser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pCode, pBody := batch3EDoJSON(t, http.MethodPost, fmt.Sprintf("%s/api/v1/subscribe/%d/clear-progress", ts.URL, pausedID), adminJWT, nil); pCode != http.StatusOK {
		t.Fatalf("clear-progress paused failed: %d %s", pCode, string(pBody))
	}
	afterPaused, _ := srv.deps.SubscribeRepo.GetSubscribe(ctx, pausedID)
	if afterPaused == nil || afterPaused.State != chain.SubscribeStatePaused || afterPaused.LackEpisode != 6 {
		t.Fatalf("暂停态 clear-progress 应保留 S 并重置缺集=6，实际=%+v", afterPaused)
	}
}

// TestBatch3E_R14_11_MediaQueryEpisodeGroupTristateAndTypeFilter 验证：
// GET /subscribe/media/{mediaid} 对 episode_group 遵循三态契约（省略不限、显式空串仅默认组、显式非空精确匹配），
// 且支持按 type/mtype 区分同 TMDBID 的电影与剧集。
func TestBatch3E_R14_11_MediaQueryEpisodeGroupTristateAndTypeFilter(t *testing.T) {
	srv, _, boot, _, cleanup := newStage2SecurityServer(t, "batch3e_media_apitok", nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()

	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	eg := "grp_special_cour"
	tvSubID, err := srv.deps.SubscribeRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "MediaGroupShow",
		Type:         domain.MediaTypeTV,
		Year:         "2026",
		TMDBID:       887501,
		Season:       1,
		TotalEpisode: 8,
		LackEpisode:  8,
		State:        chain.SubscribeStateRunning,
		Username:     boot.Superuser,
		EpisodeGroup: &eg,
	})
	if err != nil || tvSubID <= 0 {
		t.Fatalf("seed tv sub failed: id=%d err=%v", tvSubID, err)
	}

	queryID := func(rawURL string) int64 {
		code, body := batch3EDoJSON(t, http.MethodGet, rawURL, adminJWT, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s failed: code=%d body=%s", rawURL, code, string(body))
		}
		var out *struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s failed: %v body=%s", rawURL, err, string(body))
		}
		if out == nil {
			return 0
		}
		return out.ID
	}

	base := ts.URL + "/api/v1/subscribe/media/tmdb:887501?season=1"
	// 1. 省略 episode_group -> 不限制剧集组，应命中 grp_special_cour 订阅
	if got := queryID(base); got != tvSubID {
		t.Fatalf("省略 episode_group 应命中剧集组订阅 id=%d，实际=%d", tvSubID, got)
	}
	// 2. 显式非空 episode_group -> 精确匹配
	if got := queryID(base + "&episode_group=" + eg); got != tvSubID {
		t.Fatalf("显式非空 episode_group 应命中 id=%d，实际=%d", tvSubID, got)
	}
	// 3. 显式空串 episode_group= -> 仅匹配默认空分组，应返回 null (0)
	if got := queryID(base + "&episode_group="); got != 0 {
		t.Fatalf("显式空串 episode_group= 不应命中自定义剧集组订阅，实际=%d", got)
	}

	// 4. 媒体类型过滤（同 TMDBID 电影与剧集区分）
	movieSubID, err := srv.deps.SubscribeRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:        "SameTMDBMovie",
		Type:        domain.MediaTypeMovie,
		Year:        "2026",
		TMDBID:      887501,
		LackEpisode: 1,
		State:       chain.SubscribeStateRunning,
		Username:    boot.Superuser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := queryID(ts.URL + "/api/v1/subscribe/media/tmdb:887501?type=movie"); got != movieSubID {
		t.Fatalf("type=movie 应命中电影订阅 id=%d，实际=%d", movieSubID, got)
	}
	if got := queryID(base + "&type=tv"); got != tvSubID {
		t.Fatalf("type=tv 应命中剧集订阅 id=%d，实际=%d", tvSubID, got)
	}
}
