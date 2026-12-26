package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch4D_R12_01_StrmMediaInfoStatusMapChunkingAndNullPickCode 验证 H20-R12-01：
// 1. 超过 SQLite 单条语句 32,766 变量上限的大批量 media_rel_path 经分块查询正常返回；
// 2. strm_mediainfo_cache.pick_code / last_error 为 NULL 的行不会因非空 string 扫描失败被静默丢弃。
func TestBatch4D_R12_01_StrmMediaInfoStatusMapChunkingAndNullPickCode(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "r12_01.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	const targetRel = "Movies/NullPickCode.mkv"
	if _, err := d.Exec(ctx, `
		INSERT INTO strm_mediainfo_cache (storage_slug, media_key, media_rel_path, pick_code, probe_status, last_error)
		VALUES ('u115', 'mk_null_pick', ?, NULL, 'ready', NULL)
	`, targetRel); err != nil {
		t.Fatalf("insert NULL pick_code row failed: %v", err)
	}

	// 单查 NULL pick_code 行：DetailMap 与 StatusMap 均须返回 ready
	details, err := d.ListStrmMediaInfoStatusDetailMap(ctx, []string{targetRel})
	if err != nil {
		t.Fatalf("ListStrmMediaInfoStatusDetailMap failed: %v", err)
	}
	if got := details["u115\x00"+targetRel+"\x00"]; got.Status != "ready" {
		t.Fatalf("NULL pick_code 行应在 slug\\x00rp\\x00 命中 ready，实际=%+v", got)
	}
	if got := details["u115\x00"+targetRel]; got.Status != "ready" {
		t.Fatalf("NULL pick_code 行应在 slug\\x00rp 命中 ready，实际=%+v", got)
	}

	statusMap, err := d.ListStrmMediaInfoStatusMap(ctx, []string{targetRel})
	if err != nil {
		t.Fatalf("ListStrmMediaInfoStatusMap failed: %v", err)
	}
	if got := statusMap[targetRel]; got != "ready" {
		t.Fatalf("ListStrmMediaInfoStatusMap 应命中 ready，实际=%q", got)
	}

	// 超过 SQLite 变量上限（35,000 > 32,766）分块查询不得报 too many SQL variables
	const totalPaths = 35000
	relPaths := make([]string, 0, totalPaths+1)
	for i := 0; i < totalPaths; i++ {
		relPaths = append(relPaths, fmt.Sprintf("Movies/Bulk/Item_%05d.mkv", i))
	}
	relPaths = append(relPaths, targetRel)

	bulkDetails, err := d.ListStrmMediaInfoStatusDetailMap(ctx, relPaths)
	if err != nil {
		t.Fatalf("35,000 条路径分块 ListStrmMediaInfoStatusDetailMap 不应失败: %v", err)
	}
	if got := bulkDetails["u115\x00"+targetRel+"\x00"]; got.Status != "ready" {
		t.Fatalf("大批量分块查询应包含末尾 targetRel 的 ready 状态，实际=%+v", got)
	}

	bulkStatus, err := d.ListStrmMediaInfoStatusMap(ctx, relPaths)
	if err != nil {
		t.Fatalf("35,000 条路径分块 ListStrmMediaInfoStatusMap 不应失败: %v", err)
	}
	if got := bulkStatus[targetRel]; got != "ready" {
		t.Fatalf("大批量 ListStrmMediaInfoStatusMap 应包含 targetRel=ready，实际=%q", got)
	}
}

// TestBatch4D_R12_02_SQLitePathURIEscaping 验证 H20-R12-02：
// SQLite 文件路径含 ? / # / %25 / 空格 等 URI 保留字符时，百分号编码后必须精确打开目标物理文件。
func TestBatch4D_R12_02_SQLitePathURIEscaping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		fileName string
	}{
		{name: "question_mark", fileName: "user?prod.db"},
		{name: "hash_and_percent", fileName: "100%25#main prod.db"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			wantPath := filepath.Join(dir, tc.fileName)

			// 预先用标准编码 URI 在真实路径写入哨兵表，确认 db.Open 打开的正是该文件而非截断/解码后的旁路文件
			preDSN := "file:" + (&url.URL{Path: filepath.ToSlash(wantPath)}).EscapedPath()
			rawDB, err := sql.Open("sqlite", preDSN)
			if err != nil {
				t.Fatalf("pre sql.Open failed: %v", err)
			}
			if _, err := rawDB.ExecContext(ctx, `CREATE TABLE batch4d_marker (v TEXT); INSERT INTO batch4d_marker(v) VALUES ('ok')`); err != nil {
				_ = rawDB.Close()
				t.Fatalf("pre seed failed: %v", err)
			}
			_ = rawDB.Close()

			d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: wantPath, WALEnable: true})
			if err != nil {
				t.Fatalf("db.Open(%q) failed: %v", wantPath, err)
			}
			defer d.Close()

			var marker string
			if err := d.QueryRow(ctx, `SELECT v FROM batch4d_marker LIMIT 1`).Scan(&marker); err != nil || marker != "ok" {
				t.Fatalf("未能读到目标文件中的 batch4d_marker，说明打开了错误文件: marker=%q err=%v", marker, err)
			}

			rows, err := d.WritePool.QueryContext(ctx, `PRAGMA database_list`)
			if err != nil {
				t.Fatalf("PRAGMA database_list failed: %v", err)
			}
			defer rows.Close()
			var actualMain string
			for rows.Next() {
				var seq int
				var name, file string
				if err := rows.Scan(&seq, &name, &file); err == nil && name == "main" {
					actualMain = file
				}
			}
			wantEval, err := filepath.EvalSymlinks(wantPath)
			if err != nil {
				wantEval = wantPath
			}
			actualEval, err := filepath.EvalSymlinks(actualMain)
			if err != nil {
				actualEval = actualMain
			}
			if actualEval != wantEval {
				t.Fatalf("SQLite 实际打开路径不匹配: want=%q actual=%q", wantEval, actualEval)
			}
		})
	}
}

// TestBatch4D_R12_03_GetStrmByCloudPathStorageIsolation 验证 H20-R12-03：
// 1. *DB 实现 mediaproxy 期望的三参接口 GetStrmByCloudPath(ctx, storageSlug, cloudPath)；
// 2. 多云存在相同 cloud_path 时按 storage_slug 严格隔离查询，不串记录。
func TestBatch4D_R12_03_GetStrmByCloudPathStorageIsolation(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "r12_03.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	type cloudPathStore interface {
		GetStrmByCloudPath(ctx context.Context, storageSlug, cloudPath string) (*domain.StrmRecord, error)
	}
	cpStore, ok := any(d).(cloudPathStore)
	if !ok {
		t.Fatal("*db.DB 必须实现 mediaproxy 三参 GetStrmByCloudPath(ctx, storageSlug, cloudPath) 接口")
	}

	const sharedCloudPath = "/cloud/shared/Movie (2025)/Movie.mkv"
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/Movie.strm",
		MediaRelPath: "Movies/Movie (2025)/Movie.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "rf_u115_01",
		PickCode:     "pc_u115_01",
		CloudPath:    sharedCloudPath,
	}); err != nil {
		t.Fatalf("upsert u115 failed: %v", err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u139/Movie.strm",
		MediaRelPath: "Movies/Movie (2025)/Movie.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "rf_u139_01",
		CloudPath:    sharedCloudPath,
	}); err != nil {
		t.Fatalf("upsert u139 failed: %v", err)
	}

	got115, err := cpStore.GetStrmByCloudPath(ctx, " U115 ", sharedCloudPath)
	if err != nil || got115 == nil {
		t.Fatalf("查询 u115 记录失败: rec=%+v err=%v", got115, err)
	}
	if got115.StorageSlug != "u115" || got115.RemoteFileID != "rf_u115_01" {
		t.Fatalf("按 u115 查询不应串到 u139: got=%+v", got115)
	}

	got139, err := cpStore.GetStrmByCloudPath(ctx, "u139", sharedCloudPath)
	if err != nil || got139 == nil {
		t.Fatalf("查询 u139 记录失败: rec=%+v err=%v", got139, err)
	}
	if got139.StorageSlug != "u139" || got139.RemoteFileID != "rf_u139_01" {
		t.Fatalf("按 u139 查询结果异常: got=%+v", got139)
	}
}

// TestBatch4D_R12_04_SQLiteMemoryInstanceIsolation 验证 H20-R12-04：
// 同进程多次 Open(":memory:") 必须彼此完全物理隔离，互不串库且不产生实例级缓存交叉脏读。
func TestBatch4D_R12_04_SQLiteMemoryInstanceIsolation(t *testing.T) {
	ctx := context.Background()
	d1, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open d1 failed: %v", err)
	}
	defer d1.Close()

	d2, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open d2 failed: %v", err)
	}
	defer d2.Close()

	if err := d1.SetConfig(ctx, "mem_iso_key", "from_d1"); err != nil {
		t.Fatalf("d1.SetConfig failed: %v", err)
	}
	if raw, ok, err := d2.GetConfigRaw(ctx, "mem_iso_key"); err != nil || ok {
		t.Fatalf("d2 不应读到 d1 写入的内存库数据: ok=%v raw=%q err=%v", ok, raw, err)
	}
	if err := d2.SetConfig(ctx, "mem_iso_key", "from_d2"); err != nil {
		t.Fatalf("d2.SetConfig failed: %v", err)
	}
	v1, ok1, err := d1.GetConfig(ctx, "mem_iso_key")
	if err != nil || !ok1 || v1 != "from_d1" {
		t.Fatalf("d1 应保持 from_d1，实际 ok=%v v=%v err=%v", ok1, v1, err)
	}
	v2, ok2, err := d2.GetConfig(ctx, "mem_iso_key")
	if err != nil || !ok2 || v2 != "from_d2" {
		t.Fatalf("d2 应保持 from_d2，实际 ok=%v v=%v err=%v", ok2, v2, err)
	}
}

// TestBatch4D_R12_05_PostgresIPv6DSNHostPort 验证 H20-R12-05：
// buildPostgresDSN 使用 net.JoinHostPort 安全包裹 IPv6 主机地址并被 pgx.ParseConfig 正确解析。
func TestBatch4D_R12_05_PostgresIPv6DSNHostPort(t *testing.T) {
	cases := []struct {
		pgHost   string
		pgPort   int
		wantHost string
		wantPort uint16
	}{
		{pgHost: "::1", pgPort: 5432, wantHost: "::1", wantPort: 5432},
		{pgHost: "[::1]", pgPort: 5433, wantHost: "::1", wantPort: 5433},
		{pgHost: "fd00::1", pgPort: 15432, wantHost: "fd00::1", wantPort: 15432},
		{pgHost: "127.0.0.1", pgPort: 5432, wantHost: "127.0.0.1", wantPort: 5432},
		{pgHost: "pg.example.internal", pgPort: 5432, wantHost: "pg.example.internal", wantPort: 5432},
	}

	for _, tc := range cases {
		dsn := buildPostgresDSN(Config{
			PGHost:     tc.pgHost,
			PGPort:     tc.pgPort,
			PGDatabase: "mpdb",
			PGUsername: "mp",
			PGPassword: "secret",
			PGSSLMode:  "disable",
		})
		parsed, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("pgx.ParseConfig(%q) 失败: %v", dsn, err)
		}
		if parsed.Host != tc.wantHost || parsed.Port != tc.wantPort {
			t.Fatalf("PGHost=%q 解析异常: dsn=%q got=(%q:%d) want=(%q:%d)",
				tc.pgHost, dsn, parsed.Host, parsed.Port, tc.wantHost, tc.wantPort)
		}
	}
}

// TestBatch4D_R12_06_MediaInfoDetailMapStorageSlugIsolation 验证 H20-R12-06：
// ListStrmMediaInfoStatusDetailMap 严格按 storage_slug 隔离键空间，不写跨云裸 media_rel_path 键。
func TestBatch4D_R12_06_MediaInfoDetailMapStorageSlugIsolation(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "r12_06.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	const rel = "Movies/CrossCloud.mkv"
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u139",
		MediaKey:     "file:139_file_1",
		MediaRelPath: rel,
		PickCode:     "",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatalf("UpsertStrmMediaInfo u139 failed: %v", err)
	}

	details, err := d.ListStrmMediaInfoStatusDetailMap(ctx, []string{rel})
	if err != nil {
		t.Fatalf("ListStrmMediaInfoStatusDetailMap failed: %v", err)
	}
	if _, leaked := details[rel]; leaked {
		t.Fatalf("不应写入跨云裸 relPath 键: details=%+v", details)
	}
	if _, leaked := details["u115\x00"+rel]; leaked {
		t.Fatalf("u139 缓存不应泄漏到 u115 键空间: details=%+v", details)
	}
	if _, leaked := details["u115\x00"+rel+"\x00"]; leaked {
		t.Fatalf("u139 缓存不应泄漏到 u115 空 pick 键空间: details=%+v", details)
	}
	if got := details["u139\x00"+rel+"\x00"]; got.Status != "ready" {
		t.Fatalf("u139 精确空 pick 键应命中 ready，实际=%+v", got)
	}
	if got := details["u139\x00"+rel]; got.Status != "ready" {
		t.Fatalf("u139 同云兜底键应命中 ready，实际=%+v", got)
	}
}

// TestBatch4D_R12_07_DeleteOfflineTaskTrackByHashSlugNormalization 验证 H20-R12-07：
// DeleteOfflineTaskTrackByHash 对 storageSlug 做归一化，大小写/空白差异不再静默删空失败。
func TestBatch4D_R12_07_DeleteOfflineTaskTrackByHashSlugNormalization(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "r12_07.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	const hash = "ABCDEF1234567890"
	for _, delSlug := range []string{"U115", " u115 ", " U115 "} {
		if err := d.UpsertOfflineTaskTrack(ctx, OfflineTaskTrackRecord{
			StorageSlug:   " U115 ",
			InfoHash:      hash,
			Name:          "Sample Release",
			Status:        "downloading",
			TransferState: "pending",
			UpdatedAt:     time.Now().UTC(),
		}); err != nil {
			t.Fatalf("UpsertOfflineTaskTrack failed: %v", err)
		}
		if err := d.DeleteOfflineTaskTrackByHash(ctx, delSlug, strings.ToUpper(hash)); err != nil {
			t.Fatalf("DeleteOfflineTaskTrackByHash(%q) failed: %v", delSlug, err)
		}
		got, err := d.GetOfflineTaskTrack(ctx, "u115", hash)
		if err != nil {
			t.Fatalf("GetOfflineTaskTrack failed: %v", err)
		}
		if got != nil {
			t.Fatalf("DeleteOfflineTaskTrackByHash(%q) 后记录应已删除，实际残留=%+v", delSlug, got)
		}
	}
}

// TestBatch4D_RB01_BatchGetTransferHashStatesNullStatus 验证 [RB-01]：
// transferhistory 存在 status IS NULL 的历史行时，BatchGetTransferHashStates 不得报 scan 错误，且不误判为 Succeeded。
func TestBatch4D_RB01_BatchGetTransferHashStatesNullStatus(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "rb_01.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	if _, err := d.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, mode, type, title, status, errmsg, download_hash)
		VALUES ('/downloads/null_status.mkv', '/library/null_status.mkv', 'move', '电影', 'NullRow', NULL, 'legacy null row', 'hash_null_01')
	`); err != nil {
		t.Fatalf("insert NULL status row failed: %v", err)
	}
	if _, err := d.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, mode, type, title, status, errmsg, download_hash)
		VALUES ('/downloads/ok.mkv', '/library/ok.mkv', 'move', '电影', 'OkRow', ?, '', 'hash_ok_01')
	`, true); err != nil {
		t.Fatalf("insert ok status row failed: %v", err)
	}

	states, err := d.BatchGetTransferHashStates(ctx, []string{"hash_null_01", "hash_ok_01"})
	if err != nil {
		t.Fatalf("BatchGetTransferHashStates 遇 NULL status 不应失败: %v", err)
	}
	if states["hash_null_01"].Succeeded {
		t.Fatalf("NULL status 行不应判定为 Succeeded=true: %+v", states["hash_null_01"])
	}
	if !states["hash_ok_01"].Succeeded || !states["hash_ok_01"].Handled {
		t.Fatalf("正常成功行应判定为 Succeeded=true, Handled=true: %+v", states["hash_ok_01"])
	}
}

// TestBatch4D_R17_06_McpScopesFailClosed 验证 H20-R17-06（DB 层）：
// encodeMcpScopes / decodeMcpScopes 对显式空权限 []、nil、空字符串、null 及损坏 JSON 严格 Fail-Closed 返回非 nil 零权限切片。
func TestBatch4D_R17_06_McpScopesFailClosed(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "r17_06.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer d.Close()

	if got := encodeMcpScopes([]string{}); got != "[]" {
		t.Fatalf("encodeMcpScopes([]string{}) 应返回 \"[]\"，实际=%q", got)
	}
	if got := encodeMcpScopes(nil); got != "[]" {
		t.Fatalf("encodeMcpScopes(nil) 应返回 \"[]\"，实际=%q", got)
	}

	for _, raw := range []string{"", "   ", "[]", "null", "{broken-json", `{"admin":true}`} {
		decoded := decodeMcpScopes(raw)
		if decoded == nil || len(decoded) != 0 {
			t.Fatalf("decodeMcpScopes(%q) 必须 Fail-Closed 返回非 nil 空切片，实际=%#v", raw, decoded)
		}
	}

	// 持久化验证：显式传入空切片写入并回读均为零权限
	created, err := d.CreateMcpApiKey(ctx, &McpApiKey{
		UserID:        1,
		OwnerIdentity: "owner-1",
		KeyID:         "kid_empty",
		KeyHash:       "hash_empty",
		KeyPrefix:     "mpm_empty",
		Name:          "EmptyScopeKey",
		Scopes:        []string{},
	})
	if err != nil {
		t.Fatalf("CreateMcpApiKey failed: %v", err)
	}
	if created.Scopes == nil || len(created.Scopes) != 0 {
		t.Fatalf("CreateMcpApiKey(Scopes: []) 返回应为零权限非 nil 切片，实际=%#v", created.Scopes)
	}
	fetched, err := d.GetMcpApiKeyByHash(ctx, "hash_empty")
	if err != nil || fetched == nil {
		t.Fatalf("GetMcpApiKeyByHash failed: got=%+v err=%v", fetched, err)
	}
	if fetched.Scopes == nil || len(fetched.Scopes) != 0 {
		t.Fatalf("回读显式空权限令牌必须保持非 nil 空切片，实际=%#v", fetched.Scopes)
	}

	// 损坏 JSON 行回读同样必须 Fail-Closed 返回非 nil 空切片
	if _, err := d.Exec(ctx, `
		INSERT INTO mcpapikey (user_id, owner_identity, key_id, key_hash, key_prefix, name, scopes, created_at)
		VALUES (1, 'owner-1', 'kid_corrupt', 'hash_corrupt', 'mpm_corrupt', 'CorruptScopeKey', '{broken-json', ?)
	`, time.Now().UTC()); err != nil {
		t.Fatalf("insert corrupt scope row failed: %v", err)
	}
	corrupt, err := d.GetMcpApiKeyByHash(ctx, "hash_corrupt")
	if err != nil || corrupt == nil {
		t.Fatalf("GetMcpApiKeyByHash corrupt failed: got=%+v err=%v", corrupt, err)
	}
	if corrupt.Scopes == nil || len(corrupt.Scopes) != 0 {
		t.Fatalf("损坏 JSON 权限行必须 Fail-Closed 返回非 nil 空切片，实际=%#v", corrupt.Scopes)
	}
}
