package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type apiMockCloudLinkResolver struct {
	mu       sync.Mutex
	storages []string
	url      string
}

func (m *apiMockCloudLinkResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	m.mu.Lock()
	m.storages = append(m.storages, req.StorageSlug)
	m.mu.Unlock()
	return &domain.CloudDirectLink{
		URL:       m.url,
		FileSize:  1024,
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (m *apiMockCloudLinkResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := m.ResolveDirectLink(ctx, req)
	return err
}

func (m *apiMockCloudLinkResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

// TestSTRM02_BackfillEndpointFiltersAvailableStorages 验证 STRM-02：
// POST /api/v1/cloud/strm/mediainfo/backfill 过滤可用存储，跳过未登录/不可用 u115，不饿死健康 u139。
func TestSTRM02_BackfillEndpointFiltersAvailableStorages(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "api_backfill_filter.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open DB 失败: %v", err)
	}
	defer database.Close()

	// 先写入 3 条较早的 u139 记录，再写入 25 条更新的 u115 记录（若不过滤，limit=20 会全被 u115 占满饿死 u139）
	for i := 1; i <= 3; i++ {
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     fmt.Sprintf("/strm/u139/m%d.strm", i),
			MediaRelPath: fmt.Sprintf("Movies/U139/m%d.mp4", i),
			StorageSlug:  "u139",
			RemoteFileID: fmt.Sprintf("fid139_%d", i),
			CloudPath:    fmt.Sprintf("/media/u139/m%d.mp4", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(15 * time.Millisecond)
	for i := 1; i <= 25; i++ {
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     fmt.Sprintf("/strm/u115/m%d.strm", i),
			MediaRelPath: fmt.Sprintf("Movies/U115/m%d.mp4", i),
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid115_%d", i),
			PickCode:     fmt.Sprintf("pc115_%d", i),
			CloudPath:    fmt.Sprintf("/media/u115/m%d.mp4", i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	mp4Head := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'a', 'v', 'c', '1'}
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mp4Head)
	}))
	defer cdnSrv.Close()

	resolver := &apiMockCloudLinkResolver{url: cdnSrv.URL}
	prober := &strm.MediaInfoProber{
		Store:          database,
		CloudResolver:  resolver,
		HTTPClient:     cdnSrv.Client(),
		CloudHeadBytes: 1024,
	}

	// Cloud115 未登录（不可用），Cloud139 已配置 Authorization（可用）
	c115 := cloud115.NewClient(cloud115.Config{})
	c139 := cloud139.NewClient(cloud139.Config{})
	c139.SyncCredential(cloud139.Credential{Authorization: "Basic dGVzdDp0ZXN0"})

	srv := &Server{
		deps: Dependencies{
			DB:         database,
			StrmProber: prober,
			Cloud115:   c115,
			Cloud139:   c139,
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/mediainfo/backfill", bytes.NewBufferString(`{"limit":20}`))
	rr := httptest.NewRecorder()
	srv.handleCloudStrmMediaInfoBackfill(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("期望 200 OK，实际=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			TotalChecked int `json:"total_checked"`
			Probed       int `json:"probed"`
			Failed       int `json:"failed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v body=%s", err, rr.Body.String())
	}
	if !resp.Success || resp.Data.TotalChecked != 3 || resp.Data.Probed != 3 || resp.Data.Failed != 0 {
		t.Fatalf("应仅探测 3 条健康 u139 记录且全部成功，实际=%+v", resp)
	}
	for _, s := range resolver.storages {
		if s != "u139" {
			t.Fatalf("未登录的 u115 不应被调用探测，实际调用列表=%v", resolver.storages)
		}
	}

	// 双云盘均未登录时应直接安全跳过（0 次探测）
	srvNone := &Server{
		deps: Dependencies{
			DB:         database,
			StrmProber: prober,
			Cloud115:   cloud115.NewClient(cloud115.Config{}),
			Cloud139:   cloud139.NewClient(cloud139.Config{}),
		},
	}
	rrNone := httptest.NewRecorder()
	srvNone.handleCloudStrmMediaInfoBackfill(rrNone, httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/mediainfo/backfill", bytes.NewBufferString(`{"limit":20}`)))
	if rrNone.Code != http.StatusOK {
		t.Fatalf("无可用云盘时应返回 200 安全跳过，实际=%d", rrNone.Code)
	}
	var respNone struct {
		Success bool `json:"success"`
		Data    struct {
			TotalChecked int `json:"total_checked"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rrNone.Body.Bytes(), &respNone)
	if !respNone.Success || respNone.Data.TotalChecked != 0 {
		t.Fatalf("无可用云盘时应跳过且 total_checked=0，实际=%+v", respNone)
	}
}

// TestR404_DBCloudTreeStore_GetByPathTrailingSlashCompat 验证 R4-04 (adapters.go 侧)：
// dbCloudTreeStore.GetByPath 兼容 cloud_file_cache 目录带尾斜杠与无尾斜杠双向兜底查询。
func TestR404_DBCloudTreeStore_GetByPathTrailingSlashCompat(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cloud_tree_trailing_slash.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open DB 失败: %v", err)
	}
	defer database.Close()

	store := NewDBCloudTreeStore(database)
	// 1. 写入带尾斜杠的目录节点（标准 cloud_file_cache 目录写入契约）
	if err := store.UpsertNode(ctx, cloud115.CloudTreeNode{
		StorageSlug:  "u115",
		RemoteFileID: "cid_movies",
		ParentCID:    "0",
		CloudPath:    "/media/Movies/",
		IsDir:        true,
	}); err != nil {
		t.Fatalf("UpsertNode 目录失败: %v", err)
	}
	// 2. 写入不带尾斜杠的历史目录/文件节点
	if err := store.UpsertNode(ctx, cloud115.CloudTreeNode{
		StorageSlug:  "u115",
		RemoteFileID: "cid_legacy",
		ParentCID:    "0",
		CloudPath:    "/media/LegacyDir",
		IsDir:        true,
	}); err != nil {
		t.Fatalf("UpsertNode 旧目录失败: %v", err)
	}

	// 不带尾 '/' 查带尾 '/' 目录节点 -> 必须命中
	for _, q := range []string{"/media/Movies", "/media/Movies/", "/media//Movies", `\media\Movies`} {
		got, err := store.GetByPath(ctx, "u115", q)
		if err != nil || got == nil || got.RemoteFileID != "cid_movies" {
			t.Fatalf("GetByPath(%q) 应命中 cid_movies，实际 got=%+v err=%v", q, got, err)
		}
	}

	// 带尾 '/' 查不带尾 '/' 节点 -> 必须兜底命中
	for _, q := range []string{"/media/LegacyDir/", "/media/LegacyDir"} {
		got, err := store.GetByPath(ctx, "u115", q)
		if err != nil || got == nil || got.RemoteFileID != "cid_legacy" {
			t.Fatalf("GetByPath(%q) 应命中 cid_legacy，实际 got=%+v err=%v", q, got, err)
		}
	}
}
