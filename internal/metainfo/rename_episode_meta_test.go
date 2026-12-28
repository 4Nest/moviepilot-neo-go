package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuildRenameContextAndEpisodeMetaRendering(t *testing.T) {
	s1, e28, fps := 1, 28, 24
	pm := &domain.ParsedMedia{
		Type:          domain.MediaTypeTV,
		Title:         "葬送的芙莉莲",
		Year:          "2023",
		BeginSeason:   &s1,
		BeginEpisode:  &e28,
		SeasonEpisode: "S01E28",
		ResourcePix:   "1080p",
		ResourceType:  "WEB-DL",
		VideoEncode:   "H264",
		ResourceTeam:  "ANi",
		FPS:           &fps,
	}
	media := &domain.MediaInfo{
		Type:      domain.MediaTypeTV,
		Title:     "葬送的芙莉莲",
		Year:      "2023",
		TMDBID:    209867,
		BangumiID: 400602,
		Extra: map[string]any{
			"anilist_id": 154587,
		},
	}

	ctxMap := BuildRenameContext(pm, media, ".mkv")
	if ctxMap["bangumiid"] != "400602" {
		t.Fatalf("bangumiid = %v, want 400602", ctxMap["bangumiid"])
	}
	if ctxMap["anilistid"] != "154587" {
		t.Fatalf("anilistid = %v, want 154587", ctxMap["anilistid"])
	}
	if ctxMap["fps"] != "24fps" {
		t.Fatalf("fps = %v, want 24fps", ctxMap["fps"])
	}

	ApplyEpisodeMetaToRenameContext(ctxMap, pm, media, []RenameEpisodeMeta{
		{Season: 1, Episode: 1, Name: "冒险的终点", AirDate: "2023-09-29"},
		{Season: 1, Episode: 28, Name: "重逢时会难为情的", AirDate: "2024-03-22"},
	})

	tpl := "{{title}}{% if year %} ({{year}}){% endif %}/S{{(season|string).zfill(2)}}{% if videoFormat and season|int > 0 %}.{{videoFormat}}{% endif %}{% if edition and season|int > 0 %}.{{edition}}{% endif %}{% if videoCodec and season|int > 0 %}.{{videoCodec}}{% endif %}{% if releaseGroup and season|int > 0 %}.{{releaseGroup}}{% endif %}/{{title}}.{{season_episode}}{% if part %}-{{part}}{% endif %}.{% if episode_title %}{{episode_title}}{% else %}第 {{episode}} 集{% endif %}{{fileExt}}"
	if !TemplateNeedsEpisodeMeta(tpl) {
		t.Fatalf("expected TemplateNeedsEpisodeMeta(tpl) == true")
	}
	if TemplateNeedsEpisodeMeta(TVStandardFormat) {
		t.Fatalf("expected default TVStandardFormat not to require episode meta lookup")
	}

	got, err := RenderRenamePath(tpl, ctxMap, "")
	if err != nil {
		t.Fatalf("RenderRenamePath failed: %v", err)
	}
	want := "葬送的芙莉莲 (2023)/S01.1080p.WEB-DL.H264.ANi/葬送的芙莉莲.S01E28.重逢时会难为情的.mkv"
	if got != want {
		t.Fatalf("RenderRenamePath =\n  %q\nwant:\n  %q", got, want)
	}
	if ctxMap["episode_date"] != "2024-03-22" {
		t.Fatalf("episode_date = %v, want 2024-03-22", ctxMap["episode_date"])
	}
	if ctxMap["season_year"] != "2023" {
		t.Fatalf("season_year = %v, want 2023", ctxMap["season_year"])
	}
}

func TestApplyEpisodeMetaSanitizesSlashAndSkipsMultiEpisode(t *testing.T) {
	s1, e1, e2 := 1, 1, 2

	// 1. 单集名含路径分隔符 "/" 与冒号时必须清洗为单段文件名，绝不拆成子目录
	pmSingle := &domain.ParsedMedia{
		Type:          domain.MediaTypeTV,
		Title:         "Demo",
		BeginSeason:   &s1,
		BeginEpisode:  &e1,
		SeasonEpisode: "S01E01",
	}
	media := &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Demo", Year: "2024"}
	ctxSingle := BuildRenameContext(pmSingle, media, ".mkv")
	ApplyEpisodeMetaToRenameContext(ctxSingle, pmSingle, media, []RenameEpisodeMeta{
		{Season: 1, Episode: 1, Name: "A/B: C?", AirDate: "2025-01-10"},
	})
	got, err := RenderRenamePath("{{title}}/{{season_year}}/{{season_episode}}.{{episode_title}}{{fileExt}}", ctxSingle, "")
	if err != nil {
		t.Fatalf("RenderRenamePath failed: %v", err)
	}
	if got != "Demo/2025/S01E01.A B C.mkv" && got != "Demo/2025/S01E01.A_B_ C.mkv" {
		// 仅断言不产生多余路径段，且 season_year 被 2025 覆盖
		if countSlashes(got) != 2 {
			t.Fatalf("episode_title containing slash broke directory depth: got=%q", got)
		}
	}
	if ctxSingle["season_year"] != "2025" {
		t.Fatalf("season_year = %v, want 2025", ctxSingle["season_year"])
	}

	// 2. 多集合并文件 S01E01-E02 不应强塞单集标题
	pmMulti := &domain.ParsedMedia{
		Type:          domain.MediaTypeTV,
		Title:         "Demo",
		BeginSeason:   &s1,
		BeginEpisode:  &e1,
		EndEpisode:    &e2,
		SeasonEpisode: "S01E01-E02",
	}
	ctxMulti := BuildRenameContext(pmMulti, media, ".mkv")
	ApplyEpisodeMetaToRenameContext(ctxMulti, pmMulti, media, []RenameEpisodeMeta{
		{Season: 1, Episode: 1, Name: "第一集名", AirDate: "2025-01-10"},
	})
	if v, ok := ctxMulti["episode_title"]; ok && v != "" {
		t.Fatalf("multi-episode file should not populate episode_title, got %v", v)
	}
}

func countSlashes(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			n++
		}
	}
	return n
}
