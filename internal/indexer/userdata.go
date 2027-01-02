package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	xhtml "golang.org/x/net/html"
)

// SiteAPIError 表示站点 JSON API 在 HTTP 200 响应体中返回的业务错误，支持结构化鉴权失效判定。
type SiteAPIError struct {
	Schema string
	Code   string
	Msg    string
	Auth   bool
}

func (e *SiteAPIError) Error() string {
	if e == nil {
		return ""
	}
	prefix := strings.TrimSpace(e.Schema)
	if prefix == "" {
		prefix = "站点"
	}
	action := "接口返回业务错误"
	if e.Auth {
		action = "鉴权失败"
	}
	switch {
	case e.Code != "" && e.Msg != "":
		return fmt.Sprintf("%s %s（code %s：%s）", prefix, action, e.Code, e.Msg)
	case e.Code != "":
		return fmt.Sprintf("%s %s（code %s）", prefix, action, e.Code)
	case e.Msg != "":
		return fmt.Sprintf("%s %s（%s）", prefix, action, e.Msg)
	default:
		return fmt.Sprintf("%s %s", prefix, action)
	}
}

// AuthFailed 实现 indexer.IsAuthFailedError 的结构化鉴权错误判定接口。
func (e *SiteAPIError) AuthFailed() bool {
	return e != nil && e.Auth
}

// All24SiteSchemas 列出完整 24 套站点用户数据解析框架标识（严格对齐 moviepilot-neo SiteSchema）。
var All24SiteSchemas = []string{
	"DiscuzX",
	"Gazelle",
	"IPTorrents",
	"NexusPhp",
	"NexusProject",
	"NexusRabbit",
	"NexusHhanclub",
	"NexusAudiences",
	"Small Horse",
	"Unit3d",
	"TorrentLeech",
	"FileList",
	"TNode",
	"MTorrent",
	"Yema",
	"HDDolby",
	"Zhixing",
	"Bitpt",
	"RousiPro",
	"SunnyPT",
	"HDArea",
	"Piggo",
	"FluxTorrent",
	"ColaPT",
}

// UserDataFieldMask 以位图记录单次用户数据解析中实际匹配到的字段集合（仅内存态，不序列化）。
// 用于精确区分「明确解析出 0 / 空」与「页面结构变化/未匹配到该字段」，支撑入库前字段级残缺保护。
type UserDataFieldMask uint32

const (
	UserDataFieldUsername UserDataFieldMask = 1 << iota
	UserDataFieldUserID
	UserDataFieldUserLevel
	UserDataFieldJoinAt
	UserDataFieldBonus
	UserDataFieldUpload
	UserDataFieldDownload
	UserDataFieldRatio
	UserDataFieldSeeding
	UserDataFieldSeedingSize
	UserDataFieldLeeching
	UserDataFieldLeechingSize
	UserDataFieldMessageUnread
)

const (
	allUserDataFields UserDataFieldMask = UserDataFieldUsername |
		UserDataFieldUserID |
		UserDataFieldUserLevel |
		UserDataFieldJoinAt |
		UserDataFieldBonus |
		UserDataFieldUpload |
		UserDataFieldDownload |
		UserDataFieldRatio |
		UserDataFieldSeeding |
		UserDataFieldSeedingSize |
		UserDataFieldLeeching |
		UserDataFieldLeechingSize |
		UserDataFieldMessageUnread

	// HTML 解析路径不提取 LeechingSize，排除不支持字段避免无意义回退与日志刷屏。
	htmlSupportedUserDataFields = allUserDataFields &^ UserDataFieldLeechingSize

	// MTorrent API 路径不返回 LeechingSize 与 MessageUnread（若响应意外包含则自动并入 SupportedFields）。
	mtorrentSupportedUserDataFields = allUserDataFields &^ (UserDataFieldLeechingSize | UserDataFieldMessageUnread)
)

// SiteUserData 对应存量 siteuserdata 表与前端展示投影。
type SiteUserData struct {
	Domain                string            `json:"domain"`
	SiteName              string            `json:"name,omitempty"`
	Schema                string            `json:"schema,omitempty"`
	Username              string            `json:"username"`
	UserID                string            `json:"userid"`
	UserLevel             string            `json:"user_level"`
	JoinAt                string            `json:"join_at"`
	Bonus                 float64           `json:"bonus"`
	Upload                int64             `json:"upload"`
	Download              int64             `json:"download"`
	Ratio                 float64           `json:"ratio"`
	Seeding               int               `json:"seeding"`
	Leeching              int               `json:"leeching"`
	SeedingSize           int64             `json:"seeding_size"`
	SeedingSizeUnknown    bool              `json:"seeding_size_unknown,omitempty"`
	LeechingSize          int64             `json:"leeching_size"`
	SeedingInfo           [][]float64       `json:"seeding_info"` // API 投影二维数组 [[seeders, size], ...]
	MessageUnread         int               `json:"message_unread"`
	MessageUnreadContents [][]string        `json:"message_unread_contents,omitempty"` // 存量表契约 [[title, date, content], ...]
	ErrMsg                string            `json:"err_msg,omitempty"`
	AuthFailed            bool              `json:"auth_failed,omitempty"`
	UpdatedAt             time.Time         `json:"updated_at"`
	ParsedFields          UserDataFieldMask `json:"-"` // 本次解析明确匹配到的字段位图（仅内存态）
	SupportedFields       UserDataFieldMask `json:"-"` // 当前解析路径支持产出的字段位图（仅内存态）
	FieldPresenceKnown    bool              `json:"-"` // 标记是否启用了字段存在性追踪（解析器自动置 true）
}

// MarkParsedField 标记指定字段在本次解析中被明确匹配到（同时启用存在性追踪并纳入支持字段集合）。
func (u *SiteUserData) MarkParsedField(mask UserDataFieldMask) {
	if u == nil || mask == 0 {
		return
	}
	u.FieldPresenceKnown = true
	u.ParsedFields |= mask
	u.SupportedFields |= mask
}

// ClearParsedField 清除指定字段的已匹配标记（例如做种体积分页截断/失败回落未知态时）。
func (u *SiteUserData) ClearParsedField(mask UserDataFieldMask) {
	if u == nil || mask == 0 {
		return
	}
	u.ParsedFields &^= mask
}

// HasParsedField 判断指定字段是否在本次解析中被明确匹配到。
func (u *SiteUserData) HasParsedField(mask UserDataFieldMask) bool {
	if u == nil || mask == 0 {
		return false
	}
	return u.ParsedFields&mask == mask
}

// HasParsedPresence 返回当前结构体是否携带解析阶段产出的字段存在性信息。
func (u *SiteUserData) HasParsedPresence() bool {
	return u != nil && (u.FieldPresenceKnown || u.ParsedFields != 0)
}

// SupportsField 返回当前解析路径是否支持产出指定字段；未显式声明 SupportedFields 时默认视为支持全部字段。
func (u *SiteUserData) SupportsField(mask UserDataFieldMask) bool {
	if u == nil || mask == 0 {
		return false
	}
	if u.SupportedFields == 0 {
		return true
	}
	return u.SupportedFields&mask == mask
}

// SeedingInfoDBMap 兼容存量数据库 siteuserdata.seeding_info JSON 对象 `{}` 存储约束。
func (u SiteUserData) SeedingInfoDBMap() map[string]any {
	out := make(map[string]any, len(u.SeedingInfo))
	for i, row := range u.SeedingInfo {
		out[strconv.Itoa(i)] = row
	}
	return out
}

// UserDataParser 定义单套站点用户数据解析器接口。
type UserDataParser interface {
	Schema() string
	ParseHTMLOrJSON(body []byte, site *ResolvedSite) (*SiteUserData, error)
}

// UserDataEngine 集成全部 24 套站点用户数据解析器。
type UserDataEngine struct {
	httpClient     *http.Client
	clientMu       sync.RWMutex
	clientSelector HTTPClientSelector
	parsers        map[string]UserDataParser
	loggerMu       sync.RWMutex
	logger         *slog.Logger
}

// SetClientSelector 注入单站代理动态 HTTP 客户端选择器（支持运行期 PROXY_HOST 热更新）。
func (e *UserDataEngine) SetClientSelector(fn HTTPClientSelector) {
	if e == nil {
		return
	}
	e.clientMu.Lock()
	e.clientSelector = fn
	e.clientMu.Unlock()
}

// HasClientSelector 返回是否已注入动态 HTTP 客户端选择器。
func (e *UserDataEngine) HasClientSelector() bool {
	if e == nil {
		return false
	}
	e.clientMu.RLock()
	has := e.clientSelector != nil
	e.clientMu.RUnlock()
	return has
}

func (e *UserDataEngine) resolveClient(ctx context.Context, override *http.Client, site *ResolvedSite) *http.Client {
	if override != nil {
		return override
	}
	if e != nil {
		e.clientMu.RLock()
		sel := e.clientSelector
		e.clientMu.RUnlock()
		if sel != nil {
			useProxy := site != nil && site.Runtime.Proxy
			if cli := sel(ctx, useProxy); cli != nil {
				return cli
			}
		}
		if e.httpClient != nil {
			return e.httpClient
		}
	}
	return &http.Client{}
}

// SetLogger 注入站点用户数据刷新结构化日志记录器（由 L3 SiteChain / L4 装配）。
func (e *UserDataEngine) SetLogger(l *slog.Logger) {
	if e == nil {
		return
	}
	e.loggerMu.Lock()
	e.logger = l
	e.loggerMu.Unlock()
}

// HasLogger 返回是否已装配结构化日志记录器（供上层避免重复输出单站告警）。
func (e *UserDataEngine) HasLogger() bool {
	return e.getLogger() != nil
}

func (e *UserDataEngine) getLogger() *slog.Logger {
	if e == nil {
		return nil
	}
	e.loggerMu.RLock()
	l := e.logger
	e.loggerMu.RUnlock()
	return l
}

// NewUserDataEngine 初始化全部 24 套站点用户数据解析器。
func NewUserDataEngine(cli *http.Client) *UserDataEngine {
	if cli == nil {
		cli = &http.Client{}
	}
	e := &UserDataEngine{
		httpClient: cli,
		parsers:    make(map[string]UserDataParser, 24),
	}

	// HTML/NexusPHP 家族解析器
	htmlSchemas := []struct {
		schema   string
		bonusKey string
	}{
		{"NexusPhp", "魔力值?|Bonus|Karma|积分|積分"},
		{"NexusProject", "魔力值?|Bonus|积分|積分"},
		{"NexusRabbit", "胡萝卜|胡蘿蔔|魔力值?|Bonus"},
		{"NexusHhanclub", "憨豆|魔力值?|Bonus"},
		{"NexusAudiences", "爆米花|魔力值?|Bonus"},
		{"Small Horse", "积分|積分|魔力值?|Bonus"},
		{"DiscuzX", "积分|積分|威望|金钱|金錢"},
		{"IPTorrents", "Bonus|Points"},
		{"FileList", "FLCoins|Bonus"},
		{"TorrentLeech", "TL Points|Bonus"},
		{"Zhixing", "积分|積分|魔力值?|Bonus"},
		{"Bitpt", "积分|積分|魔力值?|Bonus"},
	}
	for _, hs := range htmlSchemas {
		e.register(&htmlUserDataParser{schemaName: hs.schema, bonusRegex: hs.bonusKey})
	}

	// JSON / API 家族解析器
	jsonSchemas := []string{
		"Unit3d",
		"Gazelle",
		"TNode",
		"MTorrent",
		"Yema",
		"HDDolby",
		"RousiPro",
		"SunnyPT",
		"HDArea",
		"Piggo",
		"FluxTorrent",
		"ColaPT",
	}
	for _, js := range jsonSchemas {
		e.register(&jsonOrHTMLUserDataParser{
			schemaName: js,
			fallback:   &htmlUserDataParser{schemaName: js, bonusRegex: "魔力|Bonus|积分|象草|豆|金币"},
		})
	}
	return e
}

func (e *UserDataEngine) register(p UserDataParser) {
	e.parsers[strings.ToLower(p.Schema())] = p
}

// RegisteredSchemas 返回已注册的全部用户数据解析器标识列表（24 套）。
func (e *UserDataEngine) RegisteredSchemas() []string {
	out := make([]string, 0, len(e.parsers))
	for _, p := range e.parsers {
		out = append(out, p.Schema())
	}
	return out
}

// htmlParseMeta 记录单次 HTML 用户数据解析的内部元数据，用于在不改变 SiteUserData 对外契约的前提下
// 精确区分「未识别到字段」与「已确认字段值为 0」，并传递首页用户栏中提取的同源辅助链接。
type htmlParseMeta struct {
	bonusParsed      bool
	bonusLabelHint   string
	seedingParsed    bool
	leechingParsed   bool
	seedingListHrefs []string
}

// ParsePayload 直接对给定响应内容（HTML 或 JSON）执行指定 schema 的用户数据解析。
func (e *UserDataEngine) ParsePayload(schema string, body []byte, site *ResolvedSite) (*SiteUserData, error) {
	data, _, err := e.parsePayloadWithMeta(schema, body, site, "")
	return data, err
}

func (e *UserDataEngine) parsePayloadWithMeta(schema string, body []byte, site *ResolvedSite, bonusLabelHint string) (*SiteUserData, htmlParseMeta, error) {
	p, ok := e.parsers[strings.ToLower(strings.TrimSpace(schema))]
	if !ok {
		p = e.parsers["nexusphp"]
	}
	parseOne := func(target UserDataParser) (*SiteUserData, htmlParseMeta, error) {
		switch tp := target.(type) {
		case *htmlUserDataParser:
			return tp.parseHTMLWithMeta(body, site, bonusLabelHint)
		case *jsonOrHTMLUserDataParser:
			return tp.parseHTMLOrJSONWithMeta(body, site, bonusLabelHint)
		default:
			d, err := target.ParseHTMLOrJSON(body, site)
			return d, htmlParseMeta{}, err
		}
	}
	data, meta, err := parseOne(p)
	if err != nil {
		// JSON 业务错误或结构化 API 错误严禁回退给 HTML 解析器吞掉
		var apiErr *SiteAPIError
		if errors.As(err, &apiErr) || strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
			return data, meta, err
		}
		// 允许非 JSON 场景失败时回退通用 NexusPhp HTML 解析
		if fallback, ok := e.parsers["nexusphp"]; ok && p != fallback {
			if fbData, fbMeta, fbErr := parseOne(fallback); fbErr == nil {
				fbData.Schema = p.Schema()
				return fbData, fbMeta, nil
			}
		}
		return data, meta, err
	}
	return data, meta, nil
}

// FetchAndParse 请求站点用户页/API 并解析为 SiteUserData（含 MTorrent 等多端点做种统计补全）。
func (e *UserDataEngine) FetchAndParse(ctx context.Context, site *ResolvedSite) (*SiteUserData, error) {
	return e.fetchAndParse(ctx, nil, site, false, true)
}

// FetchAndParseWithClient 使用指定 HTTP 客户端（为 nil 时回退默认客户端）请求站点用户页/API 并解析为 SiteUserData。
func (e *UserDataEngine) FetchAndParseWithClient(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteUserData, error) {
	return e.fetchAndParse(ctx, cli, site, false, true)
}

// FetchAndParseSilent 使用指定 HTTP 客户端静默复核站点用户数据（不输出业务级刷新失败 WARN 日志，跳过次级补全请求，供 CookieCloud 候选探测与静默测活复用）。
func (e *UserDataEngine) FetchAndParseSilent(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteUserData, error) {
	return e.fetchAndParse(ctx, cli, site, true, false)
}

// FetchAndParseProbeWithClient 仅请求主资料接口验证站点连通与鉴权有效性（跳过多端点做种明细补全，供测活接口保持低延迟与防限流）。
func (e *UserDataEngine) FetchAndParseProbeWithClient(ctx context.Context, cli *http.Client, site *ResolvedSite, quiet bool) (*SiteUserData, error) {
	return e.fetchAndParse(ctx, cli, site, quiet, false)
}

func (e *UserDataEngine) fetchAndParse(ctx context.Context, cli *http.Client, site *ResolvedSite, quiet bool, enrich bool) (*SiteUserData, error) {
	if site == nil {
		return nil, fmt.Errorf("站点配置为空")
	}
	cli = e.resolveClient(ctx, cli, site)
	startAt := time.Now()
	schema := firstNonEmpty(site.Def.Schema, "NexusPhp")
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, site.Def.Domain)
	logFail := func(status int, reason string, err error) {
		if quiet {
			return
		}
		if l := e.getLogger(); l != nil {
			attrs := []any{
				"site", siteName,
				"domain", site.Def.Domain,
				"schema", schema,
				"reason", reason,
				"span_ms", time.Since(startAt).Milliseconds(),
			}
			if status > 0 {
				attrs = append(attrs, "http_status", status)
			}
			if err != nil {
				attrs = append(attrs, "error", err.Error())
			}
			l.WarnContext(ctx, fmt.Sprintf("站点[%s]用户数据刷新失败：%s", siteName, reason), attrs...)
		}
	}

	reqTimeout := SiteRequestTimeout(site)
	reqCtx, reqCancel := context.WithTimeout(ctx, reqTimeout)
	defer reqCancel()

	targetURL, method, headers := buildUserDataRequest(site, schema)
	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, nil)
	if err != nil {
		logFail(0, "构造请求失败", err)
		return nil, err
	}
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		logFail(0, "网络请求异常", err)
		return nil, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if rerr != nil {
		logFail(resp.StatusCode, "读取响应失败", rerr)
		return nil, rerr
	}
	if !strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
		body = decodeHTMLBytesToUTF8(body, resp.Header.Get("Content-Type"), site.Def.Encoding)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		msg := fmt.Sprintf("站点鉴权失效（HTTP %d）", resp.StatusCode)
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:     site.Def.Domain,
			SiteName:   siteName,
			Schema:     schema,
			ErrMsg:     msg,
			AuthFailed: true,
			UpdatedAt:  time.Now(),
		}, &HTTPStatusError{StatusCode: resp.StatusCode, Message: msg}
	}
	if resp.StatusCode >= 400 {
		msg := fmt.Sprintf("站点返回异常状态码（HTTP %d）", resp.StatusCode)
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:    site.Def.Domain,
			SiteName:  siteName,
			Schema:    schema,
			ErrMsg:    msg,
			UpdatedAt: time.Now(),
		}, &HTTPStatusError{StatusCode: resp.StatusCode, Message: msg}
	}
	if resp.Request != nil && IsLoginRedirectURL(resp.Request.URL) {
		msg := "站点返回登录页，Cookie 可能已失效"
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:     site.Def.Domain,
			SiteName:   siteName,
			Schema:     schema,
			ErrMsg:     msg,
			AuthFailed: true,
			UpdatedAt:  time.Now(),
		}, fmt.Errorf("%s", msg)
	}
	if IsUnderChallengeHTML(resp.StatusCode, resp.Header, string(body)) {
		msg := fmt.Sprintf("站点触发人机验证/Cloudflare 质询页（HTTP %d），无法刷新用户数据", resp.StatusCode)
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:    site.Def.Domain,
			SiteName:  siteName,
			Schema:    schema,
			ErrMsg:    msg,
			UpdatedAt: time.Now(),
		}, fmt.Errorf("%s", msg)
	}
	if looksLikeLoginRedirect(string(body)) {
		msg := "站点返回登录页，Cookie 可能已失效"
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:     site.Def.Domain,
			SiteName:   siteName,
			Schema:     schema,
			ErrMsg:     msg,
			AuthFailed: true,
			UpdatedAt:  time.Now(),
		}, fmt.Errorf("%s", msg)
	}
	if strings.EqualFold(schema, "sunnypt") {
		if authFailed, envErr := checkSunnyPTEnvelope(body); envErr != nil {
			logFail(resp.StatusCode, envErr.Error(), envErr)
			return &SiteUserData{
				Domain:     site.Def.Domain,
				SiteName:   siteName,
				Schema:     schema,
				ErrMsg:     envErr.Error(),
				AuthFailed: authFailed,
				UpdatedAt:  time.Now(),
			}, envErr
		}
	}
	ud, meta, perr := e.parsePayloadWithMeta(schema, body, site, "")
	if perr != nil {
		authFailed := (ud != nil && ud.AuthFailed) || IsAuthFailedError(perr)
		logFail(resp.StatusCode, "解析用户数据失败", perr)
		if ud == nil {
			ud = &SiteUserData{
				Domain:     site.Def.Domain,
				SiteName:   siteName,
				Schema:     schema,
				ErrMsg:     perr.Error(),
				AuthFailed: authFailed,
				UpdatedAt:  time.Now(),
			}
		} else {
			if strings.TrimSpace(ud.ErrMsg) == "" {
				ud.ErrMsg = perr.Error()
			}
			if authFailed {
				ud.AuthFailed = true
			}
		}
		return ud, perr
	}
	// TJUPT v2 等渐进迁移 SPA 站点：/index.php 或 /torrents.php 命中空壳 SPA 时自动回退 /torrents.php 及 /api/v2/me
	if isEmptyUserData(ud) && (strings.HasSuffix(targetURL, "/index.php") || strings.HasSuffix(targetURL, "/torrents.php")) {
		fbUD, fbMeta, fbBody, fbAuthFailed := e.trySPAFallbackUserData(ctx, cli, site, schema, headers, targetURL)
		if fbAuthFailed {
			msg := "站点返回登录页，Cookie 可能已失效"
			logFail(resp.StatusCode, msg, nil)
			return &SiteUserData{
				Domain:     site.Def.Domain,
				SiteName:   siteName,
				Schema:     schema,
				ErrMsg:     msg,
				AuthFailed: true,
				UpdatedAt:  time.Now(),
			}, fmt.Errorf("%s", msg)
		}
		if fbUD != nil {
			ud = fbUD
			meta = fbMeta
			if len(fbBody) > 0 {
				body = fbBody
			}
		} else if looksLikeSPAShell(string(body)) {
			msg := "站点返回新版 SPA 空壳页面，未解析到有效用户数据（请检查 Cookie 是否有效）"
			logFail(resp.StatusCode, msg, nil)
			return &SiteUserData{
				Domain:    site.Def.Domain,
				SiteName:  siteName,
				Schema:    schema,
				ErrMsg:    msg,
				UpdatedAt: time.Now(),
			}, fmt.Errorf("%s", msg)
		}
	}
	// 兜底防清零：若经解析与回退后仍未提取到任何有效用户信息（如异常维护页/拦截页返回 HTTP 200），
	// 严禁按成功返回全零结果以免覆盖历史流量统计或误清零哨兵故障计数。
	if isEmptyUserData(ud) {
		msg := "站点返回异常页面，未提取到有效用户信息"
		logFail(resp.StatusCode, msg, nil)
		return &SiteUserData{
			Domain:    site.Def.Domain,
			SiteName:  siteName,
			Schema:    schema,
			ErrMsg:    msg,
			UpdatedAt: time.Now(),
		}, fmt.Errorf("%s", msg)
	}
	// MTorrent (M-Team) 的 /api/member/profile 仅返回上传/下载/魔力/分享率，不含做种数与保种体积；
	// 完整刷新模式补调 /api/tracker/myPeerStatus（实时做种/下载数）与 /api/member/getUserTorrentList（保种体积与明细）。
	if enrich && strings.EqualFold(schema, "mtorrent") && ud != nil && !ud.AuthFailed {
		e.enrichMTorrentSeedingData(ctx, cli, site, headers, ud)
	}
	// NexusPHP 等 HTML 站点首页（/index.php）通常不含注册日期（join_at）与做种总体积（seeding_size），
	// 完整刷新模式下按需以最小补充请求补齐 userdetails.php 与 getusertorrentlistajax.php，测活探针（enrich=false）跳过。
	if enrich && ud != nil && !ud.AuthFailed && !strings.HasPrefix(strings.TrimSpace(string(body)), "{") && e.isNexusPHPHTMLFamily(schema, body) {
		e.enrichNexusPHPUserData(ctx, cli, site, schema, targetURL, headers, ud, meta)
	}
	if l := e.getLogger(); l != nil && ud != nil {
		l.DebugContext(ctx, fmt.Sprintf("站点[%s]用户数据刷新成功", siteName),
			"site", siteName, "domain", site.Def.Domain, "schema", schema,
			"seeding", ud.Seeding, "span_ms", time.Since(startAt).Milliseconds())
	}
	return ud, nil
}

const (
	mtorrentSeedingPageSize = 200
	mtorrentMaxSeedingPages = 10
)

var (
	mtorrentRateLimitRetryDelay = 1500 * time.Millisecond
	mtorrentSeedingPageDelay    = 1200 * time.Millisecond
)

var mteamSysRoleNames = map[string]string{
	"1":  "User",
	"2":  "Power User",
	"3":  "Elite User",
	"4":  "Crazy User",
	"5":  "Insane User",
	"6":  "Veteran User",
	"7":  "Extreme User",
	"8":  "Ultimate User",
	"9":  "Nexus Master",
	"10": "VIP",
	"11": "Retiree",
	"12": "Uploader",
	"13": "Moderator",
	"14": "Administrator",
	"15": "Sysop",
	"16": "Staff",
	"17": "Offer memberStaff",
	"18": "Bet memberStaff",
}

func resolveMTorrentAPIBase(site *ResolvedSite) string {
	if site == nil {
		return "https://api.m-team.cc/api"
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain, "m-team.cc")
	return strings.TrimRight(firstNonEmpty(site.Def.APIURL, "https://api."+dom+"/api"), "/")
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (e *UserDataEngine) postMTorrentJSON(ctx context.Context, cli *http.Client, site *ResolvedSite, endpointURL string, baseHeaders map[string]string, payload any) (map[string]any, error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	timeout := SiteRequestTimeout(site)
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if !sleepWithContext(ctx, mtorrentRateLimitRetryDelay) {
				return nil, ctx.Err()
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(rawPayload))
		if rerr != nil {
			cancel()
			return nil, rerr
		}
		for k, v := range baseHeaders {
			if strings.TrimSpace(v) != "" {
				req.Header.Set(k, v)
			}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/plain, */*")

		resp, derr := cli.Do(req)
		if derr != nil {
			cancel()
			return nil, derr
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		statusCode := resp.StatusCode
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, readErr
		}
		if statusCode == http.StatusTooManyRequests {
			if attempt == 0 {
				continue
			}
			return nil, fmt.Errorf("HTTP %d", statusCode)
		}
		if statusCode < 200 || statusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d", statusCode)
		}
		var env map[string]any
		if uerr := json.Unmarshal(body, &env); uerr != nil {
			return nil, uerr
		}
		codeStr := normalizeMTorrentRespCode(env["code"])
		if codeStr == "4" {
			// M-Team 业务限流码 4（請求過於頻繁），退避后重试一次
			if attempt == 0 {
				continue
			}
			return nil, fmt.Errorf("M-Team 限流（code 4）")
		}
		if codeStr != "" && codeStr != "0" && !strings.EqualFold(codeStr, "success") && !strings.EqualFold(codeStr, "ok") {
			return nil, fmt.Errorf("M-Team 业务码 %s", codeStr)
		}
		data, _ := env["data"].(map[string]any)
		return data, nil
	}
	return nil, fmt.Errorf("M-Team 辅助接口重试耗尽")
}

func (e *UserDataEngine) enrichMTorrentSeedingData(ctx context.Context, cli *http.Client, site *ResolvedSite, headers map[string]string, ud *SiteUserData) {
	if ud == nil || cli == nil || ctx.Err() != nil {
		return
	}
	apiBase := resolveMTorrentAPIBase(site)
	siteName := firstNonEmpty(ud.SiteName, site.Def.Domain)

	// 1. 优先拉取 /tracker/myPeerStatus 获取实时做种数与下载数（与站点页头「當前活動」同源）
	peerStatusOK := false
	peerReq := map[string]any{}
	if strings.TrimSpace(ud.UserID) != "" {
		peerReq["uid"] = strings.TrimSpace(ud.UserID)
	}
	if data, err := e.postMTorrentJSON(ctx, cli, site, apiBase+"/tracker/myPeerStatus", headers, peerReq); err == nil && data != nil {
		if v := firstAny(data["seeder"], data["seederCount"]); v != nil {
			if sv, ok := parseJSONIntChecked(v); ok {
				ud.Seeding = sv
				ud.MarkParsedField(UserDataFieldSeeding)
				peerStatusOK = true
			}
		}
		if v := firstAny(data["leecher"], data["leecherCount"]); v != nil {
			if lv, ok := parseJSONIntChecked(v); ok {
				ud.Leeching = lv
				ud.MarkParsedField(UserDataFieldLeeching)
			}
		}
	} else if err != nil {
		if l := e.getLogger(); l != nil {
			l.DebugContext(ctx, fmt.Sprintf("站点[%s]补全 MTorrent 做种状态跳过: %v", siteName, err), "site", siteName, "domain", site.Def.Domain)
		}
	}

	// 若实时做种状态明确返回 0，则无需再拉取做种明细列表，且可确认为 0 做种体积
	if peerStatusOK && ud.Seeding == 0 {
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
		return
	}
	uidStr := strings.TrimSpace(ud.UserID)
	if uidStr == "" {
		return
	}
	var uidParam any = uidStr
	if uidNum, err := strconv.ParseInt(uidStr, 10, 64); err == nil && uidNum > 0 {
		uidParam = uidNum
	}

	// 2. 分页拉取 /member/getUserTorrentList (type=SEEDING) 计算精确保种体积，并在 myPeerStatus 失败时兜底做种数
	var (
		totalSize   int64
		rowCount    int
		reportedTot int
		seedingInfo = make([][]float64, 0, 32)
		completed   = true
	)
	for page := 1; page <= mtorrentMaxSeedingPages; page++ {
		if page > 1 && !sleepWithContext(ctx, mtorrentSeedingPageDelay) {
			completed = false
			break
		}
		data, err := e.postMTorrentJSON(ctx, cli, site, apiBase+"/member/getUserTorrentList", headers, map[string]any{
			"userid":     uidParam,
			"type":       "SEEDING",
			"pageNumber": page,
			"pageSize":   mtorrentSeedingPageSize,
		})
		if err != nil || data == nil {
			if err != nil {
				if l := e.getLogger(); l != nil {
					l.DebugContext(ctx, fmt.Sprintf("站点[%s]补全 MTorrent 做种列表第 %d 页跳过: %v", siteName, page, err), "site", siteName, "domain", site.Def.Domain)
				}
			}
			completed = false
			break
		}
		if t := jsonInt(data["total"]); t > reportedTot {
			reportedTot = t
		}
		totalPages := jsonInt(data["totalPages"])
		rows, _ := data["data"].([]any)
		for _, item := range rows {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			torrent, _ := m["torrent"].(map[string]any)
			if torrent == nil {
				continue
			}
			sz := parseBytesOrNum(torrent["size"])
			var seeders int
			if st, ok := torrent["status"].(map[string]any); ok {
				seeders = jsonInt(st["seeders"])
			}
			if seeders == 0 {
				seeders = jsonInt(torrent["source"])
			}
			totalSize += sz
			rowCount++
			seedingInfo = append(seedingInfo, []float64{float64(seeders), float64(sz)})
		}
		if len(rows) == 0 || (totalPages > 0 && page >= totalPages) || (totalPages == 0 && len(rows) < mtorrentSeedingPageSize) {
			break
		}
		if page == mtorrentMaxSeedingPages {
			// 超过单次刷新页数上限（2000 种子），不将半截体积写入 SeedingSize
			completed = false
		}
	}
	if !peerStatusOK || ud.Seeding == 0 {
		if reportedTot > 0 {
			ud.Seeding = reportedTot
			ud.MarkParsedField(UserDataFieldSeeding)
		} else if completed && rowCount > 0 {
			ud.Seeding = rowCount
			ud.MarkParsedField(UserDataFieldSeeding)
		} else if completed && !peerStatusOK && reportedTot == 0 && rowCount == 0 {
			ud.Seeding = 0
			ud.MarkParsedField(UserDataFieldSeeding)
		}
	}
	if completed && (totalSize > 0 || len(seedingInfo) > 0) {
		ud.SeedingSize = totalSize
		ud.SeedingInfo = seedingInfo
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
	} else if completed && ud.HasParsedField(UserDataFieldSeeding) && ud.Seeding == 0 {
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
	} else if !completed && ud.Seeding > 0 && ud.SeedingSize == 0 {
		ud.SeedingSizeUnknown = true
		ud.ClearParsedField(UserDataFieldSeedingSize)
	}
}

const (
	nexusPHPMaxSeedingPages     = 10
	nexusPHPMaxSeedingListPages = 20
)

type ajaxSeedingStatus int

const (
	ajaxSeedingFailed ajaxSeedingStatus = iota
	ajaxSeedingOK
	ajaxSeedingFallback
)

var (
	nexusPHPSeedingPageDelay = 200 * time.Millisecond
)

// isNexusPHPHTMLFamily 基于通用协议架构与解析器路由判断站点是否适用 NexusPHP HTML 辅助补全，
// 严禁硬编码私有站点名：排除已知非 NexusPHP/纯 API 通用架构后，放行标准 Nexus*、空 schema、通用 HTML 解析路径及含 userdetails.php 的页面。
func (e *UserDataEngine) isNexusPHPHTMLFamily(schema string, body []byte) bool {
	low := strings.ToLower(strings.TrimSpace(schema))
	if strings.HasSuffix(low, "_api") || strings.HasSuffix(low, "-api") {
		return false
	}
	switch low {
	case "mtorrent", "unit3d", "gazelle", "torznab", "tnode",
		"discuzx", "iptorrents", "torrentleech", "filelist", "filelists":
		return false
	}
	if low == "" || strings.HasPrefix(low, "nexus") {
		return true
	}
	if e != nil && len(e.parsers) > 0 {
		if p, ok := e.parsers[low]; ok {
			if _, isHTML := p.(*htmlUserDataParser); isHTML {
				return true
			}
		} else {
			// 未在注册表显式声明的未知自定义 HTML 变体默认回退至通用 NexusPHP 解析
			return true
		}
	}
	// 对兼容型解析器（如 JSON/HTML 双模站点实际返回 HTML 页），按 NexusPHP 标准用户详情链接特征识别
	return reUserIDHref.Match(body)
}

func isPrivateOrLoopbackHostIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// RFC 6598 CGNAT 100.64.0.0/10
	if len(ip) == 4 && ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 {
		return true
	}
	return false
}

// buildSameOriginAuxClient 构造用于站点内部辅助页面请求的同源安全 HTTP 客户端，
// 防止恶意重定向把 Cookie 泄露到第三方主机、降级协议或跳入内网 SSRF 地址。
func buildSameOriginAuxClient(baseCli *http.Client, primaryURL *url.URL) *http.Client {
	if baseCli == nil {
		baseCli = &http.Client{}
	}
	primaryIsLoopback := false
	if primaryURL != nil {
		h := strings.ToLower(strings.TrimSpace(primaryURL.Hostname()))
		if h == "localhost" {
			primaryIsLoopback = true
		} else if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			primaryIsLoopback = true
		}
	}
	cp := *baseCli
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return fmt.Errorf("辅助页面重定向次数超限")
		}
		if req == nil || req.URL == nil || primaryURL == nil {
			return fmt.Errorf("辅助页面重定向地址非法")
		}
		if req.URL.User != nil {
			return fmt.Errorf("辅助页面禁止携带 userinfo")
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("辅助页面禁止非 http(s) 协议")
		}
		if strings.EqualFold(primaryURL.Scheme, "https") && scheme != "https" {
			return fmt.Errorf("辅助页面禁止 HTTPS 降级重定向")
		}
		if !strings.EqualFold(req.URL.Host, primaryURL.Host) {
			return fmt.Errorf("辅助页面禁止跨域重定向")
		}
		if !primaryIsLoopback {
			if ip := net.ParseIP(req.URL.Hostname()); ip != nil && isPrivateOrLoopbackHostIP(ip) {
				return fmt.Errorf("辅助页面禁止重定向至受限地址")
			}
		}
		return nil
	}
	return &cp
}

func validateSameOriginAuxURL(rawURL string, primaryURL *url.URL) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("辅助请求 URL 非法")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("辅助请求协议不受支持")
	}
	if primaryURL != nil {
		if !strings.EqualFold(u.Scheme, primaryURL.Scheme) || !strings.EqualFold(u.Host, primaryURL.Host) {
			return nil, fmt.Errorf("辅助请求必须与站点主地址严格同源")
		}
	}
	return u, nil
}

func (e *UserDataEngine) fetchSameOriginHTML(ctx context.Context, auxCli *http.Client, site *ResolvedSite, primaryURL *url.URL, rawURL string, headers map[string]string) ([]byte, error) {
	if _, err := validateSameOriginAuxURL(rawURL, primaryURL); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := auxCli.Do(req)
	if err != nil {
		return nil, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	finalURL := resp.Request.URL
	statusCode := resp.StatusCode
	contentType := resp.Header.Get("Content-Type")
	respHeaders := resp.Header
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, rerr
	}
	if statusCode != http.StatusOK {
		return nil, &HTTPStatusError{StatusCode: statusCode, Message: fmt.Sprintf("HTTP %d", statusCode)}
	}
	body = decodeHTMLBytesToUTF8(body, contentType, site.Def.Encoding)
	bodyStr := string(body)
	if IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(bodyStr) || IsUnderChallengeHTML(statusCode, respHeaders, bodyStr) {
		return nil, fmt.Errorf("辅助页面返回登录页或人机质询")
	}
	return body, nil
}

// enrichNexusPHPUserData 按需为 NexusPHP HTML 站点补齐 join_at、user_level、bonus 与 seeding_size：
//  1. 仅当缺少 join_at、user_level、首页未识别魔力字段或做种体积未知且存在有效 UserID 时才请求 userdetails.php?id=<uid>；
//  2. 若 userdetails.php 仍未包含总做种体积且需要做种体积（或首页/详情均未识别做种数），再拉取 getusertorrentlistajax.php?userid=<uid>&type=seeding；
//  3. 若 getusertorrentlistajax.php 返回 HTTP 200 空体或无可用结构且站点做种数 > 0，回退分页抓取同源做种列表页（torrents.php?...mytorrent=seeding...）；
//  4. 遇到分页截断、页面非预期或中途请求失败时严禁将半截累加值写入 SeedingSize，而是标记 SeedingSizeUnknown=true。
func (e *UserDataEngine) enrichNexusPHPUserData(ctx context.Context, cli *http.Client, site *ResolvedSite, schema, primaryRawURL string, headers map[string]string, ud *SiteUserData, meta htmlParseMeta) {
	if ud == nil || cli == nil || ctx.Err() != nil {
		return
	}
	uid := strings.TrimSpace(ud.UserID)
	if uid == "" {
		if ud.Seeding > 0 && ud.SeedingSize == 0 {
			ud.SeedingSizeUnknown = true
			ud.ClearParsedField(UserDataFieldSeedingSize)
		}
		return
	}
	primaryURL, err := url.Parse(strings.TrimSpace(primaryRawURL))
	if err != nil || primaryURL == nil || primaryURL.Host == "" {
		if ud.Seeding > 0 && ud.SeedingSize == 0 {
			ud.SeedingSizeUnknown = true
			ud.ClearParsedField(UserDataFieldSeedingSize)
		}
		return
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		base = primaryURL.Scheme + "://" + primaryURL.Host
	}
	// 若 base 与 primaryURL 不同源（例如单测或自定义镜像），以 primaryURL 的 origin 为准保证同源校验通过
	if bu, berr := url.Parse(base); berr != nil || !strings.EqualFold(bu.Scheme, primaryURL.Scheme) || !strings.EqualFold(bu.Host, primaryURL.Host) {
		base = primaryURL.Scheme + "://" + primaryURL.Host
	}
	auxCli := buildSameOriginAuxClient(cli, primaryURL)

	needJoinAt := strings.TrimSpace(ud.JoinAt) == ""
	needLevel := strings.TrimSpace(ud.UserLevel) == "" || isNumericString(ud.UserLevel)
	needBonus := !meta.bonusParsed
	needSeedingSize := ud.Seeding > 0 && ud.SeedingSize == 0

	// 1. 仅在缺少任一字段且当前主页面不是 userdetails.php 时请求 userdetails.php?id=<uid>
	if (needJoinAt || needLevel || needBonus || needSeedingSize) && !strings.Contains(strings.ToLower(primaryURL.Path), "userdetails.php") {
		detailURL := base + "/userdetails.php?id=" + url.QueryEscape(uid)
		if detailBody, derr := e.fetchSameOriginHTML(ctx, auxCli, site, primaryURL, detailURL, headers); derr == nil && len(detailBody) > 0 {
			if extra, extraMeta, perr := e.parsePayloadWithMeta(schema, detailBody, site, meta.bonusLabelHint); perr == nil && extra != nil {
				if strings.TrimSpace(ud.JoinAt) == "" && strings.TrimSpace(extra.JoinAt) != "" {
					ud.JoinAt = extra.JoinAt
					ud.MarkParsedField(UserDataFieldJoinAt)
				}
				if extra.UserLevel != "" && (strings.TrimSpace(ud.UserLevel) == "" || isNumericString(ud.UserLevel)) {
					ud.UserLevel = extra.UserLevel
					ud.MarkParsedField(UserDataFieldUserLevel)
				}
				if !meta.bonusParsed && extraMeta.bonusParsed {
					ud.Bonus = extra.Bonus
					meta.bonusParsed = true
					ud.MarkParsedField(UserDataFieldBonus)
				}
				if !meta.seedingParsed && extraMeta.seedingParsed {
					ud.Seeding = extra.Seeding
					meta.seedingParsed = true
					ud.MarkParsedField(UserDataFieldSeeding)
				}
				if !meta.leechingParsed && extraMeta.leechingParsed {
					ud.Leeching = extra.Leeching
					meta.leechingParsed = true
					ud.MarkParsedField(UserDataFieldLeeching)
				}
				if len(meta.seedingListHrefs) == 0 && len(extraMeta.seedingListHrefs) > 0 {
					meta.seedingListHrefs = extraMeta.seedingListHrefs
				}
				if ud.SeedingSize == 0 && extra.SeedingSize > 0 {
					ud.SeedingSize = extra.SeedingSize
					ud.SeedingSizeUnknown = false
					ud.MarkParsedField(UserDataFieldSeedingSize)
				}
				if len(ud.SeedingInfo) == 0 && len(extra.SeedingInfo) > 0 {
					ud.SeedingInfo = extra.SeedingInfo
				}
			}
		}
	}

	// 若已明确解析到 0 做种，无需请求做种列表接口，明确标记 SeedingSizeKnown（即 SeedingSizeUnknown=false）
	if meta.seedingParsed && ud.Seeding <= 0 {
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
		return
	}
	if ud.SeedingSize > 0 {
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
		return
	}

	// 2. 分页拉取 getusertorrentlistajax.php?userid=<uid>&type=seeding 汇总真实做种体积
	totalSize, seedingInfo, summaryCount, hasSummaryCount, status := e.fetchNexusPHPSeedingSize(ctx, auxCli, site, primaryURL, base, uid, headers)
	if hasSummaryCount && (!meta.seedingParsed || ud.Seeding != summaryCount) {
		// 仅采信汇总行中明确给出的总条数，绝不将单页截断行数误作总数
		ud.Seeding = summaryCount
		meta.seedingParsed = true
		ud.MarkParsedField(UserDataFieldSeeding)
	}

	switch status {
	case ajaxSeedingOK:
		if ud.Seeding <= 0 {
			ud.SeedingSize = 0
			ud.SeedingSizeUnknown = false
			ud.MarkParsedField(UserDataFieldSeedingSize)
			return
		}
		if totalSize == 0 && len(seedingInfo) == 0 {
			ud.SeedingSize = 0
			ud.SeedingSizeUnknown = true
			ud.ClearParsedField(UserDataFieldSeedingSize)
			return
		}
		ud.SeedingSize = totalSize
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
		if len(seedingInfo) > 0 {
			ud.SeedingInfo = seedingInfo
		}
		return
	case ajaxSeedingFallback:
		if ud.Seeding <= 0 {
			ud.SeedingSize = 0
			ud.SeedingSizeUnknown = false
			ud.MarkParsedField(UserDataFieldSeedingSize)
			return
		}
		// 3. ajax 返回 HTTP 200 空体或无可用结构且站点做种数 > 0：回退抓取同源做种列表页
		fbSize, fbInfo, ok := e.fetchNexusPHPSeedingListFallback(ctx, auxCli, site, primaryURL, base, meta.seedingListHrefs, ud.Seeding, headers)
		if !ok || fbSize <= 0 {
			ud.SeedingSize = 0
			ud.SeedingSizeUnknown = true
			ud.ClearParsedField(UserDataFieldSeedingSize)
			return
		}
		ud.SeedingSize = fbSize
		ud.SeedingSizeUnknown = false
		ud.MarkParsedField(UserDataFieldSeedingSize)
		if len(fbInfo) > 0 {
			ud.SeedingInfo = fbInfo
		}
		return
	default:
		if ud.Seeding <= 0 && !meta.seedingParsed {
			ud.SeedingSize = 0
			ud.SeedingSizeUnknown = false
			ud.ClearParsedField(UserDataFieldSeedingSize)
			return
		}
		// 分页截断或中途失败：严禁写入半截累加值，保持 0 并显式标记未知
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = true
		ud.ClearParsedField(UserDataFieldSeedingSize)
		return
	}
}

func (e *UserDataEngine) fetchNexusPHPSeedingSize(
	ctx context.Context,
	auxCli *http.Client,
	site *ResolvedSite,
	primaryURL *url.URL,
	base, uid string,
	headers map[string]string,
) (int64, [][]float64, int, bool, ajaxSeedingStatus) {
	var (
		totalSize       int64
		seedingInfo     = make([][]float64, 0, 32)
		parsedAny       bool
		summaryCount    int
		hasSummaryCount bool
		curPage         = 0
		visitedPage     = make(map[int]bool)
	)

	for pageCount := 1; pageCount <= nexusPHPMaxSeedingPages; pageCount++ {
		if pageCount > 1 && !sleepWithContext(ctx, nexusPHPSeedingPageDelay) {
			return 0, nil, 0, false, ajaxSeedingFailed
		}
		visitedPage[curPage] = true

		ajaxURL := base + "/getusertorrentlistajax.php?userid=" + url.QueryEscape(uid) + "&type=seeding"
		if curPage > 0 {
			ajaxURL += "&page=" + strconv.Itoa(curPage)
		}
		body, err := e.fetchSameOriginHTML(ctx, auxCli, site, primaryURL, ajaxURL, headers)
		if err != nil {
			if l := e.getLogger(); l != nil {
				l.DebugContext(ctx, fmt.Sprintf("站点[%s]补全 NexusPHP 做种列表第 %d 页失败: %v",
					firstNonEmpty(site.Runtime.Name, site.Def.Domain), pageCount, err),
					"domain", site.Def.Domain, "page", curPage)
			}
			return 0, nil, 0, false, ajaxSeedingFailed
		}

		bodyStr := string(body)
		if pageCount == 1 && strings.TrimSpace(bodyStr) == "" {
			return 0, nil, 0, false, ajaxSeedingFallback
		}

		// 若站点直接给出做种总体积汇总文本（如「121 条记录 | 总大小：3.271 TB」），直接采信精确总体积并按需同步总条数
		if pageCount == 1 {
			sumBytes, cnt, hasCnt, ok := extractAjaxSeedingSummaryFromHTML(bodyStr)
			if hasCnt {
				summaryCount = cnt
				hasSummaryCount = true
			}
			if ok && (sumBytes > 0 || (hasCnt && cnt == 0)) {
				return sumBytes, nil, summaryCount, hasSummaryCount, ajaxSeedingOK
			}
		}

		pageSize, pageRows, pageInfo, emptyConfirmed := parseNexusPHPSeedingTableHTML(bodyStr)
		if pageRows > 0 {
			parsedAny = true
			totalSize += pageSize
			seedingInfo = append(seedingInfo, pageInfo...)
		} else if pageCount == 1 && emptyConfirmed {
			return 0, [][]float64{}, summaryCount, hasSummaryCount, ajaxSeedingOK
		} else if pageCount == 1 {
			// HTTP 200 但首页既无汇总、无种子行也无明确空列表提示，允许进入通用做种列表页回退
			return 0, nil, summaryCount, hasSummaryCount, ajaxSeedingFallback
		}

		nextPage, hasNext := detectNexusPHPNextSeedingPage(bodyStr, curPage, visitedPage)
		if !hasNext {
			if !parsedAny {
				return 0, nil, summaryCount, hasSummaryCount, ajaxSeedingFailed
			}
			return totalSize, seedingInfo, summaryCount, hasSummaryCount, ajaxSeedingOK
		}
		if pageCount == nexusPHPMaxSeedingPages {
			// 达到最大分页上限但仍存在未读取的后续页：发生截断，严禁写入半截累加值！
			return 0, nil, summaryCount, hasSummaryCount, ajaxSeedingFailed
		}
		curPage = nextPage
	}
	return 0, nil, summaryCount, hasSummaryCount, ajaxSeedingFailed
}

// fetchNexusPHPSeedingListFallback 在 getusertorrentlistajax.php 返回 HTTP 200 空体或无可用结构时，
// 回退抓取同源做种列表页（优先复用首页用户栏的 mytorrent=seeding 链接，否则回退标准路径），
// 累加 tr[data-torrent-row="1"] 的 data-size-bytes 精确字节数并严格执行 Fail-Closed 保护。
func (e *UserDataEngine) fetchNexusPHPSeedingListFallback(
	ctx context.Context,
	auxCli *http.Client,
	site *ResolvedSite,
	primaryURL *url.URL,
	base string,
	userbarSeedingHrefs []string,
	expectedSeeding int,
	headers map[string]string,
) (int64, [][]float64, bool) {
	startURL := resolveSeedingListEntryURL(primaryURL, base, userbarSeedingHrefs)
	if startURL == nil {
		return 0, nil, false
	}

	var (
		totalSize    int64
		seedingInfo  = make([][]float64, 0, 64)
		seenIDs      = make(map[string]bool)
		visitedPages = make(map[int]bool)
		curPage      = extractURLPageNumber(startURL)
		curURL       = startURL.String()
		explicitMode bool
		addedTotal   int
	)

	for pageCount := 1; pageCount <= nexusPHPMaxSeedingListPages; pageCount++ {
		if pageCount > 1 && !sleepWithContext(ctx, nexusPHPSeedingPageDelay) {
			return 0, nil, false
		}
		visitedPages[curPage] = true

		body, err := e.fetchSameOriginHTML(ctx, auxCli, site, primaryURL, curURL, headers)
		if err != nil {
			if l := e.getLogger(); l != nil {
				l.DebugContext(ctx, fmt.Sprintf("站点[%s]回退抓取做种列表第 %d 页失败: %v",
					firstNonEmpty(site.Runtime.Name, site.Def.Domain), pageCount, err),
					"domain", site.Def.Domain, "page", curPage)
			}
			return 0, nil, false
		}

		pageBytes, matchedRows, newAdded, pageInfo := parseStructuredSeedingListPage(body, seenIDs)
		if pageCount == 1 && matchedRows == 0 {
			// 首页无任何 data-torrent-row="1" 结构化行，属于非预期页面，严格 Fail-Closed
			return 0, nil, false
		}
		if newAdded > 0 {
			totalSize += pageBytes
			addedTotal += newAdded
			seedingInfo = append(seedingInfo, pageInfo...)
		}

		nextPage, nextURL, hasAnyPager, hasNext := detectStructuredSeedingListNextPage(body, primaryURL, curURL, curPage, visitedPages)
		if pageCount == 1 && hasAnyPager {
			explicitMode = true
		}

		if hasNext {
			if pageCount == nexusPHPMaxSeedingListPages {
				// 触及最大分页上限但仍有未读取的下一页：Fail-Closed，严禁写入半截体积
				return 0, nil, false
			}
			curPage = nextPage
			curURL = nextURL
			continue
		}

		if explicitMode || hasAnyPager {
			// 页面存在显式分页导航且已无更大页码，正常结束
			if totalSize <= 0 || addedTotal == 0 {
				return 0, nil, false
			}
			return totalSize, seedingInfo, true
		}

		// 页面未渲染显式 page= 分页链接时的递增探测策略：
		// 若本页已无新增行，或已满足站点声明做种数，则正常收敛结束
		if newAdded == 0 || (expectedSeeding > 0 && addedTotal >= expectedSeeding) {
			if totalSize <= 0 || addedTotal == 0 {
				return 0, nil, false
			}
			return totalSize, seedingInfo, true
		}
		if pageCount == nexusPHPMaxSeedingListPages {
			// 触及分页上限仍有新增行且未收敛，Fail-Closed
			return 0, nil, false
		}
		nextInc := curPage + 1
		if visitedPages[nextInc] {
			return 0, nil, false
		}
		incURL, ok := buildSeedingListPageURL(startURL, primaryURL, nextInc)
		if !ok {
			return 0, nil, false
		}
		curPage = nextInc
		curURL = incURL
	}
	return 0, nil, false
}

func resolveSeedingListEntryURL(primaryURL *url.URL, base string, userbarHrefs []string) *url.URL {
	for _, rawHref := range userbarHrefs {
		if href := strings.TrimSpace(html.UnescapeString(rawHref)); href != "" && primaryURL != nil {
			if ref, err := url.Parse(href); err == nil && ref != nil {
				resolved := primaryURL.ResolveReference(ref)
				if valid, verr := validateSameOriginAuxURL(resolved.String(), primaryURL); verr == nil {
					if isSeedingListURL(valid) {
						return valid
					}
				}
			}
		}
	}
	fallbackRaw := strings.TrimRight(base, "/") + "/torrents.php?mytorrent=seeding&incldead=0&spstate=0&page=0"
	valid, err := validateSameOriginAuxURL(fallbackRaw, primaryURL)
	if err != nil {
		return nil
	}
	return valid
}

func isSeedingListURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(u.Path)), "/torrents.php") &&
		!strings.EqualFold(strings.TrimSpace(u.Path), "torrents.php") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(u.Query().Get("mytorrent")), "seeding")
}

func extractURLPageNumber(u *url.URL) int {
	if u == nil {
		return 0
	}
	p, err := strconv.Atoi(strings.TrimSpace(u.Query().Get("page")))
	if err != nil || p < 0 {
		return 0
	}
	return p
}

func buildSeedingListPageURL(baseEntry, primaryURL *url.URL, page int) (string, bool) {
	if baseEntry == nil || page < 0 {
		return "", false
	}
	cp := *baseEntry
	q := cp.Query()
	if q.Get("mytorrent") == "" {
		q.Set("mytorrent", "seeding")
	}
	q.Set("page", strconv.Itoa(page))
	cp.RawQuery = q.Encode()
	cp.Fragment = ""
	valid, err := validateSameOriginAuxURL(cp.String(), primaryURL)
	if err != nil {
		return "", false
	}
	return valid.String(), true
}

// parseStructuredSeedingListPage 解析新版做种列表页中的 tr[data-torrent-row="1"]，
// 读取精确字节数 data-size-bytes，按 data-progress 过滤完成态，按 data-torrent-id 去重。
func parseStructuredSeedingListPage(body []byte, seenIDs map[string]bool) (totalBytes int64, matchedRows int, newAdded int, seedingInfo [][]float64) {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil || doc == nil {
		return 0, 0, 0, nil
	}
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "tr") {
			var (
				rowFlag     string
				torrentID   string
				sizeBytes   string
				seedersStr  string
				progressStr string
				hasProgress bool
			)
			for _, a := range n.Attr {
				switch strings.ToLower(strings.TrimSpace(a.Key)) {
				case "data-torrent-row":
					rowFlag = strings.TrimSpace(a.Val)
				case "data-torrent-id":
					torrentID = strings.TrimSpace(a.Val)
				case "data-size-bytes":
					sizeBytes = strings.TrimSpace(a.Val)
				case "data-seeders":
					seedersStr = strings.TrimSpace(a.Val)
				case "data-progress":
					progressStr = strings.TrimSpace(a.Val)
					hasProgress = true
				}
			}
			if rowFlag == "1" {
				matchedRows++
				sz, perr := strconv.ParseInt(strings.ReplaceAll(sizeBytes, ",", ""), 10, 64)
				if perr == nil && sz > 0 {
					completed := true
					if hasProgress && progressStr != "" {
						cleanProg := strings.TrimSpace(strings.TrimSuffix(progressStr, "%"))
						if prog, ferr := strconv.ParseFloat(cleanProg, 64); ferr != nil || prog < 99.999 {
							completed = false
						}
					}
					if completed {
						if torrentID != "" {
							if seenIDs[torrentID] {
								goto nextChildren
							}
							seenIDs[torrentID] = true
						}
						seeders, _ := strconv.Atoi(strings.ReplaceAll(seedersStr, ",", ""))
						totalBytes += sz
						newAdded++
						seedingInfo = append(seedingInfo, []float64{float64(seeders), float64(sz)})
					}
				}
			}
		}
	nextChildren:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return totalBytes, matchedRows, newAdded, seedingInfo
}

func detectStructuredSeedingListNextPage(body []byte, primaryURL *url.URL, curRawURL string, curPage int, visited map[int]bool) (nextPage int, nextURL string, hasAnyPager bool, hasNext bool) {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil || doc == nil {
		return 0, "", false, false
	}
	curParsed, err := url.Parse(curRawURL)
	if err != nil || curParsed == nil {
		curParsed = primaryURL
	}
	bestPage := -1
	bestURL := ""

	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "a") {
			for _, a := range n.Attr {
				if !strings.EqualFold(a.Key, "href") {
					continue
				}
				href := strings.TrimSpace(a.Val)
				if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
					continue
				}
				ref, perr := url.Parse(href)
				if perr != nil || ref == nil {
					continue
				}
				resolved := curParsed.ResolveReference(ref)
				valid, verr := validateSameOriginAuxURL(resolved.String(), primaryURL)
				if verr != nil || !isSeedingListURL(valid) {
					continue
				}
				pageStr := strings.TrimSpace(valid.Query().Get("page"))
				if pageStr == "" {
					continue
				}
				p, aerr := strconv.Atoi(pageStr)
				if aerr != nil || p < 0 {
					continue
				}
				hasAnyPager = true
				if p <= curPage || visited[p] {
					continue
				}
				if bestPage < 0 || p < bestPage {
					bestPage = p
					valid.Fragment = ""
					bestURL = valid.String()
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if bestPage >= 0 && bestURL != "" {
		return bestPage, bestURL, hasAnyPager, true
	}
	return 0, "", hasAnyPager, false
}

var (
	reNexusTableBlock             = regexp.MustCompile(`(?is)<table\b[^>]*>.*?</table>`)
	reNexusTableRow               = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	reNexusTableCell              = regexp.MustCompile(`(?is)<t([hd])\b[^>]*>(.*?)</t[hd]>`)
	reNexusPureSizeCell           = regexp.MustCompile(`(?i)^\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))\s*$`)
	reNexusAnySizeText            = regexp.MustCompile(`(?i)([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reNexusAjaxPageParam          = regexp.MustCompile(`(?i)(?:getusertorrentlistajax\.php[^"'<>\s]*|[?&])page=(\d+)`)
	reNexusEmptySeeding           = regexp.MustCompile(`(?i)(?:没有记录|沒有記錄|暂无记录|暫無記錄|无做种|無做種|nothing\s+found|no\s+(?:seeding|torrents?)|共\s*0\s*条)`)
	reSeedingSizeSummary          = regexp.MustCompile(`(?i)(?:当前做种体积|當前做種體積|当前做种大小|當前做種大小|做种总体积|做種總體積|做种总大小|做種總大小|做种体积|做種體積|保种体积|保種體積|做种大小|做種大小|总做种体积|總做種體積|Total\s*Seeding\s*Size|Seeding\s*Size)\]?\s*[:：]?\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reAjaxSeedingCountAndSize     = regexp.MustCompile(`(?i)(?:共\s*)?([\d,]+)\s*(?:条记录|條記錄|条种子|條種子|个种子|個種子|条|條|records?|torrents?|items?)\s*[|｜/·•,，]?\s*(?:当前做种体积|當前做種體積|做种总体积|做種總體積|做种总大小|做種總大小|做种体积|做種體積|做种大小|做種大小|总大小|總大小|总体积|總體積|total\s*(?:seeding\s*)?size)\s*[:：]\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reAjaxSeedingTotalLabelAndSz  = regexp.MustCompile(`(?i)total\s*[:：]\s*([\d,]+)\s*(?:records?|torrents?|items?)?\s*[|｜/·•,，]\s*total\s*(?:seeding\s*)?size\s*[:：]\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reAjaxSeedingGenericTotalSize = regexp.MustCompile(`(?i)(?:总大小|總大小|总体积|總體積|total\s*size)\s*[:：]\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reAjaxSeedingCountHeader      = regexp.MustCompile(`(?i)(?:(?:共|总计|總計|合计|合計|总共有|總共有)\s*[:：]?\s*([\d,]+)\s*(?:条记录|條記錄|条种子|條種子|个种子|個種子|条|條)|total\s*[:：]?\s*([\d,]+)\s*(?:records?|torrents?|items?)\b)`)
	reAjaxPagingHint              = regexp.MustCompile(`(?i)(?:每页|每頁|本页|本頁|当前页|當前頁|当页|當頁|显示|顯示|per\s*page|showing|page\s*size)`)
)

func extractSeedingSizeSummaryFromHTML(rawHTML string) (int64, bool) {
	cleaned := reScriptStyle.ReplaceAllString(rawHTML, " ")
	// 优先匹配表格行 <tr><td>做种体积</td><td>1.23 TB</td></tr>
	for _, rm := range reNexusTableRow.FindAllStringSubmatch(cleaned, -1) {
		cells := reNexusTableCell.FindAllStringSubmatch(rm[1], -1)
		if len(cells) < 2 {
			continue
		}
		label := strings.TrimSpace(htmlToReadablePlain(cells[0][2]))
		if isSeedingSizeLabel(label) {
			valText := htmlToReadablePlain(cells[1][2])
			if sm := reNexusAnySizeText.FindStringSubmatch(valText); len(sm) > 1 {
				if sz := ParseFileSizeBytes(sm[1]); sz > 0 {
					return sz, true
				}
			}
		}
	}
	plain := htmlToReadablePlain(cleaned)
	if m := reSeedingSizeSummary.FindStringSubmatch(plain); len(m) > 1 {
		if sz := ParseFileSizeBytes(m[1]); sz > 0 {
			return sz, true
		}
	}
	return 0, false
}

// extractAjaxSeedingSummaryFromHTML 专用于 getusertorrentlistajax.php?type=seeding 响应的顶部汇总行解析，
// 兼容「121 条记录 | 总大小：3.271 TB」「84 條記錄 | 總大小: 2.140 TiB」「121 records | Total Size: 3.271 TB」等格式。
func extractAjaxSeedingSummaryFromHTML(rawHTML string) (sizeBytes int64, totalCount int, hasCount bool, ok bool) {
	cleaned := reScriptStyle.ReplaceAllString(rawHTML, " ")
	plain := htmlToReadablePlain(cleaned)
	if loc := reAjaxSeedingCountAndSize.FindStringSubmatchIndex(plain); len(loc) >= 6 {
		cnt, cerr := strconv.Atoi(strings.ReplaceAll(plain[loc[2]:loc[3]], ",", ""))
		sz := ParseFileSizeBytes(plain[loc[4]:loc[5]])
		prefixStart := max(0, loc[0]-24)
		isPagingHint := reAjaxPagingHint.MatchString(plain[prefixStart:loc[4]])
		if !isPagingHint && cerr == nil && cnt >= 0 && (sz > 0 || cnt == 0) {
			return sz, cnt, true, true
		}
		if sz > 0 {
			return sz, 0, false, true
		}
	}
	if m := reAjaxSeedingTotalLabelAndSz.FindStringSubmatch(plain); len(m) > 2 {
		cnt, cerr := strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		sz := ParseFileSizeBytes(m[2])
		if cerr == nil && cnt >= 0 && (sz > 0 || cnt == 0) {
			return sz, cnt, true, true
		}
	}

	// 尝试单独从非表格顶部区域提取明确总条数（绝不统计 <tr> 行数，且排除分页提示）
	headerOnly := reNexusTableBlock.ReplaceAllString(cleaned, " ")
	headerPlain := htmlToReadablePlain(headerOnly)
	if cnt, okCnt := extractAjaxTotalCountFromHeader(headerPlain); okCnt {
		totalCount = cnt
		hasCount = true
	}

	if sz, found := extractSeedingSizeSummaryFromHTML(rawHTML); found && sz > 0 {
		return sz, totalCount, hasCount, true
	}
	// 在 type=seeding 接口上下文中，允许识别明确的「总大小：X TB / Total Size: X TB」汇总行
	if m := reAjaxSeedingGenericTotalSize.FindStringSubmatch(headerPlain); len(m) > 1 {
		sz := ParseFileSizeBytes(m[1])
		if sz > 0 || (hasCount && totalCount == 0) {
			return sz, totalCount, hasCount, true
		}
	}
	if m := reAjaxSeedingGenericTotalSize.FindStringSubmatch(plain); len(m) > 1 {
		sz := ParseFileSizeBytes(m[1])
		if sz > 0 || (hasCount && totalCount == 0) {
			return sz, totalCount, hasCount, true
		}
	}
	return 0, totalCount, hasCount, false
}

func extractAjaxTotalCountFromHeader(headerPlain string) (int, bool) {
	if headerPlain == "" {
		return 0, false
	}
	for _, loc := range reAjaxSeedingCountHeader.FindAllStringSubmatchIndex(headerPlain, 8) {
		if len(loc) < 6 {
			continue
		}
		ctxStart := max(0, loc[0]-24)
		ctxEnd := min(len(headerPlain), loc[1]+24)
		if reAjaxPagingHint.MatchString(headerPlain[ctxStart:ctxEnd]) {
			continue
		}
		numStr := ""
		if loc[2] >= 0 && loc[3] > loc[2] {
			numStr = headerPlain[loc[2]:loc[3]]
		} else if loc[4] >= 0 && loc[5] > loc[4] {
			numStr = headerPlain[loc[4]:loc[5]]
		}
		if numStr == "" {
			continue
		}
		if cnt, err := strconv.Atoi(strings.ReplaceAll(numStr, ",", "")); err == nil && cnt >= 0 {
			return cnt, true
		}
	}
	return 0, false
}

func isSeedingSizeLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(label))
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"做种体积", "做種體積", "保种体积", "保種體積", "做种大小", "做種大小",
		"做种总体积", "做種總體積", "做种总大小", "做種總大小",
		"seeding size", "total seeding size",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func parseNexusPHPSeedingTableHTML(rawHTML string) (totalBytes int64, rowCount int, seedingInfo [][]float64, emptyConfirmed bool) {
	cleaned := reScriptStyle.ReplaceAllString(rawHTML, " ")
	tables := reNexusTableBlock.FindAllString(cleaned, -1)
	if len(tables) == 0 {
		// 兼容无外层 <table> 包裹的裸 <tr> 片段
		if reNexusTableRow.MatchString(cleaned) {
			tables = []string{cleaned}
		}
	}
	for _, tbl := range tables {
		rows := reNexusTableRow.FindAllStringSubmatch(tbl, -1)
		if len(rows) == 0 {
			continue
		}
		sizeCol := -1
		seedersCol := -1
		var tblBytes int64
		var tblRows int
		var tblInfo [][]float64

		for rIdx, rm := range rows {
			cells := reNexusTableCell.FindAllStringSubmatch(rm[1], -1)
			if len(cells) < 2 {
				continue
			}
			// 检测表头行（优先定位「大小 / Size」与「做种 / Seeders」列）
			isHeaderRow := false
			headerSizeCol := -1
			headerSeedersCol := -1
			for cIdx, cm := range cells {
				tag := strings.ToLower(cm[1])
				cellText := strings.ToLower(strings.TrimSpace(htmlToReadablePlain(cm[2])))
				if tag == "h" {
					isHeaderRow = true
				}
				if cellText == "大小" || cellText == "体积" || cellText == "體積" || cellText == "size" || strings.Contains(cellText, "种子大小") || strings.Contains(cellText, "種子大小") {
					headerSizeCol = cIdx
					isHeaderRow = true
				}
				if cellText == "做种" || cellText == "做種" || cellText == "做种数" || cellText == "做種數" || cellText == "seeders" || cellText == "seeds" {
					headerSeedersCol = cIdx
				}
			}
			if isHeaderRow && headerSizeCol >= 0 {
				sizeCol = headerSizeCol
				seedersCol = headerSeedersCol
				continue
			}
			if isHeaderRow && rIdx == 0 {
				continue
			}

			var sz int64
			if sizeCol >= 0 && sizeCol < len(cells) {
				cellText := htmlToReadablePlain(cells[sizeCol][2])
				if sm := reNexusAnySizeText.FindStringSubmatch(cellText); len(sm) > 1 {
					sz = ParseFileSizeBytes(sm[1])
				}
			} else {
				// 无明确表头时，仅在独立纯文件大小单元格中匹配（取首个纯大小单元格，避免把后面上传/下载量误算）
				for _, cm := range cells {
					cellText := htmlToReadablePlain(cm[2])
					if sm := reNexusPureSizeCell.FindStringSubmatch(cellText); len(sm) > 1 {
						sz = ParseFileSizeBytes(sm[1])
						if sz > 0 {
							break
						}
					}
				}
			}
			if sz <= 0 {
				continue
			}
			var seeders int
			if seedersCol >= 0 && seedersCol < len(cells) {
				seedStr := strings.ReplaceAll(strings.TrimSpace(htmlToReadablePlain(cells[seedersCol][2])), ",", "")
				seeders, _ = strconv.Atoi(seedStr)
			}
			tblBytes += sz
			tblRows++
			tblInfo = append(tblInfo, []float64{float64(seeders), float64(sz)})
		}
		if tblRows > 0 {
			return tblBytes, tblRows, tblInfo, false
		}
	}
	plain := htmlToReadablePlain(cleaned)
	if reNexusEmptySeeding.MatchString(plain) {
		return 0, 0, nil, true
	}
	return 0, 0, nil, false
}

func detectNexusPHPNextSeedingPage(rawHTML string, curPage int, visited map[int]bool) (int, bool) {
	matches := reNexusAjaxPageParam.FindAllStringSubmatch(rawHTML, -1)
	nextPage := -1
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		p, err := strconv.Atoi(m[1])
		if err != nil || p <= curPage || visited[p] {
			continue
		}
		if nextPage < 0 || p < nextPage {
			nextPage = p
		}
	}
	if nextPage >= 0 {
		return nextPage, true
	}
	return 0, false
}

// IsEmptyUserData 判断解析出的站点用户数据是否完全为空（无用户标识且无任何流量/魔力/做种指标）。
func IsEmptyUserData(ud *SiteUserData) bool {
	return isEmptyUserData(ud)
}

func isEmptyUserData(ud *SiteUserData) bool {
	if ud == nil {
		return true
	}
	return strings.TrimSpace(ud.Username) == "" &&
		strings.TrimSpace(ud.UserID) == "" &&
		ud.Upload == 0 &&
		ud.Download == 0 &&
		ud.Bonus == 0 &&
		ud.Seeding == 0
}

func (e *UserDataEngine) trySPAFallbackUserData(ctx context.Context, cli *http.Client, site *ResolvedSite, schema string, headers map[string]string, triedURL string) (*SiteUserData, htmlParseMeta, []byte, bool) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return nil, htmlParseMeta{}, nil, false
	}
	var authFailed bool
	for _, suffix := range []string{"/torrents.php", "/api/v2/me"} {
		candURL := base + suffix
		if candURL == triedURL {
			continue
		}
		subCtx, subCancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
		req, err := http.NewRequestWithContext(subCtx, http.MethodGet, candURL, nil)
		if err != nil {
			subCancel()
			continue
		}
		for k, v := range headers {
			if strings.TrimSpace(v) != "" {
				req.Header.Set(k, v)
			}
		}
		if suffix == "/api/v2/me" {
			req.Header.Set("Accept", "application/json")
		}
		resp, err := cli.Do(req)
		if err != nil {
			subCancel()
			continue
		}
		fbBody, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		finalURL := resp.Request.URL
		_ = resp.Body.Close()
		subCancel()
		if rerr != nil {
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			authFailed = true
			continue
		}
		if resp.StatusCode != http.StatusOK || len(fbBody) == 0 {
			continue
		}
		if suffix == "/api/v2/me" {
			if strings.HasPrefix(strings.TrimSpace(string(fbBody)), "{") {
				parsed, perr := (&jsonOrHTMLUserDataParser{
					schemaName: schema,
					fallback:   &htmlUserDataParser{schemaName: schema, bonusRegex: "魔力值?|Bonus|Karma|积分|積分"},
				}).ParseHTMLOrJSON(fbBody, site)
				if perr != nil {
					if (parsed != nil && parsed.AuthFailed) || IsAuthFailedError(perr) {
						authFailed = true
					}
					continue
				}
				if !isEmptyUserData(parsed) {
					// 若 /api/v2/me 仅返回基础身份（如 TJUPT v2 不含上传量/魔力值），顺手尝试 /userdetails.php?id=<uid> 补全完整流量数据
					if parsed.UserID != "" && parsed.Upload == 0 && parsed.Bonus == 0 {
						e.enrichUserDataFromDetailsPage(ctx, cli, base+"/userdetails.php?id="+url.QueryEscape(parsed.UserID), headers, schema, site, parsed)
					}
					return parsed, htmlParseMeta{}, fbBody, false
				}
			}
			continue
		}
		if IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(string(fbBody)) {
			authFailed = true
			continue
		}
		if parsed, fbMeta, perr := e.parsePayloadWithMeta(schema, fbBody, site, ""); perr == nil && !isEmptyUserData(parsed) {
			return parsed, fbMeta, fbBody, false
		}
	}
	return nil, htmlParseMeta{}, nil, authFailed
}

func (e *UserDataEngine) enrichUserDataFromDetailsPage(ctx context.Context, cli *http.Client, detailURL string, headers map[string]string, schema string, site *ResolvedSite, dst *SiteUserData) {
	reqCtx, cancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, detailURL, nil)
	if err != nil {
		return
	}
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	finalURL := resp.Request.URL
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode != http.StatusOK || IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(string(body)) {
		return
	}
	extra, perr := e.ParsePayload(schema, body, site)
	if perr != nil || extra == nil {
		return
	}
	dst.SupportedFields |= extra.SupportedFields
	if (!dst.HasParsedField(UserDataFieldUpload) && extra.HasParsedField(UserDataFieldUpload)) || (dst.Upload == 0 && extra.Upload > 0) {
		dst.Upload = extra.Upload
		dst.MarkParsedField(UserDataFieldUpload)
	}
	if (!dst.HasParsedField(UserDataFieldDownload) && extra.HasParsedField(UserDataFieldDownload)) || (dst.Download == 0 && extra.Download > 0) {
		dst.Download = extra.Download
		dst.MarkParsedField(UserDataFieldDownload)
	}
	if (!dst.HasParsedField(UserDataFieldRatio) && extra.HasParsedField(UserDataFieldRatio)) || (dst.Ratio == 0 && extra.Ratio > 0) {
		dst.Ratio = extra.Ratio
		dst.MarkParsedField(UserDataFieldRatio)
	}
	if (!dst.HasParsedField(UserDataFieldBonus) && extra.HasParsedField(UserDataFieldBonus)) || (dst.Bonus == 0 && extra.Bonus > 0) {
		dst.Bonus = extra.Bonus
		dst.MarkParsedField(UserDataFieldBonus)
	}
	if (!dst.HasParsedField(UserDataFieldSeeding) && extra.HasParsedField(UserDataFieldSeeding)) || (dst.Seeding == 0 && extra.Seeding > 0) {
		dst.Seeding = extra.Seeding
		dst.MarkParsedField(UserDataFieldSeeding)
	}
	if (!dst.HasParsedField(UserDataFieldLeeching) && extra.HasParsedField(UserDataFieldLeeching)) || (dst.Leeching == 0 && extra.Leeching > 0) {
		dst.Leeching = extra.Leeching
		dst.MarkParsedField(UserDataFieldLeeching)
	}
	if dst.JoinAt == "" && extra.JoinAt != "" {
		dst.JoinAt = extra.JoinAt
		dst.MarkParsedField(UserDataFieldJoinAt)
	}
	if (!dst.HasParsedField(UserDataFieldSeedingSize) && extra.HasParsedField(UserDataFieldSeedingSize)) || (dst.SeedingSize == 0 && extra.SeedingSize > 0) {
		dst.SeedingSize = extra.SeedingSize
		dst.SeedingSizeUnknown = false
		dst.MarkParsedField(UserDataFieldSeedingSize)
	}
	if extra.UserLevel != "" && (dst.UserLevel == "" || isNumericString(dst.UserLevel)) {
		dst.UserLevel = extra.UserLevel
		dst.MarkParsedField(UserDataFieldUserLevel)
	}
	if !dst.HasParsedField(UserDataFieldMessageUnread) && extra.HasParsedField(UserDataFieldMessageUnread) {
		dst.MessageUnread = extra.MessageUnread
		dst.MarkParsedField(UserDataFieldMessageUnread)
	}
}

func isNumericString(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isTJUPTDomain(dom string) bool {
	d := NormalizeDomain(dom)
	return d == "tjupt.org" || d == "pt.tju.edu.cn"
}

// normalizeSiteBaseURL 规范化站点基址（去除尾部斜杠）；对 TJUPT 等将首页迁移至 /v2/ 子路径的站点，
// 自动剥离 /v2 前缀还原至根域，防止用户粘贴新版浏览器地址后错误拼接出 /v2/torrents.php。
func normalizeSiteBaseURL(raw, domainHint string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return ""
	}
	if !isTJUPTDomain(firstNonEmpty(domainHint, base)) {
		return base
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return base
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "/v2" || strings.HasPrefix(p, "/v2/") {
		u.Path = ""
		u.RawPath = ""
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/")
	}
	return base
}

func buildUserDataRequest(site *ResolvedSite, schema string) (targetURL, method string, headers map[string]string) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiBase := strings.TrimRight(firstNonEmpty(site.Def.APIURL, base), "/")
	headers = map[string]string{
		"User-Agent": firstNonEmpty(site.Runtime.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"),
		"Cookie":     site.Runtime.Cookie,
	}
	method = http.MethodGet
	switch strings.ToLower(schema) {
	case "mtorrent":
		targetURL = resolveMTorrentAPIBase(site) + "/member/profile"
		method = http.MethodPost
		headers["x-api-key"] = firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token)
		delete(headers, "Cookie")
	case "sunnypt":
		targetURL = resolveSunnyPTAPIBase(site) + "/profile"
		headers["Accept"] = "application/json"
		headers["X-API-Key"] = strings.TrimSpace(site.Runtime.APIKey)
		delete(headers, "Cookie")
	case "rousipro", "hdarea", "piggo", "fluxtorrent", "colapt":
		targetURL = apiBase + "/api/v1/profile"
		if strings.HasSuffix(apiBase, "/api/v1") || strings.HasSuffix(apiBase, "/v1/api") {
			targetURL = apiBase + "/profile"
		}
		headers["Authorization"] = "Bearer " + firstNonEmpty(site.Runtime.Token, site.Runtime.APIKey)
		headers["X-API-Key"] = firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token)
	case "hddolby":
		targetURL = base + "/index.php"
		if site.Runtime.APIKey != "" {
			headers["x-api-key"] = site.Runtime.APIKey
		}
	case "gazelle":
		targetURL = base + "/ajax.php?action=index"
		if site.Runtime.APIKey != "" {
			headers["Authorization"] = site.Runtime.APIKey
		}
	case "unit3d":
		targetURL = base + "/api/user"
		if tok := firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token); tok != "" {
			headers["Authorization"] = "Bearer " + tok
		}
	default:
		// TJUPT v2 改版后 / 与 /index.php 均 302 跳转至 React SPA 空壳 /v2/，/torrents.php 仍保留完整 NexusPHP 用户信息栏
		if isTJUPTDomain(firstNonEmpty(site.Def.Domain, site.Runtime.Domain, base)) {
			targetURL = base + "/torrents.php"
		} else {
			targetURL = base + "/index.php"
		}
	}
	return targetURL, method, headers
}

var (
	reUserIDHref        = regexp.MustCompile(`userdetails\.php\?id=(\d+)`)
	reUploadText        = regexp.MustCompile(`(?i)(?:上传量|上傳量|上传|上傳|Uploaded|UL)\]?\s*[:：]?\s*([\d,.]+\s*(?:PB|PiB|TB|TiB|GB|GiB|MB|MiB|KB|KiB|B))`)
	reDownloadText      = regexp.MustCompile(`(?i)(?:下载量|下載量|下载|下載|Downloaded|DL)\]?\s*[:：]?\s*([\d,.]+\s*(?:PB|PiB|TB|TiB|GB|GiB|MB|MiB|KB|KiB|B))`)
	reRatioText         = regexp.MustCompile(`(?i)(?:分享率|比率|Ratio)\]?\s*[:：]?\s*(无限|無限|Inf|∞|[\d,.]+)`)
	reSeedingText       = regexp.MustCompile(`(?i)(?:当前做种数|當前做種數|当前做种|當前做種|做种数|做種數|做种中|做種中|做种|做種|Torrents\s*seeding|Seeding|Active\s*Seed)\]?\s*[:：]?\s*([\d,]+)`)
	reSeedingStrictText = regexp.MustCompile(`(?i)(?:(?:当前做种数|當前做種數|当前做种|當前做種|做种数|做種數|做种中|做種中|Torrents\s*seeding|Active\s*Seed)\]?\s*[:：]?|(?:做种|做種|Seeding)\]?\s*[:：])\s*([\d,]+)`)
	reLeechingText      = regexp.MustCompile(`(?i)(?:当前下载数|當前下載數|当前下载|當前下載|下载数|下載數|下载中|下載中|Torrents\s*leeching|Leeching)\]?\s*[:：]?\s*([\d,]+)`)
	reUnreadText        = regexp.MustCompile(`(?i)(?:未读消息|未讀消息|新短讯|新短訊|Unread)\]?\s*[:：]?\s*([\d,]+)`)
	reUnreadInboxNew    = regexp.MustCompile(`(?i)(?:inbox|收件箱)[^()\r\n]{0,40}\(\s*([\d,]+)\s*(?:新|new|未读|未讀)`)
	reUnreadInboxSlash  = regexp.MustCompile(`(?i)(?:收件箱|收件匣|inbox)\s*[:：]?\s*[\d,]+\s*/\s*([\d,]+)`)
	reUnreadNoNew       = regexp.MustCompile(`(?i)(?:无新短讯|無新短訊|no\s+new\s+messages?)`)
	reUnreadInbox       = regexp.MustCompile(`(?i)\binbox\s*[:：]?\s*([\d,]+)`)
	reLevelText         = regexp.MustCompile(`(?i)(?:用户等级|用戶等級|等级|等級|用户组|用戶組|级别|級別|User\s*Class|Class|Rank|Level)\]?\s*[:：]?\s*\[?([A-Za-z0-9_+\-\.\s\p{Han}]{1,40})`)
	reLevelStopKeywords = regexp.MustCompile(`(?i)(?:\s+(?:上传量|上傳量|上传|上傳|下载量|下載量|下载|下載|分享率|比率|魔力值?|积分|積分|爆米花|胡萝卜|憨豆|当前做种|當前做種|做种|做種|当前|當前|邀请|邀請|加入日期|注册日期|註冊日期|入站|消息|短讯|短訊)|\s+(?:Uploaded|Downloaded|Ratio|Bonus|Karma|Seeding|Leeching|Join|Joined|Registered|UID|ID)(?:\b|[:：\s])).*$`)
	reUserLinkClassA    = regexp.MustCompile(`(?i)<a\b[^>]*href\s*=\s*["'][^"']*userdetails\.php\?id=\d+[^"']*["'][^>]*class\s*=\s*["']([^"']+)["']`)
	reUserLinkClassB    = regexp.MustCompile(`(?i)<a\b[^>]*class\s*=\s*["']([^"']+)["'][^>]*href\s*=\s*["'][^"']*userdetails\.php\?id=\d+[^"']*["']`)
	reJoinAtText        = regexp.MustCompile(`(?i)(?:加入日期|注册日期|注册时间|註冊日期|註冊時間|入站日期|入站时间|Join\s*date|Joined|Registered|Member\s*since)\]?\s*[:：]?\s*(\d{4}[-/年]\d{1,2}[-/月]\d{1,2}(?:[日\sT]+\d{1,2}:\d{2}(?::\d{2})?)?)`)
	reDateTimeExtract   = regexp.MustCompile(`(\d{4})[-/年](\d{1,2})[-/月](\d{1,2})日?(?:[\sT]+(\d{1,2}):(\d{2})(?::(\d{2}))?)?`)
	reUsernameHTML      = regexp.MustCompile(`(?is)<a\b([^>]*userdetails\.php\?id=\d+[^>]*)>(.*?)</a>`)
	reUserDetailsHrefID = regexp.MustCompile(`(?i)userdetails\.php\?id=(\d+)(?:[&#\s]|$)`)
	reScriptStyle       = regexp.MustCompile(`(?is)<(?:script|style)\b[^>]*>.*?</(?:script|style)>`)
	reImgAltTitle       = regexp.MustCompile(`(?i)<img\b[^>]*?\b(?:title|alt)="([^"]{1,32})"[^>]*>`)
	reHTMLTags          = regexp.MustCompile(`<[^>]+>`)
	reImgTag            = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	reHTMLAttr          = regexp.MustCompile(`(?i)\b([a-zA-Z_:][a-zA-Z0-9_.:-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>` + "`" + `]+))`)
	reColorBonusOpen    = regexp.MustCompile(`(?is)<(font|span|div|b|strong)\b[^>]*\bclass\s*=\s*(?:"[^"]*\bcolor_bonus\b[^"]*"|'[^']*\bcolor_bonus\b[^']*')[^>]*>`)
	reColorActiveMarker = regexp.MustCompile(`(?is)(?:class\s*=\s*(?:"[^"]*\bcolor_active\b[^"]*"|'[^']*\bcolor_active\b[^']*')|当前活动|當前活動|活动种子|活動種子|做种活动|做種活動)`)
	reBonusBoundary     = regexp.MustCompile(`(?i)(?:<br\b|</td>|</tr>|</div>|</table>|<img\b|class\s*=\s*["'][^"']*\bcolor_)`)
	reMyBonusLink       = regexp.MustCompile(`(?i)\b(?:mybonus|bonus)\.php\b`)
	reNonBonusLink      = regexp.MustCompile(`(?i)\b(?:invite|messages?|classes|torrents|userdetails|attendance|login|signup|rules|faq|forums)\.php\b`)
	reColonInlineNum    = regexp.MustCompile(`(?is)^\s*\]?\s*[:：]\s*(?:<[^>]+>\s*)*([\d,]+(?:\.\d+)?)`)
	reAfterLinkNum      = regexp.MustCompile(`(?is)(?:<a\b[^>]*\bhref\s*=\s*["'][^"']*(?:mybonus|bonus)\.php[^"']*["'][^>]*>.*?</a>)(?:\s*[|/·]\s*<a\b[^>]*>.*?</a>)*\s*(?:\]\s*[:：]?|[:：])\s*(?:<[^>]+>\s*)*([\d,]+(?:\.\d+)?)`)
	reBonusLinkInner    = regexp.MustCompile(`(?is)<a\b[^>]*\bhref\s*=\s*["'][^"']*(?:mybonus|bonus)\.php[^"']*["'][^>]*>(.*?)</a>`)
	rePureNumeric       = regexp.MustCompile(`^\s*([\d,]+(?:\.\d+)?)\s*$`)
	reLeadingNumber     = regexp.MustCompile(`^([\d,]+(?:\.\d+)?)`)
	reArrowTailNum      = regexp.MustCompile(`(?is)^(?:\s|&nbsp;|</?(?:font|span|b|strong|a|em|i)\b[^>]*>)*([\d,]+)`)
	reBadNumberSuffix   = regexp.MustCompile(`(?i)^\s*(?:\.\d+|Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|\bB\b|%|小时|小時|天|日|周|月|年|分钟|分鐘|秒|hrs?|hours?|days?|倍|x\b|积分|積分|魔力|\(\s*\d+\s*(?:新|new|未读|未讀))`)
	reBadBonusSuffix    = regexp.MustCompile(`(?i)^\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|\bB\b|%|小时|小時|天|日|周|月|年|/h\b|条|條|个|個|新|\(\s*\d+\s*(?:新|new|未读|未讀))`)
	reSeedingLinkHref   = regexp.MustCompile(`(?i)<a\b[^>]*\bhref\s*=\s*(?:"([^"]*torrents\.php\?[^"]*mytorrent=seeding[^"]*)"|'([^']*torrents\.php\?[^']*mytorrent=seeding[^']*)')`)
	// 适配新版 NexusPHP / Audiences 现代化顶部用户栏（指标封装在 data-uploader-* 属性与 mytorrent 链接中）
	reDataUploaderStats = regexp.MustCompile(`(?i)data-uploader-stats="([^"]+)"`)
	reDataUploaderLabel = regexp.MustCompile(`(?i)data-uploader-label="([^"]+)"`)
	reDataUploaderBadge = regexp.MustCompile(`(?i)data-uploader-badge="([^"]+)"`)
	reDataUploaderUID   = regexp.MustCompile(`(?i)data-uploader-meta-primary="[^"]*?UID\s*(\d+)[^"]*"`)
	reMyTorrentSeeding  = regexp.MustCompile(`(?i)mytorrent=seeding[^>]*>[^0-9<]*([\d,]+)`)
	reMyTorrentLeeching = regexp.MustCompile(`(?i)mytorrent=leeching[^>]*>[^0-9<]*([\d,]+)`)
	reActiveUpDown      = regexp.MustCompile(`↑\s*([\d,]+)\s*/\s*↓\s*([\d,]+)`)
)

// extractBalancedElementAroundMarker 从命中标记所在的 HTML 开标签起，按同名标签嵌套深度精确截取至闭合标签，
// 防止用户栏切片越界吞入紧随其后的正文公告、热门榜单或种子列表。
func extractBalancedElementAroundMarker(cleanHTML string, markerIdx int) string {
	if markerIdx < 0 || markerIdx >= len(cleanHTML) {
		return ""
	}
	openStart := strings.LastIndexByte(cleanHTML[:markerIdx], '<')
	if openStart < 0 || markerIdx-openStart > 300 {
		return ""
	}
	i := openStart + 1
	for i < len(cleanHTML) && (cleanHTML[i] == ' ' || cleanHTML[i] == '\t' || cleanHTML[i] == '\n' || cleanHTML[i] == '\r') {
		i++
	}
	tagStart := i
	for i < len(cleanHTML) && ((cleanHTML[i] >= 'a' && cleanHTML[i] <= 'z') || (cleanHTML[i] >= 'A' && cleanHTML[i] <= 'Z') || (cleanHTML[i] >= '0' && cleanHTML[i] <= '9')) {
		i++
	}
	tagName := strings.ToLower(cleanHTML[tagStart:i])
	if tagName == "" {
		return ""
	}
	// 仅对块级容器元素做平衡扫描，避免自闭合或内联标签导致误判
	switch tagName {
	case "table", "div", "section", "header", "nav", "aside", "tbody", "tr", "td":
	default:
		return ""
	}
	low := strings.ToLower(cleanHTML[openStart:])
	openPrefix := "<" + tagName
	closeTag := "</" + tagName
	depth := 0
	pos := 0
	limit := min(len(low), 32000)
	for pos < limit {
		nextLt := strings.IndexByte(low[pos:limit], '<')
		if nextLt < 0 {
			break
		}
		pos += nextLt
		if strings.HasPrefix(low[pos:], closeTag) {
			after := pos + len(closeTag)
			if after < len(low) && (low[after] == '>' || low[after] == ' ' || low[after] == '\t' || low[after] == '\n' || low[after] == '\r') {
				gt := strings.IndexByte(low[after:limit], '>')
				if gt >= 0 {
					depth--
					pos = after + gt + 1
					if depth <= 0 {
						return cleanHTML[openStart : openStart+pos]
					}
					continue
				}
			}
		} else if strings.HasPrefix(low[pos:], openPrefix) {
			after := pos + len(openPrefix)
			if after < len(low) && (low[after] == '>' || low[after] == '/' || low[after] == ' ' || low[after] == '\t' || low[after] == '\n' || low[after] == '\r') {
				gt := strings.IndexByte(low[after:limit], '>')
				if gt >= 0 {
					selfClosing := after+gt > pos && low[after+gt-1] == '/'
					if !selfClosing {
						depth++
					}
					pos = after + gt + 1
					continue
				}
			}
		}
		pos++
	}
	return ""
}

// extractUserbarSection 优先截取 NexusPHP / TTG / 现代站点顶部用户栏 HTML 片段，避免页面正文公告与种子列表数字误污染指标。
func extractUserbarSection(cleanHTML string) string {
	for _, marker := range []string{`id="info_block"`, `id='info_block'`, `id="user-info-scroll"`, `id='user-info-scroll'`, `class="site-userbar`, `class='site-userbar`} {
		if idx := strings.Index(cleanHTML, marker); idx >= 0 {
			if balanced := extractBalancedElementAroundMarker(cleanHTML, idx); balanced != "" {
				return balanced
			}
			start := max(0, idx-200)
			end := min(len(cleanHTML), idx+8000)
			return cleanHTML[start:end]
		}
	}
	// TTG 顶部用户信息栏无 info_block ID，使用多语言锚点（含全语言通用 /pic/arrowup.gif）
	// 并将右边界收敛至所在 </td>/</table> 闭合处，杜绝正文热门种子做种数污染用户指标
	for _, marker := range []string{"/pic/arrowup.gif", "做种活动", "做種活動"} {
		if idx := strings.Index(cleanHTML, marker); idx >= 0 {
			start := max(0, idx-1600)
			end := min(len(cleanHTML), idx+1000)
			if tdClose := strings.Index(strings.ToLower(cleanHTML[idx:end]), "</td>"); tdClose >= 0 {
				// 紧邻 <td> 含语言切换与当前时间/inbox 图标，向右保留一小段但不越过所属用户栏 table
				tailEnd := min(len(cleanHTML), idx+tdClose+600)
				if tblClose := strings.Index(strings.ToLower(cleanHTML[idx:tailEnd]), "</table>"); tblClose >= 0 {
					end = idx + tblClose + len("</table>")
				} else {
					end = idx + tdClose + len("</td>")
				}
			}
			return cleanHTML[start:end]
		}
	}
	return ""
}

// htmlToReadablePlain 将 HTML 转为可读纯文本，保留 <img alt/title> 图标语义标签（适配图标指标栏）并解码 &nbsp; 等实体。
func htmlToReadablePlain(raw string) string {
	expanded := reImgAltTitle.ReplaceAllString(raw, " $1 ")
	stripped := reHTMLTags.ReplaceAllString(expanded, " ")
	unescaped := html.UnescapeString(stripped)
	unescaped = strings.ReplaceAll(unescaped, "\u00a0", " ")
	return strings.Join(strings.Fields(unescaped), " ")
}

func htmlToPlainTextOnly(raw string) string {
	stripped := reHTMLTags.ReplaceAllString(raw, " ")
	unescaped := html.UnescapeString(stripped)
	unescaped = strings.ReplaceAll(unescaped, "\u00a0", " ")
	return strings.Join(strings.Fields(unescaped), " ")
}

func isNonProfileUserDetailsHref(rawHref string) bool {
	decoded := html.UnescapeString(strings.TrimSpace(rawHref))
	qIdx := strings.IndexByte(decoded, '?')
	if qIdx < 0 {
		return false
	}
	query := decoded[qIdx+1:]
	if hashIdx := strings.IndexByte(query, '#'); hashIdx >= 0 {
		query = query[:hashIdx]
	}
	vals, err := url.ParseQuery(query)
	if err != nil {
		return false
	}
	for _, k := range []string{"action", "type", "tab", "view", "page", "del", "edit", "pm", "sendmessage"} {
		if strings.TrimSpace(vals.Get(k)) != "" {
			return true
		}
	}
	return false
}

func cleanCandidateUsername(innerHTML string) string {
	name := htmlToPlainTextOnly(innerHTML)
	if name == "" || len([]rune(name)) > 64 {
		return ""
	}
	// 跳过明显为脚本碎片、标点或通用功能按钮文本的链接
	if strings.ContainsAny(name, "{};()<>=") {
		return ""
	}
	switch strings.ToLower(name) {
	case "个人中心", "個人中心", "我的", "详情", "詳情", "查看", "访问网络", "profile", "user details":
		return ""
	}
	return name
}

// extractUserIdentityFromHTML 从 HTML 片段中提取用户 ID 与纯文本用户名，
// 支持 userdetails.php?id=<digits>&hash=... / #... 及内嵌 <b>/<span> 等标签，
// 并跳过头像链接与 action=... 等功能子链接。
func extractUserIdentityFromHTML(cleanHTML, expectedUID string) (uid, username string) {
	if cleanHTML == "" {
		return "", ""
	}
	matches := reUsernameHTML.FindAllStringSubmatch(cleanHTML, 24)
	var firstUID string
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		attrs := parseHTMLTagAttrs(m[1])
		href := strings.TrimSpace(attrs["href"])
		if href == "" {
			continue
		}
		idMatch := reUserDetailsHrefID.FindStringSubmatch(href)
		if len(idMatch) < 2 {
			continue
		}
		candUID := strings.TrimSpace(idMatch[1])
		inner := m[2]
		if expectedUID != "" && candUID != expectedUID {
			continue
		}
		if firstUID == "" && candUID != "" {
			firstUID = candUID
		}
		if isNonProfileUserDetailsHref(href) {
			continue
		}
		if name := cleanCandidateUsername(inner); name != "" {
			return candUID, name
		}
	}
	if firstUID == "" && expectedUID == "" {
		if m := reUserIDHref.FindStringSubmatch(cleanHTML); len(m) > 1 {
			firstUID = strings.TrimSpace(m[1])
		}
	}
	return firstUID, ""
}

func extractCleanUsernameFromHTML(cleanHTML string) string {
	_, name := extractUserIdentityFromHTML(cleanHTML, "")
	return name
}

func parseHTMLTagAttrs(tagHTML string) map[string]string {
	attrs := make(map[string]string, 6)
	for _, m := range reHTMLAttr.FindAllStringSubmatch(tagHTML, -1) {
		if len(m) < 5 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(m[1]))
		v := m[2]
		if v == "" && m[3] != "" {
			v = m[3]
		} else if v == "" && m[4] != "" {
			v = m[4]
		}
		attrs[k] = html.UnescapeString(strings.TrimSpace(v))
	}
	return attrs
}

func hasCSSClass(classAttr, target string) bool {
	for _, c := range strings.Fields(strings.ToLower(classAttr)) {
		if c == target {
			return true
		}
	}
	return false
}

func isNonBonusColorLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.TrimRight(label, ":：")))
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"等级", "等級", "用户组", "用戶組", "级别", "級別", "level", "class", "rank",
		"做种积分", "做種積分", "保种积分", "保種積分", "seedbonus", "seeding bonus", "seeding points",
		"时魔", "時魔", "每小时", "每小時", "/h", "per hour",
		"邀请", "邀請", "invite",
		"分享率", "比率", "ratio", "上传", "上傳", "upload", "下载", "下載", "download",
		"活动", "活動", "active", "短讯", "短訊", "收件箱", "inbox", "消息",
		"签到", "簽到", "打卡", "警告", "warn", "勋章", "勳章", "h&r",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// extractColorBonusFromHTML 通用解析 NexusPHP 标准 color_bonus 结构（如 <font class='color_bonus'>任意币名</font>[<a href="mybonus.php">使用</a>]: 50,754.9），
// 天然兼容任意自定义魔力货币名称，同时返回提取到的货币标签供详情页兜底复用。
func extractColorBonusFromHTML(snippet string) (val float64, labelHint string, ok bool) {
	if snippet == "" {
		return 0, "", false
	}
	locs := reColorBonusOpen.FindAllStringSubmatchIndex(snippet, 16)
	var (
		fallbackVal   float64
		fallbackLabel string
		hasFallback   bool
	)
	for _, loc := range locs {
		if len(loc) < 4 {
			continue
		}
		openEnd := loc[1]
		tagName := strings.ToLower(snippet[loc[2]:loc[3]])
		closeNeedle := "</" + tagName + ">"
		searchEnd := min(len(snippet), openEnd+200)
		closeRel := strings.Index(strings.ToLower(snippet[openEnd:searchEnd]), closeNeedle)
		if closeRel < 0 {
			continue
		}
		innerHTML := snippet[openEnd : openEnd+closeRel]
		label := strings.TrimSpace(strings.TrimRight(htmlToPlainTextOnly(innerHTML), ":："))
		if isNonBonusColorLabel(label) {
			continue
		}
		tailStart := openEnd + closeRel + len(closeNeedle)
		tailEnd := min(len(snippet), tailStart+260)
		tail := snippet[tailStart:tailEnd]
		if bLoc := reBonusBoundary.FindStringIndex(tail); bLoc != nil {
			tail = tail[:bLoc[0]]
		}
		if reNonBonusLink.MatchString(tail) && !reMyBonusLink.MatchString(tail) {
			continue
		}

		// 优先级 1：尾部含 mybonus.php / bonus.php 链接的典型 NexusPHP 魔力结构
		if reMyBonusLink.MatchString(tail) {
			if label != "" && labelHint == "" {
				labelHint = label
			}
			if m := reAfterLinkNum.FindStringSubmatchIndex(tail); len(m) >= 4 {
				numStr := tail[m[2]:m[3]]
				after := tail[m[3]:]
				if !reBadBonusSuffix.MatchString(after) {
					if v, err := strconv.ParseFloat(strings.ReplaceAll(numStr, ",", ""), 64); err == nil {
						return v, label, true
					}
				}
			}
			// 兼容 <font class="color_bonus">自定义币</font>: <a href="mybonus.php">50,754.9</a>
			if m := reColonInlineNum.FindStringSubmatchIndex(tail); len(m) >= 4 {
				numStr := tail[m[2]:m[3]]
				after := tail[m[3]:]
				if !reBadBonusSuffix.MatchString(after) {
					if v, err := strconv.ParseFloat(strings.ReplaceAll(numStr, ",", ""), 64); err == nil {
						return v, label, true
					}
				}
			}
			// 兼容无冒号形式 <font class="color_bonus">自定义币</font> <a href="mybonus.php">50,754.9</a>
			if bm := reBonusLinkInner.FindStringSubmatch(tail); len(bm) > 1 {
				innerPlain := htmlToPlainTextOnly(bm[1])
				if nm := rePureNumeric.FindStringSubmatch(innerPlain); len(nm) > 1 {
					if v, err := strconv.ParseFloat(strings.ReplaceAll(nm[1], ",", ""), 64); err == nil {
						return v, label, true
					}
				}
			}
			continue
		}

		// 优先级 2：不含 mybonus.php 链接但紧跟冒号与数值（如 [<font class='color_bonus'>魔力值 </font>: 176,066.7]）
		if !hasFallback {
			if m := reColonInlineNum.FindStringSubmatchIndex(tail); len(m) >= 4 {
				numStr := tail[m[2]:m[3]]
				after := tail[m[3]:]
				if !reBadBonusSuffix.MatchString(after) {
					if v, err := strconv.ParseFloat(strings.ReplaceAll(numStr, ",", ""), 64); err == nil {
						fallbackVal = v
						fallbackLabel = label
						hasFallback = true
					}
				}
			}
		}
	}
	if hasFallback {
		return fallbackVal, fallbackLabel, true
	}
	return 0, labelHint, false
}

func extractBonusFromPlain(plain, bonusRegex string) (float64, bool) {
	if plain == "" || strings.TrimSpace(bonusRegex) == "" {
		return 0, false
	}
	bonusRe := regexp.MustCompile(`(?i)(?:` + bonusRegex + `)\]?\s*(?:\[[^\[\]\r\n]{1,32}\])?\s*[:：]?\s*([\d,]+(?:\.\d+)?)`)
	for _, m := range bonusRe.FindAllStringSubmatchIndex(plain, 16) {
		if len(m) < 4 {
			continue
		}
		// 排除「做种积分 / 保种积分 / seeding bonus」前缀误匹配
		prefixStart := max(0, m[0]-16)
		prefix := strings.ToLower(plain[prefixStart:m[0]])
		if strings.HasSuffix(prefix, "做种") || strings.HasSuffix(prefix, "做種") ||
			strings.HasSuffix(prefix, "保种") || strings.HasSuffix(prefix, "保種") ||
			strings.HasSuffix(strings.TrimSpace(prefix), "seeding") {
			continue
		}
		between := strings.ToLower(plain[m[0]:m[2]])
		if strings.Contains(between, "收件箱") || strings.Contains(between, "inbox") ||
			strings.Contains(between, "短讯") || strings.Contains(between, "短訊") ||
			strings.Contains(between, "上传") || strings.Contains(between, "下载") {
			continue
		}
		numStr := plain[m[2]:m[3]]
		after := plain[m[3]:min(len(plain), m[3]+32)]
		if reBadBonusSuffix.MatchString(after) {
			continue
		}
		if v, err := strconv.ParseFloat(strings.ReplaceAll(numStr, ",", ""), 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

func extractBonusFromDetailsTable(rawHTML, bonusRegex, labelHint string) (float64, bool) {
	if rawHTML == "" {
		return 0, false
	}
	var kwRe *regexp.Regexp
	if strings.TrimSpace(bonusRegex) != "" {
		kwRe = regexp.MustCompile(`(?i)^(?:` + bonusRegex + `)$`)
	}
	hintLow := strings.ToLower(strings.TrimSpace(strings.TrimRight(labelHint, ":：")))
	for _, rm := range reNexusTableRow.FindAllStringSubmatch(rawHTML, -1) {
		cells := reNexusTableCell.FindAllStringSubmatch(rm[1], -1)
		if len(cells) < 2 {
			continue
		}
		label := strings.TrimSpace(strings.TrimRight(htmlToPlainTextOnly(cells[0][2]), ":："))
		if label == "" || isNonBonusColorLabel(label) {
			continue
		}
		valHTML := cells[1][2]
		valPlain := strings.TrimSpace(htmlToPlainTextOnly(valHTML))
		if valPlain == "" {
			continue
		}
		labelMatch := (hintLow != "" && strings.EqualFold(label, hintLow)) ||
			(kwRe != nil && kwRe.MatchString(label)) ||
			reMyBonusLink.MatchString(rm[1])
		if !labelMatch {
			continue
		}
		if nm := reLeadingNumber.FindStringSubmatchIndex(valPlain); len(nm) >= 4 {
			after := valPlain[nm[3]:]
			if !reBadBonusSuffix.MatchString(after) {
				if v, err := strconv.ParseFloat(strings.ReplaceAll(valPlain[nm[2]:nm[3]], ",", ""), 64); err == nil {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func isSeedingArrowImg(attrs map[string]string) bool {
	if hasCSSClass(attrs["class"], "arrowup") {
		return true
	}
	src := strings.ToLower(attrs["src"])
	if strings.Contains(src, "arrowup") {
		return true
	}
	for _, k := range []string{"alt", "title"} {
		v := strings.ToLower(strings.TrimSpace(attrs[k]))
		if v == "" {
			continue
		}
		if strings.Contains(v, "积分") || strings.Contains(v, "積分") || strings.Contains(v, "bonus") ||
			strings.Contains(v, "体积") || strings.Contains(v, "體積") || strings.Contains(v, "size") ||
			strings.Contains(v, "上传量") || strings.Contains(v, "上傳量") {
			continue
		}
		switch {
		case strings.Contains(v, "torrents seeding"),
			strings.Contains(v, "当前做种"), strings.Contains(v, "當前做種"),
			strings.Contains(v, "做种中"), strings.Contains(v, "做種中"),
			strings.Contains(v, "做种数"), strings.Contains(v, "做種數"),
			v == "seeding", v == "active seeding":
			return true
		}
	}
	return false
}

func isLeechingArrowImg(attrs map[string]string) bool {
	if hasCSSClass(attrs["class"], "arrowdown") {
		return true
	}
	src := strings.ToLower(attrs["src"])
	if strings.Contains(src, "arrowdown") {
		return true
	}
	for _, k := range []string{"alt", "title"} {
		v := strings.ToLower(strings.TrimSpace(attrs[k]))
		if v == "" {
			continue
		}
		if strings.Contains(v, "下载量") || strings.Contains(v, "下載量") ||
			strings.Contains(v, "downloaded") || strings.Contains(v, "size") {
			continue
		}
		switch {
		case strings.Contains(v, "torrents leeching"),
			strings.Contains(v, "当前下载"), strings.Contains(v, "當前下載"),
			strings.Contains(v, "下载中"), strings.Contains(v, "下載中"),
			strings.Contains(v, "下载数"), strings.Contains(v, "下載數"),
			v == "leeching", v == "active leeching":
			return true
		}
	}
	return false
}

// extractActiveArrowCountsFromHTML 解析用户栏中活跃做种/下载图标后的数字，
// 兼容 src="pic/trans.gif" + class="arrowup"/"arrowdown" / title="当前做种"/"当前下载" 以及 /pic/arrowup.gif 等变体。
func extractActiveArrowCountsFromHTML(userbarHTML string) (seeding int, gotSeeding bool, leeching int, gotLeeching bool) {
	if userbarHTML == "" {
		return 0, false, 0, false
	}
	scanSnippet := func(snippet string) {
		for _, loc := range reImgTag.FindAllStringIndex(snippet, 32) {
			tag := snippet[loc[0]:loc[1]]
			attrs := parseHTMLTagAttrs(tag)
			seedHit := !gotSeeding && isSeedingArrowImg(attrs)
			leechHit := !gotLeeching && isLeechingArrowImg(attrs)
			if !seedHit && !leechHit {
				continue
			}
			tailEnd := min(len(snippet), loc[1]+140)
			tail := snippet[loc[1]:tailEnd]
			if bLoc := reBonusBoundary.FindStringIndex(tail); bLoc != nil {
				tail = tail[:bLoc[0]]
			}
			if nm := reArrowTailNum.FindStringSubmatchIndex(tail); len(nm) >= 4 {
				after := tail[nm[3]:min(len(tail), nm[3]+24)]
				if reBadNumberSuffix.MatchString(after) {
					continue
				}
				if val, err := strconv.Atoi(strings.ReplaceAll(tail[nm[2]:nm[3]], ",", "")); err == nil {
					if seedHit {
						seeding = val
						gotSeeding = true
					} else if leechHit {
						leeching = val
						gotLeeching = true
					}
				}
			}
			if gotSeeding && gotLeeching {
				return
			}
		}
	}

	// 优先从「当前活动 / color_active」锚点之后扫描，避免命中用户栏前部的其他箭头图标
	if actLoc := reColorActiveMarker.FindStringIndex(userbarHTML); actLoc != nil {
		scanSnippet(userbarHTML[actLoc[0]:])
	}
	if !gotSeeding || !gotLeeching {
		scanSnippet(userbarHTML)
	}
	return seeding, gotSeeding, leeching, gotLeeching
}

func extractSeedingCountFromPlain(plain string, strict bool) (int, bool) {
	if plain == "" {
		return 0, false
	}
	re := reSeedingText
	if strict {
		re = reSeedingStrictText
	}
	for _, m := range re.FindAllStringSubmatchIndex(plain, 16) {
		if len(m) < 4 {
			continue
		}
		prefixStart := max(0, m[0]-12)
		prefix := strings.ToLower(plain[prefixStart:m[0]])
		badPrefix := false
		for _, kw := range []string{"积极", "積極", "连续", "連續", "坚持", "堅持", "保持", "奖励", "獎勵", "累计", "累計", "平均", "禁止"} {
			if strings.HasSuffix(prefix, kw) {
				badPrefix = true
				break
			}
		}
		if badPrefix {
			continue
		}
		after := plain[m[3]:min(len(plain), m[3]+28)]
		if reBadNumberSuffix.MatchString(after) {
			continue
		}
		if v, err := strconv.Atoi(strings.ReplaceAll(plain[m[2]:m[3]], ",", "")); err == nil {
			return v, true
		}
	}
	return 0, false
}

func extractLeechingCountFromPlain(plain string) (int, bool) {
	if plain == "" {
		return 0, false
	}
	for _, m := range reLeechingText.FindAllStringSubmatchIndex(plain, 16) {
		if len(m) < 4 {
			continue
		}
		after := plain[m[3]:min(len(plain), m[3]+28)]
		if reBadNumberSuffix.MatchString(after) {
			continue
		}
		if v, err := strconv.Atoi(strings.ReplaceAll(plain[m[2]:m[3]], ",", "")); err == nil {
			return v, true
		}
	}
	return 0, false
}

func extractSeedingListHrefsFromHTML(snippet string) []string {
	if snippet == "" {
		return nil
	}
	matches := reSeedingLinkHref.FindAllStringSubmatch(snippet, 4)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) <= 2 {
			continue
		}
		if href := strings.TrimSpace(html.UnescapeString(firstNonEmpty(m[1], m[2]))); href != "" {
			out = append(out, href)
		}
	}
	return out
}

type htmlUserDataParser struct {
	schemaName string
	bonusRegex string
}

func (p *htmlUserDataParser) Schema() string { return p.schemaName }

func (p *htmlUserDataParser) ParseHTMLOrJSON(body []byte, site *ResolvedSite) (*SiteUserData, error) {
	ud, _, err := p.parseHTMLWithMeta(body, site, "")
	return ud, err
}

func (p *htmlUserDataParser) parseHTMLWithMeta(body []byte, site *ResolvedSite, bonusLabelHint string) (*SiteUserData, htmlParseMeta, error) {
	siteEnc := ""
	if site != nil {
		siteEnc = site.Def.Encoding
	}
	decodedBody := decodeHTMLBytesToUTF8(body, "", siteEnc)
	rawHTML := reScriptStyle.ReplaceAllString(string(decodedBody), " ")
	userbarHTML := extractUserbarSection(rawHTML)
	userbarPlain := ""
	if userbarHTML != "" {
		userbarPlain = htmlToReadablePlain(userbarHTML)
	}
	fullPlain := htmlToReadablePlain(rawHTML)
	// 指标优先在用户栏切片中匹配（防止正文公告/种子列表污染），未命中再回退整页
	findMetric := func(re *regexp.Regexp) []string {
		if userbarPlain != "" {
			if m := re.FindStringSubmatch(userbarPlain); len(m) > 1 {
				return m
			}
		}
		return re.FindStringSubmatch(fullPlain)
	}

	out := &SiteUserData{
		Schema:             p.schemaName,
		SeedingInfo:        [][]float64{},
		UpdatedAt:          time.Now(),
		SupportedFields:    htmlSupportedUserDataFields,
		FieldPresenceKnown: true,
	}
	if site != nil {
		out.Domain = site.Def.Domain
		out.SiteName = firstNonEmpty(site.Runtime.Name, site.Def.Name)
	}

	var (
		meta        htmlParseMeta
		gotUpload   bool
		gotDownload bool
		gotRatio    bool
		gotBonus    bool
		gotSeeding  bool
		gotLeeching bool
	)
	if userbarHTML != "" {
		meta.seedingListHrefs = extractSeedingListHrefsFromHTML(userbarHTML)
	}

	// 优先解析新版现代化顶部用户栏结构化属性（避免标签剥离导致上传/下载归零及页面正文数字误污染魔力/做种数）
	if m := reDataUploaderUID.FindStringSubmatch(rawHTML); len(m) > 1 {
		if uid := strings.TrimSpace(m[1]); uid != "" {
			out.UserID = uid
			out.MarkParsedField(UserDataFieldUserID)
		}
	}
	if m := reDataUploaderLabel.FindStringSubmatch(rawHTML); len(m) > 1 {
		if name := strings.TrimSpace(html.UnescapeString(m[1])); name != "" {
			out.Username = name
			out.MarkParsedField(UserDataFieldUsername)
		}
	}
	if m := reDataUploaderBadge.FindStringSubmatch(rawHTML); len(m) > 1 {
		if badge := strings.TrimSpace(html.UnescapeString(m[1])); badge != "" {
			out.UserLevel = badge
			out.MarkParsedField(UserDataFieldUserLevel)
		}
	}
	if m := reDataUploaderStats.FindStringSubmatch(rawHTML); len(m) > 1 {
		var stats []struct {
			Label string `json:"label"`
			Value string `json:"value"`
			Tone  string `json:"tone"`
		}
		if json.Unmarshal([]byte(html.UnescapeString(m[1])), &stats) == nil {
			for _, st := range stats {
				tone := strings.ToLower(strings.TrimSpace(st.Tone))
				label := strings.TrimSpace(st.Label)
				val := strings.TrimSpace(st.Value)
				switch {
				case tone == "uploaded" || strings.Contains(label, "上传"):
					if sz, ok := parseFileSizeBytesChecked(val); ok {
						out.Upload = sz
						gotUpload = true
						out.MarkParsedField(UserDataFieldUpload)
					}
				case tone == "downloaded" || strings.Contains(label, "下载"):
					if sz, ok := parseFileSizeBytesChecked(val); ok {
						out.Download = sz
						gotDownload = true
						out.MarkParsedField(UserDataFieldDownload)
					}
				case tone == "ratio" || strings.Contains(label, "分享率"):
					if val == "无限" || val == "無限" || strings.EqualFold(val, "inf") || val == "∞" {
						out.Ratio = 999.0
						gotRatio = true
						out.MarkParsedField(UserDataFieldRatio)
					} else if f, err := strconv.ParseFloat(strings.ReplaceAll(val, ",", ""), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
						out.Ratio = f
						gotRatio = true
						out.MarkParsedField(UserDataFieldRatio)
					}
				case tone == "bonus" || strings.Contains(label, "爆米花") || strings.Contains(label, "魔力"):
					if !strings.Contains(label, "做种积分") {
						if f, err := strconv.ParseFloat(strings.ReplaceAll(val, ",", ""), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
							out.Bonus = f
							gotBonus = true
							out.MarkParsedField(UserDataFieldBonus)
						}
					}
				case tone == "active" || strings.Contains(label, "活跃"):
					if am := reActiveUpDown.FindStringSubmatch(val); len(am) > 2 {
						if sv, err := strconv.Atoi(strings.ReplaceAll(am[1], ",", "")); err == nil {
							out.Seeding = sv
							gotSeeding = true
							out.MarkParsedField(UserDataFieldSeeding)
						}
						if lv, err := strconv.Atoi(strings.ReplaceAll(am[2], ",", "")); err == nil {
							out.Leeching = lv
							gotLeeching = true
							out.MarkParsedField(UserDataFieldLeeching)
						}
					}
				}
			}
		}
	}
	if !gotSeeding {
		targetHTML := userbarHTML
		if targetHTML == "" {
			targetHTML = rawHTML
		}
		if m := reMyTorrentSeeding.FindStringSubmatch(targetHTML); len(m) > 1 {
			if sv, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				out.Seeding = sv
				gotSeeding = true
				out.MarkParsedField(UserDataFieldSeeding)
			}
		} else if targetHTML != rawHTML {
			if m := reMyTorrentSeeding.FindStringSubmatch(rawHTML); len(m) > 1 {
				if sv, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
					out.Seeding = sv
					gotSeeding = true
					out.MarkParsedField(UserDataFieldSeeding)
				}
			}
		}
	}
	if !gotLeeching {
		targetHTML := userbarHTML
		if targetHTML == "" {
			targetHTML = rawHTML
		}
		if m := reMyTorrentLeeching.FindStringSubmatch(targetHTML); len(m) > 1 {
			if lv, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				out.Leeching = lv
				gotLeeching = true
				out.MarkParsedField(UserDataFieldLeeching)
			}
		} else if targetHTML != rawHTML {
			if m := reMyTorrentLeeching.FindStringSubmatch(rawHTML); len(m) > 1 {
				if lv, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
					out.Leeching = lv
					gotLeeching = true
					out.MarkParsedField(UserDataFieldLeeching)
				}
			}
		}
	}
	if (!gotSeeding || !gotLeeching) && userbarHTML != "" {
		arrowSeed, okSeed, arrowLeech, okLeech := extractActiveArrowCountsFromHTML(userbarHTML)
		if !gotSeeding && okSeed {
			out.Seeding = arrowSeed
			gotSeeding = true
			out.MarkParsedField(UserDataFieldSeeding)
		}
		if !gotLeeching && okLeech {
			out.Leeching = arrowLeech
			gotLeeching = true
			out.MarkParsedField(UserDataFieldLeeching)
		}
	}

	// 优先在用户栏切片内提取当前用户的 UserID 与 Username，避免正文种子列表/榜单中其他用户链接污染
	if out.UserID == "" || out.Username == "" {
		if userbarHTML != "" {
			ubUID, ubName := extractUserIdentityFromHTML(userbarHTML, out.UserID)
			if out.UserID == "" && ubUID != "" {
				out.UserID = ubUID
			}
			if out.Username == "" && ubName != "" {
				out.Username = ubName
			}
		}
		if out.Username == "" && out.UserID != "" {
			// 用户栏仅含带 UID 的统计链接、用户名链接在用户栏外侧时，按已确认 UID 精准定位用户名
			if _, matchedName := extractUserIdentityFromHTML(rawHTML, out.UserID); matchedName != "" {
				out.Username = matchedName
			}
		}
		if out.UserID == "" || out.Username == "" {
			if userbarHTML == "" {
				rawUID, rawName := extractUserIdentityFromHTML(rawHTML, out.UserID)
				if out.UserID == "" && rawUID != "" {
					out.UserID = rawUID
				}
				if out.Username == "" && rawName != "" {
					out.Username = rawName
				}
			} else if out.UserID == "" {
				// 有用户栏但用户栏未命中 UID 时谨慎回退整页
				rawUID, rawName := extractUserIdentityFromHTML(rawHTML, "")
				if rawUID != "" {
					out.UserID = rawUID
				}
				if out.Username == "" && rawName != "" {
					out.Username = rawName
				}
			}
		}
	}
	if strings.TrimSpace(out.UserID) != "" {
		out.MarkParsedField(UserDataFieldUserID)
	}
	if strings.TrimSpace(out.Username) != "" {
		out.MarkParsedField(UserDataFieldUsername)
	}
	if !gotUpload {
		if m := findMetric(reUploadText); len(m) > 1 {
			if sz, ok := parseFileSizeBytesChecked(m[1]); ok {
				out.Upload = sz
				out.MarkParsedField(UserDataFieldUpload)
			}
		}
	}
	if !gotDownload {
		if m := findMetric(reDownloadText); len(m) > 1 {
			if sz, ok := parseFileSizeBytesChecked(m[1]); ok {
				out.Download = sz
				out.MarkParsedField(UserDataFieldDownload)
			}
		}
	}
	parseRatioVal := func(raw string) (float64, bool) {
		r := strings.TrimSpace(raw)
		if r == "无限" || r == "無限" || strings.EqualFold(r, "inf") || r == "∞" {
			return 999.0, true
		}
		if f, err := strconv.ParseFloat(strings.ReplaceAll(r, ",", ""), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
		return 0, false
	}
	if !gotRatio {
		if m := findMetric(reRatioText); len(m) > 1 && !gotUpload && !gotDownload {
			if r, ok := parseRatioVal(m[1]); ok {
				out.Ratio = r
				out.MarkParsedField(UserDataFieldRatio)
			}
		} else if out.Download > 0 && out.HasParsedField(UserDataFieldUpload) && out.HasParsedField(UserDataFieldDownload) {
			out.Ratio = float64(out.Upload) / float64(out.Download)
			out.MarkParsedField(UserDataFieldRatio)
		} else if m := findMetric(reRatioText); len(m) > 1 {
			if r, ok := parseRatioVal(m[1]); ok {
				out.Ratio = r
				out.MarkParsedField(UserDataFieldRatio)
			}
		}
	}
	if !out.HasParsedField(UserDataFieldRatio) && out.Ratio == 0 && out.Download > 0 && out.Upload > 0 &&
		out.HasParsedField(UserDataFieldUpload) && out.HasParsedField(UserDataFieldDownload) {
		out.Ratio = float64(out.Upload) / float64(out.Download)
		out.MarkParsedField(UserDataFieldRatio)
	}

	if !gotBonus {
		// 1. 优先从用户栏解析标准 NexusPHP color_bonus 结构（天然支持任意自定义魔力货币名）
		if userbarHTML != "" {
			if v, hint, ok := extractColorBonusFromHTML(userbarHTML); ok {
				out.Bonus = v
				meta.bonusLabelHint = hint
				gotBonus = true
			} else if hint != "" {
				meta.bonusLabelHint = hint
			}
		}
	}
	if !gotBonus {
		// 2. 在用户栏内执行严格文本回退（存在用户栏时不回退正文 fullPlain 防止误抓收件箱/公告数字）
		if userbarPlain != "" {
			if v, ok := extractBonusFromPlain(userbarPlain, p.bonusRegex); ok {
				out.Bonus = v
				gotBonus = true
			}
		}
	}
	if !gotBonus {
		// 3. 检查详情页标准双列表格（兼容 userdetails.php 含自定义货币名或 mybonus.php 链接）
		hint := firstNonEmpty(meta.bonusLabelHint, bonusLabelHint)
		if v, ok := extractBonusFromDetailsTable(rawHTML, p.bonusRegex, hint); ok {
			out.Bonus = v
			gotBonus = true
		}
	}
	if !gotBonus && userbarHTML == "" {
		// 4. 无用户栏页面（如精简模板或详情页）最后尝试整页 color_bonus 与严格文本回退
		if v, hint, ok := extractColorBonusFromHTML(rawHTML); ok {
			out.Bonus = v
			if meta.bonusLabelHint == "" {
				meta.bonusLabelHint = hint
			}
			gotBonus = true
		} else if v, ok := extractBonusFromPlain(fullPlain, p.bonusRegex); ok {
			out.Bonus = v
			gotBonus = true
		}
	}
	if gotBonus {
		out.MarkParsedField(UserDataFieldBonus)
	}
	if !gotSeeding {
		// 存在用户栏时仅在用户栏内文本回退，禁止回退整页 fullPlain 误抓公告中的「做种积分/做种时间/积极做种」数字
		if userbarPlain != "" {
			if v, ok := extractSeedingCountFromPlain(userbarPlain, false); ok {
				out.Seeding = v
				gotSeeding = true
			}
		} else {
			if v, ok := extractSeedingCountFromPlain(fullPlain, true); ok {
				out.Seeding = v
				gotSeeding = true
			}
		}
	}
	if gotSeeding {
		out.MarkParsedField(UserDataFieldSeeding)
	}
	if !gotLeeching {
		if userbarPlain != "" {
			if v, ok := extractLeechingCountFromPlain(userbarPlain); ok {
				out.Leeching = v
				gotLeeching = true
			}
		} else {
			if v, ok := extractLeechingCountFromPlain(fullPlain); ok {
				out.Leeching = v
				gotLeeching = true
			}
		}
	}
	if gotLeeching {
		out.MarkParsedField(UserDataFieldLeeching)
	}
	meta.bonusParsed = gotBonus
	meta.seedingParsed = gotSeeding
	meta.leechingParsed = gotLeeching
	if m := findMetric(reUnreadText); len(m) > 1 {
		if v, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
			out.MessageUnread = v
			out.MarkParsedField(UserDataFieldMessageUnread)
		}
	} else if userbarHTML != "" && reUnreadInboxSlash.MatchString(userbarHTML) {
		if m := reUnreadInboxSlash.FindStringSubmatch(userbarHTML); len(m) > 1 {
			if v, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				out.MessageUnread = v
				out.MarkParsedField(UserDataFieldMessageUnread)
			}
		}
	} else if userbarPlain != "" {
		if m := reUnreadInboxNew.FindStringSubmatch(userbarPlain); len(m) > 1 {
			if v, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				out.MessageUnread = v
				out.MarkParsedField(UserDataFieldMessageUnread)
			}
		} else if reUnreadNoNew.MatchString(userbarPlain) {
			out.MessageUnread = 0
			out.MarkParsedField(UserDataFieldMessageUnread)
		} else if m := reUnreadInbox.FindStringSubmatch(userbarPlain); len(m) > 1 {
			if v, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				out.MessageUnread = v
				out.MarkParsedField(UserDataFieldMessageUnread)
			}
		}
	}
	if out.UserLevel == "" {
		out.UserLevel = extractHTMLUserLevel(userbarHTML, rawHTML, userbarPlain, fullPlain)
	}
	if strings.TrimSpace(out.UserLevel) != "" {
		out.MarkParsedField(UserDataFieldUserLevel)
	}
	if out.JoinAt == "" {
		out.JoinAt = extractHTMLJoinAt(rawHTML, fullPlain)
	}
	if strings.TrimSpace(out.JoinAt) != "" {
		out.MarkParsedField(UserDataFieldJoinAt)
	}
	if out.SeedingSize == 0 {
		if sz, ok := extractSeedingSizeSummaryFromHTML(rawHTML); ok && sz > 0 {
			out.SeedingSize = sz
			out.MarkParsedField(UserDataFieldSeedingSize)
		} else if gotSeeding && out.Seeding == 0 {
			out.MarkParsedField(UserDataFieldSeedingSize)
		}
	} else {
		out.MarkParsedField(UserDataFieldSeedingSize)
	}
	return out, meta, nil
}

var nexusPHPClassCSSMap = map[string]string{
	"peasant_name":       "Peasant",
	"user_name":          "User",
	"poweruser_name":     "Power User",
	"eliteuser_name":     "Elite User",
	"crazyuser_name":     "Crazy User",
	"insaneuser_name":    "Insane User",
	"veteranuser_name":   "Veteran User",
	"extremeuser_name":   "Extreme User",
	"ultimateuser_name":  "Ultimate User",
	"nexusmaster_name":   "Nexus Master",
	"vip_name":           "VIP",
	"retiree_name":       "Retiree",
	"uploader_name":      "Uploader",
	"moderator_name":     "Moderator",
	"administrator_name": "Administrator",
	"sysop_name":         "SysOp",
	"staffleader_name":   "Staff Leader",
}

func isUserLevelLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(label))
	low = strings.TrimRight(low, ":：")
	switch low {
	case "等级", "等級", "用户组", "用戶組", "用户等级", "用戶等級", "级别", "級別",
		"class", "rank", "user class", "level", "user level", "会员等级", "會員等級":
		return true
	}
	return false
}

func isJoinAtLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(label))
	low = strings.TrimRight(low, ":：")
	switch low {
	case "加入日期", "注册日期", "注册时间", "註冊日期", "註冊時間", "入站日期", "入站时间",
		"join date", "joined", "registered", "member since", "加入时间", "加入時間":
		return true
	}
	return false
}

func cleanExtractedUserLevel(raw string) string {
	s := strings.TrimSpace(html.UnescapeString(raw))
	if s == "" {
		return ""
	}
	// 在明显非等级分隔符或后续统计指标关键词处截断，防止吞并相邻字段
	s = reLevelStopKeywords.ReplaceAllString(s, "")
	if idx := strings.IndexAny(s, "|/·•;,]"); idx >= 0 {
		s = s[:idx]
	}
	// 去除首尾包裹括号与多余标点，保留中间合法符号（如 "Power User" / "User+" / "神兽"）
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "[]():：- ")
	s = strings.Join(strings.Fields(s), " ")
	// 排除误匹配到的纯标签词或通用占位图标 alt
	switch strings.ToLower(s) {
	case "", "class", "level", "rank", "icon", "img", "image", "avatar", "star", "badge", "未知", "无", "無", "none", "n/a":
		return ""
	}
	return s
}

func extractUserLevelFromTable(rawHTML string) string {
	for _, rm := range reNexusTableRow.FindAllStringSubmatch(rawHTML, -1) {
		cells := reNexusTableCell.FindAllStringSubmatch(rm[1], -1)
		if len(cells) < 2 {
			continue
		}
		label := strings.TrimSpace(htmlToReadablePlain(cells[0][2]))
		if !isUserLevelLabel(label) {
			continue
		}
		valHTML := cells[1][2]
		// 1) 优先提取等级徽章图片的 alt/title（许多 NexusPHP 站点等级列仅有 <img alt="Power User" title="Power User">）
		for _, im := range reImgAltTitle.FindAllStringSubmatch(valHTML, 4) {
			if lvl := cleanExtractedUserLevel(im[1]); lvl != "" {
				return lvl
			}
		}
		// 2) 提取单元格内可读文本（兼容 <b><span>Elite User</span></b> 等嵌套标签）
		valPlain := htmlToReadablePlain(valHTML)
		// 表格单元格若带括号附加说明（如 "Power User (进阶会员)"），先尝试去掉括号附注若主名有效
		if paren := strings.IndexAny(valPlain, "(（"); paren > 0 {
			if lvl := cleanExtractedUserLevel(valPlain[:paren]); lvl != "" {
				return lvl
			}
		}
		if lvl := cleanExtractedUserLevel(valPlain); lvl != "" {
			return lvl
		}
	}
	return ""
}

func extractUserLevelFromLinkClass(snippet string) string {
	if snippet == "" {
		return ""
	}
	for _, re := range []*regexp.Regexp{reUserLinkClassA, reUserLinkClassB} {
		for _, m := range re.FindAllStringSubmatch(snippet, 8) {
			if len(m) < 2 {
				continue
			}
			for _, cls := range strings.Fields(m[1]) {
				if mapped, ok := nexusPHPClassCSSMap[strings.ToLower(strings.TrimSpace(cls))]; ok {
					return mapped
				}
			}
		}
	}
	return ""
}

func extractHTMLUserLevel(userbarHTML, rawHTML, userbarPlain, fullPlain string) string {
	// 1. 优先从 userdetails.php 标准等级表格行提取
	if lvl := extractUserLevelFromTable(rawHTML); lvl != "" {
		return lvl
	}
	// 2. 优先从顶部用户栏的用户名链接 class="PowerUser_Name" 提取
	if lvl := extractUserLevelFromLinkClass(userbarHTML); lvl != "" {
		return lvl
	}
	// 3. 顶部用户栏文本标签匹配
	if userbarPlain != "" {
		if m := reLevelText.FindStringSubmatch(userbarPlain); len(m) > 1 {
			if lvl := cleanExtractedUserLevel(m[1]); lvl != "" {
				return lvl
			}
		}
	}
	// 4. 整页用户名链接 class 回退
	if lvl := extractUserLevelFromLinkClass(rawHTML); lvl != "" {
		return lvl
	}
	// 5. 整页文本标签回退
	if m := reLevelText.FindStringSubmatch(fullPlain); len(m) > 1 {
		if lvl := cleanExtractedUserLevel(m[1]); lvl != "" {
			return lvl
		}
	}
	return ""
}

func normalizeJoinAtString(raw string) string {
	m := reDateTimeExtract.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 4 {
		return ""
	}
	year, errY := strconv.Atoi(m[1])
	month, errM := strconv.Atoi(m[2])
	day, errD := strconv.Atoi(m[3])
	if errY != nil || errM != nil || errD != nil || year < 1995 || year > 2100 || month < 1 || month > 12 || day < 1 || day > 31 {
		return ""
	}
	if len(m) >= 6 && m[4] != "" && m[5] != "" {
		hour, errH := strconv.Atoi(m[4])
		min, errMi := strconv.Atoi(m[5])
		sec := 0
		if len(m) >= 7 && m[6] != "" {
			var errS error
			sec, errS = strconv.Atoi(m[6])
			if errS != nil || sec < 0 || sec > 59 {
				return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
			}
		}
		if errH == nil && errMi == nil && hour >= 0 && hour <= 23 && min >= 0 && min <= 59 {
			return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", year, month, day, hour, min, sec)
		}
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
}

func extractHTMLJoinAt(rawHTML, fullPlain string) string {
	// 1. 优先从 userdetails.php 表格行 <tr><td>加入日期</td><td>2021-05-03 08:09:10 (...)</td></tr> 提取
	for _, rm := range reNexusTableRow.FindAllStringSubmatch(rawHTML, -1) {
		cells := reNexusTableCell.FindAllStringSubmatch(rm[1], -1)
		if len(cells) < 2 {
			continue
		}
		label := strings.TrimSpace(htmlToReadablePlain(cells[0][2]))
		if !isJoinAtLabel(label) {
			continue
		}
		if norm := normalizeJoinAtString(htmlToReadablePlain(cells[1][2])); norm != "" {
			return norm
		}
	}
	// 2. 回退整页文本匹配
	if m := reJoinAtText.FindStringSubmatch(fullPlain); len(m) > 1 {
		if norm := normalizeJoinAtString(m[1]); norm != "" {
			return norm
		}
	}
	return ""
}

type jsonOrHTMLUserDataParser struct {
	schemaName string
	fallback   *htmlUserDataParser
}

func (p *jsonOrHTMLUserDataParser) Schema() string { return p.schemaName }

func (p *jsonOrHTMLUserDataParser) ParseHTMLOrJSON(body []byte, site *ResolvedSite) (*SiteUserData, error) {
	ud, _, err := p.parseHTMLOrJSONWithMeta(body, site, "")
	return ud, err
}

func (p *jsonOrHTMLUserDataParser) parseHTMLOrJSONWithMeta(body []byte, site *ResolvedSite, bonusLabelHint string) (*SiteUserData, htmlParseMeta, error) {
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") {
		fb, meta, err := p.fallback.parseHTMLWithMeta(body, site, bonusLabelHint)
		if err != nil {
			return fb, meta, err
		}
		if isEmptyUserData(fb) {
			msg := "站点返回非 JSON 页面且未解析到有效用户数据"
			if fb != nil {
				fb.ErrMsg = msg
			}
			return fb, meta, fmt.Errorf("%s", msg)
		}
		return fb, meta, nil
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		fb, meta, fbErr := p.fallback.parseHTMLWithMeta(body, site, bonusLabelHint)
		if fbErr != nil {
			return fb, meta, fbErr
		}
		if isEmptyUserData(fb) {
			msg := fmt.Sprintf("解析站点 JSON 用户数据失败: %v", err)
			if fb != nil {
				fb.ErrMsg = msg
			}
			return fb, meta, fmt.Errorf("%s", msg)
		}
		return fb, meta, nil
	}

	if apiErr := checkJSONUserDataEnvelope(p.schemaName, root); apiErr != nil {
		out := &SiteUserData{
			Schema:      p.schemaName,
			SeedingInfo: [][]float64{},
			ErrMsg:      apiErr.Error(),
			AuthFailed:  apiErr.Auth,
			UpdatedAt:   time.Now(),
		}
		if site != nil {
			out.Domain = site.Def.Domain
			out.SiteName = firstNonEmpty(site.Runtime.Name, site.Def.Name)
		}
		return out, htmlParseMeta{}, apiErr
	}

	// 定位有效用户信息节点（兼容 {data: {...}}, {response: {...}}, {user: {...}}, 顶层）
	node := root
	for _, k := range []string{"data", "response", "user", "profile"} {
		if sub, ok := node[k].(map[string]any); ok {
			node = sub
		}
	}
	// M-Team memberCount 嵌套
	countNode := node
	if mc, ok := node["memberCount"].(map[string]any); ok {
		countNode = mc
	} else if stats, ok := node["userstats"].(map[string]any); ok {
		countNode = stats
	}

	supported := allUserDataFields
	if strings.EqualFold(p.schemaName, "mtorrent") {
		supported = mtorrentSupportedUserDataFields
	}
	out := &SiteUserData{
		Schema:             p.schemaName,
		SeedingInfo:        [][]float64{},
		UpdatedAt:          time.Now(),
		SupportedFields:    supported,
		FieldPresenceKnown: true,
	}
	if site != nil {
		out.Domain = site.Def.Domain
		out.SiteName = firstNonEmpty(site.Runtime.Name, site.Def.Name)
	}

	if v, ok := lookupJSONString(node, "id", "uid", "user_id"); ok {
		out.UserID = v
		out.MarkParsedField(UserDataFieldUserID)
	}
	if v, ok := lookupJSONString(node, "username", "name", "nick"); ok {
		out.Username = v
		out.MarkParsedField(UserDataFieldUsername)
	}
	if v, ok := lookupJSONString(node, "roleName", "level", "role", "group", "class", "user_level"); ok {
		out.UserLevel = v
		if strings.EqualFold(p.schemaName, "mtorrent") {
			if mapped, mappedOK := mteamSysRoleNames[strings.TrimSpace(out.UserLevel)]; mappedOK {
				out.UserLevel = mapped
			}
		}
		out.MarkParsedField(UserDataFieldUserLevel)
	}
	if v, ok := lookupJSONString(node, "createdDate", "created_at", "registered_at", "added", "join_at"); ok {
		out.JoinAt = v
		out.MarkParsedField(UserDataFieldJoinAt)
	} else if ms, ok := node["memberStatus"].(map[string]any); ok {
		if mv, mok := lookupJSONString(ms, "createdDate", "created_at"); mok {
			out.JoinAt = mv
			out.MarkParsedField(UserDataFieldJoinAt)
		}
	}
	if v, ok := parseBytesOrNumChecked(firstAny(countNode["uploaded"], countNode["upload"], node["uploaded"], node["upload"])); ok {
		out.Upload = v
		out.MarkParsedField(UserDataFieldUpload)
	}
	if v, ok := parseBytesOrNumChecked(firstAny(countNode["downloaded"], countNode["download"], node["downloaded"], node["download"])); ok {
		out.Download = v
		out.MarkParsedField(UserDataFieldDownload)
	}
	if v, ok := parseJSONFloatChecked(firstAny(countNode["bonus"], node["bonus"], node["seedbonus"], node["karma"])); ok {
		out.Bonus = v
		out.MarkParsedField(UserDataFieldBonus)
	}
	if v, ok := parseJSONRatioChecked(firstAny(countNode["shareRate"], countNode["ratio"], node["ratio"])); ok {
		out.Ratio = v
		out.MarkParsedField(UserDataFieldRatio)
	} else if out.Download > 0 && out.HasParsedField(UserDataFieldUpload) && out.HasParsedField(UserDataFieldDownload) {
		out.Ratio = float64(out.Upload) / float64(out.Download)
		out.MarkParsedField(UserDataFieldRatio)
	}
	if v, ok := parseJSONIntChecked(firstAny(countNode["seeding"], node["seeding"], node["seeding_count"])); ok {
		out.Seeding = v
		out.MarkParsedField(UserDataFieldSeeding)
	}
	if v, ok := parseJSONIntChecked(firstAny(countNode["leeching"], node["leeching"], node["leeching_count"])); ok {
		out.Leeching = v
		out.MarkParsedField(UserDataFieldLeeching)
	}
	if v, ok := parseBytesOrNumChecked(firstAny(countNode["seedingSize"], countNode["seeding_size"], node["seeding_size"])); ok {
		out.SeedingSize = v
		out.MarkParsedField(UserDataFieldSeedingSize)
	} else if !strings.EqualFold(p.schemaName, "mtorrent") && out.HasParsedField(UserDataFieldSeeding) && out.Seeding == 0 {
		out.MarkParsedField(UserDataFieldSeedingSize)
	}
	if v, ok := parseBytesOrNumChecked(firstAny(countNode["leechingSize"], countNode["leeching_size"], node["leeching_size"])); ok {
		out.LeechingSize = v
		out.MarkParsedField(UserDataFieldLeechingSize)
	}
	if v, ok := parseJSONIntChecked(firstAny(node["unread"], node["unread_messages"], node["message_unread"], node["notifications"])); ok {
		out.MessageUnread = v
		out.MarkParsedField(UserDataFieldMessageUnread)
	}
	return out, htmlParseMeta{}, nil
}

func parseFileSizeBytesChecked(raw string) (int64, bool) {
	s := strings.TrimSpace(normalizeFileSizeSpaces(raw))
	if s == "" {
		return 0, false
	}
	m := reFileSizeNum.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0, false
	}
	numStr := strings.ReplaceAll(m[1], ",", "")
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, false
	}
	return ParseFileSizeBytes(s), true
}

func lookupJSONString(m map[string]any, keys ...string) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	if s := jsonStr(m, keys...); s != "" {
		return s, true
	}
	// 仅在全部候选键均无非空值时，检查是否存在显式空字符串（区分「键缺失/null」与「API 明确返回空串」）
	for _, k := range keys {
		if v, exists := m[k]; exists && v != nil {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s), true
			}
		}
	}
	return "", false
}

func parseJSONFloatChecked(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x, true
		}
	case float32:
		f := float64(x)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint64:
		return float64(x), true
	case json.Number:
		s := strings.ReplaceAll(strings.TrimSpace(normalizeFileSizeSpaces(x.String())), ",", "")
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(normalizeFileSizeSpaces(x)), ",", "")
		if s == "" {
			return 0, false
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func parseJSONRatioChecked(v any) (float64, bool) {
	if s, ok := v.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "无限" || trimmed == "無限" || strings.EqualFold(trimmed, "inf") || trimmed == "∞" {
			return 999.0, true
		}
	}
	return parseJSONFloatChecked(v)
}

func parseJSONIntChecked(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return int(x), true
		}
	case float32:
		f := float64(x)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int(f), true
		}
	case int:
		return x, true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case uint:
		return int(x), true
	case uint64:
		if x > math.MaxInt {
			return math.MaxInt, true
		}
		return int(x), true
	case json.Number:
		s := strings.ReplaceAll(strings.TrimSpace(x.String()), ",", "")
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int(f), true
		}
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(x), ",", "")
		if s == "" {
			return 0, false
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int(f), true
		}
	}
	return 0, false
}

func parseBytesOrNumChecked(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 0 {
			return int64(x), true
		}
		return 0, false
	case float32:
		f := float64(x)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			return int64(f), true
		}
		return 0, false
	case int:
		if x >= 0 {
			return int64(x), true
		}
		return 0, false
	case int32:
		if x >= 0 {
			return int64(x), true
		}
		return 0, false
	case int64:
		if x >= 0 {
			return x, true
		}
		return 0, false
	case uint:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return math.MaxInt64, true
		}
		return int64(x), true
	case json.Number:
		s := strings.ReplaceAll(strings.TrimSpace(x.String()), ",", "")
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			return int64(f), true
		}
		return 0, false
	case string:
		s := strings.TrimSpace(normalizeFileSizeSpaces(x))
		if s == "" {
			return 0, false
		}
		cleanNum := strings.ReplaceAll(s, ",", "")
		if n, err := strconv.ParseInt(cleanNum, 10, 64); err == nil && n >= 0 {
			return n, true
		}
		if f, err := strconv.ParseFloat(cleanNum, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			return int64(f), true
		}
		return parseFileSizeBytesChecked(s)
	}
	return 0, false
}

func parseBytesOrNum(v any) int64 {
	if n, ok := parseBytesOrNumChecked(v); ok {
		return n
	}
	return 0
}

func isAuthFailedCode(code string) bool {
	c := strings.ToLower(strings.TrimSpace(code))
	switch c {
	case "401", "403", "401001", "403001", "10001", "40100", "40300",
		"unauthorized", "unauthenticated", "forbidden", "invalid_token", "token_expired":
		return true
	}
	return false
}

func looksLikeAuthFailedMessage(msg string) bool {
	low := strings.ToLower(strings.TrimSpace(msg))
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"unauthorized", "unauthenticated", "forbidden", "bad credentials",
		"invalid credentials", "invalid token", "token expired", "invalid api",
		"api key", "not logged in", "login required", "please login",
		"未登录", "未授权", "鉴权失败", "鉴权失效", "认证失败", "凭证无效", "令牌失效", "令牌过期", "登录已过期", "cookie",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func hasAnyUserDataPayloadKey(root map[string]any) bool {
	for _, k := range []string{"data", "response", "user", "profile"} {
		if sub, ok := root[k].(map[string]any); ok && len(sub) > 0 {
			return true
		}
	}
	for _, k := range []string{"username", "name", "nick", "id", "uid", "user_id", "uploaded", "upload", "downloaded", "download", "memberCount", "userstats"} {
		if v, exists := root[k]; exists && v != nil {
			return true
		}
	}
	return false
}

// checkJSONUserDataEnvelope 统一校验 MTorrent / SunnyPT / RousiPro / Gazelle / Unit3D 等 JSON 用户数据响应信封，
// 在 HTTP 200 下拦截业务错误与鉴权失效，同时放行合法零数据新账号响应。
func checkJSONUserDataEnvelope(schema string, root map[string]any) *SiteAPIError {
	if len(root) == 0 {
		return nil
	}
	extractMsg := func() string {
		msg := truncateSafeMessage(jsonStr(root, "message", "msg", "error", "detail", "err_msg"), 160)
		if msg == "" {
			if errObj, ok := root["error"].(map[string]any); ok {
				msg = truncateSafeMessage(jsonStr(errObj, "message", "msg", "detail"), 160)
			}
		}
		return msg
	}

	// 1. 业务状态码字段：code / errno / errcode
	for _, key := range []string{"code", "errno", "errcode"} {
		rawCode, exists := root[key]
		if !exists || rawCode == nil {
			continue
		}
		codeStr := normalizeMTorrentRespCode(rawCode)
		lowCode := strings.ToLower(codeStr)
		if lowCode == "" || lowCode == "0" || lowCode == "200" || lowCode == "ok" || lowCode == "success" {
			continue
		}
		msg := extractMsg()
		return &SiteAPIError{
			Schema: schema,
			Code:   codeStr,
			Msg:    msg,
			Auth:   isAuthFailedCode(codeStr) || looksLikeAuthFailedMessage(msg),
		}
	}

	// 2. status 字段（如 Gazelle {"status":"failure","error":"bad credentials"} 或数值状态码）
	if rawStatus, exists := root["status"]; exists && rawStatus != nil {
		switch st := rawStatus.(type) {
		case bool:
			if !st {
				msg := extractMsg()
				return &SiteAPIError{
					Schema: schema,
					Code:   "false",
					Msg:    msg,
					Auth:   looksLikeAuthFailedMessage(msg),
				}
			}
		case string:
			low := strings.ToLower(strings.TrimSpace(st))
			switch low {
			case "failure", "fail", "error", "err", "unauthorized", "unauthenticated", "forbidden":
				msg := extractMsg()
				return &SiteAPIError{
					Schema: schema,
					Code:   strings.TrimSpace(st),
					Msg:    msg,
					Auth:   isAuthFailedCode(low) || looksLikeAuthFailedMessage(msg),
				}
			}
		case float64:
			codeStr := normalizeMTorrentRespCode(st)
			if codeStr != "" && codeStr != "0" && codeStr != "200" {
				msg := extractMsg()
				return &SiteAPIError{
					Schema: schema,
					Code:   codeStr,
					Msg:    msg,
					Auth:   isAuthFailedCode(codeStr) || looksLikeAuthFailedMessage(msg),
				}
			}
		}
	}

	// 3. success / ok 布尔失败信封
	for _, key := range []string{"success", "ok"} {
		if b, ok := root[key].(bool); ok && !b {
			msg := extractMsg()
			return &SiteAPIError{
				Schema: schema,
				Code:   key + "=false",
				Msg:    msg,
				Auth:   looksLikeAuthFailedMessage(msg),
			}
		}
	}

	// 4. 顶层显式 error 字段（非空字符串或错误对象）
	if rawErr, exists := root["error"]; exists && rawErr != nil {
		switch ev := rawErr.(type) {
		case string:
			s := strings.TrimSpace(ev)
			low := strings.ToLower(s)
			if s != "" && low != "false" && low != "0" && low != "none" && low != "ok" {
				msg := truncateSafeMessage(s, 160)
				return &SiteAPIError{
					Schema: schema,
					Msg:    msg,
					Auth:   looksLikeAuthFailedMessage(msg),
				}
			}
		case map[string]any:
			if len(ev) > 0 {
				msg := extractMsg()
				codeStr := normalizeMTorrentRespCode(ev["code"])
				return &SiteAPIError{
					Schema: schema,
					Code:   codeStr,
					Msg:    msg,
					Auth:   isAuthFailedCode(codeStr) || looksLikeAuthFailedMessage(msg),
				}
			}
		}
	}

	// 5. Laravel / Unit3D 风格无包裹鉴权报错（如 {"message":"Unauthenticated."} 且无任何用户字段）
	if !hasAnyUserDataPayloadKey(root) {
		msg := extractMsg()
		if looksLikeAuthFailedMessage(msg) {
			return &SiteAPIError{
				Schema: schema,
				Msg:    msg,
				Auth:   true,
			}
		}
	}
	return nil
}
