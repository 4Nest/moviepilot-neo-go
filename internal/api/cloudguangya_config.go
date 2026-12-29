package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const cloudGuangyaCredsConfigKey = "GuangyaCredentials"

// cloudGuangyaStoragesMu 串行化对 systemconfig["Storages"] 中 guangya 凭据的读改写，避免并发续期与保存配置互相覆盖。
var cloudGuangyaStoragesMu sync.Mutex

func selectPrimaryCloudGuangyaStorageIndex(list []map[string]any) (primaryIdx int, firstIdx int, count int) {
	primaryIdx = -1
	firstIdx = -1
	firstMaskedIdx := -1
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != cloudguangya.StorageSlug {
			continue
		}
		count++
		if firstIdx < 0 {
			firstIdx = i
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		rt := cloudStrVal(cfgMap["refresh_token"])
		at := cloudStrVal(cfgMap["access_token"])
		hasPlain := (rt != "" && !isMaskedCloudPlaceholder(rt)) || (at != "" && !isMaskedCloudPlaceholder(at))
		hasMasked := isMaskedCloudPlaceholder(rt) || isMaskedCloudPlaceholder(at)
		if hasPlain && primaryIdx < 0 {
			primaryIdx = i
		} else if hasMasked && firstMaskedIdx < 0 {
			firstMaskedIdx = i
		}
	}
	if primaryIdx >= 0 {
		return primaryIdx, firstIdx, count
	}
	if firstMaskedIdx >= 0 {
		return firstMaskedIdx, firstIdx, count
	}
	if count == 1 {
		return firstIdx, firstIdx, count
	}
	return -1, firstIdx, count
}

func isCloudGuangyaRootID(fid string, cli *cloudguangya.Client) bool {
	id := strings.TrimSpace(fid)
	if id == "" || id == "/" || id == "0" || strings.EqualFold(id, "root") {
		return true
	}
	if cli != nil {
		if snapRoot := strings.TrimSpace(cli.SnapshotCredential().RootID); snapRoot != "" && id == snapRoot {
			return true
		}
	}
	return false
}

// isPlausibleGuangyaCachedPath 校验内存/DB 缓存的节点路径是否与 ParentID 逻辑自洽：
// 当父节点为非根 ID 时，其子项真实路径不可能直接是一级根路径（如 "/File.mkv"），用于拦截 ListDir 未解析父路径时的伪造根路径。
func isPlausibleGuangyaCachedPath(item *cloudguangya.FileItem, cli *cloudguangya.Client) bool {
	if item == nil {
		return false
	}
	cp := cleanCloudDisplayPath(item.Path)
	if cp == "" || cp == "/" {
		return false
	}
	pid := strings.TrimSpace(item.ParentID)
	if pid != "" && !isCloudGuangyaRootID(pid, cli) {
		if !strings.Contains(strings.TrimPrefix(cp, "/"), "/") {
			return false
		}
	}
	return true
}

// resolveCloudGuangyaListParentPath 解析 guangya 列目录请求的父目录路径。
// 当提供非根 fid 时，严禁盲信未经核验的 rawPath（防止伪造路径投毒 cloud_file_cache）；
// 优先采用可信缓存路径，若 rawPath 存在且与缓存不同或冷缓存，必须经云端 GetItemStrict 交叉核验 fid 一致性后才标记 resolved=true。
func resolveCloudGuangyaListParentPath(ctx context.Context, database *db.DB, cli *cloudguangya.Client, rawPath, rawFileID string) (displayPath string, resolved bool) {
	rawTrimPath := strings.TrimSpace(rawPath)
	fid := strings.TrimSpace(rawFileID)
	if fid == "" {
		return cleanCloudDisplayPath(rawTrimPath), true
	}
	if isCloudGuangyaRootID(fid, cli) {
		return "/", true
	}

	hasCandidatePath := false
	candPath := ""
	if rawTrimPath != "" {
		cand := cleanCloudDisplayPath(rawTrimPath)
		if cand != "/" && rawTrimPath != fid {
			hasCandidatePath = true
			candPath = cand
		}
	}

	cachedPath := ""
	if database != nil {
		if pNode, err := database.GetCloudFileCacheByID(ctx, cloudguangya.StorageSlug, fid); err == nil && pNode != nil {
			if cp := cleanCloudDisplayPath(pNode.CloudPath); cp != "" && cp != "/" {
				pid := strings.TrimSpace(pNode.ParentCID)
				if pid == "" || isCloudGuangyaRootID(pid, cli) || strings.Contains(strings.TrimPrefix(cp, "/"), "/") {
					cachedPath = cp
				}
			}
		}
	}
	if cachedPath == "" && cli != nil {
		if cached, ok := cli.LookupCachedItemByID(fid); ok && isPlausibleGuangyaCachedPath(cached, cli) {
			cachedPath = cleanCloudDisplayPath(cached.Path)
		}
	}

	if hasCandidatePath {
		if cachedPath != "" && candPath == cachedPath {
			return cachedPath, true
		}
		if cli != nil && cli.HasAuth() {
			if item, err := cli.GetItemStrict(ctx, candPath); err == nil && item != nil && item.IsDir && strings.TrimSpace(item.FileID) == fid {
				return candPath, true
			}
		}
		return "", false
	}

	if cachedPath != "" {
		return cachedPath, true
	}
	return "", false
}

// LoadCloudGuangyaCredentialsFromDB 从 GuangyaCredentials 与 Storages(type=="guangya")
// 合并加载光鸭云盘凭据并热注入运行期 cloudguangya.Client。
func LoadCloudGuangyaCredentialsFromDB(ctx context.Context, database *db.DB, cli *cloudguangya.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cloudGuangyaStoragesMu.Lock()
	var stored cloudguangya.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGuangyaCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.AccessToken) {
		stored.AccessToken = ""
	}
	if isMaskedCloudSecret(stored.RefreshToken) {
		stored.RefreshToken = ""
	}

	if rawStorages, ok, err := database.GetConfig(ctx, "Storages"); err == nil && ok && rawStorages != nil {
		if b, err := json.Marshal(rawStorages); err == nil {
			var list []map[string]any
			if json.Unmarshal(b, &list) == nil {
				primaryIdx, firstIdx, _ := selectPrimaryCloudGuangyaStorageIndex(list)
				targetIdx := primaryIdx
				if targetIdx < 0 {
					targetIdx = firstIdx
				}
				if targetIdx >= 0 {
					if cfgMap, _ := list[targetIdx]["config"].(map[string]any); cfgMap != nil {
						if rt := cloudStrVal(cfgMap["refresh_token"]); rt != "" && !isMaskedCloudPlaceholder(rt) {
							if stored.RefreshToken != "" && rt != stored.RefreshToken {
								// Storages 换绑了新 refresh_token 时清空旧账号 access_token 与元信息，杜绝跨账号串号
								stored.AccessToken = ""
								stored.UserID = ""
								stored.UserName = ""
							}
							stored.RefreshToken = rt
						}
						if at := cloudStrVal(cfgMap["access_token"]); at != "" && !isMaskedCloudPlaceholder(at) {
							stored.AccessToken = at
						}
						if cid := cloudStrVal(cfgMap["client_id"]); cid != "" {
							stored.ClientID = cid
						}
						if rootID := cloudStrVal(cfgMap["root_id"]); rootID != "" {
							stored.RootID = rootID
						}
					}
				}
			}
		}
	}
	cloudGuangyaStoragesMu.Unlock()

	cli.SyncCredential(stored)
	if apiQPS, downURLQPS := LoadMultiCloudRateLimitsFromDB(ctx, database); apiQPS > 0 || downURLQPS > 0 {
		cli.SetRateLimits(apiQPS, downURLQPS)
	}
}

// PersistCloudGuangyaCredentialToDB 将扫码登录或自动续期后的光鸭云盘凭据持久化至 GuangyaCredentials 与 Storages。
// 允许仅含合法 AccessToken（RefreshToken 为空）或仅含 RefreshToken 的凭据正常落库，仅拒绝掩码占位符或全空凭据。
func PersistCloudGuangyaCredentialToDB(database *db.DB, cred cloudguangya.Credential) {
	if database == nil {
		return
	}
	cred.AccessToken = strings.TrimSpace(cred.AccessToken)
	cred.RefreshToken = strings.TrimSpace(cred.RefreshToken)
	cred.ClientID = strings.TrimSpace(cred.ClientID)
	cred.RootID = strings.TrimSpace(cred.RootID)
	cred.UserID = strings.TrimSpace(cred.UserID)
	cred.UserName = strings.TrimSpace(cred.UserName)
	cred.DeviceID = strings.TrimSpace(cred.DeviceID)
	cred.DeviceSign = strings.TrimSpace(cred.DeviceSign)

	if isMaskedCloudPlaceholder(cred.AccessToken) || isMaskedCloudPlaceholder(cred.RefreshToken) {
		return
	}
	if !cred.HasAuth() {
		return
	}

	ctx := context.Background()
	cloudGuangyaStoragesMu.Lock()
	defer cloudGuangyaStoragesMu.Unlock()

	_ = database.SetConfig(ctx, cloudGuangyaCredsConfigKey, cred)
	syncCloudGuangyaToStoragesLocked(ctx, database, cred, false)
}

// SyncCloudGuangyaCredentialsSettingToStorages 在通过系统设置接口直接保存 GuangyaCredentials 时，
// 主动将新凭据同步写回 Storages 主光鸭条目（不依赖 refresh_token 相等匹配），
// 保证后续 LoadCloudGuangyaCredentialsFromDB 立即生效且下一次 Storages Backfill 不会反向覆写回旧 token。
func SyncCloudGuangyaCredentialsSettingToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloudGuangyaStoragesMu.Lock()
	defer cloudGuangyaStoragesMu.Unlock()

	var stored cloudguangya.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGuangyaCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	stored.AccessToken = strings.TrimSpace(stored.AccessToken)
	stored.RefreshToken = strings.TrimSpace(stored.RefreshToken)
	stored.ClientID = strings.TrimSpace(stored.ClientID)
	stored.RootID = strings.TrimSpace(stored.RootID)
	stored.UserID = strings.TrimSpace(stored.UserID)
	stored.UserName = strings.TrimSpace(stored.UserName)
	stored.DeviceID = strings.TrimSpace(stored.DeviceID)
	if isMaskedCloudPlaceholder(stored.AccessToken) {
		stored.AccessToken = ""
	}
	if isMaskedCloudPlaceholder(stored.RefreshToken) {
		stored.RefreshToken = ""
	}
	syncCloudGuangyaToStoragesLocked(ctx, database, stored, true)
}

// DeleteCloudGuangyaCredentialsFromDB 显式清除数据库中的光鸭云盘凭据，保留存储实例与 client_id/root_id 配置。
func DeleteCloudGuangyaCredentialsFromDB(ctx context.Context, database *db.DB) error {
	if database == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloudGuangyaStoragesMu.Lock()
	defer cloudGuangyaStoragesMu.Unlock()

	if err := database.SetConfig(ctx, cloudGuangyaCredsConfigKey, cloudguangya.Credential{}); err != nil {
		return err
	}
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil {
		return err
	}
	if !ok || rawStorages == nil {
		return nil
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return err
	}
	var list []map[string]any
	if err := json.Unmarshal(b, &list); err != nil || len(list) == 0 {
		return nil
	}
	updated := false
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != cloudguangya.StorageSlug {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		for _, field := range []string{"access_token", "refresh_token", "user_id", "user_name", "expires_at"} {
			if _, exists := cfgMap[field]; exists {
				delete(cfgMap, field)
				updated = true
			}
		}
		list[i] = item
	}
	if updated {
		return database.SetConfig(ctx, "Storages", list)
	}
	return nil
}

// BackfillCloudGuangyaCredentialsToStorages 在用户保存 Storages 时执行脱敏占位回填与主条目凭据同步，防止掩码覆盖真实 Token。
func BackfillCloudGuangyaCredentialsToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	cloudGuangyaStoragesMu.Lock()
	defer cloudGuangyaStoragesMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	var stored cloudguangya.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGuangyaCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.AccessToken) {
		stored.AccessToken = ""
	}
	if isMaskedCloudSecret(stored.RefreshToken) {
		stored.RefreshToken = ""
	}

	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || rawStorages == nil {
		return
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return
	}
	var list []map[string]any
	if json.Unmarshal(b, &list) != nil {
		return
	}

	primaryIdx, _, count := selectPrimaryCloudGuangyaStorageIndex(list)
	if primaryIdx < 0 {
		return
	}

	changed := false
	credChanged := false
	item := list[primaryIdx]
	cfgMap, _ := item["config"].(map[string]any)
	if cfgMap == nil {
		cfgMap = make(map[string]any)
		item["config"] = cfgMap
	}

	rt := cloudStrVal(cfgMap["refresh_token"])
	at := cloudStrVal(cfgMap["access_token"])
	cid := cloudStrVal(cfgMap["client_id"])
	rootID := cloudStrVal(cfgMap["root_id"])

	rtSwitched := false
	if rt != "" && !isMaskedCloudPlaceholder(rt) {
		if rt != stored.RefreshToken {
			stored.RefreshToken = rt
			// 换绑新 refresh_token 时必须清空旧 access_token 与账号元信息，严禁回填旧账号 AT 造成静默串号
			stored.AccessToken = ""
			stored.UserID = ""
			stored.UserName = ""
			for _, staleField := range []string{"user_id", "user_name", "expires_at"} {
				if _, exists := cfgMap[staleField]; exists {
					delete(cfgMap, staleField)
					changed = true
				}
			}
			rtSwitched = true
			credChanged = true
		}
	} else if stored.RefreshToken != "" && (isMaskedCloudPlaceholder(rt) || (rt == "" && count == 1)) {
		cfgMap["refresh_token"] = stored.RefreshToken
		changed = true
	}

	if at != "" && !isMaskedCloudPlaceholder(at) {
		if at != stored.AccessToken {
			stored.AccessToken = at
			credChanged = true
		}
	} else if rtSwitched {
		// 换绑新 refresh_token 且未显式传入新明文 access_token 时，清理 Storages 中遗留的空串/掩码 access_token
		if _, exists := cfgMap["access_token"]; exists {
			delete(cfgMap, "access_token")
			changed = true
		}
	} else if stored.AccessToken != "" && (isMaskedCloudPlaceholder(at) || (at == "" && count == 1)) {
		cfgMap["access_token"] = stored.AccessToken
		changed = true
	}

	if cid != stored.ClientID {
		stored.ClientID = cid
		credChanged = true
	}
	if rootID != stored.RootID {
		stored.RootID = rootID
		credChanged = true
	}

	if credChanged {
		_ = database.SetConfig(ctx, cloudGuangyaCredsConfigKey, stored)
	}
	if changed {
		list[primaryIdx] = item
		_ = database.SetConfig(ctx, "Storages", list)
	}
}

func syncCloudGuangyaToStorages(ctx context.Context, database *db.DB, cred cloudguangya.Credential) {
	if database == nil {
		return
	}
	cloudGuangyaStoragesMu.Lock()
	defer cloudGuangyaStoragesMu.Unlock()
	syncCloudGuangyaToStoragesLocked(ctx, database, cred, false)
}

func syncCloudGuangyaToStoragesLocked(ctx context.Context, database *db.DB, cred cloudguangya.Credential, fromSetting bool) {
	if database == nil {
		return
	}
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || rawStorages == nil {
		return
	}
	b, err := json.Marshal(rawStorages)
	if err != nil {
		return
	}
	var list []map[string]any
	if json.Unmarshal(b, &list) != nil {
		return
	}

	targetIdx := -1
	if !fromSetting {
		for i, item := range list {
			if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != cloudguangya.StorageSlug {
				continue
			}
			cfgMap, _ := item["config"].(map[string]any)
			if cfgMap == nil {
				continue
			}
			if cred.UserID != "" && cloudStrVal(cfgMap["user_id"]) == cred.UserID {
				targetIdx = i
				break
			}
			if cred.RefreshToken != "" && cloudStrVal(cfgMap["refresh_token"]) == cred.RefreshToken {
				targetIdx = i
				break
			}
		}
	}
	// 多 Storages 条目、token 自动轮换（新 RT 与旧 RT 不等且旧条目无 user_id）或通过系统设置直接保存时，
	// 精确回落到 selectPrimaryCloudGuangyaStorageIndex 选出的主光鸭条目，与 LoadCloudGuangyaCredentialsFromDB 保持唯一真源。
	if targetIdx < 0 {
		primaryIdx, firstIdx, _ := selectPrimaryCloudGuangyaStorageIndex(list)
		if primaryIdx >= 0 {
			targetIdx = primaryIdx
		} else {
			targetIdx = firstIdx
		}
	}
	if targetIdx < 0 {
		return
	}

	item := list[targetIdx]
	cfgMap, _ := item["config"].(map[string]any)
	if cfgMap == nil {
		cfgMap = make(map[string]any)
		item["config"] = cfgMap
	}
	oldRT := cloudStrVal(cfgMap["refresh_token"])
	if cred.RefreshToken != "" {
		cfgMap["refresh_token"] = cred.RefreshToken
	} else if fromSetting {
		delete(cfgMap, "refresh_token")
	}
	if cred.AccessToken != "" {
		cfgMap["access_token"] = cred.AccessToken
	} else if fromSetting || (cred.RefreshToken != "" && oldRT != "" && cred.RefreshToken != oldRT) {
		delete(cfgMap, "access_token")
	}
	if cred.ClientID != "" {
		cfgMap["client_id"] = cred.ClientID
	}
	if cred.RootID != "" {
		cfgMap["root_id"] = cred.RootID
	}
	if cred.UserID != "" {
		cfgMap["user_id"] = cred.UserID
	} else if fromSetting && cred.RefreshToken != oldRT {
		delete(cfgMap, "user_id")
	}
	if cred.UserName != "" {
		cfgMap["user_name"] = cred.UserName
	} else if fromSetting && cred.RefreshToken != oldRT {
		delete(cfgMap, "user_name")
	}
	if cred.DeviceID != "" {
		cfgMap["device_id"] = cred.DeviceID
	}
	if cred.UpdatedAt > 0 {
		cfgMap["updated_at"] = cred.UpdatedAt
	}
	list[targetIdx] = item
	_ = database.SetConfig(ctx, "Storages", list)
}
