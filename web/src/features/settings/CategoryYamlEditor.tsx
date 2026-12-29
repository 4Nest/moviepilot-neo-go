import { useEffect, useMemo, useState } from 'react'
import yaml from 'js-yaml'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDown,
  ArrowUp,
  Check,
  ChevronDown,
  ChevronRight,
  Download,
  Folder,
  FolderOpen,
  FolderTree,
  HelpCircle,
  Pencil,
  Plus,
  Save,
  SlidersHorizontal,
  Sparkles,
  Trash2,
  Upload,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  ChoiceChip,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Dropzone,
  Input,
  Label,
  Popover,
  PopoverContent,
  PopoverTrigger,
  SegmentedControl,
  TagInput,
  Textarea,
  TipsPanel,
  TreeView,
  toast,
  type TreeNode,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'

export interface CategoryRulePayload {
  name: string
  conditions?: Record<string, string>
}

export interface CategoryRuleItem {
  id: string
  name: string
  conditions: Record<string, string>
}

export interface CategoryConfigDraft {
  movie: CategoryRuleItem[]
  tv: CategoryRuleItem[]
}

export interface CategoryOptionMeta {
  value: string
  label: string
  hint?: string
}

export interface CategoryPresetMeta {
  id: string
  name: string
  description: string
  config: {
    movie: CategoryRulePayload[]
    tv: CategoryRulePayload[]
  }
}

export interface CategoryMetadataCatalog {
  presets: CategoryPresetMeta[]
  movie_genres: CategoryOptionMeta[]
  tv_genres: CategoryOptionMeta[]
  countries: CategoryOptionMeta[]
  languages: CategoryOptionMeta[]
}

export type CategorySourceKind = 'db' | 'migrated_yaml' | 'builtin'

const MAX_CATEGORY_PATH_DEPTH = 4
const CONDITION_KEY_RE = /^[A-Za-z][A-Za-z0-9_]*$/

const FALLBACK_METADATA: CategoryMetadataCatalog = {
  presets: [
    {
      id: 'standard',
      name: '标准默认',
      description: '通用影视库推荐配置，内置动画电影、华语/外语电影、国漫、日番、欧美漫、纪录片、综艺与中/日韩/欧美剧',
      config: {
        movie: [
          { name: '动画电影', conditions: { genre_ids: '16' } },
          { name: '华语电影', conditions: { original_language: 'zh,cn,bo,za' } },
          { name: '现场', conditions: { genre_ids: '10402' } },
          { name: '外语电影' },
        ],
        tv: [
          { name: '国漫', conditions: { genre_ids: '16', origin_country: 'CN,TW,HK' } },
          { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP' } },
          { name: '欧美漫', conditions: { genre_ids: '16', origin_country: 'US,FR,GB,DE,ES,IT,NL,PT,RU,UK' } },
          { name: '纪录片', conditions: { genre_ids: '99' } },
          { name: '综艺', conditions: { genre_ids: '10764,10767' } },
          { name: '国产剧', conditions: { origin_country: 'CN,TW,HK' } },
          { name: '日韩剧', conditions: { origin_country: 'JP,KP,KR,TH,IN,SG' } },
          { name: '欧美剧' },
        ],
      },
    },
    {
      id: 'anime',
      name: '动漫精细',
      description: '细化区分日本剧场版、国产/欧美动画电影以及日番、国漫、欧美动画，适合重度动漫收藏库',
      config: {
        movie: [
          { name: '日本剧场版', conditions: { genre_ids: '16', original_language: 'ja' } },
          { name: '国产动画电影', conditions: { genre_ids: '16', original_language: 'zh,cn' } },
          { name: '欧美动画电影', conditions: { genre_ids: '16', original_language: '!ja,!zh,!cn' } },
          { name: '华语电影', conditions: { original_language: 'zh,cn,bo,za' } },
          { name: '外语电影' },
        ],
        tv: [
          { name: '日番', conditions: { genre_ids: '16', origin_country: 'JP' } },
          { name: '国漫', conditions: { genre_ids: '16', origin_country: 'CN,TW,HK' } },
          { name: '欧美动画', conditions: { genre_ids: '16', origin_country: '!JP,!CN,!TW,!HK' } },
          { name: '纪录片', conditions: { genre_ids: '99' } },
          { name: '综艺', conditions: { genre_ids: '10764,10767' } },
          { name: '日韩剧', conditions: { origin_country: 'JP,KP,KR' } },
          { name: '国产剧', conditions: { origin_country: 'CN,TW,HK' } },
          { name: '欧美剧' },
        ],
      },
    },
  ],
  movie_genres: [
    { value: '16', label: '动画' },
    { value: '28', label: '动作' },
    { value: '12', label: '冒险' },
    { value: '35', label: '喜剧' },
    { value: '80', label: '犯罪' },
    { value: '99', label: '纪录片' },
    { value: '18', label: '剧情' },
    { value: '10751', label: '家庭' },
    { value: '14', label: '奇幻' },
    { value: '36', label: '历史' },
    { value: '27', label: '恐怖' },
    { value: '10402', label: '音乐 / 现场' },
    { value: '9648', label: '悬疑' },
    { value: '10749', label: '爱情' },
    { value: '878', label: '科幻' },
    { value: '53', label: '惊悚' },
    { value: '10752', label: '战争' },
    { value: '37', label: '西部' },
  ],
  tv_genres: [
    { value: '16', label: '动画' },
    { value: '99', label: '纪录片' },
    { value: '10764', label: '真人秀 / 综艺' },
    { value: '10767', label: '脱口秀 / 综艺' },
    { value: '10759', label: '动作冒险' },
    { value: '35', label: '喜剧' },
    { value: '80', label: '犯罪' },
    { value: '18', label: '剧情' },
    { value: '10751', label: '家庭' },
    { value: '10762', label: '儿童' },
    { value: '9648', label: '悬疑' },
    { value: '10763', label: '新闻' },
    { value: '10765', label: '科幻奇幻' },
    { value: '10766', label: '肥皂剧' },
    { value: '10768', label: '战争政治' },
    { value: '37', label: '西部' },
  ],
  countries: [
    { value: 'CN', label: '中国大陆' },
    { value: 'HK', label: '中国香港' },
    { value: 'TW', label: '中国台湾' },
    { value: 'JP', label: '日本' },
    { value: 'KR', label: '韩国' },
    { value: 'KP', label: '朝鲜' },
    { value: 'US', label: '美国' },
    { value: 'GB', label: '英国' },
    { value: 'UK', label: '英国 (UK)' },
    { value: 'FR', label: '法国' },
    { value: 'DE', label: '德国' },
    { value: 'CA', label: '加拿大' },
    { value: 'AU', label: '澳大利亚' },
    { value: 'ES', label: '西班牙' },
    { value: 'IT', label: '意大利' },
    { value: 'RU', label: '俄罗斯' },
    { value: 'TH', label: '泰国' },
    { value: 'IN', label: '印度' },
    { value: 'SG', label: '新加坡' },
  ],
  languages: [
    { value: 'zh', label: '中文 (zh)' },
    { value: 'cn', label: '粤语 / 汉语 (cn)' },
    { value: 'bo', label: '藏语 (bo)' },
    { value: 'za', label: '壮语 (za)' },
    { value: 'ja', label: '日语 (ja)' },
    { value: 'ko', label: '韩语 (ko)' },
    { value: 'en', label: '英语 (en)' },
    { value: 'fr', label: '法语 (fr)' },
    { value: 'de', label: '德语 (de)' },
    { value: 'es', label: '西班牙语 (es)' },
    { value: 'it', label: '意大利语 (it)' },
    { value: 'ru', label: '俄语 (ru)' },
    { value: 'th', label: '泰语 (th)' },
    { value: 'hi', label: '印地语 (hi)' },
  ],
}

let ruleIdSeq = 0
function nextRuleId(prefix = 'cat'): string {
  ruleIdSeq += 1
  return `${prefix}-${ruleIdSeq}-${Date.now().toString(36)}`
}

export function validateCategoryName(raw: string): string | null {
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i)
    if (code < 0x20 || code === 0x7f) return '分类名称不能包含控制字符'
  }
  const trimmed = raw.trim()
  if (!trimmed) return '分类名称不能为空'
  if (trimmed.includes('\\')) return '分类名称不能包含反斜杠 \\'
  if (trimmed.startsWith('/') || trimmed.endsWith('/')) return '分类名称不能以 / 开头或结尾'
  const segs = trimmed.split('/')
  if (segs.length > MAX_CATEGORY_PATH_DEPTH) return `分类路径嵌套层级不能超过 ${MAX_CATEGORY_PATH_DEPTH} 级`
  for (const seg of segs) {
    if (!seg.trim()) return '分类名称不能包含空路径段'
    if (seg !== seg.trim()) return '分类路径段首尾不能包含空白字符'
    if (seg === '.' || seg === '..' || seg.replace(/\./g, '') === '') return '分类名称不能包含 . 或 .. 路径段'
    if (/[:*?"<>|]/.test(seg)) return '分类名称包含非法路径字符'
  }
  return null
}

export function parseCategoryConditionExpr(expr?: string): { mode: 'include' | 'exclude'; values: string[] } {
  const trimmed = String(expr ?? '').trim()
  if (!trimmed) return { mode: 'include', values: [] }
  const wholeNeg = trimmed.startsWith('!')
  const body = wholeNeg ? trimmed.slice(1) : trimmed
  const parts = body
    .split(',')
    .map(p => p.trim())
    .filter(Boolean)
  if (parts.length === 0) return { mode: 'include', values: [] }

  const allExplicitNeg = !wholeNeg && parts.every(p => p.startsWith('!'))
  const mode: 'include' | 'exclude' = wholeNeg || allExplicitNeg ? 'exclude' : 'include'
  const seen = new Set<string>()
  const values: string[] = []
  for (const p of parts) {
    const clean = p.replace(/^!+/, '').trim()
    if (!clean) continue
    const key = clean.toUpperCase()
    if (seen.has(key)) continue
    seen.add(key)
    values.push(clean)
  }
  return { mode, values }
}

export function formatCategoryConditionExpr(mode: 'include' | 'exclude', values: string[]): string {
  const seen = new Set<string>()
  const clean: string[] = []
  for (const raw of values) {
    const tok = raw.replace(/^!+/, '').trim()
    if (!tok) continue
    const key = tok.toUpperCase()
    if (seen.has(key)) continue
    seen.add(key)
    clean.push(tok)
  }
  if (clean.length === 0) return ''
  if (mode === 'exclude') {
    return clean.map(v => `!${v}`).join(',')
  }
  return clean.join(',')
}

export function isFallbackCategoryRule(rule: Pick<CategoryRuleItem, 'conditions'>): boolean {
  return Object.values(rule.conditions || {}).every(v => !String(v ?? '').trim())
}

/** 新增分类默认插入到当前分区首个兜底规则之前（无兜底规则时追加末尾），避免新规则永远落空。 */
export function insertRuleBeforeFallback(rules: CategoryRuleItem[], nextRule: CategoryRuleItem): CategoryRuleItem[] {
  const fallbackIdx = rules.findIndex(r => isFallbackCategoryRule(r))
  if (fallbackIdx < 0) return [...rules, nextRule]
  return [...rules.slice(0, fallbackIdx), nextRule, ...rules.slice(fallbackIdx)]
}

function normalizeConditionMap(raw: unknown): Record<string, string> {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {}
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    const key = k.trim()
    if (!key) continue
    if (Array.isArray(v)) {
      const joined = v
        .map(it => String(it ?? '').trim())
        .filter(Boolean)
        .join(',')
      if (joined) out[key] = joined
    } else if (v !== null && v !== undefined) {
      const s = String(v).trim()
      if (s) out[key] = s
    }
  }
  return out
}

function toRuleItems(list: CategoryRulePayload[], prefix: string): CategoryRuleItem[] {
  return list
    .filter(item => item && typeof item.name === 'string' && item.name.trim())
    .map(item => ({
      id: nextRuleId(prefix),
      name: item.name.trim(),
      conditions: normalizeConditionMap(item.conditions),
    }))
}

function toPayload(draft: CategoryConfigDraft): { movie_rules: CategoryRulePayload[]; tv_rules: CategoryRulePayload[] } {
  const mapList = (items: CategoryRuleItem[]): CategoryRulePayload[] =>
    items.map(item => {
      const conds = normalizeConditionMap(item.conditions)
      return Object.keys(conds).length > 0 ? { name: item.name.trim(), conditions: conds } : { name: item.name.trim() }
    })
  return {
    movie_rules: mapList(draft.movie),
    tv_rules: mapList(draft.tv),
  }
}

function serializeComparable(draft: CategoryConfigDraft): string {
  return JSON.stringify(toPayload(draft))
}

export function parseImportedCategoryYaml(
  raw: string,
): { ok: true; draft: CategoryConfigDraft } | { ok: false; error: string } {
  const trimmed = raw.trim()
  if (!trimmed) return { ok: false, error: 'YAML 内容不能为空' }
  try {
    const doc = yaml.load(trimmed)
    if (!doc || typeof doc !== 'object' || Array.isArray(doc)) {
      return { ok: false, error: 'YAML 顶层必须为包含 movie 或 tv 的映射对象' }
    }
    const obj = doc as Record<string, unknown>
    for (const topKey of Object.keys(obj)) {
      if (topKey !== 'movie' && topKey !== 'tv') {
        return { ok: false, error: `不支持的顶层键「${topKey}」（仅允许 movie 和 tv）` }
      }
    }
    if (!('movie' in obj) && !('tv' in obj)) {
      return { ok: false, error: '顶层必须至少包含 movie 或 tv 节点' }
    }

    const parseSec = (secName: 'movie' | 'tv', secVal: unknown): CategoryRuleItem[] => {
      if (secVal === undefined || secVal === null) return []
      if (typeof secVal !== 'object' || Array.isArray(secVal)) {
        throw new Error(`节点 ${secName} 必须为 YAML 映射`)
      }
      const items: CategoryRuleItem[] = []
      const seen = new Set<string>()
      for (const [rawName, rawCond] of Object.entries(secVal as Record<string, unknown>)) {
        const nameErr = validateCategoryName(rawName)
        if (nameErr) throw new Error(`${secName} 下分类「${rawName}」无效：${nameErr}`)
        const cleanName = rawName.trim()
        if (seen.has(cleanName)) throw new Error(`${secName} 下存在重复分类「${cleanName}」`)
        seen.add(cleanName)
        if (rawCond !== null && rawCond !== undefined && (typeof rawCond !== 'object' || Array.isArray(rawCond))) {
          throw new Error(`分类「${cleanName}」的条件必须为 YAML 映射或留空`)
        }
        const conds: Record<string, string> = {}
        if (rawCond && typeof rawCond === 'object') {
          for (const [ck, cv] of Object.entries(rawCond as Record<string, unknown>)) {
            const key = ck.trim()
            if (!CONDITION_KEY_RE.test(key)) {
              throw new Error(`分类「${cleanName}」包含非法条件键「${key}」`)
            }
            if (cv === null || cv === undefined) continue
            if (Array.isArray(cv)) {
              const joined = cv
                .map(x => {
                  if (typeof x === 'object' && x !== null) {
                    throw new Error(`分类「${cleanName}」条件「${key}」的列表元素必须为标量`)
                  }
                  return String(x).trim()
                })
                .filter(Boolean)
                .join(',')
              if (joined) conds[key] = joined
            } else if (typeof cv === 'object') {
              throw new Error(`分类「${cleanName}」条件「${key}」不能为嵌套对象`)
            } else {
              const s = String(cv).trim()
              if (s) conds[key] = s
            }
          }
        }
        items.push({ id: nextRuleId(secName), name: cleanName, conditions: conds })
      }
      return items
    }

    const movie = parseSec('movie', obj.movie)
    const tv = parseSec('tv', obj.tv)
    if (movie.length + tv.length === 0) {
      return { ok: false, error: '至少需要包含 1 个二级分类规则' }
    }
    return { ok: true, draft: { movie, tv } }
  } catch (err) {
    return { ok: false, error: err instanceof Error ? err.message : 'YAML 解析失败' }
  }
}

export function serializeCategoryRulesToYaml(draft: CategoryConfigDraft): string {
  const buildSection = (items: CategoryRuleItem[]) => {
    const map: Record<string, Record<string, string> | null> = {}
    for (const item of items) {
      const conds = normalizeConditionMap(item.conditions)
      map[item.name] = Object.keys(conds).length > 0 ? conds : null
    }
    return map
  }
  const doc: Record<string, unknown> = {}
  if (draft.movie.length > 0 || draft.tv.length === 0) doc.movie = buildSection(draft.movie)
  if (draft.tv.length > 0 || draft.movie.length === 0) doc.tv = buildSection(draft.tv)
  return yaml.dump(doc, { lineWidth: 120, noRefs: true, forceQuotes: false })
}

function normalizeConfigApiResponse(rawRes: any): { draft: CategoryConfigDraft; source: CategorySourceKind } {
  const data = rawRes && typeof rawRes === 'object' && 'data' in rawRes ? rawRes.data : rawRes
  const rawSource = String(data?.source || 'builtin')
  const source: CategorySourceKind =
    rawSource === 'db' || rawSource === 'migrated_yaml' || rawSource === 'builtin' ? rawSource : 'builtin'

  if (Array.isArray(data?.movie_rules) || Array.isArray(data?.tv_rules)) {
    return {
      source,
      draft: {
        movie: toRuleItems(Array.isArray(data?.movie_rules) ? data.movie_rules : [], 'movie'),
        tv: toRuleItems(Array.isArray(data?.tv_rules) ? data.tv_rules : [], 'tv'),
      },
    }
  }

  // 兼容旧结构 { movie: Record, tv: Record, movie_order, tv_order }
  if ((data?.movie && typeof data.movie === 'object') || (data?.tv && typeof data.tv === 'object')) {
    const extract = (secMap: any, order: any, prefix: string): CategoryRuleItem[] => {
      if (!secMap || typeof secMap !== 'object') return []
      const keys: string[] = Array.isArray(order) && order.length > 0 ? order.map(String) : Object.keys(secMap)
      return keys
        .filter(k => Boolean(k) && k in secMap)
        .map(k => ({
          id: nextRuleId(prefix),
          name: k,
          conditions: normalizeConditionMap(secMap[k]),
        }))
    }
    return {
      source,
      draft: {
        movie: extract(data.movie, data.movie_order, 'movie'),
        tv: extract(data.tv, data.tv_order, 'tv'),
      },
    }
  }

  // 兼容极老 mock 直接返回 { content: 'tv: ...' }
  if (typeof data?.content === 'string' && data.content.trim()) {
    const parsed = parseImportedCategoryYaml(data.content)
    if (parsed.ok) return { source, draft: parsed.draft }
  }

  const defPreset = FALLBACK_METADATA.presets[0].config
  return {
    source: 'builtin',
    draft: {
      movie: toRuleItems(defPreset.movie, 'movie'),
      tv: toRuleItems(defPreset.tv, 'tv'),
    },
  }
}

function getStandardKeysForSection(section: 'movie' | 'tv'): Set<string> {
  return new Set(
    section === 'tv'
      ? ['genre_ids', 'origin_country', 'original_language', 'release_year', 'keywords', 'title']
      : ['genre_ids', 'production_countries', 'original_language', 'release_year', 'keywords', 'title'],
  )
}

function formatRuleSummary(
  rule: CategoryRuleItem,
  section: 'movie' | 'tv',
  catalog: CategoryMetadataCatalog,
): string[] {
  const conds = rule.conditions || {}
  const countryKey = section === 'tv' ? 'origin_country' : 'production_countries'
  const genreOpts = section === 'tv' ? catalog.tv_genres : catalog.movie_genres
  const labelOf = (opts: CategoryOptionMeta[], val: string) => {
    const found = opts.find(o => o.value.toUpperCase() === val.toUpperCase())
    return found ? found.label : val
  }

  const parts: string[] = []
  const pushChipSummary = (expr: string | undefined, incTitle: string, excTitle: string, opts: CategoryOptionMeta[]) => {
    const { mode, values } = parseCategoryConditionExpr(expr)
    if (values.length === 0) return
    const labels = values.slice(0, 4).map(v => labelOf(opts, v))
    const suffix = values.length > 4 ? ` +${values.length - 4}` : ''
    parts.push(`${mode === 'exclude' ? excTitle : incTitle}：${labels.join('、')}${suffix}`)
  }

  pushChipSummary(conds.genre_ids, '类型', '排除类型', genreOpts)
  pushChipSummary(conds[countryKey], '地区', '排除地区', catalog.countries)
  pushChipSummary(conds.original_language, '语言', '排除语言', catalog.languages)

  if (conds.release_year?.trim()) {
    const { mode, values } = parseCategoryConditionExpr(conds.release_year)
    if (values.length > 0) {
      parts.push(`${mode === 'exclude' ? '排除年份' : '年份'}：${values.join(', ')}`)
    }
  }

  if (conds.keywords?.trim()) {
    const { mode, values } = parseCategoryConditionExpr(conds.keywords)
    if (values.length > 0) {
      const preview = values.slice(0, 3).join('、')
      const suffix = values.length > 3 ? ` +${values.length - 3}` : ''
      parts.push(`${mode === 'exclude' ? '排除关键词' : '关键词'}：${preview}${suffix}`)
    }
  }

  if (conds.title?.trim()) {
    const raw = conds.title.trim()
    const isExclude = raw.startsWith('!')
    const pat = isExclude ? raw.slice(1).trim() : raw
    if (pat) {
      parts.push(`${isExclude ? '排除标题' : '标题正则'}：${pat.length > 24 ? `${pat.slice(0, 24)}…` : pat}`)
    }
  }

  const stdKeys = getStandardKeysForSection(section)
  const extraCount = Object.keys(conds).filter(k => !stdKeys.has(k) && conds[k]?.trim()).length
  if (extraCount > 0) {
    parts.push(`高级条件 ×${extraCount}`)
  }
  return parts
}

function ConditionChipSelector({
  label,
  fieldKey,
  expr,
  options,
  customPlaceholder,
  onChange,
}: {
  label: string
  fieldKey: string
  expr?: string
  options: CategoryOptionMeta[]
  customPlaceholder: string
  onChange: (nextExpr: string) => void
}) {
  const parsed = parseCategoryConditionExpr(expr)
  const { values } = parsed
  const [preferredMode, setPreferredMode] = useState<'include' | 'exclude'>(parsed.mode)
  const mode: 'include' | 'exclude' = values.length > 0 ? parsed.mode : preferredMode
  const selectedUpper = useMemo(() => new Set(values.map(v => v.toUpperCase())), [values])
  const knownUpper = useMemo(() => new Set(options.map(o => o.value.toUpperCase())), [options])
  const customSelected = useMemo(() => values.filter(v => !knownUpper.has(v.toUpperCase())), [values, knownUpper])

  useEffect(() => {
    if (values.length > 0) {
      setPreferredMode(parsed.mode)
    }
  }, [parsed.mode, values.length])

  const handleModeChange = (nextMode: 'include' | 'exclude') => {
    setPreferredMode(nextMode)
    if (values.length > 0) {
      onChange(formatCategoryConditionExpr(nextMode, values))
    }
  }

  const toggleValue = (val: string) => {
    const upper = val.toUpperCase()
    const nextVals = selectedUpper.has(upper) ? values.filter(v => v.toUpperCase() !== upper) : [...values, val]
    onChange(formatCategoryConditionExpr(mode, nextVals))
  }

  const handleCustomTagsChange = (nextCustomTags: string[]) => {
    const knownVals = values.filter(v => knownUpper.has(v.toUpperCase()))
    const cleaned = nextCustomTags.map(t => t.replace(/^!+/, '').trim()).filter(Boolean)
    onChange(formatCategoryConditionExpr(mode, [...knownVals, ...cleaned]))
  }

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Label className="mp-text-ui mb-0 font-semibold text-[var(--fg-primary)]">{label}</Label>
          <span className="mp-text-ui font-mono text-[var(--fg-muted)]">{fieldKey}</span>
        </div>
        <div className="flex items-center gap-2">
          <SegmentedControl
            size="xs"
            ariaLabel={`${label}匹配模式`}
            value={mode}
            onValueChange={v => handleModeChange(v as 'include' | 'exclude')}
            options={[
              { value: 'include', label: '包含' },
              { value: 'exclude', label: '排除 (!)' },
            ]}
          />
          {values.length > 0 && (
            <button
              type="button"
              onClick={() => onChange('')}
              className="mp-text-ui text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer transition-colors"
            >
              清空
            </button>
          )}
        </div>
      </div>

      <div className="flex flex-wrap gap-1.5">
        {options.map(opt => {
          const isSelected = selectedUpper.has(opt.value.toUpperCase())
          return (
            <ChoiceChip
              key={opt.value}
              size="sm"
              selected={isSelected}
              title={opt.hint ? `${opt.value} · ${opt.hint}` : opt.value}
              onClick={() => toggleValue(opt.value)}
            >
              {mode === 'exclude' && isSelected ? `! ${opt.label}` : opt.label}
            </ChoiceChip>
          )
        })}
        {customSelected.map(val => (
          <ChoiceChip key={val} size="sm" selected onClick={() => toggleValue(val)} title="点击移除自定义值">
            {mode === 'exclude' ? `! ${val}` : val}
            <X className="h-3 w-3" />
          </ChoiceChip>
        ))}
      </div>

      <div className="max-w-md">
        <TagInput
          aria-label={`自定义 ${label}`}
          value={customSelected}
          onChange={handleCustomTagsChange}
          placeholder={customPlaceholder}
          normalize={t => t.replace(/^!+/, '').trim()}
          splitOnSpace
        />
      </div>
    </div>
  )
}

function YearConditionInput({
  inputId,
  expr,
  onChange,
}: {
  inputId: string
  expr?: string
  onChange: (nextExpr: string) => void
}) {
  const parsed = parseCategoryConditionExpr(expr)
  const [preferredMode, setPreferredMode] = useState<'include' | 'exclude'>(parsed.mode)
  const mode: 'include' | 'exclude' = parsed.values.length > 0 ? parsed.mode : preferredMode

  useEffect(() => {
    if (parsed.values.length > 0) {
      setPreferredMode(parsed.mode)
    }
  }, [parsed.mode, parsed.values.length])

  return (
    <div className="border-t border-[var(--border-subtle)] pt-3 space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Label htmlFor={inputId} className="mp-text-ui mb-0 font-semibold text-[var(--fg-primary)]">
            发行年份
          </Label>
          <span className="mp-text-ui font-mono text-[var(--fg-muted)]">release_year</span>
        </div>
        <SegmentedControl
          size="xs"
          ariaLabel="发行年份匹配模式"
          value={mode}
          onValueChange={m => {
            const nextMode = m as 'include' | 'exclude'
            setPreferredMode(nextMode)
            if (parsed.values.length > 0) {
              onChange(formatCategoryConditionExpr(nextMode, parsed.values))
            }
          }}
          options={[
            { value: 'include', label: '包含' },
            { value: 'exclude', label: '排除 (!)' },
          ]}
        />
      </div>
      <Input
        id={inputId}
        aria-label="发行年份条件"
        value={parsed.values.join(',')}
        onChange={e => {
          const vals = e.target.value
            .split(',')
            .map(s => s.trim())
            .filter(Boolean)
          onChange(formatCategoryConditionExpr(mode, vals))
        }}
        placeholder="支持单年或区间，如 2020-2026 或 1990-1999,2024"
        className="h-8 text-xs font-mono"
      />
    </div>
  )
}

function KeywordsConditionInput({
  expr,
  onChange,
}: {
  expr?: string
  onChange: (nextExpr: string) => void
}) {
  const parsed = parseCategoryConditionExpr(expr)
  const [preferredMode, setPreferredMode] = useState<'include' | 'exclude'>(parsed.mode)
  const mode: 'include' | 'exclude' = parsed.values.length > 0 ? parsed.mode : preferredMode

  useEffect(() => {
    if (parsed.values.length > 0) {
      setPreferredMode(parsed.mode)
    }
  }, [parsed.mode, parsed.values.length])

  return (
    <div className="border-t border-[var(--border-subtle)] pt-3 space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Label className="mp-text-ui mb-0 font-semibold text-[var(--fg-primary)]">
            TMDB 关键词
          </Label>
          <span className="mp-text-ui font-mono text-[var(--fg-muted)]">keywords</span>
        </div>
        <div className="flex items-center gap-2">
          <SegmentedControl
            size="xs"
            ariaLabel="关键词匹配模式"
            value={mode}
            onValueChange={m => {
              const nextMode = m as 'include' | 'exclude'
              setPreferredMode(nextMode)
              if (parsed.values.length > 0) {
                onChange(formatCategoryConditionExpr(nextMode, parsed.values))
              }
            }}
            options={[
              { value: 'include', label: '包含' },
              { value: 'exclude', label: '排除 (!)' },
            ]}
          />
          {parsed.values.length > 0 && (
            <button
              type="button"
              onClick={() => onChange('')}
              className="mp-text-ui text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer transition-colors"
            >
              清空
            </button>
          )}
        </div>
      </div>
      <TagInput
        aria-label="TMDB 关键词条件"
        value={parsed.values}
        onChange={nextTags => {
          const cleaned = nextTags.map(t => t.replace(/^!+/, '').trim()).filter(Boolean)
          onChange(formatCategoryConditionExpr(mode, cleaned))
        }}
        placeholder="输入 TMDB 英文关键词回车添加，如 concert、tokusatsu、miniseries（不区分大小写）"
        normalize={t => t.replace(/^!+/, '').trim()}
      />
    </div>
  )
}

function TitleRegexConditionInput({
  inputId,
  expr,
  onChange,
}: {
  inputId: string
  expr?: string
  onChange: (nextExpr: string) => void
}) {
  const raw = String(expr ?? '').trim()
  const isNeg = raw.startsWith('!')
  const patternVal = isNeg ? raw.slice(1).trim() : raw
  const [preferredMode, setPreferredMode] = useState<'include' | 'exclude'>(isNeg ? 'exclude' : 'include')
  const mode: 'include' | 'exclude' = patternVal ? (isNeg ? 'exclude' : 'include') : preferredMode

  useEffect(() => {
    if (patternVal) {
      setPreferredMode(isNeg ? 'exclude' : 'include')
    }
  }, [isNeg, patternVal])

  const emit = (nextMode: 'include' | 'exclude', nextPat: string) => {
    const clean = nextPat.trim()
    if (!clean) {
      onChange('')
      return
    }
    onChange(nextMode === 'exclude' ? `!${clean}` : clean)
  }

  return (
    <div className="border-t border-[var(--border-subtle)] pt-3 space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Label htmlFor={inputId} className="mp-text-ui mb-0 font-semibold text-[var(--fg-primary)]">
            片名正则
          </Label>
          <span className="mp-text-ui font-mono text-[var(--fg-muted)]">title</span>
        </div>
        <SegmentedControl
          size="xs"
          ariaLabel="片名正则匹配模式"
          value={mode}
          onValueChange={m => {
            const nextMode = m as 'include' | 'exclude'
            setPreferredMode(nextMode)
            if (patternVal) {
              emit(nextMode, patternVal)
            }
          }}
          options={[
            { value: 'include', label: '命中' },
            { value: 'exclude', label: '排除 (!)' },
          ]}
        />
      </div>
      <Input
        id={inputId}
        aria-label="片名正则条件"
        value={patternVal}
        onChange={e => emit(mode, e.target.value)}
        placeholder="支持正则表达式，同时匹配中文名/原名/英文名，如 演唱会|Live|特典"
        className="h-8 text-xs font-mono"
      />
    </div>
  )
}

export function CategoryYamlEditor({ onDirtyChange }: { onDirtyChange?: (dirty: boolean) => void } = {}) {
  const queryClient = useQueryClient()
  const [section, setSection] = useState<'tv' | 'movie'>('tv')
  const [draft, setDraft] = useState<CategoryConfigDraft>({ movie: [], tv: [] })
  const [savedSnapshot, setSavedSnapshot] = useState<string>(() => serializeComparable({ movie: [], tv: [] }))
  const [initialized, setInitialized] = useState(false)
  const [sourceKind, setSourceKind] = useState<CategorySourceKind>('builtin')
  const [expandedRuleId, setExpandedRuleId] = useState<string | null>(null)
  const [advancedOpenMap, setAdvancedOpenMap] = useState<Record<string, boolean>>({})
  const [renamingId, setRenamingId] = useState<string | null>(null)
  const [renamingValue, setRenamingValue] = useState('')
  const [renamingError, setRenamingError] = useState<string | null>(null)
  const [newCatName, setNewCatName] = useState('')
  const [newCatError, setNewCatError] = useState<string | null>(null)
  const [newAdvKey, setNewAdvKey] = useState('')
  const [newAdvVal, setNewAdvVal] = useState('')
  const [presetMenuOpen, setPresetMenuOpen] = useState(false)
  const [importOpen, setImportOpen] = useState(false)
  const [importText, setImportText] = useState('')
  const [importFileName, setImportFileName] = useState<string | null>(null)
  const [treePreviewOpen, setTreePreviewOpen] = useState(false)
  const [tipsOpen, setTipsOpen] = useState(false)

  const configQ = useQuery({
    queryKey: ['media', 'category', 'config', 'editor'],
    queryFn: async () => {
      const res = await api.get<any>('media/category/config')
      return normalizeConfigApiResponse(res)
    },
  })

  const presetsQ = useQuery({
    queryKey: ['media', 'category', 'presets'],
    queryFn: async () => {
      const res = await api.get<{ data?: CategoryMetadataCatalog } | CategoryMetadataCatalog>('media/category/presets')
      const data: CategoryMetadataCatalog | undefined =
        res && typeof res === 'object' && 'data' in res ? res.data : (res as CategoryMetadataCatalog)
      if (data && Array.isArray(data.presets) && data.presets.length > 0) {
        return data
      }
      return FALLBACK_METADATA
    },
    staleTime: 300_000,
  })

  const catalog = presetsQ.data || FALLBACK_METADATA

  useEffect(() => {
    if (!configQ.data?.draft || !Array.isArray(configQ.data.draft.movie) || !Array.isArray(configQ.data.draft.tv)) {
      return
    }
    setDraft(configQ.data.draft)
    setSavedSnapshot(serializeComparable(configQ.data.draft))
    setSourceKind(configQ.data.source)
    setInitialized(true)
  }, [configQ.data])

  const isDirty = useMemo(
    () => initialized && serializeComparable(draft) !== savedSnapshot,
    [draft, initialized, savedSnapshot],
  )

  useEffect(() => {
    onDirtyChange?.(isDirty)
  }, [isDirty, onDirtyChange])

  const activeRules = draft[section]
  const countryKey = section === 'tv' ? 'origin_country' : 'production_countries'
  const genreOptions = section === 'tv' ? catalog.tv_genres : catalog.movie_genres
  const stdKeys = useMemo(() => getStandardKeysForSection(section), [section])

  const updateSectionRules = (updater: (rules: CategoryRuleItem[]) => CategoryRuleItem[]) => {
    setDraft(prev => ({
      ...prev,
      [section]: updater(prev[section]),
    }))
  }

  const handleAddCategory = () => {
    const err = validateCategoryName(newCatName)
    if (err) {
      setNewCatError(err)
      toast.error(err)
      return
    }
    const cleanName = newCatName.trim()
    if (activeRules.some(r => r.name === cleanName)) {
      const dupMsg = `分类「${cleanName}」已存在，请使用其他名称`
      setNewCatError(dupMsg)
      toast.warning(dupMsg)
      return
    }
    const nextRule: CategoryRuleItem = { id: nextRuleId(section), name: cleanName, conditions: {} }
    updateSectionRules(rules => insertRuleBeforeFallback(rules, nextRule))
    setExpandedRuleId(nextRule.id)
    setNewCatName('')
    setNewCatError(null)
  }

  const handleMoveRule = (index: number, delta: -1 | 1) => {
    const targetIdx = index + delta
    if (targetIdx < 0 || targetIdx >= activeRules.length) return
    updateSectionRules(rules => {
      const next = [...rules]
      const [moved] = next.splice(index, 1)
      next.splice(targetIdx, 0, moved)
      return next
    })
  }

  const handleDeleteRule = (ruleId: string) => {
    updateSectionRules(rules => rules.filter(r => r.id !== ruleId))
    if (expandedRuleId === ruleId) setExpandedRuleId(null)
    if (renamingId === ruleId) {
      setRenamingId(null)
      setRenamingError(null)
    }
  }

  const startRename = (rule: CategoryRuleItem) => {
    setRenamingId(rule.id)
    setRenamingValue(rule.name)
    setRenamingError(null)
  }

  const commitRename = (ruleId: string) => {
    const err = validateCategoryName(renamingValue)
    if (err) {
      setRenamingError(err)
      return
    }
    const clean = renamingValue.trim()
    if (activeRules.some(r => r.id !== ruleId && r.name === clean)) {
      setRenamingError(`分类「${clean}」已存在`)
      return
    }
    updateSectionRules(rules => rules.map(r => (r.id === ruleId ? { ...r, name: clean } : r)))
    setRenamingId(null)
    setRenamingError(null)
  }

  const updateRuleCondition = (ruleId: string, key: string, value: string) => {
    updateSectionRules(rules =>
      rules.map(r => {
        if (r.id !== ruleId) return r
        const nextConds = { ...r.conditions }
        if (value.trim()) nextConds[key] = value.trim()
        else delete nextConds[key]
        return { ...r, conditions: nextConds }
      }),
    )
  }

  const removeRuleConditionKey = (ruleId: string, key: string) => {
    updateSectionRules(rules =>
      rules.map(r => {
        if (r.id !== ruleId) return r
        const nextConds = { ...r.conditions }
        delete nextConds[key]
        return { ...r, conditions: nextConds }
      }),
    )
  }

  const handleAddAdvancedCondition = (ruleId: string) => {
    const key = newAdvKey.trim()
    const val = newAdvVal.trim()
    if (!CONDITION_KEY_RE.test(key)) {
      toast.error('条件键必须以英文字母开头，仅含字母、数字与下划线')
      return
    }
    if (!val) {
      toast.error('条件值不能为空')
      return
    }
    updateRuleCondition(ruleId, key, val)
    setNewAdvKey('')
    setNewAdvVal('')
  }

  const handleApplyPreset = (preset: CategoryPresetMeta) => {
    setDraft({
      movie: toRuleItems(preset.config.movie || [], 'movie'),
      tv: toRuleItems(preset.config.tv || [], 'tv'),
    })
    setInitialized(true)
    setPresetMenuOpen(false)
    setExpandedRuleId(null)
    setRenamingId(null)
    toast.success(`已载入「${preset.name}」预设，点击保存分类后立即生效`)
  }

  const handleExportYaml = () => {
    const content = serializeCategoryRulesToYaml(draft)
    const blob = new Blob([content], { type: 'text/yaml;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = 'category.yaml'
    document.body.appendChild(a)
    a.click()
    a.remove()
    URL.revokeObjectURL(url)
    toast.success('已导出 category.yaml')
  }

  const importPreview = useMemo(() => {
    if (!importText.trim()) return null
    return parseImportedCategoryYaml(importText)
  }, [importText])

  const handleConfirmImport = () => {
    if (!importPreview || !importPreview.ok) {
      toast.error(importPreview?.error || '请输入有效的 category.yaml 内容')
      return
    }
    setDraft(importPreview.draft)
    setExpandedRuleId(null)
    setRenamingId(null)
    setImportOpen(false)
    setImportText('')
    setImportFileName(null)
    toast.success(
      `已导入 ${importPreview.draft.movie.length} 条电影与 ${importPreview.draft.tv.length} 条剧集分类，点击保存分类生效`,
    )
  }

  const categoryTreeNodes = useMemo<TreeNode[]>(() => {
    interface BuildNode {
      id: string
      label: string
      ruleId?: string
      isFallback?: boolean
      children: Map<string, BuildNode>
    }
    const rootMap = new Map<string, BuildNode>()
    for (const rule of activeRules) {
      const segments = rule.name.split('/').filter(Boolean)
      let currentMap = rootMap
      let pathPrefix = ''
      segments.forEach((seg, idx) => {
        pathPrefix = pathPrefix ? `${pathPrefix}/${seg}` : seg
        let node = currentMap.get(seg)
        if (!node) {
          node = { id: `tree:${pathPrefix}`, label: seg, children: new Map() }
          currentMap.set(seg, node)
        }
        if (idx === segments.length - 1) {
          node.ruleId = rule.id
          node.isFallback = isFallbackCategoryRule(rule)
        }
        currentMap = node.children
      })
    }
    const toTreeNodes = (map: Map<string, BuildNode>): TreeNode[] =>
      Array.from(map.values()).map(n => {
        const kids = toTreeNodes(n.children)
        return {
          id: n.ruleId || n.id,
          label: n.label,
          icon: <Folder className="h-3.5 w-3.5" />,
          openIcon: <FolderOpen className="h-3.5 w-3.5" />,
          meta: n.isFallback ? '兜底' : kids.length > 0 ? `${kids.length} 项` : undefined,
          children: kids.length > 0 ? kids : undefined,
        }
      })
    return toTreeNodes(rootMap)
  }, [activeRules])

  const saveMut = useMutation({
    mutationFn: async () => {
      if (draft.movie.length + draft.tv.length === 0) {
        throw new Error('至少需要保留 1 个二级分类')
      }
      const payload = toPayload(draft)
      const res = await api.put('media/category/config', payload)
      return assertApiSuccess(res, '保存二级分类配置失败')
    },
    onSuccess: () => {
      setSavedSnapshot(serializeComparable(draft))
      setSourceKind('db')
      void queryClient.invalidateQueries({ queryKey: ['media', 'category', 'config'] })
      void queryClient.invalidateQueries({ queryKey: ['media', 'category', 'raw'] })
      toast.success('二级分类策略已保存并实时热生效')
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存二级分类配置失败'),
  })

  const sourceMeta = {
    builtin: { label: '内置默认', tone: 'neutral' as const },
    migrated_yaml: { label: '已自旧版迁移', tone: 'info' as const },
    db: { label: '自定义已入库', tone: 'ok' as const },
  }[sourceKind]

  return (
    <div className="space-y-4">
      {/* 顶栏：分区切换 + 预设/导入/导出/保存 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <SegmentedControl
            size="sm"
            roleMode="tab"
            ariaLabel="切换媒体分区"
            value={section}
            onValueChange={v => {
              setSection(v as 'tv' | 'movie')
              setExpandedRuleId(null)
              setRenamingId(null)
            }}
            options={[
              { value: 'tv', label: `剧集 / 动漫 (${draft.tv.length})` },
              { value: 'movie', label: `电影 (${draft.movie.length})` },
            ]}
          />
          <Badge tone={sourceMeta.tone}>{sourceMeta.label}</Badge>
          {isDirty && <Badge tone="warn">未保存</Badge>}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Popover open={presetMenuOpen} onOpenChange={setPresetMenuOpen}>
            <PopoverTrigger asChild>
              <Button size="xs" variant="secondary">
                <Sparkles className="h-3 w-3" /> 套用预设
              </Button>
            </PopoverTrigger>
            <PopoverContent align="end" className="w-72 p-2 space-y-1">
              {catalog.presets.map(preset => (
                <button
                  key={preset.id}
                  type="button"
                  onClick={() => handleApplyPreset(preset)}
                  className="w-full text-left rounded-md px-2.5 py-2 hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer space-y-1"
                >
                  <div className="text-xs font-semibold text-[var(--fg-primary)]">{preset.name}</div>
                  <div className="mp-text-ui text-[var(--fg-muted)] leading-4">{preset.description}</div>
                </button>
              ))}
            </PopoverContent>
          </Popover>

          <Button
            size="xs"
            variant={treePreviewOpen ? 'tonal' : 'secondary'}
            onClick={() => setTreePreviewOpen(v => !v)}
          >
            <FolderTree className="h-3 w-3" /> 分类树
          </Button>
          <Button
            size="xs"
            variant={tipsOpen ? 'tonal' : 'secondary'}
            onClick={() => setTipsOpen(v => !v)}
          >
            <HelpCircle className="h-3 w-3" /> 语法提示
          </Button>
          <Button size="xs" variant="secondary" onClick={() => setImportOpen(true)}>
            <Upload className="h-3 w-3" /> 导入 YAML
          </Button>
          <Button size="xs" variant="secondary" onClick={handleExportYaml} disabled={!initialized}>
            <Download className="h-3 w-3" /> 导出 YAML
          </Button>
          <Button
            size="xs"
            variant="primary"
            disabled={!initialized}
            loading={saveMut.isPending}
            onClick={() => saveMut.mutate()}
          >
            <Save className="h-3 w-3" /> 保存分类
          </Button>
        </div>
      </div>

      {/* 说明 + 新增分类栏 */}
      <div className="mp-well p-3 flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <p className="text-xs text-[var(--fg-secondary)] leading-5">
          规则按<span className="font-medium text-[var(--fg-primary)]">从上到下</span>顺序优先匹配；未配置条件的分类视为
          <span className="font-medium text-[var(--fg-primary)]">兜底分类</span>（新增默认插入到兜底项之前）。支持{' '}
          <code className="font-mono text-[var(--fg-primary)]">/</code> 多级目录路径（如{' '}
          <code className="font-mono text-[var(--fg-primary)]">动漫/日韩动漫</code>）。
        </p>
        <div className="flex flex-col items-end gap-1 shrink-0">
          <div className="flex items-center gap-2">
            <Input
              aria-label="新增二级分类名称"
              value={newCatName}
              onChange={e => {
                setNewCatName(e.target.value)
                if (newCatError) setNewCatError(validateCategoryName(e.target.value))
              }}
              onKeyDown={e => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  handleAddCategory()
                }
              }}
              placeholder="新增分类名，如 剧集/华语剧集"
              className="h-8 w-52 text-xs"
            />
            <Button size="xs" variant="secondary" onClick={handleAddCategory}>
              <Plus className="h-3 w-3" /> 添加
            </Button>
          </div>
          {newCatError && <span className="mp-text-ui text-[var(--status-err)]">{newCatError}</span>}
        </div>
      </div>

      {/* 按需展开：嵌套目录树预览与语法提示面板 */}
      {treePreviewOpen && (
        <div className="rounded-[var(--aui-radius-lg,10px)] border border-[var(--aui-border,var(--border-subtle))] bg-[var(--aui-surface,var(--bg-surface))] p-3 space-y-2">
          <div className="flex items-center justify-between text-xs">
            <span className="font-medium text-[var(--fg-primary)]">
              {section === 'tv' ? '剧集 / 动漫' : '电影'}目录层级预览（点击节点展开条件）
            </span>
            <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">{activeRules.length} 条规则</span>
          </div>
          <TreeView
            items={categoryTreeNodes}
            selected={expandedRuleId}
            aria-label="二级分类目录树"
            onSelect={id => {
              if (activeRules.some(r => r.id === id)) {
                setExpandedRuleId(id)
              }
            }}
          />
        </div>
      )}

      {tipsOpen && (
        <TipsPanel
          title="二级分类策略与语法提示"
          className="max-w-none"
          onClose={() => setTipsOpen(false)}
          closeLabel="收起提示"
          tips={[
            {
              id: 'order',
              title: '从上到下优先匹配',
              description: '越精细的分类（如日番、动画电影）应排在越前面；无条件规则自动作为兜底分类。',
              action: '套用标准默认',
              doneLabel: '已套用',
              primary: true,
              onAction: () => {
                const std = catalog.presets[0]
                if (std) handleApplyPreset(std)
              },
            },
            {
              id: 'nested',
              title: '多级目录路径语法',
              description: '在分类名称中使用斜杠 /（如 动漫/日韩动漫）即可生成嵌套目录层级，最多 4 级。',
              action: '打开目录树',
              doneLabel: '已打开',
              onAction: () => setTreePreviewOpen(true),
            },
            {
              id: 'title-keywords',
              title: '支持片名正则与 TMDB 关键词',
              description: '展开任意分类条件可按 title（正则）或 keywords（如 concert、tokusatsu、miniseries）细拆演唱会、特摄、短剧等。',
              action: '展开首条规则',
              doneLabel: '已展开',
              onAction: () => {
                if (activeRules[0]) setExpandedRuleId(activeRules[0].id)
              },
            },
            {
              id: 'import',
              title: '兼容 V2 category.yaml',
              description: '支持直接拖拽旧版 category.yaml 文件导入并保留所有自定义 TMDB 一级字段。',
              action: '导入 YAML',
              doneLabel: '已打开',
              onAction: () => setImportOpen(true),
            },
          ]}
        />
      )}

      {/* 规则编排列表 */}
      <div className="space-y-2 max-h-[54vh] overflow-y-auto pr-1">
        {!initialized && configQ.isLoading ? (
          <div className="mp-well p-6 text-center text-xs text-[var(--fg-muted)]">正在加载二级分类策略...</div>
        ) : activeRules.length === 0 ? (
          <div className="mp-well p-6 text-center text-xs text-[var(--fg-muted)]">
            当前分区暂无分类规则，可在上方新增分类或套用内置预设。
          </div>
        ) : (
          activeRules.map((rule, idx) => {
            const isExpanded = expandedRuleId === rule.id
            const isFallback = isFallbackCategoryRule(rule)
            const summaryParts = formatRuleSummary(rule, section, catalog)
            const extraEntries = Object.entries(rule.conditions || {}).filter(([k]) => !stdKeys.has(k))
            const isAdvancedOpen = Boolean(advancedOpenMap[rule.id])

            return (
              <div
                key={rule.id}
                data-testid={`category-rule-${idx}`}
                className="rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-surface)] transition-colors"
              >
                {/* 规则行头部 */}
                <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
                  <div className="flex items-center gap-2 min-w-0 flex-1">
                    <span className="mp-text-ui font-mono text-[var(--fg-muted)] tabular-nums w-6 shrink-0">
                      #{idx + 1}
                    </span>

                    {renamingId === rule.id ? (
                      <div className="flex flex-col gap-1 min-w-0 flex-1 max-w-sm">
                        <div className="flex items-center gap-1.5">
                          <Input
                            aria-label={`重命名分类 ${rule.name}`}
                            value={renamingValue}
                            onChange={e => {
                              setRenamingValue(e.target.value)
                              setRenamingError(validateCategoryName(e.target.value))
                            }}
                            onKeyDown={e => {
                              if (e.key === 'Enter') {
                                e.preventDefault()
                                commitRename(rule.id)
                              } else if (e.key === 'Escape') {
                                setRenamingId(null)
                                setRenamingError(null)
                              }
                            }}
                            className="h-7 text-xs flex-1"
                            autoFocus
                          />
                          <Button
                            size="icon-sm"
                            variant="secondary"
                            aria-label="确认重命名"
                            onClick={() => commitRename(rule.id)}
                          >
                            <Check className="h-3.5 w-3.5" />
                          </Button>
                          <Button
                            size="icon-sm"
                            variant="ghost"
                            aria-label="取消重命名"
                            onClick={() => {
                              setRenamingId(null)
                              setRenamingError(null)
                            }}
                          >
                            <X className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                        {renamingError && <span className="mp-text-ui text-[var(--status-err)]">{renamingError}</span>}
                      </div>
                    ) : (
                      <div className="flex flex-wrap items-center gap-2 min-w-0">
                        <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate">{rule.name}</span>
                        {isFallback && <Badge tone="warn">兜底</Badge>}
                        {!isExpanded && summaryParts.length > 0 && (
                          <span className="text-xs text-[var(--fg-muted)] truncate">{summaryParts.join(' · ')}</span>
                        )}
                        {!isExpanded && isFallback && (
                          <span className="text-xs text-[var(--fg-muted)]">匹配所有未命中前置规则的条目</span>
                        )}
                      </div>
                    )}
                  </div>

                  {/* 规则操作按钮 */}
                  <div className="flex items-center gap-1 shrink-0">
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      disabled={idx === 0}
                      onClick={() => handleMoveRule(idx, -1)}
                      title="上移优先级"
                      aria-label={`上移分类 ${rule.name}`}
                    >
                      <ArrowUp className="h-3.5 w-3.5" />
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      disabled={idx === activeRules.length - 1}
                      onClick={() => handleMoveRule(idx, 1)}
                      title="下移优先级"
                      aria-label={`下移分类 ${rule.name}`}
                    >
                      <ArrowDown className="h-3.5 w-3.5" />
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      onClick={() => startRename(rule)}
                      title="重命名分类"
                      aria-label={`编辑名称 ${rule.name}`}
                    >
                      <Pencil className="h-3.5 w-3.5" />
                    </Button>
                    <Button
                      size="xs"
                      variant={isExpanded ? 'secondary' : 'ghost'}
                      onClick={() => setExpandedRuleId(isExpanded ? null : rule.id)}
                      aria-label={`编辑条件 ${rule.name}`}
                    >
                      <SlidersHorizontal className="h-3 w-3" />
                      {isExpanded ? '收起' : '条件'}
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      onClick={() => handleDeleteRule(rule.id)}
                      title="移除分类"
                      aria-label={`移除分类 ${rule.name}`}
                    >
                      <Trash2 className="h-3.5 w-3.5 text-[var(--status-err)]" />
                    </Button>
                  </div>
                </div>

                {/* 展开态可视化条件构建器 */}
                {isExpanded && (
                  <div className="border-t border-[var(--border-subtle)] p-3 space-y-4">
                    <div className="mp-well p-3 space-y-4">
                      <ConditionChipSelector
                        label="内容类型"
                        fieldKey="genre_ids"
                        expr={rule.conditions.genre_ids}
                        options={genreOptions}
                        customPlaceholder="自定义 TMDB Genre ID，如 10770"
                        onChange={v => updateRuleCondition(rule.id, 'genre_ids', v)}
                      />

                      <div className="border-t border-[var(--border-subtle)] pt-3">
                        <ConditionChipSelector
                          label="出品国家 / 地区"
                          fieldKey={countryKey}
                          expr={rule.conditions[countryKey]}
                          options={catalog.countries}
                          customPlaceholder="自定义国家代码，如 SE,DK"
                          onChange={v => updateRuleCondition(rule.id, countryKey, v)}
                        />
                      </div>

                      <div className="border-t border-[var(--border-subtle)] pt-3">
                        <ConditionChipSelector
                          label="原始语言"
                          fieldKey="original_language"
                          expr={rule.conditions.original_language}
                          options={catalog.languages}
                          customPlaceholder="自定义 ISO 语言码，如 sv,da"
                          onChange={v => updateRuleCondition(rule.id, 'original_language', v)}
                        />
                      </div>

                      <YearConditionInput
                        inputId={`cat-year-${rule.id}`}
                        expr={rule.conditions.release_year}
                        onChange={v => updateRuleCondition(rule.id, 'release_year', v)}
                      />

                      <KeywordsConditionInput
                        expr={rule.conditions.keywords}
                        onChange={v => updateRuleCondition(rule.id, 'keywords', v)}
                      />

                      <TitleRegexConditionInput
                        inputId={`cat-title-${rule.id}`}
                        expr={rule.conditions.title}
                        onChange={v => updateRuleCondition(rule.id, 'title', v)}
                      />
                    </div>

                    {/* 高级条件折叠区（保留任意其他 TMDB 一级字段） */}
                    <div className="rounded-lg border border-[var(--border-subtle)] px-3 py-2 space-y-2">
                      <button
                        type="button"
                        onClick={() =>
                          setAdvancedOpenMap(prev => ({ ...prev, [rule.id]: !prev[rule.id] }))
                        }
                        className="w-full flex items-center justify-between gap-2 text-left cursor-pointer"
                      >
                        <div className="flex items-center gap-2">
                          {isAdvancedOpen ? (
                            <ChevronDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                          )}
                          <span className="text-xs font-medium text-[var(--fg-primary)]">
                            高级条件（TMDB 其他字段）
                          </span>
                          {extraEntries.length > 0 && <Badge tone="info">{extraEntries.length}</Badge>}
                        </div>
                        <span className="mp-text-ui text-[var(--fg-muted)]">无损保留导入的自定义字段</span>
                      </button>

                      {isAdvancedOpen && (
                        <div className="pt-2 space-y-2 border-t border-[var(--border-subtle)]">
                          {extraEntries.map(([k, v]) => (
                            <div key={k} className="flex items-center gap-2">
                              <span className="text-xs font-mono text-[var(--fg-secondary)] w-40 truncate shrink-0">
                                {k}
                              </span>
                              <Input
                                aria-label={`高级条件 ${k}`}
                                value={v}
                                onChange={e => updateRuleCondition(rule.id, k, e.target.value)}
                                className="h-7 text-xs font-mono flex-1"
                              />
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label={`移除高级条件 ${k}`}
                                onClick={() => removeRuleConditionKey(rule.id, k)}
                              >
                                <Trash2 className="h-3.5 w-3.5 text-[var(--status-err)]" />
                              </Button>
                            </div>
                          ))}

                          <div className="flex flex-wrap items-center gap-2 pt-1">
                            <Input
                              aria-label="新增高级条件键名"
                              value={newAdvKey}
                              onChange={e => setNewAdvKey(e.target.value)}
                              placeholder="字段键名，如 adult"
                              className="h-7 w-40 text-xs font-mono"
                            />
                            <Input
                              aria-label="新增高级条件值"
                              value={newAdvVal}
                              onChange={e => setNewAdvVal(e.target.value)}
                              onKeyDown={e => {
                                if (e.key === 'Enter') {
                                  e.preventDefault()
                                  handleAddAdvancedCondition(rule.id)
                                }
                              }}
                              placeholder="匹配值，如 false"
                              className="h-7 flex-1 min-w-[140px] text-xs font-mono"
                            />
                            <Button size="xs" variant="secondary" onClick={() => handleAddAdvancedCondition(rule.id)}>
                              <Plus className="h-3 w-3" /> 添加字段
                            </Button>
                          </div>
                        </div>
                      )}
                    </div>
                  </div>
                )}
              </div>
            )
          })
        )}
      </div>

      {/* 导入 V2 category.yaml 子弹窗 */}
      <Dialog open={importOpen} onOpenChange={setImportOpen}>
        <DialogContent size="md">
          <DialogHeader>
            <DialogTitle>导入二级分类 YAML</DialogTitle>
            <DialogDescription>
              兼容 MoviePilot V2 的 category.yaml（含多级 `/` 路径与自定义条件）；校验通过后将载入可视化编辑器，点击保存生效。
            </DialogDescription>
          </DialogHeader>
          <DialogBody className="space-y-3">
            <Dropzone
              compact
              accept=".yaml,.yml,text/yaml,text/plain"
              title="拖拽或点击选择 category.yaml 文件"
              description="兼容 MoviePilot V2 多级路径与自定义 TMDB 条件"
              selectedFileName={importFileName}
              onClear={() => {
                setImportFileName(null)
                setImportText('')
              }}
              onFilesSelected={files => {
                const file = files[0]
                if (!file) return
                setImportFileName(file.name)
                void file.text().then(text => setImportText(text))
              }}
            />
            <div>
              <Label htmlFor="import-category-yaml" className="text-xs text-[var(--fg-secondary)]">
                粘贴 YAML 内容
              </Label>
              <Textarea
                id="import-category-yaml"
                aria-label="导入的 YAML 内容"
                rows={10}
                value={importText}
                onChange={e => setImportText(e.target.value)}
                placeholder={'movie:\n  电影/华语电影:\n    original_language: zh,cn\ntv:\n  动漫/日番:\n    genre_ids: \'16\'\n    origin_country: JP'}
                className="font-mono text-xs leading-5"
              />
            </div>
            {importPreview && (
              <div className="text-xs">
                {importPreview.ok ? (
                  <span className="text-[var(--status-ok)]">
                    校验通过：共解析 {importPreview.draft.movie.length} 条电影规则、{importPreview.draft.tv.length} 条剧集规则。
                  </span>
                ) : (
                  <span className="text-[var(--status-err)]">校验失败：{importPreview.error}</span>
                )}
              </div>
            )}
          </DialogBody>
          <DialogFooter>
            <Button size="sm" variant="ghost" onClick={() => setImportOpen(false)}>
              取消
            </Button>
            <Button
              size="sm"
              variant="primary"
              disabled={!importPreview || !importPreview.ok}
              onClick={handleConfirmImport}
            >
              导入到编辑器
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
