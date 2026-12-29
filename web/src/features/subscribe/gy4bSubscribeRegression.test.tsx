import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

const apiGetMock = vi.fn()
const apiPostMock = vi.fn()
const apiPutMock = vi.fn()

vi.mock('@/lib/api/client', () => ({
  api: {
    get: (...args: unknown[]) => apiGetMock(...args),
    post: (...args: unknown[]) => apiPostMock(...args),
    put: (...args: unknown[]) => apiPutMock(...args),
    delete: vi.fn(async () => ({ success: true })),
  },
  apiRequest: vi.fn(),
}))

import { SubscribeFormDialog } from '@/features/subscribe/SubscribeFormDialog'

describe('GY-4B SubscribeFormDialog 多版本路径选择器存储一致性正向回归', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    apiGetMock.mockImplementation(async (url: string) => {
      if (url.startsWith('system/setting/')) return { success: true, data: { value: [] } }
      return []
    })
    apiPostMock.mockImplementation(async (url: string, payload?: Record<string, unknown>) => {
      if (url === 'storage/list') {
        if (payload?.storage === 'guangya') {
          return [{ storage: 'guangya', type: 'dir', name: '光鸭子目录', path: '/光鸭子目录' }]
        }
        return [{ storage: 'local', type: 'dir', name: '本地下载', path: '/本地下载' }]
      }
      return { success: true, message: 'ok', data: {} }
    })
    apiPutMock.mockResolvedValue({ success: true, message: 'ok' })
  })

  afterEach(() => {
    cleanup()
  })

  it('GY-69: 光鸭订阅多版本路径选择器锁定当前订阅存储 guangya，禁止跨存储切换导致路径错配', async () => {
    const subscribe = {
      id: 9,
      name: '测试剧集',
      year: '2025',
      type: '电视剧',
      tmdbid: 12345,
      season: 1,
      target_storage: 'guangya',
      save_path: '/光鸭子目录/剧集',
      version_mode: 'all',
      version_rules: [
        {
          id: 'v1',
          version_id: 'v1',
          name: '蓝光版',
          enabled: true,
          save_path: null,
          release_group: '',
          filter_groups: [],
          sites: [],
        },
      ],
    }

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <SubscribeFormDialog open onOpenChange={() => {}} subscribe={subscribe as never} />
      </QueryClientProvider>,
    )

    const versionTabLabel = await screen.findByText('多版本')
    fireEvent.click(versionTabLabel.closest('button') || versionTabLabel)

    const browseBtn = await screen.findByRole('button', { name: /为版本 .* 选择保存路径/ })
    fireEvent.click(browseBtn)

    const pickerDialog = await screen.findByRole('dialog', { name: /选择版本独立保存路径/ })
    // 多版本路径选择器已锁定至当前订阅存储，不再提供跨存储切换下拉框
    expect(within(pickerDialog).queryByRole('combobox')).toBeNull()

    fireEvent.click(await within(pickerDialog).findByRole('button', { name: '选择目录 光鸭子目录' }))
    fireEvent.click(within(pickerDialog).getByRole('button', { name: '选择此目录' }))

    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /选择版本独立保存路径/ })).toBeNull()
    })

    const versionPathInput = (await screen.findByLabelText('独立保存路径')) as HTMLInputElement
    expect(versionPathInput.value).toBe('/光鸭子目录')

    fireEvent.click(await screen.findByRole('button', { name: '保存修改' }))

    await waitFor(() => expect(apiPutMock.mock.calls.length).toBeGreaterThan(0))
    const payload = apiPutMock.mock.calls[0][1] as {
      target_storage?: string
      version_rules?: Array<{ save_path?: string | null }>
    }
    expect(payload.target_storage).toBe('guangya')
    expect(payload.version_rules?.[0]?.save_path).toBe('/光鸭子目录')
  })
})
