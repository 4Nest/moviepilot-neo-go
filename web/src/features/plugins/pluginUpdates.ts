import { useCallback, useEffect, useRef, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { toast } from '@/design-system'
import {
  compareSemver,
  computeCatalogAddedPermissions,
  inspectPluginInstall,
  installPlugin,
  type InstalledPlugin,
  type PluginCatalogEntry,
  type PluginInstallInspectRequest,
  type PluginInstallInspectResult,
  type PluginPermissionDescriptor,
} from '@/api/plugins'
import type { PluginTrustLevel } from '@/plugin-runtime/hostBridge'

export const PLUGIN_CATALOG_QUERY_KEY = ['plugin', 'registries', 'catalog'] as const

/** 自动检测插件目录更新的缓存有效期（10 分钟），手动刷新可随时强制绕过缓存 */
export const PLUGIN_CATALOG_STALE_TIME_MS = 10 * 60 * 1000

export type PluginVersionRelation = 'install' | 'upgrade' | 'same' | 'switch'

export interface ResolvedCatalogEntry extends PluginCatalogEntry {
  installed: boolean
  installed_version?: string
  upgradable: boolean
  versionRelation: PluginVersionRelation
  addedPermissions: PluginPermissionDescriptor[]
}

export interface PluginUpgradeDialogState {
  open: boolean
  inspectRequest: PluginInstallInspectRequest | null
  initialInspect: PluginInstallInspectResult | null
}

export interface BatchUpgradeProgress {
  current: number
  total: number
  currentPluginId: string
  currentPluginName: string
}

export type PluginUpgradeAttemptResult =
  | { mode: 'dialog'; entry: ResolvedCatalogEntry; inspect: PluginInstallInspectResult }
  | { mode: 'upgraded'; entry: ResolvedCatalogEntry; inspect: PluginInstallInspectResult }

export function getCatalogEntryKey(entry: Pick<PluginCatalogEntry, 'registry_id' | 'id' | 'version'>): string {
  return `${entry.registry_id}:${entry.id}:${entry.version}`
}

export function classifyVersionRelation(
  installed: boolean,
  targetVersion?: string,
  installedVersion?: string,
): PluginVersionRelation {
  if (!installed) return 'install'
  const target = (targetVersion || '').trim()
  const current = (installedVersion || '').trim()
  if (!target || !current) return 'same'

  const cmp = compareSemver(target, current)
  if (cmp !== null) {
    if (cmp > 0) return 'upgrade'
    if (cmp === 0) return 'same'
    return 'switch'
  }
  const normTarget = target.replace(/^v/i, '')
  const normCurrent = current.replace(/^v/i, '')
  return normTarget === normCurrent ? 'same' : 'switch'
}

/**
 * 将远端目录条目与本地已安装插件快照对齐，统一计算版本关系与新增权限差异。
 */
export function resolveCatalogEntries(
  items: PluginCatalogEntry[] | undefined,
  installedPlugins: InstalledPlugin[],
): ResolvedCatalogEntry[] {
  if (!items || items.length === 0) return []
  const installedById = new Map<string, InstalledPlugin>()
  for (const plugin of installedPlugins) {
    installedById.set(plugin.id, plugin)
  }

  return items.map(item => {
    const local = installedById.get(item.id)
    const installed = item.installed || Boolean(local)
    const installedVersion = item.installed_version || local?.version
    const versionRelation = classifyVersionRelation(installed, item.version, installedVersion)
    const upgradable = versionRelation === 'upgrade'
    const addedPermissions: PluginPermissionDescriptor[] = upgradable
      ? computeCatalogAddedPermissions(
          {
            ...item,
            installed,
          },
          local,
        )
      : []

    return {
      ...item,
      installed,
      installed_version: installedVersion,
      upgradable,
      versionRelation,
      addedPermissions,
    }
  })
}

function getTrustRank(level: PluginTrustLevel): number {
  if (level === 'official') return 3
  if (level === 'verified') return 2
  return 1
}

function shouldReplaceUpgradeCandidate(
  candidate: ResolvedCatalogEntry,
  existing: ResolvedCatalogEntry,
  localRegistryId?: string,
): boolean {
  // 已安装插件若记录了来源 registry_id，优先匹配同源更新
  if (localRegistryId) {
    const candidateMatches = candidate.registry_id === localRegistryId
    const existingMatches = existing.registry_id === localRegistryId
    if (candidateMatches !== existingMatches) {
      return candidateMatches
    }
  }

  // 次优先信任等级（official > verified > community）
  const trustDiff = getTrustRank(candidate.trust_level) - getTrustRank(existing.trust_level)
  if (trustDiff !== 0) {
    return trustDiff > 0
  }

  // 同信任等级取更高 semver 版本
  const verCmp = compareSemver(candidate.version, existing.version)
  return verCmp !== null && verCmp > 0
}

/**
 * 基于目录响应与本地已安装插件生成「插件 ID → 最佳可升级目标」映射。
 * 仅收录已安装、兼容当前核心版本与平台架构、且严格 semver 可升级的插件。
 */
export function buildPluginUpdatesMap(
  items: PluginCatalogEntry[] | undefined,
  installedPlugins: InstalledPlugin[],
): Map<string, ResolvedCatalogEntry> {
  const map = new Map<string, ResolvedCatalogEntry>()
  if (!items || items.length === 0 || installedPlugins.length === 0) {
    return map
  }

  const installedById = new Map<string, InstalledPlugin>()
  for (const plugin of installedPlugins) {
    installedById.set(plugin.id, plugin)
  }

  const resolved = resolveCatalogEntries(items, installedPlugins)
  for (const entry of resolved) {
    const local = installedById.get(entry.id)
    if (!local) continue
    if (entry.versionRelation !== 'upgrade') continue
    if (!entry.compatible || !entry.platform_supported) continue

    const existing = map.get(entry.id)
    if (!existing || shouldReplaceUpgradeCandidate(entry, existing, local.registry_id)) {
      map.set(entry.id, entry)
    }
  }

  return map
}

/**
 * 判断实时 inspect 结果是否必须弹出权限审批弹窗（严格保留 #505 安全门禁，绝不绕过）。
 */
export function inspectRequiresPermissionDialog(inspect: PluginInstallInspectResult): boolean {
  return (
    inspect.trust_level === 'community' ||
    !inspect.is_upgrade ||
    !inspect.compatible ||
    !inspect.platform_supported ||
    inspect.added_permissions.length > 0 ||
    inspect.missing_binaries.length > 0 ||
    Boolean(inspect.fetched_via_proxy) ||
    Boolean(inspect.warnings && inspect.warnings.length > 0)
  )
}

export function buildInspectRequestFromEntry(entry: PluginCatalogEntry): PluginInstallInspectRequest {
  return {
    plugin_id: entry.id,
    registry_id: entry.registry_id || undefined,
    version: entry.version || undefined,
    package_url: entry.package_url,
  }
}

/**
 * 执行单次升级预检并在确认无新增权限与风险门禁时直接完成升级；
 * 若存在新增权限、社区来源、代理回退、不兼容或警告，则交回权限审批弹窗处理。
 */
export async function attemptDirectPluginUpgrade(
  entry: ResolvedCatalogEntry,
): Promise<PluginUpgradeAttemptResult> {
  const inspect = await inspectPluginInstall(buildInspectRequestFromEntry(entry))
  if (inspectRequiresPermissionDialog(inspect)) {
    return { mode: 'dialog', entry, inspect }
  }

  await installPlugin({
    plugin_id: inspect.plugin_id,
    registry_id: inspect.registry_id || entry.registry_id || undefined,
    version: inspect.version || entry.version || undefined,
    confirmed_permissions: inspect.declared_permissions,
    granted_permissions: inspect.declared_permissions,
    upload_token: inspect.upload_token,
  })
  return { mode: 'upgraded', entry, inspect }
}

interface UsePluginUpgradeFlowOptions {
  onUpgraded?: () => void
}

/**
 * 插件页与插件源抽屉共用的升级状态机：
 * - 单插件升级：优先校验本地缓存风险与实时 inspect，无新增权限一键完成，有新增权限弹出 PluginPermissionDialog；
 * - 批量全部更新：按队列串行 inspect，无新增权限静默升级，遇新增权限或社区插件暂停等待用户弹窗决策后继续下一项。
 */
export function usePluginUpgradeFlow(options?: UsePluginUpgradeFlowOptions) {
  const queryClient = useQueryClient()
  const onUpgradedRef = useRef(options?.onUpgraded)
  onUpgradedRef.current = options?.onUpgraded

  const [upgradingKey, setUpgradingKey] = useState<string | null>(null)
  const [upgradingPluginId, setUpgradingPluginId] = useState<string | null>(null)
  const [batchProgress, setBatchProgress] = useState<BatchUpgradeProgress | null>(null)
  const [dialogState, setDialogState] = useState<PluginUpgradeDialogState>({
    open: false,
    inspectRequest: null,
    initialInspect: null,
  })

  const batchRunningRef = useRef(false)
  const unmountedRef = useRef(false)
  const dialogCompletedRef = useRef(false)
  const pendingApprovalResolveRef = useRef<((completed: boolean) => void) | null>(null)

  useEffect(() => {
    unmountedRef.current = false
    return () => {
      unmountedRef.current = true
      if (pendingApprovalResolveRef.current) {
        const resolve = pendingApprovalResolveRef.current
        pendingApprovalResolveRef.current = null
        resolve(false)
      }
    }
  }, [])

  const syncAfterUpgrade = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    onUpgradedRef.current?.()
  }, [queryClient])

  const openPermissionDialog = useCallback(
    (entry: PluginCatalogEntry, preloadedInspect?: PluginInstallInspectResult | null) => {
      dialogCompletedRef.current = false
      setDialogState({
        open: true,
        inspectRequest: buildInspectRequestFromEntry(entry),
        initialInspect: preloadedInspect || null,
      })
    },
    [],
  )

  const handleDialogOpenChange = useCallback((nextOpen: boolean) => {
    if (nextOpen) {
      setDialogState(prev => ({ ...prev, open: true }))
      return
    }
    setDialogState({
      open: false,
      inspectRequest: null,
      initialInspect: null,
    })
    const completed = dialogCompletedRef.current
    dialogCompletedRef.current = false
    if (pendingApprovalResolveRef.current) {
      const resolve = pendingApprovalResolveRef.current
      pendingApprovalResolveRef.current = null
      resolve(completed)
    }
  }, [])

  const handleDialogCompleted = useCallback(() => {
    dialogCompletedRef.current = true
    syncAfterUpgrade()
  }, [syncAfterUpgrade])

  const singleUpgradeMut = useMutation({
    mutationFn: async (entry: ResolvedCatalogEntry) => {
      setUpgradingKey(getCatalogEntryKey(entry))
      setUpgradingPluginId(entry.id)
      return attemptDirectPluginUpgrade(entry)
    },
    onSuccess: result => {
      if (result.mode === 'dialog') {
        openPermissionDialog(result.entry, result.inspect)
        return
      }
      toast.success(
        `已升级插件 ${result.inspect.name || result.entry.name} 至 v${result.inspect.version || result.entry.version}`,
      )
      syncAfterUpgrade()
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '升级插件失败，请检查网络或插件包后重试')
    },
    onSettled: () => {
      setUpgradingKey(null)
      setUpgradingPluginId(null)
    },
  })

  const upgradePlugin = useCallback(
    (entry: ResolvedCatalogEntry) => {
      if (batchRunningRef.current || singleUpgradeMut.isPending) return
      // 目录已明确为社区来源或含新增权限时直接打开审批弹窗（由弹窗执行单次 inspect）
      if (entry.trust_level === 'community' || entry.addedPermissions.length > 0) {
        openPermissionDialog(entry)
        return
      }
      singleUpgradeMut.mutate(entry)
    },
    [openPermissionDialog, singleUpgradeMut],
  )

  const waitForPermissionDialogDecision = useCallback(
    (entry: ResolvedCatalogEntry, inspect: PluginInstallInspectResult) =>
      new Promise<boolean>(resolve => {
        pendingApprovalResolveRef.current = resolve
        openPermissionDialog(entry, inspect)
      }),
    [openPermissionDialog],
  )

  const upgradeAllPlugins = useCallback(
    async (entries: ResolvedCatalogEntry[]) => {
      if (entries.length === 0 || batchRunningRef.current || singleUpgradeMut.isPending) {
        return
      }

      batchRunningRef.current = true
      const queue = [...entries]
      let upgradedCount = 0
      let skippedCount = 0
      let failedCount = 0
      let firstErrorMessage = ''

      try {
        for (let i = 0; i < queue.length; i += 1) {
          if (unmountedRef.current) break
          const entry = queue[i]
          const key = getCatalogEntryKey(entry)
          setUpgradingKey(key)
          setUpgradingPluginId(entry.id)
          setBatchProgress({
            current: i + 1,
            total: queue.length,
            currentPluginId: entry.id,
            currentPluginName: entry.name || entry.id,
          })

          try {
            const result = await attemptDirectPluginUpgrade(entry)
            if (unmountedRef.current) break

            if (result.mode === 'upgraded') {
              upgradedCount += 1
              syncAfterUpgrade()
            } else {
              const completed = await waitForPermissionDialogDecision(result.entry, result.inspect)
              if (unmountedRef.current) break
              if (completed) {
                upgradedCount += 1
              } else {
                skippedCount += 1
              }
            }
          } catch (err) {
            failedCount += 1
            if (!firstErrorMessage && err instanceof Error && err.message) {
              firstErrorMessage = err.message
            }
          }
        }
      } finally {
        batchRunningRef.current = false
        if (!unmountedRef.current) {
          setUpgradingKey(null)
          setUpgradingPluginId(null)
          setBatchProgress(null)
        }
      }

      if (unmountedRef.current) return

      if (upgradedCount > 0) {
        syncAfterUpgrade()
      }

      if (failedCount === 0 && skippedCount === 0 && upgradedCount > 0) {
        toast.success(`已升级全部 ${upgradedCount} 个插件`)
      } else if (upgradedCount === 0 && failedCount > 0 && skippedCount === 0) {
        toast.error(firstErrorMessage || `批量更新失败（${failedCount} 个插件升级异常）`)
      } else if (upgradedCount === 0 && failedCount === 0 && skippedCount > 0) {
        toast.info(`已跳过 ${skippedCount} 个待确认插件更新`)
      } else {
        const parts: string[] = []
        if (upgradedCount > 0) parts.push(`成功 ${upgradedCount} 个`)
        if (skippedCount > 0) parts.push(`跳过 ${skippedCount} 个`)
        if (failedCount > 0) parts.push(`失败 ${failedCount} 个`)
        if (failedCount > 0) {
          toast.warning(`批量更新完成：${parts.join('，')}`)
        } else {
          toast.success(`批量更新完成：${parts.join('，')}`)
        }
      }
    },
    [singleUpgradeMut.isPending, syncAfterUpgrade, waitForPermissionDialogDecision],
  )

  return {
    upgradingKey,
    upgradingPluginId,
    batchProgress,
    isUpgrading: Boolean(upgradingPluginId) || Boolean(batchProgress) || singleUpgradeMut.isPending,
    dialogState,
    openPermissionDialog,
    handleDialogOpenChange,
    handleDialogCompleted,
    upgradePlugin,
    upgradeAllPlugins,
  }
}
