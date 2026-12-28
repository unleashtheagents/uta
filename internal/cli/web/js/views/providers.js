// 08 / Providers & Skills — local provider cards, Nebius/Nemotron 90/10 tier map, Rules/Skills catalog.

import { api } from '../api.js';
import { el, replace, viewHeader, badge, emptyState } from '../ui.js';

export async function mount(root, ctx) {
  const [nebius, skills] = await Promise.all([
    api.nebius().catch(() => null),
    api.skills().catch(() => null),
  ]);

  const providers = ctx.state.providers || [];
  const availCount = providers.filter((p) => p.available).length;

  const provSection = el('div', { class: 'mb-3' }, [
    el('div', { class: 'flex items-center justify-between mb-2' }, [
      el('h2', { class: 'panel-title', text: 'Registered Agent Providers' }),
      badge(`${availCount}/${providers.length} available`, availCount ? 'ok' : 'warn'),
    ]),
    providers.length
      ? el('div', { class: 'grid-cards' }, providers.map((p) =>
        el('div', { class: `provider-card${p.available ? ' is-avail' : ''}` }, [
          el('div', { class: 'provider-head' }, [
            el('span', { class: 'provider-name', text: p.name }),
            badge(p.available ? 'available' : 'unavailable', p.available ? 'ok' : 'default'),
          ]),
          p.version ? el('div', { class: 'mono text-xs muted', text: `version: ${p.version}` }) : null,
          p.binary_path ? el('div', { class: 'mono text-xs muted truncate', text: p.binary_path }) : null,
          Array.isArray(p.capabilities) && p.capabilities.length
            ? el('div', { class: 'cap-list' }, p.capabilities.map((c) => badge(c, 'accent')))
            : null,
          p.notes ? el('div', { class: 'text-xs muted', text: p.notes }) : null,
          p.error ? el('div', { class: 'mono text-xs text-hot', text: p.error }) : null,
        ])
      ))
      : emptyState('No providers reported', 'Configure local agent CLIs or API providers to inspect readiness.'),
  ]);

  // Nebius / Nemotron 90/10 tier map
  let nebiusPanel;
  if (nebius && typeof nebius === 'object') {
    const tiers = [
      ['Planner (10%)', nebius.planner_model],
      ['Worker Fan-Out (90%)', nebius.worker_model],
      ['Nano Summarizer', nebius.nano_model],
      ['Sentinel (~300ms)', nebius.sentinel_model],
      ['Vision (VL)', nebius.vision_model],
    ].filter(([, m]) => Boolean(m));

    const models = Array.isArray(nebius.models) ? nebius.models : [];

    nebiusPanel = el('div', { class: 'panel mt-4' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Nebius × Nemotron 90/10 Tier Map' }),
        el('div', { class: 'flex gap-2 wrap' }, [
          badge(nebius.authenticated ? 'auth ready' : 'no NEBIUS_API_KEY', nebius.authenticated ? 'ok' : 'warn'),
          badge(nebius.tavily_ready ? 'tavily ready' : 'tavily off', nebius.tavily_ready ? 'ok' : 'default'),
        ]),
      ]),
      el('div', { class: 'panel-body' }, [
        el('div', { class: 'mono text-xs muted mb-3', text: `endpoint: ${nebius.endpoint || '—'} · active: ${nebius.active_model || '—'}` }),
        tiers.length
          ? el('div', { class: 'tier-grid' }, tiers.map(([role, model]) =>
            el('div', { class: 'tier-card' }, [
              el('div', { class: 'tier-role', text: role }),
              el('div', { class: 'tier-model', text: model }),
            ])
          ))
          : null,
        models.length ? el('div', { class: 'table-wrap mt-4' }, [
          el('table', { class: 'table' }, [
            el('thead', null, [
              el('tr', null, [
                el('th', { text: 'Alias' }),
                el('th', { text: 'Model ID' }),
                el('th', { text: 'Role' }),
              ]),
            ]),
            el('tbody', null, models.map((m) =>
              el('tr', null, [
                el('td', { class: 'mono text-accent', text: m.alias || m.Alias || '—' }),
                el('td', { class: 'mono text-xs', text: m.id || m.model_id || m.ID || '—' }),
                el('td', { class: 'text-xs muted', text: m.role || m.Role || m.description || '—' }),
              ])
            )),
          ]),
        ]) : null,
      ]),
    ]);
  } else {
    nebiusPanel = el('div', { class: 'panel mt-4' }, [
      el('div', { class: 'panel-head' }, [el('h2', { class: 'panel-title', text: 'Nebius × Nemotron Routing' })]),
      el('div', { class: 'panel-body muted text-sm', text: 'Status unavailable from /api/nebius.' }),
    ]);
  }

  // Rules & Skills catalog
  const items = Array.isArray(skills?.items) ? skills.items : [];
  const skillsPanel = el('div', { class: 'panel mt-4' }, [
    el('div', { class: 'panel-head' }, [
      el('h2', { class: 'panel-title', text: 'Rules, Skills, Subagents & Hooks' }),
      badge(`${items.length} discovered`, 'default'),
    ]),
    el('div', { class: 'panel-body flush' }, [
      items.length
        ? el('div', { class: 'table-wrap' }, [
          el('table', { class: 'table' }, [
            el('thead', null, [
              el('tr', null, [
                el('th', { text: 'Name' }),
                el('th', { text: 'Kind' }),
                el('th', { text: 'Ecosystem' }),
                el('th', { text: 'Scope' }),
                el('th', { text: 'Description' }),
              ]),
            ]),
            el('tbody', null, items.map((it) =>
              el('tr', null, [
                el('td', { class: 'mono cell-primary', text: it.name || '—' }),
                el('td', null, [badge(it.kind || 'item', it.kind === 'rule' ? 'accent' : it.kind === 'skill' ? 'mint' : 'default')]),
                el('td', { class: 'mono text-xs muted', text: it.ecosystem || '—' }),
                el('td', { class: 'mono text-xs muted', text: it.scope || '—' }),
                el('td', { class: 'text-xs muted', text: it.description || it.path || '—' }),
              ])
            )),
          ]),
        ])
        : el('div', { class: 'panel-body muted text-sm', text: 'No workspace or global rules/skills discovered.' }),
    ]),
  ]);

  replace(root,
    viewHeader({
      eyebrow: '08 / PROVIDERS & SKILLS',
      title: 'Providers, Tiers & Customizations',
      subtitle: 'Local CLI readiness, Nebius Token Factory × NVIDIA Nemotron routing tiers, and discovered workspace rules/skills.',
    }),
    provSection,
    nebiusPanel,
    skillsPanel
  );

  return { unmount() {} };
}
