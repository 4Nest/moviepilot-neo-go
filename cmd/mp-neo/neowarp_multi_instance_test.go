package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
)

func reserveNeoWarpTestAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestNeoWarpControllerMultiInstanceLifecycle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	addrMain := reserveNeoWarpTestAddr(t)
	addrSecondary := reserveNeoWarpTestAddr(t)
	cfg := mediaproxy.Config{
		Enabled:    true,
		ServerType: "emby",
		Instances: []mediaproxy.InstanceConfig{
			{
				ID: "main", Name: "Emby 1", ListenAddr: addrMain,
				ServerName: "Emby", ServerType: "emby", UpstreamURL: upstream.URL,
			},
			{
				ID: "secondary", Name: "Emby2", ListenAddr: addrSecondary,
				ServerName: "Emby2", ServerType: "emby", UpstreamURL: upstream.URL,
			},
		},
	}

	reg := cache.NewRegistry()
	ctrl := newNeoWarpController("secret-multi", &mockDirectResolver{}, nil, nil, nil)
	ctrl.SetCacheRegistry(reg)
	if err := ctrl.Start(context.Background(), cfg); err != nil {
		t.Fatalf("多实例启动失败: %v", err)
	}
	defer func() { _ = ctrl.Stop(context.Background()) }()

	status := ctrl.Status()
	if status["running"] != true {
		t.Fatalf("多实例 Status.running 应为 true: %+v", status)
	}
	rawList, ok := status["instances"].([]map[string]any)
	if !ok || len(rawList) != 2 {
		t.Fatalf("Status.instances 应返回 2 个实例，got=%T %v", status["instances"], status["instances"])
	}
	byID := make(map[string]map[string]any, len(rawList))
	for _, item := range rawList {
		byID[item["id"].(string)] = item
	}
	for id, wantAddr := range map[string]string{"main": addrMain, "secondary": addrSecondary} {
		item, exists := byID[id]
		if !exists {
			t.Fatalf("Status 缺少实例 %s: %+v", id, rawList)
		}
		if item["listen_addr"] != wantAddr || item["running"] != true {
			t.Fatalf("实例 %s 状态异常: %+v", id, item)
		}
		conn, err := net.DialTimeout("tcp", wantAddr, time.Second)
		if err != nil {
			t.Fatalf("实例 %s 端口 %s 未实际监听: %v", id, wantAddr, err)
		}
		_ = conn.Close()
	}
	if byID["main"]["server_name"] != "Emby" || byID["secondary"]["server_name"] != "Emby2" {
		t.Fatalf("实例 server_name 映射异常: %+v / %+v", byID["main"], byID["secondary"])
	}

	// 多实例注册到同一 cache.Registry 必须产生各自的桶名，不得后者覆盖前者。
	if snap := reg.Snapshot(); len(snap) != 6 {
		t.Fatalf("多实例应注册 6 个互不覆盖的缓存桶，实际=%d: %+v", len(snap), snap)
	} else {
		seen := map[string]bool{}
		for _, b := range snap {
			if seen[b.Name] {
				t.Fatalf("缓存桶名重复: %s", b.Name)
			}
			seen[b.Name] = true
		}
	}

	// 聚合 Metrics 可正常读取（两实例初始计数均为 0）。
	_ = ctrl.Metrics()

	if err := ctrl.Stop(context.Background()); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	if ctrl.Status()["running"] == true {
		t.Fatalf("Stop 后 Status.running 应为 false")
	}
	if snap := reg.Snapshot(); len(snap) != 0 {
		t.Fatalf("Stop 后应注销全部缓存桶，实际=%d", len(snap))
	}
}

func TestNeoWarpControllerStopNilContextDoesNotPanic(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer upstream.Close()
	cfg := mediaproxy.Config{Enabled: true, ServerType: "emby", Instances: []mediaproxy.InstanceConfig{{
		ID: "only", ListenAddr: reserveNeoWarpTestAddr(t), ServerName: "Emby", ServerType: "emby", UpstreamURL: upstream.URL,
	}}}
	ctrl := newNeoWarpController("secret-nil", &mockDirectResolver{}, nil, nil, nil)
	if err := ctrl.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Stop(nil); err != nil { // 不得因 nil ctx 的 ctx.Done() panic
		t.Fatalf("Stop(nil) 失败: %v", err)
	}
}
