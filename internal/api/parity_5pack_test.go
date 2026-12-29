package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestParity5Pack_RuleDiagnose_MovieDigitalCalendar_ScrapeAutoRefresh(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	theatricalPast := time.Now().AddDate(0, -2, 0).Format("2006-01-02")

	// Mock TMDB 服务器：电影 777001 的院线上映日在 2 个月前，但数字发行日（type=4）在明天
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/777001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             777001,
				"title":          "数字发行测试电影",
				"original_title": "Digital Release Test",
				"release_date":   theatricalPast,
				"external_ids":   map[string]any{"imdb_id": "tt777001"},
				"release_dates": map[string]any{
					"results": []map[string]any{
						{
							"iso_3166_1": "US",
							"release_dates": []map[string]any{
								{"certification": "PG-13", "release_date": theatricalPast + "T00:00:00.000Z", "type": 3},
								{"certification": "PG-13", "release_date": tomorrow + "T00:00:00.000Z", "type": 4},
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	// Mock Emby 服务器：捕获手动刮削后自动触发的局部路径刷新请求
	var (
		refreshMu    sync.Mutex
		refreshPaths []string
	)
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/Library/Media/Updated" || r.URL.Path == "/Library/Media/Updated" {
			var body struct {
				Updates []struct {
					Path       string `json:"Path"`
					UpdateType string `json:"UpdateType"`
				} `json:"Updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			refreshMu.Lock()
			for _, u := range body.Updates {
				refreshPaths = append(refreshPaths, u.Path)
			}
			refreshMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer embySrv.Close()

	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "parity_5pack_secret_key_001",
		ResourceSecretKey:                "parity_5pack_res_secret_001",
		APIToken:                         "parity_5pack_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new log manager failed: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure default admin failed: %v", err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	defer metaAgg.Close()
	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator:            metaAgg,
		TMDB:                  tmdbCli,
		HTTPClient:            tmdbSrv.Client(),
		AllowPrivateImageURLs: true,
	})

	msMgr := mediaserver.NewManager(20*time.Millisecond, nil)
	defer msMgr.Close(context.Background())
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:   "test-emby",
		Type:   mediaserver.ServerTypeEmby,
		Host:   embySrv.URL,
		APIKey: "emby-key",
	}); err != nil {
		t.Fatalf("register emby failed: %v", err)
	}

	recEngine := metainfo.NewEngine(metainfo.ParseOptions{})
	metaGW := chain.NewMetadataAggregatorAdapter(metaAgg, tmdbCli)
	mediaChain := chain.NewMediaChain(recEngine, metaGW)
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
	})

	srv := NewServer(Dependencies{
		DB:             database,
		Config:         cfgMgr,
		Auth:           authSvc,
		Logs:           logMgr,
		Recognizer:     recEngine,
		Metadata:       metaAgg,
		LocalScraper:   localScraper,
		MediaServer:    msMgr,
		MediaChain:     mediaChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 登录获取管理员 JWT
	form := url.Values{"username": {"admin"}, "password": {"Admin@2026!"}}
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}
	defer loginResp.Body.Close()
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("decode login token failed: %v", err)
	}
	adminTok := tokResp.AccessToken

	doParityAuthedJSON := func(method, reqURL string, payload any) (*http.Response, []byte) {
		var bodyReader io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			bodyReader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, reqURL, bodyReader)
		if err != nil {
			t.Fatalf("new request failed: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+adminTok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("http do failed: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	// 1. 验证 POST /api/v1/system/rules/diagnose 能对草稿检出前置中字冲突与冗余正则
	diagResp, diagBody := doParityAuthedJSON(http.MethodPost, ts.URL+"/api/v1/system/rules/diagnose", map[string]any{
		"profiles": []domain.StructuredFilterProfile{
			{
				Name:        "全局前置",
				Enabled:     true,
				IsPreFilter: true,
				L1: domain.L1HardGates{
					RequireChineseSub: true,
					BlockedSources:    []string{"CAM"},
					ExcludePatterns:   []string{"CAM|TS"},
				},
			},
			{
				Name:      "华语电影",
				Enabled:   true,
				MediaType: "电影",
				Category:  "华语电影",
				L2Tiers:   []domain.L2QualityTier{{Name: "4K", Resolutions: []string{"2160p"}}},
			},
		},
	})
	if diagResp.StatusCode != http.StatusOK {
		t.Fatalf("diagnose status=%d body=%s", diagResp.StatusCode, string(diagBody))
	}
	var diagOut struct {
		Success bool `json:"success"`
		Data    struct {
			Summary struct {
				Warnings int `json:"warnings"`
			} `json:"summary"`
		} `json:"data"`
	}
	if err := json.Unmarshal(diagBody, &diagOut); err != nil || !diagOut.Success {
		t.Fatalf("unmarshal diagnose failed: err=%v body=%s", err, string(diagBody))
	}
	if diagOut.Data.Summary.Warnings < 2 {
		t.Fatalf("expected >=2 warnings from diagnose, got %s", string(diagBody))
	}

	// 2. 验证 GET /api/v1/subscribe/calendar 返回电影数字发行日排期（date_type=digital, date=tomorrow）
	if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "数字发行测试电影",
		Type:     domain.MediaTypeMovie,
		TMDBID:   777001,
		State:    chain.SubscribeStateRunning,
		Username: "admin",
	}); err != nil {
		t.Fatalf("create movie subscribe failed: %v", err)
	}
	calResp, calBody := doParityAuthedJSON(http.MethodGet, ts.URL+"/api/v1/subscribe/calendar?refresh=1", nil)
	if calResp.StatusCode != http.StatusOK {
		t.Fatalf("calendar status=%d body=%s", calResp.StatusCode, string(calBody))
	}
	var calItems []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Episodes []struct {
			Date     string `json:"date"`
			Name     string `json:"name"`
			DateType string `json:"date_type"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(calBody, &calItems); err != nil {
		t.Fatalf("unmarshal calendar failed: %v body=%s", err, string(calBody))
	}
	foundDigital := false
	for _, it := range calItems {
		if it.Name == "数字发行测试电影" && it.Type == "电影" {
			for _, ep := range it.Episodes {
				if ep.Date == tomorrow && ep.DateType == "digital" {
					foundDigital = true
				}
			}
		}
	}
	if !foundDigital {
		t.Fatalf("expected movie digital release date %s in calendar, got %s", tomorrow, string(calBody))
	}

	// 3. 验证手动刮削写入 NFO 后自动调度媒体服务器局部刷新
	movieDir := filepath.Join(tmpDir, "Digital.Release.Test.2026")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	movieFile := filepath.Join(movieDir, "Digital.Release.Test.2026.2160p.mkv")
	if err := os.WriteFile(movieFile, []byte("fake-video"), 0o644); err != nil {
		t.Fatalf("write movie file failed: %v", err)
	}
	scrapeBody, _ := json.Marshal(map[string]any{"path": movieFile})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/media/scrape/local?tmdbid=777001&type_name=movie", bytes.NewReader(scrapeBody))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("manual scrape request failed: %v", err)
	}
	defer resp.Body.Close()
	var scrapeOut struct {
		Success bool `json:"success"`
		Data    struct {
			MediaServerRefreshed bool     `json:"media_server_refreshed"`
			RefreshedPaths       []string `json:"refreshed_paths"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&scrapeOut); err != nil || !scrapeOut.Success {
		t.Fatalf("scrape failed: err=%v out=%+v", err, scrapeOut)
	}
	if !scrapeOut.Data.MediaServerRefreshed || len(scrapeOut.Data.RefreshedPaths) == 0 {
		t.Fatalf("expected media_server_refreshed=true after manual scrape, got %+v", scrapeOut.Data)
	}
	if err := msMgr.FlushRefreshes(ctx); err != nil {
		t.Fatalf("FlushRefreshes failed: %v", err)
	}
	refreshMu.Lock()
	gotRefresh := append([]string(nil), refreshPaths...)
	refreshMu.Unlock()
	if len(gotRefresh) == 0 || gotRefresh[0] != movieFile {
		t.Fatalf("expected Emby /Library/Media/Updated with %q, got %+v", movieFile, gotRefresh)
	}
}
