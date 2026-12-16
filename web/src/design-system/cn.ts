import { clsx, type ClassValue } from 'clsx'
import { twMerge } from 'tailwind-merge'

export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs))
}

export function formatBytes(bytes?: number | null, decimals = 1): string {
  if (bytes === undefined || bytes === null || !Number.isFinite(bytes)) return '0 B'
  if (bytes === 0) return '0 B'
  const sign = bytes < 0 ? '-' : ''
  const abs = Math.abs(bytes)
  const safeDecimals = Math.max(0, Math.floor(decimals))
  if (abs < 1) {
    return `${sign}${abs.toFixed(safeDecimals)} B`
  }
  const k = 1024
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  const rawIdx = Math.floor(Math.log(abs) / Math.log(k))
  const i = Math.max(0, Math.min(rawIdx, units.length - 1))
  return `${sign}${(abs / k ** i).toFixed(i === 0 ? 0 : safeDecimals)} ${units[i]}`
}

export function formatSpeed(bytesPerSec?: number | null): string {
  if (bytesPerSec === undefined || bytesPerSec === null || !Number.isFinite(bytesPerSec) || bytesPerSec <= 0) {
    return '0 B/s'
  }
  return `${formatBytes(bytesPerSec, 1)}/s`
}

export function formatDuration(seconds?: number | null): string {
  if (seconds === undefined || seconds === null || !Number.isFinite(seconds) || seconds <= 0) return '0s'
  const d = Math.floor(seconds / 86400)
  const h = Math.floor((seconds % 86400) / 3600)
  const m = Math.floor((seconds % 3600) / 60)
  const s = Math.floor(seconds % 60)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  if (m > 0) return `${m}m ${s}s`
  return `${s}s`
}

const SPACE_TS_RE =
  /^(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}(?::\d{2})?)(?:\.(\d+))?(?:\s*(Z|UTC|[+-]\d{2}(?::?\d{2})?)(?:\s+[A-Z]{2,5})?)?$/i

/**
 * 跨引擎（Chrome V8 / Safari WebKit）安全解析时间戳毫秒数：
 * 优先识别绝对毫秒时间戳（number 或对象上的 date_ts/timestamp），
 * 并统一规范化 `"YYYY-MM-DD HH:MM:SS"`、RFC3339、Go `time.Time.String()`（`+0800 CST` / `+0000 UTC`）与 PG 短偏移（`+00`）。
 */
export function parseTimestampMs(
  input?: string | number | null,
  fallback?: string | number | null,
): number {
  const primary = parseSingleTimestampMs(input)
  if (Number.isFinite(primary)) return primary
  if (fallback !== undefined) {
    return parseSingleTimestampMs(fallback)
  }
  return Number.NaN
}

function parseSingleTimestampMs(input?: string | number | null): number {
  if (input === undefined || input === null || input === '') return Number.NaN
  if (typeof input === 'number') return Number.isFinite(input) && input > 0 ? input : Number.NaN
  const trimmed = input.trim()
  if (!trimmed) return Number.NaN
  if (/^\d{13}$/.test(trimmed)) {
    const ms = Number(trimmed)
    return Number.isFinite(ms) ? ms : Number.NaN
  }
  const m = SPACE_TS_RE.exec(trimmed)
  if (m) {
    const [, datePart, timePart, fracPart, tzRaw] = m
    const msPart = fracPart ? `.${fracPart.slice(0, 3).padEnd(3, '0')}` : ''
    let tzPart = ''
    if (tzRaw) {
      const upperTz = tzRaw.toUpperCase()
      if (upperTz === 'Z' || upperTz === 'UTC') {
        tzPart = 'Z'
      } else if (/^[+-]\d{2}$/.test(upperTz)) {
        tzPart = `${upperTz}:00`
      } else if (/^[+-]\d{4}$/.test(upperTz)) {
        tzPart = `${upperTz.slice(0, 3)}:${upperTz.slice(3)}`
      } else {
        tzPart = upperTz
      }
    }
    const iso = `${datePart}T${timePart}${msPart}${tzPart}`
    const parsed = Date.parse(iso)
    if (Number.isFinite(parsed)) return parsed
  }
  const fallback = Date.parse(trimmed)
  return Number.isFinite(fallback) ? fallback : Number.NaN
}

export function formatRelativeTime(
  input?: string | number | null,
  fallback?: string | number | null,
): string {
  if (
    (input === undefined || input === null || input === '' || input === 0) &&
    (fallback === undefined || fallback === null || fallback === '' || fallback === 0)
  ) {
    return '—'
  }
  const ts = parseTimestampMs(input, fallback)
  if (!Number.isFinite(ts)) return String(input || fallback || '—')
  const diffSec = Math.floor((Date.now() - ts) / 1000)
  if (diffSec < 0) {
    const abs = Math.abs(diffSec)
    if (abs < 3600) return `${Math.ceil(abs / 60)} 分钟后`
    if (abs < 86400) return `${Math.ceil(abs / 3600)} 小时后`
    return `${Math.ceil(abs / 86400)} 天后`
  }
  if (diffSec < 60) return '刚刚'
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)} 分钟前`
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)} 小时前`
  if (diffSec < 86400 * 30) return `${Math.floor(diffSec / 86400)} 天前`
  return new Date(ts).toLocaleDateString('zh-CN')
}

export function formatTimeMs(ms?: number | null): string {
  if (ms === undefined || ms === null || !Number.isFinite(ms)) return '—'
  if (ms < 1) return `${ms.toFixed(2)}ms`
  if (ms < 1000) return `${Math.round(ms)}ms`
  return `${(ms / 1000).toFixed(2)}s`
}
