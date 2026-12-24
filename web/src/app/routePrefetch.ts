/**
 * 路由懒加载工厂与悬停/聚焦预热（Route Prefetch）：
 * - 与 router.tsx 的 React.lazy 共用同一组动态 import 工厂；
 * - 悬停导航项 100–250ms 窗口内提前拉取并编译目标路由 chunk，点击切页零等待卡顿；
 * - 每个路由键幂等仅触发一次，不重复发网、不抛未捕获异常。
 */
export const routeLoaders = {
  login: () => import('@/features/auth/LoginPage'),
  dashboard: () => import('@/features/dashboard/DashboardPage'),
  recommend: () => import('@/features/discover/RecommendPage'),
  discover: () => import('@/features/discover/DiscoverPage'),
  calendar: () => import('@/features/calendar/BroadcastCalendarPage'),
  browse: () => import('@/features/discover/MediaBrowsePage'),
  media: () => import('@/features/media/MediaDetailPage'),
  person: () => import('@/features/media/PersonDetailPage'),
  search: () => import('@/features/search/SearchPage'),
  subscribe: () => import('@/features/subscribe/SubscribePage'),
  downloads: () => import('@/features/downloads/DownloadsPage'),
  files: () => import('@/features/files/FilesPage'),
  history: () => import('@/features/history/HistoryPage'),
  cloud: () => import('@/features/cloud/CloudWorkbenchPage'),
  sites: () => import('@/features/sites/SitesPage'),
  workflows: () => import('@/features/workflows/WorkflowsPage'),
  settings: () => import('@/features/settings/SettingsPage'),
  plugins: () => import('@/features/plugins/PluginsPage'),
  pluginDetail: () => import('@/features/plugins/PluginDetailPage'),
  logs: () => import('@/features/logs/LogsPage'),
  profile: () => import('@/features/profile/ProfilePage'),
  setup: () => import('@/features/setup/SetupWizardPage'),
} as const

type RouteLoaderKey = keyof typeof routeLoaders

const prefetchedKeys = new Set<RouteLoaderKey>()

function resolveLoaderKey(path: string): RouteLoaderKey | null {
  const clean = path.split('?')[0].split('#')[0] || '/'
  if (clean === '/' || clean === '/dashboard') return 'dashboard'
  if (clean.startsWith('/recommend')) return 'recommend'
  if (clean.startsWith('/discover')) return 'discover'
  if (clean.startsWith('/calendar')) return 'calendar'
  if (clean.startsWith('/browse')) return 'browse'
  if (clean.startsWith('/media/')) return 'media'
  if (clean.startsWith('/person/')) return 'person'
  if (clean.startsWith('/search') || clean.startsWith('/resource')) return 'search'
  if (clean.startsWith('/subscribe')) return 'subscribe'
  if (clean.startsWith('/downloads') || clean.startsWith('/downloading')) return 'downloads'
  if (clean.startsWith('/files') || clean.startsWith('/filemanager')) return 'files'
  if (clean.startsWith('/history')) return 'history'
  if (clean.startsWith('/cloud')) return 'cloud'
  if (clean.startsWith('/sites') || clean.startsWith('/site')) return 'sites'
  if (clean.startsWith('/workflows') || clean.startsWith('/workflow')) return 'workflows'
  if (clean.startsWith('/settings') || clean.startsWith('/setting')) return 'settings'
  if (clean.startsWith('/plugins/')) return 'pluginDetail'
  if (clean.startsWith('/plugins') || clean.startsWith('/plugin')) return 'plugins'
  if (clean.startsWith('/logs')) return 'logs'
  if (clean.startsWith('/profile')) return 'profile'
  if (clean.startsWith('/setup')) return 'setup'
  if (clean.startsWith('/login')) return 'login'
  return null
}

/** 预热指定路由的懒加载分包（测试/SSR 环境自动静默跳过） */
export function prefetchRoute(path: string): void {
  if (typeof window === 'undefined') return
  if (typeof navigator !== 'undefined' && /jsdom/i.test(navigator.userAgent)) return
  const key = resolveLoaderKey(path)
  if (!key || prefetchedKeys.has(key)) return
  prefetchedKeys.add(key)
  void routeLoaders[key]().catch(() => {
    prefetchedKeys.delete(key)
  })
}
