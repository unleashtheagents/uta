// Cmd/Ctrl+K fuzzy command palette & global keyboard shortcut manager.

import { el, replace, fuzzyScore, shortID, openModal, isOverlayOpen, closeDrawer, closeModal } from './ui.js';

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
};

const SHORTCUT_DOCS = [
  ['Cmd/Ctrl + K', 'Open command palette'],
  ['N', 'Launch new run / .steer check'],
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
  constructor({ state, navigate, toggleTheme, toggleRail, openNewRun, getViewHandler }) {
    this.state = state;
    this.navigate = navigate;
    this.toggleTheme = toggleTheme;
    this.toggleRail = toggleRail;
    this.openNewRun = openNewRun;
    this.getViewHandler = getViewHandler;
    this.selectedIdx = 0;
    this.items = [];
    this.gPending = false;
    this.gTimer = null;

    this.backdrop = document.getElementById('palette-backdrop');
    this.input = document.getElementById('palette-input');
    this.list = document.getElementById('palette-list');
  }

  init() {
    if (this.input) {
      this.input.addEventListener('input', () => this.render());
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
          this.close();
        }
      });
    }
    window.addEventListener('keydown', (e) => this.handleKey(e));
  }

  open() {
    if (!this.backdrop || !this.input) return;
    this.backdrop.hidden = false;
    this.input.value = '';
    this.selectedIdx = 0;
    this.render();
    setTimeout(() => this.input.focus(), 10);
  }

  close() {
    if (this.backdrop) this.backdrop.hidden = true;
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
      { kind: 'action', title: 'New Run (Launch Goal)', meta: 'N', run: () => this.openNewRun && this.openNewRun('goal') },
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

  render() {
    if (!this.list) return;
    const q = this.input ? this.input.value : '';
    const scored = [];
    for (const item of this._buildItems()) {
      const score = fuzzyScore(q, `${item.kind} ${item.title} ${item.meta}`);
      if (score >= 0) scored.push({ item, score });
    }
    scored.sort((a, b) => b.score - a.score);
    this.items = scored.slice(0, 40).map((s) => s.item);
    if (this.selectedIdx >= this.items.length) this.selectedIdx = 0;

    if (!this.items.length) {
      replace(this.list, el('li', { class: 'palette-empty', text: 'No matching views, sessions, or actions.' }));
      return;
    }

    replace(this.list, ...this.items.map((item, idx) =>
      el('li', {
        class: `palette-item${idx === this.selectedIdx ? ' is-selected' : ''}`,
        role: 'option',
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
      ])
    ));
  }

  _highlight() {
    if (!this.list) return;
    const nodes = this.list.querySelectorAll('.palette-item');
    nodes.forEach((n, idx) => {
      n.classList.toggle('is-selected', idx === this.selectedIdx);
      n.setAttribute('aria-selected', idx === this.selectedIdx ? 'true' : 'false');
    });
  }

  move(delta) {
    if (!this.items.length) return;
    this.selectedIdx = (this.selectedIdx + delta + this.items.length) % this.items.length;
    this._highlight();
    const active = this.list.querySelectorAll('.palette-item')[this.selectedIdx];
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
