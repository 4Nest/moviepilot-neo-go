package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type gdriveOAuthStateEntry struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	ProxyMode    string
	ProxyURL     string
	ExpiresAt    time.Time
}

var (
	gdriveOAuthStateMu sync.Mutex
	gdriveOAuthStates  = make(map[string]gdriveOAuthStateEntry)
)

func issueGDriveOAuthState(entry gdriveOAuthStateEntry) (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	state := hex.EncodeToString(buf[:])
	now := time.Now()
	entry.ExpiresAt = now.Add(15 * time.Minute)
	gdriveOAuthStateMu.Lock()
	for k, v := range gdriveOAuthStates {
		if now.After(v.ExpiresAt) {
			delete(gdriveOAuthStates, k)
		}
	}
	gdriveOAuthStates[state] = entry
	gdriveOAuthStateMu.Unlock()
	return state, nil
}

func consumeGDriveOAuthState(state string) (gdriveOAuthStateEntry, bool) {
	st := strings.TrimSpace(state)
	if st == "" {
		return gdriveOAuthStateEntry{}, false
	}
	now := time.Now()
	gdriveOAuthStateMu.Lock()
	defer gdriveOAuthStateMu.Unlock()
	entry, ok := gdriveOAuthStates[st]
	if ok {
		delete(gdriveOAuthStates, st)
	}
	if !ok || now.After(entry.ExpiresAt) {
		return gdriveOAuthStateEntry{}, false
	}
	return entry, true
}

func deriveDefaultGDriveRedirectURI(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" {
		host = "127.0.0.1:3801"
	}
	return fmt.Sprintf("%s://%s/api/v1/cloud/gdrive/oauth/callback", scheme, host)
}

func (s *Server) handleCloudGDriveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
		})
		return
	}
	snap := s.deps.CloudGDrive.SnapshotCredential()
	maskedCfg := MaskCloudGDriveCredentialForAPI(snap)
	saTotal, saAvail, saCooling := s.deps.CloudGDrive.PoolStatus()
	saStatus := map[string]any{
		"total":     saTotal,
		"available": saAvail,
		"cooling":   saCooling,
	}

	if !s.deps.CloudGDrive.HasAuth() {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":        false,
			"healthy":           false,
			"auth_mode":         snap.NormalizedAuthMode(),
			"drive_id":          snap.DriveID,
			"drive_name":        snap.DriveName,
			"root_id":           snap.RootID,
			"proxy_mode":        snap.NormalizedProxyMode(),
			"delivery_mode":     snap.NormalizedDeliveryMode(),
			"resolve_shortcuts": snap.ShouldResolveShortcuts(),
			"sa_pool_status":    saStatus,
			"config":            maskedCfg,
		})
		return
	}

	qCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	info, err := s.deps.CloudGDrive.QuotaCached(qCtx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":        true,
			"healthy":           false,
			"error":             err.Error(),
			"auth_mode":         snap.NormalizedAuthMode(),
			"user_email_masked": cloudgdrive.MaskEmail(snap.UserEmail),
			"user_name":         snap.UserDisplayName,
			"drive_id":          snap.DriveID,
			"drive_name":        snap.DriveName,
			"root_id":           snap.RootID,
			"proxy_mode":        snap.NormalizedProxyMode(),
			"delivery_mode":     snap.NormalizedDeliveryMode(),
			"resolve_shortcuts": snap.ShouldResolveShortcuts(),
			"sa_pool_status":    saStatus,
			"updated_at":        snap.UpdatedAt,
			"config":            maskedCfg,
		})
		return
	}

	email := info.UserEmail
	if email == "" {
		email = snap.UserEmail
	}
	uname := info.UserDisplayName
	if uname == "" {
		uname = snap.UserDisplayName
	}
	totalFmt := "无限制"
	remainFmt := "无限制"
	if !info.Unlimited && info.TotalBytes > 0 {
		totalFmt = formatGuangyaBytes(info.TotalBytes)
		remainFmt = formatGuangyaBytes(info.FreeBytes)
	}
	saTotal2, saAvail2, saCooling2 := s.deps.CloudGDrive.PoolStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":        true,
		"healthy":           true,
		"auth_mode":         snap.NormalizedAuthMode(),
		"user_email_masked": cloudgdrive.MaskEmail(email),
		"user_name":         uname,
		"total":             info.TotalBytes,
		"used":              info.UsedBytes,
		"available":         info.FreeBytes,
		"unlimited":         info.Unlimited,
		"total_format":      totalFmt,
		"used_format":       formatGuangyaBytes(info.UsedBytes),
		"remain_format":     remainFmt,
		"drive_id":          snap.DriveID,
		"drive_name":        snap.DriveName,
		"root_id":           snap.RootID,
		"proxy_mode":        snap.NormalizedProxyMode(),
		"delivery_mode":     snap.NormalizedDeliveryMode(),
		"resolve_shortcuts": snap.ShouldResolveShortcuts(),
		"sa_pool_status": map[string]any{
			"total":     saTotal2,
			"available": saAvail2,
			"cooling":   saCooling2,
		},
		"updated_at":        snap.UpdatedAt,
		"config":            maskedCfg,
	})
}

func (s *Server) handleCloudGDriveOAuthURL(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 客户端未初始化"})
		return
	}
	var req struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURI  string `json:"redirect_uri"`
		ProxyMode    string `json:"proxy_mode"`
		ProxyURL     string `json:"proxy_url"`
	}
	_ = decodeJSONBody(r, &req)

	snap := s.deps.CloudGDrive.SnapshotCredential()
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = snap.ClientID
	}
	clientSecret := strings.TrimSpace(req.ClientSecret)
	if clientSecret == "" || isMaskedCloudPlaceholder(clientSecret) {
		clientSecret = snap.ClientSecret
	}
	if clientID == "" || clientSecret == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请先填写 Google OAuth2 Client ID 与 Client Secret"})
		return
	}

	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = deriveDefaultGDriveRedirectURI(r)
	}
	proxyMode := cloudgdrive.ProxyMode(strings.ToLower(strings.TrimSpace(req.ProxyMode)))
	if proxyMode == "" {
		proxyMode = snap.NormalizedProxyMode()
	}
	proxyURL := strings.TrimSpace(req.ProxyURL)
	if proxyURL == "" || isMaskedGDriveProxyPlaceholder(proxyURL) {
		proxyURL = snap.ProxyURL
	}
	if proxyMode == cloudgdrive.ProxyModeCustom {
		if _, err := cloudgdrive.ValidateProxyURL(proxyURL); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
	}

	state, err := issueGDriveOAuthState(gdriveOAuthStateEntry{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURI:  redirectURI,
		ProxyMode:    string(proxyMode),
		ProxyURL:     proxyURL,
	})
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "生成防 CSRF state 失败"})
		return
	}
	authURL, err := cloudgdrive.BuildAuthURL(clientID, redirectURI, state)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "请在浏览器中打开授权链接完成 Google Drive 授权",
		Data: map[string]any{
			"auth_url":     authURL,
			"state":        state,
			"redirect_uri": redirectURI,
			"expires_in":   900,
		},
	})
}

func (s *Server) handleCloudGDriveOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	renderResult := func(ok bool, msg string) {
		status := http.StatusOK
		if !ok {
			status = http.StatusBadRequest
		}
		w.WriteHeader(status)
		title := "Google Drive 授权成功"
		if !ok {
			title = "Google Drive 授权失败"
		}
		escaped := html.EscapeString(msg)
		_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>%s</title>
<style>body{font-family:system-ui,-apple-system,sans-serif;background:#0f1117;color:#e5e7eb;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0}
.card{background:#181b25;border:1px solid #2b3040;border-radius:12px;padding:28px 32px;max-width:460px;text-align:center}
h2{margin:0 0 12px;font-size:18px}p{margin:0;color:#9ca3af;font-size:14px;line-height:1.6}</style></head>
<body><div class="card"><h2>%s</h2><p>%s</p></div>
<script>try{if(window.opener){window.opener.postMessage({type:'mp-gdrive-oauth-done',ok:%v},window.location.origin);}}catch(e){}</script>
</body></html>`, title, title, escaped, ok)
	}

	if s.deps.CloudGDrive == nil {
		renderResult(false, "Google Drive 客户端未初始化")
		return
	}
	if oauthErr := strings.TrimSpace(r.URL.Query().Get("error")); oauthErr != "" {
		renderResult(false, "Google 拒绝或取消了授权: "+oauthErr)
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" || state == "" {
		renderResult(false, "缺少授权 code 或 state 参数")
		return
	}
	entry, ok := consumeGDriveOAuthState(state)
	if !ok {
		renderResult(false, "授权 state 无效、已使用或已过期，请返回系统设置重新发起授权")
		return
	}

	snap := s.deps.CloudGDrive.SnapshotCredential()
	draft := snap.Clone()
	draft.AuthMode = cloudgdrive.AuthModeOAuth2
	draft.ClientID = entry.ClientID
	draft.ClientSecret = entry.ClientSecret
	if entry.ProxyMode != "" {
		draft.ProxyMode = cloudgdrive.ProxyMode(entry.ProxyMode)
		draft.ProxyURL = entry.ProxyURL
	}

	tCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	exchanged, err := s.deps.CloudGDrive.ExchangeAuthCodeWithCred(tCtx, draft, code, entry.RedirectURI)
	if err != nil {
		renderResult(false, "换取 Google Drive Token 失败: "+err.Error())
		return
	}
	if exchanged.RefreshToken == "" && snap.RefreshToken != "" && snap.ClientID == exchanged.ClientID {
		exchanged.RefreshToken = snap.RefreshToken
	}
	if exchanged.IdentityFingerprint() != snap.IdentityFingerprint() {
		exchanged.ChangesPageToken = ""
	}

	s.applyGDriveCredentialUpdate(r.Context(), snap, exchanged)
	renderResult(true, "授权已完成并自动保存，您现在可以关闭此窗口返回 MoviePilot。")
}

func (s *Server) handleCloudGDriveOAuthExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 客户端未初始化"})
		return
	}
	var req struct {
		Code         string `json:"code"`
		CallbackURL  string `json:"callback_url"`
		State        string `json:"state"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURI  string `json:"redirect_uri"`
		RefreshToken string `json:"refresh_token"`
		ProxyMode    string `json:"proxy_mode"`
		ProxyURL     string `json:"proxy_url"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的请求体")
		return
	}

	snap := s.deps.CloudGDrive.SnapshotCredential()
	draft := snap.Clone()
	draft.AuthMode = cloudgdrive.AuthModeOAuth2

	// 支持直接粘贴完整回调 URL，自动提取 code / state / redirect_uri
	code := strings.TrimSpace(req.Code)
	state := strings.TrimSpace(req.State)
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if cb := strings.TrimSpace(req.CallbackURL); cb != "" {
		if u, err := url.Parse(cb); err == nil {
			if code == "" {
				code = strings.TrimSpace(u.Query().Get("code"))
			}
			if state == "" {
				state = strings.TrimSpace(u.Query().Get("state"))
			}
			if redirectURI == "" && u.Scheme != "" && u.Host != "" {
				uCopy := *u
				uCopy.RawQuery = ""
				uCopy.Fragment = ""
				redirectURI = uCopy.String()
			}
		}
	}
	// GD-09：只要传入了 state，就必须严格核验并一次性消费；非法或重放 state 严禁放行，
	// 且以 state 绑定的凭据与代理配置为默认基准（仅在本次请求显式传值时覆盖）。
	if state != "" {
		entry, ok := consumeGDriveOAuthState(state)
		if !ok {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "授权 state 无效、已使用或已过期，请重新发起授权"})
			return
		}
		if entry.ClientID != "" {
			draft.ClientID = entry.ClientID
		}
		if entry.ClientSecret != "" {
			draft.ClientSecret = entry.ClientSecret
		}
		if entry.ProxyMode != "" {
			draft.ProxyMode = cloudgdrive.ProxyMode(entry.ProxyMode)
			draft.ProxyURL = entry.ProxyURL
		}
		if redirectURI == "" {
			redirectURI = entry.RedirectURI
		}
	}
	if cid := strings.TrimSpace(req.ClientID); cid != "" {
		draft.ClientID = cid
	}
	if cs := strings.TrimSpace(req.ClientSecret); cs != "" && !isMaskedCloudPlaceholder(cs) {
		draft.ClientSecret = cs
	}
	if pm := strings.ToLower(strings.TrimSpace(req.ProxyMode)); pm != "" {
		draft.ProxyMode = cloudgdrive.ProxyMode(pm)
	}
	if pu := strings.TrimSpace(req.ProxyURL); pu != "" && !isMaskedGDriveProxyPlaceholder(pu) {
		draft.ProxyURL = pu
	}
	if redirectURI == "" {
		redirectURI = deriveDefaultGDriveRedirectURI(r)
	}

	tCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	var updated cloudgdrive.Credential
	if rt := strings.TrimSpace(req.RefreshToken); rt != "" && !isMaskedCloudPlaceholder(rt) && code == "" {
		draft.RefreshToken = rt
		draft.AccessToken = ""
		draft.TokenExpiry = 0
		info, err := s.deps.CloudGDrive.TestConnection(tCtx, &draft)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		draft.UserEmail = info.UserEmail
		draft.UserDisplayName = info.UserDisplayName
		draft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		updated = draft
	} else {
		if code == "" {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请粘贴授权码（code）、完整回调 URL 或 Refresh Token"})
			return
		}
		exchanged, err := s.deps.CloudGDrive.ExchangeAuthCodeWithCred(tCtx, draft, code, redirectURI)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		updated = exchanged
	}

	s.applyGDriveCredentialUpdate(r.Context(), snap, updated)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Google Drive 授权已完成并生效",
		Data:    MaskCloudGDriveCredentialForAPI(updated),
	})
}

func (s *Server) handleCloudGDriveConfigSave(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 客户端未初始化"})
		return
	}
	var req struct {
		AuthMode            string `json:"auth_mode"`
		ClientID            string `json:"client_id"`
		ClientSecret        string `json:"client_secret"`
		RefreshToken        string `json:"refresh_token"`
		ServiceAccountsJSON string `json:"service_accounts_json"`
		ClearServiceAccs    bool   `json:"clear_service_accounts"`
		DriveID             *string `json:"drive_id"`
		DriveName           *string `json:"drive_name"`
		RootID              *string `json:"root_id"`
		ProxyMode           string `json:"proxy_mode"`
		ProxyURL            *string `json:"proxy_url"`
		DeliveryMode        string `json:"delivery_mode"`
		WorkerURLTemplate   *string `json:"worker_url_template"`
		WorkerSignSecret    string `json:"worker_sign_secret"`
		ResolveShortcuts    *bool  `json:"resolve_shortcuts"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的请求体")
		return
	}

	snap := s.deps.CloudGDrive.SnapshotCredential()
	next := snap.Clone()

	if am := cloudgdrive.AuthMode(strings.ToLower(strings.TrimSpace(req.AuthMode))); am != "" {
		switch am {
		case cloudgdrive.AuthModeOAuth2, cloudgdrive.AuthModeServiceAccount:
			next.AuthMode = am
		default:
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持的认证模式（仅支持 oauth2 / service_account）"})
			return
		}
	}
	if cid := strings.TrimSpace(req.ClientID); cid != "" {
		if cid != next.ClientID {
			next.AccessToken = ""
			next.TokenExpiry = 0
		}
		next.ClientID = cid
	}
	if cs := strings.TrimSpace(req.ClientSecret); cs != "" && !isMaskedCloudPlaceholder(cs) {
		if cs != next.ClientSecret {
			next.AccessToken = ""
			next.TokenExpiry = 0
		}
		next.ClientSecret = cs
	}
	if rt := strings.TrimSpace(req.RefreshToken); rt != "" && !isMaskedCloudPlaceholder(rt) {
		if rt != next.RefreshToken {
			next.AccessToken = ""
			next.TokenExpiry = 0
			next.UserEmail = ""
			next.UserDisplayName = ""
			next.ChangesPageToken = ""
		}
		next.RefreshToken = rt
	}
	if req.ClearServiceAccs {
		next.ServiceAccounts = nil
	} else if rawSA := strings.TrimSpace(req.ServiceAccountsJSON); rawSA != "" {
		keys, err := cloudgdrive.ParseServiceAccountsJSON(rawSA)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		next.ServiceAccounts = keys
		next.AccessToken = ""
		next.TokenExpiry = 0
	}
	if req.DriveID != nil {
		newDID := strings.TrimSpace(*req.DriveID)
		if newDID != next.DriveID {
			next.ChangesPageToken = ""
		}
		next.DriveID = newDID
	}
	if req.DriveName != nil {
		next.DriveName = strings.TrimSpace(*req.DriveName)
	}
	if req.RootID != nil {
		newRID := strings.TrimSpace(*req.RootID)
		if newRID != next.RootID {
			next.ChangesPageToken = ""
		}
		next.RootID = newRID
	}
	if pm := cloudgdrive.ProxyMode(strings.ToLower(strings.TrimSpace(req.ProxyMode))); pm != "" {
		switch pm {
		case cloudgdrive.ProxyModeInherit, cloudgdrive.ProxyModeCustom, cloudgdrive.ProxyModeDirect:
			next.ProxyMode = pm
		default:
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持的代理模式（仅支持 inherit / custom / direct）"})
			return
		}
	}
	if req.ProxyURL != nil {
		pu := strings.TrimSpace(*req.ProxyURL)
		if pu == "" {
			next.ProxyURL = ""
		} else if !isMaskedGDriveProxyPlaceholder(pu) {
			next.ProxyURL = pu
		}
	}
	if next.NormalizedProxyMode() == cloudgdrive.ProxyModeCustom {
		if strings.TrimSpace(next.ProxyURL) == "" {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "自定义代理模式下必须填写代理 URL（如 http://127.0.0.1:7890 或 socks5h://...）"})
			return
		}
		if _, err := cloudgdrive.ValidateProxyURL(next.ProxyURL); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
	}
	if dm := cloudgdrive.DeliveryMode(strings.ToLower(strings.TrimSpace(req.DeliveryMode))); dm != "" {
		switch dm {
		case cloudgdrive.DeliveryModeProxyStream, cloudgdrive.DeliveryModeWorker302:
			next.DeliveryMode = dm
		default:
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持的播放交付模式（仅支持 proxy_stream / worker_302）"})
			return
		}
	}
	if req.WorkerURLTemplate != nil {
		next.WorkerURLTemplate = strings.TrimSpace(*req.WorkerURLTemplate)
	}
	if ws := strings.TrimSpace(req.WorkerSignSecret); ws != "" && !isMaskedCloudPlaceholder(ws) {
		next.WorkerSignSecret = ws
	}
	if next.NormalizedDeliveryMode() == cloudgdrive.DeliveryModeWorker302 {
		if err := cloudgdrive.ValidateWorkerURLTemplate(next.WorkerURLTemplate, false); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
	}
	if req.ResolveShortcuts != nil {
		v := *req.ResolveShortcuts
		next.ResolveShortcuts = &v
	}

	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.applyGDriveCredentialUpdate(r.Context(), snap, next)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Google Drive 配置已保存并热生效",
		Data:    MaskCloudGDriveCredentialForAPI(next),
	})
}

func (s *Server) applyGDriveCredentialUpdate(ctx context.Context, prev, next cloudgdrive.Credential) {
	identityChanged := prev.IdentityFingerprint() != next.IdentityFingerprint()
	if identityChanged {
		next.ChangesPageToken = ""
	}
	// GD-01：必须先 SyncCredential 递增 credGen 使一切在途刷新失效，再在 persistMu 互斥锁内落库，
	// 杜绝后台在途 Token 刷新回调在切号/保存后越序写回旧凭据。
	if s.deps.CloudGDrive != nil {
		if identityChanged {
			s.deps.CloudGDrive.ClearPersistedUploadSessions()
		}
		s.deps.CloudGDrive.SyncCredential(next)
		s.deps.CloudGDrive.WithPersistLock(func() {
			PersistCloudGDriveCredentialToDB(s.deps.DB, next)
		})
	} else {
		PersistCloudGDriveCredentialToDB(s.deps.DB, next)
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": cloudGDriveCredsConfigKey})
	}
}

func (s *Server) handleCloudGDriveTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 客户端未初始化"})
		return
	}
	var req struct {
		AuthMode            string  `json:"auth_mode"`
		ClientID            string  `json:"client_id"`
		ClientSecret        string  `json:"client_secret"`
		RefreshToken        string  `json:"refresh_token"`
		ServiceAccountsJSON string  `json:"service_accounts_json"`
		DriveID             *string `json:"drive_id"`
		RootID              *string `json:"root_id"`
		ProxyMode           string  `json:"proxy_mode"`
		ProxyURL            *string `json:"proxy_url"`
		DeliveryMode        string  `json:"delivery_mode"`
		WorkerURLTemplate   *string `json:"worker_url_template"`
	}
	_ = decodeJSONBody(r, &req)

	snap := s.deps.CloudGDrive.SnapshotCredential()
	draft := snap.Clone()
	if am := strings.ToLower(strings.TrimSpace(req.AuthMode)); am != "" {
		draft.AuthMode = cloudgdrive.AuthMode(am)
	}
	if cid := strings.TrimSpace(req.ClientID); cid != "" {
		if cid != draft.ClientID {
			draft.AccessToken = ""
			draft.TokenExpiry = 0
		}
		draft.ClientID = cid
	}
	if cs := strings.TrimSpace(req.ClientSecret); cs != "" && !isMaskedCloudPlaceholder(cs) {
		if cs != draft.ClientSecret {
			draft.AccessToken = ""
			draft.TokenExpiry = 0
		}
		draft.ClientSecret = cs
	}
	if rt := strings.TrimSpace(req.RefreshToken); rt != "" && !isMaskedCloudPlaceholder(rt) {
		if rt != draft.RefreshToken {
			draft.AccessToken = ""
			draft.TokenExpiry = 0
		}
		draft.RefreshToken = rt
	}
	if rawSA := strings.TrimSpace(req.ServiceAccountsJSON); rawSA != "" {
		keys, err := cloudgdrive.ParseServiceAccountsJSON(rawSA)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		draft.ServiceAccounts = keys
		draft.AccessToken = ""
		draft.TokenExpiry = 0
	}
	if req.DriveID != nil {
		draft.DriveID = strings.TrimSpace(*req.DriveID)
	}
	if req.RootID != nil {
		draft.RootID = strings.TrimSpace(*req.RootID)
	}
	if pm := strings.ToLower(strings.TrimSpace(req.ProxyMode)); pm != "" {
		draft.ProxyMode = cloudgdrive.ProxyMode(pm)
	}
	if req.ProxyURL != nil {
		pu := strings.TrimSpace(*req.ProxyURL)
		if pu == "" {
			draft.ProxyURL = ""
		} else if !isMaskedGDriveProxyPlaceholder(pu) {
			draft.ProxyURL = pu
		}
	}
	if draft.NormalizedProxyMode() == cloudgdrive.ProxyModeCustom {
		if _, err := cloudgdrive.ValidateProxyURL(draft.ProxyURL); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
	}
	if dm := strings.ToLower(strings.TrimSpace(req.DeliveryMode)); dm != "" {
		draft.DeliveryMode = cloudgdrive.DeliveryMode(dm)
	}
	if req.WorkerURLTemplate != nil {
		draft.WorkerURLTemplate = strings.TrimSpace(*req.WorkerURLTemplate)
	}
	if draft.NormalizedDeliveryMode() == cloudgdrive.DeliveryModeWorker302 {
		if err := cloudgdrive.ValidateWorkerURLTemplate(draft.WorkerURLTemplate, false); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
	}

	tCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := s.deps.CloudGDrive.TestConnection(tCtx, &draft)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "Google Drive 连通测试失败", "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	totalFmt := "无限制"
	remainFmt := "无限制"
	if !info.Unlimited && info.TotalBytes > 0 {
		totalFmt = formatGuangyaBytes(info.TotalBytes)
		remainFmt = formatGuangyaBytes(info.FreeBytes)
	}
	usedFmt := formatGuangyaBytes(info.UsedBytes)
	msg := fmt.Sprintf("Google Drive 连接正常（已用 %s / 剩余 %s / 总计 %s）", usedFmt, remainFmt, totalFmt)
	if info.Unlimited {
		msg = fmt.Sprintf("Google Drive 连接正常（已用 %s / 无限制）", usedFmt)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"configured":        true,
			"user_email_masked": cloudgdrive.MaskEmail(info.UserEmail),
			"user_name":         info.UserDisplayName,
			"total":             info.TotalBytes,
			"used":              info.UsedBytes,
			"available":         info.FreeBytes,
			"unlimited":         info.Unlimited,
			"total_format":      totalFmt,
			"used_format":       usedFmt,
			"remain_format":     remainFmt,
		},
	})
}

func (s *Server) handleCloudGDriveListDrives(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGDrive == nil || !s.deps.CloudGDrive.HasAuth() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 未授权"})
		return
	}
	lCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	drives, err := s.deps.CloudGDrive.ListSharedDrives(lCtx)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(drives)+1)
	out = append(out, map[string]any{
		"id":         "",
		"name":       "我的云端硬盘 (My Drive)",
		"is_my_drive": true,
	})
	for _, d := range drives {
		out = append(out, map[string]any{
			"id":          d.ID,
			"name":        d.Name,
			"is_my_drive": false,
		})
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "获取共享云端硬盘列表成功",
		Data:    out,
	})
}

func (s *Server) handleCloudGDriveDisconnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	// GD-01：先递增内存 credGen 并清空运行态凭据与断点会话，再在 persistMu 互斥锁下清空 DB，
	// 彻底阻断在途 OAuth 刷新回调在删除完成后把旧凭据重新写回 DB 复活。
	var delErr error
	if s.deps.CloudGDrive != nil {
		s.deps.CloudGDrive.ClearPersistedUploadSessions()
		s.deps.CloudGDrive.SyncCredential(cloudgdrive.Credential{})
		s.deps.CloudGDrive.WithPersistLock(func() {
			delErr = DeleteCloudGDriveCredentialsFromDB(ctx, s.deps.DB)
		})
	} else {
		delErr = DeleteCloudGDriveCredentialsFromDB(ctx, s.deps.DB)
	}
	if delErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "清除 Google Drive 凭据失败")
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": cloudGDriveCredsConfigKey})
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已断开 Google Drive 并清空本地凭据与断点会话",
		Data:    map[string]any{"configured": false},
	})
}
