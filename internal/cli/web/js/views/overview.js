// 01 / Overview — KPIs, active threads, Sentinel alerts, 24h cost sparkline, retrospectives, quick jumps.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, renderSparkline,
  fmtUSD, fmtRelativeTime, shortID, copyText,
} from '../ui.js';

function buildCmdChip(cmd, label = cmd) {
  return el('div', { class: 'launchpad-cmd' }, [
    el('code', { class: 'launchpad-cmd-text mono', text: cmd }),
    el('button', {
      type: 'button',
      class: 'btn btn-sm btn-ghost launchpad-cmd-copy',
      title: `Copy: ${cmd}`,
      'aria-label': `Copy command ${label}`,
      text: 'Copy',
      onClick: () => copyText(cmd, `Copied: ${cmd}`),
    }),
  ]);
}

function buildLaunchpad({ ctx, providers, availProviders }) {
  const readyNames = providers.filter((p) => p && p.available).map((p) => p.name);
  const statusPill = availProviders > 0
    ? badge(`${availProviders} ready: ${readyNames.slice(0, 3).join(', ')}`, 'ok')
    : badge('no provider yet', 'warn');

  const step1 = el('div', { class: 'launchpad-step' }, [
    el('div', { class: 'launchpad-step-top' }, [
      el('span', { class: 'launchpad-step-num mono', text: '01' }),
      statusPill,
    ]),
    el('h3', { class: 'launchpad-step-title', text: 'Connect or try demo' }),
    el('p', {
      class: 'launchpad-step-desc',
      text: availProviders > 0
        ? 'Local provider detected. Preview a seeded offline trace anytime or add more CLIs.'
        : 'Try the full 10-view cockpit offline with zero API keys, or connect a local CLI.',
    }),
    el('div', { class: 'launchpad-cmds' }, [
      buildCmdChip('uta demo'),
      buildCmdChip('uta serve --web --demo'),
    ]),
    el('div', { class: 'launchpad-step-actions' }, [
      el('a', {
        href: '#/providers',
        class: 'btn btn-sm',
        'data-action': 'nav',
        'data-route': 'providers',
        text: 'Configure Providers →',
      }),
    ]),
  ]);

  const step2 = el('div', { class: 'launchpad-step is-primary' }, [
    el('div', { class: 'launchpad-step-top' }, [
      el('span', { class: 'launchpad-step-num mono', text: '02' }),
      badge('run', 'accent'),
    ]),
    el('h3', { class: 'launchpad-step-title', text: 'Launch your first run' }),
    el('p', {
      class: 'launchpad-step-desc',
      text: 'Kick off an orchestrated goal run with live cancellation, or validate a .steer mission spec offline.',
    }),
    el('div', { class: 'launchpad-cmds' }, [
      buildCmdChip('uta run -g "summarize this repo"', 'uta run'),
    ]),
    el('div', { class: 'launchpad-step-actions' }, [
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-primary',
        'data-action': 'open-new-run',
        text: '+ Launch First Run',
      }),
      el('button', {
        type: 'button',
        class: 'btn btn-sm',
        text: 'Check .steer',
        onClick: () => ctx.openNewRun?.('steer'),
      }),
    ]),
  ]);

  const step3 = el('div', { class: 'launchpad-step' }, [
    el('div', { class: 'launchpad-step-top' }, [
      el('span', { class: 'launchpad-step-num mono', text: '03' }),
      badge('mcp · a2a · acp', 'info'),
    ]),
    el('h3', { class: 'launchpad-step-title', text: 'Explore Protocols & MCP' }),
    el('p', {
      class: 'launchpad-step-desc',
      text: 'Test read-only MCP tools, read redacted uta:// resources, inspect the A2A Agent Card, and copy ACP configs.',
    }),
    el('div', { class: 'launchpad-step-actions launchpad-step-actions-bottom' }, [
      el('a', {
        href: '#/protocols',
        class: 'btn btn-sm',
        'data-action': 'nav',
        'data-route': 'protocols',
        text: 'Explore Protocols →',
      }),
      el('a', {
        href: '#/worktrees',
        class: 'btn btn-sm btn-ghost',
        'data-action': 'nav',
        'data-route': 'worktrees',
        text: 'Worktrees & PRs',
      }),
    ]),
  ]);

  const trustStrip = el('div', { class: 'launchpad-trust' }, [
    el('div', { class: 'launchpad-trust-item' }, [
      el('span', { class: 'launchpad-trust-dot is-mint', 'aria-hidden': 'true' }),
      el('span', { class: 'launchpad-trust-label mono', text: 'verifyguard' }),
      el('span', { class: 'launchpad-trust-desc', text: 'Reverts skipped tests & unverified edits' }),
    ]),
    el('div', { class: 'launchpad-trust-item' }, [
      el('span', { class: 'launchpad-trust-dot is-info', 'aria-hidden': 'true' }),
      el('span', { class: 'launchpad-trust-label mono', text: 'OS sandbox' }),
      el('span', { class: 'launchpad-trust-desc', text: 'Isolated commands & git worktrees' }),
    ]),
    el('div', { class: 'launchpad-trust-item' }, [
      el('span', { class: 'launchpad-trust-dot is-accent', 'aria-hidden': 'true' }),
      el('span', { class: 'launchpad-trust-label mono', text: 'crypto ledger' }),
      el('span', { class: 'launchpad-trust-desc', text: 'SHA-256 hash chain & Ed25519 signatures' }),
    ]),
  ]);

  return el('section', { class: 'launchpad', 'aria-label': 'First-Run Launchpad' }, [
    el('div', { class: 'launchpad-head' }, [
      el('div', { class: 'launchpad-head-copy' }, [
        el('div', { class: 'eyebrow mono', text: 'FIRST-RUN LAUNCHPAD' }),
        el('h2', { class: 'launchpad-title', text: 'Orchestrate, verify, and audit agents locally' }),
        el('p', {
          class: 'launchpad-sub',
          text: 'No sessions recorded yet in this scope. Start with the zero-key demo, launch a goal run, or inspect the live MCP/A2A surface.',
        }),
      ]),
      el('div', { class: 'launchpad-head-actions' }, [
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          'data-action': 'open-new-run',
          text: '+ New Run',
        }),
        el('a', {
          href: '#/protocols',
          class: 'btn',
          'data-action': 'nav',
          'data-route': 'protocols',
          text: 'Protocols & MCP',
        }),
      ]),
    ]),
    el('div', { class: 'launchpad-steps' }, [step1, step2, step3]),
    trustStrip,
  ]);
}

function computeSessionsTotal(dash, sessions, stateTotal) {
  if (typeof stateTotal === 'number') return stateTotal;
  if (typeof dash?.summary?.sessions_total === 'number') return dash.summary.sessions_total;
  if (dash?.sessions && typeof dash.sessions === 'object' && !Array.isArray(dash.sessions)) {
    let total = 0;
    for (const ms of Object.values(dash.sessions)) {
      if (ms && typeof ms === 'object') {
        total += Number(ms.total_sessions ?? ms.TotalSessions ?? 0) || 0;
      }
    }
    if (total > 0) return total;
  }
  return Array.isArray(sessions) ? sessions.length : 0;
}

export async function mount(root, ctx) {
  const render = () => {
    const dash = ctx.state.dash || {};
    const sessions = ctx.state.sessions || [];
    const providers = ctx.state.providers || [];
    const pending = ctx.state.hitlPending || [];
    const alerts = Array.isArray(dash.alerts) ? dash.alerts : [];
    const threads = Array.isArray(dash.threads) ? dash.threads : [];
    const costBuckets = Array.isArray(dash.cost_24h) ? dash.cost_24h : [];
    const retros = Array.isArray(dash.retrospectives) ? dash.retrospectives : [];
    const ideas = Array.isArray(dash.ideas) ? dash.ideas : [];

    const totalSessions = computeSessionsTotal(dash, sessions, ctx.state.sessionsTotal);
    const availProviders = providers.filter((p) => p.available).length;
    const alertCount = typeof dash?.summary?.alerts_24h === 'number' ? dash.summary.alerts_24h : alerts.length;
    const ideasTotal = typeof dash?.summary?.ideas_total === 'number' ? dash.summary.ideas_total : ideas.length;
    const brokenLedgers = sessions.filter((s) => String(s.ledger_status || '').toLowerCase() === 'broken').length;

    const sparkValues = costBuckets.map((b) => Number(b.usd_cents ?? b.USDCents ?? b.total_usd_cents ?? b.cents ?? 0) || 0);
    const total24hCents = sparkValues.reduce((a, b) => a + b, 0);

    // Real dynamic subtexts — never hardcode "Zero policy violations"
    const alertSub = alertCount === 0
      ? 'No Sentinel alerts in last 24h'
      : `${alertCount} alert${alertCount === 1 ? '' : 's'} flagged in last 24h`;
    const sessionSub = brokenLedgers > 0
      ? `${brokenLedgers} broken ledger chain${brokenLedgers === 1 ? '' : 's'} detected`
      : pending.length > 0
        ? `${pending.length} awaiting HITL approval`
        : `${sessions.length} recent loaded`;

    const kpis = el('div', { class: 'kpi-grid' }, [
      el('div', { class: `kpi-card${brokenLedgers > 0 ? ' is-hot' : ''}` }, [
        el('div', { class: 'kpi-label', text: 'Sessions Total' }),
        el('div', { class: 'kpi-value', text: String(totalSessions) }),
        el('div', { class: `kpi-sub${brokenLedgers > 0 ? ' is-hot' : ''}`, text: sessionSub }),
      ]),
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: 'Providers Ready' }),
        el('div', { class: 'kpi-value', text: `${availProviders}/${providers.length}` }),
        el('div', {
          class: `kpi-sub${availProviders > 0 ? ' is-ok' : ' is-warn'}`,
          text: availProviders > 0 ? 'Worker CLIs detected locally' : 'No local providers detected',
        }),
      ]),
      el('div', { class: `kpi-card${alertCount > 0 ? ' is-warn' : ''}` }, [
        el('div', { class: 'kpi-label', text: 'Sentinel Alerts (24h)' }),
        el('div', { class: 'kpi-value', text: String(alertCount) }),
        el('div', { class: `kpi-sub${alertCount > 0 ? ' is-warn' : ' is-ok'}`, text: alertSub }),
      ]),
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: 'Spend (24h)' }),
        el('div', { class: 'kpi-value', text: costBuckets.length ? fmtUSD(total24hCents) : '—' }),
        el('div', { class: 'kpi-sub', text: `${ideasTotal} idea${ideasTotal === 1 ? '' : 's'} in backlog` }),
      ]),
    ]);

    // Cost sparkline panel
    const costPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: '24h Cost Trajectory' }),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          text: 'Open Cost →',
          onClick: () => ctx.navigate('cost'),
        }),
      ]),
      el('div', { class: 'panel-body' }, [
        costBuckets.length
          ? renderSparkline(sparkValues, { width: 480, height: 84 })
          : el('div', { class: 'muted text-sm', text: 'No cost buckets recorded in the last 24 hours.' }),
        costBuckets.length
          ? el('div', { class: 'flex justify-between mt-2 mono text-xs muted' }, [
            el('span', { text: `${costBuckets.length} bucket${costBuckets.length === 1 ? '' : 's'}` }),
            el('span', { text: `Total ${fmtUSD(total24hCents)}` }),
          ])
          : null,
      ]),
    ]);

    // Active threads panel
    const threadsPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Active Threads' }),
        badge(`${threads.length} total`, 'default'),
      ]),
      el('div', { class: 'panel-body flush' }, [
        threads.length
          ? el('div', { class: 'row-list' }, threads.slice(0, 8).map((t) =>
            el('div', { class: 'row-item' }, [
              el('div', { class: 'row-item-main' }, [
                el('div', { class: 'row-item-title', text: t.name || shortID(t.id) }),
                el('div', { class: 'row-item-meta', text: `${t.mode || 'default'} · ${fmtRelativeTime(t.last_used_at)}` }),
              ]),
              el('div', { class: 'flex items-center gap-2' }, [
                t.active ? badge('active', 'accent') : null,
                t.active_session_id
                  ? el('button', {
                    type: 'button',
                    class: 'btn btn-sm',
                    text: shortID(t.active_session_id, 6),
                    onClick: () => ctx.navigate(`sessions/${t.active_session_id}`),
                  })
                  : null,
              ]),
            ])
          ))
          : el('div', { class: 'panel-body muted text-sm', text: 'No named threads yet. Runs will appear here automatically.' }),
      ]),
    ]);

    // Sentinel alerts panel
    const alertsPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Sentinel Alerts (24h)' }),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          text: 'Inspect Ledger →',
          onClick: () => ctx.navigate('ledger'),
        }),
      ]),
      el('div', { class: 'panel-body flush' }, [
        alerts.length
          ? el('div', { class: 'row-list' }, alerts.slice(0, 6).map((a) => {
            const sevRaw = a.severity ?? a.Severity ?? a.level ?? a.Level ?? 'warn';
            const sev = String(sevRaw).toLowerCase();
            const msg = a.reason ?? a.Reason ?? a.summary ?? a.Summary ?? a.message ?? a.Message ?? a.rule ?? a.Rule ?? 'Policy alert';
            const sid = a.session_id ?? a.SessionID ?? '';
            const rule = a.rule ?? a.Rule ?? '';
            const action = a.action ?? a.Action ?? a.tool ?? a.Tool ?? '';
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
          : el('div', { class: 'panel-body muted text-sm', text: 'No Sentinel alerts triggered in the last 24 hours.' }),
      ]),
    ]);

    // Recent retrospectives panel
    const retrosPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Recent Retrospectives' }),
        badge(`${retros.length}`, 'default'),
      ]),
      el('div', { class: 'panel-body flush' }, [
        retros.length
          ? el('div', { class: 'row-list' }, retros.slice(0, 6).map((r) =>
            el('div', { class: 'row-item' }, [
              el('div', { class: 'row-item-main' }, [
                el('div', { class: 'row-item-title', text: r.name || r.path || r.title || 'retrospective' }),
                el('div', {
                  class: 'row-item-meta',
                  text: [r.mode || '', r.mod_time || r.date ? fmtRelativeTime(r.mod_time || r.date) : ''].filter(Boolean).join(' · ') || 'stored retrospective',
                }),
              ]),
              badge('retro', 'accent'),
            ])
          ))
          : el('div', { class: 'panel-body muted text-sm', text: 'No retrospective notes found yet.' }),
      ]),
    ]);

    // Recent sessions table
    const recentSessionsPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Recent Sessions' }),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-ghost',
          text: 'All Sessions →',
          onClick: () => ctx.navigate('sessions'),
        }),
      ]),
      el('div', { class: 'panel-body flush' }, [
        sessions.length
          ? el('div', { class: 'table-wrap' }, [
            el('table', { class: 'table' }, [
              el('thead', null, [
                el('tr', null, [
                  el('th', { text: 'Session' }),
                  el('th', { text: 'Goal' }),
                  el('th', { text: 'Worker' }),
                  el('th', { text: 'Status' }),
                  el('th', { text: 'Ledger' }),
                  el('th', { text: 'Started' }),
                ]),
              ]),
              el('tbody', null, sessions.slice(0, 8).map((s) =>
                el('tr', {
                  class: 'is-clickable',
                  onClick: () => ctx.navigate(`sessions/${s.id}`),
                }, [
                  el('td', { class: 'mono text-accent', text: shortID(s.id) }),
                  el('td', { class: 'cell-primary truncate', text: s.goal || '(no goal)' }),
                  el('td', { class: 'mono text-xs', text: s.worker || '—' }),
                  el('td', null, [badge(s.status)]),
                  el('td', null, [badge(s.ledger_status || 'unchained')]),
                  el('td', { class: 'mono text-xs muted', text: fmtRelativeTime(s.created_at) }),
                ])
              )),
            ]),
          ])
          : el('div', { class: 'panel-body' }, [
            emptyState('No sessions recorded yet', 'Start a run with `uta run` or `uta mission` to populate live telemetry here.'),
          ]),
      ]),
    ]);

    // Quick jumps
    const jumps = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Quick Jump' }),
        el('span', { class: 'mono text-xs muted', text: 'Press ⌘K anywhere' }),
      ]),
      el('div', { class: 'panel-body' }, [
        el('div', { class: 'quick-links' }, [
          ['sessions', 'Sessions & DAG', 'Topology, waterfall, replay & fork'],
          ['approvals', 'Approvals (HITL)', `${pending.length} pending human gate${pending.length === 1 ? '' : 's'}`],
          ['cost', 'Cost & Budget', 'Mode & provider spend caps'],
          ['memory', 'Memory & Whiteboard', 'Bi-temporal facts & live keys'],
          ['ledger', 'Ledger & Sentinel', 'Hash chains, Ed25519 & alerts'],
          ['modes', 'Modes & Ideas', 'Dynamic trait panes & backlog'],
          ['providers', 'Providers & Skills', 'CLIs, Nebius 90/10 & rules'],
          ['protocols', 'Protocols', 'MCP inspector & A2A agent card'],
          ['worktrees', 'Worktrees & PRs', 'Isolated diffs & review threads'],
        ].map(([route, title, sub]) =>
          el('a', {
            href: `#/${route}`,
            class: 'quick-link',
            'data-action': 'nav',
            'data-route': route,
          }, [
            el('span', { class: 'quick-link-title', text: title }),
            el('span', { class: 'quick-link-sub', text: sub }),
          ])
        )),
      ]),
    ]);

    const headerActions = [
      el('button', {
        type: 'button',
        class: 'btn',
        text: 'Refresh',
        onClick: async () => {
          await ctx.refreshBase();
          render();
        },
      }),
    ];
    if (sessions.length > 0) {
      headerActions.unshift(el('button', {
        type: 'button',
        class: 'btn btn-primary',
        'data-action': 'open-new-run',
        text: '+ New Run',
      }));
    }

    if (sessions.length === 0) {
      const hasSecondaryTelemetry = costBuckets.length > 0 || threads.length > 0 || alerts.length > 0 || retros.length > 0;
      replace(root,
        viewHeader({
          eyebrow: '01 / OVERVIEW',
          title: 'Control Plane',
          subtitle: 'Real-time operational snapshot across sessions, HITL gates, spend, and audit integrity.',
          actions: headerActions,
        }),
        buildLaunchpad({ ctx, providers, availProviders }),
        hasSecondaryTelemetry ? el('div', { class: 'grid-2' }, [costPanel, threadsPanel]) : null,
        hasSecondaryTelemetry ? el('div', { class: 'grid-2' }, [alertsPanel, retrosPanel]) : null,
        jumps
      );
      return;
    }

    replace(root,
      viewHeader({
        eyebrow: '01 / OVERVIEW',
        title: 'Control Plane',
        subtitle: 'Real-time operational snapshot across sessions, HITL gates, spend, and audit integrity.',
        actions: headerActions,
      }),
      kpis,
      el('div', { class: 'grid-2' }, [costPanel, threadsPanel]),
      el('div', { class: 'grid-2' }, [alertsPanel, retrosPanel]),
      recentSessionsPanel,
      jumps
    );
  };

  render();

  return {
    onEvent(eventName) {
      if (eventName === 'snapshot' || eventName === 'sessions_updated' || eventName === 'hitl_updated') {
        render();
      }
    },
    unmount() {},
  };
}
