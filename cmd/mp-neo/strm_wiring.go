package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// buildDefaultRedirectBaseURL 推导本机默认完整可达 HTTP /redirect 基址，供未配置 MP_PUBLIC_URL / 自定义模板时兜底。
func buildDefaultRedirectBaseURL(host string, port int) string {
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" || h == "::" {
		if lanIP := detectPreferredLANIPv4(); lanIP != "" {
			h = lanIP
		} else {
			h = "127.0.0.1"
		}
	}
	if port <= 0 {
		port = 3801
	}
	return fmt.Sprintf("http://%s:%d/redirect", h, port)
}

type lanIfaceCandidate struct {
	Name  string
	Flags net.Flags
	IPs   []net.IP
}

// isVirtualOrContainerIfaceName 判断网卡名称是否属于明显虚拟/容器桥接或隧道接口。
func isVirtualOrContainerIfaceName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return true
	}
	if low == "docker0" || low == "podman0" || low == "virbr0" || low == "cni0" || low == "lxcbr0" {
		return true
	}
	for _, prefix := range []string{
		"docker", "br-", "veth", "cni", "flannel", "calico", "kube-", "virbr",
		"podman", "cilium", "weave", "lxcbr", "tun", "tap", "utun", "tailscale", "wg",
	} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// selectPreferredLANIPv4 从网卡候选列表中选择优先的非虚拟/非容器桥接 IPv4 地址；
// 若机器或容器内不存在非虚拟网卡（例如仅存在虚拟/桥接网卡），回退至首个可用非回环、非链路本地 IPv4，确保同网段直连不被破坏。
func selectPreferredLANIPv4(candidates []lanIfaceCandidate) string {
	var fallbackIP string
	for _, cand := range candidates {
		if cand.Flags&net.FlagUp == 0 || cand.Flags&net.FlagLoopback != 0 {
			continue
		}
		virtual := isVirtualOrContainerIfaceName(cand.Name)
		for _, ip := range cand.IPs {
			if ip == nil {
				continue
			}
			v4 := ip.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if !virtual {
				return v4.String()
			}
			if fallbackIP == "" {
				fallbackIP = v4.String()
			}
		}
	}
	return fallbackIP
}

func detectPreferredLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	candidates := make([]lanIfaceCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		var ips []net.IP
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP != nil {
				ips = append(ips, ipNet.IP)
			}
		}
		if len(ips) > 0 {
			candidates = append(candidates, lanIfaceCandidate{
				Name:  iface.Name,
				Flags: iface.Flags,
				IPs:   ips,
			})
		}
	}
	return selectPreferredLANIPv4(candidates)
}

func isRunningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		low := strings.ToLower(string(raw))
		if strings.Contains(low, "docker") || strings.Contains(low, "containerd") || strings.Contains(low, "kubepods") || strings.Contains(low, "podman") {
			return true
		}
	}
	return false
}

// isPrivateOrLoopbackRedirectBase 判断回退基址的主机部分是否属于回环/私网地址，并标记是否命中常见 Docker bridge 网段（172.16.0.0/12）。
func isPrivateOrLoopbackRedirectBase(baseURL string) (host string, isPrivateOrLoopback bool, isDockerBridgeSubnet bool) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", false, false
	}
	host = strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", false, false
	}
	if strings.EqualFold(host, "localhost") {
		return host, true, false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host, false, false
	}
	if v4 := ip.To4(); v4 != nil {
		// 172.16.0.0/12 常见 Docker 默认 bridge 网段
		isDockerBridgeSubnet = v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31
		// 含 CGNAT 100.64.0.0/10
		isCGNAT := v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
		isPrivateOrLoopback = v4.IsLoopback() || v4.IsPrivate() || v4.IsLinkLocalUnicast() || isCGNAT
		return host, isPrivateOrLoopback, isDockerBridgeSubnet
	}
	isPrivateOrLoopback = ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	return host, isPrivateOrLoopback, false
}

// warnFallbackRedirectBaseIfNeeded 当 STRM 重定向基址落回自动探测的私网/回环地址时输出清晰 WARN 日志，
// 提示用户配置稳定的 MP_PUBLIC_URL / APP_DOMAIN，防止容器重建 IP 变更后存量 .strm 失效。
func warnFallbackRedirectBaseIfNeeded(ctx context.Context, rtCfg api.StrmRuntimeConfig, logger *slog.Logger) {
	warnFallbackRedirectBaseWithEnv(ctx, rtCfg, isRunningInContainer(), logger)
}

func warnFallbackRedirectBaseWithEnv(ctx context.Context, rtCfg api.StrmRuntimeConfig, inContainer bool, logger *slog.Logger) {
	if logger == nil || rtCfg.RedirectBaseSource != api.RedirectBaseSourceFallback {
		return
	}
	effectiveBase := strings.TrimSpace(rtCfg.EffectiveRedirectBase)
	if effectiveBase == "" {
		effectiveBase = strings.TrimSpace(rtCfg.EffectiveRedirectURL)
	}
	host, isPrivOrLoop, isDockerBridge := isPrivateOrLoopbackRedirectBase(effectiveBase)
	if !isPrivOrLoop {
		return
	}
	logger.WarnContext(
		ctx,
		"STRM 重定向基址未显式配置，当前落回自动探测的内网/回环地址；Docker 容器重建导致 IP 变更后存量 .strm 将失效，请前往「STRM → 设置」配置对外访问地址（MP_PUBLIC_URL）或在环境变量中配置 MP_PUBLIC_URL / APP_DOMAIN",
		"effective_redirect_base", effectiveBase,
		"redirect_base_source", rtCfg.RedirectBaseSource,
		"detected_host", host,
		"in_container", inContainer,
		"docker_bridge_subnet", isDockerBridge,
	)
}

func normalizeAuditCloudPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if trimmed == "" {
		return ""
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if clean == "." {
		return ""
	}
	return clean
}

// newCloudExistenceCheckerEx 构造支持同路径覆写更换 RemoteFileID 的增强云端存在性校验与自愈回调（支持 115 与移动云盘 u139）：
//   - cacheFirst=true（审计巡检场景）：优先查本地 cloud_file_cache 零 API 消耗，缓存缺失或发现同 ID 路径漂移时再低优核验对应云盘；
//   - cacheFirst=false（播放自愈场景）：直接请求对应云盘获取最新状态；
//   - 若旧 RemoteFileID 已迁往他处且原路径无文件 -> 返回 Exists=false, Reason="stale_moved"；
//   - 若云端原路径存在合法非目录文件（含同路径覆盖上传导致 FileID / PickCode 变更）-> 返回 Exists=true 及最新 NewRemoteFileID / NewPickCode，
//     触发 PlayHealth / Auditor 原地原子自愈重建 .strm，严禁把同路径覆写误删为死链。
func extractExtraCloudClients(extra []any) (*cloudguangya.Client, *cloudgdrive.Client) {
	var gy *cloudguangya.Client
	var gd *cloudgdrive.Client
	for _, item := range extra {
		switch v := item.(type) {
		case *cloudguangya.Client:
			if v != nil && gy == nil {
				gy = v
			}
		case *cloudgdrive.Client:
			if v != nil && gd == nil {
				gd = v
			}
		}
	}
	return gy, gd
}

func newCloudExistenceCheckerEx(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, cacheFirst bool, extraClouds ...any) strm.CloudExistenceCheckerEx {
	cloudGuangyaClient, cloudGDriveClient := extractExtraCloudClients(extraClouds)
	return func(ctx context.Context, rec *domain.StrmRecord) (strm.CloudExistenceResult, error) {
		if rec == nil {
			return strm.CloudExistenceResult{Exists: false}, nil
		}
		// 分享直挂条目无自有网盘目录节点，保持存在避免误删
		if rec.ShareCode != "" {
			return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
		}
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		wantPath := normalizeAuditCloudPath(rec.CloudPath)
		driftedInCache := false

		if cacheFirst && database != nil {
			if rec.RemoteFileID != "" {
				if cached, err := database.GetCloudFileCacheByID(ctx, slug, rec.RemoteFileID); err == nil && cached != nil {
					cachedPath := normalizeAuditCloudPath(cached.CloudPath)
					if wantPath == "" || cachedPath == "" || cachedPath == wantPath {
						return strm.CloudExistenceResult{Exists: true, NewPickCode: cached.PickCode}, nil
					}
					// 同 remote_file_id 在缓存中已迁至新路径，标记漂移，绝不当作健康放过
					driftedInCache = true
				}
			}
			if rec.CloudPath != "" {
				if cached, err := database.GetCloudFileCacheByPath(ctx, slug, rec.CloudPath); err == nil && cached != nil && !cached.IsDir {
					return strm.CloudExistenceResult{
						Exists:          true,
						NewRemoteFileID: strings.TrimSpace(cached.RemoteFileID),
						NewPickCode:     cached.PickCode,
					}, nil
				}
			}
		}

		// 移动云盘 u139 存在性核验
		if slug == "u139" {
			if cloud139Client == nil || !cloud139Client.HasAuth() {
				if driftedInCache {
					return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
				}
				return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
			}
			if rec.CloudPath != "" {
				item, err := cloud139Client.GetItemStrict(ctx, rec.CloudPath)
				if err != nil {
					if err == cloud139.ErrNotFound {
						reason := ""
						if driftedInCache {
							reason = "stale_moved"
						}
						return strm.CloudExistenceResult{Exists: false, Reason: reason}, nil
					}
					return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, err
				}
				if item == nil || item.IsDir {
					return strm.CloudExistenceResult{Exists: false}, nil
				}
				newFID := strings.TrimSpace(item.FileID)
				if database != nil && newFID != "" {
					_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "u139",
						RemoteFileID: newFID,
						ParentCID:    strings.TrimSpace(item.ParentID),
						CloudPath:    rec.CloudPath,
						IsDir:        false,
						FileSize:     item.Size,
						SHA1:         item.SHA256,
					})
				}
				return strm.CloudExistenceResult{
					Exists:          true,
					NewRemoteFileID: newFID,
				}, nil
			}
			return strm.CloudExistenceResult{Exists: true}, nil
		}

		// 光鸭云盘 guangya 存在性核验：优先按 fileId O(1) 调 GetFileDetail，缺失或路径漂移时再回退 GetItemStrict
		if slug == "guangya" {
			if cloudGuangyaClient == nil || !cloudGuangyaClient.HasAuth() {
				if driftedInCache {
					return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
				}
				return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
			}
			if rec.RemoteFileID != "" {
				if det, derr := cloudGuangyaClient.GetFileDetail(ctx, rec.RemoteFileID); derr == nil && det != nil && !det.IsDir {
					realPath := normalizeAuditCloudPath(det.Path)
					if wantPath == "" || realPath == "" || realPath == wantPath {
						if database != nil && rec.CloudPath != "" {
							_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
								StorageSlug:  "guangya",
								RemoteFileID: det.FileID,
								ParentCID:    strings.TrimSpace(det.ParentID),
								CloudPath:    rec.CloudPath,
								IsDir:        false,
								FileSize:     det.Size,
							})
						}
						return strm.CloudExistenceResult{
							Exists:          true,
							NewRemoteFileID: det.FileID,
						}, nil
					}
					// 云端实时详情证实该 remote_file_id 已迁至新路径，继续按旧路径核验确认旧路径是否失效或被覆写
					driftedInCache = true
				}
			}
			if rec.CloudPath != "" {
				item, err := cloudGuangyaClient.GetItemStrict(ctx, rec.CloudPath)
				if err != nil {
					if err == cloudguangya.ErrNotFound {
						reason := ""
						if driftedInCache {
							reason = "stale_moved"
						}
						return strm.CloudExistenceResult{Exists: false, Reason: reason}, nil
					}
					return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, err
				}
				if item == nil || item.IsDir {
					return strm.CloudExistenceResult{Exists: false}, nil
				}
				newFID := strings.TrimSpace(item.FileID)
				if database != nil && newFID != "" {
					_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "guangya",
						RemoteFileID: newFID,
						ParentCID:    strings.TrimSpace(item.ParentID),
						CloudPath:    rec.CloudPath,
						IsDir:        false,
						FileSize:     item.Size,
					})
				}
				return strm.CloudExistenceResult{
					Exists:          true,
					NewRemoteFileID: newFID,
				}, nil
			}
			return strm.CloudExistenceResult{Exists: true}, nil
		}

		// Google Drive 存在性核验：优先按 fileId O(1) 调 GetFileDetail，缺失/越出 RootID/目标已回收或路径漂移时再回退 GetItemStrict
		if slug == "gdrive" {
			if cloudGDriveClient == nil || !cloudGDriveClient.HasAuth() {
				if driftedInCache {
					return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
				}
				return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
			}
			if rec.RemoteFileID != "" {
				det, derr := cloudGDriveClient.GetFileDetail(ctx, rec.RemoteFileID)
				if derr == nil && det != nil && !det.IsDir {
					if det.OutOfRoot || det.TargetTrashed {
						driftedInCache = true
					} else {
						realPath := normalizeAuditCloudPath(det.Path)
						if wantPath == "" || (realPath != "" && realPath == wantPath) {
							if database != nil && rec.CloudPath != "" {
								_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
									StorageSlug:  "gdrive",
									RemoteFileID: det.FileID,
									ParentCID:    strings.TrimSpace(det.ParentID),
									CloudPath:    rec.CloudPath,
									IsDir:        false,
									FileSize:     det.Size,
								})
							}
							return strm.CloudExistenceResult{
								Exists:          true,
								NewRemoteFileID: det.FileID,
							}, nil
						}
						driftedInCache = true
					}
				} else if errors.Is(derr, cloudgdrive.ErrNotFound) {
					if rec.CloudPath == "" {
						return strm.CloudExistenceResult{Exists: false}, nil
					}
					driftedInCache = true
				} else if derr != nil && rec.CloudPath == "" {
					// 远端 403/500 等非 NotFound 错误严格 Fail-Closed 透传错误，不静默吞错
					return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, derr
				}
			}
			if rec.CloudPath != "" {
				item, err := cloudGDriveClient.GetItemStrict(ctx, rec.CloudPath)
				if err != nil {
					if errors.Is(err, cloudgdrive.ErrNotFound) {
						reason := ""
						if driftedInCache {
							reason = "stale_moved"
						}
						return strm.CloudExistenceResult{Exists: false, Reason: reason}, nil
					}
					return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, err
				}
				if item == nil || item.IsDir {
					return strm.CloudExistenceResult{Exists: false}, nil
				}
				// GD-23: 快捷方式需二次验证目标未进回收站，防止目标已删但快捷方式仍存活被误判健康
				if item.IsShortcut {
					scDet, scErr := cloudGDriveClient.GetFileDetail(ctx, item.FileID)
					if scErr != nil {
						if errors.Is(scErr, cloudgdrive.ErrNotFound) {
							return strm.CloudExistenceResult{Exists: false}, nil
						}
						return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, scErr
					}
					if scDet == nil || scDet.TargetTrashed || scDet.OutOfRoot {
						return strm.CloudExistenceResult{Exists: false}, nil
					}
					if scDet.Size > 0 {
						item.Size = scDet.Size
					}
				}
				newFID := strings.TrimSpace(item.FileID)
				if database != nil && newFID != "" {
					_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "gdrive",
						RemoteFileID: newFID,
						ParentCID:    strings.TrimSpace(item.ParentID),
						CloudPath:    rec.CloudPath,
						IsDir:        false,
						FileSize:     item.Size,
					})
				}
				return strm.CloudExistenceResult{
					Exists:          true,
					NewRemoteFileID: newFID,
				}, nil
			}
			if driftedInCache {
				return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
			}
			return strm.CloudExistenceResult{Exists: true}, nil
		}

		if cloudClient == nil || (!cloudClient.HasOpenAPIChannel() && !cloudClient.HasCookieChannel()) {
			if driftedInCache {
				return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
			}
			return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
		}
		if cloudClient.GuardState(ctx, slug).Tripped {
			if driftedInCache {
				return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
			}
			return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
		}
		if rec.RemoteFileID != "" {
			if item, err := cloudClient.GetInfoByID(ctx, domain.QoSP2Backfill, rec.RemoteFileID); err == nil && item != nil {
				realPath := normalizeAuditCloudPath(item.FullCloudPath())
				if wantPath == "" || realPath == "" || realPath == wantPath {
					return strm.CloudExistenceResult{Exists: true, NewPickCode: item.PickCode}, nil
				}
				// 云端实时元数据证实该 remote_file_id 已迁至新路径，继续按旧路径核验确认旧路径是否已失效或已有覆写新文件
				driftedInCache = true
			}
		}
		if rec.CloudPath != "" {
			item, err := cloudClient.GetItemStrict(ctx, rec.CloudPath)
			if err != nil {
				if err == cloud115.ErrNotFound {
					reason := ""
					if driftedInCache {
						reason = "stale_moved"
					}
					return strm.CloudExistenceResult{Exists: false, Reason: reason}, nil
				}
				return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, err
			}
			if item != nil && !item.IsDir {
				newFID := strings.TrimSpace(item.FileID)
				if database != nil && newFID != "" {
					_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  slug,
						RemoteFileID: newFID,
						ParentCID:    strings.TrimSpace(item.ParentCID),
						PickCode:     strings.TrimSpace(item.PickCode),
						CloudPath:    rec.CloudPath,
						IsDir:        false,
						FileSize:     item.Size,
						SHA1:         item.SHA1,
					})
				}
				return strm.CloudExistenceResult{
					Exists:          true,
					NewRemoteFileID: newFID,
					NewPickCode:     item.PickCode,
				}, nil
			}
			reason := ""
			if driftedInCache {
				reason = "stale_moved"
			}
			return strm.CloudExistenceResult{Exists: false, Reason: reason}, nil
		}
		if driftedInCache {
			return strm.CloudExistenceResult{Exists: false, Reason: "stale_moved"}, nil
		}
		return strm.CloudExistenceResult{Exists: true, NewPickCode: rec.PickCode}, nil
	}
}

func newCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, cacheFirst bool, extraClouds ...any) strm.CloudExistenceChecker {
	ex := newCloudExistenceCheckerEx(database, cloudClient, cloud139Client, cacheFirst, extraClouds...)
	return func(ctx context.Context, rec *domain.StrmRecord) (bool, string, error) {
		res, err := ex(ctx, rec)
		return res.Exists, res.NewPickCode, err
	}
}

// newBatchCloudExistenceChecker 为全盘 STRM 审计构建按批次查询 cloud_file_cache 的云端存在性校验器：
// 仅按当前批次（<=500 条）涉及的存储与 remote_file_id / cloud_path 分批查库，巡检完该批即释放，避免全量加载十万级大 map；
// 同时校验 cloud_path 规范化一致性，精准识别共享 remote_file_id 的过期旧路径死链（stale_moved）以及同路径覆写更换 FileID 的原地自愈。
func newBatchCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, extraClouds ...any) strm.CloudBatchExistenceChecker {
	fallbackEx := newCloudExistenceCheckerEx(database, cloudClient, cloud139Client, true, extraClouds...)
	return func(ctx context.Context, entries []domain.StrmAuditEntry) ([]strm.CloudBatchCheckResult, error) {
		results := make([]strm.CloudBatchCheckResult, len(entries))
		if len(entries) == 0 {
			return results, nil
		}
		if database == nil {
			for i, entry := range entries {
				res, err := fallbackEx(ctx, &domain.StrmRecord{
					StrmPath:     entry.StrmPath,
					StorageSlug:  entry.StorageSlug,
					RemoteFileID: entry.RemoteFileID,
					PickCode:     entry.PickCode,
					ShareCode:    entry.ShareCode,
					CloudPath:    entry.CloudPath,
				})
				results[i] = strm.CloudBatchCheckResult{
					Exists:          res.Exists,
					NewRemoteFileID: res.NewRemoteFileID,
					NewPickCode:     res.NewPickCode,
					Reason:          res.Reason,
					Err:             err,
				}
			}
			return results, nil
		}

		type slugKeys struct {
			ids   []string
			paths []string
		}
		bySlugReq := make(map[string]*slugKeys, 2)
		for _, entry := range entries {
			if entry.ShareCode != "" {
				continue
			}
			slug := normalizeCloudStorageSlug(entry.StorageSlug)
			if slug == "" {
				slug = "u115"
			}
			sk := bySlugReq[slug]
			if sk == nil {
				sk = &slugKeys{}
				bySlugReq[slug] = sk
			}
			if entry.RemoteFileID != "" {
				sk.ids = append(sk.ids, entry.RemoteFileID)
			}
			if entry.CloudPath != "" {
				sk.paths = append(sk.paths, entry.CloudPath)
			}
		}

		type slugLookup struct {
			byID   map[string]db.CloudFileCacheAuditNode
			byPath map[string]db.CloudFileCacheAuditNode
		}
		lookups := make(map[string]slugLookup, len(bySlugReq))
		for slug, sk := range bySlugReq {
			byID, byPath, err := database.LookupCloudFileCacheBatch(ctx, slug, sk.ids, sk.paths)
			if err != nil {
				return nil, err
			}
			lookups[slug] = slugLookup{byID: byID, byPath: byPath}
		}

		for i, entry := range entries {
			if entry.ShareCode != "" {
				results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: entry.PickCode}
				continue
			}
			slug := normalizeCloudStorageSlug(entry.StorageSlug)
			if slug == "" {
				slug = "u115"
			}
			lk := lookups[slug]
			wantPath := normalizeAuditCloudPath(entry.CloudPath)
			driftedByID := false
			if entry.RemoteFileID != "" {
				if node, ok := lk.byID[entry.RemoteFileID]; ok {
					nodePath := normalizeAuditCloudPath(node.CloudPath)
					if wantPath == "" || nodePath == "" || nodePath == wantPath {
						results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: node.PickCode}
						continue
					}
					// 同 remote_file_id 在云端缓存中已迁至新路径，严禁误判健康
					driftedByID = true
				}
			}
			if entry.CloudPath != "" {
				if node, ok := lk.byPath[entry.CloudPath]; ok {
					results[i] = strm.CloudBatchCheckResult{
						Exists:          true,
						NewRemoteFileID: strings.TrimSpace(node.RemoteFileID),
						NewPickCode:     node.PickCode,
					}
					continue
				}
			}
			// 批次缓存未命中或检测到路径漂移时回退云端实时校验（仅占极少比例死链/漂移条目）
			res, err := fallbackEx(ctx, &domain.StrmRecord{
				StrmPath:     entry.StrmPath,
				StorageSlug:  slug,
				RemoteFileID: entry.RemoteFileID,
				PickCode:     entry.PickCode,
				ShareCode:    entry.ShareCode,
				CloudPath:    entry.CloudPath,
			})
			reason := res.Reason
			if err == nil && !res.Exists && reason == "" && driftedByID {
				reason = "stale_moved"
			}
			results[i] = strm.CloudBatchCheckResult{
				Exists:          res.Exists,
				NewRemoteFileID: res.NewRemoteFileID,
				NewPickCode:     res.NewPickCode,
				Reason:          reason,
				Err:             err,
			}
		}
		return results, nil
	}
}

func newStrmGenerator(writer *strm.Writer, database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, logger *slog.Logger, extraClouds ...any) *strm.Generator {
	cloudGuangyaClient, cloudGDriveClient := extractExtraCloudClients(extraClouds)
	lister := func(ctx context.Context, storageSlug, cid, cloudPath string) ([]strm.CloudEntry, error) {
		if normalizeCloudStorageSlug(storageSlug) == "gdrive" {
			if cloudGDriveClient == nil {
				return nil, fmt.Errorf("Google Drive 客户端未初始化")
			}
			normPath := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudPath), "/"))
			if strings.TrimSpace(cid) == "0" && normPath == "/" {
				cid = ""
			}
			items, err := cloudGDriveClient.ListDir(ctx, cid, cloudPath)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			for _, it := range items {
				var modTS int64
				if !it.ModifiedAt.IsZero() {
					modTS = it.ModifiedAt.Unix()
				}
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					SHA1:       it.MD5,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: modTS,
				})
			}
			return out, nil
		}
		if normalizeCloudStorageSlug(storageSlug) == "guangya" {
			if cloudGuangyaClient == nil {
				return nil, fmt.Errorf("光鸭云盘客户端未初始化")
			}
			normPath := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudPath), "/"))
			if strings.TrimSpace(cid) == "0" && normPath == "/" {
				cid = ""
			}
			items, err := cloudGuangyaClient.ListDir(ctx, cid, cloudPath)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			for _, it := range items {
				var modTS int64
				if !it.ModifiedAt.IsZero() {
					modTS = it.ModifiedAt.Unix()
				}
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: modTS,
				})
			}
			return out, nil
		}
		if normalizeCloudStorageSlug(storageSlug) == "u139" {
			if cloud139Client == nil {
				return nil, fmt.Errorf("移动云盘客户端未初始化")
			}
			// 移动云盘不使用 115 专属根目录 "0"；扫描根目录时置空交由 cloud139.Client 自动回退至 cred.RootID
			normPath := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudPath), "/"))
			if strings.TrimSpace(cid) == "0" && normPath == "/" {
				cid = ""
			}
			items, err := cloud139Client.ListDir(ctx, cid, cloudPath)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			for _, it := range items {
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					SHA1:       it.SHA256,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: it.ModifyTime,
				})
			}
			return out, nil
		}
		if cloudClient == nil {
			return nil, fmt.Errorf("115 客户端未初始化")
		}
		items, err := cloudClient.ListDir(ctx, domain.QoSP2Backfill, cid, cloudPath)
		if err != nil {
			return nil, err
		}
		out := make([]strm.CloudEntry, 0, len(items))
		for _, it := range items {
			out = append(out, strm.CloudEntry{
				FileID:     it.FileID,
				ParentCID:  it.ParentCID,
				Name:       it.Name,
				Path:       it.Path,
				PickCode:   it.PickCode,
				SHA1:       it.SHA1,
				Size:       it.Size,
				IsDir:      it.IsDir,
				ModifyTime: it.ModifyTime,
			})
		}
		return out, nil
	}
	resolver := func(ctx context.Context, storageSlug, cloudPath string) (string, error) {
		if normalizeCloudStorageSlug(storageSlug) == "gdrive" {
			if cloudGDriveClient == nil {
				return "", fmt.Errorf("Google Drive 客户端未初始化")
			}
			item, err := cloudGDriveClient.GetItemStrict(ctx, cloudPath)
			if err != nil {
				return "", err
			}
			if item == nil {
				return "", fmt.Errorf("Google Drive 目录不存在: %s", cloudPath)
			}
			return item.FileID, nil
		}
		if normalizeCloudStorageSlug(storageSlug) == "guangya" {
			if cloudGuangyaClient == nil {
				return "", fmt.Errorf("光鸭云盘客户端未初始化")
			}
			item, err := cloudGuangyaClient.GetItemStrict(ctx, cloudPath)
			if err != nil {
				return "", err
			}
			if item == nil {
				return "", fmt.Errorf("光鸭云盘目录不存在: %s", cloudPath)
			}
			return item.FileID, nil
		}
		if normalizeCloudStorageSlug(storageSlug) == "u139" {
			if cloud139Client == nil {
				return "", fmt.Errorf("移动云盘客户端未初始化")
			}
			item, err := cloud139Client.GetItemStrict(ctx, cloudPath)
			if err != nil {
				return "", err
			}
			if item == nil {
				return "", fmt.Errorf("移动云盘目录不存在: %s", cloudPath)
			}
			return item.FileID, nil
		}
		if cloudClient == nil {
			return "", fmt.Errorf("115 客户端未初始化")
		}
		item, err := cloudClient.GetItemStrict(ctx, cloudPath)
		if err != nil {
			return "", err
		}
		if item == nil {
			return "", fmt.Errorf("云端目录不存在: %s", cloudPath)
		}
		return item.FileID, nil
	}
	cacheRec := func(ctx context.Context, storageSlug string, entry strm.CloudEntry) {
		if database == nil || entry.FileID == "" {
			return
		}
		_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug:  storageSlug,
			RemoteFileID: entry.FileID,
			ParentCID:    entry.ParentCID,
			PickCode:     entry.PickCode,
			CloudPath:    entry.Path,
			SHA1:         entry.SHA1,
			FileSize:     entry.Size,
			IsDir:        entry.IsDir,
			UpdatedAt:    time.Now(),
		})
	}
	var strmStore domain.StrmMetaStore
	if database != nil {
		strmStore = database
	}
	gen := strm.NewGenerator(writer, strmStore, lister, resolver, cacheRec, logger)
	gen.SetBatchCacheRecorder(func(ctx context.Context, storageSlug string, entries []strm.CloudEntry) {
		if database == nil || len(entries) == 0 {
			return
		}
		now := time.Now()
		recs := make([]db.CloudFileCacheRecord, 0, len(entries))
		for _, entry := range entries {
			if entry.FileID == "" {
				continue
			}
			recs = append(recs, db.CloudFileCacheRecord{
				StorageSlug:  storageSlug,
				RemoteFileID: entry.FileID,
				ParentCID:    entry.ParentCID,
				PickCode:     entry.PickCode,
				CloudPath:    entry.Path,
				SHA1:         entry.SHA1,
				FileSize:     entry.Size,
				IsDir:        entry.IsDir,
				UpdatedAt:    now,
			})
		}
		_ = database.UpsertCloudFileCacheBatch(ctx, recs)
	})
	// 目录树同步：支持 115 官方 export_dir 与光鸭 parentId="*" 并发全盘目录树导出（实现 domain.CloudTreeExporter）。
	gen.SetTreeLister(func(ctx context.Context, storageSlug, cid, cloudRoot string) ([]strm.CloudEntry, error) {
		normSlug := normalizeCloudStorageSlug(storageSlug)
		if normSlug == domain.CloudSlugGuangya {
			if cloudGuangyaClient == nil || !cloudGuangyaClient.HasAuth() {
				return nil, fmt.Errorf("光鸭云盘客户端未初始化或未授权")
			}
			items, err := cloudGuangyaClient.ExportCloudTree(ctx, cid, cloudRoot)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			cacheRecs := make([]db.CloudFileCacheRecord, 0, len(items))
			for _, it := range items {
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: it.ModifyTime,
				})
				if it.FileID != "" && it.Path != "" {
					cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
						StorageSlug:  domain.CloudSlugGuangya,
						RemoteFileID: it.FileID,
						ParentCID:    it.ParentID,
						CloudPath:    it.Path,
						IsDir:        it.IsDir,
						FileSize:     it.Size,
					})
				}
			}
			if database != nil && len(cacheRecs) > 0 {
				const batchChunk = 500
				for start := 0; start < len(cacheRecs); start += batchChunk {
					end := min(start+batchChunk, len(cacheRecs))
					_ = database.UpsertCloudFileCacheBatch(ctx, cacheRecs[start:end])
				}
			}
			if logger != nil {
				logger.InfoContext(ctx, fmt.Sprintf("光鸭云盘目录树导出完成：items=%d cloudRoot=%s", len(out), cloudRoot),
					"items", len(out), "cloud_root", cloudRoot)
			}
			return out, nil
		}
		if normSlug == domain.CloudSlugGDrive {
			if cloudGDriveClient == nil || !cloudGDriveClient.HasAuth() {
				return nil, fmt.Errorf("Google Drive 客户端未初始化或未授权")
			}
			items, err := cloudGDriveClient.ExportCloudTree(ctx, cid, cloudRoot)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			cacheRecs := make([]db.CloudFileCacheRecord, 0, len(items))
			for _, it := range items {
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					SHA1:       it.SHA1,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: it.ModifyTime,
				})
				if it.FileID != "" && it.Path != "" {
					cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
						StorageSlug:  domain.CloudSlugGDrive,
						RemoteFileID: it.FileID,
						ParentCID:    it.ParentID,
						CloudPath:    it.Path,
						SHA1:         it.SHA1,
						IsDir:        it.IsDir,
						FileSize:     it.Size,
					})
				}
			}
			if database != nil && len(cacheRecs) > 0 {
				const batchChunk = 500
				for start := 0; start < len(cacheRecs); start += batchChunk {
					end := min(start+batchChunk, len(cacheRecs))
					_ = database.UpsertCloudFileCacheBatch(ctx, cacheRecs[start:end])
				}
			}
			if logger != nil {
				logger.InfoContext(ctx, fmt.Sprintf("Google Drive 目录树导出完成：items=%d cloudRoot=%s", len(out), cloudRoot),
					"items", len(out), "cloud_root", cloudRoot)
			}
			return out, nil
		}
		if normSlug != domain.CloudSlug115 || cloudClient == nil {
			return nil, fmt.Errorf("目录树同步当前支持 115、光鸭云盘与 Google Drive")
		}
		paths, err := cloudClient.ExportDirTree(ctx, cid)
		if err != nil {
			return nil, err
		}
		if logger != nil {
			logger.InfoContext(ctx, fmt.Sprintf("115 export_dir 路径过滤开始：paths=%d cloudRoot=%s", len(paths), cloudRoot),
				"paths", len(paths), "cloud_root", cloudRoot)
		}
		type expCandidate struct {
			name string
			full string
		}
		candidates := make([]expCandidate, 0, len(paths))
		seen := make(map[string]struct{}, len(paths))
		unmatched := 0
		for _, raw := range paths {
			rel, matched := strm.ResolveExportDirTreeRelPath(raw, cloudRoot)
			if !matched {
				unmatched++
				continue
			}
			if rel == "" {
				continue
			}
			name := path.Base(rel)
			if name == "." || name == "/" || !strm.IsSupportedStrmVideoExt(name) {
				continue
			}
			full := path.Join(cloudRoot, rel)
			if _, dup := seen[full]; dup {
				continue
			}
			seen[full] = struct{}{}
			candidates = append(candidates, expCandidate{name: name, full: full})
		}
		cacheByPath := map[string]db.CloudFileCacheRecord{}
		if database != nil && len(candidates) > 0 {
			allPaths := make([]string, 0, len(candidates))
			for _, c := range candidates {
				allPaths = append(allPaths, c.full)
			}
			var cerr error
			cacheByPath, cerr = database.LookupCloudFileCacheFullByPath(ctx, "u115", allPaths)
			if cerr != nil {
				return nil, fmt.Errorf("115 export_dir 批量读取 cloud_file_cache 失败: %w", cerr)
			}
		}
		entries := make([]strm.CloudEntry, 0, len(candidates))
		missingByParent := make(map[string][]int)
		for _, c := range candidates {
			entry := strm.CloudEntry{Name: c.name, Path: c.full}
			if rec, ok := cacheByPath[c.full]; ok {
				entry.FileID = rec.RemoteFileID
				entry.ParentCID = rec.ParentCID
				entry.PickCode = rec.PickCode
				entry.SHA1 = rec.SHA1
				entry.Size = rec.FileSize
			}
			idx := len(entries)
			entries = append(entries, entry)
			if entry.FileID == "" || strings.TrimSpace(entry.PickCode) == "" {
				parent := path.Dir(c.full)
				if parent == "." || parent == "" {
					parent = "/"
				}
				missingByParent[parent] = append(missingByParent[parent], idx)
			}
		}
		// 115 export_dir 只返回路径，不带 file_id / pick_code：仅对本地缓存未命中的新增或缺少 pick_code 的条目，
		// 按父目录批量走 115 Cookie 列目录补全（每个新目录 1~2 次 Cookie 请求）并回写 cloud_file_cache；
		// 已命中缓存的条目零云端请求，避免退化成逐目录/逐文件全量 API 放大。
		enriched := 0
		var cacheUpdates []db.CloudFileCacheRecord
		if cloudClient != nil && len(missingByParent) > 0 {
			if !cloudClient.HasHealthyCookieChannel() {
				if logger != nil {
					logger.WarnContext(ctx, "115 export_dir 新增条目补全跳过：Cookie 通道不可用", "missing_parents", len(missingByParent))
				}
			} else {
				for parent, idxs := range missingByParent {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					items, lerr := cloudClient.ListDirByCookiePath(ctx, parent)
					if lerr != nil {
						if logger != nil {
							logger.WarnContext(ctx, fmt.Sprintf("115 export_dir 新增条目补全列目录失败: %s: %v", parent, lerr), "cloud_dir", parent, "error", lerr.Error())
						}
						// Cookie 通道不可用/登录失效/触发 115 风控时立即熔断，避免继续按父目录撞墙放大请求。
						if errors.Is(lerr, cloud115.ErrChannelUnavailable) || errors.Is(lerr, cloud115.ErrCookieAuthExpired) || errors.Is(lerr, cloud115.ErrCloudGuardTripped) {
							if logger != nil {
								logger.WarnContext(ctx, "115 export_dir 新增条目补全中止：Cookie 通道不可用或触发风控", "cloud_dir", parent, "error", lerr.Error())
							}
							break
						}
						continue
					}
					byName := make(map[string]cloud115.FileItem, len(items))
					for _, it := range items {
						if name := strings.TrimSpace(it.Name); name != "" {
							byName[name] = it
						}
					}
					for _, idx := range idxs {
						e := &entries[idx]
						it, ok := byName[strings.TrimSpace(e.Name)]
						if !ok || strings.TrimSpace(it.FileID) == "" || it.IsDir {
							continue
						}
						e.FileID = strings.TrimSpace(it.FileID)
						if strings.TrimSpace(it.ParentCID) != "" {
							e.ParentCID = strings.TrimSpace(it.ParentCID)
						}
						e.PickCode = strings.TrimSpace(it.PickCode)
						e.SHA1 = strings.TrimSpace(it.SHA1)
						e.Size = it.Size
						enriched++
						cacheUpdates = append(cacheUpdates, db.CloudFileCacheRecord{
							StorageSlug:  "u115",
							RemoteFileID: e.FileID,
							ParentCID:    e.ParentCID,
							PickCode:     e.PickCode,
							CloudPath:    e.Path,
							SHA1:         e.SHA1,
							FileSize:     e.Size,
							IsDir:        false,
							UpdatedAt:    time.Now(),
						})
					}
				}
				if database != nil && len(cacheUpdates) > 0 {
					for start := 0; start < len(cacheUpdates); start += 500 {
						end := min(start+500, len(cacheUpdates))
						_ = database.UpsertCloudFileCacheBatch(ctx, cacheUpdates[start:end])
					}
				}
			}
		}
		out := make([]strm.CloudEntry, 0, len(entries))
		missingFileID := 0
		for _, entry := range entries {
			if entry.FileID == "" {
				missingFileID++
				continue
			}
			out = append(out, entry)
		}
		if logger != nil {
			logger.InfoContext(ctx, fmt.Sprintf("115 export_dir 路径过滤完成：kept=%d/%d unmatched=%d missing_file_id=%d enriched=%d", len(out), len(paths), unmatched, missingFileID, enriched),
				"kept", len(out), "paths", len(paths), "unmatched", unmatched, "missing_file_id", missingFileID, "enriched", enriched)
		}
		if unmatched > 0 || missingFileID > 0 {
			if logger != nil {
				logger.WarnContext(ctx, "115 export_dir 路径过滤不完整，已返回已确认条目并禁止本轮 sync_clean 清理",
					"unmatched", unmatched, "missing_file_id", missingFileID)
			}
			return out, fmt.Errorf("115 export_dir 路径过滤不完整：%d 条路径未匹配导出根目录，%d 条缺少 FileID（已跳过并禁止本轮孤儿清理）", unmatched, missingFileID)
		}
		return out, nil
	})
	// 事前按通道能力选路：115 需健康 Cookie，光鸭需已授权；不满足时 incremental/overwrite/sync_clean 走原 ListDir，不进入目录树后事中失败。
	gen.SetTreeCapability(func(storageSlug string) bool {
		switch normalizeCloudStorageSlug(storageSlug) {
		case domain.CloudSlug115:
			return cloudClient != nil && cloudClient.HasHealthyCookieChannel()
		case domain.CloudSlugGuangya:
			return cloudGuangyaClient != nil && cloudGuangyaClient.HasAuth()
		default:
			return false
		}
	})
	return gen
}

// applyStrmRuntimeConfig 统一从数据库加载 U115StrmConfig + Directories(115) 映射并热应用到全链路组件。
func applyStrmRuntimeConfig(
	ctx context.Context,
	database *db.DB,
	defaultStrmRoot, defaultRedirectBaseURL, localRoot string,
	strmWriter *strm.Writer,
	strmAuditor *strm.Auditor,
	treeSync *cloud115.TreeSynchronizer,
	transferChain *chain.TransferChain,
) api.StrmRuntimeConfig {
	rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)

	cloudRoot := "/media"
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled && strings.TrimSpace(m.CloudDir) != "" {
			cloudRoot = m.CloudDir
			break
		}
	}
	proj := domain.PathProjector{
		LocalRoot: localRoot,
		CloudRoot: cloudRoot,
		StrmRoot:  rtCfg.StrmOutputDir,
	}
	if strmWriter != nil {
		strmWriter.UpdateConfig(proj, rtCfg.EffectiveRedirectURL, rtCfg.StrmURLTemplate)
	}
	if transferChain != nil {
		cur := transferChain.Projector()
		if localRoot != "" {
			cur.LocalRoot = localRoot
		}
		cur.CloudRoot = cloudRoot
		cur.StrmRoot = rtCfg.StrmOutputDir
		transferChain.SetProjector(cur)
	}
	if strmAuditor != nil {
		extraRoots := make([]string, 0, len(rtCfg.EffectiveMappings))
		for _, m := range rtCfg.EffectiveMappings {
			if m.Enabled && strings.TrimSpace(m.StrmDir) != "" {
				extraRoots = append(extraRoots, m.StrmDir)
			}
		}
		strmAuditor.UpdateConfig(proj, extraRoots, strm.DefaultLibraryPartitions)
		strmAuditor.SetDeleteFuseConfig(rtCfg.StrmDeleteFuse)
	}
	if treeSync != nil {
		var watchRoots []cloud115.WatchRoot
		seen := make(map[string]bool)
		for _, m := range rtCfg.EffectiveMappings {
			if !m.Enabled || !m.AutoSync || strings.TrimSpace(m.CloudDir) == "" {
				continue
			}
			if normalizeCloudStorageSlug(m.StorageSlug) != "u115" && strings.TrimSpace(m.StorageSlug) != "" {
				continue
			}
			key := strings.ToLower(m.CloudDir)
			if seen[key] {
				continue
			}
			seen[key] = true
			cid := ""
			cleanCloudDir := path.Clean("/" + strings.TrimSpace(m.CloudDir))
			if cleanCloudDir == "/" {
				cid = "0"
			} else if database != nil {
				// R4-04 Part A：cloud_file_cache 目录行以尾斜杠落盘（"/Media/"），兼容无尾斜杠与带尾斜杠双口径查询
				var rec *db.CloudFileCacheRecord
				var gerr error
				for _, cand := range []string{cleanCloudDir, cleanCloudDir + "/"} {
					if r, err := database.GetCloudFileCacheByPath(ctx, "u115", cand); err == nil && r != nil && r.IsDir {
						rec = r
						gerr = nil
						break
					} else if err != nil {
						gerr = err
					}
				}
				if gerr == nil && rec != nil && rec.IsDir {
					if fid := strings.TrimSpace(rec.RemoteFileID); fid != "" && fid != "0" {
						cid = fid
					}
				}
			}
			watchRoots = append(watchRoots, cloud115.WatchRoot{
				CID:       cid,
				CloudPath: m.CloudDir,
			})
		}
		// 合并通过防自循环校验的 115 目录监控来源路径，确保整文件夹转存到监控目录时 LifeEvent 自动展开子树，
		// 且未开启 STRM 自动同步时 OpenAPI 降级巡检也能覆盖监控来源目录。
		u115Plan := collectU115DirectoryMonitorScanPlan(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
		for _, monDir := range u115Plan.WatchRoots {
			cleanCloudDir := path.Clean("/" + strings.TrimSpace(monDir))
			if cleanCloudDir == "/" || cleanCloudDir == "." {
				continue
			}
			key := strings.ToLower(cleanCloudDir)
			if seen[key] {
				continue
			}
			seen[key] = true
			cid := ""
			if database != nil {
				for _, cand := range []string{cleanCloudDir, cleanCloudDir + "/"} {
					if r, err := database.GetCloudFileCacheByPath(ctx, "u115", cand); err == nil && r != nil && r.IsDir {
						if fid := strings.TrimSpace(r.RemoteFileID); fid != "" && fid != "0" {
							cid = fid
						}
						break
					}
				}
			}
			watchRoots = append(watchRoots, cloud115.WatchRoot{
				CID:       cid,
				CloudPath: cleanCloudDir,
			})
		}
		treeSync.SetWatchRoots(watchRoots)
	}
	return rtCfg
}

// bindCloudLifeEventToStrm 订阅 115 LifeEvent/OpenAPI 增量目录变更事件，实时驱动 STRM 增删改与伴生字幕跟随。
func bindCloudLifeEventToStrm(
	bus *eventbus.Bus,
	database *db.DB,
	defaultStrmRoot, defaultRedirectBaseURL string,
	strmWriter *strm.Writer,
	logger *slog.Logger,
) func() {
	if bus == nil || strmWriter == nil {
		return func() {}
	}
	return bus.Subscribe(domain.EventCloudLifeEvent, func(ctx context.Context, ev domain.Event) {
		if !api.IsCloudSuiteEnabled(ctx, database) {
			return
		}
		var ce cloud115.TreeChangeEvent
		switch x := ev.Payload.(type) {
		case cloud115.TreeChangeEvent:
			ce = x
		case *cloud115.TreeChangeEvent:
			if x == nil {
				return
			}
			ce = *x
		default:
			return
		}
		rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
		proj := strmWriter.Projector()

		if ce.IsDir {
			handleCloudDirLifeEvent(ctx, database, defaultStrmRoot, rtCfg, proj, strmWriter, ce, logger)
			return
		}

		// 跳过 BDMV 原盘内部流文件，防止对 BDMV/STREAM/*.m2ts 误建零碎 STRM
		isInsideBDMV := func(p string) bool {
			up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
			return strings.Contains(up, "/BDMV/")
		}

		// H20-R03-04：文件级 LifeEvent 严格按事件所属云盘 StorageSlug 过滤映射表，防止多云共用相同 cloud_dir 时跨盘误删/错写。
		eventSlug := normalizeCloudStorageSlug(firstNonEmptyStrLocal(ce.StorageSlug, "u115"))
		slugMappings := strm.FilterSyncMappingsByStorage(rtCfg.EffectiveMappings, eventSlug)

		switch ce.Kind {
		case cloud115.TreeChangeAdd:
			if ce.CloudPath == "" || isInsideBDMV(ce.CloudPath) || !strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) {
				return
			}
			if strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes) {
				return
			}
			targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, slugMappings, proj)
			if !ok || mapping == nil || !mapping.AutoSync {
				return
			}
			slug := firstNonEmptyStrLocal(eventSlug, mapping.StorageSlug, "u115")
			writeSource := "life_event"
			if database != nil {
				if existingRec, _ := database.GetStrmByPath(ctx, targetStrm); existingRec != nil && existingRec.Source == "organize" {
					writeSource = "organize"
				}
			}
			if _, err := strmWriter.WriteAtomic(ctx, strm.WriteInput{
				MediaRelPath:   mediaRel,
				TargetStrmPath: targetStrm,
				StorageSlug:    slug,
				RemoteFileID:   ce.RemoteFileID,
				PickCode:       ce.PickCode,
				CloudPath:      ce.CloudPath,
				FileSize:       ce.FileSize,
				SHA1:           ce.SHA1,
				Source:         writeSource,
				CloudUploaded:  true,
			}); err != nil && logger != nil {
				logger.WarnContext(ctx, "LifeEvent 增量生成 STRM 失败", "cloud_path", ce.CloudPath, "error", err.Error())
				return
			}
			if database != nil {
				mk := strm.MediaKeyForRecord(&domain.StrmRecord{
					StorageSlug: slug, PickCode: ce.PickCode, RemoteFileID: ce.RemoteFileID,
					CloudPath: ce.CloudPath, MediaRelPath: mediaRel.String(),
				})
				existingByKey, _ := database.GetStrmMediaInfo(ctx, slug, mk)
				existingByRel, _ := database.GetStrmMediaInfoByStorageAndRelPath(ctx, slug, mediaRel.String())
				alreadyReady := (existingByKey != nil && existingByKey.ProbeStatus == "ready") ||
					(existingByRel != nil && existingByRel.ProbeStatus == "ready" && (ce.PickCode == "" || existingByRel.PickCode == "" || existingByRel.PickCode == ce.PickCode))
				if !alreadyReady {
					_ = database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
						StorageSlug:  slug,
						MediaKey:     mk,
						MediaRelPath: mediaRel.String(),
						PickCode:     ce.PickCode,
						FileSize:     ce.FileSize,
						ProbedSource: "cloud_head",
						ProbeStatus:  "pending",
						UpdatedAt:    time.Now(),
					})
				}
			}

		case cloud115.TreeChangeRename, cloud115.TreeChangeMove:
			slug := eventSlug
			oldStrmPath := ""
			var extraOldPaths []string
			if ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, slugMappings, proj); ok {
					oldStrmPath = p
				}
			}
			if oldStrmPath == "" && database != nil && ce.PickCode != "" {
				if oldRec, _ := database.GetStrmByPickCode(ctx, slug, ce.PickCode); oldRec != nil {
					oldStrmPath = oldRec.StrmPath
				}
			}
			if database != nil && ce.RemoteFileID != "" {
				if oldRecs, lerr := database.ListStrmsByRemoteFileID(ctx, slug, ce.RemoteFileID); lerr == nil && len(oldRecs) > 0 {
					for _, rec := range oldRecs {
						if strings.TrimSpace(rec.ShareCode) != "" || strings.TrimSpace(rec.StrmPath) == "" {
							continue
						}
						if oldStrmPath == "" {
							oldStrmPath = rec.StrmPath
						} else if rec.StrmPath != oldStrmPath {
							extraOldPaths = append(extraOldPaths, rec.StrmPath)
						}
					}
				}
			}
			newValid := ce.CloudPath != "" && !isInsideBDMV(ce.CloudPath) &&
				strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) &&
				!strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes)
			if newValid {
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, slugMappings, proj); ok && mapping != nil && mapping.AutoSync {
					in := strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(eventSlug, mapping.StorageSlug, "u115"),
						RemoteFileID:   ce.RemoteFileID,
						PickCode:       ce.PickCode,
						CloudPath:      ce.CloudPath,
						FileSize:       ce.FileSize,
						SHA1:           ce.SHA1,
						Source:         "life_event",
						CloudUploaded:  true,
					}
					if oldStrmPath != "" {
						_, _ = strmWriter.MoveOrRenameStrm(ctx, oldStrmPath, in, rtCfg.StrmFollowSubtitles)
					} else {
						_, _ = strmWriter.WriteAtomic(ctx, in)
					}
					for _, ep := range extraOldPaths {
						if ep != targetStrm {
							_ = strmWriter.SafeDeleteStrm(ctx, ep)
						}
					}
					return
				}
			}
			// 移出了监控目录或移入中转目录：安全清理旧 .strm（含同 remote_file_id 全部旧路径）
			if oldStrmPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, oldStrmPath)
			}
			for _, ep := range extraOldPaths {
				_ = strmWriter.SafeDeleteStrm(ctx, ep)
			}

		case cloud115.TreeChangeDelete:
			slug := eventSlug
			delPath := ""
			if ce.CloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.CloudPath, slugMappings, proj); ok {
					delPath = p
				}
			}
			if delPath == "" && ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, slugMappings, proj); ok {
					delPath = p
				}
			}
			// 防御性校验：若映射出的 delPath 在 DB 中归属另一云盘存储，严禁跨盘误删
			if delPath != "" && database != nil {
				if existingRec, _ := database.GetStrmByPath(ctx, delPath); existingRec != nil {
					if recSlug := normalizeCloudStorageSlug(existingRec.StorageSlug); recSlug != "" && recSlug != slug {
						delPath = ""
					}
				}
			}
			if delPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, delPath)
			} else if database != nil && ce.RemoteFileID != "" {
				// 缓存缺失导致事件未携带可映射路径时，按 (storage_slug, remote_file_id) 兜底清理对应旧 .strm 与索引记录
				wantEventPath := normalizeAuditCloudPath(firstNonEmptyStrLocal(ce.CloudPath, ce.OldCloudPath))
				if recs, lerr := database.ListStrmsByRemoteFileID(ctx, slug, ce.RemoteFileID); lerr == nil {
					for _, rec := range recs {
						if strings.TrimSpace(rec.ShareCode) != "" || strings.TrimSpace(rec.StrmPath) == "" {
							continue
						}
						if wantEventPath != "" && normalizeAuditCloudPath(rec.CloudPath) != wantEventPath {
							continue
						}
						_ = strmWriter.SafeDeleteStrm(ctx, rec.StrmPath)
					}
				}
			}
		}
	})
}

func cleanLifeEventCloudDirPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if s == "" || s == "/" || s == "." {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = path.Clean(s)
	if s == "/" || s == "." {
		return ""
	}
	return s
}

func collectLifeEventStrmRoots(defaultStrmRoot string, rtCfg api.StrmRuntimeConfig, proj domain.PathProjector) (baseRoots []string, protectedRoots []string) {
	seenBase := make(map[string]struct{}, 6)
	addBase := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seenBase[key]; dup {
			return
		}
		seenBase[key] = struct{}{}
		baseRoots = append(baseRoots, clean)
	}
	addBase(defaultStrmRoot)
	addBase(proj.StrmRoot)
	addBase(rtCfg.StrmOutputDir)
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled {
			addBase(m.StrmDir)
		}
	}
	if len(baseRoots) == 0 {
		return nil, nil
	}

	seenProt := make(map[string]struct{}, len(baseRoots)*8)
	addProt := func(p string) {
		clean := filepath.Clean(p)
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seenProt[key]; dup {
			return
		}
		seenProt[key] = struct{}{}
		protectedRoots = append(protectedRoots, clean)
	}
	typeDirs := []string{"电影", "电视剧", "动漫", "纪录片", "综艺", "儿童", "其他", "Movies", "Movie", "TV", "Shows", "Series", "Anime"}
	for _, r := range baseRoots {
		addProt(r)
		for _, td := range typeDirs {
			addProt(filepath.Join(r, td))
		}
		for _, part := range strm.DefaultLibraryPartitions {
			addProt(filepath.Join(r, filepath.FromSlash(part)))
		}
	}
	return baseRoots, protectedRoots
}

func mapCloudDirPrefixToLocalStrmDir(cloudDir string, mappings []strm.SyncMapping, proj domain.PathProjector) string {
	cleanDir := cleanLifeEventCloudDirPath(cloudDir)
	if cleanDir == "" {
		return ""
	}
	bestLen := -1
	var bestStrmDir string
	for _, m := range mappings {
		if !m.Enabled {
			continue
		}
		cDir := cleanLifeEventCloudDirPath(m.CloudDir)
		sDir := strings.TrimSpace(m.StrmDir)
		if cDir == "" || sDir == "" {
			continue
		}
		if cleanDir == cDir {
			return ""
		}
		if strings.HasPrefix(cleanDir, cDir+"/") && len(cDir) > bestLen {
			rel := strings.TrimPrefix(cleanDir, cDir+"/")
			if rel != "" && !domain.HasDotDotSegment(rel) {
				bestLen = len(cDir)
				bestStrmDir = filepath.Join(filepath.Clean(sDir), filepath.FromSlash(rel))
			}
		}
	}
	if bestStrmDir != "" {
		return bestStrmDir
	}
	if cRoot := cleanLifeEventCloudDirPath(proj.CloudRoot); cRoot != "" && strings.TrimSpace(proj.StrmRoot) != "" {
		if strings.HasPrefix(cleanDir, cRoot+"/") {
			rel := strings.TrimPrefix(cleanDir, cRoot+"/")
			if rel != "" && !domain.HasDotDotSegment(rel) {
				return filepath.Join(filepath.Clean(proj.StrmRoot), filepath.FromSlash(rel))
			}
		}
	}
	return ""
}

// handleCloudDirLifeEvent 处理 115 LifeEvent 目录级删除/改名/移动事件：
// - 删除：查出目录子树下全部 strm_record，安全删除失效 .strm、严格同 stem 伴生与空父目录，并清理子树缓存；
// - 改名/移动：同步子树 cloud_file_cache 路径前缀并迁移/重建有效 .strm（移出监控目录则安全清理失效 .strm），严守 StrmRoot 边界。
func handleCloudDirLifeEvent(
	ctx context.Context,
	database *db.DB,
	defaultStrmRoot string,
	rtCfg api.StrmRuntimeConfig,
	proj domain.PathProjector,
	strmWriter *strm.Writer,
	ce cloud115.TreeChangeEvent,
	logger *slog.Logger,
) {
	if database == nil || strmWriter == nil {
		return
	}
	slug := normalizeCloudStorageSlug(firstNonEmptyStrLocal(ce.StorageSlug, "u115"))
	slugMappings := make([]strm.SyncMapping, 0, len(rtCfg.EffectiveMappings))
	for _, m := range rtCfg.EffectiveMappings {
		ms := normalizeCloudStorageSlug(m.StorageSlug)
		if ms == "" && slug == "u115" {
			ms = "u115"
		}
		if ms == slug {
			slugMappings = append(slugMappings, m)
		}
	}
	baseRoots, protectedRoots := collectLifeEventStrmRoots(defaultStrmRoot, rtCfg, proj)
	isInsideBDMV := func(p string) bool {
		up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
		return strings.Contains(up, "/BDMV/")
	}

	cleanupDirs := func(dirs map[string]struct{}) {
		if len(dirs) == 0 || len(protectedRoots) == 0 {
			return
		}
		ordered := make([]string, 0, len(dirs))
		for d := range dirs {
			ordered = append(ordered, d)
		}
		sort.Slice(ordered, func(i, j int) bool {
			return len(ordered[i]) > len(ordered[j])
		})
		for _, d := range ordered {
			chain.CleanupOrphanLibraryParents(d, protectedRoots)
		}
	}

	listCachedSubtreeFiles := func(dirCID, dirPath string) []db.CloudFileCacheRecord {
		startCID := strings.TrimSpace(dirCID)
		if startCID == "" && dirPath != "" {
			for _, cand := range []string{dirPath, dirPath + "/"} {
				if r, err := database.GetCloudFileCacheByPath(ctx, slug, cand); err == nil && r != nil && r.IsDir {
					startCID = strings.TrimSpace(r.RemoteFileID)
					break
				}
			}
		}
		if startCID == "" {
			return nil
		}
		queue := []string{startCID}
		visited := map[string]bool{startCID: true}
		var files []db.CloudFileCacheRecord
		const maxScanNodes = 4000
		for len(queue) > 0 && len(files) < maxScanNodes {
			cur := queue[0]
			queue = queue[1:]
			children, err := database.ListCloudFileCacheChildren(ctx, slug, cur)
			if err != nil {
				continue
			}
			for _, ch := range children {
				if ch.IsDir {
					if cid := strings.TrimSpace(ch.RemoteFileID); cid != "" && !visited[cid] {
						visited[cid] = true
						queue = append(queue, cid)
					}
					continue
				}
				files = append(files, ch)
			}
		}
		return files
	}

	switch ce.Kind {
	case cloud115.TreeChangeAdd:
		// STRM-04：目录级新增事件（如分享转存/复制文件夹）若缓存子树已存在视频节点但未逐一触发文件事件，补建缺失 STRM
		newDir := cleanLifeEventCloudDirPath(ce.CloudPath)
		if newDir == "" || isInsideBDMV(newDir) || strm.IsStagingCloudPath(newDir, rtCfg.StagingPrefixes) {
			return
		}
		if subNodes := listCachedSubtreeFiles(ce.RemoteFileID, newDir); len(subNodes) > 0 {
			created := 0
			for _, node := range subNodes {
				if node.IsDir {
					continue
				}
				cp := cleanLifeEventCloudDirPath(node.CloudPath)
				if cp == "" || isInsideBDMV(cp) || !strm.IsSupportedStrmVideoExt(path.Base(cp)) || strm.IsStagingCloudPath(cp, rtCfg.StagingPrefixes) {
					continue
				}
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(cp, slugMappings, proj); ok && mapping != nil && mapping.AutoSync {
					if existing, _ := database.GetStrmByPath(ctx, targetStrm); existing != nil && existing.PickCode == node.PickCode && existing.RemoteFileID == node.RemoteFileID {
						continue
					}
					if _, werr := strmWriter.WriteAtomic(ctx, strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(mapping.StorageSlug, slug),
						RemoteFileID:   node.RemoteFileID,
						PickCode:       node.PickCode,
						CloudPath:      cp,
						FileSize:       node.FileSize,
						SHA1:           node.SHA1,
						Source:         "life_event",
						CloudUploaded:  true,
					}); werr == nil {
						created++
					}
				}
			}
			if logger != nil && created > 0 {
				logger.InfoContext(ctx, "LifeEvent 目录新增已联动补建 STRM", "cloud_dir", newDir, "created", created)
			}
		}

	case cloud115.TreeChangeDelete:
		delDir := cleanLifeEventCloudDirPath(firstNonEmptyStrLocal(ce.OldCloudPath, ce.CloudPath))
		if delDir == "" {
			return
		}
		records, err := database.ListStrmByCloudPathPrefix(ctx, slug, delDir)
		if err != nil && logger != nil {
			logger.WarnContext(ctx, "LifeEvent 目录删除查询关联 STRM 失败", "cloud_dir", delDir, "error", err.Error())
		}
		byPath := make(map[string]domain.StrmRecord, len(records))
		recordBelongsToEventSlug := func(rec domain.StrmRecord) bool {
			recSlug := normalizeCloudStorageSlug(rec.StorageSlug)
			if recSlug == "" {
				recSlug = "u115"
			}
			return recSlug == slug
		}
		for _, rec := range records {
			if !recordBelongsToEventSlug(rec) {
				continue
			}
			if p := strings.TrimSpace(rec.StrmPath); p != "" {
				byPath[filepath.Clean(p)] = rec
			}
		}
		if mappedLocalDir := mapCloudDirPrefixToLocalStrmDir(delDir, slugMappings, proj); mappedLocalDir != "" {
			if localRecs, lerr := database.ListStrmByPathPrefix(ctx, mappedLocalDir); lerr == nil {
				for _, rec := range localRecs {
					// GY-30 防御性多云隔离：按本地目录前缀收集待删记录时严格过滤 StorageSlug == slug，
					// 绝不在共享/重叠本地 StrmDir 下跨云误删他云 .strm、伴生字幕/NFO 与 DB 索引记录。
					if !recordBelongsToEventSlug(rec) {
						continue
					}
					if p := strings.TrimSpace(rec.StrmPath); p != "" {
						cleanP := filepath.Clean(p)
						if _, exists := byPath[cleanP]; !exists {
							byPath[cleanP] = rec
						}
					}
				}
			}
		}
		// 幂等兜底清理目录子树缓存
		_ = database.DeleteCloudFileCacheSubtree(ctx, slug, delDir)

		orderedStrms := make([]string, 0, len(byPath))
		for cleanStrm := range byPath {
			orderedStrms = append(orderedStrms, cleanStrm)
		}
		sort.Strings(orderedStrms)

		parentDirs := make(map[string]struct{}, len(orderedStrms))
		deletedCount := 0
		for _, cleanStrm := range orderedStrms {
			if !recordBelongsToEventSlug(byPath[cleanStrm]) {
				continue
			}
			if derr := strmWriter.SafeDeleteStrm(ctx, cleanStrm); derr != nil {
				if logger != nil {
					logger.WarnContext(ctx, "LifeEvent 目录删除清理单条 STRM 失败",
						"cloud_dir", delDir, "strm_path", cleanStrm, "error", derr.Error())
				}
				continue
			}
			deletedCount++
			cleanupStrmSidecarsInRoots(cleanStrm, baseRoots, true)
			parentDirs[filepath.Dir(cleanStrm)] = struct{}{}
		}
		cleanupDirs(parentDirs)
		if logger != nil && deletedCount > 0 {
			logger.InfoContext(ctx, "LifeEvent 目录删除已联动清理失效 STRM 与伴生",
				"cloud_dir", delDir, "deleted_strm_count", deletedCount)
		}

	case cloud115.TreeChangeRename, cloud115.TreeChangeMove:
		oldDir := cleanLifeEventCloudDirPath(ce.OldCloudPath)
		newDir := cleanLifeEventCloudDirPath(ce.CloudPath)
		if oldDir == "" || oldDir == newDir {
			return
		}
		if newDir != "" {
			_ = database.RenameCloudFileCachePathPrefix(ctx, slug, oldDir, newDir)
		} else {
			_ = database.DeleteCloudFileCacheSubtree(ctx, slug, oldDir)
		}
		records, err := database.ListStrmByCloudPathPrefix(ctx, slug, oldDir)
		if err != nil {
			if logger != nil {
				logger.WarnContext(ctx, "LifeEvent 目录变更查询关联 STRM 失败",
					"old_dir", oldDir, "new_dir", newDir, "error", err.Error())
			}
			return
		}
		if len(records) == 0 {
			// STRM-04：目录从非监控区域（如 /云下载）移入监控目录时，旧路径无 strm_record，检查新目录缓存子树补建缺失 STRM
			if newDir != "" && !isInsideBDMV(newDir) && !strm.IsStagingCloudPath(newDir, rtCfg.StagingPrefixes) {
				if subNodes := listCachedSubtreeFiles(ce.RemoteFileID, newDir); len(subNodes) > 0 {
					created := 0
					for _, node := range subNodes {
						if node.IsDir {
							continue
						}
						cp := cleanLifeEventCloudDirPath(node.CloudPath)
						if cp == "" || isInsideBDMV(cp) || !strm.IsSupportedStrmVideoExt(path.Base(cp)) || strm.IsStagingCloudPath(cp, rtCfg.StagingPrefixes) {
							continue
						}
						if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(cp, slugMappings, proj); ok && mapping != nil && mapping.AutoSync {
							if existing, _ := database.GetStrmByPath(ctx, targetStrm); existing != nil && existing.PickCode == node.PickCode && existing.RemoteFileID == node.RemoteFileID {
								continue
							}
							if _, werr := strmWriter.WriteAtomic(ctx, strm.WriteInput{
								MediaRelPath:   mediaRel,
								TargetStrmPath: targetStrm,
								StorageSlug:    firstNonEmptyStrLocal(mapping.StorageSlug, slug),
								RemoteFileID:   node.RemoteFileID,
								PickCode:       node.PickCode,
								CloudPath:      cp,
								FileSize:       node.FileSize,
								SHA1:           node.SHA1,
								Source:         "life_event",
								CloudUploaded:  true,
							}); werr == nil {
								created++
							}
						}
					}
					if logger != nil && created > 0 {
						logger.InfoContext(ctx, "LifeEvent 目录迁入监控范围已补建 STRM",
							"old_dir", oldDir, "new_dir", newDir, "created", created)
					}
				}
			}
			return
		}

		parentDirs := make(map[string]struct{})
		movedCount := 0
		deletedCount := 0
		for _, rec := range records {
			oldStrm := filepath.Clean(strings.TrimSpace(rec.StrmPath))
			if oldStrm == "" || oldStrm == "." {
				continue
			}
			recCloud := cleanLifeEventCloudDirPath(rec.CloudPath)
			newCloud := ""
			if newDir != "" && recCloud != "" {
				if recCloud == oldDir {
					newCloud = newDir
				} else if strings.HasPrefix(recCloud, oldDir+"/") {
					newCloud = newDir + strings.TrimPrefix(recCloud, oldDir)
				}
			}

			newValid := newCloud != "" && !isInsideBDMV(newCloud) &&
				strm.IsSupportedStrmVideoExt(path.Base(newCloud)) &&
				!strm.IsStagingCloudPath(newCloud, rtCfg.StagingPrefixes)
			if newValid {
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(newCloud, slugMappings, proj); ok && mapping != nil && mapping.AutoSync {
					in := strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(rec.StorageSlug, mapping.StorageSlug, slug),
						RemoteFileID:   rec.RemoteFileID,
						PickCode:       rec.PickCode,
						CloudPath:      newCloud,
						FileSize:       rec.FileSize,
						SHA1:           rec.SHA1,
						Source:         firstNonEmptyStrLocal(rec.Source, "life_event"),
						TransferID:     rec.TransferID,
						CloudUploaded:  true,
					}
					if _, merr := strmWriter.MoveOrRenameStrm(ctx, oldStrm, in, rtCfg.StrmFollowSubtitles); merr != nil {
						if logger != nil {
							logger.WarnContext(ctx, "LifeEvent 目录变更迁移单条 STRM 失败",
								"old_strm", oldStrm, "new_strm", targetStrm, "error", merr.Error())
						}
						continue
					}
					movedCount++
					if filepath.Dir(oldStrm) != filepath.Dir(filepath.Clean(targetStrm)) {
						parentDirs[filepath.Dir(oldStrm)] = struct{}{}
					}
					continue
				}
			}

			// 移出了监控目录或移入中转目录：安全清理旧 .strm 与严格同 stem 伴生
			if derr := strmWriter.SafeDeleteStrm(ctx, oldStrm); derr != nil {
				if logger != nil {
					logger.WarnContext(ctx, "LifeEvent 目录移出监控范围清理旧 STRM 失败",
						"old_strm", oldStrm, "new_cloud", newCloud, "error", derr.Error())
				}
				continue
			}
			deletedCount++
			cleanupStrmSidecarsInRoots(oldStrm, baseRoots, true)
			parentDirs[filepath.Dir(oldStrm)] = struct{}{}
		}
		cleanupDirs(parentDirs)
		if logger != nil && (movedCount > 0 || deletedCount > 0) {
			logger.InfoContext(ctx, "LifeEvent 目录变更已联动同步 STRM",
				"old_dir", oldDir, "new_dir", newDir, "moved", movedCount, "deleted", deletedCount)
		}
	}
}

// runPendingMediaInfoBackfill 在对应云盘健康可用时按批次对 pending 状态的 STRM 执行 P2 低优云端 4MB 头探测补全（同时支持 115 / 移动云盘 / 光鸭云盘）。
func runPendingMediaInfoBackfill(
	ctx context.Context,
	database *db.DB,
	prober *strm.MediaInfoProber,
	cloudClient *cloud115.Client,
	cloud139Client *cloud139.Client,
	maxBatch int,
	logger *slog.Logger,
	extraClouds ...any,
) (probed int, failed int) {
	if database == nil || prober == nil {
		return 0, 0
	}
	cloudGuangyaClient, cloudGDriveClient := extractExtraCloudClients(extraClouds)
	has115 := cloudClient != nil && (cloudClient.HasOpenAPIChannel() || cloudClient.HasCookieChannel())
	has139 := cloud139Client != nil && cloud139Client.HasAuth()
	hasGuangya := cloudGuangyaClient != nil && cloudGuangyaClient.HasAuth()
	hasGDrive := cloudGDriveClient != nil && cloudGDriveClient.HasAuth()

	availableSlugs := make([]string, 0, 20)
	if has115 && !cloudClient.GuardState(ctx, "u115").Tripped {
		availableSlugs = append(availableSlugs, "u115", "115")
	}
	if has139 && !cloud139Client.GuardState(ctx, "u139").Tripped {
		availableSlugs = append(availableSlugs, "u139", "139", "139yun", "cloud139", "mobile139")
	}
	if hasGuangya && !cloudGuangyaClient.GuardState(ctx, "guangya").Tripped {
		availableSlugs = append(availableSlugs, "guangya", "guangyapan", "uguangya", "gyp", "gy")
	}
	if hasGDrive && !cloudGDriveClient.GuardState(ctx, "gdrive").Tripped {
		availableSlugs = append(availableSlugs, "gdrive", "googledrive", "google_drive", "google-drive", "gd")
	}
	if len(availableSlugs) == 0 {
		return 0, 0
	}

	pending, err := database.ListPendingMediaInfoStrmsForStorages(ctx, availableSlugs, maxBatch)
	if err != nil || len(pending) == 0 {
		return 0, 0
	}

	// 按云盘分池并发探测：115 保持单并发严格护风控，移动云盘(139)/光鸭/Google Drive 各启用最多 4 并发满速补全，四云互不阻塞
	bySlug := make(map[string][]domain.StrmRecord, 4)
	for i := range pending {
		rec := pending[i]
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "" {
			slug = domain.CloudSlug115
		}
		bySlug[slug] = append(bySlug[slug], rec)
	}

	var (
		probedCnt atomic.Int64
		failedCnt atomic.Int64
		poolWG    sync.WaitGroup
	)
	for slug, recs := range bySlug {
		if len(recs) == 0 {
			continue
		}
		workers := 4
		if slug == domain.CloudSlug115 {
			workers = 1
		}
		if workers > len(recs) {
			workers = len(recs)
		}
		poolWG.Add(1)
		go func(s string, list []domain.StrmRecord, conc int) {
			defer poolWG.Done()
			jobs := make(chan domain.StrmRecord, len(list))
			for _, item := range list {
				jobs <- item
			}
			close(jobs)

			var wg sync.WaitGroup
			for w := 0; w < conc; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for rec := range jobs {
						if ctx.Err() != nil {
							return
						}
						switch s {
						case domain.CloudSlug139:
							if !has139 || cloud139Client.GuardState(ctx, domain.CloudSlug139).Tripped {
								return
							}
						case domain.CloudSlugGuangya:
							if !hasGuangya || cloudGuangyaClient.GuardState(ctx, domain.CloudSlugGuangya).Tripped {
								return
							}
						case domain.CloudSlugGDrive:
							if !hasGDrive || cloudGDriveClient.GuardState(ctx, domain.CloudSlugGDrive).Tripped {
								return
							}
						default:
							if !has115 || cloudClient.GuardState(ctx, domain.CloudSlug115).Tripped {
								return
							}
						}
						if _, perr := prober.BackfillCloudMediaInfo(ctx, &rec); perr != nil {
							failedCnt.Add(1)
							continue
						}
						probedCnt.Add(1)
					}
				}()
			}
			wg.Wait()
		}(slug, recs, workers)
	}
	poolWG.Wait()
	probed = int(probedCnt.Load())
	failed = int(failedCnt.Load())
	if (probed > 0 || failed > 0) && logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("P2 云端 MediaInfo 分池并发补全完成：成功 %d 条 / 失败 %d 条", probed, failed),
			"probed", probed, "failed", failed)
	}
	return probed, failed
}

func firstNonEmptyStrLocal(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
