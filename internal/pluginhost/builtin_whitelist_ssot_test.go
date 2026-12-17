package pluginhost

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestBuiltinOfficialWhitelistSSOT(t *testing.T) {
	var reg pluginsdk.RegistryIndex
	if err := json.Unmarshal(builtinOfficialRegistryJSON, &reg); err != nil {
		t.Fatalf("解析 builtin_official_registry.json 失败: %v", err)
	}

	expectedIDs := make([]string, 0, len(reg.Plugins))
	for _, p := range reg.Plugins {
		expectedIDs = append(expectedIDs, p.ID)
	}
	sort.Strings(expectedIDs)

	gotIDs := BuiltinOfficialPluginIDs()
	if !reflect.DeepEqual(gotIDs, expectedIDs) {
		t.Fatalf("BuiltinOfficialPluginIDs 与 builtin_official_registry.json 不一致: got=%v want=%v", gotIDs, expectedIDs)
	}

	for _, id := range expectedIDs {
		if !IsBuiltinOfficialPlugin(id) {
			t.Errorf("IsBuiltinOfficialPlugin(%q) 应返回 true", id)
		}
	}

	for _, nonOfficial := range []string{"", "seedcleaner", "HyruleCommunity", "UnknownPlugin"} {
		if IsBuiltinOfficialPlugin(nonOfficial) {
			t.Errorf("IsBuiltinOfficialPlugin(%q) 应返回 false", nonOfficial)
		}
	}
}

func TestBuiltinOfficialTrustLevelAndDetail(t *testing.T) {
	mgr, err := NewManager(Config{
		PluginsDir: t.TempDir(),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}

	ctx := context.Background()
	officialMP := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  1,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "SeedCleaner",
			Name:        "SeedCleaner",
			Version:     "1.0.0",
			Binary:      "seedcleaner",
			Permissions: []string{"config:read"},
		},
	}
	communityMP := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  1,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "CommunityDemo",
			Name:        "CommunityDemo",
			Version:     "1.0.0",
			Binary:      "communitydemo",
			Permissions: []string{"config:read"},
		},
	}

	mgr.ensureInitialGrantsAndMeta(ctx, officialMP)
	mgr.ensureInitialGrantsAndMeta(ctx, communityMP)

	offDetail := mgr.buildPluginDetail(officialMP)
	if offDetail.TrustLevel != pluginsdk.TrustLevelOfficial {
		t.Fatalf("内置官方插件 trust_level 应为 official，实际为 %q", offDetail.TrustLevel)
	}
	if offDetail.GrantStatus != GrantStatusGranted {
		t.Fatalf("内置官方插件首次迁移应自动授权，实际 GrantStatus=%q", offDetail.GrantStatus)
	}

	commDetail := mgr.buildPluginDetail(communityMP)
	if commDetail.TrustLevel != pluginsdk.TrustLevelCommunity {
		t.Fatalf("社区插件 trust_level 应为 community，实际为 %q", commDetail.TrustLevel)
	}
	if commDetail.GrantStatus != GrantStatusPendingGrant {
		t.Fatalf("社区插件未授权时 GrantStatus 应为 pending_grant，实际为 %q", commDetail.GrantStatus)
	}
}
