package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestDownloadProxyClientPool_HotReload(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "dl_proxy_pool.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfgMgr := config.NewManager(boot, database)

	pool := newDownloadProxyClientPool(cfgMgr, database)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.m-team.cc/api/torrent/genDlToken?id=1", nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 未配置 PROXY_HOST：useProxy=true 与 false 均直连
	directTr := pool.newClient(ctx, false).Transport.(*http.Transport)
	if directTr.Proxy != nil {
		pu, _ := directTr.Proxy(req)
		if pu != nil {
			t.Fatalf("useProxy=false 时不应走代理，实际=%v", pu)
		}
	}
	proxyTrEmpty := pool.newClient(ctx, true).Transport.(*http.Transport)
	if proxyTrEmpty.Proxy != nil {
		pu, _ := proxyTrEmpty.Proxy(req)
		if pu != nil {
			t.Fatalf("PROXY_HOST 为空时不应走代理，实际=%v", pu)
		}
	}

	// 2. 配置 PROXY_HOST（无 scheme 兼容）：useProxy=true 立即生效，useProxy=false 仍直连
	proxySrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer proxySrv1.Close()
	hostPort1 := proxySrv1.Listener.Addr().String()
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": hostPort1}); err != nil {
		t.Fatal(err)
	}
	proxyTr1 := pool.newClient(ctx, true).Transport.(*http.Transport)
	pu1, err := proxyTr1.Proxy(req)
	if err != nil || pu1 == nil || pu1.Host != hostPort1 {
		t.Fatalf("期望命中 PROXY_HOST=%s，实际 pu=%v err=%v", hostPort1, pu1, err)
	}
	if tr := pool.newClient(ctx, false).Transport.(*http.Transport); tr.Proxy != nil {
		if pu, _ := tr.Proxy(req); pu != nil {
			t.Fatalf("PROXY_HOST 配置后 useProxy=false 仍应直连，实际=%v", pu)
		}
	}

	// 3. 再次读取复用同一个 cached transport
	if got := pool.newClient(ctx, true).Transport.(*http.Transport); got != proxyTr1 {
		t.Fatalf("PROXY_HOST 未变时应复用同一代理 Transport")
	}

	// 4. 热更新变更 PROXY_HOST -> 重建 Transport 指向新代理
	proxySrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer proxySrv2.Close()
	hostPort2 := proxySrv2.Listener.Addr().String()
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": "http://" + hostPort2}); err != nil {
		t.Fatal(err)
	}
	proxyTr2 := pool.newClient(ctx, true).Transport.(*http.Transport)
	if proxyTr2 == proxyTr1 {
		t.Fatalf("PROXY_HOST 变更后必须重建代理 Transport")
	}
	pu2, err := proxyTr2.Proxy(req)
	if err != nil || pu2 == nil || pu2.Host != hostPort2 {
		t.Fatalf("期望热更新命中 PROXY_HOST=%s，实际 pu=%v err=%v", hostPort2, pu2, err)
	}

	// 5. 清空 PROXY_HOST -> 回退直连
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": ""}); err != nil {
		t.Fatal(err)
	}
	proxyTrCleared := pool.newClient(ctx, true).Transport.(*http.Transport)
	if proxyTrCleared.Proxy != nil {
		pu, _ := proxyTrCleared.Proxy(req)
		if pu != nil {
			t.Fatalf("清空 PROXY_HOST 后应回退直连，实际=%v", pu)
		}
	}
}
