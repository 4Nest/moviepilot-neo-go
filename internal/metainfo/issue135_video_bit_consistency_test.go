package metainfo

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue135VideoEncode10BitConsistency(t *testing.T) {
	cases := []struct {
		name       string
		input      string
		wantEncode string
		wantBit    string
	}{
		{
			name:       "x265_10bit",
			input:      "Sample.Movie.2025.1080p.JPN.BluRay.x265.10bit.DTS-TestGroup.mkv",
			wantEncode: "x265 10bit",
			wantBit:    "10bit",
		},
		{
			name:       "x264_10bit",
			input:      "Sample.Movie.2025.1080p.JPN.BluRay.x264.10bit.DTS-TestGroup.mkv",
			wantEncode: "x264 10bit",
			wantBit:    "10bit",
		},
		{
			name:       "HEVC_10bit",
			input:      "Sample.Movie.2025.2160p.BluRay.HEVC.10bit.DTS-TestGroup.mkv",
			wantEncode: "HEVC 10bit",
			wantBit:    "10bit",
		},
		{
			name:       "H_265_10bit",
			input:      "Sample.Movie.2025.2160p.BluRay.H.265.10bit.DTS-TestGroup.mkv",
			wantEncode: "H265 10bit",
			wantBit:    "10bit",
		},
		{
			name:       "H264_10bit",
			input:      "Sample.Movie.2025.1080p.BluRay.H264.10bit.DTS-TestGroup.mkv",
			wantEncode: "H264 10bit",
			wantBit:    "10bit",
		},
		{
			name:       "AV1_10bit",
			input:      "Sample.Movie.2025.2160p.WEB-DL.AV1.10bit.DDP5.1-TestGroup.mkv",
			wantEncode: "AV1 10bit",
			wantBit:    "10bit",
		},
		// 边界负例：保留 has10BitToken 与既有位深语义，不误拼
		{
			name:       "x264_Hi10P_unchanged",
			input:      "Sample.Anime.2025.1080p.BluRay.x264.Hi10P.FLAC-TestGroup.mkv",
			wantEncode: "x264",
			wantBit:    "10bit",
		},
		{
			name:       "x265_Hi10P_unchanged",
			input:      "Sample.Anime.2025.1080p.BluRay.x265.Hi10P.FLAC-TestGroup.mkv",
			wantEncode: "x265",
			wantBit:    "10bit",
		},
		{
			name:       "HEVC_Ma10p_unchanged",
			input:      "Sample.Anime.2025.1080p.BluRay.HEVC.Ma10p.FLAC-TestGroup.mkv",
			wantEncode: "HEVC",
			wantBit:    "10bit",
		},
		{
			name:       "x265_10_hyphen_bit_unchanged",
			input:      "Sample.Movie.2025.2160p.BluRay.x265.10-bit.DTS-TestGroup.mkv",
			wantEncode: "x265",
			wantBit:    "10bit",
		},
		{
			name:       "x264_8bit_unchanged",
			input:      "Sample.Movie.2025.1080p.BluRay.x264.8bit.DTS-TestGroup.mkv",
			wantEncode: "x264",
			wantBit:    "8bit",
		},
		{
			name:       "HEVC_12bit_unchanged",
			input:      "Sample.Movie.2025.2160p.BluRay.HEVC.12bit.DTS-TestGroup.mkv",
			wantEncode: "HEVC",
			wantBit:    "12bit",
		},
		{
			name:       "bare_10bit_without_codec_unchanged",
			input:      "Sample.Movie.2025.1080p.BluRay.10bit.DTS-TestGroup.mkv",
			wantEncode: "",
			wantBit:    "10bit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParsePath(tc.input)
			if pm.VideoEncode != tc.wantEncode {
				t.Fatalf("ParsePath(%q).VideoEncode = %q, want %q", tc.input, pm.VideoEncode, tc.wantEncode)
			}
			if pm.VideoBit != tc.wantBit {
				t.Fatalf("ParsePath(%q).VideoBit = %q, want %q", tc.input, pm.VideoBit, tc.wantBit)
			}
		})
	}
}

func TestIssue135RenameTemplateVideoCodecAndBitDedupe(t *testing.T) {
	tplCodecOnly := "{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if audioCodec %}.{{audioCodec}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"
	tplCodecAndBit := "{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if videoBit %}.{{videoBit}}{% endif %}{% if audioCodec %}.{{audioCodec}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"

	movieMedia := &domain.MediaInfo{
		Title:  "Sample Movie",
		Year:   "2025",
		TMDBID: 123456,
		Type:   domain.MediaTypeMovie,
	}

	movieCases := []struct {
		name             string
		input            string
		wantCodecOnly    string
		wantCodecAndBit  string
		wantCollectorSub string
	}{
		{
			name:             "x264_10bit",
			input:            "Sample.Movie.2025.1080p.JPN.BluRay.x264.10bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 1080p.x264.10bit.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 1080p.x264.10bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".BluRay.x264.10bit.DTS-TestGroup.mkv",
		},
		{
			name:             "HEVC_10bit",
			input:            "Sample.Movie.2025.2160p.BluRay.HEVC.10bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 2160p.HEVC.10bit.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 2160p.HEVC.10bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".BluRay.HEVC.10bit.DTS-TestGroup.mkv",
		},
		{
			name:             "x265_10bit",
			input:            "Sample.Movie.2025.1080p.JPN.BluRay.x265.10bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 1080p.x265.10bit.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 1080p.x265.10bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".BluRay.x265.10bit.DTS-TestGroup.mkv",
		},
		{
			name:             "H265_10bit",
			input:            "Sample.Movie.2025.2160p.BluRay.H.265.10bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 2160p.H265.10bit.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 2160p.H265.10bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".BluRay.H265.10bit.DTS-TestGroup.mkv",
		},
		{
			name:             "AV1_10bit",
			input:            "Sample.Movie.2025.2160p.WEB-DL.AV1.10bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 2160p.AV1.10bit.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 2160p.AV1.10bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".WEB-DL.AV1.10bit.DTS-TestGroup.mkv",
		},
		{
			name:             "x264_8bit",
			input:            "Sample.Movie.2025.1080p.BluRay.x264.8bit.DTS-TestGroup.mkv",
			wantCodecOnly:    "Sample Movie (2025) - 1080p.x264.DTS-TestGroup.mkv",
			wantCodecAndBit:  "Sample Movie (2025) - 1080p.x264.8bit.DTS-TestGroup.mkv",
			wantCollectorSub: ".BluRay.x264.8bit.DTS-TestGroup.mkv",
		},
	}

	for _, tc := range movieCases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParsePath(tc.input)
			ctx := BuildRenameContext(pm, movieMedia, ".mkv")

			gotOnly, err := RenderRenamePath(tplCodecOnly, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(tplCodecOnly) err: %v", err)
			}
			if gotOnly != tc.wantCodecOnly {
				t.Fatalf("tplCodecOnly = %q, want %q", gotOnly, tc.wantCodecOnly)
			}

			gotBoth, err := RenderRenamePath(tplCodecAndBit, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(tplCodecAndBit) err: %v", err)
			}
			if gotBoth != tc.wantCodecAndBit {
				t.Fatalf("tplCodecAndBit = %q, want %q", gotBoth, tc.wantCodecAndBit)
			}
			if strings.Contains(gotBoth, "10bit.10bit") {
				t.Fatalf("tplCodecAndBit duplicated 10bit: %q", gotBoth)
			}

			gotCollector, err := RenderRenamePath(MovieCollectorFormat, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(MovieCollectorFormat) err: %v", err)
			}
			if !strings.HasSuffix(gotCollector, tc.wantCollectorSub) {
				t.Fatalf("MovieCollectorFormat = %q, want suffix %q", gotCollector, tc.wantCollectorSub)
			}
			if strings.Contains(gotCollector, "10bit.10bit") {
				t.Fatalf("MovieCollectorFormat duplicated 10bit: %q", gotCollector)
			}
		})
	}

	t.Run("TVCollectorFormat_no_duplicate_10bit", func(t *testing.T) {
		tvMedia := &domain.MediaInfo{
			Title:  "Sample Show",
			Year:   "2025",
			TMDBID: 654321,
			Type:   domain.MediaTypeTV,
		}
		for _, input := range []string{
			"Sample.Show.S01E01.1080p.BluRay.x264.10bit.DTS-TestGroup.mkv",
			"Sample.Show.S01E01.2160p.BluRay.HEVC.10bit.DTS-TestGroup.mkv",
			"Sample.Show.S01E01.1080p.BluRay.x265.10bit.DTS-TestGroup.mkv",
		} {
			pm := ParsePath(input)
			ctx := BuildRenameContext(pm, tvMedia, ".mkv")
			got, err := RenderRenamePath(TVCollectorFormat, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(TVCollectorFormat, %q) err: %v", input, err)
			}
			if strings.Count(got, "10bit") != 1 {
				t.Fatalf("TVCollectorFormat(%q) = %q, want exactly one 10bit", input, got)
			}
		}
	})
}
