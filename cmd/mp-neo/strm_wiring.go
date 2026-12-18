package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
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

func detectPreferredLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			return v4.String()
		}
	}
	return ""
}

// newCloudExistenceChecker 构造真实多云端存在性校验与 pick_code 自愈回调（支持 115 与移动云盘 u139）：
// - cacheFirst=true（审计巡检场景）：优先查本地 cloud_file_cache 零 API 消耗，缓存缺失时再低优核验对应云盘；
// - cacheFirst=false（播放自愈场景）：直接请求对应云盘获取最新状态。
func newCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, cacheFirst bool) strm.CloudExistenceChecker {
	return func(ctx context.Context, rec *domain.StrmRecord) (bool, string, error) {
		if rec == nil {
			return false, "", nil
		}
		// 分享直挂条目无自有网盘目录节点，保持存在避免误删
		if rec.ShareCode != "" {
			return true, rec.PickCode, nil
		}
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		if cacheFirst && database != nil {
			if rec.RemoteFileID != "" {
				if cached, err := database.GetCloudFileCacheByID(ctx, slug, rec.RemoteFileID); err == nil && cached != nil {
					return true, cached.PickCode, nil
				}
			}
			if rec.CloudPath != "" {
				if cached, err := database.GetCloudFileCacheByPath(ctx, slug, rec.CloudPath); err == nil && cached != nil {
					return true, cached.PickCode, nil
				}
			}
		}

		// 移动云盘 u139 存在性核验
		if slug == "u139" {
			if cloud139Client == nil || !cloud139Client.HasAuth() {
				return true, rec.PickCode, nil
			}
			if rec.CloudPath != "" {
				item, err := cloud139Client.GetItemStrict(ctx, rec.CloudPath)
				if err != nil {
					if err == cloud139.ErrNotFound {
						return false, "", nil
					}
					return true, rec.PickCode, err
				}
				return item != nil, "", nil
			}
			return true, "", nil
		}

		if cloudClient == nil || (!cloudClient.HasOpenAPIChannel() && !cloudClient.HasCookieChannel()) {
			return true, rec.PickCode, nil
		}
		if cloudClient.GuardState(ctx, slug).Tripped {
			return true, rec.PickCode, nil
		}
		if rec.RemoteFileID != "" {
			if item, err := cloudClient.GetInfoByID(ctx, domain.QoSP2Backfill, rec.RemoteFileID); err == nil && item != nil {
				return true, item.PickCode, nil
			}
		}
		if rec.CloudPath != "" {
			item, err := cloudClient.GetItemStrict(ctx, rec.CloudPath)
			if err != nil {
				if err == cloud115.ErrNotFound {
					return false, "", nil
				}
				return true, rec.PickCode, err
			}
			if item != nil {
				return true, item.PickCode, nil
			}
			return false, "", nil
		}
		return true, rec.PickCode, nil
	}
}

// newBatchCloudExistenceChecker 为全盘 STRM 审计构建按批次查询 cloud_file_cache 的云端存在性校验器：
// 仅按当前批次（<=500 条）涉及的存储与 remote_file_id / cloud_path 分批查库，巡检完该批即释放，避免全量加载十万级大 map。
func newBatchCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client) strm.CloudBatchExistenceChecker {
	fallback := newCloudExistenceChecker(database, cloudClient, cloud139Client, true)
	return func(ctx context.Context, entries []domain.StrmAuditEntry) ([]strm.CloudBatchCheckResult, error) {
		results := make([]strm.CloudBatchCheckResult, len(entries))
		if len(entries) == 0 {
			return results, nil
		}
		if database == nil {
			for i, entry := range entries {
				exists, pc, err := fallback(ctx, &domain.StrmRecord{
					StrmPath:     entry.StrmPath,
					StorageSlug:  entry.StorageSlug,
					RemoteFileID: entry.RemoteFileID,
					PickCode:     entry.PickCode,
					ShareCode:    entry.ShareCode,
					CloudPath:    entry.CloudPath,
				})
				results[i] = strm.CloudBatchCheckResult{Exists: exists, NewPickCode: pc, Err: err}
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
			byID   map[string]string
			byPath map[string]string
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
			if entry.RemoteFileID != "" {
				if pc, ok := lk.byID[entry.RemoteFileID]; ok {
					results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: pc}
					continue
				}
			}
			if entry.CloudPath != "" {
				if pc, ok := lk.byPath[entry.CloudPath]; ok {
					results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: pc}
					continue
				}
			}
			// 批次缓存未命中时回退云端实时校验（仅占极少比例死链/漂移条目）
			exists, pc, err := fallback(ctx, &domain.StrmRecord{
				StrmPath:     entry.StrmPath,
				StorageSlug:  slug,
				RemoteFileID: entry.RemoteFileID,
				PickCode:     entry.PickCode,
				ShareCode:    entry.ShareCode,
				CloudPath:    entry.CloudPath,
			})
			results[i] = strm.CloudBatchCheckResult{Exists: exists, NewPickCode: pc, Err: err}
		}
		return results, nil
	}
}

func newStrmGenerator(writer *strm.Writer, database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, logger *slog.Logger) *strm.Generator {
	lister := func(ctx context.Context, storageSlug, cid, cloudPath string) ([]strm.CloudEntry, error) {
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
			watchRoots = append(watchRoots, cloud115.WatchRoot{
				CloudPath: m.CloudDir,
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
		if ce.IsDir {
			return
		}
		rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
		proj := strmWriter.Projector()

		// 跳过 BDMV 原盘内部流文件，防止对 BDMV/STREAM/*.m2ts 误建零碎 STRM
		isInsideBDMV := func(p string) bool {
			up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
			return strings.Contains(up, "/BDMV/")
		}

		switch ce.Kind {
		case cloud115.TreeChangeAdd:
			if ce.CloudPath == "" || isInsideBDMV(ce.CloudPath) || !strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) {
				return
			}
			if strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes) {
				return
			}
			targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj)
			if !ok || mapping == nil || !mapping.AutoSync {
				return
			}
			slug := firstNonEmptyStrLocal(ce.StorageSlug, mapping.StorageSlug, "u115")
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
					(existingByRel != nil && existingByRel.ProbeStatus == "ready")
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
			oldStrmPath := ""
			if ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, rtCfg.EffectiveMappings, proj); ok {
					oldStrmPath = p
				}
			}
			if oldStrmPath == "" && database != nil && ce.PickCode != "" {
				if oldRec, _ := database.GetStrmByPickCode(ctx, firstNonEmptyStrLocal(ce.StorageSlug, "u115"), ce.PickCode); oldRec != nil {
					oldStrmPath = oldRec.StrmPath
				}
			}
			newValid := ce.CloudPath != "" && !isInsideBDMV(ce.CloudPath) &&
				strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) &&
				!strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes)
			if newValid {
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj); ok && mapping != nil && mapping.AutoSync {
					in := strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(ce.StorageSlug, mapping.StorageSlug, "u115"),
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
					return
				}
			}
			// 移出了监控目录或移入中转目录：安全清理旧 .strm
			if oldStrmPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, oldStrmPath)
			}

		case cloud115.TreeChangeDelete:
			delPath := ""
			if ce.CloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj); ok {
					delPath = p
				}
			}
			if delPath == "" && ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, rtCfg.EffectiveMappings, proj); ok {
					delPath = p
				}
			}
			if delPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, delPath)
			}
		}
	})
}

// runPendingMediaInfoBackfill 在对应云盘健康可用时按批次对 pending 状态的 STRM 执行 P2 低优云端 4MB 头探测补全（同时支持 115 与移动云盘 u139）。
func runPendingMediaInfoBackfill(
	ctx context.Context,
	database *db.DB,
	prober *strm.MediaInfoProber,
	cloudClient *cloud115.Client,
	cloud139Client *cloud139.Client,
	maxBatch int,
	logger *slog.Logger,
) (probed int, failed int) {
	if database == nil || prober == nil {
		return 0, 0
	}
	has115 := cloudClient != nil && (cloudClient.HasOpenAPIChannel() || cloudClient.HasCookieChannel())
	has139 := cloud139Client != nil && cloud139Client.HasAuth()

	availableSlugs := make([]string, 0, 7)
	if has115 && !cloudClient.GuardState(ctx, "u115").Tripped {
		availableSlugs = append(availableSlugs, "u115", "115")
	}
	if has139 && !cloud139Client.GuardState(ctx, "u139").Tripped {
		availableSlugs = append(availableSlugs, "u139", "139", "139yun", "cloud139", "mobile139")
	}
	if len(availableSlugs) == 0 {
		return 0, 0
	}

	pending, err := database.ListPendingMediaInfoStrmsForStorages(ctx, availableSlugs, maxBatch)
	if err != nil || len(pending) == 0 {
		return 0, 0
	}
	for i := range pending {
		if ctx.Err() != nil {
			break
		}
		rec := pending[i]
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "u139" {
			if !has139 || cloud139Client.GuardState(ctx, "u139").Tripped {
				continue
			}
		} else {
			if !has115 || cloudClient.GuardState(ctx, "u115").Tripped {
				continue
			}
		}
		if _, perr := prober.BackfillCloudMediaInfo(ctx, &rec); perr != nil {
			failed++
			continue
		}
		probed++
	}
	if (probed > 0 || failed > 0) && logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("P2 云端 MediaInfo 后台补全完成：成功 %d 条 / 失败 %d 条", probed, failed),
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
