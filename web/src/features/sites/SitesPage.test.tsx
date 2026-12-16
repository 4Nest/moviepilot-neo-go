import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const createMemStorage = () => {
    const map = new Map<string, string>()
    return {
      getItem: (k: string) => map.get(k) ?? null,
      setItem: (k: string, v: string) => {
        map.set(k, String(v))
      },
      removeItem: (k: string) => {
        map.delete(k)
      },
      clear: () => map.clear(),
    }
  }
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: createMemStorage() })
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: createMemStorage() })
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'
import type { SiteItem } from '@/lib/api/types'
import { SiteCard } from './SiteCard'
import { SiteTableView } from './SiteTableView'
import { SiteResourceDialog } from './SiteResourceDialog'
import SitesPage from './SitesPage'
import { getSafeSiteHttpUrl, sanitizeRssUrlForExport } from './siteHelpers'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {},
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
    delete: vi.fn(),
  },
}))

function createQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

const MALICIOUS_SITE: SiteItem = {
  id: 101,
  name: 'XSSSite',
  domain: 'xss.test',
  url: 'javascript:alert(1)',
  pri: 1,
  is_active: true,
}

const SAFE_SITE: SiteItem = {
  id: 102,
  name: 'SafePT',
  domain: 'safe.example.com',
  url: 'https://safe.example.com',
  pri: 2,
  is_active: true,
}

beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  vi.mocked(api.get).mockImplementation(async (path: string) => {
    if (path === 'site/') return [MALICIOUS_SITE, SAFE_SITE]
    if (path === 'site/statistic') return []
    if (path === 'site/userdata/latest') return []
    if (path.startsWith('site/icon/')) return { icon: '' }
    if (path.startsWith('site/resource/')) {
      return [
        {
          title: 'Demo.Movie.2026.1080p',
          page_url: 'javascript:alert(2)',
          enclosure: 'https://safe.example.com/download.php?id=1',
          size: 1024 * 1024 * 100,
          seeders: 12,
          peers: 1,
        },
      ]
    }
    return []
  })
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe('getSafeSiteHttpUrl & sanitizeRssUrlForExport protocol whitelist (BUG-007)', () => {
  it('allows only valid http/https URLs and rejects dangerous schemes', () => {
    expect(getSafeSiteHttpUrl('https://safe.example.com')).toBe('https://safe.example.com/')
    expect(getSafeSiteHttpUrl('http://127.0.0.1:18080/torrents.php?cat=1')).toBe(
      'http://127.0.0.1:18080/torrents.php?cat=1',
    )

    expect(getSafeSiteHttpUrl('')).toBeNull()
    expect(getSafeSiteHttpUrl(null)).toBeNull()
    expect(getSafeSiteHttpUrl(undefined)).toBeNull()
    expect(getSafeSiteHttpUrl('javascript:alert(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('  JaVaScRiPt:alert(document.domain)  ')).toBeNull()
    expect(getSafeSiteHttpUrl('data:text/html,<script>alert(1)</script>')).toBeNull()
    expect(getSafeSiteHttpUrl('vbscript:msgbox(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('file:///etc/passwd')).toBeNull()
    expect(getSafeSiteHttpUrl('ftp://ftp.example.com/pub')).toBeNull()
    expect(getSafeSiteHttpUrl('http:javascript:alert(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('https://bad.example.com/path with space')).toBeNull()

    expect(sanitizeRssUrlForExport('javascript:alert(1)')).toBe('')
    expect(sanitizeRssUrlForExport('https://safe.example.com/torrentrss.php?rsskey=secret123')).toBe(
      'https://safe.example.com/torrentrss.php',
    )
  })
})

describe('Sites external link XSS defense across Card, Table, Dialog and Page (BUG-007)', () => {
  it('renders disabled external trigger and plain text instead of javascript: href in SiteCard', () => {
    const noop = () => {}
    const { container } = render(
      <div>
        <SiteCard
          site={MALICIOUS_SITE}
          sortMode={false}
          onOpenResource={noop}
          onTest={noop}
          onSync={noop}
          onEdit={noop}
          onDelete={noop}
        />
        <SiteCard
          site={SAFE_SITE}
          sortMode={false}
          onOpenResource={noop}
          onTest={noop}
          onSync={noop}
          onEdit={noop}
          onDelete={noop}
        />
      </div>,
    )

    const anchors = Array.from(container.querySelectorAll('a'))
    for (const a of anchors) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }

    const xssOpenBtn = screen.getByLabelText('在新标签页打开 XSSSite')
    expect(xssOpenBtn.tagName).toBe('BUTTON')
    expect(xssOpenBtn).toBeDisabled()

    const safeOpenLink = screen.getByLabelText('在新标签页打开 SafePT')
    expect(safeOpenLink.tagName).toBe('A')
    expect(safeOpenLink.getAttribute('href')).toBe('https://safe.example.com/')
  })

  it('disables unsafe site links in SiteTableView', () => {
    const noop = () => {}
    const { container } = render(
      <SiteTableView
        sites={[MALICIOUS_SITE, SAFE_SITE]}
        statMap={new Map()}
        userDataMap={new Map()}
        selectedIds={new Set()}
        testingId={null}
        syncingId={null}
        onToggleSelect={noop}
        onToggleSelectAll={noop}
        onOpenResource={noop}
        onTest={noop}
        onSync={noop}
        onEdit={noop}
        onDelete={noop}
      />,
    )

    const anchors = Array.from(container.querySelectorAll('a'))
    expect(anchors).toHaveLength(1)
    expect(anchors[0].getAttribute('href')).toBe('https://safe.example.com/')

    const xssOpenBtn = screen.getByLabelText('在新标签页打开 XSSSite')
    expect(xssOpenBtn.tagName).toBe('BUTTON')
    expect(xssOpenBtn).toBeDisabled()
  })

  it('blocks unsafe site.url and torrent page_url in SiteResourceDialog', async () => {
    const noop = () => {}
    render(
      <MemoryRouter>
        <SiteResourceDialog
          site={MALICIOUS_SITE}
          downloadedEnclosures={new Set()}
          onOpenChange={noop}
          onEditSite={noop}
          onDownloadItems={noop}
        />
      </MemoryRouter>,
    )

    await waitFor(() => {
      expect(screen.getByText('Demo.Movie.2026.1080p')).toBeInTheDocument()
    })

    const openOriginBtn = screen.getByLabelText('打开原站')
    expect(openOriginBtn.tagName).toBe('BUTTON')
    expect(openOriginBtn).toBeDisabled()

    const allLinks = Array.from(document.querySelectorAll('a'))
    for (const a of allLinks) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }
    expect(screen.queryByLabelText('站点详情')).toBeNull()
  })

  it('renders SitesPage without any javascript: anchor hrefs', async () => {
    const qc = createQueryClient()
    const { container } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByText('XSSSite')).toBeInTheDocument()
      expect(screen.getByText('SafePT')).toBeInTheDocument()
    })

    const anchors = Array.from(container.querySelectorAll('a'))
    for (const a of anchors) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }
  })
})

describe('SitesPage CookieCloud sync toast feedback', () => {
  it('shows success toast with backend summary when sites are added cleanly', async () => {
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '')
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')
    vi.mocked(api.post).mockResolvedValueOnce({
      success: true,
      message: 'CookieCloud 同步完成：新增 2 站',
      data: { total_domains: 2, created_domains: ['audiences.me', '0ff.cc'] },
    })

    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByLabelText('CookieCloud 同步')).toBeInTheDocument()
    })
    fireEvent.click(screen.getByLabelText('CookieCloud 同步'))

    await waitFor(() => {
      expect(successSpy).toHaveBeenCalledWith('CookieCloud 同步完成：新增 2 站')
    })
    expect(warnSpy).not.toHaveBeenCalled()
    successSpy.mockRestore()
    warnSpy.mockRestore()
  })

  it('shows warning toast when sync has unauth skipped sites or empty domains', async () => {
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '')
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')
    vi.mocked(api.post)
      .mockResolvedValueOnce({
        success: true,
        message: 'CookieCloud 同步完成：新增 1 站，未认证跳过 3 站',
        data: {
          total_domains: 4,
          created_domains: ['mikanani.me'],
          skipped_unauth_domains: ['audiences.me', 'hdsky.my', '0ff.cc'],
        },
      })
      .mockResolvedValueOnce({
        success: true,
        message: 'CookieCloud 同步完成：未拉取到任何有效站点 Cookie（请确认浏览器扩展已上传数据）',
        data: { total_domains: 0 },
      })

    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const syncBtn = await screen.findByLabelText('CookieCloud 同步')
    fireEvent.click(syncBtn)
    await waitFor(() => {
      expect(warnSpy).toHaveBeenCalledWith('CookieCloud 同步完成：新增 1 站，未认证跳过 3 站')
    })

    fireEvent.click(syncBtn)
    await waitFor(() => {
      expect(warnSpy).toHaveBeenCalledWith(
        'CookieCloud 同步完成：未拉取到任何有效站点 Cookie（请确认浏览器扩展已上传数据）',
      )
    })
    expect(successSpy).not.toHaveBeenCalled()
    successSpy.mockRestore()
    warnSpy.mockRestore()
  })
})
