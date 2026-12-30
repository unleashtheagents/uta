// 08 / Providers & Skills — local provider cards, Local Privacy Shield & HF models, Nebius 90/10 tier map, Rules/Skills catalog.
// STRICT CSP / XSS RULE: zero innerHTML, outerHTML, insertAdjacentHTML, inline handlers, or inline styles.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, toast, openModal, closeModal, copyText,
} from '../ui.js';

const MAX_PRIVACY_TEST_BYTES = 64 * 1024;

const PRIVACY_TEST_SAMPLE = [
  'Deploy billing-service to db-prod-01.corp.internal (10.42.8.15).',
  'Primary contact: Alice Vance <alice.vance@acme-corp.example>, +1-415-555-0192.',
  'Customer account: Acme Financial Holdings — Project Helios rollout.',
].join('\n');

function extractErrorMessage(err, fallback = 'Request failed') {
  const raw = String(err?.message || '').trim();
  if (!raw) return fallback;
  if (raw.startsWith('{')) {
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed.error === 'string' && parsed.error.trim()) {
        return parsed.error.trim();
      }
    } catch {
      // fall through to raw message
    }
  }
  return raw;
}

function formatByteSize(bytes) {
  const n = Number(bytes);
  if (!Number.isFinite(n) || n <= 0) return '—';
  const mb = n / (1024 * 1024);
  if (mb >= 1024) {
    return `${(mb / 1024).toFixed(2)} GB (${n.toLocaleString()} B)`;
  }
  if (mb >= 1) {
    return `${mb.toFixed(1)} MB (${n.toLocaleString()} B)`;
  }
  const kb = n / 1024;
  return `${kb.toFixed(1)} KB (${n.toLocaleString()} B)`;
}

function modeTone(mode) {
  const m = String(mode || '').toLowerCase();
  if (m === 'hybrid') return 'ok';
  if (m === 'deterministic') return 'info';
  return 'default';
}

function shortSHA(sha, len = 12) {
  const s = String(sha || '').trim();
  if (!s) return '—';
  return s.length <= len ? s : s.slice(0, len);
}

function normalizeModelsResponse(resp) {
  if (Array.isArray(resp)) return { available: true, models: resp };
  if (resp && Array.isArray(resp.models)) {
    return { available: resp.available !== false, models: resp.models };
  }
  return { available: false, models: [] };
}

export async function mount(root, ctx) {
  let unmounted = false;

  const [nebius, skills, initPrivacyStatus, initPrivacyModels] = await Promise.all([
    api.nebius().catch(() => null),
    api.skills().catch(() => null),
    api.privacyStatus().catch(() => null),
    api.privacyModels().catch(() => null),
  ]);

  if (unmounted) return { unmount() {} };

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

  // -------------------------------------------------------------------------
  // Local Privacy Shield & Hugging Face Models section
  let privacyStatus = initPrivacyStatus && typeof initPrivacyStatus === 'object' ? initPrivacyStatus : null;
  let modelsState = normalizeModelsResponse(initPrivacyModels);
  const busyModels = new Set();
  const setupResults = new Map();
  let refreshingPrivacy = false;

  const privacyBadgesHost = el('div', { class: 'flex items-center gap-2 wrap' });
  const privacyMetaHost = el('div');
  const privacyNoticeHost = el('div');
  const privacyModelsCountHost = el('span');
  const privacyModelsGridHost = el('div', { class: 'privacy-models-grid' });

  const runtimeSel = el('select', {
    class: 'select privacy-runtime-select',
    'aria-label': 'Local SLM runtime target',
  }, [
    el('option', { value: 'auto', text: 'Runtime: Auto (Ollama → llama-server)' }),
    el('option', { value: 'ollama', text: 'Runtime: Ollama (127.0.0.1:11434)' }),
    el('option', { value: 'llama-server', text: 'Runtime: llama-server (GGUF)' }),
  ]);
  if (privacyStatus?.runtime && ['auto', 'ollama', 'llama-server'].includes(privacyStatus.runtime)) {
    runtimeSel.value = privacyStatus.runtime;
  }

  const isPrivacyControllerReady = () => Boolean(privacyStatus && privacyStatus.available !== false);

  const refreshPrivacyData = async () => {
    if (refreshingPrivacy || unmounted) return;
    refreshingPrivacy = true;
    try {
      const [st, mods] = await Promise.all([
        api.privacyStatus().catch(() => privacyStatus),
        api.privacyModels().catch(() => null),
      ]);
      if (unmounted) return;
      if (st && typeof st === 'object') privacyStatus = st;
      if (mods !== null) modelsState = normalizeModelsResponse(mods);
      renderPrivacyHeader();
      renderPrivacyModels();
    } finally {
      refreshingPrivacy = false;
    }
  };

  const renderPrivacyHeader = () => {
    const st = privacyStatus || {
      available: false,
      mode: 'off',
      vault_mode: 'ephemeral',
      fail_closed: true,
      model_preset: 'osmosis-0.6b',
      runtime: 'auto',
      ollama_available: false,
      llama_server_path: '',
      installed_models: [],
      custom_terms_count: 0,
      config_sources: [],
    };
    const ready = st.available !== false;
    const modeLabel = st.mode || 'off';
    const hasLlama = Boolean(st.llama_server_path && String(st.llama_server_path).trim());

    replace(privacyBadgesHost,
      badge(`mode: ${modeLabel}`, modeTone(modeLabel)),
      badge(st.ollama_available ? 'ollama ready' : 'ollama offline', st.ollama_available ? 'ok' : 'default'),
      badge(hasLlama ? 'llama-server ready' : 'llama-server missing', hasLlama ? 'ok' : 'default'),
      badge(st.fail_closed ? 'fail-closed' : 'fail-open', st.fail_closed ? 'accent' : 'warn'),
      !ready ? badge('controller unconfigured', 'warn') : null
    );

    const sources = Array.isArray(st.config_sources) && st.config_sources.length
      ? st.config_sources.join(', ')
      : 'defaults (no .uta/privacy.yaml)';
    const installedCount = Array.isArray(st.installed_models) ? st.installed_models.length : 0;

    replace(privacyMetaHost, el('div', { class: 'privacy-meta-bar mono text-xs muted' }, [
      el('span', { text: `vault: ${st.vault_mode || 'ephemeral'}` }),
      el('span', { text: `preset: ${st.model_preset || 'osmosis-0.6b'}` }),
      el('span', { text: `runtime: ${st.runtime || 'auto'}` }),
      el('span', { text: `custom terms: ${Number(st.custom_terms_count) || 0}` }),
      el('span', { text: `installed models: ${installedCount}` }),
      hasLlama ? el('span', { class: 'truncate', text: `llama-server: ${st.llama_server_path}` }) : null,
      el('span', { class: 'truncate', text: `config: ${sources}` }),
    ]));

    if (!ready) {
      replace(privacyNoticeHost, el('div', { class: 'diag-banner is-warn mb-3' }, [
        badge('offline stub', 'warn'),
        el('span', {
          class: 'text-sm',
          text: 'Privacy controller is not wired on this server instance. Curated Hugging Face presets are shown below; run uta serve --web with Privacy Shield wired to enable downloads and dry-run testing.',
        }),
      ]));
    } else {
      replace(privacyNoticeHost);
    }
  };

  const executeModelSetup = async (model, selectedRuntime) => {
    if (busyModels.has(model.id) || unmounted) return;
    busyModels.add(model.id);
    setupResults.delete(model.id);
    renderPrivacyModels();
    try {
      const res = await api.privacySetup({
        model: model.id,
        runtime: selectedRuntime || 'auto',
      });
      if (unmounted) return;
      setupResults.set(model.id, { ok: true, data: res });
      toast(`Verified & installed ${model.id} (${shortSHA(res?.sha256, 12)})`, 'ok', 4000);
      await refreshPrivacyData();
    } catch (err) {
      if (unmounted) return;
      const msg = extractErrorMessage(err, 'Model setup failed');
      setupResults.set(model.id, { ok: false, error: msg });
      toast(`Setup failed for ${model.id}: ${msg}`, 'err', 4500);
    } finally {
      busyModels.delete(model.id);
      if (!unmounted) renderPrivacyModels();
    }
  };

  const confirmAndSetupModel = (model) => {
    const selectedRuntime = runtimeSel.value || 'auto';
    openModal({
      title: `Confirm Hugging Face Download · ${model.id}`,
      body: el('div', null, [
        el('div', { class: 'diag-banner is-warn mb-3' }, [
          badge('explicit opt-in', 'warn'),
          el('span', {
            class: 'text-sm',
            text: 'Model weights are downloaded only when you explicitly confirm. Full LFS SHA-256 verification runs before atomic installation into ~/.uta/models/.',
          }),
        ]),
        el('div', { class: 'detail-kv' }, [
          el('div', { class: 'detail-k', text: 'Model ID' }),
          el('div', { class: 'detail-v mono', text: model.id }),
          el('div', { class: 'detail-k', text: 'HF Repo' }),
          el('div', { class: 'detail-v mono', text: model.repo_id || '—' }),
          el('div', { class: 'detail-k', text: 'Pinned Commit' }),
          el('div', { class: 'detail-v mono', text: model.revision || '—' }),
          el('div', { class: 'detail-k', text: 'Weight File' }),
          el('div', { class: 'detail-v mono', text: model.filename || '—' }),
          el('div', { class: 'detail-k', text: 'Exact Size' }),
          el('div', { class: 'detail-v mono', text: formatByteSize(model.size_bytes) }),
          el('div', { class: 'detail-k', text: 'SPDX License' }),
          el('div', { class: 'detail-v mono', text: model.license || '—' }),
          el('div', { class: 'detail-k', text: 'Target Runtime' }),
          el('div', { class: 'detail-v mono', text: selectedRuntime }),
        ]),
        el('p', {
          class: 'text-xs muted m-0',
          text: 'Security note: UTA strips HF_TOKEN on CDN redirects, enforces SHA-256 verification before install, honors UTA_OFFLINE=1, and keeps all prompt anonymization 100% local.',
        }),
      ]),
      footer: [
        el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => closeModal() }),
        el('button', {
          type: 'button',
          class: 'btn btn-primary',
          text: 'Confirm Download & Verify SHA-256',
          onClick: () => {
            closeModal();
            executeModelSetup(model, selectedRuntime);
          },
        }),
      ],
    });
  };

  const renderPrivacyModels = () => {
    const models = modelsState.models || [];
    const installedCount = models.filter((m) => m && m.installed).length;
    const ready = isPrivacyControllerReady() && modelsState.available;

    replace(privacyModelsCountHost,
      badge(`${installedCount}/${models.length} installed`, installedCount ? 'ok' : 'default')
    );

    if (!models.length) {
      replace(privacyModelsGridHost,
        emptyState('No curated models reported', 'Verify /api/privacy/models configuration.')
      );
      return;
    }

    replace(privacyModelsGridHost, ...models.map((m) => {
      const isBusy = busyModels.has(m.id);
      const isVerified = Boolean(m.installed && m.verified_sha256);
      const lastResult = setupResults.get(m.id);

      const cardClasses = [
        'privacy-model-card',
        m.installed ? 'is-installed' : '',
        m.default ? 'is-default' : '',
      ].filter(Boolean).join(' ');

      const resultBanner = lastResult
        ? lastResult.ok
          ? el('div', { class: 'privacy-setup-result diag-banner is-ok' }, [
            el('div', { class: 'flex items-center gap-2 wrap' }, [
              badge('sha-256 verified', 'ok'),
              lastResult.data?.ollama_registered ? badge('ollama registered', 'mint') : null,
              el('span', {
                class: 'mono text-xs',
                text: `${shortSHA(lastResult.data?.sha256, 16)} · ${formatByteSize(lastResult.data?.bytes_downloaded)}`,
              }),
            ]),
            lastResult.data?.local_path
              ? el('div', { class: 'mono text-xs muted truncate', text: lastResult.data.local_path })
              : null,
          ])
          : el('div', { class: 'privacy-setup-result diag-banner is-err' }, [
            badge('error', 'hot'),
            el('span', { class: 'text-xs', text: lastResult.error }),
          ])
        : null;

      return el('div', { class: cardClasses, dataset: { modelId: m.id } }, [
        el('div', { class: 'privacy-model-head' }, [
          el('div', { class: 'privacy-model-title-wrap' }, [
            el('span', { class: 'privacy-model-name', text: m.name || m.id }),
            el('span', { class: 'mono text-xs muted', text: m.id }),
          ]),
          el('div', { class: 'flex items-center gap-1 wrap' }, [
            m.default ? badge('default', 'accent') : null,
            isVerified ? badge('verified', 'ok') : m.installed ? badge('installed', 'info') : null,
            m.license ? badge(m.license, 'default') : null,
          ]),
        ]),
        m.description ? el('div', { class: 'text-xs muted', text: m.description }) : null,
        el('div', { class: 'privacy-model-meta mono text-xs' }, [
          el('div', { class: 'privacy-model-kv' }, [
            el('span', { class: 'muted', text: 'repo' }),
            el('span', { class: 'truncate', title: m.repo_id, text: m.repo_id || '—' }),
          ]),
          el('div', { class: 'privacy-model-kv' }, [
            el('span', { class: 'muted', text: 'file' }),
            el('span', { class: 'truncate', title: m.filename, text: m.filename || '—' }),
          ]),
          el('div', { class: 'privacy-model-kv' }, [
            el('span', { class: 'muted', text: 'size' }),
            el('span', { text: formatByteSize(m.size_bytes) }),
          ]),
          el('div', { class: 'privacy-model-kv' }, [
            el('span', { class: 'muted', text: 'commit' }),
            el('span', { title: m.revision, text: shortSHA(m.revision, 12) }),
          ]),
          m.verified_sha256 ? el('div', { class: 'privacy-model-kv' }, [
            el('span', { class: 'muted', text: 'sha256' }),
            el('span', { class: 'flex items-center gap-1' }, [
              el('span', { title: m.verified_sha256, text: `${shortSHA(m.verified_sha256, 16)}…` }),
              el('button', {
                type: 'button',
                class: 'btn btn-sm btn-ghost',
                text: 'Copy',
                onClick: () => copyText(m.verified_sha256, `Copied SHA-256 for ${m.id}`),
              }),
            ]),
          ]) : null,
        ]),
        el('div', { class: 'privacy-model-actions' }, [
          el('button', {
            type: 'button',
            class: isVerified ? 'btn btn-sm' : 'btn btn-sm btn-primary',
            disabled: isBusy || !ready,
            title: !ready ? 'Privacy controller is not configured on this server' : undefined,
            onClick: () => confirmAndSetupModel(m),
          }, isBusy
            ? [
              el('span', { class: 'spinner', 'aria-hidden': 'true' }),
              el('span', { text: 'Downloading & Verifying…' }),
            ]
            : [
              el('span', { text: isVerified ? 'Re-verify & Register' : 'Download & Verify SHA-256' }),
            ]),
        ]),
        resultBanner,
      ]);
    }));
  };

  // Interactive Dry-Run Anonymizer Tester
  let testingMask = false;
  const testModeSel = el('select', {
    class: 'select',
    'aria-label': 'Dry-run anonymizer mode',
  }, [
    el('option', { value: 'deterministic', text: 'Deterministic (Regex + PII + .uta/privacy.yaml)' }),
    el('option', { value: 'hybrid', text: 'Hybrid (Local SLM via Ollama/llama-server)' }),
    el('option', { value: 'off', text: 'Off (Pass-through)' }),
  ]);
  if (privacyStatus?.mode && ['deterministic', 'hybrid'].includes(privacyStatus.mode)) {
    testModeSel.value = privacyStatus.mode;
  }

  const byteCounterEl = el('span', { class: 'mono text-xs muted', text: '0 / 65,536 B' });
  const testInput = el('textarea', {
    class: 'textarea privacy-input mono',
    placeholder: 'Paste sample text containing names, emails, internal hostnames, or custom terms to preview local reversible anonymization (100% local, zero cloud calls)…',
    spellcheck: 'false',
  });
  const updateByteCounter = () => {
    const bytes = new TextEncoder().encode(testInput.value).length;
    byteCounterEl.textContent = `${bytes.toLocaleString()} / ${MAX_PRIVACY_TEST_BYTES.toLocaleString()} B`;
    byteCounterEl.className = bytes > MAX_PRIVACY_TEST_BYTES
      ? 'mono text-xs text-hot'
      : 'mono text-xs muted';
  };
  testInput.addEventListener('input', updateByteCounter);

  const testResultHost = el('div', { class: 'mt-3' }, [
    el('div', {
      class: 'muted text-xs mono',
      text: 'Enter sample text (or click Insert Sample) and run Test Mask & Restore to inspect outbound masked payloads vs locally restored output.',
    }),
  ]);

  const testSubmitBtn = el('button', {
    type: 'button',
    class: 'btn btn-primary',
    text: 'Test Mask & Restore',
  });

  const renderTestResult = (res) => {
    const counts = res?.category_counts && typeof res.category_counts === 'object' ? res.category_counts : {};
    const catKeys = Object.keys(counts).sort();
    const totalCount = catKeys.reduce((acc, k) => acc + (Number(counts[k]) || 0), 0);
    const warnings = Array.isArray(res?.warnings) ? res.warnings.filter(Boolean) : [];
    const roundTripOK = Boolean(res?.round_trip_ok);

    const summaryBar = el('div', { class: 'flex items-center justify-between gap-2 wrap mb-2' }, [
      el('div', { class: 'flex items-center gap-2 wrap' }, [
        badge(roundTripOK ? 'round-trip ok' : 'round-trip diff', roundTripOK ? 'ok' : 'warn'),
        badge(`mode: ${res?.mode || testModeSel.value}`, modeTone(res?.mode || testModeSel.value)),
        badge(`${totalCount} span${totalCount === 1 ? '' : 's'} masked`, totalCount ? 'accent' : 'default'),
      ]),
      el('div', { class: 'privacy-pills' }, catKeys.length
        ? catKeys.map((cat) => badge(`${cat}: ${counts[cat]}`, cat.includes('SECRET') ? 'hot' : 'mint'))
        : [badge('no entities detected', 'default')]
      ),
    ]);

    const warningBanner = warnings.length
      ? el('div', { class: 'diag-banner is-warn mb-3' }, [
        badge(`${warnings.length} warning${warnings.length === 1 ? '' : 's'}`, 'warn'),
        el('div', { class: 'text-xs' }, warnings.map((w) => el('div', { text: String(w) }))),
      ])
      : null;

    const maskedText = String(res?.masked ?? '');
    const restoredText = String(res?.restored ?? '');

    const compareGrid = el('div', { class: 'privacy-compare-grid' }, [
      el('div', { class: 'privacy-pane' }, [
        el('div', { class: 'privacy-pane-head' }, [
          el('span', { class: 'mono text-xs cell-primary', text: 'Outbound Masked Payload' }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost',
            text: 'Copy',
            onClick: () => copyText(maskedText, 'Copied masked payload'),
          }),
        ]),
        el('pre', { class: 'code-block privacy-output', text: maskedText }),
      ]),
      el('div', { class: 'privacy-pane' }, [
        el('div', { class: 'privacy-pane-head' }, [
          el('span', { class: 'mono text-xs cell-primary', text: 'Locally Restored Output' }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-ghost',
            text: 'Copy',
            onClick: () => copyText(restoredText, 'Copied restored output'),
          }),
        ]),
        el('pre', { class: 'code-block privacy-output', text: restoredText }),
      ]),
    ]);

    replace(testResultHost, summaryBar, warningBanner, compareGrid);
  };

  const runDryTest = async () => {
    const text = testInput.value;
    if (!text.trim()) {
      replace(testResultHost, el('div', { class: 'diag-banner is-warn' }, [
        badge('input required', 'warn'),
        el('span', { class: 'text-sm', text: 'Enter sample text or click Insert Sample before running the dry-run tester.' }),
      ]));
      testInput.focus();
      return;
    }
    const byteLen = new TextEncoder().encode(text).length;
    if (byteLen > MAX_PRIVACY_TEST_BYTES) {
      replace(testResultHost, el('div', { class: 'diag-banner is-err' }, [
        badge('too large', 'hot'),
        el('span', { class: 'text-sm', text: `Input is ${byteLen.toLocaleString()} bytes (max 65,536 bytes / 64 KiB).` }),
      ]));
      return;
    }
    if (testingMask || unmounted) return;
    testingMask = true;
    testSubmitBtn.disabled = true;
    replace(testResultHost, el('div', { class: 'flex items-center gap-2 text-xs mono muted' }, [
      el('span', { class: 'spinner', 'aria-hidden': 'true' }),
      el('span', { text: `Running local ${testModeSel.value} anonymize + restore round-trip…` }),
    ]));
    try {
      const res = await api.privacyTest({ text, mode: testModeSel.value });
      if (unmounted) return;
      renderTestResult(res);
    } catch (err) {
      if (unmounted) return;
      const msg = extractErrorMessage(err, 'Dry-run anonymizer request failed');
      replace(testResultHost, el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: msg }),
      ]));
    } finally {
      testingMask = false;
      if (!unmounted) testSubmitBtn.disabled = false;
    }
  };

  testSubmitBtn.addEventListener('click', runDryTest);

  renderPrivacyHeader();
  renderPrivacyModels();

  const privacyPanel = el('div', { class: 'panel mt-4 privacy-panel' }, [
    el('div', { class: 'panel-head' }, [
      el('h2', { class: 'panel-title', text: 'Local Privacy Shield & Hugging Face Models' }),
      el('div', { class: 'flex items-center gap-2 wrap' }, [
        privacyBadgesHost,
        el('button', {
          type: 'button',
          class: 'btn btn-sm',
          text: 'Refresh',
          onClick: () => refreshPrivacyData(),
        }),
      ]),
    ]),
    el('div', { class: 'panel-body' }, [
      privacyMetaHost,
      privacyNoticeHost,
      el('div', { class: 'privacy-subhead mt-3 mb-2' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          el('h3', { class: 'panel-title', text: 'Curated Hugging Face Models (Commit-Pinned · SHA-256 Verified)' }),
          privacyModelsCountHost,
        ]),
        runtimeSel,
      ]),
      privacyModelsGridHost,
      el('div', { class: 'privacy-tester mt-4' }, [
        el('div', { class: 'privacy-subhead mb-2' }, [
          el('div', { class: 'flex items-center gap-2 wrap' }, [
            el('h3', { class: 'panel-title', text: 'Dry-Run Anonymizer Tester' }),
            badge('local only · zero cloud calls', 'mint'),
          ]),
          byteCounterEl,
        ]),
        el('div', { class: 'privacy-tester-bar mb-2' }, [
          testModeSel,
          el('button', {
            type: 'button',
            class: 'btn',
            text: 'Insert Sample',
            onClick: () => {
              testInput.value = PRIVACY_TEST_SAMPLE;
              updateByteCounter();
            },
          }),
          testSubmitBtn,
        ]),
        testInput,
        testResultHost,
      ]),
    ]),
  ]);

  // -------------------------------------------------------------------------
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
      title: 'Providers, Privacy Shield & Customizations',
      subtitle: 'Local CLI readiness, reversible Local Privacy Shield & Hugging Face models, Nebius × Nemotron routing tiers, and discovered workspace rules/skills.',
    }),
    provSection,
    privacyPanel,
    nebiusPanel,
    skillsPanel
  );

  return {
    unmount() {
      unmounted = true;
    },
  };
}
