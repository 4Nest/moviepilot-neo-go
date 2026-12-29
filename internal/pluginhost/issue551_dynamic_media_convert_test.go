package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue551DynamicStubSearchGateway struct {
	calls atomic.Int32
	fn    func(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error)
}

func (s *issue551DynamicStubSearchGateway) SearchMedia(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{}}, nil
}

func newIssue551TestManager(t *testing.T, caps Capabilities, convertTimeout time.Duration) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)
	mgr, err := NewManager(Config{
		PluginsDir:              pluginsDir,
		ConfigDir:               tmpDir,
		CoreVersion:             "v1.0.20",
		MediaConvertHookTimeout: convertTimeout,
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	return mgr
}

func registerIssue551CallerPlugin(mgr *Manager, id, token string, perms []string) {
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          id,
			Permissions: append([]string(nil), perms...),
		},
		grants: &PluginGrantRecord{
			PluginID: id,
			Granted:  append([]string(nil), perms...),
		},
	}
	mgr.registerPluginToken(mp, token)
}

func postMetadataSearch(handler http.Handler, token string, headers map[string]string, req pluginsdk.MediaSearchRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	hreq := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/metadata/search", bytes.NewReader(body))
	hreq.Header.Set(pluginsdk.HeaderPluginToken, token)
	for k, v := range headers {
		hreq.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, hreq)
	return rec
}

func TestIssue551_CapabilitiesExposureAndPermissionGuard(t *testing.T) {
	// 1. 未装配 MediaSearch 时：暴露 dynamic 钩子能力，但不暴露 season（因 SearchMedia 内置网关未就绪）
	bareMgr := newIssue551TestManager(t, Capabilities{}, 200*time.Millisecond)
	bareFeatures := bareMgr.HostFeatures()
	if !slices.Contains(bareFeatures, pluginsdk.HostFeatureMetadataIdentityConvertDynamic) {
		t.Fatalf("HostFeatures 缺少 %q: %v", pluginsdk.HostFeatureMetadataIdentityConvertDynamic, bareFeatures)
	}
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureMetadataIdentityConvertSeason) {
		t.Fatalf("未装配 MediaSearch 时不应暴露 %q: %v", pluginsdk.HostFeatureMetadataIdentityConvertSeason, bareFeatures)
	}

	// 2. 装配 MediaSearch 后：同时暴露 season + dynamic + imdb 能力位
	mgr := newIssue551TestManager(t, Capabilities{
		MediaSearch: &issue551DynamicStubSearchGateway{},
	}, 200*time.Millisecond)
	registerIssue551CallerPlugin(mgr, "AuthorizedPlug", "tok-ok", []string{pluginsdk.PermMetadataRead})
	registerIssue551CallerPlugin(mgr, "NoPermPlug", "tok-noperm", []string{pluginsdk.PermKVRead})
	handler := mgr.buildHostBridgeHandler()

	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-ok")
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities 预期 200，实际 %d", capRec.Code)
	}
	var caps pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("解析 capabilities 失败: %v", err)
	}
	for _, feat := range []string{
		pluginsdk.HostFeatureMetadataIdentityConvertSeason,
		pluginsdk.HostFeatureMetadataIdentityConvertDynamic,
		pluginsdk.HostFeatureMetadataSearchIMDB,
	} {
		if !caps.HasFeature(feat) {
			t.Fatalf("/host/v1/capabilities 缺少能力位 %q: %v", feat, caps.Features)
		}
	}

	// 3. 权限护栏：未授权 metadata:read 严禁调用动态来源转换
	rec := postMetadataSearch(handler, "tok-noperm", nil, pluginsdk.MediaSearchRequest{
		Source:  "custom_hub",
		MediaID: "item-1",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("未授权插件调用动态来源转换预期 HTTP 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestIssue551_DynamicSourceOrderFailoverValidationAndNoHijack(t *testing.T) {
	stubGW := &issue551DynamicStubSearchGateway{
		fn: func(_ context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
			return &pluginsdk.MediaSearchResponse{
				Items: []pluginsdk.MediaCandidate{
					{Title: "宿主内置结果", Year: "2020", Type: "电视剧", TMDBID: 603},
				},
			}, nil
		},
	}
	mgr := newIssue551TestManager(t, Capabilities{MediaSearch: stubGW}, 80*time.Millisecond)
	registerIssue551CallerPlugin(mgr, "CallerPlug", "tok-caller", []string{pluginsdk.PermMetadataRead})

	var mu sync.Mutex
	var callOrder []string
	record := func(name string) {
		mu.Lock()
		callOrder = append(callOrder, name)
		mu.Unlock()
	}

	// 插件 A（字典序第 1）：故意超时
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("AlphaSlow")
		time.Sleep(250 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{
			Matched: true,
			Media:   &pluginsdk.MediaCandidate{Title: "Slow", TMDBID: 1},
		})
	}))
	defer srvA.Close()

	// 插件 B（字典序第 2）：报错 HTTP 500
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("BetaError")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"success":false,"message":"boom"}`))
	}))
	defer srvB.Close()

	// 插件 C（字典序第 3）：返回恶意超长标题与非法 scheme，应被宿主校验丢弃并继续下一插件
	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("CharlieMalicious")
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{
			Matched: true,
			Media: &pluginsdk.MediaCandidate{
				Title:  strings.Repeat("恶", 300), // 超过 256 runes 上限
				Type:   "电视剧",
				TMDBID: 999,
				Poster: "javascript:alert(1)",
			},
		})
	}))
	defer srvC.Close()

	// 插件 D（字典序第 4）：有效转换，校验透传 Season=2 并短路不再调插件 E
	var gotSeason int
	srvD := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("DeltaValid")
		var req pluginsdk.MediaRecognizeConvertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Season != nil {
			gotSeason = *req.Season
		}
		if req.Source == "custom_hub" && req.MediaID == "series-42" {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{
				Matched: true,
				Source:  "DeltaValid",
				Media: &pluginsdk.MediaCandidate{
					Title:  "星海纪元",
					Year:   "2019",
					Type:   "电视剧",
					TMDBID: 10001,
					IMDBID: "tt1000100",
					Poster: "/poster.jpg",
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvD.Close()

	// 插件 E（字典序第 5）：短路后不应被调用
	var afterCalled atomic.Bool
	srvE := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("EchoAfter")
		afterCalled.Store(true)
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvE.Close()

	// 故意乱序注册（全部 order=0），验证按插件 ID 字典序确定性调用
	attachMockSyncHookPlugin(mgr, "EchoAfter", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvE)
	attachMockSyncHookPlugin(mgr, "CharlieMalicious", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvC)
	attachMockSyncHookPlugin(mgr, "AlphaSlow", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvA)
	attachMockSyncHookPlugin(mgr, "DeltaValid", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvD)
	attachMockSyncHookPlugin(mgr, "BetaError", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvB)

	handler := mgr.buildHostBridgeHandler()
	s2 := 2

	// 1. 正常跨源转换 + 超时/报错/恶意响应容错 + 确定性字典序 + 透传 Season=2
	rec := postMetadataSearch(handler, "tok-caller", nil, pluginsdk.MediaSearchRequest{
		Source:  "custom_hub",
		MediaID: "series-42",
		Type:    "电视剧",
		Season:  &s2,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("动态来源转换预期 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var resp pluginsdk.MediaSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Items) != 1 || resp.Items[0].TMDBID != 10001 || resp.Items[0].IMDBID != "tt1000100" {
		t.Fatalf("动态来源转换结果异常: err=%v resp=%+v", err, resp)
	}
	if gotSeason != 2 {
		t.Fatalf("动态来源转换未透传 Season=2，实际=%d", gotSeason)
	}
	wantOrder := []string{"AlphaSlow", "BetaError", "CharlieMalicious", "DeltaValid"}
	if !slices.Equal(callOrder, wantOrder) {
		t.Fatalf("多插件调用顺序不符合字典序或未短路: got=%v want=%v", callOrder, wantOrder)
	}
	if afterCalled.Load() {
		t.Fatal("首个有效插件返回后应立即短路，不应再调用 EchoAfter")
	}

	// 2. 禁止劫持任何内置源：即使注册了转换钩子，内置源必须由宿主 MediaSearch 处理
	mu.Lock()
	callOrder = nil
	mu.Unlock()
	for _, builtin := range []string{"tmdb", "themoviedb", "douban", "tvdb", "bangumi", "anilist", "imdb"} {
		before := stubGW.calls.Load()
		recBuilt := postMetadataSearch(handler, "tok-caller", nil, pluginsdk.MediaSearchRequest{
			Source:  builtin,
			MediaID: "tt0133093",
		})
		if recBuilt.Code != http.StatusOK {
			t.Fatalf("内置源 %q 应走宿主 MediaSearch 返回 200，实际 %d: %s", builtin, recBuilt.Code, recBuilt.Body.String())
		}
		if stubGW.calls.Load() != before+1 {
			t.Fatalf("内置源 %q 未路由至宿主 MediaSearch", builtin)
		}
		// 直接调 InvokeMediaRecognizeConvert 传入内置源也必须拒绝
		if _, err := mgr.InvokeMediaRecognizeConvert(context.Background(), pluginsdk.MediaRecognizeConvertRequest{
			Source:  builtin,
			MediaID: "123",
		}); !errors.Is(err, ErrMetadataInvalidParam) {
			t.Fatalf("InvokeMediaRecognizeConvert 应拒绝内置源 %q，实际 err=%v", builtin, err)
		}
	}
	if len(callOrder) != 0 {
		t.Fatalf("内置源请求绝不应派发到第三方插件钩子: calls=%v", callOrder)
	}

	// 3. 非法动态源名称与负数季号拦截（HTTP 400）
	for _, bad := range []pluginsdk.MediaSearchRequest{
		{Source: "  ", MediaID: "1"},
		{Source: "../evil", MediaID: "1"},
		{Source: "UpperCase", MediaID: "1"},
		{Source: "a..b", MediaID: "1"},
		{Source: "bad\x00src", MediaID: "1"},
		{Source: "a" + strings.Repeat("b", 64), MediaID: "1"},
		{Source: "custom_hub", MediaID: ""},
	} {
		recBad := postMetadataSearch(handler, "tok-caller", nil, bad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("非法请求 %+v 预期 HTTP 400，实际 %d: %s", bad, recBad.Code, recBad.Body.String())
		}
	}
	neg := -2
	recNeg := postMetadataSearch(handler, "tok-caller", nil, pluginsdk.MediaSearchRequest{
		Source:  "custom_hub",
		MediaID: "series-42",
		Season:  &neg,
	})
	if recNeg.Code != http.StatusBadRequest {
		t.Fatalf("负数 Season 预期 HTTP 400，实际 %d", recNeg.Code)
	}

	// 4. 全部插件均未命中时优雅返回 HTTP 404
	recMiss := postMetadataSearch(handler, "tok-caller", nil, pluginsdk.MediaSearchRequest{
		Source:  "custom_hub",
		MediaID: "not-exists",
	})
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("未命中动态来源预期 HTTP 404，实际 %d: %s", recMiss.Code, recMiss.Body.String())
	}

	// 5. 无任何已注册提供者时优雅返回 HTTP 404
	emptyMgr := newIssue551TestManager(t, Capabilities{}, 200*time.Millisecond)
	registerIssue551CallerPlugin(emptyMgr, "CallerPlug", "tok-empty", []string{pluginsdk.PermMetadataRead})
	recNoProv := postMetadataSearch(emptyMgr.buildHostBridgeHandler(), "tok-empty", nil, pluginsdk.MediaSearchRequest{
		Source:  "custom_hub",
		MediaID: "series-42",
	})
	if recNoProv.Code != http.StatusNotFound {
		t.Fatalf("无转换插件提供者预期 HTTP 404，实际 %d: %s", recNoProv.Code, recNoProv.Body.String())
	}
}

func TestIssue551_DynamicSourceRecursionAndReentryGuards(t *testing.T) {
	mgr := newIssue551TestManager(t, Capabilities{}, 500*time.Millisecond)
	handler := mgr.buildHostBridgeHandler()

	// 1. 直接在 context 达到深度上限或来源环路时立即拦截
	deepCtx := pluginsdk.WithMediaConvertTrace(context.Background(), pluginsdk.MediaConvertTrace{
		Depth:          MaxMediaConvertDepth,
		VisitedSources: []string{"src_a", "src_b"},
	})
	if _, err := mgr.InvokeMediaRecognizeConvert(deepCtx, pluginsdk.MediaRecognizeConvertRequest{
		Source:  "src_c",
		MediaID: "1",
	}); !errors.Is(err, ErrMediaConvertRecursion) {
		t.Fatalf("超深度转换应返回 ErrMediaConvertRecursion，实际=%v", err)
	}

	loopCtx := pluginsdk.WithMediaConvertTrace(context.Background(), pluginsdk.MediaConvertTrace{
		Depth:          1,
		VisitedSources: []string{"src_loop"},
	})
	if _, err := mgr.InvokeMediaRecognizeConvert(loopCtx, pluginsdk.MediaRecognizeConvertRequest{
		Source:  "src_loop",
		MediaID: "1",
	}); !errors.Is(err, ErrMediaConvertRecursion) {
		t.Fatalf("同来源环路应返回 ErrMediaConvertRecursion，实际=%v", err)
	}

	// 2. 模拟恶意插件在 OnMediaRecognizeConvert 中故意丢弃 ctx 重入动态来源（无深度头）
	var reentryStatus atomic.Int32
	srvReentry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 故意不透传任何 X-MP-Media-Convert-* 头，直接重入宿主 /host/v1/metadata/search
		rec := postMetadataSearch(handler, "tok-reentry", nil, pluginsdk.MediaSearchRequest{
			Source:  "src_other",
			MediaID: "99",
		})
		reentryStatus.Store(int32(rec.Code))
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvReentry.Close()

	attachMockSyncHookPlugin(mgr, "ReentryPlug", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvReentry)
	registerIssue551CallerPlugin(mgr, "ReentryPlug", "tok-reentry", []string{pluginsdk.PermMetadataRead})
	registerIssue551CallerPlugin(mgr, "TriggerPlug", "tok-trigger", []string{pluginsdk.PermMetadataRead})

	rec := postMetadataSearch(handler, "tok-trigger", nil, pluginsdk.MediaSearchRequest{
		Source:  "src_reentry",
		MediaID: "1",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("外层未命中预期 404，实际 %d", rec.Code)
	}
	if reentryStatus.Load() != http.StatusTooManyRequests {
		t.Fatalf("在途重入调用（即使丢弃 ctx）必须返回 HTTP 429 拦截，实际=%d", reentryStatus.Load())
	}

	// 3. 携带超深度/环路头的 HTTP 请求同样返回 HTTP 429
	recHdrLoop := postMetadataSearch(handler, "tok-trigger", map[string]string{
		pluginsdk.HeaderMediaConvertDepth: "1",
		pluginsdk.HeaderMediaConvertTrail: "s:src_reentry,p:ReentryPlug",
	}, pluginsdk.MediaSearchRequest{
		Source:  "src_reentry",
		MediaID: "1",
	})
	if recHdrLoop.Code != http.StatusTooManyRequests {
		t.Fatalf("携带环路头请求预期 HTTP 429，实际 %d: %s", recHdrLoop.Code, recHdrLoop.Body.String())
	}

	// 4. 跨插件间接环路：PluginA(src_a) -> PluginB(src_b) -> 试图回调 src_a，必须被环路护栏 HTTP 429 拦截
	abMgr := newIssue551TestManager(t, Capabilities{}, 500*time.Millisecond)
	abHandler := abMgr.buildHostBridgeHandler()
	var pluginBLoopStatus atomic.Int32

	srvPlugA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaRecognizeConvertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Source != "src_a" {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
			return
		}
		// 透传收到的深度与链路头调用 src_b
		fwdHeaders := map[string]string{
			pluginsdk.HeaderMediaConvertDepth: r.Header.Get(pluginsdk.HeaderMediaConvertDepth),
			pluginsdk.HeaderMediaConvertTrail: r.Header.Get(pluginsdk.HeaderMediaConvertTrail),
		}
		_ = postMetadataSearch(abHandler, "tok-plug-a", fwdHeaders, pluginsdk.MediaSearchRequest{
			Source:  "src_b",
			MediaID: "b-1",
		})
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvPlugA.Close()

	srvPlugB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaRecognizeConvertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Source != "src_b" {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
			return
		}
		fwdHeaders := map[string]string{
			pluginsdk.HeaderMediaConvertDepth: r.Header.Get(pluginsdk.HeaderMediaConvertDepth),
			pluginsdk.HeaderMediaConvertTrail: r.Header.Get(pluginsdk.HeaderMediaConvertTrail),
		}
		recBack := postMetadataSearch(abHandler, "tok-plug-b", fwdHeaders, pluginsdk.MediaSearchRequest{
			Source:  "src_a",
			MediaID: "a-1",
		})
		pluginBLoopStatus.Store(int32(recBack.Code))
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvPlugB.Close()

	attachMockSyncHookPlugin(abMgr, "PlugA", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvPlugA)
	attachMockSyncHookPlugin(abMgr, "PlugB", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvPlugB)
	registerIssue551CallerPlugin(abMgr, "PlugA", "tok-plug-a", []string{pluginsdk.PermMetadataRead})
	registerIssue551CallerPlugin(abMgr, "PlugB", "tok-plug-b", []string{pluginsdk.PermMetadataRead})
	registerIssue551CallerPlugin(abMgr, "Client", "tok-client", []string{pluginsdk.PermMetadataRead})

	_ = postMetadataSearch(abHandler, "tok-client", nil, pluginsdk.MediaSearchRequest{
		Source:  "src_a",
		MediaID: "a-1",
	})
	if pluginBLoopStatus.Load() != http.StatusTooManyRequests {
		t.Fatalf("跨插件 A->B->A 间接环路必须返回 HTTP 429 拦截，实际=%d", pluginBLoopStatus.Load())
	}
}

func TestIssue551_ConcurrentIndependentDynamicSourceNotFalseBlocked(t *testing.T) {
	// 验证精确在途重入跟踪：
	// - 插件 A 正在为其他调用方执行 source=ext.a 转换期间，
	//   插件 A 另一独立协程对插件 B 提供的不同动态源 source=ext.b 发起 SearchMedia 不应误报 429；
	// - 同时插件 A 丢弃 ctx 重入同源 source=ext.a 必须立即被 429 拦截；
	// - 并且单插件丢弃 ctx 换源重入自身（无其他提供者）仍被 429 拦截。
	mgr := newIssue551TestManager(t, Capabilities{}, 2*time.Second)
	handler := mgr.buildHostBridgeHandler()

	inPlugA := make(chan struct{})
	releasePlugA := make(chan struct{})
	var plugACalls atomic.Int32
	var plugBCalls atomic.Int32

	srvPlugA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaRecognizeConvertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		plugACalls.Add(1)
		if req.Source == "ext.a" {
			select {
			case <-inPlugA:
			default:
				close(inPlugA)
			}
			<-releasePlugA
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{
				Matched: true,
				Source:  "PlugA",
				Media: &pluginsdk.MediaCandidate{
					Title:  "星海纪元A",
					Year:   "2021",
					Type:   "电视剧",
					TMDBID: 11111,
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvPlugA.Close()

	srvPlugB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.MediaRecognizeConvertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		plugBCalls.Add(1)
		if req.Source == "ext.b" {
			_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{
				Matched: true,
				Source:  "PlugB",
				Media: &pluginsdk.MediaCandidate{
					Title:  "星海纪元B",
					Year:   "2022",
					Type:   "电视剧",
					TMDBID: 22222,
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.MediaRecognizeConvertResponse{Matched: false})
	}))
	defer srvPlugB.Close()

	attachMockSyncHookPlugin(mgr, "PlugA", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvPlugA)
	attachMockSyncHookPlugin(mgr, "PlugB", 0, []string{pluginsdk.HookMediaRecognizeConvert}, srvPlugB)
	registerIssue551CallerPlugin(mgr, "PlugA", "tok-plug-a", []string{pluginsdk.PermMetadataRead})
	registerIssue551CallerPlugin(mgr, "OuterCaller", "tok-outer", []string{pluginsdk.PermMetadataRead})

	// 协程 1：外部调用方触发 PlugA 处理 source=ext.a
	outerDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		outerDone <- postMetadataSearch(handler, "tok-outer", nil, pluginsdk.MediaSearchRequest{
			Source:  "ext.a",
			MediaID: "a-1",
			Type:    "电视剧",
		})
	}()

	<-inPlugA

	// 1. 并发独立请求：PlugA 另一独立协程在 PlugA 执行 ext.a 期间查询不同源 ext.b（由 PlugB 提供），应成功 200
	recDiffSrc := postMetadataSearch(handler, "tok-plug-a", nil, pluginsdk.MediaSearchRequest{
		Source:  "ext.b",
		MediaID: "b-1",
		Type:    "电视剧",
	})
	if recDiffSrc.Code != http.StatusOK {
		close(releasePlugA)
		t.Fatalf("同插件并发查询不同动态源 ext.b 不应误报 429，实际 HTTP %d: %s", recDiffSrc.Code, recDiffSrc.Body.String())
	}
	var respB pluginsdk.MediaSearchResponse
	if err := json.Unmarshal(recDiffSrc.Body.Bytes(), &respB); err != nil || len(respB.Items) != 1 || respB.Items[0].TMDBID != 22222 {
		close(releasePlugA)
		t.Fatalf("并发查询 ext.b 响应异常: err=%v resp=%+v", err, respB)
	}
	if plugBCalls.Load() != 1 {
		close(releasePlugA)
		t.Fatalf("ext.b 应由 PlugB 处理 1 次，实际=%d", plugBCalls.Load())
	}

	// 2. 同源重入拦截：PlugA 正在执行 ext.a 期间丢弃 ctx 重入 ext.a，必须返回 HTTP 429
	recSameSrc := postMetadataSearch(handler, "tok-plug-a", nil, pluginsdk.MediaSearchRequest{
		Source:  "ext.a",
		MediaID: "a-2",
		Type:    "电视剧",
	})
	if recSameSrc.Code != http.StatusTooManyRequests {
		close(releasePlugA)
		t.Fatalf("PlugA 丢弃 ctx 重入同源 ext.a 必须返回 HTTP 429，实际=%d: %s", recSameSrc.Code, recSameSrc.Body.String())
	}

	// 放行外层 ext.a 请求并校验成功
	close(releasePlugA)
	recOuter := <-outerDone
	if recOuter.Code != http.StatusOK {
		t.Fatalf("外层 ext.a 请求预期 200，实际=%d: %s", recOuter.Code, recOuter.Body.String())
	}
	if plugACalls.Load() != 1 {
		t.Fatalf("PlugA 仅应执行 1 次（在途期间对自身跳过重入），实际=%d", plugACalls.Load())
	}
}

type issue551E2EConvertPlugin struct {
	id         string
	hostClient *pluginsdk.HostClient
	onConvert  func(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error)
}

func (p *issue551E2EConvertPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		ID:          p.id,
		Name:        p.id,
		Version:     "1.0.0",
		APIVersion:  pluginsdk.CurrentAPIVersion,
		Permissions: []string{pluginsdk.PermMetadataRead},
		Hooks:       []string{pluginsdk.HookMediaRecognizeConvert},
	}
}

func (p *issue551E2EConvertPlugin) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.hostClient = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *issue551E2EConvertPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *issue551E2EConvertPlugin) Stop(_ context.Context) error { return nil }

func (p *issue551E2EConvertPlugin) OnMediaRecognizeConvert(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error) {
	return p.onConvert(ctx, p.hostClient, req)
}

func TestIssue551_EndToEndUnixSocketDynamicConvertAndLoopRejection(t *testing.T) {
	// 真实 Unix Socket 端到端闭环：
	// Host Bridge UDS <-> Manager.InvokeMediaRecognizeConvert <-> pluginsdk.ServeWithOptions UDS
	// 覆盖：1) 正常动态来源转换（带 Season=2）; 2) 转换插件透传 ctx 重入同一动态来源被宿主 429 拦截。
	sockDir, err := os.MkdirTemp("/tmp", "mp551-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	mgr := newIssue551TestManager(t, Capabilities{
		MediaSearch: &issue551DynamicStubSearchGateway{},
	}, 2*time.Second)

	hostSock := filepath.Join(sockDir, "host.sock")
	hostLn, err := net.Listen("unix", hostSock)
	if err != nil {
		t.Fatal(err)
	}
	hostSrv := &http.Server{Handler: mgr.buildHostBridgeHandler()}
	go func() { _ = hostSrv.Serve(hostLn) }()
	t.Cleanup(func() {
		_ = hostSrv.Close()
		_ = hostLn.Close()
	})

	plugSock := filepath.Join(sockDir, "conv.sock")
	plugTok := "tok-e2e-conv"
	callerTok := "tok-e2e-caller"

	var innerReentryErr error
	var plugRef *issue551E2EConvertPlugin
	plugRef = &issue551E2EConvertPlugin{
		id: "E2EConverter",
		onConvert: func(ctx context.Context, _ *pluginsdk.HostClient, req pluginsdk.MediaRecognizeConvertRequest) (pluginsdk.MediaRecognizeConvertResponse, error) {
			if req.MediaID == "loop-me" {
				// 透传 ctx 试图重入同一动态来源，必须被宿主 429 拦截而非死循环
				hc := pluginsdk.NewHostClient(hostSock, plugTok)
				_, innerReentryErr = hc.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
					Source:  req.Source,
					MediaID: "loop-me",
				})
				return pluginsdk.MediaRecognizeConvertResponse{Matched: false}, nil
			}
			if req.Source == "custom_anime" && req.MediaID == "ep-77" && req.Season != nil && *req.Season == 2 {
				return pluginsdk.MediaRecognizeConvertResponse{
					Matched: true,
					Source:  plugRef.id,
					Media: &pluginsdk.MediaCandidate{
						Title:  "星海纪元",
						Year:   "2019",
						Type:   "电视剧",
						TMDBID: 10001,
					},
				}, nil
			}
			return pluginsdk.MediaRecognizeConvertResponse{Matched: false}, nil
		},
	}

	plugCtx, plugCancel := context.WithCancel(context.Background())
	defer plugCancel()
	plugDone := make(chan error, 1)
	go func() {
		plugDone <- pluginsdk.ServeWithOptions(plugCtx, pluginsdk.ServeOptions{
			PluginID:     "E2EConverter",
			PluginSocket: plugSock,
			HostSocket:   hostSock,
			HostToken:    plugTok,
		}, plugRef)
	}()

	udsClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", plugSock)
			},
		},
		Timeout: 3 * time.Second,
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hreq, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		hreq.Header.Set(pluginsdk.HeaderPluginToken, plugTok)
		if resp, herr := udsClient.Do(hreq); herr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 将真实 UDS 插件挂载至 Manager，并注册调用方与转换插件令牌
	convMP := &managedPlugin{
		manifest: plugRef.Manifest(),
		grants: &PluginGrantRecord{
			PluginID: "E2EConverter",
			Granted:  []string{pluginsdk.PermMetadataRead},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{client: udsClient, token: plugTok},
	}
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey("E2EConverter")] = convMP
	mgr.mu.Unlock()
	mgr.registerPluginToken(convMP, plugTok)
	registerIssue551CallerPlugin(mgr, "E2ECaller", callerTok, []string{pluginsdk.PermMetadataRead})

	callerCli := pluginsdk.NewHostClient(hostSock, callerTok)
	s2 := 2

	// 1. 端到端正常转换（带 Season=2）
	cand, err := callerCli.ConvertMediaIdentity(context.Background(), pluginsdk.MediaIdentityConvertRequest{
		Source:       "custom_anime",
		MediaID:      "ep-77",
		TargetSource: "tmdb",
		Type:         "电视剧",
		Season:       &s2,
	})
	if err != nil {
		t.Fatalf("端到端 ConvertMediaIdentity 失败: %v", err)
	}
	if cand == nil || cand.TMDBID != 10001 || cand.Title != "星海纪元" {
		t.Fatalf("端到端转换结果异常: %+v", cand)
	}

	// 2. 端到端递归环路拦截
	_, err = callerCli.SearchMedia(context.Background(), pluginsdk.MediaSearchRequest{
		Source:  "custom_anime",
		MediaID: "loop-me",
		Type:    "电视剧",
	})
	if err == nil {
		t.Fatal("未命中场景预期返回错误")
	}
	if innerReentryErr == nil || !strings.Contains(fmt.Sprint(innerReentryErr), "递归") && !strings.Contains(fmt.Sprint(innerReentryErr), "429") {
		t.Fatalf("内部重入调用应被宿主 429 递归护栏拦截，实际 err=%v", innerReentryErr)
	}

	plugCancel()
	<-plugDone
}
