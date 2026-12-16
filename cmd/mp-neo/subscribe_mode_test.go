package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestResolveSubscribeModePrecedence(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:      tmpDir,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(app.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("停机失败: %v", errs)
		}
	}()

	// 1. 默认应为 rss
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "rss" {
		t.Fatalf("默认 subscribe_mode 应为 rss，实际=%q", got)
	}

	// 2. 仅配置 FilterSubscribeStrategy.subscribe_mode="spider" 时，不应被 defaultRuntimeEnv["SUBSCRIBE_MODE"]="rss" 遮蔽
	if err := app.DB.SetConfig(ctx, "FilterSubscribeStrategy", map[string]any{
		"subscribe_mode": "spider",
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "spider" {
		t.Fatalf("FilterSubscribeStrategy.subscribe_mode=spider 应生效，实际=%q", got)
	}
	if proj, err := app.Config.EnvProjection(ctx, true); err != nil {
		t.Fatalf("EnvProjection 失败: %v", err)
	} else if proj["SUBSCRIBE_MODE"] != "spider" {
		t.Fatalf("EnvProjection[SUBSCRIBE_MODE] 应与策略一致返回 spider，避免前端回填覆盖，实际=%v", proj["SUBSCRIBE_MODE"])
	}

	// 3. Env:SUBSCRIBE_MODE="rss" 优先级高于 FilterSubscribeStrategy
	if _, _, _, err := app.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_MODE": "rss"}); err != nil {
		t.Fatal(err)
	}
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "rss" {
		t.Fatalf("Env:SUBSCRIBE_MODE=rss 应覆盖策略配置，实际=%q", got)
	}

	// 4. Env:SUBSCRIBE_MODE="SPIDER" 大小写无关
	if _, _, _, err := app.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_MODE": " SPIDER "}); err != nil {
		t.Fatal(err)
	}
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "spider" {
		t.Fatalf("Env:SUBSCRIBE_MODE=' SPIDER ' 应解析为 spider，实际=%q", got)
	}
}

func TestJobSubscribeRefresh_RespectsSubscribeModeSpiderAndRSS(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	// 模拟从旧版 app.env 吸收 SUBSCRIBE_MODE=spider
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte("SUBSCRIBE_MODE=spider\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:      tmpDir,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(app.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("停机失败: %v", errs)
		}
	}()

	var (
		spiderHits atomic.Int32
		rssHits    atomic.Int32
	)
	mockSite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents.php":
			spiderHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><table class="torrents"><tbody>
<tr>
	<td class="rowfollow">TV</td>
	<td class="rowfollow"><table class="torrentname"><tr><td class="embedded">
		<a href="details.php?id=501" title="Spider.Refresh.Test.S01E01.2160p.WEB-DL.H265-Group">Spider Refresh</a>
		<img class="pro_free" /><br/>爬虫刷新测试 第01集
		<a href="download.php?id=501">DL</a>
	</td></tr></table></td>
	<td class="rowfollow"><span title="2026-12-16 12:00:00">1m</span></td>
	<td class="rowfollow">2.5 GB</td>
	<td class="rowfollow">42</td>
	<td class="rowfollow">3</td>
	<td class="rowfollow">10</td>
	<td class="rowfollow">Group</td>
</tr>
</tbody></table></body></html>`))
		case "/rss":
			rssHits.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>MockRSS</title>
  <item>
    <title>RSS.Refresh.Test.S01E01.1080p.WEB-DL</title>
    <description>RSS刷新测试</description>
    <enclosure url="https://mockspider.local/download.php?id=502" length="1024000" type="application/x-bittorrent" />
  </item>
</channel></rss>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSite.Close()

	// 站点刻意不配置 rss（模拟仅网页/API 站点），在 spider 模式下也必须参与定时刷新
	res, err := app.DB.Exec(ctx, `
		INSERT INTO site (name, domain, url, rss, pri, public, is_active)
		VALUES ('MockSpiderSite', 'mockspider.local', ?, '', 1, 1, 1)`,
		mockSite.URL+"/",
	)
	if err != nil {
		t.Fatal(err)
	}
	siteID, _ := res.LastInsertId()
	if err := app.DB.SetConfig(ctx, "RssSites", []int64{siteID}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.Exec(ctx, `
		INSERT INTO subscribe (name, year, type, tmdbid, season, total_episode, start_episode, lack_episode, state, date, last_update)
		VALUES ('Unrelated Show', '2026', '电视剧', 930888, 1, 4, 1, 4, 'R', '2026-12-16', '2026-12-16')`,
	); err != nil {
		t.Fatal(err)
	}

	// 1. Spider 模式执行：必须请求 /torrents.php 而非 /rss，且即使 rss 字段为空也参与抓取
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "spider" {
		t.Fatalf("app.env 吸收 SUBSCRIBE_MODE=spider 后应为 spider，实际=%q", got)
	}
	runSpider := app.Scheduler.RunNow(ctx, scheduler.JobSubscribeRefresh)
	if runSpider.Err != nil || runSpider.Status != "success" {
		t.Fatalf("Spider 模式 RunNow 失败: status=%s err=%v", runSpider.Status, runSpider.Err)
	}
	if spiderHits.Load() != 1 || rssHits.Load() != 0 {
		t.Fatalf("Spider 模式应仅请求列表页，实际 spiderHits=%d rssHits=%d", spiderHits.Load(), rssHits.Load())
	}

	// 2. 切回 RSS 模式并补全站点 rss 地址：应走 /rss 而不请求 /torrents.php
	if _, err := app.DB.Exec(ctx, `UPDATE site SET rss = ? WHERE id = ?`, mockSite.URL+"/rss", siteID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := app.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_MODE": "rss"}); err != nil {
		t.Fatal(err)
	}
	if got := resolveSubscribeMode(ctx, app.Config, app.DB); got != "rss" {
		t.Fatalf("切换 SUBSCRIBE_MODE=rss 后应为 rss，实际=%q", got)
	}
	runRSS := app.Scheduler.RunNow(ctx, scheduler.JobSubscribeRefresh)
	if runRSS.Err != nil || runRSS.Status != "success" {
		t.Fatalf("RSS 模式 RunNow 失败: status=%s err=%v", runRSS.Status, runRSS.Err)
	}
	if spiderHits.Load() != 1 || rssHits.Load() != 1 {
		t.Fatalf("切回 RSS 模式后应请求 /rss 且不再新增 Spider 请求，实际 spiderHits=%d rssHits=%d", spiderHits.Load(), rssHits.Load())
	}
}
