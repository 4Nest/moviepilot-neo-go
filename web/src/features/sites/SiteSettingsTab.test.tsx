import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { api } from '@/lib/api/client'
import { SiteSettingsTab } from './SiteSettingsTab'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {},
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
    delete: vi.fn(),
  },
}))

describe('H20-R19-04: SiteSettingsTab 按卡片独立脏保护，跨卡片保存不覆写兄弟卡片未保存编辑', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    cleanup()
  })

  it('保存 CookieCloud 卡片触发 refetch 后，保留站点健康与熔断保护卡片未保存的熔断阈值草稿', async () => {
    let envData = {
      COOKIECLOUD_ENABLE_LOCAL: false,
      COOKIECLOUD_HOST: 'https://cc.old.example',
      COOKIECLOUD_KEY: 'old-key',
      COOKIECLOUD_PASSWORD: 'old-password',
      COOKIECLOUD_INTERVAL: 1440,
      COOKIECLOUD_ONLY_ON_INVALID: true,
    }
    let siteNetData = {
      cookiecloud_enable_local: false,
      cookiecloud_only_on_invalid: true,
      sentinel_fail_threshold: 3,
      site_health_alert_enabled: true,
      site_message_enabled: false,
      site_message_interval: 30,
    }

    let siteNetGetCount = 0
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === 'site/auth') return { enabled: false }
      if (path === 'system/env') return { data: { ...envData } }
      if (path === 'system/setting/SiteNetwork') {
        siteNetGetCount += 1
        return { ...siteNetData }
      }
      return {}
    })

    vi.mocked(api.post).mockImplementation(async (path: string, body: any) => {
      if (path === 'system/env') {
        envData = {
          ...envData,
          COOKIECLOUD_ENABLE_LOCAL: body.COOKIECLOUD_ENABLE_LOCAL,
          COOKIECLOUD_HOST: body.COOKIECLOUD_HOST,
          COOKIECLOUD_KEY: body.COOKIECLOUD_KEY,
        }
        return { success: true }
      }
      if (path === 'system/setting/SiteNetwork') {
        siteNetData = {
          ...siteNetData,
          cookiecloud_enable_local: body.cookiecloud_enable_local,
          cookiecloud_only_on_invalid: body.cookiecloud_only_on_invalid,
        }
        return { success: true }
      }
      return { success: true }
    })

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    })

    render(
      <QueryClientProvider client={qc}>
        <SiteSettingsTab
          stats={[]}
          onTriggerCookieCloudSync={vi.fn()}
          cookieCloudSyncing={false}
        />
      </QueryClientProvider>,
    )

    const hostInput = (await screen.findByLabelText('服务地址')) as HTMLInputElement
    await waitFor(() => expect(hostInput.value).toBe('https://cc.old.example'))
    const thresholdInput = screen.getByLabelText('连续失败熔断阈值') as HTMLInputElement
    expect(thresholdInput.value).toBe('3')

    // 1. 先在兄弟卡片（站点健康与熔断保护）修改熔断阈值为 9（未保存）
    fireEvent.change(thresholdInput, { target: { value: '9' } })
    expect(thresholdInput.value).toBe('9')

    // 2. 在 CookieCloud 同步卡片切换本地开关并点击 CookieCloud 卡片独立保存按钮
    const localSwitch = screen.getByRole('switch', { name: /启用内置本地 CookieCloud 服务/ })
    fireEvent.click(localSwitch)
    const saveBtns = screen.getAllByRole('button', { name: '保存' })
    fireEvent.click(saveBtns[0])

    // 3. 等待保存与 refetch 完成
    await waitFor(() => {
      expect(vi.mocked(api.post)).toHaveBeenCalledWith(
        'system/setting/SiteNetwork',
        expect.objectContaining({ cookiecloud_enable_local: true }),
      )
      expect(siteNetGetCount).toBeGreaterThanOrEqual(2)
    })

    // 4. 断言兄弟卡片未保存的熔断阈值草稿 9 未被 refetch 覆写回 3
    expect(thresholdInput.value).toBe('9')
  })

  it('保存站点健康与熔断保护卡片触发 refetch 后，保留 CookieCloud 卡片未保存的服务地址草稿', async () => {
    const envData = {
      COOKIECLOUD_ENABLE_LOCAL: false,
      COOKIECLOUD_HOST: 'https://cc.old.example',
      COOKIECLOUD_KEY: 'old-key',
      COOKIECLOUD_PASSWORD: 'old-password',
      COOKIECLOUD_INTERVAL: 1440,
      COOKIECLOUD_ONLY_ON_INVALID: true,
    }
    let siteNetData = {
      cookiecloud_enable_local: false,
      cookiecloud_only_on_invalid: true,
      sentinel_fail_threshold: 3,
      site_health_alert_enabled: true,
      site_message_enabled: false,
      site_message_interval: 30,
    }

    let siteNetGetCount = 0
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === 'site/auth') return { enabled: false }
      if (path === 'system/env') return { data: { ...envData } }
      if (path === 'system/setting/SiteNetwork') {
        siteNetGetCount += 1
        return { ...siteNetData }
      }
      return {}
    })

    vi.mocked(api.post).mockImplementation(async (path: string, body: any) => {
      if (path === 'system/setting/SiteNetwork') {
        siteNetData = {
          ...siteNetData,
          sentinel_fail_threshold: body.sentinel_fail_threshold,
        }
        return { success: true }
      }
      return { success: true }
    })

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    })

    render(
      <QueryClientProvider client={qc}>
        <SiteSettingsTab
          stats={[]}
          onTriggerCookieCloudSync={vi.fn()}
          cookieCloudSyncing={false}
        />
      </QueryClientProvider>,
    )

    const hostInput = (await screen.findByLabelText('服务地址')) as HTMLInputElement
    await waitFor(() => expect(hostInput.value).toBe('https://cc.old.example'))
    const thresholdInput = screen.getByLabelText('连续失败熔断阈值') as HTMLInputElement

    // 1. 先在 CookieCloud 卡片修改服务地址（未保存）
    fireEvent.change(hostInput, { target: { value: 'https://cc.draft.example' } })
    expect(hostInput.value).toBe('https://cc.draft.example')

    // 2. 在熔断保护卡片修改阈值并点击该卡片独立保存按钮
    fireEvent.change(thresholdInput, { target: { value: '7' } })
    const saveBtns = screen.getAllByRole('button', { name: '保存' })
    fireEvent.click(saveBtns[1])

    await waitFor(() => {
      expect(vi.mocked(api.post)).toHaveBeenCalledWith(
        'system/setting/SiteNetwork',
        expect.objectContaining({ sentinel_fail_threshold: 7 }),
      )
      expect(siteNetGetCount).toBeGreaterThanOrEqual(2)
    })

    // 3. CookieCloud 卡片未保存的服务地址草稿与熔断阈值新值均完整保留
    expect(hostInput.value).toBe('https://cc.draft.example')
    expect(thresholdInput.value).toBe('7')
  })
})
