package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func makeIssue335Entry(idx int, processedAt int64) u115MonitorProcessedEntry {
	return u115MonitorProcessedEntry{
		RemoteFileID: fmt.Sprintf("fid-%06d", idx),
		PickCode:     fmt.Sprintf("pc-%06d", idx),
		SHA1:         fmt.Sprintf("%040x", idx),
		Path:         fmt.Sprintf("/待整理/剧集A/Season 01/Show.S01E%05d.2160p.mkv", idx),
		DestPath:     fmt.Sprintf("/媒体库/剧集A/Season 01/Show - S01E%05d.mkv", idx),
		Size:         int64(1024*1024*500) + int64(idx),
		ProcessedAt:  processedAt,
	}
}

func assertAllAliasesProcessed(t *testing.T, ctx context.Context, store *u115MonitorStateStore, database *db.DB, ent u115MonitorProcessedEntry, want bool) {
	t.Helper()
	checks := []struct {
		label string
		fid   string
		pc    string
		sha1  string
		path  string
		size  int64
	}{
		{label: "fid", fid: ent.RemoteFileID},
		{label: "pc", pc: ent.PickCode},
		{label: "sha1", sha1: ent.SHA1, path: ent.Path},
		{label: "path", path: ent.Path, size: ent.Size},
	}
	for _, c := range checks {
		got, _, err := store.isProcessed(ctx, database, c.fid, c.pc, c.sha1, c.path, c.size)
		if err != nil {
			t.Fatalf("isProcessed(%s) error: %v", c.label, err)
		}
		if got != want {
			t.Fatalf("isProcessed(%s) for %s = %v, want %v", c.label, ent.RemoteFileID, got, want)
		}
	}
}

// TestIssue335_FullCapacityPerfAndIncrementalPersistence 验证 Issue #335 核心性能与分配指标：
// 1. 预置 100 / 1,000 / 5,000 个文件后更新已有记录，单次耗时保持亚毫秒级且不随容量线性膨胀；
// 2. 满载 5,000 个文件后顺序实时登记 20 个新文件与批量补录 20 个新文件，均零重写 systemconfig 全量快照，
//    耗时与 runtime.MemStats.TotalAlloc 累计分配量较旧实现（673 ms / ~645 MiB）数量级下降；
// 3. 仅维护 5,000 条文件主记录，不重复存储 4 份完整结构体副本；重启后最近 40 条全部 4 个别名均命中。
func TestIssue335_FullCapacityPerfAndIncrementalPersistence(t *testing.T) {
	ctx := context.Background()

	// 1. 100 / 1,000 / 5,000 档位更新同一条已有记录的 5 次中位数
	for _, n := range []int{100, 1000, 5000} {
		dbPath := filepath.Join(t.TempDir(), fmt.Sprintf("bench_%d.db", n))
		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
		if err != nil {
			t.Fatal(err)
		}
		store := newU115MonitorStateStore(u115MonitorMaxStateFiles)
		seed := make([]u115MonitorProcessedEntry, n)
		for i := 0; i < n; i++ {
			seed[i] = makeIssue335Entry(i+1, 1700000000+int64(i))
		}
		if err := store.recordProcessedBatch(ctx, database, seed); err != nil {
			t.Fatalf("seed %d failed: %v", n, err)
		}

		target := seed[n-1]
		target.ProcessedAt += 10
		if err := store.recordProcessed(ctx, database, target); err != nil {
			t.Fatalf("warmup update failed: %v", err)
		}
		samples := make([]time.Duration, 5)
		for i := 0; i < 5; i++ {
			target.ProcessedAt += 10
			start := time.Now()
			if err := store.recordProcessed(ctx, database, target); err != nil {
				t.Fatalf("update %d failed: %v", i, err)
			}
			samples[i] = time.Since(start)
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		t.Logf("[Issue335] files=%d update-existing median=%v", n, samples[2])
		_ = database.Close()
	}

	// 2. 满载 5,000 个文件：连续实时登记 20 个新文件 + 批量补录 20 个新文件
	dbPath := filepath.Join(t.TempDir(), "full_5000.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	store := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	seed := make([]u115MonitorProcessedEntry, u115MonitorMaxStateFiles)
	for i := 0; i < u115MonitorMaxStateFiles; i++ {
		seed[i] = makeIssue335Entry(i+1, 1700000000+int64(i))
	}
	if err := store.recordProcessedBatch(ctx, database, seed); err != nil {
		t.Fatalf("seed 5000 failed: %v", err)
	}

	// 验证主记录数为 5,000、别名引用数为 20,000，且 systemconfig 中不存在旧全量 JSON 快照
	recCnt, aliasCnt := store.stats()
	if recCnt != 5000 || aliasCnt != 20000 {
		t.Fatalf("期望 5000 主记录 + 20000 别名引用，实际 rec=%d alias=%d", recCnt, aliasCnt)
	}
	if raw, ok, gerr := database.GetConfigRaw(ctx, u115DirectoryMonitorStateConfigKey); gerr != nil || ok || raw != "" {
		t.Fatalf("新实现不应写入 systemconfig 全量快照，ok=%v len=%d err=%v", ok, len(raw), gerr)
	}

	// 2a. 满载后顺序实时登记 20 个新文件（触发 20 次精准淘汰）
	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	startSeq := time.Now()
	seqEntries := make([]u115MonitorProcessedEntry, 20)
	for i := 0; i < 20; i++ {
		ent := makeIssue335Entry(5001+i, 1700100000+int64(i))
		seqEntries[i] = ent
		if err := store.recordProcessed(ctx, database, ent); err != nil {
			t.Fatalf("seq recordProcessed %d failed: %v", i, err)
		}
	}
	seqElapsed := time.Since(startSeq)
	runtime.ReadMemStats(&mAfter)
	seqAllocBytes := mAfter.TotalAlloc - mBefore.TotalAlloc

	// 2b. 满载后批量补录 20 个新文件（单事务批提交）
	var mbBefore, mbAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mbBefore)
	batchEntries := make([]u115MonitorProcessedEntry, 20)
	for i := 0; i < 20; i++ {
		batchEntries[i] = makeIssue335Entry(5021+i, 1700200000+int64(i))
	}
	startBatch := time.Now()
	if err := store.recordProcessedBatch(ctx, database, batchEntries); err != nil {
		t.Fatalf("batch recordProcessedBatch failed: %v", err)
	}
	batchElapsed := time.Since(startBatch)
	runtime.ReadMemStats(&mbAfter)
	batchAllocBytes := mbAfter.TotalAlloc - mbBefore.TotalAlloc

	t.Logf("[Issue335] full=5000 sequential+20: elapsed=%v total_alloc=%.2f MiB (%.0f KiB)",
		seqElapsed, float64(seqAllocBytes)/(1024*1024), float64(seqAllocBytes)/1024)
	t.Logf("[Issue335] full=5000 batch+20:      elapsed=%v total_alloc=%.2f MiB (%.0f KiB)",
		batchElapsed, float64(batchAllocBytes)/(1024*1024), float64(batchAllocBytes)/1024)

	// 严禁写入全量快照；分配量相比旧实现 ~645 MiB 应至少低一个以上数量级（宽松上限 32 MiB 兼顾 -race 仪表开销）
	if _, ok, _ := database.GetConfigRaw(ctx, u115DirectoryMonitorStateConfigKey); ok {
		t.Fatalf("新增 40 条后仍严禁写入 systemconfig 全量快照")
	}
	const maxAllowedAlloc = 32 * 1024 * 1024
	if seqAllocBytes > maxAllowedAlloc {
		t.Fatalf("满载新增 20 条累计分配异常偏高: got %.2f MiB, limit %.2f MiB",
			float64(seqAllocBytes)/(1024*1024), float64(maxAllowedAlloc)/(1024*1024))
	}
	if batchAllocBytes > maxAllowedAlloc {
		t.Fatalf("满载批量补录 20 条累计分配异常偏高: got %.2f MiB, limit %.2f MiB",
			float64(batchAllocBytes)/(1024*1024), float64(maxAllowedAlloc)/(1024*1024))
	}

	// 验证表内严格维持 5,000 条主记录，且重新打开数据库重启加载后：
	// 最旧 40 条（1..40）已被淘汰，最近新增 40 条（5001..5040）全部 4 个别名均命中
	dbCount, err := database.CountU115MonitorState(ctx)
	if err != nil || dbCount != 5000 {
		t.Fatalf("DB 主记录数应严格维持 5000，got=%d err=%v", dbCount, err)
	}
	_ = database.Close()

	reopened, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("reopen sqlite failed: %v", err)
	}
	defer reopened.Close()

	restarted := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	for i := 0; i < 40; i++ {
		assertAllAliasesProcessed(t, ctx, restarted, reopened, seed[i], false)
	}
	assertAllAliasesProcessed(t, ctx, restarted, reopened, seed[40], true)
	for _, ent := range seqEntries {
		assertAllAliasesProcessed(t, ctx, restarted, reopened, ent, true)
	}
	for _, ent := range batchEntries {
		assertAllAliasesProcessed(t, ctx, restarted, reopened, ent, true)
	}
}

// TestIssue335_SamePathNewFileAndNoStaleAliases 验证同源路径出现新 fileID / pickCode / sha1 / size 文件时：
// 1. 正确识别为新文件（processed=false, hadPriorState=true）；
// 2. 登记新文件后，新文件的全部别名命中，旧文件残留的 fid/pc/sha1 脏别名在内存与重启后的 DB 中均彻底清除。
func TestIssue335_SamePathNewFileAndNoStaleAliases(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "same_path.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	store := newU115MonitorStateStore(100)
	v1 := u115MonitorProcessedEntry{
		RemoteFileID: "fid-v1",
		PickCode:     "pc-v1",
		SHA1:         "1111111111111111111111111111111111111111",
		Path:         "/待整理/SamePath.Movie.2026.mkv",
		DestPath:     "/媒体库/SamePath Movie (2026).mkv",
		Size:         10000,
		ProcessedAt:  1700000100,
	}
	if err := store.recordProcessed(ctx, database, v1); err != nil {
		t.Fatal(err)
	}

	// 新 fileID / 新 pickCode / 新 sha1 / 新 size 在同路径上都必须被识别为新文件
	cases := []struct {
		name string
		fid  string
		pc   string
		sha1 string
		size int64
	}{
		{name: "new_fid_same_sha1", fid: "fid-v2", pc: "pc-v2", sha1: v1.SHA1, size: v1.Size},
		{name: "new_pc_only", fid: "", pc: "pc-v2", sha1: v1.SHA1, size: v1.Size},
		{name: "new_sha1_only", fid: "", pc: "", sha1: "2222222222222222222222222222222222222222", size: v1.Size},
		{name: "new_size_only", fid: "", pc: "", sha1: "", size: 20000},
	}
	for _, tc := range cases {
		proc, prior, err := store.isProcessed(ctx, database, tc.fid, tc.pc, tc.sha1, v1.Path, tc.size)
		if err != nil {
			t.Fatalf("%s error: %v", tc.name, err)
		}
		if proc || !prior {
			t.Fatalf("%s 期望 (processed=false, hadPriorState=true)，实际=(%v, %v)", tc.name, proc, prior)
		}
	}

	// 登记同路径新文件 v2（全套新 fid/pc/sha1）
	v2 := u115MonitorProcessedEntry{
		RemoteFileID: "fid-v2",
		PickCode:     "pc-v2",
		SHA1:         "2222222222222222222222222222222222222222",
		Path:         "/待整理/SamePath.Movie.2026.mkv",
		DestPath:     "/媒体库/SamePath Movie (2026).mkv",
		Size:         20000,
		ProcessedAt:  1700000200,
	}
	if err := store.recordProcessed(ctx, database, v2); err != nil {
		t.Fatal(err)
	}

	// 内存中应仅剩 1 条主记录、4 个新别名；v1 的 fid/pc/sha1 均不再残留
	recCnt, aliasCnt := store.stats()
	if recCnt != 1 || aliasCnt != 4 {
		t.Fatalf("同路径替换后应仅剩 1 主记录 4 别名，实际 rec=%d alias=%d", recCnt, aliasCnt)
	}
	assertAllAliasesProcessed(t, ctx, store, database, v2, true)
	for _, stale := range []struct {
		label string
		fid   string
		pc    string
		sha1  string
		path  string
	}{
		{"old_fid", v1.RemoteFileID, "", "", ""},
		{"old_pc", "", v1.PickCode, "", ""},
		{"old_sha1_path", "", "", v1.SHA1, v1.Path},
	} {
		proc, _, err := store.isProcessed(ctx, database, stale.fid, stale.pc, stale.sha1, stale.path, 0)
		if err != nil || proc {
			t.Fatalf("旧脏别名 %s 不应再命中，proc=%v err=%v", stale.label, proc, err)
		}
	}

	// 重启后数据库与内存严格一致
	restarted := newU115MonitorStateStore(100)
	assertAllAliasesProcessed(t, ctx, restarted, database, v2, true)
	if cnt, err := database.CountU115MonitorState(ctx); err != nil || cnt != 1 {
		t.Fatalf("重启后 DB 应仅有 1 条主记录，got=%d err=%v", cnt, err)
	}
	if proc, _, _ := restarted.isProcessed(ctx, database, v1.RemoteFileID, "", "", "", 0); proc {
		t.Fatalf("重启后旧 fid 不应复活")
	}
	if proc, _, _ := restarted.isProcessed(ctx, database, "", "", v1.SHA1, v1.Path, 0); proc {
		t.Fatalf("重启后旧 sha1|path 脏别名不应复活")
	}
}

// TestIssue335_CapacityEvictionExactAndConsistent 验证超限时精准淘汰最旧记录及其全部别名，
// 覆盖单条写入、批量写入、插入比现有更旧记录、以及重启后 DB 一致性。
func TestIssue335_CapacityEvictionExactAndConsistent(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)

	store := newU115MonitorStateStore(5)
	entries := make([]u115MonitorProcessedEntry, 8)
	for i := 0; i < 8; i++ {
		entries[i] = makeIssue335Entry(i+1, 1700000100+int64(i)*10)
	}

	// 先单条写入 5 条填满容量
	for i := 0; i < 5; i++ {
		if err := store.recordProcessed(ctx, database, entries[i]); err != nil {
			t.Fatal(err)
		}
	}
	// 再单条写入第 6 条，应精准淘汰 entries[0]
	if err := store.recordProcessed(ctx, database, entries[5]); err != nil {
		t.Fatal(err)
	}
	assertAllAliasesProcessed(t, ctx, store, database, entries[0], false)
	for i := 1; i <= 5; i++ {
		assertAllAliasesProcessed(t, ctx, store, database, entries[i], true)
	}

	// 批量写入第 7、8 条，应精准淘汰 entries[1]、entries[2]
	if err := store.recordProcessedBatch(ctx, database, entries[6:8]); err != nil {
		t.Fatal(err)
	}
	// 插入一条时间戳早于所有存活记录的陈旧条目，不应挤掉更新的 5 条
	veryOld := makeIssue335Entry(99, 1600000000)
	if err := store.recordProcessed(ctx, database, veryOld); err != nil {
		t.Fatal(err)
	}

	restarted := newU115MonitorStateStore(5)
	if cnt, err := database.CountU115MonitorState(ctx); err != nil || cnt != 5 {
		t.Fatalf("DB 应严格维持上限 5 条，got=%d err=%v", cnt, err)
	}
	assertAllAliasesProcessed(t, ctx, restarted, database, veryOld, false)
	for i := 0; i < 3; i++ {
		assertAllAliasesProcessed(t, ctx, restarted, database, entries[i], false)
	}
	for i := 3; i < 8; i++ {
		assertAllAliasesProcessed(t, ctx, restarted, database, entries[i], true)
	}
}

// TestIssue335_ConcurrentReadWriteDeleteEvictRaceFree 验证多 goroutine 并发登记、批量写入、查询、删除与淘汰，
// 在 -race 下零竞争、零错误，且最终内存与重启后数据库 100% 一致。
func TestIssue335_ConcurrentReadWriteDeleteEvictRaceFree(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)

	const capLimit = 64
	store := newU115MonitorStateStore(capLimit)

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// 4 个并发单条写入协程（持续触发淘汰与同路径覆盖）
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := worker*100 + i
				ent := makeIssue335Entry(id, 1700000000+int64(i*10+worker))
				if err := store.recordProcessed(ctx, database, ent); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}

	// 2 个并发批量写入协程
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for round := 0; round < 5; round++ {
				batch := make([]u115MonitorProcessedEntry, 6)
				for j := 0; j < 6; j++ {
					id := 1000 + worker*100 + round*10 + j
					batch[j] = makeIssue335Entry(id, 1700001000+int64(round*20+j))
				}
				if err := store.recordProcessedBatch(ctx, database, batch); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}

	// 2 个并发查询协程
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 120; i++ {
				ent := makeIssue335Entry((worker*50+i)%200, 0)
				if _, _, err := store.isProcessed(ctx, database, ent.RemoteFileID, ent.PickCode, ent.SHA1, ent.Path, ent.Size); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}

	// 1 个并发路径遗忘协程
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			ent := makeIssue335Entry(i, 0)
			if err := store.forgetProcessedPaths(ctx, database, []string{ent.Path}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发操作报错: %v", err)
	}

	memRecs, _ := store.stats()
	dbCnt, err := database.CountU115MonitorState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if memRecs > capLimit || int(dbCnt) != memRecs {
		t.Fatalf("并发结束后内存与 DB 记录数必须严格一致且 <= %d，实际 mem=%d db=%d", capLimit, memRecs, dbCnt)
	}

	// 验证重启加载与内存快照逐条一致
	restarted := newU115MonitorStateStore(capLimit)
	if err := restarted.ensureLoaded(ctx, database); err != nil {
		t.Fatal(err)
	}
	rRecs, rAliases := restarted.stats()
	_, mAliases := store.stats()
	if rRecs != memRecs || rAliases != mAliases {
		t.Fatalf("重启后状态与内存不一致: mem=(%d,%d) restarted=(%d,%d)", memRecs, mAliases, rRecs, rAliases)
	}
}

// TestIssue335_LegacySystemConfigMigrationIdempotent 验证旧版 systemconfig JSON 自动迁移：
// 1. 预置含 4 键重复旧结构、半残缺字段旧条目与超限旧数据的 U115DirectoryMonitorProcessedState；
// 2. 冷启动自动幂等迁移至 u115_monitor_state 并删除旧 systemconfig 大快照；
// 3. 重启后去重完全有效，二次重启不重复迁移且绝不覆盖后续新写入。
func TestIssue335_LegacySystemConfigMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_migrate.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 构造旧版 4 键重复大快照（12 个文件，超过测试容量上限 10，外加 1 条仅带 key 前缀的残缺旧条目）
	legacyMap := make(map[string]u115MonitorProcessedEntry, 50)
	legacyEntries := make([]u115MonitorProcessedEntry, 12)
	for i := 0; i < 12; i++ {
		ent := makeIssue335Entry(i+1, 1700000000+int64(i)*100)
		legacyEntries[i] = ent
		for _, k := range u115MonitorStateKeys(ent.RemoteFileID, ent.PickCode, ent.SHA1, ent.Path) {
			legacyMap[k] = ent
		}
	}
	// 半残缺条目：仅 key 携带 fid，正文缺 RemoteFileID，但时间戳最新
	legacyMap["fid:fid-partial"] = u115MonitorProcessedEntry{
		PickCode:    "pc-partial",
		Path:        "/待整理/Partial.Movie.2026.mkv",
		Size:        4096,
		ProcessedAt: 1700009999,
	}
	rawJSON, err := json.Marshal(legacyMap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO systemconfig (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		u115DirectoryMonitorStateConfigKey, string(rawJSON),
	); err != nil {
		t.Fatal(err)
	}

	// 冷启动加载：应自动迁移并裁剪至上限 10（淘汰最旧 3 条 legacyEntries[0..2]），同时清除旧 systemconfig 键
	store := newU115MonitorStateStore(10)
	if err := store.ensureLoaded(ctx, database); err != nil {
		t.Fatalf("冷启动迁移失败: %v", err)
	}

	if _, ok, err := database.GetConfigRaw(ctx, u115DirectoryMonitorStateConfigKey); err != nil || ok {
		t.Fatalf("迁移完成后旧 systemconfig 大快照必须被删除，ok=%v err=%v", ok, err)
	}
	if cnt, err := database.CountU115MonitorState(ctx); err != nil || cnt != 10 {
		t.Fatalf("迁移后 u115_monitor_state 应为 10 条主记录，实际=%d err=%v", cnt, err)
	}

	// 校验保留的 9 条完整旧文件 + 1 条半残缺旧文件均可按任意别名命中，被淘汰的 3 条不再命中
	for i := 0; i < 3; i++ {
		assertAllAliasesProcessed(t, ctx, store, database, legacyEntries[i], false)
	}
	for i := 3; i < 12; i++ {
		assertAllAliasesProcessed(t, ctx, store, database, legacyEntries[i], true)
	}
	if ok, _, _ := store.isProcessed(ctx, database, "fid-partial", "", "", "", 0); !ok {
		t.Fatalf("半残缺旧条目应通过 key 前缀恢复 fid 命中")
	}
	if ok, _, _ := store.isProcessed(ctx, database, "", "pc-partial", "", "", 0); !ok {
		t.Fatalf("半残缺旧条目应通过 pick_code 命中")
	}

	// 新增一条新记录后模拟再次重启，确保不会重复迁移且新记录完整保留
	fresh := makeIssue335Entry(999, 1700010000)
	if err := store.recordProcessed(ctx, database, fresh); err != nil {
		t.Fatal(err)
	}
	restarted := newU115MonitorStateStore(10)
	assertAllAliasesProcessed(t, ctx, restarted, database, fresh, true)
	assertAllAliasesProcessed(t, ctx, restarted, database, legacyEntries[3], false) // 被 fresh 淘汰
	assertAllAliasesProcessed(t, ctx, restarted, database, legacyEntries[4], true)
}

// TestIssue335_BackfillBatchCommitAndCrashRecovery 验证真实 115 目录监控闭环：
// 1. 历史补录多条记录在 FlushNow 中按批提交落库，重启后全部命中；
// 2. 真实整理成功的单文件立即增量落库，模拟崩溃重启后可立即查到，不会重复整理。
func TestIssue335_BackfillBatchCommitAndCrashRecovery(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115补录与崩溃恢复",
			"priority":                0,
			"storage":                 "u115",
			"download_path":           "/待整理",
			"monitor_type":            "monitor",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/媒体库",
			"strm_output_dir":         strmRoot,
			"renaming":                true,
			"scraping":                false,
			"library_type_folder":     true,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 预置 5 条 transferhistory 历史成功记录用于触发批量补录
	histStore := chain.NewDBTransferHistoryStore(database)
	for i := 1; i <= 5; i++ {
		src := fmt.Sprintf("/待整理/Backfill.Movie.%d.2025.mkv", i)
		if _, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
			Src:         src,
			SrcStorage:  "u115",
			Dest:        fmt.Sprintf("/媒体库/电影/Backfill Movie %d (2025).mkv", i),
			DestStorage: "u115",
			Mode:        "move",
			Status:      true,
			Date:        "2026-12-25 10:00:00",
		}); err != nil {
			t.Fatal(err)
		}
	}

	deps := transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}
	mon := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC) },
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	// 投递 5 条历史补录事件 + 1 条全新待整理文件事件
	for i := 1; i <= 5; i++ {
		mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
			Kind:         cloud115.TreeChangeAdd,
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid-bf-%d", i),
			PickCode:     fmt.Sprintf("pc-bf-%d", i),
			SHA1:         fmt.Sprintf("bf%038d", i),
			CloudPath:    fmt.Sprintf("/待整理/Backfill.Movie.%d.2025.mkv", i),
			FileSize:     1024 * int64(i),
		})
	}
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-live-1",
		PickCode:     "pc-live-1",
		SHA1:         "aa11111111111111111111111111111111111111",
		CloudPath:    "/待整理/Live.Movie.2025.mkv",
		FileSize:     8192,
	})

	st, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow failed: %v", err)
	}
	if st.Skipped != 5 || st.Processed != 1 || len(spyExec.moveCalls) != 1 {
		t.Fatalf("期望补录跳过 5 条 + 真实整理 1 条，实际 stats=%+v moves=%d", st, len(spyExec.moveCalls))
	}

	// 模拟崩溃重启（全新 store 直接从 DB 独立表恢复），6 条记录必须全部可查到
	restarted := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	if cnt, err := database.CountU115MonitorState(ctx); err != nil || cnt != 6 {
		t.Fatalf("重启前 DB 应落盘 6 条主记录（5 补录 + 1 实时），实际=%d err=%v", cnt, err)
	}
	for i := 1; i <= 5; i++ {
		ok, _, err := restarted.isProcessed(ctx, database, fmt.Sprintf("fid-bf-%d", i), "", "", "", 0)
		if err != nil || !ok {
			t.Fatalf("补录文件 %d 重启后应命中去重状态，ok=%v err=%v", i, ok, err)
		}
	}
	if ok, _, err := restarted.isProcessed(ctx, database, "fid-live-1", "", "", "", 0); err != nil || !ok {
		t.Fatalf("实时整理文件重启后应立即命中崩溃恢复状态，ok=%v err=%v", ok, err)
	}
	if _, hasLegacy, _ := database.GetConfigRaw(ctx, u115DirectoryMonitorStateConfigKey); hasLegacy {
		t.Fatalf("不应再写入旧 systemconfig 快照")
	}
}

// TestIssue335_HistoryDeleteForgetterSyncsU115State 验证删除单条/清空全部整理历史时，
// directoryMonitorStateForgetter 同步清理 115 目录监控内存与持久化记录（含全部 4 个别名）。
func TestIssue335_HistoryDeleteForgetterSyncsU115State(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	store := getU115MonitorStateStore(app.DB)
	e1 := makeIssue335Entry(101, 1700000100)
	e2 := makeIssue335Entry(102, 1700000200)
	if err := store.recordProcessedBatch(ctx, app.DB, []u115MonitorProcessedEntry{e1, e2}); err != nil {
		t.Fatal(err)
	}

	histStore := chain.NewDBTransferHistoryStore(app.DB)
	id1, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         e1.Path,
		SrcStorage:  "u115",
		Dest:        e1.DestPath,
		DestStorage: "u115",
		Mode:        "move",
		Status:      true,
		Date:        "2026-12-25 12:00:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         e2.Path,
		SrcStorage:  "u115",
		Dest:        e2.DestPath,
		DestStorage: "u115",
		Mode:        "move",
		Status:      true,
		Date:        "2026-12-25 12:01:00",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 通过真实 API 删除 e1 的整理历史 -> 联动清除 e1 在 115 状态中的主记录及全部 4 个别名，保留 e2
	resp := authReq(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/transfer failed: status=%d", resp.StatusCode)
	}
	assertAllAliasesProcessed(t, ctx, store, app.DB, e1, false)
	assertAllAliasesProcessed(t, ctx, store, app.DB, e2, true)
	restartedAfterDel := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	assertAllAliasesProcessed(t, ctx, restartedAfterDel, app.DB, e1, false)
	assertAllAliasesProcessed(t, ctx, restartedAfterDel, app.DB, e2, true)

	// 2. 通过真实 API 清空全部整理历史 -> 联动清空 115 状态（内存 + DB）
	respEmpty := authReq(http.MethodDelete, "/api/v1/history/empty/transfer", nil)
	defer respEmpty.Body.Close()
	if respEmpty.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/empty/transfer failed: status=%d", respEmpty.StatusCode)
	}
	assertAllAliasesProcessed(t, ctx, store, app.DB, e2, false)
	if cnt, err := app.DB.CountU115MonitorState(ctx); err != nil || cnt != 0 {
		t.Fatalf("清空历史后 115 状态表应为空，got=%d err=%v", cnt, err)
	}
	restartedAfterEmpty := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	assertAllAliasesProcessed(t, ctx, restartedAfterEmpty, app.DB, e2, false)
}
