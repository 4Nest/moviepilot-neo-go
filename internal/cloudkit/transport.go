package cloudkit

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TransportOptions 控制统一云盘 HTTP/2 + DNS 缓存连接池的行为。
type TransportOptions struct {
	DialTimeout         time.Duration
	KeepAlive           time.Duration
	DNSTTL              time.Duration
	MaxIdleConns        int
	MaxIdleConnsPerHost int
	MaxConnsPerHost     int
	IdleConnTimeout     time.Duration
	DisableProxy        bool
	// Proxy 可选自定义代理函数（非 nil 时优先于环境变量代理；DisableProxy=true 时强制直连）。
	Proxy func(*http.Request) (*url.URL, error)
	// CheckIP 可选的拨号前 IP 校验钩子（用于 139 等强 SSRF 护栏拦截私网/回环/元数据地址）。
	CheckIP func(ip net.IP) error
}

type dnsCacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

type cachedDialer struct {
	dialer   *net.Dialer
	resolver *net.Resolver
	ttl      time.Duration
	checkIP  func(ip net.IP) error

	mu    sync.RWMutex
	cache map[string]dnsCacheEntry
}

func newCachedDialer(timeout, keepAlive, dnsTTL time.Duration, checkIP func(net.IP) error) *cachedDialer {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if keepAlive <= 0 {
		keepAlive = 30 * time.Second
	}
	if dnsTTL <= 0 {
		dnsTTL = 3 * time.Minute
	}
	return &cachedDialer{
		dialer: &net.Dialer{
			Timeout:   timeout,
			KeepAlive: keepAlive,
		},
		resolver: net.DefaultResolver,
		ttl:      dnsTTL,
		checkIP:  checkIP,
		cache:    make(map[string]dnsCacheEntry),
	}
}

func (d *cachedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return d.dialer.DialContext(ctx, network, addr)
	}
	if ip := net.ParseIP(host); ip != nil {
		if d.checkIP != nil {
			if cerr := d.checkIP(ip); cerr != nil {
				return nil, cerr
			}
		}
		return d.dialer.DialContext(ctx, network, addr)
	}
	if host == "localhost" && d.checkIP == nil {
		return d.dialer.DialContext(ctx, network, addr)
	}

	normHost := strings.ToLower(strings.TrimSpace(host))
	ips, lerr := d.lookup(ctx, normHost)
	if lerr != nil || len(ips) == 0 {
		if d.checkIP != nil {
			return nil, lerr
		}
		return d.dialer.DialContext(ctx, network, addr)
	}

	// CK-05: 强 SSRF 护栏下必须先对全量解析 IP 执行预检，只要包含任一受限 IP 即整域名拒绝，严禁首 IP 拨通短路绕过。
	if d.checkIP != nil {
		for _, ip := range ips {
			if cerr := d.checkIP(ip); cerr != nil {
				return nil, cerr
			}
		}
	}

	var lastErr error
	for _, ip := range ips {
		conn, dialErr := d.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}

	// 缓存 IP 全失败时清缓存并回退一次实时解析，防上游 CDN IP 切换导致长时间失联
	d.mu.Lock()
	delete(d.cache, normHost)
	d.mu.Unlock()

	if d.checkIP != nil {
		freshIPs, ferr := d.lookup(ctx, normHost)
		if ferr != nil || len(freshIPs) == 0 {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, ferr
		}
		for _, ip := range freshIPs {
			if cerr := d.checkIP(ip); cerr != nil {
				return nil, cerr
			}
		}
		for _, ip := range freshIPs {
			conn, dialErr := d.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}

	if conn, dialErr := d.dialer.DialContext(ctx, network, addr); dialErr == nil {
		return conn, nil
	} else if lastErr != nil {
		return nil, dialErr
	}
	return nil, lastErr
}

func (d *cachedDialer) lookup(ctx context.Context, host string) ([]net.IP, error) {
	now := time.Now()
	d.mu.RLock()
	entry, ok := d.cache[host]
	d.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.ips, nil
	}

	ipAddrs, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil || len(ipAddrs) == 0 {
		return nil, err
	}
	ips := make([]net.IP, 0, len(ipAddrs))
	for _, ia := range ipAddrs {
		if ia.IP != nil {
			ips = append(ips, ia.IP)
		}
	}
	if len(ips) == 0 {
		return nil, err
	}
	d.mu.Lock()
	d.cache[host] = dnsCacheEntry{
		ips:       ips,
		expiresAt: now.Add(d.ttl),
	}
	d.mu.Unlock()
	return ips, nil
}

// NewHTTP2Transport 构建面向云盘高频 API 与 OSS 并发分片的高吞吐连接池（HTTP/2 + DNS 缓存 + TLS Session 复用）。
func NewHTTP2Transport(opts TransportOptions) *http.Transport {
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 128
	}
	maxIdlePerHost := opts.MaxIdleConnsPerHost
	if maxIdlePerHost <= 0 {
		maxIdlePerHost = 32
	}
	idleTimeout := opts.IdleConnTimeout
	if idleTimeout <= 0 {
		idleTimeout = 90 * time.Second
	}
	cd := newCachedDialer(opts.DialTimeout, opts.KeepAlive, opts.DNSTTL, opts.CheckIP)
	proxyFn := http.ProxyFromEnvironment
	if opts.DisableProxy {
		proxyFn = nil
	} else if opts.Proxy != nil {
		proxyFn = opts.Proxy
	}
	return &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           cd.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		MaxConnsPerHost:       opts.MaxConnsPerHost,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(128),
		},
	}
}
