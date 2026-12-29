import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import BroadcastCalendarPage from './BroadcastCalendarPage'

function formatLocalDateKey(d: Date): string {
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

function renderCalendar() {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={['/calendar']}>
        <Routes>
          <Route path="/calendar" element={<BroadcastCalendarPage />} />
          <Route path="/media/:id" element={<div data-testid="media-detail-page">详情页</div>} />
          <Route path="/search" element={<div data-testid="search-page">搜索页</div>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('BroadcastCalendarPage', () => {
  afterEach(() => {
    cleanup()
    useUIStore.setState({ privacyMode: false })
    useAuthStore.setState({ token: null, user: null })
    vi.restoreAllMocks()
  })

  it('点击卡片直达 /media/:id、展示追更状态角标、支持角落更多菜单与 7 天周历键盘导航', async () => {
    const todayKey = formatLocalDateKey(new Date())

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'subscribe/') {
        return [
          {
            id: 11,
            name: '葬送的芙莉莲',
            year: '2023',
            type: '电视剧',
            tmdbid: 209867,
            season: 1,
            state: 'R',
            total_episode: 28,
            lack_episode: 0,
            completed_episode: 28,
            poster: '/frieren.jpg',
          },
          {
            id: 12,
            name: '迷宫饭',
            year: '2024',
            type: '电视剧',
            tmdbid: 220111,
            season: 1,
            state: 'R',
            total_episode: 24,
            lack_episode: 2,
            completed_episode: 22,
          },
        ]
      }
      if (path === 'subscribe/calendar') {
        return [
          {
            subscribe_id: 11,
            name: '葬送的芙莉莲',
            season: 1,
            poster: '/frieren.jpg',
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 28, name: '再见也是为了重逢' }],
          },
          {
            subscribe_id: 12,
            name: '迷宫饭',
            season: 1,
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 12, name: '红龙' }],
          },
        ]
      }
      return []
    })

    renderCalendar()

    // 顶栏汇总与卡片展示
    const link = await screen.findByRole('link', { name: '葬送的芙莉莲' })
    expect(link.getAttribute('href')).toBe('/media/tmdb:209867?type=%E7%94%B5%E8%A7%86%E5%89%A7')
    expect(screen.getByTestId('calendar-summary').textContent).toContain('今日 2 部')
    expect(screen.getByTestId('calendar-summary').textContent).toContain('7 天共 2 部')

    // 追更/缺集角标
    expect(screen.getByText('已追平')).toBeInTheDocument()
    expect(screen.getByText('缺 2 集')).toBeInTheDocument()

    // 7 天 tablist 键盘导航（ArrowRight / End / Home）与 aria-controls 面板关联
    const tabs = screen.getAllByRole('tab')
    expect(tabs).toHaveLength(7)
    const schedulePanel = screen.getByRole('tabpanel')
    expect(schedulePanel.id).toBe('calendar-schedule-panel')
    for (const tab of tabs) {
      expect(tab).toHaveAttribute('aria-controls', 'calendar-schedule-panel')
    }
    tabs[0].focus()
    const tablist = screen.getByRole('tablist')
    fireEvent.keyDown(tablist, { key: 'ArrowRight' })
    expect(document.activeElement).toBe(tabs[1])
    fireEvent.keyDown(tablist, { key: 'End' })
    expect(document.activeElement).toBe(tabs[6])
    fireEvent.keyDown(tablist, { key: 'Home' })
    expect(document.activeElement).toBe(tabs[0])

    // 角落更多操作菜单包含查看详情 / 搜索资源 / 编辑订阅
    const moreBtn = screen.getByRole('button', { name: '更多操作：葬送的芙莉莲' })
    fireEvent.keyDown(moreBtn, { key: 'Enter' })
    expect(await screen.findByRole('menuitem', { name: '查看详情' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: '搜索资源' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: '编辑订阅' })).toBeInTheDocument()

    // 点击卡片主链接跳转至 /media/:id
    fireEvent.click(link)
    expect(await screen.findByTestId('media-detail-page')).toBeInTheDocument()
  })

  it('隐私模式补齐脱敏类与抑制 title，且 subscribeQuery 报错时显示顶部提示条而非静默降级', async () => {
    useUIStore.setState({ privacyMode: true })
    const todayKey = formatLocalDateKey(new Date())

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'subscribe/') {
        throw new Error('订阅接口暂时不可用')
      }
      if (path === 'subscribe/calendar') {
        return [
          {
            subscribe_id: 99,
            name: '隐私剧集',
            season: 1,
            poster: 'https://example.com/secret.jpg',
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 3, name: '机密单集标题' }],
          },
        ]
      }
      return []
    })

    renderCalendar()

    expect(await screen.findByTestId('calendar-subscribe-error')).toBeInTheDocument()
    // 公开播出日历剧名与海报不再过度模糊，保持清晰可读
    const titleLink = screen.getByRole('link', { name: '隐私剧集' })
    expect(titleLink.className).not.toContain('mp-privacy')
    expect(titleLink.getAttribute('title')).toBe('隐私剧集')

    const epTitle = screen.getByText('机密单集标题')
    expect(epTitle.className).not.toContain('mp-privacy')
    expect(epTitle.getAttribute('title')).toBe('机密单集标题')

    await waitFor(() => {
      expect(document.querySelector('img.mp-privacy-media')).toBeNull()
    })
  })

  it('Batch UI 3：页头对齐纯字 PageHeader 风格（去除标题左侧紫底图标方块）', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    renderCalendar()
    const heading = await screen.findByRole('heading', { level: 1, name: '播出日历' })
    expect(heading.previousElementSibling).toBeNull()
  })

  it('H10-R29-06: 普通成员隐藏菜单内「搜索资源」与 /search 兜底链接，并支持兜底跳转至详情页', async () => {
    useAuthStore.setState({
      token: 'member-token',
      user: { id: 2, name: 'bob', is_superuser: false },
      hydrated: true,
    })
    const todayKey = formatLocalDateKey(new Date())

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'subscribe/') {
        // 仅返回第 1 条订阅，第 2 条仅靠日历项 tmdbid 兜底跳详情，第 3 条完全无外部 ID
        return [{ id: 21, name: '成员可见番剧', type: '电视剧', tmdbid: 54321, season: 1, state: 'R' }]
      }
      if (path === 'subscribe/calendar') {
        return [
          {
            subscribe_id: 21,
            name: '成员可见番剧',
            season: 1,
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 2, name: '启程' }],
          },
          {
            subscribe_id: 22,
            name: '兜底详情番剧',
            tmdbid: 67890,
            season: 1,
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 4, name: '相遇' }],
          },
          {
            subscribe_id: 23,
            name: '无ID纯展示番剧',
            season: 1,
            state: 'R',
            episodes: [{ date: todayKey, season: 1, episode: 1, name: '序章' }],
          },
        ]
      }
      return []
    })

    renderCalendar()

    // 1. 普通成员更多菜单隐藏「搜索资源」，保留「查看详情」与「编辑订阅」
    const moreBtn = await screen.findByRole('button', { name: '更多操作：成员可见番剧' })
    fireEvent.keyDown(moreBtn, { key: 'Enter' })
    const detailMenuItem = await screen.findByRole('menuitem', { name: '查看详情' })
    expect(detailMenuItem).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: '编辑订阅' })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: '搜索资源' })).toBeNull()
    fireEvent.keyDown(detailMenuItem, { key: 'Escape' })
    await waitFor(() => expect(screen.queryByRole('menu')).toBeNull())

    // 2. 缺失订阅记录但含外部媒体 ID 的条目兜底链接直达详情页 /media/tmdb:67890，而非 /search
    const fallbackDetailLink = screen.getByRole('link', { name: '兜底详情番剧' })
    expect(fallbackDetailLink.getAttribute('href')).toBe('/media/tmdb:67890?type=%E7%94%B5%E8%A7%86%E5%89%A7')

    // 3. 完全无外部 ID 且无订阅对象的条目对普通成员绝不渲染 /search 链接
    expect(screen.getByText('无ID纯展示番剧')).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: '无ID纯展示番剧' })).toBeNull()

    // 点击兜底详情链接正常进入详情页
    fireEvent.click(fallbackDetailLink)
    expect(await screen.findByTestId('media-detail-page')).toBeInTheDocument()
  })

  it('电影订阅在播出日历中展示「数字发行」或「院线上映」徽标并跳转电影详情页', async () => {
    const now = new Date()
    const todayKey = formatLocalDateKey(now)
    const tomorrowKey = formatLocalDateKey(new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1))
    vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'subscribe/') {
        return [
          { id: 301, name: '沙丘测试电影', type: '电影', tmdbid: 99001, state: 'R' },
          { id: 302, name: '院线新片测试', type: '电影', tmdbid: 99002, state: 'R' },
        ]
      }
      if (url === 'subscribe/calendar') {
        return [
          {
            subscribe_id: 301,
            name: '沙丘测试电影',
            type: '电影',
            tmdbid: 99001,
            season: 0,
            state: 'R',
            episodes: [{ date: todayKey, season: 0, episode: 0, name: '数字发行', date_type: 'digital' }],
          },
          {
            subscribe_id: 302,
            name: '院线新片测试',
            type: '电影',
            tmdbid: 99002,
            season: 0,
            state: 'R',
            episodes: [{ date: tomorrowKey, season: 0, episode: 0, name: '院线上映', date_type: 'theatrical' }],
          },
        ]
      }
      return []
    })

    renderCalendar()

    expect(await screen.findByText('数字发行')).toBeInTheDocument()
    expect(screen.getByText('院线上映')).toBeInTheDocument()
    const movieLink = screen.getByRole('link', { name: '沙丘测试电影' })
    expect(movieLink.getAttribute('href')).toBe('/media/tmdb:99001?type=%E7%94%B5%E5%BD%B1')
  })
})
