import { useRef, useState } from 'react'
import { FileUp, Upload, X } from 'lucide-react'
import { Badge as AuiBadge } from '@/components/ui/badge-clean'
import { IconButton } from '@/components/ui/icon-button-clean'
import { cn } from '../cn'

export interface DropzoneProps {
  /** 允许的文件类型（传给 input accept，如 ".torrent" 或 ".zip,.tar.gz"） */
  accept?: string
  multiple?: boolean
  disabled?: boolean
  loading?: boolean
  title?: string
  description?: string
  /** 当前已选文件名称（展示可移除芯片） */
  selectedFileName?: string | null
  onClear?: () => void
  onFilesSelected: (files: File[]) => void
  compact?: boolean
  className?: string
  ariaLabel?: string
}

/**
 * 与 affectUI Clean 风格 100% 同源的拖拽/点击文件上传区（无 Pro 依赖）：
 * 消费 --aui-border / --aui-primary / --aui-surface / --aui-ease，统一收编全站所有文件导入入口。
 */
export function Dropzone({
  accept,
  multiple = false,
  disabled = false,
  loading = false,
  title = '点击或拖拽文件到此处',
  description,
  selectedFileName,
  onClear,
  onFilesSelected,
  compact = false,
  className,
  ariaLabel,
}: DropzoneProps) {
  const inputRef = useRef<HTMLInputElement | null>(null)
  const [dragging, setDragging] = useState(false)

  const handleFiles = (list: FileList | null) => {
    if (!list || list.length === 0 || disabled || loading) return
    const files = Array.from(list)
    onFilesSelected(multiple ? files : files.slice(0, 1))
  }

  return (
    <div
      role="button"
      tabIndex={disabled || loading ? -1 : 0}
      aria-label={ariaLabel || title}
      aria-disabled={disabled || loading}
      onClick={() => {
        if (!disabled && !loading) inputRef.current?.click()
      }}
      onKeyDown={e => {
        if (disabled || loading) return
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault()
          inputRef.current?.click()
        }
      }}
      onDragOver={e => {
        e.preventDefault()
        if (!disabled && !loading) setDragging(true)
      }}
      onDragLeave={e => {
        e.preventDefault()
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
          setDragging(false)
        }
      }}
      onDrop={e => {
        e.preventDefault()
        setDragging(false)
        handleFiles(e.dataTransfer.files)
      }}
      className={cn(
        'group relative rounded-[var(--aui-radius-lg,12px)] border border-dashed transition-[border-color,background-color,box-shadow] duration-150 cursor-pointer select-none focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--aui-focus)]',
        compact ? 'px-3 py-3' : 'px-4 py-5',
        dragging
          ? 'border-[var(--aui-primary)] bg-[color-mix(in_srgb,var(--aui-primary)_8%,var(--aui-surface))]'
          : 'border-[var(--aui-border-strong)] bg-[var(--aui-subtle)] hover:border-[var(--aui-primary)] hover:bg-[var(--aui-surface)]',
        (disabled || loading) && 'opacity-50 pointer-events-none',
        className,
      )}
    >
      <input
        ref={inputRef}
        type="file"
        accept={accept}
        multiple={multiple}
        disabled={disabled || loading}
        className="sr-only"
        onChange={e => {
          handleFiles(e.target.files)
          e.target.value = ''
        }}
      />
      <div className={cn('flex items-center gap-3', !compact && 'flex-col text-center')}>
        <span
          className={cn(
            'inline-flex items-center justify-center rounded-[var(--aui-radius,8px)] bg-[var(--aui-surface)] border border-[var(--aui-border)] text-[var(--aui-muted)] group-hover:text-[var(--aui-primary)] transition-colors duration-150 shrink-0',
            compact ? 'h-8 w-8' : 'h-10 w-10',
          )}
        >
          {selectedFileName ? <FileUp className="h-4 w-4 text-[var(--aui-primary)]" /> : <Upload className="h-4 w-4" />}
        </span>
        <div className="min-w-0 flex-1 space-y-1">
          <div className="text-[13px] font-medium text-[var(--aui-ink)] leading-5">{title}</div>
          {description && <div className="text-xs text-[var(--aui-muted)] leading-4">{description}</div>}
          {selectedFileName && (
            <div
              className="pt-1 inline-flex items-center gap-1.5 max-w-full"
              onClick={e => e.stopPropagation()}
            >
              <AuiBadge tone="info" size="sm" className="max-w-[240px] truncate font-mono">
                {selectedFileName}
              </AuiBadge>
              {onClear && (
                <IconButton
                  icon={<X className="h-3.5 w-3.5" />}
                  label="移除已选文件"
                  size="sm"
                  onClick={onClear}
                />
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
