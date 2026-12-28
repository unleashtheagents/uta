// 05 / Memory & Whiteboard — bi-temporal facts with Active/Historical/As-Of filter, Supersede modal, Forget, Whiteboard JSON editor.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  openModal, closeModal, toast, fmtRelativeTime, fmtTimestamp, safeJSON,
} from '../ui.js';

export async function mount(root) {
  let activeTab = 'facts';
  let scope = 'active'; // active | historical | as_of
  let asOf = '';
  let modeFilter = '';
  let query = '';
  let facts = [];
  let wbEntries = [];

  const loadFacts = async () => {
    const params = { mode: modeFilter, q: query };
    if (scope === 'as_of' && asOf) params.as_of = asOf;
    else if (scope === 'historical') params.as_of = 'all';
    const res = await api.memoryFacts(params);
    facts = Array.isArray(res?.facts) ? res.facts : (Array.isArray(res) ? res : []);
  };

  const loadWhiteboard = async () => {
    const res = await api.whiteboard();
    wbEntries = Array.isArray(res?.entries) ? res.entries : (Array.isArray(res) ? res : []);
  };

  const openSupersedeModal = (fact) => {
    const bodyInput = el('textarea', { class: 'textarea', value: fact.body || fact.text || '' });
    const reasonInput = el('input', { type: 'text', class: 'input', placeholder: 'Reason for superseding this fact…' });
    openModal({
      title: `Supersede Fact #${fact.id}`,
      body: el('div', null, [
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'New Fact Body' }),
          bodyInput,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Reason (optional)' }),
          reasonInput,
        ]),
      ]),
      footer: [
        el('button', { type: 'button', class: 'btn', 'data-action': 'close-modal', text: 'Cancel' }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: 'Supersede',
          onClick: async () => {
            const body = bodyInput.value.trim();
            if (!body) return toast('Fact body cannot be empty', 'warn');
            try {
              await api.memorySupersede(fact.id, { body, reason: reasonInput.value.trim() || undefined });
              closeModal();
              toast(`Superseded fact #${fact.id}`, 'ok');
              await loadFacts();
              render();
            } catch (err) {
              toast(`Supersede failed: ${err.message}`, 'err');
            }
          },
        }),
      ],
    });
  };

  const openWhiteboardModal = (entry = null) => {
    const keyInput = el('input', {
      type: 'text',
      class: 'input mono',
      value: entry?.key || '',
      placeholder: 'whiteboard key…',
      disabled: Boolean(entry),
    });
    const valInput = el('textarea', {
      class: 'textarea mono',
      value: entry ? safeJSON(entry.value) : '{}',
      placeholder: 'JSON value or plain text…',
    });
    const noteInput = el('input', {
      type: 'text',
      class: 'input',
      value: entry?.note || '',
      placeholder: 'Optional note…',
    });
    openModal({
      title: entry ? `Edit ${entry.key}` : 'New Whiteboard Entry',
      body: el('div', null, [
        el('div', { class: 'field' }, [el('label', { class: 'field-label', text: 'Key' }), keyInput]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Value (JSON)' }),
          valInput,
          el('span', { class: 'field-hint', text: 'Parsed as JSON when valid; otherwise stored as string.' }),
        ]),
        el('div', { class: 'field' }, [el('label', { class: 'field-label', text: 'Note (optional)' }), noteInput]),
      ]),
      footer: [
        el('button', { type: 'button', class: 'btn', 'data-action': 'close-modal', text: 'Cancel' }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: 'Save Entry',
          onClick: async () => {
            const key = keyInput.value.trim();
            if (!key) return toast('Key is required', 'warn');
            let parsedVal = valInput.value;
            try { parsedVal = JSON.parse(valInput.value); } catch { /* store raw string */ }
            try {
              await api.whiteboardPut(key, { value: parsedVal, note: noteInput.value.trim() || undefined });
              closeModal();
              toast(`Saved whiteboard key "${key}"`, 'ok');
              await loadWhiteboard();
              render();
            } catch (err) {
              toast(`Save failed: ${err.message}`, 'err');
            }
          },
        }),
      ],
    });
  };

  const render = () => {
    const tabs = el('div', { class: 'tabs' }, [
      ['facts', 'Bi-Temporal Facts'],
      ['whiteboard', 'Whiteboard'],
    ].map(([id, label]) =>
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === id ? ' is-active' : ''}`,
        text: label,
        onClick: async () => {
          activeTab = id;
          try {
            if (activeTab === 'facts') await loadFacts();
            else await loadWhiteboard();
          } catch (err) {
            toast(err.message, 'err');
          }
          render();
        },
      })
    ));

    let bodyNode;
    if (activeTab === 'facts') {
      const searchEl = el('input', {
        type: 'search',
        class: 'input',
        value: query,
        placeholder: 'Search facts… (/)',
        dataset: { role: 'search' },
      });
      const modeEl = el('input', { type: 'text', class: 'input', value: modeFilter, placeholder: 'mode filter' });
      const scopeSel = el('select', { class: 'select' }, [
        el('option', { value: 'active', text: 'Active only', selected: scope === 'active' }),
        el('option', { value: 'historical', text: 'Include historical', selected: scope === 'historical' }),
        el('option', { value: 'as_of', text: 'As-Of timestamp', selected: scope === 'as_of' }),
      ]);
      const asOfEl = el('input', {
        type: 'text',
        class: 'input mono',
        value: asOf,
        placeholder: '2026-12-23T07:00:00Z',
        hidden: scope !== 'as_of',
      });
      scopeSel.addEventListener('change', () => {
        scope = scopeSel.value;
        asOfEl.hidden = scope !== 'as_of';
      });
      const applyBtn = el('button', {
        type: 'button',
        class: 'btn btn-primary',
        text: 'Query',
        onClick: async () => {
          query = searchEl.value.trim();
          modeFilter = modeEl.value.trim();
          asOf = asOfEl.value.trim();
          try {
            await loadFacts();
            render();
          } catch (err) {
            toast(`Memory query failed: ${err.message}`, 'err');
          }
        },
      });
      searchEl.addEventListener('keydown', (e) => { if (e.key === 'Enter') applyBtn.click(); });

      const listPanel = el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('h2', { class: 'panel-title', text: 'Institutional Memory Facts' }),
          badge(`${facts.length} facts`, 'default'),
        ]),
        el('div', { class: 'panel-body flush' }, [
          facts.length
            ? el('div', null, facts.map((f) => {
              const superseded = Boolean(f.superseded_by || f.valid_until || f.invalidated_at);
              return el('div', { class: 'fact-card' }, [
                el('div', { class: 'flex items-center justify-between gap-2 wrap' }, [
                  el('div', { class: 'flex items-center gap-2 wrap' }, [
                    el('span', { class: 'mono text-xs muted', text: `#${f.id}` }),
                    badge(superseded ? 'historical' : 'active', superseded ? 'warn' : 'ok'),
                    f.mode ? badge(`mode:${f.mode}`, 'accent') : null,
                    f.superseded_by ? badge(`→ #${f.superseded_by}`, 'default') : null,
                  ]),
                  !superseded ? el('div', { class: 'flex gap-2' }, [
                    el('button', { type: 'button', class: 'btn btn-sm', text: 'Supersede', onClick: () => openSupersedeModal(f) }),
                    el('button', {
                      type: 'button',
                      class: 'btn btn-sm btn-danger',
                      text: 'Forget',
                      onClick: async () => {
                        try {
                          await api.memoryForget(f.id);
                          toast(`Forgot fact #${f.id}`, 'ok');
                          await loadFacts();
                          render();
                        } catch (err) {
                          toast(`Forget failed: ${err.message}`, 'err');
                        }
                      },
                    }),
                  ]) : null,
                ]),
                el('div', { class: 'fact-body', text: f.body || f.text || f.content || '' }),
                el('div', { class: 'fact-meta' }, [
                  f.valid_from ? el('span', { text: `valid_from: ${fmtTimestamp(f.valid_from)}` }) : null,
                  f.valid_until ? el('span', { text: `valid_until: ${fmtTimestamp(f.valid_until)}` }) : null,
                  f.source_session_id ? el('span', { text: `src: ${String(f.source_session_id).slice(0, 8)}` }) : null,
                ]),
              ]);
            }))
            : el('div', { class: 'panel-body' }, [
              emptyState('No facts found', 'Adjust the time filter or search query, or record facts during agent sessions.'),
            ]),
        ]),
      ]);

      bodyNode = el('div', null, [
        el('div', { class: 'toolbar' }, [searchEl, modeEl, scopeSel, asOfEl, applyBtn]),
        listPanel,
      ]);
    } else {
      bodyNode = el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('h2', { class: 'panel-title', text: 'Shared Whiteboard Keys' }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-primary',
            text: '+ Set Key',
            onClick: () => openWhiteboardModal(null),
          }),
        ]),
        el('div', { class: 'panel-body flush' }, [
          wbEntries.length
            ? el('div', { class: 'table-wrap' }, [
              el('table', { class: 'table' }, [
                el('thead', null, [
                  el('tr', null, [
                    el('th', { text: 'Key' }),
                    el('th', { text: 'Value' }),
                    el('th', { text: 'Updated' }),
                    el('th', { text: 'Actions' }),
                  ]),
                ]),
                el('tbody', null, wbEntries.map((entry) =>
                  el('tr', null, [
                    el('td', { class: 'mono text-accent', text: entry.key }),
                    el('td', null, [el('pre', { class: 'code-block', text: safeJSON(entry.value, 240) })]),
                    el('td', { class: 'mono text-xs muted', text: fmtRelativeTime(entry.updated_at) }),
                    el('td', null, [
                      el('button', {
                        type: 'button',
                        class: 'btn btn-sm',
                        text: 'Edit',
                        onClick: () => openWhiteboardModal(entry),
                      }),
                    ]),
                  ])
                )),
              ]),
            ])
            : el('div', { class: 'panel-body' }, [
              emptyState('Whiteboard is empty', 'Create a shared key to coordinate structured state across agents.'),
            ]),
        ]),
      ]);
    }

    replace(root,
      viewHeader({
        eyebrow: '05 / MEMORY & WHITEBOARD',
        title: 'Memory & Shared State',
        subtitle: 'Inspect bi-temporal facts non-destructively (Supersede / Forget) and edit live inter-agent whiteboard keys.',
        actions: [tabs],
      }),
      bodyNode
    );
  };

  replace(root, viewHeader({ eyebrow: '05 / MEMORY & WHITEBOARD', title: 'Memory & Shared State' }), loadingState('Loading memory…'));
  try {
    await loadFacts();
  } catch (err) {
    toast(`Memory load warning: ${err.message}`, 'warn');
  }
  render();
  return { unmount() {} };
}
