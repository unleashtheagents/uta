// 02 / Sessions — searchable/filterable list + DAG, Waterfall, Transcript (SSE ring buffer), Replay scrubber, Fork Drawer.

import { api } from '../api.js';
import {
  el, svgEl, replace, clear, viewHeader, badge, emptyState, loadingState,
  openDrawer, closeDrawer, copyText, toast, debounce,
  shortID, fmtUSD, fmtTokens, fmtDuration, fmtRelativeTime, fmtTimestamp, safeJSON, statusTone,
} from '../ui.js';
import { downloadAuditSnapshot } from '../snapshot.js';

const MAX_TRANSCRIPT = 2000;
const TERMINAL_SESSION_STATUSES = new Set(['completed', 'failed', 'cancelled', 'canceled']);
const KNOWN_SUBTASK_STATUSES = new Set([
  'pending', 'queued', 'running', 'in_progress', 'dispatched',
  'completed', 'done', 'failed', 'error', 'cancelled', 'canceled', 'paused',
]);

function isTerminalSessionStatus(status) {
  return TERMINAL_SESSION_STATUSES.has(String(status || '').trim().toLowerCase());
}

function inferSubtaskStatusFromEvent(ev) {
  const payloadStatus = String(ev?.payload?.status || '').trim().toLowerCase();
  if (payloadStatus && KNOWN_SUBTASK_STATUSES.has(payloadStatus)) return payloadStatus;
  const kind = String(ev?.kind || '').trim().toLowerCase();
  if (!kind) return '';
  if (kind.includes('subtask_complete') || kind.includes('subtask_done') || kind.includes('subtask_succeed')) return 'completed';
  if (kind.includes('subtask_fail') || kind.includes('subtask_error')) return 'failed';
  if (kind.includes('subtask_cancel')) return 'cancelled';
  if (kind.includes('subtask_pause')) return 'paused';
  if (kind.includes('subtask_start') || kind.includes('subtask_dispatch') || kind.includes('subtask_run') || kind === 'tool_call') return 'running';
  return '';
}

function dagTopologySignature(graph) {
  const nodes = Array.isArray(graph?.nodes) ? graph.nodes : [];
  const edges = Array.isArray(graph?.edges) ? graph.edges : [];
  if (!nodes.length) return '';
  return `${nodes.map((n) => n.id).join('|')}::${edges.length}`;
}

function applyDAGNodePatch(nodeEl, nodeData) {
  if (!nodeEl || !nodeData) return;
  const statusStr = String(nodeData.status || 'pending');
  const tone = statusTone(statusStr);
  const color = statusColorVar(statusStr);
  const specText = nodeData.spec_id ? String(nodeData.spec_id) : '';
  const rawLabel = String(nodeData.title || nodeData.label || specText || shortID(nodeData.id));
  const sub = `${nodeData.worker || 'uta'} · ${statusStr}`;

  nodeEl.setAttribute('class', `dag-node dag-status-${tone}`);
  nodeEl.setAttribute('data-status', statusStr);
  nodeEl.setAttribute('aria-label', `${rawLabel} (${statusStr})`);

  const box = nodeEl.querySelector('.dag-node-box');
  if (box) box.setAttribute('stroke', color);
  const stripe = nodeEl.querySelector('.dag-node-stripe');
  if (stripe) stripe.setAttribute('fill', color);
  const subEl = nodeEl.querySelector('.dag-node-sub');
  if (subEl) subEl.textContent = sub;
  const titleEl = nodeEl.querySelector('.dag-node-title');
  if (titleEl) titleEl.textContent = `${nodeData.title || nodeData.id}\nStatus: ${statusStr}\nWorker: ${nodeData.worker || '—'}`;
}

function statusColorVar(status) {
  const tone = statusTone(status);
  if (tone === 'ok') return 'var(--mint)';
  if (tone === 'info') return 'var(--info)';
  if (tone === 'warn') return 'var(--warn)';
  if (tone === 'hot') return 'var(--hot)';
  return 'var(--ink-3)';
}

function extractErrMessage(err, fallback = 'Request failed') {
  const raw = err?.message || '';
  if (!raw) return fallback;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error) return parsed.error;
  } catch {
    // non-JSON error text
  }
  return raw;
}

function summarizePayload(ev) {
  const p = ev?.payload;
  if (!p) return '';
  if (typeof p === 'string') return p;
  if (typeof p === 'object') {
    for (const k of ['goal', 'note', 'message', 'text', 'summary', 'title', 'tool', 'error', 'command', 'path', 'status']) {
      if (p[k]) return `${k}: ${typeof p[k] === 'string' ? p[k] : JSON.stringify(p[k])}`;
    }
    if (p.pause_after_wave) return 'pause_after_wave: true';
    try { return JSON.stringify(p); } catch { return String(p); }
  }
  return String(p);
}

function openEventDrawer(ev, title = 'Event Payload') {
  const kv = el('div', { class: 'detail-kv' }, [
    el('div', { class: 'detail-k', text: 'Kind' }),
    el('div', { class: 'detail-v mono', text: ev.kind || '—' }),
    el('div', { class: 'detail-k', text: 'Seq / ID' }),
    el('div', { class: 'detail-v mono', text: `${ev.seq ?? '—'} / #${ev.id ?? '—'}` }),
    el('div', { class: 'detail-k', text: 'Subtask' }),
    el('div', { class: 'detail-v mono', text: ev.subtask_id || '(session)' }),
    el('div', { class: 'detail-k', text: 'Timestamp' }),
    el('div', { class: 'detail-v mono', text: fmtTimestamp(ev.ts) }),
  ]);
  openDrawer({
    eyebrow: 'TRAJECTORY EVENT',
    title,
    body: el('div', null, [
      kv,
      el('div', { class: 'flex justify-between items-center mb-2' }, [
        el('span', { class: 'mono text-xs muted', text: 'PAYLOAD (REDACTED)' }),
        el('button', {
          type: 'button',
          class: 'btn btn-sm',
          text: 'Copy JSON',
          onClick: () => copyText(safeJSON(ev.payload), 'Event payload copied'),
        }),
      ]),
      el('pre', { class: 'code-block', text: safeJSON(ev.payload) || '(empty payload)' }),
    ]),
  });
}

function openSpanDrawer(span, onFork) {
  const kv = el('div', { class: 'detail-kv' }, [
    el('div', { class: 'detail-k', text: 'Subtask ID' }),
    el('div', { class: 'detail-v mono', text: span.id || '—' }),
    el('div', { class: 'detail-k', text: 'Spec ID' }),
    el('div', { class: 'detail-v mono', text: span.spec_id || '—' }),
    el('div', { class: 'detail-k', text: 'Worker' }),
    el('div', { class: 'detail-v mono', text: span.worker || '—' }),
    el('div', { class: 'detail-k', text: 'Status' }),
    el('div', { class: 'detail-v' }, [badge(span.status)]),
    el('div', { class: 'detail-k', text: 'Duration' }),
    el('div', { class: 'detail-v mono', text: `${fmtDuration(span.duration_ms)} (+${fmtDuration(span.offset_ms)})` }),
    el('div', { class: 'detail-k', text: 'Usage' }),
    el('div', { class: 'detail-v mono', text: `${fmtTokens(span.tokens_in)} in · ${fmtTokens(span.tokens_out)} out · ${fmtUSD(span.usd_cents)}` }),
  ]);

  const events = Array.isArray(span.events) ? span.events : [];
  openDrawer({
    eyebrow: `SUBTASK #${(span.ord ?? 0) + 1}`,
    title: span.title || shortID(span.id),
    body: el('div', null, [
      kv,
      el('div', { class: 'mb-3' }, [
        el('button', {
          type: 'button',
          class: 'btn btn-primary btn-sm',
          text: 'Fork from this subtask',
          onClick: () => {
            closeDrawer();
            onFork(span.id);
          },
        }),
      ]),
      span.error ? el('div', { class: 'mb-3' }, [
        el('div', { class: 'mono text-xs text-hot mb-2', text: 'ERROR' }),
        el('pre', { class: 'code-block', text: span.error }),
      ]) : null,
      span.result_text ? el('div', { class: 'mb-3' }, [
        el('div', { class: 'mono text-xs muted mb-2', text: 'RESULT' }),
        el('pre', { class: 'code-block', text: span.result_text }),
      ]) : null,
      el('div', { class: 'mono text-xs muted mb-2', text: `EVENTS (${events.length})` }),
      events.length
        ? el('div', { class: 'transcript-feed' }, events.map((ev) =>
          el('div', {
            class: 'tr-row',
            onClick: () => openEventDrawer(ev, `${ev.kind} · seq ${ev.seq}`),
          }, [
            el('span', { class: 'tr-seq', text: `#${ev.seq}` }),
            el('span', { class: 'tr-kind', text: ev.kind }),
            el('span', { class: 'tr-text', text: summarizePayload(ev) }),
          ])
        ))
        : el('div', { class: 'muted text-xs', text: 'No events attached to this span.' }),
    ]),
  });
}

function buildDAGSvg(graph, onNodeClick) {
  const nodes = Array.isArray(graph?.nodes) ? graph.nodes : [];
  const edges = Array.isArray(graph?.edges) ? graph.edges : [];
  if (!nodes.length) {
    return emptyState('No DAG nodes', 'This session has no subtasks recorded yet.');
  }

  // Compute topological layers from edges; fall back to linear sequence if no edges
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const inDeg = new Map(nodes.map((n) => [n.id, 0]));
  const adj = new Map(nodes.map((n) => [n.id, []]));
  for (const e of edges) {
    const from = e.from || e.source;
    const to = e.to || e.target;
    if (byId.has(from) && byId.has(to)) {
      adj.get(from).push(to);
      inDeg.set(to, (inDeg.get(to) || 0) + 1);
    }
  }
  const layer = new Map();
  const queue = [];
  for (const n of nodes) {
    if ((inDeg.get(n.id) || 0) === 0) {
      layer.set(n.id, 0);
      queue.push(n.id);
    }
  }
  let head = 0;
  while (head < queue.length) {
    const u = queue[head++];
    const lu = layer.get(u) || 0;
    for (const v of adj.get(u) || []) {
      layer.set(v, Math.max(layer.get(v) || 0, lu + 1));
      inDeg.set(v, (inDeg.get(v) || 1) - 1);
      if (inDeg.get(v) === 0) queue.push(v);
    }
  }
  nodes.forEach((n, idx) => {
    if (!layer.has(n.id)) layer.set(n.id, edges.length ? 0 : idx);
  });

  const cols = new Map();
  for (const n of nodes) {
    const l = layer.get(n.id) || 0;
    if (!cols.has(l)) cols.set(l, []);
    cols.get(l).push(n);
  }
  const sortedLayers = [...cols.keys()].sort((a, b) => a - b);
  const nodeW = 168;
  const nodeH = 62;
  const gapX = 54;
  const gapY = 22;
  const padX = 24;
  const padY = 24;
  const maxRows = Math.max(...sortedLayers.map((l) => cols.get(l).length), 1);
  const width = Math.max(540, padX * 2 + sortedLayers.length * nodeW + (sortedLayers.length - 1) * gapX);
  const height = Math.max(160, padY * 2 + maxRows * nodeH + (maxRows - 1) * gapY);

  const pos = new Map();
  sortedLayers.forEach((l, ci) => {
    const col = cols.get(l);
    const colH = col.length * nodeH + (col.length - 1) * gapY;
    const startY = (height - colH) / 2;
    col.forEach((n, ri) => {
      pos.set(n.id, {
        x: padX + ci * (nodeW + gapX),
        y: startY + ri * (nodeH + gapY),
      });
    });
  });

  const edgeEls = [];
  for (const e of edges) {
    const p1 = pos.get(e.from || e.source);
    const p2 = pos.get(e.to || e.target);
    if (!p1 || !p2) continue;
    const x1 = p1.x + nodeW;
    const y1 = p1.y + nodeH / 2;
    const x2 = p2.x;
    const y2 = p2.y + nodeH / 2;
    const cx = (x1 + x2) / 2;
    edgeEls.push(svgEl('path', {
      d: `M${x1},${y1} C${cx},${y1} ${cx},${y2} ${x2},${y2}`,
      fill: 'none',
      stroke: 'var(--rule-2)',
      'stroke-width': 1.6,
      'marker-end': 'url(#dag-arrow)',
    }));
  }

  const nodeEls = nodes.map((n) => {
    const p = pos.get(n.id);
    const statusStr = String(n.status || 'pending');
    const tone = statusTone(statusStr);
    const color = statusColorVar(statusStr);
    const specText = n.spec_id ? String(n.spec_id) : '';
    const rawLabel = String(n.title || n.label || specText || shortID(n.id));
    const maxChars = specText ? Math.max(10, 23 - Math.min(specText.length, 10)) : 23;
    const label = rawLabel.length > maxChars ? rawLabel.slice(0, maxChars - 1) + '…' : rawLabel;
    const clipId = `dag-clip-${String(n.id).replace(/[^a-zA-Z0-9_-]/g, '')}`;
    const clipW = specText ? Math.max(76, nodeW - 28 - Math.min(specText.length * 6.4, 72)) : nodeW - 24;
    const sub = `${n.worker || 'uta'} · ${statusStr}`;
    const g = svgEl('g', {
      class: `dag-node dag-status-${tone}`,
      'data-node-id': String(n.id),
      'data-spec-id': specText,
      'data-status': statusStr,
      transform: `translate(${p.x},${p.y})`,
      cursor: 'pointer',
      tabindex: '0',
      role: 'button',
      'aria-label': `${rawLabel} (${statusStr})`,
    }, [
      svgEl('clipPath', { id: clipId }, [
        svgEl('rect', { x: 12, y: 0, width: clipW.toFixed(1), height: nodeH }),
      ]),
      svgEl('rect', { class: 'dag-node-box', width: nodeW, height: nodeH, rx: 6, fill: 'var(--bg-2)', stroke: color, 'stroke-width': 1.4 }),
      svgEl('rect', { class: 'dag-node-stripe', width: 4, height: nodeH, rx: 2, fill: color }),
      svgEl('text', { x: 14, y: 24, 'clip-path': `url(#${clipId})`, fill: 'var(--ink)', 'font-size': 12, 'font-weight': 500, 'font-family': 'var(--sans)', text: label }),
      svgEl('text', { class: 'dag-node-sub', x: 14, y: 42, fill: 'var(--ink-3)', 'font-size': 10.5, 'font-family': 'var(--mono)', text: sub }),
      specText ? svgEl('text', { x: nodeW - 10, y: 18, fill: 'var(--ink-4)', 'font-size': 9.5, 'font-family': 'var(--mono)', 'text-anchor': 'end', text: specText.length > 12 ? specText.slice(0, 11) + '…' : specText }) : null,
      svgEl('title', { class: 'dag-node-title', text: `${n.title || n.id}\nStatus: ${statusStr}\nWorker: ${n.worker || '—'}` }),
    ]);
    g.addEventListener('click', () => onNodeClick(n));
    g.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        onNodeClick(n);
      }
    });
    return g;
  });

  const defs = svgEl('defs', null, [
    svgEl('marker', { id: 'dag-arrow', viewBox: '0 0 10 10', refX: 8, refY: 5, markerWidth: 6, markerHeight: 6, orient: 'auto-start-reverse' }, [
      svgEl('path', { d: 'M 0 1 L 10 5 L 0 9 z', fill: 'var(--ink-4)' }),
    ]),
  ]);

  return el('div', { class: 'dag-wrap' }, [
    svgEl('svg', { viewBox: `0 0 ${width} ${height}`, width, height, class: 'dag-svg', role: 'img', 'aria-label': 'Session execution DAG' }, [
      defs,
      ...edgeEls,
      ...nodeEls,
    ]),
  ]);
}

export async function mount(root, ctx, initialParam = '') {
  let selectedId = initialParam || (ctx.state.sessions[0]?.id || '');
  let activeTab = 'waterfall';
  let searchQuery = '';
  let statusFilter = '';
  let ledgerFilter = '';

  let waterfallData = null;
  let graphData = null;
  let replayEvents = null;
  let checkpointsData = null;
  let checkpointsLoading = false;
  let checkpointsError = '';
  let detailLoading = false;
  let exportingSnapshot = false;
  let cancellingIds = new Set();

  // Live Director Steer bar state
  let steerNote = '';
  let steerBusy = false;
  let steerStatus = null;

  const submitSteer = async ({ note = '', pauseAfterWave = false } = {}) => {
    if (!selectedId || steerBusy) return;
    const trimmed = String(note || '').trim();
    if (!trimmed && !pauseAfterWave) {
      toast('Enter a steering note or click Pause After Wave', 'warn', 2600);
      return;
    }
    const targetId = selectedId;
    steerBusy = true;
    renderDetail(true);
    try {
      await api.sessionSteer(targetId, {
        note: trimmed || undefined,
        pause_after_wave: pauseAfterWave || undefined,
      });
      if (targetId !== selectedId) return;
      if (trimmed) steerNote = '';
      const timeLabel = new Date().toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
      if (pauseAfterWave && trimmed) {
        steerStatus = { tone: 'warn', text: `Steer + pause queued · ${timeLabel}` };
        toast('Steering note and pause-after-wave queued', 'warn', 3200);
      } else if (pauseAfterWave) {
        steerStatus = { tone: 'warn', text: `Pause after wave requested · ${timeLabel}` };
        toast('Pause after current wave requested', 'warn', 3200);
      } else {
        steerStatus = { tone: 'ok', text: `Steer note queued · ${timeLabel}` };
        toast('Steering note queued for next wave', 'ok', 2800);
      }
    } catch (err) {
      if (targetId !== selectedId) return;
      const msg = extractErrMessage(err, 'Could not send steering command');
      steerStatus = { tone: 'hot', text: `Failed: ${msg}` };
      toast(`Steer failed: ${msg}`, 'err', 3800);
    } finally {
      steerBusy = false;
      if (targetId === selectedId) renderDetail(true);
    }
  };

  const exportSnapshot = async () => {
    if (!selectedId || exportingSnapshot) return;
    exportingSnapshot = true;
    renderDetail(true);
    const id = selectedId;
    try {
      const wf = waterfallData || await api.waterfall(id);
      const [graph, ledger] = await Promise.all([
        graphData ? Promise.resolve(graphData) : api.graph(id).catch(() => null),
        wf?.ledger ? Promise.resolve(wf.ledger) : api.ledgerVerify(id).catch(() => null),
      ]);
      if (id === selectedId) {
        if (!waterfallData && wf) waterfallData = wf;
        if (!graphData && graph) graphData = graph;
      }
      const sess = wf?.session || (ctx.state.sessions || []).find((s) => s.id === id) || { id };
      const filename = downloadAuditSnapshot({ session: sess, waterfall: wf, graph, ledger });
      toast(`Exported ${filename}`, 'ok', 3000);
    } catch (err) {
      toast(`Snapshot export failed: ${err?.message || 'error'}`, 'err');
    } finally {
      exportingSnapshot = false;
      if (id === selectedId) renderDetail(true);
    }
  };

  // Compare tab state
  let compareIdA = selectedId;
  let compareIdB = '';
  let compareDataA = null;
  let compareDataB = null;
  let compareLoading = false;
  let compareError = '';

  const isRunActive = (id) => Boolean(id && (ctx.state.activeRuns || []).some((r) => r.session_id === id));

  const cancelRun = async (id) => {
    if (!id || cancellingIds.has(id)) return;
    cancellingIds.add(id);
    renderDetail(false);
    try {
      const res = await api.runCancel(id);
      toast(`Cancellation requested (${res.status || 'cancelling'})`, 'warn');
      await Promise.all([
        ctx.refreshActiveRuns?.(),
        ctx.refreshBase?.(),
      ]);
    } catch (err) {
      toast(`Cancel failed: ${err?.message || 'error'}`, 'err');
    } finally {
      cancellingIds.delete(id);
      renderList();
      renderDetail(false);
    }
  };

  const loadCheckpoints = async (id) => {
    if (!id) return;
    checkpointsLoading = true;
    checkpointsError = '';
    try {
      const res = await api.sessionCheckpoints(id);
      if (id !== selectedId) return;
      checkpointsData = Array.isArray(res?.checkpoints) ? res.checkpoints : [];
    } catch (err) {
      if (id !== selectedId) return;
      checkpointsData = null;
      checkpointsError = err?.message || 'Could not load checkpoints.';
    } finally {
      if (id === selectedId) {
        checkpointsLoading = false;
        if (activeTab === 'checkpoints') renderDetailBody(false);
      }
    }
  };

  const loadCompare = async () => {
    if (!compareIdA && selectedId) compareIdA = selectedId;
    if (!compareIdB) {
      const other = (ctx.state.sessions || []).find((s) => s.id !== compareIdA);
      if (other) compareIdB = other.id;
    }
    if (!compareIdA || !compareIdB) {
      compareDataA = null;
      compareDataB = null;
      return;
    }
    compareLoading = true;
    compareError = '';
    if (activeTab === 'compare') renderDetailBody(false);
    try {
      const [a, b] = await Promise.all([
        api.waterfall(compareIdA),
        api.waterfall(compareIdB),
      ]);
      compareDataA = a;
      compareDataB = b;
    } catch (err) {
      compareError = err?.message || 'Could not load sessions for comparison.';
    } finally {
      compareLoading = false;
      if (activeTab === 'compare') renderDetailBody(false);
    }
  };

  // Transcript ring buffer state (O(1) incremental DOM append)
  let transcript = [];
  let followLive = true;
  let kindFilter = 'all';
  let transcriptFeedEl = null;
  let transcriptCountEl = null;
  let transcriptChipsHost = null;
  let transcriptFollowBtn = null;
  let transcriptEmptyVisible = false;
  const seenTranscriptKinds = new Set();

  // DAG live-patch state
  let dagWrapEl = null;
  let dagRenderedSig = '';

  // Replay state
  let replayIdx = 0;
  let replayPlaying = false;
  let replaySpeed = 1;
  let replayTimer = null;

  const stopReplay = () => {
    replayPlaying = false;
    if (replayTimer) {
      clearInterval(replayTimer);
      replayTimer = null;
    }
  };

  const getFilteredSessions = () => {
    const q = searchQuery.trim().toLowerCase();
    return (ctx.state.sessions || []).filter((s) => {
      if (statusFilter && String(s.status || '').toLowerCase() !== statusFilter) return false;
      if (ledgerFilter && String(s.ledger_status || 'unchained').toLowerCase() !== ledgerFilter) return false;
      if (q) {
        const hay = `${s.id} ${s.goal || ''} ${s.worker || ''} ${s.mode_name || ''} ${s.principal || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  };

  const openForkDrawer = (subtaskId = '') => {
    if (!selectedId) return;
    const sess = waterfallData?.session || (ctx.state.sessions || []).find((s) => s.id === selectedId) || {};
    const spans = Array.isArray(waterfallData?.spans) ? waterfallData.spans : [];
    const matchedInitial = subtaskId
      ? spans.find((sp) => sp.id === subtaskId || sp.spec_id === subtaskId)
      : null;

    const subtaskSel = el('select', { class: 'select', 'aria-label': 'Fork through subtask' }, [
      el('option', { value: '', text: 'All completed subtasks (default)', selected: !subtaskId }),
      ...spans.map((sp, idx) => {
        const key = sp.spec_id || shortID(sp.id);
        const label = `#${(sp.ord ?? idx) + 1} · ${key} — ${sp.title || shortID(sp.id)} (${sp.status || 'unknown'})`;
        return el('option', {
          value: sp.id,
          text: label,
          selected: Boolean(matchedInitial && matchedInitial.id === sp.id),
        });
      }),
    ]);

    const goalInput = el('textarea', {
      class: 'textarea',
      value: sess.goal || '',
      placeholder: 'Keep original goal to reuse preserved subtasks and re-run remaining DAG nodes, or edit to replan…',
    });
    const workers = [...new Set([
      ...(ctx.state.providers || []).filter((p) => p.available).map((p) => p.name),
      ...(ctx.state.providers || []).map((p) => p.name),
      sess.worker || 'uta',
    ])];
    const workerSel = el('select', { class: 'select' }, workers.map((w) =>
      el('option', { value: w, text: w, selected: w === sess.worker })
    ));
    const dryRunCheck = el('input', { type: 'checkbox' });
    const execCheck = el('input', { type: 'checkbox' });
    const resultBox = el('div', { class: 'mt-3' });
    const submitBtn = el('button', { type: 'button', class: 'btn btn-primary', text: 'Create Fork' });
    const scopeBadge = el('span', { class: 'badge' });

    const syncScopeBadge = () => {
      const chosenVal = spans.length ? subtaskSel.value : subtaskId;
      const chosenSpan = chosenVal ? spans.find((sp) => sp.id === chosenVal || sp.spec_id === chosenVal) : null;
      if (chosenSpan) {
        scopeBadge.className = 'badge badge-info';
        scopeBadge.textContent = `through ${chosenSpan.spec_id || shortID(chosenSpan.id)}`;
      } else if (chosenVal) {
        scopeBadge.className = 'badge badge-info';
        scopeBadge.textContent = `through ${shortID(chosenVal)}`;
      } else {
        scopeBadge.className = 'badge';
        scopeBadge.textContent = 'all completed subtasks';
      }
    };
    syncScopeBadge();
    subtaskSel.addEventListener('change', syncScopeBadge);

    const syncButtons = () => {
      const isDry = dryRunCheck.checked;
      execCheck.disabled = isDry;
      submitBtn.textContent = isDry ? 'Preview Fork' : 'Create Fork';
    };
    dryRunCheck.addEventListener('change', syncButtons);

    const renderPreviewRows = (items, tone, tagLabel) => el('div', { class: 'fork-preview-list' }, items.map((item) => {
      const idText = item.spec_id || item.id || '—';
      const titleText = item.title || idText;
      const metaParts = [item.worker || '—'];
      if (Array.isArray(item.needs) && item.needs.length) metaParts.push(`needs: ${item.needs.join(', ')}`);
      if (Array.isArray(item.prior_needs) && item.prior_needs.length) metaParts.push(`reuses: ${item.prior_needs.join(', ')}`);
      return el('div', { class: 'fork-preview-row' }, [
        el('div', { class: 'fork-preview-row-main' }, [
          el('div', { class: 'flex items-center gap-2 wrap' }, [
            el('span', { class: 'mono text-xs text-accent', text: String(idText) }),
            el('span', { class: 'text-sm', text: String(titleText) }),
          ]),
          el('div', { class: 'mono text-xs muted', text: metaParts.join(' · ') }),
        ]),
        badge(tagLabel, tone),
      ]);
    }));

    submitBtn.addEventListener('click', async () => {
      const isDryRun = dryRunCheck.checked;
      submitBtn.disabled = true;
      submitBtn.textContent = isDryRun ? 'Previewing…' : 'Forking…';
      try {
        const chosenVal = spans.length ? subtaskSel.value : subtaskId;
        const chosenSpan = chosenVal ? spans.find((sp) => sp.id === chosenVal || sp.spec_id === chosenVal) : null;
        const payload = {
          session_id: selectedId,
          goal: goalInput.value.trim(),
          worker: workerSel.value,
          dry_run: isDryRun,
        };
        if (chosenSpan) {
          payload.subtask_id = chosenSpan.id;
          payload.through_spec_id = chosenSpan.spec_id || chosenSpan.id;
        } else if (chosenVal) {
          payload.subtask_id = chosenVal;
          payload.through_spec_id = chosenVal;
        }
        if (!isDryRun) {
          payload.execute = execCheck.checked;
        }

        const res = await api.fork(payload);

        if (isDryRun) {
          const preserved = Array.isArray(res.preserved_subtasks)
            ? res.preserved_subtasks
            : (Array.isArray(res.reused_subtasks) ? res.reused_subtasks : []);
          const preservedKeys = new Set();
          for (const p of preserved) {
            if (p?.spec_id) preservedKeys.add(String(p.spec_id));
            if (p?.id) preservedKeys.add(String(p.id));
          }
          let rerun = null;
          if (Array.isArray(res.rerun_subtasks)) {
            rerun = res.rerun_subtasks;
          } else if (Array.isArray(res.rerun_specs)) {
            rerun = res.rerun_specs;
          } else {
            rerun = spans
              .filter((sp) => !preservedKeys.has(String(sp.spec_id || '')) && !preservedKeys.has(String(sp.id || '')))
              .map((sp) => ({
                spec_id: sp.spec_id || shortID(sp.id),
                id: sp.id,
                title: sp.title || shortID(sp.id),
                worker: sp.worker || '—',
              }));
          }

          const effectiveGoal = res.rerun_goal || res.goal || goalInput.value.trim() || sess.goal || '';
          const goalChanged = Boolean(goalInput.value.trim() && sess.goal && goalInput.value.trim() !== String(sess.goal).trim());

          replace(resultBox, el('div', { class: 'fork-preview' }, [
            el('div', { class: 'fork-preview-head' }, [
              badge('dry-run preview', 'accent'),
              badge(`reuse ${preserved.length}`, 'ok'),
              badge(`re-run ${rerun.length}`, rerun.length ? 'warn' : 'default'),
              res.worker ? badge(res.worker, 'info') : null,
              res.through_spec_id ? badge(`through ${res.through_spec_id}`, 'default') : null,
            ]),
            effectiveGoal ? el('div', { class: 'fork-preview-goal' }, [
              el('span', { class: 'mono text-xs muted', text: 'EFFECTIVE GOAL: ' }),
              el('span', { class: 'text-xs', text: effectiveGoal }),
            ]) : null,
            el('div', { class: 'fork-preview-section' }, [
              el('div', { class: 'fork-preview-title mono text-xs text-mint', text: `REUSED SUBTASKS (${preserved.length})` }),
              preserved.length
                ? renderPreviewRows(preserved, 'ok', 'reused')
                : el('div', { class: 'text-xs muted', text: 'No completed subtasks will be reused (fresh start).' }),
            ]),
            el('div', { class: 'fork-preview-section' }, [
              el('div', { class: 'fork-preview-title mono text-xs text-warn', text: `RE-RUN SUBTASKS (${rerun.length})` }),
              goalChanged && !Array.isArray(res.rerun_subtasks) && !Array.isArray(res.rerun_specs) && rerun.length
                ? el('div', { class: 'text-xs muted', text: 'Goal edited — the Director will replan remaining work rather than re-running old specs verbatim.' })
                : null,
              rerun.length
                ? renderPreviewRows(rerun, 'warn', 're-run')
                : el('div', {
                  class: 'text-xs muted',
                  text: goalChanged
                    ? 'Goal changed — the Director will plan fresh subtasks building on reused outcomes.'
                    : 'All recorded subtasks are already preserved.',
                }),
            ]),
          ]));
          toast(`Dry-run preview: ${preserved.length} reused, ${rerun.length} to re-run`, 'ok', 2800);
          return;
        }

        const statusLabel = res.status || (res.accepted ? 'accepted' : 'ok');
        const recoveredCount = res.recovered_subtasks ?? (Array.isArray(res.preserved_subtasks) ? res.preserved_subtasks.length : 0);
        const parentRef = res.forked_from || res.parent_session_id || '';
        toast(`Fork created (${statusLabel})`, 'ok');
        const nodes = [
          el('div', { class: 'flex items-center gap-2 mb-2 wrap' }, [
            badge(statusLabel),
            el('span', { class: 'mono text-xs muted', text: `recovered ${recoveredCount} subtask(s)` }),
          ]),
        ];
        if (parentRef) {
          nodes.push(el('div', { class: 'mono text-xs muted mb-2', text: `lineage: ${shortID(parentRef)} → ${shortID(res.session_id || 'pending')}` }));
        }
        if (res.resume_cmd) {
          nodes.push(el('div', { class: 'flex items-center gap-2 mt-2' }, [
            el('pre', { class: 'code-block', text: res.resume_cmd }),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy',
              onClick: () => copyText(res.resume_cmd, 'Resume command copied'),
            }),
          ]));
        }
        if (res.session_id) {
          nodes.push(el('button', {
            type: 'button',
            class: 'btn btn-sm btn-mint mt-3',
            text: 'Inspect forked session →',
            onClick: () => {
              closeDrawer();
              ctx.navigate(`sessions/${res.session_id}`);
            },
          }));
        }
        replace(resultBox, ...nodes);
        await ctx.refreshBase();
        renderList();
      } catch (err) {
        toast(`Fork failed: ${extractErrMessage(err, 'error')}`, 'err');
      } finally {
        submitBtn.disabled = false;
        syncButtons();
      }
    });

    openDrawer({
      eyebrow: 'COUNTERFACTUAL FORK',
      title: `Fork ${shortID(selectedId)}`,
      body: el('div', null, [
        el('div', { class: 'mb-3 flex items-center gap-2 wrap' }, [
          badge(`parent ${shortID(selectedId)}`, 'accent'),
          scopeBadge,
        ]),
        spans.length ? el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Preserve Through Subtask' }),
          subtaskSel,
        ]) : null,
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Forked Goal' }),
          goalInput,
          el('span', { class: 'field-hint', text: 'Keep the original goal to re-run remaining DAG subtasks, or edit to replan.' }),
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Worker Provider' }),
          workerSel,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'check-row' }, [
            dryRunCheck,
            el('span', { text: 'Dry run preview (inspect reused vs re-run subtasks without creating a fork)' }),
          ]),
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'check-row' }, [
            execCheck,
            el('span', { text: 'Execute immediately via Supervisor (otherwise create pending session)' }),
          ]),
        ]),
        submitBtn,
        resultBox,
      ]),
    });
  };

  const listContainer = el('div', { class: 'session-list' });
  const detailContainer = el('div', { class: 'session-detail' });

  const renderList = () => {
    const filtered = getFilteredSessions();
    if (!filtered.length) {
      replace(listContainer, el('div', { class: 'panel-body muted text-sm', text: 'No sessions match the current filters.' }));
      return;
    }
    replace(listContainer, ...filtered.map((s) =>
      el('button', {
        type: 'button',
        class: `session-item${s.id === selectedId ? ' is-selected' : ''}`,
        onClick: () => selectSession(s.id, true),
      }, [
        el('div', { class: 'session-item-top' }, [
          el('span', { class: 'mono text-xs text-accent', text: shortID(s.id) }),
          el('div', { class: 'flex items-center gap-1' }, [
            isRunActive(s.id) ? badge('live', 'mint') : null,
            badge(s.status),
          ]),
        ]),
        el('div', { class: 'session-item-goal', text: s.goal || '(untitled session)' }),
        el('div', { class: 'session-item-meta' }, [
          el('span', { text: s.worker || '—' }),
          badge(s.ledger_status || 'unchained'),
          el('span', { text: fmtRelativeTime(s.created_at) }),
        ]),
      ])
    ));
  };

  const buildTranscriptRow = (ev) => el('div', {
    class: 'tr-row',
    onClick: () => openEventDrawer(ev, `${ev.kind} · seq ${ev.seq}`),
  }, [
    el('span', { class: 'tr-seq', text: `#${ev.seq ?? ev.id ?? '—'}` }),
    el('span', { class: 'tr-kind', text: ev.kind || 'event' }),
    el('span', { class: 'tr-text', text: summarizePayload(ev) }),
  ]);

  const buildKindChip = (k) => el('button', {
    type: 'button',
    class: `filter-chip${kindFilter === k ? ' is-active' : ''}`,
    dataset: { kind: k },
    text: k,
    onClick: () => {
      kindFilter = k;
      renderTranscriptRows();
    },
  });

  const syncFollowButton = () => {
    if (!transcriptFollowBtn) return;
    transcriptFollowBtn.className = `btn btn-sm${followLive ? ' btn-mint' : ''}`;
    transcriptFollowBtn.textContent = followLive ? 'Follow: ON (F)' : 'Follow: PAUSED (F)';
  };

  const renderTranscriptRows = () => {
    if (!transcriptFeedEl) return;
    const prevScroll = transcriptFeedEl.scrollTop;
    seenTranscriptKinds.clear();
    seenTranscriptKinds.add('all');
    for (const ev of transcript) {
      if (ev?.kind) seenTranscriptKinds.add(ev.kind);
    }
    if (transcriptCountEl) {
      transcriptCountEl.textContent = `${transcript.length}/${MAX_TRANSCRIPT} ring`;
    }
    if (transcriptChipsHost) {
      replace(transcriptChipsHost, ...[...seenTranscriptKinds].map((k) => buildKindChip(k)));
    }
    const items = kindFilter === 'all' ? transcript : transcript.filter((e) => e.kind === kindFilter);
    if (!items.length) {
      transcriptEmptyVisible = true;
      replace(transcriptFeedEl, el('div', { class: 'panel-body muted text-xs', text: 'No transcript events matching filter.' }));
      return;
    }
    transcriptEmptyVisible = false;
    replace(transcriptFeedEl, ...items.map((ev) => buildTranscriptRow(ev)));
    if (followLive) transcriptFeedEl.scrollTop = transcriptFeedEl.scrollHeight;
    else transcriptFeedEl.scrollTop = prevScroll;
  };

  // O(1) incremental DOM append for incoming SSE transcript events (capped at MAX_TRANSCRIPT)
  const appendTranscriptEvent = (ev) => {
    if (!transcriptFeedEl || !transcriptFeedEl.isConnected) return;
    if (transcriptCountEl) {
      transcriptCountEl.textContent = `${transcript.length}/${MAX_TRANSCRIPT} ring`;
    }
    if (ev?.kind && !seenTranscriptKinds.has(ev.kind)) {
      seenTranscriptKinds.add(ev.kind);
      if (transcriptChipsHost) {
        transcriptChipsHost.appendChild(buildKindChip(ev.kind));
      }
    }
    if (kindFilter !== 'all' && ev?.kind !== kindFilter) return;
    if (transcriptEmptyVisible) {
      clear(transcriptFeedEl);
      transcriptEmptyVisible = false;
    }
    transcriptFeedEl.appendChild(buildTranscriptRow(ev));
    while (transcriptFeedEl.childElementCount > MAX_TRANSCRIPT) {
      transcriptFeedEl.removeChild(transcriptFeedEl.firstElementChild);
    }
    if (followLive) {
      transcriptFeedEl.scrollTop = transcriptFeedEl.scrollHeight;
    }
  };

  const patchDAGNode = (subtaskId, newStatus, worker = '') => {
    if (!subtaskId || !newStatus || !graphData || !Array.isArray(graphData.nodes)) return;
    const node = graphData.nodes.find((n) => n.id === subtaskId || n.spec_id === subtaskId);
    if (!node) return;
    node.status = newStatus;
    if (worker) node.worker = worker;
    if (!dagWrapEl || !dagWrapEl.isConnected) return;
    const targetNodes = dagWrapEl.querySelectorAll('.dag-node');
    for (const g of targetNodes) {
      if (g.getAttribute('data-node-id') === String(node.id) || (node.spec_id && g.getAttribute('data-spec-id') === String(node.spec_id))) {
        applyDAGNodePatch(g, node);
        break;
      }
    }
  };

  const refreshDAGInPlace = debounce(async () => {
    if (!selectedId || activeTab !== 'dag') return;
    const targetId = selectedId;
    try {
      const nextGraph = await api.graph(targetId);
      if (targetId !== selectedId || activeTab !== 'dag') return;
      const nextSig = dagTopologySignature(nextGraph);
      if (dagWrapEl && dagWrapEl.isConnected && nextSig && nextSig === dagRenderedSig) {
        graphData = nextGraph;
        const byId = new Map((nextGraph.nodes || []).map((n) => [String(n.id), n]));
        dagWrapEl.querySelectorAll('.dag-node').forEach((g) => {
          const id = g.getAttribute('data-node-id');
          const fresh = byId.get(id);
          if (fresh) applyDAGNodePatch(g, fresh);
        });
      } else {
        graphData = nextGraph;
        renderDetailBody(true);
      }
    } catch {
      // keep last rendered DAG on transient refresh error
    }
  }, 400);

  const renderDetailBody = (preserveScroll = false) => {
    const bodyHost = detailContainer.querySelector('[data-role="detail-body"]');
    if (!bodyHost) return;

    const prevWfEl = bodyHost.querySelector('.wf-list');
    const prevWfScroll = preserveScroll && prevWfEl ? prevWfEl.scrollTop : 0;
    const prevDagEl = bodyHost.querySelector('.dag-wrap');
    const prevDagScrollLeft = preserveScroll && prevDagEl ? prevDagEl.scrollLeft : 0;
    const prevDagScrollTop = preserveScroll && prevDagEl ? prevDagEl.scrollTop : 0;
    const prevTrEl = bodyHost.querySelector('.transcript-feed');
    const prevTrScroll = preserveScroll && prevTrEl ? prevTrEl.scrollTop : 0;

    if (detailLoading && !waterfallData) {
      replace(bodyHost, loadingState('Loading session details…'));
      return;
    }
    if (!selectedId) {
      replace(bodyHost, emptyState('Select a session', 'Choose a run from the list to inspect its DAG, waterfall, transcript, and replay timeline.'));
      return;
    }

    if (activeTab === 'checkpoints') {
      if (checkpointsLoading) {
        replace(bodyHost, loadingState('Loading file checkpoints…'));
        return;
      }
      if (checkpointsError) {
        replace(bodyHost, el('div', { class: 'diag-banner is-err' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: checkpointsError }),
        ]));
        return;
      }
      if (checkpointsData === null) {
        loadCheckpoints(selectedId);
        replace(bodyHost, loadingState('Loading file checkpoints…'));
        return;
      }
      if (!checkpointsData.length) {
        replace(bodyHost, emptyState('No file checkpoints', 'Pre-change workspace snapshots appear here when tool calls modify files.'));
        return;
      }
      replace(bodyHost, el('div', { class: 'table-wrap checkpoint-list' }, [
        el('table', { class: 'table' }, [
          el('thead', null, [
            el('tr', null, [
              el('th', { text: 'Seq' }),
              el('th', { text: 'Tool' }),
              el('th', { text: 'Path' }),
              el('th', { text: 'State' }),
              el('th', { text: 'Snapshot Ref' }),
              el('th', { text: 'Time' }),
            ]),
          ]),
          el('tbody', null, checkpointsData.map((cp) => {
            const seq = cp.seq ?? cp.Seq ?? '—';
            const tool = cp.tool ?? cp.Tool ?? '—';
            const path = cp.path ?? cp.Path ?? '—';
            const existed = cp.existed ?? cp.Existed;
            const ref = cp.before_ref ?? cp.BeforeRef ?? '';
            const ts = cp.ts ?? cp.Ts ?? '';
            return el('tr', null, [
              el('td', { class: 'mono text-xs', text: `#${seq}` }),
              el('td', null, [badge(tool, 'accent')]),
              el('td', { class: 'mono text-xs cell-primary', text: path }),
              el('td', null, [badge(existed ? 'existed' : 'created', existed ? 'info' : 'ok')]),
              el('td', null, [
                ref ? el('div', { class: 'flex items-center gap-1' }, [
                  el('span', {
                    class: 'mono text-xs muted',
                    title: ref,
                    text: (() => {
                      const s = String(ref);
                      if (s.length <= 20) return s;
                      const slash = s.lastIndexOf('/');
                      if (slash !== -1 && s.length - slash - 1 >= 8) {
                        const tail = s.slice(slash + 1);
                        const shownTail = tail.length > 12 ? `${tail.slice(0, 12)}…` : tail;
                        const prefix = s.slice(0, Math.min(slash, 6));
                        return `${prefix}…/${shownTail}`;
                      }
                      return `${s.slice(0, 6)}…${s.slice(-10)}`;
                    })(),
                  }),
                  el('button', {
                    type: 'button',
                    class: 'btn btn-ghost btn-sm',
                    text: 'Copy',
                    onClick: () => copyText(ref, 'Snapshot ref copied'),
                  }),
                ]) : el('span', { class: 'muted mono text-xs', text: '—' }),
              ]),
              el('td', { class: 'mono text-xs muted', text: ts ? fmtRelativeTime(ts) : '—' }),
            ]);
          })),
        ]),
      ]));
      return;
    }

    if (activeTab === 'compare') {
      const sessions = ctx.state.sessions || [];
      if (sessions.length < 2) {
        replace(bodyHost, emptyState('Need 2 sessions to compare', 'Launch or wait for a second session to compare duration, tokens, USD, status, and subtask counts side by side.'));
        return;
      }
      if (!compareIdA) compareIdA = selectedId || sessions[0].id;
      if (!compareIdB || compareIdB === compareIdA) {
        const alt = sessions.find((s) => s.id !== compareIdA);
        if (alt) compareIdB = alt.id;
      }
      const selA = el('select', { class: 'select' }, sessions.map((s) =>
        el('option', { value: s.id, text: `${shortID(s.id)} · ${(s.goal || '(untitled)').slice(0, 42)}`, selected: s.id === compareIdA })
      ));
      const selB = el('select', { class: 'select' }, sessions.map((s) =>
        el('option', { value: s.id, text: `${shortID(s.id)} · ${(s.goal || '(untitled)').slice(0, 42)}`, selected: s.id === compareIdB })
      ));
      selA.addEventListener('change', () => { compareIdA = selA.value; loadCompare(); });
      selB.addEventListener('change', () => { compareIdB = selB.value; loadCompare(); });

      const summarize = (wf, fallbackId) => {
        const s = wf?.session || sessions.find((item) => item.id === fallbackId) || {};
        const spans = Array.isArray(wf?.spans) ? wf.spans : [];
        const tokensIn = spans.reduce((acc, sp) => acc + (Number(sp.tokens_in) || 0), 0);
        const tokensOut = spans.reduce((acc, sp) => acc + (Number(sp.tokens_out) || 0), 0);
        const usdCents = spans.reduce((acc, sp) => acc + (Number(sp.usd_cents) || 0), 0);
        const durMs = Number(s.duration_ms) || spans.reduce((acc, sp) => Math.max(acc, (Number(sp.offset_ms) || 0) + (Number(sp.duration_ms) || 0)), 0);
        return {
          id: s.id || fallbackId,
          goal: s.goal || '(untitled)',
          status: s.status || 'unknown',
          worker: s.worker || '—',
          mode: s.mode_name || '—',
          ledger: wf?.ledger?.status || s.ledger_status || 'unchained',
          duration_ms: durMs,
          tokens_in: tokensIn,
          tokens_out: tokensOut,
          tokens_total: tokensIn + tokensOut,
          usd_cents: usdCents,
          subtasks: spans.length,
        };
      };

      const selectors = el('div', { class: 'compare-selectors mb-3' }, [
        el('div', { class: 'field mb-0' }, [el('label', { class: 'field-label', text: 'Run A' }), selA]),
        el('div', { class: 'field mb-0' }, [el('label', { class: 'field-label', text: 'Run B' }), selB]),
        el('button', { type: 'button', class: 'btn btn-sm', text: 'Swap', onClick: () => { const tmp = compareIdA; compareIdA = compareIdB; compareIdB = tmp; loadCompare(); } }),
      ]);

      if (compareLoading) {
        replace(bodyHost, selectors, loadingState('Comparing runs…'));
        return;
      }
      if (compareError) {
        replace(bodyHost, selectors, el('div', { class: 'diag-banner is-err' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: compareError }),
        ]));
        return;
      }
      if (!compareDataA || !compareDataB) {
        loadCompare();
        replace(bodyHost, selectors, loadingState('Comparing runs…'));
        return;
      }

      const a = summarize(compareDataA, compareIdA);
      const b = summarize(compareDataB, compareIdB);
      const fmtDelta = (valA, valB, formatter) => {
        const diff = valB - valA;
        if (diff === 0) return { text: '0 (even)', cls: 'muted' };
        return { text: `${diff > 0 ? '+' : '-'}${formatter(Math.abs(diff))}`, cls: diff > 0 ? 'text-warn' : 'text-mint' };
      };
      const dDur = fmtDelta(a.duration_ms, b.duration_ms, fmtDuration);
      const dTok = fmtDelta(a.tokens_total, b.tokens_total, fmtTokens);
      const dUsd = fmtDelta(a.usd_cents, b.usd_cents, fmtUSD);
      const dSub = fmtDelta(a.subtasks, b.subtasks, (n) => `${n}`);

      const row = (label, nodeA, nodeB, delta = null) => el('div', { class: 'compare-row' }, [
        el('div', { class: 'compare-metric mono text-xs muted', text: label }),
        el('div', { class: 'compare-val' }, [nodeA]),
        el('div', { class: 'compare-val' }, [nodeB]),
        el('div', { class: `compare-delta mono text-xs ${delta ? delta.cls : 'muted'}`, text: delta ? delta.text : '—' }),
      ]);

      replace(bodyHost, selectors, el('div', { class: 'compare-grid' }, [
        el('div', { class: 'compare-row compare-head' }, [
          el('div', { class: 'compare-metric mono text-xs muted', text: 'Metric' }),
          el('div', { class: 'compare-col-head' }, [
            el('span', { class: 'mono text-xs text-accent', text: `A · ${shortID(a.id)}` }),
            el('div', { class: 'text-xs muted truncate', text: a.goal }),
          ]),
          el('div', { class: 'compare-col-head' }, [
            el('span', { class: 'mono text-xs text-accent', text: `B · ${shortID(b.id)}` }),
            el('div', { class: 'text-xs muted truncate', text: b.goal }),
          ]),
          el('div', { class: 'compare-metric mono text-xs muted', text: 'Δ (B−A)' }),
        ]),
        row('Status', badge(a.status), badge(b.status)),
        row('Duration', el('span', { class: 'mono', text: fmtDuration(a.duration_ms) }), el('span', { class: 'mono', text: fmtDuration(b.duration_ms) }), dDur),
        row('Tokens (total)', el('span', { class: 'mono', text: `${fmtTokens(a.tokens_total)} (${fmtTokens(a.tokens_in)}/${fmtTokens(a.tokens_out)})` }), el('span', { class: 'mono', text: `${fmtTokens(b.tokens_total)} (${fmtTokens(b.tokens_in)}/${fmtTokens(b.tokens_out)})` }), dTok),
        row('Cost (USD)', el('span', { class: 'mono', text: fmtUSD(a.usd_cents) }), el('span', { class: 'mono', text: fmtUSD(b.usd_cents) }), dUsd),
        row('Subtasks', el('span', { class: 'mono', text: String(a.subtasks) }), el('span', { class: 'mono', text: String(b.subtasks) }), dSub),
        row('Worker', el('span', { class: 'mono text-xs', text: a.worker }), el('span', { class: 'mono text-xs', text: b.worker })),
        row('Mode', el('span', { class: 'mono text-xs', text: a.mode }), el('span', { class: 'mono text-xs', text: b.mode })),
        row('Ledger', badge(a.ledger), badge(b.ledger)),
      ]));
      return;
    }

    if (activeTab === 'dag') {
      if (!graphData) {
        dagWrapEl = null;
        dagRenderedSig = '';
        replace(bodyHost, loadingState('Loading DAG topology…'));
        const targetId = selectedId;
        api.graph(targetId).then((g) => {
          if (targetId !== selectedId) return;
          graphData = g;
          if (activeTab === 'dag') renderDetailBody(false);
        }).catch((err) => {
          if (targetId === selectedId && activeTab === 'dag') {
            replace(bodyHost, emptyState('DAG unavailable', err.message));
          }
        });
        return;
      }
      const dagNode = buildDAGSvg(graphData, (node) => {
        const freshNode = (graphData?.nodes || []).find((n) => n.id === node.id) || node;
        const span = (waterfallData?.spans || []).find((sp) => sp.id === freshNode.id);
        if (span) openSpanDrawer(span, openForkDrawer);
        else openEventDrawer({ kind: 'node', seq: freshNode.ord, payload: freshNode }, freshNode.title || shortID(freshNode.id));
      });
      dagWrapEl = dagNode.classList?.contains('dag-wrap') ? dagNode : null;
      dagRenderedSig = dagWrapEl ? dagTopologySignature(graphData) : '';
      replace(bodyHost, dagNode);
      if (preserveScroll && dagWrapEl) {
        dagWrapEl.scrollLeft = prevDagScrollLeft;
        dagWrapEl.scrollTop = prevDagScrollTop;
      }
      return;
    }

    if (activeTab === 'waterfall') {
      const spans = Array.isArray(waterfallData?.spans) ? waterfallData.spans : [];
      if (!spans.length) {
        replace(bodyHost, emptyState('No spans yet', 'Subtask spans appear here as the session plans and executes.'));
        return;
      }
      const list = el('div', { class: 'wf-list' }, spans.map((sp) => {
        const offset = Math.max(0, Math.min(98, Number(sp.offset_pct) || 0));
        const width = Math.max(2, Math.min(100 - offset, Number(sp.width_pct) || 4));
        const fill = statusColorVar(sp.status);
        const isErr = statusTone(sp.status) === 'hot';
        return el('div', {
          class: `wf-row${isErr ? ' is-error' : ''}`,
          onClick: () => openSpanDrawer(sp, openForkDrawer),
        }, [
          el('div', { class: 'wf-row-head' }, [
            el('div', { class: 'wf-row-title' }, [
              el('span', { class: 'mono text-xs muted', text: `#${(sp.ord ?? 0) + 1}` }),
              el('span', { text: sp.title || shortID(sp.id) }),
              badge(sp.status),
            ]),
            el('div', { class: 'wf-row-stats' }, [
              el('span', { text: sp.worker || '—' }),
              el('span', { text: fmtDuration(sp.duration_ms) }),
              el('span', { text: `${fmtTokens((sp.tokens_in || 0) + (sp.tokens_out || 0))} tok` }),
              el('span', { text: fmtUSD(sp.usd_cents) }),
            ]),
          ]),
          svgEl('svg', { viewBox: '0 0 100 10', preserveAspectRatio: 'none', class: 'wf-track-svg', 'aria-hidden': 'true' }, [
            svgEl('rect', { x: offset.toFixed(2), y: 1, width: width.toFixed(2), height: 8, rx: 1.5, fill }),
          ]),
        ]);
      }));
      replace(bodyHost, list);
      if (preserveScroll && prevWfScroll) list.scrollTop = prevWfScroll;
      return;
    }

    if (activeTab === 'transcript') {
      transcriptFollowBtn = el('button', {
        type: 'button',
        class: `btn btn-sm${followLive ? ' btn-mint' : ''}`,
        text: followLive ? 'Follow: ON (F)' : 'Follow: PAUSED (F)',
        onClick: () => {
          followLive = !followLive;
          syncFollowButton();
          if (followLive && transcriptFeedEl) transcriptFeedEl.scrollTop = transcriptFeedEl.scrollHeight;
        },
      });
      transcriptCountEl = el('span', { class: 'mono text-xs muted', text: `${transcript.length}/${MAX_TRANSCRIPT} ring` });
      transcriptChipsHost = el('div', { class: 'flex gap-1 wrap', dataset: { role: 'kind-chips' } });
      transcriptFeedEl = el('div', { class: 'transcript-feed' });
      replace(bodyHost,
        el('div', { class: 'transcript-controls' }, [
          transcriptFollowBtn,
          transcriptCountEl,
          transcriptChipsHost,
        ]),
        transcriptFeedEl
      );
      renderTranscriptRows();
      if (preserveScroll && !followLive && prevTrScroll) {
        transcriptFeedEl.scrollTop = prevTrScroll;
      }
      return;
    }

    if (activeTab === 'replay') {
      if (!replayEvents) {
        replace(bodyHost, loadingState('Loading replay log…'));
        api.replay(selectedId).then((evs) => {
          replayEvents = Array.isArray(evs) ? evs : [];
          replayIdx = Math.max(0, replayEvents.length - 1);
          if (activeTab === 'replay') renderDetailBody(false);
        }).catch((err) => {
          if (activeTab === 'replay') replace(bodyHost, emptyState('Replay unavailable', err.message));
        });
        return;
      }
      if (!replayEvents.length) {
        replace(bodyHost, emptyState('No events to replay', 'This session has zero recorded trajectory events.'));
        return;
      }
      const maxIdx = replayEvents.length - 1;
      replayIdx = Math.max(0, Math.min(maxIdx, replayIdx));

      const slider = el('input', {
        type: 'range',
        class: 'replay-slider',
        min: 0,
        max: maxIdx,
        value: replayIdx,
      });
      const playBtn = el('button', { type: 'button', class: 'btn btn-sm btn-primary' });
      const statsHost = el('div', { class: 'replay-stats' });
      const eventHost = el('div');

      const updateReplayFrame = () => {
        playBtn.textContent = replayPlaying ? 'Pause' : 'Play';
        slider.value = String(replayIdx);
        let tokIn = 0;
        let tokOut = 0;
        let cents = 0;
        const kinds = new Set();
        for (let i = 0; i <= replayIdx; i++) {
          const ev = replayEvents[i];
          if (ev.kind) kinds.add(ev.kind);
          const p = ev.payload;
          if (p && typeof p === 'object') {
            tokIn += Number(p.tokens_in || 0) || 0;
            tokOut += Number(p.tokens_out || 0) || 0;
            cents += Number(p.usd_cents || 0) || 0;
          }
        }
        const cur = replayEvents[replayIdx];
        replace(statsHost,
          el('div', { class: 'mini-stat' }, [
            el('div', { class: 'mini-stat-label', text: 'Step' }),
            el('div', { class: 'mini-stat-val', text: `${replayIdx + 1} / ${replayEvents.length}` }),
          ]),
          el('div', { class: 'mini-stat' }, [
            el('div', { class: 'mini-stat-label', text: 'Cumulative Tokens' }),
            el('div', { class: 'mini-stat-val', text: `${fmtTokens(tokIn + tokOut)}` }),
          ]),
          el('div', { class: 'mini-stat' }, [
            el('div', { class: 'mini-stat-label', text: 'Cumulative Cost' }),
            el('div', { class: 'mini-stat-val', text: fmtUSD(cents) }),
          ]),
          el('div', { class: 'mini-stat' }, [
            el('div', { class: 'mini-stat-label', text: 'Kinds Seen' }),
            el('div', { class: 'mini-stat-val', text: String(kinds.size) }),
          ])
        );
        replace(eventHost,
          el('div', { class: 'flex items-center justify-between mb-2 mt-3 wrap gap-2' }, [
            el('div', { class: 'flex items-center gap-2' }, [
              badge(cur.kind || 'event', 'accent'),
              el('span', { class: 'mono text-xs muted', text: `seq ${cur.seq ?? '—'} · ${fmtTimestamp(cur.ts)}` }),
            ]),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy JSON',
              onClick: () => copyText(safeJSON(cur.payload), 'Replay payload copied'),
            }),
          ]),
          el('pre', { class: 'code-block', text: safeJSON(cur.payload) || '(empty payload)' })
        );
      };

      const togglePlay = () => {
        if (replayPlaying) {
          stopReplay();
        } else {
          if (replayIdx >= maxIdx) replayIdx = 0;
          replayPlaying = true;
          replayTimer = setInterval(() => {
            if (replayIdx >= maxIdx) {
              stopReplay();
              updateReplayFrame();
              return;
            }
            replayIdx += 1;
            updateReplayFrame();
          }, Math.max(80, Math.round(600 / replaySpeed)));
        }
        updateReplayFrame();
      };

      slider.addEventListener('input', () => {
        stopReplay();
        replayIdx = Number(slider.value) || 0;
        updateReplayFrame();
      });
      playBtn.addEventListener('click', togglePlay);

      const speedSel = el('select', { class: 'select' }, [1, 2, 4, 10].map((sp) =>
        el('option', { value: String(sp), text: `${sp}x`, selected: sp === replaySpeed })
      ));
      speedSel.addEventListener('change', () => {
        replaySpeed = Number(speedSel.value) || 1;
        if (replayPlaying) {
          stopReplay();
          togglePlay();
        }
      });

      replace(bodyHost, el('div', { class: 'replay-box' }, [
        el('div', { class: 'replay-bar' }, [
          playBtn,
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: '←',
            onClick: () => { stopReplay(); replayIdx = Math.max(0, replayIdx - 1); updateReplayFrame(); },
          }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: '→',
            onClick: () => { stopReplay(); replayIdx = Math.min(maxIdx, replayIdx + 1); updateReplayFrame(); },
          }),
          slider,
          speedSel,
        ]),
        statsHost,
        eventHost,
      ]));
      updateReplayFrame();
    }
  };

  const renderDetail = (preserveScroll = false) => {
    const sess = waterfallData?.session || (ctx.state.sessions || []).find((s) => s.id === selectedId);
    if (!sess) {
      replace(detailContainer, el('div', { class: 'session-detail-body' }, [
        emptyState('No session selected', 'Pick a session on the left to inspect its execution.'),
      ]));
      return;
    }

    const ledgerStatus = waterfallData?.ledger?.status || sess.ledger_status || 'unchained';
    const tabs = el('div', { class: 'tabs' }, [
      ['dag', 'DAG'],
      ['waterfall', 'Waterfall'],
      ['transcript', 'Transcript'],
      ['replay', 'Replay'],
      ['checkpoints', 'Checkpoints'],
      ['compare', 'Compare'],
    ].map(([id, label]) =>
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === id ? ' is-active' : ''}`,
        text: label,
        onClick: () => {
          stopReplay();
          activeTab = id;
          if (id === 'compare') {
            compareIdA = selectedId;
            compareDataA = null;
            compareDataB = null;
          }
          renderDetail(false);
        },
      })
    ));

    const prevActive = document.activeElement;
    const wasSteerFocused = Boolean(
      prevActive &&
      detailContainer.contains(prevActive) &&
      prevActive.dataset?.role === 'steer-input'
    );
    const prevSelStart = wasSteerFocused ? prevActive.selectionStart : null;
    const prevSelEnd = wasSteerFocused ? prevActive.selectionEnd : null;

    const active = isRunActive(sess.id);
    const isTerminal = !active && isTerminalSessionStatus(sess.status);
    const isRunning = active || String(sess.status || '').toLowerCase() === 'running';
    const cancelling = cancellingIds.has(sess.id);
    const parentId = sess.forked_from || sess.resumed_from_session || '';

    let steerInput = null;
    let steerBar = null;
    if (!isTerminal) {
      steerInput = el('input', {
        type: 'text',
        class: 'input steer-bar-input',
        placeholder: 'Post mid-flight steering note for next wave…',
        value: steerNote,
        disabled: steerBusy,
        'aria-label': 'Live Director steering note',
        dataset: { role: 'steer-input' },
      });
      const sendSteerBtn = el('button', {
        type: 'button',
        class: 'btn btn-sm btn-primary',
        text: steerBusy ? 'Sending…' : 'Send Steer',
        disabled: steerBusy || !steerNote.trim(),
        onClick: () => submitSteer({ note: steerInput.value }),
      });
      const pauseWaveBtn = el('button', {
        type: 'button',
        class: 'btn btn-sm steer-pause-btn',
        text: 'Pause After Wave',
        disabled: steerBusy,
        title: 'Request the Director to pause cleanly after the current wave completes',
        onClick: () => submitSteer({ pauseAfterWave: true }),
      });
      steerInput.addEventListener('input', () => {
        steerNote = steerInput.value;
        sendSteerBtn.disabled = steerBusy || !steerNote.trim();
      });
      steerInput.addEventListener('keydown', (e) => {
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault();
          if (!steerBusy && steerInput.value.trim()) {
            submitSteer({ note: steerInput.value });
          }
        }
      });

      steerBar = el('div', {
        class: `steer-bar${isRunning ? ' is-live' : ''}`,
        role: 'region',
        'aria-label': 'Live Director Steer',
      }, [
        el('div', { class: 'steer-bar-label' }, [
          el('span', { class: `steer-bar-dot${isRunning ? ' is-live' : ''}`, 'aria-hidden': 'true' }),
          el('span', { class: 'mono text-xs', text: 'LIVE DIRECTOR STEER' }),
          isRunning ? badge('in-flight', 'mint') : badge('inter-wave', 'default'),
        ]),
        el('div', { class: 'steer-bar-controls' }, [
          steerInput,
          sendSteerBtn,
          pauseWaveBtn,
        ]),
        steerStatus ? el('div', { class: 'steer-bar-status' }, [
          badge(steerStatus.tone === 'ok' ? 'queued' : steerStatus.tone === 'warn' ? 'pause' : 'error', steerStatus.tone),
          el('span', { class: 'mono text-xs muted', text: steerStatus.text }),
        ]) : null,
      ]);
    }

    const head = el('div', { class: 'session-detail-head' }, [
      el('div', { class: 'session-detail-top' }, [
        el('div', null, [
          el('div', { class: 'flex items-center gap-2 wrap' }, [
            el('span', { class: 'mono text-xs text-accent', text: sess.id }),
            active ? badge('live · active', 'mint') : null,
            badge(sess.status),
            badge(ledgerStatus),
            parentId ? badge(`fork of ${shortID(parentId)}`, 'accent') : null,
          ]),
          el('h2', { class: 'session-detail-goal', text: sess.goal || '(no goal recorded)' }),
        ]),
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          active ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-danger',
            text: cancelling ? 'Cancelling…' : 'Cancel Run',
            disabled: cancelling,
            onClick: () => cancelRun(sess.id),
          }) : null,
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: exportingSnapshot ? 'Exporting…' : 'Export Snapshot',
            disabled: exportingSnapshot,
            onClick: exportSnapshot,
          }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Copy ID',
            onClick: () => copyText(sess.id, 'Session ID copied'),
          }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm btn-primary',
            text: 'Fork',
            onClick: () => openForkDrawer(''),
          }),
        ]),
      ]),
      el('div', { class: 'session-meta-strip' }, [
        el('span', { text: `worker: ${sess.worker || '—'}` }),
        sess.mode_name ? el('span', { text: `mode: ${sess.mode_name}` }) : null,
        sess.duration_ms ? el('span', { text: `duration: ${fmtDuration(sess.duration_ms)}` }) : null,
        sess.principal ? el('span', { text: `principal: ${sess.principal}` }) : null,
        sess.surface ? el('span', { text: `surface: ${sess.surface}` }) : null,
      ]),
      steerBar,
      el('div', { class: 'flex items-center justify-between wrap gap-2' }, [tabs]),
    ]);

    const body = el('div', { class: 'session-detail-body', dataset: { role: 'detail-body' } });
    const prevDagEl = preserveScroll ? detailContainer.querySelector('.dag-wrap') : null;
    const prevDagLeft = prevDagEl ? prevDagEl.scrollLeft : 0;
    const prevDagTop = prevDagEl ? prevDagEl.scrollTop : 0;
    const prevWfEl = preserveScroll ? detailContainer.querySelector('.wf-list') : null;
    const prevWfTop = prevWfEl ? prevWfEl.scrollTop : 0;
    const prevTrEl = preserveScroll ? detailContainer.querySelector('.transcript-feed') : null;
    const prevTrTop = prevTrEl ? prevTrEl.scrollTop : 0;

    replace(detailContainer, head, body);
    if (wasSteerFocused && steerInput && !steerBusy) {
      steerInput.focus({ preventScroll: true });
      if (prevSelStart !== null && prevSelEnd !== null) {
        try { steerInput.setSelectionRange(prevSelStart, prevSelEnd); } catch { /* ignore */ }
      }
    }
    renderDetailBody(preserveScroll);
    if (preserveScroll) {
      const nextDagEl = detailContainer.querySelector('.dag-wrap');
      if (nextDagEl) {
        nextDagEl.scrollLeft = prevDagLeft;
        nextDagEl.scrollTop = prevDagTop;
      }
      const nextWfEl = detailContainer.querySelector('.wf-list');
      if (nextWfEl && prevWfTop) nextWfEl.scrollTop = prevWfTop;
      const nextTrEl = detailContainer.querySelector('.transcript-feed');
      if (nextTrEl && !followLive && prevTrTop) nextTrEl.scrollTop = prevTrTop;
    }
  };

  const loadSession = async (id, { preserveScroll = false } = {}) => {
    if (!id) return;
    detailLoading = true;
    try {
      const wf = await api.waterfall(id);
      if (id !== selectedId) return;
      waterfallData = wf;
      if (!preserveScroll) {
        transcript = (Array.isArray(wf?.events) ? wf.events : []).slice(-MAX_TRANSCRIPT);
      }
      detailLoading = false;
      renderDetail(preserveScroll);
    } catch (err) {
      detailLoading = false;
      if (id !== selectedId) return;
      replace(detailContainer, el('div', { class: 'session-detail-body' }, [
        emptyState('Could not load session', err.message),
      ]));
    }
  };

  const debouncedRefresh = debounce(() => {
    if (selectedId && activeTab === 'waterfall') {
      loadSession(selectedId, { preserveScroll: true });
    }
  }, 450);

  const selectSession = (id, pushHash = false) => {
    if (!id) return;
    stopReplay();
    selectedId = id;
    waterfallData = null;
    graphData = null;
    dagWrapEl = null;
    dagRenderedSig = '';
    replayEvents = null;
    checkpointsData = null;
    checkpointsError = '';
    transcript = [];
    transcriptFeedEl = null;
    transcriptCountEl = null;
    transcriptChipsHost = null;
    transcriptFollowBtn = null;
    transcriptEmptyVisible = false;
    seenTranscriptKinds.clear();
    steerNote = '';
    steerBusy = false;
    steerStatus = null;
    if (pushHash) window.history.replaceState(null, '', `#/sessions/${encodeURIComponent(id)}`);
    renderList();
    renderDetail(false);
    loadSession(id, { preserveScroll: false });
  };

  // Filter toolbar
  const searchInput = el('input', {
    type: 'search',
    class: 'input',
    placeholder: 'Search id, goal, worker, mode… (/)',
    dataset: { role: 'search' },
  });
  searchInput.addEventListener('input', () => {
    searchQuery = searchInput.value;
    renderList();
  });

  const statusSel = el('select', { class: 'select' }, [
    el('option', { value: '', text: 'All statuses' }),
    el('option', { value: 'running', text: 'running' }),
    el('option', { value: 'completed', text: 'completed' }),
    el('option', { value: 'pending', text: 'pending' }),
    el('option', { value: 'failed', text: 'failed' }),
  ]);
  statusSel.addEventListener('change', () => { statusFilter = statusSel.value; renderList(); });

  const ledgerSel = el('select', { class: 'select' }, [
    el('option', { value: '', text: 'All ledgers' }),
    el('option', { value: 'verified', text: 'verified' }),
    el('option', { value: 'broken', text: 'broken' }),
    el('option', { value: 'unchained', text: 'unchained' }),
  ]);
  ledgerSel.addEventListener('change', () => { ledgerFilter = ledgerSel.value; renderList(); });

  replace(root,
    viewHeader({
      eyebrow: '02 / SESSIONS',
      title: 'Sessions & Mission Inspector',
      subtitle: 'Inspect execution DAG topology, token/USD waterfalls, incremental transcripts, replay timelines, and counterfactual forks.',
      actions: [
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Compare Runs',
          onClick: () => {
            if (!selectedId && ctx.state.sessions.length) selectedId = ctx.state.sessions[0].id;
            activeTab = 'compare';
            compareIdA = selectedId;
            compareDataA = null;
            compareDataB = null;
            renderDetail(false);
          },
        }),
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Refresh',
          onClick: async () => {
            await ctx.refreshBase();
            renderList();
            if (selectedId) loadSession(selectedId, { preserveScroll: true });
          },
        }),
      ],
    }),
    el('div', { class: 'toolbar' }, [searchInput, statusSel, ledgerSel]),
    el('div', { class: 'split-pane' }, [listContainer, detailContainer])
  );

  renderList();
  if (selectedId) {
    renderDetail(false);
    await loadSession(selectedId, { preserveScroll: false });
  } else {
    renderDetail(false);
  }

  return {
    onParam(param) {
      if (param && param !== selectedId) selectSession(param, false);
    },
    onActiveRuns() {
      renderList();
      if (activeTab !== 'replay' && activeTab !== 'compare') {
        renderDetail(true);
      }
    },
    onEvent(eventName, payload) {
      if (eventName === 'sessions_updated' || eventName === 'snapshot') {
        if (!selectedId && ctx.state.sessions.length) {
          selectSession(ctx.state.sessions[0].id, false);
        } else {
          renderList();
          const updated = (ctx.state.sessions || []).find((s) => s.id === selectedId);
          if (updated && waterfallData?.session) {
            const prevStatus = String(waterfallData.session.status || '');
            const nextStatus = String(updated.status || '');
            if (prevStatus !== nextStatus) {
              waterfallData.session.status = nextStatus;
              if (activeTab !== 'replay' && activeTab !== 'compare') {
                renderDetail(true);
              }
            }
          }
          if (activeTab === 'dag' && selectedId) {
            refreshDAGInPlace();
          }
        }
      } else if (eventName === 'trajectory' && payload?.session_id === selectedId) {
        // Incremental ring buffer append for Transcript (O(1) DOM append)
        transcript.push(payload);
        if (transcript.length > MAX_TRANSCRIPT) {
          transcript.splice(0, transcript.length - MAX_TRANSCRIPT);
        }
        if (activeTab === 'transcript') appendTranscriptEvent(payload);
        if (activeTab === 'dag') {
          if (payload.subtask_id) {
            const inferred = inferSubtaskStatusFromEvent(payload);
            if (inferred) {
              patchDAGNode(payload.subtask_id, inferred, payload?.payload?.worker || '');
            }
          }
          refreshDAGInPlace();
        }
        if (activeTab === 'waterfall') debouncedRefresh();
      }
    },
    onKey(e) {
      const key = e.key.toLowerCase();
      if (key === 'j' || key === 'k') {
        const list = getFilteredSessions();
        if (!list.length) return false;
        const cur = list.findIndex((s) => s.id === selectedId);
        const next = key === 'j' ? Math.min(list.length - 1, cur + 1) : Math.max(0, cur - 1);
        if (list[next] && list[next].id !== selectedId) {
          selectSession(list[next].id, true);
          return true;
        }
      } else if (key === 'f' && activeTab === 'transcript') {
        followLive = !followLive;
        syncFollowButton();
        if (followLive && transcriptFeedEl) transcriptFeedEl.scrollTop = transcriptFeedEl.scrollHeight;
        return true;
      } else if (activeTab === 'replay' && replayEvents?.length) {
        if (e.key === ' ') {
          const btn = detailContainer.querySelector('.replay-bar .btn-primary');
          if (btn) btn.click();
          return true;
        }
        if (e.key === 'ArrowLeft') {
          stopReplay();
          replayIdx = Math.max(0, replayIdx - 1);
          renderDetailBody(false);
          return true;
        }
        if (e.key === 'ArrowRight') {
          stopReplay();
          replayIdx = Math.min(replayEvents.length - 1, replayIdx + 1);
          renderDetailBody(false);
          return true;
        }
      }
      return false;
    },
    unmount() {
      stopReplay();
    },
  };
}
