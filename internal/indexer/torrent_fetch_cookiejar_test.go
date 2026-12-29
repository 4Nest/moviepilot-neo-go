package indexer

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type cookieJarRoundTripFunc func(*http.Request) (*http.Response, error)

func (f cookieJarRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchTorrent_SameOriginRedirectPreservesSetCookieAndCrossOriginStripsAll(t *testing.T) {
	validTorrent := []byte("d8:announce15:http://a.test/t4:infod4:name4:demo12:piece lengthi16384e6:pieces20:12345678901234567890ee")

	// 1. 同源确认页 302 下发 Set-Cookie + 覆盖已有 Cookie，第二跳必须携带合并后的最新 Cookie
	var hop1Cookie, hop2Cookie string
	sameOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download.php":
			hop1Cookie = r.Header.Get("Cookie")
			http.SetCookie(w, &http.Cookie{Name: "dl_confirm", Value: "tok_999", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "session_id", Value: "new_sess", Path: "/"})
			http.Redirect(w, r, "/confirm_dl.php?id=42", http.StatusFound)
		case "/confirm_dl.php":
			hop2Cookie = r.Header.Get("Cookie")
			if !strings.Contains(hop2Cookie, "dl_confirm=tok_999") ||
				!strings.Contains(hop2Cookie, "session_id=new_sess") ||
				!strings.Contains(hop2Cookie, "c_secure_uid=777") {
				http.Error(w, "missing expected merged cookies: "+hop2Cookie, http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer sameOriginSrv.Close()

	res, err := FetchTorrent(context.Background(), sameOriginSrv.Client(), TorrentFetchOptions{
		URL:            sameOriginSrv.URL + "/download.php?id=42",
		Cookie:         "c_secure_uid=777; session_id=old_sess",
		AllowedSiteURL: sameOriginSrv.URL,
		SiteName:       "SameOriginPT",
	})
	if err != nil {
		t.Fatalf("FetchTorrent same-origin Set-Cookie redirect failed: %v (hop1=%q hop2=%q)", err, hop1Cookie, hop2Cookie)
	}
	if len(res.TorrentBytes) == 0 {
		t.Fatalf("expected non-empty torrent bytes")
	}
	if !strings.Contains(hop1Cookie, "session_id=old_sess") {
		t.Fatalf("expected hop1 to carry original cookie, got %q", hop1Cookie)
	}
	if strings.Contains(hop2Cookie, "session_id=old_sess") {
		t.Fatalf("expected hop2 to override session_id with new_sess, got %q", hop2Cookie)
	}

	// 2. 跨站 302 重定向严禁携带初始 Cookie 或第一跳下发的 Set-Cookie（通过自定义 RoundTripper 模拟两公网域）
	var externalSeenCookie string
	rt := cookieJarRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Hostname() {
		case "pt.example.org":
			resp := &http.Response{
				StatusCode: http.StatusFound,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    req,
			}
			resp.Header.Add("Set-Cookie", "pt_temp=secret_temp; Path=/")
			resp.Header.Set("Location", "https://cdn.otherdomain.net/file.torrent")
			return resp, nil
		case "cdn.otherdomain.net":
			externalSeenCookie = req.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/x-bittorrent"}},
				Body:       io.NopCloser(bytes.NewReader(validTorrent)),
				Request:    req,
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}
	})
	restoreDNS := SetTorrentFetchLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	})
	defer restoreDNS()

	crossCli := &http.Client{Transport: rt}
	crossRes, err := FetchTorrent(context.Background(), crossCli, TorrentFetchOptions{
		URL:               "https://pt.example.org/download.php?id=9",
		Cookie:            "c_secure_pass=topsecret",
		AllowedSiteDomain: "pt.example.org",
		SiteName:          "CrossOriginPT",
	})
	if err != nil {
		t.Fatalf("FetchTorrent cross-origin redirect failed: %v", err)
	}
	if len(crossRes.TorrentBytes) == 0 {
		t.Fatalf("expected torrent bytes from external CDN")
	}
	if externalSeenCookie != "" {
		t.Fatalf("cross-origin redirect leaked cookies: %q", externalSeenCookie)
	}
}
