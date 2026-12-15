/**
 * 登录成功后的一次性「幕启舒展（Curtain Aperture）」进场转场协调工具：
 * 仅在刚完成登录跳转后的 5 秒窗口内消费一次，日常刷新与切页绝不重复播放。
 */
export const LOGIN_ENTRANCE_KEY = 'mp-neo-login-entrance-ts'

const LOGIN_ENTRANCE_TTL_MS = 5000

/**
 * 标记即将执行登录进场动画（由 LoginPage 在鉴权通过时写入）。
 */
export function markLoginEntrance(): void {
  try {
    sessionStorage.setItem(LOGIN_ENTRANCE_KEY, String(Date.now()))
  } catch {
    // 忽略无痕模式或受限存储环境
  }
}

/**
 * 消费一次性登录进场标记（由 AppShell 首次挂载时读取并立即清除）。
 */
export function consumeLoginEntrance(): boolean {
  try {
    const raw = sessionStorage.getItem(LOGIN_ENTRANCE_KEY)
    if (!raw) return false
    sessionStorage.removeItem(LOGIN_ENTRANCE_KEY)
    const ts = Number(raw)
    if (!Number.isFinite(ts)) return false
    const elapsed = Date.now() - ts
    return elapsed >= 0 && elapsed <= LOGIN_ENTRANCE_TTL_MS
  } catch {
    return false
  }
}

/**
 * 判断当前环境是否应跳过登录退场等待，直接瞬切跳转：
 * - 用户开启系统「减少动态效果」（prefers-reduced-motion: reduce）
 * - 测试环境（jsdom 无 matchMedia 或 UA 含 jsdom）
 */
export function shouldSkipLoginTransition(): boolean {
  if (typeof window === 'undefined') return true
  if (typeof navigator !== 'undefined' && /jsdom/i.test(navigator.userAgent)) return true
  if (typeof window.matchMedia !== 'function') return true
  try {
    return window.matchMedia('(prefers-reduced-motion: reduce)').matches
  } catch {
    return false
  }
}
