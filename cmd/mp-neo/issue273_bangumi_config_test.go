package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestApplyMetadataHTTPAndDomainConfigBangumiTimeoutAndProxyReload(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: t.TempDir() + "/test.db"})
	if err != nil {
		t.Fatalf("db.Open 失败: %v", err)
	}
	defer database.Close()
	cfgMgr := config.NewManager(&config.BootstrapConfig{}, database)

	var (
		mu       sync.Mutex
		proxied1 []string
		proxied2 []string
	)
	makeMockProxy := func(bucket *[]string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			*bucket = append(*bucket, r.URL.String())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": 400602, "name": "Frieren", "name_cn": "葬送的芙莉莲"},
				},
			})
		}))
	}
	proxy1 := makeMockProxy(&proxied1)
	defer proxy1.Close()
	proxy2 := makeMockProxy(&proxied2)
	defer proxy2.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{})
	tvdbCli := metadata.NewTVDBClient(metadata.TVDBConfig{})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{})
	bangumiCli := metadata.NewBangumiClient(metadata.BangumiConfig{BaseURL: "http://api.bgm.example"})
	anilistCli := metadata.NewAniListClient(metadata.AniListConfig{})
	defer tmdbCli.Close()
	defer doubanCli.Close()

	// 1. 首次装配 PROXY_HOST = proxy1
	if err := database.SetConfig(ctx, "PROXY_HOST", proxy1.URL); err != nil {
		t.Fatalf("写入 PROXY_HOST(proxy1) 失败: %v", err)
	}
	applyMetadataHTTPAndDomainConfig(ctx, cfgMgr, database, tmdbCli, tvdbCli, doubanCli, bangumiCli, anilistCli)

	if metadata.DefaultBangumiHTTPTimeout != 30*time.Second {
		t.Fatalf("DefaultBangumiHTTPTimeout 应为 30s，实际=%v", metadata.DefaultBangumiHTTPTimeout)
	}
	if got := bangumiCli.HTTPTimeout(); got != metadata.DefaultBangumiHTTPTimeout {
		t.Fatalf("bangumiCli 注入超时应为 30s，实际=%v", got)
	}
	// 验证 buildMetadataHTTPClient 15s 客户端契约未被破坏（douban / anilist 维持 15s）
	cli15 := buildMetadataHTTPClient(ctx, cfgMgr, database, 15*time.Second)
	if cli15.Timeout != 15*time.Second {
		t.Fatalf("15s 元数据客户端超时异常: %v", cli15.Timeout)
	}

	items, err := bangumiCli.BrowseSubjects(ctx, 2, "", "rank", 0, 20, 0)
	if err != nil || len(items) != 1 || items[0].BangumiID != 400602 {
		t.Fatalf("通过 proxy1 请求 Bangumi 失败: items=%+v err=%v", items, err)
	}
	mu.Lock()
	got1 := append([]string(nil), proxied1...)
	mu.Unlock()
	if len(got1) == 0 || !strings.Contains(got1[0], "api.bgm.example/v0/subjects") {
		t.Fatalf("Bangumi 请求未命中 proxy1，实际=%v", got1)
	}

	// 2. 热更新 PROXY_HOST = proxy2 后重新装配，应立即切换代理且保持 30s 超时
	if err := database.SetConfig(ctx, "PROXY_HOST", proxy2.URL); err != nil {
		t.Fatalf("更新 PROXY_HOST(proxy2) 失败: %v", err)
	}
	applyMetadataHTTPAndDomainConfig(ctx, cfgMgr, database, tmdbCli, tvdbCli, doubanCli, bangumiCli, anilistCli)

	if got := bangumiCli.HTTPTimeout(); got != 30*time.Second {
		t.Fatalf("热重载后 bangumiCli 超时应保持 30s，实际=%v", got)
	}
	items, err = bangumiCli.BrowseSubjects(ctx, 2, "", "rank", 0, 20, 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("热重载切换 proxy2 后请求 Bangumi 失败: items=%+v err=%v", items, err)
	}
	mu.Lock()
	got2 := append([]string(nil), proxied2...)
	mu.Unlock()
	if len(got2) == 0 || !strings.Contains(got2[0], "api.bgm.example/v0/subjects") {
		t.Fatalf("热重载后 Bangumi 请求未切换至 proxy2，实际=%v", got2)
	}
}
