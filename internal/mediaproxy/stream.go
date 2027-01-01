package mediaproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	neoWarpProxyStreamBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 64*1024)
			return &buf
		},
	}
	neoWarpDefaultProxyStreamClient = &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
	}
)

// handleVideoStream 处理 GET/HEAD (/emby)?/Videos/{id}/stream(\.\w+)? 与 original / Download：
// 1. 优先验签 query 中的 neo_sig，0 次回查 Emby API 直取 pick_code / file_size / container；
// 2. HEAD 命中精确 file_size 时按配置直接秒回 200 OK (精确 Content-Length + Accept-Ranges) 或 302；
// 3. GET 走 LinkCache (UA/IP 亲和) + singleflight 折叠并发 Range 风暴，<0.2ms 返回 302 Found。
func (p *Proxy) handleVideoStream(w http.ResponseWriter, r *http.Request, itemID string) {
	start := time.Now()
	q := r.URL.Query()
	neoSig := strings.TrimSpace(queryGetFold(q, "neo_sig"))
	reqMSID := NormalizeMediaSourceID(queryGetFold(q, "MediaSourceId"))

	var (
		storageSlug      string
		pickCode         string
		shareCode        string
		shareReceiveCode string
		remoteFileID     string
		cloudPath        string
		strmPath         string
		fileSize         int64
		container        string
		resolved         bool
	)

	// 极速通道 1：无状态 neo_sig 直通（0 次 Emby API 调用！）
	// 若客户端显式携带了 neo_sig 但验签失败或 item_id/media_source_id 绑定不匹配，
	// 严禁落入通道 2 内存缓存或通道 3 管理员代查，必须立即回源上游 Emby 鉴权。
	var fallbackErr string
	neoSigInvalid := false
	if neoSig != "" {
		if payload, err := VerifyNeoSig(p.cfg.SigningSecret, neoSig, time.Now()); err == nil {
			payloadMSID := NormalizeMediaSourceID(payload.MediaSourceID)
			switch {
			case payload.ItemID == "" || payload.ItemID != itemID:
				fallbackErr = fmt.Sprintf("neo_sig item_id mismatch: token=%q req=%q", payload.ItemID, itemID)
				neoSigInvalid = true
			case reqMSID != "" && payloadMSID != "" && payloadMSID != reqMSID:
				fallbackErr = fmt.Sprintf("neo_sig media_source_id mismatch: token=%q req=%q", payloadMSID, reqMSID)
				neoSigInvalid = true
			default:
				storageSlug = payload.StorageSlug
				pickCode = payload.PickCode
				shareCode = payload.ShareCode
				shareReceiveCode = payload.ShareReceiveCode
				remoteFileID = payload.RemoteFileID
				cloudPath = payload.CloudPath
				strmPath = payload.StrmPath
				fileSize = payload.FileSize
				container = payload.Container
				resolved = true
				p.metrics.neoSigFastPath.Add(1)
			}
		} else {
			fallbackErr = err.Error()
			neoSigInvalid = true
		}
	}

	// 无 neo_sig 时仅允许经上游 Emby 确认对目标 itemID 拥有访问权限的调用方使用通道 2（内存映射）与通道 3（服务端 MediaReader 代查）；
	// 严禁凭“该 token 访问过其他公开条目”的全局缓存绕过 Emby 媒体库条目级 ACL：
	// 1) 未在任何上游接口验证过的陌生/伪造 token 直接回源透传（不合成额外探针请求，防止放大攻击）；
	// 2) 若 (token, itemID) 已在有效期内通过上游 PlaybackInfo/ItemDetail 校验，0 次上游回源直接放行；
	// 3) 若该 token 为已验证会话但尚未校验目标 itemID，以请求者自身凭据向上游做一次轻量只读条目 ACL 探测（singleflight 折叠并发 Range）：
	//    - 上游明确拒绝（401/403）时立即拒绝并按需吊销 token，绝不放行通道 2/3；
	//    - 上游返回 200 且含有效 MediaSources 时写入 (token, itemID) 缓存并放行；
	//    - 其他非预期状态保持 Fail-Closed，透传上游 Emby 自行鉴权。
	authOK := false
	if !resolved && !neoSigInvalid {
		if reqTok := extractEmbyAuthToken(r); reqTok != "" {
			if p.hasVerifiedItemAccess(reqTok, itemID) {
				authOK = true
			} else if p.isVerifiedEmbyToken(reqTok) {
				aclStatus, aclBody, aclCT, aclAllowed := p.verifyItemAccessWithUpstream(r.Context(), r, reqTok, itemID)
				if aclAllowed {
					authOK = true
				} else if aclStatus == http.StatusUnauthorized || aclStatus == http.StatusForbidden {
					if aclStatus == http.StatusUnauthorized {
						p.revokeEmbyToken(reqTok)
					}
					if aclCT != "" {
						w.Header().Set("Content-Type", aclCT)
					}
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(aclStatus)
					if len(aclBody) > 0 {
						_, _ = w.Write(aclBody)
					}
					return
				}
			}
		}
	}

	// 通道 2：命中内存 item/MediaSource 映射（依然 0 次 Emby API 调用）
	if !resolved && authOK {
		if m, ok := p.lookupSourceMapping(itemID, reqMSID); ok && !m.IsLiveTV {
			storageSlug = m.StorageSlug
			pickCode = m.PickCode
			shareCode = m.ShareCode
			shareReceiveCode = m.ShareReceiveCode
			remoteFileID = m.RemoteFileID
			cloudPath = m.CloudPath
			strmPath = m.StrmPath
			fileSize = m.FileSize
			container = m.Container
			resolved = true
		}
	}

	// 通道 3：极端兜底（第三方客户端跳过 PlaybackInfo 直接硬拼 stream URL），经 L0 MediaServerReader 查一次并缓存
	if !resolved && authOK && p.cfg.MediaReader != nil {
		meta, err := p.cfg.MediaReader.GetItemMeta(r.Context(), p.cfg.ServerName, itemID)
		if err != nil {
			if fallbackErr == "" {
				fallbackErr = err.Error()
			}
		} else if meta != nil && !meta.IsLiveTV && isStrmPath(meta.Path) {
			metaMSID := NormalizeMediaSourceID(meta.MediaSourceID)
			// 显式指定了 MediaSourceId 且与上游返回版本不一致时，禁止串播其他版本
			if reqMSID != "" && metaMSID != "" && metaMSID != reqMSID {
				fallbackErr = fmt.Sprintf("media_source_id mismatch: meta=%q req=%q", metaMSID, reqMSID)
			} else if rec, mi := p.resolveStrmAndMediaInfo(r.Context(), meta.Path); rec != nil {
				storageSlug = rec.StorageSlug
				pickCode = rec.PickCode
				shareCode = rec.ShareCode
				shareReceiveCode = rec.ShareReceiveCode
				remoteFileID = rec.RemoteFileID
				cloudPath = rec.CloudPath
				strmPath = rec.StrmPath
				fileSize = rec.FileSize
				if mi != nil {
					if mi.FileSize > 0 {
						fileSize = mi.FileSize
					}
					container = mi.Container
				}
				resolved = true
				p.saveSourceMapping(itemSourceMapping{
					ItemID:           itemID,
					MediaSourceID:    NormalizeMediaSourceID(meta.MediaSourceID),
					StorageSlug:      storageSlug,
					PickCode:         pickCode,
					ShareCode:        shareCode,
					ShareReceiveCode: shareReceiveCode,
					RemoteFileID:     remoteFileID,
					CloudPath:        cloudPath,
					StrmPath:         rec.StrmPath,
					MediaRelPath:     rec.MediaRelPath,
					FileSize:         fileSize,
					Container:        container,
					UpdatedAt:        time.Now(),
				})
			}
		}
	}

	// 非 STRM 或无法解析为云盘文件 -> 透明透传给上游 Emby/Jellyfin（如本地直盘视频或 LiveTV）
	if !resolved || (pickCode == "" && remoteFileID == "" && cloudPath == "") {
		if p.cfg.Logger != nil && fallbackErr != "" {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 302 令牌或媒体信息解析失败，已回源降级透传至上游媒体服",
				"item_id", itemID, "reason", "fallback_upstream", "error", fallbackErr)
		}
		p.reverseProxy.ServeHTTP(w, r)
		return
	}
	if storageSlug == "" {
		storageSlug = p.cfg.DefaultStorage
	}

	// HEAD 探头优化：命中精确 file_size 且配置 HeadDirect302=false 时直接秒回 200 OK，零击穿 115 与 Emby
	if r.Method == http.MethodHead && fileSize > 0 && !p.cfg.HeadDirect302 {
		p.metrics.headFastHandled.Add(1)
		w.Header().Set("Content-Type", mimeForContainer(container))
		w.Header().Set("Content-Length", strconv.FormatInt(fileSize, 10))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Neo-Warp-Head", "FAST-200")
		w.WriteHeader(http.StatusOK)
		return
	}

	ipBucket := p.linkCache.ResolveIPBucket(r)
	clientIP := p.linkCache.ResolvePlaybackClientIP(r)
	deviceID := ExtractEmbyDeviceID(r)
	resolveReq := domain.CloudLinkRequest{
		StorageSlug:      storageSlug,
		PickCode:         pickCode,
		CloudPath:        cloudPath,
		ShareCode:        shareCode,
		ShareReceiveCode: shareReceiveCode,
		RemoteFileID:     remoteFileID,
		UserAgent:        r.Header.Get("User-Agent"),
		ClientIP:         clientIP,
		DeviceID:         deviceID,
		Priority:         domain.QoSP0Realtime,
	}
	link, fromCache, err := p.linkCache.GetOrResolve(r.Context(), resolveReq, ipBucket)

	// STRM-01：携带旧 neo_sig 或旧映射解析云盘直链失败时，打破 502 死循环：
	// 1) 回查 StrmStore 最新记录，若查到新 PickCode 或新 RemoteFileID（兼容无 pick_code 的 u139）立即驱逐旧缓存并透明重试一次 GetOrResolve；
	// 2) 若 StrmStore 仍为旧值或重试仍失败且注入了 PlayHealHook，通过 singleflight 按 strmPath 折叠自愈并重试一次。
	if err != nil && r.Context().Err() == nil && (p.cfg.StrmStore != nil || p.cfg.PlayHealHook != nil) {
		oldPickCode := strings.TrimSpace(pickCode)
		oldRemoteFileID := strings.TrimSpace(remoteFileID)
		oldCloudPath := cloudPath
		oldStrmPath := strmPath
		if oldStrmPath == "" || oldCloudPath == "" {
			if m, ok := p.lookupSourceMapping(itemID, reqMSID); ok {
				if oldStrmPath == "" {
					oldStrmPath = m.StrmPath
					strmPath = m.StrmPath
				}
				if oldCloudPath == "" {
					oldCloudPath = m.CloudPath
					cloudPath = m.CloudPath
				}
			}
		}

		applyRecAndRetry := func(newRec *domain.StrmRecord, stage string) bool {
			if newRec == nil {
				return false
			}
			newPC := strings.TrimSpace(newRec.PickCode)
			curPC := strings.TrimSpace(pickCode)
			newFID := strings.TrimSpace(newRec.RemoteFileID)
			curFID := strings.TrimSpace(remoteFileID)
			pcChanged := newPC != "" && newPC != curPC
			fidChanged := newFID != "" && newFID != curFID
			if !pcChanged && !fidChanged {
				return false
			}
			p.invalidateStrmCacheWithRemoteFileID(
				firstNonEmptyMP(newRec.StrmPath, strmPath),
				firstNonEmptyMP(newRec.CloudPath, cloudPath),
				curPC,
				curFID,
			)
			if (oldPickCode != "" && oldPickCode != curPC) || (oldRemoteFileID != "" && oldRemoteFileID != curFID) {
				p.invalidateStrmCacheWithRemoteFileID(oldStrmPath, oldCloudPath, oldPickCode, oldRemoteFileID)
			}
			if strings.TrimSpace(newRec.StorageSlug) != "" {
				storageSlug = newRec.StorageSlug
			}
			if newPC != "" {
				pickCode = newPC
			}
			if newFID != "" {
				remoteFileID = newFID
			}
			if strings.TrimSpace(newRec.CloudPath) != "" {
				cloudPath = newRec.CloudPath
			}
			if strings.TrimSpace(newRec.StrmPath) != "" {
				strmPath = newRec.StrmPath
			}
			if strings.TrimSpace(newRec.ShareCode) != "" {
				shareCode = newRec.ShareCode
			}
			if strings.TrimSpace(newRec.ShareReceiveCode) != "" {
				shareReceiveCode = newRec.ShareReceiveCode
			}
			if newRec.FileSize > 0 {
				fileSize = newRec.FileSize
			}
			p.saveSourceMapping(itemSourceMapping{
				ItemID:           itemID,
				MediaSourceID:    reqMSID,
				StorageSlug:      storageSlug,
				PickCode:         pickCode,
				ShareCode:        shareCode,
				ShareReceiveCode: shareReceiveCode,
				RemoteFileID:     remoteFileID,
				CloudPath:        cloudPath,
				StrmPath:         strmPath,
				MediaRelPath:     newRec.MediaRelPath,
				FileSize:         fileSize,
				Container:        container,
				UpdatedAt:        time.Now(),
			})

			retryReq := resolveReq
			retryReq.StorageSlug = storageSlug
			retryReq.PickCode = pickCode
			retryReq.RemoteFileID = remoteFileID
			retryReq.CloudPath = cloudPath
			retryReq.ShareCode = shareCode
			retryReq.ShareReceiveCode = shareReceiveCode

			retryLink, retryCache, retryErr := p.linkCache.GetOrResolve(r.Context(), retryReq, ipBucket)
			link, fromCache, err = retryLink, retryCache, retryErr
			if retryErr == nil && p.cfg.Logger != nil {
				p.cfg.Logger.InfoContext(r.Context(), "Neo-Warp 302 播放期自动修复云端文件标识重试成功",
					"item_id", itemID, "stage", stage,
					"old_pick_code", oldPickCode, "new_pick_code", pickCode,
					"old_remote_file_id", oldRemoteFileID, "new_remote_file_id", remoteFileID)
			}
			return true
		}

		var latestRec *domain.StrmRecord
		if p.cfg.StrmStore != nil {
			latestRec = p.lookupLatestStrmRecord(r.Context(), storageSlug, strmPath, cloudPath, remoteFileID, pickCode)
			if latestRec != nil {
				_ = applyRecAndRetry(latestRec, "store_refresh")
			}
		}

		if err != nil && p.cfg.PlayHealHook != nil && r.Context().Err() == nil {
			currentRec := &domain.StrmRecord{
				StrmPath:         strmPath,
				StorageSlug:      storageSlug,
				PickCode:         pickCode,
				RemoteFileID:     remoteFileID,
				CloudPath:        cloudPath,
				ShareCode:        shareCode,
				ShareReceiveCode: shareReceiveCode,
				FileSize:         fileSize,
			}
			if latestRec != nil {
				cp := *latestRec
				currentRec = &cp
				if currentRec.StrmPath == "" {
					currentRec.StrmPath = strmPath
				}
				if currentRec.StorageSlug == "" {
					currentRec.StorageSlug = storageSlug
				}
				if currentRec.PickCode == "" {
					currentRec.PickCode = pickCode
				}
				if currentRec.CloudPath == "" {
					currentRec.CloudPath = cloudPath
				}
				if currentRec.RemoteFileID == "" {
					currentRec.RemoteFileID = remoteFileID
				}
			}
			healKey := normalizeSlashPath(currentRec.StrmPath)
			if healKey == "" {
				healKey = normalizeSlashPath(currentRec.CloudPath)
			}
			if healKey == "" {
				if idPart := firstNonEmptyMP(currentRec.PickCode, currentRec.RemoteFileID); idPart != "" {
					healKey = currentRec.StorageSlug + "|" + idPart
				}
			}
			if healKey != "" {
				resAny, healErr, _ := p.playHealSF.Do(healKey, func() (any, error) {
					healCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
					defer cancel()
					recCopy := *currentRec
					return p.cfg.PlayHealHook(healCtx, &recCopy)
				})
				if healErr == nil {
					if healed, ok := resAny.(*domain.StrmRecord); ok && healed != nil {
						_ = applyRecAndRetry(healed, "play_heal_hook")
					}
				}
			}
		}
	}

	if err != nil {
		if domain.IsCloudFileNotFound(err) {
			if p.cfg.Logger != nil {
				p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 302 重定向解析云端直链失败",
					"item_id", itemID, "storage", storageSlug, "pick_code", pickCode,
					"reason", "file_not_found", "status", http.StatusNotFound, "span_ms", time.Since(start).Milliseconds(), "error", err.Error())
			}
			http.Error(w, "cloud file not found", http.StatusNotFound)
			return
		}
		if p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 302 重定向解析云端直链失败",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode,
				"reason", "resolve_failed", "span_ms", time.Since(start).Milliseconds(), "error", err.Error())
		}
		http.Error(w, "failed to resolve cloud direct link", http.StatusBadGateway)
		return
	}

	if link.ProxyStream {
		p.serveProxyStream(w, r, itemID, storageSlug, link, resolveReq, ipBucket, fromCache, start)
		return
	}

	if r.Method == http.MethodHead {
		p.metrics.headFastHandled.Add(1)
	}
	latencyUs := time.Since(start).Microseconds()
	p.metrics.redirect302Total.Add(1)
	p.metrics.redirectLatencyUsSum.Add(latencyUs)

	if fromCache {
		w.Header().Set("X-Neo-Warp-Cache", "HIT")
		if p.cfg.Logger != nil {
			p.cfg.Logger.DebugContext(r.Context(), "Neo-Warp 302 直链缓存命中",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode, "cache", "HIT", "span_ms", latencyUs/1000)
		}
	} else {
		w.Header().Set("X-Neo-Warp-Cache", "MISS")
		if p.cfg.Logger != nil {
			// 记录 302 直链回源签发日志（按 NeoLog 规则同步写入 mediaproxy 与 all）
			p.cfg.Logger.InfoContext(r.Context(), "Neo-Warp 302 直链回源签发成功",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode, "cache", "MISS", "span_ms", latencyUs/1000)
		}
	}
	if link.MultiPlaybackCopy {
		w.Header().Set("X-Neo-Warp-MultiPlayback", "COPY")
	}
	w.Header().Set("X-Neo-Warp-Latency-Us", fmt.Sprintf("%d", latencyUs))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusFound)
}

var neoWarpProxyForwardReqHeaders = []string{
	"Range",
	"If-Range",
	"If-Modified-Since",
	"If-None-Match",
}

var neoWarpProxyForwardRespHeaders = []string{
	"Content-Type",
	"Content-Length",
	"Content-Range",
	"Accept-Ranges",
	"ETag",
	"Last-Modified",
	"Content-Disposition",
}

// serveProxyStream 以零缓冲 Range 流式代理转发需要服务端代持鉴权头或代理网络的云盘流媒体（如 Google Drive），
// 绝不向客户端或响应头泄露上游 OAuth Token，并在首包遇 401/403 时支持透明刷新/轮换重试一次。
func (p *Proxy) serveProxyStream(
	w http.ResponseWriter,
	r *http.Request,
	itemID, storageSlug string,
	link *domain.CloudDirectLink,
	resolveReq domain.CloudLinkRequest,
	ipBucket string,
	fromCache bool,
	start time.Time,
) {
	httpClient := neoWarpDefaultProxyStreamClient
	if p.cfg.StreamHTTPClientProvider != nil {
		cli, err := p.cfg.StreamHTTPClientProvider(r.Context(), storageSlug)
		if err != nil {
			if p.cfg.Logger != nil {
				p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 代理流获取云盘网络客户端失败",
					"item_id", itemID, "storage", storageSlug, "error", err.Error())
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
		for _, hk := range neoWarpProxyForwardReqHeaders {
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
		if p.cfg.Logger != nil {
			var uerr *url.Error
			errMsg := err.Error()
			if errors.As(err, &uerr) && uerr.Err != nil {
				errMsg = uerr.Op + ": " + uerr.Err.Error()
			}
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 代理流连接上游失败",
				"item_id", itemID, "storage", storageSlug, "error", errMsg)
		}
		http.Error(w, "failed to connect upstream stream", http.StatusBadGateway)
		return
	}

	// 首包前遇 401/403：驱逐旧链接缓存，通知底层刷新 Token 或轮换 SA 后透明重试一次（优先透传失败 Authorization 防并发误杀健康 SA，GD-17）
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && (p.cfg.StreamAuthRetryHookEx != nil || p.cfg.StreamAuthRetryHook != nil) {
		statusCode := resp.StatusCode
		failedAuth := ""
		if curLink != nil && curLink.Headers != nil {
			failedAuth = curLink.Headers["Authorization"]
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		p.linkCache.InvalidateWithRemoteFileID(resolveReq.PickCode, resolveReq.CloudPath, resolveReq.RemoteFileID)
		retryOK := false
		if p.cfg.StreamAuthRetryHookEx != nil {
			retryOK = p.cfg.StreamAuthRetryHookEx(r.Context(), storageSlug, statusCode, failedAuth)
		} else {
			retryOK = p.cfg.StreamAuthRetryHook(r.Context(), storageSlug, statusCode)
		}
		if retryOK {
			retryReq := resolveReq
			retryReq.ForceRefresh = true
			if newLink, _, rerr := p.linkCache.GetOrResolve(r.Context(), retryReq, ipBucket); rerr == nil && newLink != nil {
				curLink = newLink
				fromCache = false
				resp, err = doUpstream(curLink)
				if err != nil {
					if r.Context().Err() != nil {
						return
					}
					http.Error(w, "failed to reconnect upstream stream", http.StatusBadGateway)
					return
				}
			} else if domain.IsCloudFileNotFound(rerr) {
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
		if r.Method == http.MethodHead {
			p.metrics.headFastHandled.Add(1)
		}
		latencyUs := time.Since(start).Microseconds()
		p.metrics.redirect302Total.Add(1)
		p.metrics.redirectLatencyUsSum.Add(latencyUs)

		for _, hk := range neoWarpProxyForwardRespHeaders {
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
		if fromCache {
			w.Header().Set("X-Neo-Warp-Cache", "HIT")
		} else {
			w.Header().Set("X-Neo-Warp-Cache", "MISS")
		}
		w.Header().Set("X-Neo-Warp-Mode", "PROXY-STREAM")
		w.Header().Set("X-Neo-Warp-Latency-Us", fmt.Sprintf("%d", latencyUs))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(resp.StatusCode)

		if r.Method != http.MethodHead && resp.StatusCode != http.StatusNotModified {
			bufPtr := neoWarpProxyStreamBufPool.Get().(*[]byte)
			fl, _ := w.(http.Flusher)
			buf := *bufPtr
			for {
				nr, rerr := resp.Body.Read(buf)
				if nr > 0 {
					nw, werr := w.Write(buf[:nr])
					if fl != nil {
						fl.Flush()
					}
					if werr != nil || nw != nr {
						break
					}
				}
				if rerr != nil {
					break
				}
			}
			neoWarpProxyStreamBufPool.Put(bufPtr)
		}
	case http.StatusNotFound:
		http.Error(w, "upstream file not found", http.StatusNotFound)
	default:
		if p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 代理流上游返回异常状态",
				"item_id", itemID, "storage", storageSlug, "status", resp.StatusCode)
		}
		http.Error(w, "upstream stream error", http.StatusBadGateway)
	}
}

type upstreamItemACLResult struct {
	status      int
	body        []byte
	contentType string
	allowed     bool
}

// verifyItemAccessWithUpstream 以请求者自身 Emby Token 向上游媒体服执行一次轻量只读 PlaybackInfo ACL 核验
// （AutoOpenLiveStream=false 不触发 ffprobe，且按 (tokenHash, itemID) singleflight 折叠并发 Range 风暴）：
// - 仅在上游返回 200 且响应包含有效 MediaSources 时确认放行并缓存 (token, itemID) 权限；
// - 401/403 直接返回拒绝状态；其余状态保持 Fail-Closed 交由上游透传处理。
func (p *Proxy) verifyItemAccessWithUpstream(ctx context.Context, origReq *http.Request, reqTok, itemID string) (status int, body []byte, contentType string, allowed bool) {
	if p == nil || p.httpClient == nil || reqTok == "" || itemID == "" {
		return 0, nil, "", false
	}
	tokSum := sha256.Sum256([]byte(reqTok))
	sfKey := hex.EncodeToString(tokSum[:16]) + "|" + itemID

	resAny, _, _ := p.itemAccessSF.Do(sfKey, func() (any, error) {
		if p.hasVerifiedItemAccess(reqTok, itemID) {
			return upstreamItemACLResult{status: http.StatusOK, allowed: true}, nil
		}
		prefix := ""
		if origReq != nil && strings.HasPrefix(strings.ToLower(origReq.URL.Path), "/emby/") {
			prefix = "/emby"
		}
		q := url.Values{}
		q.Set("IsPlayback", "false")
		q.Set("AutoOpenLiveStream", "false")
		if origReq != nil {
			origQ := origReq.URL.Query()
			for _, k := range []string{"api_key", "apikey", "X-Emby-Token", "UserId"} {
				if v := strings.TrimSpace(queryGetFold(origQ, k)); v != "" {
					q.Set(k, v)
				}
			}
		}
		checkPath := fmt.Sprintf("%s/Items/%s/PlaybackInfo", prefix, url.PathEscape(itemID))
		upURL := p.buildUpstreamURL(checkPath, q.Encode())

		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		upReq, err := http.NewRequestWithContext(checkCtx, http.MethodGet, upURL, nil)
		if err != nil {
			return upstreamItemACLResult{}, nil
		}
		if origReq != nil {
			for _, h := range []string{"X-Emby-Token", "X-MediaBrowser-Token", "Authorization", "X-Emby-Authorization", "User-Agent"} {
				if v := origReq.Header.Get(h); v != "" {
					upReq.Header.Set(h, v)
				}
			}
		}
		if upReq.Header.Get("X-Emby-Token") == "" && queryGetFold(q, "api_key") == "" && queryGetFold(q, "apikey") == "" {
			upReq.Header.Set("X-Emby-Token", reqTok)
		}

		resp, err := p.httpClient.Do(upReq)
		if err != nil {
			return upstreamItemACLResult{}, nil
		}
		defer resp.Body.Close()

		respBody, rerr := readMaybeGzipped(resp)
		if rerr != nil {
			return upstreamItemACLResult{status: resp.StatusCode}, nil
		}
		ct := resp.Header.Get("Content-Type")
		if resp.StatusCode != http.StatusOK {
			return upstreamItemACLResult{
				status:      resp.StatusCode,
				body:        respBody,
				contentType: ct,
				allowed:     false,
			}, nil
		}
		var doc struct {
			MediaSources []any `json:"MediaSources"`
		}
		if json.Unmarshal(respBody, &doc) != nil || len(doc.MediaSources) == 0 {
			return upstreamItemACLResult{status: http.StatusOK, allowed: false}, nil
		}
		p.recordVerifiedItemAccess(reqTok, itemID)
		return upstreamItemACLResult{status: http.StatusOK, allowed: true}, nil
	})
	res, _ := resAny.(upstreamItemACLResult)
	return res.status, res.body, res.contentType, res.allowed
}

func mimeForContainer(container string) string {
	switch strings.ToLower(strings.TrimPrefix(container, ".")) {
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "ts", "m2ts":
		return "video/mp2t"
	default:
		return "video/x-matroska"
	}
}

// lookupLatestStrmRecord 按 strmPath -> 可选 GetStrmByCloudPath -> 可选 GetStrmByRemoteFileID -> GetStrmByPickCode
// 回查 StrmStore 最新记录，用于打破旧 neo_sig 导致的 502 死循环。
func (p *Proxy) lookupLatestStrmRecord(ctx context.Context, storageSlug, strmPath, cloudPath, remoteFileID, pickCode string) *domain.StrmRecord {
	if p == nil || p.cfg.StrmStore == nil {
		return nil
	}
	slug := strings.TrimSpace(storageSlug)
	if slug == "" {
		slug = p.cfg.DefaultStorage
	}
	if sp := normalizeSlashPath(strmPath); sp != "" {
		if rec, _ := p.cfg.StrmStore.GetStrmByPath(ctx, sp); rec != nil {
			return rec
		}
		if rec, _ := p.resolveStrmAndMediaInfo(ctx, sp); rec != nil {
			return rec
		}
	}
	if cp := normalizeSlashPath(cloudPath); cp != "" {
		if cpStore, ok := p.cfg.StrmStore.(interface {
			GetStrmByCloudPath(ctx context.Context, storageSlug, cloudPath string) (*domain.StrmRecord, error)
		}); ok {
			if rec, _ := cpStore.GetStrmByCloudPath(ctx, slug, cp); rec != nil {
				return rec
			}
		}
	}
	if rf := strings.TrimSpace(remoteFileID); rf != "" {
		if rfStore, ok := p.cfg.StrmStore.(interface {
			GetStrmByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error)
		}); ok {
			if rec, _ := rfStore.GetStrmByRemoteFileID(ctx, slug, rf); rec != nil {
				return rec
			}
		}
	}
	if pc := strings.TrimSpace(pickCode); pc != "" {
		if rec, _ := p.cfg.StrmStore.GetStrmByPickCode(ctx, slug, pc); rec != nil {
			return rec
		}
	}
	return nil
}

// ============================
// 两级智能预热（详情页 T-3s + 播放进度 T-180s）
// ============================

func (p *Proxy) triggerPrewarmRecord(rec *domain.StrmRecord, ua, ipBucket, clientIP, deviceID, stage string) {
	if rec == nil || p.cfg.CloudResolver == nil {
		return
	}
	dedupKey := stage + "|" + rec.StorageSlug + "|" + rec.PickCode + "|" + rec.ShareCode + ":" + rec.RemoteFileID + "|" + normalizeUA(ua) + "|" + strings.TrimSpace(clientIP) + "|" + strings.TrimSpace(deviceID)
	if !p.allowPrewarm(dedupKey) {
		return
	}
	if stage == "detail" {
		p.metrics.prewarmDetailCount.Add(1)
	} else {
		p.metrics.prewarmProgressCount.Add(1)
	}

	effClientIP := strings.TrimSpace(clientIP)
	if effClientIP == "" {
		effClientIP = ipBucket
	}
	effDeviceID := strings.TrimSpace(deviceID)
	go func(rc domain.StrmRecord) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _, err := p.linkCache.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug:      rc.StorageSlug,
			PickCode:         rc.PickCode,
			CloudPath:        rc.CloudPath,
			ShareCode:        rc.ShareCode,
			ShareReceiveCode: rc.ShareReceiveCode,
			RemoteFileID:     rc.RemoteFileID,
			UserAgent:        ua,
			ClientIP:         effClientIP,
			DeviceID:         effDeviceID,
			Priority:         domain.QoSP0Realtime,
			IsPrewarm:        true,
		}, ipBucket)
		if err != nil && p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(ctx, "Neo-Warp 智能预热解析直链失败",
				"mode", stage, "storage", rc.StorageSlug, "pick_code", rc.PickCode,
				"reason", "prewarm_failed", "error", err.Error())
		}
	}(*rec)
}

func (p *Proxy) triggerPrewarmNextEpisodes(itemID, ua, ipBucket, clientIP, deviceID, stage string, knownSeries bool) {
	if p.cfg.MediaReader == nil || p.cfg.CloudResolver == nil || itemID == "" {
		return
	}
	dedupKey := "next|" + stage + "|" + itemID + "|" + normalizeUA(ua) + "|" + strings.TrimSpace(clientIP) + "|" + strings.TrimSpace(deviceID)
	if !p.allowPrewarm(dedupKey) {
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		// 非剧集详情页（如播放进度上报）先核验条目是否属于剧集（具备 SeriesID），
		// 避免对电影等非剧集条目调用 Emby /Shows/{id}/Episodes 触发 404 WARN。
		if !knownSeries {
			if meta, merr := p.cfg.MediaReader.GetItemMeta(ctx, p.cfg.ServerName, itemID); merr == nil && meta != nil {
				if strings.TrimSpace(meta.SeriesID) == "" {
					return
				}
			}
		}
		nextEps, err := p.cfg.MediaReader.GetNextEpisodes(ctx, p.cfg.ServerName, itemID, p.cfg.PrewarmEpisodesAhead)
		if err != nil {
			if p.cfg.Logger != nil {
				if strings.Contains(err.Error(), "HTTP 404") {
					p.cfg.Logger.DebugContext(ctx, "Neo-Warp 预热跳过无后续剧集条目（上游返回 404）",
						"mode", stage, "item_id", itemID, "error", err.Error())
				} else {
					p.cfg.Logger.WarnContext(ctx, "Neo-Warp 预热拉取后续剧集失败",
						"mode", stage, "item_id", itemID, "reason", "prewarm_next_failed", "error", err.Error())
				}
			}
			return
		}
		if len(nextEps) == 0 {
			return
		}
		for _, ep := range nextEps {
			if !isStrmPath(ep.Path) {
				continue
			}
			rec, _ := p.resolveStrmAndMediaInfo(ctx, ep.Path)
			if rec == nil {
				continue
			}
			p.saveSourceMapping(itemSourceMapping{
				ItemID:           ep.ItemID,
				MediaSourceID:    NormalizeMediaSourceID(ep.MediaSourceID),
				ItemType:         "Episode",
				SeriesID:         ep.SeriesID,
				StorageSlug:      rec.StorageSlug,
				PickCode:         rec.PickCode,
				ShareCode:        rec.ShareCode,
				ShareReceiveCode: rec.ShareReceiveCode,
				RemoteFileID:     rec.RemoteFileID,
				CloudPath:        rec.CloudPath,
				StrmPath:         rec.StrmPath,
				MediaRelPath:     rec.MediaRelPath,
				FileSize:         rec.FileSize,
				Container:        ep.Container,
				RuntimeTicks:     ep.RuntimeTicks,
				UpdatedAt:        time.Now(),
			})
			p.triggerPrewarmRecord(rec, ua, ipBucket, clientIP, deviceID, stage)
		}
	}()
}

// allowPrewarm 执行 5 分钟去重窗口（自动过期清理 + 有界上限防长跑内存泄漏）+ 每分钟最大预热配额护栏。
func (p *Proxy) allowPrewarm(key string) bool {
	now := time.Now()
	p.prewarmMu.Lock()
	defer p.prewarmMu.Unlock()

	if last, ok := p.prewarmSeen[key]; ok && now.Sub(last) < 5*time.Minute {
		return false
	}
	// 清理已超过 5 分钟去重窗口的条目，并强制有界上限
	seenCutoff := now.Add(-5 * time.Minute)
	if len(p.prewarmSeen) >= maxPrewarmSeen/2 {
		for k, ts := range p.prewarmSeen {
			if ts.Before(seenCutoff) {
				delete(p.prewarmSeen, k)
			}
		}
	}
	for len(p.prewarmSeen) >= maxPrewarmSeen {
		var oldestKey string
		var oldestTS time.Time
		first := true
		for k, ts := range p.prewarmSeen {
			if first || ts.Before(oldestTS) {
				oldestKey = k
				oldestTS = ts
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.prewarmSeen, oldestKey)
	}

	// 滑动 1 分钟窗口限流
	cutoff := now.Add(-1 * time.Minute)
	kept := p.prewarmTimes[:0]
	for _, ts := range p.prewarmTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	p.prewarmTimes = kept
	if len(p.prewarmTimes) >= p.cfg.PrewarmMaxPerMinute {
		return false
	}
	p.prewarmSeen[key] = now
	p.prewarmTimes = append(p.prewarmTimes, now)
	return true
}
