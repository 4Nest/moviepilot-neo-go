(function (root) {
  'use strict';

  var CHANNEL = 'mp-plugin-bridge';
  var VERSION_V1 = 1;
  var VERSION_V2 = 2;
  var VERSION = VERSION_V2;
  var NONCE_PARAM = 'mp_bridge_nonce';
  var DEFAULT_TIMEOUT_MS = 30000;
  var CSS_TOKEN_NAME_RE = /^--[a-z0-9-]+$/;
  var CSS_TOKEN_MAX_LEN = 1024;
  var CSS_TOKEN_FORBIDDEN_RE = /[\u0000-\u001f\u007f;{}<>\\]|(?:url|expression)\s*\(|@import|javascript\s*:/i;

  function extractBridgeNonce(win) {
    try {
      var hash = win && win.location && typeof win.location.hash === 'string' ? win.location.hash : '';
      if (!hash) {
        return '';
      }
      var raw = hash.charAt(0) === '#' ? hash.slice(1) : hash;
      var re = new RegExp('(?:^|&)' + NONCE_PARAM + '=([^&]+)');
      var match = re.exec(raw);
      if (!match || !match[1]) {
        return '';
      }
      return decodeURIComponent(match[1]).trim();
    } catch (_err) {
      return '';
    }
  }

  function isSafeCssTokenName(name) {
    return typeof name === 'string' && CSS_TOKEN_NAME_RE.test(name);
  }

  function sanitizeCssTokenValue(value) {
    if (typeof value !== 'string') {
      return null;
    }
    var trimmed = value.trim();
    if (!trimmed || trimmed.length > CSS_TOKEN_MAX_LEN) {
      return null;
    }
    if (CSS_TOKEN_FORBIDDEN_RE.test(trimmed)) {
      return null;
    }
    return trimmed;
  }

  function createBridge(win, doc) {
    win = win || (typeof window !== 'undefined' ? window : null);
    doc = doc || (win && win.document ? win.document : typeof document !== 'undefined' ? document : null);
    if (!win || !win.parent) {
      throw new Error('mp-plugin-bridge requires a browser window with window.parent');
    }

    var seq = 0;
    var pending = Object.create(null);
    var themeListeners = [];
    var refreshListeners = [];
    var currentTheme = 'dark';
    var currentTokens = Object.create(null);
    var appliedTokenNames = [];
    var lastReportedHeight = 0;
    var resizeObserver = null;
    var destroyed = false;
    var sentUnload = false;
    // 仅在文档初始化阶段捕获一次 per-document nonce 并保存在闭包中，不暴露到全局对象；
    // 检测到非空 #mp_bridge_nonce 时进入 Bridge v2（nonce + MessageChannel 专属端口隔离）；
    // 未检测到 #mp_bridge_nonce 时自动进入 Bridge v1 兼容模式（适配 v1.0.16 等旧宿主，经 window.postMessage 通信）。
    var bridgeNonce = extractBridgeNonce(win);
    var isV2Mode = Boolean(bridgeNonce);
    var protocolVersion = isV2Mode ? VERSION_V2 : VERSION_V1;
    var bridgePort = null;
    var pendingTransferPort = null;
    var portHandshakeSent = false;

    if (isV2Mode && typeof win.MessageChannel === 'function') {
      try {
        var ch = new win.MessageChannel();
        if (ch && ch.port1 && ch.port2 && typeof ch.port1.postMessage === 'function') {
          bridgePort = ch.port1;
          pendingTransferPort = ch.port2;
        }
      } catch (_err) {
        bridgePort = null;
        pendingTransferPort = null;
      }
    }

    function buildOutbound(msg) {
      if (!isV2Mode) {
        return msg;
      }
      var outbound = Object.create(null);
      var keys = Object.keys(msg);
      for (var i = 0; i < keys.length; i++) {
        outbound[keys[i]] = msg[keys[i]];
      }
      outbound.nonce = bridgeNonce;
      return outbound;
    }

    function closePorts() {
      if (bridgePort) {
        try {
          bridgePort.onmessage = null;
          if (typeof bridgePort.close === 'function') {
            bridgePort.close();
          }
        } catch (_err) {
          // 忽略已关闭端口异常
        }
        bridgePort = null;
      }
      if (pendingTransferPort) {
        try {
          if (typeof pendingTransferPort.close === 'function') {
            pendingTransferPort.close();
          }
        } catch (_err) {
          // 忽略已关闭端口异常
        }
        pendingTransferPort = null;
      }
      portHandshakeSent = false;
    }

    function sendReadyToHost() {
      if (destroyed || !win.parent || typeof win.parent.postMessage !== 'function') {
        return;
      }
      var readyMsg = buildOutbound({
        channel: CHANNEL,
        version: protocolVersion,
        type: 'ready',
      });
      if (isV2Mode && bridgePort && pendingTransferPort) {
        var portToTransfer = pendingTransferPort;
        pendingTransferPort = null;
        try {
          bridgePort.onmessage = handlePortMessage;
          if (typeof bridgePort.start === 'function') {
            bridgePort.start();
          }
          win.parent.postMessage(readyMsg, '*', [portToTransfer]);
          portHandshakeSent = true;
          return;
        } catch (_err) {
          // 运行环境不支持 MessagePort 转移时安全清理并回退普通 postMessage
          pendingTransferPort = portToTransfer;
          closePorts();
        }
      }
      win.parent.postMessage(readyMsg, '*');
    }

    function postToHost(msg) {
      if (destroyed) {
        return;
      }
      var outbound = buildOutbound(msg);
      if (bridgePort && portHandshakeSent) {
        try {
          bridgePort.postMessage(outbound);
          return;
        } catch (_err) {
          return;
        }
      }
      if (!win.parent || typeof win.parent.postMessage !== 'function') {
        return;
      }
      win.parent.postMessage(outbound, '*');
    }

    function encodeBytesToBase64(bytes) {
      var binary = '';
      var chunkSize = 0x8000;
      for (var i = 0; i < bytes.length; i += chunkSize) {
        var slice = bytes.subarray(i, i + chunkSize);
        binary += String.fromCharCode.apply(null, slice);
      }
      return win.btoa(binary);
    }

    function decodeBase64ToBytes(b64) {
      var binary = win.atob(b64 || '');
      var len = binary.length;
      var bytes = new Uint8Array(len);
      for (var i = 0; i < len; i++) {
        bytes[i] = binary.charCodeAt(i);
      }
      return bytes;
    }

    function measureHeight() {
      if (!doc) return 0;
      var bodyH = doc.body ? Math.max(doc.body.scrollHeight || 0, doc.body.offsetHeight || 0) : 0;
      var htmlH = doc.documentElement
        ? Math.max(doc.documentElement.scrollHeight || 0, doc.documentElement.offsetHeight || 0)
        : 0;
      return Math.ceil(Math.max(bodyH, htmlH));
    }

    function reportHeight(explicitHeight) {
      if (destroyed) return;
      var h = typeof explicitHeight === 'number' && isFinite(explicitHeight) && explicitHeight > 0
        ? Math.ceil(explicitHeight)
        : measureHeight();
      if (h <= 0) {
        h = 200;
      }
      if (h === lastReportedHeight) {
        return;
      }
      lastReportedHeight = h;
      postToHost({
        channel: CHANNEL,
        version: protocolVersion,
        type: 'resize',
        height: h,
      });
    }

    function applyTokens(tokens) {
      if (!tokens || typeof tokens !== 'object') {
        return;
      }
      var nextTokens = Object.create(null);
      var nextNames = [];
      var keys = Object.keys(tokens);
      for (var i = 0; i < keys.length; i++) {
        var name = keys[i];
        if (!Object.prototype.hasOwnProperty.call(tokens, name)) {
          continue;
        }
        if (!isSafeCssTokenName(name)) {
          continue;
        }
        var safeVal = sanitizeCssTokenValue(tokens[name]);
        if (safeVal === null) {
          continue;
        }
        nextTokens[name] = safeVal;
        nextNames.push(name);
      }

      var rootEl = doc && doc.documentElement ? doc.documentElement : null;
      var rootStyle = rootEl && rootEl.style ? rootEl.style : null;

      if (rootStyle && typeof rootStyle.removeProperty === 'function') {
        for (var j = 0; j < appliedTokenNames.length; j++) {
          var prevName = appliedTokenNames[j];
          if (!Object.prototype.hasOwnProperty.call(nextTokens, prevName)) {
            rootStyle.removeProperty(prevName);
          }
        }
      }

      if (rootStyle && typeof rootStyle.setProperty === 'function') {
        for (var k = 0; k < nextNames.length; k++) {
          var tokenName = nextNames[k];
          rootStyle.setProperty(tokenName, nextTokens[tokenName]);
        }
      }

      currentTokens = nextTokens;
      appliedTokenNames = nextNames;
    }

    function notifyTheme(theme, tokens, colorScheme) {
      currentTheme = theme === 'light' ? 'light' : 'dark';
      var scheme = colorScheme === 'light' || colorScheme === 'dark' ? colorScheme : currentTheme;
      if (doc && doc.documentElement) {
        if (doc.documentElement.dataset) {
          doc.documentElement.dataset.theme = currentTheme;
        }
        if (typeof doc.documentElement.setAttribute === 'function') {
          doc.documentElement.setAttribute('data-theme', currentTheme);
        }
        if (doc.documentElement.style) {
          doc.documentElement.style.colorScheme = scheme;
        }
      }
      if (tokens && typeof tokens === 'object') {
        applyTokens(tokens);
      }
      for (var i = 0; i < themeListeners.length; i++) {
        try {
          themeListeners[i](currentTheme);
        } catch (_err) {
          // 忽略单个监听器异常，避免影响其余订阅方
        }
      }
    }

    function processHostMessage(data) {
      if (destroyed || !data || typeof data !== 'object' || data.channel !== CHANNEL) {
        return;
      }
      if (data.type === 'theme') {
        notifyTheme(data.theme, data.tokens, data.colorScheme);
        return;
      }
      if (data.type === 'refresh') {
        for (var r = 0; r < refreshListeners.length; r++) {
          try {
            refreshListeners[r](data.widgetId);
          } catch (_err) {
            // 忽略单个监听器异常
          }
        }
        return;
      }
      if (data.type === 'response' && typeof data.id === 'string') {
        var entry = pending[data.id];
        if (!entry) return;
        delete pending[data.id];
        if (entry.timer) {
          clearTimeout(entry.timer);
        }
        if (data.ok) {
          entry.resolve(data.data);
        } else {
          entry.reject(new Error(data.error || 'Bridge request failed'));
        }
      }
    }

    function handlePortMessage(event) {
      if (destroyed || !event) {
        return;
      }
      processHostMessage(event.data);
    }

    function handleMessage(event) {
      if (destroyed || !event || event.source !== win.parent) {
        return;
      }
      // 已升级至 MessageChannel 专属端口时，忽略普通 window message 通道
      if (portHandshakeSent) {
        return;
      }
      processHostMessage(event.data);
    }

    function request(method, payload, timeoutMs) {
      if (destroyed) {
        return Promise.reject(new Error('mpPluginBridge has been destroyed'));
      }
      var id = 'mpb_' + (++seq) + '_' + Math.random().toString(36).slice(2, 8);
      var ms = typeof timeoutMs === 'number' && timeoutMs >= 0 ? timeoutMs : DEFAULT_TIMEOUT_MS;
      return new Promise(function (resolve, reject) {
        var timer =
          ms > 0
            ? setTimeout(function () {
                if (pending[id]) {
                  delete pending[id];
                  reject(new Error('Bridge request timeout (' + method + ')'));
                }
              }, ms)
            : null;
        pending[id] = {
          resolve: resolve,
          reject: reject,
          timer: timer,
        };
        postToHost({
          channel: CHANNEL,
          version: protocolVersion,
          type: 'request',
          id: id,
          method: method,
          payload: payload || {},
        });
      });
    }

    function bridgeFetch(path, init) {
      init = init || {};
      var method = (init.method || 'GET').toUpperCase();
      var headers = {};
      if (init.headers) {
        if (typeof init.headers.forEach === 'function') {
          init.headers.forEach(function (v, k) {
            headers[k] = v;
          });
        } else if (typeof init.headers === 'object') {
          var keys = Object.keys(init.headers);
          for (var i = 0; i < keys.length; i++) {
            headers[keys[i]] = String(init.headers[keys[i]]);
          }
        }
      }
      var payload = {
        path: path,
        method: method,
        headers: headers,
      };
      if (init.body !== undefined && init.body !== null && method !== 'GET' && method !== 'HEAD') {
        if (typeof ArrayBuffer !== 'undefined' && init.body instanceof ArrayBuffer) {
          payload.body = encodeBytesToBase64(new Uint8Array(init.body));
          payload.bodyEncoding = 'base64';
        } else if (typeof Uint8Array !== 'undefined' && init.body instanceof Uint8Array) {
          payload.body = encodeBytesToBase64(init.body);
          payload.bodyEncoding = 'base64';
        } else if (typeof init.body === 'string') {
          payload.body = init.body;
        } else {
          payload.body = JSON.stringify(init.body);
          if (!headers['Content-Type'] && !headers['content-type']) {
            headers['Content-Type'] = 'application/json';
          }
        }
      }
      return request('fetch', payload, init.timeoutMs).then(function (res) {
        var bodyStr = res && typeof res.body === 'string' ? res.body : '';
        var encoding = res && res.bodyEncoding === 'base64' ? 'base64' : 'text';
        return {
          status: res ? res.status : 0,
          statusText: res ? res.statusText : '',
          ok: Boolean(res && res.ok),
          headers: (res && res.headers) || {},
          body: bodyStr,
          bodyEncoding: encoding,
          text: function () {
            if (encoding === 'base64') {
              var bytes = decodeBase64ToBytes(bodyStr);
              if (typeof TextDecoder !== 'undefined') {
                return Promise.resolve(new TextDecoder().decode(bytes));
              }
            }
            return Promise.resolve(bodyStr);
          },
          json: function () {
            return this.text().then(function (txt) {
              return JSON.parse(txt);
            });
          },
          arrayBuffer: function () {
            if (encoding === 'base64') {
              return Promise.resolve(decodeBase64ToBytes(bodyStr).buffer);
            }
            if (typeof TextEncoder !== 'undefined') {
              return Promise.resolve(new TextEncoder().encode(bodyStr).buffer);
            }
            return Promise.resolve(new ArrayBuffer(0));
          },
        };
      });
    }

    function showToast(levelOrOpts, title, description) {
      var opts =
        levelOrOpts && typeof levelOrOpts === 'object'
          ? levelOrOpts
          : { level: levelOrOpts, title: title, description: description };
      return request('toast', {
        level: opts.level || 'info',
        title: opts.title || '',
        description: opts.description,
      });
    }

    var toastApi = function (opts) {
      return showToast(opts);
    };
    toastApi.info = function (title, description) {
      return showToast('info', title, description);
    };
    toastApi.success = function (title, description) {
      return showToast('success', title, description);
    };
    toastApi.warning = function (title, description) {
      return showToast('warning', title, description);
    };
    toastApi.error = function (title, description) {
      return showToast('error', title, description);
    };

    function startObservers() {
      sendReadyToHost();
      reportHeight();

      if (typeof win.ResizeObserver === 'function' && doc) {
        resizeObserver = new win.ResizeObserver(function () {
          reportHeight();
        });
        if (doc.documentElement) {
          resizeObserver.observe(doc.documentElement);
        }
        if (doc.body && doc.body !== doc.documentElement) {
          resizeObserver.observe(doc.body);
        }
      }
    }

    function handleLoadEvent() {
      reportHeight();
    }

    function destroyBridge() {
      if (destroyed) return;
      destroyed = true;
      win.removeEventListener('message', handleMessage);
      win.removeEventListener('load', handleLoadEvent);
      win.removeEventListener('pagehide', handlePageHide);
      closePorts();
      if (resizeObserver && typeof resizeObserver.disconnect === 'function') {
        resizeObserver.disconnect();
      }
      var ids = Object.keys(pending);
      for (var i = 0; i < ids.length; i++) {
        var item = pending[ids[i]];
        if (item.timer) {
          clearTimeout(item.timer);
        }
        item.reject(new Error('mpPluginBridge destroyed'));
        delete pending[ids[i]];
      }
    }

    function handlePageHide() {
      if (!sentUnload && !destroyed && isV2Mode) {
        sentUnload = true;
        postToHost({
          channel: CHANNEL,
          version: protocolVersion,
          type: 'unload',
        });
      }
      destroyBridge();
    }

    win.addEventListener('message', handleMessage);
    if (doc && doc.readyState === 'loading') {
      doc.addEventListener('DOMContentLoaded', startObservers, { once: true });
    } else {
      startObservers();
    }
    win.addEventListener('load', handleLoadEvent);
    win.addEventListener('pagehide', handlePageHide);

    return {
      channel: CHANNEL,
      version: protocolVersion,
      request: request,
      fetch: bridgeFetch,
      callAction: function (action, init) {
        init = init || {};
        return request('callAction', {
          action: action,
          method: (init.method || 'GET').toUpperCase(),
          body: init.body,
          query: init.query,
        }, init.timeoutMs);
      },
      signUrl: function (path) {
        return request('signUrl', { path: path }).then(function (d) {
          return d && d.url ? d.url : '';
        });
      },
      toast: toastApi,
      navigate: function (to) {
        return request('navigate', { to: to });
      },
      getTheme: function () {
        return request('getTheme').then(function (d) {
          var t = d && d.theme ? d.theme : currentTheme;
          notifyTheme(t, d && d.tokens, d && d.colorScheme);
          return t;
        });
      },
      getTokens: function () {
        var copy = {};
        for (var i = 0; i < appliedTokenNames.length; i++) {
          var name = appliedTokenNames[i];
          copy[name] = currentTokens[name];
        }
        return copy;
      },
      openLogModal: function (opts) {
        return request('openLogModal', opts || {});
      },
      pickDirectory: function (opts) {
        opts = opts || {};
        var payload = {
          storage: typeof opts.storage === 'string' && opts.storage.trim() ? opts.storage.trim() : 'local',
          initialPath: typeof opts.initialPath === 'string' && opts.initialPath.trim() ? opts.initialPath.trim() : '/',
          scope: typeof opts.scope === 'string' && opts.scope.trim() ? opts.scope.trim() : 'configured_roots',
        };
        if (typeof opts.title === 'string' && opts.title.trim()) {
          payload.title = opts.title.trim();
        }
        var timeoutMs = typeof opts.timeoutMs === 'number' && opts.timeoutMs >= 0 ? opts.timeoutMs : 0;
        return request('pickDirectory', payload, timeoutMs);
      },
      onThemeChange: function (listener) {
        if (typeof listener !== 'function') {
          return function () {};
        }
        themeListeners.push(listener);
        return function () {
          var idx = themeListeners.indexOf(listener);
          if (idx >= 0) {
            themeListeners.splice(idx, 1);
          }
        };
      },
      onRefresh: function (listener) {
        if (typeof listener !== 'function') {
          return function () {};
        }
        refreshListeners.push(listener);
        return function () {
          var idx = refreshListeners.indexOf(listener);
          if (idx >= 0) {
            refreshListeners.splice(idx, 1);
          }
        };
      },
      reportHeight: reportHeight,
      destroy: destroyBridge,
    };
  }

  if (typeof window !== 'undefined' && window.parent) {
    var instance = createBridge(window, document);
    window.mpPluginBridge = instance;
    if (!window.mpBridge) {
      window.mpBridge = instance;
    }
  }

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = {
      MP_PLUGIN_BRIDGE_CHANNEL: CHANNEL,
      MP_PLUGIN_BRIDGE_LEGACY_VERSION: VERSION_V1,
      MP_PLUGIN_BRIDGE_VERSION: VERSION_V2,
      createBridge: createBridge,
    };
  }
})(typeof globalThis !== 'undefined' ? globalThis : this);
