package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	defaultBangumiBaseURL = "https://api.bgm.tv"
	defaultBangumiUA      = "MoviePilot-Neo-Go/2.0 (https://github.com/4Nest/moviepilot-neo-go)"

	// DefaultBangumiHTTPTimeout 为 Bangumi API 客户端默认超时（/v0/subjects 索引接口上游常耗时 15s~25s）。
	DefaultBangumiHTTPTimeout = 30 * time.Second

	defaultBangumiRetryBackoff  = 350 * time.Millisecond
	defaultBangumiMaxRetryAfter = 3 * time.Second
	bangumiMaxTransientRetries  = 1
	bangumiMinRetryBudget       = 50 * time.Millisecond

	// BangumiBrowseDefaultLimit / MaxLimit 对齐 Bangumi OpenAPI GET /v0/subjects 的 maximum: 50 契约。
	BangumiBrowseDefaultLimit = 50
	BangumiBrowseMaxLimit     = 50
	// BangumiSearchDefaultLimit / MaxLimit / MaxOffset 对齐 POST /v0/search/subjects 的单页 20 与 Meilisearch 1000 上限。
	BangumiSearchDefaultLimit = 20
	BangumiSearchMaxLimit     = 20
	BangumiSearchMaxOffset    = 1000
)

var (
	reErrURLWithScheme  = regexp.MustCompile(`(?i)\b(?:https?|socks5h?|socks4a?)://[^\s"'<>]+`)
	reErrBareUserinfo   = regexp.MustCompile(`//[^/\s"'<>@]+:[^/\s"'<>@]*@`)
	reErrSensitiveQuery = regexp.MustCompile(`(?i)([?&](?:access_token|api_?key|token|secret|password|passwd|pwd|auth|cookie|credential|sign|signature|session|bearer)=)[^&\s"'<>]+`)
	reErrLocalUnixPath  = regexp.MustCompile(`(?:/Users|/home)/[A-Za-z0-9._-]+(?:/[^\s"'<>:,;)]*)*`)
	reErrLocalWinPath   = regexp.MustCompile(`[A-Za-z]:\\Users\\[^\s"'<>:,;)]+`)
)

// BangumiConfig 配置 Bangumi API v0 客户端。
type BangumiConfig struct {
	BaseURL     string
	AccessToken string
	UserAgent   string
	HTTPClient  *http.Client
}

// BangumiCalendarDay 表示 Bangumi 每日放送的单个星期日历分组。
type BangumiCalendarDay struct {
	WeekdayID   int            `json:"weekday_id"` // 1..7 (周一..周日)
	WeekdayCN   string         `json:"weekday_cn"`
	WeekdayEN   string         `json:"weekday_en"`
	WeekdayJA   string         `json:"weekday_ja"`
	Items       []DiscoverItem `json:"items"`
}

// BangumiClient 实现 Bangumi API v0 搜索、条目详情、分集 airdate 日历与每日放送查询。
type BangumiClient struct {
	baseURL       string
	token         string
	ua            string
	mu            sync.RWMutex
	client        *http.Client
	retryBackoff  time.Duration // 仅用于单测覆盖默认退避时长，零值走 defaultBangumiRetryBackoff
	maxRetryAfter time.Duration // 仅用于单测覆盖 Retry-After 上限，零值走 defaultBangumiMaxRetryAfter
}

// NewBangumiClient 构造 Bangumi API v0 客户端。
func NewBangumiClient(cfg BangumiConfig) *BangumiClient {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: DefaultBangumiHTTPTimeout}
	}
	return &BangumiClient{
		baseURL: strings.TrimRight(firstNonEmpty(cfg.BaseURL, defaultBangumiBaseURL), "/"),
		token:   strings.TrimSpace(cfg.AccessToken),
		ua:      firstNonEmpty(cfg.UserAgent, defaultBangumiUA),
		client:  hc,
	}
}

// SetHTTPClient 并发安全地热替换 Bangumi HTTP 客户端（用于实时应用代理变更）。
func (c *BangumiClient) SetHTTPClient(hc *http.Client) {
	if c == nil {
		return
	}
	if hc == nil {
		hc = &http.Client{Timeout: DefaultBangumiHTTPTimeout}
	}
	c.mu.Lock()
	old := c.client
	c.client = hc
	c.mu.Unlock()
	closeReplacedHTTPClientIdle(old, hc)
}

// HTTPTimeout 返回当前生效的 Bangumi HTTP 客户端超时时间。
func (c *BangumiClient) HTTPTimeout() time.Duration {
	if c == nil {
		return DefaultBangumiHTTPTimeout
	}
	return c.httpClientSnapshot().Timeout
}

func (c *BangumiClient) httpClientSnapshot() *http.Client {
	c.mu.RLock()
	hc := c.client
	c.mu.RUnlock()
	if hc == nil {
		return &http.Client{Timeout: DefaultBangumiHTTPTimeout}
	}
	return hc
}

func (c *BangumiClient) effectiveRetryBackoff() time.Duration {
	if c != nil && c.retryBackoff > 0 {
		return c.retryBackoff
	}
	return defaultBangumiRetryBackoff
}

func (c *BangumiClient) effectiveMaxRetryAfter() time.Duration {
	if c != nil && c.maxRetryAfter > 0 {
		return c.maxRetryAfter
	}
	return defaultBangumiMaxRetryAfter
}

type bangumiSanitizedErr struct {
	msg   string
	cause error
}

func (e *bangumiSanitizedErr) Error() string {
	if e == nil {
		return ""
	}
	return e.msg
}

func (e *bangumiSanitizedErr) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *bangumiSanitizedErr) Timeout() bool {
	if e == nil || e.cause == nil {
		return false
	}
	var te interface{ Timeout() bool }
	if errors.As(e.cause, &te) && te.Timeout() {
		return true
	}
	return errors.Is(e.cause, context.DeadlineExceeded)
}

func (e *bangumiSanitizedErr) Temporary() bool {
	if e == nil || e.cause == nil {
		return false
	}
	var te interface{ Temporary() bool }
	return errors.As(e.cause, &te) && te.Temporary()
}

func isSensitiveQueryKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	for _, needle := range []string{
		"token", "key", "secret", "pass", "pwd", "auth", "cookie", "credential", "sign", "session", "bearer",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func sanitizeErrorURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// 剥离尾部可能跟随的标点（如 ": " 或 `"` 或 `)`）以便准确解析
	suffix := ""
	for len(trimmed) > 0 {
		last := trimmed[len(trimmed)-1]
		if last == ':' || last == ',' || last == ';' || last == ')' || last == ']' {
			suffix = string(last) + suffix
			trimmed = trimmed[:len(trimmed)-1]
			continue
		}
		break
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Scheme == "" {
		return reErrSensitiveQuery.ReplaceAllString(reErrBareUserinfo.ReplaceAllString(trimmed, "//"), "${1}[REDACTED]") + suffix
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if isSensitiveQueryKey(k) {
				q.Del(k)
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return u.String() + suffix
}

// SanitizeErrorText 对错误文本进行安全脱敏：剥离 URL 中的 userinfo/代理凭据、敏感 query 参数及本机用户目录路径。
func SanitizeErrorText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reErrURLWithScheme.ReplaceAllStringFunc(s, sanitizeErrorURL)
	s = reErrBareUserinfo.ReplaceAllString(s, "//")
	s = reErrSensitiveQuery.ReplaceAllString(s, "${1}[REDACTED]")
	s = reErrLocalUnixPath.ReplaceAllString(s, "[path]")
	s = reErrLocalWinPath.ReplaceAllString(s, "[path]")
	return s
}

func sanitizeBangumiTransportErr(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		inner := ue.Err
		for {
			var nested *url.Error
			if errors.As(inner, &nested) && nested != nil && nested.Err != nil {
				inner = nested.Err
				continue
			}
			break
		}
		safeURL := sanitizeErrorURL(ue.URL)
		var msg string
		if inner != nil {
			msg = SanitizeErrorText(inner.Error())
		}
		if msg == "" {
			msg = SanitizeErrorText(strings.TrimSpace(ue.Op + " " + safeURL))
		}
		if msg == "" {
			msg = "network transport error"
		}
		safeInner := &bangumiSanitizedErr{msg: msg, cause: inner}
		safeUE := &url.Error{
			Op:  ue.Op,
			URL: safeURL,
			Err: safeInner,
		}
		return &bangumiSanitizedErr{msg: msg, cause: safeUE}
	}
	msg := SanitizeErrorText(err.Error())
	if msg == "" {
		msg = "network transport error"
	}
	return &bangumiSanitizedErr{msg: msg, cause: err}
}

func isBangumiRetryableNetErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "timeout") ||
		strings.Contains(low, "deadline exceeded") ||
		strings.Contains(low, "connection reset by peer") ||
		strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "unexpected eof") ||
		strings.Contains(low, "use of closed network connection") ||
		low == "eof" ||
		strings.HasSuffix(low, ": eof")
}

func parseBangumiRetryAfter(headerVal string, now time.Time, fallback, maxWait time.Duration) time.Duration {
	return parseTMDBRetryAfter(headerVal, now, fallback, maxWait)
}

func waitBangumiRetry(ctx context.Context, wait time.Duration) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if time.Until(deadline) <= wait+bangumiMinRetryBudget {
			return false, nil
		}
	}
	if wait <= 0 {
		return true, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func normalizeBangumiImageURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err == nil && u != nil && strings.EqualFold(u.Scheme, "http") && strings.EqualFold(u.Hostname(), "lain.bgm.tv") {
		u.Scheme = "https"
		if port := u.Port(); port != "" {
			u.Host = "lain.bgm.tv:" + port
		} else {
			u.Host = "lain.bgm.tv"
		}
		return u.String()
	}
	return s
}

func (c *BangumiClient) doJSON(ctx context.Context, method, reqPath string, query url.Values, bodyObj any, dest any) error {
	fullURL := c.baseURL + "/" + strings.TrimLeft(reqPath, "/")
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	var rawBody []byte
	if bodyObj != nil {
		raw, err := json.Marshal(bodyObj)
		if err != nil {
			return errors.New("Bangumi 请求序列化失败")
		}
		rawBody = raw
	}

	canRetry := strings.EqualFold(strings.TrimSpace(method), http.MethodGet)
	backoff := c.effectiveRetryBackoff()
	maxRetryAfter := c.effectiveMaxRetryAfter()

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				return fmt.Errorf("Bangumi 请求已取消 (%s): %w", reqPath, context.Canceled)
			}
			return fmt.Errorf("Bangumi 请求失败 (%s): %w", reqPath, sanitizeBangumiTransportErr(err))
		}

		var bodyReader io.Reader
		if rawBody != nil {
			bodyReader = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return fmt.Errorf("Bangumi 请求构造失败 (%s): %w", reqPath, sanitizeBangumiTransportErr(err))
		}
		req.Header.Set("User-Agent", c.ua)
		req.Header.Set("Accept", "application/json")
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}

		resp, err := c.httpClientSnapshot().Do(req)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
				return fmt.Errorf("Bangumi 请求已取消 (%s): %w", reqPath, context.Canceled)
			}
			wrapped := fmt.Errorf("Bangumi 请求失败 (%s): %w", reqPath, sanitizeBangumiTransportErr(err))
			if canRetry && attempt < bangumiMaxTransientRetries && ctx.Err() == nil && isBangumiRetryableNetErr(err) {
				if ok, waitErr := waitBangumiRetry(ctx, backoff); ok {
					continue
				} else if errors.Is(waitErr, context.Canceled) {
					return fmt.Errorf("Bangumi 请求已取消 (%s): %w", reqPath, context.Canceled)
				}
			}
			return wrapped
		}

		rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(readErr, context.Canceled) {
				return fmt.Errorf("Bangumi 读取响应已取消 (%s): %w", reqPath, context.Canceled)
			}
			wrapped := fmt.Errorf("Bangumi 读取响应失败 (%s): %w", reqPath, sanitizeBangumiTransportErr(readErr))
			if canRetry && attempt < bangumiMaxTransientRetries && ctx.Err() == nil && isBangumiRetryableNetErr(readErr) {
				if ok, waitErr := waitBangumiRetry(ctx, backoff); ok {
					continue
				} else if errors.Is(waitErr, context.Canceled) {
					return fmt.Errorf("Bangumi 读取响应已取消 (%s): %w", reqPath, context.Canceled)
				}
			}
			return wrapped
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			httpErr := fmt.Errorf("Bangumi HTTP %d (%s)", resp.StatusCode, reqPath)
			if canRetry && attempt < bangumiMaxTransientRetries && ctx.Err() == nil {
				wait := parseBangumiRetryAfter(resp.Header.Get("Retry-After"), time.Now(), backoff, maxRetryAfter)
				if ok, waitErr := waitBangumiRetry(ctx, wait); ok {
					continue
				} else if errors.Is(waitErr, context.Canceled) {
					return fmt.Errorf("Bangumi 请求已取消 (%s): %w", reqPath, context.Canceled)
				}
			}
			return httpErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			httpErr := fmt.Errorf("Bangumi HTTP %d (%s)", resp.StatusCode, reqPath)
			isTransientStatus := resp.StatusCode == http.StatusBadGateway ||
				resp.StatusCode == http.StatusServiceUnavailable ||
				resp.StatusCode == http.StatusGatewayTimeout
			if canRetry && isTransientStatus && attempt < bangumiMaxTransientRetries && ctx.Err() == nil {
				if ok, waitErr := waitBangumiRetry(ctx, backoff); ok {
					continue
				} else if errors.Is(waitErr, context.Canceled) {
					return fmt.Errorf("Bangumi 请求已取消 (%s): %w", reqPath, context.Canceled)
				}
			}
			return httpErr
		}

		if err := json.Unmarshal(rawResp, dest); err != nil {
			return fmt.Errorf("Bangumi JSON 解析失败 (%s): %w", reqPath, sanitizeBangumiTransportErr(err))
		}
		return nil
	}
}

type bgmImages struct {
	Large  string `json:"large"`
	Common string `json:"common"`
	Medium string `json:"medium"`
}

func (b bgmImages) best() string {
	return normalizeBangumiImageURL(firstNonEmpty(b.Large, b.Common, b.Medium))
}

type bgmSubject struct {
	ID            int       `json:"id"`
	Type          int       `json:"type"` // 2=Anime, 6=Real
	Name          string    `json:"name"`
	NameCN        string    `json:"name_cn"`
	Summary       string    `json:"summary"`
	Date          string    `json:"date"`
	AirDate       string    `json:"air_date"`
	Eps           int       `json:"eps"`
	TotalEpisodes int       `json:"total_episodes"`
	Platform      string    `json:"platform"`
	Rank          int       `json:"rank"`
	Images        bgmImages `json:"images"`
	Rating        struct {
		Score float64 `json:"score"`
		Total int     `json:"total"`
		Rank  int     `json:"rank"`
	} `json:"rating"`
	Collection struct {
		Wish    int `json:"wish"`
		Collect int `json:"collect"`
		Doing   int `json:"doing"`
		OnHold  int `json:"on_hold"`
		Dropped int `json:"dropped"`
	} `json:"collection"`
	MetaTags []string `json:"meta_tags"`
	Tags     []struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	} `json:"tags"`
}

func (s bgmSubject) effectiveRank() int {
	if s.Rating.Rank > 0 {
		return s.Rating.Rank
	}
	if s.Rank > 0 {
		return s.Rank
	}
	return 0
}

func (s bgmSubject) effectiveEpisodes() int {
	if s.TotalEpisodes > 0 {
		return s.TotalEpisodes
	}
	if s.Eps > 0 {
		return s.Eps
	}
	return 0
}

func bgmMediaType(sub bgmSubject) domain.MediaType {
	plat := strings.ToLower(strings.TrimSpace(sub.Platform))
	switch plat {
	case "剧场版", "movie", "电影":
		return domain.MediaTypeMovie
	default:
		return domain.MediaTypeTV
	}
}

// extractBangumiGenres 优先从上游 meta_tags 与 tags 提取去重保序的标签；两者皆空时按 subjectType 合理兜底。
func extractBangumiGenres(s bgmSubject, fallbackSubjectType int) []string {
	const maxGenres = 6
	genres := make([]string, 0, maxGenres)
	seen := make(map[string]struct{}, maxGenres)
	appendTag := func(raw string) {
		if len(genres) >= maxGenres {
			return
		}
		name := strings.TrimSpace(raw)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		genres = append(genres, name)
	}
	for _, mt := range s.MetaTags {
		appendTag(mt)
	}
	for _, t := range s.Tags {
		appendTag(t.Name)
	}
	if len(genres) > 0 {
		return genres
	}
	st := s.Type
	if st <= 0 {
		st = fallbackSubjectType
	}
	switch st {
	case 2:
		return []string{"动画"}
	case 6:
		if bgmMediaType(s) == domain.MediaTypeMovie {
			return []string{"电影"}
		}
		return nil
	default:
		return nil
	}
}

func buildBangumiDiscoverExtra(s bgmSubject, weekdayID int, weekdayCN string) map[string]any {
	extra := make(map[string]any, 6)
	if weekdayID > 0 {
		extra["weekday_id"] = weekdayID
	}
	if cn := strings.TrimSpace(weekdayCN); cn != "" {
		extra["weekday_cn"] = cn
	}
	if plat := strings.TrimSpace(s.Platform); plat != "" {
		extra["platform"] = plat
	}
	if s.Eps > 0 {
		extra["eps"] = s.Eps
	}
	if totalEps := s.effectiveEpisodes(); totalEps > 0 {
		extra["total_episodes"] = totalEps
	}
	if s.Collection.Doing > 0 {
		extra["doing"] = s.Collection.Doing
	}
	if len(extra) == 0 {
		return nil
	}
	return extra
}

func bgmSubjectToDiscoverItem(s bgmSubject, category string, fallbackSubjectType int, weekdayID int, weekdayCN string) DiscoverItem {
	rel := firstNonEmpty(s.Date, s.AirDate)
	if category == "calendar" {
		rel = firstNonEmpty(s.AirDate, s.Date)
	}
	return DiscoverItem{
		Source:        SourceBangumi,
		Category:      category,
		Type:          bgmMediaType(s),
		Title:         firstNonEmpty(s.NameCN, s.Name),
		OriginalTitle: strings.TrimSpace(s.Name),
		Year:          extractYearStr(rel),
		BangumiID:     s.ID,
		PosterPath:    s.Images.best(),
		Overview:      SanitizePlainTextOverview(s.Summary),
		VoteAverage:   s.Rating.Score,
		VoteCount:     s.Rating.Total,
		Genres:        extractBangumiGenres(s, fallbackSubjectType),
		ReleaseDate:   rel,
		Rank:          s.effectiveRank(),
		Weekday:       weekdayID,
		Extra:         buildBangumiDiscoverExtra(s, weekdayID, weekdayCN),
	}
}

// BangumiDiscoverOptions 描述 Bangumi 探索列表（GET /v0/subjects 与 POST /v0/search/subjects 双轨）查询参数。
type BangumiDiscoverOptions struct {
	SubjectType int      // 默认 2 (动画)
	Cat         string   // 精确分类（索引轨透传 cat；搜索轨按动画分类映射为 meta_tags）
	SortBy      string   // rank | date | heat | score
	Year        int      // 单年份（如 2026）
	YearStart   int      // 年代起始年（如 2020，表示 2020s）
	YearEnd     int      // 年代结束年（如 2029，表示 2020s）
	Month       int      // 单月（1..12）
	Season      string   // 季度：WINTER | SPRING | SUMMER | FALL
	Limit       int      // 每页条数
	Offset      int      // 偏移量
	MetaTags    []string // 可选附加 meta_tags
	Tags        []string // 可选附加 tags
	NSFW        *bool    // 可选 NSFW 过滤
}

// ParseBangumiYearParam 解析 Bangumi 年份或年代参数（支持 4 位年份 1900..2100 与年代区间如 2020s..1900s）。
func ParseBangumiYearParam(raw string) (year int, yearStart int, yearEnd int, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, 0, true
	}
	low := strings.ToLower(s)
	if strings.HasSuffix(low, "s") && len(low) == 5 {
		base, err := strconv.Atoi(low[:4])
		if err != nil || base < 1900 || base > 2090 || base%10 != 0 {
			return 0, 0, 0, false
		}
		return 0, base, base + 9, true
	}
	if len(s) == 4 {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1900 || n > 2100 {
			return 0, 0, 0, false
		}
		return n, 0, 0, true
	}
	return 0, 0, 0, false
}

// NormalizeBangumiSeason 校验并规范化 Bangumi 季度参数（WINTER/SPRING/SUMMER/FALL 或 Q1..Q4）。
func NormalizeBangumiSeason(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "WINTER", "Q1":
		return "WINTER", true
	case "SPRING", "Q2":
		return "SPRING", true
	case "SUMMER", "Q3":
		return "SUMMER", true
	case "FALL", "AUTUMN", "Q4":
		return "FALL", true
	default:
		return "", false
	}
}

// NormalizeBangumiSort 校验并规范化 Bangumi 探索排序参数（rank | date | heat | score）。
func NormalizeBangumiSort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "rank":
		return "rank", true
	case "date":
		return "date", true
	case "heat":
		return "heat", true
	case "score":
		return "score", true
	default:
		return "", false
	}
}

// ShouldUseBangumiSearch 决定 Bangumi 探索请求走 POST /v0/search/subjects（搜索轨）还是 GET /v0/subjects（索引轨）。
// 当排序为 heat/score、或筛选年代区间、或筛选季度时走搜索轨；其余（rank/date + 可选单年/单月/精确 cat）走索引轨。
func ShouldUseBangumiSearch(opts BangumiDiscoverOptions) bool {
	sortBy := strings.ToLower(strings.TrimSpace(opts.SortBy))
	if sortBy == "heat" || sortBy == "score" {
		return true
	}
	if opts.YearStart > 0 && opts.YearEnd >= opts.YearStart {
		return true
	}
	if strings.TrimSpace(opts.Season) != "" {
		return true
	}
	return false
}

// BuildBangumiAirDateRange 构造 Bangumi POST /v0/search/subjects 规范的 filter.air_date 左闭右开区间（>=YYYY-MM-DD, <YYYY-MM-DD）。
func BuildBangumiAirDateRange(opts BangumiDiscoverOptions) []string {
	if opts.YearStart > 0 && opts.YearEnd >= opts.YearStart {
		return []string{
			fmt.Sprintf(">=%04d-01-01", opts.YearStart),
			fmt.Sprintf("<%04d-01-01", opts.YearEnd+1),
		}
	}
	if opts.Year <= 0 {
		return nil
	}
	if season, ok := NormalizeBangumiSeason(opts.Season); ok && season != "" {
		switch season {
		case "WINTER":
			return []string{
				fmt.Sprintf(">=%04d-01-01", opts.Year),
				fmt.Sprintf("<%04d-04-01", opts.Year),
			}
		case "SPRING":
			return []string{
				fmt.Sprintf(">=%04d-04-01", opts.Year),
				fmt.Sprintf("<%04d-07-01", opts.Year),
			}
		case "SUMMER":
			return []string{
				fmt.Sprintf(">=%04d-07-01", opts.Year),
				fmt.Sprintf("<%04d-10-01", opts.Year),
			}
		case "FALL":
			return []string{
				fmt.Sprintf(">=%04d-10-01", opts.Year),
				fmt.Sprintf("<%04d-01-01", opts.Year+1),
			}
		}
	}
	if opts.Month >= 1 && opts.Month <= 12 {
		endYear, endMonth := opts.Year, opts.Month+1
		if endMonth > 12 {
			endYear++
			endMonth = 1
		}
		return []string{
			fmt.Sprintf(">=%04d-%02d-01", opts.Year, opts.Month),
			fmt.Sprintf("<%04d-%02d-01", endYear, endMonth),
		}
	}
	return []string{
		fmt.Sprintf(">=%04d-01-01", opts.Year),
		fmt.Sprintf("<%04d-01-01", opts.Year+1),
	}
}

func bangumiCatToMetaTag(subjectType int, cat string) string {
	if subjectType != 2 {
		return ""
	}
	switch strings.TrimSpace(cat) {
	case "1":
		return "TV"
	case "2":
		return "OVA"
	case "3":
		return "剧场版"
	case "5":
		return "WEB"
	default:
		return ""
	}
}

// SearchSubjects 使用 Bangumi API v0 POST /v0/search/subjects 检索番剧/剧集。
func (c *BangumiClient) SearchSubjects(ctx context.Context, keyword string, subjectTypes []int, limit, offset int) ([]DiscoverItem, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > BangumiSearchMaxLimit {
		limit = BangumiSearchMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= BangumiSearchMaxOffset {
		return []DiscoverItem{}, nil
	}
	if len(subjectTypes) == 0 {
		subjectTypes = []int{2} // 默认动画
	}
	reqBody := map[string]any{
		"keyword": kw,
		"filter": map[string]any{
			"type": subjectTypes,
		},
	}
	q := url.Values{
		"limit":  {strconv.Itoa(limit)},
		"offset": {strconv.Itoa(offset)},
	}
	var resp struct {
		Data []bgmSubject `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v0/search/subjects", q, reqBody, &resp); err != nil {
		return nil, err
	}
	fallbackType := subjectTypes[0]
	out := make([]DiscoverItem, 0, len(resp.Data))
	for _, s := range resp.Data {
		out = append(out, bgmSubjectToDiscoverItem(s, "search", fallbackType, 0, ""))
	}
	return out, nil
}

// GetSubject 拉取 Bangumi API v0 条目详情并映射为 domain.MediaInfo。
func (c *BangumiClient) GetSubject(ctx context.Context, subjectID int) (*domain.MediaInfo, error) {
	if subjectID <= 0 {
		return nil, errors.New("Bangumi subject_id 必须大于 0")
	}
	var s bgmSubject
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v0/subjects/%d", subjectID), nil, nil, &s); err != nil {
		return nil, err
	}
	rel := firstNonEmpty(s.Date, s.AirDate)
	eps := s.effectiveEpisodes()
	genres := extractBangumiGenres(s, 0)
	return &domain.MediaInfo{
		Source:           SourceBangumi,
		Type:             bgmMediaType(s),
		Title:            firstNonEmpty(s.NameCN, s.Name),
		OriginalTitle:    strings.TrimSpace(s.Name),
		Year:             extractYearStr(rel),
		BangumiID:        s.ID,
		Overview:         SanitizePlainTextOverview(s.Summary),
		PosterPath:       s.Images.best(),
		VoteAverage:      s.Rating.Score,
		NumberOfEpisodes: eps,
		Genres:           genres,
		ReleaseDate:      rel,
		Extra: map[string]any{
			"platform":     s.Platform,
			"bangumi_rank": s.effectiveRank(),
		},
	}, nil
}

// GetEpisodesCalendar 查询 Bangumi v0 分集列表（epType: 0=本篇, 1=SP, -1=全部）并提取单集 airdate 播出日历。
func (c *BangumiClient) GetEpisodesCalendar(ctx context.Context, subjectID int, epType int, limit, offset int) ([]EpisodeAirInfo, error) {
	if subjectID <= 0 {
		return nil, errors.New("Bangumi subject_id 必须大于 0")
	}
	if limit <= 0 {
		limit = 100
	}
	q := url.Values{
		"subject_id": {strconv.Itoa(subjectID)},
		"limit":      {strconv.Itoa(limit)},
		"offset":     {strconv.Itoa(max(0, offset))},
	}
	if epType >= 0 {
		q.Set("type", strconv.Itoa(epType))
	}
	var resp struct {
		Data []struct {
			ID       int     `json:"id"`
			Type     int     `json:"type"`
			Name     string  `json:"name"`
			NameCN   string  `json:"name_cn"`
			Sort     float64 `json:"sort"`
			Ep       float64 `json:"ep"`
			AirDate  string  `json:"airdate"`
			Duration string  `json:"duration"`
			Desc     string  `json:"desc"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v0/episodes", q, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]EpisodeAirInfo, 0, len(resp.Data))
	for _, ep := range resp.Data {
		season := 1
		if ep.Type == 1 {
			season = 0 // SP 归入第 0 季
		}
		epNum := int(ep.Ep)
		if epNum <= 0 {
			epNum = int(ep.Sort)
		}
		out = append(out, EpisodeAirInfo{
			Season:        season,
			Episode:       epNum,
			AbsoluteIndex: int(ep.Sort),
			Name:          firstNonEmpty(ep.NameCN, ep.Name),
			OriginalName:  strings.TrimSpace(ep.Name),
			Overview:      SanitizePlainTextOverview(ep.Desc),
			AirDate:       strings.TrimSpace(ep.AirDate),
			Source:        SourceBangumi,
		})
	}
	return out, nil
}

// GetDailyCalendar 获取 Bangumi 每日放送日历（周一至周日）。
func (c *BangumiClient) GetDailyCalendar(ctx context.Context) ([]BangumiCalendarDay, error) {
	var raw []struct {
		Weekday struct {
			ID int    `json:"id"`
			EN string `json:"en"`
			CN string `json:"cn"`
			JA string `json:"ja"`
		} `json:"weekday"`
		Items []bgmSubject `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/calendar", nil, nil, &raw); err != nil {
		return nil, err
	}
	days := make([]BangumiCalendarDay, 0, len(raw))
	for _, day := range raw {
		items := make([]DiscoverItem, 0, len(day.Items))
		for _, s := range day.Items {
			items = append(items, bgmSubjectToDiscoverItem(s, "calendar", 2, day.Weekday.ID, day.Weekday.CN))
		}
		days = append(days, BangumiCalendarDay{
			WeekdayID: day.Weekday.ID,
			WeekdayCN: day.Weekday.CN,
			WeekdayEN: day.Weekday.EN,
			WeekdayJA: day.Weekday.JA,
			Items:     items,
		})
	}
	return days, nil
}

// BrowseSubjects 使用 Bangumi API v0 GET /v0/subjects 按排名/日期与分类浏览番剧条目。
func (c *BangumiClient) BrowseSubjects(ctx context.Context, subjectType int, cat, sortBy string, year, limit, offset int) ([]DiscoverItem, error) {
	items, _, err := c.BrowseSubjectsWithTotal(ctx, subjectType, cat, sortBy, year, limit, offset)
	return items, err
}

// BrowseSubjectsWithTotal 使用 Bangumi API v0 GET /v0/subjects 浏览条目并返回上游分页总数 total。
func (c *BangumiClient) BrowseSubjectsWithTotal(ctx context.Context, subjectType int, cat, sortBy string, year, limit, offset int) ([]DiscoverItem, int, error) {
	res, err := c.browseSubjects(ctx, BangumiDiscoverOptions{
		SubjectType: subjectType,
		Cat:         cat,
		SortBy:      sortBy,
		Year:        year,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		return nil, 0, err
	}
	return res.Items, res.Total, nil
}

// DiscoverSubjects 按双轨路由执行 Bangumi 探索查询：
// - 搜索轨（heat/score 排序、年代区间、季度）：走 POST /v0/search/subjects（limit<=20，offset>=1000 短路，sort=rank 强制附加 rank:[">0"]）；
// - 索引轨（rank/date + 可选单年/单月/精确 cat）：走 GET /v0/subjects（默认 50/页，支持最大 50/页与完整翻页）。
func (c *BangumiClient) DiscoverSubjects(ctx context.Context, opts BangumiDiscoverOptions) (DiscoverPageResult, error) {
	if ShouldUseBangumiSearch(opts) {
		return c.searchDiscoverSubjects(ctx, opts)
	}
	return c.browseSubjects(ctx, opts)
}

func (c *BangumiClient) browseSubjects(ctx context.Context, opts BangumiDiscoverOptions) (DiscoverPageResult, error) {
	subjectType := opts.SubjectType
	if subjectType <= 0 {
		subjectType = 2 // 默认动画
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = BangumiBrowseDefaultLimit
	}
	if limit > BangumiBrowseMaxLimit {
		limit = BangumiBrowseMaxLimit
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	sortBy := strings.ToLower(strings.TrimSpace(opts.SortBy))
	if sortBy != "date" {
		sortBy = "rank"
	}
	q := url.Values{
		"type":   {strconv.Itoa(subjectType)},
		"sort":   {sortBy},
		"limit":  {strconv.Itoa(limit)},
		"offset": {strconv.Itoa(offset)},
	}
	if cVal := strings.TrimSpace(opts.Cat); cVal != "" {
		q.Set("cat", cVal)
	}
	if opts.Year > 0 {
		q.Set("year", strconv.Itoa(opts.Year))
		if opts.Month >= 1 && opts.Month <= 12 {
			q.Set("month", strconv.Itoa(opts.Month))
		}
	}
	var resp struct {
		Total int          `json:"total"`
		Data  []bgmSubject `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v0/subjects", q, nil, &resp); err != nil {
		return DiscoverPageResult{}, err
	}
	out := make([]DiscoverItem, 0, len(resp.Data))
	for _, s := range resp.Data {
		out = append(out, bgmSubjectToDiscoverItem(s, "discover", subjectType, 0, ""))
	}
	return DiscoverPageResult{
		Items:     out,
		Total:     resp.Total,
		HasTotal:  true,
		PageLimit: limit,
		MaxOffset: 0,
	}, nil
}

func (c *BangumiClient) searchDiscoverSubjects(ctx context.Context, opts BangumiDiscoverOptions) (DiscoverPageResult, error) {
	subjectType := opts.SubjectType
	if subjectType <= 0 {
		subjectType = 2 // 默认动画
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = BangumiSearchDefaultLimit
	}
	if limit > BangumiSearchMaxLimit {
		limit = BangumiSearchMaxLimit
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	// 上游 Meilisearch 硬上限：offset >= 1000 固定返回空数组，直接短路不再发无效请求。
	if offset >= BangumiSearchMaxOffset {
		return DiscoverPageResult{
			Items:     []DiscoverItem{},
			Total:     0,
			HasTotal:  false,
			PageLimit: limit,
			MaxOffset: BangumiSearchMaxOffset,
		}, nil
	}
	reqLimit := limit
	if offset+reqLimit > BangumiSearchMaxOffset {
		reqLimit = BangumiSearchMaxOffset - offset
	}

	sortBy := strings.ToLower(strings.TrimSpace(opts.SortBy))
	switch sortBy {
	case "heat", "score", "rank":
	default:
		// POST /v0/search/subjects 不支持 date 排序，安全回退为 rank
		sortBy = "rank"
	}

	filter := map[string]any{
		"type": []int{subjectType},
	}
	// 上游实测：sort="rank" 时必须附加 rank:[">0"]，防止未上榜条目（rank=0）排在最前。
	if sortBy == "rank" {
		filter["rank"] = []string{">0"}
	}
	if airDate := BuildBangumiAirDateRange(opts); len(airDate) > 0 {
		filter["air_date"] = airDate
	}
	var metaTags []string
	if catTag := bangumiCatToMetaTag(subjectType, opts.Cat); catTag != "" {
		metaTags = append(metaTags, catTag)
	}
	if len(opts.MetaTags) > 0 {
		metaTags = append(metaTags, opts.MetaTags...)
	}
	if dedupedMeta := dedupeStrings(metaTags); len(dedupedMeta) > 0 {
		filter["meta_tags"] = dedupedMeta
	}
	if dedupedTags := dedupeStrings(opts.Tags); len(dedupedTags) > 0 {
		filter["tag"] = dedupedTags
	}
	if opts.NSFW != nil {
		filter["nsfw"] = *opts.NSFW
	}

	reqBody := map[string]any{
		"keyword": "",
		"sort":    sortBy,
		"filter":  filter,
	}
	q := url.Values{
		"limit":  {strconv.Itoa(reqLimit)},
		"offset": {strconv.Itoa(offset)},
	}
	var resp struct {
		Total int          `json:"total"`
		Data  []bgmSubject `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v0/search/subjects", q, reqBody, &resp); err != nil {
		return DiscoverPageResult{}, err
	}
	out := make([]DiscoverItem, 0, len(resp.Data))
	for _, s := range resp.Data {
		out = append(out, bgmSubjectToDiscoverItem(s, "discover", subjectType, 0, ""))
	}
	return DiscoverPageResult{
		Items:     out,
		Total:     resp.Total,
		HasTotal:  true,
		PageLimit: limit,
		MaxOffset: BangumiSearchMaxOffset,
	}, nil
}
