package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue405_TransferCompleteSanitizeAndMinimumClosureDTO(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("preserves_minimum_closure_fields_and_drops_unauthorized_fields", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-tc-405-1",
			Type: domain.EventTransferComplete,
			Payload: map[string]any{
				"transfer_id":     int64(40501),
				"subscribe_id":    int64(77),
				"download_hash":   "  AABBCCDD11223344556677889900AABBCCDD1122  ",
				"episodes":        []int{3, 4},
				"mode":            "  MOVE  ",
				"src_path":        "local:/downloads/tv/Show.S01E03-E04.mkv",
				"dest_path":       "/media/tv/Show/Season 01/Show - S01E03-E04.mkv",
				"dest_storage":    "local",
				"media_rel_path":  "TV/Show (2026)/Season 01/Show - S01E03-E04.mkv",
				"title":           "Show",
				"year":            "2026",
				"media_type":      "电视剧",
				"tmdb_id":         12345,
				"season":          1,
				"success":         true,
				// 以下未开放/可选/上游别名与敏感字段严禁出现在最终输出中
				"version_id":      "ver-4k-hdr",
				"content_variant": "main",
				"skipped":         true,
				"cloud_uploaded":  true,
				"transfer_type":   "move",
				"cookie":          "session=fake-secret-cookie",
				"passkey":         "fake-passkey-405",
				"token":           "fake-token-405",
				"enclosure":       "https://example.invalid/download.php?id=1&passkey=fake",
				"page_url":        "https://example.invalid/details.php?id=1&token=fake",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(transfer.complete) 应返回 true")
		}
		if ev.Type != pluginsdk.EventTransferComplete || ev.PrimaryKey != "40501" {
			t.Fatalf("事件类型或 PrimaryKey 异常: type=%q pk=%q", ev.Type, ev.PrimaryKey)
		}

		// 确认未开放字段与凭据字段未泄露到 payload map
		forbiddenKeys := []string{
			"version_id",
			"content_variant",
			"skipped",
			"cloud_uploaded",
			"transfer_type",
			"cookie",
			"passkey",
			"token",
			"enclosure",
			"page_url",
		}
		for _, k := range forbiddenKeys {
			if _, exists := ev.Payload[k]; exists {
				t.Fatalf("未开放或敏感字段 %q 不应出现在最终输出中: %+v", k, ev.Payload)
			}
		}

		raw, err := json.Marshal(ev.Payload)
		if err != nil {
			t.Fatalf("marshal payload 失败: %v", err)
		}
		for _, secret := range []string{"ver-4k-hdr", "fake-secret-cookie", "fake-passkey-405", "fake-token-405", "example.invalid"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("最终 JSON 载荷泄露未授权内容 %q: %s", secret, string(raw))
			}
		}

		// 保留既有 media_rel_path 扩展行为
		if ev.Payload["media_rel_path"] != "TV/Show (2026)/Season 01/Show - S01E03-E04.mkv" {
			t.Fatalf("期望保留 media_rel_path，实际=%v", ev.Payload["media_rel_path"])
		}

		var dto pluginsdk.TransferCompleteEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("反序列化 TransferCompleteEventData 失败: %v", err)
		}
		if dto.TransferID != 40501 ||
			dto.SubscribeID != 77 ||
			dto.DownloadHash != "aabbccdd11223344556677889900aabbccdd1122" ||
			!reflect.DeepEqual(dto.Episodes, []int{3, 4}) ||
			dto.Mode != "move" ||
			dto.SrcPath != "/downloads/tv/Show.S01E03-E04.mkv" ||
			dto.DestPath != "/media/tv/Show/Season 01/Show - S01E03-E04.mkv" ||
			dto.DestStorage != "local" ||
			dto.Title != "Show" ||
			dto.Year != "2026" ||
			dto.MediaType != "电视剧" ||
			dto.TMDBID != 12345 ||
			dto.Season == nil || *dto.Season != 1 ||
			dto.Episode != nil ||
			!dto.Success {
			t.Fatalf("TransferCompleteEventData 最小闭环字段不匹配: %+v (raw=%s)", dto, string(raw))
		}
	})

	t.Run("sanitizes_sensitive_paths_and_credential_urls_while_keeping_closure_fields", func(t *testing.T) {
		clean, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":    int64(40502),
			"sub_id":         int64(91),
			"hash":           "DEADBEEF00001111222233334444555566667777",
			"episodes":       []any{json.Number("7")},
			"mode":           "Link",
			"src_path":       "https://example.invalid/download.php?id=9&passkey=fake-secret",
			"dest_path":      "/etc/passwd",
			"cloud_path":     "/root/.ssh/id_ed25519",
			"strm_path":      `\\internal-nas\share\secret.strm`,
			"media_rel_path": "/app/config/app.env",
			"title":          "SafeShow",
		})
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatal(err)
		}
		for _, leaked := range []string{"example.invalid", "fake-secret", "/etc/passwd", "id_ed25519", "internal-nas", "app.env"} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("敏感路径或凭据 URL 未脱敏，泄露 %q: %s", leaked, string(raw))
			}
		}
		if _, hasRel := clean["media_rel_path"]; hasRel {
			t.Fatalf("敏感 media_rel_path 应被脱敏过滤: %+v", clean)
		}

		var dto pluginsdk.TransferCompleteEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.SubscribeID != 91 ||
			dto.DownloadHash != "deadbeef00001111222233334444555566667777" ||
			dto.Mode != "link" ||
			!reflect.DeepEqual(dto.Episodes, []int{7}) ||
			dto.Episode == nil || *dto.Episode != 7 {
			t.Fatalf("脱敏后最小闭环字段应完整保留: %+v", dto)
		}
		if dto.SrcPath != "" || dto.DestPath != "" || dto.CloudPath != "" || dto.StrmPath != "" {
			t.Fatalf("敏感路径字段均应置空，实际 src=%q dest=%q cloud=%q strm=%q", dto.SrcPath, dto.DestPath, dto.CloudPath, dto.StrmPath)
		}
	})

	t.Run("does_not_accept_transfer_type_alias_and_omits_empty_closure_fields", func(t *testing.T) {
		clean, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":   int64(40503),
			"transfer_type": "move",
			"subscribe_id":  int64(-5),
			"episodes":      []int{},
		})
		for _, omitted := range []string{"mode", "transfer_type", "subscribe_id", "download_hash", "episodes"} {
			if _, exists := clean[omitted]; exists {
				t.Fatalf("字段 %q 不应出现在精简输出中: %+v", omitted, clean)
			}
		}
	})
}

func TestIssue405_EndToEndTransferChainToPluginDTO(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlDir := filepath.Join(tmpDir, "downloads")
	mediaRoot := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(dlDir, "Sample.Show.S02E05.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("fake-video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := newBatchH08Manager(t, nil)
	bus := eventbus.New(4)
	defer bus.Close()
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	receivedCh := make(chan pluginsdk.PluginEvent, 2)
	const pluginToken = "issue405-scoped-token-01"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get(pluginsdk.HeaderPluginToken) != pluginToken {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var pev pluginsdk.PluginEvent
		if err := json.Unmarshal(body, &pev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		receivedCh <- pev
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "Issue405TransferObserver",
			Name:    "Issue405 Transfer Observer",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventTransferComplete},
		},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(srv, pluginToken),
	}
	evCh, evCancel, evDone := mgr.startPluginEventWorker(mp)
	mp.eventCh = evCh
	mp.eventCancel = evCancel
	mp.eventDone = evDone
	defer func() {
		evCancel()
		<-evDone
	}()
	mgr.mu.Lock()
	mgr.plugins[mp.manifest.ID] = mp
	mgr.mu.Unlock()

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: mediaRoot},
		LocalExec: &batch7DPluginLocalCopyExec{},
		Events:    bus,
	})
	rel, err := domain.NewMediaRelPath("TV/Sample Show (2026)/Season 02/Sample Show - S02E05.mkv")
	if err != nil {
		t.Fatal(err)
	}

	out, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         chain.TransferModeLocalMove,
		SubscribeID:  512,
		DownloadHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
		VersionID:    "v-internal-only",
		Season:       2,
		Episodes:     []int{5},
		Media: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "Sample Show",
			Year:   "2026",
			TMDBID: 654321,
		},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("TransferChain.Execute 失败: out=%+v err=%v", out, err)
	}
	bus.WaitIdle(ctx)

	var got pluginsdk.PluginEvent
	select {
	case got = <-receivedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待插件接收 transfer.complete 事件超时")
	}

	for _, forbidden := range []string{"version_id", "content_variant", "skipped", "cloud_uploaded", "transfer_type"} {
		if _, exists := got.Payload[forbidden]; exists {
			t.Fatalf("端到端投递载荷泄露未开放字段 %q: %+v", forbidden, got.Payload)
		}
	}

	raw, _ := json.Marshal(got.Payload)
	var dto pluginsdk.TransferCompleteEventData
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatalf("反序列化 TransferCompleteEventData 失败: %v", err)
	}
	if dto.SubscribeID != 512 ||
		dto.DownloadHash != "abcdef0123456789abcdef0123456789abcdef01" ||
		dto.Mode != "move" ||
		!reflect.DeepEqual(dto.Episodes, []int{5}) ||
		dto.Episode == nil || *dto.Episode != 5 ||
		dto.Season == nil || *dto.Season != 2 ||
		dto.TMDBID != 654321 ||
		dto.SrcPath != srcFile ||
		dto.DestPath != out.DestPath {
		t.Fatalf("端到端 TransferCompleteEventData 不匹配: %+v (raw=%s)", dto, string(raw))
	}
}
