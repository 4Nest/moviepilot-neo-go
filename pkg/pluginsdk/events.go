package pluginsdk

import (
	"encoding/json"
	"time"
)

// 标准可订阅异步事件常量（manifest.events 白名单）。
// 投递语义为「至多一次（at-most-once）」：队列满或插件重启期间事件可能丢失，
// 关键消费方（如自动入库字幕队列）应持久化最后处理的 transfer_id，并在启动后调用 /host/v1/transfer/history?since_id= 补拉。
const (
	EventTransferComplete    = "transfer.complete"
	EventTransferFailed      = "transfer.failed"
	EventSubscribeAdded      = "subscribe.added"
	EventSubscribeMatched    = "subscribe.matched"
	EventSubscribeModified   = "subscribe.modified"
	EventSubscribeComplete   = "subscribe.complete"
	EventSubscribeDeleted    = "subscribe.deleted"
	EventDownloadAdded       = "download.added"
	EventDownloadFileDeleted = "download.file_deleted"
	EventMediaScraped          = "media.scraped"
	EventMessageAction         = "message.action"
	EventPluginAction          = "plugin.action"
	EventNoticeMessage         = "notice.message"
	EventSiteUserDataRefreshed = "site.userdata.refreshed"
)

var knownPluginEvents = map[string]struct{}{
	EventTransferComplete:      {},
	EventTransferFailed:        {},
	EventSubscribeAdded:        {},
	EventSubscribeMatched:      {},
	EventSubscribeModified:     {},
	EventSubscribeComplete:     {},
	EventSubscribeDeleted:      {},
	EventDownloadAdded:         {},
	EventDownloadFileDeleted:   {},
	EventMediaScraped:          {},
	EventMessageAction:         {},
	EventPluginAction:          {},
	EventNoticeMessage:         {},
	EventSiteUserDataRefreshed: {},
}

// IsKnownPluginEvent 判断事件名是否属于 Plugin API v1 标准可订阅事件。
func IsKnownPluginEvent(eventType string) bool {
	_, ok := knownPluginEvents[eventType]
	return ok
}

// KnownPluginEvents 返回所有可订阅标准事件名称列表。
func KnownPluginEvents() []string {
	return []string{
		EventTransferComplete,
		EventTransferFailed,
		EventSubscribeAdded,
		EventSubscribeMatched,
		EventSubscribeModified,
		EventSubscribeComplete,
		EventSubscribeDeleted,
		EventDownloadAdded,
		EventDownloadFileDeleted,
		EventMediaScraped,
		EventMessageAction,
		EventPluginAction,
		EventNoticeMessage,
		EventSiteUserDataRefreshed,
	}
}

// PluginEvent 表示宿主与插件之间传递的异步事件信封（不直接暴露宿主内部 domain.Event）。
type PluginEvent struct {
	Seq        uint64         `json:"seq,omitempty"`
	ID         string         `json:"id,omitempty"`
	Type       string         `json:"type"`
	PrimaryKey string         `json:"primary_key,omitempty"`
	Source     string         `json:"source,omitempty"`
	TraceID    string         `json:"trace_id,omitempty"`
	Timestamp  time.Time      `json:"timestamp,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// TransferCompleteEventData 是 transfer.complete 事件的标准脱敏载荷 DTO。
type TransferCompleteEventData struct {
	TransferID   int64  `json:"transfer_id"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Mode         string `json:"mode,omitempty"`
	SrcPath      string `json:"src_path,omitempty"`
	DestPath     string `json:"dest_path,omitempty"`
	DestStorage  string `json:"dest_storage,omitempty"`
	CloudPath    string `json:"cloud_path,omitempty"`
	StrmPath     string `json:"strm_path,omitempty"`
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	MediaSource  string `json:"media_source,omitempty"`
	MediaID      string `json:"media_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	Episode      *int   `json:"episode,omitempty"`
	Episodes     []int  `json:"episodes,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	Success      bool   `json:"success"`
}

// TransferFailedEventData 是 transfer.failed 事件的标准脱敏载荷 DTO。
// Success 恒为 false，Reason 为经过脱敏、堆栈剥离与长度截断的失败原因摘要（严禁暴露凭据、私有链接或原始堆栈）。
type TransferFailedEventData struct {
	TransferID   int64  `json:"transfer_id,omitempty"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Mode         string `json:"mode,omitempty"`
	SrcPath      string `json:"src_path,omitempty"`
	DestPath     string `json:"dest_path,omitempty"`
	DestStorage  string `json:"dest_storage,omitempty"`
	CloudPath    string `json:"cloud_path,omitempty"`
	StrmPath     string `json:"strm_path,omitempty"`
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	Episode      *int   `json:"episode,omitempty"`
	Episodes     []int  `json:"episodes,omitempty"`
	Success      bool   `json:"success"`
	Reason       string `json:"reason,omitempty"`
}

// SubscribeMatchedEventData 是 subscribe.matched 事件的标准脱敏载荷 DTO。
type SubscribeMatchedEventData struct {
	SubscribeID  int64  `json:"subscribe_id"`
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	// Season 为有效季号（语义与 SubscribeItem.Season 一致：电影为 nil，剧集显式 S00 为 &0，默认季为 &1，常规季为 &N）。
	Season       *int   `json:"season,omitempty"`
	TorrentTitle string `json:"torrent_title,omitempty"`
	Site         string `json:"site,omitempty"`
}

// DownloadAddedEventData 是 download.added 事件的标准脱敏载荷 DTO。
// 仅透传任务标识、脱敏站点展示名与宿主内存/事件已有媒体元数据，严禁暴露私有页面链接、种子描述、用户名、Cookie 或 Passkey 等凭据。
//
// GenreIDs 采用三态 JSON 语义（保持 []int 零破坏兼容）：
//   - nil：题材未知或上游未提供，序列化省略 "genre_ids" 键；
//   - 非 nil 空切片（[]int{}）：上游已明确判定无题材，显式输出 "genre_ids":[]；
//   - 非空切片：已知正整数题材 ID 列表，输出 "genre_ids":[...]。
type DownloadAddedEventData struct {
	DownloadHash     string `json:"download_hash"`
	Downloader       string `json:"downloader,omitempty"`
	SiteName         string `json:"site_name,omitempty"`
	Title            string `json:"title,omitempty"`
	TitleIsFallback  bool   `json:"title_is_fallback,omitempty"`
	TitleYear        string `json:"title_year,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	GenreIDs         []int  `json:"genre_ids,omitempty"`
	MediaSource      string `json:"media_source,omitempty"`
	MediaID          string `json:"media_id,omitempty"`
	TorrentTitle     string `json:"torrent_title,omitempty"`
	SeasonEpisode    string `json:"season_episode,omitempty"`
	DownloadEpisodes string `json:"download_episodes,omitempty"`
	TMDBID           int    `json:"tmdbid,omitempty"`
	SavePath         string `json:"save_path,omitempty"`
	Size             int64  `json:"size,omitempty"`
	SubscribeID      int64  `json:"subscribe_id,omitempty"`
}

// MarshalJSON 保留 GenreIDs 三态语义：nil 省略键，非 nil 空切片显式输出 "genre_ids":[]，其余字段维持原有 omitempty 行为。
func (d DownloadAddedEventData) MarshalJSON() ([]byte, error) {
	type alias DownloadAddedEventData
	if d.GenreIDs != nil && len(d.GenreIDs) == 0 {
		return json.Marshal(struct {
			alias
			GenreIDs []int `json:"genre_ids"`
		}{
			alias:    alias(d),
			GenreIDs: []int{},
		})
	}
	return json.Marshal(alias(d))
}

// MediaScrapedItem 表示 media.scraped 事件中受影响媒体的脱敏身份摘要（零本地路径、零凭据）。
type MediaScrapedItem struct {
	MediaSource string `json:"media_source,omitempty"`
	MediaID     string `json:"media_id,omitempty"`
	TMDBID      int    `json:"tmdb_id,omitempty"`
	Title       string `json:"title,omitempty"`
	Year        string `json:"year,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
}

// MediaScrapedEventData 是 media.scraped 事件的标准脱敏载荷 DTO。
type MediaScrapedEventData struct {
	TargetPath     string             `json:"target_path"`
	Title          string             `json:"title,omitempty"`
	Year           string             `json:"year,omitempty"`
	MediaType      string             `json:"media_type,omitempty"`
	TMDBID         int                `json:"tmdb_id,omitempty"`
	MediaSource    string             `json:"media_source,omitempty"`
	MediaID        string             `json:"media_id,omitempty"`
	Season         *int               `json:"season,omitempty"`
	Episode        *int               `json:"episode,omitempty"`
	GeneratedFiles []string           `json:"generated_files,omitempty"`
	Items          []MediaScrapedItem `json:"items,omitempty"`
}

// NoticeMessageButton 是 notice.message 事件中透传的安全只读按钮摘要（仅保留展示文案、安全 http(s) 外链与白名单语义样式，绝不包含 callback_data 等内部交互凭据）。
type NoticeMessageButton struct {
	Text  string `json:"text"`
	URL   string `json:"url,omitempty"`
	Style string `json:"style,omitempty"`
}

// NoticeMessageEventData 是 notice.message 通知广播事件的标准脱敏载荷 DTO（供微信消息转发等插件消费）。
type NoticeMessageEventData struct {
	Channel    string                  `json:"channel,omitempty"`
	MType      string                  `json:"mtype,omitempty"`
	NoticeType string                  `json:"notice_type,omitempty"`
	Title      string                  `json:"title,omitempty"`
	Text       string                  `json:"text,omitempty"`
	Content    *NotificationContent    `json:"content,omitempty"`
	Image      string                  `json:"image,omitempty"`
	Link       string                  `json:"link,omitempty"`
	UserID     string                  `json:"userid,omitempty"`
	Username   string                  `json:"username,omitempty"`
	Buttons    [][]NoticeMessageButton `json:"buttons,omitempty"`
}

// SubscribeLifecycleEventData 是 subscribe.added / subscribe.modified / subscribe.complete / subscribe.deleted 事件的标准脱敏载荷 DTO。
type SubscribeLifecycleEventData struct {
	SubscribeID         int64    `json:"subscribe_id"`
	Name                string   `json:"name,omitempty"`
	Year                string   `json:"year,omitempty"`
	Type                string   `json:"type,omitempty"`
	Keyword             string   `json:"keyword,omitempty"`
	TMDBID              int      `json:"tmdbid,omitempty"`
	DoubanID            string   `json:"doubanid,omitempty"`
	BangumiID           int      `json:"bangumiid,omitempty"`
	IMDBID              string   `json:"imdbid,omitempty"`
	MediaSource         string   `json:"media_source,omitempty"`
	MediaID             string   `json:"media_id,omitempty"`
	// Season 为与 SubscribeItem.Season 一致的有效季号（电影或最小未知类型载荷为 nil，剧集显式 S00 为 &0，默认季为 &1，常规季为 &N）。
	Season              *int     `json:"season,omitempty"`
	EpisodeGroup        string   `json:"episode_group,omitempty"`
	Poster              string   `json:"poster,omitempty"`
	State               string   `json:"state,omitempty"`
	TotalEpisode        *int     `json:"total_episode,omitempty"`
	StartEpisode        *int     `json:"start_episode,omitempty"`
	LackEpisode         *int     `json:"lack_episode,omitempty"`
	ManualTotalEpisode  bool     `json:"manual_total_episode,omitempty"`
	Sites               []int64  `json:"sites,omitempty"`
	SavePath            string   `json:"save_path,omitempty"`
	Downloader          string   `json:"downloader,omitempty"`
	TargetStorage       string   `json:"target_storage,omitempty"`
	Filter              string   `json:"filter,omitempty"`
	FilterGroups        []string `json:"filter_groups,omitempty"`
	Include             string   `json:"include,omitempty"`
	Exclude             string   `json:"exclude,omitempty"`
	Quality             string   `json:"quality,omitempty"`
	Resolution          string   `json:"resolution,omitempty"`
	Effect              string   `json:"effect,omitempty"`
	ReleaseGroup        string   `json:"release_group,omitempty"`
	EpisodeOffset       string   `json:"episode_offset,omitempty"`
	CustomWords         string   `json:"custom_words,omitempty"`
	UpgradeMinDelta     int      `json:"upgrade_min_delta,omitempty"`
	SearchIMDBID        bool     `json:"search_imdbid,omitempty"`
	SkipLibraryCheck    bool     `json:"skip_library_check,omitempty"`
	BestVersion            bool     `json:"best_version,omitempty"`
	BestVersionFull        bool     `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays *int     `json:"best_version_timeout_days,omitempty"`
	ArchiveReason          string   `json:"archive_reason,omitempty"`
	HoldForBestVersion     bool     `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade bool     `json:"replace_old_on_upgrade,omitempty"`
	MediaCategory       string   `json:"media_category,omitempty"`
	IncludeVariants     bool     `json:"include_variants,omitempty"`
	IncludeVariantTypes []string `json:"include_variant_types,omitempty"`
	VersionMode         string   `json:"version_mode,omitempty"`
	Username            string   `json:"username,omitempty"`
	Source              string   `json:"source,omitempty"`
	Date                string   `json:"date,omitempty"`
	LastUpdate          string   `json:"last_update,omitempty"`
}

// PluginActionEventData 是 plugin.action 插件远程命令事件的标准脱敏载荷 DTO。
// 由宿主在完成聊天鉴权与命令路由后精准投递给注册该命令的目标插件，绝不包含 Bot Token / Secret 等敏感凭据。
type PluginActionEventData struct {
	PluginID string         `json:"plugin_id"`
	Command  string         `json:"command"`
	Action   string         `json:"action,omitempty"`
	Args     string         `json:"args,omitempty"`
	RawText  string         `json:"raw_text,omitempty"`
	Channel  string         `json:"channel,omitempty"`
	UserID   string         `json:"userid,omitempty"`
	Username string         `json:"username,omitempty"`
	ChatID   string         `json:"chat_id,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

// DownloadFileDeletedEventData 是 download.file_deleted 事件的标准脱敏载荷 DTO。
type DownloadFileDeletedEventData struct {
	DownloadHash      string `json:"download_hash,omitempty"`
	Hash              string `json:"hash,omitempty"`
	Downloader        string `json:"downloader,omitempty"`
	Storage           string `json:"storage,omitempty"`
	Src               string `json:"src,omitempty"`
	Dest              string `json:"dest,omitempty"`
	FilePath          string `json:"file_path,omitempty"`
	MediaType         string `json:"media_type,omitempty"`
	Reason            string `json:"reason,omitempty"`
	TransferID        int64  `json:"transfer_id,omitempty"`
	DownloadHistoryID int64  `json:"download_history_id,omitempty"`
	TorrentsDeleted   int    `json:"torrents_deleted,omitempty"`
	RemovedFiles      int64  `json:"removed_files,omitempty"`
}

// SiteUserDataRefreshedEventData 是 site.userdata.refreshed 事件的标准脱敏载荷 DTO。
// 仅包含刷新范围、受管站点数字 ID、脱敏计数、触发源枚举与 RFC3339 时间戳；
// 严禁包含站点域名、URL、Cookie、Passkey、API Key 或原始错误文本。
// 订阅该事件需同时在 manifest 中声明并获授 site:userdata:read 权限（Fail-Closed）。
type SiteUserDataRefreshedEventData struct {
	Scope          string  `json:"scope"`                 // "all" | "site" | "sites"
	SiteID         int64   `json:"site_id,omitempty"`     // 单站刷新时的受管站点 ID
	SiteIDs        []int64 `json:"site_ids,omitempty"`    // 多站或全量刷新涉及的受管站点 ID 列表（升序去重）
	SucceededCount int     `json:"succeeded_count"`       // 本次刷新成功站点数
	FailedCount    int     `json:"failed_count"`          // 本次刷新失败站点数
	Trigger        string  `json:"trigger"`               // "scheduler" | "manual" | "plugin"
	RefreshedAt    string  `json:"refreshed_at"`          // RFC3339 时间戳
}
