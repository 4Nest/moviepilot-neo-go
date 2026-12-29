package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// ---------------- GY-1B 测试辅助 Fixture ----------------

type gy1bMetaGateway struct{}

func (g *gy1bMetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *gy1bMetaGateway) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	mtype := domain.MediaTypeMovie
	if parsed != nil && parsed.Type != "" && parsed.Type != domain.MediaTypeUnknown {
		mtype = parsed.Type
	}
	return &domain.MediaInfo{
		Source: "tmdb",
		TMDBID: 693134,
		Title:  "沙丘2",
		Year:   "2024",
		Type:   mtype,
	}, nil
}

func (g *gy1bMetaGateway) GetMediaDetail(_ context.Context, source, _ string, mediaType domain.MediaType) (*domain.MediaInfo, error) {
	if mediaType == "" || mediaType == domain.MediaTypeUnknown {
		mediaType = domain.MediaTypeMovie
	}
	return &domain.MediaInfo{
		Source: source,
		TMDBID: 693134,
		Title:  "沙丘2",
		Year:   "2024",
		Type:   mediaType,
	}, nil
}

func (g *gy1bMetaGateway) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (g *gy1bMetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *gy1bMetaGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type gy1bCloudNode struct {
	FileID   string
	ParentID string
	Name     string
	Size     int64
	IsDir    bool
}

type gy1bMemGuangya struct {
	mu        sync.Mutex
	rootID    string
	nodes     map[string]*gy1bCloudNode
	listPIDs  []string
	renameLog []string
	moveLog   []string
	deleteLog [][]string
}

func newGY1BMemGuangya(rootID string) *gy1bMemGuangya {
	if rootID == "" {
		rootID = "0"
	}
	return &gy1bMemGuangya{
		rootID: rootID,
		nodes: map[string]*gy1bCloudNode{
			rootID:       {FileID: rootID, Name: "/", IsDir: true},
			"dir-src":    {FileID: "dir-src", ParentID: rootID, Name: "src", IsDir: true},
			"dir-other":  {FileID: "dir-other", ParentID: rootID, Name: "other", IsDir: true},
			"dir-target": {FileID: "dir-target", ParentID: rootID, Name: "gy_target", IsDir: true},
			"dir-movies": {FileID: "dir-movies", ParentID: rootID, Name: "gy_movies", IsDir: true},
			"dir-gy":     {FileID: "dir-gy", ParentID: rootID, Name: "gy", IsDir: true},
			"fid-A":      {FileID: "fid-A", ParentID: "dir-src", Name: "A.2026.mkv", Size: 2048},
			"fid-C":      {FileID: "fid-C", ParentID: "dir-src", Name: "C.2026.mkv", Size: 4096},
			"fid-B":      {FileID: "fid-B", ParentID: "dir-other", Name: "Unrelated.Personal.mkv", Size: 9999},
			"fid-old":    {FileID: "fid-old", ParentID: "dir-movies", Name: "Interstellar (2014).mkv", Size: 5000},
			"fid-gy-999": {FileID: "fid-gy-999", ParentID: "dir-gy", Name: "Movie.mkv", Size: 1024},
		},
	}
}

func (c *gy1bMemGuangya) nodePathLocked(n *gy1bCloudNode) string {
	if n.ParentID == "" || n.ParentID == c.rootID {
		return "/" + n.Name
	}
	p := c.nodes[n.ParentID]
	if p == nil {
		return "/" + n.Name
	}
	return path.Join(c.nodePathLocked(p), n.Name)
}

func (c *gy1bMemGuangya) findByPath(p string) *gy1bCloudNode {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nodes {
		if n.FileID != c.rootID && c.nodePathLocked(n) == p {
			cp := *n
			return &cp
		}
	}
	return nil
}

func (c *gy1bMemGuangya) snapshotLogs() (listPIDs, renames, moves []string, deletes [][]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	listPIDs = append([]string(nil), c.listPIDs...)
	renames = append([]string(nil), c.renameLog...)
	moves = append([]string(nil), c.moveLog...)
	for _, d := range c.deleteLog {
		deletes = append(deletes, append([]string(nil), d...))
	}
	return listPIDs, renames, moves, deletes
}

func (c *gy1bMemGuangya) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			pid, _ := body["parentId"].(string)
			c.listPIDs = append(c.listPIDs, pid)
			lookupPID := pid
			if lookupPID == "" && c.rootID == "0" {
				lookupPID = "0"
			}
			list := make([]map[string]any, 0)
			for _, n := range c.nodes {
				if n.FileID != c.rootID && n.ParentID == lookupPID {
					rt := 1
					if n.IsDir {
						rt = 2
					}
					list = append(list, map[string]any{
						"fileId": n.FileID, "parentId": n.ParentID, "fileName": n.Name,
						"fileSize": n.Size, "resType": rt,
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"total": len(list), "list": list},
			})
		case "/nd.bizuserres.s/v1/file/rename":
			var body struct {
				FileID  string `json:"fileId"`
				NewName string `json:"newName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.renameLog = append(c.renameLog, body.FileID+"->"+body.NewName)
			if n, ok := c.nodes[body.FileID]; ok {
				n.Name = body.NewName
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		case "/nd.bizuserres.s/v1/file/move_file":
			var body struct {
				FileIDs  []string `json:"fileIds"`
				ParentID string   `json:"parentId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, id := range body.FileIDs {
				c.moveLog = append(c.moveLog, id+"->"+body.ParentID)
				if n, ok := c.nodes[id]; ok {
					n.ParentID = body.ParentID
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		case "/nd.bizuserres.s/v1/file/create_dir":
			var body struct {
				ParentID string `json:"parentId"`
				DirName  string `json:"dirName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fid := "dir-auto-" + fmt.Sprint(len(c.nodes))
			c.nodes[fid] = &gy1bCloudNode{FileID: fid, ParentID: body.ParentID, Name: body.DirName, IsDir: true}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{"fileId": fid, "fileName": body.DirName},
			})
		case "/nd.bizuserres.s/v1/file/delete_file":
			var body struct {
				FileIDs []string `json:"fileIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.deleteLog = append(c.deleteLog, append([]string(nil), body.FileIDs...))
			for _, id := range body.FileIDs {
				delete(c.nodes, id)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	})
}

type gy1bChainBridge struct {
	cli *cloudguangya.Client
}

func (b *gy1bChainBridge) UploadToCloud(_ context.Context, _, _, targetCloudPath string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{RemoteFileID: "fid-uploaded", CloudPath: targetCloudPath, FileSize: 128}, nil
}

func (b *gy1bChainBridge) RenameCloudFile(ctx context.Context, _, remoteFileID, newFileName string) error {
	return b.cli.Rename(ctx, remoteFileID, newFileName)
}

func (b *gy1bChainBridge) MoveCloudFile(ctx context.Context, _, remoteFileID, targetCloudDir string) (*chain.CloudUploadResult, error) {
	dirItem, err := b.cli.EnsureFolder(ctx, targetCloudDir)
	if err != nil {
		return nil, err
	}
	if err := b.cli.Move(ctx, []string{remoteFileID}, dirItem.FileID); err != nil {
		return nil, err
	}
	return &chain.CloudUploadResult{RemoteFileID: remoteFileID}, nil
}

func (b *gy1bChainBridge) StatCloudPath(ctx context.Context, _, cloudPath string) (*chain.CloudFileStat, error) {
	it, err := b.cli.GetItemStrict(ctx, cloudPath)
	if err != nil {
		return nil, err
	}
	return &chain.CloudFileStat{RemoteFileID: it.FileID, Size: it.Size, IsDir: it.IsDir}, nil
}

func (b *gy1bChainBridge) DeleteCloudFile(ctx context.Context, _, remoteFileID, _ string, _ bool) error {
	if strings.TrimSpace(remoteFileID) == "" {
		return nil
	}
	return b.cli.Delete(ctx, []string{remoteFileID})
}

type gy1bStrmWriterRecorder struct {
	mu   sync.Mutex
	recs []*domain.StrmRecord
}

func (w *gy1bStrmWriterRecorder) WriteAtomicStrm(_ context.Context, _ string, rec *domain.StrmRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	cp := *rec
	w.recs = append(w.recs, &cp)
	return nil
}

type gy1bLocalExec struct {
	mu    sync.Mutex
	calls []string
}

func (l *gy1bLocalExec) TransferLocal(_ context.Context, src, dst string, mode chain.TransferMode) error {
	l.mu.Lock()
	l.calls = append(l.calls, string(mode)+":"+src+"->"+dst)
	l.mu.Unlock()
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func newGY1BServer(t *testing.T, gyCloud *gy1bMemGuangya, dbRules []any, withDownloader bool) (*Server, *db.DB, *gy1bStrmWriterRecorder, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "mp-config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ConfigDir:    cfgDir,
		LogDir:       filepath.Join(cfgDir, "logs"),
		DBType:       "sqlite",
		DBSQLitePath: filepath.Join(cfgDir, "gy1b.db"),
		DBWALEnable:  true,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if dbRules != nil {
		if err := database.SetConfig(ctx, "Directories", dbRules); err != nil {
			t.Fatal(err)
		}
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logMgr.Close(ctx) })
	bus := eventbus.New(16)
	t.Cleanup(func() { bus.Close() })

	var gyCli *cloudguangya.Client
	var cloudExec chain.CloudTransferExecutor
	if gyCloud != nil {
		upstream := httptest.NewServer(gyCloud.handler())
		t.Cleanup(upstream.Close)
		gyCli = cloudguangya.NewClient(cloudguangya.Config{
			AccountBaseURL: upstream.URL,
			APIBaseURL:     upstream.URL,
			HTTPClient:     upstream.Client(),
			AllowAnyHost:   true,
			RateInterval:   -1,
		})
		gyCli.SyncCredential(cloudguangya.Credential{AccessToken: "gy-tok", RootID: gyCloud.rootID})
		cloudExec = &gy1bChainBridge{cli: gyCli}
	}

	strmRoot := filepath.Join(cfgDir, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	strmRec := &gy1bStrmWriterRecorder{}
	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(engine, &gy1bMetaGateway{})

	pol := domain.DefaultCloud115UploadPolicy()
	pol.CheckInstantUpload = true
	pol.NonRapidStrategy = domain.NonRapidDelayThenUpload
	pol.DelayUploadSeconds = 30
	pol.SmallFileThresholdMB = 0

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "library"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
		LocalExec:    &gy1bLocalExec{},
		CloudExec:    cloudExec,
		StrmWriter:   strmRec,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		StrmStore:    database,
		Events:       bus,
		Logger:       logMgr.Logger(domain.ScopeTransfer),
		UploadPolicy: &pol,
		StrmPathResolverForStorage: func(_, cloudPath string, _ domain.MediaRelPath, proj domain.PathProjector) string {
			return filepath.Join(proj.StrmRoot, strings.TrimPrefix(cloudPath, "/")+".strm")
		},
		ShouldProbeLocal: func(context.Context) bool { return false },
	})
	t.Cleanup(func() { tc.Close() })

	var dl *downloader.MultiManager
	if withDownloader {
		dl = downloader.NewMultiManager(nil)
	}
	srv := NewServer(Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Bus:             bus,
		Recognizer:      engine,
		MediaChain:      mediaChain,
		TransferChain:   tc,
		Downloader:      dl,
		CloudGuangya:    gyCli,
		Cloud139:        cloud139.NewClient(cloud139.Config{}),
		DefaultStrmRoot: strmRoot,
	})
	return srv, database, strmRec, tmpDir
}

func doGY1BManualReq(t *testing.T, srv *Server, ctx context.Context, payload map[string]any) (int, map[string]any, string) {
	t.Helper()
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/transfer/manual", bytes.NewReader(b))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handleManualTransfer(rec, req)
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp, rec.Body.String()
}

// ---------------- GY-03 [P0] ----------------

func TestGY1B_GY03_HistoryDeleteGuangyaCrossCloudStrmIsolationAndProtectedSkip(t *testing.T) {
	ctx := context.Background()

	t.Run("cross_cloud_fallback_does_not_wipe_u115_strm", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, database, _, tmpDir := newGY1BServer(t, gyCloud, nil, false)
		strmRoot := filepath.Join(tmpDir, "mp-config", "strm")

		u115Cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
		defer u115Cli.Close()
		srv.deps.Cloud115 = u115Cli
		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/gy", StrmRoot: strmRoot},
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)
		srv.deps.StrmWriter = writer

		u115Strm := filepath.Join(strmRoot, "u115-live.strm")
		if err := os.WriteFile(u115Strm, []byte("http://example.invalid/redirect?pick_code=u115pc\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      u115Strm,
			CloudPath:     "/gy/Movie.mkv",
			RemoteFileID:  "fid-115-live",
			PickCode:      "u115pc",
			StorageSlug:   "u115",
			MediaRelPath:  "Movie.mkv",
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		// 光鸭整理历史（dest_fileitem 无 fid，且无 transfer_id 关联的 guangya strm_record）
		res, err := database.Exec(ctx, `
			INSERT INTO transferhistory (src, src_storage, dest, dest_storage, dest_fileitem, status, title, date)
			VALUES (?, ?, ?, ?, '{}', ?, 'Movie', '2026-12-29')`,
			"/downloads/Movie.mkv", "local", "/gy/Movie.mkv", "guangya", true)
		if err != nil {
			t.Fatal(err)
		}
		histID, _ := res.LastInsertId()

		// 1. 快照兜底绝不能跨云绑定 115 的 strm_path 或 remote_file_id
		snap, err := srv.loadTransferHistoryDestSnapshot(ctx, histID)
		if err != nil {
			t.Fatalf("loadTransferHistoryDestSnapshot failed: %v", err)
		}
		if snap.StrmPath != "" || len(snap.StrmPaths) != 0 || snap.RemoteFileID == "fid-115-live" {
			t.Fatalf("跨云兜底污染快照: snap=%+v", snap)
		}

		// 2. 执行历史联动删除：光鸭云端文件正常删、历史行正常删，115 的 .strm 与 strm_record 完好保留
		body, _ := json.Marshal(map[string]any{"id": histID, "delete_dest": true})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/history/transfer", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.handleHistoryTransferDelete(rec, req)
		var resp APIResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("光鸭历史删除应成功，实际=%s", rec.Body.String())
		}
		_, _, _, deletes := gyCloud.snapshotLogs()
		if len(deletes) != 1 || len(deletes[0]) != 1 || deletes[0][0] != "fid-gy-999" {
			t.Fatalf("期望删除光鸭目标 fid-gy-999，实际 deletes=%+v", deletes)
		}
		if _, err := os.Stat(u115Strm); err != nil {
			t.Fatalf("严禁跨云删除 115 存活 .strm 文件: %v", err)
		}
		u115Rec, err := database.GetStrmByPath(ctx, u115Strm)
		if err != nil || u115Rec == nil {
			t.Fatalf("严禁跨云删除 115 strm_record: rec=%+v err=%v", u115Rec, err)
		}
		if hist, _ := database.GetTransferHistoryByID(ctx, histID); hist != nil {
			t.Fatalf("光鸭历史记录应已删除，实际保留=%+v", hist)
		}
	})

	t.Run("guangya_alias_fallback_matches_own_strm_without_touching_u115", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, database, _, tmpDir := newGY1BServer(t, gyCloud, nil, false)
		strmRoot := filepath.Join(tmpDir, "mp-config", "strm")
		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/gy", StrmRoot: strmRoot},
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)
		srv.deps.StrmWriter = writer

		u115Strm := filepath.Join(strmRoot, "u115-keep.strm")
		gyStrm := filepath.Join(strmRoot, "gy-own.strm")
		_ = os.WriteFile(u115Strm, []byte("u115\n"), 0o644)
		_ = os.WriteFile(gyStrm, []byte("gy\n"), 0o644)

		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: u115Strm, CloudPath: "/gy/Movie.mkv", RemoteFileID: "fid-115-live",
			StorageSlug: "u115", MediaRelPath: "Movie.mkv", CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}
		// 直接写入别名 storage_slug='gy' 验证别名归一兼容性
		if _, err := database.Exec(ctx, `
			INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, cloud_path, cloud_uploaded)
			VALUES (?, 'Movie.mkv', 'gy', 'fid-gy-999', '/gy/Movie.mkv', ?)`, gyStrm, true); err != nil {
			t.Fatal(err)
		}
		res, err := database.Exec(ctx, `
			INSERT INTO transferhistory (src, src_storage, dest, dest_storage, dest_fileitem, status, title, date)
			VALUES ('/downloads/Movie.mkv', 'local', '/gy/Movie.mkv', 'guangyapan', '{}', ?, 'Movie', '2026-12-29')`, true)
		if err != nil {
			t.Fatal(err)
		}
		histID, _ := res.LastInsertId()

		body, _ := json.Marshal(map[string]any{"id": histID, "delete_dest": true})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/history/transfer", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.handleHistoryTransferDelete(rec, req)
		var resp APIResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("光鸭别名历史删除应成功，实际=%s", rec.Body.String())
		}
		if _, err := os.Stat(gyStrm); !os.IsNotExist(err) {
			t.Fatalf("应清理光鸭自身关联 .strm，stat err=%v", err)
		}
		if _, err := os.Stat(u115Strm); err != nil {
			t.Fatalf("绝不能误删同路径 115 .strm: %v", err)
		}
	})

	t.Run("protected_fid_mismatch_blocks_associated_strm_deletion", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, database, _, tmpDir := newGY1BServer(t, gyCloud, nil, false)
		strmRoot := filepath.Join(tmpDir, "mp-config", "strm")
		writer := strm.NewWriter(strm.WriterConfig{
			Projector:        domain.PathProjector{CloudRoot: "/gy", StrmRoot: strmRoot},
			AllowedStrmRoots: []string{strmRoot},
			Store:            database,
		})
		writer.SetPathGuard([]string{strmRoot}, nil, nil)
		srv.deps.StrmWriter = writer

		gyStrm := filepath.Join(strmRoot, "gy-protected.strm")
		if err := os.WriteFile(gyStrm, []byte("http://example.invalid/redirect/s/guangya/f/fid-gy-old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 历史记录里登记的旧 FID 是 fid-gy-old，但云端同路径当前已是新文件 fid-gy-999
		res, err := database.Exec(ctx, `
			INSERT INTO transferhistory (src, src_storage, dest, dest_storage, dest_fileitem, status, title, date)
			VALUES ('/downloads/Movie.mkv', 'local', '/gy/Movie.mkv', 'guangya', '{"file_id":"fid-gy-old"}', ?, 'Movie', '2026-12-29')`, true)
		if err != nil {
			t.Fatal(err)
		}
		histID, _ := res.LastInsertId()
		if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
			TransferID:    &histID,
			StrmPath:      gyStrm,
			CloudPath:     "/gy/Movie.mkv",
			RemoteFileID:  "fid-gy-old",
			StorageSlug:   "guangya",
			MediaRelPath:  "Movie.mkv",
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}

		body, _ := json.Marshal(map[string]any{"id": histID, "delete_dest": true})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/history/transfer", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.handleHistoryTransferDelete(rec, req)
		var resp APIResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Success || !strings.Contains(resp.Message, "不符") {
			t.Fatalf("FID 不符保护跳过时应返回 success=false 并提示不符，实际=%s", rec.Body.String())
		}
		_, _, _, deletes := gyCloud.snapshotLogs()
		if len(deletes) != 0 {
			t.Fatalf("FID 不符保护跳过时严禁删除云端文件，实际 deletes=%+v", deletes)
		}
		if _, err := os.Stat(gyStrm); err != nil {
			t.Fatalf("云端因 FID 不符被保护跳过时，禁止继续删除关联 .strm: %v", err)
		}
		if got, err := database.GetStrmByPath(ctx, gyStrm); err != nil || got == nil {
			t.Fatalf("云端因 FID 不符被保护跳过时，禁止删除关联 strm_record: rec=%+v err=%v", got, err)
		}
		if hist, _ := database.GetTransferHistoryByID(ctx, histID); hist == nil {
			t.Fatalf("云端保护跳过后应保留历史记录")
		}
	})
}

// ---------------- GY-32 [P1] ----------------

func TestGY1B_GY32_ManualTransferGuangyaAsyncUploadEnabled(t *testing.T) {
	// 1. 判定函数覆盖全云盘上传/秒传模式
	for _, m := range []chain.TransferMode{
		chain.TransferModeLocalUpload115,
		chain.TransferModeLocalRapid115,
		chain.TransferModeLocalUpload139,
		chain.TransferModeLocalRapid139,
		chain.TransferModeLocalUploadGuangya,
		chain.TransferModeLocalRapidGuangya,
	} {
		if !isManualCloudUploadOrRapidMode(m) {
			t.Fatalf("模式 %s 应启用 asyncUpload", m)
		}
	}
	for _, m := range []chain.TransferMode{
		chain.TransferModeLocalCopy,
		chain.TransferModeLocalMove,
		chain.TransferModeLocalLink,
		chain.TransferModeLocalSoftlink,
		chain.TransferModeCloud115Move,
	} {
		if isManualCloudUploadOrRapidMode(m) {
			t.Fatalf("模式 %s 不应启用 asyncUpload", m)
		}
	}

	// 2. 端到端通过 handleManualTransfer 验证传递给 TransferChain.Execute 的任务参数
	gyCloud := newGY1BMemGuangya("0")
	srv, _, _, tmpDir := newGY1BServer(t, gyCloud, nil, true)

	dlDir := filepath.Join(tmpDir, "downloads")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcUpload := filepath.Join(dlDir, "Dune.Part.Two.2024.upload.mkv")
	srcRapid := filepath.Join(dlDir, "Dune.Part.Two.2024.rapid.mkv")
	if err := os.WriteFile(srcUpload, []byte("gy-upload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcRapid, []byte("gy-rapid"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		observed []chain.TransferTask
	)
	obsCtx := context.WithValue(context.Background(), manualTransferTaskObserverKey{}, func(task chain.TransferTask) {
		mu.Lock()
		observed = append(observed, task)
		mu.Unlock()
	})

	// 2a. local -> guangya (move) 必须置 AsyncUpload=true 且绑定 OnAsyncComplete（删种闭环）
	code, _, raw := doGY1BManualReq(t, srv, obsCtx, map[string]any{
		"path":           srcUpload,
		"src_storage":    "local",
		"target_storage": "guangya",
		"dest_root":      "/media",
		"target_path":    "沙丘2 (2024)/沙丘2-upload.mkv",
		"transfer_type":  "move",
		"type_name":      "电影",
	})
	if code != http.StatusOK {
		t.Fatalf("manual upload guangya status=%d body=%s", code, raw)
	}

	// 2b. local -> guangya (rapid_guangya) 必须置 AsyncUpload=true
	code2, _, raw2 := doGY1BManualReq(t, srv, obsCtx, map[string]any{
		"path":           srcRapid,
		"src_storage":    "local",
		"target_storage": "guangya",
		"dest_root":      "/media",
		"target_path":    "沙丘2 (2024)/沙丘2-rapid.mkv",
		"transfer_type":  "rapid_guangya",
		"type_name":      "电影",
	})
	if code2 != http.StatusOK {
		t.Fatalf("manual rapid_guangya status=%d body=%s", code2, raw2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 2 {
		t.Fatalf("期望捕获 2 个 TransferTask，实际=%d", len(observed))
	}
	if observed[0].Mode != chain.TransferModeLocalUploadGuangya {
		t.Fatalf("任务 0 期望 Mode=upload_guangya，实际=%s", observed[0].Mode)
	}
	if !observed[0].AsyncUpload {
		t.Fatalf("任务 0 (upload_guangya) 期望 AsyncUpload=true，实际=false")
	}
	if observed[0].OnAsyncComplete == nil {
		t.Fatalf("任务 0 (move + Downloader) 期望挂接 OnAsyncComplete，实际=nil")
	}
	if observed[1].Mode != chain.TransferModeLocalRapidGuangya {
		t.Fatalf("任务 1 期望 Mode=rapid_guangya，实际=%s", observed[1].Mode)
	}
	if !observed[1].AsyncUpload {
		t.Fatalf("任务 1 (rapid_guangya) 期望 AsyncUpload=true，实际=false")
	}
}

// ---------------- GY-54 [P2] ----------------

func TestGY1B_GY54_GuangyaRootFileCompanionUsesCustomRootID(t *testing.T) {
	const customRootID = "gy_custom_root_99"
	gyCloud := &gy1bMemGuangya{
		rootID: customRootID,
		nodes: map[string]*gy1bCloudNode{
			customRootID: {FileID: customRootID, Name: "/", IsDir: true},
			"f_vid_root": {FileID: "f_vid_root", ParentID: customRootID, Name: "Dune.2024.mkv", Size: 4096},
			"f_sub_root": {FileID: "f_sub_root", ParentID: customRootID, Name: "Dune.2024.zh.ass", Size: 256},
			"d_media":    {FileID: "d_media", ParentID: customRootID, Name: "media", IsDir: true},
		},
	}
	srv, _, _, _ := newGY1BServer(t, gyCloud, nil, false)

	code, resp, raw := doGY1BManualReq(t, srv, context.Background(), map[string]any{
		"path":           "/Dune.2024.mkv",
		"src_storage":    "guangya",
		"target_storage": "guangya",
		"dest_root":      "/media",
		"type_name":      "电影",
	})
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("手动整理光鸭根目录文件应成功，status=%d body=%s", code, raw)
	}

	listPIDs, renames, moves, _ := gyCloud.snapshotLogs()
	if len(listPIDs) == 0 {
		t.Fatalf("期望调用过 get_file_list，实际为 0")
	}
	for _, pid := range listPIDs {
		if pid == "" {
			t.Fatalf("loadCloudGuangyaDirItems 严禁传空 parentId=\"\" 忽略自定义 RootID，实际 listPIDs=%v", listPIDs)
		}
	}
	subRenamedOrMoved := false
	for _, rn := range renames {
		if strings.HasPrefix(rn, "f_sub_root->") {
			subRenamedOrMoved = true
			break
		}
	}
	for _, mv := range moves {
		if strings.HasPrefix(mv, "f_sub_root->") {
			subRenamedOrMoved = true
			break
		}
	}
	if !subRenamedOrMoved {
		t.Fatalf("期望自定义根目录下的伴生字幕 f_sub_root 被收集并重命名/移动，实际 renames=%v moves=%v", renames, moves)
	}
}

// ---------------- GY-56 [P2] ----------------

func TestGY1B_GY56_ManualGuangyaFileIDPathMismatchFailClosed(t *testing.T) {
	rules := []any{
		map[string]any{
			"name": "gy-rule", "library_storage": "guangya", "library_path": "/gy_target",
			"download_path": "/src", "storage": "guangya", "transfer_type": "move",
			"overwrite_mode": "always", "scraping": false,
		},
	}

	t.Run("cross_dir_mismatched_fileid_rejected", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, _, strmRec, _ := newGY1BServer(t, gyCloud, rules, false)

		_, resp, raw := doGY1BManualReq(t, srv, context.Background(), map[string]any{
			"fileitems": []map[string]any{{
				"path":    "/src/A.2026.mkv",
				"storage": "guangya",
				"fileid":  "fid-B", // 属于 /other/Unrelated.Personal.mkv 的无关 FileID
				"size":    9999,
				"name":    "A.2026.mkv",
			}},
			"src_storage":    "guangya",
			"target_storage": "guangya",
			"target_path":    "Interstellar (2014).mkv",
			"dest_root":      "/gy_target",
			"tmdbid":         157336,
			"media_type":     "电影",
			"scrape":         false,
			"background":     false,
		})
		if ok, _ := resp["success"].(bool); ok {
			t.Fatalf("跨目录 fileid 与 path 不一致必须 Fail-Closed 拒绝，实际 body=%s", raw)
		}
		if msg, _ := resp["message"].(string); !strings.Contains(msg, "不一致") {
			t.Fatalf("错误信息应明确指出 fileid 与路径不一致，实际=%q", msg)
		}
		_, renames, moves, _ := gyCloud.snapshotLogs()
		if len(renames) != 0 || len(moves) != 0 {
			t.Fatalf("严禁误改名或移动任何云文件，实际 renames=%v moves=%v", renames, moves)
		}
		if n := gyCloud.findByPath("/other/Unrelated.Personal.mkv"); n == nil || n.FileID != "fid-B" {
			t.Fatalf("无关文件 fid-B 必须保持原样，实际=%+v", n)
		}
		if n := gyCloud.findByPath("/src/A.2026.mkv"); n == nil || n.FileID != "fid-A" {
			t.Fatalf("原文件 fid-A 必须保持原样，实际=%+v", n)
		}
		strmRec.mu.Lock()
		strmCount := len(strmRec.recs)
		strmRec.mu.Unlock()
		if strmCount != 0 {
			t.Fatalf("拒绝整理时不得生成任何 STRM，实际=%d", strmCount)
		}
	})

	t.Run("same_dir_mismatched_fileid_rejected", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, _, strmRec, _ := newGY1BServer(t, gyCloud, rules, false)

		_, resp, raw := doGY1BManualReq(t, srv, context.Background(), map[string]any{
			"fileitems": []map[string]any{{
				"path":    "/src/A.2026.mkv",
				"storage": "guangya",
				"fileid":  "fid-C", // 同目录下 C.2026.mkv 的 FileID
				"size":    4096,
				"name":    "A.2026.mkv",
			}},
			"src_storage":    "guangya",
			"target_storage": "guangya",
			"target_path":    "Interstellar (2014).mkv",
			"dest_root":      "/gy_target",
			"tmdbid":         157336,
			"media_type":     "电影",
			"scrape":         false,
			"background":     false,
		})
		if ok, _ := resp["success"].(bool); ok {
			t.Fatalf("同目录另一文件的 fileid 与 path 不一致必须 Fail-Closed 拒绝，实际 body=%s", raw)
		}
		_, renames, moves, _ := gyCloud.snapshotLogs()
		if len(renames) != 0 || len(moves) != 0 {
			t.Fatalf("严禁误改名或移动同目录无关文件 fid-C，实际 renames=%v moves=%v", renames, moves)
		}
		strmRec.mu.Lock()
		strmCount := len(strmRec.recs)
		strmRec.mu.Unlock()
		if strmCount != 0 {
			t.Fatalf("拒绝整理时不得生成任何 STRM，实际=%d", strmCount)
		}
	})

	t.Run("matching_fileid_and_path_succeeds", func(t *testing.T) {
		gyCloud := newGY1BMemGuangya("0")
		srv, _, strmRec, _ := newGY1BServer(t, gyCloud, rules, false)

		_, resp, raw := doGY1BManualReq(t, srv, context.Background(), map[string]any{
			"fileitems": []map[string]any{{
				"path":    "/src/A.2026.mkv",
				"storage": "guangya",
				"fileid":  "fid-A",
				"size":    2048,
				"name":    "A.2026.mkv",
			}},
			"src_storage":    "guangya",
			"target_storage": "guangya",
			"target_path":    "Interstellar (2014).mkv",
			"dest_root":      "/gy_target",
			"tmdbid":         157336,
			"media_type":     "电影",
			"scrape":         false,
			"background":     false,
		})
		if ok, _ := resp["success"].(bool); !ok {
			t.Fatalf("匹配的 fileid 与 path 应整理成功，实际 body=%s", raw)
		}
		if n := gyCloud.findByPath("/gy_target/Interstellar (2014).mkv"); n == nil || n.FileID != "fid-A" {
			t.Fatalf("期望 fid-A 移动至目标位置，实际=%+v", n)
		}
		strmRec.mu.Lock()
		defer strmRec.mu.Unlock()
		if len(strmRec.recs) != 1 || strmRec.recs[0].RemoteFileID != "fid-A" {
			t.Fatalf("期望生成指向 fid-A 的 STRM，实际=%+v", strmRec.recs)
		}
	})
}

// ---------------- GY-57 [P2] ----------------

func TestGY1B_GY57_ManualGuangyaDirectoryRulesIsolatedByStorage(t *testing.T) {
	ctx := context.Background()
	rules := []any{
		map[string]any{
			"name": "local-rule-same-path", "storage": "local", "library_storage": "local",
			"library_path": "/gy_movies", "download_path": "/src",
			"overwrite_mode": "never", "transfer_type": "copy", "scraping": false,
			"library_type_folder": true, "library_category_folder": false,
		},
		map[string]any{
			"name": "u115-rule-same-path", "storage": "u115", "library_storage": "u115",
			"library_path": "/gy_movies", "download_path": "/src",
			"overwrite_mode": "never", "transfer_type": "move", "scraping": false,
		},
	}

	gyCloud := newGY1BMemGuangya("0")
	srv, database, _, _ := newGY1BServer(t, gyCloud, rules, false)

	// 1. 直接核查 resolveDirectoryOverwriteMode 按 library_storage 严格隔离
	if got := srv.resolveDirectoryOverwriteMode(ctx, "guangya", "/gy_movies"); got != "" {
		t.Fatalf("guangya 不得借用 local/u115 同路径 overwrite_mode，期望空字符串，实际=%q", got)
	}
	if got := srv.resolveDirectoryOverwriteMode(ctx, "local", "/gy_movies"); got != "never" {
		t.Fatalf("local 应正常命中自身规则 overwrite_mode=never，实际=%q", got)
	}
	if got := srv.resolveDirectoryOverwriteMode(ctx, "u115", "/gy_movies"); got != "never" {
		t.Fatalf("u115 应正常命中自身规则 overwrite_mode=never，实际=%q", got)
	}

	// 2. 直接核查 resolveManualItemDirectoryExtrasForStorage 按存储严格隔离（不借用 local 的 scraping=false）
	_, gyScraping := srv.resolveManualItemDirectoryExtrasForStorage(ctx, "/src/A.2026.mkv", "guangya", domain.MediaTypeMovie, "", "guangya", "/gy_movies")
	if !gyScraping {
		t.Fatalf("guangya 无匹配规则时应保持默认 scraping=true，不得借用 local 规则 scraping=false")
	}
	_, localScraping := srv.resolveManualItemDirectoryExtrasForStorage(ctx, "/src/A.2026.mkv", "local", domain.MediaTypeMovie, "", "local", "/gy_movies")
	if localScraping {
		t.Fatalf("local 应正常命中自身规则 scraping=false")
	}

	// 3. 端到端手动整理：不传 overwrite_mode 时，光鸭目标已存在同名旧文件 fid-old，绝不被 local 的 never 静默跳过
	_, resp, raw := doGY1BManualReq(t, srv, ctx, map[string]any{
		"path":           "/src/A.2026.mkv",
		"src_storage":    "guangya",
		"target_storage": "guangya",
		"target_path":    "Interstellar (2014).mkv",
		"dest_root":      "/gy_movies",
		"tmdbid":         157336,
		"media_type":     "电影",
		"scrape":         false,
		"background":     false,
	})
	if ok, _ := resp["success"].(bool); !ok {
		t.Fatalf("光鸭手动整理应成功，实际 body=%s", raw)
	}
	data, _ := resp["data"].(map[string]any)
	if data == nil {
		t.Fatalf("期望返回单条 outcome，实际 body=%s", raw)
	}
	if skipped, _ := data["skipped"].(bool); skipped {
		t.Fatalf("光鸭整理绝不得借用 local 规则的 overwrite_mode=never 静默跳过，实际 body=%s", raw)
	}
	if status, _ := data["status"].(bool); !status {
		t.Fatalf("期望光鸭覆盖整理 status=true，实际 body=%s", raw)
	}
	if moved := gyCloud.findByPath("/gy_movies/Interstellar (2014).mkv"); moved == nil || moved.FileID != "fid-A" {
		t.Fatalf("期望 fid-A 成功覆盖至 /gy_movies/Interstellar (2014).mkv，实际=%+v", moved)
	}

	// 4. 配置真实的光鸭同存储规则（含别名 gy）后，应正确命中光鸭自身规则
	rulesWithGY := append(rules, map[string]any{
		"name": "gy-rule-same-path", "storage": "gy", "library_storage": "gy",
		"library_path": "/gy_movies", "download_path": "/src",
		"overwrite_mode": "never", "scraping": false,
	})
	if err := database.SetConfig(ctx, "Directories", rulesWithGY); err != nil {
		t.Fatal(err)
	}
	if got := srv.resolveDirectoryOverwriteMode(ctx, "guangya", "/gy_movies"); got != "never" {
		t.Fatalf("配置光鸭规则后应命中自身 overwrite_mode=never，实际=%q", got)
	}
}
