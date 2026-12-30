{
const api = () => window.go.main.App;
const rt = () => window.runtime;
const $ = (s, root = document) => root.querySelector(s);
const $$ = (s, root = document) => [...root.querySelectorAll(s)];
const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({'&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'}[c]));
const mk = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; };
const svg = (id, s = 16) => `<svg width="${s}" height="${s}" aria-hidden="true"><use href="#${id}"/></svg>`;
const button = (cls, html, title, fn) => { const b = mk('button', cls); b.type = 'button'; b.innerHTML = html; if (title) b.title = title; if (fn) b.onclick = fn; return b; };
const cap = s => s ? s[0].toUpperCase() + s.slice(1) : '';
const store = {
  get(k, d) { try { const v = localStorage.getItem('cairn.' + k); return v == null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem('cairn.' + k, JSON.stringify(v)); } catch {} },
};

// In the macOS app the window is translucent and the sidebar shows the
// system vibrancy. In a browser (dev mode) the page paints everything.
const UA = navigator.userAgent;
if (/Mac/.test(navigator.platform) && !/Chrome|Safari|Firefox/.test(UA)) document.documentElement.classList.add('vibrant');

const appEl = $('#app'), main = $('#main'), convo = $('#convo'), scroller = $('#scroll'), hero = $('#hero');
const live = $('#live'), qEl = $('#queue');
const input = $('#input'), sendBtn = $('#send'), pop = $('#pop'), menuEl = $('#menu'), suggest = $('#suggest');

let S = null;            // state from Go (null: no project open)
let models = [];
let recent = [];
let sid = '';
let running = false;
let turn = null;         // {el, reply, working, start, tick, model, tool, todo}
let queue = [];          // messages typed while cairn is working
let lastPrompt = store.get('lastPrompt', '');
let scope = 'here';
let files = null;
let popState = null;
let stick = true;
let version = '';
let configDir = '';
const toolEls = new Map();

// ---------- theme ----------
const mq = matchMedia('(prefers-color-scheme: dark)');
const theme = () => document.documentElement.classList.toggle('dark', mq.matches);
theme();
mq.addEventListener('change', theme);

// ---------- formatting ----------
const money = n => !n ? '$0' : n < 0.01 ? '$' + n.toFixed(4) : n < 10 ? '$' + n.toFixed(3) : '$' + n.toFixed(2);
const tok = n => n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1000 ? (n / 1000).toFixed(1) + 'k' : String(n || 0);
const dur = ms => ms < 1000 ? ms + 'ms' : ms < 60000 ? (ms / 1000).toFixed(1) + 's' : Math.floor(ms / 60000) + 'm ' + Math.round(ms % 60000 / 1000) + 's';
const shortModel = id => id && id.includes('/') ? id.slice(id.indexOf('/') + 1) : (id || '');
const saved = () => S && S.baseline > S.cost && S.cost > 0 ? Math.round((1 - S.cost / S.baseline) * 100) : 0;

function toast(msg) {
  const t = mk('div', 'toast', String(msg).replace(/^Error: /, ''));
  $('#toasts').append(t);
  setTimeout(() => { t.classList.add('out'); setTimeout(() => t.remove(), 220); }, 3800);
}
const fail = err => toast(err && err.message ? err.message : err);

function copyText(text, btn) {
  const done = () => {
    if (!btn) return;
    const old = btn.innerHTML;
    btn.classList.add('done');
    btn.innerHTML = btn.innerHTML.replace(/#i-copy/, '#i-check').replace(/>Copy</, '>Copied<');
    setTimeout(() => { btn.classList.remove('done'); btn.innerHTML = old; }, 1300);
  };
  Promise.resolve(rt().ClipboardSetText(text)).then(done, () => navigator.clipboard.writeText(text).then(done, fail));
}

// ---------- scrolling ----------
const jump = $('#jump');
let lastTop = 0;
scroller.addEventListener('scroll', () => {
  // Only scrolling up lets go of the bottom. A shrinking viewport (the
  // composer growing) also widens the gap, but that is not the user leaving.
  const gap = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight;
  if (gap < 80) stick = true;
  else if (scroller.scrollTop < lastTop) stick = false;
  lastTop = scroller.scrollTop;
  main.classList.toggle('scrolled', scroller.scrollTop > 4);
  jump.hidden = stick || !convo.children.length;
});
const follow = () => { if (stick) scroller.scrollTop = scroller.scrollHeight; };
const toBottom = () => { stick = true; scroller.scrollTop = scroller.scrollHeight; jump.hidden = true; };
// Keep the end of the conversation flush against the composer as either one changes size.
new ResizeObserver(follow).observe($('#dock'));
new ResizeObserver(follow).observe(convo);
jump.onclick = () => { scroller.scrollTo({top: scroller.scrollHeight, behavior: 'smooth'}); };

// ---------- conversation ----------
function newTurn(text, images, cp) {
  const el = mk('section', 'turn');
  const ub = mk('div', 'ublock');
  const user = mk('div', 'user', text);
  if (images) {
    const im = mk('div', 'imgs');
    im.innerHTML = svg('i-clip', 12) + `${images} image${images > 1 ? 's' : ''}`;
    user.append(im);
  }
  const acts = mk('div', 'uacts');
  acts.append(button('icon', svg('i-copy', 14), 'Copy', e => copyText(text, e.currentTarget)));
  ub.append(user, acts);
  const reply = mk('div', 'reply');
  el.append(ub, reply);
  convo.append(el);
  turn = {el, acts, reply, working: null};
  if (cp != null) setRewind(turn, cp);
  updateEmpty();
  return turn;
}

function setRewind(t, cp) {
  t.acts.append(button('icon', svg('i-rewind', 14), 'Rewind to here and edit', () => openRewind(cp)));
}

function ensureTurn() { return turn || newTurn('', 0, null); }

// place adds a node to the current reply, above the working indicator.
function place(node) {
  const t = ensureTurn();
  if (t.working && t.working.parentNode === t.reply) t.reply.insertBefore(node, t.working);
  else t.reply.append(node);
  follow();
  return node;
}
function lastNode() {
  const t = ensureTurn();
  let n = t.reply.lastElementChild;
  if (n && n === t.working) n = n.previousElementSibling;
  return n;
}

function addRoute(e) {
  const tier = e.tier || '';
  const r = mk('div', 'route');
  const b = mk('span', 'badge t-' + tier);
  b.innerHTML = `<span class="dot"></span>`;
  b.append(document.createTextNode(cap(tier) || 'Model'));
  r.append(b, mk('span', 'model', shortModel(e.model)));
  if (e.reason) { r.append(mk('span', null, '·'), mk('span', 'why', e.reason)); r.title = e.reason; }
  place(r);
  if (turn) { turn.model = shortModel(e.model); setWorking('Working'); }
}

function decorateCode(root) {
  for (const box of root.querySelectorAll('.code')) {
    if (box.querySelector('.codehead')) continue;
    const head = mk('div', 'codehead');
    head.append(mk('span', null, box.dataset.lang || 'text'));
    const pre = box.querySelector('pre');
    head.append(button('copybtn', svg('i-copy', 13) + '<span>Copy</span>', 'Copy code', e => copyText(pre.innerText.replace(/\n$/, ''), e.currentTarget)));
    box.prepend(head);
  }
}

function addProse(html, id) {
  let p = id ? convo.querySelector(`.prose[data-id="${CSS.escape(id)}"]`) : null;
  if (!p) {
    p = mk('div', 'prose');
    if (id) p.dataset.id = id;
    place(p);
  }
  p.innerHTML = html;
  decorateCode(p);
  follow();
}

function addThink(id, text) {
  let d = convo.querySelector(`.think[data-id="${CSS.escape(id)}"]`);
  if (!d) {
    d = mk('details', 'think live');
    d.dataset.id = id;
    d.dataset.start = Date.now();
    d.innerHTML = `<summary>${svg('i-right', 12)}<span>Thinking</span></summary><div class="tbody"></div>`;
    place(d);
    setWorking('Thinking', '');
  }
  const body = $('.tbody', d);
  body.textContent += text;
  if (d.open) body.scrollTop = body.scrollHeight;
}

function settleThinking() {
  for (const d of $$('.think.live', convo)) {
    d.classList.remove('live');
    const s = Math.max(1, Math.round((Date.now() - +d.dataset.start) / 1000));
    $('summary span', d).textContent = `Thought for ${s}s`;
  }
  setWorking('Working');
}

// Tool labels look like Read(path) or Bash(go test ./...).
const TOOLS = {
  Read: ['Read', 'i-file'], Write: ['Write', 'i-pen'], Edit: ['Edit', 'i-pen'], Bash: ['Run', 'i-term'],
  Glob: ['Find', 'i-search'], Grep: ['Search', 'i-search'], List: ['List', 'i-folder'], Fetch: ['Fetch', 'i-globe'],
  Todos: ['Update tasks', 'i-list'], Task: ['Agent', 'i-sparkle'], Agent: ['Agent', 'i-sparkle'],
};
function parseLabel(label) {
  const m = /^([A-Za-z_]+)\(([\s\S]*)\)$/.exec(label || '');
  const name = m ? m[1] : (label || 'Tool');
  const [verb, icon] = TOOLS[name] || [name.replace(/_/g, ' '), 'i-bolt'];
  return {verb, icon, arg: m ? m[2] : ''};
}

function stepsBox() {
  const n = lastNode();
  if (n && n.classList.contains('steps')) return n;
  return place(mk('div', 'steps'));
}

function addTool(id, label, done, icon) {
  const p = parseLabel(label);
  const st = mk('div', 'step' + (done ? '' : ' run'));
  const head = mk('button', 'shead');
  head.type = 'button';
  head.innerHTML = `<span class="sic">${svg(icon || p.icon, 13)}</span><span class="sverb"></span><span class="sarg"></span><span class="ssum"></span><span class="sst">${done ? svg('i-check', 13) : '<span class="spin"></span>'}</span>${svg('i-right', 12).replace('<svg', '<svg class="chev2"')}`;
  $('.sverb', head).textContent = p.verb;
  $('.sarg', head).textContent = p.arg;
  $('.sarg', head).title = p.arg;
  head.onclick = () => { if (st.classList.contains('has-out')) st.classList.toggle('open'); };
  st.append(head, mk('div', 'ssubs'));
  if (id) toolEls.set(id, st);
  stepsBox().append(st);
  follow();
  return st;
}

function setOutput(st, e) {
  if (e.display) $('.ssum', st).textContent = e.display;
  if (e.out && e.out.trim() && e.out.trim() !== (e.display || '').trim()) {
    let o = $('.sout', st);
    if (!o) { o = mk('pre', 'sout'); st.append(o); }
    o.textContent = e.out;
    st.classList.add('has-out');
  }
  if (e.err) { st.classList.add('err'); $('.sst', st).innerHTML = svg('i-x', 12); }
}

function finishTool(e) {
  settleThinking();
  const st = toolEls.get(e.id) || addTool(e.id, e.label, true);
  st.classList.remove('run');
  $('.sst', st).innerHTML = svg('i-check', 13);
  $('.ssubs', st).replaceChildren();
  setOutput(st, e.diff ? {...e, out: ''} : e);
  if (e.diff) st.append(renderDiff(e.diff, 16));
  follow();
}

function addSub(parent, text) {
  const t = toolEls.get(parent);
  if (!t) return;
  const subs = $('.ssubs', t);
  subs.append(mk('div', null, text));
  while (subs.children.length > 3) subs.firstChild.remove();
  follow();
}

function renderDiff(text, max) {
  const box = mk('div', 'diff');
  const pre = mk('pre');
  const lines = text.replace(/\n$/, '').split('\n');
  const draw = n => {
    pre.replaceChildren(...lines.slice(0, n).map(l => {
      const cls = l.startsWith('+') && !l.startsWith('+++') ? 'a' : l.startsWith('-') && !l.startsWith('---') ? 'd' : l.startsWith('@@') ? 'h' : '';
      return mk('span', cls, l || ' ');
    }));
  };
  draw(max);
  box.append(pre);
  if (lines.length > max) {
    const more = button('more', `Show all ${lines.length} lines`);
    more.onclick = () => { draw(lines.length); more.remove(); };
    box.append(more);
  }
  return box;
}

function addNote(text, ok) {
  const n = mk('div', 'note' + (ok ? ' okn' : ''));
  n.innerHTML = svg(ok ? 'i-check' : 'i-bolt', 13);
  if (ok && text.startsWith('Stopped')) n.innerHTML = svg('i-stop', 11);
  n.append(mk('span', null, text));
  place(n);
}

const VERBING = {Read: 'Reading', Write: 'Writing', Edit: 'Editing', Bash: 'Running', Glob: 'Finding', Grep: 'Searching', List: 'Listing', Fetch: 'Fetching', Todos: 'Planning', Task: 'Delegating', Agent: 'Delegating'};

// The working strip sits above the composer so it is always visible, like
// the status line in the terminal: what cairn is doing, for how long, on
// which model.
function startWorking() {
  const t = ensureTurn();
  t.working = live;
  t.start = Date.now();
  t.tool = '';
  live.hidden = false;
  setWorking('Working');
  clearInterval(t.tick);
  t.tick = setInterval(updateLiveTime, 1000);
  updateLiveTime();
  $('#composer').classList.add('busy');
}
function updateLiveTime() {
  if (!turn || !turn.start) return;
  const s = Math.floor((Date.now() - turn.start) / 1000);
  $('.wt', live).textContent = `${s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's'} · esc to interrupt`;
}
function setWorking(label, detail) {
  if (!turn || !turn.working) return;
  if (detail === undefined) detail = turn.tool || turn.todo || '';
  const bits = [detail, turn.model].filter(Boolean);
  $('.wl', live).textContent = label;
  $('.wd', live).textContent = bits.join(' · ');
}
function stopWorking() {
  if (turn) { clearInterval(turn.tick); turn.working = null; turn.start = 0; }
  live.hidden = true;
  $('#composer').classList.remove('busy');
}

// ---------- plan ----------
// The agent's task list shows up in the conversation as one card that
// updates in place, with a progress bar.
function renderTodoCard(todos) {
  const t = ensureTurn();
  let c = t.todoCard;
  if (!c || !c.isConnected) {
    c = mk('div', 'plan');
    c.innerHTML = `<div class="phead"><span class="ptitle">${svg('i-list', 14)}Plan</span><span class="pcount"></span></div><div class="pbar"><i></i></div><ol class="pitems"></ol>`;
    t.todoCard = c;
    place(c);
  }
  const ol = $('.pitems', c);
  todos.forEach((td, i) => {
    let li = ol.children[i];
    if (!li) { li = mk('li'); li.innerHTML = '<span class="box"></span><span class="tx"></span>'; ol.append(li); }
    const was = li.dataset.s;
    li.dataset.s = td.status;
    li.className = td.status + (was && was !== 'completed' && td.status === 'completed' ? ' just' : '');
    $('.box', li).innerHTML = td.status === 'completed' ? svg('i-check', 11) : '';
    $('.tx', li).textContent = td.content;
  });
  while (ol.children.length > todos.length) ol.lastChild.remove();
  const done = todos.filter(x => x.status === 'completed').length;
  $('.pcount', c).textContent = `${done} of ${todos.length}`;
  $('.pbar i', c).style.width = (todos.length ? done / todos.length * 100 : 0) + '%';
  const cur = todos.find(x => x.status === 'in_progress');
  t.todo = cur ? `${done + 1}/${todos.length} ${cur.content}` : '';
  setWorking($('.wl', live).textContent);
}

// In plan mode the final answer is a proposal: wrap it in a card with the
// ways to act on it, like the Claude Code app.
function planify() {
  if (!S || S.mode !== 'plan' || !turn) return;
  const prose = $$('.prose', turn.reply).pop();
  if (!prose || prose.closest('.planbox') || prose.innerText.length < 160) return;
  const box = mk('div', 'planbox');
  const head = mk('div', 'phead');
  head.innerHTML = `<span class="ptitle">${svg('i-eye', 14)}Proposed plan</span><span class="pcount">Nothing has been changed</span>`;
  const acts = mk('div', 'pacts');
  const go = async (mode, msg) => {
    acts.replaceChildren(mk('span', 'pdone', mode === 'auto-edit' ? 'Approved. Building with edits allowed' : 'Approved. Building, asking before each edit'));
    await api().SetMode(mode).catch(fail);
    S.mode = mode;
    updatePickers();
    input.value = msg;
    submit();
  };
  const msg = 'The plan is approved. Implement it now.';
  acts.append(
    button('yes', 'Approve and build', 'Switch to auto-edit and implement the plan', () => go('auto-edit', msg)),
    button('', 'Approve, ask before edits', 'Implement the plan but confirm each change', () => go('ask', msg)),
    button('', 'Keep planning', 'Stay in plan mode', () => { acts.remove(); input.placeholder = 'Tell cairn what to change in the plan'; input.focus(); }),
  );
  prose.replaceWith(box);
  box.append(head, prose, acts);
  follow();
}

// ---------- permissions ----------
function cmdBox(text) {
  const c = mk('div', 'cmdbox', text);
  c.append(button('copybtn', svg('i-copy', 13), 'Copy', e => copyText(text, e.currentTarget)));
  return c;
}

function addPerm(e) {
  settleThinking();
  const card = mk('div', 'perm');
  card.dataset.id = e.id;
  const detail = e.detail || e.label;
  const kind = {edit: ['i-pen', `Edit ${detail}?`], exec: ['i-term', 'Run this command?'], network: ['i-globe', 'Fetch this URL?'], mcp: ['i-plug', `Use ${e.prefix || 'this tool'}?`]}[e.kind] || ['i-shield', `Allow ${e.label}?`];
  const always = {
    edit: 'Allow all edits',
    exec: e.prefix ? `Always allow ${e.prefix}` : 'Always allow',
    network: 'Allow all fetches',
    mcp: `Always allow ${e.prefix || 'this tool'}`,
  }[e.kind] || 'Always allow';
  const ph = mk('div', 'ph');
  ph.innerHTML = `<span class="sic">${svg(kind[0], 14)}</span>`;
  const h = mk('h4', null, kind[1]);
  if (e.agent) h.append(mk('small', null, 'from ' + e.agent));
  ph.append(h);
  card.append(ph);
  const body = mk('div', 'pb');
  if (e.kind === 'edit' && e.preview) body.append(renderDiff(e.preview, 24));
  else if (e.kind !== 'edit') body.append(cmdBox(e.kind === 'mcp' ? e.label : detail));
  card.append(body);
  const acts = mk('div', 'acts');
  const btn = (label, key, cls, fn) => {
    const b = button(cls, `${esc(label)} <kbd>${key}</kbd>`, null, fn);
    acts.append(b);
    return b;
  };
  const fb = mk('input', 'fb');
  fb.placeholder = 'Or tell cairn what to do instead…';
  const answer = (decision, feedback) => {
    api().ReplyPerm(e.id, decision, feedback || '');
    const no = decision === 'deny';
    card.className = 'perm answered' + (no ? ' no' : '');
    card.innerHTML = svg(no ? 'i-x' : 'i-check', 14);
    card.append(mk('span', null, `${no ? 'Denied' : decision === 'always' ? always : 'Allowed'} · ${e.label}${feedback ? ' · “' + feedback + '”' : ''}`));
    if (!no && turn && turn.working) turn.working.hidden = false;
    if (document.activeElement === document.body) input.focus();
  };
  const yes = btn('Allow', '1', 'yes', () => answer('allow'));
  btn(always, '2', '', () => answer('always'));
  btn('Deny', '3', '', () => answer('deny', fb.value.trim()));
  fb.addEventListener('keydown', ev => {
    if (ev.key === 'Enter' && fb.value.trim()) { ev.preventDefault(); answer('deny', fb.value.trim()); }
  });
  acts.append(fb);
  card.append(acts);
  place(card);
  if (turn && turn.working) turn.working.hidden = true;
  toBottom();
  if (document.activeElement === input && input.value.trim()) return;
  yes.focus({preventScroll: true});
}

const openPerm = () => convo.querySelector('.perm:not(.answered)');

// ---------- live turn events ----------
function onTurn(e) {
  if (!e || e.sid !== sid) return;
  switch (e.k) {
    case 'route': addRoute(e); break;
    case 'think': addThink(e.id, e.text); break;
    case 'text': settleThinking(); addProse(e.html, e.id); break;
    case 'tool': {
      settleThinking();
      addTool(e.id, e.label, false);
      const m = /^([A-Za-z_]+)\(([\s\S]*)\)$/.exec(e.label || '');
      if (turn) { turn.tool = m ? m[2].split('\n')[0].slice(0, 80) : (e.label || ''); setWorking(VERBING[m ? m[1] : ''] || 'Working'); }
      break;
    }
    case 'tool_end': finishTool(e); if (turn) { turn.tool = ''; setWorking('Working'); } break;
    case 'todos': renderTodoCard(e.todos || []); break;
    case 'sub': addSub(e.parent, e.text); break;
    case 'ext': { const st = addTool('', e.label, true, 'i-plug'); setOutput(st, {out: e.text}); break; }
    case 'perm': addPerm(e); break;
    case 'notice': addNote((e.agent ? e.agent + ': ' : '') + e.text); break;
    case 'hook': addNote(e.fail ? `Hook failed: ${e.label}\n${e.fail}` : `Hook ${e.label}`, !e.fail); break;
    case 'end': endTurn(e); break;
  }
}

function endTurn(e) {
  settleThinking();
  stopWorking();
  for (const st of $$('.step.run', convo)) { st.classList.remove('run'); st.classList.add('err'); $('.sst', st).innerHTML = svg('i-x', 12); }
  for (const p of $$('.perm:not(.answered)', convo)) { p.className = 'perm answered no'; p.innerHTML = svg('i-x', 14) + '<span>No longer needed</span>'; }
  if (e.err) {
    const b = mk('div', 'errbox');
    b.append(mk('b', null, 'Something went wrong'), document.createTextNode(e.err));
    place(b);
  } else if (e.canceled) {
    addNote('Stopped. Tell cairn what to do instead.', true);
  } else {
    planify();
  }
  if (e.ms != null && (e.in || e.out)) {
    const f = mk('div', 'foot');
    const reply = turn && turn.reply;
    f.append(button('icon', svg('i-copy', 14), 'Copy answer', ev => copyText($$('.prose', reply || convo).map(p => p.innerText).join('\n\n'), ev.currentTarget)));
    f.append(mk('span', 'meta', [dur(e.ms), tok(e.in) + ' in', tok(e.out) + ' out', money(e.cost)].join('  ·  ')));
    place(f);
  }
  setRunning(false);
  loadSessions();
  drainQueue(e);
}

// Messages typed while cairn was busy go out one by one when it finishes.
// If the turn was stopped or failed, they go back into the box instead.
function drainQueue(e) {
  if (!queue.length) return;
  if (e.canceled || e.err) {
    input.value = [...queue, input.value.trim()].filter(Boolean).join('\n\n');
    queue = [];
    renderQueue();
    autosize();
    updateSend();
    return;
  }
  const next = queue.shift();
  renderQueue();
  const draft = input.value;
  input.value = next;
  submit();
  input.value = draft;
  autosize();
  updateSend();
}
function renderQueue() {
  qEl.replaceChildren(...queue.map((q, i) => {
    const c = mk('div', 'qitem');
    c.append(mk('span', 'qlabel', 'queued'), mk('span', 'qtext', q));
    c.append(button('qx', svg('i-x', 12), 'Remove', () => { queue.splice(i, 1); renderQueue(); }));
    return c;
  }));
}

function setRunning(on) {
  running = on;
  updateSend();
  const lv = $('#sessions .sess.on .live');
  if (lv) lv.hidden = !on;
}
// While cairn works, typing turns the button into "queue"; with nothing
// typed it is "stop".
function updateSend() {
  const has = !!input.value.trim();
  const stop = running && !has;
  sendBtn.classList.toggle('stop', stop);
  const icon = stop ? 'i-stop' : 'i-up';
  if (sendBtn.dataset.icon !== icon) { sendBtn.innerHTML = svg(icon, 17); sendBtn.dataset.icon = icon; }
  sendBtn.title = stop ? 'Stop  esc' : running ? 'Queue for when cairn is done  ↵' : 'Send  ↵';
  sendBtn.disabled = !running && !has && !(S && (S.images || []).length);
  input.placeholder = running ? 'Type your next message. It sends when cairn finishes' : 'Ask cairn to build, fix or explain something';
}

// ---------- history ----------
function renderHistory(items) {
  convo.replaceChildren();
  toolEls.clear();
  turn = null;
  for (const it of items) {
    if (it.t === 'user') newTurn(it.text, it.images, it.cp);
    else if (it.t === 'route') addRoute(it);
    else if (it.t === 'text') addProse(it.html);
    else if (it.t === 'tool') setOutput(addTool('', it.label, true), it);
  }
  turn = null;
  updateEmpty();
  requestAnimationFrame(toBottom);
}

// ---------- state ----------
function applyInit(d) {
  if (d.recent) recent = d.recent;
  if (d.models) models = d.models;
  if (d.version) version = d.version;
  if (d.configDir) configDir = d.configDir;
  files = null;
  if (!d.state) { S = null; sid = ''; scope = 'all'; noProject(); loadSessions(); return; }
  if (main.classList.contains('no-project')) { scope = 'here'; togglePanel(store.get('panel', false), true); }
  main.classList.remove('no-project');
  setState(d.state);
  renderHistory(d.history || []);
  renderChips(d.state.images || []);
  setRunning(!!d.state.running);
  loadSessions();
}

function setState(s) {
  if (!s) return;
  S = s;
  sid = s.sid;
  $('.pname').textContent = s.name;
  $('.pbranch').textContent = s.branch || '';
  $('#project').title = s.show;
  $('#title').textContent = s.title || 'New chat';
  $('#crumb').textContent = s.name + (s.branch ? '  ·  ' + s.branch : '');
  $('#rewindbtn').disabled = !s.canRewind;
  $('#rewindbtn').hidden = false;
  $('#paneltoggle').hidden = false;
  updatePickers();
  updateSpend();
  renderPanel();
  updateSend();
  if (!convo.children.length) renderHero();
}

function updateSpend() {
  const chip = $('#spend');
  if (!S || !(S.cost > 0)) { chip.hidden = true; return; }
  chip.hidden = false;
  chip.innerHTML = esc(money(S.cost)) + (saved() ? ` <i>${saved()}% saved</i>` : '');
}

// ---------- pickers ----------
const MODES = [
  ['ask', 'Ask first', 'Ask before edits and commands', 'i-shield'],
  ['auto-edit', 'Auto-edit', 'Edit files freely, ask before commands', 'i-pen'],
  ['plan', 'Plan only', 'Read and plan, no edits or commands', 'i-eye'],
  ['yolo', 'Allow all', 'Never ask. Use with care', 'i-bolt'],
];
function updatePickers() {
  if (!S) return;
  const m = MODES.find(x => x[0] === S.mode) || MODES[0];
  $('#modebtn').innerHTML = svg(m[3], 14).replace('<svg', S.mode === 'yolo' ? '<svg class="warn"' : '<svg') + `<span>${esc(m[1])}</span>` + svg('i-chev', 12);
  const pin = S.pin || 'auto';
  const r = (S.routing || []).find(x => x.tier === pin);
  const label = pin === 'auto' ? 'Auto' : r ? cap(pin) : shortModel(pin);
  const dot = pin === 'auto' ? svg('i-sparkle', 14) : `<span class="dot t-${esc(r ? pin : (models.find(m2 => m2.id === pin) || {}).tier || '')}"></span>`;
  $('#modelbtn').innerHTML = dot + `<span>${esc(label)}</span>` + svg('i-chev', 12);
  $('#modelbtn').title = pin === 'auto' ? 'Auto routing: each message goes to the cheapest model that can do it' : 'Always use ' + (r ? r.model : pin);
}

function openMenu(anchor, items, onPick, place = 'up') {
  if (!menuEl.hidden && menuEl._anchor === anchor) { closeMenus(); return; }
  closeMenus();
  menuEl.replaceChildren();
  for (const it of items) {
    if (it.head) { menuEl.append(mk('div', 'mh', it.head)); continue; }
    if (it.sep) { menuEl.append(mk('hr')); continue; }
    const b = mk('button', 'mi' + (it.cur ? ' cur' : ''));
    b.type = 'button';
    b.innerHTML = `<span class="ic">${it.icon || ''}</span><span class="tx"><b></b>${it.desc ? '<small></small>' : ''}</span><span class="ck">${svg('i-check', 14)}</span>`;
    $('b', b).textContent = it.label;
    if (it.desc) $('small', b).textContent = it.desc;
    b.onclick = () => { closeMenus(); onPick(it.value); };
    menuEl.append(b);
  }
  menuEl.hidden = false;
  menuEl._anchor = anchor;
  anchor.setAttribute('aria-expanded', 'true');
  const a = anchor.getBoundingClientRect();
  const m = menuEl.getBoundingClientRect();
  menuEl.style.left = Math.max(8, Math.min(a.left, innerWidth - m.width - 8)) + 'px';
  menuEl.style.top = (place === 'up' ? Math.max(8, a.top - m.height - 6) : a.bottom + 6) + 'px';
  const cur = menuEl.querySelector('.cur');
  if (cur) cur.scrollIntoView({block: 'nearest'});
}
function closeMenus() {
  if (menuEl._anchor) menuEl._anchor.setAttribute('aria-expanded', 'false');
  menuEl.hidden = true;
  menuEl._anchor = null;
  if (!projMenu.hidden) { projMenu.hidden = true; projBtn.setAttribute('aria-expanded', 'false'); }
}
document.addEventListener('mousedown', e => {
  if (!e.target.closest('#menu, .projwrap, .pick')) closeMenus();
});

$('#modebtn').onclick = e => openMenu(e.currentTarget, MODES.map(([value, label, desc, icon]) => ({value, label, desc, icon: svg(icon, 15), cur: S && S.mode === value})), setMode);
$('#modelbtn').onclick = e => {
  const pin = (S && S.pin) || 'auto';
  const items = [{value: 'auto', label: 'Auto', desc: 'Routes each message to the cheapest model that can do it', icon: svg('i-sparkle', 15), cur: pin === 'auto'}];
  for (const r of (S && S.routing) || []) if (r.model) items.push({value: r.tier, label: `${cap(r.tier)}`, desc: shortModel(r.model), icon: `<span class="dot t-${esc(r.tier)}"></span>`, cur: pin === r.tier});
  if (models.length) {
    items.push({sep: true}, {head: 'Always use'});
    for (const m of models) items.push({value: m.id, label: shortModel(m.id), desc: m.id.split('/')[0] + (m.local ? ' · local' : ''), icon: `<span class="dot t-${esc(m.tier)}"></span>`, cur: pin === m.id});
  }
  if (S && S.premiumOK) {
    items.push({sep: true}, {value: '__premium', label: S.premium ? 'Usage-billed models: on' : 'Use usage-billed models', desc: S.premium ? 'Fable handles the hardest tasks. Click to turn off' : 'Let hard tasks use Fable, billed to your cloud credits', icon: `<span class="dot t-max"></span>`, cur: !!S.premium});
  }
  items.push({sep: true}, {head: 'Writer (composes the final reply)'});
  const wr = (S && S.writer) || 'off';
  items.push({value: '__w:off', label: 'Same model', desc: 'The working model writes its own replies', icon: svg('i-sparkle', 15), cur: wr === 'off'});
  for (const r of (S && S.routing) || []) if (r.model && (r.tier !== 'max' || (S && S.premium))) items.push({value: '__w:' + r.tier, label: `${cap(r.tier)} writes`, desc: shortModel(r.model), icon: `<span class="dot t-${esc(r.tier)}"></span>`, cur: wr === r.tier});
  openMenu(e.currentTarget, items, v => v === '__premium' ? setPremium(!S.premium) : v.startsWith('__w:') ? setWriter(v.slice(4)) : setModel(v));
};
function setWriter(w) {
  if (!S) return;
  S.writer = w;
  api().SetWriter(w).then(() => toast(w === 'off' ? 'The working model writes its own replies.' : `Final replies will be written by the ${w} tier. You can switch the working model any time, even mid-task.`)).catch(fail);
}
function setPremium(on) {
  if (!S) return;
  S.premium = on;
  api().SetPremium(on).then(() => toast(on ? 'Hard tasks can now use Fable. It bills your cloud credits.' : 'Usage-billed models are off.')).catch(fail);
}
function setMode(v) { if (!S) return; S.mode = v; updatePickers(); api().SetMode(v).catch(fail); }
function setModel(v) { if (!S) return; S.pin = v; updatePickers(); api().SetModel(v).catch(fail); }

// ---------- hero ----------
function updateEmpty() {
  const empty = !convo.children.length;
  main.classList.toggle('is-empty', empty);
  hero.hidden = !empty;
  suggest.hidden = !empty || !S;
  if (empty) renderHero();
  jump.hidden = true;
}

const IDEAS = [
  ['i-eye', 'Explain this codebase', 'How it fits together', 'Give me a tour of this codebase: what it does, how it is laid out and where to start reading.'],
  ['i-bug', 'Find and fix a bug', 'Describe what goes wrong', 'There is a bug: '],
  ['i-flask', 'Write tests', 'For the code that needs them most', 'Find the most important code here that has no tests and write tests for it.'],
  ['i-branch', 'Review my changes', 'Uncommitted work in this repo', 'Review my uncommitted changes (git diff) for bugs and anything I missed.'],
];

function renderHero() {
  if (!S) return;
  const any = (S.routing || []).some(r => r.model);
  hero.className = '';
  hero.innerHTML = `<svg class="mark"><use href="#logo"/></svg><h2></h2><p hidden></p><div class="ctx"></div>`;
  $('h2', hero).textContent = greeting();
  const ctx = $('.ctx', hero);
  const chip = (icon, text) => { const s = mk('span'); s.innerHTML = svg(icon, 12); s.append(text); ctx.append(s); };
  chip('i-folder', S.name);
  if (S.branch) chip('i-branch', S.branch);
  suggest.replaceChildren();
  if (!any) {
    const p = $('p', hero);
    p.hidden = false;
    p.textContent = 'No models found. Add an API key such as ANTHROPIC_API_KEY to your shell profile, start Ollama, or install the claude, codex or gemini CLI. Then reopen the project.';
    const b = button('btn btn-line', svg('i-gear', 15) + 'Settings', null, openSettings);
    b.style.marginTop = '18px';
    hero.append(b);
    suggest.hidden = true;
    return;
  }
  for (const [icon, title, sub, prompt] of IDEAS) {
    const b = button('', `<span class="si">${svg(icon, 15)}</span><span><b>${esc(title)}</b><small>${esc(sub)}</small></span>`, null, () => {
      input.value = prompt;
      autosize();
      updateSend();
      input.focus();
      input.setSelectionRange(prompt.length, prompt.length);
    });
    suggest.append(b);
  }
  const routes = mk('div', 'routes');
  for (const r of S.routing) {
    if (!r.model) continue;
    const s = mk('span');
    s.innerHTML = `<span class="dot t-${esc(r.tier)}"></span>`;
    s.append(shortModel(r.model));
    s.title = cap(r.tier);
    routes.append(s);
  }
  suggest.append(routes);
}

function greeting() {
  const h = new Date().getHours();
  return h < 5 ? 'Up late? Let’s build something.' : h < 12 ? 'Good morning. What are we building?' : h < 18 ? 'Good afternoon. What are we building?' : 'Good evening. What are we building?';
}

function noProject() {
  main.classList.add('no-project', 'is-empty');
  convo.replaceChildren();
  hero.hidden = false;
  suggest.hidden = true;
  togglePanel(false, true);
  $('.pname').textContent = 'Open a project';
  $('.pbranch').textContent = '';
  $('#title').textContent = '';
  $('#crumb').textContent = '';
  $('#spend').hidden = true;
  $('#rewindbtn').hidden = true;
  $('#paneltoggle').hidden = true;
  $('#panelbody').replaceChildren();
  hero.className = 'welcome';
  hero.innerHTML = `<svg class="mark"><use href="#logo"/></svg><h2>Welcome to cairn</h2>
    <p>Open a project folder to start. cairn reads the code, makes edits and runs commands there, asking you first, and sends each message to the cheapest model that can handle it.</p>
    <div class="acts"><button class="btn btn-primary" type="button" id="heroopen">${svg('i-folder', 15)}Open folder… <kbd>⌘O</kbd></button></div>
    <div class="drophint">or drop a folder onto this window</div>
    <div class="recent" hidden><h4>Recent projects</h4><div class="list"></div></div>`;
  $('#heroopen').onclick = chooseProject;
  const list = $('.recent .list', hero);
  $('.recent', hero).hidden = !recent.length;
  for (const r of recent) {
    const b = button('', `<span class="pico">${svg('i-folder', 15)}</span><span class="tx"><b></b><small></small></span>${svg('i-right', 14).replace('<svg', '<svg class="go"')}`, null, () => setProject(r.path));
    $('b', b).textContent = r.name;
    $('small', b).textContent = r.show;
    list.append(b);
  }
}

// ---------- inspector ----------
function renderPanel() {
  const p = $('#panelbody');
  if (!S) { p.replaceChildren(); return; }
  const card = (title, action) => {
    const s = mk('section', 'card');
    const h = mk('h3', null, title);
    if (action) h.append(action);
    s.append(h);
    p.append(s);
    return s;
  };
  const kv = (k, v) => { const d = mk('div', 'kv'); d.append(mk('span', null, k), mk('b', null, v)); return d; };
  p.replaceChildren();

  const sp = card('This chat');
  sp.append(mk('div', 'bignum', money(S.cost)));
  const sub = mk('div', 'sub');
  if (saved()) sub.innerHTML = `<b>${saved()}% less</b> than ${esc(money(S.baseline))}, the cost if the strongest model did everything`;
  else sub.textContent = S.cost > 0 ? 'Spent in this chat' : 'Nothing spent yet';
  sp.append(sub);
  if (S.budget > 0) {
    const m = mk('div', 'meter');
    const i = mk('i');
    i.style.width = Math.min(100, S.cost / S.budget * 100) + '%';
    m.append(i);
    sp.append(m, mk('div', 'sub', `${money(S.cost)} of a ${money(S.budget)} budget`));
  }
  const kvs = mk('div', 'kvs');
  kvs.append(kv('Today, all chats', money(S.daily)), kv('Tokens', `${tok(S.tokensIn)} in · ${tok(S.tokensOut)} out`));
  for (const m of S.stats || []) kvs.append(kv(shortModel(m.model), `${money(m.cost)} · ${m.calls} call${m.calls === 1 ? '' : 's'}`));
  sp.append(kvs);

  const r = card('Routing');
  for (const row of S.routing || []) {
    const d = mk('div', 'rrow');
    d.innerHTML = `<span class="dot t-${esc(row.tier)}"></span><span class="tn t-${esc(row.tier)}">${esc(cap(row.tier))}</span>`;
    d.append(mk('span', 'm', row.model ? shortModel(row.model) : 'none'));
    if (S.pin === row.tier) d.append(mk('span', 'pin', 'pinned'));
    d.querySelector('.m').title = row.model || '';
    r.append(d);
  }

  if (S.todos && S.todos.length) {
    const done = S.todos.filter(t => t.status === 'completed').length;
    const t = card(`Tasks · ${done}/${S.todos.length}`);
    for (const td of S.todos) {
      const d = mk('div', 'todo ' + td.status);
      d.innerHTML = `<span class="box">${td.status === 'completed' ? svg('i-check', 10) : ''}</span>`;
      d.append(mk('span', null, td.content));
      t.append(d);
    }
  }

  if (S.changes && S.changes.length) {
    const u = S.undo > 0 ? button('', svg('i-undo', 12) + 'Undo last', 'Revert the last file change  ⌥⌘Z', doUndo) : null;
    const c = card('Changed files', u);
    for (const ch of S.changes) {
      const b = button('chg', svg('i-file', 13), 'Open ' + ch.path, () => api().OpenPath(ch.path).catch(fail));
      b.append(mk('span', null, '‎' + ch.path + '‎'), mk('i', 'p', '+' + ch.add), mk('i', 'n', '−' + ch.del));
      c.append(b);
    }
  }

  if (S.mcp && S.mcp.length) {
    const m = card('MCP servers');
    for (const n of S.mcp) { const d = mk('div', 'rrow'); d.innerHTML = `<span class="dot" style="color:var(--ok)"></span>`; d.append(mk('span', 'm', n)); m.append(d); }
  }
}

function togglePanel(force, quiet) {
  const on = force ?? appEl.classList.contains('no-panel');
  if (on && !S) return;
  appEl.classList.toggle('no-panel', !on);
  $('#paneltoggle').classList.toggle('on', on);
  if (!quiet) store.set('panel', on);
}
function toggleSide(force) {
  const on = force ?? appEl.classList.contains('no-side');
  appEl.classList.toggle('no-side', !on);
  store.set('side', on);
}

// ---------- sessions sidebar ----------
function dayGroup(ts) {
  const d = new Date(ts * 1000), now = new Date();
  const start = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime() / 1000;
  if (ts >= start) return 'Today';
  if (ts >= start - 86400) return 'Yesterday';
  if (ts >= start - 6 * 86400) return 'Previous 7 days';
  if (ts >= start - 29 * 86400) return 'Previous 30 days';
  return d.toLocaleDateString(undefined, {month: 'long', year: d.getFullYear() === now.getFullYear() ? undefined : 'numeric'});
}

let sessionCache = [];
async function loadSessions() {
  const nav = $('#sessions');
  const all = scope === 'all' || !S;
  $('#scopelabel').textContent = all ? 'All chats' : 'Chats';
  $('#scope').textContent = all ? 'This project' : 'All projects';
  $('#scope').hidden = !S;
  let list = [];
  try { list = (await api().Sessions(all)) || []; } catch {}
  sessionCache = list;
  nav.replaceChildren();
  if (!list.length) {
    nav.append(mk('div', 'empty-list', S ? 'No chats yet. Your conversations in this project will show up here.' : 'No chats yet.'));
    return;
  }
  let group = '';
  for (const it of list) {
    const g = dayGroup(it.updated || 0);
    if (g !== group) { nav.append(mk('div', 'group', g)); group = g; }
    const b = mk('button', 'sess' + (it.id === sid ? ' on' : ''));
    b.type = 'button';
    b.title = it.title;
    b.append(mk('b', null, it.title));
    if (all) b.append(mk('span', null, it.project));
    if (it.id === sid) { const l = mk('i', 'live'); l.hidden = !running; b.append(l); }
    b.onclick = () => { if (it.id !== sid) openSession(it.path); };
    nav.append(b);
  }
}

async function openSession(path) {
  try { applyInit(await api().OpenSession(path)); input.focus(); } catch (e) { fail(e); }
}

$('#scope').onclick = () => { scope = scope === 'all' ? 'here' : 'all'; loadSessions(); };

// ---------- projects ----------
async function chooseProject() {
  try { const d = await api().ChooseProject(); if (d) { applyInit(d); input.focus(); } } catch (e) { fail(e); }
}
async function setProject(path) {
  try { applyInit(await api().SetProject(path)); input.focus(); } catch (e) { fail(e); }
}

const projBtn = $('#project'), projMenu = $('#projmenu');
projBtn.onclick = () => {
  if (!projMenu.hidden) { closeMenus(); return; }
  closeMenus();
  projMenu.replaceChildren();
  if (recent.length) projMenu.append(mk('div', 'mh', 'Recent'));
  for (const r of recent) {
    const b = mk('button', 'mi' + (S && r.path === S.project ? ' cur' : ''));
    b.type = 'button';
    b.innerHTML = `<span class="ic">${svg('i-folder', 15)}</span><span class="tx"><b></b><small></small></span><span class="ck">${svg('i-check', 14)}</span>`;
    $('b', b).textContent = r.name;
    $('small', b).textContent = r.show;
    b.onclick = () => { closeMenus(); if (!S || r.path !== S.project) setProject(r.path); };
    projMenu.append(b);
  }
  if (recent.length) projMenu.append(mk('hr'));
  const o = mk('button', 'mi');
  o.type = 'button';
  o.innerHTML = `<span class="ic">${svg('i-plus', 15)}</span><span class="tx"><b>Open folder…</b></span><kbd>⌘O</kbd>`;
  o.onclick = () => { closeMenus(); chooseProject(); };
  projMenu.append(o);
  projMenu.hidden = false;
  projBtn.setAttribute('aria-expanded', 'true');
};

// ---------- composer ----------
function autosize() {
  input.style.height = 'auto';
  input.style.height = Math.min(input.scrollHeight, innerHeight * 0.4) + 'px';
}

async function submit() {
  if (!S) { chooseProject(); return; }
  const text = input.value.trim();
  if (running) {
    if (!text) { api().Stop(); return; }
    if (text.startsWith('/') && !text.startsWith('//')) {
      // Like the terminal: settings commands run right away, even mid-task.
      const name = text.split(/\s+/)[0];
      if (IDLE_ONLY.has(name)) { toast(`${name} runs once cairn is idle`); return; }
      input.value = '';
      autosize();
      hidePop();
      updateSend();
      await runCommand(text);
      return;
    }
    queue.push(text);
    input.value = '';
    autosize();
    hidePop();
    updateSend();
    renderQueue();
    return;
  }
  const images = (S.images || []).length;
  if (!text && !images) return;
  if (text.startsWith('/') && !text.startsWith('//')) {
    input.value = '';
    autosize();
    hidePop();
    updateSend();
    await runCommand(text);
    return;
  }
  hidePop();
  const t = newTurn(text, images, null);
  startWorking();
  input.value = '';
  autosize();
  setRunning(true);
  toBottom();
  try {
    const cp = await api().Send(text);
    setRewind(t, cp);
    lastPrompt = text;
    store.set('lastPrompt', text);
    S.images = [];
    renderChips([]);
    loadSessions();
  } catch (e) {
    stopWorking();
    t.el.remove();
    turn = null;
    updateEmpty();
    setRunning(false);
    input.value = text;
    autosize();
    updateSend();
    fail(e);
  }
}

$('#composer').addEventListener('submit', e => { e.preventDefault(); submit(); });
$('#composer').addEventListener('mousedown', e => { if (e.target === e.currentTarget) { e.preventDefault(); input.focus(); } });
input.addEventListener('input', () => { autosize(); updatePop(); updateSend(); });
input.addEventListener('keydown', e => {
  if (popState) {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      popState.sel = (popState.sel + (e.key === 'ArrowDown' ? 1 : -1) + popState.items.length) % popState.items.length;
      drawPop();
      return;
    }
    if (e.key === 'Tab' || (e.key === 'Enter' && !e.shiftKey && !e.isComposing)) { e.preventDefault(); acceptPop(e.key === 'Enter'); return; }
    if (e.key === 'Escape') { e.preventDefault(); hidePop(); return; }
  }
  if (e.key === 'Tab' && e.shiftKey && S) {
    e.preventDefault();
    const order = ['ask', 'auto-edit', 'plan'];
    setMode(order[(order.indexOf(S.mode) + 1) % order.length]);
    return;
  }
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); submit(); return; }
  if (e.key === 'Escape' && running) { e.preventDefault(); api().Stop(); return; }
  if (e.key === 'ArrowUp' && !input.value && lastPrompt) { e.preventDefault(); input.value = lastPrompt; autosize(); updateSend(); }
});
input.addEventListener('blur', () => setTimeout(hidePop, 150));

input.addEventListener('paste', e => {
  const items = [...(e.clipboardData ? e.clipboardData.items : [])].filter(i => i.kind === 'file' && i.type.startsWith('image/'));
  if (!items.length || !S) return;
  e.preventDefault();
  for (const it of items) {
    const f = it.getAsFile();
    const r = new FileReader();
    r.onload = () => api().PasteImage(f.type, String(r.result).split(',')[1] || '').then(renderChips, fail);
    r.readAsDataURL(f);
  }
});

$('#attach').onclick = () => { if (!S) return chooseProject(); api().PickImages().then(c => renderChips(c || []), fail); };

function renderChips(chips) {
  if (S) S.images = chips;
  const box = $('#chips');
  box.replaceChildren();
  chips.forEach((c, i) => {
    const d = mk('div', 'chip');
    d.title = c.name;
    const img = mk('img');
    img.src = c.url;
    img.alt = c.name;
    d.append(img, button('', svg('i-x', 10), 'Remove', () => api().RemoveImage(i).then(c2 => renderChips(c2 || []))));
    box.append(d);
  });
  updateSend();
}

// ---------- / commands and @ files ----------
const IDLE_ONLY = new Set(['/new', '/clear', '/undo', '/rewind', '/compact', '/open']);
const CMDS = [
  ['/new', 'Start a new chat'],
  ['/undo', 'Revert the last file change'],
  ['/rewind', 'Go back to an earlier message'],
  ['/compact', 'Summarize the chat to free up context'],
  ['/model', 'auto, fast, balanced, strong or provider/model', true],
  ['/mode', 'ask, auto-edit, plan or yolo', true],
  ['/writer', 'Pick the model that writes final replies: fast, balanced, strong or off', true],
  ['/premium', 'Let hard tasks use usage-billed models: on or off', true],
  ['/budget', 'Cap this chat’s spend, e.g. /budget 2', true],
  ['/cost', 'Show spend and routing'],
  ['/open', 'Open another project folder'],
  ['/settings', 'Providers, models and config'],
  ['/help', 'Keys and commands'],
];

function updatePop() {
  const v = input.value;
  const caret = input.selectionStart;
  if (/^\/\S*$/.test(v)) {
    const items = CMDS.filter(c => c[0].startsWith(v)).map(c => ({label: c[0], desc: c[1], arg: c[2], kind: 'cmd'}));
    return items.length ? showPop(items) : hidePop();
  }
  const m = /(^|\s)@([\w./~-]*)$/.exec(v.slice(0, caret));
  if (m && S) {
    const q = m[2].toLowerCase();
    const run = list => {
      const scored = [];
      for (const f of list) {
        const lf = f.toLowerCase();
        const base = lf.slice(lf.lastIndexOf('/') + 1);
        const s = !q ? 3 : base.startsWith(q) ? 0 : lf.startsWith(q) ? 1 : lf.includes(q) ? 2 : -1;
        if (s >= 0) scored.push([s, f]);
        if (scored.length > 400) break;
      }
      scored.sort((a, b) => a[0] - b[0] || a[1].length - b[1].length);
      const items = scored.slice(0, 8).map(([, f]) => ({label: '@' + f, kind: 'file', start: caret - m[2].length - 1, end: caret}));
      items.length ? showPop(items) : hidePop();
    };
    if (files) run(files);
    else api().Files().then(f => { files = f || []; run(files); });
    return;
  }
  hidePop();
}

function showPop(items) { popState = {items, sel: 0}; drawPop(); }
function drawPop() {
  pop.replaceChildren();
  popState.items.forEach((it, i) => {
    const b = mk('button', i === popState.sel ? 'sel' : '');
    b.type = 'button';
    b.innerHTML = `<span class="ic">${svg(it.kind === 'cmd' ? 'i-cmd' : it.label.endsWith('/') ? 'i-folder' : 'i-file', 14)}</span>`;
    b.append(mk('b', null, it.label));
    if (it.desc) b.append(mk('span', null, it.desc));
    b.onmousedown = e => { e.preventDefault(); popState.sel = i; acceptPop(true); };
    pop.append(b);
  });
  pop.hidden = false;
  const sel = pop.children[popState.sel];
  if (sel) sel.scrollIntoView({block: 'nearest'});
}
function hidePop() { popState = null; pop.hidden = true; }
function acceptPop(enter) {
  const it = popState.items[popState.sel];
  hidePop();
  if (it.kind === 'cmd') {
    if (it.arg || !enter) { input.value = it.label + ' '; autosize(); updateSend(); input.focus(); return; }
    input.value = it.label;
    submit();
    return;
  }
  const v = input.value;
  input.value = v.slice(0, it.start) + it.label + ' ' + v.slice(it.end);
  const pos = it.start + it.label.length + 1;
  input.setSelectionRange(pos, pos);
  autosize();
  updateSend();
}

async function runCommand(text) {
  const [name, ...rest] = text.split(/\s+/);
  const arg = rest.join(' ').trim();
  switch (name) {
    case '/new': case '/clear': return newChat();
    case '/undo': return doUndo();
    case '/rewind': return openRewind();
    case '/compact': return compact();
    case '/model':
      if (!arg) return $('#modelbtn').click();
      return setModel(arg);
    case '/mode':
      if (!arg) return $('#modebtn').click();
      if (!MODES.some(m => m[0] === arg)) return toast('Use /mode ask, auto-edit, plan or yolo');
      return setMode(arg);
    case '/writer': {
      if (!arg) return $('#modelbtn').click();
      return setWriter(arg === 'none' ? 'off' : arg);
    }
    case '/premium': {
      if (!S || !S.premiumOK) return toast('No usage-billed model is available. It needs an Anthropic key or `ant auth login` with cloud credits.');
      if (arg !== 'on' && arg !== 'off') return toast(`Usage-billed models are ${S.premium ? 'on' : 'off'}. Use /premium on or /premium off.`);
      return setPremium(arg === 'on');
    }
    case '/budget': {
      const n = parseFloat(arg.replace('$', ''));
      if (isNaN(n)) return toast('Use /budget 2 for a $2 cap, or /budget 0 to remove it');
      await api().SetBudget(n);
      togglePanel(true);
      return toast(n ? `Budget set to ${money(n)} for this chat` : 'Budget removed');
    }
    case '/cost': return togglePanel(true);
    case '/open': return chooseProject();
    case '/settings': return openSettings();
    case '/help': return openHelp();
  }
  toast(`Unknown command ${name}. Type / to see them all.`);
}

function compact() {
  if (!S) return;
  toast('Compacting with the fast model…');
  return api().Compact().then(() => { toast('Compacted. Older messages are now a summary.'); return api().Init().then(applyInit); }, fail);
}

async function newChat() {
  if (!S) return chooseProject();
  try { applyInit(await api().NewChat()); input.focus(); } catch (e) { fail(e); }
}

async function doUndo() {
  try { const p = await api().Undo(); toast('Reverted ' + p); } catch (e) { fail(e); }
}

// ---------- modals ----------
const modal = $('#modal'), sheet = $('.sheet', modal);
function openModal(build, cls = '') {
  closeMenus();
  sheet.className = 'sheet ' + cls;
  sheet.replaceChildren();
  build(sheet);
  modal.hidden = false;
  const f = sheet.querySelector('input') || sheet.querySelector('button:not(.close)');
  if (f) f.focus({preventScroll: true});
}
function closeModal() { modal.hidden = true; if (S) input.focus(); }
modal.addEventListener('mousedown', e => { if (e.target === modal) closeModal(); });
function header(s, title, sub) {
  const h = mk('h2', null, title);
  h.append(button('icon sm close', svg('i-x', 15), 'Close', closeModal));
  s.append(h);
  if (sub) s.append(mk('p', null, sub));
}
const groupBox = rows => { const g = mk('div', 'group-box'); g.append(...rows); return g; };
const srow = (lab, val, labHTML) => {
  const r = mk('div', 'srow');
  const l = mk('span', 'lab');
  if (labHTML) l.innerHTML = labHTML;
  l.append(lab);
  r.append(l, mk('span', 'val', val));
  return r;
};

async function openRewind(only) {
  if (!S) return;
  let list = [];
  try { list = (await api().Checkpoints()) || []; } catch (e) { return fail(e); }
  if (only != null) list = list.filter(c => c.index === only);
  if (!list.length) return toast('Nothing to rewind yet.');
  openModal(s => {
    header(s, only != null ? 'Rewind to this message?' : 'Rewind', 'Drops the message and everything after it, then puts it back in the composer so you can change it.');
    s.append(mk('h3', null, 'Messages'));
    const rows = list.map(c => {
      const row = mk('div', 'cp');
      const t = mk('div');
      t.append(mk('b', null, c.prompt || '(empty)'), mk('span', null, c.when));
      row.append(t, button('', 'Chat only', 'Keep the files as they are', () => doRewind(c.index, false)));
      if (c.canFiles) row.append(button('', 'Chat and files', 'Also revert the file changes made since', () => doRewind(c.index, true)));
      return row;
    });
    s.append(groupBox(rows));
  });
}

async function doRewind(i, withFiles) {
  try {
    const d = await api().Rewind(i, withFiles);
    closeModal();
    applyInit(d);
    input.value = d.prompt || '';
    autosize();
    updateSend();
    input.focus();
    const n = (d.reverted || []).length;
    toast(n ? `Rewound and reverted ${n} file${n > 1 ? 's' : ''}` : 'Rewound');
  } catch (e) { fail(e); }
}

// ---------- updates ----------
let upd = null;       // info for the newest version, when there is one
let updUI = null;     // {bar, label, btn} while the update sheet is open
function showUpdatePill(info) {
  upd = info;
  const b = $('#updatebtn');
  b.hidden = false;
  $('span', b).textContent = 'Update to ' + info.version;
}
async function checkUpdate(manual) {
  try {
    const info = await api().CheckUpdate();
    if (info.available) { showUpdatePill(info); if (manual) openUpdate(info); }
    else { $('#updatebtn').hidden = true; if (manual) toast(`Cairn ${info.current} is up to date.`); }
    return info;
  } catch (e) { if (manual) fail(e); }
}
function openUpdate(info) {
  openModal(s => {
    header(s, 'Update available', `Cairn ${info.current} to ${info.version}${info.beta ? ' (beta)' : ''}${info.size ? ' · ' + (info.size / 1048576).toFixed(0) + ' MB' : ''}`);
    if (info.notes) s.append(mk('pre', 'unotes', info.notes.length > 2400 ? info.notes.slice(0, 2400) + '\n…' : info.notes));
    const bar = mk('div', 'uprog'); bar.append(mk('i'));
    bar.hidden = true;
    const label = mk('p', 'muted ustat');
    const acts = mk('div', 'acts');
    const install = button('btn btn-primary', 'Install and restart', null, async () => {
      install.disabled = true;
      bar.hidden = false;
      label.textContent = 'Downloading…';
      try { await api().InstallUpdate(); }
      catch (e) { install.disabled = false; bar.hidden = true; label.textContent = ''; fail(e); }
    });
    if (!info.canInstall) {
      install.disabled = true;
      label.textContent = 'This copy of Cairn can\'t update itself. Download the new version from the release page.';
    }
    acts.append(install, button('btn btn-line', 'Release notes', null, () => rt().BrowserOpenURL(info.page)), button('btn btn-line', 'Later', null, closeModal));
    s.append(bar, label, acts);
    updUI = {bar, label, install};
  });
}
function onUpdate(e) {
  if (!e) return;
  if (e.phase === 'available') showUpdatePill(e.info);
  else if (e.phase === 'download' && updUI) {
    const pct = e.total > 0 ? Math.min(100, e.done / e.total * 100) : 0;
    $('i', updUI.bar).style.width = pct + '%';
    updUI.label.textContent = `Downloading ${Math.round(pct)}%`;
  } else if (e.phase === 'restarting') {
    if (updUI) { $('i', updUI.bar).style.width = '100%'; updUI.label.textContent = `Installed ${e.version}. Restarting…`; }
    else toast('Updated. Restarting…');
  }
}
$('#updatebtn').onclick = () => upd && openUpdate(upd);

async function openSettings() {
  const init = await api().Init();
  const st = init.state;
  openModal(s => {
    header(s, 'Settings', `cairn ${init.version === 'dev' ? 'dev build' : init.version} · beta`);
    s.append(mk('h3', null, 'Providers'));
    const provs = (st && st.providers) || [];
    if (!provs.length) s.append(mk('p', 'muted', st ? 'None found. Set an API key such as ANTHROPIC_API_KEY or OPENAI_API_KEY in your shell profile, start Ollama or LM Studio, or install the claude, codex or gemini CLI. Then reopen the project.' : 'Open a project to detect providers.'));
    else s.append(groupBox(provs.map(p => srow(p.name, `${p.kind} · ${p.detail}`, '<span class="dot ok"></span>'))));
    if (st) {
      s.append(mk('h3', null, 'Routing'));
      s.append(groupBox(st.routing.map(r => srow(cap(r.tier), r.model || 'none', `<span class="dot t-${esc(r.tier)}"></span>`))));
    }
    s.append(mk('h3', null, 'Updates'));
    const autoBtn = button('btn btn-line', init.autoUpdate ? 'Automatic checks: on' : 'Automatic checks: off', null, () => {
      init.autoUpdate = !init.autoUpdate;
      autoBtn.textContent = init.autoUpdate ? 'Automatic checks: on' : 'Automatic checks: off';
      api().SetAutoUpdate(init.autoUpdate).catch(fail);
    });
    const upActs = mk('div', 'acts');
    upActs.append(button('btn btn-line', svg('i-rewind', 15) + 'Check for updates', null, () => { closeModal(); checkUpdate(true); }), autoBtn);
    s.append(groupBox([srow('Version', init.version === 'dev' ? 'dev build' : init.version)]), upActs);
    s.append(mk('h3', null, 'Config'));
    s.append(groupBox([srow('Config folder', init.configDir)]));
    const acts = mk('div', 'acts');
    acts.append(button('btn btn-line', svg('i-folder', 15) + 'Open config folder', null, () => api().OpenPath('config').catch(fail)),
      button('btn btn-line', svg('i-cmd', 15) + 'Keys and commands', null, openHelp));
    s.append(acts);
  });
}

function openHelp() {
  openModal(s => {
    header(s, 'Keys and commands');
    const keys = [['↵', 'Send'], ['⇧↵', 'New line'], ['esc', 'Stop cairn'], ['↑', 'Edit last message'],
      ['⌘K', 'Search and commands'], ['⌘N', 'New chat'], ['⌘O', 'Open project'], ['⌘,', 'Settings'], ['⌘\\', 'Sidebar'], ['⌘.', 'Inspector'],
      ['⌥⌘Z', 'Undo file change'], ['⇧⌘R', 'Rewind'], ['1 2 3', 'Answer a request'], ['@', 'Mention a file']];
    s.append(mk('h3', null, 'Keys'));
    const g = mk('div', 'keys');
    for (const [k, d] of keys) { const r = mk('div'); r.append(mk('span', null, d), mk('kbd', 'k', k)); g.append(r); }
    s.append(g);
    s.append(mk('h3', null, 'Commands'));
    const c = mk('div', 'cmdlist');
    for (const [cmd, d] of CMDS) { const r = mk('div'); r.append(mk('code', null, cmd), mk('span', null, d)); c.append(r); }
    s.append(c);
  });
}

// ---------- command palette ----------
async function openPalette() {
  let chats = sessionCache;
  try { chats = (await api().Sessions(true)) || []; } catch {}
  const actions = [
    ['New chat', 'i-compose', '⌘N', newChat, !!S],
    ['Open folder…', 'i-folder', '⌘O', chooseProject, true],
    ['Settings', 'i-gear', '⌘,', openSettings, true],
    ['Toggle sidebar', 'i-side', '⌘\\', () => toggleSide(), true],
    ['Toggle inspector', 'i-panel', '⌘.', () => togglePanel(), !!S],
    ['Rewind…', 'i-rewind', '⇧⌘R', () => openRewind(), !!(S && S.canRewind)],
    ['Undo last file change', 'i-undo', '⌥⌘Z', doUndo, !!(S && S.undo > 0)],
    ['Compact chat', 'i-list', '', compact, !!S],
    ['Keys and commands', 'i-cmd', '', openHelp, true],
  ].filter(a => a[4]);
  openModal(s => {
    const bar = mk('div', 'pin');
    bar.innerHTML = svg('i-search', 17);
    const q = mk('input');
    q.placeholder = 'Search chats, projects and commands';
    bar.append(q);
    const res = mk('div', 'res');
    s.append(bar, res);
    let items = [], sel = 0;
    const draw = () => {
      const v = q.value.trim().toLowerCase();
      const hit = t => !v || t.toLowerCase().includes(v);
      items = [];
      res.replaceChildren();
      const section = (title, list) => {
        if (!list.length) return;
        res.append(mk('div', 'mh', title));
        for (const it of list) {
          const b = mk('button', 'it');
          b.type = 'button';
          b.innerHTML = `<span class="ic">${svg(it.icon, 15)}</span>`;
          b.append(mk('b', null, it.label));
          if (it.hint) b.append(mk(it.kbd ? 'kbd' : 'small', it.kbd ? 'k' : null, it.hint));
          const idx = items.length;
          b.onmousemove = () => { if (sel !== idx) { sel = idx; mark(); } };
          b.onclick = () => run(idx);
          items.push({...it, el: b});
          res.append(b);
        }
      };
      section('Actions', actions.filter(a => hit(a[0])).map(a => ({label: a[0], icon: a[1], hint: a[2], kbd: !!a[2], go: a[3]})).slice(0, v ? 9 : 5));
      section('Chats', chats.filter(c => hit(c.title) || hit(c.project)).slice(0, v ? 12 : 6).map(c => ({label: c.title, icon: 'i-compose', hint: c.project + ' · ' + c.when, go: () => openSession(c.path)})));
      section('Projects', recent.filter(r => hit(r.name) || hit(r.show)).slice(0, 6).map(r => ({label: r.name, icon: 'i-folder', hint: r.show, go: () => setProject(r.path)})));
      if (!items.length) res.append(mk('div', 'none', 'Nothing matches.'));
      sel = 0;
      mark();
    };
    const mark = () => items.forEach((it, i) => { it.el.classList.toggle('sel', i === sel); if (i === sel) it.el.scrollIntoView({block: 'nearest'}); });
    const run = i => { const it = items[i]; if (!it) return; modal.hidden = true; it.go(); };
    q.addEventListener('input', draw);
    q.addEventListener('keydown', e => {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); if (items.length) { sel = (sel + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length; mark(); } }
      if (e.key === 'Enter') { e.preventDefault(); run(sel); }
    });
    draw();
  }, 'palette');
}
$('#search').onclick = openPalette;

// ---------- global keys, links, menu, drops ----------
document.addEventListener('keydown', e => {
  const mod = e.metaKey || e.ctrlKey;
  if (mod && !e.shiftKey && !e.altKey) {
    const k = e.key.toLowerCase();
    const act = {k: openPalette, n: newChat, o: chooseProject, ',': openSettings, '\\': () => toggleSide(), '.': () => togglePanel()}[k];
    if (act) { e.preventDefault(); if (k === 'k' && !modal.hidden && sheet.classList.contains('palette')) closeModal(); else act(); return; }
  }
  if (e.key === 'Escape') {
    if (!menuEl.hidden || !projMenu.hidden) { closeMenus(); return; }
    if (!modal.hidden) { closeModal(); return; }
    if (running && document.activeElement !== input) { api().Stop(); return; }
  }
  if (!modal.hidden) return;
  const p = openPerm();
  const typing = ['INPUT', 'TEXTAREA'].includes(document.activeElement && document.activeElement.tagName);
  if (p && !typing && ['1', '2', '3'].includes(e.key)) {
    e.preventDefault();
    p.querySelectorAll('.acts button')[+e.key - 1].click();
    return;
  }
  if (!typing && e.key.length === 1 && !mod && !e.altKey && S && !p) input.focus();
});

document.addEventListener('click', e => {
  const a = e.target.closest('a[href]');
  if (!a) return;
  e.preventDefault();
  const href = a.getAttribute('href');
  if (/^https?:\/\//i.test(href)) rt().BrowserOpenURL(href);
});

$('#newchat').onclick = newChat;
$('#newchat2').onclick = newChat;
$('#settings').onclick = openSettings;
$('#paneltoggle').onclick = () => togglePanel();
$('#panelclose').onclick = () => togglePanel(false);
$('#spend').onclick = () => togglePanel();
$('#sidetoggle').onclick = () => toggleSide(false);
$('#sidetoggle2').onclick = () => toggleSide(true);
$('#rewindbtn').onclick = () => openRewind();

function onMenu(action) {
  ({new: newChat, open: chooseProject, settings: openSettings, panel: () => togglePanel(), sidebar: () => toggleSide(), undo: doUndo, rewind: () => openRewind(), palette: openPalette, update: () => checkUpdate(true)}[action] || (() => {}))();
}

async function onDrop(x, y, paths) {
  if (!paths || !paths.length) return;
  if (!S) return setProject(paths[0]);
  try {
    const d = await api().DropPaths(paths);
    renderChips(d.images || []);
    if (d.mentions && d.mentions.length) {
      const sep = input.value && !/\s$/.test(input.value) ? ' ' : '';
      input.value += sep + d.mentions.join(' ') + ' ';
      autosize();
      updateSend();
    }
    input.focus();
  } catch (e) { fail(e); }
}

// ---------- boot ----------
const report = msg => { try { api().LogError(String(msg)); } catch {} };
addEventListener('error', e => report(`${e.message} at ${e.filename}:${e.lineno}:${e.colno}`));
addEventListener('unhandledrejection', e => report('unhandled: ' + (e.reason && e.reason.stack || e.reason)));

async function boot() {
  if (!window.go || !window.runtime) { setTimeout(boot, 30); return; }
  appEl.classList.add('resizing');
  toggleSide(store.get('side', true));
  rt().EventsOn('turn', onTurn);
  rt().EventsOn('state', setState);
  rt().EventsOn('toast', toast);
  rt().EventsOn('menu', onMenu);
  rt().EventsOn('update', onUpdate);
  rt().OnFileDrop(onDrop, false);
  const d = await api().Init();
  $('#chroma').textContent = d.chromaCSS || '';
  $('#version').textContent = d.version === 'dev' ? 'dev' : 'v' + d.version;
  main.classList.add('no-project');
  applyInit(d);
  requestAnimationFrame(() => requestAnimationFrame(() => appEl.classList.remove('resizing')));
  if (S) input.focus();
}
boot();
}
