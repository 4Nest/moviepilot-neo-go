package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const (
	// Cloud115PendingResumesConfigKey 早期版本停机快照使用的 systemconfig 键（启动自动无损迁移至独立表并清理）。
	Cloud115PendingResumesConfigKey = "Cloud115PendingResumes"
	// Cloud115UploadHashCacheConfigKey 历史哈希缓存 systemconfig 键（启动自动迁移至独立表并清理）。
	Cloud115UploadHashCacheConfigKey = "Cloud115UploadHashCache"

	uploadCacheGroupResume     = "resume"
	uploadCacheGroupHash       = "hash"
	uploadCacheHashIndexKey    = "hash_index_v1"
	uploadCacheEnvelopeVersion = 1
	uploadCachePersistTimeout  = 5 * time.Second
)

type uploadCacheMemItem struct {
	data      []byte
	expiresAt time.Time
}

type legacyUploadCacheEntry struct {
	Payload   string `json:"payload"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

type legacyUploadCacheEnvelope struct {
	Version int                               `json:"version"`
	Entries map[string]legacyUploadCacheEntry `json:"entries"`
}

// DBUploadCacheStore 为 115 上传提供「内存热读 + 独立表 cloud115_upload_cache 单键原子 Write-Through 持久化」实现：
//   - Get 与 AsBucket().StatsFn 纯内存只读，零 DB I/O；
//   - Set/Delete 仅更新单行（~300B），不触碰 systemconfig 全表快照缓存、无整包写放大；
//   - 过期时间戳采用毫秒精度（UnixMilli），兼容亚秒 TTL；
//   - 启动自动从独立表恢复未过期断点与 7 天 SHA1 缓存，并通过 GetConfigRaw 无损迁移早期 systemconfig 旧键（保留 64 位 MtimeNS 精度）；
//   - 支持失败键 dirty 重试与停机 Close(ctx) 关闭围栏，避免停机收尾阶段与 DB 关闭竞态。
type DBUploadCacheStore struct {
	db     *db.DB
	logger *slog.Logger

	mu        sync.RWMutex
	entries   map[string]uploadCacheMemItem
	dirtyKeys map[string]struct{}
	closed    bool

	writeMu sync.Mutex // 串行化单键 DB 写入与 Sync/Close，保证同一键最终态不乱序覆盖

	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64
}

var _ cloud115.UploadCacheStore = (*DBUploadCacheStore)(nil)

// NewDBUploadCacheStore 创建并从 cloud115_upload_cache 表恢复未过期的 115 上传哈希缓存与分片续传断点。
func NewDBUploadCacheStore(ctx context.Context, database *db.DB, logger *slog.Logger) *DBUploadCacheStore {
	s := &DBUploadCacheStore{
		db:        database,
		logger:    logger,
		entries:   make(map[string]uploadCacheMemItem),
		dirtyKeys: make(map[string]struct{}),
	}
	if database != nil {
		s.loadFromDB(ctx)
	}
	return s
}

func uploadCacheGroupForKey(key string) string {
	if strings.HasPrefix(key, "resume_") {
		return uploadCacheGroupResume
	}
	return uploadCacheGroupHash
}

func isResumeUploadKey(key string) bool {
	return strings.HasPrefix(key, "resume_")
}

func toExpiresAtMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	ms := t.UnixMilli()
	if ms <= 0 {
		return 1
	}
	return ms
}

func (s *DBUploadCacheStore) loadFromDB(ctx context.Context) {
	if s == nil || s.db == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	loadCtx, cancel := context.WithTimeout(ctx, uploadCachePersistTimeout)
	defer cancel()

	now := time.Now()
	nowMS := now.UnixMilli()

	// 1. 先清理独立表中已过期条目，再全量载入有效条目
	if purged, err := s.db.PurgeExpiredCloud115UploadCache(loadCtx, nowMS); err == nil && purged > 0 {
		s.evictions.Add(purged)
	}
	if rows, err := s.db.ListCloud115UploadCache(loadCtx); err != nil {
		if s.logger != nil {
			s.logger.WarnContext(loadCtx, "读取 cloud115_upload_cache 表失败", "error", err.Error())
		}
	} else {
		s.mu.Lock()
		for _, r := range rows {
			if strings.TrimSpace(r.Key) == "" || r.Payload == "" {
				continue
			}
			var exp time.Time
			if r.ExpiresAtMS > 0 {
				exp = time.UnixMilli(r.ExpiresAtMS)
				if now.After(exp) {
					s.evictions.Add(1)
					continue
				}
			}
			s.entries[r.Key] = uploadCacheMemItem{
				data:      []byte(r.Payload),
				expiresAt: exp,
			}
		}
		s.mu.Unlock()
	}

	// 2. 无损迁移早期停机写入 systemconfig 的历史键（通过 GetConfigRaw 绕过 float64，完整保留 64 位 MtimeNS/Ino/Dev）
	s.migrateLegacySystemConfigKey(loadCtx, Cloud115PendingResumesConfigKey, true, now)
	s.migrateLegacySystemConfigKey(loadCtx, Cloud115UploadHashCacheConfigKey, false, now)
}

func (s *DBUploadCacheStore) migrateLegacySystemConfigKey(ctx context.Context, configKey string, resumeGroup bool, now time.Time) {
	raw, ok, err := s.db.GetConfigRaw(ctx, configKey)
	if err != nil {
		if s.logger != nil {
			s.logger.WarnContext(ctx, "读取历史 115 上传缓存配置键失败", "key", configKey, "error", err.Error())
		}
		return
	}
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		_ = s.db.DeleteConfig(ctx, configKey)
		return
	}

	migrated := make([]db.Cloud115UploadCacheRow, 0)

	// 格式 A：带版本号的信封格式
	var env legacyUploadCacheEnvelope
	if json.Unmarshal([]byte(trimmed), &env) == nil && env.Version == uploadCacheEnvelopeVersion && env.Entries != nil {
		for k, ent := range env.Entries {
			if strings.TrimSpace(k) == "" || ent.Payload == "" || isResumeUploadKey(k) != resumeGroup {
				continue
			}
			var exp time.Time
			if ent.ExpiresAt > 0 {
				exp = time.Unix(ent.ExpiresAt, 0)
				if now.After(exp) {
					s.evictions.Add(1)
					continue
				}
			}
			migrated = append(migrated, db.Cloud115UploadCacheRow{
				Key:         k,
				GroupName:   uploadCacheGroupForKey(k),
				Payload:     ent.Payload,
				ExpiresAtMS: toExpiresAtMS(exp),
			})
		}
	} else if resumeGroup {
		// 格式 B：早期停机快照写入的裸 map[string]cloud115.ResumeState（直接从原始 JSON 解码，无 float64 精度损失）
		var legacy map[string]cloud115.ResumeState
		if json.Unmarshal([]byte(trimmed), &legacy) == nil && len(legacy) > 0 {
			for k, st := range legacy {
				if !isResumeUploadKey(k) || st.UploadID == "" || st.PickCode == "" {
					continue
				}
				var exp time.Time
				if st.UpdatedAt > 0 {
					exp = time.Unix(st.UpdatedAt, 0).Add(cloud115.DefaultUploadCacheTTL)
				} else {
					exp = now.Add(cloud115.DefaultUploadCacheTTL)
				}
				if now.After(exp) {
					s.evictions.Add(1)
					continue
				}
				payload, merr := json.Marshal(st)
				if merr != nil {
					continue
				}
				migrated = append(migrated, db.Cloud115UploadCacheRow{
					Key:         k,
					GroupName:   uploadCacheGroupResume,
					Payload:     string(payload),
					ExpiresAtMS: toExpiresAtMS(exp),
				})
			}
		}
	}

	allPersisted := true
	for _, row := range migrated {
		s.mu.Lock()
		_, alreadyLoaded := s.entries[row.Key]
		if !alreadyLoaded {
			var exp time.Time
			if row.ExpiresAtMS > 0 {
				exp = time.UnixMilli(row.ExpiresAtMS)
			}
			s.entries[row.Key] = uploadCacheMemItem{
				data:      []byte(row.Payload),
				expiresAt: exp,
			}
		}
		s.mu.Unlock()

		if !alreadyLoaded {
			if uerr := s.db.UpsertCloud115UploadCache(ctx, row); uerr != nil {
				allPersisted = false
				s.markDirty(row.Key)
				if s.logger != nil {
					s.logger.WarnContext(ctx, "迁移历史 115 上传缓存条目写入独立表失败", "key", row.Key, "error", uerr.Error())
				}
			}
		}
	}

	// 仅在全部有效条目成功迁入独立表后才清理旧 systemconfig 键，杜绝迁移半途丢失
	if allPersisted {
		_ = s.db.DeleteConfig(ctx, configKey)
	}
}

func (s *DBUploadCacheStore) markDirty(key string) {
	s.mu.Lock()
	if s.dirtyKeys == nil {
		s.dirtyKeys = make(map[string]struct{})
	}
	s.dirtyKeys[key] = struct{}{}
	s.mu.Unlock()
}

// persistKey 将单个 key 的当前最新内存态原子同步到 cloud115_upload_cache 表。
func (s *DBUploadCacheStore) persistKey(ctx context.Context, key string) error {
	if s == nil || s.db == nil || key == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil
	}
	item, exists := s.entries[key]
	var dataCopy []byte
	if exists {
		dataCopy = append([]byte(nil), item.data...)
	}
	exp := item.expiresAt
	s.mu.RUnlock()

	now := time.Now()
	expired := exists && !exp.IsZero() && now.After(exp)
	if expired {
		s.mu.Lock()
		if cur, ok := s.entries[key]; ok && !cur.expiresAt.IsZero() && now.After(cur.expiresAt) {
			delete(s.entries, key)
			s.evictions.Add(1)
		}
		s.mu.Unlock()
		exists = false
	}

	writeCtx, cancel := context.WithTimeout(ctx, uploadCachePersistTimeout)
	defer cancel()

	var err error
	if !exists {
		err = s.db.DeleteCloud115UploadCache(writeCtx, key)
	} else {
		err = s.db.UpsertCloud115UploadCache(writeCtx, db.Cloud115UploadCacheRow{
			Key:         key,
			GroupName:   uploadCacheGroupForKey(key),
			Payload:     string(dataCopy),
			ExpiresAtMS: toExpiresAtMS(exp),
		})
	}
	if err != nil {
		s.markDirty(key)
		if s.logger != nil {
			s.logger.WarnContext(writeCtx, "持久化 115 上传缓存条目失败", "key", key, "error", err.Error())
		}
		return err
	}

	s.mu.Lock()
	delete(s.dirtyKeys, key)
	s.mu.Unlock()
	return nil
}

// Get 纯内存读取未过期缓存项（零 DB I/O；惰性过期仅清理内存并标记 dirty 留待 CleanUp/Sync 异步落库）。
func (s *DBUploadCacheStore) Get(key string) ([]byte, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.mu.RLock()
	item, ok := s.entries[key]
	s.mu.RUnlock()
	if !ok {
		s.misses.Add(1)
		return nil, false
	}
	now := time.Now()
	if !item.expiresAt.IsZero() && now.After(item.expiresAt) {
		s.mu.Lock()
		if cur, exists := s.entries[key]; exists && !cur.expiresAt.IsZero() && now.After(cur.expiresAt) {
			delete(s.entries, key)
			s.dirtyKeys[key] = struct{}{}
			s.evictions.Add(1)
		}
		s.mu.Unlock()
		s.misses.Add(1)
		return nil, false
	}
	cp := make([]byte, len(item.data))
	copy(cp, item.data)
	s.hits.Add(1)
	return cp, true
}

// Set 更新内存并单行 Write-Through 落入 cloud115_upload_cache 表。
func (s *DBUploadCacheStore) Set(key string, val []byte, ttl time.Duration) error {
	if s == nil || key == "" {
		return nil
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	s.mu.Lock()
	s.entries[key] = uploadCacheMemItem{data: cp, expiresAt: exp}
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	return s.persistKey(context.Background(), key)
}

// Delete 删除指定键并同步从 cloud115_upload_cache 表删除（即使内存已不存在但存在未刷新的 dirty 标记也确保落库）。
func (s *DBUploadCacheStore) Delete(key string) error {
	if s == nil || key == "" {
		return nil
	}
	s.mu.Lock()
	_, existed := s.entries[key]
	_, wasDirty := s.dirtyKeys[key]
	delete(s.entries, key)
	closed := s.closed
	s.mu.Unlock()
	if closed || (!existed && !wasDirty) {
		return nil
	}
	return s.persistKey(context.Background(), key)
}

// SnapshotKeys 导出所有匹配前缀且未过期的键值对副本。
func (s *DBUploadCacheStore) SnapshotKeys(prefix string) map[string][]byte {
	if s == nil {
		return map[string][]byte{}
	}
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]byte)
	for k, v := range s.entries {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
			continue
		}
		cp := make([]byte, len(v.data))
		copy(cp, v.data)
		out[k] = cp
	}
	return out
}

func (s *DBUploadCacheStore) flushDirtyAndPurge(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	dirty := make([]string, 0, len(s.dirtyKeys))
	for k := range s.dirtyKeys {
		dirty = append(dirty, k)
	}
	s.mu.Unlock()

	var firstErr error
	for _, k := range dirty {
		if err := s.persistKey(ctx, k); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return firstErr
	}

	writeCtx, cancel := context.WithTimeout(ctx, uploadCachePersistTimeout)
	defer cancel()
	if _, err := s.db.PurgeExpiredCloud115UploadCache(writeCtx, time.Now().UnixMilli()); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Sync 立即刷新所有脏键并清理独立表中的过期记录。
func (s *DBUploadCacheStore) Sync(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	s.sweepExpiredMemory()
	return s.flushDirtyAndPurge(ctx)
}

// Close 在优雅停机阶段完成最终脏键刷新与过期清理，随后立起关闭围栏拦截停机后孤儿 DB 写入。
func (s *DBUploadCacheStore) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	err := s.Sync(ctx)
	s.writeMu.Lock()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.writeMu.Unlock()
	return err
}

func (s *DBUploadCacheStore) sweepExpiredMemory() int {
	now := time.Now()
	removed := 0
	s.mu.Lock()
	for k, v := range s.entries {
		if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
			delete(s.entries, k)
			s.dirtyKeys[k] = struct{}{}
			s.evictions.Add(1)
			removed++
		}
	}
	s.mu.Unlock()
	return removed
}

// CleanUp 主动清扫内存中已过期的条目并刷新脏键与 DB 过期记录。
func (s *DBUploadCacheStore) CleanUp() {
	if s == nil {
		return
	}
	s.sweepExpiredMemory()
	_ = s.flushDirtyAndPurge(context.Background())
}

// ClearHashCache 仅清理可重建的本地文件 SHA1 哈希缓存（含 hash_index_v1），保护正在进行中的 resume_* 分片续传断点不被误清。
func (s *DBUploadCacheStore) ClearHashCache() int {
	if s == nil {
		return 0
	}
	removed := 0
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	for k := range s.entries {
		if isResumeUploadKey(k) {
			continue
		}
		delete(s.entries, k)
		delete(s.dirtyKeys, k)
		if k != uploadCacheHashIndexKey {
			removed++
		}
	}
	for k := range s.dirtyKeys {
		if !isResumeUploadKey(k) {
			delete(s.dirtyKeys, k)
		}
	}
	closed := s.closed
	s.mu.Unlock()

	if !closed && s.db != nil {
		writeCtx, cancel := context.WithTimeout(context.Background(), uploadCachePersistTimeout)
		defer cancel()
		if err := s.db.DeleteCloud115UploadCacheByGroup(writeCtx, uploadCacheGroupHash); err != nil && s.logger != nil {
			s.logger.WarnContext(writeCtx, "批量清理 cloud115_upload_cache hash 分组失败", "error", err.Error())
		}
	}
	return removed
}

// AsBucket 将 115 上传缓存适配为全局观测注册表的 Bucket（纯内存只读统计零 DB I/O；Clear 仅清理可重建哈希缓存，保护活跃续传断点）。
func (s *DBUploadCacheStore) AsBucket(name, label string) cache.Bucket {
	return &cache.FuncBucket{
		BucketName:  name,
		BucketLabel: label,
		StatsFn: func() cache.BucketStats {
			if s == nil {
				return cache.NewMemoryBucketStats(name, label, 0, cloud115.DefaultHashCacheMax, 0, 0, 0)
			}
			now := time.Now()
			sz := 0
			s.mu.RLock()
			for k, v := range s.entries {
				if k == uploadCacheHashIndexKey {
					continue
				}
				if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
					continue
				}
				sz++
			}
			s.mu.RUnlock()
			return cache.NewMemoryBucketStats(name, label, sz, cloud115.DefaultHashCacheMax, s.hits.Load(), s.misses.Load(), s.evictions.Load())
		},
		CleanUpFn: s.CleanUp,
		ClearFn:   s.ClearHashCache,
	}
}
