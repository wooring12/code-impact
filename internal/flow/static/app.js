/* AI-Coder 흐름 화면. 서버 상태(api/overview, api/runs/{id})를 받아 그리기만 한다.
   메뉴(주소의 # 뒤)마다 화면 하나를 전체 크기로 보여 주고, 지금 열린 화면만 그린다. */
'use strict';
const $ = (id) => document.getElementById(id);
const VIEWS = [['work', '작업'], ['analysis', '영향도 분석'], ['arch', '아키텍처'], ['diff', '변경 내용'], ['screen', '화면'], ['checks', '검증 결과'],
  ['impact', '영향도 대조'], ['events', '활동 기록'], ['history', '실행 이력']];
const S = { ov: null, st: null, viewRun: null, view: 'work', diff: null, diffKey: '', events: [], evRun: null,
  scenario: null, model: null, selNode: null, cache: {}, confirmSel: null, runs: null,
  pv: { mode: 'after', path: '/', runId: undefined, shown: null } };
const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
const fmtSec = (s) => { s = Math.round(s || 0); const m = Math.floor(s / 60); return m ? `${m}분 ${String(s % 60).padStart(2, '0')}초` : `${s}초`; };
const fmtTime = (iso) => { if (!iso) return ''; const d = new Date(iso), p = (n) => String(n).padStart(2, '0'); return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`; };
const fmtDate = (iso) => iso ? new Date(iso).toLocaleString('ko-KR', { hour12: false, month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' }) : '';

async function api(path, opts = {}) {
  const r = await fetch(path, { headers: { 'Content-Type': 'application/json' }, ...opts,
    body: opts.body ? JSON.stringify(opts.body) : undefined });
  if (!r.ok) {
    let msg = `${r.status}`;
    try { msg = (await r.json()).detail || msg; } catch (_) { /* 본문 없음 */ }
    throw new Error(msg);
  }
  return r.json();
}
function toast(msg, err) {
  const t = $('toast'); t.textContent = msg; t.className = 'toast' + (err ? ' err' : '');
  clearTimeout(toast.h); toast.h = setTimeout(() => t.classList.add('hidden'), err ? 6000 : 2500);
}
async function act(fn, done) {
  try { await fn(); if (done) toast(done); } catch (e) { toast(e.message, true); }
  refresh();
}
function setHTML(el, key, html) { if (S.cache[key] !== html) { S.cache[key] = html; el.innerHTML = html; return true; } return false; }

/* ---------- 갱신 ---------- */
let refreshing = false, again = false;
async function refresh() {
  if (refreshing) { again = true; return; }
  refreshing = true;
  try {
    S.ov = await api('api/overview');
    const id = S.viewRun ?? S.ov.active_run ?? S.ov.last_run;
    S.st = id ? await api(`api/runs/${id}`) : null;
    render();
    if (S.view === 'diff') loadDiff();
    if (S.view === 'events' || S.view === 'analysis') loadEvents();
    if (S.view === 'history') loadHistory();
  } catch (e) { showNotice(`서버 연결 오류: ${e.message}`, true); }
  refreshing = false;
  if (again) { again = false; refresh(); }
}
function connectStream() {
  const es = new EventSource('api/stream');
  es.onmessage = () => refresh();
  es.onerror = () => { es.close(); setTimeout(connectStream, 3000); };
}
function showNotice(text, err, action) {
  const n = $('notice');
  if (!text) { n.classList.add('hidden'); S.cache.notice = null; return; }
  n.className = 'notice' + (err ? ' err' : '');
  if (setHTML(n, 'notice', `<span>${esc(text)}</span>${action ? `<button class="btn" id="noticeAct">${esc(action.label)}</button>` : ''}`) && action) $('noticeAct').onclick = action.fn;
}
function viewCurrentRun() { S.viewRun = null; S.mode = null; S.modeKey = null; S.diffKey = ''; S.confirmSel = null; refresh(); }

/* ---------- 메뉴 이동 ---------- */
function route() {
  const v = location.hash.replace(/^#\/?/, '');
  S.view = VIEWS.some(([k]) => k === v) ? v : 'work';
  document.querySelectorAll('.view').forEach((el) => el.classList.toggle('on', el.dataset.view === S.view));
  if (S.view === 'work') startTerminal();
  if (!S.ov) return;
  render();
  if (S.view === 'diff') loadDiff(true);
  if (S.view === 'events' || S.view === 'analysis') loadEvents();
  if (S.view === 'history') loadHistory();
}
window.addEventListener('hashchange', route);

/* ---------- 그리기: 상단·단계·메뉴는 항상, 본문은 열린 화면만 ---------- */
function render() {
  renderTop(); renderSteps(); renderNav();
  ({ work: renderWork, analysis: renderAnalysis, arch: renderArch, diff: renderDiff, screen: renderScreen, checks: renderChecks,
    impact: renderImpact, events: renderEvents, history: renderHistory })[S.view]();
}
function runFlags() {
  const ov = S.ov, st = S.st, run = st?.run;
  const active = !!run && run.status === '진행';
  return { ov, st, run, admin: ov.admin, active, phase: active ? run.phase : null, turnRunning: !!st?.turn_running && active };
}
function renderTop() {
  const { ov, run, admin, active, phase, turnRunning } = runFlags();
  $('me').textContent = ov.user ? `${ov.user}${admin ? ' · 관리자' : ' · 조회'}` : '조회 전용';
  $('runTitle').textContent = run ? `실행 #${run.id} · ${run.title} · ${run.status}${active ? ' · ' + run.phase : ''}` : '실행 없음';
  $('busy').textContent = ov.busy || ''; $('busy').classList.toggle('hidden', !ov.busy);
  // 에이전트 턴이 도는 중인데 세션 기록이 90초 넘게 조용하면(모델 응답 대기) 얼마나 됐는지 알린다
  const st = S.st, quiet = turnRunning && st.last_activity && st.server_now ? (new Date(st.server_now) - new Date(st.last_activity)) / 1000 : 0;
  $('idle').textContent = quiet >= 90 ? `모델 응답 대기 ${fmtSec(quiet)}` : ''; $('idle').classList.toggle('hidden', quiet < 90);
  const waiting = ['분석 중', '개발 대기', '확인 중'].includes(phase);
  $('btnVerify').disabled = !admin || !active || turnRunning || !ov.stack.configured || waiting;
  $('btnApprove').disabled = !admin || !active || turnRunning || waiting;
  $('btnReject').disabled = !admin || !active || turnRunning;
  $('btnAbort').disabled = !admin || !active;

  if (ov.error) showNotice(`추적 오류: ${ov.error}`, true);
  else if (!ov.codex_session) showNotice('Codex 세션 연결 불가 — ci-agent 컨테이너 상태 확인 필요', true);
  else if (!ov.active_run && ov.workspace_dirty.length) showNotice(`작업본 변경분 ${ov.workspace_dirty.length}건 — 새 실행 전 작업본 초기화 필요`);
  else if (run && !active && ov.active_run) showNotice(`지난 실행 #${run.id} 조회 중 — 진행 중 실행 #${ov.active_run}`, false, { label: '진행 중 실행 보기', fn: viewCurrentRun });
  else showNotice('');
}
function renderSteps() {
  const steps = S.st?.score.steps || (S.ov.steps || []).map((name, i) => ({ step: i + 1, name, state: '대기', seconds: 0, rounds: 0 }));
  setHTML($('steps'), 'steps', steps.map((s) => {
    const cls = s.state === '완료' ? 'done' : s.state === '진행' ? 'active' : 'wait';
    const meta = s.state === '대기' ? '' : `${fmtSec(s.seconds)}${s.rounds > 1 ? ` · ${s.rounds}회` : ''}`;
    return `<div class="step ${cls}" title="${esc(s.name)}${meta ? ' · ' + meta : ''}"><span class="step-no">${String(s.step).padStart(2, '0')}</span><span class="step-name">${esc(s.name)}</span><span class="step-meta">${meta}</span></div>`;
  }).join(''));
}
function renderNav() {
  const st = S.st, n = { analysis: st?.files.filter((f) => f.predicted).length, diff: st?.files.filter((f) => f.modified).length, checks: st?.checks.length, impact: st?.files.length };
  setHTML($('nav'), 'nav', VIEWS.map(([k, name]) =>
    `<a class="tab${S.view === k ? ' on' : ''}${k === 'history' ? ' right' : ''}" href="#${k}">${name}${n[k] ? `<span class="n">${n[k]}</span>` : ''}</a>`).join(''));
}

/* ---------- 작업: 요건 입력 + 터미널 ---------- */
function renderWork() {
  const { ov, run, admin, active, phase, turnRunning } = runFlags();
  $('termInfo').textContent = !ov.codex_session ? '세션 연결 끊김' : ((run && run.status !== '진행' && ov.active_run ? `실행 #${ov.active_run} 진행 화면 · ` : '') + (admin ? '입력 가능' : '보기 전용'));
  // 입력창 하나를 상태에 따라 요건·개발 추가 지시·추가 수정에 쓴다
  // 에이전트가 일하거나 실행 확인이 도는 동안은 요건만 보여 주고 입력을 막는다. 추가 수정은 확인이 끝난 뒤에 받는다.
  const working = ['분석 중', '개발 중', '추가 수정 중', '확인 대기', '확인 중'].includes(phase);
  // 다른 실행이 도는 동안 지난 실행을 보고 있으면 그 실행의 요건을 읽기 전용으로 보여 준다
  const past = !!run && !active && !!ov.active_run;
  const mode = past ? 'past' : !active ? 'start' : phase === '개발 대기' ? 'develop' : (working ? 'wait' : 'extra');
  const labels = { start: 'SR 요건', develop: '개발 추가 지시(선택)', extra: '추가 수정 요청', wait: 'SR 요건', past: `SR 요건 · 지난 실행 #${run?.id}` };
  const btn = { start: '실행 시작', develop: '개발 시작', extra: '추가 수정 전송', wait: phase === '확인 대기' ? '실행 확인 대기' : `${phase || ''}`, past: `실행 #${ov.active_run} 진행 중` };
  const ph = { start: '요건 입력 또는 요건 후보 선택', develop: '개발 지시에 덧붙일 내용(없으면 비움)', extra: '추가 수정 요청 내용', wait: '', past: '' };
  $('reqLabel').textContent = labels[mode];
  const ta = $('reqText');
  const modeKey = mode === 'wait' || mode === 'past' ? `${mode}:${run.id}` : mode;
  if (S.modeKey !== modeKey) {
    ta.value = mode === 'start' ? (S.scenario?.requirement || '') : (mode === 'wait' || mode === 'past' ? (run?.requirement || '') : '');
    S.mode = mode; S.modeKey = modeKey;
  }
  ta.placeholder = ph[mode];
  ta.disabled = !admin || mode === 'wait' || mode === 'past' || !!ov.busy;
  const dirty = ov.workspace_dirty.length;
  $('btnSend').textContent = btn[mode];
  $('btnSend').disabled = !admin || !!ov.busy || mode === 'wait' || mode === 'past' || (mode === 'start' && dirty > 0) || !ov.codex_session || (mode === 'extra' && turnRunning);
  $('btnInterrupt').disabled = !admin || !turnRunning;
  $('btnReset').disabled = !admin || !!ov.active_run || !!ov.busy || !dirty;
  $('wsInfo').textContent = ov.active_run ? '실행 진행 중' : (dirty ? `작업본 변경분 ${dirty}건` : '작업본 변경분 없음');

  setHTML($('chips'), 'chips', mode === 'start'
    ? ov.scenarios.map((s) => `<button class="chip${S.scenario?.id === s.id ? ' on' : ''}" data-sc="${esc(s.id)}" ${admin ? '' : 'disabled'}><span>${esc(s.title)}</span><small>${esc(s.scope)}</small></button>`).join('')
      || '<span class="pane-sub">요건 후보 없음</span>'
    : `<span class="pane-sub">${esc(run.title)}</span>`);
  // 모델: 새 실행을 시작할 때만 고른다. 진행 중에는 그 실행의 모델을 보여 준다.
  const models = ov.models || [];
  if (!S.model || !models.some((m) => m.id === S.model)) S.model = ov.default_model || models[0]?.id || null;
  setHTML($('models'), 'models', mode === 'start'
    ? (models.length > 1 ? `<span class="req-sub">모델</span><span class="seg">${models.map((m) =>
        `<button class="segbtn${S.model === m.id ? ' on' : ''}" data-model="${esc(m.id)}" title="${esc(m.note)}" ${admin ? '' : 'disabled'}>${esc(m.label)}</button>`).join('')}</span>` +
        `<span class="pane-sub">${esc(models.find((m) => m.id === S.model)?.note || '')}</span>` : '')
    : `<span class="req-sub">모델</span><span class="mono">${esc(run.manifest?.model || '-')}</span>`);
}
$('models').addEventListener('click', (e) => {
  const b = e.target.closest('[data-model]'); if (!b) return;
  S.model = b.dataset.model; renderWork();
});
$('chips').addEventListener('click', (e) => {
  const b = e.target.closest('[data-sc]'); if (!b) return;
  S.scenario = S.ov.scenarios.find((s) => s.id === b.dataset.sc);
  $('reqText').value = S.scenario.requirement; S.cache.chips = null; renderWork();
});
$('reqText').addEventListener('input', () => { if (S.mode === 'start' && S.scenario && $('reqText').value !== S.scenario.requirement) { S.scenario = null; S.cache.chips = null; renderWork(); } });
$('btnSend').onclick = () => {
  const text = $('reqText').value.trim(), run = S.st?.run;
  if (S.mode === 'start') {
    if (!text) return toast('요건 내용 없음', true);
    S.viewRun = null;
    act(async () => { await api('api/runs', { method: 'POST', body: { title: S.scenario?.title || '', requirement: text, scenario_id: S.scenario?.id || null, model: S.model } }); S.mode = null; S.modeKey = null; }, '실행 시작');
  } else if (S.mode === 'develop') {
    act(async () => { await api(`api/runs/${run.id}/develop`, { method: 'POST', body: { extra: text } }); $('reqText').value = ''; }, '개발 지시 전송');
  } else if (S.mode === 'extra') {
    if (!text) return toast('추가 수정 요청 내용 없음', true);
    act(async () => { await api(`api/runs/${run.id}/prompt`, { method: 'POST', body: { text } }); $('reqText').value = ''; }, '추가 수정 전송');
  }
};
$('btnVerify').onclick = () => act(() => api(`api/runs/${S.st.run.id}/verify`, { method: 'POST', body: {} }), '실행 확인 요청');
$('btnInterrupt').onclick = () => act(() => api(`api/runs/${S.st.run.id}/interrupt`, { method: 'POST', body: {} }), '응답 중단 요청');
$('btnApprove').onclick = () => closeDialog('승인');
$('btnReject').onclick = () => closeDialog('반려');
$('btnAbort').onclick = () => closeDialog('중단');
$('btnReset').onclick = () => confirmDialog('작업본 초기화', `변경분 ${S.ov.workspace_dirty.length}건 보관 후 원본 상태로 복원`, '초기화',
  () => act(() => api('api/reset', { method: 'POST', body: {} }), '작업본 초기화 완료'));

/* ---------- 영향도 분석: 분석 턴의 답변 전문 + 예측 파일 ---------- */
// 에이전트 답변(마크다운)을 화면용으로 바꾼다. 원문은 먼저 전부 이스케이프하고, 허용한 표기만 태그로 바꾼다.
function mdInline(src) {
  const codes = [];
  const s = String(src).replace(/`([^`]+)`/g, (_, c) => { codes.push(c); return `\u0001${codes.length - 1}\u0001`; });
  return esc(s)
    .replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_, t, u) => `<span class="ref" title="${u}">${t}</span>`)
    .replace(/\*\*(.+?)\*\*/g, '<b>$1</b>')
    .replace(/\u0001(\d+)\u0001/g, (_, i) => `<code>${esc(codes[+i])}</code>`);
}
function mdHTML(src) {
  const out = []; let list = null, para = [], code = null, tbl = [];
  const flushP = () => { if (para.length) { out.push(`<p>${para.map(mdInline).join('<br>')}</p>`); para = []; } };
  const closeList = () => { if (list) { out.push(`</${list}>`); list = null; } };
  const flushT = () => {
    if (!tbl.length) return;
    const cells = (l) => l.replace(/^\||\|$/g, '').split('|').map((c) => c.trim());
    const sep = (l) => /^\|[\s:|-]+\|$/.test(l);
    const head = tbl.length > 1 && sep(tbl[1]) ? cells(tbl[0]) : null;
    const rows = tbl.filter((l, i) => !sep(l) && !(head && i === 0)).map(cells);
    out.push('<table class="grid">' + (head ? `<thead><tr>${head.map((c) => `<th>${mdInline(c)}</th>`).join('')}</tr></thead>` : '') +
      `<tbody>${rows.map((r) => `<tr>${r.map((c) => `<td>${mdInline(c)}</td>`).join('')}</tr>`).join('')}</tbody></table>`);
    tbl = [];
  };
  for (const raw of String(src || '').replace(/\r/g, '').split('\n')) {
    if (code !== null) { if (/^\s*```/.test(raw)) { out.push(`<pre>${esc(code.join('\n'))}</pre>`); code = null; } else code.push(raw); continue; }
    const line = raw.trim(), indent = raw.length - raw.trimStart().length;
    if (/^\|.*\|$/.test(line)) { flushP(); closeList(); tbl.push(line); continue; }
    flushT();
    if (line.startsWith('```')) { flushP(); closeList(); code = []; continue; }
    if (!line) { flushP(); continue; }
    let m;
    if ((m = /^(#{1,4})\s+(.*)$/.exec(line))) { flushP(); closeList(); const h = Math.min(m[1].length + 1, 4); out.push(`<h${h}>${mdInline(m[2])}</h${h}>`); continue; }
    if ((m = /^(\d+)[.)]\s+(.*)$/.exec(line)) && !(list && indent >= 2)) {
      flushP(); if (list !== 'ol') { closeList(); out.push('<ol>'); list = 'ol'; }
      out.push(`<li value="${m[1]}">${mdInline(m[2])}</li>`); continue;
    }
    if ((m = /^(?:[-*•]|\d+[.)])\s+(.*)$/.exec(line))) {
      flushP(); if (!list) { out.push('<ul>'); list = 'ul'; }
      out.push(`<li${indent >= 2 ? ' class="sub"' : list === 'ol' ? ' class="dot"' : ''}>${mdInline(m[1])}</li>`); continue;
    }
    closeList(); para.push(line);
  }
  if (code !== null) out.push(`<pre>${esc(code.join('\n'))}</pre>`);
  flushT(); flushP(); closeList();
  return out.join('');
}
// 턴의 도구 사용: 분석 도구(MCP) 호출 수와 셸 명령 수. 분석이 끝났는데 분석 도구를 한 번도 안 썼으면 경고로 표시한다.
function usageHTML(u, done) {
  if (!u) return '';
  const detail = Object.entries(u.tools || {}).map(([k, v]) => `${k} ${v}회`).join(', ');
  return `<span class="bar-label">분석 도구</span><b title="${esc(detail)}">${u.mcp}회</b><span class="bar-label">셸 명령</span><span>${u.shell}회</span>` +
    (done && !u.mcp ? '<span class="tag bad">분석 도구 미사용</span>' : '');
}
function renderAnalysis() {
  const st = S.st, nav = $('analysisNav'), bar = $('analysisBar'), body = $('analysisBody');
  const blank = (msg) => { setHTML(nav, 'anNav', '<div class="side-head">예측 파일</div>'); setHTML(bar, 'anBar', ''); bar.classList.add('hidden'); setHTML(body, 'anBody', `<div class="empty">${msg}</div>`); };
  if (!st) return blank('실행 없음');
  // 분석 턴: 첫 분석 + (대상 파일 목록 없이 끝났을 때 자동으로 보낸) 분석 보완(종류 '분석', 출처 '자동'). 답변·완료 여부는 마지막 턴, 시간·도구 사용은 합계로 본다.
  const aTurns = st.turns.filter((t) => t.kind === '분석');
  const turn = aTurns[aTurns.length - 1], first = aTurns[0];
  if (!turn) return blank('영향도 분석 없음');
  const retried = aTurns.length - 1;
  const spent = aTurns.reduce((a, t) => a + (t.duration_ms || 0), 0) / 1000;
  const usage = aTurns.reduce((a, t) => {
    if (!t.usage) return a;
    const sum = a || { mcp: 0, shell: 0, tools: {} };
    sum.mcp += t.usage.mcp; sum.shell += t.usage.shell;
    for (const [k, v] of Object.entries(t.usage.tools || {})) sum.tools[k] = (sum.tools[k] || 0) + v;
    return sum;
  }, null);
  const pred = st.files.filter((f) => f.predicted);
  setHTML(nav, 'anNav', `<div class="side-head">예측 파일 ${pred.length}</div>` + (pred.map((f) => {
    const cut = f.path.lastIndexOf('/'), fin = f.confirmed !== null ? !!f.confirmed : !!f.modified;
    return `<div class="side-item static"><span class="name">${esc(f.path.slice(cut + 1))}</span><span class="cnt"><span class="tag">${esc(f.pred_kind || '예측')}</span> ` +
      `<span class="tag ${fin ? 'good' : ''}">${fin ? '수정 일치' : (st.run.status !== '진행' || st.run.phase === '확인 완료' ? '미수정' : '수정 대기')}</span></span><span class="dir">${esc(f.repo)} · ${esc(cut < 0 ? '' : f.path.slice(0, cut))}</span></div>`;
  }).join('') || `<div class="empty">${turn.ended_at ? '예측 파일 없음' : '분석 진행 중'}</div>`));
  const done = !!turn.ended_at, model = st.run.manifest?.model;
  bar.classList.remove('hidden');
  setHTML(bar, 'anBar', `<span class="tag ${done ? 'good' : 'info'}">${done ? '분석 완료' : '분석 진행 중'}</span>` +
    (retried ? `<span class="tag warn" title="분석 답변에 수정 대상 파일 목록이 없어 자동으로 다시 요청">분석 보완 ${retried}회</span>` : '') +
    (done ? `<span class="bar-label">소요</span><b>${fmtSec(spent)}</b>` : '') +
    `<span class="bar-label">시작</span><span>${fmtDate(first.started_at || first.sent_at)}</span>` +
    (done ? `<span class="bar-label">종료</span><span>${fmtDate(turn.ended_at)}</span>` : '') +
    (model ? `<span class="bar-label">모델</span><span>${esc(model)}</span>` : '') + usageHTML(usage, done) +
    `<span class="bar-right"><a href="#arch">아키텍처</a><a href="#impact">영향도 대조</a></span>`);
  const answer = (turn.answer || '').trim();
  // 분석 턴의 활동(세션 기록): 첫 턴 시작부터 그 턴이 끝날 때까지. 진행 중에는 최근 활동을, 끝난 뒤에는 분석 도구 호출 내역을 보여 준다.
  const evs = S.evRun === st.run.id ? S.events : [];
  let ends = 0;
  const from = evs.findIndex((e) => e.kind === 'turn_start'), to = evs.findIndex((e, i) => i > from && e.kind === 'turn_end' && ++ends === aTurns.length);
  const mine = from < 0 ? [] : evs.slice(from + 1, to < 0 ? evs.length : to);
  const line = (e) => e.kind === 'mcp' ? `<div class="act"><span class="t">${fmtTime(e.ts)}</span><span class="tag good">분석 도구</span><span class="mono">${esc(`${e.server}.${e.tool}`)}</span>` +
      `<span class="b mono">${esc(JSON.stringify(e.args || {}).slice(0, 220))}</span><span class="pane-sub">심볼 ${e.qnames.length}개</span></div>`
    : e.kind === 'shell' ? `<div class="act"><span class="t">${fmtTime(e.ts)}</span><span class="tag">셸 명령</span><span class="b mono">${esc((e.cmd || '').slice(0, 260))}</span></div>`
    : `<div class="act"><span class="t">${fmtTime(e.ts)}</span><span class="tag info">답변</span><span class="b">${esc((e.text || '').trim().slice(0, 260))}</span></div>`;
  const calls = mine.filter((e) => e.kind === 'mcp');
  const recent = mine.filter((e) => ['mcp', 'shell', 'agent'].includes(e.kind)).slice(-14);
  const activity = done
    ? (calls.length ? `<div class="doc-label gap">분석 도구 호출 내역 ${calls.length}건</div><div class="acts">${calls.map(line).join('')}</div>` : '')
    : `<div class="acts">${recent.map(line).join('') || '<div class="empty">분석 진행 중</div>'}</div>`;
  setHTML(body, 'anBody', `<div class="doc"><div class="doc-label">SR 요건</div><div class="doc-req">${esc(st.run.requirement || '')}</div>` +
    `<div class="doc-label">${done ? '분석 결과' : '분석 진행 상황(최근 활동)'}</div>${done ? (answer ? mdHTML(answer) : '<div class="empty">분석 답변 없음</div>') : ''}${activity}</div>`);
}

/* ---------- 아키텍처 ---------- */
function nodeClass(n) {
  const st = n.states;
  if (st.includes('수정')) return st.includes('예측') ? 'st-hit' : 'st-mod';
  if (st.includes('예측')) return 'st-pred';
  if (st.includes('조회')) return 'st-read';
  return 'st-link';
}
function twoLines(label, n) {
  label = String(label || '');
  if (label.length <= n) return [label];
  // 낙타표기·구분자 경계에서 첫 줄을 끊는다
  let cut = -1;
  for (let i = Math.min(n, label.length - 1); i > Math.floor(n / 2); i--) {
    if (/[A-Z#./_\- ]/.test(label[i]) && !/[A-Z]/.test(label[i - 1] || '')) { cut = i; break; }
  }
  if (cut < 0) cut = n;
  return [label.slice(0, cut), clip(label.slice(cut), n)];
}
function clip(s, n) { s = String(s || ''); return s.length > n ? s.slice(0, n - 1) + '…' : s; }
function renderArch() {
  const arch = S.st?.arch, svg = $('arch');
  const cw = document.querySelector('.arch-wrap').clientWidth;
  if (!cw) return;                                  // 화면이 열려 있지 않음
  const GX = 22, GY = 8, TOP = 30, LEFT = 12, H = 46;
  const layers = arch?.layers || [];
  const cols = layers.length || 8;
  // 열 너비: 화면 폭을 열 수로 나누되 이름이 잘리지 않도록 최소 150(모자라면 가로 스크롤)
  const W = Math.max(150, Math.floor((cw - LEFT * 2 - (cols - 1) * GX - 2) / cols));
  const CH = Math.floor((W - 10) / 6.1);   // 한 줄에 들어가는 글자 수(11px 기준 근사)
  const total = layers.reduce((a, l) => a + l.nodes.length, 0);
  const key = JSON.stringify(arch || {}) + '|' + (S.selNode || '') + '|' + W;
  if (S.cache.arch === key) return; S.cache.arch = key;
  const width = LEFT * 2 + cols * W + (cols - 1) * GX;
  const maxRows = Math.max(1, ...layers.map((l) => l.nodes.length + (l.more ? 1 : 0)));
  const height = TOP + maxRows * (H + GY) + 14;
  svg.setAttribute('width', width); svg.setAttribute('height', Math.max(height, 200)); svg.setAttribute('viewBox', `0 0 ${width} ${Math.max(height, 200)}`);
  const pos = {}; let out = '<defs><marker id="ah" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="6" markerHeight="6" orient="auto"><path d="M0,0 L8,4 L0,8 z" fill="#9aa1ac"/></marker></defs>';
  const names = layers.length ? layers.map((l) => l.name) : ['화면 주소', '화면', '화면 서비스', 'API', '핸들러', '서비스', '도메인·저장소', 'DB'];
  names.forEach((name, i) => {
    const x = LEFT + i * (W + GX);
    out += `<text class="col-head" x="${x}" y="16">${esc(name)}</text><line class="col-line" x1="${x}" y1="22" x2="${x + W}" y2="22"/>`;
  });
  layers.forEach((l, i) => l.nodes.forEach((n, j) => { pos[n.key] = { x: LEFT + i * (W + GX), y: TOP + j * (H + GY), n, col: i }; }));
  const hotKeys = new Set(Object.values(pos).filter((p) => p.n.states.includes('수정') || p.n.states.includes('예측')).map((p) => p.n.key));
  let edges = '';
  for (const e of arch?.edges || []) {
    const a = pos[e.from], b = pos[e.to]; if (!a || !b) continue;
    const hot = hotKeys.has(e.from) && hotKeys.has(e.to);
    let d;
    if (b.col > a.col) { const x1 = a.x + W, y1 = a.y + H / 2, x2 = b.x - 2, y2 = b.y + H / 2, mx = (x1 + x2) / 2; d = `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`; }
    else if (b.col < a.col) { const x1 = a.x, y1 = a.y + H / 2, x2 = b.x + W + 2, y2 = b.y + H / 2, mx = (x1 + x2) / 2; d = `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`; }
    else { const x = a.x + W, y1 = a.y + H / 2, y2 = b.y + H / 2; d = `M${x},${y1} C${x + 18},${y1} ${x + 18},${y2} ${x + 2},${y2}`; }
    edges += `<path class="edge${hot ? ' hot' : ''}" d="${d}" marker-end="url(#ah)"><title>${esc(e.label)}</title></path>`;
  }
  out += edges;
  for (const p of Object.values(pos)) {
    const n = p.n, cls = nodeClass(n) + (S.selNode === n.key ? ' sel' : '');
    const sub = n.kind === 'file' ? (n.mod_kind === '신규' ? '새 파일' : n.repo) : (n.sub && n.kind !== 'endpoint' && n.kind !== 'db_table' && n.kind !== 'ui_route' ? n.repo : n.sub);
    out += `<g class="node ${cls}" data-key="${esc(n.key)}"><rect x="${p.x}" y="${p.y}" width="${W}" height="${H}"/>` +
      twoLines(n.label, CH).map((t, i) => `<text x="${p.x + 5}" y="${p.y + 13 + i * 13}">${esc(t)}</text>`).join('') +
      `<text class="sub" x="${p.x + 5}" y="${p.y + 41}">${esc(clip(`${n.states.join('·')}${sub ? ' · ' + sub : ''}`, CH + 2))}</text>` +
      `<title>${esc(n.label)}\n${esc(n.path || '')}</title></g>`;
  }
  layers.forEach((l, i) => { if (l.more) out += `<text class="more" x="${LEFT + i * (W + GX) + 6}" y="${TOP + l.nodes.length * (H + GY) + 14}">외 ${l.more}개</text>`; });
  if (!total) out += `<text class="empty" x="${width / 2}" y="110" text-anchor="middle">${S.st ? '표시할 항목 없음 — 분석·수정 진행 시 표시' : '실행 없음'}</text>`;
  svg.innerHTML = out;
  const sel = Object.values(pos).find((p) => p.n.key === S.selNode)?.n;
  const c = arch?.count;
  $('nodeDetail').innerHTML = sel
    ? `<b>${esc(sel.label)}</b> · ${esc(sel.states.join('·'))}${sel.mod_kind ? ' · ' + esc(sel.mod_kind) : ''}<br><span class="mono">${esc((sel.files || [sel.path]).filter(Boolean).map((f) => `${sel.repo}:${f}`).join('  '))}</span>` +
      (sel.changed?.length ? `<br>변경 메서드: <span class="mono">${esc(sel.changed.join(', '))}</span>` : '')
    : (c ? `수정 ${c['수정']} · 예측 ${c['예측']} · 조회 ${c['조회']} · 연결 ${c['연결']}${arch.graph ? '' : ' · 그래프 DB 없음(파일 단위 표시)'} · 항목 선택 시 경로 표시` : '');
}
$('arch').addEventListener('click', (e) => { const g = e.target.closest('.node'); S.selNode = g ? (S.selNode === g.dataset.key ? null : g.dataset.key) : null; renderArch(); });
new ResizeObserver(() => { S.cache.arch = null; if (S.ov && S.view === 'arch') renderArch(); }).observe(document.querySelector('.arch-wrap'));

/* ---------- 변경 내용 ---------- */
async function loadDiff(force) {
  const st = S.st; if (!st) return;
  const key = st.run.id + '|' + st.run.status + '|' + JSON.stringify(st.files.filter((f) => f.modified).map((f) => f.path)) + '|' + (st.arch ? JSON.stringify(st.arch.count) : '') + '|' + S.ov.version;
  if (!force && key === S.diffKey) return;
  S.diffKey = key;
  try { S.diff = await api(`api/runs/${st.run.id}/diff`); } catch (e) { S.diff = null; }
  if (S.view === 'diff') renderDiff();
}
function renderDiff() {
  const nav = $('diffNav'), body = $('diffBody');
  const blank = (msg) => { setHTML(nav, 'diffNav', '<div class="side-head">변경 파일</div>'); setHTML(body, 'diffBody', `<div class="empty">${msg}</div>`); };
  if (!S.st) return blank('실행 없음');
  if (!S.diff) return blank('변경 내용 조회 중');
  let html = '', side = '', i = 0;
  for (const [repo, text] of Object.entries(S.diff)) {
    if (!text) continue;
    for (const part of text.split(/^diff --git /m).slice(1)) {
      const lines = part.split('\n');
      const name = (lines.find((l) => l.startsWith('+++ ')) || '').replace(/^\+\+\+ (b\/)?/, '');
      const old = (lines.find((l) => l.startsWith('--- ')) || '').replace(/^--- (a\/)?/, '');
      const path = name === '/dev/null' ? old : name;
      const start = lines.findIndex((l) => l.startsWith('@@'));
      const bodyLines = start < 0 ? [] : lines.slice(start);
      const plus = bodyLines.filter((l) => l.startsWith('+')).length, minus = bodyLines.filter((l) => l.startsWith('-')).length;
      const kind = old === '/dev/null' ? '신규' : name === '/dev/null' ? '삭제' : '수정';
      const cut = path.lastIndexOf('/');
      side += `<button class="side-item" data-file="${i}"><span class="name">${esc(path.slice(cut + 1))}</span><span class="cnt"><span class="plus">+${plus}</span> <span class="minus">-${minus}</span></span>` +
        `<span class="dir">${esc(repo)} · ${esc(cut < 0 ? '' : path.slice(0, cut))}</span></button>`;
      html += `<div class="diff-file" id="df-${i}"><div class="diff-head"><span class="tag">${esc(repo)}</span><span>${esc(path)}</span><span class="tag ${kind === '신규' ? 'good' : kind === '삭제' ? 'bad' : ''}">${kind}</span>` +
        `<span class="cnt"><span class="plus">+${plus}</span> <span class="minus">-${minus}</span></span></div><div class="diff-body">` +
        bodyLines.slice(0, 1500).map((l) => `<div class="dl ${l.startsWith('@@') ? 'hunk' : l.startsWith('+') ? 'add' : l.startsWith('-') ? 'del' : ''}">${esc(l) || ' '}</div>`).join('') +
        (bodyLines.length > 1500 ? `<div class="dl hunk">이하 ${bodyLines.length - 1500}줄 생략</div>` : '') + '</div></div>';
      i++;
    }
  }
  setHTML(nav, 'diffNav', `<div class="side-head">변경 파일 ${i}</div>${side}`);
  setHTML(body, 'diffBody', html || '<div class="empty">변경 내용 없음</div>');
}
$('diffNav').addEventListener('click', (e) => {
  const b = e.target.closest('[data-file]'); if (!b) return;
  const el = $(`df-${b.dataset.file}`); if (!el) return;
  el.querySelector('.diff-body').classList.remove('hidden'); el.scrollIntoView({ block: 'start' });
});
$('diffBody').addEventListener('click', (e) => { const h = e.target.closest('.diff-head'); if (h) h.nextElementSibling.classList.toggle('hidden'); });

/* ---------- 화면: 수정 전·후 대상 업무 화면을 실제로 열어 본다(캡처 비교는 보조) ---------- */
function pvState(mode) {
  const k = S.ov.stack || {}, name = mode === 'after' ? '후' : '전';
  if (!k.configured) return { ok: false, why: '실행 스택 미구성 — 화면 표시 불가' };
  if (!k.preview?.ready) return { ok: false, why: '화면 미리보기 미지원 상태 — ci-app 재기동 필요' };
  if (!k.web?.[name]) return { ok: false, why: mode === 'after' ? '수정 후 빌드 없음 — 실행 확인 완료 후 표시' : '수정 전 빌드 없음 — 기준 스택 준비 필요' };
  return { ok: true, backend: !!k.backend?.[name] };
}
const pvUrl = () => `preview/${S.pv.mode}/#${S.pv.path}`;
function renderScreen() {
  const st = S.st, pv = S.pv;
  const screens = S.ov.scenarios.find((s) => s.id === st?.run.scenario_id)?.screens || [];
  // '수정 후' 화면은 마지막으로 빌드한 실행의 것이다. 다른 실행을 보고 있으면 그 실행의 캡처를 먼저 보여 준다.
  const built = S.ov.stack?.state?.web_run ?? null, other = !!st && built !== null && built !== st.run.id;
  if (pv.runId !== (st?.run.id ?? null)) { pv.runId = st?.run.id ?? null; pv.path = screens[0]?.path || '/'; pv.shown = null; pv.mode = other ? 'shots' : 'after'; }
  const live = pv.mode !== 'shots', state = live ? pvState(pv.mode) : null;
  const login = S.ov.stack?.preview?.login;
  let bar = `<div class="seg">${[['after', '수정 후'], ['before', '수정 전'], ['shots', '캡처 비교']].map(([m, t]) => `<button class="segbtn${pv.mode === m ? ' on' : ''}" data-mode="${m}">${t}</button>`).join('')}</div>`;
  if (live && state.ok) {
    bar += `<span class="bar-label">화면</span>` + [{ name: '처음 화면', path: '/' }, ...screens].map((x) => `<button class="chip${pv.path === x.path ? ' on' : ''}" data-path="${esc(x.path)}">${esc(x.name)}</button>`).join('') +
      `<span class="bar-right"><span class="tag ${state.backend ? 'good' : 'warn'}">백엔드 ${state.backend ? '기동' : '중지'}</span>` +
      (login ? `<span class="pane-sub">시험 계정 <span class="mono">${esc(login.user)}</span> 자동 로그인</span>` : '') +
      (pv.mode === 'after' ? `<span class="tag ${other ? 'warn' : ''}">${built !== null ? `실행 #${built} 빌드` : '마지막 실행 확인 빌드'}${other ? ' · 표시 중인 실행과 다름' : ''}</span>` : '<span class="pane-sub">원본 커밋 기준 · 조회 전용</span>') +
      `<button class="btn" data-act="reload">새로 고침</button><a class="btn" href="${esc(pvUrl())}" target="_blank" rel="noopener">새 창</a></span>`;
  }
  setHTML($('screenBar'), 'screenBar', bar);
  const frame = $('pv'), shots = $('shotsBody'), empty = $('pvEmpty');
  frame.classList.toggle('hidden', !(live && state.ok));
  shots.classList.toggle('hidden', live);
  empty.classList.toggle('hidden', !(live && !state.ok));
  if (!live) return setHTML(shots, 'shots', st ? shotsHTML(st) : '<div class="empty">실행 없음</div>');
  if (!state.ok) { empty.textContent = state.why; pv.shown = null; return; }
  // 프레임은 스택(전·후)이 바뀔 때만 새로 연다 → 주기 갱신 때 보던 화면이 초기화되지 않는다
  if (pv.shown !== pv.mode) { pv.shown = pv.mode; frame.src = pvUrl(); }
}
function pvGo(reload) {
  const frame = $('pv'), url = new URL(pvUrl(), location.href).href;
  try { frame.contentWindow.location.replace(url); if (reload) frame.contentWindow.location.reload(); } catch (_) { frame.src = pvUrl(); }
}
$('screenBar').addEventListener('click', (e) => {
  const m = e.target.closest('[data-mode]'), p = e.target.closest('[data-path]'), a = e.target.closest('[data-act]');
  if (m) { S.pv.mode = m.dataset.mode; renderScreen(); }
  else if (p) { S.pv.path = p.dataset.path; renderScreen(); pvGo(false); }
  else if (a) pvGo(true);
});
function shotsHTML(st) {
  if (!st.shots.length) return '<div class="empty">화면 캡처 없음</div>';
  const round = Math.max(...st.shots.map((s) => s.round));
  const screens = [...new Set(st.shots.filter((s) => s.round === round).map((s) => s.screen))];
  return `<div class="shots">` + screens.map((sc) => ['전', '후'].map((v) => {
    const s = st.shots.find((x) => x.round === round && x.screen === sc && x.variant === v);
    return `<div class="shot"><div class="shot-title">${esc(sc)} · 수정 ${v}${v === '후' ? ` (${round}회차)` : ''}</div>${s ? `<img src="artifacts/${st.run.id}/${esc(s.path)}" alt="${esc(sc)} ${v}">` : '<div class="empty">캡처 없음</div>'}</div>`;
  }).join('')).join('') + '</div>';
}
$('shotsBody').addEventListener('click', (e) => {
  const img = e.target.closest('.shot img'); if (!img) return;
  $('modalPanel').className = 'modal-panel img'; $('modalPanel').innerHTML = `<img src="${img.src}">`; $('modal').classList.remove('hidden');
});

/* ---------- 검증 결과 ---------- */
function stackLine() {
  const k = S.ov.stack; if (!k.configured) return '';
  const on = (b) => b ? '<span class="tag good">기동</span>' : '<span class="tag">중지</span>';
  const base = k.baseline ? `기준 커밋 ${Object.entries(k.baseline.heads).map(([r, h]) => `${r} ${h}`).join(' · ')}` : '<span class="tag warn">기준 스택 미준비</span>';
  return `<div class="kpis"><div class="kpi"><div class="k">수정 전 백엔드</div><div>${on(k.backend?.['전'])}</div></div><div class="kpi"><div class="k">수정 후 백엔드</div><div>${on(k.backend?.['후'])}</div></div>` +
    `<div class="kpi"><div class="k">기준</div><div class="mono">${base}</div></div>${k.running ? `<div class="kpi"><div class="k">진행 작업</div><div class="mono">${esc(k.running.job)}</div></div>` : ''}</div>`;
}
function renderChecks() {
  const st = S.st, body = $('checksBody');
  if (!st) return setHTML(body, 'checks', '<div class="empty">실행 없음</div>');
  if (!st.checks.length) return setHTML(body, 'checks', stackLine() + `<div class="empty">${S.ov.stack.configured ? '검증 결과 없음' : '실행 스택 미구성 — 빌드·기동·인수 확인 미지원 상태'}</div>`);
  const tag = { '통과': 'good', '실패': 'bad', '진행': 'info', '대기': '', '건너뜀': 'warn' };
  const dur = (c) => c.started_at && c.ended_at ? (new Date(c.ended_at) - new Date(c.started_at)) / 1000 : 0;
  // 회차마다 한 묶음: 어떤 턴 뒤에 돈 확인인지, 통과·실패 건수, 걸린 시간을 머리줄에 적는다
  const after = { '개발': '개발 후', '자동 재시도': '자동 재시도 후', '추가': '추가 수정 후' };
  const rounds = [...new Set(st.checks.map((c) => c.round))];
  const rows = rounds.map((r) => {
    const list = st.checks.filter((c) => c.round === r), cnt = (s) => list.filter((c) => c.status === s).length;
    const t0 = list.find((c) => c.started_at)?.started_at;
    const prev = t0 ? st.turns.filter((t) => t.ended_at && new Date(t.ended_at) <= new Date(t0)).pop() : null;
    const next = st.turns.find((t) => t0 && t.sent_at && new Date(t.sent_at) > new Date(t0) && t.kind !== '분석' && t.kind !== '개발');
    const total = list.reduce((s, c) => s + dur(c), 0);
    const head = [`${r}회차`, prev ? (after[prev.kind] || '') : '', `통과 ${cnt('통과')}`, `실패 ${cnt('실패')}`, cnt('건너뜀') ? `건너뜀 ${cnt('건너뜀')}` : '', total ? `소요 ${fmtSec(total)}` : '']
      .filter(Boolean).join(' · ') + (cnt('실패') && next && r !== rounds[rounds.length - 1] ? ` → ${next.kind === '자동 재시도' ? '오류 요약 자동 전송(자동 재시도)' : '추가 프롬프트 전송'}` : '');
    return `<tr class="grp"><td colspan="5"><span class="tag ${cnt('실패') ? 'bad' : cnt('진행') + cnt('대기') ? 'info' : 'good'}">${cnt('실패') ? '실패' : cnt('진행') + cnt('대기') ? '진행' : '통과'}</span>${esc(head)}</td></tr>` +
      list.map((c) => `<tr><td>${esc(c.name)}</td><td><span class="tag ${tag[c.status] || ''}">${esc(c.status)}</span></td>` +
        `<td class="num nowrap">${dur(c) ? fmtSec(dur(c)) : ''}</td><td class="mono" style="white-space:pre-wrap">${esc(c.detail || '')}</td>` +
        `<td>${c.log_path ? `<a href="artifacts/${st.run.id}/${esc(c.log_path)}" target="_blank" rel="noopener">열기</a>` : ''}</td></tr>`).join('');
  }).join('');
  setHTML(body, 'checks', stackLine() + `<table class="grid"><thead><tr><th>항목</th><th>결과</th><th class="num">소요</th><th>내용</th><th>로그</th></tr></thead><tbody>${rows}</tbody></table>`);
}

/* ---------- 영향도 대조 ---------- */
function renderImpact() {
  const st = S.st, body = $('impactBody');
  if (!st) return setHTML(body, 'impact', '<div class="empty">실행 없음</div>');
  const sc = st.score, active = st.run.status === '진행';
  // 개발이 끝나기 전에는 '예측했지만 아직 안 고친 파일'을 오탐으로 단정하지 않는다(실행 확인이 끝나야 확정)
  const settled = !active || st.run.phase === '확인 완료';
  const kpi = (k, v) => `<div class="kpi"><div class="k">${k}</div><div class="v">${v}</div></div>`;
  const tok = st.run.tokens || {};
  let html = `<div class="kpis">${kpi('예측 파일', sc.predicted)}${kpi(`${sc.final_basis} 파일`, sc.final)}${kpi('일치', sc.matched)}${kpi('누락', sc.missed)}${kpi('오탐', settled ? sc.false_positive : '-')}` +
    `${kpi('추가 프롬프트', sc.extra_prompts)}${kpi('자동 재시도', sc.auto_retries)}${kpi('완성도', active ? '-' : (sc.complete ? '충족' : '미충족'))}` +
    `${kpi('모델 시간', fmtSec(sc.model_seconds))}${kpi('검증 시간', fmtSec(sc.verify_seconds))}${kpi('처리 시간', fmtSec(sc.work_seconds))}${kpi('전체 시간(대기 포함)', fmtSec(sc.total_seconds))}${kpi('토큰 입력/출력', `${(tok.input || 0).toLocaleString()} / ${(tok.output || 0).toLocaleString()}`)}</div>`;
  if (!st.files.length) return setHTML(body, 'impact', html + '<div class="empty">예측·수정 파일 없음</div>');
  html += `<table class="grid"><thead><tr><th>저장소</th><th>경로</th><th>예측</th><th>수정</th><th>판정</th><th>확정</th></tr></thead><tbody>` +
    st.files.map((f) => {
      const fin = f.confirmed !== null ? !!f.confirmed : !!f.modified;
      const verdict = f.predicted && fin ? ['일치', 'good'] : fin ? ['누락', 'bad'] : f.predicted ? (settled ? ['오탐', 'warn'] : ['수정 대기', '']) : ['제외', ''];
      const key = `${f.repo}:${f.path}`, checked = S.confirmSel && key in S.confirmSel ? S.confirmSel[key] : fin;
      return `<tr><td>${esc(f.repo)}</td><td class="mono">${esc(f.path)}</td><td>${f.predicted ? esc(f.pred_kind || '예측') : ''}</td><td>${f.modified ? esc(f.mod_kind || '수정') : ''}</td>` +
        `<td><span class="tag ${verdict[1]}">${verdict[0]}</span></td><td><input type="checkbox" data-confirm="${esc(key)}" ${checked ? 'checked' : ''} ${active && S.ov.admin ? '' : 'disabled'}></td></tr>`;
    }).join('') + '</tbody></table>';
  setHTML(body, 'impact', html);
}
$('impactBody').addEventListener('click', (e) => {
  const cb = e.target.closest('input[data-confirm]'); if (cb) { S.confirmSel = S.confirmSel || {}; S.confirmSel[cb.dataset.confirm] = cb.checked; }
});

/* ---------- 활동 기록 ---------- */
async function loadEvents() {
  const st = S.st; if (!st) return;
  if (S.evRun !== st.run.id) { S.events = []; S.evRun = st.run.id; }
  const after = S.events.length ? S.events[S.events.length - 1].ordinal : -1;
  try { const r = await api(`api/runs/${st.run.id}/events?after=${after}`); if (r.events.length) { S.events.push(...r.events); if (S.view === 'events') renderEvents(true); } } catch (_) { /* 다음 주기 */ }
  if (S.view === 'events') renderEvents();
  if (S.view === 'analysis') renderAnalysis();
}
function renderEvents(stick) {
  const body = $('eventsBody'), bar = $('eventsBar');
  if (!S.st) { setHTML(bar, 'evBar', ''); bar.classList.add('hidden'); return setHTML(body, 'events', '<div class="empty">실행 없음</div>'); }
  const label = { user: '프롬프트', agent: '답변', reasoning: '추론', mcp: '분석 도구', shell: '셸 명령', turn_start: '턴 시작', turn_end: '턴 종료' };
  const all = S.evRun === S.st.run.id ? S.events : [];
  const kinds = ['user', 'agent', 'reasoning', 'mcp', 'shell'], f = kinds.includes(S.evFilter) ? S.evFilter : 'all';
  const n = (k) => all.filter((e) => e.kind === k).length;
  bar.classList.remove('hidden');
  setHTML(bar, 'evBar', `<div class="seg">${[['all', '전체', all.filter((e) => kinds.includes(e.kind)).length], ...kinds.map((k) => [k, label[k], n(k)])]
    .map(([k, name, c]) => `<button class="segbtn${f === k ? ' on' : ''}" data-evf="${k}">${name} ${c}</button>`).join('')}</div>` +
    `<span class="pane-sub">턴 ${n('turn_start')}회 · 턴 구분줄은 항상 표시</span>`);
  const atBottom = body.scrollHeight - body.scrollTop - body.clientHeight < 40;
  const started = S.st.turns.filter((t) => t.started_at);
  let turnNo = 0;
  const html = all.map((e) => {
    if (e.kind === 'turn_start') { const t = started[turnNo++]; return `<div class="ev turn"><span class="t">${fmtTime(e.ts)}</span><span></span><span class="b">${turnNo}번째 턴 시작${t ? ` · ${esc(t.kind)}${t.source === '자동' ? '(자동 전송)' : ''}` : ''}</span></div>`; }
    if (e.kind === 'turn_end') return `<div class="ev turn end"><span class="t">${fmtTime(e.ts)}</span><span></span><span class="b">턴 종료 · 소요 ${fmtSec((e.duration_ms || 0) / 1000)}</span></div>`;
    if (f !== 'all' && e.kind !== f) return '';
    let inner = '', cls = 'b';
    if (e.kind === 'mcp') { inner = esc(`${e.server}.${e.tool}(${JSON.stringify(e.args || {}).slice(0, 300)}) → 심볼 ${e.qnames.length}개`); cls = 'b mono'; }
    else if (e.kind === 'shell') { inner = esc(e.cmd); cls = 'b mono'; }
    else if (e.kind === 'agent') { inner = mdHTML((e.text || '').trim().slice(0, 6000)); cls = 'b md'; }
    else inner = esc((e.text || '').trim().slice(0, 1200));
    return `<div class="ev${e.kind === 'reasoning' ? ' dim' : ''}"><span class="t">${fmtTime(e.ts)}</span><span><span class="tag ${e.kind === 'user' || e.kind === 'agent' ? 'info' : e.kind === 'mcp' ? 'good' : ''}">${label[e.kind] || e.kind}</span></span><span class="${cls}">${inner}</span></div>`;
  }).join('') || '<div class="empty">활동 기록 없음</div>';
  if (setHTML(body, 'events', html) && (stick || atBottom)) body.scrollTop = body.scrollHeight;
}
$('eventsBar').addEventListener('click', (e) => {
  const b = e.target.closest('button[data-evf]'); if (b) { S.evFilter = b.dataset.evf; renderEvents(); }
});

/* ---------- 실행 이력 ---------- */
async function loadHistory() {
  try { S.runs = (await api('api/runs')).runs; } catch (e) { return toast(e.message, true); }
  if (S.view === 'history') renderHistory();
}
function renderHistory() {
  const body = $('historyBody'), rows = S.runs;
  if (!rows) return setHTML(body, 'history', '<div class="empty">실행 이력 조회 중</div>');
  const cur = S.st?.run.id;
  const avg = (list, f) => list.length ? list.reduce((a, r) => a + (f(r) || 0), 0) / list.length : 0;
  const pct = (a, b) => b ? Math.round(a * 100 / b) + '%' : '-';
  const kilo = (n) => n >= 1e6 ? (n / 1e6).toFixed(2) + 'M' : n >= 1e3 ? Math.round(n / 1e3) + 'k' : String(n || 0);
  // 모델별 요약: 중단(무효)은 판정에서 빼고, 승인·반려만 센다
  const groups = {};
  for (const r of rows) (groups[r.model || '미기록'] = groups[r.model || '미기록'] || []).push(r);
  // 모델 열은 설정(models.yaml) 순서, 요건 행은 요건 후보(scenarios.yaml) 순서로 고정한다(실행할 때마다 줄이 바뀌지 않게)
  const rank = (list, v) => { const i = list.indexOf(v); return i < 0 ? 999 : i; };
  const modelOrder = (S.ov.models || []).map((m) => m.label), reqOrder = (S.ov.scenarios || []).map((x) => x.id);
  const summary = Object.entries(groups).sort((x, y) => rank(modelOrder, x[0]) - rank(modelOrder, y[0])).map(([model, list]) => {
    const done = list.filter((r) => r.status === '승인' || r.status === '반려');
    const sum = (f) => done.reduce((a, r) => a + (f(r) || 0), 0);
    const pred = sum((r) => r.score.predicted), fin = sum((r) => r.score.final), hit = sum((r) => r.score.matched);
    return `<tr><td>${esc(model)}</td><td class="num">${list.length}</td><td class="num">${done.length}</td><td class="num">${done.filter((r) => r.status === '승인').length}</td>` +
      `<td class="num">${done.filter((r) => r.status === '반려').length}</td><td class="num">${list.filter((r) => r.status === '중단').length}</td>` +
      `<td class="num">${pct(done.filter((r) => r.score.complete).length, done.length)}</td>` +
      `<td class="num">${pct(hit, pred)}</td><td class="num">${pct(hit, fin)}</td>` +
      `<td class="num">${done.length ? fmtSec(avg(done, (r) => r.score.model_seconds)) : '-'}</td><td class="num">${done.length ? fmtSec(avg(done, (r) => r.score.work_seconds)) : '-'}</td>` +
      `<td class="num">${done.length ? kilo(Math.round(avg(done, (r) => r.tokens.input))) + ' / ' + kilo(Math.round(avg(done, (r) => r.tokens.output))) : '-'}</td></tr>`;
  }).join('');
  const tag = (r) => `<span class="tag ${r.status === '승인' ? 'good' : r.status === '반려' ? 'bad' : r.status === '진행' ? 'info' : ''}">${esc(r.status)}</span>`;
  // 요건별 비교: 요건(행) × 모델(열). 칸에는 그 요건·모델의 가장 최근 실행(중단 제외, 없으면 중단 포함)을 넣는다.
  const models = Object.keys(groups).sort((a, b) => rank(modelOrder, a) - rank(modelOrder, b)), byReq = {};
  for (const r of rows) {                                   // rows 는 최신순
    const key = r.scenario_id || `직접 입력: ${r.title}`, m = r.model || '미기록';
    const slot = (byReq[key] = byReq[key] || { key, title: r.title, cells: {} }).cells;
    if (!slot[m] || (slot[m].status === '중단' && r.status !== '중단')) slot[m] = r;
  }
  const cell = (r) => !r ? '<td class="cmp none">-</td>' :
    `<td class="cmp rowlink" data-run="${r.id}">${tag(r)} <span class="mono">#${r.id}</span> <span class="pane-sub">${fmtSec(r.score.work_seconds)} · 추가 ${r.score.extra_prompts} · 재시도 ${r.score.auto_retries}` +
    ` · 판정 ${r.judged ? `${r.judged_passed}/${r.judged}` : '-'} · 예측 ${r.score.matched}/${r.score.predicted}(수정 ${r.score.final})</span></td>`;
  const matrix = `<table class="grid"><thead><tr><th>요건</th>${models.map((m) => `<th>${esc(m)}</th>`).join('')}</tr></thead><tbody>` +
    Object.values(byReq).reverse().sort((a, b) => rank(reqOrder, a.key) - rank(reqOrder, b.key)).map((q) => `<tr><td>${esc(q.title)}</td>${models.map((m) => cell(q.cells[m])).join('')}</tr>`).join('') + '</tbody></table>';
  setHTML(body, 'history', !rows.length ? '<div class="empty">실행 이력 없음</div>' :
    `<div class="sec-head">모델별 요약<span class="pane-sub">판정 = 승인 + 반려 · 완성도 = 추가 프롬프트 없이 승인된 비율 · 예측 적중 = 일치 ÷ 예측 · 수정 포착 = 일치 ÷ 확정</span></div>` +
    `<table class="grid"><thead><tr><th>모델</th><th class="num">실행</th><th class="num">판정</th><th class="num">승인</th><th class="num">반려</th><th class="num">중단</th><th class="num">완성도</th>` +
    `<th class="num">예측 적중</th><th class="num">수정 포착</th><th class="num">평균 모델 시간</th><th class="num">평균 처리 시간</th><th class="num">평균 토큰 입력 / 출력</th></tr></thead><tbody>${summary}</tbody></table>` +
    `<div class="sec-head">요건별 비교<span class="pane-sub">요건·모델별 가장 최근 실행 · 처리 시간 · 추가 프롬프트 · 자동 재시도 · 판정 항목 통과 · 예측 일치/예측(실제 수정)</span></div>${matrix}` +
    `<div class="sec-head">실행 목록<span class="pane-sub">행 선택 시 해당 실행의 변경 내용 표시 · 표시 중 ${cur ? `실행 #${cur}` : '-'}</span></div>` +
    `<table class="grid"><thead><tr><th class="num">번호</th><th>요건</th><th>모델</th><th>상태</th><th>시작</th><th class="num">처리 시간</th><th class="num">추가</th><th class="num">재시도</th>` +
    `<th class="num">판정 항목</th><th class="num">예측</th><th class="num">일치</th><th class="num">누락</th><th class="num">오탐</th><th class="num">토큰 입력 / 출력</th><th>판정 메모</th></tr></thead><tbody>` +
    rows.map((r) => `<tr class="rowlink${r.id === cur ? ' cur' : ''}" data-run="${r.id}"><td class="num">${r.id}</td><td>${esc(r.title)}</td><td class="nowrap">${esc(r.model || '')}</td><td>${tag(r)}</td>` +
      `<td class="nowrap">${fmtDate(r.started_at)}</td><td class="num nowrap">${fmtSec(r.score.work_seconds)}</td><td class="num">${r.score.extra_prompts}</td><td class="num">${r.score.auto_retries}</td>` +
      `<td class="num">${r.judged ? `${r.judged_passed}/${r.judged}` : '-'}</td><td class="num">${r.score.predicted}</td>` +
      `<td class="num">${r.score.matched}</td><td class="num">${r.score.missed}</td><td class="num">${r.score.false_positive}</td>` +
      `<td class="num nowrap">${kilo(r.tokens.input)} / ${kilo(r.tokens.output)}</td><td class="memo" title="${esc(r.note || '')}">${esc(r.note || '')}</td></tr>`).join('') + '</tbody></table>');
}
$('historyBody').addEventListener('click', (e) => {
  const tr = e.target.closest('[data-run]'); if (!tr) return;
  // 고른 실행을 표시 대상으로 바꾸고 변경 내용 화면으로 이동
  S.viewRun = Number(tr.dataset.run); if (S.viewRun === S.ov.active_run) S.viewRun = null;
  S.mode = null; S.modeKey = null; S.diffKey = ''; S.diff = null; S.confirmSel = null;
  location.hash = '#diff'; refresh();
});

/* ---------- 확인창 ---------- */
function openModal(title, bodyHTML, footHTML) {
  $('modalPanel').className = 'modal-panel';
  $('modalPanel').innerHTML = `<div class="modal-head"><span>${esc(title)}</span><button class="btn" data-close>닫기</button></div><div class="modal-body">${bodyHTML}</div>${footHTML ? `<div class="modal-foot">${footHTML}</div>` : ''}`;
  $('modal').classList.remove('hidden');
}
function closeModal() { $('modal').classList.add('hidden'); }
$('modal').addEventListener('click', (e) => { if (e.target.closest('[data-close]') || e.target.classList.contains('modal-mask') || e.target.tagName === 'IMG') closeModal(); });
function confirmDialog(title, text, okLabel, onOk) {
  openModal(title, `<div>${esc(text)}</div>`, `<button class="btn" data-close>취소</button><button class="btn primary" id="dlgOk">${esc(okLabel)}</button>`);
  $('dlgOk').onclick = () => { closeModal(); onOk(); };
}
function closeDialog(decision) {
  const st = S.st, sc = st.score;
  const info = decision === '승인' ? `추가 프롬프트 ${sc.extra_prompts}회 · 자동 재시도 ${sc.auto_retries}회 · 확정 파일은 영향도 대조 화면의 선택 기준` : '변경분은 패치로 보관';
  openModal(`실행 #${st.run.id} ${decision}`, `<div style="margin-bottom:8px">${esc(info)}</div><input type="text" id="dlgNote" placeholder="판정 사유(선택)">`,
    `<button class="btn" data-close>취소</button><button class="btn primary" id="dlgOk">${decision}</button>`);
  $('dlgOk').onclick = () => {
    const note = $('dlgNote').value.trim() || null;
    let confirmed = null;
    if (decision === '승인') confirmed = st.files.filter((f) => { const k = `${f.repo}:${f.path}`; return S.confirmSel && k in S.confirmSel ? S.confirmSel[k] : !!f.modified; }).map((f) => ({ repo: f.repo, path: f.path }));
    closeModal();
    act(async () => { await api(`api/runs/${st.run.id}/close`, { method: 'POST', body: { decision, confirmed, note } }); S.confirmSel = null; S.mode = null; S.modeKey = null; }, `실행 ${decision} 처리`);
  };
}

/* ---------- 터미널(작업 화면을 처음 열 때 연결) ---------- */
let termStarted = false;
function startTerminal() {
  if (termStarted) return; termStarted = true;
  const box = $('term');
  const term = new Terminal({ fontSize: 12, fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace', cursorBlink: true,
    scrollback: 5000, theme: { background: '#0f1419' } });
  const fit = new FitAddon.FitAddon(); term.loadAddon(fit); term.open(box);
  let ws = null;
  const send = (o) => { if (ws && ws.readyState === 1) ws.send(JSON.stringify(o)); };
  // 다른 메뉴를 보는 동안에는 크기를 보내지 않는다(공유 tmux 화면이 쪼그라드는 것 방지)
  const resize = () => { if (!box.offsetParent || box.clientWidth < 120 || box.clientHeight < 60) return; try { fit.fit(); send({ type: 'resize', cols: term.cols, rows: term.rows }); } catch (_) { /* 표시 전 */ } };
  term.onData((data) => send({ type: 'input', data }));
  new ResizeObserver(resize).observe(box);
  function connect() {
    const u = new URL('api/term', location.href); u.protocol = u.protocol === 'https:' ? 'wss:' : 'ws:'; u.hash = '';
    ws = new WebSocket(u); ws.binaryType = 'arraybuffer';
    ws.onopen = () => { term.reset(); resize(); };
    ws.onmessage = (ev) => term.write(new Uint8Array(ev.data));
    ws.onclose = () => { term.write('\r\n[터미널 연결 종료 — 재연결 대기]\r\n'); setTimeout(connect, 3000); };
  }
  connect();
}

route();
connectStream();
refresh();
setInterval(() => { if (S.st?.run.status === '진행') refresh(); }, 5000);
setInterval(refresh, 20000);
