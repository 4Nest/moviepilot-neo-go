import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { toast } from '@/design-system'
import type { WorkflowItem } from '@/lib/api/types'

let mockWorkflows: WorkflowItem[] = []

const postSpy = vi.fn(async (path: string, _body?: unknown): Promise<any> => {
  if (path === 'workflow/simulate') {
    return {
      success: true,
      scenario: 'live_dry_run',
      summary: 'Dry-Run 模拟推演完成',
      execution_order: ['n1', 'n2'],
      nodes: {
        n1: { id: 'n1', name: '抓RSS', type: 'FetchRssAction', state: 'matched', message: 'ok' },
        n2: { id: 'n2', name: '过滤种子', type: 'FilterTorrentsAction', state: 'matched', message: 'ok' },
      },
      edges: {
        e1: { id: 'e1', source: 'n1', target: 'n2', state: 'matched', label: '命中' },
      },
      diagnostics: [],
    }
  }
  return { success: true, message: 'ok' }
})

const putSpy = vi.fn(async (_path: string, _body?: unknown): Promise<any> => ({ success: true, message: 'ok' }))

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(async (path: string) => {
      if (path === 'workflow/') return mockWorkflows
      return []
    }),
    post: (...args: unknown[]) => postSpy(...(args as [string, unknown?])),
    put: (...args: unknown[]) => putSpy(...(args as [string, unknown?])),
    delete: vi.fn(async () => ({ success: true })),
  },
}))

import WorkflowsPage from './WorkflowsPage'

function renderPage() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={client}>
      <WorkflowsPage />
    </QueryClientProvider>,
  )
}

function openWorkflowsDropdown() {
  const moreBtn = screen.getByRole('button', { name: '更多工作流操作' })
  fireEvent.pointerDown(moreBtn)
  fireEvent.keyDown(moreBtn, { key: 'Enter' })
}

describe('WorkflowsPage Batch 5B 正向回归测试', () => {
  beforeAll(() => {
    if (!Element.prototype.scrollIntoView) {
      Element.prototype.scrollIntoView = vi.fn()
    }
  })

  afterEach(() => {
    cleanup()
    postSpy.mockClear()
    putSpy.mockClear()
    vi.restoreAllMocks()
  })

  it('H20-R19-02: 导出如实提示敏感字段已脱敏，导入自动清空字面掩码并提示用户重填', async () => {
    const warnSpy = vi.spyOn(toast, 'warning')
    mockWorkflows = [
      {
        id: 31,
        name: 'RSS追更',
        description: '带脱敏凭据的工作流',
        trigger_type: 'timer',
        timer: '0 * * * *',
        state: 'W',
        run_count: 0,
        actions: [
          {
            id: 'rss-1',
            type: 'FetchRssAction',
            name: '私密RSS',
            position: { x: 80, y: 120 },
            data: {
              url: 'https://rss.example.com/feed?passkey=******',
              apikey: '******',
              proxy: false,
            },
          },
        ],
        flows: [],
      },
    ]

    renderPage()
    await screen.findByText('RSS追更')

    // 1. 导出弹窗如实提示已脱敏且绝不宣称包含原始配置或无损还原
    openWorkflowsDropdown()
    fireEvent.click(await screen.findByRole('menuitem', { name: '导出全部工作流' }))

    const exportTextarea = (await screen.findByRole('textbox', {
      name: '导出的工作流 JSON',
    })) as HTMLTextAreaElement
    const exportedJson = exportTextarea.value

    expect(screen.getAllByText(/敏感字段已脱敏/).length).toBeGreaterThanOrEqual(1)
    expect(screen.queryByText(/包含节点原始配置/)).toBeNull()
    expect(screen.queryByText(/无损还原/)).toBeNull()

    // 关闭导出弹窗并导入该 JSON
    const closeBtns = screen.getAllByRole('button', { name: '关闭' })
    fireEvent.click(closeBtns[closeBtns.length - 1])
    await waitFor(() =>
      expect(screen.queryByRole('textbox', { name: '导出的工作流 JSON' })).toBeNull(),
    )

    openWorkflowsDropdown()
    fireEvent.click(await screen.findByRole('menuitem', { name: '导入工作流' }))
    const importTextarea = await screen.findByLabelText('工作流定义 JSON')
    fireEvent.change(importTextarea, { target: { value: exportedJson } })
    fireEvent.click(screen.getByRole('button', { name: '确认导入' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('workflow/', expect.objectContaining({ name: 'RSS追更' }))
    })
    const postBody = postSpy.mock.calls.find(c => c[0] === 'workflow/')?.[1] as {
      actions: Array<{ data: { url: string; apikey: string; proxy: boolean } }>
    }
    // 字面掩码字段已被清空，绝不落库 ******
    expect(postBody.actions[0].data.url).toBe('')
    expect(postBody.actions[0].data.apikey).toBe('')
    expect(postBody.actions[0].data.proxy).toBe(false)
    expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('已清空 2 处脱敏凭据字段'))
  })

  it('H20-R19-03: 复制含脱敏凭据节点时清空副本占位符并提示重新输入，保存时不提交字面 ******', async () => {
    const warnSpy = vi.spyOn(toast, 'warning')
    mockWorkflows = [
      {
        id: 41,
        name: '含密钥工作流',
        trigger_type: 'manual',
        state: 'W',
        run_count: 0,
        actions: [
          {
            id: 'rss-orig',
            type: 'FetchRssAction',
            name: '私密RSS',
            position: { x: 100, y: 100 },
            data: {
              url: 'https://rss.example.com/feed?passkey=******',
              token: '******',
              proxy: false,
            },
          },
        ],
        flows: [],
      },
    ]

    renderPage()
    await screen.findByText('含密钥工作流')

    fireEvent.click(screen.getAllByRole('button', { name: /编排/ })[0])
    await screen.findByRole('button', { name: /保存画布/ })

    const nodeEl = await waitFor(() => {
      const el = document.querySelector('.react-flow__node[data-id="rss-orig"]')
      expect(el).not.toBeNull()
      return el as HTMLElement
    })
    fireEvent.click(nodeEl)

    fireEvent.click(await screen.findByRole('button', { name: '复制节点' }))
    await waitFor(() => {
      expect(document.querySelectorAll('.react-flow__node').length).toBe(2)
    })
    expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('脱敏凭据已清空'))

    fireEvent.click(screen.getByRole('button', { name: /保存画布/ }))
    await waitFor(() => expect(putSpy).toHaveBeenCalled())

    const [url, payload] = putSpy.mock.calls[0] as [
      string,
      { actions: Array<{ id: string; name: string; data: Record<string, any> }> },
    ]
    expect(url).toBe('workflow/41')
    const dup = payload.actions.find(a => a.name.includes('副本'))
    const orig = payload.actions.find(a => a.id === 'rss-orig')
    expect(dup).toBeTruthy()
    expect(orig).toBeTruthy()
    expect(dup!.id).not.toBe('rss-orig')
    expect(dup!.data.url).toBe('')
    expect(dup!.data.token).toBe('')
    // 原节点保留原 ID 与占位符供后端按稳定 ID 恢复原密钥
    expect(orig!.data.url).toBe('https://rss.example.com/feed?passkey=******')
  })

  it('H20-R19-05: 从列表卡片点击「Dry-Run 模拟推演」自动打开画布并正常触发一次 simulate 请求', async () => {
    mockWorkflows = [
      {
        id: 11,
        name: '追剧流',
        trigger_type: 'timer',
        timer: '0 * * * *',
        state: 'W',
        run_count: 1,
        actions: [
          { id: 'n1', type: 'FetchRssAction', name: '抓RSS', position: { x: 80, y: 120 }, data: {} },
          { id: 'n2', type: 'FilterTorrentsAction', name: '过滤种子', position: { x: 450, y: 120 }, data: {} },
        ],
        flows: [{ id: 'e1', source: 'n1', target: 'n2', animated: false }],
      },
    ]

    renderPage()
    await screen.findByText('追剧流')

    const moreBtn = screen.getByRole('button', { name: '更多操作：追剧流' })
    fireEvent.pointerDown(moreBtn)
    fireEvent.keyDown(moreBtn, { key: 'Enter' })

    const dryRunMenu = await screen.findByRole('menuitem', { name: /Dry-Run 模拟推演/ })
    fireEvent.click(dryRunMenu)

    await screen.findByRole('button', { name: /保存画布/ })

    await waitFor(
      () => {
        const simCalls = postSpy.mock.calls.filter(c => c[0] === 'workflow/simulate')
        expect(simCalls.length).toBe(1)
      },
      { timeout: 1000 },
    )
  })

  it('H20-R19-06: 工作流检查器基于 DAG 可达性过滤会形成有向闭环的上下游候选节点', async () => {
    mockWorkflows = [
      {
        id: 11,
        name: '多节点链路流',
        trigger_type: 'timer',
        timer: '0 * * * *',
        state: 'W',
        run_count: 1,
        actions: [
          { id: 'n1', type: 'FetchRssAction', name: '抓RSS', position: { x: 80, y: 120 }, data: {} },
          { id: 'n2', type: 'FilterTorrentsAction', name: '过滤种子', position: { x: 450, y: 120 }, data: {} },
          { id: 'n3', type: 'AddDownloadAction', name: '推送下载', position: { x: 820, y: 120 }, data: {} },
          { id: 'n4', type: 'SendMessageAction', name: '发送通知', position: { x: 820, y: 280 }, data: {} },
        ],
        flows: [
          { id: 'e1', source: 'n1', target: 'n2', animated: false },
          { id: 'e2', source: 'n2', target: 'n3', animated: false },
        ],
      },
    ]

    renderPage()
    await screen.findByText('多节点链路流')

    fireEvent.click(screen.getAllByRole('button', { name: /编排/ })[0])
    await screen.findByRole('button', { name: /保存画布/ })

    // 选中末尾节点 n3，其下游候选只能选未成环的 n4，必须排除祖先 n1 与 n2
    const n3Node = await waitFor(() => {
      const el = document.querySelector('.react-flow__node[data-id="n3"]')
      expect(el).toBeTruthy()
      return el as HTMLElement
    })
    fireEvent.click(n3Node)

    const downstreamSelect = await screen.findByRole('combobox', { name: '选择下游节点' })
    fireEvent.click(downstreamSelect)
    expect(screen.queryByRole('option', { name: '抓RSS' })).toBeNull()
    expect(screen.queryByRole('option', { name: '过滤种子' })).toBeNull()
    expect(await screen.findByRole('option', { name: '发送通知' })).toBeTruthy()
  })

  it('H20-R19-08: Dry-Run 模拟高亮边 animated 后保存画布会剥离模拟态并保留原始 animated=false', async () => {
    mockWorkflows = [
      {
        id: 11,
        name: '追剧流',
        trigger_type: 'timer',
        timer: '0 * * * *',
        state: 'W',
        run_count: 1,
        actions: [
          { id: 'n1', type: 'FetchRssAction', name: '抓RSS', position: { x: 80, y: 120 }, data: {} },
          { id: 'n2', type: 'FilterTorrentsAction', name: '过滤种子', position: { x: 450, y: 120 }, data: {} },
        ],
        flows: [{ id: 'e1', source: 'n1', target: 'n2', animated: false }],
      },
    ]

    renderPage()
    await screen.findByText('追剧流')

    fireEvent.click(screen.getAllByRole('button', { name: /编排/ })[0])
    await screen.findByRole('button', { name: /保存画布/ })

    fireEvent.click(screen.getByRole('button', { name: /模拟推演/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('workflow/simulate', expect.anything())
    })

    const n1Node = await waitFor(() => {
      const el = document.querySelector('.react-flow__node[data-id="n1"]')
      expect(el).toBeTruthy()
      return el as HTMLElement
    })
    fireEvent.click(n1Node)

    const nodeNameInput = await screen.findByLabelText('节点名称')
    fireEvent.change(nodeNameInput, { target: { value: '抓RSS-微调' } })

    fireEvent.click(screen.getByRole('button', { name: /保存画布/ }))
    await waitFor(() => expect(putSpy).toHaveBeenCalled())

    const [, savedPayload] = putSpy.mock.calls[0] as [string, { flows: Array<{ id: string; animated?: boolean }> }]
    expect(savedPayload.flows[0].animated).toBe(false)
  })

  it('H20-R19-09: 空 actions 工作流的历史悬空边在打开画布时即被丢弃，添加新节点保存不再回写悬空边', async () => {
    mockWorkflows = [
      {
        id: 12,
        name: '悬空边清理流',
        trigger_type: 'timer',
        timer: '0 * * * *',
        state: 'W',
        run_count: 0,
        actions: [],
        flows: [{ id: 'e_dangling', source: 'missing_a', target: 'missing_b' }],
      },
    ]

    renderPage()
    await screen.findByText('悬空边清理流')

    fireEvent.click(screen.getAllByRole('button', { name: /编排/ })[0])
    await screen.findByText('开始编排工作流')

    fireEvent.click(await screen.findByTitle(/获取 RSS 资源/))
    fireEvent.click(screen.getByRole('button', { name: /保存画布/ }))

    await waitFor(() => expect(putSpy).toHaveBeenCalled())

    const [, savedPayload] = putSpy.mock.calls[0] as [
      string,
      { actions: Array<{ id: string }>; flows: Array<{ id: string; source: string; target: string }> },
    ]
    expect(savedPayload.actions.length).toBe(1)
    expect(savedPayload.flows).toEqual([])
  })
})
