package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue567_LocalScrapeFeatureAndHostClient(t *testing.T) {
	if pluginsdk.HostFeatureMediaScrapeLocal != "media.scrape.local.v1" {
		t.Fatalf("HostFeatureMediaScrapeLocal = %q, want %q", pluginsdk.HostFeatureMediaScrapeLocal, "media.scrape.local.v1")
	}

	initReq := pluginsdk.InitRequest{
		PluginID:     "LibraryScraper",
		HostFeatures: []string{pluginsdk.HostFeatureMediaScrapeLocal},
	}
	if !initReq.HasHostFeature(pluginsdk.HostFeatureMediaScrapeLocal) {
		t.Fatalf("InitRequest.HasHostFeature 应识别 %s", pluginsdk.HostFeatureMediaScrapeLocal)
	}
	caps := &pluginsdk.HostCapabilitiesResponse{
		Features: []string{pluginsdk.HostFeatureCapabilitiesEndpoint, pluginsdk.HostFeatureMediaScrapeLocal},
	}
	if !caps.HasFeature(pluginsdk.HostFeatureMediaScrapeLocal) {
		t.Fatalf("HostCapabilitiesResponse.HasFeature 应识别 %s", pluginsdk.HostFeatureMediaScrapeLocal)
	}

	sockPath := shortTempSock(t, "scrape-local.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotReq pluginsdk.LocalMediaScrapeRequest
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/host/v1/media/scrape/local" || r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get(pluginsdk.HeaderPluginToken) != "tok-sdk-567" {
				w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req pluginsdk.LocalMediaScrapeRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			gotReq = req
			w.Header().Set("Content-Type", "application/json")
			switch req.Path {
			case "/media/tv/Show/S00E00.mkv":
				_ = json.NewEncoder(w).Encode(pluginsdk.LocalMediaScrapeResponse{
					Success:          true,
					Message:          "/media/tv/Show/S00E00.mkv 刮削完成",
					Path:             req.Path,
					Mode:             req.Mode,
					NFOPath:          "/media/tv/Show/S00E00.nfo",
					NFOFiles:         []string{"/media/tv/Show/tvshow.nfo", "/media/tv/Show/S00E00.nfo"},
					WrittenFiles:     []string{"/media/tv/Show/tvshow.nfo", "/media/tv/Show/S00E00.nfo", "/media/tv/Show/poster.jpg"},
					SkippedFiles:     []string{},
					PosterPath:       "/media/tv/Show/poster.jpg",
					PosterDownloaded: true,
					Media: &pluginsdk.LocalMediaScrapeMediaSummary{
						Title:  "测试番剧",
						Year:   "2025",
						Type:   "电视剧",
						TMDBID: 556677,
					},
				})
			case "/media/auth-denied.mkv":
				w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "缺少 storage:write 权限"})
			case "/media/policy-denied.mkv":
				w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy)
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "目标路径不在受控媒体库根目录范围内"})
			case "/media/missing.mkv":
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "刮削路径不存在"})
			case "/media/old-host-unregistered.mkv":
				http.NotFound(w, r)
			case "/media/old-host-501.mkv":
				w.WriteHeader(http.StatusNotImplemented)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "not implemented"})
			default:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "无效参数"})
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := pluginsdk.NewHostClient(sockPath, "tok-sdk-567")
	ctx := context.Background()

	// 1. 正常请求构造（含 0 季 0 集、mode、外部 ID）与响应解析
	s0, e0 := 0, 0
	resp, err := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{
		Path:         "/media/tv/Show/S00E00.mkv",
		Type:         "tv",
		TypeName:     "电视剧",
		MediaSource:  "themoviedb",
		MediaID:      "556677",
		TMDBID:       556677,
		DoubanID:     "334455",
		BangumiID:    9988,
		EpisodeGroup: "grp-1",
		Title:        "测试番剧",
		Year:         "2025",
		Season:       &s0,
		Episode:      &e0,
		Mode:         pluginsdk.LocalScrapeModeForceAll,
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia 失败: %v", err)
	}
	if !resp.Success || !resp.PosterDownloaded || resp.Mode != pluginsdk.LocalScrapeModeForceAll ||
		resp.NFOPath != "/media/tv/Show/S00E00.nfo" || resp.Media == nil || resp.Media.TMDBID != 556677 {
		t.Fatalf("响应解析不符: %+v", resp)
	}
	if gotReq.Path != "/media/tv/Show/S00E00.mkv" || gotReq.Season == nil || *gotReq.Season != 0 ||
		gotReq.Episode == nil || *gotReq.Episode != 0 || gotReq.Mode != "force_all" ||
		gotReq.TMDBID != 556677 || gotReq.DoubanID != "334455" || gotReq.BangumiID != 9988 ||
		gotReq.EpisodeGroup != "grp-1" {
		t.Fatalf("请求编码字段不符: %+v", gotReq)
	}

	// 2. 客户端前置参数校验
	if _, err := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "   "}); err == nil {
		t.Fatal("空 path 应在客户端报错")
	}
	if _, err := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/a.mkv", Mode: "unknown"}); err == nil {
		t.Fatal("非法 mode 应在客户端报错")
	}
	neg := -1
	if _, err := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/a.mkv", Season: &neg}); err == nil {
		t.Fatal("负数 season 应在客户端报错")
	}
	if _, err := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/a.mkv", Episode: &neg}); err == nil {
		t.Fatal("负数 episode 应在客户端报错")
	}

	// 3. 服务端错误语义区分：权限拒绝 / 策略拒绝 / 业务 404 / 旧宿主不支持能力
	_, errAuth := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/auth-denied.mkv"})
	if !errors.Is(errAuth, pluginsdk.ErrForbidden) || errors.Is(errAuth, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("403 auth 应仅命中 ErrForbidden 而非 ErrPolicyBlocked，实际=%v", errAuth)
	}

	_, errPolicy := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/policy-denied.mkv"})
	if !errors.Is(errPolicy, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("403 policy 应命中 ErrPolicyBlocked，实际=%v", errPolicy)
	}

	_, errNotFound := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/missing.mkv"})
	if !pluginsdk.IsHostStatus(errNotFound, http.StatusNotFound) || errors.Is(errNotFound, pluginsdk.ErrUnsupportedCapability) {
		t.Fatalf("业务路径不存在 404 不应误判为 ErrUnsupportedCapability，实际=%v", errNotFound)
	}

	_, errOld404 := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/old-host-unregistered.mkv"})
	if !pluginsdk.IsUnsupportedCapability(errOld404) {
		t.Fatalf("旧宿主未注册路由 404 应映射为 ErrUnsupportedCapability，实际=%v", errOld404)
	}

	_, errOld501 := cli.ScrapeLocalMedia(ctx, pluginsdk.LocalMediaScrapeRequest{Path: "/media/old-host-501.mkv"})
	if !pluginsdk.IsUnsupportedCapability(errOld501) {
		t.Fatalf("旧宿主 501 应映射为 ErrUnsupportedCapability，实际=%v", errOld501)
	}
}
