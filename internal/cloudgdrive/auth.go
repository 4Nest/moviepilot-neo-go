package cloudgdrive

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
)

type saTokenState struct {
	accessToken     string
	lastToken       string
	expiresAt       time.Time
	usedAfterRotate bool // 标记该 SA 是否在切入当前游标后实际对外签发过 Token，防并发 403 级联误杀健康 SA
	cooldownUntil   time.Time
	lastErr         string
}

// BuildAuthURL 构造 Google OAuth 2.0 授权链接（offline + consent 确保返回 refresh_token）。
func BuildAuthURL(clientID, redirectURI, state string) (string, error) {
	cid := strings.TrimSpace(clientID)
	redir := strings.TrimSpace(redirectURI)
	if cid == "" {
		return "", errors.New("Google OAuth Client ID 不能为空")
	}
	if redir == "" {
		return "", errors.New("Google OAuth Redirect URI 不能为空")
	}
	q := url.Values{}
	q.Set("client_id", cid)
	q.Set("redirect_uri", redir)
	q.Set("response_type", "code")
	q.Set("scope", DefaultDriveScope)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("include_granted_scopes", "true")
	if st := strings.TrimSpace(state); st != "" {
		q.Set("state", st)
	}
	return DefaultAuthURL + "?" + q.Encode(), nil
}

// ParseServiceAccountsJSON 解析单个 SA JSON、SA JSON 数组或拼接多段 JSON 对象，严格验证邮箱与 RSA 私钥。
func ParseServiceAccountsJSON(raw string) ([]ServiceAccountKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("Service Account JSON 不能为空")
	}
	var keys []ServiceAccountKey
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &keys); err != nil {
			return nil, fmt.Errorf("解析 Service Account JSON 数组失败: %w", err)
		}
	} else {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		for {
			var k ServiceAccountKey
			err := dec.Decode(&k)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("解析 Service Account JSON 失败: %w", err)
			}
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("未解析到有效的 Service Account 密钥")
	}
	seen := make(map[string]struct{}, len(keys))
	valid := make([]ServiceAccountKey, 0, len(keys))
	for i, k := range keys {
		email := strings.TrimSpace(k.ClientEmail)
		pk := strings.TrimSpace(k.PrivateKey)
		if email == "" || !strings.Contains(email, "@") {
			return nil, fmt.Errorf("第 %d 个 Service Account 缺少有效的 client_email", i+1)
		}
		if pk == "" {
			return nil, fmt.Errorf("第 %d 个 Service Account (%s) 缺少 private_key", i+1, MaskEmail(email))
		}
		if _, err := parseRSAPrivateKeyPEM(pk); err != nil {
			return nil, fmt.Errorf("第 %d 个 Service Account (%s) 私钥无效: %w", i+1, MaskEmail(email), err)
		}
		dedupKey := strings.ToLower(email) + "|" + strings.TrimSpace(k.PrivateKeyID)
		if _, dup := seen[dedupKey]; dup {
			continue
		}
		seen[dedupKey] = struct{}{}
		k.ClientEmail = email
		k.PrivateKey = pk
		if strings.TrimSpace(k.TokenURI) == "" {
			k.TokenURI = DefaultTokenURL
		}
		valid = append(valid, k)
	}
	if len(valid) == 0 {
		return nil, errors.New("未找到有效的 Service Account 密钥")
	}
	return valid, nil
}

func parseRSAPrivateKeyPEM(pemStr string) (*rsa.PrivateKey, error) {
	// 兼容前端或环境变量粘贴时带字面量 \n 的私钥文本
	normalized := strings.ReplaceAll(strings.TrimSpace(pemStr), `\n`, "\n")
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, errors.New("PEM 格式解析失败")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rsaKey, ok := key.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
		return nil, errors.New("私钥不是 RSA 密钥类型")
	}
	if rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rsaKey, nil
	}
	return nil, errors.New("无法解析 RSA 私钥（支持 PKCS#8 或 PKCS#1 PEM）")
}

func signServiceAccountJWT(sa ServiceAccountKey, tokenURI string, now time.Time) (string, error) {
	privKey, err := parseRSAPrivateKeyPEM(sa.PrivateKey)
	if err != nil {
		return "", err
	}
	header := map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	}
	if kid := strings.TrimSpace(sa.PrivateKeyID); kid != "" {
		header["kid"] = kid
	}
	claims := map[string]any{
		"iss":   sa.ClientEmail,
		"scope": DefaultDriveScope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(55 * time.Minute).Unix(),
	}
	hdrJSON, _ := json.Marshal(header)
	clmJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(clmJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("签发 Service Account JWT 失败: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

type oauthTokenResp struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// ExchangeAuthCode 使用 OAuth 2.0 授权码换取 refresh_token 与 access_token。
func (c *Client) ExchangeAuthCode(ctx context.Context, clientID, clientSecret, code, redirectURI string) (accessToken, refreshToken string, expiresAt int64, err error) {
	cid := strings.TrimSpace(clientID)
	csec := strings.TrimSpace(clientSecret)
	authCode := strings.TrimSpace(code)
	redir := strings.TrimSpace(redirectURI)
	if cid == "" || csec == "" || authCode == "" {
		return "", "", 0, errors.New("client_id、client_secret 与授权码均不能为空")
	}
	tokenURL := c.tokenURL
	if err := ValidateTrustedGoogleURL(tokenURL, c.allowAnyHost); err != nil {
		return "", "", 0, err
	}
	cred := c.SnapshotCredential()
	hc, err := c.httpClientFor(ctx, cred, 20*time.Second, true)
	if err != nil {
		return "", "", 0, err
	}
	form := url.Values{}
	form.Set("client_id", cid)
	form.Set("client_secret", csec)
	form.Set("code", authCode)
	form.Set("grant_type", "authorization_code")
	if redir != "" {
		form.Set("redirect_uri", redir)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", 0, fmt.Errorf("请求 Google OAuth 换取令牌失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	var parsed oauthTokenResp
	_ = json.Unmarshal(body, &parsed)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(parsed.AccessToken) == "" {
		msg := strings.TrimSpace(parsed.ErrorDescription)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error)
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return "", "", 0, fmt.Errorf("Google OAuth 换取令牌失败: %s", msg)
	}
	expSec := parsed.ExpiresIn
	if expSec <= 0 {
		expSec = 3600
	}
	return strings.TrimSpace(parsed.AccessToken), strings.TrimSpace(parsed.RefreshToken), c.now().Add(time.Duration(expSec) * time.Second).Unix(), nil
}

// ExchangeAuthCodeWithCred 使用草稿凭据（含草稿代理配置）换取 OAuth2 Token 并探测账号信息，不污染运行态客户端。
func (c *Client) ExchangeAuthCodeWithCred(ctx context.Context, draft Credential, code, redirectURI string) (Credential, error) {
	probe := NewClient(Config{
		APIBaseURL:          c.apiBaseURL,
		UploadBaseURL:       c.uploadBaseURL,
		TokenURL:            c.tokenURL,
		AllowAnyHost:        c.allowAnyHost,
		APIQPS:              -1,
		UploadQPS:           -1,
		GlobalProxyProvider: c.globalProxyProvider,
		HTTPClient:          c.injectedHTTP,
		Clock:               c.clock,
	})
	probe.SyncCredential(draft)
	at, rt, exp, err := probe.ExchangeAuthCode(ctx, draft.ClientID, draft.ClientSecret, code, redirectURI)
	if err != nil {
		return Credential{}, err
	}
	res := draft.Clone()
	res.AuthMode = AuthModeOAuth2
	res.AccessToken = at
	if rt != "" {
		res.RefreshToken = rt
	}
	res.TokenExpiry = exp
	res.UpdatedAt = c.now().UTC().Format(time.RFC3339)
	probe.SyncCredential(res)
	if info, qerr := probe.Quota(ctx); qerr == nil && info != nil {
		if info.UserEmail != "" {
			res.UserEmail = info.UserEmail
		}
		if info.UserDisplayName != "" {
			res.UserDisplayName = info.UserDisplayName
		}
	}
	return res, nil
}

// TestConnection 使用当前配置或隔离草稿凭据探测 Google Drive 连通性与容量，绝不污染运行态正式客户端状态。
func (c *Client) TestConnection(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	if override == nil {
		return c.Quota(ctx)
	}
	probe := NewClient(Config{
		APIBaseURL:          c.apiBaseURL,
		UploadBaseURL:       c.uploadBaseURL,
		TokenURL:            c.tokenURL,
		AllowAnyHost:        c.allowAnyHost,
		APIQPS:              -1,
		UploadQPS:           -1,
		GlobalProxyProvider: c.globalProxyProvider,
		HTTPClient:          c.injectedHTTP,
		Clock:               c.clock,
	})
	probe.SyncCredential(override.Clone())
	return probe.Quota(ctx)
}

// acquireAccessToken 返回当前有效 Bearer Token、对应凭据代际与 SA 池索引（OAuth 模式 saIdx=-1）。
func (c *Client) acquireAccessToken(ctx context.Context, forceRefresh bool) (token string, cred Credential, credGen uint64, saIdx int, err error) {
	c.credMu.RLock()
	cred = c.cred.Clone()
	credGen = c.credGen.Load()
	c.credMu.RUnlock()

	if !cred.HasAuth() {
		return "", cred, credGen, -1, ErrNotConfigured
	}

	if cred.NormalizedAuthMode() == AuthModeServiceAccount {
		tok, idx, serr := c.acquireServiceAccountToken(ctx, cred, credGen, forceRefresh)
		return tok, cred, credGen, idx, serr
	}

	now := c.now()
	if !forceRefresh && strings.TrimSpace(cred.AccessToken) != "" {
		if cred.TokenExpiry <= 0 || time.Unix(cred.TokenExpiry, 0).After(now.Add(tokenRefreshLeadTime)) {
			return strings.TrimSpace(cred.AccessToken), cred, credGen, -1, nil
		}
	}
	if strings.TrimSpace(cred.RefreshToken) == "" {
		if strings.TrimSpace(cred.AccessToken) != "" {
			return strings.TrimSpace(cred.AccessToken), cred, credGen, -1, nil
		}
		return "", cred, credGen, -1, ErrAuthExpired
	}

	tok, rerr := c.refreshOAuthTokenForGen(ctx, cred, credGen, forceRefresh)
	if rerr != nil {
		return "", cred, credGen, -1, rerr
	}
	return tok, cred, credGen, -1, nil
}

func (c *Client) refreshOAuthTokenForGen(ctx context.Context, cred Credential, expectedGen uint64, force bool) (string, error) {
	sfKey := fmt.Sprintf("oauth:%d:%v", expectedGen, force)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.tokenSF, sfKey, 25*time.Second, func(sfCtx context.Context) (any, error) {
		if !force {
			cur := c.SnapshotCredential()
			if c.credGen.Load() == expectedGen && strings.TrimSpace(cur.AccessToken) != "" &&
				cur.TokenExpiry > 0 && time.Unix(cur.TokenExpiry, 0).After(c.now().Add(tokenRefreshLeadTime)) {
				return strings.TrimSpace(cur.AccessToken), nil
			}
		}
		tokenURL := c.tokenURL
		if err := ValidateTrustedGoogleURL(tokenURL, c.allowAnyHost); err != nil {
			return "", err
		}
		hc, err := c.httpClientFor(sfCtx, cred, 20*time.Second, true)
		if err != nil {
			return "", err
		}
		form := url.Values{}
		form.Set("client_id", strings.TrimSpace(cred.ClientID))
		form.Set("client_secret", strings.TrimSpace(cred.ClientSecret))
		form.Set("refresh_token", strings.TrimSpace(cred.RefreshToken))
		form.Set("grant_type", "refresh_token")

		req, err := http.NewRequestWithContext(sfCtx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := hc.Do(req)
		if err != nil {
			return "", fmt.Errorf("刷新 Google OAuth 访问令牌失败: %w", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		var parsed oauthTokenResp
		_ = json.Unmarshal(body, &parsed)
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(parsed.AccessToken) == "" {
			if strings.EqualFold(parsed.Error, "invalid_grant") || resp.StatusCode == http.StatusUnauthorized {
				return "", fmt.Errorf("%w: %s", ErrAuthExpired, strings.TrimSpace(parsed.ErrorDescription))
			}
			msg := strings.TrimSpace(parsed.ErrorDescription)
			if msg == "" {
				msg = strings.TrimSpace(parsed.Error)
			}
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return "", fmt.Errorf("刷新 Google OAuth 访问令牌失败: %s", msg)
		}
		expSec := parsed.ExpiresIn
		if expSec <= 0 {
			expSec = 3600
		}
		newAccess := strings.TrimSpace(parsed.AccessToken)
		newExpiry := c.now().Add(time.Duration(expSec) * time.Second).Unix()

		var persistCred *Credential
		c.credMu.Lock()
		if c.credGen.Load() != expectedGen {
			c.credMu.Unlock()
			return "", ErrAuthExpired
		}
		c.cred.AccessToken = newAccess
		c.cred.TokenExpiry = newExpiry
		if rt := strings.TrimSpace(parsed.RefreshToken); rt != "" {
			c.cred.RefreshToken = rt
		}
		cp := c.cred.Clone()
		persistCred = &cp
		c.credMu.Unlock()

		if persistCred != nil && c.onTokenRefreshed != nil {
			c.persistMu.Lock()
			if c.credGen.Load() == expectedGen {
				c.onTokenRefreshed(*persistCred)
			}
			c.persistMu.Unlock()
		}
		if c.credGen.Load() != expectedGen {
			return "", ErrAuthExpired
		}
		return newAccess, nil
	})
	if err != nil {
		return "", err
	}
	if c.credGen.Load() != expectedGen {
		return "", ErrAuthExpired
	}
	return val.(string), nil
}

func (c *Client) selectHealthySAIndex(expectedGen uint64, n int, now time.Time) (int, bool, bool) {
	if n <= 0 {
		return -1, false, false
	}
	c.saMu.Lock()
	defer c.saMu.Unlock()
	if c.credGen.Load() != expectedGen {
		return -1, false, true
	}
	if c.saGen != expectedGen || len(c.saStates) != n {
		c.saStates = make([]saTokenState, n)
		c.saCursor = 0
		c.saGen = expectedGen
	}
	start := c.saCursor % n
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		st := c.saStates[idx]
		if st.cooldownUntil.IsZero() || !now.Before(st.cooldownUntil) {
			c.saCursor = idx
			return idx, true, false
		}
	}
	return -1, false, false
}

func (c *Client) acquireServiceAccountToken(ctx context.Context, cred Credential, expectedGen uint64, force bool) (string, int, error) {
	n := len(cred.ServiceAccounts)
	if n == 0 {
		return "", -1, ErrNotConfigured
	}
	now := c.now()
	idx, ok, genChanged := c.selectHealthySAIndex(expectedGen, n, now)
	if genChanged {
		return "", -1, ErrAuthExpired
	}
	if !ok {
		return "", -1, ErrAllServiceAccountsExhausted
	}
	if !force {
		c.saMu.Lock()
		if c.credGen.Load() != expectedGen {
			c.saMu.Unlock()
			return "", -1, ErrAuthExpired
		}
		if c.saGen == expectedGen && len(c.saStates) == n && c.saStates[idx].accessToken != "" && c.saStates[idx].expiresAt.After(now.Add(tokenRefreshLeadTime)) {
			tok := c.saStates[idx].accessToken
			c.saStates[idx].usedAfterRotate = true
			c.saMu.Unlock()
			return tok, idx, nil
		}
		c.saMu.Unlock()
	}

	sfKey := fmt.Sprintf("sa:%d:%d:%v", expectedGen, idx, force)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.tokenSF, sfKey, 25*time.Second, func(sfCtx context.Context) (any, error) {
		if c.credGen.Load() != expectedGen {
			return "", ErrAuthExpired
		}
		sa := cred.ServiceAccounts[idx]
		tokenURI := strings.TrimSpace(sa.TokenURI)
		if tokenURI == "" || c.tokenURL != DefaultTokenURL {
			tokenURI = c.tokenURL
		}
		if err := ValidateTrustedGoogleURL(tokenURI, c.allowAnyHost); err != nil {
			return "", err
		}
		assertion, err := signServiceAccountJWT(sa, tokenURI, c.now())
		if err != nil {
			return "", err
		}
		hc, err := c.httpClientFor(sfCtx, cred, 20*time.Second, true)
		if err != nil {
			return "", err
		}
		form := url.Values{}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", assertion)
		req, err := http.NewRequestWithContext(sfCtx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := hc.Do(req)
		if err != nil {
			return "", fmt.Errorf("Service Account (%s) 签发访问令牌失败: %w", MaskEmail(sa.ClientEmail), err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		var parsed oauthTokenResp
		_ = json.Unmarshal(body, &parsed)
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(parsed.AccessToken) == "" {
			msg := strings.TrimSpace(parsed.ErrorDescription)
			if msg == "" {
				msg = strings.TrimSpace(parsed.Error)
			}
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return "", fmt.Errorf("%w: SA(%s) %s", ErrAuthExpired, MaskEmail(sa.ClientEmail), msg)
		}
		expSec := parsed.ExpiresIn
		if expSec <= 0 {
			expSec = 3600
		}
		tok := strings.TrimSpace(parsed.AccessToken)
		expAt := c.now().Add(time.Duration(expSec) * time.Second)
		c.saMu.Lock()
		if c.credGen.Load() != expectedGen {
			c.saMu.Unlock()
			return "", ErrAuthExpired
		}
		if c.saGen != expectedGen || len(c.saStates) != n {
			c.saStates = make([]saTokenState, n)
			c.saGen = expectedGen
		}
		c.saStates[idx].accessToken = tok
		c.saStates[idx].lastToken = tok
		c.saStates[idx].expiresAt = expAt
		c.saStates[idx].usedAfterRotate = true
		c.saStates[idx].lastErr = ""
		c.saMu.Unlock()
		return tok, nil
	})
	if err != nil {
		return "", idx, err
	}
	if c.credGen.Load() != expectedGen {
		return "", idx, ErrAuthExpired
	}
	return val.(string), idx, nil
}

// markSACooldownAndRotate 在当前 SA 触发每日 750GB 上传或下载限额 403 时标记冷却并切换到池中下一个可用 SA。
// 单 SA 场景（n == 1）同样写入 cooldownUntil 进入冷却保护，仅返回 false 表示无其他备用 SA 可轮换（GD-07）。
func (c *Client) markSACooldownAndRotate(expectedGen uint64, saIdx int, reason string) bool {
	if saIdx < 0 || c.credGen.Load() != expectedGen {
		return false
	}
	cred := c.SnapshotCredential()
	n := len(cred.ServiceAccounts)
	if n <= 0 || saIdx >= n {
		return false
	}
	now := c.now()
	c.saMu.Lock()
	defer c.saMu.Unlock()
	if c.credGen.Load() != expectedGen {
		return false
	}
	if c.saGen != expectedGen || len(c.saStates) != n {
		c.saStates = make([]saTokenState, n)
		c.saGen = expectedGen
	}
	c.saStates[saIdx].cooldownUntil = now.Add(c.saCooldownDur)
	c.saStates[saIdx].lastErr = reason
	if c.saStates[saIdx].accessToken != "" {
		c.saStates[saIdx].lastToken = c.saStates[saIdx].accessToken
	}
	c.saStates[saIdx].accessToken = ""
	c.saStates[saIdx].expiresAt = time.Time{}
	c.saStates[saIdx].usedAfterRotate = false
	c.linkCache.Clear()

	if n <= 1 {
		return false
	}
	// 寻找下一个非冷却 SA
	for off := 1; off < n; off++ {
		next := (saIdx + off) % n
		if c.saStates[next].cooldownUntil.IsZero() || !now.Before(c.saStates[next].cooldownUntil) {
			c.saCursor = next
			c.saStates[next].usedAfterRotate = false
			return true
		}
	}
	return false
}

// PoolStatus 返回 SA 池健康摘要（总数、当前活跃数、冷却中数量）。
func (c *Client) PoolStatus() (total, available, cooling int) {
	if c == nil {
		return 0, 0, 0
	}
	cred := c.SnapshotCredential()
	if cred.NormalizedAuthMode() != AuthModeServiceAccount {
		return 0, 0, 0
	}
	total = len(cred.ServiceAccounts)
	if total == 0 {
		return 0, 0, 0
	}
	gen := c.credGen.Load()
	now := c.now()
	c.saMu.Lock()
	defer c.saMu.Unlock()
	for i := 0; i < total; i++ {
		if c.saGen == gen && i < len(c.saStates) && !c.saStates[i].cooldownUntil.IsZero() && now.Before(c.saStates[i].cooldownUntil) {
			cooling++
		} else {
			available++
		}
	}
	return total, available, cooling
}

// NotifyStreamUpstreamError 供 /redirect、MediaInfo 与 Neo-Warp 在流式代理首包前遇 401/403 时刷新凭据或轮换 SA 并提示重试。
func (c *Client) NotifyStreamUpstreamError(ctx context.Context, statusCode int) bool {
	return c.NotifyStreamUpstreamErrorForAuth(ctx, statusCode, "")
}

// NotifyStreamUpstreamErrorForAuth 在流式代理首包前遇 401/403 时基于引发错误的 Authorization 头归属或轮换因果序
// 安全刷新凭据 / 轮换 SA，防止并发 Range 请求同时 403 时级联误杀尚未使用的健康 SA（GD-17）。
func (c *Client) NotifyStreamUpstreamErrorForAuth(ctx context.Context, statusCode int, failedAuthHeader string) bool {
	if c == nil {
		return false
	}
	c.credMu.RLock()
	cred := c.cred.Clone()
	gen := c.credGen.Load()
	c.credMu.RUnlock()
	if !cred.HasAuth() {
		return false
	}
	if statusCode == http.StatusUnauthorized {
		c.linkCache.Clear()
		_, _, _, _, err := c.acquireAccessToken(ctx, true)
		return err == nil
	}
	if statusCode == http.StatusForbidden && cred.NormalizedAuthMode() == AuthModeServiceAccount {
		n := len(cred.ServiceAccounts)
		if n == 0 {
			return false
		}
		failedTok := strings.TrimSpace(failedAuthHeader)
		if strings.HasPrefix(strings.ToLower(failedTok), "bearer ") {
			failedTok = strings.TrimSpace(failedTok[7:])
		}
		now := c.now()
		c.saMu.Lock()
		if c.credGen.Load() != gen {
			c.saMu.Unlock()
			return true
		}
		if c.saGen != gen || len(c.saStates) != n {
			c.saStates = make([]saTokenState, n)
			c.saCursor = 0
			c.saGen = gen
		}
		hasAnyHealthy := func() bool {
			for i := 0; i < n; i++ {
				if c.saStates[i].cooldownUntil.IsZero() || !now.Before(c.saStates[i].cooldownUntil) {
					return true
				}
			}
			return false
		}
		// 若携带了引发 403 的 Token，优先按 Token 精确归属到对应 SA
		if failedTok != "" {
			ownerIdx := -1
			for i := 0; i < n; i++ {
				if c.saStates[i].accessToken == failedTok || c.saStates[i].lastToken == failedTok {
					ownerIdx = i
					break
				}
			}
			if ownerIdx >= 0 {
				st := c.saStates[ownerIdx]
				if !st.cooldownUntil.IsZero() && now.Before(st.cooldownUntil) {
					// 该 SA 已被其他并发协程标记冷却并轮换，绝不误杀当前健康 SA
					ok := hasAnyHealthy()
					c.saMu.Unlock()
					return ok
				}
				c.saMu.Unlock()
				return c.markSACooldownAndRotate(gen, ownerIdx, "stream_403_quota")
			}
			// Token 不在当前 SA 池状态中（例如切号/已轮换的陈旧 Token），不误杀当前健康 SA
			ok := hasAnyHealthy()
			c.saMu.Unlock()
			return ok
		}

		// 未携带 failedAuthHeader 时，按因果序守卫：仅当当前 cursor 对应 SA 在切入后实际签发过 Token 才允许冷却，
		// 否则说明当前 cursor 已被并发兄弟协程切换到新健康 SA，直接返回 true 触发重解析即可（GD-17）。
		curIdx := c.saCursor
		if curIdx < 0 || curIdx >= n {
			curIdx = 0
		}
		curState := c.saStates[curIdx]
		if !curState.cooldownUntil.IsZero() && now.Before(curState.cooldownUntil) {
			ok := hasAnyHealthy()
			c.saMu.Unlock()
			return ok
		}
		if !curState.usedAfterRotate {
			ok := hasAnyHealthy()
			c.saMu.Unlock()
			return ok
		}
		c.saMu.Unlock()
		return c.markSACooldownAndRotate(gen, curIdx, "stream_403_quota")
	}
	return false
}

func parseGoogleAPIError(statusCode int, body []byte) *APIError {
	apiErr := &APIError{
		StatusCode: statusCode,
		Message:    strings.TrimSpace(string(bytes.TrimSpace(body))),
	}
	var env struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Errors  []struct {
				Domain  string `json:"domain"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && (env.Error.Message != "" || len(env.Error.Errors) > 0) {
		apiErr.Message = strings.TrimSpace(env.Error.Message)
		if len(env.Error.Errors) > 0 {
			apiErr.Reason = strings.TrimSpace(env.Error.Errors[0].Reason)
			if apiErr.Message == "" {
				apiErr.Message = strings.TrimSpace(env.Error.Errors[0].Message)
			}
		}
	}
	if len(apiErr.Message) > 300 {
		apiErr.Message = apiErr.Message[:300]
	}
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(statusCode)
	}
	return apiErr
}
