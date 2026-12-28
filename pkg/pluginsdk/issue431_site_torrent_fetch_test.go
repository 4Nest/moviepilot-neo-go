package pluginsdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestIssue431_SiteSummaryJSONContract(t *testing.T) {
	s1 := SiteSummary{
		ID:          1,
		Name:        "MockMTeam",
		Domain:      "mock-mteam.example.com",
		Enabled:     true,
		RSS:         true,
		Schema:      "MTorrent",
		SupportsAPI: true,
		APIURLHost:  "api.mock-mteam.example.com",
		HasAPIKey:   true,
	}
	b1, err := json.Marshal(s1)
	if err != nil {
		t.Fatalf("marshal s1 failed: %v", err)
	}
	if !strings.Contains(string(b1), `"supports_api":true`) || !strings.Contains(string(b1), `"api_url_host":"api.mock-mteam.example.com"`) {
		t.Fatalf("unexpected s1 JSON: %s", string(b1))
	}

	s2 := SiteSummary{
		ID:          2,
		Name:        "MockNexus",
		Domain:      "mock-nexus.example.com",
		Enabled:     true,
		Schema:      "NexusPhp",
		SupportsAPI: false,
		HasCookie:   true,
	}
	b2, err := json.Marshal(s2)
	if err != nil {
		t.Fatalf("marshal s2 failed: %v", err)
	}
	// supports_api 必须显式输出 false，api_url_host 为空时 omitempty
	if !strings.Contains(string(b2), `"supports_api":false`) {
		t.Fatalf("expected explicit supports_api:false in JSON: %s", string(b2))
	}
	if strings.Contains(string(b2), `"api_url_host"`) {
		t.Fatalf("expected empty api_url_host omitted from JSON: %s", string(b2))
	}
}

func TestIssue431_HostClientFetchSiteTorrent_DecodeAndContextDeadline(t *testing.T) {
	const token = "tok-issue-431"
	rawTorrent := []byte("d8:announce34:https://mock-nexus.example.com/ann4:infod6:lengthi1024e4:name8:demo.mkv12:piece lengthi16384e6:pieces20:\xff\xfe\x80\x00\x9a\xc3\x28\xa0\xa1\xe2\x28\xa1\xf0\x28\x8c\xbc\x11\x22\x33\x44ee")

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/sites/fetch-torrent", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req SiteFetchTorrentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.TorrentID {
		case "ok":
			_ = json.NewEncoder(w).Encode(SiteFetchTorrentResponse{
				DataBase64:  base64.StdEncoding.EncodeToString(rawTorrent),
				Filename:    "demo.torrent",
				ContentType: "application/x-bittorrent",
				StatusCode:  http.StatusOK,
			})
		case "slow":
			if !sleepWithContext(r.Context(), 150*time.Millisecond) {
				return
			}
			_ = json.NewEncoder(w).Encode(SiteFetchTorrentResponse{
				DataBase64:  base64.StdEncoding.EncodeToString(rawTorrent),
				Filename:    "slow.torrent",
				ContentType: "application/x-bittorrent",
				StatusCode:  http.StatusOK,
			})
		case "empty":
			_ = json.NewEncoder(w).Encode(SiteFetchTorrentResponse{
				StatusCode: http.StatusOK,
			})
		case "bad-b64":
			_ = json.NewEncoder(w).Encode(SiteFetchTorrentResponse{
				DataBase64: "!!!invalid-base64!!!",
				StatusCode: http.StatusOK,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "unknown test case"})
		}
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)

	// 1. 正常无损 Base64 自动解码
	resp, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{
		SiteID:    1,
		TorrentID: "ok",
	})
	if err != nil {
		t.Fatalf("FetchSiteTorrent ok failed: %v", err)
	}
	if !bytes.Equal(resp.Data, rawTorrent) {
		t.Fatalf("decoded torrent bytes mismatch: gotLen=%d wantLen=%d", len(resp.Data), len(rawTorrent))
	}
	if resp.Filename != "demo.torrent" || resp.ContentType != "application/x-bittorrent" || resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}

	// 2. 空 data_base64 或非法 base64 明确报错
	if _, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1, TorrentID: "empty"}); err == nil {
		t.Fatal("expected error for empty data_base64")
	}
	if _, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1, TorrentID: "bad-b64"}); err == nil {
		t.Fatal("expected error for invalid base64")
	}

	// 3. 尊重 ctx deadline：常规 SetTimeout 调小不会截断 FetchSiteTorrent 预算；
	//    当无 ctx deadline 且超过取种兜底预算时超时，更长 ctx deadline 可覆盖，更短 ctx deadline 会提前超时。
	cli.SetTimeout(50 * time.Millisecond)
	slowResp, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1, TorrentID: "slow"})
	if err != nil || !bytes.Equal(slowResp.Data, rawTorrent) {
		t.Fatalf("expected FetchSiteTorrent to ignore smaller regular SetTimeout and succeed, err=%v", err)
	}

	cli.proxyFetchTimeoutNs.Store(int64(50 * time.Millisecond))
	_, err = cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 1, TorrentID: "slow"})
	assertClientTimeoutError(t, err)

	longCtx, longCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer longCancel()
	slowResp, err = cli.FetchSiteTorrent(longCtx, SiteFetchTorrentRequest{SiteID: 1, TorrentID: "slow"})
	if err != nil || !bytes.Equal(slowResp.Data, rawTorrent) {
		t.Fatalf("expected FetchSiteTorrent to honor longer ctx deadline, err=%v", err)
	}

	cli.proxyFetchTimeoutNs.Store(0)
	cli.SetTimeout(2 * time.Second)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	_, err = cli.FetchSiteTorrent(shortCtx, SiteFetchTorrentRequest{SiteID: 1, TorrentID: "slow"})
	assertClientTimeoutError(t, err)
}
