import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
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
})
