package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func validRegistryPluginFixture() RegistryPlugin {
	return RegistryPlugin{
		ID:         "mock-plugin",
		Name:       "示例插件",
		Version:    "1.0.0",
		APIVersion: CurrentAPIVersion,
		Runtime:    RuntimeBinary,
		Artifacts: map[string]RegistryArtifact{
			"linux/amd64": {
				URL:    "https://example.invalid/releases/mock-plugin-1.0.0-linux-amd64.tar.gz",
				SHA256: strings.Repeat("a", 64),
				Size:   1024,
			},
		},
	}
}

func TestRegistryIndexValidate_ValidCases(t *testing.T) {
	t.Run("合法空源 plugins=[] 允许通过", func(t *testing.T) {
		var idx RegistryIndex
		if err := json.Unmarshal([]byte(`{"schema_version":1,"plugins":[]}`), &idx); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if err := idx.Validate(); err != nil {
			t.Fatalf("valid empty registry should pass, got: %v", err)
		}
	})

	t.Run("标准 Neo-Go 源允许通过且兼容大小写 SHA256 与 sha256 前缀", func(t *testing.T) {
		rp := validRegistryPluginFixture()
		rp.Artifacts["darwin/arm64"] = RegistryArtifact{
			URL:    "https://example.invalid/releases/mock-plugin-1.0.0-darwin-arm64.tar.gz",
			SHA256: "sha256:" + strings.Repeat("AB", 32),
		}
		idx := RegistryIndex{
			SchemaVersion: RegistrySchemaVersion,
			Name:          "示例源",
			Plugins:       []RegistryPlugin{rp},
		}
		if err := idx.Validate(); err != nil {
			t.Fatalf("valid registry should pass, got: %v", err)
		}
	})

	t.Run("合法 Neo-Go 源内含高 api_version 或非 binary runtime 留交兼容层诊断", func(t *testing.T) {
		rp := validRegistryPluginFixture()
		rp.APIVersion = 2
		rp.Runtime = "wasm"
		idx := RegistryIndex{
			SchemaVersion: RegistrySchemaVersion,
			Plugins:       []RegistryPlugin{rp},
		}
		if err := idx.Validate(); err != nil {
			t.Fatalf("valid schema with future api_version/runtime should pass schema check, got: %v", err)
		}
	})
}

func TestRegistryIndexValidate_InvalidCases(t *testing.T) {
	validSHA := strings.Repeat("f", 64)
	validURL := "https://example.invalid/pkg.tar.gz"

	cases := []struct {
		name    string
		rawJSON string
		wantErr string
	}{
		{
			name:    "空 JSON 对象",
			rawJSON: `{}`,
			wantErr: "schema_version",
		},
		{
			name:    "非 Neo-Go 嵌套 manifest 结构",
			rawJSON: `{"plugins":[{"manifest":{"id":"mock-plugin","name":"示例插件","version":"1.4.4","api_version":2},"package_url":"https://example.invalid/pkg.zip","sha256":"` + validSHA + `"}]}`,
			wantErr: "schema_version",
		},
		{
			name:    "带 schema_version=1 但仍是嵌套 manifest 缺顶层字段",
			rawJSON: `{"schema_version":1,"plugins":[{"manifest":{"id":"mock-plugin","name":"示例插件","version":"1.4.4","api_version":1}}]}`,
			wantErr: "id",
		},
		{
			name:    "schema_version 版本不支持",
			rawJSON: `{"schema_version":2,"plugins":[]}`,
			wantErr: "schema_version",
		},
		{
			name:    "schema_version 为负数",
			rawJSON: `{"schema_version":-1,"plugins":[]}`,
			wantErr: "schema_version",
		},
		{
			name:    "缺少 plugins 数组字段",
			rawJSON: `{"schema_version":1}`,
			wantErr: "plugins",
		},
		{
			name:    "plugins 为 null",
			rawJSON: `{"schema_version":1,"plugins":null}`,
			wantErr: "plugins",
		},
		{
			name:    "空 id",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"   ","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "id",
		},
		{
			name:    "非法路径穿越 id",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"../evil","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "id",
		},
		{
			name:    "空 name",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "name",
		},
		{
			name:    "空 version",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "version",
		},
		{
			name:    "api_version 为 0",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":0,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "api_version",
		},
		{
			name:    "api_version 为负数",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":-2,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "api_version",
		},
		{
			name:    "空 runtime",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "runtime",
		},
		{
			name:    "缺失 artifacts",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary"}]}`,
			wantErr: "artifacts",
		},
		{
			name:    "空 artifacts map",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{}}]}`,
			wantErr: "artifacts",
		},
		{
			name:    "artifact 平台键为空",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"":{"url":"` + validURL + `","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "平台键",
		},
		{
			name:    "artifact URL 非 http/https",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"ftp://example.invalid/pkg.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "url",
		},
		{
			name:    "artifact URL 为相对路径",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"/downloads/pkg.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "url",
		},
		{
			name:    "artifact URL 缺少 host",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"https:///pkg.tar.gz","sha256":"` + validSHA + `"}}}]}` ,
			wantErr: "url",
		},
		{
			name:    "artifact sha256 长度不足",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"abcd1234"}}}]}` ,
			wantErr: "sha256",
		},
		{
			name:    "artifact sha256 含非十六进制字符",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + strings.Repeat("z", 64) + `"}}}]}` ,
			wantErr: "sha256",
		},
		{
			name:    "artifact size 为负数",
			rawJSON: `{"schema_version":1,"plugins":[{"id":"mock-plugin","name":"示例插件","version":"1.0.0","api_version":1,"runtime":"binary","artifacts":{"linux/amd64":{"url":"` + validURL + `","sha256":"` + validSHA + `","size":-1}}}]}` ,
			wantErr: "size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var idx RegistryIndex
			if err := json.Unmarshal([]byte(tc.rawJSON), &idx); err != nil {
				t.Fatalf("unmarshal test fixture failed: %v", err)
			}
			err := idx.Validate()
			if err == nil {
				t.Fatalf("expected schema validation error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}

	t.Run("nil 索引返回错误", func(t *testing.T) {
		var idx *RegistryIndex
		if err := idx.Validate(); err == nil {
			t.Fatal("expected error for nil RegistryIndex")
		}
	})
}
