package api_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

const issue498DictGuardFormat = `{% set ws_map = {'DSNP': 'Disney+', 'NF': 'Netflix', 'AMZN': 'Amazon', 'HMAX': 'Max', 'ATVP': 'Apple TV+'} %}{% set ws = ws_map.get(webSource, webSource) %}{{title}}{% if year %} ({{year}}){% endif %}/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if ws %}.{{ws}}{% endif %}{% if releaseGroup %}{% if ws %}@{% else %}.{% endif %}{{releaseGroup}}{% endif %}{{fileExt}}`

type issue498TransferNameResp struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		Name   string `json:"name"`
		Parsed struct {
			WebSource string `json:"web_source"`
		} `json:"parsed"`
	} `json:"data"`
}

func doIssue498TransferNamePreview(t *testing.T, baseURL, token, fullPath, customFmt string) issue498TransferNameResp {
	t.Helper()
	q := url.Values{}
	q.Set("path", fullPath)
	if customFmt != "" {
		q.Set("format", customFmt)
	}
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/transfer/name?"+q.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/transfer/name status=%d", resp.StatusCode)
	}
	var out issue498TransferNameResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Success {
		t.Fatalf("GET /api/v1/transfer/name success=false message=%q", out.Message)
	}
	return out
}

func TestIssue498TransferNamePreviewDictMapAndGuardTemplate(t *testing.T) {
	ts, adminToken, animeDir := setupIssue98TransferNameServer(t, metainfo.ParseOptions{})

	cases := []struct {
		name       string
		filename   string
		wantWeb    string
		wantSuffix string
	}{
		{
			name:       "DSNP_mapped_to_Disney_plus",
			filename:   "[Test] Some Anime - 01 [2021.1080p.DSNP.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "DSNP",
			wantSuffix: "1080p.Disney+@ADWeb.mkv",
		},
		{
			name:       "NF_mapped_to_Netflix",
			filename:   "[Test] Some Anime - 01 [2021.1080p.NF.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "NF",
			wantSuffix: "1080p.Netflix@ADWeb.mkv",
		},
		{
			name:       "AMZN_mapped_to_Amazon",
			filename:   "[Test] Some Anime - 01 [2021.1080p.AMZN.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "AMZN",
			wantSuffix: "1080p.Amazon@ADWeb.mkv",
		},
		{
			name:       "HMAX_mapped_to_Max",
			filename:   "[Test] Some Anime - 01 [2021.1080p.HMAX.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "HMAX",
			wantSuffix: "1080p.Max@ADWeb.mkv",
		},
		{
			name:       "ATVP_mapped_to_Apple_TV_plus",
			filename:   "[Test] Some Anime - 01 [2021.1080p.ATVP.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "ATVP",
			wantSuffix: "1080p.Apple TV+@ADWeb.mkv",
		},
		{
			name:       "no_web_source_has_no_dangling_dot_at",
			filename:   "[Test] Some Anime - 01 [2021.1080p.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:    "",
			wantSuffix: "1080p.ADWeb.mkv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := doIssue498TransferNamePreview(t, ts.URL, adminToken, filepath.Join(animeDir, tc.filename), issue498DictGuardFormat)
			if out.Data.Parsed.WebSource != tc.wantWeb {
				t.Fatalf("parsed.web_source=%q want=%q", out.Data.Parsed.WebSource, tc.wantWeb)
			}
			if !strings.HasSuffix(out.Data.Name, tc.wantSuffix) {
				t.Fatalf("name=%q want suffix %q", out.Data.Name, tc.wantSuffix)
			}
			if strings.Contains(out.Data.Name, ".@") {
				t.Fatalf("name=%q must not contain dangling '.@'", out.Data.Name)
			}
		})
	}
}

func TestIssue498TransferNamePreviewDSNPBlockedNoDanglingDotAt(t *testing.T) {
	ts, adminToken, animeDir := setupIssue98TransferNameServer(t, metainfo.ParseOptions{
		CustomIdentifiers: []string{`(?<=[\W_])DSNP(?=[\W_]) =>`},
	})

	fullPath := filepath.Join(animeDir, "[Test] Some Anime - 01 [2021.1080p.DSNP.WEB-DL.H.264.AAC-ADWeb].mkv")
	out := doIssue498TransferNamePreview(t, ts.URL, adminToken, fullPath, issue498DictGuardFormat)
	if out.Data.Parsed.WebSource != "" {
		t.Fatalf("DSNP => blocked: parsed.web_source=%q want empty", out.Data.Parsed.WebSource)
	}
	if !strings.HasSuffix(out.Data.Name, "1080p.ADWeb.mkv") {
		t.Fatalf("DSNP => blocked: name=%q want suffix 1080p.ADWeb.mkv", out.Data.Name)
	}
	if strings.Contains(out.Data.Name, ".@") {
		t.Fatalf("DSNP => blocked: name=%q must not contain dangling '.@'", out.Data.Name)
	}
}

func TestIssue498TransferNamePreviewATVPRewriteToAppleTVPlus(t *testing.T) {
	ts, adminToken, animeDir := setupIssue98TransferNameServer(t, metainfo.ParseOptions{
		CustomIdentifiers: []string{"ATVP => Apple TV+"},
	})

	fullPath := filepath.Join(animeDir, "[Test] Some Anime - 01 [2021.1080p.ATVP.WEB-DL.H.264.AAC-ADWeb].mkv")
	out := doIssue498TransferNamePreview(t, ts.URL, adminToken, fullPath, issue498DictGuardFormat)
	if out.Data.Parsed.WebSource != "Apple TV+" {
		t.Fatalf("ATVP => Apple TV+: parsed.web_source=%q want Apple TV+", out.Data.Parsed.WebSource)
	}
	if !strings.HasSuffix(out.Data.Name, "1080p.Apple TV+@ADWeb.mkv") {
		t.Fatalf("ATVP => Apple TV+: name=%q want suffix 1080p.Apple TV+@ADWeb.mkv", out.Data.Name)
	}
}
