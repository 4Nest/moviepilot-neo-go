package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue536StubMediaSearchGateway struct {
	fn func(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error)
}

func (s issue536StubMediaSearchGateway) SearchMedia(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
	return s.fn(ctx, req)
}

func TestIssue536_HostFeaturesAndMetadataSearchBridgeStatusMapping(t *testing.T) {
	// 1. 未装配 MediaSearch 时不应宣告 HostFeatureMetadataSearchIMDB
	bareDir := t.TempDir()
	bareMgr, err := NewManager(Config{PluginsDir: bareDir, ConfigDir: bareDir, CoreVersion: "v1.0.9"}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureMetadataSearchIMDB) {
		t.Fatalf("未装配 MediaSearch 时不应宣告 %q: %v", pluginsdk.HostFeatureMetadataSearchIMDB, bareMgr.HostFeatures())
	}

	// 2. 装配 MediaSearch 后应在 HostFeatures 与 /host/v1/capabilities 宣告 HostFeatureMetadataSearchIMDB
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir, CoreVersion: "v1.0.9"}, Capabilities{
		MediaSearch: issue536StubMediaSearchGateway{
			fn: func(_ context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
				switch {
				case req.IMDBID == "tt0133093":
					return &pluginsdk.MediaSearchResponse{
						Items: []pluginsdk.MediaCandidate{
							{Title: "黑客帝国", Year: "1999", Type: "电影", TMDBID: 603, IMDBID: "tt0133093"},
						},
					}, nil
				case req.IMDBID == "bad":
					return nil, fmt.Errorf("%w: 无效的 IMDB ID", ErrMetadataInvalidParam)
				case req.IMDBID == "tt9999999":
					return nil, fmt.Errorf("%w: 未命中", ErrMetadataNotFound)
				case req.IMDBID == "tt5030000":
					return nil, fmt.Errorf("%w: TMDB 未配置", ErrMetadataUnavailable)
				default:
					return nil, errors.New("upstream error")
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureMetadataSearchIMDB) {
		t.Fatalf("HostFeatures 缺少 %q: %v", pluginsdk.HostFeatureMetadataSearchIMDB, mgr.HostFeatures())
	}

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "SubNotifyDemo",
			Permissions: []string{pluginsdk.PermMetadataRead},
		},
		grants: &PluginGrantRecord{
			PluginID: "SubNotifyDemo",
			Granted:  []string{pluginsdk.PermMetadataRead},
		},
	}
	mgr.registerPluginToken(mp, "tok-issue536")
	handler := mgr.buildHostBridgeHandler()

	// 验证 /host/v1/capabilities 暴露能力位
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue536")
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities 预期 200，实际 %d", capRec.Code)
	}
	var caps pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("解析 capabilities 失败: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureMetadataSearchIMDB) {
		t.Fatalf("/host/v1/capabilities 缺少 %q: %+v", pluginsdk.HostFeatureMetadataSearchIMDB, caps.Features)
	}

	// 验证 /host/v1/metadata/search 正常响应与错误码映射
	postSearch := func(payload pluginsdk.MediaSearchRequest) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/metadata/search", bytes.NewReader(body))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue536")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	okRec := postSearch(pluginsdk.MediaSearchRequest{IMDBID: "tt0133093"})
	if okRec.Code != http.StatusOK {
		t.Fatalf("成功场景预期 200，实际 %d: %s", okRec.Code, okRec.Body.String())
	}
	var okResp pluginsdk.MediaSearchResponse
	if err := json.Unmarshal(okRec.Body.Bytes(), &okResp); err != nil || len(okResp.Items) != 1 || okResp.Items[0].TMDBID != 603 || okResp.Items[0].IMDBID != "tt0133093" {
		t.Fatalf("成功响应内容异常: err=%v resp=%+v", err, okResp)
	}

	cases := []struct {
		imdbID   string
		wantCode int
	}{
		{"bad", http.StatusBadRequest},
		{"tt9999999", http.StatusNotFound},
		{"tt5030000", http.StatusServiceUnavailable},
		{"tt5000000", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		rec := postSearch(pluginsdk.MediaSearchRequest{IMDBID: tc.imdbID})
		if rec.Code != tc.wantCode {
			t.Fatalf("imdb_id=%s 预期 HTTP %d，实际 %d: %s", tc.imdbID, tc.wantCode, rec.Code, rec.Body.String())
		}
		var apiErr pluginsdk.APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err != nil || apiErr.Success || apiErr.Message == "" {
			t.Fatalf("imdb_id=%s 应返回带 message 的结构化错误，实际: %s", tc.imdbID, rec.Body.String())
		}
	}
}
