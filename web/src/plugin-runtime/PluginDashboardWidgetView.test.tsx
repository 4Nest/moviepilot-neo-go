import React from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { api } from '@/lib/api/client'
import type { PluginDashboardWidget } from '@/api/plugins'
import type { EsmModuleExports } from './EsmPluginMount'
import type { PluginMountContext } from './hostBridge'
import { PluginDashboardWidgetCard, safeResolveDataPath } from './PluginDashboardWidgetView'

function wrap(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  })
  return (
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>
  )
}

describe('safeResolveDataPath 原型链污染防御与安全取值', () => {
  it('正常解析嵌套对象与数组下标，拒绝 __proto__ / prototype / constructor 与继承属性', () => {
    const sample = {
      counts: { waiting: 12, moved: 45 },
      capabilities: { storage_move: { supported: true } },
      items: [{ name: 'task-1' }],
    }

    expect(safeResolveDataPath(sample, 'counts.waiting')).toBe(12)
    expect(safeResolveDataPath(sample, 'capabilities.storage_move.supported')).toBe(true)
    expect(safeResolveDataPath(sample, 'items.0.name')).toBe('task-1')

    // 原型链污染路径与继承属性必须全部返回 undefined
    expect(safeResolveDataPath(sample, '__proto__.polluted')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'counts.__proto__.toString')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'constructor.prototype')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'prototype.test')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'counts.toString')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'toString')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'items.constructor')).toBeUndefined()
    expect(safeResolveDataPath(sample, 'items.-1.name')).toBeUndefined()
  })
})

describe('PluginDashboardWidgetCard 声明式与自定义 ESM 视图渲染', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('完整渲染 HardDiskGuard 风格 metric/status 及扩展 kv/progress/badge/list/table 声明式块', async () => {
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      success: true,
      data: {
        counts: { waiting: 8, moved: 21 },
        capabilities: { storage_move: { supported: true } },
        mode: '定时巡检',
        disk: { used_pct: 64 },
        tags: ['保种安全', '跨盘校验'],
        recent: [{ title: '任务 A', subtitle: '已完成', status: 'ok' }],
        overview_rows: [{ name: '电影目录', size: 1024 * 1024 * 50, state: '正常' }],
      },
    } as any)

    const widget: PluginDashboardWidget = {
      key: 'plugin:HardDiskGuard:default',
      plugin_id: 'HardDiskGuard',
      plugin_name: '硬盘守卫',
      plugin_version: '0.2.0',
      trust_level: 'community',
      widget_id: 'default',
      title: '硬盘守卫',
      icon: 'HardDrive',
      mode: 'json_schema',
      data_action: '/state',
      refresh_interval_sec: 30,
      cols: 6,
      order: 0,
      default_enabled: true,
      cards: [
        { type: 'metric', label: '等待保种', data_path: 'counts.waiting' },
        { type: 'metric', label: '已移动', data_path: 'counts.moved' },
        {
          type: 'status',
          label: '真实移动能力',
          data_path: 'capabilities.storage_move.supported',
          true_label: '已支持',
          false_label: '未支持',
        },
        {
          type: 'kv',
          label: '运行模式',
          items: [{ label: '当前策略', data_path: 'mode' }],
        },
        { type: 'progress', label: '磁盘水位', data_path: 'disk.used_pct' },
        { type: 'badge', label: '能力标签', data_path: 'tags' },
        { type: 'list', label: '近期动态', data_path: 'recent', max_items: 3 },
        {
          type: 'table',
          label: '目录明细',
          data_path: 'overview_rows',
          columns: [
            { key: 'name', label: '目录', type: 'text' },
            { key: 'size', label: '体积', type: 'bytes' },
            { key: 'state', label: '状态', type: 'badge' },
          ],
        },
      ],
    }

    render(wrap(<PluginDashboardWidgetCard widget={widget} />))

    await waitFor(() => {
      expect(screen.getByText('等待保种')).toBeInTheDocument()
      expect(screen.getByText('8')).toBeInTheDocument()
      expect(screen.getByText('21')).toBeInTheDocument()
      expect(screen.getByText('已支持')).toBeInTheDocument()
      expect(screen.getByText('定时巡检')).toBeInTheDocument()
      expect(screen.getByText('64%')).toBeInTheDocument()
      expect(screen.getByText('保种安全')).toBeInTheDocument()
      expect(screen.getByText('任务 A')).toBeInTheDocument()
      expect(screen.getByText('电影目录')).toBeInTheDocument()
    })

    expect(getSpy).toHaveBeenCalledWith('plugin/HardDiskGuard/action/state')
    // 提供快捷跳转插件详情链接
    expect(screen.getByRole('link', { name: '前往插件 硬盘守卫' })).toHaveAttribute('href', '/plugins/HardDiskGuard')
  })

  it('拦截越界 data_action，不发出任何网络请求', () => {
    const getSpy = vi.spyOn(api, 'get')
    const badWidget: PluginDashboardWidget = {
      key: 'plugin:EvilPlug:default',
      plugin_id: 'EvilPlug',
      plugin_name: '恶意插件',
      plugin_version: '1.0.0',
      trust_level: 'community',
      widget_id: 'default',
      title: '越界组件',
      mode: 'json_schema',
      data_action: '/api/v1/system/env',
      refresh_interval_sec: 30,
      cols: 4,
      order: 0,
      default_enabled: true,
      cards: [{ type: 'metric', label: 'Secret', data_path: 'token' }],
    }

    render(wrap(<PluginDashboardWidgetCard widget={badWidget} />))
    expect(screen.getByRole('alert')).toBeInTheDocument()
    expect(getSpy).not.toHaveBeenCalled()
  })

  it('active=false 隐藏态零请求零轮询', () => {
    const getSpy = vi.spyOn(api, 'get')
    const widget: PluginDashboardWidget = {
      key: 'plugin:HardDiskGuard:hidden',
      plugin_id: 'HardDiskGuard',
      plugin_name: '硬盘守卫',
      plugin_version: '0.2.0',
      trust_level: 'community',
      widget_id: 'hidden',
      title: '隐藏组件',
      mode: 'json_schema',
      data_action: '/state',
      refresh_interval_sec: 10,
      cols: 4,
      order: 0,
      default_enabled: true,
      cards: [{ type: 'metric', label: '等待保种', data_path: 'counts.waiting' }],
    }

    render(wrap(<PluginDashboardWidgetCard widget={widget} active={false} />))
    expect(getSpy).not.toHaveBeenCalled()
  })

  it('自定义 ESM 视图通过具名导出在 Shadow DOM 挂载、接收受控 callAction/onRefresh 并在卸载时清理', async () => {
    const actionGetSpy = vi.spyOn(api, 'get').mockResolvedValue({ ok: true, count: 7 } as any)
    const cleanupSpy = vi.fn()
    const refreshSpy = vi.fn()
    let capturedSurface: string | undefined
    let capturedWidgetId: string | undefined

    const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
      mountOpsWidget: (container: HTMLElement, ctx: PluginMountContext) => {
        capturedSurface = ctx.surface
        capturedWidgetId = ctx.widgetId
        const el = document.createElement('div')
        el.textContent = 'Custom ESM Mounted'
        container.appendChild(el)
        ctx.onRefresh(() => {
          refreshSpy()
        })
        void ctx.callAction('/metrics')
        return cleanupSpy
      },
    }))

    const esmWidget: PluginDashboardWidget = {
      key: 'plugin:OpsViz:chart',
      plugin_id: 'OpsViz',
      plugin_name: '运维视图',
      plugin_version: '1.0.0',
      trust_level: 'verified',
      widget_id: 'chart',
      title: '实时拓扑',
      mode: 'esm',
      esm_entry: '/api/v1/plugin/assets/OpsViz/ui/dist/widget.mjs',
      export_name: 'mountOpsWidget',
      mount_protocol: 'mount',
      refresh_interval_sec: 60,
      cols: 6,
      order: 0,
      default_enabled: true,
      ui_esm_authorized: true,
    }

    const { container, unmount } = render(wrap(<PluginDashboardWidgetCard widget={esmWidget} moduleLoader={loader} />))

    await waitFor(() => {
      const host = container.querySelector('[data-plugin-shadow-host="OpsViz"]')
      expect(host).toBeTruthy()
      expect(host?.shadowRoot?.textContent).toContain('Custom ESM Mounted')
    })

    expect(capturedSurface).toBe('dashboard')
    expect(capturedWidgetId).toBe('chart')
    expect(actionGetSpy).toHaveBeenCalledWith('plugin/OpsViz/action/metrics', undefined)

    // 点击卡片手动刷新应派发 onRefresh 信号而非崩溃
    fireEvent.click(screen.getByRole('button', { name: '刷新 实时拓扑' }))
    expect(refreshSpy).toHaveBeenCalledTimes(1)

    unmount()
    expect(cleanupSpy).toHaveBeenCalledTimes(1)
  })

  it('自定义 ESM 视图抛出渲染错误时被独立 ErrorBoundary 隔离，不影响同页其他内容', async () => {
    const consoleErrSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const CrashComponent: React.FC = () => {
      throw new Error('自定义视图崩溃测试')
    }
    const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
      BrokenWidget: CrashComponent as any,
    }))

    const crashWidget: PluginDashboardWidget = {
      key: 'plugin:OfficialPlug:broken',
      plugin_id: 'OfficialPlug',
      plugin_name: '官方插件',
      plugin_version: '1.0.0',
      trust_level: 'official',
      widget_id: 'broken',
      title: '故障视图',
      mode: 'esm',
      esm_entry: '/api/v1/plugin/assets/OfficialPlug/ui/dist/w.mjs',
      export_name: 'BrokenWidget',
      mount_protocol: 'legacy_react',
      refresh_interval_sec: 60,
      cols: 4,
      order: 0,
      default_enabled: true,
      ui_esm_authorized: true,
    }

    render(
      wrap(
        <div>
          <div data-testid="healthy-sibling">主仪表盘核心卡片正常</div>
          <PluginDashboardWidgetCard widget={crashWidget} moduleLoader={loader} />
        </div>,
      ),
    )

    await waitFor(() => {
      expect(screen.getByText(/自定义视图崩溃测试/)).toBeInTheDocument()
    })
    expect(screen.getByTestId('healthy-sibling')).toHaveTextContent('主仪表盘核心卡片正常')
    consoleErrSpy.mockRestore()
  })

  it('未授权 ui:esm 的自定义视图 Fail-Closed 拦截，不加载脚本', async () => {
    const loader = vi.fn()
    const blockedWidget: PluginDashboardWidget = {
      key: 'plugin:UnauthViz:w1',
      plugin_id: 'UnauthViz',
      plugin_name: '未授权视图',
      plugin_version: '1.0.0',
      trust_level: 'verified',
      widget_id: 'w1',
      title: '未授权图表',
      mode: 'esm',
      esm_entry: '/api/v1/plugin/assets/UnauthViz/ui/dist/w.mjs',
      refresh_interval_sec: 60,
      cols: 4,
      order: 0,
      default_enabled: true,
      ui_esm_authorized: false,
    }

    render(wrap(<PluginDashboardWidgetCard widget={blockedWidget} moduleLoader={loader} />))
    expect(screen.getByText(/ui:esm/)).toBeInTheDocument()
    expect(loader).not.toHaveBeenCalled()
  })

  it('community 自定义视图强制渲染无 allow-same-origin 的 sandbox iframe', async () => {
    const commWidget: PluginDashboardWidget = {
      key: 'plugin:CommViz:w1',
      plugin_id: 'CommViz',
      plugin_name: '社区图表',
      plugin_version: '1.0.0',
      trust_level: 'community',
      widget_id: 'w1',
      title: '社区沙箱视图',
      mode: 'esm',
      iframe_entry: '/api/v1/plugin/assets/CommViz/ui/widget.html',
      mount_protocol: 'iframe',
      refresh_interval_sec: 60,
      cols: 4,
      order: 0,
      default_enabled: true,
      ui_esm_authorized: true,
    }

    const { container } = render(wrap(<PluginDashboardWidgetCard widget={commWidget} />))
    const iframe = container.querySelector('iframe[data-plugin-iframe="CommViz"]')
    expect(iframe).toBeTruthy()
    expect(iframe?.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
    expect(iframe?.getAttribute('sandbox')).not.toContain('allow-same-origin')
    await act(async () => {
      await Promise.resolve()
    })
  })
})
