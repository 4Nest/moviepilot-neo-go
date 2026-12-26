package cloud139

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	cstZone       = time.FixedZone("CST", 8*3600)
	jsEscapePairs = strings.NewReplacer(
		"+", "%20",
		"%21", "!",
		"%27", "'",
		"%28", "(",
		"%29", ")",
		"%2A", "*",
	)
)

// NormalizeAuthorization 去除首尾空白及可选的 "Basic " 前缀（大小写不敏感）。
func NormalizeAuthorization(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 6 && strings.EqualFold(s[:6], "Basic ") {
		s = strings.TrimSpace(s[6:])
	}
	return s
}

// ParseAuthorization 解析移动云盘 Basic 凭据，提取 platform/phone/token 与毫秒级过期时间戳。
func ParseAuthorization(raw string) (prefix, phone, token string, expiresAtMs int64, err error) {
	norm := NormalizeAuthorization(raw)
	if norm == "" {
		return "", "", "", 0, ErrNotConfigured
	}
	decoded, derr := base64.StdEncoding.DecodeString(norm)
	if derr != nil {
		return "", "", "", 0, ErrAuthInvalid
	}
	parts := strings.SplitN(string(decoded), ":", 3)
	if len(parts) != 3 || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
		return "", "", "", 0, ErrAuthInvalid
	}
	prefix = parts[0]
	phone = parts[1]
	token = parts[2]
	tokenParts := strings.Split(token, "|")
	if len(tokenParts) >= 4 {
		if exp, perr := strconv.ParseInt(tokenParts[3], 10, 64); perr == nil && exp > 0 {
			expiresAtMs = exp
		}
	}
	return prefix, phone, token, expiresAtMs, nil
}

// MaskPhone 对手机号做中间 4 位脱敏。
func MaskPhone(phone string) string {
	p := strings.TrimSpace(phone)
	if len(p) == 11 {
		return p[:3] + "****" + p[7:]
	}
	if len(p) > 4 {
		return p[:2] + "****" + p[len(p)-2:]
	}
	return p
}

// MobileSign 计算中国移动云盘 Mcloud-Sign 签名（对齐 OpenList / YoLink 协议规范）。
func MobileSign(body, ts, nonce string) string {
	enc := url.QueryEscape(body)
	chars := strings.Split(jsEscapePairs.Replace(enc), "")
	sort.Strings(chars)
	first := md5.Sum([]byte(base64.StdEncoding.EncodeToString([]byte(strings.Join(chars, "")))))
	second := md5.Sum([]byte(ts + ":" + nonce))
	last := md5.Sum([]byte(hex.EncodeToString(first[:]) + hex.EncodeToString(second[:])))
	return strings.ToUpper(hex.EncodeToString(last[:]))
}

func randomNonce16() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func buildMobileHeaders(authBase64 string, rawBody []byte, now time.Time) http.Header {
	ts := now.In(cstZone).Format("2006-01-02 15:04:05")
	nonce := randomNonce16()
	sign := MobileSign(string(rawBody), ts, nonce)

	h := make(http.Header, 24)
	h.Set("Authorization", "Basic "+authBase64)
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("Caller", "web")
	h.Set("CMS-DEVICE", "default")
	h.Set("Mcloud-Channel", "1000101")
	h.Set("Mcloud-Client", "10701")
	h.Set("Mcloud-Route", "001")
	h.Set("Mcloud-Sign", ts+","+nonce+","+sign)
	h.Set("Mcloud-Version", "7.14.0")
	h.Set("Origin", "https://yun.139.com")
	h.Set("Referer", "https://yun.139.com/w/")
	h.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	h.Set("x-DeviceInfo", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||")
	h.Set("x-huawei-channelSrc", "10000034")
	h.Set("x-inner-ntwk", "2")
	h.Set("x-m4c-caller", "PC")
	h.Set("x-m4c-src", "10002")
	h.Set("x-SvcType", "1")
	h.Set("X-Yun-Api-Version", "v1")
	h.Set("X-Yun-App-Channel", "10000034")
	h.Set("X-Yun-Channel-Source", "10000034")
	h.Set("X-Yun-Client-Info", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||dW5kZWZpbmVk||")
	h.Set("X-Yun-Module-Type", "100")
	h.Set("X-Yun-Svc-Type", "1")
	return h
}

// ValidateAPIHost 校验个人云路由域名，仅放行 https 且属于官方 .139.com / .10086.cn 域，阻断 SSRF。
func ValidateAPIHost(rawURL string, allowAny bool) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("cloud139: 无效的个人云路由地址")
	}
	if allowAny {
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", fmt.Errorf("cloud139: 路由地址协议无效")
		}
		return trimmed, nil
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("cloud139: 个人云路由必须为 HTTPS 地址")
	}
	host := strings.ToLower(u.Hostname())
	if host == "139.com" || strings.HasSuffix(host, ".139.com") ||
		host == "10086.cn" || strings.HasSuffix(host, ".10086.cn") {
		return trimmed, nil
	}
	return "", fmt.Errorf("cloud139: 拒绝不受信任的个人云路由主机 %s", host)
}

var trustedUploadHostSuffixes = []string{
	"139.com",
	"10086.cn",
	"migu.cn",
	"cmcc.com",
	"chinamobile.com",
	"cmecloud.cn",
}

// ValidateUploadURL 校验分片 PUT 上传地址是否属于移动云盘可信存储域，默认仅放行 HTTPS。
func ValidateUploadURL(rawURL string, allowAny bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("cloud139: 分片上传地址无效")
	}
	if allowAny {
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("cloud139: 分片上传地址协议无效")
		}
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("cloud139: 分片上传地址必须为 HTTPS 地址")
	}
	host := strings.ToLower(u.Hostname())
	for _, sfx := range trustedUploadHostSuffixes {
		if host == sfx || strings.HasSuffix(host, "."+sfx) {
			return nil
		}
	}
	return fmt.Errorf("cloud139: 拒绝向非可信域名上传分片 (%s)", host)
}

// FormatBytes 将字节数格式化为易读容量字符串（对齐前端容量展示）。
func FormatBytes(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const unit = 1024.0
	f := float64(b)
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	i := 0
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", b)
	}
	return fmt.Sprintf("%.2f %s", f, units[i])
}

// ErrSSRFBlocked 表示移动云盘出站地址或解析 IP 命中 SSRF 安全拦截策略。
var ErrSSRFBlocked = errors.New("cloud139: 目标地址被 SSRF 安全策略拦截")

var cloud139RestrictedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmark
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("100::/64"),        // IPv6 Discard
}

func isRestrictedCloud139IP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, pfx := range cloud139RestrictedPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// newSafeCloud139Transport 构造默认 HTTP Transport：
// 生产模式（allowAnyHost=false）在拨号层复检解析 IP（防 DNS Rebinding / 私网 / 回环 / 元数据 SSRF）且不继承宿主机代理；
// 单测模式（allowAnyHost=true）放行本地 httptest 回环地址。
func newSafeCloud139Transport(allowAnyHost bool) *http.Transport {
	if allowAnyHost {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			return base.Clone()
		}
		return &http.Transport{}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if isRestrictedCloud139IP(ip) {
					return nil, fmt.Errorf("%w: 拒绝连接受限 IP %s", ErrSSRFBlocked, ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIP net.IP
			for _, item := range ips {
				if isRestrictedCloud139IP(item.IP) {
					return nil, fmt.Errorf("%w: 域名 %q 解析包含受限 IP", ErrSSRFBlocked, host)
				}
				if safeIP == nil {
					safeIP = item.IP
				}
			}
			if safeIP == nil {
				return nil, fmt.Errorf("%w: 域名 %q 无可用公网 IP", ErrSSRFBlocked, host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}
}

// NormalizeRootIDForMode 规范化指定模式下的 RootID，自动丢弃跨模式不兼容的默认根常量。
func NormalizeRootIDForMode(mode AccountMode, rawRootID string) string {
	normMode := NormalizeMode(string(mode))
	rid := strings.TrimSpace(rawRootID)
	if rid == "" {
		return DefaultRootID(normMode)
	}
	if normMode == ModePersonalOld && rid == RootIDPersonalNew {
		return RootIDPersonalOld
	}
	if normMode == ModePersonalNew && rid == RootIDPersonalOld {
		return RootIDPersonalNew
	}
	return rid
}
