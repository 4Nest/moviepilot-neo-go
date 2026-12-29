package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestGY1A_GY01_ManualTransferRejectsCloudUploadModeToLocalTarget 验证 handleManualTransfer：
// 1) src_storage=local + target_storage=local + transfer_type=upload_guangya/rapid_guangya/upload_115/upload_139
//    前置返回 HTTP 400 Fail-Closed，绝不进入 TransferChain，transferhistory 0 新增行；
// 2) target_storage 留空（无云盘目录规则时默认 local）搭配 upload_guangya 同样返回 HTTP 400 且 0 新增历史；
// 3) src_storage=guangya + target_storage=guangya 显式传 transfer_type=upload_guangya 返回 HTTP 400，
//    绝不静默改写为 cloud_rename_move。
func TestGY1A_GY01_ManualTransferRejectsCloudUploadModeToLocalTarget(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Dune.2024.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("manual-transfer-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "gy1a_manual.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local_lib"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	t.Cleanup(tc.Close)

	srv := &Server{
		deps: Dependencies{
			DB:            database,
			TransferChain: tc,
		},
	}

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "local_to_local_upload_guangya",
			payload: map[string]any{
				"src":            srcFile,
				"src_storage":    "local",
				"target_storage": "local",
				"transfer_type":  "upload_guangya",
			},
		},
		{
			name: "local_to_local_rapid_guangya",
			payload: map[string]any{
				"src":            srcFile,
				"src_storage":    "local",
				"target_storage": "local",
				"transfer_type":  "rapid_guangya",
			},
		},
		{
			name: "local_to_local_upload_115",
			payload: map[string]any{
				"src":            srcFile,
				"src_storage":    "local",
				"target_storage": "local",
				"transfer_type":  "upload_115",
			},
		},
		{
			name: "local_to_local_upload_139",
			payload: map[string]any{
				"src":            srcFile,
				"src_storage":    "local",
				"target_storage": "local",
				"transfer_type":  "upload_139",
			},
		},
		{
			name: "local_to_empty_default_local_upload_guangya",
			payload: map[string]any{
				"src":           srcFile,
				"src_storage":   "local",
				"transfer_type": "upload_guangya",
			},
		},
		{
			name: "guangya_to_guangya_explicit_upload_guangya",
			payload: map[string]any{
				"src":            "/inbox/Dune.2024.mkv",
				"src_storage":    "guangya",
				"target_storage": "guangya",
				"transfer_type":  "upload_guangya",
			},
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			raw, _ := json.Marshal(tcCase.payload)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/transfer/manual", bytes.NewReader(raw))
			srv.handleManualTransfer(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("期望 HTTP 400 Fail-Closed，实际 status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	rows, total, err := database.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil {
		t.Fatalf("查询 transferhistory 失败: %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("被前置 400 拦截的请求不得写入任何 transferhistory，实际 total=%d rows=%+v", total, rows)
	}
}
