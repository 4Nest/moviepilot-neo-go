import { replaceEqualDeep } from '@tanstack/react-query'
import { formatBytes } from '@/design-system'

export interface ActiveTransferQueueItem {
  key: string
  title?: string
  src?: string
  dest?: string
  mode?: string
  state?: 'hashing' | 'rapid_checking' | 'waiting_rapid' | 'queued' | 'uploading' | 'moving' | 'copying' | 'completing' | 'running' | string
  stage_label?: string
  is_rapid?: boolean
  uploaded_bytes?: number
  total_bytes?: number
  progress?: number
  speed_bps?: number
  eta_seconds?: number
  part_num?: number
  total_parts?: number
  retry_count?: number
  max_retries?: number
  next_retry_at?: string
  upload_at?: string
  local_strm_ready?: boolean
  strategy?: string
  can_force_upload?: boolean
  can_cancel?: boolean
  started_at?: string
  type?: string
  image?: string
  seasons?: string
  episodes?: string
  category?: string
  quality?: string
  src_storage?: string
  dest_storage?: string
}

export function formatDurationShort(sec?: number): string {
  if (!sec || sec <= 0 || !Number.isFinite(sec)) return ''
  if (sec < 60) return `${Math.ceil(sec)}s`
  const m = Math.floor(sec / 60)
  const s = Math.floor(sec % 60)
  if (m < 60) return s > 0 ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return rm > 0 ? `${h}h ${rm}m` : `${h}h`
}

export function formatSpeed(bps?: number): string {
  if (!bps || bps <= 0 || !Number.isFinite(bps)) return ''
  return `${formatBytes(bps, 1)}/s`
}

export function getStageBadgeMeta(item: ActiveTransferQueueItem): { label: string; className: string } {
  const dest = (item.dest_storage || '').trim().toLowerCase()
  const is139 = dest === 'u139'
  const isGuangya = dest === 'guangya'
  const isGDrive = dest === 'gdrive' || dest === 'googledrive' || dest === 'google_drive' || dest === 'gd'
  switch (item.state) {
    case 'hashing':
      return {
        label:
          item.stage_label ||
          (is139
            ? '计算 SHA256'
            : isGuangya
              ? '计算 MD5/GCID'
              : isGDrive
                ? '准备断点续传校验'
                : '计算 SHA1'),
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
    case 'rapid_checking':
      return {
        label:
          item.stage_label ||
          (is139
            ? '校验移动云盘秒传'
            : isGuangya
              ? '校验光鸭云盘秒传'
              : isGDrive
                ? '准备 Google Drive 上传'
                : '校验 115 秒传'),
        className: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      }
    case 'waiting_rapid':
      return {
        label: item.stage_label || '等待秒传',
        className: 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
      }
    case 'queued':
      return {
        label: item.stage_label || '排队上传',
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
    case 'uploading':
      return {
        label:
          item.stage_label ||
          (is139
            ? '移动云盘上传中'
            : isGuangya
              ? '光鸭云盘上传中'
              : isGDrive
                ? 'Google Drive 上传中'
                : '115 上传中'),
        className: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      }
    case 'moving':
      return {
        label: item.stage_label || '正在移动文件',
        className: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      }
    case 'copying':
      return {
        label: item.stage_label || '正在复制文件',
        className: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      }
    case 'completing':
      return {
        label:
          item.stage_label ||
          (item.is_rapid
            ? is139
              ? '移动云盘秒传命中'
              : isGuangya
                ? '光鸭云盘秒传命中'
                : '115 秒传命中'
            : '合并与 STRM'),
        className: 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]',
      }
    default:
      return {
        label: item.stage_label || '整理中',
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
  }
}

/**
 * 按任务稳定 key 做深度结构共享：
 * 即使队列头部完成移出或中部插入导致数组下标变化，内容未变的任务仍复用上一帧对象引用，
 * 配合 React.memo 避免无关行重渲染；若整个快照完全未变则直接复用原数组引用。
 */
export function preserveTransferQueueItemRefs(oldData: unknown, newData: unknown): unknown {
  if (!Array.isArray(oldData) || !Array.isArray(newData)) {
    return replaceEqualDeep(oldData, newData)
  }
  const prevByKey = new Map<string, ActiveTransferQueueItem>()
  for (const item of oldData as ActiveTransferQueueItem[]) {
    if (item && typeof item.key === 'string') {
      prevByKey.set(item.key, item)
    }
  }
  let allSameRef = oldData.length === newData.length
  const result = new Array<ActiveTransferQueueItem>(newData.length)
  for (let i = 0; i < newData.length; i++) {
    const nextItem = newData[i] as ActiveTransferQueueItem
    const prevItem =
      nextItem && typeof nextItem.key === 'string' ? prevByKey.get(nextItem.key) : undefined
    const shared =
      prevItem !== undefined
        ? (replaceEqualDeep(prevItem, nextItem) as ActiveTransferQueueItem)
        : nextItem
    result[i] = shared
    if (allSameRef && oldData[i] !== shared) {
      allSameRef = false
    }
  }
  return allSameRef ? oldData : result
}
