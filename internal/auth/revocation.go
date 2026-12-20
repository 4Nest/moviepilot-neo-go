package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"
)

const (
	// RevokedTokensConfigKey 在 systemconfig 中轻量持久化尚未过期的已登出 JWT 吊销表（禁止通过系统设置 API 读写）。
	RevokedTokensConfigKey = "__revoked_jwt_tokens__"

	maxRevokedTokensEntries   = 4096
	revokedTokenPruneInterval = 5 * time.Minute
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

	var diskEntries map[string]int64
	if s.db != nil {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		raw, found, err := s.db.GetConfig(ctx, RevokedTokensConfigKey)
		if err != nil {
			// DB 查询失败或 ctx 取消时严禁标记 revokedTokensLoaded=true，允许后续请求重试加载并阻止盲覆盖历史吊销表
			return false
		}
		if found && raw != nil {
			nowUnix := s.nowUTC().Unix()
			switch m := raw.(type) {
			case map[string]any:
				diskEntries = make(map[string]int64, len(m))
				for k, v := range m {
					if strings.TrimSpace(k) == "" {
						continue
					}
					if exp, ok := toInt64(v); ok && exp > nowUnix {
						diskEntries[k] = exp
					}
				}
			case map[string]int64:
				diskEntries = make(map[string]int64, len(m))
				for k, exp := range m {
					if strings.TrimSpace(k) == "" || exp <= nowUnix {
						continue
					}
					diskEntries[k] = exp
				}
			}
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
		s.revokedTokensLoaded = true
	}
	s.tokenRevokeMu.Unlock()

	if needSyncPending {
		s.persistRevokedTokensSnapshot(ctx)
	}
	return true
}

func (s *Service) pruneRevokedTokensLocked(nowUnix int64) int {
	removed := 0
	for k, exp := range s.revokedTokens {
		if exp <= nowUnix {
			delete(s.revokedTokens, k)
			removed++
		}
	}
	s.revokedTokensPruned = nowUnix
	return removed
}

func (s *Service) capRevokedTokensLocked() {
	if len(s.revokedTokens) <= maxRevokedTokensEntries {
		return
	}
	type kv struct {
		key string
		exp int64
	}
	items := make([]kv, 0, len(s.revokedTokens))
	for k, exp := range s.revokedTokens {
		items = append(items, kv{key: k, exp: exp})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].exp != items[j].exp {
			return items[i].exp < items[j].exp
		}
		return items[i].key < items[j].key
	})
	dropCount := len(items) - maxRevokedTokensEntries
	for i := 0; i < dropCount; i++ {
		delete(s.revokedTokens, items[i].key)
	}
}

func (s *Service) persistRevokedTokensSnapshot(ctx context.Context) {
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
	snap := make(map[string]int64, len(s.revokedTokens))
	for k, exp := range s.revokedTokens {
		if exp > nowUnix {
			snap[k] = exp
		}
	}
	s.tokenRevokeMu.RUnlock()

	if len(snap) == 0 {
		_ = s.db.DeleteConfig(ctx, RevokedTokensConfigKey)
		return
	}
	_ = s.db.SetConfig(ctx, RevokedTokensConfigKey, snap)
}

// RevokeToken 校验并吊销单个合法未过期的 JWT（支持新令牌 jti 与存量无 jti 旧令牌 SHA-256 指纹），
// 自动清理已过期条目并轻量持久化到 systemconfig，确保服务重启后已登出令牌不复活。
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
	s.capRevokedTokensLocked()
	s.tokenRevokeMu.Unlock()

	s.persistRevokedTokensSnapshot(ctx)
	return true
}

// IsTokenRevoked 检查令牌是否命中登出吊销表，并在命中过期项或超过清理周期时自动回收过期条目。
func (s *Service) IsTokenRevoked(ctx context.Context, tokenStr string, payload *TokenPayload) bool {
	if s == nil {
		return false
	}
	s.ensureRevokedTokensLoaded(ctx)

	key := tokenRevocationKey(tokenStr, payload)
	if key == "" {
		return false
	}
	nowUnix := s.nowUTC().Unix()

	s.tokenRevokeMu.RLock()
	exp, exists := s.revokedTokens[key]
	needPrune := len(s.revokedTokens) > 0 && nowUnix-s.revokedTokensPruned >= int64(revokedTokenPruneInterval.Seconds())
	s.tokenRevokeMu.RUnlock()

	if (exists && exp <= nowUnix) || needPrune {
		s.tokenRevokeMu.Lock()
		removed := s.pruneRevokedTokensLocked(nowUnix)
		s.tokenRevokeMu.Unlock()
		if removed > 0 {
			s.persistRevokedTokensSnapshot(ctx)
		}
	}

	return exists && exp > nowUnix
}

// PruneRevokedTokens 显式触发清理所有已过期的令牌吊销条目并同步持久化。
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
