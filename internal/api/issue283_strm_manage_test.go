package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestIssue283_StrmHealSemanticsAndProbeRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "issue283_heal_probe.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open DB 失败: %v", err)
	}
	defer database.Close()

	failedRec := &domain.StrmRecord{
		StrmPath:     filepath.Join(t.TempDir(), "zero_header.strm"),
		MediaRelPath: "Movies/Sample/ZeroHeader.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_zero_heal",
		CloudPath:    "/media/Movies/Sample/ZeroHeader.mkv",
		FileSize:     104857600,
	}
	readyRec := &domain.StrmRecord{
		StrmPath:     filepath.Join(t.TempDir(), "healthy.strm"),
		MediaRelPath: "Movies/Sample/Healthy.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_ready_heal",
		CloudPath:    "/media/Movies/Sample/Healthy.mkv",
		FileSize:     52428800,
	}
	if err := database.UpsertStrmRecord(ctx, failedRec); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, readyRec); err != nil {
		t.Fatal(err)
	}

	const zeroErr = "远端文件首段全为零字节（疑似未下载完整、稀疏预分配或源文件头部损坏） [HTTP 206, bytes_read=4096, head_hex=00000000000000000000000000000000]"
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     strm.MediaKeyForRecord(failedRec),
		MediaRelPath: failedRec.MediaRelPath,
		PickCode:     failedRec.PickCode,
		ProbeStatus:  "failed",
		LastError:    zeroErr,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     strm.MediaKeyForRecord(readyRec),
		MediaRelPath: readyRec.MediaRelPath,
		PickCode:     readyRec.PickCode,
		Container:    "mkv",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatal(err)
	}

	validMKVHead := append(
		[]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01},
		[]byte("matroskaV_MPEGH/ISO/HEVC")...,
	)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(validMKVHead)
	}))
	defer cdnSrv.Close()

	playHealth := strm.NewPlayHealthMonitor(nil, database, func(_ context.Context, rec *domain.StrmRecord) (bool, string, error) {
		return true, rec.PickCode, nil
	}, 1)
	prober := &strm.MediaInfoProber{
		Store:          database,
		CloudResolver:  &apiMockCloudLinkResolver{url: cdnSrv.URL},
		HTTPClient:     cdnSrv.Client(),
		CloudHeadBytes: 4096,
	}

	srv := &Server{
		deps: Dependencies{
			DB:         database,
			PlayHealth: playHealth,
			StrmProber: prober,
		},
	}

	// 1. 对 mediainfo_status=failed 的记录执行 heal：不能只返回“云端文件健康”
	failedDBRec, err := database.GetStrmByPath(ctx, failedRec.StrmPath)
	if err != nil || failedDBRec == nil {
		t.Fatalf("查询 failedRec 失败: %v", err)
	}
	rrHealFailed := httptest.NewRecorder()
	bodyFailed, _ := json.Marshal(map[string]any{"id": failedDBRec.ID, "action": "heal"})
	srv.handleCloudStrmRecordAction(rrHealFailed, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/records/action", bytes.NewReader(bodyFailed)))

	var healFailedResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Action          string `json:"action"`
			MediaInfoStatus string `json:"mediainfo_status"`
			MediaInfoError  string `json:"mediainfo_error"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrHealFailed.Body.Bytes(), &healFailedResp); err != nil {
		t.Fatalf("解析 heal 响应失败: %v body=%s", err, rrHealFailed.Body.String())
	}
	if !healFailedResp.Success || healFailedResp.Data.Action != "healthy" || healFailedResp.Data.MediaInfoStatus != "failed" {
		t.Fatalf("heal 响应字段不符合预期: %+v", healFailedResp)
	}
	if healFailedResp.Message == "云端文件健康" {
		t.Fatalf("mediainfo_status=failed 时不得笼统返回“云端文件健康”")
	}
	for _, want := range []string{"云端文件入口存在，但 MediaInfo 内容头部校验失败", "远端文件首段全为零字节", "请核查源文件是否损坏或重新探测"} {
		if !strings.Contains(healFailedResp.Message, want) {
			t.Fatalf("heal 提示缺少 %q，实际=%q", want, healFailedResp.Message)
		}
	}

	// 2. 对 mediainfo_status=ready 的记录执行 heal：仍返回“云端文件健康”
	readyDBRec, err := database.GetStrmByPath(ctx, readyRec.StrmPath)
	if err != nil || readyDBRec == nil {
		t.Fatalf("查询 readyRec 失败: %v", err)
	}
	rrHealReady := httptest.NewRecorder()
	bodyReady, _ := json.Marshal(map[string]any{"id": readyDBRec.ID, "action": "heal"})
	srv.handleCloudStrmRecordAction(rrHealReady, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/records/action", bytes.NewReader(bodyReady)))

	var healReadyResp APIResponse
	_ = json.Unmarshal(rrHealReady.Body.Bytes(), &healReadyResp)
	if !healReadyResp.Success || healReadyResp.Message != "云端文件健康" {
		t.Fatalf("健康记录 heal 应返回“云端文件健康”，实际=%+v", healReadyResp)
	}

	// 3. 单条 probe 对 failed 记录无阻重探，成功后刷新为 ready 且清空旧错误
	rrProbe := httptest.NewRecorder()
	bodyProbe, _ := json.Marshal(map[string]any{"id": failedDBRec.ID, "action": "probe"})
	srv.handleCloudStrmRecordAction(rrProbe, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/records/action", bytes.NewReader(bodyProbe)))

	var probeResp APIResponse
	_ = json.Unmarshal(rrProbe.Body.Bytes(), &probeResp)
	if !probeResp.Success {
		t.Fatalf("单条 probe 重探失败记录应成功，实际=%+v", probeResp)
	}
	updatedMI, err := database.GetStrmMediaInfo(ctx, "u115", strm.MediaKeyForRecord(failedRec))
	if err != nil || updatedMI == nil || updatedMI.ProbeStatus != "ready" || updatedMI.LastError != "" {
		t.Fatalf("重探成功后应刷新为 ready 且清空旧错误，实际=%+v err=%v", updatedMI, err)
	}
	readyCnt, pendingCnt, failedCnt, err := database.CountStrmRecordMediaInfoStats(ctx)
	if err != nil || readyCnt != 2 || pendingCnt != 0 || failedCnt != 0 {
		t.Fatalf("strm_record 聚合状态未同步刷新为 ready: ready=%d pending=%d failed=%d err=%v", readyCnt, pendingCnt, failedCnt, err)
	}
}

func TestIssue283_BackfillEndpointIncludeFailedFlag(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "issue283_api_backfill.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open DB 失败: %v", err)
	}
	defer database.Close()

	pendingRec := &domain.StrmRecord{
		StrmPath:     "/strm/u115/p1.strm",
		MediaRelPath: "Movies/Batch/p1.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_batch_pending",
		CloudPath:    "/media/Batch/p1.mkv",
	}
	failedRec := &domain.StrmRecord{
		StrmPath:     "/strm/u115/f1.strm",
		MediaRelPath: "Movies/Batch/f1.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_batch_failed",
		CloudPath:    "/media/Batch/f1.mkv",
	}
	if err := database.UpsertStrmRecord(ctx, pendingRec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := database.UpsertStrmRecord(ctx, failedRec); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     strm.MediaKeyForRecord(failedRec),
		MediaRelPath: failedRec.MediaRelPath,
		PickCode:     failedRec.PickCode,
		ProbeStatus:  "failed",
		LastError:    "远端文件首段全为零字节 [HTTP 206, bytes_read=64, head_hex=00000000000000000000000000000000]",
	}); err != nil {
		t.Fatal(err)
	}

	validMKVHead := append(
		[]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01},
		[]byte("matroskaV_MPEGH/ISO/HEVC")...,
	)
	var cdnHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cdnHits.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(validMKVHead)
	}))
	defer cdnSrv.Close()

	prober := &strm.MediaInfoProber{
		Store:          database,
		CloudResolver:  &apiMockCloudLinkResolver{url: cdnSrv.URL},
		HTTPClient:     cdnSrv.Client(),
		CloudHeadBytes: 4096,
	}
	srv := &Server{
		deps: Dependencies{
			DB:         database,
			StrmProber: prober,
		},
	}

	// 1. 默认（include_failed=false）：仅处理 pending，不触发 failed 重探
	rrDefault := httptest.NewRecorder()
	srv.handleCloudStrmMediaInfoBackfill(rrDefault, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/mediainfo/backfill", bytes.NewBufferString(`{"limit":20}`)))
	var respDefault struct {
		Success bool `json:"success"`
		Data    struct {
			TotalChecked  int  `json:"total_checked"`
			Probed        int  `json:"probed"`
			Failed        int  `json:"failed"`
			IncludeFailed bool `json:"include_failed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrDefault.Body.Bytes(), &respDefault); err != nil {
		t.Fatalf("解析默认 backfill 响应失败: %v", err)
	}
	if !respDefault.Success || respDefault.Data.TotalChecked != 1 || respDefault.Data.Probed != 1 || respDefault.Data.IncludeFailed {
		t.Fatalf("include_failed=false 应仅探测 1 条 pending 记录，实际=%+v", respDefault)
	}
	if cdnHits.Load() != 1 {
		t.Fatalf("默认模式应仅请求远端 1 次，实际=%d", cdnHits.Load())
	}

	// 确认 failed 记录尚未被处理
	stillFailed, _ := database.GetStrmMediaInfo(ctx, "u115", strm.MediaKeyForRecord(failedRec))
	if stillFailed == nil || stillFailed.ProbeStatus != "failed" {
		t.Fatalf("默认模式不应改变 failed 记录状态，实际=%+v", stillFailed)
	}

	// 2. 显式传入 include_failed=true：纳入 failed 记录重新探测并刷新为 ready
	rrRetry := httptest.NewRecorder()
	srv.handleCloudStrmMediaInfoBackfill(rrRetry, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/mediainfo/backfill", bytes.NewBufferString(`{"limit":20,"include_failed":true}`)))
	var respRetry struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			TotalChecked  int  `json:"total_checked"`
			Probed        int  `json:"probed"`
			Failed        int  `json:"failed"`
			IncludeFailed bool `json:"include_failed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrRetry.Body.Bytes(), &respRetry); err != nil {
		t.Fatalf("解析 include_failed=true 响应失败: %v", err)
	}
	if !respRetry.Success || respRetry.Data.TotalChecked != 1 || respRetry.Data.Probed != 1 || !respRetry.Data.IncludeFailed {
		t.Fatalf("include_failed=true 应重探 1 条 failed 记录并成功，实际=%+v", respRetry)
	}
	if !strings.Contains(respRetry.Message, "含重试失败") {
		t.Fatalf("include_failed=true 提示应明确标注重试失败，实际=%q", respRetry.Message)
	}
	recovered, _ := database.GetStrmMediaInfo(ctx, "u115", strm.MediaKeyForRecord(failedRec))
	if recovered == nil || recovered.ProbeStatus != "ready" || recovered.LastError != "" {
		t.Fatalf("include_failed=true 重探成功后应变为 ready 且清空 last_error，实际=%+v", recovered)
	}
}
