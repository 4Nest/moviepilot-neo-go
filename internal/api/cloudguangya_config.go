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

// resolveCloudGuangyaListParentPath 解析 guangya 列目录请求的父目录路径。
func resolveCloudGuangyaListParentPath(ctx context.Context, database *db.DB, cli *cloudguangya.Client, rawPath, rawFileID string) (displayPath string, resolved bool) {
	rawTrimPath := strings.TrimSpace(rawPath)
	fid := strings.TrimSpace(rawFileID)
	if fid == "" {
		return cleanCloudDisplayPath(rawTrimPath), true
	}
	if isCloudGuangyaRootID(fid, cli) {
		return "/", true
	}
	if rawTrimPath != "" {
		cand := cleanCloudDisplayPath(rawTrimPath)
		if cand != "/" && rawTrimPath != fid {
			return cand, true
		}
	}
	if database != nil {
		if pNode, err := database.GetCloudFileCacheByID(ctx, cloudguangya.StorageSlug, fid); err == nil && pNode != nil {
			if cp := cleanCloudDisplayPath(pNode.CloudPath); cp != "" && cp != "/" {
				return cp, true
			}
		}
	}
	if cli != nil {
		if cached, ok := cli.LookupCachedItemByID(fid); ok && cached != nil {
			if cp := cleanCloudDisplayPath(cached.Path); cp != "" && cp != "/" {
				return cp, true
			}
		}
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

	cli.SyncCredential(stored)
	if apiQPS, downURLQPS := LoadMultiCloudRateLimitsFromDB(ctx, database); apiQPS > 0 || downURLQPS > 0 {
		cli.SetRateLimits(apiQPS, downURLQPS)
	}
}

// PersistCloudGuangyaCredentialToDB 将扫码登录或自动续期后的光鸭云盘凭据持久化至 GuangyaCredentials 与 Storages。
func PersistCloudGuangyaCredentialToDB(database *db.DB, cred cloudguangya.Credential) {
	if database == nil {
		return
	}
	if isMaskedCloudSecret(cred.AccessToken) || isMaskedCloudSecret(cred.RefreshToken) {
		return
	}
	ctx := context.Background()
	cred.AccessToken = strings.TrimSpace(cred.AccessToken)
	cred.RefreshToken = strings.TrimSpace(cred.RefreshToken)
	cred.ClientID = strings.TrimSpace(cred.ClientID)
	cred.RootID = strings.TrimSpace(cred.RootID)
	cred.UserID = strings.TrimSpace(cred.UserID)
	cred.UserName = strings.TrimSpace(cred.UserName)
	_ = database.SetConfig(ctx, cloudGuangyaCredsConfigKey, cred)
	syncCloudGuangyaToStorages(ctx, database, cred)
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

	if rt != "" && !isMaskedCloudPlaceholder(rt) {
		if rt != stored.RefreshToken {
			stored.RefreshToken = rt
			// 换了新 refresh_token 时清空旧 user 信息待重新校验
			stored.UserID = ""
			stored.UserName = ""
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
	count := 0
	firstIdx := -1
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
		if cred.UserID != "" && cloudStrVal(cfgMap["user_id"]) == cred.UserID {
			targetIdx = i
			break
		}
		if cred.RefreshToken != "" && cloudStrVal(cfgMap["refresh_token"]) == cred.RefreshToken {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 && count == 1 {
		targetIdx = firstIdx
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
	if cred.RefreshToken != "" {
		cfgMap["refresh_token"] = cred.RefreshToken
	}
	if cred.AccessToken != "" {
		cfgMap["access_token"] = cred.AccessToken
	}
	if cred.ClientID != "" {
		cfgMap["client_id"] = cred.ClientID
	}
	if cred.RootID != "" {
		cfgMap["root_id"] = cred.RootID
	}
	if cred.UserID != "" {
		cfgMap["user_id"] = cred.UserID
	}
	if cred.UserName != "" {
		cfgMap["user_name"] = cred.UserName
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
