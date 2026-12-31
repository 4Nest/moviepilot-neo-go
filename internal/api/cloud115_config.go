package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

const (
	cloud115CredsConfigKey      = "Cloud115Credentials"
	cloud115GuardStateConfigKey = "Cloud115GuardState"
	// defaultGuangyaRateQPS 对应光鸭云盘生产默认 500ms 间隔（2.0 QPS），用于多云限速清空/设 0 热更新恢复默认。
	defaultGuangyaRateQPS = 2.0
)

// cloud115CredsMu 串行化对 systemconfig["Cloud115Credentials"] 与 Storages(u115) 凭据的读改写，避免并发互相覆盖。
var cloud115CredsMu sync.Mutex

type persistedCloud115Credentials struct {
	OpenAPI cloud115.OpenAPICredential `json:"openapi"`
	Cookies map[string]string          `json:"cookies,omitempty"` // app -> cookie
}

func isMaskedCloudSecret(s string) bool {
	trimmed := strings.TrimSpace(s)
	return trimmed == "" || isMaskedCloudPlaceholder(trimmed)
}

func cloudStrVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func firstNonEmptyCloudStr(vals ...string) string {
	for _, v := range vals {
		if !isMaskedCloudSecret(v) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// LoadCloud115CredentialsFromDB 从数据库 Cloud115Credentials 与 Storages(type=="u115")
// 合并加载 115 双通道凭证并原子热注入运行期 Cloud115 客户端。
func LoadCloud115CredentialsFromDB(ctx context.Context, database *db.DB, cli *cloud115.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var stored persistedCloud115Credentials
	if raw, ok, err := database.GetConfig(ctx, cloud115CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}

	cookieByApp := make(map[cloud115.CookieChannelApp]string)
	for appKey, ck := range stored.Cookies {
		if isMaskedCloudSecret(ck) {
			continue
		}
		cookieByApp[normalizeCookieApp(appKey)] = strings.TrimSpace(ck)
	}
	openAPI := stored.OpenAPI
	if isMaskedCloudSecret(openAPI.AccessToken) {
		openAPI.AccessToken = ""
	}
	if isMaskedCloudSecret(openAPI.RefreshToken) {
		openAPI.RefreshToken = ""
	}

	// 从 Storages 里的 u115 实例合并用户手动填写的 Cookie / OpenAPI Token
	if rawStorages, ok, err := database.GetConfig(ctx, "Storages"); err == nil && ok && rawStorages != nil {
		if b, err := json.Marshal(rawStorages); err == nil {
			var list []map[string]any
			if json.Unmarshal(b, &list) == nil {
				for _, item := range list {
					if !strings.EqualFold(cloudStrVal(item["type"]), "u115") {
						continue
					}
					cfgMap, _ := item["config"].(map[string]any)
					if cfgMap == nil {
						continue
					}
					if ck := firstNonEmptyCloudStr(cloudStrVal(cfgMap["cookie"]), cloudStrVal(cfgMap["cookies"])); !isMaskedCloudSecret(ck) {
						if app, ok := parseCookieAppStrict(cloudStrVal(cfgMap["cookie_app"])); ok {
							cookieByApp[app] = ck
						} else if !cookieValueExists(cookieByApp, ck) {
							inferred := cloud115.AppWeb
							if _, uidApp, err := cloud115.ParseAndNormalizeCookie(ck); err == nil && uidApp != "" {
								inferred = uidApp
							}
							if _, exists := cookieByApp[inferred]; !exists {
								cookieByApp[inferred] = ck
							}
						}
					}
					if tok := cloudStrVal(cfgMap["access_token"]); !isMaskedCloudSecret(tok) {
						openAPI.AccessToken = tok
					}
					if rtok := cloudStrVal(cfgMap["refresh_token"]); !isMaskedCloudSecret(rtok) {
						openAPI.RefreshToken = rtok
					}
					if appID := cloudStrVal(cfgMap["app_id"]); !isMaskedCloudSecret(appID) {
						openAPI.AppID = appID
					}
				}
			}
		}
	}

	// 兼容旧 env / system setting 中指定的 U115_APP_ID
	if strings.TrimSpace(openAPI.AppID) == "" {
		if rawAppID, ok, err := database.GetConfig(ctx, "U115_APP_ID"); err == nil && ok {
			if s := cloudStrVal(rawAppID); !isMaskedCloudSecret(s) {
				openAPI.AppID = s
			}
		}
	}

	cookies := make([]cloud115.CookieCredential, 0, len(cookieByApp))
	for _, app := range []cloud115.CookieChannelApp{
		cloud115.AppWeb,
		cloud115.AppAndroid,
		cloud115.AppTV,
		cloud115.AppAlipayMini,
	} {
		if ck, ok := cookieByApp[app]; ok && ck != "" {
			cookies = append(cookies, cloud115.CookieCredential{
				ID:     "ck-" + string(app),
				App:    app,
				Cookie: ck,
			})
		}
	}
	cli.SyncCredentials(cookies, &openAPI)
	LoadCloud115RuntimePolicyFromDB(ctx, database, cli)
}

func cloudFloatVal(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return x, true
		}
	case float32:
		if x > 0 {
			return float64(x), true
		}
	case int:
		if x > 0 {
			return float64(x), true
		}
	case int64:
		if x > 0 {
			return float64(x), true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && f > 0 {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil && f > 0 {
			return f, true
		}
	}
	return 0, false
}

func isExplicitZeroFloat(v any) bool {
	switch x := v.(type) {
	case float64:
		return !math.IsNaN(x) && x == 0
	case float32:
		return !math.IsNaN(float64(x)) && x == 0
	case int:
		return x == 0
	case int64:
		return x == 0
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && f == 0 {
			return true
		}
	case string:
		s := strings.TrimSpace(x)
		if s != "" {
			if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && f == 0 {
				return true
			}
		}
	}
	return false
}

// parseCloudRateLimitField 解析 U115StrmConfig 中的 QPS 字段：
// 正数返回 (val, false)；显式设为 0（如 0 / "0"）返回 (0, true) 表示恢复默认速率且不被旧环境变量劫持。
func parseCloudRateLimitField(cfg map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		raw, exists := cfg[k]
		if !exists || raw == nil {
			continue
		}
		if f, ok := cloudFloatVal(raw); ok {
			return f, false
		}
		if isExplicitZeroFloat(raw) {
			return 0, true
		}
	}
	return 0, false
}

func clampCloudQPS(qps float64) float64 {
	if math.IsNaN(qps) || qps <= 0 {
		return 0
	}
	if math.IsInf(qps, 1) || qps > 10 {
		return 10
	}
	if qps < 0.5 {
		return 0.5
	}
	return qps
}

func normalizeCloudChannelPriority(raw string) cloud115.ChannelPriority {
	return cloud115.NormalizeChannelPriority(raw)
}

// syncU115AuthModeToStrmConfig 在 U115_AUTH_MODE 单独更新时将其同步回 U115StrmConfig.channel_priority，
// 确保两种配置入口在运行期与重启后保持严格一致。
func syncU115AuthModeToStrmConfig(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var mode cloud115.ChannelPriority
	for _, k := range []string{"Env:U115_AUTH_MODE", "U115_AUTH_MODE"} {
		if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
			if p := normalizeCloudChannelPriority(cloudStrVal(raw)); p != "" {
				mode = p
				break
			}
		}
	}
	if mode == "" {
		return
	}
	cfg := make(map[string]any)
	if raw, ok, err := database.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &cfg)
		}
	}
	if normalizeCloudChannelPriority(cloudStrVal(cfg["channel_priority"])) == mode {
		return
	}
	cfg["channel_priority"] = string(mode)
	_ = database.SetConfig(ctx, U115StrmConfigKey, sanitizeU115StrmConfigMap(cfg))
}

// LoadCloud115RuntimePolicyFromDB 从 U115StrmConfig 与环境变量同步加载 115 通道优先级、QPS 限流与风控最大冷却上限并热生效。
func LoadCloud115RuntimePolicyFromDB(ctx context.Context, database *db.DB, cli *cloud115.Client) {
	if database == nil || cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		priority            cloud115.ChannelPriority
		apiQPS              float64
		downURLQPS          float64
		explicitAPIZero     bool
		explicitDownURLZero bool
		maxCooldown         time.Duration
		mpPolicy            = cloud115.DefaultMultiPlaybackPolicy()
		mpPolicyUpdated     bool
	)
	if raw, ok, err := database.GetConfig(ctx, "U115StrmConfig"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var cfg map[string]any
			if json.Unmarshal(b, &cfg) == nil && cfg != nil {
				if p := normalizeCloudChannelPriority(cloudStrVal(cfg["channel_priority"])); p != "" {
					priority = p
				} else if p := normalizeCloudChannelPriority(cloudStrVal(cfg["u115_channel_priority"])); p != "" {
					priority = p
				}
				apiQPS, explicitAPIZero = parseCloudRateLimitField(cfg, "api_qps", "u115_api_qps")
				downURLQPS, explicitDownURLZero = parseCloudRateLimitField(cfg, "downurl_qps")
				if mins, ok := cloudFloatVal(cfg["cloudguard_cooldown_min"]); ok {
					if mins < 1 {
						mins = 1
					}
					if mins > 240 {
						mins = 240
					}
					maxCooldown = time.Duration(mins * float64(time.Minute))
				}
				if v, exists := cfg["multi_playback"]; exists {
					if b, ok := coerceFlexBool(v); ok {
						mpPolicy.Enabled = b
						mpPolicyUpdated = true
					}
				}
				if s := strings.TrimSpace(cloudStrVal(cfg["multi_playback_temp_dir"])); s != "" {
					mpPolicy.TempDir = s
					mpPolicyUpdated = true
				}
				if mins, ok := cloudFloatVal(cfg["multi_playback_delete_delay"]); ok {
					if mins < 0 {
						mins = 0
					}
					if mins > 1440 {
						mins = 1440
					}
					mpPolicy.DeleteDelayMin = int(mins)
					mpPolicyUpdated = true
				}
			}
		}
	}
	// 环境变量兜底（当 U115StrmConfig 未显式配置时，依次读取 DB Env:<KEY>/<KEY> 与进程环境变量）
	readEnvStr := func(key string) string {
		for _, k := range []string{"Env:" + key, key} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if s := cloudStrVal(raw); s != "" {
					return s
				}
			}
		}
		return strings.TrimSpace(os.Getenv(key))
	}
	readEnvFloat := func(key string) (float64, bool) {
		for _, k := range []string{"Env:" + key, key} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if f, good := cloudFloatVal(raw); good {
					return f, true
				}
			}
		}
		return 0, false
	}
	if priority == "" {
		priority = normalizeCloudChannelPriority(readEnvStr("U115_AUTH_MODE"))
	}
	if !explicitAPIZero && apiQPS <= 0 {
		if f, ok := readEnvFloat("U115_QPS_LIMIT"); ok {
			apiQPS = f
		}
	}
	if !explicitDownURLZero && downURLQPS <= 0 {
		if f, ok := readEnvFloat("U115_DOWNURL_QPS"); ok {
			downURLQPS = f
		}
	}
	// 限幅防异常值；清空或显式设为 0 时恢复 115 默认速率
	effAPI := clampCloudQPS(apiQPS)
	if effAPI <= 0 {
		effAPI = cloud115.DefaultAPIQPS
	}
	effDownURL := clampCloudQPS(downURLQPS)
	if effDownURL <= 0 {
		effDownURL = cloud115.DefaultDownURLQPS
	}
	cli.UpdateRuntimePolicy(priority, effAPI, effDownURL, maxCooldown)
	if mpPolicyUpdated {
		cli.SetMultiPlaybackPolicy(mpPolicy)
	}
}

// loadRawMultiCloudRateLimitsFromDB 读取原始多云限速配置（已限幅至 [0.5, 10]），
// 某维度未配置或显式设为 0 时返回 0，供支持各自默认速率恢复的调用方使用。
func loadRawMultiCloudRateLimitsFromDB(ctx context.Context, database *db.DB) (apiQPS, downURLQPS float64) {
	if database == nil {
		return 0, 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var explicitAPIZero, explicitDownURLZero bool
	if raw, ok, err := database.GetConfig(ctx, "U115StrmConfig"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var cfg map[string]any
			if json.Unmarshal(b, &cfg) == nil && cfg != nil {
				apiQPS, explicitAPIZero = parseCloudRateLimitField(cfg, "api_qps", "u115_api_qps")
				downURLQPS, explicitDownURLZero = parseCloudRateLimitField(cfg, "downurl_qps")
			}
		}
	}
	readEnvFloat := func(key string) (float64, bool) {
		for _, k := range []string{"Env:" + key, key} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if f, good := cloudFloatVal(raw); good {
					return f, true
				}
			}
		}
		return 0, false
	}
	if !explicitAPIZero && apiQPS <= 0 {
		if f, ok := readEnvFloat("U115_QPS_LIMIT"); ok {
			apiQPS = f
		}
	}
	if !explicitDownURLZero && downURLQPS <= 0 {
		if f, ok := readEnvFloat("U115_DOWNURL_QPS"); ok {
			downURLQPS = f
		}
	}
	return clampCloudQPS(apiQPS), clampCloudQPS(downURLQPS)
}

// LoadMultiCloudRateLimitsFromDB 读取通用云盘请求限速（api_qps 与 downurl_qps），
// 供光鸭云盘等需要显式正值速率的客户端热更新；未配置或设为 0 的维度回落至默认 2.0 QPS，避免旧自定义限速残留。
func LoadMultiCloudRateLimitsFromDB(ctx context.Context, database *db.DB) (apiQPS, downURLQPS float64) {
	apiQPS, downURLQPS = loadRawMultiCloudRateLimitsFromDB(ctx, database)
	if apiQPS <= 0 {
		apiQPS = defaultGuangyaRateQPS
	}
	if downURLQPS <= 0 {
		downURLQPS = defaultGuangyaRateQPS
	}
	return apiQPS, downURLQPS
}

// LoadCloud115GuardStateFromDB 启动时从 systemconfig 恢复尚未过期的 115 冷却状态，防止重启后清零立刻撞风控。
func LoadCloud115GuardStateFromDB(ctx context.Context, database *db.DB, cli *cloud115.Client) {
	if database == nil || cli == nil || cli.QoS() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, ok, err := database.GetConfig(ctx, cloud115GuardStateConfigKey)
	if err != nil || !ok || raw == nil {
		return
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return
	}
	var snap cloud115.PersistedGuardSnapshot
	if json.Unmarshal(b, &snap) == nil {
		cli.QoS().RestoreGuardSnapshot(snap)
	}
}

// PersistCloud115GuardStateToDB 将 115 CloudGuard 全局与分通道冷却快照轻量持久化到 systemconfig。
func PersistCloud115GuardStateToDB(database *db.DB, snap cloud115.PersistedGuardSnapshot) {
	if database == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = database.SetConfig(ctx, cloud115GuardStateConfigKey, snap)
}

// PersistCloud115CookieToDB 将扫码换取到的多端 Cookie 持久化写入数据库，并同步回填至已有 u115 存储配置。
func PersistCloud115CookieToDB(database *db.DB, app cloud115.CookieChannelApp, cookie string) {
	if database == nil {
		return
	}
	cookie = strings.TrimSpace(cookie)
	if isMaskedCloudSecret(cookie) {
		return
	}
	cloud115CredsMu.Lock()
	defer cloud115CredsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stored persistedCloud115Credentials
	if raw, ok, err := database.GetConfig(ctx, cloud115CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	if stored.Cookies == nil {
		stored.Cookies = make(map[string]string)
	}
	normApp := normalizeCookieApp(string(app))
	stored.Cookies[string(normApp)] = cookie
	_ = database.SetConfig(ctx, cloud115CredsConfigKey, stored)

	// 同步回填至 Storages 中已有 u115 实例的 config.cookie，保证编辑存储时可见已配置状态
	_ = syncCredentialToU115Storage(ctx, database, func(cfg map[string]any) {
		cfg["cookie"] = cookie
		cfg["cookie_app"] = string(normApp)
		delete(cfg, "cookies")
	})
}

// DeleteCloud115CookiesFromDB 显式删除数据库中指定终端槽位（或全部：app 为空或 "all"）的 115 Cookie 凭证，
// 同时清理 Cloud115Credentials.cookies 与 Storages(u115).config.cookie/cookies/cookie_app，保留 OpenAPI 凭证完好。
func DeleteCloud115CookiesFromDB(ctx context.Context, database *db.DB, app cloud115.CookieChannelApp) (removedApps []string, remainingApps []string, err error) {
	if database == nil {
		return nil, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rawApp := strings.ToLower(strings.TrimSpace(string(app)))
	clearAll := rawApp == "" || rawApp == "all"
	var targetApp cloud115.CookieChannelApp
	if !clearAll {
		switch rawApp {
		case string(cloud115.AppWeb):
			targetApp = cloud115.AppWeb
		case string(cloud115.AppAndroid):
			targetApp = cloud115.AppAndroid
		case string(cloud115.AppTV):
			targetApp = cloud115.AppTV
		case string(cloud115.AppAlipayMini):
			targetApp = cloud115.AppAlipayMini
		default:
			return nil, nil, fmt.Errorf("不支持的 115 Cookie 终端类型: %s", rawApp)
		}
	}

	cloud115CredsMu.Lock()
	defer cloud115CredsMu.Unlock()

	var stored persistedCloud115Credentials
	if raw, ok, gerr := database.GetConfig(ctx, cloud115CredsConfigKey); gerr != nil {
		return nil, nil, gerr
	} else if ok && raw != nil {
		if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}

	removedSet := make(map[cloud115.CookieChannelApp]struct{})
	nextCookies := make(map[string]string)
	for k, v := range stored.Cookies {
		if isMaskedCloudSecret(v) {
			continue
		}
		norm := normalizeCookieApp(k)
		if clearAll || norm == targetApp {
			removedSet[norm] = struct{}{}
			continue
		}
		nextCookies[string(norm)] = strings.TrimSpace(v)
	}
	if len(nextCookies) == 0 {
		stored.Cookies = nil
	} else {
		stored.Cookies = nextCookies
	}
	if serr := database.SetConfig(ctx, cloud115CredsConfigKey, stored); serr != nil {
		return nil, nil, serr
	}

	appOrder := []cloud115.CookieChannelApp{
		cloud115.AppWeb,
		cloud115.AppAndroid,
		cloud115.AppTV,
		cloud115.AppAlipayMini,
	}
	var fallbackApp, fallbackCookie string
	for _, a := range appOrder {
		if ck, ok := nextCookies[string(a)]; ok && ck != "" {
			remainingApps = append(remainingApps, string(a))
			if fallbackCookie == "" {
				fallbackApp = string(a)
				fallbackCookie = ck
			}
		}
	}

	// 同步清理 Storages 中已有 u115 实例的 cookie/cookies/cookie_app，杜绝双源残留复活
	if serr := syncCredentialToU115Storage(ctx, database, func(cfg map[string]any) {
		existingCookie := firstNonEmptyCloudStr(cloudStrVal(cfg["cookie"]), cloudStrVal(cfg["cookies"]))
		existingApp := normalizeCookieApp(cloudStrVal(cfg["cookie_app"]))
		if existingCookie != "" && (clearAll || existingApp == targetApp) {
			removedSet[existingApp] = struct{}{}
		}
		if fallbackCookie == "" {
			delete(cfg, "cookie")
			delete(cfg, "cookies")
			delete(cfg, "cookie_app")
			return
		}
		if clearAll || existingApp == targetApp || existingCookie == "" {
			cfg["cookie"] = fallbackCookie
			cfg["cookie_app"] = fallbackApp
			delete(cfg, "cookies")
		}
	}); serr != nil {
		return nil, nil, serr
	}

	for _, a := range appOrder {
		if _, ok := removedSet[a]; ok {
			removedApps = append(removedApps, string(a))
		}
	}
	return removedApps, remainingApps, nil
}

// PersistCloud115OpenAPIToDB 将 PKCE 换取或刷新的 OpenAPI 令牌持久化写入数据库，并回填至已有 u115 存储配置。
func PersistCloud115OpenAPIToDB(database *db.DB, cred cloud115.OpenAPICredential) {
	if database == nil {
		return
	}
	if isMaskedCloudSecret(cred.AccessToken) && isMaskedCloudSecret(cred.RefreshToken) {
		return
	}
	cloud115CredsMu.Lock()
	defer cloud115CredsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stored persistedCloud115Credentials
	if raw, ok, err := database.GetConfig(ctx, cloud115CredsConfigKey); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &stored)
		}
	}
	stored.OpenAPI = cred
	_ = database.SetConfig(ctx, cloud115CredsConfigKey, stored)

	_ = syncCredentialToU115Storage(ctx, database, func(cfg map[string]any) {
		if !isMaskedCloudSecret(cred.AccessToken) {
			cfg["access_token"] = strings.TrimSpace(cred.AccessToken)
		}
		if !isMaskedCloudSecret(cred.RefreshToken) {
			cfg["refresh_token"] = strings.TrimSpace(cred.RefreshToken)
		}
		if !isMaskedCloudSecret(cred.AppID) {
			cfg["app_id"] = strings.TrimSpace(cred.AppID)
		}
	})
}

// BackfillCloud115CredentialsToStorages 在新增/保存 Storages 时，将已通过 OAuth/扫码落库的
// Cloud115Credentials 自动补填至缺少凭据的 u115 存储条目（不覆盖用户手动输入的明文值）。
func BackfillCloud115CredentialsToStorages(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	cloud115CredsMu.Lock()
	defer cloud115CredsMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	rawCreds, ok, err := database.GetConfig(ctx, cloud115CredsConfigKey)
	if err != nil || !ok || rawCreds == nil {
		return
	}
	b, err := json.Marshal(rawCreds)
	if err != nil {
		return
	}
	var stored persistedCloud115Credentials
	if json.Unmarshal(b, &stored) != nil {
		return
	}

	var firstCookieApp, firstCookieVal string
	for _, app := range []string{
		string(cloud115.AppWeb),
		string(cloud115.AppAndroid),
		string(cloud115.AppTV),
		string(cloud115.AppAlipayMini),
	} {
		if ck := strings.TrimSpace(stored.Cookies[app]); !isMaskedCloudSecret(ck) {
			firstCookieApp = app
			firstCookieVal = ck
			break
		}
	}

	_ = syncCredentialToU115Storage(ctx, database, func(cfg map[string]any) {
		if isMaskedCloudSecret(cloudStrVal(cfg["access_token"])) && !isMaskedCloudSecret(stored.OpenAPI.AccessToken) {
			cfg["access_token"] = strings.TrimSpace(stored.OpenAPI.AccessToken)
		}
		if isMaskedCloudSecret(cloudStrVal(cfg["refresh_token"])) && !isMaskedCloudSecret(stored.OpenAPI.RefreshToken) {
			cfg["refresh_token"] = strings.TrimSpace(stored.OpenAPI.RefreshToken)
		}
		if isMaskedCloudSecret(cloudStrVal(cfg["app_id"])) && !isMaskedCloudSecret(stored.OpenAPI.AppID) {
			cfg["app_id"] = strings.TrimSpace(stored.OpenAPI.AppID)
		}
		if isMaskedCloudSecret(cloudStrVal(cfg["cookie"])) && firstCookieVal != "" {
			cfg["cookie"] = firstCookieVal
			if _, ok := parseCookieAppStrict(cloudStrVal(cfg["cookie_app"])); !ok {
				cfg["cookie_app"] = firstCookieApp
			}
		}
	})
}

func syncCredentialToU115Storage(ctx context.Context, database *db.DB, mutate func(cfg map[string]any)) error {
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
	for i := range list {
		if !strings.EqualFold(cloudStrVal(list[i]["type"]), "u115") {
			continue
		}
		cfgMap, _ := list[i]["config"].(map[string]any)
		if cfgMap == nil {
			cfgMap = make(map[string]any)
			list[i]["config"] = cfgMap
		}
		mutate(cfgMap)
		updated = true
	}
	if updated {
		return database.SetConfig(ctx, "Storages", list)
	}
	return nil
}

func parseCookieAppStrict(raw string) (cloud115.CookieChannelApp, bool) {
	switch cloud115.CookieChannelApp(strings.ToLower(strings.TrimSpace(raw))) {
	case cloud115.AppWeb:
		return cloud115.AppWeb, true
	case cloud115.AppAndroid:
		return cloud115.AppAndroid, true
	case cloud115.AppTV:
		return cloud115.AppTV, true
	case cloud115.AppAlipayMini:
		return cloud115.AppAlipayMini, true
	default:
		return "", false
	}
}

func cookieValueExists(cookieByApp map[cloud115.CookieChannelApp]string, ck string) bool {
	target := strings.TrimSpace(ck)
	if target == "" {
		return false
	}
	for _, existing := range cookieByApp {
		if strings.TrimSpace(existing) == target {
			return true
		}
	}
	return false
}

func normalizeCookieApp(raw string) cloud115.CookieChannelApp {
	if app, ok := parseCookieAppStrict(raw); ok {
		return app
	}
	return cloud115.AppWeb
}

// LoadCloud115CD2FromDB 从 Env:U115_CD2_* / U115_CD2_* / 进程环境变量加载 CD2 通道并热更新到 115 客户端。
// 启用规则：U115_CD2_ENABLED 显式控制；未显式设置时，只要配置了 ADDR 或 TOKEN 即启用（缺参数由 UpdateCD2 报错并记日志）。
// 典型配置：U115_CD2_ADDR=127.0.0.1:19798、U115_CD2_TOKEN=<CD2 api_tokens.json 的 key>、U115_CD2_ROOT=/115open。
func LoadCloud115CD2FromDB(ctx context.Context, database *db.DB, cli *cloud115.Client) {
	if cli == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	readEnv := func(key string) string {
		if database != nil {
			for _, k := range []string{"Env:" + key, key} {
				if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
					if s := cloudStrVal(raw); s != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
		return strings.TrimSpace(os.Getenv(key))
	}
	addr := readEnv("U115_CD2_ADDR")
	token := readEnv("U115_CD2_TOKEN")
	root := readEnv("U115_CD2_ROOT")
	directLink := cloud115.NormalizeCD2DirectLink(readEnv("U115_CD2_DIRECT_LINK"))
	enabled := token != "" || addr != ""
	if raw := readEnv("U115_CD2_ENABLED"); raw != "" {
		if b, ok := coerceFlexBool(raw); ok {
			enabled = b
		} else {
			enabled = true
		}
	}
	cli.UpdateCD2(cloud115.CD2Config{
		Enabled:    enabled,
		Addr:       addr,
		Token:      token,
		Root:       root,
		DirectLink: directLink,
	})
}
