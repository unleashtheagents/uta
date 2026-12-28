// 03 / Approvals — live HITL queue, severity badges, countdown timers, gate choose radios, keyboard triage (A/D/J/K).

import { api } from '../api.js';
import {
  el, replace, viewHeader, badge, emptyState, toast,
  shortID, fmtCountdown, fmtRelativeTime, safeJSON,
} from '../ui.js';

export async function mount(root, ctx) {
  let selectedIdx = 0;
  let tickTimer = null;
  const selectedOptions = new Map();
  const reasonDrafts = new Map();

  const submitDecision = async (item, decision) => {
    const key = `${item.session_id}:${item.action_id}`;
    const option = selectedOptions.get(key) || (item.options && item.options[0]) || '';
    const reason = (reasonDrafts.get(key) || '').trim();
    const payload = {
      session_id: item.session_id,
      action_id: item.action_id,
      decision,
    };
    if (decision === 'deny' || decision === 'denied') {
      payload.deny = true;
      if (reason) payload.reason = reason;
    } else if (option) {
      payload.option = option;
    }
    try {
      await api.hitlAction(payload);
      toast(`${decision === 'approve' ? 'Approved' : 'Denied'} ${item.action || item.action_id}`, decision === 'approve' ? 'ok' : 'warn');
      ctx.state.hitlRecent.unshift({
        action: item.action || item.action_id,
        session_id: item.session_id,
        decision: decision === 'approve' ? 'approved' : 'denied',
        option,
        reason,
        at: Date.now(),
      });
      if (ctx.state.hitlRecent.length > 20) ctx.state.hitlRecent.length = 20;
      const list = await api.hitlPending().catch(() => []);
      if (Array.isArray(list)) ctx.state.hitlPending = list;
      ctx.updateChrome();
      render();
    } catch (err) {
      toast(`HITL action failed: ${err.message}`, 'err');
    }
  };

  const renderCountdowns = () => {
    root.querySelectorAll('[data-deadline]').forEach((node) => {
      node.textContent = fmtCountdown(node.dataset.deadline);
    });
  };

  const render = () => {
    const pending = ctx.state.hitlPending || [];
    const recent = ctx.state.hitlRecent || [];
    if (selectedIdx >= pending.length) selectedIdx = Math.max(0, pending.length - 1);

    const queueNodes = pending.length
      ? pending.map((item, idx) => {
        const key = `${item.session_id}:${item.action_id}`;
        const sev = String(item.severity || 'medium').toLowerCase();
        const cardCls = `hitl-card${sev === 'high' || sev === 'critical' ? ' is-high' : ' is-med'}${idx === selectedIdx ? ' is-selected' : ''}`;
        const options = Array.isArray(item.options) ? item.options : [];
        if (options.length && !selectedOptions.has(key)) selectedOptions.set(key, options[0]);

        const reasonInput = el('input', {
          type: 'text',
          class: 'input',
          value: reasonDrafts.get(key) || '',
          placeholder: 'Optional denial reason…',
          dataset: { role: `reason-${idx}` },
        });
        reasonInput.addEventListener('input', () => reasonDrafts.set(key, reasonInput.value));

        const detailStr = item.detail ? safeJSON(item.detail) : '';

        return el('div', {
          class: cardCls,
          onClick: () => { selectedIdx = idx; },
        }, [
          el('div', { class: 'hitl-head' }, [
            el('div', { class: 'flex items-center gap-2 wrap' }, [
              badge(sev, sev === 'high' || sev === 'critical' ? 'hot' : 'warn'),
              el('span', { class: 'mono cell-primary', text: item.action || 'gate' }),
              el('button', {
                type: 'button',
                class: 'btn btn-sm btn-ghost mono',
                text: `sess ${shortID(item.session_id)}`,
                onClick: () => ctx.navigate(`sessions/${item.session_id}`),
              }),
              item.subtask_id ? badge(`sub ${shortID(item.subtask_id)}`, 'default') : null,
            ]),
            el('div', { class: 'flex items-center gap-2 mono text-xs muted' }, [
              el('span', { text: fmtRelativeTime(item.requested_at) }),
              el('span', { text: '·' }),
              el('span', { dataset: { deadline: item.deadline || '' }, text: fmtCountdown(item.deadline) }),
            ]),
          ]),
          el('p', { class: 'hitl-prompt', text: item.prompt || `Approve ${item.action}?` }),
          detailStr ? el('pre', { class: 'code-block mb-3', text: detailStr }) : null,
          options.length ? el('div', { class: 'hitl-options' }, options.map((opt, oi) => {
            const radio = el('input', {
              type: 'radio',
              name: `opt-${key}`,
              value: opt,
              checked: selectedOptions.get(key) === opt,
            });
            radio.addEventListener('change', () => selectedOptions.set(key, opt));
            return el('label', { class: 'hitl-option' }, [
              radio,
              el('span', { class: 'mono text-xs muted', text: `${oi + 1}.` }),
              el('span', { text: opt }),
            ]);
          })) : null,
          el('div', { class: 'hitl-actions' }, [
            reasonInput,
            el('button', {
              type: 'button',
              class: 'btn btn-mint',
              text: 'Approve (A)',
              onClick: () => submitDecision(item, 'approve'),
            }),
            el('button', {
              type: 'button',
              class: 'btn btn-danger',
              text: 'Deny (D)',
              onClick: () => submitDecision(item, 'deny'),
            }),
          ]),
        ]);
      })
      : [emptyState('Queue is clear', 'No agents are currently waiting for human approval. New gates appear live via SSE.')];

    const recentPanel = el('div', { class: 'panel mt-4' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'Recent Decisions (this browser session)' }),
        badge(`${recent.length}`, 'default'),
      ]),
      el('div', { class: 'panel-body flush' }, [
        recent.length
          ? el('div', { class: 'row-list' }, recent.map((d) =>
            el('div', { class: 'row-item' }, [
              el('div', { class: 'row-item-main' }, [
                el('div', { class: 'row-item-title mono', text: `${d.action}${d.option ? ` → ${d.option}` : ''}` }),
                el('div', {
                  class: 'row-item-meta',
                  text: [shortID(d.session_id), d.reason || '', fmtRelativeTime(d.at)].filter(Boolean).join(' · '),
                }),
              ]),
              badge(d.decision, d.decision === 'approved' ? 'ok' : 'hot'),
            ])
          ))
          : el('div', { class: 'panel-body muted text-sm', text: 'Decisions you submit here are logged in this panel.' }),
      ]),
    ]);

    replace(root,
      viewHeader({
        eyebrow: '03 / APPROVALS',
        title: 'HITL Approval Queue',
        subtitle: 'Triage pending human gates with full payload context. Shortcuts: J/K select, A approve, D deny.',
        actions: [
          badge(`${pending.length} pending`, pending.length ? 'warn' : 'ok'),
          el('button', {
            type: 'button',
            class: 'btn',
            text: 'Refresh',
            onClick: async () => {
              const list = await api.hitlPending().catch(() => []);
              if (Array.isArray(list)) ctx.state.hitlPending = list;
              ctx.updateChrome();
              render();
            },
          }),
        ],
      }),
      ...queueNodes,
      recentPanel
    );
  };

  render();
  tickTimer = setInterval(renderCountdowns, 1000);

  return {
    onEvent(eventName) {
      if (eventName === 'hitl_updated' || eventName === 'snapshot') render();
    },
    onKey(e) {
      const pending = ctx.state.hitlPending || [];
      if (!pending.length) return false;
      const key = e.key.toLowerCase();
      if (key === 'j') {
        selectedIdx = Math.min(pending.length - 1, selectedIdx + 1);
        render();
        return true;
      }
      if (key === 'k') {
        selectedIdx = Math.max(0, selectedIdx - 1);
        render();
        return true;
      }
      if (key === 'a') {
        submitDecision(pending[selectedIdx], 'approve');
        return true;
      }
      if (key === 'd') {
        const input = root.querySelector(`[data-role="reason-${selectedIdx}"]`);
        if (input) input.focus();
        else submitDecision(pending[selectedIdx], 'deny');
        return true;
      }
      return false;
    },
    unmount() {
      if (tickTimer) clearInterval(tickTimer);
    },
  };
}
