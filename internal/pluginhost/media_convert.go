package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	maxDynamicMediaIDBytes      = 256
	maxConvertedTitleRunes      = 256
	maxConvertedTitleBytes      = 512
	maxConvertedOverviewBytes   = 4096
	maxConvertedImageURLBytes   = 1024
	maxConvertedDoubanIDBytes   = 64
	maxConvertedGenresCount     = 32
	maxConvertedGenreItemBytes  = 64
	maxConvertedSeasonsCount    = 200
	maxConvertedSeasonNumber    = 1000
	maxConvertedEpisodesPerSeas = 2000
	maxConvertedEpisodeNumber   = 10000
	maxConvertedExtraKeys       = 16
	maxConvertedExtraKeyBytes   = 64
	maxConvertedExtraJSONBytes  = 4096
)

var (
	reConvertedIMDBID = regexp.MustCompile(`^tt\d{1,12}$`)
	reConvertedYear4  = regexp.MustCompile(`^(19\d{2}|20\d{2}|21\d{2})(?:-\d{2}-\d{2})?$`)
)

type mediaConvertCallerPluginCtxKey struct{}

func withMediaConvertCallerPlugin(ctx context.Context, pluginID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := strings.TrimSpace(pluginID)
	if clean == "" {
		return ctx
	}
	return context.WithValue(ctx, mediaConvertCallerPluginCtxKey{}, clean)
}

func mediaConvertCallerPlugin(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(mediaConvertCallerPluginCtxKey{}).(string)
	return strings.TrimSpace(v)
}

func (m *Manager) effectiveMediaConvertHookTimeout() time.Duration {
	if m != nil && m.cfg.MediaConvertHookTimeout > 0 {
		if m.cfg.MediaConvertHookTimeout > MaxMediaConvertHookTimeout {
			return MaxMediaConvertHookTimeout
		}
		return m.cfg.MediaConvertHookTimeout
	}
	return DefaultMediaConvertHookTimeout
}

func mediaConvertSourceFlightKey(pluginID, source string) string {
	pk := normalizePluginIDKey(pluginID)
	sk := strings.ToLower(strings.TrimSpace(source))
	if pk == "" || sk == "" {
		return ""
	}
	return pk + "|" + sk
}

func (m *Manager) enterMediaConvert(pluginID, source string) {
	key := normalizePluginIDKey(pluginID)
	if m == nil || key == "" {
		return
	}
	srcKey := mediaConvertSourceFlightKey(pluginID, source)
	m.mediaConvertInFlightMu.Lock()
	if m.mediaConvertInFlight == nil {
		m.mediaConvertInFlight = make(map[string]int)
	}
	m.mediaConvertInFlight[key]++
	if srcKey != "" {
		if m.mediaConvertSourceInFlight == nil {
			m.mediaConvertSourceInFlight = make(map[string]int)
		}
		m.mediaConvertSourceInFlight[srcKey]++
	}
	m.mediaConvertInFlightMu.Unlock()
}

func (m *Manager) leaveMediaConvert(pluginID, source string) {
	key := normalizePluginIDKey(pluginID)
	if m == nil || key == "" {
		return
	}
	srcKey := mediaConvertSourceFlightKey(pluginID, source)
	m.mediaConvertInFlightMu.Lock()
	if m.mediaConvertInFlight != nil {
		if m.mediaConvertInFlight[key] <= 1 {
			delete(m.mediaConvertInFlight, key)
		} else {
			m.mediaConvertInFlight[key]--
		}
	}
	if srcKey != "" && m.mediaConvertSourceInFlight != nil {
		if m.mediaConvertSourceInFlight[srcKey] <= 1 {
			delete(m.mediaConvertSourceInFlight, srcKey)
		} else {
			m.mediaConvertSourceInFlight[srcKey]--
		}
	}
	m.mediaConvertInFlightMu.Unlock()
}

func (m *Manager) isPluginInMediaConvert(pluginID string) bool {
	key := normalizePluginIDKey(pluginID)
	if m == nil || key == "" {
		return false
	}
	m.mediaConvertInFlightMu.Lock()
	cnt := m.mediaConvertInFlight[key]
	m.mediaConvertInFlightMu.Unlock()
	return cnt > 0
}

func (m *Manager) isPluginSourceInMediaConvert(pluginID, source string) bool {
	srcKey := mediaConvertSourceFlightKey(pluginID, source)
	if m == nil || srcKey == "" {
		return false
	}
	m.mediaConvertInFlightMu.Lock()
	cnt := m.mediaConvertSourceInFlight[srcKey]
	m.mediaConvertInFlightMu.Unlock()
	return cnt > 0
}

// InvokeMediaRecognizeConvert 按受控安全护栏向已启用且声明了 media.recognize_convert 钩子的插件
// 派发动态 MediaSource 跨源身份转换请求（对齐 V3 MediaRecognizeConvert 语义）：
//   - 严格校验动态来源正则（^[a-z][a-z0-9._-]{0,63}$）并禁止覆盖或劫持任何宿主内置来源；
//   - 强制深度上限、来源/插件访问环路拦截以及调用方在途重入保护（即便插件丢弃 ctx 也能防死循环）；
//   - 按确定性顺序（manifest.Order 升序、同序按 manifest.ID 字典序）串行派发，取首个校验通过的有效响应；
//   - 单插件超时、报错或返回非法/恶意超长字段时记录 WARN 并容错跳过继续下一候选插件；
//   - 无匹配提供者或全部未命中时返回 ErrMetadataNotFound。
func (m *Manager) InvokeMediaRecognizeConvert(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (*pluginsdk.MediaCandidate, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: 插件宿主未初始化", ErrMetadataNotFound)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. 严格校验来源名称、media_id、season 与目标来源（绝不放行内置源与非法字符）
	if err := pluginsdk.ValidateDynamicMediaSource(req.Source); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMetadataInvalidParam, err)
	}
	mid := strings.TrimSpace(req.MediaID)
	if mid == "" {
		return nil, fmt.Errorf("%w: 动态来源 %s 必须提供有效的 media_id", ErrMetadataInvalidParam, req.Source)
	}
	if len(mid) > maxDynamicMediaIDBytes || hasForbiddenControlRune(mid, false) {
		return nil, fmt.Errorf("%w: media_id 长度超限或包含非法控制字符", ErrMetadataInvalidParam)
	}
	if req.Season != nil && *req.Season < 0 {
		return nil, fmt.Errorf("%w: season 不能为负数 (%d)", ErrMetadataInvalidParam, *req.Season)
	}
	targetSrc := strings.ToLower(strings.TrimSpace(req.TargetSource))
	if targetSrc == "" || targetSrc == "themoviedb" {
		targetSrc = "tmdb"
	}
	if targetSrc != "tmdb" {
		return nil, fmt.Errorf("%w: 暂不支持转换目标来源 %q（当前仅支持 tmdb）", ErrMetadataInvalidParam, req.TargetSource)
	}
	normType := ""
	if strings.TrimSpace(req.Type) != "" {
		mt := domain.NormalizeMediaType(req.Type)
		if mt != domain.MediaTypeMovie && mt != domain.MediaTypeTV {
			return nil, fmt.Errorf("%w: 无效的媒体类型 %q", ErrMetadataInvalidParam, req.Type)
		}
		normType = string(mt)
	}

	// 2. 防递归 / 环路 / 重入死循环守卫
	trace := pluginsdk.MediaConvertTraceFromContext(ctx)
	callerID := mediaConvertCallerPlugin(ctx)
	if callerID != "" && m.isPluginSourceInMediaConvert(callerID, req.Source) && trace.Depth == 0 {
		// 插件正在执行指定动态来源的 media.recognize_convert 期间丢弃 ctx 试图重入同一来源；
		// 仅拦截同 (callerID, source) 重入，避免误杀该插件另一独立协程对其他动态源发起的正常并发查询。
		m.logHost("WARN", "plugin:"+callerID, "拦截动态媒体来源转换在途同源重入调用（未透传转换上下文）", map[string]any{
			"source": req.Source,
		})
		return nil, fmt.Errorf("%w: 插件 %s 正在执行动态来源 %s 转换，禁止重入同源", ErrMediaConvertRecursion, callerID, req.Source)
	}
	if trace.Depth >= MaxMediaConvertDepth {
		m.logHost("WARN", "plugin:"+firstNonEmptyStr(callerID, "host"), "拦截超深度动态媒体来源转换调用", map[string]any{
			"source": req.Source,
			"depth":  trace.Depth,
			"limit":  MaxMediaConvertDepth,
		})
		return nil, fmt.Errorf("%w: 转换递归深度已达上限 (%d)", ErrMediaConvertRecursion, MaxMediaConvertDepth)
	}
	if trace.HasSource(req.Source) {
		m.logHost("WARN", "plugin:"+firstNonEmptyStr(callerID, "host"), "拦截动态媒体来源循环转换调用", map[string]any{
			"source": req.Source,
			"depth":  trace.Depth,
		})
		return nil, fmt.Errorf("%w: 动态来源 %s 已出现在当前转换链路中", ErrMediaConvertRecursion, req.Source)
	}

	targets := m.runningHookPlugins(pluginsdk.HookMediaRecognizeConvert)
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: 未找到处理动态来源 %s 的已启用转换插件", ErrMetadataNotFound, req.Source)
	}

	dispatchReq := pluginsdk.MediaRecognizeConvertRequest{
		Source:       req.Source,
		MediaID:      mid,
		TargetSource: targetSrc,
		Type:         normType,
		Year:         strings.TrimSpace(req.Year),
	}
	if req.Season != nil {
		sv := *req.Season
		dispatchReq.Season = &sv
	}

	perPluginTimeout := m.effectiveMediaConvertHookTimeout()
	totalBudget := MaxMediaConvertTotalTimeout
	if perPluginTimeout > totalBudget {
		totalBudget = perPluginTimeout
	}
	totalCtx, totalCancel := context.WithTimeout(ctx, totalBudget)
	defer totalCancel()

	skippedReentry := false
	calledAny := false

	for _, mp := range targets {
		if totalCtx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		// 跳过已在当前转换链路或正处于同进程在途执行中的插件，避免环路与自重入死锁
		if trace.HasPlugin(pid) || (callerID != "" && strings.EqualFold(callerID, pid) && m.isPluginInMediaConvert(pid)) {
			skippedReentry = true
			m.logHost("WARN", "plugin:"+pid, "跳过重入中的 media.recognize_convert 候选插件以防死循环", map[string]any{
				"source": req.Source,
				"depth":  trace.Depth,
			})
			continue
		}

		calledAny = true
		nextTrace := trace.Next(req.Source, pid)
		headers := map[string]string{
			pluginsdk.HeaderMediaConvertDepth: strconv.Itoa(nextTrace.Depth),
			pluginsdk.HeaderMediaConvertTrail: pluginsdk.FormatMediaConvertTrailHeader(nextTrace),
		}

		m.enterMediaConvert(pid, req.Source)
		hCtx, hCancel := context.WithTimeout(totalCtx, perPluginTimeout)
		var resp pluginsdk.MediaRecognizeConvertResponse
		err := callPluginJSONWithHeaders(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/media-recognize-convert", headers, dispatchReq, &resp)
		hCancel()
		m.leaveMediaConvert(pid, req.Source)

		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookMediaRecognizeConvert, "/_internal/hook/media-recognize-convert", hCtx, err, map[string]any{
				"source":   req.Source,
				"media_id": mid,
			})
			continue
		}
		if !resp.Matched || resp.Media == nil {
			continue
		}

		cleanCand, vErr := validateAndSanitizeConvertedCandidate(resp.Media, normType)
		if vErr != nil {
			m.logHost("WARN", "plugin:"+pid, "media.recognize_convert 返回非法或超限字段，已丢弃并继续尝试下一插件", map[string]any{
				"source":   req.Source,
				"media_id": mid,
				"reason":   sanitizeBridgeErrorText(vErr.Error()),
			})
			continue
		}
		return cleanCand, nil
	}

	if !calledAny && skippedReentry {
		return nil, fmt.Errorf("%w: 候选插件均处于当前动态来源转换调用链中", ErrMediaConvertRecursion)
	}
	if errors.Is(totalCtx.Err(), context.Canceled) {
		return nil, totalCtx.Err()
	}
	return nil, fmt.Errorf("%w: 无法通过动态来源 %s 解析媒体 ID %s", ErrMetadataNotFound, req.Source, mid)
}

func validateAndSanitizeConvertedCandidate(cand *pluginsdk.MediaCandidate, fallbackType string) (*pluginsdk.MediaCandidate, error) {
	if cand == nil {
		return nil, errors.New("转换结果 media 为空")
	}
	if cand.TMDBID < 0 {
		return nil, fmt.Errorf("tmdb_id 不能为负数 (%d)", cand.TMDBID)
	}
	if cand.BangumiID < 0 {
		return nil, fmt.Errorf("bangumi_id 不能为负数 (%d)", cand.BangumiID)
	}

	title := strings.TrimSpace(cand.Title)
	if len(title) > maxConvertedTitleBytes || utf8.RuneCountInString(title) > maxConvertedTitleRunes || hasForbiddenControlRune(title, false) {
		return nil, errors.New("title 长度超限或包含非法控制字符")
	}
	origTitle := strings.TrimSpace(cand.OriginalTitle)
	if len(origTitle) > maxConvertedTitleBytes || utf8.RuneCountInString(origTitle) > maxConvertedTitleRunes || hasForbiddenControlRune(origTitle, false) {
		return nil, errors.New("original_title 长度超限或包含非法控制字符")
	}

	if cand.TMDBID == 0 && title == "" {
		return nil, errors.New("转换结果缺少有效的 tmdb_id 与 title")
	}

	year := strings.TrimSpace(cand.Year)
	if year != "" {
		if len(year) > 16 || hasForbiddenControlRune(year, false) || !reConvertedYear4.MatchString(year) {
			return nil, fmt.Errorf("无效的年份字段 %q", year)
		}
		year = year[:4]
	}

	rawType := strings.TrimSpace(cand.Type)
	normType := ""
	if rawType != "" {
		mt := domain.NormalizeMediaType(rawType)
		if mt != domain.MediaTypeMovie && mt != domain.MediaTypeTV {
			return nil, fmt.Errorf("无效的媒体类型 %q", rawType)
		}
		normType = string(mt)
	} else if fallbackType != "" {
		normType = fallbackType
	}

	imdbID := strings.ToLower(strings.TrimSpace(cand.IMDBID))
	if imdbID != "" {
		if !reConvertedIMDBID.MatchString(imdbID) {
			return nil, fmt.Errorf("无效的 imdb_id %q", cand.IMDBID)
		}
	}

	doubanID := strings.TrimSpace(cand.DoubanID)
	if doubanID != "" {
		if len(doubanID) > maxConvertedDoubanIDBytes || hasForbiddenControlRune(doubanID, false) || strings.ContainsAny(doubanID, " \t/\\") || strings.Contains(doubanID, "..") {
			return nil, fmt.Errorf("无效的 douban_id %q", cand.DoubanID)
		}
	}

	poster, err := validateConvertedMediaImageURL("poster", cand.Poster)
	if err != nil {
		return nil, err
	}
	backdrop, err := validateConvertedMediaImageURL("backdrop", cand.Backdrop)
	if err != nil {
		return nil, err
	}

	overview := strings.TrimSpace(cand.Overview)
	if len(overview) > maxConvertedOverviewBytes || hasForbiddenControlRune(overview, true) {
		return nil, errors.New("overview 长度超限或包含非法控制字符")
	}

	if math.IsNaN(cand.Vote) || math.IsInf(cand.Vote, 0) || cand.Vote < 0 || cand.Vote > 10 {
		return nil, fmt.Errorf("无效的评分 vote (%v)", cand.Vote)
	}

	var genres []string
	if len(cand.Genres) > maxConvertedGenresCount {
		return nil, fmt.Errorf("genres 数量超限 (%d)", len(cand.Genres))
	}
	if len(cand.Genres) > 0 {
		genres = make([]string, 0, len(cand.Genres))
		for _, g := range cand.Genres {
			cg := strings.TrimSpace(g)
			if cg == "" {
				continue
			}
			if len(cg) > maxConvertedGenreItemBytes || hasForbiddenControlRune(cg, false) {
				return nil, errors.New("genres 包含超长或非法控制字符项")
			}
			genres = append(genres, cg)
		}
	}

	var seasons map[int][]int
	if len(cand.Seasons) > maxConvertedSeasonsCount {
		return nil, fmt.Errorf("seasons 数量超限 (%d)", len(cand.Seasons))
	}
	if len(cand.Seasons) > 0 {
		seasons = make(map[int][]int, len(cand.Seasons))
		for sn, eps := range cand.Seasons {
			if sn < 0 || sn > maxConvertedSeasonNumber {
				return nil, fmt.Errorf("无效的季号 (%d)", sn)
			}
			if len(eps) > maxConvertedEpisodesPerSeas {
				return nil, fmt.Errorf("第 %d 季集数超限 (%d)", sn, len(eps))
			}
			cleanEps := make([]int, 0, len(eps))
			for _, ep := range eps {
				if ep < 0 || ep > maxConvertedEpisodeNumber {
					return nil, fmt.Errorf("第 %d 季包含非法集号 (%d)", sn, ep)
				}
				cleanEps = append(cleanEps, ep)
			}
			seasons[sn] = cleanEps
		}
	}

	var extra map[string]any
	if len(cand.Extra) > maxConvertedExtraKeys {
		return nil, fmt.Errorf("extra 键数量超限 (%d)", len(cand.Extra))
	}
	if len(cand.Extra) > 0 {
		for k := range cand.Extra {
			if len(k) == 0 || len(k) > maxConvertedExtraKeyBytes || hasForbiddenControlRune(k, false) {
				return nil, errors.New("extra 包含非法键名")
			}
		}
		rawExtra, mErr := json.Marshal(cand.Extra)
		if mErr != nil || len(rawExtra) > maxConvertedExtraJSONBytes {
			return nil, errors.New("extra 序列化失败或体积超限")
		}
		if uErr := json.Unmarshal(rawExtra, &extra); uErr != nil {
			return nil, errors.New("extra 反序列化校验失败")
		}
	}

	return &pluginsdk.MediaCandidate{
		Title:         title,
		OriginalTitle: origTitle,
		Year:          year,
		Type:          normType,
		TMDBID:        cand.TMDBID,
		IMDBID:        imdbID,
		DoubanID:      doubanID,
		BangumiID:     cand.BangumiID,
		Poster:        poster,
		Backdrop:      backdrop,
		Overview:      overview,
		Vote:          cand.Vote,
		Genres:        genres,
		Seasons:       seasons,
		Extra:         extra,
	}, nil
}

func validateConvertedMediaImageURL(field, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > maxConvertedImageURLBytes || hasForbiddenControlRune(s, false) {
		return "", fmt.Errorf("%s URL 长度超限或包含非法控制字符", field)
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return s, nil
	}
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.Contains(s, "..") {
		return s, nil
	}
	return "", fmt.Errorf("%s URL 协议非法（仅允许 http(s) 或以单斜杠开头的相对路径）", field)
}

func hasForbiddenControlRune(s string, allowNewlineTab bool) bool {
	for _, r := range s {
		if r == 0 || r == 0x7f {
			return true
		}
		if r < 0x20 {
			if allowNewlineTab && (r == '\n' || r == '\r' || r == '\t') {
				continue
			}
			return true
		}
	}
	return false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
