import React, { useId } from 'react'
import { cn } from '@/design-system'

/**
 * Quiet Workbench 高定矢量 SVG 服务图标套件：
 * - 严格对称几何轮廓 + 细腻多阶渐变（使用 useId 防止同页多实例 ID 冲突）；
 * - 统一 38×38 圆角微玻璃底座，自动适配暗色炭黑与亮色素纸双主题。
 */

interface SvgProps {
  uid: string
  className?: string
}

/** qBittorrent：双层海蓝渐变流体圆环 + 精致几何双弧与下行箭 */
function QBittorrentSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-qb-1`
  const g2 = `${uid}-qb-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="4" x2="27" y2="28" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#67C3FF" />
          <stop offset="100%" stopColor="#2563EB" />
        </linearGradient>
        <linearGradient id={g2} x1="16" y1="8" x2="16" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FFFFFF" />
          <stop offset="100%" stopColor="#DBEAFE" />
        </linearGradient>
      </defs>
      <circle cx="16" cy="16" r="11.5" fill={`url(#${g1})`} />
      <circle cx="16" cy="16" r="11.5" stroke="#FFFFFF" strokeOpacity="0.22" strokeWidth="1" />
      {/* 标准 qb 几何流体字标（左 q 竖向下，右 b 竖向上，视觉平衡居中） */}
      <circle cx="11.8" cy="15.8" r="2.85" stroke={`url(#${g2})`} strokeWidth="2.1" />
      <path d="M14.65 13v8.4" stroke={`url(#${g2})`} strokeWidth="2.1" strokeLinecap="round" />
      <circle cx="20.2" cy="16.2" r="2.85" stroke={`url(#${g2})`} strokeWidth="2.1" />
      <path d="M17.35 10.6v8.4" stroke={`url(#${g2})`} strokeWidth="2.1" strokeLinecap="round" />
    </svg>
  )
}

/** Transmission：经典极简工业设计绯红传输手柄 */
function TransmissionSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-tr-1`
  const g2 = `${uid}-tr-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="6" y1="5" x2="26" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FB7185" />
          <stop offset="100%" stopColor="#E11D48" />
        </linearGradient>
        <linearGradient id={g2} x1="16" y1="13" x2="16" y2="26" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#F8FAFC" />
          <stop offset="100%" stopColor="#CBD5E1" />
        </linearGradient>
      </defs>
      {/* 底座托盘 */}
      <path
        d="M8.8 14.5h14.4c1 0 1.85.72 2.02 1.7l1.28 7.4A2.05 2.05 0 0 1 24.48 26H7.52a2.05 2.05 0 0 1-2.02-2.4l1.28-7.4c.17-.98 1.02-1.7 2.02-1.7Z"
        fill={`url(#${g2})`}
        fillOpacity="0.92"
      />
      {/* 顶部红色横向手柄 */}
      <rect x="8.5" y="6" width="15" height="4.4" rx="2.2" fill={`url(#${g1})`} />
      {/* 居中金属柱与双向指针 */}
      <rect x="14.2" y="9.8" width="3.6" height="9.2" rx="1.2" fill={`url(#${g1})`} />
      <path d="M12.2 18.2 16 22.3l3.8-4.1h-7.6Z" fill={`url(#${g1})`} />
    </svg>
  )
}

/** rTorrent / 通用下载器：暖橙极速下载棱盾 */
function RTorrentSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-rt-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="5" x2="27" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FDBA74" />
          <stop offset="100%" stopColor="#EA580C" />
        </linearGradient>
      </defs>
      <rect x="5" y="5" width="22" height="22" rx="6.5" fill={`url(#${g1})`} />
      <path
        d="M11 12.2 15.2 16 11 19.8M17.2 19.8H22"
        stroke="#FFFFFF"
        strokeWidth="2.3"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  )
}

/** Emby：标志性旋转 45° 翡翠绿圆角菱形 + 纯白锐利播放三角 */
function EmbySvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-em-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="6" y1="5" x2="26" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#4ADE80" />
          <stop offset="55%" stopColor="#22C55E" />
          <stop offset="100%" stopColor="#15803D" />
        </linearGradient>
      </defs>
      {/* 精准圆角正菱形 */}
      <rect
        x="16"
        y="3.6"
        width="17.5"
        height="17.5"
        rx="3.6"
        transform="rotate(45 16 3.6)"
        fill={`url(#${g1})`}
      />
      <path d="M13.25 11.45a.9.9 0 0 1 1.36-.77l6.9 4.55a.9.9 0 0 1 0 1.54l-6.9 4.55a.9.9 0 0 1-1.36-.77v-9.1Z" fill="#FFFFFF" />
    </svg>
  )
}

/** Jellyfin：标志性柔滑三层对称鸢尾紫水滴棱镜 */
function JellyfinSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-jf-1`
  const g2 = `${uid}-jf-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="6" y1="4" x2="26" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#C084FC" />
          <stop offset="55%" stopColor="#7C3AED" />
          <stop offset="100%" stopColor="#3B82F6" />
        </linearGradient>
        <linearGradient id={g2} x1="16" y1="12" x2="16" y2="22" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FFFFFF" />
          <stop offset="100%" stopColor="#E9D5FF" />
        </linearGradient>
      </defs>
      <path
        d="M16 4.4c3.3 0 11.2 14.3 9.7 17.9-1.5 3.6-17.9 3.6-19.4 0C4.8 18.7 12.7 4.4 16 4.4Z"
        fill={`url(#${g1})`}
      />
      <path
        d="M16 10.6c1.9 0 6.2 7.8 5.4 9.7-.8 1.9-10 1.9-10.8 0-.8-1.9 3.5-9.7 5.4-9.7Z"
        fill="#181A20"
        fillOpacity="0.45"
      />
      <path
        d="M16 14.2c.9 0 2.9 3.6 2.5 4.5-.4.9-4.6.9-5 0-.4-.9 1.6-4.5 2.5-4.5Z"
        fill={`url(#${g2})`}
      />
    </svg>
  )
}

/** Plex：标志性立体双折面琥珀金影院折角 > */
function PlexSvg({ uid, className }: SvgProps) {
  const gTop = `${uid}-px-top`
  const gBot = `${uid}-px-bot`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={gTop} x1="10" y1="5" x2="23" y2="16" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FDE047" />
          <stop offset="100%" stopColor="#F59E0B" />
        </linearGradient>
        <linearGradient id={gBot} x1="23" y1="16" x2="10" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#F59E0B" />
          <stop offset="100%" stopColor="#B45309" />
        </linearGradient>
      </defs>
      {/* 上半高亮折面 */}
      <path d="M9.8 5.4h6.3L23.4 16h-6.3L9.8 5.4Z" fill={`url(#${gTop})`} />
      {/* 下半暖琥珀折面 */}
      <path d="M17.1 16h6.3l-7.3 10.6H9.8L17.1 16Z" fill={`url(#${gBot})`} />
    </svg>
  )
}

/** 本地存储 / NAS：精密金属灰双盘位机身 + 翡翠绿运行灯 */
function LocalStorageSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-ls-1`
  const g2 = `${uid}-ls-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="6" x2="27" y2="15" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#CBD5E1" />
          <stop offset="100%" stopColor="#64748B" />
        </linearGradient>
        <linearGradient id={g2} x1="5" y1="17" x2="27" y2="26" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#94A3B8" />
          <stop offset="100%" stopColor="#475569" />
        </linearGradient>
      </defs>
      <rect x="5" y="6.5" width="22" height="8.2" rx="2.6" fill={`url(#${g1})`} />
      <rect x="5" y="17.3" width="22" height="8.2" rx="2.6" fill={`url(#${g2})`} />
      <rect x="8.5" y="9.8" width="7" height="1.6" rx="0.8" fill="#FFFFFF" fillOpacity="0.82" />
      <rect x="8.5" y="20.6" width="7" height="1.6" rx="0.8" fill="#FFFFFF" fillOpacity="0.65" />
      <circle cx="22.8" cy="10.6" r="1.45" fill="#34D399" />
      <circle cx="22.8" cy="21.4" r="1.45" fill="#38BDF8" />
    </svg>
  )
}

/** 115 网盘：晴空钴蓝渐变云朵 + 极速直链闪电 */
function Cloud115Svg({ uid, className }: SvgProps) {
  const g1 = `${uid}-c115-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="7" x2="27" y2="25" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#60C5FF" />
          <stop offset="100%" stopColor="#2563EB" />
        </linearGradient>
      </defs>
      <path
        d="M8.8 24.8h14.6a5.7 5.7 0 0 0 .9-11.33A7.9 7.9 0 0 0 9.1 11.3 6.1 6.1 0 0 0 8.8 24.8Z"
        fill={`url(#${g1})`}
      />
      <path d="M17.4 11.8 12.4 18.2h3.7l-.9 4.8 5.4-6.8h-3.7l.5-4.4Z" fill="#FFFFFF" />
    </svg>
  )
}

/** 中国移动云盘 (139)：青碧渐变双层云 + 柔和同步流线 */
function Cloud139Svg({ uid, className }: SvgProps) {
  const g1 = `${uid}-c139-1`
  const g2 = `${uid}-c139-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="8" x2="27" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#22D3EE" />
          <stop offset="100%" stopColor="#0284C7" />
        </linearGradient>
        <linearGradient id={g2} x1="10" y1="15" x2="23" y2="22" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#A5F3FC" />
          <stop offset="100%" stopColor="#FFFFFF" />
        </linearGradient>
      </defs>
      <path
        d="M8.8 24.8h14.6a5.7 5.7 0 0 0 .9-11.33A7.9 7.9 0 0 0 9.1 11.3 6.1 6.1 0 0 0 8.8 24.8Z"
        fill={`url(#${g1})`}
      />
      <path
        d="M11.1 18.9c1.4-1.5 3.3-1.5 4.9 0s3.5 1.5 4.9 0"
        stroke={`url(#${g2})`}
        strokeWidth="2.25"
        strokeLinecap="round"
      />
    </svg>
  )
}

/** 通用云存储 / Alist / OpenList / 阿里云盘：靛蓝流光云 */
function GenericCloudSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-gc-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="5" y1="8" x2="27" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#818CF8" />
          <stop offset="100%" stopColor="#4F46E5" />
        </linearGradient>
      </defs>
      <path
        d="M8.8 24.8h14.6a5.7 5.7 0 0 0 .9-11.33A7.9 7.9 0 0 0 9.1 11.3 6.1 6.1 0 0 0 8.8 24.8Z"
        fill={`url(#${g1})`}
      />
      <path
        d="M16 13.6v6.2m0-6.2-2.7 2.7M16 13.6l2.7 2.7"
        stroke="#FFFFFF"
        strokeWidth="2.2"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  )
}

/** Telegram：经典天蓝渐变圆徽 + 立体双折面纸飞机 */
function TelegramSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-tg-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="6" y1="5" x2="26" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#38BDF8" />
          <stop offset="100%" stopColor="#0284C7" />
        </linearGradient>
      </defs>
      <circle cx="16" cy="16" r="11.5" fill={`url(#${g1})`} />
      <path
        d="M22.2 10.6c.22-.9-.32-1.3-.98-1.05l-12.1 4.65c-.82.33-.81.8-.15 1l3.1.97 7.18-4.53c.34-.2.65-.09.4.13l-5.82 5.25-.22 3.12c.32 0 .46-.14.64-.32l1.53-1.48 3.18 2.35c.59.32 1.01.16 1.15-.54l2.09-9.55Z"
        fill="#FFFFFF"
      />
      <path d="M13.83 17.02 13.61 20.14c.32 0 .46-.14.64-.32l1.53-1.48-1.95-1.32Z" fill="#BAE6FD" />
    </svg>
  )
}

/** 企业微信：双层翠绿圆角气泡 */
function WechatSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-wc-1`
  const g2 = `${uid}-wc-2`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="4" y1="6" x2="20" y2="21" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#4ADE80" />
          <stop offset="100%" stopColor="#16A34A" />
        </linearGradient>
        <linearGradient id={g2} x1="12" y1="12" x2="28" y2="26" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#A7F3D0" />
          <stop offset="100%" stopColor="#10B981" />
        </linearGradient>
      </defs>
      <path
        d="M13.2 6.8c-4.55 0-8.2 3.1-8.2 6.9 0 2.02 1.02 3.84 2.66 5.1l-.76 2.9 3.1-1.35c1.02.3 2.08.45 3.2.45 4.55 0 8.2-3.1 8.2-6.9s-3.65-7.1-8.2-7.1Z"
        fill={`url(#${g1})`}
      />
      <path
        d="M19.8 12.6c-3.95 0-7.2 2.65-7.2 5.95s3.25 5.95 7.2 5.95c.95 0 1.85-.14 2.68-.4l2.62 1.15-.64-2.45c1.48-1.08 2.54-2.58 2.54-4.25 0-3.3-3.25-5.95-7.2-5.95Z"
        fill={`url(#${g2})`}
      />
      <circle cx="17.5" cy="18.5" r="1.05" fill="#065F46" />
      <circle cx="22.1" cy="18.5" r="1.05" fill="#065F46" />
    </svg>
  )
}

/** Webhook：琥珀金三向互联节点 */
function WebhookSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-wh-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="6" y1="5" x2="26" y2="26" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FCD34D" />
          <stop offset="100%" stopColor="#D97706" />
        </linearGradient>
      </defs>
      <path
        d="M14.2 12.4 10.6 19.6M17.8 12.4l3.6 7.2M12.6 22h6.8"
        stroke={`url(#${g1})`}
        strokeWidth="2.4"
        strokeLinecap="round"
      />
      <circle cx="16" cy="9.5" r="3.4" fill={`url(#${g1})`} />
      <circle cx="9.2" cy="22" r="3.4" fill={`url(#${g1})`} />
      <circle cx="22.8" cy="22" r="3.4" fill={`url(#${g1})`} />
      <circle cx="16" cy="9.5" r="1.2" fill="#FFFFFF" />
      <circle cx="9.2" cy="22" r="1.2" fill="#FFFFFF" />
      <circle cx="22.8" cy="22" r="1.2" fill="#FFFFFF" />
    </svg>
  )
}

/** App 推送 / 通用通知：鸢尾紫渐变铃铛 */
function NotificationBellSvg({ uid, className }: SvgProps) {
  const g1 = `${uid}-nb-1`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={g1} x1="8" y1="6" x2="24" y2="26" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#A78BFA" />
          <stop offset="100%" stopColor="#6C5AE0" />
        </linearGradient>
      </defs>
      <path
        d="M16 6.2a6.4 6.4 0 0 0-6.4 6.4v4.1L7.5 19.6c-.45.65.01 1.55.8 1.55h15.4c.79 0 1.25-.9.8-1.55l-2.1-2.9v-4.1A6.4 6.4 0 0 0 16 6.2Z"
        fill={`url(#${g1})`}
      />
      <path d="M13.2 22.8a2.8 2.8 0 0 0 5.6 0h-5.6Z" fill={`url(#${g1})`} fillOpacity="0.85" />
    </svg>
  )
}

/** 全局前置门禁：双切面暖金琥珀护盾 + 纯白对勾 */
function FilterPreGateSvg({ uid, className }: SvgProps) {
  const gLeft = `${uid}-fp-l`
  const gRight = `${uid}-fp-r`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={gLeft} x1="6" y1="5" x2="16" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FDE047" />
          <stop offset="100%" stopColor="#F59E0B" />
        </linearGradient>
        <linearGradient id={gRight} x1="16" y1="5" x2="26" y2="27" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#F59E0B" />
          <stop offset="100%" stopColor="#B45309" />
        </linearGradient>
      </defs>
      <path d="M16 4.5 6.8 8.2v7.1c0 5.65 3.8 10.1 9.2 11.7V4.5Z" fill={`url(#${gLeft})`} />
      <path d="M16 4.5v22.5c5.4-1.6 9.2-6.05 9.2-11.7V8.2L16 4.5Z" fill={`url(#${gRight})`} />
      <path
        d="m11.8 16.1 2.85 2.85 5.65-5.8"
        stroke="#FFFFFF"
        strokeWidth="2.4"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  )
}

/** L1–L3 过滤规则组：三轨鸢尾紫精密调音滑块 */
function FilterGroupSvg({ uid, className }: SvgProps) {
  const gTrack = `${uid}-fg-t`
  const gKnob = `${uid}-fg-k`
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" className={className}>
      <defs>
        <linearGradient id={gTrack} x1="6" y1="8" x2="26" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#A78BFA" />
          <stop offset="100%" stopColor="#6C5AE0" />
        </linearGradient>
        <linearGradient id={gKnob} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stopColor="#FFFFFF" />
          <stop offset="100%" stopColor="#DDD6FE" />
        </linearGradient>
      </defs>
      {/* 轨道底 */}
      <rect x="5.5" y="8.4" width="21" height="2.4" rx="1.2" fill={`url(#${gTrack})`} fillOpacity="0.32" />
      <rect x="5.5" y="14.8" width="21" height="2.4" rx="1.2" fill={`url(#${gTrack})`} fillOpacity="0.32" />
      <rect x="5.5" y="21.2" width="21" height="2.4" rx="1.2" fill={`url(#${gTrack})`} fillOpacity="0.32" />
      {/* 激活段 */}
      <rect x="5.5" y="8.4" width="13.5" height="2.4" rx="1.2" fill={`url(#${gTrack})`} />
      <rect x="5.5" y="14.8" width="7.2" height="2.4" rx="1.2" fill={`url(#${gTrack})`} />
      <rect x="5.5" y="21.2" width="16.2" height="2.4" rx="1.2" fill={`url(#${gTrack})`} />
      {/* 高亮圆钮 */}
      <circle cx="19" cy="9.6" r="2.75" fill={`url(#${gKnob})`} stroke="#6C5AE0" strokeWidth="1.5" />
      <circle cx="12.7" cy="16" r="2.75" fill={`url(#${gKnob})`} stroke="#6C5AE0" strokeWidth="1.5" />
      <circle cx="21.7" cy="22.4" r="2.75" fill={`url(#${gKnob})`} stroke="#6C5AE0" strokeWidth="1.5" />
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
 * 统一服务矢量图标徽章（精密微渐变圆角玻璃底座 + 品牌多阶渐变矢量标，自动适配暗色炭黑与亮色素纸双主题）。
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
  const uid = useId().replace(/:/g, '')
  const Icon = resolveSvg(category, typeKey)
  return (
    <div
      role={label ? 'img' : undefined}
      aria-label={label}
      className={cn(
        'h-[38px] w-[38px] rounded-[10px] shrink-0 flex items-center justify-center border border-[var(--border-hairline)] bg-[var(--bg-elevated)] shadow-[inset_0_1px_0_rgba(255,255,255,0.06)] transition-colors',
        toneClass,
        'bg-[color-mix(in_srgb,var(--bg-elevated)_84%,currentColor_16%)]',
        className,
      )}
    >
      <Icon uid={uid} className="h-[24px] w-[24px] drop-shadow-[0_1px_2px_rgba(0,0,0,0.18)]" />
    </div>
  )
}
