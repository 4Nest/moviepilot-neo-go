import { useEffect, useState } from 'react'
import { AlertCircle, AlertTriangle, CheckCircle2, Info, Pencil, RefreshCw, ShieldCheck } from 'lucide-react'
import {
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Spinner,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import type { CustomFilterRule, StructuredFilterProfile } from './settingsTypes'

export interface FilterDiagnosticIssue {
  code: string
  severity: 'error' | 'warning' | 'info'
  profile: string
  related_profile?: string
  scope: string
  title: string
  detail: string
  suggestion?: string
}

export interface FilterDiagnosticReport {
  summary: {
    total: number
    errors: number
    warnings: number
    infos: number
    profile_count: number
    enabled_count: number
  }
  issues: FilterDiagnosticIssue[]
}

const SCOPE_LABELS: Record<string, string> = {
  L1: 'L1 硬门槛',
  L2: 'L2 品质分档',
  L3: 'L3 特征加权',
  Routing: '分类路由',
}

export function FilterRuleDiagnoseModal({
  open,
  profiles,
  customRules,
  onOpenChange,
  onEditProfile,
}: {
  open: boolean
  profiles: StructuredFilterProfile[]
  customRules: CustomFilterRule[]
  onOpenChange: (open: boolean) => void
  onEditProfile: (profileName: string) => void
}) {
  const [loading, setLoading] = useState(false)
  const [report, setReport] = useState<FilterDiagnosticReport | null>(null)
  const [errorMsg, setErrorMsg] = useState<string | null>(null)

  const runDiagnose = async () => {
    setLoading(true)
    setErrorMsg(null)
    try {
      const res = await api.post<{ success?: boolean; data?: FilterDiagnosticReport; message?: string }>(
        'system/rules/diagnose',
        { profiles, custom_rules: customRules },
      )
      const data = res?.data
      if (!data || !data.summary) {
        throw new Error(res?.message || '未获取到规则体检报告')
      }
      setReport(data)
    } catch (err) {
      const msg = err instanceof Error ? err.message : '规则体检失败'
      setErrorMsg(msg)
      toast.error(msg)
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    if (open) {
      void runDiagnose()
    }
    // 弹窗打开或规则组变动时自动重新体检
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, profiles, customRules])

  const hasProfile = (name: string) => profiles.some(p => p.name.trim() === name.trim())

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <ShieldCheck className="h-4 w-4 text-[var(--accent-primary)]" />
            过滤规则冲突体检
          </DialogTitle>
          <DialogDescription>
            静态扫描前置门禁冲突、L1 封死 L2 档位、档位前序遮蔽、排除正则重复及分类路由重叠。
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="space-y-4">
          {loading && !report ? (
            <div className="flex items-center justify-center gap-2 py-12 text-xs text-[var(--fg-muted)]">
              <Spinner size={16} />
              <span>正在静态扫描 {profiles.length} 个规则组...</span>
            </div>
          ) : errorMsg ? (
            <div className="rounded-lg border border-[var(--status-err)]/30 bg-[var(--status-err-bg)] px-4 py-3 text-xs text-[var(--status-err)]">
              {errorMsg}
            </div>
          ) : report ? (
            <>
              {/* 顶部体检摘要栏 */}
              <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
                <div className="rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-elevated)] px-3 py-2">
                  <div className="mp-text-ui text-[var(--fg-muted)]">已扫规则组</div>
                  <div className="mt-1 text-base font-semibold tabular-nums text-[var(--fg-primary)]">
                    {report.summary.enabled_count}
                    <span className="ml-1 text-xs font-normal text-[var(--fg-muted)]">
                      / {report.summary.profile_count} 启用
                    </span>
                  </div>
                </div>
                <div className="rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-elevated)] px-3 py-2">
                  <div className="mp-text-ui text-[var(--fg-muted)]">严重错误</div>
                  <div
                    className={`mt-1 text-base font-semibold tabular-nums ${
                      report.summary.errors > 0 ? 'text-[var(--status-err)]' : 'text-[var(--fg-primary)]'
                    }`}
                  >
                    {report.summary.errors}
                  </div>
                </div>
                <div className="rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-elevated)] px-3 py-2">
                  <div className="mp-text-ui text-[var(--fg-muted)]">冲突 / 重复警告</div>
                  <div
                    className={`mt-1 text-base font-semibold tabular-nums ${
                      report.summary.warnings > 0 ? 'text-[var(--status-warn)]' : 'text-[var(--fg-primary)]'
                    }`}
                  >
                    {report.summary.warnings}
                  </div>
                </div>
                <div className="rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-elevated)] px-3 py-2">
                  <div className="mp-text-ui text-[var(--fg-muted)]">优化建议</div>
                  <div className="mt-1 text-base font-semibold tabular-nums text-[var(--fg-primary)]">
                    {report.summary.infos}
                  </div>
                </div>
              </div>

              {/* 体检结果列表 */}
              {report.issues.length === 0 ? (
                <div className="rounded-xl border border-[var(--status-ok)]/30 bg-[var(--status-ok-bg)] px-4 py-6 flex flex-col items-center justify-center gap-2 text-center">
                  <CheckCircle2 className="h-6 w-6 text-[var(--status-ok)]" />
                  <div className="text-sm font-semibold text-[var(--fg-primary)]">全部规则健康，未发现冲突或重复配置</div>
                  <p className="text-xs text-[var(--fg-secondary)]">
                    前置门禁、L1 屏蔽项、L2 品质分档顺序及自动分类路由均逻辑自洽。
                  </p>
                </div>
              ) : (
                <div className="space-y-3 max-h-[52vh] overflow-y-auto pr-1">
                  {report.issues.map((issue, idx) => {
                    const sevConfig =
                      issue.severity === 'error'
                        ? {
                            tone: 'err' as const,
                            label: '错误',
                            icon: <AlertCircle className="h-4 w-4 text-[var(--status-err)] shrink-0 mt-0.5" />,
                            border: 'border-[var(--status-err)]/30',
                          }
                        : issue.severity === 'warning'
                          ? {
                              tone: 'warn' as const,
                              label: '警告',
                              icon: <AlertTriangle className="h-4 w-4 text-[var(--status-warn)] shrink-0 mt-0.5" />,
                              border: 'border-[var(--status-warn)]/30',
                            }
                          : {
                              tone: 'info' as const,
                              label: '建议',
                              icon: <Info className="h-4 w-4 text-[var(--status-info)] shrink-0 mt-0.5" />,
                              border: 'border-[var(--border-subtle)]',
                            }

                    return (
                      <div
                        key={`${issue.code}-${issue.profile}-${idx}`}
                        className={`rounded-lg border ${sevConfig.border} bg-[var(--bg-surface)] p-3 space-y-2`}
                      >
                        <div className="flex flex-wrap items-start justify-between gap-2">
                          <div className="flex items-start gap-2 min-w-0">
                            {sevConfig.icon}
                            <div className="min-w-0 space-y-1">
                              <div className="flex flex-wrap items-center gap-2">
                                <span className="text-[13px] font-semibold text-[var(--fg-primary)]">{issue.title}</span>
                                <Badge tone={sevConfig.tone}>{sevConfig.label}</Badge>
                                <Badge tone="neutral">{SCOPE_LABELS[issue.scope] || issue.scope}</Badge>
                              </div>
                              <div className="flex flex-wrap items-center gap-2 mp-text-ui text-[var(--fg-muted)]">
                                <span>规则组：{issue.profile}</span>
                                {issue.related_profile && <span>关联：{issue.related_profile}</span>}
                              </div>
                            </div>
                          </div>

                          {hasProfile(issue.profile) && (
                            <Button
                              size="xs"
                              variant="secondary"
                              onClick={() => {
                                onOpenChange(false)
                                onEditProfile(issue.profile)
                              }}
                            >
                              <Pencil className="h-3 w-3" /> 编辑规则组
                            </Button>
                          )}
                        </div>

                        <p className="text-xs leading-5 text-[var(--fg-secondary)] pl-6">{issue.detail}</p>
                        {issue.suggestion && (
                          <p className="text-xs leading-5 text-[var(--fg-primary)] pl-6">
                            <span className="font-medium text-[var(--accent-primary)]">建议：</span>
                            {issue.suggestion}
                          </p>
                        )}
                      </div>
                    )
                  })}
                </div>
              )}
            </>
          ) : null}
        </DialogBody>

        <DialogFooter>
          <Button size="sm" variant="secondary" loading={loading} onClick={() => void runDiagnose()}>
            <RefreshCw className="h-3.5 w-3.5" /> 重新扫描
          </Button>
          <Button size="sm" variant="primary" onClick={() => onOpenChange(false)}>
            关闭
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
