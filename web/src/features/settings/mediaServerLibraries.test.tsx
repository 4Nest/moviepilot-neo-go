import { afterEach, describe, expect, it, vi } from 'vitest'

// Node 22+ 试验性 localStorage 缺少标准方法时，在模块导入前补全内存实现供 Zustand persist 使用
vi.hoisted(() => {
  if (typeof globalThis.localStorage?.setItem !== 'function') {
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
  }
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import { TooltipProvider } from '@/design-system'
import SettingsPage from './SettingsPage'

const MEDIA_SERVER_LIBRARIES_TIMEOUT_MS = 15_000

function renderSettings(initialPath = '/settings?tab=system') {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter initialEntries={[initialPath]}>
          <SettingsPage />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.restoreAllMocks()
})

describe('MediaServerModal 同步媒体库多选配置', () => {
  it(
    'Issue #286: MediaServerModal 支持默认全部媒体库、拉取并勾选/取消特定库保存，以及清空/全选自动回退 ["all"]',
    { timeout: MEDIA_SERVER_LIBRARIES_TIMEOUT_MS },
    async () => {
      let storedServers: any[] = [
        {
          name: 'EmbyMain',
          type: 'emby',
          enabled: true,
          sync_libraries: ['all'],
          config: {
            host: 'http://127.0.0.1:8096',
            apikey: '******',
            username: 'member',
          },
        },
      ]

      const postSpy = vi.spyOn(api, 'post').mockImplementation((async (url: string, body?: any) => {
        if (url === 'system/setting/MediaServers' && Array.isArray(body)) {
          storedServers = body
        }
        return { success: true }
      }) as any)

      const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
        if (url === 'system/env') {
          return {
            data: {
              APP_DOMAIN: 'https://mp.local',
              API_TOKEN: 'mp******99',
              GITHUB_TOKEN: 'gh******88',
              PROXY_HOST: 'http://127.0.0.1:7890',
              NEOWARP_PORT: 8097,
            },
          }
        }
        if (url === 'system/setting/MediaServers') {
          return { data: { value: storedServers } }
        }
        if (url === 'cloud/sync-delete/config') {
          return {
            success: true,
            data: {
              enabled: true,
              mode: 'confirm',
              notify_telegram: true,
              skip_virtual: true,
              emby_path_prefix: '',
              webhook_base_url: '',
              effective_webhook_base_url: 'http://10.0.0.5:3801',
              local_strm_root: '/media/strm',
            },
          }
        }
        if (url === 'mediaserver/library') {
          return [
            { id: 'lib-mv', name: '电影', type: '电影' },
            { id: 'lib-tv', name: '剧集', type: '电视剧' },
            { id: 'lib-anime', name: '动漫', type: '电视剧' },
          ]
        }
        return { data: { value: null } }
      }) as any)

      renderSettings('/settings?tab=system')

      // 1. 打开弹窗，默认 sync_libraries=['all'] 处于「全部媒体库」模式
      fireEvent.click(await screen.findByText('EmbyMain'))
      expect(await screen.findByText('编辑媒体服务器 · EmbyMain')).toBeTruthy()
      const allRadio = screen.getByRole('radio', { name: '全部媒体库' })
      const customRadio = screen.getByRole('radio', { name: '指定媒体库' })
      expect(allRadio.getAttribute('aria-checked')).toBe('true')

      // 2. 切到「指定媒体库」，自动以 include_all=true 拉取完整可选库并勾选「电影」「动漫」保存
      fireEvent.click(customRadio)
      await waitFor(() => {
        expect(getSpy).toHaveBeenCalledWith('mediaserver/library', {
          server: 'EmbyMain',
          include_all: 'true',
        })
      })
      const movieChip = await screen.findByRole('button', { name: /电影/ })
      const tvChip = screen.getByRole('button', { name: /剧集/ })
      const animeChip = screen.getByRole('button', { name: /动漫/ })
      expect(movieChip.getAttribute('aria-pressed')).toBe('false')

      fireEvent.click(movieChip)
      fireEvent.click(animeChip)
      expect(movieChip.getAttribute('aria-pressed')).toBe('true')
      expect(tvChip.getAttribute('aria-pressed')).toBe('false')
      expect(animeChip.getAttribute('aria-pressed')).toBe('true')

      fireEvent.click(screen.getByRole('button', { name: /保存媒体服务器/ }))
      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith(
          'system/setting/MediaServers',
          expect.arrayContaining([
            expect.objectContaining({
              name: 'EmbyMain',
              sync_libraries: ['电影', '动漫'],
            }),
          ]),
        )
      })
      expect(await screen.findByText('2 个媒体库')).toBeTruthy()

      // 3. 再次打开弹窗，验证回显指定媒体库，且点击「清空」后保存自动回退 ['all']
      fireEvent.click(screen.getByText('EmbyMain'))
      expect(await screen.findByText('编辑媒体服务器 · EmbyMain')).toBeTruthy()
      expect(screen.getByRole('radio', { name: '指定媒体库' }).getAttribute('aria-checked')).toBe('true')
      expect(screen.getByRole('button', { name: /^电影$/ }).getAttribute('aria-pressed')).toBe('true')
      expect(screen.getByRole('button', { name: /^动漫$/ }).getAttribute('aria-pressed')).toBe('true')

      fireEvent.click(screen.getByRole('button', { name: '清空' }))
      fireEvent.click(screen.getByRole('button', { name: /保存媒体服务器/ }))
      await waitFor(() => {
        expect(storedServers[0].sync_libraries).toEqual(['all'])
      })

      // 4. 再打开弹窗，切到「指定媒体库」并将全部 3 个库都勾上，保存时自动规范化为 ['all']
      fireEvent.click(screen.getByText('EmbyMain'))
      expect(await screen.findByText('编辑媒体服务器 · EmbyMain')).toBeTruthy()
      fireEvent.click(screen.getByRole('radio', { name: '指定媒体库' }))
      fireEvent.click(await screen.findByRole('button', { name: /电影/ }))
      fireEvent.click(screen.getByRole('button', { name: /剧集/ }))
      fireEvent.click(screen.getByRole('button', { name: /动漫/ }))
      fireEvent.click(screen.getByRole('button', { name: /保存媒体服务器/ }))
      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledTimes(3)
      })
      expect(storedServers[0].sync_libraries).toEqual(['all'])
    },
  )
})
