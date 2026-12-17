# 社区插件前端 Bridge 客户端与 `mp-plugin-bridge` v1 协议文档

> 适用于 `trust_level: community`（或 `mount_protocol: iframe`）的沙箱插件前端面板。
> 客户端源码位于 `pkg/pluginsdk/ui/bridge.js`，宿主同时在 `/plugin-bridge.js` 提供同一份零依赖脚本。

---

## 1. 安全模型与运行机制

社区插件运行在无同源权限的沙箱 `<iframe>` 中：

```html
<iframe
  sandbox="allow-scripts allow-forms"
  referrerpolicy="no-referrer"
  src="/api/v1/plugin/assets/<pluginId>/ui/index.html?v=<version>-<sha8>"
></iframe>
```

- **禁止 `allow-same-origin`**：iframe 处于独立 opaque origin（`origin === "null"`），无法读取主站 `localStorage`、Cookie 或父页面 DOM。
- **受限能力桥**：插件内通过 `window.mpBridge` 经 `window.parent.postMessage` 向宿主请求能力；宿主严格校验 `event.source === iframe.contentWindow`，并将所有 `fetch` / `signUrl` 请求限定在 `/api/v1/plugin/proxy/<pluginId>/` 前缀内，由宿主代为附加会话鉴权头并剥离伪造 `X-MP-*` 头。

---

## 2. 引入方式

插件可在 `ui/index.html` 中任选以下一种方式引入（零构建、零外部依赖）：

1. **直接引用宿主提供的静态路径**（推荐，随主站升级自动同步）：
   ```html
   <script src="/plugin-bridge.js"></script>
   ```
2. **随插件包内联分发**：将仓库 `pkg/pluginsdk/ui/bridge.js` 复制到插件 `ui/bridge.js`：
   ```html
   <script src="./bridge.js"></script>
   ```

脚本加载后会在全局暴露 `window.mpBridge`；若检测到当前处于 iframe 内（`window.parent !== window`），会在 DOM 就绪后自动发送 `ready` 握手并启动 `ResizeObserver` 高度自适应上报。

---

## 3. `mp-plugin-bridge` v1 消息协议

所有消息均使用 `channel: "mp-plugin-bridge"` 与 `version: 1`。

### 3.1 iframe → 宿主（出站消息）

| `type` | 字段 | 说明 |
| --- | --- | --- |
| `ready` | `{ channel, version, type: 'ready' }` | 通知宿主面板已就绪，触发宿主立即推送当前主题 `theme` |
| `resize` | `{ channel, version, type: 'resize', height: number }` | 上报内容高度（px），宿主会自动钳位在 `[200, 4096]` |
| `request` | `{ channel, version, type: 'request', id: string, method, payload }` | 发起能力调用，必须携带唯一 `id` 用于匹配响应 |

### 3.2 宿主 → iframe（入站消息）

| `type` | 字段 | 说明 |
| --- | --- | --- |
| `response` | `{ channel, version, type: 'response', id: string, ok: boolean, data?, error? }` | 对应 `request.id` 的异步响应；`ok: false` 时 `error` 为错误描述 |
| `theme` | `{ channel, version, type: 'theme', theme: 'dark' \| 'light' }` | 宿主在 `ready`、iframe `load` 及主题切换时主动推送 |

### 3.3 支持的 `method` 与 `payload`（严格对齐 `hostBridge.ts`）

| `method` | `payload` | 成功返回 `data` |
| --- | --- | --- |
| `fetch` | `{ path?, url?, method?, headers?, body?, bodyEncoding?: 'base64' }` | `{ status, statusText, ok, headers, body, bodyEncoding: 'text' \| 'base64' }` |
| `signUrl` | `{ path: string }` | `{ url: string }`（60s 短时代理签名 URL） |
| `toast` | `{ level?: 'info' \| 'success' \| 'warning' \| 'error', title: string, description?: string }` | `{ shown: true }`（`title` 不能为空） |
| `navigate` | `{ to: string }` | `{ navigated: true }`（仅允许站内 `/` 开头相对路径） |
| `getTheme` | `{}` | `{ theme: 'dark' \| 'light' }` |
| `openLogModal` | `{ traceId?: string, search?: string }` | `{ opened: true }` |

---

## 4. `window.mpBridge` API 参考

### 4.1 生命周期与高度上报
- `mpBridge.ready(): void` — 手动发送 `ready` 握手。
- `mpBridge.resize(height?: number): void` — 上报指定高度；省略 `height` 时自动测量 `documentElement.scrollHeight` / `body.scrollHeight`。
- `mpBridge.observeResize(targetEl?: HTMLElement): () => void` — 使用 `ResizeObserver` + `window.resize` 自动上报高度，返回停止监听函数。
- `mpBridge.configure({ timeoutMs?: number }): void` — 设置默认请求超时（默认 `30000` ms）。
- `mpBridge.destroy(): void` — 清理消息监听、ResizeObserver 与挂起请求定时器。

### 4.2 宿主能力调用（均返回 `Promise`）
- `mpBridge.fetch(path, init?)`
  - `init` 支持 `{ method, headers, body, bodyEncoding, timeoutMs }`。
  - `body` 为普通对象时自动 `JSON.stringify` 并补充 `Content-Type: application/json`；为 `ArrayBuffer` / `Uint8Array` 时自动编码为 `bodyEncoding: 'base64'`。
  - 返回值除包含 `{ status, statusText, ok, headers, body, bodyEncoding }` 原始字段外，还提供标准辅助方法 `.text()`、`.json()`、`.arrayBuffer()`。
- `mpBridge.signUrl(path)` — 返回签发后的 URL 字符串 `Promise<string>`。
- `mpBridge.toast(level, title, description?)` 或 `mpBridge.toast({ level, title, description })` — 触发宿主通知提示。
- `mpBridge.navigate(to)` — 站内路由跳转（仅限 `/` 开头相对路径）。
- `mpBridge.getTheme()` — 获取当前主题 `'dark' | 'light'`，并同步 `document.documentElement[data-theme]`。
- `mpBridge.onThemeChange(listener)` — 订阅主题变更，返回取消订阅函数 `() => void`。
- `mpBridge.openLogModal({ traceId?, search? })` — 打开当前插件作用域的宿主日志弹窗。

---

## 5. 最小可运行社区插件 HTML 面板示例

将以下文件保存为插件包内的 `ui/index.html`（无需打包构建即可在 `community` 沙箱 iframe 中运行）：

```html
<!doctype html>
<html lang="zh-CN">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <title>社区插件最小面板示例</title>
    <style>
      :root {
        --bg: #14161a;
        --fg: #f3f4f6;
        --muted: #9ca3af;
        --border: rgba(255, 255, 255, 0.12);
        --accent: #3b82f6;
      }
      html[data-theme='light'] {
        --bg: #ffffff;
        --fg: #111827;
        --muted: #6b7280;
        --border: rgba(0, 0, 0, 0.12);
      }
      body {
        margin: 0;
        padding: 16px;
        font-family: system-ui, -apple-system, sans-serif;
        background: var(--bg);
        color: var(--fg);
      }
      .card {
        border: 1px solid var(--border);
        border-radius: 10px;
        padding: 16px;
      }
      .row {
        display: flex;
        gap: 8px;
        margin-top: 12px;
      }
      button {
        padding: 6px 12px;
        border-radius: 6px;
        border: 1px solid var(--border);
        background: var(--accent);
        color: #fff;
        cursor: pointer;
      }
      pre {
        margin-top: 12px;
        padding: 10px;
        border-radius: 6px;
        border: 1px solid var(--border);
        color: var(--muted);
        overflow-x: auto;
        font-size: 12px;
      }
    </style>
  </head>
  <body>
    <div class="card">
      <h3>社区插件状态面板</h3>
      <p id="theme-label">当前主题：加载中...</p>
      <div class="row">
        <button id="btn-status" type="button">拉取插件状态</button>
        <button id="btn-logs" type="button">查看插件日志</button>
      </div>
      <pre id="output">点击上方按钮通过 mpBridge 请求插件代理接口...</pre>
    </div>

    <script src="/plugin-bridge.js"></script>
    <script>
      ;(function () {
        var themeLabel = document.getElementById('theme-label')
        var output = document.getElementById('output')

        function renderTheme(theme) {
          themeLabel.textContent = '当前主题：' + theme
        }

        window.mpBridge.onThemeChange(renderTheme)
        window.mpBridge.getTheme().then(renderTheme).catch(function () {})

        document.getElementById('btn-status').addEventListener('click', function () {
          window.mpBridge
            .fetch('/status')
            .then(function (res) {
              if (!res.ok) throw new Error('HTTP ' + res.status)
              return res.json()
            })
            .then(function (data) {
              output.textContent = JSON.stringify(data, null, 2)
              window.mpBridge.toast('success', '状态刷新成功')
              window.mpBridge.resize()
            })
            .catch(function (err) {
              output.textContent = '请求失败: ' + err.message
              window.mpBridge.toast('error', '请求失败', err.message)
              window.mpBridge.resize()
            })
        })

        document.getElementById('btn-logs').addEventListener('click', function () {
          window.mpBridge.openLogModal()
        })
      })()
    </script>
  </body>
</html>
```
