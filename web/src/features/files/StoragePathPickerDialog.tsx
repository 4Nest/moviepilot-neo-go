import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { useVirtualizer } from '@tanstack/react-virtual'
import {
  AlertTriangle,
  ArrowUp,
  Check,
  Cloud,
  FolderOpen,
  FolderPlus,
  HardDrive,
  Home,
  RefreshCw,
  Search,
  Sparkles,
  X,
} from 'lucide-react'
import {
  Breadcrumb,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  EmptyState,
  Input,
  ScrollArea,
  Select,
  ShimmerSkeleton,
  SideFolder,
  Skeleton,
  Spinner,
  cn,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import type { FileItem } from '@/lib/api/types'
import { STORAGE_TYPE_META, isSupportedStorageType, normalizeSupportedStorageType } from '@/features/settings/settingsTypes'
import {
  createFallbackObserveElementRect,
  createFocusPreservingRangeExtractor,
  readVirtualViewportRect,
  safeElementScrollToFn,
  syncVirtualScrollTop,
} from '@/lib/virtualViewport'
import { useUIStore } from '@/stores/uiStore'
import { StoragePathPickerRow } from './StoragePathPickerRow'

const PICKER_ROW_HEIGHT = 36
const PICKER_ROW_GAP = 2
const PICKER_FALLBACK_VIEWPORT_HEIGHT = 310
const PICKER_OVERSCAN = 6
const observePickerViewportRect = createFallbackObserveElementRect(PICKER_FALLBACK_VIEWPORT_HEIGHT)
const dirNameCollator = new Intl.Collator(undefined, { numeric: true })

interface NormalizedDirEntry {
  key: string
  name: string
  lowerName: string
  normPath: string
  fileId: string
}

export interface PathPickerStorageOption {
  value: string
  label: string
}

export interface PathPickerPreset {
  value: string
  label: string
  storage?: string
}

export interface StoragePathPickerDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  storage: string
  initialPath?: string
  storageOptions: PathPickerStorageOption[]
  presets?: PathPickerPreset[]
  title?: string
  description?: string
  allowClear?: boolean
  /** 禁止选择根目录 /（如 115 分享转存必须选择子目录） */
  disallowRoot?: boolean
  /** 只读目录选择模式：隐藏新建目录按钮与表单，严禁创建/删除目录（供社区插件受限选择器复用） */
  readOnly?: boolean
  /** 仅允许浏览和选择白名单根目录及其子目录，禁止向上越出授权根或提交白名单外路径 */
  restrictedRoots?: string[]
  /** 自定义查询键前缀（隔离受限选择器与管理员全局存储浏览缓存） */
  queryKeyPrefix?: string
  /** 自定义只读目录列表拉取器（未传入时默认调用管理员 POST /api/v1/storage/list） */
  customListDirectories?: (params: { storage: string; path: string; fileid?: string }) => Promise<FileItem[]>
  onSelect: (result: { storage: string; path: string; fileid?: string }) => boolean | void | Promise<boolean | void>
}

function normalizeBrowsePath(p?: string): string {
  const raw = (p || '').trim().replace(/\\/g, '/')
  if (!raw || raw === '/') return '/'
  const prefixed = raw.startsWith('/') ? raw : `/${raw}`
  return prefixed.replace(/\/+$/, '') || '/'
}

function findMatchingRestrictedRoot(targetPath: string, roots: string[]): string | null {
  const norm = normalizeBrowsePath(targetPath)
  if (norm === '/' || roots.length === 0) return null
  let best: string | null = null
  for (const root of roots) {
    if (norm === root || norm.startsWith(`${root}/`)) {
      if (!best || root.length > best.length) {
        best = root
      }
    }
  }
  return best
}

function isPathWithinRestrictedRoots(targetPath: string, roots: string[]): boolean {
  return findMatchingRestrictedRoot(targetPath, roots) !== null
}

function parentDirOf(p: string, restrictedRoots?: string[]): string {
  const norm = normalizeBrowsePath(p)
  if (norm === '/') return '/'
  if (restrictedRoots !== undefined) {
    const matchedRoot = findMatchingRestrictedRoot(norm, restrictedRoots)
    if (!matchedRoot || norm === matchedRoot) {
      return '/'
    }
    const idx = norm.lastIndexOf('/')
    const parent = idx <= 0 ? '/' : norm.slice(0, idx)
    return isPathWithinRestrictedRoots(parent, restrictedRoots) ? parent : '/'
  }
  const idx = norm.lastIndexOf('/')
  return idx <= 0 ? '/' : norm.slice(0, idx)
}

function formatPresetChipLabel(preset: PathPickerPreset): string {
  const shortTitle = preset.label.split(' (')[0]?.trim()
  const norm = normalizeBrowsePath(preset.value)
  const parts = norm.split('/').filter(Boolean)
  const tail = parts.length > 2 ? `…/${parts.slice(-2).join('/')}` : norm
  return shortTitle && shortTitle !== preset.value ? `${shortTitle} · ${tail}` : tail
}

/**
 * 通用存储目录选择器弹窗（对齐 FilesPage 单壳工作台美学，零套娃、切目录零闪烁）：
 * - 真实调用 `POST /api/v1/storage/list` 浏览本地存储、115 网盘与其他已配置存储；
 * - 仅展示归属当前存储的快捷目录，支持面包屑、返回上级、单击选中/双击进入与原地新建文件夹。
 */
export function StoragePathPickerDialog({
  open,
  onOpenChange,
  storage,
  initialPath = '/',
  storageOptions,
  presets = [],
  title = '选择目标目录',
  description = '浏览本地存储或云盘目录，单击选中文件夹，双击进入下级目录。',
  allowClear = true,
  disallowRoot = false,
  readOnly = false,
  restrictedRoots,
  queryKeyPrefix = 'storage-picker',
  customListDirectories,
  onSelect,
}: StoragePathPickerDialogProps) {
  const hasRestrictedRoots = restrictedRoots !== undefined
  const normalizedRestrictedRoots = useMemo(() => {
    if (restrictedRoots === undefined) return undefined
    const seen = new Set<string>()
    const out: string[] = []
    for (const r of restrictedRoots) {
      const norm = normalizeBrowsePath(r)
      if (!norm || norm === '/' || seen.has(norm)) continue
      seen.add(norm)
      out.push(norm)
    }
    return out
  }, [restrictedRoots])
  const selectableStorages = useMemo(() => {
    const seen = new Set<string>()
    const list: PathPickerStorageOption[] = []
    for (const o of storageOptions) {
      if (!o.value || !isSupportedStorageType(o.value)) continue
      const norm = normalizeSupportedStorageType(o.value)
      if (seen.has(norm)) continue
      seen.add(norm)
      list.push({ value: norm, label: o.label })
    }
    if (list.length === 0) {
      return [
        { value: 'local', label: '本地存储' },
        { value: 'u115', label: '115 网盘' },
        { value: 'u139', label: '中国移动云盘' },
        { value: 'guangya', label: '光鸭云盘' },
        { value: 'gdrive', label: 'Google Drive' },
      ]
    }
    return list
  }, [storageOptions])

  const resolveInitialStorage = () => {
    const clean = (storage || '').trim().toLowerCase()
    if (clean && !isSupportedStorageType(clean)) return clean
    const norm = normalizeSupportedStorageType(clean)
    if (norm && selectableStorages.some(s => s.value === norm)) return norm
    return selectableStorages[0]?.value || 'local'
  }

  const privacyMode = useUIStore(s => s.privacyMode)
  const breadcrumbScrollRef = useRef<HTMLDivElement | null>(null)
  const listViewportRef = useRef<HTMLDivElement | null>(null)
  const listContainerRef = useRef<HTMLDivElement | null>(null)
  const scrollHistoryRef = useRef<Map<string, number>>(new Map())
  const pendingScrollTopRef = useRef<number | null>(null)
  const pendingFocusIndexRef = useRef<number | null>(null)
  const [activeStorage, setActiveStorage] = useState<string>(resolveInitialStorage)
  const [currentPath, setCurrentPath] = useState<string>('/')
  const [currentFileId, setCurrentFileId] = useState<string>('')
  const [selectedPath, setSelectedPath] = useState<string>('/')
  const [selectedFileId, setSelectedFileId] = useState<string>('')
  const [search, setSearch] = useState('')
  const [creatingDir, setCreatingDir] = useState(false)
  const [newDirName, setNewDirName] = useState('')
  const [confirming, setConfirming] = useState(false)
  const activeContextRef = useRef({ storage: activeStorage, path: currentPath })
  activeContextRef.current = { storage: activeStorage, path: currentPath }
  const [focusedIndex, setFocusedIndex] = useState<number | null>(null)

  useEffect(() => {
    const el = breadcrumbScrollRef.current
    if (el) {
      el.scrollLeft = el.scrollWidth
    }
  }, [open, currentPath, activeStorage])

  useEffect(() => {
    if (!open) {
      scrollHistoryRef.current.clear()
      pendingScrollTopRef.current = null
      pendingFocusIndexRef.current = null
      setFocusedIndex(null)
      return
    }
    const initStorage = resolveInitialStorage()
    const initPath = normalizeBrowsePath(initialPath)
    scrollHistoryRef.current.clear()
    pendingScrollTopRef.current = 0
    pendingFocusIndexRef.current = null
    setActiveStorage(initStorage)
    setCurrentPath(initPath)
    setCurrentFileId('')
    setSelectedPath(initPath)
    setSelectedFileId('')
    setSearch('')
    setCreatingDir(false)
    setNewDirName('')
    setConfirming(false)
    setFocusedIndex(null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, storage, initialPath])

  const isUnsupportedLegacyStorage = !isSupportedStorageType(activeStorage)

  const pickerStorageSelectOptions = useMemo(() => {
    if (!isUnsupportedLegacyStorage) return selectableStorages
    const legacyLabel = `${STORAGE_TYPE_META[activeStorage]?.label || activeStorage}（暂不支持）`
    return [{ value: activeStorage, label: legacyLabel }, ...selectableStorages]
  }, [isUnsupportedLegacyStorage, activeStorage, selectableStorages])

  const listQ = useQuery({
    queryKey: [queryKeyPrefix, activeStorage, currentPath, currentFileId],
    queryFn: async () => {
      if (!isSupportedStorageType(activeStorage)) return []
      if (customListDirectories) {
        return customListDirectories({
          storage: activeStorage,
          path: currentPath,
          fileid: currentFileId || undefined,
        })
      }
      const payload: Record<string, unknown> = {
        storage: activeStorage,
        type: 'dir',
        path: currentPath,
      }
      if (currentFileId) {
        payload.fileid = currentFileId
      }
      const res = await api.post<FileItem[] | { success?: boolean; message?: string; data?: FileItem[] }>(
        'storage/list',
        payload,
      )
      if (res && !Array.isArray(res) && res.success === false) {
        throw new Error(res.message || '读取目录列表失败')
      }
      return Array.isArray(res) ? res : res?.data || []
    },
    enabled: open && !isUnsupportedLegacyStorage,
    // 仅在同存储内部切换目录时保留上一帧列表零闪烁；跨存储切换立即清空旧列表防止残留错位提交
    placeholderData: (previousData, previousQuery) => {
      const prevStorage = Array.isArray(previousQuery?.queryKey) ? previousQuery.queryKey[1] : undefined
      return prevStorage === activeStorage ? previousData : undefined
    },
    staleTime: customListDirectories ? 0 : 15_000,
    retry: false,
  })

  const mkdirMut = useMutation({
    mutationFn: async (vars: { name: string; storage: string; path: string }) =>
      api.post<{ success?: boolean; message?: string }>('storage/mkdir', {
        storage: vars.storage,
        path: vars.path,
        name: vars.name,
      }),
    onSuccess: (res, vars) => {
      if (res && res.success === false) {
        toast.error(res.message || '创建目录失败')
        return
      }
      toast.success(`已创建目录：${vars.name}`)
      // 若创建请求返回时用户已切换存储或目录，禁止用旧上下文覆写当前选区
      if (
        activeContextRef.current.storage !== vars.storage ||
        activeContextRef.current.path !== vars.path
      ) {
        return
      }
      const created = vars.path === '/' ? `/${vars.name}` : `${vars.path}/${vars.name}`
      setCreatingDir(false)
      setNewDirName('')
      setSelectedPath(created)
      setSelectedFileId('')
      void listQ.refetch()
    },
    onError: err => toast.error(err instanceof Error ? err.message : '创建目录失败'),
  })

  // 目录排序仅随接口数据变化重算一次，本地搜索筛选无需重复排序
  const { allDirs, fileCount } = useMemo(() => {
    const raw = listQ.data || []
    const onlyDirs: NormalizedDirEntry[] = []
    let files = 0
    for (const item of raw) {
      if (item.storage && normalizeSupportedStorageType(item.storage) !== activeStorage) {
        continue
      }
      if (item.type === 'dir') {
        const normPath = normalizeBrowsePath(item.path)
        const fileId = (item.fileid || '').trim()
        onlyDirs.push({
          key: fileId || normPath,
          name: item.name,
          lowerName: item.name.toLowerCase(),
          normPath,
          fileId,
        })
      } else {
        files += 1
      }
    }
    onlyDirs.sort((a, b) => dirNameCollator.compare(a.name, b.name))
    return { allDirs: onlyDirs, fileCount: files }
  }, [listQ.data, activeStorage])

  const dirs = useMemo(() => {
    const q = search.trim().toLowerCase()
    if (!q) return allDirs
    return allDirs.filter(dir => dir.lowerName.includes(q))
  }, [allDirs, search])

  const rangeExtractor = useMemo(
    () => createFocusPreservingRangeExtractor(focusedIndex, dirs.length),
    [focusedIndex, dirs.length],
  )

  const getItemKey = useCallback(
    (index: number) => dirs[index]?.key ?? index,
    [dirs],
  )

  const rowVirtualizer = useVirtualizer({
    count: dirs.length,
    getScrollElement: () => listViewportRef.current,
    getItemKey,
    estimateSize: () => PICKER_ROW_HEIGHT,
    gap: PICKER_ROW_GAP,
    overscan: PICKER_OVERSCAN,
    initialRect: { width: 0, height: PICKER_FALLBACK_VIEWPORT_HEIGHT },
    observeElementRect: observePickerViewportRect,
    scrollToFn: safeElementScrollToFn,
    rangeExtractor,
    useFlushSync: false,
  })

  const virtualRows = rowVirtualizer.getVirtualItems()
  const totalListHeight = rowVirtualizer.getTotalSize()

  // 保存最新状态供稳定回调读取，避免击穿 StoragePathPickerRow 的 React.memo
  const navContextRef = useRef({
    activeStorage,
    currentPath,
    dirs,
    isUnsupportedLegacyStorage,
    normalizedRestrictedRoots,
  })
  navContextRef.current = {
    activeStorage,
    currentPath,
    dirs,
    isUnsupportedLegacyStorage,
    normalizedRestrictedRoots,
  }

  const breadcrumbs = useMemo(() => {
    if (normalizedRestrictedRoots !== undefined) {
      if (currentPath === '/') return []
      const matchedRoot = findMatchingRestrictedRoot(currentPath, normalizedRestrictedRoots)
      if (!matchedRoot) return []
      const out: Array<{ label: string; path: string }> = [{ label: matchedRoot, path: matchedRoot }]
      const rel = currentPath.slice(matchedRoot.length).replace(/^\/+/, '')
      if (rel) {
        let acc = matchedRoot
        for (const part of rel.split('/').filter(Boolean)) {
          acc += `/${part}`
          out.push({ label: part, path: acc })
        }
      }
      return out
    }
    const parts = currentPath.split('/').filter(Boolean)
    const out: Array<{ label: string; path: string }> = []
    let acc = ''
    for (const part of parts) {
      acc += `/${part}`
      out.push({ label: part, path: acc })
    }
    return out
  }, [currentPath, normalizedRestrictedRoots])

  // 严格按当前存储过滤快捷目录，绝不把本地路径混入 115 网盘视图
  const matchedPresets = useMemo(() => {
    if (!presets.length) return []
    return presets.filter(p => {
      const pSt = (p.storage || 'local').trim().toLowerCase()
      return pSt === activeStorage
    })
  }, [presets, activeStorage])

  const navigateInto = useCallback(
    (path: string, fileid?: string, options?: { restoreSavedScroll?: boolean }) => {
      const ctx = navContextRef.current
      const norm = normalizeBrowsePath(path)
      const cleanFileId = norm === '/' ? '' : (fileid || '').trim()

      // 离开当前目录前记录其滚动位置，供返回上一级或面包屑回退时恢复
      if (listViewportRef.current) {
        scrollHistoryRef.current.set(
          `${ctx.activeStorage}::${ctx.currentPath}`,
          listViewportRef.current.scrollTop,
        )
      }

      const savedTop = options?.restoreSavedScroll
        ? (scrollHistoryRef.current.get(`${ctx.activeStorage}::${norm}`) ?? 0)
        : 0
      pendingScrollTopRef.current = savedTop
      pendingFocusIndexRef.current = null
      setFocusedIndex(null)

      if (!options?.restoreSavedScroll) {
        rowVirtualizer.scrollToOffset(0)
        syncVirtualScrollTop(listViewportRef.current, 0)
      }

      setCurrentPath(norm)
      setCurrentFileId(cleanFileId)
      setSelectedPath(norm)
      setSelectedFileId(cleanFileId)
      setSearch('')
    },
    [rowVirtualizer],
  )

  const handleSelectRow = useCallback((normPath: string, fileId: string) => {
    setSelectedPath(normPath)
    setSelectedFileId(fileId)
  }, [])

  const handleEnterRow = useCallback(
    (normPath: string, fileId: string) => {
      navigateInto(normPath, fileId)
    },
    [navigateInto],
  )

  const handleFocusIndex = useCallback((index: number) => {
    setFocusedIndex(index)
  }, [])

  const handleRowKeyDown = useCallback(
    (index: number, normPath: string, fileId: string, e: KeyboardEvent<HTMLButtonElement>) => {
      const ctx = navContextRef.current
      const count = ctx.dirs.length
      if (count === 0) return

      let targetIndex: number | null = null
      if (e.key === 'ArrowDown') {
        targetIndex = Math.min(index + 1, count - 1)
      } else if (e.key === 'ArrowUp') {
        targetIndex = Math.max(index - 1, 0)
      } else if (e.key === 'Home') {
        targetIndex = 0
      } else if (e.key === 'End') {
        targetIndex = count - 1
      } else if (e.key === 'ArrowRight') {
        e.preventDefault()
        navigateInto(normPath, fileId)
        return
      } else if (e.key === 'Backspace' && !ctx.isUnsupportedLegacyStorage && ctx.currentPath !== '/') {
        e.preventDefault()
        navigateInto(parentDirOf(ctx.currentPath, ctx.normalizedRestrictedRoots), undefined, { restoreSavedScroll: true })
        return
      }

      if (targetIndex !== null) {
        e.preventDefault()
        pendingFocusIndexRef.current = targetIndex
        setFocusedIndex(targetIndex)
        const viewport = listViewportRef.current
        if (viewport) {
          const step = PICKER_ROW_HEIGHT + PICKER_ROW_GAP
          const itemStart = targetIndex * step
          const itemEnd = itemStart + PICKER_ROW_HEIGHT
          const viewportHeight = readVirtualViewportRect(viewport, PICKER_FALLBACK_VIEWPORT_HEIGHT).height
          const currentTop = viewport.scrollTop
          let nextTop: number | null = null
          if (itemStart < currentTop) {
            nextTop = itemStart
          } else if (itemEnd > currentTop + viewportHeight) {
            nextTop = Math.max(0, itemEnd - viewportHeight)
          }
          if (nextTop !== null) {
            rowVirtualizer.scrollToOffset(nextTop)
            syncVirtualScrollTop(viewport, nextTop)
          }
        } else {
          rowVirtualizer.scrollToIndex(targetIndex, { align: 'auto' })
        }
      }
    },
    [navigateInto, rowVirtualizer],
  )

  // 搜索词变更时立即回到顶部并清除旧焦点，避免筛选后列表下方留白
  const prevSearchRef = useRef(search)
  useLayoutEffect(() => {
    if (prevSearchRef.current === search) return
    prevSearchRef.current = search
    pendingFocusIndexRef.current = null
    setFocusedIndex(null)
    rowVirtualizer.scrollToOffset(0)
    syncVirtualScrollTop(listViewportRef.current, 0)
  }, [search, rowVirtualizer])

  // 目录数据就绪后恢复/重置滚动位置，并在结果缩短时校正越界 scrollTop
  useLayoutEffect(() => {
    if (!open) return
    const viewport = listViewportRef.current
    if (!viewport) return

    const viewportHeight = readVirtualViewportRect(viewport, PICKER_FALLBACK_VIEWPORT_HEIGHT).height
    const maxScroll = Math.max(0, totalListHeight - viewportHeight)

    if (pendingScrollTopRef.current !== null) {
      if (listQ.isPlaceholderData) return
      const targetTop = Math.min(pendingScrollTopRef.current, maxScroll)
      pendingScrollTopRef.current = null
      rowVirtualizer.scrollToOffset(targetTop)
      syncVirtualScrollTop(viewport, targetTop)
      return
    }

    if (viewport.scrollTop > maxScroll) {
      rowVirtualizer.scrollToOffset(maxScroll)
      syncVirtualScrollTop(viewport, maxScroll)
    }
  }, [open, activeStorage, currentPath, listQ.isPlaceholderData, totalListHeight, rowVirtualizer])

  // 键盘跨虚拟窗口跳转（如 ArrowDown / Home / End）后将 DOM 焦点同步到已挂载目标行
  useLayoutEffect(() => {
    const targetIdx = pendingFocusIndexRef.current
    if (targetIdx === null) return
    const container = listContainerRef.current
    if (!container) return
    const btn = container.querySelector<HTMLButtonElement>(`button[data-picker-row-index="${targetIdx}"]`)
    if (btn) {
      pendingFocusIndexRef.current = null
      btn.focus({ preventScroll: true })
    }
  }, [virtualRows, focusedIndex])

  const handleSwitchStorage = (next: string) => {
    scrollHistoryRef.current.clear()
    pendingScrollTopRef.current = 0
    pendingFocusIndexRef.current = null
    setFocusedIndex(null)
    rowVirtualizer.scrollToOffset(0)
    syncVirtualScrollTop(listViewportRef.current, 0)
    setActiveStorage(next)
    setCurrentPath('/')
    setCurrentFileId('')
    setSelectedPath('/')
    setSelectedFileId('')
    setSearch('')
    setCreatingDir(false)
  }

  const activeStorageLabel =
    selectableStorages.find(s => s.value === activeStorage)?.label ||
    (activeStorage === 'u115'
      ? '115 网盘'
      : activeStorage === 'u139'
        ? '中国移动云盘'
        : activeStorage === 'guangya'
          ? '光鸭云盘'
          : activeStorage === 'gdrive'
            ? 'Google Drive'
            : activeStorage)

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" className="max-w-2xl">
        <DialogHeader>
          <div className="flex items-center gap-2">
            <span className="h-8 w-8 rounded-lg bg-[var(--accent-soft)] text-[var(--accent-text)] inline-flex items-center justify-center shrink-0">
              {activeStorage === 'u115' || activeStorage === 'u139' || activeStorage === 'guangya' || activeStorage === 'gdrive' ? <Cloud className="h-4 w-4" /> : <FolderOpen className="h-4 w-4" />}
            </span>
            <div className="min-w-0">
              <DialogTitle>{title}</DialogTitle>
              <DialogDescription>{description}</DialogDescription>
            </div>
          </div>
        </DialogHeader>

        <DialogBody className="space-y-3">
          {/* 单一工作台外壳（对齐 FilesPage 一体化壳体，禁止多层圆角黑盒堆叠） */}
          <div className="rounded-xl border border-[var(--border-subtle)] bg-[var(--surface-recessed)]/45 overflow-hidden relative flex flex-col">
            {/* 顶部 2px 柔和加载指示（仅加载中显示，不闪骨架屏） */}
            {listQ.isFetching && (
              <div className="absolute top-0 inset-x-0 h-[2px] bg-[var(--accent-soft)] overflow-hidden z-10">
                <ShimmerSkeleton width="100%" height={2} radius={0} />
              </div>
            )}

            {/* 一级工具栏：存储切换（多存储时展示） + 一体化面包屑路径栏 + 返回/新建/刷新 */}
            <div className="px-3 py-2.5 border-b border-[var(--mp-hairline)] flex flex-wrap items-center gap-2 bg-[var(--bg-surface)]/45">
              {pickerStorageSelectOptions.length > 1 && (
                <div className="w-[164px] shrink-0">
                  <Select
                    size="sm"
                    value={activeStorage}
                    onValueChange={handleSwitchStorage}
                    options={pickerStorageSelectOptions}
                  />
                </div>
              )}

              {/* 面包屑路径条 */}
              <div
                ref={breadcrumbScrollRef}
                className="flex-1 min-w-[180px] h-8 px-2.5 rounded-lg bg-[var(--surface-recessed)] border border-[var(--border-subtle)] flex items-center text-xs overflow-x-auto mp-no-scrollbar"
              >
                <Breadcrumb
                  aria-label="目录路径导航"
                  separator="chevron"
                  maxItems={4}
                  className={cn('w-full min-w-0 text-xs', breadcrumbs.length > 0 && 'mp-privacy')}
                  items={[
                    {
                      label: hasRestrictedRoots ? '已授权目录根' : activeStorageLabel,
                      icon: <Home className="h-3 w-3 text-[var(--accent-text)]" />,
                      onClick: () => navigateInto('/', undefined, { restoreSavedScroll: true }),
                    },
                    ...breadcrumbs.map(crumb => ({
                      label: crumb.label,
                      onClick: () => navigateInto(crumb.path, undefined, { restoreSavedScroll: true }),
                    })),
                  ]}
                />
              </div>

              <div className="flex items-center gap-1 shrink-0">
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  className="h-8 w-8"
                  title="返回上一级"
                  aria-label="返回上一级"
                  disabled={isUnsupportedLegacyStorage || currentPath === '/'}
                  onClick={() => navigateInto(parentDirOf(currentPath, normalizedRestrictedRoots), undefined, { restoreSavedScroll: true })}
                >
                  <ArrowUp className="h-3.5 w-3.5" />
                </Button>
                {!readOnly && (
                  <Button
                    type="button"
                    size="icon"
                    variant={creatingDir ? 'tonal' : 'ghost'}
                    className="h-8 w-8"
                    title="新建文件夹"
                    aria-label="新建文件夹"
                    disabled={isUnsupportedLegacyStorage}
                    onClick={() => setCreatingDir(prev => !prev)}
                  >
                    <FolderPlus className="h-3.5 w-3.5" />
                  </Button>
                )}
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  className="h-8 w-8"
                  title="刷新目录"
                  aria-label="刷新目录"
                  disabled={isUnsupportedLegacyStorage}
                  onClick={() => void listQ.refetch()}
                >
                  {listQ.isFetching ? <Spinner size={14} /> : <RefreshCw className="h-3.5 w-3.5" />}
                </Button>
              </div>
            </div>

            {/* 归属当前存储的系统快捷目录条（单行横滑防多行杂乱堆叠，无匹配自动隐藏） */}
            {matchedPresets.length > 0 && (
              <div className="px-3 py-1.5 border-b border-[var(--mp-hairline)] flex items-center gap-1.5 overflow-x-auto mp-no-scrollbar bg-[var(--bg-surface)]/25">
                <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">常用目录：</span>
                {matchedPresets.slice(0, 6).map(preset => (
                  <button
                    key={`${preset.storage || ''}-${preset.value}`}
                    type="button"
                    onClick={() => navigateInto(preset.value)}
                    className={cn(
                      'mp-touch-target px-2 py-0.5 rounded-md mp-text-ui transition-colors cursor-pointer whitespace-nowrap shrink-0 max-w-[200px] truncate mp-privacy',
                      selectedPath === normalizeBrowsePath(preset.value)
                        ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                        : 'bg-[var(--bg-surface)] text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                    )}
                    title={privacyMode ? undefined : preset.label}
                  >
                    {formatPresetChipLabel(preset)}
                  </button>
                ))}
              </div>
            )}

            {/* 二级筛选条 + 新建目录行 */}
            <div className="px-3 py-2 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2">
              <div className="relative flex-1 max-w-[260px]">
                <Search className="h-3.5 w-3.5 text-[var(--fg-muted)] absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none" />
                <Input
                  value={search}
                  onChange={e => setSearch(e.target.value)}
                  placeholder="筛选当前目录子文件夹..."
                  className="pl-8 h-7.5 text-xs"
                />
              </div>
              <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums shrink-0">
                {dirs.length} 个文件夹{fileCount > 0 ? ` · ${fileCount} 个文件` : ''}
              </span>
            </div>

            {!readOnly && creatingDir && (
              <form
                className="px-3 py-2 border-b border-[var(--mp-hairline)] flex items-center gap-2 bg-[var(--bg-surface)]/55"
                onSubmit={e => {
                  e.preventDefault()
                  const trimmed = newDirName.trim()
                  if (!trimmed) {
                    toast.error('请输入文件夹名称')
                    return
                  }
                  mkdirMut.mutate({ name: trimmed, storage: activeStorage, path: currentPath })
                }}
              >
                <FolderPlus className="h-3.5 w-3.5 text-[var(--accent-text)] shrink-0" />
                <Input
                  autoFocus
                  value={newDirName}
                  onChange={e => setNewDirName(e.target.value)}
                  placeholder={privacyMode ? '在当前目录下新建文件夹...' : `在 ${currentPath} 下新建文件夹...`}
                  className="h-7 text-xs flex-1 mp-privacy"
                />
                <Button type="submit" size="xs" variant="primary" loading={mkdirMut.isPending}>
                  创建
                </Button>
                <Button
                  type="button"
                  size="xs"
                  variant="ghost"
                  className="mp-touch-target"
                  title="取消"
                  aria-label="取消新建文件夹"
                  onClick={() => {
                    setCreatingDir(false)
                    setNewDirName('')
                  }}
                >
                  <X className="h-3 w-3" />
                </Button>
              </form>
            )}

            {/* 目录列表主体（keepPreviousData 保证点击进出目录 0 闪烁，虚拟滚动仅挂载可见行+缓冲行） */}
            <ScrollArea
              maxHeight={PICKER_FALLBACK_VIEWPORT_HEIGHT}
              viewportRef={listViewportRef}
              className="min-h-[250px] p-1.5"
            >
              {isUnsupportedLegacyStorage ? (
                <EmptyState
                  icon={<AlertTriangle className="h-7 w-7 text-[var(--status-warn)]" />}
                  title="该存储暂不支持目录浏览（迁移遗留）"
                  description={`MoviePilot-Neo-Go 当前仅原生支持本地存储（local）、115 网盘（u115）、中国移动云盘（u139）、光鸭云盘（guangya）与 Google Drive（gdrive），无法浏览「${STORAGE_TYPE_META[activeStorage]?.label || activeStorage}」。请切换至受支持存储。`}
                  action={
                    <Button
                      size="xs"
                      variant="primary"
                      onClick={() => handleSwitchStorage(selectableStorages[0]?.value || 'local')}
                    >
                      切换到{selectableStorages[0]?.label || '本地存储'}
                    </Button>
                  }
                />
              ) : listQ.isLoading && !listQ.data ? (
                <div className="p-2 space-y-1.5">
                  {Array.from({ length: 6 }).map((_, idx) => (
                    <Skeleton key={idx} className="h-8 w-full rounded-md" />
                  ))}
                </div>
              ) : listQ.isError && !listQ.isPlaceholderData ? (
                <EmptyState
                  icon={<Cloud className="h-7 w-7 text-[var(--status-err)]" />}
                  title="读取目录失败"
                  description={listQ.error instanceof Error ? listQ.error.message : '无法加载目录列表'}
                  action={
                    <Button size="xs" variant="secondary" onClick={() => void listQ.refetch()}>
                      <RefreshCw className="h-3 w-3" /> 重试
                    </Button>
                  }
                />
              ) : dirs.length === 0 ? (
                <div className="h-[235px] flex flex-col items-center justify-center text-center px-4 gap-2">
                  <SideFolder className="w-[116px] shrink-0" label="空文件夹" />
                  <div className="text-xs font-medium text-[var(--fg-secondary)]">
                    {search.trim()
                      ? '无匹配子文件夹'
                      : hasRestrictedRoots && currentPath === '/'
                        ? '暂无已授权可浏览目录'
                        : '当前目录下无子文件夹'}
                  </div>
                  <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                    {fileCount > 0
                      ? `含 ${fileCount} 个文件`
                      : hasRestrictedRoots && currentPath === '/'
                        ? '请先在系统设置中配置目录或已启用下载器保存目录'
                        : readOnly
                          ? '可直接选择当前目录'
                          : '可直接选择当前目录，或点击上方新建文件夹'}
                  </div>
                </div>
              ) : (
                <div
                  ref={listContainerRef}
                  role="list"
                  aria-label="子文件夹列表"
                  onBlur={e => {
                    if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
                      setFocusedIndex(null)
                    }
                  }}
                  style={{ height: `${totalListHeight}px`, width: '100%', position: 'relative' }}
                  className={cn('transition-opacity duration-150', listQ.isPlaceholderData && 'opacity-65')}
                >
                  {virtualRows.map(vRow => {
                    const dir = dirs[vRow.index]
                    if (!dir) return null
                    return (
                      <div
                        key={vRow.key}
                        data-index={vRow.index}
                        style={{
                          position: 'absolute',
                          top: 0,
                          left: 0,
                          width: '100%',
                          height: `${PICKER_ROW_HEIGHT}px`,
                          transform: `translateY(${vRow.start}px)`,
                        }}
                      >
                        <StoragePathPickerRow
                          index={vRow.index}
                          totalCount={dirs.length}
                          name={dir.name}
                          normPath={dir.normPath}
                          fileId={dir.fileId}
                          isSelected={selectedPath === dir.normPath}
                          privacyMode={privacyMode}
                          onSelect={handleSelectRow}
                          onEnter={handleEnterRow}
                          onFocusIndex={handleFocusIndex}
                          onKeyDown={handleRowKeyDown}
                        />
                      </div>
                    )
                  })}
                </div>
              )}
            </ScrollArea>

            {/* 壳底一体化已选路径栏 */}
            <div className="px-3 py-2 border-t border-[var(--mp-hairline)] bg-[var(--bg-surface)]/45 flex items-center justify-between gap-2 text-xs">
              <div className="flex items-center gap-2 min-w-0">
                {activeStorage === 'u115' || activeStorage === 'u139' || activeStorage === 'guangya' || activeStorage === 'gdrive' ? (
                  <Cloud className="h-3.5 w-3.5 text-[var(--accent-text)] shrink-0" />
                ) : (
                  <HardDrive className="h-3.5 w-3.5 text-[var(--accent-text)] shrink-0" />
                )}
                <span className="text-[var(--fg-muted)] shrink-0">目标路径：</span>
                <span
                  className="font-mono text-[var(--fg-primary)] truncate mp-privacy"
                  title={privacyMode ? undefined : selectedPath}
                >
                  {selectedPath}
                </span>
              </div>
              {listQ.isFetching && !listQ.isLoading && (
                <Spinner size={14} className="text-[var(--fg-muted)] shrink-0" />
              )}
            </div>
          </div>
        </DialogBody>

        <DialogFooter className="flex items-center justify-between sm:justify-between">
          <div>
            {allowClear && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() => {
                  onSelect({ storage: '', path: '', fileid: '' })
                  onOpenChange(false)
                }}
              >
                <Sparkles className="h-3.5 w-3.5" />
                留空（自动匹配）
              </Button>
            )}
          </div>
          <div className="flex items-center gap-2">
            <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button
              type="button"
              variant="primary"
              size="sm"
              loading={confirming}
              disabled={
                confirming ||
                isUnsupportedLegacyStorage ||
                (listQ.isLoading && !listQ.data) ||
                (disallowRoot && selectedPath === '/') ||
                (normalizedRestrictedRoots !== undefined &&
                  !isPathWithinRestrictedRoots(selectedPath, normalizedRestrictedRoots))
              }
              title={
                isUnsupportedLegacyStorage
                  ? '该存储类型暂不支持，请先切换为受支持存储'
                  : listQ.isLoading && !listQ.data
                    ? '正在加载目标存储目录列表，请稍候'
                    : disallowRoot && selectedPath === '/'
                      ? '不支持选择根目录 /，请选择或进入子目录'
                      : normalizedRestrictedRoots !== undefined &&
                          !isPathWithinRestrictedRoots(selectedPath, normalizedRestrictedRoots)
                        ? '仅允许选择宿主已授权白名单根目录或其子目录'
                        : undefined
              }
              onClick={() => {
                if (
                  confirming ||
                  isUnsupportedLegacyStorage ||
                  (listQ.isLoading && !listQ.data) ||
                  (disallowRoot && selectedPath === '/') ||
                  (normalizedRestrictedRoots !== undefined &&
                    !isPathWithinRestrictedRoots(selectedPath, normalizedRestrictedRoots))
                ) {
                  return
                }
                const res = onSelect({
                  storage: activeStorage,
                  path: selectedPath,
                  fileid: selectedFileId || undefined,
                })
                if (res && typeof (res as Promise<boolean | void>).then === 'function') {
                  setConfirming(true)
                  void (res as Promise<boolean | void>)
                    .then(resolved => {
                      if (resolved !== false) {
                        onOpenChange(false)
                      }
                    })
                    .finally(() => {
                      setConfirming(false)
                    })
                  return
                }
                if (res !== false) {
                  onOpenChange(false)
                }
              }}
            >
              <Check className="h-3.5 w-3.5" />
              选择此目录
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
