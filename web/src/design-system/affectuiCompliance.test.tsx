import fs from 'node:fs'
import path from 'node:path'
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render } from '@testing-library/react'
import {
  Avatar,
  Badge,
  Button,
  Card,
  CardContent,
  CardHeader,
  Checkbox,
  EmptyState,
  GridBackground,
  Kbd,
  NumberTicker,
  ProgressTracker,
  ShimmerText,
  Skeleton,
  Spinner,
  Switch,
  TagInput,
  TextReveal,
  ThinkingLoader,
  ToolCallCard,
} from '@/design-system'

afterEach(() => cleanup())

const REQUIRED_AUI_TOKENS = [
  '--aui-font',
  '--aui-font-mono',
  '--aui-radius-sm',
  '--aui-radius',
  '--aui-radius-lg',
  '--aui-ink',
  '--aui-muted',
  '--aui-placeholder',
  '--aui-surface',
  '--aui-subtle',
  '--aui-overlay',
  '--aui-border',
  '--aui-border-strong',
  '--aui-primary',
  '--aui-on-primary',
  '--aui-focus',
  '--aui-danger',
  '--aui-danger-soft',
  '--aui-warning',
  '--aui-warning-soft',
  '--aui-success',
  '--aui-success-soft',
  '--aui-info',
  '--aui-info-soft',
  '--aui-blue',
  '--aui-green',
  '--aui-amber',
  '--aui-orange',
  '--aui-red',
  '--aui-pink',
  '--aui-purple',
  '--aui-teal',
  '--aui-cyan',
  '--aui-shadow-card',
  '--aui-shadow-popover',
  '--aui-ease',
]

function walkFiles(dir: string, exts: RegExp): string[] {
  const out: string[] = []
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) {
      out.push(...walkFiles(full, exts))
    } else if (exts.test(entry.name)) {
      out.push(full)
    }
  }
  return out
}

describe('affectUI 全站统一合规与 checklist 门禁', () => {
  const srcRoot = path.resolve(__dirname, '..')
  const uiDir = path.join(srcRoot, 'components/ui')

  it('全部 75 项 affectUI 开源 Clean 物料已完整落盘且 100% 在业务或设计系统中被引用', () => {
    const uiFiles = fs
      .readdirSync(uiDir)
      .filter(f => f.endsWith('.tsx'))
      .sort()
    expect(uiFiles).toHaveLength(75)

    const auiBarrel = fs.readFileSync(path.join(srcRoot, 'design-system/affectui.ts'), 'utf8')
    const aliasMap = new Map<string, string[]>()
    for (const m of auiBarrel.matchAll(/(\w+)\s+as\s+(\w+)/g)) {
      const list = aliasMap.get(m[1]) ?? []
      list.push(m[2])
      aliasMap.set(m[1], list)
    }

    const bizFiles = walkFiles(srcRoot, /\.(ts|tsx)$/).filter(
      f =>
        !f.startsWith(uiDir) &&
        !f.endsWith('affectui.ts') &&
        !f.endsWith('.test.ts') &&
        !f.endsWith('.test.tsx') &&
        !f.endsWith('.spec.ts') &&
        !f.endsWith('.spec.tsx'),
    )
    const bizConcat = bizFiles.map(f => fs.readFileSync(f, 'utf8')).join('\n')

    const unused: string[] = []
    for (const file of uiFiles) {
      const slug = file.replace(/\.tsx$/, '')
      const raw = fs.readFileSync(path.join(uiDir, file), 'utf8')
      const exports = Array.from(raw.matchAll(/export (?:function|const) (\w+)/g), m => m[1])
      let found = bizConcat.includes(`components/ui/${slug}`)
      if (!found) {
        for (const exp of exports) {
          const candidates = [exp, ...(aliasMap.get(exp) ?? [])]
          if (candidates.some(name => new RegExp(`\\b${name}\\b`).test(bizConcat))) {
            found = true
            break
          }
        }
      }
      if (!found) unused.push(file)
    }
    expect(unused).toEqual([])
  })

  it('tokens.css 完整定义 36 项 --aui-* 设计令牌（暗色与亮色双覆盖）且零野生动画/密钥/Demo 泄露', () => {
    const tokensCss = fs.readFileSync(path.join(srcRoot, 'design-system/tokens.css'), 'utf8')
    for (const token of REQUIRED_AUI_TOKENS) {
      expect(tokensCss, `缺少令牌 ${token}`).toContain(`${token}:`)
    }
    // 亮色块独立覆盖核心前景色与调色板
    const lightBlock = tokensCss.slice(tokensCss.indexOf('html.light {'))
    for (const colorToken of [
      '--aui-ink',
      '--aui-surface',
      '--aui-primary',
      '--aui-focus',
      '--aui-danger',
      '--aui-success',
      '--aui-blue',
      '--aui-purple',
    ]) {
      expect(lightBlock, `亮色主题缺少 ${colorToken}`).toContain(`${colorToken}:`)
    }

    const bizFiles = walkFiles(srcRoot, /\.(ts|tsx)$/).filter(
      f => !f.startsWith(uiDir) && !/\.(test|spec)\./.test(f),
    )

    const spinHits: string[] = []
    const pulseHits: string[] = []
    const demoHits: string[] = []
    const keyHits: string[] = []
    const demoRe =
      /Searching the web|Reading sources|Draft a short update|Launch the new pricing page|Compare five competitors|Report on LLM API|Acme/
    const keyRe = /aui_[A-Za-z0-9]{8,}/

    for (const file of bizFiles) {
      const rel = path.relative(srcRoot, file)
      const content = fs.readFileSync(file, 'utf8')
      if (!rel.endsWith('Primitives.tsx') && /\banimate-spin\b/.test(content)) spinHits.push(rel)
      if (/\banimate-pulse\b/.test(content)) pulseHits.push(rel)
      if (demoRe.test(content)) demoHits.push(rel)
      if (keyRe.test(content)) keyHits.push(rel)
    }

    expect(spinHits).toEqual([])
    expect(pulseHits).toEqual([])
    expect(demoHits).toEqual([])
    expect(keyHits).toEqual([])
  })

  it('核心 affectUI Clean 原语、动效与插件组件在 jsdom 双主题下稳定挂载渲染', () => {
    const { container } = render(
      <div className="dark" data-theme="dark">
        <GridBackground />
        <TextReveal text="MoviePilot Neo" />
        <Card>
          <CardHeader title="合规冒烟卡片" action={<Badge tone="ok" live>在线</Badge>} />
          <CardContent>
            <Avatar name="MP" />
            <Button variant="primary">执行</Button>
            <Switch checked onCheckedChange={() => {}} aria-label="测试开关" />
            <Checkbox checked onCheckedChange={() => {}} aria-label="测试复选" />
            <TagInput value={['4K', 'HDR']} onChange={() => {}} aria-label="标签" />
            <Kbd keys={['mod', 'K']} />
            <Spinner size={14} />
            <Skeleton className="h-4 w-24" />
            <ShimmerText>正在同步</ShimmerText>
            <NumberTicker value={128} />
            <ThinkingLoader phases={['正在解析']} />
            <ToolCallCard name="probe" status="success" summary="200 OK" />
            <ProgressTracker steps={[{ id: '1', label: '步骤一', done: true }]} />
            <EmptyState title="暂无内容" description="等待任务触发" />
          </CardContent>
        </Card>
      </div>,
    )
    expect(container.querySelector('.ui-crdc')).toBeTruthy()
    expect(container.querySelector('.ui-buttonc')).toBeTruthy()
    expect(container.querySelector('.mp-btn[data-mp-variant="primary"][data-mp-size="md"]')).toBeTruthy()
    expect(container.querySelector('.ui-swc')).toBeTruthy()
    expect(container.querySelector('.ui-chkc')).toBeTruthy()

    const tokensCss = fs.readFileSync(path.join(srcRoot, 'design-system/tokens.css'), 'utf8')
    expect(tokensCss).toContain('.mp-btn.ui-buttonc .ui-buttonc__label')
    expect(tokensCss).toContain('.mp-btn.ui-buttonc[data-mp-icon-only="true"]')
    expect(tokensCss).toContain('@media (pointer: coarse), (max-width: 767px)')
  })
})
