package pluginhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestAutoSignInOfficialAllowlistAndMetaPromotion(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh_discover_marks_autosignin_official", func(t *testing.T) {
		tmpDir := t.TempDir()
		pluginsDir := filepath.Join(tmpDir, "plugins")
		pluginDir := filepath.Join(pluginsDir, "AutoSignIn")
		_ = os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755)
		_ = os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte("export function mount() {}\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte(
			"api_version: 1\nruntime: binary\nid: AutoSignIn\nname: AutoSignIn\nversion: 1.0.0\nbinary: bin/autosignin\npermissions:\n  - site:read\nui:\n  mode: hybrid\n  esm_entry: ui/dist/index.mjs\n",
		), 0o644)

		sysCfg := newFaultSysConfigStore()
		mgr, err := NewManager(Config{
			PluginsDir: pluginsDir,
			ConfigDir:  tmpDir,
		}, Capabilities{SystemConfig: sysCfg})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		if _, err := mgr.Discover(ctx); err != nil {
			t.Fatal(err)
		}

		det := mgr.GetPluginDetail("AutoSignIn")
		if det == nil {
			t.Fatal("未发现 AutoSignIn 插件")
		}
		if det.TrustLevel != pluginsdk.TrustLevelOfficial {
			t.Fatalf("AutoSignIn 必须识别为 official，实际=%q", det.TrustLevel)
		}
		if det.MountProtocol != pluginsdk.MountProtocolLegacyReact {
			t.Fatalf("AutoSignIn 默认挂载协议应为 legacy_react，实际=%q", det.MountProtocol)
		}
		if det.GrantStatus != GrantStatusGranted {
			t.Fatalf("AutoSignIn 首次发现应自动迁移授权，实际=%q", det.GrantStatus)
		}
		if det.IframeEntry != "" {
			t.Fatalf("AutoSignIn 无 HTML 入口时 iframe_entry 应为空，实际=%q", det.IframeEntry)
		}
	})

	promoteCases := []struct {
		name string
		meta InstalledPluginMeta
	}{
		{
			name: "empty_source_hot_deploy",
			meta: InstalledPluginMeta{
				PluginID:   "AutoSignIn",
				TrustLevel: pluginsdk.TrustLevelCommunity,
			},
		},
		{
			name: "official_registry_id",
			meta: InstalledPluginMeta{
				PluginID:   "AutoSignIn",
				TrustLevel: pluginsdk.TrustLevelCommunity,
				RegistryID: officialRegistryID,
			},
		},
		{
			name: "official_registry_url",
			meta: InstalledPluginMeta{
				PluginID:    "AutoSignIn",
				TrustLevel:  pluginsdk.TrustLevelCommunity,
				RegistryURL: DefaultOfficialRegistryURL,
			},
		},
	}

	for _, tc := range promoteCases {
		t.Run("promote_legacy_community_meta_"+tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			pluginsDir := filepath.Join(tmpDir, "plugins")
			pluginDir := filepath.Join(pluginsDir, "AutoSignIn")
			_ = os.MkdirAll(pluginDir, 0o755)
			_ = os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte(
				"api_version: 1\nruntime: binary\nid: AutoSignIn\nname: AutoSignIn\nversion: 1.0.0\nbinary: bin/autosignin\n",
			), 0o644)

			sysCfg := newFaultSysConfigStore()
			if err := sysCfg.SetConfig(ctx, "PluginMeta:AutoSignIn", tc.meta); err != nil {
				t.Fatal(err)
			}

			mgr, err := NewManager(Config{
				PluginsDir: pluginsDir,
				ConfigDir:  tmpDir,
			}, Capabilities{SystemConfig: sysCfg})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Shutdown(ctx)

			if _, err := mgr.Discover(ctx); err != nil {
				t.Fatal(err)
			}

			det := mgr.GetPluginDetail("AutoSignIn")
			if det == nil || det.TrustLevel != pluginsdk.TrustLevelOfficial {
				t.Fatalf("历史误标 community 的 AutoSignIn (%s) 应自动校正为 official，实际=%+v", tc.name, det)
			}

			persisted, found, err := mgr.loadPluginMeta(ctx, "AutoSignIn")
			if err != nil || !found || persisted.TrustLevel != pluginsdk.TrustLevelOfficial {
				t.Fatalf("校正后的 PluginMeta:AutoSignIn 必须持久化为 official，实际 found=%v err=%v meta=%+v", found, err, persisted)
			}
		})
	}

	keepCommunityCases := []struct {
		name     string
		pluginID string
		meta     InstalledPluginMeta
	}{
		{
			name:     "explicit_third_party_registry_with_official_id",
			pluginID: "AutoSignIn",
			meta: InstalledPluginMeta{
				PluginID:    "AutoSignIn",
				TrustLevel:  pluginsdk.TrustLevelCommunity,
				RegistryID:  "third-party-community",
				RegistryURL: "https://example.com/plugins/registry.json",
			},
		},
		{
			name:     "local_upload_archive_with_official_id",
			pluginID: "AutoSignIn",
			meta: InstalledPluginMeta{
				PluginID:   "AutoSignIn",
				TrustLevel: pluginsdk.TrustLevelCommunity,
				RegistryID: "local-upload",
			},
		},
		{
			name:     "third_party_community_plugin",
			pluginID: "ExampleCommunitySign",
			meta: InstalledPluginMeta{
				PluginID:    "ExampleCommunitySign",
				TrustLevel:  pluginsdk.TrustLevelCommunity,
				RegistryID:  "third-party-community",
				RegistryURL: "https://example.com/plugins/registry.json",
			},
		},
	}

	for _, tc := range keepCommunityCases {
		t.Run("preserve_community_isolation_"+tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			pluginsDir := filepath.Join(tmpDir, "plugins")
			pluginDir := filepath.Join(pluginsDir, tc.pluginID)
			_ = os.MkdirAll(pluginDir, 0o755)
			_ = os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte(
				"api_version: 1\nruntime: binary\nid: "+tc.pluginID+"\nname: "+tc.pluginID+"\nversion: 1.0.0\nbinary: bin/plug\n",
			), 0o644)

			sysCfg := newFaultSysConfigStore()
			if err := sysCfg.SetConfig(ctx, "PluginMeta:"+tc.pluginID, tc.meta); err != nil {
				t.Fatal(err)
			}

			mgr, err := NewManager(Config{
				PluginsDir: pluginsDir,
				ConfigDir:  tmpDir,
			}, Capabilities{SystemConfig: sysCfg})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Shutdown(ctx)

			if _, err := mgr.Discover(ctx); err != nil {
				t.Fatal(err)
			}

			det := mgr.GetPluginDetail(tc.pluginID)
			if det == nil || det.TrustLevel != pluginsdk.TrustLevelCommunity {
				t.Fatalf("显式非官方来源/社区插件不得被误提权为 official，实际=%+v", det)
			}
		})
	}
}
