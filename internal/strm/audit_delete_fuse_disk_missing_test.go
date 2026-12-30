package strm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestAuditDeleteFuseIncludesDiskMissingInTotal(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	// 模拟掉盘后空卷：没有任何 .strm，但目录非空以进入反向 strm_record 审计。
	if err := os.WriteFile(filepath.Join(strmRoot, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMemoryAuditStrmStore()
	for i := 0; i < 51; i++ {
		p := filepath.Join(strmRoot, "电影", "华语电影", fmt.Sprintf("Zombie%02d (2025)", i), fmt.Sprintf("Zombie%02d.strm", i))
		if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath: p, StorageSlug: "u115", RemoteFileID: fmt.Sprintf("fid-zombie-%d", i),
			PickCode: fmt.Sprintf("pc-zombie-%d", i), MediaRelPath: fmt.Sprintf("电影/华语电影/Zombie%02d.mkv", i),
			CloudPath: fmt.Sprintf("/media/Zombie%02d.mkv", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	proj := domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot}
	auditor := NewAuditor(nil, store, proj, DefaultLibraryPartitions, nil)
	auditor.SetDeleteFuseConfig(DefaultStrmDeleteFuseConfig())

	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DeleteFuseTripped || rep.TotalClean != 0 || rep.TotalDead != 51 {
		t.Fatalf("disk_missing 应计入 TotalStrm 分母并触发默认 both 熔断: %+v", rep)
	}
	if !strings.Contains(rep.DeleteFuseMessage, "共 51 个 .strm") {
		t.Fatalf("熔断文案应显示 disk_missing 纳入后的分母 51: %s", rep.DeleteFuseMessage)
	}
	for _, rec := range store.byPath {
		if rec == nil {
			t.Fatal("熔断后 strm_record 不应被删除")
		}
	}
	if len(store.byPath) != 51 {
		t.Fatalf("熔断后应保留 51 条 strm_record，实际=%d", len(store.byPath))
	}
}
