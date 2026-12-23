package mediaproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// multiPlaybackAuditResolver 模拟真实 115 多端分身仲裁行为：
// - IsPrewarm == true 时仅返回原链，不登记活跃播放端也不触发分身复制；
// - IsPrewarm == false 时登记活跃播放端，异端同时播放触发分身复制（COPY）。
type multiPlaybackAuditResolver struct {
	mu      sync.Mutex
	enabled bool
	primary string
	calls   int
}

func (r *multiPlaybackAuditResolver) MultiPlaybackEnabled() bool { return r.enabled }

func (r *multiPlaybackAuditResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	tag := "orig"
	isCopy := false
	if r.enabled && !req.IsPrewarm {
		key := req.DeviceID
		if key == "" {
			key = req.ClientIP
		}
		if r.primary == "" {
			r.primary = key
		} else if r.primary != key {
			isCopy = true
			tag = "copy-" + key
		}
	}
	return &domain.CloudDirectLink{
		URL:               fmt.Sprintf("https://cdn.115.audit/%s/%s", req.PickCode, tag),
		ExpiresAt:         time.Now().Add(30 * time.Minute),
		PickCode:          req.PickCode,
		MultiPlaybackCopy: isCopy,
		ResolvedAt:        time.Now(),
	}, nil
}

func (r *multiPlaybackAuditResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := r.ResolveDirectLink(ctx, req)
	return err
}

func (r *multiPlaybackAuditResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

// TestWARP01_MultiPlaybackPrewarmDoesNotBypassArbitration 验证 WARP-01：
// 1. 开启 MultiPlayback 时，异端通过预热写入的原链缓存（fromPrewarm=true）不得在正式播放时直接 HIT 绕过分身复制；
// 2. 穿透执行一次仲裁并以 fromPrewarm=false 写回后，后续同端播放极速 HIT；
// 3. 未开启 MultiPlayback 时，预热写入的缓存可直接被正式播放极速 HIT。
func TestWARP01_MultiPlaybackPrewarmDoesNotBypassArbitration(t *testing.T) {
	t.Run("MultiPlaybackEnabled_PrewarmMustPenetrateOnce", func(t *testing.T) {
		resolver := &multiPlaybackAuditResolver{enabled: true}
		lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
		ctx := context.Background()

		// 设备 A 正式播放 -> 登记为 primary，拿到原链
		linkA, hitA, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01", UserAgent: "Infuse/8", ClientIP: "192.168.1.10", DeviceID: "dev-A",
		}, "egress")
		if err != nil || hitA || linkA.MultiPlaybackCopy || !strings.HasSuffix(linkA.URL, "/orig") {
			t.Fatalf("设备 A 正式播放期望 orig MISS，实际 link=%+v hit=%v err=%v", linkA, hitA, err)
		}

		// 设备 B 打开详情页触发预热（IsPrewarm=true）-> 写入 fromPrewarm=true 原链缓存
		linkBPre, hitBPre, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01", UserAgent: "Infuse/8", ClientIP: "192.168.1.20", DeviceID: "dev-B", IsPrewarm: true,
		}, "egress")
		if err != nil || hitBPre || linkBPre.MultiPlaybackCopy || !strings.HasSuffix(linkBPre.URL, "/orig") {
			t.Fatalf("设备 B 预热期望返回 orig，实际 link=%+v hit=%v err=%v", linkBPre, hitBPre, err)
		}

		// 设备 B 点击正式播放（IsPrewarm=false）-> 不得命中预热原链 HIT，必须穿透执行分身仲裁拿到 COPY
		linkBPlay1, hitBPlay1, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01", UserAgent: "Infuse/8", ClientIP: "192.168.1.20", DeviceID: "dev-B", IsPrewarm: false,
		}, "egress")
		if err != nil || hitBPlay1 || !linkBPlay1.MultiPlaybackCopy || !strings.HasSuffix(linkBPlay1.URL, "/copy-dev-B") {
			t.Fatalf("WARP-01: 设备 B 正式播放不得命中预热原链，期望 copy-dev-B MISS，实际 link=%+v hit=%v err=%v", linkBPlay1, hitBPlay1, err)
		}

		// 设备 B 拖拽/二次正式播放 -> 命中已写回的 fromPrewarm=false 分身缓存（极速 HIT，不再回源）
		linkBPlay2, hitBPlay2, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01", UserAgent: "Infuse/8", ClientIP: "192.168.1.20", DeviceID: "dev-B", IsPrewarm: false,
		}, "egress")
		if err != nil || !hitBPlay2 || !linkBPlay2.MultiPlaybackCopy || !strings.HasSuffix(linkBPlay2.URL, "/copy-dev-B") {
			t.Fatalf("设备 B 二次正式播放期望 HIT copy-dev-B，实际 link=%+v hit=%v err=%v", linkBPlay2, hitBPlay2, err)
		}
		if resolver.calls != 3 {
			t.Fatalf("期望 resolver 调用 3 次（A 播 + B 预热 + B 仲裁），实际=%d", resolver.calls)
		}
	})

	t.Run("MultiPlaybackDisabled_PrewarmDirectHit", func(t *testing.T) {
		resolver := &multiPlaybackAuditResolver{enabled: false}
		lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
		ctx := context.Background()

		if _, _, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01_single", UserAgent: "Infuse/8", DeviceID: "dev-A", IsPrewarm: true,
		}, "egress"); err != nil {
			t.Fatal(err)
		}
		link, hit, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_w01_single", UserAgent: "Infuse/8", DeviceID: "dev-A", IsPrewarm: false,
		}, "egress")
		if err != nil || !hit || !strings.HasSuffix(link.URL, "/orig") || resolver.calls != 1 {
			t.Fatalf("非 MultiPlayback 场景预热应直接被正式播放 HIT，实际 hit=%v calls=%d err=%v", hit, resolver.calls, err)
		}
	})
}

// TestWARP03_DisableTranscodeFalseFakeM3U8AndBuildDirectStreamURL 验证 WARP-03：
// 1. DisableTranscodeForStrm=false 时，非浏览器客户端收到上游 master.m3u8/TranscodeReasons 假转码响应仍重建标准直连流并签发 neo_sig；
// 2. Emby Web 浏览器带 DeviceProfile 时仍保留 needsBrowserTranscode 兜底；
// 3. buildDirectStreamURL 沿用分支剥离上游内网 Host、拒绝 Static=false/VideoCodec/AudioCodec、避免 MediaSourceId 重复并按需补齐 api_key。
func TestWARP03_DisableTranscodeFalseFakeM3U8AndBuildDirectStreamURL(t *testing.T) {
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StorageSlug:  "u115",
		PickCode:     "pc_w03",
		StrmPath:     "/media/strm/Movies/W03.strm",
		MediaRelPath: "Movies/W03.mkv",
		FileSize:     2048,
	})
	_ = store.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_w03",
		PickCode:     "pc_w03",
		Container:    "mkv",
		FileSize:     2048,
		RuntimeTicks: 60_000_000_000,
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160},
			{Index: 1, Type: "Audio", Codec: "eac3", Channels: 6},
		},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaSources": []map[string]any{
				{
					"Id":                   "mediasource_501",
					"Path":                 "http://192.168.2.10:4500/redirect/p/pc_w03/W03.mkv",
					"Protocol":             "Http",
					"SupportsDirectPlay":   false,
					"SupportsDirectStream": false,
					"SupportsTranscoding":  true,
					"DirectStreamUrl":      "/videos/501/master.m3u8?MediaSourceId=mediasource_501&TranscodeReasons=VideoCodecNotSupported",
					"TranscodingUrl":       "/videos/501/master.m3u8?MediaSourceId=mediasource_501&TranscodeReasons=VideoCodecNotSupported",
				},
			},
		})
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:              "emby",
		ServerType:              "emby",
		UpstreamURL:             upstream.URL,
		SigningSecret:           "secret-w03",
		BlockFFprobeOnHit:       true,
		DisableTranscodeForStrm: false, // 关键：关闭强制禁转码
		StrmStore:               store,
		MediaReader: &stubMediaReader{
			itemMeta: map[string]*domain.MediaServerItemMeta{
				"501": {ItemID: "501", Path: "/media/strm/Movies/W03.strm"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 1. 非浏览器客户端（SenPlayer）：即使 DisableTranscodeForStrm=false，遇到假转码 master.m3u8 仍须重建标准直连 URL + neo_sig
	reqNative := httptest.NewRequest(http.MethodPost, "/emby/Items/501/PlaybackInfo?api_key=tok_native", strings.NewReader(`{"DeviceProfile":{"MaxStreamingBitrate":40000000}}`))
	reqNative.Header.Set("User-Agent", "SenPlayer/1.0")
	reqNative.Header.Set("X-Emby-Client", "SenPlayer")
	rwNative := httptest.NewRecorder()
	proxy.ServeHTTP(rwNative, reqNative)
	if rwNative.Code != http.StatusOK {
		t.Fatalf("native PlaybackInfo code=%d", rwNative.Code)
	}
	var respNative struct {
		MediaSources []map[string]any `json:"MediaSources"`
	}
	_ = json.Unmarshal(rwNative.Body.Bytes(), &respNative)
	msN := respNative.MediaSources[0]
	durlN := strVal(msN["DirectStreamUrl"])
	if msN["SupportsDirectStream"] != true || !strings.Contains(durlN, "/emby/Videos/501/stream.mkv") || !strings.Contains(durlN, "neo_sig=") || strings.Contains(durlN, "master.m3u8") {
		t.Fatalf("WARP-03: DisableTranscodeForStrm=false 下非浏览器假转码未重建直连 URL: ms=%+v", msN)
	}

	// 2. Emby Web 浏览器（带 DeviceProfile）：仍应保留 needsBrowserTranscode 兜底
	reqWeb := httptest.NewRequest(http.MethodPost, "/emby/Items/501/PlaybackInfo?api_key=tok_web", strings.NewReader(`{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","VideoCodec":"h264"}]}}`))
	reqWeb.Header.Set("X-Emby-Client", "Emby Web")
	rwWeb := httptest.NewRecorder()
	proxy.ServeHTTP(rwWeb, reqWeb)
	var respWeb struct {
		MediaSources []map[string]any `json:"MediaSources"`
	}
	_ = json.Unmarshal(rwWeb.Body.Bytes(), &respWeb)
	msW := respWeb.MediaSources[0]
	if msW["SupportsDirectStream"] != false || msW["SupportsTranscoding"] != true || strVal(msW["TranscodingUrl"]) == "" {
		t.Fatalf("Emby Web 浏览器转码兜底不应被破坏: ms=%+v", msW)
	}

	// 3. buildDirectStreamURL 沿用分支各项边界校验
	// 3a) 剥离上游内网 Host + 不重复拼接大小写 mediaSourceId + 补齐缺失的 api_key
	reused := buildDirectStreamURL(
		"/emby", "501", "mediasource_501", "mkv", "sig123", "tok_fill", "dev1",
		"http://192.168.2.99:8096/emby/Videos/501/stream.mkv?Static=true&mediaSourceId=mediasource_501",
	)
	if strings.Contains(reused, "192.168.2.99") || !strings.HasPrefix(reused, "/emby/Videos/501/stream.mkv?") {
		t.Fatalf("WARP-03a: 沿用分支未剥离上游内网 Scheme/Host: %q", reused)
	}
	uReused, _ := url.Parse(reused)
	qReused := uReused.Query()
	if qReused.Get("MediaSourceId") != "" || qReused.Get("mediaSourceId") != "mediasource_501" {
		t.Fatalf("WARP-03c: 小写 mediaSourceId 存在时不应重复拼接 MediaSourceId: %q", reused)
	}
	if qReused.Get("api_key") != "tok_fill" || qReused.Get("neo_sig") != "sig123" || qReused.Get("DeviceId") != "dev1" {
		t.Fatalf("WARP-03c: 沿用分支缺少补齐参数: %q", reused)
	}
	// 已有小写 apikey 时不重复拼 api_key
	reusedWithLowerKey := buildDirectStreamURL(
		"/emby", "501", "ms1", "mkv", "sig123", "tok_fill", "",
		"/emby/Videos/501/stream.mkv?Static=true&apikey=existing_tok",
	)
	if u2, _ := url.Parse(reusedWithLowerKey); u2.Query().Get("api_key") != "" || u2.Query().Get("apikey") != "existing_tok" {
		t.Fatalf("已有 apikey 时不应重复追加 api_key: %q", reusedWithLowerKey)
	}

	// 3b) Static=false / VideoCodec / AudioCodec / TranscodeReasons 必须拒绝沿用并重建标准直连 URL
	for _, badExisting := range []string{
		"/emby/Videos/501/stream.mkv?Static=false&MediaSourceId=ms1",
		"/emby/Videos/501/stream.mkv?VideoCodec=h264&MediaSourceId=ms1",
		"/emby/Videos/501/stream.mkv?AudioCodec=aac&MediaSourceId=ms1",
		"/emby/Videos/501/stream.mkv?TranscodeReasons=ContainerNotSupported&MediaSourceId=ms1",
	} {
		rebuilt := buildDirectStreamURL("/emby", "501", "ms1", "mkv", "sig999", "tok_x", "dev2", badExisting)
		uBad, err := url.Parse(rebuilt)
		if err != nil {
			t.Fatalf("重建 URL 解析失败: %v", err)
		}
		qb := uBad.Query()
		if qb.Get("Static") != "true" || qb.Get("VideoCodec") != "" || qb.Get("AudioCodec") != "" || qb.Get("TranscodeReasons") != "" || qb.Get("neo_sig") != "sig999" {
			t.Fatalf("WARP-03b: 非法 existingURL=%q 应重建标准直连流，实际=%q", badExisting, rebuilt)
		}
	}
}

// TestWARP04_PlaybackInfoBodyFallbackParamsForFFprobeBlock 验证 WARP-04：
// URL Query 缺失 IsPlayback / LiveStreamId / MediaSourceId 时，从 POST JSON 请求体提取并精准决策阻断与多版本隔离。
func TestWARP04_PlaybackInfoBodyFallbackParamsForFFprobeBlock(t *testing.T) {
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StorageSlug: "u115", PickCode: "pc_4k", StrmPath: "/strm/M/4K.strm", MediaRelPath: "M/4K.mkv",
	})
	_ = store.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug: "u115", MediaKey: "pc_4k", PickCode: "pc_4k", Container: "mkv",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160},
			{Index: 1, Type: "Audio", Codec: "eac3", Channels: 6},
		},
	})
	// 版本 2（1080p）没有 ready MediaInfo 缓存
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StorageSlug: "u115", PickCode: "pc_1080", StrmPath: "/strm/M/1080.strm", MediaRelPath: "M/1080.mkv",
	})

	var lastAutoOpen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAutoOpen.Store(r.URL.Query().Get("AutoOpenLiveStream"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaSources":[]}`))
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:        "emby",
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		BlockFFprobeOnHit: true,
		StrmStore:         store,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 预先落盘多版本映射（4K 有缓存、1080p 无缓存）
	proxy.saveSourceMapping(itemSourceMapping{
		ItemID: "700", MediaSourceID: "ms_4k", StorageSlug: "u115", PickCode: "pc_4k", StrmPath: "/strm/M/4K.strm", IsPrimary: true, UpdatedAt: time.Now(),
	})
	proxy.saveSourceMapping(itemSourceMapping{
		ItemID: "700", MediaSourceID: "ms_1080", StorageSlug: "u115", PickCode: "pc_1080", StrmPath: "/strm/M/1080.strm", IsPrimary: false, UpdatedAt: time.Now(),
	})

	postPB := func(body string) string {
		lastAutoOpen.Store("")
		req := httptest.NewRequest(http.MethodPost, "/emby/Items/700/PlaybackInfo?AutoOpenLiveStream=true", strings.NewReader(body))
		rw := httptest.NewRecorder()
		proxy.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo code=%d", rw.Code)
		}
		s, _ := lastAutoOpen.Load().(string)
		return s
	}

	// 1. POST Body 指定 IsPlayback=false -> 不得阻断
	if got := postPB(`{"IsPlayback":false,"MediaSourceId":"mediasource_ms_4k"}`); got != "true" {
		t.Fatalf("WARP-04: Body IsPlayback=false 应跳过阻断，实际 AutoOpenLiveStream=%q", got)
	}
	// 2. POST Body 指定 LiveStreamId -> 不得阻断
	if got := postPB(`{"IsPlayback":true,"LiveStreamId":"ls-99","MediaSourceId":"mediasource_ms_4k"}`); got != "true" {
		t.Fatalf("WARP-04: Body LiveStreamId 非空应跳过阻断，实际 AutoOpenLiveStream=%q", got)
	}
	// 3. POST Body 指定 4K 版本 MediaSourceId -> 精准命中缓存并阻断
	if got := postPB(`{"IsPlayback":true,"MediaSourceId":"mediasource_ms_4k"}`); got != "false" {
		t.Fatalf("WARP-04: Body 指定有缓存版本 ms_4k 应阻断 ffprobe，实际 AutoOpenLiveStream=%q", got)
	}
	// 4. POST Body 指定 1080p 版本（小写 mediaSourceId，无缓存）-> 精准查版本 2 未命中，放行不串版本 1 误阻断
	if got := postPB(`{"isPlayback":true,"mediaSourceId":"mediasource_ms_1080"}`); got != "true" {
		t.Fatalf("WARP-04: Body 指定无缓存版本 ms_1080 不得串主版本误阻断，实际 AutoOpenLiveStream=%q", got)
	}
}

// TestWARP05_PatchBaseHTMLPlayerJSNestedBracesAndSetAttributeWhitespace 验证 WARP-05：
// 含嵌套大括号、字符串/模板字符串/注释内大括号的 getCrossOriginValue 函数与 ES6 方法简写完整替换且不截断，
// 且 setAttribute("crossorigin", "anonymous") 兼容逗号后任意空白。
func TestWARP05_PatchBaseHTMLPlayerJSNestedBracesAndSetAttributeWhitespace(t *testing.T) {
	jsSrc := `
BaseHtmlPlayer.prototype.getCrossOriginValue = function(mediaSource, playMethod) {
	// comment with } brace
	/* block comment { } */
	const dummy = "string with } brace";
	const tpl = ` + "`prefix ${ { nested: 1 } } }`" + `;
	if (mediaSource && mediaSource.IsRemote) {
		if (playMethod === "DirectPlay") {
			return null;
		}
	}
	return "anonymous";
};
class HtmlVideoPlayer {
	getCrossOriginValue(mediaSource, playMethod) {
		if (mediaSource) {
			return 'anonymous';
		}
		return null;
	}
	nextMethod() {
		el.setAttribute("crossorigin",   "anonymous");
		el2.setAttribute( 'crossorigin' , 'anonymous' );
		return 42;
	}
}
`
	patched := string(PatchBaseHTMLPlayerJS([]byte(jsSrc)))
	if strings.Contains(patched, `"anonymous"`) || strings.Contains(patched, `'anonymous'`) {
		t.Fatalf("WARP-05: 补丁后残留 anonymous 字符串:\n%s", patched)
	}
	if !strings.Contains(patched, "BaseHtmlPlayer.prototype.getCrossOriginValue = function(mediaSource, playMethod) {return null};") {
		t.Fatalf("WARP-05: 函数赋值形式嵌套大括号替换异常:\n%s", patched)
	}
	if !strings.Contains(patched, "getCrossOriginValue(mediaSource, playMethod) {return null}") {
		t.Fatalf("WARP-05: ES6 方法简写嵌套大括号替换异常:\n%s", patched)
	}
	if !strings.Contains(patched, "nextMethod() {") || !strings.Contains(patched, "return 42;") {
		t.Fatalf("WARP-05: 替换破坏了后续代码结构:\n%s", patched)
	}
	if !strings.Contains(patched, `el.removeAttribute("crossorigin");`) || !strings.Contains(patched, `el2.removeAttribute('crossorigin');`) {
		t.Fatalf("WARP-05: 带空白的 setAttribute 未被正确替换:\n%s", patched)
	}
	// 验证左右大括号配对守恒（无截断语法错误）
	if strings.Count(patched, "{") != strings.Count(patched, "}") {
		t.Fatalf("WARP-05: 补丁后大括号不配对: open=%d close=%d\n%s", strings.Count(patched, "{"), strings.Count(patched, "}"), patched)
	}
}

// TestWARP06_LinkCacheDeviceBucketSurvivesIPSwitch 验证 WARP-06：
// MultiPlayback + server_egress 模式下，有 DeviceId 时仅按 "dev:"+dev 分桶，切网换 IP（IPv4<->IPv6）不丢缓存不自我复制；
// 无 DeviceId 或显式 IPBucketClientIP 时仍按 clientIP 分桶。
func TestWARP06_LinkCacheDeviceBucketSurvivesIPSwitch(t *testing.T) {
	resolver := &multiPlaybackAuditResolver{enabled: true}
	lcEgress := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	ctx := context.Background()

	// 1. 同 DeviceId 在 IPv4 下播放 -> MISS
	l1, hit1, err := lcEgress.GetOrResolve(ctx, domain.CloudLinkRequest{
		StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "192.168.1.50", DeviceID: "iphone-1",
	}, "egress")
	if err != nil || hit1 || l1.MultiPlaybackCopy {
		t.Fatalf("首播期望 orig MISS，实际 hit=%v copy=%v err=%v", hit1, l1.MultiPlaybackCopy, err)
	}

	// 2. 手机切 5G / IPv6 换 IP，DeviceId 不变 -> 必须 HIT 同一缓存，不触发二次回源或自我复制
	l2, hit2, err := lcEgress.GetOrResolve(ctx, domain.CloudLinkRequest{
		StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "2001:db8::99", DeviceID: "iphone-1",
	}, "egress")
	if err != nil || !hit2 || l2.MultiPlaybackCopy || l2.URL != l1.URL {
		t.Fatalf("WARP-06: 同 DeviceId 切网换 IP 应直接 HIT 原缓存，实际 hit=%v copy=%v url=%q", hit2, l2.MultiPlaybackCopy, l2.URL)
	}
	if resolver.calls != 1 {
		t.Fatalf("WARP-06: 切网换 IP 不应重复回源，实际 calls=%d", resolver.calls)
	}

	// 3. 无 DeviceId 时仍按 clientIP 隔离
	kNoDev1 := lcEgress.cacheKey(domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "1.1.1.1"}, "egress")
	kNoDev2 := lcEgress.cacheKey(domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "2.2.2.2"}, "egress")
	if kNoDev1 == kNoDev2 {
		t.Fatalf("无 DeviceId 时不同 clientIP 应分桶隔离: k1=%q k2=%q", kNoDev1, kNoDev2)
	}

	// 4. 显式 IPBucketClientIP 模式即使同 DeviceId 换 IP 也纳入 clientIP 分桶
	lcClientIP := NewLinkCache(resolver, IPBucketClientIP, nil, 120*time.Second, 10*time.Minute, nil)
	kIP1 := lcClientIP.cacheKey(domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "1.1.1.1", DeviceID: "iphone-1"}, "1.1.1.1")
	kIP2 := lcClientIP.cacheKey(domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_w06", UserAgent: "Infuse/8", ClientIP: "2.2.2.2", DeviceID: "iphone-1"}, "2.2.2.2")
	if kIP1 == kIP2 || !strings.Contains(kIP1, "1.1.1.1|dev:iphone-1") {
		t.Fatalf("IPBucketClientIP 模式应纳入 clientIP 分桶: k1=%q k2=%q", kIP1, kIP2)
	}
}

// TestWARP07_EdgeCachePreservesCORSAndExtractEmbyAuthTokenFold 验证 WARP-07：
// 1. ImageCache / SubtitleCache 命中时完整回放上游 Access-Control-Allow-Origin 与 Vary；
// 2. extractEmbyAuthToken 大小写不敏感提取 ?api_key= / ?apikey= / ?X-Emby-Token=。
func TestWARP07_EdgeCachePreservesCORSAndExtractEmbyAuthTokenFold(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Vary", "Origin")
		if strings.Contains(r.URL.Path, "/Images/") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("JPEG_BYTES"))
			return
		}
		if strings.Contains(r.URL.Path, "/Subtitles/") {
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = w.Write([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"))
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:  "emby",
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 1. 图片缓存 MISS + HIT 均回放 CORS 与 Vary
	for _, wantCache := range []string{"MISS", "HIT"} {
		rw := httptest.NewRecorder()
		proxy.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/emby/Items/10/Images/Primary?api_key=k1", nil))
		if rw.Header().Get("X-Neo-Warp-Edge-Cache") != wantCache {
			t.Fatalf("图片缓存期望 %s，实际=%q", wantCache, rw.Header().Get("X-Neo-Warp-Edge-Cache"))
		}
		if rw.Header().Get("Access-Control-Allow-Origin") != "*" || rw.Header().Get("Vary") != "Origin" {
			t.Fatalf("WARP-07: 图片缓存(%s)丢失 CORS/Vary: acao=%q vary=%q",
				wantCache, rw.Header().Get("Access-Control-Allow-Origin"), rw.Header().Get("Vary"))
		}
	}

	// 2. 字幕缓存 MISS + HIT 均回放 CORS 与 Vary
	for _, wantCache := range []string{"MISS", "HIT"} {
		rw := httptest.NewRecorder()
		proxy.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/emby/Videos/10/ms1/Subtitles/0/Stream.vtt?api_key=k1", nil))
		if rw.Header().Get("X-Neo-Warp-Edge-Cache") != wantCache {
			t.Fatalf("字幕缓存期望 %s，实际=%q", wantCache, rw.Header().Get("X-Neo-Warp-Edge-Cache"))
		}
		if rw.Header().Get("Access-Control-Allow-Origin") != "*" || rw.Header().Get("Vary") != "Origin" {
			t.Fatalf("WARP-07: 字幕缓存(%s)丢失 CORS/Vary: acao=%q vary=%q",
				wantCache, rw.Header().Get("Access-Control-Allow-Origin"), rw.Header().Get("Vary"))
		}
	}

	// 3. extractEmbyAuthToken 大小写不敏感提取多种 query 参数
	cases := []struct {
		rawURL string
		want   string
	}{
		{"/emby/Videos/1/stream.mkv?apikey=tok_lower", "tok_lower"},
		{"/emby/Videos/1/stream.mkv?APIKEY=tok_upper", "tok_upper"},
		{"/emby/Videos/1/stream.mkv?X-Emby-Token=tok_emby", "tok_emby"},
		{"/emby/Videos/1/stream.mkv?x-emby-token=tok_emby_low", "tok_emby_low"},
		{"/emby/Videos/1/stream.mkv?API_KEY=tok_api_upper", "tok_api_upper"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.rawURL, nil)
		if got := extractEmbyAuthToken(req); got != tc.want {
			t.Fatalf("WARP-07: extractEmbyAuthToken(%q) = %q, want %q", tc.rawURL, got, tc.want)
		}
	}
}

// TestWARP08_PlaybackInfoProbeTimeoutExceedsDefaultHTTPClient 验证 WARP-08：
// PlaybackInfo 复用 transport 但不受 httpClient 30s 硬超时截断：
// 放行现场 ffprobe 探测走较长超时（默认 90s），阻断 ffprobe 走 30s 超时。
func TestWARP08_PlaybackInfoProbeTimeoutExceedsDefaultHTTPClient(t *testing.T) {
	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StorageSlug: "u115", PickCode: "pc_cached", StrmPath: "/strm/Cached.strm", MediaRelPath: "Cached.mkv",
	})
	_ = store.UpsertStrmMediaInfo(context.Background(), &domain.StrmMediaInfo{
		StorageSlug: "u115", MediaKey: "pc_cached", PickCode: "pc_cached", Container: "mkv",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160},
			{Index: 1, Type: "Audio", Codec: "eac3", Channels: 6},
		},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(150 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaSources":[]}`))
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerName:        "emby",
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		BlockFFprobeOnHit: true,
		StrmStore:         store,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 验证默认配置：playbackHTTPClient 复用 transport 且无硬超时，默认分档 30s / 90s
	if proxy.playbackHTTPClient == nil || proxy.playbackHTTPClient.Transport != proxy.transport || proxy.playbackHTTPClient.Timeout != 0 {
		t.Fatalf("WARP-08: playbackHTTPClient 应复用 transport 且 Timeout=0")
	}
	if proxy.playbackBlockedTimeout != 30*time.Second || proxy.playbackProbeTimeout != 90*time.Second {
		t.Fatalf("WARP-08: 默认超时分档异常 blocked=%v probe=%v", proxy.playbackBlockedTimeout, proxy.playbackProbeTimeout)
	}

	// 缩短测试阈值模拟：httpClient=60ms，阻断场景=60ms，放行现场探测=500ms，上游耗时=150ms
	proxy.httpClient.Timeout = 60 * time.Millisecond
	proxy.playbackBlockedTimeout = 60 * time.Millisecond
	proxy.playbackProbeTimeout = 500 * time.Millisecond

	// 1. 无缓存条目（放行现场 ffprobe 探测）-> 虽然耗时 150ms > httpClient.Timeout(60ms)，仍成功返回 200 OK
	rwProbe := httptest.NewRecorder()
	proxy.ServeHTTP(rwProbe, httptest.NewRequest(http.MethodPost, "/emby/Items/801/PlaybackInfo", strings.NewReader(`{}`)))
	if rwProbe.Code != http.StatusOK {
		t.Fatalf("WARP-08: 放行现场探测不应被 httpClient 短超时截断，实际 code=%d", rwProbe.Code)
	}

	// 2. 已命中缓存条目（阻断 ffprobe 场景）-> 超过 playbackBlockedTimeout(60ms) 快速超时返 502
	proxy.saveSourceMapping(itemSourceMapping{
		ItemID: "802", MediaSourceID: "ms802", StorageSlug: "u115", PickCode: "pc_cached", StrmPath: "/strm/Cached.strm", IsPrimary: true, UpdatedAt: time.Now(),
	})
	rwBlocked := httptest.NewRecorder()
	proxy.ServeHTTP(rwBlocked, httptest.NewRequest(http.MethodPost, "/emby/Items/802/PlaybackInfo", strings.NewReader(`{}`)))
	if rwBlocked.Code != http.StatusBadGateway {
		t.Fatalf("WARP-08: 阻断 ffprobe 场景超时应返 502，实际 code=%d", rwBlocked.Code)
	}
}

// cloudPathStubStrmStore 在 stubStrmStore 基础上实现可选的 GetStrmByCloudPath 接口，用于测试 STRM-01 兜底回查。
type cloudPathStubStrmStore struct {
	*stubStrmStore
	byCloudPath map[string]*domain.StrmRecord
}

func (s *cloudPathStubStrmStore) GetStrmByCloudPath(_ context.Context, storageSlug, cloudPath string) (*domain.StrmRecord, error) {
	rec := s.byCloudPath[storageSlug+"|"+cloudPath]
	if rec == nil {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

// TestSTRM01_StaleNeoSigStoreRefreshPlayHealHookAndInvalidate 验证 STRM-01：
// 1. 携带旧 neo_sig 解析失败时，先回查 StrmStore 最新 PickCode，驱逐旧缓存并透明重试返回 302；
// 2. 支持可选 GetStrmByCloudPath 兜底回查；
// 3. StrmStore 仍为旧值时通过 singleflight 按 strmPath 折叠调用 PlayHealHook 一次，并发请求全部透明重试成功返回 302；
// 4. Proxy / Controller 的 InvalidateStrmCache 精准清理对应映射与直链缓存。
func TestSTRM01_StaleNeoSigStoreRefreshPlayHealHookAndInvalidate(t *testing.T) {
	secret := "secret-strm01"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	t.Run("StoreRefreshBreaksStaleNeoSig502Loop", func(t *testing.T) {
		store := &cloudPathStubStrmStore{
			stubStrmStore: newStubStrmStore(),
			byCloudPath:   make(map[string]*domain.StrmRecord),
		}
		newRec := &domain.StrmRecord{
			StrmPath:     "/strm/Movies/Demo.strm",
			MediaRelPath: "Movies/Demo.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc_new_01",
			RemoteFileID: "fid_new_01",
			CloudPath:    "/media/Movies/Demo.mkv",
			FileSize:     4096,
		}
		_ = store.UpsertStrmRecord(context.Background(), newRec)
		store.byCloudPath["u115|/media/Movies/Demo.mkv"] = newRec

		resolver := &stubCloudResolver{
			fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				if req.PickCode == "pc_old_01" {
					return nil, errors.New("115 file not found / pick_code expired")
				}
				return &domain.CloudDirectLink{
					URL:       "https://cdn.115.healed/" + req.PickCode,
					ExpiresAt: time.Now().Add(30 * time.Minute),
					PickCode:  req.PickCode,
				}, nil
			},
		}

		proxy, err := NewProxy(Config{
			ServerName:    "emby",
			ServerType:    "emby",
			UpstreamURL:   upstream.URL,
			SigningSecret: secret,
			StrmStore:     store,
			CloudResolver: resolver,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()

		// 1a) 旧 neo_sig 带 StrmPath -> 通过 GetStrmByPath 回查到 pc_new_01 并透明重试返回 302
		oldSig, _ := SignNeoSig(secret, NeoSigPayload{
			ItemID:        "901",
			MediaSourceID: "ms901",
			StorageSlug:   "u115",
			PickCode:      "pc_old_01",
			StrmPath:      "/strm/Movies/Demo.strm",
			CloudPath:     "/media/Movies/Demo.mkv",
			ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		})
		rw1 := httptest.NewRecorder()
		proxy.ServeHTTP(rw1, httptest.NewRequest(http.MethodGet, "/emby/Videos/901/stream.mkv?MediaSourceId=ms901&neo_sig="+oldSig, nil))
		if rw1.Code != http.StatusFound || rw1.Header().Get("Location") != "https://cdn.115.healed/pc_new_01" {
			t.Fatalf("STRM-01: 回查 StrmStore 后应透明重试返回 302 新直链，实际 code=%d loc=%q", rw1.Code, rw1.Header().Get("Location"))
		}

		// 1b) 旧 neo_sig 无 StrmPath 仅带 CloudPath -> 通过可选 GetStrmByCloudPath 兜底回查成功返回 302
		oldSigCloudOnly, _ := SignNeoSig(secret, NeoSigPayload{
			ItemID:        "902",
			MediaSourceID: "ms902",
			StorageSlug:   "u115",
			PickCode:      "pc_old_01",
			CloudPath:     "/media/Movies/Demo.mkv",
			ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		})
		rw2 := httptest.NewRecorder()
		proxy.ServeHTTP(rw2, httptest.NewRequest(http.MethodGet, "/emby/Videos/902/stream.mkv?MediaSourceId=ms902&neo_sig="+oldSigCloudOnly, nil))
		if rw2.Code != http.StatusFound || rw2.Header().Get("Location") != "https://cdn.115.healed/pc_new_01" {
			t.Fatalf("STRM-01: GetStrmByCloudPath 兜底应透明重试返回 302，实际 code=%d loc=%q", rw2.Code, rw2.Header().Get("Location"))
		}
	})

	t.Run("PlayHealHookSingleflightAndConcurrent302", func(t *testing.T) {
		store := newStubStrmStore()
		_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
			StrmPath:     "/strm/Movies/HealMe.strm",
			MediaRelPath: "Movies/HealMe.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc_stale_heal", // StrmStore 中仍是旧值
			CloudPath:    "/media/Movies/HealMe.mkv",
		})

		var healCalls atomic.Int32
		healGate := make(chan struct{})
		healStarted := make(chan struct{}, 1)

		resolver := &stubCloudResolver{
			fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				if req.PickCode == "pc_stale_heal" {
					return nil, errors.New("stale pick_code")
				}
				return &domain.CloudDirectLink{
					URL:       "https://cdn.115.healed/" + req.PickCode,
					ExpiresAt: time.Now().Add(30 * time.Minute),
					PickCode:  req.PickCode,
				}, nil
			},
		}

		proxy, err := NewProxy(Config{
			ServerName:    "emby",
			ServerType:    "emby",
			UpstreamURL:   upstream.URL,
			SigningSecret: secret,
			StrmStore:     store,
			CloudResolver: resolver,
			PlayHealHook: func(_ context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error) {
				healCalls.Add(1)
				select {
				case healStarted <- struct{}{}:
				default:
				}
				<-healGate
				healed := *rec
				healed.PickCode = "pc_healed_99"
				healed.RemoteFileID = "fid_healed_99"
				return &healed, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()

		staleSig, _ := SignNeoSig(secret, NeoSigPayload{
			ItemID:        "903",
			MediaSourceID: "ms903",
			StorageSlug:   "u115",
			PickCode:      "pc_stale_heal",
			StrmPath:      "/strm/Movies/HealMe.strm",
			CloudPath:     "/media/Movies/HealMe.mkv",
			ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		})

		const concurrency = 5
		results := make([]*httptest.ResponseRecorder, concurrency)
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				rw := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/emby/Videos/903/stream.mkv?MediaSourceId=ms903&neo_sig="+staleSig, nil)
				req.Header.Set("User-Agent", "Infuse/8.0")
				proxy.ServeHTTP(rw, req)
				results[idx] = rw
			}(i)
		}

		select {
		case <-healStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("PlayHealHook 未被触发")
		}
		// 稍等其余并发请求全部进入 singleflight 折叠
		time.Sleep(40 * time.Millisecond)
		close(healGate)
		wg.Wait()

		if got := healCalls.Load(); got != 1 {
			t.Fatalf("STRM-01: 并发请求必须按 strmPath singleflight 折叠仅触发 1 次 PlayHealHook，实际=%d", got)
		}
		for i, rw := range results {
			if rw.Code != http.StatusFound || rw.Header().Get("Location") != "https://cdn.115.healed/pc_healed_99" {
				t.Fatalf("STRM-01: 并发请求[%d]未自愈成功: code=%d loc=%q", i, rw.Code, rw.Header().Get("Location"))
			}
		}
	})

	t.Run("ControllerAndProxyInvalidateStrmCache", func(t *testing.T) {
		var resolveCalls atomic.Int32
		resolver := &stubCloudResolver{
			fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
				n := resolveCalls.Add(1)
				return &domain.CloudDirectLink{
					URL:       fmt.Sprintf("https://cdn.115.inv/%s/%d", req.PickCode, n),
					ExpiresAt: time.Now().Add(30 * time.Minute),
					PickCode:  req.PickCode,
				}, nil
			},
		}

		ctrl := NewController(ControllerDeps{
			SigningSecret: secret,
			CloudResolver: resolver,
		})
		if err := ctrl.Start(context.Background(), Config{
			ListenAddr:  "127.0.0.1:0",
			ServerType:  "emby",
			UpstreamURL: upstream.URL,
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Stop(context.Background()) }()

		ctrl.mu.Lock()
		p := ctrl.proxy
		ctrl.mu.Unlock()

		// 写入目标条目与无关条目的映射和直链缓存
		p.saveSourceMapping(itemSourceMapping{
			ItemID: "item-target", MediaSourceID: "ms-t", StorageSlug: "u115",
			PickCode: "pc_target", StrmPath: "/strm/Target.strm", CloudPath: "/cloud/Target.mkv",
			IsPrimary: true, UpdatedAt: time.Now(),
		})
		p.saveSourceMapping(itemSourceMapping{
			ItemID: "item-other", MediaSourceID: "ms-o", StorageSlug: "u115",
			PickCode: "pc_other", StrmPath: "/strm/Other.strm", CloudPath: "/cloud/Other.mkv",
			IsPrimary: true, UpdatedAt: time.Now(),
		})
		if _, _, err := p.linkCache.GetOrResolve(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_target", CloudPath: "/cloud/Target.mkv", UserAgent: "UA",
		}, "egress"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.linkCache.GetOrResolve(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_other", CloudPath: "/cloud/Other.mkv", UserAgent: "UA",
		}, "egress"); err != nil {
			t.Fatal(err)
		}

		// 仅传入 strmPath 调用 Controller.InvalidateStrmCache -> 必须同步清理目标映射与关联 PickCode 直链缓存，保留无关条目
		ctrl.InvalidateStrmCache("/strm/Target.strm", "", "")

		if _, ok := p.lookupSourceMapping("item-target", "ms-t"); ok {
			t.Fatalf("InvalidateStrmCache 后 byItemMS 应清除 item-target")
		}
		if _, ok := p.lookupSourceMapping("item-target", ""); ok {
			t.Fatalf("InvalidateStrmCache 后 byItemFirst 应清除 item-target")
		}
		if _, ok := p.lookupSourceMapping("item-other", "ms-o"); !ok {
			t.Fatalf("InvalidateStrmCache 不应误删无关条目 item-other")
		}

		// 目标直链必须 MISS 重查，无关直链仍 HIT
		_, hitTarget, err := p.linkCache.GetOrResolve(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_target", CloudPath: "/cloud/Target.mkv", UserAgent: "UA",
		}, "egress")
		if err != nil || hitTarget {
			t.Fatalf("InvalidateStrmCache 后目标直链缓存应已失效（MISS），实际 hit=%v err=%v", hitTarget, err)
		}
		_, hitOther, err := p.linkCache.GetOrResolve(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115", PickCode: "pc_other", CloudPath: "/cloud/Other.mkv", UserAgent: "UA",
		}, "egress")
		if err != nil || !hitOther {
			t.Fatalf("InvalidateStrmCache 不应误删无关直链缓存（HIT），实际 hit=%v err=%v", hitOther, err)
		}
	})
}
