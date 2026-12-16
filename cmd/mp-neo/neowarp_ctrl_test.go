package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
)

func TestNeoWarpController_CacheRegistryHotReloadAndFailedBindPreservesBuckets(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	reg := cache.NewRegistry()
	ctrl := newNeoWarpController("secret-nw", &mockDirectResolver{}, nil, nil, nil)
	ctrl.SetCacheRegistry(reg)
	defer func() { _ = ctrl.Stop(context.Background()) }()

	cfg := mediaproxy.Config{
		Enabled:     true,
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	}
	if err := ctrl.Start(context.Background(), cfg); err != nil {
		t.Fatalf("首次启动失败: %v", err)
	}
	if snap := reg.Snapshot(); len(snap) != 3 {
		t.Fatalf("启动后期望注册 3 个分区，实际=%d", len(snap))
	}

	// 切换到被占用端口失败时，旧实例与 3 个缓存分区应完好保留
	occ, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()

	badCfg := cfg
	badCfg.ListenAddr = occ.Addr().String()
	if err := ctrl.Start(context.Background(), badCfg); err == nil {
		t.Fatalf("切换到已占用端口应失败")
	}
	if !ctrl.Status()["running"].(bool) {
		t.Fatalf("切换到已占用端口失败后旧实例应保持运行")
	}
	if snap := reg.Snapshot(); len(snap) != 3 {
		t.Fatalf("失败切换后应保留 3 个缓存分区，实际=%d", len(snap))
	}

	// 运行期间热替换 Registry
	reg2 := cache.NewRegistry()
	ctrl.SetCacheRegistry(reg2)
	if len(reg.Snapshot()) != 0 || len(reg2.Snapshot()) != 3 {
		t.Fatalf("热替换 Registry 异常: old=%d new=%d", len(reg.Snapshot()), len(reg2.Snapshot()))
	}

	// 并发 Start / Stop / SetCacheRegistry 压测验证 opMu 串行无竞态
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			switch id % 3 {
			case 0:
				_ = ctrl.Start(context.Background(), cfg)
			case 1:
				ctrl.SetCacheRegistry(reg2)
			default:
				_ = ctrl.Stop(context.Background())
			}
		}(i)
	}
	wg.Wait()

	if err := ctrl.Stop(context.Background()); err != nil {
		t.Fatalf("Stop 失败: %v", err)
	}
	if len(reg2.Snapshot()) != 0 {
		t.Fatalf("Stop 后应清空全部注册分区，残留=%+v", reg2.Snapshot())
	}
}
