export const DISCOVER_CARD_DISPLAY_MODE_KEY = 'mp-neo-discover-card-display-mode'

export type DiscoverCardDisplayMode = 'poster' | 'title'

export function parseDiscoverCardDisplayMode(raw: unknown): DiscoverCardDisplayMode {
  return raw === 'title' ? 'title' : 'poster'
}

export function readDiscoverCardDisplayMode(): DiscoverCardDisplayMode {
  if (typeof window === 'undefined') return 'poster'
  try {
    const storage = window.localStorage
    if (!storage || typeof storage.getItem !== 'function') return 'poster'
    return parseDiscoverCardDisplayMode(storage.getItem(DISCOVER_CARD_DISPLAY_MODE_KEY))
  } catch {
    // 隐私模式或存储受限时安全回退默认「纯海报」
    return 'poster'
  }
}

export function writeDiscoverCardDisplayMode(mode: DiscoverCardDisplayMode): void {
  if (typeof window === 'undefined') return
  try {
    const storage = window.localStorage
    if (storage && typeof storage.setItem === 'function') {
      storage.setItem(DISCOVER_CARD_DISPLAY_MODE_KEY, parseDiscoverCardDisplayMode(mode))
    }
  } catch {
    // 忽略隐私模式或配额受限异常
  }
}

export function clearDiscoverCardDisplayMode(): void {
  if (typeof window === 'undefined') return
  try {
    const storage = window.localStorage
    if (storage && typeof storage.removeItem === 'function') {
      storage.removeItem(DISCOVER_CARD_DISPLAY_MODE_KEY)
    }
  } catch {
    // 忽略存储受限异常
  }
}
