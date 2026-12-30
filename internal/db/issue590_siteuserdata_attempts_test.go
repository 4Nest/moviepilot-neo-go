package db

import (
	"context"
	"testing"
)

func TestIssue590_ListLatestSiteUserDataAttempts_SQLiteAndDualEngineSQL(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open sqlite failed: %v", err)
	}
	defer d.Close()

	// 1. 空表返回非 nil 空切片
	empty, err := d.ListLatestSiteUserDataAttempts(ctx)
	if err != nil {
		t.Fatalf("empty ListLatestSiteUserDataAttempts failed: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}

	// 2. 插入成功行与更晚失败行，验证返回每个 domain 最新一条尝试行
	inserts := [][]any{
		{"site1.example.test", "Site1", "", "2026-12-29", "08:00:00"},
		{"site1.example.test", "Site1", "timeout connecting", "2026-12-30", "09:00:00"},
		{"site2.example.test", "Site2", "HTTP 401 unauthorized", "2026-12-30", "10:00:00"},
		{"site3.example.test", "Site3", "old failure", "2026-12-28", "08:00:00"},
		{"site3.example.test", "Site3", "", "2026-12-30", "11:00:00"},
	}
	for _, args := range inserts {
		if _, err := d.Exec(ctx, `
			INSERT INTO siteuserdata (domain, name, seeding_info, err_msg, updated_day, updated_time)
			VALUES (?, ?, '{}', ?, ?, ?)
		`, args...); err != nil {
			t.Fatalf("insert failed: %v", err)
		}
	}

	attempts, err := d.ListLatestSiteUserDataAttempts(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserDataAttempts failed: %v", err)
	}
	if len(attempts) != 3 {
		t.Fatalf("expected 3 attempt rows, got %d: %+v", len(attempts), attempts)
	}
	byDomain := make(map[string]SiteUserDataAttemptRow, len(attempts))
	for _, a := range attempts {
		byDomain[a.Domain] = a
	}
	if got := byDomain["site1.example.test"]; got.ErrMsg != "timeout connecting" || got.UpdatedDay != "2026-12-30" {
		t.Fatalf("site1 latest attempt mismatch: %+v", got)
	}
	if got := byDomain["site2.example.test"]; got.ErrMsg != "HTTP 401 unauthorized" {
		t.Fatalf("site2 latest attempt mismatch: %+v", got)
	}
	if got := byDomain["site3.example.test"]; got.ErrMsg != "" || got.UpdatedDay != "2026-12-30" {
		t.Fatalf("site3 latest attempt should be recovered success row: %+v", got)
	}

	// 3. ListLatestSiteUserData 依然仅返回成功站点（site1 历史成功、site3 最新成功，不含仅失败 site2）
	latestOK, err := d.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserData failed: %v", err)
	}
	if len(latestOK) != 2 {
		t.Fatalf("ListLatestSiteUserData expected 2 succeeded sites, got %d", len(latestOK))
	}
}
