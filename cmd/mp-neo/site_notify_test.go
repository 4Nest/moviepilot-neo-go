package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type captureNotifyDriver struct {
	mu   sync.Mutex
	msgs []domain.NotificationMessage
}

func (d *captureNotifyDriver) Name() string { return "capture" }
func (d *captureNotifyDriver) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	d.mu.Lock()
	d.msgs = append(d.msgs, msg)
	d.mu.Unlock()
	return "ok", nil
}
func (d *captureNotifyDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }
func (d *captureNotifyDriver) List() []domain.NotificationMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]domain.NotificationMessage, len(d.msgs))
	copy(out, d.msgs)
	return out
}

func openSiteNotifyTestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "site_notify.db"),
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestSiteNotificationEvents_MessageHealthAlertCooldownAndPerSiteSwitch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	database := openSiteNotifyTestDB(t)
	_, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "允许告警站",
		Domain:   "alert-on.example.org",
		URL:      "https://alert-on.example.org",
		IsActive: true,
		Note:     map[string]any{"sentinel_alert": true},
	})
	if err != nil {
		t.Fatalf("写入 alert-on 站点失败: %v", err)
	}
	_, err = database.UpsertSite(ctx, &db.SiteRow{
		Name:     "静默站点",
		Domain:   "alert-off.example.org",
		URL:      "https://alert-off.example.org",
		IsActive: true,
		Note:     map[string]any{"sentinel_alert": false},
	})
	if err != nil {
		t.Fatalf("写入 alert-off 站点失败: %v", err)
	}

	bus := eventbus.New(64)
	defer bus.Close()
	driver := &captureNotifyDriver{}
	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 64})
	disp.Register(driver)
	disp.Start(ctx)
	defer func() { _ = disp.Close(context.Background()) }()

	unsub := bindSiteNotificationEvents(bus, database, disp)
	defer unsub()

	waitMsgCount := func(want int) []domain.NotificationMessage {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if got := driver.List(); len(got) >= want {
				return got
			}
			time.Sleep(20 * time.Millisecond)
		}
		return driver.List()
	}

	// 1. 站内信推送（单条）
	bus.Publish(ctx, domain.EventSiteMessageReceived, chain.SiteMessageEventPayload{
		Domain:   "alert-on.example.org",
		SiteName: "允许告警站",
		InboxURL: "https://alert-on.example.org/messages.php",
		Messages: []indexer.SiteMessage{
			{
				ID:      "88",
				Domain:  "alert-on.example.org",
				Title:   "站点考核提示",
				Sender:  "系统",
				Time:    "2026-12-18 20:10:00",
				Content: "请保持做种活跃",
				URL:     "https://alert-on.example.org/messages.php?action=viewmessage&id=88",
			},
		},
	})
	msgs := waitMsgCount(1)
	if len(msgs) != 1 || msgs[0].MType != "站点" || !strings.Contains(msgs[0].Title, "站点站内信") || !strings.Contains(msgs[0].Text, "请保持做种活跃") {
		t.Fatalf("站内信通知内容异常: %+v", msgs)
	}

	// 2. 单站 sentinel_alert=false 应静默抑制异常告警
	bus.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
		"domain":            "alert-off.example.org",
		"reason":            "timeout",
		"auth_failed":       false,
		"consecutive_fails": 3,
	})
	time.Sleep(100 * time.Millisecond)
	if len(driver.List()) != 1 {
		t.Fatalf("关闭单站健康预警的站点不应触发告警，实际收到 %d 条", len(driver.List()))
	}

	// 3. 普通连接熔断告警 -> 同类冷却抑制 -> 升级为 Cookie 失效立即穿透 -> 恢复通知
	until := time.Now().Add(30 * time.Minute)
	bus.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
		"domain":            "alert-on.example.org",
		"reason":            "dial tcp timeout https://alert-on.example.org/?passkey=topsecret",
		"auth_failed":       false,
		"consecutive_fails": 3,
		"circuit_until":     &until,
	})
	msgs = waitMsgCount(2)
	if len(msgs) != 2 || !strings.Contains(msgs[1].Title, "连接异常熔断") || strings.Contains(msgs[1].Text, "topsecret") {
		t.Fatalf("连接异常告警或脱敏不符: %+v", msgs)
	}

	// 同类重复触发应在冷却内被抑制
	bus.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
		"domain":            "alert-on.example.org",
		"reason":            "dial tcp timeout again",
		"auth_failed":       false,
		"consecutive_fails": 4,
	})
	time.Sleep(100 * time.Millisecond)
	if len(driver.List()) != 2 {
		t.Fatalf("同站同类异常冷却期内不应重复推送，实际 %d 条", len(driver.List()))
	}

	// 升级为 Cookie 失效必须穿透冷却立即告警
	bus.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
		"domain":            "alert-on.example.org",
		"reason":            "HTTP 403",
		"auth_failed":       true,
		"consecutive_fails": 1,
	})
	msgs = waitMsgCount(3)
	if len(msgs) != 3 || !strings.Contains(msgs[2].Title, "凭据失效") {
		t.Fatalf("升级为凭据失效后应穿透冷却告警，实际: %+v", msgs)
	}

	// 恢复事件触发恢复通知（且仅一次）
	bus.Publish(ctx, domain.EventSiteHealthRecovered, map[string]any{
		"domain": "alert-on.example.org",
	})
	msgs = waitMsgCount(4)
	if len(msgs) != 4 || !strings.Contains(msgs[3].Title, "恢复正常") {
		t.Fatalf("站点恢复后应推送恢复通知，实际: %+v", msgs)
	}

	// 4. 站点认证降级告警
	bus.Publish(ctx, domain.EventSiteAuthChanged, map[string]any{
		"auth_level": 1,
		"site":       "demo_auth",
		"diag_code":  "invalid_credentials",
		"message":    "凭据已失效",
	})
	msgs = waitMsgCount(5)
	if len(msgs) != 5 || !strings.Contains(msgs[4].Title, "站点用户认证降级") {
		t.Fatalf("站点认证降级应推送告警，实际: %+v", msgs)
	}
}
