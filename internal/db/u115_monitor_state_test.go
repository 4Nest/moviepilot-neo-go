package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestU115MonitorStateRepoDeltaAndLegacyCleanup(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "u115_state.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	defer d.Close()

	// 1. 预置旧 systemconfig 键，随后通过 ApplyU115MonitorStateDelta 在单事务内批量写入 + 去重同批重复键 + 清理旧键
	const legacyKey = "U115DirectoryMonitorProcessedState"
	if err := d.SetConfig(ctx, legacyKey, map[string]any{"fid:old": map[string]any{"processed_at": 1}}); err != nil {
		t.Fatalf("seed legacy config failed: %v", err)
	}

	rows := []U115MonitorStateRow{
		{
			RecordKey:    "fid:1001",
			RemoteFileID: "1001",
			PickCode:     "pc1001",
			SHA1:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			CloudPath:    "/待整理/Movie.A.2025.mkv",
			DestPath:     "/媒体库/Movie A (2025).mkv",
			FileSize:     1024 * 1024 * 1024 * 6, // 6 GiB，验证 64 位整数读写无截断
			ProcessedAt:  1700000100,
		},
		// 同批故意重复 record_key，验证内部去重保留最后一条（防止 PostgreSQL 17 报 21000 错误）
		{
			RecordKey:    "fid:1001",
			RemoteFileID: "1001",
			PickCode:     "pc1001_v2",
			SHA1:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			CloudPath:    "/待整理/Movie.A.2025.mkv",
			DestPath:     "/媒体库/Movie A (2025).mkv",
			FileSize:     1024 * 1024 * 1024 * 8,
			ProcessedAt:  1700000200,
		},
		{
			RecordKey:    "fid:1002",
			RemoteFileID: "1002",
			PickCode:     "pc1002",
			SHA1:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			CloudPath:    "/待整理/Movie.B.2025.mkv",
			DestPath:     "/媒体库/Movie B (2025).mkv",
			FileSize:     2048,
			ProcessedAt:  1700000150,
		},
	}
	if err := d.ApplyU115MonitorStateDelta(ctx, rows, nil, legacyKey); err != nil {
		t.Fatalf("ApplyU115MonitorStateDelta failed: %v", err)
	}

	// 旧 systemconfig 键应在同事务被原子清除
	if _, ok, err := d.GetConfigRaw(ctx, legacyKey); err != nil || ok {
		t.Fatalf("迁移事务后旧 systemconfig 键应已删除，ok=%v err=%v", ok, err)
	}

	// 按 processed_at 升序返回（1002 在前，1001 在后）
	got, err := d.ListU115MonitorState(ctx)
	if err != nil {
		t.Fatalf("ListU115MonitorState failed: %v", err)
	}
	if len(got) != 2 || got[0].RecordKey != "fid:1002" || got[1].RecordKey != "fid:1001" {
		t.Fatalf("期望按 processed_at 升序返回 [fid:1002, fid:1001]，实际=%+v", got)
	}
	if got[1].PickCode != "pc1001_v2" || got[1].FileSize != 1024*1024*1024*8 {
		t.Fatalf("同批重复 record_key 应保留最新值与 64 位体积，实际=%+v", got[1])
	}

	// 2. 单行增量更新热路径（无删除）+ 超批大小批量插入与删除
	if err := d.ApplyU115MonitorStateDelta(ctx, []U115MonitorStateRow{
		{
			RecordKey:    "fid:1002",
			RemoteFileID: "1002",
			PickCode:     "pc1002_new",
			CloudPath:    "/待整理/Movie.B.2025.mkv",
			ProcessedAt:  1700000300,
		},
	}, nil, ""); err != nil {
		t.Fatalf("single upsert failed: %v", err)
	}

	bulk := make([]U115MonitorStateRow, 0, 260)
	bulkDel := make([]string, 0, 260)
	for i := 0; i < 260; i++ {
		rk := fmt.Sprintf("fid:bulk-%03d", i)
		bulk = append(bulk, U115MonitorStateRow{
			RecordKey:    rk,
			RemoteFileID: fmt.Sprintf("bulk-%03d", i),
			CloudPath:    fmt.Sprintf("/待整理/Bulk.%03d.mkv", i),
			ProcessedAt:  1700001000 + int64(i),
		})
		if i < 210 {
			bulkDel = append(bulkDel, rk)
		}
	}
	if err := d.ApplyU115MonitorStateDelta(ctx, bulk, nil, ""); err != nil {
		t.Fatalf("bulk upsert failed: %v", err)
	}
	if err := d.DeleteU115MonitorStateKeys(ctx, bulkDel); err != nil {
		t.Fatalf("bulk delete failed: %v", err)
	}
	cnt, err := d.CountU115MonitorState(ctx)
	if err != nil {
		t.Fatalf("CountU115MonitorState failed: %v", err)
	}
	if cnt != 52 { // 原有 2 + 260 - 210
		t.Fatalf("期望剩余 52 条记录，实际=%d", cnt)
	}

	// 3. ClearU115MonitorState 清空表并同步清理旧键
	if err := d.SetConfig(ctx, legacyKey, map[string]any{"x": 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.ClearU115MonitorState(ctx, legacyKey); err != nil {
		t.Fatalf("ClearU115MonitorState failed: %v", err)
	}
	cntAfter, err := d.CountU115MonitorState(ctx)
	if err != nil || cntAfter != 0 {
		t.Fatalf("清空后计数应为 0，got=%d err=%v", cntAfter, err)
	}
	if _, ok, err := d.GetConfigRaw(ctx, legacyKey); err != nil || ok {
		t.Fatalf("清空后旧键也应一并删除，ok=%v err=%v", ok, err)
	}
}

func TestU115MonitorStatePostgresRebindCompatibility(t *testing.T) {
	upsertSQL := `INSERT INTO u115_monitor_state (record_key, remote_file_id, pick_code, sha1, cloud_path, dest_path, file_size, processed_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP),(?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP) ON CONFLICT (record_key) DO UPDATE SET remote_file_id = excluded.remote_file_id`
	pgSQL := RebindForDialect(DialectPostgres, upsertSQL)
	if strings.Contains(pgSQL, "?") {
		t.Fatalf("PostgreSQL 重绑后不应残留 ? 占位符: %s", pgSQL)
	}
	if !strings.Contains(pgSQL, "$1, $2, $3, $4, $5, $6, $7, $8, CURRENT_TIMESTAMP),($9, $10, $11, $12, $13, $14, $15, $16, CURRENT_TIMESTAMP)") {
		t.Fatalf("PostgreSQL 多行 UPSERT 占位符重绑错位: %s", pgSQL)
	}

	delSQL := RebindForDialect(DialectPostgres, `DELETE FROM u115_monitor_state WHERE record_key IN (?,?,?)`)
	if delSQL != `DELETE FROM u115_monitor_state WHERE record_key IN ($1,$2,$3)` {
		t.Fatalf("PostgreSQL 批量 DELETE 占位符重绑错位: %s", delSQL)
	}
}
