package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue441StubDownloadHistoryGW struct {
	items []pluginsdk.DownloadHistoryItem
}

func (g *issue441StubDownloadHistoryGW) ListDownloadHistory(_ context.Context, req pluginsdk.ListDownloadHistoryRequest) (*pluginsdk.DownloadHistoryPage, error) {
	return &pluginsdk.DownloadHistoryPage{
		Items: g.items,
		Total: len(g.items),
		Page:  req.Page,
		Count: req.Count,
	}, nil
}

func TestIssue441_SanitizeDownloadHistoryNoteAndEpisodeGroupHelpers(t *testing.T) {
	// 1. 白名单保留 + 大小写变体规范化（规范小写键优先）+ 敏感键彻底剥离
	got := SanitizeDownloadHistoryNote(map[string]any{
		"source":        "  Subscribe|12  ",
		"Source":        "IgnoredDuplicate",
		"EPISODE_GROUP": "  grp-case-norm  ",
		"cookie":        "uid=1; pass=xyz",
		"passkey":       "pk123",
		"token":         "tok123",
		"authorization": "Bearer secret123",
		"enclosure":     "https://private.example.test/download.php?passkey=pk123",
		"url":           "https://private.example.test/torrent/1",
		"secret":        "my-secret",
		"nested":        map[string]any{"a": "b"},
	})
	if len(got) != 2 || got["source"] != "Subscribe|12" || got["episode_group"] != "grp-case-norm" {
		t.Fatalf("SanitizeDownloadHistoryNote 结果不符: %+v", got)
	}

	// 2. 空值、纯敏感键、非法类型、本机路径均返回 nil
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"null", "null"},
		{"array", `["a","b"]`},
		{"plain_text", "legacy-note"},
		{"malformed", `{"source":"ok"`},
		{"only_forbidden", `{"cookie":"x","passkey":"y","url":"https://a.example.test"}`},
		{"non_string_values", `{"source":123,"episode_group":["g1"]}`},
		{"local_path_value", `{"source":"/etc/passwd","episode_group":"/var/run/secret.sock"}`},
	} {
		if res := ParseAndSanitizeDownloadHistoryNote(tc.raw); res != nil {
			t.Fatalf("用例 %s 期望返回 nil，实际=%+v", tc.name, res)
		}
	}

	// 3. 超长截断（<= maxDownloadMetaRunes）
	longSrc := strings.Repeat("a", maxDownloadMetaRunes+50)
	trunc := SanitizeDownloadHistoryNote(map[string]any{"source": longSrc})
	if len([]rune(trunc["source"].(string))) != maxDownloadMetaRunes {
		t.Fatalf("超长 source 应截断至 %d 字符，实际=%d", maxDownloadMetaRunes, len([]rune(trunc["source"].(string))))
	}

	// 4. EpisodeGroup 解析语义：列优先；列空时仅回填合法无占位符的 note["episode_group"]
	if eg := ResolveDownloadHistoryEpisodeGroup("grp-col", map[string]any{"episode_group": "grp-note"}); eg != "grp-col" {
		t.Fatalf("列值应优先于 note，实际=%q", eg)
	}
	if eg := ResolveDownloadHistoryEpisodeGroup("", map[string]any{"episode_group": "grp-note"}); eg != "grp-note" {
		t.Fatalf("列为空时应回填 note.episode_group，实际=%q", eg)
	}
	// 若 note["episode_group"] 原本是 URL 被脱敏成 [redacted-url]，不应回填为合法 EpisodeGroup
	dirtyNote := SanitizeDownloadHistoryNote(map[string]any{
		"episode_group": "https://private.example.test/download.php?passkey=abc",
	})
	if eg := ResolveDownloadHistoryEpisodeGroup("", dirtyNote); eg != "" {
		t.Fatalf("被脱敏为占位符的 note.episode_group 不应回填为 EpisodeGroup，实际=%q", eg)
	}
}

func TestIssue441_HostBridgeDownloadHistoryDoubleSanitization(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	_ = os.MkdirAll(cfgDir, 0o755)

	subID := int64(77)
	gw := &issue441StubDownloadHistoryGW{
		items: []pluginsdk.DownloadHistoryItem{
			{
				ID:           1,
				Type:         "电视剧",
				Title:        "Bridge Show A",
				TMDBID:       1001,
				Seasons:      "S01",
				Episodes:     "E01",
				EpisodeGroup: "  grp-bridge-1  ",
				DownloadHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SubscribeID:  &subID,
				Note: map[string]any{
					"source":        "Subscribe|77",
					"episode_group": "grp-note-ignored",
					"cookie":        "session=leak_cookie",
					"passkey":       "leak_passkey",
					"token":         "leak_token",
					"authorization": "Bearer leak_bearer",
					"enclosure":     "https://private.example.test/download.php?passkey=leak_enclosure",
					"url":           "https://private.example.test/item/1",
					"secret":        "leak_secret",
				},
			},
			{
				ID:           2,
				Type:         "电视剧",
				Title:        "Bridge Show B",
				TMDBID:       1002,
				EpisodeGroup: "",
				DownloadHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				SubscribeID:  &subID,
				Note: map[string]any{
					"source":        "Archive https://private.example.test/download.php?passkey=leak_url_pk 10.9.8.7",
					"episode_group": "grp-fallback-2",
					"passkey":       "drop_me",
				},
			},
			{
				ID:           3,
				Type:         "电影",
				Title:        "Bridge Movie C",
				TMDBID:       1003,
				DownloadHash: "cccccccccccccccccccccccccccccccccccccccc",
				Note: map[string]any{
					"cookie":  "only_sensitive",
					"passkey": "only_sensitive",
				},
			},
		},
	}

	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{DownloadHistory: gw},
		[]string{pluginsdk.PermDownloaderRead},
		[]string{pluginsdk.PermDownloaderRead},
	)

	// 1. 原始 HTTP 响应校验：严禁泄露任何敏感键/值，且空 note 不序列化为 {}
	code, rawBody := doPhase2RawUDS(t, sockPath, token, http.MethodGet, "/host/v1/download/history?subscribe_id=77", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /host/v1/download/history 期望 200，实际 %d body=%s", code, string(rawBody))
	}
	bodyStr := string(rawBody)
	for _, leak := range []string{
		"leak_cookie", "leak_passkey", "leak_token", "leak_bearer",
		"leak_enclosure", "leak_secret", "leak_url_pk", "private.example.test",
		"10.9.8.7", "only_sensitive", `"cookie"`, `"passkey"`, `"enclosure"`, `"authorization"`,
	} {
		if strings.Contains(bodyStr, leak) {
			t.Fatalf("Host Bridge 响应泄露敏感内容 %q: %s", leak, bodyStr)
		}
	}
	if strings.Contains(bodyStr, `"note":{}`) {
		t.Fatalf("脱敏为空的 note 必须省略，严禁输出空对象 {}: %s", bodyStr)
	}

	// 2. 通过 HostClient 解码往返校验字段完整性
	cli := pluginsdk.NewHostClient(sockPath, token)
	page, err := cli.ListDownloadHistory(context.Background(), pluginsdk.ListDownloadHistoryRequest{SubscribeID: 77})
	if err != nil {
		t.Fatalf("HostClient.ListDownloadHistory 失败: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("期望 3 条记录，实际 %d", len(page.Items))
	}

	it1 := page.Items[0]
	if it1.EpisodeGroup != "grp-bridge-1" {
		t.Fatalf("item1 EpisodeGroup 异常: %q", it1.EpisodeGroup)
	}
	if len(it1.Note) != 2 || it1.Note["source"] != "Subscribe|77" || it1.Note["episode_group"] != "grp-note-ignored" {
		t.Fatalf("item1 Note 异常: %+v", it1.Note)
	}

	it2 := page.Items[1]
	if it2.EpisodeGroup != "grp-fallback-2" {
		t.Fatalf("item2 期望从 note.episode_group 回填，实际=%q", it2.EpisodeGroup)
	}
	src2, _ := it2.Note["source"].(string)
	if !strings.HasPrefix(src2, "Archive ") || !strings.Contains(src2, "[redacted-url]") || !strings.Contains(src2, "[redacted-ip]") {
		t.Fatalf("item2 source 脱敏不符预期: %q", src2)
	}

	it3 := page.Items[2]
	if it3.Note != nil || it3.EpisodeGroup != "" {
		t.Fatalf("item3 期望 Note=nil 且 EpisodeGroup=''，实际 Note=%+v EG=%q", it3.Note, it3.EpisodeGroup)
	}

	// 二次确认原始 JSON 中第 3 条不含 "note" 键
	var rawPage struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rawBody, &rawPage); err != nil {
		t.Fatalf("unmarshal rawPage: %v", err)
	}
	if _, hasNote := rawPage.Items[2]["note"]; hasNote {
		t.Fatalf("item3 不应序列化 note 键: %+v", rawPage.Items[2])
	}
}
