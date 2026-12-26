package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue360CaptureDriver struct {
	mu       sync.Mutex
	captured []downloader.AddOptions
}

func (d *issue360CaptureDriver) Name() string                         { return "qB-Issue360" }
func (d *issue360CaptureDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue360CaptureDriver) Ping(context.Context) (string, error) { return "v5.0", nil }
func (d *issue360CaptureDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	d.captured = append(d.captured, opts)
	idx := len(d.captured)
	d.mu.Unlock()
	return &downloader.AddResult{
		Hash: fmt.Sprintf("%040x", idx+100),
		Name: opts.FileName,
	}, nil
}
func (d *issue360CaptureDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *issue360CaptureDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue360CaptureDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue360CaptureDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue360CaptureDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue360CaptureDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue360CaptureDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue360CaptureDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue360CaptureDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue360CaptureDriver) Reannounce(context.Context, []string) error { return nil }
func (d *issue360CaptureDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}

type issue360CountingMetadataProvider struct {
	details    map[string]*domain.MediaInfo
	detailCnt  atomic.Int32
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

func TestIssue360_ExplicitRootSavePathAppendsSubdirsAndAvoidsUnnecessaryTMDB(t *testing.T) {
	ctx := context.Background()
	srv, database, jwtTok, _ := setupIssue316Server(t)

	logMgr, err := logging.NewManager(logging.Config{
		LogDir: filepath.Join(t.TempDir(), "logs"),
	})
	if err != nil {
		t.Fatalf("init log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(DefaultCategoryYAML)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}
	metaProvider := &issue360CountingMetadataProvider{
		details: map[string]*domain.MediaInfo{
			"30001": {
				Title:         "示例美剧",
				Type:          domain.MediaTypeTV,
				TMDBID:        30001,
				OriginCountry: []string{"US"},
			},
			"30002": {
				Title:            "示例华语片",
				Type:             domain.MediaTypeMovie,
				TMDBID:           30002,
				OriginalLanguage: "zh",
			},
			"30003": {
				Title:         "示例国漫",
				Type:          domain.MediaTypeTV,
				TMDBID:        30003,
				GenreIDs:      []int{16},
				OriginCountry: []string{"CN"},
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaProvider)
	mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)

	dlMgr := downloader.NewMultiManager(nil)
	drv := &issue360CaptureDriver{}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-Issue360",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	srv.deps.Downloader = dlMgr
	srv.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{})
	srv.deps.MediaChain = mediaChain
	srv.deps.CategoryMatcher = catMatcher
	srv.deps.Logs = logMgr

	// 多盘 Directories 配置：盘1高优双开、盘2次优双开、盘3关闭子目录开关保持平铺
	dirs := []any{
		map[string]any{
			"name":                     "媒体库1",
			"storage":                  "local",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"monitor_type":             "downloader",
			"priority":                 0,
		},
		map[string]any{
			"name":                     "媒体库2",
			"storage":                  "local",
			"download_path":            "/Media2/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"monitor_type":             "downloader",
			"priority":                 1,
		},
		map[string]any{
			"name":                     "媒体库3平铺",
			"storage":                  "local",
			"download_path":            "/Media3/Flat",
			"download_type_folder":     false,
			"download_category_folder": false,
			"monitor_type":             "downloader",
			"priority":                 2,
		},
	}
	if err := database.SetConfig(ctx, "Directories", dirs); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	h := srv.Handler()
	postDownload := func(payload map[string]any) {
		t.Helper()
		var body bytes.Buffer
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			t.Fatalf("encode payload: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download/", &body)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/download/ status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !resp.Success {
			t.Fatalf("expected success=true, got body=%s", rec.Body.String())
		}
	}

	findPushLogSavePath := func(title string) (string, bool) {
		t.Helper()
		dlLogs, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeDownload, Limit: 50})
		if err != nil {
			t.Fatalf("query download logs: %v", err)
		}
		for _, item := range dlLogs.Items {
			if !strings.Contains(item.Message, "已推送下载任务至") {
				continue
			}
			if fmt.Sprint(item.Fields["title"]) == title {
				return fmt.Sprint(item.Fields["save_path"]), true
			}
		}
		return "", false
	}

	// 场景 1：显式传入第二块盘规则根目录（带末尾斜杠），未传 category 与 type，且 torrent_in.category 为噪声 HDTV
	// -> 自动走 TMDB + CategoryYAML 补全为 电视剧/欧美剧，拼接 /Media2/Downloads/电视剧/欧美剧
	usTVTitle := "Example US Show S01E01 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000001",
		"save_path": "/Media2/Downloads/",
		"torrent_in": map[string]any{
			"title":     usTVTitle,
			"category":  "HDTV",
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":  "示例美剧",
			"tmdbid": 30001,
		},
	})
	if cnt := metaProvider.detailCnt.Load(); cnt != 1 {
		t.Fatalf("场景 1 命中双开根目录且缺分类应调用 1 次 TMDB GetDetail，实际=%d", cnt)
	}

	// 场景 2：油猴/API 显式传入带 local: 前缀的第二块盘规则根路径（电影）-> 去前缀并拼接 /Media2/Downloads/电影/华语电影
	zhMovieTitle := "Example ZH Movie 2025 2160p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000002",
		"save_path": "local:/Media2/Downloads/",
		"torrent_in": map[string]any{
			"title":     zhMovieTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":  "示例华语片",
			"type":   "电影",
			"tmdbid": 30002,
		},
	})
	if cnt := metaProvider.detailCnt.Load(); cnt != 2 {
		t.Fatalf("场景 2 命中双开根目录且缺分类应累计调用 2 次 TMDB GetDetail，实际=%d", cnt)
	}

	// 场景 3：显式传入普通自定义路径（非规则根），即使带 tmdbid 也不得追加子目录且不得发无谓 TMDB 请求
	customTitle := "Custom Path Show S02E01 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000003",
		"save_path": "/Custom/Manual/Save",
		"torrent_in": map[string]any{
			"title":     customTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":  "示例国漫",
			"type":   "电视剧",
			"tmdbid": 30003,
		},
	})
	if cnt := metaProvider.detailCnt.Load(); cnt != 2 {
		t.Fatalf("场景 3 非规则自定义路径不得多发 TMDB GetDetail，实际累计=%d", cnt)
	}

	// 场景 4：显式传入已包含子目录的路径 -> 原样透传绝不重复追加，且不发无谓 TMDB 请求
	subDirTitle := "Already Subdir Show S01E02 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000004",
		"save_path": "/Media2/Downloads/电视剧/欧美剧",
		"torrent_in": map[string]any{
			"title":     subDirTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":  "示例美剧",
			"type":   "电视剧",
			"tmdbid": 30001,
		},
	})
	if cnt := metaProvider.detailCnt.Load(); cnt != 2 {
		t.Fatalf("场景 4 已含子目录路径不得多发 TMDB GetDetail，实际累计=%d", cnt)
	}

	// 场景 5：显式传入关闭子目录开关的第三块盘根目录 -> 保持平铺，且不发无谓 TMDB 请求
	flatTitle := "Flat Disk Show S01E03 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000005",
		"save_path": "/Media3/Flat/",
		"torrent_in": map[string]any{
			"title":     flatTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":  "示例国漫",
			"type":   "电视剧",
			"tmdbid": 30003,
		},
	})
	if cnt := metaProvider.detailCnt.Load(); cnt != 2 {
		t.Fatalf("场景 5 关闭开关的规则根目录不得多发 TMDB GetDetail，实际累计=%d", cnt)
	}

	// 场景 6：显式传入第二块盘规则根目录但带恶意路径穿越分类 -> 仅追加合法类型段
	badCatTitle := "Bad Category Show S01E04 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:1000000000000000000000000000000000000006",
		"save_path": "/Media2/Downloads",
		"torrent_in": map[string]any{
			"title":     badCatTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":    "恶意分类测试",
			"type":     "电视剧",
			"category": "../etc",
		},
	})

	drv.mu.Lock()
	gotOpts := append([]downloader.AddOptions(nil), drv.captured...)
	drv.mu.Unlock()
	if len(gotOpts) != 6 {
		t.Fatalf("expected 6 AddTorrent calls, got %d", len(gotOpts))
	}
	wantPaths := []string{
		"/Media2/Downloads/电视剧/欧美剧",
		"/Media2/Downloads/电影/华语电影",
		"/Custom/Manual/Save",
		"/Media2/Downloads/电视剧/欧美剧",
		"/Media3/Flat/",
		"/Media2/Downloads/电视剧",
	}
	for i, want := range wantPaths {
		if gotOpts[i].SavePath != want {
			t.Fatalf("call #%d downloader opts.SavePath = %q, want %q", i+1, gotOpts[i].SavePath, want)
		}
	}

	// 验证 downloadhistory.Path 与推送日志 save_path 均与传给下载器的 SavePath 完全一致
	hist, err := database.ListDownloadHistory(ctx, 1, 20)
	if err != nil {
		t.Fatalf("list download history: %v", err)
	}
	histByTitle := make(map[string]string, len(hist))
	for _, row := range hist {
		histByTitle[row.TorrentName] = row.Path
	}

	wantByTitle := map[string]string{
		usTVTitle:    "/Media2/Downloads/电视剧/欧美剧",
		zhMovieTitle: "/Media2/Downloads/电影/华语电影",
		customTitle:  "/Custom/Manual/Save",
		subDirTitle:  "/Media2/Downloads/电视剧/欧美剧",
		flatTitle:    "/Media3/Flat/",
		badCatTitle:  "/Media2/Downloads/电视剧",
	}
	for title, wantSP := range wantByTitle {
		if gotHist, ok := histByTitle[title]; !ok || gotHist != wantSP {
			t.Fatalf("downloadhistory.Path for %q = (%v, %q), want %q", title, ok, gotHist, wantSP)
		}
		if gotLog, ok := findPushLogSavePath(title); !ok || gotLog != wantSP {
			t.Fatalf("push log save_path for %q = (%v, %q), want %q", title, ok, gotLog, wantSP)
		}
	}

	// 场景 7：MCP 下载入口同样支持显式规则根目录自动拼接与自定义路径原样透传
	mcpDL := &mcpDownloadAdapter{deps: srv.deps}
	ok1, msg1, _, err1 := mcpDL.Add(ctx, "admin", map[string]any{
		"enclosure": "magnet:?xt=urn:btih:1000000000000000000000000000000000000007",
		"title":     "MCP Disk2 Anime S01E01 1080p",
		"tmdbid":    30003,
		"save_path": "local:/Media2/Downloads/",
	})
	if !ok1 || err1 != nil {
		t.Fatalf("MCP Add #1 failed: ok=%v msg=%q err=%v", ok1, msg1, err1)
	}
	ok2, msg2, _, err2 := mcpDL.Add(ctx, "admin", map[string]any{
		"enclosure": "magnet:?xt=urn:btih:1000000000000000000000000000000000000008",
		"title":     "MCP Custom Path S01E02 1080p",
		"tmdbid":    30003,
		"save_path": "/Custom/MCP/Save",
	})
	if !ok2 || err2 != nil {
		t.Fatalf("MCP Add #2 failed: ok=%v msg=%q err=%v", ok2, msg2, err2)
	}
	drv.mu.Lock()
	mcpGot := append([]downloader.AddOptions(nil), drv.captured[6:]...)
	drv.mu.Unlock()
	if len(mcpGot) != 2 {
		t.Fatalf("expected 2 MCP AddTorrent calls, got %d", len(mcpGot))
	}
	if mcpGot[0].SavePath != "/Media2/Downloads/电视剧/国漫" {
		t.Fatalf("MCP explicit root SavePath = %q, want /Media2/Downloads/电视剧/国漫", mcpGot[0].SavePath)
	}
	if mcpGot[1].SavePath != "/Custom/MCP/Save" {
		t.Fatalf("MCP custom SavePath = %q, want /Custom/MCP/Save", mcpGot[1].SavePath)
	}
}
