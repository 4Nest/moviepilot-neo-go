import path from 'node:path'
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { VitePWA } from 'vite-plugin-pwa'

import { PWA_NAVIGATE_FALLBACK_DENYLIST } from './src/app/pwaDenylist'

export default defineConfig({
  plugins: [
    react(),
    tailwindcss(),
    VitePWA({
      registerType: 'autoUpdate',
      injectRegister: 'auto',
      manifest: {
        name: 'MoviePilot Neo',
        short_name: 'MP Neo',
        description: '新一代影视媒体自动化管理与极速 302 播放平台',
        lang: 'zh-CN',
        theme_color: '#131418',
        background_color: '#131418',
        display: 'standalone',
        start_url: '/',
        scope: '/',
        icons: [
          {
            src: '/icons/icon-192.png',
            sizes: '192x192',
            type: 'image/png',
            purpose: 'any',
          },
          {
            src: '/icons/icon-512.png',
            sizes: '512x512',
            type: 'image/png',
            purpose: 'any maskable',
          },
        ],
      },
      workbox: {
        // 仅预缓存轻量图标，不预缓存全部 50+ 懒加载路由 chunk（由下方 CacheFirst 按需缓存带哈希静态资源，避免首屏/发版全量拉取 3MB+）
        globPatterns: ['icons/*.{svg,png}'],
        cleanupOutdatedCaches: true,
        clientsClaim: true,
        skipWaiting: true,
        navigateFallback: null,
        navigateFallbackDenylist: PWA_NAVIGATE_FALLBACK_DENYLIST,
        runtimeCaching: [
          {
            // 对完整 URL 的 pathname 匹配，确保 http(s)://host/api/... /redirect /emby /Videos /Items 100% 走 NetworkOnly
            urlPattern: ({ url }: { url: URL }) => /^\/(api\/|redirect|emby|Videos\/|Items\/)/.test(url.pathname),
            handler: 'NetworkOnly',
          },
          {
            // 同源带内容哈希的静态 JS/CSS/字体按需 CacheFirst 缓存，排除 HTML 响应防止反代/SSO 登录页投毒缓存
            urlPattern: ({ sameOrigin, url, request }: { sameOrigin: boolean; url: URL; request: Request }) =>
              sameOrigin &&
              request.mode !== 'navigate' &&
              /^\/assets\/.*\.(?:js|css|svg|png|woff2)$/.test(url.pathname),
            handler: 'CacheFirst',
            options: {
              cacheName: 'mp-hashed-assets',
              cacheableResponse: {
                statuses: [200],
              },
              plugins: [
                {
                  cacheWillUpdate: async ({ response }: { response: Response }) => {
                    const ct = (response.headers.get('content-type') || '').toLowerCase()
                    return response.status === 200 && !ct.includes('text/html') ? response : null
                  },
                },
              ],
              expiration: {
                maxEntries: 200,
                maxAgeSeconds: 30 * 24 * 60 * 60,
              },
            },
          },
          {
            // 页面导航请求始终优先走网络获取最新 index.html
            urlPattern: ({ request }: { request: Request }) => request.mode === 'navigate',
            handler: 'NetworkFirst',
            options: {
              cacheName: 'mp-html-pages',
              networkTimeoutSeconds: 3,
            },
          },
        ],
      },
    }),
  ],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, 'src'),
    },
  },
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: process.env.VITE_API_PROXY_TARGET || 'http://127.0.0.1:3001',
        changeOrigin: true,
      },
      '/redirect': {
        target: process.env.VITE_API_PROXY_TARGET || 'http://127.0.0.1:3001',
        changeOrigin: true,
      },
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (id.includes('/src/components/ui/')) {
            if (
              /\/(?:button|badge|card|checkbox|switch|select|skeleton|spinner|shimmer-loader|empty-state|kbd|tooltip|popover|dropdown-menu|dialog|text-field|text-area|separator|scroll-area|avatar|icon-button)-clean\.tsx$|\/shimmer-loader\.tsx$/.test(
                id,
              )
            ) {
              return 'affectui-core'
            }
            if (
              /\/(?:agent-team|cover-flow|empty-calendar|enrichment-orbit|frost-cloud|ghosted-chat|glow-cloud|integration-beam|integration-grid|layer-stack|lead-sourcing|logo-cluster|model-orbit|model-wheel|region-dach|side-folder|tab-overload|team-invite|logo-marquee-clean|testimonial-wall-clean)\.tsx$/.test(
                id,
              )
            ) {
              return 'affectui-illustrations'
            }
            return 'affectui-widgets'
          }
          if (!id.includes('node_modules')) return
          if (
            id.includes('/node_modules/react/') ||
            id.includes('/node_modules/react-dom/') ||
            id.includes('/node_modules/scheduler/') ||
            id.includes('/node_modules/react-router/') ||
            id.includes('/node_modules/react-router-dom/')
          ) {
            return 'react-vendor'
          }
          if (id.includes('/node_modules/@tanstack/react-query/') || id.includes('/node_modules/zustand/')) {
            return 'query-vendor'
          }
          if (id.includes('/node_modules/@xyflow/')) {
            return 'xyflow-vendor'
          }
          if (id.includes('/node_modules/@radix-ui/')) {
            return 'radix-vendor'
          }
          if (id.includes('/node_modules/lucide-react/')) {
            return 'icons-vendor'
          }
        },
      },
    },
  },
})
