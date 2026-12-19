package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudStrmRecordsFilterAndPickCodeIsolation(t *testing.T) {
	srv, _, database, cleanup := newTestServer(t)
	defer cleanup()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	const relUpgrade = "Anime/Show/S01E01.mkv"

	// 1. 失败记录（旋风管家同构场景）
	failedRec := &domain.StrmRecord{
		StrmPath:     "/strm/Anime/Hayate/S02E03.strm",
		MediaRelPath: "Anime/Hayate/S02E03.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_hayate_failed",
		CloudPath:    "/media/Anime/Hayate/S02E03.mkv",
		FileSize:     595265947,
	}
	if err := database.UpsertStrmRecord(ctx, failedRec); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_hayate_failed",
		MediaRelPath: failedRec.MediaRelPath,
		PickCode:     failedRec.PickCode,
		FileSize:     failedRec.FileSize,
		ProbedSource: "cloud_head",
		ProbeStatus:  "failed",
		LastError:    "云端实际文件为空（0 字节，元数据仍为 567.7 MB，可能已损坏或被网盘屏蔽）",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. 洗版场景：同一 media_rel_path 先存在旧 pick_code 的 failed 缓存，再写入新 pick_code 的 pending 记录
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_old_bad",
		MediaRelPath: relUpgrade,
		PickCode:     "pc_old_bad",
		ProbedSource: "cloud_head",
		ProbeStatus:  "failed",
		LastError:    "旧版损坏",
	}); err != nil {
		t.Fatal(err)
	}
	newRec := &domain.StrmRecord{
		StrmPath:     "/strm/" + relUpgrade + ".strm",
		MediaRelPath: relUpgrade,
		StorageSlug:  "u115",
		PickCode:     "pc_new_pending",
		CloudPath:    "/media/" + relUpgrade,
		FileSize:     102400,
	}
	if err := database.UpsertStrmRecord(ctx, newRec); err != nil {
		t.Fatal(err)
	}

	type recordItem struct {
		PickCode        string `json:"pick_code"`
		MediaInfoStatus string `json:"mediainfo_status"`
		MediaInfoError  string `json:"mediainfo_error"`
	}
	fetch := func(status string) []recordItem {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/cloud/strm/records?status="+status, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-KEY", "integration_global_api_token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%s 返回 HTTP %d", status, resp.StatusCode)
		}
		var payload struct {
			Success bool         `json:"success"`
			Items   []recordItem `json:"items"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		return payload.Items
	}

	// 待探测 Tab 只应包含洗版后的新 pending 记录，不应出现 failed 记录，且不应串入旧版 failed 报错
	pendingItems := fetch("pending")
	if len(pendingItems) != 1 {
		t.Fatalf("pending Tab 期望仅 1 条，实际=%+v", pendingItems)
	}
	if pendingItems[0].PickCode != "pc_new_pending" || pendingItems[0].MediaInfoStatus != "pending" || pendingItems[0].MediaInfoError != "" {
		t.Fatalf("pending Tab 新记录不应串入旧版状态或报错，实际=%+v", pendingItems[0])
	}

	// 异常 Tab 应包含 failed 记录及报错详情
	failedItems := fetch("failed")
	if len(failedItems) != 1 || failedItems[0].PickCode != "pc_hayate_failed" || failedItems[0].MediaInfoStatus != "failed" {
		t.Fatalf("failed Tab 期望仅返回 pc_hayate_failed，实际=%+v", failedItems)
	}
}
