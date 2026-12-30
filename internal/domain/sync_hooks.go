package domain

import (
	"context"
	"strings"
)

const (
	// MaxSyncHookEpisodesTotal 限制 subscribe.episodes_refresh 钩子允许覆写的最大合法总集数（与 MaxBackfillEpisodeNumber 对齐）。
	MaxSyncHookEpisodesTotal = 5000
	// MinEpisodesRefreshLeaseHours / MaxEpisodesRefreshLeaseHours 约束总集数租约有效小时范围（1–168h）。
	MinEpisodesRefreshLeaseHours = 1
	MaxEpisodesRefreshLeaseHours = 168
)

// NormalizeCompletionCheckNextState 严格按白名单校验 subscribe.completion_check 返回的 next_state。
// 仅允许 ""（保持原状）、"P"（待定）与 "S"（暂停）；非法状态返回 ("", false)。
func NormalizeCompletionCheckNextState(raw string) (string, bool) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch s {
	case "", "P", "S":
		return s, true
	default:
		return "", false
	}
}

// NormalizeEpisodesRefreshLeaseHours 校验总集数覆写租约小时数（仅允许 1–168h，其余回退为 0）。
func NormalizeEpisodesRefreshLeaseHours(hours int) int {
	if hours < MinEpisodesRefreshLeaseHours || hours > MaxEpisodesRefreshLeaseHours {
		return 0
	}
	return hours
}

// SubscribeHookSnapshot 是跨层传递的脱敏订阅摘要（无任何敏感凭据）。
type SubscribeHookSnapshot struct {
	SubscribeID         int64  `json:"subscribe_id"`
	Name                string `json:"name,omitempty"`
	Year                string `json:"year,omitempty"`
	Type                string `json:"type,omitempty"`
	TMDBID              int    `json:"tmdbid,omitempty"`
	DoubanID            string `json:"doubanid,omitempty"`
	BangumiID           int    `json:"bangumiid,omitempty"`
	IMDBID              string `json:"imdbid,omitempty"`
	MediaSource         string `json:"media_source,omitempty"`
	MediaID             string `json:"mediaid,omitempty"`
	Season              *int   `json:"season,omitempty"`
	EpisodeGroup        string `json:"episode_group,omitempty"`
	State               string `json:"state,omitempty"`
	TotalEpisode        *int   `json:"total_episode,omitempty"`
	StartEpisode        *int   `json:"start_episode,omitempty"`
	LackEpisode         *int   `json:"lack_episode,omitempty"`
	ManualTotalEpisode  bool   `json:"manual_total_episode,omitempty"`
	SavePath            string `json:"save_path,omitempty"`
	Downloader          string `json:"downloader,omitempty"`
	TargetStorage       string `json:"target_storage,omitempty"`
	UpgradeMinDelta     int      `json:"upgrade_min_delta,omitempty"`
	SkipLibraryCheck    bool     `json:"skip_library_check,omitempty"`
	BestVersion            bool     `json:"best_version,omitempty"`
	BestVersionFull        bool     `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays *int     `json:"best_version_timeout_days,omitempty"`
	HoldForBestVersion     bool     `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade bool     `json:"replace_old_on_upgrade,omitempty"`
	MediaCategory       string   `json:"media_category,omitempty"`
	IncludeVariants     bool     `json:"include_variants,omitempty"`
	IncludeVariantTypes []string `json:"include_variant_types,omitempty"`
	VersionMode         string   `json:"version_mode,omitempty"`
	Username            string   `json:"username,omitempty"`
	Source              string `json:"source,omitempty"`
	Date                string `json:"date,omitempty"`
	LastUpdate          string `json:"last_update,omitempty"`
}

// SubscribeCompletionMediaSummary 提供 subscribe.completion_check 所需的脱敏媒体与解析摘要。
type SubscribeCompletionMediaSummary struct {
	TMDBID       int    `json:"tmdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	DoubanID     string `json:"douban_id,omitempty"`
	BangumiID    int    `json:"bangumi_id,omitempty"`
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	Season       *int   `json:"season,omitempty"`
	SeriesStatus string `json:"series_status,omitempty"`
}

// SubscribeCompletionCheckInput 是宿主触发 subscribe.completion_check 同步链式 Hook 的领域入参。
type SubscribeCompletionCheckInput struct {
	Subscribe            SubscribeHookSnapshot            `json:"subscribe"`
	MediaInfo            *SubscribeCompletionMediaSummary `json:"mediainfo,omitempty"`
	Trigger              string                           `json:"trigger,omitempty"`
	TotalEpisode         int                              `json:"total_episode,omitempty"`
	StartEpisode         int                              `json:"start_episode,omitempty"`
	LackEpisode          int                              `json:"lack_episode,omitempty"`
	CompletedEpisodes    []int                            `json:"completed_episodes,omitempty"`
	MissingEpisodes      []int                            `json:"missing_episodes,omitempty"`
	BestVersion          bool                             `json:"best_version,omitempty"`
	BestVersionSatisfied bool                             `json:"best_version_satisfied,omitempty"`
	TopTierReached       bool                             `json:"top_tier_reached,omitempty"`
	AllCollected         bool                             `json:"all_collected,omitempty"`
}

// SubscribeCompletionCheckResult 是 subscribe.completion_check 同步链式 Hook 的最终决策结果。
type SubscribeCompletionCheckResult struct {
	Cancel    bool   `json:"cancel"`
	Source    string `json:"source,omitempty"`
	Reason    string `json:"reason,omitempty"`
	NextState string `json:"next_state,omitempty"`
}

// SubscribeCompletionCheckHookInvoker 跨层 L1 窄接口：供 SubscribeChain 在归档前锁外触发完成否决检查。
type SubscribeCompletionCheckHookInvoker interface {
	InvokeSubscribeCompletionCheck(ctx context.Context, in SubscribeCompletionCheckInput) SubscribeCompletionCheckResult
}

// SubscribeEpisodesRefreshInput 是宿主触发 subscribe.episodes_refresh 同步链式 Hook 的领域入参。
type SubscribeEpisodesRefreshInput struct {
	Subscribe            SubscribeHookSnapshot `json:"subscribe"`
	Trigger              string                `json:"trigger,omitempty"`
	TotalEpisode         int                   `json:"total_episode"`
	ResolvedTotalEpisode int                   `json:"resolved_total_episode,omitempty"`
	ManualTotalEpisode   bool                  `json:"manual_total_episode,omitempty"`
	SeriesStatus         string                `json:"series_status,omitempty"`
}

// SubscribeEpisodesRefreshResult 是 subscribe.episodes_refresh 同步链式 Hook 经多插件串行执行后的最终结果。
type SubscribeEpisodesRefreshResult struct {
	Override     bool   `json:"override"`
	TotalEpisode int    `json:"total_episode,omitempty"`
	Source       string `json:"source,omitempty"`
	Reason       string `json:"reason,omitempty"`
	LeaseHours   int    `json:"lease_hours,omitempty"`
}

// SubscribeEpisodesRefreshHookInvoker 跨层 L1 窄接口：供 SubscribeChain 在总集数刷新阶段锁外触发插件覆写。
type SubscribeEpisodesRefreshHookInvoker interface {
	InvokeSubscribeEpisodesRefresh(ctx context.Context, in SubscribeEpisodesRefreshInput) SubscribeEpisodesRefreshResult
}

// ResourceSelectionCandidate 表示 resource.selection 同步 Hook 中严格脱敏的单条候选摘要。
type ResourceSelectionCandidate struct {
	CandidateID     string `json:"candidate_id"`
	Title           string `json:"title"`
	Description     string `json:"description,omitempty"`
	SiteName        string `json:"site_name,omitempty"`
	InfoHash        string `json:"info_hash,omitempty"`
	Episodes        []int  `json:"episodes,omitempty"`
	BeginSeason     *int   `json:"begin_season,omitempty"`
	EndSeason       *int   `json:"end_season,omitempty"`
	SeasonList      []int  `json:"season_list,omitempty"`
	TotalEpisode    int    `json:"total_episode,omitempty"`
	Size            int64  `json:"size,omitempty"`
	Seeders         int    `json:"seeders,omitempty"`
	IsSeasonPack    bool   `json:"is_season_pack,omitempty"`
	ContentVariant  string `json:"content_variant,omitempty"`
	VersionID       string `json:"version_id,omitempty"`
	TierName        string `json:"tier_name,omitempty"`
	L3Score         int    `json:"l3_score,omitempty"`
	EncodedPriority int    `json:"encoded_priority,omitempty"`
	IsUpgrade       bool   `json:"is_upgrade,omitempty"`
	PubDate         string `json:"pubdate,omitempty"`
}

// ResourceSelectionHookInput 是宿主触发 resource.selection 同步链式 Hook 的领域入参。
type ResourceSelectionHookInput struct {
	Subscribe      *SubscribeHookSnapshot       `json:"subscribe,omitempty"`
	Trigger        string                       `json:"trigger,omitempty"`
	VersionID      string                       `json:"version_id,omitempty"`
	TargetEpisodes []int                        `json:"target_episodes,omitempty"`
	Candidates     []ResourceSelectionCandidate `json:"candidates"`
}

// ResourceSelectionRejection 记录某条候选被插件过滤拒绝的来源与原因。
type ResourceSelectionRejection struct {
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ResourceSelectionHookResult 是 resource.selection 同步链式 Hook 经多插件串行执行后的最终结果。
type ResourceSelectionHookResult struct {
	SelectedIDs []string                              `json:"selected_ids,omitempty"`
	Rejected    map[string]ResourceSelectionRejection `json:"rejected,omitempty"`
	Modified    bool                                  `json:"modified"`
}

// ResourceSelectionHookInvoker 跨层 L1 窄接口：供 SubscribeChain 在候选准入阶段同步过滤与重排。
type ResourceSelectionHookInvoker interface {
	InvokeResourceSelection(ctx context.Context, in ResourceSelectionHookInput) ResourceSelectionHookResult
}

// ResourceSubmitHookInput 是宿主在向下载器实际提交种子前派发 resource.submit 同步 Hook 的领域入参。
type ResourceSubmitHookInput struct {
	SubscribeID     int64  `json:"subscribe_id,omitempty"`
	Downloader      string `json:"downloader,omitempty"`
	InfoHash        string `json:"info_hash,omitempty"`
	Title           string `json:"title,omitempty"`
	Description     string `json:"description,omitempty"`
	SiteName        string `json:"site_name,omitempty"`
	MediaType       string `json:"media_type,omitempty"`
	TMDBID          int    `json:"tmdb_id,omitempty"`
	Year            string `json:"year,omitempty"`
	Season          *int   `json:"season,omitempty"`
	Episodes        []int  `json:"episodes,omitempty"`
	SavePath        string `json:"save_path,omitempty"`
	Size            int64  `json:"size,omitempty"`
	VersionID       string `json:"version_id,omitempty"`
	ContentVariant  string `json:"content_variant,omitempty"`
	BestVersion     bool   `json:"best_version,omitempty"`
	IsSeasonPack    bool   `json:"is_season_pack,omitempty"`
	EncodedPriority int    `json:"encoded_priority,omitempty"`
}

// ResourceSubmitHookResult 是 resource.submit 同步链式 Hook 的最终决策结果。
type ResourceSubmitHookResult struct {
	Cancel bool   `json:"cancel"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ResourceSubmitHookInvoker 跨层 L1 窄接口：供下载分发器/订阅链在下单前同步校验。
type ResourceSubmitHookInvoker interface {
	InvokeResourceSubmit(ctx context.Context, in ResourceSubmitHookInput) ResourceSubmitHookResult
}

// ResourceDownloadHookInput 是通过 resource.submit 后、正式下载前派发 resource.download 同步 Hook 的领域入参。
type ResourceDownloadHookInput struct {
	HasHash         bool   `json:"has_hash"`
	InfoHash        string `json:"info_hash,omitempty"`
	SubscribeID     int64  `json:"subscribe_id,omitempty"`
	Downloader      string `json:"downloader,omitempty"`
	SavePath        string `json:"save_path,omitempty"`
	Title           string `json:"title,omitempty"`
	Description     string `json:"description,omitempty"`
	SiteName        string `json:"site_name,omitempty"`
	MediaType       string `json:"media_type,omitempty"`
	TMDBID          int    `json:"tmdb_id,omitempty"`
	Season          *int   `json:"season,omitempty"`
	Episodes        []int  `json:"episodes,omitempty"`
	Size            int64  `json:"size,omitempty"`
	VersionID       string `json:"version_id,omitempty"`
	BestVersion     bool   `json:"best_version,omitempty"`
	EncodedPriority int    `json:"encoded_priority,omitempty"`
	IsUpgrade       bool   `json:"is_upgrade,omitempty"`
	IsSeasonPack    bool   `json:"is_season_pack,omitempty"`
}

// ResourceDownloadHookResult 是 resource.download 同步链式 Hook 的最终决策结果。
type ResourceDownloadHookResult struct {
	Cancel      bool   `json:"cancel"`
	Source      string `json:"source,omitempty"`
	Reason      string `json:"reason,omitempty"`
	MarkPending bool   `json:"mark_pending,omitempty"`
}

// ResourceDownloadHookInvoker 跨层 L1 窄接口：供下载分发器/订阅链在正式下载前同步触发回调。
type ResourceDownloadHookInvoker interface {
	InvokeResourceDownload(ctx context.Context, in ResourceDownloadHookInput) ResourceDownloadHookResult
}

// TransferInterceptHookInput 是宿主在执行实际本地/云盘/STRM 转移前派发 transfer.intercept 同步 Hook 的领域入参。
type TransferInterceptHookInput struct {
	Src           string `json:"src"`
	Dest          string `json:"dest"`
	SrcStorage    string `json:"src_storage,omitempty"`
	DestStorage   string `json:"dest_storage,omitempty"`
	Mode          string `json:"mode,omitempty"`
	MediaType     string `json:"media_type,omitempty"`
	TMDBID        int    `json:"tmdb_id,omitempty"`
	Title         string `json:"title,omitempty"`
	Year          string `json:"year,omitempty"`
	Season        *int   `json:"season,omitempty"`
	Episodes      []int  `json:"episodes,omitempty"`
	DownloadHash  string `json:"download_hash,omitempty"`
	SubscribeID   int64  `json:"subscribe_id,omitempty"`
	FileSize      int64  `json:"file_size,omitempty"`
	VersionID     string `json:"version_id,omitempty"`
	OverwriteMode string `json:"overwrite_mode,omitempty"`
}

// TransferInterceptHookResult 是 transfer.intercept 同步链式 Hook 的最终决策结果。
type TransferInterceptHookResult struct {
	Cancel bool   `json:"cancel"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// TransferInterceptHookInvoker 跨层 L1 窄接口：供 TransferChain 在实际转移前无锁同步拦截或预清理。
type TransferInterceptHookInvoker interface {
	InvokeTransferIntercept(ctx context.Context, in TransferInterceptHookInput) TransferInterceptHookResult
}
