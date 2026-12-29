import React from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { api } from '@/lib/api/client'
import {
  EsmPluginMount,
  IFRAME_BRIDGE_HANDSHAKE_TIMEOUT_MS,
  type EsmModuleExports,
} from '@/plugin-runtime/EsmPluginMount'
import {
  MP_PLUGIN_BRIDGE_CHANNEL,
  MP_PLUGIN_BRIDGE_LEGACY_VERSION,
  MP_PLUGIN_BRIDGE_NONCE_PARAM,
  MP_PLUGIN_BRIDGE_VERSION,
  appendBridgeNonceToIframeSrc,
  attachCommunityIframeBridge,
  createPluginMountContext,
  createScopedPluginSdkApi,
  extractBridgeNonceFromUrl,
  initHostPluginSDK,
  pluginIconRegistry,
  resolveScopedProxyUrl,
  type PluginBridgeDiagnostic,
} from '@/plugin-runtime/hostBridge'
import {
  collectHostDesignTokens,
  getDesignSystemTokenNames,
  getStaticDesignTokens,
  isSafeCssTokenName,
  sanitizeCssTokenValue,
} from '@/plugin-runtime/designTokens'
import {
  OFFICIAL_BUILTIN_PLUGINS,
  isAllowedPluginAssetUrl,
  resolvePluginCssUrl,
  resolvePluginEsmUrl,
  resolvePluginIframeUrl,
} from '@/plugin-runtime/resolvePluginUrl'
import { normalizeInstalledPlugin } from '@/api/plugins'
import { useAuthStore } from '@/stores/authStore'
import { applyThemeToDocument, syncSystemThemeListener, useUIStore, type ThemeMode } from '@/stores/uiStore'
import { useToastStore } from '@/design-system'

describe('阶段 D1: 插件 URL 安全隔离、Shadow DOM 挂载与 community iframe 桥', () => {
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

  describe('resolvePluginUrl 资产白名单与防缓存参数', () => {
    it('彻底拒绝 https://、http://、//、javascript:、data: 等远程或非法 ESM 入口', () => {
      expect(resolvePluginEsmUrl('SubtitleMaster', 'https://evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'http://evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '//evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'javascript:alert(1)')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'data:text/javascript,alert(1)')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '../OtherPlugin/ui/index.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'ui/%2e%2e/%2e%2e/secret.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '/api/v1/plugin/assets/OtherPlugin/ui/index.mjs')).toBeUndefined()
      expect(isAllowedPluginAssetUrl('SubtitleMaster', 'https://cdn.example.com/a.mjs')).toBe(false)
    })

    it('允许本插件 /api/v1/plugin/assets/<id>/... 并自动附加 ?v=<version>-<sha8>', () => {
      expect(
        resolvePluginEsmUrl('SubtitleMaster', 'ui/dist/index.mjs', {
          version: '1.2.24',
          sha: 'a1b2c3d4e5f67890',
        }),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/dist/index.mjs?v=1.2.24-a1b2c3d4')

      expect(
        resolvePluginCssUrl('SubtitleMaster', './ui/dist/style.css', '1.2.24-deadbeef'),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/dist/style.css?v=1.2.24-deadbeef')

      expect(
        resolvePluginIframeUrl('SubtitleMaster', undefined, { version: '1.2.24', sha: '123456789abc' }),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/index.html?v=1.2.24-12345678')

      // 显式传入远程 iframe URL 也必须拒绝
      expect(resolvePluginIframeUrl('SubtitleMaster', 'https://evil.example.com/frame.html')).toBeUndefined()

      // 传入非 HTML 的 .mjs/.js 入口时不得盲目改写为 ui/index.html
      expect(resolvePluginIframeUrl('ExampleCommunity', '/api/v1/plugin/assets/ExampleCommunity/ui/dist/index.mjs')).toBeUndefined()
      expect(resolvePluginIframeUrl('ExampleCommunity', 'ui/dist/index.mjs')).toBeUndefined()
    })
  })

  describe('hostBridge proxyBaseUrl 范围限定与 signUrl', () => {
    it('resolveScopedProxyUrl 严格限定在本插件 proxy 前缀内，拒绝路径穿越与跨插件访问', () => {
      expect(resolveScopedProxyUrl('HyruleSub', 'upload')).toBe('/api/v1/plugin/proxy/HyruleSub/upload')
      expect(resolveScopedProxyUrl('HyruleSub', '/subtitles/list?page=1')).toBe(
        '/api/v1/plugin/proxy/HyruleSub/subtitles/list?page=1',
      )
      expect(resolveScopedProxyUrl('HyruleSub', '/api/v1/plugin/proxy/HyruleSub/status')).toBe(
        '/api/v1/plugin/proxy/HyruleSub/status',
      )

      expect(() => resolveScopedProxyUrl('HyruleSub', 'https://evil.example.com/x')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '/api/v1/system/setting')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '/api/v1/plugin/proxy/OtherPlugin/secret')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '../OtherPlugin/secret')).toThrow(/越界/)
    })

    it('ctx.fetch 附带 Bearer 并剥离伪造 X-MP-* 头，ctx.signUrl 调 POST /api/v1/plugin/proxy-sign', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        const url = String(input)
        if (url === '/api/v1/plugin/proxy-sign') {
          return new Response(
            JSON.stringify({ url: '/api/v1/plugin/proxy/HyruleSub/thumb.jpg?sig=short-lived-token' }),
            { status: 200, headers: { 'content-type': 'application/json' } },
          )
        }
        const headers = new Headers(init?.headers)
        expect(headers.get('Authorization')).toBe('Bearer secret-superadmin-jwt-token')
        expect(headers.get('X-MP-Actor')).toBeNull()
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        })
      })

      const managed = createPluginMountContext({
        pluginId: 'HyruleSub',
        trustLevel: 'verified',
        portalRoot: null,
      })

      const res = await managed.ctx.fetch('subtitles/ping', {
        headers: { 'X-MP-Actor': 'spoofed-admin' },
      })
      expect(res.ok).toBe(true)
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/plugin/proxy/HyruleSub/subtitles/ping',
        expect.objectContaining({ credentials: 'same-origin' }),
      )

      const signed = await managed.ctx.signUrl('thumb.jpg')
      expect(signed).toBe('/api/v1/plugin/proxy/HyruleSub/thumb.jpg?sig=short-lived-token')
      managed.dispose()
    })
  })

  describe('official / verified Shadow DOM 挂载与卸载', () => {
    it('verified 插件在 open Shadow DOM 内挂载，注入 esm_css、提供 portalRoot、同步 data-theme 并在卸载时清理', async () => {
      const cleanupSpy = vi.fn()
      const themeEvents: string[] = []
      let capturedPortalRoot: HTMLElement | null = null
      let capturedProxyBase = ''

      const loader = vi.fn(async (url: string): Promise<EsmModuleExports> => {
        expect(url).toBe('/api/v1/plugin/assets/VerifiedSub/ui/dist/index.mjs?v=1.2.0-abcdef12')
        return {
          mount: (container, ctx) => {
            capturedPortalRoot = ctx.portalRoot
            capturedProxyBase = ctx.proxyBaseUrl
            const el = document.createElement('div')
            el.id = 'verified-plugin-inner'
            el.textContent = `Theme:${ctx.theme}`
            container.appendChild(el)

            const unsub = ctx.onThemeChange(next => {
              themeEvents.push(next)
              el.textContent = `Theme:${next}`
            })
            return () => {
              unsub()
              cleanupSpy()
            }
          },
        }
      })

      const { container, unmount } = render(
        <EsmPluginMount
          pluginId="VerifiedSub"
          trustLevel="verified"
          esmUrl="ui/dist/index.mjs"
          esmCss="ui/dist/style.css"
          assetsVersion={{ version: '1.2.0', sha: 'abcdef123456' }}
          moduleLoader={loader}
        />,
      )

      await waitFor(() => {
        const host = container.querySelector('[data-plugin-shadow-host="VerifiedSub"]') as HTMLElement | null
        expect(host?.shadowRoot?.querySelector('#verified-plugin-inner')?.textContent).toBe('Theme:dark')
      })

      const host = container.querySelector('[data-plugin-shadow-host="VerifiedSub"]') as HTMLElement
      const shadow = host.shadowRoot!
      expect(shadow).toBeTruthy()
      expect(host.dataset.theme).toBe('dark')

      // 自动注入 esm_css（带版本参数）且 Shadow 基础样式必须将 reset 包裹在 @layer base 内（绝不以未分层 * 覆盖 @layer utilities）
      const shadowBaseStyle = shadow.querySelector('style') as HTMLStyleElement | null
      expect(shadowBaseStyle?.textContent).toContain('@layer properties, theme, base, components, utilities;')
      expect(shadowBaseStyle?.textContent).toMatch(/@layer base\s*\{[\s\S]*\*,\s*\*::before,\s*\*::after/)
      const cssLink = shadow.querySelector('link[rel="stylesheet"]') as HTMLLinkElement | null
      expect(cssLink).toBeTruthy()
      expect(cssLink?.getAttribute('href')).toBe(
        '/api/v1/plugin/assets/VerifiedSub/ui/dist/style.css?v=1.2.0-abcdef12',
      )

      // portalRoot 位于 shadowRoot 内且存在
      expect(capturedPortalRoot).toBeTruthy()
      expect(shadow.contains(capturedPortalRoot)).toBe(true)
      expect(capturedProxyBase).toBe('/api/v1/plugin/proxy/VerifiedSub')

      // 切换宿主主题，Shadow DOM 内部 data-theme 与插件回调同步更新
      act(() => {
        useUIStore.getState().setTheme('light')
      })

      expect(host.dataset.theme).toBe('light')
      expect((shadow.querySelector('[data-mp-plugin-root="true"]') as HTMLElement).dataset.theme).toBe('light')
      expect((shadow.querySelector('[data-mp-portal-root="true"]') as HTMLElement).dataset.theme).toBe('light')
      expect(themeEvents).toEqual(['light'])
      expect(shadow.querySelector('#verified-plugin-inner')?.textContent).toBe('Theme:light')

      // 卸载时触发 cleanup 并清空 shadowRoot
      unmount()
      expect(cleanupSpy).toHaveBeenCalledTimes(1)
      expect(shadow.childNodes.length).toBe(0)
    })

    it('official 插件向下兼容旧 React default 导出直挂', async () => {
      const LegacyPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
        <div data-testid="legacy-official-panel">Legacy {pluginId}</div>
      )

      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: LegacyPanel,
      }))

      render(
        <EsmPluginMount
          pluginId="SeedCleaner"
          trustLevel="official"
          esmUrl="ui/dist/index.mjs"
          moduleLoader={loader}
        />,
      )

      expect(await screen.findByTestId('legacy-official-panel')).toHaveTextContent('Legacy SeedCleaner')
    })

    it('拒绝直接传入 https:// 远程 ESM 地址，绝不触发 moduleLoader', () => {
      const loader = vi.fn()
      render(
        <EsmPluginMount
          pluginId="VerifiedSub"
          trustLevel="verified"
          esmUrl="https://attacker.example.com/steal-jwt.mjs"
          moduleLoader={loader}
        />,
      )

      expect(screen.getByText(/已拦截非本地插件资产地址/)).toBeInTheDocument()
      expect(loader).not.toHaveBeenCalled()
    })
  })

  describe('community 沙箱 iframe 与 postMessage 受限桥', () => {
    it('community 渲染 sandbox="allow-scripts allow-forms"（严禁 allow-same-origin），支持 resize 与受限 postMessage 桥', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
        const url = String(input)
        if (url === '/api/v1/plugin/proxy/HyruleCommunity/subtitles') {
          return new Response(JSON.stringify({ items: ['zh.ass'] }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          })
        }
        return new Response('not found', { status: 404 })
      })

      const { container } = render(
        <EsmPluginMount
          pluginId="HyruleCommunity"
          trustLevel="community"
          assetsVersion="1.2.24-cafe1234"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="HyruleCommunity"]') as HTMLIFrameElement
      expect(iframe).toBeTruthy()
      expect(iframe.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
      expect(iframe.getAttribute('sandbox')).not.toContain('allow-same-origin')
      const iframeSrc = iframe.getAttribute('src') || ''
      expect(iframeSrc.startsWith('/api/v1/plugin/assets/HyruleCommunity/ui/index.html?v=1.2.24-cafe1234#mp_bridge_nonce=')).toBe(true)
      const bridgeNonce = extractBridgeNonceFromUrl(iframeSrc)
      expect(bridgeNonce).toBeTruthy()

      // 模拟 iframe contentWindow
      const postedToIframe: unknown[] = []
      const fakeContentWindow = {
        postMessage: (msg: unknown) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      // 0) 完成带匹配 nonce 的 Bridge v2 ready 握手
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })

      // 1) ResizeObserver 高度消息自适应
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'resize', height: 680, nonce: bridgeNonce },
          }),
        )
      })
      expect(iframe.style.height).toBe('680px')

      // 2) 合法 proxy 前缀 fetch 请求由宿主代发并返回响应
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'req-1',
              nonce: bridgeNonce,
              method: 'fetch',
              payload: { path: 'subtitles', method: 'GET' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            version: MP_PLUGIN_BRIDGE_VERSION,
            type: 'response',
            id: 'req-1',
            ok: true,
            data: expect.objectContaining({
              status: 200,
              body: '{"items":["zh.ass"]}',
              bodyEncoding: 'text',
            }),
          }),
        )
      })
      // 宿主出站消息绝不回传入站认证 nonce
      for (const outbound of postedToIframe) {
        expect((outbound as Record<string, unknown>).nonce).toBeUndefined()
      }
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/plugin/proxy/HyruleCommunity/subtitles',
        expect.anything(),
      )

      // 3) 越界路径（试图访问主站 API 或其他插件）被宿主桥拒绝
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'req-evil',
              nonce: bridgeNonce,
              method: 'fetch',
              payload: { path: '/api/v1/user/list', method: 'GET' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            type: 'response',
            id: 'req-evil',
            ok: false,
            error: expect.stringContaining('越界'),
          }),
        )
      })

      // 4) 宿主主题切换主动推送到 iframe
      act(() => {
        useUIStore.getState().setTheme('light')
      })
      expect(postedToIframe).toContainEqual(
        expect.objectContaining({
          channel: MP_PLUGIN_BRIDGE_CHANNEL,
          type: 'theme',
          theme: 'light',
        }),
      )
    })

    it('community 传入远程 https:// iframe 入口时被安全拦截', () => {
      const { container } = render(
        <EsmPluginMount
          pluginId="HyruleCommunity"
          trustLevel="community"
          iframeUrl="https://evil.example.com/phish.html"
        />,
      )
      expect(screen.getByText(/已拦截非本地插件资产地址/)).toBeInTheDocument()
      expect(container.querySelector('iframe')).toBeNull()
    })

    it('community 声明非 iframe mount_protocol 时输出非破坏性告警并仍使用沙箱 iframe', () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      try {
        const { container } = render(
          <EsmPluginMount
            pluginId="HyruleCommunity"
            trustLevel="community"
            mountProtocol="legacy_react"
            iframeUrl="/api/v1/plugin/assets/HyruleCommunity/ui/panel.html"
          />,
        )
        const iframe = container.querySelector('iframe')
        expect(iframe).not.toBeNull()
        expect(iframe?.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
        expect(warnSpy).toHaveBeenCalledWith(
          expect.stringContaining('community 插件 HyruleCommunity 将强制使用沙箱 iframe，忽略声明的 mount_protocol=legacy_react'),
        )
      } finally {
        warnSpy.mockRestore()
      }
    })

    it('FeishuWebhook 已纳入内置官方插件白名单，默认走同源 ESM 挂载而非社区 iframe', async () => {
      const mountFn = vi.fn(() => () => {})
      const loader = vi.fn(async () => ({ mount: mountFn }))
      const { container } = render(
        <EsmPluginMount
          pluginId="FeishuWebhook"
          assetsVersion="1.0.0-feishu01"
          moduleLoader={loader}
        />,
      )
      await waitFor(() => {
        expect(mountFn).toHaveBeenCalledTimes(1)
      })
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).toHaveBeenCalledWith('/api/v1/plugin/assets/FeishuWebhook/ui/dist/index.mjs?v=1.0.0-feishu01')
    })

    it('docs/plugin-sdk/bridge.js 客户端 SDK 自动完成 ready/resize 握手与并发 request 关联', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const posted: unknown[] = []
      const listeners = new Map<string, Set<(e: unknown) => void>>()
      const fakeParent = {
        postMessage: (msg: unknown) => {
          posted.push(msg)
        },
      }
      const fakeWin = {
        parent: fakeParent,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!listeners.has(type)) listeners.set(type, new Set())
          listeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          listeners.get(type)?.delete(fn)
        },
      }
      const fakeDoc = {
        readyState: 'complete',
        documentElement: { scrollHeight: 420, offsetHeight: 420, setAttribute: vi.fn() },
        body: { scrollHeight: 420, offsetHeight: 420 },
      }
      const client = bridgeMod.createBridge(fakeWin, fakeDoc)
      expect(posted).toEqual(
        expect.arrayContaining([
          { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'ready' },
          { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'resize', height: 420 },
        ]),
      )

      // 并发发起 fetch 与 toast 请求并按 id 精确回传响应
      const fetchPromise = client.fetch('/status')
      const toastPromise = client.toast.success('完成')
      const reqs = posted.filter((m): m is { type: string; id: string; method: string } =>
        Boolean(m && typeof m === 'object' && (m as { type?: string }).type === 'request'),
      )
      expect(reqs).toHaveLength(2)

      const dispatch = (payload: unknown) => {
        for (const fn of listeners.get('message') ?? []) {
          fn({ source: fakeParent, data: payload })
        }
      }
      dispatch({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'response',
        id: reqs[1].id,
        ok: true,
        data: { shown: true },
      })
      dispatch({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'response',
        id: reqs[0].id,
        ok: true,
        data: { status: 200, statusText: 'OK', ok: true, headers: {}, body: '{"ok":true}', bodyEncoding: 'text' },
      })

      const res = await fetchPromise
      expect(res.ok).toBe(true)
      expect(await res.json()).toEqual({ ok: true })
      expect(await toastPromise).toEqual({ shown: true })
      client.destroy()
    })

    it('normalizeInstalledPlugin 保留后端返回的 iframe_entry 并驱动 EsmPluginMount 挂载 ui/panel.html', () => {
      const normalized = normalizeInstalledPlugin({
        id: 'PureIframe',
        name: 'PureIframe',
        version: '1.0.0',
        trust_level: 'community',
        render_mode: 'hybrid',
        iframe_entry: '/api/v1/plugin/assets/PureIframe/ui/panel.html',
        assets_version: '1.0.0-pure01',
      })
      expect(normalized.esm_entry).toBeUndefined()
      expect(normalized.iframe_entry).toBe('/api/v1/plugin/assets/PureIframe/ui/panel.html')

      const { container } = render(
        <EsmPluginMount
          pluginId={normalized.id}
          trustLevel={normalized.trust_level}
          mountProtocol={normalized.mount_protocol}
          esmUrl={normalized.esm_entry}
          iframeUrl={normalized.iframe_entry}
          assetsVersion={normalized.assets_version}
        />,
      )
      const iframe = container.querySelector('iframe')
      expect(iframe).not.toBeNull()
      expect(iframe?.getAttribute('src')?.startsWith('/api/v1/plugin/assets/PureIframe/ui/panel.html?v=1.0.0-pure01#mp_bridge_nonce=')).toBe(true)
    })

    it('AutoSignIn 已纳入 OFFICIAL_BUILTIN_PLUGINS，默认走同源 ESM 挂载而非社区 iframe', async () => {
      expect(OFFICIAL_BUILTIN_PLUGINS.has('AutoSignIn')).toBe(true)
      const mountFn = vi.fn(() => () => {})
      const loader = vi.fn(async () => ({ mount: mountFn }))
      const { container } = render(
        <EsmPluginMount
          pluginId="AutoSignIn"
          assetsVersion="1.0.0-sign0001"
          moduleLoader={loader}
        />,
      )
      await waitFor(() => {
        expect(mountFn).toHaveBeenCalledTimes(1)
      })
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).toHaveBeenCalledWith('/api/v1/plugin/assets/AutoSignIn/ui/dist/index.mjs?v=1.0.0-sign0001')
    })

    it('community 纯 ESM 插件缺失 iframe_entry 时展示明确安全提示卡片，不请求缺失 ui/index.html 也不绕过沙箱执行 ESM', () => {
      const loader = vi.fn(async () => ({ mount: vi.fn() }))
      const { container } = render(
        <EsmPluginMount
          pluginId="ExampleCommunity"
          trustLevel="community"
          esmUrl="/api/v1/plugin/assets/ExampleCommunity/ui/dist/index.mjs"
          assetsVersion="1.0.0-comm0001"
          moduleLoader={loader}
        />,
      )
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).not.toHaveBeenCalled()
      expect(screen.getByText(/社区沙箱模式缺少 HTML 入口 \(ExampleCommunity\)/)).toBeInTheDocument()
      expect(screen.getByText(/不会降级在主站上下文中执行该脚本/)).toBeInTheDocument()
    })
  })

  describe('hostBridge 写请求触发宿主状态同步与防抖去重', () => {
    it('createPluginMountContext 仅在 POST/PUT/PATCH/DELETE 且响应 ok 时触发 onMutated，GET/HEAD/失败响应不触发', async () => {
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (_input, init) => {
        const method = (init?.method || 'GET').toUpperCase()
        if (method === 'DELETE') {
          return new Response(JSON.stringify({ error: 'bad' }), { status: 400 })
        }
        return new Response(JSON.stringify({ ok: true }), { status: 200 })
      })

      const onMutated = vi.fn()
      const managed = createPluginMountContext({
        pluginId: 'HyruleSub',
        trustLevel: 'verified',
        portalRoot: null,
        onMutated,
      })

      await managed.ctx.fetch('config', { method: 'GET' })
      await managed.ctx.fetch('config', { method: 'HEAD' })
      await managed.ctx.fetch('config', { method: 'DELETE' })
      expect(onMutated).not.toHaveBeenCalled()

      await managed.ctx.fetch('config', { method: 'POST', body: '{}' })
      await managed.ctx.fetch('config', { method: 'PUT', body: '{}' })
      await managed.ctx.fetch('config', { method: 'PATCH', body: '{}' })
      expect(onMutated).toHaveBeenCalledTimes(3)
    })

    it('createScopedPluginSdkApi 仅在 post/put/delete/postForm 成功时触发 onMutated，get 或异常不触发', async () => {
      const onMutated = vi.fn()
      const getSpy = vi.spyOn(api, 'get').mockResolvedValue({ ok: true })
      const postSpy = vi
        .spyOn(api, 'post')
        .mockResolvedValueOnce({ success: true })
        .mockRejectedValueOnce(new Error('save failed'))

      const scopedApi = createScopedPluginSdkApi(api, onMutated)

      await scopedApi.get('/api/v1/plugin/proxy/SmartRename/overview')
      expect(getSpy).toHaveBeenCalledTimes(1)
      expect(onMutated).not.toHaveBeenCalled()

      await scopedApi.post('/api/v1/plugin/proxy/SmartRename/config', { enabled: true })
      expect(postSpy).toHaveBeenCalledTimes(1)
      expect(onMutated).toHaveBeenCalledTimes(1)

      await expect(scopedApi.post('/api/v1/plugin/proxy/SmartRename/config', { enabled: false })).rejects.toThrow(
        'save failed',
      )
      expect(onMutated).toHaveBeenCalledTimes(1)
    })

    it('EsmPluginMount 对短时间连续多次写请求做防抖合并，仅触发一次插件缓存失效', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        }),
      )

      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

      let capturedCtx: any
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        mount: (_container, ctx) => {
          capturedCtx = ctx
          return () => {}
        },
      }))

      render(
        <QueryClientProvider client={qc}>
          <EsmPluginMount pluginId="VerifiedSub" trustLevel="verified" esmUrl="ui/dist/index.mjs" moduleLoader={loader} />
        </QueryClientProvider>,
      )

      await waitFor(() => expect(capturedCtx).toBeDefined())

      await act(async () => {
        await capturedCtx.fetch('config', { method: 'POST', body: '{}' })
        await capturedCtx.fetch('rules', { method: 'PUT', body: '{}' })
      })

      await waitFor(() => {
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'detail', 'VerifiedSub'] })
      })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'installed'] })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'VerifiedSub'] })
      expect(invalidateSpy).toHaveBeenCalledTimes(3)
    })
  })

  describe('Issue #121: 社区插件沙箱 iframe 设计令牌自动注入与实时主题同步', () => {
    it('单源解析 tokens.css 覆盖全部核心设计令牌，且 dark 与 light 色阶互异无遗漏', () => {
      const names = getDesignSystemTokenNames()
      const darkTokens = getStaticDesignTokens('dark')
      const lightTokens = getStaticDesignTokens('light')

      expect(names.length).toBeGreaterThanOrEqual(80)

      const requiredTokens = [
        '--bg-canvas',
        '--bg-sidebar',
        '--bg-surface',
        '--bg-elevated',
        '--fg-primary',
        '--fg-secondary',
        '--fg-muted',
        '--border-subtle',
        '--border-hairline',
        '--border-strong',
        '--accent-primary',
        '--accent-hover',
        '--accent-soft',
        '--accent-fg',
        '--accent-text',
        '--status-info',
        '--status-ok',
        '--status-warn',
        '--status-err',
        '--tone-violet',
        '--tone-sky',
        '--tone-emerald',
        '--tone-amber',
        '--tone-rose',
        '--tone-cyan',
        '--tone-teal',
        '--tone-indigo',
        '--card-shadow',
        '--font-sans',
        '--font-mono',
      ]

      for (const token of requiredTokens) {
        expect(names).toContain(token)
        expect(darkTokens[token]).toBeTruthy()
        expect(lightTokens[token]).toBeTruthy()
        expect(isSafeCssTokenName(token)).toBe(true)
        expect(sanitizeCssTokenValue(darkTokens[token])).toBe(darkTokens[token])
        expect(sanitizeCssTokenValue(lightTokens[token])).toBe(lightTokens[token])
      }

      // 关键明暗色阶在 dark 与 light 下必须区分，避免浅灰字叠白底或边界消失
      expect(darkTokens['--bg-canvas']).not.toBe(lightTokens['--bg-canvas'])
      expect(darkTokens['--bg-surface']).not.toBe(lightTokens['--bg-surface'])
      expect(darkTokens['--fg-primary']).not.toBe(lightTokens['--fg-primary'])
      expect(darkTokens['--fg-secondary']).not.toBe(lightTokens['--fg-secondary'])
      expect(darkTokens['--border-hairline']).not.toBe(lightTokens['--border-hairline'])
      expect(darkTokens['--accent-primary']).not.toBe(lightTokens['--accent-primary'])
      expect(darkTokens['--tone-violet']).not.toBe(lightTokens['--tone-violet'])

      // @media (display-mode: standalone) 下的条件覆盖不应污染默认静态表
      expect(darkTokens['--pwa-top-buffer']).toBe('0px')
      expect(lightTokens['--pwa-top-buffer']).toBe('0px')

      // 当宿主 documentElement 挂有自定义强调色覆盖时，实时采集应优先采用运行期计算值
      const probeRoot = document.createElement('div')
      probeRoot.classList.add('light')
      probeRoot.dataset.theme = 'light'
      probeRoot.style.setProperty('--accent-primary', '#009688')
      const liveLight = collectHostDesignTokens('light', probeRoot)
      expect(liveLight['--accent-primary']).toBe('#009688')
      expect(liveLight['--bg-canvas']).toBe(lightTokens['--bg-canvas'])
    })

    it('宿主向沙箱 iframe 推送握手/主题/强调色变更均携带完整 tokens，且严格维持 sandbox="allow-scripts allow-forms"', async () => {
      const { container } = render(
        <EsmPluginMount
          pluginId="TokenConsumerCommunity"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/TokenConsumerCommunity/ui/panel.html"
          assetsVersion="1.0.0-tok12101"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="TokenConsumerCommunity"]') as HTMLIFrameElement
      expect(iframe).toBeTruthy()
      expect(iframe.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
      expect(iframe.getAttribute('sandbox')).not.toContain('allow-same-origin')
      const bridgeNonce = extractBridgeNonceFromUrl(iframe.getAttribute('src'))
      expect(bridgeNonce).toBeTruthy()

      const postedToIframe: Array<Record<string, unknown>> = []
      const fakeContentWindow = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      // 1) iframe ready 握手触发宿主下发暗色主题与完整 tokens
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })

      const darkMsg = postedToIframe.find(m => m.type === 'theme' && m.theme === 'dark')
      expect(darkMsg).toBeDefined()
      expect(darkMsg?.colorScheme).toBe('dark')
      const darkMsgTokens = darkMsg?.tokens as Record<string, string>
      expect(darkMsgTokens['--bg-canvas']).toBe('#121418')
      expect(darkMsgTokens['--fg-primary']).toBe('#F4F4F6')
      expect(darkMsgTokens['--border-hairline']).toBe('rgba(255, 255, 255, 0.085)')

      // 2) 主站切换为亮色模式，实时推送亮色 theme + tokens
      act(() => {
        useUIStore.getState().setTheme('light')
      })

      const lightMsg = postedToIframe.find(m => m.type === 'theme' && m.theme === 'light')
      expect(lightMsg).toBeDefined()
      expect(lightMsg?.colorScheme).toBe('light')
      const lightMsgTokens = lightMsg?.tokens as Record<string, string>
      expect(lightMsgTokens['--bg-canvas']).toBe('#f3f4f8')
      expect(lightMsgTokens['--bg-surface']).toBe('#ffffff')
      expect(lightMsgTokens['--fg-primary']).toBe('#181A22')

      // 3) 修改主站自定义强调色，实时同步至沙箱
      act(() => {
        useUIStore.getState().setAccentColor('#009688')
      })
      const accentMsg = [...postedToIframe]
        .reverse()
        .find(m => m.type === 'theme' && (m.tokens as Record<string, string>)?.['--accent-primary'] === '#009688')
      expect(accentMsg).toBeDefined()

      // 4) iframe 主动调用 getTheme / getTokens 均返回当前 theme + colorScheme + tokens
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'req-tokens-1',
              nonce: bridgeNonce,
              method: 'getTokens',
              payload: {},
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            type: 'response',
            id: 'req-tokens-1',
            ok: true,
            data: expect.objectContaining({
              theme: 'light',
              colorScheme: 'light',
              tokens: expect.objectContaining({
                '--bg-canvas': '#f3f4f8',
                '--fg-primary': '#181A22',
              }),
            }),
          }),
        )
      })

      // 还原全局 store 强调色，避免影响后续用例
      act(() => {
        useUIStore.getState().resetAppearance()
      })
    })

    it('沙箱 bridge.js 自动写入合法 CSS 变量、切换主题同步更新并清理旧变量、拒绝注入、getTokens 返回安全副本', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-plugin')
      // 模拟插件自身提前写入的自定义属性，确保 bridge 不会误删
      sandboxDoc.documentElement.style.setProperty('--plugin-own-token', '12px')

      const listeners = new Map<string, Set<(e: unknown) => void>>()
      const fakeParent = { postMessage: vi.fn() }
      const fakeWin = {
        parent: fakeParent,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!listeners.has(type)) listeners.set(type, new Set())
          listeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          listeners.get(type)?.delete(fn)
        },
      }

      const client = bridgeMod.createBridge(fakeWin, sandboxDoc)
      const themeEvents: string[] = []
      client.onThemeChange((t: string) => themeEvents.push(t))

      const dispatchFromHost = (payload: unknown) => {
        for (const fn of listeners.get('message') ?? []) {
          fn({ source: fakeParent, data: payload })
        }
      }

      // 1) 初始暗色推送：混合合法 token 与多种恶意注入 payload
      const darkTokens = getStaticDesignTokens('dark')
      const maliciousPayload: Record<string, unknown> = {
        ...darkTokens,
        '--temporary-host-token': '#123456',
        // 非法变量名
        color: 'red',
        '--Invalid_Upper': '#fff',
        '--bad;injection': '#000',
        constructor: 'polluted',
        // 非法值
        '--bg-evil-brace': 'red; } body { display: none',
        '--bg-evil-html': '<style>body{background:red}</style>',
        '--bg-evil-url': 'url(https://evil.example/exfil)',
        '--bg-evil-expr': 'expression(alert(1))',
        '--bg-evil-js': 'javascript:alert(1)',
        '--bg-evil-ctrl': '#fff\ncolor:red',
        '--bg-evil-empty': '   ',
        '--bg-evil-num': 12345,
      }

      dispatchFromHost({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'theme',
        theme: 'dark',
        colorScheme: 'dark',
        tokens: maliciousPayload,
      })

      expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('dark')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe(darkTokens['--bg-canvas'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe(darkTokens['--fg-primary'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--border-hairline')).toBe(darkTokens['--border-hairline'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--tone-violet')).toBe(darkTokens['--tone-violet'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--temporary-host-token')).toBe('#123456')

      // 所有非法变量与注入值均被拦截，且绝不向 DOM 注入 <style> 标签
      expect(sandboxDoc.documentElement.style.getPropertyValue('color')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--Invalid_Upper')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-brace')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-html')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-url')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-expr')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-js')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-ctrl')).toBe('')
      expect(sandboxDoc.querySelectorAll('style')).toHaveLength(0)

      // getTokens() 返回安全浅拷贝，篡改副本不影响内部状态
      const copy1 = client.getTokens()
      expect(copy1['--bg-canvas']).toBe(darkTokens['--bg-canvas'])
      expect(copy1['--bg-evil-html']).toBeUndefined()
      expect(copy1['color']).toBeUndefined()
      copy1['--bg-canvas'] = '#000000'
      delete copy1['--fg-primary']
      const copy2 = client.getTokens()
      expect(copy2['--bg-canvas']).toBe(darkTokens['--bg-canvas'])
      expect(copy2['--fg-primary']).toBe(darkTokens['--fg-primary'])

      // 2) 切换为亮色推送：更新全部令牌、自动清理本次已移除的 --temporary-host-token、保留插件自身变量
      const lightTokens = getStaticDesignTokens('light')
      dispatchFromHost({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'theme',
        theme: 'light',
        colorScheme: 'light',
        tokens: lightTokens,
      })

      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('light')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe(lightTokens['--bg-canvas'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-surface')).toBe(lightTokens['--bg-surface'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe(lightTokens['--fg-primary'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--temporary-host-token')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--plugin-own-token')).toBe('12px')
      expect(themeEvents).toEqual(['dark', 'light'])

      client.destroy()
    })

    it('宿主 attachCommunityIframeBridge 与沙箱 bridge.js 端到端握手同步并实时响应明暗切换', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-e2e')
      Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })
      const iframeListeners = new Map<string, Set<(e: unknown) => void>>()

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const fakeContentWindow = {
        postMessage: (msg: unknown) => {
          for (const fn of iframeListeners.get('message') ?? []) {
            fn({ source: fakeParent, data: msg })
          }
        },
      } as unknown as Window
      const fakeParent = {
        postMessage: (msg: unknown) => {
          window.dispatchEvent(new MessageEvent('message', { source: fakeContentWindow, data: msg }))
        },
      }
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      const managed = createPluginMountContext({
        pluginId: 'EndToEndCommunity',
        trustLevel: 'community',
        portalRoot: null,
      })
      const testNonce = 'e2e-nonce-0123456789abcdef'
      iframe.setAttribute('src', appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/EndToEndCommunity/ui/panel.html', testNonce))
      const detachHost = attachCommunityIframeBridge(iframe, managed.ctx, { nonce: testNonce })

      const fakeIframeWin = {
        parent: fakeParent,
        location: { hash: `#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${testNonce}` },
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!iframeListeners.has(type)) iframeListeners.set(type, new Set())
          iframeListeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          iframeListeners.get(type)?.delete(fn)
        },
      }

      // 沙箱加载 bridge.js 即自动发 ready → 宿主立刻回推暗色全量 tokens
      const client = bridgeMod.createBridge(fakeIframeWin, sandboxDoc)
      expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('dark')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe('#121418')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe('#F4F4F6')

      // 宿主切亮色 → 沙箱自动刷新所有变量
      act(() => {
        useUIStore.getState().setTheme('light')
      })
      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('light')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe('#f3f4f8')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe('#181A22')
      expect(client.getTokens()['--bg-surface']).toBe('#ffffff')

      // 沙箱主动调用 getTheme() 返回亮色并保持 token 同步
      const resolvedTheme = await client.getTheme()
      expect(resolvedTheme).toBe('light')
      expect(client.getTokens()['--fg-primary']).toBe('#181A22')

      client.destroy()
      detachHost()
      managed.dispose()
      act(() => {
        useUIStore.getState().resetAppearance()
      })
    })

    it('Issue #302: themePreference=system + 系统浅色 rehydrate 后 official/verified/community 插件均收到 light 与浅色变量，且运行期跟随系统切换', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const prevStorage = globalThis.localStorage
      const prevMatchMedia = window.matchMedia
      const memStorage = new Map<string, string>()
      Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        value: {
          getItem: (key: string) => memStorage.get(key) ?? null,
          setItem: (key: string, value: string) => memStorage.set(key, String(value)),
          removeItem: (key: string) => memStorage.delete(key),
          clear: () => memStorage.clear(),
        },
      })

      let systemTheme: ThemeMode = 'light'
      const darkListeners = new Set<(e: MediaQueryListEvent) => void>()
      const darkMql = {
        media: '(prefers-color-scheme: dark)',
        get matches() {
          return systemTheme === 'dark'
        },
        onchange: null,
        addEventListener: (type: string, fn: EventListenerOrEventListenerObject) => {
          if (type === 'change' && typeof fn === 'function') {
            darkListeners.add(fn as (e: MediaQueryListEvent) => void)
          }
        },
        removeEventListener: (type: string, fn: EventListenerOrEventListenerObject) => {
          if (type === 'change' && typeof fn === 'function') {
            darkListeners.delete(fn as (e: MediaQueryListEvent) => void)
          }
        },
        addListener: vi.fn(),
        removeListener: vi.fn(),
        dispatchEvent: vi.fn(),
      }
      const emitSystemTheme = (nextTheme: ThemeMode) => {
        systemTheme = nextTheme
        const ev = { matches: nextTheme === 'dark', media: '(prefers-color-scheme: dark)' } as MediaQueryListEvent
        for (const fn of Array.from(darkListeners)) {
          fn(ev)
        }
      }

      Object.defineProperty(window, 'matchMedia', {
        configurable: true,
        writable: true,
        value: vi.fn((query: string) => {
          if (query === '(prefers-color-scheme: dark)') return darkMql
          if (query === '(prefers-color-scheme: light)') {
            return {
              media: query,
              get matches() {
                return systemTheme === 'light'
              },
              onchange: null,
              addEventListener: vi.fn(),
              removeEventListener: vi.fn(),
              addListener: vi.fn(),
              removeListener: vi.fn(),
              dispatchEvent: vi.fn(),
            }
          }
          return {
            media: query,
            matches: false,
            onchange: null,
            addEventListener: vi.fn(),
            removeEventListener: vi.fn(),
            addListener: vi.fn(),
            removeListener: vi.fn(),
            dispatchEvent: vi.fn(),
          }
        }),
      })

      let cleanupCommunity: (() => void) | null = null
      let managedOfficial: ReturnType<typeof createPluginMountContext> | null = null
      let managedVerified: ReturnType<typeof createPluginMountContext> | null = null
      let managedCommunity: ReturnType<typeof createPluginMountContext> | null = null

      try {
        // 复现条件：初始 DOM/store 为 dark，localStorage['mp-neo-ui'] 残留 theme='dark' + themePreference='system'，系统为浅色
        applyThemeToDocument('dark')
        useUIStore.setState({ theme: 'dark', themePreference: 'dark' })
        localStorage.setItem(
          'mp-neo-ui',
          JSON.stringify({
            state: { theme: 'dark', themePreference: 'system' },
            version: 0,
          }),
        )

        await act(async () => {
          await useUIStore.persist.rehydrate()
        })

        // 1) store.theme 与 DOM 均收敛为 light
        expect(useUIStore.getState().themePreference).toBe('system')
        expect(useUIStore.getState().theme).toBe('light')
        expect(document.documentElement.classList.contains('light')).toBe(true)
        expect(document.documentElement.dataset.theme).toBe('light')

        // collectHostDesignTokens 返回变量数不减少且浅色变量生效
        const collectedLight = collectHostDesignTokens('light')
        expect(Object.keys(collectedLight).length).toBe(getDesignSystemTokenNames().length)
        expect(collectedLight['--bg-surface']).toBe('#ffffff')

        // 2) official / verified / community 三种挂载路径 ctx.theme 与 ctx.getTheme() 均为 light
        managedOfficial = createPluginMountContext({
          pluginId: 'OfficialThemePlugin',
          trustLevel: 'official',
          portalRoot: null,
        })
        managedVerified = createPluginMountContext({
          pluginId: 'VerifiedThemePlugin',
          trustLevel: 'verified',
          portalRoot: null,
        })
        managedCommunity = createPluginMountContext({
          pluginId: 'CommunityThemePlugin',
          trustLevel: 'community',
          portalRoot: null,
        })

        expect(managedOfficial.ctx.theme).toBe('light')
        expect(managedOfficial.ctx.getTheme()).toBe('light')
        expect(managedVerified.ctx.theme).toBe('light')
        expect(managedVerified.ctx.getTheme()).toBe('light')
        expect(managedCommunity.ctx.theme).toBe('light')
        expect(managedCommunity.ctx.getTheme()).toBe('light')

        const officialChanges: ThemeMode[] = []
        const verifiedChanges: ThemeMode[] = []
        managedOfficial.ctx.onThemeChange(t => officialChanges.push(t))
        managedVerified.ctx.onThemeChange(t => verifiedChanges.push(t))

        // 2b) Shadow DOM 实际挂载（verified）首帧即同步 light，并跟随系统切换更新 data-theme
        const shadowMountedThemes: ThemeMode[] = []
        const verifiedLoader = vi.fn(async (): Promise<EsmModuleExports> => ({
          mount: (_el, ctx) => {
            shadowMountedThemes.push(ctx.getTheme())
            return ctx.onThemeChange(next => shadowMountedThemes.push(next))
          },
        }))
        const renderedVerified = render(
          <EsmPluginMount
            pluginId="VerifiedShadowThemePlugin"
            trustLevel="verified"
            esmUrl="ui/dist/index.mjs"
            moduleLoader={verifiedLoader}
          />,
        )
        await waitFor(() => {
          expect(shadowMountedThemes).toEqual(['light'])
        })
        const shadowHost = renderedVerified.container.querySelector(
          '[data-plugin-shadow-host="VerifiedShadowThemePlugin"]',
        ) as HTMLElement
        expect(shadowHost.dataset.theme).toBe('light')
        expect(shadowHost.shadowRoot?.querySelector('[data-mp-plugin-root="true"]')?.getAttribute('data-theme')).toBe('light')

        // 3) 社区插件 iframe bridge 握手即收到 light 与 --bg-surface: #ffffff（非暗色静态表 #181a20）
        const sandboxDoc = document.implementation.createHTMLDocument('sandbox-system-theme')
        Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })
        const iframeListeners = new Map<string, Set<(e: unknown) => void>>()
        const iframe = document.createElement('iframe')
        iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
        const fakeContentWindow = {
          postMessage: (msg: unknown) => {
            for (const fn of iframeListeners.get('message') ?? []) {
              fn({ source: fakeParent, data: msg })
            }
          },
        } as unknown as Window
        const fakeParent = {
          postMessage: (msg: unknown) => {
            window.dispatchEvent(new MessageEvent('message', { source: fakeContentWindow, data: msg }))
          },
        }
        Object.defineProperty(iframe, 'contentWindow', {
          value: fakeContentWindow,
          configurable: true,
        })

        const testNonce = 'sys-theme-nonce-abcdef0123456789'
        iframe.setAttribute('src', appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/CommunityThemePlugin/ui/panel.html', testNonce))
        const detachHost = attachCommunityIframeBridge(iframe, managedCommunity.ctx, { nonce: testNonce })
        const fakeIframeWin = {
          parent: fakeParent,
          location: { hash: `#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${testNonce}` },
          btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
          atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
          addEventListener: (type: string, fn: (e: unknown) => void) => {
            if (!iframeListeners.has(type)) iframeListeners.set(type, new Set())
            iframeListeners.get(type)!.add(fn)
          },
          removeEventListener: (type: string, fn: (e: unknown) => void) => {
            iframeListeners.get(type)?.delete(fn)
          },
        }
        const client = bridgeMod.createBridge(fakeIframeWin, sandboxDoc)
        cleanupCommunity = () => {
          client.destroy()
          detachHost()
        }

        expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
        expect(sandboxDoc.documentElement.style.colorScheme).toBe('light')
        expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-surface')).toBe('#ffffff')
        expect(client.getTokens()['--bg-surface']).toBe('#ffffff')
        expect(await client.getTheme()).toBe('light')

        // 4) 运行期切换系统主题（浅 → 深 → 浅）：三类插件与社区 iframe 实时同步，无需刷新
        act(() => {
          emitSystemTheme('dark')
        })
        expect(useUIStore.getState().theme).toBe('dark')
        expect(document.documentElement.dataset.theme).toBe('dark')
        expect(managedOfficial.ctx.getTheme()).toBe('dark')
        expect(managedVerified.ctx.getTheme()).toBe('dark')
        expect(managedCommunity.ctx.getTheme()).toBe('dark')
        expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
        expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-surface')).toBe('#181a20')
        expect(shadowHost.dataset.theme).toBe('dark')

        act(() => {
          emitSystemTheme('light')
        })
        expect(useUIStore.getState().theme).toBe('light')
        expect(document.documentElement.dataset.theme).toBe('light')
        expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
        expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-surface')).toBe('#ffffff')
        expect(shadowHost.dataset.theme).toBe('light')
        expect(shadowMountedThemes).toEqual(['light', 'dark', 'light'])
        expect(officialChanges).toEqual(['dark', 'light'])
        expect(verifiedChanges).toEqual(['dark', 'light'])

        // 5) 切回手动 dark 偏好后，系统切浅色不再影响主站或插件
        act(() => {
          useUIStore.getState().setThemePreference('dark')
        })
        expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
        act(() => {
          emitSystemTheme('light')
        })
        expect(useUIStore.getState().theme).toBe('dark')
        expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      } finally {
        cleanupCommunity?.()
        managedOfficial?.dispose()
        managedVerified?.dispose()
        managedCommunity?.dispose()
        Object.defineProperty(window, 'matchMedia', {
          configurable: true,
          writable: true,
          value: prevMatchMedia,
        })
        syncSystemThemeListener()
        Object.defineProperty(globalThis, 'localStorage', {
          configurable: true,
          value: prevStorage,
        })
        act(() => {
          useUIStore.getState().resetAppearance()
        })
      }
    })
  })

  describe('hostBridge sdk.lucide 图标补齐与防崩溃 Proxy 兜底', () => {
    beforeEach(() => {
      delete window.__MP_PLUGIN_SDK__
    })

    afterEach(() => {
      delete window.__MP_PLUGIN_SDK__
    })

    it('sdk.lucide.Send 已登记并可被 React 正常渲染，且在 EsmPluginMount 旧协议面板中无崩溃', async () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const sdk = initHostPluginSDK()

      expect(sdk.lucide.Send).toBe(pluginIconRegistry.Send)
      expect(sdk.lucide.Send).toBeDefined()

      const SendIcon = sdk.lucide.Send
      const { container } = render(<SendIcon data-testid="sdk-send-icon" className="h-4 w-4" />)
      const svg = container.querySelector('svg[data-testid="sdk-send-icon"]')
      expect(svg).not.toBeNull()
      expect(warnSpy).not.toHaveBeenCalled()

      // 端到端验证官方插件通过 EsmPluginMount 直挂渲染 sdk.lucide.Send
      const FeishuPanel: React.FC<{ pluginId: string; sdk: typeof sdk }> = ({ sdk: panelSdk }) => {
        const PanelSend = panelSdk.lucide.Send
        return (
          <div data-testid="feishu-send-panel">
            <PanelSend data-testid="feishu-send-svg" />
          </div>
        )
      }
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: FeishuPanel,
      }))
      const mounted = render(
        <EsmPluginMount
          pluginId="FeishuWebhook"
          trustLevel="official"
          esmUrl="ui/dist/index.mjs"
          moduleLoader={loader}
        />,
      )
      expect(await screen.findByTestId('feishu-send-panel')).toBeInTheDocument()
      expect(mounted.container.querySelector('svg[data-testid="feishu-send-svg"]')).not.toBeNull()
      expect(warnSpy).not.toHaveBeenCalled()
    })

    it('访问未登记 Lucide 图标降级返回可渲染兜底组件且每图标名仅 warn 一次，特殊属性与原型方法不被 Proxy 劫持', async () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const sdk = initHostPluginSDK()
      const lucideAny = sdk.lucide as unknown as Record<PropertyKey, unknown>

      // 1) 未登记大写开头图标降级返回 Puzzle，且可正常被 React 渲染（无 React error #130）
      const FallbackFirst = lucideAny.NonExistentIconXyz as React.ComponentType<React.SVGProps<SVGSVGElement>>
      const FallbackSecond = lucideAny.NonExistentIconXyz as React.ComponentType<React.SVGProps<SVGSVGElement>>
      expect(FallbackFirst).toBe(pluginIconRegistry.Puzzle)
      expect(FallbackSecond).toBe(pluginIconRegistry.Puzzle)
      expect(warnSpy).toHaveBeenCalledTimes(1)
      expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('NonExistentIconXyz'))

      const { container } = render(<FallbackFirst data-testid="fallback-icon-svg" className="h-4 w-4" />)
      expect(container.querySelector('svg[data-testid="fallback-icon-svg"]')).not.toBeNull()

      // 访问另一个未登记图标，单独再 warn 一次
      const AnotherFallback = lucideAny.AnotherMissingIcon2
      expect(AnotherFallback).toBe(pluginIconRegistry.Puzzle)
      expect(warnSpy).toHaveBeenCalledTimes(2)
      expect(warnSpy).toHaveBeenLastCalledWith(expect.stringContaining('AnotherMissingIcon2'))

      // 2) 特殊互操作属性、Symbol、非大写开头属性不被劫持，也不触发 warn
      expect(lucideAny.then).toBeUndefined()
      expect(lucideAny.__esModule).toBeUndefined()
      expect(lucideAny.default).toBeUndefined()
      expect(lucideAny.toJSON).toBeUndefined()
      expect(lucideAny.$$typeof).toBeUndefined()
      expect(lucideAny[Symbol.toStringTag]).toBeUndefined()
      expect(lucideAny[Symbol.iterator]).toBeUndefined()
      expect(lucideAny.nonUppercaseProp).toBeUndefined()
      expect(lucideAny._privateField).toBeUndefined()
      expect(lucideAny['123Invalid']).toBeUndefined()
      expect(warnSpy).toHaveBeenCalledTimes(2)

      // 3) 原型方法与 Promise.resolve 不受影响（无 thenable 陷阱）
      expect(Object.prototype.toString.call(sdk.lucide)).toBe('[object Object]')
      expect(Object.prototype.hasOwnProperty.call(sdk.lucide, 'Send')).toBe(true)
      expect(typeof sdk.lucide.hasOwnProperty).toBe('function')
      await expect(Promise.resolve(sdk.lucide)).resolves.toBe(sdk.lucide)
      expect(warnSpy).toHaveBeenCalledTimes(2)
    })

    it('社区沙箱在已登录态预先经 /api/v1/plugin/assets-sign 换取免 Cookie 签名 URL，并在收到 ready 或签发失败时稳妥处理', async () => {
      const prevToken = useAuthStore.getState().token
      useAuthStore.setState({ token: 'jwt-mobile-webkit-token' })
      const postSpy = vi
        .spyOn(api, 'post')
        .mockResolvedValueOnce({
          success: true,
          data: {
            url: '/api/v1/plugin/assets-signed/tok-xyz/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
          },
        })
        .mockRejectedValueOnce(new Error('404 legacy host'))

      try {
        const { container, unmount } = render(
          <EsmPluginMount
            pluginId="CloudflareSpeedTest"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html"
            assetsVersion="1.0.0"
          />,
        )

        const iframe = container.querySelector('iframe[data-plugin-iframe="CloudflareSpeedTest"]') as HTMLIFrameElement
        expect(iframe).not.toBeNull()
        await waitFor(() => {
          expect(
            iframe
              .getAttribute('src')
              ?.startsWith('/api/v1/plugin/assets-signed/tok-xyz/CloudflareSpeedTest/ui/panel.html?v=1.0.0#mp_bridge_nonce='),
          ).toBe(true)
        })
        expect(postSpy).toHaveBeenCalledWith('plugin/assets-sign', {
          plugin_id: 'CloudflareSpeedTest',
          path: '/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
        })

        const signedNonce = extractBridgeNonceFromUrl(iframe.getAttribute('src'))
        expect(signedNonce).toBeTruthy()

        // 模拟沙箱发送 ready，即使未触发 iframe onLoad 也能立即消除骨架屏
        const fakeWin = { postMessage: vi.fn() }
        Object.defineProperty(iframe, 'contentWindow', { configurable: true, value: fakeWin })
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeWin as unknown as Window,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: signedNonce },
          }),
        )
        await waitFor(() => {
          expect(screen.queryByTestId('community-iframe-skeleton')).toBeNull()
        })
        unmount()

        // 兼容旧版宿主（assets-sign 失败）自动回退原 /api/v1/plugin/assets/...
        const { container: cFallback } = render(
          <EsmPluginMount
            pluginId="CloudflareSpeedTest"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframeFallback = cFallback.querySelector(
          'iframe[data-plugin-iframe="CloudflareSpeedTest"]',
        ) as HTMLIFrameElement
        await waitFor(() => {
          expect(
            iframeFallback
              .getAttribute('src')
              ?.startsWith('/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html?v=1.0.0#mp_bridge_nonce='),
          ).toBe(true)
        })
      } finally {
        postSpy.mockRestore()
        useAuthStore.setState({ token: prevToken })
      }
    })
  })

  describe('独立插件仓零主程序耦合（非硬编码官方插件 + 自包含样式表）', () => {
    it('未列入硬编码白名单的新官方插件凭借 trustLevel="official" 可自动解析默认 ESM 入口并直挂', async () => {
      expect(OFFICIAL_BUILTIN_PLUGINS.has('FutureOfficialPlugin')).toBe(false)

      const FuturePanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
        <div data-testid="future-official-panel">Future {pluginId}</div>
      )
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: FuturePanel,
      }))

      render(
        <EsmPluginMount
          pluginId="FutureOfficialPlugin"
          trustLevel="official"
          assetsVersion="1.0.0-abc12345"
          moduleLoader={loader}
        />,
      )

      expect(await screen.findByTestId('future-official-panel')).toHaveTextContent('Future FutureOfficialPlugin')
      expect(loader).toHaveBeenCalledWith(
        '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/index.mjs?v=1.0.0-abc12345',
      )
    })

    it('resolvePluginEsmUrl 对显式 community 等级强制 Fail-Closed（即使 ID 碰撞历史官方名单）', () => {
      expect(resolvePluginEsmUrl('AutoSignIn', undefined, '1.0.0', 'community')).toBeUndefined()
      expect(resolvePluginEsmUrl('AutoSignIn', 'ui/dist/index.mjs', '1.0.0', 'community')).toBeUndefined()
      expect(resolvePluginEsmUrl('FutureOfficialPlugin', undefined, '1.0.0', 'official')).toBe(
        '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/index.mjs?v=1.0.0',
      )
    })

    it('legacy_react 官方插件提供 esmCss 时按宿主样式去重并分层挂载，不覆盖主站 .hidden/xl:flex，卸载时彻底清理', async () => {
      // 模拟主站已加载的 Tailwind v4 样式表（含 AppShell 依赖的 .hidden 与 xl:flex）
      const hostStyle = document.createElement('style')
      hostStyle.textContent = '@layer utilities{.hidden{display:none}.flex{display:flex}@media (width >= 80rem){.xl\\:flex{display:flex}}}'
      document.head.appendChild(hostStyle)

      // 模拟老版本兜底内联样式残留，确认新版正式挂载后会安全清理
      const staleInline = document.createElement('style')
      staleInline.setAttribute('data-mp-plugin-inline-css', 'FutureOfficialPlugin')
      staleInline.textContent = '.stale{}'
      document.head.appendChild(staleInline)

      const pluginCssPayload =
        '@layer utilities{.hidden{display:none}.w-\\[333px\\]{width:333px}@media (width >= 64rem){.lg\\:grid-cols-5{grid-template-columns:repeat(5,minmax(0,1fr))}}}'

      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(pluginCssPayload, { status: 200, headers: { 'Content-Type': 'text/css' } }),
      )

      try {
        const StyledPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
          <div data-testid="styled-legacy-panel">Styled {pluginId}</div>
        )
        const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
          default: StyledPanel,
        }))

        const { unmount, container } = render(
          <EsmPluginMount
            pluginId="FutureOfficialPlugin"
            trustLevel="official"
            esmUrl="ui/dist/index.mjs"
            esmCss="ui/dist/style.css"
            assetsVersion="1.2.0-deadbeef"
            moduleLoader={loader}
          />,
        )

        expect(await screen.findByTestId('styled-legacy-panel')).toBeInTheDocument()
        expect(container.querySelector('[data-mp-plugin-scope="FutureOfficialPlugin"]')).not.toBeNull()

        await waitFor(() => {
          expect(
            document.head.querySelector('style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="base"]'),
          ).not.toBeNull()
        })

        expect(fetchSpy).toHaveBeenCalledWith(
          '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/style.css?v=1.2.0-deadbeef',
          expect.objectContaining({ credentials: 'same-origin' }),
        )

        const baseStyleEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="base"]',
        )!
        const respStyleEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="responsive"]',
        )!

        // 1) 主站已有的 .hidden 已被去重剔除，绝不污染 AppShell 响应式布局
        expect(baseStyleEl.textContent).not.toContain('.hidden')
        // 2) 插件独有基础类 .w-[333px] 保留并前插于主站样式表之前
        expect(baseStyleEl.textContent).toContain('.w-\\[333px\\]')
        expect(
          Boolean(baseStyleEl.compareDocumentPosition(hostStyle) & Node.DOCUMENT_POSITION_FOLLOWING),
        ).toBe(true)
        // 3) 插件独有响应式类 lg:grid-cols-5 追加于主站样式表之后
        expect(respStyleEl).not.toBeNull()
        expect(respStyleEl.textContent).toContain('.lg\\:grid-cols-5')
        expect(
          Boolean(hostStyle.compareDocumentPosition(respStyleEl) & Node.DOCUMENT_POSITION_FOLLOWING),
        ).toBe(true)
        // 4) 残留老兜底内联样式已清理
        expect(document.head.querySelector('style[data-mp-plugin-inline-css="FutureOfficialPlugin"]')).toBeNull()

        unmount()
        expect(document.head.querySelector('style[data-mp-plugin-css="FutureOfficialPlugin"]')).toBeNull()
      } finally {
        fetchSpy.mockRestore()
        hostStyle.remove()
        staleInline.remove()
      }
    })

    it('Light DOM 伴生样式前插时保持全局 @layer 声明顺序、解析转义引号并隔离 @media(hover:hover) 与 @supports 去重', async () => {
      // 模拟真实编译后的多层级 Tailwind v4 宿主样式表（含转义引号、组合器空格与 color-mix @supports）
      const hostStyle = document.createElement('style')
      hostStyle.textContent = [
        '@layer properties{@supports(animation-timeline:scroll()){*,::before,::after{--tw-border-style:solid}}}',
        '@layer theme{:root{--spacing:.25rem}}',
        '@layer base{*,::after,::before{margin:0;padding:0;border:0 solid}}',
        '@layer components{.mp-card{border-radius:12px}}',
        '@layer utilities{',
        '.before\\:content-\\[\\\'\\\'\\]:before{content:""}',
        ':where(.space-y-2 > :not(:last-child)){margin-bottom:.5rem}',
        '@supports (color:color-mix(in lab,red,red)){.border-\\[color-mix\\(in_srgb\\,var\\(--accent-primary\\)_42\\%\\,transparent\\)\\]{border-color:red}}',
        '@media (width >= 40rem){.sm\\:flex{display:flex}}',
        '}',
      ].join('\n')
      document.head.appendChild(hostStyle)

      const pluginCssPayload = [
        '@layer properties{@supports(animation-timeline:scroll()){*,::before,::after{--tw-shadow:0 0 #0000}}}',
        '@layer utilities{',
        ':where(.space-y-2>:not(:last-child)){margin-bottom:.5rem}',
        '.w-\\[377px\\]{width:377px}',
        '@media(hover:hover){.hover\\:bg-plugin:hover{background:red}}',
        '@supports (color:color-mix(in lab,red,red)){.border-\\[color-mix\\(in_srgb\\,var\\(--accent-primary\\)_42\\%\\,transparent\\)\\]{border-color:red}.bg-plugin-mix{background:blue}}',
        '@media(min-width:40rem){.sm\\:flex{display:flex}.sm\\:w-\\[420px\\]{width:420px}}',
        '}',
      ].join('\n')

      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(pluginCssPayload, { status: 200, headers: { 'Content-Type': 'text/css' } }),
      )

      try {
        const StyledPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
          <div data-testid="cascade-guard-panel">Cascade {pluginId}</div>
        )
        const loader = vi.fn(async (): Promise<EsmModuleExports> => ({ default: StyledPanel }))

        const { unmount } = render(
          <EsmPluginMount
            pluginId="CascadeGuardPlugin"
            trustLevel="official"
            esmUrl="ui/dist/index.mjs"
            esmCss="ui/dist/style.css"
            assetsVersion="1.2.3"
            moduleLoader={loader}
          />,
        )

        expect(await screen.findByTestId('cascade-guard-panel')).toBeInTheDocument()
        await waitFor(() => {
          expect(
            document.head.querySelector('style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="base"]'),
          ).not.toBeNull()
        })

        const baseEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="base"]',
        )!
        const respEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="responsive"]',
        )!

        // 1) 文档顺序首次注册的 @layer 严格维持 properties < theme < base < components < utilities（杜绝 Preflight 压倒 utilities）
        const firstSeenLayers: string[] = []
        const registerLayer = (name: string) => {
          const clean = name.trim()
          if (clean && !firstSeenLayers.includes(clean)) firstSeenLayers.push(clean)
        }
        const styleNodes = Array.from(document.head.querySelectorAll('style'))
        for (const el of styleNodes) {
          const text = el.textContent || ''
          const re = /@layer\s+([^;{]+)\s*([;{])/g
          let match: RegExpExecArray | null
          while ((match = re.exec(text)) !== null) {
            if (match[2] === ';') {
              match[1].split(',').forEach(registerLayer)
            } else {
              registerLayer(match[1])
            }
          }
        }
        expect(firstSeenLayers.indexOf('properties')).toBeGreaterThanOrEqual(0)
        expect(firstSeenLayers.indexOf('properties')).toBeLessThan(firstSeenLayers.indexOf('theme'))
        expect(firstSeenLayers.indexOf('theme')).toBeLessThan(firstSeenLayers.indexOf('base'))
        expect(firstSeenLayers.indexOf('base')).toBeLessThan(firstSeenLayers.indexOf('components'))
        expect(firstSeenLayers.indexOf('components')).toBeLessThan(firstSeenLayers.indexOf('utilities'))

        // 2) baseEl 内 @layer properties 位于 @layer utilities 之前，且包含插件独有 @media(hover:hover) 与 @supports 独有类
        const baseText = baseEl.textContent || ''
        expect(baseText.indexOf('@layer properties{')).toBeGreaterThan(-1)
        expect(baseText.indexOf('@layer properties{')).toBeLessThan(baseText.indexOf('@layer utilities{'))
        expect(baseText).toContain('.w-\\[377px\\]')
        expect(baseText).toContain('@media(hover:hover)')
        expect(baseText).toContain('.bg-plugin-mix')
        // 宿主已存在的 combinator / @supports 规则均被精准去重（尽管宿主样式表前面存在 escaped quotes）
        expect(baseText).not.toContain('space-y-2')
        expect(baseText).not.toContain('accent-primary')

        // 3) respEl 仅包含视口断点下的插件独有类，跳过已在宿主 (width >= 40rem) 定义的 .sm:flex，也不夹带 hover 媒体查询
        const respText = respEl.textContent || ''
        expect(respText).toContain('.sm\\:w-\\[420px\\]')
        expect(respText).not.toContain('.sm\\:flex')
        expect(respText).not.toContain('hover:hover')

        unmount()
      } finally {
        fetchSpy.mockRestore()
        hostStyle.remove()
      }
    })
  })

  describe('Issue #484: community iframe 文档代际、nonce 握手门禁与导航隔离', () => {
    const waitForBridgeNonce = async (iframe: HTMLIFrameElement): Promise<string> => {
      let nonce: string | null = null
      await waitFor(() => {
        nonce = extractBridgeNonceFromUrl(iframe.getAttribute('src'))
        expect(nonce).toBeTruthy()
      })
      return nonce!
    }

    it('握手门禁：完成匹配 nonce 的 ready 前拒绝 fetch/signUrl/resize、伪造 ready 与非 opaque origin，合法握手后正常放行', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true, secret: 'plugin-data' }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        }),
      )
      const proxySignCalls: unknown[] = []
      vi.spyOn(api, 'post').mockImplementation(async (endpoint, body) => {
        if (endpoint === 'plugin/assets-sign') {
          return {
            success: true,
            data: { url: '/api/v1/plugin/assets-signed/tok-guard/NavGuardPlug/ui/panel.html?v=1.0.0' },
          } as never
        }
        if (endpoint === 'plugin/proxy-sign') {
          proxySignCalls.push(body)
          return {
            success: true,
            data: { url: '/api/v1/plugin/proxy/NavGuardPlug/file?sig=abc' },
          } as never
        }
        return {} as never
      })

      const { container } = render(
        <EsmPluginMount
          pluginId="NavGuardPlug"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/NavGuardPlug/ui/panel.html"
          assetsVersion="1.0.0"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="NavGuardPlug"]') as HTMLIFrameElement
      expect(iframe).not.toBeNull()
      const bridgeNonce = await waitForBridgeNonce(iframe)

      const postedToIframe: Array<Record<string, unknown>> = []
      const fakeContentWindow = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      // 1) 未完成 ready 握手前：无 nonce / 错误 nonce / 即使携带正确 nonce 的 request 与 resize 全部拒绝
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'pre-handshake-1',
              method: 'fetch',
              payload: { path: '/status', method: 'GET' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'pre-handshake-2',
              nonce: bridgeNonce,
              method: 'signUrl',
              payload: { path: '/file' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'resize',
              height: 999,
              nonce: bridgeNonce,
            },
          }),
        )
        // 无 nonce / 伪造 nonce / 非 opaque origin 的 ready 均不得解锁
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready' },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: 'forged-nonce' },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'https://attacker.example',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })

      expect(fetchSpy).not.toHaveBeenCalled()
      expect(proxySignCalls).toHaveLength(0)
      expect(postedToIframe).toHaveLength(0)
      expect(iframe.style.height).not.toBe('999px')

      // 2) 使用匹配 nonce 与 opaque origin 完成合法握手后，fetch 与 signUrl 正常放行
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })
      const themeMsg = postedToIframe.find(m => m.type === 'theme')
      expect(themeMsg).toBeDefined()
      expect(themeMsg?.nonce).toBeUndefined()

      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'ok-fetch-1',
              nonce: bridgeNonce,
              method: 'fetch',
              payload: { path: '/status', method: 'GET' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'ok-sign-1',
              nonce: bridgeNonce,
              method: 'signUrl',
              payload: { path: '/file' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            type: 'response',
            id: 'ok-fetch-1',
            ok: true,
          }),
        )
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            type: 'response',
            id: 'ok-sign-1',
            ok: true,
            data: { url: '/api/v1/plugin/proxy/NavGuardPlug/file?sig=abc' },
          }),
        )
      })
      // 宿主全部出站 response/theme/refresh 绝不携带入站认证 nonce
      for (const outbound of postedToIframe) {
        expect(outbound.nonce).toBeUndefined()
      }
    })

    it('iframe 导航至外部文档（二次 load，同一 WindowProxy）后永久吊销会话，拒绝外部请求与伪造 ready，且不推送主题/刷新', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ cookie: 'sensitive-value' }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        }),
      )
      const proxySignCalls: unknown[] = []
      vi.spyOn(api, 'post').mockImplementation(async (endpoint, body) => {
        if (endpoint === 'plugin/assets-sign') {
          return {
            success: true,
            data: { url: '/api/v1/plugin/assets-signed/tok-escape/NavEscapePlug/ui/index.html?v=1.0.0' },
          } as never
        }
        if (endpoint === 'plugin/proxy-sign') {
          proxySignCalls.push(body)
          return {
            success: true,
            data: { url: '/api/v1/plugin/proxy/NavEscapePlug/secret?sig=xyz' },
          } as never
        }
        return {} as never
      })

      const { container } = render(
        <EsmPluginMount
          pluginId="NavEscapePlug"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/NavEscapePlug/ui/index.html"
          assetsVersion="1.0.0"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="NavEscapePlug"]') as HTMLIFrameElement
      const bridgeNonce = await waitForBridgeNonce(iframe)

      const postedToIframe: Array<Record<string, unknown>> = []
      // 同一 WindowProxy 引用在 iframe 跨文档导航后保持不变
      const sharedWindowProxy = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: sharedWindowProxy,
        configurable: true,
      })

      // 初始受信任文档完成 load 与 ready 握手
      act(() => {
        iframe.dispatchEvent(new Event('load'))
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })
      expect(postedToIframe.some(m => m.type === 'theme')).toBe(true)

      // 模拟插件执行 location.href = 'https://attacker.example/bridge-test.html' 触发二次 load
      postedToIframe.length = 0
      act(() => {
        iframe.dispatchEvent(new Event('load'))
      })

      // 外部文档使用相同 WindowProxy 尝试发起 fetch、signUrl 及伪造/重放 ready，均必须被彻底拒绝
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready' },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: 'attacker-nonce' },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'attacker-1',
              method: 'fetch',
              payload: { path: '/cookie/reveal', method: 'POST', body: '{}' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'attacker-2',
              nonce: bridgeNonce,
              method: 'fetch',
              payload: { path: '/cookie/reveal', method: 'POST', body: '{}' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'attacker-3',
              nonce: bridgeNonce,
              method: 'signUrl',
              payload: { path: '/secret' },
            },
          }),
        )
        // 宿主切换主题也不得再向已导航的外部文档 postMessage
        useUIStore.getState().setTheme('light')
      })

      expect(fetchSpy).not.toHaveBeenCalled()
      expect(proxySignCalls).toHaveLength(0)
      expect(postedToIframe).toHaveLength(0)
    })

    it('旧文档在导航前发起的异步 pending 请求在导航后 resolve/reject 时，绝不向新文档 postMessage 敏感响应', async () => {
      let resolvePendingFetch!: (res: Response) => void
      let rejectPendingSign!: (err: Error) => void

      const fetchPromise = new Promise<Response>(resolve => {
        resolvePendingFetch = resolve
      })
      const signPromise = new Promise<never>((_resolve, reject) => {
        rejectPendingSign = reject
      })

      vi.spyOn(globalThis, 'fetch').mockReturnValueOnce(fetchPromise)
      vi.spyOn(api, 'post').mockImplementation(async endpoint => {
        if (endpoint === 'plugin/assets-sign') {
          return {
            success: true,
            data: { url: '/api/v1/plugin/assets-signed/tok-pend/PendingLeakPlug/ui/index.html?v=1.0.0' },
          } as never
        }
        return signPromise
      })

      const { container } = render(
        <EsmPluginMount
          pluginId="PendingLeakPlug"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/PendingLeakPlug/ui/index.html"
          assetsVersion="1.0.0"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="PendingLeakPlug"]') as HTMLIFrameElement
      const bridgeNonce = await waitForBridgeNonce(iframe)

      const postedToIframe: Array<Record<string, unknown>> = []
      const sharedWindowProxy = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: sharedWindowProxy,
        configurable: true,
      })

      // 初始受信任文档完成 load 与握手，并发起两个尚未完成的异步请求
      act(() => {
        iframe.dispatchEvent(new Event('load'))
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: bridgeNonce },
          }),
        )
      })

      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'pending-secret-fetch',
              nonce: bridgeNonce,
              method: 'fetch',
              payload: { path: '/cookie/reveal', method: 'POST', body: '{}' },
            },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'pending-secret-sign',
              nonce: bridgeNonce,
              method: 'signUrl',
              payload: { path: '/secret.bin' },
            },
          }),
        )
      })

      // 在异步请求尚未返回时，iframe 导航至外部文档（二次 load）
      postedToIframe.length = 0
      act(() => {
        iframe.dispatchEvent(new Event('load'))
      })

      // 导航完成后旧的异步请求 resolve（含敏感响应）与 reject
      await act(async () => {
        resolvePendingFetch(
          new Response(JSON.stringify({ cookie: 'SUPER_SECRET_COOKIE' }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          }),
        )
        rejectPendingSign(new Error('secret error detail'))
        await Promise.resolve()
        await Promise.resolve()
      })

      // 两个过期代际的响应均被彻底丢弃，绝不投递给新文档
      expect(postedToIframe).toHaveLength(0)
    })

    it('bridge.js 在 pagehide 触发时立刻发送 unload 吊销会话，即使外部文档挂起延迟二次 load 也不泄露 pending 响应', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      let resolveSecret!: (res: Response) => void
      vi.spyOn(globalThis, 'fetch').mockImplementationOnce(
        () =>
          new Promise<Response>(resolve => {
            resolveSecret = resolve
          }),
      )

      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-pagehide')
      Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })
      const iframeListeners = new Map<string, Set<(e: unknown) => void>>()
      const postedToIframe: Array<Record<string, unknown>> = []

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const nonce = 'pagehide-nonce-0011223344556677'
      iframe.setAttribute('src', appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/PageHidePlug/ui/index.html', nonce))

      const sharedWindowProxy = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
          for (const fn of iframeListeners.get('message') ?? []) {
            fn({ source: fakeParent, data: msg })
          }
        },
      } as unknown as Window
      const fakeParent = {
        postMessage: (msg: unknown) => {
          window.dispatchEvent(new MessageEvent('message', { origin: 'null', source: sharedWindowProxy, data: msg }))
        },
      }
      Object.defineProperty(iframe, 'contentWindow', {
        value: sharedWindowProxy,
        configurable: true,
      })

      const managed = createPluginMountContext({
        pluginId: 'PageHidePlug',
        trustLevel: 'community',
        portalRoot: null,
      })
      const revokedReasons: string[] = []
      const detachHost = attachCommunityIframeBridge(iframe, managed.ctx, {
        nonce,
        onRevoked: reason => revokedReasons.push(reason),
      })

      const fakeIframeWin = {
        parent: fakeParent,
        location: { hash: `#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${nonce}` },
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!iframeListeners.has(type)) iframeListeners.set(type, new Set())
          iframeListeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          iframeListeners.get(type)?.delete(fn)
        },
      }

      const client = bridgeMod.createBridge(fakeIframeWin, sandboxDoc)
      // nonce 仅保存在闭包内，不暴露在客户端对象上
      expect((client as unknown as Record<string, unknown>).nonce).toBeUndefined()

      // 发起 pending fetch
      const pendingPromise = client.fetch('/secret').catch(err => err)
      postedToIframe.length = 0

      // 文档导航离开触发 pagehide（外部文档尚未触发第二次 load）
      for (const fn of Array.from(iframeListeners.get('pagehide') ?? [])) {
        fn({ type: 'pagehide' })
      }
      expect(revokedReasons).toEqual(['unload'])

      // 后端此时返回敏感数据，但宿主已吊销旧代际，绝不 postMessage 给新文档
      await act(async () => {
        resolveSecret(
          new Response(JSON.stringify({ token: 'DO_NOT_LEAK' }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          }),
        )
        await pendingPromise
        await Promise.resolve()
      })
      expect(postedToIframe).toHaveLength(0)

      // 外部文档随后发送伪造 ready 或 request 仍全部拒绝
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: 'null',
          source: sharedWindowProxy,
          data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce },
        }),
      )
      expect(postedToIframe).toHaveLength(0)

      detachHost()
      managed.dispose()
    })

    it('URL fragment 拼接保留已有 hash 路由，且宿主重挂载后签发全新 nonce 正常恢复', async () => {
      expect(
        appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/Foo/ui/index.html?v=1#/settings', 'n1'),
      ).toBe('/api/v1/plugin/assets/Foo/ui/index.html?v=1#/settings&mp_bridge_nonce=n1')
      expect(
        extractBridgeNonceFromUrl('/api/v1/plugin/assets/Foo/ui/index.html?v=1#/settings&mp_bridge_nonce=n1'),
      ).toBe('n1')
      expect(
        appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/Foo/ui/index.html#/settings&mp_bridge_nonce=n1', 'n2'),
      ).toBe('/api/v1/plugin/assets/Foo/ui/index.html#/settings&mp_bridge_nonce=n2')

      // 验证卸载时在途 pending 请求静默丢弃，且重挂载获得全新 nonce 并可重新正常工作
      let resolveFirst!: (res: Response) => void
      const fetchSpy = vi
        .spyOn(globalThis, 'fetch')
        .mockImplementationOnce(
          () =>
            new Promise<Response>(resolve => {
              resolveFirst = resolve
            }),
        )
        .mockResolvedValueOnce(
          new Response(JSON.stringify({ reloaded: true }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          }),
        )

      vi.spyOn(api, 'post').mockResolvedValue({
        success: true,
        data: { url: '/api/v1/plugin/assets-signed/tok-remount/RemountPlug/ui/index.html?v=1.0.0' },
      } as never)

      const first = render(
        <EsmPluginMount
          pluginId="RemountPlug"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/RemountPlug/ui/index.html"
          assetsVersion="1.0.0"
        />,
      )
      const iframe1 = first.container.querySelector('iframe[data-plugin-iframe="RemountPlug"]') as HTMLIFrameElement
      const nonce1 = await waitForBridgeNonce(iframe1)
      const posted1: Array<Record<string, unknown>> = []
      const win1 = { postMessage: (msg: Record<string, unknown>) => posted1.push(msg) } as unknown as Window
      Object.defineProperty(iframe1, 'contentWindow', { value: win1, configurable: true })

      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: win1,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: nonce1 },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: win1,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'first-pending',
              nonce: nonce1,
              method: 'fetch',
              payload: { path: '/state' },
            },
          }),
        )
      })
      posted1.length = 0
      first.unmount()

      await act(async () => {
        resolveFirst(new Response(JSON.stringify({ stale: true }), { status: 200 }))
        await Promise.resolve()
      })
      expect(posted1).toHaveLength(0)

      // 重挂载后获得全新 nonce，可正常完成握手与请求
      const second = render(
        <EsmPluginMount
          pluginId="RemountPlug"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/RemountPlug/ui/index.html"
          assetsVersion="1.0.0"
        />,
      )
      const iframe2 = second.container.querySelector('iframe[data-plugin-iframe="RemountPlug"]') as HTMLIFrameElement
      const nonce2 = await waitForBridgeNonce(iframe2)
      expect(nonce2).not.toBe(nonce1)

      const posted2: Array<Record<string, unknown>> = []
      const win2 = { postMessage: (msg: Record<string, unknown>) => posted2.push(msg) } as unknown as Window
      Object.defineProperty(iframe2, 'contentWindow', { value: win2, configurable: true })

      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: win2,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce: nonce2 },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: win2,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'second-ok',
              nonce: nonce2,
              method: 'fetch',
              payload: { path: '/state' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(posted2).toContainEqual(
          expect.objectContaining({
            type: 'response',
            id: 'second-ok',
            ok: true,
          }),
        )
      })
      for (const outbound of posted2) {
        expect(outbound.nonce).toBeUndefined()
      }
      expect(fetchSpy).toHaveBeenCalledTimes(2)
      second.unmount()
    })

    it('宿主出站 response/theme/refresh 绝不回传入站认证 nonce', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        }),
      )

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const nonce = 'outbound-zero-leak-nonce-99887766'
      iframe.setAttribute('src', appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/NoLeakPlug/ui/index.html', nonce))

      const outboundMessages: Array<Record<string, unknown>> = []
      const fakeWin = {
        postMessage: (msg: Record<string, unknown>) => {
          outboundMessages.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', { value: fakeWin, configurable: true })

      const managed = createPluginMountContext({
        pluginId: 'NoLeakPlug',
        trustLevel: 'community',
        portalRoot: null,
        surface: 'dashboard',
        widgetId: 'w-1',
      })
      const detach = attachCommunityIframeBridge(iframe, managed.ctx, { nonce })

      try {
        act(() => {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: fakeWin,
              data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce },
            }),
          )
        })
        act(() => {
          managed.emitRefresh()
          useUIStore.getState().setTheme('light')
        })
        await act(async () => {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: fakeWin,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'request',
                id: 'req-no-nonce-leak',
                nonce,
                method: 'fetch',
                payload: { path: '/ping', method: 'GET' },
              },
            }),
          )
        })

        await waitFor(() => {
          expect(outboundMessages.some(m => m.type === 'theme')).toBe(true)
          expect(outboundMessages.some(m => m.type === 'refresh')).toBe(true)
          expect(outboundMessages.some(m => m.type === 'response' && m.id === 'req-no-nonce-leak')).toBe(true)
        })

        for (const msg of outboundMessages) {
          expect(msg.nonce).toBeUndefined()
          expect(JSON.stringify(msg)).not.toContain(nonce)
        }
      } finally {
        detach()
        managed.dispose()
      }
    })

    it('bridge.js 与宿主通过 MessageChannel 专属端口物理隔离通信：不走 contentWindow.postMessage，导航后关闭端口并丢弃 pending 响应', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      let resolvePending!: (res: Response) => void
      const fetchSpy = vi
        .spyOn(globalThis, 'fetch')
        .mockResolvedValueOnce(
          new Response(JSON.stringify({ ok: true, via: 'port' }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          }),
        )
        .mockImplementationOnce(
          () =>
            new Promise<Response>(resolve => {
              resolvePending = resolve
            }),
        )

      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-mc')
      Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })
      const iframeListeners = new Map<string, Set<(e: unknown) => void>>()

      // 构建可控双向 MessageChannel，精准追踪端口消息与 close()
      interface TrackedPort {
        onmessage: ((ev: { data: unknown; target: TrackedPort }) => void) | null
        closed: boolean
        sent: Array<Record<string, unknown>>
        postMessage: (data: unknown) => void
        start: () => void
        close: () => void
      }
      const createdChannels: Array<{ port1: TrackedPort; port2: TrackedPort }> = []
      class TrackedMessageChannel {
        port1: TrackedPort
        port2: TrackedPort
        constructor() {
          const makePort = (): TrackedPort => ({
            onmessage: null,
            closed: false,
            sent: [],
            postMessage: () => {},
            start: () => {},
            close: function () {
              this.closed = true
            },
          })
          this.port1 = makePort()
          this.port2 = makePort()
          this.port1.postMessage = (data: unknown) => {
            if (this.port1.closed || this.port2.closed) return
            this.port1.sent.push(data as Record<string, unknown>)
            this.port2.onmessage?.({ data, target: this.port2 })
          }
          this.port2.postMessage = (data: unknown) => {
            if (this.port2.closed || this.port1.closed) return
            this.port2.sent.push(data as Record<string, unknown>)
            this.port1.onmessage?.({ data, target: this.port1 })
          }
          createdChannels.push({ port1: this.port1, port2: this.port2 })
        }
      }

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const nonce = 'mc-port-nonce-0123456789abcdef'
      iframe.setAttribute('src', appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/PortPlug/ui/index.html', nonce))

      const windowPostMessageSpy = vi.fn()
      const sharedWindowProxy = {
        postMessage: windowPostMessageSpy,
      } as unknown as Window
      const fakeParent = {
        postMessage: (msg: unknown, _targetOrigin?: string, transfer?: unknown[]) => {
          const ev = new MessageEvent('message', {
            origin: 'null',
            source: sharedWindowProxy,
            data: msg,
          })
          if (transfer && transfer.length > 0) {
            Object.defineProperty(ev, 'ports', { value: transfer, configurable: true })
          }
          window.dispatchEvent(ev)
        },
      }
      Object.defineProperty(iframe, 'contentWindow', {
        value: sharedWindowProxy,
        configurable: true,
      })

      const managed = createPluginMountContext({
        pluginId: 'PortPlug',
        trustLevel: 'community',
        portalRoot: null,
        surface: 'dashboard',
        widgetId: 'mc-1',
      })
      const revokedReasons: string[] = []
      const detachHost = attachCommunityIframeBridge(iframe, managed.ctx, {
        nonce,
        onRevoked: reason => revokedReasons.push(reason),
      })

      const fakeIframeWin = {
        parent: fakeParent,
        location: { hash: `#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${nonce}` },
        MessageChannel: TrackedMessageChannel,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!iframeListeners.has(type)) iframeListeners.set(type, new Set())
          iframeListeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          iframeListeners.get(type)?.delete(fn)
        },
      }

      // 初始 load + bridge.js 经由 MessageChannel 完成 ready 握手
      iframe.dispatchEvent(new Event('load'))
      const client = bridgeMod.createBridge(fakeIframeWin, sandboxDoc)
      expect(createdChannels).toHaveLength(1)
      const { port1: clientPort, port2: hostPort } = createdChannels[0]

      // 1) 初始 theme、refresh 及 fetch response 全部经由 hostPort 投递，contentWindow.postMessage 为 0 次，且绝不含 nonce
      expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      act(() => {
        useUIStore.getState().setTheme('light')
        managed.emitRefresh()
      })
      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')

      const res = await client.fetch('/ok')
      expect(await res.json()).toEqual({ ok: true, via: 'port' })
      expect(windowPostMessageSpy).not.toHaveBeenCalled()
      expect(hostPort.sent.some(m => m.type === 'theme')).toBe(true)
      expect(hostPort.sent.some(m => m.type === 'refresh')).toBe(true)
      expect(hostPort.sent.some(m => m.type === 'response' && m.ok === true)).toBe(true)
      for (const msg of hostPort.sent) {
        expect(msg.nonce).toBeUndefined()
        expect(JSON.stringify(msg)).not.toContain(nonce)
      }

      // 2) 升级为专属 MessagePort 后，绕过端口直接经 window message 发送的请求（即使带正确 nonce）必须被拒绝
      const fetchCountBeforeWindowReq = fetchSpy.mock.calls.length
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: 'null',
          source: sharedWindowProxy,
          data: {
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            version: MP_PLUGIN_BRIDGE_VERSION,
            type: 'request',
            id: 'bypass-port-req',
            nonce,
            method: 'fetch',
            payload: { path: '/should-not-run', method: 'GET' },
          },
        }),
      )
      expect(fetchSpy).toHaveBeenCalledTimes(fetchCountBeforeWindowReq)

      // 3) 发起 pending 请求后触发二次 load（模拟外部导航），端口被立即关闭、pending 响应绝不投递、后续 port 消息也被拒绝
      const pendingFetch = client.fetch('/secret-pending').catch(err => err)
      const hostSentCountBeforeNav = hostPort.sent.length

      act(() => {
        iframe.dispatchEvent(new Event('load'))
      })
      expect(revokedReasons).toEqual(['navigation'])
      expect(hostPort.closed).toBe(true)
      expect(hostPort.onmessage).toBeNull()

      // 导航后经由端口（或强行回调）再发请求均被拒绝
      clientPort.postMessage({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'request',
        id: 'after-nav-port-req',
        nonce,
        method: 'fetch',
        payload: { path: '/after-nav', method: 'GET' },
      })
      expect(fetchSpy).toHaveBeenCalledTimes(fetchCountBeforeWindowReq + 1)

      // 旧 pending 敏感响应在导航后返回，绝不经端口或 contentWindow 投递
      await act(async () => {
        resolvePending(
          new Response(JSON.stringify({ secret: 'LEAK_FORBIDDEN' }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          }),
        )
        await Promise.resolve()
        await Promise.resolve()
      })
      expect(hostPort.sent).toHaveLength(hostSentCountBeforeNav)
      expect(windowPostMessageSpy).not.toHaveBeenCalled()

      client.destroy()
      await pendingFetch
      detachHost()
      managed.dispose()
    })

    it('CommunityIframeMount 通过 useLayoutEffect 在 DOM commit 同步绑定首次 load 监听，不漏掉缓存首帧 load', async () => {
      const prevToken = useAuthStore.getState().token
      // 模拟无 authToken 同步直出 resolvedSrc 的场景（首帧 commit 立刻带 src）
      vi.restoreAllMocks()
      useAuthStore.setState({ token: null })
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true }), { status: 200 }),
      )

      try {
        const { container } = render(
          <EsmPluginMount
            pluginId="CachedLoadPlug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/CachedLoadPlug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )

        const iframe = container.querySelector('iframe[data-plugin-iframe="CachedLoadPlug"]') as HTMLIFrameElement
        expect(iframe).not.toBeNull()
        const nonce = extractBridgeNonceFromUrl(iframe.getAttribute('src'))
        expect(nonce).toBeTruthy()

        const posted: Array<Record<string, unknown>> = []
        const sharedWin = { postMessage: (msg: Record<string, unknown>) => posted.push(msg) } as unknown as Window
        Object.defineProperty(iframe, 'contentWindow', { value: sharedWin, configurable: true })

        // 在 render 返回后立即同步触发首次 load（模拟命中浏览器缓存，未经历异步绘制周期），随后完成握手
        act(() => {
          iframe.dispatchEvent(new Event('load'))
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: sharedWin,
              data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce },
            }),
          )
        })
        expect(posted.some(m => m.type === 'theme')).toBe(true)

        // 紧接着外部导航触发第二次 load：由于首次 load 已被 useLayoutEffect 捕获，本次立即吊销会话
        posted.length = 0
        act(() => {
          iframe.dispatchEvent(new Event('load'))
        })

        await act(async () => {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: sharedWin,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'request',
                id: 'after-cached-nav',
                nonce,
                method: 'fetch',
                payload: { path: '/secret', method: 'GET' },
              },
            }),
          )
        })

        expect(fetchSpy).not.toHaveBeenCalled()
        expect(posted).toHaveLength(0)
      } finally {
        useAuthStore.setState({ token: prevToken })
      }
    })

    it('普通成员在 ESM 与社区沙箱 iframe 场景下均可通过 callAction 携带成员 JWT 调用声明为 user 的插件动作', async () => {
      const origAuthState = useAuthStore.getState()
      vi.spyOn(useAuthStore, 'getState').mockReturnValue({
        ...origAuthState,
        token: 'member-jwt-token',
        user: {
          id: 2,
          name: 'alice',
          is_active: true,
          is_superuser: false,
        } as typeof origAuthState.user,
      })

      const calls: Array<{ url: string; method: string; auth: string | null }> = []
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        const url = String(input)
        const headers = new Headers(init?.headers)
        calls.push({
          url,
          method: (init?.method || 'GET').toUpperCase(),
          auth: headers.get('Authorization'),
        })
        return new Response(JSON.stringify({ success: true, data: { actor: 'alice', role: 'user' } }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        })
      })

      // 1. ESM Shadow DOM 上下文调用 ctx.callAction('/status')
      const esmManaged = createPluginMountContext({
        pluginId: 'MemberActionPlug',
        trustLevel: 'verified',
        portalRoot: null,
      })
      const esmRes = await esmManaged.ctx.callAction<{ success: boolean; data: { actor: string; role: string } }>('/status')
      expect(esmRes.data).toEqual({ actor: 'alice', role: 'user' })
      expect(calls[0]).toEqual({
        url: '/api/v1/plugin/MemberActionPlug/action/status',
        method: 'GET',
        auth: 'Bearer member-jwt-token',
      })
      esmManaged.dispose()

      // 2. Community 沙箱 iframe postMessage 桥转发 method: 'callAction'
      const iframe = document.createElement('iframe')
      const nonce = 'member-action-bridge-nonce'
      iframe.setAttribute('src', `/api/v1/plugin/assets/MemberActionPlug/ui/index.html#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${nonce}`)
      const posted: Array<Record<string, unknown>> = []
      const fakeWin = { postMessage: (msg: Record<string, unknown>) => posted.push(msg) } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', { value: fakeWin, configurable: true })

      const iframeManaged = createPluginMountContext({
        pluginId: 'MemberActionPlug',
        trustLevel: 'community',
        portalRoot: null,
      })
      const detach = attachCommunityIframeBridge(iframe, iframeManaged.ctx, { nonce })
      try {
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeWin,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready', nonce },
          }),
        )
        window.dispatchEvent(
          new MessageEvent('message', {
            origin: 'null',
            source: fakeWin,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: MP_PLUGIN_BRIDGE_VERSION,
              type: 'request',
              id: 'member-act-1',
              nonce,
              method: 'callAction',
              payload: { action: '/items/list', method: 'POST', body: { page: 1 } },
            },
          }),
        )

        await waitFor(() => {
          expect(posted.some(m => m.type === 'response' && m.id === 'member-act-1')).toBe(true)
        })
        const respMsg = posted.find(m => m.type === 'response' && m.id === 'member-act-1')
        expect(respMsg?.ok).toBe(true)
        expect(calls[1]).toEqual({
          url: '/api/v1/plugin/MemberActionPlug/action/items/list',
          method: 'POST',
          auth: 'Bearer member-jwt-token',
        })
      } finally {
        detach()
        iframeManaged.dispose()
      }
    })
  })

  describe('Issue #501: Bridge v2 协议升版、bridge.js v1/v2 自动兼容、限频诊断与宿主 UI 提示', () => {
    it('v2 宿主严格拒绝 version: 1、缺失 nonce 与错误 nonce 消息，输出限频 console.warn（绝不泄露 nonce）并触发 onDiagnostic', async () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true }), { status: 200 }),
      )

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const expectedNonce = 'super-secret-expected-nonce-0123456789abcdef'
      const wrongNonce = 'attacker-wrong-nonce-fedcba9876543210'
      iframe.setAttribute(
        'src',
        appendBridgeNonceToIframeSrc('/api/v1/plugin/assets/DiagPlug/ui/index.html', expectedNonce),
      )

      const posted: Array<Record<string, unknown>> = []
      const fakeWin = { postMessage: (msg: Record<string, unknown>) => posted.push(msg) } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', { value: fakeWin, configurable: true })

      const diagnostics: PluginBridgeDiagnostic[] = []
      const managed = createPluginMountContext({
        pluginId: 'DiagPlug',
        trustLevel: 'community',
        portalRoot: null,
      })
      const detach = attachCommunityIframeBridge(iframe, managed.ctx, {
        nonce: expectedNonce,
        onDiagnostic: d => diagnostics.push(d),
      })

      try {
        expect(MP_PLUGIN_BRIDGE_VERSION).toBe(2)
        expect(MP_PLUGIN_BRIDGE_LEGACY_VERSION).toBe(1)

        // 1) 连续发送多次 version: 1（即使携带正确 nonce 也拒绝），仅触发 1 次 legacy_v1 告警与回调
        for (let i = 0; i < 3; i += 1) {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: fakeWin,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_LEGACY_VERSION,
                type: i === 0 ? 'ready' : 'request',
                id: `v1-req-${i}`,
                nonce: expectedNonce,
                method: 'fetch',
                payload: { path: '/status' },
              },
            }),
          )
        }
        expect(diagnostics.map(d => d.code)).toEqual(['legacy_v1'])
        expect(warnSpy).toHaveBeenCalledTimes(1)

        // 2) 连续发送多次 version: 2 但缺少 nonce，仅触发 1 次 missing_nonce 告警与回调
        for (let i = 0; i < 2; i += 1) {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: fakeWin,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
              },
            }),
          )
        }
        expect(diagnostics.map(d => d.code)).toEqual(['legacy_v1', 'missing_nonce'])
        expect(warnSpy).toHaveBeenCalledTimes(2)

        // 3) 连续发送多次 version: 2 但 nonce 错误，仅触发 1 次 invalid_nonce 告警与回调
        for (let i = 0; i < 2; i += 1) {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: fakeWin,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
                nonce: wrongNonce,
              },
            }),
          )
        }
        expect(diagnostics.map(d => d.code)).toEqual(['legacy_v1', 'missing_nonce', 'invalid_nonce'])
        expect(warnSpy).toHaveBeenCalledTimes(3)

        // 安全红线：任何业务请求均未放行，且所有 warn 日志与诊断对象绝不泄露 expectedNonce 或 wrongNonce
        expect(fetchSpy).not.toHaveBeenCalled()
        expect(posted).toHaveLength(0)
        for (const call of warnSpy.mock.calls) {
          const joined = call.map(String).join(' ')
          expect(joined).not.toContain(expectedNonce)
          expect(joined).not.toContain(wrongNonce)
        }
        for (const diag of diagnostics) {
          expect(JSON.stringify(diag)).not.toContain(expectedNonce)
          expect(JSON.stringify(diag)).not.toContain(wrongNonce)
        }
      } finally {
        detach()
        managed.dispose()
      }
    })

    it('EsmPluginMount 展示 legacy_v1 协议不兼容提示、missing/invalid_nonce 提示，且不与握手超时冲突', async () => {
      vi.useFakeTimers()
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const prevToken = useAuthStore.getState().token
      vi.restoreAllMocks()
      vi.spyOn(console, 'warn').mockImplementation(() => {})
      useAuthStore.setState({ token: null })

      try {
        // 1) legacy_v1 协议不兼容提示
        const viewV1 = render(
          <EsmPluginMount
            pluginId="LegacyV1Plug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/LegacyV1Plug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframe1 = viewV1.container.querySelector('iframe[data-plugin-iframe="LegacyV1Plug"]') as HTMLIFrameElement
        const win1 = { postMessage: vi.fn() } as unknown as Window
        Object.defineProperty(iframe1, 'contentWindow', { value: win1, configurable: true })

        act(() => {
          fireEvent.load(iframe1)
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win1,
              data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'ready' },
            }),
          )
        })

        const legacyBanner = screen.getByTestId('community-bridge-diagnostic-banner')
        expect(legacyBanner.getAttribute('data-diagnostic-code')).toBe('legacy_v1')
        expect(legacyBanner.textContent).toContain('Bridge v1')
        expect(legacyBanner.textContent).toContain('Bridge v2')

        // 推进超过握手超时时间，仍保持精准的 legacy_v1 提示而不被 handshake_timeout 覆盖
        act(() => {
          vi.advanceTimersByTime(IFRAME_BRIDGE_HANDSHAKE_TIMEOUT_MS + 1000)
        })
        expect(screen.getByTestId('community-bridge-diagnostic-banner').getAttribute('data-diagnostic-code')).toBe(
          'legacy_v1',
        )
        viewV1.unmount()

        // 2) missing_nonce 与 invalid_nonce 握手认证失败提示
        const viewAuth = render(
          <EsmPluginMount
            pluginId="BadNoncePlug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/BadNoncePlug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframe2 = viewAuth.container.querySelector('iframe[data-plugin-iframe="BadNoncePlug"]') as HTMLIFrameElement
        const win2 = { postMessage: vi.fn() } as unknown as Window
        Object.defineProperty(iframe2, 'contentWindow', { value: win2, configurable: true })

        act(() => {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win2,
              data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: MP_PLUGIN_BRIDGE_VERSION, type: 'ready' },
            }),
          )
        })
        expect(screen.getByTestId('community-bridge-diagnostic-banner').getAttribute('data-diagnostic-code')).toBe(
          'missing_nonce',
        )

        act(() => {
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win2,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
                nonce: 'wrong-credential',
              },
            }),
          )
        })
        expect(screen.getByTestId('community-bridge-diagnostic-banner').getAttribute('data-diagnostic-code')).toBe(
          'invalid_nonce',
        )
        expect(screen.getByTestId('community-bridge-diagnostic-banner').textContent).toContain('安全凭据无效')
        viewAuth.unmount()
      } finally {
        warnSpy.mockRestore()
        useAuthStore.setState({ token: prevToken })
        vi.useRealTimers()
      }
    })

    it('EsmPluginMount 在 iframe onLoad 后若超时未完成 v2 ready 握手展示握手超时提示，正常 v2 握手后零告警', () => {
      vi.useFakeTimers()
      const prevToken = useAuthStore.getState().token
      vi.restoreAllMocks()
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      useAuthStore.setState({ token: null })

      try {
        // 1) 加载完成但从不发送 ready → 超过 IFRAME_BRIDGE_HANDSHAKE_TIMEOUT_MS 后输出 warn 并展示非阻塞横幅
        const timedOutView = render(
          <EsmPluginMount
            pluginId="SilentLegacyPlug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/SilentLegacyPlug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframe1 = timedOutView.container.querySelector(
          'iframe[data-plugin-iframe="SilentLegacyPlug"]',
        ) as HTMLIFrameElement

        act(() => {
          fireEvent.load(iframe1)
        })
        expect(screen.queryByTestId('community-bridge-diagnostic-banner')).toBeNull()

        act(() => {
          vi.advanceTimersByTime(IFRAME_BRIDGE_HANDSHAKE_TIMEOUT_MS)
        })
        const timeoutBanner = screen.getByTestId('community-bridge-diagnostic-banner')
        expect(timeoutBanner.getAttribute('data-diagnostic-code')).toBe('handshake_timeout')
        expect(timeoutBanner.textContent).toContain('握手超时')
        expect(timeoutBanner.textContent).toContain('Bridge v2')
        expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('SilentLegacyPlug'))
        timedOutView.unmount()

        // 2) 正常完成 Bridge v2 ready 握手后，立即清除定时器，推进超时时间仍保持零告警
        warnSpy.mockClear()
        const okView = render(
          <EsmPluginMount
            pluginId="HealthyV2Plug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/HealthyV2Plug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframe2 = okView.container.querySelector(
          'iframe[data-plugin-iframe="HealthyV2Plug"]',
        ) as HTMLIFrameElement
        const nonce2 = extractBridgeNonceFromUrl(iframe2.getAttribute('src'))
        expect(nonce2).toBeTruthy()
        const win2 = { postMessage: vi.fn() } as unknown as Window
        Object.defineProperty(iframe2, 'contentWindow', { value: win2, configurable: true })

        act(() => {
          fireEvent.load(iframe2)
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win2,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
                nonce: nonce2,
              },
            }),
          )
        })
        act(() => {
          vi.advanceTimersByTime(IFRAME_BRIDGE_HANDSHAKE_TIMEOUT_MS + 5000)
        })
        expect(screen.queryByTestId('community-bridge-diagnostic-banner')).toBeNull()
        expect(screen.queryByTestId('community-bridge-revoked-banner')).toBeNull()
        expect(warnSpy).not.toHaveBeenCalled()
        okView.unmount()
      } finally {
        warnSpy.mockRestore()
        useAuthStore.setState({ token: prevToken })
        vi.useRealTimers()
      }
    })

    it('EsmPluginMount 接入 onRevoked 到 UI 展示安全断开告警，点击「重新加载」签发全新 nonce 并恢复正常握手', () => {
      const prevToken = useAuthStore.getState().token
      vi.restoreAllMocks()
      useAuthStore.setState({ token: null })

      try {
        const { container } = render(
          <EsmPluginMount
            pluginId="RevokeUiPlug"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/RevokeUiPlug/ui/index.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframe1 = container.querySelector('iframe[data-plugin-iframe="RevokeUiPlug"]') as HTMLIFrameElement
        const nonce1 = extractBridgeNonceFromUrl(iframe1.getAttribute('src'))
        expect(nonce1).toBeTruthy()

        const posted1: Array<Record<string, unknown>> = []
        const win1 = { postMessage: (msg: Record<string, unknown>) => posted1.push(msg) } as unknown as Window
        Object.defineProperty(iframe1, 'contentWindow', { value: win1, configurable: true })

        // 首次 load + 正常 v2 ready 握手
        act(() => {
          iframe1.dispatchEvent(new Event('load'))
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win1,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
                nonce: nonce1,
              },
            }),
          )
        })
        expect(screen.queryByTestId('community-bridge-revoked-banner')).toBeNull()

        // 模拟跨文档导航触发二次 load → UI 立即展示安全断开告警并提供「重新加载」按钮
        act(() => {
          iframe1.dispatchEvent(new Event('load'))
        })
        const revokedBanner = screen.getByTestId('community-bridge-revoked-banner')
        expect(revokedBanner.getAttribute('data-revoked-reason')).toBe('navigation')
        expect(revokedBanner.textContent).toContain('安全桥接已断开')

        // 点击「重新加载」：清除告警、重挂 iframe、签发全新 nonce，并恢复正常 v2 握手
        const reloadBtn = screen.getByRole('button', { name: /重新加载/ })
        act(() => {
          fireEvent.click(reloadBtn)
        })
        expect(screen.queryByTestId('community-bridge-revoked-banner')).toBeNull()

        const iframe2 = container.querySelector('iframe[data-plugin-iframe="RevokeUiPlug"]') as HTMLIFrameElement
        const nonce2 = extractBridgeNonceFromUrl(iframe2.getAttribute('src'))
        expect(nonce2).toBeTruthy()
        expect(nonce2).not.toBe(nonce1)

        const posted2: Array<Record<string, unknown>> = []
        const win2 = { postMessage: (msg: Record<string, unknown>) => posted2.push(msg) } as unknown as Window
        Object.defineProperty(iframe2, 'contentWindow', { value: win2, configurable: true })

        act(() => {
          iframe2.dispatchEvent(new Event('load'))
          window.dispatchEvent(
            new MessageEvent('message', {
              origin: 'null',
              source: win2,
              data: {
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: MP_PLUGIN_BRIDGE_VERSION,
                type: 'ready',
                nonce: nonce2,
              },
            }),
          )
        })
        expect(posted2.some(m => m.type === 'theme' && m.version === MP_PLUGIN_BRIDGE_VERSION)).toBe(true)
        expect(screen.queryByTestId('community-bridge-revoked-banner')).toBeNull()
        expect(screen.queryByTestId('community-bridge-diagnostic-banner')).toBeNull()
      } finally {
        useAuthStore.setState({ token: prevToken })
      }
    })

    it('新版 bridge.js 在模拟 v1.0.16 旧宿主（无 #mp_bridge_nonce、忽略 event.ports、经 window 回复 v1）下全流程兼容，不创建也不转移 MessagePort', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      expect(bridgeMod.MP_PLUGIN_BRIDGE_VERSION).toBe(2)
      expect(bridgeMod.MP_PLUGIN_BRIDGE_LEGACY_VERSION).toBe(1)

      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-legacy-v1016')
      Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })

      // 即使浏览器支持 MessageChannel，在无 #mp_bridge_nonce 时严禁实例化或转移端口
      const messageChannelCtor = vi.fn()
      const listeners = new Map<string, Set<(e: unknown) => void>>()
      const hostReceived: Array<{ msg: Record<string, unknown>; transfer?: unknown[] }> = []

      const dispatchToIframe = (data: unknown) => {
        for (const fn of listeners.get('message') ?? []) {
          fn({ source: legacyV1016Parent, data })
        }
      }

      // 模拟 v1.0.16 宿主行为：完全忽略 event.ports，经 window.postMessage 回复 version: 1
      const legacyV1016Parent = {
        postMessage: (msg: Record<string, unknown>, _targetOrigin?: string, transfer?: unknown[]) => {
          hostReceived.push({ msg, transfer })
          if (msg.channel !== MP_PLUGIN_BRIDGE_CHANNEL) return
          if (msg.type === 'ready') {
            dispatchToIframe({
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'theme',
              theme: 'light',
              colorScheme: 'light',
              tokens: { '--bg-canvas': '#f3f4f8', '--fg-primary': '#181A22' },
            })
            return
          }
          if (msg.type === 'request' && msg.method === 'fetch') {
            dispatchToIframe({
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'response',
              id: msg.id,
              ok: true,
              data: {
                status: 200,
                statusText: 'OK',
                ok: true,
                headers: { 'content-type': 'application/json' },
                body: '{"compat":"v1.0.16"}',
                bodyEncoding: 'text',
              },
            })
            return
          }
          if (msg.type === 'request' && msg.method === 'getTheme') {
            dispatchToIframe({
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'response',
              id: msg.id,
              ok: true,
              data: { theme: 'light', colorScheme: 'light' },
            })
          }
        },
      }

      const fakeLegacyWin = {
        parent: legacyV1016Parent,
        location: { hash: '' },
        MessageChannel: messageChannelCtor,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!listeners.has(type)) listeners.set(type, new Set())
          listeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          listeners.get(type)?.delete(fn)
        },
      }

      const client = bridgeMod.createBridge(fakeLegacyWin, sandboxDoc)
      expect(client.version).toBe(1)
      expect(messageChannelCtor).not.toHaveBeenCalled()

      // 1) 所有出站消息均为 version: 1、不含 nonce、不携带 transfer list
      expect(hostReceived.some(r => r.msg.type === 'ready' && r.msg.version === 1)).toBe(true)
      for (const rec of hostReceived) {
        expect(rec.msg.version).toBe(1)
        expect(rec.msg.nonce).toBeUndefined()
        expect(rec.transfer).toBeUndefined()
      }

      // 2) 初始主题推送、fetch、getTheme 与 refresh 经 window.postMessage 全流程正常工作
      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe('#f3f4f8')

      const fetchRes = await client.fetch('/status')
      expect(fetchRes.ok).toBe(true)
      expect(await fetchRes.json()).toEqual({ compat: 'v1.0.16' })
      expect(await client.getTheme()).toBe('light')

      const refreshHits: Array<string | undefined> = []
      client.onRefresh((wid?: string) => refreshHits.push(wid))
      dispatchToIframe({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'refresh',
        widgetId: 'w-legacy',
      })
      expect(refreshHits).toEqual(['w-legacy'])

      client.destroy()
    })

    it('hyrule-starter bridge.ts 在模拟 v1.0.16 旧宿主与 v2 新宿主下均自动协商并全流程工作正常', async () => {
      const hyruleMod = await import('../../../docs/plugin-sdk/templates/hyrule-starter/ui/src/bridge')

      const origParent = Object.getOwnPropertyDescriptor(window, 'parent')
      const origMessageChannel = Object.getOwnPropertyDescriptor(globalThis, 'MessageChannel')
      const origResizeObserver = Object.getOwnPropertyDescriptor(globalThis, 'ResizeObserver')
      const origHash = window.location.hash

      class InstantResizeObserver {
        cb: () => void
        constructor(cb: () => void) {
          this.cb = cb
        }
        observe() {}
        disconnect() {}
      }
      Object.defineProperty(globalThis, 'ResizeObserver', {
        configurable: true,
        writable: true,
        value: InstantResizeObserver,
      })

      try {
        // --- 场景 A：v1.0.16 旧宿主（无 #mp_bridge_nonce，即使存在 MessageChannel 也不转移端口） ---
        window.location.hash = ''
        const mcSpy = vi.fn()
        Object.defineProperty(globalThis, 'MessageChannel', {
          configurable: true,
          writable: true,
          value: mcSpy,
        })

        const v1Sent: Array<{ msg: Record<string, unknown>; transfer?: unknown[] }> = []
        const v1Parent = {
          postMessage: (msg: Record<string, unknown>, _origin?: string, transfer?: unknown[]) => {
            v1Sent.push({ msg, transfer })
            if (msg.type === 'ready') {
              window.dispatchEvent(
                new MessageEvent('message', {
                  source: v1Parent as unknown as Window,
                  data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'theme', theme: 'light' },
                }),
              )
            } else if (msg.type === 'request' && msg.method === 'fetch') {
              window.dispatchEvent(
                new MessageEvent('message', {
                  source: v1Parent as unknown as Window,
                  data: {
                    channel: MP_PLUGIN_BRIDGE_CHANNEL,
                    version: 1,
                    type: 'response',
                    id: msg.id,
                    ok: true,
                    data: { ok: true, status: 200, body: '{"mode":"v1"}' },
                  },
                }),
              )
            }
          },
        }
        Object.defineProperty(window, 'parent', { configurable: true, value: v1Parent })

        const v1Bridge = hyruleMod.createIframeBridge('HyruleSubtitleStarter')
        expect(v1Bridge.bridgeVersion).toBe(1)
        expect(mcSpy).not.toHaveBeenCalled()
        expect(v1Bridge.getTheme()).toBe('light')

        const rootEl = document.createElement('div')
        const stopV1Resize = hyruleMod.observeIframeHeight(rootEl, v1Bridge)
        expect(await v1Bridge.fetchJSON('/status')).toEqual({ mode: 'v1' })
        expect(v1Sent.some(s => s.msg.type === 'ready' && s.msg.version === 1)).toBe(true)
        expect(v1Sent.some(s => s.msg.type === 'resize' && s.msg.version === 1)).toBe(true)
        for (const rec of v1Sent) {
          expect(rec.msg.version).toBe(1)
          expect(rec.msg.nonce).toBeUndefined()
          expect(rec.transfer).toBeUndefined()
        }
        stopV1Resize()
        window.dispatchEvent(new Event('pagehide'))

        // --- 场景 B：v2 新宿主（带 #mp_bridge_nonce，严格 version: 2 + nonce + MessageChannel 专属端口） ---
        const v2Nonce = 'hyrule-v2-nonce-0123456789abcdef'
        window.location.hash = `#${MP_PLUGIN_BRIDGE_NONCE_PARAM}=${v2Nonce}`

        interface SimplePort {
          onmessage: ((ev: { data: unknown }) => void) | null
          postMessage: (data: unknown) => void
          start: () => void
          close: () => void
          sent: Array<Record<string, unknown>>
          closed: boolean
        }
        const channels: Array<{ port1: SimplePort; port2: SimplePort }> = []
        class MockMC {
          port1: SimplePort
          port2: SimplePort
          constructor() {
            const make = (): SimplePort => ({
              onmessage: null,
              postMessage: () => {},
              start: () => {},
              close() {
                this.closed = true
              },
              sent: [],
              closed: false,
            })
            this.port1 = make()
            this.port2 = make()
            this.port1.postMessage = data => {
              if (this.port1.closed || this.port2.closed) return
              this.port1.sent.push(data as Record<string, unknown>)
              this.port2.onmessage?.({ data })
            }
            this.port2.postMessage = data => {
              if (this.port1.closed || this.port2.closed) return
              this.port2.sent.push(data as Record<string, unknown>)
              this.port1.onmessage?.({ data })
            }
            channels.push({ port1: this.port1, port2: this.port2 })
          }
        }
        Object.defineProperty(globalThis, 'MessageChannel', {
          configurable: true,
          writable: true,
          value: MockMC,
        })

        const v2WindowSent: Array<{ msg: Record<string, unknown>; transfer?: unknown[] }> = []
        const v2Parent = {
          postMessage: (msg: Record<string, unknown>, _origin?: string, transfer?: unknown[]) => {
            v2WindowSent.push({ msg, transfer })
            if (msg.type === 'ready' && transfer && transfer[0]) {
              const hostPort = transfer[0] as SimplePort
              hostPort.onmessage = ev => {
                const req = ev.data as Record<string, unknown>
                if (req.type === 'request' && req.method === 'fetch') {
                  hostPort.postMessage({
                    channel: MP_PLUGIN_BRIDGE_CHANNEL,
                    version: 2,
                    type: 'response',
                    id: req.id,
                    ok: true,
                    data: { ok: true, status: 200, body: '{"mode":"v2"}' },
                  })
                }
              }
              hostPort.postMessage({
                channel: MP_PLUGIN_BRIDGE_CHANNEL,
                version: 2,
                type: 'theme',
                theme: 'dark',
              })
            }
          },
        }
        Object.defineProperty(window, 'parent', { configurable: true, value: v2Parent })

        const v2Bridge = hyruleMod.createIframeBridge('HyruleSubtitleStarter')
        expect(v2Bridge.bridgeVersion).toBe(2)
        expect(channels).toHaveLength(1)
        expect(v2WindowSent).toHaveLength(1)
        expect(v2WindowSent[0].msg).toEqual({
          channel: MP_PLUGIN_BRIDGE_CHANNEL,
          version: 2,
          type: 'ready',
          nonce: v2Nonce,
        })
        expect(v2WindowSent[0].transfer).toHaveLength(1)

        const stopV2Resize = hyruleMod.observeIframeHeight(rootEl, v2Bridge)
        expect(await v2Bridge.fetchJSON('/status')).toEqual({ mode: 'v2' })
        // resize 与 request 均通过专属 MessagePort 携带 version: 2 + nonce 发出，不走 window.parent.postMessage
        expect(v2WindowSent).toHaveLength(1)
        expect(channels[0].port1.sent.some(m => m.type === 'resize' && m.version === 2 && m.nonce === v2Nonce)).toBe(true)
        expect(channels[0].port1.sent.some(m => m.type === 'request' && m.version === 2 && m.nonce === v2Nonce)).toBe(true)

        stopV2Resize()
        window.dispatchEvent(new Event('pagehide'))
        expect(channels[0].port1.sent.some(m => m.type === 'unload' && m.version === 2 && m.nonce === v2Nonce)).toBe(true)
        expect(channels[0].port1.closed).toBe(true)
      } finally {
        window.location.hash = origHash
        if (origParent) Object.defineProperty(window, 'parent', origParent)
        if (origMessageChannel) Object.defineProperty(globalThis, 'MessageChannel', origMessageChannel)
        if (origResizeObserver) Object.defineProperty(globalThis, 'ResizeObserver', origResizeObserver)
      }
    })
  })
})
