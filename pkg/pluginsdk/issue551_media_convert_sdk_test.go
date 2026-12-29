package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue551_HostFeaturesSourceValidationAndTraceHelpers(t *testing.T) {
	if pluginsdk.HostFeatureMetadataIdentityConvertSeason != "metadata.identity_convert.season.v1" {
		t.Fatalf("HostFeatureMetadataIdentityConvertSeason = %q", pluginsdk.HostFeatureMetadataIdentityConvertSeason)
	}
	if pluginsdk.HostFeatureMetadataIdentityConvertDynamic != "metadata.identity_convert.dynamic.v1" {
		t.Fatalf("HostFeatureMetadataIdentityConvertDynamic = %q", pluginsdk.HostFeatureMetadataIdentityConvertDynamic)
	}
	if !pluginsdk.IsKnownHook(pluginsdk.HookMediaRecognizeConvert) {
		t.Fatalf("IsKnownHook(%q) 应为 true", pluginsdk.HookMediaRecognizeConvert)
	}

	// 内置源判定
	for _, builtin := range []string{"tmdb", "TMDB", "themoviedb", "tmdb_id", "imdb", "imdb_id", "douban", "tvdb", "bangumi", "anilist"} {
		if !pluginsdk.IsBuiltinMediaSource(builtin) {
			t.Fatalf("内置源 %q 应被 IsBuiltinMediaSource 识别", builtin)
		}
		if err := pluginsdk.ValidateDynamicMediaSource(builtin); err == nil {
			t.Fatalf("内置源 %q 不应通过 ValidateDynamicMediaSource", builtin)
		}
	}

	// 合法动态来源
	validSources := []string{
		"a",
		"custom_hub",
		"my-source.v1",
		"ext_provider_01",
		"a" + strings.Repeat("b", 63),
	}
	for _, src := range validSources {
		if err := pluginsdk.ValidateDynamicMediaSource(src); err != nil {
			t.Fatalf("合法动态来源 %q 被错误拒绝: %v", src, err)
		}
	}

	// 非法动态来源：空、空白、大写、数字/符号开头、路径穿越、斜杠、控制字符、超长
	invalidSources := []string{
		"",
		" ",
		" custom_hub",
		"custom_hub ",
		"custom hub",
		"CustomHub",
		"1source",
		"-source",
		"_source",
		".source",
		"a..b",
		"../etc",
		"a/b",
		"a\\b",
		"src\x00name",
		"src\nname",
		"a" + strings.Repeat("b", 64), // 65 chars > 64
	}
	for _, src := range invalidSources {
		if err := pluginsdk.ValidateDynamicMediaSource(src); err == nil {
			t.Fatalf("非法动态来源 %q 应被拒绝", src)
		}
	}

	// MediaSearchRequest Season 字段序列化/反序列化与 omitempty
	rawNoSeason, err := json.Marshal(pluginsdk.MediaSearchRequest{Source: "douban", MediaID: "12345"})
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if strings.Contains(string(rawNoSeason), `"season"`) {
		t.Fatalf("未传 Season 时不应输出 season 字段: %s", string(rawNoSeason))
	}
	s2 := 2
	rawWithSeason, err := json.Marshal(pluginsdk.MediaSearchRequest{Source: "douban", MediaID: "12345", Season: &s2})
	if err != nil {
		t.Fatalf("Marshal with season failed: %v", err)
	}
	if !strings.Contains(string(rawWithSeason), `"season":2`) {
		t.Fatalf("序列化缺少 season=2: %s", string(rawWithSeason))
	}
	var decoded pluginsdk.MediaSearchRequest
	if err := json.Unmarshal(rawWithSeason, &decoded); err != nil || decoded.Season == nil || *decoded.Season != 2 {
		t.Fatalf("反序列化 Season 异常: err=%v req=%+v", err, decoded)
	}

	// MediaConvertTrace 编解码与上下文透传
	trace := pluginsdk.MediaConvertTrace{}.Next("custom_a", "PluginA").Next("custom_b", "PluginB")
	if trace.Depth != 2 || !trace.HasSource("custom_a") || !trace.HasSource("CUSTOM_B") || !trace.HasPlugin("PluginA") || !trace.HasPlugin("pluginb") {
		t.Fatalf("trace 状态异常: %+v", trace)
	}
	hdr := pluginsdk.FormatMediaConvertTrailHeader(trace)
	parsed := pluginsdk.ParseMediaConvertTraceHeaders("2", hdr)
	if parsed.Depth != 2 || !parsed.HasSource("custom_a") || !parsed.HasSource("custom_b") || !parsed.HasPlugin("PluginA") || !parsed.HasPlugin("PluginB") {
		t.Fatalf("ParseMediaConvertTraceHeaders 异常: hdr=%q parsed=%+v", hdr, parsed)
	}
}

type issue551DemoConvertPlugin struct {
	onConvert func(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error)
}

func (p *issue551DemoConvertPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		ID:         "Issue551Converter",
		Name:       "Issue551 Converter",
		Version:    "1.0.0",
		APIVersion: pluginsdk.CurrentAPIVersion,
		Hooks:      []string{pluginsdk.HookMediaRecognizeConvert},
	}
}

func (p *issue551DemoConvertPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *issue551DemoConvertPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *issue551DemoConvertPlugin) Stop(_ context.Context) error { return nil }

func (p *issue551DemoConvertPlugin) OnMediaRecognizeConvert(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error) {
	return p.onConvert(ctx, req)
}

func TestIssue551_ServeMediaConvertHookAndHostClientTracePropagation(t *testing.T) {
	// 1. 测试 HostClient.SearchMedia & ConvertMediaIdentity 自动透传 Season 与 Trace Header
	hostSock := shortTempSock(t, "host-551.sock")
	hostLn, err := net.Listen("unix", hostSock)
	if err != nil {
		t.Fatal(err)
	}
	defer hostLn.Close()

	var gotDepth, gotTrail string
	var gotReq pluginsdk.MediaSearchRequest
	hostSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/host/v1/metadata/search" {
				http.NotFound(w, r)
				return
			}
			gotDepth = r.Header.Get(pluginsdk.HeaderMediaConvertDepth)
			gotTrail = r.Header.Get(pluginsdk.HeaderMediaConvertTrail)
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaSearchResponse{
				Items: []pluginsdk.MediaCandidate{
					{Title: "星海纪元", Year: "2020", Type: "电视剧", TMDBID: 77889},
				},
			})
		}),
	}
	go func() { _ = hostSrv.Serve(hostLn) }()
	defer hostSrv.Close()

	cli := pluginsdk.NewHostClient(hostSock, "tok-551")
	s2 := 2
	traceCtx := pluginsdk.WithMediaConvertTrace(context.Background(), pluginsdk.MediaConvertTrace{
		Depth:          1,
		VisitedSources: []string{"custom_alpha"},
		VisitedPlugins: []string{"AlphaPlugin"},
	})
	cand, err := cli.ConvertMediaIdentity(traceCtx, pluginsdk.MediaIdentityConvertRequest{
		Source:       "custom_beta",
		MediaID:      "beta-42",
		TargetSource: "tmdb",
		Type:         "电视剧",
		Season:       &s2,
	})
	if err != nil {
		t.Fatalf("ConvertMediaIdentity failed: %v", err)
	}
	if cand == nil || cand.TMDBID != 77889 {
		t.Fatalf("转换结果异常: %+v", cand)
	}
	if gotReq.Source != "custom_beta" || gotReq.MediaID != "beta-42" || gotReq.Season == nil || *gotReq.Season != 2 {
		t.Fatalf("请求载荷未正确透传: %+v", gotReq)
	}
	if gotDepth != "1" || !strings.Contains(gotTrail, "s:custom_alpha") || !strings.Contains(gotTrail, "p:AlphaPlugin") {
		t.Fatalf("转换追踪头未透传: depth=%q trail=%q", gotDepth, gotTrail)
	}

	// 客户端参数防呆：负数季号、不支持的目标来源
	neg := -1
	if _, err := cli.ConvertMediaIdentity(context.Background(), pluginsdk.MediaIdentityConvertRequest{
		Source: "douban", MediaID: "123", Season: &neg,
	}); err == nil {
		t.Fatal("负数 Season 应被客户端拒绝")
	}
	if _, err := cli.ConvertMediaIdentity(context.Background(), pluginsdk.MediaIdentityConvertRequest{
		Source: "douban", MediaID: "123", TargetSource: "unsupported_target",
	}); err == nil {
		t.Fatal("不支持的 TargetSource 应被客户端拒绝")
	}

	// 2. 测试 ServeWithOptions 的 /_internal/hook/media-recognize-convert 路由与 Trace Context 注入
	plugSock := shortTempSock(t, "plug-551.sock")
	srvCtx, srvCancel := context.WithCancel(context.Background())
	defer srvCancel()

	var hookTrace pluginsdk.MediaConvertTrace
	var hookSeason int
	plug := &issue551DemoConvertPlugin{
		onConvert: func(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error) {
			hookTrace = pluginsdk.MediaConvertTraceFromContext(ctx)
			if req.Season != nil {
				hookSeason = *req.Season
			}
			if req.MediaID == "boom" {
				return pluginsdk.MediaRecognizeConvertResponse{}, errors.New("provider failure")
			}
			return pluginsdk.MediaRecognizeConvertResponse{
				Matched: true,
				Source:  "Issue551Converter",
				Media: &pluginsdk.MediaCandidate{
					Title:  "星海纪元",
					Year:   "2020",
					Type:   "电视剧",
					TMDBID: 77889,
				},
			}, nil
		},
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- pluginsdk.ServeWithOptions(srvCtx, pluginsdk.ServeOptions{
			PluginID:     "Issue551Converter",
			PluginSocket: plugSock,
			HostSocket:   hostSock,
			HostToken:    "tok-551",
		}, plug)
	}()

	udsCli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", plugSock)
			},
		},
		Timeout: 3 * time.Second,
	}

	// 等待 UDS 就绪
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hreq, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		hreq.Header.Set(pluginsdk.HeaderPluginToken, "tok-551")
		if resp, herr := udsCli.Do(hreq); herr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	bodyBytes, _ := json.Marshal(pluginsdk.MediaRecognizeConvertRequest{
		Source:  "custom_hub",
		MediaID: "item-9",
		Type:    "电视剧",
		Season:  &s2,
	})
	hreq, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/media-recognize-convert", strings.NewReader(string(bodyBytes)))
	hreq.Header.Set(pluginsdk.HeaderPluginToken, "tok-551")
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set(pluginsdk.HeaderMediaConvertDepth, "1")
	hreq.Header.Set(pluginsdk.HeaderMediaConvertTrail, "s:custom_hub,p:Issue551Converter")

	resp, err := udsCli.Do(hreq)
	if err != nil {
		t.Fatalf("调用 /_internal/hook/media-recognize-convert 失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("预期 HTTP 200，实际 %d", resp.StatusCode)
	}
	var out pluginsdk.MediaRecognizeConvertResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解码钩子响应失败: %v", err)
	}
	if !out.Matched || out.Media == nil || out.Media.TMDBID != 77889 {
		t.Fatalf("钩子响应异常: %+v", out)
	}
	if hookSeason != 2 || hookTrace.Depth != 1 || !hookTrace.HasSource("custom_hub") || !hookTrace.HasPlugin("Issue551Converter") {
		t.Fatalf("钩子上下文透传异常: season=%d trace=%+v", hookSeason, hookTrace)
	}

	// 插件处理器报错时应返回 HTTP 500 以便宿主日志记录与容错降级
	boomBytes, _ := json.Marshal(pluginsdk.MediaRecognizeConvertRequest{Source: "custom_hub", MediaID: "boom"})
	breq, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/media-recognize-convert", strings.NewReader(string(boomBytes)))
	breq.Header.Set(pluginsdk.HeaderPluginToken, "tok-551")
	breq.Header.Set("Content-Type", "application/json")
	bresp, err := udsCli.Do(breq)
	if err != nil {
		t.Fatalf("请求异常场景失败: %v", err)
	}
	_ = bresp.Body.Close()
	if bresp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("插件报错预期 HTTP 500，实际 %d", bresp.StatusCode)
	}

	srvCancel()
	<-serveDone
}
