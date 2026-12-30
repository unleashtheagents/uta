// Typed API wrappers + SSE client with Last-Event-ID, exponential backoff, and 3s poll fallback.

import { el, openModal, closeModal, toast } from './ui.js';

const TOKEN_KEY = 'uta.web.token';
let authPromptPromise = null;
const tokenListeners = new Set();

export function onTokenChange(listener) {
  if (typeof listener !== 'function') return () => {};
  tokenListeners.add(listener);
  return () => tokenListeners.delete(listener);
}

export function getToken() {
  try {
    return localStorage.getItem(TOKEN_KEY) || '';
  } catch {
    return '';
  }
}

export function setToken(token) {
  const cleaned = token ? String(token).trim() : '';
  try {
    if (cleaned) localStorage.setItem(TOKEN_KEY, cleaned);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {
    // ignore storage errors
  }
  for (const listener of [...tokenListeners]) {
    try {
      listener(cleaned);
    } catch {
      // isolate listener failures
    }
  }
}

function authHeaders(extra = {}) {
  const headers = { ...extra };
  const token = getToken();
  if (token) headers.Authorization = `Bearer ${token}`;
  return headers;
}

function promptForToken() {
  if (authPromptPromise) return authPromptPromise;
  authPromptPromise = new Promise((resolve) => {
    let settled = false;
    const input = el('input', {
      type: 'password',
      class: 'input',
      placeholder: 'Paste UTA_WEB_TOKEN bearer token…',
      autocomplete: 'off',
    });
    const settle = (saved) => {
      if (settled) return;
      settled = true;
      authPromptPromise = null;
      resolve(saved);
    };
    const finish = (saved) => {
      settle(saved);
      closeModal();
    };
    const save = () => {
      const val = input.value.trim();
      setToken(val);
      toast(val ? 'Bearer token saved locally' : 'Bearer token cleared', 'ok', 2000);
      finish(Boolean(val));
    };
    input.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') save();
    });
    openModal({
      title: 'Authentication Required',
      initialFocus: input,
      onClose: () => settle(false),
      body: el('div', null, [
        el('p', { class: 'text-sm muted mb-3', text: 'This uta web server requires a Bearer token (UTA_WEB_TOKEN). It is stored only in this browser’s localStorage.' }),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Bearer Token' }),
          input,
        ]),
      ]),
      footer: [
        el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => finish(false) }),
        el('button', { type: 'button', class: 'btn btn-primary', text: 'Save & Retry', onClick: save }),
      ],
    });
  });
  return authPromptPromise;
}

async function request(path, options = {}, retried = false) {
  const method = options.method || 'GET';
  const headers = authHeaders(options.headers || {});
  const fetchOpts = { method, headers, credentials: 'same-origin' };
  if (options.signal) {
    fetchOpts.signal = options.signal;
  }
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    fetchOpts.body = JSON.stringify(options.body);
  }
  const resp = await fetch(path, fetchOpts);
  if (resp.status === 401 && !retried) {
    if (!options.noAuthPrompt) {
      const saved = await promptForToken();
      if (saved) return request(path, options, true);
    }
    const err = new Error('Unauthorized (401) — Bearer token required');
    err.status = 401;
    throw err;
  }
  if (!resp.ok) {
    const text = (await resp.text().catch(() => '')).trim();
    const err = new Error(text || `${resp.status} ${resp.statusText}`);
    err.status = resp.status;
    throw err;
  }
  const ct = resp.headers.get('content-type') || '';
  if (ct.includes('application/json')) return resp.json();
  return resp.text();
}

function qs(params) {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '') sp.set(k, String(v));
  }
  const s = sp.toString();
  return s ? `?${s}` : '';
}

export const api = {
  dash: (params = {}) => request(`/api/dash${qs(params)}`),
  providers: () => request('/api/providers'),
  sessions: () => request('/api/sessions'),
  waterfall: (sessionId) => request(`/api/sessions/waterfall${qs({ session: sessionId })}`),
  graph: (sessionId) => request(`/api/sessions/graph${qs({ session: sessionId })}`),
  fork: (payload) => request('/api/sessions/fork', { method: 'POST', body: payload }),
  sessionSteer: (sessionID, { note, pause_after_wave } = {}) => {
    const body = { session_id: sessionID };
    if (note !== undefined && note !== null && String(note).trim() !== '') {
      body.note = String(note).trim();
    }
    if (pause_after_wave) {
      body.pause_after_wave = true;
    }
    return request('/api/sessions/steer', { method: 'POST', body });
  },
  hitlPending: () => request('/api/hitl/pending'),
  hitlAction: (payload) => request('/api/hitl/action', { method: 'POST', body: payload }),
  replay: (sessionId) => request(`/api/replay${qs({ session: sessionId })}`),
  nebius: () => request('/api/nebius'),
  skills: () => request('/api/skills'),
  cost: ({ window = '24h', mode = '' } = {}) => request(`/api/cost${qs({ window, mode })}`),
  ledgerVerify: (sessionId) => request(`/api/ledger/verify${qs({ session: sessionId })}`),
  memoryFacts: ({ as_of = '', mode = '', q = '' } = {}) => request(`/api/memory/facts${qs({ as_of, mode, q })}`),
  memorySupersede: (id, payload) => request(`/api/memory/facts/${encodeURIComponent(id)}/supersede`, { method: 'POST', body: payload }),
  memoryForget: (id) => request(`/api/memory/facts/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  whiteboard: () => request('/api/whiteboard'),
  whiteboardPut: (key, payload) => request(`/api/whiteboard/${encodeURIComponent(key)}`, { method: 'PUT', body: payload }),
  ideas: (mode = '') => request(`/api/ideas${qs({ mode })}`),
  mcpSchema: () => request('/api/mcp/schema'),
  acpConfig: () => request('/api/acp/config'),
  // Phase 2 endpoints
  runsActive: () => request('/api/runs/active'),
  runStart: (payload) => request('/api/runs', { method: 'POST', body: payload }),
  runCancel: (id) => request(`/api/runs/${encodeURIComponent(id)}/cancel`, { method: 'POST', body: {} }),
  runPlan: (id) => request(`/api/runs/${encodeURIComponent(id)}/plan`),
  runPlanDecision: (id, payload) => request(`/api/runs/${encodeURIComponent(id)}/plan`, { method: 'POST', body: payload }),
  runBreakpoint: (id) => request(`/api/runs/${encodeURIComponent(id)}/breakpoint`),
  runBreakpointAction: (id, payload) => request(`/api/runs/${encodeURIComponent(id)}/breakpoint`, { method: 'POST', body: payload }),
  missionCheck: (payload) => request('/api/missions/check', { method: 'POST', body: payload }),
  races: () => request('/api/races'),
  raceDetail: (id) => request(`/api/races/${encodeURIComponent(id)}`),
  racePick: (id, payload) => request(`/api/races/${encodeURIComponent(id)}/pick`, { method: 'POST', body: payload }),
  worktrees: () => request('/api/worktrees'),
  worktreeDiff: (id) => request(`/api/worktrees/${encodeURIComponent(id)}/diff`),
  worktreeReview: (id, payload) => request(`/api/worktrees/${encodeURIComponent(id)}/review`, { method: 'POST', body: payload }),
  worktreeIntegrate: (id) => request(`/api/worktrees/${encodeURIComponent(id)}/integrate`, { method: 'POST', body: {} }),
  worktreeDiscard: (id, payload = {}) => request(`/api/worktrees/${encodeURIComponent(id)}/discard`, { method: 'POST', body: payload }),
  search: (q, limit = 20, options = {}) => request(`/api/search${qs({ q, limit })}`, options),
  sessionCheckpoints: (id) => request(`/api/sessions/${encodeURIComponent(id)}/checkpoints`),
  prs: () => request('/api/prs'),
  prDetail: (num) => request(`/api/prs/${encodeURIComponent(num)}`),
  prReply: (num, payload) => request(`/api/prs/${encodeURIComponent(num)}/reply`, { method: 'POST', body: payload }),
  // Phase 3 endpoints
  mcpInvoke: (payload) => request('/api/mcp/invoke', { method: 'POST', body: payload }),
  mcpResource: (uri) => request(`/api/mcp/resource${qs({ uri })}`),
  a2aCard: () => request('/api/a2a/card'),
  a2aRPC: (method, params = {}) => request('/api/a2a/rpc', {
    method: 'POST',
    body: { jsonrpc: '2.0', id: 1, method, params },
  }),
  // Sprint S6 Daily-Driver endpoints
  pairExchange: (code) => request('/api/pair/exchange', { method: 'POST', body: { code }, noAuthPrompt: true }),
  pairStatus: () => request('/api/pair/status'),
  worktreeDevServer: (id, lines = 100) => request(`/api/worktrees/${encodeURIComponent(id)}/devserver${qs({ lines })}`),
  worktreeDevServerAction: (id, action) => request(`/api/worktrees/${encodeURIComponent(id)}/devserver`, { method: 'POST', body: { action } }),
  board: () => request('/api/board'),
  automationsQueue: (status = '') => request(`/api/automations/queue${qs({ status })}`),
  automationQueueAction: (id, action) => request(`/api/automations/queue/${encodeURIComponent(id)}/action`, { method: 'POST', body: { action } }),
  daemonHosts: () => request('/api/daemon/hosts'),
  daemonHostInput: (id, input) => request(`/api/daemon/hosts/${encodeURIComponent(id)}/input`, { method: 'POST', body: { input } }),
  daemonHostStop: (id) => request(`/api/daemon/hosts/${encodeURIComponent(id)}/stop`, { method: 'POST', body: {} }),
  // Sprint S7 Local Privacy Shield endpoints
  privacyStatus: () => request('/api/privacy/status'),
  privacyModels: () => request('/api/privacy/models'),
  privacyTest: (body) => request('/api/privacy/test', { method: 'POST', body }),
  privacySetup: (body) => request('/api/privacy/setup', { method: 'POST', body }),
};

// Opens a fetch-based SSE stream for a detached daemon host so Bearer auth
// headers and immediate AbortController teardown work consistently.
export function openDaemonStream(hostID, { onOpen, onScrollback, onChunk, onEOF, onError } = {}) {
  const ctrl = new AbortController();
  const url = `/api/daemon/hosts/${encodeURIComponent(hostID)}/stream`;

  (async () => {
    try {
      const resp = await fetch(url, {
        headers: authHeaders(),
        credentials: 'same-origin',
        signal: ctrl.signal,
      });
      if (!resp.ok || !resp.body) {
        const text = (await resp.text().catch(() => '')).trim();
        const err = new Error(text || `${resp.status} ${resp.statusText}`);
        err.status = resp.status;
        if (onError) onError(err);
        return;
      }
      if (onOpen) onOpen();
      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      while (!ctrl.signal.aborted) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        let idx;
        while ((idx = buf.indexOf('\n\n')) !== -1) {
          const frame = buf.slice(0, idx);
          buf = buf.slice(idx + 2);
          let evtName = 'message';
          const dataLines = [];
          for (const line of frame.split('\n')) {
            if (line.startsWith(':')) continue;
            if (line.startsWith('event:')) evtName = line.slice(6).trim();
            else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
          }
          if (!dataLines.length) continue;
          let parsed = null;
          try {
            parsed = JSON.parse(dataLines.join('\n'));
          } catch {
            continue;
          }
          if (evtName === 'scrollback' && onScrollback) onScrollback(parsed);
          else if (evtName === 'chunk' && onChunk) onChunk(parsed);
          else if (evtName === 'eof' && onEOF) onEOF(parsed);
        }
      }
      if (!ctrl.signal.aborted && onEOF) onEOF({ host_id: hostID, status: 'eof' });
    } catch (err) {
      if (err?.name !== 'AbortError' && onError) onError(err);
    }
  })();

  return () => ctrl.abort();
}

// Stream manager: prefers SSE with Last-Event-ID + exponential backoff; falls back to 3s polling.
// Uses fetch streaming when Bearer token is configured (EventSource cannot send Authorization headers).
export class LiveStream {
  constructor({ onStatus, onEvent, onError = null }) {
    this.onStatus = onStatus;
    this.onEvent = onEvent;
    this.onError = onError;
    this.lastEventId = '';
    this.retryMs = 1000;
    this.maxRetryMs = 15000;
    this.stopped = false;
    this.es = null;
    this.abort = null;
    this.pollTimer = null;
    this.reconnectTimer = null;
    this.failures = 0;
    this._unsubToken = null;
  }

  start() {
    this.stopped = false;
    if (!this._unsubToken) {
      this._unsubToken = onTokenChange((token) => {
        if (!this.stopped && token) {
          this.reconnect();
        }
      });
    }
    this._connect();
  }

  reconnect() {
    if (this.stopped) return;
    this._clearTimers();
    this._closeCurrent();
    this.failures = 0;
    this.retryMs = 1000;
    this.onStatus('poll', 'RECONNECTING');
    this._connect();
  }

  stop() {
    this.stopped = true;
    if (this._unsubToken) {
      this._unsubToken();
      this._unsubToken = null;
    }
    this._clearTimers();
    this._closeCurrent();
  }

  _clearTimers() {
    if (this.pollTimer) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  _closeCurrent() {
    if (this.es) {
      this.es.close();
      this.es = null;
    }
    if (this.abort) {
      this.abort.abort();
      this.abort = null;
    }
  }

  _connect() {
    if (this.stopped) return;
    this._closeCurrent();
    const url = `/api/events/stream${qs({ after_id: this.lastEventId })}`;
    const token = getToken();
    if (token) {
      this._connectFetchSSE(url, token);
      return;
    }
    if (typeof EventSource === 'undefined') {
      this._startPolling();
      return;
    }
    try {
      const es = new EventSource(url);
      this.es = es;
      es.addEventListener('open', () => {
        this.failures = 0;
        this.retryMs = 1000;
        this._stopPolling();
        this.onStatus('live', 'LIVE · SSE');
      });
      for (const evtName of [
        'snapshot', 'trajectory', 'sessions_updated', 'hitl_updated',
        'plan_pending', 'plan_resolved', 'breakpoint_hit', 'breakpoint_resolved',
      ]) {
        es.addEventListener(evtName, (ev) => {
          if (ev.lastEventId) this.lastEventId = ev.lastEventId;
          let parsed = null;
          try {
            parsed = ev.data ? JSON.parse(ev.data) : null;
          } catch {
            parsed = null;
          }
          if (parsed !== null) this.onEvent(evtName, parsed);
        });
      }
      es.addEventListener('error', () => {
        es.close();
        this.es = null;
        this._scheduleReconnect();
      });
    } catch {
      this._scheduleReconnect();
    }
  }

  async _connectFetchSSE(url, token) {
    const ctrl = new AbortController();
    this.abort = ctrl;
    try {
      const headers = { Authorization: `Bearer ${token}` };
      if (this.lastEventId) headers['Last-Event-ID'] = this.lastEventId;
      const resp = await fetch(url, { headers, signal: ctrl.signal });
      if (resp.status === 401) {
        this.onStatus('error', 'AUTH · 401');
        this._startPolling();
        return;
      }
      if (!resp.ok || !resp.body) throw new Error('SSE unavailable');
      this.failures = 0;
      this.retryMs = 1000;
      this._stopPolling();
      this.onStatus('live', 'LIVE · SSE');
      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      while (!this.stopped) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        let idx;
        while ((idx = buf.indexOf('\n\n')) !== -1) {
          const chunk = buf.slice(0, idx);
          buf = buf.slice(idx + 2);
          this._parseSSEChunk(chunk);
        }
      }
      if (!this.stopped) this._scheduleReconnect();
    } catch (err) {
      if (!this.stopped && err?.name !== 'AbortError') {
        this._scheduleReconnect();
      }
    }
  }

  _parseSSEChunk(chunk) {
    let eventName = 'message';
    const dataLines = [];
    for (const line of chunk.split('\n')) {
      if (line.startsWith(':')) continue;
      if (line.startsWith('id:')) this.lastEventId = line.slice(3).trim();
      else if (line.startsWith('event:')) eventName = line.slice(6).trim();
      else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
    }
    if (!dataLines.length) return;
    try {
      const parsed = JSON.parse(dataLines.join('\n'));
      this.onEvent(eventName, parsed);
    } catch {
      // ignore malformed event frame
    }
  }

  _scheduleReconnect() {
    if (this.stopped) return;
    this.failures += 1;
    if (this.failures >= 2) this._startPolling();
    else this.onStatus('poll', 'RECONNECTING');
    const wait = this.retryMs;
    this.retryMs = Math.min(this.retryMs * 1.8, this.maxRetryMs);
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this._connect();
    }, wait);
  }

  _startPolling() {
    if (this.pollTimer || this.stopped) return;
    this.onStatus('poll', 'POLL · 3s');
    const tick = async () => {
      let firstErr = null;
      const [sessions, pending] = await Promise.all([
        request('/api/sessions', { noAuthPrompt: true }).catch((err) => {
          if (!firstErr) firstErr = err;
          return null;
        }),
        request('/api/hitl/pending', { noAuthPrompt: true }).catch((err) => {
          if (!firstErr) firstErr = err;
          return null;
        }),
      ]);
      if (this.stopped) return;
      if (sessions === null && pending === null) {
        this.onStatus('error', firstErr?.status === 401 ? 'AUTH · 401' : 'OFFLINE');
        if (firstErr && typeof this.onError === 'function') {
          this.onError(firstErr);
        }
        return;
      }
      if (!this.es && !this.abort) {
        this.onStatus('poll', 'POLL · 3s');
      }
      if (Array.isArray(sessions)) {
        this.onEvent('sessions_updated', {
          sessions,
          sessions_count: sessions.length,
        });
      }
      if (Array.isArray(pending)) {
        this.onEvent('hitl_updated', {
          pending,
          pending_count: pending.length,
        });
      }
    };
    tick();
    this.pollTimer = setInterval(tick, 3000);
  }

  _stopPolling() {
    if (this.pollTimer) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }
}
