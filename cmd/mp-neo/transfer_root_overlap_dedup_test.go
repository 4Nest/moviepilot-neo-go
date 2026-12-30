package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestTransferRootOverlapDedup_PoliciesAndTemplates(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "transfer_dedup.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	catYAML := `movie:
  电影/华语电影:
    original_language: zh
tv:
  Tv/日韩剧:
    origin_country: KR
`
	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(catYAML)
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", err)
	}

	s1 := 1
	e1 := 1
	tvParsed := &domain.ParsedMedia{
		Title:        "Goblin",
		Year:         "2016",
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		BeginEpisode: &e1,
	}
	tvMedia := &domain.MediaInfo{
		Title:         "孤单又灿烂的神：鬼怪",
		Year:          "2016",
		Type:          domain.MediaTypeTV,
		OriginCountry: []string{"KR"},
	}

	// 1. library_path="/media/Tv" + category.yaml 多级分类 "Tv/日韩剧" -> 消除 Tv/Tv，落地 /media/Tv/日韩剧/...
	polTv := resolvedDirectoryPolicy{
		DestStorage:    "local",
		DestRoot:       "/media/Tv",
		Renaming:       true,
		HasFolderFlags: true,
		UseTypeFolder:  false,
		UseCatFolder:   true,
	}
	rel1, err := buildMediaRelPathForPolicyWithMeta(ctx, database, catMatcher, nil, tvParsed, tvMedia, "/downloads/Goblin.S01E01.mkv", polTv)
	if err != nil {
		t.Fatalf("buildMediaRelPathForPolicyWithMeta failed: %v", err)
	}
	if !strings.HasPrefix(rel1.String(), "日韩剧/") || strings.HasPrefix(rel1.String(), "Tv/") {
		t.Fatalf("应去重 Tv 首段仅保留 日韩剧/，实际=%q", rel1.String())
	}

	// 2. library_path="/media/tv"（小写）+ 分类 "TV/日韩剧" -> 大小写不敏感去重
	tvMediaUpperCat := &domain.MediaInfo{
		Title:    "孤单又灿烂的神：鬼怪",
		Year:     "2016",
		Type:     domain.MediaTypeTV,
		Category: "TV/日韩剧",
	}
	polLowerTv := polTv
	polLowerTv.DestRoot = "/media/tv"
	rel2, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMediaUpperCat, "/downloads/Goblin.S01E01.mkv", polLowerTv)
	if err != nil {
		t.Fatalf("小写根目录大小写不敏感去重失败: %v", err)
	}
	if !strings.HasPrefix(rel2.String(), "日韩剧/") {
		t.Fatalf("小写 /media/tv 应大小写不敏感去重 TV/，实际=%q", rel2.String())
	}

	// 3. 默认行为不变：library_path="/media/Tv" + type="电视剧" + category="日韩剧" -> 电视剧/日韩剧/...
	tvMediaPlainCat := &domain.MediaInfo{
		Title:    "孤单又灿烂的神：鬼怪",
		Year:     "2016",
		Type:     domain.MediaTypeTV,
		Category: "日韩剧",
	}
	polDefault := resolvedDirectoryPolicy{
		DestStorage:    "local",
		DestRoot:       "/media/Tv",
		Renaming:       true,
		HasFolderFlags: true,
		UseTypeFolder:  true,
		UseCatFolder:   true,
	}
	rel3, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMediaPlainCat, "/downloads/Goblin.S01E01.mkv", polDefault)
	if err != nil {
		t.Fatalf("默认类型+分类行为失败: %v", err)
	}
	if !strings.HasPrefix(rel3.String(), "电视剧/日韩剧/") {
		t.Fatalf("无重叠时应保持 电视剧/日韩剧/ 前缀，实际=%q", rel3.String())
	}

	// 4. Renaming=false 时同样对 library_path 尾段与多级分类首段去重
	polNoRename := polTv
	polNoRename.Renaming = false
	relNoRename, err := buildMediaRelPathForPolicyWithMeta(ctx, database, catMatcher, nil, tvParsed, tvMedia, "/downloads/Goblin.S01E01.mkv", polNoRename)
	if err != nil {
		t.Fatalf("Renaming=false 去重失败: %v", err)
	}
	if relNoRename.String() != "日韩剧/Goblin.S01E01.mkv" {
		t.Fatalf("Renaming=false 期望 日韩剧/Goblin.S01E01.mkv，实际=%q", relNoRename.String())
	}

	// 5. 115 目录监控 buildTargetRelPath 与 buildMediaRelPathForPolicyWithMeta 保持完全一致
	mon := &u115DirectoryMonitor{
		deps: transferJobDeps{
			DB:              database,
			CategoryMatcher: catMatcher,
		},
	}
	relMon, err := mon.buildTargetRelPath(ctx, tvParsed, tvMedia, u115VideoCandidate{
		Path: "/inbox/Goblin.S01E01.mkv",
		Name: "Goblin.S01E01.mkv",
	}, polTv)
	if err != nil {
		t.Fatalf("u115DirectoryMonitor.buildTargetRelPath failed: %v", err)
	}
	if relMon.String() != rel1.String() {
		t.Fatalf("115 目录监控路径应与标准整理一致: got=%q want=%q", relMon.String(), rel1.String())
	}

	// 6. library_path="/media/Tv" + TV_RENAME_FORMAT 首段包含 "Tv/" -> 剥离首段 Tv/，无 Tv/Tv
	if err := database.SetConfig(ctx, "TV_RENAME_FORMAT", "Tv/{{title}} ({{year}})/Season {{season}}/{{title}} - {{season_episode}}{{fileExt}}"); err != nil {
		t.Fatalf("写入 TV_RENAME_FORMAT 失败: %v", err)
	}
	polTplOnly := resolvedDirectoryPolicy{
		DestStorage:    "local",
		DestRoot:       "/media/Tv",
		Renaming:       true,
		HasFolderFlags: true,
		UseTypeFolder:  false,
		UseCatFolder:   false,
	}
	relTpl, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, tvParsed, tvMediaPlainCat, "/downloads/Goblin.S01E01.mkv", polTplOnly)
	if err != nil {
		t.Fatalf("模板首段重叠去重失败: %v", err)
	}
	wantTplRel := "孤单又灿烂的神：鬼怪 (2016)/Season 1/孤单又灿烂的神：鬼怪 - S01E01.mkv"
	if relTpl.String() != wantTplRel {
		t.Fatalf("模板首段 Tv/ 应被剥离，期望=%q 实际=%q", wantTplRel, relTpl.String())
	}

	// 7. 防误伤负例：library_path="/media/Movies" + 单层电影目录 "Movies/Movies.mkv" 绝不剥离
	if err := database.SetConfig(ctx, "MOVIE_RENAME_FORMAT", "{{title}}/{{title}}{{fileExt}}"); err != nil {
		t.Fatalf("写入 MOVIE_RENAME_FORMAT 失败: %v", err)
	}
	movieParsed := &domain.ParsedMedia{
		Title: "Movies",
		Year:  "2024",
		Type:  domain.MediaTypeMovie,
	}
	movieMedia := &domain.MediaInfo{
		Title: "Movies",
		Year:  "2024",
		Type:  domain.MediaTypeMovie,
	}
	polMovie := resolvedDirectoryPolicy{
		DestStorage:    "local",
		DestRoot:       "/media/Movies",
		Renaming:       true,
		HasFolderFlags: true,
		UseTypeFolder:  false,
		UseCatFolder:   false,
	}
	relMovie, err := buildMediaRelPathForPolicyWithMeta(ctx, database, nil, nil, movieParsed, movieMedia, "/downloads/Movies.2024.mkv", polMovie)
	if err != nil {
		t.Fatalf("同名电影防误伤用例失败: %v", err)
	}
	if relMovie.String() != "Movies/Movies.mkv" {
		t.Fatalf("单层同名电影目录 Movies/Movies.mkv 绝不可被误剥离，实际=%q", relMovie.String())
	}
}
