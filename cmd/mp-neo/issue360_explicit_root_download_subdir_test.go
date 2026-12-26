package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type issue360CountingMetadataProvider struct {
	details   map[string]*domain.MediaInfo
	detailCnt atomic.Int32
}

func (p *issue360CountingMetadataProvider) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue360CountingMetadataProvider) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue360CountingMetadataProvider) GetMediaDetail(_ context.Context, _ string, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	p.detailCnt.Add(1)
	if m, ok := p.details[id]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}
func (p *issue360CountingMetadataProvider) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (p *issue360CountingMetadataProvider) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (p *issue360CountingMetadataProvider) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue360_SubscribeAndWorkflow_ExplicitRootSavePath_And_PathMappings(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue360.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(api.DefaultCategoryYAML)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}
	metaProvider := &issue360CountingMetadataProvider{
		details: map[string]*domain.MediaInfo{
			"4001": {Title: "示例国漫", Type: domain.MediaTypeTV, TMDBID: 4001, GenreIDs: []int{16}, OriginCountry: []string{"CN"}},
			"4002": {Title: "示例美剧", Type: domain.MediaTypeTV, TMDBID: 4002, OriginCountry: []string{"US"}},
			"4003": {Title: "示例日番", Type: domain.MediaTypeTV, TMDBID: 4003, GenreIDs: []int{16}, OriginCountry: []string{"JP"}},
			"4004": {Title: "示例华语片", Type: domain.MediaTypeMovie, TMDBID: 4004, OriginalLanguage: "zh"},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaProvider)
	mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)

	dlMgr := downloader.NewMultiManager(nil)
	drv := &stubDownloaderDriver{
		name: "qB-MultiDisk",
		seqHashes: []string{
			"a000000000000000000000000000000000000001",
			"a000000000000000000000000000000000000002",
			"a000000000000000000000000000000000000003",
			"a000000000000000000000000000000000000004",
			"a000000000000000000000000000000000000005",
			"a000000000000000000000000000000000000006",
			"a000000000000000000000000000000000000007",
			"a000000000000000000000000000000000000008",
		},
	}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-MultiDisk",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
		PathMappings: []downloader.PathMapping{
			{RemotePrefix: "/qb_disk1", LocalPrefix: "/Media1/Downloads"},
			{RemotePrefix: "/qb_disk2", LocalPrefix: "/Media2/Downloads"},
		},
	}, drv)

	// 多盘 Directories 配置
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                     "媒体库1",
			"priority":                 0,
			"monitor_type":             "downloader",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"library_path":             "/Media1/Library",
			"transfer_type":            "link",
		},
		map[string]any{
			"name":                     "媒体库2",
			"priority":                 1,
			"monitor_type":             "downloader",
			"download_path":            "/Media2/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"library_path":             "/Media2/Library",
			"transfer_type":            "link",
		},
		map[string]any{
			"name":                     "媒体库3平铺",
			"priority":                 2,
			"monitor_type":             "downloader",
			"download_path":            "/Media3/Flat",
			"download_type_folder":     false,
			"download_category_folder": false,
			"library_path":             "/Media3/Library",
			"transfer_type":            "link",
		},
	}); err != nil {
		t.Fatal(err)
	}

	dlAdapter := chain.NewDownloaderDispatcherAdapter(dlMgr).
		WithHistoryDB(database).
		WithDownloadDirResolver(buildSubscribeDownloadDirResolver(database, mediaChain, catMatcher))

	dispatchSub := func(sub *chain.SubscribeRecord, hexDigit string) string {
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

	// 1. 订阅未指定 SavePath -> 默认命中高优先级 媒体库1 并拼子目录
	if got := dispatchSub(&chain.SubscribeRecord{ID: 1, Name: "示例国漫", Type: domain.MediaTypeTV, TMDBID: 4001}, "1"); got != "/Media1/Downloads/电视剧/国漫" {
		t.Fatalf("未指定 SavePath 应落入媒体库1子目录，实际=%q", got)
	}

	// 2. 订阅显式指定第二块盘规则根目录（带末尾斜杠）-> 自动拼接 /Media2/Downloads/电视剧/欧美剧
	if got := dispatchSub(&chain.SubscribeRecord{ID: 2, Name: "示例美剧", Type: domain.MediaTypeTV, TMDBID: 4002, SavePath: "/Media2/Downloads/"}, "2"); got != "/Media2/Downloads/电视剧/欧美剧" {
		t.Fatalf("显式指定媒体库2根目录应自动拼接子目录，实际=%q", got)
	}

	// 3. 订阅显式指定带 local: 前缀的第二块盘规则根目录 -> 剥离 local: 并拼接 /Media2/Downloads/电视剧/日番
	if got := dispatchSub(&chain.SubscribeRecord{ID: 3, Name: "示例日番", Type: domain.MediaTypeTV, TMDBID: 4003, SavePath: "local:/Media2/Downloads/"}, "3"); got != "/Media2/Downloads/电视剧/日番" {
		t.Fatalf("带 local: 前缀的媒体库2根目录应去前缀并拼接子目录，实际=%q", got)
	}

	cntBeforePassthrough := metaProvider.detailCnt.Load()

	// 4. 订阅显式指定普通自定义路径 -> 原样透传且不发无谓 TMDB 请求
	if got := dispatchSub(&chain.SubscribeRecord{ID: 4, Name: "示例美剧", Type: domain.MediaTypeTV, TMDBID: 4002, SavePath: "/Custom/Sub/Save"}, "4"); got != "/Custom/Sub/Save" {
		t.Fatalf("显式自定义路径应原样透传，实际=%q", got)
	}
	// 5. 订阅显式指定已含子目录路径 -> 原样透传不重复追加且不发无谓 TMDB 请求
	if got := dispatchSub(&chain.SubscribeRecord{ID: 5, Name: "示例美剧", Type: domain.MediaTypeTV, TMDBID: 4002, SavePath: "/Media2/Downloads/电视剧/欧美剧"}, "5"); got != "/Media2/Downloads/电视剧/欧美剧" {
		t.Fatalf("已带子目录路径应原样透传不重复追加，实际=%q", got)
	}
	// 6. 订阅显式指定关闭子目录开关的第三块盘根目录 -> 保持平铺且不发无谓 TMDB 请求
	if got := dispatchSub(&chain.SubscribeRecord{ID: 6, Name: "示例国漫", Type: domain.MediaTypeTV, TMDBID: 4001, SavePath: "/Media3/Flat/"}, "6"); got != "/Media3/Flat/" {
		t.Fatalf("关闭开关的规则根目录应保持平铺，实际=%q", got)
	}
	if gotCnt := metaProvider.detailCnt.Load(); gotCnt != cntBeforePassthrough {
		t.Fatalf("非根自定义/已含子目录/平铺根场景不得多发 TMDB 请求: before=%d after=%d", cntBeforePassthrough, gotCnt)
	}

	// 7. 工作流下载通道（workflowDownloadGateway.DownloadSingle）同样支持显式第二块盘根路径自动拼接 + 自定义路径透传
	wfGateway := &workflowDownloadGateway{
		dlMgr:     dlMgr,
		dlAdapter: dlAdapter,
	}
	if _, werr := wfGateway.DownloadSingle(ctx, workflow.DownloadAddRequest{
		SavePath: "/Media2/Downloads/",
		Torrent: workflow.TorrentContext{
			TorrentInfo: &domain.TorrentInfo{
				Title:     "Example.ZH.Movie.2025.2160p",
				Enclosure: "magnet:?xt=urn:btih:" + strings.Repeat("7", 40),
			},
			MediaInfo: &domain.MediaInfo{
				Title:  "示例华语片",
				Type:   domain.MediaTypeMovie,
				TMDBID: 4004,
			},
		},
	}); werr != nil {
		t.Fatalf("workflow DownloadSingle explicit root failed: %v", werr)
	}
	if _, werr := wfGateway.DownloadSingle(ctx, workflow.DownloadAddRequest{
		SavePath: "/Custom/Workflow/Save",
		Torrent: workflow.TorrentContext{
			TorrentInfo: &domain.TorrentInfo{
				Title:     "Example.ZH.Movie.Custom.2025.2160p",
				Enclosure: "magnet:?xt=urn:btih:" + strings.Repeat("8", 40),
			},
			MediaInfo: &domain.MediaInfo{
				Title:  "示例华语片",
				Type:   domain.MediaTypeMovie,
				TMDBID: 4004,
			},
		},
	}); werr != nil {
		t.Fatalf("workflow DownloadSingle custom path failed: %v", werr)
	}

	drv.mu.Lock()
	wfOpts := append([]downloader.AddOptions(nil), drv.addedOpts[6:]...)
	drv.mu.Unlock()
	if len(wfOpts) != 2 {
		t.Fatalf("expected 2 workflow AddTorrent calls, got %d", len(wfOpts))
	}
	if wfOpts[0].SavePath != "/Media2/Downloads/电影/华语电影" {
		t.Fatalf("工作流显式指定媒体库2根目录 SavePath = %q, want /Media2/Downloads/电影/华语电影", wfOpts[0].SavePath)
	}
	if wfOpts[1].SavePath != "/Custom/Workflow/Save" {
		t.Fatalf("工作流显式自定义 SavePath = %q, want /Custom/Workflow/Save", wfOpts[1].SavePath)
	}

	// 8. 校验 downloadhistory.Path 与第二块盘下发路径一致
	hist, err := database.ListDownloadHistory(ctx, 1, 20)
	if err != nil {
		t.Fatalf("list download history: %v", err)
	}
	histByHash := make(map[string]string, len(hist))
	for _, row := range hist {
		histByHash[row.DownloadHash] = row.Path
	}
	if got := histByHash["a000000000000000000000000000000000000002"]; got != "/Media2/Downloads/电视剧/欧美剧" {
		t.Fatalf("订阅媒体库2 downloadhistory.Path = %q, want /Media2/Downloads/电视剧/欧美剧", got)
	}
	if got := histByHash["a000000000000000000000000000000000000003"]; got != "/Media2/Downloads/电视剧/日番" {
		t.Fatalf("订阅带 local: 前缀媒体库2 downloadhistory.Path = %q, want /Media2/Downloads/电视剧/日番", got)
	}

	// 9. 验证第二块盘 PathMappings 往返（先拼本地子目录 -> MapToRemote -> MapToLocal -> 整理侧最长前缀命中媒体库2硬链接规则）
	localExplicitDir := resolveExplicitDownloadDirForMedia(ctx, database, "/Media2/Downloads/", domain.MediaTypeTV, "欧美剧")
	if localExplicitDir != "/Media2/Downloads/电视剧/欧美剧" {
		t.Fatalf("resolveExplicitDownloadDirForMedia = %q, want /Media2/Downloads/电视剧/欧美剧", localExplicitDir)
	}
	remoteDir := dlMgr.MapToRemote("qB-MultiDisk", localExplicitDir)
	if remoteDir != "/qb_disk2/电视剧/欧美剧" {
		t.Fatalf("MapToRemote(%q) = %q, want /qb_disk2/电视剧/欧美剧", localExplicitDir, remoteDir)
	}
	mappedBackLocalFile := dlMgr.MapToLocal("qB-MultiDisk", remoteDir+"/Show.S01E01.mkv")
	if mappedBackLocalFile != "/Media2/Downloads/电视剧/欧美剧/Show.S01E01.mkv" {
		t.Fatalf("MapToLocal 还原失败: %q", mappedBackLocalFile)
	}
	transferPol := resolveDirectoryRuleForMediaSource(ctx, database, mappedBackLocalFile, domain.MediaTypeTV, "欧美剧", "/fallback")
	if transferPol.DestRoot != "/Media2/Library" || transferPol.Mode != chain.TransferModeLocalLink {
		t.Fatalf("整理侧最长前缀递归匹配应命中 /Media2/Library 硬链接规则，实际=%+v", transferPol)
	}
}
