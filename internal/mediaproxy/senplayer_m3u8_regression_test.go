package mediaproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestSenPlayerMasterM3U8RewrittenToDirectStream302 回归验证实盘故障：
// 当 Emby 尚未探测新入库 STRM 轨道并在 PlaybackInfo 中返回 DirectStreamUrl=/videos/{id}/master.m3u8?...&TranscodeReasons=VideoCodecNotSupported 时，
// Neo-Warp 必须将其重建为标准 /emby/Videos/{id}/stream.{ext}?Static=true&...&neo_sig=... 并透传 DeviceId，
// 确保 SenPlayer 等第三方客户端命中 302 直连而不穿透回 Emby 触发 ffmpeg -vn -an -sn 500 报错。
func TestSenPlayerMasterM3U8RewrittenToDirectStream302(t *testing.T) {
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "ctunvj9cg0wwmdzi5",
		RemoteFileID: "3589091816663680454",
		CloudPath:    "/media/Movie/动画电影/银魂 (2026)/银魂.mkv",
		StrmPath:     "/media/strm/Movie/动画电影/银魂 (2026)/银魂.strm",
		MediaRelPath: "Movie/动画电影/银魂 (2026)/银魂.mkv",
		FileSize:     5828531754,
	})
	_ = store.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc:ctunvj9cg0wwmdzi5",
		MediaRelPath: "Movie/动画电影/银魂 (2026)/银魂.mkv",
		PickCode:     "ctunvj9cg0wwmdzi5",
		FileSize:     5828531754,
		Container:    "mkv",
		RuntimeTicks: 74354560000,
		ProbeStatus:  "ready",
		Streams: []domain.MediaStream{
			{Type: "Video", Codec: "hevc", Width: 1920, Height: 1080, Index: 0},
			{Type: "Audio", Codec: "dts", Channels: 6, Index: 1},
		},
	})

	var upstreamStreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{
					{
						"Id":                   "mediasource_218541",
						"Path":                 "http://192.168.2.110:4500/redirect/p/ctunvj9cg0wwmdzi5/02275baed63220a2/movie.mkv",
						"Protocol":             "Http",
						"SupportsDirectPlay":   false,
						"SupportsDirectStream": false,
						"SupportsTranscoding":  true,
						"DirectStreamUrl":      "/videos/218541/master.m3u8?BreakOnNonKeyFrames=True&DeviceId=44cfa58b-6010-4fc4-b37f-bc0ad6640f4e&MediaSourceId=mediasource_218541&PlaySessionId=ea7d54f8&TranscodeReasons=VideoCodecNotSupported&api_key=tok123",
						"TranscodingUrl":       "/videos/218541/master.m3u8?MediaSourceId=mediasource_218541&TranscodeReasons=VideoCodecNotSupported",
					},
				},
			})
		default:
			upstreamStreamHits.Add(1)
			http.Error(w, "should not fallback to upstream transcode", http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()

	var resolvedDeviceID string
	resolver := &stubCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			resolvedDeviceID = req.DeviceID
			return &domain.CloudDirectLink{
				URL: "https://cdnfhnfile.115cdn.net/mock-video.mkv?t=9999999999",
			}, nil
		},
	}

	proxy, err := NewProxy(Config{
		ServerName:              "Emby",
		ServerType:              "emby",
		UpstreamURL:             upstream.URL,
		SigningSecret:           "test-secret-senplayer-m3u8",
		BlockFFprobeOnHit:       true,
		DisableTranscodeForStrm: true,
		StrmStore:               store,
		CloudResolver:           resolver,
		MediaReader: &stubMediaReader{
			itemMeta: map[string]*domain.MediaServerItemMeta{
				"218541": {ItemID: "218541", Path: "/media/strm/Movie/动画电影/银魂 (2026)/银魂.strm"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 1. SenPlayer 请求 PlaybackInfo
	pbReq := httptest.NewRequest(
		http.MethodPost,
		"/emby/Items/218541/PlaybackInfo?UserId=u1&IsPlayback=true&AutoOpenLiveStream=true&api_key=tok123",
		strings.NewReader(`{"DeviceProfile":{"MaxStreamingBitrate":40000000}}`),
	)
	pbReq.Header.Set("User-Agent", "SenPlayer/1.0.1")
	pbReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="Harmony", DeviceId="44cfa58b-6010-4fc4-b37f-bc0ad6640f4e", Version="1.0.1", Token="tok123"`)
	pbW := httptest.NewRecorder()
	proxy.ServeHTTP(pbW, pbReq)
	if pbW.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo 返回 %d: %s", pbW.Code, pbW.Body.String())
	}

	var resp struct {
		MediaSources []map[string]any `json:"MediaSources"`
	}
	if err := json.Unmarshal(pbW.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析 PlaybackInfo JSON 失败: %v", err)
	}
	ms := resp.MediaSources[0]
	durl := strVal(ms["DirectStreamUrl"])
	if strings.Contains(strings.ToLower(durl), "master.m3u8") || strings.Contains(durl, "TranscodeReasons") {
		t.Fatalf("DirectStreamUrl 绝不能保留 master.m3u8 或 TranscodeReasons，实际=%q", durl)
	}
	parsed, err := url.Parse(durl)
	if err != nil {
		t.Fatalf("DirectStreamUrl 非法: %v", err)
	}
	if parsed.Path != "/emby/Videos/218541/stream.mkv" {
		t.Fatalf("期望重建标准直连路径 /emby/Videos/218541/stream.mkv，实际=%q", parsed.Path)
	}
	q := parsed.Query()
	if q.Get("Static") != "true" || q.Get("neo_sig") == "" || q.Get("DeviceId") != "44cfa58b-6010-4fc4-b37f-bc0ad6640f4e" || q.Get("PlaySessionId") != "ea7d54f8" {
		t.Fatalf("重建 DirectStreamUrl 缺少关键参数: %s", durl)
	}

	// 2. 模拟播放器内核（不带 X-Emby-Authorization 头）直接请求该 DirectStreamUrl -> 必须 302 且保留 DeviceId、零回源 Emby
	streamReq := httptest.NewRequest(http.MethodGet, durl, nil)
	streamReq.Header.Set("User-Agent", "SenPlayer/1.0.1")
	streamW := httptest.NewRecorder()
	proxy.ServeHTTP(streamW, streamReq)
	if streamW.Code != http.StatusFound {
		t.Fatalf("期望 302 Found，实际=%d body=%s", streamW.Code, streamW.Body.String())
	}
	if loc := streamW.Header().Get("Location"); !strings.Contains(loc, "cdnfhnfile.115cdn.net") {
		t.Fatalf("期望 302 跳转 115 CDN，实际 Location=%q", loc)
	}
	if resolvedDeviceID != "44cfa58b-6010-4fc4-b37f-bc0ad6640f4e" {
		t.Fatalf("期望透传 DeviceId 到云盘解析，实际=%q", resolvedDeviceID)
	}
	if upstreamStreamHits.Load() != 0 {
		t.Fatalf("不应穿透到上游 Emby 转码，实际命中=%d", upstreamStreamHits.Load())
	}
}
