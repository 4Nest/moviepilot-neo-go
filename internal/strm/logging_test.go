package strm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestStrmWriterAuditorAndPlayHealthLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	c115Log := logMgr.Logger(domain.ScopeCloud115)
	strmRoot := t.TempDir()
	store := NewMemoryStore()
	proj := domain.PathProjector{LocalRoot: t.TempDir(), CloudRoot: "/media", StrmRoot: strmRoot}

	writer := NewWriter(WriterConfig{
		Projector: proj,
		Store:     store,
		Logger:    c115Log,
	})

	ctx := logging.WithTraceID(context.Background(), "trace-strm-001")
	rel, err := domain.NewMediaRelPath("电影/华语电影/Demo (2025)/Demo.mkv")
	if err != nil {
		t.Fatal(err)
	}
	res1, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "old_pc",
		CloudPath:    "/media/电影/华语电影/Demo (2025)/Demo.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 相同内容二次写入应静默（DEBUG 不刷 INFO）
	_, err = writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "old_pc",
		CloudPath:    "/media/电影/华语电影/Demo (2025)/Demo.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 审计健康场景应静默，制造一个孤儿 .strm 后应打 WARN 清理
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.SetLogger(c115Log)
	if _, err := auditor.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(strmRoot, "其他", "orphan.strm")
	_ = os.MkdirAll(filepath.Dir(orphan), 0o755)
	_ = os.WriteFile(orphan, []byte("/redirect?pick_code=bad\n"), 0o644)
	if _, err := auditor.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	// 播放自愈重刷 pick_code
	health := NewPlayHealthMonitor(writer, store, func(context.Context, *domain.StrmRecord) (bool, string, error) {
		return true, "new_pc_999", nil
	}, 1)
	health.SetLogger(c115Log)
	if _, err := health.ReportOutcome(ctx, res1.StrmPath, false); err != nil {
		t.Fatal(err)
	}

	qRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeCloud115, Limit: 30})
	var writeCount, auditWarn, healInfo int
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "原子写入 STRM 完成") {
			writeCount++
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "STRM 巡检完成") {
			auditWarn++
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "STRM 播放自愈成功") {
			healInfo++
		}
	}
	// writeCount 应为 2（首次写入 + 自愈重建），重复相同写入静默
	if writeCount != 2 || auditWarn != 1 || healInfo != 1 {
		t.Fatalf("STRM 日志统计异常: write=%d auditWarn=%d heal=%d items=%+v", writeCount, auditWarn, healInfo, qRes.Items)
	}
}

func TestStrmGeneratorMediaInfoAndManualAuditLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	c115Log := logMgr.Logger(domain.ScopeCloud115)
	strmRoot := t.TempDir()
	store := NewMemoryStore()
	proj := domain.PathProjector{LocalRoot: t.TempDir(), CloudRoot: "/media", StrmRoot: strmRoot}
	writer := NewWriter(WriterConfig{Projector: proj, Store: store, Logger: c115Log})

	// 1. Generator 开始与完成汇总日志
	gen := NewGenerator(writer, store, func(_ context.Context, _ string, cid, cloudPath string) ([]CloudEntry, error) {
		if cloudPath == "/media/Movies" {
			return []CloudEntry{
				{FileID: "f1", Name: "Demo.mkv", Path: "/media/Movies/Demo.mkv", PickCode: "pc_demo", Size: 2048},
			}, nil
		}
		return nil, nil
	}, nil, nil, c115Log)

	ctx := logging.WithTraceID(context.Background(), "trace-strm-batch")
	if _, err := gen.RunSync(ctx, GenerateRequest{
		Mode: GenerateModeIncremental,
		Mappings: []SyncMapping{
			{ID: "m1", Name: "电影", StorageSlug: "u115", CloudDir: "/media/Movies", StrmDir: filepath.Join(strmRoot, "电影/外语电影"), Enabled: true},
		},
	}); err != nil {
		t.Fatalf("Generator.RunSync 失败: %v", err)
	}

	// 2. 手动巡检即便 0 死链也应输出 INFO，存在漂移 pick_code 自愈时也应输出 INFO
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.SetLogger(c115Log)
	if _, err := auditor.RunManual(ctx, true); err != nil {
		t.Fatalf("RunManual 失败: %v", err)
	}
	auditorHeal := NewAuditor(writer, store, proj, DefaultLibraryPartitions, func(_ context.Context, rec *domain.StrmRecord) (bool, string, error) {
		return true, "pc_demo_new", nil
	})
	auditorHeal.SetLogger(c115Log)
	repHeal, err := auditorHeal.Run(ctx, false)
	if err != nil || repHeal.TotalHealed != 1 {
		t.Fatalf("漂移 pick_code 自愈未计数: rep=%+v err=%v", repHeal, err)
	}

	// 3. MediaInfoProber 批量探测开始、失败 WARN 与汇总 WARN
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 返回 MKV EBML 魔数头
		_, _ = w.Write([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x00, 0x00, 0x00, 0x00})
	}))
	defer mediaSrv.Close()

	prober := NewMediaInfoProber(store, &mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			if req.PickCode == "fail_pc" {
				return nil, errors.New("115 限流 429")
			}
			return &domain.CloudDirectLink{URL: mediaSrv.URL, FileSize: 1024}, nil
		},
	})
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""
	prober.SetLogger(c115Log)
	sum := prober.BackfillBatch(ctx, []domain.StrmRecord{
		{StorageSlug: "u115", PickCode: "ok_pc", MediaRelPath: "电影/Demo1.mkv"},
		{StorageSlug: "u115", PickCode: "fail_pc", MediaRelPath: "电影/Demo2.mkv"},
	})
	if sum.Probed != 1 || sum.Failed != 1 {
		t.Fatalf("BackfillBatch 统计异常: %+v", sum)
	}

	qRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeCloud115, Limit: 50})
	var hasGenStart, hasGenDone, hasManualAudit, hasHealAudit, hasMIStart, hasMIFailWarn, hasMISummaryWarn bool
	for _, rec := range qRes.Items {
		switch {
		case rec.Level == "INFO" && strings.Contains(rec.Message, "开始 STRM 扫描生成任务（模式=增量"):
			hasGenStart = true
		case rec.Level == "INFO" && strings.Contains(rec.Message, "STRM 扫描生成完成（模式=增量"):
			hasGenDone = true
		case rec.Level == "INFO" && strings.Contains(rec.Message, "STRM 手动巡检完成：健康无死链"):
			hasManualAudit = true
		case rec.Level == "INFO" && strings.Contains(rec.Message, "已自动修复 1 条漂移 pick_code"):
			hasHealAudit = true
		case rec.Level == "INFO" && strings.Contains(rec.Message, "开始批量 MediaInfo 探测补全任务"):
			hasMIStart = true
		case rec.Level == "WARN" && strings.Contains(rec.Message, "MediaInfo 云端探测失败（resolve_link）"):
			hasMIFailWarn = true
		case rec.Level == "WARN" && strings.Contains(rec.Message, "批量 MediaInfo 探测补全结束（含失败）"):
			hasMISummaryWarn = true
		}
	}
	if !hasGenStart || !hasGenDone || !hasManualAudit || !hasHealAudit || !hasMIStart || !hasMIFailWarn || !hasMISummaryWarn {
		t.Fatalf("STRM 批处理/MediaInfo/手动巡检日志缺失: genStart=%v genDone=%v manualAudit=%v healAudit=%v miStart=%v miFail=%v miSum=%v items=%+v",
			hasGenStart, hasGenDone, hasManualAudit, hasHealAudit, hasMIStart, hasMIFailWarn, hasMISummaryWarn, qRes.Items)
	}
}
