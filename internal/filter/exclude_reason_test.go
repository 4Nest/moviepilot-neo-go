package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestL1ExcludeRegexReasonShowsMatchedTermAndSource(t *testing.T) {
	longExclude := `日语无字|无字幕|纯生肉|先行版|抢先版|枪版|偷拍版|录屏版|屏摄|送审版|韩版|水印版|机翻|预告片|幕后花絮|原盘DIY|AI[\s._-]*(?:UPSCALE|超分|修复|4K)|(?:^|[^a-zA-Z0-9])(KORSUB|Trailer|Sample|RMVB|MiniBD|576[pi]|540[pi]|360[pi]|iPad|UPSCALE|AV1|VOSTFR)(?:$|[^a-zA-Z0-9])`
	groupBlacklist := `(?:^|[^a-zA-Z0-9])(HDSky|HDSWEB|HDHome|PTHome|FRDS|YTS|YIFY)(?:$|[^a-zA-Z0-9])|[-@\[【](?:HDS|HDH|PTH|EVO|FGT)(?:$|[^a-zA-Z0-9])`
	pcreExclude := `(?<!4K\.)BadTag`

	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				ExcludePatterns: []string{longExclude, groupBlacklist, pcreExclude},
			},
		},
		{
			Name:    "外语电影",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p BDRip", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}},
			},
		},
	})

	cases := []struct {
		name           string
		title          string
		desc           string
		labels         []string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:         "subtitle_long_regex_extracts_exact_term",
			title:        "Zootopia.2.2025.USA.BluRay.1080p.x265.DTS-HD.MA.7.1-CMCT",
			desc:         "疯狂动物城2 [美版原盘DIY] [英语] [中英字幕]",
			wantContains: []string{"命中 L1 排除词「原盘DIY」（来自副标题）"},
			wantNotContain: []string{
				"日语无字|无字幕",
				"VOSTFR",
			},
		},
		{
			name:         "title_group_blacklist_strips_boundary_delimiter",
			title:        "Movie.2025.1080p.WEB-DL.H265-HDSWEB",
			desc:         "测试电影 中英字幕",
			wantContains: []string{"命中 L1 排除词「HDSWEB」（来自主标题）"},
			wantNotContain: []string{
				"HDSky|HDSWEB",
			},
		},
		{
			name:         "label_match_reports_label_source",
			title:        "Movie.2025.1080p.BluRay.x265-WiKi",
			desc:         "中英字幕",
			labels:       []string{"禁转", "带水印版"},
			wantContains: []string{"命中 L1 排除词「水印版」（来自标签）"},
		},
		{
			name:         "short_pcre_regex_keeps_short_rule_hint",
			title:        "Movie.2025.1080p.BadTag.x265-WiKi",
			desc:         "中英字幕",
			wantContains: []string{"命中 L1 排除词「BadTag」（来自主标题）", "[规则: (?<!4K\\.)BadTag]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(context.Background(), "外语电影", &domain.ParsedMedia{
				Title: tc.title,
			}, &domain.TorrentInfo{
				Title:       tc.title,
				Description: tc.desc,
				Labels:      tc.labels,
			})
			if err != nil {
				t.Fatalf("Evaluate failed: %v", err)
			}
			if dec.Passed {
				t.Fatalf("expected torrent to be rejected, got passed")
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(dec.RejectReason, want) {
					t.Errorf("RejectReason = %q, want contains %q", dec.RejectReason, want)
				}
			}
			for _, unwanted := range tc.wantNotContain {
				if strings.Contains(dec.RejectReason, unwanted) {
					t.Errorf("RejectReason = %q, should not dump full long regex containing %q", dec.RejectReason, unwanted)
				}
			}
			if len(dec.Traces) == 0 || !strings.Contains(dec.Traces[0].Reason, tc.wantContains[0]) {
				t.Errorf("first trace reason mismatch: traces=%+v", dec.Traces)
			}
		})
	}
}

func TestZootopiaCMCTPassesCleanPreFilter(t *testing.T) {
	cleanExclude := `日语无字|无字幕|纯生肉|先行版|抢先版|搶先版|清晰抢先|高清抢先|枪版|槍版|偷拍版|影院偷拍|录屏版|錄屏版|屏摄|屏攝|送审版|送審版|审片版|试映版|韩版|韓版|韩字硬压|TS版|TC版|TC清晰|TS清晰|TC抢先|TS抢先|博彩|赌博|賭博|水印版|带水印|帶水印|机翻|機翻|预告片|預告片|先导预告|先導預告|幕后花絮|幕後花絮|AI[\s._-]*(?:UPSCALE|超分|修复|修復|4K)|(?:^|[^a-zA-Z0-9])(KORSUB|HC[\s._-]*(?:HDRip|WEB-?Rip|TS|TC|CAM)|Trailer|Teaser|Sample|RMVB|MiniBD|576[pi]|540[pi]|360[pi]|iPad|UPSCALE|AV1|VOSTFR)(?:$|[^a-zA-Z0-9])`
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"480p"},
				BlockedSources:     []string{"BLU", "CAM", "DVD", "DVDRip", "HDRip"},
				ExcludePatterns:    []string{cleanExclude},
				RequireChineseSub:  false,
			},
		},
		{
			Name:    "外语电影",
			Enabled: true,
			L1:      domain.L1HardGates{RequireChineseSub: true},
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p BDRip", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}},
			},
		},
	})

	dec, err := eng.Evaluate(context.Background(), "外语电影", &domain.ParsedMedia{
		Title: "Zootopia 2",
	}, &domain.TorrentInfo{
		Title:       "Zootopia.2.2025.USA.BluRay.1080p.x265.DTS-HD.MA.7.1-CMCT",
		Description: "疯狂动物城2/优兽大都会2(港)/动物乌托邦2/动物方城市2(台) [美版原盘DIY] [BD-J菜单新增按钮] [英语] [中英字幕]",
	})
	if err != nil {
		t.Fatalf("Evaluate failed: %v", err)
	}
	if !dec.Passed {
		t.Fatalf("expected Zootopia 2 CMCT BDRip to pass, rejected: %s", dec.RejectReason)
	}
	if dec.TierName != "1080p BDRip" {
		t.Fatalf("TierName = %q, want %q", dec.TierName, "1080p BDRip")
	}

	// 真蓝光原盘依然被结构化 BLU 拦截
	discDec, err := eng.Evaluate(context.Background(), "外语电影", &domain.ParsedMedia{
		Title: "Zootopia 2",
	}, &domain.TorrentInfo{
		Title:       "Zootopia.2.2025.2160p.UHD.BluRay.HEVC.TrueHD.7.1.BDMV-Group",
		Description: "疯狂动物城2 [中英字幕]",
	})
	if err != nil {
		t.Fatalf("Evaluate disc failed: %v", err)
	}
	if discDec.Passed || !strings.Contains(discDec.RejectReason, "BLU") {
		t.Fatalf("expected real BDMV disc to be blocked by BLU, got passed=%v reason=%q", discDec.Passed, discDec.RejectReason)
	}
}
