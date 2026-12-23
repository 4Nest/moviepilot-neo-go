import React, { useEffect, useMemo, useRef, useState } from 'react'
import { Search } from 'lucide-react'
import { Dialog as AuiDialog } from '@/components/ui/dialog-clean'
import { TextField as AuiTextField } from '@/components/ui/text-field-clean'
import { Kbd } from '@/components/ui/kbd-clean'
import { ScrollArea } from '@/components/ui/scroll-area-clean'
import { EmptyState as AuiEmptyState } from '@/components/ui/empty-state-clean'
import { cn } from '../cn'

export interface CommandItem {
  id: string
  label: string
  description?: string
  group?: string
  icon?: React.ReactNode
  keywords?: string[]
  shortcut?: string | readonly string[]
  onSelect: () => void
}

export interface CommandMenuProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  items: CommandItem[]
  title?: string
  placeholder?: string
  emptyText?: string
}

/**
 * 基于 affectUI Dialog + TextField + Kbd + ScrollArea 组合的全局快捷指令面板（无 Pro 依赖）：
 * 支持方向键导航、回车触发、分组筛选与关键字检索。
 */
export function CommandMenu({
  open,
  onOpenChange,
  items,
  title = '快捷命令与页面跳转',
  placeholder = '输入页面名、工具或命令…',
  emptyText = '没有找到匹配的命令',
}: CommandMenuProps) {
  const [query, setQuery] = useState('')
  const [activeIdx, setActiveIdx] = useState(0)
  const inputRef = useRef<HTMLInputElement | null>(null)

  useEffect(() => {
    if (!open) {
      setQuery('')
      setActiveIdx(0)
    }
  }, [open])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return items
    return items.filter(it => {
      const hay = [it.label, it.description || '', it.group || '', ...(it.keywords || [])].join(' ').toLowerCase()
      return hay.includes(q)
    })
  }, [items, query])

  const grouped = useMemo(() => {
    const map = new Map<string, Array<CommandItem & { flatIndex: number }>>()
    filtered.forEach((item, flatIndex) => {
      const g = item.group || '快捷操作'
      const arr = map.get(g) ?? []
      arr.push({ ...item, flatIndex })
      map.set(g, arr)
    })
    return Array.from(map.entries())
  }, [filtered])

  const safeIdx = filtered.length > 0 ? Math.min(activeIdx, filtered.length - 1) : -1

  const runItem = (item?: CommandItem) => {
    if (!item) return
    onOpenChange(false)
    item.onSelect()
  }

  return (
    <AuiDialog
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      size="md"
      initialFocus={inputRef}
      footer={
        <div className="flex items-center justify-between w-full text-xs text-[var(--aui-muted)]">
          <span className="inline-flex items-center gap-2">
            <span className="inline-flex items-center gap-1">
              <Kbd keys="up" size="sm" />
              <Kbd keys="down" size="sm" />
              选择
            </span>
            <span className="inline-flex items-center gap-1">
              <Kbd keys="enter" size="sm" />
              执行
            </span>
          </span>
          <span className="inline-flex items-center gap-1">
            <Kbd keys="esc" size="sm" />
            关闭
          </span>
        </div>
      }
    >
      <div className="space-y-3">
        <AuiTextField
          ref={inputRef}
          value={query}
          onChange={e => {
            setQuery(e.target.value)
            setActiveIdx(0)
          }}
          placeholder={placeholder}
          prefix={<Search className="h-3.5 w-3.5" />}
          clearable
          onClear={() => {
            setQuery('')
            setActiveIdx(0)
          }}
          onKeyDown={e => {
            if (filtered.length === 0) return
            if (e.key === 'ArrowDown') {
              e.preventDefault()
              setActiveIdx(i => (i + 1) % filtered.length)
            } else if (e.key === 'ArrowUp') {
              e.preventDefault()
              setActiveIdx(i => (i - 1 + filtered.length) % filtered.length)
            } else if (e.key === 'Enter' && safeIdx >= 0) {
              e.preventDefault()
              runItem(filtered[safeIdx])
            }
          }}
        />

        {filtered.length === 0 ? (
          <AuiEmptyState bare title={emptyText} text="试试更换关键词或直接按 Esc 关闭" />
        ) : (
          <ScrollArea maxHeight={340} fade>
            <div className="space-y-3 pr-1">
              {grouped.map(([groupName, groupItems]) => (
                <div key={groupName} className="space-y-1">
                  <div className="px-2 mp-text-ui text-[var(--aui-muted)]">{groupName}</div>
                  {groupItems.map(item => {
                    const active = item.flatIndex === safeIdx
                    return (
                      <button
                        key={item.id}
                        type="button"
                        onMouseEnter={() => setActiveIdx(item.flatIndex)}
                        onClick={() => runItem(item)}
                        className={cn(
                          'w-full flex items-center justify-between gap-3 rounded-[var(--aui-radius-sm,6px)] px-2.5 py-2 text-left transition-colors duration-150 cursor-pointer',
                          active ? 'bg-[var(--aui-subtle)] text-[var(--aui-ink)]' : 'text-[var(--aui-ink)] hover:bg-[var(--aui-subtle)]',
                        )}
                      >
                        <div className="flex items-center gap-2 min-w-0 flex-1">
                          {item.icon && (
                            <span className="shrink-0 text-[var(--aui-muted)] [&>svg]:h-4 [&>svg]:w-4">{item.icon}</span>
                          )}
                          <div className="min-w-0 flex-1">
                            <div className="text-[13px] font-medium truncate">{item.label}</div>
                            {item.description && (
                              <div className="text-xs text-[var(--aui-muted)] truncate">{item.description}</div>
                            )}
                          </div>
                        </div>
                        {item.shortcut && <Kbd keys={item.shortcut} size="sm" />}
                      </button>
                    )
                  })}
                </div>
              ))}
            </div>
          </ScrollArea>
        )}
      </div>
    </AuiDialog>
  )
}
