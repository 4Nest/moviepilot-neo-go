package main

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestDefaultTVRenameFormatHasVariant(t *testing.T) {
	mgr := config.NewManager(nil, nil)
	got := mgr.GetString(context.Background(), "TV_RENAME_FORMAT", "")
	if !strings.Contains(got, "variant") {
		t.Fatalf("默认 TV_RENAME_FORMAT 必须包含 variant 占位符: %q", got)
	}
}

func TestCollectUpgradeReplaceOldTargetsIsolatesContentVariant(t *testing.T) {
	h := newUpgradeHarness(t, true, nil)
	sub := &chain.SubscribeRecord{
		ID:                  1,
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Name:                "Frieren",
		Season:              1,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
	}
	media := &domain.MediaInfo{TMDBID: 209867, Type: domain.MediaTypeTV, Title: "Frieren", Year: "2023"}
	dirRule := resolvedDirectoryPolicy{DestStorage: "u115", DestRoot: "/media", Mode: chain.TransferModeLocalUpload115}

	// 预先落库正片 S01E11 和 Pure S01E11（seedOldCR 写入固定季集 S01/E11）
	mainCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
	pureCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p [Pure].mkv"
	h.seedOldCR(t, mainCloud, "fid_main", "pc_main", nil)
	h.seedOldCR(t, pureCloud, "fid_pure", "pc_pure", nil)

	s1, e11 := 1, 11
	// 1. Plus 衍生变体入库：不可删正片，也不可删 Pure
	plusRel, _ := domain.NewMediaRelPath("Frieren (2023)/Season 01/Frieren - S01E11 - 1080p [Plus].mkv")
	plusPM := &domain.ParsedMedia{Title: "Frieren", BeginSeason: &s1, BeginEpisode: &e11, ContentVariant: domain.ContentVariant("Plus")}
	if got := collectUpgradeReplaceOldTargets(h.ctx, h.deps, sub, media, plusPM, dirRule, plusRel, "/raw/plus.mkv", 1, []int{11}, "", 1, false, false, false, false); len(got) != 0 {
		t.Fatalf("Plus 变体入库不应删除正片或 Pure，实际=%+v", got)
	}

	// 2. Pure 衍生变体升级：仅能删旧 Pure，绝不可删正片
	pureNewRel, _ := domain.NewMediaRelPath("Frieren (2023)/Season 01/Frieren - S01E11 - 2160p [Pure].mkv")
	purePM := &domain.ParsedMedia{Title: "Frieren", BeginSeason: &s1, BeginEpisode: &e11, ContentVariant: domain.ContentVariant("Pure")}
	gotPure := collectUpgradeReplaceOldTargets(h.ctx, h.deps, sub, media, purePM, dirRule, pureNewRel, "/raw/pure2160.mkv", 1, []int{11}, "", 1, false, false, false, false)
	if len(gotPure) != 1 || gotPure[0].RemoteFileID != "fid_pure" {
		t.Fatalf("Pure 升级应仅替换旧 Pure(fid_pure)，实际=%+v", gotPure)
	}

	// 3. 正片洗版升级：仅能删旧正片，绝不可删 Pure
	mainNewRel, _ := domain.NewMediaRelPath("Frieren (2023)/Season 01/Frieren - S01E11 - 2160p Sub.mkv")
	mainPM := &domain.ParsedMedia{Title: "Frieren", BeginSeason: &s1, BeginEpisode: &e11}
	gotMain := collectUpgradeReplaceOldTargets(h.ctx, h.deps, sub, media, mainPM, dirRule, mainNewRel, "/raw/main2160.mkv", 1, []int{11}, "", 1, false, false, false, false)
	if len(gotMain) != 1 || gotMain[0].RemoteFileID != "fid_main" {
		t.Fatalf("正片升级应仅替换旧正片(fid_main)，实际=%+v", gotMain)
	}

	// 4. 多版本分支：ExistingRelPaths 里存的是正片，Pure 变体入库绝不可误删
	subMV := *sub
	subMV.VersionRules = []chain.VersionRule{
		{VersionID: "v1", Enabled: ptrBool(true)},
		{VersionID: "v2", Enabled: ptrBool(true)},
	}
	subMV.VersionProgress = map[string]chain.VersionProgress{
		"v1": {ExistingRelPaths: map[int]string{11: "Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"}},
	}
	if got := collectUpgradeReplaceOldTargets(h.ctx, h.deps, &subMV, media, purePM, dirRule, pureNewRel, "/raw/pure2160.mkv", 1, []int{11}, "v1", 1, false, false, false, false); len(got) != 0 {
		t.Fatalf("多版本分支 Pure 变体不应删除正片 ExistingRelPaths，实际=%+v", got)
	}
}

func TestEnrichParsedFromTorrentNameCopiesContentVariant(t *testing.T) {
	dst := &domain.ParsedMedia{Title: "Show"}
	src := &domain.ParsedMedia{Title: "Show", ContentVariant: domain.ContentVariant("Pure")}

	// 多文件非裸名：不盲目污染单集
	enrichParsedFromTorrentName(dst, src, false, false)
	if dst.ContentVariant != "" {
		t.Fatalf("多文件非裸名不应盲拷 ContentVariant，实际=%q", dst.ContentVariant)
	}
	// 单文件：必须回填
	enrichParsedFromTorrentName(dst, src, false, true)
	if dst.ContentVariant != domain.ContentVariant("Pure") {
		t.Fatalf("单文件应回填 ContentVariant=Pure，实际=%q", dst.ContentVariant)
	}
	// 裸名/sim_ 文件：必须回填
	dstBare := &domain.ParsedMedia{Title: "sim_001"}
	enrichParsedFromTorrentName(dstBare, src, true, false)
	if dstBare.ContentVariant != domain.ContentVariant("Pure") {
		t.Fatalf("裸名文件应回填 ContentVariant=Pure，实际=%q", dstBare.ContentVariant)
	}
}

func TestTransferPublishFailureCarriesContentVariant(t *testing.T) {
	bus := eventbus.New(4)
	defer bus.Close()
	gotCh := make(chan chain.TransferFailedEventPayload, 1)
	unsub := bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, ev domain.Event) {
		if p, ok := ev.Payload.(chain.TransferFailedEventPayload); ok {
			gotCh <- p
		}
	})
	defer unsub()

	tc := chain.NewTransferChain(chain.TransferChainDeps{Events: bus})
	defer tc.Close()
	tc.RecordBlockedFailure(context.Background(), chain.TransferTask{
		SrcPath: "/dl/Show.S01E02.Pure.mkv",
		Parsed:  &domain.ParsedMedia{ContentVariant: domain.ContentVariant("Pure")},
		Season:  1,
		Episodes: []int{2},
	}, "test blocked")

	select {
	case p := <-gotCh:
		if p.ContentVariant != domain.ContentVariant("Pure") {
			t.Fatalf("失败事件未透传 ContentVariant=Pure，实际=%q", p.ContentVariant)
		}
	default:
		// 等待异步总线投递
		_ = bus.WaitIdle(context.Background())
		select {
		case p := <-gotCh:
			if p.ContentVariant != domain.ContentVariant("Pure") {
				t.Fatalf("失败事件未透传 ContentVariant=Pure，实际=%q", p.ContentVariant)
			}
		default:
			t.Fatalf("未收到 EventTransferFailed")
		}
	}

	// 验证辅助函数 detectHistoryRowVariant 能从 src 兜底识别
	vm := metainfo.GetContentVariantMatcher(nil)
	if v := detectHistoryRowVariant(vm, "/media/Show/Season 01/Show - S01E02.mkv", "/dl/Show.S01E02.加更版.1080p.mkv"); v != "Plus" {
		t.Fatalf("detectHistoryRowVariant 期望 Plus，实际=%q", v)
	}

	// 验证 detectEpisodeTailVariant 仅看 SxxExx 锚点及之后尾段，剧名含变体词绝不误伤
	if v := detectEpisodeTailVariant(vm, "/media/奔跑吧 纯享版/Season 01/奔跑吧 纯享版 - S01E02.mkv"); v != "" {
		t.Fatalf("剧名自带纯享版正片不应被判为变体，实际=%q", v)
	}
	if v := detectEpisodeTailVariant(vm, "/media/奔跑吧 纯享版/Season 01/奔跑吧 纯享版 - S01E02 [Pure].mkv"); v != "Pure" {
		t.Fatalf("尾段含 [Pure] 应被判为 Pure，实际=%q", v)
	}
	if v := detectEpisodeTailVariant(vm, "/media/Show/Pure.mkv"); v != "" {
		t.Fatalf("无季集锚点文件不应被判为变体，实际=%q", v)
	}
	customVM := metainfo.GetContentVariantMatcher([]string{`自定义幕后 => BTS`})
	if v := detectEpisodeTailVariant(customVM, "/media/奔跑吧/Season 01/奔跑吧 - S01E02 - 1080p [自定义幕后].mkv"); v != "BTS" {
		t.Fatalf("自定义规则尾段应识别为 BTS，实际=%q", v)
	}
}

func ptrBool(b bool) *bool { return &b }
