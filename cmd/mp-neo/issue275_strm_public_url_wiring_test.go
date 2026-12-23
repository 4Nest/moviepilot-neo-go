package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// TestSelectPreferredLANIPv4_FiltersContainerAndVirtualIfaces 验证：
// 1. 宿主机存在物理网卡与 docker0/br-*/veth* 容器桥接网卡时，优先选中非容器物理网卡；
// 2. 容器内仅存在 eth0 (172.17.0.2) 时保持同网段非 127.0.0.1 兜底；
// 3. 仅有虚拟/桥接网卡时仍回退至非回环 IPv4 而不破坏直连。
func TestSelectPreferredLANIPv4_FiltersContainerAndVirtualIfaces(t *testing.T) {
	up := net.FlagUp
	got := selectPreferredLANIPv4([]lanIfaceCandidate{
		{Name: "lo", Flags: up | net.FlagLoopback, IPs: []net.IP{net.ParseIP("127.0.0.1")}},
		{Name: "docker0", Flags: up, IPs: []net.IP{net.ParseIP("172.17.0.1")}},
		{Name: "br-9a8b7c6d", Flags: up, IPs: []net.IP{net.ParseIP("172.18.0.1")}},
		{Name: "veth123456", Flags: up, IPs: []net.IP{net.ParseIP("172.19.0.5")}},
		{Name: "cni0", Flags: up, IPs: []net.IP{net.ParseIP("10.244.0.1")}},
		{Name: "flannel.1", Flags: up, IPs: []net.IP{net.ParseIP("10.244.1.0")}},
		{Name: "eth0", Flags: up, IPs: []net.IP{net.ParseIP("203.0.113.10")}},
	})
	if got != "203.0.113.10" {
		t.Fatalf("应过滤 docker0/br-*/veth*/cni*/flannel* 并优先选物理网卡，实际=%q", got)
	}

	// 容器内仅有 eth0 的 Docker bridge IP 时保留非 127.0.0.1 兜底
	gotContainer := selectPreferredLANIPv4([]lanIfaceCandidate{
		{Name: "lo", Flags: up | net.FlagLoopback, IPs: []net.IP{net.ParseIP("127.0.0.1")}},
		{Name: "eth0", Flags: up, IPs: []net.IP{net.ParseIP("172.17.0.2")}},
	})
	if gotContainer != "172.17.0.2" {
		t.Fatalf("容器内仅 eth0 时应保留非 127.0.0.1 兜底，实际=%q", gotContainer)
	}

	// 全为虚拟桥接网卡时兜底返回首个非回环 IPv4
	gotVirtualOnly := selectPreferredLANIPv4([]lanIfaceCandidate{
		{Name: "docker0", Flags: up, IPs: []net.IP{net.ParseIP("172.17.0.1")}},
	})
	if gotVirtualOnly != "172.17.0.1" {
		t.Fatalf("仅有虚拟网卡时应回退首个可用非回环 IPv4，实际=%q", gotVirtualOnly)
	}
}

// TestWarnFallbackRedirectBaseIfNeeded 验证：
// 1. 落回 fallback 且为 Docker bridge / 私网 / 回环地址时输出清晰 WARN 日志；
// 2. 显式配置 MP_PUBLIC_URL / APP_DOMAIN 或 fallback 为公网地址时不输出误报 WARN。
func TestWarnFallbackRedirectBaseIfNeeded(t *testing.T) {
	ctx := context.Background()

	runCase := func(cfg api.StrmRuntimeConfig, inContainer bool) string {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		warnFallbackRedirectBaseWithEnv(ctx, cfg, inContainer, logger)
		return buf.String()
	}

	// 1. Docker bridge 内网地址回退 -> 输出 WARN
	out := runCase(api.StrmRuntimeConfig{
		EffectiveRedirectURL:  "http://172.17.0.2:3000/redirect",
		EffectiveRedirectBase: "http://172.17.0.2:3000/redirect",
		RedirectBaseSource:    api.RedirectBaseSourceFallback,
	}, true)
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, "MP_PUBLIC_URL") || !strings.Contains(out, "APP_DOMAIN") || !strings.Contains(out, `"docker_bridge_subnet":true`) {
		t.Fatalf("Docker bridge fallback 应输出包含 MP_PUBLIC_URL/APP_DOMAIN 的 WARN 日志，实际=%s", out)
	}

	// 2. 私网 10.0.0.2 与回环 127.0.0.1 回退 -> 均输出 WARN
	for _, base := range []string{"http://10.0.0.2:3000/redirect", "http://127.0.0.1:3801/redirect"} {
		outPriv := runCase(api.StrmRuntimeConfig{
			EffectiveRedirectURL:  base,
			EffectiveRedirectBase: base,
			RedirectBaseSource:    api.RedirectBaseSourceFallback,
		}, false)
		if !strings.Contains(outPriv, `"level":"WARN"`) {
			t.Fatalf("私网/回环 fallback=%q 应输出 WARN 日志，实际=%s", base, outPriv)
		}
	}

	// 3. 已配置 MP_PUBLIC_URL / APP_DOMAIN -> 不输出 WARN
	for _, src := range []string{api.RedirectBaseSourceMPPublicURL, api.RedirectBaseSourceAppDomain} {
		outCfg := runCase(api.StrmRuntimeConfig{
			EffectiveRedirectURL:  "https://mp.example.com/redirect",
			EffectiveRedirectBase: "https://mp.example.com/redirect",
			RedirectBaseSource:    src,
		}, true)
		if strings.TrimSpace(outCfg) != "" {
			t.Fatalf("显式配置 source=%q 不应输出 fallback WARN，实际=%s", src, outCfg)
		}
	}

	// 4. fallback 但探测为公网 IP -> 不输出内网 WARN
	outPub := runCase(api.StrmRuntimeConfig{
		EffectiveRedirectURL:  "http://203.0.113.10:3000/redirect",
		EffectiveRedirectBase: "http://203.0.113.10:3000/redirect",
		RedirectBaseSource:    api.RedirectBaseSourceFallback,
	}, false)
	if strings.TrimSpace(outPub) != "" {
		t.Fatalf("公网 IP fallback 不应输出内网 WARN，实际=%s", outPub)
	}
}

// TestBuildApp_AppDomainHotReloadAndStartupFallbackWarn 验证完整 BuildApp 装配链路：
// 1. 未显式配置对外地址且 HOST=127.0.0.1 时，启动在 ScopeSystem 日志输出 fallback WARN；
// 2. 运行中通过 POST /api/v1/system/env 修改 APP_DOMAIN，bindConfigHotReload 触发 applyStrmRuntimeConfig 热重载，
//    app.StrmWriter 写入的新 .strm 立即生效为新 APP_DOMAIN 基址。
func TestBuildApp_AppDomainHotReloadAndStartupFallbackWarn(t *testing.T) {
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PORT", "3801")
	t.Setenv("MP_PUBLIC_URL", "")
	t.Setenv("PUBLIC_URL", "")
	t.Setenv("APP_DOMAIN", "")

	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	// 1. 验证启动时在 ScopeSystem 记录了 fallback WARN 日志
	logRes, err := app.Logs.Query(domain.LogQueryParams{
		Scope: domain.ScopeSystem,
		Level: "WARN",
		Limit: 100,
	})
	if err != nil {
		t.Fatalf("查询系统日志失败: %v", err)
	}
	foundWarn := false
	for _, entry := range logRes.Items {
		if strings.Contains(entry.Message, "STRM 重定向基址未显式配置") && strings.Contains(entry.Message, "MP_PUBLIC_URL") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("未在启动系统日志中发现 STRM fallback WARN 提示，日志条目数=%d", len(logRes.Items))
	}

	// 2. 通过 POST /api/v1/system/env 热更新 APP_DOMAIN，验证 bindConfigHotReload 触发 StrmWriter 立即切换基址
	resp := authReq(http.MethodPost, "/api/v1/system/env", map[string]any{
		"APP_DOMAIN": "https://media.example.com/",
	})
	var envOut map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&envOut)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || envOut["success"] != true {
		t.Fatalf("POST /api/v1/system/env 更新 APP_DOMAIN 失败: status=%d body=%+v", resp.StatusCode, envOut)
	}

	// 轮询等待异步 EventBus 热重载落地，并验证实际写出 .strm 的基址
	rel, _ := domain.NewMediaRelPath("Movies/HotReload (2025)/HotReload (2025).mkv")
	deadline := time.Now().Add(3 * time.Second)
	var lastContent string
	for time.Now().Before(deadline) {
		res, werr := app.StrmWriter.WriteAtomic(ctx, strm.WriteInput{
			MediaRelPath:   rel,
			StorageSlug:    "u115",
			PickCode:       "pc_hotreload_appdomain",
			CloudPath:      "/media/Movies/HotReload (2025)/HotReload (2025).mkv",
			Source:         "organize",
			CloudUploaded:  true,
			ForceOverwrite: true,
		})
		if werr == nil {
			lastContent = strings.TrimSpace(res.Content)
			if strings.HasPrefix(lastContent, "https://media.example.com/redirect/") {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("更新 APP_DOMAIN 后 StrmWriter 未热更新基址，实际写入=%q", lastContent)
}
