package pluginsdk

import "strings"

// DownloaderTorrent 表示 GET /host/v1/downloaders 快照中的单条非敏感种子运行态视图。
//
// BEP-52 Hybrid / v2 对账说明：
//   - Hash 始终表示该下载器实例的主索引 hash（例如 qBittorrent 5.x 对 BEP-52 Hybrid 种子
//     以 40 位 v2 截断 hash 作为主索引，而 Transmission / rTorrent 以 40 位 v1 hash 为主索引）。
//   - InfoHashV1 与 InfoHashV2 为可选完整身份投影（仅在下载器返回非空值时输出，旧宿主或纯 v1 驱动可能省略）。
//   - 跨下载器去重、预检或状态对账时，应通过 HashCandidates / MatchesHash / MatchesTorrent 比对完整身份；
//     向宿主发起 DeleteTorrent / ControlTorrents / SetTorrentTags / TransferTorrent 时仍优先传主索引 Hash。
type DownloaderTorrent struct {
	Hash         string   `json:"hash"`
	InfoHashV1   string   `json:"infohash_v1,omitempty"`
	InfoHashV2   string   `json:"infohash_v2,omitempty"`
	Name             string   `json:"name,omitempty"`
	Size             int64    `json:"size,omitempty"`
	TotalSize        int64    `json:"total_size,omitempty"`
	SelectedSize     *int64   `json:"selected_size,omitempty"`
	HasUnwantedFiles *bool    `json:"has_unwanted_files,omitempty"`
	AllFilesComplete *bool    `json:"all_files_complete,omitempty"`
	Progress         float64  `json:"progress,omitempty"`
	Ratio        float64  `json:"ratio,omitempty"`
	State        string   `json:"state,omitempty"`
	RawState     string   `json:"raw_state,omitempty"`
	Completed    bool     `json:"completed,omitempty"`
	QueueWaiting bool     `json:"queue_waiting,omitempty"`
	SavePath     string   `json:"save_path,omitempty"`
	ContentPath  string   `json:"content_path,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	Category     string   `json:"category,omitempty"`
	AddedOn      int64    `json:"added_on,omitempty"`
	CompletionOn int64    `json:"completion_on,omitempty"`
	SeedingTime  int64    `json:"seeding_time,omitempty"`
	UpSpeed      int64    `json:"upspeed,omitempty"`
	DlSpeed      int64    `json:"dlspeed,omitempty"`
	Uploaded     int64    `json:"uploaded,omitempty"`
	Downloaded   int64    `json:"downloaded,omitempty"`
	LastActivity int64    `json:"last_activity,omitempty"`
	Tracker      string   `json:"tracker,omitempty"`
	Trackers     []string `json:"trackers,omitempty"` // 已脱敏去重保序仅保留 scheme://host[:port]（TR/rTorrent 及 qB >= 5.1 返回全量，旧版 qB 回退单条 info.tracker）
	TrackerMsg   string   `json:"tracker_msg,omitempty"`
	ErrorString  string   `json:"error_string,omitempty"`
}

func normalizeTorrentHash(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func isLowerHexHash(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// expandSingleHashCandidates 与宿主 internal/downloader.TorrentHashCandidates 保持一致：
// 规范化为小写去空白，过滤空串/"all"/含 "|" 的复合哨兵，并在 64 位 SHA-256 hex 时追加前 40 位截断形式。
func expandSingleHashCandidates(raw string) []string {
	nh := normalizeTorrentHash(raw)
	if nh == "" || nh == "all" || strings.Contains(nh, "|") {
		return nil
	}
	if len(nh) == 64 && isLowerHexHash(nh) {
		return []string{nh, nh[:40]}
	}
	return []string{nh}
}

// HashCandidates 按与宿主驱动一致的规则提取该种子的全部规范化去重 InfoHash 候选。
// 覆盖 Hash、InfoHashV1、InfoHashV2 以及 64 位 SHA-256 v2 InfoHash 的前 40 位截断形式（忽略大小写与首尾空白）。
func (t DownloaderTorrent) HashCandidates() []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, raw := range []string{t.Hash, t.InfoHashV1, t.InfoHashV2} {
		for _, cand := range expandSingleHashCandidates(raw) {
			if _, ok := seen[cand]; ok {
				continue
			}
			seen[cand] = struct{}{}
			out = append(out, cand)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MatchesHash 判断该种子是否命中给定 InfoHash（兼容 v1、BEP-52 Hybrid v1+v2 与纯 v2 64 位/40 位截断索引，
// 忽略大小写与首尾空白）。
func (t DownloaderTorrent) MatchesHash(target string) bool {
	targetCands := expandSingleHashCandidates(target)
	if len(targetCands) == 0 {
		return false
	}
	itemCands := t.HashCandidates()
	if len(itemCands) == 0 {
		return false
	}
	for _, tc := range targetCands {
		for _, ic := range itemCands {
			if tc == ic {
				return true
			}
		}
	}
	return false
}

// MatchesTorrent 判断两条下载器快照种子是否表示同一内容（任一规范化候选重合即命中）。
// 适用于跨下载器对账（例如 qBittorrent 5.x Hybrid 源与 Transmission / rTorrent v1 目标比对）。
func (t DownloaderTorrent) MatchesTorrent(other DownloaderTorrent) bool {
	selfCands := t.HashCandidates()
	if len(selfCands) == 0 {
		return false
	}
	otherCands := other.HashCandidates()
	if len(otherCands) == 0 {
		return false
	}
	for _, sc := range selfCands {
		for _, oc := range otherCands {
			if sc == oc {
				return true
			}
		}
	}
	return false
}

func torrentFromSnapshotMap(row map[string]any) DownloaderTorrent {
	if len(row) == 0 {
		return DownloaderTorrent{}
	}
	strField := func(key string) string {
		if v, ok := row[key].(string); ok {
			return v
		}
		return ""
	}
	return DownloaderTorrent{
		Hash:       strField("hash"),
		InfoHashV1: strField("infohash_v1"),
		InfoHashV2: strField("infohash_v2"),
	}
}

// TorrentMapHashCandidates 直接从 DownloaderSnapshot.Torrents 的单条字典中提取规范化去重 InfoHash 候选。
func TorrentMapHashCandidates(row map[string]any) []string {
	return torrentFromSnapshotMap(row).HashCandidates()
}

// TorrentMapMatchesHash 判断 DownloaderSnapshot.Torrents 中的单条字典是否命中给定 InfoHash
// （兼容 BEP-52 Hybrid v1/v2 与 64->40 截断）。
func TorrentMapMatchesHash(row map[string]any, target string) bool {
	return torrentFromSnapshotMap(row).MatchesHash(target)
}
