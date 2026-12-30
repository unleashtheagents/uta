// 11 / Kanban Mission Board & Automation Review Queue
// STRICT CSP / XSS RULE: zero innerHTML, zero inline event/style attributes.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  toast, shortID, fmtRelativeTime,
} from '../ui.js';

const COLUMNS = [
  { id: 'queued', label: 'Queued', tone: 'default' },
  { id: 'in_progress', label: 'In Progress', tone: 'info' },
  { id: 'in_review', label: 'In Review', tone: 'warn' },
  { id: 'done', label: 'Done', tone: 'ok' },
];

const KIND_FILTERS = [
  { id: 'all', label: 'All' },
  { id: 'queue', label: 'Queue' },
  { id: 'session', label: 'Sessions' },
  { id: 'worktree', label: 'Worktrees' },
  { id: 'race', label: 'Races' },
  { id: 'idea', label: 'Ideas' },
];

function fmtCostUSD(usd) {
  const n = Number(usd);
  if (!Number.isFinite(n) || n <= 0) return '';
  if (n < 0.01) return '$' + n.toFixed(4);
  if (n < 1) return '$' + n.toFixed(3);
  return '$' + n.toFixed(2);
}

function hasValidTimestamp(ts) {
  if (!ts) return false;
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return false;
  return d.getUTCFullYear() > 1;
}

function extractErrMessage(err, fallback = 'Request failed') {
  const raw = String(err?.message || '').trim();
  if (!raw) return fallback;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error.trim()) {
      return parsed.error.trim();
    }
  } catch {
    // non-JSON text
  }
  return raw;
}

export async function mount(root, ctx) {
  let boardData = null;
  let loading = true;
  let error = '';
  let kindFilter = 'all';
  let query = '';
  let busyCardId = '';
  let unmounted = false;

  const filterHost = el('div', { class: 'board-filters' });
  const boardHost = el('div');

  const loadBoard = async ({ silent = false } = {}) => {
    if (!silent) {
      loading = true;
      error = '';
      render();
    }
    try {
      boardData = await api.board();
      error = '';
    } catch (err) {
      error = extractErrMessage(err, 'Could not load board data.');
    } finally {
      loading = false;
      if (!unmounted) render();
    }
  };

  const runQueueAction = async (card, action) => {
    if (!card || busyCardId) return;
    busyCardId = card.id;
    render();
    try {
      await api.automationQueueAction(card.id, action);
      const label = action === 'mark_merged' ? 'Marked merged' : action === 'requeue' ? 'Requeued' : 'Dismissed';
      toast(`${label}: ${card.title || card.id}`, 'ok', 2600);
      await loadBoard({ silent: true });
    } catch (err) {
      toast(`Queue action failed: ${extractErrMessage(err)}`, 'err', 3800);
    } finally {
      busyCardId = '';
      if (!unmounted) render();
    }
  };

  const cardMatches = (card) => {
    if (kindFilter !== 'all' && card.kind !== kindFilter) return false;
    const q = query.trim().toLowerCase();
    if (!q) return true;
    const hay = [
      card.id,
      card.kind,
      card.title,
      card.subtitle,
      card.status,
      card.source,
      card.automation,
      ...(Array.isArray(card.tags) ? card.tags : []),
    ].filter(Boolean).join(' ').toLowerCase();
    return hay.includes(q);
  };

  const renderCard = (card) => {
    const isBusy = busyCardId === card.id;
    const costStr = fmtCostUSD(card.cost_usd);
    const ts = hasValidTimestamp(card.updated_at)
      ? card.updated_at
      : (hasValidTimestamp(card.created_at) ? card.created_at : '');
    const st = String(card.status || '').toLowerCase();

    const actions = [];
    if (card.session_id) {
      actions.push(el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        text: 'Session →',
        onClick: () => ctx.navigate(`sessions/${encodeURIComponent(card.session_id)}`),
      }));
    }
    if (card.worktree_id) {
      actions.push(el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        text: 'Review →',
        onClick: () => ctx.navigate(`worktrees/${encodeURIComponent(card.worktree_id)}`),
      }));
    }
    if (card.race_id) {
      actions.push(el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        text: 'Compare →',
        onClick: () => ctx.navigate(`worktrees/races/${encodeURIComponent(card.race_id)}`),
      }));
    }
    if (!card.session_id && !card.worktree_id && !card.race_id && card.route) {
      actions.push(el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        text: 'Open →',
        onClick: () => ctx.navigate(card.route),
      }));
    }

    if (card.kind === 'queue') {
      if (st !== 'merged') {
        actions.push(el('button', {
          type: 'button',
          class: 'btn btn-mint btn-sm',
          text: isBusy ? '…' : 'Mark Merged',
          disabled: Boolean(busyCardId),
          onClick: () => runQueueAction(card, 'mark_merged'),
        }));
      }
      if (st === 'dismissed' || st === 'failed') {
        actions.push(el('button', {
          type: 'button',
          class: 'btn btn-sm',
          text: isBusy ? '…' : 'Requeue',
          disabled: Boolean(busyCardId),
          onClick: () => runQueueAction(card, 'requeue'),
        }));
      }
      if (st !== 'dismissed' && st !== 'merged') {
        actions.push(el('button', {
          type: 'button',
          class: 'btn btn-danger btn-sm',
          text: isBusy ? '…' : 'Dismiss',
          disabled: Boolean(busyCardId),
          onClick: () => runQueueAction(card, 'dismiss'),
        }));
      }
    }

    const metaBits = [];
    if (card.automation) metaBits.push(card.automation);
    if (card.source) metaBits.push(card.source);
    if (card.source_ref) metaBits.push(card.source_ref);
    if (costStr) metaBits.push(costStr);
    if (ts) metaBits.push(fmtRelativeTime(ts));

    return el('article', { class: `board-card kind-${card.kind}` }, [
      el('div', { class: 'board-card-head' }, [
        el('div', { class: 'flex items-center gap-1 wrap' }, [
          badge(card.kind, card.kind === 'queue' ? 'accent' : card.kind === 'race' ? 'info' : 'default'),
          badge(card.status || 'unknown'),
          card.verify_passed === true ? badge('verify pass', 'ok') : null,
          card.verify_passed === false && (st === 'review' || st === 'failed') ? badge('verify fail', 'hot') : null,
        ]),
        el('span', { class: 'mono text-xs muted', text: shortID(card.id, 10) }),
      ]),
      el('div', { class: 'board-card-title', text: card.title || card.id }),
      card.subtitle ? el('div', { class: 'board-card-sub', text: card.subtitle }) : null,
      card.error ? el('div', { class: 'board-card-err mono text-xs text-hot', text: card.error }) : null,
      metaBits.length ? el('div', { class: 'board-card-meta mono text-xs muted', text: metaBits.join(' · ') }) : null,
      actions.length ? el('div', { class: 'board-card-actions' }, actions) : null,
    ]);
  };

  const renderFilters = () => {
    const kindCounts = boardData?.kind_counts || {};
    const totalCount = boardData?.counts?.total ?? 0;

    const searchInput = el('input', {
      type: 'search',
      class: 'input board-search',
      placeholder: 'Filter cards… (/)',
      value: query,
      dataset: { role: 'search' },
      'aria-label': 'Filter board cards',
    });
    searchInput.addEventListener('input', () => {
      query = searchInput.value;
      renderColumns();
    });

    replace(filterHost,
      el('div', { class: 'flex items-center gap-1 wrap' }, KIND_FILTERS.map((f) => {
        const count = f.id === 'all' ? totalCount : (kindCounts[f.id] ?? 0);
        return el('button', {
          type: 'button',
          class: `filter-chip${kindFilter === f.id ? ' is-active' : ''}`,
          text: `${f.label} (${count})`,
          onClick: () => {
            kindFilter = f.id;
            renderFilters();
            renderColumns();
          },
        });
      })),
      searchInput
    );
  };

  const renderColumns = () => {
    if (loading && !boardData) {
      replace(boardHost, loadingState('Aggregating Kanban board…'));
      return;
    }
    if (error) {
      replace(boardHost, el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: error }),
      ]));
      return;
    }
    const cols = boardData?.columns || {};
    let visibleTotal = 0;

    const colNodes = COLUMNS.map((col) => {
      const rawItems = Array.isArray(cols[col.id]) ? cols[col.id] : [];
      const items = rawItems.filter(cardMatches);
      visibleTotal += items.length;
      return el('section', { class: `board-col col-${col.id}`, 'aria-label': col.label }, [
        el('div', { class: 'board-col-head' }, [
          el('span', { class: 'board-col-title mono', text: col.label }),
          badge(String(items.length), items.length > 0 ? col.tone : 'default'),
        ]),
        el('div', { class: 'board-col-body' }, items.length
          ? items.map(renderCard)
          : [el('div', { class: 'board-col-empty mono text-xs muted', text: 'No items' })]
        ),
      ]);
    });

    if (visibleTotal === 0 && !query && kindFilter === 'all') {
      replace(boardHost, emptyState(
        'Board is empty',
        'Launch a run, start an automation queue, create a worktree, or record an idea to populate the Kanban board.'
      ));
      return;
    }

    replace(boardHost, el('div', { class: 'board-grid' }, colNodes));
  };

  const render = () => {
    renderFilters();
    renderColumns();
  };

  replace(root,
    viewHeader({
      eyebrow: '11 / MISSION BOARD & AUTOMATION QUEUE',
      title: 'Kanban Board',
      subtitle: 'Unified 4-column control plane across automation queue items, active runs, linked worktrees, Best-of-N races, and ideas.',
      actions: [
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Daemon Terminal',
          onClick: () => ctx.openTerminal && ctx.openTerminal(),
        }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: '+ New Run',
          onClick: () => ctx.openNewRun && ctx.openNewRun('goal'),
        }),
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Refresh',
          onClick: () => loadBoard(),
        }),
      ],
    }),
    filterHost,
    boardHost
  );

  await loadBoard();

  return {
    onEvent(eventName) {
      if (eventName === 'sessions_updated' || eventName === 'hitl_updated' || eventName === 'snapshot') {
        loadBoard({ silent: true });
      }
    },
    onActiveRuns() {
      loadBoard({ silent: true });
    },
    onKey() { return false; },
    unmount() {
      unmounted = true;
    },
  };
}
