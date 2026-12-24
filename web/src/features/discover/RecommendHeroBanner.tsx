import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { Check, ChevronLeft, ChevronRight, Heart, Play, Sparkles, Star } from 'lucide-react'
import { cn } from '@/design-system'
import { resolveMediaImageUrl } from '@/lib/mediaImage'
import type { ExtendedMediaItem } from './MediaCard'

export interface RecommendHeroSlide {
  id: string
  title: string
  year?: string
  rating?: number
  mediaType: string
  shelfTitle: string
  overview?: string
  backdropPath?: string
  posterPath?: string
  href: string
  media: ExtendedMediaItem
  subscribed: boolean
}

interface RecommendHeroBannerProps {
  slides: RecommendHeroSlide[]
  onSubscribe: (media: ExtendedMediaItem, fallbackType?: string) => void
}

const AUTOPLAY_MS = 7000

function sanitizeOverview(raw?: string): string {
  if (!raw) return ''
  return raw
    .replace(/<[^>]+>/g, ' ')
    .replace(/&nbsp;/gi, ' ')
    .replace(/&amp;/gi, '&')
    .replace(/&quot;/gi, '"')
    .replace(/&#39;|&apos;/gi, "'")
    .replace(/\s+/g, ' ')
    .trim()
}

/**
 * 推荐页影院级横版宽银幕精选轮播：
 * - 优先使用 w1280 高清横版剧照铺满大舞台；无横版剧照时以柔焦氛围底图 + 右侧 2:3 海报立绘优雅降级。
 * - 纯 GPU 合成（opacity + transform）交叉淡入淡出，并提前预解码相邻帧消除闪白与掉帧。
 * - 左右切换按钮与页码绝对锚定在右上角固定坐标，不受片名长短影响，连点绝不移位，也不遮挡海报或底部内容。
 */
export function RecommendHeroBanner({ slides, onSubscribe }: RecommendHeroBannerProps) {
  const slideSignature = useMemo(() => slides.map(s => s.id).join('|'), [slides])
  const [state, setState] = useState<{ sig: string; active: number; prev: number }>({
    sig: slideSignature,
    active: 0,
    prev: -1,
  })
  const [paused, setPaused] = useState(false)
  const [imgStage, setImgStage] = useState<Record<string, 'backdrop' | 'poster' | 'failed'>>({})
  const [prefersReducedMotion, setPrefersReducedMotion] = useState(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false
    return window.matchMedia('(prefers-reduced-motion: reduce)').matches
  })
  const touchStartX = useRef<number | null>(null)
  const preloadedUrlsRef = useRef<Set<string>>(new Set())

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
    setPrefersReducedMotion(mq.matches)
    const onChange = (ev: MediaQueryListEvent) => setPrefersReducedMotion(ev.matches)
    mq.addEventListener?.('change', onChange)
    return () => mq.removeEventListener?.('change', onChange)
  }, [])

  const effective = state.sig === slideSignature ? state : { sig: slideSignature, active: 0, prev: -1 }
  const count = slides.length
  const activeIdx = count > 0 ? effective.active % count : 0
  const nextIdx = count > 1 ? (activeIdx + 1) % count : activeIdx
  const prevNeighborIdx = count > 1 ? (activeIdx - 1 + count) % count : activeIdx
  const exitingIdx =
    count > 1 && effective.prev >= 0 && effective.prev < count && effective.prev !== activeIdx
      ? effective.prev
      : -1

  const goTo = useCallback(
    (target: number | ((current: number) => number)) => {
      setState(st => {
        if (count === 0) return { sig: slideSignature, active: 0, prev: -1 }
        const base = st.sig === slideSignature ? st : { sig: slideSignature, active: 0, prev: -1 }
        const cur = base.active % count
        const nextRaw = typeof target === 'function' ? target(cur) : target
        const next = ((nextRaw % count) + count) % count
        if (next === cur && st.sig === slideSignature) return st
        return { sig: slideSignature, active: next, prev: cur }
      })
    },
    [count, slideSignature],
  )

  // 自动轮播（hover / focus / prefers-reduced-motion 自动暂停）
  useEffect(() => {
    if (paused || prefersReducedMotion || count < 2) return
    const timer = window.setInterval(() => {
      goTo(cur => cur + 1)
    }, AUTOPLAY_MS)
    return () => window.clearInterval(timer)
  }, [paused, prefersReducedMotion, count, goTo])

  const resolveSlideArt = useCallback(
    (slide: RecommendHeroSlide): { url: string; isPosterFallback: boolean } => {
      const backdrop = slide.backdropPath?.trim() || ''
      const poster = slide.posterPath?.trim() || ''
      const stage = imgStage[slide.id] || (backdrop ? 'backdrop' : 'poster')
      if (stage === 'failed') return { url: '', isPosterFallback: false }
      if (stage === 'backdrop' && backdrop) {
        return { url: resolveMediaImageUrl(backdrop, 'w1280') || '', isPosterFallback: false }
      }
      if (poster) {
        return { url: resolveMediaImageUrl(poster, 'w780') || '', isPosterFallback: true }
      }
      return { url: '', isPosterFallback: false }
    },
    [imgStage],
  )

  const handleImgError = useCallback((slide: RecommendHeroSlide) => {
    const backdrop = slide.backdropPath?.trim() || ''
    const poster = slide.posterPath?.trim() || ''
    setImgStage(prev => {
      const cur = prev[slide.id] || (backdrop ? 'backdrop' : 'poster')
      if (cur === 'failed') return prev
      if (cur === 'backdrop' && poster) return { ...prev, [slide.id]: 'poster' }
      return { ...prev, [slide.id]: 'failed' }
    })
  }, [])

  // 提前预加载并 decode 相邻帧剧照，确保连点切换 0ms 出图不闪白
  useEffect(() => {
    if (typeof window === 'undefined' || count === 0) return
    const indices = new Set<number>([activeIdx, nextIdx, prevNeighborIdx])
    if (count > 2) indices.add((activeIdx + 2) % count)
    for (const idx of indices) {
      const slide = slides[idx]
      if (!slide) continue
      const { url } = resolveSlideArt(slide)
      if (!url || preloadedUrlsRef.current.has(url)) continue
      preloadedUrlsRef.current.add(url)
      const img = new window.Image()
      img.decoding = 'async'
      img.src = url
      void img.decode?.().catch(() => {})
    }
  }, [activeIdx, nextIdx, prevNeighborIdx, count, slides, resolveSlideArt])

  if (count === 0) return null

  const active = slides[activeIdx]
  const overview = sanitizeOverview(active.overview)
  const counterText = `${String(activeIdx + 1).padStart(2, '0')} / ${String(count).padStart(2, '0')}`

  return (
    <section
      aria-roledescription="carousel"
      aria-label="精选推荐横版画廊"
      tabIndex={0}
      onMouseEnter={() => setPaused(true)}
      onMouseLeave={() => setPaused(false)}
      onFocus={() => setPaused(true)}
      onBlur={e => {
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setPaused(false)
      }}
      onKeyDown={e => {
        if (count < 2) return
        if (e.key === 'ArrowLeft') {
          e.preventDefault()
          goTo(cur => cur - 1)
        } else if (e.key === 'ArrowRight') {
          e.preventDefault()
          goTo(cur => cur + 1)
        }
      }}
      onTouchStart={e => {
        touchStartX.current = e.changedTouches[0]?.clientX ?? null
      }}
      onTouchEnd={e => {
        if (touchStartX.current === null || count < 2) return
        const dx = (e.changedTouches[0]?.clientX ?? touchStartX.current) - touchStartX.current
        touchStartX.current = null
        if (Math.abs(dx) < 40) return
        goTo(cur => (dx > 0 ? cur - 1 : cur + 1))
      }}
      className="group/rec-hero relative w-full h-[296px] sm:h-[360px] lg:h-[412px] rounded-[16px] overflow-hidden bg-[#0e1015] border border-white/10 shadow-[0_18px_48px_-24px_rgba(0,0,0,0.75)] isolate select-none focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-2"
    >
      <style href="mp-recommend-hero" precedence="default">
        {`@layer properties, theme, base, aui, components, utilities;\n@layer components {\n${heroCss}\n}`}
      </style>

      {/* 背景剧照层：保留激活帧与相邻预热帧常驻 DOM，纯 GPU opacity + scale 交叉过渡 */}
      {slides.map((slide, idx) => {
        const shouldMount =
          idx === activeIdx || idx === exitingIdx || idx === nextIdx || idx === prevNeighborIdx
        if (!shouldMount) return null
        const isCurrent = idx === activeIdx
        const { url, isPosterFallback } = resolveSlideArt(slide)

        return (
          <div
            key={slide.id}
            aria-hidden={!isCurrent}
            className={cn(
              'mp-rec-hero__layer pointer-events-none absolute inset-0',
              isCurrent ? 'mp-rec-hero__layer--active z-[1]' : 'mp-rec-hero__layer--idle z-[0]',
            )}
          >
            {url ? (
              isPosterFallback ? (
                /* 仅竖版海报时：底层铺满柔焦提色氛围底图，清晰 2:3 立绘层位于暗角遮罩之上（z-[3]）保持通透 */
                <img
                  src={url}
                  alt=""
                  decoding="async"
                  onError={() => handleImgError(slide)}
                  className="absolute inset-0 h-full w-full object-cover scale-125 blur-2xl opacity-70 brightness-[0.72] saturate-125"
                />
              ) : (
                <img
                  src={url}
                  alt={slide.title}
                  decoding="async"
                  fetchPriority={isCurrent ? 'high' : 'low'}
                  onError={() => handleImgError(slide)}
                  className="mp-rec-hero__backdrop h-full w-full object-cover object-[center_22%]"
                />
              )
            ) : (
              <div className="h-full w-full bg-gradient-to-br from-[#1b1f2e] via-[#12151f] to-[#0b0d13]" />
            )}
          </div>
        )
      })}

      {/* 影院级双层渐变暗角遮罩：左侧字幕暗区 + 底部承托暗角，右侧保留通透剧照视野 */}
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 z-[2] bg-gradient-to-r from-[#0b0d13]/92 via-[#0b0d13]/52 to-transparent"
      />
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 z-[2] bg-gradient-to-t from-[#0b0d13]/92 via-[#0b0d13]/22 to-transparent"
      />

      {/* 竖版海报高清立绘层（z-[3]，位于暗角遮罩之上、顶栏切换控台之下）：完整通透展示，零遮挡、无压暗 */}
      {slides.map((slide, idx) => {
        const shouldMount =
          idx === activeIdx || idx === exitingIdx || idx === nextIdx || idx === prevNeighborIdx
        if (!shouldMount) return null
        const { url, isPosterFallback } = resolveSlideArt(slide)
        if (!url || !isPosterFallback) return null
        const isCurrent = idx === activeIdx

        return (
          <div
            key={`poster-${slide.id}`}
            aria-hidden={!isCurrent}
            className={cn(
              'mp-rec-hero__layer pointer-events-none hidden sm:flex absolute right-7 lg:right-12 top-[74px] bottom-7 items-center justify-end',
              isCurrent ? 'mp-rec-hero__layer--active z-[3]' : 'mp-rec-hero__layer--idle z-[2]',
            )}
          >
            <div className="relative h-full aspect-[2/3] rounded-[12px] overflow-hidden bg-black/30 shadow-[0_24px_56px_rgba(0,0,0,0.72)] ring-1 ring-white/20">
              <img
                src={url}
                alt={slide.title}
                decoding="async"
                onError={() => handleImgError(slide)}
                className="h-full w-full object-cover object-center"
              />
            </div>
          </div>
        )
      })}

      {/* 顶部对称栏：左侧来源角标 + 右侧绝对固定坐标切换控制台（永不遮挡右侧海报与底部内容） */}
      <div className="absolute top-4 inset-x-5 sm:top-5 sm:inset-x-7 z-[4] flex items-center justify-between gap-3 pointer-events-none">
        <span className="inline-flex items-center gap-1.5 h-8 px-3 rounded-full bg-black/45 backdrop-blur-md border border-white/12 text-[12px] font-medium text-white/92 min-w-0 max-w-[60%]">
          <Sparkles className="h-3.5 w-3.5 text-[var(--accent-text)] shrink-0" />
          <span className="shrink-0">精选推荐</span>
          <span className="text-white/35 shrink-0">·</span>
          <span className="text-white/75 truncate">{active.shelfTitle}</span>
        </span>

        {count > 1 && (
          <div className="pointer-events-auto inline-flex items-center gap-1 p-1 rounded-full bg-black/48 backdrop-blur-md border border-white/14 shrink-0">
            <button
              type="button"
              aria-label="上一张精选"
              onClick={() => goTo(cur => cur - 1)}
              className="h-7 w-7 rounded-full inline-flex items-center justify-center text-white/90 hover:text-white hover:bg-white/15 active:scale-92 cursor-pointer transition-[background-color,transform] duration-150 focus-visible:outline-2 focus-visible:outline-white"
            >
              <ChevronLeft className="h-4 w-4" />
            </button>
            <span className="w-[50px] text-center text-[12px] font-medium tabular-nums text-white/85">
              {counterText}
            </span>
            <button
              type="button"
              aria-label="下一张精选"
              onClick={() => goTo(cur => cur + 1)}
              className="h-7 w-7 rounded-full inline-flex items-center justify-center text-white/90 hover:text-white hover:bg-white/15 active:scale-92 cursor-pointer transition-[background-color,transform] duration-150 focus-visible:outline-2 focus-visible:outline-white"
            >
              <ChevronRight className="h-4 w-4" />
            </button>
          </div>
        )}
      </div>

      {/* 左下角主角信息与主次操作区（右侧留足竖版立绘安全距离，绝不碰撞） */}
      <div className="absolute left-5 sm:left-7 right-5 sm:right-[230px] lg:right-[300px] bottom-6 sm:bottom-7 z-[4] flex flex-col justify-end">
        <div key={active.id} className="mp-rec-hero__copy space-y-3">
          {/* 类型 / 年份 / 评分 */}
          <div className="flex flex-wrap items-center gap-2 text-[12px] font-medium text-white/80">
            <span className="inline-flex items-center h-[22px] px-2 rounded-md bg-white/12 backdrop-blur-sm border border-white/10 text-white/95">
              {active.mediaType}
            </span>
            {active.year && <span className="tabular-nums text-white/80">{active.year}</span>}
            {typeof active.rating === 'number' && active.rating > 0 && (
              <span className="inline-flex items-center gap-1 tabular-nums text-[#fbbf24] font-semibold">
                <Star className="h-3.5 w-3.5 fill-current" />
                {active.rating.toFixed(1)}
              </span>
            )}
          </div>

          {/* 主角片名：单行优雅截断，绝不撑变形或挤动切换按钮 */}
          <h2
            title={active.title}
            className="text-[24px] sm:text-[28px] lg:text-[34px] font-bold tracking-[-0.025em] leading-[1.18] text-white drop-shadow-[0_2px_12px_rgba(0,0,0,0.55)] line-clamp-1"
          >
            {active.title}
          </h2>

          {/* 剧情简介 */}
          {overview && (
            <p className="text-[13px] sm:text-[14px] leading-[1.55] text-white/75 line-clamp-2 max-w-[540px]">
              {overview}
            </p>
          )}
        </div>

        {/* 主次行动按钮 + 轻量化胶囊切帧圆点（单行齐平，永不遮挡右侧海报或剧照主体） */}
        <div className="mt-4 flex flex-wrap items-center gap-3">
          <Link
            to={active.href}
            className="h-9 sm:h-10 px-4 sm:px-5 rounded-full bg-white text-[#111318] hover:bg-white/90 active:scale-[0.98] text-[13px] font-semibold inline-flex items-center gap-1.5 shadow-[0_8px_24px_-8px_rgba(0,0,0,0.6)] transition-[background-color,transform] duration-150 focus-visible:outline-2 focus-visible:outline-white focus-visible:outline-offset-2"
          >
            <Play className="h-3.5 w-3.5 fill-current" />
            <span>查看详情</span>
          </Link>
          <button
            type="button"
            onClick={() => onSubscribe(active.media, active.mediaType)}
            className={cn(
              'h-9 sm:h-10 px-4 rounded-full backdrop-blur-md border text-[13px] font-medium inline-flex items-center gap-1.5 cursor-pointer active:scale-[0.98] transition-[background-color,border-color,transform] duration-150 focus-visible:outline-2 focus-visible:outline-white focus-visible:outline-offset-2',
              active.subscribed
                ? 'bg-emerald-500/20 border-emerald-400/40 text-emerald-200 hover:bg-emerald-500/30'
                : 'bg-white/12 border-white/18 text-white hover:bg-white/20',
            )}
          >
            {active.subscribed ? (
              <>
                <Check className="h-3.5 w-3.5 stroke-[2.5]" />
                <span>已订阅</span>
              </>
            ) : (
              <>
                <Heart className="h-3.5 w-3.5" />
                <span>订阅</span>
              </>
            )}
          </button>

          {count > 1 && (
            <div className="ml-1 inline-flex items-center gap-1.5" role="tablist" aria-label="切换精选剧照">
              {slides.map((slide, idx) => {
                const isCurrent = idx === activeIdx
                return (
                  <button
                    key={slide.id}
                    type="button"
                    role="tab"
                    aria-selected={isCurrent}
                    aria-label={`切换到 ${slide.title}`}
                    title={slide.title}
                    onClick={() => goTo(idx)}
                    className="h-5 px-0.5 inline-flex items-center cursor-pointer focus-visible:outline-2 focus-visible:outline-white rounded-full"
                  >
                    <span
                      className={cn(
                        'block h-[5px] rounded-full transition-[width,background-color] duration-200',
                        isCurrent ? 'w-5 bg-white' : 'w-[5px] bg-white/35 hover:bg-white/65',
                      )}
                    />
                  </button>
                )
              })}
            </div>
          )}
        </div>
      </div>

      {/* 底部极细自动切换进度线（hover / focus 暂停） */}
      {count > 1 && !prefersReducedMotion && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-x-0 bottom-0 z-[4] h-[2px] bg-white/10 overflow-hidden"
        >
          <span
            key={`bar-${active.id}`}
            className="mp-rec-hero__bar block h-full w-full bg-white/75 origin-left"
            style={{ animationPlayState: paused ? 'paused' : 'running' }}
          />
        </div>
      )}
    </section>
  )
}

const heroCss = /* css */ `
.mp-rec-hero__layer {
  will-change: opacity, transform;
  transform: translate3d(0, 0, 0) scale(1.035);
  opacity: 0;
  transition:
    opacity 540ms cubic-bezier(0.22, 1, 0.36, 1),
    transform 820ms cubic-bezier(0.22, 1, 0.36, 1);
}
.mp-rec-hero__layer--active {
  opacity: 1;
  transform: translate3d(0, 0, 0) scale(1);
}
.mp-rec-hero__copy {
  animation: mp-rec-hero-copy-in 320ms cubic-bezier(0.22, 1, 0.36, 1) both;
}
.mp-rec-hero__bar {
  animation: mp-rec-hero-progress ${AUTOPLAY_MS}ms linear both;
}
@keyframes mp-rec-hero-copy-in {
  from {
    opacity: 0;
    transform: translate3d(0, 8px, 0);
  }
  to {
    opacity: 1;
    transform: translate3d(0, 0, 0);
  }
}
@keyframes mp-rec-hero-progress {
  from {
    transform: scaleX(0);
  }
  to {
    transform: scaleX(1);
  }
}
@media (prefers-reduced-motion: reduce) {
  .mp-rec-hero__layer {
    transition: none;
    transform: none;
  }
  .mp-rec-hero__copy,
  .mp-rec-hero__bar {
    animation: none;
  }
}
`
