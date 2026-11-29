'use strict';

// Harness Control Plane operator console.
// All data comes from the /api/v1/* control-plane endpoints.

const $ = (id) => document.getElementById(id);

function make(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

function valueOf(value, fallback = '\u2014') {
  if (value === undefined || value === null || value === '') return fallback;
  return String(value);
}

// Escape untrusted values that are inserted as HTML strings (error messages).
function escapeHtml(value) {
  return String(value)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function appendCell(row, content, tag = 'td') {
  const cell = make(tag);
  if (content instanceof Node) cell.appendChild(content);
  else cell.textContent = content;
  row.appendChild(cell);
  return cell;
}

function isArray(value) {
  return Array.isArray(value) ? value : [];
}

// --- Error banner -----------------------------------------------------------

// Errors are kept per source until that source succeeds again, so a failed
// request is never silently swallowed by a later successful poll.
const activeErrors = new Map();

function reportError(source, error) {
  const message = error && error.message ? error.message : String(error);
  activeErrors.set(source, message);
  renderBanner();
  updateStatusDot();
}

function clearError(source) {
  activeErrors.delete(source);
  renderBanner();
  updateStatusDot();
}

function clearAllErrors() {
  activeErrors.clear();
  renderBanner();
  updateStatusDot();
}

function renderBanner() {
  const banner = $('error-banner');
  const body = $('error-banner-body');
  const entries = Array.from(activeErrors.entries());
  if (entries.length === 0) {
    banner.hidden = true;
    body.innerHTML = '';
    return;
  }
  body.innerHTML = entries
    .map(([source, message]) =>
      '<div class="err-line"><span class="err-source">' +
      escapeHtml(source) + '</span> ' + escapeHtml(message) + '</div>')
    .join('');
  banner.hidden = false;
}

function updateStatusDot() {
  const degraded = activeErrors.has('overview');
  $('status-dot').classList.toggle('is-error', degraded);
  const label = $('status-label');
  label.classList.toggle('is-error', degraded);
  label.textContent = degraded ? 'DEGRADED' : 'LIVE';
}

// --- API --------------------------------------------------------------------

async function api(path, options = {}) {
  const response = await fetch(path, options);
  if (!response.ok) {
    throw new Error(path + ' -> HTTP ' + response.status + ' ' + response.statusText);
  }
  const data = await response.json();
  return data || {};
}

// --- Header -----------------------------------------------------------------

function tickClock() {
  $('utc-time').textContent =
    new Date().toISOString().replace('T', ' ').slice(0, 19) + ' UTC';
}

function renderHeader(data) {
  $('container-count').textContent = isArray(data.services).length + ' containers';
}

// --- Shared widgets ---------------------------------------------------------

function statusBadge(status) {
  const raw = valueOf(status, 'unknown');
  const state = raw.toLowerCase();
  const badge = make('span', 'badge', raw);
  if (state === 'ok' || state === 'healthy' || state === 'up' || state === 'running' || state === 'ready') {
    badge.classList.add('badge--ok');
  } else if (state === 'down' || state === 'error' || state === 'fail' || state === 'unhealthy' || state === 'denied') {
    badge.classList.add('badge--bad');
  } else {
    badge.classList.add('badge--warn');
  }
  return badge;
}

function attrList(obj) {
  const list = make('div', 'attr-list');
  for (const key of Object.keys(obj || {})) {
    let val = obj[key];
    if (val && typeof val === 'object') val = JSON.stringify(val);
    const row = make('div', 'attr-row');
    row.appendChild(make('span', 'attr-key', key));
    row.appendChild(make('span', 'attr-val', valueOf(val)));
    list.appendChild(row);
  }
  return list;
}

// --- Topology ---------------------------------------------------------------

function serviceCard(service) {
  const card = make('div', 'service-card');
  const head = make('div', 'service-card-head');
  head.appendChild(make('span', 'service-name', valueOf(service.name, 'unknown')));
  head.appendChild(statusBadge(service.status));
  card.appendChild(head);
  card.appendChild(make('div', 'mono-small', valueOf(service.spiffe_id)));
  return card;
}

function renderTopology(data) {
  const root = $('topology');
  root.innerHTML = '';
  const services = isArray(data.services);
  if (services.length === 0) {
    root.appendChild(make('p', 'empty', 'No services reported.'));
    return;
  }
  const groups = new Map();
  for (const raw of services) {
    const service = raw || {};
    const role = valueOf(service.role, 'unassigned');
    if (!groups.has(role)) groups.set(role, []);
    groups.get(role).push(service);
  }
  for (const role of Array.from(groups.keys()).sort()) {
    const group = make('div', 'role-group');
    group.appendChild(make('div', 'role-label', role));
    const grid = make('div', 'card-grid');
    for (const service of groups.get(role)) grid.appendChild(serviceCard(service));
    group.appendChild(grid);
    root.appendChild(group);
  }
}

// --- Metrics ----------------------------------------------------------------

const METRIC_CARDS = [
  { key: 'tasks', label: 'Tasks' },
  { key: 'model_calls', label: 'Model Calls' },
  { key: 'tool_calls', label: 'Tool Calls' },
  { key: 'policy_allowed', label: 'Policy Allowed', tone: 'ok' },
  { key: 'policy_denied', label: 'Policy Denied', tone: 'bad' },
  { key: 'egress_allowed', label: 'Egress Allowed', tone: 'ok' },
  { key: 'egress_denied', label: 'Egress Denied', tone: 'bad' },
  { key: 'avg_latency_ms', label: 'Avg Latency (ms)', tone: 'accent' },
];

function renderMetrics(data) {
  const root = $('metrics');
  root.innerHTML = '';
  const metrics = (data.metrics && typeof data.metrics === 'object') ? data.metrics : {};
  for (const spec of METRIC_CARDS) {
    const card = make('div', 'metric-card');
    if (spec.tone) card.classList.add('metric-card--' + spec.tone);
    card.appendChild(make('div', 'metric-label', spec.label));
    const value = metrics[spec.key];
    card.appendChild(make('div', 'metric-value',
      value === undefined || value === null ? '\u2014' : valueOf(value)));
    root.appendChild(card);
  }
}

// --- Warm pool --------------------------------------------------------------

const POOL_COUNTS = [
  { key: 'ready', label: 'Ready', tone: 'ok' },
  { key: 'busy', label: 'Busy', tone: 'warn' },
  { key: 'total', label: 'Total', tone: 'accent' },
];

function renderPool(data) {
  const summary = $('pool-summary');
  const unitsRoot = $('pool-units');
  const pool = (data.pool && typeof data.pool === 'object') ? data.pool : {};

  summary.innerHTML = '';
  for (const spec of POOL_COUNTS) {
    const box = make('div', 'pool-stat');
    box.appendChild(make('div', 'pool-stat-label', spec.label));
    box.appendChild(make('div', 'pool-stat-value tone-' + spec.tone,
      pool[spec.key] === undefined || pool[spec.key] === null ? '\u2014' : valueOf(pool[spec.key])));
    summary.appendChild(box);
  }

  unitsRoot.innerHTML = '';
  const units = isArray(pool.units);
  if (units.length === 0) {
    unitsRoot.appendChild(make('p', 'empty', 'No warm pool units.'));
    return;
  }
  const table = make('table', 'data-table');
  const thead = make('thead');
  const headerRow = make('tr');
  for (const label of ['Unit ID', 'State', 'Session', 'Lease Expires']) {
    appendCell(headerRow, label, 'th');
  }
  thead.appendChild(headerRow);
  table.appendChild(thead);
  const tbody = make('tbody');
  for (const raw of units) {
    const unit = raw || {};
    const row = make('tr');
    appendCell(row, valueOf(unit.id));
    appendCell(row, statusBadge(unit.state));
    appendCell(row, valueOf(unit.session_id));
    appendCell(row, valueOf(unit.lease_expires_at));
    tbody.appendChild(row);
  }
  table.appendChild(tbody);
  unitsRoot.appendChild(table);
}

// --- Trace waterfall --------------------------------------------------------

let selectedTraceId = null;

function waterfallBar(span, maxDuration) {
  const track = make('div', 'waterfall-track');
  const bar = make('div', 'waterfall-bar');
  const duration = Number(span.duration_ms) || 0;
  bar.style.width = Math.max(2, Math.round((duration / maxDuration) * 100)) + '%';
  const status = valueOf(span.status, '').toLowerCase();
  if (status === 'error' || status === 'fail') bar.classList.add('waterfall-bar--bad');
  track.appendChild(bar);
  return track;
}

function highlightTraceRows() {
  const rows = document.querySelectorAll('#traces-body tr[data-trace-id]');
  rows.forEach((row) => {
    row.classList.toggle('is-selected', row.dataset.traceId === selectedTraceId);
  });
}

function renderSpans(data) {
  const tbody = $('traces-body');
  tbody.innerHTML = '';
  const spans = isArray(data.spans);
  if (spans.length === 0) {
    const row = make('tr');
    const cell = make('td', 'empty', 'No spans recorded.');
    cell.colSpan = 6;
    row.appendChild(cell);
    tbody.appendChild(row);
    return;
  }
  const maxDuration = spans.reduce(
    (max, span) => Math.max(max, Number(span && span.duration_ms) || 0), 1);
  for (const raw of spans) {
    const span = raw || {};
    const row = make('tr', 'clickable-row');
    row.dataset.traceId = valueOf(span.trace_id);
    appendCell(row, valueOf(span.trace_id));
    appendCell(row, valueOf(span.name));
    appendCell(row, valueOf(span.service));
    appendCell(row, valueOf(span.duration_ms));
    appendCell(row, statusBadge(span.status));
    const barCell = appendCell(row, waterfallBar(span, maxDuration));
    barCell.className = 'waterfall-cell';
    const traceId = span.trace_id;
    row.addEventListener('click', () => { if (traceId) loadTrace(String(traceId)); });
    tbody.appendChild(row);
  }
  highlightTraceRows();
}

function spanDetail(span) {
  const block = make('div', 'span-detail');
  const head = make('div', 'span-detail-head');
  head.appendChild(make('span', 'span-detail-name', valueOf(span.name)));
  head.appendChild(statusBadge(span.status));
  block.appendChild(head);
  block.appendChild(make('div', 'mono-small',
    'span_id=' + valueOf(span.span_id) +
    '  parent=' + valueOf(span.parent_span_id, 'none') +
    '  service=' + valueOf(span.service) +
    '  duration_ms=' + valueOf(span.duration_ms) +
    '  start=' + valueOf(span.start)));
  const attrs = (span.attributes && typeof span.attributes === 'object') ? span.attributes : {};
  if (Object.keys(attrs).length > 0) block.appendChild(attrList(attrs));
  return block;
}

function renderTraceDetail(data) {
  const detail = $('trace-detail');
  detail.innerHTML = '';
  const spans = isArray(data.spans);
  detail.appendChild(make('div', 'detail-title',
    'Trace ' + (data.trace_id ? valueOf(data.trace_id) : '') + ' \u2014 ' + spans.length + ' spans'));
  if (spans.length === 0) {
    detail.appendChild(make('p', 'empty', 'No spans in this trace.'));
    return;
  }
  for (const raw of spans) detail.appendChild(spanDetail(raw || {}));
}

async function loadTrace(traceId) {
  selectedTraceId = traceId;
  highlightTraceRows();
  const detail = $('trace-detail');
  detail.innerHTML = '';
  detail.appendChild(make('p', 'muted', 'Loading trace ' + traceId + ' ...'));
  try {
    const data = await api('/api/v1/traces?trace_id=' + encodeURIComponent(traceId));
    clearError('trace');
    renderTraceDetail(data);
  } catch (error) {
    reportError('trace', error);
    detail.innerHTML = '';
    detail.appendChild(make('p', 'error-text', 'Failed to load trace.'));
  }
}

// --- Decision feed ----------------------------------------------------------

function renderDecisions(data) {
  const root = $('decisions');
  root.innerHTML = '';
  const decisions = isArray(data.decisions).slice();
  decisions.sort((a, b) => {
    const ta = Date.parse((a && a.time) || '') || 0;
    const tb = Date.parse((b && b.time) || '') || 0;
    return tb - ta;
  });
  if (decisions.length === 0) {
    root.appendChild(make('p', 'empty', 'No policy decisions yet.'));
    return;
  }
  for (const raw of decisions) {
    const decision = raw || {};
    const item = make('div', 'decision-item');
    const head = make('div', 'decision-head');
    head.appendChild(make('span', 'decision-type', valueOf(decision.type)));
    head.appendChild(make('span', 'mono-small', valueOf(decision.time)));
    item.appendChild(head);
    const detailText = valueOf(decision.detail);
    item.appendChild(make('div', 'decision-detail', detailText));
    const lower = detailText.toLowerCase();
    if (lower.includes('decision=deny') || lower.includes('denied')) {
      item.classList.add('decision-item--bad');
    } else if (lower.includes('decision=allow') || lower.includes('allowed')) {
      item.classList.add('decision-item--ok');
    }
    root.appendChild(item);
  }
}

// --- Sessions & event timelines --------------------------------------------

function renderEvents(events, container) {
  container.innerHTML = '';
  if (events.length === 0) {
    container.appendChild(make('p', 'empty', 'No events recorded.'));
    return;
  }
  const timeline = make('div', 'timeline');
  for (const raw of events) {
    const event = raw || {};
    const item = make('div', 'timeline-item');
    item.appendChild(make('div', 'timeline-dot'));
    const body = make('div', 'timeline-body');
    const head = make('div', 'timeline-head');
    head.appendChild(make('span', 'event-type', valueOf(event.type, 'event')));
    const time = event.time || event.timestamp;
    if (time) head.appendChild(make('span', 'mono-small', valueOf(time)));
    body.appendChild(head);
    const skip = { type: true, time: true, timestamp: true };
    const extras = {};
    for (const key of Object.keys(event)) if (!skip[key]) extras[key] = event[key];
    if (Object.keys(extras).length > 0) body.appendChild(attrList(extras));
    item.appendChild(body);
    timeline.appendChild(item);
  }
  container.appendChild(timeline);
}

async function loadSession(sessionId, source) {
  const isTask = source === 'task';
  const container = $(isTask ? 'task-timeline' : 'session-events');
  const title = $(isTask ? 'task-timeline-title' : 'session-events-title');
  const errorSource = isTask ? 'task-session' : 'session';
  container.innerHTML = '';
  title.textContent = 'Session ' + sessionId;
  container.appendChild(make('p', 'muted', 'Loading events ...'));
  try {
    const data = await api('/api/v1/sessions/' + encodeURIComponent(sessionId));
    clearError(errorSource);
    renderEvents(isArray(data.events), container);
  } catch (error) {
    reportError(errorSource, error);
    container.innerHTML = '';
    container.appendChild(make('p', 'error-text', 'Failed to load session events.'));
  }
}

function renderSessions(data) {
  const root = $('sessions');
  root.innerHTML = '';
  const sessions = isArray(data.sessions);
  if (sessions.length === 0) {
    root.appendChild(make('p', 'empty', 'No active sessions.'));
    return;
  }
  for (const raw of sessions) {
    const session = raw || {};
    const item = make('div', 'session-item clickable-row');
    item.appendChild(make('span', 'session-id', valueOf(session.session_id)));
    item.appendChild(make('span', 'mono-small',
      'events=' + valueOf(session.events) + '  last=' + valueOf(session.last)));
    const id = session.session_id;
    if (id) item.addEventListener('click', () => loadSession(String(id), 'session'));
    root.appendChild(item);
  }
}

// --- Task submit ------------------------------------------------------------

function renderTaskResult(data) {
  const result = $('task-result');
  result.innerHTML = '';
  const grid = make('div', 'task-meta');
  for (const spec of [
    { label: 'Status', key: 'status' },
    { label: 'Session', key: 'session_id' },
    { label: 'Steps', key: 'steps' },
  ]) {
    const box = make('div', 'task-meta-item');
    box.appendChild(make('span', 'task-meta-label', spec.label));
    box.appendChild(make('span', 'task-meta-value', valueOf(data[spec.key])));
    grid.appendChild(box);
  }
  result.appendChild(grid);
  result.appendChild(make('div', 'field-label', 'Output'));
  result.appendChild(make('pre', 'output-block', valueOf(data.output, '(no output)')));
}

async function submitTask(submitEvent) {
  submitEvent.preventDefault();
  const input = $('task-input').value.trim();
  const button = $('task-submit');
  const result = $('task-result');
  const timeline = $('task-timeline');
  if (!input) {
    reportError('task', new Error('Task input must not be empty.'));
    return;
  }
  button.disabled = true;
  button.textContent = 'Running...';
  $('task-timeline-title').textContent = 'Event timeline';
  result.innerHTML = '';
  timeline.innerHTML = '';
  result.appendChild(make('p', 'muted', 'Submitting task ...'));
  try {
    const data = await api('/api/v1/tasks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ input }),
    });
    clearError('task');
    renderTaskResult(data);
    const sessionId = data.session_id;
    if (sessionId) {
      await loadSession(String(sessionId), 'task');
    } else {
      timeline.appendChild(make('p', 'empty', 'No session_id returned; skipping event timeline.'));
    }
    // Refresh the overview so the new session appears without waiting for the poll.
    fetchOverview();
  } catch (error) {
    reportError('task', error);
    result.innerHTML = '';
    result.appendChild(make('p', 'error-text', 'Task submission failed.'));
  } finally {
    button.disabled = false;
    button.textContent = 'Run Task';
  }
}

// --- Governance evidence ----------------------------------------------------

async function fetchChain() {
  try {
    const [chain, worm] = await Promise.all([
      api('/api/v1/audit-chain'),
      api('/api/v1/worm')
    ]);
    clearError('chain');
    const box = $('chain-info');
    box.textContent = '';
    box.appendChild(make('div', 'field-label', 'Audit chain'));
    const head = String((chain && chain.head_hash) || '').slice(0, 16);
    const count = valueOf(chain && chain.events, '0');
    const objects = isArray(worm && worm.objects) ? worm.objects.length : 0;
    box.appendChild(make('p', '', 'backend=' + valueOf(chain && chain.backend, 'unknown')
      + '  events=' + count + '  head=' + (head || 'none')
      + '  WORM objects=' + objects));
    const wormHead = String((worm && worm.head_hash) || '').slice(0, 16);
    box.appendChild(make('p', 'muted', 'WORM head=' + (wormHead || 'none')
      + ' (no update or delete endpoint)'));
  } catch (error) {
    reportError('chain', error);
  }
}

async function submitMCP() {
  const button = $('mcp-submit');
  button.disabled = true;
  try {
    const result = await api('/api/v1/mcp', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ tool: 'echo', arguments: { text: 'harness-mcp-ok' } })
    });
    clearError('mcp');
    $('mcp-result').textContent = 'status=' + valueOf(result && result.status)
      + ' output=' + valueOf(result && result.output);
    fetchOverview();
    fetchChain();
  } catch (error) {
    reportError('mcp', error);
  } finally {
    button.disabled = false;
  }
}

// --- HITL and lifecycle controls --------------------------------------------

async function postControl(path, body, source) {
  try {
    const data = await api(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body || {})
    });
    clearError(source);
    return data;
  } catch (error) {
    reportError(source, error);
    return null;
  }
}

async function requestApproval() {
  const out = await postControl('/api/v1/tasks', { input: 'publish artifact demo' }, 'hitl');
  if (!out) return;
  $('hitl-result').textContent = 'status=' + valueOf(out.status)
    + ' approval_id=' + valueOf(out.approval_id, 'none');
  fetchOverview();
}

async function resolveApproval(id, decision) {
  const out = await postControl(
    '/api/v1/approvals/' + encodeURIComponent(id) + '/decision',
    { decision: decision }, 'approval');
  if (!out) return;
  $('control-result').textContent = 'approval ' + id + ' -> ' + valueOf(out.status);
  fetchOverview();
  fetchChain();
}

function renderApprovals(data) {
  const root = $('approvals');
  root.textContent = '';
  const list = isArray(data.approvals);
  if (list.length === 0) {
    root.appendChild(make('p', 'empty', 'No approvals yet.'));
    return;
  }
  for (const raw of list) {
    const a = raw || {};
    const item = make('div', 'decision-item');
    const head = make('div', 'decision-head');
    head.appendChild(make('span', 'decision-type', valueOf(a.approval_id)));
    head.appendChild(make('span', 'mono-small', valueOf(a.status) + ' / ' + valueOf(a.tenant)));
    item.appendChild(head);
    item.appendChild(make('p', 'mono-small',
      'tool=' + valueOf(a.tool) + '  thread=' + valueOf(a.thread_id)));
    if (a.status === 'pending') {
      const bar = make('div', 'task-form');
      const yes = make('button', 'btn', 'Approve');
      const no = make('button', 'btn', 'Reject');
      yes.type = 'button';
      no.type = 'button';
      yes.addEventListener('click', () => resolveApproval(String(a.approval_id), 'approve'));
      no.addEventListener('click', () => resolveApproval(String(a.approval_id), 'reject'));
      bar.appendChild(yes);
      bar.appendChild(no);
      item.appendChild(bar);
    }
    root.appendChild(item);
  }
}

function renderTenants(data) {
  const root = $('tenants');
  root.textContent = '';
  const list = isArray(data.tenants);
  if (list.length === 0) {
    root.appendChild(make('p', 'empty', 'No tenant budget usage yet.'));
    return;
  }
  for (const raw of list) {
    const t = raw || {};
    root.appendChild(make('p', 'mono-small',
      valueOf(t.tenant) + '  sessions=' + valueOf(t.sessions)
      + '  tokens=' + valueOf(t.tokens) + '  budget=' + valueOf(t.budget)));
  }
}

async function revokeSVID() {
  const out = await postControl('/api/v1/revoke', {
    spiffe_id: $('revoke-id').value, reason: 'operator console'
  }, 'revoke');
  if (!out) return;
  $('control-result').textContent = 'revoked ' + valueOf(out.spiffe_id)
    + '  serials=' + (isArray(out.revoked_serials) ? out.revoked_serials.length : 0);
}

async function showCRL() {
  try {
    const data = await api('/api/v1/crl');
    clearError('crl');
    $('control-result').textContent = 'CRL entries='
      + (isArray(data.revoked_serials) ? data.revoked_serials.length : 0);
  } catch (error) {
    reportError('crl', error);
  }
}

async function sandboxAction(action) {
  const out = await postControl(
    '/api/v1/sandboxes/sandbox-1/' + action, {}, 'sandbox');
  if (!out) return;
  $('control-result').textContent = 'sandbox-1 ' + action + ' -> '
    + valueOf(out.suspended, action === 'suspend');
  fetchOverview();
}

// --- Long-running background jobs -------------------------------------------

let activeJob = null;

async function startLongJob() {
  const argv = $('long-argv').value.trim().split(/\s+/).filter(Boolean);
  if (argv.length === 0) return;
  try {
    const data = await api('/api/v1/exec', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ argv: argv })
    });
    clearError('long');
    activeJob = { id: data.job_id, unit: data.unit_id, cursor: 0 };
    $('long-result').textContent = 'job=' + valueOf(data.job_id)
      + ' unit=' + valueOf(data.unit_id) + ' status=running';
  } catch (error) {
    reportError('long', error);
  }
}

async function pollLongJob() {
  if (!activeJob) {
    $('long-result').textContent = 'Start a job first.';
    return;
  }
  try {
    const data = await api('/api/v1/exec/' + encodeURIComponent(activeJob.id)
      + '?unit_id=' + encodeURIComponent(activeJob.unit)
      + '&cursor=' + activeJob.cursor);
    clearError('long');
    activeJob.cursor = data.next_cursor || activeJob.cursor;
    $('long-result').textContent = 'status=' + valueOf(data.status)
      + ' duration=' + valueOf(data.duration_ms, '0') + 'ms'
      + ' out=' + valueOf(data.stdout, '').trim().slice(0, 80);
  } catch (error) {
    reportError('long', error);
  }
}

// --- Polling ----------------------------------------------------------------

function renderAll(data) {
  renderHeader(data);
  renderTopology(data);
  renderMetrics(data);
  renderPool(data);
  renderSpans(data);
  renderDecisions(data);
  renderSessions(data);
  renderApprovals(data);
  renderTenants(data);
}

async function fetchOverview() {
  try {
    const data = await api('/api/v1/overview');
    clearError('overview');
    renderAll(data);
  } catch (error) {
    reportError('overview', error);
  }
}

function start() {
  $('task-form').addEventListener('submit', submitTask);
  $('mcp-submit').addEventListener('click', submitMCP);
  $('hitl-submit').addEventListener('click', requestApproval);
  $('revoke-submit').addEventListener('click', revokeSVID);
  $('crl-submit').addEventListener('click', showCRL);
  $('long-submit').addEventListener('click', startLongJob);
  $('long-poll').addEventListener('click', pollLongJob);
  $('suspend-submit').addEventListener('click', () => sandboxAction('suspend'));
  $('resume-submit').addEventListener('click', () => sandboxAction('resume'));
  $('error-banner-close').addEventListener('click', clearAllErrors);
  tickClock();
  setInterval(tickClock, 1000);
  fetchOverview();
  fetchChain();
  setInterval(fetchOverview, 2000);
  setInterval(fetchChain, 10000);
}

document.addEventListener('DOMContentLoaded', start);
