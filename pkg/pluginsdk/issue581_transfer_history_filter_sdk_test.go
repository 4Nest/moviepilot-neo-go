package pluginsdk

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssue581_TransferHistoryFilterIdentitySDKContract(t *testing.T) {
	if HostFeatureTransferHistoryFilterIdentity != "transfer.history_filter_identity.v1" {
		t.Fatalf("HostFeatureTransferHistoryFilterIdentity = %q, want %q",
			HostFeatureTransferHistoryFilterIdentity, "transfer.history_filter_identity.v1")
	}

	// 1. DTO JSON 编解码与向后兼容 omitempty
	stTrue := true
	fullReq := ListTransferHistoryRequest{
		SubscribeID:  12,
		DownloadHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Status:       &stTrue,
		Title:        "示例剧",
		MediaSource:  "bangumi",
		MediaID:      "400602",
		TMDBID:       209867,
		Type:         "tv",
		Page:         1,
		Count:        200,
	}
	rawFull, err := json.Marshal(fullReq)
	if err != nil {
		t.Fatalf("marshal full ListTransferHistoryRequest failed: %v", err)
	}
	var decoded ListTransferHistoryRequest
	if err := json.Unmarshal(rawFull, &decoded); err != nil {
		t.Fatalf("unmarshal full ListTransferHistoryRequest failed: %v", err)
	}
	if decoded.MediaSource != "bangumi" || decoded.MediaID != "400602" || decoded.TMDBID != 209867 || decoded.Type != "tv" {
		t.Fatalf("decoded ListTransferHistoryRequest mismatch: %+v", decoded)
	}

	minimalRaw, err := json.Marshal(ListTransferHistoryRequest{SinceID: 10, Limit: 50})
	if err != nil {
		t.Fatalf("marshal minimal ListTransferHistoryRequest failed: %v", err)
	}
	for _, omitted := range []string{`"media_source"`, `"media_id"`, `"tmdbid"`, `"type"`} {
		if strings.Contains(string(minimalRaw), omitted) {
			t.Fatalf("minimal request should omit %s: %s", omitted, string(minimalRaw))
		}
	}

	// 2. HostClient.ListTransferHistory 查询参数序列化（通过真实 UDS）
	sockDir, err := os.MkdirTemp("/tmp", "mp581-sdk-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}

	var capturedQueries []url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/transfer/history", func(w http.ResponseWriter, r *http.Request) {
		capturedQueries = append(capturedQueries, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("tmdbid") == "-1" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "tmdbid 必须为正整数"})
			return
		}
		_ = json.NewEncoder(w).Encode(TransferHistoryPage{
			Items:   nil, // 验证客户端将 null/nil 归一化为空切片
			Total:   0,
			Page:    1,
			Count:   200,
			HasMore: false,
		})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	cli := NewHostClient(sockPath, "tok-581")
	ctx := context.Background()

	// 完整过滤参数
	page, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{
		MediaSource: "  bangumi ",
		MediaID:     " 400602 ",
		TMDBID:      209867,
		Type:        " tv ",
		Status:      &stTrue,
		Page:        2,
		Count:       200,
	})
	if err != nil {
		t.Fatalf("ListTransferHistory full filter failed: %v", err)
	}
	if page == nil || page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("expected non-nil empty items slice, got: %#v", page)
	}
	q0 := capturedQueries[0]
	if q0.Get("media_source") != "bangumi" || q0.Get("media_id") != "400602" ||
		q0.Get("tmdbid") != "209867" || q0.Get("type") != "tv" ||
		q0.Get("status") != "true" || q0.Get("page") != "2" || q0.Get("count") != "200" {
		t.Fatalf("unexpected query params: %v", q0)
	}

	// 仅传 tmdbid / 仅传 type 也应原样下发查询参数
	if _, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{TMDBID: 12345}); err != nil {
		t.Fatalf("ListTransferHistory tmdbid only failed: %v", err)
	}
	if capturedQueries[1].Get("tmdbid") != "12345" || capturedQueries[1].Has("media_source") {
		t.Fatalf("tmdbid-only query mismatch: %v", capturedQueries[1])
	}

	if _, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{Type: "movie"}); err != nil {
		t.Fatalf("ListTransferHistory type only failed: %v", err)
	}
	if capturedQueries[2].Get("type") != "movie" {
		t.Fatalf("type-only query mismatch: %v", capturedQueries[2])
	}

	// 缺省新参数时不附加对应 query 键（保持游标向后兼容）
	if _, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{SinceID: 5, Limit: 20}); err != nil {
		t.Fatalf("ListTransferHistory cursor compat failed: %v", err)
	}
	for _, absent := range []string{"media_source", "media_id", "tmdbid", "type"} {
		if capturedQueries[3].Has(absent) {
			t.Fatalf("cursor request must not send %q: %v", absent, capturedQueries[3])
		}
	}

	// 非法负数 tmdbid 不得被 SDK 静默丢弃，须透传给宿主返回 400
	if _, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{TMDBID: -1}); err == nil || !IsHostStatus(err, http.StatusBadRequest) {
		t.Fatalf("expected 400 error for negative tmdbid, got err=%v", err)
	}
}
