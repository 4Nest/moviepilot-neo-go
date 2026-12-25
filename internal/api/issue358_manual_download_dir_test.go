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

type issue358CaptureDriver struct {
	mu       sync.Mutex
	captured []downloader.AddOptions
}

func (d *issue358CaptureDriver) Name() string                         { return "qB-Issue358" }
func (d *issue358CaptureDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue358CaptureDriver) Ping(context.Context) (string, error) { return "v5.0", nil }
func (d *issue358CaptureDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	d.captured = append(d.captured, opts)
	idx := len(d.captured)
	d.mu.Unlock()
	return &downloader.AddResult{
		Hash: fmt.Sprintf("%040x", idx),
		Name: opts.FileName,
	}, nil
}
func (d *issue358CaptureDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *issue358CaptureDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue358CaptureDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue358CaptureDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue358CaptureDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue358CaptureDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue358CaptureDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue358CaptureDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue358CaptureDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue358CaptureDriver) Reannounce(context.Context, []string) error { return nil }
func (d *issue358CaptureDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}

type issue358CountingRecognizer struct {
	inner           domain.MediaRecognizer
	nonFileParseCnt atomic.Int32
}

func (r *issue358CountingRecognizer) Parse(ctx context.Context, title, subtitle string, dirChain []string, isFile bool) (*domain.ParsedMedia, error) {
	if !isFile {
		r.nonFileParseCnt.Add(1)
	}
	return r.inner.Parse(ctx, title, subtitle, dirChain, isFile)
}

func (r *issue358CountingRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	return r.inner.ParseBatch(ctx, items)
}

func TestIssue358_ManualDownloadPreRecognizeAndConsistentPath(t *testing.T) {
	ctx := context.Background()
	srv, database, jwtTok, _ := setupIssue316Server(t)

	logMgr, err := logging.NewManager(logging.Config{
		LogDir: filepath.Join(t.TempDir(), "logs"),
	})
	if err != nil {
		t.Fatalf("init log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	dlMgr := downloader.NewMultiManager(nil)
	drv := &issue358CaptureDriver{}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-Issue358",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	recog := &issue358CountingRecognizer{
		inner: metainfo.NewEngine(metainfo.ParseOptions{}),
	}
	srv.deps.Downloader = dlMgr
	srv.deps.Recognizer = recog
	srv.deps.Logs = logMgr

	// 写入 Issue #358 同构 Directories 配置：仅包含带 media_type 的规则，电影优先级高于电视剧
	dirs := []any{
		map[string]any{
			"name":           "动漫",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "动漫",
			"download_path":  "/media/download/anime",
			"monitor_type":   "downloader",
			"priority":       0,
		},
		map[string]any{
			"name":           "综艺",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "综艺",
			"download_path":  "/media/download/variety",
			"monitor_type":   "downloader",
			"priority":       1,
		},
		map[string]any{
			"name":           "电影",
			"storage":        "local",
			"media_type":     "电影",
			"media_category": "",
			"download_path":  "/movies/download/movie",
			"monitor_type":   "downloader",
			"priority":       2,
		},
		map[string]any{
			"name":           "电视剧",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "",
			"download_path":  "/media/download/tv",
			"monitor_type":   "downloader",
			"priority":       3,
		},
		map[string]any{
			"name":           "电影保种",
			"storage":        "local",
			"media_type":     "电影",
			"media_category": "",
			"download_path":  "/media4/downloads/seed",
			"monitor_type":   "downloader",
			"priority":       4,
		},
		map[string]any{
			"name":           "电视剧保种",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "",
			"download_path":  "/media3/downloads/seed",
			"monitor_type":   "downloader",
			"priority":       5,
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
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download", &body)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/download status=%d body=%s", rec.Code, rec.Body.String())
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

	// 场景 1：MediaIn.Type/Category/SavePath 为空、TMDBID=0，但种子标题含剧集特征 -> 前置识别电视剧，路由到 /media/download/tv
	tvTitle := "Example Series S01E12 1080p WEB-DL AAC2.0 H.264-GROUP"
	postDownload(map[string]any{
		"magnet": "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"torrent_in": map[string]any{
			"title":     tvTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"type":     "",
			"tmdbid":   0,
			"category": "",
		},
	})

	if got := recog.nonFileParseCnt.Load(); got != 1 {
		t.Fatalf("前置与落库应复用同一次 Recognizer.Parse(isFile=false)，实际调用次数=%d", got)
	}

	// 场景 2：MediaIn.Type 为空且标题无剧集特征，仅有带 media_type 的规则 -> 不得误选电影目录，传入空路径交由下载器默认
	unknownTitle := "Mystery Archive 2025 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet": "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"torrent_in": map[string]any{
			"title":     unknownTitle,
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"type":     "",
			"tmdbid":   0,
			"category": "",
		},
	})

	// 场景 3：MediaIn.Type 为空但 TorrentIn.Category 为 "动漫" -> 推导为电视剧+动漫，命中 /media/download/anime
	animeTitle := "Sample OVA Special 2025 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet": "magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc",
		"torrent_in": map[string]any{
			"title":     animeTitle,
			"category":  "动漫",
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"type":     "",
			"tmdbid":   0,
			"category": "",
		},
	})

	// 场景 4：显式传入带 local: 前缀的 save_path -> 透传去前缀后的路径，不走 Directories 规则
	manualTitle := "Explicit Path Series S02E03 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddddd",
		"save_path": "local:/custom/manual/path",
		"torrent_in": map[string]any{
			"title":     manualTitle,
			"site_name": "DemoSite",
		},
	})

	drv.mu.Lock()
	gotOpts := append([]downloader.AddOptions(nil), drv.captured...)
	drv.mu.Unlock()
	if len(gotOpts) != 4 {
		t.Fatalf("expected 4 AddTorrent calls, got %d", len(gotOpts))
	}
	wantDownloaderPaths := []string{
		"/media/download/tv",
		"",
		"/media/download/anime",
		"/custom/manual/path",
	}
	for i, want := range wantDownloaderPaths {
		if gotOpts[i].SavePath != want {
			t.Fatalf("call #%d downloader opts.SavePath = %q, want %q", i+1, gotOpts[i].SavePath, want)
		}
	}

	hist, err := database.ListDownloadHistory(ctx, 1, 20)
	if err != nil {
		t.Fatalf("list download history: %v", err)
	}
	byTitle := make(map[string]struct {
		Path     string
		Type     string
		Seasons  string
		Episodes string
	}, len(hist))
	for _, row := range hist {
		byTitle[row.TorrentName] = struct {
			Path     string
			Type     string
			Seasons  string
			Episodes string
		}{
			Path:     row.Path,
			Type:     row.Type,
			Seasons:  row.Seasons,
			Episodes: row.Episodes,
		}
	}

	if r, ok := byTitle[tvTitle]; !ok {
		t.Fatalf("missing downloadhistory for %q", tvTitle)
	} else if r.Path != "/media/download/tv" || r.Type != string(domain.MediaTypeTV) || r.Seasons != "S01" || r.Episodes != "E12" {
		t.Fatalf("tv downloadhistory mismatch: got=%+v", r)
	}
	if r, ok := byTitle[unknownTitle]; !ok {
		t.Fatalf("missing downloadhistory for %q", unknownTitle)
	} else if r.Path != "/" || r.Type != string(domain.MediaTypeUnknown) {
		t.Fatalf("unknown downloadhistory mismatch: got=%+v", r)
	}
	if r, ok := byTitle[animeTitle]; !ok {
		t.Fatalf("missing downloadhistory for %q", animeTitle)
	} else if r.Path != "/media/download/anime" || r.Type != string(domain.MediaTypeTV) {
		t.Fatalf("anime downloadhistory mismatch: got=%+v", r)
	}
	if r, ok := byTitle[manualTitle]; !ok {
		t.Fatalf("missing downloadhistory for %q", manualTitle)
	} else if r.Path != "/custom/manual/path" || r.Type != string(domain.MediaTypeTV) {
		t.Fatalf("manual downloadhistory mismatch: got=%+v", r)
	}

	// 验证推送完成日志中的 save_path 字段记录的是实际传给下载器的有效路径
	wantLogs := map[string]string{
		tvTitle:      "/media/download/tv",
		unknownTitle: "",
		animeTitle:   "/media/download/anime",
		manualTitle:  "/custom/manual/path",
	}
	for title, wantSP := range wantLogs {
		gotSP, found := findPushLogSavePath(title)
		if !found {
			t.Fatalf("missing push log for title=%q", title)
		}
		if gotSP != wantSP {
			t.Fatalf("push log save_path for %q = %q, want %q", title, gotSP, wantSP)
		}
	}
}

func TestIssue358_ManualDownloadTMDBCategoryPrecedesTorrentCategory(t *testing.T) {
	ctx := context.Background()
	srv, database, jwtTok, _ := setupIssue316Server(t)

	logMgr, err := logging.NewManager(logging.Config{
		LogDir: filepath.Join(t.TempDir(), "logs"),
	})
	if err != nil {
		t.Fatalf("init log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(`
movie: {}
tv:
  动漫:
    genre_ids: '16'
`)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}
	metaProvider := &issue322StubMetadataProvider{
		details: map[string]*domain.MediaInfo{
			"20001": {
				Title:    "示例动漫",
				Type:     domain.MediaTypeTV,
				TMDBID:   20001,
				GenreIDs: []int{16},
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaProvider)
	mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)

	dlMgr := downloader.NewMultiManager(nil)
	drv := &issue358CaptureDriver{}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-Issue358",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	srv.deps.Downloader = dlMgr
	srv.deps.Recognizer = metainfo.NewEngine(metainfo.ParseOptions{})
	srv.deps.MediaChain = mediaChain
	srv.deps.CategoryMatcher = catMatcher
	srv.deps.Logs = logMgr

	dirs := []any{
		map[string]any{
			"name":           "动漫",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "动漫",
			"download_path":  "/media/download/anime",
			"monitor_type":   "downloader",
			"priority":       0,
		},
		map[string]any{
			"name":           "电影",
			"storage":        "local",
			"media_type":     "电影",
			"media_category": "",
			"download_path":  "/movies/download/movie",
			"monitor_type":   "downloader",
			"priority":       1,
		},
		map[string]any{
			"name":           "电视剧",
			"storage":        "local",
			"media_type":     "电视剧",
			"media_category": "",
			"download_path":  "/media/download/tv",
			"monitor_type":   "downloader",
			"priority":       2,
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
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download", &body)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/download status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !resp.Success {
			t.Fatalf("expected success=true, got body=%s", rec.Body.String())
		}
	}

	// 场景 A：tmdbID > 0、MediaIn.Type="电视剧"、MediaIn.Category=""、TorrentIn.Category="HDTV"
	// 必须先走 MediaChain/CategoryMatcher 得到 "动漫"，命中 /media/download/anime，不可被 "HDTV" 截胡
	animeTitle := "Example Anime S01E05 1080p WEB-DL H.264-GROUP"
	postDownload(map[string]any{
		"magnet": "magnet:?xt=urn:btih:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		"torrent_in": map[string]any{
			"title":     animeTitle,
			"category":  "HDTV",
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"title":    "示例动漫",
			"type":     "电视剧",
			"tmdbid":   20001,
			"category": "",
		},
	})

	// 场景 B：显式传入 save_path 时不走 Directories 解析，但 TorrentIn.Category="动漫" 仍可在落库时兜底推导媒体类型
	explicitTitle := "Explicit Anime OVA 2025 1080p WEB-DL-GROUP"
	postDownload(map[string]any{
		"magnet":    "magnet:?xt=urn:btih:ffffffffffffffffffffffffffffffffffffffff",
		"save_path": "/custom/explicit/anime",
		"torrent_in": map[string]any{
			"title":     explicitTitle,
			"category":  "动漫",
			"site_name": "DemoSite",
		},
		"media_in": map[string]any{
			"type":     "",
			"tmdbid":   0,
			"category": "",
		},
	})

	drv.mu.Lock()
	gotOpts := append([]downloader.AddOptions(nil), drv.captured...)
	drv.mu.Unlock()
	if len(gotOpts) != 2 {
		t.Fatalf("expected 2 AddTorrent calls, got %d", len(gotOpts))
	}
	if gotOpts[0].SavePath != "/media/download/anime" {
		t.Fatalf("TMDB CategoryMatcher 应优先于 TorrentIn.Category=HDTV，期望 /media/download/anime，实际=%q", gotOpts[0].SavePath)
	}
	if gotOpts[1].SavePath != "/custom/explicit/anime" {
		t.Fatalf("显式 save_path 不应被覆盖，期望 /custom/explicit/anime，实际=%q", gotOpts[1].SavePath)
	}

	hist, err := database.ListDownloadHistory(ctx, 1, 10)
	if err != nil {
		t.Fatalf("list download history: %v", err)
	}
	byTitle := make(map[string]struct {
		Path     string
		Type     string
		Seasons  string
		Episodes string
	}, len(hist))
	for _, row := range hist {
		byTitle[row.TorrentName] = struct {
			Path     string
			Type     string
			Seasons  string
			Episodes string
		}{
			Path:     row.Path,
			Type:     row.Type,
			Seasons:  row.Seasons,
			Episodes: row.Episodes,
		}
	}
	if r, ok := byTitle[animeTitle]; !ok || r.Path != "/media/download/anime" || r.Type != string(domain.MediaTypeTV) || r.Seasons != "S01" || r.Episodes != "E05" {
		t.Fatalf("anime downloadhistory mismatch: ok=%v got=%+v", ok, r)
	}
	if r, ok := byTitle[explicitTitle]; !ok || r.Path != "/custom/explicit/anime" || r.Type != string(domain.MediaTypeTV) {
		t.Fatalf("explicit downloadhistory mismatch: ok=%v got=%+v", ok, r)
	}

	dlLogs, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeDownload, Limit: 50})
	if err != nil {
		t.Fatalf("query download logs: %v", err)
	}
	foundAnimeLog := false
	for _, item := range dlLogs.Items {
		if strings.Contains(item.Message, "已推送下载任务至") && fmt.Sprint(item.Fields["title"]) == animeTitle {
			if got := fmt.Sprint(item.Fields["save_path"]); got != "/media/download/anime" {
				t.Fatalf("push log save_path = %q, want /media/download/anime", got)
			}
			foundAnimeLog = true
		}
	}
	if !foundAnimeLog {
		t.Fatalf("missing push log for title=%q", animeTitle)
	}
}
