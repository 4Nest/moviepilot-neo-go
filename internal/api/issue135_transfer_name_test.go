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

func setupIssue135TransferNameServer(t *testing.T) (*httptest.Server, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	cfgDir := filepath.Join(tmpDir, "config")
	dlRoot := filepath.Join(tmpDir, "downloads")
	movieDir := filepath.Join(dlRoot, "Movie")
	mediaRoot := filepath.Join(tmpDir, "media")
	for _, dir := range []string{cfgDir, movieDir, mediaRoot} {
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
		SecretKey:                        "issue135_secret_key_001",
		ResourceSecretKey:                "issue135_res_secret_001",
		APIToken:                         "issue135_api_token",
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

	recognizer := metainfo.NewEngine(metainfo.ParseOptions{})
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
	return ts, adminToken, movieDir
}

func TestIssue135TransferNamePreviewVideoBitConsistency(t *testing.T) {
	ts, adminToken, movieDir := setupIssue135TransferNameServer(t)

	tplCodecOnly := "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if audioCodec %}.{{audioCodec}}{% endif %}{% if releaseGroup %}.{{releaseGroup}}{% endif %}{{fileExt}}"
	tplCodecAndBit := "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if videoBit %}.{{videoBit}}{% endif %}{% if audioCodec %}.{{audioCodec}}{% endif %}{% if releaseGroup %}.{{releaseGroup}}{% endif %}{{fileExt}}"

	cases := []struct {
		name       string
		filename   string
		wantEncode string
		wantBit    string
		wantSuffix string
	}{
		{
			name:       "x264_10bit",
			filename:   "Sample.Movie.2025.1080p.JPN.BluRay.x264.10bit.DTS-TestGroup.mkv",
			wantEncode: "x264 10bit",
			wantBit:    "10bit",
			wantSuffix: "1080p.x264.10bit.DTS.TestGroup.mkv",
		},
		{
			name:       "HEVC_10bit",
			filename:   "Sample.Movie.2025.2160p.BluRay.HEVC.10bit.DTS-TestGroup.mkv",
			wantEncode: "HEVC 10bit",
			wantBit:    "10bit",
			wantSuffix: "2160p.HEVC.10bit.DTS.TestGroup.mkv",
		},
		{
			name:       "x265_10bit",
			filename:   "Sample.Movie.2025.1080p.JPN.BluRay.x265.10bit.DTS-TestGroup.mkv",
			wantEncode: "x265 10bit",
			wantBit:    "10bit",
			wantSuffix: "1080p.x265.10bit.DTS.TestGroup.mkv",
		},
	}

	templates := []struct {
		name string
		tpl  string
	}{
		{name: "codec_only", tpl: tplCodecOnly},
		{name: "codec_and_bit_dedupe", tpl: tplCodecAndBit},
	}

	for _, tmpl := range templates {
		for _, tc := range cases {
			t.Run(tmpl.name+"_"+tc.name, func(t *testing.T) {
				fullPath := filepath.Join(movieDir, tc.filename)
				q := url.Values{}
				q.Set("path", fullPath)
				q.Set("format", tmpl.tpl)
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
							VideoEncode string `json:"video_encode"`
							VideoBit    string `json:"video_bit"`
						} `json:"parsed"`
					} `json:"data"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
					t.Fatal(err)
				}
				if !out.Success {
					t.Fatalf("transfer/name returned success=false")
				}
				if out.Data.Parsed.VideoEncode != tc.wantEncode {
					t.Fatalf("parsed.video_encode=%q want=%q", out.Data.Parsed.VideoEncode, tc.wantEncode)
				}
				if out.Data.Parsed.VideoBit != tc.wantBit {
					t.Fatalf("parsed.video_bit=%q want=%q", out.Data.Parsed.VideoBit, tc.wantBit)
				}
				if !strings.HasSuffix(out.Data.Name, tc.wantSuffix) {
					t.Fatalf("rendered name=%q want suffix=%q", out.Data.Name, tc.wantSuffix)
				}
				if strings.Contains(out.Data.Name, "10bit.10bit") {
					t.Fatalf("rendered name duplicated 10bit: %q", out.Data.Name)
				}
			})
		}
	}
}
