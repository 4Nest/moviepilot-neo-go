package domain

import (
	"reflect"
	"testing"
)

func intPtr(v int) *int { return &v }

func TestApplyEpisodeRemap_SingleAndImmutability(t *testing.T) {
	orig := &ParsedMedia{
		OrgString:     "StarlightChronicle S01E13 1080p",
		Type:          MediaTypeTV,
		Title:         "StarlightChronicle",
		BeginSeason:   intPtr(1),
		EndSeason:     intPtr(1),
		BeginEpisode:  intPtr(13),
		EndEpisode:    intPtr(13),
		EpisodeList:   []int{13},
		TotalEpisode:  1,
		SeasonEpisode: "S01E13",
	}

	remapped := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
		Index:        0,
		Updated:      true,
		BeginSeason:  intPtr(2),
		BeginEpisode: intPtr(1),
	}, intPtr(2))

	if remapped == orig {
		t.Fatalf("ApplyEpisodeRemap 必须返回新指针，禁止原地修改原 ParsedMedia")
	}
	// 原指针必须丝毫不受污染
	if *orig.BeginSeason != 1 || *orig.BeginEpisode != 13 || !reflect.DeepEqual(orig.EpisodeList, []int{13}) || orig.SeasonEpisode != "S01E13" {
		t.Fatalf("原 ParsedMedia 遭到污染: %+v", orig)
	}
	// 新结果必须完整一致
	if remapped.BeginSeason == nil || *remapped.BeginSeason != 2 || remapped.EndSeason == nil || *remapped.EndSeason != 2 {
		t.Fatalf("季号互推失败: begin=%v end=%v", remapped.BeginSeason, remapped.EndSeason)
	}
	if remapped.BeginEpisode == nil || *remapped.BeginEpisode != 1 || remapped.EndEpisode == nil || *remapped.EndEpisode != 1 {
		t.Fatalf("集号互推失败: begin=%v end=%v", remapped.BeginEpisode, remapped.EndEpisode)
	}
	if !reflect.DeepEqual(remapped.EpisodeList, []int{1}) || remapped.TotalEpisode != 1 || remapped.SeasonEpisode != "S02E01" {
		t.Fatalf("归一化结果不完整: list=%v total=%d se=%q", remapped.EpisodeList, remapped.TotalEpisode, remapped.SeasonEpisode)
	}
}

func TestApplyEpisodeRemap_DiscreteAndRangeDerivation(t *testing.T) {
	t.Run("离散集号去重排序并同步首尾与总数", func(t *testing.T) {
		orig := &ParsedMedia{Type: MediaTypeTV, BeginSeason: intPtr(1)}
		got := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:     true,
			BeginSeason: intPtr(2),
			EpisodeList: []int{5, 1, 3, 3, -2, 9999},
		}, nil)
		wantList := []int{1, 3, 5}
		if !reflect.DeepEqual(got.EpisodeList, wantList) {
			t.Fatalf("EpisodeList=%v want=%v", got.EpisodeList, wantList)
		}
		if *got.BeginEpisode != 1 || *got.EndEpisode != 5 || got.TotalEpisode != 3 {
			t.Fatalf("首尾或总数未同步: begin=%d end=%d total=%d", *got.BeginEpisode, *got.EndEpisode, got.TotalEpisode)
		}
		if *got.BeginSeason != 2 || *got.EndSeason != 2 {
			t.Fatalf("季号未互推: begin=%d end=%d", *got.BeginSeason, *got.EndSeason)
		}
	})

	t.Run("连续区间BeginEnd自动展开EpisodeList", func(t *testing.T) {
		orig := &ParsedMedia{Type: MediaTypeTV}
		got := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(2),
			BeginEpisode: intPtr(1),
			EndEpisode:   intPtr(12),
		}, nil)
		if len(got.EpisodeList) != 12 || got.EpisodeList[0] != 1 || got.EpisodeList[11] != 12 || got.TotalEpisode != 12 {
			t.Fatalf("区间展开失败: list=%v total=%d", got.EpisodeList, got.TotalEpisode)
		}
		if got.SeasonEpisode != "S02E01-E12" {
			t.Fatalf("SeasonEpisode=%q want=S02E01-E12", got.SeasonEpisode)
		}
	})

	t.Run("允许S00E00特别篇且拒绝全非法值污染", func(t *testing.T) {
		orig := &ParsedMedia{
			Type:         MediaTypeTV,
			BeginSeason:  intPtr(1),
			BeginEpisode: intPtr(7),
			EpisodeList:  []int{7},
		}
		sp := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(0),
			BeginEpisode: intPtr(0),
		}, nil)
		if *sp.BeginSeason != 0 || *sp.BeginEpisode != 0 || !reflect.DeepEqual(sp.EpisodeList, []int{0}) || sp.SeasonEpisode != "S00E00" {
			t.Fatalf("S00E00 合法特别篇被误拦: %+v", sp)
		}

		bad := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(-1),
			BeginEpisode: intPtr(8888),
			EpisodeList:  []int{-5, 5001},
		}, nil)
		if bad != orig || *bad.BeginSeason != 1 || *bad.BeginEpisode != 7 {
			t.Fatalf("全非法修正不应破坏原 ParsedMedia: %+v", bad)
		}
	})
}

func TestApplyEpisodeRemap_CrossSeasonSegments(t *testing.T) {
	orig := &ParsedMedia{
		OrgString:    "StarlightChronicle S01E01-E24 1080p",
		Type:         MediaTypeTV,
		BeginSeason:  intPtr(1),
		EndSeason:    intPtr(1),
		BeginEpisode: intPtr(1),
		EndEpisode:   intPtr(24),
		TotalEpisode: 24,
	}
	res := EpisodeRemapItemResult{
		Index:   0,
		Updated: true,
		Segments: []EpisodeRemapSegment{
			{Season: 2, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
			{Season: 1, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		},
	}

	t.Run("指定TargetSeason=2时精准收敛至第二季并保留完整跨季映射", func(t *testing.T) {
		got := ApplyEpisodeRemap(orig, res, intPtr(2))
		if *got.BeginSeason != 2 || *got.EndSeason != 2 || got.TotalSeason != 1 {
			t.Fatalf("期望收敛至 S02，实际 begin=%v end=%v totalSeason=%d", got.BeginSeason, got.EndSeason, got.TotalSeason)
		}
		if *got.BeginEpisode != 1 || *got.EndEpisode != 12 || len(got.EpisodeList) != 12 || got.TotalEpisode != 12 {
			t.Fatalf("期望 S02 E01-E12 (12集)，实际 begin=%v end=%v list=%v total=%d", got.BeginEpisode, got.EndEpisode, got.EpisodeList, got.TotalEpisode)
		}
		if got.SeasonEpisode != "S02E01-E12" {
			t.Fatalf("SeasonEpisode=%q want=S02E01-E12", got.SeasonEpisode)
		}
		if len(got.RemappedSeasonEpisodes) != 2 || len(got.RemappedSeasonEpisodes[1]) != 12 || len(got.RemappedSeasonEpisodes[2]) != 12 {
			t.Fatalf("RemappedSeasonEpisodes 未完整保留跨季映射: %+v", got.RemappedSeasonEpisodes)
		}
	})

	t.Run("未指定TargetSeason时汇总多季范围与总集数", func(t *testing.T) {
		got := ApplyEpisodeRemap(orig, res, nil)
		if *got.BeginSeason != 1 || *got.EndSeason != 2 || got.TotalSeason != 2 {
			t.Fatalf("期望汇总 S01-S02，实际 begin=%v end=%v totalSeason=%d", got.BeginSeason, got.EndSeason, got.TotalSeason)
		}
		if got.TotalEpisode != 24 {
			t.Fatalf("期望总集数 24，实际 %d", got.TotalEpisode)
		}
		if len(got.RemappedSeasonEpisodes) != 2 {
			t.Fatalf("RemappedSeasonEpisodes 缺失: %+v", got.RemappedSeasonEpisodes)
		}
	})
}
