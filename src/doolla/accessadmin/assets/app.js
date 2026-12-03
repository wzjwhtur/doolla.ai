const $ = id => document.getElementById(id);
const messages = JSON.parse($('catalog').textContent);
const label = (name, ...args) => (messages[name] ?? name).replace(/\{(\d+)\}/g, (token, index) => args[index] ?? token);
const locale = document.documentElement.lang;
const operations = ['select', 'filter', 'join', 'group', 'order', 'aggregate'];
const state = {version: 0, policy: {sources: [], tables: [], grants: []}, ready: false, dirty: false, rawDirty: false, busy: false};
let editing = null;
let pendingConfirmation = null;
let previewGeneration = 0;
let auditRows = [];
const list = text => [...new Set(text.split(',').map(part => part.trim()).filter(Boolean))];
const hasChanges = () => state.dirty || state.rawDirty;

function el(tag, text, className) {
  const node = document.createElement(tag);
  if (text != null) node.textContent = text;
  if (className) node.className = className;
  return node;
}
function button(text, click, className) {
  const node = el('button', text, className);
  node.type = 'button';
  node.addEventListener('click', click);
  return node;
}
function choice(value, caption) {
  const node = el('option', caption);
  node.value = value;
  return node;
}
function select(options, selected) {
  const node = el('select');
  node.append(...options.map(([value, text]) => choice(value, text)));
  if (selected != null) node.value = selected;
  return node;
}
function input(value = '', required = false) {
  const node = el('input');
  node.value = value;
  node.required = required;
  return node;
}
function multiline(value = '', placeholder = '') {
  const area = el('textarea');
  area.value = value;
  area.rows = 2;
  area.placeholder = placeholder;
  return area;
}
function field(key, control) {
  const item = el('label', label(key));
  item.append(control);
  return item;
}
function checks(values, initial) {
  const container = el('div', null, 'checks');
  for (const value of values) {
    const box = input();
    box.type = 'checkbox';
    box.value = value;
    box.checked = initial.includes(value);
    const item = el('label', null, 'check');
    item.append(box, document.createTextNode(label(value === 'group' ? 'group_usage' : value)));
    container.append(item);
  }
  return {node: container, values: () => [...container.querySelectorAll('input:checked')].map(box => box.value)};
}
function fieldset(key, ...nodes) {
  const container = el('fieldset');
  container.append(el('legend', label(key)), ...nodes);
  return container;
}
function grid(...nodes) {
  const container = el('div', null, 'grid');
  container.append(...nodes);
  return container;
}
function say(message = '', kind = '') {
  $('notice').textContent = message;
  $('notice').dataset.kind = kind;
}
async function api(op, body) {
  const url = new URL('../api/doolla/v2/admin/' + op, document.baseURI);
  url.searchParams.set('locale', locale);
  const options = {credentials: 'same-origin', mode: 'same-origin', redirect: 'error', cache: 'no-store'};
  if (body !== undefined) {
    options.method = 'POST';
    options.headers = {'Content-Type': 'application/json'};
    options.body = JSON.stringify(body);
  }
  const response = await fetch(url, options);
  const data = await response.json().catch(() => null);
  if (!response.ok) throw new Error(data?.error || label('http_error', response.status));
  return data;
}

function readyControls() {
  const locked = !state.ready || state.busy;
  const editorLocked = locked || state.rawDirty;
  $('version').textContent = state.ready ? label('version_value', state.version) : '—';
  $('draft-flag').textContent = hasChanges() ? '· ' + label('unsaved') : '';
  $('publish').disabled = editorLocked || !state.dirty;
  $('reload').disabled = state.busy;
  $('json').disabled = locked;
  $('apply-json').disabled = locked || !state.rawDirty;
  $('add-source').disabled = editorLocked;
  $('add-table').disabled = editorLocked || !state.policy.sources.length;
  $('add-grant').disabled = editorLocked || !state.policy.sources.length;
  $('try').disabled = editorLocked || !state.policy.tables.length;
  $('restore-initial').disabled = locked || state.version === 0;
  for (const button of $('history-list').querySelectorAll('button')) button.disabled = locked;
}

function drawTable(container, headers, rows, empty) {
  container.replaceChildren();
  if (!rows.length) {
    container.append(el('p', label(empty), 'empty'));
    return;
  }
  const wrapper = el('div', null, 'scroll-table');
  const table = el('table');
  if (headers.length > 3) table.className = 'wide';
  const head = table.createTHead().insertRow();
  for (const key of headers) {
    const th = el('th', label(key));
    th.scope = 'col';
    head.append(th);
  }
  const body = table.createTBody();
  for (const values of rows) {
    const row = body.insertRow();
    for (const [index, value] of values.entries()) {
      const cell = row.insertCell();
      cell.dataset.label = label(headers[index]);
      if (value instanceof Node) cell.append(value);
      else cell.textContent = value ?? '—';
    }
  }
  wrapper.append(table);
  container.append(wrapper);
}

function confirmAction(title, message, action, run) {
  pendingConfirmation = run;
  $('confirm-title').textContent = title;
  $('confirm-message').textContent = message;
  $('accept-confirm').textContent = action;
  $('confirm-dialog').showModal();
  $('cancel-confirm').focus();
}
$('cancel-confirm').onclick = () => $('confirm-dialog').close();
$('confirm-dialog').addEventListener('close', () => { pendingConfirmation = null; });
$('accept-confirm').onclick = () => {
  const run = pendingConfirmation;
  pendingConfirmation = null;
  $('confirm-dialog').close();
  if (run) Promise.resolve().then(run).catch(error => say(error.message, 'error'));
};

function clearPreview() {
  previewGeneration++;
  $('preview-status').textContent = '';
  $('preview-summary').replaceChildren();
  $('preview-trace').hidden = true;
  $('preview-output').hidden = true;
  $('preview-output').textContent = '';
}
function changed() {
  state.dirty = true;
  clearPreview();
  renderPolicy();
  say(label('saved_to_draft'), 'ok');
}
function normalize(policy) {
  if (!policy || Array.isArray(policy) || typeof policy !== 'object') throw Error(label('invalid_shape'));
  const result = {};
  for (const key of Object.keys(policy)) {
    if (!['sources', 'tables', 'grants'].includes(key)) throw Error(label('invalid_shape'));
  }
  for (const key of ['sources', 'tables', 'grants']) {
    const items = policy[key] ?? [];
    if (!Array.isArray(items) || items.some(item => !item || typeof item.id !== 'string')) throw Error(label('invalid_shape'));
    result[key] = items;
  }
  return result;
}
function rowActions(collection, item, edit) {
  const box = el('div', null, 'actions');
  const editButton = button(label('edit'), () => edit?.(item), 'link');
  const remove = button(label('remove'), () => confirmAction(label('remove'), label('remove_question',item.id), label('remove'), () => {
    if (collection === 'sources' && [...state.policy.tables, ...state.policy.grants].some(entry => entry.source === item.id) ||
        collection === 'tables' && state.policy.grants.some(entry => entry.table === item.id || entry.rows?.some(row => row.parent_table === item.id))) {
      say(label('in_use'), 'error'); return;
    }
    state.policy[collection] = state.policy[collection].filter(entry => entry.id !== item.id);
    changed();
  }), 'link danger');
  editButton.disabled = remove.disabled = state.rawDirty || state.busy;
  editButton.setAttribute('aria-label', label('edit_item', item.id));
  remove.setAttribute('aria-label', label('remove_item', item.id));
  if (edit) box.append(editButton);
  box.append(remove);
  return box;
}
function renderPolicy() {
  const {sources, tables, grants} = state.policy;
  drawTable($('sources-list'), ['source','actions'], sources.map(s => [s.id, rowActions('sources',s,null)]), 'empty_sources');
  drawTable($('tables-list'), ['table','source','routes','columns','actions'], tables.map(t => [
    t.id, t.source, Object.entries(t.bindings ?? {}).map(([route, physical]) => route + ' → ' + physical).join('\n'),
    (t.columns ?? []).join(', '), rowActions('tables',t,editTable),
  ]), 'empty_tables');
  drawTable($('grants-list'), ['rule','tenant','subject','resource','effect','actions'], grants.map(g => [
    g.id, g.tenant, g.subject || g.group || '—', [g.source,g.table].filter(Boolean).join(' / '),
    label(g.effect || 'allow'), rowActions('grants',g,editGrant),
  ]), 'empty_grants');
  const table = $('preview-form').elements.table;
  const selected = table.value;
  table.replaceChildren(...tables.map(t => choice(t.id, t.id)));
  if (tables.some(t => t.id === selected)) table.value = selected;
  if (!state.rawDirty) $('json').value = JSON.stringify(state.policy, null, 2);
  readyControls();
}

async function load() {
  state.busy = true;
  renderPolicy();
  try {
    const {version, policy} = await api('policy');
    const next = normalize(policy);
    Object.assign(state, {version, policy: next, ready: true, dirty: false, rawDirty: false});
    clearPreview();
    renderPolicy();
    say();
    if (activePane() === 'history' || activePane() === 'audit') await loadRecords(activePane());
    return true;
  } catch (error) { say(error.message, 'error'); return false; }
  finally { state.busy = false; renderPolicy(); }
}
$('reload').onclick = () => hasChanges() ? confirmAction(label('reload'),label('discard_question'),label('reload'),load) : load();
$('json').oninput = () => { state.rawDirty = true; clearPreview(); renderPolicy(); };
$('apply-json').onclick = async () => {
  state.busy = true; renderPolicy();
  try {
    const next = normalize(JSON.parse($('json').value));
    const result = await api('validate',{policy:next});
    state.policy = normalize(result.policy);
    state.rawDirty = false;
    changed();
  } catch (error) { say(error.message,'error'); }
  finally { state.busy = false; renderPolicy(); }
};
$('publish').onclick = () => confirmAction(label('publish'), label('publish_question',state.version),label('publish'), async () => {
  state.busy = true; renderPolicy();
  try {
    const result = await api('publish',{expected_version:state.version,policy:state.policy});
    state.version = result.version;
    state.dirty = false;
    clearPreview();
    say(label('published',result.version),'ok');
    if (activePane() === 'history') await loadRecords('history');
  } finally { state.busy = false; renderPolicy(); }
});
window.addEventListener('beforeunload', event => {
  if (hasChanges()) { event.preventDefault(); event.returnValue = ''; }
});

function startEdit(title, fields, save) {
  editing = save;
  $('edit-title').textContent = label(title);
  $('edit-fields').replaceChildren(...fields);
  $('edit-error').textContent = '';
  $('edit-dialog').showModal();
  $('edit-fields').querySelector('input:not(:disabled),select,textarea')?.focus();
}
$('cancel-edit').onclick = () => $('edit-dialog').close();
$('edit-dialog').addEventListener('close', () => { editing = null; });
$('edit-form').onsubmit = event => {
  event.preventDefault();
  try { editing(); $('edit-dialog').close(); changed(); }
  catch (error) { $('edit-error').textContent = error.message; }
};
function storeItem(key, original, item) {
  const all = state.policy[key];
  if (original) {
    all[all.indexOf(original)] = item;
  } else {
    if (all.some(entry => entry.id === item.id)) throw Error(label('duplicate',item.id));
    all.push(item);
  }
}
function editSource() {
  const id = input('', true);
  id.name = 'source_id';
  startEdit('add_source',[field('source_id',id)],() => {
    const value = id.value.trim();
    if (!value) throw Error(label('required'));
    storeItem('sources',null,{id:value});
  });
}
function mapping(text, multiple) {
  const items = [];
  for (const line of text.split(/\r?\n/).map(value => value.trim()).filter(Boolean)) {
    const pos = line.indexOf('=');
    const key = line.slice(0,pos).trim();
    const value = line.slice(pos+1).trim();
    if (pos < 1 || !key || !value || items.some(([k]) => k === key)) throw Error(label('invalid_mapping'));
    const parsed = multiple ? list(value) : value;
    if (!parsed.length) throw Error(label('invalid_mapping'));
    items.push([key,parsed]);
  }
  return Object.fromEntries(items);
}
function editTable(existing) {
  const id = input(existing?.id,true); id.name = 'table_id'; id.disabled = !!existing;
  const source = select(state.policy.sources.map(s => [s.id,s.id]),existing?.source); source.required = true;
  const bindings = multiline(Object.entries(existing?.bindings ?? {}).map(([k,v]) => k+'='+v).join('\n'),'mssql=dbo.orders\ntrino=mes.dbo.orders');
  bindings.name = 'bindings'; bindings.required = true;
  const columns = input((existing?.columns ?? []).join(', '),true); columns.name = 'columns'; columns.placeholder = 'tenant_id, plant, quantity';
  const tenant = input(existing?.tenant_column); tenant.name = 'tenant_column'; tenant.placeholder = 'tenant_id';
  startEdit(existing?'edit_table':'add_table',[
    grid(field('table_id',id),field('source',source)),field('bindings',bindings),field('columns_input',columns),field('tenant_column',tenant),
  ],() => {
    const item = {...existing,id:id.value.trim(),source:source.value,bindings:mapping(bindings.value,false),columns:list(columns.value)};
    if (!item.id || !item.columns.length) throw Error(label('required'));
    if (tenant.value.trim()) item.tenant_column = tenant.value.trim();
    else delete item.tenant_column;
    storeItem('tables',existing,item);
  });
}
$('add-source').onclick = () => editSource();
$('add-table').onclick = () => editTable();

function conditionsEditor(initial) {
  const rows = el('div');
  const readers = new Map();
  function add(original = {}) {
    const col = input(original.column,true);
    const mode = select([['attribute',label('claim_value')],['values',label('fixed_values')]], original.attribute || !original.values ? 'attribute' : 'values');
    const val = input(original.attribute || (original.values || []).join(', '),true);
    const parent = input(original.parent_table);
    const localKey = input(original.local_key);
    const parentKey = input(original.parent_key);
    const relation = el('details');
    relation.append(el('summary',label('parent_relation')),grid(field('parent_table',parent),field('local_key',localKey),field('parent_key',parentKey)));
    relation.open = !!original.parent_table;
    const row = el('div',null,'condition');
    row.append(grid(field('column',col),field('condition_mode',mode),field('condition_value',val)),relation,button(label('remove_condition'),() => {readers.delete(row); row.remove();},'link danger'));
    rows.append(row);
    readers.set(row, () => {
      const result = {column:col.value.trim()};
      if (mode.value === 'attribute') result.attribute = val.value.trim();
      else result.values = list(val.value);
      if (parent.value.trim() || localKey.value.trim() || parentKey.value.trim()) {
        if (![parent,localKey,parentKey].every(v => v.value.trim())) throw Error(label('relation_required'));
        Object.assign(result,{parent_table:parent.value.trim(),local_key:localKey.value.trim(),parent_key:parentKey.value.trim()});
      }
      return result;
    });
  }
  for (const condition of initial) add(condition);
  return {
    node:fieldset('row_conditions',rows,button(label('add_condition'),() => add())),
    value:() => [...readers.values()].map(read => read()),
  };
}

function columnsEditor(columns, original) {
  const rows = [];
  const readers = [];
  for (const name of columns) {
    const matched = Object.entries(original ?? {}).find(([key]) => key.toLowerCase() === name.toLowerCase());
    const conf = matched?.[1];
    const row = el('div',null,'field-rule');
    const caption = el('label',name);
    const mode = select([['',label('unspecified')],['raw',label('raw')],['mask',label('last4')],['deny',label('deny')]],conf?.mode || '');
    caption.append(mode);
    const uses = checks(operations,conf?.uses?.length ? conf.uses : operations);
    const usageBox = fieldset('uses',uses.node);
    mode.onchange = () => {
      usageBox.hidden = !mode.value;
      for (const box of uses.node.querySelectorAll('input')) {
        box.disabled = mode.value === 'mask' && box.value !== 'select';
        if (mode.value === 'mask') box.checked = box.value === 'select';
      }
    };
    mode.onchange();
    row.append(caption,usageBox);
    rows.push(row);
    readers.push(() => {
      if (!mode.value) return null;
      const entry = {mode:mode.value};
      if (mode.value === 'mask') entry.mask = 'last4';
      entry.uses = uses.values();
      if (!entry.uses.length) throw Error(label('uses_required',name));
      return [name,entry];
    });
  }
  return {node:fieldset('field_rules',...rows),value:() => Object.fromEntries(readers.map(read => read()).filter(Boolean))};
}

function editGrant(existing) {
  const id = input(existing?.id,true); id.name = 'grant_id'; id.disabled = !!existing;
  const tenant = input(existing?.tenant,true); tenant.name = 'tenant';
  const type = select([['group',label('group')],['subject',label('actor')]],existing?.subject?'subject':'group');
  const principal = input(existing?.subject || existing?.group,true); principal.name = 'principal';
  const effect = select([['allow',label('allow')],['deny',label('deny')]],existing?.effect || 'allow');
  const source = select(state.policy.sources.map(s => [s.id,s.id]),existing?.source); source.name = 'source';
  const table = select([]); table.name = 'table';
  const actions = checks(['read','discover'],existing?.actions?.length ? existing.actions : ['read','discover']);
  const extra = el('div',null,'form');
  let fields, conditions;
  function rebuildTable() {
    const current = state.policy.tables.find(t => t.id === table.value && t.source === source.value);
    extra.replaceChildren();
    fields = conditions = null;
    if (!current) return;
    const same = current.id === existing?.table;
    conditions = conditionsEditor(same ? existing.rows || [] : []);
    fields = columnsEditor(current.columns,same ? existing.columns : {});
    extra.append(conditions.node,fields.node);
  }
  function rebuildSource() {
    const available = state.policy.tables.filter(t => t.source === source.value);
    table.replaceChildren(choice('',label('whole_source')),...available.map(t => choice(t.id,t.id)));
    if (available.some(t => t.id === existing?.table)) table.value = existing.table;
    rebuildTable();
  }
  source.onchange = rebuildSource;
  table.onchange = rebuildTable;
  rebuildSource();
  startEdit(existing?'edit_grant':'add_grant',[
    grid(field('rule_id',id),field('tenant',tenant)),grid(field('subject_type',type),field('subject',principal)),
    grid(field('source',source),field('table',table),field('effect',effect)),fieldset('actions_allowed',actions.node),extra,
  ],() => {
    const item = {id:id.value.trim(),tenant:tenant.value.trim(),[type.value]:principal.value.trim(),
      source:source.value,effect:effect.value,actions:actions.values()};
    if (!item.actions.length || !item.id || !item.tenant || !item[type.value]) throw Error(label('required'));
    if (table.value) {
      item.table = table.value;
      item.rows = conditions.value();
      item.columns = fields.value();
    }
    storeItem('grants',existing,item);
  });
}
$('add-grant').onclick = () => editGrant();

function decisionSummary(data, action) {
  const box = $('preview-summary');
  box.replaceChildren();
  if (!data.allowed) {
    const code = (data.reason ?? '').replace(/^data access denied: /, '');
    const reasonKey = {
      'source access denied':'reason_source', 'table access denied':'reason_table',
      'table or field access denied':'reason_field',
      'requested scope exceeds permission':'reason_scope', 'invalid explicit scope':'reason_scope',
      'unknown field or operation':'reason_field', 'unknown field operation':'reason_field',
      'missing trusted scope attribute':'reason_claim', 'invalid trusted scope value':'reason_claim',
    }[code];
    box.append(el('p',label(reasonKey || 'reason_denied')));
    return;
  }
  const decision = data.decision || {};
  if (action === 'discover') {
    drawTable(box,['column_name','mode','uses'],Object.entries(decision).map(([col,f]) => [
      col,label(f.mode === 'mask'?'last4':'raw'), (f.uses || []).map(op=>label(op==='group'?'group_usage':op)).join(', '),
    ]),'empty_fields');
    return;
  }
  const facts = el('dl',null,'facts');
  const fact = (heading,value) => {facts.append(el('dt',label(heading)),el('dd',value));};
  fact('matched_rules',(decision.rule_ids || []).join(', ') || '—');
  for (const [name, values] of Object.entries(decision.scope || {})) {
    fact('effective_scope', name + ' ∈ ' + values.join(', '));
  }
  for (const [name, mask] of Object.entries(decision.masks || {})) {
    fact('field_rules',name+' · '+label(mask));
  }
  box.append(facts);
}

const previewForm = $('preview-form');
previewForm.elements.action.onchange = () => { $('preview-scope').hidden = previewForm.elements.action.value === 'discover'; clearPreview(); };
previewForm.addEventListener('input',clearPreview);
previewForm.onsubmit = async event => {
  event.preventDefault();
  const fields = previewForm.elements;
  clearPreview();
  const generation = previewGeneration;
  $('try').disabled = true;
  try {
    const body = {principal:{id:fields.subject.value.trim(),tenant:fields.tenant.value.trim(),
      groups:list(fields.groups.value),attributes:mapping(fields.attributes.value,true)},table:fields.table.value,action:fields.action.value};
    if (fields.action.value === 'read') {
      body.uses = mapping(fields.uses.value,true);
      body.requested = mapping(fields.requested.value,true);
    }
    if (state.dirty) body.policy = state.policy;
    const data = await api('preview',body);
    if (generation !== previewGeneration) return;
    $('preview-status').textContent = label(data.allowed?'allowed':'denied') + ' · ' + (data.draft ? label('draft') : label('version_value',data.version));
    $('preview-status').dataset.kind = data.allowed?'ok':'error';
    decisionSummary(data,fields.action.value);
    $('preview-trace').hidden = false;
    $('preview-output').textContent = data.allowed ? JSON.stringify(data.decision,null,2) : data.reason;
    $('preview-output').hidden = false;
    say();
  } catch (error) { if (generation === previewGeneration) say(error.message,'error'); }
  finally { readyControls(); }
};

function time(value) {
  if (!value) return '—';
  const date = new Date(value);
  return Number.isNaN(date.valueOf()) ? '—' : new Intl.DateTimeFormat(locale,{dateStyle:'medium',timeStyle:'medium'}).format(date);
}
function askRollback(target) {
  confirmAction(label('restore'),label(hasChanges()?'restore_draft_question':'restore_question',target), label('restore'),async () => {
    state.busy = true; renderPolicy();
    try {
      const result = await api('rollback',{expected_version:state.version,target});
      if (await load()) say(label('published',result.version),'ok');
    } finally { state.busy = false; renderPolicy(); }
  });
}
$('restore-initial').onclick = () => askRollback(0);
async function loadRecords(pane) {
  const container = $(pane+'-list');
  container.replaceChildren(el('p',label('loading'),'empty'));
  try {
    const rows = await api(pane) || [];
    if (pane === 'history') {
      drawTable(container,['version','actor','time','restored_from','actions'],rows.map(r => [
        r.version,r.actor,time(r.published_at),r.operation === 'rollback' ? r.restored_from ?? 0 : '—',
        r.version === state.version ? label('active') : button(label('restore'),() => askRollback(r.version)),
      ]),'empty_history');
      readyControls();
    } else {
      auditRows = rows;
      showAudit();
    }
  } catch (err) { container.replaceChildren(el('p',err.message,'error')); }
}
function showAudit() {
  const query = $('audit-search').value.trim().toLowerCase();
  const filtered = auditRows.filter(r => !query || [r.request_id,r.subject,r.tenant,...(r.tables || []),...(r.rule_ids || [])]
    .some(item => String(item ?? '').toLowerCase().includes(query)));
  drawTable($('audit-list'),['time','version','actor','action','resource','decision','reason','matched_rules','request_id'],filtered.map(r => [
    time(r.at),r.version,[r.tenant,r.subject].filter(Boolean).join(' / '),label(r.action),r.tables?.join(', '),
    label(r.allowed?'allowed':'denied'),r.reason ? label(r.reason) : '—',r.rule_ids?.join(', '),r.request_id,
  ]),query?'no_audit_match':'empty_audit');
}
$('audit-search').oninput = showAudit;
$('refresh-history').onclick = () => loadRecords('history');
$('refresh-audit').onclick = () => loadRecords('audit');
function activePane() {
  const name = location.hash.slice(1);
  return ['resources','grants','preview','history','audit'].includes(name) ? name : 'resources';
}
function navigate() {
  const name = activePane();
  for (const pane of document.querySelectorAll('.pane')) pane.hidden = pane.id !== name;
  for (const link of document.querySelectorAll('.nav a')) {
    if (link.hash === '#'+name) link.setAttribute('aria-current','page');
    else link.removeAttribute('aria-current');
  }
  if (state.ready && (name === 'history' || name === 'audit')) void loadRecords(name);
}
window.addEventListener('hashchange',navigate);
navigate();
void load();
