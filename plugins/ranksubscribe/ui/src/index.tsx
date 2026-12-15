import { useCallback, useEffect, useMemo, useRef, useState } from 'react'

let stableUidSeq = 0
function useStableId(prefix: string): string {
  const ref = useRef<string | null>(null)
  if (ref.current === null) {
    stableUidSeq += 1
    ref.current = `${prefix}-${stableUidSeq}`
  }
  return ref.current
}

interface PluginPanelProps {
  pluginId?: string
  sdk: any
}

interface SubscribePolicyConfig {
  enabled: boolean
  sites?: number[]
  filter_groups?: string[]
  downloader?: string
  target_storage?: string
  save_path?: string
  quality?: string
  resolution?: string
  effect?: string
  release_group?: string
  include?: string
  exclude?: string
  custom_words?: string
  best_version?: boolean
  best_version_full?: boolean
  hold_for_best_version?: boolean
  replace_old_on_upgrade?: boolean
  search_imdbid?: boolean
  skip_library_check?: boolean
  user_note?: string
}

interface TypedSubscribePolicies {
  movie: SubscribePolicyConfig
  tv: SubscribePolicyConfig
}

interface RankRule {
  id: string
  name: string
  enabled: boolean
  board_key?: string
  platform?: string
  web_type?: string
  country?: string
  season_mode?: string
  year?: number
  quarter?: string
  custom_url?: string
  media_type?: string
  limit?: number
  min_vote?: number
  min_year?: number
  all_seasons?: boolean
  subscribe_policy: TypedSubscribePolicies
}

interface SourceConfig {
  enabled: boolean
  cron: string
  notify: boolean
  use_proxy: boolean
  rsshub_base_url?: string
  sleep_min_sec?: number
  sleep_max_sec?: number
  stop_on_rate_limit?: boolean
  resolve_bangumi?: boolean
  weekly_cache?: boolean
  rules: RankRule[]
  default_policy: TypedSubscribePolicies
}

interface PluginConfig {
  version: number
  global: {
    enabled: boolean
    username: string
    exist_library_ok: boolean
    require_library_check: boolean
    skip_partial_library: boolean
    max_subscribe_per_run: number
    history_retention: number
    run_on_save?: boolean
  }
  sources: Record<string, SourceConfig>
}

interface ProviderSpec {
  id: string
  name: string
  description: string
  default_cron: string
  boards: Array<{ key: string; label: string; media_type?: string }>
}

interface DryRunEntry {
  title: string
  year?: string
  media_type: string
  season?: number | null
  rule_name?: string
  status: string
  reason: string
  library_source?: string
}

interface DryRunPreviewState {
  sourceId: string
  summary: string
  abortedReason?: string
  items: DryRunEntry[]
}

interface HostOptionsState {
  filter_groups: string[]
  downloaders: string[]
  target_storages: string[]
  sites: Array<{ id: number; name: string; domain: string; enabled: boolean }>
  proxy_enabled: boolean
  library_ready: boolean
  library_item_count: number
  media_server_count: number
}

interface ConfirmActionState {
  open: boolean
  danger: boolean
  title: string
  description: string
  impacts?: string[]
  confirmText: string
  onConfirm: () => Promise<void>
}

const SOURCE_ORDER = ['douban', 'maoyan', 'bangumi', 'mikan', 'netflix', 'anilist', 'custom_rss']

const CRON_PRESETS = [
  { label: '每天 08:00', value: '0 8 * * *' },
  { label: '每天 09:00', value: '0 9 * * *' },
  { label: '每 6 小时', value: '0 */6 * * *' },
  { label: '每周一 10:00', value: '0 10 * * 1' },
  { label: '每周三 11:00', value: '0 11 * * 3' },
]

const MAOYAN_PLATFORMS = [
  { value: 'all', label: '全网热度' },
  { value: 'tencent', label: '腾讯视频' },
  { value: 'iqiyi', label: '爱奇艺' },
  { value: 'mango', label: '芒果 TV' },
  { value: 'youku', label: '优酷' },
]

const MAOYAN_PLATFORM_MAP: Record<string, string> = Object.fromEntries(MAOYAN_PLATFORMS.map(p => [p.value, p.label]))

const MAOYAN_WEB_TYPES = [
  { value: 'tv', label: '网剧 / 电视剧' },
  { value: 'variety', label: '综艺' },
  { value: 'anime', label: '动漫' },
]

const NETFLIX_COUNTRIES = [
  { value: 'united-states', label: '美国 (US)' },
  { value: 'japan', label: '日本 (JP)' },
  { value: 'south-korea', label: '韩国 (KR)' },
  { value: 'hong-kong', label: '中国香港 (HK)' },
  { value: 'taiwan', label: '中国台湾 (TW)' },
  { value: 'united-kingdom', label: '英国 (GB)' },
]

const SEASON_MODE_OPTIONS = [
  { value: 'current', label: '本季（自动跨年）' },
  { value: 'prev', label: '上季' },
  { value: 'next', label: '下季' },
  { value: 'custom', label: '指定年份与季度' },
]

const QUARTER_OPTIONS = [
  { value: 'winter', label: '冬 (1月)' },
  { value: 'spring', label: '春 (4月)' },
  { value: 'summer', label: '夏 (7月)' },
  { value: 'autumn', label: '秋 (10月)' },
]

const MEDIA_TYPE_FILTER_OPTIONS = [
  { value: '', label: '全部' },
  { value: 'movie', label: '仅电影' },
  { value: 'tv', label: '仅电视剧' },
]

const CN_MEDIA_TYPE_OPTIONS = [
  { value: '电影', label: '电影' },
  { value: '电视剧', label: '电视剧' },
]

const BLACKLIST_SCOPE_OPTIONS = [
  { value: 'all', label: '整部 / 全部季' },
  { value: 'season', label: '仅指定季' },
]

const IMPORT_MODE_OPTIONS = [
  { value: 'append', label: '追加（按 ID 跳过重复）' },
  { value: 'replace', label: '替换全部规则' },
]

const STATUS_META: Record<string, { label: string; tone: 'ok' | 'info' | 'neutral' | 'warn' | 'err' }> = {
  subscribed: { label: '已订阅', tone: 'ok' },
  library_exists: { label: '媒体库已存在', tone: 'info' },
  subscribe_exists: { label: '订阅已存在', tone: 'neutral' },
  blacklisted: { label: '黑名单忽略', tone: 'warn' },
  filtered: { label: '已过滤', tone: 'neutral' },
  unrecognized: { label: '未识别 / 季号不明', tone: 'warn' },
  error: { label: '异常拦截', tone: 'err' },
}

const HISTORY_PAGE_STEP = 60

function emptyPolicy(): SubscribePolicyConfig {
  return { enabled: false, sites: [], filter_groups: [] }
}

function emptyTypedPolicies(): TypedSubscribePolicies {
  return { movie: emptyPolicy(), tv: emptyPolicy() }
}

function normalizeTypedPolicies(raw?: Partial<TypedSubscribePolicies>): TypedSubscribePolicies {
  return {
    movie: { ...emptyPolicy(), ...(raw?.movie || {}) },
    tv: { ...emptyPolicy(), ...(raw?.tv || {}) },
  }
}

function normalizeConfig(raw: PluginConfig): PluginConfig {
  const g = raw.global || ({} as PluginConfig['global'])
  return {
    ...raw,
    global: {
      enabled: !!g.enabled,
      username: g.username || '榜单自动订阅',
      exist_library_ok: !!g.exist_library_ok,
      require_library_check: g.require_library_check !== false,
      skip_partial_library: g.skip_partial_library !== false,
      max_subscribe_per_run: typeof g.max_subscribe_per_run === 'number' ? Math.max(0, g.max_subscribe_per_run) : 10,
      history_retention: typeof g.history_retention === 'number' ? Math.max(0, g.history_retention) : 500,
      run_on_save: !!g.run_on_save,
    },
  }
}

function cloneConfig(cfg: PluginConfig): PluginConfig {
  return JSON.parse(JSON.stringify(cfg)) as PluginConfig
}

function createDefaultRule(sourceId: string, spec?: ProviderSpec): RankRule {
  const firstBoard = spec?.boards?.[0]
  return {
    id: `${sourceId}-${Date.now().toString(36)}`,
    name: firstBoard?.label || '新建榜单规则',
    enabled: true,
    board_key: firstBoard?.key || (sourceId === 'custom_rss' ? 'custom_rss' : ''),
    platform: sourceId === 'maoyan' ? 'all' : '',
    web_type: sourceId === 'maoyan' ? 'tv' : '',
    country: sourceId === 'netflix' ? 'united-states' : '',
    season_mode: ['bangumi', 'mikan', 'anilist'].includes(sourceId) ? 'current' : '',
    year: new Date().getFullYear(),
    quarter: 'winter',
    custom_url: '',
    media_type: firstBoard?.media_type || '',
    limit: 20,
    min_vote: 0,
    min_year: 0,
    all_seasons: false,
    subscribe_policy: emptyTypedPolicies(),
  }
}

function unpack(res: any): any {
  if (res && typeof res === 'object' && 'data' in res && res.data !== undefined) {
    return res.data
  }
  return res
}

function summarizePolicy(policy?: SubscribePolicyConfig): string {
  if (!policy || !policy.enabled) return '沿用主程序全局默认'
  const parts: string[] = []
  if (policy.downloader) parts.push(`下载器 ${policy.downloader}`)
  if (policy.target_storage) parts.push(`存储 ${policy.target_storage}`)
  if (policy.save_path) parts.push(`路径 ${policy.save_path}`)
  if (policy.filter_groups && policy.filter_groups.length > 0) parts.push(`规则组 ${policy.filter_groups.join('/')}`)
  if (policy.sites && policy.sites.length > 0) parts.push(`限定 ${policy.sites.length} 站`)
  if (policy.best_version) {
    const mode = policy.best_version_full ? '整季洗版' : '按集洗版'
    parts.push(policy.replace_old_on_upgrade ? `${mode}+替旧` : mode)
  }
  if (policy.skip_library_check) parts.push('跳过库查重')
  return parts.length > 0 ? parts.join(' · ') : '已启用覆写（字段均走默认）'
}

/**
 * 兼容 HTTPS 与局域网 HTTP 环境的可靠剪贴板复制：返回真实成败，杜绝静默假成功。
 */
async function copyTextReliable(text: string): Promise<boolean> {
  if (!text) return false
  try {
    if (typeof navigator !== 'undefined' && navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    // 降级走 execCommand
  }
  try {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    ta.style.pointerEvents = 'none'
    document.body.appendChild(ta)
    ta.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    return ok
  } catch {
    return false
  }
}

/**
 * 统计当前编辑态与已持久化基线的脏字段组数（供 UnsavedChangesBar 展示）。
 */
function countConfigDiff(a: PluginConfig | null, b: PluginConfig | null): number {
  if (!a || !b) return 0
  let diff = 0
  const gKeys: Array<keyof PluginConfig['global']> = [
    'enabled',
    'username',
    'exist_library_ok',
    'require_library_check',
    'skip_partial_library',
    'max_subscribe_per_run',
    'history_retention',
    'run_on_save',
  ]
  for (const k of gKeys) {
    if (a.global[k] !== b.global[k]) diff++
  }
  for (const sid of SOURCE_ORDER) {
    const sa = a.sources[sid]
    const sb = b.sources[sid]
    if (JSON.stringify(sa) !== JSON.stringify(sb)) diff++
  }
  return diff
}

/**
 * 可复用的订阅策略编辑器正文（无嵌套弹窗，用于来源默认策略弹窗 & 规则弹窗内部页签）。
 */
function PolicyEditorFields({
  sdk,
  mediaType,
  draft,
  onChange,
  hostOptions,
  inheritedSummary,
}: {
  sdk: any
  mediaType: 'movie' | 'tv'
  draft: SubscribePolicyConfig
  onChange: (updater: (prev: SubscribePolicyConfig) => SubscribePolicyConfig) => void
  hostOptions: HostOptionsState
  inheritedSummary?: string
}) {
  const { Well, InlineNote, SectionHeader, Label, Input, SearchInput, Select, Switch, Button } = sdk.ui
  const uid = useStableId('rs')
  const [siteQuery, setSiteQuery] = useState('')

  const downloaderOptions = useMemo(
    () => [{ value: '', label: '默认下载器' }, ...hostOptions.downloaders.map(d => ({ value: d, label: d }))],
    [hostOptions.downloaders],
  )
  const storageOptions = useMemo(
    () => [{ value: '', label: '自动匹配目录规则' }, ...hostOptions.target_storages.map(st => ({ value: st, label: st }))],
    [hostOptions.target_storages],
  )
  const filteredSites = useMemo(() => {
    const q = siteQuery.trim().toLowerCase()
    if (!q) return hostOptions.sites
    return hostOptions.sites.filter(s => s.name.toLowerCase().includes(q) || s.domain.toLowerCase().includes(q))
  }, [hostOptions.sites, siteQuery])

  const selectedSiteIds = draft.sites || []

  return (
    <div className="space-y-4">
      {inheritedSummary && (
        <InlineNote tone="neutral">
          当前继承来源默认（{mediaType === 'movie' ? '电影' : '电视剧'}）：<span className="text-[var(--fg-primary)]">{inheritedSummary}</span>
        </InlineNote>
      )}

      <Well padding="sm" className="flex items-center justify-between gap-3">
        <div>
          <div className="text-xs font-semibold text-[var(--fg-primary)]">
            启用{mediaType === 'movie' ? '电影' : '电视剧'}订阅参数覆写
          </div>
          <div className="mt-0.5 text-xs text-[var(--fg-muted)]">开启后按整块生效，留空字段沿用主程序全局默认</div>
        </div>
        <Switch
          aria-label={`启用${mediaType === 'movie' ? '电影' : '电视剧'}订阅参数覆写`}
          checked={draft.enabled}
          onCheckedChange={(v: boolean) => onChange(p => ({ ...p, enabled: v }))}
        />
      </Well>

      <div className={draft.enabled ? 'space-y-4' : 'space-y-4 opacity-50 pointer-events-none'}>
        {/* 分组 1：下载与存储 */}
        <div className="space-y-2.5">
          <SectionHeader title="下载与存储" />
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <Label htmlFor={`${uid}-dl`}>下载器</Label>
              <Select
                id={`${uid}-dl`}
                value={draft.downloader || ''}
                options={downloaderOptions}
                onValueChange={(val: string) => onChange(p => ({ ...p, downloader: val }))}
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-st`}>目标存储</Label>
              <Select
                id={`${uid}-st`}
                value={draft.target_storage || ''}
                options={storageOptions}
                onValueChange={(val: string) => onChange(p => ({ ...p, target_storage: val }))}
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor={`${uid}-path`}>保存路径（留空自动匹配目录规则）</Label>
              <Input
                id={`${uid}-path`}
                value={draft.save_path || ''}
                onChange={(e: any) => onChange(p => ({ ...p, save_path: e.target.value }))}
                placeholder="/media/Anime/日番"
                className="font-mono text-xs"
              />
            </div>
          </div>
        </div>

        {/* 分组 2：过滤规则与站点 */}
        <div className="space-y-2.5">
          <SectionHeader title="过滤规则与站点" />
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Well padding="sm" className="space-y-2">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-[var(--fg-secondary)]">过滤规则组</span>
                {(draft.filter_groups || []).length > 0 && (
                  <Button
                    size="xs"
                    variant="ghost"
                    onClick={() => onChange(p => ({ ...p, filter_groups: [] }))}
                  >
                    清空
                  </Button>
                )}
              </div>
              <div className="flex flex-wrap gap-1.5">
                {hostOptions.filter_groups.length === 0 ? (
                  <span className="text-xs text-[var(--fg-muted)]">宿主未返回自定义规则组</span>
                ) : (
                  hostOptions.filter_groups.map(fg => {
                    const active = (draft.filter_groups || []).includes(fg)
                    return (
                      <button
                        key={fg}
                        type="button"
                        aria-pressed={active}
                        onClick={() =>
                          onChange(p => {
                            const cur = p.filter_groups || []
                            const next = active ? cur.filter(x => x !== fg) : [...cur, fg]
                            return { ...p, filter_groups: next }
                          })
                        }
                        className={`rounded-md px-2 py-1 text-xs transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                          active
                            ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                            : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]'
                        }`}
                      >
                        {fg}
                      </button>
                    )
                  })
                )}
              </div>
            </Well>

            <Well padding="sm" className="space-y-2">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-[var(--fg-secondary)]">
                  限定订阅站点
                  {selectedSiteIds.length > 0 && (
                    <span className="ml-1 font-mono tabular-nums text-[var(--accent-text)]">({selectedSiteIds.length})</span>
                  )}
                </span>
                <div className="flex items-center gap-1">
                  {hostOptions.sites.length > 0 && (
                    <Button
                      size="xs"
                      variant="ghost"
                      onClick={() => onChange(p => ({ ...p, sites: hostOptions.sites.map(s => s.id) }))}
                    >
                      全选
                    </Button>
                  )}
                  {selectedSiteIds.length > 0 && (
                    <Button size="xs" variant="ghost" onClick={() => onChange(p => ({ ...p, sites: [] }))}>
                      清空
                    </Button>
                  )}
                </div>
              </div>
              {hostOptions.sites.length > 6 && (
                <SearchInput size="sm" value={siteQuery} onValueChange={setSiteQuery} placeholder="筛选站点..." />
              )}
              <div className="flex max-h-24 flex-wrap gap-1.5 overflow-y-auto">
                {filteredSites.length === 0 ? (
                  <span className="text-xs text-[var(--fg-muted)]">
                    {hostOptions.sites.length === 0 ? '宿主未配置站点（留空走默认站点）' : '无匹配站点'}
                  </span>
                ) : (
                  filteredSites.map(site => {
                    const active = selectedSiteIds.includes(site.id)
                    return (
                      <button
                        key={site.id}
                        type="button"
                        aria-pressed={active}
                        onClick={() =>
                          onChange(p => {
                            const cur = p.sites || []
                            const next = active ? cur.filter(x => x !== site.id) : [...cur, site.id]
                            return { ...p, sites: next }
                          })
                        }
                        className={`rounded-md px-2 py-1 text-xs transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                          active
                            ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                            : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]'
                        }`}
                      >
                        {site.name}
                      </button>
                    )
                  })
                )}
              </div>
            </Well>

            <div>
              <Label htmlFor={`${uid}-inc`}>包含关键词 / 正则</Label>
              <Input
                id={`${uid}-inc`}
                value={draft.include || ''}
                onChange={(e: any) => onChange(p => ({ ...p, include: e.target.value }))}
                placeholder="如 LoliHouse|简繁"
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-exc`}>排除关键词 / 正则</Label>
              <Input
                id={`${uid}-exc`}
                value={draft.exclude || ''}
                onChange={(e: any) => onChange(p => ({ ...p, exclude: e.target.value }))}
                placeholder="如 CR|Baha"
              />
            </div>
          </div>
        </div>

        {/* 分组 3：洗版与高级开关 */}
        <div className="space-y-2.5">
          <SectionHeader title="洗版与入库策略" />
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <Well padding="xs" className="flex items-center justify-between gap-2">
              <span className="text-xs text-[var(--fg-primary)]">开启洗版</span>
              <Switch
                aria-label="开启洗版"
                checked={!!draft.best_version}
                onCheckedChange={(v: boolean) => onChange(p => ({ ...p, best_version: v }))}
              />
            </Well>
            <Well padding="xs" className="flex items-center justify-between gap-2">
              <span className="text-xs text-[var(--fg-primary)]">跳过媒体库已存在拦截</span>
              <Switch
                aria-label="跳过媒体库已存在拦截"
                checked={!!draft.skip_library_check}
                onCheckedChange={(v: boolean) => onChange(p => ({ ...p, skip_library_check: v }))}
              />
            </Well>
            {draft.best_version && (
              <>
                {mediaType === 'tv' && (
                  <Well padding="xs" className="flex items-center justify-between gap-2">
                    <span className="text-xs text-[var(--fg-primary)]">仅整季合集包洗版</span>
                    <Switch
                      aria-label="仅整季合集包洗版"
                      checked={!!draft.best_version_full}
                      onCheckedChange={(v: boolean) => onChange(p => ({ ...p, best_version_full: v }))}
                    />
                  </Well>
                )}
                <Well padding="xs" className="flex items-center justify-between gap-2">
                  <span className="text-xs text-[var(--fg-primary)]">同集洗版自动替旧</span>
                  <Switch
                    aria-label="同集洗版自动替旧"
                    checked={!!draft.replace_old_on_upgrade}
                    onCheckedChange={(v: boolean) => onChange(p => ({ ...p, replace_old_on_upgrade: v }))}
                  />
                </Well>
                <Well padding="xs" className="flex items-center justify-between gap-2">
                  <span className="text-xs text-[var(--fg-primary)]">完结转洗版待机</span>
                  <Switch
                    aria-label="完结转洗版待机"
                    checked={!!draft.hold_for_best_version}
                    onCheckedChange={(v: boolean) => onChange(p => ({ ...p, hold_for_best_version: v }))}
                  />
                </Well>
              </>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

export default function RankSubscribePanel({ pluginId = 'RankSubscribe', sdk }: PluginPanelProps) {
  const { ui, api, toast, lucide } = sdk
  const {
    Surface,
    Well,
    Button,
    Badge,
    StatusDot,
    InlineNote,
    SectionHeader,
    EmptyState,
    Skeleton,
    Input,
    SearchInput,
    Textarea,
    Label,
    NumberInput,
    Select,
    Switch,
    Checkbox,
    SegmentedControl,
    ConfirmDialog,
    DangerConfirmDialog,
    UnsavedChangesBar,
    useUnsavedGuard,
    QueryErrorState,
    Tabs,
    TabsList,
    TabsTrigger,
    TabsContent,
    Dialog,
    DialogContent,
    DialogHeader,
    DialogTitle,
    DialogDescription,
    DialogBody,
    DialogFooter,
    DropdownMenu,
    DropdownMenuTrigger,
    DropdownMenuContent,
    DropdownMenuItem,
    DropdownMenuSeparator,
  } = ui

  const {
    ChevronDown,
    Copy,
    Download,
    Edit3,
    Eye,
    Film,
    FlaskConical,
    Pause,
    Play,
    Plus,
    RefreshCw,
    RotateCcw,
    ScrollText,
    Settings,
    ShieldAlert,
    ShieldCheck,
    Trash2,
    Upload,
    X,
  } = lucide

  const base = `plugin/${encodeURIComponent(pluginId)}/action`
  const uid = useStableId('rs')

  const [activeTab, setActiveTab] = useState<'config' | 'subscribes' | 'history' | 'blacklist'>('config')
  const [selectedNav, setSelectedNav] = useState<string>('global')
  const [busy, setBusy] = useState<string | null>(null)
  const [initialLoading, setInitialLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)

  const [providers, setProviders] = useState<ProviderSpec[]>([])
  const [savedConfig, setSavedConfig] = useState<PluginConfig | null>(null)
  const [config, setConfig] = useState<PluginConfig | null>(null)
  const [statusData, setStatusData] = useState<any>(null)
  const [hostOptions, setHostOptions] = useState<HostOptionsState>({
    filter_groups: [],
    downloaders: [],
    target_storages: ['local', 'u115'],
    sites: [],
    proxy_enabled: false,
    library_ready: false,
    library_item_count: 0,
    media_server_count: 0,
  })

  const [subscribes, setSubscribes] = useState<any[]>([])
  const [historyItems, setHistoryItems] = useState<any[]>([])
  const [blacklistItems, setBlacklistItems] = useState<any[]>([])
  const [testResult, setTestResult] = useState<Record<string, { ok: boolean; message: string; samples: any[] }>>({})
  const [dryRunPreview, setDryRunPreview] = useState<DryRunPreviewState | null>(null)

  // 列表筛选与分页状态
  const [subSearch, setSubSearch] = useState('')
  const [subSourceFilter, setSubSourceFilter] = useState('all')
  const [selectedSubIDs, setSelectedSubIDs] = useState<number[]>([])

  const [histSearch, setHistSearch] = useState('')
  const [histStatusFilter, setHistStatusFilter] = useState('all')
  const [histSourceFilter, setHistSourceFilter] = useState('all')
  const [histVisibleCount, setHistVisibleCount] = useState(HISTORY_PAGE_STEP)

  const [blSearch, setBlSearch] = useState('')

  // 弹窗 1：单条榜单规则编辑（单弹窗三段切换，零嵌套！）
  const [ruleModal, setRuleModal] = useState<{
    open: boolean
    sourceId: string
    index: number
    tab: 'basic' | 'movie' | 'tv'
    draft: RankRule | null
  }>({
    open: false,
    sourceId: 'douban',
    index: -1,
    tab: 'basic',
    draft: null,
  })

  // 弹窗 2：来源默认订阅策略编辑器（独立打开，不与规则弹窗叠加）
  const [sourcePolicyModal, setSourcePolicyModal] = useState<{
    open: boolean
    sourceId: string
    mediaType: 'movie' | 'tv'
    draft: SubscribePolicyConfig
  }>({
    open: false,
    sourceId: 'douban',
    mediaType: 'movie',
    draft: emptyPolicy(),
  })

  // 弹窗 3：规则 JSON 导出 / 导入
  const [shareModal, setShareModal] = useState<{
    open: boolean
    sourceId: string
    mode: 'append' | 'replace'
    jsonText: string
  }>({
    open: false,
    sourceId: 'douban',
    mode: 'append',
    jsonText: '',
  })

  // 弹窗 4：历史补充编辑
  const [supplementModal, setSupplementModal] = useState<{
    open: boolean
    unique: string
    title: string
    media_type: string
    year: string
    tmdb_id: string
    douban_id: string
    bangumi_id: string
    season: string
    exist_ok: boolean
  }>({
    open: false,
    unique: '',
    title: '',
    media_type: '电视剧',
    year: '',
    tmdb_id: '',
    douban_id: '',
    bangumi_id: '',
    season: '',
    exist_ok: false,
  })

  // 弹窗 5：手动添加黑名单
  const [blModal, setBlModal] = useState<{
    open: boolean
    title: string
    media_type: string
    year: string
    scope: 'all' | 'season'
    season: string
    tmdb_id: string
    douban_id: string
    bangumi_id: string
    note: string
  }>({
    open: false,
    title: '',
    media_type: '电视剧',
    year: '',
    scope: 'all',
    season: '',
    tmdb_id: '',
    douban_id: '',
    bangumi_id: '',
    note: '',
  })

  // 统一二次确认弹窗状态（支持普通确认 & 高危影响清单确认）
  const [confirmState, setConfirmState] = useState<ConfirmActionState>({
    open: false,
    danger: false,
    title: '',
    description: '',
    confirmText: '确认',
    onConfirm: async () => {},
  })
  const [confirmBusy, setConfirmBusy] = useState(false)

  const openConfirm = (opts: Omit<ConfirmActionState, 'open'>) => {
    setConfirmState({ open: true, ...opts })
  }

  const runConfirmedAction = async () => {
    setConfirmBusy(true)
    try {
      await confirmState.onConfirm()
      setConfirmState(p => ({ ...p, open: false }))
    } catch (err: any) {
      toast.error(err?.message || '操作失败')
    } finally {
      setConfirmBusy(false)
    }
  }

  // 脏态追踪 + 未保存护栏
  const dirtyCount = useMemo(() => countConfigDiff(config, savedConfig), [config, savedConfig])
  const isDirty = dirtyCount > 0
  const isDirtyRef = useRef(isDirty)
  isDirtyRef.current = isDirty

  const guard = useUnsavedGuard(isDirty, { count: dirtyCount })

  // 拆分配置加载与运行时数据加载：运行时刷新绝不静默冲毁未保存草稿
  const loadRuntimeData = useCallback(async () => {
    const [stRes, optRes, subRes, histRes, blRes] = await Promise.all([
      api.get(`${base}/status`).catch(() => null),
      api.get(`${base}/options`).catch(() => null),
      api.get(`${base}/subscribes`).catch(() => null),
      api.get(`${base}/history`).catch(() => null),
      api.get(`${base}/blacklist`).catch(() => null),
    ])
    const st = unpack(stRes)
    if (st) setStatusData(st)
    const opt = unpack(optRes)
    if (opt) {
      setHostOptions({
        filter_groups: Array.isArray(opt.filter_groups) ? opt.filter_groups : [],
        downloaders: Array.isArray(opt.downloaders) ? opt.downloaders : [],
        target_storages: Array.isArray(opt.target_storages) && opt.target_storages.length > 0 ? opt.target_storages : ['local', 'u115'],
        sites: Array.isArray(opt.sites) ? opt.sites : [],
        proxy_enabled: !!opt.proxy_enabled,
        library_ready: !!opt.library_ready,
        library_item_count: Number(opt.library_item_count) || 0,
        media_server_count: Number(opt.media_server_count) || 0,
      })
    }
    const subs = unpack(subRes)
    if (subs) setSubscribes(Array.isArray(subs?.items) ? subs.items : [])
    const hist = unpack(histRes)
    if (hist) setHistoryItems(Array.isArray(hist?.items) ? hist.items : [])
    const bl = unpack(blRes)
    if (bl) setBlacklistItems(Array.isArray(bl?.items) ? bl.items : [])
  }, [api, base])

  const loadAll = useCallback(
    async (opts?: { forceReloadConfig?: boolean }) => {
      setBusy('load')
      setLoadError(null)
      try {
        const shouldFetchConfig = opts?.forceReloadConfig || !isDirtyRef.current
        const [provRes, cfgRes] = await Promise.all([
          api.get(`${base}/providers`),
          shouldFetchConfig ? api.get(`${base}/config`) : Promise.resolve(null),
        ])
        const prov = unpack(provRes)
        if (Array.isArray(prov?.providers)) setProviders(prov.providers)
        if (shouldFetchConfig) {
          const cfg = unpack(cfgRes)
          if (!cfg || typeof cfg !== 'object' || !cfg.global || !cfg.sources) {
            throw new Error('插件返回的配置结构无效')
          }
          const normalized = normalizeConfig(cfg as PluginConfig)
          setSavedConfig(cloneConfig(normalized))
          setConfig(normalized)
        }
        await loadRuntimeData()
      } catch (err: any) {
        const msg = err?.message || '无法加载榜单自动订阅助手配置'
        if (!savedConfig) setLoadError(msg)
        else toast.error(msg)
      } finally {
        setBusy(null)
        setInitialLoading(false)
      }
    },
    [api, base, loadRuntimeData, savedConfig, toast],
  )

  useEffect(() => {
    void loadAll({ forceReloadConfig: true })
  }, [])

  const persistConfig = useCallback(
    async (nextCfg: PluginConfig, successMsg = '配置已保存'): Promise<boolean> => {
      setBusy('save')
      try {
        const rawRes = await api.post(`${base}/config`, nextCfg)
        const res = unpack(rawRes)
        if (res?.success === false) {
          toast.error(res?.message || '保存配置失败')
          return false
        }
        const applied = normalizeConfig((res?.config || nextCfg) as PluginConfig)
        setSavedConfig(cloneConfig(applied))
        setConfig(applied)
        if (Array.isArray(res?.warnings) && res.warnings.length > 0) {
          toast.warning('已保存（存在自动防空转调整）', res.warnings.join('；'))
        } else {
          toast.success(res?.message || successMsg)
        }
        await loadRuntimeData()
        return true
      } catch (err: any) {
        toast.error(err?.message || '保存失败')
        return false
      } finally {
        setBusy(null)
      }
    },
    [api, base, loadRuntimeData, toast],
  )

  // Cmd+S / Ctrl+S 快捷保存未保存内联表单
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') {
        if (isDirtyRef.current && config && busy !== 'save') {
          e.preventDefault()
          void persistConfig(config)
        }
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [busy, config, persistConfig])

  const providerById = useMemo(() => {
    const m: Record<string, ProviderSpec> = {}
    for (const p of providers) m[p.id] = p
    return m
  }, [providers])

  const sourceStatusById = useMemo(() => {
    const m: Record<string, any> = {}
    if (Array.isArray(statusData?.sources)) {
      for (const s of statusData.sources) m[s.id] = s.run_status
    }
    return m
  }, [statusData])

  const boardLabelMap = useMemo(() => {
    const m: Record<string, Record<string, string>> = {}
    for (const p of providers) {
      m[p.id] = {}
      for (const b of p.boards || []) m[p.id][b.key] = b.label
    }
    return m
  }, [providers])

  const sourceFilterOptions = useMemo(
    () => [
      { value: 'all', label: '全部来源' },
      ...SOURCE_ORDER.map(sid => ({ value: sid, label: providerById[sid]?.name || sid })),
      { value: 'unknown', label: '未知来源' },
    ],
    [providerById],
  )

  const histSourceOptions = useMemo(
    () => [
      { value: 'all', label: '全部来源' },
      ...SOURCE_ORDER.map(sid => ({ value: sid, label: providerById[sid]?.name || sid })),
    ],
    [providerById],
  )

  const histStatusOptions = useMemo(
    () => [
      { value: 'all', label: '全部状态' },
      ...Object.entries(STATUS_META).map(([k, v]) => ({ value: k, label: v.label })),
    ],
    [],
  )

  const updateSource = (sid: string, updater: (prev: SourceConfig) => SourceConfig) => {
    setConfig(prev => {
      if (!prev) return prev
      const cur = prev.sources[sid]
      if (!cur) return prev
      return { ...prev, sources: { ...prev.sources, [sid]: updater(cur) } }
    })
  }

  // 立即运行 / 核验试跑：正式运行前若有未保存更改，先自动落盘防止“测草稿却跑旧库”
  const runSourceNow = async (sid: string, dryRun = false) => {
    if (!config) return
    if (isDirty) {
      const ok = await persistConfig(config, '已自动保存当前修改')
      if (!ok) return
    }
    setBusy(`${dryRun ? 'dry' : 'run'}:${sid}`)
    try {
      const res = unpack(await api.post(`${base}/run`, { source_id: sid, dry_run: dryRun }))
      if (dryRun) {
        const previewItems: DryRunEntry[] = []
        if (Array.isArray(res?.results)) {
          for (const r of res.results) {
            if (Array.isArray(r?.preview_items)) previewItems.push(...r.preview_items)
          }
        }
        setDryRunPreview({
          sourceId: sid,
          summary: res?.summary || '核验试跑完成',
          abortedReason: res?.aborted_reason || '',
          items: previewItems,
        })
        if (res?.aborted_reason) {
          toast.warning('媒体库核验未通过，已熔断拦截', res.aborted_reason)
        } else {
          toast.info(res?.summary || '核验试跑完成（未实际下单）')
        }
      } else {
        if (res?.success === false) {
          toast.warning(res?.summary || res?.message || '运行被拦截或失败')
        } else {
          toast.success(res?.summary || '执行完成')
        }
        await loadRuntimeData()
      }
    } catch (err: any) {
      toast.error(err?.message || (dryRun ? '核验试跑失败' : '执行失败'))
    } finally {
      setBusy(null)
    }
  }

  const testSource = async (sid: string) => {
    if (!config) return
    setBusy(`test:${sid}`)
    try {
      const res = unpack(await api.post(`${base}/test`, { source_id: sid, source: config.sources[sid] }))
      setTestResult(prev => ({
        ...prev,
        [sid]: {
          ok: !!res?.ok,
          message: res?.message || (res?.ok ? '连通正常' : '连通失败'),
          samples: Array.isArray(res?.samples) ? res.samples : [],
        },
      }))
      if (res?.ok) toast.success(res.message || '连通性测试通过')
      else toast.warning(res?.message || '连通性测试失败')
    } catch (err: any) {
      toast.error(err?.message || '连通性测试异常')
    } finally {
      setBusy(null)
    }
  }

  const openExportImport = async (sid: string) => {
    setBusy(`export:${sid}`)
    try {
      const res = unpack(await api.post(`${base}/rules/export`, { source_id: sid }))
      setShareModal({
        open: true,
        sourceId: sid,
        mode: 'append',
        jsonText: JSON.stringify(res, null, 2),
      })
    } catch (err: any) {
      toast.error(err?.message || '导出规则失败')
    } finally {
      setBusy(null)
    }
  }

  const doImportRules = async () => {
    let parsed: any
    try {
      parsed = JSON.parse(shareModal.jsonText)
    } catch {
      toast.error('规则 JSON 格式无效，请检查括号与逗号语法')
      return
    }
    setBusy('import')
    try {
      const res = unpack(
        await api.post(`${base}/rules/import`, {
          source_id: shareModal.sourceId,
          mode: shareModal.mode,
          bundle: parsed,
        }),
      )
      if (res?.success === false) {
        toast.error(res?.message || '导入失败')
        return
      }
      if (res?.config) {
        const normalized = normalizeConfig(res.config as PluginConfig)
        setSavedConfig(cloneConfig(normalized))
        setConfig(normalized)
      }
      toast.success(`已导入规则（当前共 ${res?.rule_count ?? 0} 条）`)
      setShareModal(p => ({ ...p, open: false }))
    } catch (err: any) {
      toast.error(err?.message || '导入规则失败')
    } finally {
      setBusy(null)
    }
  }

  const handleImportClick = () => {
    try {
      JSON.parse(shareModal.jsonText)
    } catch {
      toast.error('规则 JSON 格式无效，请先修正后再导入')
      return
    }
    if (shareModal.mode === 'replace') {
      openConfirm({
        danger: true,
        title: '确认替换该来源的全部监听规则？',
        description: `来源「${providerById[shareModal.sourceId]?.name || shareModal.sourceId}」的现有规则将被清空并替换为导入内容。`,
        impacts: ['原有规则的自定义筛选阈值与单条策略覆写将全部被覆盖', '已创建的活动订阅、历史记录与黑名单不受影响'],
        confirmText: '确认替换',
        onConfirm: doImportRules,
      })
      return
    }
    void doImportRules()
  }

  // 规则弹窗保存：直接构建配置并落盘，避免“草稿二次保存”心智断层
  const saveRuleImmediately = async () => {
    if (!ruleModal.draft || !config) return
    const draft = { ...ruleModal.draft, name: ruleModal.draft.name.trim() }
    if (!draft.name) {
      toast.error('请填写规则名称')
      return
    }
    if ((ruleModal.sourceId === 'custom_rss' || draft.board_key === 'custom_rss') && !(draft.custom_url || '').trim()) {
      toast.error('请填写自定义 RSS 或豆列地址')
      return
    }
    const nextCfg = cloneConfig(config)
    const sc = nextCfg.sources[ruleModal.sourceId]
    if (!sc) return
    const nextRules = [...(sc.rules || [])]
    if (ruleModal.index >= 0 && ruleModal.index < nextRules.length) nextRules[ruleModal.index] = draft
    else nextRules.push(draft)
    sc.rules = nextRules
    const ok = await persistConfig(nextCfg, ruleModal.index >= 0 ? '规则已更新并保存' : '已新增规则并保存')
    if (ok) {
      setRuleModal(p => ({ ...p, open: false, draft: null }))
    }
  }

  const toggleRuleEnabledImmediately = async (sid: string, idx: number, enabled: boolean) => {
    if (!config) return
    const nextCfg = cloneConfig(config)
    const sc = nextCfg.sources[sid]
    if (!sc || !sc.rules[idx]) return
    sc.rules[idx].enabled = enabled
    await persistConfig(nextCfg, enabled ? '已启用该监听规则' : '已暂停该监听规则')
  }

  const deleteRuleImmediately = async (sid: string, idx: number) => {
    if (!config) return
    const nextCfg = cloneConfig(config)
    const sc = nextCfg.sources[sid]
    if (!sc) return
    sc.rules = sc.rules.filter((_, i) => i !== idx)
    await persistConfig(nextCfg, '已删除监听规则')
  }

  const openSourcePolicyEditor = (sourceId: string, mediaType: 'movie' | 'tv') => {
    if (!config) return
    const cur = normalizeTypedPolicies(config.sources[sourceId]?.default_policy)[mediaType]
    setSourcePolicyModal({
      open: true,
      sourceId,
      mediaType,
      draft: { ...emptyPolicy(), ...cur },
    })
  }

  const saveSourcePolicyImmediately = async () => {
    if (!config) return
    const { sourceId, mediaType, draft } = sourcePolicyModal
    const nextCfg = cloneConfig(config)
    const sc = nextCfg.sources[sourceId]
    if (!sc) return
    sc.default_policy = {
      ...normalizeTypedPolicies(sc.default_policy),
      [mediaType]: { ...draft },
    }
    const ok = await persistConfig(nextCfg, `已保存${mediaType === 'movie' ? '电影' : '电视剧'}默认订阅策略`)
    if (ok) {
      setSourcePolicyModal(p => ({ ...p, open: false }))
    }
  }

  const batchSubAction = async (action: 'pause' | 'resume' | 'delete' | 'block', ids: number[], scope: 'all' | 'season' = 'all') => {
    if (ids.length === 0) return
    setBusy(`sub:${action}`)
    try {
      if (action === 'pause' || action === 'resume') {
        await api.post(`${base}/subscribes/state`, { ids, state: action === 'pause' ? 'S' : 'R' })
        toast.success(action === 'pause' ? `已暂停 ${ids.length} 条订阅` : `已恢复 ${ids.length} 条订阅`)
      } else if (action === 'delete') {
        await api.post(`${base}/subscribes/delete`, { ids })
        toast.success(`已取消 ${ids.length} 条订阅`)
      } else {
        await api.post(`${base}/subscribes/block`, { ids, scope })
        toast.success(`已拉黑并取消 ${ids.length} 条订阅`)
      }
      setSelectedSubIDs(prev => prev.filter(id => !ids.includes(id)))
      await loadRuntimeData()
    } catch (err: any) {
      toast.error(err?.message || '操作失败')
    } finally {
      setBusy(null)
    }
  }

  const filteredSubs = useMemo(() => {
    const q = subSearch.trim().toLowerCase()
    return subscribes.filter(s => {
      if (subSourceFilter !== 'all' && s.source_id !== subSourceFilter) return false
      if (q && !String(s.name || '').toLowerCase().includes(q)) return false
      return true
    })
  }, [subscribes, subSearch, subSourceFilter])

  // 切换筛选条件时自动清理不可见订阅的勾选态，避免误伤隐藏条目
  useEffect(() => {
    const visibleSet = new Set(filteredSubs.map(s => s.id))
    setSelectedSubIDs(prev => {
      const next = prev.filter(id => visibleSet.has(id))
      return next.length === prev.length ? prev : next
    })
  }, [filteredSubs])

  const filteredHistory = useMemo(() => {
    const q = histSearch.trim().toLowerCase()
    return historyItems.filter(h => {
      if (histStatusFilter !== 'all' && h.status !== histStatusFilter) return false
      if (histSourceFilter !== 'all' && h.source_id !== histSourceFilter) return false
      if (q && !String(h.title || '').toLowerCase().includes(q) && !String(h.reason || '').toLowerCase().includes(q)) return false
      return true
    })
  }, [historyItems, histSearch, histStatusFilter, histSourceFilter])

  const filteredBlacklist = useMemo(() => {
    const q = blSearch.trim().toLowerCase()
    return blacklistItems.filter(b => {
      if (q && !String(b.title || '').toLowerCase().includes(q) && !String(b.note || '').toLowerCase().includes(q)) return false
      return true
    })
  }, [blacklistItems, blSearch])

  const enabledSourceCount = useMemo(() => {
    if (!config) return 0
    return SOURCE_ORDER.filter(id => config.sources?.[id]?.enabled).length
  }, [config])

  const allVisibleSubsSelected = filteredSubs.length > 0 && selectedSubIDs.length === filteredSubs.length

  const handleCopyID = async (label: string, val: string) => {
    const ok = await copyTextReliable(val)
    if (ok) toast.success(`已复制 ${label}: ${val}`)
    else toast.error('复制失败，请手动选中复制')
  }

  const handleNavChange = (nextNav: string) => {
    if (nextNav === selectedNav) return
    guard.confirmLeave(() => {
      if (savedConfig) setConfig(cloneConfig(savedConfig))
      setSelectedNav(nextNav)
    })
  }

  const handleTabChange = (nextTab: string) => {
    if (nextTab === activeTab) return
    guard.confirmLeave(() => {
      if (savedConfig) setConfig(cloneConfig(savedConfig))
      setActiveTab(nextTab as typeof activeTab)
    })
  }

  // 首屏加载骨架与错误恢复
  if (initialLoading) {
    return (
      <div className="space-y-4">
        <Surface padding="sm" className="flex items-center justify-between gap-3">
          <div className="flex items-center gap-2">
            <Skeleton className="h-7 w-24" />
            <Skeleton className="h-7 w-36" />
            <Skeleton className="h-7 w-40" />
          </div>
          <div className="flex items-center gap-2">
            <Skeleton className="h-7 w-24" />
            <Skeleton className="h-7 w-24" />
          </div>
        </Surface>
        <Surface className="space-y-3">
          <Skeleton className="h-5 w-40" />
          <Skeleton className="h-16 w-full" />
          <Skeleton className="h-16 w-full" />
        </Surface>
      </div>
    )
  }

  if (loadError || !config) {
    return (
      <QueryErrorState
        title="加载榜单自动订阅助手失败"
        error={loadError || '配置响应为空'}
        retrying={busy === 'load'}
        onRetry={() => void loadAll({ forceReloadConfig: true })}
      />
    )
  }

  const activeSourceCfg = selectedNav !== 'global' ? config.sources[selectedNav] : null
  const activeSourceSpec = selectedNav !== 'global' ? providerById[selectedNav] : null
  const activeSourceStatus = selectedNav !== 'global' ? sourceStatusById[selectedNav] : null
  const ruleBoardOptions = (providerById[ruleModal.sourceId]?.boards || []).map(b => ({
    value: b.key,
    label: b.label,
  }))
  const runAllDisabledReason = !config.global.enabled
    ? '请先在全局设置中开启插件总开关'
    : enabledSourceCount === 0
      ? '请先启用至少一个榜单来源'
      : ''

  return (
    <div className="space-y-4">
      {/* 单行紧凑状态与主操作栏（对齐 SeedCleaner，零重复页头、零套娃 KPI） */}
      <Surface padding="sm" className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2 min-w-0">
          <span
            className={`inline-flex items-center gap-1.5 h-7 px-2.5 rounded-md text-xs font-medium shrink-0 ${
              config.global.enabled
                ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
                : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]'
            }`}
          >
            <StatusDot status={config.global.enabled ? 'ok' : 'idle'} />
            {config.global.enabled ? '自动调度运行中' : '自动调度已停用'}
          </span>

          <span
            className={`inline-flex items-center gap-1.5 h-7 px-2.5 rounded-md text-xs font-medium shrink-0 ${
              hostOptions.library_ready
                ? 'bg-[var(--status-info-soft)] text-[var(--status-info)]'
                : 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]'
            }`}
            title={
              hostOptions.library_ready
                ? `已连接 ${hostOptions.media_server_count} 个媒体服，本地快照 ${hostOptions.library_item_count} 条`
                : '未连接可用媒体服务器且本地媒体库快照为空'
            }
          >
            {hostOptions.library_ready ? (
              <ShieldCheck className="h-3.5 w-3.5 shrink-0" />
            ) : (
              <ShieldAlert className="h-3.5 w-3.5 shrink-0" />
            )}
            <span className="tabular-nums">
              {hostOptions.library_ready
                ? `媒体库已就绪 (${hostOptions.library_item_count})`
                : '媒体库未同步 · 拦截保护'}
            </span>
          </span>

          <div className="inline-flex flex-wrap items-center gap-x-3 gap-y-1 h-7 px-2.5 rounded-md bg-[var(--tile-bg)] text-xs text-[var(--fg-secondary)] tabular-nums">
            <span>
              启用源 <strong className="font-mono text-[var(--fg-primary)]">{enabledSourceCount}/7</strong>
            </span>
            <span>
              订阅 <strong className="font-mono text-[var(--fg-primary)]">{subscribes.length}</strong>
            </span>
            <span>
              黑名单 <strong className="font-mono text-[var(--fg-primary)]">{blacklistItems.length}</strong>
            </span>
            <span>
              历史/账本{' '}
              <strong className="font-mono text-[var(--fg-primary)]">
                {historyItems.length}/{statusData?.stats?.ledger_total ?? 0}
              </strong>
            </span>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-1.5 shrink-0">
          <Button
            variant="secondary"
            size="xs"
            loading={busy === 'dry:all'}
            disabled={enabledSourceCount === 0}
            title={enabledSourceCount === 0 ? '请先启用至少一个榜单来源' : '完整核验媒体库与查重，绝不实际创建订阅'}
            onClick={() => void runSourceNow('all', true)}
          >
            <Eye className="h-3.5 w-3.5" /> 核验试跑
          </Button>
          <Button
            variant="tonal"
            size="xs"
            loading={busy === 'run:all'}
            disabled={Boolean(runAllDisabledReason)}
            title={runAllDisabledReason || '按当前配置执行全部已启用来源'}
            onClick={() => void runSourceNow('all', false)}
          >
            <Play className="h-3.5 w-3.5" /> 全源立即运行
          </Button>
          <Button
            variant="ghost"
            size="icon-sm"
            aria-label="刷新状态与列表"
            title={isDirty ? '刷新运行时数据（保留未保存配置）' : '刷新全部数据'}
            loading={busy === 'load'}
            onClick={() => void loadAll({ forceReloadConfig: !isDirty })}
          >
            <RefreshCw className="h-3.5 w-3.5" />
          </Button>
        </div>
      </Surface>

      {/* 媒体库未就绪预警条 */}
      {!hostOptions.library_ready && !config.global.exist_library_ok && (
        <InlineNote tone="warn">
          未检测到在线媒体服务器且本地媒体库快照为空。
          {config.global.require_library_check
            ? '当前已开启「强制核验媒体库可用」，自动运行将熔断拦截而不盲目下单；请先在媒体服务器设置中完成一次媒体库同步。'
            : '当前已关闭强制媒体库核验，存在重复拉取大量新订阅的风险，建议开启强制核验或先使用「核验试跑」。'}
        </InlineNote>
      )}

      {/* 演习试跑（Dry-Run）结果预览面板 */}
      {dryRunPreview && (
        <Surface padding="sm" className="space-y-3">
          <div className="flex items-start justify-between gap-3">
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <Badge tone={dryRunPreview.abortedReason ? 'err' : 'info'}>核验试跑（未实际下单）</Badge>
                <span className="text-xs font-medium text-[var(--fg-primary)]">{dryRunPreview.summary}</span>
              </div>
              {dryRunPreview.abortedReason && (
                <p className="mt-1 text-xs text-[var(--status-err)]">熔断原因：{dryRunPreview.abortedReason}</p>
              )}
            </div>
            <Button
              variant="ghost"
              size="icon-sm"
              aria-label="关闭试跑预览"
              title="关闭试跑预览"
              onClick={() => setDryRunPreview(null)}
            >
              <X className="h-3.5 w-3.5" />
            </Button>
          </div>

          {dryRunPreview.items.length > 0 && (
            <Well padding="none" className="max-h-72 overflow-y-auto divide-y divide-[var(--border-hairline)]">
              {dryRunPreview.items.map((it, idx) => {
                const st = STATUS_META[it.status] || { label: it.status, tone: 'neutral' as const }
                const previewLabel = it.status === 'subscribed' ? '预计新增' : st.label
                return (
                  <div key={`${it.title}-${idx}`} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
                    <div className="flex flex-wrap items-center gap-2 min-w-0">
                      <Badge tone={st.tone}>{previewLabel}</Badge>
                      <span className="font-medium text-[var(--fg-primary)]">
                        {it.title}
                        {it.media_type === '电视剧' && it.season != null ? ` S${String(it.season).padStart(2, '0')}` : ''}
                      </span>
                      {it.year && <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{it.year}</span>}
                      {it.rule_name && <span className="text-xs text-[var(--fg-muted)]">· {it.rule_name}</span>}
                    </div>
                    <span className="text-xs text-[var(--fg-secondary)]">{it.reason}</span>
                  </div>
                )
              })}
            </Well>
          )}
        </Surface>
      )}

      {/* 四大功能分段标签页（对齐 SeedCleaner segmented 样式，无重复图标间距） */}
      <Tabs value={activeTab} onValueChange={handleTabChange} className="space-y-3.5">
        <TabsList variant="segmented">
          <TabsTrigger value="config" variant="segmented">
            <Settings className="h-3.5 w-3.5" /> 榜单配置
          </TabsTrigger>
          <TabsTrigger value="subscribes" variant="segmented">
            <Film className="h-3.5 w-3.5" /> 订阅管理
            <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{subscribes.length}</span>
          </TabsTrigger>
          <TabsTrigger value="history" variant="segmented">
            <ScrollText className="h-3.5 w-3.5" /> 处理历史
            <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{historyItems.length}</span>
          </TabsTrigger>
          <TabsTrigger value="blacklist" variant="segmented">
            <ShieldAlert className="h-3.5 w-3.5" /> 黑名单
            <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{blacklistItems.length}</span>
          </TabsTrigger>
        </TabsList>

        {/* ==================== Tab 1: 榜单配置 ==================== */}
        <TabsContent value="config" className="space-y-3">
          {/* 移动端横向滚动配置导航条（避免 <lg 下滑 2.5 屏才见到配置） */}
          <div className="flex items-center gap-1.5 overflow-x-auto pb-1 lg:hidden mp-no-scrollbar">
            <button
              type="button"
              aria-current={selectedNav === 'global' ? 'page' : undefined}
              onClick={() => handleNavChange('global')}
              className={`inline-flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                selectedNav === 'global'
                  ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                  : 'bg-[var(--bg-surface)] text-[var(--fg-secondary)]'
              }`}
            >
              <StatusDot status={config.global.enabled ? 'ok' : 'idle'} />
              全局设置
            </button>
            {SOURCE_ORDER.map(sid => {
              const sc = config.sources[sid]
              const spec = providerById[sid]
              const st = sourceStatusById[sid]
              const hasErr = Boolean(st?.last_error)
              return (
                <button
                  key={sid}
                  type="button"
                  aria-current={selectedNav === sid ? 'page' : undefined}
                  onClick={() => handleNavChange(sid)}
                  className={`inline-flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                    selectedNav === sid
                      ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                      : 'bg-[var(--bg-surface)] text-[var(--fg-secondary)]'
                  }`}
                >
                  <StatusDot status={hasErr ? 'err' : sc?.enabled ? 'ok' : 'idle'} />
                  <span>{spec?.name || sid}</span>
                </button>
              )
            })}
          </div>

          <div className="grid grid-cols-1 gap-4 lg:grid-cols-12">
            {/* 桌面端左侧来源导航 */}
            <Surface padding="sm" className="hidden lg:block lg:col-span-3 self-start">
              <div className="space-y-1">
                <button
                  type="button"
                  aria-current={selectedNav === 'global' ? 'page' : undefined}
                  onClick={() => handleNavChange('global')}
                  className={`flex w-full items-center justify-between rounded-lg px-3 py-2 text-left text-xs font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                    selectedNav === 'global'
                      ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                      : 'text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)]'
                  }`}
                >
                  <span className="flex items-center gap-2">
                    <Settings className="h-3.5 w-3.5" /> 全局与防误订护栏
                  </span>
                  <StatusDot status={config.global.enabled ? 'ok' : 'idle'} />
                </button>
                <div className="my-1.5 border-t border-[var(--border-hairline)]" />
                {SOURCE_ORDER.map(sid => {
                  const sc = config.sources[sid]
                  const spec = providerById[sid]
                  const st = sourceStatusById[sid]
                  const hasErr = Boolean(st?.last_error)
                  const enabledRules = (sc?.rules || []).filter(r => r.enabled && (r.limit ?? 0) > 0).length
                  return (
                    <button
                      key={sid}
                      type="button"
                      aria-current={selectedNav === sid ? 'page' : undefined}
                      title={hasErr ? `上次运行异常：${st.last_error}` : undefined}
                      onClick={() => handleNavChange(sid)}
                      className={`flex w-full items-center justify-between rounded-lg px-3 py-2 text-left text-xs font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                        selectedNav === sid
                          ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                          : 'text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)]'
                      }`}
                    >
                      <span className="flex items-center gap-2 truncate">
                        <StatusDot status={hasErr ? 'err' : sc?.enabled ? 'ok' : 'idle'} />
                        <span className="truncate">{spec?.name || sid}</span>
                      </span>
                      <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">
                        {enabledRules}/{sc?.rules?.length || 0}
                      </span>
                    </button>
                  )
                })}
              </div>
            </Surface>

            {/* 右侧配置主面板 */}
            <div className="space-y-4 lg:col-span-9">
              {selectedNav === 'global' ? (
                <Surface className="space-y-4">
                  <SectionHeader
                    title="全局设置与防误订护栏"
                    description="控制总开关、媒体库入库核验安全阀、单次新增上限与去重账本保留"
                  />

                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <Well padding="sm" className="flex items-center justify-between gap-3">
                      <div className="min-w-0">
                        <div className="text-xs font-medium text-[var(--fg-primary)]">启用插件总开关</div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">关闭后停止所有数据源的定时任务</div>
                      </div>
                      <Switch
                        aria-label="启用插件总开关"
                        checked={config.global.enabled}
                        onCheckedChange={(v: boolean) =>
                          setConfig(p => (p ? { ...p, global: { ...p.global, enabled: v } } : p))
                        }
                      />
                    </Well>

                    <Well padding="sm" className="flex items-center justify-between gap-3">
                      <div className="min-w-0">
                        <div className="text-xs font-medium text-[var(--fg-primary)]">强制核验媒体库可用（推荐）</div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">媒体服离线且快照为空时熔断中止，防盲拉新订阅</div>
                      </div>
                      <Switch
                        aria-label="强制核验媒体库可用"
                        checked={config.global.require_library_check}
                        onCheckedChange={(v: boolean) =>
                          setConfig(p => (p ? { ...p, global: { ...p.global, require_library_check: v } } : p))
                        }
                      />
                    </Well>

                    <Well padding="sm" className="flex items-center justify-between gap-3">
                      <div className="min-w-0">
                        <div className="text-xs font-medium text-[var(--fg-primary)]">剧集已有部分入库集时也跳过</div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">目标季库里已有任意已入库剧集即跳过防重复下单</div>
                      </div>
                      <Switch
                        aria-label="剧集已有部分入库集时也跳过"
                        checked={config.global.skip_partial_library}
                        onCheckedChange={(v: boolean) =>
                          setConfig(p => (p ? { ...p, global: { ...p.global, skip_partial_library: v } } : p))
                        }
                      />
                    </Well>

                    <Well padding="sm" className="flex items-center justify-between gap-3">
                      <div className="min-w-0">
                        <div className="text-xs font-medium text-[var(--fg-primary)]">媒体库已存在仍订阅</div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">仅配合洗版规则时开启，默认关闭防重复下单</div>
                      </div>
                      <Switch
                        aria-label="媒体库已存在仍订阅"
                        checked={config.global.exist_library_ok}
                        onCheckedChange={(v: boolean) =>
                          setConfig(p => (p ? { ...p, global: { ...p.global, exist_library_ok: v } } : p))
                        }
                      />
                    </Well>
                  </div>

                  {config.global.exist_library_ok && (
                    <InlineNote tone="warn">
                      已开启「媒体库已存在仍订阅」：榜单中已在 Emby/Plex 入库的作品也会被创建订阅，请确保已配合洗版规则或合理的单次新增上限。
                    </InlineNote>
                  )}

                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                    <div>
                      <Label htmlFor={`${uid}-username`}>订阅归属用户名</Label>
                      <Input
                        id={`${uid}-username`}
                        value={config.global.username}
                        onChange={(e: any) =>
                          setConfig(p => (p ? { ...p, global: { ...p.global, username: e.target.value } } : p))
                        }
                        placeholder="榜单自动订阅"
                      />
                    </div>

                    <div>
                      <Label htmlFor={`${uid}-maxsub`}>单次运行单源新增上限（0 不限）</Label>
                      <NumberInput
                        id={`${uid}-maxsub`}
                        value={config.global.max_subscribe_per_run}
                        min={0}
                        max={200}
                        unit="条"
                        onValueChange={(val: number) =>
                          setConfig(p =>
                            p ? { ...p, global: { ...p.global, max_subscribe_per_run: Math.max(0, val || 0) } } : p,
                          )
                        }
                      />
                    </div>

                    <div>
                      <Label htmlFor={`${uid}-retention`}>处理历史保留条数（不删去重账本）</Label>
                      <NumberInput
                        id={`${uid}-retention`}
                        value={config.global.history_retention}
                        min={0}
                        max={5000}
                        unit="条"
                        onValueChange={(val: number) =>
                          setConfig(p =>
                            p ? { ...p, global: { ...p.global, history_retention: Math.max(0, val || 0) } } : p,
                          )
                        }
                      />
                    </div>
                  </div>

                  <Well padding="sm" className="flex items-center justify-between gap-3">
                    <div className="min-w-0">
                      <div className="text-xs font-medium text-[var(--fg-primary)]">保存后立即运行一次所有已启用来源</div>
                      <div className="mt-0.5 text-xs text-[var(--fg-muted)]">一次性触发，保存落盘后自动复位关闭</div>
                    </div>
                    <Switch
                      aria-label="保存后立即运行一次所有已启用来源"
                      checked={!!config.global.run_on_save}
                      onCheckedChange={(v: boolean) =>
                        setConfig(p => (p ? { ...p, global: { ...p.global, run_on_save: v } } : p))
                      }
                    />
                  </Well>

                  <div className="flex flex-wrap items-center gap-2 border-t border-[var(--border-hairline)] pt-3">
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() =>
                        openConfirm({
                          danger: true,
                          title: '清空全部处理历史与去重账本？',
                          description: '黑名单规则会完整保留，不会影响已有活动订阅。',
                          impacts: [
                            '清空全部处理历史列表与独立去重账本',
                            '此前订阅过但已移出媒体库和活动订阅的影视，下次上榜时将被重新评估',
                          ],
                          confirmText: '清空历史与账本',
                          onConfirm: async () => {
                            await api.post(`${base}/history/clear-all`, {})
                            toast.success('已清空全部处理历史与去重账本')
                            await loadRuntimeData()
                          },
                        })
                      }
                    >
                      <Trash2 className="h-3.5 w-3.5" /> 清空历史与账本
                    </Button>
                    <Button
                      variant="ghost"
                      size="sm"
                      onClick={() =>
                        openConfirm({
                          danger: true,
                          title: '还原全部默认配置？',
                          description: '将重置全局设置与 7 个数据源规则为安全默认态并关闭自动调度。',
                          impacts: ['覆盖全部自定义榜单规则与两级策略覆写', '历史记录、去重账本、黑名单与现有订阅不受影响'],
                          confirmText: '还原默认配置',
                          onConfirm: async () => {
                            const res = unpack(await api.post(`${base}/config/reset`, {}))
                            if (res?.config) {
                              const normalized = normalizeConfig(res.config as PluginConfig)
                              setSavedConfig(cloneConfig(normalized))
                              setConfig(normalized)
                            }
                            toast.success('已还原默认配置')
                            await loadRuntimeData()
                          },
                        })
                      }
                    >
                      <RotateCcw className="h-3.5 w-3.5" /> 还原默认配置
                    </Button>
                    <span className="ml-auto text-xs text-[var(--fg-muted)] tabular-nums">
                      宿主代理：{hostOptions.proxy_enabled ? '已配置' : '未配置'} · 媒体服：{hostOptions.media_server_count} 个
                    </span>
                  </div>
                </Surface>
              ) : activeSourceCfg ? (
                <>
                  {/* 来源头部与调度 */}
                  <Surface className="space-y-4">
                    <div className="flex flex-wrap items-start justify-between gap-3 border-b border-[var(--border-hairline)] pb-3">
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-center gap-2">
                          <h2 className="text-[13.5px] font-semibold tracking-[-0.01em] text-[var(--fg-primary)]">
                            {activeSourceSpec?.name || selectedNav}
                          </h2>
                          <Badge tone={activeSourceCfg.enabled ? 'ok' : 'neutral'}>
                            {activeSourceCfg.enabled ? '已启用' : '未启用'}
                          </Badge>
                        </div>
                        <p className="mt-0.5 text-xs text-[var(--fg-muted)]">{activeSourceSpec?.description}</p>
                        {activeSourceStatus?.last_run_at && (
                          <p
                            className={`mt-1 text-xs tabular-nums ${
                              activeSourceStatus.last_error ? 'text-[var(--status-warn)]' : 'text-[var(--fg-muted)]'
                            }`}
                          >
                            上次运行：{activeSourceStatus.last_run_at} · {activeSourceStatus.last_message}
                          </p>
                        )}
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5 shrink-0">
                        <Button
                          variant="secondary"
                          size="sm"
                          loading={busy === `test:${selectedNav}`}
                          onClick={() => void testSource(selectedNav)}
                        >
                          <FlaskConical className="h-3.5 w-3.5" /> 连通测试
                        </Button>
                        <Button
                          variant="secondary"
                          size="sm"
                          loading={busy === `dry:${selectedNav}`}
                          onClick={() => void runSourceNow(selectedNav, true)}
                        >
                          <Eye className="h-3.5 w-3.5" /> 核验试跑
                        </Button>
                        <Button
                          variant="tonal"
                          size="sm"
                          loading={busy === `run:${selectedNav}`}
                          onClick={() => void runSourceNow(selectedNav, false)}
                        >
                          <Play className="h-3.5 w-3.5" /> 立即运行
                        </Button>
                      </div>
                    </div>

                    {/* 连通性测试结果：使用无硬框 InlineNote，彻底根治 border-ok 缺失类 */}
                    {testResult[selectedNav] && (
                      <InlineNote tone={testResult[selectedNav].ok ? 'ok' : 'warn'}>
                        <div className="font-medium text-[var(--fg-primary)]">{testResult[selectedNav].message}</div>
                        {testResult[selectedNav].samples.length > 0 && (
                          <div className="mt-2 flex flex-wrap gap-1.5">
                            {testResult[selectedNav].samples.slice(0, 6).map((s: any, idx: number) => (
                              <Badge key={idx} tone="neutral">
                                {s.title}
                                {s.year ? ` (${s.year})` : ''}
                                {s.vote ? ` · ${Number(s.vote).toFixed(1)}` : ''}
                              </Badge>
                            ))}
                          </div>
                        )}
                      </InlineNote>
                    )}

                    {/* 开关组（无框 Well） */}
                    <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                      <Well padding="sm" className="flex items-center justify-between gap-2">
                        <span className="text-xs font-medium text-[var(--fg-primary)]">启用此来源</span>
                        <Switch
                          aria-label="启用此来源"
                          checked={activeSourceCfg.enabled}
                          onCheckedChange={(v: boolean) => updateSource(selectedNav, s => ({ ...s, enabled: v }))}
                        />
                      </Well>
                      <Well padding="sm" className="flex items-center justify-between gap-2">
                        <span className="text-xs font-medium text-[var(--fg-primary)]">单次汇总通知</span>
                        <Switch
                          aria-label="单次汇总通知"
                          checked={activeSourceCfg.notify}
                          onCheckedChange={(v: boolean) => updateSource(selectedNav, s => ({ ...s, notify: v }))}
                        />
                      </Well>
                      <Well padding="sm" className="flex items-center justify-between gap-2">
                        <span className="text-xs font-medium text-[var(--fg-primary)]">使用宿主代理</span>
                        <Switch
                          aria-label="使用宿主代理"
                          checked={activeSourceCfg.use_proxy}
                          onCheckedChange={(v: boolean) => updateSource(selectedNav, s => ({ ...s, use_proxy: v }))}
                        />
                      </Well>
                    </div>

                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                      <div>
                        <Label htmlFor={`${uid}-cron`}>独立定时规则（5 位 Cron，留空仅手动触发）</Label>
                        <Input
                          id={`${uid}-cron`}
                          value={activeSourceCfg.cron}
                          onChange={(e: any) => updateSource(selectedNav, s => ({ ...s, cron: e.target.value }))}
                          placeholder={activeSourceSpec?.default_cron || '0 8 * * *'}
                          className="font-mono text-xs"
                        />
                        <div className="mt-1.5 flex flex-wrap gap-1.5">
                          {CRON_PRESETS.map(p => {
                            const active = activeSourceCfg.cron.trim() === p.value
                            return (
                              <button
                                key={p.value}
                                type="button"
                                aria-pressed={active}
                                onClick={() => updateSource(selectedNav, s => ({ ...s, cron: p.value }))}
                                className={`rounded-md px-2 py-0.5 text-xs transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40 ${
                                  active
                                    ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                                    : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]'
                                }`}
                              >
                                {p.label}
                              </button>
                            )
                          })}
                        </div>
                      </div>

                      {selectedNav === 'douban' && (
                        <div className="space-y-2.5">
                          <div>
                            <Label htmlFor={`${uid}-rsshub`}>RSSHub 回退 / 豆列基址</Label>
                            <Input
                              id={`${uid}-rsshub`}
                              value={activeSourceCfg.rsshub_base_url || ''}
                              onChange={(e: any) =>
                                updateSource(selectedNav, s => ({ ...s, rsshub_base_url: e.target.value }))
                              }
                              placeholder="https://rsshub.app"
                              className="font-mono text-xs"
                            />
                          </div>
                          <div className="grid grid-cols-3 gap-2">
                            <div>
                              <Label htmlFor={`${uid}-smin`}>最小休眠</Label>
                              <NumberInput
                                id={`${uid}-smin`}
                                value={activeSourceCfg.sleep_min_sec ?? 3}
                                min={0}
                                max={60}
                                unit="秒"
                                onValueChange={(v: number) =>
                                  updateSource(selectedNav, s => ({ ...s, sleep_min_sec: Math.max(0, v || 0) }))
                                }
                              />
                            </div>
                            <div>
                              <Label htmlFor={`${uid}-smax`}>最大休眠</Label>
                              <NumberInput
                                id={`${uid}-smax`}
                                value={activeSourceCfg.sleep_max_sec ?? 8}
                                min={0}
                                max={120}
                                unit="秒"
                                onValueChange={(v: number) =>
                                  updateSource(selectedNav, s => ({ ...s, sleep_max_sec: Math.max(0, v || 0) }))
                                }
                              />
                            </div>
                            <div className="flex flex-col justify-between">
                              <Label>限流即停</Label>
                              <div className="pb-1.5">
                                <Switch
                                  aria-label="遇到豆瓣限流立即中止"
                                  checked={activeSourceCfg.stop_on_rate_limit !== false}
                                  onCheckedChange={(v: boolean) =>
                                    updateSource(selectedNav, s => ({ ...s, stop_on_rate_limit: v }))
                                  }
                                />
                              </div>
                            </div>
                          </div>
                        </div>
                      )}

                      {selectedNav === 'mikan' && (
                        <Well padding="sm" className="flex items-center justify-between gap-3 self-start">
                          <div>
                            <div className="text-xs font-medium text-[var(--fg-primary)]">自动抓详情页补全 Bangumi ID</div>
                            <div className="mt-0.5 text-xs text-[var(--fg-muted)]">识别准确度大幅提升，抓取略慢</div>
                          </div>
                          <Switch
                            aria-label="自动抓详情页补全 Bangumi ID"
                            checked={!!activeSourceCfg.resolve_bangumi}
                            onCheckedChange={(v: boolean) =>
                              updateSource(selectedNav, s => ({ ...s, resolve_bangumi: v }))
                            }
                          />
                        </Well>
                      )}

                      {selectedNav === 'netflix' && (
                        <Well padding="sm" className="flex items-center justify-between gap-3 self-start">
                          <div>
                            <div className="text-xs font-medium text-[var(--fg-primary)]">启用周更缓存</div>
                            <div className="mt-0.5 text-xs text-[var(--fg-muted)]">缓存同周 TSV 数据防重复拉取</div>
                          </div>
                          <Switch
                            aria-label="启用周更缓存"
                            checked={activeSourceCfg.weekly_cache !== false}
                            onCheckedChange={(v: boolean) => updateSource(selectedNav, s => ({ ...s, weekly_cache: v }))}
                          />
                        </Well>
                      )}
                    </div>

                    {/* 来源默认订阅策略（无框 Well + 实时策略摘要） */}
                    <Well padding="sm" className="flex flex-wrap items-center justify-between gap-3">
                      <div className="min-w-0 space-y-0.5">
                        <div className="text-xs font-medium text-[var(--fg-primary)]">来源默认订阅策略（优先级：规则覆写 &gt; 来源默认 &gt; 全局默认）</div>
                        <div className="text-xs text-[var(--fg-muted)]">
                          电影：{summarizePolicy(activeSourceCfg.default_policy?.movie)} · 剧集：
                          {summarizePolicy(activeSourceCfg.default_policy?.tv)}
                        </div>
                      </div>
                      <div className="flex items-center gap-2 shrink-0">
                        <Button variant="secondary" size="sm" onClick={() => openSourcePolicyEditor(selectedNav, 'movie')}>
                          电影默认
                          {activeSourceCfg.default_policy?.movie?.enabled && <Badge tone="ok">已启</Badge>}
                        </Button>
                        <Button variant="secondary" size="sm" onClick={() => openSourcePolicyEditor(selectedNav, 'tv')}>
                          剧集默认
                          {activeSourceCfg.default_policy?.tv?.enabled && <Badge tone="ok">已启</Badge>}
                        </Button>
                      </div>
                    </Well>
                  </Surface>

                  {/* 监听榜单规则列表（单容器 divide-y，零套娃） */}
                  <Surface className="space-y-3">
                    <SectionHeader
                      title={`监听榜单规则 (${activeSourceCfg.rules.length})`}
                      description="规则开关、编辑与删除立即保存生效"
                      actions={
                        <>
                          <Button
                            variant="ghost"
                            size="sm"
                            loading={busy === `export:${selectedNav}`}
                            onClick={() => void openExportImport(selectedNav)}
                          >
                            <Upload className="h-3.5 w-3.5" /> 导出 / 导入
                          </Button>
                          <Button
                            variant="primary"
                            size="sm"
                            onClick={() =>
                              setRuleModal({
                                open: true,
                                sourceId: selectedNav,
                                index: -1,
                                tab: 'basic',
                                draft: createDefaultRule(selectedNav, activeSourceSpec || undefined),
                              })
                            }
                          >
                            <Plus className="h-3.5 w-3.5" /> 新增规则
                          </Button>
                        </>
                      }
                    />

                    {activeSourceCfg.rules.length === 0 ? (
                      <EmptyState
                        icon={<ScrollText className="h-7 w-7" />}
                        title="当前来源尚无监听规则"
                        description="添加榜单规则后即可按评分、年份与条数自动筛选并订阅。"
                        action={
                          <Button
                            variant="secondary"
                            size="sm"
                            onClick={() =>
                              setRuleModal({
                                open: true,
                                sourceId: selectedNav,
                                index: -1,
                                tab: 'basic',
                                draft: createDefaultRule(selectedNav, activeSourceSpec || undefined),
                              })
                            }
                          >
                            <Plus className="h-3.5 w-3.5" /> 新增第一条规则
                          </Button>
                        }
                      />
                    ) : (
                      <Well padding="none" className="divide-y divide-[var(--border-hairline)]">
                        {activeSourceCfg.rules.map((r, idx) => {
                          const hasRuleOverride =
                            r.subscribe_policy?.movie?.enabled || r.subscribe_policy?.tv?.enabled
                          const boardLabel =
                            (r.board_key && boardLabelMap[selectedNav]?.[r.board_key]) || r.board_key || ''
                          const platformLabel = r.platform ? MAOYAN_PLATFORM_MAP[r.platform] || r.platform : ''
                          return (
                            <div
                              key={r.id || idx}
                              className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5"
                            >
                              <div className="min-w-0 flex-1">
                                <div className="flex flex-wrap items-center gap-1.5">
                                  <span className="text-[13px] font-medium text-[var(--fg-primary)]">{r.name}</span>
                                  {boardLabel && boardLabel !== r.name && <Badge tone="neutral">{boardLabel}</Badge>}
                                  {platformLabel && selectedNav === 'maoyan' && <Badge tone="info">{platformLabel}</Badge>}
                                  {r.all_seasons && <Badge tone="info">全季度</Badge>}
                                  {hasRuleOverride && <Badge tone="ok">规则覆写</Badge>}
                                </div>
                                <div className="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs tabular-nums text-[var(--fg-muted)]">
                                  <span>上限 {r.limit ?? 0} 条</span>
                                  <span>{r.media_type === 'movie' ? '仅电影' : r.media_type === 'tv' ? '仅剧集' : '全部类型'}</span>
                                  {r.min_vote ? <span>评分 ≥ {r.min_vote}</span> : null}
                                  {r.min_year ? <span>年份 ≥ {r.min_year}</span> : null}
                                  {r.custom_url ? <span className="max-w-xs truncate font-mono">{r.custom_url}</span> : null}
                                </div>
                              </div>

                              <div className="flex items-center gap-1.5 shrink-0">
                                <Switch
                                  aria-label={`启停规则 ${r.name}`}
                                  disabled={busy === 'save'}
                                  checked={r.enabled}
                                  onCheckedChange={(v: boolean) => void toggleRuleEnabledImmediately(selectedNav, idx, v)}
                                />
                                <Button
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={`编辑规则 ${r.name}`}
                                  title="编辑规则"
                                  onClick={() =>
                                    setRuleModal({
                                      open: true,
                                      sourceId: selectedNav,
                                      index: idx,
                                      tab: 'basic',
                                      draft: { ...r, subscribe_policy: normalizeTypedPolicies(r.subscribe_policy) },
                                    })
                                  }
                                >
                                  <Edit3 className="h-3.5 w-3.5" />
                                </Button>
                                <Button
                                  variant="ghost"
                                  size="icon-sm"
                                  aria-label={`删除规则 ${r.name}`}
                                  title="删除规则"
                                  onClick={() =>
                                    openConfirm({
                                      danger: false,
                                      title: `删除规则「${r.name}」？`,
                                      description: '删除后立即生效，不再抓取该榜单；已有订阅与历史不受影响。',
                                      confirmText: '删除规则',
                                      onConfirm: () => deleteRuleImmediately(selectedNav, idx),
                                    })
                                  }
                                >
                                  <Trash2 className="h-3.5 w-3.5 text-[var(--status-err)]" />
                                </Button>
                              </div>
                            </div>
                          )
                        })}
                      </Well>
                    )}
                  </Surface>
                </>
              ) : null}
            </div>
          </div>
        </TabsContent>

        {/* ==================== Tab 2: 订阅管理 ==================== */}
        <TabsContent value="subscribes">
          <Surface className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                {filteredSubs.length > 0 && (
                  <label className="inline-flex items-center gap-2 rounded-lg bg-[var(--tile-bg)] px-2.5 h-8 text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
                    <Checkbox
                      aria-label="全选当前列表订阅"
                      checked={allVisibleSubsSelected}
                      onCheckedChange={(checked: boolean | 'indeterminate') =>
                        setSelectedSubIDs(checked === true ? filteredSubs.map(s => s.id) : [])
                      }
                    />
                    <span className="tabular-nums">全选 ({filteredSubs.length})</span>
                  </label>
                )}
                <SearchInput
                  size="sm"
                  value={subSearch}
                  onValueChange={setSubSearch}
                  placeholder="搜索订阅名称..."
                  className="w-56"
                />
                <div className="w-40">
                  <Select
                    size="sm"
                    aria-label="按来源筛选订阅"
                    value={subSourceFilter}
                    onValueChange={setSubSourceFilter}
                    options={sourceFilterOptions}
                  />
                </div>
              </div>

              {selectedSubIDs.length > 0 && (
                <div className="flex flex-wrap items-center gap-1.5">
                  <Badge tone="info">已选 {selectedSubIDs.length}</Badge>
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={busy === 'sub:pause'}
                    onClick={() => void batchSubAction('pause', selectedSubIDs)}
                  >
                    <Pause className="h-3.5 w-3.5" /> 暂停
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={busy === 'sub:resume'}
                    onClick={() => void batchSubAction('resume', selectedSubIDs)}
                  >
                    <Play className="h-3.5 w-3.5" /> 恢复
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() =>
                      openConfirm({
                        danger: true,
                        title: `取消选中的 ${selectedSubIDs.length} 条订阅？`,
                        description: '将从宿主活动订阅中移除这些条目。',
                        impacts: [`停止追更并删除 ${selectedSubIDs.length} 条活动订阅`, '不加入黑名单，若清空账本后再次上榜可能重新评估'],
                        confirmText: '取消订阅',
                        onConfirm: () => batchSubAction('delete', selectedSubIDs),
                      })
                    }
                  >
                    <Trash2 className="h-3.5 w-3.5" /> 取消订阅
                  </Button>
                  <Button
                    variant="danger"
                    size="sm"
                    onClick={() =>
                      openConfirm({
                        danger: true,
                        title: `取消并永久拉黑选中的 ${selectedSubIDs.length} 条订阅？`,
                        description: '移除活动订阅的同时写入整部/全季黑名单规则。',
                        impacts: [`删除 ${selectedSubIDs.length} 条活动订阅`, '拉黑后所有来源不再自动订阅这些作品（可在黑名单移出）'],
                        confirmText: '取消并拉黑',
                        onConfirm: () => batchSubAction('block', selectedSubIDs, 'all'),
                      })
                    }
                  >
                    <ShieldAlert className="h-3.5 w-3.5" /> 取消并拉黑
                  </Button>
                </div>
              )}
            </div>

            {filteredSubs.length === 0 ? (
              <EmptyState
                icon={<Film className="h-7 w-7" />}
                title={subscribes.length === 0 ? `暂无由「${config.global.username}」创建的活动订阅` : '没有匹配的订阅条目'}
                description={subscribes.length === 0 ? '开启榜单来源并运行后，本插件创建的活动订阅将集中展示于此。' : undefined}
                action={
                  subSearch || subSourceFilter !== 'all' ? (
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() => {
                        setSubSearch('')
                        setSubSourceFilter('all')
                      }}
                    >
                      清空筛选
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <Well padding="none" className="divide-y divide-[var(--border-hairline)]">
                {filteredSubs.map(sub => {
                  const checked = selectedSubIDs.includes(sub.id)
                  const total = sub.total_episode || 0
                  const lack = sub.lack_episode || 0
                  const done = Math.max(0, total - lack)
                  const displayTitle = `${sub.name}${sub.type === '电视剧' && sub.season != null ? ` S${String(sub.season).padStart(2, '0')}` : ''}`
                  return (
                    <div key={sub.id} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
                      <div className="flex min-w-0 flex-1 items-center gap-3">
                        <Checkbox
                          aria-label={`选择订阅 ${displayTitle}`}
                          checked={checked}
                          onCheckedChange={(v: boolean | 'indeterminate') =>
                            setSelectedSubIDs(prev => (v === true ? [...prev, sub.id] : prev.filter(id => id !== sub.id)))
                          }
                        />
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="text-[13px] font-medium text-[var(--fg-primary)]">{displayTitle}</span>
                            {sub.year && <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{sub.year}</span>}
                            <Badge tone={sub.state === 'S' ? 'warn' : 'ok'}>{sub.state === 'S' ? '已暂停' : '运行中'}</Badge>
                            <Badge tone="info">{sub.source_name || '未知来源'}</Badge>
                            {sub.best_version && <Badge tone="neutral">洗版</Badge>}
                          </div>
                          <div className="mt-0.5 text-xs tabular-nums text-[var(--fg-muted)]">
                            {sub.type}
                            {total > 0 ? ` · 进度 ${done} / ${total}` : ''}
                            {sub.rule_name ? ` · 规则：${sub.rule_name}` : ''}
                          </div>
                        </div>
                      </div>

                      <div className="flex items-center gap-1.5 shrink-0">
                        <Button
                          variant="ghost"
                          size="sm"
                          loading={busy === `sub:${sub.state === 'S' ? 'resume' : 'pause'}`}
                          onClick={() => void batchSubAction(sub.state === 'S' ? 'resume' : 'pause', [sub.id])}
                        >
                          {sub.state === 'S' ? <Play className="h-3.5 w-3.5" /> : <Pause className="h-3.5 w-3.5" />}
                          {sub.state === 'S' ? '恢复' : '暂停'}
                        </Button>
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button variant="secondary" size="sm" aria-label={`更多操作 ${displayTitle}`}>
                              更多 <ChevronDown className="h-3.5 w-3.5" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem
                              onSelect={() =>
                                openConfirm({
                                  danger: false,
                                  title: `取消订阅《${displayTitle}》？`,
                                  description: '将从宿主活动订阅中移除，不加入黑名单。',
                                  confirmText: '取消订阅',
                                  onConfirm: () => batchSubAction('delete', [sub.id]),
                                })
                              }
                            >
                              <Trash2 /> 取消订阅
                            </DropdownMenuItem>
                            <DropdownMenuSeparator />
                            <DropdownMenuItem
                              danger
                              onSelect={() =>
                                openConfirm({
                                  danger: false,
                                  title:
                                    sub.type === '电视剧'
                                      ? `取消并拉黑《${displayTitle}》（仅本季）？`
                                      : `取消并拉黑《${displayTitle}》？`,
                                  description: '将取消当前订阅并加入黑名单，防止榜单重复自动订阅。',
                                  confirmText: '确认拉黑',
                                  onConfirm: () =>
                                    batchSubAction('block', [sub.id], sub.type === '电视剧' ? 'season' : 'all'),
                                })
                              }
                            >
                              <ShieldAlert /> {sub.type === '电视剧' ? '取消并拉黑本季' : '取消并拉黑'}
                            </DropdownMenuItem>
                            {sub.type === '电视剧' && (
                              <DropdownMenuItem
                                danger
                                onSelect={() =>
                                  openConfirm({
                                    danger: true,
                                    title: `取消并拉黑整剧《${sub.name}》？`,
                                    description: '该剧集所有季度（含未来新季）都将被永久忽略。',
                                    impacts: [`取消《${displayTitle}》活动订阅`, `写入《${sub.name}》全季黑名单规则`],
                                    confirmText: '拉黑整剧',
                                    onConfirm: () => batchSubAction('block', [sub.id], 'all'),
                                  })
                                }
                              >
                                <ShieldAlert /> 取消并拉黑整剧
                              </DropdownMenuItem>
                            )}
                          </DropdownMenuContent>
                        </DropdownMenu>
                      </div>
                    </div>
                  )
                })}
              </Well>
            )}
          </Surface>
        </TabsContent>

        {/* ==================== Tab 3: 处理历史 ==================== */}
        <TabsContent value="history">
          <Surface className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <SearchInput
                  size="sm"
                  value={histSearch}
                  onValueChange={v => {
                    setHistSearch(v)
                    setHistVisibleCount(HISTORY_PAGE_STEP)
                  }}
                  placeholder="搜索片名或原因..."
                  className="w-56"
                />
                <div className="w-36">
                  <Select
                    size="sm"
                    aria-label="按来源筛选处理历史"
                    value={histSourceFilter}
                    onValueChange={v => {
                      setHistSourceFilter(v)
                      setHistVisibleCount(HISTORY_PAGE_STEP)
                    }}
                    options={histSourceOptions}
                  />
                </div>
                <div className="w-40">
                  <Select
                    size="sm"
                    aria-label="按状态筛选处理历史"
                    value={histStatusFilter}
                    onValueChange={v => {
                      setHistStatusFilter(v)
                      setHistVisibleCount(HISTORY_PAGE_STEP)
                    }}
                    options={histStatusOptions}
                  />
                </div>
              </div>

              <Button
                variant="secondary"
                size="sm"
                loading={busy === 'hist:clear-unrec'}
                onClick={() =>
                  openConfirm({
                    danger: false,
                    title: '清理全部未识别与异常拦截记录？',
                    description: '仅清理状态为「未识别 / 季号不明」与「异常拦截」的展示记录，不影响已订阅账本与黑名单。',
                    confirmText: '确认清理',
                    onConfirm: async () => {
                      setBusy('hist:clear-unrec')
                      try {
                        const res = unpack(await api.post(`${base}/history/clear-unrecognized`, {}))
                        toast.success(`已清理 ${res?.deleted ?? 0} 条未识别/异常记录`)
                        await loadRuntimeData()
                      } finally {
                        setBusy(null)
                      }
                    },
                  })
                }
              >
                <Trash2 className="h-3.5 w-3.5" /> 清理未识别/异常
              </Button>
            </div>

            {filteredHistory.length === 0 ? (
              <EmptyState
                icon={<ScrollText className="h-7 w-7" />}
                title="暂无匹配的处理历史"
                action={
                  histSearch || histSourceFilter !== 'all' || histStatusFilter !== 'all' ? (
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() => {
                        setHistSearch('')
                        setHistSourceFilter('all')
                        setHistStatusFilter('all')
                      }}
                    >
                      清空筛选
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <>
                <Well padding="none" className="divide-y divide-[var(--border-hairline)]">
                  {filteredHistory.slice(0, histVisibleCount).map(h => {
                    const st = STATUS_META[h.status] || { label: h.status, tone: 'neutral' as const }
                    const canReRecognize = h.status === 'unrecognized' || h.status === 'error'
                    const displayTitle = `${h.title}${h.media_type === '电视剧' && h.season != null ? ` S${String(h.season).padStart(2, '0')}` : ''}`
                    const openSupplement = () =>
                      setSupplementModal({
                        open: true,
                        unique: h.unique,
                        title: h.title || '',
                        media_type: h.media_type || '电视剧',
                        year: h.year || '',
                        tmdb_id: h.tmdb_id ? String(h.tmdb_id) : '',
                        douban_id: h.douban_id || '',
                        bangumi_id: h.bangumi_id ? String(h.bangumi_id) : '',
                        season: h.season != null ? String(h.season) : '1',
                        exist_ok: false,
                      })
                    return (
                      <div key={h.unique} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge tone={st.tone}>{st.label}</Badge>
                            <span className="text-[13px] font-medium text-[var(--fg-primary)]">{displayTitle}</span>
                            {h.year && <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{h.year}</span>}
                            <Badge tone="neutral">{providerById[h.source_id]?.name || h.source_id}</Badge>
                            {h.rule_name && <span className="text-xs text-[var(--fg-muted)]">{h.rule_name}</span>}
                          </div>
                          <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-[var(--fg-muted)]">
                            <span>{h.reason || '-'}</span>
                            <span className="tabular-nums">· {h.updated_at}</span>
                            {h.tmdb_id ? (
                              <button
                                type="button"
                                onClick={() => void handleCopyID('TMDB', String(h.tmdb_id))}
                                title="点击复制 TMDB ID"
                                className="font-mono hover:text-[var(--accent-text)] cursor-pointer"
                              >
                                TMDB:{h.tmdb_id}
                              </button>
                            ) : null}
                            {h.douban_id ? (
                              <button
                                type="button"
                                onClick={() => void handleCopyID('Douban', String(h.douban_id))}
                                title="点击复制豆瓣 ID"
                                className="font-mono hover:text-[var(--accent-text)] cursor-pointer"
                              >
                                Douban:{h.douban_id}
                              </button>
                            ) : null}
                            {h.bangumi_id ? (
                              <button
                                type="button"
                                onClick={() => void handleCopyID('Bangumi', String(h.bangumi_id))}
                                title="点击复制 Bangumi ID"
                                className="font-mono hover:text-[var(--accent-text)] cursor-pointer"
                              >
                                BGM:{h.bangumi_id}
                              </button>
                            ) : null}
                          </div>
                        </div>

                        <div className="flex items-center gap-1.5 shrink-0">
                          {canReRecognize ? (
                            <Button
                              variant="secondary"
                              size="sm"
                              loading={busy === `rec:${h.unique}`}
                              onClick={async () => {
                                setBusy(`rec:${h.unique}`)
                                try {
                                  const res = unpack(await api.post(`${base}/history/recognize`, { unique: h.unique }))
                                  toast.info(res?.created ? '重新识别并订阅成功' : `处理状态：${STATUS_META[res?.status]?.label || res?.status || '未订阅'}`)
                                  await loadRuntimeData()
                                } catch (err: any) {
                                  toast.error(err?.message || '重新识别失败')
                                } finally {
                                  setBusy(null)
                                }
                              }}
                            >
                              <RefreshCw className="h-3.5 w-3.5" /> 重识别
                            </Button>
                          ) : (
                            <Button variant="ghost" size="sm" onClick={openSupplement}>
                              <Edit3 className="h-3.5 w-3.5" /> 补充编辑
                            </Button>
                          )}

                          <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                              <Button variant="ghost" size="icon-sm" aria-label={`更多操作 ${displayTitle}`} title="更多操作">
                                <ChevronDown className="h-3.5 w-3.5" />
                              </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end">
                              {canReRecognize && (
                                <DropdownMenuItem onSelect={openSupplement}>
                                  <Edit3 /> 补充编辑并重订
                                </DropdownMenuItem>
                              )}
                              <DropdownMenuItem
                                onSelect={() =>
                                  openConfirm({
                                    danger: false,
                                    title: `将《${h.title}》加入黑名单？`,
                                    description: '加入后该作品将不再被榜单自动订阅。',
                                    confirmText: '加入黑名单',
                                    onConfirm: async () => {
                                      await api.post(`${base}/blacklist/add`, { kind: 'history', unique: h.unique, scope: 'all' })
                                      toast.success(`已将《${h.title}》加入黑名单`)
                                      await loadRuntimeData()
                                    },
                                  })
                                }
                              >
                                <ShieldAlert /> 加入黑名单
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                danger
                                onSelect={() =>
                                  openConfirm({
                                    danger: false,
                                    title: `删除《${displayTitle}》历史并解除去重账本？`,
                                    description: '删除后若该作品再次上榜且不在媒体库/活动订阅中，将被重新评估。',
                                    confirmText: '删除并解账本',
                                    onConfirm: async () => {
                                      await api.post(`${base}/history/delete`, { uniques: [h.unique] })
                                      toast.success('已删除处理历史并解除去重账本')
                                      await loadRuntimeData()
                                    },
                                  })
                                }
                              >
                                <Trash2 /> 删除并解账本
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </div>
                      </div>
                    )
                  })}
                </Well>

                {filteredHistory.length > histVisibleCount && (
                  <div className="flex items-center justify-between pt-1 text-xs text-[var(--fg-muted)] tabular-nums">
                    <span>
                      当前显示 {histVisibleCount} / {filteredHistory.length} 条
                    </span>
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() => setHistVisibleCount(c => c + HISTORY_PAGE_STEP)}
                    >
                      加载更多 ({Math.min(HISTORY_PAGE_STEP, filteredHistory.length - histVisibleCount)} 条)
                    </Button>
                  </div>
                )}
              </>
            )}
          </Surface>
        </TabsContent>

        {/* ==================== Tab 4: 黑名单 ==================== */}
        <TabsContent value="blacklist">
          <Surface className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <SearchInput
                size="sm"
                value={blSearch}
                onValueChange={setBlSearch}
                placeholder="搜索黑名单片名或备注..."
                className="w-56"
              />
              <Button variant="primary" size="sm" onClick={() => setBlModal(p => ({ ...p, open: true }))}>
                <Plus className="h-3.5 w-3.5" /> 手动添加黑名单
              </Button>
            </div>

            {filteredBlacklist.length === 0 ? (
              <EmptyState
                icon={<ShieldAlert className="h-7 w-7" />}
                title={blacklistItems.length === 0 ? '暂无黑名单规则' : '没有匹配的黑名单规则'}
                description={blacklistItems.length === 0 ? '命中黑名单的影视永不自动订阅，清空处理历史不会删除黑名单。' : undefined}
                action={
                  blSearch ? (
                    <Button variant="secondary" size="sm" onClick={() => setBlSearch('')}>
                      清空筛选
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <Well padding="none" className="divide-y divide-[var(--border-hairline)]">
                {filteredBlacklist.map(b => (
                  <div key={b.id} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="text-[13px] font-medium text-[var(--fg-primary)]">{b.title || '(仅 ID 规则)'}</span>
                        {b.year && <span className="font-mono text-xs tabular-nums text-[var(--fg-muted)]">{b.year}</span>}
                        <Badge tone="neutral">{b.media_type || '全部'}</Badge>
                        <Badge tone="warn">
                          {b.scope === 'season' && b.season != null
                            ? `仅忽略 S${String(b.season).padStart(2, '0')}`
                            : '忽略全部季'}
                        </Badge>
                        {b.tmdb_id ? <span className="font-mono text-xs text-[var(--fg-muted)]">TMDB:{b.tmdb_id}</span> : null}
                        {b.douban_id ? <span className="font-mono text-xs text-[var(--fg-muted)]">Douban:{b.douban_id}</span> : null}
                        {b.bangumi_id ? <span className="font-mono text-xs text-[var(--fg-muted)]">BGM:{b.bangumi_id}</span> : null}
                      </div>
                      <div className="mt-0.5 text-xs tabular-nums text-[var(--fg-muted)]">
                        {b.note || '手动添加'} · {b.created_at}
                      </div>
                    </div>

                    <Button
                      variant="ghost"
                      size="sm"
                      onClick={() =>
                        openConfirm({
                          danger: false,
                          title: `移出黑名单「${b.title || b.tmdb_id || b.id}」？`,
                          description: '移出后若该作品再次上榜，将恢复正常自动评估。',
                          confirmText: '移出黑名单',
                          onConfirm: async () => {
                            await api.post(`${base}/blacklist/delete`, { ids: [b.id] })
                            toast.success('已移出黑名单')
                            await loadRuntimeData()
                          },
                        })
                      }
                    >
                      <Trash2 className="h-3.5 w-3.5 text-[var(--status-err)]" /> 移除
                    </Button>
                  </div>
                ))}
              </Well>
            )}
          </Surface>
        </TabsContent>
      </Tabs>

      {/* 未保存更改吸底条 + 离页拦截 */}
      <UnsavedChangesBar
        visible={isDirty}
        count={dirtyCount}
        saving={busy === 'save'}
        saveText="保存配置"
        discardText="放弃修改"
        onSave={() => void persistConfig(config)}
        onDiscard={() => {
          if (savedConfig) setConfig(cloneConfig(savedConfig))
        }}
      />
      {guard.guardDialog}

      {/* ==================== 弹窗 1：单条榜单规则编辑（单弹窗三段切换，彻底消除弹窗套娃） ==================== */}
      <Dialog open={ruleModal.open} onOpenChange={(open: boolean) => setRuleModal(p => ({ ...p, open }))}>
        <DialogContent size="lg">
          <DialogHeader>
            <DialogTitle>{ruleModal.index >= 0 ? '编辑榜单规则' : '新增榜单规则'}</DialogTitle>
            <DialogDescription>
              所属来源：{providerById[ruleModal.sourceId]?.name || ruleModal.sourceId} · 保存后立即落盘生效
            </DialogDescription>
          </DialogHeader>
          {ruleModal.draft && (
            <DialogBody className="space-y-4">
              <SegmentedControl
                roleMode="tab"
                ariaLabel="规则编辑分区"
                value={ruleModal.tab}
                onValueChange={(v: any) => setRuleModal(p => ({ ...p, tab: v }))}
                options={[
                  { value: 'basic', label: '基础与筛选' },
                  {
                    value: 'movie',
                    label: '电影策略覆写',
                    badge: ruleModal.draft.subscribe_policy?.movie?.enabled ? '已启' : undefined,
                  },
                  {
                    value: 'tv',
                    label: '剧集策略覆写',
                    badge: ruleModal.draft.subscribe_policy?.tv?.enabled ? '已启' : undefined,
                  },
                ]}
              />

              {ruleModal.tab === 'basic' && (
                <div className="space-y-4">
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div>
                      <Label htmlFor={`${uid}-rname`}>规则名称</Label>
                      <Input
                        id={`${uid}-rname`}
                        value={ruleModal.draft.name}
                        onChange={(e: any) =>
                          setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, name: e.target.value } } : p))
                        }
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${uid}-rboard`}>榜单类型</Label>
                      <Select
                        id={`${uid}-rboard`}
                        value={ruleModal.draft.board_key || ''}
                        options={ruleBoardOptions}
                        onValueChange={(val: string) => {
                          const board = providerById[ruleModal.sourceId]?.boards?.find(b => b.key === val)
                          setRuleModal(p =>
                            p.draft
                              ? {
                                  ...p,
                                  draft: {
                                    ...p.draft,
                                    board_key: val,
                                    media_type: board?.media_type ?? p.draft.media_type,
                                  },
                                }
                              : p,
                          )
                        }}
                      />
                    </div>

                    {ruleModal.sourceId === 'maoyan' && ruleModal.draft.board_key === 'web_heat' && (
                      <>
                        <div>
                          <Label htmlFor={`${uid}-mp`}>网播平台</Label>
                          <Select
                            id={`${uid}-mp`}
                            value={ruleModal.draft.platform || 'all'}
                            options={MAOYAN_PLATFORMS}
                            onValueChange={(val: string) =>
                              setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, platform: val } } : p))
                            }
                          />
                        </div>
                        <div>
                          <Label htmlFor={`${uid}-mwt`}>网播类别</Label>
                          <Select
                            id={`${uid}-mwt`}
                            value={ruleModal.draft.web_type || 'tv'}
                            options={MAOYAN_WEB_TYPES}
                            onValueChange={(val: string) =>
                              setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, web_type: val } } : p))
                            }
                          />
                        </div>
                      </>
                    )}

                    {ruleModal.sourceId === 'netflix' && ruleModal.draft.board_key === 'country_weekly' && (
                      <div>
                        <Label htmlFor={`${uid}-nfcountry`}>国家 / 地区</Label>
                        <Select
                          id={`${uid}-nfcountry`}
                          value={ruleModal.draft.country || 'united-states'}
                          options={NETFLIX_COUNTRIES}
                          onValueChange={(val: string) =>
                            setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, country: val } } : p))
                          }
                        />
                      </div>
                    )}

                    {((ruleModal.sourceId === 'bangumi' && ruleModal.draft.board_key === 'season') ||
                      ruleModal.sourceId === 'mikan' ||
                      (ruleModal.sourceId === 'anilist' && ruleModal.draft.board_key === 'seasonal')) && (
                      <>
                        <div>
                          <Label htmlFor={`${uid}-smode`}>季度模式</Label>
                          <Select
                            id={`${uid}-smode`}
                            value={ruleModal.draft.season_mode || 'current'}
                            options={SEASON_MODE_OPTIONS}
                            onValueChange={(val: string) =>
                              setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, season_mode: val } } : p))
                            }
                          />
                        </div>
                        {ruleModal.draft.season_mode === 'custom' && (
                          <div className="grid grid-cols-2 gap-2">
                            <div>
                              <Label htmlFor={`${uid}-syear`}>年份</Label>
                              <NumberInput
                                id={`${uid}-syear`}
                                value={ruleModal.draft.year || new Date().getFullYear()}
                                min={1990}
                                max={2100}
                                onValueChange={(v: number) =>
                                  setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, year: v } } : p))
                                }
                              />
                            </div>
                            <div>
                              <Label htmlFor={`${uid}-squarter`}>季度</Label>
                              <Select
                                id={`${uid}-squarter`}
                                value={ruleModal.draft.quarter || 'winter'}
                                options={QUARTER_OPTIONS}
                                onValueChange={(val: string) =>
                                  setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, quarter: val } } : p))
                                }
                              />
                            </div>
                          </div>
                        )}
                      </>
                    )}

                    {(ruleModal.sourceId === 'custom_rss' || ruleModal.draft.board_key === 'custom_rss') && (
                      <div className="sm:col-span-2">
                        <Label htmlFor={`${uid}-rssurl`}>RSS / 豆列地址（可选 ;保存路径;@movie|tv@ 覆写后缀）</Label>
                        <Input
                          id={`${uid}-rssurl`}
                          value={ruleModal.draft.custom_url || ''}
                          onChange={(e: any) =>
                            setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, custom_url: e.target.value } } : p))
                          }
                          placeholder="https://rsshub.app/douban/doulist/44852852;/media/Anime;@tv@"
                          className="font-mono text-xs"
                        />
                      </div>
                    )}

                    <div>
                      <Label htmlFor={`${uid}-rmtype`}>媒体类型筛选</Label>
                      <Select
                        id={`${uid}-rmtype`}
                        value={ruleModal.draft.media_type || ''}
                        options={MEDIA_TYPE_FILTER_OPTIONS}
                        onValueChange={(val: string) =>
                          setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, media_type: val } } : p))
                        }
                      />
                    </div>

                    <div>
                      <Label htmlFor={`${uid}-rlimit`}>抓取条数上限（0 暂停该规则）</Label>
                      <NumberInput
                        id={`${uid}-rlimit`}
                        value={ruleModal.draft.limit ?? 20}
                        min={0}
                        max={200}
                        unit="条"
                        onValueChange={(v: number) =>
                          setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, limit: Math.max(0, v || 0) } } : p))
                        }
                      />
                    </div>

                    <div>
                      <Label htmlFor={`${uid}-rvote`}>最低评分（0 不限）</Label>
                      <NumberInput
                        id={`${uid}-rvote`}
                        value={ruleModal.draft.min_vote ?? 0}
                        min={0}
                        max={10}
                        step={0.1}
                        unit="分"
                        onValueChange={(v: number) =>
                          setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, min_vote: Math.max(0, v || 0) } } : p))
                        }
                      />
                    </div>

                    <div>
                      <Label htmlFor={`${uid}-ryear`}>最早发行年份（0 不限）</Label>
                      <NumberInput
                        id={`${uid}-ryear`}
                        value={ruleModal.draft.min_year ?? 0}
                        min={0}
                        max={2100}
                        onValueChange={(v: number) =>
                          setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, min_year: Math.max(0, v || 0) } } : p))
                        }
                      />
                    </div>
                  </div>

                  <Well padding="sm" className="flex items-center justify-between gap-3">
                    <div>
                      <div className="text-xs font-medium text-[var(--fg-primary)]">剧集季号未明确时订阅全部正片季</div>
                      <div className="mt-0.5 text-xs text-[var(--fg-muted)]">
                        关闭时，多季剧集未带明确季号将记为「未识别」防止误订第一季
                      </div>
                    </div>
                    <Switch
                      aria-label="剧集季号未明确时订阅全部正片季"
                      checked={!!ruleModal.draft.all_seasons}
                      onCheckedChange={(v: boolean) =>
                        setRuleModal(p => (p.draft ? { ...p, draft: { ...p.draft, all_seasons: v } } : p))
                      }
                    />
                  </Well>
                </div>
              )}

              {ruleModal.tab === 'movie' && (
                <PolicyEditorFields
                  sdk={sdk}
                  mediaType="movie"
                  draft={normalizeTypedPolicies(ruleModal.draft.subscribe_policy).movie}
                  hostOptions={hostOptions}
                  inheritedSummary={summarizePolicy(config.sources[ruleModal.sourceId]?.default_policy?.movie)}
                  onChange={updater =>
                    setRuleModal(p => {
                      if (!p.draft) return p
                      const cur = normalizeTypedPolicies(p.draft.subscribe_policy)
                      return {
                        ...p,
                        draft: { ...p.draft, subscribe_policy: { ...cur, movie: updater(cur.movie) } },
                      }
                    })
                  }
                />
              )}

              {ruleModal.tab === 'tv' && (
                <PolicyEditorFields
                  sdk={sdk}
                  mediaType="tv"
                  draft={normalizeTypedPolicies(ruleModal.draft.subscribe_policy).tv}
                  hostOptions={hostOptions}
                  inheritedSummary={summarizePolicy(config.sources[ruleModal.sourceId]?.default_policy?.tv)}
                  onChange={updater =>
                    setRuleModal(p => {
                      if (!p.draft) return p
                      const cur = normalizeTypedPolicies(p.draft.subscribe_policy)
                      return {
                        ...p,
                        draft: { ...p.draft, subscribe_policy: { ...cur, tv: updater(cur.tv) } },
                      }
                    })
                  }
                />
              )}
            </DialogBody>
          )}
          <DialogFooter>
            <Button variant="ghost" size="sm" onClick={() => setRuleModal(p => ({ ...p, open: false }))}>
              取消
            </Button>
            <Button variant="primary" size="sm" loading={busy === 'save'} onClick={() => void saveRuleImmediately()}>
              保存规则
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* ==================== 弹窗 2：来源默认订阅策略编辑器（独立打开，含明确取消与左置清空） ==================== */}
      <Dialog
        open={sourcePolicyModal.open}
        onOpenChange={(open: boolean) => setSourcePolicyModal(p => ({ ...p, open }))}
      >
        <DialogContent size="lg">
          <DialogHeader>
            <DialogTitle>
              来源默认订阅策略 · {providerById[sourcePolicyModal.sourceId]?.name || sourcePolicyModal.sourceId} ·{' '}
              {sourcePolicyModal.mediaType === 'movie' ? '电影' : '电视剧'}
            </DialogTitle>
            <DialogDescription>作为该来源的兜底策略，单条规则单独开启覆写时以规则为准</DialogDescription>
          </DialogHeader>
          <DialogBody>
            <PolicyEditorFields
              sdk={sdk}
              mediaType={sourcePolicyModal.mediaType}
              draft={sourcePolicyModal.draft}
              hostOptions={hostOptions}
              onChange={updater => setSourcePolicyModal(p => ({ ...p, draft: updater(p.draft) }))}
            />
          </DialogBody>
          <DialogFooter className="justify-between">
            <Button
              variant="ghost"
              size="sm"
              onClick={() => setSourcePolicyModal(p => ({ ...p, draft: emptyPolicy() }))}
            >
              重置为空
            </Button>
            <div className="flex items-center gap-2">
              <Button variant="ghost" size="sm" onClick={() => setSourcePolicyModal(p => ({ ...p, open: false }))}>
                取消
              </Button>
              <Button
                variant="primary"
                size="sm"
                loading={busy === 'save'}
                onClick={() => void saveSourcePolicyImmediately()}
              >
                保存默认策略
              </Button>
            </div>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* ==================== 弹窗 3：规则 JSON 导出 / 导入 ==================== */}
      <Dialog open={shareModal.open} onOpenChange={(open: boolean) => setShareModal(p => ({ ...p, open }))}>
        <DialogContent size="md">
          <DialogHeader>
            <DialogTitle>规则 JSON 分享与导入</DialogTitle>
            <DialogDescription>复制当前 JSON 分享，或粘贴同源规则 JSON 进行追加/替换导入</DialogDescription>
          </DialogHeader>
          <DialogBody className="space-y-3">
            <div className="flex flex-wrap items-center gap-2">
              <Label htmlFor={`${uid}-impmode`} className="mb-0">
                导入模式
              </Label>
              <div className="w-56">
                <Select
                  id={`${uid}-impmode`}
                  size="sm"
                  value={shareModal.mode}
                  options={IMPORT_MODE_OPTIONS}
                  onValueChange={(val: string) => setShareModal(p => ({ ...p, mode: val as 'append' | 'replace' }))}
                />
              </div>
              <Button
                variant="secondary"
                size="sm"
                className="ml-auto"
                onClick={async () => {
                  const ok = await copyTextReliable(shareModal.jsonText)
                  if (ok) toast.success('已复制规则 JSON')
                  else toast.error('复制失败，请手动全选复制')
                }}
              >
                <Copy className="h-3.5 w-3.5" /> 复制
              </Button>
            </div>
            <Textarea
              aria-label="规则 JSON 内容"
              value={shareModal.jsonText}
              onChange={(e: any) => setShareModal(p => ({ ...p, jsonText: e.target.value }))}
              rows={12}
              className="font-mono text-xs"
            />
          </DialogBody>
          <DialogFooter>
            <Button variant="ghost" size="sm" onClick={() => setShareModal(p => ({ ...p, open: false }))}>
              取消
            </Button>
            <Button variant="primary" size="sm" loading={busy === 'import'} onClick={handleImportClick}>
              <Download className="h-3.5 w-3.5" /> 应用导入
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* ==================== 弹窗 4：历史补充编辑与强制重识别 ==================== */}
      <Dialog open={supplementModal.open} onOpenChange={(open: boolean) => setSupplementModal(p => ({ ...p, open }))}>
        <DialogContent size="md">
          <DialogHeader>
            <DialogTitle>历史补充编辑并重新订阅</DialogTitle>
            <DialogDescription>修正媒体身份或目标季号后立即重识别并尝试订阅（仍执行黑名单与活动订阅查重）</DialogDescription>
          </DialogHeader>
          <DialogBody className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="sm:col-span-2">
              <Label htmlFor={`${uid}-supt`}>作品名称</Label>
              <Input
                id={`${uid}-supt`}
                value={supplementModal.title}
                onChange={(e: any) => setSupplementModal(p => ({ ...p, title: e.target.value }))}
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-supm`}>类型</Label>
              <Select
                id={`${uid}-supm`}
                value={supplementModal.media_type}
                options={CN_MEDIA_TYPE_OPTIONS}
                onValueChange={(val: string) => setSupplementModal(p => ({ ...p, media_type: val }))}
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-supy`}>年份</Label>
              <Input
                id={`${uid}-supy`}
                value={supplementModal.year}
                onChange={(e: any) => setSupplementModal(p => ({ ...p, year: e.target.value }))}
                placeholder="如 2026"
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-suptmdb`}>TMDB ID</Label>
              <Input
                id={`${uid}-suptmdb`}
                value={supplementModal.tmdb_id}
                onChange={(e: any) => setSupplementModal(p => ({ ...p, tmdb_id: e.target.value }))}
                placeholder="可选"
              />
            </div>
            {supplementModal.media_type === '电视剧' && (
              <div>
                <Label htmlFor={`${uid}-sups`}>目标季号（0 表示特别篇）</Label>
                <Input
                  id={`${uid}-sups`}
                  value={supplementModal.season}
                  onChange={(e: any) => setSupplementModal(p => ({ ...p, season: e.target.value }))}
                  placeholder="1"
                />
              </div>
            )}
            <div>
              <Label htmlFor={`${uid}-supdb`}>豆瓣 ID</Label>
              <Input
                id={`${uid}-supdb`}
                value={supplementModal.douban_id}
                onChange={(e: any) => setSupplementModal(p => ({ ...p, douban_id: e.target.value }))}
                placeholder="可选"
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-supbgm`}>Bangumi ID</Label>
              <Input
                id={`${uid}-supbgm`}
                value={supplementModal.bangumi_id}
                onChange={(e: any) => setSupplementModal(p => ({ ...p, bangumi_id: e.target.value }))}
                placeholder="可选"
              />
            </div>
            <Well padding="xs" className="flex items-center justify-between gap-2 sm:col-span-2">
              <span className="text-xs text-[var(--fg-primary)]">媒体库已存在仍允许创建</span>
              <Switch
                aria-label="媒体库已存在仍允许创建"
                checked={supplementModal.exist_ok}
                onCheckedChange={(v: boolean) => setSupplementModal(p => ({ ...p, exist_ok: v }))}
              />
            </Well>
          </DialogBody>
          <DialogFooter>
            <Button variant="ghost" size="sm" onClick={() => setSupplementModal(p => ({ ...p, open: false }))}>
              取消
            </Button>
            <Button
              variant="primary"
              size="sm"
              loading={busy === 'supplement'}
              onClick={async () => {
                if (!supplementModal.title.trim() && !supplementModal.tmdb_id.trim() && !supplementModal.douban_id.trim() && !supplementModal.bangumi_id.trim()) {
                  toast.error('请至少填写作品名称或任一外部 ID')
                  return
                }
                setBusy('supplement')
                try {
                  const payload: any = {
                    unique: supplementModal.unique,
                    title: supplementModal.title.trim(),
                    media_type: supplementModal.media_type,
                    year: supplementModal.year.trim(),
                    tmdb_id: Number(supplementModal.tmdb_id) || 0,
                    douban_id: supplementModal.douban_id.trim(),
                    bangumi_id: Number(supplementModal.bangumi_id) || 0,
                    exist_ok: supplementModal.exist_ok,
                  }
                  if (supplementModal.media_type === '电视剧' && supplementModal.season.trim() !== '') {
                    payload.season = Number(supplementModal.season)
                  }
                  const res = unpack(await api.post(`${base}/history/supplement`, payload))
                  if (res?.created) {
                    toast.success('补充编辑并创建订阅成功')
                    setSupplementModal(p => ({ ...p, open: false }))
                  } else {
                    toast.warning(`未新建订阅（状态：${STATUS_META[res?.status]?.label || res?.status || '未知'}）`)
                  }
                  await loadRuntimeData()
                } catch (err: any) {
                  toast.error(err?.message || '补充编辑失败')
                } finally {
                  setBusy(null)
                }
              }}
            >
              重新识别并添加
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* ==================== 弹窗 5：手动添加黑名单 ==================== */}
      <Dialog open={blModal.open} onOpenChange={(open: boolean) => setBlModal(p => ({ ...p, open }))}>
        <DialogContent size="md">
          <DialogHeader>
            <DialogTitle>手动添加黑名单规则</DialogTitle>
            <DialogDescription>匹配到的影视永不自动订阅；清空处理历史不会删除黑名单</DialogDescription>
          </DialogHeader>
          <DialogBody className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <Label htmlFor={`${uid}-blt`}>作品名称</Label>
              <Input
                id={`${uid}-blt`}
                value={blModal.title}
                onChange={(e: any) => setBlModal(p => ({ ...p, title: e.target.value }))}
                placeholder="片名或留空仅按 ID 匹配"
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-bly`}>年份（可选）</Label>
              <Input
                id={`${uid}-bly`}
                value={blModal.year}
                onChange={(e: any) => setBlModal(p => ({ ...p, year: e.target.value }))}
                placeholder="如 2026"
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-blm`}>类型</Label>
              <Select
                id={`${uid}-blm`}
                value={blModal.media_type}
                options={CN_MEDIA_TYPE_OPTIONS}
                onValueChange={(val: string) =>
                  setBlModal(p => ({
                    ...p,
                    media_type: val,
                    scope: val === '电影' ? 'all' : p.scope,
                  }))
                }
              />
            </div>
            {blModal.media_type === '电视剧' && (
              <div>
                <Label htmlFor={`${uid}-blsc`}>忽略范围</Label>
                <Select
                  id={`${uid}-blsc`}
                  value={blModal.scope}
                  options={BLACKLIST_SCOPE_OPTIONS}
                  onValueChange={(val: string) => setBlModal(p => ({ ...p, scope: val as 'all' | 'season' }))}
                />
              </div>
            )}
            {blModal.media_type === '电视剧' && blModal.scope === 'season' && (
              <div>
                <Label htmlFor={`${uid}-bls`}>指定季号</Label>
                <Input
                  id={`${uid}-bls`}
                  value={blModal.season}
                  onChange={(e: any) => setBlModal(p => ({ ...p, season: e.target.value }))}
                  placeholder="1"
                />
              </div>
            )}
            <div>
              <Label htmlFor={`${uid}-bltmdb`}>TMDB ID（可选）</Label>
              <Input
                id={`${uid}-bltmdb`}
                value={blModal.tmdb_id}
                onChange={(e: any) => setBlModal(p => ({ ...p, tmdb_id: e.target.value }))}
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-bldb`}>豆瓣 ID（可选）</Label>
              <Input
                id={`${uid}-bldb`}
                value={blModal.douban_id}
                onChange={(e: any) => setBlModal(p => ({ ...p, douban_id: e.target.value }))}
              />
            </div>
            <div>
              <Label htmlFor={`${uid}-blbgm`}>Bangumi ID（可选）</Label>
              <Input
                id={`${uid}-blbgm`}
                value={blModal.bangumi_id}
                onChange={(e: any) => setBlModal(p => ({ ...p, bangumi_id: e.target.value }))}
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor={`${uid}-blnote`}>备注</Label>
              <Input
                id={`${uid}-blnote`}
                value={blModal.note}
                onChange={(e: any) => setBlModal(p => ({ ...p, note: e.target.value }))}
                placeholder="可选原因"
              />
            </div>
          </DialogBody>
          <DialogFooter>
            <Button variant="ghost" size="sm" onClick={() => setBlModal(p => ({ ...p, open: false }))}>
              取消
            </Button>
            <Button
              variant="primary"
              size="sm"
              loading={busy === 'bl:add'}
              onClick={async () => {
                if (!blModal.title.trim() && !blModal.tmdb_id.trim() && !blModal.douban_id.trim() && !blModal.bangumi_id.trim()) {
                  toast.error('请至少填写作品名称或任一外部 ID')
                  return
                }
                setBusy('bl:add')
                try {
                  const effectiveScope = blModal.media_type === '电影' ? 'all' : blModal.scope
                  const rule: any = {
                    title: blModal.title.trim(),
                    media_type: blModal.media_type,
                    year: blModal.year.trim(),
                    scope: effectiveScope,
                    tmdb_id: Number(blModal.tmdb_id) || 0,
                    douban_id: blModal.douban_id.trim(),
                    bangumi_id: Number(blModal.bangumi_id) || 0,
                    note: blModal.note.trim(),
                  }
                  if (effectiveScope === 'season' && blModal.season.trim() !== '') {
                    rule.season = Number(blModal.season)
                  }
                  const res = unpack(await api.post(`${base}/blacklist/add`, { kind: 'manual', rule }))
                  if (res?.success === false) {
                    toast.error(res?.message || '添加失败')
                    return
                  }
                  toast.success('已加入黑名单')
                  setBlModal({
                    open: false,
                    title: '',
                    media_type: '电视剧',
                    year: '',
                    scope: 'all',
                    season: '',
                    tmdb_id: '',
                    douban_id: '',
                    bangumi_id: '',
                    note: '',
                  })
                  await loadRuntimeData()
                } catch (err: any) {
                  toast.error(err?.message || '添加黑名单失败')
                } finally {
                  setBusy(null)
                }
              }}
            >
              确认添加
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 统一高危 / 二次确认弹窗 */}
      {confirmState.danger ? (
        <DangerConfirmDialog
          open={confirmState.open}
          onOpenChange={(open: boolean) => setConfirmState(p => ({ ...p, open }))}
          title={confirmState.title}
          description={confirmState.description}
          impacts={confirmState.impacts}
          confirmText={confirmState.confirmText}
          loading={confirmBusy}
          onConfirm={runConfirmedAction}
        />
      ) : (
        <ConfirmDialog
          open={confirmState.open}
          onOpenChange={(open: boolean) => setConfirmState(p => ({ ...p, open }))}
          title={confirmState.title}
          description={confirmState.description}
          confirmText={confirmState.confirmText}
          tone="danger"
          loading={confirmBusy}
          onConfirm={runConfirmedAction}
        />
      )}
    </div>
  )
}
