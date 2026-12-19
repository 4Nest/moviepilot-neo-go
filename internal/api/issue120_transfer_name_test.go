package api_test

import (
	"context"
	"encoding/json"
	"fmt"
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

func setupIssue120TransferNameServer(t *testing.T, opts metainfo.ParseOptions) (*httptest.Server, string, string) {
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
		Port:                             3826,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue120_secret_key_001",
		ResourceSecretKey:                "issue120_res_secret_001",
		APIToken:                         "issue120_api_token",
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

func TestIssue120TransferNamePreviewWebSourceAndReleaseGroup(t *testing.T) {
	tpl := "{{title}}/Season {{season|zfill:2}}/{{title}} - {{season_episode}}{% if videoFormat %} {{videoFormat}}{% endif %}{% if webSource %}.{{webSource}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"
	techWords := []string{"WEB-DL", "1080p", "AVC", "8bit", "AAC", "MKV"}

	configs := []struct {
		name string
		opts metainfo.ParseOptions
	}{
		{name: "default", opts: metainfo.ParseOptions{}},
		{name: "custom_bintl_group", opts: metainfo.ParseOptions{CustomReleaseGroups: []string{"B-Intl"}}},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			ts, adminToken, animeDir := setupIssue120TransferNameServer(t, cfg.opts)

			type caseItem struct {
				name       string
				filename   string
				wantWeb    string
				wantTeam   string
				wantSource string
				wantSuffix string
			}

			var cases []caseItem
			for n := 0; n <= len(techWords); n++ {
				inner := "B-Intl"
				if n > 0 {
					inner += " " + strings.Join(techWords[:n], " ")
				}
				cases = append(cases, caseItem{
					name:       fmt.Sprintf("AlphaTeam_N%d", n),
					filename:   fmt.Sprintf("[AlphaTeam] Sample Anime - 04 [%s].mkv", inner),
					wantWeb:    "B-Intl",
					wantTeam:   "AlphaTeam",
					wantSource: "AlphaTeam",
					wantSuffix: ".B-Intl-AlphaTeam.mkv",
				})
			}

			cases = append(cases,
				caseItem{
					name:       "full_anime_with_chs_cht_bracket",
					filename:   "[AlphaTeam] Sample Anime - 04 [B-Intl WEB-DL 1080P AVC 8Bit AAC MKV][简繁内封].mkv",
					wantWeb:    "B-Intl",
					wantTeam:   "AlphaTeam",
					wantSource: "AlphaTeam",
					wantSuffix: " 1080p.B-Intl-AlphaTeam.mkv",
				},
				caseItem{
					name:       "hyphen_prefix_group_beta_studio",
					filename:   "[Beta-Studio] Sample Show S01E01 [B-Intl WEB-DL 1080p AVC 8bit AAC MKV].mkv",
					wantWeb:    "B-Intl",
					wantTeam:   "Beta-Studio",
					wantSource: "Beta-Studio",
					wantSuffix: " 1080p.B-Intl-Beta-Studio.mkv",
				},
				caseItem{
					name:       "bintl_middle_of_tech_bracket",
					filename:   "[AlphaTeam] Sample Anime - 04 [1080p B-Intl WEB-DL].mkv",
					wantWeb:    "B-Intl",
					wantTeam:   "AlphaTeam",
					wantSource: "AlphaTeam",
					wantSuffix: " 1080p.B-Intl-AlphaTeam.mkv",
				},
			)

			if len(cfg.opts.CustomReleaseGroups) == 0 {
				cases = append(cases,
					caseItem{
						name:       "no_prefix_group_bintl",
						filename:   "Sample Show S01E01 [B-Intl WEB-DL 1080p AVC 8bit AAC MKV].mkv",
						wantWeb:    "B-Intl",
						wantTeam:   "",
						wantSource: "",
						wantSuffix: " 1080p.B-Intl.mkv",
					},
					caseItem{
						name:       "explicit_tail_bintl_at_gammaenc",
						filename:   "Sample.Anime.S01E01.1080p.WEB-DL.AAC-B-Intl@GammaEnc.mkv",
						wantWeb:    "",
						wantTeam:   "GammaEnc",
						wantSource: "B-Intl@GammaEnc",
						wantSuffix: " 1080p-B-Intl@GammaEnc.mkv",
					},
				)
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
								WebSource          string `json:"web_source"`
								ResourceTeam       string `json:"resource_team"`
								ReleaseGroupSource string `json:"release_group_source"`
							} `json:"parsed"`
						} `json:"data"`
					}
					if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
						t.Fatal(err)
					}
					if !out.Success {
						t.Fatalf("transfer/name returned success=false")
					}
					if out.Data.Parsed.WebSource != tc.wantWeb {
						t.Fatalf("parsed.web_source=%q want=%q", out.Data.Parsed.WebSource, tc.wantWeb)
					}
					if out.Data.Parsed.ResourceTeam != tc.wantTeam {
						t.Fatalf("parsed.resource_team=%q want=%q", out.Data.Parsed.ResourceTeam, tc.wantTeam)
					}
					if out.Data.Parsed.ReleaseGroupSource != tc.wantSource {
						t.Fatalf("parsed.release_group_source=%q want=%q", out.Data.Parsed.ReleaseGroupSource, tc.wantSource)
					}
					if !strings.HasSuffix(out.Data.Name, tc.wantSuffix) {
						t.Fatalf("rendered name=%q want suffix=%q", out.Data.Name, tc.wantSuffix)
					}
				})
			}
		})
	}
}
