package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue467ToggleLocalExec struct {
	fail atomic.Bool
	err  error
}

func (e *issue467ToggleLocalExec) TransferLocal(_ context.Context, src, dest string, _ chain.TransferMode) error {
	if e.fail.Load() {
		return e.err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o644)
}

func TestIssue467_TransferFailedHostReservedAndEmitBlocked(t *testing.T) {
	for _, variant := range []string{
		"transfer.failed",
		"TRANSFER.FAILED",
		" Transfer.Failed ",
	} {
		if !isHostReservedEvent(variant) {
			t.Fatalf("isHostReservedEvent(%q) = false, want true", variant)
		}
	}

	ctx := context.Background()
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	batch4CWriteManifestOnly(t, filepath.Join(pluginsDir, "ForgeFailPlug"), pluginsdk.Manifest{
		ID:          "ForgeFailPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermEventEmit},
	})
	batch4CWriteManifestOnly(t, filepath.Join(pluginsDir, "ForgeFailSubPlug"), pluginsdk.Manifest{
		ID:          "ForgeFailSubPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermEventEmit, pluginsdk.PermSubscribeWrite},
	})

	bus := eventbus.New(16)
	defer bus.Close()
	mgr, err := NewManager(Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmp,
		Superuser:   "admin",
		CoreVersion: "2.0.0",
	}, Capabilities{Events: bus})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	batch4CSetupTokenPlugin(t, mgr, "ForgeFailPlug", "i467-emit-only", []string{pluginsdk.PermEventEmit})
	batch4CSetupTokenPlugin(t, mgr, "ForgeFailSubPlug", "i467-emit-sub", []string{pluginsdk.PermEventEmit, pluginsdk.PermSubscribeWrite})

	var received atomic.Int32
	unsub := bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, _ domain.Event) {
		received.Add(1)
	})
	defer unsub()

	for _, tc := range []struct {
		token  string
		evType string
	}{
		{token: "i467-emit-only", evType: "transfer.failed"},
		{token: "i467-emit-only", evType: " Transfer.Failed "},
		{token: "i467-emit-sub", evType: "transfer.failed"},
	} {
		code, _ := batch4CBridgeCall(
			mgr,
			tc.token,
			http.MethodPost,
			"/host/v1/events/emit",
			[]byte(`{"type":"`+tc.evType+`","payload":{"transfer_id":1,"reason":"forged"}}`),
		)
		if code != http.StatusForbidden {
			t.Fatalf("伪造 %q (token=%s) 期望 403，实际=%d", tc.evType, tc.token, code)
		}
	}
	bus.WaitIdle(context.Background())
	if received.Load() != 0 {
		t.Fatalf("被拦截的伪造 transfer.failed 不应广播到 EventBus，实际=%d", received.Load())
	}
}

func TestIssue467_TransferFailedConvertAndSanitize(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("forces_success_false_strips_unauthorized_and_sanitizes_reason", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-tf-467-1",
			Type: domain.EventTransferFailed,
			Payload: map[string]any{
				"transfer_id":     int64(46701),
				"subscribe_id":    int64(89),
				"download_hash":   "  AABBCCDD11223344556677889900AABBCCDD1122  ",
				"episodes":        []int{6},
				"mode":            "  MOVE  ",
				"src_path":        "local:/downloads/tv/Show.S00E06.mkv",
				"dest_path":       "/media/tv/Show/Season 00/Show - S00E06.mkv",
				"dest_storage":    "local",
				"media_rel_path":  "TV/Show (2026)/Season 00/Show - S00E06.mkv",
				"title":           "Show",
				"year":            "2026",
				"media_type":      "电视剧",
				"tmdb_id":         24680,
				"season":          0,
				"success":         true, // 故意误传 true，必须强制覆盖为 false
				"status":          "ok",
				"reason":          "上传失败: Post \"https://alice:fake-pass@api.example.invalid/upload?passkey=fake-pk-99&token=fake-tok-1\": dial tcp 10.0.0.8:443: Authorization: Bearer eyJfake.jwt.payload Cookie: UID=fake111; CID=fake222; SEID=fake333 Basic dXNlcjpwYXNz secret=fake-sec-8 /root/.ssh/id_ed25519\ngoroutine 42 [running]:\ngithub.com/4Nest/moviepilot-neo-go/internal/chain.(*TransferChain).Execute(0x140001)\n\t/srv/build/internal/chain/transfer.go:2848 +0x1a2",
				// 非白名单宿主内部字段与敏感字段绝不透出
				"version_id":      "ver-4k",
				"content_variant": "main",
				"manual":          true,
				"skip_blacklist":  true,
				"transfer_type":   "move",
				"cookie":          "session=fake-secret-cookie",
				"passkey":         "fake-passkey-467",
				"token":           "fake-token-467",
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent(transfer.failed) 应返回 true")
		}
		if ev.Type != pluginsdk.EventTransferFailed || ev.PrimaryKey != "46701" {
			t.Fatalf("事件类型或 PrimaryKey 异常: type=%q pk=%q", ev.Type, ev.PrimaryKey)
		}

		for _, forbiddenKey := range []string{
			"version_id", "content_variant", "manual", "skip_blacklist",
			"transfer_type", "cookie", "passkey", "token",
		} {
			if _, exists := ev.Payload[forbiddenKey]; exists {
				t.Fatalf("未开放或敏感键 %q 不应出现在 transfer.failed 载荷中: %+v", forbiddenKey, ev.Payload)
			}
		}

		raw, err := json.Marshal(ev.Payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		rawStr := string(raw)
		for _, leaked := range []string{
			"api.example.invalid", "fake-pass", "fake-pk-99", "fake-tok-1",
			"10.0.0.8", "eyJfake.jwt.payload", "fake111", "fake222", "fake333",
			"dXNlcjpwYXNz", "fake-sec-8", "id_ed25519",
			"goroutine 42", "transfer.go:2848", "/srv/build/", "ver-4k", "fake-secret-cookie",
		} {
			if strings.Contains(rawStr, leaked) {
				t.Fatalf("transfer.failed 载荷泄露敏感信息或原始堆栈 %q: %s", leaked, rawStr)
			}
		}

		var dto pluginsdk.TransferFailedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("unmarshal TransferFailedEventData: %v", err)
		}
		if dto.Success {
			t.Fatalf("transfer.failed 的 Success 必须恒为 false: %+v", dto)
		}
		if dto.TransferID != 46701 || dto.SubscribeID != 89 ||
			dto.DownloadHash != "aabbccdd11223344556677889900aabbccdd1122" ||
			dto.Mode != "move" ||
			dto.SrcPath != "/downloads/tv/Show.S00E06.mkv" ||
			dto.DestPath != "/media/tv/Show/Season 00/Show - S00E06.mkv" ||
			dto.DestStorage != "local" ||
			dto.Title != "Show" || dto.Year != "2026" || dto.MediaType != "电视剧" ||
			dto.TMDBID != 24680 ||
			dto.Season == nil || *dto.Season != 0 ||
			dto.Episode == nil || *dto.Episode != 6 ||
			!reflect.DeepEqual(dto.Episodes, []int{6}) {
			t.Fatalf("TransferFailedEventData 字段不匹配: %+v (raw=%s)", dto, rawStr)
		}
		if !strings.Contains(dto.Reason, "上传失败") ||
			!strings.Contains(dto.Reason, "[redacted-url]") ||
			!strings.Contains(dto.Reason, "[redacted-ip]") ||
			!strings.Contains(dto.Reason, "[redacted-path]") {
			t.Fatalf("脱敏后的 Reason 应保留故障摘要与脱敏占位符，实际=%q", dto.Reason)
		}
	})

	t.Run("truncates_long_reason_and_supports_fallback_keys_and_primary_key", func(t *testing.T) {
		longReason := strings.Repeat("整理失败细节", 200) // 1200 runes
		clean, pk := sanitizeEventPayload(pluginsdk.EventTransferFailed, map[string]any{
			"src":       "/downloads/movies/Broken.Movie.2026.mkv",
			"dest":      "/etc/passwd", // 敏感路径应被置空
			"hash":      "DEADBEEF00001111222233334444555566667777",
			"errmsg":    longReason,
			"sub_id":    int64(-1),
			"tmdb_id":   -9,
			"cloud_path": "https://example.invalid/dl?passkey=fake-secret",
		})
		if pk != "/downloads/movies/Broken.Movie.2026.mkv" {
			t.Fatalf("无 transfer_id 与合法 dest_path 时 PrimaryKey 应回退至 src_path，实际=%q", pk)
		}
		raw, _ := json.Marshal(clean)
		var dto pluginsdk.TransferFailedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Success {
			t.Fatal("Success 必须为 false")
		}
		if dto.DestPath != "" || dto.CloudPath != "" {
			t.Fatalf("敏感 dest/cloud 路径必须置空: dest=%q cloud=%q", dto.DestPath, dto.CloudPath)
		}
		if dto.SubscribeID != 0 || dto.TMDBID != 0 {
			t.Fatalf("负数 subscribe_id/tmdb_id 应归零: sub=%d tmdb=%d", dto.SubscribeID, dto.TMDBID)
		}
		if gotRunes := utf8.RuneCountInString(dto.Reason); gotRunes != maxTransferFailedReasonRunes {
			t.Fatalf("超长 Reason 应截断至 %d runes，实际=%d", maxTransferFailedReasonRunes, gotRunes)
		}
		if !strings.HasSuffix(dto.Reason, "…") {
			t.Fatalf("截断后的 Reason 应以省略号结尾: %q", dto.Reason)
		}

		// 兼容 error 键并验证无路径时 PrimaryKey 回退至 download_hash
		cleanByErr, pkHash := sanitizeEventPayload(pluginsdk.EventTransferFailed, map[string]any{
			"info_hash": "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
			"error":     "socks5h://u:p@172.16.0.9:1080 连接超时",
		})
		if pkHash != "abcdef0123456789abcdef0123456789abcdef01" {
			t.Fatalf("PrimaryKey 应回退至小写 download_hash，实际=%q", pkHash)
		}
		reasonStr, _ := cleanByErr["reason"].(string)
		if strings.Contains(reasonStr, "172.16.0.9") || strings.Contains(reasonStr, "u:p") || !strings.Contains(reasonStr, "[redacted-url]") {
			t.Fatalf("error 键中的代理凭据未脱敏: %q", reasonStr)
		}
	})
}

func TestIssue467_EndToEndTransferFailedAndCompleteIsolation(t *testing.T) {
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
	srcFile := filepath.Join(dlDir, "Isolation.Show.S02E03.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("fake-video-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := newBatchH08Manager(t, nil)
	bus := eventbus.New(4)
	defer bus.Close()
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	registerObserver := func(id, token string, events []string) chan pluginsdk.PluginEvent {
		ch := make(chan pluginsdk.PluginEvent, 8)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/_internal/event" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get(pluginsdk.HeaderPluginToken) != token {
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
			ch <- pev
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)

		mp := &managedPlugin{
			manifest: pluginsdk.Manifest{
				ID:      id,
				Name:    id,
				Version: "1.0.0",
				Events:  events,
			},
			state:   StateRunning,
			enabled: true,
			runtime: newStubHTTPPluginRuntime(srv, token),
		}
		evCh, evCancel, evDone := mgr.startPluginEventWorker(mp)
		mp.eventCh = evCh
		mp.eventCancel = evCancel
		mp.eventDone = evDone
		t.Cleanup(func() {
			evCancel()
			<-evDone
		})
		mgr.mu.Lock()
		mgr.plugins[id] = mp
		mgr.mu.Unlock()
		return ch
	}

	completeOnlyCh := registerObserver("CompleteOnlyPlugin", "tok-complete-only", []string{pluginsdk.EventTransferComplete})
	failedOnlyCh := registerObserver("FailedOnlyPlugin", "tok-failed-only", []string{pluginsdk.EventTransferFailed})

	localExec := &issue467ToggleLocalExec{
		err: errors.New("复制目标失败: Post \"https://u:p@storage.example.invalid/upload?token=fake-secret-467\": dial tcp 127.0.0.1:9000: connection refused"),
	}
	localExec.fail.Store(true)

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: mediaRoot},
		LocalExec: localExec,
		Events:    bus,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("TV/Isolation Show (2026)/Season 02/Isolation Show - S02E03.mkv")
	if err != nil {
		t.Fatal(err)
	}
	task := chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         chain.TransferModeLocalCopy,
		SubscribeID:  612,
		DownloadHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
		VersionID:    "v-internal-hidden",
		Season:       2,
		Episodes:     []int{3},
		Media: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "Isolation Show",
			Year:   "2026",
			TMDBID: 778899,
		},
	}

	// 1. 触发真实整理失败：仅订阅 transfer.failed 的插件收到脱敏事件；仅订阅 transfer.complete 的插件绝不误收
	outFail, errFail := tc.Execute(ctx, task)
	if errFail == nil || outFail == nil || outFail.Status {
		t.Fatalf("期望首次整理失败，实际 out=%+v err=%v", outFail, errFail)
	}
	bus.WaitIdle(ctx)

	var failedEv pluginsdk.PluginEvent
	select {
	case failedEv = <-failedOnlyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 FailedOnlyPlugin 接收 transfer.failed 超时")
	}
	if failedEv.Type != pluginsdk.EventTransferFailed {
		t.Fatalf("期望收到 transfer.failed，实际=%q", failedEv.Type)
	}
	rawFail, _ := json.Marshal(failedEv.Payload)
	for _, secret := range []string{"storage.example.invalid", "fake-secret-467", "127.0.0.1", "v-internal-hidden"} {
		if strings.Contains(string(rawFail), secret) {
			t.Fatalf("端到端 transfer.failed 泄露敏感信息 %q: %s", secret, string(rawFail))
		}
	}
	var failDTO pluginsdk.TransferFailedEventData
	if err := json.Unmarshal(rawFail, &failDTO); err != nil {
		t.Fatalf("unmarshal failDTO: %v", err)
	}
	if failDTO.Success || failDTO.SubscribeID != 612 ||
		failDTO.DownloadHash != "abcdef0123456789abcdef0123456789abcdef01" ||
		failDTO.Mode != "copy" || failDTO.DestStorage != "local" ||
		failDTO.Title != "Isolation Show" || failDTO.Year != "2026" ||
		failDTO.MediaType != "电视剧" || failDTO.TMDBID != 778899 ||
		failDTO.Season == nil || *failDTO.Season != 2 ||
		failDTO.Episode == nil || *failDTO.Episode != 3 ||
		!reflect.DeepEqual(failDTO.Episodes, []int{3}) ||
		failDTO.SrcPath != srcFile ||
		!strings.Contains(failDTO.Reason, "复制目标失败") ||
		!strings.Contains(failDTO.Reason, "[redacted-url]") ||
		!strings.Contains(failDTO.Reason, "[redacted-ip]") {
		t.Fatalf("端到端 TransferFailedEventData 异常: %+v (raw=%s)", failDTO, string(rawFail))
	}

	select {
	case leaked := <-completeOnlyCh:
		t.Fatalf("仅订阅 transfer.complete 的插件绝不应收到失败事件: %+v", leaked)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. 切换为成功整理：仅订阅 transfer.complete 的插件收到原契约事件；仅订阅 transfer.failed 的插件绝不误收
	localExec.fail.Store(false)
	outOK, errOK := tc.Execute(ctx, task)
	if errOK != nil || outOK == nil || !outOK.Status {
		t.Fatalf("期望二次整理成功，实际 out=%+v err=%v", outOK, errOK)
	}
	bus.WaitIdle(ctx)

	var completeEv pluginsdk.PluginEvent
	select {
	case completeEv = <-completeOnlyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 CompleteOnlyPlugin 接收 transfer.complete 超时")
	}
	if completeEv.Type != pluginsdk.EventTransferComplete {
		t.Fatalf("期望收到 transfer.complete，实际=%q", completeEv.Type)
	}
	rawOK, _ := json.Marshal(completeEv.Payload)
	var okDTO pluginsdk.TransferCompleteEventData
	if err := json.Unmarshal(rawOK, &okDTO); err != nil {
		t.Fatalf("unmarshal okDTO: %v", err)
	}
	if !okDTO.Success || okDTO.SubscribeID != 612 || okDTO.TMDBID != 778899 ||
		okDTO.Mode != "copy" || okDTO.DestPath != outOK.DestPath ||
		okDTO.Episode == nil || *okDTO.Episode != 3 {
		t.Fatalf("transfer.complete 原有契约异常: %+v (raw=%s)", okDTO, string(rawOK))
	}

	select {
	case leaked := <-failedOnlyCh:
		t.Fatalf("仅订阅 transfer.failed 的插件绝不应收到成功事件: %+v", leaked)
	case <-time.After(150 * time.Millisecond):
	}
}
