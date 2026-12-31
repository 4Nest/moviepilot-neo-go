package cloud115

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// Cookie 通道的 115 网页上传协议（p115cipher 0.0.6 同款）：
//   GET  https://webapi.115.com/files/uploadinfo      -> user_id + userkey
//   POST https://uplb.115.com/4.0/initupload.php       -> 秒传/上传初始化（请求 AES-CBC，响应 LZ4+ECB）
//   GET  https://uplb.115.com/3.0/gettoken.php         -> 阿里云 OSS STS 临时凭证
// 这条链路不依赖 115 开放平台 access_token，不消耗 OpenAPI 配额。

const (
	cloudUploadAppVersion         = "36.2.28"
	cloudUploadAndroidUA          = "Mozilla/5.0 115disk/36.2.28 115Browser/36.2.28 115wangpan_android/36.2.28"
	cloudUploadIOSUA              = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 115wangpan_ios/36.2.20"
	cloudUploadInfoPath           = "/files/uploadinfo"
	cloudUploadMaxDecompressBytes = 8 << 20
	defaultCookieUploadInitURL    = "https://uplb.115.com/4.0/initupload.php"
	defaultCookieUploadTokenURL   = "https://uplb.115.com/3.0/gettoken.php"
)

var (
	cloudUploadAESKey  = []byte{0xfb, 0x1a, 0x19, 0xd6, 0x52, 0xf5, 0xaa, 0xf7, 0xbc, 0x65, 0x1d, 0x0f, 0x69, 0xbf, 0x42, 0x2f}
	cloudUploadAESIV   = []byte{0x69, 0xbf, 0x42, 0x2f, 0x49, 0x96, 0x05, 0x50, 0xa0, 0xad, 0x44, 0xec, 0x34, 0x46, 0xcb, 0x4c}
	cloudUploadPubKey  = []byte{0x1d, 0x03, 0x0e, 0x80, 0xa1, 0x78, 0xdc, 0xee, 0xce, 0xcd, 0xa3, 0x77, 0xde, 0x12, 0x8d, 0x8e, 0xd9, 0xdd, 0xcf, 0x55, 0xae, 0x61, 0xed, 0x46, 0xea, 0x12, 0x1a, 0x1c, 0xfc, 0x81}
	cloudUploadCRCSalt = []byte("^j>WD3Kr?J2gLFjD4W2y@")
	cloudUploadMD5Salt = []byte("Qclm8MGWUv59TnrR0XPg")
)

func (c *Client) cookieWritePreferred() bool {
	p := c.channelPriority()
	return p == PriorityCookieOnly || p == PriorityCookieFirst
}

func (c *Client) shouldUseCookieUpload() bool {
	// CD2 模式下上传/秒传固定走 115 Cookie。
	if c.CD2Enabled() {
		return c.HasHealthyCookieChannel()
	}
	return c.cookieWritePreferred() && c.HasHealthyCookieChannel()
}

func (c *Client) cookieUploadEndpoint(defaultURL, path string) string {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" || strings.EqualFold(base, DefaultWebAPIBaseURL) {
		return defaultURL
	}
	return base + path
}

func (c *Client) cookieUploadInitEndpoint() string {
	return c.cookieUploadEndpoint(defaultCookieUploadInitURL, "/4.0/initupload.php")
}

func (c *Client) cookieUploadTokenEndpoint() string {
	return c.cookieUploadEndpoint(defaultCookieUploadTokenURL, "/3.0/gettoken.php")
}

// doCookieAPIRequest performs one Cookie-channel WebAPI/upload request.
func (c *Client) doCookieAPIRequest(ctx context.Context, ck *CookieCredential, method, reqURL, contentType string, body []byte, uaOverride string) ([]byte, error) {
	if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketCookieAPI); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ua := strings.TrimSpace(uaOverride)
	if ua == "" {
		ua = strings.TrimSpace(ck.UserAgent)
		if ua == "" {
			ua = DefaultOpenAPIUA
		}
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("Referer", "https://115.com/")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
		return nil, ErrCloudGuardTripped
	}
	if resp.StatusCode == http.StatusUnauthorized {
		c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
		return nil, ErrCookieAuthExpired
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("115 Cookie API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return raw, nil
}

type cookieUploadInfoResp struct {
	State   flexBool   `json:"state"`
	UserID  flexString `json:"user_id"`
	UserKey string     `json:"userkey"`
	ErrNo   flexInt64  `json:"errNo"`
	Errno   flexInt64  `json:"errno"`
	Code    flexInt64  `json:"code"`
	Error   string     `json:"error"`
	Message string     `json:"message"`
}

func (c *Client) cookieUploadUserInfo(ctx context.Context, ck *CookieCredential) (string, string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	raw, err := c.doCookieAPIRequest(ctx, ck, http.MethodGet, base+cloudUploadInfoPath, "", nil, "")
	if err != nil {
		return "", "", err
	}
	var r cookieUploadInfoResp
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", "", fmt.Errorf("115 Cookie uploadinfo 响应非 JSON: %w", err)
	}
	if !bool(r.State) || strings.TrimSpace(r.UserID.String()) == "" || strings.TrimSpace(r.UserKey) == "" {
		code := int64(r.ErrNo)
		if code == 0 {
			code = int64(r.Errno)
		}
		if code == 0 {
			code = int64(r.Code)
		}
		msg := firstNonEmptyTip(r.Error, r.Message, "")
		codeStr := ""
		if code != 0 {
			codeStr = strconv.FormatInt(code, 10)
		}
		c.note115Risk911(ctx, codeStr, msg)
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return "", "", fmt.Errorf("%w (code=%d msg=%s)", ErrCookieAuthExpired, code, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return "", "", fmt.Errorf("%w (code=%d msg=%s)", ErrCloudGuardTripped, code, msg)
		}
		return "", "", fmt.Errorf("115 Cookie uploadinfo 失败 (code=%d): %s", code, msg)
	}
	c.RecordCookieAuthSuccess()
	return strings.TrimSpace(r.UserID.String()), strings.TrimSpace(r.UserKey), nil
}

type cookieUploadTokenResp struct {
	AccessKeyID     string     `json:"AccessKeyId"`
	AccessKeySecret string     `json:"AccessKeySecret"`
	SecurityToken   string     `json:"SecurityToken"`
	Expiration      string     `json:"Expiration"`
	StatusCode      flexString `json:"StatusCode"`
	Error           string     `json:"error"`
	Message         string     `json:"message"`
}

func (c *Client) getUploadTokenCookie(ctx context.Context) (OSSCredentials, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return OSSCredentials{}, c.cookieChannelUnavailableErr()
	}
	raw, err := c.doCookieAPIRequest(ctx, ck, http.MethodGet, c.cookieUploadTokenEndpoint(), "", nil, cloudUploadIOSUA)
	if err != nil {
		return OSSCredentials{}, err
	}
	var r cookieUploadTokenResp
	if err := json.Unmarshal(raw, &r); err != nil {
		return OSSCredentials{}, fmt.Errorf("115 Cookie gettoken 响应非 JSON: %w", err)
	}
	if strings.TrimSpace(r.AccessKeyID) == "" || strings.TrimSpace(r.AccessKeySecret) == "" || strings.TrimSpace(r.SecurityToken) == "" {
		codeStr := strings.TrimSpace(r.StatusCode.String())
		msg := firstNonEmptyTip(r.Error, r.Message, "")
		c.note115Risk911(ctx, codeStr, msg)
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return OSSCredentials{}, fmt.Errorf("%w (status=%s msg=%s)", ErrCookieAuthExpired, codeStr, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return OSSCredentials{}, fmt.Errorf("%w (status=%s msg=%s)", ErrCloudGuardTripped, codeStr, msg)
		}
		return OSSCredentials{}, fmt.Errorf("115 Cookie gettoken 返回为空 (status=%s)", r.StatusCode)
	}
	return OSSCredentials{
		Endpoint:        "https://oss-cn-shenzhen.aliyuncs.com",
		AccessKeyID:     r.AccessKeyID,
		AccessKeySecret: r.AccessKeySecret,
		SecurityToken:   r.SecurityToken,
	}, nil
}

// cloudUploadAESEncrypt is p115cipher ecdh_aes_encrypt: AES-128-CBC + PKCS7.
func cloudUploadAESEncrypt(plain []byte) []byte {
	block, _ := aes.NewCipher(cloudUploadAESKey)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	p := make([]byte, 0, len(plain)+pad)
	p = append(p, plain...)
	for i := 0; i < pad; i++ {
		p = append(p, byte(pad))
	}
	out := make([]byte, len(p))
	cipher.NewCBCEncrypter(block, cloudUploadAESIV).CryptBlocks(out, p)
	return out
}

func cloudUploadAESDecrypt(ct []byte) ([]byte, error) {
	if len(ct) < aes.BlockSize {
		return nil, fmt.Errorf("115 upload 响应密文过短")
	}
	ct = ct[:len(ct)&^0xF]
	block, err := aes.NewCipher(cloudUploadAESKey)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, cloudUploadAESIV).CryptBlocks(out, ct)
	if n := int(out[len(out)-1]); n > 0 && n <= aes.BlockSize && n <= len(out) {
		ok := true
		for _, b := range out[len(out)-n:] {
			if int(b) != n {
				ok = false
				break
			}
		}
		if ok {
			out = out[:len(out)-n]
		}
	}
	return out, nil
}

func cloudUploadLZ4BlockDecompress(src []byte) ([]byte, error) {
	dst := make([]byte, 0, 4096)
	i := 0
	for i < len(src) {
		token := int(src[i])
		i++
		lit := token >> 4
		if lit == 15 {
			for {
				if i >= len(src) {
					return nil, fmt.Errorf("lz4 lit len eof")
				}
				b := int(src[i])
				i++
				lit += b
				if b != 255 {
					break
				}
			}
		}
		if i+lit > len(src) {
			return nil, fmt.Errorf("lz4 lit overflow")
		}
		if len(dst)+lit > cloudUploadMaxDecompressBytes {
			return nil, fmt.Errorf("lz4 decompressed too large")
		}
		dst = append(dst, src[i:i+lit]...)
		i += lit
		if i >= len(src) {
			break
		}
		if i+2 > len(src) {
			return nil, fmt.Errorf("lz4 offset eof")
		}
		off := int(src[i]) | int(src[i+1])<<8
		i += 2
		if off == 0 || off > len(dst) {
			return nil, fmt.Errorf("lz4 bad offset")
		}
		ml := token & 0x0F
		if ml == 15 {
			for {
				if i >= len(src) {
					return nil, fmt.Errorf("lz4 match len eof")
				}
				b := int(src[i])
				i++
				ml += b
				if b != 255 {
					break
				}
			}
		}
		ml += 4
		if len(dst)+ml > cloudUploadMaxDecompressBytes {
			return nil, fmt.Errorf("lz4 decompressed too large")
		}
		matchPos := len(dst) - off
		for j := 0; j < ml; j++ {
			dst = append(dst, dst[matchPos+j])
		}
	}
	return dst, nil
}

func cloudUploadLZ4Decompress(src []byte) ([]byte, error) {
	var out []byte
	for len(src) > 2 {
		n := int(binary.LittleEndian.Uint16(src[:2]))
		if n == 0 {
			break
		}
		if n+2 > len(src) {
			return nil, fmt.Errorf("lz4 block overflow")
		}
		b, err := cloudUploadLZ4BlockDecompress(src[2 : n+2])
		if err != nil {
			return nil, err
		}
		if len(out)+len(b) > cloudUploadMaxDecompressBytes {
			return nil, fmt.Errorf("lz4 decompressed too large")
		}
		out = append(out, b...)
		src = src[n+2:]
	}
	return out, nil
}

// cloudUploadDecryptResponse: p115cipher ecdh_aes_decrypt = AES-CBC then LZ4 blocks.
func cloudUploadDecryptResponse(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return trimmed, nil
	}
	dec, err := cloudUploadAESDecrypt(raw)
	if err != nil {
		return nil, err
	}
	return cloudUploadLZ4Decompress(dec)
}

// cloudUploadEncodeToken mirrors p115cipher ecdh_encode_token.
func cloudUploadEncodeToken(t int64) string {
	b := make([]byte, 0, 50)
	b = append(b, cloudUploadPubKey[:15]...)
	b = append(b, 0x00, 's', 0x00, 0x00, 0x00)
	var ts [4]byte
	binary.LittleEndian.PutUint32(ts[:], uint32(t))
	b = append(b, ts[:]...)
	b = append(b, cloudUploadPubKey[15:]...)
	b = append(b, 0x00, 0x01, 0x00, 0x00, 0x00)
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(append(append([]byte{}, cloudUploadCRCSalt...), b...)))
	b = append(b, crc[:]...)
	return base64.StdEncoding.EncodeToString(b)
}

// cloudUploadBuildInitBody mirrors p115cipher make_upload_payload.
func cloudUploadBuildInitBody(payload map[string]string) (string, []byte) {
	payload["t"] = strconv.FormatInt(time.Now().Unix(), 10)
	h := sha1.New()
	h.Write([]byte(payload["userkey"]))
	s0 := sha1.Sum([]byte(payload["userid"] + payload["fileid"] + payload["target"] + "0"))
	h.Write([]byte(hex.EncodeToString(s0[:])))
	h.Write([]byte("000000"))
	payload["sig"] = strings.ToUpper(hex.EncodeToString(h.Sum(nil)))

	m := md5.New()
	m.Write(cloudUploadMD5Salt)
	m.Write([]byte(payload["fileid"] + payload["filesize"] + payload["sign_key"] + payload["sign_val"] + payload["userid"] + payload["t"]))
	md5uid := md5.Sum([]byte(payload["userid"]))
	m.Write([]byte(hex.EncodeToString(md5uid[:])))
	m.Write([]byte(payload["appversion"]))
	payload["token"] = hex.EncodeToString(m.Sum(nil))

	keys := make([]string, 0, len(payload))
	for k, v := range payload {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(url.QueryEscape(k))
		sb.WriteByte('=')
		sb.WriteString(url.QueryEscape(payload[k]))
	}
	return cloudUploadEncodeToken(parseInt64(payload["t"])), cloudUploadAESEncrypt([]byte(sb.String()))
}

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func cloudUploadRangeSHA1(localPath, signCheck string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(signCheck), "-", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("115 sign_check 格式无效: %q", signCheck)
	}
	start, e1 := strconv.ParseInt(parts[0], 10, 64)
	end, e2 := strconv.ParseInt(parts[1], 10, 64)
	if e1 != nil || e2 != nil || start < 0 || end < start {
		return "", fmt.Errorf("115 sign_check 范围无效: %q", signCheck)
	}
	return CalcRangeSHA1(localPath, start, end)
}

type cookieUploadInitResp struct {
	Status     flexInt64          `json:"status"`
	StatusCode flexInt64          `json:"statuscode"`
	StatusMsg  string             `json:"statusmsg"`
	FileID     flexString         `json:"file_id"`
	PickCode   string             `json:"pick_code"`
	Pickcode   string             `json:"pickcode"`
	Bucket     string             `json:"bucket"`
	Object     string             `json:"object"`
	SignKey    string             `json:"sign_key"`
	SignCheck  string             `json:"sign_check"`
	Callback   uploadCallbackMeta `json:"callback"`
}

func (c *Client) cookieUploadInitOnce(ctx context.Context, ck *CookieCredential, payload map[string]string) (*uploadInitData, error) {
	kec, body := cloudUploadBuildInitBody(payload)
	u := c.cookieUploadInitEndpoint() + "?k_ec=" + url.QueryEscape(kec)
	raw, err := c.doCookieAPIRequest(ctx, ck, http.MethodPost, u, "application/x-www-form-urlencoded", body, cloudUploadAndroidUA)
	if err != nil {
		return nil, err
	}
	plain, err := cloudUploadDecryptResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("115 Cookie initupload 响应解密失败: %w", err)
	}
	var r cookieUploadInitResp
	if err := json.Unmarshal(plain, &r); err != nil {
		return nil, fmt.Errorf("115 Cookie initupload 响应非 JSON: %w", err)
	}
	d := &uploadInitData{
		Status:       r.Status,
		Code:         r.StatusCode,
		FileID:       r.FileID,
		PickCode:     strings.TrimSpace(firstNonEmptyTip(r.PickCode, r.Pickcode)),
		Bucket:       r.Bucket,
		Object:       r.Object,
		Callback:     r.Callback,
		SignKey:      r.SignKey,
		SignCheck:    r.SignCheck,
		CookieUpload: true,
	}
	if r.Status != 1 && r.Status != 2 && r.Status != 7 {
		codeStr := strconv.FormatInt(int64(r.StatusCode), 10)
		c.note115Risk911(ctx, codeStr, r.StatusMsg)
		if isCookieAuthExpiredCode(codeStr, r.StatusMsg) {
			c.RecordCookieAuthExpired(ctx, codeStr, r.StatusMsg)
			return nil, fmt.Errorf("%w (status=%d statuscode=%d msg=%s)", ErrCookieAuthExpired, int64(r.Status), int64(r.StatusCode), r.StatusMsg)
		}
		if isCookieRateLimitCode(codeStr, r.StatusMsg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, fmt.Errorf("%w (status=%d statuscode=%d msg=%s)", ErrCloudGuardTripped, int64(r.Status), int64(r.StatusCode), r.StatusMsg)
		}
		return nil, fmt.Errorf("115 Cookie initupload 失败 status=%d: %s", int64(r.Status), r.StatusMsg)
	}
	c.RecordCookieAuthSuccess()
	return d, nil
}

func (c *Client) negotiateCookieUploadSession(ctx context.Context, localPath, targetName string, fileSize int64, targetParam, fileSHA1 string) (*uploadInitData, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, c.cookieChannelUnavailableErr()
	}
	uid, ukey, err := c.cookieUploadUserInfo(ctx, ck)
	if err != nil {
		return nil, err
	}
	payload := map[string]string{
		"fileid":     strings.ToUpper(fileSHA1),
		"filename":   targetName,
		"filesize":   strconv.FormatInt(fileSize, 10),
		"target":     targetParam,
		"sign_key":   "",
		"sign_val":   "",
		"topupload":  "true",
		"appversion": cloudUploadAppVersion,
		"userid":     uid,
		"userkey":    ukey,
	}
	d, err := c.cookieUploadInitOnce(ctx, ck, payload)
	if err != nil {
		return nil, err
	}
	if d.Status == 7 {
		signVal, err := cloudUploadRangeSHA1(localPath, d.SignCheck)
		if err != nil {
			return nil, err
		}
		payload["sign_key"] = d.SignKey
		payload["sign_val"] = signVal
		d, err = c.cookieUploadInitOnce(ctx, ck, payload)
		if err != nil {
			return nil, err
		}
	}
	return d, nil
}
