import { useEffect, useMemo, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowRight,
  ArrowUpCircle,
  History,
  MoreHorizontal,
  PackagePlus,
  Play,
  Power,
  Puzzle,
  RefreshCw,
  RotateCcw,
  ScrollText,
  ShieldAlert,
  Terminal,
  Trash2,
} from 'lucide-react'
import {
  Button,
  ConfirmDialog,
  DangerConfirmDialog,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  HeaderTab,
  IntegrationGrid,
  QueryErrorState,
  SearchInput,
  Skeleton,
  Spinner,
  cn,
  toast,
  useSearchShortcut,
  type HeaderTabItem,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import {
  fetchPluginCatalog,
  isPluginPendingGrant,
  listInstalledPlugins,
  listPluginDiscoveryDiagnostics,
  rollbackPlugin,
  type InstalledPlugin,
} from '@/api/plugins'
import { resolvePluginAssetUrl } from '@/plugin-runtime/resolvePluginUrl'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { PluginDiscoveryDiagnosticsBanner } from './PluginDiscoveryDiagnosticsBanner'
import { PluginPermissionDialog } from './PluginPermissionDialog'
import { PluginRegistryDrawer } from './PluginRegistryDrawer'
import { PluginTrustBadge } from './PluginTrustBadge'
import { PluginUninstallDialog } from './PluginUninstallDialog'
import {
  PLUGIN_CATALOG_QUERY_KEY,
  PLUGIN_CATALOG_STALE_TIME_MS,
  buildPluginUpdatesMap,
  usePluginUpgradeFlow,
} from './pluginUpdates'

function getPluginSortOrder(plugin: InstalledPlugin): number {
  if (
    plugin.missing_binaries.length > 0 ||
    isPendingGrant(plugin) ||
    plugin.health === 'circuit_open' ||
    plugin.health === 'degraded'
  ) {
    return 0
  }
  if (plugin.running && plugin.enabled) return 1
  if (plugin.running) return 2
  return 3
}

function isPendingGrant(plugin: InstalledPlugin): boolean {
  return isPluginPendingGrant(plugin)
}

function getPluginHealthMeta(plugin: InstalledPlugin): {
  dotClass: string
  statusText: string
  textClass: string
} {
  if (plugin.missing_binaries.length > 0) {
    return {
      dotClass: 'bg-[var(--status-err)]',
      statusText: '依赖缺失',
      textClass: 'text-[var(--status-err)]',
    }
  }
  if (isPendingGrant(plugin)) {
    return {
      dotClass: 'bg-[var(--status-warn)]',
      statusText: '待授权',
      textClass: 'text-[var(--status-warn)]',
    }
  }
  if (plugin.health === 'circuit_open') {
    return {
      dotClass: 'bg-[var(--status-err)] mp-dot-pulse',
      statusText: '已熔断',
      textClass: 'text-[var(--status-err)]',
    }
  }
  if (plugin.health === 'degraded') {
    return {
      dotClass: 'bg-[var(--status-warn)]',
      statusText: '降级',
      textClass: 'text-[var(--status-warn)]',
    }
  }
  if (plugin.running && plugin.enabled) {
    return {
      dotClass: 'bg-[var(--status-ok)]',
      statusText: '已启用',
      textClass: 'text-[var(--status-ok)]',
    }
  }
  if (plugin.running) {
    return {
      dotClass: 'bg-[var(--fg-muted)]',
      statusText: '未启用',
      textClass: 'text-[var(--fg-muted)]',
    }
  }
  return {
    dotClass: 'bg-[var(--fg-muted)]',
    statusText: '已停止',
    textClass: 'text-[var(--fg-muted)]',
  }
}

function resolvePluginIconUrl(id: string, rawIcon?: string, assetsVersion?: string): string {
  const trimmed = (rawIcon || '').trim()
  if (trimmed.startsWith('data:image/')) {
    return trimmed
  }
  // 后端只返回插件目录内真实存在的图标；为空或不安全时直接走首字母占位，不再盲拼 icon.png 造成 404
  if (!trimmed) {
    return ''
  }
  return resolvePluginAssetUrl(id, trimmed, assetsVersion) || ''
}

function PluginIcon({
  id,
  name,
  icon,
  assetsVersion,
}: {
  id: string
  name?: string
  icon?: string
  assetsVersion?: string
}) {
  const [imgFailed, setImgFailed] = useState(false)
  const src = useMemo(() => resolvePluginIconUrl(id, icon, assetsVersion), [id, icon, assetsVersion])

  useEffect(() => {
    setImgFailed(false)
  }, [src])

  const displayName = (name || id).trim()
  const initial = displayName.slice(0, 2).toUpperCase()

  if (!imgFailed && src) {
    return (
      <div className="h-9 w-9 rounded-[9px] bg-[var(--surface-recessed)] p-1.5 flex items-center justify-center shrink-0 overflow-hidden">
        <img
          src={src}
          alt={displayName}
          loading="lazy"
          onError={() => setImgFailed(true)}
          className="h-full w-full object-contain rounded-[4px]"
        />
      </div>
    )
  }

  return (
    <div className="h-9 w-9 rounded-[9px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] flex items-center justify-center shrink-0 select-none font-semibold text-xs tracking-tight">
      {initial}
    </div>
  )
}

export default function PluginsPage() {
  const queryClient = useQueryClient()
  const openLogModal = useUIStore(s => s.openLogModal)
  const authUser = useAuthStore(s => s.user)
  // 普通成员（is_superuser === false）跳过管理员专属诊断接口；未显式注入 user 的存量单测保持兼容
  const isSuperuser = authUser ? Boolean(authUser.is_superuser) : true

  const [search, setSearch] = useState('')
  const searchInputRef = useRef<HTMLInputElement | null>(null)
  useSearchShortcut(searchInputRef)
  const [stateFilter, setStateFilter] = useState<'all' | 'enabled' | 'disabled' | 'upgradable' | 'attention'>('all')
  const [togglingId, setTogglingId] = useState<string | null>(null)
  const [reloadingId, setReloadingId] = useState<string | null>(null)
  const [rescanningDiagnostics, setRescanningDiagnostics] = useState(false)

  // 插件源与安装抽屉
  const [registryDrawerOpen, setRegistryDrawerOpen] = useState(false)
  // 待授权弹窗
  const [grantTarget, setGrantTarget] = useState<InstalledPlugin | null>(null)
  // 回滚二次确认
  const [rollbackTarget, setRollbackTarget] = useState<InstalledPlugin | null>(null)
  // 卸载弹窗
  const [uninstallTarget, setUninstallTarget] = useState<InstalledPlugin | null>(null)
  // 重置状态二次确认（会清空插件配置与存储数据）
  const [resetTarget, setResetTarget] = useState<InstalledPlugin | null>(null)

  const upgradeFlow = usePluginUpgradeFlow()

  const listQ = useQuery({
    queryKey: ['plugin', 'installed'],
    queryFn: listInstalledPlugins,
  })

  const diagnosticsQ = useQuery({
    queryKey: ['plugin', 'diagnostics'],
    queryFn: () => listPluginDiscoveryDiagnostics(),
    enabled: isSuperuser,
    retry: false,
  })

  const installedCount = listQ.data?.length ?? 0

  // 进入插件页自动静默检测可更新插件，复用 10 分钟缓存避免切页频刷远端；离线/失败静默降级
  const catalogQ = useQuery({
    queryKey: PLUGIN_CATALOG_QUERY_KEY,
    queryFn: () => fetchPluginCatalog({ silent: true }),
    enabled: isSuperuser && installedCount > 0,
    staleTime: PLUGIN_CATALOG_STALE_TIME_MS,
    retry: false,
  })

  const handleRefreshAll = async () => {
    setRescanningDiagnostics(true)
    try {
      const tasks: Promise<unknown>[] = [listQ.refetch()]
      if (isSuperuser) {
        tasks.push(
          listPluginDiscoveryDiagnostics({ refresh: true })
            .then(nextDiagnostics => {
              queryClient.setQueryData(['plugin', 'diagnostics'], nextDiagnostics)
            })
            .catch(() => {
              // 诊断接口异常时静默忽略，不弹错误提示、不阻塞已安装插件列表刷新
            }),
        )
        tasks.push(
          queryClient
            .fetchQuery({
              queryKey: PLUGIN_CATALOG_QUERY_KEY,
              queryFn: () => fetchPluginCatalog({ refresh: true, silent: true }),
              staleTime: 0,
            })
            .catch(() => {
              // 插件源拉取异常或离线时静默降级，不打断主页面刷新
            }),
        )
      }
      await Promise.all(tasks)
    } finally {
      setRescanningDiagnostics(false)
    }
  }

  const reloadMut = useMutation({
    mutationFn: async (id: string) => {
      setReloadingId(id)
      const res = await api.get(`plugin/reload/${encodeURIComponent(id)}`)
      return assertApiSuccess(res, '热重载插件失败，请查看插件日志后重试')
    },
    onSuccess: (_, id) => {
      toast.success(`已重载 ${id}`)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '热重载插件失败，请查看插件日志后重试'),
    onSettled: () => setReloadingId(null),
  })

  const toggleMut = useMutation({
    mutationFn: async (plugin: InstalledPlugin) => {
      setTogglingId(plugin.id)
      const isRunning = plugin.running
      const res = await api.post(`plugin/${encodeURIComponent(plugin.id)}/${isRunning ? 'stop' : 'start'}`)
      return assertApiSuccess(res, isRunning ? '停止插件进程失败，请稍后重试' : '启动插件进程失败，请查看插件日志后重试')
    },
    onSuccess: (_, plugin) => {
      const wasRunning = plugin.running
      toast.success(wasRunning ? `已停止 ${plugin.name || plugin.id} 进程` : `已启动 ${plugin.name || plugin.id} 进程`)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: (err, plugin) => {
      const wasRunning = plugin.running
      toast.error(
        err instanceof Error
          ? err.message
          : wasRunning
            ? '停止插件进程失败，请稍后重试'
            : '启动插件进程失败，请查看插件日志后重试',
      )
    },
    onSettled: () => setTogglingId(null),
  })

  const resetMut = useMutation({
    mutationFn: async (id: string) => {
      const res = await api.post(`plugin/${encodeURIComponent(id)}/reset`)
      return assertApiSuccess(res, '重置插件状态失败，请稍后重试')
    },
    onSuccess: (_, id) => {
      toast.success(`已重置 ${id}`)
      setResetTarget(null)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '重置插件状态失败，请稍后重试'),
  })

  const rollbackMut = useMutation({
    mutationFn: (plugin: InstalledPlugin) => rollbackPlugin(plugin.id, plugin.backup_versions[0]),
    onSuccess: (_, plugin) => {
      toast.success(`已将 ${plugin.name} 回滚至上一版本`)
      setRollbackTarget(null)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '回滚失败'),
  })

  const plugins = useMemo(() => listQ.data || [], [listQ.data])
  const discoveryDiagnostics = useMemo(
    () => (isSuperuser ? diagnosticsQ.data || [] : []),
    [isSuperuser, diagnosticsQ.data],
  )
  const upgradableById = useMemo(
    () => (isSuperuser ? buildPluginUpdatesMap(catalogQ.data?.items, plugins) : new Map()),
    [isSuperuser, catalogQ.data?.items, plugins],
  )
  const upgradableEntries = useMemo(() => {
    if (upgradableById.size === 0) return []
    const sortedInstalled = [...plugins].sort((a, b) => {
      const oa = getPluginSortOrder(a)
      const ob = getPluginSortOrder(b)
      if (oa !== ob) return oa - ob
      return (a.name || a.id).localeCompare(b.name || b.id, 'zh-CN')
    })
    return sortedInstalled
      .map(p => upgradableById.get(p.id))
      .filter((entry): entry is NonNullable<typeof entry> => Boolean(entry))
  }, [plugins, upgradableById])
  const upgradableCount = upgradableEntries.length

  const enabledCount = useMemo(() => plugins.filter(p => p.running && p.enabled).length, [plugins])
  const disabledCount = useMemo(() => plugins.length - enabledCount, [plugins.length, enabledCount])
  const attentionCount = useMemo(
    () =>
      plugins.filter(
        p =>
          isPendingGrant(p) ||
          p.missing_binaries.length > 0 ||
          p.health === 'circuit_open' ||
          p.health === 'degraded',
      ).length,
    [plugins],
  )

  useEffect(() => {
    if (stateFilter === 'attention' && attentionCount === 0) {
      setStateFilter('all')
    } else if (stateFilter === 'upgradable' && upgradableCount === 0) {
      setStateFilter('all')
    }
  }, [stateFilter, attentionCount, upgradableCount])

  const headerTabItems: HeaderTabItem[] = useMemo(
    () => [
      { value: 'all', label: '全部', badge: plugins.length || undefined },
      { value: 'enabled', label: '已启用', badge: enabledCount || undefined },
      { value: 'disabled', label: '未启用', badge: disabledCount || undefined },
      ...(upgradableCount > 0 ? [{ value: 'upgradable', label: '可更新', badge: upgradableCount }] : []),
      ...(attentionCount > 0 ? [{ value: 'attention', label: '待处理', badge: attentionCount }] : []),
    ],
    [plugins.length, enabledCount, disabledCount, upgradableCount, attentionCount],
  )

  const filteredPlugins = useMemo(() => {
    const q = search.trim().toLowerCase()
    return plugins
      .filter(p => {
        const active = p.running && p.enabled
        if (stateFilter === 'enabled' && !active) return false
        if (stateFilter === 'disabled' && active) return false
        if (stateFilter === 'upgradable' && !upgradableById.has(p.id)) return false
        if (
          stateFilter === 'attention' &&
          !isPendingGrant(p) &&
          p.missing_binaries.length === 0 &&
          p.health !== 'circuit_open' &&
          p.health !== 'degraded'
        ) {
          return false
        }
        if (!q) return true
        return `${p.name} ${p.id} ${p.description} ${p.author}`.toLowerCase().includes(q)
      })
      .sort((a, b) => {
        const oa = getPluginSortOrder(a)
        const ob = getPluginSortOrder(b)
        if (oa !== ob) return oa - ob
        return (a.name || a.id).localeCompare(b.name || b.id, 'zh-CN')
      })
  }, [plugins, search, stateFilter, upgradableById])

  return (
    <div className="space-y-4">
      {/* 全站统一 HeaderTab 顶栏：左侧凹槽状态分组，右侧固定搜索框 + 可更新操作 + 主动作 + 刷新 */}
      <HeaderTab
        title="插件"
        items={headerTabItems}
        value={stateFilter}
        onChange={val => setStateFilter(val as 'all' | 'enabled' | 'disabled' | 'upgradable' | 'attention')}
        append={
          <div className="flex items-center gap-1.5 flex-wrap sm:flex-nowrap justify-end">
            <SearchInput
              ref={searchInputRef}
              size="sm"
              value={search}
              onValueChange={setSearch}
              placeholder="搜索插件..."
              title="按 / 快捷聚焦搜索"
              aria-label="搜索插件"
              className="w-40 sm:w-48"
            />

            {(upgradableCount > 0 || upgradeFlow.batchProgress) && (
              <Button
                size="sm"
                variant="tonal"
                loading={Boolean(upgradeFlow.batchProgress)}
                disabled={upgradeFlow.isUpgrading}
                title={
                  upgradeFlow.batchProgress
                    ? `正在升级 ${upgradeFlow.batchProgress.currentPluginName}（${upgradeFlow.batchProgress.current}/${upgradeFlow.batchProgress.total}）`
                    : `一键升级全部 ${upgradableCount} 个可更新插件`
                }
                aria-label={
                  upgradeFlow.batchProgress
                    ? `正在更新 ${upgradeFlow.batchProgress.current}/${upgradeFlow.batchProgress.total}`
                    : `全部更新 (${upgradableCount})`
                }
                onClick={() => void upgradeFlow.upgradeAllPlugins(upgradableEntries)}
                className="tabular-nums"
              >
                <ArrowUpCircle className="h-3.5 w-3.5" />
                {upgradeFlow.batchProgress
                  ? `更新中 ${upgradeFlow.batchProgress.current}/${upgradeFlow.batchProgress.total}`
                  : `全部更新 (${upgradableCount})`}
              </Button>
            )}

            <Button
              size="sm"
              variant={!listQ.isLoading && !listQ.isError && plugins.length === 0 ? 'secondary' : 'primary'}
              onClick={() => setRegistryDrawerOpen(true)}
            >
              <PackagePlus className="h-3.5 w-3.5" />
              插件源与安装
            </Button>

            <Button
              size="icon"
              variant="secondary"
              disabled={listQ.isFetching || rescanningDiagnostics}
              onClick={() => void handleRefreshAll()}
              title="刷新插件列表"
              aria-label="刷新插件列表"
            >
              {listQ.isFetching || rescanningDiagnostics ? <Spinner size={14} /> : <RefreshCw className="h-3.5 w-3.5" />}
            </Button>
          </div>
        }
      />

      {/* 管理员插件发现诊断告警区：空诊断或非管理员时零占位渲染 */}
      {isSuperuser && discoveryDiagnostics.length > 0 && (
        <PluginDiscoveryDiagnosticsBanner
          diagnostics={discoveryDiagnostics}
          refreshing={rescanningDiagnostics || diagnosticsQ.isFetching}
          onRefresh={() => void handleRefreshAll()}
        />
      )}

      {/* 插件网格（统一 1/2/3 列齐整网格 + 等高三段式卡片，消除高矮错落与色块噪音） */}
      {listQ.isLoading ? (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {Array.from({ length: 6 }).map((_, i) => (
            <Skeleton key={i} className="h-[124px] w-full rounded-xl" />
          ))}
        </div>
      ) : listQ.isError ? (
        <QueryErrorState
          title="加载插件列表失败"
          error={listQ.error}
          onRetry={() => void listQ.refetch()}
          retrying={listQ.isFetching}
        />
      ) : filteredPlugins.length === 0 ? (
        <div className="mp-card overflow-hidden">
          {plugins.length === 0 && (
            <div className="pt-5 px-6 flex justify-center">
              <IntegrationGrid columns={7} className="w-full max-w-[420px]" label="MoviePilot NEO GO 插件生态矩阵" />
            </div>
          )}
          <EmptyState
            icon={plugins.length === 0 ? undefined : <Puzzle className="h-8 w-8" />}
            title={plugins.length === 0 ? '暂无已安装插件' : '没有匹配的插件'}
            description={
              plugins.length === 0
                ? '从官方源、GitHub 或本地归档安装扩展'
                : '可尝试清空关键词或切换筛选状态'
            }
            action={
              plugins.length === 0 ? (
                <Button
                  size="sm"
                  variant="primary"
                  onClick={() => setRegistryDrawerOpen(true)}
                >
                  <PackagePlus className="h-3.5 w-3.5" />
                  安装插件
                </Button>
              ) : undefined
            }
          />
        </div>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {filteredPlugins.map(plugin => {
            const health = getPluginHealthMeta(plugin)
            const detailPath = `/plugins/${encodeURIComponent(plugin.id)}`
            const displayName = plugin.name || plugin.id
            const pendingGrant = isPendingGrant(plugin)
            const hasMissingBins = plugin.missing_binaries.length > 0
            const isActive = plugin.running
            const hasIssue = pendingGrant || hasMissingBins
            const updateEntry = upgradableById.get(plugin.id)
            const isThisUpgrading = upgradeFlow.upgradingPluginId === plugin.id

            return (
              <div key={plugin.id} className="mp-hover-area h-full">
                <div
                  className={cn(
                    'group relative h-full mp-card mp-hover-lift p-4 flex flex-col justify-between gap-3 transition-[border-color,box-shadow,transform] focus-within:ring-2 focus-within:ring-[var(--accent-primary)]/40',
                    !isActive && !pendingGrant && !hasMissingBins && 'opacity-75 hover:opacity-100',
                  )}
                >
                {/* 上段：图标 + 单行名称/版本 + 更多操作（取消外层开关套娃，统一由插件内总开关控制启用） */}
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <div className="flex items-center gap-2 min-w-0 flex-1">
                      <PluginIcon
                        id={plugin.id}
                        name={displayName}
                        icon={plugin.icon}
                        assetsVersion={plugin.assets_version || plugin.version}
                      />
                      <div className="min-w-0 flex-1">
                        <div className="flex items-baseline gap-1.5 min-w-0">
                          <h2
                            title={displayName}
                            className="text-sm font-semibold text-[var(--fg-primary)] min-w-0 truncate leading-snug"
                          >
                            {/* 原生链接覆盖整卡（before 伪元素铺满），支持右键 / 中键新标签页打开详情，且保留 mp-touch-target 触控热区 */}
                            <Link
                              to={detailPath}
                              className="mp-touch-target !static inline-flex items-center min-h-[24px] leading-6 max-w-full outline-none before:absolute before:inset-0 before:rounded-[inherit] before:content-['']"
                            >
                              <span className="truncate">{displayName}</span>
                            </Link>
                          </h2>
                          {plugin.version && (
                            <span className="mp-text-ui tabular-nums text-[var(--fg-muted)] shrink-0">
                              v{plugin.version}
                            </span>
                          )}
                        </div>
                        {plugin.author && (
                          <div className="text-xs text-[var(--fg-muted)] truncate mt-0.5">{plugin.author}</div>
                        )}
                      </div>
                    </div>

                    <div className="relative z-10 flex items-center shrink-0">
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <button
                            type="button"
                            aria-label={`${displayName} 更多操作`}
                            className="h-7 w-7 mp-touch-target rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer"
                          >
                            <MoreHorizontal className="h-4 w-4" />
                          </button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          {updateEntry && (
                            <>
                              <DropdownMenuItem
                                disabled={upgradeFlow.isUpgrading}
                                onSelect={() => upgradeFlow.upgradePlugin(updateEntry)}
                              >
                                <ArrowUpCircle className="h-3.5 w-3.5 text-[var(--accent-text)]" />
                                升级至 v{updateEntry.version}
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                            </>
                          )}
                          {pendingGrant && (
                            <>
                              <DropdownMenuItem onSelect={() => setGrantTarget(plugin)}>
                                <ShieldAlert className="h-3.5 w-3.5 text-[var(--status-warn)]" />
                                去授权 ({plugin.pending_permissions.length || plugin.permissions.length})
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                            </>
                          )}
                          <DropdownMenuItem
                            disabled={reloadingId === plugin.id}
                            onSelect={() => {
                              if (reloadingId === plugin.id) return
                              reloadMut.mutate(plugin.id)
                            }}
                          >
                            {reloadingId === plugin.id ? <Spinner size={14} /> : <RefreshCw className="h-3.5 w-3.5" />}
                            {reloadingId === plugin.id ? '重载中...' : '热重载'}
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            disabled={togglingId === plugin.id}
                            onSelect={() => {
                              if (togglingId === plugin.id) return
                              toggleMut.mutate(plugin)
                            }}
                          >
                            {isActive ? <Power className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />}
                            {togglingId === plugin.id
                              ? isActive
                                ? '停止中...'
                                : '启动中...'
                              : isActive
                                ? '停止进程'
                                : '启动进程'}
                          </DropdownMenuItem>
                          <DropdownMenuItem onSelect={() => openLogModal({ scope: `plugin:${plugin.id}` })}>
                            <ScrollText className="h-3.5 w-3.5" />
                            查看日志
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            disabled={!plugin.can_rollback && plugin.backup_versions.length === 0}
                            onSelect={() => setRollbackTarget(plugin)}
                          >
                            <History className="h-3.5 w-3.5" />
                            回滚上一版本
                            {plugin.backup_versions[0] ? ` (v${plugin.backup_versions[0]})` : ''}
                          </DropdownMenuItem>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem onSelect={() => setResetTarget(plugin)}>
                            <RotateCcw className="h-3.5 w-3.5" />
                            重置状态
                          </DropdownMenuItem>
                          <DropdownMenuItem danger onSelect={() => setUninstallTarget(plugin)}>
                            <Trash2 className="h-3.5 w-3.5" />
                            卸载插件
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                  </div>

                  {/* 中段：单行精简简介（悬停看完整描述），仅在真实异常时展示一行处理提示 */}
                  <p
                    title={plugin.description || undefined}
                    className="text-xs text-[var(--fg-secondary)] leading-5 line-clamp-1"
                  >
                    {plugin.description || '点击进入插件面板与设置'}
                  </p>

                  {hasIssue && (
                    <div className="relative z-10 space-y-1 mp-text-ui">
                      {hasMissingBins && (
                        <div className="flex items-center gap-1.5 text-[var(--status-err)]">
                          <Terminal className="h-3.5 w-3.5 shrink-0" />
                          <span className="truncate">
                            依赖缺失：<span className="font-mono">{plugin.missing_binaries.join(', ')}</span>
                          </span>
                        </div>
                      )}
                      {pendingGrant && (
                        <div className="flex items-center justify-between gap-2 text-[var(--status-warn)]">
                          <span className="inline-flex items-center gap-1.5 min-w-0 truncate">
                            <ShieldAlert className="h-3.5 w-3.5 shrink-0" />
                            <span className="truncate">
                              待授权：{plugin.pending_permissions.length || plugin.permissions.length} 项权限未确认
                            </span>
                          </span>
                          <Button
                            size="xs"
                            variant="tonal"
                            onClick={() => setGrantTarget(plugin)}
                            className="shrink-0 h-5.5 px-2 mp-text-ui"
                          >
                            去授权
                          </Button>
                        </div>
                      )}
                    </div>
                  )}
                </div>

                {/* 底段：发丝分隔统一状态栏，保证所有卡片底线齐平；可更新时右侧就地呈现克制升级按钮 */}
                <div className="pt-2.5 border-t border-[var(--mp-hairline)] flex items-center justify-between gap-2 mp-text-ui">
                  <div className="flex items-center gap-2 min-w-0">
                    <span className="inline-flex items-center gap-1.5 shrink-0 whitespace-nowrap">
                      <span className={cn('h-1.5 w-1.5 rounded-full shrink-0', health.dotClass)} />
                      <span className={cn('font-medium', health.textClass)}>{health.statusText}</span>
                    </span>
                    <PluginTrustBadge level={plugin.trust_level} author={plugin.publisher || plugin.author} />
                  </div>
                  {updateEntry ? (
                    <div className="relative z-10 shrink-0">
                      <Button
                        size="xs"
                        variant="tonal"
                        loading={isThisUpgrading}
                        disabled={upgradeFlow.isUpgrading && !isThisUpgrading}
                        title={
                          updateEntry.addedPermissions.length > 0
                            ? `可更新 v${plugin.version} → v${updateEntry.version}（新增 ${updateEntry.addedPermissions.length} 项权限）`
                            : `可更新 v${plugin.version} → v${updateEntry.version}`
                        }
                        aria-label={`升级 ${displayName}（v${plugin.version} → v${updateEntry.version}）`}
                        onClick={e => {
                          e.preventDefault()
                          e.stopPropagation()
                          upgradeFlow.upgradePlugin(updateEntry)
                        }}
                        className="h-6 px-2 mp-text-ui tabular-nums"
                      >
                        <ArrowUpCircle className="h-3 w-3" />
                        {isThisUpgrading ? '升级中...' : `升级 v${updateEntry.version}`}
                      </Button>
                    </div>
                  ) : (
                    <ArrowRight
                      className="h-3.5 w-3.5 text-[var(--fg-muted)] opacity-45 group-hover:opacity-100 group-hover:text-[var(--accent-text)] group-hover:translate-x-0.5 transition-[transform,opacity,color] shrink-0"
                      aria-hidden="true"
                    />
                  )}
                </div>
                </div>
              </div>
            )
          })}
        </div>
      )}

      {/* 插件源与安装抽屉 */}
      <PluginRegistryDrawer
        open={registryDrawerOpen}
        onOpenChange={setRegistryDrawerOpen}
        installedPlugins={plugins}
        onInstalledChange={() => void queryClient.invalidateQueries({ queryKey: ['plugin'] })}
      />

      {/* 已装插件待授权弹窗 */}
      <PluginPermissionDialog
        open={Boolean(grantTarget)}
        onOpenChange={open => {
          if (!open) setGrantTarget(null)
        }}
        grantPlugin={grantTarget}
        onCompleted={() => void queryClient.invalidateQueries({ queryKey: ['plugin'] })}
      />

      {/* 插件直接升级 / 全部更新时的权限审批弹窗 */}
      <PluginPermissionDialog
        open={upgradeFlow.dialogState.open}
        onOpenChange={upgradeFlow.handleDialogOpenChange}
        inspectRequest={upgradeFlow.dialogState.inspectRequest}
        initialInspect={upgradeFlow.dialogState.initialInspect}
        onCompleted={upgradeFlow.handleDialogCompleted}
      />

      {/* 回滚上一版本二次确认 */}
      <ConfirmDialog
        open={Boolean(rollbackTarget)}
        onOpenChange={open => {
          if (!open && !rollbackMut.isPending) setRollbackTarget(null)
        }}
        title="回滚至上一版本"
        description={
          rollbackTarget
            ? `确认将插件「${rollbackTarget.name}」回滚至备份版本${rollbackTarget.backup_versions[0] ? ` v${rollbackTarget.backup_versions[0]}` : ''}？回滚后宿主将重启该插件进程。`
            : undefined
        }
        confirmText="确认回滚"
        tone="primary"
        loading={rollbackMut.isPending}
        onConfirm={() => {
          if (rollbackTarget) {
            rollbackMut.mutate(rollbackTarget)
          }
        }}
      />

      {/* 重置状态二次确认：后端会停止进程、清空配置与存储数据后重启 */}
      <DangerConfirmDialog
        open={Boolean(resetTarget)}
        onOpenChange={open => {
          if (!open && !resetMut.isPending) setResetTarget(null)
        }}
        title="重置插件状态？"
        description={
          resetTarget ? `确认重置「${resetTarget.name || resetTarget.id}」？此操作不可撤销。` : undefined
        }
        impacts={['停止当前运行中的插件子进程', '清空该插件的全部配置与 KV 存储数据', '使用默认初始状态重新启动插件']}
        confirmText="重置插件状态"
        loading={resetMut.isPending}
        onConfirm={() => {
          if (resetTarget) {
            resetMut.mutate(resetTarget.id)
          }
        }}
      />

      {/* 卸载确认弹窗（含工作流引用检查与可选清除数据） */}
      <PluginUninstallDialog
        plugin={uninstallTarget}
        open={Boolean(uninstallTarget)}
        onOpenChange={open => {
          if (!open) setUninstallTarget(null)
        }}
        onUninstalled={() => void queryClient.invalidateQueries({ queryKey: ['plugin'] })}
      />
    </div>
  )
}
