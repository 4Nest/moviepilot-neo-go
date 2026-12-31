import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { TooltipProvider, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { formatStorageLabel, formatStrmSourceLabel } from '@/lib/displayLabels'
import {
  isCloudStorageType,
  isSupportedStorageType,
  normalizeSupportedStorageType,
  supportsCloudOfflineDownload,
  supportsCloudRapidUpload,
} from './settingsTypes'
import { CloudGDriveAuthPanel } from './CloudGDriveAuthPanel'

describe('Google Drive 设置元数据与 CloudGDriveAuthPanel 回归测试', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('存储能力判定：gdrive 别名正确归一化，且不支持秒传与云端离线下载', () => {
    expect(normalizeSupportedStorageType('gdrive')).toBe('gdrive')
    expect(normalizeSupportedStorageType('googledrive')).toBe('gdrive')
    expect(normalizeSupportedStorageType('google_drive')).toBe('gdrive')
    expect(normalizeSupportedStorageType('GD')).toBe('gdrive')

    expect(isSupportedStorageType('gdrive')).toBe(true)
    expect(isCloudStorageType('gdrive')).toBe(true)

    expect(supportsCloudRapidUpload('u115')).toBe(true)
    expect(supportsCloudRapidUpload('u139')).toBe(true)
    expect(supportsCloudRapidUpload('guangya')).toBe(true)
    expect(supportsCloudRapidUpload('gdrive')).toBe(false)
    expect(supportsCloudRapidUpload('googledrive')).toBe(false)

    expect(supportsCloudOfflineDownload('u115')).toBe(true)
    expect(supportsCloudOfflineDownload('guangya')).toBe(true)
    expect(supportsCloudOfflineDownload('gdrive')).toBe(false)

    expect(formatStorageLabel('gdrive')).toBe('Google Drive')
    expect(formatStrmSourceLabel('gdrive')).toBe('Google Drive')
  })

  it('OAuth2/SA 池切换、代理/交付模式切换不泄露明文密钥，且 disconnect 后迟到测试响应不回写旧账号', async () => {
    let resolveSlowTest!: (v: unknown) => void
    let configured = true
    vi.spyOn(toast, 'success').mockImplementation(() => undefined as any)
    vi.spyOn(toast, 'error').mockImplementation(() => undefined as any)

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        if (!configured) return { configured: false }
        return {
          configured: true,
          healthy: true,
          auth_mode: 'oauth2',
          user_name: 'Alice Drive',
          user_email_masked: 'al***@example.com',
          unlimited: true,
          total: 0,
          used: 1024 * 1024 * 1024,
          used_format: '1.00 GB',
          config: {
            auth_mode: 'oauth2',
            client_id: 'demo-client-id.apps.googleusercontent.com',
            has_client_secret: true,
            has_refresh_token: true,
            service_account_count: 2,
            service_accounts_summary: [
              { client_email_masked: 'sa1***@proj.iam.gserviceaccount.com' },
              { client_email_masked: 'sa2***@proj.iam.gserviceaccount.com' },
            ],
            proxy_mode: 'custom',
            proxy_url_masked: 'http://user:***@127.0.0.1:7890',
            delivery_mode: 'proxy_stream',
            resolve_shortcuts: true,
          },
          sa_pool_status: { total: 2, available: 2, cooling: 0 },
        }
      }
      return {}
    }) as any)

    const postCalls: Array<{ url: string; body: any }> = []
    vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: any) => {
      postCalls.push({ url, body })
      if (url === 'cloud/gdrive/test') {
        return new Promise(resolve => {
          resolveSlowTest = resolve
        })
      }
      if (url === 'cloud/gdrive/disconnect') {
        configured = false
        return { success: true, message: '已断开 Google Drive' }
      }
      return { success: true }
    }) as any)

    const onCleared = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel
            open
            isNew={false}
            config={{}}
            onUpdateConfig={vi.fn()}
            onCleared={onCleared}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    // 脱敏邮箱与无限容量正确渲染，且绝不包含 NaN
    expect(await screen.findByText('al***@example.com')).toBeInTheDocument()
    expect(screen.getByText(/已用 1\.00 GB \/ 无限制/)).toBeInTheDocument()
    expect(document.body.textContent).not.toContain('NaN')

    // 切换至 Service Account 池模式，仅展示脱敏邮箱摘要
    fireEvent.click(screen.getByRole('radio', { name: 'Service Account 池' }))
    expect(await screen.findByText('sa1***@proj.iam.gserviceaccount.com')).toBeInTheDocument()
    expect(screen.getByText('sa2***@proj.iam.gserviceaccount.com')).toBeInTheDocument()

    // 切换至 Worker 302 交付模式，展示 HTTPS 模板与 HMAC 密钥输入框
    fireEvent.click(screen.getByRole('radio', { name: '外部 Worker 302 网关' }))
    expect(screen.getByPlaceholderText(/https:\/\/gd\.example\.com/)).toBeInTheDocument()

    // 发起慢测试连接 -> 不回传脱敏代理密码掩码与未修改的 client_secret/refresh_token
    fireEvent.click(screen.getByRole('button', { name: /测试连接/ }))
    await waitFor(() => {
      expect(typeof resolveSlowTest).toBe('function')
    })
    const testCall = postCalls.find(c => c.url === 'cloud/gdrive/test')
    expect(testCall).toBeTruthy()
    expect(testCall?.body?.client_secret).toBeUndefined()
    expect(testCall?.body?.refresh_token).toBeUndefined()
    expect(testCall?.body?.proxy_url).toBeUndefined()

    // 挂起期间断开连接 -> 中止测试并触发 onCleared
    fireEvent.click(screen.getByRole('button', { name: /断开连接/ }))
    fireEvent.click(screen.getByRole('button', { name: /确认断开并清除凭据/ }))
    await waitFor(() => {
      expect(onCleared).toHaveBeenCalledTimes(1)
    })

    // 迟到的旧测试响应到达，绝不能把旧账号信息回写到页面
    await act(async () => {
      resolveSlowTest({
        success: true,
        message: '连接正常',
        data: { configured: true, user_email_masked: 'ghost***@example.com' },
      })
      await Promise.resolve()
    })
    expect(screen.queryByText('ghost***@example.com')).toBeNull()
  })
})
