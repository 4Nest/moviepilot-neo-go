package metainfo

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestRenameVariantIsolationAndFallback(t *testing.T) {
	s3 := 3
	e2 := 2
	media := &domain.MediaInfo{Title: "Singer", Year: "2026", TMDBID: 12345, Type: domain.MediaTypeTV}
	mainPM := &domain.ParsedMedia{
		Title: "Singer", BeginSeason: &s3, BeginEpisode: &e2, ResourcePix: "1080p",
	}
	purePM := &domain.ParsedMedia{
		Title: "Singer", BeginSeason: &s3, BeginEpisode: &e2, ResourcePix: "1080p",
		ContentVariant: domain.ContentVariant("Pure"),
	}
	plusPM := &domain.ParsedMedia{
		Title: "Singer", BeginSeason: &s3, BeginEpisode: &e2, ResourcePix: "1080p",
		ContentVariant: domain.ContentVariant("Plus"),
	}

	// 1. TVStandardFormat 必须包含 variant 占位并区分正片与变体
	if !strings.Contains(TVStandardFormat, "variant") {
		t.Fatalf("TVStandardFormat 缺少 variant 占位符: %s", TVStandardFormat)
	}
	mainOut, err := RenderRenamePath(TVStandardFormat, BuildRenameContext(mainPM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("渲染正片失败: %v", err)
	}
	pureOut, err := RenderRenamePath(TVStandardFormat, BuildRenameContext(purePM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("渲染 Pure 失败: %v", err)
	}
	if mainOut == pureOut || !strings.Contains(pureOut, "[Pure]") {
		t.Fatalf("TVStandardFormat 未区分正片与 Pure: main=%q pure=%q", mainOut, pureOut)
	}

	// 2. 不含 variant 的自定义模板也必须硬兜底自动追加 [Variant]
	customTpl := "{{title}} ({{year}})/Season {{season|zfill:2}}/{{title}} - {{season_episode}}{{fileExt}}"
	customMain, err := RenderRenamePath(customTpl, BuildRenameContext(mainPM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("自定义模板正片渲染失败: %v", err)
	}
	if strings.Contains(customMain, "[") {
		t.Fatalf("正片不应追加变体标签: %q", customMain)
	}
	customPlus, err := RenderRenamePath(customTpl, BuildRenameContext(plusPM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("自定义模板 Plus 渲染失败: %v", err)
	}
	wantPlus := "Singer (2026)/Season 03/Singer - S03E02 [Plus].mkv"
	if customPlus != wantPlus {
		t.Fatalf("自定义模板硬兜底异常: got=%q want=%q", customPlus, wantPlus)
	}

	// 3. TVLibraryFormat（已含 variant）不可重复追加
	libPure, err := RenderRenamePath(TVLibraryFormat, BuildRenameContext(purePM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("TVLibraryFormat 渲染失败: %v", err)
	}
	if strings.Count(libPure, "[Pure]") != 1 {
		t.Fatalf("已含 variant 模板重复追加了标签: %q", libPure)
	}

	// 4. variant 为 Main 时不可追加
	mainExplicitPM := &domain.ParsedMedia{
		Title: "Singer", BeginSeason: &s3, BeginEpisode: &e2,
		ContentVariant: domain.ContentVariant("Main"),
	}
	explicitOut, err := RenderRenamePath(customTpl, BuildRenameContext(mainExplicitPM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("Main 变体渲染失败: %v", err)
	}
	if strings.Contains(explicitOut, "[Main]") {
		t.Fatalf("Main 不应追加变体标签: %q", explicitOut)
	}

	// 5. 文件名 SxxExx 后尾段已含独立分隔变体 token（如 -Bonus）时不重复追加
	bonusPM := &domain.ParsedMedia{
		Title: "Show", BeginSeason: &s3, BeginEpisode: &e2,
		ResourcePix: "1080p", ReleaseGroupSource: "Bonus",
		ContentVariant: domain.ContentVariant("Bonus"),
	}
	bonusMedia := &domain.MediaInfo{Title: "Show", Year: "2026", Type: domain.MediaTypeTV}
	bonusTpl := "{{title}}/Season {{season|zfill:2}}/{{title}} - {{season_episode}} - {{videoFormat}}-{{releaseGroup}}{{fileExt}}"
	bonusOut, err := RenderRenamePath(bonusTpl, BuildRenameContext(bonusPM, bonusMedia, ".mkv"), "")
	if err != nil {
		t.Fatalf("Bonus 回归渲染失败: %v", err)
	}
	if !strings.HasSuffix(bonusOut, "-Bonus.mkv") {
		t.Fatalf("已含独立分隔 token '-Bonus' 不应重复追加 [Bonus]: got=%q", bonusOut)
	}

	// 6. 剧名自带变体词（Pure Love）时，SxxExx 后尾段无该词，仍需追加 [Pure]
	pureLoveMedia := &domain.MediaInfo{Title: "Pure Love", Year: "2026", Type: domain.MediaTypeTV}
	pureLovePM := &domain.ParsedMedia{
		Title: "Pure Love", BeginSeason: &s3, BeginEpisode: &e2,
		ContentVariant: domain.ContentVariant("Pure"),
	}
	pureLoveOut, err := RenderRenamePath(customTpl, BuildRenameContext(pureLovePM, pureLoveMedia, ".mkv"), "")
	if err != nil {
		t.Fatalf("Pure Love 变体渲染失败: %v", err)
	}
	if !strings.HasSuffix(pureLoveOut, "Pure Love - S03E02 [Pure].mkv") {
		t.Fatalf("剧名含变体词时仍需在尾段追加 [Pure]: got=%q", pureLoveOut)
	}

	// 7. 尾段仅为子串（Surplus）不可误阻断 Plus
	surplusTpl := "{{title}}/Season {{season|zfill:2}}/{{title}} - {{season_episode}} - Surplus{{fileExt}}"
	surplusOut, err := RenderRenamePath(surplusTpl, BuildRenameContext(plusPM, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("Surplus 变体渲染失败: %v", err)
	}
	if !strings.HasSuffix(surplusOut, " - Surplus [Plus].mkv") {
		t.Fatalf("子串 Surplus 不应阻断追加 [Plus]: got=%q", surplusOut)
	}
}
