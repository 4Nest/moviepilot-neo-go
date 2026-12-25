package db

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openIssue336TestDB(t *testing.T) *DB {
	t.Helper()
	database, err := Open(context.Background(), Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue336.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// TestIssue336_ConfigSnapshotDecouplesRuntimeStateAndReadYourWrites 验证：
// 1. 写入/删除运行状态键不失效常规配置快照缓存；
// 2. 常规配置写入后立即写后可见；
// 3. 运行状态键仍可通过 GetConfig / GetConfigRaw 正常读写，且 ListConfigs / ListConfigsByPrefix 不被污染；
// 4. 返回值深拷贝隔离（外部修改不影响快照缓存）；
// 5. 监控状态中超出 float64(2^53) 精度的 64 位整数经 GetConfigRaw 无损往返。
func TestIssue336_ConfigSnapshotDecouplesRuntimeStateAndReadYourWrites(t *testing.T) {
	ctx := context.Background()
	database := openIssue336TestDB(t)

	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "RegularNested", map[string]any{
		"name":  "alpha",
		"items": []any{"a", "b"},
	}); err != nil {
		t.Fatal(err)
	}

	// 首次读取填充常规配置快照
	val, ok, err := database.GetConfig(ctx, "Env:TMDB_LOCALE")
	if err != nil || !ok || val != "zh-CN" {
		t.Fatalf("首次读取 Env:TMDB_LOCALE 异常: val=%#v ok=%v err=%v", val, ok, err)
	}
	genAfterWarm := database.configCacheGen.Load()
	loadsAfterWarm := database.configSnapshotLoads.Load()
	if database.configCache.Load() == nil {
		t.Fatalf("预热后 configCache 应已填充")
	}

	// 写入包含超大 64 位整数的本地与 115 监控状态，以及高频游标键
	type localFP struct {
		Path          string `json:"path"`
		Size          int64  `json:"size"`
		MtimeUnixNano int64  `json:"mtime_unix_nano"`
		ProcessedAt   int64  `json:"processed_at"`
	}
	type u115Entry struct {
		RemoteFileID string `json:"remote_file_id"`
		PickCode     string `json:"pick_code"`
		Size         int64  `json:"size"`
		ProcessedAt  int64  `json:"processed_at"`
	}
	const (
		bigMtimeNano int64 = 1770000000123456789 // > 2^53 (9007199254740992)
		bigSize      int64 = (1 << 53) + 12345
		bigProcessed int64 = (1 << 53) + 67891
	)
	localState := map[string]localFP{
		"/media/movies/demo.mkv": {
			Path:          "/media/movies/demo.mkv",
			Size:          bigSize,
			MtimeUnixNano: bigMtimeNano,
			ProcessedAt:   bigProcessed,
		},
	}
	u115State := map[string]u115Entry{
		"fid:9007199254740993": {
			RemoteFileID: "9007199254740993",
			PickCode:     "pc_test_001",
			Size:         bigSize,
			ProcessedAt:  bigProcessed,
		},
	}

	if err := database.SetConfig(ctx, "DirectoryMonitorProcessedState", localState); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "U115DirectoryMonitorProcessedState", u115State); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Cloud115LifeCursor:u115", int64(9007199254740997)); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "NotificationReadState", map[string]any{"admin": map[string]any{"read_before_id": 42}}); err != nil {
		t.Fatal(err)
	}

	// 写入上述运行状态键不得失效常规配置快照
	if gotGen := database.configCacheGen.Load(); gotGen != genAfterWarm {
		t.Fatalf("写入运行状态键不应递增 configCacheGen: before=%d after=%d", genAfterWarm, gotGen)
	}
	if database.configCache.Load() == nil {
		t.Fatalf("写入运行状态键不应清空 configCache")
	}
	if gotLoads := database.configSnapshotLoads.Load(); gotLoads != loadsAfterWarm {
		t.Fatalf("写入运行状态键不应触发快照重载: before=%d after=%d", loadsAfterWarm, gotLoads)
	}

	// 校验 64 位大整数经 GetConfigRaw 反序列化精度无损
	rawLocal, ok, err := database.GetConfigRaw(ctx, "DirectoryMonitorProcessedState")
	if err != nil || !ok {
		t.Fatalf("GetConfigRaw(DirectoryMonitorProcessedState) 失败: ok=%v err=%v", ok, err)
	}
	var gotLocal map[string]localFP
	if err := json.Unmarshal([]byte(rawLocal), &gotLocal); err != nil {
		t.Fatalf("反序列化本地监控状态失败: %v", err)
	}
	fp := gotLocal["/media/movies/demo.mkv"]
	if fp.MtimeUnixNano != bigMtimeNano || fp.Size != bigSize || fp.ProcessedAt != bigProcessed {
		t.Fatalf("64 位整数精度受损: got=%+v want=(mtime=%d size=%d processed=%d)", fp, bigMtimeNano, bigSize, bigProcessed)
	}

	raw115, ok, err := database.GetConfigRaw(ctx, "U115DirectoryMonitorProcessedState")
	if err != nil || !ok {
		t.Fatalf("GetConfigRaw(U115DirectoryMonitorProcessedState) 失败: ok=%v err=%v", ok, err)
	}
	var got115 map[string]u115Entry
	if err := json.Unmarshal([]byte(raw115), &got115); err != nil {
		t.Fatalf("反序列化 115 监控状态失败: %v", err)
	}
	ent := got115["fid:9007199254740993"]
	if ent.Size != bigSize || ent.ProcessedAt != bigProcessed || ent.RemoteFileID != "9007199254740993" {
		t.Fatalf("115 监控状态 64 位整数精度受损: got=%+v", ent)
	}

	// 运行状态键通过 GetConfig 仍可按需读取，且不会进入常规配置快照
	if directVal, directOK, derr := database.GetConfig(ctx, "DirectoryMonitorProcessedState"); derr != nil || !directOK || directVal == nil {
		t.Fatalf("GetConfig 直查运行状态键异常: ok=%v err=%v", directOK, derr)
	}
	if curVal, curOK, cerr := database.GetConfig(ctx, "Cloud115LifeCursor:u115"); cerr != nil || !curOK || curVal == nil {
		t.Fatalf("GetConfig 直查 Cloud115LifeCursor 异常: val=%#v ok=%v err=%v", curVal, curOK, cerr)
	}

	// 常规配置写入后触发失效并立即写后可见；重建快照仍不包含运行状态键
	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "en-US"); err != nil {
		t.Fatal(err)
	}
	if database.configCache.Load() != nil {
		t.Fatalf("写入常规配置后应立即失效 configCache")
	}
	val2, ok, err := database.GetConfig(ctx, "Env:TMDB_LOCALE")
	if err != nil || !ok || val2 != "en-US" {
		t.Fatalf("写后可见校验失败: val=%#v ok=%v err=%v", val2, ok, err)
	}
	allRegular, err := database.ListConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, hiddenKey := range []string{
		"DirectoryMonitorProcessedState",
		"U115DirectoryMonitorProcessedState",
		"Cloud115LifeCursor:u115",
		"NotificationReadState",
	} {
		if _, leaked := allRegular[hiddenKey]; leaked {
			t.Fatalf("常规快照 ListConfigs 不应包含运行状态键 %s", hiddenKey)
		}
	}

	// 返回值深拷贝隔离：修改 GetConfig / ListConfigs / ListConfigsByPrefix 返回值不影响缓存
	nested1, ok, err := database.GetConfig(ctx, "RegularNested")
	if err != nil || !ok {
		t.Fatalf("读取 RegularNested 失败: ok=%v err=%v", ok, err)
	}
	m1 := nested1.(map[string]any)
	m1["name"] = "mutated"
	m1["items"].([]any)[0] = "mutated_item"

	nested2, ok, err := database.GetConfig(ctx, "RegularNested")
	if err != nil || !ok {
		t.Fatalf("再次读取 RegularNested 失败: ok=%v err=%v", ok, err)
	}
	m2 := nested2.(map[string]any)
	if m2["name"] != "alpha" || m2["items"].([]any)[0] != "a" {
		t.Fatalf("返回值修改污染了内部快照缓存: got=%#v", m2)
	}

	// 运行状态键 nil 值语义与删除不失效常规缓存
	genBeforeDel := database.configCacheGen.Load()
	if err := database.SetConfig(ctx, "DirectoryMonitorProcessedState", nil); err != nil {
		t.Fatal(err)
	}
	if vNil, okNil, errNil := database.GetConfig(ctx, "DirectoryMonitorProcessedState"); errNil != nil || !okNil || vNil != nil {
		t.Fatalf("运行状态键写入 nil 后 GetConfig 应返回 (nil, true, nil)，实际=(%#v, %v, %v)", vNil, okNil, errNil)
	}
	if err := database.DeleteConfig(ctx, "DirectoryMonitorProcessedState"); err != nil {
		t.Fatal(err)
	}
	if _, okAfterDel, errDel := database.GetConfig(ctx, "DirectoryMonitorProcessedState"); errDel != nil || okAfterDel {
		t.Fatalf("删除运行状态键后 GetConfig 应返回 ok=false，实际 ok=%v err=%v", okAfterDel, errDel)
	}
	if gotGen := database.configCacheGen.Load(); gotGen != genBeforeDel {
		t.Fatalf("删除运行状态键不应失效常规配置缓存: before=%d after=%d", genBeforeDel, gotGen)
	}
}

// TestIssue336_ConcurrentGetConfigSingleflightCoalescing 验证同一代缓存失效后，
// 多个并发 GetConfig 仅触发一次数据库查询与快照构建。
func TestIssue336_ConcurrentGetConfigSingleflightCoalescing(t *testing.T) {
	ctx := context.Background()
	database := openIssue336TestDB(t)

	if err := database.SetConfig(ctx, "SmallSetting", map[string]any{"enabled": true, "mode": "fast"}); err != nil {
		t.Fatal(err)
	}

	// 注入屏障确保 12 个并发读在首次加载完成前全部入队合并
	queryStarted := make(chan struct{}, 1)
	releaseQuery := make(chan struct{})
	database.testConfigSnapshotAfterQueryHook = func() {
		select {
		case queryStarted <- struct{}{}:
		default:
		}
		<-releaseQuery
	}
	defer func() { database.testConfigSnapshotAfterQueryHook = nil }()

	loadsBefore := database.configSnapshotLoads.Load()
	const workers = 12
	var (
		wg        sync.WaitGroup
		startGate = make(chan struct{})
		errs      = make(chan error, workers)
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startGate
			v, ok, err := database.GetConfig(ctx, "SmallSetting")
			if err != nil {
				errs <- err
				return
			}
			if !ok {
				errs <- fmt.Errorf("worker %d 未读到 SmallSetting", id)
				return
			}
			m, isMap := v.(map[string]any)
			if !isMap || m["mode"] != "fast" {
				errs <- fmt.Errorf("worker %d 返回值异常: %#v", id, v)
				return
			}
			// 验证每个并发调用方拿到的是独立副本
			m["mode"] = fmt.Sprintf("mut-%d", id)
		}(i)
	}

	close(startGate)
	<-queryStarted
	// 短暂等待其余 goroutine 全部挂入同代 singleflight 等待队列，确保真实覆盖合并唤醒路径
	time.Sleep(5 * time.Millisecond)
	close(releaseQuery)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
	loadsDelta := database.configSnapshotLoads.Load() - loadsBefore
	if loadsDelta != 1 {
		t.Fatalf("同代 %d 个并发 GetConfig 期望仅触发 1 次快照加载，实际=%d", workers, loadsDelta)
	}
}

// TestIssue336_ConcurrentWriteDuringSnapshotLoadNoStaleOverwrite 验证：
// 在快照查询尚未完成时发生并发 SetConfig，新读取能立即读到新值（写后可见），
// 且较慢的旧快照完成后绝不会覆盖新代缓存。
func TestIssue336_ConcurrentWriteDuringSnapshotLoadNoStaleOverwrite(t *testing.T) {
	ctx := context.Background()
	database := openIssue336TestDB(t)

	if err := database.SetConfig(ctx, "RaceKey", "v1"); err != nil {
		t.Fatal(err)
	}

	firstQueryReached := make(chan struct{})
	releaseFirstQuery := make(chan struct{})
	var hooked atomic.Bool
	database.testConfigSnapshotAfterQueryHook = func() {
		if hooked.CompareAndSwap(false, true) {
			close(firstQueryReached)
			<-releaseFirstQuery
		}
	}
	defer func() { database.testConfigSnapshotAfterQueryHook = nil }()

	// 1. 读协程 R1 在旧代开始加载快照（已从 SQLite 读到 v1，阻塞在写回缓存之前）
	r1Done := make(chan any, 1)
	r1Err := make(chan error, 1)
	go func() {
		v, _, err := database.GetConfig(ctx, "RaceKey")
		r1Err <- err
		r1Done <- v
	}()
	<-firstQueryReached

	// 2. 并发写入新值 v2（递增 gen 并清空 flight）
	if err := database.SetConfig(ctx, "RaceKey", "v2"); err != nil {
		t.Fatal(err)
	}

	// 3. 写后立即读取 R2：必须直接加载新代快照拿到 v2，绝不阻塞或复用 R1 的旧 flight
	v2, ok, err := database.GetConfig(ctx, "RaceKey")
	if err != nil || !ok || v2 != "v2" {
		t.Fatalf("写后可见失败：期望 v2，实际=(%#v, %v, %v)", v2, ok, err)
	}

	// 4. 放行旧代 R1 完成，确认旧快照 v1 绝不覆盖新代缓存 v2
	close(releaseFirstQuery)
	if err := <-r1Err; err != nil {
		t.Fatalf("R1 读取失败: %v", err)
	}
	if r1Val := <-r1Done; r1Val != "v1" {
		t.Fatalf("R1 应返回其读取时刻的 v1，实际=%#v", r1Val)
	}

	// 5. 缓存中必须依然是 v2
	afterVal, ok, err := database.GetConfig(ctx, "RaceKey")
	if err != nil || !ok || afterVal != "v2" {
		t.Fatalf("旧快照覆盖了新代缓存：期望 v2，实际=(%#v, %v, %v)", afterVal, ok, err)
	}
}

// TestIssue336_HighConcurrencyReadWriteStress 在 -race 下验证多读者与多写者交错读写无竞态、最终写后可见。
func TestIssue336_HighConcurrencyReadWriteStress(t *testing.T) {
	ctx := context.Background()
	database := openIssue336TestDB(t)

	if err := database.SetConfig(ctx, "StressKey", "init"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:STRESS_ENV", "init"); err != nil {
		t.Fatal(err)
	}

	const rounds = 40
	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// 写者 1：持续写常规配置
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			v := "val-" + strconv.Itoa(i)
			if err := database.SetConfig(ctx, "StressKey", v); err != nil {
				errCh <- err
				return
			}
			got, ok, err := database.GetConfig(ctx, "StressKey")
			if err != nil || !ok || got != v {
				errCh <- fmt.Errorf("写后可见失败: round=%d want=%s got=%#v ok=%v err=%v", i, v, got, ok, err)
				return
			}
		}
	}()

	// 写者 2：并发写运行状态键
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := database.SetConfig(ctx, "DirectoryMonitorProcessedState", map[string]any{
				"k": map[string]any{"size": int64(i)},
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// 多个并发读者
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if _, _, err := database.GetConfig(ctx, "StressKey"); err != nil {
					errCh <- err
					return
				}
				if _, err := database.ListConfigsByPrefix(ctx, "Env:"); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	finalVal, ok, err := database.GetConfig(ctx, "StressKey")
	wantFinal := "val-" + strconv.Itoa(rounds-1)
	if err != nil || !ok || finalVal != wantFinal {
		t.Fatalf("最终状态不一致: want=%s got=%#v ok=%v err=%v", wantFinal, finalVal, ok, err)
	}
}

// TestIssue336_ListConfigsByPrefixSkipsUnrelatedDeepCopy 验证按前缀查询仅深拷贝匹配项，
// 避免复制大量无关的大配置对象。
func TestIssue336_ListConfigsByPrefixSkipsUnrelatedDeepCopy(t *testing.T) {
	ctx := context.Background()
	database := openIssue336TestDB(t)

	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:ADVANCED_MODE", true); err != nil {
		t.Fatal(err)
	}
	// 写入大量与 Env: 无关的复杂嵌套对象
	bigList := make([]any, 0, 300)
	for i := 0; i < 300; i++ {
		bigList = append(bigList, map[string]any{
			"id":    fmt.Sprintf("rule-%d", i),
			"name":  fmt.Sprintf("Filter Rule %d", i),
			"tags":  []any{"4k", "hdr", "remux"},
			"extra": map[string]any{"priority": i, "enabled": true},
		})
	}
	if err := database.SetConfig(ctx, "StructuredFilterProfiles", bigList); err != nil {
		t.Fatal(err)
	}

	// 预热快照
	envOnly, err := database.ListConfigsByPrefix(ctx, "Env:")
	if err != nil {
		t.Fatal(err)
	}
	if len(envOnly) != 2 || envOnly["Env:TMDB_LOCALE"] != "zh-CN" || envOnly["Env:ADVANCED_MODE"] != true {
		t.Fatalf("ListConfigsByPrefix(Env:) 返回异常: %#v", envOnly)
	}
	if _, leaked := envOnly["StructuredFilterProfiles"]; leaked {
		t.Fatalf("ListConfigsByPrefix(Env:) 不应包含非 Env: 键")
	}

	prefixAllocs := testing.AllocsPerRun(50, func() {
		_, err := database.ListConfigsByPrefix(ctx, "Env:")
		if err != nil {
			t.Fatal(err)
		}
	})
	fullAllocs := testing.AllocsPerRun(50, func() {
		_, err := database.ListConfigs(ctx)
		if err != nil {
			t.Fatal(err)
		}
	})
	if prefixAllocs*10 >= fullAllocs {
		t.Fatalf("ListConfigsByPrefix 应大幅减少无关对象深拷贝分配: prefixAllocs=%.1f fullAllocs=%.1f", prefixAllocs, fullAllocs)
	}
}
