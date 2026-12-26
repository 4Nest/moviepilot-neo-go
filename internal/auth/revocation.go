package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// RevokedTokensConfigKey 在 systemconfig 中轻量持久化尚未过期的已登出 JWT 吊销表（禁止通过系统设置 API 读写）。
	RevokedTokensConfigKey = "__revoked_jwt_tokens__"

	maxRevokedTokensEntries   = 4096
	maxPerUserRevokedEntries  = 256
	revokedTokenPruneInterval = 5 * time.Minute
	userRevokedBeforePrefix   = "ub:"
)

func (s *Service) nowUTC() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

// tokenRevocationKey 为 JWT 生成稳定吊销键：
// 1. 新签发令牌优先使用标准 jti（精准吊销单会话）；
// 2. 存量无 jti 旧令牌按原始 token 的 SHA-256 哈希指纹吊销直至其 exp 过期。
func tokenRevocationKey(tokenStr string, payload *TokenPayload) string {
	if payload != nil {
		if jti := strings.TrimSpace(payload.JTI); jti != "" {
			return "jti:" + jti
		}
	}
	trimmed := strings.TrimSpace(tokenStr)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// userRevokedBeforeKey 构造单用户滥刷折叠水位线键（ub:<userID>:<revokedBeforeUnix> -> maxExp）。
// 仅在单用户未过期吊销条目超过阈值时使用，既控制内存膨胀，又绝不驱逐任何未过期受害者令牌。
func userRevokedBeforeKey(userID, revokedBeforeUnix int64) string {
	return fmt.Sprintf("%s%d:%d", userRevokedBeforePrefix, userID, revokedBeforeUnix)
}

func parseUserRevokedBeforeKey(k string) (userID int64, revokedBefore int64, ok bool) {
	if !strings.HasPrefix(k, userRevokedBeforePrefix) {
		return 0, 0, false
	}
	rest := strings.TrimPrefix(k, userRevokedBeforePrefix)
	uidStr, tsStr, found := strings.Cut(rest, ":")
	if !found {
		return 0, 0, false
	}
	uid, err1 := strconv.ParseInt(uidStr, 10, 64)
	ts, err2 := strconv.ParseInt(tsStr, 10, 64)
	if err1 != nil || err2 != nil || uid <= 0 || ts <= 0 {
		return 0, 0, false
	}
	return uid, ts, true
}

func decodeRevokedTokensRaw(raw string, nowUnix int64) map[string]int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil
	}
	out := make(map[string]int64, len(m))
	for k, v := range m {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if exp, ok := toInt64(v); ok && exp > nowUnix {
			out[k] = exp
		}
	}
	return out
}

func (s *Service) ensureRevokedTokensLoaded(ctx context.Context) bool {
	if s == nil {
		return false
	}
	s.tokenRevokeMu.RLock()
	loaded := s.revokedTokensLoaded
	s.tokenRevokeMu.RUnlock()
	if loaded {
		return true
	}

	var (
		diskEntries map[string]int64
		rawStr      string
		found       bool
	)
	if s.db != nil {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		var err error
		rawStr, found, err = s.db.GetConfigRaw(ctx, RevokedTokensConfigKey)
		if err != nil {
			// DB 查询失败或 ctx 取消时严禁标记 revokedTokensLoaded=true，允许后续请求重试加载并阻止盲覆盖历史吊销表
			return false
		}
		if found {
			diskEntries = decodeRevokedTokensRaw(rawStr, s.nowUTC().Unix())
		}
	}

	nowUnix := s.nowUTC().Unix()
	needSyncPending := false
	s.tokenRevokeMu.Lock()
	if !s.revokedTokensLoaded {
		if s.revokedTokens == nil {
			s.revokedTokens = make(map[string]int64, len(diskEntries))
		}
		// 若首次加载失败期间内存中已有新吊销项，合并后需同步持久化以防新登出项未落盘
		for k, exp := range s.revokedTokens {
			if exp <= nowUnix {
				continue
			}
			if diskExp, exists := diskEntries[k]; !exists || exp > diskExp {
				needSyncPending = true
				break
			}
		}
		for k, exp := range diskEntries {
			if exp <= nowUnix {
				continue
			}
			if cur, exists := s.revokedTokens[k]; !exists || exp > cur {
				s.revokedTokens[k] = exp
			}
		}
		s.pruneRevokedTokensLocked(nowUnix)
		s.revokedTokensRaw = rawStr
		s.revokedTokensRawFound = found
		s.revokedTokensLoaded = true
	}
	s.tokenRevokeMu.Unlock()

	if needSyncPending {
		s.persistRevokedTokensSnapshot(ctx)
	}
	return true
}

// syncRevokedTokensFromDB 轻量回源同步跨实例新增的吊销条目：
// 先按主键索引点查原始 JSON 字符串并与上次观察到的快照比较，未变化时零解析零写锁直接返回；
// 仅当跨实例确实有新登出写入时才解析并合并进本地内存吊销表。
func (s *Service) syncRevokedTokensFromDB(ctx context.Context) {
	if s == nil || s.db == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	rawStr, found, err := s.db.GetConfigRaw(ctx, RevokedTokensConfigKey)
	if err != nil {
		return
	}
	s.tokenRevokeMu.RLock()
	unchanged := s.revokedTokensLoaded && s.revokedTokensRawFound == found && s.revokedTokensRaw == rawStr
	s.tokenRevokeMu.RUnlock()
	if unchanged {
		return
	}

	nowUnix := s.nowUTC().Unix()
	var diskEntries map[string]int64
	if found {
		diskEntries = decodeRevokedTokensRaw(rawStr, nowUnix)
	}

	s.tokenRevokeMu.Lock()
	if s.revokedTokens == nil {
		s.revokedTokens = make(map[string]int64, len(diskEntries))
	}
	for k, exp := range diskEntries {
		if exp <= nowUnix {
			continue
		}
		if cur, exists := s.revokedTokens[k]; !exists || exp > cur {
			s.revokedTokens[k] = exp
		}
	}
	s.revokedTokensRaw = rawStr
	s.revokedTokensRawFound = found
	s.tokenRevokeMu.Unlock()
}

func (s *Service) pruneRevokedTokensLocked(nowUnix int64) int {
	removed := 0
	for k, exp := range s.revokedTokens {
		if exp <= nowUnix {
			delete(s.revokedTokens, k)
			removed++
		}
	}
	for uid, keys := range s.userRevokedKeys {
		for k := range keys {
			if _, ok := s.revokedTokens[k]; !ok {
				delete(keys, k)
			}
		}
		if len(keys) == 0 {
			delete(s.userRevokedKeys, uid)
		}
	}
	s.revokedTokensPruned = nowUnix
	return removed
}

// foldExcessUserRevocationsLocked 严禁驱逐任何未过期吊销项！
// 仅当单个用户通过 RevokeToken 累计超过 maxPerUserRevokedEntries 条未过期记录时，
// 将该用户自身的散碎 JTI 折叠为一条单用户水位线键 ub:<uid>:<nowUnix>（保留该批最大 exp），
// 既防止单用户滥刷登出撑爆内存，又保证该用户与所有其他受害者的未过期已登出令牌绝不复活。
func (s *Service) foldExcessUserRevocationsLocked(userID, nowUnix int64) (foldedDeletes map[string]struct{}, watermarkKey string, watermarkExp int64) {
	if userID <= 0 {
		return nil, "", 0
	}
	keys := s.userRevokedKeys[userID]
	if len(keys) <= maxPerUserRevokedEntries {
		return nil, "", 0
	}
	var maxExp int64
	foldedDeletes = make(map[string]struct{}, len(keys))
	for k := range keys {
		if exp, ok := s.revokedTokens[k]; ok && exp > nowUnix {
			if exp > maxExp {
				maxExp = exp
			}
		}
		delete(s.revokedTokens, k)
		foldedDeletes[k] = struct{}{}
	}
	delete(s.userRevokedKeys, userID)
	if maxExp <= nowUnix {
		return foldedDeletes, "", 0
	}
	// 同时合并清理该用户历史更早的水位线键，保留最新水位线与最大 exp
	userPrefix := fmt.Sprintf("%s%d:", userRevokedBeforePrefix, userID)
	for k, exp := range s.revokedTokens {
		if strings.HasPrefix(k, userPrefix) {
			if exp > maxExp {
				maxExp = exp
			}
			delete(s.revokedTokens, k)
			foldedDeletes[k] = struct{}{}
		}
	}
	watermarkKey = userRevokedBeforeKey(userID, nowUnix)
	watermarkExp = maxExp
	s.revokedTokens[watermarkKey] = watermarkExp
	return foldedDeletes, watermarkKey, watermarkExp
}

func (s *Service) persistRevokedTokensSnapshot(ctx context.Context) {
	s.persistRevokedTokensMerge(ctx, nil, nil, true)
}

// persistRevokedTokensMerge 在数据库事务内将本实例未过期吊销变更与 DB 最新快照原子合并落盘，
// 彻底避免跨实例先后登出不同令牌时后写覆盖先写导致已吊销令牌复活。
func (s *Service) persistRevokedTokensMerge(ctx context.Context, extraAdditions map[string]int64, deletions map[string]struct{}, deleteIfEmpty bool) {
	if s == nil || s.db == nil {
		return
	}
	s.tokenRevokePersistMu.Lock()
	defer s.tokenRevokePersistMu.Unlock()

	nowUnix := s.nowUTC().Unix()
	s.tokenRevokeMu.RLock()
	loaded := s.revokedTokensLoaded
	if !loaded {
		s.tokenRevokeMu.RUnlock()
		// 历史吊销表尚未成功加载，严禁盲覆盖 DB，防止抹除重启前已登出 JWT 记录
		return
	}
	additions := make(map[string]int64, len(s.revokedTokens)+len(extraAdditions))
	for k, exp := range s.revokedTokens {
		if exp > nowUnix {
			if _, drop := deletions[k]; !drop {
				additions[k] = exp
			}
		}
	}
	for k, exp := range extraAdditions {
		if exp > nowUnix {
			if cur, exists := additions[k]; !exists || exp > cur {
				additions[k] = exp
			}
		}
	}
	s.tokenRevokeMu.RUnlock()

	merged, rawJSON, persisted, err := s.db.MergeJSONInt64MapConfig(
		ctx,
		RevokedTokensConfigKey,
		additions,
		deletions,
		nowUnix,
		deleteIfEmpty,
	)
	if err != nil {
		return
	}

	s.tokenRevokeMu.Lock()
	if s.revokedTokens == nil {
		s.revokedTokens = make(map[string]int64, len(merged))
	}
	for k := range deletions {
		delete(s.revokedTokens, k)
	}
	for k, exp := range merged {
		if exp > nowUnix {
			if cur, exists := s.revokedTokens[k]; !exists || exp > cur {
				s.revokedTokens[k] = exp
			}
		}
	}
	s.pruneRevokedTokensLocked(nowUnix)
	s.revokedTokensRaw = rawJSON
	s.revokedTokensRawFound = persisted
	s.tokenRevokeMu.Unlock()
}

// RevokeToken 校验并吊销单个合法未过期的 JWT（支持新令牌 jti 与存量无 jti 旧令牌 SHA-256 指纹），
// 自动清理已过期条目并以跨实例合并事务持久化到 systemconfig，确保多实例与重启后已登出令牌不复活。
func (s *Service) RevokeToken(ctx context.Context, tokenStr string, purpose string) bool {
	if s == nil {
		return false
	}
	payload, err := s.DecodeToken(tokenStr, purpose)
	if err != nil || payload == nil {
		return false
	}
	key := tokenRevocationKey(tokenStr, payload)
	if key == "" {
		return false
	}
	nowUnix := s.nowUTC().Unix()
	exp := payload.ExpiresAt
	if exp <= 0 {
		ttl := time.Hour
		if s.cfg != nil && s.cfg.AccessTokenExpireMinutes > 0 {
			ttl = time.Duration(s.cfg.AccessTokenExpireMinutes) * time.Minute
		}
		exp = nowUnix + int64(ttl.Seconds())
	}
	if exp <= nowUnix {
		return false
	}

	s.ensureRevokedTokensLoaded(ctx)

	s.tokenRevokeMu.Lock()
	if s.revokedTokens == nil {
		s.revokedTokens = make(map[string]int64)
	}
	s.pruneRevokedTokensLocked(nowUnix)
	s.revokedTokens[key] = exp
	if payload.Sub > 0 {
		if s.userRevokedKeys == nil {
			s.userRevokedKeys = make(map[int64]map[string]struct{})
		}
		if s.userRevokedKeys[payload.Sub] == nil {
			s.userRevokedKeys[payload.Sub] = make(map[string]struct{})
		}
		s.userRevokedKeys[payload.Sub][key] = struct{}{}
	}
	// 严禁按最小 exp 驱逐未过期吊销项；仅在单用户滥刷超限时折叠该用户自身记录为水位线
	foldedDeletes, wmKey, wmExp := s.foldExcessUserRevocationsLocked(payload.Sub, nowUnix)
	s.tokenRevokeMu.Unlock()

	var extra map[string]int64
	if wmKey != "" && wmExp > nowUnix {
		extra = map[string]int64{wmKey: wmExp}
	} else {
		extra = map[string]int64{key: exp}
	}
	s.persistRevokedTokensMerge(ctx, extra, foldedDeletes, false)
	return true
}

func (s *Service) isRevokedInMemoryLocked(key string, payload *TokenPayload, nowUnix int64) (revoked bool, sawExpiredDirect bool) {
	if exp, exists := s.revokedTokens[key]; exists {
		if exp > nowUnix {
			return true, false
		}
		sawExpiredDirect = true
	}
	if payload != nil && payload.Sub > 0 {
		userPrefix := fmt.Sprintf("%s%d:", userRevokedBeforePrefix, payload.Sub)
		for k, exp := range s.revokedTokens {
			if exp <= nowUnix || !strings.HasPrefix(k, userPrefix) {
				continue
			}
			if _, revokedBefore, ok := parseUserRevokedBeforeKey(k); ok && payload.IssuedAt <= revokedBefore {
				return true, sawExpiredDirect
			}
		}
	}
	return false, sawExpiredDirect
}

// IsTokenRevoked 检查令牌是否命中登出吊销表（支持跨实例实时回源同步），并在命中过期项或超过清理周期时自动回收过期条目。
func (s *Service) IsTokenRevoked(ctx context.Context, tokenStr string, payload *TokenPayload) bool {
	if s == nil {
		return false
	}
	loaded := s.ensureRevokedTokensLoaded(ctx)

	key := tokenRevocationKey(tokenStr, payload)
	if key == "" {
		return false
	}
	nowUnix := s.nowUTC().Unix()

	s.tokenRevokeMu.RLock()
	revoked, sawExpired := s.isRevokedInMemoryLocked(key, payload, nowUnix)
	needPrune := len(s.revokedTokens) > 0 && nowUnix-s.revokedTokensPruned >= int64(revokedTokenPruneInterval.Seconds())
	s.tokenRevokeMu.RUnlock()

	// 本地未命中时轻量回源核对 DB 原始快照，确保另一实例刚登出的令牌立即被本实例拦截
	if !revoked && loaded && s.db != nil {
		s.syncRevokedTokensFromDB(ctx)
		s.tokenRevokeMu.RLock()
		revoked, sawExpired = s.isRevokedInMemoryLocked(key, payload, nowUnix)
		s.tokenRevokeMu.RUnlock()
	}

	if sawExpired || needPrune {
		s.tokenRevokeMu.Lock()
		removed := s.pruneRevokedTokensLocked(nowUnix)
		s.tokenRevokeMu.Unlock()
		if removed > 0 {
			s.persistRevokedTokensSnapshot(ctx)
		}
	}

	return revoked
}

// PruneRevokedTokens 显式触发清理所有已过期的令牌吊销条目并同步持久化（绝不抹除其他实例的未过期条目）。
func (s *Service) PruneRevokedTokens(ctx context.Context) int {
	if s == nil {
		return 0
	}
	s.ensureRevokedTokensLoaded(ctx)
	nowUnix := s.nowUTC().Unix()

	s.tokenRevokeMu.Lock()
	removed := s.pruneRevokedTokensLocked(nowUnix)
	s.tokenRevokeMu.Unlock()

	if removed > 0 {
		s.persistRevokedTokensSnapshot(ctx)
	}
	return removed
}

// RevokedTokenCount 返回当前内存中保留的吊销条目数量（用于可观测性与回归测试断言）。
func (s *Service) RevokedTokenCount() int {
	if s == nil {
		return 0
	}
	s.tokenRevokeMu.RLock()
	defer s.tokenRevokeMu.RUnlock()
	return len(s.revokedTokens)
}

