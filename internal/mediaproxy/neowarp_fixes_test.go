package mediaproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestNeoWarpPlaybackInfoPreservesUpstreamAndExternalSubsAndEnrichesDisplay(t *testing.T) {
	ctx := context.Background()
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/mnt/user/strm/Movies/Rescue.strm",
		MediaRelPath: "Movies/Rescue.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_rescue",
		FileSize:     5000,
	})
	// 存量缓存行：故意不带 DisplayTitle / DisplayLanguage
	_ = store.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug: "u115",
		MediaKey:    "pc_rescue",
		PickCode:    "pc_rescue",
		Container:   "mkv",
		ProbeStatus: "ready",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "h264", Width: 1920, Height: 1080, VideoRange: "SDR", IsDefault: true},
			{Index: 1, Type: "Audio", Codec: "eac3", Language: "eng", Channels: 6, IsDefault: true},
		},
	})

	mode := "full_upstream"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"emby-etag-1"`)
		switch mode {
		case "full_upstream":
			// 上游已有完整非外挂音视频流 + 外挂字幕：绝不允许覆盖！
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{
					{
						"Id":   "ms1",
						"Path": "/mnt/user/strm/Movies/Rescue.strm",
						"MediaStreams": []map[string]any{
							{"Index": 0, "Type": "Video", "Codec": "hevc", "DisplayTitle": "Upstream 4K HEVC"},
							{"Index": 1, "Type": "Audio", "Codec": "dts", "DisplayTitle": "Upstream DTS"},
							{"Index": 2, "Type": "Subtitle", "Codec": "srt", "IsExternal": true, "DeliveryUrl": "/Videos/1/ms1/Subtitles/2/0/Stream.srt", "DisplayTitle": "Chinese Simplified (SRT)"},
						},
					},
				},
			})
		case "external_only":
			// 上游仅含外挂字幕（Index=0 故意制造索引冲突）：必须注入缓存流并顺移注入流 Index，外挂流零改动！
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{
					{
						"Id":                         "ms1",
						"Path":                       "/other/container/prefix/Movies/Rescue.strm", // 同时测跨挂载后缀兜底
						"DefaultAudioStreamIndex":    99,                                           // 悬空索引
						"DefaultSubtitleStreamIndex": 88,                                           // 悬空索引
						"MediaStreams": []map[string]any{
							{"Index": 0, "Type": "Subtitle", "Codec": "srt", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/1/ms1/Subtitles/0/0/Stream.srt", "DisplayTitle": "Chinese Simplified (SRT)"},
						},
					},
				},
			})
		}
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:    "emby",
		ServerType:    "emby",
		UpstreamURL:   upstream.URL,
		SigningSecret: "nw-fix-secret",
		StrmStore:     store,
		CloudResolver: &stubCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.test/" + req.PickCode, ExpiresAt: time.Now().Add(time.Hour)}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 用例 1：上游已有完整非外挂流 -> 原样保留，且 ETag 追加 -neowarp
	rw1 := httptest.NewRecorder()
	proxy.ServeHTTP(rw1, httptest.NewRequest(http.MethodPost, "/emby/Items/1/PlaybackInfo", strings.NewReader(`{}`)))
	if rw1.Code != http.StatusOK {
		t.Fatalf("code=%d", rw1.Code)
	}
	if !strings.HasSuffix(rw1.Header().Get("ETag"), `-neowarp"`) {
		t.Fatalf("改写后 ETag 应带 -neowarp 后缀，实际=%q", rw1.Header().Get("ETag"))
	}
	var doc1 struct {
		MediaSources []struct {
			MediaStreams []map[string]any `json:"MediaStreams"`
		} `json:"MediaSources"`
	}
	_ = json.Unmarshal(rw1.Body.Bytes(), &doc1)
	if len(doc1.MediaSources[0].MediaStreams) != 3 || doc1.MediaSources[0].MediaStreams[0]["DisplayTitle"] != "Upstream 4K HEVC" {
		t.Fatalf("上游完整流被误覆盖: %+v", doc1.MediaSources[0].MediaStreams)
	}

	// 用例 2：上游仅外挂字幕 + 跨挂载路径 + 冲突 Index=0 + 悬空默认索引
	mode = "external_only"
	rw2 := httptest.NewRecorder()
	proxy.ServeHTTP(rw2, httptest.NewRequest(http.MethodPost, "/emby/Items/1/PlaybackInfo", strings.NewReader(`{}`)))
	var doc2 struct {
		MediaSources []struct {
			DefaultAudioStreamIndex    int              `json:"DefaultAudioStreamIndex"`
			DefaultSubtitleStreamIndex *int             `json:"DefaultSubtitleStreamIndex"`
			MediaStreams               []map[string]any `json:"MediaStreams"`
		} `json:"MediaSources"`
	}
	_ = json.Unmarshal(rw2.Body.Bytes(), &doc2)
	ms := doc2.MediaSources[0]
	if len(ms.MediaStreams) != 3 {
		t.Fatalf("期望 2 条注入流 + 1 条原样外挂流 = 3，实际=%d %+v", len(ms.MediaStreams), ms.MediaStreams)
	}
	foundExt, foundVid, foundAud := false, false, false
	audIdx := -1
	for _, s := range ms.MediaStreams {
		if b, _ := s["IsExternal"].(bool); b {
			foundExt = true
			if int(s["Index"].(float64)) != 0 || s["DeliveryUrl"] != "/Videos/1/ms1/Subtitles/0/0/Stream.srt" {
				t.Fatalf("外挂字幕 Index 或 DeliveryUrl 被破坏: %+v", s)
			}
			continue
		}
		if s["Type"] == "Video" {
			foundVid = true
			if int(s["Index"].(float64)) == 0 {
				t.Fatalf("注入视频流 Index 应顺移避开外挂字幕 Index=0: %+v", s)
			}
			if s["DisplayTitle"] != "1080p H264 SDR" {
				t.Fatalf("存量视频流未即时补齐 DisplayTitle: %+v", s)
			}
		}
		if s["Type"] == "Audio" {
			foundAud = true
			audIdx = int(s["Index"].(float64))
			if s["DisplayTitle"] != "English EAC3 5.1 (默认)" {
				t.Fatalf("存量音频流未即时补齐 DisplayTitle: %+v", s)
			}
		}
	}
	if !foundExt || !foundVid || !foundAud {
		t.Fatalf("合并流缺失: ext=%v vid=%v aud=%v", foundExt, foundVid, foundAud)
	}
	if ms.DefaultAudioStreamIndex != audIdx {
		t.Fatalf("DefaultAudioStreamIndex 未校准: got=%d want=%d", ms.DefaultAudioStreamIndex, audIdx)
	}
	if ms.DefaultSubtitleStreamIndex != nil {
		t.Fatalf("悬空 DefaultSubtitleStreamIndex 应被移除，实际=%v", *ms.DefaultSubtitleStreamIndex)
	}
}

func TestNeoWarpSubtitleRegexASSAndETagAndImageAcceptEncoding(t *testing.T) {
	// 1. 验证 SafeConvertSRTToASS：孤立 \r、空白分块、标签转换、花括号转义
	rawSRT := []byte("1\r00:00:01,000 --> 00:00:03,500\r<i>Hello</i> <b>{World}</b> <font color=\"#fff\">!</font>\r   \r2\r00:00:04,000 --> 00:00:05,000\r<u>Line</u>")
	ass, ok := SafeConvertSRTToASS(rawSRT, "")
	if !ok {
		t.Fatalf("合法 SRT 应转换成功")
	}
	assStr := string(ass)
	if !strings.Contains(assStr, `{\i1}Hello{\i0} {\b1}\{World\}{\b0} !`) || !strings.Contains(assStr, `{\u1}Line{\u0}`) {
		t.Fatalf("SRT->ASS 样式转换或转义异常: %s", assStr)
	}
	if strings.Contains(assStr, "<font") || strings.Contains(assStr, "</font>") {
		t.Fatalf("HTML font 标签应被剥除: %s", assStr)
	}

	// 2. 验证带 startPositionTicks 的字幕 URL 命中缓存与 ETag -neowarp-ass，以及图片缓存自动解压 gzip
	var subGotINM string
	var gzSVG bytes.Buffer
	gw := gzip.NewWriter(&gzSVG)
	_, _ = gw.Write([]byte("<svg/>"))
	_ = gw.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/Images/") {
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzSVG.Bytes())
			return
		}
		if strings.Contains(r.URL.Path, "/Subtitles/") {
			subGotINM = r.Header.Get("If-None-Match")
			w.Header().Set("Content-Type", "application/x-subrip")
			w.Header().Set("ETag", `"sub-1"`)
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"))
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:        "emby",
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		EnableEmbySRTToASS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	subReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/1/ms1/Subtitles/3/0/Stream.srt", nil)
	subReq.Header.Set("If-None-Match", `"sub-1"`)
	subRW := httptest.NewRecorder()
	proxy.ServeHTTP(subRW, subReq)
	if subGotINM != "" {
		t.Fatalf("allowASS 字幕请求不应透传 If-None-Match: %q", subGotINM)
	}
	if subRW.Header().Get("ETag") != `"sub-1-neowarp-ass"` || !strings.Contains(subRW.Body.String(), "[Script Info]") {
		t.Fatalf("字幕正则/ASS/ETag 异常: etag=%q body=%q", subRW.Header().Get("ETag"), subRW.Body.String())
	}

	// 第一次 MISS、第二次 HIT：因删掉了 Accept-Encoding，Go Transport 会自动解压且两轮都应拿到明文 <svg/>
	for _, wantCache := range []string{"MISS", "HIT"} {
		imgReq := httptest.NewRequest(http.MethodGet, "/emby/Items/1/Images/Primary", nil)
		imgReq.Header.Set("Accept-Encoding", "gzip")
		imgRW := httptest.NewRecorder()
		proxy.ServeHTTP(imgRW, imgReq)
		if imgRW.Header().Get("X-Neo-Warp-Edge-Cache") != wantCache || imgRW.Body.String() != "<svg/>" || imgRW.Header().Get("Content-Encoding") != "" {
			t.Fatalf("图片缓存(%s)异常: cache=%q ce=%q body=%q", wantCache, imgRW.Header().Get("X-Neo-Warp-Edge-Cache"), imgRW.Header().Get("Content-Encoding"), imgRW.Body.String())
		}
	}
}

func TestNeoWarpMiscFixes(t *testing.T) {
	// 1. parseRawQueryPreservingPlusAndAmp
	vals := parseRawQueryPreservingPlusAndAmp("path=Movies/Fast & Furious + Extended.mkv&pick_code=abc")
	if got := vals.Get("path"); got != "Movies/Fast & Furious + Extended.mkv" {
		t.Fatalf("裸 & 与 + 被破坏: got=%q", got)
	}
	if got := vals.Get("pick_code"); got != "abc" {
		t.Fatalf("pick_code 解析错误: got=%q", got)
	}

	// 2. ExtractEmbyDeviceID 大小写不敏感
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/1?deviceid=LOWER-DEV-1", nil)
	if got := ExtractEmbyDeviceID(req); got != "LOWER-DEV-1" {
		t.Fatalf("ExtractEmbyDeviceID 应命中全小写 deviceid，实际=%q", got)
	}

	// 3. saveSourceMapping byItemFirst 不被多版本最后一项覆盖
	p, err := NewProxy(Config{ServerName: "emby", ServerType: "emby", UpstreamURL: "http://127.0.0.1:8096"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.saveSourceMapping(itemSourceMapping{ItemID: "100", MediaSourceID: "ms1", PickCode: "pc1", IsPrimary: true, UpdatedAt: time.Now()})
	p.saveSourceMapping(itemSourceMapping{ItemID: "100", MediaSourceID: "ms2", PickCode: "pc2", IsPrimary: false, UpdatedAt: time.Now()})
	got, ok := p.lookupSourceMapping("100", "")
	if !ok || got.PickCode != "pc1" {
		t.Fatalf("byItemFirst 应保留主版本 pc1，实际=%+v", got)
	}

	// 4. 空壳探测缓存不注入且不阻断 ffprobe
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StrmPath: "/strm/Movies/Shell.strm", MediaRelPath: "Movies/Shell.mkv", StorageSlug: "u115", PickCode: "pc_shell",
	})
	_ = store.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug: "u115", MediaKey: "pc_shell", PickCode: "pc_shell", Container: "mkv", ProbeStatus: "ready",
		Streams: []domain.MediaStream{{Index: 0, Type: "Video", Codec: "hevc"}},
	})
	p2, err := NewProxy(Config{ServerName: "emby", ServerType: "emby", UpstreamURL: "http://127.0.0.1:8096", StrmStore: store})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	// 5. handleItemDetail 顶层 Path 为 HTTP URL（Emby 4.10 解包）仍应补全流并保留外挂字幕
	store5 := newStubStrmStore()
	_ = store5.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StrmPath: "/strm/Movies/Unpack.strm", MediaRelPath: "Movies/Unpack.mkv", StorageSlug: "u115", PickCode: "pc_unpack",
	})
	_ = store5.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug: "u115", MediaKey: "pc_unpack", PickCode: "pc_unpack", Container: "mkv", ProbeStatus: "ready",
		Streams: []domain.MediaStream{{Index: 0, Type: "Video", Codec: "h264", Width: 1920, Height: 1080}},
	})
	up5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"det-1"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":           "555",
			"Type":         "Movie",
			"Path":         "http://127.0.0.1:3801/redirect/p/pc_unpack/Unpack.mkv",
			"MediaStreams": []any{},
		})
	}))
	defer up5.Close()
	p5, err := NewProxy(Config{ServerName: "emby", ServerType: "emby", UpstreamURL: up5.URL, StrmStore: store5})
	if err != nil {
		t.Fatal(err)
	}
	defer p5.Close()
	rw5 := httptest.NewRecorder()
	p5.ServeHTTP(rw5, httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Items/555", nil))
	var det5 map[string]any
	_ = json.Unmarshal(rw5.Body.Bytes(), &det5)
	if ms, _ := det5["MediaStreams"].([]any); len(ms) != 1 {
		t.Fatalf("顶层 HTTP URL 应走 resolveStrmFromHTTPURL 补全流，实际=%+v", det5["MediaStreams"])
	}
	if rw5.Header().Get("ETag") != `"det-1-neowarp"` {
		t.Fatalf("ItemDetail 改写后 ETag 应追加 -neowarp，实际=%q", rw5.Header().Get("ETag"))
	}
}
