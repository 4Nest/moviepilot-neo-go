package extmodel

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue262ExtModelJunkTitleGuard 回归验证 Issue #262 残留回归：
// TSLM 对「(2019)1917.2160p」这类行首括号年份 + 纯数字片名会输出碎片实体
// （把 "(" 标成 TITLE_EN、把 "2019)1917" 标成 YEAR），合并阶段必须清洗，
// 严禁把宿主正确的片名改写成 "(" / "(2019)"，否则落盘成 "( (2019)" 脏目录。
func TestIssue262ExtModelJunkTitleGuard(t *testing.T) {
	newBase := func(title, year string) *domain.ParsedMedia {
		return &domain.ParsedMedia{
			Title:             title,
			ENName:            title,
			Year:              year,
			Type:              domain.MediaTypeMovie,
			TitleConfidence:   0.4,
			AmbiguityFlags:    []domain.AmbiguityFlag{domain.FlagTitleNumericOnly},
			OverallConfidence: 0.4,
		}
	}

	t.Run("纯标点碎片不得成为片名", func(t *testing.T) {
		pm := newBase("1917", "2019")
		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.6996,
			Entities: []EntitySpan{
				{Label: "TITLE_EN", Text: "(", Confidence: 0.6406, Source: "title"},
				{Label: "YEAR", Text: "2019)1917", Confidence: 0.4583, Source: "title"},
				{Label: "RESOLUTION", Text: "2160p", Confidence: 1.0, Source: "title"},
			},
		}, false)
		if pm.Title != "1917" || pm.ENName != "1917" {
			t.Fatalf("Title=%q ENName=%q, want 1917/1917", pm.Title, pm.ENName)
		}
		if pm.Year != "2019" {
			t.Fatalf("Year=%q, want 2019", pm.Year)
		}
	})

	t.Run("括号年份实体碎片不得覆盖纯数字片名", func(t *testing.T) {
		pm := newBase("2012", "2019")
		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.9582,
			Entities: []EntitySpan{
				{Label: "TITLE_EN", Text: "(2019)", Confidence: 0.8896, Source: "title"},
				{Label: "YEAR", Text: "2012", Confidence: 0.9849, Source: "title"},
				{Label: "RESOLUTION", Text: "1080p", Confidence: 1.0, Source: "title"},
			},
		}, false)
		if pm.Title != "2012" || pm.ENName != "2012" {
			t.Fatalf("Title=%q ENName=%q, want 2012/2012", pm.Title, pm.ENName)
		}
		if pm.Year != "2019" {
			t.Fatalf("Year=%q, want 2019（行首前缀年份优先于与片名同值的模型年份）", pm.Year)
		}
	})

	t.Run("带前缀的合法片名剥离前缀后采纳", func(t *testing.T) {
		pm := newBase("1917", "2019")
		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.7695,
			Entities: []EntitySpan{
				{Label: "TITLE_EN", Text: "(2019)1917", Confidence: 0.5391, Source: "title"},
				{Label: "RESOLUTION", Text: "1080p", Confidence: 1.0, Source: "title"},
			},
		}, false)
		if pm.Title != "1917" || pm.ENName != "1917" {
			t.Fatalf("Title=%q ENName=%q, want 1917/1917", pm.Title, pm.ENName)
		}
	})

	t.Run("真实英文片名带前缀年份正常采纳", func(t *testing.T) {
		pm := newBase("Deemo Sakura No Oto", "2022")
		pm.AmbiguityFlags = nil
		pm.OverallConfidence = 0.9
		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.9772,
			Entities: []EntitySpan{
				{Label: "YEAR", Text: "2022", Confidence: 0.9929, Source: "title"},
				{Label: "TITLE_EN", Text: "Deemo.Sakura.no.Oto", Confidence: 0.8935, Source: "title"},
				{Label: "RESOLUTION", Text: "1080p", Confidence: 1.0, Source: "title"},
			},
		}, false)
		if pm.Title != "Deemo.Sakura.no.Oto" {
			t.Fatalf("Title=%q, want Deemo.Sakura.no.Oto", pm.Title)
		}
		if pm.Year != "2022" {
			t.Fatalf("Year=%q, want 2022", pm.Year)
		}
	})

	t.Run("全角方括号与中文前缀剥离", func(t *testing.T) {
		cases := map[string]string{
			"（2022）古树旋律 剧场版":      "古树旋律 剧场版",
			"【2019】Joker":         "Joker",
			"[2019] Joker":        "Joker",
			"(2022.02.25)Deemo":   "Deemo",
			"(2022-02-25)Deemo":   "Deemo",
			"(2019)1917":          "1917",
			"Joker (2019)":        "Joker (2019)",
			"(500)Days.of.Summer": "(500)Days.of.Summer",
			"(1080p)Title":        "(1080p)Title",
			"(":                   "",
			"(2019)":              "",
			"—":                   "",
			"（":                   "",
			"（2019）":              "",
			"【2019】":              "",
		}
		for in, want := range cases {
			got, ok := sanitizeModelTitleValue(in)
			if want == "" {
				if ok {
					t.Fatalf("sanitize(%q) 应被拒绝，got %q", in, got)
				}
				continue
			}
			if !ok || got != want {
				t.Fatalf("sanitize(%q)=%q ok=%v, want %q", in, got, ok, want)
			}
		}
	})

	t.Run("污染年份文本整体拒绝", func(t *testing.T) {
		for _, in := range []string{"2019)1917", "(2019", "2019)", "19", "20191234", "abcd"} {
			if _, ok := cleanModelYearValue(in); ok {
				t.Fatalf("cleanModelYearValue(%q) 不应通过", in)
			}
		}
		for _, in := range []string{"2019", "(2019)", "（2019）", " 2022 "} {
			if _, ok := cleanModelYearValue(in); !ok {
				t.Fatalf("cleanModelYearValue(%q) 应通过", in)
			}
		}
	})

	t.Run("TITLE_JP 分支同样清洗全角碎片与行首年份前缀", func(t *testing.T) {
		pm := newBase("1917", "2019")
		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.9,
			Entities: []EntitySpan{
				{Label: "TITLE_JP", Text: "（2019）", Confidence: 0.9, Source: "title"},
			},
		}, true)
		if pm.JPName != "" {
			t.Fatalf("全角括号年份碎片不应写入 JPName，got=%q", pm.JPName)
		}

		mergePredictionIntoMedia(pm, &Prediction{
			Protocol: "v2", Confidence: 0.9,
			Entities: []EntitySpan{
				{Label: "TITLE_JP", Text: "（2022）サクラノオト", Confidence: 0.9, Source: "title"},
			},
		}, true)
		if pm.JPName != "サクラノオト" {
			t.Fatalf("TITLE_JP 剥离年份前缀失败，got=%q want=%q", pm.JPName, "サクラノオト")
		}
	})
}
