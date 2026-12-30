import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { createRequire } from 'node:module'
import path from 'node:path'
import { ApiError, api } from '@/lib/api/client'
import { EsmPluginMount } from '@/plugin-runtime/EsmPluginMount'
import {
  MP_PLUGIN_BRIDGE_CHANNEL,
  MP_PLUGIN_BRIDGE_LEGACY_VERSION,
  MP_PLUGIN_BRIDGE_VERSION,
  attachCommunityIframeBridge,
  createPluginMountContext,
  extractBridgeNonceFromUrl,
} from '@/plugin-runtime/hostBridge'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { useToastStore } from '@/design-system'

const require = createRequire(import.meta.url)

function renderMountedCommunityPlugin(pluginId = 'HardDiskGuard') {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
    },
  })
  const view = render(
    <QueryClientProvider client={qc}>
      <EsmPluginMount
        pluginId={pluginId}
        trustLevel="community"
        iframeUrl="ui/panel.html"
      />
    </QueryClientProvider>,
  )
  return { ...view, qc }
}

function setupFakeIframeWindow(iframe: HTMLIFrameElement) {
  const receivedByIframe: unknown[] = []
  const fakeWin = {
    postMessage: vi.fn((msg: unknown) => {
      receivedByIframe.push(msg)
    }),
  } as unknown as Window
  Object.defineProperty(iframe, 'contentWindow', {
    value: fakeWin,
    configurable: true,
  })
  return { fakeWin, receivedByIframe }
}

function createPairedFakeMessagePorts() {
  const port1Messages: unknown[] = []
  const port2Messages: unknown[] = []
  let port1Closed = false
  let port2Closed = false

  const port1: Partial<MessagePort> = {
    onmessage: null,
    start: vi.fn(),
    close: vi.fn(() => {
      port1Closed = true
    }),
    postMessage: vi.fn((data: unknown) => {
      if (port1Closed || port2Closed) return
      port2Messages.push(data)
      port2.onmessage?.call(port2 as MessagePort, { data, target: port2 } as unknown as MessageEvent)
    }),
  }
  const port2: Partial<MessagePort> = {
    onmessage: null,
    start: vi.fn(),
    close: vi.fn(() => {
      port2Closed = true
    }),
    postMessage: vi.fn((data: unknown) => {
      if (port1Closed || port2Closed) return
      port1Messages.push(data)
      port1.onmessage?.call(port1 as MessagePort, { data, target: port1 } as unknown as MessageEvent)
    }),
  }

  return {
    port1: port1 as MessagePort,
    port2: port2 as MessagePort,
    port1Messages,
    port2Messages,
  }
}

async function mountAndHandshakeV2(pluginId = 'HardDiskGuard') {
  const rendered = renderMountedCommunityPlugin(pluginId)
  const iframe = (await waitFor(() => {
    const el = rendered.container.querySelector(`iframe[data-plugin-iframe="${pluginId}"]`) as HTMLIFrameElement | null
    expect(el).toBeTruthy()
    expect(el?.getAttribute('src')).toContain('#mp_bridge_nonce=')
    return el!
  })) as HTMLIFrameElement

  const nonce = extractBridgeNonceFromUrl(iframe.getAttribute('src'))!
  expect(nonce).toBeTruthy()

  const { fakeWin } = setupFakeIframeWindow(iframe)
  const { port1, port2, port1Messages } = createPairedFakeMessagePorts()

  await act(async () => {
    window.dispatchEvent(
      new MessageEvent('message', {
        data: {
          channel: MP_PLUGIN_BRIDGE_CHANNEL,
          version: MP_PLUGIN_BRIDGE_VERSION,
          type: 'ready',
          nonce,
        },
        origin: 'null',
        source: fakeWin,
        ports: [port2],
      }),
    )
  })

  return { ...rendered, iframe, nonce, fakeWin, clientPort: port1, hostPort: port2, port1Messages }
}

describe('Issue #509: 社区 iframe Bridge v2 受限白名单目录选择器 pickDirectory', () => {
  beforeEach(() => {
    useUIStore.setState({ theme: 'dark', themePreference: 'dark' })
    const origAuthState = useAuthStore.getState()
    vi.spyOn(useAuthStore, 'getState').mockReturnValue({
      ...origAuthState,
      token: 'secret-superadmin-jwt-token',
      user: null,
    })
    useToastStore.setState({ items: [] })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('权限拒绝（缺 storage:read）：拒绝请求且绝不打开目录选择器弹窗', async () => {
    const apiPostSpy = vi.spyOn(api, 'post').mockImplementation(async (endpoint: string) => {
      if (endpoint === 'plugin/assets-sign') {
        return { success: true, data: { url: '/api/v1/plugin/assets-signed/tok/HardDiskGuard/ui/panel.html' } } as never
      }
      if (endpoint === 'plugin/directory-picker/list') {
        throw new ApiError('插件 HardDiskGuard 未获授权 storage:read 权限', 403)
      }
      throw new Error(`unexpected post ${endpoint}`)
    })

    const { nonce, clientPort, port1Messages } = await mountAndHandshakeV2('HardDiskGuard')

    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-perm-deny',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'configured_roots', title: '选择上传目录' },
      })
    })

    await waitFor(() => {
      expect(
        port1Messages.some(
          m =>
            typeof m === 'object' &&
            m !== null &&
            (m as { type?: string; id?: string }).type === 'response' &&
            (m as { id?: string }).id === 'req-perm-deny',
        ),
      ).toBe(true)
    })

    const resp = port1Messages.find(
      m => typeof m === 'object' && m !== null && (m as { id?: string }).id === 'req-perm-deny',
    ) as { ok: boolean; error?: string }
    expect(resp.ok).toBe(false)
    expect(resp.error).toContain('storage:read')
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(apiPostSpy).toHaveBeenCalledWith(
      'plugin/directory-picker/list',
      {
        plugin_id: 'HardDiskGuard',
        storage: 'local',
        scope: 'configured_roots',
        path: '/',
      },
      { skipForbiddenToast: true },
    )
  })

  it('非法 scope（host_local）与 .. 穿越 / 白名单外敏感路径：直接拒绝且不弹窗', async () => {
    const apiPostSpy = vi.spyOn(api, 'post').mockImplementation(async (endpoint: string, body?: unknown) => {
      if (endpoint === 'plugin/assets-sign') {
        return { success: true, data: { url: '/api/v1/plugin/assets-signed/tok/HardDiskGuard/ui/panel.html' } } as never
      }
      if (endpoint === 'plugin/directory-picker/list') {
        const req = body as { path?: string }
        if (req.path === '/etc') {
          throw new ApiError('目录选择器安全策略拒绝访问: 禁止访问系统敏感目录路径 /etc', 403)
        }
      }
      throw new Error(`unexpected post ${endpoint}`)
    })

    const { nonce, clientPort, port1Messages } = await mountAndHandshakeV2('HardDiskGuard')

    // 1) host_local 在宿主前置校验直接拦截，甚至不触达后端
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-host-local',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'host_local' },
      })
    })
    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-host-local')).toBe(true)
    })
    const hostLocalResp = port1Messages.find(m => (m as { id?: string })?.id === 'req-host-local') as {
      ok: boolean
      error?: string
    }
    expect(hostLocalResp.ok).toBe(false)
    expect(hostLocalResp.error).toContain('configured_roots')
    expect(apiPostSpy).not.toHaveBeenCalledWith('plugin/directory-picker/list', expect.anything(), expect.anything())

    // 2) 含 .. 路径穿越前置拦截
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-dotdot',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/media/../etc', scope: 'configured_roots' },
      })
    })
    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-dotdot')).toBe(true)
    })
    const dotdotResp = port1Messages.find(m => (m as { id?: string })?.id === 'req-dotdot') as {
      ok: boolean
      error?: string
    }
    expect(dotdotResp.ok).toBe(false)
    expect(dotdotResp.error).toContain('..')

    // 3) 敏感/白名单外路径 /etc 被后端 403 拒绝且不弹窗
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-etc',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/etc', scope: 'configured_roots' },
      })
    })
    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-etc')).toBe(true)
    })
    const etcResp = port1Messages.find(m => (m as { id?: string })?.id === 'req-etc') as {
      ok: boolean
      error?: string
    }
    expect(etcResp.ok).toBe(false)
    expect(etcResp.error).toContain('/etc')
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('允许的配置目录根与下载器保存根：只读宿主弹窗浏览确认并返回 { cancelled: false, storage, path }', async () => {
    const confirmCalls: unknown[] = []
    vi.spyOn(api, 'post').mockImplementation(async (endpoint: string, body?: unknown) => {
      if (endpoint === 'plugin/assets-sign') {
        return { success: true, data: { url: '/api/v1/plugin/assets-signed/tok/HardDiskGuard/ui/panel.html' } } as never
      }
      if (endpoint === 'plugin/directory-picker/list') {
        const req = body as { path?: string }
        const roots = [
          { path: '/media/movies', name: '电影库 (/media/movies)', storage: 'local' },
          { path: '/downloads/qb', name: '下载器保存目录 (/downloads/qb)', storage: 'local' },
        ]
        if (req.path === '/') {
          return {
            success: true,
            data: {
              plugin_id: 'HardDiskGuard',
              storage: 'local',
              scope: 'configured_roots',
              path: '/',
              roots,
              entries: [
                { storage: 'local', type: 'dir', name: '电影库 (/media/movies)', path: '/media/movies', is_root: true },
                { storage: 'local', type: 'dir', name: '下载器保存目录 (/downloads/qb)', path: '/downloads/qb', is_root: true },
              ],
            },
          } as never
        }
        if (req.path === '/downloads/qb') {
          return {
            success: true,
            data: {
              plugin_id: 'HardDiskGuard',
              storage: 'local',
              scope: 'configured_roots',
              path: '/downloads/qb',
              roots,
              entries: [
                { storage: 'local', type: 'dir', name: 'pt-seed', path: '/downloads/qb/pt-seed' },
              ],
            },
          } as never
        }
      }
      if (endpoint === 'plugin/directory-picker/confirm') {
        confirmCalls.push(body)
        const req = body as { storage: string; path: string }
        return {
          success: true,
          data: {
            storage: req.storage,
            path: req.path,
            scope: 'configured_roots',
          },
        } as never
      }
      throw new Error(`unexpected post ${endpoint}`)
    })

    const { nonce, clientPort, port1Messages } = await mountAndHandshakeV2('HardDiskGuard')

    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-pick-ok',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'configured_roots', title: '选择保种目录' },
      })
    })

    // 确认宿主渲染了 StoragePathPickerDialog，且为只读模式（无新建文件夹/无留空按钮，且 / 根不可直接确认）
    expect(await screen.findByText('选择保种目录')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '新建文件夹' })).not.toBeInTheDocument()
    expect(screen.queryByText('留空（自动匹配）')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /选择此目录/ })).toBeDisabled()

    // 双击进入已启用下载器本地保存根 /downloads/qb，再单击选中子目录 pt-seed
    const dlRootBtn = await screen.findByRole('button', { name: '选择目录 下载器保存目录 (/downloads/qb)' })
    fireEvent.doubleClick(dlRootBtn)

    const seedSubBtn = await screen.findByRole('button', { name: '选择目录 pt-seed' })
    fireEvent.click(seedSubBtn)

    const confirmBtn = screen.getByRole('button', { name: /选择此目录/ })
    expect(confirmBtn).toBeEnabled()
    fireEvent.click(confirmBtn)

    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-pick-ok')).toBe(true)
    })

    const resp = port1Messages.find(m => (m as { id?: string })?.id === 'req-pick-ok') as {
      ok: boolean
      data?: unknown
      nonce?: unknown
    }
    expect(resp.ok).toBe(true)
    expect(resp.nonce).toBeUndefined()
    expect(resp.data).toEqual({
      cancelled: false,
      storage: 'local',
      path: '/downloads/qb/pt-seed',
    })
    expect(confirmCalls).toEqual([
      {
        plugin_id: 'HardDiskGuard',
        storage: 'local',
        scope: 'configured_roots',
        path: '/downloads/qb/pt-seed',
      },
    ])
  })

  it('用户取消按钮与 ESC 关闭弹窗均返回 { cancelled: true }', async () => {
    vi.spyOn(api, 'post').mockImplementation(async (endpoint: string) => {
      if (endpoint === 'plugin/assets-sign') {
        return { success: true, data: { url: '/api/v1/plugin/assets-signed/tok/HardDiskGuard/ui/panel.html' } } as never
      }
      if (endpoint === 'plugin/directory-picker/list') {
        return {
          success: true,
          data: {
            plugin_id: 'HardDiskGuard',
            storage: 'local',
            scope: 'configured_roots',
            path: '/',
            roots: [{ path: '/media/movies', name: '电影库', storage: 'local' }],
            entries: [{ storage: 'local', type: 'dir', name: '电影库', path: '/media/movies', is_root: true }],
          },
        } as never
      }
      throw new Error(`unexpected post ${endpoint}`)
    })

    const { nonce, clientPort, port1Messages } = await mountAndHandshakeV2('HardDiskGuard')

    // 1) 点击取消按钮
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-cancel-btn',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'configured_roots', title: '取消测试' },
      })
    })
    expect(await screen.findByText('取消测试')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '取消' }))

    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-cancel-btn')).toBe(true)
    })
    expect(
      (port1Messages.find(m => (m as { id?: string })?.id === 'req-cancel-btn') as { ok: boolean; data: unknown }),
    ).toMatchObject({
      ok: true,
      data: { cancelled: true },
    })

    // 2) 按 ESC 关闭弹窗
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-cancel-esc',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'configured_roots', title: 'ESC取消测试' },
      })
    })
    expect(await screen.findByText('ESC取消测试')).toBeInTheDocument()
    fireEvent.keyDown(document, { key: 'Escape' })

    await waitFor(() => {
      expect(port1Messages.some(m => (m as { id?: string })?.id === 'req-cancel-esc')).toBe(true)
    })
    expect(
      (port1Messages.find(m => (m as { id?: string })?.id === 'req-cancel-esc') as { ok: boolean; data: unknown }),
    ).toMatchObject({
      ok: true,
      data: { cancelled: true },
    })
  })

  it('Bridge v2 安全握手与导航吊销不回归：v1/错 nonce 被拒绝，弹窗打开期间二次 load 自动关闭并丢弃响应', async () => {
    vi.spyOn(api, 'post').mockImplementation(async (endpoint: string) => {
      if (endpoint === 'plugin/assets-sign') {
        return { success: true, data: { url: '/api/v1/plugin/assets-signed/tok/HardDiskGuard/ui/panel.html' } } as never
      }
      if (endpoint === 'plugin/directory-picker/list') {
        return {
          success: true,
          data: {
            plugin_id: 'HardDiskGuard',
            storage: 'local',
            scope: 'configured_roots',
            path: '/',
            roots: [{ path: '/media/movies', name: '电影库', storage: 'local' }],
            entries: [{ storage: 'local', type: 'dir', name: '电影库', path: '/media/movies', is_root: true }],
          },
        } as never
      }
      throw new Error(`unexpected post ${endpoint}`)
    })

    const { iframe, nonce, fakeWin, clientPort, port1Messages } = await mountAndHandshakeV2('HardDiskGuard')

    // v1 无 nonce 或错误 nonce 的 pickDirectory 必须静默拒绝且绝不打开弹窗
    await act(async () => {
      window.dispatchEvent(
        new MessageEvent('message', {
          data: {
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            version: MP_PLUGIN_BRIDGE_LEGACY_VERSION,
            type: 'request',
            id: 'req-v1-pick',
            method: 'pickDirectory',
            payload: { storage: 'local', scope: 'configured_roots' },
          },
          origin: 'null',
          source: fakeWin,
        }),
      )
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-bad-nonce-pick',
        nonce: 'wrong-nonce',
        method: 'pickDirectory',
        payload: { storage: 'local', scope: 'configured_roots' },
      })
    })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

    // 首次 load 后正常打开弹窗，再触发二次 load（非授权导航），弹窗必须立即关闭且不会向端口推送任何响应
    fireEvent.load(iframe)
    await act(async () => {
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'req-nav-revoke',
        nonce,
        method: 'pickDirectory',
        payload: { storage: 'local', initialPath: '/', scope: 'configured_roots', title: '导航吊销测试' },
      })
    })
    expect(await screen.findByText('导航吊销测试')).toBeInTheDocument()

    const beforeCount = port1Messages.length
    fireEvent.load(iframe)

    await waitFor(() => {
      expect(screen.queryByText('导航吊销测试')).not.toBeInTheDocument()
    })
    expect(screen.getByTestId('community-bridge-revoked-banner')).toBeInTheDocument()
    expect(port1Messages.slice(beforeCount).some(m => (m as { id?: string })?.id === 'req-nav-revoke')).toBe(false)
  })

  it('docs/plugin-sdk/bridge.js 的 bridge.pickDirectory 与宿主 attachCommunityIframeBridge 端到端 MessagePort 互通', async () => {
    const bridgeMod = require(path.resolve(__dirname, '../../../docs/plugin-sdk/bridge.js')) as {
      createBridge: (win: unknown, doc: unknown) => {
        version: number
        pickDirectory: (opts?: Record<string, unknown>) => Promise<unknown>
        destroy: () => void
      }
    }

    const nonce = '0123456789abcdef0123456789abcdef'
    const iframe = document.createElement('iframe')
    iframe.setAttribute('src', `/api/v1/plugin/assets/HardDiskGuard/ui/panel.html#mp_bridge_nonce=${nonce}`)
    document.body.appendChild(iframe)

    const { fakeWin } = setupFakeIframeWindow(iframe)
    const { port1, port2 } = createPairedFakeMessagePorts()

    const pickSpy = vi.fn(async (opts?: { storage?: string; initialPath?: string; scope?: string; title?: string }) => ({
      cancelled: false as const,
      storage: opts?.storage || 'local',
      path: '/media/movies/4K',
    }))

    const managed = createPluginMountContext({
      pluginId: 'HardDiskGuard',
      trustLevel: 'community',
      portalRoot: null,
      pickDirectory: pickSpy,
    })

    const detach = attachCommunityIframeBridge(iframe, managed.ctx, { nonce })

    const listeners: Record<string, Array<(ev: unknown) => void>> = {}
    const fakeIframeWin = {
      location: { hash: `#mp_bridge_nonce=${nonce}` },
      MessageChannel: function FakeMessageChannel() {
        return { port1, port2 }
      },
      parent: {
        postMessage: (data: unknown, _targetOrigin: string, transfer?: unknown[]) => {
          window.dispatchEvent(
            new MessageEvent('message', {
              data,
              origin: 'null',
              source: fakeWin,
              ports: (transfer as MessagePort[]) || [],
            }),
          )
        },
      },
      addEventListener: (type: string, fn: (ev: unknown) => void) => {
        listeners[type] = listeners[type] || []
        listeners[type].push(fn)
      },
      removeEventListener: (type: string, fn: (ev: unknown) => void) => {
        listeners[type] = (listeners[type] || []).filter(item => item !== fn)
      },
    }
    const fakeDoc = {
      readyState: 'complete',
      documentElement: {
        dataset: {},
        style: { setProperty: vi.fn(), removeProperty: vi.fn() },
        setAttribute: vi.fn(),
        scrollHeight: 400,
        offsetHeight: 400,
      },
      body: { scrollHeight: 400, offsetHeight: 400 },
    }

    const bridge = bridgeMod.createBridge(fakeIframeWin, fakeDoc)
    expect(bridge.version).toBe(2)

    const result = await bridge.pickDirectory({
      storage: 'local',
      initialPath: '/',
      scope: 'configured_roots',
      title: 'Select directory',
    })
    expect(result).toEqual({
      cancelled: false,
      storage: 'local',
      path: '/media/movies/4K',
    })
    expect(pickSpy).toHaveBeenCalledWith({
      storage: 'local',
      initialPath: '/',
      scope: 'configured_roots',
      title: 'Select directory',
    })

    bridge.destroy()
    detach()
    managed.dispose()
    iframe.remove()
  })
})
