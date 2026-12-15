package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type tagRecordingDriver struct {
	*stubDownloaderDriver
	tagMu        sync.Mutex
	taggedHashes map[string][]string
}

func (d *tagRecordingDriver) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	d.tagMu.Lock()
	defer d.tagMu.Unlock()
	if d.taggedHashes == nil {
		d.taggedHashes = make(map[string][]string)
	}
	for _, h := range hashes {
		d.taggedHashes[h] = append(d.taggedHashes[h], tags...)
	}
	return nil
}

func (d *tagRecordingDriver) hasTag(hash, tag string) bool {
	d.tagMu.Lock()
	defer d.tagMu.Unlock()
	for _, t := range d.taggedHashes[hash] {
		if t == tag {
			return true
		}
	}
	return false
}

// TestCloudGuardAutoRetry_DeferDuringCooldownAndRecoverAutomatically 端到端验证：
// 1. 115 OpenAPI 风控冷却期间，新完成种子温和暂缓不撞接口、不写假失败历史、不贴「已整理」标签；
// 2. 冷却自然到期后，QoSScheduler 恢复唤醒回调自动触发 JobTransfer 立刻完成 115 秒传整理并贴「已整理」标签。
func TestCloudGuardAutoRetry_DeferDuringCooldownAndRecoverAutomatically(t *testing.T) {
	h := newUpgradeHarness(t, true, nil)
	recDL := &tagRecordingDriver{stubDownloaderDriver: h.stubDL}
	h.dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb-main",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, recDL)

	qos := cloud115.NewQoSScheduler("u115", 10, 10, 5*time.Second, nil, nil)
	defer qos.Close()
	qos.SetTransferGuardRecoverGrace(20 * time.Millisecond)
	h.deps.CloudGuardChecker = qos

	// 准备本地文件与下载器完成种子
	showDir := filepath.Join(h.rawDir, "PSYREN.S01.2026")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep8Path := filepath.Join(showDir, "Frieren.S01E08.1080p.CR.WEB-DL.H264.AAC-ADWeb.mkv")
	if err := os.WriteFile(ep8Path, []byte("psyren-s01e08-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	const torHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa08"
	if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
		Path:         ep8Path,
		Type:         string(domain.MediaTypeTV),
		Title:        "Frieren",
		Year:         "2023",
		TMDBID:       209867,
		Seasons:      "S01",
		Episodes:     "E08",
		TorrentName:  "Frieren.S01E08.1080p.CR.WEB-DL.H264.AAC-ADWeb",
		DownloadHash: torHash,
		Downloader:   "qb-main",
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	}); err != nil {
		t.Fatal(err)
	}
	h.stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        torHash,
			Name:        "Frieren.S01E08.1080p.CR.WEB-DL.H264.AAC-ADWeb.mkv",
			SavePath:    showDir,
			ContentPath: ep8Path,
			Progress:    100,
			State:       "uploading",
			IsCompleted: true,
			Tags:        []string{"MoviePilot"},
			AddedOn:     time.Now().Add(-5 * time.Minute).Unix(),
		},
	}

	// 挂载真实 Scheduler，绑定恢复回调自动触发 JobTransfer
	sched := scheduler.New(scheduler.Options{})
	doneCh := make(chan struct{}, 2)
	if err := sched.Register(scheduler.JobConfig{
		ID:   scheduler.JobTransfer,
		Name: "下载文件整理",
		Fn: func(ctx context.Context, report scheduler.ProgressReporter) error {
			err := runTransferJob(ctx, h.deps, report)
			select {
			case doneCh <- struct{}{}:
			default:
			}
			return err
		},
	}); err != nil {
		t.Fatal(err)
	}
	sched.Start()
	defer sched.Stop(context.Background())

	qos.SetOnTransferGuardRecovered(func(_ string) {
		_ = sched.RunNow(h.ctx, scheduler.JobTransfer)
	})

	// 1. 触发 115 OpenAPI 短冷却（120ms），此时手动跑一轮 JobTransfer -> 必须温和暂缓
	qos.CoolChannel("openapi", 120*time.Millisecond)
	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("冷却期间 runTransferJob 失败: %v", err)
	}
	h.cloudExec.mu.Lock()
	callsDuringGuard := h.cloudExec.uploadSeq
	h.cloudExec.mu.Unlock()
	if callsDuringGuard != 0 {
		t.Fatalf("115 风控冷却期间不应调用上传接口，实际调用 %d 次", callsDuringGuard)
	}
	histDuring, _, _ := h.database.ListTransferHistory(h.ctx, "Frieren", nil, 1, 20)
	if len(histDuring) != 0 {
		t.Fatalf("风控期温和暂缓不应写入假失败历史，实际 %d 条", len(histDuring))
	}
	if recDL.hasTag(torHash, "已整理") {
		t.Fatalf("暂缓期间不得提前贴「已整理」标签")
	}

	// 2. 等待冷却自然结束 -> 回调自动触发 JobTransfer 完成上传并贴「已整理」标签
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("风控冷却结束后未自动触发 JobTransfer")
	}

	h.cloudExec.mu.Lock()
	callsAfter := h.cloudExec.uploadSeq
	h.cloudExec.mu.Unlock()
	if callsAfter != 1 {
		t.Fatalf("风控结束后应自动完成 1 次上传，实际 %d 次", callsAfter)
	}
	histAfter, _, _ := h.database.ListTransferHistory(h.ctx, "", nil, 1, 20)
	if len(histAfter) != 1 || !histAfter[0].Status {
		t.Fatalf("风控恢复后应仅有 1 条成功整理历史，实际=%+v", histAfter)
	}
	if !recDL.hasTag(torHash, "已整理") {
		t.Fatalf("风控恢复整理成功后应自动打上「已整理」标签")
	}
}

// TestCloudGuardAutoRetry_ExistingFailureReplacedAndLimitsRespected 验证：
// 1. 历史已存在 115 风控失败记录的种子：冷却期内跳过不新增失败；冷却结束后自动重整成功并删除旧风控失败历史；
// 2. 普通非风控致命失败仍严格遵守「绝不自动重试」契约；
// 3. 达到 maxCloudGuardAutoRetries 上限的极端风控失败不再自动死循环重试；
// 4. 整季包部分成功 + 部分风控失败：冷却结束后跳过已成功集，仅补整风控失败集并清理其旧失败行、打「已整理」标签。
func TestCloudGuardAutoRetry_ExistingFailureReplacedAndLimitsRespected(t *testing.T) {
	h := newUpgradeHarness(t, true, nil)
	recDL := &tagRecordingDriver{stubDownloaderDriver: h.stubDL}
	h.dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb-main",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, recDL)

	qos := cloud115.NewQoSScheduler("u115", 10, 10, 5*time.Second, nil, nil)
	defer qos.Close()
	h.deps.CloudGuardChecker = qos

	baseDir := filepath.Join(h.rawDir, "guard_cases")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fGuard := filepath.Join(baseDir, "Frieren.S01E01.1080p.CR-ADWeb.mkv")
	fFatal := filepath.Join(baseDir, "Frieren.S01E02.1080p.CR-ADWeb.mkv")
	fCapped := filepath.Join(baseDir, "Frieren.S01E03.1080p.CR-ADWeb.mkv")
	packDir := filepath.Join(baseDir, "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fPack1 := filepath.Join(packDir, "Frieren.S01E04.1080p.CR-ADWeb.mkv")
	fPack2 := filepath.Join(packDir, "Frieren.S01E05.1080p.CR-ADWeb.mkv")
	for _, p := range []string{fGuard, fFatal, fCapped, fPack1, fPack2} {
		if err := os.WriteFile(p, []byte("video-data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const (
		guardHash  = "1111111111111111111111111111111111111111"
		fatalHash  = "2222222222222222222222222222222222222222"
		cappedHash = "3333333333333333333333333333333333333333"
		packHash   = "4444444444444444444444444444444444444444"
	)

	histStore := chain.NewDBTransferHistoryStore(h.database)
	for _, dl := range []struct {
		hash string
		path string
		name string
	}{
		{guardHash, fGuard, "Frieren.S01E01.1080p.CR-ADWeb.mkv"},
		{fatalHash, fFatal, "Frieren.S01E02.1080p.CR-ADWeb.mkv"},
		{cappedHash, fCapped, "Frieren.S01E03.1080p.CR-ADWeb.mkv"},
		{packHash, packDir, "Frieren.S01.Pack"},
	} {
		if _, err := h.database.InsertDownloadHistory(h.ctx, &db.DownloadHistoryRow{
			Path:         dl.path,
			Type:         string(domain.MediaTypeTV),
			Title:        "Frieren",
			Year:         "2023",
			TMDBID:       209867,
			Seasons:      "S01",
			TorrentName:  dl.name,
			DownloadHash: dl.hash,
			Downloader:   "qb-main",
			Date:         time.Now().Format("2006-01-02 15:04:05"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 插入历史记录
	oldGuardID, _ := histStore.InsertTransferHistory(h.ctx, &chain.TransferHistoryRecord{
		Src:          fGuard,
		SrcStorage:   "local",
		DestStorage:  "u115",
		Mode:         "upload_115",
		DownloadHash: guardHash,
		Status:       false,
		ErrMsg:       "cloud115: 无法确认远端文件状态: cloud115: CloudGuard 风控冷却中，P1/P2 请求已冻结",
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	})
	_, _ = histStore.InsertTransferHistory(h.ctx, &chain.TransferHistoryRecord{
		Src:          fFatal,
		SrcStorage:   "local",
		DestStorage:  "u115",
		Mode:         "upload_115",
		DownloadHash: fatalHash,
		Status:       false,
		ErrMsg:       "未命中 115 秒传（当前策略：仅允许秒传）",
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	})
	for i := 0; i < maxCloudGuardAutoRetries; i++ {
		_, _ = histStore.InsertTransferHistory(h.ctx, &chain.TransferHistoryRecord{
			Src:          fCapped,
			SrcStorage:   "local",
			DestStorage:  "u115",
			Mode:         "upload_115",
			DownloadHash: cappedHash,
			Status:       false,
			ErrMsg:       "cloud115: CloudGuard 风控冷却中，P1/P2 请求已冻结",
			Date:         time.Now().Format("2006-01-02 15:04:05"),
		})
	}
	_, _ = histStore.InsertTransferHistory(h.ctx, &chain.TransferHistoryRecord{
		Src:          fPack1,
		SrcStorage:   "local",
		Dest:         "/media/Frieren (2023)/Season 01/Frieren - S01E04 - 1080p ADWeb.mkv",
		DestStorage:  "u115",
		Mode:         "rapid_115",
		DownloadHash: packHash,
		Status:       true,
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	})
	oldPack2ID, _ := histStore.InsertTransferHistory(h.ctx, &chain.TransferHistoryRecord{
		Src:          fPack2,
		SrcStorage:   "local",
		DestStorage:  "u115",
		Mode:         "upload_115",
		DownloadHash: packHash,
		Status:       false,
		ErrMsg:       "OpenAPI 触发访问上限风控",
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	})

	h.stubDL.torrents = []downloader.TorrentItem{
		{Hash: guardHash, Name: "Frieren.S01E01", SavePath: baseDir, ContentPath: fGuard, Progress: 100, State: "uploading", IsCompleted: true, Tags: []string{"MoviePilot"}},
		{Hash: fatalHash, Name: "Frieren.S01E02", SavePath: baseDir, ContentPath: fFatal, Progress: 100, State: "uploading", IsCompleted: true, Tags: []string{"MoviePilot"}},
		{Hash: cappedHash, Name: "Frieren.S01E03", SavePath: baseDir, ContentPath: fCapped, Progress: 100, State: "uploading", IsCompleted: true, Tags: []string{"MoviePilot"}},
		{Hash: packHash, Name: "Frieren.S01.Pack", SavePath: baseDir, ContentPath: packDir, Progress: 100, State: "uploading", IsCompleted: true, Tags: []string{"MoviePilot"}},
	}

	// A. 风控冷却期内跑 JobTransfer -> 全部安静跳过，0 次上传
	qos.CoolChannel("openapi", 10*time.Minute)
	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("冷却期内 runTransferJob 失败: %v", err)
	}
	h.cloudExec.mu.Lock()
	duringCalls := h.cloudExec.uploadSeq
	h.cloudExec.mu.Unlock()
	if duringCalls != 0 {
		t.Fatalf("风控冷却期内不应重试任何历史风控失败种子，实际调用上传 %d 次", duringCalls)
	}

	// B. 解除风控后再跑 JobTransfer -> 仅上传 fGuard (E01) 和 fPack2 (E05)，共 2 次；
	//    fFatal / fCapped / 已成功的 fPack1 (E04) 均不被重复上传！
	qos.ResetGuard()
	if err := runTransferJob(h.ctx, h.deps, nil); err != nil {
		t.Fatalf("风控解除后 runTransferJob 失败: %v", err)
	}
	h.cloudExec.mu.Lock()
	uploaded := append([]string(nil), h.cloudExec.uploadedPath...)
	h.cloudExec.mu.Unlock()
	if len(uploaded) != 2 {
		t.Fatalf("期望风控恢复后仅上传 2 个文件（E01 与 E05），实际上传 %d 个: %+v", len(uploaded), uploaded)
	}

	// 验证旧风控失败历史已被自动清理替换（不再残留任何 status=false 记录）
	allHist, _, _ := h.database.ListTransferHistory(h.ctx, "", nil, 1, 50)
	var guardOK, pack2OK, fatalFails, cappedFails, cappedCount int
	for _, r := range allHist {
		switch r.DownloadHash {
		case guardHash:
			if !r.Status {
				t.Fatalf("guardHash 重整成功后不应残留旧风控失败历史: %+v", r)
			}
			guardOK++
		case packHash:
			if !r.Status {
				t.Fatalf("packHash 重整成功后不应残留旧风控失败历史: %+v", r)
			}
			if r.Src == fPack2 {
				pack2OK++
			}
		case fatalHash:
			if !r.Status {
				fatalFails++
			}
		case cappedHash:
			if !r.Status {
				cappedFails++
				cappedCount = db.ParseCloudGuardRetryCount(r.ErrMsg)
			}
		}
	}
	_ = oldGuardID
	_ = oldPack2ID
	if guardOK != 1 || pack2OK != 1 {
		t.Fatalf("期望 guardHash 与 packHash(E05) 各产出 1 条成功历史，实际 guardOK=%d pack2OK=%d allHist=%+v", guardOK, pack2OK, allHist)
	}
	if fatalFails != 1 {
		t.Fatalf("普通致命失败种子绝不可自动重试，期望仍为 1 条失败，实际 %d", fatalFails)
	}
	if cappedFails != 1 || cappedCount != maxCloudGuardAutoRetries {
		t.Fatalf("超过自动重试上限的风控失败种子应保留 1 条带 #%d 标记的失败记录且不再继续重试，实际 rows=%d parsedCount=%d",
			maxCloudGuardAutoRetries, cappedFails, cappedCount)
	}

	// guardHash 和 packHash 均应已贴上「已整理」标签，而 fatalHash / cappedHash 不得贴标
	if !recDL.hasTag(guardHash, "已整理") || !recDL.hasTag(packHash, "已整理") || recDL.hasTag(fatalHash, "已整理") || recDL.hasTag(cappedHash, "已整理") {
		t.Fatalf("打标结果不符合预期: %+v", recDL.taggedHashes)
	}
}
