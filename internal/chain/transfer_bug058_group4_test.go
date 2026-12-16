package chain

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type stubCloudCompFailExec struct {
	failCompanionID string
}

func (s *stubCloudCompFailExec) UploadToCloud(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: "main1", PickCode: "pc1", CloudPath: "/media/main.mkv"}, nil
}

func (s *stubCloudCompFailExec) RenameCloudFile(_ context.Context, _, remoteFileID, _ string) error {
	if remoteFileID == s.failCompanionID {
		return errors.New("mock companion rename failed")
	}
	return nil
}

func (s *stubCloudCompFailExec) MoveCloudFile(_ context.Context, _, remoteFileID, targetCloudDir string) (*CloudUploadResult, error) {
	if remoteFileID == s.failCompanionID {
		return nil, errors.New("mock companion move failed")
	}
	return &CloudUploadResult{
		RemoteFileID: remoteFileID,
		PickCode:     "pc_moved",
		CloudPath:    targetCloudDir + "/Fight Club (1999).mkv",
		FileSize:     1000,
	}, nil
}

type stubMemTransferHistory struct {
	records []*TransferHistoryRecord
}

func (m *stubMemTransferHistory) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	m.records = append(m.records, rec)
	return int64(len(m.records)), nil
}

// TestBug066_067_103_137_TransferChainHardening 验证整理链核心防线：
// - BUG-066：未知目标存储直接拒绝；
// - BUG-067：非法整理模式直接拒绝；
// - BUG-103：默认含 /TempStream 且继承 StagingPrefixesResolver 自定义中转前缀；
// - BUG-137：云端整理伴生字幕失败不得掩盖错误返回纯成功。
func TestBug066_067_103_137_TransferChainHardening(t *testing.T) {
	ctx := context.Background()
	hist := &stubMemTransferHistory{}
	tc := NewTransferChain(TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: t.TempDir(), CloudRoot: "/media", StrmRoot: t.TempDir()},
		PathMutex:    keylock.NewPathMutex(),
		CloudExec:    &stubCloudCompFailExec{failCompanionID: "sub-fail-1"},
		HistoryStore: hist,
		StagingPrefixesResolver: func() []string {
			return []string{"/CustomStaging", "/TempStream"}
		},
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电影/Fight Club (1999)/Fight Club (1999).mkv")
	if err != nil {
		t.Fatal(err)
	}

	// BUG-066：未知目标存储必须拒绝且不落库
	if _, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalCopy,
		SrcStorage:   "local",
		SrcPath:      "/downloads/a.mkv",
		DestStorage:  "bt3-unknown",
		MediaRelPath: rel,
	}); err == nil {
		t.Fatalf("BUG-066：未知目标存储 bt3-unknown 必须报错拒绝")
	}

	// BUG-067：非法整理模式必须拒绝
	if _, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferMode("bogus"),
		SrcStorage:   "local",
		SrcPath:      "/downloads/a.mkv",
		DestStorage:  "local",
		MediaRelPath: rel,
	}); err == nil {
		t.Fatalf("BUG-067：非法整理模式 bogus 必须报错拒绝")
	}

	// BUG-103：isStagingPath 默认应识别 /TempStream，且 TransferChain 自动继承自定义 StagingPrefixesResolver
	if !isStagingPath("/TempStream/2026/A.mkv", nil) {
		t.Fatalf("BUG-103：默认中转前缀应包含 /TempStream")
	}
	stagingRel, _ := domain.NewMediaRelPath("2026/A.mkv")
	if _, err := tc.Execute(ctx, TransferTask{
		Mode:            TransferModeCloud115Move,
		SrcStorage:      "u115",
		SrcPath:         "/BT/A.mkv",
		SrcRemoteFileID: "fid-a",
		DestStorage:     "u115",
		DestRoot:        "/CustomStaging",
		MediaRelPath:    stagingRel,
	}); err == nil || !strings.Contains(err.Error(), "中转") {
		t.Fatalf("BUG-103：整理链应继承自定义 /CustomStaging 中转目录拦截，实际 err=%v", err)
	}

	// BUG-137：主视频云端移动成功但伴生字幕失败，必须返回错误且 Status=false 并列明伴生失败
	oc, err := tc.Execute(ctx, TransferTask{
		Mode:            TransferModeCloud115Move,
		SrcStorage:      "u115",
		SrcPath:         "/BT/Fight.Club.1999.mkv",
		SrcRemoteFileID: "main-1",
		DestStorage:     "u115",
		MediaRelPath:    rel,
		CompanionFiles: []CompanionFile{
			{SrcPath: "/BT/Fight.Club.1999.zh.ass", RemoteFileID: "sub-fail-1", TargetName: "Fight Club (1999).zh.ass"},
		},
	})
	if err == nil {
		t.Fatalf("BUG-137：伴生字幕失败不得返回 err=nil")
	}
	if oc == nil || oc.Status || len(oc.CompanionErrors) == 0 {
		t.Fatalf("BUG-137：应返回 Status=false 且 CompanionErrors 列出失败字幕，实际 oc=%+v", oc)
	}
	if !strings.Contains(oc.CompanionErrors[0], "Fight Club (1999).zh.ass") {
		t.Fatalf("BUG-137：CompanionErrors 应包含失败伴生文件名，实际=%v", oc.CompanionErrors)
	}
}
