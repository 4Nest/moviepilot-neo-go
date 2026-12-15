package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestCollectUpgradeReplaceOldTargetsMultiCloudIsolation 验证多云（u115 vs u139）洗版替旧快照收集：
// 1. 单版本分支按每条历史的真实存储域隔离 u115/u139（跨云同路径不误跳过），并识别 BDMV 目录 IsDir=true；
// 2. 多版本分支保留 strm_record.storage_slug，不把旧云存储覆盖为新目录规则的 DestStorage。
func TestCollectUpgradeReplaceOldTargetsMultiCloudIsolation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "wiring_multicloud.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/media",
		StrmRoot:  filepath.Join(tmpDir, "strm"),
	}
	tc := chain.NewTransferChain(chain.TransferChainDeps{Projector: proj})
	defer tc.Close()
	deps := transferJobDeps{
		DB:            database,
		TransferChain: tc,
	}

	// 1. 单版本场景：同一剧集有两条跨云历史（u115 同路径普通文件 + u139 异路径 BDMV 原盘）
	singleSub := &chain.SubscribeRecord{
		ID:                  11,
		Name:                "多云洗版测试",
		Year:                "2025",
		Type:                domain.MediaTypeTV,
		TMDBID:              778899,
		Season:              1,
		State:               chain.SubscribeStateRunning,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
	}

	sameCloudPath := "/media/电视剧/多云洗版测试 (2025)/Season 01/Show - S01E01.mkv"
	bdmvCloudPath := "/media/电视剧/多云洗版测试 (2025)/Season 01/Show - S01E01.BDMV"
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem, mode, type, title, year, tmdbid, seasons, episodes, status, date
		) VALUES (?, 'local', ?, 'u115', ?, 'upload_115', ?, '多云洗版测试', '2025', 778899, 'S01', 'E01', 1, '2026-12-15 10:00:00')`,
		"/dl/old_u115.mkv", sameCloudPath, `{"fileid":"u115_same_path_fid","type":"file"}`, string(domain.MediaTypeTV),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem, mode, type, title, year, tmdbid, seasons, episodes, status, date
		) VALUES (?, 'local', ?, 'u139', ?, 'bluray_upload', ?, '多云洗版测试', '2025', 778899, 'S01', 'E01', 1, '2026-12-15 10:01:00')`,
		"/dl/old_u139_bdmv", bdmvCloudPath, `{"file_id":"u139_bdmv_fid","is_dir":true}`, string(domain.MediaTypeTV),
	); err != nil {
		t.Fatal(err)
	}

	rel, err := domain.NewMediaRelPath("电视剧/多云洗版测试 (2025)/Season 01/Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	snaps := collectUpgradeReplaceOldTargets(
		ctx,
		deps,
		singleSub,
		&domain.MediaInfo{Title: "多云洗版测试", Type: domain.MediaTypeTV, TMDBID: 778899},
		&domain.ParsedMedia{BeginSeason: intPtr(1), BeginEpisode: intPtr(1)},
		resolvedDirectoryPolicy{DestStorage: "u139", DestRoot: "/media", Mode: chain.TransferModeLocalUpload115},
		rel,
		"/dl/new_u139.mkv",
		1,
		[]int{1},
		"",
		1,
		false,
		false,
		false,
		false,
	)
	if len(snaps) != 2 {
		t.Fatalf("新目标在 u139 时应同时收集到 u115 同路径旧目标与 u139 异路径旧原盘，实际=%+v", snaps)
	}

	var gotU115, gotU139Dir *chain.ReplacedTargetSnapshot
	for i := range snaps {
		switch snaps[i].RemoteFileID {
		case "u115_same_path_fid":
			gotU115 = &snaps[i]
		case "u139_bdmv_fid":
			gotU139Dir = &snaps[i]
		}
	}
	if gotU115 == nil || gotU115.DestStorage != "u115" {
		t.Fatalf("跨云同路径 u115 旧快照缺失或存储域错误: %+v", snaps)
	}
	if gotU139Dir == nil || gotU139Dir.DestStorage != "u139" || !gotU139Dir.IsDir {
		t.Fatalf("u139 旧原盘快照应保留 storage=u139 且 IsDir=true: %+v", snaps)
	}

	// 2. 多版本场景：旧 STRM 记录在 u115，新目标迁移至 u139，验证旧快照保留 u115 而非错标为 u139
	oldMultiRel := "电视剧/多云洗版测试 (2025)/Season 01/Show - S01E02.1080p.mkv"
	oldMultiCloud := "/media/" + oldMultiRel
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      filepath.Join(tmpDir, "strm", "Show - S01E02.1080p.strm"),
		MediaRelPath:  oldMultiRel,
		StorageSlug:   "u115",
		RemoteFileID:  "u115_multi_old_fid",
		PickCode:      "pc_multi_old",
		CloudPath:     oldMultiCloud,
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	multiSub := &chain.SubscribeRecord{
		ID:                  12,
		Name:                "多云洗版测试",
		Year:                "2025",
		Type:                domain.MediaTypeTV,
		TMDBID:              778899,
		Season:              1,
		State:               chain.SubscribeStateRunning,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
		VersionRules: []chain.VersionRule{
			{VersionID: "v_hdr", Name: "4K HDR"},
			{VersionID: "v_sdr", Name: "1080p SDR"},
		},
		VersionProgress: map[string]chain.VersionProgress{
			"v_hdr": {
				ExistingRelPaths: map[int]string{2: oldMultiRel},
			},
		},
	}
	newMultiRel, err := domain.NewMediaRelPath("电视剧/多云洗版测试 (2025)/Season 01/Show - S01E02.2160p.mkv")
	if err != nil {
		t.Fatal(err)
	}
	multiSnaps := collectUpgradeReplaceOldTargets(
		ctx,
		deps,
		multiSub,
		&domain.MediaInfo{Title: "多云洗版测试", Type: domain.MediaTypeTV, TMDBID: 778899},
		&domain.ParsedMedia{BeginSeason: intPtr(1), BeginEpisode: intPtr(2)},
		resolvedDirectoryPolicy{DestStorage: "u139", DestRoot: "/media", Mode: chain.TransferModeLocalUpload115},
		newMultiRel,
		"/dl/new_u139_e02.mkv",
		1,
		[]int{2},
		"v_hdr",
		1,
		false,
		false,
		false,
		false,
	)
	if len(multiSnaps) != 1 || multiSnaps[0].DestStorage != "u115" || multiSnaps[0].RemoteFileID != "u115_multi_old_fid" {
		t.Fatalf("多版本跨云快照应保留 strm_record.storage_slug=u115，实际=%+v", multiSnaps)
	}
}

func intPtr(v int) *int { return &v }

// TestCloudExecAdapterRenameU139LegacyDirFallback 验证 u139 旧版个人云目录改名能正确路由/回退至 catalog 接口。
func TestCloudExecAdapterRenameU139LegacyDirFallback(t *testing.T) {
	var (
		mu          sync.Mutex
		calledPaths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calledPaths = append(calledPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/orchestration/personalCloud/catalog/v1.0/updateCatalogInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": "0000"})
		case "/orchestration/personalCloud/content/v1.0/updateContentInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "4001", "message": "content not found"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 构造旧版个人云格式 Authorization（Base64("PC:13800138000:token")）
	legacyAuth := base64.StdEncoding.EncodeToString([]byte("PC:13800138000:legacytok"))
	c139 := cloud139.NewClient(cloud139.Config{
		LegacyBaseURL: srv.URL,
		AllowAnyHost:  true,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: legacyAuth,
		Mode:          cloud139.ModePersonalOld,
		Phone:         "13800138000",
		RootID:        "00019700101000000001",
	})
	adapter := &cloudExecAdapter{c139: c139}

	if err := adapter.RenameCloudFile(context.Background(), "u139", "cat_123", "Avatar (2009) BluRay"); err != nil {
		t.Fatalf("u139 旧版个人云目录改名应成功: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calledPaths) != 1 || calledPaths[0] != "/orchestration/personalCloud/catalog/v1.0/updateCatalogInfo" {
		t.Fatalf("目录名应直接走 updateCatalogInfo，实际调用=%v", calledPaths)
	}
}
