package metainfo

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue111BracketSeasonTotalEpisodeParsing(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()

	t.Run("季集_总集与版本后缀解析为单集", func(t *testing.T) {
		cases := []struct {
			name        string
			input       string
			wantSeason  int
			wantEpisode int
			wantTotalEp int
			wantSE      string
		}{
			{
				name:        "标准季集_总集",
				input:       "[TestSub][Sample Chronicle S3][12_60][CHS][1080P][x264_AAC].mp4",
				wantSeason:  3,
				wantEpisode: 12,
				wantTotalEp: 1,
				wantSE:      "S03E12",
			},
			{
				name:        "带版本后缀v2",
				input:       "[TestSub][Sample Chronicle S3][12_60v2][CHS][1080P][x264_AAC].mp4",
				wantSeason:  3,
				wantEpisode: 12,
				wantTotalEp: 1,
				wantSE:      "S03E12",
			},
			{
				name:        "第二季第01集_总第13集",
				input:       "[TestSub][Sample Chronicle S2][01_13][CHS][1080P][x264_AAC].mp4",
				wantSeason:  2,
				wantEpisode: 1,
				wantTotalEp: 1,
				wantSE:      "S02E01",
			},
			{
				name:        "第二季第01集_总第25集",
				input:       "[TestSub][Sample Chronicle S2][01_25][CHS][1080P][x264_AAC].mp4",
				wantSeason:  2,
				wantEpisode: 1,
				wantTotalEp: 1,
				wantSE:      "S02E01",
			},
			{
				name:        "方括号含首尾空格",
				input:       "[TestSub][Sample Chronicle S3][ 12_60 ][CHS][1080P][x264_AAC].mp4",
				wantSeason:  3,
				wantEpisode: 12,
				wantTotalEp: 1,
				wantSE:      "S03E12",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := eng.Parse(ctx, tc.input, "", nil, true)
				if err != nil {
					t.Fatalf("Parse(%q) err=%v", tc.input, err)
				}
				if got.Type != domain.MediaTypeTV {
					t.Fatalf("Type=%q want=%q", got.Type, domain.MediaTypeTV)
				}
				if got.BeginSeason == nil || *got.BeginSeason != tc.wantSeason {
					t.Fatalf("BeginSeason=%v want=%d", got.BeginSeason, tc.wantSeason)
				}
				if got.BeginEpisode == nil || *got.BeginEpisode != tc.wantEpisode {
					t.Fatalf("BeginEpisode=%v want=%d", got.BeginEpisode, tc.wantEpisode)
				}
				if got.EndEpisode != nil {
					t.Fatalf("EndEpisode=%v want=nil", *got.EndEpisode)
				}
				if got.TotalEpisode != tc.wantTotalEp {
					t.Fatalf("TotalEpisode=%d want=%d", got.TotalEpisode, tc.wantTotalEp)
				}
				if got.SeasonEpisode != tc.wantSE {
					t.Fatalf("SeasonEpisode=%q want=%q", got.SeasonEpisode, tc.wantSE)
				}
				if got.VideoEncode == "" || got.AudioEncode == "" {
					t.Fatalf("编码标签 [x264_AAC] 不应被破坏: video=%q audio=%q", got.VideoEncode, got.AudioEncode)
				}
			})
		}
	})

	t.Run("连字符范围保持原语义", func(t *testing.T) {
		input := "[TestSub][Sample Chronicle S3][12-60][CHS][1080P][x264_AAC].mp4"
		got, err := eng.Parse(ctx, input, "", nil, true)
		if err != nil {
			t.Fatalf("Parse err=%v", err)
		}
		if got.BeginSeason == nil || *got.BeginSeason != 3 {
			t.Fatalf("BeginSeason=%v want=3", got.BeginSeason)
		}
		if got.BeginEpisode == nil || *got.BeginEpisode != 12 {
			t.Fatalf("BeginEpisode=%v want=12", got.BeginEpisode)
		}
		if got.EndEpisode == nil || *got.EndEpisode != 60 {
			t.Fatalf("EndEpisode=%v want=60", got.EndEpisode)
		}
		if got.TotalEpisode != 49 {
			t.Fatalf("TotalEpisode=%d want=49", got.TotalEpisode)
		}
		if got.SeasonEpisode != "S03E12-E60" {
			t.Fatalf("SeasonEpisode=%q want=S03E12-E60", got.SeasonEpisode)
		}
	})

	t.Run("技术参数与非法数字对绝不误判为集号", func(t *testing.T) {
		rejectTokens := []string{
			"1080_60",
			"720_60",
			"2160_60",
			"1920_1080",
			"1280_720",
			"3840_2160",
			"720_1280",
			"2024_2025",
			"00_12",
			"60_12",
			"12_12",
			"x264_AAC",
			"GB_CN",
			"AV1_opus",
		}
		for _, tok := range rejectTokens {
			t.Run(tok, func(t *testing.T) {
				var ev dialectEvidence
				if parseAnimeBracketEpisode(tok, &ev) {
					t.Fatalf("token %q 不应被识别为集号, ev=%+v", tok, ev)
				}
				if ev.BeginEpisode != nil {
					t.Fatalf("token %q 不应写入 BeginEpisode, got=%d", tok, *ev.BeginEpisode)
				}
			})
		}
	})

	t.Run("短下划线标题与编码字幕标签正常解析", func(t *testing.T) {
		input := "[TestGroup][Short_Title][10][GB_CN][AV1_opus][1080p].mkv"
		got, err := eng.Parse(ctx, input, "", nil, true)
		if err != nil {
			t.Fatalf("Parse err=%v", err)
		}
		if got.Title != "Short Title" {
			t.Fatalf("Title=%q want=%q", got.Title, "Short Title")
		}
		if got.BeginEpisode == nil || *got.BeginEpisode != 10 {
			t.Fatalf("BeginEpisode=%v want=10", got.BeginEpisode)
		}
		if got.Type != domain.MediaTypeTV {
			t.Fatalf("Type=%q want=%q", got.Type, domain.MediaTypeTV)
		}
	})
}
