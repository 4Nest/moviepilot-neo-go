package chain

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ApplyTransferEpisodeRemap 在整理、整理预览、目录监控与工作流整理链路中统一触发 episode.remap 插件季集修正。
// 未装配 invoker 或插件未修改时零拷贝返回原 parsed 与 false；修改时返回归一化后的新 *ParsedMedia 与 true。
func ApplyTransferEpisodeRemap(
	ctx context.Context,
	invoker domain.EpisodeRemapHookInvoker,
	srcPath string,
	subtitle string,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
	subscribeID int64,
	targetSeason *int,
	episodeGroup string,
) (*domain.ParsedMedia, bool) {
	if invoker == nil || (parsed == nil && strings.TrimSpace(srcPath) == "") {
		return parsed, false
	}
	// 识别词（CustomIdentifiers）已显式干预季集时遵从用户识别词，不再让 episode.remap 插件改写。
	// 该守卫覆盖整理、整理预览、目录监控、115 云盘监控与工作流整理全部调用点。
	if hasIdentifierEpisodeOverride(parsed) {
		return parsed, false
	}
	title := strings.TrimSpace(filepath.Base(strings.TrimSpace(srcPath)))
	if title == "" || title == "." || title == "/" {
		if parsed != nil {
			title = strings.TrimSpace(parsed.OrgString)
		}
	}
	item := domain.BuildEpisodeRemapItemInput(
		0,
		title,
		subtitle,
		strings.TrimSpace(srcPath),
		parsed,
		media,
		subscribeID,
		targetSeason,
		episodeGroup,
		"",
	)
	out := invoker.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "transfer",
		Items: []domain.EpisodeRemapItemInput{item},
	})
	for _, r := range out.Results {
		if r.Index != 0 || !r.Updated || r.Skip {
			continue
		}
		remappedParsed := domain.ApplyEpisodeRemap(parsed, r, targetSeason)
		if remappedParsed != nil && remappedParsed != parsed && remappedParsed.EpisodeRemapped {
			return remappedParsed, true
		}
		return parsed, false
	}
	return parsed, false
}

// hasIdentifierEpisodeOverride 判定识别词（CustomIdentifiers）是否已对季集做了显式干预。
// 口径与 cmd/mp-neo/transfer_wiring.go 的 hasOffsetApplyWord 保持一致：识别词含 ">>"（集号偏移公式）
// 即视为用户已亲手决定季集，宿主不应再放行 episode.remap 插件改写。
// 仅含 "=>"（组名/清晰度替换）的识别词不改季集，不阻断插件分季修正能力。
func hasIdentifierEpisodeOverride(parsed *domain.ParsedMedia) bool {
	if parsed == nil {
		return false
	}
	for _, w := range parsed.ApplyWords {
		if strings.Contains(w, ">>") {
			return true
		}
	}
	return false
}

func subEpisodeGroupString(sub *SubscribeRecord) string {
	if sub == nil || sub.EpisodeGroup == nil {
		return ""
	}
	return strings.TrimSpace(*sub.EpisodeGroup)
}

func subscribeTargetSeasonPtr(sub *SubscribeRecord) *int {
	if sub == nil || sub.Type != domain.MediaTypeTV {
		return nil
	}
	if sub.Season > 0 || isExplicitSpecialSeason(sub) {
		s := sub.Season
		return &s
	}
	return nil
}

func buildSubscribeMediaInfoForRemap(sub *SubscribeRecord, base *domain.MediaInfo) *domain.MediaInfo {
	var out domain.MediaInfo
	if base != nil {
		out = *base
	}
	if sub == nil {
		if base == nil {
			return nil
		}
		return &out
	}
	if out.Type == "" || out.Type == domain.MediaTypeUnknown {
		out.Type = sub.Type
	}
	if out.Title == "" {
		out.Title = strings.TrimSpace(sub.Name)
	}
	if out.Year == "" {
		out.Year = strings.TrimSpace(sub.Year)
	}
	if out.TMDBID <= 0 {
		out.TMDBID = sub.TMDBID
	}
	if out.IMDBID == "" {
		out.IMDBID = strings.TrimSpace(sub.IMDBID)
	}
	if out.DoubanID == "" {
		out.DoubanID = strings.TrimSpace(sub.DoubanID)
	}
	if out.BangumiID <= 0 {
		out.BangumiID = sub.BangumiID
	}
	if out.EpisodeGroup == "" {
		out.EpisodeGroup = subEpisodeGroupString(sub)
	}
	return &out
}
