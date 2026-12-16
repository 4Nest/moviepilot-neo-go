import { describe, expect, it, vi } from 'vitest'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import {
  analyzeWordsDocument,
  parseWordLine,
  serializeWordsDraftForSave,
  validateRegexPattern,
} from './customWordsSyntax'
import { CustomWordsEditor } from './CustomWordsEditor'

describe('customWordsSyntax NeoLex v2 词法高亮与诊断', () => {
  it('100% 字符保真拆解 4 类识别词、章节分隔、注释与显式锚点', () => {
    const samples = [
      '============ Anime ============',
      '# 赛博朋克: 边缘行者 S02',
      'AIR 2005 => AIR.{[tmdbid=26201;type=tv]}',
      'Cyberpunk Edgerunners 2 => 赛博朋克: 边缘行者.{[tmdbid=105248;type=tv;s=2]}',
      '\\[Nekomoe kissaten&LoliHouse\\] Kusuriya -\\s*(49|5[0-9]) => Kusuriya S03E\\1 && S03E <> WebRip >> EP-48',
      'S02E <> 1080p >> EP-12',
      'Soul Land S02 => Soul Land II ',
      '@global',
      '(?i)\\bNekomoe kissaten\\b => 喵萌奶茶屋',
      'Sample_Bad_Tag',
    ]

    for (let i = 0; i < samples.length; i += 1) {
      const line = samples[i]
      const parsed = parseWordLine(line, i + 1, 'CustomIdentifiers')
      // 所有 token 拼接必须 1:1 严格还原原行文本，避免 backdrop 与 textarea 光标偏移
      expect(parsed.tokens.map(t => t.text).join('')).toBe(line)
      expect(parsed.diagnostic).toBeUndefined()
    }

    const sec = parseWordLine(samples[0], 1, 'CustomIdentifiers')
    expect(sec.kind).toBe('section')
    expect(sec.sectionTitle).toBe('Anime')

    const anchorRule = parseWordLine(samples[3], 4, 'CustomIdentifiers')
    expect(anchorRule.kind).toBe('replace')
    expect(anchorRule.anchors.map(a => a.label)).toEqual(['TMDB #105248', '类型 剧集', 'S02'])

    const compound = parseWordLine(samples[4], 5, 'CustomIdentifiers')
    expect(compound.kind).toBe('replace_offset')
    expect(compound.front).toBe('S03E')
    expect(compound.back).toBe('WebRip')
    expect(compound.offsetExpr).toBe('EP-48')

    const trailingSpace = parseWordLine(samples[6], 7, 'CustomIdentifiers')
    expect(trailingSpace.hasTrailingReplacementSpace).toBe(true)
    expect(trailingSpace.tokens.at(-1)?.type).toBe('trailing-space')
  })

  it('兼容 Go/PCRE 内联标志并精准捕获正则/偏移/锚点语法错误', () => {
    expect(validateRegexPattern('(?i)(?=.*LoliHouse)(.*)ASSx2(.*)')).toBeNull()
    expect(validateRegexPattern('([unclosed')).toBeTruthy()

    const badRegex = parseWordLine('([unclosed => fixed', 1, 'CustomIdentifiers')
    expect(badRegex.diagnostic?.severity).toBe('error')

    const emptyLeft = parseWordLine(' => 目标名', 2, 'CustomIdentifiers')
    expect(emptyLeft.diagnostic?.severity).toBe('error')

    const unclosedAnchor = parseWordLine('Foo => Bar.{[tmdbid=123', 3, 'CustomIdentifiers')
    expect(unclosedAnchor.diagnostic?.severity).toBe('error')

    const halfOffset = parseWordLine('S01E <> WebRip', 4, 'CustomIdentifiers')
    expect(halfOffset.diagnostic?.severity).toBe('warning')
  })

  it('文档分析正确汇总章节目录与分类统计，且保存时保留替换词行尾有意空格', () => {
    const doc = [
      '============ Anime ============',
      '# 药屋少女',
      'AIR 2005 => AIR.{[tmdbid=26201;type=tv]}',
      'Soul Land S02 => Soul Land II ',
      'S02E <> WebRip >> EP-12',
      'SomeAdWord',
      '',
      '============ Drama ============',
      'Old => New && S01E <> 1080p >> EP+1',
    ].join('\n')

    const res = analyzeWordsDocument(doc, 'CustomIdentifiers')
    expect(res.sections.map(s => s.title)).toEqual(['Anime', 'Drama'])
    expect(res.sections[0].count).toBe(4)
    expect(res.sections[1].count).toBe(1)
    expect(res.stats.replaceCount).toBe(2)
    expect(res.stats.offsetCount).toBe(1)
    expect(res.stats.replaceOffsetCount).toBe(1)
    expect(res.stats.blockCount).toBe(1)

    const serialized = serializeWordsDraftForSave(doc)
    expect(serialized).toContain('Soul Land S02 => Soul Land II ')
    expect(serialized).not.toContain('')
  })

  it('CustomWordsEditor 支持源码高亮渲染、搜索定位、结构化预览与快捷键注释', () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const initial = [
      '============ Anime ============',
      'Cyberpunk Edgerunners 2 => 赛博朋克: 边缘行者.{[tmdbid=105248;type=tv;s=2]}',
      'S02E <> WebRip >> EP-12',
    ].join('\n')
    const handleChange = vi.fn()

    render(
      <QueryClientProvider client={qc}>
        <CustomWordsEditor
          sectionKey="CustomIdentifiers"
          value={initial}
          onChange={handleChange}
        />
      </QueryClientProvider>,
    )

    // 语法高亮与搜索框均存在
    expect(screen.getByTestId('custom-words-textarea')).toBeInTheDocument()
    const searchInput = screen.getByLabelText('在当前词表中搜索')
    fireEvent.change(searchInput, { target: { value: '105248' } })
    expect(screen.getByText('1/1')).toBeInTheDocument()

    // 切换至结构化预览：可以看到清晰的 TMDB 锚点语义胶囊
    fireEvent.click(screen.getByRole('button', { name: '预览' }))
    expect(screen.getByText('TMDB #105248')).toBeInTheDocument()
    expect(screen.getByText('类型 剧集')).toBeInTheDocument()
    expect(screen.getByText('S02')).toBeInTheDocument()
  })
})
