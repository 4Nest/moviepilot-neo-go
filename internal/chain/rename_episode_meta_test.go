package chain

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type renameEpStubMetaGW struct {
	calls atomic.Int32
	eps   []EpisodeAirDate
}

func (g *renameEpStubMetaGW) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *renameEpStubMetaGW) RecognizeMedia(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *renameEpStubMetaGW) GetMediaDetail(context.Context, string, string, domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *renameEpStubMetaGW) GetEpisodeAirDates(_ context.Context, tmdbID, bangumiID, season int, _ string) ([]EpisodeAirDate, error) {
	g.calls.Add(1)
	if tmdbID == 209867 && season == 1 {
		return g.eps, nil
	}
	return nil, nil
}
func (g *renameEpStubMetaGW) GetEpisodeGroups(context.Context, int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *renameEpStubMetaGW) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestEnrichRenameContextWithEpisodeMeta(t *testing.T) {
	gw := &renameEpStubMetaGW{
		eps: []EpisodeAirDate{
			{SeasonNumber: 1, EpisodeNumber: 1, Name: "冒险的终点", AirDate: "2023-09-29"},
			{SeasonNumber: 1, EpisodeNumber: 28, Name: "重逢时会难为情的", AirDate: "2024-03-22"},
		},
	}
	mc := NewMediaChain(nil, gw)
	s1, e28 := 1, 28
	pm := &domain.ParsedMedia{
		Type:          domain.MediaTypeTV,
		Title:         "葬送的芙莉莲",
		BeginSeason:   &s1,
		BeginEpisode:  &e28,
		SeasonEpisode: "S01E28",
	}
	media := &domain.MediaInfo{
		Type:   domain.MediaTypeTV,
		Title:  "葬送的芙莉莲",
		Year:   "2023",
		TMDBID: 209867,
	}

	// 1. 不含 episode_title/episode_date/season_year 的普通模板不得触发任何日历查询
	ctxPlain := metainfo.BuildRenameContext(pm, media, ".mkv")
	EnrichRenameContextWithEpisodeMeta(context.Background(), mc, metainfo.TVStandardFormat, ctxPlain, pm, media)
	if gw.calls.Load() != 0 {
		t.Fatalf("expected 0 GetEpisodeAirDates calls for standard template, got %d", gw.calls.Load())
	}

	// 2. 含 episode_title 的模板按需查询并回填单集名与播出日期
	tpl := "{{title}}/{{season_fmt}}/{{title}}.{{season_episode}}.{% if episode_title %}{{episode_title}}{% else %}第 {{episode}} 集{% endif %}{{fileExt}}"
	ctxWithEp := metainfo.BuildRenameContext(pm, media, ".mkv")
	EnrichRenameContextWithEpisodeMeta(context.Background(), mc, tpl, ctxWithEp, pm, media)
	if gw.calls.Load() != 1 {
		t.Fatalf("expected 1 GetEpisodeAirDates call, got %d", gw.calls.Load())
	}
	got, err := metainfo.RenderRenamePath(tpl, ctxWithEp, "")
	if err != nil {
		t.Fatalf("RenderRenamePath failed: %v", err)
	}
	want := "葬送的芙莉莲/S01/葬送的芙莉莲.S01E28.重逢时会难为情的.mkv"
	if got != want {
		t.Fatalf("RenderRenamePath = %q, want %q", got, want)
	}
	if ctxWithEp["episode_date"] != "2024-03-22" {
		t.Fatalf("episode_date = %v, want 2024-03-22", ctxWithEp["episode_date"])
	}
}
