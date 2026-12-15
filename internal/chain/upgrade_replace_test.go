package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestDBSubscribeRepository_ReplaceOldOnUpgradeNoteRoundTrip(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sub.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:                "葬送的芙莉莲",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		State:               SubscribeStateRunning,
		BestVersion:         true,
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
		UserNote:            "优先字幕组内嵌双语",
	})
	if err != nil || subID <= 0 {
		t.Fatalf("创建订阅失败: id=%d err=%v", subID, err)
	}

	got, err := repo.GetSubscribe(ctx, subID)
	if err != nil || got == nil {
		t.Fatalf("回读订阅失败: %v", err)
	}
	if !got.ReplaceOldOnUpgrade || !got.BestVersion || !got.HoldForBestVersion {
		t.Fatalf("回读开关丢失: ReplaceOldOnUpgrade=%v BestVersion=%v Hold=%v", got.ReplaceOldOnUpgrade, got.BestVersion, got.HoldForBestVersion)
	}
	if got.UserNote != "优先字幕组内嵌双语" {
		t.Fatalf("UserNote 不应丢失，实际=%q", got.UserNote)
	}

	// 校验底层 subscribe.note 列 JSON 零 DDL 持久化
	var rawNote string
	if err := database.QueryRow(ctx, `SELECT note FROM subscribe WHERE id = ?`, subID).Scan(&rawNote); err != nil {
		t.Fatalf("读取 subscribe.note 失败: %v", err)
	}
	var noteMap map[string]any
	if err := json.Unmarshal([]byte(rawNote), &noteMap); err != nil {
		t.Fatalf("解析 subscribe.note JSON 失败: %v (raw=%s)", err, rawNote)
	}
	if v, ok := noteMap["replace_old_on_upgrade"].(bool); !ok || !v {
		t.Fatalf("subscribe.note 缺少 replace_old_on_upgrade=true: %v", noteMap)
	}

	// 关闭开关并 SaveSubscribe 往返验证
	got.ReplaceOldOnUpgrade = false
	if err := repo.SaveSubscribe(ctx, got); err != nil {
		t.Fatalf("保存订阅失败: %v", err)
	}
	got2, err := repo.GetSubscribe(ctx, subID)
	if err != nil || got2 == nil {
		t.Fatalf("再次回读失败: %v", err)
	}
	if got2.ReplaceOldOnUpgrade {
		t.Fatalf("关闭 ReplaceOldOnUpgrade 后应为 false")
	}

	// 验证分类规则预设与 AddSubscribe 自动填充 ReplaceOldOnUpgrade
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo: repo,
		CategoryRules: []SubscribeCategoryRule{
			{
				ID:                  "anime_rule",
				Type:                "电视剧",
				Categories:          []string{"日番"},
				BestVersion:         true,
				HoldForBest:         true,
				ReplaceOldOnUpgrade: true,
			},
		},
	})
	preset := sc.BuildSubscribeFormPreset(ctx, &domain.MediaInfo{
		Title:    "迷宫饭",
		Type:     domain.MediaTypeTV,
		Category: "日番",
	}, 1)
	if !preset.ReplaceOldOnUpgrade || !preset.BestVersion {
		t.Fatalf("BuildSubscribeFormPreset 应填充 ReplaceOldOnUpgrade=true，实际=%+v", preset)
	}
	autoSub := &SubscribeRecord{
		Name:          "迷宫饭",
		Year:          "2024",
		Type:          domain.MediaTypeTV,
		TMDBID:        222001,
		Season:        1,
		MediaCategory: "日番",
	}
	autoID, err := sc.AddSubscribe(ctx, autoSub, true, false)
	if err != nil || autoID <= 0 {
		t.Fatalf("AddSubscribe 失败: %v", err)
	}
	autoGot, err := repo.GetSubscribe(ctx, autoID)
	if err != nil || autoGot == nil || !autoGot.ReplaceOldOnUpgrade {
		t.Fatalf("AddSubscribe 应自动套用分类规则 ReplaceOldOnUpgrade=true，实际=%+v err=%v", autoGot, err)
	}
}

func TestUpgradeCleanupCompanionSubtitlesAndAuditLog(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	strmDir := filepath.Join(tmpDir, "strm", "日番", "葬送的芙莉莲 (2023)", "Season 01")
	if err := os.MkdirAll(strmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawDir := filepath.Join(tmpDir, "raw")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 故意制造旧前缀是新文件名前缀的边界情况（Show - S01E11 vs Show - S01E11.SubGroup）
	oldStrm := filepath.Join(strmDir, "Frieren - S01E11.strm")
	oldSubZH := filepath.Join(strmDir, "Frieren - S01E11.zh.ass")
	oldSubSC := filepath.Join(strmDir, "Frieren - S01E11.sc.srt")
	otherEpStrm := filepath.Join(strmDir, "Frieren - S01E12.strm")
	otherEpSub := filepath.Join(strmDir, "Frieren - S01E12.zh.ass")
	for p, content := range map[string]string{
		oldStrm:     "http://127.0.0.1/old\n",
		oldSubZH:    "old-zh-ass",
		oldSubSC:    "old-sc-srt",
		otherEpStrm: "http://127.0.0.1/e12\n",
		otherEpSub:  "e12-zh-ass",
	} {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 新版源文件与新版外挂字幕
	newSrc := filepath.Join(rawDir, "Frieren.S01E11.SubGroup.mkv")
	newSrcSub := filepath.Join(rawDir, "Frieren.S01E11.SubGroup.zh.ass")
	if err := os.WriteFile(newSrc, []byte("new-video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newSrcSub, []byte("new-sub-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloudExec := &reorgMockCloudExec{
		uploadRes: &CloudUploadResult{
			RemoteFileID: "fid_new_subgroup",
			PickCode:     "pc_new_subgroup",
			Rapid:        true,
			FileSize:     15,
		},
	}
	strmWriter := &realFileStrmWriter{}
	strmStore := newReorgMockStrmStore()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:  &reorgLocalExec{},
		CloudExec:  cloudExec,
		StrmWriter: strmWriter,
		StrmStore:  strmStore,
		Logger:     logger,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("日番/葬送的芙莉莲 (2023)/Season 01/Frieren - S01E11.SubGroup.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		Mode:        TransferModeLocalUpload115,
		SrcStorage:  "local",
		SrcPath:     newSrc,
		DestStorage: "u115",
		StorageSlug: "u115",
		SubscribeID: 88,
		Media: &domain.MediaInfo{
			Title:  "葬送的芙莉莲",
			Type:   domain.MediaTypeTV,
			TMDBID: 209867,
		},
		MediaRelPath: rel,
		CompanionFiles: []CompanionFile{
			{
				SrcPath:    newSrcSub,
				TargetName: "Frieren - S01E11.SubGroup.zh.ass",
			},
		},
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				LogID:        101,
				Dest:         "/media/日番/葬送的芙莉莲 (2023)/Season 01/Frieren - S01E11.mkv",
				DestStorage:  "u115",
				RemoteFileID: "fid_old_cr",
				CloudPath:    "/media/日番/葬送的芙莉莲 (2023)/Season 01/Frieren - S01E11.mkv",
				StrmPath:     oldStrm,
			},
		},
	})
	if err != nil || !out.Status {
		t.Fatalf("整理失败: err=%v out=%+v", err, out)
	}

	// 旧 115 文件、旧 STRM、旧同前缀字幕必须全部被删
	if len(cloudExec.deleteFIDs) != 1 || cloudExec.deleteFIDs[0] != "fid_old_cr" {
		t.Fatalf("应清理旧 115 fid_old_cr，实际=%v", cloudExec.deleteFIDs)
	}
	if _, err := os.Stat(oldStrm); !os.IsNotExist(err) {
		t.Fatalf("旧 STRM 应已删除: %s", oldStrm)
	}
	if _, err := os.Stat(oldSubZH); !os.IsNotExist(err) {
		t.Fatalf("旧同前缀字幕 .zh.ass 应已删除: %s", oldSubZH)
	}
	if _, err := os.Stat(oldSubSC); !os.IsNotExist(err) {
		t.Fatalf("旧同前缀字幕 .sc.srt 应已删除: %s", oldSubSC)
	}

	// 新 STRM、新伴生字幕（尽管含旧前缀！）、邻集 E12 及保种源文件必须完好保留
	newStrm := filepath.Join(strmDir, "Frieren - S01E11.SubGroup.strm")
	newSub := filepath.Join(strmDir, "Frieren - S01E11.SubGroup.zh.ass")
	for _, keep := range []string{newStrm, newSub, otherEpStrm, otherEpSub, newSrc, newSrcSub} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("受保护文件不应被误删(%s): %v", keep, err)
		}
	}

	// 校验洗版替旧审计日志
	logs := logBuf.String()
	for _, want := range []string{
		"洗版替旧已清理旧 115 目标",
		"洗版替旧已清理旧 STRM",
		"洗版替旧已清理 2 个旧伴生字幕",
		"reason=upgrade",
		"sub_id=88",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("审计日志缺少 %q，实际日志：\n%s", want, logs)
		}
	}
}

type realFileStrmWriter struct{}

func (w *realFileStrmWriter) WriteAtomicStrm(_ context.Context, strmPath string, rec *domain.StrmRecord) error {
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("http://127.0.0.1/"+rec.PickCode+"\n"), 0o644)
}

func (w *realFileStrmWriter) SafeDeleteStrm(_ context.Context, strmPath string) error {
	if err := os.Remove(strmPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
