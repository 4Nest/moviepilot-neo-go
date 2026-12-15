package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// upgradeMockCloudExec 实现 CloudProgressTransferExecutor 与 CloudOverwriteHelper，支持秒传命中与延迟秒传实传测试。
type upgradeMockCloudExec struct {
	mu           sync.Mutex
	rapidHit     bool
	uploadSeq    int
	uploadedPath []string
	deletedPaths []string
	deletedFIDs  []string
	statByPath   map[string]*chain.CloudFileStat
}

func (m *upgradeMockCloudExec) UploadToCloud(ctx context.Context, storageSlug, localPath, targetCloudPath string) (*chain.CloudUploadResult, error) {
	return m.UploadToCloudWithOptions(ctx, storageSlug, localPath, targetCloudPath, chain.CloudUploadOptions{})
}

func (m *upgradeMockCloudExec) UploadToCloudWithOptions(_ context.Context, _, _, targetCloudPath string, opts chain.CloudUploadOptions) (*chain.CloudUploadResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if opts.RapidOnly && !m.rapidHit {
		return &chain.CloudUploadResult{
			CloudPath:  targetCloudPath,
			FileSize:   1024,
			Rapid:      false,
			NeedUpload: true,
		}, nil
	}
	m.uploadSeq++
	fid := "fid_new_" + strings.TrimSpace(filepath.Base(targetCloudPath))
	pc := "pc_new_" + strings.TrimSpace(filepath.Base(targetCloudPath))
	m.uploadedPath = append(m.uploadedPath, targetCloudPath)
	return &chain.CloudUploadResult{
		RemoteFileID: fid,
		PickCode:     pc,
		CloudPath:    targetCloudPath,
		FileSize:     2048,
		Rapid:        opts.RapidOnly && m.rapidHit,
	}, nil
}

func (m *upgradeMockCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error { return nil }
func (m *upgradeMockCloudExec) MoveCloudFile(_ context.Context, _, fid, dir string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{RemoteFileID: fid, CloudPath: dir}, nil
}
func (m *upgradeMockCloudExec) StatCloudPath(_ context.Context, _, cloudPath string) (*chain.CloudFileStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statByPath != nil {
		if st, ok := m.statByPath[cloudPath]; ok {
			return st, nil
		}
	}
	return nil, os.ErrNotExist
}
func (m *upgradeMockCloudExec) DeleteCloudFile(_ context.Context, _, remoteFileID, cloudPath string, _ bool) error {
	m.mu.Lock()
	m.deletedFIDs = append(m.deletedFIDs, remoteFileID)
	m.deletedPaths = append(m.deletedPaths, cloudPath)
	m.mu.Unlock()
	return nil
}

func (m *upgradeMockCloudExec) snapshotDeleted() (fids []string, paths []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.deletedFIDs...), append([]string(nil), m.deletedPaths...)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type upgradeHarness struct {
	ctx        context.Context
	tmpDir     string
	rawDir     string
	strmRoot   string
	database   *db.DB
	subRepo    *chain.DBSubscribeRepository
	dlMgr      *downloader.MultiManager
	stubDL     *stubDownloaderDriver
	cloudExec  *upgradeMockCloudExec
	tc         *chain.TransferChain
	mediaChain *chain.MediaChain
	logBuf     *syncBuffer
	deps       transferJobDeps
}

func newUpgradeHarness(t *testing.T, rapidHit bool, uploadPolicy *domain.Cloud115UploadPolicy) *upgradeHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	rawDir := filepath.Join(tmpDir, "Raw")
	strmRoot := filepath.Join(tmpDir, "strm")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "upgrade.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 配置 Directories：/Raw -> u115:/media，关闭二级分类目录以保持路径直观可控
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"download_path":           rawDir,
			"library_storage":         "u115",
			"library_path":            "/media",
			"transfer_type":           "copy",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 设置带制作组后缀的 TV 重命名模板，确保 CR 版与字幕组新版产出异路径 .mkv/.strm
	if err := database.SetConfig(ctx, "Env:TV_RENAME_FORMAT",
		"{{title}} ({{year}})/Season 01/{{title}} - {{season_episode}} - {{videoFormat}} {{releaseGroup}}{{fileExt}}",
	); err != nil {
		t.Fatal(err)
	}

	subRepo := chain.NewDBSubscribeRepository(database)
	cloudExec := &upgradeMockCloudExec{rapidHit: rapidHit}
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local_lib"),
		CloudRoot: "/media",
		StrmRoot:  strmRoot,
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/api/v1/strm/redirect",
		Store:           database,
	})
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:           proj,
		LocalExec:           &localTransferExecutor{},
		CloudExec:           cloudExec,
		StrmWriter:          &strmWriterAdapter{writer: writer},
		StrmFollowSubtitles: func() bool { return true },
		StrmStore:           database,
		HistoryStore:        chain.NewDBTransferHistoryStore(database),
		Logger:              logger,
		UploadPolicy:        uploadPolicy,
	})
	t.Cleanup(tc.Close)

	gw := &offlineMetadataGateway{
		byTMDB: map[int]*domain.MediaInfo{
			209867: {
				TMDBID: 209867,
				Type:   domain.MediaTypeTV,
				Title:  "Frieren",
				Year:   "2023",
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, gw)

	dlMgr := downloader.NewMultiManager(nil)
	stubDL := &stubDownloaderDriver{name: "qb-main"}
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb-main",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, stubDL)

	deps := transferJobDeps{
		DB:               database,
		Downloader:       dlMgr,
		MediaChain:       mediaChain,
		TransferChain:    tc,
		SubscribeRepo:    subRepo,
		DefaultMediaRoot: proj.LocalRoot,
		Logger:           logger,
	}
	return &upgradeHarness{
		ctx:        ctx,
		tmpDir:     tmpDir,
		rawDir:     rawDir,
		strmRoot:   strmRoot,
		database:   database,
		subRepo:    subRepo,
		dlMgr:      dlMgr,
		stubDL:     stubDL,
		cloudExec:  cloudExec,
		tc:         tc,
		mediaChain: mediaChain,
		logBuf:     logBuf,
		deps:       deps,
	}
}

func (h *upgradeHarness) seedOldCR(t *testing.T, cloudPath, fileID, pickCode string, extraSubs []string) (int64, string) {
	t.Helper()
	relStr := strings.TrimPrefix(cloudPath, "/media/")
	strmPath := filepath.Join(h.strmRoot, filepath.FromSlash(strings.TrimSuffix(relStr, filepath.Ext(relStr))+".strm"))
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmPath, []byte("http://127.0.0.1:3801/redirect/"+pickCode+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldStem := strings.TrimSuffix(strmPath, ".strm")
	for _, sfx := range extraSubs {
		if err := os.WriteFile(oldStem+sfx, []byte("old-sub-"+sfx), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	destItemJSON, _ := json.Marshal(map[string]any{
		"storage": "u115",
		"path":    cloudPath,
		"fileid":  fileID,
		"size":    1024,
	})
	res, err := h.database.Exec(h.ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem,
			mode, type, title, year, tmdbid, seasons, episodes, download_hash, status, date
		) VALUES (?, 'local', ?, 'u115', ?, 'upload_115', '电视剧', 'Frieren', '2023', 209867, 'S01', 'E11', ?, ?, '2026-03-01 10:00:00')`,
		"/workflow/cr/Frieren.S01E11.CR.mkv", cloudPath, string(destItemJSON), "workflow_cr_hash_"+fileID, true,
	)
	if err != nil {
		t.Fatalf("写入工作流旧 CR 历史失败: %v", err)
	}
	histID, _ := res.LastInsertId()
	if err := h.database.UpsertStrmRecord(h.ctx, &domain.StrmRecord{
		StrmPath:      strmPath,
		MediaRelPath:  relStr,
		StorageSlug:   "u115",
		RemoteFileID:  fileID,
		PickCode:      pickCode,
		CloudPath:     cloudPath,
		FileSize:      1024,
		Source:        "workflow",
		TransferID:    &histID,
		CloudUploaded: true,
	}); err != nil {
		t.Fatalf("写入旧 CR strm_record 失败: %v", err)
	}
	return histID, strmPath
}

func (h *upgradeHarness) prepareSubgroupTorrent(t *testing.T, subID int64, torHash, folderName, videoName, subName string) (string, string) {
	t.Helper()
	torDir := filepath.Join(h.rawDir, folderName)
	if err := os.MkdirAll(torDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(torDir, videoName)
	if err := os.WriteFile(videoPath, []byte("subgroup-video-payload-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	subPath := ""
	if subName != "" {
		subPath = filepath.Join(torDir, subName)
		if err := os.WriteFile(subPath, []byte("subgroup-zh-ass-payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.database.Exec(h.ctx, `
		INSERT INTO downloadhistory (
			path, type, title, year, tmdbid, seasons, episodes,
			downloader, download_hash, torrent_name, subscribe_id, date
		) VALUES (?, '电视剧', 'Frieren', '2023', 209867, 'S01', 'E11', 'qb-main', ?, ?, ?, '2026-03-02 10:00:00')`,
		torDir, torHash, videoName, subID,
	); err != nil {
		t.Fatalf("写入 downloadhistory 失败: %v", err)
	}
	h.stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        torHash,
			Name:        folderName,
			Progress:    100,
			IsCompleted: true,
			SavePath:    h.rawDir,
			ContentPath: torDir,
			Tags:        []string{"MoviePilot"},
			AddedOn:     time.Now().Add(-5 * time.Minute).Unix(),
		},
	}
	return videoPath, subPath
}

// 场景 1：工作流先入库 CR -> 订阅开启 BestVersion + ReplaceOldOnUpgrade 后字幕组新版整理入库 ->
// 自动清理旧 CR 云端文件、旧 .strm、旧同前缀字幕，同时保留新版伴生字幕、邻集、本地保种源文件与旧历史记录。
func TestUpgradeReplaceOld_WorkflowCRReplacedBySubgroup(t *testing.T) {
	h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
		NonRapidStrategy:   domain.NonRapidDirect,
		CheckInstantUpload: true,
	})

	// 1. 构造工作流先入库的旧 CR（含 .strm + .zh.ass + .sc.srt）以及同目录邻集 E12 + 连集包记录
	crCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
	crHistID, crStrm := h.seedOldCR(t, crCloud, "fid_cr_e11", "pc_cr_e11", []string{".zh.ass", ".sc.srt"})
	oldSubZH := strings.TrimSuffix(crStrm, ".strm") + ".zh.ass"
	oldSubSC := strings.TrimSuffix(crStrm, ".strm") + ".sc.srt"

	// 放置同目录邻集 E12 的 .strm 与字幕，确保绝不误删
	e12Strm := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E12 - 1080p CR.strm")
	e12Sub := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E12 - 1080p CR.zh.ass")
	_ = os.WriteFile(e12Strm, []byte("e12-strm"), 0o644)
	_ = os.WriteFile(e12Sub, []byte("e12-sub"), 0o644)

	// 额外插入一条连集包 E01-E12 历史记录，确保单集洗版绝不误删连集包
	packCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E01-E12 - 1080p Pack.mkv"
	_, _ = h.database.Exec(h.ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem,
			mode, type, title, year, tmdbid, seasons, episodes, status, date
		) VALUES ('/raw/pack.mkv', 'local', ?, 'u115', '{"fileid":"fid_pack_all"}', 'upload_115', '电视剧', 'Frieren', '2023', 209867, 'S01', 'E01-E12', ?, '2026-03-01 09:00:00')`,
		packCloud, true,
	)

	// 2. 创建开启洗版+自动替旧的订阅
	subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:                "Frieren",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		TotalEpisode:        28,
		State:               chain.SubscribeStateRunning,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. 字幕组新版种子下载完成（含新版外挂字幕），运行自动整理
	newVideoSrc, newSubSrc := h.prepareSubgroupTorrent(
		t, subID,
		"subgrouphash1111111111111111111111111111",
		"Frieren.S01E11.SubGroup",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.mkv",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.zh.ass",
	)
	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("runTransferJob 失败: %v", err)
	}

	// 4. 断言旧 CR 云端文件被精准清理，且未触碰连集包
	delFIDs, delPaths := h.cloudExec.snapshotDeleted()
	if len(delFIDs) != 1 || delFIDs[0] != "fid_cr_e11" || delPaths[0] != crCloud {
		t.Fatalf("期望仅清理旧 CR 云端文件 fid_cr_e11，实际 fids=%v paths=%v", delFIDs, delPaths)
	}
	// 旧 .strm 与旧同前缀字幕均已清理
	for _, removed := range []string{crStrm, oldSubZH, oldSubSC} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("旧文件应已清理(%s)，err=%v", removed, err)
		}
	}
	// 新 .strm、新伴生字幕、邻集 E12、保种源文件全部完好保留
	newStrm := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E11 - 1080p SubGroup.strm")
	newStrmSub := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E11 - 1080p SubGroup.zh.ass")
	for _, keep := range []string{newStrm, newStrmSub, e12Strm, e12Sub, newVideoSrc, newSubSrc} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("文件应完好保留(%s): %v", keep, err)
		}
	}
	// 旧 CR transferhistory 记录必须保留（严禁塞进 ReplaceLogIDs）
	var oldHistExists int
	if err := h.database.QueryRow(h.ctx, `SELECT COUNT(*) FROM transferhistory WHERE id = ?`, crHistID).Scan(&oldHistExists); err != nil || oldHistExists != 1 {
		t.Fatalf("旧 CR transferhistory(id=%d) 应保留以供审计追溯，实际 count=%d err=%v", crHistID, oldHistExists, err)
	}
	// 审计日志校验
	logs := h.logBuf.String()
	for _, want := range []string{
		"洗版替旧已清理旧 115 目标",
		"洗版替旧已清理旧 STRM",
		"洗版替旧已清理 2 个旧伴生字幕",
		"reason=upgrade",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("审计日志缺少 %q，实际日志：\n%s", want, logs)
		}
	}
}

// 场景 2：延迟秒传等待期间（waiting_rapid）旧 CR 完好无损，待 ForceUploadNow 实传落盘完成后才自动清理旧 CR。
func TestUpgradeReplaceOld_DelayRapidWaitsUntilUploadFinalized(t *testing.T) {
	h := newUpgradeHarness(t, false, &domain.Cloud115UploadPolicy{
		NonRapidStrategy:     domain.NonRapidDelayThenUpload,
		DelayUploadSeconds:   600,
		InstantCheckCount:    3,
		InstantCheckInterval: 300,
		SmallFileThresholdMB: 0,
		CheckInstantUpload:   true,
	})

	crCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
	crHistID, crStrm := h.seedOldCR(t, crCloud, "fid_cr_delay", "pc_cr_delay", []string{".zh.ass"})
	oldSubZH := strings.TrimSuffix(crStrm, ".strm") + ".zh.ass"

	subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:                "Frieren",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		TotalEpisode:        28,
		State:               chain.SubscribeStateRunning,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	newVideoSrc, newSubSrc := h.prepareSubgroupTorrent(
		t, subID,
		"delayhash2222222222222222222222222222222",
		"Frieren.S01E11.DelaySub",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.mkv",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.zh.ass",
	)

	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("runTransferJob 失败: %v", err)
	}

	// 等待任务进入 waiting_rapid 状态
	var queueKey string
	waitUntil(t, 3*time.Second, "任务进入 waiting_rapid 状态", func() bool {
		for _, at := range h.tc.ActiveTasks() {
			if at.State == "waiting_rapid" {
				queueKey = at.Key
				return true
			}
		}
		return false
	})

	// 关键护栏：延迟等待期间旧 CR 必须丝毫无损！
	if fids, _ := h.cloudExec.snapshotDeleted(); len(fids) != 0 {
		t.Fatalf("waiting_rapid 期间绝不能删除旧 115 文件，实际=%v", fids)
	}
	if _, err := os.Stat(crStrm); err != nil {
		t.Fatalf("waiting_rapid 期间旧 STRM 必须完好存在: %v", err)
	}
	if _, err := os.Stat(oldSubZH); err != nil {
		t.Fatalf("waiting_rapid 期间旧伴生字幕必须完好存在: %v", err)
	}

	// 唤醒 ForceUploadNow 立即实传落盘
	if ok := h.tc.ForceUploadNow(queueKey); !ok {
		t.Fatalf("ForceUploadNow(%s) 返回 false", queueKey)
	}

	// 等待后台实传与 finalizeCloud115Upload 彻底结束
	waitUntil(t, 5*time.Second, "后台实传完成并移出活跃队列", func() bool {
		return len(h.tc.ActiveTasks()) == 0
	})

	// 此时旧 CR 云端文件、旧 .strm、旧同前缀字幕应已被自动清理
	delFIDs, _ := h.cloudExec.snapshotDeleted()
	if len(delFIDs) != 1 || delFIDs[0] != "fid_cr_delay" {
		t.Fatalf("实传落盘完成后应自动清理旧 CR fid_cr_delay，实际=%v", delFIDs)
	}
	if _, err := os.Stat(crStrm); !os.IsNotExist(err) {
		t.Fatalf("实传落盘完成后旧 STRM 应已清理")
	}
	if _, err := os.Stat(oldSubZH); !os.IsNotExist(err) {
		t.Fatalf("实传落盘完成后旧伴生字幕应已清理")
	}
	// 新版 STRM/字幕、保种源文件与旧历史记录均应保留
	newStrm := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E11 - 1080p SubGroup.strm")
	newStrmSub := filepath.Join(filepath.Dir(crStrm), "Frieren - S01E11 - 1080p SubGroup.zh.ass")
	for _, keep := range []string{newStrm, newStrmSub, newVideoSrc, newSubSrc} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("文件应完好保留(%s): %v", keep, err)
		}
	}
	var oldHistExists int
	if err := h.database.QueryRow(h.ctx, `SELECT COUNT(*) FROM transferhistory WHERE id = ?`, crHistID).Scan(&oldHistExists); err != nil || oldHistExists != 1 {
		t.Fatalf("旧 CR 历史记录应保留，实际=%d", oldHistExists)
	}
}

// 场景 3：未开启 ReplaceOldOnUpgrade 时绝不删旧文件。
func TestUpgradeReplaceOld_DisabledNeverDeletesOld(t *testing.T) {
	h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
		NonRapidStrategy:   domain.NonRapidDirect,
		CheckInstantUpload: true,
	})

	crCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
	_, crStrm := h.seedOldCR(t, crCloud, "fid_cr_keep", "pc_cr_keep", []string{".zh.ass"})
	oldSubZH := strings.TrimSuffix(crStrm, ".strm") + ".zh.ass"

	subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:                "Frieren",
		Year:                "2023",
		Type:                domain.MediaTypeTV,
		TMDBID:              209867,
		Season:              1,
		TotalEpisode:        28,
		State:               chain.SubscribeStateRunning,
		BestVersion:         true,
		ReplaceOldOnUpgrade: false, // 关闭自动替旧
	})
	if err != nil {
		t.Fatal(err)
	}
	h.prepareSubgroupTorrent(
		t, subID,
		"keepoldhash33333333333333333333333333333",
		"Frieren.S01E11.KeepOld",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.mkv",
		"Frieren.S01E11.1080p.WEB-DL-SubGroup.zh.ass",
	)
	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("runTransferJob 失败: %v", err)
	}

	if fids, _ := h.cloudExec.snapshotDeleted(); len(fids) != 0 {
		t.Fatalf("未开启 ReplaceOldOnUpgrade 时绝不能删除任何旧云端文件，实际=%v", fids)
	}
	if _, err := os.Stat(crStrm); err != nil {
		t.Fatalf("旧 STRM 应完好保留: %v", err)
	}
	if _, err := os.Stat(oldSubZH); err != nil {
		t.Fatalf("旧伴生字幕应完好保留: %v", err)
	}
}

// 场景 4：多版本订阅（2 个启用版本）绝不跨版本互删。
func TestUpgradeReplaceOld_MultiVersionNeverCrossDeletes(t *testing.T) {
	t.Run("仅清理同版本旧路径绝不碰另一版本", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})

		// 同时存在 v1(1080p CR) 与 v2(2160p 4K) 两个版本的旧入库记录
		v1OldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
		v2OldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 2160p 4KGroup.mkv"
		_, v1OldStrm := h.seedOldCR(t, v1OldCloud, "fid_v1_old", "pc_v1_old", []string{".zh.ass"})
		_, v2OldStrm := h.seedOldCR(t, v2OldCloud, "fid_v2_keep", "pc_v2_keep", []string{".zh.ass"})
		v2OldSub := strings.TrimSuffix(v2OldStrm, ".strm") + ".zh.ass"

		enabled := true
		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:                "Frieren",
			Year:                "2023",
			Type:                domain.MediaTypeTV,
			TMDBID:              209867,
			Season:              1,
			TotalEpisode:        28,
			State:               chain.SubscribeStateRunning,
			BestVersion:         true,
			ReplaceOldOnUpgrade: true,
			VersionRules: []chain.VersionRule{
				{VersionID: "v1-1080p", Name: "1080p", Enabled: &enabled, BestVersion: true},
				{VersionID: "v2-4k", Name: "4K", Enabled: &enabled, BestVersion: true},
			},
			VersionProgress: map[string]chain.VersionProgress{
				"v1-1080p": {
					ExistingRelPaths: map[int]string{
						11: "Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv",
					},
				},
				"v2-4k": {
					ExistingRelPaths: map[int]string{
						11: "Frieren (2023)/Season 01/Frieren - S01E11 - 2160p 4KGroup.mkv",
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 构造绑定 v1-1080p 的在途租约
		sc := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: h.subRepo})
		torHash := "multiverhash4444444444444444444444444444"
		sc.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 11, VersionID: "v1-1080p"},
			TMDBID:       209867,
			DownloadHash: torHash,
			Downloader:   "qb-main",
		})
		h.deps.SubscribeChain = sc

		h.prepareSubgroupTorrent(
			t, subID, torHash,
			"Frieren.S01E11.V1Upgrade",
			"Frieren.S01E11.1080p.WEB-DL-SubGroup.mkv",
			"Frieren.S01E11.1080p.WEB-DL-SubGroup.zh.ass",
		)
		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}

		// 断言只清理 v1 旧目标，绝对不能删 v2 的 4K 旧目标与旧 STRM/字幕
		delFIDs, _ := h.cloudExec.snapshotDeleted()
		if len(delFIDs) != 1 || delFIDs[0] != "fid_v1_old" {
			t.Fatalf("多版本洗版应仅清理同版本 fid_v1_old，绝不跨版本删除，实际=%v", delFIDs)
		}
		if _, err := os.Stat(v1OldStrm); !os.IsNotExist(err) {
			t.Fatalf("同版本 v1 旧 STRM 应已清理")
		}
		if _, err := os.Stat(v2OldStrm); err != nil {
			t.Fatalf("另一版本 v2 旧 STRM 绝不能被误删: %v", err)
		}
		if _, err := os.Stat(v2OldSub); err != nil {
			t.Fatalf("另一版本 v2 旧字幕绝不能被误删: %v", err)
		}
	})

	t.Run("无法确定同版本旧路径时跳过替旧宁可多留不误删", func(t *testing.T) {
		h := newUpgradeHarness(t, true, &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
		})

		v1OldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 1080p CR.mkv"
		v2OldCloud := "/media/Frieren (2023)/Season 01/Frieren - S01E11 - 2160p 4KGroup.mkv"
		_, v1OldStrm := h.seedOldCR(t, v1OldCloud, "fid_v1_keep", "pc_v1_keep", nil)
		_, v2OldStrm := h.seedOldCR(t, v2OldCloud, "fid_v2_keep", "pc_v2_keep", nil)

		enabled := true
		subID, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
			Name:                "Frieren",
			Year:                "2023",
			Type:                domain.MediaTypeTV,
			TMDBID:              209867,
			Season:              1,
			TotalEpisode:        28,
			State:               chain.SubscribeStateRunning,
			BestVersion:         true,
			ReplaceOldOnUpgrade: true,
			VersionRules: []chain.VersionRule{
				{VersionID: "v1-1080p", Name: "1080p", Enabled: &enabled, BestVersion: true},
				{VersionID: "v2-4k", Name: "4K", Enabled: &enabled, BestVersion: true},
			},
			// 未记录 VersionProgress / 无 versionID
		})
		if err != nil {
			t.Fatal(err)
		}

		h.prepareSubgroupTorrent(
			t, subID,
			"multiverhash5555555555555555555555555555",
			"Frieren.S01E11.UnknownVer",
			"Frieren.S01E11.1080p.WEB-DL-SubGroup.mkv",
			"",
		)
		if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
			t.Fatalf("runTransferJob 失败: %v", err)
		}

		if fids, _ := h.cloudExec.snapshotDeleted(); len(fids) != 0 {
			t.Fatalf("多版本无法确定同版本旧路径时必须跳过替旧，实际删除=%v", fids)
		}
		if _, err := os.Stat(v1OldStrm); err != nil {
			t.Fatalf("v1 旧 STRM 不应被误删: %v", err)
		}
		if _, err := os.Stat(v2OldStrm); err != nil {
			t.Fatalf("v2 旧 STRM 不应被误删: %v", err)
		}
	})
}
