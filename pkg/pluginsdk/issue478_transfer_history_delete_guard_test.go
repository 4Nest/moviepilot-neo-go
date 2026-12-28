package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestIssue478_DeleteTransferHistoryGuardPreflight(t *testing.T) {
	const deletePath = "/host/v1/transfer/history/delete"

	cases := []struct {
		name            string
		capStatus       int // 0 表示未注册 /host/v1/capabilities（更老宿主）
		features        []string
		req             DeleteTransferHistoryRequest
		wantCapCalls    int32
		wantDeleteCalls int32
		wantUnsupported bool
		wantErr         bool
	}{
		{
			name:            "delete_src=true 且宿主支持能力位时放行",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete, HostFeatureTransferHistoryDeleteGuard},
			req:             DeleteTransferHistoryRequest{ID: 101, DeleteSrc: true},
			wantCapCalls:    1,
			wantDeleteCalls: 1,
		},
		{
			name:            "delete_strm=true 且宿主支持能力位时放行",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete, HostFeatureTransferHistoryDeleteGuard},
			req:             DeleteTransferHistoryRequest{ID: 102, DeleteSTRM: true},
			wantCapCalls:    1,
			wantDeleteCalls: 1,
		},
		{
			name:            "delete_src+delete_dest+delete_strm 且支持能力位时放行",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete, HostFeatureTransferHistoryDeleteGuard},
			req:             DeleteTransferHistoryRequest{ID: 103, DeleteSrc: true, DeleteDest: true, DeleteSTRM: true},
			wantCapCalls:    1,
			wantDeleteCalls: 1,
		},
		{
			name:            "旧宿主缺失能力位时 delete_src=true 必须 fail-closed",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete},
			req:             DeleteTransferHistoryRequest{ID: 104, DeleteSrc: true},
			wantCapCalls:    1,
			wantDeleteCalls: 0,
			wantUnsupported: true,
			wantErr:         true,
		},
		{
			name:            "旧宿主缺失能力位时 delete_strm=true 必须 fail-closed",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete},
			req:             DeleteTransferHistoryRequest{ID: 105, DeleteSTRM: true},
			wantCapCalls:    1,
			wantDeleteCalls: 0,
			wantUnsupported: true,
			wantErr:         true,
		},
		{
			name:            "无能力探测端点时 delete_src=true 必须 fail-closed",
			capStatus:       0,
			req:             DeleteTransferHistoryRequest{ID: 106, DeleteSrc: true},
			wantCapCalls:    0,
			wantDeleteCalls: 0,
			wantUnsupported: true,
			wantErr:         true,
		},
		{
			name:            "能力探测返回 500 时 delete_strm=true 必须 fail-closed",
			capStatus:       http.StatusInternalServerError,
			req:             DeleteTransferHistoryRequest{ID: 107, DeleteSTRM: true},
			wantCapCalls:    1,
			wantDeleteCalls: 0,
			wantErr:         true,
		},
		{
			name:            "仅删历史记录兼容旧宿主（不探测能力位）",
			capStatus:       0,
			req:             DeleteTransferHistoryRequest{ID: 108},
			wantCapCalls:    0,
			wantDeleteCalls: 1,
		},
		{
			name:            "仅 delete_dest=true 兼容旧宿主（不探测能力位）",
			capStatus:       http.StatusOK,
			features:        []string{HostFeatureTransferHistoryDelete},
			req:             DeleteTransferHistoryRequest{ID: 109, DeleteDest: true},
			wantCapCalls:    0,
			wantDeleteCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capCalls, deleteCalls atomic.Int32
			var seenBody atomic.Value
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
				seenBody.Store(m)
				_ = json.NewEncoder(w).Encode(DeleteTransferHistoryResponse{
					Success:       true,
					ID:            tc.req.ID,
					RecordDeleted: true,
					SrcDeleted:    tc.req.DeleteSrc,
					DestDeleted:   tc.req.DeleteDest,
					StrmDeleted:   tc.req.DeleteSTRM,
				})
			})
			sock, cleanup := startMockHostUDS(t, mux)
			defer cleanup()

			res, err := NewHostClient(sock, "tok-478").DeleteTransferHistory(context.Background(), tc.req)
			if (err != nil) != tc.wantErr || errors.Is(err, ErrUnsupportedCapability) != tc.wantUnsupported {
				t.Fatalf("err=%v，期望 wantErr=%v unsupported=%v", err, tc.wantErr, tc.wantUnsupported)
			}
			if deleteCalls.Load() != tc.wantDeleteCalls {
				t.Fatalf("deleteCalls=%d，期望 %d", deleteCalls.Load(), tc.wantDeleteCalls)
			}
			if tc.capStatus != 0 && capCalls.Load() != tc.wantCapCalls {
				t.Fatalf("capCalls=%d，期望 %d", capCalls.Load(), tc.wantCapCalls)
			}
			if tc.wantDeleteCalls == 0 {
				return
			}
			if res == nil || !res.RecordDeleted || res.StrmDeleted != tc.req.DeleteSTRM {
				t.Fatalf("响应异常: %+v", res)
			}
			body := seenBody.Load().(map[string]any)
			if tc.req.DeleteSTRM {
				if v, ok := body["delete_strm"].(bool); !ok || !v {
					t.Fatalf("期望透传 delete_strm=true，实际 body=%v", body)
				}
			} else if _, present := body["delete_strm"]; present {
				t.Fatalf("delete_strm=false 时应省略该字段，实际 body=%v", body)
			}
		})
	}
}

func TestIssue478_DeleteTransferHistoryCapabilityCache(t *testing.T) {
	var capCalls, deleteCalls atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		capCalls.Add(1)
		if failFirst.Swap(false) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"message":"temporary error"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{
			Features: []string{HostFeatureTransferHistoryDelete, HostFeatureTransferHistoryDeleteGuard},
		})
	})
	mux.HandleFunc("/host/v1/transfer/history/delete", func(w http.ResponseWriter, r *http.Request) {
		deleteCalls.Add(1)
		var req DeleteTransferHistoryRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(DeleteTransferHistoryResponse{
			Success:       true,
			ID:            req.ID,
			RecordDeleted: true,
			SrcDeleted:    req.DeleteSrc,
			StrmDeleted:   req.DeleteSTRM,
		})
	})
	sock, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sock, "tok-478-cache")
	ctx := context.Background()

	// 1. 首次探测失败必须 fail-closed 且不得缓存失败结果
	if _, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 1, DeleteSrc: true}); err == nil {
		t.Fatal("首次探测失败必须返回错误")
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("探测失败时不得发起删除请求，实际 %d", deleteCalls.Load())
	}

	// 2. 宿主恢复后再次调用成功并缓存特性，后续调用复用缓存不再重复探测
	if _, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 2, DeleteSrc: true}); err != nil {
		t.Fatalf("恢复后调用应成功，实际 err=%v", err)
	}
	if _, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 3, DeleteSTRM: true}); err != nil {
		t.Fatalf("复用缓存后调用应成功，实际 err=%v", err)
	}
	if capCalls.Load() != 2 {
		t.Fatalf("期望探测 2 次（首败 1 次 + 成功缓存 1 次），实际 %d 次", capCalls.Load())
	}
	if deleteCalls.Load() != 2 {
		t.Fatalf("期望成功删除 2 次，实际 %d 次", deleteCalls.Load())
	}
}
