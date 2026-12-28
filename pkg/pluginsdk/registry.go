package pluginsdk

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// RegistrySchemaVersion 标识去中心化插件源索引 registry.json 的当前格式版本。
const RegistrySchemaVersion = 1

// RegistryIndex 对应去中心化插件源的 registry.json 索引文件（可附 registry.json.sig ed25519 签名）。
type RegistryIndex struct {
	SchemaVersion      int                 `json:"schema_version"`
	Name               string              `json:"name"`
	Description        string              `json:"description,omitempty"`
	UpdatedAt          string              `json:"updated_at,omitempty"`
	VerifiedPublishers []VerifiedPublisher `json:"verified_publishers,omitempty"`
	Plugins            []RegistryPlugin    `json:"plugins"`
}

// VerifiedPublisher 由官方源签名下发的认证作者条目（映射作者源 URL 与其 ed25519 公钥）。
type VerifiedPublisher struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RegistryURL string `json:"registry_url"`
	PublicKey   string `json:"public_key"` // hex 编码的 32 字节 ed25519 公钥
}

// RegistryPlugin 描述源索引中的单个插件发布版本。
type RegistryPlugin struct {
	ID             string                      `json:"id"`
	Name           string                      `json:"name"`
	Version        string                      `json:"version"`
	APIVersion     int                         `json:"api_version"`
	Runtime        string                      `json:"runtime,omitempty"`
	Description    string                      `json:"description,omitempty"`
	Author         string                      `json:"author,omitempty"`
	AuthorURL      string                      `json:"author_url,omitempty"`
	Icon           string                      `json:"icon,omitempty"`
	Label          string                      `json:"label,omitempty"`
	MinCoreVersion string                      `json:"min_core_version,omitempty"`
	MaxCoreVersion string                      `json:"max_core_version,omitempty"`
	Permissions    []string                    `json:"permissions,omitempty"`
	Hooks          []string                    `json:"hooks,omitempty"`
	Requires       RequiresSpec                `json:"requires,omitempty"`
	Artifacts      map[string]RegistryArtifact `json:"artifacts"` // key: "linux/amd64" | "linux/arm64" | "linux/arm/v7" | "darwin/arm64"
}

// RegistryArtifact 描述某个平台架构对应的构建产物压缩包（.tar.gz / .zip）及其校验摘要。
type RegistryArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// Validate 校验去中心化插件源索引是否符合 Neo-Go Registry v1 Schema 语义契约（Fail-Closed）。
//
// 校验分层边界：
//   - 本方法仅校验 Neo-Go Registry Schema 结构与基础字段格式，任一违规即整源拒绝；
//   - 合法 Neo-Go 源中单条插件的运行环境兼容性（如更高 api_version、非 binary runtime、
//     SemVer 细粒度校验、Hook 支持、核心版本区间或当前宿主机 OS/Arch 产物匹配）
//     留给宿主的兼容性诊断层标记 compatible/platform_supported，避免误杀合法源。
func (idx *RegistryIndex) Validate() error {
	if idx == nil {
		return errors.New("插件源索引不能为空")
	}
	if idx.SchemaVersion != RegistrySchemaVersion {
		return fmt.Errorf("不支持或缺失的 schema_version: %d（仅支持 Neo-Go Registry Schema v%d）", idx.SchemaVersion, RegistrySchemaVersion)
	}
	if idx.Plugins == nil {
		return errors.New("缺少必填顶层字段 plugins 数组")
	}
	for i, rp := range idx.Plugins {
		if err := validateRegistryPlugin(i, rp); err != nil {
			return err
		}
	}
	return nil
}

func validateRegistryPlugin(index int, rp RegistryPlugin) error {
	label := fmt.Sprintf("plugins[%d]", index)
	trimmedID := strings.TrimSpace(rp.ID)
	if trimmedID == "" {
		return fmt.Errorf("%s 缺少必填顶层字段 id", label)
	}
	if !validPluginIDRe.MatchString(rp.ID) {
		return fmt.Errorf("%s 的插件 id %q 格式非法（需以字母开头，2~64 位字母数字下划线或连字符）", label, rp.ID)
	}
	label = fmt.Sprintf("plugins[%d](%s)", index, rp.ID)

	if strings.TrimSpace(rp.Name) == "" {
		return fmt.Errorf("%s 缺少必填顶层字段 name", label)
	}
	if strings.TrimSpace(rp.Version) == "" {
		return fmt.Errorf("%s 缺少必填顶层字段 version", label)
	}
	if rp.APIVersion <= 0 {
		return fmt.Errorf("%s 缺少或非法的顶层字段 api_version: %d（必须大于 0）", label, rp.APIVersion)
	}
	if strings.TrimSpace(rp.Runtime) == "" {
		return fmt.Errorf("%s 缺少必填顶层字段 runtime", label)
	}
	if len(rp.Artifacts) == 0 {
		return fmt.Errorf("%s 缺少必填顶层字段 artifacts（至少需包含一个平台构建产物）", label)
	}

	platforms := make([]string, 0, len(rp.Artifacts))
	for plat := range rp.Artifacts {
		platforms = append(platforms, plat)
	}
	sort.Strings(platforms)

	for _, plat := range platforms {
		if strings.TrimSpace(plat) == "" || plat != strings.TrimSpace(plat) {
			return fmt.Errorf("%s.artifacts 包含空或非法平台键 %q", label, plat)
		}
		if err := validateRegistryArtifact(label, plat, rp.Artifacts[plat]); err != nil {
			return err
		}
	}
	return nil
}

func validateRegistryArtifact(pluginLabel, platform string, art RegistryArtifact) error {
	rawURL := strings.TrimSpace(art.URL)
	if rawURL == "" {
		return fmt.Errorf("%s.artifacts[%q] 缺少下载 url", pluginLabel, platform)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("%s.artifacts[%q] 的 url 不是合法的 http/https 地址: %q", pluginLabel, platform, art.URL)
	}
	if !isValidSHA256Hex(art.SHA256) {
		return fmt.Errorf("%s.artifacts[%q] 的 sha256 必须为合法的 64 位十六进制摘要: %q", pluginLabel, platform, art.SHA256)
	}
	if art.Size < 0 {
		return fmt.Errorf("%s.artifacts[%q] 的 size 不能为负数: %d", pluginLabel, platform, art.Size)
	}
	return nil
}

func isValidSHA256Hex(raw string) bool {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "sha256:"))
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
