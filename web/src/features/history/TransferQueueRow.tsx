import { memo } from 'react'
import {
  Clock,
  CloudUpload,
  FileVideo,
  HardDrive,
  Play,
  Square,
} from 'lucide-react'
import { Badge, Button, ShimmerSkeleton, ShimmerText, Spinner, cn, formatBytes } from '@/design-system'
import {
  formatDurationShort,
  formatSpeed,
  getStageBadgeMeta,
  type ActiveTransferQueueItem,
} from './transferQueueUtils'

export interface TransferQueueRowProps {
  item: ActiveTransferQueueItem
  compact: boolean
  privacyMode: boolean
  isBusy: boolean
  isLast: boolean
  onForceUpload: (key: string) => void
  onRequestCancel: (item: ActiveTransferQueueItem) => void
  onFocusKey: (key: string) => void
}

/**
 * 整理与云盘上传队列单行组件（React.memo 隔离单行进度轮询更新）。
 */
export const TransferQueueRow = memo(function TransferQueueRow({
  item,
  compact,
  privacyMode,
  isBusy,
  isLast,
  onForceUpload,
  onRequestCancel,
  onFocusKey,
}: TransferQueueRowProps) {
  const safeTitle = (val?: string | null) => (privacyMode || !val ? undefined : val)
  const badge = getStageBadgeMeta(item)
  const pct = Math.max(0, Math.min(100, Number(item.progress) || 0))
  const isCloudUploading = item.state === 'uploading' || item.state === 'completing'
  const isLocalTransfer = item.state === 'moving' || item.state === 'copying'
  const isTransferring = isCloudUploading || isLocalTransfer
  const isWaiting = item.state === 'waiting_rapid'
  const isChecking = item.state === 'hashing' || item.state === 'rapid_checking'
  const hasByteProgress = isCloudUploading || (isLocalTransfer && (pct > 0 || (item.uploaded_bytes || 0) > 0))
  const isIndeterminate = isChecking || ((isLocalTransfer || item.state === 'running') && !hasByteProgress)
  const speedText = formatSpeed(item.speed_bps)
  const etaText = formatDurationShort(item.eta_seconds)
  const hasBytes = (item.total_bytes || 0) > 0

  return (
    <div
      data-queue-row-key={item.key}
      onFocusCapture={() => onFocusKey(item.key)}
      className={cn(
        compact ? 'px-3 py-2.5 space-y-2' : 'px-4 py-3 space-y-2',
        !isLast && 'border-b border-[var(--border-hairline)]',
      )}
    >
      {/* 第一行：标题 + 阶段徽标 + 快捷操作 */}
      <div className="flex items-center justify-between gap-2 min-w-0">
        <div className="flex items-center gap-2 min-w-0 flex-1">
          <span
            className={cn(
              'h-6 w-6 rounded-md inline-flex items-center justify-center shrink-0',
              isTransferring
                ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                : isWaiting
                  ? 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]'
                  : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
            )}
          >
            {isCloudUploading ? (
              <CloudUpload className="h-3.5 w-3.5" />
            ) : isLocalTransfer ? (
              <HardDrive className="h-3.5 w-3.5" />
            ) : isWaiting ? (
              <Clock className="h-3.5 w-3.5" />
            ) : isChecking ? (
              <Spinner size={14} />
            ) : (
              <FileVideo className="h-3.5 w-3.5" />
            )}
          </span>
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-1.5 min-w-0">
              <span
                className="font-medium text-[var(--fg-primary)] truncate mp-privacy"
                title={safeTitle(item.dest || item.title)}
              >
                {item.title || item.dest || item.src}
              </span>
              <Badge
                tone={
                  item.state === 'completing'
                    ? 'ok'
                    : isWaiting
                      ? 'warn'
                      : item.state === 'rapid_checking' || item.state === 'copying'
                        ? 'info'
                        : isTransferring
                          ? 'accent'
                          : 'neutral'
                }
                live={isTransferring || isChecking}
                dot={isWaiting}
                className="shrink-0"
              >
                {isChecking ? <ShimmerText>{badge.label}</ShimmerText> : badge.label}
              </Badge>
              {item.local_strm_ready && (
                <span
                  title="等待上传期间已生成本地临时 STRM，媒体服可直接播放"
                  className="hidden sm:inline-flex items-center gap-1 px-1.5 py-[1px] rounded-md mp-text-ui bg-[var(--status-ok-soft)] text-[var(--status-ok)] shrink-0"
                >
                  <HardDrive className="h-2.5 w-2.5" />
                  本地临时 STRM 可播
                </span>
              )}
            </div>
          </div>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          {hasByteProgress && (
            <span className="text-xs font-semibold tabular-nums text-[var(--fg-primary)]">
              {pct.toFixed(1)}%
            </span>
          )}
          {item.can_force_upload && (
            <Button
              type="button"
              size="xs"
              variant="secondary"
              disabled={isBusy}
              onClick={() => onForceUpload(item.key)}
              title="跳过剩余延迟等待，立即上传至云盘"
            >
              <Play className="h-3 w-3" />
              立即上传
            </Button>
          )}
          {item.can_cancel && (
            <Button
              type="button"
              size="xs"
              variant="ghost"
              disabled={isBusy}
              onClick={() => onRequestCancel(item)}
              aria-label={`取消 ${item.title || item.key}`}
              title="取消任务（已传分片保留续传）"
              className="text-[var(--fg-muted)] hover:text-[var(--status-err)]"
            >
              <Square className="h-3 w-3" />
              取消
            </Button>
          )}
        </div>
      </div>

      {/* 第二行：实时进度条 */}
      <div
        role="progressbar"
        aria-valuenow={Math.round(pct)}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-label={`${item.title || '整理任务'} 进度`}
        className="h-1.5 w-full rounded-full bg-[var(--surface-recessed)] overflow-hidden"
      >
        {isIndeterminate ? (
          <ShimmerSkeleton width="100%" height="100%" radius={999} />
        ) : isWaiting ? (
          <div className="h-full w-full rounded-full bg-[var(--status-warn)]/30" />
        ) : (
          <div
            className={cn(
              'h-full rounded-full transition-[width] duration-300 ease-out',
              item.state === 'completing'
                ? 'bg-[var(--status-ok)]'
                : 'bg-[var(--accent-primary)]',
            )}
            style={{ width: `${Math.max(pct, hasByteProgress ? 2 : 0)}%` }}
          />
        )}
      </div>

      {/* 第三行：速率、字节、分片或等待秒传倒计时详情 */}
      <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 mp-text-ui text-[var(--fg-muted)] tabular-nums">
        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-0.5 min-w-0">
          {hasBytes && (
            <span>
              {hasByteProgress && (item.uploaded_bytes || 0) > 0
                ? `${formatBytes(item.uploaded_bytes || 0, 1)} / ${formatBytes(item.total_bytes || 0, 1)}`
                : formatBytes(item.total_bytes || 0, 1)}
            </span>
          )}
          {speedText && <span className="text-[var(--fg-primary)] font-medium">{speedText}</span>}
          {etaText && <span>剩余 {etaText}</span>}
          {(item.total_parts || 0) > 1 && isCloudUploading && (
            <span>
              分片 {item.part_num || 0}/{item.total_parts}
            </span>
          )}
          {isWaiting && item.next_retry_at && <span>下次秒传校验 {item.next_retry_at}</span>}
          {isWaiting && item.upload_at && <span>超时转上传 {item.upload_at}</span>}
        </div>
        {item.dest && (
          <span className="truncate max-w-[260px] mp-text-ui mp-privacy" title={safeTitle(item.dest)}>
            {item.dest}
          </span>
        )}
      </div>
    </div>
  )
})
