(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const families = ['claude', 'codex'];
  const familyName = family => ({ claude:'Claude', codex:'Codex' }[family] || family);
  const className = value => ({ dsh:'DSH' }[value] || value);
  const time = value => value && !value.startsWith('0001-') ? new Date(value).toLocaleString() : '—';
  const state = { records:[], status:null, family:'claude', drafts:{}, checked:new Set(), busy:false, loading:false, timer:0, previewTimer:0, sequence:0, editorStamp:'', gateDirty:false, search:'' };
  try {
    const saved = localStorage.getItem('custom-header:family');
    if (saved === 'claude' || saved === 'codex') state.family = saved;
  } catch { /* storage can be unavailable inside the management frame */ }
  function el(tag, text, className) {
    const node = document.createElement(tag);
    if (text !== undefined) node.textContent = text;
    if (className) node.className = className;
    return node;
  }
  function notice(text, error = false) { $('notice').textContent = text; $('notice').className = 'notice' + (error ? ' error' : ''); }
  function matchesSearch(record) {
    if (!state.search) return true;
    const haystack = [record.id, record.caller_id, record.key_label, record.headers?.['User-Agent'], record.headers?.Originator].filter(Boolean).join(' ').toLowerCase();
    return haystack.includes(state.search);
  }
  function visibleRecords() { return state.records.filter(r => r.family === state.family && matchesSearch(r)); }
  function activeToken(family) {
    const active = state.status?.applied?.[family];
    return active ? active.record.id + ':' + active.applied_at : '';
  }
  function sourceName(source) { return ({ snapshot:'来自快照', edited:'快照经修改', manual:'纯手动' })[source?.kind] || '来自快照'; }
  function createDraft(family, record, source, dirty = false) {
    return {
      family, headers:{ ...record?.headers }, turn_metadata:{ ...record?.turn_metadata }, timezone:record?.timezone || '',
      source_record_id:source?.record_id || '', sourceLabel:source?.record?.key_label || record?.key_label || '',
      dirty, baseToken:activeToken(family), version:++state.sequence, formVersion:++state.sequence,
      preview:null, pendingVersion:null
    };
  }
  function resetFromActive(family) {
    const active = state.status?.applied?.[family];
    state.drafts[family] = createDraft(family, active?.record, active?.source);
  }
  function draftPayload(draft) {
    const filled = values => Object.fromEntries(Object.entries(values).filter(([, value]) => value.trim() !== ''));
    return { family:draft.family, headers:filled(draft.headers), turn_metadata:filled(draft.turn_metadata), ...(draft.family === 'codex' ? { timezone:draft.timezone.trim() } : {}), ...(draft.source_record_id ? { source_record_id:draft.source_record_id } : {}) };
  }
  function missingCodexFields(draft) {
    if (draft?.family !== 'codex') return [];
    return ['Originator', 'User-Agent', 'X-Codex-Beta-Features'].filter(name => !draft.headers?.[name]?.trim())
      .concat(draft.turn_metadata?.installation_id?.trim() ? [] : ['installation_id']);
  }
  function mayReplaceDraft() {
    return !state.drafts[state.family]?.dirty || window.confirm('当前渠道有未保存的修改，是否放弃这些修改？');
  }
  function invalidateDraft(draft) {
    draft.version = ++state.sequence; draft.preview = null; draft.pendingVersion = null;
  }
  function changed(draft) {
    draft.dirty = true; invalidateDraft(draft);
    renderDraftInfo(); renderComparison(); renderControls();
    clearTimeout(state.previewTimer);
    state.previewTimer = setTimeout(loadPreview, 350);
  }
  function valueCell(item, kind) {
    const cell = el('td');
    const missing = { native:'无固定内置默认值', record:'未填写', input:'输入未包含', prediction:'预计不包含', plugin:'插件输出未包含', log:'日志未记录' };
    if (item.state === 'value') cell.append(el('code', item.value === '' ? '（空字符串）' : item.value));
    else cell.append(el('span', item.state === 'unknown' ? '无法确定' : missing[kind], item.state === 'unknown' ? 'conflict' : 'muted'));
    if (item.source) cell.append(el('p', item.source, 'field-note'));
    if (item.reason) cell.append(el('p', item.reason, 'field-note'));
    return cell;
  }
  function locationDetails(locations) {
    const details = el('details', undefined, 'metadata-locations');
    details.append(el('summary', '按位置查看输入与预测'));
    const table = el('table'), head = el('thead'), heading = el('tr'), body = el('tbody');
    for (const title of ['位置', '请求输入', '应用预测']) heading.append(el('th', title));
    head.append(heading); table.append(head);
    const labels = { header:'请求头轮次元数据', body_turn_metadata:'正文轮次元数据', body_installation_id:'正文 installation-id 镜像' };
    for (const item of locations) {
      const row = el('tr'); row.dataset.location = item.location;
      row.append(el('td', labels[item.location]), valueCell(item.input, 'input'), valueCell(item.final, 'prediction'));
      body.append(row);
    }
    table.append(body); details.append(table); return details;
  }
  function comparisonTable(rows) {
    const table = el('table'), head = el('thead'), tr = el('tr');
    table.className = 'configuration-comparison';
    for (const title of ['字段', '编辑值', '原生值（内置默认）', '应用预测（当前草稿）']) tr.append(el('th', title));
    head.append(tr); table.append(head);
    const body = el('tbody');
    for (const row of rows) {
      const tr = el('tr'); tr.dataset.field = row.name; tr.append(el('td', row.name));
      const result = valueCell(row.final, 'prediction');
      tr.append(valueCell(row.record, 'record'), valueCell(row.native, 'native'), result);
      if (row.record.state === 'value' && row.final.state === 'value' && row.record.value !== row.final.value) tr.className = 'changed';
      body.append(tr);
      if (row.locations?.length) {
        const detailRow = el('tr'), cell = el('td'); cell.colSpan = 4;
        cell.append(locationDetails(row.locations)); detailRow.append(cell); body.append(detailRow);
      }
    }
    table.append(body); const scroll = el('div', undefined, 'table-scroll'); scroll.append(table); return scroll;
  }
  function derivedCell(field, item, mappings, kind) {
    if (item.state !== 'value' || field.name !== 'workspaces') return valueCell(item, kind);
    const cell = el('td');
    if (!item.paths?.length) { cell.append(el('code', '（空对象）')); return cell; }
    const list = el('ul', undefined, 'workspace-paths');
    list.tabIndex = 0; list.setAttribute('aria-label', mappings?.length ? '工作区路径改写对照' : '工作区完整路径');
    if (mappings?.length) {
      for (const pair of mappings) {
        const row = el('li');
        row.append(el('code', pair.from), el('span', '→', 'path-arrow'), el('code', pair.to));
        list.append(row);
      }
    } else {
      for (const path of item.paths) { const row = el('li'); row.append(el('code', path)); list.append(row); }
    }
    cell.append(list); return cell;
  }
  function renderDerived(container, fields, title, className, scenario) {
    if (!fields) return;
    const kind = className === 'derived-reference' ? 'log' : className === 'derived-plugin' ? 'plugin' : 'prediction';
    const resultLabel = { log:'发送前日志', plugin:'插件处理结果', prediction:'应用预测' }[kind];
    const section = el('section', undefined, `derived-section ${className}`);
    section.append(el('h3', title), el('p', `${fields.source}。${fields.message || ''}`, 'muted'));
    if (scenario?.kind === 'latest') section.append(el('p', `${scenario.reference_scope === 'channel' ? '渠道最近请求' : '来源 key 最近请求'} · ${scenario.key_label} · ${familyName(scenario.provider)} · ${time(scenario.started_at)}${fields.attempt ? ` · 第 ${fields.attempt} 次尝试` : ''}`, 'field-note'));
    const ua = fields.user_agent;
    const line = el('p', undefined, 'derived-ua');
    line.append(el('span', kind === 'log' ? '日志中的 User-Agent：' : kind === 'prediction' ? '派生规则使用的草稿 User-Agent：' : '插件处理时的 User-Agent：'));
    line.append(el('code', ua.state === 'value' ? (ua.value || '（空字符串）') : (ua.reason || '无法确定')));
    if (fields.platform) line.append(el('span', ` · ${fields.platform}`));
    section.append(line);
    const comparison = fields.fields.some(field => field.input);
    const table = el('table'), head = el('thead'), header = el('tr');
    for (const text of comparison ? ['派生字段 / 位置', '请求输入', resultLabel] : ['派生字段 / 位置', resultLabel]) header.append(el('th', text));
    head.append(header); table.append(head);
    const body = el('tbody');
    for (const field of fields.fields) {
      const row = el('tr'), name = el('td');
      row.dataset.field = field.name; row.dataset.location = field.location;
      name.append(el('code', field.name), el('p', field.location === 'header' ? 'Header · X-Codex-Turn-Metadata' : '正文 · client_metadata.x-codex-turn-metadata', 'field-note'));
      row.append(name);
      if (comparison) row.append(derivedCell(field, field.input || { state:'unknown' }, null, 'input'));
      row.append(derivedCell(field, field.value, field.path_mappings, kind));
      body.append(row);
    }
    table.append(body);
    const scroll = el('div', undefined, 'table-scroll'); scroll.append(table);
    section.append(scroll); container.append(section);
  }
  function renderEnvironmentTime(container, report, title, className) {
    if (!report) return;
    const kind = className === 'timezone-reference' ? 'log' : className === 'timezone-plugin' ? 'plugin' : 'prediction';
    const section = el('section', undefined, 'derived-section ' + className);
    section.append(el('h3', title));
    const result = report.result || report;
    section.append(el('p', result.message, 'muted'));
    const table = el('table'), head = el('thead'), header = el('tr'), body = el('tbody');
    for (const label of report.input ? ['环境字段', '请求输入', '应用预测'] : ['环境字段', '观测值']) header.append(el('th', label));
    head.append(header); table.append(head);
    for (const name of ['timezone', 'current_date']) {
      const row = el('tr'); row.dataset.field = name; row.append(el('td', name));
      if (report.input) row.append(valueCell(report.input[name] || { state:'unknown' }, 'input'));
      row.append(valueCell(result[name] || { state:'unknown' }, kind)); body.append(row);
    }
    table.append(body);
    const scroll = el('div', undefined, 'table-scroll'); scroll.append(table); section.append(scroll);
    container.append(section);
  }
  function renderPreview(container, preview) {
    if (!preview) { container.append(el('p', '正在计算请求头并读取日志参考…', 'muted')); return; }
    if (preview.error) { container.append(el('p', preview.error, 'conflict')); return; }
    const s = preview.scenario;
    container.append(el('p', `${s.kind === 'baseline' ? '公共基线' : '最近路由'} · ${familyName(s.provider)} · ${s.protocol}${s.model ? ` · ${s.model}` : ''}${s.auth_index ? ` · 凭证 ${s.auth_index}` : ''}`, 'scenario'));
    container.append(el('p', `${s.message}${s.kind === 'latest' ? ` 请求时间：${time(s.started_at)}。` : ''} CPA ${preview.cpa_version || '版本未知'}。`, 'muted'));
    if (preview.version_warning) container.append(el('p', preview.version_warning, 'version-warning'));
    for (const warning of preview.native_warnings || []) container.append(el('p', warning, 'version-warning'));
    container.append(comparisonTable(preview.rows));
    renderEnvironmentTime(container, preview.environment_time, '环境时间（应用预测）', 'timezone-preview');
    renderDerived(container, preview.derived_fields, '随 User-Agent 变化的字段（只读对照）', 'derived-preview', s);
    if (preview.native_plan?.length) {
      const plan = el('details'); plan.append(el('summary', '原生配置与补充改写'));
      const list = el('dl', undefined, 'reference-values');
      for (const row of preview.native_plan) { list.append(el('dt', row.name), el('dd', `${row.method}：${row.detail}`)); }
      plan.append(list); container.append(plan);
    }
    if (preview.rewrite_rules?.length) {
      const rules = el('section'); rules.append(el('h3', '当前请求的自动规则'));
      for (const text of preview.rewrite_rules) rules.append(el('p', text, 'muted'));
      if (preview.last_rewrite && !preview.last_plugin_rewrite) {
        const result = preview.last_rewrite;
        rules.append(el('p', `最近请求结果：${result.platform || '无需系统改写'} · ${result.workspaces} 个工作区${result.sandbox ? ` · sandbox=${result.sandbox}` : ''}。${result.status}`, 'field-note'));
      }
      container.append(rules);
    }
    renderDerived(container, preview.last_plugin_rewrite, '上次插件处理结果', 'derived-plugin', s);
    renderEnvironmentTime(container, preview.last_timezone_rewrite, '上次插件时间处理', 'timezone-plugin');
    const reference = el('section', undefined, 'reference');
    reference.append(el('h3', '上次发送前日志'), el('p', preview.reference.message, 'muted'));
    const ref = preview.reference;
    if (ref.version_warning) reference.append(el('p', ref.version_warning, 'version-warning'));
    if (ref.available) {
      reference.append(el('p', `${ref.source}${ref.key_label ? ` · ${ref.key_label}` : ''} · ${familyName(ref.provider)} · ${ref.model || '模型未知'} · ${time(ref.sent_at)}`, 'muted'));
      if (ref.record_id !== preview.record_id) reference.append(el('p', '上次请求使用了另一组客户端特征头。', 'field-note'));
      if (ref.applied_record_id !== preview.record_id) reference.append(el('p', '上次请求没有应用当前编辑的配置。', 'field-note'));
      const list = el('dl', undefined, 'reference-values');
      const fields = { ...ref.headers };
      for (const [name, value] of Object.entries(ref.turn_metadata || {})) fields[`X-Codex-Turn-Metadata.${name}`] = value;
      for (const [name, value] of Object.entries(fields)) { list.append(el('dt', name)); const dd = el('dd'); dd.append(el('code', value)); list.append(dd); }
      if (!Object.keys(ref.headers || {}).length) reference.append(el('p', '此次出站请求没有白名单内的特征头。', 'muted'));
      reference.append(list);
    }
    renderDerived(reference, ref.derived_fields, '日志中的派生字段', 'derived-reference');
    renderEnvironmentTime(reference, ref.environment_time, '日志中的环境时间', 'timezone-reference');
    container.append(reference);
  }
  function renderComparison() {
    if (!$('comparison').open) return;
    $('detail').replaceChildren();
    renderPreview($('detail'), state.drafts[state.family]?.preview);
  }
  async function loadPreview() {
    if (!$('comparison').open || !state.status || state.busy) return;
    const family = state.family, draft = state.drafts[family];
    if (!draft || draft.preview || draft.pendingVersion === draft.version) return;
    const version = draft.version;
    draft.pendingVersion = version;
    try {
      const result = await window.customHeaderAPI('preview', draftPayload(draft));
      if (state.drafts[family] === draft && draft.version === version) draft.preview = result;
    } catch (error) {
      if (state.drafts[family] === draft && draft.version === version) draft.preview = { error:error.message };
    } finally {
      if (state.drafts[family] === draft && draft.version === version) {
        draft.pendingVersion = null;
        if (state.family === family) renderComparison();
      }
    }
  }
  function renderSelection() {
    const records = visibleRecords(), disabled = state.busy || state.loading;
    $('select-all').checked = records.length > 0 && records.every(r => state.checked.has(r.id));
    $('select-all').indeterminate = records.some(r => state.checked.has(r.id)) && !$('select-all').checked;
    $('select-all').disabled = disabled || !records.length;
    $('delete-selected').textContent = '删除选中（' + state.checked.size + '）';
    $('delete-selected').disabled = disabled || !state.checked.size;
  }
  function renderRecords() {
    const scroll = $('records').scrollTop, records = visibleRecords(), groups = new Map();
    for (const r of records) {
      if (!groups.has(r.caller_id)) groups.set(r.caller_id, []);
      groups.get(r.caller_id).push(r);
    }
    $('count').textContent = records.length;
    $('key-count').textContent = groups.size + ' 个 key';
    $('records').replaceChildren();
    if (!records.length) $('records').append(el('p', state.search ? '没有匹配的快照。' : '暂无快照。可以直接在右侧填写，也可以通过 CPA 发送客户端请求后刷新。', 'empty'));
    const draft = state.drafts[state.family], active = state.status?.applied?.[state.family];
    for (const [caller, group] of groups) {
      const section = el('section', undefined, 'key-group'); section.dataset.caller = caller;
      const heading = el('div', undefined, 'key-heading'), name = el('div', group[0].key_label, 'key-name');
      name.append(el('span', caller.slice(0, 8), 'key-id'));
      heading.append(name, el('span', group.length + ' 份', 'badge')); section.append(heading);
      group.forEach((record, index) => {
        const row = el('div', undefined, 'record-row'), checkbox = el('input');
        checkbox.type = 'checkbox'; checkbox.checked = state.checked.has(record.id); checkbox.dataset.recordId = record.id;
        checkbox.disabled = state.busy || state.loading;
        checkbox.setAttribute('aria-label', '选择快照 ' + record.id.slice(0, 8));
        checkbox.addEventListener('change', () => { if (checkbox.checked) state.checked.add(record.id); else state.checked.delete(record.id); renderSelection(); });
        const button = el('button', undefined, 'record' + (draft?.source_record_id === record.id ? ' selected' : ''));
        button.dataset.recordId = record.id; button.disabled = state.busy || state.loading;
        button.setAttribute('aria-pressed', String(draft?.source_record_id === record.id));
        button.append(el('strong', (index ? '历史快照 ' + (index + 1) : '最近快照') + ' · ' + record.id.slice(0, 8)));
        const ua = record.headers['User-Agent'] || record.headers.Originator || '客户端特征';
        const summary = el('span', ua, 'muted ua'); summary.title = ua; button.append(summary);
        button.append(el('span', time(record.last_seen), 'muted'));
        const fields = Object.keys(record.headers).length + Object.keys(record.turn_metadata || {}).length + (record.timezone ? 1 : 0);
        button.append(el('span', fields + ' 个字段' + (active?.source?.record_id === record.id ? ' · 当前配置来源' : ''), 'muted record-state'));
        if (missingCodexFields(record).length) button.append(el('span', '身份字段不完整，可填入后补齐。', 'field-note'));
        if (index) {
          const current = { ...record.headers, ...record.turn_metadata, timezone:record.timezone || '' }, latest = { ...group[0].headers, ...group[0].turn_metadata, timezone:group[0].timezone || '' };
          const different = [...new Set([...Object.keys(current), ...Object.keys(latest)])].filter(name => current[name] !== latest[name]);
          const difference = el('span', '差异：' + different.join(' · '), 'muted ua difference');
          difference.title = '与最近快照不同的字段：' + different.join('、'); button.append(difference);
        }
        button.addEventListener('click', () => {
          if (!mayReplaceDraft()) return;
          state.drafts[state.family] = createDraft(state.family, record, { record_id:record.id, record }, true);
          render(); loadPreview();
        });
        row.append(checkbox, button); section.append(row);
      });
      $('records').append(section);
    }
    $('records').scrollTop = scroll;
    renderSelection();
  }
  function renderDraftInfo() {
    const draft = state.drafts[state.family];
    if (!draft) return;
    $('draft-state').textContent = draft.dirty ? (draft.baseToken !== activeToken(state.family) ? '已保存配置已变化 · 草稿已保留' : '未保存的修改') : '与已保存配置一致';
    $('draft-state').classList.toggle('dirty', draft.dirty);
    const missing = draft.source_record_id && !state.records.some(r => r.id === draft.source_record_id);
    $('draft-source').textContent = draft.source_record_id
      ? '来源：' + (draft.sourceLabel || '历史快照') + ' · ' + draft.source_record_id.slice(0, 8) + (missing ? '（历史已移除，编辑值仍保留）' : '')
      : '手动配置 · 无需选择快照';
    const missingFields = missingCodexFields(draft);
    $('field-help').textContent = state.family === 'codex'
      ? missingFields.length === 4
        ? '四个身份字段全部为空，保存将停用 Codex 并还原受控字段的应用前配置；workspaces、sandbox 和 timezone 均不改写，即使仍填写时区。'
        : missingFields.length
          ? '缺少：' + missingFields.join('、') + '。请补齐四个身份字段或将四项全部清空后保存；当前编辑尚未保存。'
          : 'Originator、User-Agent、X-Codex-Beta-Features 和 installation_id 成组应用。时区填写后启用，留空不启用。'
      : '各字段可独立设置，留空后保存将撤销该字段的插件覆盖，不代表发送空字符串。全部留空后保存将停用 Claude。';
    const disabling = state.family === 'codex' ? missingFields.length === 4 : !Object.values(draft.headers).some(value => value.trim());
    $('apply').textContent = (disabling ? '保存并停用 ' : '保存并应用到 ') + familyName(state.family);
  }
  function renderFields() {
    const draft = state.drafts[state.family];
    if (!draft) return;
    const stamp = state.family + ':' + draft.formVersion;
    if (state.editorStamp === stamp) return;
    state.editorStamp = stamp;
    $('editor-fields').replaceChildren();
    const policy = state.status?.editable_fields?.[state.family];
    const headers = [...new Set([...(policy?.headers || []), ...Object.keys(draft.headers)])];
    headers.sort((a, b) => (a === 'User-Agent' ? -1 : b === 'User-Agent' ? 1 : a.localeCompare(b)));
    const fields = headers.map(name => ({ name, kind:'headers', label:name }));
    for (const name of policy?.turn_metadata || []) fields.push({ name, kind:'turn_metadata', label:name });
    if (policy?.timezone) fields.push({ name:'timezone', kind:'timezone', label:'timezone' });
    for (const field of fields) {
      const wide = ['User-Agent', 'installation_id'].includes(field.name);
      const wrapper = el('div', undefined, 'field' + (wide ? ' wide' : ''));
      const id = 'field-' + field.name.toLowerCase();
      const label = el('label', field.label); label.htmlFor = id;
      const input = el(field.name === 'User-Agent' ? 'textarea' : 'input');
      input.id = id; input.name = field.name; input.dataset.kind = field.kind;
      if (input.tagName === 'INPUT') input.type = 'text'; else input.rows = 2;
      input.maxLength = 1024;
      input.autocomplete = 'off'; input.spellcheck = false; input.placeholder = state.family === 'codex' ? '与其他身份字段一起填写' : '不覆盖';
      input.value = (field.kind === 'timezone' ? draft.timezone : draft[field.kind][field.name]) || '';
      input.addEventListener('input', () => {
        if (field.kind === 'timezone') draft.timezone = input.value;
        else draft[field.kind][field.name] = input.value;
        changed(draft);
      });
      wrapper.append(label, input);
      if (field.kind === 'timezone') {
        input.maxLength = 128; input.placeholder = '不覆盖，例如 Asia/Shanghai';
        wrapper.append(el('p', '四个身份字段齐全并应用后，填写时区才同步正文中的环境时间。', 'field-note'));
      }
      $('editor-fields').append(wrapper);
    }
    $('extra-fields').hidden = state.family !== 'claude';
    $('extra-name').value = '';
  }
  function renderControls() {
    const disabled = state.busy || state.loading || !state.status;
    for (const id of ['apply', 'refresh', 'reset-draft', 'clear-draft', 'save-gate', 'recover', 'add-field']) $(id).disabled = disabled;
    const missing = missingCodexFields(state.drafts[state.family]);
    $('apply').disabled = disabled || missing.length > 0 && missing.length < 4;
    $('disable').disabled = disabled || !state.status?.applied?.[state.family];
    for (const family of families) $('tab-' + family).disabled = state.busy;
    // Reads leave inputs and focus intact. Only mutations freeze editable values.
    for (const input of document.querySelectorAll('#editor-fields input, #editor-fields textarea, #extra-name, #codex-min, #claude-min')) input.disabled = state.busy || !state.status;
    for (const input of $('records').querySelectorAll('input, button')) input.disabled = disabled;
    renderSelection();
  }
  function renderClasses() {
    const items = state.status?.classes || [];
    const panel = $('classes-panel'), list = $('classes');
    panel.hidden = items.length === 0;
    $('classes-count').textContent = items.length;
    list.replaceChildren();
    for (const item of items) {
      const row = el('div', undefined, 'class-row');
      row.append(el('p', `${className(item.class)} · ${item.key_label} · ${item.model || '模型未记录'} · ${time(item.started_at)}`, 'class-title'));
      const detail = [item.user_agent || 'UA 未记录'];
      if (item.originator) detail.push('Originator: ' + item.originator);
      if (item.provider) detail.push('上游: ' + item.provider);
      if (item.session_token) detail.push('会话: ' + item.session_token);
      if (item.session_id) detail.push('规范化: ' + item.session_id);
      if (item.outcome) detail.push('结果: ' + item.outcome);
      if (item.applied_record_id) detail.push('应用快照: ' + item.applied_record_id.slice(0, 12));
      row.append(el('p', detail.join(' · '), 'field-note'));
      list.append(row);
    }
  }
  function render() {
    const active = state.status?.applied?.[state.family];
    for (const family of families) {
      const tab = $('tab-' + family), enabled = Boolean(state.status?.applied?.[family]);
      tab.setAttribute('aria-selected', String(state.family === family)); tab.tabIndex = state.family === family ? 0 : -1;
      const status = tab.querySelector('.tab-status'); status.textContent = enabled ? '已启用' : '未启用'; status.classList.toggle('enabled', enabled);
    }
    $('channel-panel').setAttribute('aria-labelledby', 'tab-' + state.family);
    $('editor-title').textContent = familyName(state.family);
    $('active-state').textContent = active ? '已启用 · ' + sourceName(active.source) : '未启用';
    $('active-meta').textContent = active
      ? '保存于 ' + time(active.applied_at) + (state.family === 'codex' ? ' · 身份配置已启用；请求处理结果见下方观测' : ' · 配置已启用，空字段不覆盖')
      : state.family === 'codex' ? '尚未启用完整身份快照，保留请求中的元数据与环境时间。' : '各字段可独立填写；全部留空后保存将停用该渠道。';
    $('native-status').textContent = active?.native?.message || '';
    $('apply').textContent = '保存并应用到 ' + familyName(state.family);
    renderFields(); renderDraftInfo(); renderRecords(); renderComparison(); renderClasses();
    $('errors').textContent = [state.status?.last_error, state.status?.lookup_error].filter(Boolean).join(' ');
    $('recovery').hidden = !state.status?.recovery_required;
    if (!state.gateDirty) {
      $('codex-min').value = state.status?.gatekeeper?.codex_min_version || '';
      $('claude-min').value = state.status?.gatekeeper?.claude_min_version || '';
    }
    const stats = state.status?.stats;
    $('stats').textContent = stats ? '本次进程：采集 ' + stats.captured_requests + ' · 注入尝试 ' + stats.injected_attempts + ' · 无法确认上游 ' + stats.unresolved_attempts + ' · 在途 ' + state.status.pending_requests : '';
    $('storage').textContent = state.status ? '存储格式 v' + state.status.data_version + ' · ' + state.status.data_path + (state.status.unsaved ? ' · 等待保存' : '') : '';
    renderControls();
  }
  async function refresh(quiet = false, resetFamily = '', duringMutation = false) {
    if (state.loading || state.busy && !duringMutation) return false;
    state.loading = true; renderControls(); let success = false;
    try {
      const [records, status] = await Promise.all([window.customHeaderAPI('records'), window.customHeaderAPI('status')]);
      state.records = records.records || []; state.status = status;
      $('history-limit').textContent = records.per_key_limit || 5;
      const ids = new Set(state.records.map(r => r.id));
      state.checked = new Set([...state.checked].filter(id => ids.has(id)));
      for (const family of families) {
        const draft = state.drafts[family];
        if (!draft || resetFamily === family || !draft.dirty && draft.baseToken !== activeToken(family)) resetFromActive(family);
        else invalidateDraft(draft);
      }
      render(); success = true;
      if (!quiet) notice('已刷新。历史快照按 key 分组，未保存的编辑值会保留。');
    } catch (error) { notice(error.message, true); }
    finally {
      state.loading = false; renderControls(); loadPreview();
      clearTimeout(state.timer); state.timer = setTimeout(() => refresh(true), success ? 15000 : 30000);
    }
    return success;
  }
  async function mutate(action, payload) {
    if (state.busy || state.loading) return;
    state.busy = true; renderControls(); let success = false, warning = '', errorMessage = '';
    notice('正在保存操作…');
    const family = state.family;
    try {
      const result = await window.customHeaderAPI(action, payload); success = true;
      warning = result.version_warning || '';
      if (action === 'gatekeeper') state.gateDirty = false;
      if (action === 'delete') for (const id of payload.record_ids) state.checked.delete(id);
    } catch (error) { errorMessage = error.message; }
    // Keep fields frozen through the post-save read; edits made between the
    // write and that read would otherwise be discarded by resetFromActive.
    const refreshed = await refresh(true, success && ['apply', 'disable'].includes(action) ? family : '', true);
    state.busy = false; renderControls(); loadPreview();
    const message = {
      apply:!state.status?.applied?.[family] ? '已停用 ' + familyName(family) + ' 并还原受控字段的应用前配置。' : '配置已保存并启用。原生配置由 CPA 异步热重载，出站值请参考发送前日志。',
      delete:'已删除采集记录，已保存配置和编辑草稿保持不变。',
      disable:'已停用配置并还原受控字段的应用前配置。',
      gatekeeper:'最低版本已保存并启用。', recover:'未完成操作已恢复。'
    }[action];
    if (errorMessage) notice(errorMessage, true);
    else if (!refreshed) notice('操作已保存，但读取最新状态失败；编辑值已保留，请刷新确认。', true);
    else notice(message + (warning ? ' ' + warning : ''));
  }
  function switchFamily(family) {
    if (state.busy || state.family === family) return;
    state.family = family; state.checked.clear(); clearTimeout(state.previewTimer);
    try { localStorage.setItem('custom-header:family', family); } catch { /* ignore storage failures */ }
    render(); loadPreview();
  }
  for (const family of families) {
    $('tab-' + family).addEventListener('click', () => switchFamily(family));
    $('tab-' + family).addEventListener('keydown', event => {
      if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
      event.preventDefault();
      const next = event.key === 'Home' ? 'claude' : event.key === 'End' ? 'codex' : family === 'claude' ? 'codex' : 'claude';
      switchFamily(next); $('tab-' + next).focus();
    });
  }
  $('record-search').addEventListener('input', event => {
    state.search = event.target.value.trim().toLowerCase();
    state.checked.clear();
    renderRecords();
  });
  $('refresh').addEventListener('click', () => { window.customHeaderBridge?.reset(); refresh(); });
  $('comparison').addEventListener('toggle', () => { renderComparison(); loadPreview(); });
  $('editor-form').addEventListener('keydown', event => {
    if ((event.metaKey || event.ctrlKey) && event.key === 'Enter' && !$('apply').disabled) {
      event.preventDefault();
      $('apply').click();
    }
  });
  $('editor-form').addEventListener('submit', async event => {
    event.preventDefault();
    if (state.busy || state.loading) return;
    const family = state.family, draft = state.drafts[family], missing = missingCodexFields(draft);
    if (missing.length > 0 && missing.length < 4) { notice('请补齐四个身份字段或将四项全部清空。', true); return; }
    if (!draft) return;
    if (family === 'codex') {
      const version = draft.version, payload = draftPayload(draft);
      let preview = draft.preview;
      if (!preview || preview.error) {
        try { preview = await window.customHeaderAPI('preview', payload); }
        catch { preview = null; }
      }
      if (state.drafts[family] !== draft || draft.version !== version) return;
      const warnings = preview?.native_warnings || [];
      if (warnings.length && !window.confirm(warnings.join('\n') + '\n应用快照将删除上述非空的 CPA 原生配置，是否继续？')) {
        notice('已取消应用，CPA 原生配置未修改。');
        return;
      }
    }
    mutate('apply', draftPayload(draft));
  });
  $('clear-draft').addEventListener('click', () => {
    if (!mayReplaceDraft()) return;
    state.drafts[state.family] = createDraft(state.family, null, null, true); render(); loadPreview();
  });
  $('reset-draft').addEventListener('click', () => {
    if (!mayReplaceDraft()) return;
    resetFromActive(state.family); render(); loadPreview();
  });
  $('disable').addEventListener('click', () => { if (mayReplaceDraft()) mutate('disable', { family:state.family }); });
  $('add-field').addEventListener('click', () => {
    const name = $('extra-name').value.trim(), draft = state.drafts[state.family];
    if (!/^x-stainless-[a-z0-9_-]+$/i.test(name)) { notice('请输入完整的 X-Stainless 字段名，例如 X-Stainless-Helper-Method。', true); return; }
    if (name.toLowerCase() === 'x-stainless-async') { notice('X-Stainless-Async 由 CPA 按请求处理。', true); return; }
    const canonical = name.toLowerCase().replace(/(^|-)[a-z]/g, value => value.toUpperCase());
    const existing = document.getElementById('field-' + canonical.toLowerCase());
    if (existing) { existing.focus(); return; }
    draft.headers[canonical] = ''; draft.formVersion = ++state.sequence; changed(draft); renderFields(); renderControls();
    document.getElementById('field-' + canonical.toLowerCase()).focus();
  });
  $('select-all').addEventListener('change', event => {
    for (const r of visibleRecords()) { if (event.target.checked) state.checked.add(r.id); else state.checked.delete(r.id); }
    for (const input of $('records').querySelectorAll('input')) input.checked = state.checked.has(input.dataset.recordId);
    renderSelection();
  });
  $('delete-selected').addEventListener('click', () => mutate('delete', { record_ids:[...state.checked] }));
  for (const id of ['codex-min', 'claude-min']) $(id).addEventListener('input', () => { state.gateDirty = true; });
  $('gate-form').addEventListener('submit', event => { event.preventDefault(); mutate('gatekeeper', { codex_min_version:$('codex-min').value.trim(), claude_min_version:$('claude-min').value.trim() }); });
  $('recover').addEventListener('click', () => mutate('recover', {}));
  window.addEventListener('beforeunload', event => {
    if (state.gateDirty || Object.values(state.drafts).some(d => d.dirty)) { event.preventDefault(); event.returnValue = ''; }
  });
  window.addEventListener('pagehide', () => {
    clearTimeout(state.timer); clearTimeout(state.previewTimer);
    for (const draft of Object.values(state.drafts)) invalidateDraft(draft);
  });
  refresh();
})();
