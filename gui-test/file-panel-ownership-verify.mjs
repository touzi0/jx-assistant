// 「停止/插话时冒出别的对话的文件修改折叠行，切走切回才消失」复现与修复验证
// （隔离实例 + mock 通道 + CDP）。根因两处叠加：
//   ① 回首页（goHomeNewTask / 删归档当前对话）只清 cur/msgs，不清 checkpoints /
//      deliveries / 待生效队列；从首页发出的第一条消息走懒创建（prepareSend 直接
//      state.cur = 新会话，不经整包落地），新对话顶着旧对话的登记渲染；
//   ② appendTurn 画文件改动面板/交付卡片只按 seq 筛（seq 是会话内编号），不认会话；
//      旧对话 seq 相同的条目画到新对话的回合上，进了前缀缓存后尾部重建不再碰它，
//      状态纠正了它还留着——直到切走切回整列重建（用户实报的「切走再回来就消失」）。
// 用例：
//   A. 旧对话自己的文件改动行照常显示（归属门不误伤）；
//   B. 回首页后派生数据清零、排队坞收起；
//   C. 首页懒创建的新对话跑两轮（第二轮排队触发回合边界→前缀重建）：不得出现任何
//      不属于本会话的文件改动行/交付卡片；本会话自己的照常出现（含前缀回合里的）；
//   D. 就地重取/增量补拉登记没变时不作废前缀（阅读位置与展开记忆不被整列重建冲掉）。
// 运行：仓库根目录 node gui-test/file-panel-ownership-verify.mjs
import { newTab, read, sleep, closeTab, shot } from './cdp.mjs';
import { spawn, execSync } from 'node:child_process';
import { writeFileSync, mkdirSync, accessSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const BASE = 'http://127.0.0.1:8845';
const CDP_HTTP = 'http://127.0.0.1:9223';
const ROOT = fileURLToPath(new URL('..', import.meta.url));
mkdirSync(join(ROOT, 'gui-test-screenshots'), { recursive: true });
const TMP = join(tmpdir(), 'jx-filepanel-' + Date.now().toString(36));
const results = [];
function check(name, pass, detail) {
  results.push({ name, pass, detail });
  console.log((pass ? 'PASS ' : 'FAIL ') + name + (detail === undefined ? '' : '  | ' + JSON.stringify(detail)));
}

async function ensureEdge() {
  try { await fetch(CDP_HTTP + '/json/version'); return; } catch (e) { /* spawn */ }
  const cands = [
    'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
    'C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe',
  ];
  const edge = cands.find((p) => { try { accessSync(p); return true; } catch (e2) { return false; } });
  if (!edge) throw new Error('没找到 msedge.exe');
  spawn(edge, ['--headless=new', '--remote-debugging-port=9223',
    '--user-data-dir=' + join(TMP, 'edge'), 'about:blank'], { stdio: 'ignore' });
  for (let i = 0; i < 30; i++) {
    await sleep(500);
    try { await fetch(CDP_HTTP + '/json/version'); return; } catch (e2) { /* wait */ }
  }
  throw new Error('Edge CDP 没起来');
}

let serverProc = null;
async function ensureServer() {
  try { const r = await fetch(BASE + '/api/status'); if (r.ok) return; } catch (e) { /* spawn */ }
  mkdirSync(join(TMP, 'ws'), { recursive: true });
  const exe = join(TMP, 'server.exe');
  execSync(`go build -o "${exe}" .`, { cwd: ROOT, stdio: 'inherit' });
  writeFileSync(join(TMP, 'config.json'), JSON.stringify({
    port: 8845, bindHost: '127.0.0.1', baseURL: 'mock', apiKey: '', model: 'mock-model',
    workspace: join(TMP, 'ws'), updateURL: '',
  }));
  serverProc = spawn(exe, ['-config', 'config.json', '-noopen'], { cwd: TMP, stdio: 'ignore' });
  for (let i = 0; i < 40; i++) {
    await sleep(500);
    try { const r = await fetch(BASE + '/api/status'); if (r.ok) return; } catch (e2) { /* wait */ }
  }
  throw new Error('server 没起来');
}

async function makeSession(body) {
  const r = await fetch(BASE + '/api/sessions', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return (await r.json()).id;
}

// 会话跑完一轮（mock 模型：write → run_command → deliver_result → 正文）并落库这条用户消息
async function runOneRound(sid, content) {
  await fetch(`${BASE}/api/sessions/${sid}/chat`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ content }),
  }).then((r) => r.body.cancel());
  for (let i = 0; i < 60; i++) {
    await sleep(300);
    const d = await (await fetch(`${BASE}/api/sessions/${sid}`)).json();
    const landed = (d.messages || []).some((m) => m.role === 'user' && m.content === content);
    if (!d.running && landed) return d;
  }
  throw new Error('seed 一轮没跑完');
}

// 页面侧快照：当前会话、状态里的登记（是否全部归属当前会话）、DOM 里的文件改动行与交付卡片
const SNAP = `(() => {
  const sid = state.cur && state.cur.id;
  const own = (x) => !x.sessionId || x.sessionId === sid;
  const paths = (sel) => Array.from(document.querySelectorAll('#msg-col ' + sel)).map((e) => e.textContent);
  return {
    cur: sid, streaming: !!state.streaming,
    cps: (state.checkpoints || []).length, cpsForeign: (state.checkpoints || []).filter((c) => !own(c)).length,
    dvs: (state.deliveries || []).length, dvsForeign: (state.deliveries || []).filter((d) => !own(d)).length,
    pend: (state.pendingSteer || []).length, q: (state.pendingQueue || []).length,
    dock: !document.getElementById('queue-dock').classList.contains('hidden'),
    panels: document.querySelectorAll('#msg-col .file-panel').length,
    panelPaths: paths('.file-panel .fp-path'),
    cards: document.querySelectorAll('#msg-col .dc-title').length,
    pfxLen: state._pfxLen,
  };
})()`;

await ensureEdge();
await ensureServer();

// 旧对话 B：跑一轮 mock，留下自己的快照（seq 5）与交付登记（seq 11）
const sidB = await makeSession({ mode: 'task', title: 'B-有文件改动' });
const dB = await runOneRound(sidB, 'B 的第一轮：写个文件');
const bPaths = new Set(dB.checkpoints.map((c) => c.path));

const c = await newTab(BASE + '/index.html', 1440, 900);
let failed = 0;
try {
  await sleep(1500);
  await read(c, 'loadSessions()');
  await sleep(300);

  // ---- A. 旧对话自己的文件改动行照常显示 ----
  await read(c, `openSession(${JSON.stringify(sidB)})`);
  await sleep(900);
  const a = await read(c, SNAP);
  check('A1. 旧对话自己的文件改动行照常显示', a.panels === 1 && a.panelPaths.every((p) => bPaths.has(p)) && a.cards === 1, a);

  // ---- B. 回首页：派生数据清零、排队坞收起 ----
  await read(c, 'goHomeNewTask()');
  await sleep(300);
  const b = await read(c, SNAP);
  check('B1. 回首页后快照/交付/待生效队列清零', b.cur === null && b.cps === 0 && b.dvs === 0 && b.pend === 0 && b.q === 0, b);
  check('B2. 回首页后排队坞收起', b.dock === false, b);

  // ---- C. 首页懒创建新对话，跑两轮（第二轮排队触发回合边界→前缀重建） ----
  // 先删掉 B 写的文件：新对话的 write 才会真的新建并留下自己的快照（seq 5，与 B 的
  // 快照同 seq——正是只按 seq 筛会串的那组数字）
  rmSync(join(TMP, 'ws', 'mock-演示.txt'), { force: true });
  await read(c, `void send('新任务第一轮', mainView); 'sent'`);
  await sleep(30);
  await read(c, `void send('第二轮：排队发出', mainView); 'queued'`);
  await sleep(300);
  const c1 = await read(c, SNAP);
  await sleep(3500);
  const c2 = await read(c, SNAP);
  const newSid = c2.cur;
  const dNew = await (await fetch(`${BASE}/api/sessions/${newSid}`)).json();
  const ownPaths = new Set(dNew.checkpoints.map((x) => x.path));
  // 旧对话 B 的文件若与新对话自己的不同（本例相同文件名 mock-演示.txt），靠归属判定：
  // 状态里不得有外来条目；DOM 里画的每一行都必须是本会话登记里的文件
  check('C1. 首页懒创建的新对话状态里没有外来快照/交付（跑中）', c1.cur && c1.cur !== sidB && c1.cpsForeign === 0 && c1.dvsForeign === 0, c1);
  check('C2. 跑完后状态里没有外来快照/交付', c2.cpsForeign === 0 && c2.dvsForeign === 0, c2);
  check('C3. 界面上的文件改动行全部是本会话登记的文件', c2.panelPaths.every((p) => ownPaths.has(p)) && c2.panels === (ownPaths.size ? 1 : 0), { panels: c2.panels, panelPaths: c2.panelPaths, own: [...ownPaths] });
  check('C4. 前缀回合（第一轮）的本会话交付卡片当轮即出（登记落地作废前缀）', c2.cards >= 1 && dNew.deliveries.length >= 1, { cards: c2.cards, dvs: dNew.deliveries.length });
  // 症状自愈路径也不回归：切走再切回照常
  await read(c, `openSession(${JSON.stringify(sidB)})`);
  await sleep(800);
  await read(c, `openSession(${JSON.stringify(newSid)})`);
  await sleep(900);
  const back = await read(c, SNAP);
  check('C5. 切走再切回仍正常（无外来、自己的照常）', back.cpsForeign === 0 && back.panelPaths.every((p) => ownPaths.has(p)), back);

  // ---- D. 登记没变的就地重取 / 增量补拉不作废前缀 ----
  const wraps = await read(c, `(() => {
    window.__rm = { full: 0, calls: 0 };
    const orig = window.renderMessages;
    window.__rmOrig = orig;
    window.renderMessages = function (msgs, view, opts) { window.__rm.calls++; if (view.state._pfxSid === null) window.__rm.full++; return orig(msgs, view, opts); };
    return true;
  })()`);
  await read(c, 'refreshCurrent()');
  await sleep(700);
  await read(c, 'reloadMessages(mainView, { sinceSeq: lastSeqOf(mainView) }); 1');
  await sleep(400);
  const rm = await read(c, 'window.renderMessages = window.__rmOrig; window.__rm');
  check('D1. 登记没变的就地重取/增量补拉不整列重建（前缀复用保住阅读位置与展开记忆）', rm.calls >= 2 && rm.full === 0, rm);

  await shot(c, './gui-test-screenshots/file-panel-ownership_final.png');
} catch (e) {
  console.error('脚本异常：', e);
  failed = 1;
} finally {
  closeTab(c);
}
failed = results.some((r) => !r.pass) ? 1 : failed;
console.log(failed ? 'RESULT: FAIL' : 'RESULT: ALL PASS');
if (serverProc) serverProc.kill();
process.exit(failed);
