import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider } from '@/design-system'
import { api, ApiError } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { AdvancedSettingsModal } from './SettingModals'
import { NotificationTemplateDialog, getDefaultNotificationTemplates } from './NotificationTemplateDialog'
import SettingsPage from './SettingsPage'
import { SCRAPING_SECTIONS } from './settingsTypes'

describe('Batch 5C 设置与模板写入防覆写守卫回归', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    useAuthStore.setState({
      token: 'tok-admin',
      user: { id: 1, name: 'admin', is_superuser: true },
      hydrated: true,
    })
  })

  afterEach(() => {
    cleanup()
    useAuthStore.getState().resetSession()
  })

  it('[RC-10] AdvancedSettingsModal: ScrapingSwitchs 加载失败时展示错误与重试、禁用保存，重试成功后保留原策略并放行保存', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    })

    const serverPolicies = Object.fromEntries(
      SCRAPING_SECTIONS.flatMap(sec => sec.items.map((it, idx) => [it.key, idx % 2 === 0 ? 'skip' : 'overwrite'])),
    )

    const getSpy = vi
      .spyOn(api, 'get')
      .mockRejectedValueOnce(new ApiError('数据库连接超时', 500))
      .mockResolvedValueOnce({
        success: true,
        data: { value: serverPolicies },
      } as any)
    const onSave = vi.fn()

    render(
      <QueryClientProvider client={qc}>
        <AdvancedSettingsModal
          open
          initialTab="system"
          envData={{ ADVANCED_MODE: false }}
          onOpenChange={vi.fn()}
          onSave={onSave}
        />
      </QueryClientProvider>,
    )

    // 1. 加载失败时必须展示明确错误状态并禁用「保存并热生效」
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent(/刮削策略加载失败/)
    expect(alert).toHaveTextContent(/数据库连接超时/)

    const saveBtn = screen.getByRole('button', { name: /保存并热生效/ })
    expect(saveBtn).toBeDisabled()
    fireEvent.click(saveBtn)
    expect(onSave).not.toHaveBeenCalled()

    // 2. 点击「重试加载」恢复后，解除禁用并保留服务端已有 skip/overwrite 策略，绝不覆写为 missingOnly
    fireEvent.click(screen.getByRole('button', { name: /重试加载/ }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledTimes(2)
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
      expect(saveBtn).not.toBeDisabled()
    })

    fireEvent.click(screen.getByRole('switch', { name: '高阶专业模式' }))
    fireEvent.click(saveBtn)

    await waitFor(() => {
      expect(onSave).toHaveBeenCalledTimes(1)
    })
    const [envPayload, scrapingPayload] = onSave.mock.calls[0]
    expect(envPayload.ADVANCED_MODE).toBe(true)
    expect(scrapingPayload).toEqual(serverPolicies)
  })

  it('H20-R20-02 NotificationTemplateDialog: 加载远端模板失败时展示错误态、禁用保存且不发清空 rich_html 请求，重试成功后正常保存', async () => {
    const getSpy = vi
      .spyOn(api, 'get')
      .mockRejectedValueOnce(new ApiError('读取模板失败', 500))
      .mockResolvedValueOnce({
        success: true,
        data: {
          template_type: 'organizeSuccess',
          plain_template: "{'title': '{{ title_year }} 已入库'}",
          rich_html: '<p><b>自定义富文本 {{ title_year | e }}</b></p>',
          rich_is_generated: false,
        },
      } as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
      if (path === 'system/notification/template/validate') {
        return {
          success: true,
          data: { valid: true, plain_errors: [], rich_errors: [], warnings: [] },
        }
      }
      return { success: true, message: '模板保存成功', data: { raw_template: '{}' } }
    })

    const onOpenChange = vi.fn()
    render(
      <TooltipProvider>
        <NotificationTemplateDialog
          open
          templateType="organizeSuccess"
          fallbackTemplates={getDefaultNotificationTemplates()}
          onOpenChange={onOpenChange}
        />
      </TooltipProvider>,
    )

    // 1. 失败时保留错误态并阻塞保存与测试推送，绝不渲染空白模板并提交 rich_html: ''
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent(/通知模板详情加载失败/)
    expect(alert).toHaveTextContent(/读取模板失败/)
    expect(screen.queryByTestId('template-source-textarea')).not.toBeInTheDocument()

    const saveBtn = screen.getByRole('button', { name: '保存' })
    expect(saveBtn).toBeDisabled()
    expect(screen.getByRole('button', { name: '测试电影推送' })).toBeDisabled()
    fireEvent.click(saveBtn)
    expect(postSpy).not.toHaveBeenCalledWith('system/notification/template/organizeSuccess', expect.anything())

    // 2. 点击「重试加载」恢复后，完整回填远端自定义 rich_html 并放行保存
    fireEvent.click(screen.getByRole('button', { name: '重试加载' }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledTimes(2)
      expect(screen.getByTestId('template-source-textarea')).toBeInTheDocument()
      expect(saveBtn).not.toBeDisabled()
    })

    fireEvent.click(saveBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('system/notification/template/organizeSuccess', {
        plain_template: "{'title': '{{ title_year }} 已入库'}",
        rich_html: '<p><b>自定义富文本 {{ title_year | e }}</b></p>',
      })
    })
  })

  it('H20-R20-03 SettingsPage: 初始水合加载中（isPending）拦截全部写操作，防止以空数组或默认空密钥覆写生产配置', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    })

    // 模拟慢网络：system/env 与 system/settings/batch 尚未返回（处于 isPending）
    vi.spyOn(api, 'get').mockImplementation(() => new Promise(() => {}))
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <MemoryRouter initialEntries={['/settings?tab=system']}>
            <SettingsPage />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    // 1. 尝试在未水合前新增下载器并保存 -> 被 guardSettingWrite 拦截，绝不向后端发 POST，弹窗仍停留
    const addDlBtn = await screen.findByRole('button', { name: /添加下载器/ })
    fireEvent.click(addDlBtn)
    const dlNameInput = await screen.findByPlaceholderText('如：qB-Main')
    fireEvent.change(dlNameInput, { target: { value: 'Temp-qB' } })
    fireEvent.click(screen.getByRole('button', { name: /保存下载器/ }))

    await new Promise(resolve => setTimeout(resolve, 40))
    expect(postSpy).not.toHaveBeenCalledWith('system/setting/Downloaders', expect.anything())

    // 关闭下载器弹窗以便操作主页面基础设置表单
    fireEvent.click(screen.getByRole('button', { name: /取消/ }))
    const discardBtn = screen.queryByRole('button', { name: /放弃/ })
    if (discardBtn) fireEvent.click(discardBtn)

    // 2. 尝试在 envQ 未水合前修改站点访问域名并点「全部保存」 -> 被 guardSettingWrite 拦截
    const domainInput = await screen.findByLabelText('站点访问域名')
    fireEvent.change(domainInput, { target: { value: 'https://new.example.com' } })
    fireEvent.click(await screen.findByRole('button', { name: '全部保存' }))

    await new Promise(resolve => setTimeout(resolve, 60))
    expect(postSpy).not.toHaveBeenCalledWith('system/setting/Downloaders', expect.anything())
    expect(postSpy).not.toHaveBeenCalledWith('system/env', expect.anything())
    expect(postSpy).not.toHaveBeenCalled()
  })
})
