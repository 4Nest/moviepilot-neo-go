import { readFileSync } from 'node:fs'
import path from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { TooltipProvider, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { formatStorageLabel, formatStrmSourceLabel } from '@/lib/displayLabels'
import {
  type StorageConf,
  isCloudStorageType,
  isSupportedStorageType,
  normalizeSupportedStorageType,
  supportsCloudOfflineDownload,
  supportsCloudRapidUpload,
} from './settingsTypes'
import { CloudGDriveAuthPanel } from './CloudGDriveAuthPanel'
import { StorageModal } from './SettingModals'
import { StorageCard } from './SettingCards'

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

  it('GD-44: OAuth 弹窗不携带 noopener/noreferrer，保留 window.opener 使后端回调页 postMessage 正常送达', async () => {
    vi.spyOn(toast, 'success').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'info').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'error').mockImplementation(() => '' as never)

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        return {
          configured: false,
          config: { auth_mode: 'oauth2', client_id: 'cid-1', proxy_mode: 'inherit', delivery_mode: 'proxy_stream' },
        }
      }
      return {}
    }) as any)

    vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/oauth/url') {
        return {
          success: true,
          data: {
            auth_url: 'https://accounts.google.com/o/oauth2/v2/auth?client_id=cid-1&state=st-1',
            state: 'st-1',
            redirect_uri: 'http://127.0.0.1:3801/api/v1/cloud/gdrive/oauth/callback',
          },
        }
      }
      return { success: true }
    }) as any)

    const openedPopupRef: { current: { opener: Window | null; closed: boolean } | null } = { current: null }
    const openSpy = vi.spyOn(window, 'open').mockImplementation(((_url?: string, _target?: string, features?: string) => {
      const f = String(features || '').toLowerCase()
      const hasNoopener = f.includes('noopener') || f.includes('noreferrer')
      openedPopupRef.current = { opener: hasNoopener ? null : window, closed: false }
      return openedPopupRef.current as unknown as Window
    }) as any)

    const onAuthorized = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel
            open
            isNew={false}
            config={{}}
            onUpdateConfig={vi.fn()}
            onAuthorized={onAuthorized}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /生成并打开 Google 授权页/ }))
    await waitFor(() => expect(openSpy).toHaveBeenCalledTimes(1))

    const featuresArg = String(openSpy.mock.calls[0]?.[2] || '').toLowerCase()
    expect(featuresArg).not.toContain('noopener')
    expect(featuresArg).not.toContain('noreferrer')
    expect(openedPopupRef.current?.opener).toBe(window)

    // 提取后端回调脚本并在持有 opener 的弹窗上下文执行，验证 postMessage 送达并驱动同源完成回调
    const goSrc = readFileSync(
      path.resolve(__dirname, '../../../../internal/api/routes_cloud_gdrive.go'),
      'utf8',
    )
    const scriptMatch = goSrc.match(/<script>([\s\S]*?)<\/script>/)
    expect(scriptMatch).toBeTruthy()
    const scriptCode = scriptMatch![1].replace('%v', 'true').replace('%q', JSON.stringify(window.location.origin))
    const postMessageSpy = vi.fn((payload: unknown) => {
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: window.location.origin,
          data: payload,
          source: openedPopupRef.current as unknown as MessageEventSource,
        }),
      )
    })
    const fakeWindow = {
      opener: openedPopupRef.current?.opener ? { postMessage: postMessageSpy } : null,
      location: { origin: window.location.origin },
      close: vi.fn(),
    }
    const fn = new Function('window', scriptCode)
    act(() => {
      fn(fakeWindow)
    })

    expect(postMessageSpy).toHaveBeenCalledTimes(1)
    expect(postMessageSpy).toHaveBeenCalledWith(
      { type: 'mp-gdrive-oauth-done', ok: true },
      window.location.origin,
    )
    expect(toast.success).toHaveBeenCalledWith('Google Drive OAuth2 授权成功')
    expect(onAuthorized).toHaveBeenCalledTimes(1)
  })

  it('GD-45: OAuth postMessage 严格校验同源与弹窗 source，拒绝跨源与伪造来源消息', async () => {
    vi.spyOn(toast, 'success').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'info').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'error').mockImplementation(() => '' as never)
    vi.spyOn(api, 'get').mockImplementation((async () => ({
      configured: false,
      config: { auth_mode: 'oauth2', client_id: 'cid-1', proxy_mode: 'inherit' },
    })) as any)
    vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/oauth/url') {
        return { success: true, data: { auth_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=st-2', state: 'st-2' } }
      }
      return { success: true }
    }) as any)

    const validPopup = { closed: false } as unknown as Window
    const spoofedOtherWindow = { closed: false } as unknown as Window
    vi.spyOn(window, 'open').mockReturnValue(validPopup)

    const onAuthorized = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel
            open
            isNew={false}
            config={{}}
            onUpdateConfig={vi.fn()}
            onAuthorized={onAuthorized}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    await screen.findByDisplayValue('cid-1')

    // 1. 跨源伪造消息必须被静默丢弃
    act(() => {
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: 'https://evil-attacker.example',
          data: { type: 'mp-gdrive-oauth-done', ok: true },
        }),
      )
    })
    expect(toast.success).not.toHaveBeenCalledWith('Google Drive OAuth2 授权成功')
    expect(onAuthorized).not.toHaveBeenCalled()

    // 2. 打开授权弹窗后，来自非该弹窗的同源伪造消息也应被拒绝
    fireEvent.click(screen.getByRole('button', { name: /生成并打开 Google 授权页/ }))
    await waitFor(() => expect(window.open).toHaveBeenCalledTimes(1))
    act(() => {
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: window.location.origin,
          data: { type: 'mp-gdrive-oauth-done', ok: true },
          source: spoofedOtherWindow,
        }),
      )
    })
    expect(onAuthorized).not.toHaveBeenCalled()

    // 3. 来自同一授权弹窗的同源合法消息正常放行
    act(() => {
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: window.location.origin,
          data: { type: 'mp-gdrive-oauth-done', ok: true },
          source: validPopup,
        }),
      )
    })
    expect(toast.success).toHaveBeenCalledWith('Google Drive OAuth2 授权成功')
    expect(onAuthorized).toHaveBeenCalledTimes(1)
  })

  it('GD-46: 未水合与拉取失败时禁用保存并提供重试，且迟到 statusQ 响应绝不覆写用户在途编辑', async () => {
    vi.spyOn(toast, 'success').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'error').mockImplementation(() => '' as never)
    const postCalls: Array<{ url: string; body: any }> = []

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') return new Promise(() => {})
      return {}
    }) as any)
    vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: any) => {
      postCalls.push({ url, body })
      return { success: true }
    }) as any)

    // 1. statusQ 挂起未水合时，「保存并热生效」必须禁用
    const qc1 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const view1 = render(
      <QueryClientProvider client={qc1}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel open isNew={false} config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )
    const saveBtnPending = screen.getByRole('button', { name: '保存并热生效' })
    expect(saveBtnPending).toBeDisabled()
    fireEvent.click(saveBtnPending)
    expect(postCalls.some(c => c.url === 'cloud/gdrive/config')).toBe(false)
    view1.unmount()

    // 2. statusQ 请求失败时禁用保存并展示重试按钮，点击重试成功后恢复启用
    let shouldFail = true
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        if (shouldFail) throw new Error('network error')
        return {
          configured: false,
          config: { auth_mode: 'oauth2', client_id: '', proxy_mode: 'inherit', delivery_mode: 'proxy_stream' },
        }
      }
      return {}
    }) as any)

    const qc2 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const view2 = render(
      <QueryClientProvider client={qc2}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel open isNew config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )
    expect(await screen.findByRole('alert')).toHaveTextContent(/加载 Google Drive 当前配置失败/)
    expect(screen.getByRole('button', { name: '保存并热生效' })).toBeDisabled()

    shouldFail = false
    fireEvent.click(screen.getByRole('button', { name: /重试加载/ }))
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '保存并热生效' })).toBeEnabled()
    })
    view2.unmount()

    // 3. 父级 config 兜底水合后用户立即修改认证模式、Client ID 与 Root ID，迟到 statusQ 绝不覆写已编辑字段
    let resolveDelayedStatus!: (v: unknown) => void
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        return new Promise(resolve => {
          resolveDelayedStatus = resolve
        })
      }
      return {}
    }) as any)

    const qc3 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc3}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel
            open
            isNew={false}
            config={{ auth_mode: 'oauth2', client_id: 'initial-fallback-id', root_id: 'old-root' }}
            onUpdateConfig={vi.fn()}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    const clientIdInput = (await screen.findByPlaceholderText('xxxxx.apps.googleusercontent.com')) as HTMLInputElement
    await waitFor(() => expect(clientIdInput.value).toBe('initial-fallback-id'))
    fireEvent.change(clientIdInput, { target: { value: 'user-typed-during-fetch' } })
    const rootInput = screen.getByPlaceholderText(/留空表示整盘根/) as HTMLInputElement
    fireEvent.change(rootInput, { target: { value: 'user-edited-root' } })
    fireEvent.click(screen.getByRole('radio', { name: 'Service Account 池' }))

    await act(async () => {
      resolveDelayedStatus({
        configured: true,
        healthy: true,
        config: {
          auth_mode: 'oauth2',
          client_id: 'server-stale-id',
          drive_id: 'server-drive',
          root_id: 'server-old-root',
          proxy_mode: 'inherit',
          delivery_mode: 'proxy_stream',
          resolve_shortcuts: true,
        },
      })
    })

    // 等待权威水合真正完成（保存按钮解锁且未修改字段 drive_id 完成回填），再断言已修改字段全部保留用户值
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '保存并热生效' })).toBeEnabled()
      expect((screen.getByPlaceholderText(/留空为个人盘/) as HTMLInputElement).value).toBe('server-drive')
    })
    expect(screen.getByRole('radio', { name: 'Service Account 池' })).toHaveAttribute('aria-checked', 'true')
    expect((screen.getByPlaceholderText(/留空表示整盘根/) as HTMLInputElement).value).toBe('user-edited-root')
    // 切回 OAuth2 检查 clientId 亦保持用户输入未被覆盖
    fireEvent.click(screen.getByRole('radio', { name: 'OAuth 2.0 授权' }))
    expect((screen.getByPlaceholderText('xxxxx.apps.googleusercontent.com') as HTMLInputElement).value).toBe(
      'user-typed-during-fetch',
    )
  })

  it('GD-47: 面板输入实时同步 StorageModal draft 与脏守卫，保存热生效同步 baseline 与 proxy_url 防回滚，且敏感字段支持底部保存联动', async () => {
    vi.spyOn(toast, 'success').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'error').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'info').mockImplementation(() => '' as never)

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        return {
          configured: true,
          healthy: true,
          config: {
            auth_mode: 'oauth2',
            client_id: 'old-cid',
            drive_id: '',
            root_id: 'old-root',
            proxy_mode: 'custom',
            proxy_url_masked: 'http://127.0.0.1:7890',
            delivery_mode: 'proxy_stream',
            resolve_shortcuts: true,
          },
        }
      }
      return null
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: any) => {
      if (url === 'cloud/gdrive/config') {
        return {
          success: true,
          message: 'Google Drive 配置已保存并热生效',
          data: { proxy_url_masked: body?.proxy_url ?? 'http://127.0.0.1:7890' },
        }
      }
      return { success: true }
    }) as any)

    const onSave = vi.fn<(next: StorageConf) => void>()
    const onOpenChange = vi.fn<(open: boolean) => void>()

    const qc1 = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const view1 = render(
      <QueryClientProvider client={qc1}>
        <TooltipProvider delayDuration={0}>
          <StorageModal
            open
            isNew={false}
            storageScope="cloud"
            initial={{
              type: 'gdrive',
              name: 'Google Drive',
              config: {
                auth_mode: 'oauth2',
                client_id: 'old-cid',
                root_id: 'old-root',
                proxy_mode: 'custom',
                proxy_url: 'http://127.0.0.1:7890',
              },
            }}
            onOpenChange={onOpenChange}
            onSave={onSave}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    const dialog = await screen.findByRole('dialog')
    const clientIdInput = within(dialog).getByPlaceholderText('xxxxx.apps.googleusercontent.com') as HTMLInputElement
    const rootInput = within(dialog).getByPlaceholderText(/留空表示整盘根/) as HTMLInputElement
    const proxyInput = (await within(dialog).findByDisplayValue('http://127.0.0.1:7890')) as HTMLInputElement
    await waitFor(() => expect(clientIdInput.value).toBe('old-cid'))

    // 1. 编辑面板字段：立即标脏（取消触发未保存确认），且点击底部「保存存储」完整带出新值
    fireEvent.change(clientIdInput, { target: { value: 'new-edited-cid' } })
    fireEvent.change(rootInput, { target: { value: 'new-edited-root' } })

    fireEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(await screen.findByText('放弃未保存的更改？')).toBeInTheDocument()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
    fireEvent.click(screen.getByRole('button', { name: '继续编辑' }))
    await waitFor(() => expect(screen.queryByText('放弃未保存的更改？')).toBeNull())

    fireEvent.click(within(dialog).getByRole('button', { name: /保存存储/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    expect(onSave.mock.calls[0][0].config?.client_id).toBe('new-edited-cid')
    expect(onSave.mock.calls[0][0].config?.root_id).toBe('new-edited-root')

    // 2. 修改代理 URL 后点击面板「保存并热生效」：同步刷新 baseline 与 draft.config.proxy_url
    fireEvent.change(proxyInput, { target: { value: 'http://127.0.0.1:7891' } })
    fireEvent.click(within(dialog).getByRole('button', { name: '保存并热生效' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/gdrive/config',
        expect.objectContaining({ proxy_url: 'http://127.0.0.1:7891' }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })
    await waitFor(() => {
      expect(toast.success).toHaveBeenCalledWith('Google Drive 配置已保存并热生效')
    })

    // 刚保存成功后点「取消」不应再被未保存拦截
    fireEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(screen.queryByText('放弃未保存的更改？')).toBeNull()
    expect(onOpenChange).toHaveBeenCalledWith(false)

    // 二次点击底部「保存存储」提交的新 proxy_url 必须为 7891 而非回滚为旧代理 7890
    onSave.mockClear()
    fireEvent.click(within(dialog).getByRole('button', { name: /保存存储/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    expect(onSave.mock.calls[0][0].config?.proxy_url).toBe('http://127.0.0.1:7891')

    // 3. 仅填写纯敏感字段（Client Secret）时：取消触发未保存拦截，点击底部「保存存储」自动联动提交 cloud/gdrive/config
    onOpenChange.mockClear()
    onSave.mockClear()
    postSpy.mockClear()
    const secretInput = within(dialog).getByPlaceholderText('GOCSPX-...') as HTMLInputElement
    fireEvent.change(secretInput, { target: { value: 'GOCSPX-brand-new-secret' } })

    fireEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(await screen.findByText('放弃未保存的更改？')).toBeInTheDocument()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
    fireEvent.click(screen.getByRole('button', { name: '继续编辑' }))
    await waitFor(() => expect(screen.queryByText('放弃未保存的更改？')).toBeNull())

    fireEvent.click(within(dialog).getByRole('button', { name: /保存存储/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/gdrive/config',
        expect.objectContaining({ client_secret: 'GOCSPX-brand-new-secret' }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
      expect(onSave).toHaveBeenCalledTimes(1)
    })
    view1.unmount()

    // 4. 服务端返回脱敏代理掩码（http://user:****@127.0.0.1:7890）时，修改其他字段并保存绝不把掩码写回 draft.config.proxy_url
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'cloud/gdrive/status') {
        return {
          configured: true,
          healthy: true,
          config: {
            auth_mode: 'oauth2',
            client_id: 'cid-mask',
            root_id: 'root-mask',
            proxy_mode: 'custom',
            proxy_url_masked: 'http://user:****@127.0.0.1:7890',
            delivery_mode: 'proxy_stream',
            resolve_shortcuts: true,
          },
        }
      }
      return null
    }) as any)
    postSpy.mockClear()
    const onSaveMask = vi.fn<(next: StorageConf) => void>()
    const qcMask = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qcMask}>
        <TooltipProvider delayDuration={0}>
          <StorageModal
            open
            isNew={false}
            storageScope="cloud"
            initial={{
              type: 'gdrive',
              name: 'Google Drive',
              config: {
                client_id: 'cid-mask',
                root_id: 'root-mask',
                proxy_mode: 'custom',
                proxy_url: 'http://user:real-pass@127.0.0.1:7890',
              },
            }}
            onOpenChange={vi.fn()}
            onSave={onSaveMask}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )
    const maskDialog = await screen.findByRole('dialog')
    await within(maskDialog).findByDisplayValue('http://user:****@127.0.0.1:7890')
    fireEvent.change(within(maskDialog).getByPlaceholderText(/留空表示整盘根/), {
      target: { value: 'root-mask-updated' },
    })
    fireEvent.click(within(maskDialog).getByRole('button', { name: '保存并热生效' }))
    await waitFor(() => expect(postSpy).toHaveBeenCalledTimes(1))
    expect((postSpy.mock.calls[0][1] as Record<string, unknown> | undefined)?.proxy_url).toBeUndefined()

    fireEvent.click(within(maskDialog).getByRole('button', { name: /保存存储/ }))
    expect(onSaveMask).toHaveBeenCalledTimes(1)
    expect(onSaveMask.mock.calls[0][0].config?.proxy_url).toBe('http://user:real-pass@127.0.0.1:7890')
    expect(onSaveMask.mock.calls[0][0].config?.root_id).toBe('root-mask-updated')
  })

  it('GD-48: disconnectMut 递增代际并中止在途异步请求，清空全部旧账号字段且丢弃迟到响应', async () => {
    vi.spyOn(toast, 'success').mockImplementation(() => '' as never)
    vi.spyOn(toast, 'error').mockImplementation(() => '' as never)

    let resolveSlowDrives!: (v: unknown) => void
    let resolveSlowExchange!: (v: unknown) => void
    let drivesSignal: AbortSignal | undefined
    let exchangeSignal: AbortSignal | undefined
    let configured = true

    vi.spyOn(api, 'get').mockImplementation((async (url: string, _params?: any, opts?: any) => {
      if (url === 'cloud/gdrive/status') {
        if (!configured) {
          return {
            configured: false,
            healthy: false,
            config: {
              auth_mode: 'oauth2',
              client_id: '',
              drive_id: '',
              root_id: '',
              proxy_mode: 'inherit',
              delivery_mode: 'proxy_stream',
              resolve_shortcuts: true,
            },
          }
        }
        return {
          configured: true,
          healthy: true,
          user_email_masked: 'acct-a***@example.com',
          config: {
            auth_mode: 'oauth2',
            client_id: 'acct-a-cid',
            has_client_secret: true,
            has_refresh_token: true,
            drive_id: 'drv-a',
            root_id: 'root-a',
            proxy_mode: 'custom',
            proxy_url_masked: 'http://127.0.0.1:7890',
            delivery_mode: 'worker_302',
            worker_url_template: 'https://gd.example.com/dl/{file_id}',
            resolve_shortcuts: false,
          },
        }
      }
      if (url === 'cloud/gdrive/drives') {
        drivesSignal = opts?.signal
        return new Promise(resolve => {
          resolveSlowDrives = resolve
        })
      }
      return {}
    }) as any)

    vi.spyOn(api, 'post').mockImplementation((async (url: string, _body?: any, opts?: any) => {
      if (url === 'cloud/gdrive/oauth/exchange') {
        exchangeSignal = opts?.signal
        return new Promise(resolve => {
          resolveSlowExchange = resolve
        })
      }
      if (url === 'cloud/gdrive/disconnect') {
        configured = false
        return { success: true, message: '已断开 Google Drive' }
      }
      return { success: true }
    }) as any)

    const onAuthorized = vi.fn()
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
            onAuthorized={onAuthorized}
            onCleared={onCleared}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('acct-a***@example.com')).toBeInTheDocument()
    await waitFor(() => {
      expect((screen.getByPlaceholderText('xxxxx.apps.googleusercontent.com') as HTMLInputElement).value).toBe(
        'acct-a-cid',
      )
    })

    // 挂起拉取共享盘与换取授权码请求
    fireEvent.click(screen.getByRole('button', { name: /拉取共享云端硬盘/ }))
    const codeInput = screen.getByPlaceholderText(/4\/0A/)
    fireEvent.change(codeInput, { target: { value: '4/0A-late-code' } })
    fireEvent.click(screen.getByRole('button', { name: '换取' }))

    await waitFor(() => {
      expect(typeof resolveSlowDrives).toBe('function')
      expect(typeof resolveSlowExchange).toBe('function')
    })

    // 发起断开连接：在途 AbortSignal 全部被中止，旧账号表单字段全部重置清空
    fireEvent.click(screen.getByRole('button', { name: /断开连接/ }))
    fireEvent.click(screen.getByRole('button', { name: /确认断开并清除凭据/ }))
    await waitFor(() => {
      expect(onCleared).toHaveBeenCalledTimes(1)
    })

    expect(drivesSignal?.aborted).toBe(true)
    expect(exchangeSignal?.aborted).toBe(true)
    await waitFor(() => {
      expect(screen.getByText('未授权')).toBeInTheDocument()
    })
    expect((screen.getByPlaceholderText('xxxxx.apps.googleusercontent.com') as HTMLInputElement).value).toBe('')
    expect((screen.getByPlaceholderText(/留空表示整盘根/) as HTMLInputElement).value).toBe('')
    expect((screen.getByPlaceholderText(/留空为个人盘/) as HTMLInputElement).value).toBe('')
    expect((screen.getByPlaceholderText(/4\/0A/) as HTMLInputElement).value).toBe('')

    // 强行 resolve 迟到响应：必须全部丢弃，不得回写共享盘列表或触发 onAuthorized
    await act(async () => {
      resolveSlowDrives({
        success: true,
        data: [{ id: 'drv-ghost', name: 'Ghost Shared Drive' }],
      })
      resolveSlowExchange({
        success: true,
        message: 'Google Drive 授权已完成',
      })
      await Promise.resolve()
      await Promise.resolve()
    })

    expect(onAuthorized).not.toHaveBeenCalled()
    expect(screen.queryByRole('combobox')).toBeNull()
  })

  it('轻观察：StorageCard 对 Google Drive 无限容量（含 used=0）显示「已用 0 B / 无限制」而非「已就绪」', () => {
    const view1 = render(
      <TooltipProvider delayDuration={0}>
        <StorageCard
          storage={{ type: 'gdrive', name: 'GD 团队盘', config: { auth_mode: 'service_account' } }}
          usage={{ total: 0, used: 0, unlimited: true }}
          account={{ user_name: 'Team SA' }}
          onEdit={vi.fn()}
          onDelete={vi.fn()}
        />
      </TooltipProvider>,
    )
    expect(screen.getByText('已用 0 B / 无限制')).toBeInTheDocument()
    expect(screen.queryByText('已就绪')).toBeNull()
    view1.unmount()

    // 即使未显式传 unlimited，只要 usage.total === 0 仍安全显示已用 0 B / 无限制
    render(
      <TooltipProvider delayDuration={0}>
        <StorageCard
          storage={{ type: 'gdrive', name: 'GD 新盘', config: { client_id: 'cid-1' } }}
          usage={{ total: 0, used: 0 }}
          onEdit={vi.fn()}
          onDelete={vi.fn()}
        />
      </TooltipProvider>,
    )
    expect(screen.getByText('已用 0 B / 无限制')).toBeInTheDocument()
  })

  it('布局回归：CloudGDriveAuthPanel 在 StorageModal 两列栅格中声明 sm:col-span-2 铺满整宽', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({
      configured: false,
      healthy: false,
      config: { auth_mode: 'oauth2', proxy_mode: 'inherit', delivery_mode: 'proxy_stream', resolve_shortcuts: true },
    } as any)
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { container } = render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <CloudGDriveAuthPanel open isNew config={{}} onUpdateConfig={vi.fn()} />
        </TooltipProvider>
      </QueryClientProvider>,
    )
    await screen.findByText('Google Drive 原生直连与代理流')
    const rootEl = container.firstElementChild as HTMLElement | null
    expect(rootEl).not.toBeNull()
    expect(rootEl?.className).toContain('sm:col-span-2')
  })
})
