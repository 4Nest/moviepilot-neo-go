package strm

import (
	"context"
	"strings"
)

type refreshServerCtxKey struct{}

// WithRefreshServer 为当前调用链指定媒体服刷新目标（显式 server_name，可为 strm_only 服务器）。
func WithRefreshServer(ctx context.Context, serverName string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(serverName)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, refreshServerCtxKey{}, trimmed)
}

// RefreshServerFromContext 读取显式媒体服刷新目标；未设置时返回空字符串。
func RefreshServerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(refreshServerCtxKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func refreshServerOr(ctx context.Context, fallback string) string {
	if server := RefreshServerFromContext(ctx); server != "" {
		return server
	}
	return strings.TrimSpace(fallback)
}
