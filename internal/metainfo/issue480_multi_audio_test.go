package metainfo

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseMultiAudioAlongsideAudioCodec(t *testing.T) {
	cases := []struct {
		name           string
		input          string
		wantAudio      string
		wantMultiAudio string
		wantAudioTags  []string
		wantTeam       string
	}{
		{
			name:           "DTS 5.1 + 4Audio",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1.4Audio-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "DTS 5.1 + 2Audio",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1.2Audio-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "2Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "DDP 5.1 + 4Audio",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.DDP.5.1.4Audio-SampleGroup.mkv",
			wantAudio:      "DDP 5.1",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "DTS-HD MA 5.1 + 4Audio",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS-HD.MA.5.1.4Audio-SampleGroup.mkv",
			wantAudio:      "DTS-HD MA 5.1",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "AAC 2.0 + 3Audio",
			input:          "Sample.Movie.2026.1080p.WEB-DL.x265.AAC.2.0.3Audio-SampleGroup.mkv",
			wantAudio:      "AAC 2.0",
			wantMultiAudio: "3Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "TrueHD 7.1 Atmos + 3Audio",
			input:          "Sample.Movie.2026.2160p.UHD.BluRay.x265.10bit.TrueHD.7.1.Atmos.3Audio-SampleGroup.mkv",
			wantAudio:      "TrueHD 7.1 Atmos",
			wantMultiAudio: "3Audio",
			wantAudioTags:  []string{"Atmos"},
			wantTeam:       "SampleGroup",
		},
		{
			name:           "小写与复数形式规范化",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.DDP.5.1.2audios-SampleGroup.mkv",
			wantAudio:      "DDP 5.1",
			wantMultiAudio: "2Audios",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "全大写形式规范化",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.DTS.5.1.4AUDIO-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "无音频编码仅 4Audio 保持向后兼容",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.4Audio-SampleGroup.mkv",
			wantAudio:      "4Audio",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "剧集无音频编码仅 2Audio 保持向后兼容",
			input:          "Sample.Show.S01E05.1080p.WEB-DL.x264.2Audio-SampleGroup.mkv",
			wantAudio:      "2Audio",
			wantMultiAudio: "2Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "无多音轨标记不误提取",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "中文标题 (DialectC) DTS 5.1 + 4Audio",
			input:          "示例电影.2026.1080p.BluRay.x265.10bit.DTS.5.1.4Audio-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "4Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "方括号动漫 (DialectB) AAC 2.0 + 2Audio",
			input:          "[SampleGroup] Sample Anime - 01 [1080p][HEVC][AAC 2.0][2Audio].mkv",
			wantAudio:      "AAC 2.0",
			wantMultiAudio: "2Audio",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
		{
			name:           "非多音轨边界不误判 (0Audio/1Audio/2026Audio/Dual.Audio/4AudioBook)",
			input:          "Sample.Movie.2026.1080p.BluRay.x265.DTS.5.1.0Audio.1Audio.2026Audio.Dual.Audio.4AudioBook-SampleGroup.mkv",
			wantAudio:      "DTS 5.1",
			wantMultiAudio: "",
			wantAudioTags:  nil,
			wantTeam:       "SampleGroup",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParsePath(tc.input)
			if pm.AudioEncode != tc.wantAudio {
				t.Errorf("AudioEncode = %q, want %q", pm.AudioEncode, tc.wantAudio)
			}
			if pm.MultiAudio != tc.wantMultiAudio {
				t.Errorf("MultiAudio = %q, want %q", pm.MultiAudio, tc.wantMultiAudio)
			}
			if !slices.Equal(pm.AudioTags, tc.wantAudioTags) {
				t.Errorf("AudioTags = %v, want %v (多音轨不应污染 AudioTags)", pm.AudioTags, tc.wantAudioTags)
			}
			if tc.wantTeam != "" && pm.ResourceTeam != tc.wantTeam {
				t.Errorf("ResourceTeam = %q, want %q", pm.ResourceTeam, tc.wantTeam)
			}
		})
	}
}

func TestRenameContextMultiAudioDeduplication(t *testing.T) {
	t.Run("无音频编码仅 4Audio 时 ctx[multiAudio] 置空避免重复输出", func(t *testing.T) {
		pm := ParsePath("Sample.Movie.2026.1080p.BluRay.x265.10bit.4Audio-SampleGroup.mkv")
		if pm.AudioEncode != "4Audio" || pm.MultiAudio != "4Audio" {
			t.Fatalf("前置解析不符: AudioEncode=%q MultiAudio=%q", pm.AudioEncode, pm.MultiAudio)
		}
		ctx := BuildRenameContext(pm, &domain.MediaInfo{
			Type:  domain.MediaTypeMovie,
			Title: "Sample Movie",
			Year:  "2026",
		}, ".mkv")
		if ctx["audioCodec"] != "4Audio" {
			t.Fatalf("ctx[audioCodec] = %v, want 4Audio", ctx["audioCodec"])
		}
		if ctx["multiAudio"] != "" {
			t.Fatalf("ctx[multiAudio] = %v, want empty string", ctx["multiAudio"])
		}
	})

	t.Run("忽略大小写等价时同样去重", func(t *testing.T) {
		pm := &domain.ParsedMedia{
			Type:        domain.MediaTypeMovie,
			Title:       "Sample Movie",
			Year:        "2026",
			AudioEncode: "2audio",
			MultiAudio:  "2Audio",
		}
		ctx := BuildRenameContext(pm, &domain.MediaInfo{
			Type:  domain.MediaTypeMovie,
			Title: "Sample Movie",
			Year:  "2026",
		}, ".mkv")
		if ctx["audioCodec"] != "2audio" {
			t.Fatalf("ctx[audioCodec] = %v, want 2audio", ctx["audioCodec"])
		}
		if ctx["multiAudio"] != "" {
			t.Fatalf("ctx[multiAudio] = %v, want empty string", ctx["multiAudio"])
		}
	})

	t.Run("音频编码与多音轨共存时 ctx 分别保留", func(t *testing.T) {
		pm := ParsePath("Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS-HD.MA.5.1.4Audio-SampleGroup.mkv")
		ctx := BuildRenameContext(pm, &domain.MediaInfo{
			Type:  domain.MediaTypeMovie,
			Title: "Sample Movie",
			Year:  "2026",
		}, ".mkv")
		if ctx["audioCodec"] != "DTS-HD MA 5.1" {
			t.Fatalf("ctx[audioCodec] = %v, want DTS-HD MA 5.1", ctx["audioCodec"])
		}
		if ctx["multiAudio"] != "4Audio" {
			t.Fatalf("ctx[multiAudio] = %v, want 4Audio", ctx["multiAudio"])
		}
	})
}

func TestRenameTemplateMultiAudioRenderAndIdempotentReparse(t *testing.T) {
	movieTpl := "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if audioCodec %}.{{audioCodec|replace(' ', '.')}}{% endif %}{% if multiAudio %}.{{multiAudio}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"
	tvTpl := "{{title}} ({{year}})/Season {{season|zfill:2}}/{{title}} - {{season_episode}} - {{videoFormat}}{% if videoCodec %}.{{videoCodec|replace(' ', '.')}}{% endif %}{% if audioCodec %}.{{audioCodec|replace(' ', '.')}}{% endif %}{% if multiAudio %}.{{multiAudio}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}"

	cases := []struct {
		name     string
		input    string
		tpl      string
		media    *domain.MediaInfo
		wantPath string
	}{
		{
			name:  "电影 DTS 5.1 + 4Audio 渲染与幂等复跑",
			input: "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1.4Audio-SampleGroup.mkv",
			tpl:   movieTpl,
			media: &domain.MediaInfo{
				Type:  domain.MediaTypeMovie,
				Title: "Sample Movie",
				Year:  "2026",
			},
			wantPath: "Sample Movie (2026)/Sample Movie (2026) - 1080p.x265.10bit.DTS.5.1.4Audio-SampleGroup.mkv",
		},
		{
			name:  "电影 TrueHD 7.1 Atmos + 3Audio 渲染与幂等复跑",
			input: "Sample.Movie.2026.2160p.UHD.BluRay.x265.10bit.TrueHD.7.1.Atmos.3Audio-SampleGroup.mkv",
			tpl:   movieTpl,
			media: &domain.MediaInfo{
				Type:  domain.MediaTypeMovie,
				Title: "Sample Movie",
				Year:  "2026",
			},
			wantPath: "Sample Movie (2026)/Sample Movie (2026) - 2160p.x265.10bit.TrueHD.7.1.Atmos.3Audio-SampleGroup.mkv",
		},
		{
			name:  "电影无音频编码仅 4Audio 不重复输出且幂等",
			input: "Sample.Movie.2026.1080p.BluRay.x265.10bit.4Audio-SampleGroup.mkv",
			tpl:   movieTpl,
			media: &domain.MediaInfo{
				Type:  domain.MediaTypeMovie,
				Title: "Sample Movie",
				Year:  "2026",
			},
			wantPath: "Sample Movie (2026)/Sample Movie (2026) - 1080p.x265.10bit.4Audio-SampleGroup.mkv",
		},
		{
			name:  "电影无多音轨标记不残留多余点号且幂等",
			input: "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1-SampleGroup.mkv",
			tpl:   movieTpl,
			media: &domain.MediaInfo{
				Type:  domain.MediaTypeMovie,
				Title: "Sample Movie",
				Year:  "2026",
			},
			wantPath: "Sample Movie (2026)/Sample Movie (2026) - 1080p.x265.10bit.DTS.5.1-SampleGroup.mkv",
		},
		{
			name:  "剧集 DDP 5.1 + 2Audio 渲染与幂等复跑",
			input: "Sample.Show.S01E05.1080p.WEB-DL.x265.DDP.5.1.2Audio-SampleGroup.mkv",
			tpl:   tvTpl,
			media: &domain.MediaInfo{
				Type:  domain.MediaTypeTV,
				Title: "Sample Show",
				Year:  "2026",
			},
			wantPath: "Sample Show (2026)/Season 01/Sample Show - S01E05 - 1080p.x265.DDP.5.1.2Audio-SampleGroup.mkv",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm1 := ParsePath(tc.input)
			ctx1 := BuildRenameContext(pm1, tc.media, ".mkv")
			got1, err := RenderRenamePath(tc.tpl, ctx1, "")
			if err != nil {
				t.Fatalf("第一遍 RenderRenamePath 失败: %v", err)
			}
			if got1 != tc.wantPath {
				t.Fatalf("第一遍渲染不符:\ngot:  %q\nwant: %q", got1, tc.wantPath)
			}
			if strings.Contains(got1, "4Audio.4Audio") || strings.Contains(got1, "2Audio.2Audio") {
				t.Fatalf("渲染结果出现重复多音轨标记: %q", got1)
			}

			// 幂等复跑：基于渲染输出路径重新 ParsePath 并渲染，必须 100% 一致
			pm2 := ParsePath(got1)
			if pm2.AudioEncode != pm1.AudioEncode || pm2.MultiAudio != pm1.MultiAudio {
				t.Fatalf("幂等复跑音频解析退化: pass1=(audio=%q, multi=%q) pass2=(audio=%q, multi=%q)",
					pm1.AudioEncode, pm1.MultiAudio, pm2.AudioEncode, pm2.MultiAudio)
			}
			ctx2 := BuildRenameContext(pm2, tc.media, ".mkv")
			got2, err := RenderRenamePath(tc.tpl, ctx2, "")
			if err != nil {
				t.Fatalf("第二遍 RenderRenamePath 失败: %v", err)
			}
			if got2 != got1 {
				t.Fatalf("幂等复跑渲染结果漂移:\npass1: %q\npass2: %q", got1, got2)
			}
		})
	}
}

func TestEngineParseCachePreservesMultiAudio(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	title := "Sample.Movie.2026.1080p.BluRay.x265.10bit.DTS.5.1.4Audio-SampleGroup.mkv"

	pm1, err := eng.Parse(context.Background(), title, "", nil, true)
	if err != nil {
		t.Fatalf("首次 Parse 失败: %v", err)
	}
	if pm1.AudioEncode != "DTS 5.1" || pm1.MultiAudio != "4Audio" {
		t.Fatalf("首次 Parse 不符: audio=%q multi=%q", pm1.AudioEncode, pm1.MultiAudio)
	}
	// 污染首次返回值，校验缓存深拷贝隔离
	pm1.MultiAudio = "MUTATED"

	pm2, err := eng.Parse(context.Background(), title, "", nil, true)
	if err != nil {
		t.Fatalf("二次 Parse 失败: %v", err)
	}
	if pm2.AudioEncode != "DTS 5.1" || pm2.MultiAudio != "4Audio" {
		t.Fatalf("缓存命中 Parse 不符: audio=%q multi=%q", pm2.AudioEncode, pm2.MultiAudio)
	}
}
