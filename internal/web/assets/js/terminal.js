// CSP-clean Web Terminal VT Drawer for detached daemon hosts.
// Streams scrollback + live SSE chunks and sends principal-attributed stdin.

import { api, openDaemonStream } from './api.js';
import {
  el, replace, badge, emptyState, loadingState,
  openDrawer, copyText, toast, shortID, fmtRelativeTime,
} from './ui.js';

const MAX_VT_CHARS = 200000;
const ANSI_RE = /\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]/g;

function stripANSI(raw) {
  return String(raw || '')
    .replace(ANSI_RE, '')
    .replace(/\r\n/g, '\n')
    .replace(/\r/g, '\n');
}

function extractErrMessage(err, fallback = 'Daemon request failed') {
  const raw = String(err?.message || '').trim();
  if (!raw) return fallback;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error.trim()) {
      return parsed.error.trim();
    }
  } catch {
    // non-JSON text
  }
  return raw;
}

export function openTerminalDrawer(ctx, { initialHostId = '' } = {}) {
  let hostsData = null;
  let hostsLoading = true;
  let hostsError = '';
  let selectedHostId = initialHostId || '';
  let streamState = 'idle'; // idle | connecting | live | eof | error
  let streamError = '';
  let followTail = true;
  let appendNewline = true;
  let sendingInput = false;
  let stoppingHost = false;
  let outputText = '';
  let stopStream = null;
  let closed = false;

  const container = el('div', { class: 'vt-drawer' });
  let screenEl = null;

  const closeActiveStream = () => {
    if (stopStream) {
      try { stopStream(); } catch { /* ignore */ }
      stopStream = null;
    }
  };

  const appendOutput = (chunk, { reset = false } = {}) => {
    const clean = stripANSI(chunk);
    if (reset) {
      outputText = clean;
    } else {
      outputText += clean;
    }
    if (outputText.length > MAX_VT_CHARS) {
      outputText = outputText.slice(outputText.length - MAX_VT_CHARS);
    }
    if (screenEl) {
      screenEl.textContent = outputText || '(waiting for host output…)';
      if (followTail) {
        screenEl.scrollTop = screenEl.scrollHeight;
      }
    }
  };

  const connectHost = (hostId) => {
    closeActiveStream();
    selectedHostId = hostId || '';
    outputText = '';
    streamError = '';
    if (!selectedHostId) {
      streamState = 'idle';
      render();
      return;
    }
    streamState = 'connecting';
    render();
    stopStream = openDaemonStream(selectedHostId, {
      onOpen: () => {
        if (closed) return;
        streamState = 'live';
        streamError = '';
        render();
      },
      onScrollback: (msg) => {
        if (closed) return;
        appendOutput(msg?.data || '', { reset: true });
      },
      onChunk: (msg) => {
        if (closed) return;
        appendOutput(msg?.data || '', { reset: false });
      },
      onEOF: () => {
        if (closed) return;
        streamState = 'eof';
        render();
      },
      onError: (err) => {
        if (closed) return;
        streamState = 'error';
        streamError = extractErrMessage(err, 'Stream disconnected');
        render();
      },
    });
  };

  const loadHosts = async ({ reconnect = true } = {}) => {
    hostsLoading = true;
    hostsError = '';
    render();
    try {
      hostsData = await api.daemonHosts();
      const hosts = Array.isArray(hostsData?.hosts) ? hostsData.hosts : [];
      if (hosts.length) {
        if (!selectedHostId || !hosts.some((h) => h.id === selectedHostId)) {
          selectedHostId = hosts[0].id;
          if (reconnect) connectHost(selectedHostId);
        } else if (reconnect && !stopStream) {
          connectHost(selectedHostId);
        }
      } else {
        selectedHostId = '';
        closeActiveStream();
        streamState = 'idle';
      }
    } catch (err) {
      hostsError = extractErrMessage(err, 'Could not reach daemon hosts API');
    } finally {
      hostsLoading = false;
      render();
    }
  };

  const sendRawInput = async (raw, label = 'Input sent') => {
    if (!selectedHostId || sendingInput || !raw) return;
    sendingInput = true;
    render();
    try {
      const res = await api.daemonHostInput(selectedHostId, raw);
      const who = res?.principal ? ` (${res.principal})` : '';
      toast(`${label}${who}`, 'ok', 2000);
    } catch (err) {
      toast(`Stdin failed: ${extractErrMessage(err)}`, 'err', 3600);
    } finally {
      sendingInput = false;
      render();
    }
  };

  const stopSelectedHost = async () => {
    if (!selectedHostId || stoppingHost) return;
    stoppingHost = true;
    render();
    try {
      await api.daemonHostStop(selectedHostId);
      toast(`Stopped daemon host ${shortID(selectedHostId, 12)}`, 'ok', 2600);
      closeActiveStream();
      streamState = 'eof';
      await loadHosts({ reconnect: false });
    } catch (err) {
      toast(`Stop host failed: ${extractErrMessage(err)}`, 'err', 3600);
    } finally {
      stoppingHost = false;
      render();
    }
  };

  const render = () => {
    if (closed) return;

    if (hostsLoading && !hostsData) {
      replace(container, loadingState('Discovering detached daemon hosts…'));
      return;
    }
    if (hostsError) {
      replace(container, el('div', null, [
        el('div', { class: 'diag-banner is-err mb-3' }, [
          badge('error', 'hot'),
          el('span', { class: 'text-sm', text: hostsError }),
        ]),
        el('button', { type: 'button', class: 'btn btn-sm', text: 'Retry', onClick: () => loadHosts() }),
      ]));
      return;
    }
    if (!hostsData || hostsData.available === false) {
      replace(container, el('div', null, [
        emptyState(
          'Daemon controller unavailable',
          'Start a detached uta daemon (`uta daemon start`) and wire it into `uta serve --web` to attach to live PTY hosts here.'
        ),
        el('div', { class: 'mt-3' }, [
          el('button', { type: 'button', class: 'btn btn-sm', text: 'Refresh', onClick: () => loadHosts() }),
        ]),
      ]));
      return;
    }

    const hosts = Array.isArray(hostsData.hosts) ? hostsData.hosts : [];
    if (!hosts.length) {
      replace(container, el('div', null, [
        emptyState('No detached daemon hosts', 'No running or recent daemon host sessions were reported.'),
        el('div', { class: 'mt-3' }, [
          el('button', { type: 'button', class: 'btn btn-sm', text: 'Refresh', onClick: () => loadHosts() }),
        ]),
      ]));
      return;
    }

    const selectedHost = hosts.find((h) => h.id === selectedHostId) || hosts[0];
    const hostSel = el('select', { class: 'select vt-host-select', 'aria-label': 'Select daemon host' }, hosts.map((h) =>
      el('option', {
        value: h.id,
        text: `${h.name || shortID(h.id, 12)} · ${h.status || 'running'}${h.pid ? ` (pid ${h.pid})` : ''}`,
        selected: h.id === selectedHost.id,
      })
    ));
    hostSel.addEventListener('change', () => connectHost(hostSel.value));

    const streamTone = streamState === 'live' ? 'ok' : streamState === 'error' ? 'hot' : streamState === 'connecting' ? 'info' : 'default';

    const topBar = el('div', { class: 'vt-bar' }, [
      hostSel,
      badge(selectedHost.status || 'unknown'),
      badge(`sse:${streamState}`, streamTone),
      el('button', {
        type: 'button',
        class: 'btn btn-sm',
        text: 'Refresh',
        onClick: () => loadHosts({ reconnect: false }),
      }),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger',
        text: stoppingHost ? 'Stopping…' : 'Stop Host',
        disabled: stoppingHost || selectedHost.status === 'stopped' || selectedHost.status === 'exited',
        onClick: () => stopSelectedHost(),
      }),
    ]);

    const metaStrip = el('div', { class: 'session-meta-strip mb-3' }, [
      el('span', { text: `id: ${selectedHost.id}` }),
      selectedHost.pid ? el('span', { text: `pid: ${selectedHost.pid}` }) : null,
      selectedHost.command ? el('span', { text: `cmd: ${selectedHost.command}` }) : null,
      selectedHost.started_at ? el('span', { text: `started: ${fmtRelativeTime(selectedHost.started_at)}` }) : null,
      selectedHost.session_id ? el('button', {
        type: 'button',
        class: 'btn btn-ghost btn-sm',
        text: `Session ${shortID(selectedHost.session_id)} →`,
        onClick: () => ctx?.navigate && ctx.navigate(`sessions/${encodeURIComponent(selectedHost.session_id)}`),
      }) : null,
    ]);

    const ctrlRow = el('div', { class: 'flex items-center justify-between gap-2 wrap mb-2' }, [
      el('div', { class: 'flex items-center gap-2 wrap' }, [
        el('button', {
          type: 'button',
          class: `filter-chip${followTail ? ' is-active' : ''}`,
          text: followTail ? 'Follow: ON' : 'Follow: OFF',
          onClick: () => {
            followTail = !followTail;
            render();
            if (followTail && screenEl) screenEl.scrollTop = screenEl.scrollHeight;
          },
        }),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          text: 'Reconnect',
          onClick: () => connectHost(selectedHost.id),
        }),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          text: 'Clear',
          onClick: () => {
            outputText = '';
            if (screenEl) screenEl.textContent = '';
          },
        }),
        el('button', {
          type: 'button',
          class: 'btn btn-ghost btn-sm',
          text: 'Copy',
          onClick: () => copyText(outputText, 'Terminal output copied'),
        }),
      ]),
      el('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger',
        text: 'Send Ctrl-C',
        disabled: sendingInput || selectedHost.status === 'stopped' || selectedHost.status === 'exited',
        onClick: () => sendRawInput('\x03', 'Sent Ctrl-C'),
      }),
    ]);

    screenEl = el('pre', {
      class: 'vt-screen mono',
      role: 'log',
      'aria-live': 'polite',
      text: outputText || (streamState === 'connecting' ? 'Connecting to host scrollback…' : '(no output yet)'),
    });

    const inputEl = el('input', {
      type: 'text',
      class: 'input vt-stdin-input mono',
      placeholder: 'Send stdin line to detached daemon host…',
      autocomplete: 'off',
      spellcheck: 'false',
      disabled: sendingInput || selectedHost.status === 'stopped' || selectedHost.status === 'exited',
    });
    const nlCheck = el('input', { type: 'checkbox', checked: appendNewline });
    nlCheck.addEventListener('change', () => { appendNewline = nlCheck.checked; });

    const submitStdin = async (e) => {
      if (e) e.preventDefault();
      const val = inputEl.value;
      if (!val && !appendNewline) return;
      const payload = appendNewline ? `${val}\n` : val;
      inputEl.value = '';
      await sendRawInput(payload, 'Stdin sent');
    };

    const form = el('form', { class: 'vt-input-form mt-3', onSubmit: submitStdin }, [
      el('div', { class: 'vt-input-row' }, [
        inputEl,
        el('button', {
          type: 'submit',
          class: 'btn btn-primary btn-sm',
          text: sendingInput ? 'Sending…' : 'Send',
          disabled: sendingInput || selectedHost.status === 'stopped' || selectedHost.status === 'exited',
        }),
      ]),
      el('div', { class: 'flex items-center justify-between gap-2 wrap mt-2' }, [
        el('label', { class: 'check-row text-xs' }, [
          nlCheck,
          el('span', { text: 'Append newline (↵)' }),
        ]),
        el('span', { class: 'vt-audit-note mono text-xs muted', text: 'Audited stdin · attributed to web principal' }),
      ]),
    ]);

    replace(container, el('div', null, [
      topBar,
      metaStrip,
      streamError ? el('div', { class: 'diag-banner is-err mb-2' }, [
        badge('stream', 'hot'),
        el('span', { class: 'text-xs', text: streamError }),
      ]) : null,
      ctrlRow,
      screenEl,
      form,
    ]));

    if (followTail && screenEl) {
      screenEl.scrollTop = screenEl.scrollHeight;
    }
  };

  openDrawer({
    eyebrow: 'DETACHED DAEMON HOSTS',
    title: 'Web Terminal VT Pane',
    body: container,
    onClose: () => {
      closed = true;
      closeActiveStream();
    },
  });

  loadHosts({ reconnect: true });
}
