import { AuiBadge, cn } from '@/design-system'
import bangumiLogo from '@/assets/logos/bangumi.png'
import doubanLogo from '@/assets/logos/douban.png'
import tmdbLogo from '@/assets/logos/tmdb.png'

export type NormalizedMediaSource =
  | 'tmdb'
  | 'douban'
  | 'bangumi'
  | 'anilist'
  | 'bilibili'
  | 'tencentvideo'
  | 'mangguo'

export function normalizeMediaSource(raw?: unknown): NormalizedMediaSource | null {
  const s = typeof raw === 'string' ? raw.trim().toLowerCase() : ''
  if (s === 'tmdb' || s === 'themoviedb') return 'tmdb'
  if (s === 'douban') return 'douban'
  if (s === 'bangumi') return 'bangumi'
  if (s === 'anilist') return 'anilist'
  if (s === 'bilibili') return 'bilibili'
  if (s === 'tencentvideo' || s === 'tencent') return 'tencentvideo'
  if (s === 'mangguo' || s === 'mgtv') return 'mangguo'
  return null
}

const SOURCE_META: Record<NormalizedMediaSource, { label: string; img?: string }> = {
  tmdb: {
    label: 'TheMovieDb',
    img: tmdbLogo,
  },
  douban: {
    label: '豆瓣',
    img: doubanLogo,
  },
  bangumi: {
    label: 'Bangumi',
    img: bangumiLogo,
  },
  anilist: {
    label: 'AniList',
  },
  bilibili: {
    label: '哔哩哔哩',
  },
  tencentvideo: {
    label: '腾讯视频',
  },
  mangguo: {
    label: '芒果TV',
  },
}

/**
 * 官方品牌数据源角标（统一哑光实底标签 + 官方 TMDB / 豆瓣 / Bangumi / AniList / 国内流媒体品牌标）
 */
export function MediaSourceBadge({
  source,
  lightSurface = false,
  className,
}: {
  source?: string
  lightSurface?: boolean
  className?: string
}) {
  const norm = normalizeMediaSource(source)
  if (!norm) return null
  const meta = SOURCE_META[norm]

  return (
    <AuiBadge
      tone="neutral"
      size="sm"
      title={meta.label}
      aria-label={meta.label}
      data-source={norm}
      className={cn(
        'pointer-events-none !inline-flex !items-center !justify-center !p-0 h-[20px] w-[20px] !rounded-[6px] border',
        lightSurface
          ? '!bg-[var(--bg-elevated)]/95 !border-[var(--border-hairline)]'
          : '!bg-[var(--media-pill-hover-bg)] !border-white/14',
        className,
      )}
    >
      {meta.img ? (
        <img
          src={meta.img}
          alt={meta.label}
          loading="lazy"
          decoding="async"
          className="h-[14px] w-[14px] rounded-[3px] object-contain"
          draggable={false}
        />
      ) : norm === 'bilibili' ? (
        <svg viewBox="0 0 24 24" className="h-[14px] w-[14px]" aria-hidden="true">
          <path
            d="M7.2 4.6a1 1 0 0 1 1.4 0L10.8 6.8h2.4l2.2-2.2a1 1 0 1 1 1.4 1.4l-.8.8H18a3 3 0 0 1 3 3v6.8a3 3 0 0 1-3 3H6a3 3 0 0 1-3-3V9.8a3 3 0 0 1 3-3h2l-.8-.8a1 1 0 0 1 0-1.4zM6 8.8a1 1 0 0 0-1 1v6.8a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1V9.8a1 1 0 0 0-1-1H6zm2.6 2.8a1.1 1.1 0 0 1 1.1 1.1v1.4a1.1 1.1 0 1 1-2.2 0v-1.4a1.1 1.1 0 0 1 1.1-1.1zm6.8 0a1.1 1.1 0 0 1 1.1 1.1v1.4a1.1 1.1 0 1 1-2.2 0v-1.4a1.1 1.1 0 0 1 1.1-1.1z"
            fill="#fb7299"
          />
        </svg>
      ) : norm === 'tencentvideo' ? (
        <svg viewBox="0 0 24 24" className="h-[14px] w-[14px]" aria-hidden="true">
          <path d="M5.5 4.2c0-1.1 1.2-1.8 2.2-1.2l11.8 7.3c.9.6.9 1.9 0 2.5L7.7 20.1c-1 .6-2.2-.1-2.2-1.2V4.2z" fill="#00a4ff" />
          <path d="M5.5 12l13.2-1.9c.7.5.7 1.6 0 2.1L7.7 19.5c-1 .6-2.2-.1-2.2-1.2V12z" fill="#ff7a00" opacity="0.92" />
          <path d="M8.5 8.2l6.4 3.8-6.4 3.8V8.2z" fill="#ffffff" />
        </svg>
      ) : norm === 'mangguo' ? (
        <svg viewBox="0 0 24 24" className="h-[14px] w-[14px]" aria-hidden="true">
          <path
            d="M15.8 4.2c-2.6-.4-5.4.8-7.4 3.2-2.4 2.8-3.3 6.8-2.2 10.1.4 1.3 1.5 2.3 2.9 2.4 3.2.3 6.7-1.5 8.8-4.5 2.1-3 2.6-6.9 1.1-9.5-.6-1-1.8-1.5-3.2-1.7z"
            fill="#ff6b00"
          />
          <path d="M12.2 8.8c1.5-.3 3 .5 3.3 1.9.3 1.5-.6 3.1-2.1 3.7-1.4.6-2.9 0-3.3-1.4-.4-1.5.6-3.9 2.1-4.2z" fill="#ffd23f" />
        </svg>
      ) : (
        <svg viewBox="0 0 24 24" className="h-[13.5px] w-[13.5px]" aria-hidden="true">
          <path
            d="M9.7 4.2L3.2 19.8h3.7l1.2-3.2h4.7l1.2 3.2h3.7L11.2 4.2H9.7zm-.6 9.5l1.4-3.9 1.4 3.9H9.1z"
            fill={lightSurface ? 'var(--fg-primary)' : '#ffffff'}
          />
          <path d="M15.4 5.4h3.2v11.5h3.2v2.9h-6.4V5.4z" fill="#02a9ff" />
        </svg>
      )}
    </AuiBadge>
  )
}
