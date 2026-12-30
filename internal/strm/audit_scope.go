package strm

import "context"

// AuditScope 限定一次 STRM 死链/孤儿审计只扫描指定根目录与分区，
// 用于多 Emby 场景下按服务器隔离巡检与清理，避免跨库误删。
type AuditScope struct {
	Roots      []string
	Partitions []string
}

type auditScopeCtxKey struct{}

// WithAuditScope 将审计作用域写入上下文；Roots 为空或 Partitions 为空时对应维度沿用 Auditor 全局配置。
func WithAuditScope(ctx context.Context, scope AuditScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, auditScopeCtxKey{}, scope)
}

// AuditScopeFromContext 读取上下文中的审计作用域。
func AuditScopeFromContext(ctx context.Context) (AuditScope, bool) {
	if ctx == nil {
		return AuditScope{}, false
	}
	scope, ok := ctx.Value(auditScopeCtxKey{}).(AuditScope)
	return scope, ok
}
