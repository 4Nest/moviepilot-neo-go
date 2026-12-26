package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestBatch7D_H10R3005_RetryTransferHistoryCompatibleWithOrganizeMode 验证历史失败记录 Mode=="organize"
// 在 RetryTransferHistoryByID 与 /api/v1/transfer/manual 不再返回 400 "不支持的整理模式: organize"，
// 同时保留非法模式 400 校验与敏感路径守卫。
func TestBatch7D_H10R3005_RetryTransferHistoryCompatibleWithOrganizeMode(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "batch7d_retry.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(tmpDir, "downloads", "TestShow.S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 历史遗留 Mode="organize" 失败记录
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, errmsg, date)
		 VALUES (?, 'local', '', 'local', 'organize', '电视剧', 'TestShow', 998877, 'S01', 'E01', 0, '模拟失败', '2026-12-20 10:00:00')`,
		srcFile,
	); err != nil {
		t.Fatalf("插入失败整理历史记录失败: %v", err)
	}
	// 2. 敏感路径（路径穿越）历史记录：即便 Mode="organize" 仍须被安全路径守卫拦截
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, errmsg, date)
		 VALUES ('/etc/passwd', 'local', '', 'local', 'organize', '电影', 'Bad', 1, '', '', 0, '模拟失败', '2026-12-20 10:01:00')`,
	); err != nil {
		t.Fatalf("插入敏感路径整理历史失败: %v", err)
	}

	list, total, err := database.ListTransferHistory(ctx, "", nil, 1, 10)
	if err != nil || total != 2 || len(list) != 2 {
		t.Fatalf("查询整理历史失败: total=%d len=%d err=%v", total, len(list), err)
	}
	var normalID, badPathID int64
	for _, rec := range list {
		if rec.Src == srcFile {
			normalID = rec.ID
		} else {
			badPathID = rec.ID
		}
	}

	srv := &Server{
		deps: Dependencies{
			DB: database,
		},
	}

	// 正常 Mode=="organize" 历史记录：绝不再报 "不支持的整理模式: organize"（无 TransferChain 时走到后续未就绪分支，证明已通过模式校验）
	_, retryErr := srv.RetryTransferHistoryByID(ctx, normalID)
	if retryErr != nil && strings.Contains(retryErr.Error(), "不支持的整理模式") {
		t.Fatalf("Mode=organize 不应再被模式校验拦截: %v", retryErr)
	}

	// 敏感路径记录仍须被安全路径守卫拒绝，绝不降级
	if _, badErr := srv.RetryTransferHistoryByID(ctx, badPathID); badErr == nil || !strings.Contains(badErr.Error(), "非法的源文件路径") {
		t.Fatalf("敏感路径记录应被安全路径守卫拒绝，实际 err=%v", badErr)
	}

	// 未知非法模式仍必须严格返回 400（维持 BUG-067 约束）
	badModeBody, _ := json.Marshal(map[string]any{
		"src":           srcFile,
		"src_storage":   "local",
		"transfer_type": "totally_invalid_mode",
	})
	recBadMode := httptest.NewRecorder()
	srv.handleManualTransfer(recBadMode, httptest.NewRequest(http.MethodPost, "/api/v1/transfer/manual", bytes.NewReader(badModeBody)))
	if recBadMode.Code != http.StatusBadRequest || !strings.Contains(recBadMode.Body.String(), "不支持的整理模式") {
		t.Fatalf("非法整理模式应继续返回 400，实际 status=%d body=%s", recBadMode.Code, recBadMode.Body.String())
	}
}

// TestBatch7D_H10R3006_ManualScrapePublishesMediaScrapedEvent 验证手动刮削 API 成功落盘后向 EventBus 发布 media.scraped 事件。
func TestBatch7D_H10R3006_ManualScrapePublishesMediaScrapedEvent(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "batch7d_manual_scrape.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	bus := eventbus.New(16)
	defer bus.Close()

	var mu sync.Mutex
	var gotEvents []domain.Event
	unsub := bus.Subscribe(domain.EventMediaScraped, func(_ context.Context, ev domain.Event) {
		mu.Lock()
		gotEvents = append(gotEvents, ev)
		mu.Unlock()
	})
	defer unsub()

	mediaFile := filepath.Join(tmpDir, "Movies", "Dune (2024)", "Dune (2024).mkv")
	if err := os.MkdirAll(filepath.Dir(mediaFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaFile, []byte("fake-movie"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		deps: Dependencies{
			DB:           database,
			Bus:          bus,
			LocalScraper: metadata.NewLocalScraper(metadata.LocalScraperDeps{}),
		},
	}

	reqBody, _ := json.Marshal(map[string]any{
		"path":      mediaFile,
		"storage":   "local",
		"title":     "沙丘2",
		"year":      "2024",
		"type_name": "电影",
	})
	rec := httptest.NewRecorder()
	srv.handleMediaScrape(rec, httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleMediaScrape 应返回 200，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("handleMediaScrape 应成功完成，body=%s err=%v", rec.Body.String(), err)
	}

	bus.WaitIdle(ctx)
	mu.Lock()
	captured := append([]domain.Event(nil), gotEvents...)
	mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("期望手动刮削发布 1 条 media.scraped 事件，实际=%d", len(captured))
	}
	raw, _ := json.Marshal(captured[0].Payload)
	var dto pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatalf("反序列化手动刮削 media.scraped 载荷失败: %v", err)
	}
	if dto.TargetPath != mediaFile || dto.Title != "沙丘2" || dto.Year != "2024" {
		t.Fatalf("手动刮削 media.scraped 载荷不符合预期: %+v", dto)
	}
}

// TestBatch7D_H10R3007_SaveSyncDeleteRespectsCloudSuiteDisabledMasterSwitch 验证 CloudSuiteEnabled=false 时
// handleSaveSyncDeleteConfig 保留持久化配置但绝不热激活 WebhookProcessor，重新开启总开关后生效。
func TestBatch7D_H10R3007_SaveSyncDeleteRespectsCloudSuiteDisabledMasterSwitch(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "batch7d_sync_delete_gate.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. 关闭云盘套件总开关
	if err := database.SetConfig(ctx, CloudSuiteEnabledKey, false); err != nil {
		t.Fatalf("设置 CloudSuiteEnabled=false 失败: %v", err)
	}

	wp := &mediaserver.WebhookProcessor{}
	srv := &Server{
		deps: Dependencies{
			DB:                     database,
			DefaultStrmRoot:        filepath.Join(tmpDir, "strm"),
			DefaultRedirectBaseURL: "http://127.0.0.1:3000/api/v1/redirect",
			WebhookProc:            wp,
		},
	}

	// 2. 保存同步删除配置 enabled=true，WebhookProcessor 运行态必须保持 Enabled=false
	body, _ := json.Marshal(map[string]any{
		"enabled": true,
		"mode":    "auto_strm",
	})
	rec := httptest.NewRecorder()
	srv.handleSaveSyncDeleteConfig(rec, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/sync-delete/config", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleSaveSyncDeleteConfig 应返回 200，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pol := wp.GetSyncDeletePolicy(); pol.Enabled {
		t.Fatalf("CloudSuiteEnabled=false 时 WebhookProc.SyncDeletePolicy.Enabled 必须保持 false，实际=%v", pol.Enabled)
	}

	// 持久化配置仍应保存用户意愿（enabled=true），便于重新打开云盘总开关后恢复
	stored := LoadSyncDeleteRuntimeConfig(ctx, database, filepath.Join(tmpDir, "strm"), "http://127.0.0.1:3000/api/v1/redirect")
	if !stored.Enabled || stored.Mode != mediaserver.SyncDeleteModeAutoStrm {
		t.Fatalf("持久化配置应保留 enabled=true mode=auto_strm，实际=%+v", stored)
	}

	// 3. 重新打开 CloudSuiteEnabled=true 后保存，WebhookProcessor 应正常生效
	if err := database.SetConfig(ctx, CloudSuiteEnabledKey, true); err != nil {
		t.Fatalf("设置 CloudSuiteEnabled=true 失败: %v", err)
	}
	rec2 := httptest.NewRecorder()
	srv.handleSaveSyncDeleteConfig(rec2, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/sync-delete/config", bytes.NewReader(body)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("二次保存应返回 200，实际 status=%d", rec2.Code)
	}
	if pol := wp.GetSyncDeletePolicy(); !pol.Enabled || pol.Mode != mediaserver.SyncDeleteModeAutoStrm {
		t.Fatalf("CloudSuiteEnabled=true 后 WebhookProc 应激活，实际=%+v", pol)
	}
}
