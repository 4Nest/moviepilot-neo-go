export type ThemeMode = 'dark' | 'light'

export type DirectoryPickerScope = 'configured_roots'

export interface PickDirectoryOptions {
  storage?: string
  initialPath?: string
  scope?: DirectoryPickerScope
  title?: string
}

export type PickDirectoryResult =
  | { cancelled: true }
  | { cancelled: false; storage: string; path: string }

export interface HostMountContext {
  pluginId: string
  trustLevel?: 'official' | 'verified' | 'community'
  proxyBaseUrl: string
  portalRoot?: HTMLElement | null
  theme?: ThemeMode
  getTheme?: () => ThemeMode
  onThemeChange?: (cb: (theme: ThemeMode) => void) => () => void
  fetch: (subPath: string, init?: RequestInit) => Promise<Response>
  signUrl: (subPath: string) => Promise<string>
  toast?: {
    success: (title: string, description?: string) => void
    error: (title: string, description?: string) => void
    info: (title: string, description?: string) => void
    warning?: (title: string, description?: string) => void
  }
  navigate?: (to: string) => void
  pickDirectory?: (opts?: PickDirectoryOptions) => Promise<PickDirectoryResult>
}

export interface HyruleBridge {
  mode: 'shadow' | 'iframe'
  pluginId: string
  proxyBaseUrl: string
  portalRoot: HTMLElement | string
  /** iframe 模式下当前协商的协议版本（2=Bridge v2，1=v1.0.16 兼容模式） */
  bridgeVersion?: 1 | 2
  getTheme: () => ThemeMode
  onThemeChange: (cb: (theme: ThemeMode) => void) => () => void
  fetchJSON: <T = any>(subPath: string, init?: { method?: string; body?: unknown }) => Promise<T>
  uploadFile: (subPath: string, file: File, fields?: Record<string, string>) => Promise<any>
  signUrl: (subPath: string) => Promise<string>
  toast: (kind: 'success' | 'error' | 'info', msg: string) => void
  navigate: (to: string) => void
  pickDirectory?: (opts?: PickDirectoryOptions) => Promise<PickDirectoryResult>
  reportHeight?: (height: number) => void
}

const BRIDGE_CHANNEL = 'mp-plugin-bridge'
const BRIDGE_VERSION_V1 = 1 as const
const BRIDGE_VERSION_V2 = 2 as const

let activeIframeHeightReporter: ((height: number) => void) | null = null

function encodeBytesToBase64(bytes: Uint8Array): string {
  let bin = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(bin)
}

async function buildMultipartPayload(
  file: File,
  fields?: Record<string, string>,
): Promise<{ contentType: string; bodyBase64: string }> {
  const boundary = `----HyruleFormBoundary${Date.now().toString(16)}`
  const enc = new TextEncoder()
  const parts: Uint8Array[] = []
  if (fields) {
    for (const [k, v] of Object.entries(fields)) {
      parts.push(
        enc.encode(
          `--${boundary}\r\nContent-Disposition: form-data; name="${k.replace(/"/g, '_')}"\r\n\r\n${v}\r\n`,
        ),
      )
    }
  }
  const safeName = file.name.replace(/["\r\n]/g, '_')
  const mime = file.type || 'application/octet-stream'
  parts.push(
    enc.encode(
      `--${boundary}\r\nContent-Disposition: form-data; name="file"; filename="${safeName}"\r\nContent-Type: ${mime}\r\n\r\n`,
    ),
  )
  parts.push(new Uint8Array(await file.arrayBuffer()))
  parts.push(enc.encode(`\r\n--${boundary}--\r\n`))

  const totalLen = parts.reduce((acc, p) => acc + p.byteLength, 0)
  const merged = new Uint8Array(totalLen)
  let offset = 0
  for (const p of parts) {
    merged.set(p, offset)
    offset += p.byteLength
  }
  return {
    contentType: `multipart/form-data; boundary=${boundary}`,
    bodyBase64: encodeBytesToBase64(merged),
  }
}

export function createShadowBridge(ctx: HostMountContext): HyruleBridge {
  let currentTheme: ThemeMode = (ctx.getTheme?.() ?? ctx.theme) === 'light' ? 'light' : 'dark'
  const cleanSub = (p: string) => (p.startsWith('/') ? p : `/${p}`)

  return {
    mode: 'shadow',
    pluginId: ctx.pluginId || 'HyruleSubtitleStarter',
    proxyBaseUrl: ctx.proxyBaseUrl || '/api/v1/plugin/proxy/HyruleSubtitleStarter',
    portalRoot: ctx.portalRoot || 'body',
    getTheme: () => currentTheme,
    onThemeChange: cb => {
      if (!ctx.onThemeChange) return () => {}
      return ctx.onThemeChange(t => {
        currentTheme = t
        cb(t)
      })
    },
    async fetchJSON<T = any>(subPath: string, init?: { method?: string; body?: unknown }): Promise<T> {
      const headers: Record<string, string> = {}
      let body: BodyInit | undefined
      if (init?.body !== undefined) {
        headers['Content-Type'] = 'application/json'
        body = JSON.stringify(init.body)
      }
      const res = await ctx.fetch(cleanSub(subPath), {
        method: init?.method || 'GET',
        headers,
        body,
      })
      const payload = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(payload?.message || payload?.detail || `HTTP ${res.status}`)
      }
      return payload as T
    },
    async uploadFile(subPath: string, file: File, fields?: Record<string, string>) {
      const fd = new FormData()
      fd.append('file', file, file.name)
      if (fields) {
        for (const [k, v] of Object.entries(fields)) {
          fd.append(k, v)
        }
      }
      const res = await ctx.fetch(cleanSub(subPath), {
        method: 'POST',
        body: fd,
      })
      const payload = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(payload?.message || payload?.detail || `HTTP ${res.status}`)
      }
      return payload
    },
    signUrl: subPath => ctx.signUrl(cleanSub(subPath)),
    toast: (kind, msg) => {
      ctx.toast?.[kind]?.(msg)
    },
    navigate: to => {
      ctx.navigate?.(to)
    },
    ...(ctx.pickDirectory ? { pickDirectory: opts => ctx.pickDirectory!(opts) } : {}),
  }
}

export function createIframeBridge(pluginId = 'HyruleSubtitleStarter'): HyruleBridge {
  let reqSeq = 1
  let currentTheme: ThemeMode = 'dark'
  const proxyBaseUrl = `/api/v1/plugin/proxy/${encodeURIComponent(pluginId)}`
  const listeners = new Set<(theme: ThemeMode) => void>()
  const pending = new Map<string, { resolve: (v: any) => void; reject: (e: Error) => void }>()
  const extractNonce = () => {
    try {
      const raw = (window.location.hash || '').replace(/^#/, '')
      const m = /(?:^|&)mp_bridge_nonce=([^&]+)/.exec(raw)
      return m && m[1] ? decodeURIComponent(m[1]).trim() : ''
    } catch {
      return ''
    }
  }
  const bridgeNonce = extractNonce()
  const isV2Mode = Boolean(bridgeNonce)
  const protocolVersion: 1 | 2 = isV2Mode ? BRIDGE_VERSION_V2 : BRIDGE_VERSION_V1
  const withNonce = (msg: Record<string, unknown>) => (isV2Mode ? { ...msg, nonce: bridgeNonce } : msg)
  let bridgePort: MessagePort | null = null

  const handleHostPayload = (msg: any) => {
    if (!msg || typeof msg !== 'object' || msg.channel !== BRIDGE_CHANNEL) return
    if (msg.type === 'theme' && (msg.theme === 'light' || msg.theme === 'dark')) {
      currentTheme = msg.theme
      document.documentElement.setAttribute('data-theme', currentTheme)
      listeners.forEach(fn => fn(currentTheme))
      return
    }
    if (msg.type === 'response' && typeof msg.id === 'string' && pending.has(msg.id)) {
      const slot = pending.get(msg.id)!
      pending.delete(msg.id)
      if (msg.ok) {
        slot.resolve(msg.data)
      } else {
        slot.reject(new Error(msg.error || '宿主桥调用失败'))
      }
    }
  }

  const handleWindowMessage = (ev: MessageEvent) => {
    if (ev.source !== window.parent) return
    if (bridgePort) return
    handleHostPayload(ev.data)
  }

  // 自动协议协商：
  // - 检测到非空 #mp_bridge_nonce 时进入 Bridge v2（version: 2 + nonce + MessageChannel 专属端口）；
  // - 未检测到 #mp_bridge_nonce 时自动进入 Bridge v1 兼容模式（version: 1，不转移端口，经 window.postMessage 兼容 v1.0.16 宿主）。
  if (isV2Mode && typeof MessageChannel === 'function') {
    const ch = new MessageChannel()
    bridgePort = ch.port1
    bridgePort.onmessage = ev => handleHostPayload(ev.data)
    bridgePort.start?.()
    window.parent.postMessage(withNonce({ channel: BRIDGE_CHANNEL, version: protocolVersion, type: 'ready' }), '*', [
      ch.port2,
    ])
  } else {
    window.addEventListener('message', handleWindowMessage)
    window.parent.postMessage(withNonce({ channel: BRIDGE_CHANNEL, version: protocolVersion, type: 'ready' }), '*')
  }

  const postToHost = (msg: Record<string, unknown>) => {
    const outbound = withNonce(msg)
    if (bridgePort) {
      bridgePort.postMessage(outbound)
      return
    }
    window.parent.postMessage(outbound, '*')
  }

  const reportHeight = (height: number) => {
    postToHost({
      channel: BRIDGE_CHANNEL,
      version: protocolVersion,
      type: 'resize',
      height,
    })
  }
  activeIframeHeightReporter = reportHeight

  const callHost = (method: string, payload?: Record<string, unknown>) =>
    new Promise<any>((resolve, reject) => {
      const id = `req-${Date.now()}-${reqSeq++}`
      pending.set(id, { resolve, reject })
      postToHost({
        channel: BRIDGE_CHANNEL,
        version: protocolVersion,
        type: 'request',
        id,
        method,
        payload: payload || {},
      })
    })

  window.addEventListener('pagehide', () => {
    if (isV2Mode) {
      postToHost({ channel: BRIDGE_CHANNEL, version: protocolVersion, type: 'unload' })
    }
    if (activeIframeHeightReporter === reportHeight) {
      activeIframeHeightReporter = null
    }
    window.removeEventListener('message', handleWindowMessage)
    if (bridgePort) {
      bridgePort.onmessage = null
      bridgePort.close()
      bridgePort = null
    }
  })

  const cleanSub = (p: string) => (p.startsWith('/') ? p : `/${p}`)

  const parseSerializedJSON = (res: any) => {
    const text = typeof res?.body === 'string' ? res.body : ''
    let parsed: any = {}
    if (text) {
      try {
        parsed = JSON.parse(text)
      } catch {
        parsed = { raw: text }
      }
    }
    if (!res?.ok || (typeof res?.status === 'number' && res.status >= 400)) {
      throw new Error(parsed?.message || parsed?.detail || `HTTP ${res?.status ?? 500}`)
    }
    return parsed
  }

  return {
    mode: 'iframe',
    pluginId,
    proxyBaseUrl,
    portalRoot: 'body',
    bridgeVersion: protocolVersion,
    getTheme: () => currentTheme,
    onThemeChange: cb => {
      listeners.add(cb)
      return () => listeners.delete(cb)
    },
    async fetchJSON<T = any>(subPath: string, init?: { method?: string; body?: unknown }): Promise<T> {
      const res = await callHost('fetch', {
        path: cleanSub(subPath),
        method: init?.method || 'GET',
        headers: init?.body !== undefined ? { 'Content-Type': 'application/json' } : {},
        body: init?.body !== undefined ? JSON.stringify(init.body) : undefined,
      })
      return parseSerializedJSON(res) as T
    },
    async uploadFile(subPath: string, file: File, fields?: Record<string, string>) {
      const mp = await buildMultipartPayload(file, fields)
      const res = await callHost('fetch', {
        path: cleanSub(subPath),
        method: 'POST',
        headers: { 'Content-Type': mp.contentType },
        body: mp.bodyBase64,
        bodyEncoding: 'base64',
      })
      return parseSerializedJSON(res)
    },
    async signUrl(subPath: string) {
      const res = await callHost('signUrl', { path: cleanSub(subPath) })
      return typeof res === 'string' ? res : String(res?.url || '')
    },
    toast: (kind, msg) => {
      void callHost('toast', { level: kind, title: msg }).catch(() => {})
    },
    navigate: to => {
      void callHost('navigate', { to }).catch(() => {})
    },
    pickDirectory: opts =>
      callHost('pickDirectory', {
        storage: opts?.storage || 'local',
        initialPath: opts?.initialPath || '/',
        scope: opts?.scope || 'configured_roots',
        ...(opts?.title ? { title: opts.title } : {}),
      }),
    reportHeight,
  }
}

export function observeIframeHeight(rootEl: HTMLElement, bridge?: Pick<HyruleBridge, 'reportHeight'>): () => void {
  const report = () => {
    const height = Math.max(240, Math.ceil(rootEl.scrollHeight + 16))
    if (bridge?.reportHeight) {
      bridge.reportHeight(height)
      return
    }
    if (activeIframeHeightReporter) {
      activeIframeHeightReporter(height)
      return
    }
    window.parent.postMessage({ channel: BRIDGE_CHANNEL, version: BRIDGE_VERSION_V1, type: 'resize', height }, '*')
  }
  const ro = new ResizeObserver(report)
  ro.observe(rootEl)
  report()
  return () => ro.disconnect()
}
