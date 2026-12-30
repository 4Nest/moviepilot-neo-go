package strm

import (
	"context"
	"os"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestAuditDeleteFuseTripsBeforeMassClean(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	store := newMemoryAuditStrmStore()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "https://example.com/redirect", Store: store})
	var paths []string
	for _, name := range []string{"ShowA.S01E01.mkv", "ShowA.S01E02.mkv"} {
		rel, _ := domain.NewMediaRelPath("电视剧/国产剧/ShowA/" + name)
		res, err := writer.WriteAtomic(ctx, WriteInput{MediaRelPath: rel, StorageSlug: "u115", RemoteFileID: "fid-" + name, PickCode: "pc-" + name, CloudPath: "/media/" + name})
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, res.StrmPath)
	}
	auditor := NewAuditor(writer, store, proj, nil, nil)
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		out := make([]CloudBatchCheckResult, len(entries))
		for i := range out {
			out[i] = CloudBatchCheckResult{Exists: false, Reason: "cloud_missing"}
		}
		return out, nil
	})
	auditor.SetDeleteFuseConfig(StrmDeleteFuseConfig{Enabled: true, MaxCount: 1, MaxPercent: 1, Mode: "both"})
	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DeleteFuseTripped || rep.TotalClean != 0 || rep.TotalDead != 2 {
		t.Fatalf("应触发删除熔断且不清理: %+v", rep)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("熔断后文件应保留 %s: %v", p, err)
		}
	}
	auditor.SetDeleteFuseConfig(StrmDeleteFuseConfig{})
	rep2, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.TotalClean != 2 {
		t.Fatalf("关闭熔断后应清理 2 条: %+v", rep2)
	}
}

func TestAuditDeleteFuseSinglePassWhenNotTripped(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	store := newMemoryAuditStrmStore()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	writer := NewWriter(WriterConfig{Projector: proj, RedirectBaseURL: "https://example.com/redirect", Store: store})
	for _, name := range []string{"ShowA.S01E01.mkv", "ShowA.S01E02.mkv"} {
		rel, _ := domain.NewMediaRelPath("电视剧/国产剧/ShowA/" + name)
		if _, err := writer.WriteAtomic(ctx, WriteInput{MediaRelPath: rel, StorageSlug: "u115", RemoteFileID: "fid-" + name, PickCode: "pc-" + name, CloudPath: "/media/" + name}); err != nil {
			t.Fatal(err)
		}
	}
	auditor := NewAuditor(writer, store, proj, nil, nil)
	calls := 0
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		calls++
		out := make([]CloudBatchCheckResult, len(entries))
		for i := range out {
			out[i] = CloudBatchCheckResult{Exists: false, Reason: "cloud_missing"}
		}
		return out, nil
	})
	auditor.SetDeleteFuseConfig(StrmDeleteFuseConfig{Enabled: true, MaxCount: 100, MaxPercent: 100, Mode: "both"})
	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("删除熔断不得预检重扫：batch checker 调用 %d 次，应为 1 次", calls)
	}
	if rep.DeleteFuseTripped || rep.TotalClean != 2 {
		t.Fatalf("未达阈值时应照常清理 2 条: %+v", rep)
	}
}
