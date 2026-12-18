package domain

import "strings"

// NormalizeMonitorType 规范化目录规则的 monitor_type 字段。
func NormalizeMonitorType(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsDirectoryRuleEnabledForTransfer 判断目录规则是否允许参与整理目标策略解析（最长 download_path 前缀与媒体类型路由）。
// 除显式禁用/关闭值（disabled / off / none）外，""（旧配置兼容）、downloader、monitor、all、manual 均应参与目标目录匹配，避免串库落入默认库。
func IsDirectoryRuleEnabledForTransfer(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "disabled", "off", "none":
		return false
	default:
		return true
	}
}

// IsDownloaderMonitorType 判断目录规则是否允许作为下载器自动监控 / 订阅自动下载回填目标目录。
// 排除 manual（仅手动整理）及禁用/关闭状态（disabled / off / none）。
func IsDownloaderMonitorType(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "manual", "disabled", "off", "none":
		return false
	default:
		return true
	}
}

// IsDirectoryMonitorScanEnabled 判断目录规则是否启用了「目录监控」定时轮询扫描。
// 仅 monitor 与 all 启用；downloader、manual、""（不整理）、disabled、off、none 均不扫描。
func IsDirectoryMonitorScanEnabled(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "monitor", "all":
		return true
	default:
		return false
	}
}

// IsDirectoryMonitorType 是 IsDirectoryMonitorScanEnabled 的语义别名，判断目录是否属于目录监控模式。
func IsDirectoryMonitorType(monitorType string) bool {
	return IsDirectoryMonitorScanEnabled(monitorType)
}

// IsManualMonitorType 判断目录规则是否显式配置为仅手动整理（manual）。
// 禁用/关闭状态（disabled / off / none）均返回 false。
func IsManualMonitorType(monitorType string) bool {
	return NormalizeMonitorType(monitorType) == "manual"
}
