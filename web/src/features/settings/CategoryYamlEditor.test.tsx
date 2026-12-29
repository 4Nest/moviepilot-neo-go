import { afterEach, describe, expect, it, vi } from 'vitest'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import {
  CategoryYamlEditor,
  formatCategoryConditionExpr,
  insertRuleBeforeFallback,
  parseCategoryConditionExpr,
  parseImportedCategoryYaml,
  serializeCategoryRulesToYaml,
} from './CategoryYamlEditor'
import { DirectoryCard } from './SettingCards'
import { api } from '@/lib/api/client'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

const MOCK_PRESETS_RESPONSE = {
  data: {
    presets: [
      {
        id: 'standard',
        name: '标准默认',
        description: '通用影视库推荐配置',
        config: {
          movie: [
            { name: '动画电影', conditions: { genre_ids: '16' } },
            { name: '外语电影' },
          ],
          tv: [
            { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP' } },
            { name: '欧美剧' },
          ],
        },
      },
      {
        id: 'anime',
        name: '动漫精细',
        description: '重度动漫收藏库',
        config: {
          movie: [
            { name: '日本剧场版', conditions: { genre_ids: '16', original_language: 'ja' } },
            { name: '外语电影' },
          ],
          tv: [
            { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP' } },
            { name: '欧美动画', conditions: { genre_ids: '16', origin_country: '!JP,!CN,!TW,!HK' } },
            { name: '欧美剧' },
          ],
        },
      },
    ],
    movie_genres: [
      { value: '16', label: '动画' },
      { value: '10402', label: '音乐 / 现场' },
    ],
    tv_genres: [
      { value: '16', label: '动画' },
      { value: '99', label: '纪录片' },
      { value: '10764', label: '真人秀 / 综艺' },
    ],
    countries: [
      { value: 'CN', label: '中国大陆' },
      { value: 'JP', label: '日本' },
      { value: 'US', label: '美国' },
    ],
    languages: [
      { value: 'zh', label: '中文 (zh)' },
      { value: 'ja', label: '日语 (ja)' },
      { value: 'en', label: '英语 (en)' },
    ],
  },
}

const MOCK_CONFIG_RESPONSE = {
  data: {
    source: 'db',
    movie_rules: [
      { name: '动画电影', conditions: { genre_ids: '16' } },
      { name: '外语电影' },
    ],
    tv_rules: [
      { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP', adult: 'false' } },
      { name: '国产剧', conditions: { origin_country: 'CN' } },
      { name: '欧美剧' },
    ],
  },
}

function renderEditor() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (url === 'media/category/config') return MOCK_CONFIG_RESPONSE as never
    if (url === 'media/category/presets') return MOCK_PRESETS_RESPONSE as never
    return { data: {} } as never
  })
  const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true, message: 'ok' } as never)
  const ui = render(
    <QueryClientProvider client={queryClient}>
      <CategoryYamlEditor />
    </QueryClientProvider>,
  )
  return { ...ui, queryClient, getSpy, putSpy }
}

describe('CategoryYamlEditor pure helpers', () => {
  it('parses and formats include / exclude expressions consistently', () => {
    expect(parseCategoryConditionExpr('16,99')).toEqual({ mode: 'include', values: ['16', '99'] })
    expect(parseCategoryConditionExpr('!JP,!CN,!TW')).toEqual({ mode: 'exclude', values: ['JP', 'CN', 'TW'] })
    expect(parseCategoryConditionExpr('!zh,cn')).toEqual({ mode: 'exclude', values: ['zh', 'cn'] })
    expect(formatCategoryConditionExpr('include', ['16', '99'])).toBe('16,99')
    expect(formatCategoryConditionExpr('exclude', ['JP', 'CN'])).toBe('!JP,!CN')
  })

  it('inserts new rules before the first fallback rule', () => {
    const existing: Array<{ id: string; name: string; conditions: Record<string, string> }> = [
      { id: '1', name: '日番', conditions: { genre_ids: '16' } },
      { id: '2', name: '欧美剧', conditions: {} },
    ]
    const next = insertRuleBeforeFallback(existing, { id: '3', name: '剧集/纪录片', conditions: {} })
    expect(next.map(r => r.name)).toEqual(['日番', '剧集/纪录片', '欧美剧'])
  })

  it('validates imported V2 YAML and round-trips serialized YAML', () => {
    const res = parseImportedCategoryYaml(
      "movie:\n  电影/华语电影:\n    original_language: zh,cn\n  电影/外语电影:\ntv:\n  动漫/日番:\n    genre_ids: '16'\n    origin_country: JP\n    custom_flag: yes\n",
    )
    expect(res.ok).toBe(true)
    if (!res.ok) return
    expect(res.draft.tv[0].name).toBe('动漫/日番')
    expect(res.draft.tv[0].conditions.custom_flag).toBe('yes')

    const dumped = serializeCategoryRulesToYaml(res.draft)
    expect(dumped).toContain('电影/华语电影')
    expect(dumped).toContain('动漫/日番')

    expect(parseImportedCategoryYaml('movie:\n  ../bad:\n    genre_ids: 16\n').ok).toBe(false)
  })
})

describe('CategoryYamlEditor visual interactions', () => {
  it('supports reordering, inserting before fallback, inline nested rename validation, chip include/exclude, and preserving advanced conditions', async () => {
    const { putSpy } = renderEditor()

    await waitFor(() => {
      expect(screen.getByText('日番')).toBeTruthy()
      expect(screen.getByText('欧美剧')).toBeTruthy()
    })

    // 1. 下移「日番」到「国产剧」之后
    fireEvent.click(screen.getByRole('button', { name: '下移分类 日番' }))
    expect(screen.getByTestId('category-rule-0')).toHaveTextContent('国产剧')
    expect(screen.getByTestId('category-rule-1')).toHaveTextContent('日番')

    // 2. 新增含 '/' 多级分类，必须自动插在兜底「欧美剧」之前
    fireEvent.change(screen.getByLabelText('新增二级分类名称'), { target: { value: '剧集/纪录片' } })
    fireEvent.click(screen.getByRole('button', { name: '添加' }))
    expect(screen.getByTestId('category-rule-2')).toHaveTextContent('剧集/纪录片')
    expect(screen.getByTestId('category-rule-3')).toHaveTextContent('欧美剧')

    // 3. 在自动展开的新增规则上：勾选类型「纪录片」、切换地区为排除并选「日本」、填写年份区间
    fireEvent.click(screen.getByRole('button', { name: '纪录片' }))
    fireEvent.click(screen.getByRole('button', { name: '日本' }))
    const countryModeGroup = screen.getByRole('radiogroup', { name: '出品国家 / 地区匹配模式' })
    fireEvent.click(countryModeGroup.querySelector('button:last-child')!)
    fireEvent.change(screen.getByLabelText('发行年份条件'), { target: { value: '2020-2026' } })

    // 4. 内联重命名：非法穿越名被拦截，合法多级路径提交成功
    fireEvent.click(screen.getByRole('button', { name: '编辑名称 剧集/纪录片' }))
    const renameInput = screen.getByLabelText('重命名分类 剧集/纪录片')
    fireEvent.change(renameInput, { target: { value: '../escape' } })
    fireEvent.click(screen.getByRole('button', { name: '确认重命名' }))
    expect(screen.getByText(/不能包含 \. 或 \.\. 路径段/)).toBeTruthy()

    fireEvent.change(renameInput, { target: { value: '剧集/深度/纪录片' } })
    fireEvent.click(screen.getByRole('button', { name: '确认重命名' }))
    expect(screen.getByText('剧集/深度/纪录片')).toBeTruthy()

    // 5. 展开原「日番」确认高级条件 adult=false 无损保留，并新增一条高级条件
    fireEvent.click(screen.getByRole('button', { name: '编辑条件 日番' }))
    fireEvent.click(screen.getByText('高级条件（TMDB 其他字段）'))
    expect(screen.getByLabelText('高级条件 adult')).toHaveValue('false')
    fireEvent.change(screen.getByLabelText('新增高级条件键名'), { target: { value: 'status' } })
    fireEvent.change(screen.getByLabelText('新增高级条件值'), { target: { value: 'Returning Series' } })
    fireEvent.click(screen.getByRole('button', { name: '添加字段' }))

    // 6. 保存分类走结构化 PUT media/category/config
    fireEvent.click(screen.getByRole('button', { name: /保存分类/ }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'media/category/config',
        expect.objectContaining({
          tv_rules: [
            { name: '国产剧', conditions: { origin_country: 'CN' } },
            { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP', adult: 'false', status: 'Returning Series' } },
            { name: '剧集/深度/纪录片', conditions: { genre_ids: '99', origin_country: '!JP', release_year: '2020-2026' } },
            { name: '欧美剧' },
          ],
        }),
      )
    })
  })

  it('supports importing V2 YAML via dialog and exporting YAML download', async () => {
    const createObjURL = vi.fn(() => 'blob:category-yaml')
    const revokeObjURL = vi.fn()
    Object.defineProperty(URL, 'createObjectURL', { value: createObjURL, configurable: true })
    Object.defineProperty(URL, 'revokeObjectURL', { value: revokeObjURL, configurable: true })
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})

    renderEditor()
    await waitFor(() => expect(screen.getByText('日番')).toBeTruthy())

    // 导入弹窗校验与载入
    fireEvent.click(screen.getByRole('button', { name: /导入 YAML/ }))
    const textarea = screen.getByLabelText('导入的 YAML 内容')
    fireEvent.change(textarea, {
      target: {
        value: "movie:\n  电影/国语:\n    original_language: zh\ntv:\n  动漫/新番:\n    genre_ids: '16'\n    origin_country: JP\n",
      },
    })
    expect(screen.getByText(/校验通过：共解析 1 条电影规则、1 条剧集规则/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: '导入到编辑器' }))

    await waitFor(() => {
      expect(screen.getByText('动漫/新番')).toBeTruthy()
    })

    // 导出触发下载
    fireEvent.click(screen.getByRole('button', { name: /导出 YAML/ }))
    expect(createObjURL).toHaveBeenCalledTimes(1)
    expect(clickSpy).toHaveBeenCalledTimes(1)
    expect(revokeObjURL).toHaveBeenCalledWith('blob:category-yaml')
  })

  it('supports switching builtin presets from presets catalog', async () => {
    renderEditor()
    await waitFor(() => expect(screen.getByText('国产剧')).toBeTruthy())

    // 点击「套用预设」打开菜单并选择「动漫精细」
    fireEvent.click(screen.getByRole('button', { name: /套用预设/ }))
    const animePresetItem = await screen.findByText('动漫精细')
    fireEvent.click(animePresetItem)

    await waitFor(() => {
      expect(screen.getByText('欧美动画')).toBeTruthy()
      expect(screen.getByText('未保存')).toBeTruthy()
    })
  })

  it('does not crash when sharing QueryClient with SettingsPage flat options cache and invalidates both subkeys on save', async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    // 预写入 SettingsPage 的扁平缓存以及历史旧根键异构数据，验证完全隔离不崩溃
    queryClient.setQueryData(['media', 'category', 'config', 'options'], {
      loaded: true,
      movie: ['动画电影', '外语电影'],
      tv: ['日番', '国产剧', '欧美剧'],
    })
    queryClient.setQueryData(['media', 'category', 'config'], {
      loaded: true,
      movie: ['动画电影'],
      tv: ['日番'],
    })

    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries')
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'media/category/config') return MOCK_CONFIG_RESPONSE as never
      if (url === 'media/category/presets') return MOCK_PRESETS_RESPONSE as never
      return { data: {} } as never
    })
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true, message: 'ok' } as never)

    render(
      <QueryClientProvider client={queryClient}>
        <CategoryYamlEditor />
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByText('日番')).toBeTruthy()
      expect(screen.getByText('国产剧')).toBeTruthy()
    })
    expect(getSpy.mock.calls.filter(([u]) => u === 'media/category/config')).toHaveLength(1)

    fireEvent.click(screen.getByRole('button', { name: /保存分类/ }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith('media/category/config', expect.any(Object))
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['media', 'category', 'config'] })
      // 未挂载的 options 子键被前缀失效标记为 stale/invalidated
      expect(queryClient.getQueryState(['media', 'category', 'config', 'options'])?.isInvalidated).toBe(true)
      // 已挂载的 editor 子键被前缀失效并立即触发第 2 次 refetch
      expect(getSpy.mock.calls.filter(([u]) => u === 'media/category/config').length).toBeGreaterThanOrEqual(2)
    })
    queryClient.clear()
  })

  it('allows switching to exclude mode before selecting chips or entering release years', async () => {
    const { putSpy } = renderEditor()
    await waitFor(() => expect(screen.getByText('欧美剧')).toBeTruthy())

    // 展开空条件兜底规则，先切到排除模式再选 Chip 与输入年份
    fireEvent.click(screen.getByRole('button', { name: '编辑条件 欧美剧' }))

    const countryModeGroup = screen.getByRole('radiogroup', { name: '出品国家 / 地区匹配模式' })
    fireEvent.click(countryModeGroup.querySelector('button:last-child')!)
    fireEvent.click(screen.getByRole('button', { name: '日本' }))

    const yearModeGroup = screen.getByRole('radiogroup', { name: '发行年份匹配模式' })
    fireEvent.click(yearModeGroup.querySelector('button:last-child')!)
    fireEvent.change(screen.getByLabelText('发行年份条件'), { target: { value: '2020-2026' } })

    fireEvent.click(screen.getByRole('button', { name: /保存分类/ }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'media/category/config',
        expect.objectContaining({
          tv_rules: expect.arrayContaining([
            {
              name: '欧美剧',
              conditions: { origin_country: '!JP', release_year: '!2020-2026' },
            },
          ]),
        }),
      )
    })
  })

  it('supports editing TMDB keywords and title regex conditions in visual builder', async () => {
    const { putSpy } = renderEditor()
    await waitFor(() => expect(screen.getByText('欧美剧')).toBeTruthy())

    fireEvent.click(screen.getByRole('button', { name: '编辑条件 欧美剧' }))

    const kwInput = screen.getByLabelText('TMDB 关键词条件')
    fireEvent.change(kwInput, { target: { value: 'tokusatsu' } })
    fireEvent.keyDown(kwInput, { key: 'Enter' })

    const titleInput = screen.getByLabelText('片名正则条件')
    fireEvent.change(titleInput, { target: { value: '演唱会|Live' } })

    fireEvent.click(screen.getByRole('button', { name: /保存分类/ }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'media/category/config',
        expect.objectContaining({
          tv_rules: expect.arrayContaining([
            {
              name: '欧美剧',
              conditions: { keywords: 'tokusatsu', title: '演唱会|Live' },
            },
          ]),
        }),
      )
    })
  })
})

describe('DirectoryCard dynamic category selector', () => {
  it('populates category suggestions from live category config including nested slash paths', () => {
    const onSave = vi.fn()
    render(
      <DirectoryCard
        directory={{
          name: '动漫整理',
          storage: 'local',
          download_path: '/downloads',
          media_type: '电视剧',
          media_category: '',
          library_storage: 'local',
          library_path: '/media',
        }}
        index={0}
        storages={[{ name: '本地存储', type: 'local' }]}
        categoryOptionsByType={{
          电影: ['电影/华语电影'],
          电视剧: ['动漫/日韩动漫', '剧集/华语剧集'],
        }}
        defaultExpanded
        onSave={onSave}
        onDelete={vi.fn()}
      />,
    )

    fireEvent.click(screen.getByRole('button', { name: '选择二级分类' }))
    expect(screen.getByRole('button', { name: '动漫/日韩动漫' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '剧集/华语剧集' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '电影/华语电影' })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: '动漫/日韩动漫' }))
    expect(screen.getByLabelText('限定二级分类')).toHaveValue('动漫/日韩动漫')
  })
})
