package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func openCategoryTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "category_builtin.db"),
	})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate db failed: %v", err)
	}
	return database
}

func TestLoadCategoryMatcherOnStartup_BuiltinNoDiskWrite(t *testing.T) {
	ctx := context.Background()
	database := openCategoryTestDB(t)
	cfgDir := t.TempDir()

	m, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatalf("LoadCategoryMatcherOnStartup failed: %v", err)
	}
	if m.Source() != metainfo.CategorySourceBuiltin {
		t.Fatalf("全新安装应返回 builtin，实际=%q", m.Source())
	}
	if _, statErr := os.Stat(filepath.Join(cfgDir, "category.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("全新安装不应自动向磁盘写入 category.yaml，statErr=%v", statErr)
	}
	// 验证与内置标准默认一致（含现场、欧美漫、纪录片、综艺）
	cfg := m.Config()
	if len(cfg.Movie) != 4 || len(cfg.TV) != 8 {
		t.Fatalf("内置标准预设条数异常: movie=%d tv=%d", len(cfg.Movie), len(cfg.TV))
	}
}

func TestLoadCategoryMatcherOnStartup_AutoMigrateLegacyDiskYAMLOnce(t *testing.T) {
	ctx := context.Background()
	database := openCategoryTestDB(t)
	cfgDir := t.TempDir()
	legacyFile := filepath.Join(cfgDir, "category.yaml")
	legacyYAML := `movie:
  电影/华语电影:
    original_language: 'zh,cn'
  电影/外语电影:
tv:
  剧集/国漫:
    genre_ids: '16'
    origin_country: 'CN,TW,HK'
  剧集/其他:
`
	if err := os.WriteFile(legacyFile, []byte(legacyYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 首次启动：自动迁移至 DB CategoryConfig，并保留原磁盘文件
	m1, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatalf("首次迁移启动失败: %v", err)
	}
	if m1.Source() != metainfo.CategorySourceMigratedYAML {
		t.Fatalf("首次迁移来源应为 migrated_yaml，实际=%q", m1.Source())
	}
	if got := m1.MatchMediaInfo(&domain.MediaInfo{Type: domain.MediaTypeMovie, OriginalLanguage: "zh"}); got != "电影/华语电影" {
		t.Fatalf("迁移后匹配失败: got=%q", got)
	}
	if _, err := os.Stat(legacyFile); err != nil {
		t.Fatalf("原存量磁盘 category.yaml 应完好保留以便回退: %v", err)
	}
	if raw, ok, err := database.GetConfig(ctx, CategoryConfigKey); err != nil || !ok || raw == nil {
		t.Fatalf("迁移后应已写入 DB CategoryConfig: ok=%v err=%v", ok, err)
	}

	// 修改磁盘文件甚至删除磁盘文件，二次启动仍以 DB CategoryConfig 为单一真源
	_ = os.Remove(legacyFile)
	m2, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatalf("二次启动失败: %v", err)
	}
	if m2.Source() != metainfo.CategorySourceDB {
		t.Fatalf("二次启动应来自 db，实际=%q", m2.Source())
	}
	if got := m2.MatchMediaInfo(&domain.MediaInfo{Type: domain.MediaTypeTV, GenreIDs: []int{16}, OriginCountry: []string{"CN"}}); got != "剧集/国漫" {
		t.Fatalf("二次启动 DB 真源匹配失败: got=%q", got)
	}
}

func TestLoadCategoryMatcherOnStartup_BrokenLegacyDiskFallsBackBuiltin(t *testing.T) {
	ctx := context.Background()
	database := openCategoryTestDB(t)
	cfgDir := t.TempDir()
	brokenFile := filepath.Join(cfgDir, "category.yaml")
	brokenContent := ":::corrupted-yaml:::\nmovie: 123\n"
	if err := os.WriteFile(brokenFile, []byte(brokenContent), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatalf("损坏存量文件应安全回退而不报错: %v", err)
	}
	if m.Source() != metainfo.CategorySourceBuiltin {
		t.Fatalf("损坏存量文件应回退 builtin，实际=%q", m.Source())
	}
	rawDisk, _ := os.ReadFile(brokenFile)
	if string(rawDisk) != brokenContent {
		t.Fatalf("不应覆写损坏的原磁盘文件")
	}
}

func TestLoadCategoryMatcherOnStartup_UpgradesLegacyDBCategoryYAML(t *testing.T) {
	ctx := context.Background()
	database := openCategoryTestDB(t)
	cfgDir := t.TempDir()
	oldYAML := "movie:\n  自定电影:\n    genre_ids: '28'\ntv:\n  自定剧集:\n"
	if err := database.SetConfig(ctx, CategoryYAMLConfigKey, oldYAML); err != nil {
		t.Fatal(err)
	}

	m, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatalf("历史 DB CategoryYAML 升级加载失败: %v", err)
	}
	if m.Source() != metainfo.CategorySourceDB {
		t.Fatalf("历史 DB 升级后 source 应为 db，实际=%q", m.Source())
	}
	if len(m.Config().Movie) != 1 || m.Config().Movie[0].Name != "自定电影" {
		t.Fatalf("未读取到历史 DB CategoryYAML: %+v", m.Config())
	}
	// 应已同步升级写入 CategoryConfig
	if raw, ok, err := database.GetConfig(ctx, CategoryConfigKey); err != nil || !ok || raw == nil {
		t.Fatalf("历史 DB CategoryYAML 应自动升级写入 CategoryConfig")
	}
}

func TestCategoryStructuredAPI_SaveReloadStrmBoundaryAndEvent(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	libRoot := filepath.Join(tmpDir, "library")
	strmRoot := filepath.Join(tmpDir, "strm")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(libRoot, 0o755)
	_ = os.MkdirAll(strmRoot, 0o755)

	database := openCategoryTestDB(t)
	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "media-lib",
			"storage":                 "local",
			"download_path":           filepath.Join(tmpDir, "downloads"),
			"library_storage":         "local",
			"library_path":            libRoot,
			"library_type_folder":     false,
			"library_category_folder": true,
		},
	})

	catMatcher, err := LoadCategoryMatcherOnStartup(ctx, database, cfgDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(16)
	updatedCh := make(chan string, 4)
	unsub := bus.Subscribe(domain.EventConfigUpdated, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			if k, ok := m["key"].(string); ok {
				updatedCh <- k
			}
		}
	})
	defer unsub()

	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/Media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "builtin-cat-secret",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)

	srv := NewServer(Dependencies{
		DB:              database,
		Bus:             bus,
		CategoryMatcher: catMatcher,
		StrmWriter:      writer,
		DefaultStrmRoot: strmRoot,
	})

	// 1. GET /api/v1/media/category/presets 返回内置预设与元字典
	presetRec := httptest.NewRecorder()
	srv.handleMediaCategoryPresets(presetRec, httptest.NewRequest(http.MethodGet, "/api/v1/media/category/presets", nil))
	if presetRec.Code != http.StatusOK || !strings.Contains(presetRec.Body.String(), `"standard"`) || !strings.Contains(presetRec.Body.String(), `"anime"`) {
		t.Fatalf("GET /media/category/presets 异常: code=%d body=%s", presetRec.Code, presetRec.Body.String())
	}

	// 2. GET /api/v1/media/category/config 初始返回 builtin + movie_rules / tv_rules / movie_order / tv_order
	cfgRec := httptest.NewRecorder()
	srv.handleMediaCategoryConfig(cfgRec, httptest.NewRequest(http.MethodGet, "/api/v1/media/category/config", nil))
	if cfgRec.Code != http.StatusOK || !strings.Contains(cfgRec.Body.String(), `"source":"builtin"`) || !strings.Contains(cfgRec.Body.String(), `"movie_rules"`) {
		t.Fatalf("GET /media/category/config 初始响应异常: code=%d body=%s", cfgRec.Code, cfgRec.Body.String())
	}

	// 3. PUT /api/v1/media/category/config 保存含多级 / 路径与高级条件的有序规则
	savePayload := map[string]any{
		"movie_rules": []map[string]any{
			{"name": "电影/华语经典", "conditions": map[string]string{"original_language": "zh,cn", "release_year": "1990-2010", "adult": "false"}},
			{"name": "电影/其他"},
		},
		"tv_rules": []map[string]any{
			{"name": "动漫/日本新番", "conditions": map[string]string{"genre_ids": "16", "origin_country": "JP"}},
			{"name": "剧集/综合"},
		},
	}
	bodyBytes, _ := json.Marshal(savePayload)
	putRec := httptest.NewRecorder()
	srv.handleMediaCategorySaveConfig(putRec, httptest.NewRequest(http.MethodPut, "/api/v1/media/category/config", bytes.NewReader(bodyBytes)))
	if putRec.Code != http.StatusOK || !strings.Contains(putRec.Body.String(), `"source":"db"`) {
		t.Fatalf("PUT /media/category/config 失败: code=%d body=%s", putRec.Code, putRec.Body.String())
	}

	// 不应落盘创建 category.yaml
	if _, statErr := os.Stat(filepath.Join(cfgDir, "category.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("结构化保存不应写入磁盘 category.yaml")
	}

	// 内存即时热重载 + 兼容接口 GET /raw 与 GET /system/category 实时一致
	if got := catMatcher.MatchMediaInfo(&domain.MediaInfo{
		Type:             domain.MediaTypeMovie,
		OriginalLanguage: "zh",
		Year:             "2005",
		Extra:            map[string]any{"adult": false},
	}); got != "电影/华语经典" {
		t.Fatalf("结构化保存后热重载匹配失败: got=%q", got)
	}
	rawRec := httptest.NewRecorder()
	srv.handleMediaCategoryRaw(rawRec, httptest.NewRequest(http.MethodGet, "/api/v1/media/category/config/raw", nil))
	if !strings.Contains(rawRec.Body.String(), "动漫/日本新番") || !strings.Contains(rawRec.Body.String(), "1990-2010") {
		t.Fatalf("GET /raw 未实时同步结构化保存内容: %s", rawRec.Body.String())
	}

	// 验证 STRM 保护边界已同步更新，删除空剧集目录不误删「动漫/日本新番」与中间级「动漫」
	relStrm, err := domain.NewMediaRelPath("动漫/日本新番/Sample Anime (2025)/Season 1/Sample Anime - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	wRes, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:  relStrm,
		StorageSlug:   "u115",
		RemoteFileID:  "fid-cat-1",
		PickCode:      "pc-cat-1",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.SafeDeleteStrm(ctx, wRes.StrmPath); err != nil {
		t.Fatalf("SafeDeleteStrm failed: %v", err)
	}
	for _, keep := range []string{
		filepath.Join(strmRoot, "动漫"),
		filepath.Join(strmRoot, "动漫", "日本新番"),
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("结构化保存后 STRM 多级分类目录边界应受保护(%s): %v", keep, err)
		}
	}

	// 验证广播了 EventConfigUpdated(CategoryConfig)
	select {
	case gotKey := <-updatedCh:
		if gotKey != CategoryConfigKey {
			t.Fatalf("期望广播 EventConfigUpdated(%s)，实际=%q", CategoryConfigKey, gotKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 EventConfigUpdated(%s) 超时", CategoryConfigKey)
	}

	// 4. 非法多级路径或重名规则返回 400 且不破坏已有内存配置
	badPayload, _ := json.Marshal(map[string]any{
		"movie_rules": []map[string]any{{"name": "../evil"}},
	})
	badRec := httptest.NewRecorder()
	srv.handleMediaCategorySaveConfig(badRec, httptest.NewRequest(http.MethodPut, "/api/v1/media/category/config", bytes.NewReader(badPayload)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("非法多级路径应返回 400，实际=%d body=%s", badRec.Code, badRec.Body.String())
	}
	if len(catMatcher.Config().Movie) != 2 {
		t.Fatalf("非法请求后内存分类配置不应被破坏: %+v", catMatcher.Config())
	}
}
