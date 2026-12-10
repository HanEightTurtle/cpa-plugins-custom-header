/* CPAMP management bridge; same-origin fallback matches the sibling plugin. */
(() => {
  'use strict';
  const pending = new Map();
  const probeTimeout = 1500, requestTimeout = 15000;
  let bridge = window.parent !== window ? 'unknown' : 'unavailable';

  function storedJSON(raw) {
    if (!raw) return null;
    const salt = 'cli-proxy-api-webui::secure-storage';
    let key = '', prefix = '';
    if (raw.startsWith('enc::v2::')) { prefix = 'enc::v2::'; key = `${salt}|v2|${location.host}`; }
    else if (raw.startsWith('enc::v1::')) { prefix = 'enc::v1::'; key = `${salt}|${location.host}|${navigator.userAgent}`; }
    if (key) {
      const keyBytes = new TextEncoder().encode(key);
      const bytes = Uint8Array.from(atob(raw.slice(prefix.length)), (c, i) => c.charCodeAt(0) ^ keyBytes[i % keyBytes.length]);
      raw = new TextDecoder().decode(bytes);
    }
    return JSON.parse(raw);
  }
  function rememberedKey() {
    try {
      const saved = storedJSON(localStorage.getItem('cli-proxy-auth'));
      const auth = saved?.state || saved;
      if (auth && typeof auth === 'object') {
        if (auth.rememberPassword === false) return '';
        if (auth.managementKey) {
          if (auth.apiBase && new URL(auth.apiBase, location.origin).origin !== location.origin) return '';
          return String(auth.managementKey).trim();
        }
      }
      const legacy = storedJSON(localStorage.getItem('managementKey'));
      return typeof legacy === 'string' ? legacy.trim() : '';
    } catch { return ''; }
  }
  function failure(status, payload) {
    const message = typeof payload === 'string' ? payload : payload?.error?.message || payload?.message || `HTTP ${status}`;
    const error = new Error(status === 401 || status === 403 ? '无法复用管理登录态，请返回管理中心重新登录后打开 Custom Header。' : message);
    error.status = status;
    return error;
  }
  window.addEventListener('message', event => {
    const data = event.data;
    if (event.source !== window.parent || event.origin !== location.origin || data?.type !== 'cpamp:plugin-api-response' || !pending.has(data.id)) return;
    // Any valid reply confirms the transport, including an HTTP error response.
    bridge = 'available';
    const task = pending.get(data.id);
    pending.delete(data.id);
    clearTimeout(task.timer);
    const status = Number(data.status) || 500;
    if (status >= 200 && status < 300) task.resolve(data.data || {});
    else task.reject(failure(status, data.data));
  });
  function bridgeRequest(path, method, body) {
    return new Promise((resolve, reject) => {
      const id = crypto.randomUUID ? crypto.randomUUID() : `${Date.now()}-${Math.random()}`;
      const probing = bridge === 'unknown' && method === 'GET';
      const task = { resolve, reject, timer:0 };
      const timeout = () => {
        pending.delete(id);
        const error = new Error('管理桥接未响应，请刷新后检查操作状态。');
        // Only initial read probes may fall back. Never replay a timed-out mutation.
        // A sibling probe may already have switched the bridge to unavailable.
        error.bridgeUnavailable = probing && bridge !== 'available';
        reject(error);
      };
      task.timer = setTimeout(() => {
        // A fast parallel reply confirms the bridge for slower requests too.
        if (probing && bridge === 'available') {
          task.timer = setTimeout(timeout, requestTimeout - probeTimeout);
        } else timeout();
      }, probing ? probeTimeout : requestTimeout);
      pending.set(id, task);
      window.parent.postMessage({ type:'cpamp:plugin-api-request', id, path, method, body }, location.origin);
    });
  }
  window.customHeaderAPI = async (name, data) => {
    const path = `/v0/management/custom-header/${name}`;
    const method = data === undefined ? 'GET' : 'POST';
    const body = data === undefined ? undefined : JSON.stringify(data);
    if (bridge !== 'unavailable') {
      try { return await bridgeRequest(path, method, body); }
      catch (error) { if (!error.bridgeUnavailable) throw error; bridge = 'unavailable'; }
    }
    const headers = { Accept:'application/json' };
    const key = rememberedKey();
    if (key) headers.Authorization = `Bearer ${key}`;
    if (body) headers['Content-Type'] = 'application/json';
    const response = await fetch(path, { method, body, headers, credentials:'same-origin', cache:'no-store' });
    let value;
    try { value = await response.json(); } catch { value = {}; }
    if (!response.ok) throw failure(response.status, value);
    return value;
  };
  // A manual refresh is an explicit new probe attempt. Auto-refresh keeps the
  // current state so a missing bridge does not add a probe delay to every read.
  window.customHeaderBridge = { reset() { if (bridge === 'unavailable') bridge = 'unknown'; } };
  window.addEventListener('pagehide', () => {
    pending.forEach(task => { clearTimeout(task.timer); task.reject(new Error('页面已关闭。')); });
    pending.clear();
  });
})();
