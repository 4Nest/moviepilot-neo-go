package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const cloudGDriveCredsConfigKey = "GoogleDriveCredentials"

// cloudGDriveStoragesMu 串行化对 systemconfig["GoogleDriveCredentials"] 与 Storages(gdrive) 凭据的读写，避免并发覆盖。
var cloudGDriveStoragesMu sync.Mutex

func selectPrimaryCloudGDriveStorageIndex(list []map[string]any) (primaryIdx int, firstIdx int, count int) {
	primaryIdx = -1
	firstIdx = -1
	firstMaskedIdx := -1
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != cloudgdrive.StorageSlug {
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
		saRaw := cfgMap["service_accounts"]
		hasSA := false
		if arr, ok := saRaw.([]any); ok && len(arr) > 0 {
			hasSA = true
		}
		hasPlain := (rt != "" && !isMaskedCloudPlaceholder(rt)) || (at != "" && !isMaskedCloudPlaceholder(at)) || hasSA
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

func isCloudGDriveRootID(fid string, cli *cloudgdrive.Client) bool {
	id := strings.TrimSpace(fid)
	if id == "" || id == "/" || id == "0" || strings.EqualFold(id, "root") {
		return true
	}
	if cli != nil {
		snap := cli.SnapshotCredential()
		if eff := strings.TrimSpace(snap.EffectiveRootID()); eff != "" && id == eff {
			return true
		}
		if did := strings.TrimSpace(snap.DriveID); did != "" && id == did {
			return true
		}
	}
	return false
}

// resolveCloudGDriveListParentPath 校验并解析 gdrive 列目录请求的父目录路径，杜绝伪造路径投毒 cloud_file_cache。
func resolveCloudGDriveListParentPath(ctx context.Context, database *db.DB, cli *cloudgdrive.Client, rawPath, rawFileID string) (displayPath string, resolved bool) {
	rawTrimPath := strings.TrimSpace(rawPath)
	fid := strings.TrimSpace(rawFileID)
	if fid == "" {
		return cleanCloudDisplayPath(rawTrimPath), true
	}
	if isCloudGDriveRootID(fid, cli) {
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
		if pNode, err := database.GetCloudFileCacheByID(ctx, cloudgdrive.StorageSlug, fid); err == nil && pNode != nil {
			if cp := cleanCloudDisplayPath(pNode.CloudPath); cp != "" && cp != "/" {
				cachedPath = cp
			}
		}
	}
	if cachedPath == "" && cli != nil {
		if cached, ok := cli.LookupCachedItemByID(fid); ok {
			if cp := cleanCloudDisplayPath(cached.Path); cp != "" && cp != "/" {
				cachedPath = cp
			}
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
	if cli != nil && cli.HasAuth() {
		if det, err := cli.GetFileDetail(ctx, fid); err == nil && det != nil && det.IsDir {
			if cp := cleanCloudDisplayPath(det.Path); cp != "" && cp != "/" {
				return cp, true
			}
		}
	}
	return "", false
}

func sanitizeGDriveCredentialSecrets(cred *cloudgdrive.Credential) {
	if cred == nil {
		return
	}
	cred.AuthMode = cred.NormalizedAuthMode()
	cred.ClientID = strings.TrimSpace(cred.ClientID)
	cred.ClientSecret = strings.TrimSpace(cred.ClientSecret)
	cred.RefreshToken = strings.TrimSpace(cred.RefreshToken)
	cred.AccessToken = strings.TrimSpace(cred.AccessToken)
	cred.DriveID = strings.TrimSpace(cred.DriveID)
	cred.DriveName = strings.TrimSpace(cred.DriveName)
	cred.RootID = strings.TrimSpace(cred.RootID)
	cred.ProxyMode = cred.NormalizedProxyMode()
	cred.ProxyURL = strings.TrimSpace(cred.ProxyURL)
	cred.DeliveryMode = cred.NormalizedDeliveryMode()
	cred.WorkerURLTemplate = strings.TrimSpace(cred.WorkerURLTemplate)
	cred.WorkerSignSecret = strings.TrimSpace(cred.WorkerSignSecret)
	cred.UserEmail = strings.TrimSpace(cred.UserEmail)
	cred.UserDisplayName = strings.TrimSpace(cred.UserDisplayName)

	if isMaskedCloudPlaceholder(cred.ClientSecret) {
		cred.ClientSecret = ""
	}
	if isMaskedCloudPlaceholder(cred.RefreshToken) {
		cred.RefreshToken = ""
	}
	if isMaskedCloudPlaceholder(cred.AccessToken) {
		cred.AccessToken = ""
	}
	if isMaskedCloudPlaceholder(cred.WorkerSignSecret) {
		cred.WorkerSignSecret = ""
	}
	if isMaskedCloudPlaceholder(cred.ProxyURL) {
		cred.ProxyURL = ""
	}
}

func mergeGDriveConfigMapIntoCred(cfgMap map[string]any, stored *cloudgdrive.Credential) {
	if cfgMap == nil || stored == nil {
		return
	}
	if am := cloudStrVal(cfgMap["auth_mode"]); am != "" {
		stored.AuthMode = cloudgdrive.AuthMode(strings.ToLower(am))
	}
	if cid := cloudStrVal(cfgMap["client_id"]); cid != "" {
		stored.ClientID = cid
	}
	if cs := cloudStrVal(cfgMap["client_secret"]); cs != "" && !isMaskedCloudPlaceholder(cs) {
		stored.ClientSecret = cs
	}
	if rt := cloudStrVal(cfgMap["refresh_token"]); rt != "" && !isMaskedCloudPlaceholder(rt) {
		if stored.RefreshToken != "" && rt != stored.RefreshToken {
			stored.AccessToken = ""
			stored.TokenExpiry = 0
			stored.UserEmail = ""
			stored.UserDisplayName = ""
		}
		stored.RefreshToken = rt
	}
	if at := cloudStrVal(cfgMap["access_token"]); at != "" && !isMaskedCloudPlaceholder(at) {
		stored.AccessToken = at
	}
	if rawSA, ok := cfgMap["service_accounts"]; ok && rawSA != nil {
		if b, err := json.Marshal(rawSA); err == nil {
			var keys []cloudgdrive.ServiceAccountKey
			if json.Unmarshal(b, &keys) == nil && len(keys) > 0 {
				valid := make([]cloudgdrive.ServiceAccountKey, 0, len(keys))
				for _, k := range keys {
					if strings.TrimSpace(k.ClientEmail) != "" && strings.TrimSpace(k.PrivateKey) != "" && !isMaskedCloudPlaceholder(k.PrivateKey) {
						valid = append(valid, k)
					}
				}
				if len(valid) > 0 {
					stored.ServiceAccounts = valid
				}
			}
		}
	}
	if did, exists := cfgMap["drive_id"]; exists {
		stored.DriveID = cloudStrVal(did)
	}
	if dname, exists := cfgMap["drive_name"]; exists {
		stored.DriveName = cloudStrVal(dname)
	}
	if rid, exists := cfgMap["root_id"]; exists {
		stored.RootID = cloudStrVal(rid)
	}
	if pm := cloudStrVal(cfgMap["proxy_mode"]); pm != "" {
		stored.ProxyMode = cloudgdrive.ProxyMode(strings.ToLower(pm))
	}
	if pu := cloudStrVal(cfgMap["proxy_url"]); pu != "" && !isMaskedCloudPlaceholder(pu) && !strings.Contains(pu, ":****@") {
		stored.ProxyURL = pu
	}
	if dm := cloudStrVal(cfgMap["delivery_mode"]); dm != "" {
		stored.DeliveryMode = cloudgdrive.DeliveryMode(strings.ToLower(dm))
	}
	if wt, exists := cfgMap["worker_url_template"]; exists {
		stored.WorkerURLTemplate = cloudStrVal(wt)
	}
	if ws := cloudStrVal(cfgMap["worker_sign_secret"]); ws != "" && !isMaskedCloudPlaceholder(ws) {
		stored.WorkerSignSecret = ws
	}
	if rs, ok := cfgMap["resolve_shortcuts"].(bool); ok {
		v := rs
		stored.ResolveShortcuts = &v
	}
}

// LoadCloudGDriveCredentialsFromDB 从 GoogleDriveCredentials 与 Storages(type=="gdrive") 合并加载凭据并热注入运行态客户端。
func LoadCloudGDriveCredentialsFromDB(ctx context.Context, database *db.DB, cli *cloudgdrive.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cloudGDriveStoragesMu.Lock()
	var stored cloudgdrive.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGDriveCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	sanitizeGDriveCredentialSecrets(&stored)

	if rawStorages, ok, err := database.GetConfig(ctx, "Storages"); err == nil && ok && rawStorages != nil {
		if b, err := json.Marshal(rawStorages); err == nil {
			var list []map[string]any
			if json.Unmarshal(b, &list) == nil {
				primaryIdx, firstIdx, _ := selectPrimaryCloudGDriveStorageIndex(list)
				targetIdx := primaryIdx
				if targetIdx < 0 {
					targetIdx = firstIdx
				}
				if targetIdx >= 0 {
					if cfgMap, _ := list[targetIdx]["config"].(map[string]any); cfgMap != nil {
						mergeGDriveConfigMapIntoCred(cfgMap, &stored)
					}
				}
			}
		}
	}
	sanitizeGDriveCredentialSecrets(&stored)
	cloudGDriveStoragesMu.Unlock()

	cli.SyncCredential(stored)
	if apiQPS, downURLQPS := LoadMultiCloudRateLimitsFromDB(ctx, database); apiQPS > 0 || downURLQPS > 0 {
		cli.SetRateLimits(apiQPS, downURLQPS)
	}
}

// PersistCloudGDriveCredentialToDB 持久化 Google Drive 凭据并同步到 Storages 主条目。
func PersistCloudGDriveCredentialToDB(database *db.DB, cred cloudgdrive.Credential) {
	if database == nil {
		return
	}
	sanitizeGDriveCredentialSecrets(&cred)
	ctx := context.Background()
	cloudGDriveStoragesMu.Lock()
	defer cloudGDriveStoragesMu.Unlock()

	_ = database.SetConfig(ctx, cloudGDriveCredsConfigKey, cred)
	syncCloudGDriveToStoragesLocked(ctx, database, cred, true)
}

// SyncCloudGDriveCredentialsSettingToStorages 在系统设置直接修改 GoogleDriveCredentials 时同步写回 Storages。
func SyncCloudGDriveCredentialsSettingToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloudGDriveStoragesMu.Lock()
	defer cloudGDriveStoragesMu.Unlock()

	var stored cloudgdrive.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGDriveCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	sanitizeGDriveCredentialSecrets(&stored)
	syncCloudGDriveToStoragesLocked(ctx, database, stored, true)
}

// DeleteCloudGDriveCredentialsFromDB 清除 Google Drive 持久化凭据与密钥，保留存储槽位。
func DeleteCloudGDriveCredentialsFromDB(ctx context.Context, database *db.DB) error {
	if database == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloudGDriveStoragesMu.Lock()
	defer cloudGDriveStoragesMu.Unlock()

	if err := database.SetConfig(ctx, cloudGDriveCredsConfigKey, cloudgdrive.Credential{}); err != nil {
		return err
	}
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || rawStorages == nil {
		return err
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
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != cloudgdrive.StorageSlug {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		for _, field := range []string{
			"client_secret", "refresh_token", "access_token", "token_expiry",
			"service_accounts", "worker_sign_secret", "user_email", "user_name",
		} {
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

// BackfillCloudGDriveCredentialsToStorages 在用户通过系统设置保存 Storages 时保护脱敏占位符不被写坏，并同步回 GoogleDriveCredentials。
func BackfillCloudGDriveCredentialsToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloudGDriveStoragesMu.Lock()
	defer cloudGDriveStoragesMu.Unlock()

	var stored cloudgdrive.Credential
	if raw, ok, err := database.GetConfig(ctx, cloudGDriveCredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	sanitizeGDriveCredentialSecrets(&stored)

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

	primaryIdx, _, count := selectPrimaryCloudGDriveStorageIndex(list)
	if primaryIdx < 0 {
		return
	}
	item := list[primaryIdx]
	cfgMap, _ := item["config"].(map[string]any)
	if cfgMap == nil {
		cfgMap = make(map[string]any)
		item["config"] = cfgMap
	}

	changed := false
	credChanged := false
	preserveSecret := func(field string, storedVal *string, resetATOnChange bool) {
		val := cloudStrVal(cfgMap[field])
		if val != "" && !isMaskedCloudPlaceholder(val) && !strings.Contains(val, ":****@") {
			if val != *storedVal {
				*storedVal = val
				credChanged = true
				if resetATOnChange {
					stored.AccessToken = ""
					stored.TokenExpiry = 0
					stored.UserEmail = ""
					stored.UserDisplayName = ""
					delete(cfgMap, "access_token")
					delete(cfgMap, "user_email")
					delete(cfgMap, "user_name")
					changed = true
				}
			}
		} else if *storedVal != "" && (isMaskedCloudPlaceholder(val) || strings.Contains(val, ":****@") || (val == "" && count == 1)) {
			cfgMap[field] = *storedVal
			changed = true
		}
	}

	preserveSecret("client_secret", &stored.ClientSecret, false)
	preserveSecret("refresh_token", &stored.RefreshToken, true)
	preserveSecret("access_token", &stored.AccessToken, false)
	preserveSecret("worker_sign_secret", &stored.WorkerSignSecret, false)
	preserveSecret("proxy_url", &stored.ProxyURL, false)

	// Service Accounts 私钥脱敏保护：若前端未回传私钥明文，保留已有 SA 池
	if rawSA, ok := cfgMap["service_accounts"]; ok && rawSA != nil {
		if sb, err := json.Marshal(rawSA); err == nil {
			var incoming []cloudgdrive.ServiceAccountKey
			if json.Unmarshal(sb, &incoming) == nil {
				hasPlain := false
				for _, k := range incoming {
					if strings.TrimSpace(k.PrivateKey) != "" && !isMaskedCloudPlaceholder(k.PrivateKey) {
						hasPlain = true
						break
					}
				}
				if hasPlain {
					stored.ServiceAccounts = incoming
					credChanged = true
				} else if len(stored.ServiceAccounts) > 0 {
					cfgMap["service_accounts"] = stored.ServiceAccounts
					changed = true
				}
			}
		}
	} else if len(stored.ServiceAccounts) > 0 && count == 1 {
		cfgMap["service_accounts"] = stored.ServiceAccounts
		changed = true
	}

	if am := cloudStrVal(cfgMap["auth_mode"]); am != "" && cloudgdrive.AuthMode(strings.ToLower(am)) != stored.AuthMode {
		stored.AuthMode = cloudgdrive.AuthMode(strings.ToLower(am))
		credChanged = true
	}
	if cid := cloudStrVal(cfgMap["client_id"]); cid != stored.ClientID {
		stored.ClientID = cid
		credChanged = true
	}
	if did, exists := cfgMap["drive_id"]; exists && cloudStrVal(did) != stored.DriveID {
		stored.DriveID = cloudStrVal(did)
		credChanged = true
	}
	if dname, exists := cfgMap["drive_name"]; exists && cloudStrVal(dname) != stored.DriveName {
		stored.DriveName = cloudStrVal(dname)
		credChanged = true
	}
	if rid, exists := cfgMap["root_id"]; exists && cloudStrVal(rid) != stored.RootID {
		stored.RootID = cloudStrVal(rid)
		credChanged = true
	}
	if pm := cloudStrVal(cfgMap["proxy_mode"]); pm != "" && cloudgdrive.ProxyMode(strings.ToLower(pm)) != stored.ProxyMode {
		stored.ProxyMode = cloudgdrive.ProxyMode(strings.ToLower(pm))
		credChanged = true
	}
	if dm := cloudStrVal(cfgMap["delivery_mode"]); dm != "" && cloudgdrive.DeliveryMode(strings.ToLower(dm)) != stored.DeliveryMode {
		stored.DeliveryMode = cloudgdrive.DeliveryMode(strings.ToLower(dm))
		credChanged = true
	}
	if wt, exists := cfgMap["worker_url_template"]; exists && cloudStrVal(wt) != stored.WorkerURLTemplate {
		stored.WorkerURLTemplate = cloudStrVal(wt)
		credChanged = true
	}
	if rs, ok := cfgMap["resolve_shortcuts"].(bool); ok {
		if stored.ResolveShortcuts == nil || *stored.ResolveShortcuts != rs {
			v := rs
			stored.ResolveShortcuts = &v
			credChanged = true
		}
	}

	if credChanged {
		_ = database.SetConfig(ctx, cloudGDriveCredsConfigKey, stored)
	}
	if changed {
		list[primaryIdx] = item
		_ = database.SetConfig(ctx, "Storages", list)
	}
}

func syncCloudGDriveToStoragesLocked(ctx context.Context, database *db.DB, cred cloudgdrive.Credential, fromSetting bool) {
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

	primaryIdx, firstIdx, _ := selectPrimaryCloudGDriveStorageIndex(list)
	targetIdx := primaryIdx
	if targetIdx < 0 {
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

	cfgMap["auth_mode"] = cred.NormalizedAuthMode()
	cfgMap["client_id"] = cred.ClientID
	if cred.ClientSecret != "" {
		cfgMap["client_secret"] = cred.ClientSecret
	} else if fromSetting {
		delete(cfgMap, "client_secret")
	}
	if cred.RefreshToken != "" {
		cfgMap["refresh_token"] = cred.RefreshToken
	} else if fromSetting {
		delete(cfgMap, "refresh_token")
	}
	if cred.AccessToken != "" {
		cfgMap["access_token"] = cred.AccessToken
	} else if fromSetting {
		delete(cfgMap, "access_token")
	}
	if len(cred.ServiceAccounts) > 0 {
		cfgMap["service_accounts"] = cred.ServiceAccounts
	} else if fromSetting {
		delete(cfgMap, "service_accounts")
	}
	cfgMap["drive_id"] = cred.DriveID
	cfgMap["drive_name"] = cred.DriveName
	cfgMap["root_id"] = cred.RootID
	cfgMap["proxy_mode"] = cred.NormalizedProxyMode()
	if cred.ProxyURL != "" {
		cfgMap["proxy_url"] = cred.ProxyURL
	} else if fromSetting {
		delete(cfgMap, "proxy_url")
	}
	cfgMap["delivery_mode"] = cred.NormalizedDeliveryMode()
	cfgMap["worker_url_template"] = cred.WorkerURLTemplate
	if cred.WorkerSignSecret != "" {
		cfgMap["worker_sign_secret"] = cred.WorkerSignSecret
	} else if fromSetting {
		delete(cfgMap, "worker_sign_secret")
	}
	cfgMap["resolve_shortcuts"] = cred.ShouldResolveShortcuts()
	if cred.UserEmail != "" {
		cfgMap["user_email"] = cred.UserEmail
	}
	if cred.UserDisplayName != "" {
		cfgMap["user_name"] = cred.UserDisplayName
	}
	if cred.UpdatedAt != "" {
		cfgMap["updated_at"] = cred.UpdatedAt
	}

	list[targetIdx] = item
	_ = database.SetConfig(ctx, "Storages", list)
}

// MaskCloudGDriveCredentialForAPI 生成安全的 Google Drive 前端脱敏配置快照，绝不返回明文私钥/密钥/Token/代理密码。
func MaskCloudGDriveCredentialForAPI(cred cloudgdrive.Credential) map[string]any {
	saSummary := make([]map[string]any, 0, len(cred.ServiceAccounts))
	for _, sa := range cred.ServiceAccounts {
		saSummary = append(saSummary, map[string]any{
			"client_email":        sa.ClientEmail,
			"client_email_masked": cloudgdrive.MaskEmail(sa.ClientEmail),
			"project_id":          sa.ProjectID,
			"private_key_id":      sa.PrivateKeyID,
		})
	}
	return map[string]any{
		"auth_mode":                cred.NormalizedAuthMode(),
		"client_id":                cred.ClientID,
		"has_client_secret":        strings.TrimSpace(cred.ClientSecret) != "",
		"has_refresh_token":        strings.TrimSpace(cred.RefreshToken) != "",
		"service_account_count":    len(cred.ServiceAccounts),
		"service_accounts_summary": saSummary,
		"drive_id":                 cred.DriveID,
		"drive_name":               cred.DriveName,
		"root_id":                  cred.RootID,
		"proxy_mode":               cred.NormalizedProxyMode(),
		"proxy_url_masked":         cloudgdrive.MaskProxyURL(cred.ProxyURL),
		"has_custom_proxy":         strings.TrimSpace(cred.ProxyURL) != "",
		"delivery_mode":            cred.NormalizedDeliveryMode(),
		"worker_url_template":      cred.WorkerURLTemplate,
		"has_worker_sign_secret":   strings.TrimSpace(cred.WorkerSignSecret) != "",
		"resolve_shortcuts":        cred.ShouldResolveShortcuts(),
		"user_email_masked":        cloudgdrive.MaskEmail(cred.UserEmail),
		"user_name":                cred.UserDisplayName,
		"updated_at":               cred.UpdatedAt,
	}
}
