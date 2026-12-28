package pluginsdk

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPhase2PermissionsAndConfirmToken(t *testing.T) {
	if !IsValidPermission(PermStorageDelete) {
		t.Fatalf("期望 %s 为合法权限", PermStorageDelete)
	}
	if !IsValidPermission(PermTransferWrite) {
		t.Fatalf("期望 %s 为合法权限", PermTransferWrite)
	}
	delInfo := DescribePermission(PermStorageDelete)
	if !delInfo.HighRisk || delInfo.RiskLevel != RiskLevelHigh {
		t.Fatalf("storage:delete 必须标注为高危权限: %+v", delInfo)
	}
	tfInfo := DescribePermission(PermTransferWrite)
	if !tfInfo.HighRisk || tfInfo.RiskLevel != RiskLevelHigh {
		t.Fatalf("transfer:write 必须标注为高危权限: %+v", tfInfo)
	}

	// storage:delete 与 storage:write 严格独立
	m := Manifest{
		APIVersion:  CurrentAPIVersion,
		Runtime:     RuntimeBinary,
		ID:          "SamplePlugin",
		Version:     "1.0.0",
		Binary:      "bin/plugin",
		Permissions: []string{PermStorageWrite},
	}
	m.Normalize()
	if err := m.Validate(); err != nil {
		t.Fatalf("合法 manifest 校验失败: %v", err)
	}
	if m.HasPermission(PermStorageDelete) {
		t.Fatal("storage:write 严禁隐式包含 storage:delete")
	}

	// ConfirmToken 确定性、存储别名归一化与不同路径隔离
	t1 := BuildStorageDeleteConfirmToken("local", "/media/tv/ShowA")
	t2 := BuildStorageDeleteConfirmToken("", "/media/tv/ShowA/")
	t3 := BuildStorageDeleteConfirmToken("local", "/media/tv/ShowB")
	if t1 == "" || t1 != t2 {
		t.Fatalf("同存储同路径 confirm_token 应一致: t1=%q t2=%q", t1, t2)
	}
	if t1 == t3 {
		t.Fatalf("不同路径 confirm_token 不应碰撞: %q", t1)
	}
	if BuildStorageDeleteConfirmToken("115", "/cloud/tv") != BuildStorageDeleteConfirmToken("u115", "/cloud/tv") {
		t.Fatal("u115 与 115 别名应生成一致的 confirm_token")
	}
}

func TestPhase2HostClientEndpointsRoundTrip(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mp-sdk-p2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "host.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/subscribes/resolve-missing", func(w http.ResponseWriter, r *http.Request) {
		var req ResolveSubscribeMissingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(ResolveSubscribeMissingResponse{
			SubscribeID:           req.SubscribeID,
			Type:                  "电视剧",
			Season:                1,
			EffectiveTotalEpisode: 12,
			StartEpisode:          1,
			MissingEpisodes:       []int{11, 12},
			LackEpisode:           2,
		})
	})
	mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "bad method", http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(CreateSubscribeResponse{
			Success:     true,
			SubscribeID: 88,
			Subscribe:   &SubscribeItem{ID: 88, Name: "Test Show", Type: "电视剧"},
		})
	})
	mux.HandleFunc("/host/v1/subscribes/88", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(SubscribeItem{ID: 88, Name: "Test Show", Type: "电视剧", BestVersionSatisfied: true})
		case http.MethodPut:
			_ = json.NewEncoder(w).Encode(UpdateSubscribeResponse{Success: true, Subscribe: &SubscribeItem{ID: 88, Name: "Test Show", State: "S"}})
		default:
			http.Error(w, "bad method", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/host/v1/subscribes/88/force-search", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(ForceSearchSubscribeResponse{Success: true, SubscribeID: 88, Status: "queued"})
	})
	mux.HandleFunc("/host/v1/subscribes/88/decisions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(SubscribeDecisionsResponse{
			SubscribeID: 88,
			Rounds:      []SubscribeDecisionRound{{RoundID: "r1", Trigger: "force", TotalFound: 2}},
		})
	})
	mux.HandleFunc("/host/v1/subscribes/88/candidate-evidence", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(SubscribeCandidateEvidenceResponse{
			SubscribeID: 88,
			Total:       1,
			Items:       []SubscribeCandidateEvidenceItem{{Title: "Test.Show.S01E12.1080p", SiteName: "ExampleSite", Episodes: []int{12}}},
		})
	})
	mux.HandleFunc("/host/v1/subscribes/history", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") != "电视剧" || r.URL.Query().Get("page") != "2" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(SubscribeHistoryPage{
			Items: []SubscribeHistoryItem{{ID: 1, Name: "Finished Show", Type: "电视剧"}},
			Total: 1, Page: 2, Count: 10,
		})
	})
	mux.HandleFunc("/host/v1/subscribes/default-tv-config", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(DefaultTVSubscribeConfigResponse{Found: true, Config: map[string]any{"quality": "1080p"}})
	})
	mux.HandleFunc("/host/v1/download/history", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("subscribe_id") != "88" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(DownloadHistoryPage{
			Items: []DownloadHistoryItem{
				{
					ID:           5,
					Title:        "Test Show",
					DownloadHash: "abc123",
					EpisodeGroup: "grp-88",
					Note: map[string]any{
						"source":        "Subscribe|88",
						"episode_group": "grp-88",
					},
				},
				{
					ID:           6,
					Title:        "Test Show Without Note",
					DownloadHash: "def456",
				},
			},
			Total: 2, Page: 1, Count: 20,
		})
	})
	mux.HandleFunc("/host/v1/transfer/history", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("subscribe_id") != "88" || r.URL.Query().Get("status") != "true" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(TransferHistoryPage{
			Items: []TransferHistoryEntry{{ID: 9, Title: "Test Show", Status: true}},
			Total: 1, Page: 1, Count: 20,
		})
	})
	mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{
			Features: []string{
				HostFeatureTransferHistoryDelete,
				HostFeatureTransferHistoryDeleteGuard,
			},
		})
	})
	mux.HandleFunc("/host/v1/transfer/history/delete", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(DeleteTransferHistoryResponse{Success: true, ID: 9, RecordDeleted: true, SrcDeleted: true, EventEmitted: true})
	})
	mux.HandleFunc("/host/v1/search/last", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(LastSearchResultsResponse{
			Items: []LastSearchResultItem{{Title: "Test.Show.S01E01.1080p", SiteName: "ExampleSite"}},
			Total: 1,
		})
	})
	mux.HandleFunc("/host/v1/storage/delete-file", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(StorageDeleteResponse{Success: true, Deleted: true, Storage: "local", Path: "/media/a.mkv"})
	})
	mux.HandleFunc("/host/v1/storage/delete-dir", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(StorageDeleteResponse{Success: true, Deleted: true, Storage: "local", Path: "/media/show"})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := NewHostClient(sockPath, "test-token")
	ctx := context.Background()

	if res, err := cli.ResolveSubscribeMissing(ctx, ResolveSubscribeMissingRequest{SubscribeID: 88}); err != nil || res.LackEpisode != 2 {
		t.Fatalf("ResolveSubscribeMissing 失败: res=%+v err=%v", res, err)
	}
	if res, err := cli.CreateSubscribe(ctx, CreateSubscribeRequest{Title: "Test Show", Type: "电视剧"}); err != nil || res.SubscribeID != 88 {
		t.Fatalf("CreateSubscribe 失败: res=%+v err=%v", res, err)
	}
	if sub, err := cli.GetSubscribe(ctx, 88); err != nil || !sub.BestVersionSatisfied {
		t.Fatalf("GetSubscribe 失败: sub=%+v err=%v", sub, err)
	}
	stateS := "S"
	if upd, err := cli.UpdateSubscribe(ctx, UpdateSubscribeRequest{ID: 88, State: &stateS}); err != nil || upd.Subscribe == nil || upd.Subscribe.State != "S" {
		t.Fatalf("UpdateSubscribe 失败: upd=%+v err=%v", upd, err)
	}
	if fs, err := cli.ForceSearchSubscribe(ctx, 88); err != nil || fs.Status != "queued" {
		t.Fatalf("ForceSearchSubscribe 失败: fs=%+v err=%v", fs, err)
	}
	if dec, err := cli.GetSubscribeDecisions(ctx, 88); err != nil || len(dec.Rounds) != 1 {
		t.Fatalf("GetSubscribeDecisions 失败: dec=%+v err=%v", dec, err)
	}
	if ev, err := cli.ListSubscribeCandidateEvidence(ctx, 88); err != nil || len(ev.Items) != 1 {
		t.Fatalf("ListSubscribeCandidateEvidence 失败: ev=%+v err=%v", ev, err)
	}
	if hist, err := cli.ListSubscribeHistoryPage(ctx, ListSubscribeHistoryRequest{Type: "电视剧", Page: 2, Count: 10}); err != nil || len(hist.Items) != 1 {
		t.Fatalf("ListSubscribeHistoryPage 失败: hist=%+v err=%v", hist, err)
	}
	if cfg, err := cli.GetDefaultTVSubscribeConfig(ctx); err != nil || !cfg.Found {
		t.Fatalf("GetDefaultTVSubscribeConfig 失败: cfg=%+v err=%v", cfg, err)
	}
	if dlh, err := cli.ListDownloadHistory(ctx, ListDownloadHistoryRequest{SubscribeID: 88}); err != nil || len(dlh.Items) != 2 {
		t.Fatalf("ListDownloadHistory 失败: dlh=%+v err=%v", dlh, err)
	} else {
		if dlh.Items[0].EpisodeGroup != "grp-88" || dlh.Items[0].Note["source"] != "Subscribe|88" || dlh.Items[0].Note["episode_group"] != "grp-88" {
			t.Fatalf("ListDownloadHistory 解码 episode_group/note 异常: %+v", dlh.Items[0])
		}
		if dlh.Items[1].EpisodeGroup != "" || dlh.Items[1].Note != nil {
			t.Fatalf("ListDownloadHistory 空 episode_group/note 解码异常: %+v", dlh.Items[1])
		}
	}
	stTrue := true
	if tfh, err := cli.ListTransferHistory(ctx, ListTransferHistoryRequest{SubscribeID: 88, Status: &stTrue}); err != nil || len(tfh.Items) != 1 {
		t.Fatalf("ListTransferHistory 失败: tfh=%+v err=%v", tfh, err)
	}
	if delTF, err := cli.DeleteTransferHistory(ctx, DeleteTransferHistoryRequest{ID: 9, DeleteSrc: true}); err != nil || !delTF.EventEmitted {
		t.Fatalf("DeleteTransferHistory 失败: delTF=%+v err=%v", delTF, err)
	}
	if ls, err := cli.GetLastSearchResults(ctx); err != nil || len(ls.Items) != 1 {
		t.Fatalf("GetLastSearchResults 失败: ls=%+v err=%v", ls, err)
	}
	if df, err := cli.DeleteStorageFile(ctx, DeleteStorageFileRequest{Storage: "local", Path: "/media/a.mkv"}); err != nil || !df.Deleted {
		t.Fatalf("DeleteStorageFile 失败: df=%+v err=%v", df, err)
	}
	if dd, err := cli.DeleteStorageDirectory(ctx, DeleteStorageDirectoryRequest{
		Storage:      "local",
		Path:         "/media/show",
		Recursive:    true,
		ConfirmToken: BuildStorageDeleteConfirmToken("local", "/media/show"),
	}); err != nil || !dd.Deleted {
		t.Fatalf("DeleteStorageDirectory 失败: dd=%+v err=%v", dd, err)
	}
	// 无效 ID 校验
	if _, err := cli.GetSubscribe(ctx, 0); err == nil || !strings.Contains(err.Error(), "正整数") {
		t.Fatalf("期望 GetSubscribe(0) 参数报错，实际: %v", err)
	}
}
