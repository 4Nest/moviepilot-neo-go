import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { AuiPopover, computePopoverCollisionPadding } from '@/design-system'
import { EMPTY_TORRENT_FILTER, type TorrentFilterDimension, type TorrentFilterForm } from './torrentFilter'
import { TorrentFilterBar, computeInlineDimensionCount } from './TorrentFilterBar'

const FULL_OPTIONS: TorrentFilterForm = {
  site: ['SiteA', 'SiteB'],
  resolution: ['2160p', '1080p'],
  freeState: ['Free', '50%'],
  edition: ['WEB-DL', 'REMUX'],
  season: ['S01', 'S01 E01'],
  subtitle: ['中字', '特效'],
  releaseGroup: ['GroupA', 'GroupB'],
  videoCode: ['HEVC', 'H264'],
}

const ALL_DIM_LABELS = ['站点', '分辨率', '促销', '质量', '季集', '字幕', '制作组', '视频编码']

interface MockResizeObserverController {
  emitWidth: (width: number) => void
  restore: () => void
}

function setupMockResizeObserver(initialWidth: number): MockResizeObserverController {
  const OriginalResizeObserver = globalThis.ResizeObserver
  const observed = new Map<Element, ResizeObserverCallback>()

  class MockResizeObserver implements ResizeObserver {
    private callback: ResizeObserverCallback
    constructor(cb: ResizeObserverCallback) {
      this.callback = cb
    }
    observe(target: Element) {
      observed.set(target, this.callback)
      Object.defineProperty(target, 'clientWidth', {
        configurable: true,
        value: initialWidth,
      })
    }
    unobserve(target: Element) {
      observed.delete(target)
    }
    disconnect() {
      observed.clear()
    }
  }

  globalThis.ResizeObserver = MockResizeObserver

  return {
    emitWidth: (width: number) => {
      act(() => {
        for (const [target, cb] of observed.entries()) {
          Object.defineProperty(target, 'clientWidth', {
            configurable: true,
            value: width,
          })
          cb(
            [
              {
                target,
                contentRect: { width, height: 28 } as DOMRectReadOnly,
              } as ResizeObserverEntry,
            ],
            {} as ResizeObserver,
          )
        }
      })
    },
    restore: () => {
      globalThis.ResizeObserver = OriginalResizeObserver
    },
  }
}

function renderFilterBar(overrides?: {
  filterForm?: TorrentFilterForm
  filterOptions?: TorrentFilterForm
  onToggleFilterValue?: (dim: TorrentFilterDimension, value: string) => void
  onClearAllFilters?: () => void
}) {
  const onSortFieldChange = vi.fn()
  const onSortOrderChange = vi.fn()
  const onToggleFilterValue = overrides?.onToggleFilterValue ?? vi.fn()
  const onSelectAllDimension = vi.fn()
  const onClearDimension = vi.fn()
  const onClearAllFilters = overrides?.onClearAllFilters ?? vi.fn()

  const view = render(
    <TorrentFilterBar
      totalCount={24}
      filterForm={overrides?.filterForm ?? EMPTY_TORRENT_FILTER}
      filterOptions={overrides?.filterOptions ?? FULL_OPTIONS}
      sortField="default"
      sortOrder="desc"
      onSortFieldChange={onSortFieldChange}
      onSortOrderChange={onSortOrderChange}
      onToggleFilterValue={onToggleFilterValue}
      onSelectAllDimension={onSelectAllDimension}
      onClearDimension={onClearDimension}
      onClearAllFilters={onClearAllFilters}
    />,
  )

  return {
    ...view,
    onSortFieldChange,
    onSortOrderChange,
    onToggleFilterValue,
    onSelectAllDimension,
    onClearDimension,
    onClearAllFilters,
  }
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('computeInlineDimensionCount 自适应宽度分配算法', () => {
  it('宽度充足时全量平铺，放不下时按「更多筛选」及激活徽标宽度精确收敛', () => {
    const dimWidths = [64, 76, 64, 64, 64, 64, 76, 88]
    const emptyCounts = [0, 0, 0, 0, 0, 0, 0, 0]

    // 1. 桌面宽屏（总需求 178 + 560 + 8*6 = 786 <= 1120）：全部 8 个平铺
    expect(
      computeInlineDimensionCount({
        containerWidth: 1120,
        fixedLeftWidth: 178,
        dimensionWidths: dimWidths,
        dimensionActiveCounts: emptyCounts,
        morePlainWidth: 106,
        moreWithCountWidth: 130,
      }),
    ).toBe(8)

    // 2. 中等屏（730px）：装不下全部 8 个，预留「更多筛选」(106 + 8 = 114) 后保留前 6 个
    //    前 6 个左侧宽 = 178 + (64+76+64+64+64+64) + 6*6 = 610，610 + 8 + 106 = 724 <= 730
    expect(
      computeInlineDimensionCount({
        containerWidth: 730,
        fixedLeftWidth: 178,
        dimensionWidths: dimWidths,
        dimensionActiveCounts: emptyCounts,
        morePlainWidth: 106,
        moreWithCountWidth: 130,
      }),
    ).toBe(6)

    // 3. 若被折叠的第 8 项已激活，「更多筛选 (1)」变宽至 130px，610 + 8 + 130 = 748 > 730，自动收敛为 5 个避免挤压换行
    expect(
      computeInlineDimensionCount({
        containerWidth: 730,
        fixedLeftWidth: 178,
        dimensionWidths: dimWidths,
        dimensionActiveCounts: [0, 0, 0, 0, 0, 0, 0, 1],
        morePlainWidth: 106,
        moreWithCountWidth: 130,
      }),
    ).toBe(5)

    // 4. 移动端窄屏（340px）：仅够排序 + 仅 Free + 更多筛选，所有维度折叠
    expect(
      computeInlineDimensionCount({
        containerWidth: 340,
        fixedLeftWidth: 178,
        dimensionWidths: dimWidths,
        dimensionActiveCounts: emptyCounts,
        morePlainWidth: 106,
        moreWithCountWidth: 130,
      }),
    ).toBe(0)
  })
})

describe('TorrentFilterBar 响应式平铺与窄屏溢出折叠（Issue #238）', () => {
  it('桌面宽屏（1140px）直接平铺所有常规筛选按钮，无需点击「更多筛选」且不展示空壳按钮', () => {
    const ro = setupMockResizeObserver(1140)
    try {
      const { onToggleFilterValue } = renderFilterBar()
      ro.emitWidth(1140)

      expect(screen.getByRole('button', { name: '规则推荐' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: '仅 Free' })).toBeInTheDocument()
      for (const label of ALL_DIM_LABELS) {
        expect(screen.getByRole('button', { name: label })).toBeInTheDocument()
      }
      expect(screen.queryByRole('button', { name: /更多筛选/ })).not.toBeInTheDocument()

      // 直接点击「站点」维度弹出并切换筛选项
      fireEvent.click(screen.getByRole('button', { name: '站点' }))
      fireEvent.click(screen.getByRole('button', { name: 'SiteA' }))
      expect(onToggleFilterValue).toHaveBeenCalledWith('site', 'SiteA')
    } finally {
      ro.restore()
    }
  })

  it('中等屏（720px）保留前排常规筛选并仅将超出项折叠进「更多筛选」，激活计数徽标准确', () => {
    const ro = setupMockResizeObserver(720)
    try {
      const activeForm: TorrentFilterForm = {
        ...EMPTY_TORRENT_FILTER,
        releaseGroup: ['GroupA'],
        videoCode: ['HEVC', 'H264'],
      }
      const { onToggleFilterValue } = renderFilterBar({ filterForm: activeForm })
      ro.emitWidth(720)

      // 左侧高频维度（站点、分辨率、促销、质量、季集）直接平铺
      for (const label of ['站点', '分辨率', '促销', '质量', '季集']) {
        expect(screen.getByRole('button', { name: label })).toBeInTheDocument()
      }
      // 末尾超出项折叠进「更多筛选」，且已激活总数为 1 + 2 = 3
      expect(screen.queryByRole('button', { name: /^制作组(?:\s*\d+)?$/ })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /^视频编码(?:\s*\d+)?$/ })).not.toBeInTheDocument()

      const moreBtn = screen.getByRole('button', { name: '更多筛选 (3)' })
      expect(moreBtn).toHaveAttribute('aria-expanded', 'false')

      // 点击「更多筛选 (3)」展开，可操作被折叠的维度及打开「全部筛选」
      fireEvent.click(moreBtn)
      expect(moreBtn).toHaveAttribute('aria-expanded', 'true')
      const groupTrigger = screen.getByRole('button', { name: /^制作组\s*1$/ })
      expect(groupTrigger).toBeInTheDocument()
      expect(screen.getByRole('button', { name: /^视频编码\s*2$/ })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: /全部筛选/ })).toBeInTheDocument()

      fireEvent.click(groupTrigger)
      fireEvent.click(screen.getByRole('button', { name: 'GroupB' }))
      expect(onToggleFilterValue).toHaveBeenCalledWith('releaseGroup', 'GroupB')
    } finally {
      ro.restore()
    }
  })

  it('移动端窄屏（340px）折叠全部常规维度并在拉宽至桌面宽屏后自动平铺、收起展开态', () => {
    const ro = setupMockResizeObserver(340)
    try {
      const activeForm: TorrentFilterForm = {
        ...EMPTY_TORRENT_FILTER,
        site: ['SiteA'],
        resolution: ['2160p'],
      }
      const { onClearAllFilters } = renderFilterBar({ filterForm: activeForm })
      ro.emitWidth(340)

      expect(screen.getByRole('button', { name: '规则推荐' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: '仅 Free' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /^站点(?:\s*\d+)?$/ })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /^分辨率(?:\s*\d+)?$/ })).not.toBeInTheDocument()

      const moreBtn = screen.getByRole('button', { name: '更多筛选 (2)' })
      expect(moreBtn).toHaveAttribute('aria-expanded', 'false')
      fireEvent.click(moreBtn)
      expect(moreBtn).toHaveAttribute('aria-expanded', 'true')
      expect(screen.getByRole('button', { name: /^站点\s*1$/ })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: '视频编码' })).toBeInTheDocument()

      // 底部已选条件汇总条与「清除筛选」保持可用
      fireEvent.click(screen.getByRole('button', { name: '清除筛选' }))
      expect(onClearAllFilters).toHaveBeenCalledTimes(1)

      // 拉宽到桌面宽屏：全部维度回到第一行平铺，「更多筛选」自动消失
      ro.emitWidth(1140)
      expect(screen.queryByRole('button', { name: /更多筛选/ })).not.toBeInTheDocument()
      expect(screen.getByRole('button', { name: /^站点\s*1$/ })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: '视频编码' })).toBeInTheDocument()

      // 再次缩回窄屏：应保持默认折叠态（aria-expanded="false"），不意外自动展开
      ro.emitWidth(340)
      const collapsedMoreBtn = screen.getByRole('button', { name: '更多筛选 (2)' })
      expect(collapsedMoreBtn).toHaveAttribute('aria-expanded', 'false')
    } finally {
      ro.restore()
    }
  })

  it('移动端 390px 视口下筛选 Popover 避让顶栏与左右安全边界，且点选 2160p 后锚点保持稳定不脱锚', () => {
    // 1. 验证 Popover 默认安全碰撞边距在 390×844 移动端视口下自动避让吸顶导航栏与底部导航栏
    const mobileInsets = computePopoverCollisionPadding({
      viewportHeight: 844,
      headerBottom: 56,
      bottomNavHeight: 64,
    })
    expect(mobileInsets.top).toBeGreaterThanOrEqual(64)
    expect(mobileInsets.left).toBe(12)
    expect(mobileInsets.right).toBe(12)
    expect(mobileInsets.bottom).toBeGreaterThanOrEqual(72)

    // 2. 移动端 390px 场景下，点开「更多筛选」->「分辨率」并点击 2160p 后，面板保持打开并约束在安全宽度内
    const ro = setupMockResizeObserver(340)
    try {
      const onToggleFilterValue = vi.fn()
      const { rerender } = renderFilterBar({ onToggleFilterValue })
      ro.emitWidth(340)

      fireEvent.click(screen.getByRole('button', { name: '更多筛选' }))
      fireEvent.click(screen.getByRole('button', { name: '分辨率' }))

      const dialog = screen.getByRole('dialog')
      expect(dialog).toBeInTheDocument()
      expect(dialog.className).toContain('calc(100vw-24px)')

      fireEvent.click(screen.getByRole('button', { name: '2160p' }))
      expect(onToggleFilterValue).toHaveBeenCalledWith('resolution', '2160p')

      // 模拟父组件更新 filterForm 并触发重渲染，Popover 打开期间不因计数角标增宽而脱锚卸载
      rerender(
        <TorrentFilterBar
          totalCount={12}
          filterForm={{ ...EMPTY_TORRENT_FILTER, resolution: ['2160p'] }}
          filterOptions={FULL_OPTIONS}
          sortField="default"
          sortOrder="desc"
          onSortFieldChange={vi.fn()}
          onSortOrderChange={vi.fn()}
          onToggleFilterValue={onToggleFilterValue}
          onSelectAllDimension={vi.fn()}
          onClearDimension={vi.fn()}
          onClearAllFilters={vi.fn()}
        />,
      )
      expect(screen.getByRole('dialog')).toBeInTheDocument()
    } finally {
      ro.restore()
    }

    // 3. 验证 AuiPopover（popover-clean）在 390×844 视口且触发器靠近 56px 顶栏时，top 钳位不盖顶栏且左右不溢出
    const origInnerW = window.innerWidth
    const origInnerH = window.innerHeight
    Object.defineProperty(window, 'innerWidth', { configurable: true, value: 390 })
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 844 })
    Object.defineProperty(document.documentElement, 'clientWidth', { configurable: true, value: 390 })
    try {
      const header = document.createElement('header')
      header.getBoundingClientRect = () =>
        ({ top: 0, bottom: 56, left: 0, right: 390, width: 390, height: 56, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect
      document.body.appendChild(header)

      const anchor = document.createElement('button')
      anchor.getBoundingClientRect = () =>
        ({ top: 72, bottom: 100, left: 320, right: 380, width: 60, height: 28, x: 320, y: 72, toJSON: () => ({}) }) as DOMRect
      document.body.appendChild(anchor)

      const anchorRef = { current: anchor }
      const { getByTestId, unmount } = render(
        <AuiPopover open onClose={vi.fn()} anchor={anchorRef} side="top" align="start" data-testid="mobile-aui-pop">
          <div>筛选内容</div>
        </AuiPopover>,
      )
      const panel = getByTestId('mobile-aui-pop')
      Object.defineProperty(panel, 'offsetWidth', { configurable: true, value: 300 })
      Object.defineProperty(panel, 'offsetHeight', { configurable: true, value: 200 })
      fireEvent(window, new Event('resize'))

      const computedTop = Number.parseInt(panel.style.top, 10)
      const computedLeft = Number.parseInt(panel.style.left, 10)
      expect(computedTop).toBeGreaterThanOrEqual(64)
      expect(computedLeft).toBeGreaterThanOrEqual(8)
      expect(computedLeft + 300).toBeLessThanOrEqual(390 - 8)

      unmount()
      anchor.remove()
      header.remove()
    } finally {
      Object.defineProperty(window, 'innerWidth', { configurable: true, value: origInnerW })
      Object.defineProperty(window, 'innerHeight', { configurable: true, value: origInnerH })
    }
  })
})
