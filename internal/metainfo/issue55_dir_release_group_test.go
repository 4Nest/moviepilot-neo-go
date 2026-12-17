package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue55_DirReleaseGroupFallback(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		wantTeam   string
		wantSource string
	}{
		{
			name:       "目录末尾已知组名含上标7³ACG且前缀为规格标签",
			path:       "/CD2/[BDrip] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
		},
		{
			name:       "目录前后双已知组名优先压制组",
			path:       "/CD2/[LoliHouse] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
		},
		{
			name:       "目录年份后紧跟组名未走DialectD时仍可提取",
			path:       "/CD2/Saihate no Paladin (2021) [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
		},
		{
			name:       "目录开头已知组名且末尾为分辨率标签",
			path:       "/CD2/[7³ACG] Saihate no Paladin [1080p]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
		},
		{
			name:       "目录开头未知新字幕组且末尾为分辨率标签",
			path:       "/CD2/[SomeNewFansub] Saihate no Paladin [1080p]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "SomeNewFansub",
			wantSource: "SomeNewFansub",
		},
		{
			name:       "目录末尾未知新压制组且开头为规格标签",
			path:       "/CD2/[BDrip] Saihate no Paladin [NewEncoder]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "NewEncoder",
			wantSource: "NewEncoder",
		},
		{
			name:       "目录联合字幕组保留完整A&B",
			path:       "/CD2/[SweetSub&LoliHouse] Saihate no Paladin/Saihate no Paladin S01E01.mkv",
			wantTeam:   "SweetSub&LoliHouse",
			wantSource: "SweetSub&LoliHouse",
		},
		{
			name:       "中文目录压制者@官组双轨还原",
			path:       "/CD2/[BiVerse@ADWeb] 某国产剧/某国产剧 S01E01.mkv",
			wantTeam:   "ADWeb",
			wantSource: "BiVerse@ADWeb",
		},
		{
			name:       "无组名仅规格标签目录不乱猜",
			path:       "/CD2/[BDrip] Saihate no Paladin/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "纯资源语言年份合集季集标签目录绝不误判",
			path:       "/CD2/[1080p][x265.FLAC][CHS&CHT][简日双语][GB][BIG5][SP][OVA][TV][Fin][合集][01-12][2021] 某番剧/某番剧 S01E01.mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "显式tmdbid方括号锚点绝不当成组名",
			path:       "/movies/Inception (2010) [tmdbid-27205]/Inception.2010.1080p.mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "显式tmdb花括号锚点绝不当成组名",
			path:       "/movies/Avatar (2009) {tmdb-19995}/Avatar.2009.1080p.mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "显式tmdbid键值锚点绝不当成组名",
			path:       "/movies/Test (2020) {[tmdbid=12345]}/Test.2020.1080p.mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "文件名已有组名时绝不覆盖",
			path:       "/CD2/[LoliHouse] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-HHWEB.mkv",
			wantTeam:   "HHWEB",
			wantSource: "HHWEB",
		},
		{
			name:       "跳过Season结构目录提取父级组名",
			path:       "/CD2/[BDrip] Saihate no Paladin [7³ACG]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "7³ACG",
			wantSource: "7³ACG",
		},
		{
			name:       "Season结构目录下未知方括号目录组名同样可提取",
			path:       "/CD2/[BDrip] Saihate no Paladin [UnknownNewSub]/Season 1/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv",
			wantTeam:   "UnknownNewSub",
			wantSource: "UnknownNewSub",
		},
		{
			name:       "无组名作品目录不越级误抓上层分类目录",
			path:       "/downloads/[Anime]/Saihate no Paladin/Saihate no Paladin S01E01.mkv",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "不误抓片名中的连字符单词",
			path:       "/downloads/Bruce-Lee/Bruce.Lee.1080p.mkv",
			wantTeam:   "",
			wantSource: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParsePath(tc.path)
			if pm.ResourceTeam != tc.wantTeam {
				t.Errorf("ResourceTeam = %q, want %q (dialect=%s)", pm.ResourceTeam, tc.wantTeam, pm.Dialect)
			}
			if pm.ReleaseGroupSource != tc.wantSource {
				t.Errorf("ReleaseGroupSource = %q, want %q (dialect=%s)", pm.ReleaseGroupSource, tc.wantSource, pm.Dialect)
			}
		})
	}
}

func TestIssue55_RenameRendersDirReleaseGroup(t *testing.T) {
	path := "/CD2/[BDrip] Saihate no Paladin [7³ACG]/Saihate no Paladin S01E01-[1080p][BDRIP][x265.FLAC].mkv"
	pm := ParsePath(path)
	media := &domain.MediaInfo{
		Title:  "世界尽头的圣骑士",
		Year:   "2021",
		TMDBID: 128895,
		Type:   domain.MediaTypeTV,
	}
	tpl := `{{title}} ({{year}})/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}.{{videoCodec}}.{{releaseGroup}}{{fileExt}}`
	ctxMap := BuildRenameContext(pm, media, ".mkv")
	got, err := RenderRenamePath(tpl, ctxMap, "")
	if err != nil {
		t.Fatalf("RenderRenamePath failed: %v", err)
	}
	want := "世界尽头的圣骑士 (2021)/Season 1/世界尽头的圣骑士 S01E01 1080p.x265.7³ACG.mkv"
	if got != want {
		t.Fatalf("RenderRenamePath = %q, want %q", got, want)
	}
}
