package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBatch0Plus_H10R2501_UserDeleteCascadeAndAutoIncrement 验证 H10-R25-01：
// 1. DeleteUserByName / DeleteUserByID 在单事务内级联清理 passkey、mcpapikey、userconfig，杜绝孤儿凭据；
// 2. 删除超管请求被安全忽略且绝不误删超管任何凭据或个人配置；
// 3. SQLite "user" 表启用 AUTOINCREMENT，删号后新建用户绝不复用已删 UID。
func TestBatch0Plus_H10R2501_UserDeleteCascadeAndAutoIncrement(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "h10_r25_01.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	admin, err := database.CreateUser(ctx, &User{
		Name:           "admin",
		HashedPassword: "hashed-admin-password",
		IsActive:       true,
		IsSuperuser:    true,
	})
	if err != nil {
		t.Fatalf("CreateUser admin failed: %v", err)
	}
	if _, err := database.CreatePassKey(ctx, &PassKey{
		UserID:       admin.ID,
		CredentialID: "cred-admin-001",
		PublicKey:    "pubkey-admin",
		Name:         "AdminKey",
	}); err != nil {
		t.Fatalf("CreatePassKey admin failed: %v", err)
	}
	if _, err := database.CreateMcpApiKey(ctx, &McpApiKey{
		UserID:        admin.ID,
		OwnerIdentity: UserOwnerIdentity(admin),
		KeyID:         "key-admin-001",
		KeyHash:       "hash-admin-001",
		KeyPrefix:     "mpm_admin",
		Name:          "AdminMCP",
		CreatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateMcpApiKey admin failed: %v", err)
	}
	if err := database.SetUserConfig(ctx, "admin", "theme", "dark"); err != nil {
		t.Fatalf("SetUserConfig admin failed: %v", err)
	}

	// 尝试通过 DeleteUserByName / DeleteUserByID 删除超管：必须被忽略且保留全部凭据
	if err := database.DeleteUserByName(ctx, "admin"); err != nil {
		t.Fatalf("DeleteUserByName(admin) unexpected error: %v", err)
	}
	if err := database.DeleteUserByID(ctx, admin.ID); err != nil {
		t.Fatalf("DeleteUserByID(admin) unexpected error: %v", err)
	}
	if got, _ := database.GetUserByID(ctx, admin.ID); got == nil {
		t.Fatal("超管账号不应被 DeleteUserByName / DeleteUserByID 删除")
	}
	if pks, _ := database.ListPassKeysByOwner(ctx, admin.ID, UserOwnerIdentity(admin)); len(pks) != 1 {
		t.Fatalf("超管 PassKey 不应被误删，实际=%d", len(pks))
	}
	if keys, _ := database.ListMcpApiKeysByUser(ctx, admin.ID, UserOwnerIdentity(admin)); len(keys) != 1 {
		t.Fatalf("超管 McpApiKey 不应被误删，实际=%d", len(keys))
	}
	if _, ok, _ := database.GetUserConfig(ctx, "admin", "theme"); !ok {
		t.Fatal("超管 userconfig 不应被误删")
	}

	// 创建普通用户 bob 并绑定 passkey / mcpapikey / userconfig
	bob, err := database.CreateUser(ctx, &User{
		Name:           "bob",
		HashedPassword: "hashed-bob-password",
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("CreateUser bob failed: %v", err)
	}
	bobPK, err := database.CreatePassKey(ctx, &PassKey{
		UserID:       bob.ID,
		CredentialID: "cred-bob-001",
		PublicKey:    "pubkey-bob",
		Name:         "BobKey",
	})
	if err != nil {
		t.Fatalf("CreatePassKey bob failed: %v", err)
	}
	if bobPK.OwnerIdentity != UserOwnerIdentity(bob) {
		t.Fatalf("CreatePassKey 应自动写入 OwnerIdentity=%q，实际=%q", UserOwnerIdentity(bob), bobPK.OwnerIdentity)
	}
	if _, err := database.CreateMcpApiKey(ctx, &McpApiKey{
		UserID:        bob.ID,
		OwnerIdentity: UserOwnerIdentity(bob),
		KeyID:         "key-bob-001",
		KeyHash:       "hash-bob-001",
		KeyPrefix:     "mpm_bob",
		Name:          "BobMCP",
		CreatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateMcpApiKey bob failed: %v", err)
	}
	if err := database.SetUserConfig(ctx, "bob", "prefs", map[string]any{"lang": "zh"}); err != nil {
		t.Fatalf("SetUserConfig bob failed: %v", err)
	}

	// 删除 bob：所有关联凭据与个人配置必须级联清除
	if err := database.DeleteUserByName(ctx, "bob"); err != nil {
		t.Fatalf("DeleteUserByName(bob) failed: %v", err)
	}
	if got, _ := database.GetUserByID(ctx, bob.ID); got != nil {
		t.Fatalf("bob 应已删除，实际仍存在: %+v", got)
	}
	if pks, _ := database.ListPassKeysByUserID(ctx, bob.ID); len(pks) != 0 {
		t.Fatalf("删号后不应残留 bob 的 passkey，实际=%d", len(pks))
	}
	if gotPK, _ := database.GetPassKeyByCredentialID(ctx, "cred-bob-001"); gotPK != nil {
		t.Fatalf("删号后按 credential_id 仍查到孤儿 passkey: %+v", gotPK)
	}
	if keys, _ := database.ListMcpApiKeysByUser(ctx, bob.ID, ""); len(keys) != 0 {
		t.Fatalf("删号后不应残留 bob 的 mcpapikey，实际=%d", len(keys))
	}
	if _, ok, _ := database.GetUserConfig(ctx, "bob", "prefs"); ok {
		t.Fatal("删号后不应残留 bob 的 userconfig")
	}

	// 新建 charlie：SQLite AUTOINCREMENT 必须单调递增，绝不复用 bob.ID
	charlie, err := database.CreateUser(ctx, &User{
		Name:           "charlie",
		HashedPassword: "hashed-charlie-password",
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("CreateUser charlie failed: %v", err)
	}
	if charlie.ID <= bob.ID {
		t.Fatalf("SQLite user 表开启 AUTOINCREMENT 后 charlie.ID(%d) 必须严格大于已删 bob.ID(%d)", charlie.ID, bob.ID)
	}

	// 验证 DeleteUserByID 同样级联清理并递增 UID
	if _, err := database.CreatePassKey(ctx, &PassKey{
		UserID:       charlie.ID,
		CredentialID: "cred-charlie-001",
		PublicKey:    "pubkey-charlie",
		Name:         "CharlieKey",
	}); err != nil {
		t.Fatalf("CreatePassKey charlie failed: %v", err)
	}
	if _, err := database.CreateMcpApiKey(ctx, &McpApiKey{
		UserID:        charlie.ID,
		OwnerIdentity: UserOwnerIdentity(charlie),
		KeyID:         "key-charlie-001",
		KeyHash:       "hash-charlie-001",
		KeyPrefix:     "mpm_charlie",
		Name:          "CharlieMCP",
		CreatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateMcpApiKey charlie failed: %v", err)
	}
	if err := database.SetUserConfig(ctx, "charlie", "prefs", "v1"); err != nil {
		t.Fatalf("SetUserConfig charlie failed: %v", err)
	}

	if err := database.DeleteUserByID(ctx, charlie.ID); err != nil {
		t.Fatalf("DeleteUserByID(charlie) failed: %v", err)
	}
	if pks, _ := database.ListPassKeysByUserID(ctx, charlie.ID); len(pks) != 0 {
		t.Fatalf("DeleteUserByID 后不应残留 passkey，实际=%d", len(pks))
	}
	if keys, _ := database.ListMcpApiKeysByUser(ctx, charlie.ID, ""); len(keys) != 0 {
		t.Fatalf("DeleteUserByID 后不应残留 mcpapikey，实际=%d", len(keys))
	}
	if _, ok, _ := database.GetUserConfig(ctx, "charlie", "prefs"); ok {
		t.Fatal("DeleteUserByID 后不应残留 userconfig")
	}

	dave, err := database.CreateUser(ctx, &User{
		Name:           "dave",
		HashedPassword: "hashed-dave-password",
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("CreateUser dave failed: %v", err)
	}
	if dave.ID <= charlie.ID {
		t.Fatalf("dave.ID(%d) 必须严格大于已删 charlie.ID(%d)", dave.ID, charlie.ID)
	}
}

// TestBatch0Plus_H10R2501_LegacySQLiteUpgradeAndOrphanCleanup 验证存量 SQLite 老库无损迁移：
// 1. 存量无 AUTOINCREMENT 的 "user" 表被安全升级为 AUTOINCREMENT，存量用户数据与索引零丢失；
// 2. 启动迁移清理存量孤儿 passkey 与 mcpapikey，同时在清理前记录其高水位推进 sqlite_sequence 防 UID 复用；
// 3. 存量合法 passkey 自动补齐 owner_identity 列并回填正确绑定值；
// 4. 重复执行 Migrate 100% 幂等。
func TestBatch0Plus_H10R2501_LegacySQLiteUpgradeAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "legacy_r25_01.db")

	// 1. 手工构建无 AUTOINCREMENT、无 passkey.owner_identity 的历史老库
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, false, true))
	if err != nil {
		t.Fatalf("open raw sqlite failed: %v", err)
	}
	legacyStmts := []string{
		`CREATE TABLE "user" (
			id INTEGER PRIMARY KEY,
			name VARCHAR NOT NULL,
			email VARCHAR,
			hashed_password VARCHAR,
			is_active BOOLEAN DEFAULT 1,
			is_superuser BOOLEAN DEFAULT 0,
			avatar VARCHAR,
			is_otp BOOLEAN DEFAULT 0,
			otp_secret VARCHAR,
			settings TEXT,
			notification_identity VARCHAR(32) NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX ix_user_name ON "user" (name)`,
		`CREATE TABLE passkey (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			credential_id VARCHAR NOT NULL UNIQUE,
			public_key TEXT NOT NULL,
			sign_count INTEGER DEFAULT 0,
			name VARCHAR DEFAULT '通行密钥',
			aaguid VARCHAR,
			created_at TIMESTAMP,
			last_used_at TIMESTAMP,
			is_active BOOLEAN DEFAULT 1,
			transports VARCHAR
		)`,
		`CREATE TABLE mcpapikey (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			owner_identity VARCHAR(64) NOT NULL,
			key_id VARCHAR(64) NOT NULL UNIQUE,
			key_hash VARCHAR(128) NOT NULL UNIQUE,
			key_prefix VARCHAR(32) NOT NULL,
			name VARCHAR(128) NOT NULL,
			scopes TEXT NOT NULL DEFAULT '["read"]',
			created_at TIMESTAMP NOT NULL
		)`,
		// 存量活跃超管 id=1（带 notification_identity）与存量普通用户 id=2（旧库空 notification_identity）
		`INSERT INTO "user" (id, name, hashed_password, is_active, is_superuser, notification_identity)
		 VALUES (1, 'admin', 'h1', 1, 1, 'notif_admin_001'), (2, 'legacy_user', 'h2', 1, 0, '')`,
		// 两条合法存量 passkey + 一条孤儿 passkey（user_id=9 指向已删用户）
		`INSERT INTO passkey (id, user_id, credential_id, public_key, sign_count, name, is_active)
		 VALUES (1, 1, 'cred-legacy-admin', 'pk1', 3, 'AdminOld', 1),
		        (2, 2, 'cred-legacy-user', 'pk2', 1, 'UserOld', 1),
		        (3, 9, 'cred-orphan-9', 'pk9', 0, 'OrphanKey', 1)`,
		// 一条孤儿 mcpapikey（user_id=12 指向已删用户）
		`INSERT INTO mcpapikey (id, user_id, owner_identity, key_id, key_hash, key_prefix, name, created_at)
		 VALUES (1, 12, 'notif_deleted_12', 'kid-orphan-12', 'khash-orphan-12', 'mpm_orph', 'OrphanMCP', CURRENT_TIMESTAMP)`,
	}
	for _, stmt := range legacyStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed legacy sqlite failed: %v\nSQL: %s", err, stmt)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw sqlite failed: %v", err)
	}

	// 2. 通过 db.Open 触发完整迁移
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open on legacy db failed: %v", err)
	}
	defer database.Close()

	// 校验 "user" 表已升级为 AUTOINCREMENT
	var userTableSQL string
	if err := database.QueryRow(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = 'user'`).Scan(&userTableSQL); err != nil {
		t.Fatalf("inspect sqlite_master failed: %v", err)
	}
	if !strings.Contains(strings.ToUpper(userTableSQL), "AUTOINCREMENT") {
		t.Fatalf("存量 SQLite user 表应升级为 AUTOINCREMENT，实际 DDL=%s", userTableSQL)
	}

	// 校验存量用户无损保留
	admin, err := database.GetUserByID(ctx, 1)
	if err != nil || admin == nil || admin.Name != "admin" || !admin.IsSuperuser {
		t.Fatalf("存量 admin 丢失或损坏: %+v err=%v", admin, err)
	}
	legacyUser, err := database.GetUserByID(ctx, 2)
	if err != nil || legacyUser == nil || legacyUser.Name != "legacy_user" {
		t.Fatalf("存量 legacy_user 丢失或损坏: %+v err=%v", legacyUser, err)
	}

	// 校验孤儿 passkey (user_id=9) 与孤儿 mcpapikey (user_id=12) 均已清理
	if orphanPK, _ := database.GetPassKeyByCredentialID(ctx, "cred-orphan-9"); orphanPK != nil {
		t.Fatalf("启动迁移应清理存量孤儿 passkey，实际仍存在: %+v", orphanPK)
	}
	if orphanMcp, _ := database.GetMcpApiKeyByHash(ctx, "khash-orphan-12"); orphanMcp != nil {
		t.Fatalf("启动迁移应清理存量孤儿 mcpapikey，实际仍存在: %+v", orphanMcp)
	}

	// 校验合法存量 passkey 自动回填了正确 owner_identity
	adminPK, err := database.GetPassKeyByCredentialID(ctx, "cred-legacy-admin")
	if err != nil || adminPK == nil || !adminPK.MatchesOwner(admin) {
		t.Fatalf("admin 存量 passkey 应保留并回填 owner_identity=%q，实际=%+v err=%v", UserOwnerIdentity(admin), adminPK, err)
	}
	userPK, err := database.GetPassKeyByCredentialID(ctx, "cred-legacy-user")
	if err != nil || userPK == nil || !userPK.MatchesOwner(legacyUser) {
		t.Fatalf("legacy_user 存量 passkey 应保留并回填 owner_identity=%q，实际=%+v err=%v", UserOwnerIdentity(legacyUser), userPK, err)
	}

	// 校验 sqlite_sequence 高水位已覆盖孤儿 UID 12，新建用户 ID 必须严格 > 12
	fresh, err := database.CreateUser(ctx, &User{
		Name:           "fresh_user",
		HashedPassword: "h3",
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("CreateUser fresh_user failed: %v", err)
	}
	if fresh.ID <= 12 {
		t.Fatalf("迁移后新建用户 ID 应严格高于历史孤儿最高 UID(12)，实际=%d", fresh.ID)
	}

	// 重复执行 Migrate 必须完全幂等
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 失败: %v", err)
	}
}

// TestBatch0Plus_H10R2501_PostgresRebindCompatibility 验证新增双库 SQL 在 PostgreSQL 17 方言下的占位符重绑兼容性。
func TestBatch0Plus_H10R2501_PostgresRebindCompatibility(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "delete_orphan_passkey",
			sql:  `DELETE FROM passkey WHERE user_id NOT IN (SELECT id FROM "user")`,
			want: `DELETE FROM passkey WHERE user_id NOT IN (SELECT id FROM "user")`,
		},
		{
			name: "cascade_delete_passkey_by_owner",
			sql:  `DELETE FROM passkey WHERE user_id = ? OR owner_identity = ?`,
			want: `DELETE FROM passkey WHERE user_id = $1 OR owner_identity = $2`,
		},
		{
			name: "list_passkeys_by_owner",
			sql:  `SELECT id FROM passkey WHERE user_id = ? AND owner_identity = ? AND is_active = ? ORDER BY id ASC`,
			want: `SELECT id FROM passkey WHERE user_id = $1 AND owner_identity = $2 AND is_active = $3 ORDER BY id ASC`,
		},
		{
			name: "delete_user_by_id",
			sql:  `DELETE FROM "user" WHERE id = ? AND is_superuser = ?`,
			want: `DELETE FROM "user" WHERE id = $1 AND is_superuser = $2`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RebindForDialect(DialectPostgres, tc.sql); got != tc.want {
				t.Fatalf("PG17 rebind 不匹配:\ngot : %s\nwant: %s", got, tc.want)
			}
		})
	}
}
