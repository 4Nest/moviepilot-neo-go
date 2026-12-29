import React from 'react'
import { Slot } from '@radix-ui/react-slot'
import { AlertCircle, AlertTriangle, CheckCircle2, Info, Search, X } from 'lucide-react'
import { Badge as AuiBadge, type BadgeTone as AuiBadgeTone } from '@/components/ui/badge-clean'
import { Button as AuiButton, type ButtonProps as AuiButtonProps } from '@/components/ui/button-clean'
import { CodeBlock as AuiCodeBlock } from '@/components/ui/code-block-clean'
import { EmptyState as AuiEmptyState } from '@/components/ui/empty-state-clean'
import { Kbd } from '@/components/ui/kbd-clean'
import { Skeleton as ShimmerSkeleton } from '@/components/ui/shimmer-loader'
import { Spinner } from '@/components/ui/spinner-clean'
import { TextArea as AuiTextArea } from '@/components/ui/text-area-clean'
import { cn } from '../cn'

export interface ButtonProps extends React.ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: 'primary' | 'tonal' | 'secondary' | 'outline' | 'ghost' | 'danger'
  size?: 'xs' | 'sm' | 'md' | 'lg' | 'icon' | 'icon-sm' | 'icon-xs'
  loading?: boolean
  asChild?: boolean
}

const NON_ICON_COMPONENT_NAMES = new Set(['Badge', 'StatusDot', 'Switch', 'Checkbox', 'Input', 'Skeleton'])

function getComponentDisplayName(type: unknown): string {
  if (typeof type === 'function') {
    return (type as { displayName?: string; name?: string }).displayName || type.name || ''
  }
  if (typeof type === 'object' && type !== null) {
    const obj = type as { displayName?: string; render?: { displayName?: string; name?: string } }
    return obj.displayName || obj.render?.displayName || obj.render?.name || ''
  }
  return ''
}

/**
 * 判断 React 元素是否为图标节点（原生 svg 或 lucide-react 等无子节点的图标组件），
 * 排除设计系统非图标原语以免误删状态指示器。
 */
function isIconElement(node: React.ReactNode): node is React.ReactElement<{ className?: string; children?: React.ReactNode }> {
  if (!React.isValidElement(node)) return false
  const elemType = node.type
  if (elemType === React.Fragment) return false
  if (elemType === 'svg') return true
  if (typeof elemType === 'string') return false
  const props = node.props as { children?: React.ReactNode } | null
  const hasChildren = props?.children !== undefined && props?.children !== null
  if (hasChildren) return false
  const displayName = getComponentDisplayName(elemType)
  if (displayName && NON_ICON_COMPONENT_NAMES.has(displayName)) return false
  return typeof elemType === 'object' || typeof elemType === 'function'
}

/**
 * 递归检查按钮子节点中是否包含非空白文案（展开 Fragment 与行内容器），
 * 用于兜底识别未显式传入 size="icon*" 的纯图标按钮。
 */
function hasMeaningfulText(node: React.ReactNode): boolean {
  for (const child of React.Children.toArray(node)) {
    if (typeof child === 'string') {
      if (child.trim().length > 0) return true
    } else if (typeof child === 'number') {
      return true
    } else if (React.isValidElement(child)) {
      if (isIconElement(child)) continue
      const props = child.props as { children?: React.ReactNode } | null
      if (props?.children !== undefined && props?.children !== null && hasMeaningfulText(props.children)) {
        return true
      }
    }
  }
  return false
}

/**
 * 在 loading 状态下递归查找首个图标节点（支持直接子节点、Fragment、以及单层行内 span 包裹）
 * 并原地替换为同尺寸旋转 Loader2；若子节点已含旋转图标则复用避免重复渲染。
 */
function replaceFirstIconWithSpinner(
  node: React.ReactNode,
  state: { replaced: boolean },
  depth = 0,
): React.ReactNode {
  return React.Children.map(node, child => {
    if (state.replaced) return child
    if (!React.isValidElement(child)) return child

    if (isIconElement(child)) {
      state.replaced = true
      const origClass = typeof child.props.className === 'string' ? child.props.className : undefined
      // 若调用方已渲染带 animate-spin 的旋转图标则直接保留，不叠加第二个转圈
      if (origClass && /\banimate-spin\b/.test(origClass)) {
        return child
      }
      return <Spinner size={14} className={cn('h-3.5 w-3.5', origClass, 'animate-spin shrink-0')} />
    }

    const elemType = child.type
    const props = child.props as { children?: React.ReactNode } | null
    if (props?.children !== undefined && props?.children !== null) {
      if (elemType === React.Fragment) {
        const nextChildren = replaceFirstIconWithSpinner(props.children, state, depth)
        return state.replaced ? <React.Fragment>{nextChildren}</React.Fragment> : child
      }
      if (elemType === 'span' && depth < 2) {
        const nextChildren = replaceFirstIconWithSpinner(props.children, state, depth + 1)
        return state.replaced ? React.cloneElement(child, undefined, nextChildren) : child
      }
    }

    return child
  })
}

export const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  (
    {
      className,
      variant = 'secondary',
      size = 'md',
      loading = false,
      disabled,
      asChild = false,
      children,
      type = 'button',
      ...props
    },
    ref,
  ) => {
    const classes = cn(
      'mp-btn inline-flex items-center justify-center gap-1.5 rounded-lg font-medium whitespace-nowrap transition-[background-color,border-color,color,box-shadow,transform] duration-150 active:scale-[0.98] select-none cursor-pointer disabled:pointer-events-none disabled:bg-[var(--bg-disabled)] disabled:text-[var(--fg-disabled)] disabled:border-transparent disabled:shadow-none focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]',
      {
        'bg-[var(--accent-primary)] text-[var(--accent-fg)] hover:bg-[var(--accent-hover)] border border-transparent [box-shadow:var(--primary-btn-shadow)] hover:[box-shadow:var(--primary-btn-hover-shadow)]':
          variant === 'primary',
        'bg-[var(--accent-soft)] text-[var(--accent-text)] hover:bg-[var(--accent-primary)]/22 border border-transparent':
          variant === 'tonal',
        'bg-[var(--tile-bg)] text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] border border-transparent':
          variant === 'secondary',
        'bg-transparent text-[var(--fg-primary)] hover:bg-[var(--tile-bg)] border border-[var(--border-strong)]':
          variant === 'outline',
        'bg-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-bg)] border border-transparent':
          variant === 'ghost',
        'bg-[var(--status-err-soft)] text-[var(--status-err)] hover:bg-[var(--status-err-solid)] hover:text-white border border-transparent':
          variant === 'danger',
      },
      {
        'mp-touch-target h-6.5 px-2 text-xs rounded-md': size === 'xs',
        'mp-touch-target h-8 px-2.5 text-xs': size === 'sm',
        'h-8.5 px-3 text-[13px]': size === 'md',
        'h-10 px-4 text-sm': size === 'lg',
        'mp-touch-target h-8 w-8 p-0': size === 'icon',
        'mp-touch-target h-7 w-7 p-0 rounded-md': size === 'icon-sm',
        'mp-touch-target h-6 w-6 p-0 rounded-md': size === 'icon-xs',
      },
      className,
    )
    if (asChild) {
      return (
        <Slot ref={ref} className={classes} {...props}>
          {children}
        </Slot>
      )
    }
    const isIconOnly =
      size === 'icon' || size === 'icon-sm' || size === 'icon-xs' || !hasMeaningfulText(children)
    const auiVariant: AuiButtonProps['variant'] =
      variant === 'primary'
        ? 'primary'
        : variant === 'ghost'
          ? 'ghost'
          : variant === 'danger'
            ? 'destructive'
            : 'secondary'
    const auiSize: AuiButtonProps['size'] = size === 'lg' ? 'lg' : size === 'xs' || size === 'sm' ? 'sm' : 'md'

    let showLeadingSpinner = false
    let content: React.ReactNode = children
    if (loading) {
      if (isIconOnly) {
        // 纯图标按钮在 loading 时仅渲染单个居中 Spinner，杜绝固定小方块内双图标挤压变形
        showLeadingSpinner = true
        content = null
      } else {
        // 带文案按钮优先原地替换首个图标（含 Fragment 与行内 span 包裹），无图标时再前置 Spinner
        const replaceState = { replaced: false }
        content = replaceFirstIconWithSpinner(children, replaceState)
        showLeadingSpinner = !replaceState.replaced
      }
    }
    // 含 justify-between 的双段对齐弹层按钮保留直接子节点布局，避免被单层 label 包装器压缩为单节点
    if (className && /\bjustify-between\b/.test(className)) {
      return (
        <button
          ref={ref}
          type={type}
          disabled={disabled || loading}
          aria-busy={loading || undefined}
          className={cn('ui-buttonc', classes)}
          data-variant={auiVariant}
          data-size={auiSize}
          data-mp-variant={variant}
          data-mp-size={size}
          data-mp-icon-only={isIconOnly ? 'true' : undefined}
          {...props}
        >
          {showLeadingSpinner && <Spinner size={14} className="h-3.5 w-3.5 animate-spin shrink-0" />}
          {content}
        </button>
      )
    }
    // 纯文本/通用按钮经 affectUI Clean Button 驱动宽度 Morph 与按压手感；保留所有既有尺寸、色阶与测试单图标加载契约
    return (
      <AuiButton
        ref={ref}
        type={type}
        variant={auiVariant}
        size={auiSize}
        loading={false}
        disabled={disabled || loading}
        aria-busy={loading || undefined}
        data-mp-variant={variant}
        data-mp-size={size}
        data-mp-icon-only={isIconOnly ? 'true' : undefined}
        className={classes}
        {...props}
      >
        {showLeadingSpinner && <Spinner size={14} className="h-3.5 w-3.5 animate-spin shrink-0" />}
        {content}
      </AuiButton>
    )
  },
)
Button.displayName = 'Button'

export const Input = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(
  ({ className, ...props }, ref) => (
    <input
      ref={ref}
      className={cn(
        'h-8.5 w-full rounded-lg bg-[var(--field-bg)] hover:bg-[var(--field-hover-bg)] [box-shadow:var(--field-inset-shadow)] px-2.5 text-[13px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)] border border-[var(--border-subtle)] hover:border-[var(--border-hairline)] focus:border-[var(--accent-primary)] focus:bg-[var(--bg-surface)] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/30 transition-[background-color,border-color,box-shadow] duration-150 disabled:opacity-50',
        className,
      )}
      {...props}
    />
  ),
)
Input.displayName = 'Input'

export interface SearchInputProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, 'value' | 'onChange' | 'size'> {
  value: string
  onValueChange: (val: string) => void
  onClear?: () => void
  size?: 'sm' | 'md'
  /** 空输入态在右侧展示轻量快捷键徽标（如 `/`），有内容时自动隐去避免与清空按钮重叠 */
  shortcutHint?: string
}

/**
 * 对应 DESIGN.md `.mp-search-field`：常态无生硬描边凹槽搜索框，内置放大镜、一键清空与 Esc 清空。
 */
export const SearchInput = React.forwardRef<HTMLInputElement, SearchInputProps>(
  ({ value, onValueChange, onClear, size = 'md', shortcutHint, className, onKeyDown, ...props }, ref) => {
    const handleClear = () => {
      onValueChange('')
      onClear?.()
    }
    const showShortcutHint = Boolean(!value && shortcutHint)
    return (
      <div className={cn('relative flex items-center', className)}>
        <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-[var(--fg-muted)]" />
        <input
          ref={ref}
          type="text"
          value={value}
          onChange={e => onValueChange(e.target.value)}
          onKeyDown={e => {
            if (e.key === 'Escape' && value) {
              e.stopPropagation()
              handleClear()
            }
            onKeyDown?.(e)
          }}
          className={cn(
            'w-full rounded-lg bg-[var(--field-bg)] hover:bg-[var(--field-hover-bg)] [box-shadow:var(--field-inset-shadow)] pl-8 text-[13px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)] border border-[var(--border-subtle)] hover:border-[var(--border-hairline)] focus:border-[var(--accent-primary)] focus:bg-[var(--bg-surface)] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/30 transition-[background-color,border-color,box-shadow] duration-150',
            value || showShortcutHint ? 'pr-8' : 'pr-2.5',
            size === 'sm' ? 'h-8 text-xs' : 'h-8.5',
          )}
          {...props}
        />
        {value ? (
          <button
            type="button"
            aria-label="清空搜索"
            onClick={handleClear}
            className="mp-touch-target absolute right-1 h-6 w-6 rounded-md flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer"
          >
            <X className="h-3 w-3" />
          </button>
        ) : showShortcutHint ? (
          <Kbd
            aria-hidden="true"
            size="sm"
            className="pointer-events-none hidden sm:inline-flex absolute right-2 top-1/2 -translate-y-1/2"
          >
            {shortcutHint}
          </Kbd>
        ) : null}
      </div>
    )
  },
)
SearchInput.displayName = 'SearchInput'

export const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(
  ({ className, rows, 'aria-invalid': ariaInvalid, ...props }, ref) => {
    const innerRef = React.useRef<HTMLTextAreaElement | null>(null)
    const setTextareaRef = React.useCallback(
      (el: HTMLTextAreaElement | null) => {
        innerRef.current = el
        if (typeof ref === 'function') ref(el)
        else if (ref) ref.current = el
      },
      [ref],
    )
    React.useLayoutEffect(() => {
      const el = innerRef.current
      if (!el || ariaInvalid === undefined) return
      el.setAttribute('aria-invalid', String(ariaInvalid))
    }, [ariaInvalid])
    return (
      <AuiTextArea
        ref={setTextareaRef}
        minRows={rows ?? 3}
        maxRows={Math.max(rows ?? 3, 12)}
        aria-invalid={ariaInvalid}
        className="w-full"
        inputClassName={cn(
          'w-full rounded-lg bg-[var(--field-bg)] hover:bg-[var(--field-hover-bg)] [box-shadow:var(--field-inset-shadow)] px-2.5 py-2 text-[13px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)] border border-[var(--border-subtle)] hover:border-[var(--border-hairline)] focus:border-[var(--accent-primary)] focus:bg-[var(--bg-surface)] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/30 transition-[background-color,border-color,box-shadow] duration-150 disabled:opacity-50',
          className,
        )}
        {...props}
      />
    )
  },
)
Textarea.displayName = 'Textarea'

export function Label({ className, ...props }: React.LabelHTMLAttributes<HTMLLabelElement>) {
  return <label className={cn('block text-xs font-medium text-[var(--fg-secondary)] mb-1.5', className)} {...props} />
}

export interface BadgeProps extends React.HTMLAttributes<HTMLSpanElement> {
  tone?: 'neutral' | 'accent' | 'info' | 'violet' | 'ok' | 'warn' | 'err'
  dot?: boolean
  live?: boolean
}

const BADGE_TONE_MAP: Record<NonNullable<BadgeProps['tone']>, AuiBadgeTone> = {
  neutral: 'neutral',
  accent: 'purple',
  violet: 'purple',
  info: 'info',
  ok: 'success',
  warn: 'warning',
  err: 'danger',
}

const BADGE_SEMANTIC_CLASS: Record<NonNullable<BadgeProps['tone']>, string> = {
  neutral: 'text-[var(--fg-secondary)]',
  accent: 'text-[var(--accent-text)]',
  violet: 'text-[var(--tone-violet)]',
  info: 'text-[var(--status-info)]',
  ok: 'text-[var(--status-ok)]',
  warn: 'text-[var(--status-warn)]',
  err: 'text-[var(--status-err)]',
}

export function Badge({ className, tone = 'neutral', dot, live, title, children, ...props }: BadgeProps) {
  const wrappedChildren =
    typeof children === 'string' || typeof children === 'number' ? (
      <span title={title} className={BADGE_SEMANTIC_CLASS[tone]}>
        {children}
      </span>
    ) : (
      children
    )
  return (
    <AuiBadge
      tone={BADGE_TONE_MAP[tone]}
      size="sm"
      dot={dot}
      live={live}
      title={title}
      className={cn(
        'rounded-md mp-text-ui font-medium tabular-nums',
        tone === 'accent' && 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
        className,
      )}
      {...props}
    >
      {wrappedChildren}
    </AuiBadge>
  )
}

export interface InlineNoteProps extends React.HTMLAttributes<HTMLDivElement> {
  tone?: 'info' | 'ok' | 'warn' | 'err' | 'neutral'
  icon?: React.ReactNode
}

/**
 * 对应 DESIGN.md `.mp-inline-note`：无硬框柔和淡底内联提示条，替代卡片与弹窗内的实线框 Alert。
 */
export function InlineNote({ tone = 'info', icon, className, children, ...props }: InlineNoteProps) {
  const defaultIcon = {
    info: <Info className="h-3.5 w-3.5 shrink-0 mt-0.5" />,
    ok: <CheckCircle2 className="h-3.5 w-3.5 shrink-0 mt-0.5" />,
    warn: <AlertTriangle className="h-3.5 w-3.5 shrink-0 mt-0.5" />,
    err: <AlertCircle className="h-3.5 w-3.5 shrink-0 mt-0.5" />,
    neutral: <Info className="h-3.5 w-3.5 shrink-0 mt-0.5" />,
  }[tone]
  return (
    <div
      className={cn(
        'flex items-start gap-2 rounded-[9px] px-3 py-2 text-xs leading-5',
        {
          'bg-[var(--status-info-soft)] text-[var(--status-info)]': tone === 'info',
          'bg-[var(--status-ok-soft)] text-[var(--status-ok)]': tone === 'ok',
          'bg-[var(--status-warn-soft)] text-[var(--status-warn)]': tone === 'warn',
          'bg-[var(--status-err-soft)] text-[var(--status-err)]': tone === 'err',
          'bg-[var(--surface-recessed)] text-[var(--fg-secondary)]': tone === 'neutral',
        },
        className,
      )}
      {...props}
    >
      {icon ?? defaultIcon}
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  )
}

export interface StatusDotProps {
  status: 'ok' | 'warn' | 'err' | 'accent' | 'idle'
  pulse?: boolean
  label?: string
  className?: string
}

export function StatusDot({ status, pulse = false, label, className }: StatusDotProps) {
  const colorClass = {
    ok: 'bg-[var(--status-ok)]',
    warn: 'bg-[var(--status-warn)]',
    err: 'bg-[var(--status-err)]',
    accent: 'bg-[var(--accent-primary)]',
    idle: 'bg-[var(--fg-muted)]',
  }[status]
  return (
    <span className={cn('inline-flex items-center gap-1.5', className)}>
      <span className={cn('inline-block h-1.5 w-1.5 rounded-full shrink-0', colorClass, pulse && 'mp-dot-pulse')} />
      {label && <span className="text-xs text-[var(--fg-secondary)]">{label}</span>}
    </span>
  )
}

export interface SurfaceProps extends React.HTMLAttributes<HTMLDivElement> {
  padding?: 'none' | 'sm' | 'md' | 'lg'
  interactive?: boolean
  recessed?: boolean
}

export function Surface({ className, padding = 'md', interactive = false, recessed = false, ...props }: SurfaceProps) {
  return (
    <div
      className={cn(
        recessed
          ? 'rounded-[10px] bg-[var(--surface-recessed)] border border-transparent'
          : 'rounded-xl bg-[var(--bg-surface)] border border-[var(--border-hairline)] [box-shadow:var(--card-shadow)]',
        !recessed && interactive && 'mp-card-interactive',
        recessed && interactive && 'transition-colors duration-150 hover:bg-[var(--tile-hover-bg)]',
        {
          'p-0': padding === 'none',
          'p-4': padding === 'sm',
          'p-4 sm:p-5': padding === 'md',
          'p-5 sm:p-6': padding === 'lg',
        },
        className,
      )}
      {...props}
    />
  )
}

export interface WellProps extends React.HTMLAttributes<HTMLDivElement> {
  padding?: 'none' | 'xs' | 'sm' | 'md' | 'lg'
  interactive?: boolean
  selected?: boolean
}

/**
 * L2/L3 无框凹槽分区原语：用柔和浅底色阶替代内嵌实线框，彻底消除卡片套娃。
 */
export function Well({ className, padding = 'sm', interactive = false, selected = false, ...props }: WellProps) {
  return (
    <div
      className={cn(
        interactive ? 'mp-tile' : 'mp-well',
        selected && 'is-selected',
        {
          'p-0': padding === 'none',
          'p-2': padding === 'xs',
          'p-3': padding === 'sm',
          'p-4': padding === 'md',
          'p-5': padding === 'lg',
        },
        className,
      )}
      {...props}
    />
  )
}

export interface PageHeaderProps {
  title: string
  description?: string
  actions?: React.ReactNode
  meta?: React.ReactNode
  className?: string
}

export function PageHeader({ title, description, actions, meta, className }: PageHeaderProps) {
  return (
    <div className={cn('flex flex-wrap items-center justify-between gap-x-3 gap-y-2.5', className)}>
      <div className="min-w-0">
        <div className="flex items-center gap-2 flex-wrap">
          <h1 className="text-[20px] font-semibold tracking-[-0.02em] text-[var(--fg-primary)] leading-7">{title}</h1>
          {meta}
        </div>
        {description && <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-5 truncate">{description}</p>}
      </div>
      {actions && <div className="flex items-center gap-2 shrink-0 flex-wrap">{actions}</div>}
    </div>
  )
}

export function SectionHeader({
  title,
  description,
  actions,
  className,
}: {
  title: string
  description?: string
  actions?: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex flex-wrap items-center justify-between gap-x-3 gap-y-2', className)}>
      <div className="min-w-0">
        <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">{title}</h2>
        {description && <p className="mt-0.5 text-xs text-[var(--fg-muted)] truncate">{description}</p>}
      </div>
      {actions && <div className="flex flex-wrap items-center gap-2 max-w-full">{actions}</div>}
    </div>
  )
}

export function EmptyState({
  icon,
  title,
  description,
  action,
  framed = false,
  className,
}: {
  icon?: React.ReactNode
  title: string
  description?: string
  action?: React.ReactNode
  framed?: boolean
  className?: string
}) {
  return (
    <AuiEmptyState
      bare={!framed}
      icon={icon === undefined ? null : icon}
      title={title}
      text={description}
      action={action}
      className={cn('py-10 px-4', className)}
    />
  )
}

export function Skeleton({ className }: { className?: string }) {
  return <ShimmerSkeleton className={cn('rounded-lg', className)} />
}

export function CodeBlock({
  children,
  code,
  language,
  filename,
  showLineNumbers,
  maxHeight,
  copyable = true,
  className,
}: {
  children?: React.ReactNode
  code?: string
  language?: string
  filename?: string
  showLineNumbers?: boolean
  maxHeight?: number | string
  copyable?: boolean
  className?: string
}) {
  if (typeof code === 'string') {
    return (
      <AuiCodeBlock
        code={code}
        language={language}
        filename={filename}
        showLineNumbers={showLineNumbers}
        maxHeight={maxHeight}
        copyable={copyable}
        className={className}
      />
    )
  }
  return (
    <pre
      className={cn(
        'font-mono text-xs leading-5 bg-[var(--aui-surface)] border border-[var(--aui-border)] text-[var(--aui-muted)] rounded-[var(--aui-radius,8px)] p-3 overflow-x-auto',
        className,
      )}
    >
      {children}
    </pre>
  )
}

export function ProgressBar({
  value,
  tone = 'accent',
  className,
}: {
  value: number
  tone?: 'accent' | 'ok' | 'warn' | 'err'
  className?: string
}) {
  const clamped = Math.max(0, Math.min(100, Number.isFinite(value) ? value : 0))
  const barColor = {
    accent: 'bg-[var(--accent-primary)]',
    ok: 'bg-[var(--status-ok)]',
    warn: 'bg-[var(--status-warn)]',
    err: 'bg-[var(--status-err)]',
  }[tone]
  return (
    <div className={cn('h-1.5 w-full rounded-full bg-[var(--tile-hover-bg)] overflow-hidden', className)}>
      <div
        className={cn('h-full rounded-full transition-[width] duration-300 ease-[cubic-bezier(0.2,0,0,1)]', barColor)}
        style={{ width: `${clamped}%` }}
      />
    </div>
  )
}

/**
 * 零布局抖动平滑垂直折叠/展开原语（基于 CSS Grid 0fr -> 1fr）。
 */
export function Collapsible({
  open,
  className,
  innerClassName,
  children,
}: {
  open: boolean
  className?: string
  innerClassName?: string
  children: React.ReactNode
}) {
  return (
    <div className={cn('mp-collapsible', className)} data-open={open ? 'true' : 'false'} aria-hidden={!open}>
      <div className={cn('mp-collapsible-inner', innerClassName)}>{children}</div>
    </div>
  )
}

export interface MetricTileProps extends React.HTMLAttributes<HTMLDivElement> {
  label: string
  value: React.ReactNode
  hint?: React.ReactNode
  tone?: 'neutral' | 'accent' | 'info' | 'ok' | 'warn' | 'err'
  icon?: React.ReactNode
}

/**
 * 统一 KPI 指标砖（主站与插件共用）：L2 哑光表面 + 4px 栅格 + tabular-nums 数值对齐。
 */
export function MetricTile({
  label,
  value,
  hint,
  tone = 'neutral',
  icon,
  className,
  ...props
}: MetricTileProps) {
  const valueToneClass = {
    neutral: 'text-[var(--fg-primary)]',
    accent: 'text-[var(--accent-text)]',
    info: 'text-[var(--status-info)]',
    ok: 'text-[var(--status-ok)]',
    warn: 'text-[var(--status-warn)]',
    err: 'text-[var(--status-err)]',
  }[tone]
  return (
    <Surface padding="sm" className={cn('min-w-0', className)} {...props}>
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-[var(--fg-muted)] truncate">{label}</span>
        {icon && <span className="text-[var(--fg-muted)] shrink-0">{icon}</span>}
      </div>
      <div className={cn('mt-1.5 text-[20px] font-semibold tracking-[-0.02em] leading-7 tabular-nums truncate', valueToneClass)}>
        {value}
      </div>
      {hint && <div className="mt-1 text-xs text-[var(--fg-muted)] leading-4 truncate">{hint}</div>}
    </Surface>
  )
}

export interface SettingRowProps extends Omit<React.HTMLAttributes<HTMLDivElement>, 'title'> {
  title: React.ReactNode
  description?: React.ReactNode
  control: React.ReactNode
  disabled?: boolean
}

/**
 * 统一配置项开关/动作行（L3 无边框凹槽 Well，左说明 + 右控件对齐，彻底消除卡片套娃）。
 */
export function SettingRow({
  title,
  description,
  control,
  disabled = false,
  className,
  ...props
}: SettingRowProps) {
  return (
    <div
      className={cn(
        'mp-well flex items-center justify-between gap-3 px-3.5 py-2.5 min-h-[44px]',
        disabled && 'opacity-60',
        className,
      )}
      {...props}
    >
      <div className="min-w-0 flex-1">
        <div className="text-[13px] font-medium text-[var(--fg-primary)] leading-5">{title}</div>
        {description && <div className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">{description}</div>}
      </div>
      <div className="shrink-0 flex items-center gap-2">{control}</div>
    </div>
  )
}

export interface ChoiceChipProps extends React.ButtonHTMLAttributes<HTMLButtonElement> {
  selected?: boolean
  size?: 'sm' | 'md'
}

/**
 * 统一筛选/多选芯片原语（主站与插件共用）：杜绝散写 <button> 与废弃变量。
 */
export const ChoiceChip = React.forwardRef<HTMLButtonElement, ChoiceChipProps>(
  ({ selected = false, size = 'md', className, type = 'button', children, ...props }, ref) => (
    <button
      ref={ref}
      type={type}
      aria-pressed={selected}
      className={cn(
        'mp-touch-target inline-flex items-center justify-center gap-1.5 rounded-lg border text-xs font-medium whitespace-nowrap transition-colors duration-150 cursor-pointer disabled:pointer-events-none disabled:opacity-50 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]',
        size === 'sm' ? 'h-8 sm:h-7 px-3 sm:px-2.5' : 'h-9 sm:h-8 px-3.5 sm:px-3',
        selected
          ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] border-[color-mix(in_srgb,var(--accent-primary)_42%,transparent)]'
          : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)] border-transparent hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
        className,
      )}
      {...props}
    >
      {children}
    </button>
  ),
)
ChoiceChip.displayName = 'ChoiceChip'
