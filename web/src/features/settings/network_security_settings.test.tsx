import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { AdvancedSettingsModal } from './SettingModals'

describe('网络代理与 SSRF 安全策略可视化配置面板', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('支持水合 NO_PROXY 与 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES、一键追加常用网段、拦截全通网段并提示回环风险', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({} as any)
    const onSave = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <AdvancedSettingsModal
            open
            initialTab="network"
            envData={{
              PROXY_HOST: 'http://127.0.0.1:7890',
              NO_PROXY: 'localhost',
              GITHUB_PROXY: '',
              IMAGE_PROXY_ALLOWED_PRIVATE_RANGES: ['100.64.0.0/10'],
              SECURITY_IMAGE_DOMAINS: ['image.tmdb.org'],
            }}
            onOpenChange={vi.fn()}
            onSave={onSave}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    const noProxyInput = (await screen.findByLabelText(/代理跳过列表/)) as HTMLInputElement
    const rangesInput = screen.getByLabelText(/SSRF 内网 \/ FakeIP 放行网段/) as HTMLInputElement
    expect(noProxyInput.value).toBe('localhost')
    expect(rangesInput.value).toBe('100.64.0.0/10')

    // 1. 点击一键追加 Clash IPv4 FakeIP 与局域网 NO_PROXY（自动去重）
    fireEvent.click(screen.getByRole('button', { name: /Clash \/ Mihomo IPv4 FakeIP/ }))
    expect(rangesInput.value).toBe('100.64.0.0/10, 198.18.0.0/15')

    fireEvent.click(screen.getByRole('button', { name: /Clash \/ Mihomo IPv6 FakeIP/ }))
    expect(rangesInput.value).toBe('100.64.0.0/10, 198.18.0.0/15, fc00::/18')

    fireEvent.click(screen.getByRole('button', { name: /填入局域网常用/ }))
    expect(noProxyInput.value).toBe('localhost, 127.0.0.1, 192.168.0.0/16, 10.0.0.0/8, .local')

    // 2. 输入全通网段 0.0.0.0/0 -> 显示错误提示并禁用保存按钮
    fireEvent.change(rangesInput, { target: { value: '0.0.0.0/0' } })
    expect(screen.getByText(/禁止配置全通网段/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /保存并热生效/ })).toBeDisabled()

    // 3. 输入回环地址 ::1/128 -> 显示黄色风险提醒（仍允许专家保存，但明确引导优先用全局代理）
    fireEvent.change(rangesInput, { target: { value: '::1/128' } })
    expect(screen.getByText(/检测到本机回环地址/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /保存并热生效/ })).toBeEnabled()

    // 4. 恢复合法网段并保存 -> 输出标准化的数组与逗号字符串载荷
    fireEvent.change(rangesInput, { target: { value: '198.18.0.0/15, 100.64.0.0/10' } })
    fireEvent.click(screen.getByRole('button', { name: /保存并热生效/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const [envPatch] = onSave.mock.calls[0]
    expect(envPatch.PROXY_HOST).toBe('http://127.0.0.1:7890')
    expect(envPatch.NO_PROXY).toBe('localhost,127.0.0.1,192.168.0.0/16,10.0.0.0/8,.local')
    expect(envPatch.IMAGE_PROXY_ALLOWED_PRIVATE_RANGES).toEqual(['198.18.0.0/15', '100.64.0.0/10'])
    expect(envPatch.SECURITY_IMAGE_DOMAINS).toEqual(['image.tmdb.org'])
  })

  it('兼容字符串化 JSON 数组格式回显（如 ["198.18.0.0/15"]）不阻断其他分页保存，并在跨分页校验失败时明确提示与一键跳转', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({} as any)
    const onSave = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })

    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <AdvancedSettingsModal
            open
            initialTab="system"
            envData={{
              ADVANCED_MODE: false,
              NO_PROXY: '["localhost", "127.0.0.1"]',
              IMAGE_PROXY_ALLOWED_PRIVATE_RANGES: '["198.18.0.0/15"]',
              SECURITY_IMAGE_DOMAINS: '["image.tmdb.org"]',
            }}
            onOpenChange={vi.fn()}
            onSave={onSave}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    )

    // 1. JSON 字符串数组自动解包，待刮削配置加载完成后系统分页保存按钮应可用
    const saveBtn = await screen.findByRole('button', { name: /保存并热生效/ })
    await waitFor(() => expect(saveBtn).toBeEnabled())

    // 2. 切到网络分页确认已展平为纯文本，且粘贴 JSON 数组字符串同样被安全兼容
    fireEvent.click(screen.getByRole('button', { name: '网络' }))
    const rangesInput = (await screen.findByLabelText(/SSRF 内网 \/ FakeIP 放行网段/)) as HTMLInputElement
    expect(rangesInput.value).toBe('198.18.0.0/15')

    fireEvent.change(rangesInput, { target: { value: '["198.18.0.0/15", "fc00::/18"]' } })
    expect(screen.getByRole('button', { name: /保存并热生效/ })).toBeEnabled()

    // 3. 输入非法网段后切回系统分页 -> 左侧网络导航显示错误标记，底栏给出可点击跳转提示
    fireEvent.change(rangesInput, { target: { value: 'invalid-cidr' } })
    expect(screen.getByRole('button', { name: /保存并热生效/ })).toBeDisabled()

    fireEvent.click(screen.getByRole('button', { name: '系统' }))
    expect(screen.getByLabelText('网络分页存在配置错误')).toBeInTheDocument()
    const jumpBtn = screen.getByRole('button', { name: /「网络」分页存在格式错误，点击前往修正/ })
    expect(jumpBtn).toBeInTheDocument()

    // 4. 点击底栏错误提示自动跳回网络分页，修正后保存成功
    fireEvent.click(jumpBtn)
    const rangesInputAgain = (await screen.findByLabelText(/SSRF 内网 \/ FakeIP 放行网段/)) as HTMLInputElement
    fireEvent.change(rangesInputAgain, { target: { value: '198.18.0.0/15' } })
    fireEvent.click(screen.getByRole('button', { name: /保存并热生效/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    expect(onSave.mock.calls[0][0].IMAGE_PROXY_ALLOWED_PRIVATE_RANGES).toEqual(['198.18.0.0/15'])
    expect(onSave.mock.calls[0][0].NO_PROXY).toBe('localhost,127.0.0.1')
  })
})
