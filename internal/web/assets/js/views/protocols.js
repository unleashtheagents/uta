// 09 / Protocols — Interactive MCP Inspector (Tool Tester + Resource Reader + Schema Browser),
// live A2A Agent Card viewer, and copyable Zed/JetBrains/Neovim ACP configs.

import { api } from '../api.js';
import { el, replace, viewHeader, badge, emptyState, copyText, safeJSON, toast } from '../ui.js';

const MUTATING_TOOLS = new Set([
  'uta_run',
  'uta_mission_run',
  'uta_audit',
  'uta_ideas_add',
  'uta_whiteboard_set',
]);

function defaultValueForSchema(prop) {
  if (!prop || typeof prop !== 'object') return null;
  if (prop.default !== undefined) return prop.default;
  if (Array.isArray(prop.enum) && prop.enum.length > 0) return prop.enum[0];
  switch (prop.type) {
    case 'string':
      return '';
    case 'integer':
    case 'number':
      return typeof prop.minimum === 'number' ? prop.minimum : 0;
    case 'boolean':
      return false;
    case 'array':
      return [];
    case 'object':
      return {};
    default:
      return null;
  }
}

function buildTemplateArgs(schema, includeOptional = false) {
  const s = schema && typeof schema === 'object' ? schema : {};
  const props = s.properties && typeof s.properties === 'object' ? s.properties : {};
  const required = new Set(Array.isArray(s.required) ? s.required : []);
  const out = {};
  for (const [key, def] of Object.entries(props)) {
    if (includeOptional || required.has(key)) {
      out[key] = defaultValueForSchema(def);
    }
  }
  return JSON.stringify(out, null, 2);
}

function describeSchemaProps(schema) {
  const s = schema && typeof schema === 'object' ? schema : {};
  const props = s.properties && typeof s.properties === 'object' ? s.properties : {};
  const required = new Set(Array.isArray(s.required) ? s.required : []);
  const reqParts = [];
  const optParts = [];
  for (const [key, def] of Object.entries(props)) {
    const typeLabel = Array.isArray(def?.enum)
      ? def.enum.join('|')
      : (def?.type || 'any');
    const entry = `${key} (${typeLabel})`;
    if (required.has(key)) reqParts.push(entry);
    else optParts.push(entry);
  }
  const parts = [];
  if (reqParts.length) parts.push(`Required: ${reqParts.join(', ')}`);
  if (optParts.length) parts.push(`Optional: ${optParts.join(', ')}`);
  return parts.length ? parts.join(' · ') : 'No parameters (empty JSON object {}).';
}

function extractTemplateParams(uriTemplate) {
  const matches = String(uriTemplate || '').match(/\{([^}]+)\}/g) || [];
  return matches.map((m) => m.slice(1, -1));
}

function substituteTemplate(uriTemplate, values) {
  return String(uriTemplate || '').replace(/\{([^}]+)\}/g, (_, key) => {
    const v = values[key];
    return v ? encodeURIComponent(String(v).trim()) : `{${key}}`;
  });
}

function extractErrMessage(err, fallback = 'Request failed') {
  const raw = err?.message || '';
  if (!raw) return fallback;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.error === 'string' && parsed.error) return parsed.error;
  } catch {
    // plain text error
  }
  return raw;
}

function a2aStateTone(state) {
  const s = String(state || '').toLowerCase();
  if (s === 'completed') return 'ok';
  if (s === 'input-required') return 'warn';
  if (s === 'failed' || s === 'canceled' || s === 'cancelled') return 'hot';
  if (s === 'working' || s === 'submitted') return 'info';
  return 'default';
}

function formatInvokeOutput(resp, mode = 'content') {
  if (!resp) return '';
  if (mode === 'raw') return safeJSON(resp.raw !== undefined ? resp.raw : resp);
  const content = resp.content;
  if (typeof content === 'string') return safeJSON(content);
  return safeJSON(content !== undefined ? content : resp);
}

export async function mount(root) {
  const [mcp, acp, a2a] = await Promise.all([
    api.mcpSchema().catch(() => null),
    api.acpConfig().catch(() => null),
    api.a2aCard().catch(() => null),
  ]);

  const tools = Array.isArray(mcp?.tools) ? mcp.tools : [];
  const resources = Array.isArray(mcp?.resources) ? mcp.resources : [];
  const templates = Array.isArray(mcp?.resource_templates) ? mcp.resource_templates : [];
  const prompts = Array.isArray(mcp?.prompts) ? mcp.prompts : [];

  // ----- Interactive Tool Tester -----
  const testerHost = el('div');
  let selectedToolName = tools[0]?.name || '';
  let argsText = tools[0] ? buildTemplateArgs(tools[0].inputSchema || tools[0].input_schema, false) : '{}';
  let confirmMutating = false;
  let serverForcedConfirm = false;
  let invokeBusy = false;
  let invokeResult = null;
  let invokeError = '';
  let invokeOutputMode = 'content';

  const getSelectedTool = () => tools.find((t) => t.name === selectedToolName) || null;

  const selectTool = (name, focusScroll = false) => {
    const found = tools.find((t) => t.name === name);
    if (!found) return;
    selectedToolName = found.name;
    argsText = buildTemplateArgs(found.inputSchema || found.input_schema, false);
    confirmMutating = false;
    serverForcedConfirm = false;
    invokeResult = null;
    invokeError = '';
    renderTester();
    if (focusScroll) {
      testerHost.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }
  };

  const runToolInvoke = async (textareaEl) => {
    const tool = getSelectedTool();
    if (!tool || invokeBusy) return;
    argsText = textareaEl.value;
    let parsedArgs = {};
    const trimmed = argsText.trim();
    if (trimmed) {
      try {
        parsedArgs = JSON.parse(trimmed);
      } catch (err) {
        invokeError = `Invalid JSON arguments: ${err.message}`;
        invokeResult = null;
        renderTester();
        return;
      }
      if (parsedArgs === null || typeof parsedArgs !== 'object' || Array.isArray(parsedArgs)) {
        invokeError = 'Arguments must be a JSON object.';
        invokeResult = null;
        renderTester();
        return;
      }
    }

    const isMut = MUTATING_TOOLS.has(tool.name) || serverForcedConfirm;
    if (isMut && !confirmMutating) {
      invokeError = `Tool "${tool.name}" can modify state or run agents. Check the confirmation box before invoking.`;
      renderTester();
      return;
    }

    invokeBusy = true;
    invokeError = '';
    renderTester();
    try {
      const payload = { tool: tool.name, arguments: parsedArgs };
      if (confirmMutating) payload.confirm = true;
      const resp = await api.mcpInvoke(payload);
      invokeResult = resp;
      invokeOutputMode = 'content';
      serverForcedConfirm = false;
    } catch (err) {
      invokeResult = null;
      if (err?.status === 409) {
        serverForcedConfirm = true;
        try {
          const parsed = JSON.parse(err.message);
          invokeError = parsed.error || err.message;
        } catch {
          invokeError = err.message;
        }
      } else {
        try {
          const parsed = JSON.parse(err.message);
          invokeError = parsed.error || err.message;
        } catch {
          invokeError = err?.message || 'Tool invocation failed.';
        }
      }
    } finally {
      invokeBusy = false;
      renderTester();
    }
  };

  const renderTester = () => {
    if (!tools.length) {
      replace(testerHost,
        el('div', { class: 'panel' }, [
          el('div', { class: 'panel-head' }, [el('h2', { class: 'panel-title', text: 'Interactive MCP Tool Tester' })]),
          el('div', { class: 'panel-body' }, [
            emptyState('No MCP tools available', 'Could not load tools from /api/mcp/schema.'),
          ]),
        ])
      );
      return;
    }

    const tool = getSelectedTool() || tools[0];
    const schema = tool.inputSchema || tool.input_schema || {};
    const isMutating = MUTATING_TOOLS.has(tool.name) || serverForcedConfirm;

    const selectEl = el('select', {
      class: 'select proto-tool-select',
      'aria-label': 'Select MCP tool',
      onChange: (e) => selectTool(e.target.value, false),
    }, tools.map((t) =>
      el('option', {
        value: t.name,
        selected: t.name === tool.name,
        text: MUTATING_TOOLS.has(t.name) ? `${t.name} (mutating)` : t.name,
      })
    ));

    const textareaEl = el('textarea', {
      class: 'textarea mono proto-args-input',
      rows: 6,
      spellcheck: 'false',
      'aria-label': 'Tool JSON arguments',
      value: argsText,
      onInput: (e) => { argsText = e.target.value; },
    });

    const invokeBtn = el('button', {
      type: 'button',
      class: isMutating ? 'btn btn-danger' : 'btn btn-primary',
      disabled: invokeBusy || (isMutating && !confirmMutating),
      text: invokeBusy ? 'Invoking…' : (isMutating ? 'Confirm & Invoke Tool' : 'Invoke Tool'),
      onClick: () => runToolInvoke(textareaEl),
    });

    let confirmNode = null;
    if (isMutating) {
      confirmNode = el('div', { class: 'proto-confirm-box' }, [
        el('label', { class: 'check-row' }, [
          el('input', {
            type: 'checkbox',
            checked: confirmMutating,
            onChange: (e) => {
              confirmMutating = e.target.checked;
              invokeBtn.disabled = invokeBusy || !confirmMutating;
            },
          }),
          el('span', {
            class: 'text-sm',
            text: `This tool has side effects (runs agents, spends tokens, or writes SQLite state). Confirm invocation of ${tool.name}.`,
          }),
        ]),
      ]);
    }

    let resultNode = null;
    if (invokeError) {
      resultNode = el('div', { class: 'proto-result proto-result-err' }, [
        el('div', { class: 'proto-result-head' }, [
          badge(serverForcedConfirm ? 'confirm required' : 'error', serverForcedConfirm ? 'warn' : 'hot'),
        ]),
        el('pre', { class: 'code-block proto-result-pre', text: invokeError }),
      ]);
    } else if (invokeResult) {
      const ok = invokeResult.ok && !invokeResult.is_error;
      const formatted = formatInvokeOutput(invokeResult, invokeOutputMode);
      resultNode = el('div', { class: 'proto-result' }, [
        el('div', { class: 'proto-result-head' }, [
          el('div', { class: 'proto-result-meta' }, [
            badge(ok ? 'ok' : 'tool error', ok ? 'mint' : 'hot'),
            badge(`${invokeResult.duration_ms ?? 0}ms`, 'default'),
            el('span', { class: 'mono text-xs muted', text: invokeResult.tool || tool.name }),
          ]),
          el('div', { class: 'proto-result-actions' }, [
            el('div', { class: 'tabs' }, [
              el('button', {
                type: 'button',
                class: `tab-btn${invokeOutputMode === 'content' ? ' is-active' : ''}`,
                text: 'Content',
                onClick: () => { invokeOutputMode = 'content'; renderTester(); },
              }),
              el('button', {
                type: 'button',
                class: `tab-btn${invokeOutputMode === 'raw' ? ' is-active' : ''}`,
                text: 'Raw',
                onClick: () => { invokeOutputMode = 'raw'; renderTester(); },
              }),
            ]),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy',
              onClick: () => copyText(formatted, 'Tool output copied'),
            }),
          ]),
        ]),
        el('pre', { class: 'code-block proto-result-pre', text: formatted || '(empty output)' }),
      ]);
    }

    replace(testerHost,
      el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('h2', { class: 'panel-title', text: 'Interactive MCP Tool Tester' }),
          el('div', { class: 'proto-head-badges' }, [
            badge(isMutating ? 'mutating' : 'read-only', isMutating ? 'warn' : 'mint'),
            badge(mcp?.protocol_version ? `MCP ${mcp.protocol_version}` : 'MCP', 'accent'),
          ]),
        ]),
        el('div', { class: 'panel-body' }, [
          el('div', { class: 'proto-invoke-bar' }, [
            selectEl,
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Reset Required',
              onClick: () => {
                argsText = buildTemplateArgs(schema, false);
                renderTester();
              },
            }),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Fill Optional',
              onClick: () => {
                argsText = buildTemplateArgs(schema, true);
                renderTester();
              },
            }),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Format JSON',
              onClick: () => {
                try {
                  argsText = JSON.stringify(JSON.parse(textareaEl.value || '{}'), null, 2);
                  invokeError = '';
                } catch (err) {
                  toast(`Invalid JSON: ${err.message}`, 'warn', 2500);
                }
                renderTester();
              },
            }),
            el('div', { class: 'toolbar-spacer' }),
            invokeBtn,
          ]),
          tool.description ? el('p', { class: 'text-sm muted mb-2', text: tool.description }) : null,
          el('div', { class: 'field mb-3' }, [
            el('label', { class: 'field-label', text: 'Arguments (JSON)' }),
            textareaEl,
            el('span', { class: 'field-hint mono', text: describeSchemaProps(schema) }),
          ]),
          confirmNode,
          resultNode,
        ]),
      ])
    );
  };

  // ----- Interactive Resource Reader -----
  const resourceHost = el('div');
  let activeResourceURI = resources[0]?.uri || 'uta://sessions';
  let activeTemplate = null;
  let templateParamValues = {};
  let resBusy = false;
  let resResult = null;
  let resError = '';

  const readResource = async (uriInputEl) => {
    const uri = (uriInputEl ? uriInputEl.value : activeResourceURI).trim();
    activeResourceURI = uri;
    if (!uri || resBusy) return;
    resBusy = true;
    resError = '';
    renderResourceReader();
    try {
      resResult = await api.mcpResource(uri);
    } catch (err) {
      resResult = null;
      try {
        const parsed = JSON.parse(err.message);
        resError = parsed.error || err.message;
      } catch {
        resError = err?.message || 'Failed to read resource.';
      }
    } finally {
      resBusy = false;
      renderResourceReader();
    }
  };

  const pickResource = (uri, tplObj = null, focusScroll = false) => {
    activeTemplate = tplObj;
    templateParamValues = {};
    activeResourceURI = uri;
    resResult = null;
    resError = '';
    renderResourceReader();
    if (focusScroll) {
      resourceHost.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }
  };

  const renderResourceReader = () => {
    const uriInputEl = el('input', {
      type: 'text',
      class: 'input mono proto-uri-input',
      placeholder: 'uta://sessions or uta://sessions/<id>/trajectory',
      value: activeResourceURI,
      'aria-label': 'MCP resource URI',
      onInput: (e) => { activeResourceURI = e.target.value; },
    });
    uriInputEl.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') readResource(uriInputEl);
    });

    const quickPills = [
      ...resources.map((r) =>
        el('button', {
          type: 'button',
          class: `filter-chip${activeResourceURI === r.uri && !activeTemplate ? ' is-active' : ''}`,
          text: r.uri,
          onClick: () => pickResource(r.uri, null, false),
        })
      ),
      ...templates.map((rt) => {
        const tpl = rt.uriTemplate || rt.uri_template || '';
        return el('button', {
          type: 'button',
          class: `filter-chip${activeTemplate && (activeTemplate.uriTemplate || activeTemplate.uri_template) === tpl ? ' is-active' : ''}`,
          text: tpl,
          onClick: () => pickResource(tpl, rt, false),
        });
      }),
    ];

    let paramInputs = null;
    if (activeTemplate) {
      const tpl = activeTemplate.uriTemplate || activeTemplate.uri_template || '';
      const params = extractTemplateParams(tpl);
      if (params.length) {
        paramInputs = el('div', { class: 'proto-param-row' }, params.map((param) =>
          el('div', { class: 'proto-param-field' }, [
            el('label', { class: 'field-label mono', text: param }),
            el('input', {
              type: 'text',
              class: 'input mono',
              placeholder: `Enter ${param}…`,
              value: templateParamValues[param] || '',
              onInput: (e) => {
                templateParamValues[param] = e.target.value;
                activeResourceURI = substituteTemplate(tpl, templateParamValues);
                uriInputEl.value = activeResourceURI;
              },
            }),
          ])
        ));
      }
    }

    let resOutputNode = null;
    if (resError) {
      resOutputNode = el('div', { class: 'proto-result proto-result-err' }, [
        el('div', { class: 'proto-result-head' }, [badge('error', 'hot')]),
        el('pre', { class: 'code-block proto-result-pre', text: resError }),
      ]);
    } else if (resResult) {
      const contents = Array.isArray(resResult.contents) ? resResult.contents : [];
      resOutputNode = el('div', { class: 'proto-result' }, [
        el('div', { class: 'proto-result-head' }, [
          el('div', { class: 'proto-result-meta' }, [
            badge('ok', 'mint'),
            badge(`${resResult.duration_ms ?? 0}ms`, 'default'),
            el('span', { class: 'mono text-xs muted', text: resResult.uri || activeResourceURI }),
          ]),
          contents.length
            ? el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy',
              onClick: () => copyText(contents.map((c) => safeJSON(c.text || '')).join('\n\n'), 'Resource content copied'),
            })
            : null,
        ]),
        contents.length
          ? el('div', { class: 'proto-res-list' }, contents.map((c) =>
            el('div', { class: 'proto-res-item' }, [
              el('div', { class: 'proto-result-meta mb-2' }, [
                c.mimeType || c.mime_type ? badge(c.mimeType || c.mime_type, 'accent') : null,
                el('span', { class: 'mono text-xs muted', text: c.uri || activeResourceURI }),
              ]),
              el('pre', { class: 'code-block proto-result-pre', text: safeJSON(c.text ?? c.blob ?? '') }),
            ])
          ))
          : el('p', { class: 'text-sm muted', text: 'Resource returned empty contents.' }),
      ]);
    }

    replace(resourceHost,
      el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('h2', { class: 'panel-title', text: 'Interactive MCP Resource Reader' }),
          badge(`${resources.length} static · ${templates.length} templates`, 'default'),
        ]),
        el('div', { class: 'panel-body' }, [
          quickPills.length ? el('div', { class: 'proto-pill-row' }, quickPills) : null,
          paramInputs,
          el('div', { class: 'proto-uri-bar' }, [
            uriInputEl,
            el('button', {
              type: 'button',
              class: 'btn btn-primary',
              disabled: resBusy,
              text: resBusy ? 'Reading…' : 'Read Resource',
              onClick: () => readResource(uriInputEl),
            }),
          ]),
          resOutputNode,
        ]),
      ])
    );
  };

  // ----- A2A Agent Card & Interactive JSON-RPC Tester -----
  const a2aHost = el('div');
  const a2aRpcHost = el('div', { class: 'a2a-rpc-box' });
  let showRawA2A = false;

  const a2aSkills = (() => {
    const fromCard = Array.isArray(a2a?.skills)
      ? a2a.skills.map((s) => ({
        id: s.id || s.name || '',
        name: s.name || s.id || '',
        description: s.description || '',
      })).filter((s) => s.id)
      : [];
    if (fromCard.length) return fromCard;
    return tools.map((t) => ({
      id: t.name,
      name: t.name,
      description: t.description || '',
    }));
  })();

  const schemaForSkill = (skillId) => {
    const found = tools.find((t) => t.name === skillId);
    return found ? (found.inputSchema || found.input_schema || null) : null;
  };

  let a2aMethod = 'message/send';
  let a2aSkill = a2aSkills[0]?.id || '';
  let a2aArgsText = a2aSkill ? buildTemplateArgs(schemaForSkill(a2aSkill), false) : '{}';
  let a2aConfirm = false;
  let a2aTaskId = '';
  let a2aLastTaskId = '';
  let a2aBusy = false;
  let a2aResponse = null;
  let a2aError = '';

  const runA2ARPC = async ({ argsEl = null, taskEl = null, overrideMethod = '', overrideParams = null } = {}) => {
    if (a2aBusy) return;
    const method = overrideMethod || a2aMethod;
    let params = overrideParams;

    if (!params) {
      if (method === 'message/send') {
        const skillName = a2aSkill.trim();
        if (!skillName) {
          a2aError = 'Select or enter a skill name for message/send.';
          a2aResponse = null;
          renderA2ARPC();
          return;
        }
        if (argsEl) a2aArgsText = argsEl.value;
        let parsedArgs = {};
        const trimmed = a2aArgsText.trim();
        if (trimmed) {
          try {
            parsedArgs = JSON.parse(trimmed);
          } catch (err) {
            a2aError = `Invalid JSON arguments: ${err.message}`;
            a2aResponse = null;
            renderA2ARPC();
            return;
          }
          if (parsedArgs === null || typeof parsedArgs !== 'object' || Array.isArray(parsedArgs)) {
            a2aError = 'Arguments must be a JSON object.';
            a2aResponse = null;
            renderA2ARPC();
            return;
          }
        }
        params = { skill: skillName, arguments: parsedArgs };
        if (a2aConfirm) params.confirm = true;
      } else {
        const taskId = (taskEl ? taskEl.value : a2aTaskId).trim();
        a2aTaskId = taskId;
        if (!taskId) {
          a2aError = `Task ID is required for ${method}.`;
          a2aResponse = null;
          renderA2ARPC();
          return;
        }
        params = { id: taskId };
      }
    }

    a2aBusy = true;
    a2aError = '';
    renderA2ARPC();
    const started = performance.now();
    try {
      const rpc = await api.a2aRPC(method, params);
      const elapsedMs = Math.max(0, Math.round(performance.now() - started));
      a2aResponse = { rpc, elapsedMs, method };
      if (rpc?.result?.id) {
        a2aLastTaskId = String(rpc.result.id);
        if (!a2aTaskId) a2aTaskId = a2aLastTaskId;
      }
    } catch (err) {
      a2aResponse = null;
      a2aError = extractErrMessage(err, 'A2A JSON-RPC request failed.');
    } finally {
      a2aBusy = false;
      renderA2ARPC();
    }
  };

  const renderA2ARPC = () => {
    const methodTabs = el('div', { class: 'tabs' }, [
      'message/send',
      'tasks/get',
      'tasks/cancel',
    ].map((m) =>
      el('button', {
        type: 'button',
        class: `tab-btn${a2aMethod === m ? ' is-active' : ''}`,
        text: m,
        onClick: () => {
          a2aMethod = m;
          a2aError = '';
          if (m !== 'message/send' && !a2aTaskId && a2aLastTaskId) {
            a2aTaskId = a2aLastTaskId;
          }
          renderA2ARPC();
        },
      })
    ));

    let formNodes = [];
    if (a2aMethod === 'message/send') {
      const skillMeta = a2aSkills.find((s) => s.id === a2aSkill) || null;
      const skillSchema = schemaForSkill(a2aSkill);
      const isMutating = MUTATING_TOOLS.has(a2aSkill)
        || Boolean(a2aResponse?.rpc?.result?.metadata?.requires_confirm && a2aResponse?.rpc?.result?.metadata?.tool === a2aSkill);

      const skillControl = a2aSkills.length
        ? el('select', {
          class: 'select proto-tool-select',
          'aria-label': 'Select A2A skill',
          onChange: (e) => {
            a2aSkill = e.target.value;
            a2aArgsText = buildTemplateArgs(schemaForSkill(a2aSkill), false);
            a2aConfirm = false;
            a2aError = '';
            renderA2ARPC();
          },
        }, a2aSkills.map((s) =>
          el('option', {
            value: s.id,
            selected: s.id === a2aSkill,
            text: MUTATING_TOOLS.has(s.id) ? `${s.id} (mutating)` : s.id,
          })
        ))
        : el('input', {
          type: 'text',
          class: 'input mono proto-tool-select',
          placeholder: 'Skill name (e.g. uta_status)',
          value: a2aSkill,
          'aria-label': 'A2A skill name',
          onInput: (e) => { a2aSkill = e.target.value; },
        });

      const argsTextarea = el('textarea', {
        class: 'textarea mono a2a-rpc-args',
        rows: 4,
        spellcheck: 'false',
        'aria-label': 'A2A JSON arguments',
        value: a2aArgsText,
        onInput: (e) => { a2aArgsText = e.target.value; },
      });

      const sendBtn = el('button', {
        type: 'button',
        class: isMutating && a2aConfirm ? 'btn btn-danger btn-sm' : 'btn btn-primary btn-sm',
        disabled: a2aBusy,
        text: a2aBusy ? 'Sending…' : 'Send message/send',
        onClick: () => runA2ARPC({ argsEl: argsTextarea }),
      });

      const confirmBox = el('div', { class: isMutating ? 'proto-confirm-box' : 'a2a-confirm-row' }, [
        el('label', { class: 'check-row' }, [
          el('input', {
            type: 'checkbox',
            checked: a2aConfirm,
            onChange: (e) => {
              a2aConfirm = e.target.checked;
              renderA2ARPC();
            },
          }),
          el('span', {
            class: 'text-xs',
            text: isMutating
              ? `confirm: true — required to execute mutating skill "${a2aSkill}" (runs agents or writes state)`
              : 'confirm: true (optional — authorize mutating skill execution)',
          }),
        ]),
      ]);

      formNodes = [
        el('div', { class: 'proto-invoke-bar' }, [
          skillControl,
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Reset Args',
            onClick: () => {
              a2aArgsText = buildTemplateArgs(skillSchema, false);
              renderA2ARPC();
            },
          }),
          el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Format JSON',
            onClick: () => {
              try {
                a2aArgsText = JSON.stringify(JSON.parse(argsTextarea.value || '{}'), null, 2);
                a2aError = '';
              } catch (err) {
                toast(`Invalid JSON: ${err.message}`, 'warn', 2500);
              }
              renderA2ARPC();
            },
          }),
          el('div', { class: 'toolbar-spacer' }),
          sendBtn,
        ]),
        skillMeta?.description ? el('p', { class: 'text-xs muted mb-2', text: skillMeta.description }) : null,
        el('div', { class: 'field mb-2' }, [
          el('label', { class: 'field-label', text: 'Arguments (JSON)' }),
          argsTextarea,
          skillSchema ? el('span', { class: 'field-hint mono', text: describeSchemaProps(skillSchema) }) : null,
        ]),
        confirmBox,
      ];
    } else {
      const isCancel = a2aMethod === 'tasks/cancel';
      const taskInput = el('input', {
        type: 'text',
        class: 'input mono proto-uri-input',
        placeholder: isCancel
          ? 'Enter running A2A task ID (a2a-…) to cancel…'
          : 'Enter A2A task ID (a2a-…) or uta session ID…',
        value: a2aTaskId,
        'aria-label': 'A2A task ID',
        onInput: (e) => { a2aTaskId = e.target.value; },
      });
      taskInput.addEventListener('keydown', (e) => {
        if (e.key === 'Enter') {
          e.preventDefault();
          runA2ARPC({ taskEl: taskInput });
        }
      });

      formNodes = [
        el('div', { class: 'proto-uri-bar' }, [
          taskInput,
          el('button', {
            type: 'button',
            class: isCancel ? 'btn btn-danger btn-sm' : 'btn btn-primary btn-sm',
            disabled: a2aBusy,
            text: a2aBusy ? 'Sending…' : `Send ${a2aMethod}`,
            onClick: () => runA2ARPC({ taskEl: taskInput }),
          }),
        ]),
        a2aLastTaskId ? el('div', { class: 'proto-pill-row mt-2 mb-0' }, [
          el('button', {
            type: 'button',
            class: 'filter-chip',
            text: `Use last task: ${a2aLastTaskId}`,
            onClick: () => {
              a2aTaskId = a2aLastTaskId;
              renderA2ARPC();
            },
          }),
        ]) : null,
      ];
    }

    let resultNode = null;
    if (a2aError) {
      resultNode = el('div', { class: 'proto-result proto-result-err' }, [
        el('div', { class: 'proto-result-head' }, [badge('error', 'hot')]),
        el('pre', { class: 'code-block proto-result-pre', text: a2aError }),
      ]);
    } else if (a2aResponse) {
      const rpc = a2aResponse.rpc || {};
      const hasRpcErr = Boolean(rpc.error);
      const taskRes = rpc.result && typeof rpc.result === 'object' ? rpc.result : null;
      const state = taskRes?.status?.state || '';
      const durMs = taskRes?.metadata?.duration_ms ?? a2aResponse.elapsedMs;
      const formatted = safeJSON(rpc);
      const needsConfirm = state === 'input-required' || Boolean(taskRes?.metadata?.requires_confirm);

      resultNode = el('div', { class: `proto-result${hasRpcErr ? ' proto-result-err' : ''}` }, [
        el('div', { class: 'proto-result-head' }, [
          el('div', { class: 'proto-result-meta' }, [
            hasRpcErr
              ? badge(`rpc error ${rpc.error.code ?? ''}`.trim(), 'hot')
              : badge(state || 'ok', a2aStateTone(state || 'completed')),
            taskRes?.id ? badge(taskRes.id, 'accent') : null,
            badge(`${durMs}ms`, 'default'),
            badge('redacted', 'default'),
          ]),
          el('div', { class: 'proto-result-actions' }, [
            taskRes?.id && a2aResponse.method === 'message/send'
              ? el('button', {
                type: 'button',
                class: 'btn btn-sm',
                text: 'Inspect tasks/get',
                onClick: () => {
                  a2aMethod = 'tasks/get';
                  a2aTaskId = String(taskRes.id);
                  runA2ARPC({ overrideMethod: 'tasks/get', overrideParams: { id: String(taskRes.id) } });
                },
              })
              : null,
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy JSON',
              onClick: () => copyText(formatted, 'A2A JSON-RPC response copied'),
            }),
          ]),
        ]),
        needsConfirm
          ? el('div', { class: 'a2a-rpc-hint text-xs mb-2', text: 'Confirmation required: enable "confirm: true" above and resend to invoke this mutating skill.' })
          : null,
        el('pre', { class: 'code-block proto-result-pre', text: formatted || '(empty response)' }),
      ]);
    }

    replace(a2aRpcHost,
      el('div', { class: 'a2a-rpc-head' }, [
        el('div', { class: 'proto-result-meta' }, [
          el('h3', { class: 'panel-title', text: 'Interactive A2A JSON-RPC Tester' }),
          badge('POST /api/a2a/rpc', 'accent'),
          badge('JSON-RPC 2.0', 'default'),
        ]),
        methodTabs,
      ]),
      ...formNodes,
      resultNode
    );
  };

  const renderA2A = () => {
    renderA2ARPC();
    if (!a2a || typeof a2a !== 'object') {
      replace(a2aHost,
        el('div', { class: 'panel' }, [
          el('div', { class: 'panel-head' }, [el('h2', { class: 'panel-title', text: 'A2A Agent Card & JSON-RPC' })]),
          el('div', { class: 'panel-body' }, [
            el('div', { class: 'muted text-sm', text: 'Could not load /api/a2a/card.' }),
            a2aRpcHost,
          ]),
        ])
      );
      return;
    }

    const cardJSON = safeJSON(a2a);
    const caps = a2a.capabilities || {};
    const skills = Array.isArray(a2a.skills) ? a2a.skills : [];
    const exts = Array.isArray(a2a.extensions) ? a2a.extensions : [];

    replace(a2aHost,
      el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('div', { class: 'proto-result-meta' }, [
            el('h2', { class: 'panel-title', text: 'A2A Agent Card & JSON-RPC' }),
            badge(a2a.version ? `v${a2a.version}` : 'dev', 'mint'),
          ]),
          el('div', { class: 'proto-result-actions' }, [
            el('a', {
              class: 'btn btn-sm',
              href: '/.well-known/agent-card.json',
              target: '_blank',
              rel: 'noopener noreferrer',
              text: 'Open /.well-known/agent-card.json',
            }),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: showRawA2A ? 'Hide Raw JSON' : 'Raw JSON',
              onClick: () => { showRawA2A = !showRawA2A; renderA2A(); },
            }),
            el('button', {
              type: 'button',
              class: 'btn btn-sm',
              text: 'Copy JSON',
              onClick: () => copyText(cardJSON, 'A2A Agent Card JSON copied'),
            }),
          ]),
        ]),
        el('div', { class: 'panel-body' }, [
          el('div', { class: 'a2a-summary' }, [
            el('div', { class: 'a2a-meta-grid' }, [
              el('div', { class: 'mini-stat' }, [
                el('div', { class: 'mini-stat-label', text: 'Agent' }),
                el('div', { class: 'mini-stat-val', text: a2a.name || 'uta' }),
              ]),
              el('div', { class: 'mini-stat' }, [
                el('div', { class: 'mini-stat-label', text: 'Endpoint URL' }),
                el('div', { class: 'mini-stat-val mono text-xs truncate', text: a2a.url || '—' }),
              ]),
              el('div', { class: 'mini-stat' }, [
                el('div', { class: 'mini-stat-label', text: 'Skills (live MCP)' }),
                el('div', { class: 'mini-stat-val', text: String(skills.length) }),
              ]),
              el('div', { class: 'mini-stat' }, [
                el('div', { class: 'mini-stat-label', text: 'Extensions' }),
                el('div', { class: 'mini-stat-val', text: String(exts.length) }),
              ]),
            ]),
            a2a.description ? el('p', { class: 'text-sm muted mt-3 mb-2', text: a2a.description }) : null,
            el('div', { class: 'proto-pill-row' }, [
              badge(`streaming: ${caps.streaming ? 'on' : 'off'}`, caps.streaming ? 'mint' : 'default'),
              badge(`state history: ${caps.stateTransitionHistory ? 'on' : 'off'}`, caps.stateTransitionHistory ? 'mint' : 'default'),
              badge(`push notifications: ${caps.pushNotifications ? 'on' : 'off'}`, caps.pushNotifications ? 'info' : 'default'),
              badge(`in: ${(a2a.defaultInputModes || []).join(', ') || '—'}`, 'default'),
              badge(`out: ${(a2a.defaultOutputModes || []).join(', ') || '—'}`, 'default'),
            ]),
          ]),
          exts.length
            ? el('div', { class: 'grid-cards mt-3' }, exts.map((ext) =>
              el('div', { class: 'a2a-ext-card' }, [
                el('div', { class: 'mono text-accent text-xs truncate', text: ext.uri }),
                ext.description ? el('p', { class: 'text-xs muted mt-1 mb-2', text: ext.description }) : null,
                ext.params ? el('pre', { class: 'code-block', text: safeJSON(ext.params) }) : null,
              ])
            ))
            : null,
          showRawA2A
            ? el('pre', { class: 'code-block proto-result-pre mt-3', text: cardJSON })
            : null,
          a2aRpcHost,
        ]),
      ])
    );
  };

  // ----- MCP Schema Browser -----
  let mcpTab = 'tools';
  const mcpHost = el('div');

  const renderMCP = () => {
    if (!mcp) {
      replace(mcpHost, emptyState('MCP schema unavailable', 'Could not fetch /api/mcp/schema from uta server.'));
      return;
    }
    const tabMap = {
      tools,
      resources,
      resource_templates: templates,
      prompts,
    };
    const list = tabMap[mcpTab] || [];
    const tabs = el('div', { class: 'tabs' }, [
      ['tools', `Tools (${tools.length})`],
      ['resources', `Resources (${resources.length})`],
      ['resource_templates', `Templates (${templates.length})`],
      ['prompts', `Prompts (${prompts.length})`],
    ].map(([id, label]) =>
      el('button', {
        type: 'button',
        class: `tab-btn${mcpTab === id ? ' is-active' : ''}`,
        text: label,
        onClick: () => { mcpTab = id; renderMCP(); },
      })
    ));

    const content = list.length
      ? el('div', { class: 'grid-cards mt-3' }, list.map((item) => {
        const name = item.name || item.uri || item.uriTemplate || item.uri_template || 'item';
        const desc = item.description || '';
        const schema = item.input_schema || item.inputSchema || item.arguments || null;
        let actionBtn = null;
        if (mcpTab === 'tools') {
          actionBtn = el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Test',
            onClick: () => selectTool(item.name, true),
          });
        } else if (mcpTab === 'resources') {
          actionBtn = el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Read',
            onClick: () => pickResource(item.uri, null, true),
          });
        } else if (mcpTab === 'resource_templates') {
          const tpl = item.uriTemplate || item.uri_template || '';
          actionBtn = el('button', {
            type: 'button',
            class: 'btn btn-sm',
            text: 'Open',
            onClick: () => pickResource(tpl, item, true),
          });
        }
        return el('div', { class: 'panel' }, [
          el('div', { class: 'panel-head' }, [
            el('span', { class: 'mono text-accent text-sm truncate', text: name }),
            el('div', { class: 'proto-head-badges' }, [
              mcpTab === 'tools' && MUTATING_TOOLS.has(item.name) ? badge('mutating', 'warn') : null,
              item.mime_type || item.mimeType ? badge(item.mime_type || item.mimeType, 'default') : null,
              actionBtn,
            ]),
          ]),
          el('div', { class: 'panel-body' }, [
            desc ? el('p', { class: 'text-xs muted mb-2', text: desc }) : null,
            schema ? el('pre', { class: 'code-block', text: safeJSON(schema, 520) }) : null,
          ]),
        ]);
      }))
      : el('div', { class: 'muted text-sm mt-3', text: `No ${mcpTab.replace('_', ' ')} advertised.` });

    replace(mcpHost,
      el('div', { class: 'panel' }, [
        el('div', { class: 'panel-head' }, [
          el('h2', { class: 'panel-title', text: 'MCP Server Schema Browser' }),
          badge(mcp.protocol_version ? `MCP ${mcp.protocol_version}` : 'MCP', 'mint'),
        ]),
        el('div', { class: 'panel-body' }, [tabs, content]),
      ])
    );
  };

  renderTester();
  renderResourceReader();
  renderA2A();
  renderMCP();

  // ----- ACP Editor Configuration Snippets -----
  let acpNode;
  if (acp && typeof acp === 'object') {
    const clients = acp.clients && typeof acp.clients === 'object' ? acp.clients : {};
    const clientEntries = Object.entries(clients);
    acpNode = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [
        el('h2', { class: 'panel-title', text: 'ACP v1 Editor Integrations' }),
        badge(acp.command ? `${acp.command} ${(acp.args || []).join(' ')}` : 'uta serve --acp', 'accent'),
      ]),
      el('div', { class: 'panel-body' }, [
        clientEntries.length
          ? el('div', { class: 'grid-cards' }, clientEntries.map(([name, cfg]) => {
            const snippet = typeof cfg === 'string' ? cfg : safeJSON(cfg);
            return el('div', { class: 'panel' }, [
              el('div', { class: 'panel-head' }, [
                el('span', { class: 'panel-title', text: name }),
                el('button', {
                  type: 'button',
                  class: 'btn btn-sm',
                  text: 'Copy',
                  onClick: () => copyText(snippet, `${name} ACP snippet copied`),
                }),
              ]),
              el('div', { class: 'panel-body' }, [
                el('pre', { class: 'code-block', text: snippet }),
              ]),
            ]);
          }))
          : el('pre', { class: 'code-block', text: safeJSON(acp) }),
      ]),
    ]);
  } else {
    acpNode = el('div', { class: 'panel' }, [
      el('div', { class: 'panel-head' }, [el('h2', { class: 'panel-title', text: 'ACP v1 Editor Integrations' })]),
      el('div', { class: 'panel-body muted text-sm', text: 'Could not load /api/acp/config.' }),
    ]);
  }

  replace(root,
    viewHeader({
      eyebrow: '09 / PROTOCOLS',
      title: 'MCP Inspector & A2A Agent Card',
      subtitle: 'Invoke live Model Context Protocol tools, read redacted uta:// resources, test A2A JSON-RPC methods, inspect the Agent Card, and copy ACP editor configs.',
    }),
    testerHost,
    resourceHost,
    a2aHost,
    mcpHost,
    acpNode
  );

  return { unmount() {} };
}
