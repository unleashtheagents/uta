// Cmd/Ctrl+K fuzzy command palette, unified /api/search, focus trap & global keyboard shortcut manager.

import { api } from './api.js';
import {
  el, replace, fuzzyScore, shortID, openModal, isOverlayOpen, closeDrawer, closeModal,
  activateFocusTrap, deactivateFocusTrap,
} from './ui.js';

const GO_MAP = {
  o: 'overview',
  s: 'sessions',
  a: 'approvals',
  c: 'cost',
  m: 'memory',
  l: 'ledger',
  d: 'modes',
  p: 'providers',
  i: 'protocols',
  w: 'worktrees',
  b: 'board',
};

const SHORTCUT_DOCS = [
  ['Cmd/Ctrl + K', 'Open command palette'],
  ['N', 'Launch new run / .steer check'],
  ['T', 'Open Daemon Terminal VT pane'],
  ['/', 'Focus search / filter input'],
  ['G then O', 'Go to Overview'],
  ['G then S', 'Go to Sessions'],
  ['G then A', 'Go to Approvals (HITL)'],
  ['G then C', 'Go to Cost & Budget'],
  ['G then M', 'Go to Memory & Whiteboard'],
  ['G then L', 'Go to Ledger & Sentinel'],
  ['G then D', 'Go to Modes & Ideas'],
  ['G then P', 'Go to Providers & Skills'],
  ['G then I', 'Go to Protocols (MCP/ACP)'],
  ['G then W', 'Go to Worktrees & PRs'],
  ['G then B', 'Go to Mission Board (Kanban)'],
  ['J / K', 'Move selection down / up'],
  ['A / D', 'Approve / Deny (Approvals)'],
  ['F', 'Toggle follow live (Transcript)'],
  ['Space / ← / →', 'Play & step (Replay)'],
  ['Esc', 'Close overlay / palette'],
  ['?', 'Show this shortcut guide'],
];

function isTypingTarget(target) {
  if (!target) return false;
  const tag = (target.tagName || '').toLowerCase();
  return tag === 'input' || tag === 'textarea' || tag === 'select' || target.isContentEditable;
}

export class PaletteAndKeys {
  constructor({ state, navigate, toggleTheme, toggleRail, openNewRun, openTerminal, getViewHandler }) {
    this.state = state;
    this.navigate = navigate;
    this.toggleTheme = toggleTheme;
    this.toggleRail = toggleRail;
    this.openNewRun = openNewRun;
    this.openTerminal = openTerminal;
    this.getViewHandler = getViewHandler;
    this.selectedIdx = 0;
    this.items = [];
    this.gPending = false;
    this.gTimer = null;

    // Unified remote search state (debounced 180ms, abort + sequence guarded)
    this.searchTimer = null;
    this.searchAbort = null;
    this.searchSeq = 0;
    this.searchLoading = false;
    this.searchError = '';
    this.remoteQuery = '';
    this.remoteGroups = null;

    this.backdrop = document.getElementById('palette-backdrop');
    this.paletteEl = document.getElementById('palette');
    this.input = document.getElementById('palette-input');
    this.list = document.getElementById('palette-list');
  }

  init() {
    if (this.input) {
      this.input.placeholder = 'Search sessions, memory, events, ideas, worktrees, or jump…';
      this.input.addEventListener('input', () => this._onQueryInput());
      this.input.addEventListener('keydown', (e) => {
        if (e.key === 'ArrowDown') {
          e.preventDefault();
          this.move(1);
        } else if (e.key === 'ArrowUp') {
          e.preventDefault();
          this.move(-1);
        } else if (e.key === 'Enter') {
          e.preventDefault();
          this.runSelected();
        } else if (e.key === 'Escape') {
          e.preventDefault();
          e.stopPropagation();
          this.close();
        }
      });
    }
    window.addEventListener('keydown', (e) => this.handleKey(e));
  }

  _cancelSearch() {
    if (this.searchTimer) {
      clearTimeout(this.searchTimer);
      this.searchTimer = null;
    }
    if (this.searchAbort) {
      this.searchAbort.abort();
      this.searchAbort = null;
    }
    this.searchSeq += 1;
    this.searchLoading = false;
  }

  _onQueryInput() {
    this.selectedIdx = 0;
    const q = (this.input ? this.input.value : '').trim();
    this._cancelSearch();

    if (q.length < 2) {
      this.remoteQuery = '';
      this.remoteGroups = null;
      this.searchError = '';
      this.render();
      return;
    }

    if (q !== this.remoteQuery) {
      this.remoteGroups = null;
    }
    this.searchLoading = true;
    this.searchError = '';
    this.render();

    const seq = this.searchSeq;
    this.searchTimer = setTimeout(async () => {
      this.searchTimer = null;
      const ctrl = new AbortController();
      this.searchAbort = ctrl;
      try {
        const res = await api.search(q, 15, { signal: ctrl.signal });
        if (seq !== this.searchSeq || !this.backdrop || this.backdrop.hidden) return;
        this.remoteGroups = res?.groups || {
          sessions: [],
          memory: [],
          events: [],
          ideas: [],
          worktrees: [],
        };
        this.remoteQuery = q;
        this.searchError = '';
        this.searchLoading = false;
        this.render();
      } catch (err) {
        if (err?.name === 'AbortError' || seq !== this.searchSeq) return;
        this.searchLoading = false;
        this.searchError = err?.message || 'Workspace search unavailable';
        this.render();
      } finally {
        if (this.searchAbort === ctrl) this.searchAbort = null;
      }
    }, 180);
  }

  open() {
    if (!this.backdrop || !this.input) return;
    this._cancelSearch();
    this.remoteQuery = '';
    this.remoteGroups = null;
    this.searchError = '';
    this.backdrop.hidden = false;
    this.input.value = '';
    this.selectedIdx = 0;
    this.render();
    activateFocusTrap(this.paletteEl || this.backdrop, { initialFocus: this.input });
  }

  close() {
    this._cancelSearch();
    if (this.backdrop && !this.backdrop.hidden) {
      this.backdrop.hidden = true;
      deactivateFocusTrap(this.paletteEl || this.backdrop);
    }
  }

  openShortcuts() {
    const grid = el('div', { class: 'shortcuts-grid' }, SHORTCUT_DOCS.map(([keys, desc]) =>
      el('div', { class: 'shortcut-row' }, [
        el('span', { text: desc }),
        el('kbd', { text: keys }),
      ])
    ));
    openModal({ title: 'Keyboard Shortcuts', body: grid });
  }

  _buildItems() {
    const items = [
      { kind: 'view', title: 'Overview', meta: 'G O', run: () => this.navigate('overview') },
      { kind: 'view', title: 'Sessions & DAG Inspector', meta: 'G S', run: () => this.navigate('sessions') },
      { kind: 'view', title: `Approvals (HITL Queue)`, meta: `${this.state.hitlPending.length} pending`, run: () => this.navigate('approvals') },
      { kind: 'view', title: 'Cost & Budget', meta: 'G C', run: () => this.navigate('cost') },
      { kind: 'view', title: 'Memory & Whiteboard', meta: 'G M', run: () => this.navigate('memory') },
      { kind: 'view', title: 'Ledger & Sentinel', meta: 'G L', run: () => this.navigate('ledger') },
      { kind: 'view', title: 'Modes & Ideas', meta: 'G D', run: () => this.navigate('modes') },
      { kind: 'view', title: 'Providers & Skills', meta: 'G P', run: () => this.navigate('providers') },
      { kind: 'view', title: 'Protocols (MCP & ACP)', meta: 'G I', run: () => this.navigate('protocols') },
      { kind: 'view', title: 'Worktrees & PRs', meta: 'G W', run: () => this.navigate('worktrees') },
      { kind: 'view', title: 'Mission Board (Kanban & Queue)', meta: 'G B', run: () => this.navigate('board') },
      { kind: 'action', title: 'New Run (Launch Goal)', meta: 'N', run: () => this.openNewRun && this.openNewRun('goal') },
      { kind: 'action', title: 'Open Daemon Terminal VT Pane', meta: 'T', run: () => this.openTerminal && this.openTerminal() },
      { kind: 'action', title: 'Steer Check (.steer diagnostics)', meta: 'mission', run: () => this.openNewRun && this.openNewRun('steer') },
      { kind: 'action', title: 'Toggle Dark / Light Theme', meta: 'theme', run: () => this.toggleTheme() },
      { kind: 'action', title: 'Toggle Sidebar Rail', meta: 'layout', run: () => this.toggleRail() },
      { kind: 'action', title: 'Show Keyboard Shortcuts', meta: '?', run: () => this.openShortcuts() },
    ];
    for (const s of (this.state.sessions || []).slice(0, 20)) {
      items.push({
        kind: 'session',
        title: s.goal || shortID(s.id),
        meta: `${shortID(s.id)} · ${s.status || '—'}`,
        run: () => this.navigate(`sessions/${s.id}`),
      });
    }
    const panes = this.state.dash?.panes || {};
    for (const mode of Object.keys(panes)) {
      items.push({
        kind: 'mode',
        title: `Mode pane: ${mode}`,
        meta: 'modes',
        run: () => this.navigate('modes'),
      });
    }
    return items;
  }

  _buildRemoteSections() {
    const groups = this.remoteGroups;
    if (!groups || typeof groups !== 'object') return [];
    const sections = [];

    const sessions = Array.isArray(groups.sessions) ? groups.sessions : [];
    if (sessions.length) {
      sections.push({
        label: 'Sessions',
        items: sessions.map((s) => ({
          kind: 'session',
          title: s.goal || shortID(s.id),
          meta: [shortID(s.id), s.status, s.worker, s.mode_name].filter(Boolean).join(' · '),
          run: () => this.navigate(`sessions/${encodeURIComponent(s.id)}`),
        })),
      });
    }

    const memory = Array.isArray(groups.memory) ? groups.memory : [];
    if (memory.length) {
      sections.push({
        label: 'Memory',
        items: memory.map((m) => ({
          kind: 'memory',
          title: m.body || `Fact #${m.id}`,
          meta: [m.id ? `#${m.id}` : '', m.mode_name].filter(Boolean).join(' · ') || 'fact',
          run: () => this.navigate('memory'),
        })),
      });
    }

    const events = Array.isArray(groups.events) ? groups.events : [];
    if (events.length) {
      sections.push({
        label: 'Events & Errors',
        items: events.map((ev) => ({
          kind: 'event',
          title: ev.summary || ev.kind || `Event #${ev.id}`,
          meta: [ev.kind, ev.session_id ? shortID(ev.session_id) : ''].filter(Boolean).join(' · '),
          run: () => this.navigate(ev.session_id ? `sessions/${encodeURIComponent(ev.session_id)}` : 'sessions'),
        })),
      });
    }

    const ideas = Array.isArray(groups.ideas) ? groups.ideas : [];
    if (ideas.length) {
      sections.push({
        label: 'Ideas',
        items: ideas.map((idea) => ({
          kind: 'idea',
          title: idea.title || `Idea #${idea.id}`,
          meta: [idea.status, idea.mode].filter(Boolean).join(' · ') || 'idea',
          run: () => this.navigate('modes'),
        })),
      });
    }

    const worktrees = Array.isArray(groups.worktrees) ? groups.worktrees : [];
    if (worktrees.length) {
      sections.push({
        label: 'Worktrees',
        items: worktrees.map((wt) => {
          const shortPath = wt.path ? String(wt.path).split('/').slice(-2).join('/') : '';
          return {
            kind: 'worktree',
            title: wt.branch || wt.path || wt.id,
            meta: [wt.dirty ? 'dirty' : 'clean', shortPath].filter(Boolean).join(' · '),
            run: () => this.navigate(wt.id ? `worktrees/${encodeURIComponent(wt.id)}` : 'worktrees'),
          };
        }),
      });
    }

    return sections;
  }

  _renderOption(item, idx) {
    return el('li', {
      class: `palette-item${idx === this.selectedIdx ? ' is-selected' : ''}`,
      role: 'option',
      dataset: { idx: String(idx) },
      'aria-selected': idx === this.selectedIdx ? 'true' : 'false',
      onClick: () => {
        this.close();
        item.run();
      },
      onMouseEnter: () => {
        this.selectedIdx = idx;
        this._highlight();
      },
    }, [
      el('div', { class: 'palette-item-main' }, [
        el('span', { class: 'palette-item-kind', text: item.kind }),
        el('span', { class: 'palette-item-title', text: item.title }),
      ]),
      el('span', { class: 'palette-item-meta', text: item.meta }),
    ]);
  }

  render() {
    if (!this.list) return;
    const rawQ = this.input ? this.input.value : '';
    const q = rawQ.trim();
    const remoteSections = q.length >= 2 ? this._buildRemoteSections() : [];
    const hasRemoteSessions = remoteSections.some((sec) => sec.label === 'Sessions' && sec.items.length > 0);

    const scoredLocal = [];
    for (const item of this._buildItems()) {
      // Avoid duplicating local sessions when authoritative remote search returned Sessions
      if (hasRemoteSessions && item.kind === 'session') continue;
      const score = fuzzyScore(rawQ, `${item.kind} ${item.title} ${item.meta}`);
      if (score >= 0) scoredLocal.push({ item, score });
    }
    scoredLocal.sort((a, b) => b.score - a.score);
    const localItems = scoredLocal.slice(0, q.length >= 2 ? 12 : 40).map((s) => s.item);

    const flatItems = [];
    const nodes = [];
    const showGroupHeaders = q.length >= 2 && (remoteSections.length > 0 || this.searchLoading || Boolean(this.searchError));

    if (localItems.length) {
      if (showGroupHeaders) {
        nodes.push(el('li', { class: 'palette-group-head mono', role: 'presentation', text: 'Commands & Views' }));
      }
      for (const item of localItems) {
        const idx = flatItems.length;
        flatItems.push(item);
        nodes.push(this._renderOption(item, idx));
      }
    }

    for (const sec of remoteSections) {
      nodes.push(el('li', { class: 'palette-group-head mono', role: 'presentation', text: `${sec.label} (${sec.items.length})` }));
      for (const item of sec.items) {
        const idx = flatItems.length;
        flatItems.push(item);
        nodes.push(this._renderOption(item, idx));
      }
    }

    if (this.searchLoading && q.length >= 2) {
      nodes.push(el('li', { class: 'palette-status mono', role: 'status' }, [
        el('span', { class: 'spinner palette-spinner', 'aria-hidden': 'true' }),
        el('span', { text: `Searching workspace for “${q}”…` }),
      ]));
    } else if (this.searchError && q.length >= 2) {
      nodes.push(el('li', { class: 'palette-status is-warn mono', role: 'status', text: `Search unavailable (${this.searchError}) — showing local commands` }));
    }

    this.items = flatItems;
    if (this.selectedIdx >= this.items.length) this.selectedIdx = 0;

    if (!nodes.length) {
      replace(this.list, el('li', {
        class: 'palette-empty',
        text: q.length >= 2
          ? 'No matching commands, sessions, memory, events, ideas, or worktrees.'
          : 'No matching views, sessions, or actions.',
      }));
      return;
    }

    replace(this.list, ...nodes);
    this._highlight();
  }

  _highlight() {
    if (!this.list) return;
    const nodes = this.list.querySelectorAll('.palette-item');
    nodes.forEach((n) => {
      const idx = Number(n.dataset.idx);
      const isSelected = idx === this.selectedIdx;
      n.classList.toggle('is-selected', isSelected);
      n.setAttribute('aria-selected', isSelected ? 'true' : 'false');
    });
  }

  move(delta) {
    if (!this.items.length) return;
    this.selectedIdx = (this.selectedIdx + delta + this.items.length) % this.items.length;
    this._highlight();
    const active = this.list.querySelector(`.palette-item[data-idx="${this.selectedIdx}"]`);
    if (active && active.scrollIntoView) active.scrollIntoView({ block: 'nearest' });
  }

  runSelected() {
    const item = this.items[this.selectedIdx];
    if (!item) return;
    this.close();
    item.run();
  }

  handleKey(e) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      if (this.backdrop && !this.backdrop.hidden) this.close();
      else this.open();
      return;
    }
    if (e.key === 'Escape') {
      if (this.backdrop && !this.backdrop.hidden) {
        this.close();
        return;
      }
      const modal = document.getElementById('modal-backdrop');
      if (modal && !modal.hidden) {
        closeModal();
        return;
      }
      const drawer = document.getElementById('drawer');
      if (drawer && !drawer.hidden) {
        closeDrawer();
        return;
      }
      return;
    }
    if (this.backdrop && !this.backdrop.hidden) return;
    if (isTypingTarget(e.target)) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;

    const key = e.key.toLowerCase();
    if (this.gPending) {
      this.gPending = false;
      if (this.gTimer) {
        clearTimeout(this.gTimer);
        this.gTimer = null;
      }
      const route = GO_MAP[key];
      if (route) {
        e.preventDefault();
        this.navigate(route);
        return;
      }
    }
    if (key === 'g') {
      this.gPending = true;
      this.gTimer = setTimeout(() => { this.gPending = false; }, 1200);
      return;
    }
    if (e.key === '?') {
      e.preventDefault();
      this.openShortcuts();
      return;
    }
    if (key === 'n' && !isOverlayOpen() && this.openNewRun) {
      e.preventDefault();
      this.openNewRun('goal');
      return;
    }
    if (key === 't' && !isOverlayOpen() && this.openTerminal) {
      e.preventDefault();
      this.openTerminal();
      return;
    }
    if (e.key === '/') {
      const search = document.querySelector('#workspace [data-role="search"]');
      if (search) {
        e.preventDefault();
        search.focus();
      }
      return;
    }
    if (isOverlayOpen()) return;

    const handler = this.getViewHandler();
    if (handler && typeof handler.onKey === 'function') {
      if (handler.onKey(e)) e.preventDefault();
    }
  }
}
