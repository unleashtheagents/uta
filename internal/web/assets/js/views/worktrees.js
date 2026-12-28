// 10 / Worktrees & PRs — git worktrees, unified/split diff viewer, integrate/discard drawers, PR checks & review thread replies.
// STRICT CSP / XSS RULE: zero innerHTML, zero inline event/style attributes.

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, loadingState,
  openDrawer, closeDrawer, copyText, toast, shortID, fmtRelativeTime,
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

export async function mount(root, ctx, initialParam = '') {
  let activeTab = initialParam === 'prs' ? 'prs' : 'worktrees';
  let pendingSelectWtId = initialParam && initialParam !== 'prs' ? initialParam : '';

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

  const tabsHost = el('div', { class: 'tabs' });
  const bodyHost = el('div');

  const renderTabs = () => {
    const wtCount = Array.isArray(wtData?.worktrees) ? wtData.worktrees.length : null;
    const prCount = Array.isArray(prsData?.prs) ? prsData.prs.length : null;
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
      const cls = `wt-card${wt.is_main ? ' is-main' : ''}${wt.dirty ? ' is-dirty' : ''}${isSelected ? ' is-selected' : ''}`;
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
        el('div', { class: 'wt-actions' }, [
          el('button', {
            type: 'button',
            class: `btn btn-sm${isSelected ? ' btn-primary' : ''}`,
            text: 'Diff',
            onClick: () => loadDiff(wt),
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

    return el('div', null, [cards, renderDiffPanel()]);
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

  const render = ({ focusComposer = false } = {}) => {
    const workspace = document.getElementById('workspace');
    const prevWorkspaceScroll = workspace ? workspace.scrollTop : 0;
    const prevDiffScrolls = new Map();
    bodyHost.querySelectorAll('.diff-scroll[data-file]').forEach((node) => {
      prevDiffScrolls.set(node.dataset.file, { top: node.scrollTop, left: node.scrollLeft });
    });

    renderTabs();
    replace(bodyHost, activeTab === 'prs' ? renderPRsTab() : renderWorktreesTab());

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
      eyebrow: '10 / WORKTREES & PRS',
      title: 'Worktrees & Pull Requests',
      subtitle: 'Inspect isolated git worktree diffs, integrate or discard branches safely, monitor CI checks, and reply to PR review threads.',
      actions: [
        el('button', {
          type: 'button',
          class: 'btn',
          text: 'Refresh',
          onClick: () => {
            if (activeTab === 'prs') {
              loadPRs();
              if (selectedPrNum) loadPRDetail(selectedPrNum);
            } else {
              loadWorktrees();
              if (selectedWtId) {
                const wt = (wtData?.worktrees || []).find((w) => w.id === selectedWtId);
                if (wt) loadDiff(wt);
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
    unmount() {},
  };
}
