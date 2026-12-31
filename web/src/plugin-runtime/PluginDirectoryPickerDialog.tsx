import { useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { QueryClient, QueryClientContext, QueryClientProvider } from '@tanstack/react-query'
import { toast } from '@/design-system'
import { StoragePathPickerDialog } from '@/features/files/StoragePathPickerDialog'
import { STORAGE_TYPE_META } from '@/features/settings/settingsTypes'
import { ApiError, api } from '@/lib/api/client'
import type { FileItem } from '@/lib/api/types'
import type {
  PluginDirectoryPickerScope,
  PluginPickDirectoryOptions,
  PluginPickDirectoryResult,
} from './hostBridge'

export const PLUGIN_DIRECTORY_PICKER_SCOPE: PluginDirectoryPickerScope = 'configured_roots'

const ALLOWED_STORAGE_ALIASES: Record<string, string> = {
  '': 'local',
  local: 'local',
  u115: 'u115',
  '115': 'u115',
  cloud115: 'u115',
  u139: 'u139',
  '139': 'u139',
  '139yun': 'u139',
  cloud139: 'u139',
  mobile139: 'u139',
  guangya: 'guangya',
  guangyapan: 'guangya',
  uguangya: 'guangya',
  gyp: 'guangya',
  gy: 'guangya',
  gdrive: 'gdrive',
  googledrive: 'gdrive',
  google_drive: 'gdrive',
  'google-drive': 'gdrive',
  gd: 'gdrive',
}

const PICKER_CONTROL_CHAR_RE = /[\x00-\x1f\x7f]/

export interface NormalizedPluginDirectoryPickerRequest {
  storage: string
  initialPath: string
  scope: PluginDirectoryPickerScope
  title: string
}

export interface PluginDirectoryPickerRootItem {
  path: string
  name: string
  storage: string
}

interface PluginDirectoryPickerListResponse {
  plugin_id: string
  storage: string
  scope: string
  path: string
  roots: PluginDirectoryPickerRootItem[]
  entries: FileItem[]
}

interface PluginDirectoryPickerConfirmResponse {
  storage: string
  path: string
  scope: string
}

function unwrapData<T>(res: T | { success?: boolean; message?: string; data?: T }): T {
  if (res && typeof res === 'object' && 'success' in res && (res as { success?: boolean }).success === false) {
    throw new Error((res as { message?: string }).message || '宿主目录选择器请求失败')
  }
  if (res && typeof res === 'object' && 'data' in res && (res as { data?: T }).data !== undefined) {
    return (res as { data: T }).data
  }
  return res as T
}

/**
 * 宿主侧前置校验与归一化 pickDirectory 请求参数：
 * - 仅允许 scope === 'configured_roots'（严禁 host_local 或其他未支持作用域）；
 * - 仅允许受支持存储类型（默认 local，禁止 strm 与未知存储）；
 * - 拒绝含 '..'、反斜杠、空字节、控制字符或相对路径的 initialPath。
 */
export function normalizePluginDirectoryPickerRequest(
  opts?: PluginPickDirectoryOptions,
): NormalizedPluginDirectoryPickerRequest {
  const rawScope = typeof opts?.scope === 'string' ? opts.scope.trim() : ''
  if (rawScope && rawScope !== PLUGIN_DIRECTORY_PICKER_SCOPE) {
    throw new Error(`不支持的目录选择器作用域: ${rawScope}（仅允许 ${PLUGIN_DIRECTORY_PICKER_SCOPE}）`)
  }

  const rawStorage = typeof opts?.storage === 'string' ? opts.storage.trim().toLowerCase() : ''
  if (rawStorage === 'strm') {
    throw new Error('不支持 storage=strm，本地 STRM 目录已纳入 storage=local 范围')
  }
  const normalizedStorage = ALLOWED_STORAGE_ALIASES[rawStorage]
  if (!normalizedStorage) {
    throw new Error(`不支持的存储类型: ${opts?.storage ?? ''}`)
  }

  const rawInitial = typeof opts?.initialPath === 'string' ? opts.initialPath.trim() : ''
  let normalizedPath = '/'
  if (rawInitial) {
    if (PICKER_CONTROL_CHAR_RE.test(rawInitial) || rawInitial.includes('\\')) {
      throw new Error('初始目录路径包含非法字符')
    }
    for (const seg of rawInitial.split('/')) {
      if (seg === '..') {
        throw new Error('安全拦截：初始目录路径禁止包含 ".."')
      }
    }
    if (!rawInitial.startsWith('/')) {
      throw new Error('初始目录路径必须为以 "/" 开头的绝对路径')
    }
    normalizedPath = rawInitial === '/' ? '/' : rawInitial.replace(/\/+$/, '') || '/'
  }

  const rawTitle = typeof opts?.title === 'string' ? opts.title.replace(PICKER_CONTROL_CHAR_RE, '').trim() : ''
  const title = rawTitle ? rawTitle.slice(0, 120) : '选择目录'

  return {
    storage: normalizedStorage,
    initialPath: normalizedPath,
    scope: PLUGIN_DIRECTORY_PICKER_SCOPE,
    title,
  }
}

async function fetchPluginDirectoryPickerList(params: {
  pluginId: string
  storage: string
  scope: PluginDirectoryPickerScope
  path: string
}): Promise<PluginDirectoryPickerListResponse> {
  const res = await api.post<
    PluginDirectoryPickerListResponse | { success?: boolean; message?: string; data?: PluginDirectoryPickerListResponse }
  >(
    'plugin/directory-picker/list',
    {
      plugin_id: params.pluginId,
      storage: params.storage,
      scope: params.scope,
      path: params.path,
    },
    { skipForbiddenToast: true },
  )
  const data = unwrapData(res)
  return {
    plugin_id: data?.plugin_id || params.pluginId,
    storage: data?.storage || params.storage,
    scope: data?.scope || params.scope,
    path: data?.path || params.path,
    roots: Array.isArray(data?.roots) ? data.roots : [],
    entries: Array.isArray(data?.entries) ? data.entries : [],
  }
}

async function confirmPluginDirectoryPickerSelection(params: {
  pluginId: string
  storage: string
  scope: PluginDirectoryPickerScope
  path: string
}): Promise<PluginDirectoryPickerConfirmResponse> {
  const res = await api.post<
    | PluginDirectoryPickerConfirmResponse
    | { success?: boolean; message?: string; data?: PluginDirectoryPickerConfirmResponse }
  >(
    'plugin/directory-picker/confirm',
    {
      plugin_id: params.pluginId,
      storage: params.storage,
      scope: params.scope,
      path: params.path,
    },
    { skipForbiddenToast: true },
  )
  const data = unwrapData(res)
  if (!data || typeof data.path !== 'string' || !data.path.trim()) {
    throw new Error('宿主未返回合法的确认目录路径')
  }
  return {
    storage: data.storage || params.storage,
    path: data.path,
    scope: data.scope || params.scope,
  }
}

interface ActivePickerSession {
  request: NormalizedPluginDirectoryPickerRequest
  initialPath: string
  roots: PluginDirectoryPickerRootItem[]
  resolve: (result: PluginPickDirectoryResult) => void
}

export interface PluginDirectoryPickerController {
  pickDirectory: (opts?: PluginPickDirectoryOptions) => Promise<PluginPickDirectoryResult>
  closePicker: () => void
  activeSession: ActivePickerSession | null
  pluginId: string
  handleOpenChange: (nextOpen: boolean) => void
  handleSelect: (selected: { storage: string; path: string }) => Promise<boolean>
}

/**
 * 为社区 iframe / verified 插件管理单实例宿主目录选择器会话：
 * - 先在宿主侧完成参数校验与后端权限/白名单预检，拒绝未获 storage:read、非法 scope 或越界 initialPath 且不弹窗；
 * - 用户确认后必须经后端 /api/v1/plugin/directory-picker/confirm 权威裁决并写入审计日志后才向插件返回路径；
 * - 取消/ESC/卸载/导航吊销时立即关闭弹窗并返回 { cancelled: true }。
 */
export function usePluginDirectoryPicker(pluginId: string): PluginDirectoryPickerController {
  const [activeSession, setActiveSession] = useState<ActivePickerSession | null>(null)
  const activeSessionRef = useRef<ActivePickerSession | null>(null)
  const preflightingRef = useRef(false)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      const pending = activeSessionRef.current
      if (pending) {
        activeSessionRef.current = null
        pending.resolve({ cancelled: true })
      }
    }
  }, [pluginId])

  const closePicker = useCallback(() => {
    const pending = activeSessionRef.current
    if (!pending) return
    activeSessionRef.current = null
    setActiveSession(null)
    pending.resolve({ cancelled: true })
  }, [])

  const pickDirectory = useCallback(
    async (opts?: PluginPickDirectoryOptions): Promise<PluginPickDirectoryResult> => {
      const normalized = normalizePluginDirectoryPickerRequest(opts)
      if (preflightingRef.current || activeSessionRef.current) {
        throw new Error('目录选择器已打开，请先完成或取消当前选择')
      }

      preflightingRef.current = true
      let preflight: PluginDirectoryPickerListResponse
      let effectiveInitialPath = normalized.initialPath
      try {
        try {
          preflight = await fetchPluginDirectoryPickerList({
            pluginId,
            storage: normalized.storage,
            scope: normalized.scope,
            path: normalized.initialPath,
          })
        } catch (err) {
          // 若 initialPath 在白名单内但尚未创建（404），平滑回退至受限根目录列表视图；
          // 权限不足（403 auth）、非法 scope 或白名单外/敏感路径（403 policy）必须立即拒绝且绝不弹窗。
          if (err instanceof ApiError && err.status === 404 && normalized.initialPath !== '/') {
            effectiveInitialPath = '/'
            preflight = await fetchPluginDirectoryPickerList({
              pluginId,
              storage: normalized.storage,
              scope: normalized.scope,
              path: '/',
            })
          } else {
            throw err
          }
        }
      } finally {
        preflightingRef.current = false
      }

      if (!mountedRef.current) {
        return { cancelled: true }
      }

      return new Promise<PluginPickDirectoryResult>(resolve => {
        const session: ActivePickerSession = {
          request: normalized,
          initialPath: effectiveInitialPath,
          roots: preflight.roots,
          resolve,
        }
        activeSessionRef.current = session
        setActiveSession(session)
      })
    },
    [pluginId],
  )

  const handleOpenChange = useCallback((nextOpen: boolean) => {
    if (!nextOpen) {
      const pending = activeSessionRef.current
      if (pending) {
        activeSessionRef.current = null
        setActiveSession(null)
        pending.resolve({ cancelled: true })
      }
    }
  }, [])

  const handleSelect = useCallback(
    async (selected: { storage: string; path: string }): Promise<boolean> => {
      const pending = activeSessionRef.current
      if (!pending) return true
      try {
        const confirmed = await confirmPluginDirectoryPickerSelection({
          pluginId,
          storage: pending.request.storage,
          scope: pending.request.scope,
          path: selected.path,
        })
        if (activeSessionRef.current === pending) {
          activeSessionRef.current = null
          setActiveSession(null)
          pending.resolve({
            cancelled: false,
            storage: confirmed.storage,
            path: confirmed.path,
          })
        }
        return true
      } catch (err) {
        toast.error(err instanceof Error ? err.message : '所选目录未通过宿主白名单校验')
        return false
      }
    },
    [pluginId],
  )

  return {
    pickDirectory,
    closePicker,
    activeSession,
    pluginId,
    handleOpenChange,
    handleSelect,
  }
}

function PluginDirectoryPickerDialogInner({
  controller,
}: {
  controller: PluginDirectoryPickerController
}) {
  const { activeSession, pluginId, handleOpenChange, handleSelect } = controller

  const storage = activeSession?.request.storage || 'local'
  const storageLabel =
    STORAGE_TYPE_META[storage]?.label ||
    (storage === 'u115'
      ? '115 网盘'
      : storage === 'u139'
        ? '中国移动云盘'
        : storage === 'guangya'
          ? '光鸭云盘'
          : storage === 'gdrive'
            ? 'Google Drive'
            : '本地存储')

  const storageOptions = useMemo(() => [{ value: storage, label: storageLabel }], [storage, storageLabel])

  const restrictedRoots = useMemo(
    () => (activeSession ? activeSession.roots.map(r => r.path) : []),
    [activeSession],
  )

  const presets = useMemo(
    () =>
      (activeSession?.roots || []).map(r => ({
        value: r.path,
        label: r.name || r.path,
        storage: r.storage || storage,
      })),
    [activeSession, storage],
  )

  const customListDirectories = useCallback(
    async (params: { storage: string; path: string }) => {
      const res = await fetchPluginDirectoryPickerList({
        pluginId,
        storage: params.storage,
        scope: PLUGIN_DIRECTORY_PICKER_SCOPE,
        path: params.path,
      })
      return res.entries
    },
    [pluginId],
  )

  if (!activeSession) {
    return null
  }

  return (
    <StoragePathPickerDialog
      open={true}
      onOpenChange={handleOpenChange}
      storage={storage}
      initialPath={activeSession.initialPath}
      storageOptions={storageOptions}
      presets={presets}
      title={activeSession.request.title}
      description="仅允许浏览和选择宿主已配置的白名单目录及已启用下载器本地保存目录（只读）。"
      allowClear={false}
      disallowRoot={true}
      readOnly={true}
      restrictedRoots={restrictedRoots}
      queryKeyPrefix={`plugin-directory-picker:${pluginId}`}
      customListDirectories={customListDirectories}
      onSelect={handleSelect}
    />
  )
}

/**
 * 宿主渲染的插件只读白名单目录选择器弹窗外壳（复用 StoragePathPickerDialog，自动兼容有无外层 QueryClientProvider）。
 */
export function PluginDirectoryPickerHost({
  controller,
}: {
  controller: PluginDirectoryPickerController
}) {
  const existingQueryClient = useContext(QueryClientContext)
  const fallbackQueryClient = useMemo(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: { retry: false, gcTime: 0 },
        },
      }),
    [],
  )

  if (!controller.activeSession) {
    return null
  }

  if (existingQueryClient) {
    return <PluginDirectoryPickerDialogInner controller={controller} />
  }
  return (
    <QueryClientProvider client={fallbackQueryClient}>
      <PluginDirectoryPickerDialogInner controller={controller} />
    </QueryClientProvider>
  )
}
