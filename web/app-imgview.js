/* app-imgview.js —— 图片预览层：对话里工具调用的图片（工具行里的图片信封缩略图）
 * 点开后全屏看原图。
 *
 * 为什么做在网页里（2026-12-15 老板实测）：此前缩略图是 <a target="_blank">，
 * 手机壳（jx-link）的 WebView 没接管新窗口——target=_blank 会在同一个 WebView
 * 里把应用 UI 整页顶掉。那页上没有关闭按钮，系统返回键也找不到 jxNavBack，
 * 被壳当成「退出」直接退回设备列表，远程连接跟着断了。改成当前页浮一层预览，
 * 关掉就回到对话，远程连接毫发无损（桌面端同样受益：不再另开一个标签页）。
 *
 * 关闭通道（老板口径：点图片／点空白／✕／返回键都能关）：
 *   · 点图片本身、点空白处（整层任意位置）、右上角 ✕ 按钮；
 *   · 键盘 Esc；
 *   · 系统返回键（手机壳调 jxNavBack，那里最先看这一层）与浏览器后退
 *     （窄屏开层时压一层历史哨兵 {jxImgView:1}，与画板同一套做法）。
 */

const IV = { open: false, histPushed: 0 }; // histPushed：窄屏实际压成功的历史层数

function ivBox() { return document.getElementById('imgview'); }

function jxImgViewIsOpen() { return IV.open; }

function jxImgViewOpen(url, alt) {
  const u = String(url || '').trim();
  const box = ivBox();
  if (!u || !box) return;
  const im = document.getElementById('imgview-img');
  im.alt = alt || '图片预览';
  im.src = u;
  IV.open = true;
  if (isNarrow() && IV.histPushed === 0) {
    try { history.pushState({ jxImgView: 1 }, ''); IV.histPushed++; } catch (e) { /* 宿主不许 pushState：降级为纯 UI */ }
  }
  box.classList.remove('hidden');
}

// fromPop=true：这次关闭是历史后退送进来的（栈已退一步），不再退栈
function jxImgViewClose(fromPop) {
  if (!IV.open) return;
  IV.open = false;
  const box = ivBox();
  if (box) box.classList.add('hidden');
  const im = document.getElementById('imgview-img');
  if (im) im.removeAttribute('src'); // 原图不留在内存里
  const n = IV.histPushed;
  IV.histPushed = 0;
  if (n > 0 && !fromPop) {
    backGuardSkipOnce = true; // 程序性退栈：返回键守卫跳过这次 popstate（别把左栏带出来）
    history.go(-n);
  }
}

// 浏览器后退（宽屏没有守卫、窄屏守卫已由 jxNavBack 关掉时会先走到这里）：退到哨兵外＝关层
window.addEventListener('popstate', (e) => {
  const d = (e.state && e.state.jxImgView) || 0;
  if (!IV.open) { IV.histPushed = 0; return; }
  if (d === 0) jxImgViewClose(true);
});

// 点缩略图 → 预览层（普通点击全拦下；Ctrl/⌘/中键等「新标签打开」的默认行为放行）。
// 捕获阶段监听：先于页面上任何可能吞掉事件的点击处理拿到这一次点击，壳的 WebView
// 因此绝不会去走 target=_blank 的默认导航（那正是把应用 UI 顶掉的老路）
document.addEventListener('click', (e) => {
  const a = e.target.closest && e.target.closest('.tc-imgs a');
  if (!a || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || e.button !== 0) return;
  e.preventDefault();
  e.stopPropagation(); // 免得同一个点击再被下层当普通点击处理
  const im = a.querySelector('img');
  const src = (im && (im.currentSrc || im.getAttribute('src'))) || '';
  const alt = im ? im.alt : '';
  if (src) { jxImgViewOpen(src, alt); return; }
  // 远程模式缩略图还没 blob 化完成时点了：按附件路径补取
  const att = a.getAttribute('data-att') || '';
  if (att && window.JX_REMOTE && typeof JX_REMOTE.assetURL === 'function') {
    JX_REMOTE.assetURL(att).then((u) => jxImgViewOpen(u, alt), () => jxImgViewOpen(att, alt));
    return;
  }
  if (a.href) jxImgViewOpen(a.href, alt);
}, true);

// 预览层：点任意处（图片 / 空白 / ✕）都关闭
(function bindImgView() {
  const box = ivBox();
  if (!box) return;
  box.addEventListener('click', (e) => {
    e.preventDefault();
    e.stopPropagation();
    jxImgViewClose(false);
  });
  // Esc 关层（捕获阶段：抢在其它 Esc 处理之前）
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape' || !IV.open) return;
    e.preventDefault();
    e.stopPropagation();
    jxImgViewClose(false);
  }, true);
})();
