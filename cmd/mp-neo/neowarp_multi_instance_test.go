package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
	addrPorn := reserveNeoWarpTestAddr(t)
	cfg := mediaproxy.Config{
		Enabled:    true,
		ServerType: "emby",
		Instances: []mediaproxy.InstanceConfig{
			{
				ID: "main", Name: "主 Emby", ListenAddr: addrMain,
				ServerName: "Emby", ServerType: "emby", UpstreamURL: upstream.URL,
			},
			{
				ID: "porn", Name: "PornEmby", ListenAddr: addrPorn,
				ServerName: "PornEmby", ServerType: "emby", UpstreamURL: upstream.URL,
			},
		},
	}

	ctrl := newNeoWarpController("secret-multi", &mockDirectResolver{}, nil, nil, nil)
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
	for id, wantAddr := range map[string]string{"main": addrMain, "porn": addrPorn} {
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
	if byID["main"]["server_name"] != "Emby" || byID["porn"]["server_name"] != "PornEmby" {
		t.Fatalf("实例 server_name 映射异常: %+v / %+v", byID["main"], byID["porn"])
	}

	// 聚合 Metrics 可正常读取（两实例初始计数均为 0）。
	_ = ctrl.Metrics()

	if err := ctrl.Stop(context.Background()); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	if ctrl.Status()["running"] == true {
		t.Fatalf("Stop 后 Status.running 应为 false")
	}
}
