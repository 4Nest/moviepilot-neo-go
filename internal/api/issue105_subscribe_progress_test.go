package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type issue105MockLibraryChecker struct {
	presence chain.LibraryPresence
}

func (m *issue105MockLibraryChecker) CheckLibraryPresence(_ context.Context, _ *chain.SubscribeRecord) (chain.LibraryPresence, error) {
	return m.presence, nil
}

func TestIssue105SubscribeClearAndRecomputeProgress(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue105_test_secret_key_01234567",
		ResourceSecretKey:                "issue105_test_res_secret_01234567",
		APIToken:                         "issue105_api_token_0123456789",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := config.NewManager(boot, database)
	bus := eventbus.New(64)
	logs, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close(ctx)
	authSvc := auth.NewService(boot, database, logs, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo: subRepo,
		LibraryChecker: &issue105MockLibraryChecker{
			presence: chain.LibraryPresence{
				SeasonEpisodes: map[int][]int{1: {1}},
			},
		},
	})
	srv := api.NewServer(api.Dependencies{
		Config:         cfg,
		DB:             database,
		Bus:            bus,
		Logs:           logs,
		Auth:           authSvc,
		FilterEngine:   filter.NewEngine(nil),
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwtToken := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 准备本地媒体库文件：E02 存在，E03 已删
	ep2Path := filepath.Join(tmp, "media", "Example.Show.S01E02.mkv")
	if err := os.MkdirAll(filepath.Dir(ep2Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2Path, []byte("ep2"), 0o644); err != nil {
		t.Fatal(err)
	}
	ep3DeletedPath := filepath.Join(tmp, "media", "Example.Show.S01E03.deleted.mkv")

	if _, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Example Show', 88001, 'S01', 'E02', ?, '2026-12-01 10:00:00')`,
		"/downloads/ep2.mkv", ep2Path, true); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', 'Example Show', 88001, 'S01', 'E03', ?, '2026-12-01 10:05:00')`,
		"/downloads/ep3.mkv", ep3DeletedPath, true); err != nil {
		t.Fatal(err)
	}
	// 残缺记录：dest_storage='local' 且 dest=''，绝不能计为已完成集数
	if _, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES (?, 'local', '', 'local', 'copy', '电视剧', 'Example Show', 88001, 'S01', 'E04', ?, '2026-12-01 10:10:00')`,
		"/downloads/ep4.mkv", true); err != nil {
		t.Fatal(err)
	}

	sub := &chain.SubscribeRecord{
		Name:              "Example Show",
		Type:              domain.MediaTypeTV,
		TMDBID:            88001,
		Season:            1,
		TotalEpisode:      18,
		LackEpisode:       16,
		CompletedEpisodes: []int{1, 2},
		State:             chain.SubscribeStateRunning,
	}
	subID, err := subChain.AddSubscribe(ctx, sub, true, false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 清空进度
	respClear, bodyClear := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subID, 10)+"/clear-progress", jwtToken, nil)
	if respClear.StatusCode != http.StatusOK {
		t.Fatalf("clear-progress status=%d body=%s", respClear.StatusCode, string(bodyClear))
	}
	afterClear, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || afterClear == nil {
		t.Fatalf("GetSubscribe(%d) failed: afterClear=%v err=%v bodyClear=%s", subID, afterClear, err, string(bodyClear))
	}
	if afterClear.LackEpisode != 18 || len(afterClear.CompletedEpisodes) != 0 {
		t.Fatalf("clear-progress 后期望 lack=18 completed=0，实际 lack=%d completed=%v", afterClear.LackEpisode, afterClear.CompletedEpisodes)
	}

	// 2. 重算进度：应从 LibraryChecker (E01) + 有效整理历史 (E02) 恢复，排除已删文件的 E03
	respRec, bodyRec := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(subID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec.StatusCode != http.StatusOK {
		t.Fatalf("recompute-progress status=%d body=%s", respRec.StatusCode, string(bodyRec))
	}
	var recOut struct {
		Success bool `json:"success"`
		Data    struct {
			LackEpisode       int   `json:"lack_episode"`
			CompletedEpisodes []int `json:"completed_episodes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyRec, &recOut); err != nil {
		t.Fatalf("decode recompute resp: %v", err)
	}
	if !recOut.Success || recOut.Data.LackEpisode != 16 || len(recOut.Data.CompletedEpisodes) != 2 {
		t.Fatalf("recompute-progress 期望恢复 2 集 (lack=16)，实际=%s", string(bodyRec))
	}
}
