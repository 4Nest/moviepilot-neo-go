package main

import (
	"encoding/json"
	"strings"
)

// AllSeparatorFieldOptions 定义原版 SmartRename 支持的全部 12 个字段级分隔符适用范围。
var AllSeparatorFieldOptions = []FieldOption{
	{Value: "title", Label: "title", Desc: "媒体中文/标准标题"},
	{Value: "en_title", Label: "en_title", Desc: "媒体英文标题"},
	{Value: "original_title", Label: "original_title", Desc: "媒体原始标题"},
	{Value: "name", Label: "name", Desc: "识别名称"},
	{Value: "en_name", Label: "en_name", Desc: "识别英文名称"},
	{Value: "original_name", Label: "original_name", Desc: "原始名称"},
	{Value: "resourceType", Label: "resourceType", Desc: "资源类型（如 BluRay / WEB-DL）"},
	{Value: "effect", Label: "effect", Desc: "动态范围/特效（如 DV HDR）"},
	{Value: "edition", Label: "edition", Desc: "版本组合（如 BluRay REMUX）"},
	{Value: "videoFormat", Label: "videoFormat", Desc: "分辨率（如 2160p）"},
	{Value: "videoCodec", Label: "videoCodec", Desc: "视频编码（如 H265 / x265）"},
	{Value: "audioCodec", Label: "audioCodec", Desc: "音频编码（如 Atmos TrueHD 7.1）"},
}

// FieldOption 用于向前端暴露字段级选项说明。
type FieldOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Desc  string `json:"desc"`
}

// DefaultWordReplacements 对齐原版 InfinityPacer SmartRename v2.0.0 默认示例替换词。
const DefaultWordReplacements = `(?i)(?<=[\W_])BluRay.REMUX(?=[\W_]) => REMUX
(?i)(?<=[\W_])HDR.DV(?=[\W_]) => DoVi.HDR
(?i)(?<=[\W_])DV(?=[\W_]) => DoVi
(?i)(?<=[\W_])H264(?=[\W_]) => x264
(?i)(?<=[\W_])h265(?=[\W_]) => x265
(?i)(?<=[\W_])NF(?=[\W_]) => Netflix
(?i)(?<=[\W_])AMZN(?=[\W_]) => Amazon
(?i)\.Atmos(?=\W) => `

// Config 对应原版 SmartRename 全部 6 项核心配置参数。
type Config struct {
	Enabled          bool     `json:"enabled"`
	Separator        string   `json:"separator"`
	SeparatorTypes   []string `json:"separator_types"`
	CustomSeparator  string   `json:"custom_separator"`
	WordReplacements string   `json:"word_replacements"`
	TemplateGroups   string   `json:"template_groups"`
}

// DefaultConfig 返回原版 SmartRename 的开箱默认示例配置（默认未启用）。
func DefaultConfig() Config {
	return Config{
		Enabled:   false,
		Separator: ".",
		SeparatorTypes: []string{
			"audioCodec",
			"videoCodec",
			"videoFormat",
			"edition",
			"effect",
			"resourceType",
		},
		CustomSeparator:  "@",
		WordReplacements: DefaultWordReplacements,
		TemplateGroups:   "",
	}
}

// Clone 深拷贝 Config，确保并发读写安全。
func (c Config) Clone() Config {
	cp := c
	if c.SeparatorTypes != nil {
		cp.SeparatorTypes = append([]string(nil), c.SeparatorTypes...)
	} else {
		cp.SeparatorTypes = []string{}
	}
	return cp
}

// Normalize 规范化字段值（过滤未知字段、去重并保持自定义分隔符默认兜底）。
func (c Config) Normalize() Config {
	out := c.Clone()
	allowed := make(map[string]bool, len(AllSeparatorFieldOptions))
	for _, opt := range AllSeparatorFieldOptions {
		allowed[opt.Value] = true
	}
	seen := make(map[string]bool, len(out.SeparatorTypes))
	cleaned := make([]string, 0, len(out.SeparatorTypes))
	for _, item := range out.SeparatorTypes {
		k := strings.TrimSpace(item)
		if k == "" || !allowed[k] || seen[k] {
			continue
		}
		seen[k] = true
		cleaned = append(cleaned, k)
	}
	out.SeparatorTypes = cleaned
	// 注意：separator 允许单个空格 " "，因此仅做空值处理不做 TrimSpace
	if out.CustomSeparator == "" {
		out.CustomSeparator = "@"
	}
	return out
}

// ConfigFromMap 从宿主下发的 map[string]any 解析配置（缺省键保留默认值，字段类型不匹配时显式返回错误绝不静默重置）。
func ConfigFromMap(raw map[string]any) (Config, error) {
	if len(raw) == 0 {
		return DefaultConfig(), nil
	}
	cfg := DefaultConfig()
	// 仅在显式提供字段时覆写，允许用户主动清空 word_replacements / separator / separator_types
	b, err := json.Marshal(raw)
	if err != nil {
		return Config{}, err
	}
	var patch struct {
		Enabled          *bool     `json:"enabled"`
		Separator        *string   `json:"separator"`
		SeparatorTypes   *[]string `json:"separator_types"`
		CustomSeparator  *string   `json:"custom_separator"`
		WordReplacements *string   `json:"word_replacements"`
		TemplateGroups   *string   `json:"template_groups"`
	}
	if err := json.Unmarshal(b, &patch); err != nil {
		return Config{}, err
	}
	if patch.Enabled != nil {
		cfg.Enabled = *patch.Enabled
	}
	if patch.Separator != nil {
		cfg.Separator = *patch.Separator
	}
	if patch.SeparatorTypes != nil {
		cfg.SeparatorTypes = *patch.SeparatorTypes
	}
	if patch.CustomSeparator != nil {
		cfg.CustomSeparator = *patch.CustomSeparator
	}
	if patch.WordReplacements != nil {
		cfg.WordReplacements = *patch.WordReplacements
	}
	if patch.TemplateGroups != nil {
		cfg.TemplateGroups = *patch.TemplateGroups
	}
	return cfg.Normalize(), nil
}

// ToMap 将 Config 转为标准 map[string]any 便于持久化至宿主配置存储。
func (c Config) ToMap() map[string]any {
	n := c.Normalize()
	return map[string]any{
		"enabled":           n.Enabled,
		"separator":         n.Separator,
		"separator_types":   n.SeparatorTypes,
		"custom_separator":  n.CustomSeparator,
		"word_replacements": n.WordReplacements,
		"template_groups":   n.TemplateGroups,
	}
}
