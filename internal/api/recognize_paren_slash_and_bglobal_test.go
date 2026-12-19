package api_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestMediaRecognizeParenSlashEpisodeAndBGlobalGroup(t *testing.T) {
	ts, adminToken, _ := setupIssue120TransferNameServer(t, metainfo.ParseOptions{})

	type metaResp struct {
		Title              string   `json:"title"`
		Year               string   `json:"year"`
		Type               string   `json:"type"`
		BeginSeason        *int     `json:"begin_season"`
		BeginEpisode       *int     `json:"begin_episode"`
		ResourcePix        string   `json:"resource_pix"`
		WebSource          string   `json:"web_source"`
		ResourceTeam       string   `json:"resource_team"`
		ReleaseGroupSource string   `json:"release_group_source"`
		DirChain           []string `json:"dir_chain"`
	}
	type apiResp struct {
		Success  bool     `json:"success"`
		MetaInfo metaResp `json:"meta_info"`
	}

	callRecognize := func(t *testing.T, query string) metaResp {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/media/recognize?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/media/recognize?%s status=%d", query, resp.StatusCode)
		}
		var out apiResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if !out.Success {
			t.Fatalf("GET /api/v1/media/recognize?%s success=false", query)
		}
		return out.MetaInfo
	}

	t.Run("tail_hyphen_bglobal_group", func(t *testing.T) {
		m := callRecognize(t, "title="+url.QueryEscape("Show.S01E01.1080p.WEB-DL-B-Global.mkv"))
		if m.Title != "Show" || m.BeginSeason == nil || *m.BeginSeason != 1 || m.BeginEpisode == nil || *m.BeginEpisode != 1 {
			t.Fatalf("unexpected meta=%+v", m)
		}
		if m.ResourceTeam != "B-Global" || m.ReleaseGroupSource != "B-Global" || m.WebSource != "" {
			t.Fatalf("team/source/web=(%q,%q,%q), want (B-Global,B-Global,'')", m.ResourceTeam, m.ReleaseGroupSource, m.WebSource)
		}
	})

	t.Run("tail_dot_bglobal_websource", func(t *testing.T) {
		m := callRecognize(t, "title="+url.QueryEscape("Show.S01E01.1080p.WEB-DL.B-Global.mkv"))
		if m.WebSource != "B-Global" || m.ResourceTeam != "" || m.ReleaseGroupSource != "" {
			t.Fatalf("team/source/web=(%q,%q,%q), want ('','','B-Global')", m.ResourceTeam, m.ReleaseGroupSource, m.WebSource)
		}
	})

	t.Run("paren_and_bracket_fraction_episodes", func(t *testing.T) {
		cases := []struct {
			title     string
			wantTitle string
			wantEp    int
		}{
			{title: "某番剧 (12/60) 1080p.mkv", wantTitle: "某番剧", wantEp: 12},
			{title: "Sample Show (12/60) 1080p.mkv", wantTitle: "Sample Show", wantEp: 12},
			{title: "某番剧 - 12 (12/60) 1080p.mkv", wantTitle: "某番剧", wantEp: 12},
			{title: "某番剧 [12/60] 1080p.mkv", wantTitle: "某番剧", wantEp: 12},
			{title: "Sample Show [12/60] 1080p.mkv", wantTitle: "Sample Show", wantEp: 12},
		}
		for _, tc := range cases {
			m := callRecognize(t, "title="+url.QueryEscape(tc.title))
			if m.Title != tc.wantTitle {
				t.Fatalf("title=%q -> got Title=%q want=%q (dir=%v)", tc.title, m.Title, tc.wantTitle, m.DirChain)
			}
			if m.BeginEpisode == nil || *m.BeginEpisode != tc.wantEp {
				t.Fatalf("title=%q -> got BeginEpisode=%v want=%d", tc.title, m.BeginEpisode, tc.wantEp)
			}
			if len(m.DirChain) != 0 {
				t.Fatalf("title=%q -> unexpected DirChain=%v", tc.title, m.DirChain)
			}
		}
	})

	t.Run("real_file_path_with_paren_year_intact", func(t *testing.T) {
		m := callRecognize(t, "path="+url.QueryEscape("/Anime/Show (2024)/S01E01.mkv"))
		if m.Title != "Show" || m.Year != "2024" {
			t.Fatalf("Title=%q Year=%q want Show/2024", m.Title, m.Year)
		}
		if m.BeginSeason == nil || *m.BeginSeason != 1 || m.BeginEpisode == nil || *m.BeginEpisode != 1 {
			t.Fatalf("S/E=(%v,%v) want (1,1)", m.BeginSeason, m.BeginEpisode)
		}
		if len(m.DirChain) != 2 || m.DirChain[0] != "Anime" || m.DirChain[1] != "Show (2024)" {
			t.Fatalf("DirChain=%v want [Anime Show (2024)]", m.DirChain)
		}
	})
}
