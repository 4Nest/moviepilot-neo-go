package db_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	_ "modernc.org/sqlite"
)

func seedBatch6ALegacyTransferHistoryDB(t *testing.T, path string, extraDDL []string) {
	t.Helper()
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open raw sqlite failed: %v", err)
	}
	defer raw.Close()
	stmts := append([]string{
		`CREATE TABLE parent_t (id INTEGER PRIMARY KEY)`,
		`INSERT INTO parent_t VALUES (1)`,
		`CREATE TABLE transferhistory (id INTEGER PRIMARY KEY, title VARCHAR, code VARCHAR, pid INTEGER, src VARCHAR)`,
		`INSERT INTO transferhistory (id, title) VALUES (5, 'keep-me')`,
	}, extraDDL...)
	for _, stmt := range stmts {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup failed for %s: %v", stmt, err)
		}
	}
}

// TestBatch6A_H10R2204_MigrateAutoIncrementSafeWithExternalForeignKeys 验证 H10-R22-04：
// 在外键开启（foreign_keys=1）的 SQLite 库上升级存量无 AUTOINCREMENT 的 transferhistory 与 "user" 表：
// 1. 子表为 ON DELETE CASCADE 时，重建期间不会因 DROP TABLE 隐式 DELETE 误删子表数据；
// 2. 子表为默认 NO ACTION 时，db.Open 不会报 FOREIGN KEY constraint failed (787)；
// 3. 迁移完成后写连接池的 PRAGMA foreign_keys 已恢复为 1，且外键约束继续生效。
func TestBatch6A_H10R2204_MigrateAutoIncrementSafeWithExternalForeignKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("TransferHistoryOnDeleteCascadePreservesChildRows", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "cascade.db")
		seedBatch6ALegacyTransferHistoryDB(t, p, []string{
			`CREATE TABLE child_track (id INTEGER PRIMARY KEY, tid INTEGER REFERENCES transferhistory(id) ON DELETE CASCADE)`,
			`INSERT INTO child_track (id, tid) VALUES (1, 5)`,
		})

		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
		if err != nil {
			t.Fatalf("db.Open failed: %v", err)
		}
		defer d.Close()

		// 1. transferhistory 已升级为 AUTOINCREMENT
		var ddl string
		if err := d.QueryRow(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='transferhistory'`).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
			t.Fatalf("transferhistory 应升级为 AUTOINCREMENT，实际 DDL=%s", ddl)
		}

		// 2. 子表与父表数据均 100% 保留
		var childCount int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM child_track WHERE id = 1 AND tid = 5`).Scan(&childCount); err != nil || childCount != 1 {
			t.Fatalf("迁移重建严禁触发 ON DELETE CASCADE 清空子表，期望 1 行，实际=%d err=%v", childCount, err)
		}
		var thCount int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM transferhistory WHERE id = 5`).Scan(&thCount); err != nil || thCount != 1 {
			t.Fatalf("父表 transferhistory 行丢失: count=%d err=%v", thCount, err)
		}

		// 3. 写池 PRAGMA foreign_keys 必须已恢复为 ON (1)
		var fkState int
		if err := d.QueryRowWrite(ctx, `PRAGMA foreign_keys`).Scan(&fkState); err != nil || fkState != 1 {
			t.Fatalf("迁移后 WritePool PRAGMA foreign_keys 必须恢复为 1，实际=%d err=%v", fkState, err)
		}

		// 4. 正常删除父行时 ON DELETE CASCADE 仍持续生效（证明外键关系完好）
		if _, err := d.Exec(ctx, `DELETE FROM transferhistory WHERE id = 5`); err != nil {
			t.Fatalf("delete parent row failed: %v", err)
		}
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM child_track`).Scan(&childCount); err != nil || childCount != 0 {
			t.Fatalf("删除父行后子表应正常级联删除，实际 count=%d err=%v", childCount, err)
		}
	})

	t.Run("TransferHistoryNoActionForeignKeySucceeds", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "noaction.db")
		seedBatch6ALegacyTransferHistoryDB(t, p, []string{
			`CREATE TABLE child_track (id INTEGER PRIMARY KEY, tid INTEGER REFERENCES transferhistory(id))`,
			`INSERT INTO child_track (id, tid) VALUES (1, 5)`,
		})

		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
		if err != nil {
			t.Fatalf("存在 NO ACTION 引用子表时 db.Open 不应失败，实际: %v", err)
		}
		defer d.Close()

		var ddl string
		if err := d.QueryRow(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='transferhistory'`).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
			t.Fatalf("transferhistory 应升级为 AUTOINCREMENT，实际 DDL=%s", ddl)
		}
		var childCount int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM child_track WHERE id = 1 AND tid = 5`).Scan(&childCount); err != nil || childCount != 1 {
			t.Fatalf("子表行应完整保留: count=%d err=%v", childCount, err)
		}
		var fkState int
		if err := d.QueryRowWrite(ctx, `PRAGMA foreign_keys`).Scan(&fkState); err != nil || fkState != 1 {
			t.Fatalf("迁移后 WritePool PRAGMA foreign_keys 必须恢复为 1，实际=%d err=%v", fkState, err)
		}

		// 正常尝试删除仍被引用的父行应被 NO ACTION 外键拦截
		if _, delErr := d.Exec(ctx, `DELETE FROM transferhistory WHERE id = 5`); delErr == nil || !strings.Contains(delErr.Error(), "FOREIGN KEY") {
			t.Fatalf("迁移后删除被引用的父行应继续受 NO ACTION 外键保护，实际 err=%v", delErr)
		}
	})

	t.Run("UserTableWithExternalForeignKeyPreserved", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "user_fk.db")
		raw, err := sql.Open("sqlite", "file:"+p+"?_pragma=foreign_keys(0)")
		if err != nil {
			t.Fatal(err)
		}
		setup := []string{
			`CREATE TABLE "user" (id INTEGER PRIMARY KEY, name VARCHAR NOT NULL COLLATE NOCASE, hashed_password VARCHAR, is_active BOOLEAN DEFAULT 1, is_superuser BOOLEAN DEFAULT 0, notification_identity VARCHAR(32) NOT NULL DEFAULT '')`,
			`INSERT INTO "user" (id, name, hashed_password, is_active, is_superuser) VALUES (1, 'Admin', 'h1', 1, 1)`,
			`CREATE TABLE user_ext (id INTEGER PRIMARY KEY, uid INTEGER REFERENCES "user"(id) ON DELETE CASCADE)`,
			`INSERT INTO user_ext (id, uid) VALUES (10, 1)`,
		}
		for _, stmt := range setup {
			if _, err := raw.ExecContext(ctx, stmt); err != nil {
				_ = raw.Close()
				t.Fatalf("setup user_fk failed: %v", err)
			}
		}
		_ = raw.Close()

		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
		if err != nil {
			t.Fatalf("db.Open on user_fk failed: %v", err)
		}
		defer d.Close()

		var userDDL string
		if err := d.QueryRow(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='user'`).Scan(&userDDL); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(userDDL), "AUTOINCREMENT") {
			t.Fatalf("user 表应升级为 AUTOINCREMENT，实际 DDL=%s", userDDL)
		}
		var extCnt int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM user_ext WHERE id = 10 AND uid = 1`).Scan(&extCnt); err != nil || extCnt != 1 {
			t.Fatalf("user_ext 子表行应保留，实际 count=%d err=%v", extCnt, err)
		}
		// 校验 user.name 的 COLLATE NOCASE 同样未丢失
		var caseMatch int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM "user" WHERE name = 'admin'`).Scan(&caseMatch); err != nil || caseMatch != 1 {
			t.Fatalf("user.name COLLATE NOCASE 应保留，实际 count=%d err=%v", caseMatch, err)
		}
		var fkState int
		if err := d.QueryRowWrite(ctx, `PRAGMA foreign_keys`).Scan(&fkState); err != nil || fkState != 1 {
			t.Fatalf("WritePool PRAGMA foreign_keys 必须恢复为 1，实际=%d err=%v", fkState, err)
		}
	})
}

// TestBatch6A_H10R2205_MigrateTransferHistoryPreservesCollationAndConstraints 验证 H10-R22-05：
// 存量无 AUTOINCREMENT 的 transferhistory 升级重建后，必须 100% 保留原有列级/表级约束：
// COLLATE NOCASE、内联 REFERENCES ... ON DELETE CASCADE、UNIQUE 与 CHECK(...)。
func TestBatch6A_H10R2205_MigrateTransferHistoryPreservesCollationAndConstraints(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "rebuild_collation_fk.db")

	raw, err := sql.Open("sqlite", "file:"+p+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	setup := []string{
		`CREATE TABLE parent_t (id INTEGER PRIMARY KEY)`,
		`INSERT INTO parent_t VALUES (1)`,
		`CREATE TABLE transferhistory (id INTEGER PRIMARY KEY, code VARCHAR COLLATE NOCASE, pid INTEGER REFERENCES parent_t(id) ON DELETE CASCADE, tag VARCHAR UNIQUE, src VARCHAR CHECK (length(src) > 0))`,
		`INSERT INTO transferhistory (id, code, pid, tag, src) VALUES (1, 'AbC', 1, 'tag-1', 'src-ok')`,
	}
	for _, stmt := range setup {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			_ = raw.Close()
			t.Fatalf("setup failed: %v", err)
		}
	}
	_ = raw.Close()

	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: p, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer d.Close()

	var rebuiltDDL string
	if err := d.QueryRow(ctx, `SELECT COALESCE(sql,'') FROM sqlite_master WHERE type='table' AND name='transferhistory'`).Scan(&rebuiltDDL); err != nil {
		t.Fatalf("read rebuilt DDL failed: %v", err)
	}
	if !strings.Contains(strings.ToUpper(rebuiltDDL), "AUTOINCREMENT") {
		t.Fatalf("expected table to be rebuilt with AUTOINCREMENT, DDL=%s", rebuiltDDL)
	}

	// 1. COLLATE NOCASE 必须保持生效
	var afterCaseMatch int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM transferhistory WHERE code = 'abc'`).Scan(&afterCaseMatch); err != nil {
		t.Fatalf("post-migrate collation query failed: %v", err)
	}
	if afterCaseMatch != 1 {
		t.Fatalf("重建后 COLLATE NOCASE 丢失: caseMatch=%d DDL=%s", afterCaseMatch, rebuiltDDL)
	}

	// 2. 内联 REFERENCES parent_t(id) ON DELETE CASCADE 必须保持生效
	rows, err := d.WritePool.QueryContext(ctx, `PRAGMA foreign_key_list(transferhistory)`)
	if err != nil {
		t.Fatalf("foreign_key_list failed: %v", err)
	}
	var fkCount int
	var fkParent, fkOnDelete string
	for rows.Next() {
		var id, seq int
		var tbl, from, to, onUpdate, match string
		if serr := rows.Scan(&id, &seq, &tbl, &from, &to, &onUpdate, &fkOnDelete, &match); serr != nil {
			_ = rows.Close()
			t.Fatalf("scan foreign_key_list: %v", serr)
		}
		fkCount++
		fkParent = tbl
	}
	_ = rows.Close()
	if fkCount != 1 || fkParent != "parent_t" || !strings.EqualFold(fkOnDelete, "CASCADE") {
		t.Fatalf("内联 REFERENCES ON DELETE CASCADE 丢失或损坏: count=%d parent=%q on_delete=%q DDL=%s", fkCount, fkParent, fkOnDelete, rebuiltDDL)
	}

	// 3. UNIQUE 约束仍生效
	if _, uerr := d.Exec(ctx, `INSERT INTO transferhistory (code, pid, tag, src) VALUES ('xyz', 1, 'tag-1', 'src-2')`); uerr == nil {
		t.Fatalf("重建后 UNIQUE 约束丢失，允许插入重复 tag")
	}

	// 4. CHECK 约束仍生效
	if _, cerr := d.Exec(ctx, `INSERT INTO transferhistory (code, pid, tag, src) VALUES ('xyz', 1, 'tag-2', '')`); cerr == nil {
		t.Fatalf("重建后 CHECK(length(src) > 0) 约束丢失，允许插入空 src")
	}

	// 5. 重复执行 Migrate 保持幂等
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 失败: %v", err)
	}

	// 6. 删除 parent_t(id=1) 时应真实级联删除 transferhistory(id=1)
	if _, derr := d.Exec(ctx, `DELETE FROM parent_t WHERE id = 1`); derr != nil {
		t.Fatalf("delete parent_t failed: %v", derr)
	}
	var rem int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM transferhistory`).Scan(&rem); err != nil || rem != 0 {
		t.Fatalf("删除 parent_t 后 transferhistory 应被级联清空，实际 rem=%d err=%v", rem, err)
	}
}
