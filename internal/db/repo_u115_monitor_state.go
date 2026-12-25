package db

import (
	"context"
	"strings"
)

const (
	u115MonitorStateUpsertBatchSize = 100 // 每行 8 个参数，单条多值 INSERT 最多 800 个占位符，兼顾 SQLite/PG17 安全上限与吞吐
	u115MonitorStateDeleteBatchSize = 200
)

// U115MonitorStateRow 对应 u115_monitor_state 表的单条文件主记录（每文件仅存 1 行，不再按 4 键重复存储）。
type U115MonitorStateRow struct {
	RecordKey    string
	RemoteFileID string
	PickCode     string
	SHA1         string
	CloudPath    string
	DestPath     string
	FileSize     int64
	ProcessedAt  int64
}

// ListU115MonitorState 按 processed_at 升序读取全部 115 目录监控已处理主记录（供冷启动恢复内存主表与多别名索引）。
func (d *DB) ListU115MonitorState(ctx context.Context) ([]U115MonitorStateRow, error) {
	rows, err := d.Query(ctx, `
		SELECT record_key, remote_file_id, pick_code, sha1, cloud_path, dest_path, file_size, processed_at
		FROM u115_monitor_state
		ORDER BY processed_at ASC, record_key ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]U115MonitorStateRow, 0, 128)
	for rows.Next() {
		var r U115MonitorStateRow
		if serr := rows.Scan(
			&r.RecordKey,
			&r.RemoteFileID,
			&r.PickCode,
			&r.SHA1,
			&r.CloudPath,
			&r.DestPath,
			&r.FileSize,
			&r.ProcessedAt,
		); serr != nil {
			return nil, serr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountU115MonitorState 返回 u115_monitor_state 表当前持久化的文件主记录数。
func (d *DB) CountU115MonitorState(ctx context.Context) (int64, error) {
	var cnt int64
	err := d.QueryRow(ctx, `SELECT COUNT(*) FROM u115_monitor_state`).Scan(&cnt)
	return cnt, err
}

// ApplyU115MonitorStateDelta 在单个原子事务内完成 115 目录监控状态的增量删除、增量/批量 UPSERT，
// 以及可选的旧 systemconfig 大快照清理（用于冷启动原子迁移），全程不触碰无关表。
func (d *DB) ApplyU115MonitorStateDelta(
	ctx context.Context,
	upserts []U115MonitorStateRow,
	deleteKeys []string,
	deleteLegacyConfigKey string,
) error {
	dedupUpserts := dedupeU115MonitorStateRows(upserts)
	dedupDeletes := dedupeNonEmptyStrings(deleteKeys)
	legacyKey := strings.TrimSpace(deleteLegacyConfigKey)
	if len(dedupUpserts) == 0 && len(dedupDeletes) == 0 && legacyKey == "" {
		return nil
	}

	// 单行增量 UPSERT 热路径（无删除且无旧键迁移）：单条 SQL 天然具备原子性，省去额外 BEGIN/COMMIT 往返
	if len(dedupDeletes) == 0 && legacyKey == "" && len(dedupUpserts) == 1 {
		r := dedupUpserts[0]
		_, err := d.Exec(ctx, `
			INSERT INTO u115_monitor_state (record_key, remote_file_id, pick_code, sha1, cloud_path, dest_path, file_size, processed_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT (record_key) DO UPDATE SET
				remote_file_id = excluded.remote_file_id,
				pick_code = excluded.pick_code,
				sha1 = excluded.sha1,
				cloud_path = excluded.cloud_path,
				dest_path = excluded.dest_path,
				file_size = excluded.file_size,
				processed_at = excluded.processed_at,
				updated_at = CURRENT_TIMESTAMP
		`, r.RecordKey, r.RemoteFileID, r.PickCode, r.SHA1, r.CloudPath, r.DestPath, r.FileSize, r.ProcessedAt)
		return err
	}

	return d.WithTx(ctx, func(tx *Tx) error {
		if len(dedupDeletes) > 0 {
			if err := deleteU115MonitorStateKeysTx(ctx, tx, dedupDeletes); err != nil {
				return err
			}
		}
		if len(dedupUpserts) > 0 {
			if err := upsertU115MonitorStateRowsTx(ctx, tx, dedupUpserts); err != nil {
				return err
			}
		}
		if legacyKey != "" {
			if _, err := tx.Exec(ctx, `DELETE FROM systemconfig WHERE key = ?`, legacyKey); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteU115MonitorStateKeys 按主键批量删除 115 目录监控已处理主记录（供删历史清指纹联动使用）。
func (d *DB) DeleteU115MonitorStateKeys(ctx context.Context, recordKeys []string) error {
	keys := dedupeNonEmptyStrings(recordKeys)
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		_, err := d.Exec(ctx, `DELETE FROM u115_monitor_state WHERE record_key = ?`, keys[0])
		return err
	}
	return d.WithTx(ctx, func(tx *Tx) error {
		return deleteU115MonitorStateKeysTx(ctx, tx, keys)
	})
}

// ClearU115MonitorState 清空全部 115 目录监控已处理状态，并在同一事务中清理可能残留的旧 systemconfig 键。
func (d *DB) ClearU115MonitorState(ctx context.Context, deleteLegacyConfigKey string) error {
	legacyKey := strings.TrimSpace(deleteLegacyConfigKey)
	return d.WithTx(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM u115_monitor_state`); err != nil {
			return err
		}
		if legacyKey != "" {
			if _, err := tx.Exec(ctx, `DELETE FROM systemconfig WHERE key = ?`, legacyKey); err != nil {
				return err
			}
		}
		return nil
	})
}

func dedupeU115MonitorStateRows(rows []U115MonitorStateRow) []U115MonitorStateRow {
	if len(rows) <= 1 {
		if len(rows) == 1 && strings.TrimSpace(rows[0].RecordKey) == "" {
			return nil
		}
		return rows
	}
	// 同批去重保留最后一次出现的记录，防止 PostgreSQL 多行 INSERT ON CONFLICT 报 21000 错误
	idxByKey := make(map[string]int, len(rows))
	out := make([]U115MonitorStateRow, 0, len(rows))
	for _, r := range rows {
		k := strings.TrimSpace(r.RecordKey)
		if k == "" {
			continue
		}
		r.RecordKey = k
		if pos, exists := idxByKey[k]; exists {
			out[pos] = r
		} else {
			idxByKey[k] = len(out)
			out = append(out, r)
		}
	}
	return out
}

func dedupeNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		k := strings.TrimSpace(items[0])
		if k == "" {
			return nil
		}
		return []string{k}
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func deleteU115MonitorStateKeysTx(ctx context.Context, tx *Tx, keys []string) error {
	for start := 0; start < len(keys); start += u115MonitorStateDeleteBatchSize {
		end := min(start+u115MonitorStateDeleteBatchSize, len(keys))
		chunk := keys[start:end]
		if len(chunk) == 1 {
			if _, err := tx.Exec(ctx, `DELETE FROM u115_monitor_state WHERE record_key = ?`, chunk[0]); err != nil {
				return err
			}
			continue
		}
		var b strings.Builder
		b.Grow(64 + len(chunk)*2)
		b.WriteString(`DELETE FROM u115_monitor_state WHERE record_key IN (`)
		args := make([]any, len(chunk))
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args[i] = k
		}
		b.WriteByte(')')
		if _, err := tx.Exec(ctx, b.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func upsertU115MonitorStateRowsTx(ctx context.Context, tx *Tx, rows []U115MonitorStateRow) error {
	for start := 0; start < len(rows); start += u115MonitorStateUpsertBatchSize {
		end := min(start+u115MonitorStateUpsertBatchSize, len(rows))
		chunk := rows[start:end]

		var b strings.Builder
		b.Grow(320 + len(chunk)*48)
		b.WriteString(`INSERT INTO u115_monitor_state (record_key, remote_file_id, pick_code, sha1, cloud_path, dest_path, file_size, processed_at, updated_at) VALUES `)
		args := make([]any, 0, len(chunk)*8)
		for i, r := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`(?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`)
			args = append(args,
				r.RecordKey,
				r.RemoteFileID,
				r.PickCode,
				r.SHA1,
				r.CloudPath,
				r.DestPath,
				r.FileSize,
				r.ProcessedAt,
			)
		}
		b.WriteString(` ON CONFLICT (record_key) DO UPDATE SET
			remote_file_id = excluded.remote_file_id,
			pick_code = excluded.pick_code,
			sha1 = excluded.sha1,
			cloud_path = excluded.cloud_path,
			dest_path = excluded.dest_path,
			file_size = excluded.file_size,
			processed_at = excluded.processed_at,
			updated_at = CURRENT_TIMESTAMP`)

		if _, err := tx.Exec(ctx, b.String(), args...); err != nil {
			return err
		}
	}
	return nil
}
