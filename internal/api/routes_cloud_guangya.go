package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func formatGuangyaBytes(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	return fmt.Sprintf("%.2f %s", float64(b)/float64(div), units[exp])
}

func (s *Server) handleCloudGuangyaStatus(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
		})
		return
	}
	snap := s.deps.CloudGuangya.SnapshotCredential()
	hasCustomClientID := strings.TrimSpace(snap.ClientID) != "" && strings.TrimSpace(snap.ClientID) != cloudguangya.DefaultClientID
	if !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":           false,
			"has_custom_client_id": hasCustomClientID,
			"root_id":              snap.RootID,
		})
		return
	}
	qCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	info, err := s.deps.CloudGuangya.Quota(qCtx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":           true,
			"healthy":              false,
			"error":                err.Error(),
			"user_id_masked":       cloudguangya.MaskUserID(snap.UserID),
			"user_name":            snap.UserName,
			"updated_at":           snap.UpdatedAt,
			"root_id":              snap.RootID,
			"has_custom_client_id": hasCustomClientID,
		})
		return
	}
	uid := info.UserID
	if uid == "" {
		uid = snap.UserID
	}
	uname := info.UserName
	if uname == "" {
		uname = snap.UserName
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":           true,
		"healthy":              true,
		"user_id_masked":       cloudguangya.MaskUserID(uid),
		"user_name":            uname,
		"updated_at":           snap.UpdatedAt,
		"total":                info.TotalBytes,
		"used":                 info.UsedBytes,
		"available":            info.FreeBytes,
		"total_format":         formatGuangyaBytes(info.TotalBytes),
		"used_format":          formatGuangyaBytes(info.UsedBytes),
		"remain_format":        formatGuangyaBytes(info.FreeBytes),
		"root_id":              snap.RootID,
		"has_custom_client_id": hasCustomClientID,
	})
}

func (s *Server) handleCloudGuangyaQRStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGuangya == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘客户端未初始化"})
		return
	}
	var req struct {
		ClientID string `json:"client_id"`
	}
	_ = decodeJSONBody(r, &req)

	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	sess, err := s.deps.CloudGuangya.StartQRLogin(tCtx, strings.TrimSpace(req.ClientID))
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "发起光鸭云盘扫码登录失败", "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "请使用光鸭云盘 App 扫描二维码完成授权",
		Data: map[string]any{
			"login_id":         sess.LoginID,
			"qr_content":       sess.QRURL,
			"verification_url": sess.QRURL,
			"expires_in":       sess.ExpiresIn,
			"interval":         sess.Interval,
		},
	})
}

func (s *Server) handleCloudGuangyaQRPoll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGuangya == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘客户端未初始化"})
		return
	}
	loginID := strings.TrimSpace(r.URL.Query().Get("login_id"))
	if loginID == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少 login_id")
		return
	}
	pCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := s.deps.CloudGuangya.PollQRLogin(pCtx, loginID)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if res.Status == "confirmed" {
		if s.deps.Bus != nil {
			s.deps.Bus.Publish(r.Context(), domain.EventConfigUpdated, map[string]any{"key": cloudGuangyaCredsConfigKey})
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "光鸭云盘扫码授权成功",
				"user", res.UserName, "uid", cloudguangya.MaskUserID(res.UserID), "actor", actorFromContext(r.Context()))
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: res.Message,
		Data: map[string]any{
			"status":         res.Status,
			"message":        res.Message,
			"expires_in":     res.ExpiresIn,
			"interval":       res.Interval,
			"user_id_masked": cloudguangya.MaskUserID(res.UserID),
			"user_name":      res.UserName,
		},
	})
}

func (s *Server) handleCloudGuangyaQRCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		LoginID string `json:"login_id"`
	}
	_ = decodeJSONBody(r, &req)
	loginID := strings.TrimSpace(req.LoginID)
	if loginID == "" {
		loginID = strings.TrimSpace(r.URL.Query().Get("login_id"))
	}
	if s.deps.CloudGuangya != nil && loginID != "" {
		s.deps.CloudGuangya.CancelQRLogin(loginID)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已取消扫码会话"})
}

func (s *Server) handleCloudGuangyaTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.CloudGuangya == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘客户端未初始化"})
		return
	}
	var req struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ClientID     string `json:"client_id"`
		RootID       string `json:"root_id"`
	}
	_ = decodeJSONBody(r, &req)

	var override *cloudguangya.Credential
	at := strings.TrimSpace(req.AccessToken)
	rt := strings.TrimSpace(req.RefreshToken)
	cid := strings.TrimSpace(req.ClientID)
	rootID := strings.TrimSpace(req.RootID)
	hasPlainAT := at != "" && !isMaskedCloudSecret(at)
	hasPlainRT := rt != "" && !isMaskedCloudSecret(rt)
	if hasPlainAT || hasPlainRT || cid != "" || rootID != "" {
		override = &cloudguangya.Credential{
			ClientID: cid,
			RootID:   rootID,
		}
		if hasPlainAT {
			override.AccessToken = at
		}
		if hasPlainRT {
			override.RefreshToken = rt
		}
	}

	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	info, err := s.deps.CloudGuangya.TestConnection(tCtx, override)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(r.Context(), "光鸭云盘连通测试失败", "error", err.Error())
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	snap := s.deps.CloudGuangya.SnapshotCredential()
	remainFmt := formatGuangyaBytes(info.FreeBytes)
	totalFmt := formatGuangyaBytes(info.TotalBytes)
	usedFmt := formatGuangyaBytes(info.UsedBytes)
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(r.Context(), "光鸭云盘连通测试通过",
			"user", info.UserName, "uid", cloudguangya.MaskUserID(info.UserID), "total", totalFmt, "remain", remainFmt)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("光鸭云盘连接正常（剩余 %s / 总计 %s）", remainFmt, totalFmt),
		Data: map[string]any{
			"configured":     true,
			"user_id_masked": cloudguangya.MaskUserID(info.UserID),
			"user_name":      info.UserName,
			"total":          info.TotalBytes,
			"used":           info.UsedBytes,
			"available":      info.FreeBytes,
			"total_format":   totalFmt,
			"used_format":    usedFmt,
			"remain_format":  remainFmt,
			"root_id":        snap.RootID,
		},
	})
}

func (s *Server) handleCloudGuangyaAuthDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	if err := DeleteCloudGuangyaCredentialsFromDB(ctx, s.deps.DB); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "清除光鸭云盘持久化凭据失败",
				"actor", actorFromContext(ctx), "error", err.Error())
		}
		writeDetailError(w, http.StatusInternalServerError, "清除光鸭云盘凭据失败")
		return
	}
	configured := false
	if s.deps.CloudGuangya != nil {
		s.deps.CloudGuangya.SyncCredential(cloudguangya.Credential{})
		LoadCloudGuangyaCredentialsFromDB(ctx, s.deps.DB, s.deps.CloudGuangya)
		configured = s.deps.CloudGuangya.HasAuth()
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": cloudGuangyaCredsConfigKey})
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(ctx, "已清除光鸭云盘凭据并热清空运行态",
			"configured", configured,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已清除光鸭云盘凭据",
		Data: map[string]any{
			"configured": configured,
		},
	})
}

func (s *Server) handleCloudGuangyaOfflineResolve(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘未授权"})
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		writeDetailError(w, http.StatusBadRequest, "链接不能为空")
		return
	}
	rCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	resolved, err := s.deps.CloudGuangya.ResolveOfflineResource(rCtx, rawURL)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "解析成功",
		Data:    resolved,
	})
}

func (s *Server) handleCloudGuangyaOfflineSubmit(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘未授权"})
		return
	}
	var req struct {
		URL      string   `json:"url"`
		URLs     []string `json:"urls"`
		ParentID string   `json:"parent_id"`
		SavePath string   `json:"save_path"`
		Name     string   `json:"name"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的请求体")
		return
	}

	links := make([]string, 0, len(req.URLs)+1)
	seen := make(map[string]struct{})
	addLink := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			s := strings.TrimSpace(line)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			links = append(links, s)
		}
	}
	addLink(req.URL)
	for _, u := range req.URLs {
		addLink(u)
	}
	if len(links) == 0 {
		writeDetailError(w, http.StatusBadRequest, "请提供至少一条磁力/ed2k/HTTP 链接")
		return
	}

	parentID := strings.TrimSpace(req.ParentID)
	savePath := strings.TrimSpace(req.SavePath)
	if parentID == "" && savePath != "" && savePath != "/" {
		pCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		dirItem, err := s.deps.CloudGuangya.EnsureFolder(pCtx, savePath)
		cancel()
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "创建/定位保存目录失败: " + err.Error()})
			return
		}
		if dirItem != nil {
			parentID = strings.TrimSpace(dirItem.FileID)
		}
	}

	submitted := make([]map[string]any, 0, len(links))
	failed := make([]map[string]any, 0)
	for _, link := range links {
		cCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		task, cerr := s.deps.CloudGuangya.CreateOfflineTask(cCtx, link, parentID, strings.TrimSpace(req.Name))
		cancel()
		if cerr != nil {
			failed = append(failed, map[string]any{"url": link, "reason": cerr.Error()})
			continue
		}
		item := map[string]any{"url": link}
		if task != nil {
			item["task_id"] = task.TaskID
			item["name"] = task.FileName
			item["size"] = task.TotalSize
		}
		submitted = append(submitted, item)
	}

	msg := fmt.Sprintf("已提交 %d 条光鸭云添加任务", len(submitted))
	if len(failed) > 0 {
		msg = fmt.Sprintf("提交成功 %d 条，失败 %d 条", len(submitted), len(failed))
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: len(submitted) > 0,
		Message: msg,
		Data: map[string]any{
			"submitted": submitted,
			"failed":    failed,
		},
	})
}

func (s *Server) handleCloudGuangyaOfflineTasks(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":    true,
			"configured": false,
			"tasks":      []any{},
			"total":      0,
		})
		return
	}
	page, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page")))
	size, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("size")))
	if page < 1 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 50
	}
	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tasks, total, err := s.deps.CloudGuangya.ListOfflineTasks(tCtx, page, size, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":    false,
			"configured": true,
			"message":    err.Error(),
			"tasks":      []any{},
			"total":      0,
		})
		return
	}
	if tasks == nil {
		tasks = []cloudguangya.OfflineTask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"configured": true,
		"tasks":      tasks,
		"total":      total,
		"page":       page,
		"size":       size,
	})
}

func (s *Server) handleCloudGuangyaOfflineRetry(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘未授权"})
		return
	}
	var req struct {
		Statuses []int `json:"statuses"`
	}
	_ = decodeJSONBody(r, &req)
	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.deps.CloudGuangya.RetryOfflineTasks(tCtx, req.Statuses); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已重新发起失败的光鸭云添加任务"})
}

func (s *Server) handleCloudGuangyaOfflineDelete(w http.ResponseWriter, r *http.Request) {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘未授权"})
		return
	}
	var req struct {
		TaskIDs    []string `json:"task_ids"`
		TaskID     string   `json:"task_id"`
		DeleteFile bool     `json:"delete_file"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	ids := append([]string{}, req.TaskIDs...)
	if strings.TrimSpace(req.TaskID) != "" {
		ids = append(ids, strings.TrimSpace(req.TaskID))
	}
	if len(ids) == 0 {
		writeDetailError(w, http.StatusBadRequest, "缺少 task_ids")
		return
	}
	tCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.deps.CloudGuangya.DeleteOfflineTasks(tCtx, ids, req.DeleteFile); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已删除光鸭云添加任务"})
}
