package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue568StubTransferHistoryGW struct {
	sinceItems    []pluginsdk.TransferHistoryEntry
	filteredItems []pluginsdk.TransferHistoryEntry
}

func (g *issue568StubTransferHistoryGW) ListTransferHistorySince(_ context.Context, _ int64, _ int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	return g.sinceItems, false, nil
}

func (g *issue568StubTransferHistoryGW) ListTransferHistoryFiltered(_ context.Context, req pluginsdk.ListTransferHistoryRequest) (*pluginsdk.TransferHistoryPage, error) {
	return &pluginsdk.TransferHistoryPage{
		Items: g.filteredItems,
		Total: len(g.filteredItems),
		Page:  req.Page,
		Count: req.Count,
	}, nil
}

func TestIssue568_HostCapabilitiesAndTransferHistoryBridgeSanitization(t *testing.T) {
	tmpDir := t.TempDir()
	entries := []pluginsdk.TransferHistoryEntry{
		{
			ID:           1,
			SrcPath:      "/downloads/s1.mkv",
			TMDBID:       209867,
			MediaSource:  "douban",
			MediaID:      "35123456",
			EpisodeGroup: "  5e9f63150020110018a0c7f2 \t",
			Status:       true,
		},
		{
			ID:           2,
			SrcPath:      "/downloads/s2.mkv",
			TMDBID:       999001,
			MediaID:      "bangumi:400602",
			EpisodeGroup: "grp-abs-02",
			Status:       true,
		},
		{
			ID:      3,
			SrcPath: "/downloads/s3.mkv",
			TMDBID:  1396,
			Status:  true,
		},
		{
			ID:      4,
			SrcPath: "/downloads/s4.mkv",
			IMDBID:  "tt0903747",
			Status:  true,
		},
		{
			ID:           5,
			SrcPath:      "/downloads/s5.mkv",
			MediaSource:  "https://evil.example.test/leak",
			MediaID:      "passkey=SHOULD_NOT_LEAK",
			EpisodeGroup: "https://evil.example.test/eg?token=SECRET_EG",
			Status:       true,
		},
		{
			ID:           6,
			SrcPath:      "/downloads/s6.mkv",
			EpisodeGroup: "/etc/passwd",
			Status:       true,
		},
	}
	gw := &issue568StubTransferHistoryGW{
		sinceItems:    entries,
		filteredItems: entries,
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		TransferHistory: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 1. 装配 TransferHistory 后同时宣告历史上下文与事件上下文能力位
	features := mgr.HostFeatures()
	for _, wantFeat := range []string{
		pluginsdk.HostFeatureHistoryRead,
		pluginsdk.HostFeatureTransferHistoryContext,
		pluginsdk.HostFeatureEventTransferCompleteContext,
	} {
		if !slices.Contains(features, wantFeat) {
			t.Fatalf("HostFeatures() missing %q: %v", wantFeat, features)
		}
	}

	// 未装配 TransferHistory 时，不得误报 transfer.history_context.v1，但事件能力位始终可用
	bareMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager(bare) failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	bareFeatures := bareMgr.HostFeatures()
	if !slices.Contains(bareFeatures, pluginsdk.HostFeatureEventTransferCompleteContext) {
		t.Fatalf("bare HostFeatures() should contain %q: %v", pluginsdk.HostFeatureEventTransferCompleteContext, bareFeatures)
	}
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureTransferHistoryContext) {
		t.Fatalf("bare HostFeatures() must not advertise %q: %v", pluginsdk.HostFeatureTransferHistoryContext, bareFeatures)
	}

	const tok = "tok-issue568"
	registerBridgeTestPlugin(mgr, "scraper-568", tok, []string{pluginsdk.PermTransferRead}, []string{pluginsdk.PermTransferRead})
	handler := mgr.buildHostBridgeHandler()

	// 2. 验证 GET /host/v1/capabilities 返回新能力位
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d body=%s", capRec.Code, capRec.Body.String())
	}
	var capsResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capsResp); err != nil {
		t.Fatalf("unmarshal capabilities failed: %v", err)
	}
	for _, wantFeat := range []string{
		pluginsdk.HostFeatureTransferHistoryContext,
		pluginsdk.HostFeatureEventTransferCompleteContext,
	} {
		if !capsResp.HasFeature(wantFeat) {
			t.Fatalf("/host/v1/capabilities missing %q: %v", wantFeat, capsResp.Features)
		}
	}

	// 3. 验证游标增量模式与过滤分页模式两条桥接路径双重守卫与 omitempty 一致
	for _, urlPath := range []string{
		"http://plugin-host/host/v1/transfer/history?since_id=0&limit=50",
		"http://plugin-host/host/v1/transfer/history?page=1&count=50",
	} {
		req := httptest.NewRequest(http.MethodGet, urlPath, nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", urlPath, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, leaked := range []string{"SHOULD_NOT_LEAK", "SECRET_EG", "evil.example.test", "/etc/passwd"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("%s leaked %q: %s", urlPath, leaked, body)
			}
		}

		var page pluginsdk.TransferHistoryPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("%s unmarshal failed: %v", urlPath, err)
		}
		if len(page.Items) != 6 {
			t.Fatalf("%s items len=%d, want 6", urlPath, len(page.Items))
		}
		// Item 1: 显式 douban 主身份不被 tmdbid 覆盖 + episode_group 空白清洗
		if page.Items[0].MediaSource != "douban" || page.Items[0].MediaID != "35123456" || page.Items[0].EpisodeGroup != "5e9f63150020110018a0c7f2" {
			t.Fatalf("%s item[0] mismatch: %+v", urlPath, page.Items[0])
		}
		// Item 2: media_id 带 source:id 前缀规范化且不被辅助 tmdbid 覆盖
		if page.Items[1].MediaSource != "bangumi" || page.Items[1].MediaID != "400602" || page.Items[1].EpisodeGroup != "grp-abs-02" {
			t.Fatalf("%s item[1] mismatch: %+v", urlPath, page.Items[1])
		}
		// Item 3: 缺省按 tmdbid 推导
		if page.Items[2].MediaSource != "tmdb" || page.Items[2].MediaID != "1396" || page.Items[2].EpisodeGroup != "" {
			t.Fatalf("%s item[2] mismatch: %+v", urlPath, page.Items[2])
		}
		// Item 4: 缺省按 imdbid 回退推导
		if page.Items[3].MediaSource != "imdb" || page.Items[3].MediaID != "tt0903747" || page.Items[3].EpisodeGroup != "" {
			t.Fatalf("%s item[3] mismatch: %+v", urlPath, page.Items[3])
		}
		// Item 5 & 6: 脏身份与脏/敏感路径 episode_group 全部置空且 JSON omitempty
		for _, idx := range []int{4, 5} {
			if page.Items[idx].MediaSource != "" || page.Items[idx].MediaID != "" || page.Items[idx].EpisodeGroup != "" {
				t.Fatalf("%s item[%d] should clear dirty fields: %+v", urlPath, idx, page.Items[idx])
			}
			rawItem, _ := json.Marshal(page.Items[idx])
			for _, omitted := range []string{`"media_source"`, `"media_id"`, `"episode_group"`} {
				if strings.Contains(string(rawItem), omitted) {
					t.Fatalf("%s item[%d] should omit %s: %s", urlPath, idx, omitted, string(rawItem))
				}
			}
		}
	}
}

func TestIssue568_TransferCompleteSanitizeAndZeroIOEndToEnd(t *testing.T) {
	t.Run("sanitizeEventPayload_resolves_identity_and_cleans_episode_group", func(t *testing.T) {
		// 1. 显式非 TMDB 主身份不被辅助 tmdb_id 覆盖 + episode_group 去空白
		clean1, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":   int64(56801),
			"tmdb_id":       209867,
			"media_source":  "  Bangumi ",
			"media_id":      " 400602 ",
			"episode_group": "  5e9f63150020110018a0c7f2 \n",
			"success":       true,
		})
		if clean1["media_source"] != "bangumi" || clean1["media_id"] != "400602" || clean1["episode_group"] != "5e9f63150020110018a0c7f2" {
			t.Fatalf("explicit non-TMDB identity mismatch: %+v", clean1)
		}

		// 2. 仅提供 media_source=douban + douban_id（含辅助 tmdb_id），保留 douban 主身份
		clean2, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":  int64(56802),
			"tmdb_id":      157336,
			"douban_id":    "1292000",
			"media_source": "douban",
			"success":      true,
		})
		if clean2["media_source"] != "douban" || clean2["media_id"] != "1292000" {
			t.Fatalf("explicit media_source with douban_id mismatch: %+v", clean2)
		}

		// 3. 缺省时按 tmdb_id -> douban_id -> bangumi_id -> anilist_id -> imdb_id 确定性推导
		cleanTMDB, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id": int64(56803),
			"tmdb_id":     1396,
			"imdb_id":     "tt0903747",
		})
		if cleanTMDB["media_source"] != "tmdb" || cleanTMDB["media_id"] != "1396" {
			t.Fatalf("tmdb fallback mismatch: %+v", cleanTMDB)
		}

		cleanAniList, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id": int64(56804),
			"anilist_id":  154587,
			"imdb_id":     "tt9999999",
		})
		if cleanAniList["media_source"] != "anilist" || cleanAniList["media_id"] != "154587" {
			t.Fatalf("anilist fallback mismatch: %+v", cleanAniList)
		}

		cleanIMDB, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id": int64(56805),
			"imdb_id":     "tt0816692",
		})
		if cleanIMDB["media_source"] != "imdb" || cleanIMDB["media_id"] != "tt0816692" {
			t.Fatalf("imdb fallback mismatch: %+v", cleanIMDB)
		}

		// 4. 空字段与脏/路径/凭据 episode_group 全部拦截并省略
		cleanDirty, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":   int64(56806),
			"media_source":  "https://evil.example.test",
			"media_id":      "token=SECRET_ID",
			"episode_group": "passkey=SECRET_EG",
		})
		for _, omitted := range []string{"media_source", "media_id", "episode_group"} {
			if _, exists := cleanDirty[omitted]; exists {
				t.Fatalf("dirty/empty field %q should be omitted: %+v", omitted, cleanDirty)
			}
		}
		cleanBlank, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id":   int64(56807),
			"episode_group": "   \t\r\n  ",
		})
		if _, exists := cleanBlank["episode_group"]; exists {
			t.Fatalf("blank episode_group should be omitted: %+v", cleanBlank)
		}
	})

	t.Run("end_to_end_transfer_chain_zero_extra_io_preserves_identity_and_episode_group", func(t *testing.T) {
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
		srcFile := filepath.Join(dlDir, "Anime.S01E01.1080p.mkv")
		if err := os.WriteFile(srcFile, []byte("fake-mkv-data"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 零 DB / 零外部网络客户端：验证事件构造与 sanitize 全程纯内存零额外 IO
		mgr := newBatchH08Manager(t, nil)
		bus := eventbus.New(4)
		defer bus.Close()
		unsub := mgr.BindEventBus(bus)
		defer unsub()

		receivedCh := make(chan pluginsdk.PluginEvent, 2)
		const pluginToken = "issue568-e2e-token-01"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/_internal/event" || r.Header.Get(pluginsdk.HeaderPluginToken) != pluginToken {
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
				ID:      "Issue568TransferObserver",
				Name:    "Issue568 Transfer Observer",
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

		// 不配置 HistoryStore / StrmStore / Metadata 网关，确保发射事件不依赖任何 DB 或网络 IO
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: mediaRoot},
			LocalExec: &batch7DPluginLocalCopyExec{},
			Events:    bus,
		})
		rel, err := domain.NewMediaRelPath("TV/Anime (2026)/Season 01/Anime - S01E01.mkv")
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
			Episodes:     []int{1},
			EpisodeGroup: "  5e9f63150020110018a0c7f2  ",
			Media: &domain.MediaInfo{
				Source:    "bangumi",
				Type:      domain.MediaTypeTV,
				Title:     "Anime",
				Year:      "2026",
				TMDBID:    209867,
				BangumiID: 400602,
			},
		})
		if err != nil || out == nil || !out.Status {
			t.Fatalf("TransferChain.Execute failed: out=%+v err=%v", out, err)
		}
		bus.WaitIdle(ctx)

		var got pluginsdk.PluginEvent
		select {
		case got = <-receivedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for transfer.complete event")
		}

		raw, _ := json.Marshal(got.Payload)
		var dto pluginsdk.TransferCompleteEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("unmarshal TransferCompleteEventData failed: %v", err)
		}
		if dto.TMDBID != 209867 ||
			dto.MediaSource != "bangumi" ||
			dto.MediaID != "400602" ||
			dto.EpisodeGroup != "5e9f63150020110018a0c7f2" ||
			dto.Season == nil || *dto.Season != 1 ||
			dto.Episode == nil || *dto.Episode != 1 {
			t.Fatalf("end-to-end TransferCompleteEventData mismatch: %+v (raw=%s)", dto, string(raw))
		}

		// 验证当 task.EpisodeGroup 为空时，自动从 Media.EpisodeGroup 零 IO 回填并保留 douban 主身份
		srcFile2 := filepath.Join(dlDir, "Drama.S02E03.1080p.mkv")
		if err := os.WriteFile(srcFile2, []byte("fake-mkv-data-2"), 0o644); err != nil {
			t.Fatal(err)
		}
		rel2, err := domain.NewMediaRelPath("TV/Drama (2025)/Season 02/Drama - S02E03.mkv")
		if err != nil {
			t.Fatal(err)
		}
		out2, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcFile2,
			DestStorage:  "local",
			MediaRelPath: rel2,
			Mode:         chain.TransferModeLocalCopy,
			Season:       2,
			Episodes:     []int{3},
			Media: &domain.MediaInfo{
				Source:       "douban",
				Type:         domain.MediaTypeTV,
				Title:        "Drama",
				Year:         "2025",
				TMDBID:       157336,
				DoubanID:     "35123456",
				EpisodeGroup: "grp-from-media-info",
			},
		})
		if err != nil || out2 == nil || !out2.Status {
			t.Fatalf("TransferChain.Execute(media fallback) failed: out=%+v err=%v", out2, err)
		}
		bus.WaitIdle(ctx)

		var got2 pluginsdk.PluginEvent
		select {
		case got2 = <-receivedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for second transfer.complete event")
		}
		raw2, _ := json.Marshal(got2.Payload)
		var dto2 pluginsdk.TransferCompleteEventData
		if err := json.Unmarshal(raw2, &dto2); err != nil {
			t.Fatalf("unmarshal second TransferCompleteEventData failed: %v", err)
		}
		if dto2.MediaSource != "douban" || dto2.MediaID != "35123456" || dto2.EpisodeGroup != "grp-from-media-info" || dto2.TMDBID != 157336 {
			t.Fatalf("end-to-end media fallback TransferCompleteEventData mismatch: %+v (raw=%s)", dto2, string(raw2))
		}
	})
}
