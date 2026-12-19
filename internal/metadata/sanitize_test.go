package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSanitizePlainTextOverview(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "anilist_italic_real_case",
			in:   "<i>Cyberpunk: Edgerunners 2</i> pulls you back into Night City, where lives become entangled to the extreme.",
			want: "Cyberpunk: Edgerunners 2 pulls you back into Night City, where lives become entangled to the extreme.",
		},
		{
			name: "bold_em_anchor_and_punctuation",
			in:   `In <b>Night City</b>, <em>mercenaries</em> chase <a href="https://anilist.co/anime/1?a=1&b=2" target="_blank">fame</a>.`,
			want: "In Night City, mercenaries chase fame.",
		},
		{
			name: "br_and_paragraph_blocks",
			in:   "<p>First paragraph.</p><p>Second<br>line<br/>and<br />third<br><br>end.</p>",
			want: "First paragraph. Second line and third end.",
		},
		{
			name: "html_entities",
			in:   `&quot;Cyberpunk&quot; &#039;Edgerunners&#39; &amp; Night&nbsp;City: 1 &lt; 2 &amp;&amp; 3 &gt; 1`,
			want: `"Cyberpunk" 'Edgerunners' & Night City: 1 < 2 && 3 > 1`,
		},
		{
			name: "nested_and_uppercase_tags",
			in:   "<DIV class=\"intro\"><B><I>UPPERCASE</I></B><BR /><SPAN>Text</SPAN></DIV>",
			want: "UPPERCASE Text",
		},
		{
			name: "double_encoded_html_tags",
			in:   "&lt;i&gt;Cyberpunk: Edgerunners 2&lt;/i&gt;&lt;br&gt;&lt;b&gt;Season 2&lt;/b&gt;",
			want: "Cyberpunk: Edgerunners 2 Season 2",
		},
		{
			name: "script_style_comment_stripped",
			in:   "Intro<!-- secret --><script type=\"text/javascript\">alert(1)</script><style>body{color:red}</style>Outro",
			want: "Intro Outro",
		},
		{
			name: "plain_text_angle_brackets_preserved",
			in:   "评分 1 < 2 且 a<b && c>d，保留 <普通非标签文本> 与 《剧场版》 原文。",
			want: "评分 1 < 2 且 a<b && c>d，保留 <普通非标签文本> 与 《剧场版》 原文。",
		},
		{
			name: "escaped_non_tag_angle_brackets_preserved",
			in:   "比较 1 &lt; 2 与 &lt;普通非标签文本&gt; 均不丢失",
			want: "比较 1 < 2 与 <普通非标签文本> 均不丢失",
		},
		{
			name: "multiline_whitespace_collapsed",
			in:   "  第一段\r\n\r\n\t第二段　　结尾  ",
			want: "第一段 第二段 结尾",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizePlainTextOverview(tc.in)
			if got != tc.want {
				t.Fatalf("SanitizePlainTextOverview(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestAniListClientSanitizesHTMLOverview(t *testing.T) {
	rawDesc := `<i>Cyberpunk: Edgerunners 2</i> pulls you back into &quot;Night City&quot;.<br><br>Life &amp; fate &#039;2077&#039; (1 &lt; 2).`
	wantDesc := `Cyberpunk: Edgerunners 2 pulls you back into "Night City". Life & fate '2077' (1 < 2).`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "Media(id:") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"Media": map[string]any{
						"id":          195515,
						"format":      "TV",
						"season":      "FALL",
						"seasonYear":  2026,
						"description": rawDesc,
						"genres":      []string{"Action", "Drama", "Sci-Fi"},
						"title": map[string]any{
							"english": "Cyberpunk: Edgerunners 2",
							"romaji":  "Cyberpunk: Edgerunners 2",
							"native":  "サイバーパンク: エッジランナーズ 2",
						},
						"startDate": map[string]any{"year": 2026, "month": 10, "day": 1},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Page": map[string]any{
					"media": []map[string]any{
						{
							"id":          195515,
							"format":      "TV",
							"season":      "FALL",
							"seasonYear":  2026,
							"description": rawDesc,
							"genres":      []string{"Action", "Drama", "Sci-Fi"},
							"title": map[string]any{
								"english": "Cyberpunk: Edgerunners 2",
								"romaji":  "Cyberpunk: Edgerunners 2",
								"native":  "サイバーパンク: エッジランナーズ 2",
							},
							"startDate": map[string]any{"year": 2026, "month": 10, "day": 1},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	cli := NewAniListClient(AniListConfig{
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})

	ctx := context.Background()
	chart, err := cli.GetSeasonChart(ctx, "FALL", 2026, "POPULARITY_DESC", 1, 10)
	if err != nil {
		t.Fatalf("GetSeasonChart failed: %v", err)
	}
	if len(chart) != 1 || chart[0].Overview != wantDesc {
		t.Fatalf("GetSeasonChart overview mismatch: got=%+v want=%q", chart, wantDesc)
	}

	searched, err := cli.SearchAnime(ctx, "Cyberpunk", 1, 10)
	if err != nil {
		t.Fatalf("SearchAnime failed: %v", err)
	}
	if len(searched) != 1 || searched[0].Overview != wantDesc {
		t.Fatalf("SearchAnime overview mismatch: got=%+v want=%q", searched, wantDesc)
	}

	detail, _, err := cli.GetMedia(ctx, 195515)
	if err != nil {
		t.Fatalf("GetMedia failed: %v", err)
	}
	if detail.Overview != wantDesc {
		t.Fatalf("GetMedia overview mismatch: got=%q want=%q", detail.Overview, wantDesc)
	}
}

func TestAggregatorSanitizesCachedDiscoverOverview(t *testing.T) {
	agg := NewAggregator(AggregatorConfig{})
	req := DiscoverRequest{
		Sources:  []string{SourceAniList},
		Category: "trending",
		SortBy:   "POPULARITY_DESC",
		Page:     1,
		Limit:    20,
	}
	key := buildDiscoverCacheKey(DiscoverRequest{
		Sources:   []string{SourceAniList},
		Category:  "trending",
		SortBy:    "POPULARITY_DESC",
		MediaType: domain.MediaTypeUnknown,
		Page:      1,
		Limit:     20,
	}, true, "")
	agg.discoverCache.set(key, []DiscoverItem{
		{
			Source:    SourceAniList,
			Title:     "Cyberpunk: Edgerunners 2",
			AniListID: 195515,
			Overview:  "<i>Cyberpunk: Edgerunners 2</i><br>Night City &amp; Friends",
		},
	}, 5*time.Minute)

	items, err := agg.Recommend(context.Background(), req)
	if err != nil {
		t.Fatalf("Recommend failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 cached item, got %d", len(items))
	}
	want := "Cyberpunk: Edgerunners 2 Night City & Friends"
	if items[0].Overview != want {
		t.Fatalf("cached Recommend overview not sanitized: got=%q want=%q", items[0].Overview, want)
	}
}
