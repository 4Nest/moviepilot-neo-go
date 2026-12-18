import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const memoryStorage = new Map<string, string>()
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (k: string) => memoryStorage.get(k) ?? null,
      setItem: (k: string, v: string) => {
        memoryStorage.set(k, String(v))
      },
      removeItem: (k: string) => {
        memoryStorage.delete(k)
      },
      clear: () => memoryStorage.clear(),
    },
  })
})

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { api } from '@/lib/api/client'
import * as sseModule from '@/lib/api/sse'
import { LogConsolePanel } from './LogConsolePanel'

function parseTranslateY(el: HTMLElement): number {
  const match = /translateY\((-?\d+(?:\.\d+)?)px\)/.exec(el.style.transform || '')
  return match ? Number(match[1]) : NaN
}

function getVirtualRowByText(text: string): HTMLElement {
  const matches = screen.getAllByText(text)
  for (const el of matches) {
    const row = el.closest<HTMLElement>('[data-index]')
    if (row) return row
  }
  throw new Error(`未找到包含文本 "${text}" 的虚拟行容器`)
}

function getRowToggleButton(text: string): HTMLButtonElement {
  const row = getVirtualRowByText(text)
  const btn = row.querySelector<HTMLButtonElement>('button[aria-expanded]')
  if (!btn) {
    throw new Error(`未找到包含文本 "${text}" 的行展开按钮`)
  }
  return btn
}

describe('LogConsolePanel 真实虚拟列表动态行高测量与防重叠（Issue #91）', () => {
  let sseOnMessage: ((msg: { id?: string; event: string; data: string }) => void) | undefined
  let originalGetBoundingClientRect: typeof HTMLElement.prototype.getBoundingClientRect
  let clientHeightSpy: ReturnType<typeof vi.spyOn> | undefined

  beforeEach(() => {
    sseOnMessage = undefined
    localStorage.clear()

    originalGetBoundingClientRect = HTMLElement.prototype.getBoundingClientRect
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      if (this.dataset?.testid === 'log-stream-viewport') {
        return {
          x: 0,
          y: 0,
          top: 0,
          left: 0,
          right: 1200,
          bottom: 900,
          width: 1200,
          height: 900,
          toJSON: () => ({}),
        } as DOMRect
      }
      if (this.hasAttribute?.('data-index')) {
        const expanded = this.querySelector('button[aria-expanded="true"]') !== null
        let height = 35
        if (expanded) {
          const text = this.textContent || ''
          if (text.includes('序号：#202')) {
            height = 304
          } else if (text.includes('序号：#201')) {
            height = 409
          } else {
            height = 200
          }
        }
        return {
          x: 0,
          y: 0,
          top: 0,
          left: 0,
          right: 1200,
          bottom: height,
          width: 1200,
          height,
          toJSON: () => ({}),
        } as DOMRect
      }
      return originalGetBoundingClientRect.call(this)
    })

    clientHeightSpy = vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.dataset?.testid === 'log-stream-viewport') return 900
      return 0
    })

    vi.spyOn(sseModule, 'createFetchSSE').mockImplementation((_endpoint, opts) => {
      sseOnMessage = opts?.onEvent
      opts?.onOpen?.()
      return {
        close: vi.fn(),
        getLastEventId: vi.fn(() => undefined),
      }
    })

    vi.spyOn(api, 'get').mockImplementation(async (endpoint: string) => {
      if (endpoint === 'system/logging/scopes') {
        return {
          scopes: [
            { scope: 'all', label: '全局摘要', level: 'INFO', error_count_1h: 0, warning_count_1h: 3, file_size: 4096 },
            { scope: 'system', label: '系统', level: 'INFO', error_count_1h: 0, warning_count_1h: 3, file_size: 2048 },
          ],
          total_bytes: 6144,
          quota_mb: 200,
        }
      }
      if (endpoint === 'system/logging/query') {
        return {
          items: [
            {
              seq: 203,
              ts_ms: 1760000003000,
              level: 'INFO',
              scope: 'system',
              msg: '常规心跳检查完成',
              fields: { endpoint: 'https://example.com/health', status: 200 },
            },
            {
              seq: 202,
              ts_ms: 1760000002000,
              level: 'WARN',
              scope: 'system',
              msg: '接口请求被限流拦截',
              trace_id: 'trace-warn-202',
              fields: { endpoint: 'https://example.com/api/v1/items', code: 429, retry_after_s: 15 },
            },
            {
              seq: 201,
              ts_ms: 1760000001000,
              level: 'WARN',
              scope: 'system',
              msg: '长轮询拉取超时，稍后重试',
              trace_id: 'trace-warn-201',
              fields: { endpoint: 'https://example.com/poll', timeout_ms: 30000, attempt: 2 },
            },
            {
              seq: 200,
              ts_ms: 1760000000000,
              level: 'WARN',
              scope: 'system',
              msg: '上游节点响应较慢',
              trace_id: 'trace-warn-200',
              fields: { endpoint: 'https://example.com/upstream', latency_ms: 2450 },
            },
          ],
        }
      }
      return { items: [] }
    })
  })

  afterEach(() => {
    clientHeightSpy?.mockRestore()
    cleanup()
    vi.restoreAllMocks()
  })

  it('展开/收起多行、切换 WARN 筛选及 SSE 追加新日志后均实测高度并零重叠', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <LogConsolePanel initialScope="all" />
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByText('接口请求被限流拦截')).toBeTruthy()
    })

    // 切换至 WARN 筛选（对应 Issue #91 复现步骤）
    fireEvent.click(screen.getByRole('button', { name: 'WARN' }))

    await waitFor(() => {
      expect(screen.queryByText('常规心跳检查完成')).toBeNull()
      expect(screen.getByText('接口请求被限流拦截')).toBeTruthy()
    })

    // 1. 初始收起态：三行 WARN 依次按 35px 紧凑排列，互不重叠
    let row1 = getVirtualRowByText('接口请求被限流拦截')
    let row2 = getVirtualRowByText('长轮询拉取超时，稍后重试')
    let row3 = getVirtualRowByText('上游节点响应较慢')
    expect(parseTranslateY(row1)).toBe(0)
    expect(parseTranslateY(row2)).toBe(35)
    expect(parseTranslateY(row3)).toBe(70)

    const listContainer = row1.parentElement as HTMLElement
    expect(listContainer.style.height).toBe('105px')

    // 2. 先展开第 2 条（409px）：第 3 条应严格下移到 35 + 409 = 444px
    fireEvent.click(getRowToggleButton('长轮询拉取超时，稍后重试'))
    await waitFor(() => {
      expect(parseTranslateY(getVirtualRowByText('长轮询拉取超时，稍后重试'))).toBe(35)
      expect(parseTranslateY(getVirtualRowByText('上游节点响应较慢'))).toBe(444)
    })
    expect(listContainer.style.height).toBe('479px')

    // 3. 再展开第 1 条（304px）：两条同时展开，第 2 条下移至 304px，第 3 条下移至 304 + 409 = 713px
    fireEvent.click(getRowToggleButton('接口请求被限流拦截'))
    await waitFor(() => {
      expect(parseTranslateY(getVirtualRowByText('接口请求被限流拦截'))).toBe(0)
      expect(parseTranslateY(getVirtualRowByText('长轮询拉取超时，稍后重试'))).toBe(304)
      expect(parseTranslateY(getVirtualRowByText('上游节点响应较慢'))).toBe(713)
    })
    expect(listContainer.style.height).toBe('748px')

    // 4. 收起第 1 条后：第 2 条回落到 35px，第 3 条回落到 444px
    fireEvent.click(getRowToggleButton('接口请求被限流拦截'))
    await waitFor(() => {
      expect(parseTranslateY(getVirtualRowByText('长轮询拉取超时，稍后重试'))).toBe(35)
      expect(parseTranslateY(getVirtualRowByText('上游节点响应较慢'))).toBe(444)
    })

    // 5. SSE 实时追加一条新 WARN 到顶部（seq=204）：新行保持 35px，原第 1 条（seq=202）保持 35px，原第 2 条（seq=201，仍处于展开态 409px）移至 70px，原第 3 条移至 70 + 409 = 479px
    expect(sseOnMessage).toBeTypeOf('function')
    await act(async () => {
      sseOnMessage?.({
        id: '204',
        event: 'log',
        data: JSON.stringify({
          seq: 204,
          ts_ms: 1760000004000,
          level: 'WARN',
          scope: 'system',
          msg: '新增实时告警事件',
          fields: { endpoint: 'https://example.com/live' },
        }),
      })
      await new Promise(resolve => setTimeout(resolve, 120))
    })

    await waitFor(() => {
      expect(screen.getByText('新增实时告警事件')).toBeTruthy()
      expect(parseTranslateY(getVirtualRowByText('新增实时告警事件'))).toBe(0)
      expect(parseTranslateY(getVirtualRowByText('接口请求被限流拦截'))).toBe(35)
      expect(parseTranslateY(getVirtualRowByText('长轮询拉取超时，稍后重试'))).toBe(70)
      expect(parseTranslateY(getVirtualRowByText('上游节点响应较慢'))).toBe(479)
    })
  })
})
