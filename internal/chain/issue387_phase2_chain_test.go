package chain

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
)

type issue387StubLibChecker struct {
	presence LibraryPresence
	err      error
}

func (c *issue387StubLibChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	if c.err != nil {
		return LibraryPresence{}, c.err
	}
	return c.presence, nil
}

type issue387MemSubRepo struct {
	subs map[int64]*SubscribeRecord
}

func (r *issue387MemSubRepo) ListActiveSubscribes(context.Context) ([]*SubscribeRecord, error) {
	return nil, nil
}
func (r *issue387MemSubRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	if s, ok := r.subs[id]; ok {
		return cloneSubscribeRecordShallow(s), nil
	}
	return nil, nil
}
func (r *issue387MemSubRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	if r.subs == nil {
		r.subs = map[int64]*SubscribeRecord{}
	}
	if sub.ID <= 0 {
		sub.ID = int64(len(r.subs) + 1)
	}
	r.subs[sub.ID] = cloneSubscribeRecordShallow(sub)
	return sub.ID, nil
}
func (r *issue387MemSubRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.subs[sub.ID] = cloneSubscribeRecordShallow(sub)
	return nil
}
func (r *issue387MemSubRepo) ArchiveSubscribe(context.Context, *SubscribeRecord) error { return nil }
func (r *issue387MemSubRepo) IsDownloadBlacklisted(context.Context, string, time.Time) (bool, error) {
	return false, nil
}
func (r *issue387MemSubRepo) RecordDownloadFailure(context.Context, DownloadFailureRecord) error {
	return nil
}

func TestIssue387Phase2_ResolveSubscribeMissing_TVMovieBestVersionAndQueryFailure(t *testing.T) {
	ctx := context.Background()
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:            "default",
			Enabled:         true,
			UpgradeMinDelta: 10,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K", Resolutions: []string{"2160p"}},
				{Name: "1080p", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{Label: "HDR", Feature: "hdr10", Weight: 20},
			},
		},
	})

	topEnc := domain.EncodePriority(2, 0, 20)
	lowEnc := domain.EncodePriority(2, 1, 0)

	repo := &issue387MemSubRepo{
		subs: map[int64]*SubscribeRecord{
			101: {
				ID:                 101,
				Name:               "Demo Series",
				Year:               "2025",
				Type:               domain.MediaTypeTV,
				TMDBID:             202501,
				Season:             1,
				TotalEpisode:       5,
				ManualTotalEpisode: true,
				StartEpisode:       1,
				State:              SubscribeStateRunning,
				BestVersion:        true,
				FilterGroups:       []string{"default"},
				CompletedEpisodes:  []int{1, 2},
				EpisodePriority: map[string]int{
					"1": topEnc,
					"2": lowEnc,
				},
				Note: map[string]any{
					"manual_total_episode": true,
					"downloaded_episodes":  []int{3},
				},
			},
			102: {
				ID:                102,
				Name:              "Demo Movie",
				Year:              "2024",
				Type:              domain.MediaTypeMovie,
				TMDBID:            202402,
				State:             SubscribeStateRunning,
				BestVersion:       true,
				FilterGroups:      []string{"default"},
				CompletedEpisodes: []int{0},
				CurrentPriority:   lowEnc,
				EpisodePriority:   map[string]int{"0": lowEnc},
			},
		},
	}

	lib := &issue387StubLibChecker{
		presence: LibraryPresence{
			LiveQueried:    true,
			LibrarySource:  "mediaserver_live",
			MovieExists:    true,
			SeasonEpisodes: map[int][]int{1: {1, 4}},
		},
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		LibraryChecker: lib,
		Filter:         filterEng,
	})

	// 1. 剧集洗版严格口径（best_version_accept_downloaded=false）：
	// 期望集 [1..5]；已有集：媒体库 {1,4} ∪ 已下载/note {1,2,3} = {1,2,3,4}；
	// 仅第 1 集达到洗版顶档 -> pending={2,3,4}，缺失={2,3,4,5}
	resStrict, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:                 101,
		BestVersionAcceptDownloaded: false,
	}, nil)
	if err != nil {
		t.Fatalf("ResolveSubscribeMissing(strict) 失败: %v", err)
	}
	if !resStrict.ManualTotalEpisode || resStrict.EffectiveTotalEpisode != 5 {
		t.Fatalf("手动总集数应锁定为 5: %+v", resStrict)
	}
	if !reflect.DeepEqual(resStrict.LibraryEpisodes, []int{1, 4}) {
		t.Fatalf("LibraryEpisodes 期望 [1 4]，实际 %v", resStrict.LibraryEpisodes)
	}
	if !reflect.DeepEqual(resStrict.ExistingEpisodes, []int{1, 2, 3, 4}) {
		t.Fatalf("ExistingEpisodes 期望 [1 2 3 4]，实际 %v", resStrict.ExistingEpisodes)
	}
	if !reflect.DeepEqual(resStrict.BestVersionSatisfiedEpisodes, []int{1}) {
		t.Fatalf("BestVersionSatisfiedEpisodes 期望 [1]，实际 %v", resStrict.BestVersionSatisfiedEpisodes)
	}
	if !reflect.DeepEqual(resStrict.BestVersionPendingEpisodes, []int{2, 3, 4}) {
		t.Fatalf("BestVersionPendingEpisodes 期望 [2 3 4]，实际 %v", resStrict.BestVersionPendingEpisodes)
	}
	if !reflect.DeepEqual(resStrict.MissingEpisodes, []int{2, 3, 4, 5}) || resStrict.LackEpisode != 4 || resStrict.Complete {
		t.Fatalf("严格洗版缺集异常: missing=%v lack=%d complete=%v", resStrict.MissingEpisodes, resStrict.LackEpisode, resStrict.Complete)
	}

	// 2. 剧集洗版放宽口径（best_version_accept_downloaded=true）：已入库/已下载即不缺，仅缺第 5 集
	resAccept, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:                 101,
		BestVersionAcceptDownloaded: true,
	}, nil)
	if err != nil {
		t.Fatalf("ResolveSubscribeMissing(accept) 失败: %v", err)
	}
	if !reflect.DeepEqual(resAccept.MissingEpisodes, []int{5}) || resAccept.LackEpisode != 1 {
		t.Fatalf("best_version_accept_downloaded=true 期望仅缺 [5]，实际 %v", resAccept.MissingEpisodes)
	}

	// 3. 显式媒体参数 + totals_are_episode_numbers 差异口径（start=13, total=4 -> 期望 13..16）
	season1 := 1
	start13 := 13
	total4 := 4
	resSpan, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		Type:                    domain.MediaTypeTV,
		Title:                   "Explicit Show",
		TMDBID:                  999001,
		Season:                  &season1,
		StartEpisode:            &start13,
		TotalEpisode:            &total4,
		TotalsAreEpisodeNumbers: false,
	}, nil)
	if err != nil {
		t.Fatalf("显式参数查询失败: %v", err)
	}
	if resSpan.EffectiveTotalEpisode != 16 || !reflect.DeepEqual(resSpan.ExpectedEpisodes, []int{13, 14, 15, 16}) {
		t.Fatalf("期望 [13 14 15 16]，实际 total=%d expected=%v", resSpan.EffectiveTotalEpisode, resSpan.ExpectedEpisodes)
	}

	// 4. 电影洗版差异判定：存在但未洗版达标 -> strict 不完成，accept 完成
	resMovStrict, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:                 102,
		BestVersionAcceptDownloaded: false,
	}, nil)
	if err != nil {
		t.Fatalf("电影严格口径查询失败: %v", err)
	}
	if !resMovStrict.MovieExists || resMovStrict.Complete || resMovStrict.LackEpisode != 1 {
		t.Fatalf("电影未洗版达标且 accept=false 应返回 incomplete/lack=1: %+v", resMovStrict)
	}
	resMovAccept, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:                 102,
		BestVersionAcceptDownloaded: true,
	}, nil)
	if err != nil {
		t.Fatalf("电影放宽口径查询失败: %v", err)
	}
	if !resMovAccept.MovieExists || !resMovAccept.Complete || resMovAccept.LackEpisode != 0 {
		t.Fatalf("电影存在且 accept=true 应返回 complete/lack=0: %+v", resMovAccept)
	}

	// 5. 严格区分「媒体库查询失败」与「未找到/缺集」
	lib.err = errors.New("connection refused to http://media.example.invalid/emby?api_key=secret123")
	resFail, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:         101,
		RaiseOnQueryFailure: false,
	}, nil)
	if err != nil {
		t.Fatalf("RaiseOnQueryFailure=false 不应返回 error，实际: %v", err)
	}
	if !resFail.QueryFailed || resFail.QueryError == "" || resFail.Complete || resFail.LibrarySource != "failed" {
		t.Fatalf("查询失败必须显式标记 query_failed=true 且 complete=false: %+v", resFail)
	}
	if strings.Contains(resFail.QueryError, "secret123") {
		t.Fatalf("query_error 不得泄露敏感凭据: %q", resFail.QueryError)
	}

	if _, err := sc.ResolveSubscribeMissing(ctx, SubscribeMissingQuery{
		SubscribeID:         101,
		RaiseOnQueryFailure: true,
	}, nil); !errors.Is(err, ErrLibraryQueryFailed) {
		t.Fatalf("RaiseOnQueryFailure=true 必须返回 ErrLibraryQueryFailed，实际: %v", err)
	}
}

func TestIssue387Phase2_CandidateEvidenceAggregationAndSanitization(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	repo := &issue387MemSubRepo{
		subs: map[int64]*SubscribeRecord{
			201: {
				ID:   201,
				Name: "Evidence Show",
				Type: domain.MediaTypeTV,
				DecisionSummary: &SubscribeDecisionHistory{
					Rounds: []DecisionRoundSummary{
						{
							RoundID:   "r-1",
							Trigger:   "schedule",
							Timestamp: now.Add(-10 * time.Minute),
							Candidates: []CandidateDecisionRecord{
								{
									CandidateID:  "c1",
									Title:        "Evidence.Show.S01.全24集.Complete.1080p",
									Description:  "全24集完结 https://tracker.example.test/dl.php?id=9&passkey=deadbeef99 cookie=abc123 10.0.0.5",
									SiteName:     "SampleTracker",
									Enclosure:    "https://tracker.example.test/download.php?passkey=SHOULD_NEVER_LEAK",
									PageURL:      "https://tracker.example.test/details.php?token=TOPSECRET",
									Episodes:     []int{1, 24},
									IsSeasonPack: true,
									Outcome:      "selected",
									Reason:       "命中下载",
									Size:         1024 * 1024 * 500,
									Seeders:      42,
								},
							},
						},
					},
				},
			},
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})
	s1 := 1
	sc.RecordSubscribeCandidateEvidence(201, SubscribeCandidateEvidence{
		Title:           "Evidence.Show.S01E25.1080p",
		Description:     "加更第25集 passkey=leak_me_not token=tok999",
		SiteName:        "SampleTracker",
		Episodes:        []int{25},
		BeginSeason:     &s1,
		EndSeason:       &s1,
		SeasonList:      []int{1},
		TotalEpisode:    25,
		IsCompletedHint: false,
		MatchSource:     "rss",
		ResourceSource:  "rss",
		Size:            2048,
		Seeders:         15,
		PubDate:         now.Format(time.RFC3339),
	})

	items, err := sc.ListSubscribeCandidateEvidence(ctx, 201)
	if err != nil {
		t.Fatalf("ListSubscribeCandidateEvidence 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望聚合内存缓存 + 决策缓存共 2 条候选证据，实际 %d: %+v", len(items), items)
	}
	if items[0].MatchSource != "rss" || items[0].TotalEpisode != 25 || !reflect.DeepEqual(items[0].SeasonList, []int{1}) {
		t.Fatalf("首条内存 RSS 证据字段不符: %+v", items[0])
	}
	if !items[1].IsCompletedHint || items[1].TotalEpisode != 24 || items[1].MatchSource != "decision_cache" {
		t.Fatalf("次条决策缓存证据应识别完结提示与标注总集数 24: %+v", items[1])
	}
	for _, it := range items {
		blob := it.Title + "|" + it.Description + "|" + it.SiteName + "|" + it.Reason
		for _, forbidden := range []string{"deadbeef99", "abc123", "SHOULD_NEVER_LEAK", "TOPSECRET", "leak_me_not", "tok999", "10.0.0.5", "tracker.example.test"} {
			if strings.Contains(blob, forbidden) {
				t.Fatalf("候选证据泄露敏感内容 %q: %+v", forbidden, it)
			}
		}
	}
}
