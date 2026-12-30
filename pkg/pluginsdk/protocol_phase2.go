package pluginsdk

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
)

// ---------------- #8：订阅缺集口径只读查询 DTO ----------------

// ResolveSubscribeMissingRequest 描述订阅缺集只读计算请求。
// 支持通过 subscribe_id 读取主程序存量订阅，或通过显式媒体/季参数直接评估缺集口径。
type ResolveSubscribeMissingRequest struct {
	SubscribeID                 int64  `json:"subscribe_id,omitempty"`
	Type                        string `json:"type,omitempty"` // 电影 | 电视剧 | movie | tv
	Title                       string `json:"title,omitempty"`
	Year                        string `json:"year,omitempty"`
	TMDBID                      int    `json:"tmdb_id,omitempty"`
	IMDBID                      string `json:"imdb_id,omitempty"`
	DoubanID                    string `json:"douban_id,omitempty"`
	BangumiID                   int    `json:"bangumi_id,omitempty"`
	Season                      *int   `json:"season,omitempty"`
	TotalEpisode                *int   `json:"total_episode,omitempty"`
	StartEpisode                *int   `json:"start_episode,omitempty"`
	CompletedEpisodes           []int  `json:"completed_episodes,omitempty"`
	BestVersion                 *bool  `json:"best_version,omitempty"`
	BestVersionFull             *bool  `json:"best_version_full,omitempty"`
	HoldForBestVersion          *bool  `json:"hold_for_best_version,omitempty"`
	BestVersionAcceptDownloaded bool   `json:"best_version_accept_downloaded,omitempty"`
	ManualTotalEpisode          *bool  `json:"manual_total_episode,omitempty"`
	TotalsAreEpisodeNumbers     bool   `json:"totals_are_episode_numbers,omitempty"`
	RaiseOnQueryFailure         bool   `json:"raise_on_query_failure,omitempty"`
}

// ResolveSubscribeMissingResponse 返回与主程序同源的订阅缺集与洗版达标计算结果。
// QueryFailed / QueryError 严格区分「媒体库查询失败」与「未找到/缺集」。
type ResolveSubscribeMissingResponse struct {
	SubscribeID                  int64  `json:"subscribe_id,omitempty"`
	Type                         string `json:"type"` // 电影 | 电视剧
	Season                       int    `json:"season,omitempty"`
	EffectiveTotalEpisode        int    `json:"effective_total_episode"`
	StartEpisode                 int    `json:"start_episode"`
	ManualTotalEpisode           bool   `json:"manual_total_episode,omitempty"`
	ExpectedEpisodes             []int  `json:"expected_episodes,omitempty"`
	LibraryEpisodes              []int  `json:"library_episodes,omitempty"`
	DownloadedEpisodes           []int  `json:"downloaded_episodes,omitempty"`
	ExistingEpisodes             []int  `json:"existing_episodes,omitempty"`
	MissingEpisodes              []int  `json:"missing_episodes,omitempty"`
	LackEpisode                  int    `json:"lack_episode"`
	MovieExists                  bool   `json:"movie_exists,omitempty"`
	Complete                     bool   `json:"complete"`
	BestVersion                  bool   `json:"best_version,omitempty"`
	BestVersionSatisfied         bool   `json:"best_version_satisfied"`
	BestVersionSatisfiedEpisodes []int  `json:"best_version_satisfied_episodes,omitempty"`
	BestVersionPendingEpisodes   []int  `json:"best_version_pending_episodes,omitempty"`
	QueryFailed                  bool   `json:"query_failed,omitempty"`
	QueryError                   string `json:"query_error,omitempty"`
	LibrarySource                string `json:"library_source,omitempty"`
}

// ---------------- #9：订阅受控 CRUD、强制搜索、决策、历史与只读配置 DTO ----------------

// CreateSubscribeRequest 请求宿主受控创建/克隆订阅（持 SubLock 落盘并发布 subscribe.added）。
type CreateSubscribeRequest = AddSubscribeRequest

// CreateSubscribeResponse 返回新建/克隆后的订阅 ID 与只读摘要。
type CreateSubscribeResponse struct {
	Success     bool           `json:"success"`
	SubscribeID int64          `json:"subscribe_id,omitempty"`
	Message     string         `json:"message,omitempty"`
	Subscribe   *SubscribeItem `json:"subscribe,omitempty"`
}

// UpdateSubscribeRequest 请求宿主受控更新订阅的白名单配置字段。
// 严禁修改 username 及 PR #411 保护的运行态字段（如 completed_episodes / missing_episodes / episode_priority / current_priority 等），
// 命中受保护字段将由宿主直接返回 HTTP 422。
type UpdateSubscribeRequest struct {
	ID                  int64    `json:"id"`
	Name                *string  `json:"name,omitempty"`
	Year                *string  `json:"year,omitempty"`
	Type                *string  `json:"type,omitempty"`
	Keyword             *string  `json:"keyword,omitempty"`
	TMDBID              *int     `json:"tmdbid,omitempty"`
	IMDBID              *string  `json:"imdbid,omitempty"`
	DoubanID            *string  `json:"doubanid,omitempty"`
	BangumiID           *int     `json:"bangumiid,omitempty"`
	Season              *int     `json:"season,omitempty"`
	Poster              *string  `json:"poster,omitempty"`
	Backdrop            *string  `json:"backdrop,omitempty"`
	Description         *string  `json:"description,omitempty"`
	Vote                *float64 `json:"vote,omitempty"`
	TotalEpisode        *int     `json:"total_episode,omitempty"`
	StartEpisode        *int     `json:"start_episode,omitempty"`
	ManualTotalEpisode  *bool    `json:"manual_total_episode,omitempty"`
	SavePath            *string  `json:"save_path,omitempty"`
	Downloader          *string  `json:"downloader,omitempty"`
	TargetStorage       *string  `json:"target_storage,omitempty"`
	BestVersion               *bool    `json:"best_version,omitempty"`
	BestVersionFull           *bool    `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays    *int     `json:"best_version_timeout_days,omitempty"`
	BestVersionTimeoutDaysSet bool     `json:"best_version_timeout_days_set,omitempty"`
	HoldForBestVersion        *bool    `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade *bool    `json:"replace_old_on_upgrade,omitempty"`
	UpgradeMinDelta     *int     `json:"upgrade_min_delta,omitempty"`
	Filter              *string  `json:"filter,omitempty"`
	FilterGroups        []string `json:"filter_groups,omitempty"`
	FilterGroupsSet     bool     `json:"filter_groups_set,omitempty"`
	Include             *string  `json:"include,omitempty"`
	Exclude             *string  `json:"exclude,omitempty"`
	Quality             *string  `json:"quality,omitempty"`
	Resolution          *string  `json:"resolution,omitempty"`
	Effect              *string  `json:"effect,omitempty"`
	ReleaseGroup        *string  `json:"release_group,omitempty"`
	EpisodeOffset       *string  `json:"episode_offset,omitempty"`
	CustomWords         *string  `json:"custom_words,omitempty"`
	Sites               []int64  `json:"sites,omitempty"`
	SitesSet            bool     `json:"sites_set,omitempty"`
	EpisodeGroup        *string  `json:"episode_group,omitempty"`
	State               *string  `json:"state,omitempty"`
	SkipLibraryCheck    *bool    `json:"skip_library_check,omitempty"`
	SearchIMDBID        *bool    `json:"search_imdbid,omitempty"`
	MediaCategory       *string  `json:"media_category,omitempty"`
	IncludeVariants     *bool    `json:"include_variants,omitempty"`
	IncludeVariantTypes []string `json:"include_variant_types,omitempty"`
	VersionMode         *string  `json:"version_mode,omitempty"`
	UserNote            *string  `json:"user_note,omitempty"`
}

// UpdateSubscribeResponse 返回受控更新后的订阅摘要。
type UpdateSubscribeResponse struct {
	Success   bool           `json:"success"`
	Message   string         `json:"message,omitempty"`
	Subscribe *SubscribeItem `json:"subscribe,omitempty"`
}

// ForceSearchSubscribeResponse 描述触发单条订阅强制搜索的结果。
type ForceSearchSubscribeResponse struct {
	Success     bool   `json:"success"`
	SubscribeID int64  `json:"subscribe_id"`
	Status      string `json:"status,omitempty"` // queued | completed | skipped
	Message     string `json:"message,omitempty"`
}

// SubscribeDecisionCandidate 表示单条订阅决策追踪中严格脱敏的候选条目。
type SubscribeDecisionCandidate struct {
	CandidateID     string `json:"candidate_id"`
	VersionID       string `json:"version_id,omitempty"`
	ContentVariant  string `json:"content_variant,omitempty"`
	Title           string `json:"title"`
	Description     string `json:"description,omitempty"`
	SiteName        string `json:"site_name,omitempty"`
	InfoHash        string `json:"info_hash,omitempty"`
	Size            int64  `json:"size,omitempty"`
	Seeders         int    `json:"seeders,omitempty"`
	Episodes        []int  `json:"episodes,omitempty"`
	IsSeasonPack    bool   `json:"is_season_pack,omitempty"`
	Outcome         string `json:"outcome"`
	Reason          string `json:"reason,omitempty"`
	TierName        string `json:"tier_name,omitempty"`
	L3Score         int    `json:"l3_score,omitempty"`
	EncodedPriority int    `json:"encoded_priority,omitempty"`
	ExistingScore   int    `json:"existing_score,omitempty"`
}

// SubscribeDecisionRound 表示单轮订阅搜索/RSS 决策摘要。
type SubscribeDecisionRound struct {
	RoundID            string                       `json:"round_id"`
	Trigger            string                       `json:"trigger"`
	Timestamp          string                       `json:"timestamp,omitempty"`
	TotalFound         int                          `json:"total_found"`
	SelectedCount      int                          `json:"selected_count"`
	RejectedL1Count    int                          `json:"rejected_l1_count"`
	RejectedBlacklist  int                          `json:"rejected_blacklist_count"`
	CoveredInFlight    int                          `json:"covered_inflight_count"`
	CoveredExisting    int                          `json:"covered_existing_count"`
	DeltaInsufficient  int                          `json:"delta_insufficient_count"`
	FoldedBySeasonPack int                          `json:"folded_by_season_pack_count"`
	SeasonPackUsed     bool                         `json:"season_pack_used,omitempty"`
	SkipReason         string                       `json:"skip_reason,omitempty"`
	Candidates         []SubscribeDecisionCandidate `json:"candidates,omitempty"`
}

// SubscribeDecisionsResponse 是 GET /host/v1/subscribes/{id}/decisions 的同源脱敏响应。
type SubscribeDecisionsResponse struct {
	SubscribeID int64                    `json:"subscribe_id"`
	HoldMode    bool                     `json:"hold_mode,omitempty"`
	Rounds      []SubscribeDecisionRound `json:"rounds"`
}

// ListSubscribeHistoryRequest 描述按媒体类型与分页查询订阅完成历史的入参。
type ListSubscribeHistoryRequest struct {
	Type  string `json:"type,omitempty"`  // "" | 电影 | 电视剧 | movie | tv
	Page  int    `json:"page,omitempty"`  // 默认 1
	Count int    `json:"count,omitempty"` // 默认 30，上限 500
}

// SubscribeHistoryPage 返回按条件分页的订阅完成历史脱敏列表。
type SubscribeHistoryPage struct {
	Items   []SubscribeHistoryItem `json:"items"`
	Total   int                    `json:"total"`
	Page    int                    `json:"page"`
	Count   int                    `json:"count"`
	HasMore bool                   `json:"has_more"`
}

// ListDownloadHistoryRequest 描述分页与条件过滤查询下载历史的入参。
type ListDownloadHistoryRequest struct {
	Page         int    `json:"page,omitempty"`
	Count        int    `json:"count,omitempty"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Type         string `json:"type,omitempty"`
}

// DownloadHistoryItem 表示严格脱敏后的下载历史条目（不含站点凭据、passkey URL 或 cookie）。
// EpisodeGroup 优先取数据库 episode_group 列；若列为空且脱敏后的 Note 含合法 episode_group 则安全回填。
// Note 仅输出确认非敏感的白名单键（当前为 source、episode_group），其余键一律剥离；无有效键时为 nil（omitempty 省略）。
type DownloadHistoryItem struct {
	ID                 int64          `json:"id"`
	Type               string         `json:"type,omitempty"`
	Title              string         `json:"title,omitempty"`
	Year               string         `json:"year,omitempty"`
	TMDBID             int            `json:"tmdbid,omitempty"`
	MediaSource        string         `json:"media_source,omitempty"`
	MediaID            string         `json:"media_id,omitempty"`
	Seasons            string         `json:"seasons,omitempty"`
	Episodes           string         `json:"episodes,omitempty"`
	EpisodeGroup       string         `json:"episode_group,omitempty"`
	Downloader         string         `json:"downloader,omitempty"`
	DownloadHash       string         `json:"download_hash,omitempty"`
	TorrentName        string         `json:"torrent_name,omitempty"`
	TorrentDescription string         `json:"torrent_description,omitempty"`
	TorrentSite        string         `json:"torrent_site,omitempty"`
	Username           string         `json:"username,omitempty"`
	Channel            string         `json:"channel,omitempty"`
	Date               string         `json:"date,omitempty"`
	SubscribeID        *int64         `json:"subscribe_id,omitempty"`
	VersionRuleID      string         `json:"version_rule_id,omitempty"`
	Note               map[string]any `json:"note,omitempty"`
}

// DownloadHistoryPage 是 GET /host/v1/download/history 的脱敏分页响应。
type DownloadHistoryPage struct {
	Items   []DownloadHistoryItem `json:"items"`
	Total   int                   `json:"total"`
	Page    int                   `json:"page"`
	Count   int                   `json:"count"`
	HasMore bool                  `json:"has_more"`
}

// ListTransferHistoryRequest 描述按游标或过滤条件查询整理历史的入参。
type ListTransferHistoryRequest struct {
	SinceID      int64  `json:"since_id,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Status       *bool  `json:"status,omitempty"`
	Title        string `json:"title,omitempty"`
	MediaSource  string `json:"media_source,omitempty"`
	MediaID      string `json:"media_id,omitempty"`
	TMDBID       int    `json:"tmdbid,omitempty"`
	Type         string `json:"type,omitempty"`
	Page         int    `json:"page,omitempty"`
	Count        int    `json:"count,omitempty"`
}

// DefaultTVSubscribeConfigResponse 返回宿主系统配置 DefaultTvSubscribeConfig 的只读脱敏摘要。
type DefaultTVSubscribeConfigResponse struct {
	Found  bool           `json:"found"`
	Config map[string]any `json:"config"`
}

// LastSearchResultItem 表示严格脱敏后的最近搜索结果摘要（不含任何 passkey/cookie/私有站点下载链/内网地址）。
type LastSearchResultItem struct {
	SiteName       string   `json:"site_name,omitempty"`
	Title          string   `json:"title"`
	Description    string   `json:"description,omitempty"`
	MediaType      string   `json:"media_type,omitempty"`
	MediaTitle     string   `json:"media_title,omitempty"`
	Year           string   `json:"year,omitempty"`
	TMDBID         int      `json:"tmdb_id,omitempty"`
	Season         *int     `json:"season,omitempty"`
	SeasonList     []int    `json:"season_list,omitempty"`
	Episodes       []int    `json:"episodes,omitempty"`
	TotalEpisode   int      `json:"total_episode,omitempty"`
	IsSeasonPack   bool     `json:"is_season_pack,omitempty"`
	Size           int64    `json:"size,omitempty"`
	Seeders        int      `json:"seeders,omitempty"`
	Peers          int      `json:"peers,omitempty"`
	Grabs          int      `json:"grabs,omitempty"`
	PubDate        string   `json:"pubdate,omitempty"`
	Resolution     string   `json:"resolution,omitempty"`
	VideoCodec     string   `json:"video_codec,omitempty"`
	Effect         string   `json:"effect,omitempty"`
	ReleaseGroup   string   `json:"release_group,omitempty"`
	DownloadFactor float64  `json:"download_volume_factor,omitempty"`
	UploadFactor   float64  `json:"upload_volume_factor,omitempty"`
	HitAndRun      bool     `json:"hit_and_run,omitempty"`
	Labels         []string `json:"labels,omitempty"`
}

// LastSearchResultsResponse 是 GET /host/v1/search/last 的严格脱敏响应。
type LastSearchResultsResponse struct {
	Items []LastSearchResultItem `json:"items"`
	Total int                    `json:"total"`
}

// ---------------- #10：受控存储删除与整理历史联动删除 DTO ----------------

// BuildStorageDeleteConfirmToken 生成与宿主一致的确定性目录递归删除二次确认令牌，
// 防止插件误传空值或误删非预期目录。
func BuildStorageDeleteConfirmToken(storage, targetPath string) string {
	s := strings.ToLower(strings.TrimSpace(storage))
	switch s {
	case "", "local":
		s = "local"
	case "115", "cloud115":
		s = "u115"
	case "139", "cloud139":
		s = "u139"
	}
	cleanPath := path.Clean(strings.ReplaceAll(strings.TrimSpace(targetPath), "\\", "/"))
	sum := sha256.Sum256([]byte("mp-storage-delete-dir:v1:" + s + ":" + cleanPath))
	return "deldir_" + hex.EncodeToString(sum[:12])
}

// DeleteStorageFileRequest 请求宿主删除已授权根目录内的单个文件（需 storage:delete 权限）。
type DeleteStorageFileRequest struct {
	Storage string `json:"storage,omitempty"` // local（默认）| u115 | u139
	Path    string `json:"path"`
}

// DeleteStorageDirectoryRequest 请求宿主删除已授权根目录内的目录（需 storage:delete 权限）。
// 递归删除非空目录时必须显式传 recursive=true 与匹配目标路径的 confirm_token。
type DeleteStorageDirectoryRequest struct {
	Storage      string `json:"storage,omitempty"` // local（默认）| u115 | u139
	Path         string `json:"path"`
	Recursive    bool   `json:"recursive,omitempty"`
	ConfirmToken string `json:"confirm_token,omitempty"`
}

// StorageDeleteResponse 返回受控存储删除结果。
type StorageDeleteResponse struct {
	Success bool   `json:"success"`
	Deleted bool   `json:"deleted"`
	Storage string `json:"storage,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message,omitempty"`
}

// DeleteTransferHistoryRequest 请求宿主删除指定整理历史记录，并可选联动删除源文件、目标媒体文件或关联 STRM（含本地/115/139/STRM 守卫）。
// 基础调用需要 transfer:write；当 delete_src=true、delete_dest=true 或 delete_strm=true 时必须同时具备 storage:delete 权限。
// 安全契约（能力标识 HostFeatureTransferHistoryDeleteGuard）：
//   - delete_src=true 仅删除源文件本身，绝不隐式联动删除下载器种子（删种统一走带 added_on 代际护栏的 DeleteTorrent）；
//   - delete_strm=false（默认）不隐式删除关联 .strm 文件，仅按既有事务解绑 strm_record.transfer_id；
//   - delete_strm=true 基于宿主权威 strm_record 关联并经受控根目录与符号链接逃逸检查后安全删除 .strm 文件及对应 strm_record。
type DeleteTransferHistoryRequest struct {
	ID         int64 `json:"id"`
	DeleteSrc  bool  `json:"delete_src,omitempty"`
	DeleteDest bool  `json:"delete_dest,omitempty"`
	DeleteSTRM bool  `json:"delete_strm,omitempty"`
}

// DeleteTransferHistoryResponse 返回整理历史联动删除结果与事件广播状态。
type DeleteTransferHistoryResponse struct {
	Success         bool     `json:"success"`
	ID              int64    `json:"id"`
	RecordDeleted   bool     `json:"record_deleted"`
	SrcDeleted      bool     `json:"src_deleted"`
	DestDeleted     bool     `json:"dest_deleted"`
	StrmDeleted     bool     `json:"strm_deleted,omitempty"`
	TorrentsDeleted int      `json:"torrents_deleted,omitempty"`
	EventEmitted    bool     `json:"event_emitted"`
	Warnings        []string `json:"warnings,omitempty"`
	Message         string   `json:"message,omitempty"`
}

// ---------------- #11：站点候选证据只读摘要 DTO ----------------

// SubscribeCandidateEvidenceItem 表示与指定订阅相关的严格脱敏站点候选证据摘要。
// 严禁暴露内部 Context、cookie、passkey、enclosure/download 鉴权链接或内网地址。
type SubscribeCandidateEvidenceItem struct {
	Title           string `json:"title"`
	Description     string `json:"description,omitempty"`
	SiteName        string `json:"site_name,omitempty"`
	Episodes        []int  `json:"episodes,omitempty"`
	BeginSeason     *int   `json:"begin_season,omitempty"`
	EndSeason       *int   `json:"end_season,omitempty"`
	SeasonList      []int  `json:"season_list,omitempty"`
	TotalEpisode    int    `json:"total_episode,omitempty"`
	IsSeasonPack    bool   `json:"is_season_pack,omitempty"`
	IsCompletedHint bool   `json:"is_completed_hint,omitempty"`
	MatchSource     string `json:"match_source,omitempty"`    // rss | spider | search | title_fallback | decision_cache
	ResourceSource  string `json:"resource_source,omitempty"` // rss | spider | schedule | manual | force | immediate | new_sub
	Size            int64  `json:"size,omitempty"`
	Seeders         int    `json:"seeders,omitempty"`
	PubDate         string `json:"pubdate,omitempty"`
	Outcome         string `json:"outcome,omitempty"`
	Reason          string `json:"reason,omitempty"`
	VersionID       string `json:"version_id,omitempty"`
	ContentVariant  string `json:"content_variant,omitempty"`
}

// SubscribeCandidateEvidenceResponse 是 GET /host/v1/subscribes/{id}/candidate-evidence 的严格脱敏响应。
type SubscribeCandidateEvidenceResponse struct {
	SubscribeID int64                            `json:"subscribe_id"`
	Items       []SubscribeCandidateEvidenceItem `json:"items"`
	Total       int                              `json:"total"`
}
