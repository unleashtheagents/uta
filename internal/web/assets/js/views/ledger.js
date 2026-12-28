// 06 / Ledger & Sentinel — verification table (broken/warning first), expandable problems[], Ed25519 signature, Sentinel alerts.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  shortID, fmtRelativeTime, safeJSON, toast,
} from '../ui.js';

function sortWeight(status) {
  const s = String(status || '').toLowerCase();
  if (s === 'broken' || s === 'failed' || s === 'error') return 0;
  if (s === 'warning' || s === 'warn' || s === 'unchained' || s === 'partial') return 1;
  return 2;
}

export async function mount(root, ctx) {
  let reports = new Map();
  let expandedId = '';
  let loadingReports = new Set();

  const loadReport = async (sessionId) => {
    if (loadingReports.has(sessionId)) return;
    loadingReports.add(sessionId);
    try {
      const rep = await api.ledgerVerify(sessionId);
      reports.set(sessionId, rep);
    } catch (err) {
      reports.set(sessionId, { error: err.message, status: 'error', problems: [] });
    } finally {
      loadingReports.delete(sessionId);
    }
    render();
  };

  const render = () => {
    const sessions = [...(ctx.state.sessions || [])].sort((a, b) => {
      const wa = sortWeight(a.ledger_status);
      const wb = sortWeight(b.ledger_status);
      if (wa !== wb) return wa - wb;
      return (b.ledger_problems || 0) - (a.ledger_problems || 0);
    });
    const alerts = Array.isArray(ctx.state.dash?.alerts) ? ctx.state.dash.alerts : [];

    const brokenCount = sessions.filter((s) => sortWeight(s.ledger_status) === 0).length;
    const verifiedCount = sessions.filter((s) => String(s.ledger_status || '').toLowerCase() === 'verified').length;

    const rows = [];
    for (const s of sessions) {
      const isExp = expandedId === s.id;
      rows.push(el('tr', {
        class: `is-clickable${isExp ? ' is-selected' : ''}`,
        onClick: () => {
          if (expandedId === s.id) {
            expandedId = '';
            render();
          } else {
            expandedId = s.id;
            render();
            if (!reports.has(s.id)) loadReport(s.id);
          }
        },
      }, [
        el('td', { class: 'mono text-accent', text: shortID(s.id) }),
        el('td', null, [badge(s.ledger_status || 'unchained')]),
        el('td', { class: 'mono text-xs', text: String(s.ledger_events ?? 0) }),
        el('td', { class: `mono text-xs${(s.ledger_problems || 0) > 0 ? ' text-hot' : ' muted'}`, text: String(s.ledger_problems ?? 0) }),
        el('td', { class: 'mono text-xs', text: s.principal || '—' }),
        el('td', { class: 'mono text-xs muted', text: s.surface || '—' }),
        el('td', { class: 'mono text-xs muted', text: s.ledger_head ? shortID(s.ledger_head, 12) : '—' }),
        el('td', null, [
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost',
            text: isExp ? 'Hide' : 'Verify',
            onClick: (e) => {
              e.stopPropagation();
              if (expandedId === s.id) {
                expandedId = '';
                render();
              } else {
                expandedId = s.id;
                render();
                loadReport(s.id);
              }
            },
          }),
        ]),
      ]));

      if (isExp) {
        const rep = reports.get(s.id);
        let detailContent;
        if (!rep) {
          detailContent = loadingState('Verifying SHA-256 chain & signature…');
        } else if (rep.error) {
          detailContent = el('div', { class: 'text-hot mono text-xs', text: `Verification error: ${rep.error}` });
        } else {
          const probs = Array.isArray(rep.problems) ? rep.problems : [];
          const sigLabel = rep.signature_verified === true
            ? 'Ed25519 verified'
            : rep.signature_verified === false
              ? 'Signature invalid'
              : 'Unsigned / no key';
          const sigTone = rep.signature_verified === true ? 'ok' : rep.signature_verified === false ? 'hot' : 'default';

          detailContent = el('div', null, [
            el('div', { class: 'flex items-center gap-2 wrap mb-3' }, [
              badge(rep.status || 'unknown'),
              badge(sigLabel, sigTone),
              rep.key_id ? badge(`key: ${rep.key_id}`, 'accent') : null,
              rep.head ? el('span', { class: 'mono text-xs muted', text: `head: ${rep.head}` }) : null,
              el('button', {
                type: 'button',
                class: 'btn btn-sm',
                text: 'Open Session →',
                onClick: () => ctx.navigate(`sessions/${s.id}`),
              }),
            ]),
            probs.length
              ? el('div', { class: 'mb-2' }, [
                el('div', { class: 'mono text-xs text-hot mb-2', text: `PROBLEMS (${probs.length})` }),
                el('div', { class: 'row-list' }, probs.map((p) =>
                  el('div', { class: 'row-item' }, [
                    el('div', { class: 'row-item-main' }, [
                      el('div', { class: 'row-item-title mono text-hot', text: `${p.code || 'problem'}${p.seq !== undefined ? ` @ seq ${p.seq}` : ''}` }),
                      el('div', { class: 'row-item-meta', text: p.detail || p.message || safeJSON(p) }),
                    ]),
                  ])
                )),
              ])
              : el('div', { class: 'text-mint mono text-xs', text: 'Zero integrity problems reported for this session.' }),
          ]);
        }
        rows.push(el('tr', null, [
          el('td', { colspan: 8 }, [
            el('div', { class: 'panel-body' }, [detailContent]),
          ]),
        ]));
      }
    }

    const ledgerPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Hash-Chain Verification Table' }),
        el('div', { class: 'flex gap-2' }, [
          badge(`${brokenCount} broken`, brokenCount ? 'hot' : 'ok'),
          badge(`${verifiedCount} verified`, 'ok'),
        ]),
      ]),
      el('div', { class: 'panel-body flush' }, [
        sessions.length
          ? el('div', { class: 'table-wrap' }, [
            el('table', { class: 'table' }, [
              el('thead', null, [
                el('tr', null, [
                  el('th', { text: 'Session' }),
                  el('th', { text: 'Status' }),
                  el('th', { text: 'Events' }),
                  el('th', { text: 'Problems' }),
                  el('th', { text: 'Principal' }),
                  el('th', { text: 'Surface' }),
                  el('th', { text: 'Head Hash' }),
                  el('th', { text: '' }),
                ]),
              ]),
              el('tbody', null, rows),
            ]),
          ])
          : el('div', { class: 'panel-body' }, [
            emptyState('No sessions to verify', 'Run an agent session to build a cryptographic audit chain.'),
          ]),
      ]),
    ]);

    const alertsPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Sentinel Alerts (24h)' }),
        badge(`${alerts.length}`, alerts.length ? 'warn' : 'ok'),
      ]),
      el('div', { class: 'panel-body flush' }, [
        alerts.length
          ? el('div', { class: 'row-list' }, alerts.map((a) => {
            const sevRaw = a.severity ?? a.Severity ?? a.level ?? a.Level ?? 'warn';
            const sev = String(sevRaw).toLowerCase();
            const msg = a.reason ?? a.Reason ?? a.summary ?? a.Summary ?? a.message ?? a.Message ?? a.rule ?? a.Rule ?? 'Sentinel alert';
            const sid = a.session_id ?? a.SessionID ?? '';
            const rule = a.rule ?? a.Rule ?? '';
            const action = a.tool ?? a.Tool ?? a.action ?? a.Action ?? '';
            const mode = a.mode_name ?? a.ModeName ?? '';
            const ts = a.ts ?? a.Ts ?? a.created_at ?? a.CreatedAt;
            return el('div', { class: 'row-item' }, [
              el('div', { class: 'row-item-main' }, [
                el('div', { class: 'row-item-title', text: msg }),
                el('div', {
                  class: 'row-item-meta',
                  text: [sid ? `session ${shortID(sid)}` : '', rule && rule !== msg ? rule : '', mode ? `mode:${mode}` : '', action, fmtRelativeTime(ts)].filter(Boolean).join(' · '),
                }),
              ]),
              badge(sevRaw, sev === 'high' || sev === 'critical' ? 'hot' : 'warn'),
            ]);
          }))
          : el('div', { class: 'panel-body muted text-sm', text: 'No Sentinel alerts in the last 24 hours.' }),
      ]),
    ]);

    replace(root,
      viewHeader({
        eyebrow: '06 / LEDGER & SENTINEL',
        title: 'Cryptographic Audit Integrity',
        subtitle: 'Broken and warning chains sort first. Click any row to run full SHA-256 + Ed25519 verification.',
        actions: [
          el('button', {
            type: 'button',
            class: 'btn',
            text: 'Re-check All',
            onClick: async () => {
              reports.clear();
              await ctx.refreshBase();
              toast('Refreshed session ledger statuses', 'ok', 2000);
              render();
            },
          }),
        ],
      }),
      ledgerPanel,
      alertsPanel
    );
  };

  render();
  return {
    onEvent(eventName) {
      if (eventName === 'sessions_updated' || eventName === 'snapshot') render();
    },
    unmount() {},
  };
}
