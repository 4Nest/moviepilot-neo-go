import fs from 'node:fs'
import path from 'node:path'
import { describe, expect, it } from 'vitest'

describe('Desktop scrollbar-gutter and Radix scroll-lock coordination', () => {
  it('keeps viewport scrollbar visible and neutralizes double compensation on body[data-scroll-locked] when scrollbar-gutter: stable is active', () => {
    const tokensPath = path.resolve(__dirname, '../tokens.css')
    const css = fs.readFileSync(tokensPath, 'utf8')

    expect(css).toContain('scrollbar-gutter: stable;')
    expect(css).toMatch(
      /@media\s*\(min-width:\s*960px\)\s*\{[\s\S]*html\s+body\[data-scroll-locked\]\s*\{[\s\S]*overflow:\s*visible\s*!important;[\s\S]*margin-right:\s*0\s*!important;[\s\S]*padding-right:\s*0\s*!important;[\s\S]*--removed-body-scroll-bar-size:\s*0px\s*!important;/,
    )
  })
})
