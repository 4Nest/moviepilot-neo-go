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

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import SetupWizardPage, { SETUP_DRAFT_KEY } from './SetupWizardPage'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

const FRESH_WIZARD_RESPONSE = {
  success: true,
  data: {
    completed: false,
    needs_setup: true,
    auto_detected: false,
    summary: {
      proxy_host: '',
      tmdb_api_key_configured: false,
      site_count: 0,
      active_site_count: 0,
      site_auth: {
        authenticated: true,
        auth_level: 2,
        primary_site: 'testsite',
        available_sites: [],
      },
      downloaders: [],
      media_servers: [],
      directories: [],
      neowarp: { enabled: false, listen_port: 8097 },
      filter_profiles: [],
    },
  },
}

beforeEach(() => {
  sessionStorage.clear()
  localStorage.clear()
  useAuthStore.setState({ token: 'tok-admin', user: { id: 1, name: 'admin', is_superuser: true }, hydrated: true })
  vi.mocked(api.get).mockResolvedValue(FRESH_WIZARD_RESPONSE)
  vi.mocked(api.post).mockResolvedValue({ success: true })
})

afterEach(() => {
  cleanup()
  useAuthStore.getState().resetSession()
  vi.clearAllMocks()
})

describe('GY-4B SetupWizardPage 第 3 步光鸭目录整理方式护栏正向回归', () => {
  it('GY-64: 将源/目标存储切换为光鸭云盘时自动将默认硬链接纠偏为复制且禁用硬链接选项', async () => {
    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    await screen.findByRole('heading', { level: 2, name: '基础与网络' })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    await screen.findByRole('heading', { level: 2, name: '站点认证' })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    await screen.findByRole('heading', { level: 2, name: '整理目录' })

    const srcStorageBox = screen.getByRole('combobox', { name: '源存储类型' })
    fireEvent.click(srcStorageBox)
    const srcList = document.getElementById(srcStorageBox.getAttribute('aria-controls') || '')!
    fireEvent.click(within(srcList).getByRole('option', { name: '光鸭云盘' }))

    const dstStorageBox = screen.getByRole('combobox', { name: '目标媒体库存储' })
    fireEvent.click(dstStorageBox)
    const dstList = document.getElementById(dstStorageBox.getAttribute('aria-controls') || '')!
    fireEvent.click(within(dstList).getByRole('option', { name: '光鸭云盘' }))

    // 切入云盘后硬链接应被禁用且当前方式已自动纠正为复制
    const transferBox = screen.getByRole('combobox', { name: '整理方式' })
    fireEvent.click(transferBox)
    const transferList = document.getElementById(transferBox.getAttribute('aria-controls') || '')!
    expect(within(transferList).getByRole('option', { name: /硬链接/ })).toHaveAttribute('aria-disabled', 'true')
    fireEvent.click(within(transferList).getByRole('option', { name: '复制' }))

    fireEvent.change(screen.getByLabelText('下载源目录（可选）'), { target: { value: '/光鸭待整理' } })
    fireEvent.change(screen.getByLabelText('目标媒体库目录（可选）'), { target: { value: '/光鸭媒体库' } })

    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    await screen.findByRole('heading', { level: 2, name: '媒体服务器' })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    await screen.findByRole('heading', { level: 2, name: '过滤预设与确认完成' })

    fireEvent.click(screen.getByRole('button', { name: '完成并进入系统' }))
    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith(
        'system/setup-wizard',
        expect.objectContaining({
          directory: {
            storage: 'guangya',
            download_path: '/光鸭待整理',
            library_storage: 'guangya',
            library_path: '/光鸭媒体库',
            transfer_type: 'copy',
          },
        }),
      )
    })
  })

  it('GY-64: 从历史草稿恢复非法 guangya + link 组合时，第 3 步校验严格拦截前进', async () => {
    sessionStorage.setItem(
      SETUP_DRAFT_KEY,
      JSON.stringify({
        owner: '1:admin',
        step: 3,
        dirMode: 'edit',
        dirStorage: 'guangya',
        dirDownloadPath: '/光鸭待整理',
        dirLibraryStorage: 'guangya',
        dirLibraryPath: '/光鸭媒体库',
        dirTransferType: 'link',
      }),
    )

    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    await screen.findByRole('heading', { level: 2, name: '整理目录' })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))

    expect(await screen.findByText(/云盘存储不支持硬链接或软链接/)).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 2, name: '媒体服务器' })).toBeNull()
  })
})
