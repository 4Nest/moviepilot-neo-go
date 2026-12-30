package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue590_SiteUserDataStatusOverlayMinimalFailureAndSummaryURL(t *testing.T) {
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

	// 站点 1：历史成功 + 最近失败（含带敏感凭据的 err_msg）+ 带凭据/查询参数的原始 URL
	site1, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteHistoryThenFail",
		Domain:   "site1.example.test",
		URL:      "https://user:mock-secret-pw@site1.example.test:8443/index.php?passkey=mock-passkey#sec",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite site1 failed: %v", err)
	}
	// 站点 2：从未成功，仅有一次超时失败记录
	site2, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteNeverSucceeded",
		Domain:   "site2.example.test",
		URL:      "https://site2.example.test/",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite site2 failed: %v", err)
	}
	// 站点 3：成功且确实 0 做种
	site3, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteZeroSeeding",
		Domain:   "site3.example.test",
		URL:      "javascript:alert(1)",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite site3 failed: %v", err)
	}
	// 站点 4：成功但有做种数且 seeding_size=0（无法获取/未知做种体积）
	site4, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SiteUnknownSeedingSize",
		Domain:   "site4.example.test",
		URL:      "https://site4.example.test/portal",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite site4 failed: %v", err)
	}

	inserts := []struct {
		dom, name, user, uid, lvl, joinAt string
		up, down, seed, seedSz            float64
		errMsg, day, tm                   string
	}{
		// site1: 历史成功，随后更晚一次鉴权失败
		{"site1.example.test", "SiteHistoryThenFail", "alice", "101", "Power User", "2022-01-01", 4096, 1024, 5, 8192, "", "2026-12-29", "08:00:00"},
		{"site1.example.test", "SiteHistoryThenFail", "", "", "", "", 0, 0, 0, 0, "HTTP 401 cookie=mock-raw-cookie https://site1.example.test/?token=mock-raw-token", "2026-12-30", "09:30:00"},
		// site2: 从未成功，仅失败
		{"site2.example.test", "SiteNeverSucceeded", "", "", "", "", 0, 0, 0, 0, "context deadline exceeded connecting site2.example.test", "2026-12-30", "10:00:00"},
		// site3: 确实 0 做种
		{"site3.example.test", "SiteZeroSeeding", "bob", "303", "User", "2025-01-01", 1024, 0, 0, 0, "", "2026-12-30", "10:05:00"},
		// site4: 有做种数但体积未知（0）
		{"site4.example.test", "SiteUnknownSeedingSize", "carl", "404", "Elite User", "2023-05-01", 9999, 100, 12, 0, "", "2026-12-30", "10:10:00"},
	}
	for _, row := range inserts {
		if _, err := database.Exec(ctx, `
			INSERT INTO siteuserdata (
				domain, name, username, userid, user_level, join_at,
				upload, download, seeding, seeding_size, seeding_info,
				err_msg, updated_day, updated_time
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, ?, ?)
		`, row.dom, row.name, row.user, row.uid, row.lvl, row.joinAt,
			row.up, row.down, row.seed, row.seedSz, row.errMsg, row.day, row.tm); err != nil {
			t.Fatalf("insert siteuserdata failed: %v", err)
		}
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{DB: database})

	// 1. 验证 SiteSummary.url 严格脱敏
	sites, err := caps.Sites.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	siteURLByID := make(map[int64]string, len(sites))
	for _, s := range sites {
		siteURLByID[s.ID] = s.URL
	}
	if siteURLByID[site1.ID] != "https://site1.example.test:8443/index.php" {
		t.Fatalf("site1 sanitized URL mismatch: got=%q", siteURLByID[site1.ID])
	}
	if siteURLByID[site3.ID] != "" {
		t.Fatalf("site3 invalid javascript URL must be empty, got=%q", siteURLByID[site3.ID])
	}

	// 2. 验证现有 Web 管理页 ListLatestSiteUserData 契约未受破坏（不含仅失败行 site2）
	webLatest, err := database.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserData failed: %v", err)
	}
	if len(webLatest) != 3 {
		t.Fatalf("ListLatestSiteUserData should only return 3 succeeded sites, got %d", len(webLatest))
	}

	// 3. 验证插件桥 ListSiteUserData 四种状态精准投影
	udProvider := caps.Sites.(pluginhost.SiteUserDataProvider)
	items, err := udProvider.ListSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListSiteUserData failed: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("expected 4 items (including never-succeeded failure projection), got %d: %+v", len(items), items)
	}
	byID := make(map[int64]pluginsdk.SiteUserDataItem, len(items))
	for _, it := range items {
		byID[it.SiteID] = it
	}

	// site1: 保留历史成功数值 + 叠加最近失败状态
	got1 := byID[site1.ID]
	if got1.Username != "alice" || got1.Upload != 4096 || got1.SeedingSize != 8192 || got1.UpdatedAt != "2026-12-29 08:00:00" {
		t.Fatalf("site1 must retain historical snapshot values: %+v", got1)
	}
	if got1.LastRefreshOK == nil || *got1.LastRefreshOK || got1.LastRefreshAt != "2026-12-30 09:30:00" || got1.LastErrorCode != pluginsdk.SiteUserDataErrorAuthFailed {
		t.Fatalf("site1 failure overlay mismatch: %+v", got1)
	}

	// site2: 从未成功仅失败最小投影
	got2 := byID[site2.ID]
	if got2.UpdatedAt != "" || got2.Username != "" || got2.LastRefreshOK == nil || *got2.LastRefreshOK ||
		got2.LastRefreshAt != "2026-12-30 10:00:00" || got2.LastErrorCode != pluginsdk.SiteUserDataErrorTimeout ||
		got2.SeedingSizeKnown == nil || *got2.SeedingSizeKnown {
		t.Fatalf("site2 minimal failure projection mismatch: %+v", got2)
	}

	// site3: 确实 0 做种
	got3 := byID[site3.ID]
	if got3.Seeding != 0 || got3.SeedingSize != 0 || got3.SeedingSizeKnown == nil || !*got3.SeedingSizeKnown ||
		got3.LastRefreshOK == nil || !*got3.LastRefreshOK || got3.LastErrorCode != "" {
		t.Fatalf("site3 zero seeding projection mismatch: %+v", got3)
	}

	// site4: 有做种但做种体积未知 -> JSON 必须省略 seeding_size，绝不伪造 0
	got4 := byID[site4.ID]
	if got4.Seeding != 12 || got4.SeedingSizeKnown == nil || *got4.SeedingSizeKnown {
		t.Fatalf("site4 unknown seeding size mismatch: %+v", got4)
	}
	raw4, _ := json.Marshal(got4)
	var m4 map[string]any
	_ = json.Unmarshal(raw4, &m4)
	if _, exists := m4["seeding_size"]; exists {
		t.Fatalf("site4 JSON must omit seeding_size when unknown: %s", string(raw4))
	}

	// 4. 严格脱敏断言：任何原始错误文本与凭据绝不出现在 JSON 输出中
	allJSONBytes, _ := json.Marshal(items)
	allJSON := string(allJSONBytes)
	for _, secret := range []string{"mock-raw-cookie", "mock-raw-token", "mock-secret-pw", "mock-passkey", "context deadline exceeded"} {
		if strings.Contains(allJSON, secret) {
			t.Fatalf("SiteUserDataItem JSON leaked %q: %s", secret, allJSON)
		}
	}
}

func TestIssue590_PluginSiteAdapterWithRefresh_EndToEndValidationAndEvents(t *testing.T) {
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

	// 未传入 SiteChain 时不实现 SiteUserDataRefresher
	capsWithoutChain := NewFullPluginCapabilities(PluginCapabilitiesDeps{DB: database})
	if _, ok := capsWithoutChain.Sites.(pluginhost.SiteUserDataRefresher); ok {
		t.Fatal("caps.Sites must not implement SiteUserDataRefresher when SiteChain is nil")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<div id="info_block"><a href="userdetails.php?id=501" class="PowerUser_Name">mock_ok</a> 上传量: 2 TB 下载量: 100 GB 魔力值: 888 当前做种: 0</div>`))
		case "/userdetails.php":
			_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2022-06-01</td></tr></table>`))
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("cookie expired"))
	}))
	defer failSrv.Close()

	siteOK, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "ActiveOK",
		Domain:   "ok.example.test",
		URL:      srv.URL,
		Cookie:   "uid=501; pass=mock",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite ok failed: %v", err)
	}
	siteFail, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "ActiveFail",
		Domain:   "fail.example.test",
		URL:      failSrv.URL,
		Cookie:   "uid=502; pass=expired",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite fail failed: %v", err)
	}
	siteDisabled, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "DisabledSite",
		Domain:   "disabled.example.test",
		URL:      "https://disabled.example.test/",
		IsActive: false,
	})
	if err != nil {
		t.Fatalf("UpsertSite disabled failed: %v", err)
	}
	sitePublic, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "PublicSite",
		Domain:   "public.example.test",
		URL:      "https://public.example.test/",
		Public:   1,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite public failed: %v", err)
	}

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"auth_demo": {
				Name:   "AuthDemo",
				Domain: "ok.example.test",
				Params: map[string]indexer.AuthParamSpec{
					"api_key": {Name: "API Key", Type: "text"},
				},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			"ok.example.test":     {Name: "ActiveOK", Domain: "ok.example.test", Schema: "NexusPhp", URL: srv.URL, Public: false},
			"fail.example.test":   {Name: "ActiveFail", Domain: "fail.example.test", Schema: "NexusPhp", URL: failSrv.URL, Public: false},
			"public.example.test": {Name: "PublicSite", Domain: "public.example.test", Schema: "NexusPhp", URL: "https://public.example.test/", Public: true},
		},
	})
	bus := eventbus.New(16)
	evCh := make(chan domain.Event, 4)
	unsub := bus.Subscribe(domain.EventSiteUserDataRefreshed, func(_ context.Context, ev domain.Event) {
		evCh <- ev
	})
	defer unsub()

	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "issue590-test-secret",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	if res := authMgr.Authenticate(ctx, indexer.UserSiteAuthParams{
		Site:   "auth_demo",
		Params: map[string]string{"api_key": "mock-key"},
	}); !res.Success {
		t.Fatalf("authMgr.Authenticate failed: %+v", res)
	}
	siteRepo := chain.NewDBSiteRepository(database)
	siteChain := chain.NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(bus), indexer.NewUserDataEngine(srv.Client()), siteRepo)
	siteChain.SetEventPublisher(bus)

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:           database,
		Bus:          bus,
		SiteRegistry: reg,
		SiteChain:    siteChain,
	})

	refresher, ok := caps.Sites.(pluginhost.SiteUserDataRefresher)
	if !ok {
		t.Fatal("caps.Sites must implement SiteUserDataRefresher when SiteChain is wired")
	}

	// 校验不存在 / 已停用 / 公开站点返回 SiteUserDataRefreshValidationError
	for _, badID := range []int64{99999, siteDisabled.ID, sitePublic.ID} {
		_, err := refresher.RefreshSiteUserData(ctx, []int64{badID})
		var vErr *pluginhost.SiteUserDataRefreshValidationError
		if !errors.As(err, &vErr) {
			t.Fatalf("site_id=%d expected SiteUserDataRefreshValidationError, got: %v", badID, err)
		}
	}

	// 执行子集刷新（1 成功 + 1 失败）
	resp, err := refresher.RefreshSiteUserData(ctx, []int64{siteOK.ID, siteFail.ID})
	if err != nil {
		t.Fatalf("RefreshSiteUserData failed: %v", err)
	}
	if resp.Scope != "sites" || resp.RequestedCount != 2 || resp.SucceededCount != 1 || resp.FailedCount != 1 {
		t.Fatalf("unexpected refresh summary: %+v", resp)
	}
	// 验证失败尝试持久化到 DB 后，插件读取 ListSiteUserData 能观察到 siteFail 的最小失败投影，且不影响 Web ListLatestSiteUserData
	udItems, err := caps.Sites.(pluginhost.SiteUserDataProvider).ListSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListSiteUserData after refresh failed: %v", err)
	}
	if len(udItems) != 2 {
		t.Fatalf("expected 2 items (1 ok + 1 fail projection), got %d: %+v", len(udItems), udItems)
	}
	var sawOK, sawFail bool
	for _, it := range udItems {
		if it.SiteID == siteOK.ID && it.JoinAt == "2022-06-01" && it.LastRefreshOK != nil && *it.LastRefreshOK {
			sawOK = true
		}
		if it.SiteID == siteFail.ID && it.LastRefreshOK != nil && !*it.LastRefreshOK && it.LastErrorCode == pluginsdk.SiteUserDataErrorAuthFailed {
			sawFail = true
		}
	}
	if !sawOK || !sawFail {
		t.Fatalf("expected both ok and fail projection items, got: %+v", udItems)
	}

	// 验证仅发布 1 条汇总事件且 trigger="plugin"（确定性等待异步 EventBus 投递，并复核短窗内无重复事件）
	var gotEv domain.Event
	select {
	case gotEv = <-evCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for aggregated site.userdata.refreshed event")
	}
	select {
	case extra := <-evCh:
		t.Fatalf("expected exactly 1 aggregated event, got extra event: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}
	payload, ok := gotEv.Payload.(pluginsdk.SiteUserDataRefreshedEventData)
	if !ok {
		t.Fatalf("unexpected event payload type: %T", gotEv.Payload)
	}
	if payload.Scope != "sites" || payload.Trigger != "plugin" || payload.SucceededCount != 1 || payload.FailedCount != 1 ||
		!slices.Equal(payload.SiteIDs, []int64{siteOK.ID, siteFail.ID}) {
		t.Fatalf("unexpected event payload: %+v", payload)
	}
}
