// Safe DOM helpers, formatters, SVG chart utilities, drawer, modal & toast.
// STRICT CSP / XSS RULE: never use innerHTML or inline event/style attributes.

const SVG_NS = 'http://www.w3.org/2000/svg';

function appendChild(parent, child) {
  if (child === null || child === undefined || child === false) return;
  if (Array.isArray(child)) {
    for (const c of child) appendChild(parent, c);
    return;
  }
  if (child instanceof Node) {
    parent.appendChild(child);
    return;
  }
  parent.appendChild(document.createTextNode(String(child)));
}

export function el(tag, attrs = null, children = null) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [key, val] of Object.entries(attrs)) {
      if (val === null || val === undefined || val === false) continue;
      if (key === 'className' || key === 'class') {
        node.className = String(val);
      } else if (key === 'text') {
        node.textContent = String(val);
      } else if (key === 'dataset' && typeof val === 'object') {
        for (const [dk, dv] of Object.entries(val)) {
          if (dv !== null && dv !== undefined && dv !== false) {
            node.dataset[dk] = String(dv);
          }
        }
      } else if (key === 'value' && ('value' in node)) {
        node.value = String(val);
      } else if (key === 'checked' && ('checked' in node)) {
        node.checked = Boolean(val);
      } else if (key === 'disabled' && ('disabled' in node)) {
        node.disabled = Boolean(val);
      } else if (key === 'selected' && ('selected' in node)) {
        node.selected = Boolean(val);
      } else if (key === 'hidden') {
        node.hidden = Boolean(val);
      } else if (key.startsWith('on') && typeof val === 'function') {
        node.addEventListener(key.slice(2).toLowerCase(), val);
      } else if (val === true) {
        node.setAttribute(key, '');
      } else {
        node.setAttribute(key, String(val));
      }
    }
  }
  if (children !== null && children !== undefined) {
    appendChild(node, children);
  }
  return node;
}

export function svgEl(tag, attrs = null, children = null) {
  const node = document.createElementNS(SVG_NS, tag);
  if (attrs) {
    for (const [key, val] of Object.entries(attrs)) {
      if (val === null || val === undefined || val === false) continue;
      if (key === 'text') {
        node.textContent = String(val);
      } else {
        node.setAttribute(key, String(val));
      }
    }
  }
  if (children !== null && children !== undefined) {
    appendChild(node, children);
  }
  return node;
}

export function clear(node) {
  if (!node) return node;
  while (node.firstChild) node.removeChild(node.firstChild);
  return node;
}

export function replace(node, ...children) {
  clear(node);
  for (const c of children) appendChild(node, c);
  return node;
}

export function debounce(fn, waitMs = 200) {
  let timer = null;
  return (...args) => {
    if (timer) clearTimeout(timer);
    timer = setTimeout(() => {
      timer = null;
      fn(...args);
    }, waitMs);
  };
}

export function shortID(id, len = 8) {
  if (!id) return '—';
  const s = String(id);
  return s.length <= len ? s : s.slice(0, len);
}

export function fmtUSD(cents) {
  const n = Number(cents);
  if (!Number.isFinite(n) || n <= 0) return '$0.00';
  const dollars = n / 100;
  if (dollars < 0.01) return '$' + dollars.toFixed(4);
  if (dollars < 1) return '$' + dollars.toFixed(3);
  return '$' + dollars.toFixed(2);
}

export function fmtTokens(count) {
  const n = Number(count);
  if (!Number.isFinite(n) || n <= 0) return '0';
  if (n >= 1_000_000) return (n / 1_000_000).toFixed(2) + 'M';
  if (n >= 1_000) return (n / 1_000).toFixed(1) + 'k';
  return String(Math.round(n));
}

export function fmtDuration(ms) {
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '0ms';
  if (n < 1000) return Math.round(n) + 'ms';
  const sec = n / 1000;
  if (sec < 60) return sec.toFixed(sec < 10 ? 1 : 0) + 's';
  const min = Math.floor(sec / 60);
  const rem = Math.round(sec % 60);
  if (min < 60) return `${min}m ${rem}s`;
  const hr = Math.floor(min / 60);
  return `${hr}h ${min % 60}m`;
}

export function fmtRelativeTime(input) {
  if (!input) return '—';
  const t = typeof input === 'number' ? input : Date.parse(String(input));
  if (!Number.isFinite(t)) return String(input);
  const diffSec = Math.round((Date.now() - t) / 1000);
  if (diffSec < 0) {
    const abs = Math.abs(diffSec);
    if (abs < 60) return `in ${abs}s`;
    if (abs < 3600) return `in ${Math.floor(abs / 60)}m`;
    if (abs < 86400) return `in ${Math.floor(abs / 3600)}h`;
    return `in ${Math.floor(abs / 86400)}d`;
  }
  if (diffSec < 10) return 'just now';
  if (diffSec < 60) return `${diffSec}s ago`;
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`;
  return `${Math.floor(diffSec / 86400)}d ago`;
}

export function fmtCountdown(deadlineISO) {
  if (!deadlineISO) return 'no deadline';
  const t = Date.parse(String(deadlineISO));
  if (!Number.isFinite(t)) return String(deadlineISO);
  const diffSec = Math.floor((t - Date.now()) / 1000);
  if (diffSec <= 0) return 'expired';
  if (diffSec < 60) return `${diffSec}s left`;
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ${diffSec % 60}s left`;
  const h = Math.floor(diffSec / 3600);
  const m = Math.floor((diffSec % 3600) / 60);
  return `${h}h ${m}m left`;
}

export function fmtTimestamp(input) {
  if (!input) return '—';
  const d = new Date(input);
  if (Number.isNaN(d.getTime())) return String(input);
  return d.toISOString().replace('T', ' ').slice(0, 19) + 'Z';
}

export function safeJSON(val, maxLen = 0) {
  if (val === null || val === undefined) return '';
  let str;
  if (typeof val === 'string') {
    try {
      str = JSON.stringify(JSON.parse(val), null, 2);
    } catch {
      str = val;
    }
  } else {
    try {
      str = JSON.stringify(val, null, 2);
    } catch {
      str = String(val);
    }
  }
  if (maxLen > 0 && str.length > maxLen) {
    return str.slice(0, maxLen) + '\n… (truncated)';
  }
  return str;
}

export function statusTone(status) {
  const s = String(status || '').toLowerCase();
  if (['completed', 'done', 'ok', 'verified', 'pass', 'passed', 'approved', 'active', 'available', 'picked', 'integrated', 'recommended'].includes(s)) return 'ok';
  if (['running', 'in_progress', 'dispatched', 'info'].includes(s)) return 'info';
  if (['pending', 'warn', 'warning', 'partial', 'medium', 'med', 'paused', 'draft', 'unchained', 'superseded', 'awaiting_plan_approval', 'awaiting_breakpoint'].includes(s)) return 'warn';
  if (['failed', 'error', 'broken', 'denied', 'rejected', 'high', 'critical', 'severe', 'cancelled', 'tampered'].includes(s)) return 'hot';
  return 'default';
}

export function badge(text, tone = null) {
  const t = tone || statusTone(text);
  const cls = t === 'default' ? 'badge' : `badge badge-${t}`;
  return el('span', { class: cls, text: text || 'unknown' });
}

export function viewHeader({ eyebrow, title, subtitle, actions = [] }) {
  return el('div', { class: 'view-head' }, [
    el('div', null, [
      eyebrow ? el('div', { class: 'eyebrow mono', text: eyebrow }) : null,
      el('h1', { class: 'view-title', text: title }),
      subtitle ? el('p', { class: 'view-sub', text: subtitle }) : null,
    ]),
    actions.length ? el('div', { class: 'view-actions' }, actions) : null,
  ]);
}

export function emptyState(title, subtitle, actionNode = null) {
  return el('div', { class: 'empty-state' }, [
    el('h3', { class: 'empty-title', text: title }),
    el('p', { class: 'empty-sub', text: subtitle }),
    actionNode ? el('div', { class: 'mt-3' }, [actionNode]) : null,
  ]);
}

export function loadingState(message = 'Loading…') {
  return el('div', { class: 'view-loading' }, [
    el('span', { class: 'spinner', 'aria-hidden': 'true' }),
    el('span', { class: 'mono', text: message }),
  ]);
}

export function toast(message, tone = 'info', durationMs = 3200) {
  const region = document.getElementById('toast-region');
  if (!region) return;
  const cls = tone === 'ok' ? 'toast is-ok' : tone === 'warn' ? 'toast is-warn' : tone === 'err' ? 'toast is-err' : 'toast';
  const node = el('div', { class: cls, role: 'status' }, [
    el('span', { text: message }),
    el('button', {
      type: 'button',
      class: 'icon-btn',
      'aria-label': 'Dismiss notification',
      text: '✕',
      onClick: () => node.remove(),
    }),
  ]);
  region.appendChild(node);
  setTimeout(() => node.remove(), durationMs);
}

export async function copyText(text, label = 'Copied to clipboard') {
  const str = String(text ?? '');
  if (!str) return false;
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(str);
      toast(label, 'ok', 2000);
      return true;
    }
  } catch {
    // Fall through to execCommand fallback
  }
  const ta = el('textarea', { value: str, readonly: true, 'aria-hidden': 'true' });
  ta.className = 'sr-copy-temp';
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  ta.remove();
  if (ok) toast(label, 'ok', 2000);
  else toast('Copy failed — select and copy manually', 'warn', 3000);
  return ok;
}

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'area[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'summary',
  '[tabindex]:not([tabindex="-1"])',
].join(', ');

const trapStack = [];
let trapListenerBound = false;
let drawerOnClose = null;
let modalOnClose = null;

function getFocusableElements(container) {
  if (!container) return [];
  const nodes = container.querySelectorAll(FOCUSABLE_SELECTOR);
  const out = [];
  for (const node of nodes) {
    if (node.hasAttribute('hidden') || node.closest('[hidden]')) continue;
    if (node.getAttribute('aria-hidden') === 'true') continue;
    if (typeof node.getClientRects === 'function' && node.getClientRects().length === 0) continue;
    out.push(node);
  }
  return out;
}

function handleFocusTrapKeydown(e) {
  if (e.key !== 'Tab' || !trapStack.length) return;
  const top = trapStack[trapStack.length - 1];
  if (!top || !top.container || top.container.hidden || top.container.closest('[hidden]')) return;
  const focusables = getFocusableElements(top.container);
  if (!focusables.length) {
    e.preventDefault();
    if (!top.container.hasAttribute('tabindex')) top.container.setAttribute('tabindex', '-1');
    try { top.container.focus({ preventScroll: true }); } catch { /* ignore */ }
    return;
  }
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  const active = document.activeElement;
  if (e.shiftKey) {
    if (active === first || !top.container.contains(active)) {
      e.preventDefault();
      last.focus();
    }
  } else if (active === last || !top.container.contains(active)) {
    e.preventDefault();
    first.focus();
  }
}

export function activateFocusTrap(container, { initialFocus = null } = {}) {
  if (!container) return;
  if (!trapListenerBound && typeof document !== 'undefined') {
    document.addEventListener('keydown', handleFocusTrapKeydown, true);
    trapListenerBound = true;
  }
  const existingIdx = trapStack.findIndex((entry) => entry.container === container);
  let entry;
  if (existingIdx !== -1) {
    [entry] = trapStack.splice(existingIdx, 1);
  } else {
    const active = typeof document !== 'undefined' ? document.activeElement : null;
    const prevFocus = active && !container.contains(active) ? active : null;
    entry = { container, prevFocus };
  }
  trapStack.push(entry);

  const focusTarget = () => {
    if (container.hidden || container.closest('[hidden]')) return;
    if (initialFocus && container.contains(initialFocus) && !initialFocus.disabled) {
      try { initialFocus.focus({ preventScroll: true }); } catch { /* ignore */ }
      return;
    }
    const focusables = getFocusableElements(container);
    if (focusables.length) {
      try { focusables[0].focus({ preventScroll: true }); } catch { /* ignore */ }
    } else {
      if (!container.hasAttribute('tabindex')) container.setAttribute('tabindex', '-1');
      try { container.focus({ preventScroll: true }); } catch { /* ignore */ }
    }
  };
  focusTarget();
}

export function deactivateFocusTrap(container) {
  if (!container) return;
  const idx = trapStack.findIndex((entry) => entry.container === container);
  if (idx === -1) return;
  const [entry] = trapStack.splice(idx, 1);
  const prev = entry?.prevFocus;
  if (prev && prev.isConnected && !prev.closest?.('[hidden]') && typeof prev.focus === 'function') {
    try {
      prev.focus({ preventScroll: true });
    } catch {
      // ignore focus restore errors
    }
  }
}

export function openDrawer({ eyebrow = 'INSPECTOR', title = 'Details', body = null, onClose = null, initialFocus = null }) {
  const backdrop = document.getElementById('drawer-backdrop');
  const drawer = document.getElementById('drawer');
  const eyeEl = document.getElementById('drawer-eyebrow');
  const titleEl = document.getElementById('drawer-title');
  const bodyEl = document.getElementById('drawer-body');
  if (!drawer || !bodyEl) return;
  const prevCb = drawerOnClose;
  drawerOnClose = typeof onClose === 'function' ? onClose : null;
  if (prevCb && !drawer.hidden) {
    try { prevCb(); } catch { /* ignore */ }
  }
  if (eyeEl) eyeEl.textContent = eyebrow;
  if (titleEl) titleEl.textContent = title;
  replace(bodyEl, body);
  if (backdrop) backdrop.hidden = false;
  drawer.hidden = false;
  activateFocusTrap(drawer, { initialFocus });
}

export function closeDrawer() {
  const backdrop = document.getElementById('drawer-backdrop');
  const drawer = document.getElementById('drawer');
  const wasOpen = Boolean(drawer && !drawer.hidden);
  if (backdrop) backdrop.hidden = true;
  if (drawer) drawer.hidden = true;
  const cb = drawerOnClose;
  drawerOnClose = null;
  if (wasOpen && cb) {
    try { cb(); } catch { /* ignore */ }
  }
  if (drawer) deactivateFocusTrap(drawer);
}

export function openModal({ title = 'Dialog', body = null, footer = [], onClose = null, initialFocus = null }) {
  const backdrop = document.getElementById('modal-backdrop');
  const modal = document.getElementById('modal') || backdrop;
  const titleEl = document.getElementById('modal-title');
  const bodyEl = document.getElementById('modal-body');
  const footEl = document.getElementById('modal-foot');
  if (!backdrop || !bodyEl) return;
  const prevCb = modalOnClose;
  modalOnClose = typeof onClose === 'function' ? onClose : null;
  if (prevCb && !backdrop.hidden) {
    try { prevCb(); } catch { /* ignore */ }
  }
  if (titleEl) titleEl.textContent = title;
  replace(bodyEl, body);
  replace(footEl, ...(footer.length ? footer : [
    el('button', { type: 'button', class: 'btn', 'data-action': 'close-modal', text: 'Close' }),
  ]));
  backdrop.hidden = false;
  activateFocusTrap(modal, { initialFocus });
}

export function closeModal() {
  const backdrop = document.getElementById('modal-backdrop');
  const modal = document.getElementById('modal') || backdrop;
  const wasOpen = Boolean(backdrop && !backdrop.hidden);
  if (backdrop) backdrop.hidden = true;
  const cb = modalOnClose;
  modalOnClose = null;
  if (wasOpen && cb) {
    try { cb(); } catch { /* ignore */ }
  }
  if (modal) deactivateFocusTrap(modal);
}

export function isOverlayOpen() {
  const d = document.getElementById('drawer');
  const m = document.getElementById('modal-backdrop');
  const p = document.getElementById('palette-backdrop');
  return Boolean((p && !p.hidden) || (m && !m.hidden) || (d && !d.hidden));
}

// SVG Sparkline (strictly CSP-safe presentation attributes)
export function renderSparkline(values, { width = 320, height = 64, stroke = 'var(--accent)', fill = 'var(--accent-bg)' } = {}) {
  const nums = (values || []).map((v) => (Number.isFinite(Number(v)) ? Number(v) : 0));
  if (!nums.length) {
    return svgEl('svg', { viewBox: `0 0 ${width} ${height}`, class: 'chart-svg', role: 'img', 'aria-label': 'No spend data' }, [
      svgEl('line', { x1: 0, y1: height - 8, x2: width, y2: height - 8, stroke: 'var(--rule-2)', 'stroke-dasharray': '4 4' }),
    ]);
  }
  const pad = 6;
  const max = Math.max(...nums, 1);
  const step = nums.length > 1 ? (width - pad * 2) / (nums.length - 1) : 0;
  const points = nums.map((v, i) => {
    const x = pad + (nums.length > 1 ? i * step : (width - pad * 2) / 2);
    const y = height - pad - (v / max) * (height - pad * 2);
    return [x, y];
  });
  const lineD = points.map(([x, y], i) => `${i === 0 ? 'M' : 'L'}${x.toFixed(1)},${y.toFixed(1)}`).join(' ');
  const areaD = `${lineD} L${points[points.length - 1][0].toFixed(1)},${(height - pad).toFixed(1)} L${points[0][0].toFixed(1)},${(height - pad).toFixed(1)} Z`;

  return svgEl('svg', { viewBox: `0 0 ${width} ${height}`, class: 'chart-svg', role: 'img', 'aria-label': 'Cost trend sparkline' }, [
    svgEl('path', { d: areaD, fill }),
    svgEl('path', { d: lineD, fill: 'none', stroke, 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round' }),
    ...points.map(([x, y]) => svgEl('circle', { cx: x.toFixed(1), cy: y.toFixed(1), r: 2.4, fill: stroke })),
  ]);
}

const CHART_PALETTE = [
  'var(--accent)',
  'var(--mint)',
  'var(--info)',
  'var(--warn)',
  'var(--hot)',
  'var(--accent-2)',
];

// Horizontal stacked bar SVG for breakdown slices
export function renderStackedBar(items, { height = 24, width = 560 } = {}) {
  const valid = (items || []).filter((it) => Number(it.value) > 0);
  const total = valid.reduce((acc, it) => acc + Number(it.value), 0);
  if (!valid.length || total <= 0) {
    return el('div', { class: 'muted text-xs mono', text: 'No non-zero usage in this window.' });
  }
  let x = 0;
  const rects = valid.map((it, idx) => {
    const w = (Number(it.value) / total) * width;
    const color = it.color || CHART_PALETTE[idx % CHART_PALETTE.length];
    const r = svgEl('rect', {
      x: x.toFixed(2),
      y: 0,
      width: Math.max(w, 1).toFixed(2),
      height,
      fill: color,
    }, [
      svgEl('title', { text: `${it.label}: ${it.display || it.value}` }),
    ]);
    x += w;
    return r;
  });

  return el('div', null, [
    svgEl('svg', { viewBox: `0 0 ${width} ${height}`, class: 'chart-svg', role: 'img', 'aria-label': 'Stacked breakdown chart' }, [
      svgEl('rect', { x: 0, y: 0, width, height, rx: 4, fill: 'var(--bg-3)' }),
      ...rects,
    ]),
    el('div', { class: 'legend' }, valid.map((it, idx) =>
      el('span', { class: 'legend-item' }, [
        svgEl('svg', { width: 10, height: 10, viewBox: '0 0 10 10', 'aria-hidden': 'true' }, [
          svgEl('rect', { width: 10, height: 10, rx: 2, fill: it.color || CHART_PALETTE[idx % CHART_PALETTE.length] }),
        ]),
        el('span', { text: `${it.label} (${it.display || it.value})` }),
      ])
    )),
  ]);
}

// Progress meter SVG (zero inline style attributes)
export function renderMeter(pct, tone = 'accent') {
  const clamped = Math.max(0, Math.min(100, Number(pct) || 0));
  const color = tone === 'hot' ? 'var(--hot)' : tone === 'warn' ? 'var(--warn)' : tone === 'ok' ? 'var(--mint)' : 'var(--accent)';
  return svgEl('svg', { viewBox: '0 0 200 8', preserveAspectRatio: 'none', class: 'budget-svg', role: 'progressbar', 'aria-valuenow': Math.round(clamped), 'aria-valuemin': 0, 'aria-valuemax': 100 }, [
    svgEl('rect', { x: 0, y: 0, width: 200, height: 8, rx: 4, fill: 'var(--bg-3)' }),
    clamped > 0 ? svgEl('rect', { x: 0, y: 0, width: (clamped * 2).toFixed(1), height: 8, rx: 4, fill: color }) : null,
  ]);
}

// Simple fuzzy substring/subsequence matcher returning score or -1
export function fuzzyScore(query, target) {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return 0;
  const t = String(target || '').toLowerCase();
  const idx = t.indexOf(q);
  if (idx !== -1) return 100 - Math.min(idx, 50) - Math.min(t.length - q.length, 40) * 0.1;
  let qi = 0;
  let score = 0;
  for (let ti = 0; ti < t.length && qi < q.length; ti++) {
    if (t[ti] === q[qi]) {
      score += 2;
      qi++;
    }
  }
  return qi === q.length ? score : -1;
}
