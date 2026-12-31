package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func generateUUIDHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func decodeJSONValue(raw sql.NullString) any {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(raw.String), &v); err != nil {
		// 兼容历史纯字符串未加引号的情况
		return raw.String
	}
	return v
}

func encodeJSONValue(v any) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{Valid: false}, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(raw), Valid: true}, nil
}

// ==================== SystemConfig (实现 domain.SystemConfigStore) ====================

const cloud115LifeCursorKeyPrefix = "Cloud115LifeCursor:"

// runtimeStateConfigKeys 标识存储在 systemconfig 中、但属于高频或大体积运行状态的键。
// 这些键与常规系统配置快照完全解耦：
//   - 不进入常规配置全表快照（SQL 层面直接过滤，避免读取与解码数 MB 状态 JSON）；
//   - 写入/删除这些键不失效常规配置缓存；
//   - 仍可通过 GetConfigRaw（无损 64 位整数）或 GetConfig（单键索引直查）随时读写，保持零迁移向后兼容。
var runtimeStateConfigKeys = []string{
	"DirectoryMonitorProcessedState",
	"U115DirectoryMonitorProcessedState",
	"Cloud115PendingResumes",
	"Cloud115UploadHashCache",
	"NotificationReadState",
	"SiteMessageSentState",
	"MediaServerSyncState",
	"SubscribeInFlightLeases",
	"__revoked_jwt_tokens__",
}

// directReadConfigKeys 标识仍保留在常规配置快照（供 ListConfigs/ListConfigsByPrefix 使用）、
// 但单键 GetConfig 时绕过进程缓存直接点查 DB 的安全敏感配置键，确保跨实例实时一致性。
func isDirectReadConfigKey(key string) bool {
	return key == "Env:API_TOKEN"
}

const (
	defaultConfigCacheTTL = 2 * time.Second
	defaultUserCacheTTL   = 2 * time.Second
)

type dbCacheTTLState struct {
	configLoadedAtNano atomic.Int64
	configTTLOverride  atomic.Int64 // 0=使用默认 TTL, >0=自定义纳秒, <0=禁用缓存(立即过期)
	userLoadedAtNano   atomic.Int64
	userTTLOverride    atomic.Int64 // 0=使用默认 TTL, >0=自定义纳秒, <0=禁用缓存(立即过期)
}

var (
	dbCacheTTLStateMu sync.RWMutex
	dbCacheTTLStates  = make(map[weak.Pointer[DB]]*dbCacheTTLState)
)

func (d *DB) cacheTTLState() *dbCacheTTLState {
	wp := weak.Make(d)
	dbCacheTTLStateMu.RLock()
	st := dbCacheTTLStates[wp]
	dbCacheTTLStateMu.RUnlock()
	if st != nil {
		return st
	}
	dbCacheTTLStateMu.Lock()
	if st = dbCacheTTLStates[wp]; st == nil {
		st = &dbCacheTTLState{}
		dbCacheTTLStates[wp] = st
		runtime.AddCleanup(d, func(key weak.Pointer[DB]) {
			dbCacheTTLStateMu.Lock()
			delete(dbCacheTTLStates, key)
			dbCacheTTLStateMu.Unlock()
		}, wp)
	}
	dbCacheTTLStateMu.Unlock()
	return st
}

func (d *DB) effectiveConfigCacheTTL() time.Duration {
	if d == nil {
		return defaultConfigCacheTTL
	}
	ov := d.cacheTTLState().configTTLOverride.Load()
	if ov < 0 {
		return 0
	}
	if ov > 0 {
		return time.Duration(ov)
	}
	return defaultConfigCacheTTL
}

func (d *DB) effectiveUserCacheTTL() time.Duration {
	if d == nil {
		return defaultUserCacheTTL
	}
	ov := d.cacheTTLState().userTTLOverride.Load()
	if ov < 0 {
		return 0
	}
	if ov > 0 {
		return time.Duration(ov)
	}
	return defaultUserCacheTTL
}

// SetConfigCacheTTL 配置常规配置快照缓存的短 TTL（<=0 表示立即过期，便于单测验证跨实例刷新）。
func (d *DB) SetConfigCacheTTL(ttl time.Duration) {
	if d == nil {
		return
	}
	st := d.cacheTTLState()
	if ttl <= 0 {
		st.configTTLOverride.Store(-1)
		return
	}
	st.configTTLOverride.Store(int64(ttl))
}

// SetUserCacheTTL 配置用户快照缓存的短 TTL（<=0 表示立即过期，便于单测验证跨实例刷新）。
func (d *DB) SetUserCacheTTL(ttl time.Duration) {
	if d == nil {
		return
	}
	st := d.cacheTTLState()
	if ttl <= 0 {
		st.userTTLOverride.Store(-1)
		return
	}
	st.userTTLOverride.Store(int64(ttl))
}

func isSnapshotFresh(loadedAtNano int64, ttl time.Duration, nowNano int64) bool {
	if ttl <= 0 || loadedAtNano <= 0 {
		return false
	}
	return nowNano-loadedAtNano < int64(ttl)
}

func isRuntimeStateConfigKey(key string) bool {
	if strings.HasPrefix(key, cloud115LifeCursorKeyPrefix) {
		return true
	}
	for _, k := range runtimeStateConfigKeys {
		if key == k {
			return true
		}
	}
	return false
}

var (
	loadConfigSnapshotSQL  = buildLoadConfigSnapshotSQL()
	loadConfigSnapshotArgs = buildLoadConfigSnapshotArgs()
)

func buildLoadConfigSnapshotSQL() string {
	placeholders := make([]string, len(runtimeStateConfigKeys))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	return fmt.Sprintf(
		`SELECT key, value FROM systemconfig WHERE key NOT IN (%s) AND SUBSTR(key, 1, %d) <> ? ORDER BY id ASC`,
		strings.Join(placeholders, ", "),
		len(cloud115LifeCursorKeyPrefix),
	)
}

func buildLoadConfigSnapshotArgs() []any {
	args := make([]any, 0, len(runtimeStateConfigKeys)+1)
	for _, k := range runtimeStateConfigKeys {
		args = append(args, k)
	}
	args = append(args, cloud115LifeCursorKeyPrefix)
	return args
}

func cloneConfigValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = cloneConfigValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = cloneConfigValue(val)
		}
		return cp
	default:
		return v
	}
}

func (d *DB) queryConfigSnapshot(ctx context.Context) (*configCacheSnapshot, error) {
	d.configSnapshotLoads.Add(1)
	rows, err := d.Query(ctx, loadConfigSnapshotSQL, loadConfigSnapshotArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vals := make(map[string]any, 64)
	for rows.Next() {
		var k sql.NullString
		var v sql.NullString
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		if k.Valid && k.String != "" {
			vals[k.String] = decodeJSONValue(v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if hook := d.testConfigSnapshotAfterQueryHook; hook != nil {
		hook()
	}
	return &configCacheSnapshot{values: vals}, nil
}

func (d *DB) loadConfigSnapshot(ctx context.Context) (*configCacheSnapshot, error) {
	st := d.cacheTTLState()
	ttl := d.effectiveConfigCacheTTL()
	nowNano := time.Now().UnixNano()
	if snap := d.configCache.Load(); snap != nil && isSnapshotFresh(st.configLoadedAtNano.Load(), ttl, nowNano) {
		return snap, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	d.configCacheMu.Lock()
	nowNano = time.Now().UnixNano()
	if snap := d.configCache.Load(); snap != nil && isSnapshotFresh(st.configLoadedAtNano.Load(), ttl, nowNano) {
		d.configCacheMu.Unlock()
		return snap, nil
	}
	gen := d.configCacheGen.Load()
	if flight := d.configCacheFlight; flight != nil && flight.gen == gen {
		d.configCacheMu.Unlock()
		if ctx != nil {
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			<-flight.done
		}
		return flight.snap, flight.err
	}
	flight := &configSnapshotFlight{
		gen:  gen,
		done: make(chan struct{}),
	}
	d.configCacheFlight = flight
	d.configCacheMu.Unlock()

	completed := false
	defer func() {
		if !completed {
			d.configCacheMu.Lock()
			flight.err = errors.New("加载 systemconfig 快照异常中断")
			if d.configCacheFlight == flight {
				d.configCacheFlight = nil
			}
			close(flight.done)
			d.configCacheMu.Unlock()
		}
	}()

	// 使用 WithoutCancel 隔离单个等待者的取消信号，防止拖垮同代合并的并发读请求。
	queryCtx := context.Background()
	if ctx != nil {
		queryCtx = context.WithoutCancel(ctx)
	}
	snap, err := d.queryConfigSnapshot(queryCtx)

	d.configCacheMu.Lock()
	flight.snap = snap
	flight.err = err
	if err == nil && d.configCacheGen.Load() == gen {
		st.configLoadedAtNano.Store(time.Now().UnixNano())
		d.configCache.Store(snap)
	}
	if d.configCacheFlight == flight {
		d.configCacheFlight = nil
	}
	completed = true
	close(flight.done)
	d.configCacheMu.Unlock()

	if err != nil {
		return nil, err
	}
	return snap, nil
}

func (d *DB) getConfigDirect(ctx context.Context, key string) (any, bool, error) {
	var raw sql.NullString
	err := d.QueryRow(ctx, `SELECT value FROM systemconfig WHERE key = ? ORDER BY id DESC LIMIT 1`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return decodeJSONValue(raw), true, nil
}

// GetConfig 读取 systemconfig 中指定键的值（常规配置命中进程内短 TTL 原子快照缓存，运行状态键与安全敏感键按单键索引直查）。
func (d *DB) GetConfig(ctx context.Context, key string) (any, bool, error) {
	if isRuntimeStateConfigKey(key) || isDirectReadConfigKey(key) {
		return d.getConfigDirect(ctx, key)
	}
	snap, err := d.loadConfigSnapshot(ctx)
	if err != nil {
		return nil, false, err
	}
	val, ok := snap.values[key]
	if !ok {
		return nil, false, nil
	}
	return cloneConfigValue(val), true, nil
}

// GetConfigRaw 直接读取 systemconfig 中指定键的原始字符串列（绕过 any/float64 二次编解码，保证 64 位整数无损反序列化）。
func (d *DB) GetConfigRaw(ctx context.Context, key string) (string, bool, error) {
	var raw sql.NullString
	err := d.QueryRow(ctx, `SELECT value FROM systemconfig WHERE key = ? ORDER BY id DESC LIMIT 1`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !raw.Valid {
		return "", false, nil
	}
	return raw.String, true, nil
}

// SetConfig 写入或更新 systemconfig 中指定键（按 key 原子 ON CONFLICT DO UPDATE，兼容 SQLite 3.24+ 与 PostgreSQL 17）。
func (d *DB) SetConfig(ctx context.Context, key string, value any) error {
	encoded, err := encodeJSONValue(value)
	if err != nil {
		return err
	}
	const upsertSQL = `INSERT INTO systemconfig (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`
	if isRuntimeStateConfigKey(key) {
		// 运行状态键不进入常规配置快照，直接写库避免误伤常规配置缓存
		_, err = d.WritePool.ExecContext(ctx, d.Rebind(upsertSQL), key, encoded)
		return err
	}
	_, err = d.Exec(ctx, upsertSQL, key, encoded)
	return err
}

// DeleteConfig 删除 systemconfig 中指定键。
func (d *DB) DeleteConfig(ctx context.Context, key string) error {
	const deleteSQL = `DELETE FROM systemconfig WHERE key = ?`
	if isRuntimeStateConfigKey(key) {
		_, err := d.WritePool.ExecContext(ctx, d.Rebind(deleteSQL), key)
		return err
	}
	_, err := d.Exec(ctx, deleteSQL, key)
	return err
}

func parseConfigInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

// MergeJSONInt64MapConfig 在写事务内原子读取、裁剪过期项、合并新增项并持久化 map[string]int64 配置键。
// SQLite 依托 WritePool 单写连接 + BEGIN IMMEDIATE，PostgreSQL 17 依托事务级 pg_advisory_xact_lock + FOR UPDATE，
// 彻底消除跨实例先后写入同一配置键导致的快照覆盖丢更新问题。
func (d *DB) MergeJSONInt64MapConfig(
	ctx context.Context,
	key string,
	additions map[string]int64,
	deletions map[string]struct{},
	minExp int64,
	deleteIfEmpty bool,
) (merged map[string]int64, rawJSON string, persisted bool, err error) {
	if d == nil || d.WritePool == nil {
		return nil, "", false, errors.New("database write pool is nil")
	}
	rawTx, err := d.WritePool.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = rawTx.Rollback()
		}
	}()

	if d.Dialect == DialectPostgres {
		var ignored any
		if lerr := rawTx.QueryRowContext(ctx, d.Rebind(`SELECT pg_advisory_xact_lock(hashtext(?))`), "sysconf:"+key).Scan(&ignored); lerr != nil {
			return nil, "", false, lerr
		}
	}

	selectSQL := `SELECT value FROM systemconfig WHERE key = ? ORDER BY id DESC LIMIT 1`
	if d.Dialect == DialectPostgres {
		selectSQL += ` FOR UPDATE`
	}
	var curRaw sql.NullString
	qerr := rawTx.QueryRowContext(ctx, d.Rebind(selectSQL), key).Scan(&curRaw)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, "", false, qerr
	}

	merged = make(map[string]int64, len(additions))
	if qerr == nil && curRaw.Valid && strings.TrimSpace(curRaw.String) != "" {
		if decoded := decodeJSONValue(curRaw); decoded != nil {
			switch m := decoded.(type) {
			case map[string]any:
				for k, v := range m {
					if strings.TrimSpace(k) == "" {
						continue
					}
					if _, drop := deletions[k]; drop {
						continue
					}
					if exp, ok := parseConfigInt64(v); ok && exp > minExp {
						merged[k] = exp
					}
				}
			case map[string]int64:
				for k, exp := range m {
					if strings.TrimSpace(k) == "" || exp <= minExp {
						continue
					}
					if _, drop := deletions[k]; drop {
						continue
					}
					merged[k] = exp
				}
			}
		}
	}

	for k, exp := range additions {
		if strings.TrimSpace(k) == "" || exp <= minExp {
			continue
		}
		if cur, exists := merged[k]; !exists || exp > cur {
			merged[k] = exp
		}
	}

	if len(merged) == 0 && deleteIfEmpty {
		if _, derr := rawTx.ExecContext(ctx, d.Rebind(`DELETE FROM systemconfig WHERE key = ?`), key); derr != nil {
			return nil, "", false, derr
		}
		rawJSON = ""
		persisted = false
	} else {
		enc, merr := encodeJSONValue(merged)
		if merr != nil {
			return nil, "", false, merr
		}
		const upsertSQL = `INSERT INTO systemconfig (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`
		if _, uerr := rawTx.ExecContext(ctx, d.Rebind(upsertSQL), key, enc); uerr != nil {
			return nil, "", false, uerr
		}
		rawJSON = enc.String
		persisted = true
	}

	if cerr := rawTx.Commit(); cerr != nil {
		return nil, "", false, cerr
	}
	committed = true
	if !isRuntimeStateConfigKey(key) {
		d.invalidateConfigCache()
	}
	return merged, rawJSON, persisted, nil
}

// ListConfigsByPrefix 按键前缀返回匹配的常规 systemconfig 键值对独立副本（命中进程内原子快照缓存，仅深拷贝匹配项）。
func (d *DB) ListConfigsByPrefix(ctx context.Context, prefix string) (map[string]any, error) {
	snap, err := d.loadConfigSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if prefix == "" {
		out := make(map[string]any, len(snap.values))
		for k, v := range snap.values {
			out[k] = cloneConfigValue(v)
		}
		return out, nil
	}
	out := make(map[string]any)
	for k, v := range snap.values {
		if strings.HasPrefix(k, prefix) {
			out[k] = cloneConfigValue(v)
		}
	}
	return out, nil
}

// ListConfigs 返回全部常规 systemconfig 键值对映射（命中进程内原子快照缓存并返回独立副本）。
func (d *DB) ListConfigs(ctx context.Context) (map[string]any, error) {
	return d.ListConfigsByPrefix(ctx, "")
}

var (
	_ domain.SystemConfigStore        = (*DB)(nil)
	_ domain.SystemConfigPrefixLister = (*DB)(nil)
)

// ==================== User & UserConfig ====================

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var email, hash, avatar, otpSecret, settingsRaw, notifID sql.NullString
	var isActive, isSuper, isOTP sql.NullBool
	err := row.Scan(
		&u.ID, &u.Name, &email, &hash, &isActive, &isSuper,
		&avatar, &isOTP, &otpSecret, &settingsRaw, &notifID,
	)
	if err != nil {
		return nil, err
	}
	u.Email = email.String
	u.HashedPassword = hash.String
	u.IsActive = !isActive.Valid || isActive.Bool
	u.IsSuperuser = isSuper.Valid && isSuper.Bool
	u.Avatar = avatar.String
	u.IsOTP = isOTP.Valid && isOTP.Bool
	u.OTPSecret = otpSecret.String
	u.NotificationIdentity = notifID.String
	u.Settings = map[string]any{}
	if settingsRaw.Valid && strings.TrimSpace(settingsRaw.String) != "" {
		_ = json.Unmarshal([]byte(settingsRaw.String), &u.Settings)
	}
	return &u, nil
}

const userSelectCols = `id, name, email, hashed_password, is_active, is_superuser, avatar, is_otp, otp_secret, settings, notification_identity`

func cloneUser(u *User) *User {
	if u == nil {
		return nil
	}
	cp := *u
	if u.Settings != nil {
		cp.Settings = make(map[string]any, len(u.Settings))
		for k, v := range u.Settings {
			cp.Settings[k] = cloneConfigValue(v)
		}
	}
	return &cp
}

func (d *DB) loadUserSnapshot(ctx context.Context) (*userCacheSnapshot, error) {
	st := d.cacheTTLState()
	ttl := d.effectiveUserCacheTTL()
	nowNano := time.Now().UnixNano()
	if snap := d.userCache.Load(); snap != nil && isSnapshotFresh(st.userLoadedAtNano.Load(), ttl, nowNano) {
		return snap, nil
	}
	genBefore := d.userCacheGen.Load()
	rows, err := d.Query(ctx, `SELECT `+userSelectCols+` FROM "user" ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[int64]*User, 8)
	byName := make(map[string]*User, 8)
	byLowerName := make(map[string]*User, 8)
	var cnt int64
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		byID[u.ID] = u
		if u.Name != "" {
			byName[u.Name] = u
			low := strings.ToLower(strings.TrimSpace(u.Name))
			if low != "" {
				prev, exists := byLowerName[low]
				// 同名大小写历史脏数据并存时，优先保留超管或已禁用记录，防止活跃普通号掩盖安全态
				if !exists || (u.IsSuperuser && !prev.IsSuperuser) || (!u.IsActive && prev.IsActive && !prev.IsSuperuser) {
					byLowerName[low] = u
				}
			}
		}
		cnt++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &userCacheSnapshot{byID: byID, byName: byName, byLowerName: byLowerName, count: cnt}
	// 原子校验读取期间未发生写失效，防止并发写期间读到的旧快照永久写回缓存
	d.userCacheMu.Lock()
	if d.userCacheGen.Load() == genBefore {
		st.userLoadedAtNano.Store(time.Now().UnixNano())
		d.userCache.Store(snap)
	}
	d.userCacheMu.Unlock()
	return snap, nil
}

// GetUserByIDDirect 绕过进程内 userCache，直接按主键索引从数据库点查用户记录，
// 供 JWT 鉴权等安全关键路径实时感知跨实例改密与禁用操作。
func (d *DB) GetUserByIDDirect(ctx context.Context, id int64) (*User, error) {
	u, err := scanUser(d.QueryRow(ctx, `SELECT `+userSelectCols+` FROM "user" WHERE id = ? LIMIT 1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// GetUserByID 按主键查询用户（命中进程内短 TTL 原子快照缓存，写操作自动失效）。
func (d *DB) GetUserByID(ctx context.Context, id int64) (*User, error) {
	snap, err := d.loadUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return cloneUser(snap.byID[id]), nil
}

// GetUserByName 按用户名精确查询用户（命中进程内原子快照缓存，写操作自动失效）。
func (d *DB) GetUserByName(ctx context.Context, name string) (*User, error) {
	snap, err := d.loadUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return cloneUser(snap.byName[name]), nil
}

// GetUserByNameFold 按用户名大小写不敏感查询用户（优先命中精确名，再按小写名折半查重），
// 用于登录鉴权与外部辅助认证建号防重，防止大小写差异绕过本地禁用/超管保护。
func (d *DB) GetUserByNameFold(ctx context.Context, name string) (*User, error) {
	snap, err := d.loadUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, nil
	}
	low := strings.ToLower(trimmed)
	if u := snap.byLowerName[low]; u != nil {
		// 若存在同名不同大小写的禁用或超管记录，优先返回该安全敏感记录
		if u.IsSuperuser || !u.IsActive {
			return cloneUser(u), nil
		}
	}
	if u := snap.byName[trimmed]; u != nil {
		return cloneUser(u), nil
	}
	return cloneUser(snap.byLowerName[low]), nil
}

// CountUsers 返回当前用户总数（命中进程内原子快照缓存）。
func (d *DB) CountUsers(ctx context.Context) (int64, error) {
	snap, err := d.loadUserSnapshot(ctx)
	if err != nil {
		return 0, err
	}
	return snap.count, nil
}

// ListActiveSuperusers 返回当前全部活跃超级管理员（is_superuser=true && is_active=true），
// 命中进程内原子快照缓存且在任意 user 表写操作后自动失效，确保运行期变更零重启实时生效。
func (d *DB) ListActiveSuperusers(ctx context.Context) ([]User, error) {
	snap, err := d.loadUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(snap.byID))
	for id, u := range snap.byID {
		if u != nil && u.IsSuperuser && u.IsActive {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]User, 0, len(ids))
	for _, id := range ids {
		if cp := cloneUser(snap.byID[id]); cp != nil {
			out = append(out, *cp)
		}
	}
	return out, nil
}

// CreateUser 创建新用户并返回持久化后的记录。
func (d *DB) CreateUser(ctx context.Context, u *User) (*User, error) {
	if u.NotificationIdentity == "" {
		u.NotificationIdentity = generateUUIDHex()
	}
	if u.Settings == nil {
		u.Settings = map[string]any{}
	}
	settingsJSON, err := encodeJSONValue(u.Settings)
	if err != nil {
		return nil, err
	}
	if d.Dialect == DialectPostgres {
		err = d.QueryRowWrite(ctx,
			`INSERT INTO "user" (name, email, hashed_password, is_active, is_superuser, avatar, is_otp, otp_secret, settings, notification_identity)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			u.Name, u.Email, u.HashedPassword, u.IsActive, u.IsSuperuser,
			u.Avatar, u.IsOTP, u.OTPSecret, settingsJSON, u.NotificationIdentity,
		).Scan(&u.ID)
		return u, err
	}
	res, err := d.Exec(ctx,
		`INSERT INTO "user" (name, email, hashed_password, is_active, is_superuser, avatar, is_otp, otp_secret, settings, notification_identity)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.Name, u.Email, u.HashedPassword, u.IsActive, u.IsSuperuser,
		u.Avatar, u.IsOTP, u.OTPSecret, settingsJSON, u.NotificationIdentity,
	)
	if err != nil {
		return nil, err
	}
	u.ID, _ = res.LastInsertId()
	return u, nil
}

// UpdateUserProfile 更新用户资料（只允许安全字段：email, hashed_password, avatar, settings）。
func (d *DB) UpdateUserProfile(ctx context.Context, userID int64, email, hashedPassword, avatar *string, settings map[string]any) error {
	sets := []string{}
	args := []any{}
	if email != nil {
		sets = append(sets, "email = ?")
		args = append(args, *email)
	}
	if hashedPassword != nil {
		sets = append(sets, "hashed_password = ?")
		args = append(args, *hashedPassword)
	}
	if avatar != nil {
		sets = append(sets, "avatar = ?")
		args = append(args, *avatar)
	}
	if settings != nil {
		enc, err := encodeJSONValue(settings)
		if err != nil {
			return err
		}
		sets = append(sets, "settings = ?")
		args = append(args, enc)
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, userID)
	_, err := d.Exec(ctx, `UPDATE "user" SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	return err
}

// UpdateUserOTP 更新用户 TOTP 启用状态与密钥。
func (d *DB) UpdateUserOTP(ctx context.Context, username string, enabled bool, secret string) error {
	_, err := d.Exec(ctx, `UPDATE "user" SET is_otp = ?, otp_secret = ? WHERE name = ?`, enabled, secret, username)
	return err
}

// GetUserConfig 读取 userconfig 中指定用户的配置值。
func (d *DB) GetUserConfig(ctx context.Context, username, key string) (any, bool, error) {
	var raw sql.NullString
	err := d.QueryRow(ctx, `SELECT value FROM userconfig WHERE username = ? AND key = ? LIMIT 1`, username, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return decodeJSONValue(raw), true, nil
}

// SetUserConfig 写入或更新 userconfig 中指定用户的配置值（原子 ON CONFLICT DO UPDATE，消除 PG17 并发 23505 报错）。
func (d *DB) SetUserConfig(ctx context.Context, username, key string, value any) error {
	enc, err := encodeJSONValue(value)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx,
		`INSERT INTO userconfig (username, key, value) VALUES (?, ?, ?) ON CONFLICT (username, key) DO UPDATE SET value = excluded.value`,
		username, key, enc,
	)
	return err
}

// AdvanceUserConfigInt64Counter 原子比较并单调推进 userconfig 中的整型计数器（仅当尚无记录或现存值严格小于 counter 时写入并返回 true）。
// 通过写事务（SQLite BEGIN IMMEDIATE / PostgreSQL 17 事务级 pg_advisory_xact_lock + FOR UPDATE）实现跨实例强一致 CAS，
// 且使用 Go 侧 JSON 解码兼容 SQLite TEXT 与存量 PostgreSQL JSON/TEXT 列类型差异。
func (d *DB) AdvanceUserConfigInt64Counter(ctx context.Context, username, key string, counter int64) (bool, error) {
	if d == nil || d.WritePool == nil {
		return false, errors.New("database write pool is nil")
	}
	if strings.TrimSpace(username) == "" || strings.TrimSpace(key) == "" {
		return false, errors.New("username and key must be non-empty")
	}
	rawTx, err := d.WritePool.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = rawTx.Rollback()
		}
	}()

	if d.Dialect == DialectPostgres {
		var ignored any
		if lerr := rawTx.QueryRowContext(ctx, d.Rebind(`SELECT pg_advisory_xact_lock(hashtext(?))`), "uconf:"+username+":"+key).Scan(&ignored); lerr != nil {
			return false, lerr
		}
	}

	selectSQL := `SELECT value FROM userconfig WHERE username = ? AND key = ? LIMIT 1`
	if d.Dialect == DialectPostgres {
		selectSQL += ` FOR UPDATE`
	}
	var raw sql.NullString
	qerr := rawTx.QueryRowContext(ctx, d.Rebind(selectSQL), username, key).Scan(&raw)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return false, qerr
	}
	if qerr == nil {
		if decoded := decodeJSONValue(raw); decoded != nil {
			if last, ok := parseConfigInt64(decoded); ok && last >= 0 && counter <= last {
				return false, nil
			}
		}
	}

	enc, merr := encodeJSONValue(counter)
	if merr != nil {
		return false, merr
	}
	const upsertSQL = `INSERT INTO userconfig (username, key, value) VALUES (?, ?, ?) ON CONFLICT (username, key) DO UPDATE SET value = excluded.value`
	res, uerr := rawTx.ExecContext(ctx, d.Rebind(upsertSQL), username, key, enc)
	if uerr != nil {
		return false, uerr
	}
	if affected, aerr := res.RowsAffected(); aerr == nil && affected == 0 {
		return false, nil
	}
	if cerr := rawTx.Commit(); cerr != nil {
		return false, cerr
	}
	committed = true
	return true, nil
}

// ==================== PassKey ====================

func scanPassKey(row interface{ Scan(...any) error }) (*PassKey, error) {
	var pk PassKey
	var ownerIdentity, name, aaguid, transports sql.NullString
	var createdAt, lastUsedAt sql.NullTime
	var isActive sql.NullBool
	err := row.Scan(
		&pk.ID, &pk.UserID, &ownerIdentity, &pk.CredentialID, &pk.PublicKey, &pk.SignCount,
		&name, &aaguid, &createdAt, &lastUsedAt, &isActive, &transports,
	)
	if err != nil {
		return nil, err
	}
	pk.OwnerIdentity = strings.TrimSpace(ownerIdentity.String)
	pk.Name = name.String
	pk.AAGUID = aaguid.String
	pk.Transports = transports.String
	pk.IsActive = !isActive.Valid || isActive.Bool
	if createdAt.Valid {
		t := createdAt.Time
		pk.CreatedAt = &t
	}
	if lastUsedAt.Valid {
		t := lastUsedAt.Time
		pk.LastUsedAt = &t
	}
	return &pk, nil
}

const passkeyCols = `id, user_id, COALESCE(owner_identity, ''), credential_id, public_key, sign_count, name, aaguid, created_at, last_used_at, is_active, transports`

// ListPassKeysByUserID 列出指定 user_id 已启用的全部 PassKey（底层查询，用于存储层审计与测试）。
func (d *DB) ListPassKeysByUserID(ctx context.Context, userID int64) ([]*PassKey, error) {
	rows, err := d.Query(ctx, `SELECT `+passkeyCols+` FROM passkey WHERE user_id = ? AND is_active = ? ORDER BY id ASC`, userID, true)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*PassKey
	for rows.Next() {
		pk, err := scanPassKey(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, pk)
	}
	return list, rows.Err()
}

// ListPassKeysByOwner 严格按 user_id 与非空 owner_identity 强绑定列出用户已启用的全部 PassKey。
func (d *DB) ListPassKeysByOwner(ctx context.Context, userID int64, ownerIdentity string) ([]*PassKey, error) {
	owner := strings.TrimSpace(ownerIdentity)
	if userID <= 0 || owner == "" {
		return nil, nil
	}
	rows, err := d.Query(ctx,
		`SELECT `+passkeyCols+` FROM passkey WHERE user_id = ? AND owner_identity = ? AND is_active = ? ORDER BY id ASC`,
		userID, owner, true,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*PassKey
	for rows.Next() {
		pk, err := scanPassKey(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, pk)
	}
	return list, rows.Err()
}

// GetPassKeyByCredentialID 按 credential_id 查询活跃 PassKey。
func (d *DB) GetPassKeyByCredentialID(ctx context.Context, credentialID string) (*PassKey, error) {
	pk, err := scanPassKey(d.QueryRow(ctx, `SELECT `+passkeyCols+` FROM passkey WHERE credential_id = ? AND is_active = ? LIMIT 1`, credentialID, true))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return pk, err
}

// CreatePassKey 保存新 PassKey 凭证；若未显式传入 OwnerIdentity 则自动按当前 user_id 绑定对应账号标识。
func (d *DB) CreatePassKey(ctx context.Context, pk *PassKey) (*PassKey, error) {
	now := time.Now().UTC()
	if pk.CreatedAt == nil {
		pk.CreatedAt = &now
	}
	if pk.Name == "" {
		pk.Name = "通行密钥"
	}
	pk.OwnerIdentity = strings.TrimSpace(pk.OwnerIdentity)
	if pk.OwnerIdentity == "" && pk.UserID > 0 {
		if u, uerr := d.GetUserByID(ctx, pk.UserID); uerr == nil && u != nil {
			pk.OwnerIdentity = UserOwnerIdentity(u)
		}
	}
	if d.Dialect == DialectPostgres {
		err := d.QueryRowWrite(ctx,
			`INSERT INTO passkey (user_id, owner_identity, credential_id, public_key, sign_count, name, aaguid, created_at, is_active, transports)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			pk.UserID, pk.OwnerIdentity, pk.CredentialID, pk.PublicKey, pk.SignCount, pk.Name, pk.AAGUID, pk.CreatedAt, true, pk.Transports,
		).Scan(&pk.ID)
		return pk, err
	}
	res, err := d.Exec(ctx,
		`INSERT INTO passkey (user_id, owner_identity, credential_id, public_key, sign_count, name, aaguid, created_at, is_active, transports)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pk.UserID, pk.OwnerIdentity, pk.CredentialID, pk.PublicKey, pk.SignCount, pk.Name, pk.AAGUID, pk.CreatedAt, true, pk.Transports,
	)
	if err != nil {
		return nil, err
	}
	pk.ID, _ = res.LastInsertId()
	return pk, nil
}

// UpdatePassKeyUsage 更新 PassKey 最后使用时间与签名计数器。
func (d *DB) UpdatePassKeyUsage(ctx context.Context, id int64, signCount int) error {
	_, err := d.Exec(ctx, `UPDATE passkey SET sign_count = ?, last_used_at = ? WHERE id = ?`, signCount, time.Now().UTC(), id)
	return err
}

// DeletePassKeyByID 删除指定用户的 PassKey。
func (d *DB) DeletePassKeyByID(ctx context.Context, passkeyID, userID int64) (bool, error) {
	res, err := d.Exec(ctx, `DELETE FROM passkey WHERE id = ? AND user_id = ?`, passkeyID, userID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ==================== PluginData ====================

// GetPluginData 读取指定插件命名空间下的键值。
func (d *DB) GetPluginData(ctx context.Context, pluginID, key string) (any, bool, error) {
	var raw sql.NullString
	err := d.QueryRow(ctx, `SELECT value FROM plugindata WHERE plugin_id = ? AND key = ? ORDER BY id DESC LIMIT 1`, pluginID, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return decodeJSONValue(raw), true, nil
}

// SetPluginData 写入指定插件命名空间下的键值（原子 ON CONFLICT DO UPDATE，兼容 SQLite 3.24+ 与 PostgreSQL 17）。
func (d *DB) SetPluginData(ctx context.Context, pluginID, key string, value any) error {
	enc, err := encodeJSONValue(value)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx,
		`INSERT INTO plugindata (plugin_id, key, value) VALUES (?, ?, ?) ON CONFLICT (plugin_id, key) DO UPDATE SET value = excluded.value`,
		pluginID, key, enc,
	)
	return err
}

// DeletePluginData 删除插件某键（key 为空时删除整个插件命名空间）。
func (d *DB) DeletePluginData(ctx context.Context, pluginID, key string) error {
	if key == "" {
		_, err := d.Exec(ctx, `DELETE FROM plugindata WHERE plugin_id = ?`, pluginID)
		return err
	}
	_, err := d.Exec(ctx, `DELETE FROM plugindata WHERE plugin_id = ? AND key = ?`, pluginID, key)
	return err
}

// ==================== SchedulerHistory & Dashboard Stats ====================

// SchedulerHistoryPruneError 表示调度历史记录 INSERT 已成功落盘，但后续裁剪旧记录失败。
// 调用方可通过 errors.As(err, &pruneErr) 识别写入已成功，避免重复插入并触发告警。
type SchedulerHistoryPruneError struct {
	JobID      string
	KeepPerJob int
	Err        error
}

func (e *SchedulerHistoryPruneError) Error() string {
	return fmt.Sprintf("调度历史写入成功但裁剪旧记录失败(job_id=%s, keep=%d): %v", e.JobID, e.KeepPerJob, e.Err)
}

func (e *SchedulerHistoryPruneError) Unwrap() error {
	return e.Err
}

// RecordSchedulerHistory 写入一条调度执行记录；保留 skipped 状态，采用单条 INSERT 并按批次裁剪旧记录。
// 若 INSERT 成功但裁剪失败，返回 *SchedulerHistoryPruneError 以保留可观测错误且明确区分写入已成功。
func (d *DB) RecordSchedulerHistory(ctx context.Context, rec SchedulerHistoryRecord, keepPerJob int) error {
	if keepPerJob <= 0 {
		keepPerJob = 20
	}
	status := strings.ToLower(strings.TrimSpace(rec.Status))
	successInt := 0
	if rec.Success {
		if status != "skipped" {
			status = "success"
		}
		successInt = 1
	} else if status == "" {
		status = "failed"
	}
	if rec.FinishedAt == "" {
		rec.FinishedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	if _, err := d.Exec(ctx,
		`INSERT INTO schedulerhistory (job_id, name, provider, status, success, started_at, finished_at, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.JobID, rec.Name, rec.Provider, status, successInt, rec.StartedAt, rec.FinishedAt, rec.Error,
	); err != nil {
		return err
	}
	// 仅在每第 10 次写入或 keepPerJob 极小时执行单条 SQL 批量裁剪，避免每次 INSERT 都开事务逐行 DELETE 制造 99.5% 死元组
	if n := d.schedWrites.Add(1); keepPerJob <= 5 || n%10 == 0 {
		if perr := d.PruneSchedulerHistoryByJob(ctx, rec.JobID, keepPerJob); perr != nil {
			return &SchedulerHistoryPruneError{
				JobID:      rec.JobID,
				KeepPerJob: keepPerJob,
				Err:        perr,
			}
		}
	}
	return nil
}

// PruneSchedulerHistoryByJob 单条 SQL 批量裁剪单个 job_id 超出 keepPerJob 的旧历史记录。
func (d *DB) PruneSchedulerHistoryByJob(ctx context.Context, jobID string, keepPerJob int) error {
	if keepPerJob <= 0 {
		keepPerJob = 20
	}
	_, err := d.Exec(ctx,
		`DELETE FROM schedulerhistory WHERE job_id = ? AND id NOT IN (
			SELECT id FROM schedulerhistory WHERE job_id = ? ORDER BY finished_at DESC, id DESC LIMIT ?
		)`,
		jobID, jobID, keepPerJob,
	)
	return err
}

// ListSchedulerHistory 返回最近的后台任务执行历史。
func (d *DB) ListSchedulerHistory(ctx context.Context, limit int, failedOnly bool) ([]SchedulerHistoryRecord, error) {
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	q := `SELECT id, job_id, name, provider, status, success, started_at, finished_at, error FROM schedulerhistory`
	args := []any{}
	if failedOnly {
		q += ` WHERE success = 0`
	}
	q += ` ORDER BY finished_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SchedulerHistoryRecord, 0)
	for rows.Next() {
		var r SchedulerHistoryRecord
		var name, provider, startedAt, errMsg sql.NullString
		var successInt int
		if err := rows.Scan(&r.ID, &r.JobID, &name, &provider, &r.Status, &successInt, &startedAt, &r.FinishedAt, &errMsg); err != nil {
			return nil, err
		}
		r.Name = name.String
		r.Provider = provider.String
		r.StartedAt = startedAt.String
		r.Error = errMsg.String
		r.Success = successInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetTransferDailyCounts 查询近 days 天每日成功整理件数（供 /api/v1/dashboard/transfer 使用）。
func (d *DB) GetTransferDailyCounts(ctx context.Context, days int) ([]int, error) {
	if days < 1 {
		days = 7
	}
	if days > 365 {
		days = 365
	}
	now := time.Now()
	startDay := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	rows, err := d.Query(ctx,
		`SELECT SUBSTR(date, 1, 10) AS day, COUNT(*) FROM transferhistory
		 WHERE status = ? AND date >= ? GROUP BY SUBSTR(date, 1, 10)`,
		true, startDay,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDay := make(map[string]int, days)
	for rows.Next() {
		var day sql.NullString
		var cnt int
		if err := rows.Scan(&day, &cnt); err != nil {
			return nil, err
		}
		if day.Valid {
			byDay[day.String] = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	counts := make([]int, days)
	for i := 0; i < days; i++ {
		dayKey := now.AddDate(0, 0, -(days-1)+i).Format("2006-01-02")
		counts[i] = byDay[dayKey]
	}
	return counts, nil
}

// normalizeTransferMediaType 将数据库存量 transferhistory.type（中英文/大小写/空白）归一化为标准 MediaType。
func normalizeTransferMediaType(raw string) domain.MediaType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "电影", "movie", "films", "film":
		return domain.MediaTypeMovie
	case "电视剧", "tv", "series", "show", "anime", "动漫":
		return domain.MediaTypeTV
	case "系列", "合集", "collection":
		return domain.MediaTypeCollection
	default:
		return domain.NormalizeMediaType(strings.TrimSpace(raw))
	}
}

// mediaTypeSQLCondition 返回兼容存量中英文/大小写别名的媒体类型 SQL 条件与绑定参数（PG17 + SQLite 双兼容）。
func mediaTypeSQLCondition(col string, mtype domain.MediaType) (string, []any) {
	switch normalizeTransferMediaType(string(mtype)) {
	case domain.MediaTypeMovie:
		return `LOWER(TRIM(COALESCE(` + col + `, ''))) IN (?, ?, ?, ?)`, []any{"电影", "movie", "films", "film"}
	case domain.MediaTypeTV:
		return `LOWER(TRIM(COALESCE(` + col + `, ''))) IN (?, ?, ?, ?, ?, ?)`, []any{"电视剧", "tv", "series", "show", "anime", "动漫"}
	case domain.MediaTypeCollection:
		return `LOWER(TRIM(COALESCE(` + col + `, ''))) IN (?, ?, ?)`, []any{"系列", "合集", "collection"}
	default:
		return `LOWER(TRIM(COALESCE(` + col + `, ''))) = ?`, []any{strings.ToLower(strings.TrimSpace(string(mtype)))}
	}
}

// parseTransferSeasonAndEpisodes 解析 transferhistory.seasons / episodes（支持 S01 / E05 / E01-E02 / E00-E02），返回季号与展开的正集号列表。
func parseTransferSeasonAndEpisodes(seasonsRaw, episodesRaw string) (int, []int) {
	season := 1
	if sm := reTransferSeasonNum.FindStringSubmatch(seasonsRaw); len(sm) >= 2 {
		if v, err := strconv.Atoi(sm[1]); err == nil && v >= 0 {
			season = v
		}
	}
	matches := reTransferEpisodeNum.FindAllStringSubmatch(episodesRaw, -1)
	var eps []int
	for _, em := range matches {
		startEp, err1 := strconv.Atoi(em[1])
		if err1 != nil || startEp < 0 {
			continue
		}
		endEp := startEp
		if len(em) >= 3 && em[2] != "" {
			if v2, err2 := strconv.Atoi(em[2]); err2 == nil && v2 >= startEp && v2-startEp <= 500 {
				endEp = v2
			}
		}
		for ep := startEp; ep <= endEp; ep++ {
			if ep > 0 {
				eps = append(eps, ep)
			}
		}
	}
	return season, eps
}

func first4YearRunes(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	r := []rune(trimmed)
	if len(r) > 4 {
		return string(r[:4])
	}
	return trimmed
}

// GetMonthlyTransferStats 统计本月去重后的电影部数、更新/入库剧集部数与唯一剧集集数（统一归一化中英文 type，避免洗版重整重复叠加）。
func (d *DB) GetMonthlyTransferStats(ctx context.Context) (MonthlyTransferStats, error) {
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Format("2006-01-02")
	nextMonthStart := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location()).Format("2006-01-02")
	var stats MonthlyTransferStats
	rows, err := d.Query(ctx, `
		SELECT
			COALESCE(type, ''),
			COALESCE(title, ''),
			COALESCE(year, ''),
			COALESCE(CAST(tmdbid AS TEXT), ''),
			COALESCE(seasons, ''),
			COALESCE(episodes, ''),
			COALESCE(dest, ''),
			id
		FROM transferhistory
		WHERE status = ? AND date >= ? AND date < ?
	`, true, monthStart, nextMonthStart)
	if err != nil {
		return stats, err
	}
	defer rows.Close()

	movieSeen := make(map[string]struct{})
	tvSeen := make(map[string]struct{})
	epSeen := make(map[string]struct{})

	for rows.Next() {
		var (
			rawType, title, year, tmdbRaw, seasons, episodes, dest string
			id                                                     int64
		)
		if err := rows.Scan(&rawType, &title, &year, &tmdbRaw, &seasons, &episodes, &dest, &id); err != nil {
			return stats, err
		}
		mtype := normalizeTransferMediaType(rawType)
		if mtype != domain.MediaTypeMovie && mtype != domain.MediaTypeTV {
			continue
		}
		tmdbID, _ := strconv.Atoi(strings.TrimSpace(tmdbRaw))
		yr := first4YearRunes(year)
		var mediaKey string
		switch {
		case tmdbID > 0:
			mediaKey = "tmdb:" + strconv.Itoa(tmdbID)
		case strings.TrimSpace(title) != "":
			mediaKey = "title:" + strings.ToLower(strings.TrimSpace(title)) + ":" + yr
		case strings.TrimSpace(dest) != "":
			mediaKey = "dest:" + strings.ToLower(strings.TrimSpace(dest))
		default:
			mediaKey = "row:" + strconv.FormatInt(id, 10)
		}

		if mtype == domain.MediaTypeMovie {
			movieSeen[mediaKey] = struct{}{}
			continue
		}

		tvSeen[mediaKey] = struct{}{}
		season, eps := parseTransferSeasonAndEpisodes(seasons, episodes)
		if len(eps) > 0 {
			for _, ep := range eps {
				epSeen[fmt.Sprintf("%s#s%d#e%d", mediaKey, season, ep)] = struct{}{}
			}
		} else if cleanDest := strings.ToLower(strings.TrimSpace(dest)); cleanDest != "" {
			epSeen["dest:"+cleanDest] = struct{}{}
		} else {
			epSeen["row:"+strconv.FormatInt(id, 10)] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	stats.MovieCount = len(movieSeen)
	stats.TVCount = len(tvSeen)
	stats.EpisodeCount = len(epSeen)
	return stats, nil
}

// MediaServerItemStats 汇总 mediaserveritem 去重后的电影数、剧集部数与唯一剧集总集数。
type MediaServerItemStats struct {
	MovieCount        int
	TVCount           int
	EpisodeCount      int
	TVWithSeasonCount int
	HasSeasonStats    bool
}

// CountMediaServerItemStats 单次扫描汇总 mediaserveritem 去重后的唯一电影、剧集与总集数（PG17 + SQLite 双兼容）。
// 多台媒体服务器（如 Emby + Plex）同步相同剧集时，按唯一 media_key 合并其 seasoninfo 季集集合（(season<<32)|ep 打包为 uint64 去重），
// 跳过无用排序与多层嵌套 map，显著降低大库下的内存分配与 GC 压力。
func (d *DB) CountMediaServerItemStats(ctx context.Context) (MediaServerItemStats, error) {
	var stats MediaServerItemStats
	if d == nil {
		return stats, nil
	}
	rows, err := d.Query(ctx, `
		SELECT
			id,
			COALESCE(item_type, ''),
			COALESCE(CAST(tmdbid AS TEXT), ''),
			COALESCE(title, ''),
			COALESCE(year, ''),
			CASE
				WHEN LOWER(TRIM(COALESCE(item_type, ''))) IN ('电视剧', 'tv', 'series', 'show', 'anime', '动漫')
					THEN COALESCE(CAST(seasoninfo AS TEXT), '')
				ELSE ''
			END AS season_raw
		FROM mediaserveritem
		WHERE LOWER(TRIM(COALESCE(item_type, ''))) IN ('电影', 'movie', 'films', 'film', '电视剧', 'tv', 'series', 'show', 'anime', '动漫')
	`)
	if err != nil {
		return stats, err
	}
	defer rows.Close()

	movieSeen := make(map[string]struct{})
	tvSeen := make(map[string]struct{})
	tvEpSets := make(map[string]map[uint64]struct{})
	rawSeasonMap := make(map[string][]int, 8)

	for rows.Next() {
		var (
			id                                        int64
			itemType, tmdbRaw, title, year, seasonRaw string
		)
		if err := rows.Scan(&id, &itemType, &tmdbRaw, &title, &year, &seasonRaw); err != nil {
			return stats, err
		}
		mtype := normalizeTransferMediaType(itemType)
		if mtype != domain.MediaTypeMovie && mtype != domain.MediaTypeTV {
			continue
		}
		tmdbID, _ := strconv.Atoi(strings.TrimSpace(tmdbRaw))
		var mediaKey string
		switch {
		case tmdbID > 0:
			mediaKey = "tmdb:" + strconv.Itoa(tmdbID)
		case strings.TrimSpace(title) != "":
			mediaKey = "title:" + strings.ToLower(strings.TrimSpace(title)) + ":" + first4YearRunes(year)
		default:
			mediaKey = "row:" + strconv.FormatInt(id, 10)
		}
		if mtype == domain.MediaTypeMovie {
			movieSeen[mediaKey] = struct{}{}
			continue
		}
		tvSeen[mediaKey] = struct{}{}

		trimmed := strings.TrimSpace(seasonRaw)
		if trimmed == "" || trimmed == "{}" || trimmed == "null" {
			continue
		}
		clear(rawSeasonMap)
		if err := json.Unmarshal([]byte(trimmed), &rawSeasonMap); err != nil || len(rawSeasonMap) == 0 {
			continue
		}

		var totalHint int
		for _, eps := range rawSeasonMap {
			totalHint += len(eps)
		}
		if totalHint == 0 {
			continue
		}

		epSet := tvEpSets[mediaKey]
		for k, eps := range rawSeasonMap {
			if len(eps) == 0 {
				continue
			}
			s, perr := strconv.Atoi(strings.TrimSpace(k))
			if perr != nil || s < 0 {
				continue
			}
			seasonPrefix := uint64(s) << 32
			for _, ep := range eps {
				if ep <= 0 {
					continue
				}
				if epSet == nil {
					epSet = make(map[uint64]struct{}, totalHint)
					tvEpSets[mediaKey] = epSet
				}
				epSet[seasonPrefix|uint64(uint32(ep))] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}

	stats.MovieCount = len(movieSeen)
	stats.TVCount = len(tvSeen)
	stats.TVWithSeasonCount = len(tvEpSets)
	stats.HasSeasonStats = stats.TVWithSeasonCount > 0
	for _, epSet := range tvEpSets {
		stats.EpisodeCount += len(epSet)
	}
	return stats, nil
}

// CountMediaServerItems 按媒体类型汇总 mediaserveritem 去重后的唯一媒体条目数（PG17 + SQLite 双兼容）。
// 当多台媒体服务器（如 Emby + Plex）同步相同影片时，按规范化类型与唯一媒体标识（优先 tmdbid，其次 type+title+year）去重计数，避免翻倍与跨年份同名误合并。
func (d *DB) CountMediaServerItems(ctx context.Context) (movies, tvs int, err error) {
	rows, err := d.Query(ctx, `
		SELECT norm_type, COUNT(DISTINCT media_key)
		FROM (
			SELECT
				CASE
					WHEN LOWER(TRIM(COALESCE(item_type, ''))) IN ('电影', 'movie', 'films', 'film') THEN 'movie'
					WHEN LOWER(TRIM(COALESCE(item_type, ''))) IN ('电视剧', 'tv', 'series', 'show', 'anime', '动漫') THEN 'tv'
					ELSE ''
				END AS norm_type,
				CASE
					WHEN COALESCE(CAST(tmdbid AS INTEGER), 0) > 0 THEN 'tmdb:' || CAST(CAST(tmdbid AS INTEGER) AS TEXT)
					WHEN TRIM(COALESCE(title, '')) <> '' THEN 'title:' ||
						CASE
							WHEN LOWER(TRIM(COALESCE(item_type, ''))) IN ('电影', 'movie', 'films', 'film') THEN 'movie'
							WHEN LOWER(TRIM(COALESCE(item_type, ''))) IN ('电视剧', 'tv', 'series', 'show', 'anime', '动漫') THEN 'tv'
							ELSE LOWER(TRIM(COALESCE(item_type, '')))
						END || '|' || LOWER(TRIM(title)) || '|' || COALESCE(TRIM(year), '')
					ELSE 'row:' || CAST(id AS TEXT)
				END AS media_key
			FROM mediaserveritem
		) sub
		WHERE norm_type <> ''
		GROUP BY norm_type
	`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var normType string
		var cnt int
		if err := rows.Scan(&normType, &cnt); err != nil {
			return 0, 0, err
		}
		switch normType {
		case "movie":
			movies += cnt
		case "tv":
			tvs += cnt
		}
	}
	return movies, tvs, rows.Err()
}

// ==================== TransferSafetyChecker (供 SeedCleaner 已上云安全锁单次 SQL 校验) ====================

type safeStrmLink struct {
	CloudPath string
	StrmPath  string
}

func safetyPathKeys(raw string, maxStrip int) []string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "/")
	segs := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		segs = append(segs, strings.ToLower(p))
	}
	if len(segs) < 2 {
		return nil
	}
	minKeep := 3
	if len(segs) < minKeep {
		minKeep = len(segs)
	}
	out := make([]string, 0, maxStrip+1)
	for strip := 0; strip <= maxStrip; strip++ {
		if len(segs)-strip < minKeep {
			break
		}
		out = append(out, strings.Join(segs[strip:], "/"))
	}
	return out
}

// ListSafeTransferredItems 联合 transferhistory 与 strm_record 返回已整理记录及精确已上云标志。
// 架构铁律：绝不修改 transferhistory 原有列；未上 115（dest_storage != 'u115' 且未在 strm_record 中实证 cloud_uploaded=true）严禁视为已上云安全。
// 同时兼容 Muvyo 迁移/老版 Python 整理记录（transferhistory.dest_storage='local' 且 strm_record.transfer_id 为空），
// 仅当 strm_record 中存在 cloud_uploaded=true 且规范相对路径精确一致的记录时才认定已上云。
func (d *DB) ListSafeTransferredItems(ctx context.Context) ([]domain.TransferSafetyItem, error) {
	// 1. 先轻量加载已实证上云的 strm_record 索引（按 transfer_id 保留全部候选防串号覆盖，并建相对路径后缀精确索引）
	byTransferID := make(map[int64][]*domain.StrmRecord)
	byRelPath := make(map[string]safeStrmLink)

	const strmQ = `
		SELECT
			id,
			transfer_id,
			COALESCE(storage_slug, ''),
			COALESCE(remote_file_id, ''),
			COALESCE(cloud_path, ''),
			COALESCE(media_rel_path, ''),
			COALESCE(strm_path, '')
		FROM strm_record
		WHERE cloud_uploaded = ?
		ORDER BY id DESC
	`
	if sRows, sErr := d.Query(ctx, strmQ, true); sErr == nil {
		for sRows.Next() {
			var recID int64
			var tid sql.NullInt64
			var storageSlug, remoteFileID, cloudPath, mediaRelPath, strmPath string
			if scanErr := sRows.Scan(&recID, &tid, &storageSlug, &remoteFileID, &cloudPath, &mediaRelPath, &strmPath); scanErr != nil {
				_ = sRows.Close()
				return nil, fmt.Errorf("扫描已上云 STRM 安全索引失败: %w", scanErr)
			}
			link := safeStrmLink{CloudPath: cloudPath, StrmPath: strmPath}
			if tid.Valid && tid.Int64 > 0 {
				v := tid.Int64
				byTransferID[v] = append(byTransferID[v], &domain.StrmRecord{
					ID:            recID,
					TransferID:    &v,
					StorageSlug:   storageSlug,
					RemoteFileID:  remoteFileID,
					CloudPath:     cloudPath,
					MediaRelPath:  mediaRelPath,
					StrmPath:      strmPath,
					CloudUploaded: true,
				})
			}
			for _, k := range safetyPathKeys(cloudPath, 2) {
				if _, exists := byRelPath[k]; !exists {
					byRelPath[k] = link
				}
			}
			for _, k := range safetyPathKeys(mediaRelPath, 1) {
				if _, exists := byRelPath[k]; !exists {
					byRelPath[k] = link
				}
			}
		}
		if err := sRows.Err(); err != nil {
			_ = sRows.Close()
			return nil, err
		}
		_ = sRows.Close()
	}

	// 2. 加载全部成功整理历史并结合已上云索引做路径一致性校验后判定安全状态
	const q = `
		SELECT
			t.id,
			COALESCE(LOWER(t.download_hash), ''),
			COALESCE(t.src, ''),
			COALESCE(t.dest, ''),
			COALESCE(t.dest_storage, ''),
			t.dest_fileitem,
			t.status
		FROM transferhistory t
		WHERE t.status = ?
	`
	rows, err := d.Query(ctx, q, true)
	if err != nil {
		return nil, fmt.Errorf("查询保种安全锁索引失败: %w", err)
	}
	defer rows.Close()

	items := make([]domain.TransferSafetyItem, 0)
	for rows.Next() {
		var item domain.TransferSafetyItem
		var destItemRaw sql.NullString
		var statusBool sql.NullBool
		if err := rows.Scan(
			&item.TransferID,
			&item.DownloadHash,
			&item.SrcPath,
			&item.DestPath,
			&item.DestStorage,
			&destItemRaw,
			&statusBool,
		); err != nil {
			return nil, err
		}
		item.Status = statusBool.Valid && statusBool.Bool
		var matchedByTID *domain.StrmRecord
		if cands := byTransferID[item.TransferID]; len(cands) > 0 {
			matchedByTID = PickBestTransferHistoryStrm(TransferHistoryStrmKey{
				ID:           item.TransferID,
				Status:       item.Status,
				Dest:         item.DestPath,
				DestStorage:  item.DestStorage,
				DestFileItem: destItemRaw.String,
				Src:          item.SrcPath,
			}, cands)
		}
		if matchedByTID != nil {
			item.CloudUploaded = true
			item.CloudPath = matchedByTID.CloudPath
			item.StrmPath = matchedByTID.StrmPath
		} else if ds := normalizeStorageSlug(item.DestStorage); ds == "u115" || ds == "u139" || ds == "guangya" || ds == "gdrive" {
			item.CloudUploaded = true
		} else if len(byRelPath) > 0 && strings.TrimSpace(item.DestPath) != "" {
			for _, k := range safetyPathKeys(item.DestPath, 3) {
				if link, ok := byRelPath[k]; ok {
					item.CloudUploaded = true
					item.CloudPath = link.CloudPath
					item.StrmPath = link.StrmPath
					break
				}
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

var _ domain.TransferSafetyChecker = (*DB)(nil)
