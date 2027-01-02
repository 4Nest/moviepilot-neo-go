package chain

import (
	"context"
	"fmt"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// SiteUserDataGuardResult 记录一次入库前字段级残缺保护与异常检测的结构化结果。
type SiteUserDataGuardResult struct {
	PreservedFields  []string
	AnomalyFields    []string
	AnomalySummaries []string
}

const monotonicTrafficDropThreshold = 0.20

// GuardSiteUserDataWithSnapshot 对本次解析结果 current 执行入库前字段级残缺保护与异常检测：
//  1. 首次抓取（prev == nil）不做回退；
//  2. 有历史快照时，仅对「解析器支持 + 本次未匹配 + 历史存在有效非零/非空值」的字段保留历史有效值；
//     本次已明确解析出的字段一律按新值覆盖，确保合法变化（魔力消费、做种归零、分享率波动、等级变更等）不被误拦截；
//  3. 同步检测已明确解析字段中的显著异常（upload/download 单调累计大幅下降或归零、username 从非空变空、bonus 从正值归零），
//     仅返回异常摘要供结构化 WARN 日志输出，不阻断写入。
func GuardSiteUserDataWithSnapshot(current, prev *indexer.SiteUserData) SiteUserDataGuardResult {
	var res SiteUserDataGuardResult
	if current == nil || prev == nil {
		return res
	}

	// 兼容未携带字段存在性元数据的结构体：仅对显式 SeedingSizeUnknown 兜底保护。
	if !current.HasParsedPresence() {
		if current.SeedingSizeUnknown && current.SeedingSize == 0 && prev.SeedingSize > 0 {
			current.SeedingSize = prev.SeedingSize
			current.SeedingSizeUnknown = false
			if len(current.SeedingInfo) == 0 && len(prev.SeedingInfo) > 0 {
				current.SeedingInfo = cloneSeedingInfoMatrix(prev.SeedingInfo)
			}
			res.PreservedFields = append(res.PreservedFields, "seeding_size")
		}
		return res
	}

	preserveMissing := func(field indexer.UserDataFieldMask) bool {
		return current.SupportsField(field) && !current.HasParsedField(field)
	}

	// 1. 字段级未匹配旧值保护（按稳定顺序检查，便于日志阅读与测试断言）
	if preserveMissing(indexer.UserDataFieldUsername) && strings.TrimSpace(prev.Username) != "" {
		current.Username = prev.Username
		res.PreservedFields = append(res.PreservedFields, "username")
	}
	if preserveMissing(indexer.UserDataFieldUserID) && strings.TrimSpace(prev.UserID) != "" {
		current.UserID = prev.UserID
		res.PreservedFields = append(res.PreservedFields, "userid")
	}
	if preserveMissing(indexer.UserDataFieldUserLevel) && strings.TrimSpace(prev.UserLevel) != "" {
		current.UserLevel = prev.UserLevel
		res.PreservedFields = append(res.PreservedFields, "user_level")
	}
	if preserveMissing(indexer.UserDataFieldJoinAt) && strings.TrimSpace(prev.JoinAt) != "" {
		current.JoinAt = prev.JoinAt
		res.PreservedFields = append(res.PreservedFields, "join_at")
	}
	if preserveMissing(indexer.UserDataFieldBonus) && prev.Bonus > 0 {
		current.Bonus = prev.Bonus
		res.PreservedFields = append(res.PreservedFields, "bonus")
	}
	if preserveMissing(indexer.UserDataFieldUpload) && prev.Upload > 0 {
		current.Upload = prev.Upload
		res.PreservedFields = append(res.PreservedFields, "upload")
	}
	if preserveMissing(indexer.UserDataFieldDownload) && prev.Download > 0 {
		current.Download = prev.Download
		res.PreservedFields = append(res.PreservedFields, "download")
	}
	if preserveMissing(indexer.UserDataFieldRatio) && prev.Ratio > 0 {
		current.Ratio = prev.Ratio
		res.PreservedFields = append(res.PreservedFields, "ratio")
	}
	if preserveMissing(indexer.UserDataFieldSeeding) && prev.Seeding > 0 {
		current.Seeding = prev.Seeding
		res.PreservedFields = append(res.PreservedFields, "seeding")
	}

	// SeedingSize 保护与 SeedingSizeUnknown 语义严格对齐：
	// 若本次明确解析出 seeding == 0，则 seeding_size 合法归零，不回退；
	// 否则当 seeding_size 未匹配（或 SeedingSizeUnknown 为真）且历史存在有效非零体积时保留上次有效值。
	confirmedZeroSeeding := current.HasParsedField(indexer.UserDataFieldSeeding) && current.Seeding == 0
	if !confirmedZeroSeeding && (preserveMissing(indexer.UserDataFieldSeedingSize) || current.SeedingSizeUnknown) && prev.SeedingSize > 0 {
		current.SeedingSize = prev.SeedingSize
		current.SeedingSizeUnknown = false
		if len(current.SeedingInfo) == 0 && len(prev.SeedingInfo) > 0 {
			current.SeedingInfo = cloneSeedingInfoMatrix(prev.SeedingInfo)
		}
		res.PreservedFields = append(res.PreservedFields, "seeding_size")
	}

	if preserveMissing(indexer.UserDataFieldLeeching) && prev.Leeching > 0 {
		current.Leeching = prev.Leeching
		res.PreservedFields = append(res.PreservedFields, "leeching")
	}
	confirmedZeroLeeching := current.HasParsedField(indexer.UserDataFieldLeeching) && current.Leeching == 0
	if !confirmedZeroLeeching && preserveMissing(indexer.UserDataFieldLeechingSize) && prev.LeechingSize > 0 {
		current.LeechingSize = prev.LeechingSize
		res.PreservedFields = append(res.PreservedFields, "leeching_size")
	}
	if preserveMissing(indexer.UserDataFieldMessageUnread) && prev.MessageUnread > 0 {
		current.MessageUnread = prev.MessageUnread
		res.PreservedFields = append(res.PreservedFields, "message_unread")
	}

	// 2. 已明确解析字段的显著异常检测（仅记录告警，绝不阻断合法写入）
	if current.HasParsedField(indexer.UserDataFieldUsername) && strings.TrimSpace(prev.Username) != "" && strings.TrimSpace(current.Username) == "" {
		res.AnomalyFields = append(res.AnomalyFields, "username")
		res.AnomalySummaries = append(res.AnomalySummaries, "username 从非空变空")
	}
	if current.HasParsedField(indexer.UserDataFieldUpload) && prev.Upload > 0 {
		if current.Upload == 0 {
			res.AnomalyFields = append(res.AnomalyFields, "upload")
			res.AnomalySummaries = append(res.AnomalySummaries, fmt.Sprintf("upload 从 %d 归零", prev.Upload))
		} else if current.Upload < prev.Upload {
			dropRatio := float64(prev.Upload-current.Upload) / float64(prev.Upload)
			if dropRatio >= monotonicTrafficDropThreshold {
				res.AnomalyFields = append(res.AnomalyFields, "upload")
				res.AnomalySummaries = append(res.AnomalySummaries, fmt.Sprintf("upload 异常下降 %.1f%%（%d -> %d）", dropRatio*100, prev.Upload, current.Upload))
			}
		}
	}
	if current.HasParsedField(indexer.UserDataFieldDownload) && prev.Download > 0 {
		if current.Download == 0 {
			res.AnomalyFields = append(res.AnomalyFields, "download")
			res.AnomalySummaries = append(res.AnomalySummaries, fmt.Sprintf("download 从 %d 归零", prev.Download))
		} else if current.Download < prev.Download {
			dropRatio := float64(prev.Download-current.Download) / float64(prev.Download)
			if dropRatio >= monotonicTrafficDropThreshold {
				res.AnomalyFields = append(res.AnomalyFields, "download")
				res.AnomalySummaries = append(res.AnomalySummaries, fmt.Sprintf("download 异常下降 %.1f%%（%d -> %d）", dropRatio*100, prev.Download, current.Download))
			}
		}
	}
	if current.HasParsedField(indexer.UserDataFieldBonus) && prev.Bonus > 0 && current.Bonus == 0 {
		res.AnomalyFields = append(res.AnomalyFields, "bonus")
		res.AnomalySummaries = append(res.AnomalySummaries, fmt.Sprintf("bonus 从 %.2f 归零", prev.Bonus))
	}

	return res
}

func cloneSeedingInfoMatrix(src [][]float64) [][]float64 {
	if len(src) == 0 {
		return nil
	}
	out := make([][]float64, len(src))
	for i, row := range src {
		if len(row) == 0 {
			continue
		}
		cp := make([]float64, len(row))
		copy(cp, row)
		out[i] = cp
	}
	return out
}

func (c *SiteChain) loadLatestSiteUserDataSnapshot(ctx context.Context, site *indexer.ResolvedSite, ud *indexer.SiteUserData) *indexer.SiteUserData {
	if c == nil || c.repo == nil {
		return nil
	}
	snapRepo, ok := c.repo.(SiteUserDataSnapshotRepository)
	if !ok || snapRepo == nil {
		return nil
	}
	candidates := make([]string, 0, 3)
	appendCandidate := func(raw string) {
		dom := strings.TrimSpace(raw)
		if dom == "" {
			return
		}
		for _, ex := range candidates {
			if strings.EqualFold(ex, dom) {
				return
			}
		}
		candidates = append(candidates, dom)
	}
	if ud != nil {
		appendCandidate(ud.Domain)
	}
	if site != nil {
		appendCandidate(site.Def.Domain)
		appendCandidate(site.Runtime.Domain)
	}
	for _, dom := range candidates {
		prev, found, err := snapRepo.GetLatestSiteUserData(ctx, dom)
		if err == nil && found && prev != nil {
			return prev
		}
	}
	return nil
}

func (c *SiteChain) applySiteUserDataFieldGuard(ctx context.Context, site *indexer.ResolvedSite, siteLabel string, ud *indexer.SiteUserData) {
	if c == nil || ud == nil {
		return
	}
	prev := c.loadLatestSiteUserDataSnapshot(ctx, site, ud)
	if prev == nil {
		return
	}
	guardRes := GuardSiteUserDataWithSnapshot(ud, prev)
	if c.logger == nil {
		return
	}
	dom := strings.TrimSpace(ud.Domain)
	if dom == "" && site != nil {
		dom = firstNonEmptyStr(site.Def.Domain, site.Runtime.Domain)
	}
	if len(guardRes.PreservedFields) > 0 {
		c.logger.WarnContext(ctx,
			fmt.Sprintf("站点[%s]用户数据部分字段未匹配，已保留上次有效值：%s", siteLabel, strings.Join(guardRes.PreservedFields, ",")),
			"site", siteLabel,
			"domain", dom,
			"schema", ud.Schema,
			"preserved_fields", guardRes.PreservedFields,
			"preserved_count", len(guardRes.PreservedFields),
		)
	}
	if len(guardRes.AnomalyFields) > 0 {
		c.logger.WarnContext(ctx,
			fmt.Sprintf("站点[%s]用户数据检测到已解析字段异常变化（已按新值写入）：%s", siteLabel, strings.Join(guardRes.AnomalySummaries, "; ")),
			"site", siteLabel,
			"domain", dom,
			"schema", ud.Schema,
			"anomaly_fields", guardRes.AnomalyFields,
			"anomalies", guardRes.AnomalySummaries,
		)
	}
}
