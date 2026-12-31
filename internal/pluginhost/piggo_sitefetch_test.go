package pluginhost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestPiggoSiteFetchTorrent_ExchangeThenAnonymousDownload 验证 Piggo 实验室 API 插件取种：
// 先 POST /v1/api/torrents/{id}/download-link（Bearer 令牌、JSON、不带 Cookie），
// 再匿名 GET 换得的一次性签名下载地址；临时链接与令牌不得出现在响应/错误中。
func TestPiggoSiteFetchTorrent_ExchangeThenAnonymousDownload(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()
	const apiKey = "test-piggo-api-key"
	const oneTimeToken = "one-time-demo-token"

	var dlGotAuth, dlGotCookie, dlGotUA string
	dlNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dlGotAuth = r.Header.Get("Authorization")
		dlGotCookie = r.Header.Get("Cookie")
		dlGotUA = r.Header.Get("User-Agent")
		if r.URL.Path != "/dl/57458.torrent" || r.URL.Query().Get("token") != oneTimeToken {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.Header().Set("Content-Disposition", `attachment; filename="piggo-57458.torrent"`)
		_, _ = w.Write(validTorrent)
	}))
	defer dlNode.Close()

	var gotMethod, gotPath, gotAuth, gotCookie, gotContentType, gotBody string
	var apiUnauthorized bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotContentType = r.Header.Get("Content-Type")
		buf, _ := io.ReadAll(io.LimitReader(r.Body, 64))
		gotBody = strings.TrimSpace(string(buf))
		if apiUnauthorized {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/api/torrents/57458/download-link" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "",
			"data": map[string]any{"url": dlNode.URL + "/dl/57458.torrent?token=" + oneTimeToken},
		})
	}))
	defer apiSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			19: {
				ID:      19,
				Name:    "PiggoTest",
				Domain:  "piggo.example.test",
				URL:     "https://piggo.example.test/",
				APIURL:  apiSrv.URL + "/v1/api",
				Schema:  "Piggo",
				APIKey:  apiKey,
				UA:      "PiggoAgent/1.0",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1) 浏览票据解析出的 download-link 绝对 URL（插件真实链路）
	resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
		SiteID:      19,
		DownloadURL: apiSrv.URL + "/v1/api/torrents/57458/download-link",
	})
	if err != nil {
		t.Fatalf("Piggo FetchSiteTorrent(download_url) failed: %v", err)
	}
	if !bytes.Equal(resp.Data, validTorrent) {
		t.Fatalf("Piggo decoded torrent bytes mismatch")
	}
	if resp.Filename != "piggo-57458.torrent" {
		t.Fatalf("unexpected filename: %q", resp.Filename)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/api/torrents/57458/download-link" {
		t.Fatalf("Piggo 换票请求方法/路径错误: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer "+apiKey {
		t.Fatalf("Piggo 换票应携带 Bearer 令牌，实际: %q", gotAuth)
	}
	if gotCookie != "" {
		t.Fatalf("Piggo 换票请求不应发送 Cookie，实际: %q", gotCookie)
	}
	if !strings.HasPrefix(gotContentType, "application/json") || gotBody != "{}" {
		t.Fatalf("Piggo 换票请求体错误: content-type=%q body=%q", gotContentType, gotBody)
	}
	if dlGotAuth != "" || dlGotCookie != "" {
		t.Fatalf("换票后下载节点严禁透传凭据: auth=%q cookie=%q", dlGotAuth, dlGotCookie)
	}
	if dlGotUA != "PiggoAgent/1.0" {
		t.Fatalf("下载节点 UA 应沿用站点 UA，实际: %q", dlGotUA)
	}
	respJSON, _ := json.Marshal(resp)
	for _, secret := range []string{apiKey, oneTimeToken, dlNode.URL} {
		if strings.Contains(string(respJSON), secret) {
			t.Fatalf("响应中严禁泄露凭据或一次性下载链接 %q", secret)
		}
	}

	// 2) 仅提供 torrent_id 时按 API 基址构造换票端点
	respID, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
		SiteID:    19,
		TorrentID: "57458",
	})
	if err != nil || !bytes.Equal(respID.Data, validTorrent) {
		t.Fatalf("Piggo FetchSiteTorrent(torrent_id) failed: err=%v", err)
	}

	// 3) 换票接口 401 时返回明确的鉴权失败提示（且不泄露令牌）
	apiUnauthorized = true
	_, err = client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
		SiteID:    19,
		TorrentID: "57458",
	})
	if err == nil {
		t.Fatal("换票接口 401 应返回错误")
	}
	if !strings.Contains(err.Error(), "鉴权失败") {
		t.Fatalf("401 应提示鉴权失败，实际: %v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("错误信息泄露了 API Key: %v", err)
	}
}

func TestPiggoSiteFetchTorrent_RejectsNonDownloadLinkRelativeURL(t *testing.T) {
	profile := &SiteFetchProfile{
		ID:      19,
		Name:    "PiggoTest",
		Domain:  "api.example.test",
		URL:     "https://example.test/",
		APIURL:  "https://api.example.test/v1/api",
		Schema:  "Piggo",
		APIKey:  "test-piggo-api-key",
		Enabled: true,
	}
	apiBase, _ := parseValidatedSiteBaseURL(context.Background(), profile, true)
	// download_url 非换票端点且无 torrent_id 时应明确报缺少 torrent_id，而不是回退成错误站点 URL
	_, _, err := buildPiggoDownloadLinkEndpoint(apiBase, "https://example.test/detail/57458", "")
	if err == nil {
		t.Fatal("缺少 torrent_id 且 download_url 非换票端点时应返回错误")
	}
	if !strings.Contains(err.msg, "缺少有效的 torrent_id") {
		t.Fatalf("错误信息不符合预期: %q", err.msg)
	}
	// 换票端点 URL 应能正确提取数字 ID
	ep, id, e2 := buildPiggoDownloadLinkEndpoint(apiBase, "/v1/api/torrents/57458/download-link", "")
	if e2 != nil || id != "57458" || ep.Path != "/v1/api/torrents/57458/download-link" {
		t.Fatalf("换票端点解析异常: ep=%v id=%q err=%v", ep, id, e2)
	}
}

// TestPiggoSiteFetchTorrent_WebDownloadURLBypassesExchange 验证 Piggo 已配置 API 基址时，
// 若 download_url 是普通 Web 下载地址（非 /torrents/{id}/download-link），仍走通用直取流程，
// 不得被导入换票分支。
func TestPiggoSiteFetchTorrent_WebDownloadURLBypassesExchange(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download/57458.torrent" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.Header().Set("Content-Disposition", `attachment; filename="web-57458.torrent"`)
		_, _ = w.Write(validTorrent)
	}))
	defer webSrv.Close()

	var exchangeCalls int
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchangeCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer apiSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			21: {
				ID:      21,
				Name:    "PiggoWeb",
				Domain:  "piggo.example.test",
				URL:     webSrv.URL + "/",
				APIURL:  apiSrv.URL + "/v1/api",
				Schema:  "Piggo",
				APIKey:  "test-piggo-api-key",
				UA:      "PiggoAgent/1.0",
				Enabled: true,
			},
		},
	}

	resp, err := executeSiteFetchTorrent(context.Background(), provider, pluginsdk.SiteFetchTorrentRequest{
		SiteID:      21,
		DownloadURL: webSrv.URL + "/download/57458.torrent",
	})
	if err != nil {
		t.Fatalf("Piggo 普通 Web download_url 应走通用流程，实际报错: %v", err)
	}
	decoded, derr := base64.StdEncoding.DecodeString(resp.DataBase64)
	if derr != nil {
		t.Fatalf("Piggo 普通 Web download_url 返回 Base64 解码失败: %v", derr)
	}
	if !bytes.Equal(decoded, validTorrent) {
		t.Fatalf("Piggo 普通 Web download_url 返回种子内容不一致: gotLen=%d wantLen=%d filename=%q", len(decoded), len(validTorrent), resp.Filename)
	}
	if exchangeCalls != 0 {
		t.Fatalf("普通 Web download_url 不应触发换票接口，实际调用 %d 次", exchangeCalls)
	}
}
