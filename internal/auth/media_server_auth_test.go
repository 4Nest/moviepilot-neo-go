package auth_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type stubMediaServerAuth struct {
	users   map[string]struct{ password, canonical, id, server, channel string }
	called  int
	lastUsr string
}

func (s *stubMediaServerAuth) AuthenticateUser(_ context.Context, username, password string) (*domain.MediaServerAuthResult, error) {
	s.called++
	s.lastUsr = username
	for k, u := range s.users {
		if strings.EqualFold(k, username) && u.password == password && password != "" {
			return &domain.MediaServerAuthResult{
				ServerName:    u.server,
				ServerType:    strings.ToLower(u.channel),
				Channel:       u.channel,
				UserID:        u.id,
				CanonicalName: u.canonical,
			}, nil
		}
	}
	return nil, errors.New("emby auth failed")
}

type captureAuthHook struct {
	allow       bool
	reason      string
	called      int
	lastUser    string
	lastChannel string
	lastService string
}

func (h *captureAuthHook) InvokeAuthIntercept(_ context.Context, username string, _ bool, _ string, extra map[string]any) domain.HookDecision {
	h.called++
	h.lastUser = username
	if extra != nil {
		h.lastChannel, _ = extra["channel"].(string)
		h.lastService, _ = extra["service"].(string)
	}
	return domain.HookDecision{Allow: h.allow, Reason: h.reason}
}

func (h *captureAuthHook) InvokeSubscribeIntercept(_ context.Context, _ string, _ bool, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func TestMediaServerAuxiliaryAuth_AndSecurityGuards(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "user.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	cfg := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		SecretKey:                        "aux_auth_secret_001",
		ResourceSecretKey:                "aux_auth_res_001",
		APIToken:                         "aux_auth_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}

	hook := &captureAuthHook{allow: true}
	ms := &stubMediaServerAuth{
		users: map[string]struct{ password, canonical, id, server, channel string }{
			"emby_new":  {password: "EmbyPass123", canonical: "EmbyNew", id: "emby-u1", server: "Emby", channel: "Emby"},
			"existing":  {password: "EmbyExisting123", canonical: "existing", id: "emby-u2", server: "Emby", channel: "Emby"},
			"disabled":  {password: "DisabledPass123", canonical: "disabled", id: "emby-u3", server: "Emby", channel: "Emby"},
			"admin":     {password: "EmbyAdminPass", canonical: "admin", id: "emby-adm", server: "Emby", channel: "Emby"},
			"blocked":   {password: "BlockedPass123", canonical: "BlockedUser", id: "emby-u4", server: "Emby", channel: "Emby"},
			"empty_pwd": {password: "", canonical: "EmptyPwd", id: "emby-u5", server: "Emby", channel: "Emby"},
		},
	}

	svc := auth.NewService(cfg, d, nil, hook, nil)
	svc.SetMediaServerAuth(ms)
	if err := svc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Emby 新用户首次登录：自动放行并同步落库为普通活跃用户，Hook 收到 channel=Emby / service=Emby
	u, err := svc.Authenticate(ctx, "emby_new", "EmbyPass123", "", "192.168.2.50")
	if err != nil || u == nil {
		t.Fatalf("Emby 新用户首次登录应成功，实际 err=%v", err)
	}
	if u.Name != "EmbyNew" || u.IsSuperuser || !u.IsActive {
		t.Fatalf("同步创建的本地用户属性异常: %+v", u)
	}
	if hook.lastChannel != "Emby" || hook.lastService != "Emby" || hook.lastUser != "EmbyNew" {
		t.Fatalf("auth.intercept 未透传 Emby 渠道上下文: channel=%q service=%q user=%q", hook.lastChannel, hook.lastService, hook.lastUser)
	}

	// 2. 已存在本地普通用户（本地密码为旧占位哈希）：用 Emby 密码无缝登录且复用原本地 user.ID
	oldHash, _ := auth.HashPassword("LegacyPlaceholderPwd!")
	existingCreated, err := d.CreateUser(ctx, &db.User{Name: "existing", HashedPassword: oldHash, IsActive: true, IsSuperuser: false})
	if err != nil {
		t.Fatal(err)
	}
	uExisting, err := svc.Authenticate(ctx, "existing", "EmbyExisting123", "", "192.168.2.51")
	if err != nil || uExisting == nil || uExisting.ID != existingCreated.ID {
		t.Fatalf("已有本地普通用户应通过 Emby 辅助认证并复用 ID=%d，实际 user=%+v err=%v", existingCreated.ID, uExisting, err)
	}
	if src, _ := uExisting.Settings["auth_source"].(string); src != "emby" {
		t.Fatalf("存量用户经 Emby 登录后应自动回填 auth_source=emby，实际=%+v", uExisting.Settings)
	}

	// 3. auth.intercept 拦截拒绝：返回 AccessDeniedError 且绝不自动落库创建本地账号
	hook.allow = false
	hook.reason = "用户不在允许登录白名单中"
	_, err = svc.Authenticate(ctx, "blocked", "BlockedPass123", "", "192.168.2.52")
	var denied *auth.AccessDeniedError
	if !errors.As(err, &denied) || denied.Reason != "用户不在允许登录白名单中" {
		t.Fatalf("期望 AccessDeniedError(白名单拒绝)，实际 err=%v", err)
	}
	if ghost, _ := d.GetUserByName(ctx, "BlockedUser"); ghost != nil {
		t.Fatalf("被 auth.intercept 拦截的 Emby 用户严禁落库建号，实际=%+v", ghost)
	}
	hook.allow = true

	// 4. 本地已禁用账号严禁被 Emby 密码绕过恢复登录
	disHash, _ := auth.HashPassword("SomeLocalPwd!")
	if _, err := d.CreateUser(ctx, &db.User{Name: "disabled", HashedPassword: disHash, IsActive: false, IsSuperuser: false}); err != nil {
		t.Fatal(err)
	}
	beforeCalls := ms.called
	if _, err := svc.Authenticate(ctx, "disabled", "DisabledPass123", "", "192.168.2.53"); err == nil {
		t.Fatalf("本地已禁用用户严禁通过 Emby 辅助认证登录")
	}
	if ms.called != beforeCalls {
		t.Fatalf("本地已禁用用户应直接短路拒绝，不应调用媒体服务器认证")
	}

	// 5. 本地超管密码错误时严禁回退 Emby 同名账号接管管理员权限
	beforeCalls = ms.called
	if _, err := svc.Authenticate(ctx, "admin", "EmbyAdminPass", "", "192.168.2.54"); err == nil {
		t.Fatalf("超管密码错误严禁回退 Emby 辅助认证")
	}
	if ms.called != beforeCalls {
		t.Fatalf("超管账号不应触发媒体服务器辅助认证调用")
	}

	// 6. 空密码严禁触发辅助认证
	beforeCalls = ms.called
	if _, err := svc.Authenticate(ctx, "empty_pwd", "", "", "192.168.2.55"); err == nil {
		t.Fatalf("空密码严禁通过辅助认证")
	}
	if ms.called != beforeCalls {
		t.Fatalf("空密码不应触发媒体服务器辅助认证调用")
	}
}
