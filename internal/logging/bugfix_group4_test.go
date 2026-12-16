package logging

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// BUG-262：WriteDiagnosticZip 对超过 4MiB 的活跃日志与 .zst 归档必须按换行边界截断，导出每行皆为合法 JSONL。
func TestBUG262_DiagnosticZipAlignsLineBoundariesForOversizedFiles(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(Config{
		LogDir:         dir,
		DefaultLevel:   "INFO",
		RingCapacity:   200,
		RotateMaxBytes: 64 * 1024 * 1024, // 64MiB，先生成 >4MiB 的单个活跃文件
		MaxTotalBytes:  200 * 1024 * 1024,
		BurstThreshold: 100000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 写入约 5.5MiB 活跃 system.jsonl（每条约 2KB，不同 payload 避免折叠）
	payload := strings.Repeat("x", 1800)
	for i := 0; i < 3100; i++ {
		mgr.EmitDirect(context.Background(), domain.ScopeSystem, slog.LevelInfo, payload, map[string]any{"idx": i})
	}
	if err := mgr.Flush(); err != nil {
		t.Fatal(err)
	}

	// 额外构造一份解压后 >4MiB 的 .jsonl.zst 归档文件，验证归档导出路径同样按行对齐截断
	activePath := filepath.Join(dir, "scopes", "system.jsonl")
	st, err := os.Stat(activePath)
	if err != nil || st.Size() <= 4*1024*1024 {
		t.Fatalf("前置条件失败：活跃 system.jsonl 大小应 > 4MiB，实际=%v err=%v", st, err)
	}
	zstPath := filepath.Join(dir, "scopes", "system.20261216_010101.000001_000001.jsonl.zst")
	if err := compressFileToZstd(activePath, zstPath); err != nil {
		t.Fatalf("构造测试 .zst 归档失败: %v", err)
	}

	var zipBuf bytes.Buffer
	if err := mgr.WriteDiagnosticZip(&zipBuf, domain.ScopeSystem); err != nil {
		t.Fatalf("WriteDiagnosticZip 失败: %v", err)
	}
	if err := mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("解压诊断 ZIP 失败: %v", err)
	}

	const maxBytesPerEntry = 4 * 1024 * 1024
	checkedActive := false
	checkedArchive := false
	for _, f := range zr.File {
		if !strings.HasSuffix(f.Name, ".jsonl") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 || len(raw) > maxBytesPerEntry {
			t.Fatalf("条目 %s 大小异常: len=%d (上限 %d)", f.Name, len(raw), maxBytesPerEntry)
		}
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		lineNo := 0
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			lineNo++
			if !json.Valid(line) {
				prefix := string(line)
				if len(prefix) > 80 {
					prefix = prefix[:80]
				}
				t.Fatalf("BUG-262 回归：条目 %s 第 %d 行不是合法 JSON (len=%d prefix=%q)", f.Name, lineNo, len(line), prefix)
			}
		}
		if lineNo == 0 {
			t.Fatalf("条目 %s 未包含任何完整 JSONL 行", f.Name)
		}
		if f.Name == "system.jsonl" {
			checkedActive = true
		} else {
			checkedArchive = true
		}
	}
	if !checkedActive || !checkedArchive {
		t.Fatalf("应同时校验活跃与归档 JSONL 条目: active=%v archive=%v", checkedActive, checkedArchive)
	}
}

// BUG-267：单板块 ClearScope 必须级联清理 all/system 镜像 ring、磁盘活跃与归档文件及 trace 索引，不误删其他板块日志。
func TestBUG267_ClearScopeCascadesMirrorsAndTraceIndex(t *testing.T) {
	// 子场景 1：仅 download 写 ERROR，清理后 all/system 的查询、trace 与 1h 错误角标必须彻底归零
	t.Run("single_download_error_clears_all_mirrors_and_badges", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := NewManager(Config{
			LogDir:         dir,
			DefaultLevel:   "INFO",
			RingCapacity:   200,
			RotateMaxBytes: 1024 * 1024,
			BurstThreshold: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mgr.Close(context.Background()) }()

		ctx := WithTraceID(context.Background(), "trace-dl-only")
		mgr.EmitDirect(ctx, domain.ScopeDownload, slog.LevelError, "download boom", nil)
		_ = mgr.Flush()

		if _, err := mgr.ClearScope(domain.ScopeDownload); err != nil {
			t.Fatalf("ClearScope(download) 失败: %v", err)
		}

		for _, sc := range []string{domain.ScopeDownload, domain.ScopeAll, domain.ScopeSystem} {
			res, err := mgr.Query(domain.LogQueryParams{Scope: sc, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Items) != 0 {
				t.Fatalf("BUG-267 回归：ClearScope(download) 后 Query(%s) 期望 0，实际=%d", sc, len(res.Items))
			}
		}
		if traceItems := mgr.QueryByTraceID("trace-dl-only", 50); len(traceItems) != 0 {
			t.Fatalf("BUG-267 回归：ClearScope(download) 后 QueryByTraceID 期望 0，实际=%d", len(traceItems))
		}
		for _, st := range mgr.ScopesStatus() {
			if st.Scope == domain.ScopeDownload || st.Scope == domain.ScopeAll || st.Scope == domain.ScopeSystem {
				if st.ErrorCount1h != 0 || st.TotalBuffered != 0 {
					t.Fatalf("BUG-267 回归：ScopesStatus(%s) 角标与缓冲应归零，实际=%+v", st.Scope, st)
				}
			}
		}
	})

	// 子场景 2：多板块共存且含已归档 .jsonl.zst，清 download 绝不误删 system/subscribe 日志
	t.Run("preserves_other_scopes_across_active_and_zst_archives", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := NewManager(Config{
			LogDir:         dir,
			DefaultLevel:   "INFO",
			RingCapacity:   200,
			RotateMaxBytes: 400, // 迫使 all / system 产生 .jsonl.zst 归档
			BurstThreshold: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mgr.Close(context.Background()) }()

		dlCtx := WithTraceID(context.Background(), "trace-dl-mix")
		sysCtx := WithTraceID(context.Background(), "trace-sys-keep")

		for i := 0; i < 6; i++ {
			mgr.EmitDirect(dlCtx, domain.ScopeDownload, slog.LevelError, "dl error line", map[string]any{"i": i})
			mgr.EmitDirect(sysCtx, domain.ScopeSystem, slog.LevelError, "sys native error line", map[string]any{"i": i})
			mgr.EmitDirect(context.Background(), domain.ScopeSubscribe, slog.LevelInfo, "sub keep line", map[string]any{"i": i})
		}
		_ = mgr.Flush()

		if _, err := mgr.ClearScope(domain.ScopeDownload); err != nil {
			t.Fatalf("ClearScope(download) 失败: %v", err)
		}

		// download 必须彻底为空，all/system 中不得残留任何 Scope=="download" 记录
		allRes, err := mgr.Query(domain.LogQueryParams{Scope: domain.ScopeAll, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		var sawSys, sawSub int
		for _, rec := range allRes.Items {
			if rec.Scope == domain.ScopeDownload {
				t.Fatalf("BUG-267 回归：all 中仍残留已清 download 记录: %+v", rec)
			}
			if rec.Scope == domain.ScopeSystem {
				sawSys++
			}
			if rec.Scope == domain.ScopeSubscribe {
				sawSub++
			}
		}
		if sawSys != 6 || sawSub != 6 {
			t.Fatalf("清理 download 不得误删其他板块：期望 sys=6 sub=6，实际 sys=%d sub=%d", sawSys, sawSub)
		}

		sysRes, err := mgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		if len(sysRes.Items) != 6 {
			t.Fatalf("system 应精确保留原生 6 条日志且不含 download 镜像，实际=%d", len(sysRes.Items))
		}
		for _, rec := range sysRes.Items {
			if rec.Scope != domain.ScopeSystem {
				t.Fatalf("system 中残留非 system 记录: %+v", rec)
			}
		}
		if got := mgr.QueryByTraceID("trace-dl-mix", 50); len(got) != 0 {
			t.Fatalf("已清 download 的 trace 应为 0，实际=%d", len(got))
		}
		if got := mgr.QueryByTraceID("trace-sys-keep", 50); len(got) != 6 {
			t.Fatalf("未清 system 的 trace 应保留 6 条，实际=%d", len(got))
		}
	})
}

// BUG-268：轮转压缩后活跃文件为空并重启（含正常重启与丢失 seq_state.json 崩溃场景），nextSeq 必须从持久化状态与最新 .zst 归档恢复。
func TestBUG268_RestartSeedsSeqFromStateAndZstArchive(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		LogDir:         dir,
		DefaultLevel:   "INFO",
		RingCapacity:   100,
		RotateMaxBytes: 256,
		MaxTotalBytes:  50 * 1024 * 1024,
		BurstThreshold: 1000,
	}

	mgr1, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		mgr1.EmitDirect(context.Background(), domain.ScopeSystem, slog.LevelInfo, strings.Repeat("Z", 120), map[string]any{"i": i})
		_ = mgr1.Flush()
	}
	oldMaxSeq := mgr1.nextSeq.Load()
	if err := mgr1.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 强制把所有活跃 .jsonl 截断为空，模拟轮转刚完成活跃文件为空的极端状态
	entries, err := os.ReadDir(filepath.Join(dir, "scopes"))
	if err != nil {
		t.Fatal(err)
	}
	var zstFound int
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl.zst") {
			zstFound++
		}
		if strings.HasSuffix(e.Name(), ".jsonl") && !strings.HasSuffix(e.Name(), rotatingFileSuffix) {
			if err := os.Truncate(filepath.Join(dir, "scopes", e.Name()), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	if zstFound == 0 {
		t.Fatalf("前置条件失败：未生成任何 .jsonl.zst 归档")
	}

	// 1. 正常重启（带 seq_state.json）
	mgr2, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := mgr2.nextSeq.Load(); got < oldMaxSeq {
		t.Fatalf("BUG-268 回归：重启后 nextSeq=%d < oldMaxSeq=%d", got, oldMaxSeq)
	}
	mgr2.EmitDirect(context.Background(), domain.ScopeSystem, slog.LevelInfo, "fresh after restart", nil)
	_ = mgr2.Flush()
	freshRes, err := mgr2.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, AfterSeq: oldMaxSeq, Limit: 20})
	if err != nil || len(freshRes.Items) != 1 || freshRes.Items[0].Seq <= oldMaxSeq {
		t.Fatalf("BUG-268 回归：AfterSeq=%d 查询新日志失败: items=%+v err=%v", oldMaxSeq, freshRes.Items, err)
	}
	seqAfterMgr2 := mgr2.nextSeq.Load()
	if err := mgr2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 2. 模拟 kill -9 未落盘 seq_state.json：删除 seq_state.json 且清空活跃文件，仅剩 .jsonl.zst
	_ = os.Remove(filepath.Join(dir, "scopes", "seq_state.json"))
	entries2, _ := os.ReadDir(filepath.Join(dir, "scopes"))
	for _, e := range entries2 {
		if strings.HasSuffix(e.Name(), ".jsonl") && !strings.HasSuffix(e.Name(), rotatingFileSuffix) {
			_ = os.Truncate(filepath.Join(dir, "scopes", e.Name()), 0)
		}
	}

	mgr3, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr3.Close(context.Background()) }()
	// 归档里保存着至少到 oldMaxSeq（mgr1 的全部归档）的序列号
	if got := mgr3.nextSeq.Load(); got < oldMaxSeq {
		t.Fatalf("BUG-268 回归：无 seq_state.json 时未从 .jsonl.zst 恢复 Seq: got=%d oldMaxSeq=%d seqAfterMgr2=%d", got, oldMaxSeq, seqAfterMgr2)
	}
}

// BUG-269：复合游标 (BeforeTsMs, BeforeSeq) 与兼容旧版仅传 BeforeSeq 在时钟倒挂时必须完整翻页且不跳过任何更早记录。
func TestBUG269_CompositeCursorHandlesClockJumpAndLegacyBeforeSeq(t *testing.T) {
	dir := t.TempDir()
	scopesDir := filepath.Join(dir, "scopes")
	if err := os.MkdirAll(scopesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 构造时间戳与 Seq 倒挂的 3 条合法记录（seq=1 最新，seq=2 次之，seq=3 最早）
	recs := []domain.LogRecord{
		{Seq: 1, TimestampMs: 1700000200000, Timestamp: time.UnixMilli(1700000200000).UTC().Format(time.RFC3339Nano), Level: "INFO", Scope: domain.ScopeSystem, Message: "newest-seq1"},
		{Seq: 2, TimestampMs: 1700000100000, Timestamp: time.UnixMilli(1700000100000).UTC().Format(time.RFC3339Nano), Level: "INFO", Scope: domain.ScopeSystem, Message: "middle-seq2"},
		{Seq: 3, TimestampMs: 1700000050000, Timestamp: time.UnixMilli(1700000050000).UTC().Format(time.RFC3339Nano), Level: "INFO", Scope: domain.ScopeSystem, Message: "oldest-seq3"},
	}
	var buf bytes.Buffer
	for _, r := range recs {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(scopesDir, "system.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(Config{LogDir: dir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close(context.Background()) }()

	// 1. 复合游标 QueryWithCursor(BeforeTsMs, BeforeSeq) 逐页翻完全部 3 条
	p1, err := mgr.QueryWithCursor(QueryOptions{LogQueryParams: domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 1}})
	if err != nil || len(p1.Items) != 1 || p1.Items[0].Seq != 1 || !p1.HasMore || p1.NextCursor != 1 || p1.NextCursorTsMs != 1700000200000 {
		t.Fatalf("第 1 页结果不符: %+v err=%v", p1, err)
	}
	p2, err := mgr.QueryWithCursor(QueryOptions{
		LogQueryParams: domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 1, BeforeSeq: p1.NextCursor},
		BeforeTsMs:     p1.NextCursorTsMs,
	})
	if err != nil || len(p2.Items) != 1 || p2.Items[0].Seq != 2 || !p2.HasMore || p2.NextCursor != 2 || p2.NextCursorTsMs != 1700000100000 {
		t.Fatalf("BUG-269 回归：复合游标第 2 页结果不符: %+v err=%v", p2, err)
	}
	p3, err := mgr.QueryWithCursor(QueryOptions{
		LogQueryParams: domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 1, BeforeSeq: p2.NextCursor},
		BeforeTsMs:     p2.NextCursorTsMs,
	})
	if err != nil || len(p3.Items) != 1 || p3.Items[0].Seq != 3 || p3.HasMore {
		t.Fatalf("BUG-269 回归：复合游标第 3 页结果不符: %+v err=%v", p3, err)
	}

	// 2. 旧客户端仅传 BeforeSeq（BeforeTsMs == 0）也必须自动解析锚点时间戳并完整翻出 seq=2 和 seq=3
	leg2, err := mgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 1, BeforeSeq: 1})
	if err != nil || len(leg2.Items) != 1 || leg2.Items[0].Seq != 2 || !leg2.HasMore {
		t.Fatalf("BUG-269 回归：旧版 BeforeSeq=1 翻页跳过了更早记录: %+v err=%v", leg2, err)
	}
	leg3, err := mgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 1, BeforeSeq: 2})
	if err != nil || len(leg3.Items) != 1 || leg3.Items[0].Seq != 3 || leg3.HasMore {
		t.Fatalf("BUG-269 回归：旧版 BeforeSeq=2 翻页结果不符: %+v err=%v", leg3, err)
	}

	// 3. 并发写入时锁内对齐 (TimestampMs, Seq)：Seq 递增则 TimestampMs 必单调非减
	dir2 := t.TempDir()
	mgr2, err := NewManager(Config{LogDir: dir2, DefaultLevel: "INFO", RingCapacity: 500, BurstThreshold: 10000})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr2.Close(context.Background()) }()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				mgr2.EmitDirect(context.Background(), domain.ScopeSystem, slog.LevelInfo, "concurrent", map[string]any{"g": gid, "i": i})
			}
		}(g)
	}
	wg.Wait()
	all, err := mgr2.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 500})
	if err != nil || len(all.Items) != 240 {
		t.Fatalf("并发写入数量不符: len=%d err=%v", len(all.Items), err)
	}
	// 倒序结果中，前一条的 Seq 必然 > 后一条的 Seq 且 TimestampMs >= 后一条的 TimestampMs
	for i := 1; i < len(all.Items); i++ {
		prev, cur := all.Items[i-1], all.Items[i]
		if prev.Seq <= cur.Seq || prev.TimestampMs < cur.TimestampMs {
			t.Fatalf("并发写入出现 Seq/TimestampMs 倒挂: prev=(seq=%d,ts=%d) cur=(seq=%d,ts=%d)",
				prev.Seq, prev.TimestampMs, cur.Seq, cur.TimestampMs)
		}
	}
}
