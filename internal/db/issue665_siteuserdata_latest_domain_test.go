package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestIssue665_GetLatestSiteUserDataByDomain(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue665_latest.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("Open sqlite failed: %v", err)
	}
	defer d.Close()

	// 1. 无记录时返回 found=false 且 err=nil
	row, found, err := d.GetLatestSiteUserDataByDomain(ctx, "missing.example.test")
	if err != nil || found || row != nil {
		t.Fatalf("expected not found for empty table, got row=%+v found=%v err=%v", row, found, err)
	}

	// 2. 插入同一站点多天成功快照 + 更晚失败行 + 其他站点成功行
	inserts := []struct {
		dom, user, errMsg, day, tm string
		bonus                      float64
	}{
		{"site-a.example.test", "old_user", "", "2026-12-28", "08:00:00", 100},
		{"site-a.example.test", "latest_user", "", "2026-12-29", "09:30:00", 500.5},
		{"site-a.example.test", "", "HTTP 502 bad gateway", "2026-12-30", "10:00:00", 0},
		{"site-b.example.test", "other_user", "", "2026-12-30", "11:00:00", 999},
	}
	for _, in := range inserts {
		if _, err := d.Exec(ctx, `
			INSERT INTO siteuserdata (
				domain, name, username, userid, user_level, join_at, bonus,
				upload, download, ratio, seeding, leeching, seeding_size, leeching_size,
				seeding_info, message_unread, err_msg, updated_day, updated_time
			) VALUES (?, ?, ?, '1001', 'Power User', '2022-01-01', ?, 1024, 512, 2.0, 5, 1, 2048, 0, '{"0":[3,2048]}', 1, ?, ?, ?)
		`, in.dom, in.dom, in.user, in.bonus, in.errMsg, in.day, in.tm); err != nil {
			t.Fatalf("insert siteuserdata failed: %v", err)
		}
	}

	got, found, err := d.GetLatestSiteUserDataByDomain(ctx, "site-a.example.test")
	if err != nil || !found || got == nil {
		t.Fatalf("GetLatestSiteUserDataByDomain failed: found=%v err=%v", found, err)
	}
	if got.Username != "latest_user" || got.Bonus != 500.5 || got.UpdatedDay != "2026-12-29" || len(got.SeedingInfo) != 1 {
		t.Fatalf("expected latest successful snapshot ignoring newer failure row, got %+v", got)
	}
}
