// 10 / Worktrees & PRs — git worktrees, unified/split diff viewer, integrate/discard drawers, PR checks & review thread replies.
// STRICT CSP / XSS RULE: zero innerHTML, zero inline event/style attributes.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  openDrawer, closeDrawer, copyText, toast, shortID, fmtRelativeTime, fmtDuration, fmtTokens,
} from '../ui.js';

function safeExternalURL(raw) {
  if (!raw) return '';
  try {
    const u = new URL(String(raw));
    if (u.protocol === 'https:' || u.protocol === 'http:') return u.href;
  } catch {
    return '';
  }
  return '';
}

function encodeIDEPath(rawPath) {
  const normalized = String(rawPath || '').trim().replace(/\\/g, '/');
  if (!normalized) return '';
  const segments = normalized.replace(/^\/+/, '').split('/').filter(Boolean);
  return '/' + segments.map((seg) => encodeURIComponent(seg)).join('/');
}

function buildIDEDeepLink(scheme, rawPath) {
  const encoded = encodeIDEPath(rawPath);
  if (!encoded) return '';
  return `${scheme}://file${encoded}`;
}

function buildWorktreeACPSnippet(wt) {
  const payload = {
    agent_servers: {
      uta: {
        command: 'uta',
        args: ['serve', '--acp'],
        ...(wt?.path ? { cwd: wt.path } : {}),
      },
    },
  };
  return JSON.stringify(payload, null, 2);
}

function parseUnifiedDiff(rawDiff) {
  const text = String(rawDiff || '');
  if (!text.trim()) return [];
  const lines = text.split('\n');
  const files = [];
  let curFile = null;
  let oldLine = 0;
  let newLine = 0;

  const ensureFile = (path) => {
    curFile = { path: path || '(diff)', additions: 0, deletions: 0, rows: [] };
    files.push(curFile);
  };

  for (const line of lines) {
    if (line.startsWith('diff --git ')) {
      const m = /^diff --git a\/(.+?) b\/(.+)$/.exec(line);
      ensureFile(m ? m[2] : line.slice(11).trim());
      curFile.rows.push({ kind: 'meta', text: line });
      continue;
    }
    if (!curFile) ensureFile('(diff)');

    if (line.startsWith('index ') || line.startsWith('new file mode ') || line.startsWith('deleted file mode ') ||
        line.startsWith('similarity index ') || line.startsWith('rename from ') || line.startsWith('rename to ') ||
        line.startsWith('--- ') || line.startsWith('+++ ')) {
      if (line.startsWith('+++ b/') && (curFile.path === '(diff)' || curFile.path === '/dev/null')) {
        curFile.path = line.slice(6).trim();
      }
      curFile.rows.push({ kind: 'meta', text: line });
      continue;
    }
    if (line.startsWith('@@')) {
      const hm = /@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
      if (hm) {
        oldLine = Number(hm[1]);
        newLine = Number(hm[2]);
      }
      curFile.rows.push({ kind: 'hunk', text: line });
      continue;
    }
    if (line.startsWith('+')) {
      curFile.additions += 1;
      curFile.rows.push({ kind: 'add', oldNum: '', newNum: newLine++, text: line.slice(1) });
    } else if (line.startsWith('-')) {
      curFile.deletions += 1;
      curFile.rows.push({ kind: 'del', oldNum: oldLine++, newNum: '', text: line.slice(1) });
    } else if (line.startsWith('\\')) {
      curFile.rows.push({ kind: 'meta', text: line });
    } else {
      const content = line.startsWith(' ') ? line.slice(1) : line;
      curFile.rows.push({ kind: 'ctx', oldNum: oldLine++, newNum: newLine++, text: content });
    }
  }
  return files;
}

function pairSplitRows(rows) {
  const out = [];
  let i = 0;
  while (i < rows.length) {
    const r = rows[i];
    if (r.kind === 'meta' || r.kind === 'hunk') {
      out.push({ kind: r.kind, text: r.text });
      i += 1;
      continue;
    }
    if (r.kind === 'ctx') {
      out.push({ kind: 'pair', left: r, right: r });
      i += 1;
      continue;
    }
    // Group consecutive del + add runs side by side
    const dels = [];
    const adds = [];
    while (i < rows.length && rows[i].kind === 'del') {
      dels.push(rows[i]);
      i += 1;
    }
    while (i < rows.length && rows[i].kind === 'add') {
      adds.push(rows[i]);
      i += 1;
    }
    const maxLen = Math.max(dels.length, adds.length);
    for (let k = 0; k < maxLen; k++) {
      out.push({ kind: 'pair', left: dels[k] || null, right: adds[k] || null });
    }
  }
  return out;
}

function commentAnchorKey(filePath, side, line) {
  return `${filePath}::${side}::${line}`;
}

function extractErrMessage(err, fallback = 'Request failed') {
  const raw = String(err?.message || '').trim();
  if (!raw) return fallback;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error.trim()) {
      return parsed.error.trim();
    }
  } catch {
    // non-JSON error text
  }
  return raw;
}

function renderInlineCommentsRow(matched, colSpan, onRemoveComment) {
  return el('tr', { class: 'diff-inline-row diff-inline-comments-row' }, [
    el('td', { colspan: String(colSpan), class: 'diff-inline-cell' }, [
      el('div', { class: 'diff-comment-thread' }, matched.map((c) =>
        el('div', { class: 'diff-comment-card' }, [
          el('div', { class: 'diff-comment-card-head' }, [
            el('div', { class: 'flex items-center gap-2 wrap' }, [
              badge(c.line ? `L${c.line}` : 'file', 'accent'),
              c.side === 'old' ? badge('removed', 'warn') : null,
              el('span', { class: 'mono text-xs muted', text: c.file }),
            ]),
            el('button', {
              type: 'button',
              class: 'btn btn-ghost btn-sm',
              'aria-label': `Remove comment on ${c.file} line ${c.line}`,
              text: 'Remove',
              onClick: () => onRemoveComment(c.id),
            }),
          ]),
          el('div', { class: 'diff-comment-body', text: c.body }),
        ])
      )),
    ]),
  ]);
}

function renderInlineComposerRow(composer, colSpan, { onDraftChange, onAddComment, onCancelComposer }) {
  const ta = el('textarea', {
    class: 'textarea diff-composer-input',
    placeholder: 'Describe the fix or change you want the worker to apply here… (⌘/Ctrl+Enter to add)',
    value: composer.draft || '',
    dataset: { role: 'diff-composer' },
    'aria-label': `Inline review comment for ${composer.file} line ${composer.line}`,
  });
  const addBtn = el('button', {
    type: 'button',
    class: 'btn btn-sm btn-primary',
    text: 'Add Comment',
    disabled: !(composer.draft || '').trim(),
  });
  const submit = () => {
    const text = ta.value.trim();
    if (!text) return;
    onAddComment(text);
  };
  ta.addEventListener('input', () => {
    onDraftChange(ta.value);
    addBtn.disabled = !ta.value.trim();
  });
  ta.addEventListener('keydown', (e) => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      submit();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      onCancelComposer();
    }
  });
  addBtn.addEventListener('click', submit);

  return el('tr', { class: 'diff-inline-row diff-composer-row' }, [
    el('td', { colspan: String(colSpan), class: 'diff-inline-cell' }, [
      el('div', { class: 'diff-composer' }, [
        el('div', { class: 'diff-composer-head' }, [
          el('span', { class: 'mono text-xs text-accent', text: `${composer.file}:${composer.line}` }),
          composer.side === 'old' ? badge('removed line', 'warn') : badge('inline note', 'accent'),
        ]),
        ta,
        el('div', { class: 'diff-composer-foot' }, [
          el('span', { class: 'mono text-xs muted', text: '⌘/Ctrl+Enter to queue · Esc to cancel' }),
          el('div', { class: 'flex items-center gap-2' }, [
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Cancel',
              onClick: () => onCancelComposer(),
            }),
            addBtn,
          ]),
        ]),
      ]),
    ]),
  ]);
}

function renderUnifiedFile(file, commentCtx) {
  const { comments, activeComposer, onOpenComposer, onDraftChange, onAddComment, onCancelComposer, onRemoveComment } = commentCtx;
  const rows = [];
  for (const r of file.rows) {
    if (r.kind === 'meta') {
      rows.push(el('tr', { class: 'diff-line diff-meta' }, [
        el('td', { class: 'diff-act', text: '' }),
        el('td', { class: 'diff-num', text: '' }),
        el('td', { class: 'diff-num', text: '' }),
        el('td', { class: 'diff-sign', text: '' }),
        el('td', { class: 'diff-code', text: r.text }),
      ]));
      continue;
    }
    if (r.kind === 'hunk') {
      rows.push(el('tr', { class: 'diff-line diff-hunk' }, [
        el('td', { class: 'diff-act', text: '' }),
        el('td', { class: 'diff-num', text: '…' }),
        el('td', { class: 'diff-num', text: '…' }),
        el('td', { class: 'diff-sign', text: '@@' }),
        el('td', { class: 'diff-code', text: r.text }),
      ]));
      continue;
    }
    const side = r.kind === 'del' ? 'old' : 'new';
    const lineNum = r.kind === 'del' ? Number(r.oldNum) : Number(r.newNum);
    const hasLine = Number.isFinite(lineNum) && lineNum > 0;
    const key = hasLine ? commentAnchorKey(file.path, side, lineNum) : '';
    const matched = key ? comments.filter((c) => c.key === key) : [];
    const isComposing = Boolean(key && activeComposer && activeComposer.key === key);

    const sign = r.kind === 'add' ? '+' : r.kind === 'del' ? '-' : ' ';
    const baseCls = r.kind === 'add' ? 'diff-line diff-add' : r.kind === 'del' ? 'diff-line diff-del' : 'diff-line';
    const cls = `${baseCls}${matched.length || isComposing ? ' has-comments' : ''}`;

    rows.push(el('tr', { class: cls }, [
      el('td', { class: 'diff-act' }, [
        hasLine ? el('button', {
          type: 'button',
          class: 'diff-add-btn',
          'aria-label': `Add review comment on ${file.path} line ${lineNum}`,
          title: `Add inline comment (${file.path}:${lineNum})`,
          text: '+',
          onClick: () => onOpenComposer({ key, file: file.path, line: lineNum, side }),
        }) : null,
      ]),
      el('td', { class: 'diff-num', text: r.oldNum === '' ? '' : String(r.oldNum) }),
      el('td', { class: 'diff-num', text: r.newNum === '' ? '' : String(r.newNum) }),
      el('td', { class: 'diff-sign', text: sign }),
      el('td', { class: 'diff-code', text: r.text }),
    ]));

    if (matched.length) {
      rows.push(renderInlineCommentsRow(matched, 5, onRemoveComment));
    }
    if (isComposing) {
      rows.push(renderInlineComposerRow(activeComposer, 5, { onDraftChange, onAddComment, onCancelComposer }));
    }
  }
  return el('table', { class: 'diff-table mono' }, [el('tbody', null, rows)]);
}

function renderSplitFile(file, commentCtx) {
  const { comments, activeComposer, onOpenComposer, onDraftChange, onAddComment, onCancelComposer, onRemoveComment } = commentCtx;
  const pairs = pairSplitRows(file.rows);
  const rows = [];
  for (const p of pairs) {
    if (p.kind === 'meta' || p.kind === 'hunk') {
      rows.push(el('tr', { class: p.kind === 'hunk' ? 'diff-line diff-hunk' : 'diff-line diff-meta' }, [
        el('td', { class: 'diff-code', colspan: '4', text: p.text }),
      ]));
      continue;
    }
    const l = p.left;
    const r = p.right;
    const lCls = !l ? 'diff-empty-cell' : l.kind === 'del' ? 'diff-del' : '';
    const rCls = !r ? 'diff-empty-cell' : r.kind === 'add' ? 'diff-add' : '';

    const leftLine = l && l.kind === 'del' && l.oldNum !== '' ? Number(l.oldNum) : 0;
    const leftAnchor = leftLine > 0
      ? { key: commentAnchorKey(file.path, 'old', leftLine), file: file.path, line: leftLine, side: 'old' }
      : null;

    const rightLine = r && r.newNum !== '' ? Number(r.newNum) : 0;
    const rightAnchor = rightLine > 0
      ? { key: commentAnchorKey(file.path, 'new', rightLine), file: file.path, line: rightLine, side: 'new' }
      : null;

    const matched = comments.filter((c) =>
      (leftAnchor && c.key === leftAnchor.key) || (rightAnchor && c.key === rightAnchor.key)
    );
    const isComposing = Boolean(
      activeComposer &&
      ((leftAnchor && activeComposer.key === leftAnchor.key) || (rightAnchor && activeComposer.key === rightAnchor.key))
    );

    const leftNumContent = leftAnchor
      ? el('div', { class: 'diff-num-inner' }, [
        el('button', {
          type: 'button',
          class: 'diff-add-btn',
          'aria-label': `Add review comment on removed line ${leftAnchor.line} of ${file.path}`,
          title: `Add inline comment on removed line L${leftAnchor.line}`,
          text: '+',
          onClick: () => onOpenComposer(leftAnchor),
        }),
        el('span', { text: String(l.oldNum) }),
      ])
      : (l && l.oldNum !== '' ? String(l.oldNum) : '');

    const rightNumContent = rightAnchor
      ? el('div', { class: 'diff-num-inner' }, [
        el('button', {
          type: 'button',
          class: 'diff-add-btn',
          'aria-label': `Add review comment on ${file.path} line ${rightAnchor.line}`,
          title: `Add inline comment (${file.path}:${rightAnchor.line})`,
          text: '+',
          onClick: () => onOpenComposer(rightAnchor),
        }),
        el('span', { text: String(r.newNum) }),
      ])
      : '';

    rows.push(el('tr', { class: `diff-line${matched.length || isComposing ? ' has-comments' : ''}` }, [
      el('td', { class: `diff-num ${lCls}` }, [leftNumContent]),
      el('td', { class: `diff-code diff-split-cell ${lCls}`, text: l ? l.text : '' }),
      el('td', { class: `diff-num diff-split-mid ${rCls}` }, [rightNumContent]),
      el('td', { class: `diff-code diff-split-cell ${rCls}`, text: r ? r.text : '' }),
    ]));

    if (matched.length) {
      rows.push(renderInlineCommentsRow(matched, 4, onRemoveComment));
    }
    if (isComposing) {
      rows.push(renderInlineComposerRow(activeComposer, 4, { onDraftChange, onAddComment, onCancelComposer }));
    }
  }
  const colgroup = el('colgroup', null, [
    el('col', { class: 'diff-col-num' }),
    el('col', { class: 'diff-col-code' }),
    el('col', { class: 'diff-col-num' }),
    el('col', { class: 'diff-col-code' }),
  ]);
  return el('table', { class: 'diff-table diff-split-table mono' }, [colgroup, el('tbody', null, rows)]);
}

function renderReadOnlyUnifiedDiff(rawDiff) {
  const parsedFiles = parseUnifiedDiff(rawDiff || '');
  if (!parsedFiles.length) {
    return el('div', { class: 'panel-body muted text-xs mono', text: 'No unified diff hunks recorded for this candidate.' });
  }
  return el('div', null, parsedFiles.map((file) => {
    const rows = file.rows.map((r) => {
      if (r.kind === 'meta') {
        return el('tr', { class: 'diff-line diff-meta' }, [
          el('td', { class: 'diff-num', text: '' }),
          el('td', { class: 'diff-num', text: '' }),
          el('td', { class: 'diff-sign', text: '' }),
          el('td', { class: 'diff-code', text: r.text }),
        ]);
      }
      if (r.kind === 'hunk') {
        return el('tr', { class: 'diff-line diff-hunk' }, [
          el('td', { class: 'diff-num', text: '…' }),
          el('td', { class: 'diff-num', text: '…' }),
          el('td', { class: 'diff-sign', text: '@@' }),
          el('td', { class: 'diff-code', text: r.text }),
        ]);
      }
      const sign = r.kind === 'add' ? '+' : r.kind === 'del' ? '-' : ' ';
      const cls = r.kind === 'add' ? 'diff-line diff-add' : r.kind === 'del' ? 'diff-line diff-del' : 'diff-line';
      return el('tr', { class: cls }, [
        el('td', { class: 'diff-num', text: r.oldNum === '' ? '' : String(r.oldNum) }),
        el('td', { class: 'diff-num', text: r.newNum === '' ? '' : String(r.newNum) }),
        el('td', { class: 'diff-sign', text: sign }),
        el('td', { class: 'diff-code', text: r.text }),
      ]);
    });
    return el('div', { class: 'diff-file-card' }, [
      el('div', { class: 'diff-file-head' }, [
        el('span', { class: 'mono text-xs cell-primary', text: file.path }),
        el('div', { class: 'flex items-center gap-2 mono text-xs' }, [
          el('span', { class: 'text-mint', text: `+${file.additions}` }),
          el('span', { class: 'text-hot', text: `-${file.deletions}` }),
        ]),
      ]),
      el('table', { class: 'diff-table mono' }, [el('tbody', null, rows)]),
    ]);
  }));
}

function fmtRaceCost(usd) {
  const n = Number(usd);
  if (!Number.isFinite(n) || n <= 0) return '$0.00';
  if (n < 0.01) return '$' + n.toFixed(4);
  if (n < 1) return '$' + n.toFixed(3);
  return '$' + n.toFixed(2);
}

export async function mount(root, ctx, initialParam = '') {
  const isRacesParam = initialParam === 'races' || initialParam.startsWith('races/');
  let activeTab = initialParam === 'prs' ? 'prs' : isRacesParam ? 'races' : 'worktrees';
  let pendingSelectWtId = initialParam && initialParam !== 'prs' && !isRacesParam ? initialParam : '';
  let pendingSelectRaceId = initialParam.startsWith('races/') ? initialParam.slice(6) : '';

  // Worktrees state
  let wtData = null;
  let wtLoading = false;
  let wtError = '';
  let selectedWtId = '';
  let diffData = null;
  let diffLoading = false;
  let diffError = '';
  let diffMode = 'unified'; // 'unified' | 'split'
  let diffFileFilter = ''; // '' = all

  // Inline diff review comments state (per worktree)
  const commentsByWt = new Map(); // wtId -> Array<{ id, key, file, line, side, body }>
  let nextCommentId = 1;
  let activeComposer = null; // { wtId, key, file, line, side, draft }
  let reviewWorker = '';
  let reviewBusy = false;
  let reviewError = '';

  // Dev Server & Live Preview + Visual DOM Review state
  let previewWtId = '';
  let devServerData = null;
  let devServerLoading = false;
  let devServerBusy = false;
  let devServerError = '';
  let previewFrameNonce = 0;
  let previewPollTimer = null;
  let domReviewFile = '';
  let domReviewSelector = '';
  let domReviewElementText = '';
  let domReviewConsoleErrors = '';
  let domReviewNote = '';
  let domReviewWorker = '';
  let domReviewBusy = false;
  let domReviewError = '';
  let unmounted = false;

  const stopPreviewPoll = () => {
    if (previewPollTimer) {
      clearInterval(previewPollTimer);
      previewPollTimer = null;
    }
  };

  const syncPreviewPoll = () => {
    stopPreviewPoll();
    if (!unmounted && previewWtId && devServerData?.running) {
      previewPollTimer = setInterval(() => {
        if (!unmounted && previewWtId && !document.hidden) {
          refreshDevServer(previewWtId, { silent: true });
        }
      }, 3000);
    }
  };

  const refreshDevServer = async (wtId, { silent = false } = {}) => {
    if (!wtId) return;
    if (!silent) {
      devServerLoading = true;
      devServerError = '';
      render();
    }
    try {
      const res = await api.worktreeDevServer(wtId, 120);
      if (previewWtId !== wtId || unmounted) return;
      devServerData = res;
      devServerError = '';
      syncPreviewPoll();
    } catch (err) {
      if (previewWtId !== wtId || unmounted) return;
      devServerError = extractErrMessage(err, 'Could not query dev server.');
      stopPreviewPoll();
    } finally {
      devServerLoading = false;
      if (!unmounted) render();
    }
  };

  const openPreviewPanel = async (wt) => {
    if (!wt) return;
    if (previewWtId === wt.id) {
      previewWtId = '';
      devServerData = null;
      devServerError = '';
      stopPreviewPoll();
      render();
      return;
    }
    previewWtId = wt.id;
    devServerData = null;
    devServerError = '';
    domReviewError = '';
    if (!domReviewWorker) domReviewWorker = defaultReviewWorker();
    if (!domReviewFile && diffData?.id === wt.id && Array.isArray(diffData?.files) && diffData.files[0]?.path) {
      domReviewFile = diffData.files[0].path;
    }
    await refreshDevServer(wt.id);
  };

  const triggerDevServerAction = async (wt, action) => {
    if (!wt || devServerBusy) return;
    devServerBusy = true;
    devServerError = '';
    render();
    try {
      const res = await api.worktreeDevServerAction(wt.id, action);
      if (unmounted) return;
      devServerData = res;
      if (action === 'start') {
        previewFrameNonce += 1;
        toast(`Dev server started on port ${res?.port || '—'}`, 'ok', 2800);
      } else {
        toast(`Dev server stopped for ${wt.branch || wt.id}`, 'ok', 2400);
      }
      syncPreviewPoll();
    } catch (err) {
      const msg = extractErrMessage(err, `Dev server ${action} failed.`);
      devServerError = msg;
      toast(`Dev server ${action} failed: ${msg}`, 'err', 4000);
    } finally {
      devServerBusy = false;
      if (!unmounted) render();
    }
  };

  const submitVisualDOMReview = async (wt) => {
    if (!wt || domReviewBusy || wt.is_main) return;
    const selector = domReviewSelector.trim();
    const elementText = domReviewElementText.trim();
    const consoleErrors = domReviewConsoleErrors.trim();
    const note = domReviewNote.trim();
    if (!selector && !elementText && !consoleErrors && !note) {
      domReviewError = 'Provide a selector, element text, console error, or review note.';
      render();
      return;
    }
    const targetFile = domReviewFile.trim() || 'ui/dom-review.md';
    const parts = [];
    if (selector) parts.push(`CSS Selector: ${selector}`);
    if (elementText) parts.push(`Element Text: ${elementText}`);
    if (consoleErrors) parts.push(`Console Errors:\n${consoleErrors}`);
    if (note) parts.push(`Reviewer Note: ${note}`);
    const body = parts.join('\n\n');

    domReviewBusy = true;
    domReviewError = '';
    render();
    try {
      const payload = {
        goal: 'Apply visual DOM review fixes from live preview inspection',
        comments: [{ file: targetFile, body }],
      };
      if (domReviewWorker) payload.worker = domReviewWorker;
      const res = await api.worktreeReview(wt.id, payload);
      domReviewSelector = '';
      domReviewElementText = '';
      domReviewConsoleErrors = '';
      domReviewNote = '';
      toast(`Dispatched visual DOM review on ${wt.branch || wt.id}`, 'ok', 3400);
      ctx.refreshActiveRuns?.();
      ctx.refreshBase?.();
      if (res?.session_id) {
        domReviewBusy = false;
        ctx.navigate(`sessions/${encodeURIComponent(res.session_id)}`);
        return;
      }
    } catch (err) {
      const msg = extractErrMessage(err, 'Visual DOM review dispatch failed.');
      domReviewError = msg;
      toast(`Visual review failed: ${msg}`, 'err', 4200);
    } finally {
      domReviewBusy = false;
      if (!unmounted) render();
    }
  };

  const getCommentsFor = (wtId) => commentsByWt.get(wtId) || [];
  const setCommentsFor = (wtId, list) => {
    if (list && list.length) commentsByWt.set(wtId, list);
    else commentsByWt.delete(wtId);
  };

  const getAvailableWorkers = () => {
    const providers = Array.isArray(ctx.state.providers) ? ctx.state.providers : [];
    const avail = providers.filter((p) => p.available).map((p) => p.name);
    const rest = providers.filter((p) => !p.available).map((p) => p.name);
    return [...new Set([...avail, ...rest].filter(Boolean))];
  };

  const defaultReviewWorker = () => {
    const providers = Array.isArray(ctx.state.providers) ? ctx.state.providers : [];
    const firstAvail = providers.find((p) => p.available)?.name;
    return firstAvail || '';
  };

  // PRs state
  let prsData = null;
  let prsLoading = false;
  let prsError = '';
  let selectedPrNum = null;
  let prDetail = null;
  let prDetailLoading = false;
  let prDetailError = '';

  // Races (Best-of-N) state
  let racesData = null;
  let racesLoading = false;
  let racesError = '';
  let selectedRaceId = '';
  let raceDetail = null;
  let raceDetailLoading = false;
  let raceDetailError = '';
  let raceCleanupLosers = true;
  let pickingCandidateId = '';
  let racePickError = '';
  const collapsedDiffIds = new Set();

  const tabsHost = el('div', { class: 'tabs' });
  const bodyHost = el('div');

  const renderTabs = () => {
    const wtCount = Array.isArray(wtData?.worktrees) ? wtData.worktrees.length : null;
    const prCount = Array.isArray(prsData?.prs) ? prsData.prs.length : null;
    const raceCount = Array.isArray(racesData?.races) ? racesData.races.length : null;
    replace(tabsHost,
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === 'worktrees' ? ' is-active' : ''}`,
        text: wtCount !== null ? `Worktrees (${wtCount})` : 'Worktrees',
        onClick: () => {
          activeTab = 'worktrees';
          window.history.replaceState(null, '', '#/worktrees');
          render();
          if (!wtData && !wtLoading) loadWorktrees();
        },
      }),
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === 'prs' ? ' is-active' : ''}`,
        text: prCount !== null ? `Pull Requests (${prCount})` : 'Pull Requests',
        onClick: () => {
          activeTab = 'prs';
          window.history.replaceState(null, '', '#/worktrees/prs');
          render();
          if (!prsData && !prsLoading) loadPRs();
        },
      }),
      el('button', {
        type: 'button',
        class: `tab-btn${activeTab === 'races' ? ' is-active' : ''}`,
        text: raceCount !== null ? `Races (Best-of-N) (${raceCount})` : 'Races (Best-of-N)',
        onClick: () => {
          activeTab = 'races';
          window.history.replaceState(null, '', selectedRaceId ? `#/worktrees/races/${encodeURIComponent(selectedRaceId)}` : '#/worktrees/races');
          render();
          if (!racesData && !racesLoading) loadRaces();
        },
      })
    );
  };

  const loadWorktrees = async () => {
    wtLoading = true;
    wtError = '';
    render();
    try {
      wtData = await api.worktrees();
    } catch (err) {
      wtError = err?.message || 'Failed to load worktrees.';
    } finally {
      wtLoading = false;
      render();
    }
    if (pendingSelectWtId && Array.isArray(wtData?.worktrees)) {
      const targetId = pendingSelectWtId;
      pendingSelectWtId = '';
      const match = wtData.worktrees.find((w) => w.id === targetId);
      if (match) await loadDiff(match);
    }
  };

  const loadDiff = async (wt) => {
    if (!wt) return;
    selectedWtId = wt.id;
    diffLoading = true;
    diffError = '';
    diffFileFilter = '';
    reviewError = '';
    if (activeComposer && activeComposer.wtId !== wt.id) activeComposer = null;
    if (!reviewWorker) reviewWorker = defaultReviewWorker();
    render();
    try {
      diffData = await api.worktreeDiff(wt.id);
    } catch (err) {
      diffData = null;
      diffError = err?.message || 'Could not load diff.';
    } finally {
      diffLoading = false;
      render();
    }
  };

  const submitReview = async (wt) => {
    if (!wt || reviewBusy || wt.is_main) return;
    const queued = getCommentsFor(wt.id);
    if (!queued.length) {
      toast('Add at least one inline diff comment first', 'warn');
      return;
    }
    reviewBusy = true;
    reviewError = '';
    render();
    try {
      const payload = {
        comments: queued.map((c) => ({
          file: c.file,
          ...(Number.isFinite(c.line) && c.line > 0 ? { line: c.line } : {}),
          body: c.body,
        })),
      };
      if (reviewWorker) payload.worker = reviewWorker;
      const res = await api.worktreeReview(wt.id, payload);
      setCommentsFor(wt.id, []);
      if (activeComposer && activeComposer.wtId === wt.id) activeComposer = null;
      const count = res?.comments_count ?? queued.length;
      const branchLabel = res?.branch || wt.branch || wt.id;
      toast(`Re-prompted worker on ${branchLabel} with ${count} comment${count === 1 ? '' : 's'}`, 'ok', 3600);
      ctx.refreshActiveRuns?.();
      ctx.refreshBase?.();
      if (res?.session_id) {
        reviewBusy = false;
        ctx.navigate(`sessions/${encodeURIComponent(res.session_id)}`);
        return;
      }
      reviewBusy = false;
      render();
    } catch (err) {
      reviewBusy = false;
      const msg = extractErrMessage(err, 'Could not dispatch worktree review.');
      reviewError = msg;
      toast(`Review dispatch failed: ${msg}`, 'err', 4200);
      render();
    }
  };

  const openIntegrateDrawer = (wt) => {
    const statusHost = el('div', { class: 'mt-3' });
    const btn = el('button', { type: 'button', class: 'btn btn-mint', text: 'Confirm Integrate' });
    btn.addEventListener('click', async () => {
      btn.disabled = true;
      btn.textContent = 'Integrating…';
      try {
        const res = await api.worktreeIntegrate(wt.id);
        toast(`Integrated ${wt.branch || wt.id}`, 'ok');
        closeDrawer();
        setCommentsFor(wt.id, []);
        if (activeComposer && activeComposer.wtId === wt.id) activeComposer = null;
        selectedWtId = '';
        diffData = null;
        await loadWorktrees();
        return res;
      } catch (err) {
        const msg = err?.message || 'Integrate failed.';
        replace(statusHost, el('div', { class: 'diag-banner is-err' }, [
          badge(err?.status === 409 ? 'conflict / dirty' : 'error', 'hot'),
          el('span', { class: 'text-sm', text: msg }),
        ]));
        toast(`Integrate failed: ${msg}`, 'err');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Confirm Integrate';
      }
    });

    openDrawer({
      eyebrow: 'WORKTREE INTEGRATE',
      title: wt.branch || wt.id,
      body: el('div', null, [
        el('div', { class: 'detail-kv' }, [
          el('div', { class: 'detail-k', text: 'Branch' }),
          el('div', { class: 'detail-v mono', text: wt.branch || '—' }),
          el('div', { class: 'detail-k', text: 'Path' }),
          el('div', { class: 'detail-v mono', text: wt.path || '—' }),
          el('div', { class: 'detail-k', text: 'HEAD' }),
          el('div', { class: 'detail-v mono', text: wt.head || '—' }),
          el('div', { class: 'detail-k', text: 'Changes' }),
          el('div', { class: 'detail-v mono', text: `${wt.files_changed ?? 0} files (+${wt.additions ?? 0} / -${wt.deletions ?? 0})` }),
        ]),
        el('p', { class: 'text-sm muted mb-3', text: 'Integrates this linked worktree branch into the main repository. Refuses safely if the main working tree is dirty or merge conflicts occur.' }),
        el('div', { class: 'flex gap-2' }, [
          btn,
          el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => closeDrawer() }),
        ]),
        statusHost,
      ]),
    });
  };

  const openDiscardDrawer = (wt) => {
    const forceCheck = el('input', { type: 'checkbox' });
    const statusHost = el('div', { class: 'mt-3' });
    const btn = el('button', { type: 'button', class: 'btn btn-danger', text: 'Confirm Discard' });
    btn.addEventListener('click', async () => {
      btn.disabled = true;
      btn.textContent = 'Discarding…';
      try {
        await api.worktreeDiscard(wt.id, { force: forceCheck.checked });
        toast(`Discarded worktree ${wt.branch || wt.id}`, 'ok');
        closeDrawer();
        setCommentsFor(wt.id, []);
        if (activeComposer && activeComposer.wtId === wt.id) activeComposer = null;
        if (selectedWtId === wt.id) {
          selectedWtId = '';
          diffData = null;
        }
        await loadWorktrees();
      } catch (err) {
        const msg = err?.message || 'Discard failed.';
        replace(statusHost, el('div', { class: 'diag-banner is-err' }, [
          badge(err?.status === 409 ? 'dirty' : 'error', 'hot'),
          el('span', { class: 'text-sm', text: msg }),
        ]));
        toast(`Discard failed: ${msg}`, 'err');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Confirm Discard';
      }
    });

    openDrawer({
      eyebrow: 'WORKTREE DISCARD',
      title: wt.branch || wt.id,
      body: el('div', null, [
        el('div', { class: 'detail-kv' }, [
          el('div', { class: 'detail-k', text: 'Branch' }),
          el('div', { class: 'detail-v mono', text: wt.branch || '—' }),
          el('div', { class: 'detail-k', text: 'Path' }),
          el('div', { class: 'detail-v mono', text: wt.path || '—' }),
          el('div', { class: 'detail-k', text: 'Status' }),
          el('div', { class: 'detail-v' }, [badge(wt.dirty ? 'dirty' : 'clean', wt.dirty ? 'warn' : 'ok')]),
        ]),
        el('p', { class: 'text-sm muted mb-3', text: 'Removes this linked git worktree from disk. Dirty worktrees are protected unless force removal is explicitly checked.' }),
        el('div', { class: 'field' }, [
          el('label', { class: 'check-row' }, [
            forceCheck,
            el('span', { text: 'Force discard uncommitted changes (required if dirty)' }),
          ]),
        ]),
        el('div', { class: 'flex gap-2' }, [
          btn,
          el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => closeDrawer() }),
        ]),
        statusHost,
      ]),
    });
  };

  const renderReviewBar = (wt, queued) => {
    if (!queued.length) return null;
    const workers = getAvailableWorkers();
    if (reviewWorker && !workers.includes(reviewWorker)) workers.unshift(reviewWorker);
    const workerSel = el('select', {
      class: 'select diff-review-worker',
      'aria-label': 'Worker provider for re-prompt',
      disabled: reviewBusy || Boolean(wt?.is_main),
    }, [
      el('option', { value: '', text: 'Worker: auto', selected: reviewWorker === '' }),
      ...workers.map((w) => el('option', { value: w, text: w, selected: w === reviewWorker })),
    ]);
    workerSel.addEventListener('change', () => {
      reviewWorker = workerSel.value;
    });

    const isMain = Boolean(wt?.is_main);
    const countText = `${queued.length} inline comment${queued.length === 1 ? '' : 's'} queued`;

    return el('div', {
      class: 'diff-review-bar',
      role: 'region',
      'aria-label': 'Queued diff review comments',
    }, [
      el('div', { class: 'diff-review-bar-info' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          badge(countText, 'accent'),
          isMain ? badge('main worktree (read-only)', 'warn') : null,
          reviewError ? el('span', { class: 'text-xs text-hot', text: reviewError }) : null,
        ]),
        el('div', { class: 'diff-review-chips' }, queued.map((c) => {
          const shortFile = String(c.file || '').split('/').slice(-1)[0] || c.file;
          return el('span', { class: 'diff-review-chip mono', title: `${c.file}:${c.line} — ${c.body}` }, [
            el('span', { text: `${shortFile}:${c.line}` }),
            el('button', {
              type: 'button',
              class: 'diff-review-chip-rm',
              'aria-label': `Remove comment on ${c.file} line ${c.line}`,
              text: '×',
              disabled: reviewBusy,
              onClick: () => {
                const next = getCommentsFor(selectedWtId).filter((item) => item.id !== c.id);
                setCommentsFor(selectedWtId, next);
                reviewError = '';
                render();
              },
            }),
          ]);
        })),
      ]),
      el('div', { class: 'diff-review-bar-actions' }, [
        workerSel,
        el('button', {
          type: 'button',
          class: 'btn btn-sm',
          text: 'Clear',
          disabled: reviewBusy,
          onClick: () => {
            setCommentsFor(selectedWtId, []);
            if (activeComposer && activeComposer.wtId === selectedWtId) activeComposer = null;
            reviewError = '';
            render();
          },
        }),
        el('button', {
          type: 'button',
          class: 'btn btn-sm btn-primary',
          text: reviewBusy ? 'Re-prompting…' : 'Re-prompt Worker',
          disabled: reviewBusy || isMain,
          title: isMain
            ? 'Re-prompting is only available on linked worktrees'
            : 'Send queued inline comments to re-prompt a worker in this worktree',
          onClick: () => submitReview(wt),
        }),
      ]),
    ]);
  };

  const renderDiffPanel = () => {
    if (!selectedWtId) return null;
    const wt = (wtData?.worktrees || []).find((w) => w.id === selectedWtId);
    const title = diffData?.branch || wt?.branch || selectedWtId;
    const queued = getCommentsFor(selectedWtId);
    const currentComposer = activeComposer && activeComposer.wtId === selectedWtId ? activeComposer : null;

    const commentCtx = {
      comments: queued,
      activeComposer: currentComposer,
      onOpenComposer: ({ key, file, line, side }) => {
        if (activeComposer && activeComposer.wtId === selectedWtId && activeComposer.key === key) {
          activeComposer = null;
          render();
          return;
        }
        activeComposer = { wtId: selectedWtId, key, file, line, side, draft: '' };
        reviewError = '';
        render({ focusComposer: true });
      },
      onDraftChange: (val) => {
        if (activeComposer) activeComposer.draft = val;
      },
      onAddComment: (body) => {
        if (!activeComposer || activeComposer.wtId !== selectedWtId) return;
        const next = [
          ...getCommentsFor(selectedWtId),
          {
            id: nextCommentId++,
            key: activeComposer.key,
            file: activeComposer.file,
            line: activeComposer.line,
            side: activeComposer.side,
            body,
          },
        ];
        setCommentsFor(selectedWtId, next);
        activeComposer = null;
        reviewError = '';
        render();
      },
      onCancelComposer: () => {
        activeComposer = null;
        render();
      },
      onRemoveComment: (commentId) => {
        const next = getCommentsFor(selectedWtId).filter((c) => c.id !== commentId);
        setCommentsFor(selectedWtId, next);
        reviewError = '';
        render();
      },
    };

    const modeTabs = el('div', { class: 'tabs' }, [
      ['unified', 'Unified'],
      ['split', 'Split'],
    ].map(([id, label]) =>
      el('button', {
        type: 'button',
        class: `tab-btn${diffMode === id ? ' is-active' : ''}`,
        text: label,
        onClick: () => {
          diffMode = id;
          render();
        },
      })
    ));

    let bodyNode;
    if (diffLoading) {
      bodyNode = loadingState('Loading diff…');
    } else if (diffError) {
      bodyNode = el('div', { class: 'panel-body' }, [
        el('div', { class: 'diag-banner is-err' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: diffError }),
        ]),
      ]);
    } else {
      const parsedFiles = parseUnifiedDiff(diffData?.diff || '');
      const fileMap = new Map();
      for (const f of parsedFiles) {
        fileMap.set(f.path, { path: f.path, additions: f.additions ?? 0, deletions: f.deletions ?? 0, parsed: f });
      }
      if (Array.isArray(diffData?.files)) {
        for (const f of diffData.files) {
          const existing = fileMap.get(f.path);
          if (existing) {
            existing.additions = f.additions ?? existing.additions;
            existing.deletions = f.deletions ?? existing.deletions;
          } else {
            fileMap.set(f.path, { path: f.path, additions: f.additions ?? 0, deletions: f.deletions ?? 0, parsed: null });
          }
        }
      }
      const summaryFiles = [...fileMap.values()];
      if (!summaryFiles.length) {
        bodyNode = el('div', { class: 'panel-body' }, [
          emptyState('Clean diff', 'No uncommitted or branch differences found for this worktree.'),
        ]);
      } else {
        const pills = el('div', { class: 'diff-file-pills' }, [
          el('button', {
            type: 'button',
            class: `filter-chip${diffFileFilter === '' ? ' is-active' : ''}`,
            text: `All files (${summaryFiles.length})`,
            onClick: () => { diffFileFilter = ''; render(); },
          }),
          ...summaryFiles.map((f) => {
            const fileComments = queued.filter((c) => c.file === f.path).length;
            const suffix = fileComments ? ` · ${fileComments} note${fileComments === 1 ? '' : 's'}` : '';
            return el('button', {
              type: 'button',
              class: `filter-chip${diffFileFilter === f.path ? ' is-active' : ''}`,
              text: `${f.path} (+${f.additions ?? 0}/-${f.deletions ?? 0})${suffix}`,
              onClick: () => { diffFileFilter = f.path; render(); },
            });
          }),
        ]);

        const visible = diffFileFilter
          ? summaryFiles.filter((f) => f.path === diffFileFilter)
          : summaryFiles;

        bodyNode = el('div', { class: 'panel-body' }, [
          diffData?.truncated ? el('div', { class: 'diag-banner is-warn mb-3' }, [
            badge('truncated', 'warn'),
            el('span', { class: 'text-sm', text: 'Diff output exceeded the server safety cap and was truncated.' }),
          ]) : null,
          el('div', { class: 'diff-hint-row mono text-xs muted mb-2', text: 'Click + on any diff line to queue inline review comments and re-prompt a worker in this worktree.' }),
          pills,
          ...visible.map((entry) => {
            const fileCount = queued.filter((c) => c.file === entry.path).length;
            return el('div', { class: 'diff-file-card' }, [
              el('div', { class: 'diff-file-head' }, [
                el('div', { class: 'flex items-center gap-2 wrap' }, [
                  el('span', { class: 'mono text-xs cell-primary', text: entry.path }),
                  fileCount ? badge(`${fileCount} comment${fileCount === 1 ? '' : 's'}`, 'accent') : null,
                ]),
                el('div', { class: 'flex items-center gap-2 mono text-xs' }, [
                  el('span', { class: 'text-mint', text: `+${entry.additions}` }),
                  el('span', { class: 'text-hot', text: `-${entry.deletions}` }),
                ]),
              ]),
              entry.parsed
                ? el('div', { class: 'diff-scroll', dataset: { file: entry.path } }, [
                  diffMode === 'split'
                    ? renderSplitFile(entry.parsed, commentCtx)
                    : renderUnifiedFile(entry.parsed, commentCtx),
                ])
                : el('div', { class: 'panel-body muted text-xs mono', text: 'No unified diff hunks (untracked, binary, or empty file).' }),
            ]);
          }),
        ]);
      }
    }

    return el('section', { class: 'panel diff-panel mt-4' }, [
      el('div', { class: 'panel-head' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          el('h2', { class: 'panel-title', text: `DIFF · ${title}` }),
          diffData?.path ? el('span', { class: 'mono text-xs muted truncate', text: diffData.path }) : null,
        ]),
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          modeTabs,
          diffData?.diff ? el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Copy Diff',
            onClick: () => copyText(diffData.diff, 'Diff copied'),
          }) : null,
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Close',
            onClick: () => {
              selectedWtId = '';
              diffData = null;
              activeComposer = null;
              render();
            },
          }),
        ]),
      ]),
      bodyNode,
      renderReviewBar(wt, queued),
    ]);
  };

  const renderPreviewPanel = () => {
    if (!previewWtId) return null;
    const wt = (wtData?.worktrees || []).find((w) => w.id === previewWtId);
    if (!wt) return null;

    const available = devServerData?.available !== false;
    const running = Boolean(devServerData?.running && devServerData?.preview_url);
    const statusText = devServerData?.status || (devServerLoading ? 'loading' : 'stopped');
    const logs = Array.isArray(devServerData?.logs) ? devServerData.logs : [];
    const previewURL = running
      ? `${devServerData.preview_url}${previewFrameNonce ? `?r=${previewFrameNonce}` : ''}`
      : '';

    const workers = getAvailableWorkers();
    if (domReviewWorker && !workers.includes(domReviewWorker)) workers.unshift(domReviewWorker);

    const fileInput = el('input', {
      type: 'text',
      class: 'input mono',
      placeholder: 'Target relative file (e.g. src/App.tsx or ui/dom-review.md)',
      value: domReviewFile,
      disabled: domReviewBusy || Boolean(wt.is_main),
    });
    fileInput.addEventListener('input', () => { domReviewFile = fileInput.value; });

    const selectorInput = el('input', {
      type: 'text',
      class: 'input mono',
      placeholder: 'CSS selector (e.g. #checkout-btn, .hero-card)',
      value: domReviewSelector,
      disabled: domReviewBusy || Boolean(wt.is_main),
    });
    selectorInput.addEventListener('input', () => { domReviewSelector = selectorInput.value; });

    const elemTextInput = el('input', {
      type: 'text',
      class: 'input',
      placeholder: 'Rendered element text excerpt…',
      value: domReviewElementText,
      disabled: domReviewBusy || Boolean(wt.is_main),
    });
    elemTextInput.addEventListener('input', () => { domReviewElementText = elemTextInput.value; });

    const consoleTa = el('textarea', {
      class: 'textarea mono',
      placeholder: 'Paste browser console errors or warnings (optional)…',
      value: domReviewConsoleErrors,
      disabled: domReviewBusy || Boolean(wt.is_main),
    });
    consoleTa.addEventListener('input', () => { domReviewConsoleErrors = consoleTa.value; });

    const noteTa = el('textarea', {
      class: 'textarea',
      placeholder: 'Describe the visual / DOM bug or change for the agent to fix…',
      value: domReviewNote,
      disabled: domReviewBusy || Boolean(wt.is_main),
    });
    noteTa.addEventListener('input', () => { domReviewNote = noteTa.value; });

    const workerSel = el('select', {
      class: 'select',
      'aria-label': 'Worker provider for visual DOM review',
      disabled: domReviewBusy || Boolean(wt.is_main),
    }, [
      el('option', { value: '', text: 'Worker: auto', selected: domReviewWorker === '' }),
      ...workers.map((w) => el('option', { value: w, text: w, selected: w === domReviewWorker })),
    ]);
    workerSel.addEventListener('change', () => { domReviewWorker = workerSel.value; });

    const domReviewForm = el('form', {
      class: 'dom-review-form mt-4',
      onSubmit: (e) => {
        e.preventDefault();
        submitVisualDOMReview(wt);
      },
    }, [
      el('div', { class: 'flex items-center justify-between gap-2 wrap mb-2' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          el('span', { class: 'mono text-xs cell-primary', text: 'VISUAL DOM REVIEW' }),
          badge('OWASP ASI01 fenced', 'accent'),
          wt.is_main ? badge('main worktree read-only', 'warn') : null,
        ]),
        el('span', { class: 'mono text-xs muted', text: 'Submits to POST /api/worktrees/{id}/review' }),
      ]),
      domReviewError ? el('div', { class: 'diag-banner is-err mb-3' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-xs', text: domReviewError }),
      ]) : null,
      el('div', { class: 'dom-review-grid' }, [
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Target File (relative path)' }),
          fileInput,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'CSS Selector' }),
          selectorInput,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Element Text' }),
          elemTextInput,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Worker' }),
          workerSel,
        ]),
      ]),
      el('div', { class: 'dom-review-grid' }, [
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Console Errors' }),
          consoleTa,
        ]),
        el('div', { class: 'field' }, [
          el('label', { class: 'field-label', text: 'Visual Review Note' }),
          noteTa,
        ]),
      ]),
      el('div', { class: 'flex items-center justify-end gap-2' }, [
        el('button', {
          type: 'submit',
          class: 'btn btn-primary btn-sm',
          text: domReviewBusy ? 'Dispatching…' : 'Send Visual Review to Worker',
          disabled: domReviewBusy || Boolean(wt.is_main),
        }),
      ]),
    ]);

    let devBody;
    if (devServerLoading && !devServerData) {
      devBody = loadingState('Checking worktree dev server…');
    } else if (!available) {
      devBody = el('div', { class: 'panel-body' }, [
        el('div', { class: 'diag-banner is-warn mb-3' }, [
          badge('controller unavailable', 'warn'),
          el('span', { class: 'text-sm', text: 'DevServer controller is not wired on this server instance. Start `uta serve --web` with DevServerManager enabled to launch live loopback previews.' }),
        ]),
        domReviewForm,
      ]);
    } else {
      devBody = el('div', { class: 'panel-body' }, [
        devServerError ? el('div', { class: 'diag-banner is-err mb-3' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: devServerError }),
        ]) : null,
        running
          ? el('div', { class: 'preview-frame-wrap mb-3' }, [
            el('div', { class: 'preview-frame-bar mono text-xs' }, [
              el('span', { class: 'muted', text: `loopback proxy · ${devServerData.preview_url}` }),
              el('div', { class: 'flex items-center gap-2' }, [
                el('button', {
                  type: 'button',
                  class: 'btn btn-ghost btn-sm',
                  text: 'Reload Frame',
                  onClick: () => {
                    previewFrameNonce += 1;
                    render();
                  },
                }),
                el('a', {
                  href: devServerData.preview_url,
                  target: '_blank',
                  rel: 'noopener noreferrer',
                  class: 'btn btn-ghost btn-sm',
                  text: 'Open ↗',
                }),
              ]),
            ]),
            el('iframe', {
              class: 'preview-iframe',
              src: previewURL,
              title: `Live preview for ${wt.branch || wt.id}`,
              sandbox: 'allow-scripts allow-forms allow-popups',
            }),
          ])
          : el('div', { class: 'empty-state mb-3' }, [
            el('h3', { class: 'empty-title', text: 'Dev server stopped' }),
            el('p', { class: 'empty-sub', text: 'Click Start Dev Server to launch a loopback-only reverse-proxied live preview for this worktree.' }),
          ]),
        el('div', { class: 'mb-2 flex items-center justify-between gap-2' }, [
          el('span', { class: 'mono text-xs muted', text: `DEV SERVER LOGS (${logs.length} lines)` }),
          el('button', {
            type: 'button',
            class: 'btn btn-ghost btn-sm',
            text: 'Refresh Logs',
            onClick: () => refreshDevServer(wt.id),
          }),
        ]),
        el('pre', {
          class: 'code-block preview-logs',
          text: logs.length ? logs.join('\n') : '(no dev server log lines yet)',
        }),
        domReviewForm,
      ]);
    }

    return el('section', { class: 'panel preview-panel mt-4' }, [
      el('div', { class: 'panel-head' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          el('h2', { class: 'panel-title', text: `DEV SERVER & LIVE PREVIEW · ${wt.branch || wt.id}` }),
          badge(statusText),
          devServerData?.port ? badge(`127.0.0.1:${devServerData.port}`, 'info') : null,
        ]),
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          available && !running ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-primary',
            text: devServerBusy ? 'Starting…' : 'Start Dev Server',
            disabled: devServerBusy,
            onClick: () => triggerDevServerAction(wt, 'start'),
          }) : null,
          available && running ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-danger',
            text: devServerBusy ? 'Stopping…' : 'Stop Dev Server',
            disabled: devServerBusy,
            onClick: () => triggerDevServerAction(wt, 'stop'),
          }) : null,
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Close',
            onClick: () => {
              previewWtId = '';
              devServerData = null;
              stopPreviewPoll();
              render();
            },
          }),
        ]),
      ]),
      devBody,
    ]);
  };

  const renderWorktreesTab = () => {
    if (wtLoading && !wtData) return loadingState('Discovering git worktrees…');
    if (wtError) {
      return el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: wtError }),
      ]);
    }
    if (!wtData || wtData.available === false) {
      return el('div', { class: 'pr-banner' }, [
        el('div', { class: 'flex items-center gap-2 mb-2' }, [
          badge('git unavailable', 'warn'),
          el('span', { class: 'cell-primary text-sm', text: 'Worktrees are not available in this directory' }),
        ]),
        el('p', { class: 'text-sm muted m-0', text: 'Start `uta serve --web` inside a git repository to inspect linked worktrees, review diffs, and integrate or discard agent branches.' }),
      ]);
    }

    const worktrees = Array.isArray(wtData.worktrees) ? wtData.worktrees : [];
    if (!worktrees.length) {
      return emptyState('No worktrees found', 'Launch a run with "Isolate in git worktree" or create one via git worktree add.');
    }

    const cards = el('div', { class: 'wt-grid' }, worktrees.map((wt) => {
      const isSelected = wt.id === selectedWtId;
      const isPreviewOpen = wt.id === previewWtId;
      const cls = `wt-card${wt.is_main ? ' is-main' : ''}${wt.dirty ? ' is-dirty' : ''}${isSelected || isPreviewOpen ? ' is-selected' : ''}`;
      const vscodeURL = buildIDEDeepLink('vscode', wt.path);
      const cursorURL = buildIDEDeepLink('cursor', wt.path);
      const zedURL = buildIDEDeepLink('zed', wt.path);

      return el('article', { class: cls }, [
        el('div', { class: 'wt-head' }, [
          el('div', { class: 'wt-branch-wrap' }, [
            el('div', { class: 'wt-branch mono', text: wt.branch || '(detached HEAD)' }),
            el('div', { class: 'mono text-xs muted', text: shortID(wt.head, 10) }),
          ]),
          el('div', { class: 'flex items-center gap-1 wrap' }, [
            wt.is_main ? badge('main', 'accent') : badge('linked', 'default'),
            badge(wt.dirty ? 'dirty' : 'clean', wt.dirty ? 'warn' : 'ok'),
          ]),
        ]),
        el('div', { class: 'wt-path-row' }, [
          el('span', { class: 'wt-path mono text-xs muted', title: wt.path || '', text: wt.path || '—' }),
          wt.path ? el('button', {
            type: 'button',
            class: 'btn btn-ghost btn-sm',
            text: 'Copy',
            onClick: () => copyText(wt.path, 'Worktree path copied'),
          }) : null,
        ]),
        el('div', { class: 'wt-stats mono text-xs' }, [
          el('span', { class: 'muted', text: `${wt.files_changed ?? 0} file${wt.files_changed === 1 ? '' : 's'}` }),
          el('span', { class: 'text-mint', text: `+${wt.additions ?? 0}` }),
          el('span', { class: 'text-hot', text: `-${wt.deletions ?? 0}` }),
        ]),
        wt.path ? el('div', { class: 'wt-ide-row' }, [
          el('span', { class: 'mono text-xs muted', text: 'Open in:' }),
          vscodeURL ? el('a', { href: vscodeURL, rel: 'noopener noreferrer', class: 'btn btn-ghost btn-sm wt-ide-link', text: 'VS Code' }) : null,
          cursorURL ? el('a', { href: cursorURL, rel: 'noopener noreferrer', class: 'btn btn-ghost btn-sm wt-ide-link', text: 'Cursor' }) : null,
          zedURL ? el('a', { href: zedURL, rel: 'noopener noreferrer', class: 'btn btn-ghost btn-sm wt-ide-link', text: 'Zed' }) : null,
          el('button', {
            type: 'button',
            class: 'btn btn-ghost btn-sm wt-ide-link',
            text: 'Copy ACP',
            onClick: () => copyText(buildWorktreeACPSnippet(wt), `Copied ACP config for ${wt.branch || wt.id}`),
          }),
        ]) : null,
        el('div', { class: 'wt-actions' }, [
          el('button', {
            type: 'button',
            class: `btn btn-sm${isSelected ? ' btn-primary' : ''}`,
            text: 'Diff',
            onClick: () => loadDiff(wt),
          }),
          el('button', {
            type: 'button',
            class: `btn btn-sm${isPreviewOpen ? ' btn-primary' : ''}`,
            text: isPreviewOpen ? 'Hide Preview' : 'Preview',
            onClick: () => openPreviewPanel(wt),
          }),
          !wt.is_main ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-mint',
            text: 'Integrate',
            onClick: () => openIntegrateDrawer(wt),
          }) : null,
          !wt.is_main ? el('button', {
            type: 'button',
            class: 'btn btn-sm btn-danger',
            text: 'Discard',
            onClick: () => openDiscardDrawer(wt),
          }) : null,
        ]),
      ]);
    }));

    return el('div', null, [cards, renderPreviewPanel(), renderDiffPanel()]);
  };

  const loadPRs = async () => {
    prsLoading = true;
    prsError = '';
    render();
    try {
      prsData = await api.prs();
      const list = Array.isArray(prsData?.prs) ? prsData.prs : [];
      if (list.length && !selectedPrNum) {
        selectedPrNum = list[0].number;
        loadPRDetail(selectedPrNum);
      }
    } catch (err) {
      prsError = err?.message || 'Failed to load pull requests.';
    } finally {
      prsLoading = false;
      render();
    }
  };

  const loadPRDetail = async (num) => {
    if (!num) return;
    selectedPrNum = num;
    prDetailLoading = true;
    prDetailError = '';
    render();
    try {
      prDetail = await api.prDetail(num);
    } catch (err) {
      prDetail = null;
      prDetailError = err?.message || `Failed to load PR #${num}.`;
    } finally {
      prDetailLoading = false;
      render();
    }
  };

  const renderPRDetail = () => {
    if (!selectedPrNum) {
      return el('div', { class: 'session-detail-body' }, [
        emptyState('Select a pull request', 'Pick a PR on the left to inspect CI checks and unresolved review threads.'),
      ]);
    }
    if (prDetailLoading) return loadingState(`Loading PR #${selectedPrNum}…`);
    if (prDetailError) {
      return el('div', { class: 'session-detail-body' }, [
        el('div', { class: 'diag-banner is-err' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: prDetailError }),
        ]),
      ]);
    }
    if (!prDetail || prDetail.available === false) {
      return el('div', { class: 'session-detail-body' }, [
        el('div', { class: 'pr-banner' }, [
          badge('unavailable', 'warn'),
          el('span', { class: 'text-sm', text: prDetail?.error || 'GitHub CLI (gh) unavailable or PR details inaccessible.' }),
        ]),
      ]);
    }

    const prURL = safeExternalURL(prDetail.url);
    const checks = Array.isArray(prDetail.checks) ? prDetail.checks : [];
    const threads = Array.isArray(prDetail.review_threads) ? prDetail.review_threads : [];

    const checksNode = el('section', { class: 'mb-4' }, [
      el('div', { class: 'mono text-xs muted mb-2', text: `CI CHECKS (${checks.length})` }),
      checks.length
        ? el('div', { class: 'table-wrap pr-checks' }, [
          el('table', { class: 'table' }, [
            el('thead', null, [
              el('tr', null, [
                el('th', { text: 'Check' }),
                el('th', { text: 'Status' }),
                el('th', { text: 'Link' }),
              ]),
            ]),
            el('tbody', null, checks.map((c) => {
              const name = c.name || c.context || c.workflow || 'check';
              const state = c.conclusion || c.state || c.status || 'unknown';
              const link = safeExternalURL(c.link || c.url || c.detailsUrl || c.targetUrl);
              return el('tr', null, [
                el('td', { class: 'cell-primary', text: name }),
                el('td', null, [badge(state)]),
                el('td', null, [
                  link ? el('a', { href: link, target: '_blank', rel: 'noopener noreferrer', class: 'text-accent mono text-xs', text: 'Open ↗' }) : el('span', { class: 'muted mono text-xs', text: '—' }),
                ]),
              ]);
            })),
          ]),
        ])
        : el('div', { class: 'muted text-xs', text: 'No CI checks reported for this PR.' }),
    ]);

    const threadsNode = el('section', null, [
      el('div', { class: 'mono text-xs muted mb-2', text: `UNRESOLVED REVIEW THREADS (${threads.length})` }),
      threads.length
        ? el('div', { class: 'thread-list' }, threads.map((th) => {
          const comments = Array.isArray(th.comments) ? th.comments : [];
          const replyTa = el('textarea', {
            class: 'textarea thread-reply-input',
            placeholder: 'Write a reply to this review thread…',
          });
          const replyStatus = el('div', { class: 'mt-2' });
          const replyBtn = el('button', { type: 'button', class: 'btn btn-sm btn-primary', text: 'Send Reply' });

          replyBtn.addEventListener('click', async () => {
            const body = replyTa.value.trim();
            if (!body) {
              replace(replyStatus, el('span', { class: 'text-xs text-warn', text: 'Reply body cannot be empty.' }));
              return;
            }
            replyBtn.disabled = true;
            replyBtn.textContent = 'Sending…';
            try {
              await api.prReply(prDetail.number, { thread_id: th.id, body });
              toast(`Replied to thread on ${th.path || 'PR'}`, 'ok');
              replyTa.value = '';
              await loadPRDetail(prDetail.number);
            } catch (err) {
              const msg = err?.message || 'Reply failed.';
              replace(replyStatus, el('span', { class: 'text-xs text-hot', text: msg }));
              toast(`Reply failed: ${msg}`, 'err');
            } finally {
              replyBtn.disabled = false;
              replyBtn.textContent = 'Send Reply';
            }
          });

          return el('article', { class: 'thread-card' }, [
            el('div', { class: 'thread-head' }, [
              el('div', { class: 'flex items-center gap-2 wrap' }, [
                el('span', { class: 'mono text-xs cell-primary', text: th.path || '(general)' }),
                th.line ? badge(`L${th.line}`, 'accent') : null,
                th.isOutdated ? badge('outdated', 'warn') : null,
              ]),
              el('span', { class: 'mono text-xs muted', text: th.reviewer ? `@${th.reviewer}` : '' }),
            ]),
            th.diffHunk ? el('pre', { class: 'diff-hunk-block mono', text: th.diffHunk }) : null,
            comments.length
              ? el('div', { class: 'thread-comments' }, comments.map((cm) =>
                el('div', { class: 'thread-comment' }, [
                  el('div', { class: 'flex items-center gap-2 mb-1 mono text-xs muted' }, [
                    el('span', { class: 'cell-primary', text: cm.author ? `@${cm.author}` : 'reviewer' }),
                    cm.createdAt ? el('span', { text: fmtRelativeTime(cm.createdAt) }) : null,
                  ]),
                  el('div', { class: 'thread-body', text: cm.body || '' }),
                ])
              ))
              : el('div', { class: 'thread-comment' }, [
                el('div', { class: 'thread-body', text: th.body || '(no comment body)' }),
              ]),
            el('div', { class: 'thread-reply-form' }, [
              replyTa,
              el('div', { class: 'flex items-center justify-between gap-2 mt-2 wrap' }, [
                replyStatus,
                replyBtn,
              ]),
            ]),
          ]);
        }))
        : el('div', { class: 'muted text-xs', text: 'Zero unresolved review threads.' }),
    ]);

    return el('div', null, [
      el('div', { class: 'session-detail-head' }, [
        el('div', { class: 'session-detail-top' }, [
          el('div', null, [
            el('div', { class: 'flex items-center gap-2 wrap' }, [
              el('span', { class: 'mono text-xs text-accent', text: `#${prDetail.number}` }),
              badge(prDetail.state || 'open'),
              el('span', { class: 'mono text-xs muted', text: `${prDetail.head_ref || '—'} → ${prDetail.base_ref || '—'}` }),
            ]),
            el('h2', { class: 'session-detail-goal', text: prDetail.title || `Pull Request #${prDetail.number}` }),
          ]),
          el('div', { class: 'flex items-center gap-2' }, [
            prURL ? el('a', { href: prURL, target: '_blank', rel: 'noopener noreferrer', class: 'btn btn-sm', text: 'GitHub ↗' }) : null,
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Refresh',
              onClick: () => loadPRDetail(prDetail.number),
            }),
          ]),
        ]),
      ]),
      el('div', { class: 'session-detail-body' }, [checksNode, threadsNode]),
    ]);
  };

  const renderPRsTab = () => {
    if (prsLoading && !prsData) return loadingState('Fetching pull requests via gh…');
    if (prsError) {
      return el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: prsError }),
      ]);
    }
    if (!prsData || prsData.available === false) {
      return el('div', { class: 'pr-banner' }, [
        el('div', { class: 'flex items-center gap-2 mb-2 wrap' }, [
          badge('gh unavailable', 'warn'),
          el('span', { class: 'cell-primary text-sm', text: 'GitHub Pull Requests unavailable' }),
        ]),
        prsData?.error ? el('pre', { class: 'code-block mb-2', text: prsData.error }) : null,
        el('p', { class: 'text-sm muted m-0', text: 'Install the GitHub CLI (`gh`) and run `gh auth login` inside a repository with a GitHub remote, then click Refresh.' }),
      ]);
    }

    const prs = Array.isArray(prsData.prs) ? prsData.prs : [];
    if (!prs.length) {
      return emptyState('No pull requests', 'No open or recent pull requests were returned by gh.');
    }

    const list = el('div', { class: 'session-list' }, prs.map((pr) =>
      el('button', {
        type: 'button',
        class: `session-item${pr.number === selectedPrNum ? ' is-selected' : ''}`,
        onClick: () => loadPRDetail(pr.number),
      }, [
        el('div', { class: 'session-item-top' }, [
          el('span', { class: 'mono text-xs text-accent', text: `#${pr.number}` }),
          badge(pr.state || 'open'),
        ]),
        el('div', { class: 'session-item-goal', text: pr.title || `PR #${pr.number}` }),
        el('div', { class: 'session-item-meta' }, [
          el('span', { text: `${pr.head_ref || '—'} → ${pr.base_ref || '—'}` }),
          pr.checks_summary ? badge(pr.checks_summary) : null,
          Number(pr.unresolved_threads) > 0 ? badge(`${pr.unresolved_threads} threads`, 'warn') : null,
        ]),
      ])
    ));

    return el('div', { class: 'split-pane' }, [
      list,
      el('div', { class: 'session-detail' }, [renderPRDetail()]),
    ]);
  };

  // -------------------------------------------------------------------------
  // Races (Best-of-N) Side-by-Side Diff Picker

  const loadRaces = async () => {
    racesLoading = true;
    racesError = '';
    render();
    try {
      racesData = await api.races();
      const list = Array.isArray(racesData?.races) ? racesData.races : [];
      if (pendingSelectRaceId && list.some((r) => r.id === pendingSelectRaceId)) {
        selectedRaceId = pendingSelectRaceId;
        pendingSelectRaceId = '';
      } else if (list.length && (!selectedRaceId || !list.some((r) => r.id === selectedRaceId))) {
        selectedRaceId = list[0].id;
      }
      if (selectedRaceId) {
        loadRaceDetail(selectedRaceId);
      } else {
        raceDetail = null;
      }
    } catch (err) {
      racesError = extractErrMessage(err, 'Failed to load races.');
    } finally {
      racesLoading = false;
      render();
    }
  };

  const loadRaceDetail = async (id) => {
    if (!id) return;
    selectedRaceId = id;
    raceDetailLoading = true;
    raceDetailError = '';
    racePickError = '';
    render();
    try {
      raceDetail = await api.raceDetail(id);
    } catch (err) {
      raceDetail = null;
      raceDetailError = extractErrMessage(err, `Failed to load race ${id}.`);
    } finally {
      raceDetailLoading = false;
      render();
    }
  };

  const pickRaceWinner = async (race, cand) => {
    if (!race || !cand || pickingCandidateId) return;
    pickingCandidateId = cand.id;
    racePickError = '';
    render();
    try {
      const res = await api.racePick(race.id, {
        candidate_id: cand.id,
        cleanup_losers: raceCleanupLosers,
      });
      toast(`Integrated race winner ${cand.id} (${cand.worker || 'worker'})`, 'ok', 3600);
      if (res?.race) {
        raceDetail = res.race;
      }
      pickingCandidateId = '';
      await Promise.all([loadRaces(), loadWorktrees()]);
    } catch (err) {
      pickingCandidateId = '';
      const msg = extractErrMessage(err, 'Could not integrate race winner.');
      racePickError = msg;
      toast(`Pick winner failed: ${msg}`, 'err', 4200);
      render();
    }
  };

  const renderRacesTab = () => {
    if (racesLoading && !racesData) return loadingState('Loading Best-of-N races…');
    if (racesError) {
      return el('div', { class: 'diag-banner is-err' }, [
        badge('error', 'hot'),
        el('span', { class: 'text-sm', text: racesError }),
      ]);
    }
    const races = Array.isArray(racesData?.races) ? racesData.races : [];
    if (!races.length) {
      return emptyState(
        'No Best-of-N races recorded',
        'Run `uta race -g "<goal>" --workers claude,codex,gemini --verify "go test ./..."` to compare multi-vendor candidates side-by-side here.'
      );
    }

    const raceSel = el('select', { class: 'select', 'aria-label': 'Select Best-of-N race' }, races.map((r) => {
      const goalSnip = String(r.goal || r.id).slice(0, 64);
      const pickedMark = r.picked_id ? ` · picked:${r.picked_id}` : r.recommended_id ? ` · rec:${r.recommended_id}` : '';
      return el('option', {
        value: r.id,
        text: `${shortID(r.id, 12)} — ${goalSnip}${pickedMark}`,
        selected: r.id === selectedRaceId,
      });
    }));
    raceSel.addEventListener('change', () => {
      selectedRaceId = raceSel.value;
      window.history.replaceState(null, '', `#/worktrees/races/${encodeURIComponent(selectedRaceId)}`);
      loadRaceDetail(selectedRaceId);
    });

    const cleanupCheck = el('input', { type: 'checkbox', checked: raceCleanupLosers });
    cleanupCheck.addEventListener('change', () => { raceCleanupLosers = cleanupCheck.checked; });

    const selectorBar = el('div', { class: 'race-selector-bar' }, [
      el('span', { class: 'mono text-xs muted', text: 'RACE:' }),
      raceSel,
      el('label', { class: 'check-row text-xs' }, [
        cleanupCheck,
        el('span', { text: 'Clean up losing worktrees on pick' }),
      ]),
    ]);

    if (raceDetailLoading && !raceDetail) {
      return el('div', null, [selectorBar, loadingState(`Loading race ${shortID(selectedRaceId, 12)}…`)]);
    }
    if (raceDetailError) {
      return el('div', null, [
        selectorBar,
        el('div', { class: 'diag-banner is-err' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: raceDetailError }),
        ]),
      ]);
    }
    const race = raceDetail || races.find((r) => r.id === selectedRaceId) || races[0];
    if (!race) return selectorBar;

    const candidates = Array.isArray(race.candidates) ? race.candidates : [];

    const summaryPanel = el('section', { class: 'race-summary-panel' }, [
      el('div', { class: 'flex items-center justify-between gap-2 wrap mb-2' }, [
        el('div', { class: 'flex items-center gap-2 wrap' }, [
          el('span', { class: 'mono text-xs text-accent', text: race.id }),
          badge(race.status || 'completed'),
          race.recommended_id ? badge(`recommended: ${race.recommended_id}`, 'accent') : null,
          race.picked_id ? badge(`picked: ${race.picked_id}`, 'ok') : null,
        ]),
        el('span', { class: 'mono text-xs muted', text: race.created_at ? fmtRelativeTime(race.created_at) : '' }),
      ]),
      el('h2', { class: 'session-detail-goal mb-2', text: race.goal || '(untitled race)' }),
      el('div', { class: 'session-meta-strip' }, [
        el('span', { text: `candidates: ${candidates.length}` }),
        race.verify_cmd ? el('span', { class: 'mono', text: `verify: ${race.verify_cmd}` }) : null,
        race.judge_worker ? el('span', { text: `judge: ${race.judge_worker}` }) : null,
      ]),
      racePickError ? el('div', { class: 'diag-banner is-err mt-3' }, [
        badge('integrate error', 'hot'),
        el('span', { class: 'text-sm', text: racePickError }),
      ]) : null,
    ]);

    if (!candidates.length) {
      return el('div', null, [
        selectorBar,
        summaryPanel,
        emptyState('No candidates in race record', 'This race file has zero recorded candidates.'),
      ]);
    }

    const cards = el('div', { class: 'race-grid' }, candidates.map((cand) => {
      const isRec = Boolean(race.recommended_id && cand.id === race.recommended_id);
      const isPicked = Boolean(race.picked_id && cand.id === race.picked_id);
      const isTampered = Boolean(cand.verify_tampered);
      const isPicking = pickingCandidateId === cand.id;
      const diffCollapsed = collapsedDiffIds.has(cand.id);
      const files = Array.isArray(cand.changed_files) ? cand.changed_files : [];
      const hasScore = Number.isFinite(Number(cand.judge_score)) && Number(cand.judge_score) > 0;
      const hasVerify = Boolean(race.verify_cmd) || cand.verify_passed || isTampered;

      const cardCls = `race-card${isPicked ? ' is-picked' : isRec ? ' is-recommended' : ''}${isTampered ? ' is-tampered' : ''}`;

      return el('article', { class: cardCls }, [
        el('div', { class: 'race-card-head' }, [
          el('div', { class: 'flex items-center justify-between gap-2 wrap' }, [
            el('div', { class: 'flex items-center gap-2 wrap' }, [
              el('span', { class: 'mono text-sm cell-primary', text: cand.id || 'candidate' }),
              cand.worker ? badge(cand.worker, 'info') : null,
              cand.model ? badge(cand.model, 'default') : null,
            ]),
            el('div', { class: 'flex items-center gap-1 wrap' }, [
              isPicked ? badge('PICKED WINNER', 'ok') : null,
              isRec ? badge('RECOMMENDED', 'accent') : null,
              badge(cand.status || 'completed'),
            ]),
          ]),
          el('div', { class: 'flex items-center gap-2 wrap' }, [
            isTampered
              ? badge('TAMPERED', 'hot')
              : hasVerify
                ? badge(cand.verify_passed ? 'VERIFY PASS' : 'VERIFY FAIL', cand.verify_passed ? 'ok' : 'hot')
                : badge('NO VERIFY GATE', 'default'),
            hasScore ? badge(`judge ${Number(cand.judge_score).toFixed(2)} / 1.00`, Number(cand.judge_score) >= 0.75 ? 'ok' : 'warn') : null,
          ]),
        ]),
        el('div', { class: 'race-card-body' }, [
          isTampered ? el('div', { class: 'race-tamper-alert', role: 'alert' }, [
            badge('TAMPERED', 'hot'),
            el('span', {
              text: Array.isArray(cand.tamper_details) && cand.tamper_details.length
                ? `VerifyGuard tampered alert: ${cand.tamper_details.join('; ')}`
                : 'VerifyGuard detected modified tests, skipped assertions, or altered lint/CI rules. Verification disqualified.',
            }),
          ]) : null,
          el('div', { class: 'race-metrics-strip mono' }, [
            el('span', { text: `cost: ${fmtRaceCost(cand.cost_usd)}` }),
            el('span', { text: `latency: ${fmtDuration(cand.latency_ms)}` }),
            (cand.tokens_in || cand.tokens_out) ? el('span', { text: `tokens: ${fmtTokens(cand.tokens_in)}/${fmtTokens(cand.tokens_out)}` }) : null,
            el('span', { text: `files: ${files.length}` }),
          ]),
          cand.judge_rationale ? el('div', null, [
            el('div', { class: 'mono text-xs muted mb-1', text: 'JUDGE RATIONALE' }),
            el('div', { class: 'race-rationale', text: cand.judge_rationale }),
          ]) : null,
          cand.error ? el('div', null, [
            el('div', { class: 'mono text-xs text-hot mb-1', text: 'ERROR' }),
            el('pre', { class: 'code-block', text: cand.error }),
          ]) : null,
          cand.diff_stat ? el('div', null, [
            el('div', { class: 'mono text-xs muted mb-1', text: 'DIFF STAT' }),
            el('pre', { class: 'code-block', text: cand.diff_stat }),
          ]) : null,
          files.length ? el('div', { class: 'flex gap-1 wrap' }, files.slice(0, 12).map((fp) =>
            el('span', { class: 'badge mono', text: fp })
          )) : null,
          el('div', null, [
            el('div', { class: 'flex items-center justify-between gap-2 mb-1 wrap' }, [
              el('div', { class: 'flex items-center gap-2' }, [
                el('span', { class: 'mono text-xs muted', text: 'UNIFIED DIFF' }),
                cand.diff_truncated ? badge('truncated', 'warn') : null,
              ]),
              el('div', { class: 'flex items-center gap-1' }, [
                cand.diff_unified ? el('button', {
                  type: 'button',
                  class: 'btn btn-ghost btn-sm',
                  text: 'Copy Diff',
                  onClick: () => copyText(cand.diff_unified, `Copied diff for ${cand.id}`),
                }) : null,
                el('button', {
                  type: 'button',
                  class: 'btn btn-ghost btn-sm',
                  text: diffCollapsed ? 'Show Diff' : 'Hide Diff',
                  onClick: () => {
                    if (diffCollapsed) collapsedDiffIds.delete(cand.id);
                    else collapsedDiffIds.add(cand.id);
                    render();
                  },
                }),
              ]),
            ]),
            !diffCollapsed ? el('div', { class: 'race-diff-wrap' }, [
              renderReadOnlyUnifiedDiff(cand.diff_unified),
            ]) : null,
          ]),
        ]),
        el('div', { class: 'race-card-foot' }, [
          el('span', { class: 'mono text-xs muted', text: cand.branch || shortID(cand.id, 12) }),
          el('button', {
            type: 'button',
            class: `btn btn-sm${isPicked ? ' btn-mint' : isRec ? ' btn-primary' : ' btn-mint'}`,
            text: isPicked ? 'Winner Integrated ✓' : isPicking ? 'Integrating…' : 'Pick & Integrate Winner',
            disabled: Boolean(pickingCandidateId) || isPicked || isTampered,
            title: isTampered
              ? 'Blocked: candidate triggered verifyguard TAMPERED alert'
              : isPicked
                ? 'Already integrated'
                : `Integrate ${cand.id} into repository`,
            onClick: () => pickRaceWinner(race, cand),
          }),
        ]),
      ]);
    }));

    return el('div', null, [selectorBar, summaryPanel, cards]);
  };

  const render = ({ focusComposer = false } = {}) => {
    const workspace = document.getElementById('workspace');
    const prevWorkspaceScroll = workspace ? workspace.scrollTop : 0;
    const prevDiffScrolls = new Map();
    bodyHost.querySelectorAll('.diff-scroll[data-file]').forEach((node) => {
      prevDiffScrolls.set(node.dataset.file, { top: node.scrollTop, left: node.scrollLeft });
    });

    renderTabs();
    replace(bodyHost, activeTab === 'prs' ? renderPRsTab() : activeTab === 'races' ? renderRacesTab() : renderWorktreesTab());

    bodyHost.querySelectorAll('.diff-scroll[data-file]').forEach((node) => {
      const saved = prevDiffScrolls.get(node.dataset.file);
      if (saved) {
        node.scrollTop = saved.top;
        node.scrollLeft = saved.left;
      }
    });
    if (workspace) workspace.scrollTop = prevWorkspaceScroll;

    if (focusComposer) {
      const composerInput = bodyHost.querySelector('[data-role="diff-composer"]');
      if (composerInput) {
        try { composerInput.focus({ preventScroll: true }); } catch { composerInput.focus(); }
      }
    }
  };

  replace(root,
    viewHeader({
      eyebrow: '10 / WORKTREES, PRS & RACES',
      title: 'Worktrees, Pull Requests & Races',
      subtitle: 'Inspect isolated git worktree diffs, compare Best-of-N race candidates side-by-side, monitor CI checks, and reply to PR review threads.',
      actions: [
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Daemon Terminal',
          onClick: () => ctx.openTerminal && ctx.openTerminal(),
        }),
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Refresh',
          onClick: () => {
            if (activeTab === 'prs') {
              loadPRs();
              if (selectedPrNum) loadPRDetail(selectedPrNum);
            } else if (activeTab === 'races') {
              loadRaces();
            } else {
              loadWorktrees();
              if (selectedWtId) {
                const wt = (wtData?.worktrees || []).find((w) => w.id === selectedWtId);
                if (wt) loadDiff(wt);
              }
              if (previewWtId) {
                refreshDevServer(previewWtId);
              }
            }
          },
        }),
      ],
    }),
    el('div', { class: 'toolbar' }, [tabsHost]),
    bodyHost
  );

  if (activeTab === 'prs') await loadPRs();
  else if (activeTab === 'races') await loadRaces();
  else await loadWorktrees();

  return {
    onParam(param) {
      if (param === 'prs') {
        if (activeTab !== 'prs') {
          activeTab = 'prs';
          render();
          if (!prsData && !prsLoading) loadPRs();
        }
        return;
      }
      if (param === 'races' || (param && param.startsWith('races/'))) {
        const targetRace = param.startsWith('races/') ? param.slice(6) : '';
        if (activeTab !== 'races') {
          activeTab = 'races';
          render();
        }
        if (targetRace) {
          pendingSelectRaceId = targetRace;
          selectedRaceId = targetRace;
        }
        if (!racesData && !racesLoading) {
          loadRaces();
        } else if (targetRace) {
          loadRaceDetail(targetRace);
        }
        return;
      }
      if (activeTab !== 'worktrees') {
        activeTab = 'worktrees';
        render();
      }
      if (param) {
        const list = Array.isArray(wtData?.worktrees) ? wtData.worktrees : [];
        const match = list.find((w) => w.id === param);
        if (match) {
          loadDiff(match);
        } else {
          pendingSelectWtId = param;
          if (!wtLoading) loadWorktrees();
        }
      } else if (!wtData && !wtLoading) {
        loadWorktrees();
      }
    },
    onEvent() {},
    onKey() { return false; },
    unmount() {
      unmounted = true;
      stopPreviewPoll();
    },
  };
}
