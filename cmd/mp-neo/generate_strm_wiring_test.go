package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestParseDirectoryEntryPolicy_GenerateStrmSwitch(t *testing.T) {
	polOff := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "gdrive",
		"library_path":    "/Aniup",
		"transfer_type":   "copy",
		"generate_strm":   false,
	}, "/media")
	if !polOff.SkipStrm {
		t.Fatalf("generate_strm=false 时 SkipStrm 必须为 true")
	}

	polDefault := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "gdrive",
		"library_path":    "/Aniup",
		"transfer_type":   "copy",
	}, "/media")
	if polDefault.SkipStrm {
		t.Fatalf("未显式配置 generate_strm 时默认 SkipStrm 必须为 false（向后兼容）")
	}

	polOn := parseDirectoryEntryPolicy(map[string]any{
		"storage":         "local",
		"download_path":   "/downloads",
		"library_storage": "u115",
		"library_path":    "/media",
		"transfer_type":   "copy",
		"generate_strm":   true,
	}, "/media")
	if polOn.SkipStrm {
		t.Fatalf("generate_strm=true 时 SkipStrm 必须为 false")
	}
}

type stubWiringCloudExec struct{}

func (s *stubWiringCloudExec) UploadToCloud(_ context.Context, _ string, _ string, cloudPath string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{
		RemoteFileID: "fid-wiring-1",
		PickCode:     "pc-wiring-1",
		CloudPath:    cloudPath,
		FileSize:     16,
	}, nil
}

func (s *stubWiringCloudExec) RenameCloudFile(_ context.Context, _ string, _ string, _ string) error {
	return nil
}

func (s *stubWiringCloudExec) MoveCloudFile(_ context.Context, _ string, remoteFileID, targetCloudDir string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{
		RemoteFileID: remoteFileID,
		PickCode:     "pc-wiring-1",
		CloudPath:    targetCloudDir + "/moved.mkv",
		FileSize:     16,
	}, nil
}

func TestCloudSuiteEnabledWiring_TransferChainLiveToggleAndPreserveExistingStrm(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "wiring.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	src1 := filepath.Join(tmpDir, "downloads", "Show.S01E01.mkv")
	src2 := filepath.Join(tmpDir, "downloads", "Show.S01E02.mkv")
	if err := os.MkdirAll(filepath.Dir(src1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src1, []byte("episode-1-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("episode-2-payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	defaultStrmRoot := filepath.Join(tmpDir, "config", "strm")
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/Aniup",
		StrmRoot:  defaultStrmRoot,
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           database,
	})
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:  proj,
		CloudExec:  &stubWiringCloudExec{},
		StrmWriter: &strmWriterAdapter{writer: writer},
		StrmPathResolverForStorage: func(storageSlug, cloudPath string, rel domain.MediaRelPath, p domain.PathProjector) string {
			curCfg := api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, "http://127.0.0.1:3801/redirect")
			return api.ResolveStrmPathForCloudForStorage(storageSlug, cloudPath, rel, curCfg, p)
		},
		CloudSuiteEnabled: func() bool {
			return api.IsCloudSuiteEnabled(context.Background(), database)
		},
		StrmStore:    database,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})

	// 1. 先关闭 CloudSuiteEnabled，验证整理不创建 defaultStrmRoot 目录、不写 .strm、不写 strm_record
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	rel1, err := domain.NewMediaRelPath("Show (2026)/Season 1/Show S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out1, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      src1,
		DestStorage:  "gdrive",
		StorageSlug:  "gdrive",
		MediaRelPath: rel1,
		Mode:         chain.TransferModeLocalUploadGDrive,
		SkipStrm:     false,
		FileSize:     17,
	})
	if err != nil {
		t.Fatalf("Execute (disabled) failed: %v", err)
	}
	if !out1.Status || out1.StrmPath != "" {
		t.Fatalf("关闭总开关后整理应成功且 outcome.StrmPath 为空，实际=%+v", out1)
	}
	if _, statErr := os.Stat(defaultStrmRoot); !os.IsNotExist(statErr) {
		t.Fatalf("关闭总开关后严禁创建默认 STRM 目录: %s", defaultStrmRoot)
	}
	if recs, _ := database.ListStrmByPathPrefix(ctx, defaultStrmRoot); len(recs) != 0 {
		t.Fatalf("关闭总开关后不应写入 strm_record，实际=%d", len(recs))
	}

	// 2. 热切换开启 CloudSuiteEnabled=true，实时恢复生成 .strm 与 strm_record
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, true); err != nil {
		t.Fatal(err)
	}
	rel2, err := domain.NewMediaRelPath("Show (2026)/Season 1/Show S01E02.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out2, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      src2,
		DestStorage:  "gdrive",
		StorageSlug:  "gdrive",
		MediaRelPath: rel2,
		Mode:         chain.TransferModeLocalUploadGDrive,
		SkipStrm:     false,
		FileSize:     17,
	})
	if err != nil {
		t.Fatalf("Execute (enabled) failed: %v", err)
	}
	if !out2.Status || out2.StrmPath == "" {
		t.Fatalf("热开启总开关后应实时生成 STRM，实际=%+v", out2)
	}
	if _, statErr := os.Stat(out2.StrmPath); statErr != nil {
		t.Fatalf("期望 .strm 文件存在: %v", statErr)
	}

	// 3. 再次关闭总开关，存量 .strm 与 strm_record 必须保留不被删除
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(out2.StrmPath); statErr != nil {
		t.Fatalf("关闭总开关不得删除存量 .strm 文件: %v", statErr)
	}
	if recs, _ := database.ListStrmByPathPrefix(ctx, defaultStrmRoot); len(recs) != 1 {
		t.Fatalf("关闭总开关不得删除存量 strm_record，期望 1 条，实际=%d", len(recs))
	}
}
