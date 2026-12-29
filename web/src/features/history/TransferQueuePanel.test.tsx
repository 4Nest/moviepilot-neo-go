import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import * as transferQueueUtils from './transferQueueUtils'
import {
  TransferQueueList,
  preserveTransferQueueItemRefs,
  type ActiveTransferQueueItem,
} from './TransferQueuePanel'

function makeQueueItems(count: number, firstProgress = 20): ActiveTransferQueueItem[] {
  const items: ActiveTransferQueueItem[] = []
  for (let i = 0; i < count; i++) {
    const id = String(i).padStart(4, '0')
    const isFirst = i === 0
    items.push({
      key: `task-${i}`,
      title: `媒体任务 ${id}`,
      dest: `/library/media/item-${id}.mkv`,
      mode: isFirst ? 'copy' : 'upload_115',
      state: isFirst ? 'copying' : 'queued',
      stage_label: isFirst ? '正在复制文件' : '排队上传',
      total_bytes: 2 * 1024 * 1024 * 1024,
      uploaded_bytes: isFirst ? Math.round((firstProgress / 100) * 2 * 1024 * 1024 * 1024) : 0,
      progress: isFirst ? firstProgress : 0,
      speed_bps: isFirst ? 48 * 1024 * 1024 : 0,
      can_cancel: true,
    })
  }
  return items
}

function renderQueue(items: ActiveTransferQueueItem[], qc?: QueryClient) {
  const client =
    qc ??
    new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    })
  return {
    qc: client,
    ...render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <TransferQueueList items={items} />
        </MemoryRouter>
      </QueryClientProvider>,
    ),
  }
}

describe('TransferQueuePanel 虚拟化与单行进度更新隔离', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('1,000 项队列仅挂载可见窗口与缓冲行，滚动后动态切换渲染窗口', async () => {
    const items = makeQueueItems(1000, 20)
    renderQueue(items)

    const bars = screen.getAllByRole('progressbar')
    expect(bars.length).toBeGreaterThan(3)
    expect(bars.length).toBeLessThan(25)
    expect(screen.getByText('媒体任务 0000')).toBeInTheDocument()
    expect(screen.queryByText('媒体任务 0500')).not.toBeInTheDocument()

    const viewport = screen.getByTestId('transfer-queue-scroll-viewport')
    viewport.scrollTop = 46000
    fireEvent.scroll(viewport)

    await waitFor(() => {
      expect(screen.getByText('媒体任务 0500')).toBeInTheDocument()
    })
    expect(screen.queryByText('媒体任务 0000')).not.toBeInTheDocument()
    expect(screen.getAllByRole('progressbar').length).toBeLessThan(25)
  })

  it('1,000 项中仅第 1 项进度更新（其余引用不变）时，未变化可见行渲染计数为 0', () => {
    const stageSpy = vi.spyOn(transferQueueUtils, 'getStageBadgeMeta')
    const initialItems = makeQueueItems(1000, 20)
    const { rerender, qc } = renderQueue(initialItems)

    // 首次挂载仅渲染窗口内可见行与缓冲行
    const initialCalls = stageSpy.mock.calls.length
    expect(initialCalls).toBeGreaterThan(3)
    expect(initialCalls).toBeLessThan(25)
    expect(screen.getByText('20.0%')).toBeInTheDocument()

    stageSpy.mockClear()

    // 仅更新第 1 项进度 20 -> 21，其余项保持原引用
    const updatedItems = initialItems.slice()
    updatedItems[0] = { ...initialItems[0], progress: 21 }

    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <TransferQueueList items={updatedItems} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(screen.getByText('21.0%')).toBeInTheDocument()
    // 严格仅变化的那 1 行重新渲染，所有其他可见行被 React.memo 跳过
    expect(stageSpy).toHaveBeenCalledTimes(1)
    expect(stageSpy).toHaveBeenCalledWith(expect.objectContaining({ key: 'task-0', progress: 21 }))
  })

  it('preserveTransferQueueItemRefs 按稳定 key 复用未变化项引用（含头部出队位移）', () => {
    const prev = makeQueueItems(5, 20)
    // 克隆新快照：第 0 项进度变化，其余完全相同
    const nextProgress = prev.map((it, idx) => (idx === 0 ? { ...it, progress: 25 } : { ...it }))
    const sharedProgress = preserveTransferQueueItemRefs(prev, nextProgress) as ActiveTransferQueueItem[]
    expect(sharedProgress[0]).not.toBe(prev[0])
    expect(sharedProgress[0].progress).toBe(25)
    expect(sharedProgress[1]).toBe(prev[1])
    expect(sharedProgress[2]).toBe(prev[2])
    expect(sharedProgress[4]).toBe(prev[4])

    // 头部任务完成后移出（下标整体前移 1 位），其余未变化任务仍应复用原引用
    const nextShifted = prev.slice(1).map(it => ({ ...it }))
    const sharedShifted = preserveTransferQueueItemRefs(prev, nextShifted) as ActiveTransferQueueItem[]
    expect(sharedShifted).toHaveLength(4)
    expect(sharedShifted[0]).toBe(prev[1])
    expect(sharedShifted[1]).toBe(prev[2])
    expect(sharedShifted[3]).toBe(prev[4])

    // 数据完全一致时返回原数组引用本身
    const sameSnapshot = prev.map(it => ({ ...it }))
    expect(preserveTransferQueueItemRefs(prev, sameSnapshot)).toBe(prev)
  })

  it('取消确认目标锁定稳定任务 key，轮询插入/更新后不漂移不错杀且滚动位置与焦点稳定', async () => {
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as never)
    const initialItems = makeQueueItems(400, 20)
    const { rerender, qc } = renderQueue(initialItems)

    const viewport = screen.getByTestId('transfer-queue-scroll-viewport')
    // 滚动到第 100 项附近（100 * 92 = 9200）
    viewport.scrollTop = 9200
    fireEvent.scroll(viewport)

    const cancelBtn100 = await screen.findByLabelText('取消 媒体任务 0100')
    act(() => {
      cancelBtn100.focus()
    })
    expect(document.activeElement).toBe(cancelBtn100)

    // 先验证轮询更新第 0 项进度时，当前按钮节点与焦点、滚动位置完全稳定
    const polledTick1 = initialItems.slice()
    polledTick1[0] = { ...initialItems[0], progress: 35 }
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <TransferQueueList items={polledTick1} />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(document.activeElement).toBe(cancelBtn100)
    expect(viewport.scrollTop).toBe(9200)

    // 点击取消第 100 项，打开二次确认弹窗
    fireEvent.click(cancelBtn100)
    const confirmBtn = await screen.findByRole('button', { name: '取消上传' })
    expect(screen.getByText(/将中止「/)).toHaveTextContent('媒体任务 0100')

    // 弹窗打开期间，轮询在队列头部插入 3 条新任务导致原任务下标从 100 漂移到 103
    const prepended: ActiveTransferQueueItem[] = [
      { key: 'task-new-1', title: '新插队任务 A', state: 'queued', can_cancel: true },
      { key: 'task-new-2', title: '新插队任务 B', state: 'queued', can_cancel: true },
      { key: 'task-new-3', title: '新插队任务 C', state: 'queued', can_cancel: true },
      ...polledTick1,
    ]
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <TransferQueueList items={prepended} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 确认弹窗文案与滚动位置保持稳定
    expect(screen.getByText(/将中止「/)).toHaveTextContent('媒体任务 0100')
    expect(viewport.scrollTop).toBe(9200)

    // 提交取消，严格命中原锁定任务 key（task-100），绝不错杀其他下标项
    fireEvent.click(confirmBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('transfer/queue/cancel', { key: 'task-100' })
    })
  })
})
