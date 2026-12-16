package cloud139

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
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
