import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useVirtualizer } from '@tanstack/react-virtual'
import {
  CloudUpload,
  HardDrive,
  Zap,
} from 'lucide-react'
import { ConfirmDialog, cn, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import {
  createFallbackObserveElementRect,
  createFocusPreservingRangeExtractor,
  safeElementScrollToFn,
} from '@/lib/virtualViewport'
import { useUIStore } from '@/stores/uiStore'
import {
  formatDurationShort,
  formatSpeed,
  getStageBadgeMeta,
  preserveTransferQueueItemRefs,
  type ActiveTransferQueueItem,
} from './transferQueueUtils'
import { TransferQueueRow } from './TransferQueueRow'

export {
  formatDurationShort,
  formatSpeed,
  getStageBadgeMeta,
  preserveTransferQueueItemRefs,
  TransferQueueRow,
  type ActiveTransferQueueItem,
}

const QUEUE_ROW_ESTIMATE_REGULAR = 92
const QUEUE_ROW_ESTIMATE_COMPACT = 84
const QUEUE_DEFAULT_MAX_HEIGHT = 420
const QUEUE_COMPACT_MAX_HEIGHT = 340
const QUEUE_OVERSCAN = 5

interface LockedCancelTarget {
  key: string
  fallbackLabel: string
}

export interface UseTransferQueueOptions {
  /** 队列为空时的保活轮询间隔（ms），传 `false` 表示空队列不自动轮询（由业务写操作/进入历史页触发刷新） */
  idlePollInterval?: number | false
}

/** 共享实时整理/上传队列轮询 Hook：有任务时 1.5s 高频刷新，空队列按需低频保活或静默，任一活跃任务消失时自动刷新整理历史 */
export function useTransferQueue(enabled = true, options?: UseTransferQueueOptions) {
  const queryClient = useQueryClient()
  const prevKeysRef = useRef<Set<string>>(new Set())
  const idlePollInterval = options?.idlePollInterval === undefined ? 5000 : options.idlePollInterval

  const q = useQuery({
    queryKey: ['transfer', 'queue'],
    queryFn: async () => {
      const res = await api.get<ActiveTransferQueueItem[] | { data?: ActiveTransferQueueItem[] }>('transfer/queue')
      if (Array.isArray(res)) return res
      return Array.isArray(res?.data) ? res.data : []
    },
    enabled,
    structuralSharing: preserveTransferQueueItemRefs,
    refetchIntervalInBackground: false,
    refetchInterval: query => {
      const list = query.state.data
      if (Array.isArray(list) && list.length > 0) return 1500
      return idlePollInterval
    },
  })

  useEffect(() => {
    if (!q.data) return
    const nextKeys = new Set(q.data.map(item => item.key))
    let hasDisappeared = false
    for (const prevKey of prevKeysRef.current) {
      if (!nextKeys.has(prevKey)) {
        hasDisappeared = true
        break
      }
    }
    if (hasDisappeared) {
      void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
    }
    prevKeysRef.current = nextKeys
  }, [q.data, queryClient])

  return q
}

/** 共享活跃整理队列单项操作 Hook（供表格内嵌活跃行与队列弹窗复用） */
export function useTransferQueueActions() {
  const queryClient = useQueryClient()
  const [busyKey, setBusyKey] = useState<string | null>(null)

  const forceUploadMut = useMutation({
    mutationFn: (key: string) =>
      api.post<{ success?: boolean; message?: string }>('transfer/queue/force-upload', { key }),
    onMutate: key => setBusyKey(key),
    onSuccess: res => {
      if (res?.success === false) {
        toast.error(res.message || '触发立即上传失败')
      } else {
        toast.info(res?.message || '已触发立即上传至云盘')
        void queryClient.invalidateQueries({ queryKey: ['transfer', 'queue'] })
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '触发立即上传失败'),
    onSettled: () => setBusyKey(null),
  })

  const cancelMut = useMutation({
    mutationFn: (key: string) =>
      api.post<{ success?: boolean; message?: string }>('transfer/queue/cancel', { key }),
    onMutate: key => setBusyKey(key),
    onSuccess: res => {
      if (res?.success === false) {
        toast.error(res.message || '取消任务失败')
      } else {
        toast.warning(res?.message || '已取消上传任务')
        void queryClient.invalidateQueries({ queryKey: ['transfer', 'queue'] })
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '取消任务失败'),
    onSettled: () => setBusyKey(null),
  })

  return { busyKey, forceUploadMut, cancelMut }
}

export function TransferQueueList({
  items,
  compact = false,
  maxHeight,
  onRequestCancel,
}: {
  items: ActiveTransferQueueItem[]
  compact?: boolean
  /** 列表可视最大高度（px）；短队列自适应高度，超限时启用内部虚拟滚动 */
  maxHeight?: number
  onRequestCancel?: (item: ActiveTransferQueueItem) => void
}) {
  const privacyMode = useUIStore(s => s.privacyMode)
  const { busyKey, forceUploadMut, cancelMut } = useTransferQueueActions()
  const [internalCancelTarget, setInternalCancelTarget] = useState<LockedCancelTarget | null>(null)
  const [focusedKey, setFocusedKey] = useState<string | null>(null)
  const scrollRef = useRef<HTMLDivElement | null>(null)

  const resolvedMaxHeight = maxHeight ?? (compact ? QUEUE_COMPACT_MAX_HEIGHT : QUEUE_DEFAULT_MAX_HEIGHT)
  const rowEstimate = compact ? QUEUE_ROW_ESTIMATE_COMPACT : QUEUE_ROW_ESTIMATE_REGULAR

  // 稳定回调引用，避免单行进度更新或 mutation 状态变化击穿其余可见行的 React.memo
  const forceUploadMutateRef = useRef(forceUploadMut.mutate)
  forceUploadMutateRef.current = forceUploadMut.mutate
  const onRequestCancelRef = useRef(onRequestCancel)
  onRequestCancelRef.current = onRequestCancel

  const handleForceUpload = useCallback((key: string) => {
    forceUploadMutateRef.current(key)
  }, [])

  const handleRequestCancel = useCallback((item: ActiveTransferQueueItem) => {
    if (onRequestCancelRef.current) {
      onRequestCancelRef.current(item)
    } else {
      setInternalCancelTarget({
        key: item.key,
        fallbackLabel: item.title || item.dest || item.key,
      })
    }
  }, [])

  const handleFocusKey = useCallback((key: string) => {
    setFocusedKey(prev => (prev === key ? prev : key))
  }, [])

  const observeViewportRect = useMemo(
    () => createFallbackObserveElementRect(resolvedMaxHeight),
    [resolvedMaxHeight],
  )

  const focusedIndex = useMemo(() => {
    if (!focusedKey) return null
    const idx = items.findIndex(it => it.key === focusedKey)
    return idx >= 0 ? idx : null
  }, [focusedKey, items])

  const rangeExtractor = useMemo(
    () => createFocusPreservingRangeExtractor(focusedIndex, items.length),
    [focusedIndex, items.length],
  )

  const getItemKey = useCallback(
    (index: number) => items[index]?.key ?? index,
    [items],
  )

  const measureRowElement = useCallback(
    (element: Element, entry: ResizeObserverEntry | undefined) => {
      if (entry?.borderBoxSize?.[0]?.blockSize && entry.borderBoxSize[0].blockSize > 0) {
        return Math.ceil(entry.borderBoxSize[0].blockSize)
      }
      const rectHeight = element.getBoundingClientRect().height
      if (rectHeight > 0) return Math.ceil(rectHeight)
      const offsetHeight = (element as HTMLElement).offsetHeight
      if (offsetHeight > 0) return offsetHeight
      return rowEstimate
    },
    [rowEstimate],
  )

  const rowVirtualizer = useVirtualizer({
    count: items.length,
    getScrollElement: () => scrollRef.current,
    getItemKey,
    estimateSize: () => rowEstimate,
    measureElement: measureRowElement,
    overscan: QUEUE_OVERSCAN,
    initialRect: { width: 0, height: resolvedMaxHeight },
    observeElementRect: observeViewportRect,
    scrollToFn: safeElementScrollToFn,
    rangeExtractor,
    useFlushSync: false,
  })

  const virtualRows = rowVirtualizer.getVirtualItems()
  const totalHeight = rowVirtualizer.getTotalSize()

  // 取消确认展示优先匹配当前最新任务标题，同时严格锁定原任务 key 不随下标漂移
  const internalCancelLabel = useMemo(() => {
    if (!internalCancelTarget) return ''
    const live = items.find(it => it.key === internalCancelTarget.key)
    return live?.title || live?.dest || internalCancelTarget.fallbackLabel || internalCancelTarget.key
  }, [internalCancelTarget, items])

  return (
    <>
      <div
        ref={scrollRef}
        data-testid="transfer-queue-scroll-viewport"
        style={{ maxHeight: resolvedMaxHeight }}
        onBlur={e => {
          if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
            setFocusedKey(null)
          }
        }}
        className={cn('overflow-y-auto overscroll-contain', compact ? 'text-xs' : 'text-[13px]')}
      >
        <div style={{ height: `${totalHeight}px`, width: '100%', position: 'relative' }}>
          {virtualRows.map(vRow => {
            const item = items[vRow.index]
            if (!item) return null
            return (
              <div
                key={vRow.key}
                data-index={vRow.index}
                ref={rowVirtualizer.measureElement}
                style={{
                  position: 'absolute',
                  top: 0,
                  left: 0,
                  width: '100%',
                  transform: `translateY(${vRow.start}px)`,
                }}
              >
                <TransferQueueRow
                  item={item}
                  compact={compact}
                  privacyMode={privacyMode}
                  isBusy={busyKey === item.key}
                  isLast={vRow.index === items.length - 1}
                  onForceUpload={handleForceUpload}
                  onRequestCancel={handleRequestCancel}
                  onFocusKey={handleFocusKey}
                />
              </div>
            )
          })}
        </div>
      </div>

      {!onRequestCancel && (
        <ConfirmDialog
          open={Boolean(internalCancelTarget)}
          onOpenChange={open => {
            if (!open && !cancelMut.isPending) setInternalCancelTarget(null)
          }}
          title="取消云盘上传任务？"
          description={
            internalCancelTarget ? (
              <span>
                将中止「<span className="mp-privacy font-medium text-[var(--fg-primary)]">{internalCancelLabel}</span>」的上传任务，已上传分片会保留以便后续续传。
              </span>
            ) : undefined
          }
          confirmText="取消上传"
          tone="danger"
          loading={cancelMut.isPending}
          onConfirm={() => {
            if (!internalCancelTarget) return
            cancelMut.mutate(internalCancelTarget.key, {
              onSettled: () => setInternalCancelTarget(null),
            })
          }}
        />
      )}
    </>
  )
}

/** 顶栏全局轻量上传进度胶囊：仅在有活跃上传或延迟秒传任务时自动显现 */
export function TransferQueueNavbarIndicator({
  items: externalItems,
}: {
  items?: ActiveTransferQueueItem[]
} = {}) {
  const selfQueueQ = useTransferQueue(externalItems === undefined, { idlePollInterval: false })
  const items = externalItems ?? selfQueueQ.data ?? []
  const { cancelMut } = useTransferQueueActions()
  const [open, setOpen] = useState(false)
  const [cancelTarget, setCancelTarget] = useState<LockedCancelTarget | null>(null)
  const boxRef = useRef<HTMLDivElement>(null)

  const handleRequestCancel = useCallback((item: ActiveTransferQueueItem) => {
    setCancelTarget({
      key: item.key,
      fallbackLabel: item.title || item.dest || item.key,
    })
  }, [])

  useEffect(() => {
    if (!open) return
    const onDown = (e: MouseEvent) => {
      if (cancelTarget) return
      if (boxRef.current && !boxRef.current.contains(e.target as Node)) {
        setOpen(false)
      }
    }
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !cancelTarget) {
        setOpen(false)
      }
    }
    document.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('mousedown', onDown)
      document.removeEventListener('keydown', onKeyDown)
    }
  }, [open, cancelTarget])

  const cancelTargetLabel = useMemo(() => {
    if (!cancelTarget) return ''
    const live = items.find(it => it.key === cancelTarget.key)
    return live?.title || live?.dest || cancelTarget.fallbackLabel || cancelTarget.key
  }, [cancelTarget, items])

  if (items.length === 0 && !cancelTarget) return null

  const activeTransferItem = items.find(
    it =>
      it.state === 'uploading' ||
      it.state === 'completing' ||
      it.state === 'moving' ||
      it.state === 'copying',
  )
  const isLocalActive = activeTransferItem?.state === 'moving' || activeTransferItem?.state === 'copying'
  const waitingCount = items.filter(it => it.state === 'waiting_rapid').length
  const totalSpeed = items.reduce((acc, it) => acc + (it.speed_bps || 0), 0)

  return (
    <div ref={boxRef} className="relative">
      {items.length > 0 && (
        <button
          type="button"
          onClick={() => setOpen(v => !v)}
          data-testid="navbar-transfer-progress"
          title="查看整理与上传队列进度"
          aria-label="查看整理与上传队列进度"
          aria-expanded={open}
          aria-haspopup="dialog"
          className={cn(
            'h-[32px] px-2.5 rounded-[8px] inline-flex items-center gap-1.5 text-xs tabular-nums transition-colors cursor-pointer border focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]',
            activeTransferItem
              ? 'bg-[var(--accent-soft)] border-[var(--accent-primary)]/35 text-[var(--accent-text)] font-medium'
              : 'bg-[var(--status-warn-soft)] border-[var(--status-warn)]/30 text-[var(--status-warn)] font-medium',
          )}
        >
          {activeTransferItem ? (
            <>
              {isLocalActive ? (
                <HardDrive className="h-3.5 w-3.5 shrink-0" />
              ) : (
                <CloudUpload className="h-3.5 w-3.5 shrink-0" />
              )}
              <span>
                {(activeTransferItem.progress || 0) > 0
                  ? `${Math.round(activeTransferItem.progress || 0)}%`
                  : activeTransferItem.stage_label || '整理中'}
              </span>
              {totalSpeed > 0 && <span className="hidden md:inline mp-text-ui">{formatSpeed(totalSpeed)}</span>}
            </>
          ) : (
            <>
              <Zap className="h-3.5 w-3.5 shrink-0" />
              <span className="font-sans tabular-nums">
                {waitingCount > 0 ? `等待秒传 (${waitingCount})` : `整理中 (${items.length})`}
              </span>
            </>
          )}
        </button>
      )}

      {open && items.length > 0 && (
        <div
          role="dialog"
          aria-label="云盘上传与整理队列"
          className="absolute right-0 top-[calc(100%+6px)] z-[var(--z-dropdown)] w-[min(420px,calc(100vw-24px))] rounded-xl bg-[var(--bg-elevated)] border border-[var(--border-subtle)] [box-shadow:var(--menu-shadow)] overflow-hidden"
        >
          <div className="px-3.5 py-2.5 border-b border-[var(--border-hairline)] flex items-center justify-between gap-2">
            <div className="flex items-center gap-1.5 text-xs font-semibold text-[var(--fg-primary)] tabular-nums">
              <CloudUpload className="h-3.5 w-3.5 text-[var(--accent-text)]" />
              <span>云盘上传与整理队列（{items.length}）</span>
            </div>
            <Link
              to="/history"
              onClick={() => setOpen(false)}
              className="mp-text-ui text-[var(--accent-text)] hover:underline"
            >
              前往整理记录
            </Link>
          </div>
          <TransferQueueList
            items={items}
            compact
            maxHeight={QUEUE_COMPACT_MAX_HEIGHT}
            onRequestCancel={handleRequestCancel}
          />
        </div>
      )}

      <ConfirmDialog
        open={Boolean(cancelTarget)}
        onOpenChange={nextOpen => {
          if (!nextOpen && !cancelMut.isPending) setCancelTarget(null)
        }}
        title="取消云盘上传任务？"
        description={
          cancelTarget ? (
            <span>
              将中止「<span className="mp-privacy font-medium text-[var(--fg-primary)]">{cancelTargetLabel}</span>」的上传任务，已上传分片会保留以便后续续传。
            </span>
          ) : undefined
        }
        confirmText="取消上传"
        tone="danger"
        loading={cancelMut.isPending}
        onConfirm={() => {
          if (!cancelTarget) return
          cancelMut.mutate(cancelTarget.key, {
            onSettled: () => setCancelTarget(null),
          })
        }}
      />
    </div>
  )
}
