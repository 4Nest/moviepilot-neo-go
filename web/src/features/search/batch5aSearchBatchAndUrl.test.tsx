import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const memoryStorage = new Map<string, string>()
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (k: string) => memoryStorage.get(k) ?? null,
      setItem: (k: string, v: string) => {
        memoryStorage.set(k, String(v))
      },
      removeItem: (k: string) => {
        memoryStorage.delete(k)
      },
      clear: () => memoryStorage.clear(),
    },
  })
})
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import { getSafeHttpUrl } from '@/lib/safeUrl'
import type { SearchResultContext } from '@/lib/api/types'
import { useAuthStore } from '@/stores/authStore'
import SearchPage from './SearchPage'
import { MoreSourcesDialog, TorrentCard, TorrentRowItem } from './TorrentCard'

function makeContext(overrides: {
  site: number
  siteName: string
  title: string
  enclosure: string
  pageUrl?: string
  resolution?: string
  mediaTitle?: string
}): SearchResultContext {
  return {
    meta_info: {
      title: overrides.mediaTitle || '测试影片',
      year: '2026',
      type: '电影',
      resource_pix: overrides.resolution || '2160p',
    },
    media_info: {
      title: overrides.mediaTitle || '测试影片',
      year: '2026',
      type: '电影',
      tmdb_id: 9001,
    },
    torrent_info: {
      site: overrides.site,
      site_name: overrides.siteName,
      title: overrides.title,
      enclosure: overrides.enclosure,
      page_url: overrides.pageUrl,
      size: 4 * 1024 * 1024 * 1024,
      seeders: 40,
      peers: 5,
    },
  }
}

describe('Batch 5A: SearchPage 批量筛选裁剪与 TorrentCard 协议白名单回归', () => {
  beforeEach(() => {
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({
      token: 'admin-token',
      hydrated: true,
      user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    localStorage.clear()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('H20-R18-09: getSafeHttpUrl 严格放行 http/https 并拦截危险伪协议，TorrentCard/Row/MoreSources 均阻止 javascript: 注入', () => {
    expect(getSafeHttpUrl('https://tracker.example/t/123')).toBe('https://tracker.example/t/123')
    expect(getSafeHttpUrl('http://tracker.example:8080/t/123')).toBe('http://tracker.example:8080/t/123')
    expect(getSafeHttpUrl('javascript:alert(1)')).toBeNull()
    expect(getSafeHttpUrl('  JaVaScRiPt:alert(1)')).toBeNull()
    expect(getSafeHttpUrl('data:text/html,<script>alert(1)</script>')).toBeNull()
    expect(getSafeHttpUrl('vbscript:msgbox(1)')).toBeNull()

    const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
    const unsafeCtx = makeContext({
      site: 1,
      siteName: 'SiteAlpha',
      title: 'Unsafe.Torrent.2160p',
      enclosure: 'https://tracker.example/dl/1',
      pageUrl: 'javascript:window.__xss=1',
    })
    const safeCtx = makeContext({
      site: 2,
      siteName: 'SiteBeta',
      title: 'Safe.Torrent.2160p',
      enclosure: 'https://tracker.example/dl/2',
      pageUrl: 'https://tracker.example/details/2',
    })

    const { rerender } = render(
      <TooltipProvider delayDuration={0}>
        <TorrentCard
          itemKey="k-unsafe"
          ctx={unsafeCtx}
          more={[unsafeCtx]}
          onDownload={() => {}}
          onToggleTrace={() => {}}
        />
        <TorrentRowItem
          itemKey="row-unsafe"
          ctx={unsafeCtx}
          onDownload={() => {}}
          onToggleTrace={() => {}}
        />
        <MoreSourcesDialog
          open
          onOpenChange={() => {}}
          title="测试影片"
          items={[unsafeCtx, safeCtx]}
          downloadedSet={new Set()}
          downloadingKey={null}
          onDownload={() => {}}
        />
      </TooltipProvider>,
    )

    // 危险链接在卡片、行视图与同源弹窗中均不渲染外链，也不出现右键「打开站点详情页」
    const links = screen.getAllByRole('link', { name: '打开站点详情' })
    expect(links).toHaveLength(1)
    expect(links[0]).toHaveAttribute('href', 'https://tracker.example/details/2')
    expect(links[0]).toHaveAttribute('rel', 'noopener noreferrer')

    const unsafeCard = screen.getAllByText('Unsafe.Torrent.2160p')[0].closest('article')!
    fireEvent.contextMenu(unsafeCard)
    expect(screen.queryByText('打开站点详情页')).not.toBeInTheDocument()
    expect(openSpy).not.toHaveBeenCalled()

    // 合法 https URL 右键菜单正常出现并附带 noopener,noreferrer
    rerender(
      <TooltipProvider delayDuration={0}>
        <TorrentCard
          itemKey="k-safe"
          ctx={safeCtx}
          onDownload={() => {}}
          onToggleTrace={() => {}}
        />
      </TooltipProvider>,
    )
    const safeCard = screen.getByText('Safe.Torrent.2160p').closest('article')!
    fireEvent.contextMenu(safeCard)
    const openMenuItem = screen.getByText('打开站点详情页')
    fireEvent.click(openMenuItem)
    expect(openSpy).toHaveBeenCalledWith('https://tracker.example/details/2', '_blank', 'noopener,noreferrer')
  })

  it('H20-R18-05: SearchPage 批量模式变更筛选条件后自动裁剪不可见 selectedKeys，全选语义与批量下载计数保持一致', async () => {
    const ctxAlpha = makeContext({
      site: 1,
      siteName: '站点Alpha',
      mediaTitle: '测试影片Alpha',
      resolution: '2160p',
      title: 'Demo.Movie.Alpha.2160p',
      enclosure: 'https://tracker.example/dl/alpha',
      pageUrl: 'https://tracker.example/t/alpha',
    })
    const ctxBeta = makeContext({
      site: 2,
      siteName: '站点Beta',
      mediaTitle: '测试影片Beta',
      resolution: '1080p',
      title: 'Demo.Movie.Beta.1080p',
      enclosure: 'https://tracker.example/dl/beta',
      pageUrl: 'https://tracker.example/t/beta',
    })

    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'search/last') return [ctxAlpha, ctxBeta]
      if (url === 'site/') {
        return [
          { id: 1, name: '站点Alpha', is_active: true },
          { id: 2, name: '站点Beta', is_active: true },
        ]
      }
      if (url === 'download/clients') return [{ name: 'qBittorrent', type: 'qbittorrent', default: true }]
      return []
    }) as typeof api.get)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider delayDuration={0}>
          <MemoryRouter initialEntries={['/resource']}>
            <Routes>
              <Route path="/resource" element={<SearchPage />} />
            </Routes>
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByText('Demo.Movie.Alpha.2160p')).toBeInTheDocument()
      expect(screen.getByText('Demo.Movie.Beta.1080p')).toBeInTheDocument()
    })

    // 进入批量模式并选中站点Alpha
    fireEvent.click(screen.getByRole('button', { name: /批量/ }))
    const checkboxes = await screen.findAllByRole('checkbox')
    fireEvent.click(checkboxes[0])

    expect(screen.getByRole('button', { name: /批量下载 \(1\)/ })).toBeEnabled()

    // 在筛选条仅勾选「站点Beta」，使已选中的站点Alpha 移出可见列表
    fireEvent.click(screen.getByRole('button', { name: /^站点$/ }))
    const betaOption = await screen.findByRole('button', { name: /站点Beta/ })
    fireEvent.click(betaOption)

    await waitFor(() => {
      expect(screen.queryByText('Demo.Movie.Alpha.2160p')).not.toBeInTheDocument()
      expect(screen.getByText('Demo.Movie.Beta.1080p')).toBeInTheDocument()
    })

    // 不可见 selectedKeys 已被裁剪：批量操作栏应显示「全选」（非「清空」），且批量下载归 0 禁用
    const batchBar = document.querySelector('.mp-batch-bar') as HTMLElement
    expect(batchBar).toBeTruthy()
    await waitFor(() => {
      expect(within(batchBar).getByRole('button', { name: '全选' })).toBeInTheDocument()
      expect(within(batchBar).getByRole('button', { name: /批量下载 \(0\)/ })).toBeDisabled()
    })

    // 点击「全选」选中当前可见的站点Beta，再点击批量下载应正常弹出确认弹窗
    fireEvent.click(within(batchBar).getByRole('button', { name: '全选' }))
    const downloadBtn = await within(batchBar).findByRole('button', { name: /批量下载 \(1\)/ })
    expect(downloadBtn).toBeEnabled()
    fireEvent.click(downloadBtn)

    await waitFor(() => {
      expect(screen.getByRole('dialog')).toBeInTheDocument()
    })
  })
})
