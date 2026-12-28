// Typed API wrappers + SSE client with Last-Event-ID, exponential backoff, and 3s poll fallback.

import { el, openModal, closeModal, toast } from './ui.js';

const TOKEN_KEY = 'uta.web.token';
let authPromptOpen = false;

export function getToken() {
  try {
    return localStorage.getItem(TOKEN_KEY) || '';
  } catch {
    return '';
  }
}

export function setToken(token) {
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token.trim());
    else localStorage.removeItem(TOKEN_KEY);
  } catch {
    // ignore storage errors
  }
}

function authHeaders(extra = {}) {
  const headers = { ...extra };
  const token = getToken();
  if (token) headers.Authorization = `Bearer ${token}`;
  return headers;
}

function promptForToken() {
  if (authPromptOpen) return Promise.resolve(false);
  authPromptOpen = true;
  return new Promise((resolve) => {
    const input = el('input', {
      type: 'password',
      class: 'input',
      placeholder: 'Paste UTA_WEB_TOKEN bearer token…',
      autocomplete: 'off',
    });
    const finish = (saved) => {
      authPromptOpen = false;
      closeModal();
      resolve(saved);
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
    setTimeout(() => input.focus(), 30);
  });
}

async function request(path, options = {}, retried = false) {
  const method = options.method || 'GET';
  const headers = authHeaders(options.headers || {});
  const fetchOpts = { method, headers, credentials: 'same-origin' };
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    fetchOpts.body = JSON.stringify(options.body);
  }
  const resp = await fetch(path, fetchOpts);
  if (resp.status === 401 && !retried) {
    const saved = await promptForToken();
    if (saved) return request(path, options, true);
    throw new Error('Unauthorized (401) — Bearer token required');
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
  missionCheck: (payload) => request('/api/missions/check', { method: 'POST', body: payload }),
  worktrees: () => request('/api/worktrees'),
  worktreeDiff: (id) => request(`/api/worktrees/${encodeURIComponent(id)}/diff`),
  worktreeIntegrate: (id) => request(`/api/worktrees/${encodeURIComponent(id)}/integrate`, { method: 'POST', body: {} }),
  worktreeDiscard: (id, payload = {}) => request(`/api/worktrees/${encodeURIComponent(id)}/discard`, { method: 'POST', body: payload }),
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
};

// Stream manager: prefers SSE with Last-Event-ID + exponential backoff; falls back to 3s polling.
// Uses fetch streaming when Bearer token is configured (EventSource cannot send Authorization headers).
export class LiveStream {
  constructor({ onStatus, onEvent }) {
    this.onStatus = onStatus;
    this.onEvent = onEvent;
    this.lastEventId = '';
    this.retryMs = 1000;
    this.maxRetryMs = 15000;
    this.stopped = false;
    this.es = null;
    this.abort = null;
    this.pollTimer = null;
    this.reconnectTimer = null;
    this.failures = 0;
  }

  start() {
    this.stopped = false;
    this._connect();
  }

  stop() {
    this.stopped = true;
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
      es.onopen = () => {
        this.failures = 0;
        this.retryMs = 1000;
        this._stopPolling();
        this.onStatus('live', 'LIVE · SSE');
      };
      for (const evtName of ['snapshot', 'trajectory', 'sessions_updated', 'hitl_updated']) {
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
      es.onerror = () => {
        es.close();
        this.es = null;
        this._scheduleReconnect();
      };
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
      try {
        const [sessions, pending] = await Promise.all([
          api.sessions().catch(() => null),
          api.hitlPending().catch(() => null),
        ]);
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
      } catch {
        this.onStatus('error', 'OFFLINE');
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
