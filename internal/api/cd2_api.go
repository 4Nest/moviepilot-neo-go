package api

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
)

// cloudCD2StoredEnv 读取 CD2 相关已保存配置（Env:<KEY> / <KEY> / 进程环境变量）。
func (s *Server) cloudCD2StoredEnv(ctx context.Context, key string) string {
	if s.deps.DB != nil {
		for _, k := range []string{"Env:" + key, key} {
			if raw, ok, err := s.deps.DB.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if str := strings.TrimSpace(cloudStrVal(raw)); str != "" {
					return str
				}
			}
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

// handleCloud115CD2Test 用已保存配置（或请求里未脱敏的草稿值）测试 CD2 gRPC 连接并返回探测摘要。
func (s *Server) handleCloud115CD2Test(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Addr  string `json:"addr"`
		Token string `json:"token"`
		Root  string `json:"root"`
	}
	_ = decodeJSONBody(r, &req)
	ctx := r.Context()
	addr := strings.TrimSpace(req.Addr)
	token := strings.TrimSpace(req.Token)
	root := strings.TrimSpace(req.Root)
	if addr == "" || isMaskedCloudSecret(addr) {
		addr = s.cloudCD2StoredEnv(ctx, "U115_CD2_ADDR")
	}
	if token == "" || isMaskedCloudSecret(token) {
		token = s.cloudCD2StoredEnv(ctx, "U115_CD2_TOKEN")
	}
	if root == "" || isMaskedCloudSecret(root) {
		root = s.cloudCD2StoredEnv(ctx, "U115_CD2_ROOT")
	}
	if addr == "" {
		addr = "127.0.0.1:19798"
	}
	if root == "" {
		root = "/115open"
	}
	res, err := cloud115.ProbeCD2(ctx, cloud115.CD2Config{Enabled: true, Addr: addr, Token: token, Root: root})
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "CD2 连接失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "CD2 连接成功", Data: res})
}
