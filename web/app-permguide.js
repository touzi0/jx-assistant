/* app-permguide.js —— mac 首启系统权限引导卡（后端 permguide_darwin.go + sysperm_darwin.go）
 *
 * 产品逻辑（2026-12-13 开发者口径，两轮纠正后的定稿）：
 *   - 每次启动都检测（/api/status 的 sysperms 现查，无缓存）——引导一律
 *     发生在启动之后，安装/打包脚本零权限动作；
 *   - 全部所需权限已授权 → 一个字都不显示；
 *   - 有缺失 → 对话区顶部一张非阻塞引导卡（文档流内嵌，不挡输入不挡传输条），
 *     只列缺的项，已授权的折成底部一行小字；
 *   - 「跳过，以后再说」记下当时的缺失集合（后端 .perm-guide-dismissed）：
 *     同批缺失下次启动不再自动弹；缺失集合变了会再提示；设置页可手动重开；
 *   - 系统弹窗只在用户点「立即申请」时触发（绝不启动时无声连环弹窗）；
 *     「一键申请全部」按文件夹→屏幕录制顺序逐个触发；
 *   - 状态实时：窗口重新获得焦点时刷新（用户去系统设置勾完回来，不用重启）。
 *
 * 跨平台统一口径：这套「启动时检测 → 缺失才引导」的机制是通用流程（本
 * 文件即流程本体），mac 特有的只是 sysperms 的数据与文案（PERM_GUIDE_
 * COPY）；以后 Windows/安卓的权限引导走同一流程，各平台往 sysperms 里
 * 塞自己的字段与文案表即可，不往通用流程里写平台判断之外的东西。
 *
 * macOS 的事实写进文案（免得用户以为软件没做好）：
 *   程序不能代替用户授权——必须用户在系统弹窗/设置里亲手点「允许」。 */

// 引导状态（本页会话内）：busy=有申请在途（禁点防并发触发）；forceShow=
// 设置页手动打开（忽略 dismissed）
const permGuideState = { busy: false, forceShow: false, missing: [] };
let permGuideLastRefresh = 0;

/* ---------- 缺失集合（与后端 permguide_darwin.go 同一套口径） ---------- */

// permGuideMissing 计算缺失项。文件夹：桌面/文稿/下载任一不是 true（未确认
// 或被拒）都算缺失——未确认就是没给过，正是要引导的；辅助功能/屏幕录制只有
// 明确 false 才算缺失（null=查询不了，按未知展示不误导）；麦克风 2026-12-15
// 起进缺失集合（mac 操作录制器的三权限之一：录讲解音频刚需，未确认/被拒都
// 引导——「立即申请」触发系统弹窗，比屏幕录制可靠），旧口径「可选能力不占
// 引导位」随之作废。
function permGuideMissing(sp) {
  const m = [];
  const f = (sp && sp.folders) || {};
  const fv = ['desktop', 'documents', 'downloads'].map((k) => f[k]);
  if (fv.some((v) => v !== true)) m.push('folders');
  if (sp && sp.accessibility === false) m.push('accessibility');
  if (sp && sp.screenCapture === false) m.push('screencapture');
  if (sp && sp.microphone !== true) m.push('microphone');
  return m;
}

// permGuideFolderValue 文件夹整体状态：'ok'（三个都授权）/'no'（确认过被拒）
// /'unknown'（未确认——从没问过，或上次弹窗没人点）
function permGuideFolderValue(sp) {
  const f = (sp && sp.folders) || {};
  const fv = ['desktop', 'documents', 'downloads'].map((k) => f[k]);
  if (fv.every((v) => v === true)) return 'ok';
  if (fv.every((v) => v === false)) return 'no';
  return 'unknown';
}

/* ---------- 文案（写给普通用户，不是写给开发者） ---------- */

const PERM_GUIDE_COPY = {
  folders: {
    name: '文件夹访问（桌面 / 文稿 / 下载）',
    pill: { ok: '已授权', no: '未授权', unknown: '还没问过' },
    why: 'AI 帮你整理桌面文件、找下载里的安装包、读文稿里的文档，都要先能进这几个文件夹。不授权的话，让它碰这些文件夹的操作会直接卡住报错。',
    btn: '立即申请（依次弹 3 个确认窗）',
    busy: '正在等待你在系统弹窗上点「允许」…',
    steps: [
      '点上面的「立即申请」，屏幕会依次弹出 3 个系统确认窗（桌面、文稿、下载各一个）。',
      '每个窗都点「允许」。点完回到这里，状态会自动变成「已授权」（不用重启）。',
      '如果刚才点了「不允许」、或没看到弹窗：打开 系统设置 → 隐私与安全性 → 文件与文件夹，在列表里找到「坚祥数字助理」，把「桌面文件夹」「文稿文件夹」「下载文件夹」的开关打开。',
      '列表里找不到它？改到旁边的「完全磁盘访问权限」里：点列表下方的「＋」（可能要先点左下角的锁解锁），在弹出的文件窗口里选「应用程序」文件夹（或「个人～/Applications」）里的「坚祥数字助理」，点「打开」——这一条效果更宽，等于一次给全部文件夹。',
    ],
  },
  screencapture: {
    name: '屏幕录制',
    pill: { ok: '已授权', no: '未授权', unknown: '未知' },
    why: '让 AI「看一眼」你的屏幕、帮你截屏、盯着网页帮你操作，都需要这个权限。未授权时截屏类操作会被拒绝。',
    btn: '立即申请',
    busy: '正在等待你在系统弹窗上处理…',
    steps: [
      '点「立即申请」试一下——系统弹出「“坚祥数字助理”想要录制屏幕」的询问就按它的指引走；没弹窗也正常（新版 macOS 经常限制程序唤起这类弹窗），直接做下一步。',
      '打开 系统设置 → 隐私与安全性 → 屏幕录制，找到「坚祥数字助理」，打开右边的开关。',
      '改完需要重启一次本软件才完全生效——这是 macOS 的规定，不是软件坏了。',
    ],
  },
  accessibility: {
    name: '辅助功能',
    pill: { ok: '已授权', no: '未授权', unknown: '未知' },
    why: 'AI「操作电脑」（替你点按钮、填表单、敲键盘）的前提。不授权时这类操作会被拒绝——绝不会绕过权限乱动你的电脑。',
    btn: '去设置里勾选',
    busy: '已打开系统设置——勾选后回到这里，状态会自动刷新',
    steps: [
      '点「去设置里勾选」，系统会直接打开对应的设置面板。',
      '在「隐私与安全性 → 辅助功能」的列表里找到「坚祥数字助理」，打开右边的开关。',
      '列表里没有它？点列表下方的「＋」号（可能要先点左下角的锁形图标解锁），在弹出的文件窗口里进入「应用程序」文件夹（或「个人～/Applications」），选中「坚祥数字助理」，点「打开」。',
      '回到这里看状态——勾上后会自动变「已授权」（不用重启）。',
    ],
  },
  microphone: {
    name: '麦克风',
    pill: { ok: '已授权', no: '未授权', unknown: '还没问过' },
    why: '「操作录制器」录你的口头讲解、语音听写都要麦克风。未授权时操作录制器无法开始录制。',
    btn: '立即申请',
    busy: '正在等待你在系统弹窗上点「允许」…',
    steps: [
      '点上面的「立即申请」，屏幕会弹出「“坚祥数字助理”想要访问麦克风」的系统询问窗。',
      '点「允许」。点完回到这里，状态会自动变成「已授权」（不用重启）。',
      '没看到弹窗、或刚才点了「不允许」：打开 系统设置 → 隐私与安全性 → 麦克风，找到「坚祥数字助理」，打开右边的开关；列表里没有就用下方的「＋」添加。',
    ],
  },
};

/* ---------- 渲染 ---------- */

// permGuideApply 拉一次状态并决定显示/收起（启动、focus 刷新、申请完成后
// 都走这里）。busy 中的刷新由各按钮完成回调自带，这里跳过防打断交互态。
async function permGuideBoot() {
  let st;
  try { st = await api('/api/status'); } catch (e) { return; /* 状态拉不到就不打扰 */ }
  permGuideApply(st);
}

function permGuideApply(st) {
  const box = $('perm-guide');
  if (!box) return;
  const sp = st && st.sysperms;
  if (!sp || sp.platform !== 'darwin' || permGuideState.busy) { box.classList.add('hidden'); return; }
  const missing = permGuideMissing(sp);
  permGuideState.missing = missing;
  if (!missing.length) { box.classList.add('hidden'); return; }
  // 已忽略同批缺失（后端 dismissed 集合与当前缺失完全一致）→ 不自动弹；
  // 缺失集合变了（新缺一项/少缺一项）→ 再提示一次。手动打开（forceShow）
  // 不受此限。
  if (!permGuideState.forceShow) {
    const dis = sp.dismissed || [];
    const same = missing.length === dis.length && missing.every((k) => dis.includes(k));
    if (same) { box.classList.add('hidden'); return; }
  }
  permGuideRender(box, missing, sp);
}

// permGuideRender 全量重建卡片（无增量交互态需要保留；busy 态由渲染前判断
// 与按钮 disabled 覆盖）。已授权的项折成底部一行小字，不占引导位。系统弹窗
// 只在用户点「立即申请」时触发——启动检测零打扰，引导卡只是「指路 + 按钮」。
function permGuideRender(box, missing, sp) {
  box.classList.remove('hidden');
  const grantedNames = [];
  if (sp.accessibility === true) grantedNames.push('辅助功能');
  if (sp.screenCapture === true) grantedNames.push('屏幕录制');
  if (sp.microphone === true) grantedNames.push('麦克风');
  if (permGuideFolderValue(sp) === 'ok') grantedNames.push('文件夹访问');
  let html = '';
  html += '<div class="pg-head">';
  html += '<b>补几项系统权限，AI 才能正常干活</b>';
  html += '<button type="button" class="pg-close" title="跳过，以后再说">✕</button>';
  html += '</div>';
  html += '<p class="pg-note">macOS 规定：授权必须由你亲手在系统弹窗或系统设置里点「允许」，程序不能代替你点。下面的「立即申请」点了才会弹窗，不点不会弹。</p>';
  html += '<div class="pg-list">';
  for (const key of missing) {
    const c = PERM_GUIDE_COPY[key];
    const val = key === 'folders' ? permGuideFolderValue(sp)
      : key === 'screencapture' ? sp.screenCapture
      : key === 'microphone' ? sp.microphone
      : sp.accessibility;
    const st = val === true ? 'ok' : (val === false ? 'no' : 'unknown');
    html += '<div class="pg-item" data-key="' + key + '">';
    html += '<div class="pg-row"><span class="pg-name">' + esc(c.name) + '</span><span class="pill ' + (st === 'ok' ? 'ok' : st === 'no' ? 'warn' : 'gray') + '">' + esc(c.pill[st]) + '</span></div>';
    html += '<p class="pg-why">' + esc(c.why) + '</p>';
    html += '<div class="pg-actions"><button type="button" class="mc-btn pg-act" data-key="' + key + '">' + esc(c.btn) + '</button></div>';
    html += '<details class="pg-steps"><summary>详细步骤（怎么给）</summary><ol>';
    for (const s of c.steps) html += '<li>' + esc(s) + '</li>';
    html += '</ol></details>';
    html += '</div>';
  }
  html += '</div>';
  html += '<div class="pg-foot">';
  if (missing.length > 1 && missing.some((k) => k !== 'accessibility')) {
    html += '<button type="button" class="mc-btn pg-all">一键申请全部（先文件夹，后屏幕录制与麦克风）</button>';
  }
  html += '<span class="pg-later">跳过也能用——对应功能会在用到时给出指路提示。以后想补：设置 → 常规 → 系统权限。</span>';
  html += '</div>';
  if (grantedNames.length) {
    html += '<p class="pg-done">已授权 ✓：' + esc(grantedNames.join('、')) + '（不用再动）</p>';
  }
  box.innerHTML = html;
  // 收起（✕）：记「忽略当前缺失集合」——同批缺失下次启动不再自动弹；
  // 缺失集合变了才再提示。手动打开的卡同样适用。
  box.querySelector('.pg-close').onclick = () => permGuideDismiss(missing);
  // 逐项申请
  for (const btn of box.querySelectorAll('.pg-act')) {
    btn.onclick = () => permGuideRequestItem(btn.dataset.key, btn);
  }
  const all = box.querySelector('.pg-all');
  if (all) all.onclick = () => permGuideRequestSequence();
}

// permGuideDismiss 跳过：写后端忽略标记并收卡（本次会话内不再自动出现——
// focus 刷新按 dismissed 集合判断同样收起）。
function permGuideDismiss(missing) {
  api('/api/sysperms/guide', { method: 'POST', body: JSON.stringify({ action: 'dismiss', missing }) })
    .catch((e) => { toast('记住「跳过」失败：' + e.message); });
  permGuideState.forceShow = false;
  const box = $('perm-guide');
  if (box) box.classList.add('hidden');
}

/* ---------- 主动申请（触发系统弹窗；只有用户点按钮才走到这里） ---------- */

// permGuideRequestItem 单项申请：按钮进入等待态（文案告诉用户现在该去点
// 系统弹窗），完成/超时后重拉状态刷新（granted→绿勾）。
async function permGuideRequestItem(key, btn) {
  if (permGuideState.busy) return;
  const c = PERM_GUIDE_COPY[key];
  permGuideState.busy = true;
  if (btn) { btn.disabled = true; btn.textContent = c.busy; }
  try {
    if (key === 'accessibility') {
      // 辅助功能弹不出窗：只打开系统设置面板，勾选由用户完成
      await api('/api/sysperms/open', { method: 'POST', body: JSON.stringify({ target: 'accessibility' }) });
      toast('已打开系统设置——在「隐私与安全性 → 辅助功能」里勾选「坚祥数字助理」，回来这里状态会自动刷新');
    } else {
      const target = key === 'folders' ? 'folders' : key === 'screencapture' ? 'screencapture' : 'microphone';
      const r = await api('/api/sysperms/request', { method: 'POST', body: JSON.stringify({ target }) });
      if (target === 'screencapture' && r && r.pending) {
        toast('申请已发起，系统弹窗还开着——处理完回来刷新即可');
      } else if (target === 'screencapture' && r && r.requested && !r.granted) {
        // macOS（尤其新版）经常限制程序唤起屏幕录制弹窗——弹不出来不代表
        // 软件坏了，手动去系统设置开是正路；改完需重启软件生效
        toast('系统没弹窗（macOS 限制了程序唤起这类弹窗）——请手动去 系统设置 → 隐私与安全性 → 屏幕录制 打开「坚祥数字助理」的开关，改完重启一次软件生效');
      } else if (target === 'screencapture') {
        toast('屏幕录制已授权 ✓（截屏功能可能需重启软件一次才生效）');
      } else if (target === 'microphone' && r && r.pending) {
        toast('申请已发起，系统弹窗还开着——处理完回来刷新即可');
      } else if (target === 'microphone' && r && r.requested && !r.granted) {
        toast('麦克风申请被拒——请去 系统设置 → 隐私与安全性 → 麦克风 打开「坚祥数字助理」的开关，回来刷新');
      } else if (target === 'microphone' && r && !r.requested) {
        toast(r.reason || '当前构建发起不了麦克风申请——请手动去系统设置开启');
      } else if (target === 'microphone') {
        toast('麦克风已授权 ✓');
      } else if (target === 'folders' && r && r.results) {
        const vals = Object.values(r.results);
        if (vals.every((v) => v === 'granted')) toast('文件夹访问已就绪 ✓');
        else if (vals.some((v) => v === 'timeout')) toast('有确认窗没人点（超时）——想给的话再点一次「立即申请」');
        else toast('结果已更新——被拒的项可展开「详细步骤」按指路去系统设置打开');
      }
    }
  } catch (e) {
    toast('申请失败：' + e.message);
  }
  permGuideState.busy = false;
  await permGuideBoot(); // 立即重拉：用户点完弹窗授权状态已变
  // 设置页的「系统权限」区块同源刷新（监听 jx:perm-refresh）；引导卡上
  // 仍缺该项时按钮文案复位
  document.dispatchEvent(new CustomEvent('jx:perm-refresh'));
  if (btn && btn.isConnected) { btn.disabled = false; btn.textContent = c.btn; }
}

// permGuideRequestSequence 一键申请：文件夹 →（1 秒间隔）屏幕录制 → 麦克风，
// 顺序触发、绝不并发（弹窗堆叠会吓到人）。辅助功能不在序列里（弹不出窗，
// 卡片步骤引导）。只在用户点「一键申请全部」时走。
async function permGuideRequestSequence() {
  if (permGuideState.busy) return;
  const seq = permGuideState.missing.filter((k) => k === 'folders' || k === 'screencapture' || k === 'microphone');
  for (let i = 0; i < seq.length; i++) {
    if (i > 0) await new Promise((r2) => setTimeout(r2, 1000)); // 步间间隔
    const btn = $('perm-guide') && $('perm-guide').querySelector('.pg-act[data-key="' + seq[i] + '"]');
    await permGuideRequestItem(seq[i], btn);
    if (!$('perm-guide') || $('perm-guide').classList.contains('hidden')) break; // 用户中途跳过
  }
}

/* ---------- focus 实时刷新（用户去系统设置勾完回来即见，无需重启） ---------- */

// permGuideRefreshSoon 节流拉一次状态：只在窗口重新可见/聚焦时（用户从
// 系统设置回来）；busy 中不刷（申请流程自己收尾）。
function permGuideRefreshSoon() {
  if (permGuideState.busy) return;
  const now = Date.now();
  if (now - permGuideLastRefresh < 2000) return;
  permGuideLastRefresh = now;
  permGuideBoot();
}
window.addEventListener('focus', permGuideRefreshSoon);
document.addEventListener('visibilitychange', () => { if (!document.hidden) permGuideRefreshSoon(); });

/* ---------- 对外入口 ---------- */

// permGuideInit 启动检测（app.js boot 调）。
function permGuideInit() { permGuideBoot(); }

// permGuideForceShow 设置页「重新打开权限引导」：忽略 dismissed 显示当前
// 缺失（全授权时 toast 告知没有要补的）。
async function permGuideForceShow() {
  permGuideState.forceShow = true;
  try {
    const st = await api('/api/status');
    const sp = st && st.sysperms;
    if (!sp || sp.platform !== 'darwin') { toast('权限引导仅 macOS 提供'); return; }
    if (!permGuideMissing(sp).length) { toast('权限都齐了，没有要补的项'); permGuideState.forceShow = false; return; }
    permGuideApply(st);
  } catch (e) { toast('读取权限状态失败：' + e.message); permGuideState.forceShow = false; }
}
