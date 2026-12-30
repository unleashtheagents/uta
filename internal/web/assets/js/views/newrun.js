// New Run launcher modal: Goal Run tab + .steer static diagnostics Check tab.
// STRICT CSP / XSS RULE: zero innerHTML, zero inline handlers/styles.

import { api } from '../api.js';
import {
  el, replace, badge, openModal, closeModal, toast, debounce, shortID, copyText,
} from '../ui.js';

const CONNECT_OPTIONS = [
  { name: 'claude', cmd: 'npm i -g @anthropic-ai/claude-code', note: 'Anthropic Claude Code CLI' },
  { name: 'gemini', cmd: 'npm i -g @google/gemini-cli', note: 'Google Gemini CLI' },
  { name: 'agy', cmd: 'agy --version', note: 'Antigravity CLI on PATH' },
  { name: 'local / api', cmd: 'uta providers add ollama --model llama3.3', note: 'Ollama or OPENAI_API_KEY' },
  { name: 'offline demo', cmd: 'uta serve --web --demo', note: 'Zero-key seeded 10-view cockpit' },
];

const STEER_SAMPLE = `agent fn greet(name: Text) -> Text
  worker any(claude, gemini)
  costs <= 50k tokens
  prompt """
  Say "hello, \${name}" back — one short sentence.
  """

mission hello_world {
  budget 200k tokens, $1, 5min

  let greeting = greet("world")
  emit greeting
}`;

const PRIVACY_SHIELD_OPTIONS = [
  {
    value: 'off',
    label: 'Off',
    hint: 'No local prompt anonymization before cloud provider calls.',
  },
  {
    value: 'deterministic',
    label: 'Deterministic (Regex + PII + .uta/privacy.yaml)',
    hint: 'Sub-millisecond local masking for PII, internal hosts, and .uta/privacy.yaml custom terms; hard secrets scrubbed one-way.',
  },
  {
    value: 'hybrid',
    label: 'Hybrid (Local SLM via Ollama/llama-server)',
    hint: 'Stage 1 deterministic + Stage 2 local Hugging Face SLM span extraction with reversible session vault (fail-closed if unavailable).',
  },
];

function privacyHintFor(mode) {
  const found = PRIVACY_SHIELD_OPTIONS.find((opt) => opt.value === mode);
  return found ? found.hint : PRIVACY_SHIELD_OPTIONS[0].hint;
}

let wideObserver = null;

function attachWideModalClass() {
  const modal = document.getElementById('modal');
  const backdrop = document.getElementById('modal-backdrop');
  if (!modal || !backdrop) return;
  modal.classList.add('modal-wide');
  if (wideObserver) {
    wideObserver.disconnect();
    wideObserver = null;
  }
  wideObserver = new MutationObserver(() => {
    if (backdrop.hidden) {
      modal.classList.remove('modal-wide');
      wideObserver.disconnect();
      wideObserver = null;
    }
  });
  wideObserver.observe(backdrop, { attributes: true, attributeFilter: ['hidden'] });
}

function severityTone(sev) {
  const s = String(sev || '').toLowerCase();
  if (s === 'error' || s === 'fatal') return 'hot';
  if (s === 'warn' || s === 'warning') return 'warn';
  return 'info';
}

export function openNewRunModal(ctx, { initialTab = 'goal' } = {}) {
  let activeTab = initialTab === 'steer' ? 'steer' : 'goal';
  let launching = false;
  let checking = false;

  // Goal Run state
  const goalInput = el('textarea', {
    class: 'textarea',
    placeholder: 'Describe the mission goal clearly (e.g., "Add retry backoff to webhook client and run targeted unit tests")…',
  });

  const modeNames = [...new Set([
    ...Object.keys(ctx.state.dash?.panes || {}),
    ...(ctx.state.sessions || []).map((s) => s.mode_name).filter(Boolean),
  ])].sort();
  const modeSel = el('select', { class: 'select' }, [
    el('option', { value: '', text: '(default profile)' }),
    ...modeNames.map((m) => el('option', { value: m, text: m })),
  ]);

  let providers = Array.isArray(ctx.state.providers) ? ctx.state.providers : [];
  let noProviders = providers.filter((p) => p && p.available).length === 0;
  let modalOpen = true;

  const workerSel = el('select', { class: 'select' });
  const populateWorkerOptions = (list) => {
    const prev = workerSel.value;
    const workerNames = [...new Set([
      ...list.filter((p) => p && p.available).map((p) => p.name),
      ...list.map((p) => p && p.name).filter(Boolean),
    ])];
    replace(workerSel,
      el('option', { value: '', text: workerNames.length ? '(auto / default worker)' : '(no providers detected)' }),
      ...workerNames.map((w) => {
        const p = list.find((item) => item && item.name === w);
        const label = p && !p.available ? `${w} (unavailable)` : w;
        return el('option', { value: w, text: label });
      })
    );
    if (prev && workerNames.includes(prev)) workerSel.value = prev;
    workerSel.disabled = workerNames.length === 0;
  };
  populateWorkerOptions(providers);

  const buildZeroProviderBanner = () => el('div', { class: 'noprovider-banner', role: 'alert' }, [
    el('div', { class: 'noprovider-head' }, [
      el('div', { class: 'flex items-center gap-2 wrap' }, [
        badge('0 providers ready', 'warn'),
        el('span', { class: 'noprovider-title', text: 'Connect a provider before launching a run' }),
      ]),
      el('button', {
        type: 'button',
        class: 'btn btn-sm',
        text: 'Open Providers →',
        onClick: () => {
          closeModal();
          ctx.navigate('providers');
        },
      }),
    ]),
    el('p', {
      class: 'noprovider-sub',
      text: 'Launch Run is disabled to avoid a 503 error. Install or configure one provider below, or explore the seeded offline demo. The .steer Check tab works offline right now.',
    }),
    el('div', { class: 'noprovider-grid' }, CONNECT_OPTIONS.map((opt) =>
      el('div', { class: 'noprovider-item' }, [
        el('div', { class: 'noprovider-item-meta' }, [
          el('span', { class: 'noprovider-item-name mono', text: opt.name }),
          el('span', { class: 'text-xs muted', text: opt.note }),
        ]),
        el('div', { class: 'noprovider-item-cmd-row' }, [
          el('code', { class: 'noprovider-cmd mono', text: opt.cmd }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost',
            title: `Copy: ${opt.cmd}`,
            text: 'Copy',
            onClick: () => copyText(opt.cmd, `Copied: ${opt.cmd}`),
          }),
        ]),
      ])
    )),
  ]);

  const noProviderHost = el('div');
  const syncNoProviderBanner = () => {
    if (noProviders) replace(noProviderHost, buildZeroProviderBanner());
    else replace(noProviderHost);
  };
  syncNoProviderBanner();

  const maxSubtasksInput = el('input', {
    type: 'number',
    class: 'input',
    min: '1',
    max: '50',
    placeholder: 'auto',
  });

  let privacyTouched = false;
  const privacyHintEl = el('span', { class: 'field-hint', text: privacyHintFor('off') });
  const privacySel = el('select', {
    class: 'select',
    'aria-label': 'Local Privacy Shield',
    onChange: () => {
      privacyTouched = true;
      privacyHintEl.textContent = privacyHintFor(privacySel.value);
    },
  }, PRIVACY_SHIELD_OPTIONS.map((opt) =>
    el('option', { value: opt.value, text: opt.label })
  ));

  const isolateCheck = el('input', { type: 'checkbox' });
  const reviewPlanCheck = el('input', { type: 'checkbox' });
  const goalStatusHost = el('div', { class: 'mt-3' });

  // Steer Check state
  const steerNameInput = el('input', {
    type: 'text',
    class: 'input',
    placeholder: 'mission.steer (optional)',
  });
  const steerSourceInput = el('textarea', {
    class: 'textarea steer-editor mono',
    placeholder: STEER_SAMPLE,
    spellcheck: 'false',
  });
  const steerResultHost = el('div', { class: 'mt-3' });

  const tabBar = el('div', { class: 'tabs modal-tabs mb-3' });
  const panelHost = el('div');
  const footHost = el('div', { class: 'modal-foot-inner' });

  const renderDiagnostics = (res) => {
    const diags = Array.isArray(res?.diagnostics) ? res.diagnostics : [];
    const valid = Boolean(res?.valid ?? res?.ok);
    const header = el('div', { class: 'flex items-center justify-between gap-2 wrap mb-2' }, [
      el('div', { class: 'flex items-center gap-2' }, [
        badge(valid ? 'valid' : 'invalid', valid ? 'ok' : 'hot'),
        el('span', { class: 'mono text-xs muted', text: `${diags.length} diagnostic${diags.length === 1 ? '' : 's'}` }),
      ]),
      res?.summary ? el('span', { class: 'text-xs muted', text: res.summary }) : null,
    ]);

    if (!diags.length) {
      replace(steerResultHost,
        header,
        el('div', { class: `diag-banner${valid ? ' is-ok' : ''}` }, [
          el('span', { class: 'text-sm', text: valid ? 'No syntax or validation issues reported.' : 'Validation failed with no detailed diagnostics.' }),
        ])
      );
      return;
    }

    const list = el('div', { class: 'diag-list' }, diags.map((d) => {
      const tone = severityTone(d.severity);
      const hasLine = Number.isFinite(Number(d.line)) && Number(d.line) > 0;
      const hasCol = Number.isFinite(Number(d.col)) && Number(d.col) > 0;
      const loc = hasLine ? `line ${d.line}${hasCol ? `:${d.col}` : ''}` : '';
      return el('div', { class: `diag-item diag-${tone}` }, [
        el('div', { class: 'flex items-center gap-2 wrap mb-1' }, [
          badge(d.severity || 'info', tone),
          loc ? el('span', { class: 'mono text-xs muted', text: loc }) : null,
        ]),
        el('div', { class: 'diag-msg', text: d.message || '(no message)' }),
      ]);
    }));

    replace(steerResultHost, header, list);
  };

  const runSteerCheck = async ({ silentEmpty = false } = {}) => {
    const source = steerSourceInput.value;
    if (!source.trim()) {
      if (silentEmpty) {
        replace(steerResultHost, el('div', { class: 'muted text-xs mono', text: 'Paste .steer mission source above to run live diagnostics.' }));
      } else {
        replace(steerResultHost, el('div', { class: 'diag-banner is-warn' }, [
          el('span', { class: 'text-sm', text: 'Enter .steer mission source before checking.' }),
        ]));
      }
      return;
    }
    if (checking) return;
    checking = true;
    replace(steerResultHost, el('div', { class: 'flex items-center gap-2 text-xs mono muted' }, [
      el('span', { class: 'spinner', 'aria-hidden': 'true' }),
      el('span', { text: 'Running .steer static check…' }),
    ]));
    try {
      const res = await api.missionCheck({
        source,
        name: steerNameInput.value.trim() || undefined,
      });
      renderDiagnostics(res);
    } catch (err) {
      replace(steerResultHost, el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: err?.message || 'Check request failed.' }),
      ]));
    } finally {
      checking = false;
    }
  };

  const debouncedSteerCheck = debounce(() => runSteerCheck({ silentEmpty: true }), 450);
  steerSourceInput.addEventListener('input', () => debouncedSteerCheck());

  const submitGoalRun = async () => {
    if (noProviders) {
      replace(goalStatusHost, el('div', { class: 'diag-banner is-warn' }, [
        badge('no providers', 'warn'),
        el('span', { class: 'text-sm', text: 'Connect a provider (claude, gemini, agy, OPENAI_API_KEY/Ollama) or use uta serve --web --demo before launching.' }),
      ]));
      return;
    }
    const goal = goalInput.value.trim();
    if (!goal) {
      replace(goalStatusHost, el('div', { class: 'diag-banner is-warn' }, [
        el('span', { class: 'text-sm', text: 'Please enter a goal for the run.' }),
      ]));
      goalInput.focus();
      return;
    }
    if (launching) return;
    launching = true;
    renderFooter();
    replace(goalStatusHost, el('div', { class: 'flex items-center gap-2 text-xs mono muted' }, [
      el('span', { class: 'spinner', 'aria-hidden': 'true' }),
      el('span', { text: 'Starting orchestrated run…' }),
    ]));

    const payload = { goal, privacy_shield: privacySel.value || 'off' };
    if (modeSel.value) payload.mode = modeSel.value;
    if (workerSel.value) payload.worker = workerSel.value;
    const maxN = Number(maxSubtasksInput.value);
    if (maxSubtasksInput.value.trim() && Number.isFinite(maxN) && maxN > 0) {
      payload.max_subtasks = Math.floor(maxN);
    }
    if (isolateCheck.checked) payload.isolate = true;
    if (reviewPlanCheck.checked) payload.review_plan = true;

    try {
      const res = await api.runStart(payload);
      if (reviewPlanCheck.checked && res.session_id) {
        toast(`Plan Studio opened for ${shortID(res.session_id)}`, 'ok');
        await Promise.all([
          ctx.refreshBase?.(),
          ctx.refreshActiveRuns?.(),
        ]);
        closeModal();
        ctx.navigate(`sessions/${res.session_id}`);
        return;
      }
      toast(`Run started: ${shortID(res.session_id || 'new')}`, 'ok');
      replace(goalStatusHost, el('div', { class: 'diag-banner is-ok' }, [
        el('div', { class: 'flex items-center justify-between gap-2 wrap w-full' }, [
          el('div', { class: 'flex items-center gap-2 wrap' }, [
            badge(res.status || 'running', 'info'),
            el('span', { class: 'mono text-xs', text: res.session_id || 'session created' }),
            res.worker ? badge(res.worker, 'default') : null,
            res.mode ? badge(res.mode, 'accent') : null,
            res.privacy_shield && res.privacy_shield !== 'off' ? badge(`shield: ${res.privacy_shield}`, 'mint') : null,
          ]),
          res.session_id ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-mint',
            text: 'Inspect Run →',
            onClick: () => {
              closeModal();
              ctx.navigate(`sessions/${res.session_id}`);
            },
          }) : null,
        ]),
      ]));
      await Promise.all([
        ctx.refreshBase?.(),
        ctx.refreshActiveRuns?.(),
      ]);
    } catch (err) {
      const msg = err?.message || 'Could not start run.';
      toast(`Launch failed: ${msg}`, 'err');
      replace(goalStatusHost, el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: msg }),
      ]));
    } finally {
      launching = false;
      renderFooter();
    }
  };

  const renderTabs = () => {
    replace(tabBar,
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === 'goal' ? ' is-active' : ''}`,
        text: 'Goal Run',
        onClick: () => {
          activeTab = 'goal';
          renderBody();
        },
      }),
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === 'steer' ? ' is-active' : ''}`,
        text: '.steer Check',
        onClick: () => {
          activeTab = 'steer';
          renderBody();
        },
      })
    );
  };

  const renderFooter = () => {
    const footerEl = document.getElementById('modal-foot');
    if (!footerEl) return;
    if (activeTab === 'goal') {
      replace(footerEl,
        el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => closeModal() }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: launching ? 'Launching…' : 'Launch Run',
          title: noProviders ? 'Connect a provider first to enable launching runs' : undefined,
          disabled: launching || noProviders,
          onClick: submitGoalRun,
        })
      );
    } else {
      replace(footerEl,
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Insert Sample',
          onClick: () => {
            steerSourceInput.value = STEER_SAMPLE;
            if (!steerNameInput.value.trim()) steerNameInput.value = 'example.steer';
            runSteerCheck();
          },
        }),
        el('button', { type: 'button', class: 'btn', text: 'Close', onClick: () => closeModal() }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: 'Check .steer',
          onClick: () => runSteerCheck(),
        })
      );
    }
  };

  const renderBody = () => {
    renderTabs();
    if (activeTab === 'goal') {
      syncNoProviderBanner();
      replace(panelHost,
        noProviderHost,
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Goal' }),
          goalInput,
          el('span', { class: 'field-hint', text: 'Launches Supervisor.Run on the local control plane with full live cancellation support.' }),
        ]),
        el('div', { class: 'newrun-grid' }, [
          el('div', { class: 'field' }, [
            el('label', { class: 'field-label', text: 'Mode Profile' }),
            modeSel,
          ]),
          el('div', { class: 'field' }, [
            el('label', { class: 'field-label', text: 'Worker Provider' }),
            workerSel,
          ]),
          el('div', { class: 'field' }, [
            el('label', { class: 'field-label', text: 'Max Subtasks' }),
            maxSubtasksInput,
          ]),
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Local Privacy Shield' }),
          privacySel,
          privacyHintEl,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'check-row' }, [
            reviewPlanCheck,
            el('span', { text: 'Review plan before executing (Plan Studio)' }),
          ]),
          el('span', { class: 'field-hint', text: 'Pauses after planning in awaiting_plan_approval so you can edit subtasks, swap workers, adjust dependencies, and attach review comments.' }),
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'check-row' }, [
            isolateCheck,
            el('span', { text: 'Isolate execution in a dedicated git worktree' }),
          ]),
        ]),
        goalStatusHost
      );
      setTimeout(() => goalInput.focus(), 20);
    } else {
      replace(panelHost,
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Mission Name (optional)' }),
          steerNameInput,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: '.steer Mission Source' }),
          steerSourceInput,
          el('span', { class: 'field-hint', text: 'Live static analysis runs via POST /api/missions/check as you type.' }),
        ]),
        steerResultHost
      );
      if (!steerResultHost.firstChild) {
        replace(steerResultHost, el('div', { class: 'muted text-xs mono', text: 'Paste .steer mission source above to run live diagnostics.' }));
      }
      setTimeout(() => steerSourceInput.focus(), 20);
    }
    renderFooter();
  };

  openModal({
    title: 'New Run & Mission Check',
    body: el('div', null, [tabBar, panelHost]),
    footer: [footHost],
    onClose: () => {
      modalOpen = false;
    },
  });
  attachWideModalClass();
  renderBody();

  // Refresh /api/providers and /api/privacy/status quietly so defaults match live server state.
  api.privacyStatus().then((st) => {
    if (!modalOpen || privacyTouched || !st || typeof st !== 'object') return;
    const backdrop = document.getElementById('modal-backdrop');
    if (backdrop && backdrop.hidden) {
      modalOpen = false;
      return;
    }
    const mode = String(st.mode || '').toLowerCase();
    if (PRIVACY_SHIELD_OPTIONS.some((opt) => opt.value === mode)) {
      privacySel.value = mode;
      privacyHintEl.textContent = privacyHintFor(mode);
    }
  }).catch(() => {});

  api.providers().then((fresh) => {
    if (!modalOpen || !Array.isArray(fresh)) return;
    const backdrop = document.getElementById('modal-backdrop');
    if (backdrop && backdrop.hidden) {
      modalOpen = false;
      return;
    }
    providers = fresh;
    ctx.state.providers = fresh;
    const nextNoProviders = fresh.filter((p) => p && p.available).length === 0;
    populateWorkerOptions(fresh);
    if (nextNoProviders !== noProviders) {
      noProviders = nextNoProviders;
      syncNoProviderBanner();
      renderFooter();
    }
  }).catch(() => {});
}
