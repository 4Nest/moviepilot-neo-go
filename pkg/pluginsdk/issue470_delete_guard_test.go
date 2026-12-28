package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue470_DeleteTorrentGuardPreflight(t *testing.T) {
	addedOn := int64(1700000000)
	const deletePath = "/host/v1/downloaders/delete"

	cases := []struct {
		name            string
		capStatus       int // 0 表示未注册能力探测端点（更老的宿主）
		features        []string
		addedOn         *int64
		wantDeleteCalls int32
		wantUnsupported bool
		wantErr         bool
	}{
		{name: "支持时携带 added_on 删除", capStatus: 200, features: []string{HostFeatureDownloaderDeleteGuard}, addedOn: &addedOn, wantDeleteCalls: 1},
		{name: "旧宿主无该特性时拒绝", capStatus: 200, features: []string{HostFeatureDownloaderControl}, addedOn: &addedOn, wantUnsupported: true, wantErr: true},
		{name: "宿主无探测端点时拒绝", addedOn: &addedOn, wantUnsupported: true, wantErr: true},
		{name: "探测失败时拒绝", capStatus: 500, addedOn: &addedOn, wantErr: true},
		{name: "未传 added_on 时不探测", wantDeleteCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capCalls, deleteCalls atomic.Int32
			var body atomic.Value
			mux := http.NewServeMux()
			if tc.capStatus != 0 {
				mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, _ *http.Request) {
					capCalls.Add(1)
					w.WriteHeader(tc.capStatus)
					_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{Features: tc.features})
				})
			}
			mux.HandleFunc(deletePath, func(w http.ResponseWriter, r *http.Request) {
				deleteCalls.Add(1)
				var m map[string]any
				_ = json.NewDecoder(r.Body).Decode(&m)
				body.Store(m)
				_ = json.NewEncoder(w).Encode(DeleteTorrentResponse{Deleted: true, Message: "ok"})
			})
			sock, cleanup := startMockHostUDS(t, mux)
			defer cleanup()

			deleted, _, err := NewHostClient(sock, "tok").DeleteTorrent(context.Background(), DeleteTorrentRequest{
				Downloader: "qb", Hash: strings.Repeat("a", 40), AddedOn: tc.addedOn,
			})
			if (err != nil) != tc.wantErr || errors.Is(err, ErrUnsupportedCapability) != tc.wantUnsupported {
				t.Fatalf("err=%v，期望 wantErr=%v unsupported=%v", err, tc.wantErr, tc.wantUnsupported)
			}
			if deleted != (tc.wantDeleteCalls == 1) || deleteCalls.Load() != tc.wantDeleteCalls {
				t.Fatalf("deleted=%v deleteCalls=%d，期望调用 %d 次", deleted, deleteCalls.Load(), tc.wantDeleteCalls)
			}
			if tc.wantDeleteCalls == 0 {
				return
			}
			got, present := body.Load().(map[string]any)["added_on"]
			if tc.addedOn == nil {
				if present || capCalls.Load() != 0 {
					t.Fatalf("未传 added_on 时不得序列化该字段或探测能力: got=%v capCalls=%d", got, capCalls.Load())
				}
			} else if got != float64(*tc.addedOn) {
				t.Fatalf("added_on=%v，期望 %d", got, *tc.addedOn)
			}
		})
	}
}
