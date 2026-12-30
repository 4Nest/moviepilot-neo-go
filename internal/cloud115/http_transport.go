package cloud115

import (
	"net/http"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
)

// NewHTTP2Transport 构建面向 115 API 的 TLS 会话复用连接池与内部 DNS 缓存（复用 L1 cloudkit）。
// 阿里云云盾 WAF（yundunwaf）会在 30~60s 静默关闭空闲连接，因此将空闲超时收敛至 25s 以杜绝复用半开连接挂起。
func NewHTTP2Transport() *http.Transport {
	return cloudkit.NewHTTP2Transport(cloudkit.TransportOptions{
		DialTimeout:         10 * time.Second,
		KeepAlive:           15 * time.Second,
		DNSTTL:              3 * time.Minute,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		MaxConnsPerHost:     64,
		IdleConnTimeout:     25 * time.Second,
	})
}
