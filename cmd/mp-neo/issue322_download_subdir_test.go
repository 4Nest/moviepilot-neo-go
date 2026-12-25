package main

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue322WiringMetadataProvider struct {
	details map[string]*domain.MediaInfo
}

func (p *issue322WiringMetadataProvider) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue322WiringMetadataProvider) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue322WiringMetadataProvider) GetMediaDetail(_ context.Context, _ string, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if m, ok := p.details[id]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}
func (p *issue322WiringMetadataProvider) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (p *issue322WiringMetadataProvider) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (p *issue322WiringMetadataProvider) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue322_DownloadDirResolver_CategoryYAML_ExplicitSavePath_And_PathMapping(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue322.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(api.DefaultCategoryYAML)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}
	metaProvider := &issue322WiringMetadataProvider{
		details: map[string]*domain.MediaInfo{
			"2001": {Title: "凡人修仙传", Type: domain.MediaTypeTV, TMDBID: 2001, GenreIDs: []int{16}, OriginCountry: []string{"CN"}},
			"2002": {Title: "葬送的芙莉莲", Type: domain.MediaTypeTV, TMDBID: 2002, GenreIDs: []int{16}, OriginCountry: []string{"JP"}},
			"2003": {Title: "流浪地球", Type: domain.MediaTypeMovie, TMDBID: 2003, OriginalLanguage: "zh"},
			"2004": {Title: "星际穿越", Type: domain.MediaTypeMovie, TMDBID: 2004, OriginalLanguage: "en"},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaProvider)
	mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)

	dlMgr := downloader.NewMultiManager(nil)
	drv := &stubDownloaderDriver{
		name: "qB-Main",
		seqHashes: []string{
			"1111111111111111111111111111111111111111",
			"2222222222222222222222222222222222222222",
			"3333333333333333333333333333333333333333",
			"4444444444444444444444444444444444444444",
			"5555555555555555555555555555555555555555",
			"6666666666666666666666666666666666666666",
		},
	}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-Main",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
		PathMappings: []downloader.PathMapping{
			{RemotePrefix: "/qb_downloads", LocalPrefix: "/Media1/Downloads"},
		},
	}, drv)

	// 复用与 app.go 一致的 WithDownloadDirResolver 接线逻辑
	dlAdapter := chain.NewDownloaderDispatcherAdapter(dlMgr).
		WithHistoryDB(database).
		WithDownloadDirResolver(func(rctx context.Context, sub *chain.SubscribeRecord, _ domain.TorrentInfo) string {
			if sub == nil {
				return ""
			}
			cat := ""
			if sub.TMDBID > 0 && mediaChain != nil {
				detail, derr := mediaChain.GetDetail(rctx, "tmdb", strconv.Itoa(sub.TMDBID), sub.Type)
				if derr == nil && detail != nil {
					cat = strings.TrimSpace(detail.Category)
					if cat == "" && catMatcher != nil {
						cat = strings.TrimSpace(catMatcher.MatchMediaInfo(detail))
					}
				}
			}
			if cat == "" {
				if meta := chain.SubscribeDispatchMetaFromContext(rctx); meta != nil {
					cat = strings.TrimSpace(meta.MediaCategory)
				}
			}
			return resolveDownloadDirForMedia(rctx, database, sub.Type, cat)
		})

	dispatch := func(sub *chain.SubscribeRecord, hexDigit string) string {
		t.Helper()
		tor := domain.TorrentInfo{
			Title:     sub.Name + ".S01E01",
			Enclosure: "magnet:?xt=urn:btih:" + strings.Repeat(hexDigit, 40),
		}
		if _, derr := dlAdapter.DispatchDownload(ctx, sub, tor, ""); derr != nil {
			t.Fatalf("DispatchDownload(%s) failed: %v", sub.Name, derr)
		}
		drv.mu.Lock()
		defer drv.mu.Unlock()
		return drv.addedOpts[len(drv.addedOpts)-1].SavePath
	}

	// 1. 缺省（默认均为 false）：保持平铺原 download_path
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "默认平铺",
			"monitor_type":  "downloader",
			"download_path": "/Media1/Downloads",
			"library_path":  "/Media1/Library",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := dispatch(&chain.SubscribeRecord{ID: 1, Name: "凡人修仙传", Type: domain.MediaTypeTV, TMDBID: 2001}, "1"); got != "/Media1/Downloads" {
		t.Fatalf("默认开关关闭应保持 /Media1/Downloads，实际=%q", got)
	}

	// 2. 仅开启 download_type_folder
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                     "仅媒体类型",
			"monitor_type":             "downloader",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": false,
			"library_path":             "/Media1/Library",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := dispatch(&chain.SubscribeRecord{ID: 2, Name: "葬送的芙莉莲", Type: domain.MediaTypeTV, TMDBID: 2002}, "2"); got != "/Media1/Downloads/电视剧" {
		t.Fatalf("仅开启 download_type_folder 应返回 /Media1/Downloads/电视剧，实际=%q", got)
	}

	// 3. 仅开启 download_category_folder
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                     "仅二级分类",
			"monitor_type":             "downloader",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     false,
			"download_category_folder": true,
			"library_path":             "/Media1/Library",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := dispatch(&chain.SubscribeRecord{ID: 3, Name: "流浪地球", Type: domain.MediaTypeMovie, TMDBID: 2003}, "3"); got != "/Media1/Downloads/华语电影" {
		t.Fatalf("仅开启 download_category_folder 应返回 /Media1/Downloads/华语电影，实际=%q", got)
	}

	// 4. 两者同开：覆盖 CategoryYAML 多分类（国漫 / 日番 / 外语电影）
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                     "类型与二级分类双开",
			"monitor_type":             "downloader",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"library_path":             "/Media1/Library",
			"transfer_type":            "link",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := dispatch(&chain.SubscribeRecord{ID: 4, Name: "凡人修仙传", Type: domain.MediaTypeTV, TMDBID: 2001}, "4"); got != "/Media1/Downloads/电视剧/国漫" {
		t.Fatalf("双开国漫应返回 /Media1/Downloads/电视剧/国漫，实际=%q", got)
	}
	if got := dispatch(&chain.SubscribeRecord{ID: 5, Name: "星际穿越", Type: domain.MediaTypeMovie, TMDBID: 2004}, "5"); got != "/Media1/Downloads/电影/外语电影" {
		t.Fatalf("双开外语电影应返回 /Media1/Downloads/电影/外语电影，实际=%q", got)
	}

	// 5. 订阅显式覆盖 SavePath 时不得追加规则子目录
	if got := dispatch(&chain.SubscribeRecord{ID: 6, Name: "葬送的芙莉莲", Type: domain.MediaTypeTV, TMDBID: 2002, SavePath: "/Explicit/Sub/Dir"}, "6"); got != "/Explicit/Sub/Dir" {
		t.Fatalf("订阅显式指定 SavePath 不应被规则追加子目录，实际=%q", got)
	}

	// 6. 下载器路径映射顺序与整理侧最长前缀递归匹配兼容性验证：
	//    先拼接本地下载子目录 -> MapToRemote 映为下载器路径 -> 下载完成 MapToLocal 还原 -> 整理侧按 download_path 最长前缀命中同一规则（硬链接）
	localDownloadDir := resolveDownloadDirForMedia(ctx, database, domain.MediaTypeTV, "日番")
	if localDownloadDir != "/Media1/Downloads/电视剧/日番" {
		t.Fatalf("resolveDownloadDirForMedia = %q, want /Media1/Downloads/电视剧/日番", localDownloadDir)
	}
	remoteDownloadDir := dlMgr.MapToRemote("qB-Main", localDownloadDir)
	if remoteDownloadDir != "/qb_downloads/电视剧/日番" {
		t.Fatalf("MapToRemote(%q) = %q, want /qb_downloads/电视剧/日番", localDownloadDir, remoteDownloadDir)
	}
	mappedBackLocalFile := dlMgr.MapToLocal("qB-Main", remoteDownloadDir+"/Frieren.S01E01.mkv")
	if mappedBackLocalFile != "/Media1/Downloads/电视剧/日番/Frieren.S01E01.mkv" {
		t.Fatalf("MapToLocal 还原失败: %q", mappedBackLocalFile)
	}
	transferPol := resolveDirectoryRuleForMediaSource(ctx, database, mappedBackLocalFile, domain.MediaTypeTV, "日番", "/fallback")
	if transferPol.DestRoot != "/Media1/Library" || transferPol.Mode != chain.TransferModeLocalLink {
		t.Fatalf("整理侧最长前缀递归匹配应命中 /Media1/Library 且保持硬链接模式，实际=%+v", transferPol)
	}
}
