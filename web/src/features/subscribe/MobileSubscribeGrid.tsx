import React, { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { useWindowVirtualizer, type Virtualizer } from '@tanstack/react-virtual'
import type { SubscribeCalendarItem, SubscribeItem } from '@/lib/api/types'
import { SubscribeCard } from './SubscribeCard'

export const MOBILE_GRID_COLUMNS = 2
export const MOBILE_GRID_ROW_GAP = 8
export const MOBILE_GRID_OVERSCAN_ROWS = 5

export interface MobileSubscribeGridProps {
  items: SubscribeItem[]
  calendarBySubId: Map<number, SubscribeCalendarItem>
  batchMode: boolean
  selectedIdSet: ReadonlySet<number>
  sortMode: boolean
  dragOverSubId: number | null
  submittingSearchIds: Record<number, number>
  filterResetKey: string
  onMoveUp: (id: number) => void
  onMoveDown: (id: number) => void
  onSelectToggle: (id: number) => void
  onOpenDecision: (sub: SubscribeItem) => void
  onEdit: (sub: SubscribeItem) => void
  onForceSearch: (sub: SubscribeItem) => void
  onForceReSearch: (sub: SubscribeItem) => void
  onViewFiles: (sub: SubscribeItem) => void
  onManageVersions: (sub: SubscribeItem) => void
  onAddVersion: (sub: SubscribeItem) => void
  onToggleState: (sub: SubscribeItem) => void
  onDelete: (sub: SubscribeItem) => void
  onRecomputeProgress: (sub: SubscribeItem) => void
  onClearProgress: (sub: SubscribeItem) => void
  onOpenMediaDetail: (route: string) => void
  onOpenLogs: (traceId: string) => void
  onDragStart: (e: React.DragEvent, id: number) => void
  onDragOver: (e: React.DragEvent, id: number) => void
  onDrop: (e: React.DragEvent, id: number) => void
  onDragEnd: () => void
}

function getEffectiveCardSearchStatus(
  sub: SubscribeItem,
  submittingSearchIds: Record<number, number>,
): 'queued' | 'running' | '' {
  if (sub.search_status === 'running' || sub.search_status === 'queued') {
    return sub.search_status
  }
  if ((submittingSearchIds[sub.id] || 0) > 0) {
    return 'queued'
  }
  return ''
}

function computeDocumentOffsetTop(el: HTMLElement): number {
  let top = 0
  let cur: HTMLElement | null = el
  while (cur) {
    top += cur.offsetTop
    cur = cur.offsetParent as HTMLElement | null
  }
  if (top > 0) return Math.round(top)
  const rectTop = el.getBoundingClientRect?.().top ?? 0
  const scrollY = typeof window !== 'undefined' ? window.scrollY || 0 : 0
  return Math.max(0, Math.round(rectTop + scrollY))
}

function estimateMobileRowHeight(containerWidth: number): number {
  const effectiveWidth =
    containerWidth > 0
      ? containerWidth
      : typeof window !== 'undefined' && window.innerWidth > 0
        ? Math.max(240, window.innerWidth - 32)
        : 358
  const colWidth = Math.max(120, (effectiveWidth - MOBILE_GRID_ROW_GAP) / MOBILE_GRID_COLUMNS)
  // 16:9 剧照高度 + 紧凑底栏（单行约 44px / 含动态行约 66px，折中估算 56px）+ 3px 底部进度条
  return Math.round((colWidth * 9) / 16 + 59)
}

/**
 * 移动端双列订阅卡片按行虚拟滚动网格：
 * - 复用 `@tanstack/react-virtual` 的 `useWindowVirtualizer`，贴合 AppShell 的 window 级页面滚动；
 * - 每行保留 `grid grid-cols-2 gap-2 items-stretch` 双列等高布局，行间距与原生 `gap-2` 一致；
 * - 首屏仅挂载可见行 + 上下缓冲行（通常 20~24 张卡片），列表从 500 增至 1,000 条时挂载量保持恒定；
 * - 仅在筛选/分类/排序条件变化时自动回滚至网格顶部，编辑弹窗关闭或局部状态更新时完整保留滚动位置。
 */
export function MobileSubscribeGrid({
  items,
  calendarBySubId,
  batchMode,
  selectedIdSet,
  sortMode,
  dragOverSubId,
  submittingSearchIds,
  filterResetKey,
  onMoveUp,
  onMoveDown,
  onSelectToggle,
  onOpenDecision,
  onEdit,
  onForceSearch,
  onForceReSearch,
  onViewFiles,
  onManageVersions,
  onAddVersion,
  onToggleState,
  onDelete,
  onRecomputeProgress,
  onClearProgress,
  onOpenMediaDetail,
  onOpenLogs,
  onDragStart,
  onDragOver,
  onDrop,
  onDragEnd,
}: MobileSubscribeGridProps) {
  const containerRef = useRef<HTMLDivElement | null>(null)
  const [scrollMargin, setScrollMargin] = useState(0)
  const [containerWidth, setContainerWidth] = useState(0)
  const scrollMarginRef = useRef(0)
  scrollMarginRef.current = scrollMargin

  const syncLayoutMetrics = useCallback(() => {
    const el = containerRef.current
    if (!el) return
    const nextMargin = computeDocumentOffsetTop(el)
    const nextWidth = el.clientWidth || Math.round(el.getBoundingClientRect?.().width || 0)
    setScrollMargin(prev => (prev === nextMargin ? prev : nextMargin))
    setContainerWidth(prev => (prev === nextWidth ? prev : nextWidth))
  }, [])

  // 挂载以及上方控制条（批量栏/排序栏/筛选条件）变更时同步网格顶部偏移与列宽
  useLayoutEffect(() => {
    syncLayoutMetrics()
  }, [syncLayoutMetrics, batchMode, sortMode, filterResetKey, items.length])

  useEffect(() => {
    if (typeof window === 'undefined') return
    window.addEventListener('resize', syncLayoutMetrics, { passive: true })

    let ro: ResizeObserver | null = null
    if (typeof ResizeObserver === 'function' && containerRef.current) {
      ro = new ResizeObserver(syncLayoutMetrics)
      ro.observe(containerRef.current)
      if (containerRef.current.parentElement) {
        ro.observe(containerRef.current.parentElement)
      }
    }

    return () => {
      window.removeEventListener('resize', syncLayoutMetrics)
      ro?.disconnect()
    }
  }, [syncLayoutMetrics])

  // 仅当筛选/搜索/分类/排序条件主动切换且已向下滚动时回到列表顶部；编辑返回与局部状态更新不干扰滚动位置
  const prevFilterResetKeyRef = useRef(filterResetKey)
  useEffect(() => {
    if (prevFilterResetKeyRef.current === filterResetKey) return
    prevFilterResetKeyRef.current = filterResetKey
    if (typeof window === 'undefined') return
    const targetTop = scrollMarginRef.current
    if ((window.scrollY || 0) > targetTop) {
      try {
        window.scrollTo?.({ top: targetTop, behavior: 'auto' })
      } catch {
        // 忽略未实现 scrollTo 的无头测试环境
      }
    }
  }, [filterResetKey])

  const rowCount = Math.ceil(items.length / MOBILE_GRID_COLUMNS)
  const estimatedRowHeight = estimateMobileRowHeight(containerWidth)

  const getRowKey = useCallback(
    (rowIndex: number) => {
      const left = items[rowIndex * MOBILE_GRID_COLUMNS]
      const right = items[rowIndex * MOBILE_GRID_COLUMNS + 1]
      if (!left) return rowIndex
      return right ? `${left.id}-${right.id}` : `${left.id}`
    },
    [items],
  )

  const measureRowElement = useCallback(
    (element: Element, entry: ResizeObserverEntry | undefined, instance: Virtualizer<Window, Element>) => {
      const borderBoxHeight = entry?.borderBoxSize?.[0]?.blockSize
      const rawHeight =
        typeof borderBoxHeight === 'number' && borderBoxHeight > 0
          ? borderBoxHeight
          : element.getBoundingClientRect?.().height || (element as HTMLElement).offsetHeight || 0
      if (rawHeight > 0) {
        return Math.round(rawHeight)
      }
      const index = instance.indexFromElement(element)
      return instance.options.estimateSize(index)
    },
    [],
  )

  const rowVirtualizer = useWindowVirtualizer({
    count: rowCount,
    estimateSize: () => estimatedRowHeight,
    getItemKey: getRowKey,
    measureElement: measureRowElement,
    overscan: MOBILE_GRID_OVERSCAN_ROWS,
    gap: MOBILE_GRID_ROW_GAP,
    scrollMargin,
    initialRect:
      typeof window !== 'undefined'
        ? { width: window.innerWidth || 390, height: window.innerHeight || 844 }
        : { width: 390, height: 844 },
  })

  // 容器宽度变化（如移动端横竖屏旋转）时失效历史行高缓存，避免未挂载行沿用旧宽度高度
  const prevMeasuredWidthRef = useRef(0)
  useEffect(() => {
    if (containerWidth <= 0) return
    if (prevMeasuredWidthRef.current > 0 && prevMeasuredWidthRef.current !== containerWidth) {
      rowVirtualizer.measure()
    }
    prevMeasuredWidthRef.current = containerWidth
  }, [containerWidth, rowVirtualizer])

  const virtualRows = rowVirtualizer.getVirtualItems()
  const totalSize = rowVirtualizer.getTotalSize()

  const renderMobileCard = (sub: SubscribeItem, idx: number) => (
    <SubscribeCard
      key={sub.id}
      subscribe={sub}
      calendarItem={calendarBySubId.get(sub.id)}
      batchMode={batchMode}
      selected={selectedIdSet.has(sub.id)}
      sortMode={sortMode}
      canMoveUp={idx > 0}
      canMoveDown={idx < items.length - 1}
      onMoveUp={onMoveUp}
      onMoveDown={onMoveDown}
      isDragOver={dragOverSubId === sub.id}
      isMobile
      searchStatus={getEffectiveCardSearchStatus(sub, submittingSearchIds)}
      onSelectToggle={onSelectToggle}
      onOpenDecision={onOpenDecision}
      onEdit={onEdit}
      onForceSearch={onForceSearch}
      onForceReSearch={onForceReSearch}
      onViewFiles={onViewFiles}
      onManageVersions={onManageVersions}
      onAddVersion={onAddVersion}
      onToggleState={onToggleState}
      onDelete={onDelete}
      onRecomputeProgress={onRecomputeProgress}
      onClearProgress={onClearProgress}
      onOpenMediaDetail={onOpenMediaDetail}
      onOpenLogs={onOpenLogs}
      onDragStart={onDragStart}
      onDragOver={onDragOver}
      onDrop={onDrop}
      onDragEnd={onDragEnd}
    />
  )

  return (
    <div
      ref={containerRef}
      data-testid="mobile-subscribe-grid"
      className="relative w-full"
      style={{ height: `${totalSize}px` }}
    >
      {virtualRows.map(vRow => {
        const leftIdx = vRow.index * MOBILE_GRID_COLUMNS
        const rightIdx = leftIdx + 1
        const leftSub = items[leftIdx]
        const rightSub = items[rightIdx]
        if (!leftSub) return null

        return (
          <div
            key={vRow.key}
            data-index={vRow.index}
            ref={rowVirtualizer.measureElement}
            className="grid grid-cols-2 gap-2 items-stretch"
            style={{
              position: 'absolute',
              top: 0,
              left: 0,
              width: '100%',
              transform: `translateY(${vRow.start - scrollMargin}px)`,
            }}
          >
            {renderMobileCard(leftSub, leftIdx)}
            {rightSub ? renderMobileCard(rightSub, rightIdx) : null}
          </div>
        )
      })}
    </div>
  )
}
