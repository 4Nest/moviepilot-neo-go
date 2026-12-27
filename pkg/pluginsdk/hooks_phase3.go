package pluginsdk

// ---------------- Phase 3：核心同步链式钩子 DTO（#2 / #3 / #4 / #6） ----------------

// SubscribeCompletionMediaSummary 提供 subscribe.completion_check 所需的脱敏媒体与解析摘要（零凭据）。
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

// SubscribeCompletionCheckRequest 是宿主在即将标记订阅完成并归档至 subscribehistory 前派发的同步链式 Hook 入参。
// 宿主在完全无锁态（释放 SubLock）下派发，插件可安全反向调用 /host/v1/subscribes/*。
type SubscribeCompletionCheckRequest struct {
	Subscribe            SubscribeLifecycleEventData      `json:"subscribe"`
	MediaInfo            *SubscribeCompletionMediaSummary `json:"mediainfo,omitempty"`
	Trigger              string                           `json:"trigger,omitempty"` // ingest | library_sync | search | manual
	TotalEpisode         int                              `json:"total_episode,omitempty"`
	StartEpisode         int                              `json:"start_episode,omitempty"`
	LackEpisode          int                              `json:"lack_episode,omitempty"`
	CompletedEpisodes    []int                            `json:"completed_episodes,omitempty"`
	MissingEpisodes      []int                            `json:"missing_episodes,omitempty"`
	BestVersion          bool                             `json:"best_version,omitempty"`
	BestVersionSatisfied bool                             `json:"best_version_satisfied,omitempty"`
	TopTierReached       bool                             `json:"top_tier_reached,omitempty"`
	AllCollected         bool                             `json:"all_collected,omitempty"`
	Cancel               bool                             `json:"cancel,omitempty"`
	Source               string                           `json:"source,omitempty"`
	Reason               string                           `json:"reason,omitempty"`
}

// SubscribeCompletionCheckResponse 是 subscribe.completion_check 同步 Hook 的单插件决策响应。
// NextState 仅白名单允许 "" / "P" / "S"（留空表示不修改当前订阅状态，其他非法值将被宿主忽略并记告警）。
type SubscribeCompletionCheckResponse struct {
	Cancel    bool   `json:"cancel"`
	Source    string `json:"source,omitempty"`
	Reason    string `json:"reason,omitempty"`
	NextState string `json:"next_state,omitempty"`
}

// SubscribeEpisodesRefreshRequest 是宿主刷新订阅总集数时派发的同步链式 Hook 入参。
// 多插件按优先级串行执行时，后一插件可见前序已接受的 TotalEpisode / Source / Reason。
type SubscribeEpisodesRefreshRequest struct {
	Subscribe            SubscribeLifecycleEventData `json:"subscribe"`
	Trigger              string                      `json:"trigger,omitempty"` // before_completion | scheduled_refresh | recompute | search | live_refresh
	TotalEpisode         int                         `json:"total_episode"`
	ResolvedTotalEpisode int                         `json:"resolved_total_episode,omitempty"`
	ManualTotalEpisode   bool                        `json:"manual_total_episode,omitempty"`
	SeriesStatus         string                      `json:"series_status,omitempty"`
	Source               string                      `json:"source,omitempty"`
	Reason               string                      `json:"reason,omitempty"`
}

// SubscribeEpisodesRefreshResponse 是 subscribe.episodes_refresh 同步 Hook 的单插件响应。
// TotalEpisode 必须在 1..5000 合法范围内，LeaseHours 可选范围为 1..168 小时。
type SubscribeEpisodesRefreshResponse struct {
	Override     bool   `json:"override,omitempty"`
	TotalEpisode *int   `json:"total_episode,omitempty"`
	Source       string `json:"source,omitempty"`
	Reason       string `json:"reason,omitempty"`
	LeaseHours   int    `json:"lease_hours,omitempty"`
}

// ResourceSelectionCandidate 是 resource.selection 同步 Hook 中单条严格脱敏的候选摘要。
// 彻底剥离 Enclosure / PageURL / Cookie / Passkey / SiteDomain 及任何内网 IP。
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

// ResourceSelectionRequest 是宿主在候选准入筛选阶段（最终挑选提交前）派发的同步链式 Hook 入参。
type ResourceSelectionRequest struct {
	Subscribe      *SubscribeLifecycleEventData `json:"subscribe,omitempty"`
	Trigger        string                       `json:"trigger,omitempty"` // search | rss | manual
	VersionID      string                       `json:"version_id,omitempty"`
	TargetEpisodes []int                        `json:"target_episodes,omitempty"`
	Candidates     []ResourceSelectionCandidate `json:"candidates"`
}

// ResourceSelectionRejection 描述单条候选的显式拒绝原因（支持 RejectIDs map 与 RejectList 两种响应风格）。
type ResourceSelectionRejection struct {
	CandidateID string `json:"candidate_id"`
	Reason      string `json:"reason,omitempty"`
}

// ResourceSelectionResponse 是 resource.selection 同步 Hook 的单插件响应。
// 宿主仅接受原候选 ID 的过滤与重排，绝不允许插件伪造未知 ID 或篡改下载链接。
type ResourceSelectionResponse struct {
	RejectIDs   map[string]string            `json:"reject_ids,omitempty"`
	RejectList  []ResourceSelectionRejection `json:"reject_list,omitempty"`
	SelectedIDs []string                     `json:"selected_ids,omitempty"`
	Source      string                       `json:"source,omitempty"`
	Reason      string                       `json:"reason,omitempty"`
}

// ResourceSubmitRequest 是宿主在向下载器实际提交单个种子之前派发的同步链式 Hook 入参。
// 严禁包含原始 .torrent 字节、Cookie、Passkey、私有站点域名、下载链接或内网 IP。
type ResourceSubmitRequest struct {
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

// ResourceSubmitResponse 是 resource.submit 同步 Hook 的单插件响应。
type ResourceSubmitResponse struct {
	Cancel bool   `json:"cancel"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ResourceDownloadRequest 是通过 resource.submit 之后、正式触发下载提交前派发的同步链式 Hook 入参。
type ResourceDownloadRequest struct {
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

// ResourceDownloadResponse 是 resource.download 同步 Hook 的单插件响应。
// MarkPending 为受控安全提示（仅在 Cancel=false 且关联有效订阅时由主程序安全评估置待定）。
type ResourceDownloadResponse struct {
	Cancel      bool   `json:"cancel"`
	Source      string `json:"source,omitempty"`
	Reason      string `json:"reason,omitempty"`
	MarkPending bool   `json:"mark_pending,omitempty"`
}

// TransferInterceptRequest 是宿主在执行实际本地/云盘/STRM 转移（移动/硬链/上传）之前派发的同步链式 Hook 入参。
type TransferInterceptRequest struct {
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

// TransferInterceptResponse 是 transfer.intercept 同步 Hook 的单插件响应。
type TransferInterceptResponse struct {
	Cancel bool   `json:"cancel"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// PluginDataResetRequest 是宿主在清空目标插件配置与 KV 数据之前，发往该目标插件自身的同步前置 Hook 入参。
type PluginDataResetRequest struct {
	PluginID         string `json:"plugin_id"`
	StorageNamespace string `json:"storage_namespace,omitempty"`
	ResetScope       string `json:"reset_scope,omitempty"` // reset | uninstall_purge
	Reason           string `json:"reason,omitempty"`
}

// PluginDataResetResponse 是 plugin.data.reset 同步前置 Hook 的目标插件响应。
type PluginDataResetResponse struct {
	OK            bool   `json:"ok"`
	Message       string `json:"message,omitempty"`
	RestoredCount int    `json:"restored_count,omitempty"`
}
