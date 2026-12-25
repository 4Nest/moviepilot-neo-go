import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { CustomWordsEditor } from './CustomWordsEditor'
import { api } from '@/lib/api/client'
import { toast } from '@/design-system'

function renderEditor(value = '错误片名 => 标准片名') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <CustomWordsEditor sectionKey="CustomIdentifiers" value={value} onChange={vi.fn()} />
    </QueryClientProvider>,
  )
}

describe('CustomWordsEditor 实时试跑命中词契约', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    cleanup()
  })

  it('后端返回 meta_info.apply_words 时渲染命中词表并支持点击定位到源码行', async () => {
    const toastInfoSpy = vi.spyOn(toast, 'info').mockImplementation(() => '' as never)
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      success: true,
      meta_info: {
        title: '标准片名',
        org_string: '标准片名',
        season_episode: 'S01E01',
        apply_words: ['错误片名 => 标准片名'],
      },
      media_info: {
        title: '标准片名',
        year: '2024',
        tmdb_id: 9527,
      },
    } as never)

    renderEditor('错误片名 => 标准片名')

    fireEvent.click(screen.getByRole('button', { name: /实时试跑/ }))
    const input = await screen.findByLabelText('试跑测试标题')
    fireEvent.change(input, { target: { value: '[ExampleSub] 错误片名 - 01.mkv' } })
    fireEvent.click(screen.getByRole('button', { name: '试跑' }))

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'media/recognize',
        expect.objectContaining({
          title: '[ExampleSub] 错误片名 - 01.mkv',
          custom_words: '错误片名 => 标准片名',
        }),
      )
    })

    expect(await screen.findByText('命中 (1)：')).toBeInTheDocument()
    const hitBtn = screen.getByRole('button', { name: '错误片名 => 标准片名' })
    expect(hitBtn).toBeInTheDocument()
    expect(screen.queryByText('未命中自定义识别词')).not.toBeInTheDocument()

    // 点击命中词按钮直接定位源码行，不误报“来自远程同步词表或内置规则”
    fireEvent.click(hitBtn)
    expect(toastInfoSpy).not.toHaveBeenCalled()
  })

  it('兼容回退旧夹具字段 meta_info.applied_words 且空结果展示未命中提示', async () => {
    vi.spyOn(api, 'get').mockResolvedValueOnce({
      success: true,
      meta_info: {
        title: '标准片名',
        applied_words: ['旧片名 => 标准片名'],
      },
    } as never)

    renderEditor('旧片名 => 标准片名')
    fireEvent.click(screen.getByRole('button', { name: /实时试跑/ }))
    const input = await screen.findByLabelText('试跑测试标题')
    fireEvent.change(input, { target: { value: '[ExampleSub] 旧片名 - 01.mkv' } })
    fireEvent.click(screen.getByRole('button', { name: '试跑' }))

    expect(await screen.findByText('命中 (1)：')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '旧片名 => 标准片名' })).toBeInTheDocument()

    vi.spyOn(api, 'get').mockResolvedValueOnce({
      success: true,
      meta_info: {
        title: '无关片名',
        apply_words: [],
      },
    } as never)
    fireEvent.change(input, { target: { value: '[ExampleSub] 无关片名 - 01.mkv' } })
    fireEvent.click(screen.getByRole('button', { name: '试跑' }))

    expect(await screen.findByText('未命中自定义识别词')).toBeInTheDocument()
  })
})
