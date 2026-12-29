package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue536_HostFeatureMetadataSearchIMDBAndProtocolJSON(t *testing.T) {
	if pluginsdk.HostFeatureMetadataSearchIMDB != "metadata.search.imdb.v1" {
		t.Fatalf("HostFeatureMetadataSearchIMDB = %q, want %q", pluginsdk.HostFeatureMetadataSearchIMDB, "metadata.search.imdb.v1")
	}

	initReq := pluginsdk.InitRequest{
		PluginID:     "SubNotifyDemo",
		HostFeatures: []string{pluginsdk.HostFeatureMetadataSearchIMDB},
	}
	if !initReq.HasHostFeature(pluginsdk.HostFeatureMetadataSearchIMDB) {
		t.Fatalf("InitRequest.HasHostFeature 应识别 %s", pluginsdk.HostFeatureMetadataSearchIMDB)
	}
	if !initReq.HasHostFeature("METADATA.SEARCH.IMDB.V1") {
		t.Fatal("InitRequest.HasHostFeature 应大小写不敏感")
	}

	caps := &pluginsdk.HostCapabilitiesResponse{
		Features: []string{pluginsdk.HostFeatureCapabilitiesEndpoint, pluginsdk.HostFeatureMetadataSearchIMDB},
	}
	if !caps.HasFeature(pluginsdk.HostFeatureMetadataSearchIMDB) {
		t.Fatalf("HostCapabilitiesResponse.HasFeature 应识别 %s", pluginsdk.HostFeatureMetadataSearchIMDB)
	}

	req := pluginsdk.MediaSearchRequest{
		Source:  "imdb",
		MediaID: "tt0133093",
		IMDBID:  "tt0133093",
		Type:    "电影",
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("序列化 MediaSearchRequest 失败: %v", err)
	}
	if !strings.Contains(string(raw), `"imdb_id":"tt0133093"`) {
		t.Fatalf("序列化结果缺少 imdb_id 字段: %s", string(raw))
	}
	var decoded pluginsdk.MediaSearchRequest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("反序列化 MediaSearchRequest 失败: %v", err)
	}
	if decoded.IMDBID != "tt0133093" || decoded.Source != "imdb" || decoded.MediaID != "tt0133093" {
		t.Fatalf("反序列化 MediaSearchRequest 不符: %+v", decoded)
	}

	cand := pluginsdk.MediaCandidate{
		Title:  "The Matrix",
		Year:   "1999",
		Type:   "电影",
		TMDBID: 603,
		IMDBID: "tt0133093",
	}
	rawCand, err := json.Marshal(cand)
	if err != nil {
		t.Fatalf("序列化 MediaCandidate 失败: %v", err)
	}
	if !strings.Contains(string(rawCand), `"imdb_id":"tt0133093"`) {
		t.Fatalf("MediaCandidate 序列化缺少 imdb_id: %s", string(rawCand))
	}
}

func TestIssue536_HostClientSearchMediaIMDBAndStructuredErrors(t *testing.T) {
	sockPath := shortTempSock(t, "imdb-search.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/host/v1/metadata/search" {
				http.NotFound(w, r)
				return
			}
			var req pluginsdk.MediaSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.IMDBID == "tt0133093" || (req.Source == "imdb" && req.MediaID == "tt0133093"):
				_ = json.NewEncoder(w).Encode(pluginsdk.MediaSearchResponse{
					Items: []pluginsdk.MediaCandidate{
						{
							Title:  "黑客帝国",
							Year:   "1999",
							Type:   "电影",
							TMDBID: 603,
							IMDBID: "tt0133093",
						},
					},
				})
			case req.IMDBID == "tt9999999":
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{
					Success: false,
					Message: "未找到对应元数据条目: tt9999999",
				})
			default:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{
					Success: false,
					Message: "元数据查询参数无效: 无效的 IMDB ID",
				})
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := pluginsdk.NewHostClient(sockPath, "tok-imdb")
	ctx := context.Background()

	res, err := cli.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt0133093", Type: "电影"})
	if err != nil {
		t.Fatalf("按 imdb_id 调用 SearchMedia 失败: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].TMDBID != 603 || res.Items[0].IMDBID != "tt0133093" {
		t.Fatalf("返回候选不符: %+v", res.Items)
	}

	// 结构化业务 404 不应被误判为 ErrUnsupportedCapability
	_, err = cli.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt9999999"})
	if err == nil {
		t.Fatal("查无结果应返回明确错误")
	}
	if errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
		t.Fatalf("业务 404 不应被误判为 ErrUnsupportedCapability: %v", err)
	}
	if !strings.Contains(err.Error(), "tt9999999") {
		t.Fatalf("错误消息应透传业务原因，实际=%v", err)
	}

	// 非法参数 400 应返回明确错误
	_, err = cli.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "imdb", MediaID: "bad-id"})
	if err == nil || errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
		t.Fatalf("非法参数应返回明确业务错误，实际=%v", err)
	}
}
