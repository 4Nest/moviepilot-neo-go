package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseSeasonFolderName_Tier1Tier2AndGuards(t *testing.T) {
	cases := []struct {
		name       string
		wantSeason int
		wantKind   SeasonFolderMatchKind
	}{
		// Tier 1: 纯结构季目录
		{name: "Season 01", wantSeason: 1, wantKind: SeasonFolderStandard},
		{name: "Season01", wantSeason: 1, wantKind: SeasonFolderStandard},
		{name: "Season_06", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "Season.06", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "Season-06", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "Season 06 (2002)", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "S01", wantSeason: 1, wantKind: SeasonFolderStandard},
		{name: "S6", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "S06 (2002)", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "S00", wantSeason: 0, wantKind: SeasonFolderStandard},
		{name: "Specials", wantSeason: 0, wantKind: SeasonFolderStandard},
		{name: "SPs", wantSeason: 0, wantKind: SeasonFolderStandard},
		{name: "SP", wantSeason: 0, wantKind: SeasonFolderStandard},
		{name: "第 6 季", wantSeason: 6, wantKind: SeasonFolderStandard},
		{name: "第06季", wantSeason: 6, wantKind: SeasonFolderStandard},

		// Tier 2: 带发布信息的单季目录
		{name: "S06.480p.WEB-DL.ポケットモンスター アドバンスジェネレーション", wantSeason: 6, wantKind: SeasonFolderWithSuffix},
		{name: "Season.06.1080p.WEB-DL.H264", wantSeason: 6, wantKind: SeasonFolderWithSuffix},
		{name: "Season 06 - 1080p", wantSeason: 6, wantKind: SeasonFolderWithSuffix},
		{name: "第6季.480p.WEB-DL", wantSeason: 6, wantKind: SeasonFolderWithSuffix},
		{name: "Specials.1080p.BluRay", wantSeason: 0, wantKind: SeasonFolderWithSuffix},

		// 严格排除：单集目录、多季合集、普通剧集或容器目录
		{name: "S06E01", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S06E01.新的大地", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S06.E01.新的大地", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S06_EP01", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "Season 06 E01", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S01-S06.Complete", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S01~S06.1080p", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S01-06.Complete", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "Season 1-3", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "第1-6季.全集", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "S2024", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "宝可梦 (1997)", wantSeason: 0, wantKind: SeasonFolderNone},
		{name: "Workspace", wantSeason: 0, wantKind: SeasonFolderNone},
	}

	for _, tc := range cases {
		gotSeason, gotKind := ParseSeasonFolderName(tc.name)
		if gotSeason != tc.wantSeason || gotKind != tc.wantKind {
			t.Errorf("ParseSeasonFolderName(%q) = (%d, %v), want (%d, %v)",
				tc.name, gotSeason, gotKind, tc.wantSeason, tc.wantKind)
		}
	}
}

func newPokemonMockScraper(t *testing.T) (*LocalScraper, *domain.MediaInfo, func()) {
	t.Helper()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00}
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/60572/season/6":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 6,
				"name":          "超世代",
				"overview":      "第6季剧情简介",
				"air_date":      "2002-11-21",
				"poster_path":   "/s06-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             605720601,
						"season_number":  6,
						"episode_number": 1,
						"name":           "新的大地! 新的冒险!!",
						"overview":       "小智抵达丰缘地区",
						"air_date":       "2002-11-21",
						"runtime":        24,
						"still_path":     "/s06e01-still.jpg",
						"vote_average":   8.6,
					},
				},
			})
		case r.URL.Path == "/3/tv/60572/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "无印篇",
				"air_date":      "1997-04-01",
				"poster_path":   "/s01-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             605720101,
						"season_number":  1,
						"episode_number": 1,
						"name":           "宝可梦，就决定是你了！",
						"air_date":       "1997-04-01",
						"still_path":     "/s01e01-still.jpg",
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(fakePNG)
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "test-token",
		BaseURL:       srvURL + "/3",
		ImageBaseURL:  srvURL + "/img",
		HTTPClient:    srv.Client(),
	})
	scraper := NewLocalScraper(LocalScraperDeps{
		TMDB:                  tmdb,
		HTTPClient:            srv.Client(),
		AllowPrivateImageURLs: true,
	})
	media := &domain.MediaInfo{
		Title:         "宝可梦",
		OriginalTitle: "ポケットモンスター",
		Year:          "1997",
		Type:          domain.MediaTypeTV,
		TMDBID:        60572,
		Overview:      "成为宝可梦大师的冒险旅程",
		PosterPath:    srvURL + "/img/show-poster.jpg",
		BackdropPath:  srvURL + "/img/show-fanart.jpg",
		Extra: map[string]any{
			"logo_path":       srvURL + "/img/show-logo.png",
			"detail_enriched": true,
		},
	}
	return scraper, media, srv.Close
}

func TestLocalScraper_NonStandardSeasonDirPromotesToShowRoot(t *testing.T) {
	ctx := context.Background()
	scraper, media, cleanup := newPokemonMockScraper(t)
	defer cleanup()

	tmp := t.TempDir()
	showDir := filepath.Join(tmp, "Media-Fantasy", "Workspace", "宝可梦 (1997)")
	seasonDir := filepath.Join(showDir, "S06.480p.WEB-DL.ポケットモンスター アドバンスジェネレーション")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	epFile := filepath.Join(seasonDir, "宝可梦.S06E01.新的大地! 新的冒险!!.mkv")
	if err := os.WriteFile(epFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: epFile,
		Media:    media,
		Switches: DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia failed: %v", err)
	}
	if len(rep.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", rep.Warnings)
	}

	// 剧集级产物必须全部落盘到上一级剧集目录 宝可梦 (1997)/
	for _, mustShow := range []string{
		filepath.Join(showDir, "tvshow.nfo"),
		filepath.Join(showDir, "poster.jpg"),
		filepath.Join(showDir, "fanart.jpg"),
		filepath.Join(showDir, "clearlogo.png"),
		filepath.Join(showDir, "season06-poster.jpg"),
	} {
		if _, err := os.Stat(mustShow); err != nil {
			t.Fatalf("剧集目录缺少预期资产 %s: %v", mustShow, err)
		}
	}

	// 季 NFO 与单集资产必须落盘在季目录内
	for _, mustSeason := range []string{
		filepath.Join(seasonDir, "season.nfo"),
		filepath.Join(seasonDir, "宝可梦.S06E01.新的大地! 新的冒险!!.nfo"),
		filepath.Join(seasonDir, "宝可梦.S06E01.新的大地! 新的冒险!!-thumb.jpg"),
	} {
		if _, err := os.Stat(mustSeason); err != nil {
			t.Fatalf("季目录缺少预期资产 %s: %v", mustSeason, err)
		}
	}

	// 季目录内绝不能出现剧集级产物
	for _, forbidden := range []string{
		filepath.Join(seasonDir, "tvshow.nfo"),
		filepath.Join(seasonDir, "poster.jpg"),
		filepath.Join(seasonDir, "fanart.jpg"),
		filepath.Join(seasonDir, "clearlogo.png"),
		filepath.Join(seasonDir, "season06-poster.jpg"),
	} {
		if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("季目录不应包含剧集级资产 %s", forbidden)
		}
	}

	// 直接刮削季目录（无单集文件上下文）也能正确提取季号 6 并落盘至 showDir
	tmp2 := t.TempDir()
	showDir2 := filepath.Join(tmp2, "Workspace", "宝可梦 (1997)")
	seasonDir2 := filepath.Join(showDir2, "S06.480p.WEB-DL.ポケットモンスター")
	if err := os.MkdirAll(seasonDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: seasonDir2,
		Media:    media,
		Switches: DefaultScrapingSwitches(),
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia(seasonDir) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(showDir2, "season06-poster.jpg")); err != nil {
		t.Fatalf("直接刮削 S06.480p 季目录时应从目录名提取季号 6 并在剧集根目录生成 season06-poster.jpg: %v", err)
	}
	if _, err := os.Stat(filepath.Join(seasonDir2, "season.nfo")); err != nil {
		t.Fatalf("直接刮削 S06.480p 季目录时应在季目录生成 season.nfo: %v", err)
	}
}

func TestLocalScraper_NonStandardSeasonDirNegativeGuards(t *testing.T) {
	ctx := context.Background()
	scraper, media, cleanup := newPokemonMockScraper(t)
	defer cleanup()

	t.Run("FlatSeasonDirUnderWorkspaceDoesNotPolluteWorkspace", func(t *testing.T) {
		tmp := t.TempDir()
		workspaceDir := filepath.Join(tmp, "Workspace")
		flatSeasonDir := filepath.Join(workspaceDir, "S06.480p.WEB-DL.ポケットモンスター")
		if err := os.MkdirAll(flatSeasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		epFile := filepath.Join(flatSeasonDir, "ep1.S06E01.mkv")
		if err := os.WriteFile(epFile, []byte("v"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
			DestPath: epFile,
			Media:    media,
			Switches: DefaultScrapingSwitches(),
		}); err != nil {
			t.Fatalf("ScrapeLocalMedia failed: %v", err)
		}

		// 绝不能污染 Workspace 根目录
		for _, forbidden := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(workspaceDir, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("扁平单季目录绝不能将 %s 污染写入公共父目录 Workspace", forbidden)
			}
		}
		// 保守留在自身目录
		if _, err := os.Stat(filepath.Join(flatSeasonDir, "tvshow.nfo")); err != nil {
			t.Fatalf("未满足正证据门控时应保守留在当前目录生成 tvshow.nfo: %v", err)
		}
	})

	t.Run("ProtectedCategoryRootBlocksBothTier1AndTier2", func(t *testing.T) {
		tmp := t.TempDir()
		catDir := filepath.Join(tmp, "Library", "电视剧", "日番")
		tier2Dir := filepath.Join(catDir, "S06.480p.WEB-DL.ポケットモンスター")
		tier1Dir := filepath.Join(catDir, "Season 06")
		for _, d := range []string{tier2Dir, tier1Dir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		ep1 := filepath.Join(tier2Dir, "宝可梦.S06E01.mkv")
		ep2 := filepath.Join(tier1Dir, "宝可梦.S06E01.mkv")
		for _, f := range []string{ep1, ep2} {
			if err := os.WriteFile(f, []byte("v"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		protected := []string{
			filepath.Join(tmp, "Library"),
			filepath.Join(tmp, "Library", "电视剧"),
			catDir,
		}
		for _, f := range []string{ep1, ep2} {
			if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
				DestPath:       f,
				ProtectedRoots: protected,
				Media:          media,
				Switches:       DefaultScrapingSwitches(),
			}); err != nil {
				t.Fatalf("ScrapeLocalMedia(%s) failed: %v", f, err)
			}
		}

		for _, forbidden := range []string{"tvshow.nfo", "poster.jpg", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(catDir, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("受保护分类目录 日番/ 绝不能被污染写入 %s", forbidden)
			}
		}
	})

	t.Run("MultiSeasonPackAndSingleEpisodeDirsNotPromoted", func(t *testing.T) {
		tmp := t.TempDir()
		showDir := filepath.Join(tmp, "Media", "宝可梦 (1997)")
		packDir := filepath.Join(showDir, "S01-S06.Complete")
		epDir := filepath.Join(showDir, "S06E01.新的大地")
		for _, d := range []string{packDir, epDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		f1 := filepath.Join(packDir, "宝可梦.S06E01.mkv")
		f2 := filepath.Join(epDir, "宝可梦.S06E01.mkv")
		for _, f := range []string{f1, f2} {
			if err := os.WriteFile(f, []byte("v"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{f1, f2} {
			if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
				DestPath: f,
				Media:    media,
				Switches: DefaultScrapingSwitches(),
			}); err != nil {
				t.Fatalf("ScrapeLocalMedia(%s) failed: %v", f, err)
			}
		}
		if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); !os.IsNotExist(err) {
			t.Fatalf("S01-S06.Complete 与 S06E01.xxx 不应误判为单季目录而提升至父目录")
		}
	})

	t.Run("SiblingSeasonEvidenceAndConflictingNFO", func(t *testing.T) {
		tmp := t.TempDir()
		// 1. 存在冲突 TMDBID 的 tvshow.nfo 时拒绝提升
		conflictParent := filepath.Join(tmp, "Media", "AnotherShow")
		conflictSeason := filepath.Join(conflictParent, "S06.480p.WEB-DL.ポケットモンスター")
		if err := os.MkdirAll(conflictSeason, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(conflictParent, "tvshow.nfo"), []byte("<tvshow><title>Other</title><tmdbid>999999</tmdbid></tvshow>"), 0o644); err != nil {
			t.Fatal(err)
		}
		fConflict := filepath.Join(conflictSeason, "ep.S06E01.mkv")
		if err := os.WriteFile(fConflict, []byte("v"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
			DestPath: fConflict,
			Media:    media,
			Switches: DefaultScrapingSwitches(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(conflictParent, "season06-poster.jpg")); !os.IsNotExist(err) {
			t.Fatalf("父目录 tvshow.nfo TMDBID 冲突时不应向上提升写入")
		}

		// 2. 非通用父目录存在兄弟季目录时（即使父目录是罗马音别名），允许凭证据 B 提升
		aliasParent := filepath.Join(tmp, "Media", "PocketMonstersCollection")
		s5Dir := filepath.Join(aliasParent, "Season 05")
		s6Dir := filepath.Join(aliasParent, "S06.480p.WEB-DL.ポケットモンスター")
		for _, d := range []string{s5Dir, s6Dir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		fAlias := filepath.Join(s6Dir, "ep.S06E01.mkv")
		if err := os.WriteFile(fAlias, []byte("v"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
			DestPath: fAlias,
			Media:    media,
			Switches: DefaultScrapingSwitches(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(aliasParent, "tvshow.nfo")); err != nil {
			t.Fatalf("非通用父目录具备兄弟季目录正证据时应提升至父目录写 tvshow.nfo: %v", err)
		}
		if _, err := os.Stat(filepath.Join(s6Dir, "season.nfo")); err != nil {
			t.Fatalf("季目录应生成 season.nfo: %v", err)
		}
	})
}

func TestLocalScraper_Tier1VariantsAndBlurayTwoLevelRegression(t *testing.T) {
	ctx := context.Background()
	scraper, media, cleanup := newPokemonMockScraper(t)
	defer cleanup()

	// Tier 1 各种纯季目录变体（S06 / Season_06 / Season 06 (2002)）
	for _, folderName := range []string{"S06", "Season_06", "Season 06 (2002)"} {
		t.Run("Tier1_"+folderName, func(t *testing.T) {
			tmp := t.TempDir()
			showDir := filepath.Join(tmp, "Library", "AnyShowName")
			seasonDir := filepath.Join(showDir, folderName)
			if err := os.MkdirAll(seasonDir, 0o755); err != nil {
				t.Fatal(err)
			}
			epFile := filepath.Join(seasonDir, "ep1.mkv")
			if err := os.WriteFile(epFile, []byte("v"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
				DestPath: epFile,
				Media:    media,
				Switches: DefaultScrapingSwitches(),
			}); err != nil {
				t.Fatalf("ScrapeLocalMedia(%s) failed: %v", folderName, err)
			}
			if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); err != nil {
				t.Fatalf("%s 应提升至剧集根目录写 tvshow.nfo: %v", folderName, err)
			}
			if _, err := os.Stat(filepath.Join(showDir, "season06-poster.jpg")); err != nil {
				t.Fatalf("%s 应从季目录提取季号 6 并生成 season06-poster.jpg: %v", folderName, err)
			}
			if _, err := os.Stat(filepath.Join(seasonDir, "season.nfo")); err != nil {
				t.Fatalf("%s 应在季目录生成 season.nfo: %v", folderName, err)
			}
		})
	}

	// 蓝光原盘两层结构回归：<Show>/Season 01/<BDMV_DISC>
	t.Run("BlurayTwoLevelSeason01", func(t *testing.T) {
		tmp := t.TempDir()
		showDir := filepath.Join(tmp, "Library", "宝可梦 (1997)")
		seasonDir := filepath.Join(showDir, "Season 01")
		discDir := filepath.Join(seasonDir, "POKEMON_DISC1")
		if err := os.MkdirAll(filepath.Join(discDir, "BDMV"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(discDir, "BDMV", "index.bdmv"), []byte("bdmv"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
			DestPath: discDir,
			Media:    media,
			Switches: DefaultScrapingSwitches(),
		}); err != nil {
			t.Fatalf("ScrapeLocalMedia(BDMV) failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); err != nil {
			t.Fatalf("BDMV 两层结构应回溯至剧集根目录生成 tvshow.nfo: %v", err)
		}
		if _, err := os.Stat(filepath.Join(showDir, "season01-poster.jpg")); err != nil {
			t.Fatalf("BDMV 两层结构应在剧集根目录生成 season01-poster.jpg: %v", err)
		}
		if _, err := os.Stat(filepath.Join(seasonDir, "season.nfo")); err != nil {
			t.Fatalf("BDMV 两层结构应在 Season 01 目录生成 season.nfo: %v", err)
		}
		if _, err := os.Stat(filepath.Join(discDir, "tvshow.nfo")); !os.IsNotExist(err) {
			t.Fatalf("BDMV 光盘目录内不应生成 tvshow.nfo")
		}
	})
}
