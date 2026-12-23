package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type stubIssue281MetadataGW struct {
	detail *domain.MediaInfo
}

func (s *stubIssue281MetadataGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (s *stubIssue281MetadataGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return s.detail, nil
}

func (s *stubIssue281MetadataGW) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return s.detail, nil
}

func (s *stubIssue281MetadataGW) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}

func (s *stubIssue281MetadataGW) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (s *stubIssue281MetadataGW) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue281_SubscribeResolveMediaCopiesTopologyAndCheckSeasonOnly(t *testing.T) {
	eps260 := make([]int, 260)
	for i := range eps260 {
		eps260[i] = i + 1
	}

	// 1. resolveSubscribeSearchMediaContext 应透传 TMDB 的 NumberOfSeasons / NumberOfEpisodes / Seasons
	sc := NewSubscribeChain(SubscribeChainDeps{
		MediaChain: NewMediaChain(nil, &stubIssue281MetadataGW{
			detail: &domain.MediaInfo{
				Type:             domain.MediaTypeTV,
				Title:            "示例长篇动画",
				EnTitle:          "Example Star",
				Year:             "2020",
				TMDBID:           990281,
				NumberOfSeasons:  1,
				NumberOfEpisodes: 260,
				Seasons:          map[int][]int{1: eps260},
			},
		}),
	})
	subLong := &SubscribeRecord{
		ID:           281,
		Name:         "示例长篇动画",
		Year:         "2020",
		Type:         domain.MediaTypeTV,
		TMDBID:       990281,
		Season:       1,
		TotalEpisode: 260,
		State:        SubscribeStateRunning,
	}
	searchMedia, _, _ := sc.resolveSubscribeSearchMediaContext(context.Background(), subLong)
	if searchMedia.NumberOfSeasons != 1 || searchMedia.NumberOfEpisodes != 260 || len(searchMedia.Seasons[1]) != 260 {
		t.Fatalf("订阅搜索媒体上下文未透传季集拓扑元数据: seasons=%d episodes=%d s1=%d",
			searchMedia.NumberOfSeasons, searchMedia.NumberOfEpisodes, len(searchMedia.Seasons[1]))
	}

	// 2. checkSeasonOnly：单季 260 集 S01 订阅应放行「第4季 总第255集」与新更 E262，拦截 E999、S04整季包及多季剧 S02E45
	intPtr := func(v int) *int { return &v }

	tor255 := domain.TorrentInfo{
		Title:       "Example Star 2021 E255 2160p WEB-DL H265 AAC-DemoGroup",
		Description: "示例长篇动画 第4季 总第255集 *4K版*",
	}
	if ok, reason := checkSeasonOnly(subLong, tor255, metainfo.ParseTitle(tor255.Title, tor255.Description)); !ok {
		t.Fatalf("单季 260 集 S01 订阅应放行 第4季 总第255集，实际拒绝: %s", reason)
	}

	tor262 := domain.TorrentInfo{
		Title:       "Example Star 2021 E262 2160p WEB-DL H265 AAC-DemoGroup",
		Description: "示例长篇动画 第4季 总第262集 *4K版*",
	}
	if ok, reason := checkSeasonOnly(subLong, tor262, metainfo.ParseTitle(tor262.Title, tor262.Description)); !ok {
		t.Fatalf("单季 260 集 S01 订阅应放行新更集 E262，实际拒绝: %s", reason)
	}

	tor999 := domain.TorrentInfo{
		Title:       "Example Star 2021 E999 2160p WEB-DL H265 AAC-DemoGroup",
		Description: "示例长篇动画 第4季 总第999集",
	}
	if ok, _ := checkSeasonOnly(subLong, tor999, metainfo.ParseTitle(tor999.Title, tor999.Description)); ok {
		t.Fatalf("单季 260 集 S01 订阅必须拦截极端越界 E999")
	}

	torS04Pack := domain.TorrentInfo{
		Title:       "Example.Star.S04.Complete.2024.2160p.WEB-DL.H265-DemoGroup",
		Description: "示例长篇动画 第4季 全集",
	}
	if ok, _ := checkSeasonOnly(subLong, torS04Pack, &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Example Star", BeginSeason: intPtr(4),
	}); ok {
		t.Fatalf("S01 订阅必须拦截无集号的 S04 整季包，避免误展开覆盖 S01")
	}

	// 多季长剧（每季 50 集）S01 订阅遇到显式 S02E45（无「总第」绝对集号标记）必须继续拦截
	subMultiSeason50 := &SubscribeRecord{
		ID:           282,
		Name:         "示例双季长剧",
		Type:         domain.MediaTypeTV,
		Season:       1,
		TotalEpisode: 50,
		State:        SubscribeStateRunning,
	}
	if ok, _ := checkSeasonOnly(subMultiSeason50, domain.TorrentInfo{
		Title:       "Dual.Long.Show.S02E45.2025.1080p.WEB-DL-DemoGroup",
		Description: "示例双季长剧 第2季 第45集",
	}, &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Dual Long Show", BeginSeason: intPtr(2), BeginEpisode: intPtr(45),
	}); ok {
		t.Fatalf("多季剧每季 50 集的 S01 订阅必须拦截 S02E45")
	}

	// 普通 1 季 24 集短剧 S01 订阅遇到 S04E05 / S04 总第25集 必须继续拦截
	subShort24 := &SubscribeRecord{
		ID:           283,
		Name:         "示例短剧",
		Type:         domain.MediaTypeTV,
		Season:       1,
		TotalEpisode: 24,
		State:        SubscribeStateRunning,
	}
	if ok, _ := checkSeasonOnly(subShort24, domain.TorrentInfo{
		Title:       "Short.Drama.S04E05.2024.1080p.WEB-DL-DemoGroup",
		Description: "示例短剧 第4季 第5集",
	}, &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Short Drama", BeginSeason: intPtr(4), BeginEpisode: intPtr(5),
	}); ok {
		t.Fatalf("普通 1 季 24 集短剧 S01 订阅必须拦截 S04E05")
	}
}
