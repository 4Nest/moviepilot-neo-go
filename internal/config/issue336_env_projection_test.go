package config_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// prefixSpyStore 同时实现 SystemConfigStore 与 SystemConfigPrefixLister，用于断言 EnvProjection 走前缀路径。
type prefixSpyStore struct {
	data            map[string]any
	listAllCalls    int
	listPrefixCalls int
	lastPrefix      string
	getCalls        []string
}

func (s *prefixSpyStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.getCalls = append(s.getCalls, key)
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *prefixSpyStore) SetConfig(_ context.Context, key string, value any) error {
	s.data[key] = value
	return nil
}

func (s *prefixSpyStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.listAllCalls++
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func (s *prefixSpyStore) ListConfigsByPrefix(_ context.Context, prefix string) (map[string]any, error) {
	s.listPrefixCalls++
	s.lastPrefix = prefix
	cp := make(map[string]any)
	for k, v := range s.data {
		if strings.HasPrefix(k, prefix) {
			cp[k] = v
		}
	}
	return cp, nil
}

var (
	_ domain.SystemConfigStore        = (*prefixSpyStore)(nil)
	_ domain.SystemConfigPrefixLister = (*prefixSpyStore)(nil)
)

// TestIssue336_EnvProjectionUsesPrefixListerAndMatchesByteForByte 验证：
// 1. Store 实现 SystemConfigPrefixLister 时，EnvProjection 仅按 Env: 前缀拉取而不触发全量 ListConfigs；
// 2. 前缀路径与传统全量 ListConfigs 路径在各种回退键与敏感脱敏组合下输出 JSON 字节级完全一致。
func TestIssue336_EnvProjectionUsesPrefixListerAndMatchesByteForByte(t *testing.T) {
	ctx := context.Background()
	boot := &config.BootstrapConfig{
		ProjectName: "MoviePilot",
		Host:        "127.0.0.1",
		Port:        3001,
		DBType:      "sqlite",
		DBWALEnable: true,
		Superuser:   "admin",
		APIToken:    "boot_api_token_123456",
	}

	cases := []struct {
		name string
		data map[string]any
	}{
		{
			name: "standard_env_with_large_unrelated_keys",
			data: map[string]any{
				"Env:TMDB_API_KEY":                   "tmdb_secret_key_abcdef",
				"Env:PROXY_HOST":                     "http://user:pass123456@127.0.0.1:7890",
				"Env:ADVANCED_MODE":                  true,
				"Env:SUBSCRIBE_MODE":                 "spider",
				"Env:SUBSCRIBE_SEARCH_INTERVAL":      float64(12),
				"Env:GITHUB_PROXY":                   "https://example.com/gh",
				"Env:SECRET_KEY":                     "must_never_leak",
				"Env:RUST_ACCEL":                     true,
				"Directories":                        []any{map[string]any{"name": "d1"}},
				"DirectoryMonitorProcessedState":     map[string]any{"/a.mkv": map[string]any{"size": 123}},
				"U115DirectoryMonitorProcessedState": map[string]any{"fid:1": map[string]any{"size": 456}},
			},
		},
		{
			name: "fallback_subscribe_strategy_and_legacy_keys",
			data: map[string]any{
				"Env:SUBSCRIBE_SEARCH":      false,
				"SUBSCRIBE_MODE":            "spider",
				"SUBSCRIBE_SEARCH_INTERVAL": "",
				"FilterSubscribeStrategy": map[string]any{
					"subscribe_mode":            "rss",
					"subscribe_search_schedule": false,
					"subscribe_search_interval": float64(6),
				},
				"CORS_ALLOW_ORIGINS": "https://example.com",
				"GITHUB_PROXY":       "https://example.com/proxy",
				"API_TOKEN":          "persisted_tok_987654321",
			},
		},
		{
			name: "fallback_strategy_interval_without_env_override",
			data: map[string]any{
				"Env:SUBSCRIBE_SEARCH_INTERVAL": "",
				"FilterSubscribeStrategy": map[string]any{
					"subscribe_mode":            "spider",
					"subscribe_search_schedule": true,
					"subscribe_search_interval": float64(8),
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := &prefixSpyStore{data: tc.data}
			legacy := &memConfigStore{data: tc.data}

			mgrPrefix := config.NewManager(boot, spy)
			mgrLegacy := config.NewManager(boot, legacy)

			for _, maskSecrets := range []bool{true, false} {
				gotPrefix, err := mgrPrefix.EnvProjection(ctx, maskSecrets)
				if err != nil {
					t.Fatalf("前缀路径 EnvProjection(%v) 失败: %v", maskSecrets, err)
				}
				gotLegacy, err := mgrLegacy.EnvProjection(ctx, maskSecrets)
				if err != nil {
					t.Fatalf("全量路径 EnvProjection(%v) 失败: %v", maskSecrets, err)
				}

				bPrefix, err := json.Marshal(gotPrefix)
				if err != nil {
					t.Fatal(err)
				}
				bLegacy, err := json.Marshal(gotLegacy)
				if err != nil {
					t.Fatal(err)
				}
				if string(bPrefix) != string(bLegacy) {
					t.Fatalf("mask=%v 投影结果不一致:\nprefix=%s\nlegacy=%s", maskSecrets, bPrefix, bLegacy)
				}
			}

			if spy.listAllCalls != 0 {
				t.Fatalf("实现 SystemConfigPrefixLister 时不应调用全量 ListConfigs，实际=%d", spy.listAllCalls)
			}
			if spy.listPrefixCalls != 2 || spy.lastPrefix != config.EnvConfigKeyPrefix {
				t.Fatalf("期望调用 ListConfigsByPrefix(%q) 2 次，实际 calls=%d lastPrefix=%q", config.EnvConfigKeyPrefix, spy.listPrefixCalls, spy.lastPrefix)
			}
		})
	}
}
