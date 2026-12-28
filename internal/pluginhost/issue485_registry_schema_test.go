package pluginhost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue485_BuiltinOfficialRegistryMatchesSchema(t *testing.T) {
	var idx pluginsdk.RegistryIndex
	if err := json.Unmarshal(builtinOfficialRegistryJSON, &idx); err != nil {
		t.Fatalf("unmarshal builtin_official_registry.json failed: %v", err)
	}
	if err := idx.Validate(); err != nil {
		t.Fatalf("builtin_official_registry.json must satisfy RegistryIndex.Validate: %v", err)
	}
}

func TestIssue485_RegistrySchemaFailClosedAndMultiSourceIsolation(t *testing.T) {
	ctx := context.Background()
	platKey, err := CurrentPlatformKey()
	if err != nil {
		platKey = runtime.GOOS + "/" + runtime.GOARCH
	}
	validSHA := strings.Repeat("a", 64)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(pub)

	officialIdx := pluginsdk.RegistryIndex{
		SchemaVersion: pluginsdk.RegistrySchemaVersion,
		Name:          "官方测试源",
		UpdatedAt:     "2026-12-28T00:00:00Z",
		Plugins: []pluginsdk.RegistryPlugin{
			{
				ID:         "OfficialOk",
				Name:       "官方示例插件",
				Version:    "1.0.0",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/official-ok.tar.gz", SHA256: validSHA},
				},
			},
		},
	}
	officialJSON, err := json.Marshal(officialIdx)
	if err != nil {
		t.Fatal(err)
	}
	officialSig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, officialJSON)) + "\n")

	// 各类非法外部源（全部必须整源 fail-closed，返回 0 条且在 RegistryFetchStatus.Error 报清晰错误）
	invalidPayloads := map[string]string{
		"nested-manifest": `{"plugins":[{"manifest":{"id":"mock-plugin","name":"示例插件","version":"1.4.4","api_version":2},"package_url":"https://example.invalid/pkg.zip","sha256":"` + validSHA + `"}]}`,
		"empty-object":    `{}`,
		"bad-schema-ver":  `{"schema_version":2,"plugins":[]}`,
		"missing-plugins": `{"schema_version":1,"name":"NoPluginsField"}`,
		"empty-id":        `{"schema_version":1,"plugins":[{"id":"","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"` + platKey + `":{"url":"https://example.invalid/a.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
		"zero-api-ver":    `{"schema_version":1,"plugins":[{"id":"ZeroAPI","name":"示例插件","version":"1.0.0","api_version":0,"runtime":"binary","artifacts":{"` + platKey + `":{"url":"https://example.invalid/a.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
		"bad-artifact-url": `{"schema_version":1,"plugins":[{"id":"BadURL","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"` + platKey + `":{"url":"ftp://example.invalid/a.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
		"bad-sha256":      `{"schema_version":1,"plugins":[{"id":"BadSHA","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"` + platKey + `":{"url":"https://example.invalid/a.tar.gz","sha256":"not-a-64-hex"}}}]}` ,
		// 同源混合：第 1 条合法 + 第 2 条非法，仍必须整源 fail-closed（第 1 条亦不可泄漏）
		"partial-corrupt": `{"schema_version":1,"plugins":[{"id":"FirstValid","name":"首条合法","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"` + platKey + `":{"url":"https://example.invalid/ok.tar.gz","sha256":"` + validSHA + `"}}},{"id":"SecondBroken","name":"次条残缺","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{}}]}`,
	}

	validEmptyPayload := `{"schema_version":1,"name":"合法空源","plugins":[]}`
	validCommunityIdx := pluginsdk.RegistryIndex{
		SchemaVersion: pluginsdk.RegistrySchemaVersion,
		Name:          "合法社区源",
		Plugins: []pluginsdk.RegistryPlugin{
			{
				ID:         "CommunityOk",
				Name:       "社区合法插件",
				Version:    "1.2.0",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/community-ok.tar.gz", SHA256: validSHA},
				},
			},
		},
	}
	validCommunityJSON, _ := json.Marshal(validCommunityIdx)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/official/registry.json":
			_, _ = w.Write(officialJSON)
			return
		case "/official/registry.json.sig":
			_, _ = w.Write(officialSig)
			return
		case "/valid-empty/registry.json":
			_, _ = w.Write([]byte(validEmptyPayload))
			return
		case "/valid-community/registry.json":
			_, _ = w.Write(validCommunityJSON)
			return
		}
		for key, body := range invalidPayloads {
			if r.URL.Path == "/invalid/"+key+"/plugins.json" {
				_, _ = w.Write([]byte(body))
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		CoreVersion:               "v1.0.16",
		OfficialRegistryURL:       srv.URL + "/official/registry.json",
		OfficialPublicKey:         pubHex,
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "valid-empty",
		Name:    "合法空源",
		URL:     srv.URL + "/valid-empty/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry valid-empty failed: %v", err)
	}
	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "valid-community",
		Name:    "合法社区源",
		URL:     srv.URL + "/valid-community/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry valid-community failed: %v", err)
	}
	for key := range invalidPayloads {
		if _, err := mgr.AddRegistry(ctx, RegistrySource{
			ID:      "bad-" + key,
			Name:    "非法源-" + key,
			URL:     srv.URL + "/invalid/" + key + "/plugins.json",
			Enabled: true,
		}); err != nil {
			t.Fatalf("AddRegistry bad-%s failed: %v", key, err)
		}
	}

	cat, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("FetchCatalog should not hard-fail when partial sources have schema errors: %v", err)
	}

	statusByID := make(map[string]RegistryFetchStatus, len(cat.Registries))
	for _, st := range cat.Registries {
		statusByID[st.RegistryID] = st
	}

	// 1. 合法源（官方源、合法社区源、合法空源）不受任何非法源影响
	if st := statusByID[officialRegistryID]; st.Error != "" || !st.Verified || st.PluginCount != 1 {
		t.Fatalf("official registry should succeed cleanly, got %+v", st)
	}
	if st := statusByID["valid-community"]; st.Error != "" || st.PluginCount != 1 {
		t.Fatalf("valid-community registry should succeed cleanly, got %+v", st)
	}
	if st := statusByID["valid-empty"]; st.Error != "" || st.PluginCount != 0 {
		t.Fatalf("valid-empty registry should succeed with 0 plugins and no error, got %+v", st)
	}

	// 2. 所有非法源必须 fail-closed：记录 Schema 错误且 plugin_count=0
	for key := range invalidPayloads {
		id := "bad-" + key
		st, ok := statusByID[id]
		if !ok {
			t.Fatalf("missing registry status for %s", id)
		}
		if st.Error == "" || !strings.Contains(st.Error, "Neo-Go Registry Schema") {
			t.Fatalf("invalid source %s must record Neo-Go Registry Schema error, got %+v", id, st)
		}
		if st.PluginCount != 0 {
			t.Fatalf("invalid source %s must fail closed with PluginCount=0, got %+v", id, st)
		}
	}

	// 3. 聚合目录只能包含两个合法源的 2 条插件，严禁出现任何空白条目或 partial-corrupt 的首条插件
	if len(cat.Plugins) != 2 {
		t.Fatalf("expected exactly 2 valid catalog plugins, got %d: %+v", len(cat.Plugins), cat.Plugins)
	}
	seenIDs := map[string]bool{}
	for _, p := range cat.Plugins {
		if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Version) == "" {
			t.Fatalf("catalog must never contain blank plugin item: %+v", p)
		}
		seenIDs[p.ID] = true
	}
	if !seenIDs["OfficialOk"] || !seenIDs["CommunityOk"] {
		t.Fatalf("expected OfficialOk and CommunityOk in catalog, got %+v", seenIDs)
	}

	// 4. InspectInstall 命中非法源同样必须 fail-closed 返回 Schema 错误
	if _, err := mgr.InspectInstall(ctx, InspectInstallRequest{
		RegistryID: "bad-nested-manifest",
		PluginID:   "mock-plugin",
	}); err == nil || !strings.Contains(err.Error(), "Neo-Go Registry Schema") {
		t.Fatalf("InspectInstall against invalid schema source must fail closed, got err=%v", err)
	}
}

func TestIssue485_ValidNeoGoRegistryPreservesPerPluginCompatDiagnostics(t *testing.T) {
	ctx := context.Background()
	platKey, err := CurrentPlatformKey()
	if err != nil {
		platKey = runtime.GOOS + "/" + runtime.GOARCH
	}
	otherPlat := "linux/amd64"
	if platKey == "linux/amd64" {
		otherPlat = "darwin/arm64"
	}
	validSHA := strings.Repeat("b", 64)

	idx := pluginsdk.RegistryIndex{
		SchemaVersion: pluginsdk.RegistrySchemaVersion,
		Name:          "合法前向兼容测试源",
		Plugins: []pluginsdk.RegistryPlugin{
			{
				ID:         "CompatOK",
				Name:       "完全兼容插件",
				Version:    "1.0.0",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/compat-ok.tar.gz", SHA256: validSHA},
				},
			},
			{
				ID:         "FutureAPI",
				Name:       "未来 API 插件",
				Version:    "2.0.0",
				APIVersion: pluginsdk.CurrentAPIVersion + 1,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/future-api.tar.gz", SHA256: validSHA},
				},
			},
			{
				ID:         "OtherRuntime",
				Name:       "其他运行形态插件",
				Version:    "1.0.0",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    "wasm",
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/other-runtime.tar.gz", SHA256: validSHA},
				},
			},
			{
				ID:         "OtherArchOnly",
				Name:       "仅异构平台插件",
				Version:    "1.0.0",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					otherPlat: {URL: "https://example.invalid/other-arch.tar.gz", SHA256: validSHA},
				},
			},
			{
				ID:             "NeedsNewerCore",
				Name:           "需新版本核心插件",
				Version:        "1.0.0",
				APIVersion:     pluginsdk.CurrentAPIVersion,
				Runtime:        pluginsdk.RuntimeBinary,
				MinCoreVersion: "9.0.0",
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platKey: {URL: "https://example.invalid/newer-core.tar.gz", SHA256: validSHA},
				},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/compat/registry.json" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(idx)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		CoreVersion:               "v1.0.16",
		OfficialRegistryURL:       srv.URL + "/missing-official.json",
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.AddRegistry(ctx, RegistrySource{
		ID:      "compat-src",
		Name:    "前向兼容源",
		URL:     srv.URL + "/compat/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatalf("AddRegistry failed: %v", err)
	}

	cat, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("FetchCatalog failed: %v", err)
	}

	var compatStatus RegistryFetchStatus
	for _, st := range cat.Registries {
		if st.RegistryID == "compat-src" {
			compatStatus = st
			break
		}
	}
	if compatStatus.Error != "" || compatStatus.PluginCount != 5 {
		t.Fatalf("valid Neo-Go registry with compat edge entries must not be rejected, got %+v", compatStatus)
	}

	byID := make(map[string]CatalogPluginItem, len(cat.Plugins))
	for _, p := range cat.Plugins {
		byID[p.ID] = p
	}

	if p := byID["CompatOK"]; !p.Compatible || !p.PlatformSupported || p.CompatReason != "" {
		t.Fatalf("CompatOK should be compatible & platform supported, got %+v", p)
	}
	if p := byID["FutureAPI"]; p.Compatible || !strings.Contains(p.CompatReason, "api_version") {
		t.Fatalf("FutureAPI should remain visible with compatible=false and api_version reason, got %+v", p)
	}
	if p := byID["OtherRuntime"]; p.Compatible || !strings.Contains(p.CompatReason, "runtime") {
		t.Fatalf("OtherRuntime should remain visible with compatible=false and runtime reason, got %+v", p)
	}
	if p := byID["OtherArchOnly"]; !p.Compatible || p.PlatformSupported {
		t.Fatalf("OtherArchOnly should remain visible with platform_supported=false, got %+v", p)
	}
	if p := byID["NeedsNewerCore"]; p.Compatible || p.CompatReason == "" {
		t.Fatalf("NeedsNewerCore should remain visible with compatible=false and core version reason, got %+v", p)
	}
}
