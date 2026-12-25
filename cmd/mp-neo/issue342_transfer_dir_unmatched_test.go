package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

const issue342PartialCategoryYAML = `
movie: {}
tv:
  动漫:
    genre_ids: '16'
`

func TestIssue342_TransferDirRuleUnmatchedPenalty(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue342.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 验证最小复现 category.yaml：非动漫普通电视剧匹配出空二级分类，动漫匹配出 "动漫"
	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(issue342PartialCategoryYAML)
	if err != nil {
		t.Fatalf("load category yaml: %v", err)
	}
	dramaCat := catMatcher.MatchMediaInfo(&domain.MediaInfo{
		Type:     domain.MediaTypeTV,
		Title:    "普通剧集样本",
		GenreIDs: []int{18},
	})
	if dramaCat != "" {
		t.Fatalf("普通剧集预期未命中二级分类(\"\")，实际=%q", dramaCat)
	}
	animeCat := catMatcher.MatchMediaInfo(&domain.MediaInfo{
		Type:     domain.MediaTypeTV,
		Title:    "动漫样本",
		GenreIDs: []int{16},
	})
	if animeCat != "动漫" {
		t.Fatalf("动漫剧集预期命中二级分类 \"动漫\"，实际=%q", animeCat)
	}

	// 场景 1~4：限定 media_category 规则（priority: 1）排在通配规则（priority: 2）之前，且共享同一 download_path
	sharedRules := []any{
		map[string]any{
			"name":            "动漫目录",
			"priority":        1,
			"storage":         "local",
			"download_path":   "/downloads/tv",
			"media_type":      "电视剧",
			"media_category":  "动漫",
			"library_storage": "local",
			"library_path":    "/media/anime",
			"monitor_type":    "downloader",
			"transfer_type":   "link",
		},
		map[string]any{
			"name":            "普通剧集通配目录",
			"priority":        2,
			"storage":         "local",
			"download_path":   "/downloads/tv",
			"media_type":      "电视剧",
			"media_category":  "",
			"library_storage": "local",
			"library_path":    "/media/tv",
			"monitor_type":    "downloader",
			"transfer_type":   "link",
		},
	}
	if err := database.SetConfig(ctx, "Directories", sharedRules); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 1. 共享 download_path + mediaCategory == ""：必须命中通配规则 /media/tv，不可被高优先级限定规则 /media/anime 截胡
	polSharedEmpty := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/tv/Drama.S01E01.mkv", domain.MediaTypeTV, dramaCat, "/fallback")
	if polSharedEmpty.DestRoot != "/media/tv" {
		t.Fatalf("共享源目录且空二级分类应命中通配规则 /media/tv，实际=%q", polSharedEmpty.DestRoot)
	}

	// 2. 未命中 download_path 落入 mediaFallbackEntry + mediaCategory == ""：同样必须命中通配规则 /media/tv
	polFallbackEmpty := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/other/Drama.S01E01.mkv", domain.MediaTypeTV, dramaCat, "/fallback")
	if polFallbackEmpty.DestRoot != "/media/tv" {
		t.Fatalf("mediaFallbackEntry 且空二级分类应命中通配规则 /media/tv，实际=%q", polFallbackEmpty.DestRoot)
	}

	// 3. 精准命中 mediaCategory == "动漫"（共享源目录与 mediaFallbackEntry 均命中 /media/anime）
	polAnimeShared := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/tv/Anime.S01E01.mkv", domain.MediaTypeTV, animeCat, "/fallback")
	if polAnimeShared.DestRoot != "/media/anime" {
		t.Fatalf("共享源目录精准命中动漫分类应路由至 /media/anime，实际=%q", polAnimeShared.DestRoot)
	}
	polAnimeFallback := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/other/Anime.S01E01.mkv", domain.MediaTypeTV, animeCat, "/fallback")
	if polAnimeFallback.DestRoot != "/media/anime" {
		t.Fatalf("mediaFallbackEntry 精准命中动漫分类应路由至 /media/anime，实际=%q", polAnimeFallback.DestRoot)
	}

	// 4. mediaCategory 非空且不匹配（如 "纪录片"）：不命中限定规则，命中通配规则 /media/tv
	polMismatchCat := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/tv/Doc.S01E01.mkv", domain.MediaTypeTV, "纪录片", "/fallback")
	if polMismatchCat.DestRoot != "/media/tv" {
		t.Fatalf("非空且不匹配的二级分类应跳过限定规则并命中 /media/tv，实际=%q", polMismatchCat.DestRoot)
	}

	// 5. 无通配规则且 mediaCategory == ""：整理侧兼容兜底行为与下载侧 ResolveDownloadDirFromRules 一致
	onlyRestrictedRules := []any{
		map[string]any{
			"name":            "仅限定动漫目录",
			"priority":        1,
			"storage":         "local",
			"download_path":   "/downloads/tv",
			"media_type":      "电视剧",
			"media_category":  "动漫",
			"library_storage": "local",
			"library_path":    "/media/anime",
			"monitor_type":    "downloader",
			"transfer_type":   "link",
		},
	}
	if err := database.SetConfig(ctx, "Directories", onlyRestrictedRules); err != nil {
		t.Fatalf("set restricted Directories: %v", err)
	}
	dlDirOnlyRestricted := domain.ResolveDownloadDirFromRules(onlyRestrictedRules, domain.MediaTypeTV, "")
	if dlDirOnlyRestricted != "/downloads/tv" {
		t.Fatalf("下载侧无通配规则兜底预期 /downloads/tv，实际=%q", dlDirOnlyRestricted)
	}
	polOnlyRestricted := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/tv/Drama.S01E01.mkv", domain.MediaTypeTV, "", "/fallback")
	if polOnlyRestricted.DestRoot != "/media/anime" {
		t.Fatalf("整理侧无通配规则且空分类应与下载侧一致兼容兜底命中 /media/anime，实际=%q", polOnlyRestricted.DestRoot)
	}
	polOnlyRestrictedMismatch := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/downloads/tv/Doc.S01E01.mkv", domain.MediaTypeTV, "纪录片", "/fallback")
	if polOnlyRestrictedMismatch.DestRoot != "/fallback" {
		t.Fatalf("无通配规则且非空分类不匹配时不应命中限定规则，预期回退 /fallback，实际=%q", polOnlyRestrictedMismatch.DestRoot)
	}
}

func TestIssue342_Cloud115OfflineAndMonitorDirRuleUnmatchedPenalty(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue342_u115.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	u115Rules := []any{
		map[string]any{
			"name":            "115动漫规则",
			"priority":        1,
			"storage":         "u115",
			"download_path":   "/待整理/剧集",
			"media_type":      "电视剧",
			"media_category":  "动漫",
			"library_storage": "u115",
			"library_path":    "/媒体库/动漫",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
		},
		map[string]any{
			"name":            "115普通剧集规则",
			"priority":        2,
			"storage":         "u115",
			"download_path":   "/待整理/剧集",
			"media_type":      "电视剧",
			"media_category":  "",
			"library_storage": "u115",
			"library_path":    "/媒体库/剧集",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
		},
	}
	if err := database.SetConfig(ctx, "Directories", u115Rules); err != nil {
		t.Fatalf("set u115 Directories: %v", err)
	}

	// 1. 115 离线整理（共享源前缀 & mediaFallbackEntry）
	offShared, ok := resolveCloud115OfflineDirectoryPolicy(ctx, database, "/待整理/剧集/Drama.S01E01.mkv", domain.MediaTypeTV, "", api.DefaultStagingPrefixes)
	if !ok || offShared.DestRoot != "/媒体库/剧集" {
		t.Fatalf("115离线共享源前缀空分类应命中 /媒体库/剧集，实际 ok=%v dest=%q", ok, offShared.DestRoot)
	}
	offFallback, ok := resolveCloud115OfflineDirectoryPolicy(ctx, database, "/云下载/Drama.S01E01.mkv", domain.MediaTypeTV, "", api.DefaultStagingPrefixes)
	if !ok || offFallback.DestRoot != "/媒体库/剧集" {
		t.Fatalf("115离线 mediaFallbackEntry 空分类应命中 /媒体库/剧集，实际 ok=%v dest=%q", ok, offFallback.DestRoot)
	}
	offAnime, ok := resolveCloud115OfflineDirectoryPolicy(ctx, database, "/云下载/Anime.S01E01.mkv", domain.MediaTypeTV, "动漫", api.DefaultStagingPrefixes)
	if !ok || offAnime.DestRoot != "/媒体库/动漫" {
		t.Fatalf("115离线精准动漫分类应命中 /媒体库/动漫，实际 ok=%v dest=%q", ok, offAnime.DestRoot)
	}

	// 2. 115 云盘目录监控（共享监控源目录）
	plan := collectU115DirectoryMonitorScanPlan(ctx, database, "/strm", "")
	monEmpty, ok := resolveU115MonitorDirectoryPolicy(ctx, database, "/待整理/剧集/Drama.S01E01.mkv", domain.MediaTypeTV, "", api.DefaultStagingPrefixes, plan)
	if !ok || monEmpty.DestRoot != "/媒体库/剧集" {
		t.Fatalf("115目录监控空分类应命中 /媒体库/剧集，实际 ok=%v dest=%q", ok, monEmpty.DestRoot)
	}
	monAnime, ok := resolveU115MonitorDirectoryPolicy(ctx, database, "/待整理/剧集/Anime.S01E01.mkv", domain.MediaTypeTV, "动漫", api.DefaultStagingPrefixes, plan)
	if !ok || monAnime.DestRoot != "/媒体库/动漫" {
		t.Fatalf("115目录监控精准动漫分类应命中 /媒体库/动漫，实际 ok=%v dest=%q", ok, monAnime.DestRoot)
	}
}
