/**
 * 官方内置插件兜底白名单（前端唯一共享模块，须与后端 internal/pluginhost/grants.go 保持一致）。
 * 运行时优先消费后端下发的 `trust_level` 权威字段，仅在旧接口/测试缺省时由此模块兜底。
 */
export const OFFICIAL_BUILTIN_PLUGIN_IDS = [
  'SeedCleaner',
  'EmbyUserManager',
  'RankSubscribe',
  'DoubanRankPlus',
  'WeChatForward',
  'SmartRename',
] as const

export const OFFICIAL_BUILTIN_PLUGINS: ReadonlySet<string> = new Set(OFFICIAL_BUILTIN_PLUGIN_IDS)

export function isBuiltinOfficialPlugin(pluginId: string): boolean {
  return OFFICIAL_BUILTIN_PLUGINS.has(pluginId)
}
