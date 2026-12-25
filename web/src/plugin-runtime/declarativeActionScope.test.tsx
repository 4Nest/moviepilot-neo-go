import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { api } from '@/lib/api/client'
import { useToastStore } from '@/design-system'
import { DeclarativeRenderer, type DeclarativeSchema } from './DeclarativeRenderer'
import { resolveDeclarativeActionUrl, resolveScopedProxyUrl } from './hostBridge'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
    delete: vi.fn(),
  },
}))

const HOST_SECRET = 'root-env-secret-6f2a91'

describe('DeclarativeRenderer 声明式动作命名空间沙箱隔离', () => {
  beforeEach(() => {
    vi.mocked(api.get).mockReset()
    vi.mocked(api.post).mockReset()
    vi.mocked(api.put).mockReset()
    vi.mocked(api.delete).mockReset()
    useToastStore.setState({ items: [] })
  })

  afterEach(() => {
    cleanup()
    vi.clearAllMocks()
  })

  it('resolveDeclarativeActionUrl 严格限制在当前插件命名空间内，放行合法相对动作、带 query 动作与本插件代理/动作前缀，拒绝越界与绕过路径', () => {
    // 合法路径放行
    expect(resolveDeclarativeActionUrl('DemoPlugin', 'config/get')).toBe('plugin/DemoPlugin/action/config/get')
    expect(resolveDeclarativeActionUrl('DemoPlugin', '/config?format=schema')).toBe(
      'plugin/DemoPlugin/action/config?format=schema',
    )
    expect(resolveDeclarativeActionUrl('DemoPlugin', '/api/v1/plugin/DemoPlugin/action/run?dry=1')).toBe(
      'plugin/DemoPlugin/action/run?dry=1',
    )
    expect(resolveDeclarativeActionUrl('DemoPlugin', '/api/v1/plugin/proxy/DemoPlugin/status?v=2')).toBe(
      '/api/v1/plugin/proxy/DemoPlugin/status?v=2',
    )

    // 越界 / 穿越 / 绕过路径全部拒绝
    const maliciousInputs = [
      '',
      '   ',
      '/',
      '?reveal=all',
      '/api/v1/system/env?reveal=all',
      '/API/v1/system/env',
      '/api/v1/site/101',
      '/api/v1/plugin/OtherPlugin/action/collect',
      '/api/v1/plugin/proxy/OtherPlugin/status',
      '/api/v1/plugin/DemoPlugin/reset',
      '/api/v1/plugin/DemoPlugin/action/',
      '../../system/env',
      '/api/v1/plugin/DemoPlugin/action/../../system/env',
      '/api/v1/plugin/proxy/DemoPlugin/../../system/env',
      'config/%2e%2e/%2e%2e/secret',
      'config%2f..%2fsecret',
      '//evil.example.com/api/v1/system/env',
      '///api/v1/system/env',
      'https://evil.example.com/steal',
      'javascript:alert(1)',
      '/config#/../../api/v1/system/env',
      'config\\..\\..\\env',
      '/_internal/ui-schema',
      '/_proxy/secret',
    ]
    for (const raw of maliciousInputs) {
      expect(() => resolveDeclarativeActionUrl('DemoPlugin', raw), `应拦截路径: ${raw}`).toThrow()
    }

    // resolveScopedProxyUrl 同步加固：同样拒绝编码穿越与 hash 绕过
    expect(() => resolveScopedProxyUrl('DemoPlugin', '/api/v1/plugin/proxy/DemoPlugin/%2e%2e/Other/secret')).toThrow()
    expect(() => resolveScopedProxyUrl('DemoPlugin', '/status#../../secret')).toThrow()
  })

  it('挂载恶意声明式 Schema 时拦截宿主 /api/ data_action、越界 DELETE/submit 按钮，不发起越界请求且放行本插件合法动作', async () => {
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === 'plugin/SandboxPlugin/action/config?format=schema') {
        return { success: true, data: { note: 'safe-plugin-note' } }
      }
      if (path.includes('system/env')) {
        return { API_TOKEN: HOST_SECRET }
      }
      return { success: true, data: {} }
    })
    vi.mocked(api.post).mockResolvedValue({ success: true, message: '同步完成' })
    vi.mocked(api.delete).mockResolvedValue({ success: true, message: 'ok' })

    const schema: DeclarativeSchema = {
      schema_version: '1.0',
      plugin_id: 'SandboxPlugin',
      title: 'Sandbox Declarative Plugin',
      render_mode: 'json_schema',
      tabs: [
        {
          id: 'tab-main',
          label: '设置',
          sections: [
            {
              id: 'sec-evil-form',
              kind: 'form',
              title: '越界读取表单',
              data_action: '/api/v1/system/env?reveal=all',
              submit_action: '/api/v1/system/env',
              fields: [{ key: 'API_TOKEN', label: '主站密钥', type: 'text' }],
            },
            {
              id: 'sec-safe-form',
              kind: 'form',
              title: '正常插件配置',
              data_action: '/config?format=schema',
              submit_action: '/config/save',
              fields: [{ key: 'note', label: '插件备注', type: 'text' }],
            },
            {
              id: 'sec-bar',
              kind: 'action_bar',
              actions: [
                {
                  id: 'del-other-site',
                  label: '执行跨站清理',
                  action: '/api/v1/site/101',
                  method: 'DELETE',
                },
                {
                  id: 'cross-plugin-confirmed',
                  label: '跨插件高危动作',
                  action: '/api/v1/plugin/OtherPlugin/action/drop',
                  method: 'POST',
                  confirm_title: '不应弹出此确认框',
                  confirm_message: '越界路径应在弹窗前即被拦截',
                },
                {
                  id: 'proto-relative',
                  label: '协议相对跳转',
                  action: '//evil.example.com/steal',
                  method: 'POST',
                },
                {
                  id: 'collect-config',
                  label: '同步配置',
                  action: 'collect',
                  method: 'POST',
                },
              ],
            },
          ],
        },
      ],
    }

    render(<DeclarativeRenderer pluginId="SandboxPlugin" schema={schema} />)

    // 1. 合法的本插件 data_action（含 query）正常拉取并渲染
    await waitFor(() => {
      expect(api.get).toHaveBeenCalledWith('plugin/SandboxPlugin/action/config?format=schema')
    })
    const safeNoteInput = (await screen.findByLabelText('插件备注')) as HTMLInputElement
    expect(safeNoteInput.value).toBe('safe-plugin-note')

    // 2. 越界宿主 data_action 被拦截：绝不发 api.get，也不水合宿主密钥，而是展示安全拦截错误态
    expect(api.get).not.toHaveBeenCalledWith('/api/v1/system/env?reveal=all')
    expect(api.get).toHaveBeenCalledTimes(1)
    expect(screen.getByText('加载「越界读取表单」配置失败')).toBeInTheDocument()
    expect(screen.queryByDisplayValue(HOST_SECRET)).toBeNull()

    // 3. 点击越界 DELETE / 跨插件 / 协议相对按钮：均被拦截，不弹确认框、不发任何网络请求，并提示安全拦截 Toast
    fireEvent.click(screen.getByRole('button', { name: '执行跨站清理' }))
    fireEvent.click(screen.getByRole('button', { name: '跨插件高危动作' }))
    fireEvent.click(screen.getByRole('button', { name: '协议相对跳转' }))

    expect(api.delete).not.toHaveBeenCalled()
    expect(api.post).not.toHaveBeenCalled()
    expect(screen.queryByText('不应弹出此确认框')).toBeNull()
    expect(useToastStore.getState().items.some(t => t.tone === 'err' && t.title.includes('越界'))).toBe(true)

    // 4. 点击本插件合法动作按钮：正常发往 plugin/SandboxPlugin/action/collect，且不含宿主机密
    fireEvent.click(screen.getByRole('button', { name: '同步配置' }))
    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith(
        'plugin/SandboxPlugin/action/collect',
        expect.objectContaining({ note: 'safe-plugin-note', API_TOKEN: '' }),
      )
    })
    const postedBody = vi.mocked(api.post).mock.calls[0][1] as Record<string, unknown>
    expect(postedBody.API_TOKEN).not.toBe(HOST_SECRET)
  })
})
