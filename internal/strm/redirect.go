package strm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	proxyStreamBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 64*1024)
			return &buf
		},
	}
	defaultProxyStreamClient = &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		// 严禁设置整请求 Timeout，否则长视频播放会被强行掐断
	}
)

// RedirectHandler 实现通用 /redirect 302 端点：
// - 原生支持路径/参数中未编码的 + 与 &（如 Disney+ / HDR10+ / Apple.TV+ / Fast & Furious）双候选无损解码；
// - 经 L0 domain.CloudLinkResolver 以 P0 最高优透传真实播放器 User-Agent 签发 302 直链或零缓冲 Range 流式代理；
// - 联动 StrmPlayHealth 记录播放健康指标。
type RedirectHandler struct {
	Resolver                 domain.CloudLinkResolver
	Store                    domain.StrmMetaStore
	Health                   *PlayHealthMonitor
	SigningSecret            string
	DefaultSlug              string
	Logger                   *slog.Logger
	FallbackByFilename       func(ctx context.Context, storageSlug, filename string) (*domain.StrmRecord, error)
	StreamHTTPClientProvider func(ctx context.Context, storageSlug string) (*http.Client, error)
	StreamAuthRetryHook      func(ctx context.Context, storageSlug string, statusCode int) bool
	StreamAuthRetryHookEx    func(ctx context.Context, storageSlug string, statusCode int, failedAuth string) bool
}

type strmFilenameFallbackStore interface {
	GetStrmByFilename(ctx context.Context, storageSlug, filename string) (*domain.StrmRecord, error)
}

type strmStorageRelPathStore interface {
	GetStrmByStorageAndRelPath(ctx context.Context, storageSlug, mediaRelPath string) (*domain.StrmRecord, error)
}

func normalizeRedirectStorageSlug(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "u115", "115", "115网盘":
		return "u115"
	case "u139", "139", "移动云盘", "cmcc", "caiyun":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "cloudguangya", "gyp", "gy", "光鸭", "光鸭云盘":
		return "guangya"
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		return "gdrive"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func strmRecordMatchesStorage(rec *domain.StrmRecord, reqStorage string) bool {
	if rec == nil {
		return false
	}
	want := normalizeRedirectStorageSlug(reqStorage)
	if want == "" {
		return true
	}
	got := normalizeRedirectStorageSlug(rec.StorageSlug)
	return got != "" && got == want
}

// SetLogger 注入 STRM 重定向处理器结构化日志记录器。
func (h *RedirectHandler) SetLogger(l *slog.Logger) {
	if h != nil {
		h.Logger = l
	}
}

func NewRedirectHandler(resolver domain.CloudLinkResolver, store domain.StrmMetaStore, health *PlayHealthMonitor, signingSecret string) *RedirectHandler {
	return &RedirectHandler{
		Resolver:      resolver,
		Store:         store,
		Health:        health,
		SigningSecret: signingSecret,
		DefaultSlug:   "u115",
	}
}

// ParseRawQueryPreservingPlusAndAmp 从 RawQuery 中按已知键名边界无损提取参数，
// 避免标准 url.ParseQuery 将裸 '+' 错转为 ' ' 或被路径中裸 '&'（如 "Fast & Furious"）提前截断。
func ParseRawQueryPreservingPlusAndAmp(rawQuery string) (rawParams map[string]string, decodedCandidates map[string][]string) {
	knownKeys := map[string]bool{
		"storage": true, "pick_code": true, "pickcode": true,
		"path": true, "cloud_path": true,
		"share_code": true, "receive_code": true, "file_id": true,
		"sig": true,
	}
	rawParams = make(map[string]string)
	decodedCandidates = make(map[string][]string)
	if rawQuery == "" {
		return rawParams, decodedCandidates
	}

	// 按 '&' 分片，但仅当分片符合 "<knownKey>=" 时开启新键，否则拼接回上一个键（完整保留路径里的裸 &）
	segments := strings.Split(rawQuery, "&")
	var currentKey string
	for _, seg := range segments {
		if eq := strings.IndexByte(seg, '='); eq > 0 {
			candidateKey := seg[:eq]
			if knownKeys[candidateKey] {
				currentKey = candidateKey
				rawParams[currentKey] = seg[eq+1:]
				continue
			}
		}
		if currentKey != "" {
			rawParams[currentKey] += "&" + seg
		}
	}

	// 为每个字段生成双候选列表：[保留字面 '+' 的 PathUnescape 结果, 标准 QueryUnescape 结果]
	for k, rawVal := range rawParams {
		var cands []string
		// 候选 1：仅解码 %XX，绝不将 '+' 改为空格（完美守护 Disney+ / HDR10+ / Apple.TV+）
		if pUnesc, err := url.PathUnescape(rawVal); err == nil {
			cands = appendUniqueStr(cands, pUnesc)
		}
		// 候选 2：标准 QueryUnescape（兼容按 application/x-www-form-urlencoded 用 '+' 表示空格的客户端）
		if qUnesc, err := url.QueryUnescape(rawVal); err == nil {
			cands = appendUniqueStr(cands, qUnesc)
		}
		// 候选 3：原始值兜底
		cands = appendUniqueStr(cands, rawVal)
		decodedCandidates[k] = cands
	}
	return rawParams, decodedCandidates
}

func appendUniqueStr(slice []string, v string) []string {
	if v == "" {
		return slice
	}
	for _, s := range slice {
		if s == v {
			return slice
		}
	}
	return append(slice, v)
}

func isHexSig16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ParseRedirectPathSegments 解析路径前置参数格式的 /redirect 路由：
//   - /redirect[/s/<storage>]/p/<pick_code>[/<sig16>][/<filename>]
//   - /redirect[/s/<storage>]/f/<file_id>[/<sig16>][/<filename>]
//   - /redirect[/s/<storage>]/share/<share_code>/<file_id>[/<sig16>][/<filename>]
func ParseRedirectPathSegments(reqPath string) (storage, pickCode, shareCode, fileID, sig string, ok bool) {
	trimmed := strings.TrimPrefix(reqPath, "/redirect")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return "", "", "", "", "", false
	}
	segs := strings.Split(trimmed, "/")
	idx := 0
	if len(segs) >= 3 && segs[0] == "s" && segs[1] != "" {
		storage = segs[1]
		idx = 2
	}
	if idx >= len(segs) {
		return "", "", "", "", "", false
	}
	switch segs[idx] {
	case "p":
		if idx+1 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" {
			return "", "", "", "", "", false
		}
		pickCode = segs[idx+1]
		if idx+2 < len(segs) && isHexSig16(segs[idx+2]) {
			// 若紧跟 16 位十六进制且不含扩展名点号，即判定为签名段
			sig = segs[idx+2]
		}
		return storage, pickCode, "", "", sig, true
	case "f":
		if idx+1 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" {
			return "", "", "", "", "", false
		}
		fileID = segs[idx+1]
		if idx+2 < len(segs) && isHexSig16(segs[idx+2]) {
			sig = segs[idx+2]
		}
		return storage, "", "", fileID, sig, true
	case "share":
		if idx+2 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" || strings.TrimSpace(segs[idx+2]) == "" {
			return "", "", "", "", "", false
		}
		shareCode = segs[idx+1]
		fileID = segs[idx+2]
		if idx+3 < len(segs) && isHexSig16(segs[idx+3]) {
			sig = segs[idx+3]
		}
		return storage, "", shareCode, fileID, sig, true
	default:
		return "", "", "", "", "", false
	}
}

// parsedRedirectFields 保存 Writer 与 RedirectHandler 共享解析契约产出的规范字段。
type parsedRedirectFields struct {
	storage            string
	pickCode           string
	shareCode          string
	receiveCode        string
	fileID             string
	sig                string
	tailFilename       string
	pathCands          []string
	cloudPathCands     []string
	inlineSig          string
	inlinePathCands    []string
	inlineTailFilename string
}

func parseRedirectFieldsFromRawURL(rawURL, defaultSlug string) parsedRedirectFields {
	var parsed parsedRedirectFields
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		if qIdx := strings.IndexByte(rawURL, '?'); qIdx >= 0 {
			parsed = parseRedirectRequestFields(rawURL[:qIdx], rawURL[:qIdx], rawURL[qIdx+1:], defaultSlug)
		} else {
			parsed = parseRedirectRequestFields(rawURL, rawURL, "", defaultSlug)
		}
	} else {
		parsed = parseRedirectRequestFields(u.Path, u.EscapedPath(), u.RawQuery, defaultSlug)
	}
	// Writer 算签模板阶段：当 {{sig}} 位于非结构化路径段（query 中未携带 sig）时，
	// 启用剥离了内联签名哨兵后的路径候选，保证与 RedirectHandler 内联路径验签完全对称。
	if parsed.sig == "" && parsed.inlineSig != "" {
		parsed.sig = parsed.inlineSig
		parsed.pathCands = parsed.inlinePathCands
		if parsed.inlineTailFilename != "" {
			parsed.tailFilename = parsed.inlineTailFilename
		}
	}
	return parsed
}

func trimRedirectPathPrefix(p string) string {
	if idx := strings.Index(p, "/redirect"); idx >= 0 {
		p = p[idx+len("/redirect"):]
	}
	return strings.TrimPrefix(p, "/")
}

func extractStructuredTailPath(reqPath string) string {
	trimmed := trimRedirectPathPrefix(reqPath)
	if trimmed == "" {
		return ""
	}
	segs := strings.Split(trimmed, "/")
	idx := 0
	if len(segs) >= 3 && segs[0] == "s" && segs[1] != "" {
		idx = 2
	}
	if idx >= len(segs) {
		return ""
	}
	var tailStart int
	switch segs[idx] {
	case "p", "f":
		tailStart = idx + 2
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	case "share":
		tailStart = idx + 3
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	default:
		return ""
	}
	if tailStart >= len(segs) {
		return ""
	}
	// 仅当尾部超过一段（包含目录层次 '/'）时才视为相对路径 {{path}}，单段为普通展示文件名
	if len(segs)-tailStart < 2 {
		return ""
	}
	return strings.Join(segs[tailStart:], "/")
}

func extractStructuredTailFilename(reqPath string) string {
	trimmed := trimRedirectPathPrefix(reqPath)
	if trimmed == "" {
		return ""
	}
	segs := strings.Split(trimmed, "/")
	idx := 0
	if len(segs) >= 3 && segs[0] == "s" && segs[1] != "" {
		idx = 2
	}
	if idx >= len(segs) {
		return ""
	}
	var tailStart int
	switch segs[idx] {
	case "p", "f":
		tailStart = idx + 2
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	case "share":
		tailStart = idx + 3
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	default:
		return ""
	}
	if tailStart >= len(segs) {
		return ""
	}
	last := strings.TrimSpace(segs[len(segs)-1])
	if last == "" || last == "." || last == ".." {
		return ""
	}
	if unesc, err := url.PathUnescape(last); err == nil && unesc != "" {
		last = unesc
	}
	if strings.ContainsAny(last, `/\`) {
		return ""
	}
	return last
}

func extractPlainTailFilename(reqPath string) string {
	trimmed := trimRedirectPathPrefix(reqPath)
	if trimmed == "" {
		return ""
	}
	segs := strings.Split(trimmed, "/")
	last := strings.TrimSpace(segs[len(segs)-1])
	if last == "" || last == "." || last == ".." {
		return ""
	}
	if unesc, err := url.PathUnescape(last); err == nil && unesc != "" {
		last = unesc
	}
	if strings.ContainsAny(last, `/\`) {
		return ""
	}
	return last
}

// extractInlinePathSig 从非结构化路径（如 /redirect/<sig16>/<filename>?pick_code=... 或 /redirect/<sig16>/<dir>/<file>?pick_code=...）
// 中识别并剥离独立的 16 位十六进制签名段，避免哨兵或真实签名混入 pathCands 导致验签恒定 403。
func extractInlinePathSig(trimmedPath, rawTrimmedPath string, hasQueryLocator bool) (sig, cleanPath, cleanRawPath string) {
	if trimmedPath == "" {
		return "", "", ""
	}
	segs := strings.Split(trimmedPath, "/")
	rawSegs := strings.Split(rawTrimmedPath, "/")
	sigIdx := -1
	for i, seg := range segs {
		// 末段仅在已有 query 定位符时才视为签名段，避免误判纯路径末段文件名
		if i == len(segs)-1 && !hasQueryLocator {
			continue
		}
		if isHexSig16(seg) {
			sig = seg
			sigIdx = i
			break
		}
	}
	if sigIdx < 0 {
		return "", trimmedPath, rawTrimmedPath
	}
	kept := make([]string, 0, len(segs)-1)
	kept = append(kept, segs[:sigIdx]...)
	kept = append(kept, segs[sigIdx+1:]...)
	cleanPath = strings.Join(kept, "/")

	if len(rawSegs) == len(segs) {
		keptRaw := make([]string, 0, len(rawSegs)-1)
		keptRaw = append(keptRaw, rawSegs[:sigIdx]...)
		keptRaw = append(keptRaw, rawSegs[sigIdx+1:]...)
		cleanRawPath = strings.Join(keptRaw, "/")
	} else {
		cleanRawPath = cleanPath
	}
	return sig, cleanPath, cleanRawPath
}

func parseRedirectRequestFields(reqPath, escapedPath, rawQuery, defaultSlug string) parsedRedirectFields {
	_, cands := ParseRawQueryPreservingPlusAndAmp(rawQuery)
	firstOrEmpty := func(key string) string {
		if list := cands[key]; len(list) > 0 {
			return list[0]
		}
		return ""
	}

	storage := firstOrEmpty("storage")
	pickCode := firstOrEmpty("pick_code")
	if pickCode == "" {
		pickCode = firstOrEmpty("pickcode")
	}
	shareCode := firstOrEmpty("share_code")
	receiveCode := firstOrEmpty("receive_code")
	fileID := firstOrEmpty("file_id")
	sig := firstOrEmpty("sig")
	pathCands := append([]string(nil), cands["path"]...)
	cloudPathCands := append([]string(nil), cands["cloud_path"]...)

	// 支持清爽路径段格式（文件名在路径最末尾，零 query 尾巴）：
	//   /redirect[/s/<storage>]/p/<pick_code>[/<sig16>]/<filename>
	//   /redirect[/s/<storage>]/f/<file_id>[/<sig16>]/<filename>
	//   /redirect[/s/<storage>]/share/<share_code>/<file_id>[/<sig16>]/<filename>
	matchedStructured := false
	if pickCode == "" && shareCode == "" && fileID == "" {
		pStorage, pPick, pShare, pFileID, pSig, ok := ParseRedirectPathSegments(reqPath)
		if ok {
			matchedStructured = true
			if storage == "" && pStorage != "" {
				storage = pStorage
			}
			if pPick != "" {
				pickCode = pPick
			}
			if pShare != "" {
				shareCode = pShare
			}
			if fileID == "" && pFileID != "" {
				fileID = pFileID
			}
			if sig == "" && pSig != "" {
				sig = pSig
			}
		}
	}
	if storage == "" {
		storage = defaultSlug
	}

	// H20-R06-02 & H10-R21-02：
	// 1. 当 query（或结构化路径段）已携带 sig 时，绝不盲目剥离非结构化路径中看似 16-hex 的普通目录名；
	// 2. 仅当 sig 为空且属于非结构化路径时，才额外解析一份内联路径签名候选（inlineSig / inlinePathCands），
	//    同时保留原始未剥离路径于 pathCands（无签名模式与按原始路径回查均不受 16-hex 目录名误伤；
	//    开启签名校验时仅在按内联路径签名验证通过后才切换采用剥离路径）。
	trimmedPath := trimRedirectPathPrefix(reqPath)
	rawTrimmedPath := trimRedirectPathPrefix(escapedPath)
	noStructuredID := pickCode == "" && shareCode == "" && fileID == ""
	var (
		inlineSig          string
		inlinePathCands    []string
		inlineTailFilename string
	)
	if !matchedStructured && trimmedPath != "" {
		// 兼容旧模板在空 pick_code 下遗留的 /p//<filename> 空段前缀，避免将其视为多级相对路径
		if !noStructuredID && strings.HasPrefix(trimmedPath, "p//") {
			trimmedPath = strings.TrimPrefix(trimmedPath, "p//")
			rawTrimmedPath = strings.TrimPrefix(rawTrimmedPath, "p//")
		}
		if sig == "" {
			if pathSig, cleanP, cleanRawP := extractInlinePathSig(trimmedPath, rawTrimmedPath, !noStructuredID); pathSig != "" {
				inlineSig = pathSig
				if !noStructuredID && strings.HasPrefix(cleanP, "p//") {
					cleanP = strings.TrimPrefix(cleanP, "p//")
					cleanRawP = strings.TrimPrefix(cleanRawP, "p//")
				}
				if len(pathCands) == 0 && cleanP != "" && (noStructuredID || strings.Contains(cleanP, "/")) {
					if cleanRawP != "" {
						if p1, err := url.PathUnescape(cleanRawP); err == nil {
							inlinePathCands = appendUniqueStr(inlinePathCands, p1)
						}
					}
					inlinePathCands = appendUniqueStr(inlinePathCands, cleanP)
				} else if len(pathCands) > 0 {
					inlinePathCands = append([]string(nil), pathCands...)
				}
				inlineTailFilename = extractPlainTailFilename(cleanRawP)
				if inlineTailFilename == "" {
					inlineTailFilename = extractPlainTailFilename(cleanP)
				}
			}
		}
	}

	// 路径段提取：
	// 1. 无任何结构化标识时，整个 /redirect/<relpath> 作为 pathCands 兜底；
	// 2. 结构化路径后若带有多级相对路径（如 /redirect/p/<pick>/<dir>/<file>），提取尾部相对路径；
	// 3. query 提供了 pick_code/file_id 但 URL 路径本身承载了多级相对路径（如 /redirect/{{path}}?pick_code=...），也提取该相对路径供签名与回查。
	if len(pathCands) == 0 {
		if matchedStructured {
			if rawTail := extractStructuredTailPath(escapedPath); rawTail != "" {
				if p1, err := url.PathUnescape(rawTail); err == nil {
					pathCands = appendUniqueStr(pathCands, p1)
				}
			}
			if tail := extractStructuredTailPath(reqPath); tail != "" {
				pathCands = appendUniqueStr(pathCands, tail)
			}
		} else {
			if trimmedPath != "" && (noStructuredID || strings.Contains(trimmedPath, "/")) {
				if rawTrimmedPath != "" {
					if p1, err := url.PathUnescape(rawTrimmedPath); err == nil {
						pathCands = appendUniqueStr(pathCands, p1)
					}
				}
				pathCands = appendUniqueStr(pathCands, trimmedPath)
			}
		}
	}

	var tailFilename string
	if matchedStructured {
		tailFilename = extractStructuredTailFilename(escapedPath)
		if tailFilename == "" {
			tailFilename = extractStructuredTailFilename(reqPath)
		}
	} else {
		tailFilename = extractPlainTailFilename(escapedPath)
		if tailFilename == "" {
			tailFilename = extractPlainTailFilename(reqPath)
		}
	}

	return parsedRedirectFields{
		storage:            storage,
		pickCode:           pickCode,
		shareCode:          shareCode,
		receiveCode:        receiveCode,
		fileID:             fileID,
		sig:                sig,
		tailFilename:       tailFilename,
		pathCands:          pathCands,
		cloudPathCands:     cloudPathCands,
		inlineSig:          inlineSig,
		inlinePathCands:    inlinePathCands,
		inlineTailFilename: inlineTailFilename,
	}
}

func (h *RedirectHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startAt := time.Now()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.Resolver == nil {
		http.Error(w, "cloud link resolver not configured", http.StatusServiceUnavailable)
		return
	}

	parsed := parseRedirectRequestFields(r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, h.DefaultSlug)
	storage := parsed.storage
	pickCode := parsed.pickCode
	shareCode := parsed.shareCode
	receiveCode := parsed.receiveCode
	fileID := parsed.fileID
	sig := parsed.sig
	pathCands := parsed.pathCands
	cloudPathCands := parsed.cloudPathCands
	tailFilename := parsed.tailFilename

	verifyWithCandidates := func(candidateSig string, pCands []string) bool {
		if VerifyRedirectSignature(h.SigningSecret, candidateSig, storage, pickCode, shareCode, fileID, "") {
			return true
		}
		for _, pc := range pCands {
			if VerifyRedirectSignature(h.SigningSecret, candidateSig, storage, pickCode, shareCode, fileID, pc) {
				return true
			}
		}
		for _, cc := range cloudPathCands {
			if VerifyRedirectSignature(h.SigningSecret, candidateSig, storage, pickCode, shareCode, fileID, cc) {
				return true
			}
		}
		return false
	}

	// 可选签名校验（按双候选匹配，防 '+' 编码差异误拒；兼容 /redirect/<filename>?pick_code=... 无 path 查询参数，以及 path/cloud_path 模板）
	if h.SigningSecret != "" {
		sigOK := false
		if sig != "" {
			sigOK = verifyWithCandidates(sig, pathCands)
		} else if parsed.inlineSig != "" {
			// 仅当 query / 结构化路径未携带 sig 时，尝试按内联路径签名验签；
			// 仅在验证通过后才剥离该签名段，避免把普通 16-hex 目录名误当签名剥离。
			if verifyWithCandidates(parsed.inlineSig, parsed.inlinePathCands) {
				sigOK = true
				sig = parsed.inlineSig
				pathCands = parsed.inlinePathCands
				if parsed.inlineTailFilename != "" {
					tailFilename = parsed.inlineTailFilename
				}
			}
		}
		if !sigOK {
			if h.Logger != nil {
				h.Logger.WarnContext(r.Context(), "STRM 重定向签名校验失败",
					"storage", storage, "pick_code", pickCode, "reason", "invalid_signature")
			}
			http.Error(w, ErrInvalidSignature.Error(), http.StatusForbidden)
			return
		}
	}

	// 验签完成后统一将存储别名收敛为规范 slug（如 guangyapan/gy -> guangya），保证 DB 检索与直链路由一致。
	if normStorage := normalizeRedirectStorageSlug(storage); normStorage != "" {
		storage = normStorage
	}

	// 尝试用双候选路径查询 StrmMetaStore 补全 pick_code / cloud_path / share_code；
	// 当请求携带的旧 pick_code 在库中已失效时，按 remote_file_id / pathCands / 唯一文件名兜底定位最新活跃记录并切换新标识。
	var matchedRec *domain.StrmRecord
	var resolvedCloudPath string
	foundByPickCode := false
	foundByFileID := false
	if h.Store != nil {
		if pickCode != "" {
			if rec, _ := h.Store.GetStrmByPickCode(r.Context(), storage, pickCode); strmRecordMatchesStorage(rec, storage) {
				matchedRec = rec
				foundByPickCode = true
			}
		}
		if matchedRec == nil && fileID != "" {
			if rfStore, ok := h.Store.(interface {
				GetStrmByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error)
			}); ok {
				if rec, _ := rfStore.GetStrmByRemoteFileID(r.Context(), storage, fileID); strmRecordMatchesStorage(rec, storage) {
					matchedRec = rec
					foundByFileID = true
				}
			}
		}
		if matchedRec == nil {
			storageRelStore, hasStorageRelStore := h.Store.(strmStorageRelPathStore)
			for _, pCand := range pathCands {
				var rec *domain.StrmRecord
				if storage != "" && hasStorageRelStore {
					rec, _ = storageRelStore.GetStrmByStorageAndRelPath(r.Context(), storage, pCand)
				} else {
					rec, _ = h.Store.GetStrmByRelPath(r.Context(), pCand)
				}
				if strmRecordMatchesStorage(rec, storage) {
					matchedRec = rec
					break
				}
				if rec, _ := h.Store.GetStrmByPath(r.Context(), pCand); strmRecordMatchesStorage(rec, storage) {
					matchedRec = rec
					break
				}
			}
		}
		if matchedRec == nil && tailFilename != "" {
			var rec *domain.StrmRecord
			if h.FallbackByFilename != nil {
				rec, _ = h.FallbackByFilename(r.Context(), storage, tailFilename)
			} else if fnStore, ok := h.Store.(strmFilenameFallbackStore); ok {
				rec, _ = fnStore.GetStrmByFilename(r.Context(), storage, tailFilename)
			}
			if strmRecordMatchesStorage(rec, storage) {
				matchedRec = rec
			}
		}
	} else if tailFilename != "" && h.FallbackByFilename != nil {
		if rec, _ := h.FallbackByFilename(r.Context(), storage, tailFilename); strmRecordMatchesStorage(rec, storage) {
			matchedRec = rec
		}
	}

	var fallbackCloudPaths []string
	if matchedRec != nil && !strmRecordMatchesStorage(matchedRec, storage) {
		matchedRec = nil
	}
	if matchedRec != nil {
		if storage == "" {
			storage = normalizeRedirectStorageSlug(matchedRec.StorageSlug)
		}
		// 若请求携带旧 pick_code 未命中索引，但通过路径/文件名定位到最新活跃记录，必须改用最新 PickCode/RemoteFileID 防死循环
		if pickCode == "" || (!foundByPickCode && matchedRec.PickCode != "" && matchedRec.PickCode != pickCode) {
			if matchedRec.PickCode != "" {
				pickCode = matchedRec.PickCode
			}
		}
		if shareCode == "" {
			shareCode = matchedRec.ShareCode
			receiveCode = matchedRec.ShareReceiveCode
		}
		if fileID == "" || (!foundByPickCode && !foundByFileID && matchedRec.RemoteFileID != "" && matchedRec.RemoteFileID != fileID) {
			// 若请求在启用签名校验下显式绑定了 file_id 但未传路径候选，禁止仅凭 tailFilename 越界替换为其他文件的 RemoteFileID
			if !(h.SigningSecret != "" && fileID != "" && len(pathCands) == 0 && len(cloudPathCands) == 0 && !foundByFileID) {
				if matchedRec.RemoteFileID != "" {
					fileID = matchedRec.RemoteFileID
				}
			}
		}
		resolvedCloudPath = matchedRec.CloudPath
	} else if len(cloudPathCands) > 0 {
		fallbackCloudPaths = cloudPathCands
		resolvedCloudPath = cloudPathCands[0]
	} else if len(pathCands) > 0 {
		fallbackCloudPaths = pathCands
		resolvedCloudPath = pathCands[0]
	}

	if pickCode == "" && fileID == "" && (shareCode == "" || fileID == "") && resolvedCloudPath == "" {
		http.Error(w, ErrInvalidRedirectReq.Error(), http.StatusBadRequest)
		return
	}

	baseReq := domain.CloudLinkRequest{
		StorageSlug:      storage,
		PickCode:         pickCode,
		CloudPath:        resolvedCloudPath,
		ShareCode:        shareCode,
		ShareReceiveCode: receiveCode,
		RemoteFileID:     fileID,
		UserAgent:        r.Header.Get("User-Agent"),
		ClientIP:         extractRedirectClientIP(r),
		DeviceID:         extractRedirectDeviceID(r),
		Priority:         domain.QoSP0Realtime,
	}
	link, err := h.Resolver.ResolveDirectLink(r.Context(), baseReq)
	// LOOP8-08：纯路径且 DB 未命中时，保留 PathUnescape（保护 Disney+/HDR10+）为第一候选，
	// 仅在首个候选返回未找到错误时按候选序回退尝试 QueryUnescape 等后续候选（兼容 QueryEscape 编码空格 '+'）。
	if err != nil && matchedRec == nil && pickCode == "" && fileID == "" && shareCode == "" && len(fallbackCloudPaths) > 1 && isCloudLinkNotFoundErr(err) {
		for _, altPath := range fallbackCloudPaths[1:] {
			altReq := baseReq
			altReq.CloudPath = altPath
			altLink, altErr := h.Resolver.ResolveDirectLink(r.Context(), altReq)
			if altErr == nil {
				link = altLink
				err = nil
				resolvedCloudPath = altPath
				break
			}
			err = altErr
			if !isCloudLinkNotFoundErr(altErr) {
				break
			}
		}
	}
	if err != nil {
		// 若命中本地记录且已装配 PlayHealth，记入失败并在达阈值时触发单飞同步自愈；
		// 若成功刷出新 PickCode/RemoteFileID，直接透明重试签发 302 避免客户端首跳 502。
		if h.Health != nil && matchedRec != nil {
			healRes, _ := h.Health.RecordFailAndTrySyncHeal(r.Context(), matchedRec.StrmPath)
			if healRes != nil && healRes.Action == "refreshed_pickcode" {
				retryReq := baseReq
				if healRes.NewPickCode != "" {
					retryReq.PickCode = healRes.NewPickCode
					pickCode = healRes.NewPickCode
				}
				if healRes.NewRemoteFileID != "" {
					retryReq.RemoteFileID = healRes.NewRemoteFileID
					fileID = healRes.NewRemoteFileID
				}
				if retryLink, retryErr := h.Resolver.ResolveDirectLink(r.Context(), retryReq); retryErr == nil {
					link = retryLink
					err = nil
				} else {
					err = retryErr
				}
			}
		}
	}
	if err != nil {
		if isCloudLinkNotFoundErr(err) {
			if h.Logger != nil {
				h.Logger.WarnContext(r.Context(), "STRM 302 重定向解析云端直链失败",
					"storage", storage, "pick_code", pickCode, "cloud_path", resolvedCloudPath,
					"status", http.StatusNotFound, "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
			http.Error(w, "cloud file not found", http.StatusNotFound)
			return
		}
		if h.Logger != nil {
			h.Logger.WarnContext(r.Context(), "STRM 302 重定向解析云端直链失败",
				"storage", storage, "pick_code", pickCode, "cloud_path", resolvedCloudPath,
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		http.Error(w, "failed to resolve cloud link", http.StatusBadGateway)
		return
	}

	// 服务端零缓冲 Range 流式代理模式（如 Google Drive ProxyStream）：
	// 服务端代持 Authorization Header 与代理通道直透流媒体，绝不向客户端或响应头泄露 OAuth Token。
	if link.ProxyStream {
		h.serveProxyStream(w, r, storage, link, baseReq, matchedRec, startAt)
		return
	}

	if h.Logger != nil {
		h.Logger.DebugContext(r.Context(), "STRM 302 重定向成功",
			"storage", storage, "pick_code", pickCode, "from_cache", link.FromCache,
			"multi_playback_copy", link.MultiPlaybackCopy,
			"span_ms", time.Since(startAt).Milliseconds())
	}

	if link.MultiPlaybackCopy {
		w.Header().Set("X-MP-MultiPlayback", "COPY")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusFound)
	if h.Health != nil && matchedRec != nil {
		h.Health.RecordOutcomeAsync(matchedRec.StrmPath, true)
	}
}

var proxyStreamForwardReqHeaders = []string{
	"Range",
	"If-Range",
	"If-Modified-Since",
	"If-None-Match",
}

var proxyStreamForwardRespHeaders = []string{
	"Content-Type",
	"Content-Length",
	"Content-Range",
	"Accept-Ranges",
	"ETag",
	"Last-Modified",
	"Content-Disposition",
}

func (h *RedirectHandler) serveProxyStream(
	w http.ResponseWriter,
	r *http.Request,
	storage string,
	link *domain.CloudDirectLink,
	baseReq domain.CloudLinkRequest,
	matchedRec *domain.StrmRecord,
	startAt time.Time,
) {
	httpClient := defaultProxyStreamClient
	if h.StreamHTTPClientProvider != nil {
		cli, err := h.StreamHTTPClientProvider(r.Context(), storage)
		if err != nil {
			if h.Logger != nil {
				h.Logger.WarnContext(r.Context(), "STRM 流式代理获取云端网络客户端失败",
					"storage", storage, "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
			http.Error(w, "upstream proxy unavailable", http.StatusBadGateway)
			return
		}
		if cli != nil {
			httpClient = cli
		}
	}

	doUpstream := func(cur *domain.CloudDirectLink) (*http.Response, error) {
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, cur.URL, nil)
		if err != nil {
			return nil, err
		}
		for _, hk := range proxyStreamForwardReqHeaders {
			if v := r.Header.Get(hk); v != "" {
				upReq.Header.Set(hk, v)
			}
		}
		for k, v := range cur.Headers {
			upReq.Header.Set(k, v)
		}
		return httpClient.Do(upReq)
	}

	curLink := link
	resp, err := doUpstream(curLink)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if h.Logger != nil {
			h.Logger.WarnContext(r.Context(), "STRM 流式代理连接上游失败",
				"storage", storage, "span_ms", time.Since(startAt).Milliseconds(), "error", sanitizeProxyStreamErr(err))
		}
		http.Error(w, "failed to connect upstream stream", http.StatusBadGateway)
		return
	}

	// 首包前遇 401/403：通知底层刷新 OAuth Token 或轮换 Service Account 后重新解析直链透明重试 1 次（优先透传失败 Authorization 防并发误杀健康 SA，GD-17）
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && (h.StreamAuthRetryHookEx != nil || h.StreamAuthRetryHook != nil) {
		statusCode := resp.StatusCode
		failedAuth := ""
		if curLink != nil && curLink.Headers != nil {
			failedAuth = curLink.Headers["Authorization"]
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		retryOK := false
		if h.StreamAuthRetryHookEx != nil {
			retryOK = h.StreamAuthRetryHookEx(r.Context(), storage, statusCode, failedAuth)
		} else {
			retryOK = h.StreamAuthRetryHook(r.Context(), storage, statusCode)
		}
		if retryOK {
			retryReq := baseReq
			retryReq.ForceRefresh = true
			if newLink, rerr := h.Resolver.ResolveDirectLink(r.Context(), retryReq); rerr == nil && newLink != nil {
				curLink = newLink
				resp, err = doUpstream(curLink)
				if err != nil {
					if r.Context().Err() != nil {
						return
					}
					http.Error(w, "failed to reconnect upstream stream", http.StatusBadGateway)
					return
				}
			} else if isCloudLinkNotFoundErr(rerr) {
				http.Error(w, "upstream file not found", http.StatusNotFound)
				return
			} else {
				http.Error(w, "upstream auth refresh failed", http.StatusBadGateway)
				return
			}
		} else {
			http.Error(w, "upstream stream forbidden", http.StatusBadGateway)
			return
		}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified, http.StatusRequestedRangeNotSatisfiable:
		for _, hk := range proxyStreamForwardRespHeaders {
			if v := resp.Header.Get(hk); v != "" {
				w.Header().Set(hk, v)
			}
		}
		if w.Header().Get("Content-Type") == "" && curLink.MimeType != "" {
			w.Header().Set("Content-Type", curLink.MimeType)
		}
		if (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) && w.Header().Get("Accept-Ranges") == "" {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-MP-Stream-Mode", "PROXY-STREAM")
		w.WriteHeader(resp.StatusCode)

		if r.Method != http.MethodHead && resp.StatusCode != http.StatusNotModified {
			bufPtr := proxyStreamBufPool.Get().(*[]byte)
			streamCopyZeroBuffer(w, resp.Body, *bufPtr)
			proxyStreamBufPool.Put(bufPtr)
		}
		if h.Health != nil && matchedRec != nil && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
			h.Health.RecordOutcomeAsync(matchedRec.StrmPath, true)
		}
	case http.StatusNotFound:
		http.Error(w, "upstream file not found", http.StatusNotFound)
	default:
		if h.Logger != nil {
			h.Logger.WarnContext(r.Context(), "STRM 流式代理上游返回异常状态",
				"storage", storage, "status", resp.StatusCode, "span_ms", time.Since(startAt).Milliseconds())
		}
		http.Error(w, "upstream stream error", http.StatusBadGateway)
	}
}

func sanitizeProxyStreamErr(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Op + ": " + urlErr.Err.Error()
	}
	return err.Error()
}

func streamCopyZeroBuffer(w http.ResponseWriter, src io.Reader, buf []byte) {
	fl, _ := w.(http.Flusher)
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := w.Write(buf[:nr])
			if fl != nil {
				fl.Flush()
			}
			if werr != nil || nw != nr {
				return
			}
		}
		if rerr != nil {
			return
		}
	}
}

func isCloudLinkNotFoundErr(err error) bool {
	return domain.IsCloudFileNotFound(err)
}

func extractRedirectClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remoteHost := r.RemoteAddr
	if h, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = h
	}
	peerIP := net.ParseIP(strings.TrimSpace(remoteHost))
	if peerIP != nil && (peerIP.IsLoopback() || peerIP.IsPrivate()) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(cand); ip != nil && !ip.IsLoopback() && !ip.IsPrivate() {
					return ip.String()
				}
			}
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	return strings.TrimSpace(remoteHost)
}

func extractRedirectDeviceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, k := range []string{"DeviceId", "deviceId", "device_id", "X-Plex-Client-Identifier"} {
		if v := strings.TrimSpace(r.URL.Query().Get(k)); v != "" {
			return v
		}
	}
	for _, h := range []string{"X-Emby-Device-Id", "X-Plex-Client-Identifier", "X-Ugreen-Client-Id", "UG-Client-Id", "Client-Id"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

// ============================
// 内置线程安全内存 StrmMetaStore（供独立单测与轻量运行模式）
// ============================

var _ domain.StrmMetaStore = (*MemoryStore)(nil)

type MemoryStore struct {
	mu           sync.RWMutex
	nextID       int64
	byStrmPath   map[string]*domain.StrmRecord
	byRelPath    map[string]*domain.StrmRecord
	byPickCode   map[string]*domain.StrmRecord
	byFileID     map[string]*domain.StrmRecord
	byTransferID map[int64]*domain.StrmRecord
	mediaInfo    map[string]*domain.StrmMediaInfo
	miByRelPath  map[string]*domain.StrmMediaInfo
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byStrmPath:   make(map[string]*domain.StrmRecord),
		byRelPath:    make(map[string]*domain.StrmRecord),
		byPickCode:   make(map[string]*domain.StrmRecord),
		byFileID:     make(map[string]*domain.StrmRecord),
		byTransferID: make(map[int64]*domain.StrmRecord),
		mediaInfo:    make(map[string]*domain.StrmMediaInfo),
		miByRelPath:  make(map[string]*domain.StrmMediaInfo),
	}
}

func (s *MemoryStore) GetStrmByPath(_ context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byStrmPath[strmPath]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByRelPath(_ context.Context, mediaRelPath string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byRelPath[mediaRelPath]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByStorageAndRelPath(_ context.Context, storageSlug, mediaRelPath string) (*domain.StrmRecord, error) {
	wantSlug := normalizeRedirectStorageSlug(storageSlug)
	if wantSlug == "" {
		return s.GetStrmByRelPath(context.Background(), mediaRelPath)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.byStrmPath {
		if r == nil {
			continue
		}
		if normalizeRedirectStorageSlug(r.StorageSlug) == wantSlug && r.MediaRelPath == mediaRelPath {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *MemoryStore) GetStrmByPickCode(_ context.Context, storageSlug, pickCode string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byPickCode[storageSlug+":"+pickCode]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByRemoteFileID(_ context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byFileID[storageSlug+":"+remoteFileID]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

// GetStrmByFilename 按 (storageSlug, filename) 查找唯一活跃记录；若存在多条同名记录则 Fail-Closed 返回 nil。
func (s *MemoryStore) GetStrmByFilename(_ context.Context, storageSlug, filename string) (*domain.StrmRecord, error) {
	fn := strings.TrimSpace(filename)
	if fn == "" || strings.ContainsAny(fn, `/\`) {
		return nil, nil
	}
	slug := strings.ToLower(strings.TrimSpace(storageSlug))
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matched *domain.StrmRecord
	for _, r := range s.byStrmPath {
		if r == nil {
			continue
		}
		if slug != "" && strings.ToLower(strings.TrimSpace(r.StorageSlug)) != slug {
			continue
		}
		if path.Base(strings.ReplaceAll(r.MediaRelPath, `\`, "/")) == fn {
			if matched != nil {
				// 存在多条同名文件，Fail-Closed 不误重定向
				return nil, nil
			}
			matched = r
		}
	}
	if matched == nil {
		return nil, nil
	}
	cp := *matched
	return &cp, nil
}

func (s *MemoryStore) GetStrmByTransferID(_ context.Context, transferID int64) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byTransferID[transferID]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	if err := domain.AssertNotHTTPURL(rec.CloudPath); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	if old := s.byStrmPath[cp.StrmPath]; old != nil {
		cp.ID = old.ID
		if old.PickCode != "" && old.PickCode != cp.PickCode {
			delete(s.byPickCode, old.StorageSlug+":"+old.PickCode)
		}
	} else {
		s.nextID++
		cp.ID = s.nextID
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now()
	}
	s.byStrmPath[cp.StrmPath] = &cp
	if cp.MediaRelPath != "" {
		s.byRelPath[cp.MediaRelPath] = &cp
	}
	if cp.PickCode != "" {
		s.byPickCode[cp.StorageSlug+":"+cp.PickCode] = &cp
	}
	if cp.RemoteFileID != "" {
		s.byFileID[cp.StorageSlug+":"+cp.RemoteFileID] = &cp
	}
	if cp.TransferID != nil {
		s.byTransferID[*cp.TransferID] = &cp
	}
	return nil
}

func (s *MemoryStore) DeleteStrmByPath(_ context.Context, strmPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.byStrmPath[strmPath]; old != nil {
		delete(s.byStrmPath, strmPath)
		delete(s.byRelPath, old.MediaRelPath)
		if old.PickCode != "" {
			delete(s.byPickCode, old.StorageSlug+":"+old.PickCode)
		}
		if old.RemoteFileID != "" {
			delete(s.byFileID, old.StorageSlug+":"+old.RemoteFileID)
		}
		if old.TransferID != nil {
			delete(s.byTransferID, *old.TransferID)
		}
	}
	return nil
}

func (s *MemoryStore) RecordStrmPlayOutcome(_ context.Context, strmPath string, ok bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.byStrmPath[strmPath]
	if r == nil {
		return nil
	}
	now := time.Now()
	r.LastPlayAt = &now
	if ok {
		r.PlayOKCount++
	} else {
		r.PlayFailCount++
	}
	return nil
}

func (s *MemoryStore) GetStrmMediaInfo(_ context.Context, storageSlug, mediaKey string) (*domain.StrmMediaInfo, error) {
	s.mu.RLock()
	mi := s.mediaInfo[storageSlug+":"+mediaKey]
	s.mu.RUnlock()
	if mi == nil {
		return nil, nil
	}
	cp := *mi
	cp.Streams = append([]domain.MediaStream(nil), mi.Streams...)
	return &cp, nil
}

func (s *MemoryStore) GetStrmMediaInfoByRelPath(_ context.Context, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	s.mu.RLock()
	mi := s.miByRelPath[mediaRelPath]
	s.mu.RUnlock()
	if mi == nil {
		return nil, nil
	}
	cp := *mi
	cp.Streams = append([]domain.MediaStream(nil), mi.Streams...)
	return &cp, nil
}

func (s *MemoryStore) GetStrmMediaInfoByStorageAndRelPath(_ context.Context, storageSlug, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	slug := strings.ToLower(strings.TrimSpace(storageSlug))
	s.mu.RLock()
	defer s.mu.RUnlock()
	if slug == "" {
		if mi := s.miByRelPath[mediaRelPath]; mi != nil {
			cp := *mi
			cp.Streams = append([]domain.MediaStream(nil), mi.Streams...)
			return &cp, nil
		}
		return nil, nil
	}
	var best *domain.StrmMediaInfo
	for _, mi := range s.mediaInfo {
		if mi == nil || mi.MediaRelPath != mediaRelPath {
			continue
		}
		if strings.ToLower(strings.TrimSpace(mi.StorageSlug)) != slug {
			continue
		}
		if best == nil || mi.UpdatedAt.After(best.UpdatedAt) {
			best = mi
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	cp.Streams = append([]domain.MediaStream(nil), best.Streams...)
	return &cp, nil
}

func (s *MemoryStore) UpsertStrmMediaInfo(_ context.Context, info *domain.StrmMediaInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *info
	cp.Streams = append([]domain.MediaStream(nil), info.Streams...)
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now()
	}
	key := cp.StorageSlug + ":" + cp.MediaKey
	if existing := s.mediaInfo[key]; existing != nil &&
		existing.ProbeStatus == "ready" && len(existing.Streams) > 0 &&
		cp.ProbeStatus == "pending" && len(cp.Streams) == 0 {
		// 保护已有 ready 流信息不被瞬时探测失败清空降级
		preserved := *existing
		preserved.Streams = append([]domain.MediaStream(nil), existing.Streams...)
		preserved.LastError = cp.LastError
		preserved.UpdatedAt = cp.UpdatedAt
		s.mediaInfo[key] = &preserved
		if preserved.MediaRelPath != "" {
			s.miByRelPath[preserved.MediaRelPath] = &preserved
		}
		return nil
	}
	s.mediaInfo[key] = &cp
	if cp.MediaRelPath != "" {
		s.miByRelPath[cp.MediaRelPath] = &cp
	}
	return nil
}

func (s *MemoryStore) ListStrmRecordsAfterID(_ context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 1000
	}
	var all []domain.StrmRecord
	for _, r := range s.byStrmPath {
		if r.ID > afterID {
			all = append(all, *r)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}
