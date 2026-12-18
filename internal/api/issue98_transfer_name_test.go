package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestIssue98TransferNamePreviewCRWebSource(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3819,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue98_secret_key_001",
		ResourceSecretKey:                "issue98_res_secret_001",
		APIToken:                         "issue98_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	bus := eventbus.New(16)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	mediaRoot := filepath.Join(tmpDir, "media")
	_ = database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "默认",
		"library_path":            mediaRoot,
		"library_storage":         "local",
		"library_type_folder":     false,
		"library_category_folder": false,
	}})

	srv := api.NewServer(api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      lru,
		Bus:        bus,
		Auth:       authSvc,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminToken := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	cases := []struct {
		name     string
		filename string
		wantWeb  string
	}{
		{"CR", "Foo.Bar.S01E11.2026.1080p.CR.WEB-DL.H264.AAC-TestWeb.mkv", "CR"},
		{"cr", "Foo.Bar.S01E11.2026.1080p.cr.WEB-DL.H264.AAC-TestWeb.mkv", "CR"},
		{"Cr", "Foo.Bar.S01E11.2026.1080p.Cr.WEB-DL.H264.AAC-TestWeb.mkv", "CR"},
		{"[CR]", "Foo.Bar.S01E11.2026.[CR].1080p.WEB-DL.H264.AAC-TestWeb.mkv", "CR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?filename="+url.QueryEscape(tc.filename), nil)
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
					Parsed struct {
						WebSource string `json:"web_source"`
					} `json:"parsed"`
				} `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			if !out.Success || out.Data.Parsed.WebSource != tc.wantWeb {
				t.Fatalf("GET /api/v1/transfer/name parsed.web_source=%q want=%q", out.Data.Parsed.WebSource, tc.wantWeb)
			}
		})
	}
}
