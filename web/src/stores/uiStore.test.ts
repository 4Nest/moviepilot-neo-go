import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DEFAULT_DARK_ACCENT, applyThemeToDocument, syncSystemThemeListener, useUIStore, type ThemeMode } from './uiStore'

interface MockColorSchemeController {
  setSystemTheme: (theme: ThemeMode, opts?: { emitChange?: boolean; omitEventMatches?: boolean }) => void
  getDarkListenerCount: () => number
  restore: () => void
}

function installColorSchemeMatchMedia(
  initialTheme: ThemeMode,
  opts: { legacyOnly?: boolean } = {},
): MockColorSchemeController {
  const prevMatchMedia = window.matchMedia
  let currentTheme: ThemeMode = initialTheme
  const darkListeners = new Set<(e: MediaQueryListEvent) => void>()

  const darkMql: Partial<MediaQueryList> & { matches: boolean } = {
    media: '(prefers-color-scheme: dark)',
    get matches() {
      return currentTheme === 'dark'
    },
    onchange: null,
    dispatchEvent: vi.fn(),
  }

  if (opts.legacyOnly) {
    darkMql.addListener = vi.fn((fn: ((e: MediaQueryListEvent) => void) | null) => {
      if (fn) darkListeners.add(fn)
    })
    darkMql.removeListener = vi.fn((fn: ((e: MediaQueryListEvent) => void) | null) => {
      if (fn) darkListeners.delete(fn)
    })
  } else {
    darkMql.addEventListener = vi.fn((type: string, fn: EventListenerOrEventListenerObject) => {
      if (type === 'change' && typeof fn === 'function') {
        darkListeners.add(fn as (e: MediaQueryListEvent) => void)
      }
    })
    darkMql.removeEventListener = vi.fn((type: string, fn: EventListenerOrEventListenerObject) => {
      if (type === 'change' && typeof fn === 'function') {
        darkListeners.delete(fn as (e: MediaQueryListEvent) => void)
      }
    })
  }

  const matchMediaMock = vi.fn((query: string): MediaQueryList => {
    if (query === '(prefers-color-scheme: dark)') {
      return darkMql as MediaQueryList
    }
    if (query === '(prefers-color-scheme: light)') {
      return {
        media: query,
        get matches() {
          return currentTheme === 'light'
        },
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      } as unknown as MediaQueryList
    }
    return {
      media: query,
      matches: false,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    } as unknown as MediaQueryList
  })

  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    writable: true,
    value: matchMediaMock,
  })

  return {
    setSystemTheme: (nextTheme, changeOpts) => {
      currentTheme = nextTheme
      if (changeOpts?.emitChange !== false) {
        const event = changeOpts?.omitEventMatches
          ? (new Event('change') as MediaQueryListEvent)
          : ({ matches: nextTheme === 'dark', media: '(prefers-color-scheme: dark)' } as MediaQueryListEvent)
        for (const fn of Array.from(darkListeners)) {
          fn(event)
        }
      }
    },
    getDarkListenerCount: () => darkListeners.size,
    restore: () => {
      Object.defineProperty(window, 'matchMedia', {
        configurable: true,
        writable: true,
        value: prevMatchMedia,
      })
      syncSystemThemeListener()
    },
  }
}

function installMemoryLocalStorage() {
  const prevStorage = globalThis.localStorage
  const map = new Map<string, string>()
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (key: string) => map.get(key) ?? null,
      setItem: (key: string, value: string) => {
        map.set(key, String(value))
      },
      removeItem: (key: string) => {
        map.delete(key)
      },
      clear: () => {
        map.clear()
      },
    },
  })
  return {
    map,
    restore: () => {
      Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        value: prevStorage,
      })
    },
  }
}

describe('uiStore 主题持久化 rehydrate 与系统深浅色运行期同步', () => {
  let storageCtl: ReturnType<typeof installMemoryLocalStorage>
  let mediaCtl: MockColorSchemeController | null = null

  beforeEach(() => {
    storageCtl = installMemoryLocalStorage()
    applyThemeToDocument('dark', DEFAULT_DARK_ACCENT)
    useUIStore.setState({
      theme: 'dark',
      themePreference: 'dark',
      accentColor: DEFAULT_DARK_ACCENT,
    })
  })

  afterEach(() => {
    mediaCtl?.restore()
    mediaCtl = null
    storageCtl.restore()
    vi.restoreAllMocks()
  })

  it('themePreference=system 且本地残留 theme=dark、系统浅色时，persist.rehydrate() 同步回写 store.theme 与 DOM 为 light', async () => {
    mediaCtl = installColorSchemeMatchMedia('light')
    localStorage.setItem(
      'mp-neo-ui',
      JSON.stringify({
        state: {
          theme: 'dark',
          themePreference: 'system',
          accentColor: DEFAULT_DARK_ACCENT,
        },
        version: 0,
      }),
    )

    const observedThemes: ThemeMode[] = []
    const unsub = useUIStore.subscribe(state => {
      observedThemes.push(state.theme)
    })

    try {
      await useUIStore.persist.rehydrate()

      expect(useUIStore.getState().themePreference).toBe('system')
      expect(useUIStore.getState().theme).toBe('light')
      expect(document.documentElement.classList.contains('light')).toBe(true)
      expect(document.documentElement.classList.contains('dark')).toBe(false)
      expect(document.documentElement.dataset.theme).toBe('light')
      expect(localStorage.getItem('mp-neo-theme')).toBe('light')
      expect(observedThemes).toContain('light')
    } finally {
      unsub()
    }
  })

  it('模块冷启动初始化阶段无 TDZ 异常且直接以解析后的系统浅色作为 store.theme 与 DOM 真源', async () => {
    mediaCtl = installColorSchemeMatchMedia('light')
    localStorage.setItem(
      'mp-neo-ui',
      JSON.stringify({
        state: {
          theme: 'dark',
          themePreference: 'system',
          accentColor: DEFAULT_DARK_ACCENT,
        },
        version: 0,
      }),
    )

    vi.resetModules()
    const freshMod = await import('./uiStore')
    expect(freshMod.useUIStore.getState().themePreference).toBe('system')
    expect(freshMod.useUIStore.getState().theme).toBe('light')
    expect(document.documentElement.classList.contains('light')).toBe(true)
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(mediaCtl.getDarkListenerCount()).toBe(1)

    // 验证模块级监听在冷启动后可立即响应系统切换
    mediaCtl.setSystemTheme('dark')
    expect(freshMod.useUIStore.getState().theme).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('themePreference=system 时运行期实时跟随 prefers-color-scheme change 并通知订阅者；重复绑定不重复注册', async () => {
    mediaCtl = installColorSchemeMatchMedia('light')
    localStorage.setItem(
      'mp-neo-ui',
      JSON.stringify({
        state: {
          theme: 'dark',
          themePreference: 'system',
        },
        version: 0,
      }),
    )

    await useUIStore.persist.rehydrate()
    // 多次调用 syncSystemThemeListener / setThemePreference('system') 不重复注册 listener
    syncSystemThemeListener()
    useUIStore.getState().setThemePreference('system')
    expect(mediaCtl.getDarkListenerCount()).toBe(1)

    const seen: ThemeMode[] = []
    const unsub = useUIStore.subscribe((state, prev) => {
      if (state.theme !== prev.theme) {
        seen.push(state.theme)
      }
    })

    try {
      // 系统切深色
      mediaCtl.setSystemTheme('dark')
      expect(useUIStore.getState().theme).toBe('dark')
      expect(document.documentElement.classList.contains('dark')).toBe(true)
      expect(document.documentElement.dataset.theme).toBe('dark')
      expect(localStorage.getItem('mp-neo-theme')).toBe('dark')

      // 系统再切浅色（含仅派发无 matches 字段的 Event，回退读 mql.matches）
      mediaCtl.setSystemTheme('light', { omitEventMatches: true })
      expect(useUIStore.getState().theme).toBe('light')
      expect(document.documentElement.classList.contains('light')).toBe(true)
      expect(document.documentElement.dataset.theme).toBe('light')
      expect(localStorage.getItem('mp-neo-theme')).toBe('light')

      expect(seen).toEqual(['dark', 'light'])
    } finally {
      unsub()
    }
  })

  it('themePreference=dark / light 时忽略系统深浅色变化，且刷新与手动切换回归一致', async () => {
    mediaCtl = installColorSchemeMatchMedia('light')

    // 1) 手动 dark 偏好：刷新与系统变化均保持 dark
    localStorage.setItem(
      'mp-neo-ui',
      JSON.stringify({
        state: {
          theme: 'dark',
          themePreference: 'dark',
        },
        version: 0,
      }),
    )
    await useUIStore.persist.rehydrate()
    expect(useUIStore.getState().theme).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')

    const onChange = vi.fn()
    const unsub = useUIStore.subscribe((state, prev) => {
      if (state.theme !== prev.theme) onChange(state.theme)
    })

    try {
      mediaCtl.setSystemTheme('dark')
      mediaCtl.setSystemTheme('light')
      expect(useUIStore.getState().theme).toBe('dark')
      expect(document.documentElement.dataset.theme).toBe('dark')
      expect(onChange).not.toHaveBeenCalled()

      // 2) 手动切 light 偏好：系统切 dark 也不影响
      useUIStore.getState().setThemePreference('light')
      expect(useUIStore.getState().theme).toBe('light')
      expect(document.documentElement.dataset.theme).toBe('light')
      onChange.mockClear()

      mediaCtl.setSystemTheme('dark')
      expect(useUIStore.getState().theme).toBe('light')
      expect(document.documentElement.dataset.theme).toBe('light')
      expect(onChange).not.toHaveBeenCalled()

      // 3) 持久化为 light 后刷新，即使系统为 dark 依然保持 light
      await useUIStore.persist.rehydrate()
      expect(useUIStore.getState().themePreference).toBe('light')
      expect(useUIStore.getState().theme).toBe('light')
      expect(document.documentElement.dataset.theme).toBe('light')
    } finally {
      unsub()
    }
  })

  it('兼容旧版浏览器 MediaQueryList.addListener / removeListener', async () => {
    mediaCtl = installColorSchemeMatchMedia('light', { legacyOnly: true })
    useUIStore.getState().setThemePreference('system')
    expect(useUIStore.getState().theme).toBe('light')
    expect(mediaCtl.getDarkListenerCount()).toBe(1)

    mediaCtl.setSystemTheme('dark')
    expect(useUIStore.getState().theme).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')

    mediaCtl.restore()
    expect(mediaCtl.getDarkListenerCount()).toBe(0)
    mediaCtl = null
  })
})
