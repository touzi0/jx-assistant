/* 当前被 AI 按住的键：右下角提示浮层 + 一键释放 + 团子气泡（keyheld.go 的前端半边）。
 *
 * 数据入口两条：
 *   ① /api/events 全局事件流的 keyboard_held 事件（app-chat.js handleGlobalEvent 转发
 *      到 KeyHeld.onEvent）——后端键账本变化时广播，正常路径；
 *   ② 20 秒兜底轮询 GET /api/keyboard/held——SSE 断连重连窗口里广播会丢（无回放），
 *      慢轮询把状态拉回来（与 approvals 兜底同一思路）。
 * 显示纪律（老板口径「平时不显示」）：只有 AI 的键（source != "user"）按住超 2 秒
 * 且没有桌面调用正在进行（busy=true 是 AI 正常操作态，不算卡）才浮出。
 * 团子（组件 tuanzi-guide）：装着就有 window.TuanziGuide.say——显示态首次出现时
 * 让团子冒一条气泡（带 8 秒冷却防抖）；没装团子就不冒，浮层本身自带释放按钮。
 */
(function () {
  'use strict';

  const SHOW_AFTER_MS = 2000;   // 按住超过 2 秒才浮出
  const POLL_FALLBACK_MS = 20000; // SSE 断连兜底轮询
  const TZ_SAY_COOLDOWN_MS = 8000; // 团子气泡冷却（防键集合抖动时连环叫）

  const state = { keys: [], busy: false, lastTzSay: 0, timer: 0 };

  /* ---------- 判定与文案 ---------- */

  // AI 的键：user = 钩子确证的物理按下（真实按键，不是 AI 的——不报）。
  const aiKeys = () => state.keys.filter(k => k.source !== 'user');

  // 是否该显示：有 AI 的键按住超阈值，且没有桌面调用正在进行。
  const shouldShow = () =>
    !state.busy && aiKeys().some(k => heldMs(k) >= SHOW_AFTER_MS);

  // heldMS 是后端查询时刻的值：拿 sinceMS 在前端续算（事件间隔里秒数要自己走）。
  const heldMs = (k) => Math.max(0, Date.now() - (k.sinceMS || 0));

  const keyText = () => {
    const ks = aiKeys();
    if (!ks.length) return '';
    if (ks.length === 1) return ks[0].key + '（' + fmtDur(heldMs(ks[0])) + '）';
    return ks[0].key + ' 等 ' + ks.length + ' 个键（最长 ' + fmtDur(Math.max(...ks.map(heldMs))) + '）';
  };

  const fmtDur = (ms) => {
    const s = Math.floor(ms / 1000);
    return s < 60 ? s + ' 秒' : Math.floor(s / 60) + ' 分 ' + (s % 60) + ' 秒';
  };

  // 来源行：能归因就说清「谁在按」（老板要的「为什么按着」）。
  const srcText = () => {
    const ks = aiKeys();
    if (!ks.length) return '';
    const k = ks[0];
    if (k.connector && k.sessionTitle) return '来源：' + k.connector + ' · 「' + k.sessionTitle + '」' + (k.tool ? ' · ' + k.tool : '');
    if (k.connector && k.tool) return '来源：' + k.connector + ' · ' + k.tool;
    if (k.source === 'injected') return '来源：外部程序注入的按键（非本助理）';
    return '来源未知（可能是 AI 操作电脑留下的）';
  };

  /* ---------- 渲染 ---------- */

  const el = () => {
    let n = document.getElementById('kh-toast');
    if (!n) {
      n = document.createElement('div');
      n.id = 'kh-toast';
      n.className = 'kh-toast hidden';
      n.innerHTML =
        '<div class="kh-head"><span class="kh-icon">⚠</span><span id="kh-text"></span></div>' +
        '<div class="kh-src" id="kh-src"></div>' +
        '<button type="button" class="kh-btn" id="kh-release">一键全部释放</button>';
      document.body.appendChild(n);
      document.getElementById('kh-release').addEventListener('click', releaseAll);
    }
    return n;
  };

  const render = () => {
    if (!shouldShow()) {
      const n = document.getElementById('kh-toast');
      if (n) n.classList.add('hidden');
      stopTick();
      return;
    }
    const n = el();
    document.getElementById('kh-text').textContent = '当前 AI 正按着 ' + keyText();
    document.getElementById('kh-src').textContent = srcText();
    n.classList.remove('hidden');
    startTick();
    tzSay();
  };

  // 秒数每秒续走（浮层时长文案），事件不来也不僵死。
  const startTick = () => {
    if (state.timer) return;
    state.timer = setInterval(() => {
      if (!shouldShow()) { render(); return; } // 键抬了/全释放了：收浮层
      const t = document.getElementById('kh-text');
      if (t) t.textContent = '当前 AI 正按着 ' + keyText();
    }, 1000);
  };
  const stopTick = () => {
    if (state.timer) { clearInterval(state.timer); state.timer = 0; }
  };

  // 团子冒泡：显示态出现时说一次（冷却防抖）。团子没装/没暴露接口就安静跳过。
  const tzSay = () => {
    const tz = window.TuanziGuide;
    if (!tz || typeof tz.say !== 'function') return;
    if (Date.now() - state.lastTzSay < TZ_SAY_COOLDOWN_MS) return;
    state.lastTzSay = Date.now();
    try { tz.say('AI 正按着' + keyText() + '，点我可以一键释放～'); } catch (e) { /* 团子接口坏了不连坐 */ }
  };

  /* ---------- 动作 ---------- */

  const releaseAll = async () => {
    const btn = document.getElementById('kh-release');
    if (btn) { btn.disabled = true; btn.textContent = '释放中…'; }
    try {
      await fetch('/api/keyboard/release', { method: 'POST' });
      // 状态以广播为准（释放后后端广播空 keys）；这里不抢着收浮层——
      // 万一释放失败，浮层还在，用户能看到键没被放掉。
    } catch (e) {
      console.warn('[键状态] 一键释放请求失败', e);
    } finally {
      if (btn) { btn.disabled = false; btn.textContent = '一键全部释放'; }
    }
  };
  window.KeyHeldRelease = releaseAll; // 团子右键菜单 / 控制台兜底入口

  /* ---------- 入口 ---------- */

  window.KeyHeld = {
    onEvent(data) {
      if (!data || !Array.isArray(data.keys)) return;
      const before = aiKeys().map(k => k.key).join(',');
      state.keys = data.keys;
      state.busy = !!data.busy;
      render();
      // 键集合有增减时团子才有新话可说（时长增长不算——冷却已在 tzSay 内）
      if (before !== aiKeys().map(k => k.key).join(',')) state.lastTzSay = 0;
    },
    // 兜底轮询结果与事件同形：直接复用 onEvent。
    async poll() {
      try {
        const r = await fetch('/api/keyboard/held');
        if (!r.ok) return;
        window.KeyHeld.onEvent(await r.json());
      } catch (e) { /* 断网/SSE 同断：下个周期再试 */ }
    },
  };

  setInterval(window.KeyHeld.poll, POLL_FALLBACK_MS);
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', window.KeyHeld.poll);
  } else {
    window.KeyHeld.poll(); // 首屏拉一次：SSE 还没连上时浮层状态先对齐
  }
})();
