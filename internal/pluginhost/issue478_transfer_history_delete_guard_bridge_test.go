package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubLegacyTransferDeleter struct {
	seen []pluginsdk.DeleteTransferHistoryRequest
}

func (s *stubLegacyTransferDeleter) ListTransferHistorySince(context.Context, int64, int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	return nil, false, nil
}

func (s *stubLegacyTransferDeleter) DeleteTransferHistory(_ context.Context, _ string, req pluginsdk.DeleteTransferHistoryRequest) (*pluginsdk.DeleteTransferHistoryResponse, error) {
	s.seen = append(s.seen, req)
	return &pluginsdk.DeleteTransferHistoryResponse{
		Success:       true,
		ID:            req.ID,
		RecordDeleted: true,
		SrcDeleted:    req.DeleteSrc,
		DestDeleted:   req.DeleteDest,
		StrmDeleted:   req.DeleteSTRM,
	}, nil
}

type stubGuardedTransferDeleter struct {
	stubLegacyTransferDeleter
}

func (*stubGuardedTransferDeleter) GuardsTransferHistoryDelete() bool { return true }

func newIssue478BridgeHandler(t *testing.T, gw TransferHistoryGateway, perms []string) (*Manager, http.Handler, *issue392MemLogSink) {
	t.Helper()
	dir := t.TempDir()
	sink := &issue392MemLogSink{}
	mgr, err := NewManager(Config{PluginsDir: dir, ConfigDir: dir}, Capabilities{
		TransferHistory: gw,
		LogSink:         sink,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	registerBridgeTestPlugin(mgr, "TransferGuardTest", "tok-478", perms, perms)
	return mgr, mgr.buildHostBridgeHandler(), sink
}

func postIssue478TransferDelete(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/transfer/history/delete", strings.NewReader(body))
	req.Header.Set(pluginsdk.HeaderPluginToken, "tok-478")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestIssue478_BridgeGuardAdvertisesPermissionForwardAndAudit(t *testing.T) {
	t.Run("仅授 transfer:write 时 delete_strm=true 必须返回 403", func(t *testing.T) {
		gw := &stubGuardedTransferDeleter{}
		_, h, _ := newIssue478BridgeHandler(t, gw, []string{pluginsdk.PermTransferWrite})

		rec := postIssue478TransferDelete(h, `{"id":42,"delete_strm":true}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("仅授 transfer:write 传 delete_strm=true 应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if len(gw.seen) != 0 {
			t.Fatalf("权限不足时绝不得触达底层网关: %+v", gw.seen)
		}
	})

	t.Run("具备守卫接口与完整权限时宣告能力位、透传字段并写脱敏审计日志", func(t *testing.T) {
		gw := &stubGuardedTransferDeleter{}
		mgr, h, sink := newIssue478BridgeHandler(t, gw, []string{pluginsdk.PermTransferWrite, pluginsdk.PermStorageDelete})

		features := mgr.HostFeatures()
		if !slices.Contains(features, pluginsdk.HostFeatureTransferHistoryDelete) ||
			!slices.Contains(features, pluginsdk.HostFeatureTransferHistoryDeleteGuard) {
			t.Fatalf("应宣告 %q 与 %q，实际=%v", pluginsdk.HostFeatureTransferHistoryDelete, pluginsdk.HostFeatureTransferHistoryDeleteGuard, features)
		}

		rec := postIssue478TransferDelete(h, `{"id":88,"delete_src":true,"delete_dest":true,"delete_strm":true}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		var out pluginsdk.DeleteTransferHistoryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		if !out.Success || !out.RecordDeleted || !out.SrcDeleted || !out.DestDeleted || !out.StrmDeleted {
			t.Fatalf("响应字段异常: %+v", out)
		}
		if len(gw.seen) != 1 || !gw.seen[0].DeleteSrc || !gw.seen[0].DeleteDest || !gw.seen[0].DeleteSTRM {
			t.Fatalf("请求字段未完整透传至网关: %+v", gw.seen)
		}

		foundAudit := false
		for _, entry := range sink.snapshot() {
			if entry.Level == "INFO" && strings.Contains(entry.Msg, "删除整理历史记录完成") {
				if entry.Fields["delete_src"] == true &&
					entry.Fields["delete_dest"] == true &&
					entry.Fields["delete_strm"] == true &&
					entry.Fields["skip_linked_torrents"] == true &&
					entry.Fields["strm_deleted"] == true {
					foundAudit = true
					break
				}
			}
		}
		if !foundAudit {
			t.Fatalf("审计日志缺少 delete_src/delete_dest/delete_strm/skip_linked_torrents/strm_deleted 维度: %+v", sink.snapshot())
		}
	})
}

func TestIssue478_BridgeRejectsUnguardedGatewayWith501(t *testing.T) {
	gw := &stubLegacyTransferDeleter{}
	mgr, h, _ := newIssue478BridgeHandler(t, gw, []string{pluginsdk.PermTransferWrite, pluginsdk.PermStorageDelete})

	features := mgr.HostFeatures()
	if !slices.Contains(features, pluginsdk.HostFeatureTransferHistoryDelete) {
		t.Fatalf("应仍宣告基础能力 %q，实际=%v", pluginsdk.HostFeatureTransferHistoryDelete, features)
	}
	if slices.Contains(features, pluginsdk.HostFeatureTransferHistoryDeleteGuard) {
		t.Fatalf("网关未实现守卫接口时不得宣告 %q，实际=%v", pluginsdk.HostFeatureTransferHistoryDeleteGuard, features)
	}

	if rec := postIssue478TransferDelete(h, `{"id":11,"delete_src":true}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("delete_src=true 遇无守卫网关应返回 501，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postIssue478TransferDelete(h, `{"id":12,"delete_strm":true}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("delete_strm=true 遇无守卫网关应返回 501，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if len(gw.seen) != 0 {
		t.Fatalf("501 fail-closed 拒绝时不得调用底层网关: %+v", gw.seen)
	}

	// delete_src=false && delete_strm=false（含仅删历史与 delete_dest=true）仍保持兼容放行
	if rec := postIssue478TransferDelete(h, `{"id":13,"delete_dest":true}`); rec.Code != http.StatusOK || len(gw.seen) != 1 {
		t.Fatalf("不带 delete_src/delete_strm 时应保持兼容，实际 code=%d seen=%+v", rec.Code, gw.seen)
	}
}
