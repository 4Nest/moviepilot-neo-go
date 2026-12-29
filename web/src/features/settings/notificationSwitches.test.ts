import { describe, expect, it } from 'vitest'
import {
  DEFAULT_NOTIFICATION_SCENARIOS,
  hydrateNotificationSwitches,
  normalizeNotificationMType,
  normalizeNotificationSwitchAction,
} from './settingsTypes'

describe('NotificationSwitchs alias alignment and legacy scope hydration', () => {
  it('exposes exactly 8 scenarios including 插件 (and excludes 智能体 / 手动处理 per Neo scope)', () => {
    const mtypes = DEFAULT_NOTIFICATION_SCENARIOS.map(sc => sc.mtype)
    expect(mtypes).toEqual(['资源下载', '整理入库', '订阅', '站点', '115风控', '媒体服务器', '插件', '系统'])
    expect(mtypes).not.toContain('智能体')
    expect(mtypes).not.toContain('手动处理')
    const pluginItem = DEFAULT_NOTIFICATION_SCENARIOS.find(sc => sc.mtype === '插件')
    expect(pluginItem?.action).toBe('admin')
  })

  it('maps all backend notification category aliases (including V3 MessageType 9 items) symmetrically', () => {
    const aliasPairs: Array<[string, string]> = [
      ['下载', '资源下载'],
      ['Download', '资源下载'],
      ['downloadAdded', '资源下载'],
      ['Organize', '整理入库'],
      ['transfer', '整理入库'],
      ['strm', '整理入库'],
      ['Subscribe', '订阅'],
      ['subscribeComplete', '订阅'],
      ['SiteMessage', '站点'],
      ['站点签到', '站点'],
      ['cloud139', '115风控'],
      ['u139', '115风控'],
      ['CloudGuard', '115风控'],
      ['MediaServer', '媒体服务器'],
      ['emby', '媒体服务器'],
      ['jellyfin', '媒体服务器'],
      ['plex', '媒体服务器'],
      ['媒体库通知', '媒体服务器'],
      ['Other', '系统'],
      ['其它', '系统'],
      ['告警', '系统'],
      ['alert', '系统'],
      ['workflow', '系统'],
      ['Manual', '手动处理'],
      ['manual', '手动处理'],
      ['Plugin', '插件'],
      ['plugin', '插件'],
      ['智能体', '智能体'],
      ['Agent', '智能体'],
      ['AIAgent', '智能体'],
      ['ai_agent', '智能体'],
    ]
    for (const [raw, want] of aliasPairs) {
      expect(normalizeNotificationMType(raw)).toBe(want)
    }

    const hydrated = hydrateNotificationSwitches([
      { type: 'emby', enabled: false },
      { mtype: 'u139', action: 'all' },
      { type: 'alert', enabled: false },
    ])
    const byMType = new Map(hydrated.map(item => [item.mtype, item.action]))
    expect(byMType.get('媒体服务器')).toBe('off')
    expect(byMType.get('115风控')).toBe('all')
    expect(byMType.get('系统')).toBe('off')
    // 历史配置未单独包含「插件」时，前端水合自动继承「系统」范围，保持与后端 100% 对齐
    expect(byMType.get('插件')).toBe('off')
    // 未覆盖项保持默认安全基线
    expect(byMType.get('站点')).toBe('admin')
    expect(byMType.get('整理入库')).toBe('all')
  })

  it('supports independent 插件 scope and preserves legacy 系统 inheritance when 插件 is omitted', () => {
    const explicit = hydrateNotificationSwitches([
      { mtype: '系统', action: 'off' },
      { mtype: 'Plugin', action: 'all' },
    ])
    const explicitMap = new Map(explicit.map(item => [item.mtype, item.action]))
    expect(explicitMap.get('系统')).toBe('off')
    expect(explicitMap.get('插件')).toBe('all')

    const inheritedAll = hydrateNotificationSwitches([{ mtype: '系统', action: 'all' }])
    const inheritedMap = new Map(inheritedAll.map(item => [item.mtype, item.action]))
    expect(inheritedMap.get('系统')).toBe('all')
    expect(inheritedMap.get('插件')).toBe('all')
  })

  it('matches backend legacy enabled:true and scope alias semantics (Fail-Closed for admin defaults)', () => {
    const hydrated = hydrateNotificationSwitches([
      { type: '资源下载', enabled: false },
      { type: '资源下载', enabled: true },
      { mtype: '整理入库', action: 'admin' },
      { type: '整理入库', enabled: true },
      { type: '订阅', enabled: false },
      { type: '订阅', enabled: true },
      { type: '站点', enabled: false },
      { type: '站点', enabled: true },
      { type: '115风控', enabled: true },
      { type: '媒体服务器', enabled: false },
      { type: '媒体服务器', enabled: true },
      { type: '插件', enabled: false },
      { type: '插件', enabled: true },
      { type: '系统', enabled: false },
      { type: '系统', enabled: true },
    ])
    const byMType = new Map(hydrated.map(item => [item.mtype, item.action]))
    expect(byMType.get('资源下载')).toBe('all')
    expect(byMType.get('整理入库')).toBe('all')
    expect(byMType.get('订阅')).toBe('all')
    expect(byMType.get('站点')).toBe('admin')
    expect(byMType.get('115风控')).toBe('admin')
    expect(byMType.get('媒体服务器')).toBe('admin')
    expect(byMType.get('插件')).toBe('admin')
    expect(byMType.get('系统')).toBe('admin')

    // 显式 scope 字段优先覆盖 enabled:true
    expect(normalizeNotificationSwitchAction({ type: '站点', enabled: true, scope: 'all' }, '站点')).toBe('all')
    expect(normalizeNotificationSwitchAction({ type: '插件', enabled: true, scope: 'all' }, '插件')).toBe('all')
    expect(normalizeNotificationSwitchAction({ mtype: 'u139', scope: 'all' }, '115风控')).toBe('all')
    expect(normalizeNotificationSwitchAction({ type: '整理入库', enabled: false }, '整理入库')).toBe('off')

    // 空数组回退至默认 8 项基线
    expect(hydrateNotificationSwitches([])).toEqual(DEFAULT_NOTIFICATION_SCENARIOS)
  })
})
