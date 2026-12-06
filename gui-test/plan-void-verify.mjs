// 「用户插话 / 停止 → 待审批计划自动取消」修复验证（隔离实例 + 桩模型）。
//
// 背景：计划卡拦在前面时模型已经输出完，用户直接发话——以前普通计划把整轮卡在
// 审批等待上、插话到不了模型（必须先手动点「取消计划」）；后台计划不卡人但卡一直
// 挂着；停止也只收掉普通计划。修复后：用户亲口发话或点停止，挂着的待审批计划
// （普通 / 后台 / 重启遗留）一律作废，模型直接处理用户的话。
//
// 对着**真实服务端**（真 HTTP 接口、真主循环）跑，模型换成桩：
//   · API 层（四个组合 + 两个空闲变体）：
//       A 普通计划 + 插话（排队设置下也按插话注入）    B 后台计划 + 插话（执行中）
//       C 普通计划 + 停止                              D 后台计划 + 停止（执行中）
//       D2 后台计划 + 空闲后新消息                      D3 后台计划 + 空闲后停止
//     断言：计划卡自动收掉（/api/questions 不再列出）、库里的记录/后台条目作废、
//     模型**收到了**用户的话（桩模型把「上一条用户原话」回显进正文）、回执措辞正确。
// 界面层（真实键入 + 回车，走前端 send → /interject 分流）用 `--env` 起同一套隔离
// 环境留着手工/浏览器驱动验证（E 普通计划+插话、F 后台计划+插话、G 普通计划+停止）：
// 不点「取消计划」卡片也得自己消失，模型的回复要出现在消息流里。
//
// 运行：仓库根目录 `node gui-test/plan-void-verify.mjs`（API 层四个组合）
//       `node gui-test/plan-void-verify.mjs --env`（只起隔离实例 + 桩模型，打印地址与会话 id）
import { spawn, execSync } from 'node:child_process';
import { writeFileSync, mkdirSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const APP_PORT = 8852, STUB_PORT = 8853;
const BASE = `http://127.0.0.1:${APP_PORT}`;
const ROOT = fileURLToPath(new URL('..', import.meta.url));
const TMP = join(tmpdir(), 'jx-planvoid-' + Date.now().toString(36));
const results = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
function check(name, pass, detail) {
  results.push({ name, pass: !!pass, detail });
  console.log((pass ? 'PASS ' : 'FAIL ') + name + (detail === undefined ? '' : '  | ' + JSON.stringify(detail)));
}

/* ---------- 桩模型：OpenAI 兼容 chat/completions（SSE） ---------- */

// 按会话形态回放：人类原话以 PLAN-/BPLAN- 开头 → 提交（普通/后台）计划；
// 以 I:（插话）/ N:（新消息）开头 → 回显原话，证明模型收到了它。
// 工具结果里已有「已取消」→ 回显原话并带上计划状态；「计划已提交为后台审批」→
// 慢速输出一大段（让会话保持在执行中，给插话/停止留窗口）。
const textOf = (c) => typeof c === 'string' ? c
  : (Array.isArray(c) ? c.filter((p) => p && p.type === 'text').map((p) => p.text).join('') : '');
const stubLog = []; // 每次调用的摘要（断言「模型收到了」的旁证）
function decide(msgs) {
  let lastTool = '';
  for (let i = msgs.length - 1; i >= 0; i--) {
    if (msgs[i].role === 'tool') { lastTool = textOf(msgs[i].content); break; }
  }
  let human = '';
  for (let i = msgs.length - 1; i >= 0; i--) {
    if (msgs[i].role === 'user' && /^(B?PLAN-|I:|N:|我要插话|后台计划先放放)/.test(textOf(msgs[i].content).trim())) {
      human = textOf(msgs[i].content).trim(); break;
    }
  }
  const head = lastTool.split('\n')[0];
  if (/已取消|随停止/.test(lastTool)) return { kind: 'text', text: `收到你的新话：「${human}」。计划状态：${head}`, human, head };
  // 慢文本约 7 秒（45 片 × 160ms）：留足界面层「执行中插话」的键入窗口
  if (/计划已提交为后台审批/.test(lastTool)) return { kind: 'slow', text: '后台计划已提交，我继续做别的：' + '先处理手头的收尾工作。'.repeat(45), human, head };
  if (/批准了计划|已通过/.test(lastTool)) return { kind: 'text', text: '计划已批准，开始执行。', human, head };
  if (/未批准/.test(lastTool)) return { kind: 'text', text: '收到意见，我去修订计划。', human, head };
  if (/^BPLAN-/.test(human)) return { kind: 'tool', args: { plan: '# 后台计划\n\n## 步骤\n\n- 步骤一\n- 步骤二', background: true }, human, head };
  if (/^PLAN-/.test(human)) return { kind: 'tool', args: { plan: '# 普通计划\n\n## 步骤\n\n- 步骤一\n- 步骤二' }, human, head };
  return { kind: 'text', text: `收到你的新话：「${human}」`, human, head };
}
let callSeq = 0;
const stub = createServer((req, res) => {
  if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
  let body = '';
  req.on('data', (d) => { body += d; });
  req.on('end', () => {
    let msgs = [];
    try { msgs = JSON.parse(body).messages || []; } catch (e) { /* 非 JSON 当空 */ }
    const d = decide(msgs);
    stubLog.push({ kind: d.kind, human: d.human, head: d.head, at: Date.now() });
    res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache', 'Connection': 'keep-alive' });
    const chunk = (delta, finish = null) => 'data: ' + JSON.stringify({
      id: 'stub-' + (++callSeq), object: 'chat.completion.chunk', created: Math.floor(Date.now() / 1000), model: 'stub',
      choices: [{ index: 0, delta, finish_reason: finish }],
    }) + '\n\n';
    const done = () => { if (!res.writableEnded) res.end('data: [DONE]\n\n'); };
    if (d.kind === 'tool') {
      res.write(chunk({ role: 'assistant', content: '', tool_calls: [{ index: 0, id: 'call_' + callSeq, type: 'function',
        function: { name: 'exit_plan_mode', arguments: JSON.stringify(d.args) } }] }));
      res.write(chunk({}, 'tool_calls'));
      done();
      return;
    }
    res.write(chunk({ role: 'assistant', content: '' }));
    if (d.kind === 'slow') {
      const pieces = d.text.match(/.{1,12}/g) || [];
      let i = 0;
      let closed = false;
      res.on('close', () => { closed = true; });
      const timer = setInterval(() => {
        if (closed || res.writableEnded) { clearInterval(timer); return; }
        if (i >= pieces.length) { clearInterval(timer); res.write(chunk({}, 'stop')); done(); return; }
        res.write(chunk({ content: pieces[i++] + '…' }));
      }, 160);
      return;
    }
    for (const piece of (d.text.match(/.{1,8}/g) || [])) res.write(chunk({ content: piece }));
    res.write(chunk({}, 'stop'));
    done();
  });
});

/* ---------- 隔离实例 ---------- */

let serverProc = null;
async function ensureServer() {
  try { const r = await fetch(BASE + '/api/status'); if (r.ok) return true; } catch (e) { /* spawn */ }
  mkdirSync(join(TMP, 'ws'), { recursive: true });
  const exe = join(TMP, 'server.exe');
  execSync(`go build -o "${exe}" .`, { cwd: ROOT, stdio: 'inherit' });
  writeFileSync(join(TMP, 'config.json'), JSON.stringify({
    port: APP_PORT, bindHost: '127.0.0.1', baseURL: `http://127.0.0.1:${STUB_PORT}/v1`, apiKey: 'stub-key', model: 'stub-model',
    workspace: join(TMP, 'ws'), updateURL: '',
  }));
  serverProc = spawn(exe, ['-config', 'config.json', '-noopen'], { cwd: TMP, stdio: 'ignore' });
  for (let i = 0; i < 60; i++) {
    await sleep(500);
    try { const r = await fetch(BASE + '/api/status'); if (r.ok) return false; } catch (e2) { /* wait */ }
  }
  throw new Error('server 没起来');
}

/* ---------- 小工具 ---------- */

async function api(path, method = 'GET', body) {
  const r = await fetch(BASE + path, { method, headers: { 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
  const text = await r.text();
  let data = null;
  try { data = JSON.parse(text); } catch (e) { data = text; }
  return { status: r.status, data };
}
// /chat 是 SSE：发出去就把流丢给后台读掉（断开不等于停止，服务端照常执行）
async function chat(sid, content) {
  const r = await fetch(`${BASE}/api/sessions/${sid}/chat`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ content }) });
  (async () => { try { for await (const _ of r.body) { /* drain */ } } catch (e) { /* ignore */ } })();
  return r.status;
}
async function newSession(title, planMode) {
  const r = await api('/api/sessions', 'POST', { title, mode: 'task', planMode: !!planMode, workspace: join(TMP, 'ws') });
  if (r.status !== 200) throw new Error('建会话失败: ' + JSON.stringify(r.data));
  return r.data.id;
}
const detail = async (sid) => (await api(`/api/sessions/${sid}`)).data;
async function waitFor(fn, what, ms = 25000) {
  const end = Date.now() + ms;
  let v;
  while (Date.now() < end) {
    v = await fn();
    if (v) return v;
    await sleep(200);
  }
  throw new Error('等待超时：' + what);
}
const isRunning = async (sid) => !!(await detail(sid)).running;
const waitIdle = (sid) => waitFor(async () => !(await isRunning(sid)), `会话 ${sid} 空闲`);
const waitRunning = (sid) => waitFor(async () => isRunning(sid), `会话 ${sid} 执行中`);
// 会话挂着的待审批计划卡（普通 plan / 后台 async-plan 两种形态）
async function planCards(sid) {
  const d = (await api('/api/questions')).data;
  return (d.questions || []).filter((q) => q.sessionId === sid && /plan/.test(q.kind));
}
async function waitPlanCard(sid, kindRe = /plan/) {
  return waitFor(async () => {
    const cards = await planCards(sid);
    return cards.some((q) => kindRe.test(q.kind)) ? cards.find((q) => kindRe.test(q.kind)) : null;
  }, `会话 ${sid} 的计划卡`);
}
async function rows(sid) {
  const d = await detail(sid);
  return (d.messages || []).filter((m) => m.kind !== 'prompt' && m.kind !== 'request' && m.kind !== 'audit' && m.kind !== 'checkpoint');
}
const assistantTexts = (rs) => rs.filter((m) => m.role === 'assistant' && !m.origin).map((m) => textOf(m.content)).join('\n');
const toolTexts = (rs) => rs.filter((m) => m.role === 'tool').map((m) => textOf(m.content)).join('\n');
const userChats = (rs) => rs.filter((m) => m.role === 'user' && (!m.kind || m.kind === 'chat'));

/* ---------- API 层：四种组合 ---------- */

async function scenarioA() {
  const sid = await newSession('A 普通计划+插话', true);
  await chat(sid, 'PLAN-A 请先出计划');
  const card = await waitPlanCard(sid, /^plan$/);
  check('A1 普通计划卡弹出、本轮卡在审批等待上（执行中）', card.kind === 'plan' && await isRunning(sid), { kind: card.kind });
  // 前端默认「排队」设置下发到 /interject 的就是这个请求体
  const r = await api(`/api/sessions/${sid}/interject`, 'POST', { content: 'I:先别动计划，我补充一点', mode: 'queue' });
  check('A2 计划卡拦着本轮：排队设置下的消息被按插话注入', r.status === 200 && r.data.accepted && r.data.mode === 'steer', r.data && { mode: r.data.mode, accepted: r.data.accepted });
  await waitIdle(sid);
  const rs = await rows(sid);
  const interj = rs.find((m) => m.role === 'user' && textOf(m.content).startsWith('I:先别动计划'));
  const voidTool = toolTexts(rs);
  const said = assistantTexts(rs);
  check('A3 插话落库（origin=interject），不再被计划卡拦着', !!interj && interj.origin === 'interject', interj && { origin: interj.origin });
  check('A4 工具结果说明「计划已取消：用户直接发话」（不是批准、不是停止）', /已取消/.test(voidTool) && /直接发来了新消息/.test(voidTool) && !/批准了|已批准|被用户停止/.test(voidTool), voidTool.slice(0, 120));
  check('A5 模型收到了插话并作了回应', said.includes('收到你的新话：「I:先别动计划，我补充一点」'), said.slice(-160));
  check('A6 计划卡自动收掉、会话仍在计划模式', (await planCards(sid)).length === 0 && (await detail(sid)).meta.planMode === true, { cards: (await planCards(sid)).length });
}

async function scenarioB() {
  const sid = await newSession('B 后台计划+插话', false);
  await chat(sid, 'BPLAN-B 后台先出个计划');
  const card = await waitPlanCard(sid, /async-plan/);
  check('B1 后台计划卡弹出，模型继续在输出（执行中）', card.kind === 'async-plan' && await isRunning(sid), { kind: card.kind });
  const r = await api(`/api/sessions/${sid}/interject`, 'POST', { content: 'I:后台插话，计划先放放', mode: 'steer' });
  check('B2 插话受理', r.status === 200 && r.data.accepted && r.data.mode === 'steer', { mode: r.data && r.data.mode });
  check('B3 插话队列＝「作废回执对 + 用户的话」一次入队（只 kick 一次，两者同一步到达模型）', r.data.pending.steer.length === 2
    && r.data.pending.steer[1].content.startsWith('I:后台插话') && r.data.pending.steer[0].toolName === 'exit_plan_mode', r.data.pending.steer.map((p) => p.content.slice(0, 40)));
  await waitIdle(sid);
  const rs = await rows(sid);
  const tool = toolTexts(rs);
  const said = assistantTexts(rs);
  check('B4 回执对落库：「【后台计划·已取消】用户直接发话」', /【后台计划·已取消】/.test(tool) && /直接发来了新消息/.test(tool) && !/批准了|已批准/.test(tool), tool.split('\n').filter((l) => l.startsWith('【')).join(' | '));
  check('B5 模型收到了插话并作了回应', said.includes('收到你的新话：「I:后台插话，计划先放放」'), said.slice(-160));
  // planMode 为 false 时字段被 omitempty 省略：按「非真」判
  check('B6 计划卡自动收掉、会话模式不变（后台计划本来就不在计划模式）', (await planCards(sid)).length === 0
    && !(await detail(sid)).meta.planMode, { cards: (await planCards(sid)).length });
  const prog = (await api(`/api/sessions/${sid}/progress`)).data;
  check('B7 进度面板：后台等待项里不再有它（接口只列挂起项；已取消状态与原因由单测 TestStopVoidsBackgroundPlanIdle 锁定）', (prog.asks || []).length === 0, (prog.asks || []).map((x) => [x.kind, x.status, x.answer]));
}

async function scenarioC() {
  const sid = await newSession('C 普通计划+停止', true);
  await chat(sid, 'PLAN-C 出个计划');
  await waitPlanCard(sid, /^plan$/);
  const r = await api(`/api/sessions/${sid}/stop`, 'POST');
  check('C1 停止受理', r.status === 200 && r.data.stopped === true, r.data);
  await waitIdle(sid);
  await sleep(300);
  const rs = await rows(sid);
  const tool = toolTexts(rs);
  check('C2 工具结果说明「随停止取消（作废）」', /被用户停止/.test(tool) && /已取消/.test(tool) && /作废/.test(tool) && !/批准了|直接发来了新消息/.test(tool), tool.slice(0, 120));
  check('C3 计划卡收掉、落了中断卡片、仍在计划模式', (await planCards(sid)).length === 0
    && rs.some((m) => m.kind === 'report' && m.origin === 'interrupt') && (await detail(sid)).meta.planMode === true, { cards: (await planCards(sid)).length });
}

async function scenarioD() {
  const sid = await newSession('D 后台计划+停止（执行中）', false);
  await chat(sid, 'BPLAN-D 后台计划，先干别的');
  await waitPlanCard(sid, /async-plan/);
  const r = await api(`/api/sessions/${sid}/stop`, 'POST');
  check('D1 执行中停止受理', r.status === 200 && r.data.stopped === true, r.data);
  check('D2 停止一发出，后台计划卡立即收掉', (await planCards(sid)).length === 0, { cards: (await planCards(sid)).length });
  await waitIdle(sid);
  await sleep(500);
  const rs = await rows(sid);
  const tool = toolTexts(rs);
  check('D3 收口后回执对落库：「【后台计划·已取消】用户停止了对话」', /【后台计划·已取消】/.test(tool) && /用户停止了对话/.test(tool), tool.split('\n').filter((l) => l.startsWith('【')).join(' | '));
  check('D4 停止后没有再为回执拉起新一轮（模型没再被叫去回应）', !assistantTexts(rs).includes('收到你的新话'), assistantTexts(rs).slice(-80));
}

async function scenarioD2() {
  const sid = await newSession('D2 后台计划+空闲后新消息', false);
  await chat(sid, 'BPLAN-D2 后台计划二');
  await waitPlanCard(sid, /async-plan/);
  await waitIdle(sid); // 模型慢速输出走完，本轮正常结束——后台计划仍挂着（这才是空闲场景）
  check('D2-1 本轮结束后后台计划仍挂着（等审批）', (await planCards(sid)).length === 1, { cards: (await planCards(sid)).length });
  await chat(sid, 'N:换个方向，先别按计划来');
  await waitRunning(sid);
  await waitIdle(sid);
  const rs = await rows(sid);
  const seqOf = (pred) => rs.findIndex(pred);
  const iUser = seqOf((m) => m.role === 'user' && textOf(m.content).startsWith('N:换个方向'));
  const iReceipt = seqOf((m) => m.role === 'tool' && /【后台计划·已取消】/.test(textOf(m.content)));
  const tool = toolTexts(rs);
  check('D2-2 新消息后回执对紧跟落库（用户的话在前）', iUser >= 0 && iReceipt > iUser, { iUser, iReceipt });
  check('D2-3 回执说明「用户直接发话」', /直接发来了新消息/.test(tool) && !/批准了|已批准/.test(tool), tool.split('\n').filter((l) => l.startsWith('【')).join(' | '));
  check('D2-4 模型收到了新消息并作了回应', assistantTexts(rs).includes('收到你的新话：「N:换个方向，先别按计划来」'), assistantTexts(rs).slice(-160));
  check('D2-5 计划卡收掉', (await planCards(sid)).length === 0, { cards: (await planCards(sid)).length });
}

async function scenarioD3() {
  const sid = await newSession('D3 后台计划+空闲后停止', false);
  await chat(sid, 'BPLAN-D3 后台计划三');
  await waitPlanCard(sid, /async-plan/);
  await waitIdle(sid);
  const before = (await rows(sid)).length;
  const r = await api(`/api/sessions/${sid}/stop`, 'POST');
  check('D3-1 空闲会话上停止：收掉了挂着的计划，算停止成功', r.status === 200 && r.data.stopped === true, r.data);
  check('D3-2 计划卡收掉', (await planCards(sid)).length === 0, { cards: (await planCards(sid)).length });
  await sleep(300);
  const rs = await rows(sid);
  const tool = toolTexts(rs);
  check('D3-3 回执只落库不起轮（只多了一对回执、模型没被叫醒）', rs.length === before + 2 && /【后台计划·已取消】/.test(tool) && /用户停止了对话/.test(tool)
    && !assistantTexts(rs).includes('收到你的新话'), { before, after: rs.length, head: tool.split('\n').filter((l) => l.startsWith('【')).join(' | ') });
}

/* ---------- 主流程 ---------- */

const ENV_ONLY = process.argv.includes('--env');
await new Promise((ok) => stub.listen(STUB_PORT, '127.0.0.1', ok));
const reused = await ensureServer();
if (ENV_ONLY) {
  // 界面验证用的三个会话：普通计划要计划模式，后台计划不需要
  const e = await newSession('E 普通计划+界面插话', true);
  const f = await newSession('F 后台计划+界面插话', false);
  const g = await newSession('G 普通计划+界面停止', true);
  console.log(JSON.stringify({ base: BASE, E: e, F: f, G: g, tmp: TMP }, null, 2));
  console.log('隔离环境已就绪（Ctrl+C 结束）。页面地址：' + BASE + '/index.html');
  await new Promise(() => {}); // 常驻，由调用方终止
}
let failed = 0;
try {
  await scenarioA();
  await scenarioB();
  await scenarioC();
  await scenarioD();
  await scenarioD2();
  await scenarioD3();
} catch (e) {
  failed++;
  console.log('FAIL 执行中断：' + (e && e.stack || e));
} finally {
  failed += results.filter((r) => !r.pass).length;
  console.log(`\n结果：${results.filter((r) => r.pass).length}/${results.length} 通过${failed ? '，失败 ' + failed : ''}`);
  console.log('桩模型调用序列：' + stubLog.map((x) => x.kind + (x.human ? '(' + x.human.slice(0, 14) + ')' : '')).join(' → '));
  if (serverProc && !reused) serverProc.kill();
  stub.close();
  writeFileSync(join(TMP, 'result.json'), JSON.stringify({ results, stubLog }, null, 2));
  process.exit(failed ? 1 : 0);
}
