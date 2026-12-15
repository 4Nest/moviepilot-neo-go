package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxAvatarBytes     = 2 * 1024 * 1024
	maxUserConfigBytes = 2 << 20
)

func (s *Server) registerUserRoutes() {
	s.mux.HandleFunc("GET /api/v1/user/current", s.RequireUser(s.handleReadCurrentUser))
	s.mux.HandleFunc("PUT /api/v1/user/current", s.RequireInteractiveUser(s.handleUpdateCurrentUser))
	s.mux.HandleFunc("POST /api/v1/user/current/avatar", s.RequireInteractiveUser(s.handleUploadAvatar))
	s.mux.HandleFunc("GET /api/v1/user/config/{key}", s.RequireUser(s.handleGetUserConfig))
	s.mux.HandleFunc("POST /api/v1/user/config/{key}", s.RequireUser(s.handleSetUserConfig))
	s.mux.HandleFunc("GET /api/v1/user", s.RequireAdmin(s.handleReadUsers))
	s.mux.HandleFunc("GET /api/v1/user/{$}", s.RequireAdmin(s.handleReadUsers))
	s.mux.HandleFunc("GET /api/v1/user/{user_name}", s.RequireAdmin(s.handleReadUserByName))
}

func (s *Server) handleReadCurrentUser(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	writeJSON(w, http.StatusOK, p.User)
}

func (s *Server) handleUpdateCurrentUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)

	var rawMap map[string]any
	if err := decodeJSONBody(r, &rawMap); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, "请求体格式无效")
		return
	}
	// 严格拒绝非白名单特权字段（与旧 user.py UserProfileUpdate extra='forbid' 100% 一致）
	allowedKeys := map[string]bool{
		"email":            true,
		"password":         true,
		"current_password": true,
		"avatar":           true,
		"nickname":         true,
		"settings":         true,
	}
	for k := range rawMap {
		if !allowedKeys[k] {
			writeDetailError(w, http.StatusUnprocessableEntity, "不允许修改字段: "+k)
			return
		}
	}

	var emailPtr, hashedPwdPtr, avatarPtr *string
	var nextSettings map[string]any
	passwordChanged := false

	if rawEmail, exists := rawMap["email"]; exists && rawEmail != nil {
		v, ok := rawEmail.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "邮箱地址格式无效")
			return
		}
		trimmedEmail := strings.TrimSpace(v)
		if trimmedEmail != "" && !isValidUserEmail(trimmedEmail) {
			writeDetailError(w, http.StatusBadRequest, "邮箱地址格式无效")
			return
		}
		emailPtr = &trimmedEmail
	}
	if v, ok := rawMap["avatar"].(string); ok {
		avatarPtr = &v
	}
	if pwd, ok := rawMap["password"].(string); ok && pwd != "" {
		curPwd, _ := rawMap["current_password"].(string)
		if !auth.VerifyPassword(curPwd, p.User.HashedPassword) {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户修改密码失败：当前密码错误",
					"username", p.User.Name,
					"client_ip", clientIPFromRequest(r),
					"reason", "invalid_current_password",
				)
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "当前登录密码错误"})
			return
		}
		if err := auth.ValidatePasswordStrength(pwd); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		hashed, err := auth.HashPassword(pwd)
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "密码哈希生成失败")
			return
		}
		hashedPwdPtr = &hashed
		passwordChanged = true
	}

	if st, ok := rawMap["settings"].(map[string]any); ok {
		nextSettings = make(map[string]any, len(st)+1)
		for k, v := range st {
			nextSettings[k] = v
		}
	}
	if nick, ok := rawMap["nickname"].(string); ok {
		if nextSettings == nil {
			nextSettings = make(map[string]any, len(p.User.Settings)+1)
			for k, v := range p.User.Settings {
				nextSettings[k] = v
			}
		}
		nextSettings["nickname"] = nick
	}

	if err := s.deps.DB.UpdateUserProfile(ctx, p.User.ID, emailPtr, hashedPwdPtr, avatarPtr, nextSettings); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "更新用户资料失败",
				"username", p.User.Name,
				"password_changed", passwordChanged,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新用户资料失败")
		return
	}
	if passwordChanged {
		s.deps.Auth.RevokeUserTokens(ctx, p.User.ID, p.User.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户密码修改成功，已吊销旧会话令牌",
				"username", p.User.Name,
				"client_ip", clientIPFromRequest(r),
			)
		}
	} else if s.deps.Logs != nil {
		updatedFields := make([]string, 0, 4)
		if emailPtr != nil {
			updatedFields = append(updatedFields, "email")
		}
		if avatarPtr != nil {
			updatedFields = append(updatedFields, "avatar")
		}
		if _, ok := rawMap["nickname"]; ok {
			updatedFields = append(updatedFields, "nickname")
		}
		if _, ok := rawMap["settings"]; ok {
			updatedFields = append(updatedFields, "settings")
		}
		if len(updatedFields) > 0 {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户资料已更新",
				"username", p.User.Name,
				"fields", updatedFields,
			)
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func isValidUserEmail(trimmedEmail string) bool {
	if trimmedEmail == "" || len(trimmedEmail) > 254 || strings.ContainsAny(trimmedEmail, " \t\r\n") {
		return false
	}
	addr, err := mail.ParseAddress(trimmedEmail)
	if err != nil || addr == nil || addr.Address != trimmedEmail {
		return false
	}
	atIdx := strings.LastIndexByte(trimmedEmail, '@')
	if atIdx <= 0 || atIdx == len(trimmedEmail)-1 {
		return false
	}
	domainPart := trimmedEmail[atIdx+1:]
	if !strings.Contains(domainPart, ".") || strings.HasPrefix(domainPart, ".") || strings.HasSuffix(domainPart, ".") || strings.Contains(domainPart, "..") {
		return false
	}
	return true
}

func isMaxBytesExceededErr(err error) bool {
	if err == nil {
		return false
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "request body too large") || strings.Contains(low, "http: message too large")
}

func (s *Server) handleUploadAvatar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)

	if r.ContentLength > maxAvatarBytes+(64<<10) {
		writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAvatarBytes+64*1024)
	file, header, err := r.FormFile("file")
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
			return
		}
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "缺少头像上传文件"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxAvatarBytes+1))
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
			return
		}
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "读取头像文件失败"})
		return
	}
	if len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "头像文件不能为空"})
		return
	}
	if len(raw) > maxAvatarBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
		return
	}
	mimeType := http.DetectContentType(raw)
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "不支持的头像图片格式"})
		return
	}
	dataURI := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)
	if err := s.deps.DB.UpdateUserProfile(ctx, p.User.ID, nil, nil, &dataURI, nil); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "保存头像失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"filename": header.Filename}})
}

func (s *Server) handleGetUserConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	key := strings.TrimSpace(r.PathValue("key"))
	val, _, err := s.deps.DB.GetUserConfig(ctx, p.User.Name, key)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取用户配置失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"value": val}})
}

func (s *Server) handleSetUserConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "__password_updated_at__" {
		writeDetailError(w, http.StatusForbidden, "禁止覆写内部安全键")
		return
	}
	if r.ContentLength > maxUserConfigBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxUserConfigBytes+1))
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
			return
		}
		writeDetailError(w, http.StatusBadRequest, "读取用户配置请求体失败")
		return
	}
	if len(bodyBytes) > maxUserConfigBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
		return
	}
	trimmed := bytes.TrimSpace(bodyBytes)
	if len(trimmed) == 0 {
		writeDetailError(w, http.StatusBadRequest, "用户配置内容不能为空")
		return
	}
	var val any
	if err := json.Unmarshal(trimmed, &val); err != nil {
		writeDetailError(w, http.StatusBadRequest, "用户配置必须为合法的 JSON 格式")
		return
	}
	if err := s.deps.DB.SetUserConfig(ctx, p.User.Name, key, val); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "更新用户配置失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleReadUsers(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	writeJSON(w, http.StatusOK, []any{p.User})
}

func (s *Server) handleReadUserByName(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	name := r.PathValue("user_name")
	if name != p.User.Name {
		writeDetailError(w, http.StatusNotFound, "用户不存在")
		return
	}
	writeJSON(w, http.StatusOK, p.User)
}
