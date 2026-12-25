package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue322CaptureDriver struct {
	mu       sync.Mutex
	captured []downloader.AddOptions
}

func (d *issue322CaptureDriver) Name() string                         { return "qB-Issue322" }
func (d *issue322CaptureDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue322CaptureDriver) Ping(context.Context) (string, error) { return "v5.0", nil }
func (d *issue322CaptureDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	d.captured = append(d.captured, opts)
	idx := len(d.captured)
	d.mu.Unlock()
	return &downloader.AddResult{
		Hash: strings.Repeat("b", 39) + string(rune('0'+idx)),
		Name: opts.FileName,
	}, nil
}
func (d *issue322CaptureDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *issue322CaptureDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue322CaptureDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue322CaptureDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue322CaptureDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue322CaptureDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue322CaptureDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue322CaptureDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue322CaptureDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue322CaptureDriver) Reannounce(context.Context, []string) error { return nil }
func (d *issue322CaptureDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}

type issue322StubMetadataProvider struct {
	details map[string]*domain.MediaInfo
}

func (p *issue322StubMetadataProvider) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue322StubMetadataProvider) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (p *issue322StubMetadataProvider) GetMediaDetail(_ context.Context, _ string, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if m, ok := p.details[id]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}
func (p *issue322StubMetadataProvider) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (p *issue322StubMetadataProvider) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (p *issue322StubMetadataProvider) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue322_DirectoriesWhitelistRoundTripAndDownloadSubdirAPI(t *testing.T) {
	ctx := context.Background()
	srv, database, jwtTok, _ := setupIssue316Server(t)

	// 注入真实 CategoryYAML 分类器 + MediaChain + Capture 下载器
	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(DefaultCategoryYAML)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}
	metaProvider := &issue322StubMetadataProvider{
		details: map[string]*domain.MediaInfo{
			"10001": {
				Title:         "凡人修仙传",
				Type:          domain.MediaTypeTV,
				TMDBID:        10001,
				GenreIDs:      []int{16},
				OriginCountry: []string{"CN"},
			},
			"10002": {
				Title:            "流浪地球",
				Type:             domain.MediaTypeMovie,
				TMDBID:           10002,
				OriginalLanguage: "zh",
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaProvider)
	mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)

	dlMgr := downloader.NewMultiManager(nil)
	drv := &issue322CaptureDriver{}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qB-Issue322",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	srv.deps.Downloader = dlMgr
	srv.deps.MediaChain = mediaChain
	srv.deps.CategoryMatcher = catMatcher
	h := srv.Handler()

	doJSON := func(method, target string, payload any) *httptest.ResponseRecorder {
		var body bytes.Buffer
		if payload != nil {
			_ = json.NewEncoder(&body).Encode(payload)
		}
		req := httptest.NewRequest(method, target, &body)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST + GET Directories 保留 download_type_folder / download_category_folder，继续裁剪 monitor_mode / notify
	rec := doJSON(http.MethodPost, "/api/v1/system/setting/Directories", []map[string]any{
		{
			"name":                     "主下载目录",
			"storage":                  "local",
			"download_path":            "/Media1/Downloads",
			"download_type_folder":     true,
			"download_category_folder": true,
			"library_storage":          "local",
			"library_path":             "/Media1/Library",
			"library_type_folder":      true,
			"library_category_folder":  true,
			"monitor_type":             "downloader",
			"monitor_mode":             "fast",
			"notify":                   true,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST Directories status=%d body=%s", rec.Code, rec.Body.String())
	}

	getRec := doJSON(http.MethodGet, "/api/v1/system/setting/Directories", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET Directories status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		Data struct {
			Value []map[string]any `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode GET Directories: %v", err)
	}
	if len(getResp.Data.Value) != 1 {
		t.Fatalf("expected 1 directory, got %d", len(getResp.Data.Value))
	}
	d0 := getResp.Data.Value[0]
	if d0["download_type_folder"] != true || d0["download_category_folder"] != true {
		t.Fatalf("GET Directories 未保留下载子目录开关: %v", d0)
	}
	if _, has := d0["monitor_mode"]; has {
		t.Fatalf("GET Directories 应继续剔除废弃键 monitor_mode")
	}
	if _, has := d0["notify"]; has {
		t.Fatalf("GET Directories 应继续剔除废弃键 notify")
	}

	// 2. POST /api/v1/download/ 未指定 save_path，且 media_in 仅带 tmdbid/type（未带 category）-> 走 CategoryYAML 自动算「国漫」
	dlRec1 := doJSON(http.MethodPost, "/api/v1/download/", map[string]any{
		"magnet": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"media_in": map[string]any{
			"title":  "凡人修仙传",
			"type":   "电视剧",
			"tmdbid": 10001,
		},
	})
	if dlRec1.Code != http.StatusOK {
		t.Fatalf("POST download 1 status=%d body=%s", dlRec1.Code, dlRec1.Body.String())
	}

	// 3. 电影走 CategoryYAML 自动算「华语电影」
	dlRec2 := doJSON(http.MethodPost, "/api/v1/download/", map[string]any{
		"magnet": "magnet:?xt=urn:btih:1123456789abcdef0123456789abcdef01234567",
		"media_in": map[string]any{
			"title":  "流浪地球",
			"type":   "电影",
			"tmdbid": 10002,
		},
	})
	if dlRec2.Code != http.StatusOK {
		t.Fatalf("POST download 2 status=%d body=%s", dlRec2.Code, dlRec2.Body.String())
	}

	// 4. 显式传入 save_path 时不得追加类型/分类子目录
	dlRec3 := doJSON(http.MethodPost, "/api/v1/download/", map[string]any{
		"magnet":    "magnet:?xt=urn:btih:2123456789abcdef0123456789abcdef01234567",
		"save_path": "/Custom/Manual/Save",
		"media_in": map[string]any{
			"title":    "凡人修仙传",
			"type":     "电视剧",
			"category": "国漫",
		},
	})
	if dlRec3.Code != http.StatusOK {
		t.Fatalf("POST download 3 status=%d body=%s", dlRec3.Code, dlRec3.Body.String())
	}

	// 5. 传入恶意穿越 category=../etc 时，拦截非法分类，结果严格落在 download_path 之下
	dlRec4 := doJSON(http.MethodPost, "/api/v1/download/", map[string]any{
		"magnet": "magnet:?xt=urn:btih:3123456789abcdef0123456789abcdef01234567",
		"media_in": map[string]any{
			"title":    "恶意测试",
			"type":     "电视剧",
			"category": "../etc",
		},
	})
	if dlRec4.Code != http.StatusOK {
		t.Fatalf("POST download 4 status=%d body=%s", dlRec4.Code, dlRec4.Body.String())
	}

	// 6. 关闭开关后（默认 false）保持原 download_path 平铺
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "平铺目录",
			"storage":       "local",
			"download_path": "/Media1/Flat",
			"monitor_type":  "downloader",
		},
	}); err != nil {
		t.Fatalf("set flat Directories: %v", err)
	}
	dlRec5 := doJSON(http.MethodPost, "/api/v1/download/", map[string]any{
		"magnet": "magnet:?xt=urn:btih:4123456789abcdef0123456789abcdef01234567",
		"media_in": map[string]any{
			"title":    "凡人修仙传",
			"type":     "电视剧",
			"category": "国漫",
		},
	})
	if dlRec5.Code != http.StatusOK {
		t.Fatalf("POST download 5 status=%d body=%s", dlRec5.Code, dlRec5.Body.String())
	}

	drv.mu.Lock()
	got := append([]downloader.AddOptions(nil), drv.captured...)
	drv.mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("expected 5 AddTorrent calls, got %d", len(got))
	}
	wantPaths := []string{
		"/Media1/Downloads/电视剧/国漫",
		"/Media1/Downloads/电影/华语电影",
		"/Custom/Manual/Save",
		"/Media1/Downloads/电视剧",
		"/Media1/Flat",
	}
	for i, want := range wantPaths {
		if got[i].SavePath != want {
			t.Fatalf("call #%d SavePath = %q, want %q", i+1, got[i].SavePath, want)
		}
	}
}
