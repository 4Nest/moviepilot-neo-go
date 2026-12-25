import { describe, expect, it } from 'vitest'
import {
  DEFAULT_NOTIFICATION_SCENARIOS,
  hydrateNotificationSwitches,
  normalizeNotificationMType,
  normalizeNotificationSwitchAction,
} from './settingsTypes'

describe('NotificationSwitchs alias alignment and legacy scope hydration', () => {
  it('maps all backend notification category aliases symmetrically without falling back to default admin', () => {
    const aliasPairs: Array<[string, string]> = [
      ['下载', '资源下载'],
      ['downloadAdded', '资源下载'],
      ['transfer', '整理入库'],
      ['strm', '整理入库'],
      ['subscribeComplete', '订阅'],
      ['站点签到', '站点'],
      ['cloud139', '115风控'],
      ['u139', '115风控'],
      ['CloudGuard', '115风控'],
      ['emby', '媒体服务器'],
      ['jellyfin', '媒体服务器'],
      ['plex', '媒体服务器'],
      ['媒体库通知', '媒体服务器'],
      ['告警', '系统'],
      ['alert', '系统'],
      ['workflow', '系统'],
      ['manual', '手动处理'],
      ['plugin', '插件'],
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
    // 未覆盖项保持默认安全基线
    expect(byMType.get('站点')).toBe('admin')
    expect(byMType.get('整理入库')).toBe('all')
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
    expect(byMType.get('系统')).toBe('admin')

    // 显式 scope 字段优先覆盖 enabled:true
    expect(normalizeNotificationSwitchAction({ type: '站点', enabled: true, scope: 'all' }, '站点')).toBe('all')
    expect(normalizeNotificationSwitchAction({ mtype: 'u139', scope: 'all' }, '115风控')).toBe('all')
    expect(normalizeNotificationSwitchAction({ type: '整理入库', enabled: false }, '整理入库')).toBe('off')

    // 空数组回退至默认 7 项基线
    expect(hydrateNotificationSwitches([])).toEqual(DEFAULT_NOTIFICATION_SCENARIOS)
  })
})
