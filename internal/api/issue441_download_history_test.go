package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue441_DownloadHistoryAdapterProjectsEpisodeGroupAndSanitizedNote(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmp, "issue441.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	subID := int64(441)
	insertRow := func(hash, title, date, epGroup string, note any) {
		t.Helper()
		var egArg any
		if epGroup != "__NULL__" {
			egArg = epGroup
		}
		_, ierr := database.Exec(ctx, `
			INSERT INTO downloadhistory (
				path, type, title, year, tmdbid, seasons, episodes,
				downloader, download_hash, torrent_name, torrent_description, torrent_site,
				username, channel, date, subscribe_id, version_rule_id, episode_group, note
			) VALUES (
				'/downloads/tv', '电视剧', ?, '2026', 441001, 'S01', 'E01',
				'qb', ?, 'Show.S01E01.1080p', 'clean desc', 'ExampleSite',
				'alice', 'Subscribe', ?, ?, 'v1', ?, ?
			)`,
			title, hash, date, subID, egArg, note,
		)
		if ierr != nil {
			t.Fatalf("insert downloadhistory (%s): %v", title, ierr)
		}
	}

	// 1. 正常 episode_group 列 + 多键白名单 JSON note（混入敏感非白名单键与敏感 URL）
	// 既有语义：数据库 episode_group 列优先于 note["episode_group"]。
	insertRow(
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"Row1-ColPriority",
		"2026-12-27 10:06:00",
		"  grp-col-primary  ",
		`{"source":"Subscribe|441","episode_group":"grp-note-secondary","cookie":"sid=abc","passkey":"pk999","token":"tok999","authorization":"Bearer secret999","enclosure":"https://tracker.example.test/download.php?passkey=pk999","url":"https://tracker.example.test/dl","secret":"topsecret","local_path":"/etc/passwd"}`,
	)

	// 2. episode_group 列为 NULL，但 note 中存在合法 episode_group 与 source
	// 既有语义：列为空时从白名单脱敏后的 note["episode_group"] 安全回填兜底。
	insertRow(
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"Row2-FallbackFromNote",
		"2026-12-27 10:05:00",
		"__NULL__",
		`{"source":"Archive|Legacy","episode_group":"grp-from-note","passkey":"dropme"}`,
	)

	// 3. note 为 NULL
	insertRow(
		"cccccccccccccccccccccccccccccccccccccccc",
		"Row3-NullNote",
		"2026-12-27 10:04:00",
		"grp-only-col",
		nil,
	)

	// 4. note 为空串
	insertRow(
		"dddddddddddddddddddddddddddddddddddddddd",
		"Row4-EmptyNote",
		"2026-12-27 10:03:00",
		"",
		"",
	)

	// 5. note 为非法 JSON（安全降级为 nil，不中断查询）
	insertRow(
		"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		"Row5-MalformedJSON",
		"2026-12-27 10:02:00",
		"",
		"{broken-json",
	)

	// 6. note 仅包含非白名单敏感键或非字符串/本机路径（清洗后为空，归 nil 且 omitempty 不输出 {}）
	insertRow(
		"ffffffffffffffffffffffffffffffffffffffff",
		"Row6-OnlySensitiveOrInvalid",
		"2026-12-27 10:01:00",
		"",
		`{"source":"/etc/shadow","episode_group":12345,"cookie":"bad","token":"bad"}`,
	)

	// 7. note["source"] 含敏感 URL、Bearer 令牌与内网 IP（必须被脱敏）
	insertRow(
		"1111111111111111111111111111111111111111",
		"Row7-SanitizeSourceValue",
		"2026-12-27 10:00:00",
		"",
		`{"source":"Legacy https://private.example.test/download.php?passkey=sec888 10.2.3.4 Authorization: Bearer btok777"}`,
	)

	adapter := &pluginDownloadContextAdapter{db: database}
	page, err := adapter.ListDownloadHistory(ctx, pluginsdk.ListDownloadHistoryRequest{
		SubscribeID: subID,
		Page:        1,
		Count:       20,
	})
	if err != nil {
		t.Fatalf("ListDownloadHistory failed: %v", err)
	}
	if page.Total != 7 || len(page.Items) != 7 {
		t.Fatalf("期望返回 7 条下载历史，实际 total=%d len=%d", page.Total, len(page.Items))
	}

	byTitle := make(map[string]pluginsdk.DownloadHistoryItem, len(page.Items))
	for _, it := range page.Items {
		byTitle[it.Title] = it
	}

	// 验证 Row1：列值优先、仅保留白名单键、敏感键全剥离
	r1 := byTitle["Row1-ColPriority"]
	if r1.EpisodeGroup != "grp-col-primary" {
		t.Fatalf("Row1 应优先使用 episode_group 列值，实际=%q", r1.EpisodeGroup)
	}
	if len(r1.Note) != 2 || r1.Note["source"] != "Subscribe|441" || r1.Note["episode_group"] != "grp-note-secondary" {
		t.Fatalf("Row1 Note 白名单过滤异常: %+v", r1.Note)
	}
	for _, forbidden := range []string{"cookie", "passkey", "token", "authorization", "enclosure", "url", "secret", "local_path"} {
		if _, leaked := r1.Note[forbidden]; leaked {
			t.Fatalf("Row1 Note 泄露非白名单键 %q: %+v", forbidden, r1.Note)
		}
	}

	// 验证 Row2：列为空时回填 note["episode_group"]
	r2 := byTitle["Row2-FallbackFromNote"]
	if r2.EpisodeGroup != "grp-from-note" {
		t.Fatalf("Row2 列为空时应回填 note.episode_group，实际=%q", r2.EpisodeGroup)
	}
	if len(r2.Note) != 2 || r2.Note["source"] != "Archive|Legacy" || r2.Note["episode_group"] != "grp-from-note" {
		t.Fatalf("Row2 Note 异常: %+v", r2.Note)
	}

	// 验证 Row3..Row6：安全降级为 nil，且 JSON 不输出空 note
	for _, name := range []string{"Row3-NullNote", "Row4-EmptyNote", "Row5-MalformedJSON", "Row6-OnlySensitiveOrInvalid"} {
		it := byTitle[name]
		if it.Note != nil {
			t.Fatalf("%s 期望 Note=nil，实际=%+v", name, it.Note)
		}
		rawJSON, mErr := json.Marshal(it)
		if mErr != nil {
			t.Fatalf("marshal %s: %v", name, mErr)
		}
		if strings.Contains(string(rawJSON), `"note"`) {
			t.Fatalf("%s Note 为 nil 时应通过 omitempty 省略，实际=%s", name, string(rawJSON))
		}
	}
	if byTitle["Row3-NullNote"].EpisodeGroup != "grp-only-col" {
		t.Fatalf("Row3 EpisodeGroup 异常: %q", byTitle["Row3-NullNote"].EpisodeGroup)
	}

	// 验证 Row7：source 中的 URL、passkey、内网 IP 与 Bearer 令牌全部脱敏
	r7 := byTitle["Row7-SanitizeSourceValue"]
	src, _ := r7.Note["source"].(string)
	if src == "" {
		t.Fatalf("Row7 期望保留脱敏后的 source，实际 Note=%+v", r7.Note)
	}
	for _, secret := range []string{"private.example.test", "sec888", "10.2.3.4", "btok777"} {
		if strings.Contains(src, secret) {
			t.Fatalf("Row7 source 泄露敏感片段 %q: %q", secret, src)
		}
	}
}
