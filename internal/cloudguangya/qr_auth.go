package cloudguangya

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type qrSessionState struct {
	loginID    string
	deviceCode string
	deviceID   string
	clientID   string
	expiresAt  time.Time
	interval   int
	status     string // waiting | confirmed | expired | cancelled | failed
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
		st := sess.status
		c.qrMu.Unlock()
		return &QRPollResult{Status: st}, nil
	}
	now := time.Now()
	if !now.Before(sess.expiresAt) {
		sess.status = "expired"
		c.qrMu.Unlock()
		return &QRPollResult{Status: "expired", Message: "二维码已过期，请重新获取"}, nil
	}
	remSec := int(sess.expiresAt.Sub(now).Seconds())
	if remSec < 0 {
		remSec = 0
	}
	snapSess := *sess
	c.qrMu.Unlock()

	tempCred := Credential{
		ClientID: snapSess.clientID,
		DeviceID: snapSess.deviceID,
	}

	var tokenOut struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		Sub              string `json:"sub"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	status, rawResp, err := c.accountRequest(ctx, http.MethodPost, "/v1/auth/token", tempCred, map[string]any{
		"client_id":   snapSess.clientID,
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": snapSess.deviceCode,
	}, &tokenOut)
	if err != nil {
		return &QRPollResult{
			Status:    "waiting",
			Message:   "正在等待扫码确认",
			ExpiresIn: remSec,
			Interval:  snapSess.interval,
		}, nil
	}

	if status < 200 || status >= 300 || tokenOut.Error != "" || strings.TrimSpace(tokenOut.AccessToken) == "" {
		normErr := normalizeQRStatusText(firstNonEmpty(tokenOut.Error, tokenOut.ErrorDescription, string(rawResp)))
		switch {
		case strings.Contains(normErr, "authorizationpending"), strings.Contains(normErr, "slowdown"), strings.Contains(normErr, "等待"):
			return &QRPollResult{
				Status:    "waiting",
				Message:   "请使用光鸭云盘 App 扫码并确认登录",
				ExpiresIn: remSec,
				Interval:  snapSess.interval,
			}, nil
		case strings.Contains(normErr, "expiredtoken"), strings.Contains(normErr, "已过期"):
			c.markQRStatus(id, "expired")
			return &QRPollResult{Status: "expired", Message: "二维码已过期，请重新获取"}, nil
		case strings.Contains(normErr, "accessdenied"), strings.Contains(normErr, "取消授权"), strings.Contains(normErr, "拒绝授权"):
			c.markQRStatus(id, "cancelled")
			return &QRPollResult{Status: "cancelled", Message: "用户已取消扫码登录"}, nil
		default:
			if status >= 500 {
				return &QRPollResult{
					Status:    "waiting",
					Message:   "正在等待扫码确认",
					ExpiresIn: remSec,
					Interval:  snapSess.interval,
				}, nil
			}
			c.markQRStatus(id, "failed")
			return &QRPollResult{
				Status:  "failed",
				Message: firstNonEmpty(tokenOut.ErrorDescription, tokenOut.Error, "扫码登录失败"),
			}, nil
		}
	}

	prev := c.SnapshotCredential()
	newCred := Credential{
		AccessToken:  strings.TrimSpace(tokenOut.AccessToken),
		RefreshToken: strings.TrimSpace(tokenOut.RefreshToken),
		ClientID:     snapSess.clientID,
		DeviceID:     snapSess.deviceID,
		RootPath:     prev.RootPath,
		RootID:       prev.RootID,
		UserID:       strings.TrimSpace(tokenOut.Sub),
		UpdatedAt:    time.Now().Unix(),
	}

	if sub, verr := c.ValidateUser(ctx, newCred); verr == nil && sub != "" {
		newCred.UserID = sub
	} else if verr != nil && newCred.UserID == "" {
		c.markQRStatus(id, "failed")
		return &QRPollResult{Status: "failed", Message: "扫码获取令牌校验失败: " + verr.Error()}, nil
	}

	// 再次检查会话是否已被取消，防止竞态覆盖
	c.qrMu.Lock()
	if cur, exists := c.qrSessions[id]; !exists || cur.status != "waiting" {
		st := "cancelled"
		if exists {
			st = cur.status
		}
		c.qrMu.Unlock()
		return &QRPollResult{Status: st}, nil
	}
	c.qrSessions[id].status = "confirmed"
	c.qrMu.Unlock()

	c.SyncCredential(newCred)
	if c.onCredentialUpdate != nil {
		c.onCredentialUpdate(newCred)
	}

	quota, _ := c.Quota(ctx)
	return &QRPollResult{
		Status:   "confirmed",
		Message:  "光鸭云盘扫码登录成功",
		UserID:   MaskUserID(newCred.UserID),
		UserName: MaskUserID(newCred.UserID),
		Quota:    quota,
	}, nil
}

func (c *Client) markQRStatus(loginID, status string) {
	c.qrMu.Lock()
	if s, ok := c.qrSessions[loginID]; ok {
		s.status = status
	}
	c.qrMu.Unlock()
}

func normalizeQRStatusText(raw string) string {
	r := strings.NewReplacer("_", "", "-", "", " ", "", "\t", "", "\r", "", "\n", "")
	return r.Replace(strings.ToLower(raw))
}
