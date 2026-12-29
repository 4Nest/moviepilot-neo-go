import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'

const apiGetMock = vi.fn()
let gyHealthy = false

vi.mock('@/lib/api/client', () => ({
  api: {
    get: (...args: unknown[]) => apiGetMock(...args),
    post: vi.fn(async () => ({ success: true })),
  },
  apiRequest: vi.fn(),
}))

import { ShortcutModalsHost } from '@/app/ShortcutModals'

describe('GY-60 系统健康弹窗光鸭状态同步刷新回归测试', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    gyHealthy = false
    apiGetMock.mockImplementation(async (url: string) => {
      if (url === 'dashboard/system') {
        return { version: 'v-test', go_version: 'go1.27', os: 'darwin', arch: 'arm64', uptime_seconds: 60 }
      }
      if (url === 'cloud/guard') return { tripped: false }
      if (url === 'cloud/139/status') return { configured: true, logged_in: true, expired: false }
      if (url === 'cloud/guangya/status') return { configured: true, healthy: gyHealthy, user_name: 'gy-user' }
      return {}
    })
  })

  afterEach(() => {
    cleanup()
  })

  it('点击系统健康弹窗刷新按钮同步重新拉取光鸭状态并更新 UI 为已授权正常', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/']}>
          <ShortcutModalsHost activeModal="health" onClose={() => {}} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByText('凭据异常或待重登')
    expect(apiGetMock.mock.calls.filter(([url]) => url === 'cloud/guangya/status')).toHaveLength(1)

    gyHealthy = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))

    await waitFor(() => {
      expect(apiGetMock.mock.calls.filter(([url]) => url === 'cloud/guangya/status').length).toBeGreaterThanOrEqual(2)
    })

    const gyLabel = screen.getByText('光鸭云盘（guangya）连通态')
    await waitFor(() => {
      expect(gyLabel.parentElement?.textContent).toContain('已授权正常')
    })
  })
})
