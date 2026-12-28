import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { AlertTriangle, ArrowUpRight, Puzzle, RefreshCw } from 'lucide-react'
import {
  Badge,
  Button,
  Skeleton,
  StatusDot,
  Well,
  cn,
  formatBytes,
  formatDuration,
} from '@/design-system'
import type {
  PluginDashboardWidget,
  PluginDashboardWidgetCard,
  PluginDashboardWidgetKVItem,
} from '@/api/plugins'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import { DashboardCard } from '@/features/dashboard/DashboardWidgets'
import { EsmPluginMount, type EsmModuleExports } from './EsmPluginMount'
import { pluginIconRegistry, resolveDeclarativeActionUrl } from './hostBridge'

const FORBIDDEN_PATH_SEGMENTS = new Set(['__proto__', 'prototype', 'constructor'])
const ARRAY_INDEX_RE = /^(?:0|[1-9]\d*)$/

/**
 * 安全的点路径提取器：
 * - 严格拒绝 __proto__ / prototype / constructor 等原型链污染片段；
 * - 仅访问对象自有属性（hasOwnProperty）与合法非负整数数组下标，绝不沿原型链查找。
 */
export function safeResolveDataPath(source: unknown, dataPath?: string): unknown {
  if (source === null || source === undefined) return undefined
  const trimmed = (dataPath || '').trim()
  if (!trimmed) return undefined

  const segments = trimmed.split('.')
  if (segments.length > 12) return undefined

  let current: unknown = source
  for (const seg of segments) {
    if (!seg || FORBIDDEN_PATH_SEGMENTS.has(seg.toLowerCase())) {
      return undefined
    }
    if (current === null || current === undefined || typeof current !== 'object') {
      return undefined
    }
    if (Array.isArray(current)) {
      if (!ARRAY_INDEX_RE.test(seg)) return undefined
      const idx = Number(seg)
      if (!Number.isSafeInteger(idx) || idx < 0 || idx >= current.length) return undefined
      current = current[idx]
      continue
    }
    const record = current as Record<string, unknown>
    if (!Object.prototype.hasOwnProperty.call(record, seg)) {
      return undefined
    }
    current = record[seg]
  }
  return current
}

type BadgeTone = 'neutral' | 'accent' | 'info' | 'violet' | 'ok' | 'warn' | 'err'
type DotTone = 'ok' | 'warn' | 'err' | 'accent' | 'idle'

function mapBadgeTone(tone?: string): BadgeTone {
  switch ((tone || '').toLowerCase()) {
    case 'ok':
    case 'success':
      return 'ok'
    case 'warn':
    case 'warning':
      return 'warn'
    case 'err':
    case 'danger':
      return 'err'
    case 'info':
      return 'info'
    case 'accent':
      return 'accent'
    default:
      return 'neutral'
  }
}

function mapDotTone(tone?: string): DotTone {
  switch ((tone || '').toLowerCase()) {
    case 'ok':
    case 'success':
      return 'ok'
    case 'warn':
    case 'warning':
      return 'warn'
    case 'err':
    case 'danger':
      return 'err'
    case 'info':
    case 'accent':
      return 'accent'
    default:
      return 'idle'
  }
}

function formatScalarValue(value: unknown, format?: string, unit?: string): string {
  if (value === null || value === undefined || value === '') return '—'
  const fmt = (format || '').toLowerCase()
  if (fmt === 'bytes') {
    const num = Number(value)
    return Number.isFinite(num) ? formatBytes(num) : String(value)
  }
  if (fmt === 'percent') {
    const num = Number(value)
    if (!Number.isFinite(num)) return String(value)
    const pct = Math.max(0, Math.min(100, num))
    return `${pct.toFixed(pct % 1 === 0 ? 0 : 1)}%`
  }
  if (fmt === 'duration') {
    const num = Number(value)
    return Number.isFinite(num) ? formatDuration(num) : String(value)
  }
  if (fmt === 'boolean') {
    return value === true || value === 'true' || value === 1 ? '是' : '否'
  }
  if (fmt === 'datetime') {
    const d = typeof value === 'number' ? new Date(value > 1e12 ? value : value * 1000) : new Date(String(value))
    if (!Number.isNaN(d.getTime())) {
      return d.toLocaleString('zh-CN', { hour12: false, month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
    }
    return String(value)
  }
  if (typeof value === 'number' && Number.isFinite(value)) {
    const formatted = value.toLocaleString('zh-CN')
    return unit ? `${formatted} ${unit}` : formatted
  }
  if (typeof value === 'boolean') {
    return value ? '是' : '否'
  }
  if (typeof value === 'object') {
    return '—'
  }
  const text = String(value)
  return unit ? `${text} ${unit}` : text
}

function resolveStatusDisplay(
  value: unknown,
  card: PluginDashboardWidgetCard,
): { text: string; badgeTone: BadgeTone; dotTone: DotTone } {
  if (typeof value === 'boolean') {
    const text = value ? card.true_label || '正常' : card.false_label || '未就绪'
    const tone = card.tone || (value ? 'ok' : 'warn')
    return { text, badgeTone: mapBadgeTone(tone), dotTone: mapDotTone(tone) }
  }
  if (value === null || value === undefined || value === '') {
    return { text: '未知', badgeTone: 'neutral', dotTone: 'idle' }
  }
  const str = String(value).trim()
  const lower = str.toLowerCase()
  if (card.tone) {
    return { text: str, badgeTone: mapBadgeTone(card.tone), dotTone: mapDotTone(card.tone) }
  }
  if (['ok', 'healthy', 'running', 'ready', 'supported', 'enabled', 'active', 'online', 'true'].includes(lower)) {
    return { text: lower === 'true' ? card.true_label || '正常' : str, badgeTone: 'ok', dotTone: 'ok' }
  }
  if (['warn', 'warning', 'degraded', 'pending', 'cooldown', 'paused', 'partial'].includes(lower)) {
    return { text: str, badgeTone: 'warn', dotTone: 'warn' }
  }
  if (['err', 'error', 'failed', 'offline', 'unsupported', 'crashed', 'false', 'disabled'].includes(lower)) {
    return { text: lower === 'false' ? card.false_label || '未就绪' : str, badgeTone: 'err', dotTone: 'err' }
  }
  return { text: str, badgeTone: 'info', dotTone: 'accent' }
}

function resolvePluginCardIcon(iconName?: string): React.ComponentType<{ className?: string }> {
  const clean = (iconName || '').trim()
  if (clean && Object.prototype.hasOwnProperty.call(pluginIconRegistry, clean)) {
    return pluginIconRegistry[clean as keyof typeof pluginIconRegistry]
  }
  return Puzzle
}

function isSimpleCardType(type: string): boolean {
  return type === 'metric' || type === 'status' || type === 'badge'
}

function renderKVItems(card: PluginDashboardWidgetCard, payload: unknown): Array<{ label: string; value: string; tone?: string }> {
  if (Array.isArray(card.items) && card.items.length > 0) {
    return card.items.map((item: PluginDashboardWidgetKVItem) => {
      const raw = item.data_path ? safeResolveDataPath(payload, item.data_path) : item.value
      return {
        label: item.label,
        value: formatScalarValue(raw, item.format),
        tone: item.tone,
      }
    })
  }
  const obj = card.data_path ? safeResolveDataPath(payload, card.data_path) : undefined
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
    return []
  }
  const out: Array<{ label: string; value: string; tone?: string }> = []
  for (const key of Object.keys(obj as Record<string, unknown>).slice(0, 8)) {
    if (FORBIDDEN_PATH_SEGMENTS.has(key.toLowerCase())) continue
    const val = (obj as Record<string, unknown>)[key]
    if (val !== null && typeof val === 'object') continue
    out.push({ label: key, value: formatScalarValue(val, card.format) })
  }
  return out
}

function renderListItems(card: PluginDashboardWidgetCard, payload: unknown): Array<{ title: string; subtitle?: string; badge?: string }> {
  const raw = card.data_path ? safeResolveDataPath(payload, card.data_path) : Array.isArray(payload) ? payload : undefined
  if (!Array.isArray(raw)) return []
  const limit = Math.max(1, Math.min(20, card.max_items || 5))
  return raw.slice(0, limit).map(entry => {
    if (entry === null || entry === undefined) return { title: '—' }
    if (typeof entry !== 'object') return { title: String(entry) }
    const obj = entry as Record<string, unknown>
    const titleVal = obj.title ?? obj.name ?? obj.label ?? obj.message ?? obj.id ?? '—'
    const subVal = obj.subtitle ?? obj.detail ?? obj.description ?? obj.time ?? obj.updated_at
    const badgeVal = obj.status ?? obj.state ?? obj.badge ?? obj.tag
    return {
      title: String(titleVal),
      subtitle: subVal !== undefined && subVal !== null && typeof subVal !== 'object' ? String(subVal) : undefined,
      badge: badgeVal !== undefined && badgeVal !== null && typeof badgeVal !== 'object' ? String(badgeVal) : undefined,
    }
  })
}

function DeclarativeCardBlock({
  card,
  payload,
  idx,
}: {
  card: PluginDashboardWidgetCard
  payload: unknown
  idx: number
}) {
  const type = (card.type || '').toLowerCase()

  if (type === 'metric') {
    const val = safeResolveDataPath(payload, card.data_path)
    const display = formatScalarValue(val, card.format, card.unit)
    const toneClass =
      card.tone === 'ok' || card.tone === 'success'
        ? 'text-[var(--status-ok)]'
        : card.tone === 'warn' || card.tone === 'warning'
          ? 'text-[var(--status-warn)]'
          : card.tone === 'err' || card.tone === 'danger'
            ? 'text-[var(--status-err)]'
            : card.tone === 'accent' || card.tone === 'info'
              ? 'text-[var(--accent-text)]'
              : 'text-[var(--fg-primary)]'
    return (
      <Well
        padding="sm"
        className={cn('min-w-0 flex flex-col justify-between gap-1', card.col_span === 2 && 'sm:col-span-2')}
      >
        <span className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label || `指标 ${idx + 1}`}</span>
        <span
          className={cn('text-xl font-semibold leading-tight tracking-[-0.02em] tabular-nums truncate', toneClass)}
          title={display}
        >
          {display}
        </span>
        {card.hint && <span className="mp-text-ui text-[var(--fg-muted)] truncate">{card.hint}</span>}
      </Well>
    )
  }

  if (type === 'status') {
    const val = safeResolveDataPath(payload, card.data_path)
    const status = resolveStatusDisplay(val, card)
    return (
      <Well
        padding="sm"
        className={cn('min-w-0 flex items-center justify-between gap-2', card.col_span === 2 && 'sm:col-span-2')}
      >
        <div className="min-w-0 flex flex-col gap-0.5">
          <span className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label || '状态'}</span>
          {card.hint && <span className="mp-text-ui text-[var(--fg-muted)] truncate">{card.hint}</span>}
        </div>
        <Badge tone={status.badgeTone} className="shrink-0 inline-flex items-center gap-1.5">
          <StatusDot status={status.dotTone} />
          <span>{status.text}</span>
        </Badge>
      </Well>
    )
  }

  if (type === 'badge') {
    const val = safeResolveDataPath(payload, card.data_path)
    const items = Array.isArray(val)
      ? val.filter(v => v !== null && v !== undefined && typeof v !== 'object').slice(0, 8).map(String)
      : val !== null && val !== undefined && typeof val !== 'object'
        ? [String(val)]
        : []
    return (
      <Well
        padding="sm"
        className={cn('min-w-0 space-y-2', card.col_span === 2 && 'sm:col-span-2')}
      >
        {card.label && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label}</div>}
        {items.length === 0 ? (
          <span className="text-xs text-[var(--fg-muted)]">{card.empty_text || '—'}</span>
        ) : (
          <div className="flex flex-wrap gap-1.5">
            {items.map((text, i) => (
              <Badge key={`${text}-${i}`} tone={mapBadgeTone(card.tone)}>
                {text}
              </Badge>
            ))}
          </div>
        )}
      </Well>
    )
  }

  if (type === 'progress') {
    const rawVal = Number(safeResolveDataPath(payload, card.data_path))
    const dynamicMax = card.max_path ? Number(safeResolveDataPath(payload, card.max_path)) : undefined
    const maxVal =
      typeof dynamicMax === 'number' && Number.isFinite(dynamicMax) && dynamicMax > 0
        ? dynamicMax
        : typeof card.max === 'number' && card.max > 0
          ? card.max
          : 100
    const safeVal = Number.isFinite(rawVal) ? Math.max(0, rawVal) : 0
    const pct = Math.max(0, Math.min(100, (safeVal / maxVal) * 100))
    const barColor =
      card.tone === 'ok' || card.tone === 'success'
        ? 'bg-[var(--status-ok)]'
        : card.tone === 'warn' || card.tone === 'warning'
          ? 'bg-[var(--status-warn)]'
          : card.tone === 'err' || card.tone === 'danger'
            ? 'bg-[var(--status-err)]'
            : 'bg-[var(--accent-primary)]'
    return (
      <Well padding="sm" className="min-w-0 space-y-2">
        <div className="flex items-center justify-between gap-2">
          <span className="text-xs font-medium text-[var(--fg-secondary)] truncate">{card.label || '进度'}</span>
          <span className="mp-text-ui font-medium text-[var(--fg-primary)] tabular-nums shrink-0">
            {card.format ? formatScalarValue(safeVal, card.format, card.unit) : `${pct.toFixed(pct % 1 === 0 ? 0 : 1)}%`}
          </span>
        </div>
        <div className="h-1.5 w-full rounded-full bg-[var(--tile-bg)] overflow-hidden">
          <div
            className={cn('h-full rounded-full transition-[width] duration-200', barColor)}
            style={{ width: `${pct}%` }}
          />
        </div>
        {card.hint && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{card.hint}</div>}
      </Well>
    )
  }

  if (type === 'kv') {
    const pairs = renderKVItems(card, payload)
    return (
      <Well padding="sm" className="min-w-0 space-y-2">
        {card.label && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label}</div>}
        {pairs.length === 0 ? (
          <div className="text-xs text-[var(--fg-muted)]">{card.empty_text || '暂无数据'}</div>
        ) : (
          <dl className="space-y-1.5">
            {pairs.map((pair, i) => (
              <div key={`${pair.label}-${i}`} className="flex items-center justify-between gap-3 text-xs">
                <dt className="text-[var(--fg-muted)] truncate">{pair.label}</dt>
                <dd className="font-medium text-[var(--fg-primary)] tabular-nums truncate" title={pair.value}>
                  {pair.value}
                </dd>
              </div>
            ))}
          </dl>
        )}
      </Well>
    )
  }

  if (type === 'list') {
    const items = renderListItems(card, payload)
    return (
      <Well padding="sm" className="min-w-0 space-y-2">
        {card.label && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label}</div>}
        {items.length === 0 ? (
          <div className="text-xs text-[var(--fg-muted)]">{card.empty_text || '暂无记录'}</div>
        ) : (
          <ul className="divide-y divide-[var(--border-hairline)]">
            {items.map((item, i) => (
              <li key={`${item.title}-${i}`} className="py-1.5 first:pt-0 last:pb-0 flex items-center justify-between gap-2 min-w-0">
                <div className="min-w-0 flex-1">
                  <div className="text-xs font-medium text-[var(--fg-primary)] truncate">{item.title}</div>
                  {item.subtitle && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{item.subtitle}</div>}
                </div>
                {item.badge && (
                  <Badge tone="neutral" className="shrink-0">
                    {item.badge}
                  </Badge>
                )}
              </li>
            ))}
          </ul>
        )}
      </Well>
    )
  }

  if (type === 'table') {
    const rawRows = card.data_path ? safeResolveDataPath(payload, card.data_path) : Array.isArray(payload) ? payload : undefined
    const allRows = Array.isArray(rawRows) ? (rawRows as Record<string, unknown>[]) : []
    const limit = Math.max(1, Math.min(20, card.max_items || 5))
    const rows = allRows.slice(0, limit)
    const cols = card.columns || []
    return (
      <Well padding="sm" className="min-w-0 space-y-2">
        <div className="flex items-center justify-between gap-2">
          {card.label && <span className="mp-text-ui text-[var(--fg-muted)] truncate">{card.label}</span>}
          {allRows.length > rows.length && (
            <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums shrink-0">
              显示 {rows.length} / {allRows.length}
            </span>
          )}
        </div>
        {rows.length === 0 ? (
          <div className="text-xs text-[var(--fg-muted)]">{card.empty_text || '暂无记录'}</div>
        ) : (
          <div className="overflow-x-auto -mx-1 px-1">
            <table className="w-full text-left border-collapse">
              <thead>
                <tr className="border-b border-[var(--border-hairline)]">
                  {cols.map(col => (
                    <th key={col.key} className="pb-1.5 pr-3 last:pr-0 mp-text-ui font-medium text-[var(--fg-muted)] whitespace-nowrap">
                      {col.label}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody className="divide-y divide-[var(--border-hairline)]">
                {rows.map((row, rIdx) => (
                  <tr key={rIdx}>
                    {cols.map(col => {
                      const val = safeResolveDataPath(row, col.key)
                      const text = formatScalarValue(val, col.type)
                      return (
                        <td
                          key={col.key}
                          className={cn(
                            'py-1.5 pr-3 last:pr-0 text-xs text-[var(--fg-primary)] max-w-[180px] truncate',
                            (col.mono || col.type === 'number' || col.type === 'bytes') && 'tabular-nums',
                          )}
                          title={text}
                        >
                          {col.type === 'badge' ? <Badge tone="neutral">{text}</Badge> : text}
                        </td>
                      )
                    })}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Well>
    )
  }

  return null
}

/**
 * 声明式卡片内部主体：按相邻紧凑块自动编排 2 列凹槽，复杂块（progress/kv/list/table）独占满宽。
 */
export function DeclarativeDashboardWidgetBody({
  cards,
  payload,
}: {
  cards: PluginDashboardWidgetCard[]
  payload: unknown
}) {
  const groups = useMemo(() => {
    const out: Array<{ kind: 'compact' | 'block'; items: Array<{ card: PluginDashboardWidgetCard; idx: number }> }> = []
    cards.forEach((card, idx) => {
      const compact = isSimpleCardType((card.type || '').toLowerCase())
      if (compact) {
        const last = out[out.length - 1]
        if (last && last.kind === 'compact') {
          last.items.push({ card, idx })
        } else {
          out.push({ kind: 'compact', items: [{ card, idx }] })
        }
      } else {
        out.push({ kind: 'block', items: [{ card, idx }] })
      }
    })
    return out
  }, [cards])

  return (
    <div className="space-y-2">
      {groups.map((grp, gIdx) => {
        if (grp.kind === 'compact') {
          return (
            <div
              key={`grp-${gIdx}`}
              className={cn(
                'grid gap-2',
                grp.items.length === 1 ? 'grid-cols-1' : 'grid-cols-1 sm:grid-cols-2',
              )}
            >
              {grp.items.map(({ card, idx }) => (
                <DeclarativeCardBlock key={card.id || `${card.type}-${idx}`} card={card} payload={payload} idx={idx} />
              ))}
            </div>
          )
        }
        const { card, idx } = grp.items[0]
        return <DeclarativeCardBlock key={card.id || `${card.type}-${idx}`} card={card} payload={payload} idx={idx} />
      })}
    </div>
  )
}

class CustomWidgetErrorBoundary extends React.Component<
  { title: string; pluginId: string; onRetry?: () => void; children: React.ReactNode },
  { error: Error | null; retryCount: number; lastKey: string }
> {
  state: { error: Error | null; retryCount: number; lastKey: string } = {
    error: null,
    retryCount: 0,
    lastKey: `${this.props.pluginId}:${this.props.title}`,
  }

  static getDerivedStateFromError(error: unknown) {
    return { error: error instanceof Error ? error : new Error(String(error || '自定义插件视图异常')) }
  }

  static getDerivedStateFromProps(
    nextProps: { title: string; pluginId: string },
    prevState: { error: Error | null; retryCount: number; lastKey: string },
  ) {
    const key = `${nextProps.pluginId}:${nextProps.title}`
    if (key !== prevState.lastKey) {
      return { error: null, lastKey: key }
    }
    return null
  }

  handleRetry = () => {
    this.setState(prev => ({ error: null, retryCount: prev.retryCount + 1 }))
    this.props.onRetry?.()
  }

  render() {
    if (this.state.error) {
      return (
        <div role="alert" className="flex-1 flex flex-col items-center justify-center gap-2 py-4 text-center">
          <span className="h-8 w-8 rounded-[9px] bg-[var(--status-err-soft)] text-[var(--status-err)] inline-flex items-center justify-center">
            <AlertTriangle className="h-4 w-4" />
          </span>
          <div className="space-y-1 max-w-[260px]">
            <p className="text-xs font-semibold text-[var(--fg-primary)]">自定义插件视图渲染异常</p>
            <p className="mp-text-ui text-[var(--fg-muted)] break-words line-clamp-2">{this.state.error.message}</p>
          </div>
          <Button size="xs" variant="secondary" onClick={this.handleRetry}>
            <RefreshCw className="h-3 w-3" />
            重新加载
          </Button>
        </div>
      )
    }
    return <React.Fragment key={this.state.retryCount}>{this.props.children}</React.Fragment>
  }
}

export interface PluginDashboardWidgetCardProps {
  widget: PluginDashboardWidget
  /** 是否处于可见激活态；隐藏时自动停止轮询与请求 */
  active?: boolean
  /** 宿主仪表盘全局刷新递增信号 */
  externalRefreshNonce?: number
  /** 仅单测注入自定义 ESM 加载器使用 */
  moduleLoader?: (url: string) => Promise<EsmModuleExports>
}

/**
 * 统一插件仪表盘组件卡片：
 * - 声明式（json_schema）：受控拉取本插件 data_action，页面隐藏或组件隐藏时自动暂停轮询；
 * - 自定义视图（esm）：通过受控 EsmPluginMount（Shadow DOM / Community Sandbox iframe）隔离挂载，外包独立 ErrorBoundary。
 */
export function PluginDashboardWidgetCard({
  widget,
  active = true,
  externalRefreshNonce = 0,
  moduleLoader,
}: PluginDashboardWidgetCardProps) {
  const [localRefreshNonce, setLocalRefreshNonce] = useState(0)
  const [pageVisible, setPageVisible] = useState<boolean>(() =>
    typeof document === 'undefined' ? true : document.visibilityState !== 'hidden',
  )
  const isDeclarative = widget.mode !== 'esm'
  const IconComp = useMemo(() => resolvePluginCardIcon(widget.icon), [widget.icon])

  useEffect(() => {
    if (typeof document === 'undefined') return
    const onVisibility = () => {
      setPageVisible(document.visibilityState !== 'hidden')
    }
    document.addEventListener('visibilitychange', onVisibility)
    return () => document.removeEventListener('visibilitychange', onVisibility)
  }, [])

  // 二次前端命名空间校验，防止任何绕过后端的越界 action 路径发出请求
  const actionResolution = useMemo(() => {
    if (!isDeclarative || !widget.data_action) {
      return { url: null as string | null, error: null as Error | null }
    }
    try {
      return { url: resolveDeclarativeActionUrl(widget.plugin_id, widget.data_action), error: null }
    } catch (err) {
      return {
        url: null,
        error: err instanceof Error ? err : new Error(String(err || '插件数据动作路径越界')),
      }
    }
  }, [isDeclarative, widget.plugin_id, widget.data_action])

  const refreshMs = Math.max(10, widget.refresh_interval_sec || 60) * 1000
  const shouldQueryDeclarative = Boolean(active && isDeclarative && actionResolution.url && !actionResolution.error)

  const dataQ = useQuery({
    queryKey: ['plugin', 'dashboard', 'widget-data', widget.plugin_id, widget.widget_id, widget.data_action],
    queryFn: async () => {
      const res = await api.get<unknown>(actionResolution.url!)
      assertApiSuccess(res, `加载 ${widget.title} 数据失败`)
      if (res && typeof res === 'object' && 'data' in res && (res as Record<string, unknown>).data !== undefined) {
        return (res as Record<string, unknown>).data
      }
      return res
    },
    enabled: shouldQueryDeclarative,
    refetchInterval: shouldQueryDeclarative && pageVisible ? refreshMs : false,
    refetchIntervalInBackground: false,
    retry: false,
  })

  // ESM 自定义视图按 refresh_interval_sec 定时派发刷新信号（仅在组件激活且页面可见时触发）
  const [esmAutoTick, setEsmAutoTick] = useState(0)
  useEffect(() => {
    if (isDeclarative || !active || !pageVisible) return
    const timer = window.setInterval(() => {
      setEsmAutoTick(t => t + 1)
    }, refreshMs)
    return () => window.clearInterval(timer)
  }, [isDeclarative, active, pageVisible, refreshMs])

  const lastExternalRef = useRef(externalRefreshNonce)
  useEffect(() => {
    if (externalRefreshNonce !== lastExternalRef.current) {
      lastExternalRef.current = externalRefreshNonce
      if (isDeclarative && shouldQueryDeclarative) {
        void dataQ.refetch()
      }
    }
  }, [externalRefreshNonce, isDeclarative, shouldQueryDeclarative, dataQ])

  const handleManualRefresh = useCallback(() => {
    if (isDeclarative) {
      if (shouldQueryDeclarative) {
        void dataQ.refetch()
      }
      return
    }
    setLocalRefreshNonce(n => n + 1)
  }, [isDeclarative, shouldQueryDeclarative, dataQ])

  const combinedRefreshSignal = externalRefreshNonce + localRefreshNonce + esmAutoTick
  const pluginDetailHref = `/plugins/${encodeURIComponent(widget.plugin_id)}`

  const cardError = isDeclarative ? actionResolution.error || (dataQ.isError ? dataQ.error || true : null) : null

  return (
    <DashboardCard
      title={widget.title}
      error={cardError}
      errorTitle={`「${widget.title}」数据加载失败`}
      onRetry={actionResolution.error ? undefined : () => void dataQ.refetch()}
      retrying={isDeclarative && dataQ.isFetching && !dataQ.isLoading}
      append={
        <>
          <span
            className="hidden sm:inline-flex items-center gap-1 mp-text-ui text-[var(--fg-muted)] max-w-[110px] truncate"
            title={`${widget.plugin_name}${widget.plugin_version ? ` v${widget.plugin_version}` : ''}`}
          >
            <IconComp className="h-3 w-3 shrink-0" />
            <span className="truncate">{widget.plugin_name}</span>
          </span>
          <Button
            size="icon-xs"
            variant="ghost"
            loading={isDeclarative && dataQ.isFetching && !dataQ.isLoading}
            onClick={handleManualRefresh}
            aria-label={`刷新 ${widget.title}`}
            title="刷新组件"
          >
            <RefreshCw className="h-3 w-3" />
          </Button>
          <Link
            to={pluginDetailHref}
            aria-label={`前往插件 ${widget.plugin_name}`}
            title={`打开 ${widget.plugin_name}`}
            className="mp-touch-target h-6 w-6 rounded-[6px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
          >
            <ArrowUpRight className="h-3.5 w-3.5" />
          </Link>
        </>
      }
    >
      {widget.description && (
        <p className="mb-2 mp-text-ui text-[var(--fg-muted)] truncate">{widget.description}</p>
      )}

      {isDeclarative ? (
        dataQ.isLoading && shouldQueryDeclarative ? (
          <div data-testid={`plugin-widget-skeleton-${widget.widget_id}`} className="grid grid-cols-1 sm:grid-cols-2 gap-2">
            <Skeleton className="h-16 w-full" />
            <Skeleton className="h-16 w-full" />
          </div>
        ) : (
          <DeclarativeDashboardWidgetBody cards={widget.cards || []} payload={dataQ.data} />
        )
      ) : (
        <CustomWidgetErrorBoundary
          title={widget.title}
          pluginId={widget.plugin_id}
          onRetry={() => setLocalRefreshNonce(n => n + 1)}
        >
          <EsmPluginMount
            pluginId={widget.plugin_id}
            esmUrl={widget.esm_entry}
            esmCss={widget.esm_css}
            iframeUrl={widget.iframe_entry}
            trustLevel={widget.trust_level}
            mountProtocol={widget.mount_protocol}
            exportName={widget.export_name}
            surface="dashboard"
            widgetId={widget.widget_id}
            refreshSignal={combinedRefreshSignal}
            compact
            uiEsmAuthorized={widget.ui_esm_authorized}
            assetsVersion={widget.assets_version}
            moduleLoader={moduleLoader}
          />
        </CustomWidgetErrorBoundary>
      )}
    </DashboardCard>
  )
}
