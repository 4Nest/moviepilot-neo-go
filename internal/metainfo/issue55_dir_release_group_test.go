package metainfo

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue55_DirReleaseGroupParityWithAndWithoutSeason(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()

	media := &domain.MediaInfo{
		Title:  "世界尽头的圣骑士",
		Year:   "2021",
		Season: intPtr(1),
		Type:   domain.MediaTypeTV,
	}
	tpl := "{{title}} ({{year}})/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if videoCodec %}.{{videoCodec}}{% endif %}{% if releaseGroup %}.{{releaseGroup}}{% endif %}{{fileExt}}"

	cases := []struct {
		name       string
		flatPath   string
		seasonPath string
		wantTeam   string
		wantSource string
		wantRender string
	}{
		{
			name:       "BDrip_prefix_and_73ACG_superscript",
			flatPath:   "/downloads/[BDrip] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/[BDrip] Saihate no Paladin [7³ACG]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.7³ACG.mkv",
		},
		{
			name:       "BDrip_prefix_and_73ACG_ascii",
			flatPath:   "/downloads/[BDrip] Saihate no Paladin [73ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/[BDrip] Saihate no Paladin [73ACG]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "73ACG",
			wantSource: "73ACG",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.73ACG.mkv",
		},
		{
			name:       "LoliHouse_and_73ACG_tail_priority",
			flatPath:   "/downloads/[LoliHouse] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/[LoliHouse] Saihate no Paladin [7³ACG]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.7³ACG.mkv",
		},
		{
			name:       "LoliHouse_only",
			flatPath:   "/downloads/[LoliHouse] Saihate no Paladin/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/[LoliHouse] Saihate no Paladin/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "LoliHouse",
			wantSource: "LoliHouse",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.LoliHouse.mkv",
		},
		{
			name:       "SweetSub_and_LoliHouse_joint",
			flatPath:   "/downloads/[SweetSub&LoliHouse] Saihate no Paladin/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/[SweetSub&LoliHouse] Saihate no Paladin/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "SweetSub&LoliHouse",
			wantSource: "SweetSub&LoliHouse",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.SweetSub&LoliHouse.mkv",
		},
		{
			name:       "Title_year_and_73ACG",
			flatPath:   "/downloads/Saihate no Paladin (2021) [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			seasonPath: "/downloads/Saihate no Paladin (2021) [7³ACG]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
			wantRender: "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.7³ACG.mkv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flatPM, err := eng.Parse(ctx, tc.flatPath, "", nil, true)
			if err != nil {
				t.Fatalf("Parse(flatPath) failed: %v", err)
			}
			seasonPM, err := eng.Parse(ctx, tc.seasonPath, "", nil, true)
			if err != nil {
				t.Fatalf("Parse(seasonPath) failed: %v", err)
			}

			if flatPM.ResourceTeam != tc.wantTeam || flatPM.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("flat mismatch: team=%q source=%q, want (%q, %q)", flatPM.ResourceTeam, flatPM.ReleaseGroupSource, tc.wantTeam, tc.wantSource)
			}
			if seasonPM.ResourceTeam != tc.wantTeam || seasonPM.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("season mismatch: team=%q source=%q, want (%q, %q)", seasonPM.ResourceTeam, seasonPM.ReleaseGroupSource, tc.wantTeam, tc.wantSource)
			}

			flatCtx := BuildRenameContext(flatPM, media, ".mkv")
			seasonCtx := BuildRenameContext(seasonPM, media, ".mkv")
			if flatCtx["releaseGroup"] != tc.wantSource || seasonCtx["releaseGroup"] != tc.wantSource {
				t.Fatalf("releaseGroup context mismatch: flat=%v season=%v want=%q", flatCtx["releaseGroup"], seasonCtx["releaseGroup"], tc.wantSource)
			}

			flatOut, err := RenderRenamePath(tpl, flatCtx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(flat) failed: %v", err)
			}
			seasonOut, err := RenderRenamePath(tpl, seasonCtx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(season) failed: %v", err)
			}
			if flatOut != tc.wantRender || seasonOut != tc.wantRender {
				t.Fatalf("render mismatch:\nflat:   %s\nseason: %s\nwant:   %s", flatOut, seasonOut, tc.wantRender)
			}
		})
	}
}

func TestIssue55_FileReleaseGroupTakesPrecedence(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()

	cases := []struct {
		name     string
		path     string
		wantTeam string
	}{
		{
			name:     "Anime_file_group_kept",
			path:     "/downloads/[BDrip] Saihate no Paladin [7³ACG]/[LoliHouse] Saihate no Paladin - 01 [1080p].mkv",
			wantTeam: "LoliHouse",
		},
		{
			name:     "Scene_file_group_kept",
			path:     "/downloads/[LoliHouse] Saihate no Paladin/Saihate.no.Paladin.S01E01.1080p.WEB-DL.H264.AAC-ADWeb.mkv",
			wantTeam: "ADWeb",
		},
		{
			name:     "Domestic_file_group_kept",
			path:     "/downloads/[7³ACG] 凡人修仙传/凡人修仙传.S01E01.1080p.WEB-DL.H265.AAC-HHWEB.mkv",
			wantTeam: "HHWEB",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := eng.Parse(ctx, tc.path, "", nil, true)
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if pm.ResourceTeam != tc.wantTeam {
				t.Fatalf("want ResourceTeam=%q, got %q", tc.wantTeam, pm.ResourceTeam)
			}
		})
	}
}

func TestIssue55_DirBoundaryFalsePositiveGuards(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()

	cases := []struct {
		name string
		path string
	}{
		// 1. 显式锚点防误判
		{
			name: "Anchor_tmdbid_hyphen_no_year",
			path: "/movies/Inception [tmdbid-27205]/Inception.2010.1080p.mkv",
		},
		{
			name: "Anchor_tmdbid_eq",
			path: "/movies/Inception [tmdbid=27205]/Inception.2010.1080p.mkv",
		},
		{
			name: "Anchor_tmdb_braced",
			path: "/movies/Inception {tmdb-27205}/Inception.2010.1080p.mkv",
		},
		{
			name: "Anchor_douban",
			path: "/movies/Inception [douban-123]/Inception.2010.1080p.mkv",
		},
		{
			name: "Anchor_bangumi",
			path: "/anime/Saihate no Paladin [bangumi-123]/Saihate no Paladin S01E01.mkv",
		},
		{
			name: "Anchor_double_braced",
			path: "/movies/Inception {[tmdbid=27205;type=movie]}/Inception.2010.1080p.mkv",
		},
		// 2. 顶层挂载/分类目录不跨层污染 & 纯分类词排除
		{
			name: "Parent_Anime_category_no_climb",
			path: "/downloads/[Anime]/MyShow/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Parent_CN_Anime_category_no_climb",
			path: "/downloads/[番剧]/MyShow/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Parent_Movie_category_no_climb",
			path: "/downloads/[电影]/Inception/Inception.2010.1080p.mkv",
		},
		{
			name: "Parent_BD_with_Season_no_climb",
			path: "/downloads/[BD]/MyShow/Season 1/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Direct_Anime_category_bracket",
			path: "/downloads/[Anime]/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Direct_Movies_category_bracket",
			path: "/downloads/[Movies]/Inception.2010.1080p.mkv",
		},
		{
			name: "Direct_Series_category_bracket",
			path: "/downloads/[Series]/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Direct_Finished_category_bracket",
			path: "/downloads/[完结]/MyShow.S01E01.1080p.mkv",
		},
		{
			name: "Direct_Collection_category_bracket",
			path: "/downloads/[合集]/MyShow.S01E01.1080p.mkv",
		},
		// 3. 复合技术参数、字幕语言、集数范围、日期与版本标签不误判
		{
			name: "Tech_only_BDrip_1080p_x265_FLAC",
			path: "/downloads/[BDrip] Saihate no Paladin [1080p][x265.FLAC]/Saihate no Paladin S01E01-[1080p].mkv",
		},
		{
			name: "Compound_tech_1080p_dot_x265",
			path: "/downloads/MyShow [1080p.x265]/MyShow.S01E01.mkv",
		},
		{
			name: "Compound_tech_BDRip_space_1080p",
			path: "/downloads/MyShow [BDRip 1080p]/MyShow.S01E01.mkv",
		},
		{
			name: "Dynamic_range_HDR10_plus_DoVi_DV",
			path: "/downloads/MyShow [HDR10+][DoVi][DV]/MyShow.S01E01.mkv",
		},
		{
			name: "Subtitle_lang_tags",
			path: "/downloads/MyShow [CHS&JPN][GB][BIG5][简繁][简日双语][内封]/MyShow.S01E01.mkv",
		},
		{
			name: "Episode_range_and_pack_tags",
			path: "/downloads/MyShow [01-12][全12集][Fin][Complete]/MyShow.S01E01.mkv",
		},
		{
			name: "Date_season_and_OVA_OAD_tags",
			path: "/downloads/MyShow [2021.10][10月新番][OVA][OAD]/MyShow.S01E01.mkv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := eng.Parse(ctx, tc.path, "", nil, true)
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if pm.ResourceTeam != "" || pm.ReleaseGroupSource != "" {
				t.Fatalf("expected empty ResourceTeam and ReleaseGroupSource for %q, got team=%q source=%q",
					tc.path, pm.ResourceTeam, pm.ReleaseGroupSource)
			}
		})
	}
}

func intPtr(v int) *int {
	return &v
}
