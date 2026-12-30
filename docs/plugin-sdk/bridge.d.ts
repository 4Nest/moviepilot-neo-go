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
  | 'pickDirectory'

export type BridgeDirectoryPickerScope = 'configured_roots'

export interface BridgePickDirectoryOptions {
  /** 存储类型（默认 'local'；仅支持宿主受控存储类型） */
  storage?: string
  /** 初始浏览路径（默认 '/' 表示受限白名单根目录列表视图） */
  initialPath?: string
  /** 浏览作用域（仅支持 'configured_roots'，严禁开放 'host_local'） */
  scope?: BridgeDirectoryPickerScope
  /** 宿主目录选择器弹窗标题 */
  title?: string
  /** 可选调用超时（毫秒；默认 0 表示等待用户交互确认或取消，不触发短时超时） */
  timeoutMs?: number
}

export type BridgePickDirectoryResult =
  | { cancelled: true }
  | { cancelled: false; storage: string; path: string }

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
  /** 调用宿主渲染的只读白名单（configured_roots）目录选择器（需插件声明并获授 storage:read） */
  pickDirectory(opts?: BridgePickDirectoryOptions): Promise<BridgePickDirectoryResult>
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
