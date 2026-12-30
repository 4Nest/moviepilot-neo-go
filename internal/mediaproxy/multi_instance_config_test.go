package mediaproxy

import (
	"errors"
	"strings"
	"testing"
)

func multiInstanceBaseConfig() Config {
	return Config{
		Enabled:    true,
		ServerType: "emby",
		Instances: []InstanceConfig{
			{
				ID:          "main",
				Name:        "Emby 1",
				ListenAddr:  "127.0.0.1:8097",
				ServerName:  "Emby",
				ServerType:  "emby",
				UpstreamURL: "http://127.0.0.1:8096",
			},
			{
				ID:          "secondary",
				Name:        "Emby2",
				ListenAddr:  "127.0.0.1:8909",
				ServerName:  "Emby2",
				ServerType:  "emby",
				UpstreamURL: "http://127.0.0.1:8099",
			},
		},
	}
}

func TestEffectiveInstancesLegacyCompat(t *testing.T) {
	legacy := Config{
		Enabled:                    true,
		ListenAddr:                 ":8097",
		ServerName:                 "Emby",
		ServerType:                 "emby",
		UpstreamURL:                "http://127.0.0.1:8096",
		UpstreamInsecureSkipVerify: true,
	}
	instances := legacy.EffectiveInstances()
	if len(instances) != 1 {
		t.Fatalf("旧单实例配置应包装为 1 个实例，got=%d", len(instances))
	}
	got := instances[0]
	if got.ID != "default" || got.ListenAddr != ":8097" || got.ServerName != "Emby" ||
		got.ServerType != "emby" || got.UpstreamURL != "http://127.0.0.1:8096" || !got.IsEnabled() {
		t.Fatalf("旧单实例包装字段异常: %+v", got)
	}
	per := legacy.ForInstance(got)
	if per.Instances != nil || per.ListenAddr != ":8097" || per.ServerName != "Emby" || !per.Enabled {
		t.Fatalf("ForInstance 未正确合并单实例字段: %+v", per)
	}
	if !per.UpstreamInsecureSkipVerify {
		t.Fatalf("ForInstance 应继承共享 upstream_insecure_skip_verify")
	}
	if legacy.EffectiveInstances()[0].ID != "default" {
		t.Fatalf("EffectiveInstances 不应修改原配置")
	}
}

func TestEffectiveInstancesDoesNotLeakOuterServerName(t *testing.T) {
	cfg := Config{
		Enabled:    true,
		ServerType: "emby",
		ServerName: "LeakedOuterName",
		Instances: []InstanceConfig{
			{ID: "a", ListenAddr: ":1", UpstreamURL: "http://127.0.0.1:9"},
			{ID: "b", ListenAddr: ":2", UpstreamURL: "http://127.0.0.1:10"},
		},
	}
	instances := cfg.EffectiveInstances()
	for _, inst := range instances {
		if inst.ServerName != "" {
			t.Fatalf("显式 instances 模式不得用外层 ServerName 回填子实例: %+v", inst)
		}
	}
}

func TestValidateConfigMultiInstance(t *testing.T) {
	if err := ValidateConfig(multiInstanceBaseConfig(), true, false); err != nil {
		t.Fatalf("合法双实例配置应通过校验: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{
			name: "重复 id",
			mutate: func(c *Config) {
				c.Instances[1].ID = c.Instances[0].ID
			},
			wantSub: "id 重复",
		},
		{
			name: "重复监听地址",
			mutate: func(c *Config) {
				c.Instances[1].ListenAddr = c.Instances[0].ListenAddr
			},
			wantSub: "监听地址重复",
		},
		{
			name: "重复 server_name",
			mutate: func(c *Config) {
				c.Instances[1].ServerName = c.Instances[0].ServerName
			},
			wantSub: "server_name 重复",
		},
		{
			name: "多启用实例缺 server_name",
			mutate: func(c *Config) {
				c.Instances[0].ServerName = ""
			},
			wantSub: "必须填写 server_name",
		},
		{
			name: "实例禁止 Plex",
			mutate: func(c *Config) {
				c.Instances[1].ServerType = "plex"
			},
			wantSub: "Plex",
		},
		{
			name: "缺少 upstream_url",
			mutate: func(c *Config) {
				c.Instances[0].UpstreamURL = ""
			},
			wantSub: "缺少 upstream_url",
		},
		{
			name: "缺少 listen_addr",
			mutate: func(c *Config) {
				c.Instances[0].ListenAddr = ""
			},
			wantSub: "缺少 listen_addr",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := multiInstanceBaseConfig()
			tc.mutate(&cfg)
			err := ValidateConfig(cfg, true, false)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("期望包含 %q 的错误，got=%v", tc.wantSub, err)
			}
			if tc.name == "实例禁止 Plex" && !errors.Is(err, ErrPlexProxyForbidden) {
				t.Fatalf("Plex 实例应返回 ErrPlexProxyForbidden，got=%v", err)
			}
		})
	}

	// 停用实例不要求端点，且不能算作启用数。
	disabled := false
	cfg := Config{
		Enabled:    true,
		ServerType: "emby",
		Instances: []InstanceConfig{
			{
				ID:          "main",
				ListenAddr:  "127.0.0.1:8097",
				ServerName:  "Emby",
				ServerType:  "emby",
				UpstreamURL: "http://127.0.0.1:8096",
			},
			{ID: "off", Enabled: &disabled},
		},
	}
	if err := ValidateConfig(cfg, true, false); err != nil {
		t.Fatalf("停用实例为空端点时应通过: %v", err)
	}

	cfg.Instances[0].Enabled = &disabled
	if err := ValidateConfig(cfg, true, false); err == nil || !strings.Contains(err.Error(), "至少需要启用一个反代实例") {
		t.Fatalf("全部停用时应拒绝，got=%v", err)
	}
}

func TestForInstanceDoesNotLeakTopLevelTLSOrServerName(t *testing.T) {
	cfg := Config{
		Enabled:                    true,
		ServerName:                 "Outer",
		UpstreamInsecureSkipVerify: true,
		Instances: []InstanceConfig{
			{ID: "a", ListenAddr: ":1", ServerName: "", ServerType: "emby", UpstreamURL: "http://127.0.0.1:9", UpstreamInsecureSkipVerify: false},
			{ID: "b", ListenAddr: ":2", ServerName: "Emby2", ServerType: "emby", UpstreamURL: "http://127.0.0.1:10", UpstreamInsecureSkipVerify: true},
		},
	}
	eff := cfg.EffectiveInstances()
	if eff[0].ServerName != "" {
		t.Fatalf("显式子实例 ServerName 为空时不得继承顶层: %q", eff[0].ServerName)
	}
	a := cfg.ForInstance(eff[0])
	if a.ServerName != "" {
		t.Fatalf("ForInstance 不得继承顶层 ServerName: %q", a.ServerName)
	}
	if a.UpstreamInsecureSkipVerify {
		t.Fatalf("顶层 UpstreamInsecureSkipVerify=true 不得传染未开启的子实例")
	}
	b := cfg.ForInstance(eff[1])
	if !b.UpstreamInsecureSkipVerify {
		t.Fatalf("子实例自己的 UpstreamInsecureSkipVerify=true 应生效")
	}
}
