import { useState } from 'react'
import { AlertTriangle, ChevronDown, ChevronUp, FolderX, RefreshCw } from 'lucide-react'
import { Badge, Button, Spinner, Surface, Well, type BadgeProps } from '@/design-system'
import type { PluginDiscoveryDiagnostic } from '@/api/plugins'

interface PluginDiscoveryDiagnosticsBannerProps {
  diagnostics: PluginDiscoveryDiagnostic[]
  refreshing?: boolean
  onRefresh?: () => void
}

function getDiagnosticCodeMeta(code: string): { label: string; tone: NonNullable<BadgeProps['tone']> } {
  switch (code) {
    case 'incompatible_manifest':
      return { label: '清单不兼容', tone: 'warn' }
    case 'missing_manifest':
      return { label: '缺少清单', tone: 'warn' }
    case 'invalid_manifest':
      return { label: '清单无效', tone: 'warn' }
    case 'unsafe_manifest_path':
      return { label: '不安全路径', tone: 'err' }
    case 'namespace_conflict':
      return { label: '命名冲突', tone: 'warn' }
    default:
      return { label: code || '异常目录', tone: 'warn' }
  }
}

/**
 * 插件发现诊断告警区（仅存在异常目录时渲染，空诊断零占位）。
 * 遵循 DESIGN.md 反套娃规范：L2 Surface 外壳 + L3 无边框凹槽 Well 条目。
 */
export function PluginDiscoveryDiagnosticsBanner({
  diagnostics,
  refreshing = false,
  onRefresh,
}: PluginDiscoveryDiagnosticsBannerProps) {
  const [expanded, setExpanded] = useState(true)

  if (diagnostics.length === 0) {
    return null
  }

  return (
    <Surface padding="sm" role="region" aria-label="插件目录发现诊断" className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-3 min-w-0 flex-1">
          <span className="h-7 w-7 rounded-lg bg-[var(--status-warn-soft)] text-[var(--status-warn)] inline-flex items-center justify-center shrink-0">
            <AlertTriangle className="h-4 w-4" aria-hidden="true" />
          </span>
          <div className="min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              <h2 className="text-[13px] font-semibold text-[var(--fg-primary)] leading-5">
                发现 <span className="tabular-nums">{diagnostics.length}</span> 个未加载的异常插件目录
              </h2>
              <Badge tone="warn">{diagnostics.length} 项告警</Badge>
            </div>
            <p className="text-xs text-[var(--fg-muted)] leading-5 truncate">
              部分目录不符合 Neo-Go manifest.yaml 契约或存在路径异常，已跳过加载
            </p>
          </div>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          {onRefresh && (
            <Button
              size="xs"
              variant="secondary"
              disabled={refreshing}
              onClick={onRefresh}
              aria-label="重新扫描插件目录"
            >
              {refreshing ? <Spinner size={12} /> : <RefreshCw className="h-3 w-3" aria-hidden="true" />}
              重新扫描
            </Button>
          )}
          <Button
            size="xs"
            variant="ghost"
            aria-expanded={expanded}
            onClick={() => setExpanded(prev => !prev)}
          >
            {expanded ? (
              <>
                收起
                <ChevronUp className="h-3.5 w-3.5" aria-hidden="true" />
              </>
            ) : (
              <>
                展开详情
                <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
              </>
            )}
          </Button>
        </div>
      </div>

      {expanded && (
        <ul className="space-y-2" aria-label="异常插件目录列表">
          {diagnostics.map(item => {
            const codeMeta = getDiagnosticCodeMeta(item.code)
            return (
              <li key={`${item.directory}:${item.code}`}>
                <Well padding="sm" className="space-y-1.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-1.5 min-w-0">
                      <FolderX className="h-3.5 w-3.5 text-[var(--status-warn)] shrink-0" aria-hidden="true" />
                      <code className="font-mono text-xs font-medium text-[var(--fg-primary)] truncate">
                        {item.directory}
                      </code>
                    </div>
                    <Badge tone={codeMeta.tone}>{codeMeta.label}</Badge>
                  </div>

                  {item.reason && (
                    <p className="text-xs text-[var(--fg-secondary)] leading-5">{item.reason}</p>
                  )}

                  {(item.expected || item.detected.length > 0) && (
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 mp-text-ui text-[var(--fg-muted)]">
                      {item.expected && (
                        <span className="inline-flex items-center gap-1">
                          <span>期望：</span>
                          <code className="font-mono text-[var(--fg-secondary)]">{item.expected}</code>
                        </span>
                      )}
                      {item.detected.length > 0 && (
                        <span className="inline-flex items-center gap-1 flex-wrap">
                          <span>检测到：</span>
                          {item.detected.map(sig => (
                            <code
                              key={sig}
                              className="font-mono rounded px-1.5 py-0.5 bg-[var(--tile-bg)] text-[var(--fg-secondary)]"
                            >
                              {sig}
                            </code>
                          ))}
                        </span>
                      )}
                    </div>
                  )}

                  {item.suggestion && (
                    <p className="text-xs text-[var(--fg-muted)] leading-5">
                      <span className="font-medium text-[var(--fg-secondary)]">修复建议：</span>
                      {item.suggestion}
                    </p>
                  )}
                </Well>
              </li>
            )
          })}
        </ul>
      )}
    </Surface>
  )
}
