package strm

import (
	"fmt"
	"strings"
)

// StrmDeleteFuseConfig 是 STRM sync_clean 的“删除熔断保护”配置：
// 单轮待删除文件数 / 比例超过阈值时，整轮停止删除并等待人工确认，防止网盘异常/掉盘导致误清本地媒体库。
type StrmDeleteFuseConfig struct {
	Enabled    bool    `json:"delete_fuse_enabled"`
	MaxCount   int     `json:"delete_fuse_max_count,omitempty"`
	MaxPercent float64 `json:"delete_fuse_max_percent,omitempty"`
	Mode       string  `json:"delete_fuse_mode,omitempty"` // both | count | percent | off
}

const (
	DefaultStrmDeleteFuseMaxCount   = 50
	DefaultStrmDeleteFuseMaxPercent = 5.0
)

// DefaultStrmDeleteFuseConfig 返回默认开启的阈值（50 个且 5%、both）。
func DefaultStrmDeleteFuseConfig() StrmDeleteFuseConfig {
	return StrmDeleteFuseConfig{Enabled: true, MaxCount: DefaultStrmDeleteFuseMaxCount, MaxPercent: DefaultStrmDeleteFuseMaxPercent, Mode: "both"}
}

func NormalizeStrmDeleteFuseConfig(in StrmDeleteFuseConfig) (StrmDeleteFuseConfig, error) {
	out := in
	mode := strings.ToLower(strings.TrimSpace(out.Mode))
	if mode == "" {
		mode = "both"
	}
	switch mode {
	case "both", "count", "percent":
	case "off":
		out.Enabled = false
	default:
		return StrmDeleteFuseConfig{}, fmt.Errorf("strm_delete_fuse.delete_fuse_mode 仅支持 both / count / percent / off")
	}
	if out.MaxCount < 0 {
		return StrmDeleteFuseConfig{}, fmt.Errorf("strm_delete_fuse.delete_fuse_max_count 不能为负数")
	}
	if out.MaxPercent < 0 || out.MaxPercent > 100 {
		return StrmDeleteFuseConfig{}, fmt.Errorf("strm_delete_fuse.delete_fuse_max_percent 必须在 0~100 之间")
	}
	if out.MaxCount == 0 {
		out.MaxCount = DefaultStrmDeleteFuseMaxCount
	}
	if out.MaxPercent == 0 {
		out.MaxPercent = DefaultStrmDeleteFuseMaxPercent
	}
	out.Mode = mode
	return out, nil
}

// ShouldTrip 返回本轮删除候选是否触发熔断。
func (c StrmDeleteFuseConfig) ShouldTrip(deleting, total int) bool {
	mode := strings.ToLower(strings.TrimSpace(c.Mode))
	if !c.Enabled || mode == "off" || deleting <= 0 {
		return false
	}
	countHit := c.MaxCount > 0 && deleting > c.MaxCount
	percentHit := total > 0 && float64(deleting)*100/float64(total) > c.MaxPercent
	switch mode {
	case "count":
		return countHit
	case "percent":
		return percentHit
	case "both", "":
		return countHit && percentHit
	default:
		return false
	}
}

func (c StrmDeleteFuseConfig) TripMessage(deleting, total int) string {
	pct := 0.0
	if total > 0 {
		pct = float64(deleting) * 100 / float64(total)
	}
	return fmt.Sprintf("STRM sync_clean 删除熔断触发：本轮待删除 %d / 共 %d 个 .strm（%.2f%%），超过阈值（max_count=%d, max_percent=%.1f%%, mode=%s），已跳过删除等待人工确认",
		deleting, total, pct, c.MaxCount, c.MaxPercent, c.Mode)
}
