package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug241_SeriesEpisodes500PropagatesError 验证 BUG-241：
// Emby/Jellyfin 在 /Shows/{id}/Episodes 返回 500 时，ListAllMediaItemsWithSeasons 与 FindMediaPresence
// 均不得静默当作空季集返回 err=nil，必须汇总返回明确错误同时保留已成功项。
func TestBug241_SeriesEpisodes500PropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib1", "Name": "TV", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"ItemId": "lib1", "Name": "TV", "CollectionType": "tvshows"}})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id":             "s-bad",
						"Name":           "Broken Show",
						"Type":           "Series",
						"ProductionYear": 2024,
						"ProviderIds":    map[string]string{"Tmdb": "9001"},
					},
					{
						"Id":             "s-ok",
						"Name":           "Healthy Show",
						"Type":           "Series",
						"ProductionYear": 2024,
						"ProviderIds":    map[string]string{"Tmdb": "9002"},
					},
				},
			})
		case "/emby/Shows/s-bad/Episodes":
			http.Error(w, "upstream episodes error", http.StatusInternalServerError)
		case "/emby/Shows/s-ok/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1},
					{"ParentIndexNumber": 1, "IndexNumber": 2},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "emby-241",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k",
		Enabled: true,
	})

	items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
	if err == nil {
		t.Fatalf("BUG-241 回归：ListAllMediaItemsWithSeasons 遇到季集接口 500 必须返回错误，实际 err=nil items=%+v", items)
	}
	if len(items) != 2 {
		t.Fatalf("应保留已成功拉取的媒体项，实际 len=%d", len(items))
	}
	foundHealthy := false
	for _, it := range items {
		if it.ItemID == "s-ok" && len(it.SeasonInfo[1]) == 2 {
			foundHealthy = true
		}
	}
	if !foundHealthy {
		t.Fatalf("正常剧集 s-ok 的季集数据应被保留，实际=%+v", items)
	}

	pres, err := cli.FindMediaPresence(context.Background(), domain.MediaTypeTV, 9001, "", "Broken Show", "2024")
	if err == nil {
		t.Fatalf("BUG-241 回归：FindMediaPresence 遇到季集接口 500 必须返回错误，实际 err=nil pres=%+v", pres)
	}
}

type bug242FaultConfirmStore struct {
	*MemoryDeleteConfirmStore
	failStatus string
	failErr    error
}

func (s *bug242FaultConfirmStore) UpdateStatus(ctx context.Context, id int64, status, tgMsgID string) error {
	if status == s.failStatus && s.failErr != nil {
		return s.failErr
	}
	return s.MemoryDeleteConfirmStore.UpdateStatus(ctx, id, status, tgMsgID)
}

type bug242NotifyCapturer struct {
	sent int32
}

func (n *bug242NotifyCapturer) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	atomic.AddInt32(&n.sent, 1)
	return "msg-1", nil
}

func (n *bug242NotifyCapturer) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

// TestBug242_AutoDeleteClaimsExecutingAndBlocksReentryOnPersistFailure 验证 BUG-242：
// auto_strm 自动删除执行前先原子 claim(pending->executing)，执行成功后若 UpdateStatus("executed") 失败：
// 1. 返回明确错误；
// 2. 不发送完成通知；
// 3. 持久化状态停留在 executing（绝不回退为 pending），后续 ApproveDelete 无法重复执行 OnExecuteDelete。
func TestBug242_AutoDeleteClaimsExecutingAndBlocksReentryOnPersistFailure(t *testing.T) {
	ctx := context.Background()
	memStore := NewMemoryDeleteConfirmStore()
	faultStore := &bug242FaultConfirmStore{
		MemoryDeleteConfirmStore: memStore,
		failStatus:               "executed",
		failErr:                  errors.New("injected executed status failure"),
	}
	notifier := &bug242NotifyCapturer{}
	var deleteCalls atomic.Int32

	proc := &WebhookProcessor{
		ConfirmStore: faultStore,
		Notifier:     notifier,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			deleteCalls.Add(1)
			return nil
		},
	}
	proc.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:        true,
		Mode:           SyncDeleteModeAutoStrm,
		NotifyTelegram: true,
	})

	rec, err := proc.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Main",
		Event:      "media_del",
		ItemID:     "item-242",
		ItemName:   "Test Movie",
		ItemType:   "Movie",
		ItemPath:   "/strm/Movies/Test Movie.strm",
	})
	if err == nil {
		t.Fatalf("BUG-242 回归：UpdateStatus(executed) 失败时 HandleWebhook 必须返回错误，实际 err=nil rec=%+v", rec)
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("自动删除应执行 1 次，实际=%d", deleteCalls.Load())
	}
	if atomic.LoadInt32(&notifier.sent) != 0 {
		t.Fatalf("BUG-242 回归：状态持久化失败时严禁发送完成通知，实际 sent=%d", atomic.LoadInt32(&notifier.sent))
	}
	persisted, gerr := memStore.GetByID(ctx, rec.ID)
	if gerr != nil || persisted == nil {
		t.Fatalf("读取持久化记录失败: %v", gerr)
	}
	if persisted.Status != "executing" {
		t.Fatalf("BUG-242 回归：持久化状态应停留在 executing 防止重入，实际=%q", persisted.Status)
	}

	// 后续 ApproveDelete 必须被拒绝且严禁再次调用 OnExecuteDelete
	if _, aerr := proc.ApproveDelete(ctx, rec.ID, false); !errors.Is(aerr, ErrDeleteNotPending) {
		t.Fatalf("BUG-242 回归：ApproveDelete 应返回 ErrDeleteNotPending，实际=%v", aerr)
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("BUG-242 回归：ApproveDelete 不得重复执行 OnExecuteDelete，实际 calls=%d", deleteCalls.Load())
	}
}

// TestBug02_SanitizeDeleteLastErrorUTF8Boundary 验证 BUG-02：
// 480 字节边界跨 3 字节中文或 4 字节 Emoji、携带 [persist_failed] 前缀或包含非法原始字节时，
// sanitizeDeleteLastError 输出必须为合法 UTF-8、不切断多字节字符且不超过 480 字节上限。
func TestBug02_SanitizeDeleteLastErrorUTF8Boundary(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "477字节边界跨3字节中文字符",
			raw:  strings.Repeat("a", 476) + "电影库同步删除失败路径极长测试",
		},
		{
			name: "477字节边界跨4字节Emoji字符",
			raw:  strings.Repeat("b", 475) + "🎬🎥删除异常尾部内容",
		},
		{
			name: "携带persist_failed前缀与全中文长路径",
			raw:  PersistFailedErrorPrefix + " " + strings.Repeat("中文媒体库路径报错", 40),
		},
		{
			name: "包含非法原始UTF-8字节与换行符",
			raw:  "同步删除失败\n路径包含非法字节\xff\xfe" + strings.Repeat("中文测试", 60),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := sanitizeDeleteLastError(errors.New(tc.raw))
			if !utf8.ValidString(out) {
				t.Fatalf("BUG-02 回归：sanitizeDeleteLastError 产出非法 UTF-8（tail=%x）", []byte(out[max(0, len(out)-12):]))
			}
			if len(out) > maxDeleteLastErrorBytes {
				t.Fatalf("BUG-02 回归：输出字节长度 %d 超过上限 %d", len(out), maxDeleteLastErrorBytes)
			}
			if !strings.HasSuffix(out, deleteLastErrorEllipsis) {
				t.Fatalf("超长错误应以省略号结尾，实际=%q", out[max(0, len(out)-16):])
			}
			// 拼接 [persist_failed] 前缀后仍不超过 DB 512 字节上限且为合法 UTF-8
			withPrefix := PersistFailedErrorPrefix + " " + out
			if !utf8.ValidString(withPrefix) || len(withPrefix) > 512 {
				t.Fatalf("拼接 [persist_failed] 前缀后不满足 PG17 512 字节安全契约: valid=%v len=%d", utf8.ValidString(withPrefix), len(withPrefix))
			}
		})
	}

	// 短串含非法字节也必须清洗为合法 UTF-8
	shortBad := sanitizeDeleteLastError(errors.New("删片失败\xff\xfe中文"))
	if !utf8.ValidString(shortBad) || !strings.Contains(shortBad, "删片失败") || !strings.Contains(shortBad, "中文") {
		t.Fatalf("短串非法字节清洗失败: %q", shortBad)
	}
}
