import { ApiError, api } from '@/lib/api/client'
import { attachResponseRevisionMeta, getResponseRevisionMeta } from '@/lib/api/responseMeta'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import type { WorkflowItem } from '@/lib/api/types'
import type { PluginTrustLevel } from '@/plugin-runtime/hostBridge'
import { OFFICIAL_BUILTIN_PLUGINS } from '@/plugin-runtime/resolvePluginUrl'

export type PluginGrantStatus = 'granted' | 'pending_grant' | 'pending' | 'partial' | 'none'
export type PluginPermissionRiskLevel = 'low' | 'medium' | 'high' | 'critical'

export interface PluginWorkflowReference {
  workflow_id: string | number
  workflow_name: string
  node_id?: string
  node_name?: string
  action_type: string
}

export interface PluginPermissionDescriptor {
  permission: string
  name: string
  description: string
  risk: PluginPermissionRiskLevel
  high_risk: boolean
  is_new?: boolean
  granted?: boolean
}

/**
 * 归一化后的已安装插件模型，100% 对齐 internal/pluginhost.PluginDetail 与历史字段。
 */
export interface InstalledPlugin {
  id: string
  name: string
  description: string
  version: string
  author: string
  author_url?: string
  publisher?: string
  registry_id?: string
  icon?: string
  enabled: boolean
  running: boolean
  health: 'healthy' | 'degraded' | 'circuit_open' | 'stopped'
  state_raw: string
  render_mode: string
  esm_entry?: string
  esm_css?: string | string[]
  iframe_entry?: string
  mount_protocol?: string
  ui_esm_authorized?: boolean
  ui_esm_blocked?: boolean
  assets_version?: string
  trust_level: PluginTrustLevel
  grant_status: PluginGrantStatus
  permissions: string[]
  granted_permissions: string[]
  pending_permissions: string[]
  missing_binaries: string[]
  can_rollback: boolean
  backup_versions: string[]
  hooks: string[]
  last_error?: string
  consecutive_crashes?: number
  workflow_refs?: PluginWorkflowReference[]
  config_revision?: string
  config_etag?: string
}

export const PLUGIN_CONFIG_CONFLICT_MESSAGE = '插件配置已被其他来源更新，请刷新最新配置后再保存'

export interface PluginConfigSaveOptions {
  revision?: string
  ifMatch?: string
}

export interface PluginConfigSaveResult {
  success: boolean
  message?: string
  config_revision?: string
  etag?: string
}

/**
 * 判断错误是否为插件配置 CAS 冲突（HTTP 412 Precondition Failed）。
 */
export function isPluginConfigConflictError(err: unknown): err is ApiError {
  if (typeof ApiError === 'function' && err instanceof ApiError) {
    return err.status === 412
  }
  return Boolean(err && typeof err === 'object' && (err as { status?: unknown }).status === 412)
}

/**
 * 将 revision 或 ETag 归一化为标准 HTTP If-Match 头值：
 * - 纯十进制版本号格式化为 `"cfg-rev-<rev>"` 以符合 RFC 9110；
 * - 已有双引号 / `W/` 前缀 / `*` 或其他非标准值原样透传，由服务端严格校验。
 */
export function formatConfigIfMatch(revisionOrEtag?: string): string | undefined {
  const raw = (revisionOrEtag || '').trim()
  if (!raw) return undefined
  if (raw === '*' || raw.startsWith('"') || /^w\//i.test(raw)) {
    return raw
  }
  if (/^\d+$/.test(raw)) {
    return `"cfg-rev-${raw}"`
  }
  if (/^cfg-rev-\d+$/i.test(raw)) {
    return `"${raw.toLowerCase()}"`
  }
  return raw
}

export interface PluginRegistrySource {
  id: string
  name: string
  url: string
  enabled: boolean
  builtin?: boolean
  trust_level?: PluginTrustLevel
  public_key?: string
  last_fetched_at?: string
  last_error?: string
}

export interface PluginRegistryFetchStatus {
  registry_id: string
  registry_name: string
  url: string
  trust_level: PluginTrustLevel
  fetched_via_proxy: boolean
  verified: boolean
  plugin_count: number
  error?: string
}

export interface PluginRegistriesPayload {
  registries: PluginRegistrySource[]
  download_proxy: string
  effective_download_proxy?: string
  download_proxy_source?: string
}

export interface PluginCatalogEntry {
  id: string
  name: string
  description: string
  author: string
  publisher?: string
  version: string
  icon?: string
  homepage?: string
  author_url?: string
  registry_id: string
  registry_name: string
  trust_level: PluginTrustLevel
  fetched_via_proxy: boolean
  compatible: boolean
  compat_reason?: string
  platform_supported: boolean
  min_core_version?: string
  max_core_version?: string
  installed: boolean
  installed_version?: string
  upgradable: boolean
  permissions: string[]
  permission_risks?: PluginPermissionDescriptor[]
  added_permissions?: string[]
  added_risks?: PluginPermissionDescriptor[]
  current_granted?: string[]
  requires_binaries?: string[]
  package_url?: string
  sha256?: string
  updated_at?: string
}

export interface PluginCatalogResponse {
  platform?: string
  core_version?: string
  download_proxy?: string
  registries: PluginRegistryFetchStatus[]
  items: PluginCatalogEntry[]
  fetched_via_proxy: boolean
  warnings?: string[]
}

export interface PluginInstallInspectRequest {
  plugin_id?: string
  registry_id?: string
  version?: string
  package_url?: string
}

export interface PluginInstallInspectResult {
  plugin_id: string
  name: string
  description?: string
  author?: string
  publisher?: string
  version: string
  current_version?: string
  is_upgrade: boolean
  trust_level: PluginTrustLevel
  registry_id?: string
  registry_name?: string
  fetched_via_proxy?: boolean
  compatible: boolean
  compat_reason?: string
  platform?: string
  platform_supported: boolean
  min_core_version?: string
  max_core_version?: string
  api_version?: number
  permissions: PluginPermissionDescriptor[]
  declared_permissions: string[]
  existing_permissions: string[]
  added_permissions: string[]
  missing_binaries: string[]
  upload_token?: string
  warnings?: string[]
}

export type PluginDiscoveryDiagnosticCode =
  | 'incompatible_manifest'
  | 'missing_manifest'
  | 'invalid_manifest'
  | 'unsafe_manifest_path'
  | 'namespace_conflict'
  | (string & {})

export interface PluginDiscoveryDiagnostic {
  directory: string
  code: PluginDiscoveryDiagnosticCode
  expected: string
  detected: string[]
  reason: string
  suggestion?: string
  detected_at?: string
}

export interface PluginInstallRequest {
  plugin_id: string
  registry_id?: string
  version?: string
  confirmed_permissions: string[]
  granted_permissions?: string[]
  allow_partial_grants?: boolean
  upload_token?: string
}

const OFFICIAL_BUILTIN_IDS = OFFICIAL_BUILTIN_PLUGINS

// 100% 对齐 pkg/pluginsdk/manifest.go knownStaticPermRisks
const BUILTIN_PERMISSION_CATALOG: Record<
  string,
  { name: string; description: string; risk: PluginPermissionRiskLevel; high_risk?: boolean }
> = {
  'kv:read': {
    name: '读取插件私有键值',
    description: '读取插件自身隔离命名空间内的键值数据。',
    risk: 'low',
  },
  'kv:write': {
    name: '写入插件私有键值',
    description: '写入或删除插件自身隔离命名空间内的键值数据。',
    risk: 'low',
  },
  'config:read': {
    name: '读取插件配置',
    description: '读取当前插件自身的持久化配置项。',
    risk: 'low',
  },
  'config:write': {
    name: '修改插件配置',
    description: '保存或更新当前插件自身的持久化配置项。',
    risk: 'low',
  },
  'downloader:read': {
    name: '读取下载器状态',
    description: '读取 qBittorrent / Transmission 的任务列表、做种与磁盘空间快照。',
    risk: 'low',
  },
  'downloader:write': {
    name: '操作下载器（含删种）',
    description: '高危：可向下载器发起删除种子甚至删除源文件的不可逆操作。',
    risk: 'high',
    high_risk: true,
  },
  'mediaserver:read': {
    name: '读取媒体服信息',
    description: '读取 Emby / Jellyfin / Plex 媒体库及用户只读摘要（不暴露 API Key）。',
    risk: 'low',
  },
  'mediaserver:write': {
    name: '修改媒体服与触发刷新',
    description: '可触发媒体库局部/全局刷新或管理媒体服用户策略（API Key 留在宿主）。',
    risk: 'medium',
  },
  'transfer:read': {
    name: '读取整理历史与安全索引',
    description: '按游标读取媒体整理历史记录及 115 上云安全锁状态。',
    risk: 'low',
  },
  'transfer:write': {
    name: '删除整理历史记录',
    description: '高危：可删除整理历史记录；如需联动删除源或目标文件，还必须同时获得 storage:delete 权限。',
    risk: 'high',
    high_risk: true,
  },
  'notify:read': {
    name: '读取系统通知事件',
    description: '订阅宿主发出的 notice.message 系统通知内容（含通知标题、正文与接收用户标识）。',
    risk: 'medium',
  },
  'notify:send': {
    name: '发送与编辑系统通知',
    description: '通过宿主已配置的通知渠道发送或原地编辑消息卡片。',
    risk: 'medium',
  },
  'subscribe:read': {
    name: '读取订阅列表',
    description: '查询系统或用户的影视订阅列表。',
    risk: 'low',
  },
  'subscribe:write': {
    name: '创建与删除订阅',
    description: '代表系统提交正式订阅、归档订阅历史或删除用户订阅。',
    risk: 'medium',
  },
  'user:read': {
    name: '读取本地用户列表',
    description: '读取 MoviePilot NEO GO 本地用户摘要（不含密码哈希）。',
    risk: 'low',
  },
  'user:write': {
    name: '修改本地用户',
    description: '高危：可启停、改名迁移或删除非超管本地用户。',
    risk: 'high',
    high_risk: true,
  },
  'event:emit': {
    name: '发布系统事件',
    description: '向宿主内部事件总线广播标准业务事件。',
    risk: 'medium',
  },
  'storage:read': {
    name: '读取媒体库与存储文件',
    description: '列出已配置媒体库根目录下的文件，并支持流式 Range 读取或 115 短时流（不暴露凭据）。',
    risk: 'low',
  },
  'storage:write': {
    name: '写入媒体库附属文件',
    description: '高危：可在已配置媒体库根目录内写入字幕、封面与 NFO（白名单扩展名且 ≤ 20MB）。',
    risk: 'high',
    high_risk: true,
  },
  'storage:delete': {
    name: '删除已授权存储文件与目录',
    description: '高危：可在宿主已授权下载/媒体/转移根目录内执行受控文件或目录删除，或随整理记录联动删除源/目标文件（独立高危权限，绝不默认授予也不由 storage:write 隐式包含）。',
    risk: 'high',
    high_risk: true,
  },
  'storage:move': {
    name: '受控移动本地存储文件与目录',
    description: '高危：可在宿主已配置的下载根目录与整理/监控目录根之间受控移动本地文件或目录（支持 dry-run、同盘防覆盖 rename 与跨盘校验复制替换；独立高危权限，绝不默认授予也不由 storage:write 或 storage:delete 隐式包含）。',
    risk: 'high',
    high_risk: true,
  },
  'media:recognize': {
    name: '调用媒体名称识别',
    description: '调用宿主 NeoLex v2 媒体解析引擎识别文件名与路径。',
    risk: 'low',
  },
  'metadata:read': {
    name: '查询元数据缓存',
    description: '复用宿主 TMDB 缓存与代理查询影视元数据（不暴露 API Key）。',
    risk: 'low',
  },
  'net:fetch': {
    name: '外发公网 HTTP 请求',
    description: '通过宿主受 SSRF 保护的外网代发网关向公网地址发起 HTTP 请求（支持自定义方法、请求头与请求体，不携带站点 Cookie）。',
    risk: 'medium',
  },
  'site:read': {
    name: '读取站点脱敏列表',
    description: '读取站点 ID、名称、域名与启用态（严禁包含 Cookie、UA、Token 或代理凭据）。',
    risk: 'low',
  },
  'site:userdata:read': {
    name: '读取站点用户统计',
    description: '读取当前受管站点脱敏后的最新用户统计快照（含用户名、UID、等级、上传下载量、分享率、积分、保种/下载数及体积、未读消息计数与更新时间，严禁包含 Cookie、Passkey、Token、API Key、代理、站内信正文或原始错误；独立只读权限，不由 site:read 隐式包含）。',
    risk: 'low',
  },
  'site:userdata:refresh': {
    name: '触发刷新站点用户统计',
    description: '高危：允许插件受控触发宿主刷新指定或全部已启用站点的用户统计（受宿主冷却限流、并发合并与并发度上限保护，返回严格脱敏摘要，绝不泄露 Cookie/Passkey/URL 或原始错误；独立高危权限，绝不默认授予也不由 site:userdata:read、site:read 或 site:fetch 隐式包含）。',
    risk: 'high',
    high_risk: true,
  },
  'site:fetch': {
    name: '代表站点发起受控请求',
    description: '高危：允许宿主代为向已配置站点域名发起 HTTP 请求并自动注入站点 Cookie 与代理（凭据永不出宿主，严格限制同域与 SSRF 防护）。',
    risk: 'high',
    high_risk: true,
  },
  'ui:esm': {
    name: '加载自定义前端界面',
    description: '高危：在插件页加载自定义前端代码（official/verified 走 Shadow DOM，community 走无同源权限 sandbox iframe）。',
    risk: 'high',
    high_risk: true,
  },
  'public:route': {
    name: '开放公开回调路由',
    description: '高危：允许外部系统免登录访问插件在 http_proxy.public_routes 中声明的公开 Webhook 回调路由（插件须自行校验自定义鉴权头或签名，宿主强制执行敏感头剥离、请求体上限与限流护栏；独立高危权限，绝不默认授予）。',
    risk: 'high',
    high_risk: true,
  },
}

/**
 * 按计划 C4 与 pkg/pluginsdk 判定是否为高危权限：
 * storage:write、storage:delete、storage:move、downloader:write、plugin:call:*、ui:esm、public:route、user:write、site:fetch 或后端 high_risk/risk_level=high。
 */
export function isHighRiskPermission(
  permission: string,
  explicitRisk?: string,
  explicitHighRisk?: boolean,
): boolean {
  if (explicitHighRisk === true || explicitRisk === 'high' || explicitRisk === 'critical') {
    return true
  }
  const p = (permission || '').trim()
  if (
    p === 'storage:write' ||
    p === 'storage:delete' ||
    p === 'storage:move' ||
    p === 'downloader:write' ||
    p === 'transfer:write' ||
    p === 'ui:esm' ||
    p === 'public:route' ||
    p === 'user:write' ||
    p === 'site:fetch' ||
    p === 'site:userdata:refresh'
  ) {
    return true
  }
  if (p === 'plugin:call:*' || p.startsWith('plugin:call:')) {
    return true
  }
  return false
}

export function isPluginPendingGrant(plugin: Pick<InstalledPlugin, 'grant_status' | 'pending_permissions'>): boolean {
  return (
    plugin.grant_status === 'pending_grant' ||
    plugin.grant_status === 'pending' ||
    plugin.grant_status === 'partial' ||
    plugin.pending_permissions.length > 0
  )
}

/**
 * 判断后端是否已明确确认该插件声明并获授高危权限 `ui:esm`（Fail-Closed）。
 */
export function isPluginUIESMAuthorized(
  plugin?: Pick<InstalledPlugin, 'ui_esm_authorized' | 'permissions' | 'granted_permissions'> | null,
): boolean {
  if (!plugin) return false
  if (typeof plugin.ui_esm_authorized === 'boolean') {
    return plugin.ui_esm_authorized
  }
  return plugin.permissions.includes('ui:esm') && plugin.granted_permissions.includes('ui:esm')
}

export function describePermission(
  permission: string,
  extra?: Partial<PluginPermissionDescriptor>,
): PluginPermissionDescriptor {
  const clean = (permission || '').trim()
  const base = BUILTIN_PERMISSION_CATALOG[clean]
  const isCrossCall = clean.startsWith('plugin:call:')
  const targetPlugin = isCrossCall ? clean.slice('plugin:call:'.length) : ''

  const defaultName = isCrossCall
    ? `跨插件 RPC 调用 (${targetPlugin || '*'})`
    : base?.name || clean
  const defaultDesc = isCrossCall
    ? `高危：允许向目标插件 ${targetPlugin || '*'} 的已导出动作发起受控 RPC 调用`
    : base?.description || `授予插件访问宿主能力 ${clean}`
  const highRisk = isHighRiskPermission(clean, extra?.risk, extra?.high_risk ?? base?.high_risk)
  const defaultRisk: PluginPermissionRiskLevel = highRisk
    ? 'high'
    : (extra?.risk || base?.risk || 'medium')

  return {
    permission: clean,
    name: extra?.name?.trim() || defaultName,
    description: extra?.description?.trim() || defaultDesc,
    risk: defaultRisk,
    high_risk: highRisk,
    is_new: extra?.is_new,
    granted: extra?.granted,
  }
}

function unwrapData<T>(payload: unknown): T {
  if (payload && typeof payload === 'object' && 'data' in payload && (payload as Record<string, unknown>).data !== undefined) {
    return (payload as { data: T }).data
  }
  return payload as T
}

function asStringArray(val: unknown): string[] {
  if (!Array.isArray(val)) return []
  return val.map(v => String(v || '').trim()).filter(Boolean)
}

function normalizeTrustLevel(raw: unknown, pluginId?: string): PluginTrustLevel {
  const s = String(raw || '').toLowerCase().trim()
  if (s === 'official' || s === 'verified' || s === 'community') {
    return s
  }
  if (pluginId && OFFICIAL_BUILTIN_IDS.has(pluginId)) {
    return 'official'
  }
  return 'community'
}

export function normalizeInstalledPlugin(raw: Record<string, unknown>): InstalledPlugin {
  const id = String(raw.id || '').trim()
  const name = String(raw.name || raw.plugin_name || id).trim()
  const description = String(raw.description || raw.plugin_desc || '').trim()
  const version = String(raw.version || raw.plugin_version || '').trim()
  const author = String(raw.author || raw.plugin_author || '').trim()
  const publisher = typeof raw.publisher === 'string' && raw.publisher.trim() ? raw.publisher.trim() : undefined
  const icon = typeof raw.icon === 'string' ? raw.icon : typeof raw.plugin_icon === 'string' ? raw.plugin_icon : undefined

  const stateRaw = typeof raw.state === 'string' ? raw.state : raw.state === true ? 'running' : 'stopped'
  const enabled =
    typeof raw.enabled === 'boolean'
      ? raw.enabled
      : typeof raw.state === 'boolean'
        ? raw.state
        : stateRaw === 'running' || stateRaw === 'healthy'
  const running =
    typeof raw.state === 'boolean' ? raw.state : stateRaw === 'running' || stateRaw === 'healthy'

  let health: InstalledPlugin['health'] = 'stopped'
  const rawHealth = String(raw.health || '').toLowerCase()
  if (rawHealth === 'circuit_open' || stateRaw === 'circuit_open' || stateRaw === 'crashed') {
    health = 'circuit_open'
  } else if (rawHealth === 'degraded') {
    health = 'degraded'
  } else if (rawHealth === 'healthy' || running) {
    health = 'healthy'
  } else {
    health = 'stopped'
  }

  const uiObj = raw.ui && typeof raw.ui === 'object' ? (raw.ui as Record<string, unknown>) : undefined
  const esmEntry = String(raw.esm_entry || raw.esm_url || uiObj?.esm_entry || '').trim() || undefined
  const rawCss = raw.esm_css ?? uiObj?.esm_css
  const parsedCssList = Array.isArray(rawCss) ? asStringArray(rawCss) : []
  const esmCss =
    typeof rawCss === 'string'
      ? rawCss.trim() || undefined
      : parsedCssList.length > 0
        ? parsedCssList
        : undefined
  const iframeEntry = String(raw.iframe_entry || uiObj?.iframe_entry || '').trim() || undefined
  const mountProtocol = String(raw.mount_protocol || uiObj?.mount_protocol || '').trim() || undefined

  const permissions = asStringArray(raw.permissions)
  const grantedPermissions = asStringArray(raw.granted_permissions)
  let pendingPermissions = asStringArray(raw.pending_permissions)

  const rawGrantStatus = String(raw.grant_status || '').toLowerCase().trim()
  let grantStatus: PluginGrantStatus = 'granted'
  if (
    rawGrantStatus === 'pending_grant' ||
    rawGrantStatus === 'pending' ||
    rawGrantStatus === 'partial' ||
    rawGrantStatus === 'none' ||
    rawGrantStatus === 'granted'
  ) {
    grantStatus = rawGrantStatus
  } else if (pendingPermissions.length > 0) {
    grantStatus = 'pending_grant'
  } else if (permissions.length > 0 && raw.granted_permissions !== undefined) {
    const grantedSet = new Set(grantedPermissions)
    pendingPermissions = permissions.filter(p => !grantedSet.has(p))
    if (pendingPermissions.length > 0) {
      grantStatus = 'pending_grant'
    }
  }

  const missingBinaries = asStringArray(raw.missing_binaries)
  const backupVersionsFromField = asStringArray(raw.backup_versions)
  const backupVersionsFromObjs = Array.isArray(raw.backups)
    ? raw.backups
        .map(b => (b && typeof b === 'object' ? String((b as Record<string, unknown>).version || '').trim() : ''))
        .filter(Boolean)
    : []
  const backupVersions = backupVersionsFromField.length > 0 ? backupVersionsFromField : backupVersionsFromObjs
  const canRollback = typeof raw.can_rollback === 'boolean' ? raw.can_rollback : backupVersions.length > 0

  const assetsVersion =
    String(raw.assets_version || '').trim() ||
    (version && typeof raw.sha256 === 'string' && raw.sha256 ? `${version}-${raw.sha256.slice(0, 8)}` : undefined)

  const workflowRefs = Array.isArray(raw.workflow_refs)
    ? (raw.workflow_refs as PluginWorkflowReference[])
    : Array.isArray(raw.referenced_workflows)
      ? (raw.referenced_workflows as PluginWorkflowReference[])
      : undefined

  const uiEsmDeclared = permissions.includes('ui:esm')
  const uiEsmGranted = grantedPermissions.includes('ui:esm')
  const uiEsmAuthorized =
    typeof raw.ui_esm_authorized === 'boolean' ? raw.ui_esm_authorized : uiEsmDeclared && uiEsmGranted
  const uiEsmBlocked =
    typeof raw.ui_esm_blocked === 'boolean' ? raw.ui_esm_blocked : !uiEsmAuthorized && Boolean(esmEntry || iframeEntry)

  const rawRevMeta = getResponseRevisionMeta(raw)
  const bodyRev =
    typeof raw.config_revision === 'string' || typeof raw.config_revision === 'number'
      ? String(raw.config_revision).trim() || undefined
      : undefined
  const bodyEtag = typeof raw.etag === 'string' ? raw.etag.trim() || undefined : undefined
  const configRevision = rawRevMeta?.revision || bodyRev || rawRevMeta?.etag || bodyEtag
  const configEtag = rawRevMeta?.etag || bodyEtag

  return {
    id,
    name,
    description,
    version,
    author,
    author_url: typeof raw.author_url === 'string' ? raw.author_url : undefined,
    publisher,
    registry_id: typeof raw.registry_id === 'string' ? raw.registry_id : undefined,
    icon,
    enabled,
    running,
    health,
    state_raw: stateRaw,
    render_mode: String(raw.render_mode || uiObj?.mode || 'hybrid'),
    esm_entry: esmEntry,
    esm_css: esmCss,
    iframe_entry: iframeEntry,
    mount_protocol: mountProtocol,
    ui_esm_authorized: uiEsmAuthorized,
    ui_esm_blocked: uiEsmBlocked,
    assets_version: assetsVersion,
    trust_level: normalizeTrustLevel(raw.trust_level, id),
    grant_status: grantStatus,
    permissions,
    granted_permissions: grantedPermissions,
    pending_permissions: pendingPermissions,
    missing_binaries: missingBinaries,
    can_rollback: canRollback,
    backup_versions: backupVersions,
    hooks: asStringArray(raw.hooks),
    last_error: typeof raw.last_error === 'string' ? raw.last_error : undefined,
    consecutive_crashes: typeof raw.consecutive_crashes === 'number' ? raw.consecutive_crashes : undefined,
    workflow_refs: workflowRefs,
    config_revision: configRevision,
    config_etag: configEtag,
  }
}

export interface PluginDashboardWidgetKVItem {
  label: string
  data_path?: string
  value?: string
  format?: string
  tone?: string
}

export interface PluginDashboardWidgetCard {
  id?: string
  type: 'metric' | 'status' | 'kv' | 'progress' | 'badge' | 'list' | 'table' | string
  label?: string
  data_path?: string
  unit?: string
  format?: string
  tone?: string
  true_label?: string
  false_label?: string
  hint?: string
  max?: number
  max_path?: string
  items?: PluginDashboardWidgetKVItem[]
  columns?: Array<{
    key: string
    label: string
    type?: string
    mono?: boolean
  }>
  max_items?: number
  empty_text?: string
  col_span?: number
}

/**
 * 后端 GET /api/v1/plugin/dashboard/widgets 返回的可用插件仪表盘组件描述。
 */
export interface PluginDashboardWidget {
  key: string
  plugin_id: string
  plugin_name: string
  plugin_version: string
  plugin_icon?: string
  trust_level: PluginTrustLevel
  widget_id: string
  title: string
  description?: string
  icon?: string
  mode: 'json_schema' | 'esm' | string
  data_action?: string
  refresh_interval_sec: number
  cols: number
  order: number
  default_enabled: boolean
  cards?: PluginDashboardWidgetCard[]
  esm_entry?: string
  esm_css?: string
  iframe_entry?: string
  export_name?: string
  mount_protocol?: string
  assets_version?: string
  ui_esm_authorized?: boolean
}

export async function listPluginDashboardWidgets(): Promise<PluginDashboardWidget[]> {
  const res = await api.get<unknown>('plugin/dashboard/widgets')
  const list = Array.isArray(res) ? res : unwrapData<unknown>(res)
  if (!Array.isArray(list)) return []
  return list
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map(raw => {
      const pluginId = String(raw.plugin_id || '').trim()
      const widgetId = String(raw.widget_id || 'default').trim()
      const key = String(raw.key || (pluginId ? `plugin:${pluginId}:${widgetId}` : '')).trim()
      const rawCols = typeof raw.cols === 'number' ? raw.cols : 4
      const cols = rawCols === 4 || rawCols === 6 || rawCols === 8 || rawCols === 12 ? rawCols : 4
      const rawRefresh = typeof raw.refresh_interval_sec === 'number' ? raw.refresh_interval_sec : 60
      return {
        key,
        plugin_id: pluginId,
        plugin_name: String(raw.plugin_name || pluginId).trim(),
        plugin_version: String(raw.plugin_version || '').trim(),
        plugin_icon: typeof raw.plugin_icon === 'string' && raw.plugin_icon.trim() ? raw.plugin_icon.trim() : undefined,
        trust_level: normalizeTrustLevel(raw.trust_level, pluginId),
        widget_id: widgetId,
        title: String(raw.title || raw.plugin_name || pluginId).trim(),
        description: typeof raw.description === 'string' && raw.description.trim() ? raw.description.trim() : undefined,
        icon: typeof raw.icon === 'string' && raw.icon.trim() ? raw.icon.trim() : undefined,
        mode: String(raw.mode || 'json_schema').toLowerCase() === 'esm' ? 'esm' : 'json_schema',
        data_action: typeof raw.data_action === 'string' && raw.data_action.trim() ? raw.data_action.trim() : undefined,
        refresh_interval_sec: Math.max(10, Math.min(3600, Math.round(rawRefresh || 60))),
        cols,
        order: typeof raw.order === 'number' ? raw.order : 0,
        default_enabled: raw.default_enabled !== false,
        cards: Array.isArray(raw.cards) ? (raw.cards as PluginDashboardWidgetCard[]) : undefined,
        esm_entry: typeof raw.esm_entry === 'string' && raw.esm_entry.trim() ? raw.esm_entry.trim() : undefined,
        esm_css: typeof raw.esm_css === 'string' && raw.esm_css.trim() ? raw.esm_css.trim() : undefined,
        iframe_entry: typeof raw.iframe_entry === 'string' && raw.iframe_entry.trim() ? raw.iframe_entry.trim() : undefined,
        export_name: typeof raw.export_name === 'string' && raw.export_name.trim() ? raw.export_name.trim() : undefined,
        mount_protocol: typeof raw.mount_protocol === 'string' && raw.mount_protocol.trim() ? raw.mount_protocol.trim() : undefined,
        assets_version: typeof raw.assets_version === 'string' && raw.assets_version.trim() ? raw.assets_version.trim() : undefined,
        ui_esm_authorized: typeof raw.ui_esm_authorized === 'boolean' ? raw.ui_esm_authorized : undefined,
      } satisfies PluginDashboardWidget
    })
    .filter(item => Boolean(item.key && item.plugin_id && item.widget_id))
}

export async function listInstalledPlugins(): Promise<InstalledPlugin[]> {
  const res = await api.get<unknown>('plugin/installed')
  const list = Array.isArray(res) ? res : unwrapData<unknown>(res)
  if (!Array.isArray(list)) return []
  return list
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map(normalizeInstalledPlugin)
}

function isAuthStatusError(err: unknown): boolean {
  if (err instanceof ApiError) {
    return err.status === 401 || err.status === 403
  }
  if (err && typeof err === 'object' && 'status' in err) {
    const status = Number((err as { status?: unknown }).status)
    return status === 401 || status === 403
  }
  return false
}

function normalizePluginDiscoveryDiagnostic(rawVal: unknown): PluginDiscoveryDiagnostic | null {
  if (!rawVal || typeof rawVal !== 'object') return null
  const raw = rawVal as Record<string, unknown>
  const directory = String(raw.directory || '').trim()
  const reason = String(raw.reason || '').trim()
  if (!directory && !reason) return null
  return {
    directory: directory || 'unknown',
    code: String(raw.code || 'unknown').trim() || 'unknown',
    expected: String(raw.expected || '').trim(),
    detected: asStringArray(raw.detected),
    reason,
    suggestion: typeof raw.suggestion === 'string' && raw.suggestion.trim() ? raw.suggestion.trim() : undefined,
    detected_at: typeof raw.detected_at === 'string' && raw.detected_at.trim() ? raw.detected_at.trim() : undefined,
  }
}

/**
 * 获取插件宿主发现阶段的异常/不兼容目录诊断列表（仅管理员接口）。
 * 遇到 401/403 响应时静默返回空数组，不弹权限提示也不触发登录跳转。
 */
export async function listPluginDiscoveryDiagnostics(opts?: {
  refresh?: boolean
}): Promise<PluginDiscoveryDiagnostic[]> {
  try {
    const res = await api.get<unknown>(
      'plugin/diagnostics',
      opts?.refresh ? { refresh: 'true' } : undefined,
      {
        skipForbiddenToast: true,
        skipAuthRedirect: true,
        ...(opts?.refresh ? { cache: 'no-store' } : {}),
      },
    )
    const unwrapped = unwrapData<unknown>(res)
    const rawList = Array.isArray(unwrapped)
      ? unwrapped
      : unwrapped && typeof unwrapped === 'object' && Array.isArray((unwrapped as Record<string, unknown>).diagnostics)
        ? ((unwrapped as Record<string, unknown>).diagnostics as unknown[])
        : []
    return rawList
      .map(normalizePluginDiscoveryDiagnostic)
      .filter((item): item is PluginDiscoveryDiagnostic => item !== null)
  } catch (err) {
    if (isAuthStatusError(err)) {
      return []
    }
    throw err
  }
}

export async function getInstalledPlugin(pluginId: string): Promise<InstalledPlugin> {
  const res = await api.get<unknown>(`plugin/${encodeURIComponent(pluginId)}`)
  const headerMeta = getResponseRevisionMeta(res)
  const data = unwrapData<Record<string, unknown>>(res) || { id: pluginId }
  if (headerMeta) {
    attachResponseRevisionMeta(data, headerMeta)
  }
  return normalizeInstalledPlugin(data)
}

/**
 * 调用管理员 L4 `PUT /api/v1/plugin/{id}` 保存插件配置：
 * - 提供 `ifMatch` 或 `revision` 时自动附带标准 `If-Match` 请求头启用 CAS 保护；
 * - 保存成功返回最新 `config_revision` 与 `etag`（优先响应头，回退响应体）；
 * - 遇到 HTTP 412 冲突时抛出带有清晰中文提示的 `ApiError`（`status === 412` 且保留最新 `configRevision`/`etag`），绝不静默覆盖。
 */
export async function savePluginConfig(
  pluginId: string,
  config: Record<string, unknown>,
  options?: PluginConfigSaveOptions,
): Promise<PluginConfigSaveResult> {
  const ifMatch = formatConfigIfMatch(options?.ifMatch ?? options?.revision)
  const headers = ifMatch ? { 'If-Match': ifMatch } : undefined
  try {
    const res = headers
      ? await api.put<Record<string, unknown>>(`plugin/${encodeURIComponent(pluginId)}`, config, { headers })
      : await api.put<Record<string, unknown>>(`plugin/${encodeURIComponent(pluginId)}`, config)
    assertApiSuccess(res, '保存插件配置失败')
    const headerMeta = getResponseRevisionMeta(res)
    const data = unwrapData<Record<string, unknown>>(res)
    const bodyRev =
      data && (typeof data.config_revision === 'string' || typeof data.config_revision === 'number')
        ? String(data.config_revision).trim() || undefined
        : undefined
    const bodyEtag = data && typeof data.etag === 'string' ? data.etag.trim() || undefined : undefined
    return {
      success: true,
      message: typeof res?.message === 'string' ? res.message : undefined,
      config_revision: headerMeta?.revision || bodyRev || headerMeta?.etag || bodyEtag,
      etag: headerMeta?.etag || bodyEtag,
    }
  } catch (err) {
    if (isPluginConfigConflictError(err)) {
      throw new ApiError(PLUGIN_CONFIG_CONFLICT_MESSAGE, 412, err.payload, {
        configRevision: err.configRevision,
        etag: err.etag,
      })
    }
    throw err
  }
}

export async function getMemberPluginView(pluginId: string): Promise<InstalledPlugin> {
  const res = await api.get<unknown>(`plugin/member-view/${encodeURIComponent(pluginId)}`, undefined, {
    skipForbiddenToast: true,
  })
  const data = unwrapData<Record<string, unknown>>(res)
  return normalizeInstalledPlugin(data || { id: pluginId })
}

export async function listPluginRegistries(): Promise<PluginRegistriesPayload> {
  const res = await api.get<unknown>('plugin/registries')
  const unwrapped = unwrapData<unknown>(res)
  if (Array.isArray(unwrapped)) {
    return {
      registries: unwrapped as PluginRegistrySource[],
      download_proxy: '',
    }
  }
  const obj = (unwrapped || {}) as Record<string, unknown>
  const registries = Array.isArray(obj.registries)
    ? (obj.registries as PluginRegistrySource[])
    : Array.isArray(obj.items)
      ? (obj.items as PluginRegistrySource[])
      : []
  return {
    registries,
    download_proxy: typeof obj.download_proxy === 'string' ? obj.download_proxy : '',
    effective_download_proxy:
      typeof obj.effective_download_proxy === 'string' ? obj.effective_download_proxy : undefined,
    download_proxy_source:
      typeof obj.download_proxy_source === 'string' ? obj.download_proxy_source : undefined,
  }
}

/**
 * 解析并比较语义化版本号（兼容可选 `v` 前缀、2~3 段主版本号及 `-prerelease` 段）。
 * 返回：1 表示 a > b，-1 表示 a < b，0 表示相等；任一无法解析为版本号时返回 null。
 */
export function compareSemver(a?: string, b?: string): number | null {
  const parse = (raw?: string) => {
    const cleaned = (raw || '').trim().replace(/^v/i, '').split('+')[0]
    if (!cleaned) return null
    const dashIdx = cleaned.indexOf('-')
    const corePart = dashIdx >= 0 ? cleaned.slice(0, dashIdx) : cleaned
    const prePart = dashIdx >= 0 ? cleaned.slice(dashIdx + 1) : ''
    const coreSegs = corePart.split('.')
    if (coreSegs.length < 1 || coreSegs.length > 4) return null
    const nums: number[] = []
    for (const seg of coreSegs) {
      if (!/^\d+$/.test(seg)) return null
      nums.push(Number(seg))
    }
    while (nums.length < 3) nums.push(0)
    return { nums, pre: prePart ? prePart.split('.') : [] }
  }

  const pa = parse(a)
  const pb = parse(b)
  if (!pa || !pb) return null

  const maxLen = Math.max(pa.nums.length, pb.nums.length)
  for (let i = 0; i < maxLen; i += 1) {
    const na = pa.nums[i] ?? 0
    const nb = pb.nums[i] ?? 0
    if (na !== nb) return na > nb ? 1 : -1
  }

  // SemVer 规范：无预发布标识 > 有预发布标识
  if (pa.pre.length === 0 && pb.pre.length === 0) return 0
  if (pa.pre.length === 0) return 1
  if (pb.pre.length === 0) return -1

  const preLen = Math.max(pa.pre.length, pb.pre.length)
  for (let i = 0; i < preLen; i += 1) {
    const sa = pa.pre[i]
    const sb = pb.pre[i]
    if (sa === undefined) return -1
    if (sb === undefined) return 1
    if (sa === sb) continue
    const aNum = /^\d+$/.test(sa)
    const bNum = /^\d+$/.test(sb)
    if (aNum && bNum) {
      return Number(sa) > Number(sb) ? 1 : -1
    }
    if (aNum !== bNum) return aNum ? -1 : 1
    return sa > sb ? 1 : -1
  }
  return 0
}

/**
 * 判断目标版本是否严格大于已安装版本。
 * 仅严格大于时返回 true，防止将低版本或不同分支误导标注为「升级」。
 */
export function isVersionUpgrade(targetVersion?: string, installedVersion?: string): boolean {
  if (!targetVersion || !installedVersion) return false
  const cmp = compareSemver(targetVersion, installedVersion)
  return cmp !== null && cmp > 0
}

export async function addPluginRegistry(payload: {
  id?: string
  name?: string
  url: string
  enabled?: boolean
}): Promise<unknown> {
  const res = await api.post('plugin/registries', payload)
  return assertApiSuccess(res, '添加插件源失败')
}

export async function savePluginDownloadProxy(downloadProxy: string): Promise<unknown> {
  const res = await api.post('plugin/registries', { download_proxy: downloadProxy.trim() })
  return assertApiSuccess(res, '保存加速前缀失败')
}

export async function deletePluginRegistry(idOrUrl: string): Promise<unknown> {
  const res = await api.delete('plugin/registries', {
    params: { id: idOrUrl, url: idOrUrl },
  })
  return assertApiSuccess(res, '移除插件源失败')
}

export async function fetchPluginCatalog(opts?: {
  refresh?: boolean
  registryId?: string
  silent?: boolean
}): Promise<PluginCatalogResponse> {
  const reqOpts =
    opts?.refresh || opts?.silent
      ? {
          ...(opts?.refresh ? { cache: 'no-store' as const } : {}),
          ...(opts?.silent ? { skipForbiddenToast: true, skipAuthRedirect: true } : {}),
        }
      : undefined
  const res = await api.get<unknown>(
    'plugin/registries/catalog',
    {
      refresh: opts?.refresh ? 'true' : undefined,
      registry_id: opts?.registryId || undefined,
    },
    reqOpts,
  )
  const unwrapped = unwrapData<unknown>(res)
  if (Array.isArray(unwrapped)) {
    const items = unwrapped.map(normalizeCatalogEntry).filter(isValidCatalogEntry)
    return {
      registries: [],
      items,
      fetched_via_proxy: items.some(item => item.fetched_via_proxy),
    }
  }
  const obj = (unwrapped || {}) as Record<string, unknown>
  const rawItems = Array.isArray(obj.plugins)
    ? obj.plugins
    : Array.isArray(obj.items)
      ? obj.items
      : Array.isArray(obj.catalog)
        ? obj.catalog
        : []
  const items = rawItems.map(normalizeCatalogEntry).filter(isValidCatalogEntry)
  const registries: PluginRegistryFetchStatus[] = Array.isArray(obj.registries)
    ? obj.registries
        .filter((r): r is Record<string, unknown> => Boolean(r && typeof r === 'object'))
        .map(r => ({
          registry_id: String(r.registry_id || r.id || '').trim(),
          registry_name: String(r.registry_name || r.name || r.registry_id || '').trim(),
          url: String(r.url || '').trim(),
          trust_level: normalizeTrustLevel(r.trust_level),
          fetched_via_proxy: Boolean(r.fetched_via_proxy),
          verified: Boolean(r.verified),
          plugin_count: typeof r.plugin_count === 'number' ? r.plugin_count : 0,
          error: typeof r.error === 'string' && r.error.trim() ? r.error.trim() : undefined,
        }))
    : []

  const fetchedViaProxy =
    Boolean(obj.fetched_via_proxy) ||
    registries.some(r => r.fetched_via_proxy) ||
    items.some(i => i.fetched_via_proxy)

  return {
    platform: typeof obj.platform === 'string' ? obj.platform : undefined,
    core_version: typeof obj.core_version === 'string' ? obj.core_version : undefined,
    download_proxy: typeof obj.download_proxy === 'string' ? obj.download_proxy : undefined,
    registries,
    items,
    fetched_via_proxy: fetchedViaProxy,
    warnings: asStringArray(obj.warnings),
  }
}

function isValidCatalogEntry(entry: PluginCatalogEntry): boolean {
  return Boolean(entry.id.trim() && entry.version.trim())
}

function normalizePermissionDescriptorList(
  rawList: unknown,
  extra?: Partial<PluginPermissionDescriptor>,
): PluginPermissionDescriptor[] {
  if (!Array.isArray(rawList)) return []
  const out: PluginPermissionDescriptor[] = []
  const seen = new Set<string>()
  for (const item of rawList) {
    if (typeof item === 'string') {
      const p = item.trim()
      if (!p || seen.has(p)) continue
      seen.add(p)
      out.push(describePermission(p, extra))
    } else if (item && typeof item === 'object') {
      const obj = item as Record<string, unknown>
      const p = String(obj.permission || obj.id || obj.key || '').trim()
      if (!p || seen.has(p)) continue
      seen.add(p)
      const riskStr =
        typeof obj.risk_level === 'string'
          ? obj.risk_level
          : typeof obj.risk === 'string'
            ? obj.risk
            : undefined
      out.push(
        describePermission(p, {
          name: typeof obj.label === 'string' ? obj.label : typeof obj.name === 'string' ? obj.name : undefined,
          description: typeof obj.description === 'string' ? obj.description : undefined,
          risk: riskStr as PluginPermissionRiskLevel | undefined,
          high_risk: typeof obj.high_risk === 'boolean' ? obj.high_risk : undefined,
          ...extra,
        }),
      )
    }
  }
  return out
}

/**
 * 计算目录中待更新插件的新增权限列表（优先信任服务端 diff，缺省时结合本地已授予权限快照兜底计算）。
 */
export function computeCatalogAddedPermissions(
  entry: Pick<
    PluginCatalogEntry,
    'installed' | 'permissions' | 'permission_risks' | 'added_permissions' | 'added_risks' | 'current_granted'
  >,
  localPlugin?: Pick<InstalledPlugin, 'permissions' | 'granted_permissions' | 'grant_status'> | null,
): PluginPermissionDescriptor[] {
  if (!entry.installed && !localPlugin) return []

  const riskByPerm = new Map<string, PluginPermissionDescriptor>()
  for (const r of entry.permission_risks || []) {
    riskByPerm.set(r.permission, r)
  }
  for (const r of entry.added_risks || []) {
    riskByPerm.set(r.permission, r)
  }

  const toDescriptor = (perm: string): PluginPermissionDescriptor => {
    const existingDesc = riskByPerm.get(perm)
    return describePermission(perm, {
      ...existingDesc,
      is_new: true,
      granted: false,
    })
  }

  const dedupDescriptors = (perms: string[]): PluginPermissionDescriptor[] => {
    const seen = new Set<string>()
    const out: PluginPermissionDescriptor[] = []
    for (const raw of perms) {
      const p = raw.trim()
      if (!p || seen.has(p)) continue
      seen.add(p)
      out.push(toDescriptor(p))
    }
    return out
  }

  if (Array.isArray(entry.added_risks) && entry.added_risks.length > 0) {
    return dedupDescriptors(entry.added_risks.map(r => r.permission))
  }
  if (Array.isArray(entry.added_permissions) && entry.added_permissions.length > 0) {
    return dedupDescriptors(entry.added_permissions)
  }
  if (Array.isArray(entry.current_granted)) {
    const curSet = new Set(entry.current_granted)
    return dedupDescriptors(entry.permissions.filter(p => !curSet.has(p)))
  }
  if (localPlugin && (localPlugin.granted_permissions.length > 0 || localPlugin.grant_status === 'granted')) {
    const curGranted =
      localPlugin.granted_permissions.length > 0 ? localPlugin.granted_permissions : localPlugin.permissions
    const curSet = new Set(curGranted)
    return dedupDescriptors(entry.permissions.filter(p => !curSet.has(p)))
  }
  return []
}

function normalizeCatalogEntry(rawVal: unknown): PluginCatalogEntry {
  const raw = (rawVal || {}) as Record<string, unknown>
  const id = String(raw.id || raw.plugin_id || '').trim()
  const version = String(raw.version || '').trim()
  const installedVersion = String(raw.installed_version || raw.current_version || '').trim() || undefined
  const installed = typeof raw.installed === 'boolean' ? raw.installed : Boolean(installedVersion)
  const semverCmp = installedVersion && version ? compareSemver(version, installedVersion) : null
  const upgradable =
    semverCmp !== null
      ? semverCmp > 0
      : typeof raw.upgradable === 'boolean'
        ? raw.upgradable
        : typeof raw.upgradeable === 'boolean'
          ? raw.upgradeable
          : typeof raw.has_update === 'boolean'
            ? raw.has_update
            : false

  const requiresObj = raw.requires && typeof raw.requires === 'object' ? (raw.requires as Record<string, unknown>) : undefined
  const requiresBinaries = asStringArray(raw.requires_binaries || requiresObj?.binaries)
  const permissionRisks = normalizePermissionDescriptorList(raw.permission_risks)
  const addedPermissions =
    raw.added_permissions !== undefined || raw.new_permissions !== undefined
      ? asStringArray(raw.added_permissions ?? raw.new_permissions)
      : undefined
  const addedRisks =
    raw.added_risks !== undefined
      ? normalizePermissionDescriptorList(raw.added_risks, { is_new: true, granted: false })
      : addedPermissions && addedPermissions.length > 0
        ? addedPermissions.map(p => describePermission(p, { is_new: true, granted: false }))
        : undefined
  const currentGranted =
    raw.current_granted !== undefined ? asStringArray(raw.current_granted) : undefined

  return {
    id,
    name: String(raw.name || id).trim(),
    description: String(raw.description || '').trim(),
    author: String(raw.author || '').trim(),
    publisher: typeof raw.publisher === 'string' && raw.publisher.trim() ? raw.publisher.trim() : undefined,
    version,
    icon: typeof raw.icon === 'string' ? raw.icon : undefined,
    homepage: typeof raw.homepage === 'string' && raw.homepage.trim() ? raw.homepage.trim() : undefined,
    author_url: typeof raw.author_url === 'string' && raw.author_url.trim() ? raw.author_url.trim() : undefined,
    registry_id: String(raw.registry_id || raw.source_id || '').trim(),
    registry_name: String(raw.registry_name || raw.source_name || raw.registry_id || '插件源').trim(),
    trust_level: normalizeTrustLevel(raw.trust_level, id),
    fetched_via_proxy: Boolean(raw.fetched_via_proxy),
    compatible: raw.compatible !== false,
    compat_reason:
      typeof raw.compat_reason === 'string'
        ? raw.compat_reason
        : typeof raw.incompatibility_reason === 'string'
          ? raw.incompatibility_reason
          : undefined,
    platform_supported: raw.platform_supported !== false,
    min_core_version: typeof raw.min_core_version === 'string' ? raw.min_core_version : undefined,
    max_core_version: typeof raw.max_core_version === 'string' ? raw.max_core_version : undefined,
    installed,
    installed_version: installedVersion,
    upgradable,
    permissions: asStringArray(raw.permissions),
    permission_risks: permissionRisks.length > 0 ? permissionRisks : undefined,
    added_permissions: addedPermissions,
    added_risks: addedRisks && addedRisks.length > 0 ? addedRisks : undefined,
    current_granted: currentGranted,
    requires_binaries: requiresBinaries,
    package_url: typeof raw.package_url === 'string' ? raw.package_url : typeof raw.download_url === 'string' ? raw.download_url : undefined,
    sha256: typeof raw.sha256 === 'string' ? raw.sha256 : undefined,
    updated_at: typeof raw.updated_at === 'string' ? raw.updated_at : undefined,
  }
}

export function normalizeInspectResult(rawVal: unknown): PluginInstallInspectResult {
  const raw = unwrapData<Record<string, unknown>>(rawVal) || {}
  const pluginId = String(raw.plugin_id || raw.id || '').trim()
  const declared = asStringArray(raw.declared_permissions || raw.requested_permissions || (Array.isArray(raw.permissions) && typeof raw.permissions[0] === 'string' ? raw.permissions : []))
  const existing = asStringArray(raw.current_granted || raw.existing_permissions || raw.granted_permissions)
  const added = asStringArray(raw.added_permissions || raw.new_permissions)
  const addedSet = new Set(added)
  const existingSet = new Set(existing)

  // 合并后端 permission_risks / added_risks 与兼容 permissions 对象数组
  const riskObjList: unknown[] = []
  if (Array.isArray(raw.permission_risks)) riskObjList.push(...raw.permission_risks)
  if (Array.isArray(raw.added_risks)) {
    for (const ar of raw.added_risks) {
      if (ar && typeof ar === 'object') {
        const p = String((ar as Record<string, unknown>).permission || '').trim()
        if (p) addedSet.add(p)
        riskObjList.push(ar)
      }
    }
  }
  if (Array.isArray(raw.permissions)) {
    riskObjList.push(...raw.permissions)
  }

  const descriptors: PluginPermissionDescriptor[] = []
  const seen = new Set<string>()

  for (const item of riskObjList) {
    if (typeof item === 'string') {
      const p = item.trim()
      if (!p || seen.has(p)) continue
      seen.add(p)
      descriptors.push(
        describePermission(p, {
          is_new: addedSet.has(p),
          granted: existingSet.has(p),
        }),
      )
    } else if (item && typeof item === 'object') {
      const obj = item as Record<string, unknown>
      const p = String(obj.permission || obj.id || obj.key || '').trim()
      if (!p || seen.has(p)) continue
      seen.add(p)
      const isNew = typeof obj.is_new === 'boolean' ? obj.is_new : addedSet.has(p)
      if (isNew) addedSet.add(p)
      const riskStr =
        typeof obj.risk_level === 'string'
          ? obj.risk_level
          : typeof obj.risk === 'string'
            ? obj.risk
            : undefined
      descriptors.push(
        describePermission(p, {
          name: typeof obj.label === 'string' ? obj.label : typeof obj.name === 'string' ? obj.name : undefined,
          description: typeof obj.description === 'string' ? obj.description : undefined,
          risk: riskStr as PluginPermissionRiskLevel | undefined,
          high_risk: typeof obj.high_risk === 'boolean' ? obj.high_risk : undefined,
          is_new: isNew,
          granted: typeof obj.granted === 'boolean' ? obj.granted : existingSet.has(p),
        }),
      )
    }
  }

  for (const p of [...declared, ...added]) {
    if (!seen.has(p)) {
      seen.add(p)
      descriptors.push(
        describePermission(p, {
          is_new: addedSet.has(p),
          granted: existingSet.has(p),
        }),
      )
    }
  }

  const allDeclared = descriptors.map(d => d.permission)
  const currentVersion = String(raw.installed_version || raw.current_version || '').trim() || undefined
  const isUpgrade = typeof raw.is_upgrade === 'boolean' ? raw.is_upgrade : Boolean(currentVersion)

  return {
    plugin_id: pluginId,
    name: String(raw.name || raw.plugin_name || pluginId).trim(),
    description: typeof raw.description === 'string' ? raw.description : undefined,
    author: typeof raw.author === 'string' ? raw.author : undefined,
    publisher: typeof raw.publisher === 'string' && raw.publisher.trim() ? raw.publisher.trim() : undefined,
    version: String(raw.version || raw.target_version || '').trim(),
    current_version: currentVersion,
    is_upgrade: isUpgrade,
    trust_level: normalizeTrustLevel(raw.trust_level, pluginId),
    registry_id: typeof raw.registry_id === 'string' ? raw.registry_id : undefined,
    registry_name: typeof raw.registry_name === 'string' ? raw.registry_name : undefined,
    fetched_via_proxy: Boolean(raw.fetched_via_proxy),
    compatible: raw.compatible !== false,
    compat_reason:
      typeof raw.compat_reason === 'string'
        ? raw.compat_reason
        : typeof raw.incompatibility_reason === 'string'
          ? raw.incompatibility_reason
          : undefined,
    platform: typeof raw.platform === 'string' ? raw.platform : undefined,
    platform_supported: raw.platform_supported !== false,
    min_core_version: typeof raw.min_core_version === 'string' ? raw.min_core_version : undefined,
    max_core_version: typeof raw.max_core_version === 'string' ? raw.max_core_version : undefined,
    api_version: typeof raw.api_version === 'number' ? raw.api_version : undefined,
    permissions: descriptors,
    declared_permissions: allDeclared,
    existing_permissions: existing,
    added_permissions: Array.from(addedSet),
    missing_binaries: asStringArray(raw.missing_binaries),
    upload_token: typeof raw.upload_token === 'string' ? raw.upload_token : undefined,
    warnings: asStringArray(raw.warnings),
  }
}

export async function inspectPluginInstall(req: PluginInstallInspectRequest): Promise<PluginInstallInspectResult> {
  const res = await api.post<unknown>('plugin/install/inspect', req)
  assertApiSuccess(res, '插件预检失败')
  return normalizeInspectResult(res)
}

export async function installPlugin(req: PluginInstallRequest): Promise<unknown> {
  // 同时携带 confirmed_permissions（对齐 pluginhost.InstallRequest）与 granted_permissions 兼容字段
  const payload: Record<string, unknown> = {
    ...req,
    confirmed_permissions: req.confirmed_permissions,
    granted_permissions: req.granted_permissions || req.confirmed_permissions,
  }
  if (req.allow_partial_grants) {
    payload.allow_partial_grants = true
  } else {
    delete payload.allow_partial_grants
  }
  const res = await api.post('plugin/install', payload)
  return assertApiSuccess(res, '安装插件失败')
}

export async function inspectUploadedPluginArchive(file: File): Promise<PluginInstallInspectResult> {
  const form = new FormData()
  form.append('file', file)
  form.append('inspect_only', 'true')
  const res = await api.post<unknown>('plugin/install/upload', form)
  assertApiSuccess(res, '插件归档包预检失败')
  const normalized = normalizeInspectResult(res)
  // 本地归档信任等级强制固定为 community
  return {
    ...normalized,
    trust_level: 'community',
  }
}

export async function installUploadedPluginArchive(
  file: File,
  confirmedPermissions: string[],
  opts?: { allowPartialGrants?: boolean },
): Promise<unknown> {
  const form = new FormData()
  form.append('file', file)
  form.append('confirmed_permissions', JSON.stringify(confirmedPermissions))
  form.append('granted_permissions', JSON.stringify(confirmedPermissions))
  if (opts?.allowPartialGrants) {
    form.append('allow_partial_grants', 'true')
  }
  const res = await api.post('plugin/install/upload', form)
  return assertApiSuccess(res, '安装本地插件包失败')
}

export async function updatePluginGrants(pluginId: string, grantedPermissions: string[]): Promise<unknown> {
  const res = await api.post(`plugin/${encodeURIComponent(pluginId)}/grants`, {
    granted: grantedPermissions,
    granted_permissions: grantedPermissions,
    confirmed_permissions: grantedPermissions,
  })
  return assertApiSuccess(res, '更新插件权限授权失败')
}

export async function rollbackPlugin(pluginId: string, version?: string): Promise<unknown> {
  const res = await api.post(`plugin/${encodeURIComponent(pluginId)}/rollback`, version ? { version } : {})
  return assertApiSuccess(res, '回滚插件失败')
}

export async function uninstallPlugin(pluginId: string, purgeData: boolean): Promise<unknown> {
  const res = await api.delete(`plugin/${encodeURIComponent(pluginId)}`, {
    params: { purge_data: purgeData ? 'true' : 'false' },
  })
  return assertApiSuccess(res, '卸载插件失败')
}

function isInvokePluginActionType(rawType: string): boolean {
  const normalized = rawType.trim().toLowerCase().replace(/[\s_-]+/g, '')
  return normalized === 'invokepluginaction' || normalized === 'invokeplugin'
}

/**
 * 卸载前查找引用该插件动作（`plugin.<ID>.<ActionID>` 或标准 `InvokePluginAction`）的工作流节点。
 * 优先使用插件详情中后端已返回的 workflow_refs，缺失时兜底扫描 GET /api/v1/workflow/；
 * 扫描失败时向上抛错以便卸载弹窗明确告警并避免误判无引用。
 */
export async function findPluginWorkflowReferences(plugin: InstalledPlugin): Promise<PluginWorkflowReference[]> {
  if (Array.isArray(plugin.workflow_refs)) {
    return plugin.workflow_refs
  }
  const res = await api.get<WorkflowItem[] | { data?: WorkflowItem[] }>('workflow/')
  assertApiSuccess(res, '查询工作流列表失败')
  const list = Array.isArray(res) ? res : Array.isArray(res?.data) ? res.data : []
  const targetId = plugin.id.trim()
  const targetIdLower = targetId.toLowerCase()
  const prefix = `plugin.${targetId}.`
  const prefixLower = prefix.toLowerCase()
  const refs: PluginWorkflowReference[] = []
  for (const wf of list) {
    const actions = Array.isArray(wf.actions) ? wf.actions : []
    for (const act of actions) {
      const typeStr = String(act?.type || act?.action || '').trim()
      if (!typeStr) continue

      if (typeStr.startsWith(prefix) || typeStr.toLowerCase().startsWith(prefixLower)) {
        refs.push({
          workflow_id: wf.id,
          workflow_name: wf.name || `工作流 #${wf.id}`,
          node_id: act?.id ? String(act.id) : undefined,
          node_name: act?.name ? String(act.name) : undefined,
          action_type: typeStr,
        })
        continue
      }

      if (isInvokePluginActionType(typeStr)) {
        const dataObj = act?.data && typeof act.data === 'object' ? (act.data as Record<string, unknown>) : undefined
        const actPluginId = String(dataObj?.plugin_id ?? act?.plugin_id ?? '').trim()
        if (actPluginId && actPluginId.toLowerCase() === targetIdLower) {
          const actionId = String(dataObj?.action_id ?? act?.action_id ?? '').trim()
          refs.push({
            workflow_id: wf.id,
            workflow_name: wf.name || `工作流 #${wf.id}`,
            node_id: act?.id ? String(act.id) : undefined,
            node_name: act?.name ? String(act.name) : undefined,
            action_type: actionId ? `InvokePluginAction (${actionId})` : typeStr,
          })
        }
      }
    }
  }
  return refs
}
