import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { toast } from '@/design-system'
import { ApiError, api, attachResponseRevisionMeta } from '@/lib/api/client'
import { PLUGIN_CONFIG_CONFLICT_MESSAGE } from '@/api/plugins'
import { DeclarativeRenderer, type DeclarativeSchema } from '@/plugin-runtime/DeclarativeRenderer'
import { createScopedPluginActionCaller } from '@/plugin-runtime/hostBridge'

vi.mock('@/lib/api/client', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api/client')>('@/lib/api/client')
  return {
    ...actual,
    api: {
      get: vi.fn(),
      post: vi.fn(),
      put: vi.fn(),
      delete: vi.fn(),
      postForm: vi.fn(),
    },
  }
})

const testSchema: DeclarativeSchema = {
  schema_version: '1.0',
  plugin_id: 'CasDemo',
  title: 'CAS Demo',
  tabs: [
    {
      id: 'settings',
      label: '配置',
      sections: [
        {
          id: 'basic',
          kind: 'form',
          title: '基础设置',
          data_action: '/config',
          submit_action: '/config',
          submit_method: 'PUT',
          fields: [
            {
              key: 'endpoint',
              label: '目标地址',
              type: 'text',
              default: '',
            },
          ],
        },
      ],
    },
  ],
}

describe('Issue #502: DeclarativeRenderer 配置编辑器 CAS 保护', () => {
  beforeEach(() => {
    vi.mocked(api.get).mockReset()
    vi.mocked(api.post).mockReset()
    vi.mocked(api.put).mockReset()
    vi.mocked(api.delete).mockReset()
    vi.spyOn(toast, 'success').mockImplementation(() => '')
    vi.spyOn(toast, 'error').mockImplementation(() => '')
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('加载配置记录响应头 revision，保存时附带 If-Match 并在成功后同步更新本地 revision', async () => {
    const initialData = attachResponseRevisionMeta(
      { success: true, data: { endpoint: 'https://v1.example.test' } },
      { revision: '3', etag: '"cfg-rev-3"' },
    )
    const putResp1 = attachResponseRevisionMeta(
      { success: true, message: '插件配置已保存' },
      { revision: '4', etag: '"cfg-rev-4"' },
    )
    const putResp2 = attachResponseRevisionMeta(
      { success: true, message: '插件配置已保存' },
      { revision: '5', etag: '"cfg-rev-5"' },
    )
    vi.mocked(api.get).mockResolvedValueOnce(initialData)
    vi.mocked(api.put).mockResolvedValueOnce(putResp1).mockResolvedValueOnce(putResp2)

    render(
      <MemoryRouter>
        <DeclarativeRenderer pluginId="CasDemo" schema={testSchema} />
      </MemoryRouter>,
    )

    const input = await screen.findByDisplayValue('https://v1.example.test')
    fireEvent.change(input, { target: { value: 'https://v2.example.test' } })
    fireEvent.click(screen.getAllByRole('button', { name: '保存配置' })[0])

    await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
    expect(api.put).toHaveBeenNthCalledWith(
      1,
      'plugin/CasDemo/action/config',
      { endpoint: 'https://v2.example.test' },
      { headers: { 'If-Match': '"cfg-rev-3"' } },
    )

    // 再次编辑并保存时，必须使用更新后的 revision 4
    fireEvent.change(input, { target: { value: 'https://v3.example.test' } })
    fireEvent.click(screen.getAllByRole('button', { name: '保存配置' })[0])

    await waitFor(() => expect(api.put).toHaveBeenCalledTimes(2))
    expect(api.put).toHaveBeenNthCalledWith(
      2,
      'plugin/CasDemo/action/config',
      { endpoint: 'https://v3.example.test' },
      { headers: { 'If-Match': '"cfg-rev-4"' } },
    )
  })

  it('收到 412 冲突响应时展示简洁中文冲突提示，且保留未保存更改不静默覆盖', async () => {
    vi.mocked(api.get).mockResolvedValueOnce({
      success: true,
      data: { endpoint: 'https://v1.example.test' },
    })
    vi.mocked(api.put).mockRejectedValueOnce(
      new ApiError(
        '插件配置版本冲突',
        412,
        { success: false, current_revision: '6', etag: '"cfg-rev-6"' },
        { configRevision: '6', etag: '"cfg-rev-6"' },
      ),
    )

    render(
      <MemoryRouter>
        <DeclarativeRenderer
          pluginId="CasDemo"
          schema={testSchema}
          configRevision="5"
          configEtag='"cfg-rev-5"'
        />
      </MemoryRouter>,
    )

    const input = await screen.findByDisplayValue('https://v1.example.test')
    fireEvent.change(input, { target: { value: 'https://stale-edit.example.test' } })
    fireEvent.click(screen.getAllByRole('button', { name: '保存配置' })[0])

    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(PLUGIN_CONFIG_CONFLICT_MESSAGE))
    expect(api.put).toHaveBeenCalledWith(
      'plugin/CasDemo/action/config',
      { endpoint: 'https://stale-edit.example.test' },
      { headers: { 'If-Match': '"cfg-rev-5"' } },
    )
    // 412 冲突后未保存更改应保留，避免静默重置用户编辑内容
    expect(screen.getByDisplayValue('https://stale-edit.example.test')).toBeTruthy()
    expect(screen.getAllByText(/有 1 项未保存更改/).length).toBeGreaterThan(0)
  })
})

describe('Issue #502: createScopedPluginActionCaller 严格请求头白名单', () => {
  beforeEach(() => {
    vi.mocked(api.get).mockReset()
    vi.mocked(api.post).mockReset()
    vi.mocked(api.put).mockReset()
    vi.mocked(api.delete).mockReset()
  })

  it('仅放行白名单头并丢弃 X-API-KEY / Authorization / X-MP-* / X-Forwarded-* / X-Real-IP 等越权头', async () => {
    vi.mocked(api.put).mockResolvedValueOnce({ success: true })
    const callAction = createScopedPluginActionCaller('CasDemo')

    await callAction('/config', {
      method: 'PUT',
      body: { enabled: true },
      headers: {
        'If-Match': '"cfg-rev-3"',
        'X-Config-Revision': '3',
        'If-None-Match': '"cfg-rev-2"',
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-API-KEY': 'leaked-token',
        Authorization: 'Bearer spoofed',
        Cookie: 'MoviePilot=hijack',
        'X-MP-Role': 'admin',
        'X-MP-Is-Superuser': 'true',
        'X-Forwarded-For': '10.0.0.1',
        'X-Forwarded-Host': 'evil.example.test',
        'X-Real-IP': '10.0.0.2',
        'X-Custom-Header': 'blocked',
      },
    })

    expect(api.put).toHaveBeenCalledWith(
      'plugin/CasDemo/action/config',
      { enabled: true },
      {
        headers: {
          'If-Match': '"cfg-rev-3"',
          'X-Config-Revision': '3',
          'If-None-Match': '"cfg-rev-2"',
          Accept: 'application/json',
          'Content-Type': 'application/json',
        },
      },
    )
  })

  it('全部传入头均不在白名单内时不附带多余 headers 参数', async () => {
    vi.mocked(api.post).mockResolvedValueOnce({ success: true })
    const callAction = createScopedPluginActionCaller('CasDemo')

    await callAction('/run', {
      method: 'POST',
      body: { dry_run: true },
      headers: {
        'X-API-KEY': 'secret',
        Authorization: 'Bearer bad',
        'X-MP-Role': 'admin',
        'X-Forwarded-For': '10.0.0.1',
        'X-Real-IP': '10.0.0.2',
      },
    })

    expect(api.post).toHaveBeenCalledWith('plugin/CasDemo/action/run', { dry_run: true })
  })
})
