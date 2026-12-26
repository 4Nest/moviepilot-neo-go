package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type batch7DPluginLocalCopyExec struct{}

func (e *batch7DPluginLocalCopyExec) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

// TestBatch7D_H10R3003_TransferCompletePluginContractPreservesPathsAndEpisode 验证真实 TransferChain.Execute
// 广播的 transfer.complete 经 pluginhost 转换后完整透传 SrcPath / DestPath / DestStorage / Episode / Episodes / MediaRelPath。
func TestBatch7D_H10R3003_TransferCompletePluginContractPreservesPathsAndEpisode(t *testing.T) {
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

	srcFile := filepath.Join(dlDir, "Frieren.S01E03.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := newBatchH08Manager(t, nil)
	bus := eventbus.New(4)
	defer bus.Close()
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	receivedCh := make(chan pluginsdk.PluginEvent, 4)
	const pluginToken = "batch7d-scoped-token-01"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-MP-Plugin-Token") != pluginToken {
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
			ID:      "Batch7DTransferObserver",
			Name:    "Batch7D Transfer Observer",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventTransferComplete, pluginsdk.EventMediaScraped},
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
	rel, err := domain.NewMediaRelPath("TV/Frieren (2023)/Season 01/Frieren - S01E03.mkv")
	if err != nil {
		t.Fatal(err)
	}

	out, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         chain.TransferModeLocalCopy,
		Season:       1,
		Episodes:     []int{3},
		Media: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "Frieren",
			Year:   "2023",
			TMDBID: 209867,
		},
	})
	if err != nil || out == nil || !out.Status || strings.TrimSpace(out.DestPath) == "" {
		t.Fatalf("TransferChain.Execute 应正常完成整理，实际 out=%+v err=%v", out, err)
	}
	bus.WaitIdle(ctx)

	var got pluginsdk.PluginEvent
	select {
	case got = <-receivedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待插件接收 transfer.complete 事件超时")
	}
	if got.Type != pluginsdk.EventTransferComplete {
		t.Fatalf("期望事件类型为 %q，实际=%q", pluginsdk.EventTransferComplete, got.Type)
	}

	rawPayload, _ := json.Marshal(got.Payload)
	var dto pluginsdk.TransferCompleteEventData
	if err := json.Unmarshal(rawPayload, &dto); err != nil {
		t.Fatalf("反序列化 TransferCompleteEventData 失败: %v", err)
	}

	if dto.Title != "Frieren" || dto.TMDBID != 209867 || dto.Season == nil || *dto.Season != 1 {
		t.Fatalf("基础元数据字段未按预期到达插件: %+v (raw=%s)", dto, string(rawPayload))
	}
	if dto.SrcPath != srcFile {
		t.Fatalf("期望 SrcPath=%q，实际=%q", srcFile, dto.SrcPath)
	}
	if dto.DestPath != out.DestPath {
		t.Fatalf("期望 DestPath=%q，实际=%q", out.DestPath, dto.DestPath)
	}
	if dto.DestStorage != "local" {
		t.Fatalf("期望 DestStorage=local，实际=%q", dto.DestStorage)
	}
	if dto.Episode == nil || *dto.Episode != 3 {
		t.Fatalf("期望 Episode=3，实际=%v (raw=%s)", dto.Episode, string(rawPayload))
	}
	if got.Payload["media_rel_path"] != rel.String() {
		t.Fatalf("期望透传 media_rel_path=%q，实际=%v", rel.String(), got.Payload["media_rel_path"])
	}
	if _, hasEpisodes := got.Payload["episodes"]; !hasEpisodes {
		t.Fatalf("期望透传 episodes 切片，实际 payload=%s", string(rawPayload))
	}

	// 验证 media.scraped 经 EventBus -> pluginhost -> 插件完整透传（且兼容单集 episodes 回落）
	bus.Publish(ctx, domain.EventMediaScraped, map[string]any{
		"target_path": out.DestPath,
		"title":       "Frieren",
		"year":        "2023",
		"media_type":  string(domain.MediaTypeTV),
		"tmdb_id":     209867,
		"season":      1,
		"episodes":    []int{3},
	})
	bus.WaitIdle(ctx)

	var scrapedEv pluginsdk.PluginEvent
	select {
	case scrapedEv = <-receivedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待插件接收 media.scraped 事件超时")
	}
	if scrapedEv.Type != pluginsdk.EventMediaScraped {
		t.Fatalf("期望收到 media.scraped，实际=%q", scrapedEv.Type)
	}
	rawScraped, _ := json.Marshal(scrapedEv.Payload)
	var scrapedDTO pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(rawScraped, &scrapedDTO); err != nil {
		t.Fatalf("反序列化 MediaScrapedEventData 失败: %v", err)
	}
	if scrapedDTO.TargetPath != out.DestPath || scrapedDTO.TMDBID != 209867 || scrapedDTO.Season == nil || *scrapedDTO.Season != 1 || scrapedDTO.Episode == nil || *scrapedDTO.Episode != 3 {
		t.Fatalf("media.scraped DTO 字段不完整: %+v (raw=%s)", scrapedDTO, string(rawScraped))
	}
}
