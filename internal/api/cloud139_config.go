package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const cloud139CredsConfigKey = "Cloud139Credentials"

// cloud139StoragesMu 串行化对 systemconfig["Storages"] 中 u139 凭据的读改写，避免并发续期与保存配置互相覆盖。
var cloud139StoragesMu sync.Mutex

var cloud139AuthFieldAliases = []string{"authorization", "auth", "token"}

// NormalizeCloudStorageSlug 将云盘别名统一规范化为标准存储标识（u115 / u139 / guangya / 其他保持小写）。
func NormalizeCloudStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "115", "u115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return "guangya"
	default:
		return s
	}
}

// IsSupportedCloudStorage 判断存储标识是否属于已接入的直链/整理云盘。
func IsSupportedCloudStorage(raw string) bool {
	s := NormalizeCloudStorageSlug(raw)
	return s == "u115" || s == "u139" || s == "guangya"
}

func isMaskedCloudPlaceholder(s string) bool {
	return config.IsMaskedSecretPlaceholder(s)
}

// extractCloud139AuthField 按 authorization / auth / token 顺序提取凭据字段，
// 优先返回明文值，其次返回脱敏占位符（******），绝不将空字符串误判为脱敏占位符。
func extractCloud139AuthField(cfgMap map[string]any) (key, val string, isPlain, isMasked bool) {
	if cfgMap == nil {
		return "", "", false, false
	}
	for _, k := range cloud139AuthFieldAliases {
		v := cloudStrVal(cfgMap[k])
		if v != "" && !isMaskedCloudPlaceholder(v) {
			return k, v, true, false
		}
	}
	for _, k := range cloud139AuthFieldAliases {
		v := cloudStrVal(cfgMap[k])
		if isMaskedCloudPlaceholder(v) {
			return k, v, false, true
		}
	}
	return "", "", false, false
}

// extractCloud139AuthFieldForBackfill 在 Backfill 阶段按 authorization / auth / token 提取凭据：
// 当某个别名携带了与当前 storedAuth 不同的新明文凭据时（例如前端通过 auth/token 提交新凭据，
// 而 authorization 字段经 PreserveMaskedSecrets 还原为旧凭据），优先选用变化后的新明文凭据。
func extractCloud139AuthFieldForBackfill(cfgMap map[string]any, storedAuth string) (key, val string, isPlain, isMasked bool) {
	if cfgMap == nil {
		return "", "", false, false
	}
	normStored := cloud139.NormalizeAuthorization(storedAuth)
	if normStored != "" {
		for _, k := range cloud139AuthFieldAliases {
			v := cloudStrVal(cfgMap[k])
			if v != "" && !isMaskedCloudPlaceholder(v) && cloud139.NormalizeAuthorization(v) != normStored {
				return k, v, true, false
			}
		}
	}
	return extractCloud139AuthField(cfgMap)
}
// selectPrimaryCloud139StorageIndex 从 Storages 列表中选定唯一的主 u139 实例索引：
// 优先第一条带明文凭据的条目，其次第一条带脱敏占位的条目，若仅单条 u139 则选该条目；
// 存在多条且全为空时返回 -1（避免跨条目猜测串号）。
func selectPrimaryCloud139StorageIndex(list []map[string]any) (primaryIdx int, firstU139Idx int, u139Count int) {
	primaryIdx = -1
	firstU139Idx = -1
	firstMaskedIdx := -1
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		u139Count++
		if firstU139Idx < 0 {
			firstU139Idx = i
		}
		cfgMap, _ := item["config"].(map[string]any)
		_, _, isPlain, isMasked := extractCloud139AuthField(cfgMap)
		if isPlain && primaryIdx < 0 {
			primaryIdx = i
		} else if isMasked && firstMaskedIdx < 0 {
			firstMaskedIdx = i
		}
	}
	if primaryIdx >= 0 {
		return primaryIdx, firstU139Idx, u139Count
	}
	if firstMaskedIdx >= 0 {
		return firstMaskedIdx, firstU139Idx, u139Count
	}
	if u139Count == 1 {
		return firstU139Idx, firstU139Idx, u139Count
	}
	return -1, firstU139Idx, u139Count
}

func isCompatibleCloud139RootID(mode cloud139.AccountMode, rootID string) bool {
	rid := strings.TrimSpace(rootID)
	if rid == "" {
		return false
	}
	normMode := cloud139.NormalizeMode(string(mode))
	if normMode == cloud139.ModePersonalOld && rid == cloud139.RootIDPersonalNew {
		return false
	}
	if normMode == cloud139.ModePersonalNew && rid == cloud139.RootIDPersonalOld {
		return false
	}
	return true
}

func isCloud139RootID(fid string, cli *cloud139.Client) bool {
	id := strings.TrimSpace(fid)
	if id == "" || id == "/" || id == "0" || id == cloud139.RootIDPersonalNew || id == cloud139.RootIDPersonalOld {
		return true
	}
	if cli != nil {
		if snapRoot := strings.TrimSpace(cli.SnapshotCredential().RootID); snapRoot != "" && id == snapRoot {
			return true
		}
	}
	return false
}

// resolveCloud139ListParentPath 解析 u139 列目录请求的父目录路径：
// 当调用方仅传非根 fileid（未传真实非根 path）时，依次尝试从 DB cloud_file_cache 与客户端内存索引还原真实父路径；
// 若无法还原，返回 ("", false)，严禁伪造根路径 "/" 污染内存缓存与数据库。
func resolveCloud139ListParentPath(ctx context.Context, database *db.DB, cli *cloud139.Client, rawPath, rawFileID string) (displayPath string, resolved bool) {
	rawTrimPath := strings.TrimSpace(rawPath)
	fid := strings.TrimSpace(rawFileID)
	if fid == "" {
		return cleanCloudDisplayPath(rawTrimPath), true
	}
	if isCloud139RootID(fid, cli) {
		return "/", true
	}
	if rawTrimPath != "" {
		cand := cleanCloudDisplayPath(rawTrimPath)
		if cand != "/" && rawTrimPath != fid {
			return cand, true
		}
	}
	if database != nil {
		if pNode, err := database.GetCloudFileCacheByID(ctx, "u139", fid); err == nil && pNode != nil {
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

// LoadCloud139CredentialsFromDB 从 Cloud139Credentials 与 Storages(type=="u139")
// 合并加载移动云盘凭据并原子热注入运行期 cloud139.Client。
func LoadCloud139CredentialsFromDB(ctx context.Context, database *db.DB, cli *cloud139.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	allowAnyHost := cli.AllowAnyHost()

	var stored cloud139.Credential
	if raw, ok, err := database.GetConfig(ctx, cloud139CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.Authorization) {
		stored.Authorization = ""
	}
	stored.Mode = cloud139.NormalizeMode(string(stored.Mode))
	stored.RootID = cloud139.NormalizeRootIDForMode(stored.Mode, stored.RootID)
	if strings.TrimSpace(stored.APIHost) != "" {
		if valid, verr := cloud139.ValidateAPIHost(stored.APIHost, allowAnyHost); verr == nil {
			stored.APIHost = valid
		} else {
			stored.APIHost = ""
		}
	}

	// 仅从 Storages 中选定的唯一主 u139 实例合并配置，避免多实例字段互串。
	if rawStorages, ok, err := database.GetConfig(ctx, "Storages"); err == nil && ok && rawStorages != nil {
		if b, err := json.Marshal(rawStorages); err == nil {
			var list []map[string]any
			if json.Unmarshal(b, &list) == nil {
				primaryIdx, firstIdx, _ := selectPrimaryCloud139StorageIndex(list)
				targetIdx := primaryIdx
				if targetIdx < 0 {
					targetIdx = firstIdx
				}
				if targetIdx >= 0 {
					if cfgMap, _ := list[targetIdx]["config"].(map[string]any); cfgMap != nil {
						_, authVal, isPlain, _ := extractCloud139AuthField(cfgMap)
						if isPlain {
							normAuth := cloud139.NormalizeAuthorization(authVal)
							if normAuth != stored.Authorization {
								// 换了新凭据时清空旧路由缓存，强制按新账号探测
								stored.APIHost = ""
							}
							stored.Authorization = normAuth
						}
						if modeStr := cloudStrVal(cfgMap["mode"]); modeStr != "" {
							normMode := cloud139.NormalizeMode(modeStr)
							if normMode != stored.Mode {
								stored.APIHost = ""
								stored.RootID = ""
							}
							stored.Mode = normMode
						}
						if rootID := cloudStrVal(cfgMap["root_id"]); isCompatibleCloud139RootID(stored.Mode, rootID) {
							stored.RootID = rootID
						}
						stored.RootID = cloud139.NormalizeRootIDForMode(stored.Mode, stored.RootID)
						if apiHost := cloudStrVal(cfgMap["api_host"]); apiHost != "" && stored.APIHost == "" {
							if valid, verr := cloud139.ValidateAPIHost(apiHost, allowAnyHost); verr == nil {
								stored.APIHost = valid
							}
						}
					}
				}
			}
		}
	}

	cli.SyncCredential(stored)
	apiQPS, downURLQPS := loadRawMultiCloudRateLimitsFromDB(ctx, database)
	cli.SetRateLimits(apiQPS, downURLQPS)
}

// PersistCloud139CredentialToDB 将续期或探测路由后的移动云盘凭据持久化至 Cloud139Credentials 与 Storages。
func PersistCloud139CredentialToDB(database *db.DB, cred cloud139.Credential) {
	if database == nil || isMaskedCloudSecret(cred.Authorization) {
		return
	}
	ctx := context.Background()
	cred.Authorization = cloud139.NormalizeAuthorization(cred.Authorization)
	cred.Mode = cloud139.NormalizeMode(string(cred.Mode))
	cred.RootID = cloud139.NormalizeRootIDForMode(cred.Mode, cred.RootID)
	if strings.TrimSpace(cred.APIHost) != "" {
		if valid, verr := cloud139.ValidateAPIHost(cred.APIHost, false); verr == nil {
			cred.APIHost = valid
		} else {
			cred.APIHost = ""
		}
	}
	_ = database.SetConfig(ctx, cloud139CredsConfigKey, cred)
	syncCloud139ToStorages(ctx, database, cred)
}

// DeleteCloud139CredentialsFromDB 显式清除数据库中的移动云盘凭据，同步清理 Cloud139Credentials 与
// Storages(u139) 中的 authorization/auth/token/api_host，保留存储实例与 mode/root_id 配置。
func DeleteCloud139CredentialsFromDB(ctx context.Context, database *db.DB) error {
	if database == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()

	if err := database.SetConfig(ctx, cloud139CredsConfigKey, cloud139.Credential{}); err != nil {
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
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		for _, field := range []string{"authorization", "auth", "token", "api_host"} {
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

// BackfillCloud139CredentialsToStorages 在用户保存 Storages 时：
// 1. 清理所有 u139 条目中不合法的 api_host（阻断 SSRF 与明文 HTTP 注入）；
// 2. 仅对唯一主 u139 条目执行脱敏回填与凭据同步，支持 authorization/auth/token 别名不覆盖；
// 3. 换号或切模式时同步清除 Storages 与 Cloud139Credentials 中的旧 api_host（切模式同步重置 RootID）；
// 4. 严禁将主条目凭据串号写入其他空凭据 u139 实例。
func BackfillCloud139CredentialsToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	var stored cloud139.Credential
	if raw, ok, err := database.GetConfig(ctx, cloud139CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if isMaskedCloudSecret(stored.Authorization) {
		stored.Authorization = ""
	}
	if strings.TrimSpace(stored.APIHost) != "" {
		if valid, verr := cloud139.ValidateAPIHost(stored.APIHost, false); verr == nil {
			stored.APIHost = valid
		} else {
			stored.APIHost = ""
		}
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

	changed := false
	// 第一步：全量净化所有 u139 条目的 api_host，阻断任意非官方/明文 HTTP host 落库。
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		if rawHost := cloudStrVal(cfgMap["api_host"]); rawHost != "" {
			if valid, verr := cloud139.ValidateAPIHost(rawHost, false); verr == nil {
				if rawHost != valid {
					cfgMap["api_host"] = valid
					changed = true
				}
			} else {
				delete(cfgMap, "api_host")
				changed = true
			}
			list[i] = item
		}
	}

	primaryIdx, _, u139Count := selectPrimaryCloud139StorageIndex(list)
	if primaryIdx >= 0 {
		item := list[primaryIdx]
		cfgMap, _ := item["config"].(map[string]any)
		if cfgMap == nil {
			cfgMap = make(map[string]any)
			item["config"] = cfgMap
		}
		authKey, authVal, isPlain, isMasked := extractCloud139AuthFieldForBackfill(cfgMap, stored.Authorization)
		modeStr := cloudStrVal(cfgMap["mode"])
		rootID := cloudStrVal(cfgMap["root_id"])

		if isPlain {
			// 若用户通过 auth/token 别名提交了新明文凭据，清理其余别名中残留的空值、脱敏占位或旧凭据，
			// 防止 LoadCloud139CredentialsFromDB 按优先级读回旧的 authorization。
			for _, otherKey := range cloud139AuthFieldAliases {
				if otherKey == authKey {
					continue
				}
				if rawOther, exists := cfgMap[otherKey]; exists {
					s := cloudStrVal(rawOther)
					if s == "" || isMaskedCloudPlaceholder(s) ||
						(stored.Authorization != "" && cloud139.NormalizeAuthorization(s) == stored.Authorization) {
						delete(cfgMap, otherKey)
						changed = true
					}
				}
			}
			normAuth := cloud139.NormalizeAuthorization(authVal)
			hadPrevAuth := stored.Authorization != ""
			switchedAuth := hadPrevAuth && normAuth != stored.Authorization
			prevMode := cloud139.NormalizeMode(string(stored.Mode))
			nextMode := prevMode
			if modeStr != "" {
				nextMode = cloud139.NormalizeMode(modeStr)
			}
			switchedMode := hadPrevAuth && modeStr != "" && nextMode != prevMode

			if switchedAuth || switchedMode {
				// 换号或切模式必须同时清掉 Storages 中残留的旧账号/旧模式 api_host，防止后续 Load 重新回流。
				stored.APIHost = ""
				if _, exists := cfgMap["api_host"]; exists {
					delete(cfgMap, "api_host")
					changed = true
				}
				if switchedMode {
					stored.RootID = ""
				}
			}
			stored.Authorization = normAuth
			stored.Mode = nextMode
			if isCompatibleCloud139RootID(stored.Mode, rootID) {
				stored.RootID = rootID
			} else {
				stored.RootID = cloud139.NormalizeRootIDForMode(stored.Mode, stored.RootID)
			}
			if !switchedAuth && !switchedMode && stored.APIHost == "" {
				if h := cloudStrVal(cfgMap["api_host"]); h != "" {
					if valid, verr := cloud139.ValidateAPIHost(h, false); verr == nil {
						stored.APIHost = valid
					}
				}
			}
			if _, phone, _, expMs, perr := cloud139.ParseAuthorization(normAuth); perr == nil {
				stored.Phone = phone
				stored.ExpiresAt = expMs
			}
			_ = database.SetConfig(ctx, cloud139CredsConfigKey, stored)
		} else if stored.Authorization != "" {
			if isMasked {
				cfgMap[authKey] = stored.Authorization
				changed = true
			} else if u139Count == 1 {
				cfgMap["authorization"] = stored.Authorization
				changed = true
			}
			if modeStr != "" {
				nextMode := cloud139.NormalizeMode(modeStr)
				prevMode := cloud139.NormalizeMode(string(stored.Mode))
				if nextMode != prevMode {
					stored.Mode = nextMode
					stored.APIHost = ""
					stored.RootID = cloud139.NormalizeRootIDForMode(nextMode, rootID)
					if _, exists := cfgMap["api_host"]; exists {
						delete(cfgMap, "api_host")
						changed = true
					}
					_ = database.SetConfig(ctx, cloud139CredsConfigKey, stored)
				}
			} else if stored.Mode != "" {
				cfgMap["mode"] = string(stored.Mode)
				changed = true
			}
		}
		list[primaryIdx] = item
	}

	if changed {
		_ = database.SetConfig(ctx, "Storages", list)
	}
}

func syncCloud139ToStorages(ctx context.Context, database *db.DB, cred cloud139.Credential) {
	if database == nil {
		return
	}
	cloud139StoragesMu.Lock()
	defer cloud139StoragesMu.Unlock()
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

	credPhone := strings.TrimSpace(cred.Phone)
	if credPhone == "" && cred.Authorization != "" {
		if _, p, _, _, perr := cloud139.ParseAuthorization(cred.Authorization); perr == nil {
			credPhone = p
		}
	}
	validAPIHost := ""
	if strings.TrimSpace(cred.APIHost) != "" {
		if v, verr := cloud139.ValidateAPIHost(cred.APIHost, false); verr == nil {
			validAPIHost = v
		}
	}

	// 仅同步到归属同一账号的 u139 条目（或唯一 u139 条目），杜绝多实例串号覆盖。
	targetIdx := -1
	u139Count := 0
	onlyU139Idx := -1
	for i, item := range list {
		if NormalizeCloudStorageSlug(cloudStrVal(item["type"])) != "u139" {
			continue
		}
		u139Count++
		onlyU139Idx = i
		cfgMap, _ := item["config"].(map[string]any)
		_, authVal, isPlain, _ := extractCloud139AuthField(cfgMap)
		if !isPlain {
			continue
		}
		norm := cloud139.NormalizeAuthorization(authVal)
		if cred.Authorization != "" && norm == cred.Authorization {
			targetIdx = i
			break
		}
		if credPhone != "" {
			if _, p, _, _, perr := cloud139.ParseAuthorization(norm); perr == nil && p == credPhone {
				targetIdx = i
				break
			}
		}
	}
	if targetIdx < 0 && u139Count == 1 {
		targetIdx = onlyU139Idx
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
	authKey, _, _, _ := extractCloud139AuthField(cfgMap)
	if authKey == "" {
		authKey = "authorization"
	}
	updated := false
	if cred.Authorization != "" && cloudStrVal(cfgMap[authKey]) != cred.Authorization {
		cfgMap[authKey] = cred.Authorization
		updated = true
	}
	if validAPIHost != "" && cloudStrVal(cfgMap["api_host"]) != validAPIHost {
		cfgMap["api_host"] = validAPIHost
		updated = true
	}
	if cred.Mode != "" && cloudStrVal(cfgMap["mode"]) == "" {
		cfgMap["mode"] = string(cred.Mode)
		updated = true
	}
	list[targetIdx] = item
	if updated {
		_ = database.SetConfig(ctx, "Storages", list)
	}
}
