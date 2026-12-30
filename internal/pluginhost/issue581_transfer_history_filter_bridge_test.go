package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue581StubFilterTransferGW struct {
	sinceCalled    int
	filteredCalled int
	lastReq        pluginsdk.ListTransferHistoryRequest
	items          []pluginsdk.TransferHistoryEntry
}

func (g *issue581StubFilterTransferGW) ListTransferHistorySince(_ context.Context, _ int64, _ int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	g.sinceCalled++
	return g.items, false, nil
}

func (g *issue581StubFilterTransferGW) ListTransferHistoryFiltered(_ context.Context, req pluginsdk.ListTransferHistoryRequest) (*pluginsdk.TransferHistoryPage, error) {
	g.filteredCalled++
	g.lastReq = req
	items := g.items
	if items == nil {
		items = []pluginsdk.TransferHistoryEntry{}
	}
	return &pluginsdk.TransferHistoryPage{
		Items:   items,
		Total:   len(items),
		Page:    req.Page,
		Count:   req.Count,
		HasMore: false,
	}, nil
}

type issue581BasicOnlyTransferGW struct{}

func (g *issue581BasicOnlyTransferGW) ListTransferHistorySince(_ context.Context, _ int64, _ int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	return []pluginsdk.TransferHistoryEntry{}, false, nil
}

func TestIssue581_CapabilitiesAndFilterModeDispatch(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 未装配 TransferHistory 时不宣告 transfer.history_filter_identity.v1
	bareMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager(bare) failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureTransferHistoryFilterIdentity) {
		t.Fatalf("bare HostFeatures must not advertise %q", pluginsdk.HostFeatureTransferHistoryFilterIdentity)
	}

	// 2. 仅实现基础游标接口（未实现 TransferHistoryFilterGateway）时不宣告，且传入任一新参数返回 501
	basicMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		TransferHistory: &issue581BasicOnlyTransferGW{},
	})
	if err != nil {
		t.Fatalf("NewManager(basic) failed: %v", err)
	}
	defer basicMgr.Shutdown(context.Background())
	if slices.Contains(basicMgr.HostFeatures(), pluginsdk.HostFeatureTransferHistoryFilterIdentity) {
		t.Fatalf("basic-only HostFeatures must not advertise %q", pluginsdk.HostFeatureTransferHistoryFilterIdentity)
	}
	const tokBasic = "tok-581-basic"
	registerBridgeTestPlugin(basicMgr, "plug-581-basic", tokBasic, []string{pluginsdk.PermTransferRead}, []string{pluginsdk.PermTransferRead})
	basicHandler := basicMgr.buildHostBridgeHandler()
	for _, rawURL := range []string{
		"http://plugin-host/host/v1/transfer/history?media_source=tmdb&media_id=12345",
		"http://plugin-host/host/v1/transfer/history?tmdbid=12345",
		"http://plugin-host/host/v1/transfer/history?type=tv",
	} {
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, tokBasic)
		rec := httptest.NewRecorder()
		basicHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s on basic-only gw: status=%d, want 501, body=%s", rawURL, rec.Code, rec.Body.String())
		}
	}

	// 3. 实现 TransferHistoryFilterGateway 时正确宣告能力位
	gw := &issue581StubFilterTransferGW{
		items: []pluginsdk.TransferHistoryEntry{
			{
				ID:          101,
				SrcPath:     "/downloads/show/s01e01.mkv",
				MediaSource: "my.plugin-v1",
				MediaID:     "item-001",
				Status:      true,
			},
		},
	}
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		TransferHistory: gw,
	})
	if err != nil {
		t.Fatalf("NewManager(filter) failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureTransferHistoryFilterIdentity) {
		t.Fatalf("HostFeatures missing %q: %v", pluginsdk.HostFeatureTransferHistoryFilterIdentity, mgr.HostFeatures())
	}

	const tok = "tok-581-filter"
	registerBridgeTestPlugin(mgr, "plug-581-filter", tok, []string{pluginsdk.PermTransferRead}, []string{pluginsdk.PermTransferRead})
	handler := mgr.buildHostBridgeHandler()

	// 验证 /host/v1/capabilities 返回能力位
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d body=%s", capRec.Code, capRec.Body.String())
	}
	var capResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capResp); err != nil {
		t.Fatalf("unmarshal capabilities failed: %v", err)
	}
	if !capResp.HasFeature(pluginsdk.HostFeatureTransferHistoryFilterIdentity) {
		t.Fatalf("/host/v1/capabilities missing %q: %v", pluginsdk.HostFeatureTransferHistoryFilterIdentity, capResp.Features)
	}

	// 4. 缺省新参数（含空值 query param）保持游标模式 100% 向后兼容
	for _, cursorURL := range []string{
		"http://plugin-host/host/v1/transfer/history?since_id=0&limit=50",
		"http://plugin-host/host/v1/transfer/history?since_id=0&limit=20&media_source=&media_id=&tmdbid=&type=",
	} {
		beforeSince := gw.sinceCalled
		beforeFiltered := gw.filteredCalled
		req := httptest.NewRequest(http.MethodGet, cursorURL, nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("cursor %s status=%d body=%s", cursorURL, rec.Code, rec.Body.String())
		}
		if gw.sinceCalled != beforeSince+1 || gw.filteredCalled != beforeFiltered {
			t.Fatalf("cursor %s should dispatch to ListTransferHistorySince: since=%d filtered=%d",
				cursorURL, gw.sinceCalled, gw.filteredCalled)
		}
	}

	// 5. 合法新参数组合触发过滤模式并按契约归一化
	validCases := []struct {
		name       string
		query      url.Values
		wantSource string
		wantID     string
		wantTMDB   int
		wantType   string
	}{
		{
			name:       "themoviedb_alias_normalized",
			query:      url.Values{"media_source": {"  TheMovieDB "}, "media_id": {" 12345 "}},
			wantSource: "tmdb",
			wantID:     "12345",
		},
		{
			name:       "same_source_prefix_stripped",
			query:      url.Values{"media_source": {"Bangumi"}, "media_id": {"bangumi:400602"}},
			wantSource: "bangumi",
			wantID:     "400602",
		},
		{
			name:       "dynamic_source_with_dot_and_dash",
			query:      url.Values{"media_source": {"My.Plugin-V1"}, "media_id": {"item-001"}},
			wantSource: "my.plugin-v1",
			wantID:     "item-001",
		},
		{
			name:     "tmdbid_only_enters_filter_mode",
			query:    url.Values{"tmdbid": {" 209867 "}},
			wantTMDB: 209867,
		},
		{
			name:     "type_tv_uppercase_trimmed",
			query:    url.Values{"type": {" TV "}},
			wantType: "tv",
		},
		{
			name:       "all_combined",
			query:      url.Values{"media_source": {"douban"}, "media_id": {"35123456"}, "tmdbid": {"157336"}, "type": {"Movie"}, "status": {"true"}, "page": {"1"}, "count": {"200"}},
			wantSource: "douban",
			wantID:     "35123456",
			wantTMDB:   157336,
			wantType:   "movie",
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			beforeFiltered := gw.filteredCalled
			req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/transfer/history?"+tc.query.Encode(), nil)
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if gw.filteredCalled != beforeFiltered+1 {
				t.Fatalf("expected filter gateway call, filteredCalled=%d", gw.filteredCalled)
			}
			if gw.lastReq.MediaSource != tc.wantSource || gw.lastReq.MediaID != tc.wantID ||
				gw.lastReq.TMDBID != tc.wantTMDB || gw.lastReq.Type != tc.wantType {
				t.Fatalf("got req=(source=%q id=%q tmdbid=%d type=%q), want=(%q %q %d %q)",
					gw.lastReq.MediaSource, gw.lastReq.MediaID, gw.lastReq.TMDBID, gw.lastReq.Type,
					tc.wantSource, tc.wantID, tc.wantTMDB, tc.wantType)
			}
			// 验证动态带点号来源经过 sanitizeTransferHistoryEntries 仍完整保留
			var page pluginsdk.TransferHistoryPage
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("unmarshal response failed: %v", err)
			}
			if len(page.Items) != 1 || page.Items[0].MediaSource != "my.plugin-v1" || page.Items[0].MediaID != "item-001" {
				t.Fatalf("dynamic source entry sanitized unexpectedly: %+v", page.Items)
			}
		})
	}

	// 6. 空结果返回 HTTP 200 且 items 为 JSON 空数组 []（绝非 null）
	gw.items = nil
	emptyReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/transfer/history?media_source=tmdb&media_id=9999999&status=true&page=1&count=200", nil)
	emptyReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	emptyRec := httptest.NewRecorder()
	handler.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty result status=%d, want 200, body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	if !strings.Contains(emptyRec.Body.String(), `"items":[]`) {
		t.Fatalf("empty result must serialize items as [], got: %s", emptyRec.Body.String())
	}
}

func TestIssue581_TransferHistoryFilterValidationErrors(t *testing.T) {
	tmpDir := t.TempDir()
	gw := &issue581StubFilterTransferGW{}
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		TransferHistory: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	const tok = "tok-581-invalid"
	registerBridgeTestPlugin(mgr, "plug-581-invalid", tok, []string{pluginsdk.PermTransferRead}, []string{pluginsdk.PermTransferRead})
	handler := mgr.buildHostBridgeHandler()

	invalidCases := []struct {
		name      string
		query     url.Values
		noReflect string
	}{
		{"orphan_media_source", url.Values{"media_source": {"tmdb"}}, ""},
		{"orphan_media_id", url.Values{"media_id": {"12345"}}, ""},
		{"source_url", url.Values{"media_source": {"https://example.invalid/x"}, "media_id": {"123"}}, "example.invalid"},
		{"source_dotdot", url.Values{"media_source": {"bad..src"}, "media_id": {"123"}}, "bad..src"},
		{"source_slash", url.Values{"media_source": {"bad/src"}, "media_id": {"123"}}, "bad/src"},
		{"source_digit_prefix", url.Values{"media_source": {"9custom"}, "media_id": {"123"}}, "9custom"},
		{"source_too_long", url.Values{"media_source": {strings.Repeat("a", 65)}, "media_id": {"123"}}, ""},
		{"source_control_char", url.Values{"media_source": {"tmdb\n"}, "media_id": {"123"}}, ""},
		{"source_nul_only", url.Values{"media_source": {"\x00"}}, ""},
		{"source_alias_tmdb_id", url.Values{"media_source": {"tmdb_id"}, "media_id": {"123"}}, ""},
		{"id_url", url.Values{"media_source": {"tmdb"}, "media_id": {"https://example.invalid/id"}}, "example.invalid"},
		{"id_path_slash", url.Values{"media_source": {"tmdb"}, "media_id": {"a/b"}}, ""},
		{"id_backslash", url.Values{"media_source": {"tmdb"}, "media_id": {"a\\b"}}, ""},
		{"id_dotdot", url.Values{"media_source": {"tmdb"}, "media_id": {".."}}, ""},
		{"id_query_secret", url.Values{"media_source": {"tmdb"}, "media_id": {"123?token=SECRET_581"}}, "SECRET_581"},
		{"id_space", url.Values{"media_source": {"tmdb"}, "media_id": {"123 456"}}, ""},
		{"id_control_char", url.Values{"media_source": {"tmdb"}, "media_id": {"123\r"}}, ""},
		{"id_too_long", url.Values{"media_source": {"tmdb"}, "media_id": {strings.Repeat("9", 129)}}, ""},
		{"id_prefix_conflict", url.Values{"media_source": {"tmdb"}, "media_id": {"bangumi:999"}}, ""},
		{"id_empty_after_colon", url.Values{"media_source": {"bangumi"}, "media_id": {"bangumi:"}}, ""},
		{"id_empty_before_colon", url.Values{"media_source": {"bangumi"}, "media_id": {":999"}}, ""},
		{"tmdbid_zero", url.Values{"tmdbid": {"0"}}, ""},
		{"tmdbid_negative", url.Values{"tmdbid": {"-10"}}, ""},
		{"tmdbid_non_int", url.Values{"tmdbid": {"abc"}}, ""},
		{"tmdbid_float", url.Values{"tmdbid": {"12.3"}}, ""},
		{"tmdbid_control_char", url.Values{"tmdbid": {"123\n"}}, ""},
		{"type_invalid_anime", url.Values{"type": {"anime"}}, ""},
		{"type_invalid_series", url.Values{"type": {"series"}}, ""},
		{"type_invalid_chinese_movie", url.Values{"type": {"电影"}}, ""},
		{"type_invalid_chinese_tv", url.Values{"type": {"电视剧"}}, ""},
		{"type_control_char", url.Values{"type": {"tv\x00"}}, ""},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			beforeFiltered := gw.filteredCalled
			beforeSince := gw.sinceCalled
			req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/transfer/history?"+tc.query.Encode(), nil)
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status=%d, want 400, body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if gw.filteredCalled != beforeFiltered || gw.sinceCalled != beforeSince {
				t.Fatalf("%s: invalid request must not invoke gateway", tc.name)
			}
			if tc.noReflect != "" && strings.Contains(rec.Body.String(), tc.noReflect) {
				t.Fatalf("%s: 400 response must not reflect sensitive input %q: %s", tc.name, tc.noReflect, rec.Body.String())
			}
		})
	}
}
