import fs from 'node:fs'
import path from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { attachCommunityIframeBridge, createPluginMountContext } from '@/plugin-runtime/hostBridge'
import { OFFICIAL_BUILTIN_PLUGIN_IDS, isBuiltinOfficialPlugin } from '@/plugin-runtime/builtinOfficialPlugins'
import { resolvePluginEsmUrl } from '@/plugin-runtime/resolvePluginUrl'
import { normalizeInstalledPlugin } from '@/api/plugins'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { useToastStore } from '@/design-system'

interface MpBridgeClient {
  channel: string
  version: number
  createBridge: (opts?: {
    targetWindow?: { postMessage: (msg: unknown, targetOrigin: string) => void }
    listenWindow?: Window
    timeoutMs?: number
  }) => MpBridgeClient
  ready: () => void
  resize: (height?: number) => void
  observeResize: (el?: HTMLElement) => () => void
  fetch: (
    path: string,
    init?: { method?: string; headers?: Record<string, string>; body?: unknown; timeoutMs?: number },
  ) => Promise<{
    status: number
    statusText: string
    ok: boolean
    headers: Record<string, string>
    body: string
    bodyEncoding: 'text' | 'base64'
    text: () => Promise<string>
    json: () => Promise<unknown>
    arrayBuffer: () => Promise<ArrayBuffer>
  }>
  signUrl: (path: string) => Promise<string>
  toast: (level: string, title: string, description?: string) => Promise<{ shown: boolean }>
  navigate: (to: string) => Promise<{ navigated: boolean }>
  getTheme: () => Promise<'dark' | 'light'>
  onThemeChange: (cb: (theme: 'dark' | 'light') => void) => () => void
  openLogModal: (opts?: { traceId?: string; search?: string }) => Promise<{ opened: boolean }>
  destroy: () => void
}

const repoRoot = path.resolve(process.cwd(), '..')
const sdkBridgePath = path.join(repoRoot, 'pkg/pluginsdk/ui/bridge.js')
const publicBridgePath = path.join(repoRoot, 'web/public/plugin-bridge.js')
const grantsGoPath = path.join(repoRoot, 'internal/pluginhost/grants.go')

// eslint-disable-next-line @typescript-eslint/no-require-imports
const bridgeModule = require(sdkBridgePath) as MpBridgeClient

describe('社区插件 bridge.js 客户端与 hostBridge 联调', () => {
  let cleanups: Array<() => void> = []

  beforeEach(() => {
    cleanups = []
    useUIStore.setState({ theme: 'dark', themePreference: 'dark' })
    const origAuthState = useAuthStore.getState()
    vi.spyOn(useAuthStore, 'getState').mockReturnValue({
      ...origAuthState,
      token: 'secret-jwt-token',
      user: null,
    })
    useToastStore.setState({ items: [] })
  })

  afterEach(() => {
    for (const fn of cleanups) {
      fn()
    }
    cleanups = []
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('web/public/plugin-bridge.js 与 pkg/pluginsdk/ui/bridge.js 内容完全一致', () => {
    const sdkContent = fs.readFileSync(sdkBridgePath, 'utf8')
    const publicContent = fs.readFileSync(publicBridgePath, 'utf8')
    expect(publicContent).toBe(sdkContent)
  })

  function setupPairedBridge(options?: { timeoutMs?: number }) {
    const iframeEl = document.createElement('iframe')
    const iframeWindowListeners = new Set<(ev: MessageEvent) => void>()

    const fakeIframeWindow = {
      addEventListener: (type: string, fn: (ev: MessageEvent) => void) => {
        if (type === 'message') iframeWindowListeners.add(fn)
      },
      removeEventListener: (type: string, fn: (ev: MessageEvent) => void) => {
        if (type === 'message') iframeWindowListeners.delete(fn)
      },
      postMessage: (msg: unknown) => {
        const ev = {
          source: fakeParentWindow,
          data: msg,
        } as unknown as MessageEvent
        iframeWindowListeners.forEach(fn => fn(ev))
      },
    } as unknown as Window

    Object.defineProperty(iframeEl, 'contentWindow', {
      value: fakeIframeWindow,
      configurable: true,
    })

    const fakeParentWindow = {
      postMessage: (msg: unknown) => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeIframeWindow,
            data: msg,
          }),
        )
      },
    }

    const onResize = vi.fn()
    const navigateSpy = vi.fn()
    const openLogSpy = vi.fn()
    useUIStore.setState({ openLogModal: openLogSpy } as unknown as Partial<ReturnType<typeof useUIStore.getState>>)

    const managed = createPluginMountContext({
      pluginId: 'HyruleCommunity',
      trustLevel: 'community',
      portalRoot: null,
      navigate: navigateSpy,
    })
    const detachHost = attachCommunityIframeBridge(iframeEl, managed.ctx, { onResize })

    const client = bridgeModule.createBridge({
      targetWindow: fakeParentWindow,
      listenWindow: fakeIframeWindow,
      timeoutMs: options?.timeoutMs,
    })

    cleanups.push(() => {
      client.destroy()
      detachHost()
      managed.dispose()
    })

    return { client, onResize, navigateSpy, openLogSpy }
  }

  it('ready 握手、主题同步、resize 高度上报均与 hostBridge 协议对齐', async () => {
    const { client, onResize } = setupPairedBridge()
    const themeEvents: string[] = []
    client.onThemeChange(t => themeEvents.push(t))

    client.ready()
    await Promise.resolve()
    expect(themeEvents).toContain('dark')
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark')

    useUIStore.getState().setTheme('light')
    expect(themeEvents).toContain('light')
    expect(document.documentElement.getAttribute('data-theme')).toBe('light')

    client.resize(520)
    await Promise.resolve()
    expect(onResize).toHaveBeenCalledWith(520)

    // 宿主钳位上限 4096
    client.resize(9999)
    await Promise.resolve()
    expect(onResize).toHaveBeenCalledWith(4096)
  })

  it('fetch 成功、JSON 请求/响应解析、signUrl、toast、navigate、getTheme、openLogModal 全链路联调', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = String(input)
      if (url === '/api/v1/plugin/proxy/HyruleCommunity/items' && init?.method === 'POST') {
        expect(init.body).toBe(JSON.stringify({ name: 'demo' }))
        return new Response(JSON.stringify({ created: true, id: 42 }), {
          status: 201,
          headers: { 'content-type': 'application/json' },
        })
      }
      if (url === '/api/v1/plugin/proxy-sign') {
        return new Response(JSON.stringify({ url: '/api/v1/plugin/proxy/HyruleCommunity/cover.jpg?sig=abc' }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        })
      }
      return new Response('not found', { status: 404 })
    })

    const { client, navigateSpy, openLogSpy } = setupPairedBridge()

    const res = await client.fetch('/items', {
      method: 'POST',
      body: { name: 'demo' },
    })
    expect(res.ok).toBe(true)
    expect(res.status).toBe(201)
    expect(await res.json()).toEqual({ created: true, id: 42 })
    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/v1/plugin/proxy/HyruleCommunity/items',
      expect.objectContaining({ method: 'POST' }),
    )

    const signed = await client.signUrl('cover.jpg')
    expect(signed).toBe('/api/v1/plugin/proxy/HyruleCommunity/cover.jpg?sig=abc')

    await client.toast('success', '保存成功', '配置已更新')
    expect(useToastStore.getState().items.some(item => item.title === '保存成功')).toBe(true)

    await client.navigate('/plugins')
    expect(navigateSpy).toHaveBeenCalledWith('/plugins')

    const theme = await client.getTheme()
    expect(theme).toBe('dark')

    await client.openLogModal({ traceId: 'tr-123' })
    expect(openLogSpy).toHaveBeenCalledWith(
      expect.objectContaining({ scope: 'plugin:HyruleCommunity', traceId: 'tr-123' }),
    )
  })

  it('fetch 越界路径被宿主拒绝并透传错误，超时请求自动清理并 reject', async () => {
    const { client } = setupPairedBridge({ timeoutMs: 80 })

    await expect(client.fetch('/api/v1/user/list')).rejects.toThrow(/越界/)

    // 模拟宿主无响应的超时路径
    vi.useFakeTimers()
    const silentHost = { postMessage: vi.fn() }
    const silentClient = bridgeModule.createBridge({
      targetWindow: silentHost,
      listenWindow: window,
      timeoutMs: 50,
    })
    cleanups.push(() => silentClient.destroy())

    const pendingPromise = silentClient.fetch('/status')
    vi.advanceTimersByTime(60)
    await expect(pendingPromise).rejects.toThrow(/timed out/)
  })
})

describe('官方内置插件白名单单一真相源一致性', () => {
  it('前端 builtinOfficialPlugins.ts 与后端 internal/pluginhost/grants.go 白名单完全一致', () => {
    const grantsSource = fs.readFileSync(grantsGoPath, 'utf8')
    const mapMatch = grantsSource.match(/var builtinOfficialPlugins = map\[string\]struct\{\}\{([\s\S]*?)\n\}/)
    expect(mapMatch).not.toBeNull()

    const backendIds = Array.from((mapMatch?.[1] || '').matchAll(/"([A-Za-z0-9_-]+)"\s*:/g))
      .map(m => m[1])
      .sort()
    const frontendIds = [...OFFICIAL_BUILTIN_PLUGIN_IDS].sort()

    expect(frontendIds).toEqual(backendIds)
    expect(isBuiltinOfficialPlugin('SeedCleaner')).toBe(true)
    expect(isBuiltinOfficialPlugin('HyruleCommunity')).toBe(false)
  })

  it('resolvePluginEsmUrl 与 normalizeInstalledPlugin 优先消费后端权威 trust_level 并正确兜底', () => {
    expect(resolvePluginEsmUrl('SeedCleaner')).toBe('/api/v1/plugin/assets/SeedCleaner/ui/dist/index.mjs')
    expect(resolvePluginEsmUrl('CommunityDemo')).toBeUndefined()

    const officialFromBackend = normalizeInstalledPlugin({ id: 'SeedCleaner', trust_level: 'official' })
    expect(officialFromBackend.trust_level).toBe('official')

    const communityFromBackend = normalizeInstalledPlugin({ id: 'CommunityDemo', trust_level: 'community' })
    expect(communityFromBackend.trust_level).toBe('community')

    // 后端未下发 trust_level 时，非官方内置插件一律收敛为 community
    const unknownFallback = normalizeInstalledPlugin({ id: 'LocalUploadPlugin' })
    expect(unknownFallback.trust_level).toBe('community')
  })
})
