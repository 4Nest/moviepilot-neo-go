/*!
 * MoviePilot-Neo-Go Community Plugin Bridge Client (mp-plugin-bridge v1)
 * Zero-dependency browser client for sandboxed community plugin iframes.
 * Exposes `window.mpBridge` in browser environments.
 */
(function (root, factory) {
  if (typeof module === 'object' && module.exports) {
    module.exports = factory()
  } else {
    var bridge = factory()
    root.mpBridge = bridge
    if (typeof window !== 'undefined' && window.parent && window.parent !== window) {
      var boot = function () {
        bridge.ready()
        bridge.observeResize()
      }
      if (typeof document !== 'undefined' && document.readyState === 'loading') {
        document.addEventListener('DOMContentLoaded', boot, { once: true })
      } else {
        boot()
      }
    }
  }
})(typeof globalThis !== 'undefined' ? globalThis : typeof window !== 'undefined' ? window : this, function () {
  'use strict'

  var CHANNEL = 'mp-plugin-bridge'
  var VERSION = 1
  var DEFAULT_TIMEOUT_MS = 30000

  function decodeBase64ToBytes(b64) {
    var bin = atob(b64)
    var out = new Uint8Array(bin.length)
    for (var i = 0; i < bin.length; i += 1) {
      out[i] = bin.charCodeAt(i)
    }
    return out
  }

  function encodeBytesToBase64(bytes) {
    var bin = ''
    var chunk = 0x8000
    for (var i = 0; i < bytes.length; i += chunk) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk))
    }
    return btoa(bin)
  }

  function normalizeHeaders(rawHeaders) {
    var out = {}
    if (!rawHeaders) return out
    if (typeof Headers !== 'undefined' && rawHeaders instanceof Headers) {
      rawHeaders.forEach(function (v, k) {
        out[k] = v
      })
      return out
    }
    if (Array.isArray(rawHeaders)) {
      for (var i = 0; i < rawHeaders.length; i += 1) {
        var pair = rawHeaders[i]
        if (pair && pair.length >= 2) {
          out[String(pair[0])] = String(pair[1])
        }
      }
      return out
    }
    if (typeof rawHeaders === 'object') {
      var keys = Object.keys(rawHeaders)
      for (var j = 0; j < keys.length; j += 1) {
        var k = keys[j]
        if (rawHeaders[k] !== undefined && rawHeaders[k] !== null) {
          out[k] = String(rawHeaders[k])
        }
      }
    }
    return out
  }

  function hasHeaderIgnoreCase(headers, targetName) {
    var lower = targetName.toLowerCase()
    var keys = Object.keys(headers)
    for (var i = 0; i < keys.length; i += 1) {
      if (keys[i].toLowerCase() === lower) return true
    }
    return false
  }

  function buildFetchResponse(raw) {
    var res = raw && typeof raw === 'object' ? raw : {}
    var status = typeof res.status === 'number' ? res.status : 0
    var statusText = typeof res.statusText === 'string' ? res.statusText : ''
    var ok = typeof res.ok === 'boolean' ? res.ok : status >= 200 && status < 300
    var headers = res.headers && typeof res.headers === 'object' ? res.headers : {}
    var body = typeof res.body === 'string' ? res.body : ''
    var bodyEncoding = res.bodyEncoding === 'base64' ? 'base64' : 'text'

    var textFn = function () {
      if (bodyEncoding === 'base64') {
        var bytes = decodeBase64ToBytes(body)
        if (typeof TextDecoder !== 'undefined') {
          return Promise.resolve(new TextDecoder().decode(bytes))
        }
        return Promise.resolve(atob(body))
      }
      return Promise.resolve(body)
    }

    var arrayBufferFn = function () {
      if (bodyEncoding === 'base64') {
        var bytes = decodeBase64ToBytes(body)
        return Promise.resolve(bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength))
      }
      if (typeof TextEncoder !== 'undefined') {
        var encoded = new TextEncoder().encode(body)
        return Promise.resolve(encoded.buffer.slice(encoded.byteOffset, encoded.byteOffset + encoded.byteLength))
      }
      return Promise.resolve(new ArrayBuffer(0))
    }

    var jsonFn = function () {
      return textFn().then(function (txt) {
        return JSON.parse(txt)
      })
    }

    return {
      status: status,
      statusText: statusText,
      ok: ok,
      headers: headers,
      body: body,
      bodyEncoding: bodyEncoding,
      text: textFn,
      json: jsonFn,
      arrayBuffer: arrayBufferFn,
    }
  }

  function createMpBridge(options) {
    var opts = options || {}
    var targetWindow = opts.targetWindow || (typeof window !== 'undefined' ? window.parent : null)
    var listenWindow = opts.listenWindow || (typeof window !== 'undefined' ? window : null)
    var defaultTimeoutMs = typeof opts.timeoutMs === 'number' && opts.timeoutMs > 0 ? opts.timeoutMs : DEFAULT_TIMEOUT_MS

    var seq = 0
    var currentTheme = 'dark'
    var pending = new Map()
    var themeListeners = new Set()
    var stopResizeObserve = null
    var destroyed = false

    function postToHost(msg) {
      if (destroyed || !targetWindow || typeof targetWindow.postMessage !== 'function') {
        return
      }
      targetWindow.postMessage(msg, '*')
    }

    function applyTheme(nextTheme) {
      if (nextTheme !== 'dark' && nextTheme !== 'light') return
      currentTheme = nextTheme
      if (typeof document !== 'undefined' && document.documentElement) {
        document.documentElement.setAttribute('data-theme', nextTheme)
      }
      themeListeners.forEach(function (listener) {
        try {
          listener(nextTheme)
        } catch (_err) {
          // 忽略单个监听器异常，避免影响其余订阅方
        }
      })
    }

    function handleMessage(event) {
      if (destroyed) return
      if (targetWindow && event && event.source && event.source !== targetWindow) {
        return
      }
      var msg = event ? event.data : null
      if (!msg || typeof msg !== 'object' || msg.channel !== CHANNEL) {
        return
      }

      if (msg.type === 'theme') {
        applyTheme(msg.theme)
        return
      }

      if (msg.type === 'response' && typeof msg.id === 'string') {
        var entry = pending.get(msg.id)
        if (!entry) return
        pending.delete(msg.id)
        clearTimeout(entry.timer)
        if (msg.ok) {
          entry.resolve(msg.data)
        } else {
          entry.reject(new Error(msg.error || 'Plugin bridge request failed'))
        }
      }
    }

    if (listenWindow && typeof listenWindow.addEventListener === 'function') {
      listenWindow.addEventListener('message', handleMessage)
    }

    function request(method, payload, reqOpts) {
      if (destroyed) {
        return Promise.reject(new Error('Plugin bridge has been destroyed'))
      }
      if (!targetWindow || typeof targetWindow.postMessage !== 'function') {
        return Promise.reject(new Error('Plugin bridge host window is unavailable'))
      }

      seq += 1
      var id = 'mpb-' + Date.now() + '-' + seq
      var timeoutMs =
        reqOpts && typeof reqOpts.timeoutMs === 'number' && reqOpts.timeoutMs > 0
          ? reqOpts.timeoutMs
          : defaultTimeoutMs

      return new Promise(function (resolve, reject) {
        var timer = setTimeout(function () {
          if (!pending.has(id)) return
          pending.delete(id)
          reject(new Error('Plugin bridge request timed out (' + method + ', ' + timeoutMs + 'ms)'))
        }, timeoutMs)

        pending.set(id, {
          resolve: resolve,
          reject: reject,
          timer: timer,
        })

        postToHost({
          channel: CHANNEL,
          version: VERSION,
          type: 'request',
          id: id,
          method: method,
          payload: payload || {},
        })
      })
    }

    function ready() {
      postToHost({
        channel: CHANNEL,
        version: VERSION,
        type: 'ready',
      })
    }

    function measureHeight(targetEl) {
      if (targetEl && typeof targetEl.scrollHeight === 'number') {
        return targetEl.scrollHeight
      }
      if (typeof document !== 'undefined') {
        var docEl = document.documentElement
        var bodyEl = document.body
        return Math.max(docEl ? docEl.scrollHeight : 0, bodyEl ? bodyEl.scrollHeight : 0)
      }
      return 0
    }

    function resize(height) {
      var h = typeof height === 'number' ? height : measureHeight()
      if (typeof h === 'number' && Number.isFinite(h) && h > 0) {
        postToHost({
          channel: CHANNEL,
          version: VERSION,
          type: 'resize',
          height: Math.ceil(h),
        })
      }
    }

    function observeResize(targetEl) {
      if (stopResizeObserve) {
        stopResizeObserve()
        stopResizeObserve = null
      }
      var el = targetEl || (typeof document !== 'undefined' ? document.body || document.documentElement : null)
      var onResize = function () {
        resize(el ? measureHeight(el) : undefined)
      }

      var ro = null
      if (el && typeof ResizeObserver !== 'undefined') {
        ro = new ResizeObserver(onResize)
        ro.observe(el)
      }
      if (listenWindow && typeof listenWindow.addEventListener === 'function') {
        listenWindow.addEventListener('resize', onResize)
      }
      onResize()

      stopResizeObserve = function () {
        if (ro) ro.disconnect()
        if (listenWindow && typeof listenWindow.removeEventListener === 'function') {
          listenWindow.removeEventListener('resize', onResize)
        }
      }
      return stopResizeObserve
    }

    function bridgeFetch(path, init) {
      var optsObj = init && typeof init === 'object' ? init : {}
      var method = typeof optsObj.method === 'string' ? optsObj.method.toUpperCase() : 'GET'
      var headers = normalizeHeaders(optsObj.headers)
      var body = optsObj.body
      var bodyEncoding = optsObj.bodyEncoding

      if (body !== undefined && body !== null && method !== 'GET' && method !== 'HEAD') {
        if (typeof ArrayBuffer !== 'undefined' && body instanceof ArrayBuffer) {
          body = encodeBytesToBase64(new Uint8Array(body))
          bodyEncoding = 'base64'
        } else if (typeof Uint8Array !== 'undefined' && body instanceof Uint8Array) {
          body = encodeBytesToBase64(body)
          bodyEncoding = 'base64'
        } else if (typeof URLSearchParams !== 'undefined' && body instanceof URLSearchParams) {
          body = body.toString()
          if (!hasHeaderIgnoreCase(headers, 'content-type')) {
            headers['Content-Type'] = 'application/x-www-form-urlencoded;charset=UTF-8'
          }
        } else if (typeof body !== 'string') {
          body = JSON.stringify(body)
          if (!hasHeaderIgnoreCase(headers, 'content-type')) {
            headers['Content-Type'] = 'application/json'
          }
        }
      }

      var payload = {
        path: String(path || ''),
        method: method,
        headers: headers,
      }
      if (body !== undefined && body !== null && method !== 'GET' && method !== 'HEAD') {
        payload.body = body
        if (bodyEncoding) {
          payload.bodyEncoding = bodyEncoding
        }
      }

      return request('fetch', payload, { timeoutMs: optsObj.timeoutMs }).then(buildFetchResponse)
    }

    function signUrl(path, reqOpts) {
      return request('signUrl', { path: String(path || '') }, reqOpts).then(function (data) {
        return data && typeof data.url === 'string' ? data.url : ''
      })
    }

    function toast(levelOrOpts, title, description) {
      var payload
      if (levelOrOpts && typeof levelOrOpts === 'object') {
        payload = {
          level: levelOrOpts.level || 'info',
          title: levelOrOpts.title || '',
          description: levelOrOpts.description,
        }
      } else {
        payload = {
          level: levelOrOpts || 'info',
          title: title || '',
          description: description,
        }
      }
      return request('toast', payload)
    }

    function navigate(to) {
      return request('navigate', { to: String(to || '') })
    }

    function getTheme() {
      return request('getTheme', {}).then(function (data) {
        if (data && (data.theme === 'dark' || data.theme === 'light')) {
          applyTheme(data.theme)
          return data.theme
        }
        return currentTheme
      })
    }

    function onThemeChange(listener) {
      if (typeof listener !== 'function') {
        return function () {}
      }
      themeListeners.add(listener)
      return function () {
        themeListeners.delete(listener)
      }
    }

    function openLogModal(logOpts) {
      var payload = {}
      if (logOpts && typeof logOpts === 'object') {
        if (logOpts.traceId) payload.traceId = logOpts.traceId
        if (logOpts.search) payload.search = logOpts.search
      }
      return request('openLogModal', payload)
    }

    function configure(nextOpts) {
      if (nextOpts && typeof nextOpts.timeoutMs === 'number' && nextOpts.timeoutMs > 0) {
        defaultTimeoutMs = nextOpts.timeoutMs
      }
    }

    function destroy() {
      destroyed = true
      if (stopResizeObserve) {
        stopResizeObserve()
        stopResizeObserve = null
      }
      if (listenWindow && typeof listenWindow.removeEventListener === 'function') {
        listenWindow.removeEventListener('message', handleMessage)
      }
      pending.forEach(function (entry) {
        clearTimeout(entry.timer)
        entry.reject(new Error('Plugin bridge destroyed'))
      })
      pending.clear()
      themeListeners.clear()
    }

    return {
      channel: CHANNEL,
      version: VERSION,
      createBridge: createMpBridge,
      configure: configure,
      ready: ready,
      resize: resize,
      observeResize: observeResize,
      request: request,
      fetch: bridgeFetch,
      signUrl: signUrl,
      toast: toast,
      navigate: navigate,
      getTheme: getTheme,
      onThemeChange: onThemeChange,
      openLogModal: openLogModal,
      destroy: destroy,
    }
  }

  return createMpBridge()
})
