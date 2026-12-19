import { describe, expect, it } from 'vitest'
import { stripHtmlToPlainText } from './plainText'

describe('stripHtmlToPlainText', () => {
  it('清洗 AniList 简介中的斜体、粗体、链接、换行标签与常见实体', () => {
    expect(
      stripHtmlToPlainText(
        '<i>Cyberpunk: Edgerunners 2</i> pulls you back into Night City, where lives become entangled to the extreme.',
      ),
    ).toBe('Cyberpunk: Edgerunners 2 pulls you back into Night City, where lives become entangled to the extreme.')

    expect(
      stripHtmlToPlainText(
        '<p><b>Bold</b> &amp; <em>italic</em> <a href="https://anilist.co/anime/1?a=1&b=2" target="_blank">link</a></p><br><br>&quot;Night City&quot; &#039;2077&#39;',
      ),
    ).toBe('Bold & italic link "Night City" \'2077\'')
  })

  it('处理嵌套、大小写标签、二次编码标签以及 script/style/注释', () => {
    expect(stripHtmlToPlainText('<DIV><B><I>Nested</I></B><BR />Line 2</DIV>')).toBe('Nested Line 2')
    expect(stripHtmlToPlainText('&lt;i&gt;Title&lt;/i&gt;&lt;br&gt;&lt;b&gt;Sub&lt;/b&gt;')).toBe('Title Sub')
    expect(stripHtmlToPlainText('Start<!-- hidden --><script>alert(1)</script><style>p{}</style>End')).toBe(
      'Start End',
    )
  })

  it('对纯文本、数学比较式与非 HTML 中文尖括号零误伤', () => {
    expect(stripHtmlToPlainText('评分 1 < 2 且 a<b && c>d，保留 <普通非标签文本> 与 《剧场版》')).toBe(
      '评分 1 < 2 且 a<b && c>d，保留 <普通非标签文本> 与 《剧场版》',
    )
    expect(stripHtmlToPlainText('1 &lt; 2 &amp;&amp; &lt;普通非标签文本&gt;')).toBe('1 < 2 && <普通非标签文本>')
    expect(stripHtmlToPlainText('')).toBe('')
    expect(stripHtmlToPlainText(null)).toBe('')
    expect(stripHtmlToPlainText(undefined)).toBe('')
  })
})
