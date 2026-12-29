package pluginsdk_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue552_RecognizeMediaFeatureAndJSONContract(t *testing.T) {
	if pluginsdk.HostFeatureMediaRecognizeIdentity != "media.recognize.identity.v1" {
		t.Fatalf("HostFeatureMediaRecognizeIdentity = %q, want %q", pluginsdk.HostFeatureMediaRecognizeIdentity, "media.recognize.identity.v1")
	}

	initReq := pluginsdk.InitRequest{
		PluginID:     "DownloadTagDemo",
		HostFeatures: []string{pluginsdk.HostFeatureMediaRecognize, pluginsdk.HostFeatureMediaRecognizeIdentity},
	}
	if !initReq.HasHostFeature(pluginsdk.HostFeatureMediaRecognizeIdentity) {
		t.Fatalf("InitRequest.HasHostFeature 应识别 %s", pluginsdk.HostFeatureMediaRecognizeIdentity)
	}
	if !initReq.HasHostFeature("MEDIA.RECOGNIZE.IDENTITY.V1") {
		t.Fatal("InitRequest.HasHostFeature 应大小写不敏感")
	}

	caps := &pluginsdk.HostCapabilitiesResponse{
		Features: []string{pluginsdk.HostFeatureCapabilitiesEndpoint, pluginsdk.HostFeatureMediaRecognizeIdentity},
	}
	if !caps.HasFeature(pluginsdk.HostFeatureMediaRecognizeIdentity) {
		t.Fatalf("HostCapabilitiesResponse.HasFeature 应识别 %s", pluginsdk.HostFeatureMediaRecognizeIdentity)
	}

	// 1. 仅本地解析无匹配：必须显式输出 "recognized":false，省略空 identity 与 degraded/error_code，保留本地解析字段
	s1, e2 := 1, 2
	localOnly := pluginsdk.MediaRecognizeResponse{
		Recognized:   false,
		Title:        "Unknown Demo Show",
		Year:         "2025",
		Type:         "电视剧",
		Season:       &s1,
		Episode:      &e2,
		Resolution:   "1080p",
		VideoCodec:   "H.265",
		ReleaseGroup: "DemoGroup",
	}
	rawLocal, err := json.Marshal(localOnly)
	if err != nil {
		t.Fatalf("序列化仅本地解析响应失败: %v", err)
	}
	localJSON := string(rawLocal)
	if !strings.Contains(localJSON, `"recognized":false`) {
		t.Fatalf("仅本地解析响应必须显式输出 recognized=false: %s", localJSON)
	}
	for _, omitKey := range []string{`"media_source"`, `"media_id"`, `"degraded"`, `"error_code"`} {
		if strings.Contains(localJSON, omitKey) {
			t.Fatalf("仅本地解析无匹配响应不应输出 %s: %s", omitKey, localJSON)
		}
	}

	var decodedLocal pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal(rawLocal, &decodedLocal); err != nil {
		t.Fatalf("反序列化仅本地解析响应失败: %v", err)
	}
	if decodedLocal.Recognized || decodedLocal.Degraded || decodedLocal.ErrorCode != "" ||
		decodedLocal.MediaSource != "" || decodedLocal.MediaID != "" ||
		decodedLocal.Title != "Unknown Demo Show" || decodedLocal.Season == nil || *decodedLocal.Season != 1 ||
		decodedLocal.Episode == nil || *decodedLocal.Episode != 2 {
		t.Fatalf("仅本地解析响应往返不符: %+v", decodedLocal)
	}

	// 2. 元数据命中：recognized=true + 规范 media_source/media_id
	matched := pluginsdk.MediaRecognizeResponse{
		Recognized:  true,
		MediaSource: "tmdb",
		MediaID:     "603",
		Title:       "黑客帝国",
		Year:        "1999",
		Type:        "电影",
		TMDBID:      603,
		IMDBID:      "tt0133093",
	}
	rawMatched, err := json.Marshal(matched)
	if err != nil {
		t.Fatalf("序列化元数据命中响应失败: %v", err)
	}
	matchedJSON := string(rawMatched)
	if !strings.Contains(matchedJSON, `"recognized":true`) ||
		!strings.Contains(matchedJSON, `"media_source":"tmdb"`) ||
		!strings.Contains(matchedJSON, `"media_id":"603"`) {
		t.Fatalf("元数据命中响应缺少关键字段: %s", matchedJSON)
	}
	if strings.Contains(matchedJSON, `"degraded"`) || strings.Contains(matchedJSON, `"error_code"`) {
		t.Fatalf("元数据命中响应不应输出 degraded/error_code: %s", matchedJSON)
	}

	// 3. 元数据瞬时查询异常降级：recognized=false + degraded=true + error_code
	degraded := pluginsdk.MediaRecognizeResponse{
		Recognized: false,
		Degraded:   true,
		ErrorCode:  pluginsdk.MediaRecognizeErrTimeout,
		Title:      "Slow Upstream Film",
		Year:       "2024",
		Type:       "电影",
	}
	rawDegraded, err := json.Marshal(degraded)
	if err != nil {
		t.Fatalf("序列化降级响应失败: %v", err)
	}
	var decodedDegraded pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal(rawDegraded, &decodedDegraded); err != nil {
		t.Fatalf("反序列化降级响应失败: %v", err)
	}
	if decodedDegraded.Recognized || !decodedDegraded.Degraded || decodedDegraded.ErrorCode != pluginsdk.MediaRecognizeErrTimeout || decodedDegraded.Title != "Slow Upstream Film" {
		t.Fatalf("降级响应往返不符: %+v", decodedDegraded)
	}

	// 4. 向后兼容旧宿主 JSON（无 recognized/media_source/media_id/degraded/error_code）
	legacyJSON := `{"title":"Legacy Title","year":"2020","type":"电影","tmdb_id":100}`
	var decodedLegacy pluginsdk.MediaRecognizeResponse
	if err := json.Unmarshal([]byte(legacyJSON), &decodedLegacy); err != nil {
		t.Fatalf("反序列化旧宿主响应失败: %v", err)
	}
	if decodedLegacy.Recognized || decodedLegacy.Degraded || decodedLegacy.ErrorCode != "" ||
		decodedLegacy.Title != "Legacy Title" || decodedLegacy.TMDBID != 100 {
		t.Fatalf("旧宿主响应零值兼容不符: %+v", decodedLegacy)
	}
}

func TestIssue552_HostClientRecognizeMediaRoundTrip(t *testing.T) {
	sockPath := shortTempSock(t, "recog-signal.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/host/v1/media/recognize" || r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			var req pluginsdk.MediaRecognizeRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Title {
			case "The.Matrix.1999.1080p.mkv":
				_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeResponse{
					Recognized:  true,
					MediaSource: "tmdb",
					MediaID:     "603",
					Title:       "黑客帝国",
					Year:        "1999",
					Type:        "电影",
					TMDBID:      603,
				})
			case "Unknown.Local.Only.S01E03.1080p.mkv":
				s1, e3 := 1, 3
				_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeResponse{
					Recognized: false,
					Title:      "Unknown Local Only",
					Type:       "电视剧",
					Season:     &s1,
					Episode:    &e3,
					Resolution: "1080p",
				})
			default:
				_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeResponse{
					Recognized: false,
					Degraded:   true,
					ErrorCode:  pluginsdk.MediaRecognizeErrUpstreamError,
					Title:      "Upstream Outage",
					Type:       "电影",
				})
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := pluginsdk.NewHostClient(sockPath, "test-token")
	ctx := context.Background()

	hit, err := cli.RecognizeMedia(ctx, pluginsdk.MediaRecognizeRequest{Title: "The.Matrix.1999.1080p.mkv"})
	if err != nil {
		t.Fatalf("RecognizeMedia 命中场景失败: %v", err)
	}
	if !hit.Recognized || hit.MediaSource != "tmdb" || hit.MediaID != "603" || hit.Degraded || hit.ErrorCode != "" {
		t.Fatalf("命中场景响应不符: %+v", hit)
	}

	miss, err := cli.RecognizeMedia(ctx, pluginsdk.MediaRecognizeRequest{Title: "Unknown.Local.Only.S01E03.1080p.mkv"})
	if err != nil {
		t.Fatalf("RecognizeMedia 仅本地解析场景失败: %v", err)
	}
	if miss.Recognized || miss.Degraded || miss.ErrorCode != "" || miss.MediaSource != "" || miss.MediaID != "" ||
		miss.Title != "Unknown Local Only" || miss.Season == nil || *miss.Season != 1 || miss.Episode == nil || *miss.Episode != 3 {
		t.Fatalf("仅本地解析场景响应不符: %+v", miss)
	}

	deg, err := cli.RecognizeMedia(ctx, pluginsdk.MediaRecognizeRequest{Title: "Upstream.Outage.2025.mkv"})
	if err != nil {
		t.Fatalf("RecognizeMedia 降级场景失败: %v", err)
	}
	if deg.Recognized || !deg.Degraded || deg.ErrorCode != pluginsdk.MediaRecognizeErrUpstreamError || deg.Title != "Upstream Outage" {
		t.Fatalf("降级场景响应不符: %+v", deg)
	}
}
