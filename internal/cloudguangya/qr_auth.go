package cloudguangya

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type qrSessionState struct {
	pollMu     sync.Mutex // per-loginID 串行轮询互斥锁，防止并发重复消费同一 device_code
	loginID    string
	deviceCode string
	deviceID   string
	clientID   string
	expiresAt  time.Time
	interval   int
	status     string // waiting | confirmed | expired | cancelled | failed
	finalRes   *QRPollResult
}

func randomLoginID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("gy-%d", time.Now().UnixNano())
	}
	return "gy_" + hex.EncodeToString(b[:])
}

// StartQRLogin 发起光鸭云盘 OAuth2 Device Flow 扫码授权，返回短时会话 ID 与二维码 URL。
func (c *Client) StartQRLogin(ctx context.Context, customClientID string) (*QRSession, error) {
	if c == nil {
		return nil, errors.New("cloudguangya.Client 未初始化")
	}
	snap := c.SnapshotCredential()
	clientID := strings.TrimSpace(customClientID)
	if clientID == "" {
		clientID = snap.EffectiveClientID()
	}
	did := normalizeDeviceID(snap.DeviceID)
	if did == "" {
		did = randomDeviceID()
	}

	tempCred := Credential{
		ClientID: clientID,
		DeviceID: did,
	}

	var resp struct {
		DeviceCode              string `json:"device_code"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		VerificationURL         string `json:"verification_url"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		Error                   string `json:"error"`
		ErrorDescription        string `json:"error_description"`
	}
	status, rawResp, err := c.accountRequest(ctx, http.MethodPost, "/v1/auth/device/code", tempCred, map[string]any{
		"client_id": clientID,
		"scope":     "user",
	}, &resp)
	if err != nil {
		return nil, fmt.Errorf("发起光鸭扫码授权失败: %w", err)
	}
	qrURL := firstNonEmpty(resp.VerificationURIComplete, resp.VerificationURL)
	if status < 200 || status >= 300 || resp.Error != "" || strings.TrimSpace(resp.DeviceCode) == "" || qrURL == "" {
		msg := firstNonEmpty(resp.ErrorDescription, resp.Error, truncateResp(rawResp))
		return nil, fmt.Errorf("光鸭扫码二维码申请失败 (HTTP %d): %s", status, msg)
	}

	expiresIn := resp.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = int(defaultQRLifetime.Seconds())
	}
	interval := resp.Interval
	if interval < 2 {
		interval = 2
	}
	if interval > 10 {
		interval = 10
	}

	loginID := randomLoginID()
	now := time.Now()
	sess := &qrSessionState{
		loginID:    loginID,
		deviceCode: strings.TrimSpace(resp.DeviceCode),
		deviceID:   did,
		clientID:   clientID,
		expiresAt:  now.Add(time.Duration(expiresIn) * time.Second),
		interval:   interval,
		status:     "waiting",
	}

	c.qrMu.Lock()
	// 顺手清理过期会话防内存累积
	for k, s := range c.qrSessions {
		if now.After(s.expiresAt.Add(2 * time.Minute)) {
			delete(c.qrSessions, k)
		}
	}
	c.qrSessions[loginID] = sess
	c.qrMu.Unlock()

	return &QRSession{
		LoginID:   loginID,
		QRURL:     qrURL,
		ExpiresIn: expiresIn,
		Interval:  interval,
	}, nil
}

// CancelQRLogin 主动撤销未完成的扫码会话。
func (c *Client) CancelQRLogin(loginID string) {
	if c == nil || strings.TrimSpace(loginID) == "" {
		return
	}
	c.qrMu.Lock()
	if s, ok := c.qrSessions[strings.TrimSpace(loginID)]; ok && s.status == "waiting" {
		s.status = "cancelled"
	}
	c.qrMu.Unlock()
}

// PollQRLogin 轮询光鸭扫码授权状态；一旦用户确认登录，校验 /v1/user/me 后立即写入内存凭据并触发持久化回调。
func (c *Client) PollQRLogin(ctx context.Context, loginID string) (*QRPollResult, error) {
	if c == nil {
		return nil, errors.New("cloudguangya.Client 未初始化")
	}
	id := strings.TrimSpace(loginID)
	if id == "" {
		return &QRPollResult{Status: "expired", Message: "扫码会话不存在，请重新获取二维码"}, nil
	}

	c.qrMu.Lock()
	sess, ok := c.qrSessions[id]
	if !ok {
		c.qrMu.Unlock()
		return &QRPollResult{Status: "expired", Message: "扫码会话已失效，请重新获取二维码"}, nil
	}
	if sess.status != "waiting" {
		res := terminalQRPollResultLocked(sess)
		c.qrMu.Unlock()
		return res, nil
	}
	c.qrMu.Unlock()

	// per-loginID 串行轮询互斥锁：防止并发请求同时消费同一 device_code 引发 invalid_grant 覆写终态。
	sess.pollMu.Lock()
	defer sess.pollMu.Unlock()

	c.qrMu.Lock()
	cur, ok := c.qrSessions[id]
	if !ok {
		c.qrMu.Unlock()
		return &QRPollResult{Status: "expired", Message: "扫码会话已失效，请重新获取二维码"}, nil
	}
	if cur.status != "waiting" {
		res := terminalQRPollResultLocked(cur)
		c.qrMu.Unlock()
		return res, nil
	}
	now := time.Now()
	if !now.Before(cur.expiresAt) {
		cur.status = "expired"
		c.qrMu.Unlock()
		return &QRPollResult{Status: "expired", Message: "二维码已过期，请重新获取"}, nil
	}
	remSec := int(cur.expiresAt.Sub(now).Seconds())
	if remSec < 0 {
		remSec = 0
	}
	snapClientID := cur.clientID
	snapDeviceID := cur.deviceID
	snapDeviceCode := cur.deviceCode
	snapInterval := cur.interval
	c.qrMu.Unlock()

	tempCred := Credential{
		ClientID: snapClientID,
		DeviceID: snapDeviceID,
	}

	var tokenOut struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		Sub              string `json:"sub"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	status, rawResp, err := c.accountRequest(ctx, http.MethodPost, "/v1/auth/token", tempCred, map[string]any{
		"client_id":   snapClientID,
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": snapDeviceCode,
	}, &tokenOut)
	if err != nil {
		// 若在途请求期间会话已被取消/终结，返回真实终态而非 waiting
		if term := c.peekTerminalQRResult(id); term != nil {
			return term, nil
		}
		return &QRPollResult{
			Status:    "waiting",
			Message:   "正在等待扫码确认",
			ExpiresIn: remSec,
			Interval:  snapInterval,
		}, nil
	}

	if status < 200 || status >= 300 || tokenOut.Error != "" || strings.TrimSpace(tokenOut.AccessToken) == "" {
		normErr := normalizeQRStatusText(firstNonEmpty(tokenOut.Error, tokenOut.ErrorDescription, string(rawResp)))
		switch {
		case strings.Contains(normErr, "authorizationpending"), strings.Contains(normErr, "slowdown"), strings.Contains(normErr, "等待"):
			if term := c.peekTerminalQRResult(id); term != nil {
				return term, nil
			}
			return &QRPollResult{
				Status:    "waiting",
				Message:   "请使用光鸭云盘 App 扫码并确认登录",
				ExpiresIn: remSec,
				Interval:  snapInterval,
			}, nil
		case strings.Contains(normErr, "expiredtoken"), strings.Contains(normErr, "已过期"):
			actual, term := c.markQRStatus(id, "expired")
			if actual != "expired" && term != nil {
				return term, nil
			}
			return &QRPollResult{Status: actual, Message: "二维码已过期，请重新获取"}, nil
		case strings.Contains(normErr, "accessdenied"), strings.Contains(normErr, "取消授权"), strings.Contains(normErr, "拒绝授权"):
			actual, term := c.markQRStatus(id, "cancelled")
			if actual != "cancelled" && term != nil {
				return term, nil
			}
			return &QRPollResult{Status: actual, Message: "用户已取消扫码登录"}, nil
		default:
			if status >= 500 {
				if term := c.peekTerminalQRResult(id); term != nil {
					return term, nil
				}
				return &QRPollResult{
					Status:    "waiting",
					Message:   "正在等待扫码确认",
					ExpiresIn: remSec,
					Interval:  snapInterval,
				}, nil
			}
			actual, term := c.markQRStatus(id, "failed")
			if actual != "failed" && term != nil {
				return term, nil
			}
			return &QRPollResult{
				Status:  actual,
				Message: firstNonEmpty(tokenOut.ErrorDescription, tokenOut.Error, "扫码登录失败"),
			}, nil
		}
	}

	prev := c.SnapshotCredential()
	newCred := Credential{
		AccessToken:  strings.TrimSpace(tokenOut.AccessToken),
		RefreshToken: strings.TrimSpace(tokenOut.RefreshToken),
		ClientID:     snapClientID,
		DeviceID:     snapDeviceID,
		RootPath:     prev.RootPath,
		RootID:       prev.RootID,
		UserID:       strings.TrimSpace(tokenOut.Sub),
		UpdatedAt:    time.Now().Unix(),
	}

	if sub, verr := c.ValidateUser(ctx, newCred); verr == nil && sub != "" {
		newCred.UserID = sub
	} else if verr != nil && newCred.UserID == "" {
		actual, term := c.markQRStatus(id, "failed")
		if actual != "failed" && term != nil {
			return term, nil
		}
		return &QRPollResult{Status: actual, Message: "扫码获取令牌校验失败: " + verr.Error()}, nil
	}

	// 再次检查会话是否已被取消，防止竞态覆盖终态
	c.qrMu.Lock()
	if cur, exists := c.qrSessions[id]; !exists || cur.status != "waiting" {
		var res *QRPollResult
		if exists {
			res = terminalQRPollResultLocked(cur)
		} else {
			res = &QRPollResult{Status: "cancelled"}
		}
		c.qrMu.Unlock()
		return res, nil
	}
	c.qrSessions[id].status = "confirmed"
	c.qrMu.Unlock()

	c.SyncCredential(newCred)
	if c.onCredentialUpdate != nil {
		c.onCredentialUpdate(newCred)
	}

	quota, _ := c.Quota(ctx)
	confirmedRes := &QRPollResult{
		Status:   "confirmed",
		Message:  "光鸭云盘扫码登录成功",
		UserID:   MaskUserID(newCred.UserID),
		UserName: MaskUserID(newCred.UserID),
		Quota:    quota,
	}
	c.qrMu.Lock()
	if cur, exists := c.qrSessions[id]; exists && cur.status == "confirmed" {
		cp := *confirmedRes
		cur.finalRes = &cp
	}
	c.qrMu.Unlock()

	return confirmedRes, nil
}

func terminalQRPollResultLocked(s *qrSessionState) *QRPollResult {
	if s.finalRes != nil {
		cp := *s.finalRes
		return &cp
	}
	return &QRPollResult{Status: s.status}
}

func (c *Client) peekTerminalQRResult(loginID string) *QRPollResult {
	c.qrMu.Lock()
	defer c.qrMu.Unlock()
	s, ok := c.qrSessions[loginID]
	if !ok {
		return &QRPollResult{Status: "expired", Message: "扫码会话已失效，请重新获取二维码"}
	}
	if s.status == "waiting" {
		return nil
	}
	return terminalQRPollResultLocked(s)
}

// markQRStatus 仅在会话处于 waiting 态时迁移到目标终态（终态不可逆守卫），返回会话真实状态。
func (c *Client) markQRStatus(loginID, status string) (string, *QRPollResult) {
	c.qrMu.Lock()
	defer c.qrMu.Unlock()
	s, ok := c.qrSessions[loginID]
	if !ok {
		return status, nil
	}
	if s.status != "waiting" {
		return s.status, terminalQRPollResultLocked(s)
	}
	s.status = status
	return s.status, nil
}

func normalizeQRStatusText(raw string) string {
	r := strings.NewReplacer("_", "", "-", "", " ", "", "\t", "", "\r", "", "\n", "")
	return r.Replace(strings.ToLower(raw))
}
