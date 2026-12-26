package pluginhost_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

type memSysConfigStore struct {
	mu   sync.RWMutex
	data map[string]any
}

func newMemSysConfigStore() *memSysConfigStore {
	return &memSysConfigStore{data: make(map[string]any)}
}

func (s *memSysConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *memSysConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *memSysConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]any, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out, nil
}

func newIssue362TestManager(t *testing.T, store *memSysConfigStore, officialURL string) *pluginhost.Manager {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := pluginhost.Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		CoreVersion:               "v2.0.0-go",
		AllowLocalRegistryForTest: true,
	}
	if officialURL != "" {
		cfg.OfficialRegistryURL = officialURL
	}
	var caps pluginhost.Capabilities
	if store != nil {
		caps.SystemConfig = store
	}
	mgr, err := pluginhost.NewManager(cfg, caps)
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Shutdown(context.Background())
	})
	return mgr
}

func TestIssue362_MultipleRegistryJSONSourcesWithoutIDCoexist(t *testing.T) {
	ctx := context.Background()
	mgr := newIssue362TestManager(t, nil, "")

	url1 := "https://raw.githubusercontent.com/owner1/repo1/main/registry.json"
	url2 := "https://raw.githubusercontent.com/owner2/repo2/main/registry.json"
	url3 := "https://raw.githubusercontent.com/owner1/repo1/dev/registry.json"
	urlLong := "https://example.com/" + strings.Repeat("very-long-segment-", 6) + "/registry.json"

	added1, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{Name: "仓库一", URL: url1})
	if err != nil {
		t.Fatalf("添加第一个自定义源失败: %v", err)
	}
	added2, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{Name: "仓库二", URL: url2})
	if err != nil {
		t.Fatalf("添加第二个自定义源失败: %v", err)
	}
	added3, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{Name: "仓库一开发分支", URL: url3})
	if err != nil {
		t.Fatalf("添加同仓库不同分支源失败: %v", err)
	}
	addedLong, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{URL: urlLong})
	if err != nil {
		t.Fatalf("添加超长路径自定义源失败: %v", err)
	}

	validIDRe := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	ids := []string{added1.ID, added2.ID, added3.ID, addedLong.ID}
	seenIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if !validIDRe.MatchString(id) {
			t.Fatalf("自动生成的插件源 ID 不满足路由安全字符集与长度约束: %q", id)
		}
		if _, dup := seenIDs[id]; dup {
			t.Fatalf("不同插件源生成了重复 ID: %q (all=%v)", id, ids)
		}
		seenIDs[id] = struct{}{}
	}
	if !strings.HasPrefix(added1.ID, "owner1-repo1-") {
		t.Fatalf("期望保留可读前缀 owner1-repo1-，实际 ID=%q", added1.ID)
	}
	if !strings.HasPrefix(added2.ID, "owner2-repo2-") {
		t.Fatalf("期望保留可读前缀 owner2-repo2-，实际 ID=%q", added2.ID)
	}

	// 验证稳定性：同一 URL 再次校验必须产出完全相同的 ID
	revalidated, err := mgr.ValidateRegistrySource(ctx, pluginhost.RegistrySource{URL: url1})
	if err != nil {
		t.Fatalf("重复校验失败: %v", err)
	}
	if revalidated.ID != added1.ID {
		t.Fatalf("自动 ID 不稳定: first=%q second=%q", added1.ID, revalidated.ID)
	}

	// 验证列表完整保留全部自定义源（official + 4 个自定义源）
	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries 失败: %v", err)
	}
	if len(regs) != 5 {
		t.Fatalf("期望列表包含 5 个源（official + 4 自定义），实际 %d: %+v", len(regs), regs)
	}
	foundURLs := make(map[string]string, len(regs))
	for _, r := range regs {
		foundURLs[r.URL] = r.ID
	}
	for _, want := range []struct {
		url string
		id  string
	}{
		{url1, added1.ID},
		{url2, added2.ID},
		{url3, added3.ID},
		{urlLong, addedLong.ID},
	} {
		if gotID := foundURLs[want.url]; gotID != want.id {
			t.Fatalf("URL %q 在列表中的 ID 异常: got=%q want=%q", want.url, gotID, want.id)
		}
	}
}

func TestIssue362_NormalizedURLDeduplicationIdempotent(t *testing.T) {
	ctx := context.Background()
	mgr := newIssue362TestManager(t, nil, "")

	url1 := "https://raw.githubusercontent.com/owner1/repo1/main/registry.json"
	url2 := "https://raw.githubusercontent.com/owner2/repo2/main/registry.json"

	first, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{Name: "社区源一", URL: url1})
	if err != nil {
		t.Fatalf("添加第一个源失败: %v", err)
	}
	second, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{Name: "社区源二", URL: url2})
	if err != nil {
		t.Fatalf("添加第二个源失败: %v", err)
	}

	// 以大写域名 + 默认端口 :443 + 尾随斜杠 + fragment 重复添加（未传 ID、未传 Name）
	dupVariant := "HTTPS://RAW.GITHUBUSERCONTENT.COM:443/owner1/repo1/main/registry.json/#anchor"
	again, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{URL: dupVariant})
	if err != nil {
		t.Fatalf("同规范化 URL 幂等重提失败: %v", err)
	}
	if again.ID != first.ID {
		t.Fatalf("同规范化 URL 判重后应保持原 ID=%q，实际=%q", first.ID, again.ID)
	}
	if again.Name != "社区源一" {
		t.Fatalf("未显式传 Name 幂等重提时应保留既有名称 '社区源一'，实际=%q", again.Name)
	}

	// 显式更新同一 URL 的名称与启用状态，不得新增重复条目也不得影响第二个源
	disabled := false
	updated, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		Name:            "社区源一-已更新",
		URL:             url1 + "/",
		Enabled:         false,
		EnabledOverride: &disabled,
	})
	if err != nil {
		t.Fatalf("同规范化 URL 显式更新失败: %v", err)
	}
	if updated.ID != first.ID || updated.Name != "社区源一-已更新" || updated.Enabled {
		t.Fatalf("同规范化 URL 更新结果异常: %+v", updated)
	}

	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries 失败: %v", err)
	}
	if len(regs) != 3 {
		t.Fatalf("同 URL 重复添加不应产生重复条目，期望 3 条（official + 2 自定义），实际 %d: %+v", len(regs), regs)
	}
	byID := make(map[string]pluginhost.RegistrySource, len(regs))
	for _, r := range regs {
		byID[r.ID] = r
	}
	if got, ok := byID[second.ID]; !ok || got.URL != url2 || !got.Enabled {
		t.Fatalf("第二个自定义源被误伤: %+v", got)
	}
}

func TestIssue362_ExplicitIDConflictProtectionAndValidation(t *testing.T) {
	ctx := context.Background()
	officialURL := "https://example.com/official/registry.json"
	mgr := newIssue362TestManager(t, nil, officialURL)

	urlA := "https://example.com/owner1/repo1/registry.json"
	urlB := "https://example.com/owner2/repo2/registry.json"

	if _, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:   "team-a",
		Name: "Team A",
		URL:  urlA,
	}); err != nil {
		t.Fatalf("添加显式 ID 源 team-a 失败: %v", err)
	}

	// 1. 显式相同 ID 但不同 URL -> 必须返回 ErrRegistryConflict 且不覆盖原源
	for _, conflictID := range []string{"team-a", "TEAM-A"} {
		_, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
			ID:   conflictID,
			Name: "Hijack",
			URL:  urlB,
		})
		if !errors.Is(err, pluginhost.ErrRegistryConflict) {
			t.Fatalf("显式冲突 ID %q 指向不同 URL 应返回 ErrRegistryConflict，实际 err=%v", conflictID, err)
		}
	}

	// 2. 显式 ID 为 official（含大小写变体）-> 返回 ErrRegistryConflict
	for _, offID := range []string{"official", "Official"} {
		_, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
			ID:  offID,
			URL: urlB,
		})
		if !errors.Is(err, pluginhost.ErrRegistryConflict) {
			t.Fatalf("显式使用内置源 ID %q 应返回 ErrRegistryConflict，实际 err=%v", offID, err)
		}
	}

	// 3. 使用与内置官方源相同的规范化 URL -> 返回 ErrRegistryConflict
	if _, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		URL: "HTTPS://EXAMPLE.COM:443/official/registry.json/",
	}); !errors.Is(err, pluginhost.ErrRegistryConflict) {
		t.Fatalf("重复添加内置官方源 URL 应返回 ErrRegistryConflict，实际 err=%v", err)
	}

	// 4. 显式新 ID 指向已被其他源占用的规范化 URL -> 返回 ErrRegistryConflict，不产生重复条目
	if _, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:  "team-a-alias",
		URL: "https://EXAMPLE.COM/owner1/repo1/registry.json/",
	}); !errors.Is(err, pluginhost.ErrRegistryConflict) {
		t.Fatalf("显式新 ID 指向已存在 URL 应返回 ErrRegistryConflict，实际 err=%v", err)
	}

	// 5. SaveRegistryAndProxy 冲突时必须原子失败，不得写入 download_proxy
	proxy := "https://proxy.example.com/"
	if _, err := mgr.SaveRegistryAndProxy(ctx, &pluginhost.RegistrySource{
		ID:  "team-a",
		URL: urlB,
	}, &proxy); !errors.Is(err, pluginhost.ErrRegistryConflict) {
		t.Fatalf("SaveRegistryAndProxy 冲突应返回 ErrRegistryConflict，实际 err=%v", err)
	}
	if _, savedProxy, err := mgr.ListRegistries(ctx); err != nil || savedProxy != "" {
		t.Fatalf("冲突中止后不应写入 download_proxy，实际 proxy=%q err=%v", savedProxy, err)
	}

	// 6. 非法路由字符 ID 必须被拒绝（非冲突类错误）
	for _, badID := range []string{"../evil", "a/b", "bad.id", "-leading-dash"} {
		_, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
			ID:  badID,
			URL: urlB,
		})
		if err == nil || errors.Is(err, pluginhost.ErrRegistryConflict) {
			t.Fatalf("非法格式 ID %q 应返回校验错误而非 nil/冲突，实际 err=%v", badID, err)
		}
	}

	// 7. 同 ID + 同规范化 URL 允许合法幂等更新
	disabled := false
	updated, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:              "team-a",
		Name:            "Team A Updated",
		URL:             urlA + "/",
		Enabled:         false,
		EnabledOverride: &disabled,
	})
	if err != nil {
		t.Fatalf("同 ID 同 URL 合法更新失败: %v", err)
	}
	if updated.ID != "team-a" || updated.Name != "Team A Updated" || updated.Enabled {
		t.Fatalf("同 ID 同 URL 更新结果异常: %+v", updated)
	}

	// 复核持久化列表：仅 official + team-a，且 team-a 未被覆盖为 urlB
	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries 失败: %v", err)
	}
	if len(regs) != 2 {
		t.Fatalf("期望 2 条源，实际 %d: %+v", len(regs), regs)
	}
	if regs[1].ID != "team-a" || regs[1].URL != urlA {
		t.Fatalf("原源 team-a 不应被覆写，实际: %+v", regs[1])
	}
}

func TestIssue362_LegacyRegistryIDCoexistenceSyncAndDelete(t *testing.T) {
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("/owner1/repo1/main/registry.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version": 1,
			"name":           "LegacyOwner1",
			"plugins":        []any{},
		})
	})
	mux.HandleFunc("/owner2/repo2/main/registry.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version": 1,
			"name":           "NewOwner2",
			"plugins":        []any{},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	legacyURL := srv.URL + "/owner1/repo1/main/registry.json"
	newURL := srv.URL + "/owner2/repo2/main/registry.json"

	// 预置历史已持久化为旧 ID "registry" 的存量插件源
	store := newMemSysConfigStore()
	if err := store.SetConfig(ctx, "PluginRegistries", []pluginhost.RegistrySource{
		{
			ID:      "registry",
			Name:    "存量历史源",
			URL:     legacyURL,
			Enabled: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	mgr := newIssue362TestManager(t, store, srv.URL+"/missing-official/registry.json")

	// 1. 存量源正常加载与展示
	regs, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries 失败: %v", err)
	}
	if len(regs) != 2 || regs[1].ID != "registry" || regs[1].URL != legacyURL {
		t.Fatalf("存量旧 ID 源加载异常: %+v", regs)
	}

	// 2. 添加第二个不同仓库的 registry.json 源（不传 ID），应与存量 "registry" 共存
	addedNew, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		Name: "新仓库源",
		URL:  newURL,
	})
	if err != nil {
		t.Fatalf("添加新自定义源失败: %v", err)
	}
	if addedNew.ID == "registry" {
		t.Fatalf("新源 ID 不得与存量旧 ID 'registry' 碰撞")
	}

	// 3. 再次提交存量源的相同 URL（不传 ID），应保留存量旧 ID "registry" 且不重复
	reAddedLegacy, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		URL: legacyURL + "/",
	})
	if err != nil {
		t.Fatalf("幂等重提存量源 URL 失败: %v", err)
	}
	if reAddedLegacy.ID != "registry" || reAddedLegacy.Name != "存量历史源" {
		t.Fatalf("幂等重提存量源应保留原 ID 与名称，实际: %+v", reAddedLegacy)
	}

	// 4. 目录同步同时覆盖存量源与新源
	cat, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("FetchCatalog 失败: %v", err)
	}
	synced := make(map[string]pluginhost.RegistryFetchStatus, len(cat.Registries))
	for _, st := range cat.Registries {
		synced[st.RegistryID] = st
	}
	if st, ok := synced["registry"]; !ok || st.Error != "" {
		t.Fatalf("存量旧 ID 源同步异常: ok=%v status=%+v", ok, st)
	}
	if st, ok := synced[addedNew.ID]; !ok || st.Error != "" {
		t.Fatalf("新源同步异常: ok=%v status=%+v", ok, st)
	}

	// 5. 按旧 ID 删除存量源，新源完好保留
	if err := mgr.RemoveRegistry(ctx, "registry"); err != nil {
		t.Fatalf("按旧 ID 删除存量源失败: %v", err)
	}
	regsAfter, _, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatalf("ListRegistries 失败: %v", err)
	}
	if len(regsAfter) != 2 || regsAfter[1].ID != addedNew.ID {
		t.Fatalf("删除存量源后应仅剩 official 与新源 %q，实际: %+v", addedNew.ID, regsAfter)
	}
}
