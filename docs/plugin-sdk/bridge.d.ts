export const MP_PLUGIN_BRIDGE_CHANNEL = 'mp-plugin-bridge'
export const MP_PLUGIN_BRIDGE_LEGACY_VERSION = 1
export const MP_PLUGIN_BRIDGE_VERSION = 2

export type PluginBridgeProtocolVersion =
  | typeof MP_PLUGIN_BRIDGE_LEGACY_VERSION
  | typeof MP_PLUGIN_BRIDGE_VERSION

export type PluginBridgeTheme = 'dark' | 'light'

export type PluginBridgeMethod =
  | 'fetch'
  | 'callAction'
  | 'signUrl'
  | 'toast'
  | 'navigate'
  | 'getTheme'
  | 'getTokens'
  | 'openLogModal'

export interface BridgeActionInit {
  method?: string
  body?: unknown
  query?: Record<string, string | number | boolean | undefined>
  timeoutMs?: number
}

export interface BridgeFetchInit {
  method?: string
  headers?: Record<string, string> | Headers
  body?: string | ArrayBuffer | Uint8Array | Record<string, unknown> | null
  timeoutMs?: number
}

export interface BridgeFetchResponse {
  status: number
  statusText: string
  ok: boolean
  headers: Record<string, string>
  body: string
  bodyEncoding: 'text' | 'base64'
  text(): Promise<string>
  json<T = unknown>(): Promise<T>
  arrayBuffer(): Promise<ArrayBuffer>
}

export interface BridgeToastAPI {
  (opts: { level?: 'info' | 'success' | 'warning' | 'error'; title: string; description?: string }): Promise<{ shown: boolean }>
  info(title: string, description?: string): Promise<{ shown: boolean }>
  success(title: string, description?: string): Promise<{ shown: boolean }>
  warning(title: string, description?: string): Promise<{ shown: boolean }>
  error(title: string, description?: string): Promise<{ shown: boolean }>
}

export interface MPPluginBridgeClient {
  readonly channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  /** 运行时依据宿主是否下发 #mp_bridge_nonce 自动协商的协议版本（2=Bridge v2，1=v1.0.16 兼容模式） */
  readonly version: PluginBridgeProtocolVersion
  request<T = unknown>(method: PluginBridgeMethod, payload?: Record<string, unknown>, timeoutMs?: number): Promise<T>
  fetch(path: string, init?: BridgeFetchInit): Promise<BridgeFetchResponse>
  callAction<T = unknown>(action: string, init?: BridgeActionInit): Promise<T>
  signUrl(path: string): Promise<string>
  toast: BridgeToastAPI
  navigate(to: string): Promise<{ navigated: boolean }>
  getTheme(): Promise<PluginBridgeTheme>
  getTokens(): Record<string, string>
  openLogModal(opts?: { traceId?: string; search?: string }): Promise<{ opened: boolean }>
  onThemeChange(listener: (theme: PluginBridgeTheme) => void): () => void
  onRefresh(listener: (widgetId?: string) => void): () => void
  reportHeight(height?: number): void
  destroy(): void
}

export declare function createBridge(win?: unknown, doc?: unknown): MPPluginBridgeClient

declare global {
  interface Window {
    mpPluginBridge?: MPPluginBridgeClient
    mpBridge?: MPPluginBridgeClient
  }
}
