import { useMemo, useRef, useState } from 'react'
import { Check, ChevronDown, Search } from 'lucide-react'
import { Popover as AuiPopover } from '@/components/ui/popover-clean'
import { TextField as AuiTextField } from '@/components/ui/text-field-clean'
import { ScrollArea } from '@/components/ui/scroll-area-clean'
import { cn } from '../cn'

export interface ComboboxOption {
  value: string
  label: string
  description?: string
  disabled?: boolean
}

export interface ComboboxProps {
  options: ComboboxOption[]
  value: string
  onValueChange: (val: string) => void
  placeholder?: string
  searchPlaceholder?: string
  emptyText?: string
  allowCustomValue?: boolean
  disabled?: boolean
  className?: string
  ariaLabel?: string
}

/**
 * 基于 affectUI Popover + TextField + ScrollArea 组合的同源 Clean 可搜索选择器（无 Pro 依赖）。
 */
export function Combobox({
  options,
  value,
  onValueChange,
  placeholder = '请选择…',
  searchPlaceholder = '搜索选项…',
  emptyText = '未找到匹配项',
  allowCustomValue = false,
  disabled = false,
  className,
  ariaLabel,
}: ComboboxProps) {
  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')
  const anchorRef = useRef<HTMLButtonElement | null>(null)

  const selected = useMemo(() => options.find(o => o.value === value), [options, value])
  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return options
    return options.filter(
      o => o.label.toLowerCase().includes(q) || o.value.toLowerCase().includes(q) || (o.description || '').toLowerCase().includes(q),
    )
  }, [options, query])

  const pick = (next: string) => {
    onValueChange(next)
    setOpen(false)
    setQuery('')
  }

  return (
    <div className={cn('relative w-full', className)}>
      <button
        ref={anchorRef}
        type="button"
        disabled={disabled}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        onClick={() => setOpen(v => !v)}
        className="flex h-8.5 w-full items-center justify-between gap-2 rounded-[var(--aui-radius,8px)] border border-[var(--aui-border)] bg-[var(--aui-surface)] px-2.5 text-[13px] text-[var(--aui-ink)] hover:border-[var(--aui-border-strong)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--aui-focus)] transition-colors duration-150 cursor-pointer disabled:opacity-50"
      >
        <span className={cn('truncate text-left', !selected && !value && 'text-[var(--aui-placeholder)]')}>
          {selected?.label || value || placeholder}
        </span>
        <ChevronDown
          className={cn(
            'h-3.5 w-3.5 shrink-0 text-[var(--aui-muted)] transition-transform duration-150',
            open && 'rotate-180',
          )}
        />
      </button>

      <AuiPopover
        open={open}
        onClose={() => setOpen(false)}
        anchor={anchorRef}
        side="bottom"
        align="start"
        width={anchorRef.current?.offsetWidth || 280}
        className="p-2"
      >
        <div className="space-y-2">
          <AuiTextField
            value={query}
            onChange={e => setQuery(e.target.value)}
            placeholder={searchPlaceholder}
            size="sm"
            prefix={<Search className="h-3.5 w-3.5" />}
            clearable
            onClear={() => setQuery('')}
            onKeyDown={e => {
              if (e.key === 'Enter') {
                e.preventDefault()
                if (filtered.length > 0 && !filtered[0].disabled) {
                  pick(filtered[0].value)
                } else if (allowCustomValue && query.trim()) {
                  pick(query.trim())
                }
              }
            }}
          />
          <ScrollArea maxHeight={224} fade>
            <div role="listbox" className="space-y-0.5 py-0.5">
              {filtered.map(opt => {
                const active = opt.value === value
                return (
                  <button
                    key={opt.value}
                    type="button"
                    role="option"
                    aria-selected={active}
                    disabled={opt.disabled}
                    onClick={() => pick(opt.value)}
                    className={cn(
                      'w-full flex items-start gap-2 rounded-[var(--aui-radius-sm,6px)] px-2 py-1.5 text-left text-[13px] transition-colors duration-150 cursor-pointer disabled:opacity-40',
                      active
                        ? 'bg-[var(--aui-subtle)] text-[var(--aui-ink)] font-medium'
                        : 'text-[var(--aui-ink)] hover:bg-[var(--aui-subtle)]',
                    )}
                  >
                    <span className="w-4 pt-0.5 shrink-0 flex items-center justify-center">
                      {active && <Check className="h-3.5 w-3.5 text-[var(--aui-primary)]" />}
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="block truncate">{opt.label}</span>
                      {opt.description && (
                        <span className="block truncate text-xs text-[var(--aui-muted)]">{opt.description}</span>
                      )}
                    </span>
                  </button>
                )
              })}
              {filtered.length === 0 && (
                <div className="px-2 py-4 text-center text-xs text-[var(--aui-muted)]">
                  {allowCustomValue && query.trim() ? (
                    <button
                      type="button"
                      onClick={() => pick(query.trim())}
                      className="text-[var(--accent-text)] hover:underline cursor-pointer"
                    >
                      使用自定义值「{query.trim()}」
                    </button>
                  ) : (
                    emptyText
                  )}
                </div>
              )}
            </div>
          </ScrollArea>
        </div>
      </AuiPopover>
    </div>
  )
}
