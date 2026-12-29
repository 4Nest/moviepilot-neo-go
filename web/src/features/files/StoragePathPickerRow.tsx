import { memo, type KeyboardEvent } from 'react'
import { Check, ChevronRight, Folder } from 'lucide-react'
import { cn } from '@/design-system'

export interface StoragePathPickerRowProps {
  index: number
  totalCount: number
  name: string
  normPath: string
  fileId: string
  isSelected: boolean
  privacyMode: boolean
  onSelect: (normPath: string, fileId: string) => void
  onEnter: (normPath: string, fileId: string) => void
  onFocusIndex: (index: number) => void
  onKeyDown: (index: number, normPath: string, fileId: string, e: KeyboardEvent<HTMLButtonElement>) => void
}

/**
 * 存储目录选择器单行组件（React.memo 隔离未变化行的无效重渲染）。
 */
export const StoragePathPickerRow = memo(function StoragePathPickerRow({
  index,
  totalCount,
  name,
  normPath,
  fileId,
  isSelected,
  privacyMode,
  onSelect,
  onEnter,
  onFocusIndex,
  onKeyDown,
}: StoragePathPickerRowProps) {
  return (
    <div
      role="listitem"
      aria-posinset={index + 1}
      aria-setsize={totalCount}
      className={cn(
        'group h-9 px-1.5 rounded-md flex items-center justify-between gap-1 text-xs select-none transition-colors',
        isSelected
          ? 'bg-[var(--tile-selected-bg)] text-[var(--fg-primary)] font-medium'
          : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
      )}
    >
      <button
        type="button"
        data-picker-row-index={index}
        aria-label={`选择目录 ${name}`}
        aria-pressed={isSelected}
        onFocus={() => onFocusIndex(index)}
        onKeyDown={e => onKeyDown(index, normPath, fileId, e)}
        onClick={() => onSelect(normPath, fileId)}
        onDoubleClick={() => onEnter(normPath, fileId)}
        className="flex items-center gap-2 min-w-0 flex-1 h-full px-1 text-left rounded-md cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/45"
      >
        <Folder className="h-4 w-4 text-[var(--status-warn)] shrink-0" />
        <span className="truncate mp-privacy">{name}</span>
      </button>
      <div className="flex items-center gap-1 shrink-0">
        {isSelected && <Check className="h-3.5 w-3.5 text-[var(--accent-text)]" />}
        <button
          type="button"
          title={privacyMode ? '进入下级目录' : `进入 ${name}`}
          aria-label={`进入 ${name}`}
          onFocus={() => onFocusIndex(index)}
          onClick={() => onEnter(normPath, fileId)}
          className="mp-touch-target h-6 px-1.5 rounded-md mp-text-ui text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--bg-surface)] inline-flex items-center gap-0.5 cursor-pointer transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/45"
        >
          <span>进入</span>
          <ChevronRight className="h-3 w-3" />
        </button>
      </div>
    </div>
  )
})
