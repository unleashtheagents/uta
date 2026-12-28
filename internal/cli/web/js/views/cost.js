// 04 / Cost & Budget — window selector (24h/7d/30d), stacked SVG bars by mode/provider, top sessions, budget progress bars.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  renderStackedBar, renderMeter, fmtUSD, fmtTokens, shortID,
} from '../ui.js';

function normalizeBuckets(raw) {
  if (!raw) return [];
  if (Array.isArray(raw)) {
    return raw.map((it) => ({
      label: it.mode || it.provider || it.key || it.name || 'unknown',
      cents: Number(it.usd_cents ?? it.total_usd_cents ?? it.cents ?? 0) || 0,
      tokens: (Number(it.tokens_in || 0) || 0) + (Number(it.tokens_out || 0) || 0),
    }));
  }
  if (typeof raw === 'object') {
    return Object.entries(raw).map(([k, v]) => {
      if (typeof v === 'number') return { label: k, cents: v, tokens: 0 };
      return {
        label: k,
        cents: Number(v?.usd_cents ?? v?.total_usd_cents ?? v?.cents ?? 0) || 0,
        tokens: (Number(v?.tokens_in || 0) || 0) + (Number(v?.tokens_out || 0) || 0),
      };
    });
  }
  return [];
}

function normalizeBudgets(budget, byProvCents = new Map(), win = '24h') {
  if (!budget || typeof budget !== 'object') return [];
  if (Array.isArray(budget)) return budget;
  const rows = [];
  if (Array.isArray(budget.providers)) {
    for (const p of budget.providers) {
      if (!p || typeof p !== 'object') continue;
      const name = p.provider || p.name || 'provider';
      const dailyLimitCents = Number(p.daily_usd || 0) * 100;
      const monthlyLimitCents = Number(p.monthly_usd || 0) * 100;
      const dailyTokensLimit = Number(p.daily_tokens || 0);
      const dayUsdCents = Math.max(
        Number(p.day_usd_cents || 0),
        win === '24h' ? (Number(byProvCents.get(name) || 0) || 0) : 0
      );
      const monthUsdCents = Number(p.month_usd_cents || 0);
      if (dailyLimitCents > 0) {
        rows.push({
          provider: name,
          label: `${name} · daily USD`,
          used: dayUsdCents,
          limit: dailyLimitCents,
          unit: 'usd',
          dailyRunRateCents: dayUsdCents,
          projected30dCents: 0,
        });
      }
      if (monthlyLimitCents > 0) {
        const projected30dCents = dayUsdCents * 30;
        const remainingCents = Math.max(0, monthlyLimitCents - monthUsdCents);
        const daysToExhaust = dayUsdCents > 0 ? remainingCents / dayUsdCents : Infinity;
        rows.push({
          provider: name,
          label: `${name} · monthly USD`,
          used: monthUsdCents,
          limit: monthlyLimitCents,
          unit: 'usd',
          dailyRunRateCents: dayUsdCents,
          projected30dCents,
          daysToExhaust,
        });
      }
      if (dailyTokensLimit > 0) {
        rows.push({
          provider: name,
          label: `${name} · daily tokens`,
          used: Number(p.day_tokens || 0),
          limit: dailyTokensLimit,
          unit: 'tokens',
          dailyRunRateCents: 0,
          projected30dCents: 0,
        });
      }
    }
  }
  if (!rows.length) {
    for (const [k, v] of Object.entries(budget)) {
      if (v && typeof v === 'object' && ('limit_cents' in v || 'cap_cents' in v || 'limit' in v)) {
        const used = Number(v.used_cents ?? v.spent_cents ?? v.used ?? 0) || 0;
        const limit = Number(v.limit_cents ?? v.cap_cents ?? v.limit ?? 0) || 0;
        rows.push({ label: v.label || k, used, limit, unit: 'usd' });
      }
    }
  }
  if (!rows.length && ('daily_cap_cents' in budget || 'monthly_cap_cents' in budget)) {
    if (budget.daily_cap_cents) rows.push({ label: 'Daily cap', used: Number(budget.daily_spent_cents || 0), limit: Number(budget.daily_cap_cents), unit: 'usd' });
    if (budget.monthly_cap_cents) rows.push({ label: 'Monthly cap', used: Number(budget.monthly_spent_cents || 0), limit: Number(budget.monthly_cap_cents), unit: 'usd' });
  }
  return rows;
}

function evaluateBudgetAlerts(budgets) {
  const alerts = [];
  for (const b of budgets) {
    if (!b.limit || b.limit <= 0) continue;
    const rawPct = (b.used / b.limit) * 100;
    const projExceeds = b.projected30dCents > 0 && b.projected30dCents > b.limit;
    if (rawPct >= 90) {
      alerts.push({
        level: 'hot',
        label: b.label,
        text: `${b.label} at ${rawPct.toFixed(0)}%${projExceeds ? ` (24h→30d proj: ${fmtUSD(b.projected30dCents)})` : ''}`,
      });
    } else if (projExceeds) {
      const days = Number.isFinite(b.daysToExhaust) ? Math.max(0, Math.ceil(b.daysToExhaust)) : null;
      const level = (days !== null && days <= 7) ? 'hot' : 'warn';
      const exhaustNote = days === 0 ? 'cap exhausted' : days !== null ? `~${days}d to cap` : 'over cap';
      alerts.push({
        level,
        label: b.label,
        text: `${b.label} projected ${fmtUSD(b.projected30dCents)}/30d vs ${fmtUSD(b.limit)} cap (${exhaustNote})`,
      });
    } else if (rawPct >= 70) {
      alerts.push({
        level: 'warn',
        label: b.label,
        text: `${b.label} at ${rawPct.toFixed(0)}% utilization`,
      });
    }
  }
  return alerts;
}

export async function mount(root, ctx) {
  let win = '24h';
  let data = null;

  const load = async () => {
    replace(root,
      viewHeader({ eyebrow: '04 / COST & BUDGET', title: 'Spend & Token Attribution', subtitle: 'Loading usage rollups…' }),
      loadingState('Fetching /api/cost…')
    );
    try {
      data = await api.cost({ window: win });
      render();
    } catch (err) {
      replace(root,
        viewHeader({ eyebrow: '04 / COST & BUDGET', title: 'Spend & Token Attribution' }),
        emptyState('Could not load cost data', err.message)
      );
    }
  };

  const render = () => {
    const d = data || {};
    const byMode = normalizeBuckets(d.by_mode);
    const byProv = normalizeBuckets(d.by_provider);
    const byProvCents = new Map(byProv.map((b) => [b.label, b.cents]));
    const topSessions = Array.isArray(d.top_sessions) ? d.top_sessions : [];
    const budgets = normalizeBudgets(d.budget, byProvCents, win);
    const alerts = evaluateBudgetAlerts(budgets);
    const hasHot = alerts.some((a) => a.level === 'hot');

    const alertBanner = alerts.length
      ? el('div', { class: `diag-banner ${hasHot ? 'is-err' : 'is-warn'} mb-3`, role: 'alert' }, [
        badge(hasHot ? 'BUDGET ALERT' : 'BUDGET WARN', hasHot ? 'hot' : 'warn'),
        el('div', { class: 'flex flex-col gap-1' }, [
          el('span', {
            class: 'text-sm cell-primary',
            text: `${alerts.length} cap${alerts.length === 1 ? '' : 's'} near exhaustion or projected to exceed monthly limit`,
          }),
          el('span', {
            class: 'mono text-xs muted',
            text: alerts.map((a) => a.text).join('  ·  '),
          }),
        ]),
      ])
      : null;

    const totalSub = win === '24h' && Number(d.total_usd_cents || 0) > 0
      ? `~${fmtUSD(Number(d.total_usd_cents) * 30)}/30d at current 24h pace`
      : 'Recorded across all sessions';

    const winTabs = el('div', { class: 'tabs' }, ['24h', '7d', '30d'].map((w) =>
      el('button', {
        type: 'button',
        class: `tab-btn${win === w ? ' is-active' : ''}`,
        text: w,
        onClick: () => {
          if (win === w) return;
          win = w;
          load();
        },
      })
    ));

    const kpis = el('div', { class: 'kpi-grid' }, [
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: `Total Spend (${win})` }),
        el('div', { class: 'kpi-value', text: fmtUSD(d.total_usd_cents) }),
        el('div', { class: 'kpi-sub', text: totalSub }),
      ]),
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: 'Tokens In' }),
        el('div', { class: 'kpi-value', text: fmtTokens(d.total_tokens_in) }),
        el('div', { class: 'kpi-sub', text: 'Prompt / context tokens' }),
      ]),
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: 'Tokens Out' }),
        el('div', { class: 'kpi-value', text: fmtTokens(d.total_tokens_out) }),
        el('div', { class: 'kpi-sub', text: 'Completion tokens' }),
      ]),
      el('div', { class: 'kpi-card' }, [
        el('div', { class: 'kpi-label', text: 'Modes Active' }),
        el('div', { class: 'kpi-value', text: String(byMode.length) }),
        el('div', { class: 'kpi-sub', text: `${byProv.length} provider(s) billed` }),
      ]),
    ]);

    const modePanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Spend by Mode' }),
        badge(win, 'accent'),
      ]),
      el('div', { class: 'panel-body' }, [
        renderStackedBar(byMode.map((b) => ({ label: b.label, value: b.cents || b.tokens, display: fmtUSD(b.cents) }))),
      ]),
    ]);

    const provPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Spend by Provider' }),
        badge(win, 'accent'),
      ]),
      el('div', { class: 'panel-body' }, [
        renderStackedBar(byProv.map((b) => ({ label: b.label, value: b.cents || b.tokens, display: fmtUSD(b.cents) }))),
      ]),
    ]);

    const budgetPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Budget Caps' }),
      ]),
      el('div', { class: 'panel-body' }, [
        budgets.length
          ? el('div', null, budgets.map((b) => {
            const rawPct = b.limit > 0 ? (b.used / b.limit) * 100 : 0;
            const barPct = Math.min(100, rawPct);
            const projExceeds = b.projected30dCents > 0 && b.projected30dCents > b.limit;
            const tone = rawPct >= 90 ? 'hot' : (rawPct >= 70 || projExceeds) ? 'warn' : 'ok';
            const usedStr = b.unit === 'tokens' ? `${fmtTokens(b.used)} tok` : fmtUSD(b.used);
            const limitStr = b.unit === 'tokens' ? `${fmtTokens(b.limit)} tok` : fmtUSD(b.limit);
            let projText = '';
            if (b.projected30dCents > 0) {
              const daysNote = projExceeds && Number.isFinite(b.daysToExhaust)
                ? (b.daysToExhaust <= 0 ? ' · cap exhausted' : ` · ~${Math.ceil(b.daysToExhaust)}d to cap`)
                : '';
              projText = `24h run-rate: ${fmtUSD(b.dailyRunRateCents)}/d → ${fmtUSD(b.projected30dCents)}/30d projected${daysNote}`;
            }
            return el('div', { class: 'budget-row' }, [
              el('div', { class: 'budget-head' }, [
                el('span', { class: 'cell-primary', text: b.label }),
                el('span', {
                  class: `mono text-xs ${tone === 'hot' ? 'text-hot' : tone === 'warn' ? 'text-warn' : 'muted'}`,
                  text: `${usedStr} / ${limitStr} (${rawPct.toFixed(0)}%)`,
                }),
              ]),
              renderMeter(barPct, tone),
              projText
                ? el('div', {
                  class: `mono text-xs mt-1 ${projExceeds ? 'text-warn' : 'muted'}`,
                  text: projText,
                })
                : null,
            ]);
          }))
          : el('div', { class: 'muted text-sm', text: 'No local USD budget caps configured. Set caps in uta config to track live burn headroom.' }),
      ]),
    ]);

    const sessionsPanel = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Top Sessions' }),
        badge(`${topSessions.length}`, 'default'),
      ]),
      el('div', { class: 'panel-body flush' }, [
        topSessions.length
          ? el('div', { class: 'table-wrap' }, [
            el('table', { class: 'table' }, [
              el('thead', null, [
                el('tr', null, [
                  el('th', { text: 'Session' }),
                  el('th', { text: 'Mode' }),
                  el('th', { text: 'Worker' }),
                  el('th', { text: 'Tokens' }),
                  el('th', { text: 'Cost' }),
                ]),
              ]),
              el('tbody', null, topSessions.map((s) => {
                const sid = s.session_id || s.id || '';
                return el('tr', {
                  class: sid ? 'is-clickable' : '',
                  onClick: sid ? () => ctx.navigate(`sessions/${sid}`) : null,
                }, [
                  el('td', { class: 'mono text-accent', text: shortID(sid) }),
                  el('td', { class: 'mono text-xs', text: s.mode_name || s.mode || '—' }),
                  el('td', { class: 'mono text-xs', text: s.worker || s.provider || '—' }),
                  el('td', { class: 'mono text-xs', text: fmtTokens((Number(s.tokens_in || 0) || 0) + (Number(s.tokens_out || 0) || 0)) }),
                  el('td', { class: 'mono cell-primary', text: fmtUSD(s.usd_cents ?? s.total_usd_cents ?? 0) }),
                ]);
              })),
            ]),
          ])
          : el('div', { class: 'panel-body muted text-sm', text: `No session spend recorded in the ${win} window.` }),
      ]),
    ]);

    replace(root,
      viewHeader({
        eyebrow: '04 / COST & BUDGET',
        title: 'Spend & Token Attribution',
        subtitle: 'Track token consumption, USD spend by mode and provider, and local budget cap headroom.',
        actions: [winTabs],
      }),
      alertBanner,
      kpis,
      el('div', { class: 'grid-2' }, [modePanel, provPanel]),
      budgetPanel,
      sessionsPanel
    );
  };

  await load();
  return { unmount() {} };
}
