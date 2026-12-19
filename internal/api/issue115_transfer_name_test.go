package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func setupIssue115TransferNameServer(t *testing.T, opts metainfo.ParseOptions) (*httptest.Server, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	cfgDir := filepath.Join(tmpDir, "config")
	dlRoot := filepath.Join(tmpDir, "downloads")
	animeDir := filepath.Join(dlRoot, "anime")
	mediaRoot := filepath.Join(tmpDir, "media")
	for _, dir := range []string{cfgDir, animeDir, mediaRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3825,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue115_secret_key_001",
		ResourceSecretKey:                "issue115_res_secret_001",
		APIToken:                         "issue115_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(16)
	t.Cleanup(bus.Close)
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	_ = database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "默认",
		"download_path":           dlRoot,
		"library_path":            mediaRoot,
		"library_storage":         "local",
		"library_type_folder":     false,
		"library_category_folder": false,
	}})

	recognizer := metainfo.NewEngine(opts)
	mediaChain := chain.NewMediaChain(recognizer, nil)
	srv := api.NewServer(api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      lru,
		Bus:        bus,
		Auth:       authSvc,
		Recognizer: recognizer,
		MediaChain: mediaChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	adminToken := loginTestToken(t, ts.URL, "admin", "Admin@2026!")
	return ts, adminToken, animeDir
}

func TestIssue115TransferNamePreviewReleaseGroupChains(t *testing.T) {
	ts, adminToken, animeDir := setupIssue115TransferNameServer(t, metainfo.ParseOptions{
		CustomReleaseGroups: []string{"AlphaTeam", "BetaSub", "GammaEnc"},
	})

	tpl := "{{title}}/Season {{season|zfill:2}}/{{title}} - {{season_episode}} - {{videoFormat}}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"

	cases := []struct {
		name        string
		filename    string
		wantTeam    string
		wantSource  string
		wantVariant string
	}{
		// 不带前导 CR. 平台标记的干净对照用例
		{
			name:       "clean_three_segment_at_tail_known",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-EncA@SubB@GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "EncA@SubB@GammaEnc",
		},
		{
			name:       "clean_three_segment_at_all_known",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam@BetaSub@GammaEnc.mkv",
			wantTeam:   "AlphaTeam@BetaSub@GammaEnc",
			wantSource: "AlphaTeam@BetaSub@GammaEnc",
		},
		{
			name:       "clean_three_segment_at_outer_known_mid_unknown",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam@MidSub@GammaEnc.mkv",
			wantTeam:   "AlphaTeam@MidSub@GammaEnc",
			wantSource: "AlphaTeam@MidSub@GammaEnc",
		},
		{
			name:       "clean_hyphen_platform_prefix_at_group",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-B-Global@GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "B-Global@GammaEnc",
		},
		{
			name:       "clean_two_segment_baha_control",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-Baha@GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "Baha@GammaEnc",
		},
		// 双已知组 '-' 复合正例
		{
			name:       "hyphen_two_known_groups",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-BetaSub.mkv",
			wantTeam:   "AlphaTeam-BetaSub",
			wantSource: "AlphaTeam-BetaSub",
		},
		// '-' 连接未知普通后缀词防误拼负例
		{
			name:       "guard_hyphen_unknown_subgroup_not_merged",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-SubUnit.mkv",
			wantTeam:   "SubUnit",
			wantSource: "SubUnit",
		},
		{
			name:       "guard_hyphen_chinese_suffix_not_merged",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Chinese.srt",
			wantTeam:   "Chinese",
			wantSource: "Chinese",
		},
		{
			name:       "guard_hyphen_final_suffix_not_merged",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Final.mkv",
			wantTeam:   "Final",
			wantSource: "Final",
		},
		{
			name:        "guard_hyphen_bonus_suffix_not_merged",
			filename:    "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Bonus.mkv",
			wantTeam:    "Bonus",
			wantSource:  "Bonus",
			wantVariant: "Bonus",
		},
		// 变体遮罩与技术词防误吞
		{
			name:       "at_chain_variant_word_masked",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL.AAC-SubA@Pure@GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "SubA@Pure@GammaEnc",
		},
		{
			name:       "guard_webdl_not_swallowed",
			filename:   "Sample.Anime.S01E11.1080p.WEB-DL-GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_dtshd_not_swallowed",
			filename:   "Sample.Anime.S01E11.1080p.BluRay.DTS-HD-GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_s01e11_not_swallowed",
			filename:   "Sample.Anime.S01E11-GammaEnc.mkv",
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullPath := filepath.Join(animeDir, tc.filename)
			q := url.Values{}
			q.Set("path", fullPath)
			q.Set("format", tpl)
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?"+q.Encode(), nil)
			req.Header.Set("Authorization", "Bearer "+adminToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d", resp.StatusCode)
			}
			var out struct {
				Success bool `json:"success"`
				Data    struct {
					Name   string `json:"name"`
					Parsed struct {
						ResourceTeam       string `json:"resource_team"`
						ReleaseGroupSource string `json:"release_group_source"`
						ContentVariant     string `json:"content_variant"`
					} `json:"parsed"`
				} `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			if !out.Success {
				t.Fatalf("transfer/name returned success=false")
			}
			if out.Data.Parsed.ResourceTeam != tc.wantTeam {
				t.Fatalf("parsed.resource_team=%q want=%q", out.Data.Parsed.ResourceTeam, tc.wantTeam)
			}
			if out.Data.Parsed.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("parsed.release_group_source=%q want=%q", out.Data.Parsed.ReleaseGroupSource, tc.wantSource)
			}
			if out.Data.Parsed.ContentVariant != tc.wantVariant {
				t.Fatalf("parsed.content_variant=%q want=%q", out.Data.Parsed.ContentVariant, tc.wantVariant)
			}
			wantSuffix := "-" + tc.wantSource + filepath.Ext(tc.filename)
			if !strings.HasSuffix(out.Data.Name, wantSuffix) {
				t.Fatalf("rendered name=%q want suffix=%q", out.Data.Name, wantSuffix)
			}
		})
	}
}
