import React, { Suspense, lazy, useEffect, useState } from 'react'
import { Navigate, createBrowserRouter, useLocation, useNavigate } from 'react-router-dom'
import { ArrowLeft, Compass, Home } from 'lucide-react'
import { Button, Skeleton } from '@/design-system'
import { AppShell } from './AppShell'
import { RouteErrorElement } from './RouteErrorBoundary'
import { routeLoaders } from './routePrefetch'
import { useAuthStore } from '@/stores/authStore'

const LoginPage = lazy(routeLoaders.login)

const DashboardPage = lazy(routeLoaders.dashboard)
const RecommendPage = lazy(routeLoaders.recommend)
const DiscoverPage = lazy(routeLoaders.discover)
const BroadcastCalendarPage = lazy(routeLoaders.calendar)
const MediaBrowsePage = lazy(routeLoaders.browse)
const MediaDetailPage = lazy(routeLoaders.media)
const PersonDetailPage = lazy(routeLoaders.person)
const SearchPage = lazy(routeLoaders.search)
const SubscribePage = lazy(routeLoaders.subscribe)
const DownloadsPage = lazy(routeLoaders.downloads)
const FilesPage = lazy(routeLoaders.files)
const HistoryPage = lazy(routeLoaders.history)
const CloudWorkbenchPage = lazy(routeLoaders.cloud)
const SitesPage = lazy(routeLoaders.sites)
const WorkflowsPage = lazy(routeLoaders.workflows)
const SettingsPage = lazy(routeLoaders.settings)
const PluginsPage = lazy(routeLoaders.plugins)
const PluginDetailPage = lazy(routeLoaders.pluginDetail)
const LogsPage = lazy(routeLoaders.logs)
const ProfilePage = lazy(routeLoaders.profile)
const SetupWizardPage = lazy(routeLoaders.setup)

/**
 * 路由分包加载兜底：延迟 180ms 再淡入骨架屏，避免局域网快速刷新/切页时闪现空白灰块。
 */
function PageFallback({ fullScreen = false }: { fullScreen?: boolean }) {
  const [visible, setVisible] = useState(false)
  useEffect(() => {
    const timer = window.setTimeout(() => setVisible(true), 180)
    return () => window.clearTimeout(timer)
  }, [])
  if (!visible) return null
  return (
    <div className={fullScreen ? 'min-h-dvh bg-[var(--bg-canvas)] p-6 space-y-4 mp-anim-fade-in' : 'space-y-4 mp-anim-fade-in'}>
      <Skeleton className="h-9 w-56" />
      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        <Skeleton className="h-36 w-full" />
        <Skeleton className="h-36 w-full" />
        <Skeleton className="h-36 w-full" />
      </div>
    </div>
  )
}

/** 轻量 404 兜底页：复用 RouteErrorBoundary 卡片视觉风格，遵循双主题 CSS 变量 */
export function NotFoundPage() {
  const location = useLocation()
  const navigate = useNavigate()
  const isSuperuser = useAuthStore(s => (s.user ? Boolean(s.user.is_superuser) : true))
  const homePath = isSuperuser ? '/' : '/recommend'
  const homeLabel = isSuperuser ? '返回仪表板' : '返回推荐页'

  return (
    <div className="rounded-[16px] py-12 px-4 mp-anim-page-in">
      <div className="flex items-center justify-center">
        <div className="w-full max-w-[560px] mp-card p-6 space-y-4">
          <div className="flex items-start gap-3">
            <span className="h-10 w-10 rounded-[10px] bg-[var(--accent-soft)] text-[var(--accent-text)] inline-flex items-center justify-center shrink-0">
              <Compass className="h-5 w-5" aria-hidden="true" />
            </span>
            <div className="min-w-0 flex-1 space-y-1.5">
              <h1 className="text-[16px] font-semibold text-[var(--fg-primary)] leading-snug">页面不存在</h1>
              <p className="text-[13px] text-[var(--fg-secondary)] leading-relaxed">
                当前访问的地址无效或已移除，请检查路径是否正确，或返回仪表板继续使用。
              </p>
              <div className="pt-0.5">
                <code className="inline-block max-w-full truncate rounded-md bg-[var(--surface-recessed)] border border-[var(--border-subtle)] px-2 py-0.5 text-xs font-mono text-[var(--fg-muted)]">
                  {location.pathname}
                </code>
              </div>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2 pt-1">
            <Button variant="primary" size="sm" onClick={() => navigate(homePath, { replace: true })}>
              <Home className="h-3.5 w-3.5" aria-hidden="true" />
              {homeLabel}
            </Button>
            <Button variant="secondary" size="sm" onClick={() => navigate(-1)}>
              <ArrowLeft className="h-3.5 w-3.5" aria-hidden="true" />
              返回上一页
            </Button>
          </div>
        </div>
      </div>
    </div>
  )
}

function withSuspense(node: React.ReactNode, fullScreen = false) {
  return <Suspense fallback={<PageFallback fullScreen={fullScreen} />}>{node}</Suspense>
}

// 存量旧路由与别名兼容重定向，防止 TG 卡片与旧书签 404
export const LEGACY_REDIRECTS: Array<{ from: string; to: string }> = [
  { from: '/dashboard', to: '/' },
  { from: '/setting', to: '/settings' },
  { from: '/downloading', to: '/downloads' },
  { from: '/filemanager', to: '/files' },
  { from: '/site', to: '/sites' },
  { from: '/workflow', to: '/workflows' },
  { from: '/plugin', to: '/plugins' },
  { from: '/subscribe-movie', to: '/subscribe/movie' },
  { from: '/subscribe-tv', to: '/subscribe/tv' },
]

export function SetupRouteGuard({ children }: { children: React.ReactNode }) {
  const location = useLocation()
  const token = useAuthStore(s => s.token)
  const user = useAuthStore(s => s.user)
  const hydrated = useAuthStore(s => s.hydrated)
  const isAuthenticated = Boolean(token || user)

  if (!isAuthenticated) {
    if (!hydrated) return null
    return <Navigate to="/login" replace state={{ from: `${location.pathname}${location.search}` }} />
  }

  // 已登录普通成员严禁进入管理员初始化向导，直接重定向至推荐页
  if (user && !user.is_superuser) {
    return <Navigate to="/recommend" replace />
  }

  return <>{children}</>
}

export const routes = [
  {
    path: '/login',
    element: withSuspense(<LoginPage />, true),
    errorElement: <RouteErrorElement fullScreen />,
  },
  {
    path: '/setup',
    element: (
      <SetupRouteGuard>{withSuspense(<SetupWizardPage />, true)}</SetupRouteGuard>
    ),
    errorElement: <RouteErrorElement fullScreen />,
  },
  {
    path: '/',
    element: <AppShell requireAuth />,
    errorElement: <RouteErrorElement fullScreen />,
    children: [
      {
        errorElement: <RouteErrorElement fullScreen={false} />,
        children: [
          { index: true, element: withSuspense(<DashboardPage />) },
          { path: 'recommend', element: withSuspense(<RecommendPage />) },
          { path: 'discover', element: withSuspense(<DiscoverPage />) },
          { path: 'calendar', element: withSuspense(<BroadcastCalendarPage />) },
          { path: 'browse/*', element: withSuspense(<MediaBrowsePage />) },
          { path: 'media/:id', element: withSuspense(<MediaDetailPage />) },
          { path: 'person/:id', element: withSuspense(<PersonDetailPage />) },
          { path: 'search', element: withSuspense(<SearchPage />) },
          { path: 'resource', element: withSuspense(<SearchPage />) },
          { path: 'subscribe', element: withSuspense(<SubscribePage />) },
          { path: 'subscribe/movie', element: withSuspense(<SubscribePage defaultMediaType="movie" />) },
          { path: 'subscribe/tv', element: withSuspense(<SubscribePage defaultMediaType="tv" />) },
          { path: 'downloads', element: withSuspense(<DownloadsPage />) },
          { path: 'files', element: withSuspense(<FilesPage />) },
          { path: 'history', element: withSuspense(<HistoryPage />) },
          { path: 'cloud', element: withSuspense(<CloudWorkbenchPage />) },
          { path: 'sites', element: withSuspense(<SitesPage />) },
          { path: 'workflows', element: withSuspense(<WorkflowsPage />) },
          { path: 'settings', element: withSuspense(<SettingsPage />) },
          { path: 'plugins', element: withSuspense(<PluginsPage />) },
          { path: 'plugins/:id', element: withSuspense(<PluginDetailPage />) },
          { path: 'logs', element: withSuspense(<LogsPage />) },
          { path: 'profile', element: withSuspense(<ProfilePage />) },
          ...LEGACY_REDIRECTS.map(r => ({
            path: r.from.replace(/^\//, ''),
            element: <Navigate to={r.to} replace />,
          })),
          { path: '*', element: <NotFoundPage /> },
        ],
      },
    ],
  },
]

export const router = createBrowserRouter(routes)
