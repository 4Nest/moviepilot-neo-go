package chain

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// assertActiveRefCountInvariant 严格校验活跃任务引用计数表与 active 快照 100% 一致：
// 无漂移、无负值、无零值残留键，且 O(1) 查重与全量扫描语义完全等价。
func assertActiveRefCountInvariant(t *testing.T, c *TransferChain) {
	t.Helper()
	c.mu.RLock()
	wantHashes := make(map[string]int)
	wantSrcs := make(map[string]int)
	for _, task := range c.active {
		if h := normalizeActiveDownloadHash(task.DownloadHash); h != "" {
			wantHashes[h]++
		}
		if s := normalizeActiveSrcPath(task.Src); s != "" {
			wantSrcs[s]++
		}
	}
	gotHashes := make(map[string]int, len(c.activeHashCounts))
	for k, v := range c.activeHashCounts {
		gotHashes[k] = v
	}
	gotSrcs := make(map[string]int, len(c.activeSrcCounts))
	for k, v := range c.activeSrcCounts {
		gotSrcs[k] = v
	}
	c.mu.RUnlock()

	for k, v := range gotHashes {
		if v <= 0 {
			t.Fatalf("activeHashCounts 存在非正残留键: key=%q count=%d", k, v)
		}
	}
	for k, v := range gotSrcs {
		if v <= 0 {
			t.Fatalf("activeSrcCounts 存在非正残留键: key=%q count=%d", k, v)
		}
	}
	if len(gotHashes) != len(wantHashes) {
		t.Fatalf("activeHashCounts 键数量漂移: got=%v want=%v", gotHashes, wantHashes)
	}
	for k, want := range wantHashes {
		if got := gotHashes[k]; got != want {
			t.Fatalf("activeHashCounts[%q] 计数漂移: got=%d want=%d", k, got, want)
		}
		if !c.HasActiveDownloadHash(k) || !c.HasActiveDownloadHash("  "+strings.ToUpper(k)+"  ") {
			t.Fatalf("HasActiveDownloadHash(%q) 应返回 true", k)
		}
	}
	if len(gotSrcs) != len(wantSrcs) {
		t.Fatalf("activeSrcCounts 键数量漂移: got=%v want=%v", gotSrcs, wantSrcs)
	}
	for k, want := range wantSrcs {
		if got := gotSrcs[k]; got != want {
			t.Fatalf("activeSrcCounts[%q] 计数漂移: got=%d want=%d", k, got, want)
		}
		if !c.HasActiveSrcPath(k) || !c.HasActiveSrcPath("  "+k+"  ") {
			t.Fatalf("HasActiveSrcPath(%q) 应返回 true", k)
		}
	}
	if c.HasActiveDownloadHash("") || c.HasActiveDownloadHash("   ") {
		t.Fatalf("空/空白 download_hash 不应命中")
	}
	if c.HasActiveSrcPath("") || c.HasActiveSrcPath("   ") {
		t.Fatalf("空/空白 srcPath 不应命中")
	}
}

func TestIssue521ActiveRefCountMultiFileHandoffReentryAndStaleGeneration(t *testing.T) {
	tc := NewTransferChain(TransferChainDeps{})
	defer tc.Close()

	// 1. 同种多文件：3 个不同源路径共享同一 download_hash（混合大小写与首尾空白）
	tc.EnqueuePendingTask("pending:ep1", ActiveTransferTask{
		Src:          "  /downloads/Show/S01E01.mkv  ",
		DownloadHash: "  AABBCC112233  ",
	}, nil)
	tc.EnqueuePendingTask("pending:ep2", ActiveTransferTask{
		Src:          "/downloads/Show/S01E02.mkv",
		DownloadHash: "aabbcc112233",
	}, nil)
	rel3, err := domain.NewMediaRelPath("TV/Show/Season 1/Show - S01E03.mkv")
	if err != nil {
		t.Fatal(err)
	}
	tok3 := tc.trackStart(rel3.String(), TransferTask{
		SrcPath:      "/downloads/Show/S01E03.mkv",
		MediaRelPath: rel3,
		DownloadHash: "AaBbCc112233",
		Mode:         TransferModeLocalCopy,
	})
	assertActiveRefCountInvariant(t, tc)

	// 完成其中 1 个文件：其 srcPath 立即释放，但共享 hash 不得提前解除去重
	tc.RemovePendingTask("pending:ep1")
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveSrcPath("/downloads/Show/S01E01.mkv") {
		t.Fatalf("ep1 移除后 HasActiveSrcPath 应为 false")
	}
	if !tc.HasActiveDownloadHash("aabbcc112233") {
		t.Fatalf("同种仍有 2 个活跃文件，HasActiveDownloadHash 不得提前解除去重")
	}

	// 重复移除同一 key 不得导致计数漂移或负值
	tc.RemovePendingTask("pending:ep1")
	assertActiveRefCountInvariant(t, tc)

	// 2. 异 key 移交（pending -> running -> 移除 pending）：交叠期间计数为 3->2，不提前解除
	rel2, err := domain.NewMediaRelPath("TV/Show/Season 1/Show - S01E02.mkv")
	if err != nil {
		t.Fatal(err)
	}
	tok2 := tc.trackStart(rel2.String(), TransferTask{
		SrcPath:      "/downloads/Show/S01E02.mkv",
		MediaRelPath: rel2,
		DownloadHash: "aabbcc112233",
		Mode:         TransferModeLocalCopy,
	})
	assertActiveRefCountInvariant(t, tc)
	tc.RemovePendingTask("pending:ep2")
	assertActiveRefCountInvariant(t, tc)
	if !tc.HasActiveSrcPath("/downloads/Show/S01E02.mkv") || !tc.HasActiveDownloadHash("AABBCC112233") {
		t.Fatalf("pending 移交 running 后应保持路径与哈希去重")
	}

	// 3. 重复入队/重入同 key + UpdatePendingTask 修改 Src/DownloadHash
	tc.EnqueuePendingTask("pending:reentry", ActiveTransferTask{
		Src:          "/downloads/MovieA.mkv",
		DownloadHash: "HASH_A",
	}, nil)
	assertActiveRefCountInvariant(t, tc)
	// 同 key 重入并更换 Src 与 DownloadHash
	tc.EnqueuePendingTask("pending:reentry", ActiveTransferTask{
		Src:          "/downloads/MovieB.mkv",
		DownloadHash: "HASH_B",
	}, nil)
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveSrcPath("/downloads/MovieA.mkv") || tc.HasActiveDownloadHash("hash_a") {
		t.Fatalf("同 key 重入覆写后旧 src/hash 计数必须清理")
	}
	// UpdatePendingTask 动态修改 Src/DownloadHash
	tc.UpdatePendingTask("pending:reentry", func(at *ActiveTransferTask) {
		at.Src = "/downloads/MovieC.mkv"
		at.DownloadHash = "HASH_C"
	})
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveSrcPath("/downloads/MovieB.mkv") || tc.HasActiveDownloadHash("hash_b") {
		t.Fatalf("UpdatePendingTask 修改后旧 src/hash 计数必须同步扣除")
	}
	if !tc.HasActiveSrcPath("/downloads/MovieC.mkv") || !tc.HasActiveDownloadHash("hash_c") {
		t.Fatalf("UpdatePendingTask 修改后新 src/hash 必须可命中")
	}
	tc.RemovePendingTask("pending:reentry")
	assertActiveRefCountInvariant(t, tc)

	// 4. 旧代（stale generation）回调保护：新代接管同 key 后，旧代 update/publish/end 不得误删或扣减新代计数
	staleKey := rel3.String()
	tok3New := tc.trackStart(staleKey, TransferTask{
		SrcPath:      "/downloads/Show/S01E03_v2.mkv",
		MediaRelPath: rel3,
		DownloadHash: "NEW_GEN_HASH",
		Mode:         TransferModeLocalCopy,
	})
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveSrcPath("/downloads/Show/S01E03.mkv") {
		t.Fatalf("同 key 新代接管后，旧代独有 srcPath 必须已扣除")
	}
	// 旧代尝试更新、发布异步状态、结束追踪，均应被代际令牌拦截
	tc.updateActiveToken(staleKey, tok3, func(at *ActiveTransferTask) {
		at.Src = "/downloads/Show/SHOULD_NOT_APPLY.mkv"
		at.DownloadHash = "STALE_HASH"
	})
	tc.publishAsyncQueuedState(staleKey, tok3, "/downloads/Show/SHOULD_NOT_APPLY.mkv", nil, func(at *ActiveTransferTask) {
		at.Src = "/downloads/Show/SHOULD_NOT_APPLY.mkv"
		at.DownloadHash = "STALE_HASH"
	})
	tc.trackEndToken(staleKey, tok3)
	assertActiveRefCountInvariant(t, tc)
	if !tc.HasActiveSrcPath("/downloads/Show/S01E03_v2.mkv") || !tc.HasActiveDownloadHash("new_gen_hash") {
		t.Fatalf("旧代回调不得破坏或扣减新代任务计数")
	}

	// 新代正常更新与发布异步状态应同步计数
	tc.publishAsyncQueuedState(staleKey, tok3New, "/downloads/Show/S01E03_v2.mkv", nil, func(at *ActiveTransferTask) {
		at.State = "queued"
	})
	assertActiveRefCountInvariant(t, tc)

	// 结束全部剩余任务，确认两张引用计数表彻底清空无残留零值键
	tc.trackEndToken(rel2.String(), tok2)
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveDownloadHash("aabbcc112233") {
		t.Fatalf("共享 hash 的全部任务结束后，HasActiveDownloadHash 必须返回 false")
	}
	tc.trackEndToken(staleKey, tok3New)
	assertActiveRefCountInvariant(t, tc)
	tc.mu.RLock()
	hashMapLen, srcMapLen := len(tc.activeHashCounts), len(tc.activeSrcCounts)
	tc.mu.RUnlock()
	if hashMapLen != 0 || srcMapLen != 0 {
		t.Fatalf("全部任务结束后引用计数表应彻底清空: hashMapLen=%d srcMapLen=%d", hashMapLen, srcMapLen)
	}
}

func TestIssue521ActiveRefCountAsyncCancelMultiFile(t *testing.T) {
	ctx := context.Background()
	pol := domain.DefaultCloud115UploadPolicy()
	pol.NonRapidStrategy = domain.NonRapidDelayThenUpload
	pol.DelayUploadSeconds = 120
	pol.InstantCheckInterval = 60
	pol.InstantCheckCount = 1
	pol.SmallFileThresholdMB = 0

	cloudExec := &delayRapidMockCloudExec{}
	tc := NewTransferChain(TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: t.TempDir(), CloudRoot: "/media"},
		CloudExec:    cloudExec,
		UploadPolicy: &pol,
	})
	defer tc.Close()

	doneCh := make(chan string, 2)
	rel1, _ := domain.NewMediaRelPath("TV/CancelTest/Season 1/CancelTest - S01E01.mkv")
	rel2, _ := domain.NewMediaRelPath("TV/CancelTest/Season 1/CancelTest - S01E02.mkv")

	out1, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      "/downloads/CancelTest.S01E01.mkv",
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel1,
		Mode:         TransferModeLocalUpload115,
		DownloadHash: "SharedAsyncHash01",
		FileSize:     1024,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, _ error) {
			doneCh <- "ep1"
		},
	})
	if err != nil || !out1.Queued {
		t.Fatalf("ep1 应进入延迟秒传队列: out=%+v err=%v", out1, err)
	}
	out2, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      "/downloads/CancelTest.S01E02.mkv",
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel2,
		Mode:         TransferModeLocalUpload115,
		DownloadHash: "sharedasynchash01",
		FileSize:     1024,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, _ error) {
			doneCh <- "ep2"
		},
	})
	if err != nil || !out2.Queued {
		t.Fatalf("ep2 应进入延迟秒传队列: out=%+v err=%v", out2, err)
	}
	assertActiveRefCountInvariant(t, tc)

	// 取消 ep1：ep1 路径释放，但共享 hash 仍由 ep2 持有
	if !tc.CancelTask(out1.QueueKey) {
		t.Fatalf("CancelTask(ep1) 应返回 true")
	}
	select {
	case who := <-doneCh:
		if who != "ep1" {
			t.Fatalf("预期 ep1 先完成，实际=%s", who)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("等待 ep1 取消回调超时")
	}
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveSrcPath("/downloads/CancelTest.S01E01.mkv") {
		t.Fatalf("ep1 取消后其 srcPath 应已解除去重")
	}
	if !tc.HasActiveDownloadHash("SHAREDASYNCHASH01") || !tc.HasActiveSrcPath("/downloads/CancelTest.S01E02.mkv") {
		t.Fatalf("ep2 仍在队列中，共享 hash 与 ep2 路径必须继续命中")
	}

	// 按 hash 静默取消剩余的 ep2
	if canceled := tc.CancelByDownloadHashSilently("SHAREDASYNCHASH01", "test cleanup"); canceled != 1 {
		t.Fatalf("预期静默取消 1 个任务，实际=%d", canceled)
	}
	select {
	case who := <-doneCh:
		if who != "ep2" {
			t.Fatalf("预期 ep2 完成，实际=%s", who)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("等待 ep2 静默取消回调超时")
	}
	assertActiveRefCountInvariant(t, tc)
	if tc.HasActiveDownloadHash("sharedasynchash01") || tc.HasActiveSrcPath("/downloads/CancelTest.S01E02.mkv") {
		t.Fatalf("全部延迟任务取消后去重索引应归零")
	}
}

func TestIssue521ActiveRefCountConcurrentRaceAndScale(t *testing.T) {
	tc := NewTransferChain(TransferChainDeps{})
	defer tc.Close()

	const (
		writers = 8
		readers = 6
		iters   = 250
	)
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopReaders:
					return
				default:
				}
				_ = tc.HasActiveDownloadHash(fmt.Sprintf("HASH_%d", (id+i)%16))
				_ = tc.HasActiveSrcPath(fmt.Sprintf("/downloads/w%d/item_%d.mkv", (id+i)%writers, i%20))
				if i%25 == 0 {
					_ = tc.ActiveTasks()
				}
			}
		}(r)
	}

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(wid int) {
			defer writerWG.Done()
			for i := 0; i < iters; i++ {
				key := fmt.Sprintf("key/w%d/%d", wid, i%8)
				hash1 := fmt.Sprintf("HASH_%d", (wid+i)%16)
				hash2 := fmt.Sprintf("hash_%d", (wid+i+1)%16)
				src1 := fmt.Sprintf("/downloads/w%d/item_%d.mkv", wid, i%20)
				src2 := fmt.Sprintf("/downloads/w%d/item_%d_v2.mkv", wid, i%20)

				tc.EnqueuePendingTask(key, ActiveTransferTask{
					Src:          src1,
					DownloadHash: hash1,
				}, nil)
				tc.UpdatePendingTask(key, func(at *ActiveTransferTask) {
					at.Src = src2
					at.DownloadHash = hash2
				})
				rel, _ := domain.NewMediaRelPath(fmt.Sprintf("Movies/W%d/Item%d.mkv", wid, i%8))
				tok1 := tc.trackStart(key, TransferTask{
					SrcPath:      src1,
					MediaRelPath: rel,
					DownloadHash: hash1,
					Mode:         TransferModeLocalCopy,
				})
				tok2 := tc.trackStart(key, TransferTask{
					SrcPath:      src2,
					MediaRelPath: rel,
					DownloadHash: hash2,
					Mode:         TransferModeLocalCopy,
				})
				// 并发注入旧代回调与正常收尾
				tc.updateActiveToken(key, tok1, func(at *ActiveTransferTask) {
					at.DownloadHash = "STALE_SHOULD_IGNORE"
				})
				tc.trackEndToken(key, tok1)
				tc.publishAsyncQueuedState(key, tok2, src2, nil, func(at *ActiveTransferTask) {
					at.State = "queued"
				})
				tc.trackEndToken(key, tok2)
			}
		}(w)
	}

	writerWG.Wait()
	close(stopReaders)
	wg.Wait()

	assertActiveRefCountInvariant(t, tc)
	tc.mu.RLock()
	activeLen, hashLen, srcLen := len(tc.active), len(tc.activeHashCounts), len(tc.activeSrcCounts)
	tc.mu.RUnlock()
	if activeLen != 0 || hashLen != 0 || srcLen != 0 {
		t.Fatalf("并发压测结束后所有活跃表应清空: active=%d hash=%d src=%d", activeLen, hashLen, srcLen)
	}

	// 大队列 3,000 任务 × 1,000 次查重冒烟验证
	const queueSize = 3000
	for i := 0; i < queueSize; i++ {
		tc.EnqueuePendingTask(fmt.Sprintf("scale:%d", i), ActiveTransferTask{
			Src:          fmt.Sprintf("/downloads/scale/file_%04d.mkv", i),
			DownloadHash: fmt.Sprintf("hash_%04d", i),
		}, nil)
	}
	assertActiveRefCountInvariant(t, tc)

	start := time.Now()
	for i := 0; i < 1000; i++ {
		if tc.HasActiveSrcPath(fmt.Sprintf("/downloads/scale/miss_%04d.mkv", i)) {
			t.Fatalf("不存在路径不应命中")
		}
		if tc.HasActiveDownloadHash(fmt.Sprintf("miss_hash_%04d", i)) {
			t.Fatalf("不存在哈希不应命中")
		}
	}
	missElapsed := time.Since(start)
	if !tc.HasActiveSrcPath("/downloads/scale/file_2999.mkv") || !tc.HasActiveDownloadHash("HASH_2999") {
		t.Fatalf("3,000 任务队列尾部元素应 O(1) 命中")
	}
	t.Logf("3000 active tasks / 1000 miss lookups (src+hash) elapsed=%v", missElapsed)
}

type delayRapidMockCloudExec struct{}

func (m *delayRapidMockCloudExec) UploadToCloud(_ context.Context, _, _, cloudPath string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: "fid-1", PickCode: "pc-1", CloudPath: cloudPath}, nil
}

func (m *delayRapidMockCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return nil
}

func (m *delayRapidMockCloudExec) MoveCloudFile(_ context.Context, _, _, targetCloudDir string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: "fid-1", PickCode: "pc-1", CloudPath: targetCloudDir}, nil
}

func (m *delayRapidMockCloudExec) UploadToCloudWithOptions(_ context.Context, _, _, cloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		return &CloudUploadResult{CloudPath: cloudPath, Rapid: false, NeedUpload: true}, nil
	}
	return &CloudUploadResult{RemoteFileID: "fid-1", PickCode: "pc-1", CloudPath: cloudPath}, nil
}
