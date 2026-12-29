package pluginsdk

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MaxMediaConvertTrailHeaderBytes 限制跨进程透传的转换链路头最大字节数，防止恶意超长头放大开销。
	MaxMediaConvertTrailHeaderBytes = 1024
	// MaxMediaConvertTrailEntries 限制转换链路头解析出的最大访问节点数。
	MaxMediaConvertTrailEntries = 32
)

var validDynamicMediaSourceRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

// IsBuiltinMediaSource 判断指定媒体来源标识是否属于宿主内置来源。
// 宿主内置来源始终由宿主元数据通道处理，严禁任何插件钩子覆盖或劫持。
func IsBuiltinMediaSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "tmdb", "themoviedb", "tmdb_id",
		"imdb", "imdb_id",
		"douban", "tvdb", "bangumi", "anilist":
		return true
	default:
		return false
	}
}

// ValidateDynamicMediaSource 严格校验插件动态 MediaSource 名称：
// 必须以小写字母开头、仅含 [a-z0-9._-]、长度 1..64，禁止空白、路径穿越（含 ".."）、控制字符及劫持内置来源。
func ValidateDynamicMediaSource(source string) error {
	if source == "" {
		return fmt.Errorf("动态媒体来源不能为空")
	}
	if strings.Contains(source, "..") || !validDynamicMediaSourceRe.MatchString(source) {
		return fmt.Errorf("非法的动态媒体来源名称 %q（仅允许小写字母开头且由 [a-z0-9._-] 组成、长度 1..64、不含路径穿越）", source)
	}
	if IsBuiltinMediaSource(source) {
		return fmt.Errorf("来源 %q 为宿主内置媒体来源，禁止通过动态插件转换钩子劫持", source)
	}
	return nil
}

// MediaRecognizeConvertRequest 是宿主派发 media.recognize_convert 同步钩子的请求载荷，
// 对齐 V3 MediaRecognizeConvert 语义，供支持动态 MediaSource 的插件将自定义来源媒体 ID 转换为标准媒体身份（默认目标 TMDB）。
type MediaRecognizeConvertRequest struct {
	Source       string `json:"source"`                  // 动态媒体来源名称（^[a-z][a-z0-9._-]{0,63}$，绝不为宿主内置来源）
	MediaID      string `json:"media_id"`                // 动态来源侧媒体 ID
	TargetSource string `json:"target_source,omitempty"` // 目标来源（默认 "tmdb"）
	Type         string `json:"type,omitempty"`          // 可选：电影 | 电视剧
	Year         string `json:"year,omitempty"`          // 可选：年份提示
	Season       *int   `json:"season,omitempty"`        // 可选：剧集季号（>= 0）
}

// MediaRecognizeConvertResponse 是 media.recognize_convert 同步钩子的单插件响应。
// Matched=false 或 Media==nil 表示当前插件不处理该动态来源，宿主将继续按确定性顺序尝试下一候选插件。
type MediaRecognizeConvertResponse struct {
	Matched bool            `json:"matched"`
	Source  string          `json:"source,omitempty"` // 可选：处理该转换的插件标识
	Media   *MediaCandidate `json:"media,omitempty"`  // 转换后的标准化影视候选信息
}

// MediaIdentityConvertRequest 是 HostClient.ConvertMediaIdentity 的轻量跨源身份转换请求。
type MediaIdentityConvertRequest struct {
	Source       string `json:"source"`                  // 内置源（tmdb/imdb/douban/tvdb/bangumi/anilist）或插件动态来源
	MediaID      string `json:"media_id"`                // 来源侧媒体 ID
	TargetSource string `json:"target_source,omitempty"` // 目标来源（缺省或 "tmdb"/"themoviedb"）
	Type         string `json:"type,omitempty"`          // 可选：电影 | 电视剧
	Year         string `json:"year,omitempty"`          // 可选：年份提示
	Season       *int   `json:"season,omitempty"`        // 可选：剧集季号（>= 0）
}

// MediaConvertTrace 记录单次动态媒体来源跨源转换链路中的深度与已访问来源/插件集合，用于防止重入与递归死循环。
type MediaConvertTrace struct {
	Depth          int
	VisitedSources []string
	VisitedPlugins []string
}

type mediaConvertTraceCtxKey struct{}

// WithMediaConvertTrace 将动态媒体来源转换链路追踪信息注入 ctx。
func WithMediaConvertTrace(ctx context.Context, trace MediaConvertTrace) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := MediaConvertTrace{
		Depth:          trace.Depth,
		VisitedSources: append([]string(nil), trace.VisitedSources...),
		VisitedPlugins: append([]string(nil), trace.VisitedPlugins...),
	}
	return context.WithValue(ctx, mediaConvertTraceCtxKey{}, cp)
}

// MediaConvertTraceFromContext 从 ctx 提取动态媒体来源转换链路追踪信息。
func MediaConvertTraceFromContext(ctx context.Context) MediaConvertTrace {
	if ctx == nil {
		return MediaConvertTrace{}
	}
	if v, ok := ctx.Value(mediaConvertTraceCtxKey{}).(MediaConvertTrace); ok {
		return MediaConvertTrace{
			Depth:          v.Depth,
			VisitedSources: append([]string(nil), v.VisitedSources...),
			VisitedPlugins: append([]string(nil), v.VisitedPlugins...),
		}
	}
	return MediaConvertTrace{}
}

// HasSource 判断指定动态来源是否已出现在当前转换链路中。
func (t MediaConvertTrace) HasSource(source string) bool {
	target := strings.ToLower(strings.TrimSpace(source))
	if target == "" {
		return false
	}
	for _, s := range t.VisitedSources {
		if strings.EqualFold(strings.TrimSpace(s), target) {
			return true
		}
	}
	return false
}

// HasPlugin 判断指定插件 ID 是否已出现在当前转换链路中。
func (t MediaConvertTrace) HasPlugin(pluginID string) bool {
	target := strings.ToLower(strings.TrimSpace(pluginID))
	if target == "" {
		return false
	}
	for _, p := range t.VisitedPlugins {
		if strings.EqualFold(strings.TrimSpace(p), target) {
			return true
		}
	}
	return false
}

// Next 返回推进一步（深度 +1 并追加当前来源与插件 ID）后的新追踪快照。
func (t MediaConvertTrace) Next(source, pluginID string) MediaConvertTrace {
	next := MediaConvertTrace{
		Depth:          t.Depth + 1,
		VisitedSources: append([]string(nil), t.VisitedSources...),
		VisitedPlugins: append([]string(nil), t.VisitedPlugins...),
	}
	if src := strings.ToLower(strings.TrimSpace(source)); src != "" && !next.HasSource(src) {
		next.VisitedSources = append(next.VisitedSources, src)
	}
	if pid := strings.TrimSpace(pluginID); pid != "" && !next.HasPlugin(pid) {
		next.VisitedPlugins = append(next.VisitedPlugins, pid)
	}
	return next
}

// FormatMediaConvertTrailHeader 将已访问来源与插件链路序列化为紧凑 HTTP 请求头值。
func FormatMediaConvertTrailHeader(trace MediaConvertTrace) string {
	parts := make([]string, 0, len(trace.VisitedSources)+len(trace.VisitedPlugins))
	for _, s := range trace.VisitedSources {
		if clean := strings.TrimSpace(s); clean != "" && !strings.ContainsAny(clean, ",\r\n") {
			parts = append(parts, "s:"+clean)
		}
	}
	for _, p := range trace.VisitedPlugins {
		if clean := strings.TrimSpace(p); clean != "" && !strings.ContainsAny(clean, ",\r\n") {
			parts = append(parts, "p:"+clean)
		}
	}
	joined := strings.Join(parts, ",")
	if len(joined) > MaxMediaConvertTrailHeaderBytes {
		return joined[:MaxMediaConvertTrailHeaderBytes]
	}
	return joined
}

// ParseMediaConvertTraceHeaders 解析入站 HTTP 请求头中的动态来源转换深度与已访问链路标记。
func ParseMediaConvertTraceHeaders(rawDepth, rawTrail string) MediaConvertTrace {
	var trace MediaConvertTrace
	if s := strings.TrimSpace(rawDepth); s != "" {
		if d, err := strconv.Atoi(s); err == nil && d > 0 {
			trace.Depth = d
		}
	}
	rawTrail = strings.TrimSpace(rawTrail)
	if rawTrail == "" {
		return trace
	}
	if len(rawTrail) > MaxMediaConvertTrailHeaderBytes {
		rawTrail = rawTrail[:MaxMediaConvertTrailHeaderBytes]
	}
	count := 0
	for _, seg := range strings.Split(rawTrail, ",") {
		if count >= MaxMediaConvertTrailEntries {
			break
		}
		seg = strings.TrimSpace(seg)
		switch {
		case strings.HasPrefix(seg, "s:"):
			if val := strings.TrimSpace(strings.TrimPrefix(seg, "s:")); val != "" && !trace.HasSource(val) {
				trace.VisitedSources = append(trace.VisitedSources, val)
				count++
			}
		case strings.HasPrefix(seg, "p:"):
			if val := strings.TrimSpace(strings.TrimPrefix(seg, "p:")); val != "" && !trace.HasPlugin(val) {
				trace.VisitedPlugins = append(trace.VisitedPlugins, val)
				count++
			}
		}
	}
	return trace
}
