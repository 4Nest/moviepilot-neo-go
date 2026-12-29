import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(async () => []),
    post: vi.fn(async () => ({ success: true })),
  },
}))

import { WorkflowActionForm } from './WorkflowActionForm'
import { findWorkflowActionCatalog, summarizeNodeParams } from './workflowAdapter'

describe('GY-4B 工作流 ScrapeFileAction 精简死配置正向回归', () => {
  afterEach(() => {
    cleanup()
  })

  it('GY-70: ScrapeFileAction 不暴露后端零消费的 storage 配置项，且对旧配置平滑兼容不崩溃', () => {
    const onChange = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <WorkflowActionForm
          nodeId="node-gy-scrape"
          actionType="ScrapeFileAction"
          params={{ storage: 'guangya' }}
          onChange={onChange}
        />
      </QueryClientProvider>,
    )

    expect(screen.queryByRole('combobox', { name: '默认存储域' })).toBeNull()
    expect(screen.getByText(/无需额外指定存储域/)).toBeInTheDocument()

    const catalog = findWorkflowActionCatalog('ScrapeFileAction')
    expect(catalog?.defaultData).toEqual({})

    const summary = summarizeNodeParams('ScrapeFileAction', { storage: 'guangya' })
    expect(summary.chips.some(c => c.label === '光鸭云盘')).toBe(false)
    expect(summary.chips.some(c => c.label === '按上游队列刮削')).toBe(true)
  })
})
