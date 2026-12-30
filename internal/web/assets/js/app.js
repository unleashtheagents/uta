// Main bootstrap, hash router, global state store, SSE wiring, and event delegation.

import { api, LiveStream, onTokenChange, setToken } from './api.js';
import { el, svgEl, replace, loadingState, emptyState, badge, fmtUSD, closeDrawer, closeModal, toast, shortID } from './ui.js';
import { PaletteAndKeys } from './palette.js';
import { openTerminalDrawer } from './terminal.js';

import * as overviewView from './views/overview.js';
import * as sessionsView from './views/sessions.js';
import * as approvalsView from './views/approvals.js';
import * as costView from './views/cost.js';
import * as memoryView from './views/memory.js';
import * as ledgerView from './views/ledger.js';
import * as modesView from './views/modes.js';
import * as providersView from './views/providers.js';
import * as protocolsView from './views/protocols.js';
import * as worktreesView from './views/worktrees.js';
import * as boardView from './views/board.js';
import { openNewRunModal } from './views/newrun.js';

const THEME_KEY = 'uta.web.theme';
const RAIL_KEY = 'uta.web.railCollapsed';
const NOTIF_KEY = 'uta_notifications';

const seenHitlIds = new Set();
const seenBrokenIds = new Set();
let notifSeededHitl = false;
let notifSeededSessions = false;
let notifBtn = null;

const VIEWS = {
  overview: overviewView,
  sessions: sessionsView,
  approvals: approvalsView,
  cost: costView,
  memory: memoryView,
  ledger: ledgerView,
  modes: modesView,
  providers: providersView,
  protocols: protocolsView,
  worktrees: worktreesView,
  board: boardView,
};

const state = {
  route: 'overview',
  param: '',
  dash: null,
  sessions: [],
  sessionsTotal: null,
  providers: [],
  hitlPending: [],
  hitlRecent: [],
  activeRuns: [],
  connStatus: 'connecting',
  connLabel: 'CONNECTING',
  backendError: '',
};

let activeView = null;
let renderSeq = 0;
let lastErrToast = { msg: '', at: 0 };
let activeRunsFailed = false;

function formatFetchError(err) {
  const raw = String(err?.message || '').trim();
  if (!raw) return 'Request failed';
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error.trim()) {
      return parsed.error.trim();
    }
  } catch {
    // non-JSON error text
  }
  return raw;
}

function syncBackendErrorBanner() {
  const workspace = document.getElementById('workspace');
  if (!workspace) return;
  const existing = document.getElementById('backend-error-banner');
  if (!state.backendError) {
    if (existing) existing.remove();
    return;
  }
  const banner = el('div', {
    id: 'backend-error-banner',
    class: 'backend-err-banner',
    role: 'alert',
  }, [
    el('div', { class: 'backend-err-main' }, [
      badge('backend notice', 'warn'),
      el('span', { class: 'text-xs', text: state.backendError }),
    ]),
    el('div', { class: 'flex items-center gap-2' }, [
      el('button', {
        type: 'button',
        class: 'btn btn-sm',
        text: 'Retry',
        onClick: () => {
          ctx.refreshBase();
        },
      }),
      el('button', {
        type: 'button',
        class: 'icon-btn',
        'aria-label': 'Dismiss backend notice',
        text: '✕',
        onClick: () => {
          state.backendError = '';
          syncBackendErrorBanner();
        },
      }),
    ]),
  ]);
  if (existing) {
    existing.replaceWith(banner);
  } else {
    workspace.prepend(banner);
  }
}

function clearBackendError() {
  if (!state.backendError) return;
  state.backendError = '';
  syncBackendErrorBanner();
}

function reportBackendError(contextLabel, err, { showInline = true, tone = 'warn' } = {}) {
  if (err?.name === 'AbortError') return;
  const detail = formatFetchError(err);
  const fullMsg = contextLabel ? `${contextLabel}: ${detail}` : detail;
  const now = Date.now();
  if (lastErrToast.msg !== fullMsg || now - lastErrToast.at > 15000) {
    lastErrToast = { msg: fullMsg, at: now };
    toast(fullMsg, tone, 4200);
  }
  if (showInline) {
    state.backendError = fullMsg;
    syncBackendErrorBanner();
  }
}

function notificationsSupported() {
  return typeof window !== 'undefined' && 'Notification' in window && typeof window.Notification === 'function';
}

function loadNotifPref() {
  try {
    return localStorage.getItem(NOTIF_KEY) === '1';
  } catch {
    return false;
  }
}

function saveNotifPref(enabled) {
  try {
    localStorage.setItem(NOTIF_KEY, enabled ? '1' : '0');
  } catch {
    // ignore
  }
}

function notificationsActive() {
  return notificationsSupported() && loadNotifPref() && window.Notification.permission === 'granted';
}

function renderNotifIcon(active, blocked) {
  const path = svgEl('path', {
    d: 'M8 2a3.5 3.5 0 0 0-3.5 3.5v2.2c0 .6-.2 1.2-.6 1.7L3 10.5v1h10v-1l-.9-1.1a2.7 2.7 0 0 1-.6-1.7V5.5A3.5 3.5 0 0 0 8 2Zm-1.4 10.5a1.4 1.4 0 0 0 2.8 0',
    fill: 'none',
    stroke: 'currentColor',
    'stroke-width': 1.35,
    'stroke-linecap': 'round',
    'stroke-linejoin': 'round',
  });
  const slash = (!active || blocked)
    ? svgEl('line', {
      x1: 2.5,
      y1: 2.5,
      x2: 13.5,
      y2: 13.5,
      stroke: 'currentColor',
      'stroke-width': 1.35,
      'stroke-linecap': 'round',
    })
    : null;
  return svgEl('svg', { viewBox: '0 0 16 16', width: 15, height: 15, 'aria-hidden': 'true' }, [path, slash]);
}

function updateNotifButton() {
  if (!notifBtn) return;
  if (!notificationsSupported()) {
    notifBtn.disabled = true;
    notifBtn.className = 'icon-btn';
    notifBtn.setAttribute('aria-pressed', 'false');
    notifBtn.title = 'Desktop alerts unavailable in this browser';
    replace(notifBtn, renderNotifIcon(false, true));
    return;
  }
  const perm = window.Notification.permission;
  const active = loadNotifPref() && perm === 'granted';
  const blocked = perm === 'denied';
  notifBtn.disabled = false;
  notifBtn.className = active ? 'icon-btn text-mint' : blocked ? 'icon-btn text-hot' : 'icon-btn';
  notifBtn.setAttribute('aria-pressed', active ? 'true' : 'false');
  notifBtn.title = active
    ? 'Desktop alerts ON (click to pause)'
    : blocked
      ? 'Desktop alerts blocked by browser settings'
      : 'Enable desktop alerts for HITL approvals & broken ledgers';
  replace(notifBtn, renderNotifIcon(active, blocked));
}

async function toggleNotifications() {
  if (!notificationsSupported()) {
    toast('Desktop notifications are not supported here', 'warn');
    return;
  }
  if (loadNotifPref() && window.Notification.permission === 'granted') {
    saveNotifPref(false);
    updateNotifButton();
    toast('Desktop alerts paused', 'info', 2200);
    return;
  }
  if (window.Notification.permission === 'denied') {
    saveNotifPref(false);
    updateNotifButton();
    toast('Notifications blocked in browser settings', 'warn', 3200);
    return;
  }
  if (window.Notification.permission === 'granted') {
    saveNotifPref(true);
    updateNotifButton();
    toast('Desktop alerts enabled', 'ok', 2200);
    return;
  }
  try {
    const result = await window.Notification.requestPermission();
    const granted = result === 'granted';
    saveNotifPref(granted);
    updateNotifButton();
    toast(granted ? 'Desktop alerts enabled' : 'Desktop alerts declined', granted ? 'ok' : 'warn', 2600);
  } catch {
    saveNotifPref(false);
    updateNotifButton();
  }
}

function fireNotification(title, body, tag, route) {
  if (!notificationsActive()) return;
  try {
    const n = new window.Notification(title, { body, tag });
    n.addEventListener('click', () => {
      try { window.focus(); } catch { /* ignore */ }
      if (route) navigate(route);
      try { n.close(); } catch { /* ignore */ }
    });
  } catch {
    // Graceful no-op in restricted browser contexts
  }
}

function processHitlNotifications(list, { allowNotify = true } = {}) {
  if (!Array.isArray(list)) return;
  const shouldFire = allowNotify && notifSeededHitl;
  for (const item of list) {
    const id = String(item?.action_id || item?.id || '').trim();
    if (!id || seenHitlIds.has(id)) continue;
    seenHitlIds.add(id);
    if (shouldFire) {
      const label = item?.action || item?.tool || item?.kind || 'Approval required';
      const sid = item?.session_id ? ` · ${shortID(item.session_id)}` : '';
      fireNotification('uta · Approval Required', `${label}${sid}`, `uta-hitl-${id}`, 'approvals');
    }
  }
  notifSeededHitl = true;
}

function processSessionLedgerNotifications(list, { allowNotify = true } = {}) {
  if (!Array.isArray(list)) return;
  const shouldFire = allowNotify && notifSeededSessions;
  for (const sess of list) {
    const id = String(sess?.id || '').trim();
    if (!id) continue;
    const isBroken = String(sess?.ledger_status || '').toLowerCase() === 'broken';
    if (!isBroken || seenBrokenIds.has(id)) continue;
    seenBrokenIds.add(id);
    if (shouldFire) {
      const goal = sess?.goal ? String(sess.goal).slice(0, 80) : 'Ledger chain verification failed';
      fireNotification('uta · Broken Ledger Detected', `${shortID(id)} · ${goal}`, `uta-ledger-${id}`, `sessions/${id}`);
    }
  }
  notifSeededSessions = true;
}

function mountNotifButton() {
  const rightBar = document.querySelector('.topbar-right');
  if (!rightBar || document.getElementById('notif-toggle')) return;
  notifBtn = el('button', {
    type: 'button',
    id: 'notif-toggle',
    class: 'icon-btn',
    'aria-label': 'Toggle desktop alert notifications',
    'aria-pressed': 'false',
    onClick: () => { toggleNotifications(); },
  });
  const themeBtn = document.getElementById('theme-toggle');
  if (themeBtn && themeBtn.parentNode === rightBar) {
    rightBar.insertBefore(notifBtn, themeBtn);
  } else {
    rightBar.appendChild(notifBtn);
  }
  updateNotifButton();
}

function loadTheme() {
  try {
    return localStorage.getItem(THEME_KEY) || 'dark';
  } catch {
    return 'dark';
  }
}

function applyTheme(theme) {
  const next = theme === 'light' ? 'light' : 'dark';
  document.documentElement.setAttribute('data-theme', next);
  try {
    localStorage.setItem(THEME_KEY, next);
  } catch {
    // ignore
  }
}

function toggleTheme() {
  const cur = document.documentElement.getAttribute('data-theme') || 'dark';
  applyTheme(cur === 'dark' ? 'light' : 'dark');
}

function loadRailCollapsed() {
  try {
    return localStorage.getItem(RAIL_KEY) === '1';
  } catch {
    return false;
  }
}

function toggleRail() {
  const shell = document.getElementById('app-shell');
  if (!shell) return;
  if (window.matchMedia('(max-width: 900px)').matches) {
    const open = shell.classList.toggle('rail-open');
    const scrim = document.getElementById('rail-scrim');
    if (scrim) scrim.hidden = !open;
    return;
  }
  const collapsed = shell.classList.toggle('rail-collapsed');
  try {
    localStorage.setItem(RAIL_KEY, collapsed ? '1' : '0');
  } catch {
    // ignore
  }
}

function closeMobileRail() {
  const shell = document.getElementById('app-shell');
  const scrim = document.getElementById('rail-scrim');
  if (shell) shell.classList.remove('rail-open');
  if (scrim) scrim.hidden = true;
}

function parseHash() {
  const raw = (window.location.hash || '').replace(/^#\/?/, '').trim();
  if (!raw) return { route: 'overview', param: '' };
  const parts = raw.split('/').filter(Boolean);
  const route = VIEWS[parts[0]] ? parts[0] : 'overview';
  const param = parts.slice(1).map((p) => {
    try { return decodeURIComponent(p); } catch { return p; }
  }).join('/');
  return { route, param };
}

function navigate(path) {
  const clean = String(path || 'overview').replace(/^#?\/?/, '');
  if (window.location.hash === `#/${clean}`) {
    renderRoute();
  } else {
    window.location.hash = `#/${clean}`;
  }
  closeMobileRail();
}

function updateChrome() {
  // Active nav highlight + ARIA current page
  document.querySelectorAll('.rail-item').forEach((node) => {
    const isActive = node.dataset.route === state.route;
    node.classList.toggle('is-active', isActive);
    if (isActive) node.setAttribute('aria-current', 'page');
    else node.removeAttribute('aria-current');
  });

  // Topbar project & active thread
  const projEl = document.getElementById('topbar-project');
  if (projEl) {
    const project = state.dash?.project_name || state.dash?.project || state.dash?.summary?.project_name || state.dash?.summary?.project || window.location.host;
    projEl.textContent = project;
  }
  const threadEl = document.getElementById('topbar-thread');
  if (threadEl) {
    const active = state.dash?.active_thread || '';
    if (active) {
      const match = (state.dash?.threads || []).find((t) => t.id === active || t.active);
      threadEl.textContent = `thread: ${match?.name || active.slice(0, 8)}`;
      threadEl.hidden = false;
    } else {
      threadEl.hidden = true;
    }
  }

  // Cost 24h chip
  const costEl = document.getElementById('topbar-cost-val');
  if (costEl) {
    const buckets = state.dash?.cost_24h || [];
    const totalCents = Array.isArray(buckets)
      ? buckets.reduce((acc, b) => acc + (Number(b.usd_cents ?? b.USDCents ?? b.total_usd_cents ?? b.cents ?? 0) || 0), 0)
      : 0;
    costEl.textContent = buckets.length ? fmtUSD(totalCents) : '—';
  }

  // HITL badges
  const pendingCount = (state.hitlPending || []).length;
  const hitlTop = document.getElementById('topbar-hitl');
  const hitlTopCount = document.getElementById('topbar-hitl-count');
  const hitlRail = document.getElementById('rail-hitl-badge');
  if (hitlTopCount) hitlTopCount.textContent = String(pendingCount);
  if (hitlTop) hitlTop.classList.toggle('has-pending', pendingCount > 0);
  if (hitlRail) {
    hitlRail.textContent = String(pendingCount);
    hitlRail.hidden = pendingCount === 0;
  }

  // Sessions badge
  const sessRail = document.getElementById('rail-sessions-badge');
  if (sessRail) {
    const activeCount = (state.activeRuns || []).length;
    const total = state.sessionsTotal ?? state.dash?.summary?.sessions_total ?? state.sessions.length;
    sessRail.textContent = activeCount > 0 ? `${activeCount} live` : String(total);
    sessRail.classList.toggle('badge-mint', activeCount > 0);
    sessRail.hidden = !total && activeCount === 0;
  }

  // Broken ledger badge
  const broken = (state.sessions || []).filter((s) => String(s.ledger_status || '').toLowerCase() === 'broken').length;
  const ledgerRail = document.getElementById('rail-ledger-badge');
  if (ledgerRail) {
    ledgerRail.textContent = String(broken);
    ledgerRail.hidden = broken === 0;
  }

  // Connection badge
  const badge = document.getElementById('conn-badge');
  const label = document.getElementById('conn-label');
  if (badge) {
    badge.classList.remove('is-live', 'is-poll', 'is-error');
    if (state.connStatus === 'live') badge.classList.add('is-live');
    else if (state.connStatus === 'poll') badge.classList.add('is-poll');
    else if (state.connStatus === 'error') badge.classList.add('is-error');
  }
  if (label) label.textContent = state.connLabel;

  const railScope = document.getElementById('rail-scope-label');
  if (railScope) railScope.textContent = window.location.host || 'localhost';
}

const ctx = {
  state,
  navigate,
  updateChrome,
  openNewRun: (initialTab = 'goal') => openNewRunModal(ctx, { initialTab }),
  openTerminal: (opts = {}) => openTerminalDrawer(ctx, opts),
  refreshActiveRuns: async () => {
    try {
      const res = await api.runsActive();
      activeRunsFailed = false;
      if (res && Array.isArray(res.runs)) {
        const prevKey = (state.activeRuns || []).map((r) => r.session_id).sort().join(',');
        const nextKey = res.runs.map((r) => r.session_id).sort().join(',');
        state.activeRuns = res.runs;
        updateChrome();
        if (prevKey !== nextKey && activeView && typeof activeView.onActiveRuns === 'function') {
          activeView.onActiveRuns(state.activeRuns);
        }
      }
    } catch (err) {
      if (!activeRunsFailed && err?.status !== 401) {
        activeRunsFailed = true;
        reportBackendError('Active runs poll failed', err, { showInline: false, tone: 'warn' });
      }
    }
    return state.activeRuns;
  },
  refreshBase: async () => {
    const errors = [];
    const capture = (label, promise) => promise.catch((err) => {
      errors.push({ label, err });
      return null;
    });
    const [dash, sessions, providers, pending, activeRes] = await Promise.all([
      capture('dash', api.dash()),
      capture('sessions', api.sessions()),
      capture('providers', api.providers()),
      capture('approvals', api.hitlPending()),
      capture('runs', api.runsActive()),
    ]);
    if (dash) state.dash = dash;
    if (Array.isArray(sessions)) {
      state.sessions = sessions;
      processSessionLedgerNotifications(sessions, { allowNotify: notifSeededSessions });
    }
    if (Array.isArray(providers)) state.providers = providers;
    if (Array.isArray(pending)) {
      state.hitlPending = pending;
      processHitlNotifications(pending, { allowNotify: notifSeededHitl });
    }
    if (activeRes && Array.isArray(activeRes.runs)) {
      state.activeRuns = activeRes.runs;
      activeRunsFailed = false;
    }
    if (dash?.summary?.sessions_total !== undefined) {
      state.sessionsTotal = dash.summary.sessions_total;
    }
    if (errors.length === 0) {
      clearBackendError();
    } else {
      const allFailed = errors.length === 5;
      const labels = errors.map((e) => e.label).join(', ');
      const contextLabel = allFailed ? 'Backend unreachable' : `Partial sync error (${labels})`;
      reportBackendError(contextLabel, errors[0].err, {
        showInline: true,
        tone: allFailed ? 'err' : 'warn',
      });
    }
    updateChrome();
  },
};

async function renderRoute() {
  const { route, param } = parseHash();
  const prevRoute = state.route;
  state.route = route;
  state.param = param;
  updateChrome();

  const workspace = document.getElementById('workspace');
  if (!workspace) return;

  // Allow active view to handle intra-route param changes without full remount
  if (activeView && prevRoute === route && typeof activeView.onParam === 'function') {
    activeView.onParam(param);
    return;
  }

  if (activeView && typeof activeView.unmount === 'function') {
    try { activeView.unmount(); } catch { /* ignore */ }
  }
  activeView = null;

  const viewMod = VIEWS[route] || overviewView;
  const seq = ++renderSeq;
  replace(workspace, loadingState(`Loading ${route}…`));

  try {
    const handle = await viewMod.mount(workspace, ctx, param);
    if (seq !== renderSeq) {
      if (handle && typeof handle.unmount === 'function') handle.unmount();
      return;
    }
    activeView = handle || null;
    syncBackendErrorBanner();
  } catch (err) {
    if (seq !== renderSeq) return;
    replace(workspace, emptyState(`Could not load ${route}`, err?.message || 'Unexpected error communicating with uta backend.'));
    syncBackendErrorBanner();
  }
}

function handleSSE(eventName, payload) {
  if (eventName === 'snapshot' || eventName === 'sessions_updated') {
    const isUpdate = eventName === 'sessions_updated';
    if (Array.isArray(payload?.sessions)) {
      state.sessions = payload.sessions;
      processSessionLedgerNotifications(payload.sessions, { allowNotify: isUpdate });
    }
    if (typeof payload?.sessions_total === 'number') {
      state.sessionsTotal = payload.sessions_total;
    }
    if (typeof payload?.pending_count === 'number' && Array.isArray(payload?.pending)) {
      state.hitlPending = payload.pending;
      processHitlNotifications(payload.pending, { allowNotify: false });
    }
    updateChrome();
  } else if (eventName === 'hitl_updated') {
    if (Array.isArray(payload?.pending)) {
      state.hitlPending = payload.pending;
      processHitlNotifications(payload.pending, { allowNotify: true });
    } else if (typeof payload?.pending_count === 'number' && payload.pending_count === 0) {
      state.hitlPending = [];
      notifSeededHitl = true;
    } else {
      api.hitlPending().then((list) => {
        if (Array.isArray(list)) {
          state.hitlPending = list;
          processHitlNotifications(list, { allowNotify: true });
          updateChrome();
          if (activeView?.onEvent) activeView.onEvent('hitl_updated', { pending: list, pending_count: list.length });
        }
      }).catch((err) => {
        reportBackendError('HITL sync failed', err, { showInline: false, tone: 'warn' });
      });
    }
    updateChrome();
  }

  if (activeView && typeof activeView.onEvent === 'function') {
    activeView.onEvent(eventName, payload);
  }
}

async function consumeURLPairCode() {
  try {
    const url = new URL(window.location.href);
    const code = (url.searchParams.get('pair') || '').trim();
    if (!code) return;
    url.searchParams.delete('pair');
    const nextHash = url.hash || '#/overview';
    window.history.replaceState(null, '', `${url.pathname}${url.search}${nextHash}`);
    const res = await api.pairExchange(code);
    if (res && res.token) {
      setToken(res.token);
      toast('Device paired with uta control plane', 'ok', 3200);
    }
  } catch (err) {
    toast(`Pairing failed: ${formatFetchError(err)}`, 'err', 4200);
  }
}

function registerServiceWorker() {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
  try {
    navigator.serviceWorker.register('/sw.js', { scope: '/' }).catch(() => null);
  } catch {
    // Graceful no-op in restricted contexts
  }
}

async function init() {
  applyTheme(loadTheme());
  mountNotifButton();
  registerServiceWorker();
  await consumeURLPairCode();
  const shell = document.getElementById('app-shell');
  if (shell && loadRailCollapsed()) shell.classList.add('rail-collapsed');

  const palette = new PaletteAndKeys({
    state,
    navigate,
    toggleTheme,
    toggleRail,
    openNewRun: (initialTab) => openNewRunModal(ctx, { initialTab }),
    openTerminal: () => openTerminalDrawer(ctx),
    getViewHandler: () => activeView,
  });
  palette.init();

  // Global delegated click handler for data-action controls
  document.addEventListener('click', (e) => {
    if (e.target.closest('[data-stop-prop="true"]') && !e.target.closest('[data-action]')) {
      return;
    }
    const trigger = e.target.closest('[data-action]');
    if (!trigger) return;
    const action = trigger.dataset.action;
    if (action === 'nav') {
      e.preventDefault();
      const target = trigger.dataset.route || (trigger.getAttribute('href') || '').replace(/^#\/?/, '');
      if (target) navigate(target);
    } else if (action === 'toggle-theme') {
      toggleTheme();
    } else if (action === 'toggle-rail') {
      toggleRail();
    } else if (action === 'close-rail') {
      closeMobileRail();
    } else if (action === 'open-palette') {
      palette.open();
    } else if (action === 'open-new-run') {
      openNewRunModal(ctx, { initialTab: 'goal' });
    } else if (action === 'open-terminal') {
      openTerminalDrawer(ctx);
    } else if (action === 'close-palette') {
      if (e.target === trigger) palette.close();
    } else if (action === 'open-shortcuts') {
      palette.openShortcuts();
    } else if (action === 'close-drawer') {
      closeDrawer();
    } else if (action === 'close-modal') {
      if (e.target === trigger || trigger.tagName === 'BUTTON') closeModal();
    }
  });

  window.addEventListener('hashchange', () => renderRoute());

  // Initial base data fetch (non-blocking for shell)
  await ctx.refreshBase();
  await renderRoute();

  // Connect live SSE stream with backoff + poll fallback
  const stream = new LiveStream({
    onStatus: (status, label) => {
      state.connStatus = status;
      state.connLabel = label;
      if (status === 'live') clearBackendError();
      updateChrome();
    },
    onEvent: handleSSE,
    onError: (err) => {
      reportBackendError('Live stream poll failed', err, { showInline: true, tone: 'err' });
    },
  });
  stream.start();

  // Immediately clear stale auth notices once a Bearer token is saved (LiveStream reconnects SSE itself).
  onTokenChange((token) => {
    if (token) {
      clearBackendError();
    }
  });

  // Lightweight polling for active in-server runs so Cancel Run stays fresh
  setInterval(() => {
    if (!document.hidden) ctx.refreshActiveRuns();
  }, 4000);
}

init();
