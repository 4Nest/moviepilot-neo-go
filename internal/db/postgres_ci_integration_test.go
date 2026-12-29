package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	envTestPGDSN     = "MP_TEST_PG_DSN"
	envTestRequirePG = "MP_TEST_REQUIRE_PG"
)

func isTruthyEnvFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func resolvePostgresTestDSN(dsnRaw, requireRaw string) (dsn string, shouldSkip bool, fatalMsg string) {
	dsn = strings.TrimSpace(dsnRaw)
	if dsn != "" {
		return dsn, false, ""
	}
	if isTruthyEnvFlag(requireRaw) {
		return "", false, "MP_TEST_REQUIRE_PG=1 但未提供 MP_TEST_PG_DSN"
	}
	return "", true, ""
}

func parsePostgresTestDSN(rawDSN string) (Config, error) {
	u, err := url.Parse(strings.TrimSpace(rawDSN))
	if err != nil {
		return Config{}, fmt.Errorf("解析 %s 失败: %w", envTestPGDSN, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "postgres", "postgresql":
	default:
		return Config{}, fmt.Errorf("不支持的 PostgreSQL DSN scheme: %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port := 5432
	if p := u.Port(); p != "" {
		parsedPort, perr := strconv.Atoi(p)
		if perr != nil || parsedPort <= 0 {
			return Config{}, fmt.Errorf("无效的 PostgreSQL 端口: %q", p)
		}
		port = parsedPort
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName == "" {
		dbName = "postgres"
	}
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	if user == "" {
		user = "postgres"
	}
	sslMode := strings.TrimSpace(u.Query().Get("sslmode"))
	if sslMode == "" {
		sslMode = "disable"
	}
	return Config{
		Type:       "postgresql",
		PGHost:     host,
		PGPort:     port,
		PGDatabase: dbName,
		PGUsername: user,
		PGPassword: pass,
		PGSSLMode:  sslMode,
	}, nil
}

func randomPGIdentSuffix(t *testing.T) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("生成随机标识失败: %v", err)
	}
	return hex.EncodeToString(buf[:])
}

// createIsolatedPostgresDatabase 在目标 PostgreSQL 实例上创建独立临时数据库，并在测试结束时强制回收。
// 该隔离策略同时确保 db.Open 的全量连接池、current_schema() 与 information_schema 探测与生产 100% 一致，可并发重入且零残留。
func createIsolatedPostgresDatabase(t *testing.T, ctx context.Context, adminCfg Config, prefix string) Config {
	t.Helper()

	adminDSN := buildPostgresDSN(adminCfg)
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatalf("打开 PostgreSQL 管理连接失败: %v", err)
	}
	if err := adminDB.PingContext(ctx); err != nil {
		_ = adminDB.Close()
		t.Fatalf("连接 PostgreSQL 管理库失败 (%s:%d/%s): %v", adminCfg.PGHost, adminCfg.PGPort, adminCfg.PGDatabase, err)
	}

	isoName := fmt.Sprintf("mp_test_%s_%s", prefix, randomPGIdentSuffix(t))
	if _, err := adminDB.ExecContext(ctx, `CREATE DATABASE "`+isoName+`"`); err != nil {
		_ = adminDB.Close()
		t.Fatalf("创建隔离测试库 %s 失败: %v", isoName, err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, dropErr := adminDB.ExecContext(cleanCtx, `DROP DATABASE IF EXISTS "`+isoName+`" WITH (FORCE)`)
		closeErr := adminDB.Close()
		if dropErr != nil {
			t.Errorf("清理隔离测试库 %s 失败: %v", isoName, dropErr)
		}
		if closeErr != nil {
			t.Errorf("关闭 PostgreSQL 管理连接失败: %v", closeErr)
		}
	})

	isoCfg := adminCfg
	isoCfg.PGDatabase = isoName
	return isoCfg
}

func matchesPGMediaServerTitleFallbackIndexDef(indexDef string) bool {
	// PG17 对 COALESCE(title, ''::character varying)::text 会外包类型转换括号，
	// 实际输出形如 lower((COALESCE(title, ''::character varying))::text)，需同时兼容单/双括号。
	low := strings.ToLower(strings.TrimSpace(indexDef))
	compact := strings.NewReplacer(" ", "", "\t", "", "\n", "").Replace(low)
	return strings.Contains(compact, "lower(") &&
		strings.Contains(compact, "coalesce(title,") &&
		strings.Contains(compact, "item_type") &&
		strings.Contains(compact, "coalesce(year,") &&
		(strings.Contains(compact, "lower(coalesce(title,") || strings.Contains(compact, "lower((coalesce(title,"))
}

func assertPGMediaServerTitleFallbackExplainUsesIndex(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	tx, err := d.ReadPool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("开启 PG17 EXPLAIN 只读事务失败 (legacy=%v): %v", legacy, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("设置 SET LOCAL enable_seqscan = off 失败 (legacy=%v): %v", legacy, err)
	}

	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name: "movie_title_with_year",
			query: `EXPLAIN SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'')
				FROM mediaserveritem
				WHERE item_type IN ('电影','Movie','movie')
				  AND COALESCE(server,'') IN (?)
				  AND LOWER(COALESCE(title,'')) = LOWER(?)
				  AND COALESCE(year,'') = ?`,
			args: []any{"EmbyMain", "Signal Zero", "2024"},
		},
		{
			name: "tv_title_without_year",
			query: `EXPLAIN SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'')
				FROM mediaserveritem
				WHERE item_type IN ('电视剧','Series','TV','tv','show')
				  AND COALESCE(server,'') IN (?)
				  AND LOWER(COALESCE(title,'')) = LOWER(?)`,
			args: []any{"EmbyMain", "Orbital Line"},
		},
	}

	for _, tc := range cases {
		rows, qerr := tx.QueryContext(ctx, d.Rebind(tc.query), tc.args...)
		if qerr != nil {
			t.Fatalf("PG17 EXPLAIN %s 失败 (legacy=%v): %v", tc.name, legacy, qerr)
		}
		var planLines []string
		for rows.Next() {
			var line string
			if serr := rows.Scan(&line); serr != nil {
				_ = rows.Close()
				t.Fatalf("读取 PG17 EXPLAIN %s 输出失败 (legacy=%v): %v", tc.name, legacy, serr)
			}
			planLines = append(planLines, line)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			t.Fatalf("遍历 PG17 EXPLAIN %s 失败 (legacy=%v): %v", tc.name, legacy, rowsErr)
		}
		plan := strings.Join(planLines, "\n")
		if !strings.Contains(plan, "ix_mediaserveritem_title_lower_item_type_year") {
			t.Fatalf("PG17 EXPLAIN %s 未命中索引 ix_mediaserveritem_title_lower_item_type_year (legacy=%v):\n%s", tc.name, legacy, plan)
		}
	}
}

// TestPGMediaServerTitleFallbackIndexDefMatcher 无需外部数据库，验证 PG17 实际 indexdef 输出匹配逻辑。
func TestPGMediaServerTitleFallbackIndexDefMatcher(t *testing.T) {
	t.Parallel()

	pg17Actual := `CREATE INDEX ix_mediaserveritem_title_lower_item_type_year ON public.mediaserveritem USING btree (lower((COALESCE(title, ''::character varying))::text), item_type, COALESCE(year, ''::character varying))`
	if !matchesPGMediaServerTitleFallbackIndexDef(pg17Actual) {
		t.Fatalf("应匹配 PG17 实际 indexdef: %s", pg17Actual)
	}
	simpleDef := `CREATE INDEX ix_mediaserveritem_title_lower_item_type_year ON mediaserveritem (LOWER(COALESCE(title, '')), item_type, COALESCE(year, ''))`
	if !matchesPGMediaServerTitleFallbackIndexDef(simpleDef) {
		t.Fatalf("应匹配精简形式 indexdef: %s", simpleDef)
	}
	badMissingYear := `CREATE INDEX ix_mediaserveritem_title_lower_item_type_year ON public.mediaserveritem USING btree (lower((COALESCE(title, ''::character varying))::text), item_type)`
	if matchesPGMediaServerTitleFallbackIndexDef(badMissingYear) {
		t.Fatalf("缺少 year 表达式时不应匹配: %s", badMissingYear)
	}
	badPlainTitle := `CREATE INDEX ix_mediaserveritem_title_year_item_type ON public.mediaserveritem USING btree (title, year, item_type)`
	if matchesPGMediaServerTitleFallbackIndexDef(badPlainTitle) {
		t.Fatalf("普通列索引不应误匹配表达式索引校验: %s", badPlainTitle)
	}
}

// TestPostgresIntegrationGateEnvGuard 无需外部数据库，锁定 CI 门禁防漏跑契约：
// 未设 DSN 且开启 MP_TEST_REQUIRE_PG=1 必须硬失败；未开启时平滑跳过。
func TestPostgresIntegrationGateEnvGuard(t *testing.T) {
	t.Parallel()

	dsn, skip, fatalMsg := resolvePostgresTestDSN("", "")
	if dsn != "" || !skip || fatalMsg != "" {
		t.Fatalf("未设置 DSN 且非严格模式应 Skip，实际 dsn=%q skip=%v fatal=%q", dsn, skip, fatalMsg)
	}

	dsn, skip, fatalMsg = resolvePostgresTestDSN("   ", "1")
	if dsn != "" || skip || fatalMsg == "" {
		t.Fatalf("MP_TEST_REQUIRE_PG=1 且缺少 DSN 必须阻断失败，实际 dsn=%q skip=%v fatal=%q", dsn, skip, fatalMsg)
	}

	dsn, skip, fatalMsg = resolvePostgresTestDSN("postgres://mp_ci_test:mp_ci_test_pass@127.0.0.1:5432/mp_ci_test?sslmode=disable", "1")
	if dsn == "" || skip || fatalMsg != "" {
		t.Fatalf("提供合法 DSN 时应直接放行，实际 dsn=%q skip=%v fatal=%q", dsn, skip, fatalMsg)
	}

	cfg, err := parsePostgresTestDSN(dsn)
	if err != nil {
		t.Fatalf("解析测试 DSN 失败: %v", err)
	}
	if cfg.Type != "postgresql" || cfg.PGHost != "127.0.0.1" || cfg.PGPort != 5432 ||
		cfg.PGDatabase != "mp_ci_test" || cfg.PGUsername != "mp_ci_test" ||
		cfg.PGPassword != "mp_ci_test_pass" || cfg.PGSSLMode != "disable" {
		t.Fatalf("解析后的 PostgreSQL Config 不符合预期: %+v", cfg)
	}
}

// TestPostgresDualSchemaIntegration 验证真实 PostgreSQL 17 双 Schema 门禁：
// 1. FreshSchema：全新空白库通过 db.Open 建表、幂等迁移及核心 Repo 全链路读写；
// 2. LegacyPythonMigratedSchema：模拟旧版 Python MoviePilot SQLAlchemy 遗留强类型列（INTEGER/JSON/BOOLEAN）
//    及存量 NULL/空 JSON 数据，经 db.Open 平滑接管后严禁触发 SQLSTATE 22P02 或 JSON 比较错误。
func TestPostgresDualSchemaIntegration(t *testing.T) {
	dsn, shouldSkip, fatalMsg := resolvePostgresTestDSN(
		os.Getenv(envTestPGDSN),
		os.Getenv(envTestRequirePG),
	)
	if fatalMsg != "" {
		t.Fatal(fatalMsg)
	}
	if shouldSkip {
		t.Skip("未设置 MP_TEST_PG_DSN，跳过真实 PostgreSQL 集成测试")
	}

	adminCfg, err := parsePostgresTestDSN(dsn)
	if err != nil {
		t.Fatalf("PostgreSQL 测试连接串无效: %v", err)
	}

	t.Run("FreshSchema", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		isoCfg := createIsolatedPostgresDatabase(t, ctx, adminCfg, "fresh")
		d, err := Open(ctx, isoCfg)
		if err != nil {
			t.Fatalf("FreshSchema db.Open 失败: %v", err)
		}
		defer func() {
			if cerr := d.Close(); cerr != nil {
				t.Errorf("FreshSchema db.Close 失败: %v", cerr)
			}
		}()

		if d.Dialect != DialectPostgres {
			t.Fatalf("期望方言 %q，实际 %q", DialectPostgres, d.Dialect)
		}
		// 验证二次迁移完全幂等
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("FreshSchema 二次幂等 Migrate 失败: %v", err)
		}
		if d.isPGMediaServerTVDBInteger(ctx) {
			t.Fatalf("FreshSchema 下 mediaserveritem.tvdbid 应为 VARCHAR 而非整型")
		}

		assertSystemConfigPG(t, ctx, d)
		assertSiteAndUserDataPG(t, ctx, d, false)
		assertMediaServerItemPG(t, ctx, d, false)
		assertTransferHistoryPG(t, ctx, d, false)
		assertDownloadHistoryPG(t, ctx, d)
		assertSubscribeAndHistoryPG(t, ctx, d, false)
		assertPluginDataPG(t, ctx, d)
		assertAtomicUpsertAndConcurrencyPG(t, ctx, d, false)
		assertExtensionTablesPG(t, ctx, d)
	})

	t.Run("LegacyPythonMigratedSchema", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		isoCfg := createIsolatedPostgresDatabase(t, ctx, adminCfg, "legacy")
		seedLegacyPythonPostgresSchema(t, ctx, isoCfg)

		// 在旧版 Python 强类型存量表之上调用真实 db.Open 执行平滑升级接管
		d, err := Open(ctx, isoCfg)
		if err != nil {
			t.Fatalf("LegacyPythonMigratedSchema db.Open 失败: %v", err)
		}
		defer func() {
			if cerr := d.Close(); cerr != nil {
				t.Errorf("LegacyPythonMigratedSchema db.Close 失败: %v", cerr)
			}
		}()

		// 二次幂等迁移绝不报错
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("LegacyPythonMigratedSchema 二次幂等 Migrate 失败: %v", err)
		}

		// 验证零改列铁律：存量列类型保持原样，且动态探测器准确识别 INTEGER tvdbid
		assertPGColumnDataType(t, ctx, d, "mediaserveritem", "tvdbid", "integer")
		assertPGColumnDataType(t, ctx, d, "mediaserveritem", "note", "json")
		assertPGColumnDataType(t, ctx, d, "mediaserveritem", "seasoninfo", "json")
		assertPGColumnDataType(t, ctx, d, "transferhistory", "status", "boolean")
		assertPGColumnDataType(t, ctx, d, "transferhistory", "src_fileitem", "json")
		if !d.isPGMediaServerTVDBInteger(ctx) {
			t.Fatalf("LegacyPythonMigratedSchema 下 isPGMediaServerTVDBInteger 应返回 true")
		}

		assertSystemConfigPG(t, ctx, d)
		assertSiteAndUserDataPG(t, ctx, d, true)
		assertMediaServerItemPG(t, ctx, d, true)
		assertTransferHistoryPG(t, ctx, d, true)
		assertDownloadHistoryPG(t, ctx, d)
		assertSubscribeAndHistoryPG(t, ctx, d, true)
		assertPluginDataPG(t, ctx, d)
		assertAtomicUpsertAndConcurrencyPG(t, ctx, d, true)
		assertExtensionTablesPG(t, ctx, d)
	})
}

func assertPGColumnDataType(t *testing.T, ctx context.Context, d *DB, tableName, colName, wantType string) {
	t.Helper()
	var got string
	err := d.QueryRow(ctx, `
		SELECT COALESCE(data_type, '')
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = ?
		  AND column_name = ?
	`, tableName, colName).Scan(&got)
	if err != nil {
		t.Fatalf("查询 %s.%s 列类型失败: %v", tableName, colName, err)
	}
	if !strings.EqualFold(strings.TrimSpace(got), wantType) {
		t.Fatalf("列 %s.%s 类型被意外修改: want=%q got=%q", tableName, colName, wantType, got)
	}
}

// seedLegacyPythonPostgresSchema 手工构建旧版 Python MoviePilot SQLAlchemy 在 PostgreSQL 17 下的
// 真实历史强类型表结构，并注入包含 NULL、整数、布尔与原生 JSON 列的存量记录。
func seedLegacyPythonPostgresSchema(t *testing.T, ctx context.Context, isoCfg Config) {
	t.Helper()

	rawDB, err := sql.Open("pgx", buildPostgresDSN(isoCfg))
	if err != nil {
		t.Fatalf("打开存量初始化连接失败: %v", err)
	}
	defer func() {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("关闭存量初始化连接失败: %v", cerr)
		}
	}()

	legacyDDLs := []string{
		`CREATE TABLE alembic_version (
			version_num VARCHAR(32) NOT NULL PRIMARY KEY
		)`,
		`CREATE TABLE systemconfig (
			id SERIAL PRIMARY KEY,
			key VARCHAR,
			value JSON
		)`,
		`CREATE TABLE userconfig (
			id SERIAL PRIMARY KEY,
			username VARCHAR,
			key VARCHAR,
			value JSON
		)`,
		`CREATE TABLE plugindata (
			id SERIAL PRIMARY KEY,
			plugin_id VARCHAR NOT NULL,
			key VARCHAR NOT NULL,
			value JSON
		)`,
		`CREATE TABLE site (
			id SERIAL PRIMARY KEY,
			name VARCHAR NOT NULL,
			domain VARCHAR,
			url VARCHAR NOT NULL,
			pri INTEGER DEFAULT 1,
			rss VARCHAR,
			cookie VARCHAR,
			ua VARCHAR,
			apikey VARCHAR,
			token VARCHAR,
			proxy INTEGER,
			filter VARCHAR,
			render INTEGER,
			public INTEGER,
			note JSON,
			limit_interval INTEGER DEFAULT 0,
			limit_count INTEGER DEFAULT 0,
			limit_seconds INTEGER DEFAULT 0,
			timeout INTEGER DEFAULT 15,
			is_active BOOLEAN DEFAULT TRUE,
			lst_mod_date VARCHAR,
			downloader VARCHAR
		)`,
		`CREATE TABLE sitestatistic (
			id SERIAL PRIMARY KEY,
			domain VARCHAR,
			success INTEGER,
			fail INTEGER,
			seconds INTEGER,
			lst_state INTEGER,
			lst_mod_date VARCHAR,
			note JSON
		)`,
		// 说明：此处先使用历史 JSON/DOUBLE PRECISION 强类型列覆盖 siteuserdata 查询；
		// 待 Issue #137 修复合入（COALESCE(CAST(u.userid AS TEXT), '') 与 BIGINT 写入适配）后，
		// 可直接将下方 userid 列改为 BIGINT 并补充空串/数字串混合写入与 ListLatestSiteUserData 断言。
		`CREATE TABLE siteuserdata (
			id SERIAL PRIMARY KEY,
			domain VARCHAR,
			name VARCHAR,
			username VARCHAR,
			userid VARCHAR,
			user_level VARCHAR,
			join_at VARCHAR,
			bonus DOUBLE PRECISION DEFAULT 0,
			upload DOUBLE PRECISION DEFAULT 0,
			download DOUBLE PRECISION DEFAULT 0,
			ratio DOUBLE PRECISION DEFAULT 0,
			seeding DOUBLE PRECISION DEFAULT 0,
			leeching DOUBLE PRECISION DEFAULT 0,
			seeding_size DOUBLE PRECISION DEFAULT 0,
			leeching_size DOUBLE PRECISION DEFAULT 0,
			seeding_info JSON,
			message_unread INTEGER DEFAULT 0,
			message_unread_contents JSON,
			err_msg VARCHAR,
			updated_day VARCHAR,
			updated_time VARCHAR
		)`,
		`CREATE TABLE mediaserveritem (
			id SERIAL PRIMARY KEY,
			server VARCHAR,
			library VARCHAR,
			item_id VARCHAR,
			item_type VARCHAR,
			title VARCHAR,
			original_title VARCHAR,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			path VARCHAR,
			seasoninfo JSON,
			note JSON,
			lst_mod_date VARCHAR
		)`,
		`CREATE UNIQUE INDEX ux_mediaserveritem_server_item_id ON mediaserveritem (server, item_id)`,
		`CREATE TABLE transferhistory (
			id SERIAL PRIMARY KEY,
			src VARCHAR,
			src_storage VARCHAR,
			src_fileitem JSON,
			dest VARCHAR,
			dest_storage VARCHAR,
			dest_fileitem JSON,
			mode VARCHAR,
			type VARCHAR,
			category VARCHAR,
			title VARCHAR,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			media_source VARCHAR,
			media_id VARCHAR,
			seasons VARCHAR,
			episodes VARCHAR,
			image VARCHAR,
			downloader VARCHAR,
			download_hash VARCHAR,
			status BOOLEAN DEFAULT TRUE,
			errmsg VARCHAR,
			date VARCHAR,
			files JSON,
			episode_group VARCHAR
		)`,
		`CREATE TABLE downloadhistory (
			id SERIAL PRIMARY KEY,
			path VARCHAR NOT NULL,
			type VARCHAR NOT NULL,
			title VARCHAR NOT NULL,
			year VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			media_source VARCHAR,
			media_id VARCHAR,
			seasons VARCHAR,
			episodes VARCHAR,
			image VARCHAR,
			poster VARCHAR,
			downloader VARCHAR,
			download_hash VARCHAR,
			torrent_name VARCHAR,
			torrent_description VARCHAR,
			torrent_site VARCHAR,
			userid VARCHAR,
			username VARCHAR,
			channel VARCHAR,
			date VARCHAR,
			note JSON,
			subscribe_id INTEGER,
			version_rule_id VARCHAR,
			version_settings JSON,
			media_category VARCHAR,
			episode_group VARCHAR,
			custom_words VARCHAR
		)`,
		`CREATE TABLE subscribe (
			id SERIAL PRIMARY KEY,
			name VARCHAR NOT NULL,
			year VARCHAR,
			type VARCHAR,
			keyword VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			mediaid VARCHAR,
			media_source VARCHAR,
			media_id VARCHAR,
			season INTEGER,
			poster VARCHAR,
			backdrop VARCHAR,
			vote DOUBLE PRECISION,
			description VARCHAR,
			filter VARCHAR,
			include VARCHAR,
			exclude VARCHAR,
			quality VARCHAR,
			resolution VARCHAR,
			effect VARCHAR,
			total_episode INTEGER,
			start_episode INTEGER,
			lack_episode INTEGER,
			note JSON,
			state VARCHAR NOT NULL DEFAULT 'N',
			last_update VARCHAR,
			date VARCHAR,
			username VARCHAR,
			sites JSON,
			downloader VARCHAR,
			best_version INTEGER DEFAULT 0,
			best_version_full INTEGER DEFAULT 0,
			current_priority INTEGER,
			episode_priority JSON,
			version_rules JSON,
			version_progress JSON,
			decision_summary JSON,
			version_mode VARCHAR,
			save_path VARCHAR,
			search_imdbid INTEGER DEFAULT 0,
			skip_library_check INTEGER DEFAULT 0,
			include_variants INTEGER DEFAULT 0,
			include_variant_types JSON,
			manual_total_episode INTEGER DEFAULT 0,
			custom_words VARCHAR,
			media_category VARCHAR,
			filter_groups JSON,
			episode_group VARCHAR
		)`,
		`CREATE TABLE subscribehistory (
			id SERIAL PRIMARY KEY,
			name VARCHAR NOT NULL,
			year VARCHAR,
			type VARCHAR,
			keyword VARCHAR,
			tmdbid INTEGER,
			imdbid VARCHAR,
			tvdbid INTEGER,
			doubanid VARCHAR,
			bangumiid INTEGER,
			anilistid INTEGER,
			mediaid VARCHAR,
			media_source VARCHAR,
			media_id VARCHAR,
			season INTEGER,
			poster VARCHAR,
			backdrop VARCHAR,
			vote DOUBLE PRECISION,
			description VARCHAR,
			filter VARCHAR,
			include VARCHAR,
			exclude VARCHAR,
			quality VARCHAR,
			resolution VARCHAR,
			effect VARCHAR,
			total_episode INTEGER,
			start_episode INTEGER,
			date VARCHAR,
			username VARCHAR,
			sites JSON,
			best_version INTEGER DEFAULT 0,
			best_version_full BOOLEAN DEFAULT FALSE,
			episode_priority JSON,
			version_rules JSON,
			version_progress JSON,
			version_mode VARCHAR,
			save_path VARCHAR,
			search_imdbid INTEGER DEFAULT 0,
			custom_words VARCHAR,
			media_category VARCHAR,
			filter_groups JSON,
			episode_group VARCHAR
		)`,
	}

	for _, ddl := range legacyDDLs {
		if _, err := rawDB.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("初始化旧版 PG 强类型表失败: %v\nSQL: %s", err, ddl)
		}
	}

	seedStmts := []string{
		`INSERT INTO alembic_version (version_num) VALUES ('legacy_py_2025')`,
		`INSERT INTO systemconfig (key, value) VALUES ('LegacySeedConfig', '{"enabled":false,"version":1}'::json)`,
		`INSERT INTO systemconfig (key, value) VALUES ('LegacySeedConfig', '{"enabled":true,"version":2}'::json)`,
		`INSERT INTO userconfig (username, key, value) VALUES ('legacy_user', 'theme', '{"mode":"light"}'::json)`,
		`INSERT INTO userconfig (username, key, value) VALUES ('legacy_user', 'theme', '{"mode":"dark"}'::json)`,
		`INSERT INTO plugindata (plugin_id, key, value) VALUES ('LegacyPlugin', 'cursor', '{"offset":10}'::json)`,
		`INSERT INTO plugindata (plugin_id, key, value) VALUES ('LegacyPlugin', 'cursor', '{"offset":42}'::json)`,
		`INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date, note)
		 VALUES
		   ('Legacy.EXAMPLE.com', 3, 1, 2, 1, '2026-12-17 08:00:00', '{"last_error":"old"}'::json),
		   ('legacy.example.com', 5, 2, 1, 0, '2026-12-18 09:00:00', NULL)`,
		`INSERT INTO site (name, domain, url, pri, note, is_active) VALUES ('LegacySite', 'legacy.example.com', 'https://legacy.example.com', 1, '{}'::json, TRUE)`,
		`INSERT INTO siteuserdata (domain, name, username, userid, bonus, upload, download, seeding_info, message_unread, message_unread_contents, err_msg, updated_day, updated_time)
		 VALUES ('legacy.example.com', 'LegacySite', 'demo_user', NULL, 128.5, 1024, 512, '{"1":[1,2048]}'::json, 0, '[]'::json, NULL, '2026-12-18', '08:00:00')`,
		`INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, imdbid, tvdbid, path, seasoninfo, note, lst_mod_date)
		 VALUES
		   ('EmbyMain', 'Series', 'legacy-tv-1', '电视剧', 'Legacy Show', 'Legacy Show', '2022', 1396, 'tt0903747', 81189, '/media/tv/LegacyShow', '{"1":[1,2]}'::json, '{"overview":"Legacy PG17 JSON note"}'::json, '2026-12-18 10:00:00'),
		   ('EmbyMain', 'Movies', 'legacy-null-1', '电影', 'Legacy Null Movie', NULL, '2021', NULL, NULL, NULL, '/media/movies/NullMovie.mkv', NULL, NULL, '2026-12-18 09:00:00')`,
		`INSERT INTO transferhistory (src, src_storage, src_fileitem, dest, dest_storage, dest_fileitem, mode, type, category, title, year, tmdbid, tvdbid, seasons, episodes, status, errmsg, date, files)
		 VALUES
		   ('/downloads/legacy_movie.mkv', 'local', '{"size":2097152}'::json, '/cloud/movies/LegacyMovie.mkv', 'u115', '{}'::json, 'upload_115', '电影', '欧美电影', 'Legacy Movie', '2020', 603, NULL, NULL, 'E00', TRUE, NULL, '2026-12-18 11:00:00', '[]'::json),
		   ('/downloads/legacy_failed.mkv', 'local', NULL, NULL, 'local', NULL, 'copy', '电影', NULL, 'Legacy Failed', '2020', NULL, NULL, NULL, NULL, FALSE, 'legacy transfer error', '2026-12-18 10:30:00', NULL)`,
		`INSERT INTO subscribe (name, year, type, tmdbid, season, note, state, date, sites, episode_priority, custom_words, episode_group)
		 VALUES ('Legacy Sub', '2023', '电视剧', 94997, 1, '{"completed_episodes":[1,2]}'::json, 'R', '2026-12-18 08:00:00', '[1]'::json, '{"1":{"priority":10}}'::json, 'HDR|WEB-DL', NULL)`,
		`INSERT INTO subscribehistory (name, year, type, tmdbid, season, total_episode, date, username, sites, best_version_full)
		 VALUES ('Legacy Hist', '2021', '电影', 438631, 0, 0, '2026-12-17 08:00:00', 'admin', '[1]'::json, TRUE)`,
	}

	for _, stmt := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("预插旧版 PG 存量数据失败: %v\nSQL: %s", err, stmt)
		}
	}
}

func assertSystemConfigPG(t *testing.T, ctx context.Context, d *DB) {
	t.Helper()

	nested := map[string]any{
		"enabled": true,
		"retries": float64(3),
		"nested": map[string]any{
			"endpoint": "https://api.example.com/v1",
			"tags":     []any{"pg17", "dual-schema"},
		},
	}
	if err := d.SetConfig(ctx, "PGGateNestedConfig", nested); err != nil {
		t.Fatalf("SetConfig 写入嵌套 JSON 失败: %v", err)
	}
	got, ok, err := d.GetConfig(ctx, "PGGateNestedConfig")
	if err != nil || !ok {
		t.Fatalf("GetConfig 读取失败: ok=%v err=%v", ok, err)
	}
	gotMap, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("GetConfig 期望返回 map，实际 %T (%v)", got, got)
	}
	if enabled, _ := gotMap["enabled"].(bool); !enabled {
		t.Fatalf("GetConfig enabled 字段异常: %+v", gotMap)
	}
	nestedMap, _ := gotMap["nested"].(map[string]any)
	if nestedMap["endpoint"] != "https://api.example.com/v1" {
		t.Fatalf("GetConfig 嵌套字段异常: %+v", gotMap)
	}

	// 覆盖更新验证写穿缓存失效
	if err := d.SetConfig(ctx, "PGGateNestedConfig", map[string]any{"enabled": false, "step": float64(2)}); err != nil {
		t.Fatalf("SetConfig 覆盖更新失败: %v", err)
	}
	raw, rawOK, err := d.GetConfigRaw(ctx, "PGGateNestedConfig")
	if err != nil || !rawOK || !strings.Contains(raw, `"step":2`) {
		t.Fatalf("GetConfigRaw 读取覆盖值异常: ok=%v raw=%q err=%v", rawOK, raw, err)
	}
	allCfg, err := d.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("ListConfigs 失败: %v", err)
	}
	if _, exists := allCfg["PGGateNestedConfig"]; !exists {
		t.Fatalf("ListConfigs 缺少目标键: %+v", allCfg)
	}
	if err := d.DeleteConfig(ctx, "PGGateNestedConfig"); err != nil {
		t.Fatalf("DeleteConfig 失败: %v", err)
	}
	if _, stillOK, err := d.GetConfig(ctx, "PGGateNestedConfig"); err != nil || stillOK {
		t.Fatalf("DeleteConfig 后不应再命中: ok=%v err=%v", stillOK, err)
	}
}

func assertSiteAndUserDataPG(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	activeSite, err := d.UpsertSite(ctx, &SiteRow{
		Name:     "TestSite Active",
		Domain:   "active.example.com",
		URL:      "https://active.example.com",
		Pri:      2,
		Note:     map[string]any{"tier": "gold", "proxy_hint": false},
		IsActive: true,
	})
	if err != nil || activeSite.ID <= 0 {
		t.Fatalf("UpsertSite 新增启用站点失败: site=%+v err=%v", activeSite, err)
	}
	disabledSite, err := d.UpsertSite(ctx, &SiteRow{
		Name:     "TestSite Disabled",
		Domain:   "disabled.example.com",
		URL:      "https://disabled.example.com",
		Pri:      5,
		Note:     nil,
		IsActive: false,
	})
	if err != nil || disabledSite.ID <= 0 {
		t.Fatalf("UpsertSite 新增禁用站点失败: site=%+v err=%v", disabledSite, err)
	}

	sites, err := d.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites 失败: %v", err)
	}
	var activeCount, disabledCount int
	for _, s := range sites {
		if s.Domain == "active.example.com" && s.IsActive {
			activeCount++
		}
		if s.Domain == "disabled.example.com" && !s.IsActive {
			disabledCount++
		}
	}
	if activeCount != 1 || disabledCount != 1 {
		t.Fatalf("ListSites 启用/禁用筛选结果异常: active=%d disabled=%d total=%d", activeCount, disabledCount, len(sites))
	}

	// 更新站点并验证写穿缓存失效
	activeSite.IsActive = false
	activeSite.Note = map[string]any{"tier": "archived"}
	if _, err := d.UpsertSite(ctx, activeSite); err != nil {
		t.Fatalf("UpsertSite 更新站点失败: %v", err)
	}
	gotSite, err := d.GetSiteByID(ctx, activeSite.ID)
	if err != nil || gotSite == nil || gotSite.IsActive || gotSite.Note["tier"] != "archived" {
		t.Fatalf("GetSiteByID 写穿更新验证失败: got=%+v err=%v", gotSite, err)
	}

	if err := d.RecordSiteStatistic(ctx, "active.example.com", true, 2, ""); err != nil {
		t.Fatalf("RecordSiteStatistic 失败: %v", err)
	}
	stats, err := d.ListSiteStatistics(ctx)
	if err != nil || len(stats) == 0 {
		t.Fatalf("ListSiteStatistics 失败: len=%d err=%v", len(stats), err)
	}

	// 验证 siteuserdata 写入与 ListLatestSiteUserData（含空串、数字串与 JSON seeding_info）
	if _, err := d.Exec(ctx, `
		INSERT INTO siteuserdata (
			domain, name, username, userid, bonus, upload, download, ratio,
			seeding, leeching, seeding_size, leeching_size,
			seeding_info, message_unread, message_unread_contents, err_msg, updated_day, updated_time
		) VALUES
			(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?),
			(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		"active.example.com", "TestSite Active", "tester", "10086", 99.5, 4096.0, 1024.0, 4.0,
		2.0, 0.0, 8192.0, 0.0, `{"1":[2,8192]}`, 1, `["msg1"]`, "", "2026-12-19", "10:00:00",
		"emptyid.example.com", "TestSite EmptyID", "tester2", "", 10.0, 100.0, 50.0, 2.0,
		0.0, 0.0, 0.0, 0.0, `{}`, 0, `[]`, "", "2026-12-19", "10:05:00",
	); err != nil {
		t.Fatalf("写入 siteuserdata 失败: %v", err)
	}
	latestUsers, err := d.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserData 失败: %v", err)
	}
	wantMin := 2
	if legacy {
		wantMin = 3
	}
	if len(latestUsers) < wantMin {
		t.Fatalf("ListLatestSiteUserData 返回数量不足: got=%d want>=%d", len(latestUsers), wantMin)
	}

	if err := d.DeleteSiteByID(ctx, disabledSite.ID); err != nil {
		t.Fatalf("DeleteSiteByID 失败: %v", err)
	}
	if deleted, err := d.GetSiteByID(ctx, disabledSite.ID); err != nil || deleted != nil {
		t.Fatalf("DeleteSiteByID 后站点仍存在: got=%+v err=%v", deleted, err)
	}
}

func assertMediaServerItemPG(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	var idxDef string
	if err := d.QueryRow(ctx, `
		SELECT COALESCE(indexdef, '')
		FROM pg_indexes
		WHERE schemaname = current_schema()
		  AND tablename = 'mediaserveritem'
		  AND indexname = 'ix_mediaserveritem_title_year_item_type'
	`).Scan(&idxDef); err != nil || !strings.Contains(idxDef, "(title, year, item_type)") {
		t.Fatalf("mediaserveritem 缺少片名优先复合索引 ix_mediaserveritem_title_year_item_type (legacy=%v): def=%q err=%v", legacy, idxDef, err)
	}

	var exprIdxDef string
	if err := d.QueryRow(ctx, `
		SELECT COALESCE(indexdef, '')
		FROM pg_indexes
		WHERE schemaname = current_schema()
		  AND tablename = 'mediaserveritem'
		  AND indexname = 'ix_mediaserveritem_title_lower_item_type_year'
	`).Scan(&exprIdxDef); err != nil || !matchesPGMediaServerTitleFallbackIndexDef(exprIdxDef) {
		t.Fatalf("mediaserveritem 缺少片名兜底表达式索引 ix_mediaserveritem_title_lower_item_type_year (legacy=%v): def=%q err=%v", legacy, exprIdxDef, err)
	}

	firstBatch := []MediaServerItemRow{
		{
			Server:        "EmbyMain",
			Library:       "Movies",
			ItemID:        "pg-movie-empty-tvdb",
			ItemType:      "电影",
			Title:         "Signal Zero",
			OriginalTitle: "Signal Zero",
			Year:          "2024",
			TMDBID:        550001,
			IMDBID:        "tt5500001",
			TVDBID:        "",
			Path:          "/media/movies/SignalZero.mkv",
			Note:          `{"overview":"Primary movie overview"}`,
			LstModDate:    "2026-12-19 09:00:00",
		},
		{
			Server:        "EmbyMain",
			Library:       "Series",
			ItemID:        "pg-tv-num-tvdb",
			ItemType:      "电视剧",
			Title:         "Orbital Line",
			OriginalTitle: "Orbital Line",
			Year:          "2025",
			TMDBID:        550002,
			IMDBID:        "tt5500002",
			TVDBID:        "90123",
			Path:          "/media/tv/OrbitalLine",
			SeasonInfo:    map[int][]int{1: {1, 2, 3}},
			Note:          `{"overview":"Orbital overview"}`,
			LstModDate:    "2026-12-19 09:05:00",
		},
		{
			Server:     "EmbyMain",
			Library:    "Series",
			ItemID:     "pg-tv-nonnumeric-tvdb",
			ItemType:   "电视剧",
			Title:      "NonNumeric TVDB Show",
			Year:       "2025",
			TMDBID:     550003,
			TVDBID:     "tvdb-alpha-7",
			Path:       "/media/tv/NonNumericShow",
			SeasonInfo: map[int][]int{1: {1}},
			Note:       `{"overview":"NonNumeric note"}`,
			LstModDate: "2026-12-19 09:06:00",
		},
		{
			Server:     "EmbyMain",
			Library:    "Movies",
			ItemID:     "pg-movie-stale",
			ItemType:   "电影",
			Title:      "Stale Entry",
			Year:       "2020",
			TMDBID:     550004,
			Path:       "/media/movies/Stale.mkv",
			LstModDate: "2026-12-19 08:00:00",
		},
	}
	if legacy {
		// 覆盖已存在的旧版强类型行（测试 ON CONFLICT + IS DISTINCT FROM + JSON::text 比较）
		firstBatch = append(firstBatch, MediaServerItemRow{
			Server:        "EmbyMain",
			Library:       "Series",
			ItemID:        "legacy-tv-1",
			ItemType:      "电视剧",
			Title:         "Legacy Show",
			OriginalTitle: "Legacy Show",
			Year:          "2022",
			TMDBID:        1396,
			IMDBID:        "tt0903747",
			TVDBID:        "",
			Path:          "/media/tv/LegacyShow",
			SeasonInfo:    nil,
			Note:          "",
			LstModDate:    "2026-12-19 09:10:00",
		})
	}
	if err := d.UpsertMediaServerItems(ctx, firstBatch); err != nil {
		t.Fatalf("首次 UpsertMediaServerItems 失败 (legacy=%v): %v", legacy, err)
	}

	// 二次 Upsert 传入空 Note 与空 SeasonInfo，校验既有非空 Note/SeasonInfo 不被覆写
	secondBatch := []MediaServerItemRow{
		{
			Server:        "EmbyMain",
			Library:       "Movies",
			ItemID:        "pg-movie-empty-tvdb",
			ItemType:      "电影",
			Title:         "Signal Zero",
			OriginalTitle: "Signal Zero",
			Year:          "2024",
			TMDBID:        550001,
			IMDBID:        "tt5500001",
			TVDBID:        "",
			Path:          "/media/movies/SignalZero-Updated.mkv",
			Note:          "",
			LstModDate:    "2026-12-19 10:00:00",
		},
		{
			Server:        "EmbyMain",
			Library:       "Series",
			ItemID:        "pg-tv-num-tvdb",
			ItemType:      "电视剧",
			Title:         "Orbital Line",
			OriginalTitle: "Orbital Line",
			Year:          "2025",
			TMDBID:        550002,
			IMDBID:        "tt5500002",
			TVDBID:        "",
			Path:          "/media/tv/OrbitalLine-Updated",
			SeasonInfo:    nil,
			Note:          "{}",
			LstModDate:    "2026-12-19 10:05:00",
		},
	}
	if err := d.UpsertMediaServerItems(ctx, secondBatch); err != nil {
		t.Fatalf("二次 UpsertMediaServerItems（空 Note 保护）失败 (legacy=%v): %v", legacy, err)
	}

	candidates, err := d.ListMediaServerLibraryCandidates(ctx, 100)
	if err != nil {
		t.Fatalf("ListMediaServerLibraryCandidates 失败: %v", err)
	}
	byItemID := make(map[string]MediaServerLibraryCandidate, len(candidates))
	for _, c := range candidates {
		byItemID[c.ItemID] = c
	}

	movieCand, ok := byItemID["pg-movie-empty-tvdb"]
	if !ok {
		t.Fatalf("未找到 pg-movie-empty-tvdb 候选条目")
	}
	if !strings.Contains(movieCand.Note, "Primary movie overview") {
		t.Fatalf("二次空 Note 不应覆盖既有 Note，实际=%q", movieCand.Note)
	}
	if movieCand.TVDBID != "" {
		t.Fatalf("空 TVDBID 应读回空串，实际=%q", movieCand.TVDBID)
	}

	tvCand, ok := byItemID["pg-tv-num-tvdb"]
	if !ok {
		t.Fatalf("未找到 pg-tv-num-tvdb 候选条目")
	}
	if tvCand.TVDBID != "90123" {
		t.Fatalf("数字 TVDBID 应保持 90123，实际=%q", tvCand.TVDBID)
	}
	if !strings.Contains(tvCand.Note, "Orbital overview") {
		t.Fatalf("二次 {} Note 不应覆盖既有 Note，实际=%q", tvCand.Note)
	}

	nonNumCand, ok := byItemID["pg-tv-nonnumeric-tvdb"]
	if !ok {
		t.Fatalf("未找到 pg-tv-nonnumeric-tvdb 候选条目")
	}
	if legacy {
		if nonNumCand.TVDBID != "" {
			t.Fatalf("Legacy INTEGER tvdbid 列对非数字串应安全降级为空，实际=%q", nonNumCand.TVDBID)
		}
		legacyCand, exists := byItemID["legacy-tv-1"]
		if !exists || legacyCand.TVDBID != "81189" || !strings.Contains(legacyCand.Note, "Legacy PG17 JSON note") {
			t.Fatalf("Legacy 存量行 tvdbid/note 保护失败: exists=%v cand=%+v", exists, legacyCand)
		}
	} else if nonNumCand.TVDBID != "tvdb-alpha-7" {
		t.Fatalf("FreshSchema VARCHAR tvdbid 应保留非数字串，实际=%q", nonNumCand.TVDBID)
	}

	// 验证剧集季集保留与 Presence 查询（含 TMDB 主路径及片名+年份兜底路径）
	pres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 550002, "", "Orbital Line", "2025")
	if err != nil || !pres.HasRows || len(pres.SeasonEpisodes[1]) != 3 {
		t.Fatalf("QueryMediaServerPresence 剧集季集保护异常: pres=%+v err=%v", pres, err)
	}
	fallbackMovie, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "signal zero", "2024", "EmbyMain")
	if err != nil || !fallbackMovie.HasRows || !fallbackMovie.MovieExists {
		t.Fatalf("PG17 片名+年份兜底查重(电影)失败 (legacy=%v): pres=%+v err=%v", legacy, fallbackMovie, err)
	}
	fallbackTV, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "ORBITAL LINE", "", "EmbyMain")
	if err != nil || !fallbackTV.HasRows || len(fallbackTV.SeasonEpisodes[1]) != 3 {
		t.Fatalf("PG17 仅片名兜底查重(剧集)失败 (legacy=%v): pres=%+v err=%v", legacy, fallbackTV, err)
	}
	assertPGMediaServerTitleFallbackExplainUsesIndex(t, ctx, d, legacy)
	seriesMap, err := d.QueryMediaServerSeriesSeasons(ctx, "EmbyMain")
	if err != nil || len(seriesMap["pg-tv-num-tvdb"][1]) != 3 {
		t.Fatalf("QueryMediaServerSeriesSeasons 异常: map=%+v err=%v", seriesMap, err)
	}
	stats, err := d.CountMediaServerItemStats(ctx)
	if err != nil || stats.MovieCount == 0 || stats.TVCount == 0 {
		t.Fatalf("CountMediaServerItemStats 异常: stats=%+v err=%v", stats, err)
	}

	// Prune 仅删除 pg-movie-stale
	keepIDs := []string{"pg-movie-empty-tvdb", "pg-tv-num-tvdb", "pg-tv-nonnumeric-tvdb"}
	if legacy {
		keepIDs = append(keepIDs, "legacy-tv-1", "legacy-null-1")
	}
	deleted, err := d.PruneMediaServerItemsForServer(ctx, "EmbyMain", keepIDs)
	if err != nil || deleted != 1 {
		t.Fatalf("PruneMediaServerItemsForServer 应删除 1 条陈旧记录，实际 deleted=%d err=%v", deleted, err)
	}
}

func assertTransferHistoryPG(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	var okCloudID, emptyDestID, failID int64

	if err := d.QueryRowWrite(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, src_fileitem, dest, dest_storage, dest_fileitem,
			mode, type, category, title, year, tmdbid, seasons, episodes,
			download_hash, status, errmsg, date, files
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		"/downloads/orbital_s01e01_e02.mkv", "local", `{"size":4194304}`,
		"/cloud139/tv/OrbitalLine/S01E01.mkv", "u139", `{"size":4194304}`,
		"upload_139", "电视剧", "欧美剧", "Orbital Line", "2025", 550002, "S01", "E01-E02",
		"hash_pg_ok_01", true, "", nowStr, `["/cloud139/tv/OrbitalLine/S01E01.mkv"]`,
	).Scan(&okCloudID); err != nil {
		t.Fatalf("写入成功 transferhistory 失败: %v", err)
	}

	if err := d.QueryRowWrite(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title, year,
			tmdbid, seasons, episodes, download_hash, status, errmsg, date
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		"/downloads/empty_dest_ep.mkv", "local", "", "local", "copy", "电视剧", "Orbital Line", "2025",
		550002, "S01", "E09", "hash_pg_empty_dest", true, "", nowStr,
	).Scan(&emptyDestID); err != nil {
		t.Fatalf("写入空 dest transferhistory 失败: %v", err)
	}

	if err := d.QueryRowWrite(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title, year,
			tmdbid, download_hash, status, errmsg, date
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		"/downloads/fail_movie.mkv", "local", "", "local", "copy", "电影", "Failed Sample", "2024",
		550099, "hash_pg_fail_01", false, "permission denied", nowStr,
	).Scan(&failID); err != nil {
		t.Fatalf("写入失败 transferhistory 失败: %v", err)
	}
	if okCloudID <= 0 || emptyDestID <= 0 || failID <= 0 {
		t.Fatalf("transferhistory RETURNING id 无效: %d %d %d", okCloudID, emptyDestID, failID)
	}

	// ListSuccessfulTransferLibraryCandidates 应包含有效成功记录并过滤空 dest 和失败记录
	recCands, err := d.ListSuccessfulTransferLibraryCandidates(ctx, 100)
	if err != nil {
		t.Fatalf("ListSuccessfulTransferLibraryCandidates 失败: %v", err)
	}
	foundOK := false
	for _, c := range recCands {
		if c.ID == okCloudID {
			foundOK = true
		}
		if c.ID == emptyDestID || c.ID == failID {
			t.Fatalf("ListSuccessfulTransferLibraryCandidates 不应返回空 dest 或失败记录: %+v", c)
		}
	}
	if !foundOK {
		t.Fatalf("ListSuccessfulTransferLibraryCandidates 缺少刚写入的成功记录 id=%d", okCloudID)
	}

	// QueryVerifiedTransferPresence：云端记录(E01-E02)生效，本地空 dest(E09)必须被过滤
	verified, err := d.QueryVerifiedTransferPresence(ctx, domain.MediaTypeTV, 550002)
	if err != nil {
		t.Fatalf("QueryVerifiedTransferPresence 失败: %v", err)
	}
	if !verified.HasRows || len(verified.SeasonEpisodes[1]) != 2 {
		t.Fatalf("QueryVerifiedTransferPresence 应仅命中 S01E01-E02 并排除空 dest，实际=%+v", verified)
	}

	// ListTransferHistory 含 LEFT JOIN strm_record 与状态过滤
	onlyFail := false
	failRows, failTotal, err := d.ListTransferHistory(ctx, "", &onlyFail, 1, 20)
	if err != nil {
		t.Fatalf("ListTransferHistory(status=false) 失败: %v", err)
	}
	wantFailMin := 1
	if legacy {
		wantFailMin = 2
	}
	if failTotal < wantFailMin || len(failRows) < wantFailMin {
		t.Fatalf("ListTransferHistory 失败记录数异常: total=%d len=%d want>=%d", failTotal, len(failRows), wantFailMin)
	}

	view, err := d.GetTransferHistoryByID(ctx, okCloudID)
	if err != nil || view == nil || !view.Status || !view.CloudUploaded || view.Size != 4194304 {
		t.Fatalf("GetTransferHistoryByID 投影异常: view=%+v err=%v", view, err)
	}

	hashStates, err := d.BatchGetTransferHashStates(ctx, []string{"hash_pg_ok_01", "hash_pg_fail_01"})
	if err != nil || !hashStates["hash_pg_ok_01"].Succeeded || !hashStates["hash_pg_fail_01"].Handled || len(hashStates["hash_pg_fail_01"].FatalFailedSrcs) == 0 {
		t.Fatalf("BatchGetTransferHashStates 异常: states=%+v err=%v", hashStates, err)
	}

	if counts, err := d.GetTransferDailyCounts(ctx, 7); err != nil || len(counts) != 7 {
		t.Fatalf("GetTransferDailyCounts 异常: len=%d err=%v", len(counts), err)
	}
	if _, err := d.GetMonthlyTransferStats(ctx); err != nil {
		t.Fatalf("GetMonthlyTransferStats 失败: %v", err)
	}
	if safe, err := d.ListSafeTransferredItems(ctx); err != nil || len(safe) == 0 {
		t.Fatalf("ListSafeTransferredItems 异常: len=%d err=%v", len(safe), err)
	}
}

func assertDownloadHistoryPG(t *testing.T, ctx context.Context, d *DB) {
	t.Helper()

	subID := int64(42)
	id1, err := d.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/downloads/orbital",
		Type:         "电视剧",
		Title:        "Orbital Line",
		Year:         "2025",
		TMDBID:       550002,
		Seasons:      "S01",
		Episodes:     "E01-E02",
		Downloader:   "qbittorrent",
		DownloadHash: "ABCDEF1234567890",
		TorrentName:  "Orbital.Line.S01E01-E02.1080p.WEB-DL",
		TorrentSite:  "TestSite",
		SubscribeID:  &subID,
	})
	if err != nil || id1 <= 0 {
		t.Fatalf("InsertDownloadHistory 失败: id=%d err=%v", id1, err)
	}
	id2, err := d.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/downloads/null_sub",
		Type:         "电影",
		Title:        "Signal Zero",
		DownloadHash: "0011223344556677",
		SubscribeID:  nil,
	})
	if err != nil || id2 <= 0 {
		t.Fatalf("InsertDownloadHistory(nil SubscribeID) 失败: id=%d err=%v", id2, err)
	}

	if err := d.UpdateDownloadHistoryImages(ctx, id1, "https://img.example.com/bg.jpg", "https://img.example.com/poster.jpg"); err != nil {
		t.Fatalf("UpdateDownloadHistoryImages 失败: %v", err)
	}
	if err := d.UpdateDownloadHistorySeasonEpisodes(ctx, id1, "S01", "E01-E03"); err != nil {
		t.Fatalf("UpdateDownloadHistorySeasonEpisodes 失败: %v", err)
	}
	list, err := d.ListDownloadHistory(ctx, 1, 20)
	if err != nil || len(list) < 2 {
		t.Fatalf("ListDownloadHistory 异常: len=%d err=%v", len(list), err)
	}
	byHash, err := d.GetDownloadHistoryByHashes(ctx, []string{"abcdef1234567890"})
	if err != nil || byHash["abcdef1234567890"].Episodes != "E01-E03" {
		t.Fatalf("GetDownloadHistoryByHashes 异常: got=%+v err=%v", byHash, err)
	}
	deleted, err := d.DeleteDownloadHistoryChecked(ctx, id2)
	if err != nil || !deleted {
		t.Fatalf("DeleteDownloadHistoryChecked 异常: deleted=%v err=%v", deleted, err)
	}
}

func assertSubscribeAndHistoryPG(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	var subID int64
	initNote := `{"completed_episodes":[1,2],"hold_for_best_version":true}`
	initEpPri := `{"1":{"priority":10},"2":{"priority":20}}`
	if err := d.QueryRowWrite(ctx, `
		INSERT INTO subscribe (
			name, year, type, tmdbid, season, total_episode, start_episode, lack_episode,
			note, state, date, username, sites, episode_priority, custom_words, filter_groups, episode_group
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		"Orbital Line", "2025", "电视剧", 550002, 1, 10, 1, 8,
		initNote, "N", "2026-12-19 10:00:00", "admin", `[1,2]`, initEpPri, "HDR|Dolby", `["4K"]`, nil,
	).Scan(&subID); err != nil || subID <= 0 {
		t.Fatalf("创建 subscribe 失败 (legacy=%v): id=%d err=%v", legacy, subID, err)
	}

	// 更新 CompletedEpisodes / EpisodePriority / CustomWords / EpisodeGroup
	updatedNote := `{"completed_episodes":[1,2,3,4],"hold_for_best_version":false}`
	updatedEpPri := `{"1":{"priority":10},"3":{"priority":30},"4":{"priority":40}}`
	updatedCustomWords := "HDR10+ => HDR\nWEB-DL"
	if _, err := d.Exec(ctx, `
		UPDATE subscribe
		SET note = ?, episode_priority = ?, custom_words = ?, lack_episode = ?, episode_group = ?
		WHERE id = ?`,
		updatedNote, updatedEpPri, updatedCustomWords, 6, "group-a", subID,
	); err != nil {
		t.Fatalf("更新 subscribe 失败 (legacy=%v): %v", legacy, err)
	}

	ok, err := d.UpdateSubscribeStateChecked(ctx, subID, "R")
	if err != nil || !ok {
		t.Fatalf("UpdateSubscribeStateChecked 失败: ok=%v err=%v", ok, err)
	}

	// 列表查询并反序列化 JSON 字段校验强类型列（TEXT / JSON）读回一致
	rows, err := d.Query(ctx, `
		SELECT id, name, COALESCE(state, ''), COALESCE(CAST(note AS TEXT), '{}'),
		       COALESCE(CAST(episode_priority AS TEXT), '{}'), COALESCE(custom_words, ''),
		       COALESCE(episode_group, '')
		FROM subscribe
		ORDER BY id DESC
	`)
	if err != nil {
		t.Fatalf("列表查询 subscribe 失败: %v", err)
	}
	foundSub := false
	for rows.Next() {
		var id int64
		var name, state, noteRaw, epPriRaw, customWords, epGroup string
		if err := rows.Scan(&id, &name, &state, &noteRaw, &epPriRaw, &customWords, &epGroup); err != nil {
			rows.Close()
			t.Fatalf("扫描 subscribe 行失败: %v", err)
		}
		if id != subID {
			continue
		}
		foundSub = true
		if state != "R" || customWords != updatedCustomWords || epGroup != "group-a" {
			rows.Close()
			t.Fatalf("subscribe 字段回读不匹配: state=%q customWords=%q epGroup=%q", state, customWords, epGroup)
		}
		var noteObj map[string]any
		if err := json.Unmarshal([]byte(noteRaw), &noteObj); err != nil {
			rows.Close()
			t.Fatalf("subscribe.note JSON 反序列化失败: raw=%q err=%v", noteRaw, err)
		}
		eps, _ := noteObj["completed_episodes"].([]any)
		if len(eps) != 4 {
			rows.Close()
			t.Fatalf("subscribe CompletedEpisodes 长度异常: %+v", noteObj)
		}
		var epPriObj map[string]any
		if err := json.Unmarshal([]byte(epPriRaw), &epPriObj); err != nil || len(epPriObj) != 3 {
			rows.Close()
			t.Fatalf("subscribe.episode_priority 反序列化异常: raw=%q err=%v", epPriRaw, err)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("遍历 subscribe 结果失败: %v", err)
	}
	rows.Close()
	if !foundSub {
		t.Fatalf("subscribe 列表中未找到新建订阅 id=%d", subID)
	}

	deleted, err := d.DeleteSubscribeByIDChecked(ctx, subID)
	if err != nil || !deleted {
		t.Fatalf("DeleteSubscribeByIDChecked 失败: deleted=%v err=%v", deleted, err)
	}

	// 验证 subscribehistory 读写（Fresh 与 Legacy 均覆盖）
	var histID int64
	if err := d.QueryRowWrite(ctx, `
		INSERT INTO subscribehistory (name, year, type, tmdbid, season, total_episode, date, username, episode_group)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		"Orbital Line", "2025", "电视剧", 550002, 1, 10, "2026-12-19 11:00:00", "admin", "group-a",
	).Scan(&histID); err != nil || histID <= 0 {
		t.Fatalf("写入 subscribehistory 失败: id=%d err=%v", histID, err)
	}
	histRows, err := d.ListSubscribeHistory(ctx, "电视剧", 1, 20)
	if err != nil || len(histRows) == 0 {
		t.Fatalf("ListSubscribeHistory 异常: len=%d err=%v", len(histRows), err)
	}
	if ok, err := d.DeleteSubscribeHistoryChecked(ctx, histID); err != nil || !ok {
		t.Fatalf("DeleteSubscribeHistoryChecked 失败: ok=%v err=%v", ok, err)
	}
}

func assertPluginDataPG(t *testing.T, ctx context.Context, d *DB) {
	t.Helper()

	if err := d.SetPluginData(ctx, "SamplePlugin", "state", map[string]any{
		"synced": true,
		"items":  []any{"a", "b"},
	}); err != nil {
		t.Fatalf("SetPluginData 写入失败: %v", err)
	}
	val, ok, err := d.GetPluginData(ctx, "SamplePlugin", "state")
	if err != nil || !ok {
		t.Fatalf("GetPluginData 读取失败: ok=%v err=%v", ok, err)
	}
	m, ok := val.(map[string]any)
	if !ok || m["synced"] != true {
		t.Fatalf("GetPluginData 返回值异常: %#v", val)
	}

	// 覆盖更新
	if err := d.SetPluginData(ctx, "SamplePlugin", "state", map[string]any{"synced": false}); err != nil {
		t.Fatalf("SetPluginData 更新失败: %v", err)
	}
	if err := d.SetPluginData(ctx, "SamplePlugin", "other", "v2"); err != nil {
		t.Fatalf("SetPluginData 写入第二键失败: %v", err)
	}
	if err := d.DeletePluginData(ctx, "SamplePlugin", "state"); err != nil {
		t.Fatalf("DeletePluginData 按键删除失败: %v", err)
	}
	if _, exists, err := d.GetPluginData(ctx, "SamplePlugin", "state"); err != nil || exists {
		t.Fatalf("DeletePluginData 后键仍存在: exists=%v err=%v", exists, err)
	}
	if err := d.DeletePluginData(ctx, "SamplePlugin", ""); err != nil {
		t.Fatalf("DeletePluginData 清空插件命名空间失败: %v", err)
	}
	if _, exists, err := d.GetPluginData(ctx, "SamplePlugin", "other"); err != nil || exists {
		t.Fatalf("DeletePluginData 清空命名空间后键仍存在: exists=%v err=%v", exists, err)
	}
}

func assertAtomicUpsertAndConcurrencyPG(t *testing.T, ctx context.Context, d *DB, legacy bool) {
	t.Helper()

	if legacy {
		// 验证旧库重复行已被幂等清理且保留最新值/累计统计
		var cnt int
		if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM systemconfig WHERE key = 'LegacySeedConfig'`).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("Legacy systemconfig 去重异常: cnt=%d err=%v", cnt, err)
		}
		if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM userconfig WHERE username = 'legacy_user' AND key = 'theme'`).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("Legacy userconfig 去重异常: cnt=%d err=%v", cnt, err)
		}
		if raw, ok, err := d.GetUserConfig(ctx, "legacy_user", "theme"); err != nil || !ok {
			t.Fatalf("Legacy userconfig 读取异常: ok=%v err=%v", ok, err)
		} else if m, _ := raw.(map[string]any); m["mode"] != "dark" {
			t.Fatalf("Legacy userconfig 未保留最新行: %#v", raw)
		}
		if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM plugindata WHERE plugin_id = 'LegacyPlugin' AND key = 'cursor'`).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("Legacy plugindata 去重异常: cnt=%d err=%v", cnt, err)
		}
		var succ, fail int
		if err := d.QueryRow(ctx, `SELECT COUNT(1), COALESCE(SUM(success),0), COALESCE(SUM(fail),0) FROM sitestatistic WHERE domain = 'legacy.example.com'`).Scan(&cnt, &succ, &fail); err != nil || cnt != 1 || succ != 8 || fail != 3 {
			t.Fatalf("Legacy sitestatistic 合并去重异常: cnt=%d succ=%d fail=%d err=%v", cnt, succ, fail, err)
		}
	}

	const workers = 16
	runConcurrent := func(name string, fn func(i int) error) {
		t.Helper()
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if err := fn(idx); err != nil {
					errCh <- err
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("%s 并发写入失败: %v", name, err)
		}
	}

	runConcurrent("SetUserConfig", func(i int) error {
		return d.SetUserConfig(ctx, "race_user", "concurrent_key", map[string]any{"worker": i})
	})
	runConcurrent("SetPluginData", func(i int) error {
		return d.SetPluginData(ctx, "RacePlugin", "concurrent_key", map[string]any{"worker": i})
	})
	runConcurrent("SetConfig", func(i int) error {
		return d.SetConfig(ctx, "RaceConcurrentConfig", map[string]any{"worker": i})
	})
	runConcurrent("RecordSiteStatistic", func(i int) error {
		return d.RecordSiteStatistic(ctx, "Race.EXAMPLE.com", i%2 == 0, 2, "race-err")
	})
	runConcurrent("BatchRecordSiteStatistics", func(i int) error {
		return d.BatchRecordSiteStatistics(ctx, []SiteStatisticDelta{{
			Domain:       "batch-race.example.com",
			SuccessDelta: 2,
			FailDelta:    1,
			LastOK:       i%2 == 0,
			LastErr:      "batch-err",
			ElapsedSec:   3,
		}})
	})

	var cnt int
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM userconfig WHERE username = 'race_user' AND key = 'concurrent_key'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("userconfig 并发首次写入后应严格 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM plugindata WHERE plugin_id = 'RacePlugin' AND key = 'concurrent_key'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("plugindata 并发首次写入后应严格 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM systemconfig WHERE key = 'RaceConcurrentConfig'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("systemconfig 并发首次写入后应严格 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	var succ, fail int
	if err := d.QueryRow(ctx, `SELECT COUNT(1), COALESCE(SUM(success),0), COALESCE(SUM(fail),0) FROM sitestatistic WHERE domain = 'race.example.com'`).Scan(&cnt, &succ, &fail); err != nil || cnt != 1 || succ != 8 || fail != 8 {
		t.Fatalf("RecordSiteStatistic 并发统计异常: cnt=%d succ=%d fail=%d err=%v", cnt, succ, fail, err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(1), COALESCE(SUM(success),0), COALESCE(SUM(fail),0) FROM sitestatistic WHERE domain = 'batch-race.example.com'`).Scan(&cnt, &succ, &fail); err != nil || cnt != 1 || succ != 32 || fail != 16 {
		t.Fatalf("BatchRecordSiteStatistics 并发统计异常: cnt=%d succ=%d fail=%d err=%v", cnt, succ, fail, err)
	}
}

func assertExtensionTablesPG(t *testing.T, ctx context.Context, d *DB) {
	t.Helper()

	// strm_record + strm_mediainfo_cache
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u115/SignalZero.strm",
		MediaRelPath:  "Movies/SignalZero/SignalZero.mkv",
		StorageSlug:   "u115",
		PickCode:      "pc_pg_001",
		CloudPath:     "/media/SignalZero.mkv",
		FileSize:      1048576,
		CloudUploaded: true,
	}); err != nil {
		t.Fatalf("UpsertStrmRecord 失败: %v", err)
	}
	pending, err := d.ListPendingMediaInfoStrms(ctx, 20)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPendingMediaInfoStrms 异常: len=%d err=%v", len(pending), err)
	}
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_pg_001",
		MediaRelPath: "Movies/SignalZero/SignalZero.mkv",
		PickCode:     "pc_pg_001",
		FileSize:     1048576,
		Container:    "mkv",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatalf("UpsertStrmMediaInfo 失败: %v", err)
	}
	readyCnt, pendCnt, failCnt, err := d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil || readyCnt != 1 || pendCnt != 0 || failCnt != 0 {
		t.Fatalf("CountStrmRecordMediaInfoStats 异常: ready=%d pend=%d fail=%d err=%v", readyCnt, pendCnt, failCnt, err)
	}

	// cloud_file_cache 批量 upsert
	if err := d.UpsertCloudFileCacheBatch(ctx, []CloudFileCacheRecord{
		{
			StorageSlug:  "u139",
			RemoteFileID: "fid_001",
			ParentCID:    "root",
			CloudPath:    "/media/SignalZero.mkv",
			FileSize:     1048576,
			IsDir:        false,
		},
	}); err != nil {
		t.Fatalf("UpsertCloudFileCacheBatch 失败: %v", err)
	}
	children, err := d.ListCloudFileCacheChildren(ctx, "u139", "root")
	if err != nil || len(children) != 1 {
		t.Fatalf("ListCloudFileCacheChildren 异常: len=%d err=%v", len(children), err)
	}

	// offline_task_track
	if err := d.UpsertOfflineTaskTrack(ctx, OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      "11223344556677889900aabbccddeeff00112233",
		Name:          "SignalZero",
		FileID:        "f_999",
		Status:        "running",
		Percent:       50.0,
		TransferState: "pending",
	}); err != nil {
		t.Fatalf("UpsertOfflineTaskTrack 失败: %v", err)
	}
	if err := d.UpdateOfflineTaskTrackState(ctx, "u115", "11223344556677889900aabbccddeeff00112233", "transferred", "", 0, "f_999", "wp_1"); err != nil {
		t.Fatalf("UpdateOfflineTaskTrackState 失败: %v", err)
	}
	track, err := d.GetOfflineTaskTrack(ctx, "u115", "11223344556677889900aabbccddeeff00112233")
	if err != nil || track == nil || track.TransferState != "transferred" {
		t.Fatalf("GetOfflineTaskTrack 异常: track=%+v err=%v", track, err)
	}

	// emby_delete_confirm
	confirmID, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
		ServerName: "EmbyMain",
		ItemID:     "item-del-1",
		ItemName:   "Signal Zero",
		ItemPath:   "/media/movies/SignalZero.mkv",
		CloudPath:  "/cloud/SignalZero.mkv",
		StrmPath:   "/strm/u115/SignalZero.strm",
		Status:     "pending",
	})
	if err != nil || confirmID <= 0 {
		t.Fatalf("CreateEmbyDeleteConfirm 失败: id=%d err=%v", confirmID, err)
	}
	claimed, err := d.ClaimEmbyDeleteConfirm(ctx, confirmID, "pending", "executed")
	if err != nil || !claimed {
		t.Fatalf("ClaimEmbyDeleteConfirm 失败: claimed=%v err=%v", claimed, err)
	}

	// Issue #182/#184 PG17 验证：同 (storage_slug, remote_file_id) 非分享迁移 Upsert 零 23505 冲突 + executing_at / last_error / persist_failed 保护
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/OldPath/SignalZero.strm",
		MediaRelPath: "OldPath/SignalZero.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "pg-fid-shared-01",
		PickCode:     "pg-pc-01",
		CloudPath:    "/media/OldPath/SignalZero.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatalf("PG17 首次写入 strm_record 失败: %v", err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/NewPath/SignalZero.strm",
		MediaRelPath: "NewPath/SignalZero.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "pg-fid-shared-01",
		PickCode:     "pg-pc-01",
		CloudPath:    "/media/NewPath/SignalZero.mkv",
		Source:       "life_event",
	}); err != nil {
		t.Fatalf("PG17 同 remote_file_id 迁新路径 Upsert 不应触发 23505: %v", err)
	}
	sharedList, err := d.ListStrmsByRemoteFileID(ctx, "u115", "pg-fid-shared-01")
	if err != nil || len(sharedList) != 1 || sharedList[0].StrmPath != "/strm/u115/NewPath/SignalZero.strm" {
		t.Fatalf("PG17 同 remote_file_id 应收敛为唯一新路径: list=%+v err=%v", sharedList, err)
	}

	confirmID2, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
		ServerName: "EmbyMain",
		ItemID:     "item-del-2",
		ItemName:   "Signal Zero 2",
		Status:     "pending",
	})
	if err != nil || confirmID2 <= 0 {
		t.Fatalf("PG17 CreateEmbyDeleteConfirm 失败: id=%d err=%v", confirmID2, err)
	}
	if ok, err := d.ClaimEmbyDeleteConfirm(ctx, confirmID2, "pending", "executing"); err != nil || !ok {
		t.Fatalf("PG17 ClaimEmbyDeleteConfirm(executing) 失败: ok=%v err=%v", ok, err)
	}
	gotExec, err := d.GetEmbyDeleteConfirmByID(ctx, confirmID2)
	if err != nil || gotExec == nil || gotExec.ExecutingAt == nil {
		t.Fatalf("PG17 executing_at 应已落库: rec=%+v err=%v", gotExec, err)
	}
	if err := d.UpdateEmbyDeleteConfirmLastError(ctx, confirmID2, EmbyDeletePersistFailedPrefix+" pg test"); err != nil {
		t.Fatalf("PG17 UpdateEmbyDeleteConfirmLastError 失败: %v", err)
	}
	if resetN, err := d.ResetExecutingEmbyDeleteConfirms(ctx); err != nil || resetN != 0 {
		t.Fatalf("PG17 [persist_failed] 记录不应被 ResetExecutingEmbyDeleteConfirms 复位: resetN=%d err=%v", resetN, err)
	}

	// Audit Batch 3 (B-11) PG17 验证：5 处前缀 LIKE 对应 *_pattern_ops 索引与 pending_mi_slug 联合索引全部就位
	for _, wantIdx := range []string{
		"idx_strm_record_strm_path_pattern",
		"idx_strm_record_strm_path_c",
		"idx_strm_record_storage_cloud_path_pattern",
		"idx_strm_record_cloud_path_pattern",
		"idx_cloud_file_cache_storage_cloud_path_pattern",
		"ix_transferhistory_src_pattern",
		"ix_strm_record_pending_mi_slug",
	} {
		var idxName string
		if err := d.QueryRow(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?`, wantIdx).Scan(&idxName); err != nil || idxName != wantIdx {
			t.Fatalf("PG17 缺少性能索引 %s: got=%q err=%v", wantIdx, idxName, err)
		}
	}

	// Issue #250 PG17 作用域查询与 COLLATE "C" 游标分页验证
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm2/Neighbor2.strm",
		MediaRelPath: "Neighbor2.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "pg-fid-neighbor2",
		PickCode:     "pg-pc-neighbor2",
		CloudPath:    "/media/Neighbor2.mkv",
	}); err != nil {
		t.Fatalf("PG17 写入 /strm2 边界行失败: %v", err)
	}
	scopedMap, err := d.LoadStrmRecordsByPathPrefixes(ctx, []string{"/strm"})
	if err != nil {
		t.Fatalf("PG17 LoadStrmRecordsByPathPrefixes 失败: %v", err)
	}
	if _, leaked := scopedMap["/strm2/Neighbor2.strm"]; leaked {
		t.Fatalf("PG17 LoadStrmRecordsByPathPrefixes 越界命中了 /strm2")
	}
	if scopedMap["/strm/u115/NewPath/SignalZero.strm"] == nil {
		t.Fatalf("PG17 LoadStrmRecordsByPathPrefixes 漏查了 /strm 下有效记录: %+v", scopedMap)
	}
	auditPage, err := d.ListStrmAuditEntriesByPathPrefixAfter(ctx, "/strm", "", 50)
	if err != nil || len(auditPage) == 0 {
		t.Fatalf("PG17 ListStrmAuditEntriesByPathPrefixAfter 失败: len=%d err=%v", len(auditPage), err)
	}
	for _, item := range auditPage {
		if strings.HasPrefix(item.StrmPath, "/strm2/") {
			t.Fatalf("PG17 游标分页越界命中 /strm2: %+v", item)
		}
	}
}
