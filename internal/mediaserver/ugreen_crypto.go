package mediaserver

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// ugreenEncryptedRequest 保存绿联内部接口一次加密请求的传输参数与对应响应解密密钥。
type ugreenEncryptedRequest struct {
	URL        string
	Headers    map[string]string
	Params     url.Values
	Body       any
	AESKey     string
	PlainQuery string
}

// UgreenCrypto 实现绿联 UGOS Pro 私有加密接口的 RSA + AES-256-GCM 加解密协议（纯 Go，零 CGO）。
type UgreenCrypto struct {
	PublicKeyPEM  string
	pubKey        *rsa.PublicKey
	Token         string
	ClientID      string
	ClientVersion string
	UGAgent       string
	Language      string
}

// NewUgreenCrypto 解析服务端 RSA 公钥并构建绿联加密上下文；公钥非法时报错，绝不降级明文。
func NewUgreenCrypto(publicKey, token, clientID, clientVersion, ugAgent, language string) (*UgreenCrypto, error) {
	pemStr := NormalizeUgreenPublicKey(publicKey)
	pub, err := parseUgreenRSAPublicKey(pemStr)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(clientVersion) == "" {
		clientVersion = "76363"
	}
	if strings.TrimSpace(ugAgent) == "" {
		ugAgent = "PC/WEB"
	}
	if strings.TrimSpace(language) == "" {
		language = "zh-CN"
	}
	return &UgreenCrypto{
		PublicKeyPEM:  pemStr,
		pubKey:        pub,
		Token:         strings.TrimSpace(token),
		ClientID:      strings.TrimSpace(clientID),
		ClientVersion: strings.TrimSpace(clientVersion),
		UGAgent:       strings.TrimSpace(ugAgent),
		Language:      strings.TrimSpace(language),
	}, nil
}

// NormalizeUgreenPublicKey 统一公钥转义换行并补齐 PEM 边界（兼容裸 Base64、PKCS#1 与 PKIX）。
func NormalizeUgreenPublicKey(raw string) string {
	key := strings.TrimSpace(raw)
	key = strings.Trim(key, `"`)
	key = strings.ReplaceAll(key, `\n`, "\n")
	if key == "" {
		return ""
	}
	if strings.Contains(key, "BEGIN") {
		if strings.HasSuffix(key, "\n") {
			return key
		}
		return key + "\n"
	}
	return "-----BEGIN RSA PUBLIC KEY-----\n" + key + "\n-----END RSA PUBLIC KEY-----\n"
}

// DecodeUgreenPublicKey 兼容原始 PEM 与 Base64 包裹的 PEM 公钥文本。
func DecodeUgreenPublicKey(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if strings.Contains(v, "BEGIN") {
		return v
	}
	decoded, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		// 兼容无填充标准 Base64
		if decoded2, err2 := base64.RawStdEncoding.DecodeString(v); err2 == nil {
			decoded = decoded2
		} else {
			return v
		}
	}
	s := strings.TrimSpace(string(decoded))
	if strings.Contains(s, "BEGIN") {
		return s
	}
	// 若 Base64 内部本身就是 DER 公钥字节，保留原始 Base64 交由 NormalizeUgreenPublicKey 包装
	return v
}

func parseUgreenRSAPublicKey(pemStr string) (*rsa.PublicKey, error) {
	if strings.TrimSpace(pemStr) == "" {
		return nil, errors.New("ugreen: RSA 公钥为空")
	}
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("ugreen: 无效的 RSA 公钥 PEM 格式")
	}
	if pub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return pub, nil
	}
	if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if pub, ok := parsed.(*rsa.PublicKey); ok {
			return pub, nil
		}
		return nil, errors.New("ugreen: 公钥类型不是 RSA")
	}
	return nil, errors.New("ugreen: 无法解析 RSA 公钥")
}

// GenerateUgreenAESKey 生成 32 字符（32 字节 UTF-8）随机 AES-256 密钥文本。
func GenerateUgreenAESKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// GenerateUgreenClientID 生成独立 Web 客户端标识（格式 <uuid>-WEB）。
func GenerateUgreenClientID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x-WEB",
		buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

type queryPair struct {
	Key string
	Val string
}

func flattenUgreenQuery(prefix string, val any) []queryPair {
	var out []queryPair
	switch v := val.(type) {
	case nil:
		return []queryPair{{Key: prefix, Val: ""}}
	case bool:
		if v {
			return []queryPair{{Key: prefix, Val: "true"}}
		}
		return []queryPair{{Key: prefix, Val: "false"}}
	case string:
		return []queryPair{{Key: prefix, Val: v}}
	case int:
		return []queryPair{{Key: prefix, Val: strconv.Itoa(v)}}
	case int64:
		return []queryPair{{Key: prefix, Val: strconv.FormatInt(v, 10)}}
	case float64:
		return []queryPair{{Key: prefix, Val: strconv.FormatFloat(v, 'f', -1, 64)}}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "[" + k + "]"
			}
			out = append(out, flattenUgreenQuery(next, v[k])...)
		}
		return out
	case []string:
		for _, item := range v {
			out = append(out, queryPair{Key: prefix + "[]", Val: item})
		}
		return out
	case []any:
		for _, item := range v {
			out = append(out, flattenUgreenQuery(prefix+"[]", item)...)
		}
		return out
	default:
		return []queryPair{{Key: prefix, Val: fmt.Sprint(v)}}
	}
}

// EncodeUgreenQuery 将明文查询参数展开为百分号编码查询串（严格使用 %20 编码空格而非 '+'，对齐 Python urllib.parse.quote(safe="")）。
func EncodeUgreenQuery(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []queryPair
	for _, k := range keys {
		pairs = append(pairs, flattenUgreenQuery(k, params[k])...)
	}
	var sb strings.Builder
	for i, p := range pairs {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(percentEncodeAll(p.Key))
		sb.WriteByte('=')
		sb.WriteString(percentEncodeAll(p.Val))
	}
	return sb.String()
}

// percentEncodeAll 按 RFC 3986（对齐 Python quote(..., safe="")）编码所有非保留字符。
func percentEncodeAll(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('%')
			sb.WriteByte(hexDigits[c>>4])
			sb.WriteByte(hexDigits[c&0x0f])
		}
	}
	return sb.String()
}

// RSAEncryptLong 按 RSA 密钥字节数减 11 分块进行 PKCS#1 v1.5 加密并拼接为 Base64。
func (c *UgreenCrypto) RSAEncryptLong(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if c == nil || c.pubKey == nil {
		return "", errors.New("ugreen: RSA 公钥未初始化")
	}
	maxChunk := c.pubKey.Size() - 11
	if maxChunk <= 0 {
		return "", errors.New("ugreen: RSA 密钥长度过短")
	}
	raw := []byte(plaintext)
	encrypted := make([]byte, 0, ((len(raw)+maxChunk-1)/maxChunk)*c.pubKey.Size())
	for start := 0; start < len(raw); start += maxChunk {
		end := start + maxChunk
		if end > len(raw) {
			end = len(raw)
		}
		chunk, err := rsa.EncryptPKCS1v15(rand.Reader, c.pubKey, raw[start:end])
		if err != nil {
			return "", err
		}
		encrypted = append(encrypted, chunk...)
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}

// UgreenAESGCMEncrypt 使用 12 字节随机 IV + AES-256-GCM 加密明文并返回 Base64(iv || ciphertext || tag)。
func UgreenAESGCMEncrypt(plaintext, aesKey string) (string, error) {
	block, err := aes.NewCipher([]byte(aesKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(iv, iv, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// UgreenAESGCMDecrypt 解密 Base64(12B_iv || ciphertext || tag) 并校验认证标签。
func UgreenAESGCMDecrypt(payloadB64, aesKey string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payloadB64))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher([]byte(aesKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return "", errors.New("ugreen: AES-GCM 密文长度不足")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// BuildUgreenSecurityKey 计算会话令牌的 MD5 十六进制摘要（用于 X-Ugreen-Security-Key）。
func BuildUgreenSecurityKey(token string) string {
	sum := md5.Sum([]byte(token))
	return hex.EncodeToString(sum[:])
}

// EncryptBody 将请求体紧凑 JSON 序列化后使用 AES-GCM 加密并附加明文 SHA-256 摘要。
func (c *UgreenCrypto) EncryptBody(data any, aesKey string) (map[string]string, error) {
	var plain string
	switch v := data.(type) {
	case string:
		plain = v
	case []byte:
		plain = string(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		plain = string(b)
	}
	enc, err := UgreenAESGCMEncrypt(plain, aesKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(plain))
	return map[string]string{
		"encrypt_req_body": enc,
		"req_body_sha256":  hex.EncodeToString(sum[:]),
	}, nil
}

// BuildEncryptedRequest 按绿联私有协议构造完整加密请求上下文。
func (c *UgreenCrypto) BuildEncryptedRequest(rawURL, method string, params map[string]any, data any, encryptBody bool) (*ugreenEncryptedRequest, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	urlQuery := u.RawQuery
	u.RawQuery = ""
	cleanURL := u.String()

	inputQuery := EncodeUgreenQuery(params)
	var plainQuery string
	switch {
	case urlQuery != "" && inputQuery != "":
		plainQuery = urlQuery + "&" + inputQuery
	case urlQuery != "":
		plainQuery = urlQuery
	default:
		plainQuery = inputQuery
	}

	aesKey, err := GenerateUgreenAESKey()
	if err != nil {
		return nil, err
	}
	encQuery, err := UgreenAESGCMEncrypt(plainQuery, aesKey)
	if err != nil {
		return nil, err
	}

	var reqBody any
	if data != nil {
		if encryptBody {
			reqBody, err = c.EncryptBody(data, aesKey)
			if err != nil {
				return nil, err
			}
		} else {
			reqBody = data
		}
	}

	headers := map[string]string{
		"Accept":             "application/json, text/plain, */*",
		"X-Specify-Language": c.Language,
	}
	if c.ClientID != "" {
		headers["Client-Id"] = c.ClientID
		headers["UG-Client-Id"] = c.ClientID
	}
	if c.ClientVersion != "" {
		headers["Client-Version"] = c.ClientVersion
	}
	if c.UGAgent != "" {
		headers["UG-Agent"] = c.UGAgent
	}
	if c.Token != "" {
		secCode, err := c.RSAEncryptLong(aesKey)
		if err != nil {
			return nil, err
		}
		encToken, err := c.RSAEncryptLong(c.Token)
		if err != nil {
			return nil, err
		}
		headers["X-Ugreen-Security-Key"] = BuildUgreenSecurityKey(c.Token)
		headers["X-Ugreen-Security-Code"] = secCode
		headers["X-Ugreen-Token"] = encToken
	}
	if reqBody != nil {
		headers["Content-Type"] = "application/json"
	}
	_ = method

	q := url.Values{}
	q.Set("encrypt_query", encQuery)
	return &ugreenEncryptedRequest{
		URL:        cleanURL,
		Headers:    headers,
		Params:     q,
		Body:       reqBody,
		AESKey:     aesKey,
		PlainQuery: plainQuery,
	}, nil
}

// DecryptResponse 若响应体含 encrypt_resp_body 则使用对应 aesKey 解密并返回内部 JSON 字节。
func (c *UgreenCrypto) DecryptResponse(rawBody []byte, aesKey string) ([]byte, error) {
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &wrapper); err != nil {
		return rawBody, nil
	}
	rawEnc, ok := wrapper["encrypt_resp_body"]
	if !ok || len(rawEnc) == 0 || string(rawEnc) == "null" {
		return rawBody, nil
	}
	var encStr string
	if err := json.Unmarshal(rawEnc, &encStr); err != nil || strings.TrimSpace(encStr) == "" {
		return rawBody, nil
	}
	plain, err := UgreenAESGCMDecrypt(encStr, aesKey)
	if err != nil {
		return nil, err
	}
	return []byte(plain), nil
}
