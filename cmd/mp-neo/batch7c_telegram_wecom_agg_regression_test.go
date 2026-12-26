package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

// H10-R26-04: 并发 Sync 严禁丢失 cancel、产生孤儿 poller 或双轮询 409；Stop() 必须彻底停止所有轮询。
func TestBatch7C_R26_04_TelegramPollingConcurrentSyncNoOrphanPoller(t *testing.T) {
	var (
		oldHandlerEntered = make(chan struct{})
		releaseOldHandler = make(chan struct{})
		tok1Polls         atomic.Int64
		tok2Polls         atomic.Int64
		stoppedFlag       atomic.Bool
		hitsAfterStop     atomic.Bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(path, "/getUpdates") && strings.Contains(path, "BATCH7CTOK0"):
			_, _ = io.WriteString(w, `{"ok":true,"result":[{"update_id":1001,"message":{"message_id":7,"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"hello"}}]}`)
		case strings.HasSuffix(path, "/getUpdates") && strings.Contains(path, "BATCH7CTOK1"):
			tok1Polls.Add(1)
			if stoppedFlag.Load() {
				hitsAfterStop.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
		case strings.HasSuffix(path, "/getUpdates") && strings.Contains(path, "BATCH7CTOK2"):
			tok2Polls.Add(1)
			if stoppedFlag.Load() {
				hitsAfterStop.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := &notify.TelegramInteractionHandler{
		OnTextMessage: func(ctx context.Context, msg *notify.TelegramMessage) error {
			select {
			case <-oldHandlerEntered:
			default:
				close(oldHandlerEntered)
			}
			<-releaseOldHandler
			return nil
		},
	}
	ctrl := newTelegramPollingController(handler, logger, false)
	defer ctrl.Stop()

	newClient := func(name, tok string) *notify.TelegramClient {
		return notify.NewTelegramClient(notify.TelegramConfig{
			Name:           name,
			BotToken:       tok,
			DefaultChatID:  "123",
			AllowedChatIDs: []string{"123"},
			AllowedUserIDs: []string{"123"},
			APIBaseURL:     srv.URL,
			PollTimeoutSec: 1,
			Logger:         logger,
		})
	}

	cli0 := newClient("b7c-0", "BATCH7CTOK0")
	cli1 := newClient("b7c-1", "BATCH7CTOK1")
	cli2 := newClient("b7c-2", "BATCH7CTOK2")

	ctrl.Sync(cli0)
	select {
	case <-oldHandlerEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("old poller did not enter OnTextMessage handler")
	}

	syncADone := make(chan struct{})
	go func() {
		ctrl.Sync(cli1)
		close(syncADone)
	}()

	// 等待 Sync A 进入锁外等待 oldDone 的窗口
	cleared := false
	for range 2000 {
		ctrl.mu.Lock()
		cleared = ctrl.curClient == nil && ctrl.cancel == nil && ctrl.stoppingDone != nil
		ctrl.mu.Unlock()
		if cleared {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
	if !cleared {
		close(releaseOldHandler)
		<-syncADone
		t.Fatal("Sync A did not enter post-unlock wait window")
	}

	// Sync B 并发提交更新的 cli2（其代际号大于 Sync A）
	syncBDone := make(chan struct{})
	go func() {
		ctrl.Sync(cli2)
		close(syncBDone)
	}()

	// 等待 Sync B 拿到更高代际号
	genAdvanced := false
	for range 2000 {
		ctrl.mu.Lock()
		genAdvanced = ctrl.gen >= 3
		ctrl.mu.Unlock()
		if genAdvanced {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
	if !genAdvanced {
		close(releaseOldHandler)
		<-syncADone
		<-syncBDone
		t.Fatal("Sync B did not advance generation")
	}

	// 放行旧 poller：Sync A 因代际过期应主动放弃启动 cli1，仅 Sync B 启动 cli2
	close(releaseOldHandler)
	select {
	case <-syncADone:
	case <-time.After(3 * time.Second):
		t.Fatal("Sync A did not complete")
	}
	select {
	case <-syncBDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Sync B did not complete")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && tok2Polls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if tok2Polls.Load() == 0 {
		t.Fatal("expected latest cli2 poller to start polling")
	}
	if tok1Polls.Load() != 0 {
		t.Fatalf("stale Sync A must not start cli1 poller, got tok1Polls=%d", tok1Polls.Load())
	}

	ctrl.Stop()
	stoppedFlag.Store(true)
	p1AtStop := tok1Polls.Load()
	p2AtStop := tok2Polls.Load()
	time.Sleep(250 * time.Millisecond)

	if hitsAfterStop.Load() || tok1Polls.Load() != p1AtStop || tok2Polls.Load() != p2AtStop {
		t.Fatalf("expected all pollers stopped after Stop(), tok1 %d->%d tok2 %d->%d hitsAfterStop=%v",
			p1AtStop, tok1Polls.Load(), p2AtStop, tok2Polls.Load(), hitsAfterStop.Load())
	}
}

// H10-R28-01: 稀疏集号聚合严禁折叠成虚假连续区间，且必须保留 PR #375 副标题原样透传契约。
func TestBatch7C_R28_01_DownloadAddedAggSparseEpisodesExactAndPreserveDescription(t *testing.T) {
	var mu sync.Mutex
	var emitted []map[string]any
	agg := newDownloadAddedNotifyAggregator(60*time.Second, 2*time.Minute, func(_ context.Context, m map[string]any, _ int) {
		mu.Lock()
		emitted = append(emitted, m)
		mu.Unlock()
	})

	subDesc := "示例剧集 1080p 简繁内封"
	for i, ep := range []string{"E01", "E03", "E05", "E07"} {
		desc := ""
		if i == 1 {
			desc = subDesc
		}
		agg.Add(map[string]any{
			"title_year":        "稀疏剧集 (2026)",
			"type":              "电视剧",
			"tmdbid":            998877,
			"season_fmt":        "S01",
			"season_episode":    "S01" + ep,
			"download_episodes": ep,
			"size_bytes":        int64(1024 * 1024 * 1024),
			"size":              "1.00 GB",
			"username":          "alice",
			"description":       desc,
		})
	}
	agg.CloseAndFlush()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("expected 1 merged notification, got %d", len(emitted))
	}
	m := emitted[0]
	gotEps := firstMapString(m, "download_episodes")
	gotSeasonEp := firstMapString(m, "season_episode")
	reparsed := parseEpisodesFromDownloadPayload(m)
	if gotEps != "E01,E03,E05,E07" {
		t.Fatalf("expected exact sparse download_episodes E01,E03,E05,E07, got %q", gotEps)
	}
	if gotSeasonEp != "S01E01,E03,E05,E07" {
		t.Fatalf("expected exact sparse season_episode S01E01,E03,E05,E07, got %q", gotSeasonEp)
	}
	wantReparsed := []int{1, 3, 5, 7}
	if !reflect.DeepEqual(reparsed, wantReparsed) {
		t.Fatalf("expected reparsed episodes %v, got %v", wantReparsed, reparsed)
	}
	if gotDesc := firstMapString(m, "description"); gotDesc != subDesc {
		t.Fatalf("PR #375 regression: expected description preserved verbatim as %q, got %q", subDesc, gotDesc)
	}
}

// H10-R28-02: loadNotifiersFromDB 必须将逗号/中文逗号/分号分隔的 WECHAT_ADMINS 规范化为 '|' 分隔格式。
func TestBatch7C_R28_02_LoadNotifiersFromDBNormalizesWeComAdminsToPipe(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "b7c_wecom.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var mu sync.Mutex
	var seenTouser []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/cgi-bin/gettoken"):
			_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"tok-wx","expires_in":7200}`)
		case strings.Contains(r.URL.Path, "/cgi-bin/message/send"):
			body, _ := io.ReadAll(r.Body)
			var p struct {
				ToUser string `json:"touser"`
			}
			_ = json.Unmarshal(body, &p)
			mu.Lock()
			seenTouser = append(seenTouser, p.ToUser)
			mu.Unlock()
			if strings.Contains(p.ToUser, ",") || strings.Contains(p.ToUser, "，") || strings.Contains(p.ToUser, ";") || p.ToUser == "" {
				_, _ = io.WriteString(w, `{"errcode":60011,"errmsg":"no privilege to access user or invalid userid"}`)
				return
			}
			_, _ = io.WriteString(w, `{"errcode":0,"msgid":"ok-1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	err = database.SetConfig(ctx, "Notifications", []any{
		map[string]any{
			"name":    "企微规范化",
			"type":    "wechat",
			"enabled": true,
			"switchs": []string{"资源下载"},
			"config": map[string]any{
				"WECHAT_CORPID":     "ww123456",
				"WECHAT_APP_SECRET": "secret",
				"WECHAT_APP_ID":     float64(1000002),
				"WECHAT_PROXY":      srv.URL,
				"WECHAT_ADMINS":     "alice, bob，alice;charlie",
				"WECHAT_MSG_TYPE":   "text",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{MaxRetries: 1})
	disp.SetLogger(slog.Default())
	loadNotifiersFromDB(ctx, database, disp, slog.Default(), slog.Default())

	id, delivered, sendErr := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "企微规范化",
		MType:   "资源下载",
		Title:   "下载完成",
		Text:    "正文",
	})
	if sendErr != nil || delivered != 1 || id != "ok-1" {
		t.Fatalf("expected normalized wecom send to succeed, id=%q delivered=%d err=%v", id, delivered, sendErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTouser) != 1 || seenTouser[0] != "alice|bob|charlie" {
		t.Fatalf("expected touser 'alice|bob|charlie', got %v", seenTouser)
	}
}
