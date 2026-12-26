import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import React from 'react'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { RouterProvider, createMemoryRouter } from 'react-router-dom'
import { NotFoundPage, SetupRouteGuard, routes } from './router'
import { useAuthStore } from '@/stores/authStore'

afterEach(() => {
  cleanup()
  useAuthStore.getState().resetSession()
})

const NativeRequest = globalThis.Request
class JsdomSafeRequest extends NativeRequest {
  constructor(input: RequestInfo | URL, init?: RequestInit) {
    const { signal: _signal, ...rest } = init ?? {}
    void _signal
    super(input, rest)
  }
}
beforeAll(() => vi.stubGlobal('Request', JsdomSafeRequest))
afterAll(() => vi.unstubAllGlobals())

describe('NotFoundPage 与路由兜底回归', () => {
  it('渲染「页面不存在」与当前访问路径，并支持「返回仪表板」与「返回上一页」导航', async () => {
    const testRouter = createMemoryRouter(
      [
        { path: '/', element: <p>仪表板首页</p> },
        { path: '/sites', element: <p>站点管理页</p> },
        { path: '*', element: <NotFoundPage /> },
      ],
      { initialEntries: ['/sites', '/does-not-exist/demo'], initialIndex: 1 },
    )

    render(<RouterProvider router={testRouter} />)

    expect(screen.getByRole('heading', { level: 1, name: '页面不存在' })).toBeInTheDocument()
    expect(screen.getByText('/does-not-exist/demo')).toBeInTheDocument()

    // 点击「返回上一页」应回到历史栈前一条 /sites
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: '返回上一页' }))
    })
    expect(await screen.findByText('站点管理页')).toBeInTheDocument()

    // 再次进入不存在路径并点击「返回仪表板」应跳转 /
    await act(async () => {
      await testRouter.navigate('/unknown-route')
    })
    expect(screen.getByText('/unknown-route')).toBeInTheDocument()
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: '返回仪表板' }))
    })
    expect(await screen.findByText('仪表板首页')).toBeInTheDocument()
  })

  it('router.tsx 通配符路由挂载 NotFoundPage 且 PageFallback 使用原生 mp-anim-fade-in', async () => {
    const fs = await import('node:fs')
    const path = await import('node:path')
    const src = fs.readFileSync(path.resolve(__dirname, 'router.tsx'), 'utf8')
    expect(src).toContain('mp-anim-fade-in')
    expect(src).not.toContain('animate-in fade-in')

    const appRoute = routes.find(r => r.path === '/')
    const innerChildren = appRoute?.children?.[0]?.children ?? []
    const wildcard = innerChildren.find(c => 'path' in c && c.path === '*')
    expect(wildcard).toBeDefined()
    expect((wildcard?.element as React.ReactElement)?.type).toBe(NotFoundPage)
  })

  it('/setup 路由挂载 SetupRouteGuard：普通成员重定向 /recommend，未登录重定向 /login，管理员放行', async () => {
    const setupRoute = routes.find(r => r.path === '/setup')
    expect(setupRoute).toBeDefined()
    expect((setupRoute?.element as React.ReactElement)?.type).toBe(SetupRouteGuard)

    // 1. 已登录普通成员访问 /setup -> 重定向 /recommend
    useAuthStore.setState({
      token: 'tok-member',
      user: { id: 2, name: 'member-user', is_superuser: false },
      hydrated: true,
    })
    const memberRouter = createMemoryRouter(
      [
        { path: '/setup', element: <SetupRouteGuard><div>向导主体</div></SetupRouteGuard> },
        { path: '/recommend', element: <div>推荐页首页</div> },
        { path: '/login', element: <div>登录页</div> },
      ],
      { initialEntries: ['/setup'] },
    )
    const rMember = render(<RouterProvider router={memberRouter} />)
    expect(await screen.findByText('推荐页首页')).toBeInTheDocument()
    expect(screen.queryByText('向导主体')).not.toBeInTheDocument()
    rMember.unmount()

    // 2. 已水合匿名用户访问 /setup -> 重定向 /login
    useAuthStore.setState({ token: null, user: null, hydrated: true })
    const anonRouter = createMemoryRouter(
      [
        { path: '/setup', element: <SetupRouteGuard><div>向导主体</div></SetupRouteGuard> },
        { path: '/recommend', element: <div>推荐页首页</div> },
        { path: '/login', element: <div>登录页</div> },
      ],
      { initialEntries: ['/setup'] },
    )
    const rAnon = render(<RouterProvider router={anonRouter} />)
    expect(await screen.findByText('登录页')).toBeInTheDocument()
    expect(screen.queryByText('向导主体')).not.toBeInTheDocument()
    rAnon.unmount()

    // 3. 超级管理员访问 /setup -> 放行
    useAuthStore.setState({
      token: 'tok-admin',
      user: { id: 1, name: 'admin', is_superuser: true },
      hydrated: true,
    })
    const adminRouter = createMemoryRouter(
      [
        { path: '/setup', element: <SetupRouteGuard><div>向导主体</div></SetupRouteGuard> },
        { path: '/recommend', element: <div>推荐页首页</div> },
      ],
      { initialEntries: ['/setup'] },
    )
    render(<RouterProvider router={adminRouter} />)
    expect(await screen.findByText('向导主体')).toBeInTheDocument()
  })
})
