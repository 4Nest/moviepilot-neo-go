package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue552StubRecognizeGateway struct {
	fn func(ctx context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error)
}

func (s issue552StubRecognizeGateway) Recognize(ctx context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error) {
	return s.fn(ctx, req)
}

func TestIssue552_HostFeaturesAndRecognizeBridgeSignalContract(t *testing.T) {
	// 1. 未装配 MediaRecognize 时不得宣告 media.recognize.v1 / media.recognize.identity.v1
	bareDir := t.TempDir()
	bareMgr, err := NewManager(Config{PluginsDir: bareDir, ConfigDir: bareDir, CoreVersion: "v1.0.9"}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	for _, feat := range []string{pluginsdk.HostFeatureMediaRecognize, pluginsdk.HostFeatureMediaRecognizeIdentity} {
		if slices.Contains(bareMgr.HostFeatures(), feat) {
			t.Fatalf("未装配 MediaRecognize 时不应宣告 %q: %v", feat, bareMgr.HostFeatures())
		}
	}

	// 2. 装配 MediaRecognize 后应在 HostFeatures 与 /host/v1/capabilities 宣告新能力位，并完整透传响应语义
	s1, e4 := 1, 4
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir, CoreVersion: "v1.0.9"}, Capabilities{
		MediaRecognize: issue552StubRecognizeGateway{
			fn: func(_ context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error) {
				switch req.Title {
				case "matched-bangumi":
					return &pluginsdk.MediaRecognizeResponse{
						Recognized:  true,
						MediaSource: "bangumi",
						MediaID:     "400602",
						Title:       "葬送的芙莉莲",
						Year:        "2023",
						Type:        "电视剧",
						Season:      &s1,
						Episode:     &e4,
					}, nil
				case "local-only":
					return &pluginsdk.MediaRecognizeResponse{
						Recognized: false,
						Title:      "No Match Title",
						Year:       "2025",
						Type:       "电视剧",
						Season:     &s1,
						Episode:    &e4,
						Resolution: "2160p",
					}, nil
				case "degraded-timeout":
					return &pluginsdk.MediaRecognizeResponse{
						Recognized: false,
						Degraded:   true,
						ErrorCode:  pluginsdk.MediaRecognizeErrTimeout,
						Title:      "Timeout Title",
						Year:       "2025",
						Type:       "电影",
					}, nil
				default:
					return nil, errors.New("upstream failed at https://api.example.invalid/v3?api_key=secret123")
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	features := mgr.HostFeatures()
	for _, want := range []string{pluginsdk.HostFeatureMediaRecognize, pluginsdk.HostFeatureMediaRecognizeIdentity} {
		if !slices.Contains(features, want) {
			t.Fatalf("HostFeatures 缺少 %q: %v", want, features)
		}
	}

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "TagPluginDemo",
			Permissions: []string{pluginsdk.PermMediaRecognize},
		},
		grants: &PluginGrantRecord{
			PluginID: "TagPluginDemo",
			Granted:  []string{pluginsdk.PermMediaRecognize},
		},
	}
	mgr.registerPluginToken(mp, "tok-issue552")
	handler := mgr.buildHostBridgeHandler()

	// 2a. 验证 GET /host/v1/capabilities 宣告 media.recognize.identity.v1
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue552")
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities 预期 200，实际 %d: %s", capRec.Code, capRec.Body.String())
	}
	var capResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capResp); err != nil {
		t.Fatalf("解码 capabilities 失败: %v", err)
	}
	if !capResp.HasFeature(pluginsdk.HostFeatureMediaRecognizeIdentity) {
		t.Fatalf("/host/v1/capabilities 缺少 %s: %+v", pluginsdk.HostFeatureMediaRecognizeIdentity, capResp.Features)
	}

	doRecognize := func(title string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(pluginsdk.MediaRecognizeRequest{Title: title})
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/recognize", bytes.NewReader(body))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue552")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 2b. 命中元数据（Bangumi）
	recHit := doRecognize("matched-bangumi")
	if recHit.Code != http.StatusOK {
		t.Fatalf("matched-bangumi 预期 200，实际 %d: %s", recHit.Code, recHit.Body.String())
	}
	var hitOut pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal(recHit.Body.Bytes(), &hitOut); err != nil {
		t.Fatalf("解码命中响应失败: %v", err)
	}
	if !hitOut.Recognized || hitOut.MediaSource != "bangumi" || hitOut.MediaID != "400602" || hitOut.Degraded || hitOut.ErrorCode != "" {
		t.Fatalf("Bangumi 命中透传不符: %+v", hitOut)
	}

	// 2c. 仅本地解析无匹配：JSON 中必须显式包含 "recognized":false 且不带 degraded/error_code
	recLocal := doRecognize("local-only")
	if recLocal.Code != http.StatusOK {
		t.Fatalf("local-only 预期 200，实际 %d: %s", recLocal.Code, recLocal.Body.String())
	}
	if !strings.Contains(recLocal.Body.String(), `"recognized":false`) {
		t.Fatalf("local-only 响应 JSON 必须显式包含 recognized=false: %s", recLocal.Body.String())
	}
	var localOut pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal(recLocal.Body.Bytes(), &localOut); err != nil {
		t.Fatalf("解码仅本地解析响应失败: %v", err)
	}
	if localOut.Recognized || localOut.Degraded || localOut.ErrorCode != "" ||
		localOut.MediaSource != "" || localOut.MediaID != "" ||
		localOut.Title != "No Match Title" || localOut.Resolution != "2160p" {
		t.Fatalf("仅本地解析透传不符: %+v", localOut)
	}

	// 2d. 元数据瞬时异常降级
	recDeg := doRecognize("degraded-timeout")
	if recDeg.Code != http.StatusOK {
		t.Fatalf("degraded-timeout 预期 200，实际 %d: %s", recDeg.Code, recDeg.Body.String())
	}
	var degOut pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal(recDeg.Body.Bytes(), &degOut); err != nil {
		t.Fatalf("解码降级响应失败: %v", err)
	}
	if degOut.Recognized || !degOut.Degraded || degOut.ErrorCode != pluginsdk.MediaRecognizeErrTimeout || degOut.Title != "Timeout Title" {
		t.Fatalf("降级透传不符: %+v", degOut)
	}

	// 2e. 硬错误脱敏：不透出敏感凭据
	recErr := doRecognize("hard-error")
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("hard-error 预期 500，实际 %d", recErr.Code)
	}
	if strings.Contains(recErr.Body.String(), "secret123") {
		t.Fatalf("硬错误响应不得泄露 api_key: %s", recErr.Body.String())
	}
}
