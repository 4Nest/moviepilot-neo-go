import React from 'react'
import { isRouteErrorResponse, useRouteError } from 'react-router-dom'
import { AlertTriangle, Check, ChevronDown, ChevronRight, Copy, Home, RefreshCw } from 'lucide-react'
import { Button, GridBackground, toast } from '@/design-system'
import { copyTextToClipboard } from '@/lib/clipboard'

interface ParsedErrorInfo {
  title: string
  description: string
  errorText: string
  stack: string
  isChunkError: boolean
}

const SENSITIVE_QUERY_KEY_RE =
  /^(token|access[-_]?token|refresh[-_]?token|id[-_]?token|api[-_]?key|x[-_]?api[-_]?key|client[-_]?secret|password|passwd|pwd|secret|cookie|auth|authorization|bearer|jwt|session|session[-_]?id|code|state|sig|signature)$/i

const JWT_LIKE_RE = /\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{6,}\b/
const BEARER_LIKE_RE = /\bbearer\s+\S+/i

/**
 * 脱敏用于报错诊断的路由字符串：仅保留 pathname + 脱敏后的 search + 脱敏后的 hash，剔除 origin 与敏感参数值。
 */
export function sanitizeUrlForReport(rawHref?: string): string {
  const input = (rawHref !== undefined ? rawHref : typeof window !== 'undefined' ? window.location.href : '').trim()
  if (!input) return '/'

  const sanitizeParamSegment = (segment: string): string => {
    const eqIdx = segment.indexOf('=')
    const rawKey = eqIdx >= 0 ? segment.slice(0, eqIdx) : segment
    let decodedKey = rawKey
    try {
      decodedKey = decodeURIComponent(rawKey)
    } catch {
      // 忽略非法百分号编码
    }
    if (SENSITIVE_QUERY_KEY_RE.test(decodedKey.trim())) {
      return `${rawKey}=[REDACTED]`
    }
    if (eqIdx >= 0) {
      const rawVal = segment.slice(eqIdx + 1)
      let decodedVal = rawVal
      try {
        decodedVal = decodeURIComponent(rawVal)
      } catch {
        // 忽略非法百分号编码
      }
      if (JWT_LIKE_RE.test(decodedVal) || BEARER_LIKE_RE.test(decodedVal)) {
        return `${rawKey}=[REDACTED]`
      }
    }
    return segment
  }

  const formatParamList = (rawParams: string): string => {
    if (!rawParams) return ''
    return rawParams
      .split('&')
      .filter(Boolean)
      .map(sanitizeParamSegment)
      .join('&')
  }

  const formatSearch = (search: string): string => {
    if (!search) return ''
    const rawQuery = search.startsWith('?') ? search.slice(1) : search
    const formatted = formatParamList(rawQuery)
    return formatted ? `?${formatted}` : ''
  }

  const formatHash = (hash: string): string => {
    if (!hash || hash === '#') return ''
    const rawHash = hash.startsWith('#') ? hash.slice(1) : hash
    if (!rawHash) return ''

    const qIdx = rawHash.indexOf('?')
    if (qIdx >= 0) {
      const hashPath = rawHash.slice(0, qIdx)
      const hashQuery = formatSearch(rawHash.slice(qIdx))
      const sanitizedPath = hashPath.includes('=') ? formatParamList(hashPath) : hashPath
      return `#${sanitizedPath}${hashQuery}`
    }

    if (rawHash.includes('=')) {
      const sanitized = formatParamList(rawHash)
      return sanitized ? `#${sanitized}` : ''
    }

    let decodedHash = rawHash
    try {
      decodedHash = decodeURIComponent(rawHash)
    } catch {
      // 忽略非法百分号编码
    }
    if (JWT_LIKE_RE.test(decodedHash) || BEARER_LIKE_RE.test(decodedHash)) {
      return '#[REDACTED]'
    }
    return `#${rawHash}`
  }

  try {
    const parsed = new URL(input, 'http://local.invalid')
    const pathname = parsed.pathname || '/'
    const search = formatSearch(parsed.search)
    const hash = formatHash(parsed.hash || '')
    return `${pathname}${search}${hash}`
  } catch {
    // 兜底非法 URL 输入：剥离协议与主机段，并脱敏查询参数与 hash 片段
    const withoutOrigin = input.replace(/^[a-zA-Z][a-zA-Z0-9+.-]*:\/\/[^/?#]*/i, '')
    const hashIdx = withoutOrigin.indexOf('#')
    const beforeHash = hashIdx >= 0 ? withoutOrigin.slice(0, hashIdx) : withoutOrigin
    const hash = hashIdx >= 0 ? formatHash(withoutOrigin.slice(hashIdx)) : ''
    const queryIdx = beforeHash.indexOf('?')
    const pathPart = (queryIdx >= 0 ? beforeHash.slice(0, queryIdx) : beforeHash) || '/'
    const searchPart = queryIdx >= 0 ? formatSearch(beforeHash.slice(queryIdx)) : ''
    const normalizedPath = pathPart.startsWith('/') ? pathPart : `/${pathPart}`
    return `${normalizedPath}${searchPart}${hash}`
  }
}

/** 采集单行安全运行时上下文（无外部依赖、SSR/jsdom 安全） */
export function collectRuntimeContext(): string {
  const time = new Date().toISOString()
  const mode = (typeof import.meta !== 'undefined' && import.meta.env?.MODE) || 'unknown'
  let theme = 'unknown'
  let nav = 'unknown'

  if (typeof document !== 'undefined') {
    const root = document.documentElement
    const domTheme = root?.dataset?.theme
    if (domTheme) {
      theme = domTheme
    } else if (root?.classList?.contains('dark')) {
      theme = 'dark'
    } else if (root?.classList?.contains('light')) {
      theme = 'light'
    }
    const domNav = root?.dataset?.navLayout
    if (domNav) nav = domNav
  }

  if (typeof window !== 'undefined') {
    try {
      const rawUi = window.localStorage?.getItem('mp-neo-ui')
      if (rawUi) {
        const parsed = JSON.parse(rawUi) as { state?: { theme?: string; navLayout?: string } }
        if (theme === 'unknown' && typeof parsed?.state?.theme === 'string' && parsed.state.theme) {
          theme = parsed.state.theme
        }
        if (nav === 'unknown' && typeof parsed?.state?.navLayout === 'string' && parsed.state.navLayout) {
          nav = parsed.state.navLayout
        }
      }
    } catch {
      // 忽略受限环境下的存储读取异常
    }
  }

  const viewport =
    typeof window !== 'undefined' && typeof window.innerWidth === 'number' && typeof window.innerHeight === 'number'
      ? `${window.innerWidth}x${window.innerHeight}`
      : '0x0'

  return `time=${time} · mode=${mode} · theme=${theme} · nav=${nav} · viewport=${viewport}`
}

function parseUnknownError(err: unknown): ParsedErrorInfo {
  if (isRouteErrorResponse(err)) {
    const statusText = err.statusText || ''
    const detail = typeof err.data === 'string' ? err.data : JSON.stringify(err.data ?? {}, null, 2)
    return {
      title: err.status === 404 ? '页面不存在' : `请求异常（${err.status}）`,
      description: statusText || '当前访问的页面地址无效或暂时不可用。',
      errorText: `${err.status} ${statusText}`.trim(),
      stack: detail.trim(),
      isChunkError: false,
    }
  }

  const message =
    err instanceof Error
      ? err.message
      : typeof err === 'string'
        ? err
        : err && typeof err === 'object' && 'message' in err
          ? String((err as Record<string, unknown>).message)
          : '发生未知前端运行时异常'

  const errorName = err instanceof Error && err.name ? `${err.name}: ` : ''
  const errorText = `${errorName}${message}`.trim()
  const stack = err instanceof Error && err.stack ? err.stack.trim() : String(err ?? '').trim()
  const isChunkError =
    /Failed to fetch dynamically imported module|Importing a module script failed|ChunkLoadError|Loading chunk|Unable to preload CSS/i.test(
      message,
    )

  if (isChunkError) {
    return {
      title: '前端资源版本已更新',
      description: '当前浏览器标签页缓存了旧版静态资源，刷新页面即可加载最新版本。',
      errorText,
      stack,
      isChunkError: true,
    }
  }

  return {
    title: '页面渲染出现异常',
    description: message || '当前视图遇到了未预期的数据格式或运行时错误，可尝试重试或返回首页。',
    errorText,
    stack,
    isChunkError: false,
  }
}

function buildDiagnosticReport(params: {
  title: string
  boundaryName?: string
  route: string
  errorText: string
  context: string
  componentStack?: string
  stack?: string
}): string {
  const header = params.boundaryName ? `[${params.title}] (${params.boundaryName})` : `[${params.title}]`
  const lines = [
    header,
    `Route: ${params.route}`,
    `Error: ${params.errorText}`,
    `Context: ${params.context}`,
  ]
  const trimmedComponentStack = (params.componentStack || '').trim()
  if (trimmedComponentStack) {
    lines.push(`Component Stack:\n${trimmedComponentStack}`)
  }
  const trimmedStack = (params.stack || '').trim()
  if (trimmedStack) {
    lines.push(`Stack:\n${trimmedStack}`)
  }
  return lines.join('\n\n')
}

function ErrorFallbackCard({
  error,
  componentStack,
  boundaryName,
  onReset,
  fullScreen = false,
}: {
  error: unknown
  componentStack?: string
  boundaryName?: string
  onReset?: () => void
  fullScreen?: boolean
}) {
  const [showDetail, setShowDetail] = React.useState(false)
  const [copied, setCopied] = React.useState(false)
  const info = parseUnknownError(error)
  const contextLine = React.useMemo(() => collectRuntimeContext(), [error, componentStack])
  const diagnosticReport = React.useMemo(
    () =>
      buildDiagnosticReport({
        title: info.title,
        boundaryName,
        route: sanitizeUrlForReport(),
        errorText: info.errorText,
        context: contextLine,
        componentStack,
        stack: info.stack,
      }),
    [info.title, info.errorText, info.stack, boundaryName, contextLine, componentStack],
  )

  const handleCopy = async () => {
    const ok = await copyTextToClipboard(diagnosticReport)
    if (ok) {
      setCopied(true)
      toast.success('已复制报错详情')
      window.setTimeout(() => setCopied(false), 1800)
    } else {
      toast.error('复制失败，请手动展开查看')
    }
  }

  const handleReload = () => {
    if (info.isChunkError || !onReset) {
      window.location.reload()
      return
    }
    onReset()
  }

  const handleGoHome = () => {
    if (onReset) onReset()
    window.location.assign('/')
  }

  return (
    <GridBackground
      size={44}
      speed={10}
      fade={76}
      className={
        fullScreen
          ? 'min-h-screen bg-[var(--bg-canvas)] text-[var(--fg-primary)]'
          : 'rounded-[16px]'
      }
    >
      <div
        className={
          fullScreen
            ? 'min-h-screen flex items-center justify-center p-4'
            : 'py-12 px-4 flex items-center justify-center'
        }
      >
        <div className="w-full max-w-[560px] mp-card p-6 space-y-4">
          <div className="flex items-start gap-3">
            <span className="h-10 w-10 rounded-[10px] bg-[var(--status-err-soft)] text-[var(--status-err)] inline-flex items-center justify-center shrink-0">
              <AlertTriangle className="h-5 w-5" />
            </span>
            <div className="min-w-0 flex-1 space-y-1">
              <h1 className="text-[16px] font-semibold text-[var(--fg-primary)] leading-snug">{info.title}</h1>
              <p className="text-[13px] text-[var(--fg-secondary)] leading-relaxed break-words">{info.description}</p>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2 pt-1">
            <Button variant="primary" size="sm" onClick={handleReload}>
              <RefreshCw className="h-3.5 w-3.5" />
              {info.isChunkError ? '刷新加载新版' : onReset ? '重试当前视图' : '刷新页面'}
            </Button>
            <Button variant="secondary" size="sm" onClick={handleGoHome}>
              <Home className="h-3.5 w-3.5" />
              返回仪表板
            </Button>
            <Button variant="ghost" size="sm" onClick={() => void handleCopy()}>
              {copied ? <Check className="h-3.5 w-3.5 text-[var(--status-ok)]" /> : <Copy className="h-3.5 w-3.5" />}
              {copied ? '已复制报错信息' : '复制报错信息'}
            </Button>
          </div>

          {diagnosticReport && (
            <div className="pt-2 border-t border-[var(--mp-hairline)]">
              <button
                type="button"
                onClick={() => setShowDetail(prev => !prev)}
                className="inline-flex items-center gap-1 text-xs text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer transition-colors"
              >
                {showDetail ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
                <span>{showDetail ? '收起技术详情' : '查看技术详情'}</span>
              </button>
              {showDetail && (
                <pre className="mt-2 p-3 rounded-[8px] bg-[var(--surface-recessed)] border border-[var(--border-subtle)] mp-text-ui font-mono text-[var(--fg-secondary)] overflow-x-auto max-h-[220px] whitespace-pre-wrap break-all">
                  {diagnosticReport}
                </pre>
              )}
            </div>
          )}
        </div>
      </div>
    </GridBackground>
  )
}

/** React Router 路由级 errorElement，替代框架默认英文开发错误页 */
export function RouteErrorElement({ fullScreen = true }: { fullScreen?: boolean }) {
  const error = useRouteError()
  return <ErrorFallbackCard error={error} boundaryName="RouteErrorElement" fullScreen={fullScreen} />
}

interface AppErrorBoundaryProps {
  resetKey?: string
  fullScreen?: boolean
  boundaryName?: string
  children: React.ReactNode
}

interface AppErrorBoundaryState {
  error: Error | null
  componentStack: string
}

/** 壳层内主内容区 ErrorBoundary：单页报错时不拖垮侧边栏和顶栏导航，切路由自动复位 */
export class AppErrorBoundary extends React.Component<AppErrorBoundaryProps, AppErrorBoundaryState> {
  state: AppErrorBoundaryState = { error: null, componentStack: '' }

  static getDerivedStateFromError(error: Error): AppErrorBoundaryState {
    return { error, componentStack: '' }
  }

  componentDidUpdate(prevProps: AppErrorBoundaryProps) {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null, componentStack: '' })
    }
  }

  componentDidCatch(error: Error, info: React.ErrorInfo) {
    console.error('[AppErrorBoundary]', error, info.componentStack)
    const stack = (info.componentStack || '').trim()
    if (stack) {
      this.setState(prev => (prev.componentStack === stack ? null : { componentStack: stack }))
    }
  }

  render() {
    if (this.state.error) {
      const boundaryName =
        this.props.boundaryName || (this.props.fullScreen ? 'RootErrorBoundary' : 'RouteErrorBoundary')
      return (
        <ErrorFallbackCard
          error={this.state.error}
          componentStack={this.state.componentStack}
          boundaryName={boundaryName}
          onReset={() => this.setState({ error: null, componentStack: '' })}
          fullScreen={this.props.fullScreen ?? false}
        />
      )
    }
    return this.props.children
  }
}
