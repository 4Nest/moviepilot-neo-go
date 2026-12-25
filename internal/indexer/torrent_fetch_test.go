package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func buildValidTestTorrentBytes(name string) []byte {
	// 构造最小合法 bencode .torrent（顶层 dict + info dict）
	return []byte("d8:announce29:https://tracker.example/ann4:infod6:lengthi1024e4:name" +
		strconvItoa(len(name)) + ":" + name +
		"12:piece lengthi16384e6:pieces20:01234567890123456789ee")
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestIsMTorrentGenDlTokenURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://api.tracker.example/api/torrent/genDlToken?id=10001", true},
		{"https://api.tracker.example/api/torrent/gendltoken/?id=10001", true},
		{"http://api.tracker.example/torrent/genDlToken?id=10002", true},
		{"https://tracker.example/download.php?id=10001", false},
		{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsMTorrentGenDlTokenURL(tc.raw); got != tc.want {
			t.Errorf("IsMTorrentGenDlTokenURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestFetchTorrent_MTorrentGenDlTokenFlow(t *testing.T) {
	const (
		testAPIKey = "test_api_key_placeholder"
		testID     = "10001"
	)
	torrentPayload := buildValidTestTorrentBytes("sample.1080p.mkv")

	// 独立的下载节点（不同主机端口），用于校验绝不跨主机泄露 x-api-key 与 Cookie
	var dlHits atomic.Int32
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dlHits.Add(1)
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("x-api-key") != "" {
			http.Error(w, "x-api-key leaked to download host", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Cookie") != "" {
			http.Error(w, "cookie leaked to download host", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/dl/10001.torrent" || r.URL.Query().Get("sign") != "test_sig_placeholder" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentPayload)
	}))
	defer dlSrv.Close()

	// 模拟 MTorrent 换票 API 服务器
	var genHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		genHits.Add(1)
		if r.URL.Path != "/api/torrent/genDlToken" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != testAPIKey {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
			http.Error(w, "invalid content type", http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("id") != testID {
			http.Error(w, "missing id", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "0",
			"message": "SUCCESS",
			"data":    dlSrv.URL + "/dl/10001.torrent?sign=test_sig_placeholder",
		})
	}))
	defer apiSrv.Close()

	res, err := FetchTorrent(context.Background(), apiSrv.Client(), TorrentFetchOptions{
		URL:            apiSrv.URL + "/api/torrent/genDlToken?id=" + testID,
		APIKey:         testAPIKey,
		Cookie:         "session=should_not_leak",
		SiteName:       "TestMTorrent",
		AllowedSiteURL: apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("MTorrent 换票预拉取失败: %v", err)
	}
	if !res.Exchanged {
		t.Fatalf("期望 Exchanged=true")
	}
	if string(res.TorrentBytes) != string(torrentPayload) {
		t.Fatalf("拉取到的种子内容不符预期: got=%d bytes want=%d bytes", len(res.TorrentBytes), len(torrentPayload))
	}
	if genHits.Load() != 1 || dlHits.Load() != 1 {
		t.Fatalf("期望换票与下载各 1 次，实际 gen=%d dl=%d", genHits.Load(), dlHits.Load())
	}
}

func TestFetchTorrent_MTorrentFailureCasesAndRedaction(t *testing.T) {
	const testAPIKey = "test_api_key_placeholder"

	t.Run("HTTP 403 与缺失 API Key 返回脱敏鉴权错误", func(t *testing.T) {
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "forbidden "+testAPIKey, http.StatusForbidden)
		}))
		defer apiSrv.Close()

		_, err := FetchTorrent(context.Background(), apiSrv.Client(), TorrentFetchOptions{
			URL:            apiSrv.URL + "/api/torrent/genDlToken?id=10001",
			APIKey:         testAPIKey,
			SiteName:       "TestMTorrent",
			AllowedSiteURL: apiSrv.URL,
		})
		if !errors.Is(err, ErrMTorrentAuthFailed) {
			t.Fatalf("期望返回 ErrMTorrentAuthFailed，实际=%v", err)
		}
		if strings.Contains(err.Error(), testAPIKey) {
			t.Fatalf("错误文本严禁泄露 API Key: %s", err.Error())
		}

		_, errNoKey := FetchTorrent(context.Background(), apiSrv.Client(), TorrentFetchOptions{
			URL:            apiSrv.URL + "/api/torrent/genDlToken?id=10001",
			SiteName:       "TestMTorrent",
			AllowedSiteURL: apiSrv.URL,
		})
		if !errors.Is(errNoKey, ErrMTorrentAuthFailed) {
			t.Fatalf("缺少 API Key 时应返回 ErrMTorrentAuthFailed，实际=%v", errNoKey)
		}
	})

	t.Run("业务错误码与脱敏消息", func(t *testing.T) {
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "401",
				"message": "denied for x-api-key=" + testAPIKey + " token=raw_tok_value",
				"data":    nil,
			})
		}))
		defer apiSrv.Close()

		_, err := FetchTorrent(context.Background(), apiSrv.Client(), TorrentFetchOptions{
			URL:            apiSrv.URL + "/api/torrent/genDlToken?id=10001",
			APIKey:         testAPIKey,
			SiteName:       "TestMTorrent",
			AllowedSiteURL: apiSrv.URL,
		})
		if !errors.Is(err, ErrMTorrentAuthFailed) {
			t.Fatalf("业务码 401 应返回 ErrMTorrentAuthFailed，实际=%v", err)
		}
		if strings.Contains(err.Error(), testAPIKey) || strings.Contains(err.Error(), "raw_tok_value") {
			t.Fatalf("业务错误消息泄露敏感信息: %s", err.Error())
		}
	})

	t.Run("换票返回空数据或换票后直链返回非 bencode", func(t *testing.T) {
		var mode string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/dl/bad.torrent" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":"1","message":"expired"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if mode == "empty" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "message": "SUCCESS", "data": ""})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "message": "SUCCESS", "data": "http://" + r.Host + "/dl/bad.torrent"})
		}))
		defer srv.Close()

		mode = "empty"
		if _, err := FetchTorrent(context.Background(), srv.Client(), TorrentFetchOptions{
			URL:            srv.URL + "/api/torrent/genDlToken?id=10001",
			APIKey:         testAPIKey,
			SiteName:       "TestMTorrent",
			AllowedSiteURL: srv.URL,
		}); err == nil {
			t.Fatalf("data 为空时必须报错")
		}

		mode = "bad_body"
		_, err := FetchTorrent(context.Background(), srv.Client(), TorrentFetchOptions{
			URL:            srv.URL + "/api/torrent/genDlToken?id=10001",
			APIKey:         testAPIKey,
			SiteName:       "TestMTorrent",
			AllowedSiteURL: srv.URL,
		})
		if !errors.Is(err, ErrTorrentInvalidContent) {
			t.Fatalf("下载链接返回 JSON 时必须返回 ErrTorrentInvalidContent，实际=%v", err)
		}
	})
}

func TestShouldBlockDirectURLFallback(t *testing.T) {
	netErr := errors.New("dial tcp timeout")
	cases := []struct {
		name string
		in   FallbackBlockCheck
		want bool
	}{
		{
			name: "仅配置 API Key 私有站禁止回退",
			in:   FallbackBlockCheck{URL: "https://api.tracker.example/dl?id=10001", APIKey: "test_api_key_placeholder", HasSite: true, SitePublic: false, FetchErr: netErr},
			want: true,
		},
		{
			name: "仅配置 Cookie 私有站禁止回退",
			in:   FallbackBlockCheck{URL: "https://tracker.example/download.php?id=10001", Cookie: "uid=1", HasSite: true, SitePublic: false, FetchErr: netErr},
			want: true,
		},
		{
			name: "无认证非公开站禁止回退",
			in:   FallbackBlockCheck{URL: "https://tracker.example/download.php?id=10001", HasSite: true, SitePublic: false, FetchErr: netErr},
			want: true,
		},
		{
			name: "genDlToken 接口无论站点配置均禁止回退",
			in:   FallbackBlockCheck{URL: "https://api.tracker.example/api/torrent/genDlToken?id=10001", HasSite: false, SitePublic: true, FetchErr: netErr},
			want: true,
		},
		{
			name: "HTML 拦截页禁止回退",
			in:   FallbackBlockCheck{URL: "https://public.tracker.example/dl/1.torrent", HasSite: true, SitePublic: true, FetchErr: ErrTorrentNotBencodeHTML},
			want: true,
		},
		{
			name: "非法非 bencode 禁止回退",
			in:   FallbackBlockCheck{URL: "https://public.tracker.example/dl/1.torrent", HasSite: true, SitePublic: true, FetchErr: ErrTorrentInvalidContent},
			want: true,
		},
		{
			name: "无认证公开站网络超时允许回退",
			in:   FallbackBlockCheck{URL: "https://public.tracker.example/dl/1.torrent", HasSite: true, SitePublic: true, FetchErr: netErr},
			want: false,
		},
		{
			name: "无站点上下文裸公开直链网络超时允许回退",
			in:   FallbackBlockCheck{URL: "https://public.tracker.example/dl/1.torrent", HasSite: false, SitePublic: false, FetchErr: netErr},
			want: false,
		},
	}
	for _, tc := range cases {
		if got := ShouldBlockDirectURLFallback(tc.in); got != tc.want {
			t.Errorf("%s: ShouldBlockDirectURLFallback = %v, want %v", tc.name, got, tc.want)
		}
	}
}
