package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue582_FilenameMultiEpisodeParser(t *testing.T) {
	cases := []struct {
		name       string
		file       string
		wantSeason int
		wantHasSn  bool
		wantEps    []int
	}{
		{"SingleSE", "Demo Show - S01E05 - 1080p.mkv", 1, true, []int{5}},
		{"RangeDashE", "Demo Show - S01E01-E02 - 1080p.mkv", 1, true, []int{1, 2}},
		{"RangeDashNum", "Demo Show - S01E01-03.mkv", 1, true, []int{1, 2, 3}},
		{"ConcatTwo", "Demo Show - S01E03E04.mkv", 1, true, []int{3, 4}},
		{"ConcatThree", "Demo Show - S02E01E02E03.mkv", 2, true, []int{1, 2, 3}},
		{"DotSep", "Demo.Show.S01.E07.2160p.mkv", 1, true, []int{7}},
		{"NotConfusedBy1080p", "Demo.Show.S01E01-1080p.mkv", 1, true, []int{1}},
		{"EpOnlySingle", "Demo Show - EP04.mkv", -1, false, []int{4}},
		{"EpOnlyRange", "Demo Show - EP01-EP02.mkv", -1, false, []int{1, 2}},
		{"SpecialZero", "Demo Show - S00E00.mkv", 0, true, []int{0}},
		{"UnknownExtra", "Demo Show - MakingOf.mkv", -1, false, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sn, hasSn, eps := parseSeasonEpisodesFromFilename(tc.file)
			if sn != tc.wantSeason || hasSn != tc.wantHasSn || !reflect.DeepEqual(eps, tc.wantEps) {
				t.Fatalf("parseSeasonEpisodesFromFilename(%q) = (%d, %v, %v), want (%d, %v, %v)",
					tc.file, sn, hasSn, eps, tc.wantSeason, tc.wantHasSn, tc.wantEps)
			}
		})
	}
}

func TestIssue582_SeasonDirForceAll24EpisodesAndMultiEpDedupAssets(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00}

	var (
		mu             sync.Mutex
		requestCounts  = make(map[string]int)
		season1APIHits atomic.Int32
	)

	episodesJSON := make([]map[string]any, 0, 24)
	for ep := 1; ep <= 24; ep++ {
		episodesJSON = append(episodesJSON, map[string]any{
			"id":             5820100 + ep,
			"season_number":  1,
			"episode_number": ep,
			"name":           fmt.Sprintf("星辰第 %d 话", ep),
			"overview":       fmt.Sprintf("第 %d 集新剧情简介", ep),
			"air_date":       fmt.Sprintf("2025-01-%02d", min(ep, 28)),
			"runtime":        24,
			"still_path":     fmt.Sprintf("/s01e%02d-still.jpg", ep),
			"vote_average":   8.5,
		})
	}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCounts[r.URL.Path]++
		mu.Unlock()

		switch {
		case r.URL.Path == "/3/tv/582001/season/1":
			season1APIHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季·全新覆写",
				"overview":      "第 1 季最新简介",
				"air_date":      "2025-01-01",
				"poster_path":   "/s01-poster.jpg",
				"episodes":      episodesJSON,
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
	defer srv.Close()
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

	tmp := t.TempDir()
	showDir := filepath.Join(tmp, "Library", "Starlight Odyssey (2025)")
	seasonDir := filepath.Join(showDir, "Season 01")
	eaDir := filepath.Join(seasonDir, "@eaDir")
	if err := os.MkdirAll(eaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 预先放置旧版剧集与季级资产，验证 mode=force_all 仅覆写 1 次
	for _, oldFile := range []string{
		filepath.Join(showDir, "tvshow.nfo"),
		filepath.Join(showDir, "poster.jpg"),
		filepath.Join(showDir, "fanart.jpg"),
		filepath.Join(showDir, "clearlogo.png"),
		filepath.Join(showDir, "season01-poster.jpg"),
		filepath.Join(seasonDir, "season.nfo"),
	} {
		if err := os.WriteFile(oldFile, []byte("OLD_STUB_DATA"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 构造覆盖 24 集的视频文件：1 个 S01E01-E02 + 1 个 S01E03E04 + 20 个单集（S01E05..S01E24）
	videoNames := []string{
		"Starlight Odyssey - S01E01-E02.mkv",
		"Starlight Odyssey - S01E03E04.mkv",
	}
	for ep := 5; ep <= 24; ep++ {
		videoNames = append(videoNames, fmt.Sprintf("Starlight Odyssey - S01E%02d.mkv", ep))
	}
	for _, name := range videoNames {
		p := filepath.Join(seasonDir, name)
		if err := os.WriteFile(p, []byte("vid"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 放入应被自动忽略的非视频文件、隐藏文件与 @eaDir 假视频
	ignoredFiles := []string{
		filepath.Join(seasonDir, "notes.txt"),
		filepath.Join(seasonDir, "Starlight Odyssey - S01E05.srt"),
		filepath.Join(seasonDir, ".DS_Store"),
		filepath.Join(seasonDir, "._Starlight Odyssey - S01E05.mkv"),
		filepath.Join(eaDir, "Starlight Odyssey - S01E99.mkv"),
	}
	for _, f := range ignoredFiles {
		if err := os.WriteFile(f, []byte("ignored"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	media := &domain.MediaInfo{
		Title:        "星光奥德赛",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       582001,
		Overview:     "全新剧集总简介",
		PosterPath:   srvURL + "/img/show-poster.jpg",
		BackdropPath: srvURL + "/img/show-fanart.jpg",
		Extra: map[string]any{
			"logo_path":       srvURL + "/img/show-logo.png",
			"detail_enriched": true,
		},
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: seasonDir,
		Media:    media,
		Switches: DefaultScrapingSwitches().ApplyOverrideMode(ScrapeOverrideModeForceAll),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia(seasonDir) failed: %v", err)
	}
	if len(rep.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", rep.Warnings)
	}

	// 1. 严格计数断言：剧集根资产下载各 1 次、季海报下载 1 次、TMDB 分季 API 调用 1 次
	mu.Lock()
	defer mu.Unlock()
	for _, pathKey := range []string{"/img/show-poster.jpg", "/img/show-fanart.jpg", "/img/show-logo.png", "/img/s01-poster.jpg"} {
		if got := requestCounts[pathKey]; got != 1 {
			t.Fatalf("force_all 下资产 %s 下载次数=%d，预期严格为 1（绝不可随 24 集放大）", pathKey, got)
		}
	}
	if got := season1APIHits.Load(); got != 1 {
		t.Fatalf("force_all 下 TMDB 分季接口调用次数=%d，预期严格为 1", got)
	}

	// 校验 WrittenFiles 中 tvshow.nfo 与 season.nfo 各仅写入 1 次
	tvNFOCount, seasonNFOCount := 0, 0
	for _, wf := range rep.WrittenFiles {
		switch wf {
		case filepath.Join(showDir, "tvshow.nfo"):
			tvNFOCount++
		case filepath.Join(seasonDir, "season.nfo"):
			seasonNFOCount++
		}
	}
	if tvNFOCount != 1 || seasonNFOCount != 1 {
		t.Fatalf("tvshow.nfo 写入次数=%d, season.nfo 写入次数=%d，预期均为 1", tvNFOCount, seasonNFOCount)
	}

	// 校验剧集与季级 NFO/图片均已更新为最新内容
	if tvRaw, err := os.ReadFile(filepath.Join(showDir, "tvshow.nfo")); err != nil || !strings.Contains(string(tvRaw), "全新剧集总简介") {
		t.Fatalf("tvshow.nfo 未覆写更新: err=%v content=%s", err, string(tvRaw))
	}
	if snRaw, err := os.ReadFile(filepath.Join(seasonDir, "season.nfo")); err != nil || !strings.Contains(string(snRaw), "第一季·全新覆写") {
		t.Fatalf("season.nfo 未覆写更新: err=%v content=%s", err, string(snRaw))
	}
	if gotPoster, _ := os.ReadFile(filepath.Join(showDir, "poster.jpg")); !bytes.Equal(gotPoster, fakeJPG) {
		t.Fatalf("poster.jpg 未覆写更新")
	}

	// 2. 校验全部 22 个视频文件的 NFO 与缩略图齐全
	for _, name := range videoNames {
		stem := strings.TrimSuffix(filepath.Join(seasonDir, name), ".mkv")
		if _, err := os.Stat(stem + ".nfo"); err != nil {
			t.Fatalf("缺少单集/多集 NFO %s: %v", stem+".nfo", err)
		}
		thumbBytes, err := os.ReadFile(stem + "-thumb.jpg")
		if err != nil || !bytes.Equal(thumbBytes, fakeJPG) {
			t.Fatalf("缺少或损坏缩略图 %s: err=%v", stem+"-thumb.jpg", err)
		}
	}

	// 3. 校验多集文件 NFO 完整包含两集 <episodedetails>
	for _, multiCase := range []struct {
		file    string
		wantEps []int
	}{
		{"Starlight Odyssey - S01E01-E02.nfo", []int{1, 2}},
		{"Starlight Odyssey - S01E03E04.nfo", []int{3, 4}},
	} {
		raw, err := os.ReadFile(filepath.Join(seasonDir, multiCase.file))
		if err != nil {
			t.Fatalf("读取多集 NFO %s 失败: %v", multiCase.file, err)
		}
		parsed, err := parseScrapeMultiEpisodeNFOXML(raw)
		if err != nil {
			t.Fatalf("解析多集 NFO %s 失败: %v", multiCase.file, err)
		}
		if len(parsed) != len(multiCase.wantEps) {
			t.Fatalf("%s 预期 %d 个 episodedetails，实际 %d", multiCase.file, len(multiCase.wantEps), len(parsed))
		}
		for i, wantEp := range multiCase.wantEps {
			if parsed[i].Season != 1 || parsed[i].Episode != wantEp || parsed[i].Title != fmt.Sprintf("星辰第 %d 话", wantEp) {
				t.Fatalf("%s 第 %d 项不符: %+v", multiCase.file, i, parsed[i])
			}
		}
	}

	// 4. 校验非视频文件、隐藏文件与 @eaDir 绝未生成 NFO
	for _, forbidden := range []string{
		filepath.Join(seasonDir, "notes.nfo"),
		filepath.Join(seasonDir, "._Starlight Odyssey - S01E05.nfo"),
		filepath.Join(eaDir, "Starlight Odyssey - S01E99.nfo"),
	} {
		if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("不应为忽略文件生成 NFO: %s", forbidden)
		}
	}
}

func TestIssue582_ShowRootMultiSeasonForceAllDedupAndSeasonNFOOverwrite(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00}

	var (
		mu            sync.Mutex
		requestCounts = make(map[string]int)
	)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCounts[r.URL.Path]++
		mu.Unlock()

		switch {
		case r.URL.Path == "/3/tv/582002/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季·更新",
				"air_date":      "2024-01-01",
				"poster_path":   "/ms-s01-poster.jpg",
				"episodes": []map[string]any{
					{"id": 5820211, "season_number": 1, "episode_number": 1, "name": "S1E1", "air_date": "2024-01-01", "still_path": "/ms-s01e01.jpg"},
					{"id": 5820212, "season_number": 1, "episode_number": 2, "name": "S1E2", "air_date": "2024-01-08", "still_path": "/ms-s01e02.jpg"},
				},
			})
		case r.URL.Path == "/3/tv/582002/season/2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第二季·更新",
				"air_date":      "2025-01-01",
				"poster_path":   "/ms-s02-poster.jpg",
				"episodes": []map[string]any{
					{"id": 5820221, "season_number": 2, "episode_number": 1, "name": "S2E1", "air_date": "2025-01-01", "still_path": "/ms-s02e01.jpg"},
					{"id": 5820222, "season_number": 2, "episode_number": 2, "name": "S2E2", "air_date": "2025-01-08", "still_path": "/ms-s02e02.jpg"},
					{"id": 5820223, "season_number": 2, "episode_number": 3, "name": "S2E3嵌套", "air_date": "2025-01-15", "still_path": "/ms-s02e03.jpg"},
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
	defer srv.Close()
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

	tmp := t.TempDir()
	showDir := filepath.Join(tmp, "Library", "MultiSeason Saga (2024)")
	s1Dir := filepath.Join(showDir, "Season 01")
	s2Dir := filepath.Join(showDir, "Season 02")
	s2SubDir := filepath.Join(s2Dir, "Part2")
	for _, d := range []string{s1Dir, s2SubDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 预先放置旧版 tvshow.nfo 与两季旧版 season.nfo，验证 force_all 下两季 season.nfo 均能被覆写且各仅写 1 次
	for _, oldNFO := range []string{
		filepath.Join(showDir, "tvshow.nfo"),
		filepath.Join(s1Dir, "season.nfo"),
		filepath.Join(s2Dir, "season.nfo"),
	} {
		if err := os.WriteFile(oldNFO, []byte("<old>STALE</old>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	videos := []string{
		filepath.Join(s1Dir, "Saga.S01E01.mkv"),
		filepath.Join(s1Dir, "Saga.S01E02.mkv"),
		filepath.Join(s2Dir, "Saga.S02E01.mkv"),
		filepath.Join(s2Dir, "Saga.S02E02.mkv"),
		filepath.Join(s2SubDir, "Saga.S02E03.mkv"),
	}
	for _, v := range videos {
		if err := os.WriteFile(v, []byte("vid"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	media := &domain.MediaInfo{
		Title:        "多季传说",
		Year:         "2024",
		Type:         domain.MediaTypeTV,
		TMDBID:       582002,
		Overview:     "多季总简介",
		PosterPath:   srvURL + "/img/ms-poster.jpg",
		BackdropPath: srvURL + "/img/ms-fanart.jpg",
		Extra: map[string]any{
			"logo_path":       srvURL + "/img/ms-logo.png",
			"detail_enriched": true,
		},
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: showDir,
		Media:    media,
		Switches: DefaultScrapingSwitches().ApplyOverrideMode(ScrapeOverrideModeForceAll),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia(showDir) failed: %v", err)
	}
	if len(rep.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", rep.Warnings)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, pathKey := range []string{
		"/img/ms-poster.jpg", "/img/ms-fanart.jpg", "/img/ms-logo.png",
		"/img/ms-s01-poster.jpg", "/img/ms-s02-poster.jpg",
		"/3/tv/582002/season/1", "/3/tv/582002/season/2",
	} {
		if got := requestCounts[pathKey]; got != 1 {
			t.Fatalf("多季目录 force_all 下 %s 请求次数=%d，预期严格为 1", pathKey, got)
		}
	}

	if s1NFO, _ := os.ReadFile(filepath.Join(s1Dir, "season.nfo")); !strings.Contains(string(s1NFO), "第一季·更新") {
		t.Fatalf("Season 01/season.nfo 未被 force_all 覆写: %s", string(s1NFO))
	}
	if s2NFO, _ := os.ReadFile(filepath.Join(s2Dir, "season.nfo")); !strings.Contains(string(s2NFO), "第二季·更新") {
		t.Fatalf("Season 02/season.nfo 未被 force_all 覆写: %s", string(s2NFO))
	}

	for _, v := range videos {
		stem := strings.TrimSuffix(v, ".mkv")
		if _, err := os.Stat(stem + ".nfo"); err != nil {
			t.Fatalf("缺少单集 NFO %s: %v", stem+".nfo", err)
		}
		if _, err := os.Stat(stem + "-thumb.jpg"); err != nil {
			t.Fatalf("缺少单集缩略图 %s: %v", stem+"-thumb.jpg", err)
		}
	}
}

func TestIssue582_SeasonDirExplicitSeasonAndEpisodeGroup(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

	var groupHits atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/episode_group/grp-582":
			groupHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "grp-582",
				"groups": []map[string]any{
					{
						"order": 2,
						"name":  "剧集组第二季",
						"episodes": []map[string]any{
							{"id": 990201, "episode_number": 1, "order": 0, "name": "分组S2E1标题", "overview": "分组第一集简介", "air_date": "2025-04-01", "still_path": "/grp-e1.jpg"},
							{"id": 990202, "episode_number": 2, "order": 1, "name": "分组S2E2标题", "overview": "分组第二集简介", "air_date": "2025-04-08", "still_path": "/grp-e2.jpg"},
						},
					},
				},
			})
		case r.URL.Path == "/3/tv/582003/season/2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "默认第2季",
				"air_date":      "2025-04-01",
				"poster_path":   "/grp-s02-poster.jpg",
				"episodes":      []map[string]any{},
			})
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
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

	tmp := t.TempDir()
	showDir := filepath.Join(tmp, "Library", "Group Anime (2025)")
	seasonDir := filepath.Join(showDir, "Season 02")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := os.WriteFile(filepath.Join(seasonDir, fmt.Sprintf("Anime - EP%02d.mkv", i)), []byte("vid"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	media := &domain.MediaInfo{
		Title:        "剧集组番剧",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       582003,
		PosterPath:   srvURL + "/img/grp-show-poster.jpg",
		BackdropPath: srvURL + "/img/grp-show-fanart.jpg",
		Extra:        map[string]any{"detail_enriched": true},
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:     seasonDir,
		Media:        media,
		Season:       2,
		HasSeason:    true,
		EpisodeGroup: "grp-582",
		Switches:     DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia with episode_group failed: %v", err)
	}
	if len(rep.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", rep.Warnings)
	}
	if got := groupHits.Load(); got != 1 {
		t.Fatalf("episode_group 接口调用次数=%d，预期严格为 1", got)
	}

	for i := 1; i <= 2; i++ {
		nfoPath := filepath.Join(seasonDir, fmt.Sprintf("Anime - EP%02d.nfo", i))
		raw, err := os.ReadFile(nfoPath)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", nfoPath, err)
		}
		wantTitle := "分组S2E" + strconv.Itoa(i) + "标题"
		if !strings.Contains(string(raw), "<season>2</season>") || !strings.Contains(string(raw), wantTitle) {
			t.Fatalf("%s 未套用 season=2 + episode_group 元数据:\n%s", nfoPath, string(raw))
		}
		if _, err := os.Stat(filepath.Join(seasonDir, fmt.Sprintf("Anime - EP%02d-thumb.jpg", i))); err != nil {
			t.Fatalf("缺少剧集组单集缩略图 EP%02d: %v", i, err)
		}
	}
}

func TestIssue582_DirectorySymlinkEscapeAndLoopGuards(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/582004/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季",
				"air_date":      "2025-01-01",
				"poster_path":   "/sec-s01.jpg",
				"episodes": []map[string]any{
					{"id": 5820401, "season_number": 1, "episode_number": 1, "name": "合法第一集", "air_date": "2025-01-01", "still_path": "/sec-e01.jpg"},
					{"id": 5820409, "season_number": 1, "episode_number": 9, "name": "外部越界集", "air_date": "2025-01-09", "still_path": "/sec-e09.jpg"},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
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

	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	mediaRoot := filepath.Join(base, "media_root")
	outsideRoot := filepath.Join(base, "outside_root")
	outsideSub := filepath.Join(outsideRoot, "outside_sub")
	showDir := filepath.Join(mediaRoot, "Guarded Show (2025)")
	seasonDir := filepath.Join(showDir, "Season 01")
	for _, d := range []string{seasonDir, outsideSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 合法视频文件
	legitVideo := filepath.Join(seasonDir, "Guarded Show - S01E01.mkv")
	if err := os.WriteFile(legitVideo, []byte("legit"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 受控根外部视频文件与目录
	outsideFile := filepath.Join(outsideRoot, "secret - S01E09.mkv")
	outsideSubFile := filepath.Join(outsideSub, "leak - S01E10.mkv")
	for _, f := range []string{outsideFile, outsideSubFile} {
		if err := os.WriteFile(f, []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 在季目录中植入指向外部的文件符号链接、目录符号链接、悬空符号链接与自引用目录循环
	escapeFileLink := filepath.Join(seasonDir, "escape - S01E09.mkv")
	escapeDirLink := filepath.Join(seasonDir, "escape_dir")
	danglingLink := filepath.Join(seasonDir, "dangling - S01E11.mkv")
	loopDirLink := filepath.Join(seasonDir, "loop_self")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSub, escapeDirLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRoot, "does-not-exist.mkv"), danglingLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(seasonDir, loopDirLink); err != nil {
		t.Fatal(err)
	}

	media := &domain.MediaInfo{
		Title:        "安全守卫剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       582004,
		PosterPath:   srvURL + "/img/sec-poster.jpg",
		BackdropPath: srvURL + "/img/sec-fanart.jpg",
		Extra:        map[string]any{"detail_enriched": true},
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:       seasonDir,
		AllowedRoots:   []string{mediaRoot},
		ProtectedRoots: []string{mediaRoot},
		Media:          media,
		Switches:       DefaultScrapingSwitches().ApplyOverrideMode(ScrapeOverrideModeForceAll),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia should handle symlink escapes safely without fatal error: %v", err)
	}

	// 必须存在对越界/悬空/循环符号链接的拦截告警
	joinedWarn := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(joinedWarn, "escape - S01E09.mkv") || !strings.Contains(joinedWarn, "escape_dir") {
		t.Fatalf("预期告警中包含对越界符号链接的拦截记录，实际 warnings=%v", rep.Warnings)
	}

	// 严禁对越界符号链接或外部目录写入任何 NFO 或图片
	for _, forbidden := range []string{
		filepath.Join(seasonDir, "escape - S01E09.nfo"),
		filepath.Join(seasonDir, "escape - S01E09-thumb.jpg"),
		filepath.Join(seasonDir, "dangling - S01E11.nfo"),
		filepath.Join(outsideRoot, "secret - S01E09.nfo"),
		filepath.Join(outsideRoot, "secret - S01E09-thumb.jpg"),
		filepath.Join(outsideSub, "leak - S01E10.nfo"),
		filepath.Join(outsideSub, "leak - S01E10-thumb.jpg"),
		filepath.Join(mediaRoot, "tvshow.nfo"),
	} {
		if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("安全红线违背：不应写入越界产物 %s", forbidden)
		}
	}

	// 同目录合法视频与剧集/季级资产必须正常完成刮削
	for _, expected := range []string{
		filepath.Join(showDir, "tvshow.nfo"),
		filepath.Join(showDir, "poster.jpg"),
		filepath.Join(showDir, "season01-poster.jpg"),
		filepath.Join(seasonDir, "season.nfo"),
		filepath.Join(seasonDir, "Guarded Show - S01E01.nfo"),
		filepath.Join(seasonDir, "Guarded Show - S01E01-thumb.jpg"),
	} {
		if _, err := os.Stat(expected); err != nil {
			t.Fatalf("合法文件预期产出缺失 %s: %v", expected, err)
		}
	}
}
