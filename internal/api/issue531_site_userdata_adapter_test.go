package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue531_PluginSiteUserData_EndToEndManagedFilterDedupeAndSanitize(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	// 创建两个受管站点（包含敏感凭据字段，确保绝不会泄露）及一个随后删除的站点
	siteB, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteBeta",
		Domain:   "site-b.example.test",
		URL:      "https://www.site-b.example.test/",
		Cookie:   "uid=200; pass=mock-cookie-secret-b",
		UA:       "MockSecretUA-B/1.0",
		APIKey:   "mock-apikey-secret-b",
		Token:    "mock-token-secret-b",
		RSS:      "https://site-b.example.test/torrentrss.php?passkey=mock-passkey-secret-b",
		Proxy:    1,
		IsActive: true,
	})
	if err != nil || siteB == nil {
		t.Fatalf("UpsertSite siteB failed: %v", err)
	}
	siteA, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteAlpha",
		Domain:   "site-a.example.test",
		URL:      "https://site-a.example.test/",
		Cookie:   "uid=100; pass=mock-cookie-secret-a",
		UA:       "MockSecretUA-A/1.0",
		APIKey:   "mock-apikey-secret-a",
		Token:    "mock-token-secret-a",
		RSS:      "https://site-a.example.test/torrentrss.php?passkey=mock-passkey-secret-a",
		Proxy:    1,
		IsActive: true,
	})
	if err != nil || siteA == nil {
		t.Fatalf("UpsertSite siteA failed: %v", err)
	}
	siteDeleted, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "DeletedSite",
		Domain:   "deleted-site.example.test",
		URL:      "https://deleted-site.example.test/",
		IsActive: true,
	})
	if err != nil || siteDeleted == nil {
		t.Fatalf("UpsertSite siteDeleted failed: %v", err)
	}
	if err := database.DeleteSiteByID(ctx, siteDeleted.ID); err != nil {
		t.Fatalf("DeleteSiteByID failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB: database,
	})
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		CoreVersion: "v1.0.16",
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	// 1. 能力位宣告校验
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureSiteUserData) {
		t.Fatalf("HostFeatures 应宣告 %q, got=%v", pluginsdk.HostFeatureSiteUserData, mgr.HostFeatures())
	}

	// 2. 空库（有受管站点但尚无 siteuserdata）→ 返回空列表且 Ready=false
	udProvider, ok := caps.Sites.(pluginhost.SiteUserDataProvider)
	if !ok {
		t.Fatal("caps.Sites 未实现 pluginhost.SiteUserDataProvider")
	}
	emptyItems, err := udProvider.ListSiteUserData(ctx)
	if err != nil {
		t.Fatalf("empty ListSiteUserData failed: %v", err)
	}
	if emptyItems == nil || len(emptyItems) != 0 {
		t.Fatalf("expected non-nil empty items before collection, got %#v", emptyItems)
	}

	// 3. 写入多条历史数据：
	// - site-a 跨日旧记录 + 同日早/晚两条成功记录 + 同日更晚失败记录（含敏感 err_msg）+ 大小写变体旧记录
	// - site-b 一条成功记录（含站内信正文 message_unread_contents，确保只返回计数不泄露正文）
	// - 已删除站点 deleted-site.example.test 历史残留
	// - 从未受管站点 unmanaged.example.test 历史残留
	inserts := []struct {
		domain, name, username, userid, level, joinAt string
		bonus, upload, download, ratio                float64
		seeding, leeching, seedingSize, leechingSize  float64
		unread                                        int
		unreadContents, errMsg, day, tm               string
	}{
		// site-a 历史旧日（大小写不同）
		{"Site-A.Example.Test", "SiteAlpha", "alice-old-day", "1001", "User", "2023-01-01", 100, 1000, 500, 2.0, 5, 0, 5000, 0, 0, "", "", "2026-12-27", "09:00:00"},
		// site-a 当日较早成功快照
		{"site-a.example.test", "SiteAlpha", "alice-morning", "1001", "Power User", "2023-01-01", 200, 2000, 500, 4.0, 8, 1, 8000, 100, 1, `[["SecretPMTitle","2026-12-29","mock-pm-secret-content"]]`, "", "2026-12-29", "08:00:00"},
		// site-a 当日最新成功快照
		{"site-a.example.test", "SiteAlpha", "alice-latest", "1001", "Elite User", "2023-01-01", 350.5, 4096, 1024, 4.0, 15, 2, 16384, 512, 3, `[["PrivateNotice","2026-12-29","mock-private-letter-body"]]`, "", "2026-12-29", "19:45:10"},
		// site-a 当日更晚失败记录（带 err_msg，不得覆盖成功快照，也不得泄露 err_msg）
		{"site-a.example.test", "SiteAlpha", "", "", "", "", 0, 0, 0, 0, 0, 0, 0, 0, 0, "", "cookie expired: mock-err-secret-trace", "2026-12-29", "21:00:00"},
		// site-b 使用 www 子域名匹配
		{"www.site-b.example.test", "SiteBetaOldName", "bob", "2002", "VIP", "2024-06-01", 999.75, 8192, 2048, 4.0, 25, 0, 32768, 0, 1, `[["BNotice","2026-12-28","mock-pm-body-b"]]`, "", "2026-12-28", "12:00:00"},
		// 已删除站点残留
		{"deleted-site.example.test", "DeletedSite", "ghost", "3003", "User", "2020-01-01", 10, 100, 10, 10.0, 1, 0, 100, 0, 0, "", "", "2026-12-29", "20:00:00"},
		// 非受管站点残留
		{"unmanaged.example.test", "Unmanaged", "outsider", "4004", "User", "2021-01-01", 20, 200, 20, 10.0, 2, 0, 200, 0, 0, "", "", "2026-12-29", "20:00:00"},
	}
	for _, row := range inserts {
		if _, err := database.Exec(ctx, `
			INSERT INTO siteuserdata (
				domain, name, username, userid, user_level, join_at,
				bonus, upload, download, ratio, seeding, leeching,
				seeding_size, leeching_size, seeding_info, message_unread,
				message_unread_contents, err_msg, updated_day, updated_time
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, ?, ?, ?, ?)
		`,
			row.domain, row.name, row.username, row.userid, row.level, row.joinAt,
			row.bonus, row.upload, row.download, row.ratio, row.seeding, row.leeching,
			row.seedingSize, row.leechingSize, row.unread, row.unreadContents, row.errMsg, row.day, row.tm,
		); err != nil {
			t.Fatalf("insert siteuserdata failed: %v", err)
		}
	}

	items, err := udProvider.ListSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListSiteUserData failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望仅返回 2 个当前受管站点统计，实际 %d: %+v", len(items), items)
	}

	// 按 site_id 升序：siteB 先插入（ID=1），siteA 后插入（ID=2）
	if items[0].SiteID != siteB.ID || items[1].SiteID != siteA.ID {
		t.Fatalf("期望按 site_id 升序 [%d, %d]，实际 [%d, %d]", siteB.ID, siteA.ID, items[0].SiteID, items[1].SiteID)
	}

	// 验证 siteB 投影
	gotB := items[0]
	if gotB.Name != "SiteBeta" || gotB.Domain != "site-b.example.test" || gotB.SiteUserID != "2002" ||
		gotB.Username != "bob" || gotB.UserLevel != "VIP" || gotB.Upload != 8192 || gotB.Download != 2048 ||
		gotB.Bonus != 999.75 || gotB.Seeding != 25 || gotB.SeedingSize != 32768 || gotB.MessageUnread != 1 ||
		gotB.UpdatedAt != "2026-12-28 12:00:00" {
		t.Fatalf("siteB 投影异常: %+v", gotB)
	}

	// 验证 siteA 去重取最新有效行（忽略失败行与旧行）
	gotA := items[1]
	if gotA.Name != "SiteAlpha" || gotA.Domain != "site-a.example.test" || gotA.SiteUserID != "1001" ||
		gotA.Username != "alice-latest" || gotA.UserLevel != "Elite User" || gotA.JoinAt != "2023-01-01" ||
		gotA.Bonus != 350.5 || gotA.Upload != 4096 || gotA.Download != 1024 || gotA.Ratio != 4.0 ||
		gotA.Seeding != 15 || gotA.SeedingSize != 16384 || gotA.Leeching != 2 || gotA.LeechingSize != 512 ||
		gotA.MessageUnread != 3 || gotA.UpdatedDay != "2026-12-29" || gotA.UpdatedTime != "19:45:10" ||
		gotA.UpdatedAt != "2026-12-29 19:45:10" {
		t.Fatalf("siteA 投影异常: %+v", gotA)
	}

	// 严格脱敏断言：任何敏感凭据、站内信正文、错误文本、已删/非受管站点均绝不可出现
	rawBytes, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal items failed: %v", err)
	}
	rawJSON := string(rawBytes)
	for _, secret := range []string{
		"mock-cookie-secret-a",
		"mock-cookie-secret-b",
		"MockSecretUA-A",
		"MockSecretUA-B",
		"mock-apikey-secret-a",
		"mock-apikey-secret-b",
		"mock-token-secret-a",
		"mock-token-secret-b",
		"mock-passkey-secret-a",
		"mock-passkey-secret-b",
		"mock-err-secret-trace",
		"mock-private-letter-body",
		"mock-pm-secret-content",
		"mock-pm-body-b",
		"deleted-site.example.test",
		"unmanaged.example.test",
		"alice-old-day",
		"alice-morning",
	} {
		if strings.Contains(rawJSON, secret) {
			t.Fatalf("SiteUserDataItem 严禁泄露 %q: %s", secret, rawJSON)
		}
	}

	// 4. 删除全部受管站点后，再次查询应返回空切片而非历史残留或错误
	if err := database.DeleteSiteByID(ctx, siteA.ID); err != nil {
		t.Fatalf("DeleteSiteByID siteA failed: %v", err)
	}
	if err := database.DeleteSiteByID(ctx, siteB.ID); err != nil {
		t.Fatalf("DeleteSiteByID siteB failed: %v", err)
	}
	afterDelete, err := udProvider.ListSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListSiteUserData after delete all sites failed: %v", err)
	}
	if afterDelete == nil || len(afterDelete) != 0 {
		t.Fatalf("删除全部受管站点后应返回空切片，实际: %#v", afterDelete)
	}
}
