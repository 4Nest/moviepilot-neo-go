package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestIssue665_GuardSiteUserDataWithSnapshot_CoreRules(t *testing.T) {
	prev := &indexer.SiteUserData{
		Domain:        "guard.example.test",
		SiteName:      "GuardDemo",
		Username:      "alice",
		UserID:        "10086",
		UserLevel:     "Power User",
		JoinAt:        "2022-05-01 08:00:00",
		Bonus:         50000.5,
		Upload:        10 * 1024 * 1024 * 1024,
		Download:      2 * 1024 * 1024 * 1024,
		Ratio:         5.0,
		Seeding:       42,
		SeedingSize:   3 * 1024 * 1024 * 1024,
		SeedingInfo:   [][]float64{{10, 1024}},
		Leeching:      3,
		LeechingSize:  512 * 1024 * 1024,
		MessageUnread: 2,
	}

	t.Run("first fetch without previous snapshot never falls back", func(t *testing.T) {
		cur := &indexer.SiteUserData{
			Domain:             "guard.example.test",
			UserID:             "10086",
			Seeding:            5,
			SeedingSize:        0,
			SeedingSizeUnknown: true,
			FieldPresenceKnown: true,
			ParsedFields:       indexer.UserDataFieldUserID | indexer.UserDataFieldSeeding,
		}
		res := GuardSiteUserDataWithSnapshot(cur, nil)
		if len(res.PreservedFields) != 0 || len(res.AnomalyFields) != 0 {
			t.Fatalf("first fetch must not preserve or warn: %+v", res)
		}
		if cur.Username != "" || cur.Bonus != 0 || !cur.SeedingSizeUnknown {
			t.Fatalf("first fetch must keep current values untouched: %+v", cur)
		}
	})

	t.Run("missing fields keep previous valid values while parsed fields update normally", func(t *testing.T) {
		cur := &indexer.SiteUserData{
			Domain:             "guard.example.test",
			UserID:             "10086",
			Upload:             11 * 1024 * 1024 * 1024,
			Download:           2 * 1024 * 1024 * 1024,
			Ratio:              5.5,
			Seeding:            45,
			SeedingSize:        0,
			SeedingSizeUnknown: true,
			FieldPresenceKnown: true,
			SupportedFields:    indexer.UserDataFieldUsername | indexer.UserDataFieldUserID | indexer.UserDataFieldUserLevel | indexer.UserDataFieldJoinAt | indexer.UserDataFieldBonus | indexer.UserDataFieldUpload | indexer.UserDataFieldDownload | indexer.UserDataFieldRatio | indexer.UserDataFieldSeeding | indexer.UserDataFieldSeedingSize | indexer.UserDataFieldLeeching | indexer.UserDataFieldMessageUnread,
			ParsedFields:       indexer.UserDataFieldUserID | indexer.UserDataFieldUpload | indexer.UserDataFieldDownload | indexer.UserDataFieldRatio | indexer.UserDataFieldSeeding,
		}

		res := GuardSiteUserDataWithSnapshot(cur, prev)
		wantPreserved := []string{"username", "user_level", "join_at", "bonus", "seeding_size", "leeching", "message_unread"}
		if !reflect.DeepEqual(res.PreservedFields, wantPreserved) {
			t.Fatalf("PreservedFields = %v, want %v", res.PreservedFields, wantPreserved)
		}
		if len(res.AnomalyFields) != 0 {
			t.Fatalf("expected no anomalies, got %+v", res.AnomalyFields)
		}
		// 保留历史有效值的字段
		if cur.Username != "alice" || cur.UserLevel != "Power User" || cur.JoinAt != "2022-05-01 08:00:00" ||
			cur.Bonus != 50000.5 || cur.SeedingSize != prev.SeedingSize || cur.SeedingSizeUnknown ||
			len(cur.SeedingInfo) != 1 || cur.Leeching != 3 || cur.MessageUnread != 2 {
			t.Fatalf("preserved fields mismatch: %+v", cur)
		}
		// 不支持的 LeechingSize 绝不误保护
		if cur.LeechingSize != 0 {
			t.Fatalf("unsupported LeechingSize must remain 0, got %d", cur.LeechingSize)
		}
		// 已解析字段正常更新
		if cur.Upload != 11*1024*1024*1024 || cur.Ratio != 5.5 || cur.Seeding != 45 {
			t.Fatalf("parsed fields must update normally: %+v", cur)
		}
	})

	t.Run("legitimate changes are never blocked", func(t *testing.T) {
		cur := &indexer.SiteUserData{
			Domain:             "guard.example.test",
			Username:           "alice",
			UserID:             "10086",
			UserLevel:          "Elite User",
			JoinAt:             "2022-05-01 08:00:00",
			Bonus:              1200.0, // 正常魔力消费
			Upload:             10*1024*1024*1024 + 100,
			Download:           2*1024*1024*1024 + 50,
			Ratio:              4.8,
			Seeding:            0, // 全部停种
			SeedingSize:        0, // 合法归零
			SeedingSizeUnknown: false,
			Leeching:           0,
			LeechingSize:       0,
			MessageUnread:      0,
			FieldPresenceKnown: true,
			ParsedFields: indexer.UserDataFieldUsername | indexer.UserDataFieldUserID |
				indexer.UserDataFieldUserLevel | indexer.UserDataFieldJoinAt |
				indexer.UserDataFieldBonus | indexer.UserDataFieldUpload |
				indexer.UserDataFieldDownload | indexer.UserDataFieldRatio |
				indexer.UserDataFieldSeeding | indexer.UserDataFieldSeedingSize |
				indexer.UserDataFieldLeeching | indexer.UserDataFieldLeechingSize |
				indexer.UserDataFieldMessageUnread,
		}
		res := GuardSiteUserDataWithSnapshot(cur, prev)
		if len(res.PreservedFields) != 0 || len(res.AnomalyFields) != 0 {
			t.Fatalf("legitimate changes must not trigger preservation or anomalies: %+v", res)
		}
		if cur.UserLevel != "Elite User" || cur.Bonus != 1200.0 || cur.Seeding != 0 || cur.SeedingSize != 0 || cur.Leeching != 0 || cur.LeechingSize != 0 || cur.MessageUnread != 0 {
			t.Fatalf("legitimate changes were unexpectedly altered: %+v", cur)
		}
	})

	t.Run("suspicious parsed drops and zeroing emit anomalies without blocking writes", func(t *testing.T) {
		cur := &indexer.SiteUserData{
			Domain:             "guard.example.test",
			Username:           "", // 声称已解析但从非空变空
			UserID:             "10086",
			UserLevel:          "Power User",
			JoinAt:             "2022-05-01 08:00:00",
			Bonus:              0,                      // 从正值归零
			Upload:             5 * 1024 * 1024 * 1024, // 下降 50%
			Download:           0,                      // 从正值归零
			Ratio:              999.0,
			Seeding:            10,
			SeedingSize:        prev.SeedingSize,
			Leeching:           0,
			LeechingSize:       0,
			MessageUnread:      0,
			FieldPresenceKnown: true,
			ParsedFields: indexer.UserDataFieldUsername | indexer.UserDataFieldUserID |
				indexer.UserDataFieldUserLevel | indexer.UserDataFieldJoinAt |
				indexer.UserDataFieldBonus | indexer.UserDataFieldUpload |
				indexer.UserDataFieldDownload | indexer.UserDataFieldRatio |
				indexer.UserDataFieldSeeding | indexer.UserDataFieldSeedingSize |
				indexer.UserDataFieldLeeching | indexer.UserDataFieldLeechingSize |
				indexer.UserDataFieldMessageUnread,
		}
		res := GuardSiteUserDataWithSnapshot(cur, prev)
		if len(res.PreservedFields) != 0 {
			t.Fatalf("parsed fields must not be rolled back, got preserved=%v", res.PreservedFields)
		}
		wantAnomalies := []string{"username", "upload", "download", "bonus"}
		if !reflect.DeepEqual(res.AnomalyFields, wantAnomalies) {
			t.Fatalf("AnomalyFields = %v, want %v (summaries=%v)", res.AnomalyFields, wantAnomalies, res.AnomalySummaries)
		}
		// 确认不阻断新值写入
		if cur.Username != "" || cur.Bonus != 0 || cur.Upload != 5*1024*1024*1024 || cur.Download != 0 {
			t.Fatalf("anomalous parsed values must still be written, got %+v", cur)
		}
	})
}

func TestIssue665_SiteChainEndToEnd_SQLiteSnapshotGuardAndWarnLogs(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue665.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch stage.Load() {
		case 1:
			// 首次完整抓取
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<table id="info_block"><tr><td>
					<a href="userdetails.php?id=66501" class="PowerUser_Name"><b>alice_demo</b></a>
					<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 88,888.5
					上传量: 4.00 TB 下载量: 1.00 TB 分享率: 4.00
					<img class="arrowup" title="当前做种" src="pic/trans.gif" />12
					<img class="arrowdown" title="当前下载" src="pic/trans.gif" />2
					<a href="messages.php"><img class="inbox" alt="inbox" title="收件箱" /></a> 3 (1 新)
				</td></tr></table>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table>
					<tr><td>加入日期</td><td>2021-06-07 08:09:10</td></tr>
					<tr><td>做种体积</td><td>2.50 TB</td></tr>
				</table>`))
			}
		case 2:
			// 模拟站点改版：首页缺少用户名、魔力值、做种数，且 ajax 做种体积失败（仅上传量正常增长）
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<table id="info_block"><tr><td>
					<a href="userdetails.php?id=66501"><img src="avatar.png" alt="avatar" /></a>
					上传量: 4.50 TB 下载量: 1.00 TB 分享率: 4.50
				</td></tr></table>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2021-06-07 08:09:10</td></tr></table>`))
			case "/getusertorrentlistajax.php":
				http.Error(w, "upstream failure", http.StatusBadGateway)
			}
		case 3:
			// 模拟合法变化：魔力归零（触发异常 WARN 但不阻断写入）+ 做种归零 + 等级晋升 + 未读归零
			switch r.URL.Path {
			case "/index.php":
				_, _ = w.Write([]byte(`<table id="info_block"><tr><td>
					<a href="userdetails.php?id=66501" class="EliteUser_Name"><b>alice_demo</b></a>
					<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 0
					上传量: 4.60 TB 下载量: 1.00 TB 分享率: 4.60
					<img class="arrowup" title="当前做种" src="pic/trans.gif" />0
					<img class="arrowdown" title="当前下载" src="pic/trans.gif" />0
					<a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 3 (0 新)
				</td></tr></table>`))
			case "/userdetails.php":
				_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2021-06-07 08:09:10</td></tr></table>`))
			}
		}
	}))
	defer srv.Close()

	const (
		mockDomain  = "guard-e2e.example.test"
		mockSite    = "GuardE2ESite"
		mockCookie  = "c_uid=66501; secret_session=mock-cookie-secret-665"
		mockPasskey = "mock-passkey-secret-665"
	)

	_, err = database.UpsertSite(ctx, &db.SiteRow{
		Name:     mockSite,
		Domain:   mockDomain,
		URL:      srv.URL,
		Cookie:   mockCookie,
		Token:    mockPasskey,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite failed: %v", err)
	}

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"auth_demo": {
				Name:   "AuthDemo",
				Domain: mockDomain,
				Params: map[string]indexer.AuthParamSpec{"api_key": {Name: "API Key", Type: "text"}},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			mockDomain: {Name: mockSite, Domain: mockDomain, Schema: "NexusPhp", URL: srv.URL},
		},
	})
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	repo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), indexer.NewUserDataEngine(srv.Client()), repo)

	var logBuf bytes.Buffer
	sc.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))

	// Stage 1: 首次抓取（无历史快照），正常入库且无 WARN
	stage.Store(1)
	ud1, err := sc.RefreshSingleUserData(ctx, mockDomain)
	if err != nil {
		t.Fatalf("stage 1 refresh failed: %v", err)
	}
	if ud1.Username != "alice_demo" || ud1.Bonus != 88888.5 || ud1.Seeding != 12 || ud1.SeedingSize != indexer.ParseFileSizeBytes("2.50 TB") || ud1.MessageUnread != 1 {
		t.Fatalf("stage 1 data mismatch: %+v", ud1)
	}
	if strings.TrimSpace(logBuf.String()) != "" {
		t.Fatalf("stage 1 must not emit WARN logs, got: %s", logBuf.String())
	}

	// 插入一条失败行，验证 GetLatestSiteUserDataByDomain 严格忽略失败行仍取到 Stage 1 成功快照
	if err := repo.SaveSiteUserDataFailure(ctx, mockDomain, mockSite, "temporary timeout", time.Now().Add(time.Second)); err != nil {
		t.Fatalf("SaveSiteUserDataFailure failed: %v", err)
	}

	// Stage 2: 页面残缺改版，未匹配字段应回退保留 Stage 1 有效值，已匹配字段正常更新，并输出结构化 WARN
	logBuf.Reset()
	stage.Store(2)
	ud2, err := sc.RefreshSingleUserData(ctx, mockDomain)
	if err != nil {
		t.Fatalf("stage 2 refresh failed: %v", err)
	}
	if ud2.Username != "alice_demo" || ud2.UserLevel != "Power User" || ud2.Bonus != 88888.5 ||
		ud2.Seeding != 12 || ud2.SeedingSize != indexer.ParseFileSizeBytes("2.50 TB") || ud2.SeedingSizeUnknown ||
		ud2.Leeching != 2 || ud2.MessageUnread != 1 {
		t.Fatalf("stage 2 must preserve missing fields from previous snapshot: %+v", ud2)
	}
	if ud2.Upload != indexer.ParseFileSizeBytes("4.50 TB") || ud2.Ratio != 4.5 {
		t.Fatalf("stage 2 must update parsed upload & ratio: %+v", ud2)
	}

	// 校验数据库最新成功快照已落地合并后的值
	stored2, found, err := repo.GetLatestSiteUserData(ctx, mockDomain)
	if err != nil || !found || stored2 == nil {
		t.Fatalf("GetLatestSiteUserData stage 2 failed: found=%v err=%v", found, err)
	}
	if stored2.Username != "alice_demo" || stored2.Bonus != 88888.5 || stored2.Upload != indexer.ParseFileSizeBytes("4.50 TB") || stored2.SeedingSize != indexer.ParseFileSizeBytes("2.50 TB") {
		t.Fatalf("stored stage 2 snapshot mismatch: %+v", stored2)
	}

	// 校验结构化 WARN 日志内容及脱敏
	stage2Logs := logBuf.String()
	for _, want := range []string{`"level":"WARN"`, mockSite, mockDomain, "username", "bonus", "seeding", "seeding_size"} {
		if !strings.Contains(stage2Logs, want) {
			t.Fatalf("stage 2 WARN log missing %q: %s", want, stage2Logs)
		}
	}
	for _, secret := range []string{mockCookie, mockPasskey, "secret_session"} {
		if strings.Contains(stage2Logs, secret) {
			t.Fatalf("stage 2 WARN log leaked secret %q: %s", secret, stage2Logs)
		}
	}

	// Stage 3: 合法变化（bonus 明确归零、seeding 明确归零、user_level 晋升、未读归零）不被误拦截，同时对 bonus 正值归零记录异常 WARN
	logBuf.Reset()
	stage.Store(3)
	ud3, err := sc.RefreshSingleUserData(ctx, mockDomain)
	if err != nil {
		t.Fatalf("stage 3 refresh failed: %v", err)
	}
	if ud3.Bonus != 0 || ud3.Seeding != 0 || ud3.SeedingSize != 0 || ud3.SeedingSizeUnknown || ud3.UserLevel != "Elite User" || ud3.MessageUnread != 0 {
		t.Fatalf("stage 3 legitimate changes must be persisted without rollback: %+v", ud3)
	}
	stage3Logs := logBuf.String()
	var parsedRecords []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stage3Logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("expected structured JSON WARN log, err=%v line=%s", err, line)
		}
		parsedRecords = append(parsedRecords, rec)
	}
	if len(parsedRecords) != 1 {
		t.Fatalf("expected exactly 1 anomaly WARN log in stage 3 (no preservation warn), got %d: %s", len(parsedRecords), stage3Logs)
	}
	if parsedRecords[0]["level"] != "WARN" || parsedRecords[0]["site"] != mockSite || parsedRecords[0]["domain"] != mockDomain {
		t.Fatalf("unexpected stage 3 WARN metadata: %+v", parsedRecords[0])
	}
	if !strings.Contains(stage3Logs, `"bonus"`) || strings.Contains(stage3Logs, "preserved_fields") {
		t.Fatalf("stage 3 should emit bonus anomaly WARN without preserved_fields: %s", stage3Logs)
	}
	for _, secret := range []string{mockCookie, mockPasskey, "secret_session"} {
		if strings.Contains(stage3Logs, secret) {
			t.Fatalf("stage 3 WARN log leaked secret %q: %s", secret, stage3Logs)
		}
	}
}

func TestIssue665_JSONSiteAnomalyWarnAndNoUnsupportedSpam(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue665_json.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch stage.Load() {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id":           "3001",
					"username":     "json_member",
					"user_level":   "VIP",
					"join_at":      "2023-03-03",
					"uploaded":     2000000000,
					"downloaded":   500000000,
					"bonus":        1200.5,
					"ratio":        4.0,
					"seeding":      5,
					"seeding_size": 1000000000,
					"leeching":     1,
					"leeching_size": 50000000,
					"unread":       2,
				},
			})
		case 2:
			// 显式返回 username="" 且 upload 大幅下降 50%，同时缺失 join_at 与 seeding_size
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id":            "3001",
					"username":      "",
					"user_level":    "VIP",
					"uploaded":      1000000000,
					"downloaded":    500000000,
					"bonus":         1200.5,
					"ratio":         2.0,
					"seeding":       5,
					"leeching":      1,
					"leeching_size": 50000000,
					"unread":        2,
				},
			})
		}
	}))
	defer srv.Close()

	const (
		mockDomain = "json-guard.mock-site.invalid"
		mockSite   = "JSONGuardSite"
		mockToken  = "mock-bearer-token-665"
	)

	_, err = database.UpsertSite(ctx, &db.SiteRow{
		Name:     mockSite,
		Domain:   mockDomain,
		URL:      srv.URL,
		Token:    mockToken,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite failed: %v", err)
	}

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"auth_demo": {
				Name:   "AuthDemo",
				Domain: mockDomain,
				Params: map[string]indexer.AuthParamSpec{"api_key": {Name: "API Key", Type: "text"}},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			mockDomain: {Name: mockSite, Domain: mockDomain, Schema: "Unit3d", URL: srv.URL},
		},
	})
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	repo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), indexer.NewUserDataEngine(srv.Client()), repo)

	var logBuf bytes.Buffer
	sc.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))

	stage.Store(1)
	if _, err := sc.RefreshSingleUserData(ctx, mockDomain); err != nil {
		t.Fatalf("stage 1 refresh failed: %v", err)
	}

	logBuf.Reset()
	stage.Store(2)
	ud2, err := sc.RefreshSingleUserData(ctx, mockDomain)
	if err != nil {
		t.Fatalf("stage 2 refresh failed: %v", err)
	}
	// 未匹配的 join_at 与 seeding_size 被保留
	if ud2.JoinAt != "2023-03-03" || ud2.SeedingSize != 1000000000 {
		t.Fatalf("expected missing join_at & seeding_size preserved, got %+v", ud2)
	}
	// 显式解析出的 username="" 与 upload 下降不被阻断写入
	if ud2.Username != "" || ud2.Upload != 1000000000 {
		t.Fatalf("explicitly parsed anomaly values must not be blocked: %+v", ud2)
	}
	logs := logBuf.String()
	for _, want := range []string{`"level":"WARN"`, mockSite, mockDomain, `"join_at"`, `"seeding_size"`, `"username"`, `"upload"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected WARN logs to contain %q: %s", want, logs)
		}
	}
	if strings.Contains(logs, mockToken) {
		t.Fatalf("WARN logs must not leak token: %s", logs)
	}
}
