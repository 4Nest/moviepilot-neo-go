import type { PluginDashboardWidget } from '@/api/plugins'
import type { BentoWidgetId, BentoWidgetPref } from '@/stores/uiStore'

export type PluginCanvasWidgetId = `plugin:${string}`
export type DashboardWidgetKey = BentoWidgetId | PluginCanvasWidgetId
export type WidgetColSpan = 4 | 6 | 8 | 12

export interface DashboardCanvasWidget {
  id: DashboardWidgetKey
  label: string
  visible: boolean
  isPlugin: boolean
  pluginWidget?: PluginDashboardWidget
  recommendedSpan?: WidgetColSpan
}

export function isPluginWidgetKey(id: string): id is PluginCanvasWidgetId {
  return typeof id === 'string' && id.startsWith('plugin:') && id.length > 'plugin:'.length
}

export function normalizePluginWidgetSpan(cols?: number): WidgetColSpan {
  if (cols === 4 || cols === 6 || cols === 8 || cols === 12) {
    return cols
  }
  return 4
}

export function resolvePluginWidgetVisibility(
  widget: PluginDashboardWidget,
  hiddenPluginKeys: ReadonlySet<string>,
  shownPluginKeys: ReadonlySet<string>,
): boolean {
  if (hiddenPluginKeys.has(widget.key)) return false
  if (shownPluginKeys.has(widget.key)) return true
  return widget.default_enabled !== false
}

/**
 * 将内置 Bento 卡片与当前已启用插件贡献的仪表盘组件合成为统一有序画布列表：
 * - 无可用插件组件时与内置卡片列表完全一致（零额外占位）；
 * - 有可用插件组件时遵循用户已保存顺序，新增插件组件默认追加在末尾。
 */
export function buildOrderedCanvasWidgets(opts: {
  builtinWidgets: BentoWidgetPref[]
  pluginWidgets: PluginDashboardWidget[]
  layoutOrder: DashboardWidgetKey[]
  hiddenPluginKeys: ReadonlySet<string>
  shownPluginKeys: ReadonlySet<string>
}): DashboardCanvasWidget[] {
  const { builtinWidgets, pluginWidgets, layoutOrder, hiddenPluginKeys, shownPluginKeys } = opts

  const byId = new Map<DashboardWidgetKey, DashboardCanvasWidget>()
  for (const w of builtinWidgets) {
    byId.set(w.id, {
      id: w.id,
      label: w.label,
      visible: w.visible,
      isPlugin: false,
    })
  }
  for (const pw of pluginWidgets) {
    const key = pw.key as PluginCanvasWidgetId
    byId.set(key, {
      id: key,
      label: pw.title,
      visible: resolvePluginWidgetVisibility(pw, hiddenPluginKeys, shownPluginKeys),
      isPlugin: true,
      pluginWidget: pw,
      recommendedSpan: normalizePluginWidgetSpan(pw.cols),
    })
  }

  const out: DashboardCanvasWidget[] = []
  const seen = new Set<DashboardWidgetKey>()
  for (const id of layoutOrder) {
    const item = byId.get(id)
    if (item && !seen.has(id)) {
      seen.add(id)
      out.push(item)
    }
  }
  for (const w of builtinWidgets) {
    if (!seen.has(w.id)) {
      seen.add(w.id)
      out.push(byId.get(w.id)!)
    }
  }
  for (const pw of pluginWidgets) {
    const key = pw.key as PluginCanvasWidgetId
    if (!seen.has(key)) {
      seen.add(key)
      out.push(byId.get(key)!)
    }
  }
  return out
}
