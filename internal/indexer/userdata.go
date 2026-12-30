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
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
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

// SiteUserData 对应存量 siteuserdata 表与前端展示投影。
type SiteUserData struct {
	Domain         string      `json:"domain"`
	SiteName       string      `json:"name,omitempty"`
	Schema         string      `json:"schema,omitempty"`
	Username       string      `json:"username"`
	UserID         string      `json:"userid"`
	UserLevel      string      `json:"user_level"`
	JoinAt         string      `json:"join_at"`
	Bonus          float64     `json:"bonus"`
	Upload         int64       `json:"upload"`
	Download       int64       `json:"download"`
	Ratio          float64     `json:"ratio"`
	Seeding               int         `json:"seeding"`
	Leeching              int         `json:"leeching"`
	SeedingSize           int64       `json:"seeding_size"`
	SeedingSizeUnknown    bool        `json:"seeding_size_unknown,omitempty"`
	LeechingSize          int64       `json:"leeching_size"`
	SeedingInfo           [][]float64 `json:"seeding_info"` // API 投影二维数组 [[seeders, size], ...]
	MessageUnread         int         `json:"message_unread"`
	MessageUnreadContents [][]string  `json:"message_unread_contents,omitempty"` // 存量表契约 [[title, date, content], ...]
	ErrMsg                string      `json:"err_msg,omitempty"`
	AuthFailed            bool        `json:"auth_failed,omitempty"`
	UpdatedAt             time.Time   `json:"updated_at"`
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

// ParsePayload 直接对给定响应内容（HTML 或 JSON）执行指定 schema 的用户数据解析。
func (e *UserDataEngine) ParsePayload(schema string, body []byte, site *ResolvedSite) (*SiteUserData, error) {
	p, ok := e.parsers[strings.ToLower(strings.TrimSpace(schema))]
	if !ok {
		p = e.parsers["nexusphp"]
	}
	data, err := p.ParseHTMLOrJSON(body, site)
	if err != nil {
		// JSON 业务错误或结构化 API 错误严禁回退给 HTML 解析器吞掉
		var apiErr *SiteAPIError
		if errors.As(err, &apiErr) || strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
			return data, err
		}
		// 允许非 JSON 场景失败时回退通用 NexusPhp HTML 解析
		if fallback, ok := e.parsers["nexusphp"]; ok && p != fallback {
			if fbData, fbErr := fallback.ParseHTMLOrJSON(body, site); fbErr == nil {
				fbData.Schema = p.Schema()
				return fbData, nil
			}
		}
		return data, err
	}
	return data, nil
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
	ud, perr := e.ParsePayload(schema, body, site)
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
		fbUD, fbAuthFailed := e.trySPAFallbackUserData(ctx, cli, site, schema, headers, targetURL)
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
		e.enrichNexusPHPUserData(ctx, cli, site, schema, targetURL, headers, ud)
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
			ud.Seeding = jsonInt(v)
			peerStatusOK = true
		}
		if v := firstAny(data["leecher"], data["leecherCount"]); v != nil {
			ud.Leeching = jsonInt(v)
		}
	} else if err != nil {
		if l := e.getLogger(); l != nil {
			l.DebugContext(ctx, fmt.Sprintf("站点[%s]补全 MTorrent 做种状态跳过: %v", siteName, err), "site", siteName, "domain", site.Def.Domain)
		}
	}

	// 若实时做种状态明确返回 0，则无需再拉取做种明细列表
	if peerStatusOK && ud.Seeding == 0 {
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
		} else if completed && rowCount > 0 {
			ud.Seeding = rowCount
		}
	}
	if completed && (totalSize > 0 || len(seedingInfo) > 0) {
		ud.SeedingSize = totalSize
		ud.SeedingInfo = seedingInfo
		ud.SeedingSizeUnknown = false
	} else if !completed && ud.Seeding > 0 && ud.SeedingSize == 0 {
		ud.SeedingSizeUnknown = true
	}
}

const (
	nexusPHPMaxSeedingPages = 10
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

// enrichNexusPHPUserData 按需为 NexusPHP HTML 站点补齐 join_at、user_level 与 seeding_size：
//  1. 仅当缺少 join_at、user_level 或做种体积未知且存在有效 UserID 时才请求 userdetails.php?id=<uid>；
//  2. 若 userdetails.php 仍未包含总做种体积且 ud.Seeding > 0，再分页抓取 getusertorrentlistajax.php?userid=<uid>&type=seeding；
//  3. 遇到分页截断（超过 nexusPHPMaxSeedingPages）或中途请求失败时严禁将半截累加值写入 SeedingSize，而是标记 SeedingSizeUnknown=true。
func (e *UserDataEngine) enrichNexusPHPUserData(ctx context.Context, cli *http.Client, site *ResolvedSite, schema, primaryRawURL string, headers map[string]string, ud *SiteUserData) {
	if ud == nil || cli == nil || ctx.Err() != nil {
		return
	}
	uid := strings.TrimSpace(ud.UserID)
	if uid == "" {
		if ud.Seeding > 0 && ud.SeedingSize == 0 {
			ud.SeedingSizeUnknown = true
		}
		return
	}
	primaryURL, err := url.Parse(strings.TrimSpace(primaryRawURL))
	if err != nil || primaryURL == nil || primaryURL.Host == "" {
		if ud.Seeding > 0 && ud.SeedingSize == 0 {
			ud.SeedingSizeUnknown = true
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
	needSeedingSize := ud.Seeding > 0 && ud.SeedingSize == 0

	// 1. 仅在缺少任一字段且当前主页面不是 userdetails.php 时请求 userdetails.php?id=<uid>
	if (needJoinAt || needLevel || needSeedingSize) && !strings.Contains(strings.ToLower(primaryURL.Path), "userdetails.php") {
		detailURL := base + "/userdetails.php?id=" + url.QueryEscape(uid)
		if detailBody, derr := e.fetchSameOriginHTML(ctx, auxCli, site, primaryURL, detailURL, headers); derr == nil && len(detailBody) > 0 {
			if extra, perr := e.ParsePayload(schema, detailBody, site); perr == nil && extra != nil {
				if strings.TrimSpace(ud.JoinAt) == "" && strings.TrimSpace(extra.JoinAt) != "" {
					ud.JoinAt = extra.JoinAt
				}
				if extra.UserLevel != "" && (strings.TrimSpace(ud.UserLevel) == "" || isNumericString(ud.UserLevel)) {
					ud.UserLevel = extra.UserLevel
				}
				if ud.Seeding == 0 && extra.Seeding > 0 {
					ud.Seeding = extra.Seeding
				}
				if ud.Leeching == 0 && extra.Leeching > 0 {
					ud.Leeching = extra.Leeching
				}
				if ud.SeedingSize == 0 && extra.SeedingSize > 0 {
					ud.SeedingSize = extra.SeedingSize
					ud.SeedingSizeUnknown = false
				}
				if len(ud.SeedingInfo) == 0 && len(extra.SeedingInfo) > 0 {
					ud.SeedingInfo = extra.SeedingInfo
				}
			}
		}
	}

	// 若明确 0 做种，无需请求做种列表接口，明确标记 SeedingSizeKnown（即 SeedingSizeUnknown=false）
	if ud.Seeding <= 0 {
		ud.SeedingSizeUnknown = false
		return
	}
	if ud.SeedingSize > 0 {
		ud.SeedingSizeUnknown = false
		return
	}

	// 2. 分页拉取 getusertorrentlistajax.php?userid=<uid>&type=seeding 汇总真实做种体积
	totalSize, seedingInfo, ok := e.fetchNexusPHPSeedingSize(ctx, auxCli, site, primaryURL, base, uid, headers)
	if !ok {
		// 分页截断或中途失败：严禁写入半截累加值，保持 0 并显式标记未知
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = true
		return
	}
	if totalSize == 0 && ud.Seeding > 0 && len(seedingInfo) == 0 {
		// 站点声明在做种但 ajax 返回空/无法识别结构，避免伪造为 0
		ud.SeedingSize = 0
		ud.SeedingSizeUnknown = true
		return
	}
	ud.SeedingSize = totalSize
	ud.SeedingSizeUnknown = false
	if len(seedingInfo) > 0 {
		ud.SeedingInfo = seedingInfo
	}
}

func (e *UserDataEngine) fetchNexusPHPSeedingSize(
	ctx context.Context,
	auxCli *http.Client,
	site *ResolvedSite,
	primaryURL *url.URL,
	base, uid string,
	headers map[string]string,
) (int64, [][]float64, bool) {
	var (
		totalSize   int64
		seedingInfo = make([][]float64, 0, 32)
		parsedAny   bool
		curPage     = 0
		visitedPage = make(map[int]bool)
	)

	for pageCount := 1; pageCount <= nexusPHPMaxSeedingPages; pageCount++ {
		if pageCount > 1 && !sleepWithContext(ctx, nexusPHPSeedingPageDelay) {
			return 0, nil, false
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
			return 0, nil, false
		}

		// 若站点直接给出做种总体积汇总文本（常见于魔改 NexusPHP ajax 顶部汇总行），直接采信
		if pageCount == 1 {
			if sumBytes, ok := extractSeedingSizeSummaryFromHTML(string(body)); ok && sumBytes > 0 {
				return sumBytes, nil, true
			}
		}

		pageSize, pageRows, pageInfo, emptyConfirmed := parseNexusPHPSeedingTableHTML(string(body))
		if pageRows > 0 {
			parsedAny = true
			totalSize += pageSize
			seedingInfo = append(seedingInfo, pageInfo...)
		} else if pageCount == 1 && emptyConfirmed {
			return 0, [][]float64{}, true
		} else if pageCount == 1 {
			// 首页既无汇总、无种子行也无明确空列表提示，判定为无法解析结构
			return 0, nil, false
		}

		nextPage, hasNext := detectNexusPHPNextSeedingPage(string(body), curPage, visitedPage)
		if !hasNext {
			return totalSize, seedingInfo, parsedAny
		}
		if pageCount == nexusPHPMaxSeedingPages {
			// 达到最大分页上限但仍存在未读取的后续页：发生截断，严禁写入半截累加值！
			return 0, nil, false
		}
		curPage = nextPage
	}
	return 0, nil, false
}

var (
	reNexusTableBlock   = regexp.MustCompile(`(?is)<table\b[^>]*>.*?</table>`)
	reNexusTableRow     = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	reNexusTableCell    = regexp.MustCompile(`(?is)<t([hd])\b[^>]*>(.*?)</t[hd]>`)
	reNexusPureSizeCell = regexp.MustCompile(`(?i)^\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))\s*$`)
	reNexusAnySizeText  = regexp.MustCompile(`(?i)([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
	reNexusAjaxPageParam = regexp.MustCompile(`(?i)(?:getusertorrentlistajax\.php[^"'<>\s]*|[?&])page=(\d+)`)
	reNexusEmptySeeding  = regexp.MustCompile(`(?i)(?:没有记录|沒有記錄|暂无记录|暫無記錄|无做种|無做種|nothing\s+found|no\s+(?:seeding|torrents?)|共\s*0\s*条)`)
	reSeedingSizeSummary = regexp.MustCompile(`(?i)(?:当前做种体积|當前做種體積|当前做种大小|當前做種大小|做种总体积|做種總體積|做种总大小|做種總大小|做种体积|做種體積|保种体积|保種體積|做种大小|做種大小|总做种体积|總做種體積|Total\s*Seeding\s*Size|Seeding\s*Size)\]?\s*[:：]?\s*([\d,.]+\s*(?:Pi?B|Ti?B|Gi?B|Mi?B|Ki?B|B))`)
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

func (e *UserDataEngine) trySPAFallbackUserData(ctx context.Context, cli *http.Client, site *ResolvedSite, schema string, headers map[string]string, triedURL string) (*SiteUserData, bool) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return nil, false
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
					return parsed, false
				}
			}
			continue
		}
		if IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(string(fbBody)) {
			authFailed = true
			continue
		}
		if parsed, perr := e.ParsePayload(schema, fbBody, site); perr == nil && !isEmptyUserData(parsed) {
			return parsed, false
		}
	}
	return nil, authFailed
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
	if dst.Upload == 0 && extra.Upload > 0 {
		dst.Upload = extra.Upload
	}
	if dst.Download == 0 && extra.Download > 0 {
		dst.Download = extra.Download
	}
	if dst.Ratio == 0 && extra.Ratio > 0 {
		dst.Ratio = extra.Ratio
	}
	if dst.Bonus == 0 && extra.Bonus > 0 {
		dst.Bonus = extra.Bonus
	}
	if dst.Seeding == 0 && extra.Seeding > 0 {
		dst.Seeding = extra.Seeding
	}
	if dst.Leeching == 0 && extra.Leeching > 0 {
		dst.Leeching = extra.Leeching
	}
	if dst.JoinAt == "" && extra.JoinAt != "" {
		dst.JoinAt = extra.JoinAt
	}
	if dst.SeedingSize == 0 && extra.SeedingSize > 0 {
		dst.SeedingSize = extra.SeedingSize
		dst.SeedingSizeUnknown = false
	}
	if extra.UserLevel != "" && (dst.UserLevel == "" || isNumericString(dst.UserLevel)) {
		dst.UserLevel = extra.UserLevel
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
	reUserIDHref   = regexp.MustCompile(`userdetails\.php\?id=(\d+)`)
	reUploadText   = regexp.MustCompile(`(?i)(?:上传量|上傳量|上传|上傳|Uploaded|UL)\]?\s*[:：]?\s*([\d,.]+\s*(?:PB|PiB|TB|TiB|GB|GiB|MB|MiB|KB|KiB|B))`)
	reDownloadText = regexp.MustCompile(`(?i)(?:下载量|下載量|下载|下載|Downloaded|DL)\]?\s*[:：]?\s*([\d,.]+\s*(?:PB|PiB|TB|TiB|GB|GiB|MB|MiB|KB|KiB|B))`)
	reRatioText    = regexp.MustCompile(`(?i)(?:分享率|比率|Ratio)\]?\s*[:：]?\s*(无限|無限|Inf|∞|[\d,.]+)`)
	reSeedingText  = regexp.MustCompile(`(?i)(?:当前做种数|當前做種數|当前做种|當前做種|做种数|做種數|做种中|做種中|做种|做種|Torrents\s*seeding|Seeding|Active\s*Seed)\]?\s*[:：]?\s*([\d,]+)`)
	reLeechingText = regexp.MustCompile(`(?i)(?:当前下载数|當前下載數|当前下载|當前下載|下载数|下載數|下载中|下載中|Torrents\s*leeching|Leeching)\]?\s*[:：]?\s*([\d,]+)`)
	reUnreadText        = regexp.MustCompile(`(?i)(?:未读消息|未讀消息|新短讯|新短訊|Unread)\]?\s*[:：]?\s*([\d,]+)`)
	reUnreadInboxNew    = regexp.MustCompile(`(?i)(?:inbox|收件箱)[^()\r\n]{0,40}\(\s*([\d,]+)\s*(?:新|new|未读|未讀)`)
	reUnreadInboxSlash  = regexp.MustCompile(`(?i)(?:收件箱|收件匣|inbox)\s*[:：]?\s*[\d,]+\s*/\s*([\d,]+)`)
	reUnreadNoNew       = regexp.MustCompile(`(?i)(?:无新短讯|無新短訊|no\s+new\s+messages?)`)
	reUnreadInbox       = regexp.MustCompile(`(?i)\binbox\s*[:：]?\s*([\d,]+)`)
	reTTGArrowSeeding   = regexp.MustCompile(`(?i)<img\b[^>]*src=["']?/pic/arrowup\.gif["']?[^>]*>(?:(?:\s|&nbsp;|<[^>]+>)*?)([\d,]+)`)
	reTTGArrowLeeching  = regexp.MustCompile(`(?i)<img\b[^>]*src=["']?/pic/arrowdown\.gif["']?[^>]*>(?:(?:\s|&nbsp;|<[^>]+>)*?)([\d,]+)`)
	reLevelText         = regexp.MustCompile(`(?i)(?:用户等级|用戶等級|等级|等級|用户组|用戶組|级别|級別|User\s*Class|Class|Rank|Level)\]?\s*[:：]?\s*\[?([A-Za-z0-9_+\-\.\s\p{Han}]{1,40})`)
	reLevelStopKeywords = regexp.MustCompile(`(?i)(?:\s+(?:上传量|上傳量|上传|上傳|下载量|下載量|下载|下載|分享率|比率|魔力值?|积分|積分|爆米花|胡萝卜|憨豆|当前做种|當前做種|做种|做種|当前|當前|邀请|邀請|加入日期|注册日期|註冊日期|入站|消息|短讯|短訊)|\s+(?:Uploaded|Downloaded|Ratio|Bonus|Karma|Seeding|Leeching|Join|Joined|Registered|UID|ID)(?:\b|[:：\s])).*$`)
	reUserLinkClassA    = regexp.MustCompile(`(?i)<a\b[^>]*href=["'][^"']*userdetails\.php\?id=\d+[^"']*["'][^>]*class=["']([^"']+)["']`)
	reUserLinkClassB    = regexp.MustCompile(`(?i)<a\b[^>]*class=["']([^"']+)["'][^>]*href=["'][^"']*userdetails\.php\?id=\d+[^"']*["']`)
	reJoinAtText        = regexp.MustCompile(`(?i)(?:加入日期|注册日期|注册时间|註冊日期|註冊時間|入站日期|入站时间|Join\s*date|Joined|Registered|Member\s*since)\]?\s*[:：]?\s*(\d{4}[-/年]\d{1,2}[-/月]\d{1,2}(?:[日\sT]+\d{1,2}:\d{2}(?::\d{2})?)?)`)
	reDateTimeExtract   = regexp.MustCompile(`(\d{4})[-/年](\d{1,2})[-/月](\d{1,2})日?(?:[\sT]+(\d{1,2}):(\d{2})(?::(\d{2}))?)?`)
	reUsernameHTML = regexp.MustCompile(`userdetails\.php\?id=\d+(?:["']|\s)[^>]*>(?:<[^>]+>)*([^<]{1,40})`)
	reScriptStyle  = regexp.MustCompile(`(?is)<(?:script|style)\b[^>]*>.*?</(?:script|style)>`)
	reImgAltTitle  = regexp.MustCompile(`(?i)<img\b[^>]*?\b(?:title|alt)="([^"]{1,32})"[^>]*>`)
	reHTMLTags     = regexp.MustCompile(`<[^>]+>`)
	// 适配新版 NexusPHP / Audiences 现代化顶部用户栏（指标封装在 data-uploader-* 属性与 mytorrent 链接中）
	reDataUploaderStats = regexp.MustCompile(`(?i)data-uploader-stats="([^"]+)"`)
	reDataUploaderLabel = regexp.MustCompile(`(?i)data-uploader-label="([^"]+)"`)
	reDataUploaderBadge = regexp.MustCompile(`(?i)data-uploader-badge="([^"]+)"`)
	reDataUploaderUID   = regexp.MustCompile(`(?i)data-uploader-meta-primary="[^"]*?UID\s*(\d+)[^"]*"`)
	reMyTorrentSeeding  = regexp.MustCompile(`(?i)mytorrent=seeding[^>]*>[^0-9<]*([\d,]+)`)
	reMyTorrentLeeching = regexp.MustCompile(`(?i)mytorrent=leeching[^>]*>[^0-9<]*([\d,]+)`)
	reActiveUpDown      = regexp.MustCompile(`↑\s*([\d,]+)\s*/\s*↓\s*([\d,]+)`)
)

// extractUserbarSection 优先截取 NexusPHP / TTG / 现代站点顶部用户栏 HTML 片段，避免页面正文公告与种子列表数字误污染指标。
func extractUserbarSection(cleanHTML string) string {
	for _, marker := range []string{`id="info_block"`, `id='info_block'`, `id="user-info-scroll"`, `class="site-userbar`} {
		if idx := strings.Index(cleanHTML, marker); idx >= 0 {
			start := max(0, idx-1200)
			end := min(len(cleanHTML), idx+8000)
			return cleanHTML[start:end]
		}
	}
	// TTG (totheglory.im) 顶部用户信息栏无 info_block ID，使用多语言锚点（含全语言通用 /pic/arrowup.gif）
	// 并将右边界收敛至所在 </td>/</table> 闭合处，杜绝正文热门种子做种数（如 1236/1248）污染用户指标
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

// htmlToReadablePlain 将 HTML 转为可读纯文本，保留 <img alt/title> 图标语义标签（适配 HHanclub / OpenCD / TJUPT 等图标指标栏）并解码 &nbsp; 等实体。
func htmlToReadablePlain(raw string) string {
	expanded := reImgAltTitle.ReplaceAllString(raw, " $1 ")
	stripped := reHTMLTags.ReplaceAllString(expanded, " ")
	unescaped := html.UnescapeString(stripped)
	unescaped = strings.ReplaceAll(unescaped, "\u00a0", " ")
	return strings.Join(strings.Fields(unescaped), " ")
}

func extractCleanUsernameFromHTML(cleanHTML string) string {
	matches := reUsernameHTML.FindAllStringSubmatch(cleanHTML, 12)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := strings.TrimSpace(html.UnescapeString(m[1]))
		if name == "" {
			continue
		}
		// 跳过明显为脚本碎片、标点或通用功能按钮文本的链接
		if strings.ContainsAny(name, "{};()<>=") {
			continue
		}
		switch name {
		case "个人中心", "個人中心", "我的", "详情", "詳情", "查看", "访问网络":
			continue
		}
		return name
	}
	return ""
}

type htmlUserDataParser struct {
	schemaName string
	bonusRegex string
}

func (p *htmlUserDataParser) Schema() string { return p.schemaName }

func (p *htmlUserDataParser) ParseHTMLOrJSON(body []byte, site *ResolvedSite) (*SiteUserData, error) {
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
		Schema:      p.schemaName,
		SeedingInfo: [][]float64{},
		UpdatedAt:   time.Now(),
	}
	if site != nil {
		out.Domain = site.Def.Domain
		out.SiteName = firstNonEmpty(site.Runtime.Name, site.Def.Name)
	}

	// 优先解析新版 NexusPHP / Audiences 顶部栏结构化属性（避免标签剥离导致上传/下载归零及页面正文数字误污染爆米花/做种数）
	var (
		gotUpload   bool
		gotDownload bool
		gotRatio    bool
		gotBonus    bool
		gotSeeding  bool
		gotLeeching bool
	)
	if m := reDataUploaderUID.FindStringSubmatch(rawHTML); len(m) > 1 {
		out.UserID = strings.TrimSpace(m[1])
	}
	if m := reDataUploaderLabel.FindStringSubmatch(rawHTML); len(m) > 1 {
		out.Username = strings.TrimSpace(html.UnescapeString(m[1]))
	}
	if m := reDataUploaderBadge.FindStringSubmatch(rawHTML); len(m) > 1 {
		out.UserLevel = strings.TrimSpace(html.UnescapeString(m[1]))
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
					out.Upload = ParseFileSizeBytes(val)
					gotUpload = true
				case tone == "downloaded" || strings.Contains(label, "下载"):
					out.Download = ParseFileSizeBytes(val)
					gotDownload = true
				case tone == "ratio" || strings.Contains(label, "分享率"):
					if val == "无限" || strings.EqualFold(val, "inf") || val == "∞" {
						out.Ratio = 999.0
					} else {
						out.Ratio, _ = strconv.ParseFloat(strings.ReplaceAll(val, ",", ""), 64)
					}
					gotRatio = true
				case tone == "bonus" || strings.Contains(label, "爆米花") || strings.Contains(label, "魔力"):
					if !strings.Contains(label, "做种积分") {
						out.Bonus, _ = strconv.ParseFloat(strings.ReplaceAll(val, ",", ""), 64)
						gotBonus = true
					}
				case tone == "active" || strings.Contains(label, "活跃"):
					if am := reActiveUpDown.FindStringSubmatch(val); len(am) > 2 {
						out.Seeding, _ = strconv.Atoi(strings.ReplaceAll(am[1], ",", ""))
						out.Leeching, _ = strconv.Atoi(strings.ReplaceAll(am[2], ",", ""))
						gotSeeding = true
						gotLeeching = true
					}
				}
			}
		}
	}
	if !gotSeeding {
		if m := reMyTorrentSeeding.FindStringSubmatch(rawHTML); len(m) > 1 {
			out.Seeding, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
			gotSeeding = true
		} else if userbarHTML != "" {
			if m := reTTGArrowSeeding.FindStringSubmatch(userbarHTML); len(m) > 1 {
				out.Seeding, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
				gotSeeding = true
			}
		}
	}
	if !gotLeeching {
		if m := reMyTorrentLeeching.FindStringSubmatch(rawHTML); len(m) > 1 {
			out.Leeching, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
			gotLeeching = true
		} else if userbarHTML != "" {
			if m := reTTGArrowLeeching.FindStringSubmatch(userbarHTML); len(m) > 1 {
				out.Leeching, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
				gotLeeching = true
			}
		}
	}

	if out.UserID == "" {
		if m := reUserIDHref.FindStringSubmatch(rawHTML); len(m) > 1 {
			out.UserID = m[1]
		}
	}
	if out.Username == "" {
		if userbarHTML != "" {
			out.Username = extractCleanUsernameFromHTML(userbarHTML)
		}
		if out.Username == "" {
			out.Username = extractCleanUsernameFromHTML(rawHTML)
		}
	}
	if !gotUpload {
		if m := findMetric(reUploadText); len(m) > 1 {
			out.Upload = ParseFileSizeBytes(m[1])
		}
	}
	if !gotDownload {
		if m := findMetric(reDownloadText); len(m) > 1 {
			out.Download = ParseFileSizeBytes(m[1])
		}
	}
	if !gotRatio {
		if m := findMetric(reRatioText); len(m) > 1 && !gotUpload && !gotDownload {
			r := strings.TrimSpace(m[1])
			if r == "无限" || r == "無限" || strings.EqualFold(r, "inf") || r == "∞" {
				out.Ratio = 999.0
			} else {
				out.Ratio, _ = strconv.ParseFloat(strings.ReplaceAll(r, ",", ""), 64)
			}
		} else if out.Download > 0 {
			out.Ratio = float64(out.Upload) / float64(out.Download)
		} else if m := findMetric(reRatioText); len(m) > 1 {
			r := strings.TrimSpace(m[1])
			if r == "无限" || r == "無限" || strings.EqualFold(r, "inf") || r == "∞" {
				out.Ratio = 999.0
			} else {
				out.Ratio, _ = strconv.ParseFloat(strings.ReplaceAll(r, ",", ""), 64)
			}
		}
	}
	if out.Ratio == 0 && out.Download > 0 && out.Upload > 0 {
		out.Ratio = float64(out.Upload) / float64(out.Download)
	}

	if !gotBonus {
		bonusRe := regexp.MustCompile(`(?i)(?:` + p.bonusRegex + `)\]?\s*(?:\[[^\]]*\])?\s*[:：]?\s*([\d,.]+)`)
		if m := findMetric(bonusRe); len(m) > 1 {
			out.Bonus, _ = strconv.ParseFloat(strings.ReplaceAll(m[1], ",", ""), 64)
		}
	}
	if !gotSeeding {
		if m := findMetric(reSeedingText); len(m) > 1 {
			out.Seeding, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		}
	}
	if !gotLeeching {
		if m := findMetric(reLeechingText); len(m) > 1 {
			out.Leeching, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		}
	}
	if m := findMetric(reUnreadText); len(m) > 1 {
		out.MessageUnread, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
	} else if userbarHTML != "" && reUnreadInboxSlash.MatchString(userbarHTML) {
		if m := reUnreadInboxSlash.FindStringSubmatch(userbarHTML); len(m) > 1 {
			out.MessageUnread, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		}
	} else if userbarPlain != "" {
		if m := reUnreadInboxNew.FindStringSubmatch(userbarPlain); len(m) > 1 {
			out.MessageUnread, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		} else if reUnreadNoNew.MatchString(userbarPlain) {
			out.MessageUnread = 0
		} else if m := reUnreadInbox.FindStringSubmatch(userbarPlain); len(m) > 1 {
			out.MessageUnread, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		}
	}
	if out.UserLevel == "" {
		out.UserLevel = extractHTMLUserLevel(userbarHTML, rawHTML, userbarPlain, fullPlain)
	}
	if out.JoinAt == "" {
		out.JoinAt = extractHTMLJoinAt(rawHTML, fullPlain)
	}
	if out.SeedingSize == 0 {
		if sz, ok := extractSeedingSizeSummaryFromHTML(rawHTML); ok && sz > 0 {
			out.SeedingSize = sz
		}
	}
	return out, nil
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
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") {
		fb, err := p.fallback.ParseHTMLOrJSON(body, site)
		if err != nil {
			return fb, err
		}
		if isEmptyUserData(fb) {
			msg := "站点返回非 JSON 页面且未解析到有效用户数据"
			if fb != nil {
				fb.ErrMsg = msg
			}
			return fb, fmt.Errorf("%s", msg)
		}
		return fb, nil
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		fb, fbErr := p.fallback.ParseHTMLOrJSON(body, site)
		if fbErr != nil {
			return fb, fbErr
		}
		if isEmptyUserData(fb) {
			msg := fmt.Sprintf("解析站点 JSON 用户数据失败: %v", err)
			if fb != nil {
				fb.ErrMsg = msg
			}
			return fb, fmt.Errorf("%s", msg)
		}
		return fb, nil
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
		return out, apiErr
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

	out := &SiteUserData{
		Schema:      p.schemaName,
		SeedingInfo: [][]float64{},
		UpdatedAt:   time.Now(),
	}
	if site != nil {
		out.Domain = site.Def.Domain
		out.SiteName = firstNonEmpty(site.Runtime.Name, site.Def.Name)
	}

	out.UserID = jsonStr(node, "id", "uid", "user_id")
	out.Username = jsonStr(node, "username", "name", "nick")
	out.UserLevel = jsonStr(node, "roleName", "level", "role", "group", "class", "user_level")
	if strings.EqualFold(p.schemaName, "mtorrent") {
		if mapped, ok := mteamSysRoleNames[strings.TrimSpace(out.UserLevel)]; ok {
			out.UserLevel = mapped
		}
	}
	out.JoinAt = jsonStr(node, "createdDate", "created_at", "registered_at", "added", "join_at")
	if out.JoinAt == "" {
		if ms, ok := node["memberStatus"].(map[string]any); ok {
			out.JoinAt = jsonStr(ms, "createdDate", "created_at")
		}
	}
	out.Upload = parseBytesOrNum(firstAny(countNode["uploaded"], countNode["upload"], node["uploaded"], node["upload"]))
	out.Download = parseBytesOrNum(firstAny(countNode["downloaded"], countNode["download"], node["downloaded"], node["download"]))
	out.Bonus = toFloat64(firstAny(countNode["bonus"], node["bonus"], node["seedbonus"], node["karma"]), 0)
	out.Ratio = toFloat64(firstAny(countNode["shareRate"], countNode["ratio"], node["ratio"]), 0)
	if out.Ratio == 0 && out.Download > 0 {
		out.Ratio = float64(out.Upload) / float64(out.Download)
	}
	out.Seeding = jsonInt(firstAny(countNode["seeding"], node["seeding"], node["seeding_count"]))
	out.Leeching = jsonInt(firstAny(countNode["leeching"], node["leeching"], node["leeching_count"]))
	out.SeedingSize = parseBytesOrNum(firstAny(countNode["seedingSize"], countNode["seeding_size"], node["seeding_size"]))
	out.LeechingSize = parseBytesOrNum(firstAny(countNode["leechingSize"], countNode["leeching_size"], node["leeching_size"]))
	out.MessageUnread = jsonInt(firstAny(node["unread"], node["unread_messages"], node["message_unread"], node["notifications"]))
	return out, nil
}

func parseBytesOrNum(v any) int64 {
	if v == nil {
		return 0
	}
	if n := jsonInt64(v); n > 0 {
		return n
	}
	return ParseFileSizeBytes(fmt.Sprintf("%v", v))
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
