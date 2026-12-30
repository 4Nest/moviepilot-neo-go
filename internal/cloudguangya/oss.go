package cloudguangya

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ossCredentials 表示光鸭上传令牌返回的阿里云 OSS STS 临时凭证。
type ossCredentials struct {
	Endpoint        string
	Bucket          string
	ObjectKey       string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
}

type ossPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type ossError struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *ossError) Error() string {
	return fmt.Sprintf("oss error status=%d code=%s message=%s", e.Status, e.Code, e.Message)
}

// ossClient 是纯 Go 标准库实现的轻量阿里云 OSS V1 HMAC-SHA1 客户端（零第三方 SDK）。
type ossClient struct {
	cred       ossCredentials
	httpClient *http.Client
	usePath    bool
	baseScheme string
	baseHost   string
}

func noRedirectCheck(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func cloneNoRedirectHTTPClient(hc *http.Client, defaultTimeout time.Duration) *http.Client {
	if hc == nil {
		return &http.Client{
			Timeout:       defaultTimeout,
			CheckRedirect: noRedirectCheck,
		}
	}
	cp := *hc
	cp.CheckRedirect = noRedirectCheck
	return &cp
}

func isValidOSSBucketName(bucket string) bool {
	b := strings.TrimSpace(bucket)
	if b == "" || strings.ContainsAny(b, " \t\r\n/\\@?#:") {
		return false
	}
	return true
}

func newOSSClient(cred ossCredentials, hc *http.Client, allowAnyHost bool) (*ossClient, error) {
	if !isValidOSSBucketName(cred.Bucket) {
		return nil, fmt.Errorf("无效的 OSS Bucket 名称: %q", cred.Bucket)
	}
	ep := normalizeOSSEndpoint(cred.Endpoint, cred.Bucket)
	u, err := url.Parse(ep)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("无效的 OSS 端点地址: %q", cred.Endpoint)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	hostOnly := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	isLoopback := hostOnly == "localhost" || hostOnly == "127.0.0.1" || hostOnly == "::1" || net.ParseIP(hostOnly) != nil
	if !allowAnyHost {
		if scheme != "https" {
			return nil, fmt.Errorf("拒绝非 HTTPS 的 OSS 上传端点: %s", scheme)
		}
		if !isAllowedOSSHost(hostOnly) {
			return nil, fmt.Errorf("OSS 上传域名不在安全白名单中: %s", hostOnly)
		}
		// 同步校验最终实际发起请求的 virtual-host 域名（<bucket>.<host>），防 Bucket 注入绕过白名单
		if !isLoopback {
			effectiveHost := strings.ToLower(strings.TrimSpace(cred.Bucket)) + "." + hostOnly
			if !isAllowedOSSHost(effectiveHost) {
				return nil, fmt.Errorf("OSS 上传目标域名不在安全白名单中: %s", effectiveHost)
			}
		}
	}
	// 强制禁止 OSS 上传客户端跟随重定向，封堵跨源 302 泄露 x-oss-security-token 与绕过白名单
	hc = cloneNoRedirectHTTPClient(hc, 10*time.Minute)
	return &ossClient{
		cred:       cred,
		httpClient: hc,
		usePath:    isLoopback,
		baseScheme: scheme,
		baseHost:   u.Host,
	}, nil
}

func isAllowedOSSHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || strings.ContainsAny(h, " \t\r\n/\\@?#:") {
		return false
	}
	for _, root := range []string{
		"aliyuncs.com",
		"alicdn.com",
		"guangyapan.com",
		"guangyacdn.com",
		"xunlei.com",
		"sandai.net",
		"xycdn.com",
		"volces.com",
		"volccdn.com",
		"myqcloud.com",
		"myhuaweicloud.com",
	} {
		// 同时允许受信任根域本身（如剥离 <bucket>. 前缀后得到 guangyapan.com）及其合法子域
		if h == root || strings.HasSuffix(h, "."+root) {
			return true
		}
	}
	return false
}

func normalizeOSSEndpoint(endpoint, bucket string) string {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return ""
	}
	if !strings.HasPrefix(ep, "http://") && !strings.HasPrefix(ep, "https://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return ep
	}
	host := u.Host
	if prefix := strings.TrimSpace(bucket); prefix != "" && strings.HasPrefix(strings.ToLower(host), strings.ToLower(prefix)+".") {
		if stripped := host[len(prefix)+1:]; stripped != "" {
			host = stripped
		}
	}
	u.Host = host
	return u.String()
}

func (c *ossClient) buildURL(objectKey, rawQuery string) string {
	cleanKey := strings.TrimLeft(objectKey, "/")
	escapedKey := escapeOSSKey(cleanKey)
	var u string
	if c.usePath {
		u = fmt.Sprintf("%s://%s/%s/%s", c.baseScheme, c.baseHost, c.cred.Bucket, escapedKey)
	} else {
		u = fmt.Sprintf("%s://%s.%s/%s", c.baseScheme, c.cred.Bucket, c.baseHost, escapedKey)
	}
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	return u
}

func escapeOSSKey(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func (c *ossClient) signRequest(req *http.Request, objectKey string, subResources []string) {
	dateStr := time.Now().UTC().Format(http.TimeFormat)
	req.Header.Set("Date", dateStr)
	if c.cred.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", c.cred.SecurityToken)
	}

	contentMD5 := req.Header.Get("Content-MD5")
	contentType := req.Header.Get("Content-Type")

	// CanonicalizedOSSHeaders
	var ossKeys []string
	lowerMap := make(map[string][]string)
	for k, vals := range req.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.HasPrefix(lk, "x-oss-") {
			if _, exists := lowerMap[lk]; !exists {
				ossKeys = append(ossKeys, lk)
			}
			lowerMap[lk] = append(lowerMap[lk], vals...)
		}
	}
	sort.Strings(ossKeys)
	var canonHeaders strings.Builder
	for _, lk := range ossKeys {
		canonHeaders.WriteString(lk)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.Join(lowerMap[lk], ","))
		canonHeaders.WriteByte('\n')
	}

	// CanonicalizedResource
	cleanKey := strings.TrimLeft(objectKey, "/")
	canonRes := fmt.Sprintf("/%s/%s", c.cred.Bucket, cleanKey)
	if len(subResources) > 0 {
		sort.Strings(subResources)
		canonRes += "?" + strings.Join(subResources, "&")
	}

	stringToSign := strings.Join([]string{
		req.Method,
		contentMD5,
		contentType,
		dateStr,
		canonHeaders.String() + canonRes,
	}, "\n")

	mac := hmac.New(sha1.New, []byte(c.cred.AccessKeySecret))
	_, _ = mac.Write([]byte(stringToSign))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	req.Header.Set("Authorization", fmt.Sprintf("OSS %s:%s", c.cred.AccessKeyID, sig))
}

func parseOSSError(status int, body []byte) error {
	oe := &ossError{Status: status}
	_ = xml.Unmarshal(body, oe)
	if oe.Code == "" && oe.Message == "" {
		oe.Message = strings.TrimSpace(string(body))
	}
	return oe
}

func (c *ossClient) putEmptyObject(ctx context.Context, objectKey string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.buildURL(objectKey, ""), bytes.NewReader(nil))
	if err != nil {
		return err
	}
	req.ContentLength = 0
	req.Header.Set("Content-Type", "application/octet-stream")
	c.signRequest(req, objectKey, nil)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return parseOSSError(resp.StatusCode, b)
	}
	return nil
}

func (c *ossClient) initiateMultipart(ctx context.Context, objectKey string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.buildURL(objectKey, "uploads"), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	c.signRequest(req, objectKey, []string{"uploads"})
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", parseOSSError(resp.StatusCode, body)
	}
	var out struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析 OSS InitiateMultipart 响应失败: %w", err)
	}
	if strings.TrimSpace(out.UploadID) == "" {
		return "", errors.New("OSS InitiateMultipart 返回空 UploadId")
	}
	return strings.TrimSpace(out.UploadID), nil
}

func (c *ossClient) uploadPart(ctx context.Context, objectKey, uploadID string, partNumber int, body io.Reader, size int64) (ossPart, error) {
	q := fmt.Sprintf("partNumber=%d&uploadId=%s", partNumber, url.QueryEscape(uploadID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.buildURL(objectKey, q), body)
	if err != nil {
		return ossPart{}, err
	}
	req.ContentLength = size
	c.signRequest(req, objectKey, []string{
		"partNumber=" + strconv.Itoa(partNumber),
		"uploadId=" + uploadID,
	})
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ossPart{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return ossPart{}, parseOSSError(resp.StatusCode, b)
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		return ossPart{}, fmt.Errorf("OSS 分片 %d 响应缺少 ETag", partNumber)
	}
	return ossPart{PartNumber: partNumber, ETag: etag}, nil
}

func (c *ossClient) completeMultipart(ctx context.Context, objectKey, uploadID string, parts []ossPart) error {
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNumber < parts[j].PartNumber })
	type completePayload struct {
		XMLName xml.Name  `xml:"CompleteMultipartUpload"`
		Parts   []ossPart `xml:"Part"`
	}
	rawXML, err := xml.Marshal(completePayload{Parts: parts})
	if err != nil {
		return err
	}
	q := "uploadId=" + url.QueryEscape(uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.buildURL(objectKey, q), bytes.NewReader(rawXML))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(rawXML))
	req.Header.Set("Content-Type", "application/xml")
	c.signRequest(req, objectKey, []string{"uploadId=" + uploadID})
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return fmt.Errorf("读取 OSS CompleteMultipartUpload 响应失败: %w", rerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseOSSError(resp.StatusCode, body)
	}
	// 阿里云 OSS CompleteMultipartUpload 可能返回 HTTP 200 + <Error> XML，必须校验根元素为 CompleteMultipartUploadResult
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return errors.New("OSS CompleteMultipartUpload 返回空响应体")
	}
	var root struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(trimmed, &root); err != nil {
		return fmt.Errorf("解析 OSS CompleteMultipartUpload 响应 XML 失败: %w", err)
	}
	if strings.EqualFold(root.XMLName.Local, "Error") {
		return parseOSSError(resp.StatusCode, trimmed)
	}
	if root.XMLName.Local != "CompleteMultipartUploadResult" {
		return fmt.Errorf("OSS CompleteMultipartUpload 返回非预期 XML 根元素 <%s>: %s", root.XMLName.Local, truncateResp(trimmed))
	}
	return nil
}

func (c *ossClient) abortMultipart(ctx context.Context, objectKey, uploadID string) {
	q := "uploadId=" + url.QueryEscape(uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.buildURL(objectKey, q), nil)
	if err != nil {
		return
	}
	c.signRequest(req, objectKey, []string{"uploadId=" + uploadID})
	resp, err := c.httpClient.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}
