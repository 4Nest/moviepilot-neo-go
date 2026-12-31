package downloader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/textproto"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	qbTagsCacheTTL            = 60 * time.Second
	defaultQBMaxResponseBytes = int64(16 << 20)
	defaultQBTorrentsPageSize = 500
	defaultQBTorrentsMaxPages = 2000
	qbMaindataTooLargeBackoff = 5 * time.Minute
	qbSyncCacheIdleTTL        = 10 * time.Minute
	maxQBSyncChangelogEntries = 512
	maxQBSyncChangelogHashes  = 20000
	defaultQBSyncChangesLimit       = 500
	maxQBSyncChangesLimit           = 2000
	maxQBEffectiveTotalCacheEntries = 10000
	qbEffectiveTotalFetchWorkers    = 4
	qbEffectiveTotalFetchBudget     = 64
)

var (
	// qbMaxResponseBytes 控制单次 qB HTTP 响应读取上限（默认 16 MiB，包内原子变量便于单测快速覆写边界）。
	qbMaxResponseBytes atomic.Int64
	// qbTorrentsPageSize 控制 /api/v2/torrents/info 有界分页单页条数（默认 500，包内原子变量便于单测覆写）。
	qbTorrentsPageSize atomic.Int64
)

func init() {
	qbMaxResponseBytes.Store(defaultQBMaxResponseBytes)
	qbTorrentsPageSize.Store(defaultQBTorrentsPageSize)
}

func maxQBResponseBytes() int64 {
	if v := qbMaxResponseBytes.Load(); v > 0 {
		return v
	}
	return defaultQBMaxResponseBytes
}

func effectiveQBTorrentsPageSize() int {
	if v := qbTorrentsPageSize.Load(); v > 0 {
		return int(v)
	}
	return defaultQBTorrentsPageSize
}

// qbURLConfirmIntervals 控制通过远程 URL 异步添加种子后短轮询确认任务创建的间隔序列（总计约 3s，包内变量便于单测加速）。
var qbURLConfirmIntervals = []time.Duration{
	150 * time.Millisecond,
	300 * time.Millisecond,
	500 * time.Millisecond,
	800 * time.Millisecond,
	1200 * time.Millisecond,
}

type qbControlStyle uint8

const (
	qbControlStyleUnknown qbControlStyle = iota
	qbControlStyleV5                     // qB 5.x: /api/v2/torrents/start & /stop
	qbControlStyleV4                     // qB 4.x: /api/v2/torrents/resume & /pause
	qbControlStyleLegacy                 // 旧版 qB: /command/resume & /command/pause
)

type qbSyncChangeEntry struct {
	seq     int64
	removed []string
	updated []string
}

type qbEffectiveTotalEntry struct {
	rawTotalSize   int64
	effectiveTotal int64
}

// QBittorrentClient 实现兼容 qBittorrent 4.x / 5.x / 旧版 Web API 的原生 Go 驱动。
type QBittorrentClient struct {
	cfg     InstanceConfig
	baseURL string

	// sessionMu 仅保护 CookieJar 会话初始化与登录/重登协调，绝不在普通 HTTP 业务往返期间持有。
	sessionMu  sync.Mutex
	client     *http.Client
	transport  http.RoundTripper
	loggedIn   bool
	loginEpoch uint64

	// stateMu 仅保护内存中的短期缓存与 API 风格探测结果（微秒级临界区，永不跨网络持锁）。
	stateMu                     sync.RWMutex
	freeSpaceCached             int64
	freeSpaceKnown              bool
	freeSpaceCachedAt           time.Time
	maindataRid                 int64
	maindataEpoch               uint64
	maindataTorrentsUnsupported bool
	maindataTooLargeUntil       time.Time
	syncTorrents                map[string]qbRawTorrent
	syncTorrentsInitialized     bool
	syncTorrentsUpdatedAt       time.Time
	syncChangeSeq               int64
	syncFullResetSeq            int64
	syncChangelog               []qbSyncChangeEntry
	syncChangelogHashes         int
	tagsCached                 []string
	tagsKnown                  bool
	tagsCachedAt               time.Time
	startStyle                 qbControlStyle
	stopStyle                  qbControlStyle
	includeTrackersUnsupported bool
	effectiveTotalCache        map[string]qbEffectiveTotalEntry

	// freeSpaceMu 串行化同会话的 /api/v2/sync/maindata 同步请求，保证 rid 单调推进且绝不阻塞分页回退。
	freeSpaceMu sync.Mutex
}

// NewQBittorrentClient 构造 qBittorrent 驱动实例。
func NewQBittorrentClient(cfg InstanceConfig, httpClient *http.Client) (*QBittorrentClient, error) {
	baseURL, err := resolveBaseURL(cfg, "")
	if err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	var transport http.RoundTripper
	if httpClient != nil {
		transport = httpClient.Transport
	}
	return &QBittorrentClient{
		cfg:       cfg,
		baseURL:   baseURL,
		transport: transport,
	}, nil
}

func (q *QBittorrentClient) Name() string { return q.cfg.Name }
func (q *QBittorrentClient) Type() string { return TypeQBittorrent }

type qbResponse struct {
	statusCode int
	body       []byte
	epoch      uint64
}

func (r qbResponse) text() string {
	return strings.TrimSpace(string(r.body))
}

func isQBLoginSuccess(statusCode int, bodyText string) bool {
	if statusCode == http.StatusNoContent {
		return true
	}
	if statusCode >= 200 && statusCode < 300 {
		lower := strings.ToLower(strings.TrimSpace(bodyText))
		return strings.HasPrefix(lower, "ok") || lower == ""
	}
	return false
}

func (q *QBittorrentClient) useAPIKey() bool {
	return strings.TrimSpace(q.cfg.APIKey) != ""
}

func (q *QBittorrentClient) hasCredentials() bool {
	return strings.TrimSpace(q.cfg.Username) != "" || strings.TrimSpace(q.cfg.Password) != ""
}

func (q *QBittorrentClient) ensureSession(ctx context.Context, failedEpoch uint64) (*http.Client, uint64, error) {
	q.sessionMu.Lock()
	defer q.sessionMu.Unlock()

	if q.client == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, 0, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("初始化 CookieJar 失败: %v", err)}
		}
		q.client = &http.Client{
			Jar:       jar,
			Timeout:   q.cfg.Timeout,
			Transport: q.transport,
		}
		q.loggedIn = false
	}
	// API Key 认证模式（qBittorrent 5.x 原生 Authorization: Bearer）：绝不调用 /api/v2/auth/login，避免 403 时误触发 IP 封禁
	if q.useAPIKey() {
		q.loggedIn = true
		if q.loginEpoch == 0 {
			q.loginEpoch = 1
		}
		return q.client, q.loginEpoch, nil
	}
	// 未配置账密时（如本地白名单免认证）直接放行
	if !q.hasCredentials() {
		q.loggedIn = true
		if q.loginEpoch == 0 {
			q.loginEpoch = 1
		}
		return q.client, q.loginEpoch, nil
	}
	if q.loggedIn && (failedEpoch == 0 || q.loginEpoch != failedEpoch) {
		return q.client, q.loginEpoch, nil
	}

	form := url.Values{}
	form.Set("username", q.cfg.Username)
	form.Set("password", q.cfg.Password)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, &DriverError{Driver: TypeQBittorrent, Message: "构造登录请求失败"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", q.baseURL+"/")

	resp, err := q.client.Do(req)
	if err != nil {
		q.loggedIn = false
		return nil, 0, &DriverError{Driver: TypeQBittorrent, Message: "qBittorrent 连接失败"}
	}
	defer resp.Body.Close()

	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	bodyText := strings.TrimSpace(string(rawBody))
	if !isQBLoginSuccess(resp.StatusCode, bodyText) {
		q.loggedIn = false
		detail := bodyText
		if detail == "" {
			detail = strconv.Itoa(resp.StatusCode)
		}
		return nil, 0, &DriverError{
			Driver:     TypeQBittorrent,
			Message:    "qBittorrent 登录失败: " + detail,
			StatusCode: resp.StatusCode,
		}
	}
	q.loggedIn = true
	q.loginEpoch++
	q.stateMu.Lock()
	q.maindataRid = 0
	q.maindataEpoch = q.loginEpoch
	q.syncTorrents = nil
	q.syncTorrentsInitialized = false
	q.syncTorrentsUpdatedAt = time.Time{}
	q.markSyncFullResetLocked()
	q.stateMu.Unlock()
	return q.client, q.loginEpoch, nil
}

func (q *QBittorrentClient) requestUnlocked(
	ctx context.Context,
	method, reqPath string,
	queryParams url.Values,
	contentType string,
	bodyBytes []byte,
) (qbResponse, error) {
	didRelogin := false
	var failedEpoch uint64
	for {
		client, epoch, err := q.ensureSession(ctx, failedEpoch)
		if err != nil {
			return qbResponse{}, err
		}

		fullURL := q.baseURL + "/" + strings.TrimLeft(reqPath, "/")
		if len(queryParams) > 0 {
			u, uerr := url.Parse(fullURL)
			if uerr != nil {
				return qbResponse{}, &DriverError{Driver: TypeQBittorrent, Message: "非法请求路径: " + reqPath}
			}
			qv := u.Query()
			for k, vals := range queryParams {
				for _, v := range vals {
					qv.Add(k, v)
				}
			}
			u.RawQuery = qv.Encode()
			fullURL = u.String()
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), fullURL, bodyReader)
		if err != nil {
			return qbResponse{}, &DriverError{Driver: TypeQBittorrent, Message: "构造请求失败"}
		}
		req.Header.Set("Referer", q.baseURL+"/")
		if q.useAPIKey() {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(q.cfg.APIKey))
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}

		resp, err := client.Do(req)
		if err != nil {
			return qbResponse{}, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("请求失败: %v", err), Cause: err}
		}
		maxBytes := maxQBResponseBytes()
		rawBody, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		_ = resp.Body.Close()
		if rerr != nil {
			return qbResponse{}, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("读取响应失败: %v", rerr), Cause: rerr}
		}
		exceeded := int64(len(rawBody)) > maxBytes
		if exceeded && resp.StatusCode < 400 {
			return qbResponse{}, &DriverError{
				Driver:     TypeQBittorrent,
				Message:    fmt.Sprintf("响应超过大小上限 (%d bytes)", maxBytes),
				StatusCode: resp.StatusCode,
				Cause:      ErrResponseTooLarge,
			}
		}
		if exceeded {
			const maxErrPreview = 4096
			if len(rawBody) > maxErrPreview {
				rawBody = rawBody[:maxErrPreview]
			}
		}

		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized) && !didRelogin && !q.useAPIKey() && q.hasCredentials() {
			didRelogin = true
			failedEpoch = epoch
			if reqPath == "/api/v2/sync/maindata" && len(queryParams) > 0 {
				cloned := make(url.Values, len(queryParams))
				for k, v := range queryParams {
					cloned[k] = append([]string(nil), v...)
				}
				cloned.Set("rid", "0")
				queryParams = cloned
			}
			continue
		}
		if resp.StatusCode >= 400 {
			return qbResponse{}, &DriverError{
				Driver:     TypeQBittorrent,
				Message:    strings.TrimSpace(fmt.Sprintf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(rawBody)))),
				StatusCode: resp.StatusCode,
			}
		}
		return qbResponse{statusCode: resp.StatusCode, body: rawBody, epoch: epoch}, nil
	}
}

type qbAttempt struct {
	method string
	path   string
	params url.Values
	form   url.Values
	style  qbControlStyle
}

func reorderAttemptsByStyle(attempts []qbAttempt, preferred qbControlStyle) []qbAttempt {
	if preferred == qbControlStyleUnknown || len(attempts) <= 1 {
		return attempts
	}
	reordered := make([]qbAttempt, 0, len(attempts))
	for _, att := range attempts {
		if att.style == preferred {
			reordered = append(reordered, att)
		}
	}
	if len(reordered) == 0 {
		return attempts
	}
	for _, att := range attempts {
		if att.style != preferred {
			reordered = append(reordered, att)
		}
	}
	return reordered
}

func (q *QBittorrentClient) requestWithFallbackUnlocked(ctx context.Context, attempts []qbAttempt) (qbResponse, qbControlStyle, error) {
	var lastErr *DriverError
	tried := make([]string, 0, len(attempts))

	for _, att := range attempts {
		method := strings.ToUpper(strings.TrimSpace(att.method))
		if method == "" {
			method = http.MethodPost
		}
		p := strings.TrimSpace(att.path)
		if p == "" {
			continue
		}
		tried = append(tried, method+" "+p)

		var contentType string
		var body []byte
		if len(att.form) > 0 {
			contentType = "application/x-www-form-urlencoded"
			body = []byte(att.form.Encode())
		}
		resp, err := q.requestUnlocked(ctx, method, p, att.params, contentType, body)
		if err == nil {
			return resp, att.style, nil
		}
		var dErr *DriverError
		if errors.As(err, &dErr) {
			lastErr = dErr
			if dErr.StatusCode == http.StatusBadRequest || dErr.StatusCode == http.StatusNotFound || dErr.StatusCode == http.StatusMethodNotAllowed {
				continue
			}
			return qbResponse{}, qbControlStyleUnknown, dErr
		}
		return qbResponse{}, qbControlStyleUnknown, err
	}
	if lastErr != nil {
		return qbResponse{}, qbControlStyleUnknown, &DriverError{
			Driver:     TypeQBittorrent,
			Message:    fmt.Sprintf("%s（已尝试: %s）", lastErr.Message, strings.Join(tried, " -> ")),
			StatusCode: lastErr.StatusCode,
		}
	}
	return qbResponse{}, qbControlStyleUnknown, &DriverError{Driver: TypeQBittorrent, Message: "无可用请求端点"}
}

// Ping 返回 qBittorrent 版本号。
func (q *QBittorrentClient) Ping(ctx context.Context) (string, error) {
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/app/version", nil, "", nil)
	if err != nil {
		return "", err
	}
	return resp.text(), nil
}

type qbRawTracker struct {
	URL string `json:"url"`
	Msg string `json:"msg"`
}

type qbRawTorrent struct {
	Hash          string         `json:"hash"`
	InfohashV1    string         `json:"infohash_v1"`
	InfohashV2    string         `json:"infohash_v2"`
	Name          string         `json:"name"`
	Size          int64          `json:"size"`
	TotalSize     int64          `json:"total_size"`
	AmountLeft    int64          `json:"amount_left"`
	Completed     int64          `json:"completed"`
	Progress      float64        `json:"progress"`
	State         string         `json:"state"`
	SavePath      string         `json:"save_path"`
	ContentPath   string         `json:"content_path"`
	Category      string         `json:"category"`
	Tags          string         `json:"tags"`
	Ratio         float64        `json:"ratio"`
	Uploaded      int64          `json:"uploaded"`
	Downloaded    int64          `json:"downloaded"`
	Dlspeed       int64          `json:"dlspeed"`
	Upspeed       int64          `json:"upspeed"`
	AddedOn       int64          `json:"added_on"`
	CompletionOn  int64          `json:"completion_on"`
	SeedingTime   int64          `json:"seeding_time"`
	LastActivity  int64          `json:"last_activity"`
	Tracker       string         `json:"tracker"`
	Trackers      []qbRawTracker `json:"trackers,omitempty"`
	NumSeeds      int            `json:"num_seeds"`
	NumComplete   int            `json:"num_complete"`
	NumLeechs     int            `json:"num_leechs"`
	NumIncomplete int            `json:"num_incomplete"`
}

func isQBPseudoTrackerURL(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "** [")
}

// extractQBItemTrackers 解析 qBittorrent 种子对象中的 tracker 与（qB >= 5.1 includeTrackers=true 返回的）trackers 列表：
// 过滤内置伪条目（** [DHT] / [PeX] / [LSD]），保序去重且确保不丢失 raw.Tracker；
// 当服务端未返回 trackers 字段（旧版 qB < 5.1）时平稳回退为单条 raw.Tracker。
func extractQBItemTrackers(r qbRawTorrent) (tracker string, trackers []string, trackerMsg string, detailsLoaded bool) {
	tracker = strings.TrimSpace(r.Tracker)
	detailsLoaded = r.Trackers != nil

	seenURL := make(map[string]struct{}, len(r.Trackers)+1)
	var msgs []string
	seenMsg := make(map[string]struct{})
	for _, tr := range r.Trackers {
		u := strings.TrimSpace(tr.URL)
		if isQBPseudoTrackerURL(u) {
			continue
		}
		if u != "" {
			if _, dup := seenURL[u]; !dup {
				seenURL[u] = struct{}{}
				trackers = append(trackers, u)
			}
		}
		if msg := strings.TrimSpace(tr.Msg); msg != "" {
			if _, dup := seenMsg[msg]; !dup {
				seenMsg[msg] = struct{}{}
				msgs = append(msgs, msg)
			}
		}
	}
	if tracker != "" && !isQBPseudoTrackerURL(tracker) {
		if _, dup := seenURL[tracker]; !dup {
			seenURL[tracker] = struct{}{}
			trackers = append(trackers, tracker)
		}
	}
	if len(msgs) > 0 {
		trackerMsg = strings.Join(msgs, " | ")
	}
	return tracker, trackers, trackerMsg, detailsLoaded
}

func isQBPausedState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	return strings.HasPrefix(s, "paused") || strings.HasPrefix(s, "stopped")
}

func isQBSeedingState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	if isQBPausedState(s) {
		return false
	}
	switch s {
	case "uploading", "stalledup", "queuedup", "forcedup", "checkingup":
		return true
	default:
		return false
	}
}

func isQBStalledState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	return s == "stalleddl" || s == "metadl" || s == "missingfiles" || s == "error"
}

// resolveQBContentPath 在 qB 4.3.0/4.3.1 等老版本缺失 content_path 时，安全回退为 save_path + name（兼容 POSIX 与 Windows 路径）。
func resolveQBContentPath(contentPath, savePath, name string) string {
	if cp := strings.TrimSpace(contentPath); cp != "" {
		return cp
	}
	sp := strings.TrimSpace(savePath)
	n := strings.TrimSpace(name)
	if sp == "" || n == "" {
		return ""
	}
	if strings.Contains(sp, "\\") && !strings.Contains(sp, "/") {
		return strings.TrimRight(sp, "\\") + "\\" + strings.TrimLeft(n, "\\/")
	}
	return path.Join(strings.ReplaceAll(sp, "\\", "/"), strings.ReplaceAll(n, "\\", "/"))
}

func (q *QBittorrentClient) lookupEffectiveTotal(normHash string, rawTotalSize int64) (int64, bool) {
	if normHash == "" || rawTotalSize <= 0 {
		return 0, false
	}
	q.stateMu.RLock()
	entry, ok := q.effectiveTotalCache[normHash]
	q.stateMu.RUnlock()
	if !ok || entry.rawTotalSize != rawTotalSize || entry.effectiveTotal <= 0 || entry.effectiveTotal > rawTotalSize {
		return 0, false
	}
	return entry.effectiveTotal, true
}

func (q *QBittorrentClient) storeEffectiveTotal(normHash string, rawTotalSize, effectiveTotal int64) {
	if normHash == "" || rawTotalSize <= 0 || effectiveTotal <= 0 || effectiveTotal > rawTotalSize {
		return
	}
	q.stateMu.Lock()
	defer q.stateMu.Unlock()
	if q.effectiveTotalCache == nil {
		q.effectiveTotalCache = make(map[string]qbEffectiveTotalEntry)
	}
	if _, exists := q.effectiveTotalCache[normHash]; !exists && len(q.effectiveTotalCache) >= maxQBEffectiveTotalCacheEntries {
		for k := range q.effectiveTotalCache {
			delete(q.effectiveTotalCache, k)
			if len(q.effectiveTotalCache) < maxQBEffectiveTotalCacheEntries {
				break
			}
		}
	}
	q.effectiveTotalCache[normHash] = qbEffectiveTotalEntry{
		rawTotalSize:   rawTotalSize,
		effectiveTotal: effectiveTotal,
	}
}

func (q *QBittorrentClient) deleteEffectiveTotalHashes(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	q.stateMu.Lock()
	if len(q.effectiveTotalCache) > 0 {
		for _, h := range hashes {
			if nh := NormalizeHash(h); nh != "" {
				delete(q.effectiveTotalCache, nh)
			}
		}
	}
	q.stateMu.Unlock()
}

func (q *QBittorrentClient) pruneEffectiveTotalCache(activeRows []qbRawTorrent) {
	q.stateMu.Lock()
	defer q.stateMu.Unlock()
	if len(q.effectiveTotalCache) == 0 {
		return
	}
	if len(activeRows) == 0 {
		clear(q.effectiveTotalCache)
		return
	}
	active := make(map[string]struct{}, len(activeRows))
	for _, r := range activeRows {
		if nh := NormalizeHash(r.Hash); nh != "" {
			active[nh] = struct{}{}
		}
	}
	for h := range q.effectiveTotalCache {
		if _, ok := active[h]; !ok {
			delete(q.effectiveTotalCache, h)
		}
	}
}

// applyQBFileSelection 按 qBittorrent 精确语义推导文件选择与整包完成状态：
//   - metadata 未就绪（r.TotalSize <= 0 || r.Size < 0）时保持全部文件选择字段省略（0 / nil）；
//   - r.Size >= r.TotalSize 或 r.Size == 0 时零额外 RPC 确定输出；
//   - 0 < r.Size < r.TotalSize 时优先使用不含 .pad 填充文件的有效总大小 effectiveTotal 判定，
//     未命中且尚未解析时按 Fail-Safe 省略 has_unwanted_files（完成态亦省略 all_files_complete），绝不误报。
func applyQBFileSelection(
	item *TorrentItem,
	r qbRawTorrent,
	effectiveTotal int64,
	hasEffective bool,
	hasUnwantedNonPad bool,
) {
	if r.TotalSize <= 0 || r.Size < 0 {
		item.TotalSize = 0
		item.SelectedSize = nil
		item.HasUnwantedFiles = nil
		item.AllFilesComplete = nil
		return
	}

	sel := r.Size
	item.SelectedSize = &sel

	if r.Size >= r.TotalSize {
		item.TotalSize = r.TotalSize
		unwanted := false
		allDone := r.AmountLeft == 0 && r.Progress >= 1.0
		item.HasUnwantedFiles = &unwanted
		item.AllFilesComplete = &allDone
		return
	}

	if r.Size == 0 {
		item.TotalSize = r.TotalSize
		unwanted := true
		allDone := false
		item.HasUnwantedFiles = &unwanted
		item.AllFilesComplete = &allDone
		return
	}

	if hasEffective && effectiveTotal > 0 && effectiveTotal <= r.TotalSize {
		if r.Size > effectiveTotal && !hasUnwantedNonPad {
			// 极端防御兜底：客户端上报的 size 超过缓存 effectiveTotal 时勿错判为有未勾选文件
			item.TotalSize = r.TotalSize
			unwanted := false
			allDone := r.AmountLeft == 0 && r.Progress >= 1.0
			item.HasUnwantedFiles = &unwanted
			item.AllFilesComplete = &allDone
			return
		}
		item.TotalSize = effectiveTotal
		unwanted := hasUnwantedNonPad || r.Size < effectiveTotal
		allDone := !unwanted && r.AmountLeft == 0 && r.Progress >= 1.0
		item.HasUnwantedFiles = &unwanted
		item.AllFilesComplete = &allDone
		return
	}

	// Fail-Safe：未解析有效总大小前，绝不凭 r.Size < r.TotalSize 盲目断言 has_unwanted_files=true
	item.TotalSize = r.TotalSize
	item.HasUnwantedFiles = nil
	if r.AmountLeft > 0 || r.Progress < 1.0 {
		allDone := false
		item.AllFilesComplete = &allDone
	} else {
		item.AllFilesComplete = nil
	}
}

func (q *QBittorrentClient) rawToItem(r qbRawTorrent) TorrentItem {
	pct := progressRatioToPercent(r.Progress)
	size := r.Size
	if size <= 0 {
		size = r.TotalSize
	}
	normHash := NormalizeHash(r.Hash)
	rawState := strings.TrimSpace(r.State)
	paused := isQBPausedState(rawState)
	completed := pct >= 100 || isQBSeedingState(rawState) || (r.CompletionOn > 0 && r.Progress >= 1.0)
	stalled := !completed && isQBStalledState(rawState)

	normState := rawState
	switch {
	case paused:
		normState = "paused"
	case completed:
		normState = "seeding"
	case stalled:
		normState = "stalled"
	default:
		normState = "downloading"
	}

	tracker, trackers, trackerMsg, trackerDetailsLoaded := extractQBItemTrackers(r)

	item := TorrentItem{
		Downloader:           q.cfg.Name,
		Hash:                 normHash,
		InfoHashV1:           NormalizeHash(r.InfohashV1),
		InfoHashV2:           NormalizeHash(r.InfohashV2),
		Name:                 r.Name,
		Size:                 size,
		Completed:            r.Completed,
		Progress:             pct,
		State:                normState,
		RawState:             rawState,
		SavePath:             r.SavePath,
		ContentPath:          resolveQBContentPath(r.ContentPath, r.SavePath, r.Name),
		Category:             strings.TrimSpace(r.Category),
		Tags:                 NormalizeTags([]string{r.Tags}),
		Ratio:                r.Ratio,
		Uploaded:             max(int64(0), r.Uploaded),
		Downloaded:           max(int64(0), r.Downloaded),
		DownloadSpeed:        max(int64(0), r.Dlspeed),
		UploadSpeed:          max(int64(0), r.Upspeed),
		AddedOn:              r.AddedOn,
		CompletionOn:         r.CompletionOn,
		SeedingTime:          max(int64(0), r.SeedingTime),
		LastActivity:         r.LastActivity,
		Tracker:              tracker,
		Trackers:             trackers,
		TrackerMsg:           trackerMsg,
		TrackerDetailsLoaded: trackerDetailsLoaded,
		NumSeeds:             r.NumSeeds,
		NumComplete:          r.NumComplete,
		NumLeechs:            r.NumLeechs,
		NumIncomplete:        r.NumIncomplete,
		IsCompleted:          completed,
		IsPaused:             paused,
		IsStalled:            stalled,
	}
	var (
		effectiveTotal int64
		hasEffective   bool
	)
	if r.TotalSize > 0 && r.Size > 0 && r.Size < r.TotalSize && normHash != "" {
		effectiveTotal, hasEffective = q.lookupEffectiveTotal(normHash, r.TotalSize)
	}
	applyQBFileSelection(&item, r, effectiveTotal, hasEffective, false)
	return item
}

func (q *QBittorrentClient) invalidateTagsCacheUnlocked() {
	q.stateMu.Lock()
	q.tagsCached = nil
	q.tagsKnown = false
	q.tagsCachedAt = time.Time{}
	q.stateMu.Unlock()
}

func (q *QBittorrentClient) fetchServerTagsUnlocked(ctx context.Context) ([]string, bool) {
	q.stateMu.RLock()
	if q.tagsKnown && time.Since(q.tagsCachedAt) < qbTagsCacheTTL {
		cached := q.tagsCached
		q.stateMu.RUnlock()
		return cached, true
	}
	q.stateMu.RUnlock()

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/tags", nil, "", nil)
	if err != nil {
		return nil, false
	}
	var tags []string
	if err := json.Unmarshal(resp.body, &tags); err != nil {
		return nil, false
	}
	q.stateMu.Lock()
	q.tagsCached = tags
	q.tagsKnown = true
	q.tagsCachedAt = time.Now()
	q.stateMu.Unlock()
	return tags, true
}

func (q *QBittorrentClient) resolveSingleTagParamUnlocked(ctx context.Context, targetTag string) (string, bool) {
	target := strings.TrimSpace(targetTag)
	if target == "" {
		return "", false
	}
	serverTags, ok := q.fetchServerTagsUnlocked(ctx)
	if !ok {
		return "", false
	}
	var matches []string
	seenExact := make(map[string]struct{}, 2)
	for _, st := range serverTags {
		trimmed := strings.TrimSpace(st)
		if trimmed == "" || !strings.EqualFold(trimmed, target) {
			continue
		}
		if _, dup := seenExact[trimmed]; !dup {
			seenExact[trimmed] = struct{}{}
			matches = append(matches, trimmed)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return "", false
}

func qbPageOverlap(pageSize int) int {
	if pageSize <= 1 {
		return 0
	}
	if pageSize <= 4 {
		return 1
	}
	ov := pageSize / 8
	if ov < 1 {
		return 1
	}
	if ov > 32 {
		return 32
	}
	return ov
}

func qbRawTorrentKey(r qbRawTorrent, fallbackIdx int) string {
	if h := NormalizeHash(r.Hash); h != "" {
		return h
	}
	if h := NormalizeHash(r.InfohashV1); h != "" {
		return "v1:" + h
	}
	if h := NormalizeHash(r.InfohashV2); h != "" {
		return "v2:" + h
	}
	return fmt.Sprintf("anon:%d:%s", fallbackIdx, strings.TrimSpace(r.Name))
}

func cloneURLValues(in url.Values) url.Values {
	out := make(url.Values, len(in)+3)
	for k, vals := range in {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

func (q *QBittorrentClient) isIncludeTrackersUnsupported() bool {
	q.stateMu.RLock()
	v := q.includeTrackersUnsupported
	q.stateMu.RUnlock()
	return v
}

func (q *QBittorrentClient) markIncludeTrackersUnsupported() {
	q.stateMu.Lock()
	q.includeTrackersUnsupported = true
	q.stateMu.Unlock()
}

func decodeQBTorrentsPage(body []byte) ([]qbRawTorrent, error) {
	var rows []qbRawTorrent
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, &DriverError{
			Driver:  TypeQBittorrent,
			Message: fmt.Sprintf("解析种子列表失败: %v", err),
			Cause:   ErrResponseDecode,
		}
	}
	return rows, nil
}

func isQBIncludeTrackersFallbackStatus(code int) bool {
	return code == http.StatusBadRequest ||
		code == http.StatusUnprocessableEntity ||
		code == http.StatusNotImplemented
}

func (q *QBittorrentClient) fetchTorrentsPageUnlocked(ctx context.Context, params url.Values) ([]qbRawTorrent, int, error) {
	reqParams := params
	triedIncludeTrackers := false
	if reqParams.Has("includeTrackers") {
		if q.isIncludeTrackersUnsupported() {
			reqParams = cloneURLValues(params)
			reqParams.Del("includeTrackers")
		} else {
			triedIncludeTrackers = true
		}
	}

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/info", reqParams, "", nil)
	if err != nil && triedIncludeTrackers {
		var dErr *DriverError
		if errors.As(err, &dErr) && isQBIncludeTrackersFallbackStatus(dErr.StatusCode) {
			fallback := cloneURLValues(reqParams)
			fallback.Del("includeTrackers")
			if fbResp, fbErr := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/info", fallback, "", nil); fbErr == nil {
				rows, decErr := decodeQBTorrentsPage(fbResp.body)
				if decErr == nil {
					q.markIncludeTrackersUnsupported()
					return rows, len(fbResp.body), nil
				}
				return nil, len(fbResp.body), decErr
			}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	rows, decErr := decodeQBTorrentsPage(resp.body)
	return rows, len(resp.body), decErr
}

// fetchRawTorrentsPagedUnlocked 通过 /api/v2/torrents/info 的有界分页（limit/offset + sort=hash + 重叠窗口）
// 安全拉取全部匹配种子，避免大列表超过单次响应上限时截断，并处理翻页间增删、状态变化与按 hash 去重。
func (q *QBittorrentClient) fetchRawTorrentsPagedUnlocked(ctx context.Context, baseParams url.Values) ([]qbRawTorrent, error) {
	pageSize := effectiveQBTorrentsPageSize()

	// 指定 hashes 列表时：小批量直接单次查，大批量按页分片合并，完全兼容单 hash 模拟服务端
	if rawHashes := strings.TrimSpace(baseParams.Get("hashes")); rawHashes != "" {
		parts := strings.Split(rawHashes, "|")
		if len(parts) <= pageSize {
			rows, _, err := q.fetchTorrentsPageUnlocked(ctx, baseParams)
			if err != nil {
				var dErr *DriverError
				if (baseParams.Has("filter") || baseParams.Has("tag")) && errors.As(err, &dErr) && (dErr.StatusCode == http.StatusBadRequest || dErr.StatusCode == http.StatusNotFound) {
					fallback := cloneURLValues(baseParams)
					fallback.Del("filter")
					fallback.Del("tag")
					rows, _, err = q.fetchTorrentsPageUnlocked(ctx, fallback)
				}
			}
			return rows, err
		}
		ordered := make([]string, 0, len(parts))
		byKey := make(map[string]qbRawTorrent, len(parts))
		anonIdx := 0
		for start := 0; start < len(parts); start += pageSize {
			end := min(start+pageSize, len(parts))
			chunkParams := cloneURLValues(baseParams)
			chunkParams.Set("hashes", strings.Join(parts[start:end], "|"))
			rows, _, err := q.fetchTorrentsPageUnlocked(ctx, chunkParams)
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				anonIdx++
				k := qbRawTorrentKey(r, anonIdx)
				if _, exists := byKey[k]; !exists {
					ordered = append(ordered, k)
				}
				byKey[k] = r
			}
		}
		out := make([]qbRawTorrent, 0, len(ordered))
		for _, k := range ordered {
			out = append(out, byKey[k])
		}
		return out, nil
	}

	activeBase := cloneURLValues(baseParams)
	curPageSize := pageSize
	offset := 0
	probedSingle := false
	ordered := make([]string, 0)
	byKey := make(map[string]qbRawTorrent)
	var prevPageKeys []string
	consecutiveNoNewPages := 0
	anonIdx := 0

	mergeRows := func(rows []qbRawTorrent) (pageKeys []string, newCount int) {
		pageKeys = make([]string, 0, len(rows))
		for _, r := range rows {
			anonIdx++
			k := qbRawTorrentKey(r, anonIdx)
			pageKeys = append(pageKeys, k)
			if _, exists := byKey[k]; !exists {
				ordered = append(ordered, k)
				newCount++
			}
			// 翻页重叠命中同一 hash 时用最新读取的快照覆盖，反映翻页期间的最新状态
			byKey[k] = r
		}
		return pageKeys, newCount
	}

	buildResult := func() []qbRawTorrent {
		out := make([]qbRawTorrent, 0, len(ordered))
		for _, k := range ordered {
			out = append(out, byKey[k])
		}
		return out
	}

	for pageNum := 0; pageNum < defaultQBTorrentsMaxPages; pageNum++ {
		reqParams := cloneURLValues(activeBase)
		if !reqParams.Has("sort") {
			reqParams.Set("sort", "hash")
		}
		reqParams.Set("limit", strconv.Itoa(curPageSize))
		reqParams.Set("offset", strconv.Itoa(offset))

		rows, _, err := q.fetchTorrentsPageUnlocked(ctx, reqParams)
		if err != nil {
			var dErr *DriverError
			// 首页 400/404 兼容回退：优先回退 filter/tag，其次回退不带分页参数（旧版 qB）
			if offset == 0 && errors.As(err, &dErr) && (dErr.StatusCode == http.StatusBadRequest || dErr.StatusCode == http.StatusNotFound) {
				if activeBase.Has("filter") || activeBase.Has("tag") {
					activeBase.Del("filter")
					activeBase.Del("tag")
					reqParams = cloneURLValues(activeBase)
					if !reqParams.Has("sort") {
						reqParams.Set("sort", "hash")
					}
					reqParams.Set("limit", strconv.Itoa(curPageSize))
					reqParams.Set("offset", strconv.Itoa(offset))
					rows, _, err = q.fetchTorrentsPageUnlocked(ctx, reqParams)
				}
				if err != nil && errors.As(err, &dErr) && (dErr.StatusCode == http.StatusBadRequest || dErr.StatusCode == http.StatusNotFound) {
					// 服务端不支持 limit/offset/sort，降级为无分页单次有界读取（仍受响应上限保护）
					plainRows, _, plainErr := q.fetchTorrentsPageUnlocked(ctx, activeBase)
					if plainErr != nil {
						return nil, plainErr
					}
					mergeRows(plainRows)
					return buildResult(), nil
				}
			}

			// 单页响应超限时，自动试探单条大小并自适应收缩 pageSize；若服务端忽略 limit 或单条即超限，显式返回 ErrResponseTooLarge
			if err != nil && errors.Is(err, ErrResponseTooLarge) {
				if curPageSize <= 1 {
					return nil, err
				}
				if !probedSingle {
					probedSingle = true
					probeParams := cloneURLValues(activeBase)
					if !probeParams.Has("sort") {
						probeParams.Set("sort", "hash")
					}
					probeParams.Set("limit", "1")
					probeParams.Set("offset", strconv.Itoa(offset))
					probeRows, probeBytes, probeErr := q.fetchTorrentsPageUnlocked(ctx, probeParams)
					if probeErr != nil {
						return nil, probeErr
					}
					if len(probeRows) > 1 {
						// 服务端忽略了 limit 且此次未超限，已获得全量结果
						mergeRows(probeRows)
						return buildResult(), nil
					}
					if len(probeRows) == 0 {
						return buildResult(), nil
					}
					mergeRows(probeRows)
					maxBytes := maxQBResponseBytes()
					est := int(maxBytes / max(int64(probeBytes)*2, 1))
					nextSize := min(curPageSize/2, max(1, est))
					curPageSize = max(1, nextSize)
					offset++
					prevPageKeys = nil
					continue
				}
				curPageSize = max(1, curPageSize/2)
				continue
			}

			if err != nil {
				return nil, err
			}
		}

		pageKeys, newCount := mergeRows(rows)

		// 服务端返回条数严格大于请求 limit，说明忽略了分页参数并返回全量，直接结束
		if len(rows) > curPageSize {
			break
		}
		// 末页判定
		if len(rows) < curPageSize {
			break
		}
		// 兼容忽略 offset 的旧/模拟服务端：本页与上一页完全一致或连续两页零新增时终止
		if offset > 0 {
			if sameStringSlice(pageKeys, prevPageKeys) {
				break
			}
			if newCount == 0 {
				consecutiveNoNewPages++
				if consecutiveNoNewPages >= 2 {
					break
				}
			} else {
				consecutiveNoNewPages = 0
			}
		}
		prevPageKeys = pageKeys

		step := curPageSize - qbPageOverlap(curPageSize)
		if step < 1 {
			step = 1
		}
		offset += step
	}
	return buildResult(), nil
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (q *QBittorrentClient) fetchRawTorrentsUnlocked(ctx context.Context, filter ListFilter) ([]qbRawTorrent, error) {
	useIncludeTrackers := !q.isIncludeTrackersUnsupported()

	// 无 hashes / category / status 约束的宽列表查询（如下载页 status=active 高频轮询），
	// 优先尝试实例级 /api/v2/sync/maindata 增量同步，避免每轮全量重读数千条不变保种任务；
	// 注意：/api/v2/sync/maindata 协议不包含全量 trackers 列表，当调用方显式要求 IncludeTrackers
	// （如插件快照 ListDownloaders）且服务端尚未被标记不支持 includeTrackers 时，跳过 maindata 增量缓存，
	// 直接走 /api/v2/torrents/info?includeTrackers=true 有界分页以单次批量获取全量 trackers（零 N+1）。
	skipMaindata := filter.IncludeTrackers && useIncludeTrackers
	if !skipMaindata && len(filter.Hashes) == 0 && strings.TrimSpace(filter.Category) == "" && strings.TrimSpace(filter.Status) == "" {
		if rows, ok := q.tryFetchRawTorrentsViaMaindata(ctx); ok {
			return rows, nil
		}
	}

	params := url.Values{}
	if useIncludeTrackers {
		params.Set("includeTrackers", "true")
	}
	if len(filter.Hashes) > 0 {
		norm := make([]string, 0, len(filter.Hashes))
		for _, h := range filter.Hashes {
			if nh := NormalizeHash(h); nh != "" {
				norm = append(norm, nh)
			}
		}
		if len(norm) > 0 {
			params.Set("hashes", strings.Join(norm, "|"))
		}
	}
	// 实例默认 Category 仅在 AddTorrent 写入时使用，查询时仅显式传入 filter.Category 才下推过滤
	if cat := strings.TrimSpace(filter.Category); cat != "" {
		params.Set("category", cat)
	}
	if normTags := NormalizeTags(filter.Tags); len(normTags) == 1 {
		// qB 服务端 tag 参数严格区分大小写：仅当服务端标签表按 EqualFold 唯一命中 1 个原串时下推，否则拉全量本地过滤
		if matched, ok := q.resolveSingleTagParamUnlocked(ctx, normTags[0]); ok {
			params.Set("tag", matched)
		}
	}
	if st := strings.ToLower(strings.TrimSpace(filter.Status)); st != "" {
		switch st {
		case "downloading", "completed", "seeding":
			params.Set("filter", st)
		case "paused", "stopped", "stalled":
			// qB 5.0 移除 filter=paused 后可能静默返回 200 []，不在服务端盲推，统一在本地按 isQBPausedState / isQBStalledState 精准过滤
		}
	}

	return q.fetchRawTorrentsPagedUnlocked(ctx, params)
}

type qbPendingSelectionTarget struct {
	hash         string
	rawTotalSize int64
	itemIndices  []int
	rawRows      []qbRawTorrent
}

type qbSelectionResolveResult struct {
	effectiveTotal    int64
	hasUnwantedNonPad bool
	valid             bool
}

// resolvePendingFileSelectionsUnlocked 锁外按需补查未命中缓存且 0 < size < total_size 的种子文件列表，
// 以有界并发与单轮预算计算扣除 .pad 填充文件后的不可变有效总大小并回填快照；失败或超预算条目保持 Fail-Safe 省略状态。
func (q *QBittorrentClient) resolvePendingFileSelectionsUnlocked(ctx context.Context, items []TorrentItem, targets []qbPendingSelectionTarget) {
	if len(targets) == 0 || ctx.Err() != nil {
		return
	}
	if len(targets) > qbEffectiveTotalFetchBudget {
		targets = targets[:qbEffectiveTotalFetchBudget]
	}

	results := make([]qbSelectionResolveResult, len(targets))
	workers := min(qbEffectiveTotalFetchWorkers, len(targets))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(targets) {
					return
				}
				target := targets[idx]
				files, err := q.GetTorrentFiles(ctx, target.hash)
				if err != nil || len(files) == 0 {
					continue
				}
				var effectiveTotal int64
				hasUnwantedNonPad := false
				for _, f := range files {
					if isPadFilePath(f.Name) {
						continue
					}
					if f.Size > 0 {
						effectiveTotal += f.Size
					}
					if !f.Wanted {
						hasUnwantedNonPad = true
					}
				}
				if effectiveTotal > 0 && effectiveTotal <= target.rawTotalSize {
					results[idx] = qbSelectionResolveResult{
						effectiveTotal:    effectiveTotal,
						hasUnwantedNonPad: hasUnwantedNonPad,
						valid:             true,
					}
				}
			}
		}()
	}
	wg.Wait()

	for i, target := range targets {
		res := results[i]
		if !res.valid {
			continue
		}
		q.storeEffectiveTotal(target.hash, target.rawTotalSize, res.effectiveTotal)
		for j, itemIdx := range target.itemIndices {
			applyQBFileSelection(&items[itemIdx], target.rawRows[j], res.effectiveTotal, true, res.hasUnwantedNonPad)
		}
	}
}

// ListTorrents 查询种子列表并按状态、哈希、标签做本地精确过滤。
func (q *QBittorrentClient) ListTorrents(ctx context.Context, filter ListFilter) ([]TorrentItem, error) {
	rows, err := q.fetchRawTorrentsUnlocked(ctx, filter)
	if err != nil {
		return nil, err
	}

	hashSet := make(map[string]struct{}, len(filter.Hashes))
	for _, h := range filter.Hashes {
		if nh := NormalizeHash(h); nh != "" {
			hashSet[nh] = struct{}{}
		}
	}
	reqTags := NormalizeTags(filter.Tags)
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))

	// 仅在无任何过滤条件的全量查询拿到完整活跃任务集后裁剪已删除 hash，避免子集查询误删活跃缓存
	if len(hashSet) == 0 && strings.TrimSpace(filter.Category) == "" && len(reqTags) == 0 && statusFilter == "" {
		q.pruneEffectiveTotalCache(rows)
	}

	out := make([]TorrentItem, 0, len(rows))
	var pending []qbPendingSelectionTarget
	pendingIndexByHash := make(map[string]int)
	for _, r := range rows {
		item := q.rawToItem(r)
		if len(hashSet) > 0 && !qbRawMatchesHashSet(r, item.Hash, hashSet) {
			continue
		}
		if len(reqTags) > 0 && !containsAllTags(item.Tags, reqTags) {
			continue
		}
		switch statusFilter {
		case "completed":
			if !item.IsCompleted {
				continue
			}
		case "seeding":
			if !isQBSeedingState(item.RawState) {
				continue
			}
		case "downloading":
			if item.IsCompleted || item.IsPaused {
				continue
			}
		case "paused", "stopped":
			if !item.IsPaused {
				continue
			}
		case "stalled":
			if !item.IsStalled {
				continue
			}
		}
		outIdx := len(out)
		out = append(out, item)
		if r.TotalSize > 0 && r.Size > 0 && r.Size < r.TotalSize && item.Hash != "" && item.HasUnwantedFiles == nil {
			if pIdx, exists := pendingIndexByHash[item.Hash]; exists && pending[pIdx].rawTotalSize == r.TotalSize {
				pending[pIdx].itemIndices = append(pending[pIdx].itemIndices, outIdx)
				pending[pIdx].rawRows = append(pending[pIdx].rawRows, r)
			} else if !exists {
				pendingIndexByHash[item.Hash] = len(pending)
				pending = append(pending, qbPendingSelectionTarget{
					hash:         item.Hash,
					rawTotalSize: r.TotalSize,
					itemIndices:  []int{outIdx},
					rawRows:      []qbRawTorrent{r},
				})
			}
		}
	}
	if len(pending) > 0 {
		q.resolvePendingFileSelectionsUnlocked(ctx, out, pending)
	}
	return out, nil
}

// AddTorrent 支持 multipart 上传 .torrent 或提交磁力链接/种子 URL。
func (q *QBittorrentClient) AddTorrent(ctx context.Context, opts AddOptions) (*AddResult, error) {
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)

	expectedHashes, _ := ExtractInfoHashes(opts.TorrentBytes, firstNonEmpty(opts.Magnet, opts.URL))
	expectedHash := expectedHashes.Primary()
	isRemoteURLOnly := len(opts.TorrentBytes) == 0 && strings.TrimSpace(opts.Magnet) == "" && strings.TrimSpace(opts.URL) != ""
	var (
		beforeHashes map[string]struct{}
		beforeOK     bool
	)
	if isRemoteURLOnly && expectedHash == "" {
		beforeHashes, beforeOK = q.snapshotTorrentHashesUnlocked(ctx)
	}

	switch {
	case len(opts.TorrentBytes) > 0:
		fileName := strings.TrimSpace(opts.FileName)
		if fileName == "" {
			fileName = "release.torrent"
		}
		partHeader := make(textproto.MIMEHeader)
		partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="torrents"; filename=%q`, fileName))
		partHeader.Set("Content-Type", "application/x-bittorrent")
		part, err := mw.CreatePart(partHeader)
		if err != nil {
			return nil, &DriverError{Driver: TypeQBittorrent, Message: "创建 multipart 失败"}
		}
		if _, err := part.Write(opts.TorrentBytes); err != nil {
			return nil, &DriverError{Driver: TypeQBittorrent, Message: "写入种子内容失败"}
		}
	case strings.TrimSpace(opts.Magnet) != "" || strings.TrimSpace(opts.URL) != "":
		uri := firstNonEmpty(opts.Magnet, opts.URL)
		if err := mw.WriteField("urls", uri); err != nil {
			return nil, &DriverError{Driver: TypeQBittorrent, Message: "写入 urls 字段失败"}
		}
	default:
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "缺少 torrent 字节、磁力或下载 URL"}
	}

	savePath := firstNonEmpty(opts.SavePath, q.cfg.SavePath)
	category := firstNonEmpty(opts.Category, q.cfg.Category)
	pausedStr := strconv.FormatBool(opts.Paused)

	writeIfNotEmpty := func(k, v string) error {
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return mw.WriteField(k, v)
	}
	if err := writeIfNotEmpty("savepath", savePath); err != nil {
		return nil, err
	}
	if err := writeIfNotEmpty("category", category); err != nil {
		return nil, err
	}
	if tags := NormalizeTags(opts.Tags); len(tags) > 0 {
		if err := mw.WriteField("tags", strings.Join(tags, ",")); err != nil {
			return nil, err
		}
	}
	// 同时写入 paused 与 stopped 以兼容 qBittorrent 4.x 与 5.x
	_ = mw.WriteField("paused", pausedStr)
	_ = mw.WriteField("stopped", pausedStr)
	if opts.SkipChecking {
		_ = mw.WriteField("skip_checking", "true")
	}
	if opts.AutoTMM != nil {
		_ = mw.WriteField("autoTMM", strconv.FormatBool(*opts.AutoTMM))
	} else if savePath != "" {
		// 指定保存路径且未显式指定 AutoTMM 时强制关闭 autoTMM，防止开启自动管理的 qB 忽略 savepath
		_ = mw.WriteField("autoTMM", "false")
	}
	if opts.Sequential || q.cfg.Sequential {
		_ = mw.WriteField("sequentialDownload", "true")
	}
	if opts.FirstLastPiecePrio {
		_ = mw.WriteField("firstLastPiecePrio", "true")
	}
	if opts.UploadLimitBytes > 0 {
		_ = mw.WriteField("upLimit", strconv.FormatInt(opts.UploadLimitBytes, 10))
	}
	if opts.DownloadLimitBytes > 0 {
		_ = mw.WriteField("dlLimit", strconv.FormatInt(opts.DownloadLimitBytes, 10))
	}
	if opts.RatioLimit > 0 {
		_ = mw.WriteField("ratioLimit", strconv.FormatFloat(opts.RatioLimit, 'f', -1, 64))
	}
	if opts.SeedingTimeLimit > 0 {
		_ = mw.WriteField("seedingTimeLimit", strconv.Itoa(opts.SeedingTimeLimit))
	}
	if opts.Cookie != "" {
		_ = mw.WriteField("cookie", opts.Cookie)
	}
	if err := mw.Close(); err != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "封装 multipart 请求体失败"}
	}

	resp, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/add", nil, mw.FormDataContentType(), bodyBuf.Bytes())
	if err != nil {
		// qBittorrent 5.x 对已存在于队列中的种子可能直接返回 HTTP 409 Conflict
		var dErr *DriverError
		if errors.As(err, &dErr) && dErr.StatusCode == http.StatusConflict && !expectedHashes.IsEmpty() {
			if matchedHash, ok := q.findExistingTorrentHashUnlocked(ctx, expectedHashes); ok {
				return &AddResult{
					Hash:          matchedHash,
					AlreadyExists: true,
				}, nil
			}
		}
		return nil, err
	}

	addedHash, matchedExplicitly, accepted := isQBAddAccepted(resp, expectedHashes)
	alreadyExists := false
	mismatchedIDs := false
	if accepted && !matchedExplicitly && len(expectedHashes.Candidates()) > 1 {
		// BEP-52 Hybrid / v2 种子遇到纯文本 "Ok." 或无 added_torrent_ids 受理时，
		// 尽力回查一次队列以拿到 qB 实际索引的 hash（通常为 v2 truncated），查不到则回退首选 hash。
		if actualHash, ok := q.findExistingTorrentHashUnlocked(ctx, expectedHashes); ok {
			addedHash = actualHash
		}
	}
	if !accepted && !expectedHashes.IsEmpty() {
		switch {
		case isQBTorrentAlreadyPresentText(resp.text()) || isQBAddJSONFailed(resp.body):
			if matchedHash, ok := q.findExistingTorrentHashUnlocked(ctx, expectedHashes); ok {
				addedHash = matchedHash
				accepted = true
				alreadyExists = true
			}
		case isQBAddJSONMismatched(resp.body, expectedHashes):
			mismatchedIDs = true
			if matchedHash, ok := q.findExistingTorrentHashUnlocked(ctx, expectedHashes); ok {
				addedHash = matchedHash
				accepted = true
			}
		}
	}
	if accepted {
		q.invalidateTagsCacheUnlocked()
	}

	if !accepted {
		detail := resp.text()
		if detail == "" {
			detail = strconv.Itoa(resp.statusCode)
		}
		msg := "qBittorrent 拒绝添加种子: " + detail
		if mismatchedIDs {
			msg = fmt.Sprintf("qBittorrent 添加响应返回的 hash 与预期(%s)不匹配且队列中未确认: %s", strings.Join(expectedHashes.Candidates(), "|"), detail)
		}
		return nil, &DriverError{
			Driver:     TypeQBittorrent,
			Message:    msg,
			StatusCode: resp.statusCode,
		}
	}

	addedName := ""
	unconfirmed := false
	if isRemoteURLOnly && addedHash == "" && !alreadyExists {
		if beforeOK {
			if h, n, ok := q.confirmURLAddedTorrentUnlocked(ctx, beforeHashes, savePath, category, opts.Tags); ok {
				addedHash = h
				addedName = n
			} else {
				unconfirmed = true
			}
		} else {
			unconfirmed = true
		}
	}

	if opts.SuperSeeding && addedHash != "" && !alreadyExists {
		if opts.ActionDelay > 0 {
			timer := time.NewTimer(opts.ActionDelay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		}
		form := url.Values{"hashes": {addedHash}, "value": {"true"}}
		_, serr := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/setSuperSeeding", nil, "application/x-www-form-urlencoded", []byte(form.Encode()))
		if serr != nil {
			return nil, serr
		}
	}

	return &AddResult{
		Hash:          NormalizeHash(addedHash),
		AlreadyExists: alreadyExists,
		Unconfirmed:   unconfirmed,
		Name:          addedName,
	}, nil
}

func (q *QBittorrentClient) snapshotTorrentHashesUnlocked(ctx context.Context) (map[string]struct{}, bool) {
	rows, err := q.fetchRawTorrentsPagedUnlocked(ctx, url.Values{})
	if err != nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		if h := NormalizeHash(r.Hash); h != "" {
			seen[h] = struct{}{}
		}
	}
	return seen, true
}

func (q *QBittorrentClient) confirmURLAddedTorrentUnlocked(ctx context.Context, before map[string]struct{}, savePath, category string, tags []string) (string, string, bool) {
	wantTags := NormalizeTags(tags)
	hasConstraints := strings.TrimSpace(category) != "" || strings.TrimSpace(savePath) != "" || len(wantTags) > 0
	for _, wait := range qbURLConfirmIntervals {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return "", "", false
			}
		}
		rows, err := q.fetchRawTorrentsPagedUnlocked(ctx, url.Values{})
		if err != nil {
			continue
		}
		var newlyAdded []qbRawTorrent
		for _, r := range rows {
			h := NormalizeHash(r.Hash)
			if h == "" {
				continue
			}
			if _, existed := before[h]; !existed {
				newlyAdded = append(newlyAdded, r)
			}
		}
		if len(newlyAdded) == 0 {
			continue
		}
		if len(newlyAdded) == 1 {
			return NormalizeHash(newlyAdded[0].Hash), strings.TrimSpace(newlyAdded[0].Name), true
		}
		best := newlyAdded[0]
		bestScore := 0
		for _, cand := range newlyAdded {
			score := 0
			if category != "" && strings.EqualFold(strings.TrimSpace(cand.Category), strings.TrimSpace(category)) {
				score += 2
			}
			if savePath != "" && strings.EqualFold(strings.TrimRight(strings.TrimSpace(cand.SavePath), "/"), strings.TrimRight(strings.TrimSpace(savePath), "/")) {
				score += 2
			}
			if len(wantTags) > 0 && HasAllTags(NormalizeTags([]string{cand.Tags}), wantTags) {
				score += 3
			}
			if score > bestScore || (score == bestScore && cand.AddedOn > best.AddedOn) {
				best = cand
				bestScore = score
			}
		}
		// 多候选且无一命中传入的 savePath/category/tags 约束时继续轮询，避免并发加种张冠李戴
		if hasConstraints && bestScore == 0 {
			continue
		}
		return NormalizeHash(best.Hash), strings.TrimSpace(best.Name), true
	}
	return "", "", false
}

func isQBTorrentAlreadyPresentText(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return lower == "fails." || lower == "fails"
}

type qbAddJSONResponse struct {
	FailureCount    int      `json:"failure_count"`
	PendingCount    int      `json:"pending_count"`
	SuccessCount    int      `json:"success_count"`
	AddedTorrentIDs []string `json:"added_torrent_ids"`
}

func isQBAddJSONFailed(body []byte) bool {
	var payload qbAddJSONResponse
	return json.Unmarshal(body, &payload) == nil && payload.FailureCount > 0 && len(payload.AddedTorrentIDs) == 0
}

func isQBAddJSONMismatched(body []byte, expected TorrentInfoHashes) bool {
	if expected.IsEmpty() {
		return false
	}
	var payload qbAddJSONResponse
	if json.Unmarshal(body, &payload) != nil || payload.FailureCount != 0 || len(payload.AddedTorrentIDs) == 0 {
		return false
	}
	for _, id := range payload.AddedTorrentIDs {
		if expected.Matches(id) {
			return false
		}
	}
	return true
}

func isQBAddAccepted(resp qbResponse, expected TorrentInfoHashes) (hash string, matchedExplicitly bool, accepted bool) {
	text := strings.ToLower(resp.text())
	if resp.statusCode == http.StatusNoContent || text == "" || text == "ok" || text == "ok." {
		return NormalizeHash(expected.Primary()), false, true
	}
	var payload qbAddJSONResponse
	if json.Unmarshal(resp.body, &payload) == nil && payload.FailureCount == 0 {
		if len(payload.AddedTorrentIDs) > 0 {
			if expected.IsEmpty() {
				return NormalizeHash(payload.AddedTorrentIDs[0]), true, true
			}
			for _, id := range payload.AddedTorrentIDs {
				if expected.Matches(id) {
					// 优先返回 qB 实际索引使用的 hash（如 BEP-52 Hybrid/v2 的 40-hex v2 truncated hash）
					return NormalizeHash(id), true, true
				}
			}
			// BUG-237：响应中的 added_torrent_ids 未命中任一合法预期 hash，严禁静默取首项冒充本次请求
			return "", false, false
		}
		// qBittorrent 5.2+ 对远程 URL/磁力等异步受理返回 HTTP 202 + {"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}
		// （或无 ID 列表但 success_count > 0）；此时并非拒绝，远程 URL 将交由后续 confirmURLAddedTorrentUnlocked 轮询确认。
		if payload.PendingCount > 0 || payload.SuccessCount > 0 {
			return NormalizeHash(expected.Primary()), false, true
		}
	}
	return "", false, false
}

func qbRawMatchesHashSet(r qbRawTorrent, itemHash string, hashSet map[string]struct{}) bool {
	if _, ok := hashSet[itemHash]; ok {
		return true
	}
	if v1 := NormalizeHash(r.InfohashV1); v1 != "" {
		if _, ok := hashSet[v1]; ok {
			return true
		}
	}
	if v2 := NormalizeHash(r.InfohashV2); v2 != "" {
		if _, ok := hashSet[v2]; ok {
			return true
		}
		if len(v2) == 64 {
			if _, ok := hashSet[v2[:40]]; ok {
				return true
			}
		}
	}
	return false
}

func (q *QBittorrentClient) findExistingTorrentHashUnlocked(ctx context.Context, expected TorrentInfoHashes) (string, bool) {
	cands := expected.Candidates()
	if len(cands) == 0 {
		return "", false
	}
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/info", url.Values{"hashes": {strings.Join(cands, "|")}}, "", nil)
	if err != nil {
		return "", false
	}
	var rows []qbRawTorrent
	if json.Unmarshal(resp.body, &rows) != nil {
		return "", false
	}
	for _, r := range rows {
		rh := NormalizeHash(r.Hash)
		v1 := NormalizeHash(r.InfohashV1)
		v2 := NormalizeHash(r.InfohashV2)
		v2Trunc := ""
		if len(v2) == 64 {
			v2Trunc = v2[:40]
		}
		if expected.Matches(rh) || expected.Matches(v1) || expected.Matches(v2) || (v2Trunc != "" && expected.Matches(v2Trunc)) {
			if rh != "" {
				return rh, true
			}
			if v2Trunc != "" && expected.Matches(v2Trunc) {
				return v2Trunc, true
			}
			if v1 != "" && expected.Matches(v1) {
				return v1, true
			}
			return NormalizeHash(expected.Primary()), true
		}
	}
	return "", false
}

// StartTorrents 启动/恢复种子（自动在 qB 5.x /start <-> qB 4.x /resume <-> 旧版 /command/resume 三级回退并缓存已探测风格）。
func (q *QBittorrentClient) StartTorrents(ctx context.Context, hashes []string) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	pipe := strings.Join(clean, "|")
	csv := strings.Join(clean, ",")
	attempts := []qbAttempt{
		{method: http.MethodPost, path: "/api/v2/torrents/start", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV5},
		{method: http.MethodPost, path: "/api/v2/torrents/start/", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV5},
		{method: http.MethodPost, path: "/api/v2/torrents/resume", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV4},
		{method: http.MethodPost, path: "/api/v2/torrents/resume/", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV4},
		{method: http.MethodPost, path: "/command/resume", form: url.Values{"hashes": {pipe}}, style: qbControlStyleLegacy},
		{method: http.MethodPost, path: "/command/resume", form: url.Values{"hashes": {csv}}, style: qbControlStyleLegacy},
		{method: http.MethodGet, path: "/command/resume", params: url.Values{"hashes": {pipe}}, style: qbControlStyleLegacy},
		{method: http.MethodPost, path: "/command/resume", form: url.Values{"hash": {pipe}}, style: qbControlStyleLegacy},
	}
	q.stateMu.RLock()
	preferred := q.startStyle
	q.stateMu.RUnlock()
	_, style, err := q.requestWithFallbackUnlocked(ctx, reorderAttemptsByStyle(attempts, preferred))
	if err == nil && style != qbControlStyleUnknown {
		q.stateMu.Lock()
		q.startStyle = style
		q.stateMu.Unlock()
	}
	return err
}

// StopTorrents 停止/暂停种子（自动在 qB 5.x /stop <-> qB 4.x /pause <-> 旧版 /command/pause 三级回退并缓存已探测风格）。
func (q *QBittorrentClient) StopTorrents(ctx context.Context, hashes []string) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	pipe := strings.Join(clean, "|")
	csv := strings.Join(clean, ",")
	attempts := []qbAttempt{
		{method: http.MethodPost, path: "/api/v2/torrents/stop", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV5},
		{method: http.MethodPost, path: "/api/v2/torrents/stop/", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV5},
		{method: http.MethodPost, path: "/api/v2/torrents/pause", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV4},
		{method: http.MethodPost, path: "/api/v2/torrents/pause/", form: url.Values{"hashes": {pipe}}, style: qbControlStyleV4},
		{method: http.MethodPost, path: "/command/pause", form: url.Values{"hashes": {pipe}}, style: qbControlStyleLegacy},
		{method: http.MethodPost, path: "/command/pause", form: url.Values{"hashes": {csv}}, style: qbControlStyleLegacy},
		{method: http.MethodGet, path: "/command/pause", params: url.Values{"hashes": {pipe}}, style: qbControlStyleLegacy},
		{method: http.MethodPost, path: "/command/pause", form: url.Values{"hash": {pipe}}, style: qbControlStyleLegacy},
	}
	q.stateMu.RLock()
	preferred := q.stopStyle
	q.stateMu.RUnlock()
	_, style, err := q.requestWithFallbackUnlocked(ctx, reorderAttemptsByStyle(attempts, preferred))
	if err == nil && style != qbControlStyleUnknown {
		q.stateMu.Lock()
		q.stopStyle = style
		q.stateMu.Unlock()
	}
	return err
}

// RemoveTorrents 删除种子（支持 deleteFiles 与在 DownloadRoot 边界内的空目录安全回溯清理）。
func (q *QBittorrentClient) RemoveTorrents(ctx context.Context, hashes []string, deleteFiles bool) (*DeleteResult, error) {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return &DeleteResult{}, nil
	}

	var cleanup cleanupPlan
	if deleteFiles && strings.TrimSpace(q.cfg.DownloadRoot) != "" {
		rows, err := q.fetchRawTorrentsUnlocked(ctx, ListFilter{Hashes: clean})
		if err == nil {
			for _, r := range rows {
				contentPath := resolveQBContentPath(r.ContentPath, r.SavePath, r.Name)
				cleanup.merge(collectCleanupPlan(contentPath, r.SavePath, q.cfg.PathMappings))
			}
		}
	}

	pipe := strings.Join(clean, "|")
	csv := strings.Join(clean, ",")
	delStr := strconv.FormatBool(deleteFiles)
	legacyCmd := "/command/delete"
	if deleteFiles {
		legacyCmd = "/command/deletePerm"
	}
	attempts := []qbAttempt{
		{method: http.MethodPost, path: "/api/v2/torrents/delete", form: url.Values{"hashes": {pipe}, "deleteFiles": {delStr}}},
		{method: http.MethodPost, path: "/api/v2/torrents/delete/", form: url.Values{"hashes": {pipe}, "deleteFiles": {delStr}}},
		{method: http.MethodPost, path: "/api/v2/torrents/remove", form: url.Values{"hashes": {pipe}, "deleteFiles": {delStr}}},
		{method: http.MethodPost, path: legacyCmd, form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: legacyCmd, form: url.Values{"hashes": {csv}}},
		{method: http.MethodGet, path: legacyCmd, params: url.Values{"hashes": {pipe}}},
	}
	if _, _, err := q.requestWithFallbackUnlocked(ctx, attempts); err != nil {
		return nil, err
	}
	q.deleteEffectiveTotalHashes(clean)

	removedDirs := 0
	if deleteFiles && len(cleanup.dirs) > 0 && strings.TrimSpace(q.cfg.DownloadRoot) != "" {
		removedDirs = cleanupEmptyDirTreeWithPlan(ctx, cleanup, q.cfg.DownloadRoot)
	}
	return &DeleteResult{
		DeletedCount: len(clean),
		RemovedDirs:  removedDirs,
	}, nil
}

// SetTorrentTags 设置种子标签（appendMode=true 为追加，false 为覆盖替换为目标标签集）。
func (q *QBittorrentClient) SetTorrentTags(ctx context.Context, hashes []string, tags []string, appendMode bool) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	normTags := NormalizeTags(tags)
	pipe := strings.Join(clean, "|")

	if !appendMode {
		// 先查出现有标签再删除不需要的旧标签，避免 qB addTags 仅追加的问题（BUG-238：读旧标签失败必须返回错误，严禁跳过删旧）
		rows, err := q.fetchRawTorrentsUnlocked(ctx, ListFilter{Hashes: clean})
		if err != nil {
			return fmt.Errorf("qbittorrent 覆盖标签前读取现有标签失败: %w", err)
		}
		if len(rows) > 0 {
			keep := make(map[string]struct{}, len(normTags))
			for _, t := range normTags {
				keep[strings.ToLower(t)] = struct{}{}
			}
			var toRemove []string
			seenRm := make(map[string]struct{})
			for _, r := range rows {
				for _, old := range NormalizeTags([]string{r.Tags}) {
					low := strings.ToLower(old)
					if _, want := keep[low]; !want {
						if _, dup := seenRm[low]; !dup {
							seenRm[low] = struct{}{}
							toRemove = append(toRemove, old)
						}
					}
				}
			}
			if len(toRemove) > 0 {
				rmForm := url.Values{"hashes": {pipe}, "tags": {strings.Join(toRemove, ",")}}
				if _, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/removeTags", nil, "application/x-www-form-urlencoded", []byte(rmForm.Encode())); err != nil {
					return err
				}
				q.invalidateTagsCacheUnlocked()
			}
		}
	}

	if len(normTags) == 0 {
		return nil
	}
	addForm := url.Values{"hashes": {pipe}, "tags": {strings.Join(normTags, ",")}}
	_, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/addTags", nil, "application/x-www-form-urlencoded", []byte(addForm.Encode()))
	if err == nil {
		q.invalidateTagsCacheUnlocked()
	}
	return err
}

// RemoveTorrentTags 安全移除指定种子上的目标标签（直接调用 /api/v2/torrents/removeTags，不影响其他标签）。
func (q *QBittorrentClient) RemoveTorrentTags(ctx context.Context, hashes []string, tags []string) error {
	clean := normalizeHashes(hashes)
	rmTags := NormalizeTags(tags)
	if len(clean) == 0 || len(rmTags) == 0 {
		return nil
	}
	rmForm := url.Values{
		"hashes": {strings.Join(clean, "|")},
		"tags":   {strings.Join(rmTags, ",")},
	}
	_, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/removeTags", nil, "application/x-www-form-urlencoded", []byte(rmForm.Encode()))
	if err == nil {
		q.invalidateTagsCacheUnlocked()
	}
	return err
}

// ListTags 实时查询 qBittorrent 全局标签定义清册（/api/v2/torrents/tags），去重并按字典序稳定排序，同时刷新本地标签缓存。
func (q *QBittorrentClient) ListTags(ctx context.Context) ([]string, error) {
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/tags", nil, "", nil)
	if err != nil {
		return nil, err
	}
	var rawTags []string
	if err := json.Unmarshal(resp.body, &rawTags); err != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("解析标签清册失败: %v", err), Cause: ErrResponseDecode}
	}
	seen := make(map[string]struct{}, len(rawTags))
	out := make([]string, 0, len(rawTags))
	for _, raw := range rawTags {
		tag := strings.TrimSpace(raw)
		if tag == "" || hasControlRune(tag) {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	sort.Strings(out)

	q.stateMu.Lock()
	q.tagsCached = append([]string(nil), out...)
	q.tagsKnown = true
	q.tagsCachedAt = time.Now()
	q.stateMu.Unlock()
	return out, nil
}

// DeleteTags 删除 qBittorrent 全局标签定义（/api/v2/torrents/deleteTags），删除成功后失效本地标签缓存。
func (q *QBittorrentClient) DeleteTags(ctx context.Context, tags []string) error {
	if len(tags) == 0 {
		return &DriverError{Driver: TypeQBittorrent, Message: "tags 不能为空"}
	}
	seen := make(map[string]struct{}, len(tags))
	clean := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := strings.TrimSpace(raw)
		if tag == "" {
			return &DriverError{Driver: TypeQBittorrent, Message: "tags 不能包含空标签"}
		}
		if strings.Contains(tag, ",") {
			return &DriverError{Driver: TypeQBittorrent, Message: "标签不能包含逗号"}
		}
		if hasControlRune(tag) {
			return &DriverError{Driver: TypeQBittorrent, Message: "标签包含非法控制字符"}
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		clean = append(clean, tag)
	}
	form := url.Values{"tags": {strings.Join(clean, ",")}}
	_, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/deleteTags", nil, "application/x-www-form-urlencoded", []byte(form.Encode()))
	if err == nil {
		q.invalidateTagsCacheUnlocked()
	}
	return err
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// SetTorrentCategory 设置种子分类（若分类不存在则自动尝试创建后重试）。
func (q *QBittorrentClient) SetTorrentCategory(ctx context.Context, hashes []string, category string) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	cat := strings.TrimSpace(category)
	pipe := strings.Join(clean, "|")
	form := url.Values{"hashes": {pipe}, "category": {cat}}

	_, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/setCategory", nil, "application/x-www-form-urlencoded", []byte(form.Encode()))
	if err != nil && cat != "" {
		var dErr *DriverError
		if errors.As(err, &dErr) && dErr.StatusCode == http.StatusConflict {
			createForm := url.Values{"category": {cat}}
			if _, cerr := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/createCategory", nil, "application/x-www-form-urlencoded", []byte(createForm.Encode())); cerr == nil {
				_, err = q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/setCategory", nil, "application/x-www-form-urlencoded", []byte(form.Encode()))
			}
		}
	}
	return err
}

// SetSpeedLimit 设置 qBittorrent 全局下载/上传限速（KB/s 转为 B/s）。
func (q *QBittorrentClient) SetSpeedLimit(ctx context.Context, limit SpeedLimit) error {
	if limit.DownloadKBps != nil {
		val := max(int64(0), *limit.DownloadKBps) * 1024
		form := url.Values{"limit": {strconv.FormatInt(val, 10)}}
		if _, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/transfer/setDownloadLimit", nil, "application/x-www-form-urlencoded", []byte(form.Encode())); err != nil {
			return err
		}
	}
	if limit.UploadKBps != nil {
		val := max(int64(0), *limit.UploadKBps) * 1024
		form := url.Values{"limit": {strconv.FormatInt(val, 10)}}
		if _, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/transfer/setUploadLimit", nil, "application/x-www-form-urlencoded", []byte(form.Encode())); err != nil {
			return err
		}
	}
	return nil
}

// GetTransferStats 获取 qBittorrent 全局传输速率、累计流量与磁盘剩余空间。
// 注：qBittorrent 的 /api/v2/transfer/info 不包含 free_space_on_disk，因此附加带 30s 缓存与增量 rid 的
// /api/v2/sync/maindata 探测 server_state.free_space_on_disk（首次 rid=0，后续增量 rid 仅拉取变更差量），失败时静默降级。
func (q *QBittorrentClient) GetTransferStats(ctx context.Context) (*TransferStats, error) {
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/transfer/info", nil, "", nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		DlInfoSpeed      int64  `json:"dl_info_speed"`
		UpInfoSpeed      int64  `json:"up_info_speed"`
		DlInfoData       int64  `json:"dl_info_data"`
		UpInfoData       int64  `json:"up_info_data"`
		ConnectionStatus string `json:"connection_status"`
	}
	if err := json.Unmarshal(resp.body, &raw); err != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("解析传输状态失败: %v", err), Cause: ErrResponseDecode}
	}

	freeSpace, hasFreeSpace := q.fetchFreeSpace(ctx)
	return &TransferStats{
		DownloadSpeed:    raw.DlInfoSpeed,
		UploadSpeed:      raw.UpInfoSpeed,
		DownloadData:     raw.DlInfoData,
		UploadData:       raw.UpInfoData,
		FreeSpace:        freeSpace,
		HasFreeSpace:     hasFreeSpace,
		ConnectionStatus: raw.ConnectionStatus,
	}, nil
}

const qbFreeSpaceCacheTTL = 30 * time.Second

type qbMaindataPayload struct {
	Rid             int64           `json:"rid"`
	FullUpdate      bool            `json:"full_update"`
	TorrentsRaw     json.RawMessage `json:"torrents"`
	TorrentsRemoved []string        `json:"torrents_removed"`
	ServerState     struct {
		FreeSpaceOnDisk *int64 `json:"free_space_on_disk"`
	} `json:"server_state"`
}

func qbMaindataHasTorrentsObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func qbApplyMaindataTorrentsDelta(base map[string]qbRawTorrent, fullUpdate bool, rawTorrents json.RawMessage, removed []string) (map[string]qbRawTorrent, error) {
	var next map[string]qbRawTorrent
	if fullUpdate || base == nil {
		next = make(map[string]qbRawTorrent)
	} else {
		next = base
	}
	if !fullUpdate {
		for _, h := range removed {
			if nh := NormalizeHash(h); nh != "" {
				delete(next, nh)
			} else if trimmed := strings.TrimSpace(h); trimmed != "" {
				delete(next, trimmed)
			}
		}
	}
	if qbMaindataHasTorrentsObject(rawTorrents) {
		var patches map[string]json.RawMessage
		if err := json.Unmarshal(rawTorrents, &patches); err != nil {
			return nil, err
		}
		for hashKey, patchRaw := range patches {
			normKey := NormalizeHash(hashKey)
			if normKey == "" {
				normKey = strings.TrimSpace(hashKey)
			}
			if normKey == "" {
				continue
			}
			cur := next[normKey]
			if err := json.Unmarshal(patchRaw, &cur); err != nil {
				return nil, err
			}
			if strings.TrimSpace(cur.Hash) == "" {
				cur.Hash = hashKey
			}
			next[normKey] = cur
		}
	}
	return next, nil
}

// tryFetchRawTorrentsViaMaindata 尝试通过 /api/v2/sync/maindata 增量同步拉取当前实例全部种子快照。
// 仅在未触发超限退避、服务端支持 torrents 字段且未与正在进行的 maindata 探针冲突时生效；
// 任意不可恢复条件均返回 (nil, false) 以无缝回退到 /api/v2/torrents/info 有界分页。
func (q *QBittorrentClient) tryFetchRawTorrentsViaMaindata(ctx context.Context) ([]qbRawTorrent, bool) {
	now := time.Now()
	q.stateMu.RLock()
	unsupported := q.maindataTorrentsUnsupported
	tooLargeUntil := q.maindataTooLargeUntil
	q.stateMu.RUnlock()
	if unsupported || (!tooLargeUntil.IsZero() && now.Before(tooLargeUntil)) {
		return nil, false
	}

	// 非阻塞尝试获取同会话 maindata 锁，防止与阻塞中的 GetTransferStats(sync/maindata) 互相阻塞或抢夺 rid
	if !q.freeSpaceMu.TryLock() {
		return nil, false
	}
	defer q.freeSpaceMu.Unlock()

	now = time.Now()
	q.stateMu.RLock()
	if q.maindataTorrentsUnsupported || (!q.maindataTooLargeUntil.IsZero() && now.Before(q.maindataTooLargeUntil)) {
		q.stateMu.RUnlock()
		return nil, false
	}
	curRid := q.maindataRid
	initialized := q.syncTorrentsInitialized
	idleExpired := initialized && !q.syncTorrentsUpdatedAt.IsZero() && now.Sub(q.syncTorrentsUpdatedAt) > qbSyncCacheIdleTTL
	q.stateMu.RUnlock()

	if !initialized || idleExpired {
		// 若尚未建立种子基线（或空闲过期），从 rid=0 重新拉取全量快照
		curRid = 0
	}

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/sync/maindata", url.Values{"rid": {strconv.FormatInt(curRid, 10)}}, "", nil)
	if err != nil {
		q.stateMu.Lock()
		q.maindataRid = 0
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		if errors.Is(err, ErrResponseTooLarge) {
			q.maindataTooLargeUntil = now.Add(qbMaindataTooLargeBackoff)
		} else {
			var dErr *DriverError
			if errors.As(err, &dErr) && (dErr.StatusCode == http.StatusNotFound || dErr.StatusCode == http.StatusMethodNotAllowed || dErr.StatusCode == http.StatusBadRequest) {
				q.maindataTorrentsUnsupported = true
			}
		}
		q.stateMu.Unlock()
		return nil, false
	}

	var md qbMaindataPayload
	if err := json.Unmarshal(resp.body, &md); err != nil {
		q.stateMu.Lock()
		q.maindataRid = 0
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.stateMu.Unlock()
		return nil, false
	}

	isFull := curRid == 0 || md.FullUpdate
	if isFull && !qbMaindataHasTorrentsObject(md.TorrentsRaw) {
		// 服务端 /api/v2/sync/maindata 未提供 torrents 字典（例如仅模拟 server_state 的轻量服务端）
		q.stateMu.Lock()
		q.maindataTorrentsUnsupported = true
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		if md.Rid > 0 && (q.maindataEpoch == 0 || q.maindataEpoch == resp.epoch) {
			q.maindataRid = md.Rid
			q.maindataEpoch = resp.epoch
		}
		q.stateMu.Unlock()
		return nil, false
	}

	// 同步更新磁盘剩余空间缓存，减少后续 GetTransferStats 重复请求
	q.stateMu.Lock()
	if q.maindataEpoch != 0 && q.maindataEpoch != resp.epoch {
		// 会话在本次请求期间已发生重登，丢弃过期会话响应并回退分页，防止污染新会话状态
		q.stateMu.Unlock()
		return nil, false
	}
	if md.ServerState.FreeSpaceOnDisk != nil && *md.ServerState.FreeSpaceOnDisk >= 0 {
		q.freeSpaceCached = *md.ServerState.FreeSpaceOnDisk
		q.freeSpaceKnown = true
		q.freeSpaceCachedAt = now
	}
	nextMap, applyErr := qbApplyMaindataTorrentsDelta(q.syncTorrents, isFull, md.TorrentsRaw, md.TorrentsRemoved)
	if applyErr != nil {
		q.maindataRid = 0
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.stateMu.Unlock()
		return nil, false
	}
	q.syncTorrents = nextMap
	q.syncTorrentsInitialized = true
	q.syncTorrentsUpdatedAt = now
	q.maindataTooLargeUntil = time.Time{}
	respRemoved, respUpdated := extractQBMaindataHashes(md.TorrentsRaw, md.TorrentsRemoved)
	q.recordMaindataChangesLocked(isFull, respRemoved, respUpdated)
	if md.Rid > 0 {
		q.maindataRid = md.Rid
		q.maindataEpoch = resp.epoch
	} else if !isFull {
		// 增量响应缺少有效 rid 时重置基线，防止状态漂移
		q.maindataRid = 0
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.markSyncFullResetLocked()
	}
	out := make([]qbRawTorrent, 0, len(nextMap))
	for _, r := range nextMap {
		out = append(out, r)
	}
	q.stateMu.Unlock()
	// 释放锁后按规范化 hash 升序排序，与 /api/v2/torrents/info?sort=hash 分页路径对齐，
	// 消除 Go map 随机遍历与快/慢路径切换导致的顺序抖动。
	sortQBRawTorrentsByHash(out)
	return out, true
}

func sortQBRawTorrentsByHash(rows []qbRawTorrent) {
	if len(rows) <= 1 {
		return
	}
	sort.Slice(rows, func(i, j int) bool {
		hi := NormalizeHash(rows[i].Hash)
		hj := NormalizeHash(rows[j].Hash)
		if hi != hj {
			return hi < hj
		}
		if v1i, v1j := NormalizeHash(rows[i].InfohashV1), NormalizeHash(rows[j].InfohashV1); v1i != v1j {
			return v1i < v1j
		}
		if v2i, v2j := NormalizeHash(rows[i].InfohashV2), NormalizeHash(rows[j].InfohashV2); v2i != v2j {
			return v2i < v2j
		}
		if rows[i].Hash != rows[j].Hash {
			return rows[i].Hash < rows[j].Hash
		}
		return rows[i].Name < rows[j].Name
	})
}

func (q *QBittorrentClient) fetchFreeSpace(ctx context.Context) (int64, bool) {
	now := time.Now()
	q.stateMu.RLock()
	if q.freeSpaceKnown && now.Sub(q.freeSpaceCachedAt) < qbFreeSpaceCacheTTL {
		v := q.freeSpaceCached
		q.stateMu.RUnlock()
		return v, true
	}
	if !q.maindataTooLargeUntil.IsZero() && now.Before(q.maindataTooLargeUntil) {
		v, ok := q.freeSpaceCached, q.freeSpaceKnown
		q.stateMu.RUnlock()
		if ok {
			return v, true
		}
		return 0, false
	}
	q.stateMu.RUnlock()

	q.freeSpaceMu.Lock()
	defer q.freeSpaceMu.Unlock()

	// 二次检查，合并并发 GetTransferStats 的探针请求并遵守 maindata 超限退避期
	now = time.Now()
	q.stateMu.RLock()
	if q.freeSpaceKnown && now.Sub(q.freeSpaceCachedAt) < qbFreeSpaceCacheTTL {
		v := q.freeSpaceCached
		q.stateMu.RUnlock()
		return v, true
	}
	if !q.maindataTooLargeUntil.IsZero() && now.Before(q.maindataTooLargeUntil) {
		v, ok := q.freeSpaceCached, q.freeSpaceKnown
		q.stateMu.RUnlock()
		if ok {
			return v, true
		}
		return 0, false
	}
	curRid := q.maindataRid
	prevSpace := q.freeSpaceCached
	prevKnown := q.freeSpaceKnown
	q.stateMu.RUnlock()

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/sync/maindata", url.Values{"rid": {strconv.FormatInt(curRid, 10)}}, "", nil)
	if err != nil {
		q.stateMu.Lock()
		if curRid > 0 {
			q.maindataRid = 0
		}
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		if errors.Is(err, ErrResponseTooLarge) {
			q.maindataTooLargeUntil = time.Now().Add(qbMaindataTooLargeBackoff)
		}
		q.stateMu.Unlock()
		if prevKnown {
			return prevSpace, true
		}
		return 0, false
	}
	var md qbMaindataPayload
	if err := json.Unmarshal(resp.body, &md); err != nil {
		q.stateMu.Lock()
		if curRid > 0 {
			q.maindataRid = 0
		}
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.stateMu.Unlock()
		if prevKnown {
			return prevSpace, true
		}
		return 0, false
	}

	now = time.Now()
	// 同会话 sync/maindata 若携带种子差量/全量，一并保持 syncTorrents 与变更账本同步，避免与 ListTorrents 或插件 SyncChanges 竞争 rid 后丢 delta
	respRemoved, respUpdated := extractQBMaindataHashes(md.TorrentsRaw, md.TorrentsRemoved)
	q.stateMu.Lock()
	if q.maindataEpoch == 0 || q.maindataEpoch == resp.epoch {
		isFull := curRid == 0 || md.FullUpdate
		if isFull {
			if qbMaindataHasTorrentsObject(md.TorrentsRaw) {
				if nextMap, applyErr := qbApplyMaindataTorrentsDelta(nil, true, md.TorrentsRaw, nil); applyErr == nil {
					q.syncTorrents = nextMap
					q.syncTorrentsInitialized = true
					q.syncTorrentsUpdatedAt = now
				} else {
					q.syncTorrents = nil
					q.syncTorrentsInitialized = false
				}
			} else {
				q.syncTorrents = nil
				q.syncTorrentsInitialized = false
			}
		} else if q.syncTorrentsInitialized {
			if nextMap, applyErr := qbApplyMaindataTorrentsDelta(q.syncTorrents, false, md.TorrentsRaw, md.TorrentsRemoved); applyErr == nil {
				q.syncTorrents = nextMap
				q.syncTorrentsUpdatedAt = now
			} else {
				q.syncTorrents = nil
				q.syncTorrentsInitialized = false
			}
		}
		q.recordMaindataChangesLocked(isFull, respRemoved, respUpdated)
	}
	if md.ServerState.FreeSpaceOnDisk != nil && *md.ServerState.FreeSpaceOnDisk >= 0 {
		val := *md.ServerState.FreeSpaceOnDisk
		q.freeSpaceCached = val
		q.freeSpaceKnown = true
		q.freeSpaceCachedAt = now
		if md.Rid > 0 && (q.maindataEpoch == 0 || q.maindataEpoch == resp.epoch) {
			q.maindataRid = md.Rid
			q.maindataEpoch = resp.epoch
		}
		q.stateMu.Unlock()
		return val, true
	}
	// 仅在非 full_update 且增量响应省略 free_space_on_disk（而非返回 -1 不可用）时沿用已知剩余空间并推进 rid
	if curRid > 0 && prevKnown && md.Rid > 0 && !md.FullUpdate && md.ServerState.FreeSpaceOnDisk == nil {
		if q.maindataEpoch == 0 || q.maindataEpoch == resp.epoch {
			q.maindataRid = md.Rid
			q.maindataEpoch = resp.epoch
		}
		q.freeSpaceCachedAt = now
		q.stateMu.Unlock()
		return prevSpace, true
	}
	// full_update 缺字段或 free_space_on_disk=-1 时仍推进 rid 并设置短退避，防止下轮反复触发全量 multi-MB dump
	if q.maindataEpoch == 0 || q.maindataEpoch == resp.epoch {
		if md.Rid > 0 {
			q.maindataRid = md.Rid
			q.maindataEpoch = resp.epoch
		} else {
			q.maindataRid = 0
		}
	}
	if prevKnown {
		// 保留旧缓存并退避 10s 再重试，避免每次 GetTransferStats 都打满全量同步
		q.freeSpaceCachedAt = now.Add(-qbFreeSpaceCacheTTL + 10*time.Second)
	}
	q.stateMu.Unlock()
	if prevKnown {
		return prevSpace, true
	}
	return 0, false
}

func extractQBMaindataHashes(rawTorrents json.RawMessage, removed []string) (removedHashes []string, updatedHashes []string) {
	if len(removed) > 0 {
		seenRm := make(map[string]struct{}, len(removed))
		removedHashes = make([]string, 0, len(removed))
		for _, h := range removed {
			nh := NormalizeHash(h)
			if nh == "" || hasControlRune(nh) {
				continue
			}
			if _, dup := seenRm[nh]; dup {
				continue
			}
			seenRm[nh] = struct{}{}
			removedHashes = append(removedHashes, nh)
		}
		sort.Strings(removedHashes)
	}
	if qbMaindataHasTorrentsObject(rawTorrents) {
		var patches map[string]json.RawMessage
		if json.Unmarshal(rawTorrents, &patches) == nil && len(patches) > 0 {
			seenUpd := make(map[string]struct{}, len(patches))
			updatedHashes = make([]string, 0, len(patches))
			for k := range patches {
				nh := NormalizeHash(k)
				if nh == "" || hasControlRune(nh) {
					continue
				}
				if _, dup := seenUpd[nh]; dup {
					continue
				}
				seenUpd[nh] = struct{}{}
				updatedHashes = append(updatedHashes, nh)
			}
			sort.Strings(updatedHashes)
		}
	}
	return removedHashes, updatedHashes
}

func (q *QBittorrentClient) markSyncFullResetLocked() {
	if q.syncChangeSeq > 0 || len(q.syncChangelog) > 0 {
		q.syncChangeSeq++
		q.syncFullResetSeq = q.syncChangeSeq
	}
	q.syncChangelog = nil
	q.syncChangelogHashes = 0
}

func (q *QBittorrentClient) recordMaindataChangesLocked(isFull bool, removed []string, updated []string) {
	if isFull {
		q.syncChangeSeq++
		q.syncFullResetSeq = q.syncChangeSeq
		q.syncChangelog = nil
		q.syncChangelogHashes = 0
		return
	}
	if q.syncChangeSeq == 0 {
		q.syncChangeSeq = 1
		q.syncFullResetSeq = 1
	}
	if len(removed) == 0 && len(updated) == 0 {
		return
	}
	if len(removed) > 0 && len(q.effectiveTotalCache) > 0 {
		for _, h := range removed {
			delete(q.effectiveTotalCache, h)
		}
	}
	q.syncChangeSeq++
	entry := qbSyncChangeEntry{
		seq:     q.syncChangeSeq,
		removed: removed,
		updated: updated,
	}
	q.syncChangelog = append(q.syncChangelog, entry)
	q.syncChangelogHashes += len(removed) + len(updated)
	for len(q.syncChangelog) > maxQBSyncChangelogEntries || (len(q.syncChangelog) > 1 && q.syncChangelogHashes > maxQBSyncChangelogHashes) {
		evicted := q.syncChangelog[0]
		q.syncChangelog = q.syncChangelog[1:]
		q.syncChangelogHashes -= len(evicted.removed) + len(evicted.updated)
		if q.syncChangelogHashes < 0 {
			q.syncChangelogHashes = 0
		}
		if evicted.seq > q.syncFullResetSeq {
			q.syncFullResetSeq = evicted.seq
		}
	}
}

// SyncChanges 基于宿主单会话 /api/v2/sync/maindata 增量同步与有界内存变更账本，
// 为多调用方提供彼此隔离的游标视图（零后台轮询、绝不与宿主 ListTorrents/GetTransferStats 抢夺 rid，
// 且严格仅投影规范化小写种子 hash，绝不暴露 server_state/preferences/路径/tracker 等敏感字段）。
func (q *QBittorrentClient) SyncChanges(ctx context.Context, cursor int64, limit int) (*SyncChangesResult, error) {
	if cursor < 0 {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "cursor 不能为负数"}
	}
	if limit <= 0 {
		limit = defaultQBSyncChangesLimit
	}
	if limit > maxQBSyncChangesLimit {
		limit = maxQBSyncChangesLimit
	}

	q.freeSpaceMu.Lock()
	defer q.freeSpaceMu.Unlock()

	now := time.Now()
	q.stateMu.RLock()
	tooLargeUntil := q.maindataTooLargeUntil
	curRid := q.maindataRid
	prevEpoch := q.maindataEpoch
	q.stateMu.RUnlock()

	if !tooLargeUntil.IsZero() && now.Before(tooLargeUntil) {
		return nil, &DriverError{
			Driver:  TypeQBittorrent,
			Message: "sync/maindata 响应超限退避中，请稍后重试",
			Cause:   ErrResponseTooLarge,
		}
	}

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/sync/maindata", url.Values{"rid": {strconv.FormatInt(curRid, 10)}}, "", nil)
	if err != nil {
		q.stateMu.Lock()
		if curRid > 0 {
			q.maindataRid = 0
		}
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.markSyncFullResetLocked()
		if errors.Is(err, ErrResponseTooLarge) {
			q.maindataTooLargeUntil = time.Now().Add(qbMaindataTooLargeBackoff)
		}
		q.stateMu.Unlock()
		return nil, err
	}

	var md qbMaindataPayload
	if err := json.Unmarshal(resp.body, &md); err != nil {
		q.stateMu.Lock()
		if curRid > 0 {
			q.maindataRid = 0
		}
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
		q.markSyncFullResetLocked()
		q.stateMu.Unlock()
		return nil, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("解析 sync/maindata 失败: %v", err), Cause: ErrResponseDecode}
	}

	now = time.Now()
	relogged := prevEpoch != 0 && prevEpoch != resp.epoch
	isFull := curRid == 0 || md.FullUpdate || relogged
	respRemoved, respUpdated := extractQBMaindataHashes(md.TorrentsRaw, md.TorrentsRemoved)

	q.stateMu.Lock()
	defer q.stateMu.Unlock()

	if md.ServerState.FreeSpaceOnDisk != nil && *md.ServerState.FreeSpaceOnDisk >= 0 {
		q.freeSpaceCached = *md.ServerState.FreeSpaceOnDisk
		q.freeSpaceKnown = true
		q.freeSpaceCachedAt = now
	}
	if isFull {
		if qbMaindataHasTorrentsObject(md.TorrentsRaw) {
			if nextMap, applyErr := qbApplyMaindataTorrentsDelta(nil, true, md.TorrentsRaw, nil); applyErr == nil {
				q.syncTorrents = nextMap
				q.syncTorrentsInitialized = true
				q.syncTorrentsUpdatedAt = now
			} else {
				q.syncTorrents = nil
				q.syncTorrentsInitialized = false
			}
		} else {
			q.syncTorrents = nil
			q.syncTorrentsInitialized = false
		}
	} else if q.syncTorrentsInitialized {
		if nextMap, applyErr := qbApplyMaindataTorrentsDelta(q.syncTorrents, false, md.TorrentsRaw, md.TorrentsRemoved); applyErr == nil {
			q.syncTorrents = nextMap
			q.syncTorrentsUpdatedAt = now
		} else {
			q.syncTorrents = nil
			q.syncTorrentsInitialized = false
		}
	}

	q.maindataTooLargeUntil = time.Time{}
	if md.Rid > 0 {
		q.maindataRid = md.Rid
		q.maindataEpoch = resp.epoch
	} else if !isFull {
		q.maindataRid = 0
		q.syncTorrents = nil
		q.syncTorrentsInitialized = false
		q.syncTorrentsUpdatedAt = time.Time{}
	}

	q.recordMaindataChangesLocked(isFull, respRemoved, respUpdated)
	if q.syncChangeSeq == 0 {
		q.syncChangeSeq = 1
		q.syncFullResetSeq = 1
	}

	incremental := cursor > 0 && cursor >= q.syncFullResetSeq && cursor <= q.syncChangeSeq
	if !incremental {
		var removedOut []string
		if cursor == 0 && curRid == 0 && len(respRemoved) > 0 {
			removedOut = append([]string(nil), respRemoved...)
		} else {
			removedOut = []string{}
		}
		var updatedOut []string
		if len(q.syncTorrents) > 0 {
			updatedOut = make([]string, 0, len(q.syncTorrents))
			for h := range q.syncTorrents {
				if nh := NormalizeHash(h); nh != "" && !hasControlRune(nh) {
					updatedOut = append(updatedOut, nh)
				}
			}
			sort.Strings(updatedOut)
		} else if len(respUpdated) > 0 {
			updatedOut = append([]string(nil), respUpdated...)
		}
		truncated := false
		if len(removedOut) > limit {
			removedOut = removedOut[:limit]
			truncated = true
		}
		if len(updatedOut) > limit {
			updatedOut = updatedOut[:limit]
			truncated = true
		}
		return &SyncChangesResult{
			NextCursor:    q.syncChangeSeq,
			FullUpdate:    true,
			RemovedHashes: removedOut,
			UpdatedHashes: updatedOut,
			Truncated:     truncated,
		}, nil
	}

	removedSet := make(map[string]struct{})
	updatedSet := make(map[string]struct{})
	for _, entry := range q.syncChangelog {
		if entry.seq <= cursor {
			continue
		}
		for _, h := range entry.removed {
			removedSet[h] = struct{}{}
		}
		for _, h := range entry.updated {
			updatedSet[h] = struct{}{}
		}
	}
	for h := range removedSet {
		delete(updatedSet, h)
	}
	removedOut := make([]string, 0, len(removedSet))
	for h := range removedSet {
		removedOut = append(removedOut, h)
	}
	sort.Strings(removedOut)

	updatedOut := make([]string, 0, len(updatedSet))
	for h := range updatedSet {
		updatedOut = append(updatedOut, h)
	}
	sort.Strings(updatedOut)

	truncated := false
	if len(removedOut) > limit {
		removedOut = removedOut[:limit]
		truncated = true
	}
	if len(updatedOut) > limit {
		updatedOut = updatedOut[:limit]
		truncated = true
	}
	return &SyncChangesResult{
		NextCursor:    q.syncChangeSeq,
		FullUpdate:    false,
		RemovedHashes: removedOut,
		UpdatedHashes: updatedOut,
		Truncated:     truncated,
	}, nil
}

// GetTorrentFiles 获取单个种子的文件列表。
func (q *QBittorrentClient) GetTorrentFiles(ctx context.Context, hash string) ([]TorrentFile, error) {
	nh := NormalizeHash(hash)
	if nh == "" {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "缺少种子 hash"}
	}

	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/files", url.Values{"hash": {nh}}, "", nil)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Index    int     `json:"index"`
		Name     string  `json:"name"`
		Size     int64   `json:"size"`
		Progress float64 `json:"progress"`
		Priority int     `json:"priority"`
	}
	if err := json.Unmarshal(resp.body, &raw); err != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("解析种子文件列表失败: %v", err), Cause: ErrResponseDecode}
	}
	out := make([]TorrentFile, 0, len(raw))
	for i, f := range raw {
		idx := f.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		out = append(out, TorrentFile{
			Index:    idx,
			Name:     f.Name,
			Size:     f.Size,
			Progress: progressRatioToPercent(f.Progress),
			Priority: f.Priority,
			Wanted:   f.Priority > 0,
		})
	}
	return out, nil
}

// SetWantedFiles 设置指定种子要下载与不下载的文件索引集合。
func (q *QBittorrentClient) SetWantedFiles(ctx context.Context, hash string, wantedIDs []int, unwantedIDs []int) error {
	nh := NormalizeHash(hash)
	if nh == "" {
		return &DriverError{Driver: TypeQBittorrent, Message: "缺少种子 hash"}
	}

	if len(unwantedIDs) > 0 {
		form := url.Values{"hash": {nh}, "id": {joinIntIDs(unwantedIDs, "|")}, "priority": {"0"}}
		if _, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/filePrio", nil, "application/x-www-form-urlencoded", []byte(form.Encode())); err != nil {
			return err
		}
	}
	if len(wantedIDs) > 0 {
		form := url.Values{"hash": {nh}, "id": {joinIntIDs(wantedIDs, "|")}, "priority": {"1"}}
		if _, err := q.requestUnlocked(ctx, http.MethodPost, "/api/v2/torrents/filePrio", nil, "application/x-www-form-urlencoded", []byte(form.Encode())); err != nil {
			return err
		}
	}
	return nil
}

// Reannounce 触发种子 Tracker 强制汇报（支持三级端点回退）。
func (q *QBittorrentClient) Reannounce(ctx context.Context, hashes []string) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	pipe := strings.Join(clean, "|")
	csv := strings.Join(clean, ",")
	attempts := []qbAttempt{
		{method: http.MethodPost, path: "/api/v2/torrents/reannounce", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/api/v2/torrents/reannounce/", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/command/reannounce", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/command/reannounce", form: url.Values{"hashes": {csv}}},
		{method: http.MethodGet, path: "/command/reannounce", params: url.Values{"hashes": {pipe}}},
	}
	_, _, err := q.requestWithFallbackUnlocked(ctx, attempts)
	return err
}

// RecheckTorrents 触发 qBittorrent 对指定种子执行重新校验（支持 v2/旧版端点回退）。
func (q *QBittorrentClient) RecheckTorrents(ctx context.Context, hashes []string) error {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	pipe := strings.Join(clean, "|")
	csv := strings.Join(clean, ",")
	attempts := []qbAttempt{
		{method: http.MethodPost, path: "/api/v2/torrents/recheck", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/api/v2/torrents/recheck/", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/command/recheck", form: url.Values{"hashes": {pipe}}},
		{method: http.MethodPost, path: "/command/recheck", form: url.Values{"hashes": {csv}}},
		{method: http.MethodGet, path: "/command/recheck", params: url.Values{"hashes": {pipe}}},
	}
	_, _, err := q.requestWithFallbackUnlocked(ctx, attempts)
	return err
}

// ExportTorrent 调用 qBittorrent WebUI /api/v2/torrents/export 导出原始 .torrent Bencode 字节。
// 返回数据仅允许在宿主内部流转，所有错误信息严禁包含响应体原文以防泄露 passkey/announce。
func (q *QBittorrentClient) ExportTorrent(ctx context.Context, hash string) ([]byte, error) {
	nh := NormalizeHash(hash)
	if nh == "" || nh == "all" || strings.Contains(nh, "|") {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "缺少合法的种子 hash"}
	}
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/export", url.Values{"hash": {nh}}, "", nil)
	if err != nil {
		var dErr *DriverError
		if errors.As(err, &dErr) {
			switch dErr.StatusCode {
			case http.StatusNotFound:
				return nil, &DriverError{Driver: TypeQBittorrent, Message: "导出种子失败：下载器未找到该种子或不支持 /api/v2/torrents/export", StatusCode: dErr.StatusCode}
			case http.StatusConflict:
				return nil, &DriverError{Driver: TypeQBittorrent, Message: "导出种子失败：qBittorrent 无法读取该种子的原始 .torrent 文件", StatusCode: dErr.StatusCode}
			default:
				return nil, &DriverError{Driver: TypeQBittorrent, Message: fmt.Sprintf("导出种子失败：HTTP %d", dErr.StatusCode), StatusCode: dErr.StatusCode}
			}
		}
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "导出种子请求失败"}
	}
	if len(resp.body) == 0 {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "导出的 .torrent 内容为空"}
	}
	if _, berr := ExtractRawInfoBytes(resp.body); berr != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "导出的内容不是有效的 .torrent Bencode 数据"}
	}
	return resp.body, nil
}

// FetchTorrentTrackers 按单个 hash 调用一次 /api/v2/torrents/trackers 拉取全部非伪条目 tracker URL（去重保序）。
// 仅限单种按需查询使用，严禁在全量列表快照循环中逐种调用触发 N+1 放大；返回原始 URL 必须由调用方严格脱敏后再外传。
func (q *QBittorrentClient) FetchTorrentTrackers(ctx context.Context, hash string) ([]string, error) {
	nh := NormalizeHash(hash)
	if nh == "" {
		return nil, nil
	}
	params := url.Values{}
	params.Set("hash", nh)
	resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/trackers", params, "", nil)
	if err != nil {
		return nil, err
	}
	type qbTracker struct {
		URL string `json:"url"`
	}
	var rows []qbTracker
	if err := json.Unmarshal(resp.body, &rows); err != nil {
		return nil, &DriverError{Driver: TypeQBittorrent, Message: "解析种子 tracker 列表失败", Cause: ErrResponseDecode}
	}
	out := make([]string, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		u := strings.TrimSpace(r.URL)
		if u == "" || isQBPseudoTrackerURL(u) {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out, nil
}

// FetchTrackerMessages 按需批量查询指定种子的 Tracker 状态消息（用于 SeedCleaner 识别红种/未注册等 tracker_msg）。
// 跳过内置伪条目（** [DHT] / [PeX] / [LSD]）及空消息，单次最多查询 60 个种子以防拖慢全量扫描。
func (q *QBittorrentClient) FetchTrackerMessages(ctx context.Context, hashes []string) map[string]string {
	clean := normalizeHashes(hashes)
	if len(clean) == 0 {
		return nil
	}
	if len(clean) > 60 {
		clean = clean[:60]
	}
	type qbTracker struct {
		URL    string `json:"url"`
		Status int    `json:"status"`
		Msg    string `json:"msg"`
	}
	out := make(map[string]string, len(clean))
	for _, h := range clean {
		if ctx.Err() != nil {
			break
		}
		params := url.Values{}
		params.Set("hash", h)
		resp, err := q.requestUnlocked(ctx, http.MethodGet, "/api/v2/torrents/trackers", params, "", nil)
		if err != nil {
			continue
		}
		var rows []qbTracker
		if json.Unmarshal(resp.body, &rows) != nil {
			continue
		}
		var msgs []string
		seen := make(map[string]struct{})
		for _, r := range rows {
			if isQBPseudoTrackerURL(r.URL) {
				continue
			}
			msg := strings.TrimSpace(r.Msg)
			if msg == "" {
				continue
			}
			if _, ok := seen[msg]; !ok {
				seen[msg] = struct{}{}
				msgs = append(msgs, msg)
			}
		}
		if len(msgs) > 0 {
			out[h] = strings.Join(msgs, " | ")
		}
	}
	return out
}

func normalizeHashes(hashes []string) []string {
	seen := make(map[string]struct{}, len(hashes))
	out := make([]string, 0, len(hashes))
	for _, h := range hashes {
		nh := NormalizeHash(h)
		if nh == "" {
			continue
		}
		if _, dup := seen[nh]; dup {
			continue
		}
		seen[nh] = struct{}{}
		out = append(out, nh)
	}
	return out
}

func joinIntIDs(ids []int, sep string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.Itoa(id))
	}
	return strings.Join(parts, sep)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
