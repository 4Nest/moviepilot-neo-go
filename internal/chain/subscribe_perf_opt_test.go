package chain

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestSubscribeChain_RSSGlobalMissPreventsCartesianThrashing(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	// 创建 80 个活跃订阅 × 700 条不相关 RSS 种子 = 56,000 对（超过旧版 maxRSSMissEntries=50,000）
	const numSubs = 80
	const numItems = 700
	subs := make([]*SubscribeRecord, 0, numSubs)
	for i := 1; i <= numSubs; i++ {
		sub := &SubscribeRecord{
			Name:  fmt.Sprintf("TargetShowAlpha%03d", i),
			Type:  domain.MediaTypeTV,
			State: SubscribeStateRunning,
		}
		id, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe #%d 失败: %v", i, err)
		}
		sub.ID = id
		subs = append(subs, sub)
	}

	torrents := make([]domain.TorrentInfo, 0, numItems)
	for i := 0; i < numItems; i++ {
		torrents = append(torrents, domain.TorrentInfo{
			SiteID:   1,
			Title:    fmt.Sprintf("Unmatched.Series.%04d.S01E01.1080p.WEB-DL-GRP", i),
			InfoHash: fmt.Sprintf("%040x", i+1),
		})
	}

	rec := &countingRSSRecognizer{base: metainfo.NewEngine(metainfo.ParseOptions{})}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		Recognizer: rec,
	})

	// 第 1 轮：全部评估并写入一维条目级全局负缓存（700 条而非 56,000 条）
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, subs); err != nil {
		t.Fatalf("round 1 失败: %v", err)
	}
	sc.rssMu.Lock()
	globalLen := len(sc.rssGlobalMiss)
	pairLen := len(sc.rssMissMap)
	sc.rssMu.Unlock()
	if globalLen != numItems {
		t.Fatalf("期望一维全局负缓存记录 %d 条，实际=%d", numItems, globalLen)
	}
	if pairLen != 0 {
		t.Fatalf("全批未命中的条目不应膨胀 S×T 笛卡尔积 rssMissMap，实际 len=%d", pairLen)
	}

	// 第 2 轮：相同 700 条进入，必须 100% 命中 rssGlobalMiss，0 次词法解析，绝不发生缓存颠簸！
	rec.parseCalls.Store(0)
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, subs); err != nil {
		t.Fatalf("round 2 失败: %v", err)
	}
	if got := rec.parseCalls.Load(); got != 0 {
		t.Fatalf("第 2 轮应 100%% 命中一维全局负缓存且 0 次解析，实际 parseCalls=%d", got)
	}

	// 修改第 1 个订阅名称使其匹配第 0 条种子：规则快照摘要变化，自动穿透全局负缓存重新匹配
	subs[0].Name = "Unmatched Series 0000"
	if err := subRepo.SaveSubscribe(ctx, subs[0]); err != nil {
		t.Fatal(err)
	}
	rec.parseCalls.Store(0)
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, subs); err != nil {
		t.Fatalf("round 3 失败: %v", err)
	}
	if rec.parseCalls.Load() == 0 {
		t.Fatal("订阅名称变更后规则摘要应变化并触发重新评估")
	}
}

func TestMetadataAggregatorAdapter_GetMediaDetailIsLightweightWithoutSeasonCalendar(t *testing.T) {
	var seasonHits atomic.Int32
	var tvDetailAppend atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/season/") {
			seasonHits.Add(1)
			_, _ = w.Write([]byte(`{"season_number":1,"episodes":[]}`))
			return
		}
		if r.URL.Path == "/tv/99901" {
			tvDetailAppend.Store(r.URL.Query().Get("append_to_response"))
			_, _ = w.Write([]byte(`{
				"id": 99901,
				"name": "测试剧集",
				"original_name": "Test Show",
				"first_air_date": "2025-01-01",
				"status": "Returning Series",
				"in_production": true,
				"number_of_seasons": 2,
				"number_of_episodes": 24,
				"seasons": [{"season_number": 1, "episode_count": 12}, {"season_number": 2, "episode_count": 12}],
				"external_ids": {"imdb_id": "tt9990101"},
				"translations": {"translations": [{"iso_639_1": "en", "data": {"name": "Test Show EN"}}]}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)

	info, err := adapter.GetMediaDetail(context.Background(), metadata.SourceTMDB, "99901", domain.MediaTypeTV)
	if err != nil || info == nil {
		t.Fatalf("GetMediaDetail 失败: info=%+v err=%v", info, err)
	}
	if seasonHits.Load() != 0 {
		t.Fatalf("GetMediaDetail 不应触发多余 /season/1 日历请求，实际请求次数=%d", seasonHits.Load())
	}
	gotAppend, _ := tvDetailAppend.Load().(string)
	if strings.Contains(gotAppend, "credits") || strings.Contains(gotAppend, "recommendations") {
		t.Fatalf("GetMediaDetail 应走 Lightweight 模式而非拉取 credits/recommendations: append_to_response=%q", gotAppend)
	}
	if info.EnTitle != "Test Show" || info.IMDBID != "tt9990101" || len(info.Seasons[2]) != 12 {
		t.Fatalf("Lightweight 详情应保留英文名/IMDb/季集数: %+v", info)
	}
}

func TestDBSubscribeRepository_CompactDecisionCacheAndBatchLiteByIDs(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	id1, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:  "CompactOne",
		Type:  domain.MediaTypeMovie,
		State: SubscribeStateRunning,
		DecisionSummary: &SubscribeDecisionHistory{
			Rounds: []DecisionRoundSummary{{
				RoundID:    "r1",
				Trigger:    "schedule",
				Timestamp:  time.Now().UTC(),
				TotalFound: 5,
				Candidates: []CandidateDecisionRecord{{CandidateID: "c1", Title: "Heavy.Candidate"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:  "CompactTwo",
		Type:  domain.MediaTypeTV,
		State: SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 列表紧凑查询命中内存缓存且保留轮次统计、省略 candidates
	list, err := subRepo.ListAllSubscribesCompactDecisions(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAllSubscribesCompactDecisions 异常: len=%d err=%v", len(list), err)
	}
	if list[0].DecisionSummary == nil || len(list[0].DecisionSummary.Rounds) != 1 || list[0].DecisionSummary.Rounds[0].TotalFound != 5 {
		t.Fatalf("紧凑摘要应保留轮次统计: %+v", list[0].DecisionSummary)
	}
	if len(list[0].DecisionSummary.Rounds[0].Candidates) != 0 {
		t.Fatalf("紧凑摘要应省略 candidates: %+v", list[0].DecisionSummary.Rounds[0].Candidates)
	}

	// 2. SaveSubscribeWithoutDecision 不得把 compactDecCache 清空为 nil
	liteSub, err := subRepo.GetSubscribeLite(ctx, id1)
	if err != nil || liteSub == nil {
		t.Fatalf("GetSubscribeLite 失败: %v", err)
	}
	liteSub.Name = "CompactOneRenamed"
	if err := subRepo.SaveSubscribeWithoutDecision(ctx, liteSub); err != nil {
		t.Fatalf("SaveSubscribeWithoutDecision 失败: %v", err)
	}
	list2, err := subRepo.ListAllSubscribesCompactDecisions(ctx)
	if err != nil || len(list2) != 2 || list2[0].Name != "CompactOneRenamed" {
		t.Fatalf("SaveSubscribeWithoutDecision 后重读失败: %+v err=%v", list2, err)
	}
	if list2[0].DecisionSummary == nil || len(list2[0].DecisionSummary.Rounds) != 1 {
		t.Fatalf("SaveSubscribeWithoutDecision 不应覆盖紧凑决策缓存: %+v", list2[0].DecisionSummary)
	}

	// 3. 批量轻量查询 GetSubscribesLiteByIDs
	byID, err := subRepo.GetSubscribesLiteByIDs(ctx, []int64{id1, id2, 999999})
	if err != nil || len(byID) != 2 || byID[id1].Name != "CompactOneRenamed" || byID[id2].Name != "CompactTwo" {
		t.Fatalf("GetSubscribesLiteByIDs 返回异常: got=%+v err=%v", byID, err)
	}
	if byID[id1].DecisionSummary != nil {
		t.Fatal("GetSubscribesLiteByIDs 不应加载巨型 DecisionSummary")
	}

	// 4. GetSubscribeCompactDecision + InvalidateCompactDecisionCache + ClearCompactDecisionCache
	dec, err := subRepo.GetSubscribeCompactDecision(ctx, id1)
	if err != nil || dec == nil || len(dec.Rounds) != 1 {
		t.Fatalf("GetSubscribeCompactDecision 异常: dec=%+v err=%v", dec, err)
	}
	subRepo.InvalidateCompactDecisionCache(id1)
	subRepo.compactDecMu.RLock()
	_, stillCached := subRepo.compactDecCache[id1]
	subRepo.compactDecMu.RUnlock()
	if stillCached {
		t.Fatal("InvalidateCompactDecisionCache 应移除对应缓存条目")
	}
	subRepo.ClearCompactDecisionCache()
	subRepo.compactDecMu.RLock()
	cacheLen := len(subRepo.compactDecCache)
	subRepo.compactDecMu.RUnlock()
	if cacheLen != 0 {
		t.Fatalf("ClearCompactDecisionCache 应清空缓存，实际 len=%d", cacheLen)
	}
}

func TestSubscribeChain_RSSGlobalMissIsolatesCrossSiteAllowedReleases(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	// 订阅仅允许站点 2（Sites=[2]）
	sub := &SubscribeRecord{
		Name:  "CrossSeedShow",
		Type:  domain.MediaTypeTV,
		State: SubscribeStateRunning,
		Sites: []int64{2},
	}
	id, err := subRepo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	sub.ID = id

	rec := &countingRSSRecognizer{base: metainfo.NewEngine(metainfo.ParseOptions{})}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		Recognizer: rec,
	})

	// 第 1 轮：站点 1 发布 InfoHash=aaaa... 的种子 -> 被站点白名单拒掉，写入 SiteID=1 的全局负缓存
	site1Torrent := domain.TorrentInfo{
		SiteID:   1,
		Title:    "CrossSeedShow.S01E01.1080p.WEB-DL-GRP",
		InfoHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{site1Torrent}, []*SubscribeRecord{sub}); err != nil {
		t.Fatal(err)
	}

	// 第 2 轮：站点 2 随后发布相同 InfoHash 的辅种 -> 绝不能被站点 1 的全局负缓存或 per-sub miss 误杀！
	rec.parseCalls.Store(0)
	site2Torrent := site1Torrent
	site2Torrent.SiteID = 2
	if _, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{site2Torrent}, []*SubscribeRecord{sub}); err != nil {
		t.Fatal(err)
	}
	if rec.parseCalls.Load() == 0 {
		t.Fatal("站点 2 的同 InfoHash 辅种不应被站点 1 的 rssGlobalMiss 误杀")
	}
}

func TestMetadataAggregatorAdapter_ForceRefreshLiteInvalidatesStaleFullKey(t *testing.T) {
	var epCount atomic.Int32
	epCount.Store(12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/tv/88801" {
			n := epCount.Load()
			_, _ = fmt.Fprintf(w, `{
				"id": 88801,
				"name": "刷新测试剧",
				"original_name": "Refresh Show",
				"first_air_date": "2025-01-01",
				"number_of_seasons": 1,
				"number_of_episodes": %d,
				"seasons": [{"season_number": 1, "episode_count": %d}]
			}`, n, n)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)

	// 1. 先经由详情页（full 模式）缓存 12 集
	fullRes, err := tmdbCli.GetDetail(context.Background(), domain.MediaTypeTV, 88801, 0, "")
	if err != nil || fullRes == nil || len(fullRes.Media.Seasons[1]) != 12 {
		t.Fatalf("首次 full 查询异常: res=%+v err=%v", fullRes, err)
	}

	// 2. TMDB 集数更新为 16 集，触发订阅强制刷新（Lightweight+ForceRefresh）
	epCount.Store(16)
	refreshed, err := adapter.RefreshMediaDetail(context.Background(), metadata.SourceTMDB, "88801", domain.MediaTypeTV)
	if err != nil || refreshed == nil || len(refreshed.Seasons[1]) != 16 {
		t.Fatalf("RefreshMediaDetail 应返回最新 16 集: got=%+v err=%v", refreshed, err)
	}

	// 3. 紧接着常规 GetMediaDetail（Lightweight）绝不能被旧的 12 集 fullKey 缓存遮蔽！
	after, err := adapter.GetMediaDetail(context.Background(), metadata.SourceTMDB, "88801", domain.MediaTypeTV)
	if err != nil || after == nil || len(after.Seasons[1]) != 16 {
		t.Fatalf("强制刷新后 GetMediaDetail 应命中最新 16 集而非旧 fullKey: got=%+v err=%v", after, err)
	}
}
