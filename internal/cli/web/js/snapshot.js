// Self-contained, offline, dark-styled, strictly HTML-escaped audit snapshot exporter.
// Generated HTML contains ZERO script elements, ZERO inline event handlers, and ZERO style attributes.

import { fmtUSD, fmtTokens, fmtDuration, fmtTimestamp, shortID, safeJSON, statusTone } from './ui.js';

function esc(value) {
  return String(value ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function safeID(value) {
  return String(value ?? '').replace(/[^a-zA-Z0-9_-]/g, '');
}

function toneColor(status) {
  const tone = statusTone(status);
  if (tone === 'ok') return '#5cffa8';
  if (tone === 'info') return '#38bdf8';
  if (tone === 'warn') return '#ffb547';
  if (tone === 'hot') return '#ff7a59';
  return '#7c7c8c';
}

function badgeHTML(label, tone = null) {
  const text = String(label || 'unknown');
  const t = tone || statusTone(text);
  const cls = t === 'ok' ? 'b-ok' : t === 'info' ? 'b-info' : t === 'warn' ? 'b-warn' : t === 'hot' ? 'b-hot' : 'b-def';
  return `<span class="badge ${cls}">${esc(text)}</span>`;
}

function buildSnapshotDAG(graph) {
  const nodes = Array.isArray(graph?.nodes) ? graph.nodes : [];
  const edges = Array.isArray(graph?.edges) ? graph.edges : [];
  if (!nodes.length) {
    return '<div class="empty">No DAG nodes recorded for this session.</div>';
  }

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
  const nodeW = 176;
  const nodeH = 62;
  const gapX = 52;
  const gapY = 20;
  const padX = 24;
  const padY = 24;
  const maxRows = Math.max(...sortedLayers.map((l) => cols.get(l).length), 1);
  const width = Math.max(540, padX * 2 + sortedLayers.length * nodeW + (sortedLayers.length - 1) * gapX);
  const height = Math.max(150, padY * 2 + maxRows * nodeH + (maxRows - 1) * gapY);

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

  const edgeParts = [];
  for (const e of edges) {
    const p1 = pos.get(e.from || e.source);
    const p2 = pos.get(e.to || e.target);
    if (!p1 || !p2) continue;
    const x1 = p1.x + nodeW;
    const y1 = p1.y + nodeH / 2;
    const x2 = p2.x;
    const y2 = p2.y + nodeH / 2;
    const cx = (x1 + x2) / 2;
    edgeParts.push(
      `<path d="M${x1},${y1} C${cx},${y1} ${cx},${y2} ${x2},${y2}" fill="none" stroke="#2f2f3c" stroke-width="1.6" marker-end="url(#snap-dag-arrow)" />`
    );
  }

  const nodeParts = nodes.map((n, idx) => {
    const p = pos.get(n.id);
    const color = toneColor(n.status);
    const specText = n.spec_id ? String(n.spec_id) : '';
    const rawLabel = String(n.title || n.label || specText || shortID(n.id));
    const maxChars = specText ? Math.max(10, 23 - Math.min(specText.length, 10)) : 23;
    const label = rawLabel.length > maxChars ? rawLabel.slice(0, maxChars - 1) + '…' : rawLabel;
    const clipId = `snap-clip-${safeID(n.id) || 'n'}-${idx}`;
    const clipW = specText ? Math.max(76, nodeW - 28 - Math.min(specText.length * 6.4, 72)) : nodeW - 24;
    const sub = `${n.worker || 'uta'} · ${n.status || 'pending'}`;
    const shortSpec = specText.length > 12 ? specText.slice(0, 11) + '…' : specText;
    const tip = `${n.title || n.id}\nStatus: ${n.status || 'pending'}\nWorker: ${n.worker || '—'}`;
    return [
      `<g transform="translate(${p.x},${p.y})">`,
      `<clipPath id="${esc(clipId)}"><rect x="12" y="0" width="${clipW.toFixed(1)}" height="${nodeH}" /></clipPath>`,
      `<rect width="${nodeW}" height="${nodeH}" rx="6" fill="#14141b" stroke="${color}" stroke-width="1.4" />`,
      `<rect width="4" height="${nodeH}" rx="2" fill="${color}" />`,
      `<text x="14" y="24" clip-path="url(#${esc(clipId)})" fill="#ececf0" font-size="12" font-weight="500" font-family="system-ui, -apple-system, sans-serif">${esc(label)}</text>`,
      `<text x="14" y="42" fill="#7c7c8c" font-size="10.5" font-family="ui-monospace, SFMono-Regular, Menlo, monospace">${esc(sub)}</text>`,
      specText ? `<text x="${nodeW - 10}" y="18" fill="#5e5e70" font-size="9.5" font-family="ui-monospace, SFMono-Regular, Menlo, monospace" text-anchor="end">${esc(shortSpec)}</text>` : '',
      `<title>${esc(tip)}</title>`,
      `</g>`,
    ].join('');
  });

  return [
    '<div class="dag-wrap">',
    `<svg viewBox="0 0 ${width} ${height}" width="${width}" height="${height}" class="dag-svg" role="img" aria-label="Session execution DAG">`,
    '<defs><marker id="snap-dag-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse"><path d="M 0 1 L 10 5 L 0 9 z" fill="#5e5e70" /></marker></defs>',
    edgeParts.join(''),
    nodeParts.join(''),
    '</svg>',
    '</div>',
  ].join('');
}

function buildWaterfallRows(spans) {
  if (!spans.length) {
    return '<div class="empty">No subtask spans recorded for this session.</div>';
  }
  const rows = spans.map((sp, i) => {
    const offset = Math.max(0, Math.min(98, Number(sp.offset_pct) || 0));
    const width = Math.max(2, Math.min(100 - offset, Number(sp.width_pct) || 4));
    const fill = toneColor(sp.status);
    const totalTok = (Number(sp.tokens_in) || 0) + (Number(sp.tokens_out) || 0);
    return [
      '<tr>',
      `<td class="mono muted">#${esc((sp.ord ?? i) + 1)}</td>`,
      `<td><div class="primary">${esc(sp.title || shortID(sp.id))}</div><div class="mono muted sub">${esc(sp.spec_id || sp.id || '—')}</div></td>`,
      `<td class="mono">${esc(sp.worker || '—')}</td>`,
      `<td>${badgeHTML(sp.status || 'pending')}</td>`,
      `<td class="mono">${esc(fmtDuration(sp.duration_ms))}<div class="mono muted sub">+${esc(fmtDuration(sp.offset_ms))}</div></td>`,
      `<td class="mono">${esc(fmtTokens(totalTok))}<div class="mono muted sub">${esc(fmtTokens(sp.tokens_in))} in / ${esc(fmtTokens(sp.tokens_out))} out</div></td>`,
      `<td class="mono primary">${esc(fmtUSD(sp.usd_cents))}</td>`,
      `<td class="bar-cell"><svg viewBox="0 0 100 10" preserveAspectRatio="none" class="wf-bar" aria-hidden="true"><rect x="0" y="0" width="100" height="10" rx="2" fill="#1c1c26" /><rect x="${offset.toFixed(2)}" y="1" width="${width.toFixed(2)}" height="8" rx="1.5" fill="${fill}" /></svg></td>`,
      '</tr>',
    ].join('');
  }).join('');

  return [
    '<div class="table-wrap">',
    '<table>',
    '<thead><tr><th>#</th><th>Subtask</th><th>Worker</th><th>Status</th><th>Duration</th><th>Tokens</th><th>Cost</th><th>Timeline</th></tr></thead>',
    `<tbody>${rows}</tbody>`,
    '</table>',
    '</div>',
  ].join('');
}

function buildEventsSection(events) {
  if (!events.length) {
    return '<div class="empty">No trajectory events recorded for this session.</div>';
  }
  const rows = events.map((ev, i) => {
    const payloadStr = safeJSON(ev.payload);
    return [
      '<tr>',
      `<td class="mono muted">#${esc(ev.seq ?? ev.id ?? i + 1)}</td>`,
      `<td class="mono muted nowrap">${esc(fmtTimestamp(ev.ts))}</td>`,
      `<td>${badgeHTML(ev.kind || 'event', 'info')}</td>`,
      `<td class="mono muted">${esc(ev.subtask_id ? shortID(ev.subtask_id) : 'session')}</td>`,
      `<td class="payload-cell"><pre>${esc(payloadStr || '(empty payload)')}</pre></td>`,
      '</tr>',
    ].join('');
  }).join('');

  return [
    '<div class="table-wrap">',
    '<table>',
    '<thead><tr><th>Seq</th><th>Timestamp (UTC)</th><th>Kind</th><th>Subtask</th><th>Payload (redacted)</th></tr></thead>',
    `<tbody>${rows}</tbody>`,
    '</table>',
    '</div>',
  ].join('');
}

function buildProblemsSection(problems) {
  if (!Array.isArray(problems) || !problems.length) return '';
  const items = problems.map((p) => {
    if (typeof p === 'string') return `<li>${esc(p)}</li>`;
    return `<li class="mono">${esc(safeJSON(p))}</li>`;
  }).join('');
  return `<div class="problems"><div class="problems-title mono">VERIFICATION PROBLEMS (${esc(problems.length)})</div><ul>${items}</ul></div>`;
}

const SNAPSHOT_CSS = [
  '*, *::before, *::after { box-sizing: border-box; }',
  'body { margin: 0; padding: 28px; background: #08080b; color: #ececf0; font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; font-size: 13.5px; line-height: 1.5; }',
  '.page { max-width: 1180px; margin: 0 auto; display: flex; flex-direction: column; gap: 20px; }',
  '.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-variant-numeric: tabular-nums; }',
  '.muted { color: #7c7c8c; }',
  '.primary { color: #ececf0; font-weight: 500; }',
  '.sub { font-size: 11px; margin-top: 2px; }',
  '.nowrap { white-space: nowrap; }',
  '.head { background: #0d0d12; border: 1px solid #20202a; border-radius: 8px; padding: 20px 24px; }',
  '.eyebrow { color: #b4a3ff; font-size: 11px; letter-spacing: 0.08em; text-transform: uppercase; margin-bottom: 8px; }',
  'h1 { margin: 8px 0 12px; font-size: 22px; font-weight: 600; line-height: 1.25; color: #ececf0; }',
  'h2 { margin: 0; font-size: 14px; font-weight: 600; color: #ececf0; }',
  '.row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }',
  '.meta { display: flex; flex-wrap: wrap; gap: 10px 18px; color: #b9b9c4; font-size: 12px; padding-top: 10px; border-top: 1px solid #20202a; }',
  '.kpis { display: grid; grid-template-columns: repeat(auto-fit, minmax(160px, 1fr)); gap: 12px; }',
  '.kpi { background: #0d0d12; border: 1px solid #20202a; border-radius: 8px; padding: 14px 16px; }',
  '.kpi-label { font-size: 11px; color: #7c7c8c; text-transform: uppercase; letter-spacing: 0.05em; }',
  '.kpi-val { font-size: 20px; font-weight: 600; color: #ececf0; margin-top: 4px; }',
  '.panel { background: #0d0d12; border: 1px solid #20202a; border-radius: 8px; overflow: hidden; }',
  '.panel-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 12px 16px; border-bottom: 1px solid #20202a; background: #14141b; }',
  '.panel-body { padding: 16px; }',
  '.panel-body.flush { padding: 0; }',
  '.badge { display: inline-flex; align-items: center; padding: 2px 8px; border-radius: 4px; font-size: 11px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; border: 1px solid #2f2f3c; background: #1c1c26; color: #b9b9c4; }',
  '.b-ok { border-color: rgba(92,255,168,0.35); background: rgba(92,255,168,0.10); color: #5cffa8; }',
  '.b-info { border-color: rgba(56,189,248,0.35); background: rgba(56,189,248,0.12); color: #38bdf8; }',
  '.b-warn { border-color: rgba(255,181,71,0.38); background: rgba(255,181,71,0.12); color: #ffb547; }',
  '.b-hot { border-color: rgba(255,122,89,0.42); background: rgba(255,122,89,0.12); color: #ff7a59; }',
  '.b-def { border-color: #2f2f3c; background: #1c1c26; color: #b9b9c4; }',
  '.kv { display: grid; grid-template-columns: 160px 1fr; gap: 6px 14px; font-size: 12.5px; }',
  '.kv-k { color: #7c7c8c; }',
  '.kv-v { color: #ececf0; word-break: break-all; }',
  '.problems { margin-top: 14px; padding: 12px; border-radius: 6px; border: 1px solid rgba(255,122,89,0.4); background: rgba(255,122,89,0.08); }',
  '.problems-title { color: #ff7a59; font-size: 11px; margin-bottom: 6px; }',
  '.problems ul { margin: 0; padding-left: 18px; color: #ececf0; font-size: 12px; }',
  '.dag-wrap { overflow-x: auto; padding: 8px; background: #08080b; border: 1px solid #20202a; border-radius: 6px; }',
  '.dag-svg { display: block; max-width: 100%; height: auto; }',
  '.table-wrap { overflow-x: auto; }',
  'table { width: 100%; border-collapse: collapse; font-size: 12.5px; }',
  'th { text-align: left; padding: 9px 12px; font-size: 11px; font-weight: 500; color: #7c7c8c; text-transform: uppercase; letter-spacing: 0.04em; background: #14141b; border-bottom: 1px solid #20202a; }',
  'td { padding: 9px 12px; border-bottom: 1px solid #20202a; vertical-align: top; }',
  'tr:last-child td { border-bottom: none; }',
  '.bar-cell { min-width: 140px; }',
  '.wf-bar { display: block; width: 100%; height: 10px; }',
  '.payload-cell { max-width: 560px; }',
  'pre { margin: 0; padding: 8px 10px; background: #08080b; border: 1px solid #20202a; border-radius: 4px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11px; color: #b9b9c4; white-space: pre-wrap; word-break: break-word; max-height: 220px; overflow: auto; }',
  '.empty { color: #7c7c8c; font-size: 12.5px; }',
  '.foot { color: #5e5e70; font-size: 11px; text-align: center; padding: 8px 0 4px; }',
].join('\n');

export function buildAuditSnapshotHTML({ session = {}, waterfall = null, graph = null, ledger = null } = {}) {
  const sess = waterfall?.session || session || {};
  const spans = Array.isArray(waterfall?.spans) ? waterfall.spans : [];
  const events = Array.isArray(waterfall?.events) ? waterfall.events : [];
  const rep = ledger || waterfall?.ledger || null;

  const id = sess.id || rep?.session_id || 'unknown';
  const goal = sess.goal || '(no goal recorded)';
  const status = sess.status || 'unknown';
  const ledgerStatus = rep?.status || sess.ledger_status || 'unchained';
  const headHash = rep?.head || sess.ledger_head || '—';
  const sigVerified = rep?.signature_verified;
  const sigLabel = sigVerified === true
    ? 'Ed25519 verified'
    : sigVerified === false
      ? 'Signature invalid'
      : 'Unsigned / no key';
  const sigTone = sigVerified === true ? 'ok' : sigVerified === false ? 'hot' : 'default';

  const tokensIn = spans.reduce((acc, sp) => acc + (Number(sp.tokens_in) || 0), 0);
  const tokensOut = spans.reduce((acc, sp) => acc + (Number(sp.tokens_out) || 0), 0);
  const totalUSD = spans.reduce((acc, sp) => acc + (Number(sp.usd_cents) || 0), 0);
  const durationMs = Number(sess.duration_ms) || spans.reduce((acc, sp) => Math.max(acc, (Number(sp.offset_ms) || 0) + (Number(sp.duration_ms) || 0)), 0);
  const exportedAt = fmtTimestamp(new Date().toISOString());
  const parentId = sess.forked_from || sess.resumed_from_session || '';

  return [
    '<!DOCTYPE html>',
    '<html lang="en">',
    '<head>',
    '<meta charset="utf-8">',
    '<meta name="viewport" content="width=device-width, initial-scale=1">',
    '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; style-src \'unsafe-inline\'; img-src data:;">',
    `<title>uta Audit Snapshot · ${esc(shortID(id))}</title>`,
    `<style>${SNAPSHOT_CSS}</style>`,
    '</head>',
    '<body>',
    '<div class="page">',

    '<header class="head">',
    '<div class="eyebrow mono">uta · Offline Compliance &amp; PR Review Snapshot (Redacted)</div>',
    '<div class="row">',
    `<span class="mono muted">${esc(id)}</span>`,
    badgeHTML(status),
    badgeHTML(`ledger: ${ledgerStatus}`, statusTone(ledgerStatus)),
    parentId ? badgeHTML(`fork of ${shortID(parentId)}`, 'info') : '',
    '</div>',
    `<h1>${esc(goal)}</h1>`,
    '<div class="meta mono">',
    `<span>worker: ${esc(sess.worker || '—')}</span>`,
    `<span>mode: ${esc(sess.mode_name || '—')}</span>`,
    `<span>principal: ${esc(sess.principal || '—')}</span>`,
    `<span>surface: ${esc(sess.surface || '—')}</span>`,
    `<span>exported: ${esc(exportedAt)}</span>`,
    '</div>',
    '</header>',

    '<section class="kpis">',
    `<div class="kpi"><div class="kpi-label">Duration</div><div class="kpi-val mono">${esc(fmtDuration(durationMs))}</div></div>`,
    `<div class="kpi"><div class="kpi-label">Tokens</div><div class="kpi-val mono">${esc(fmtTokens(tokensIn + tokensOut))}</div><div class="sub mono muted">${esc(fmtTokens(tokensIn))} in · ${esc(fmtTokens(tokensOut))} out</div></div>`,
    `<div class="kpi"><div class="kpi-label">Cost (USD)</div><div class="kpi-val mono">${esc(fmtUSD(totalUSD))}</div></div>`,
    `<div class="kpi"><div class="kpi-label">Subtasks</div><div class="kpi-val mono">${esc(spans.length)}</div></div>`,
    `<div class="kpi"><div class="kpi-label">Events</div><div class="kpi-val mono">${esc(events.length)}</div></div>`,
    '</section>',

    '<section class="panel">',
    '<div class="panel-head"><h2>Ledger Verification</h2>',
    `<div class="row">${badgeHTML(ledgerStatus, statusTone(ledgerStatus))}${badgeHTML(sigLabel, sigTone)}</div>`,
    '</div>',
    '<div class="panel-body">',
    '<div class="kv">',
    `<div class="kv-k">Head Hash</div><div class="kv-v mono">${esc(headHash)}</div>`,
    `<div class="kv-k">Events</div><div class="kv-v mono">${esc(rep?.events ?? events.length)} total · ${esc(rep?.chained ?? '—')} chained · ${esc(rep?.unchained ?? '—')} unchained · ${esc(rep?.unchecked ?? '—')} unchecked</div>`,
    rep?.key_id ? `<div class="kv-k">Signing Key ID</div><div class="kv-v mono">${esc(rep.key_id)}</div>` : '',
    '</div>',
    buildProblemsSection(rep?.problems),
    '</div>',
    '</section>',

    '<section class="panel">',
    '<div class="panel-head"><h2>Execution DAG</h2>',
    `<span class="mono muted">${esc((graph?.nodes || []).length)} node(s) · ${esc((graph?.edges || []).length)} edge(s)</span>`,
    '</div>',
    `<div class="panel-body">${buildSnapshotDAG(graph)}</div>`,
    '</section>',

    '<section class="panel">',
    '<div class="panel-head"><h2>Subtask Waterfall</h2>',
    `<span class="mono muted">${esc(spans.length)} span(s)</span>`,
    '</div>',
    `<div class="panel-body flush">${buildWaterfallRows(spans)}</div>`,
    '</section>',

    '<section class="panel">',
    '<div class="panel-head"><h2>Trajectory Events (Redacted)</h2>',
    `<span class="mono muted">${esc(events.length)} event(s)</span>`,
    '</div>',
    `<div class="panel-body flush">${buildEventsSection(events)}</div>`,
    '</section>',

    `<footer class="foot mono">Generated offline by uta Control Plane · Session ${esc(id)} · ${esc(exportedAt)} · Static HTML snapshot (no active code)</footer>`,
    '</div>',
    '</body>',
    '</html>',
  ].join('\n');
}

export function downloadAuditSnapshot(payload) {
  const sess = payload?.waterfall?.session || payload?.session || {};
  const id = safeID(shortID(sess.id || 'session', 12)) || 'session';
  const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19) + 'Z';
  const filename = `uta-snapshot-${id}-${stamp}.html`;
  const html = buildAuditSnapshotHTML(payload);

  const blob = new Blob([html], { type: 'text/html;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  link.rel = 'noopener';
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
  return filename;
}
