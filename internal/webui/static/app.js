// The Leash console. No framework and no build step: the page is built from
// DOM nodes (never HTML strings), so nothing from the cluster is ever parsed
// as markup.
'use strict';

const POLL_MS = 5000;
const STALE_MS = 20000;

const state = {
  me: null,
  namespaces: [],
  canListNamespaces: true,
  ns: load('leash.ns', ''),
  snap: null,
  error: null, // {status, message}
  lastOk: 0,
  skew: 0, // browser clock minus server clock, ms
  approval: null, // "ns/name" of the selected ToolApproval
  run: null, // "ns/name" of the selected AgentRun
  runFilter: 'active',
  policyFilter: '',
  reason: '',
  busy: false,
};

// ---------- small helpers ----------

function load(key, fallback) {
  try { return localStorage.getItem(key) ?? fallback; } catch { return fallback; }
}
function save(key, value) {
  try { localStorage.setItem(key, value); } catch { /* storage may be off */ }
}

// h builds an element. props: class, text, on (event handlers), style (object),
// anything else becomes an attribute. false/null attributes are left out.
function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === false || v === null || v === undefined) continue;
    if (k === 'class') el.className = v;
    else if (k === 'text') el.textContent = v;
    else if (k === 'on') for (const [ev, fn] of Object.entries(v)) el.addEventListener(ev, fn);
    else if (k === 'style') Object.assign(el.style, v);
    else if (k === 'value') el.value = v;
    else el.setAttribute(k, v === true ? '' : String(v));
  }
  for (const kid of kids.flat(Infinity)) {
    if (kid === null || kid === undefined || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

const key = (o) => `${o.namespace}/${o.name}`;
const now = () => Date.now() - state.skew;
const enc = encodeURIComponent;

function human(n) {
  n = Number(n || 0);
  if (n >= 1e6) return `${(n / 1e6).toFixed(n >= 1e7 ? 1 : 2).replace(/\.?0+$/, '')}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(n >= 1e4 ? 0 : 1).replace(/\.0$/, '')}k`;
  return String(n);
}
function usd(micros) {
  const cents = Math.round(Number(micros || 0) / 10000);
  return `$${(cents / 100).toFixed(2)}`;
}
function duration(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 && m < 10 ? `${m}m ${s % 60}s` : `${m}m`;
  const hr = Math.floor(m / 60);
  if (hr < 48) return m % 60 ? `${hr}h ${m % 60}m` : `${hr}h`;
  return `${Math.floor(hr / 24)}d`;
}
const ago = (t) => (t ? `${duration(now() - Date.parse(t))} ago` : '–');
function clock(t) {
  if (!t) return '–';
  const d = new Date(t);
  const sameDay = new Date(now()).toDateString() === d.toDateString();
  const time = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  return sameDay ? time : `${d.toLocaleDateString([], { day: 'numeric', month: 'short' })}, ${time}`;
}
const pct = (used, budget) => (budget > 0 ? Math.min(100, Math.round((used * 100) / budget)) : 0);

function meter(used, budget, big) {
  const p = pct(used, budget);
  return h('span', { class: `meter${big ? ' big' : ''}${p >= 90 ? ' over' : ''}`, role: 'img', 'aria-label': `${p}% used` },
    h('span', { style: { width: `${p}%` } }));
}

function tag(text, kind) { return h('span', { class: `tag tag-${kind}` }, text); }

function phaseTag(p) {
  if (p.frozen || p.phase === 'Frozen') return tag('Frozen', 'frozen');
  if (p.phase === 'Error') return tag('Error', 'bad');
  const cond = (t) => (p.conditions || []).some((c) => c.type === t && c.status === 'True');
  if (cond('EgressWidened')) return tag('Widened', 'warn');
  if (cond('Degraded')) return tag('Degraded', 'warn');
  if (p.exhausted) return tag('Budget spent', 'warn');
  if (p.phase === 'Enforced') return tag('Enforced', 'ok');
  return tag(p.phase || 'Pending', 'muted');
}

function stateTag(s) {
  return { Waiting: tag('Waiting', 'indigo'), Approved: tag('Approved', 'ok'), Denied: tag('Denied', 'bad'), Expired: tag('Expired', 'muted') }[s] || tag(s, 'muted');
}

function toast(message, bad) {
  const t = document.getElementById('toast');
  t.textContent = message;
  t.classList.toggle('bad', !!bad);
  t.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { t.hidden = true; }, bad ? 8000 : 5000);
}

// ---------- API ----------

async function api(path, opts = {}) {
  const init = { method: opts.method || 'GET', headers: { Accept: 'application/json' }, credentials: 'same-origin' };
  if (opts.body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.headers['X-Leash-Request'] = '1';
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  let data = null;
  try { data = await res.json(); } catch { /* not JSON */ }
  if (!res.ok) {
    const err = new Error((data && data.error) || `${res.status} ${res.statusText}`);
    err.status = res.status;
    throw err;
  }
  return data;
}

async function refresh() {
  try {
    const q = state.ns ? `?namespace=${enc(state.ns)}` : '';
    const snap = await api(`/api/snapshot${q}`);
    state.snap = snap;
    state.skew = Date.now() - Date.parse(snap.now);
    state.error = null;
    state.lastOk = Date.now();
  } catch (e) {
    state.error = { status: e.status || 0, message: e.message };
  }
  render();
}

let pollTimer;
function schedule() {
  clearTimeout(pollTimer);
  pollTimer = setTimeout(async () => {
    if (!document.hidden && !state.busy) await refresh();
    schedule();
  }, POLL_MS);
}

// ---------- routing ----------

function route() {
  const parts = location.hash.replace(/^#\/?/, '').split('/').filter(Boolean).map(decodeURIComponent);
  const [page = 'overview', ns, name] = parts;
  return { page, ns, name };
}

function go(hash) {
  if (location.hash === hash) render();
  else location.hash = hash;
}

// ---------- header ----------

function renderHeader() {
  const r = route();
  const current = { overview: 'overview', approvals: 'approvals', runs: 'runs', policies: 'policies' }[r.page] || 'overview';
  for (const a of document.querySelectorAll('.nav a')) {
    if (a.dataset.route === current) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  const badge = document.getElementById('pending-badge');
  const pending = state.snap ? state.snap.totals.pending : 0;
  badge.hidden = !pending;
  badge.textContent = pending;
  const who = document.getElementById('who');
  if (state.me) {
    who.textContent = state.me.user;
    who.dataset.initial = (state.me.user.replace(/^[^:]*:/, '')[0] || '?').toUpperCase();
  }
}

function renderNamespacePicker() {
  const sel = document.getElementById('ns-select');
  const input = document.getElementById('ns-input');
  sel.hidden = !state.canListNamespaces;
  input.hidden = state.canListNamespaces;
  if (state.canListNamespaces) {
    sel.replaceChildren(
      h('option', { value: '', text: 'All namespaces' }),
      ...state.namespaces.map((n) => h('option', { value: n, text: n })),
    );
    if (state.ns && !state.namespaces.includes(state.ns)) sel.append(h('option', { value: state.ns, text: state.ns }));
    sel.value = state.ns;
  } else {
    input.value = state.ns;
  }
}

function setNamespace(ns) {
  ns = ns.trim();
  if (ns === state.ns) return;
  state.ns = ns;
  state.approval = null;
  state.run = null;
  save('leash.ns', ns);
  state.snap = null;
  render();
  refresh();
}

// ---------- page pieces ----------

function hero(eyebrow, title, lede, extra) {
  return h('section', { class: 'hero' },
    h('div', { class: 'wrap' },
      h('div', { class: 'hero-copy' },
        eyebrow && h('p', { class: 'eyebrow' }, eyebrow),
        h('h1', {}, title),
        lede && h('p', { class: 'lede' }, lede)),
      extra));
}

function liveChip() {
  const stale = !state.lastOk || Date.now() - state.lastOk > STALE_MS;
  return h('span', { class: 'chip' }, h('span', { class: `live-dot${stale ? ' stale' : ''}`, 'aria-hidden': 'true' }),
    stale ? 'Not updating' : 'Live, every 5s');
}

function scopeLabel() { return state.ns ? `Namespace ${state.ns}` : 'All namespaces'; }

function readOnlyNote() {
  if (!state.me || state.me.writeActions) return null;
  return h('div', { class: 'note note-indigo', role: 'note' },
    h('span', {}, 'This console is read-only. To approve and freeze here, set ',
      h('code', {}, 'webUI.writeActions=true'), ' in the Helm chart. You can still use ',
      h('code', {}, 'kubectl leash'), ' or Slack.'));
}

function warnings() {
  const w = (state.snap && state.snap.warnings) || [];
  return w.length ? h('div', { class: 'note note-warn', role: 'note' }, w.join(' ')) : null;
}

function errorPage() {
  const e = state.error;
  const needNs = e.status === 403 && !state.ns;
  return [
    hero('Leash', needNs ? 'Pick a namespace.' : 'Something went wrong.', e.message),
    h('div', { class: 'wrap page' },
      needNs
        ? h('form', { class: 'card', on: { submit: (ev) => { ev.preventDefault(); setNamespace(ev.target.ns.value); } } },
          h('label', { for: 'ns-ask', class: 'label' }, 'Namespace'),
          h('input', { id: 'ns-ask', name: 'ns', class: 'field mono', placeholder: 'agents', required: true }),
          h('div', { class: 'actions' }, h('button', { class: 'btn btn-primary', type: 'submit' }, 'Show this namespace')))
        : h('div', { class: 'actions' }, h('button', { class: 'btn btn-ghost', type: 'button', on: { click: refresh } }, 'Try again'))),
  ];
}

function loadingPage() {
  return [hero('Leash', 'Loading…', 'Reading your agents from the cluster.')];
}

// ---------- overview ----------

function overviewPage() {
  const s = state.snap;
  const t = s.totals;
  const firstWaiting = s.approvals.find((a) => a.state === 'Waiting');
  const lede = t.policies === 0
    ? 'No AgentPolicies here yet. Create one to put agents on a leash.'
    : `${t.agentsRunning} agent${t.agentsRunning === 1 ? '' : 's'} running under ${t.policies} polic${t.policies === 1 ? 'y' : 'ies'}.` +
      (t.pending ? ` ${t.pending} tool call${t.pending === 1 ? ' is' : 's are'} waiting for a person.` : ' Nothing is waiting for you.');

  return [
    hero(scopeLabel(), 'Your agents, today.', lede,
      h('div', { class: 'chips' }, liveChip(), state.me && h('span', { class: 'chip' }, `Signed in as ${state.me.user}`))),
    h('div', { class: 'wrap page' },
      warnings(),
      h('section', { class: 'tiles', 'aria-label': 'Today' },
        h('a', { class: 'tile tile-indigo', href: '#/approvals' },
          h('span', { class: 'num' }, 'Waiting for you'),
          h('span', { class: 'tile-value' }, t.pending),
          h('span', { class: 'tile-note', 'data-expires': firstWaiting && firstWaiting.expiresAt, 'data-prefix': 'First expires in ' },
            firstWaiting ? expiresText(firstWaiting.expiresAt, 'First expires in ') : 'Nothing to decide')),
        tile('Agents running', t.agentsRunning, t.frozen ? `${t.frozen} polic${t.frozen === 1 ? 'y' : 'ies'} frozen` : 'None frozen'),
        tile('Tokens today', human(t.tokensToday), 'Resets at 00:00 UTC'),
        h('div', { class: 'tile' },
          h('span', { class: 'num' }, 'Cost today'),
          h('span', { class: 'tile-value' }, usd(t.costTodayMicros)),
          t.costBudgetMicros > 0 ? meter(t.costTodayMicros, t.costBudgetMicros) : h('span', { class: 'tile-note' }, 'No cost budgets')),
        h('div', { class: 'tile tile-dark' },
          h('span', { class: 'num' }, 'Calls refused'),
          h('span', { class: 'tile-value' }, t.refused),
          h('span', { class: 'tile-note' }, 'by agents running now'))),
      h('section', { class: 'section', 'aria-labelledby': 'att' },
        h('h2', { id: 'att', class: 'h2' }, 'Needs attention'),
        s.attention.length ? h('ul', { class: 'list' }, s.attention.map(attentionItem))
          : h('div', { class: 'empty' }, h('strong', {}, 'All quiet.'), 'No approvals waiting and nothing wrong with your policies.')),
      policiesSection()),
  ];
}

function tile(label, value, note) {
  return h('div', { class: 'tile' }, h('span', { class: 'num' }, label), h('span', { class: 'tile-value' }, value), h('span', { class: 'tile-note' }, note));
}

const attentionKinds = {
  approval: ['Approval', 'indigo', 'Review'],
  error: ['Error', 'bad', 'Open policy'],
  unguarded: ['Unguarded pods', 'bad', 'Open policy'],
  noIdentity: ['Pods without identity', 'warn', 'Open policy'],
  widened: ['Egress widened', 'warn', 'Details'],
  degraded: ['Degraded', 'warn', 'Details'],
  budget: ['Budget spent', 'warn', 'Open policy'],
  rateLimited: ['Rate limited', 'warn', 'Open policy'],
  frozen: ['Frozen', 'frozen', 'Open policy'],
};

function attentionItem(a) {
  const [label, kind, cta] = attentionKinds[a.kind] || [a.kind, 'muted', 'Open'];
  const href = a.kind === 'approval' ? `#/approvals/${enc(a.namespace)}/${enc(a.name)}`
    : a.policy ? `#/policies/${enc(a.namespace)}/${enc(a.policy)}` : '#/policies';
  return h('li', {},
    tag(label, kind),
    h('span', { class: 'grow' }, a.policy && h('b', {}, a.policy), a.policy && ' · ', a.message,
      !state.ns && h('span', { class: 'muted' }, ` (${a.namespace})`)),
    h('a', { class: 'go', href }, `${cta} →`));
}

function policiesSection() {
  const s = state.snap;
  const f = state.policyFilter.toLowerCase();
  const rows = s.policies.filter((p) => !f || p.name.toLowerCase().includes(f) || p.namespace.toLowerCase().includes(f));
  return h('section', { class: 'section', 'aria-labelledby': 'pol' },
    h('div', { class: 'section-head' },
      h('h2', { id: 'pol', class: 'h2' }, 'Agent policies'),
      h('label', { class: 'search' },
        h('span', { class: 'sr-only' }, 'Filter policies'),
        h('input', { id: 'policy-filter', placeholder: 'Filter policies', value: state.policyFilter, on: { input: (e) => { state.policyFilter = e.target.value; render(); } } }))),
    s.policies.length === 0
      ? h('div', { class: 'empty' }, h('strong', {}, 'No AgentPolicies.'), 'See the quick start at leash.simplyzee.dev to add one.')
      : h('div', { class: 'table-box' },
        h('table', { class: 't' },
          h('thead', {}, h('tr', {},
            ['Policy', 'State', 'Tokens today', 'Cost today', 'Agents', 'Waiting'].map((c) => h('th', { scope: 'col' }, c)))),
          h('tbody', {}, rows.map((p) => h('tr', {},
            h('th', { scope: 'row' }, h('a', { class: 'name', href: `#/policies/${enc(p.namespace)}/${enc(p.name)}` }, p.name,
              h('small', {}, [p.namespace, p.backend].filter(Boolean).join(' · ')))),
            h('td', {}, phaseTag(p)),
            h('td', {}, p.modelsAllowed
              ? h('div', { class: 'section', style: { gap: '8px' } },
                h('span', { class: 'meter-row' }, h('span', {}, 'tokens'), h('span', {}, p.tokenBudget ? `${human(p.tokensToday)} / ${human(p.tokenBudget)}` : human(p.tokensToday))),
                p.tokenBudget ? meter(p.tokensToday, p.tokenBudget) : null)
              : h('span', { class: 'muted' }, 'no models')),
            h('td', { class: 'num-cell' }, usd(p.costTodayMicros), p.costBudgetMicros ? h('span', { class: 'muted' }, ` / ${usd(p.costBudgetMicros)}`) : null),
            h('td', {}, p.agents),
            h('td', {}, p.pending ? tag(`${p.pending} waiting`, 'indigo') : h('span', { class: 'muted' }, '–'))))))));
}

// ---------- approvals ----------

function expiresText(t, prefix = 'in ') {
  if (!t) return 'no expiry';
  const left = Date.parse(t) - now();
  return left > 0 ? `${prefix}${duration(left)}` : 'expired';
}

function prettyArgs(raw) {
  let text = raw || '';
  try { text = JSON.stringify(JSON.parse(raw), null, 2); } catch { /* show as sent */ }
  return text.split('\n').map((line) => {
    const m = line.match(/^(\s*)("(?:[^"\\]|\\.)*")(\s*:\s*)(.*)$/);
    if (m) return h('span', {}, m[1], h('span', { class: 'k' }, m[2]), m[3], h('span', { class: 'v' }, m[4]), '\n');
    const v = line.match(/^(\s*)(.*?)(,?)$/);
    const isValue = v && !/^[[\]{}]/.test(v[2]);
    return h('span', {}, v ? v[1] : '', isValue ? h('span', { class: 'v' }, v[2]) : (v ? v[2] : line), v ? v[3] : '', '\n');
  });
}

function approvalsPage() {
  const s = state.snap;
  const r = route();
  const waiting = s.approvals.filter((a) => a.state === 'Waiting');
  const decided = s.approvals.filter((a) => a.state !== 'Waiting');
  if (r.ns && r.name) state.approval = `${r.ns}/${r.name}`;
  let cur = s.approvals.find((a) => key(a) === state.approval);
  if (!cur) cur = waiting[0] || null;

  const queue = h('section', { class: 'side-col', 'aria-labelledby': 'q' },
    h('h2', { id: 'q', class: 'label' }, `Waiting · ${waiting.length}`),
    waiting.length ? waiting.map((a) => queueItem(a, cur)) : h('p', { class: 'muted' }, 'Nothing is waiting.'),
    decided.length ? [h('h2', { class: 'label', style: { marginTop: '16px' } }, 'Decided in the last day'), decided.map((a) => queueItem(a, cur))] : null);

  return [
    hero('Approvals', 'A person decides.', 'These tool calls are held by a policy. The agent waits for your answer, and if nobody answers before the call expires, it’s refused.'),
    h('div', { class: 'wrap page' },
      readOnlyNote(), warnings(),
      s.approvals.length === 0
        ? h('div', { class: 'empty' }, h('strong', {}, 'Nothing to decide.'), 'When a policy holds a tool call for a person, it shows up here.')
        : h('div', { class: 'split' }, queue, h('div', { class: 'main-col' }, cur ? decisionPanel(cur) : h('div', { class: 'empty' }, 'Pick an approval.')))),
  ];
}

function queueItem(a, cur) {
  const selected = cur && key(a) === key(cur);
  return h('button', {
    type: 'button', class: 'queue-item', 'aria-current': selected ? 'true' : 'false',
    on: { click: () => { state.approval = key(a); state.reason = ''; go(`#/approvals/${enc(a.namespace)}/${enc(a.name)}`); } },
  },
  h('span', { class: 'queue-top' }, h('span', { class: 'queue-tool' }, `${a.server}/${a.tool}`), stateTag(a.state)),
  h('span', { class: 'queue-meta' }, a.policy, ' · ', a.namespace, ' · ',
    a.state === 'Waiting' ? `waiting ${duration(now() - Date.parse(a.createdAt))}` : (a.decidedBy ? `by ${a.decidedBy}` : clock(a.expiresAt))));
}

function decisionPanel(a) {
  const run = state.snap.runs.find((r) => r.namespace === a.namespace && r.pod === a.pod);
  const canWrite = state.me && state.me.writeActions;
  const decide = async (decision) => {
    state.busy = true;
    render();
    try {
      await api(`/api/approvals/${enc(a.namespace)}/${enc(a.name)}`, { method: 'POST', body: { decision, reason: state.reason } });
      toast(`${decision} ${a.server}/${a.tool}. Recorded as ${state.me.user} in the audit log.`);
      state.reason = '';
    } catch (e) {
      toast(e.message, true);
    } finally {
      state.busy = false;
      await refresh();
    }
  };
  return h('section', { class: 'decision', 'aria-labelledby': 'd' },
    h('div', { class: 'decision-head' },
      h('div', {},
        h('h2', { id: 'd' }, `${a.server}/${a.tool}`),
        h('p', {}, h('b', {}, a.policy), ' wants to run this tool',
          a.rule ? [' (held by the rule “', a.rule, '”)'] : ' (it needs a person to approve)', '.')),
      stateTag(a.state)),
    h('dl', { class: 'facts' },
      fact('Agent pod', a.pod, true),
      fact('Namespace', a.namespace),
      fact('This run so far', run ? h('a', { href: `#/runs/${enc(run.namespace)}/${enc(run.name)}` }, `${human(run.tokens.total)} tokens · ${run.toolCalls} tool calls`) : '–'),
      a.state === 'Waiting'
        ? fact('Expires', h('span', { class: 'expires', 'data-expires': a.expiresAt, 'data-prefix': 'in ' }, expiresText(a.expiresAt)))
        : fact('Decided', a.decidedAt ? clock(a.decidedAt) : 'expired')),
    h('div', { class: 'pane' },
      h('div', { class: 'term-head', 'aria-hidden': 'true' },
        h('i', { style: { background: '#f87171' } }), h('i', { style: { background: '#fbbf24' } }), h('i', { style: { background: '#4ade80' } }),
        h('span', { style: { marginLeft: '8px' } }, 'arguments')),
      h('pre', { 'aria-label': 'Arguments' }, a.arguments ? prettyArgs(a.arguments) : h('span', { class: 'c-muted' }, '(no arguments)'))),
    h('p', { class: 'muted', style: { marginTop: '-10px', fontSize: '13px' } },
      a.argumentsTruncated ? 'Cut to the first 4 KiB. ' : '',
      'Shown as the gateway received them. Redaction covers what tools send back, not arguments, so check before you share.'),
    a.state === 'Waiting'
      ? h('div', { class: 'form' },
        h('label', { for: 'reason' }, 'Reason ', h('span', {}, '(optional, sent back to the agent if you deny)')),
        h('input', { id: 'reason', class: 'field', maxlength: '1024', placeholder: 'not on a Friday', value: state.reason, disabled: !canWrite || state.busy,
          on: { input: (e) => { state.reason = e.target.value; } } }),
        h('div', { class: 'actions' },
          h('button', { type: 'button', class: 'btn btn-approve', disabled: !canWrite || state.busy, on: { click: () => decide('Approved') } }, 'Approve'),
          h('button', { type: 'button', class: 'btn btn-deny', disabled: !canWrite || state.busy, on: { click: () => decide('Denied') } }, 'Deny'),
          h('span', { class: 'muted', style: { fontSize: '13px' } }, state.me ? `Decisions are final and recorded as ${state.me.user}.` : '')))
      : h('div', { class: `note ${a.state === 'Approved' ? 'note-ok' : a.state === 'Denied' ? 'note-bad' : 'note-warn'}`, role: 'status' },
        a.state === 'Expired' ? 'Nobody answered in time, so the call was refused.'
          : [a.state, ' by ', h('b', {}, a.decidedBy || 'someone'), a.reason ? [': “', a.reason, '”'] : '.']));
}

function fact(label, value, mono) {
  return h('div', {}, h('dt', {}, label), h('dd', { class: mono ? 'mono' : '' }, value));
}

// ---------- runs ----------

const runFilters = {
  active: ['Running', (r) => r.phase !== 'Completed'],
  completed: ['Completed', (r) => r.phase === 'Completed'],
  refused: ['With refusals', (r) => r.denied > 0],
};

function runsPage() {
  const s = state.snap;
  const r = route();
  if (r.ns && r.name) state.run = `${r.ns}/${r.name}`;
  const [, test] = runFilters[state.runFilter];
  const rows = s.runs.filter(test);
  let cur = s.runs.find((x) => key(x) === state.run) || rows[0] || null;

  const seg = h('div', { class: 'seg', role: 'group', 'aria-label': 'Show' },
    Object.entries(runFilters).map(([id, [label, fn]]) => h('button', {
      type: 'button', 'aria-pressed': state.runFilter === id ? 'true' : 'false',
      on: { click: () => { state.runFilter = id; render(); } },
    }, `${label} · ${s.runs.filter(fn).length}`)));

  return [
    hero('Runs', 'What each agent did.', 'One run per agent pod: tokens, cost, tools, and every call Leash refused.', seg),
    h('div', { class: 'wrap page' },
      warnings(),
      rows.length === 0
        ? h('div', { class: 'empty' }, h('strong', {}, 'No runs here.'), 'The gateway records a run for each agent pod that calls it.')
        : h('div', { class: 'split' },
          h('div', { class: 'main-col table-box' },
            h('table', { class: 't' },
              h('thead', {}, h('tr', {}, ['Agent pod', 'Tokens', 'Cost', 'Tools', 'Refused', 'Active'].map((c) => h('th', { scope: 'col' }, c)))),
              h('tbody', {}, rows.map((x) => h('tr', { class: cur && key(x) === key(cur) ? 'selected' : '' },
                h('th', { scope: 'row' }, h('a', { class: 'name', href: `#/runs/${enc(x.namespace)}/${enc(x.name)}`, on: { click: () => { state.run = key(x); } } },
                  h('span', { class: 'mono', style: { fontSize: '12.5px' } }, x.pod), h('small', {}, `${x.policy} · ${x.namespace}`))),
                h('td', { class: 'num-cell' }, human(x.tokens.total)),
                h('td', { class: 'num-cell' }, usd(x.costMicros)),
                h('td', {}, x.toolCalls),
                h('td', { class: x.denied ? 'refused' : '' }, x.denied),
                h('td', {}, x.phase === 'Completed' ? `ended ${ago(x.endedAt)}` : ago(x.lastActivity))))))),
          cur ? runDetail(cur) : null)),
  ];
}

function runDetail(x) {
  const maxTokens = Math.max(1, ...(x.models || []).map((m) => (m.inputTokens || 0) + (m.outputTokens || 0)));
  const traceURL = state.me && state.me.traceURL && x.traceID ? state.me.traceURL.replace('{traceID}', enc(x.traceID)) : null;
  return h('aside', { class: 'side-col card', 'aria-labelledby': 'rd', style: { gap: '20px' } },
    h('div', { class: 'section', style: { gap: '8px' } },
      h('div', { class: 'chips' },
        x.phase === 'Completed' ? tag('Completed', 'muted') : tag('Running', 'ok'),
        h('span', { class: 'muted', style: { fontSize: '13px' } }, x.startedAt ? `since ${clock(x.startedAt)}` : '', x.serviceAccount ? ` · SA ${x.serviceAccount}` : '')),
      h('h2', { id: 'rd', class: 'mono', style: { margin: 0, fontSize: '15px', overflowWrap: 'anywhere' } }, x.pod),
      h('a', { href: `#/policies/${enc(x.namespace)}/${enc(x.policy)}`, style: { fontSize: '14px' } }, `Policy ${x.policy} →`)),
    h('div', { class: 'tiles', style: { gridTemplateColumns: 'repeat(3, minmax(0, 1fr))', gap: '10px' } },
      mini('Model calls', x.modelCalls), mini('Redacted', x.redactions), mini('Approved', `${x.approvals.approved || 0}/${x.approvals.requested || 0}`)),
    (x.models || []).length ? h('div', { class: 'section', style: { gap: '10px' } },
      h('h3', {}, 'Models'),
      x.models.map((m) => {
        const total = (m.inputTokens || 0) + (m.outputTokens || 0);
        return h('div', { class: 'section', style: { gap: '6px' } },
          h('div', { class: 'meter-row' }, h('span', {}, `${m.name} · ${m.calls || 0} calls`), h('span', {}, human(total))),
          meter(total, maxTokens));
      })) : null,
    (x.tools || []).length ? h('div', { class: 'section', style: { gap: '10px' } },
      h('h3', {}, 'Tool calls'),
      h('div', { class: 'rules' }, x.tools.map((t) => h('div', { class: t.denied ? 'no' : 'ok' },
        h('span', {}, `${t.server}/${t.name}`),
        h('b', {}, t.denied ? `${t.denied} denied${t.calls ? `, ${t.calls} ok` : ''}` : `${t.calls || 0} ok`))))) : null,
    x.lastDenial ? h('div', { class: 'log' },
      h('span', { class: 'c-muted' }, clock(x.lastDenial.time)), ' ', h('span', { class: 'c-red' }, 'DENY'), ' ', x.lastDenial.target || x.lastDenial.kind,
      x.lastDenial.reason ? [h('br'), h('span', { class: 'c-muted' }, 'reason: '), x.lastDenial.reason] : null) : null,
    h('div', { class: 'actions' },
      traceURL ? h('a', { class: 'btn btn-ghost', href: traceURL, target: '_blank', rel: 'noopener noreferrer' }, 'Open trace') : null,
      x.traceID && !traceURL ? h('span', { class: 'muted mono', style: { fontSize: '12px' } }, `trace ${x.traceID}`) : null));
}

function mini(label, value) {
  return h('div', { class: 'tile', style: { padding: '14px', borderRadius: '14px', background: 'var(--wash)', border: '0' } },
    h('span', { class: 'num' }, label), h('span', { class: 'tile-value', style: { fontSize: '26px' } }, value));
}

// ---------- policies ----------

function policiesPage() {
  return [
    hero(scopeLabel(), 'Policies.', 'What each set of agents may reach, call and spend, and the kill switch that stops them.'),
    h('div', { class: 'wrap page' }, warnings(), policiesSection()),
  ];
}

function policyPage(ns, name) {
  const s = state.snap;
  const p = s.policies.find((x) => x.namespace === ns && x.name === name);
  if (!p) {
    return [hero('Policies', 'Not found.', `There's no AgentPolicy ${name} in ${ns}, or you can't read it.`),
      h('div', { class: 'wrap page' }, h('a', { href: '#/policies' }, '← All policies'))];
  }
  const ids = s.identities.filter((i) => i.namespace === ns && i.policy === name);
  const canWrite = state.me && state.me.writeActions;
  const conds = [...(p.conditions || []), ...ids.flatMap((i) => (i.conditions || []).map((c) => ({ ...c, identity: i.name })))];

  return [
    hero(h('span', {}, h('a', { href: '#/policies' }, 'Policies'), ` / ${ns}`),
      h('span', {}, name, ' ', phaseTag(p)),
      [`${p.agents} agent${p.agents === 1 ? '' : 's'}`, p.backend, ids.length ? `AgentIdentity ${ids.map((i) => i.name).join(', ')}` : null].filter(Boolean).join(' · ')),
    h('div', { class: 'wrap page', style: { gap: '24px' } },
      readOnlyNote(), warnings(),
      h('section', { class: 'card card-dark kill', 'aria-labelledby': 'ks' },
        h('div', {},
          h('span', { class: 'num' }, 'Kill switch'),
          h('h2', { id: 'ks' }, p.frozen
            ? (p.frozenAt ? `Frozen since ${clock(p.frozenAt)}.` : 'Frozen.')
            : `One switch stops ${p.agents === 1 ? 'this agent' : `all ${p.agents} agents`}.`),
          h('p', {}, p.frozen
            ? (p.phase === 'Frozen' ? 'Egress is cut, DNS included, and the gateway refuses every call.' : 'Waiting for the operator to cut egress…')
            : 'Freezing cuts all egress, DNS included, makes the gateway refuse every call, and disables linked Vault entities so issued tokens stop working.')),
        p.frozen
          ? h('button', { type: 'button', class: 'btn btn-primary', disabled: !canWrite || state.busy, on: { click: () => setFrozen(p, false) } }, 'Unfreeze')
          : h('button', { type: 'button', class: 'btn btn-freeze', disabled: !canWrite || state.busy, on: { click: () => openFreeze(p, ids) } }, 'Freeze agents')),
      conds.length ? h('section', { class: 'section', 'aria-labelledby': 'cond' },
        h('h2', { id: 'cond', class: 'h2' }, 'Conditions'),
        h('div', { class: 'grid-cards', style: { gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 280px), 1fr))', gap: '16px' } },
          conds.map(conditionCard))) : null,
      h('div', { class: 'grid-cards' },
        h('section', { class: 'card' },
          h('span', { class: 'num' }, 'Egress'),
          h('h3', {}, 'Allowlist'),
          h('div', { class: 'rules' },
            (p.egress || []).map((e) => h('div', { class: 'ok' }, h('span', {}, e), h('b', {}, 'allow'))),
            p.modelsAllowed || p.mcpAllowed ? h('div', { class: 'ok' }, h('span', {}, 'the Leash gateway'), h('b', {}, 'allow')) : null,
            h('div', { class: 'no' }, h('span', {}, 'everything else'), h('b', {}, 'denied')))),
        h('section', { class: 'card' },
          h('span', { class: 'num' }, 'Models'),
          h('h3', {}, 'Budgets'),
          p.modelsAllowed ? [
            h('p', {}, 'Allowed: ', (p.models || []).map((m, i) => [i ? ', ' : '', h('code', { class: 'inline-code' }, m)])),
            h('div', {}, h('div', { class: 'meter-row' }, h('span', {}, 'Tokens today'), h('span', {}, p.tokenBudget ? `${human(p.tokensToday)} / ${human(p.tokenBudget)}` : human(p.tokensToday))),
              p.tokenBudget ? h('div', { style: { marginTop: '8px' } }, meter(p.tokensToday, p.tokenBudget, true)) : null),
            h('div', {}, h('div', { class: 'meter-row' }, h('span', {}, 'Cost today'), h('span', {}, p.costBudgetMicros ? `${usd(p.costTodayMicros)} / ${usd(p.costBudgetMicros)}` : usd(p.costTodayMicros))),
              p.costBudgetMicros ? h('div', { style: { marginTop: '8px' } }, meter(p.costTodayMicros, p.costBudgetMicros, true)) : null),
            (p.rateLimits || []).length ? h('p', {}, `Limits: ${p.rateLimits.join(', ')}`) : null,
          ] : h('p', {}, 'Not set: the gateway refuses model calls from these agents.')),
        h('section', { class: 'card' },
          h('span', { class: 'num' }, 'MCP'),
          h('h3', {}, 'Tool rules'),
          p.mcpAllowed ? [
            h('div', { class: 'rules' }, (p.mcp || []).flatMap(mcpRules)),
            h('p', {}, `Approval timeout ${p.approvalTimeout} · redaction ${p.redaction}`),
          ] : h('p', {}, 'Not set: the gateway refuses MCP calls from these agents.')),
        ids.map(identityCard)),
    ),
  ];
}

function mcpRules(sv) {
  const out = [];
  for (const t of sv.denyTools || []) out.push(h('div', { class: 'no' }, h('span', {}, `${sv.name}/${t}`), h('b', {}, 'deny')));
  for (const t of sv.requireApproval || []) out.push(h('div', { class: 'ask' }, h('span', {}, `${sv.name}/${t}`), h('b', {}, 'ask a person')));
  for (const r of sv.toolRules || []) out.push(h('div', { class: 'ask' }, h('span', {}, `${sv.name}: rule ${r}`), h('b', {}, 'checks arguments')));
  const allow = (sv.allowTools || []).length ? sv.allowTools : ['*'];
  for (const t of allow) out.push(h('div', { class: 'ok' }, h('span', {}, `${sv.name}/${t}`), h('b', {}, 'allow')));
  return out;
}

function conditionCard(c) {
  const bad = { UnguardedPods: c.status === 'True', PodsWithoutIdentity: c.status === 'True', EgressWidened: c.status === 'True', Degraded: c.status === 'True', Ready: c.status !== 'True', PolicyLinked: c.status !== 'True' }[c.type];
  const kind = !bad ? 'ok' : c.type === 'UnguardedPods' || c.type === 'Ready' ? 'bad' : 'warn';
  return h('div', { class: 'card', style: { padding: '20px', borderRadius: '20px', gap: '8px' } },
    h('span', {}, tag(c.identity ? `${c.type} (identity)` : c.type, kind)),
    h('p', {}, c.message || (bad ? c.reason : 'OK')));
}

function identityCard(i) {
  return h('section', { class: 'card' },
    h('span', { class: 'num' }, 'Identity'),
    h('h3', {}, `Vault access · ${i.name}`),
    h('div', { class: 'log', style: { background: 'var(--wash)', color: 'var(--slate-7)' } },
      `SA ${i.serviceAccount}`, i.authMethod ? ` · ${i.authMethod} auth · ${i.ttl} tokens` : ' · no Vault access',
      (i.secretPaths || []).map((sp) => [h('br'), `read ${sp}`])),
    (i.revokeOnFreeze || []).length ? h('p', {}, `On freeze: revoke leases under ${i.revokeOnFreeze.join(', ')}`) : null);
}

// ---------- freeze ----------

function openFreeze(p, ids) {
  const dlg = document.getElementById('freeze-dialog');
  const revoke = ids.flatMap((i) => i.revokeOnFreeze || []);
  const vault = ids.some((i) => i.authMethod);
  const input = h('input', { id: 'fz-confirm', class: 'field mono', autocomplete: 'off', spellcheck: 'false' });
  const submit = h('button', { type: 'submit', class: 'btn btn-freeze', disabled: true, value: 'freeze' }, 'Freeze now');
  input.addEventListener('input', () => { submit.disabled = input.value.trim() !== p.name; });
  dlg.replaceChildren(h('form', { method: 'dialog', on: { submit: (e) => {
    e.preventDefault();
    if (input.value.trim() !== p.name) return;
    dlg.close();
    setFrozen(p, true);
  } } },
  h('span', { class: 'num', style: { color: 'var(--orange-ink)' } }, 'Kill switch'),
  h('h2', { id: 'fz-title' }, `Freeze ${p.name}?`),
  h('div', { class: 'rules freeze-list' },
    h('div', {}, h('span', {}, 'egress → '), h('b', {}, 'denied, DNS included')),
    h('div', {}, h('span', {}, 'gateway → '), h('b', {}, 'refuses every call')),
    vault ? h('div', {}, h('span', {}, 'vault entity → '), h('b', {}, 'disabled')) : null,
    revoke.map((r) => h('div', {}, h('span', {}, `${r} → `), h('b', {}, 'revoked'))),
    p.scaleToZero ? h('div', {}, h('span', {}, 'workloads → '), h('b', {}, 'scaled to zero')) : null),
  h('p', {}, 'You can unfreeze later.', revoke.length ? ' Revoked credentials don’t come back; agents get new ones when they log in again.' : ''),
  h('label', { for: 'fz-confirm', style: { fontSize: '15px', fontWeight: '600' } }, 'Type ', h('code', {}, p.name), ' to confirm'),
  input,
  h('div', { class: 'actions', style: { justifyContent: 'flex-end' } },
    h('button', { type: 'button', class: 'btn btn-ghost', on: { click: () => dlg.close() } }, 'Cancel'),
    submit)));
  dlg.showModal();
  input.focus();
}

async function setFrozen(p, frozen) {
  state.busy = true;
  render();
  try {
    await api(`/api/policies/${enc(p.namespace)}/${enc(p.name)}/freeze`, { method: 'POST', body: { frozen } });
    toast(frozen ? `Freezing ${p.name}. The operator is cutting its egress now.` : `Unfreezing ${p.name}.`);
  } catch (e) {
    toast(e.message, true);
  } finally {
    state.busy = false;
    await refresh();
  }
}

// ---------- render ----------

function render() {
  renderHeader();
  const main = document.getElementById('main');
  const focused = document.activeElement && document.activeElement.id && main.contains(document.activeElement) ? document.activeElement : null;
  const focusId = focused && focused.id;
  const caret = focused && 'selectionStart' in focused ? focused.selectionStart : null;

  let nodes;
  const r = route();
  if (state.error && !state.snap) nodes = errorPage();
  else if (!state.snap) nodes = loadingPage();
  else if (r.page === 'approvals') nodes = approvalsPage();
  else if (r.page === 'runs') nodes = runsPage();
  else if (r.page === 'policies' && r.ns && r.name) nodes = policyPage(r.ns, r.name);
  else if (r.page === 'policies') nodes = policiesPage();
  else nodes = overviewPage();
  if (state.error && state.snap) {
    nodes.splice(1, 0, h('div', { class: 'wrap', style: { paddingTop: '24px' } },
      h('div', { class: 'note note-bad', role: 'alert' }, `Couldn't refresh: ${state.error.message}`)));
  }
  main.replaceChildren(...nodes.flat());

  if (focusId) {
    const el = document.getElementById(focusId);
    if (el) {
      el.focus();
      if (caret !== null && el.setSelectionRange) try { el.setSelectionRange(caret, caret); } catch { /* not a text field */ }
    }
  }
}

// Countdowns tick every second between polls.
function tick() {
  for (const el of document.querySelectorAll('[data-expires]')) {
    if (el.dataset.expires) el.textContent = expiresText(el.dataset.expires, el.dataset.prefix || 'in ');
  }
}

async function start() {
  document.getElementById('ns-select').addEventListener('change', (e) => setNamespace(e.target.value));
  document.getElementById('ns-input').addEventListener('change', (e) => setNamespace(e.target.value));
  window.addEventListener('hashchange', () => { render(); document.getElementById('main').focus({ preventScroll: true }); window.scrollTo(0, 0); });
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
  render();
  try {
    state.me = await api('/api/me');
  } catch (e) {
    state.error = { status: e.status || 0, message: e.message };
    render();
    return;
  }
  try {
    const ns = await api('/api/namespaces');
    state.namespaces = ns.namespaces || [];
    state.canListNamespaces = ns.canList;
  } catch { state.canListNamespaces = false; }
  renderNamespacePicker();
  await refresh();
  schedule();
  setInterval(tick, 1000);
}

start();
