import React from 'react'
import { cn } from '@/design-system'

/**
 * 统一 Quiet Workbench 风格的双色矢量服务图标套件（24×24 viewBox，1.75px 均线 + 16% 柔色面填充）：
 * 100% 响应暗/亮双主题 CSS 变量（--tone-*-soft / --tone-* / --accent-*），
 * 与 SettingSectionCard 顶栏图标及全站 Lucide 线条保持完全一致的视觉语法。
 */

interface SvgProps {
  className?: string
}

const STROKE = {
  fill: 'none',
  stroke: 'currentColor',
  strokeWidth: 1.75,
  strokeLinecap: 'round' as const,
  strokeLinejoin: 'round' as const,
}

/** qBittorrent：双轨弧线 + 居中高速下行箭 */
function QBittorrentSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <circle cx="12" cy="12" r="9" fill="currentColor" fillOpacity="0.12" strokeOpacity="0.4" />
      <path d="M12 7v8" />
      <path d="M8.75 12.25 12 15.5l3.25-3.25" />
      <path d="M7.5 16.75c1.25.95 2.8 1.5 4.5 1.5s3.25-.55 4.5-1.5" />
    </svg>
  )
}

/** Transmission：双向 P2P 传输控制节点 */
function TransmissionSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <rect x="4" y="4" width="16" height="16" rx="4" fill="currentColor" fillOpacity="0.12" stroke="none" />
      <path d="M8.5 7v10" />
      <path d="m6 9.5 2.5-2.5L11 9.5" />
      <path d="M15.5 17V7" />
      <path d="m13 14.5 2.5 2.5 2.5-2.5" />
    </svg>
  )
}

/** rTorrent / 通用下载器：终端速度传输 */
function RTorrentSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <rect x="3.5" y="4.5" width="17" height="15" rx="3.5" fill="currentColor" fillOpacity="0.12" />
      <path d="m7.75 9.5 2.75 2.5-2.75 2.5" />
      <path d="M12.5 14.5h3.75" />
    </svg>
  )
}

/** Emby：六边形棱镜 + 内嵌播放三角 */
function EmbySvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M12 3.25 19.5 7.6v8.8L12 20.75 4.5 16.4V7.6L12 3.25Z"
        fill="currentColor"
        fillOpacity="0.14"
      />
      <path d="M10.25 8.75 15.75 12l-5.5 3.25v-6.5Z" fill="currentColor" fillOpacity="0.35" />
    </svg>
  )
}

/** Jellyfin：柔滑圆角水滴棱镜 + 播放内芯 */
function JellyfinSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M12 3.75c2.2 0 7.6 9.2 6.65 11.7-.95 2.5-12.35 2.5-13.3 0C4.4 12.95 9.8 3.75 12 3.75Z"
        fill="currentColor"
        fillOpacity="0.14"
      />
      <path
        d="M12 9.1c.9 0 3.05 3.65 2.65 4.65-.4 1-4.9 1-5.3 0-.4-1 1.75-4.65 2.65-4.65Z"
        fill="currentColor"
        fillOpacity="0.35"
      />
    </svg>
  )
}

/** Plex：锐利双切面影院折角箭头 */
function PlexSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M7.5 4.75h4.2L17 12l-5.3 7.25H7.5L12.8 12 7.5 4.75Z"
        fill="currentColor"
        fillOpacity="0.22"
      />
      <path d="M12.8 12h4.2" strokeOpacity="0.45" />
    </svg>
  )
}

/** 本地存储 / NAS：双层精密硬盘阵列 */
function LocalStorageSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <rect x="4" y="5" width="16" height="6" rx="2" fill="currentColor" fillOpacity="0.14" />
      <rect x="4" y="13" width="16" height="6" rx="2" fill="currentColor" fillOpacity="0.14" />
      <circle cx="16.75" cy="8" r="0.85" fill="currentColor" stroke="none" />
      <circle cx="16.75" cy="16" r="0.85" fill="currentColor" stroke="none" />
      <path d="M7.5 8h4.5M7.5 16h4.5" />
    </svg>
  )
}

/** 115 网盘：云朵 + 直链闪电 */
function Cloud115Svg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M7.25 17.25H6.5a4 4 0 0 1-.4-7.98A5.5 5.5 0 0 1 16.7 8.1a3.75 3.75 0 0 1 .55 7.45"
        fill="currentColor"
        fillOpacity="0.13"
      />
      <path d="M13 11.25 10.25 15h2.5L11.5 19.25 15.25 14h-2.5L13 11.25Z" fill="currentColor" fillOpacity="0.32" />
    </svg>
  )
}

/** 中国移动云盘 (139)：云朵 + 同步信号流 */
function Cloud139Svg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M6.75 17.75h10.5a3.75 3.75 0 0 0 .5-7.46A5.5 5.5 0 0 0 7.1 8.85a4 4 0 0 0-.35 8.9Z"
        fill="currentColor"
        fillOpacity="0.14"
      />
      <path d="M9.25 14c.85-.85 1.9-.85 2.75 0s1.9.85 2.75 0" />
    </svg>
  )
}

/** 通用云存储 / Alist / OpenList / 阿里云盘：云端存储节点 */
function GenericCloudSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M6.75 17.5h10.5a3.75 3.75 0 0 0 .5-7.46A5.5 5.5 0 0 0 7.1 8.6a4 4 0 0 0-.35 8.9Z"
        fill="currentColor"
        fillOpacity="0.14"
      />
      <path d="M12 11.5v3.5m0-3.5-1.75 1.75M12 11.5l1.75 1.75" />
    </svg>
  )
}

/** Telegram：精致双面折纸纸飞机 */
function TelegramSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M20.25 4.75 3.75 11.2l5.75 2.15 2.15 5.9 2.95-3.45 4.1 2.95 1.55-14Z"
        fill="currentColor"
        fillOpacity="0.16"
      />
      <path d="M20.25 4.75 9.5 13.35" />
    </svg>
  )
}

/** 企业微信：双层消息气泡 */
function WechatSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M10.5 5.25c-3.45 0-6.25 2.35-6.25 5.25 0 1.45.7 2.75 1.85 3.7l-.6 2.3 2.4-.95c.8.25 1.65.4 2.6.4"
        fill="currentColor"
        fillOpacity="0.13"
      />
      <path
        d="M14.5 9.75c2.9 0 5.25 1.95 5.25 4.35 0 1.2-.55 2.3-1.5 3.1l.5 1.9-2-.8c-.7.2-1.45.3-2.25.3-2.9 0-5.25-1.95-5.25-4.35s2.35-4.5 5.25-4.5Z"
        fill="currentColor"
        fillOpacity="0.2"
      />
    </svg>
  )
}

/** Webhook：精密三向钩环 */
function WebhookSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <circle cx="12" cy="7" r="2.75" fill="currentColor" fillOpacity="0.2" />
      <circle cx="7" cy="16.25" r="2.75" fill="currentColor" fillOpacity="0.2" />
      <circle cx="17" cy="16.25" r="2.75" fill="currentColor" fillOpacity="0.2" />
      <path d="M10.65 9.4 8.35 13.85M13.35 9.4l2.3 4.45M9.75 16.25h4.5" />
    </svg>
  )
}

/** App 推送 / 通用通知：精致铃铛 */
function NotificationBellSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M18 15.25H6l1.35-1.65V10.5a4.65 4.65 0 0 1 9.3 0v3.1L18 15.25Z"
        fill="currentColor"
        fillOpacity="0.16"
      />
      <path d="M10.25 18.25a2 2 0 0 0 3.5 0" />
    </svg>
  )
}

/** 全局前置门禁：双色精密护盾 + 确认勾 */
function FilterPreGateSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path
        d="M12 3.5 18.75 6.2v5.45c0 4.35-2.85 7.75-6.75 8.85-3.9-1.1-6.75-4.5-6.75-8.85V6.2L12 3.5Z"
        fill="currentColor"
        fillOpacity="0.16"
      />
      <path d="m9.25 12 1.9 1.9 3.6-3.75" />
    </svg>
  )
}

/** L1–L3 过滤规则组：三轨精密等化滑块 */
function FilterGroupSvg({ className }: SvgProps) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className={className} {...STROKE}>
      <path d="M4.5 7h5.25M14.25 7H19.5" />
      <circle cx="12" cy="7" r="2.25" fill="currentColor" fillOpacity="0.22" />
      <path d="M4.5 12h1.75M10.75 12h8.75" />
      <circle cx="8.5" cy="12" r="2.25" fill="currentColor" fillOpacity="0.22" />
      <path d="M4.5 17h8.75M17.75 17h1.75" />
      <circle cx="15.5" cy="17" r="2.25" fill="currentColor" fillOpacity="0.22" />
    </svg>
  )
}

export type ServiceIconCategory = 'downloader' | 'mediaserver' | 'storage' | 'notification' | 'filter'

function resolveSvg(category: ServiceIconCategory, typeKey: string): React.ComponentType<SvgProps> {
  const k = typeKey.toLowerCase()
  if (category === 'downloader') {
    if (k === 'qbittorrent') return QBittorrentSvg
    if (k === 'transmission') return TransmissionSvg
    return RTorrentSvg
  }
  if (category === 'mediaserver') {
    if (k === 'emby') return EmbySvg
    if (k === 'jellyfin') return JellyfinSvg
    if (k === 'plex') return PlexSvg
    return EmbySvg
  }
  if (category === 'storage') {
    if (k === 'u115') return Cloud115Svg
    if (k === 'u139') return Cloud139Svg
    if (k === 'local' || k === 'smb' || k === 'rclone') return LocalStorageSvg
    return GenericCloudSvg
  }
  if (category === 'notification') {
    if (k === 'telegram') return TelegramSvg
    if (k === 'wechat') return WechatSvg
    if (k === 'webhook') return WebhookSvg
    return NotificationBellSvg
  }
  return k === 'pre' ? FilterPreGateSvg : FilterGroupSvg
}

/**
 * 统一服务矢量图标徽章（与 SettingSectionCard 标题图标和 Quiet Workbench 暗/亮双主题严格同源）。
 */
export function ServiceSvgBadge({
  category,
  typeKey,
  toneClass,
  label,
  className,
}: {
  category: ServiceIconCategory
  typeKey: string
  toneClass: string
  label?: string
  className?: string
}) {
  const Icon = resolveSvg(category, typeKey)
  return (
    <div
      role={label ? 'img' : undefined}
      aria-label={label}
      className={cn(
        'h-[38px] w-[38px] rounded-[10px] shrink-0 flex items-center justify-center ring-1 ring-inset ring-current/12 transition-colors',
        toneClass,
        className,
      )}
    >
      <Icon className="h-[20px] w-[20px]" />
    </div>
  )
}
