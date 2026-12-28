// 07 / Modes & Ideas — dynamic trait-dispatched panes from /api/dash panes (NO hardcoded marketing cards!) + Ideas Backlog.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, safeJSON, fmtRelativeTime,
} from '../ui.js';

function renderPaneContent(pane) {
  if (!pane || typeof pane !== 'object') {
    return el('div', { class: 'muted text-xs', text: 'Empty pane payload.' });
  }
  const summaryFields = [];
  const nested = {};
  for (const [k, v] of Object.entries(pane)) {
    if (v === null || v === undefined || v === '') continue;
    if (typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean') {
      summaryFields.push([k, String(v)]);
    } else if (Array.isArray(v)) {
      nested[k] = v;
    } else if (typeof v === 'object') {
      nested[k] = v;
    }
  }

  const children = [];
  if (summaryFields.length) {
    children.push(el('div', { class: 'detail-kv' }, summaryFields.flatMap(([k, v]) => [
      el('div', { class: 'detail-k', text: k }),
      el('div', { class: 'detail-v mono', text: v }),
    ])));
  }
  for (const [k, v] of Object.entries(nested)) {
    if (Array.isArray(v) && v.length === 0) continue;
    if (typeof v === 'object' && !Array.isArray(v) && Object.keys(v).length === 0) continue;
    children.push(el('div', { class: 'mt-2' }, [
      el('div', { class: 'mono text-xs muted mb-2', text: k.toUpperCase() }),
      el('pre', { class: 'code-block', text: safeJSON(v, 900) }),
    ]));
  }
  if (!children.length) {
    return el('div', { class: 'muted text-xs', text: 'No active metrics reported for this mode pane yet.' });
  }
  return el('div', null, children);
}

function ideaMode(idea) {
  if (!idea || typeof idea !== 'object') return '';
  if (idea.mode || idea.mode_name) return String(idea.mode || idea.mode_name);
  if (Array.isArray(idea.tags)) {
    for (const tag of idea.tags) {
      const s = String(tag || '');
      if (s.toLowerCase().startsWith('mode:')) return s.slice(5);
    }
  }
  return '';
}

export async function mount(root, ctx) {
  let modeFilter = '';
  let ideas = [];

  const loadIdeas = async () => {
    const res = await api.ideas(modeFilter).catch(() => null);
    if (Array.isArray(res?.ideas)) ideas = res.ideas;
    else if (Array.isArray(res)) ideas = res;
    else if (Array.isArray(ctx.state.dash?.ideas)) ideas = ctx.state.dash.ideas;
    else ideas = [];
  };

  await loadIdeas();

  const render = () => {
    const panes = ctx.state.dash?.panes && typeof ctx.state.dash.panes === 'object'
      ? ctx.state.dash.panes
      : {};
    const paneNames = Object.keys(panes).sort();

    const paneCards = paneNames.length
      ? el('div', { class: 'grid-cards mb-3' }, paneNames.map((name) => {
        const p = panes[name];
        const layout = p?.layout || p?.kind || 'dynamic';
        return el('div', { class: 'panel' }, [
          el('div', { class: 'panel-head' }, [
            el('h2', { class: 'panel-title', text: name }),
            badge(String(layout), 'accent'),
          ]),
          el('div', { class: 'panel-body' }, [renderPaneContent(p)]),
        ]);
      }))
      : emptyState('No dynamic mode panes available', 'Configure mode profiles or run sessions so /api/dash can dispatch live mode panes.');

    const modeSelect = el('select', { class: 'select' }, [
      el('option', { value: '', text: 'All modes', selected: modeFilter === '' }),
      ...paneNames.map((n) => el('option', { value: n, text: n, selected: modeFilter === n })),
    ]);
    modeSelect.addEventListener('change', async () => {
      modeFilter = modeSelect.value;
      await loadIdeas();
      render();
    });

    const filteredIdeas = modeFilter
      ? ideas.filter((i) => ideaMode(i).toLowerCase() === modeFilter.toLowerCase())
      : ideas;

    const ideasPanel = el('div', { class: 'panel mt-4' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Ideas Backlog' }),
        el('div', { class: 'flex items-center gap-2' }, [
          modeSelect,
          badge(`${filteredIdeas.length}`, 'default'),
        ]),
      ]),
      el('div', { class: 'panel-body flush' }, [
        filteredIdeas.length
          ? el('div', { class: 'table-wrap' }, [
            el('table', { class: 'table' }, [
              el('thead', null, [
                el('tr', null, [
                  el('th', { text: 'ID' }),
                  el('th', { text: 'Title' }),
                  el('th', { text: 'Mode' }),
                  el('th', { text: 'Status' }),
                  el('th', { text: 'Updated' }),
                ]),
              ]),
              el('tbody', null, filteredIdeas.map((idea) =>
                el('tr', null, [
                  el('td', { class: 'mono text-xs muted', text: String(idea.id ?? '—') }),
                  el('td', { class: 'cell-primary', text: idea.title || idea.summary || idea.goal || '(untitled)' }),
                  el('td', { class: 'mono text-xs', text: ideaMode(idea) || '—' }),
                  el('td', null, [badge(idea.status || 'open')]),
                  el('td', { class: 'mono text-xs muted', text: fmtRelativeTime(idea.updated_at || idea.created_at) }),
                ])
              )),
            ]),
          ])
          : el('div', { class: 'panel-body muted text-sm', text: 'No ideas found for this mode filter.' }),
      ]),
    ]);

    replace(root,
      viewHeader({
        eyebrow: '07 / MODES & IDEAS',
        title: 'Dynamic Mode Panes & Backlog',
        subtitle: 'Live trait-dispatched panes reported directly by /api/dash alongside the improve ideas board.',
        actions: [
          el('button', {
            type: 'button',
            class: 'btn',
            text: 'Refresh',
            onClick: async () => {
              await ctx.refreshBase();
              await loadIdeas();
              render();
            },
          }),
        ],
      }),
      paneCards,
      ideasPanel
    );
  };

  render();
  return { unmount() {} };
}
