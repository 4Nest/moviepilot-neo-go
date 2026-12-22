package db_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type issue250LegacyBridgeDB struct {
	raw *db.DB
}

func (l *issue250LegacyBridgeDB) GetStrmByPath(ctx context.Context, strmPath string) (*domain.StrmRecord, error) {
	return l.raw.GetStrmByPath(ctx, strmPath)
}

func (l *issue250LegacyBridgeDB) GetStrmByRelPath(ctx context.Context, mediaRelPath string) (*domain.StrmRecord, error) {
	return l.raw.GetStrmByRelPath(ctx, mediaRelPath)
}

func (l *issue250LegacyBridgeDB) GetStrmByPickCode(ctx context.Context, storageSlug, pickCode string) (*domain.StrmRecord, error) {
	return l.raw.GetStrmByPickCode(ctx, storageSlug, pickCode)
}

func (l *issue250LegacyBridgeDB) GetStrmByTransferID(ctx context.Context, transferID int64) (*domain.StrmRecord, error) {
	return l.raw.GetStrmByTransferID(ctx, transferID)
}

func (l *issue250LegacyBridgeDB) UpsertStrmRecord(ctx context.Context, rec *domain.StrmRecord) error {
	return l.raw.UpsertStrmRecord(ctx, rec)
}

func (l *issue250LegacyBridgeDB) DeleteStrmByPath(ctx context.Context, strmPath string) error {
	return l.raw.DeleteStrmByPath(ctx, strmPath)
}

func (l *issue250LegacyBridgeDB) RecordStrmPlayOutcome(ctx context.Context, strmPath string, ok bool) error {
	return l.raw.RecordStrmPlayOutcome(ctx, strmPath, ok)
}

func (l *issue250LegacyBridgeDB) GetStrmMediaInfo(ctx context.Context, storageSlug, mediaKey string) (*domain.StrmMediaInfo, error) {
	return l.raw.GetStrmMediaInfo(ctx, storageSlug, mediaKey)
}

func (l *issue250LegacyBridgeDB) GetStrmMediaInfoByRelPath(ctx context.Context, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	return l.raw.GetStrmMediaInfoByRelPath(ctx, mediaRelPath)
}

func (l *issue250LegacyBridgeDB) UpsertStrmMediaInfo(ctx context.Context, info *domain.StrmMediaInfo) error {
	return l.raw.UpsertStrmMediaInfo(ctx, info)
}

func (l *issue250LegacyBridgeDB) UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error {
	return l.raw.UpsertStrmRecordsBatch(ctx, recs)
}

func (l *issue250LegacyBridgeDB) EnsurePendingStrmMediaInfoBatch(ctx context.Context, items []*domain.StrmMediaInfo) error {
	return l.raw.EnsurePendingStrmMediaInfoBatch(ctx, items)
}

func (l *issue250LegacyBridgeDB) LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error) {
	return l.raw.LoadAllStrmRecords(ctx)
}

func (l *issue250LegacyBridgeDB) LookupStrmAuditBatch(ctx context.Context, strmPaths []string) (map[string]domain.StrmAuditEntry, error) {
	return l.raw.LookupStrmAuditBatch(ctx, strmPaths)
}

func (l *issue250LegacyBridgeDB) ListStrmRecordsAfterID(ctx context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
	return l.raw.ListStrmRecordsAfterID(ctx, afterID, limit)
}

type issue250CountingDB struct {
	*db.DB
	preloadCalls atomic.Int64
	preloadRows  atomic.Int64
	auditCalls   atomic.Int64
	auditRows    atomic.Int64
}

func (c *issue250CountingDB) LoadStrmRecordsByPathPrefixes(ctx context.Context, pathPrefixes []string) (map[string]*domain.StrmRecord, error) {
	c.preloadCalls.Add(1)
	out, err := c.DB.LoadStrmRecordsByPathPrefixes(ctx, pathPrefixes)
	c.preloadRows.Add(int64(len(out)))
	return out, err
}

func (c *issue250CountingDB) ListStrmAuditEntriesByPathPrefixAfter(ctx context.Context, pathPrefix, afterStrmPath string, limit int) ([]domain.StrmAuditEntry, error) {
	c.auditCalls.Add(1)
	out, err := c.DB.ListStrmAuditEntriesByPathPrefixAfter(ctx, pathPrefix, afterStrmPath, limit)
	c.auditRows.Add(int64(len(out)))
	return out, err
}

func insertIssue250OutsideStrmRows(t testing.TB, ctx context.Context, database *db.DB, fromIdx, toIdx int) {
	t.Helper()
	if toIdx < fromIdx {
		return
	}
	q := fmt.Sprintf(`
		WITH RECURSIVE seq(i) AS (
			SELECT %d
			UNION ALL
			SELECT i + 1 FROM seq WHERE i < %d
		)
		INSERT INTO strm_record (
			strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, file_size, source
		)
		SELECT
			'/outside/u139/Movies/Series_' || i || '/S01E01.strm',
			'Movies/Series_' || i || '/S01E01.mkv',
			'u139',
			'fid-out-' || i,
			'',
			'/u139/Movies/Series_' || i || '/S01E01.mkv',
			2097152,
			'full_scan'
		FROM seq`, fromIdx, toIdx)
	if _, err := database.Exec(ctx, q); err != nil {
		t.Fatalf("插入映射范围外 STRM 记录失败: %v", err)
	}
}

func TestIssue250_SQLiteScopedSyncAndReverseAuditWith5kOutsideRows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmp, "issue250_e2e.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	insertIssue250OutsideStrmRows(t, ctx, database, 1, 5000)

	strmRoot := filepath.Join(tmp, "library", "u115")
	cloudRoot := "/u115/Movies"
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmp, "local"),
		CloudRoot: cloudRoot,
		StrmRoot:  strmRoot,
	}
	countingStore := &issue250CountingDB{DB: database}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://test.example/redirect",
		Store:           countingStore,
	})

	entries := []strm.CloudEntry{{
		FileID:    "fid-in-1",
		ParentCID: "0",
		PickCode:  "pc-in-1",
		Name:      "MovieOne.mkv",
		Path:      cloudRoot + "/MovieOne.mkv",
		Size:      4096,
		SHA1:      "sha1-in-1",
	}}
	lister := func(_ context.Context, _, _, _ string) ([]strm.CloudEntry, error) {
		return entries, nil
	}
	gen := strm.NewGenerator(writer, countingStore, lister, nil, nil, nil)
	req := strm.GenerateRequest{
		Mode: strm.GenerateModeIncremental,
		Mappings: []strm.SyncMapping{{
			ID:          "m-u115",
			StorageSlug: "u115",
			CloudDir:    cloudRoot,
			StrmDir:     strmRoot,
			Enabled:     true,
		}},
	}

	// 第 1 轮：生成 1 条有效 .strm
	st1, err := gen.RunSync(ctx, req)
	if err != nil || st1.Created != 1 {
		t.Fatalf("第 1 轮生成失败: st=%+v err=%v", st1, err)
	}

	// 第 2 轮：5,000 条范围外记录存在时，预加载仅拉取 1 条且 total_changes() 增量为 0
	countingStore.preloadCalls.Store(0)
	countingStore.preloadRows.Store(0)
	beforeChanges := querySQLiteTotalChanges(t, ctx, database)
	st2, err := gen.RunSync(ctx, req)
	if err != nil || st2.Unchanged != 1 || st2.Errors != 0 {
		t.Fatalf("第 2 轮增量跳过异常: st=%+v err=%v", st2, err)
	}
	afterChanges := querySQLiteTotalChanges(t, ctx, database)
	if delta := afterChanges - beforeChanges; delta != 0 {
		t.Fatalf("未变更文件第 2 轮不应写入 DB，total_changes delta=%d", delta)
	}
	if countingStore.preloadCalls.Load() != 1 || countingStore.preloadRows.Load() != 1 {
		t.Fatalf("期望预加载 1 次且仅返回 1 行，实际 calls=%d rows=%d",
			countingStore.preloadCalls.Load(), countingStore.preloadRows.Load())
	}

	// 缺失索引自愈：删除 MovieOne.strm 对应 DB 行但保留磁盘文件，重跑自动补回
	strmPath := filepath.Join(strmRoot, "MovieOne.strm")
	if err := database.DeleteStrmByPath(ctx, strmPath); err != nil {
		t.Fatal(err)
	}
	st3, err := gen.RunSync(ctx, req)
	if err != nil || st3.Unchanged != 1 {
		t.Fatalf("缺失索引补写异常: st=%+v err=%v", st3, err)
	}
	if rec, gerr := database.GetStrmByPath(ctx, strmPath); gerr != nil || rec == nil {
		t.Fatalf("缺失的 MovieOne.strm 索引未自愈补回: rec=%+v err=%v", rec, gerr)
	}

	// 反向巡检：在健康根目录写入 1 条纯 DB 僵尸行，验证仅扫描健康根内 2 行并清理僵尸行，同时完整保留 5,000 条范围外记录
	zombiePath := filepath.Join(strmRoot, "其他", "Ghost.strm")
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     zombiePath,
		MediaRelPath: "其他/Ghost.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-ghost",
		PickCode:     "pc-ghost",
		CloudPath:    cloudRoot + "/Ghost.mkv",
		Source:       "full_scan",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-in-1",
		PickCode:     "pc-in-1",
		CloudPath:    cloudRoot + "/MovieOne.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	auditor := strm.NewAuditor(writer, countingStore, proj, strm.DefaultLibraryPartitions, func(_ context.Context, _ *domain.StrmRecord) (bool, string, error) {
		return true, "pc-in-1", nil
	})
	countingStore.auditCalls.Store(0)
	countingStore.auditRows.Store(0)
	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run 失败: %v", err)
	}
	if rep.TotalStrm != 1 || rep.TotalDead != 1 || rep.TotalClean != 1 {
		t.Fatalf("巡检统计异常: %+v", rep)
	}
	if countingStore.auditCalls.Load() != 1 || countingStore.auditRows.Load() != 2 {
		t.Fatalf("反向游标期望仅查询 1 批共 2 行（1 活 + 1 僵尸），实际 calls=%d rows=%d",
			countingStore.auditCalls.Load(), countingStore.auditRows.Load())
	}
	if rec, _ := database.GetStrmByPath(ctx, zombiePath); rec != nil {
		t.Fatalf("健康根僵尸行应被清理: %+v", rec)
	}
	if cnt, err := database.CountStrmRecords(ctx); err != nil || cnt != 5001 {
		t.Fatalf("范围外 5,000 行与健康 1 行必须完整保留（总计 5001），实际=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(strmPath); err != nil {
		t.Fatalf("健康 .strm 文件应保留: %v", err)
	}
}

func BenchmarkIssue250_EndToEnd_1ValidPlusOutside(b *testing.B) {
	ctx := context.Background()
	for _, outside := range []int{0, 35_000, 100_000} {
		b.Run(fmt.Sprintf("outside=%d", outside), func(b *testing.B) {
			tmp := b.TempDir()
			database, err := db.Open(ctx, db.Config{
				Type:       "sqlite",
				SQLitePath: filepath.Join(tmp, "bench_e2e.db"),
				WALEnable:  true,
			})
			if err != nil {
				b.Fatal(err)
			}
			defer database.Close()

			strmRoot := filepath.Join(tmp, "library", "u115")
			cloudRoot := "/u115/Movies"
			proj := domain.PathProjector{
				LocalRoot: filepath.Join(tmp, "local"),
				CloudRoot: cloudRoot,
				StrmRoot:  strmRoot,
			}
			writer := strm.NewWriter(strm.WriterConfig{
				Projector:       proj,
				RedirectBaseURL: "http://test.example/redirect",
				Store:           database,
			})
			entries := []strm.CloudEntry{{
				FileID:    "fid-bench-1",
				ParentCID: "0",
				PickCode:  "pc-bench-1",
				Name:      "BenchMovie.mkv",
				Path:      cloudRoot + "/BenchMovie.mkv",
				Size:      1048576,
				SHA1:      "sha1-bench-1",
			}}
			lister := func(_ context.Context, _, _, _ string) ([]strm.CloudEntry, error) {
				return entries, nil
			}
			req := strm.GenerateRequest{
				Mode: strm.GenerateModeIncremental,
				Mappings: []strm.SyncMapping{{
					ID:          "m-bench",
					StorageSlug: "u115",
					CloudDir:    cloudRoot,
					StrmDir:     strmRoot,
					Enabled:     true,
				}},
			}

			scopedGen := strm.NewGenerator(writer, database, lister, nil, nil, nil)
			if st, err := scopedGen.RunSync(ctx, req); err != nil || st.Created != 1 {
				b.Fatalf("初始生成失败: st=%+v err=%v", st, err)
			}
			if outside > 0 {
				insertIssue250OutsideStrmRows(b, ctx, database, 1, outside)
			}
			_, _ = database.Exec(ctx, `ANALYZE`)

			legacyBridge := &issue250LegacyBridgeDB{raw: database}
			legacyGen := strm.NewGenerator(writer, legacyBridge, lister, nil, nil, nil)

			b.Run("Generator/LegacyLoadAll", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					st, gerr := legacyGen.RunSync(ctx, req)
					if gerr != nil || st.Unchanged != 1 || st.Errors != 0 {
						b.Fatalf("legacy RunSync 异常: st=%+v err=%v", st, gerr)
					}
				}
			})
			b.Run("Generator/Scoped", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					st, gerr := scopedGen.RunSync(ctx, req)
					if gerr != nil || st.Unchanged != 1 || st.Errors != 0 {
						b.Fatalf("scoped RunSync 异常: st=%+v err=%v", st, gerr)
					}
				}
			})

			legacyAuditor := strm.NewAuditor(writer, legacyBridge, proj, strm.DefaultLibraryPartitions, nil)
			scopedAuditor := strm.NewAuditor(writer, database, proj, strm.DefaultLibraryPartitions, nil)

			b.Run("Audit/LegacyAfterID", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rep, aerr := legacyAuditor.Run(ctx, true)
					if aerr != nil || rep.TotalStrm != 1 || rep.TotalDead != 0 {
						b.Fatalf("legacy Audit 异常: rep=%+v err=%v", rep, aerr)
					}
				}
			})
			b.Run("Audit/ScopedPrefix", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rep, aerr := scopedAuditor.Run(ctx, true)
					if aerr != nil || rep.TotalStrm != 1 || rep.TotalDead != 0 {
						b.Fatalf("scoped Audit 异常: rep=%+v err=%v", rep, aerr)
					}
				}
			})
		})
	}
}


