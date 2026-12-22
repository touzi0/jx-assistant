/* 组件：企业技能库 / AI 标准流程（市场）—— 浏览器半边。
 *
 * 原本体 web/app-market.js 的市场部分与 index.html 里的三块硬编码
 * （侧栏按钮 / #market-view 视图 / 上传弹层）整体迁入本组件：后端
 * （market.go 的 /api/market*）保留在主程序，入口与页面由组件掌管——
 * 不需要的人关掉开关或摘除 组件/skill-market/ 目录，侧栏入口、市场页、
 * 设置里的服务器地址一并消失，主程序其余功能不受影响。
 *
 * 机制：cx.js 注入本脚本 → CX.register 注册 → init 建界面（按钮 append 进
 * .foot-grid、视图插在 #main 顶栏后、弹层挂 body 尾），dispose 完整撤销
 * （关视图、清定时器与监听、删 DOM 与 window 接口、注销设置区）。
 * 技能/组件/插件/MCP 四 tab + 搜索 + 一键安装/更新/卸载；装/卸后调
 * CX.refresh() 热加载/热卸载组件，不刷新页面。样式在 client.css（mk-*）。
 * 上传（先装后传）覆盖技能/组件/插件/MCP 四类：本机已装清单里选一个 → 后端从
 * 安装目录现场打包（组件/插件剔除运行时产物）→ 转发市场服务器 /api/market/
 * publish；服务端开审核时弹「等待管理员审核」文案（message 服务器下发）。
 * MCP 的「已装」= 设置 · MCP 里的连接器（后端现场打成 mcp.json 包）。
 *
 * 更新申请（2026-12「人人可发布更新」，服务端 jxai-server 同步改造）：别人发布的条目
 * 本机装好、改好之后，卡片上多一个「提交更新」——与本人条目的「更新发布」共用上传
 * 弹层与 /api/market/publish 端点，只多传 base（基于的市场版本）与 message（更新说明，
 * 申请必填）；是直发还是转成更新申请由服务端按真实身份分流（用户名+设备双因子判
 * 创建者），响应里的 request / pending / message 原样转达。「我的申请」页签列出本人
 * 提交过的申请（GET /api/market/view 的 requests，服务端 /api/market/requests 透传），
 * 审核结果另走市场通知。 */
(function () {
  if (!window.CX) return;

  const ID = 'skill-market';

  /* 运行期状态（对应原 app-market.js 的模块级变量） */
  let mkData = null;        // GET /api/market 的最近一次结果
  let mkTab = 'skill';      // 当前 tab：skill | component | plugin | mcp
  let mkLoading = false;    // 清单在途（防抖动重复渲染）
  let mkAutoTimer = 0;      // 市场页开着时的 60s 静默复查
  let btnEl = null, btnEntry = null, viewEl = null, modalEl = null; // 本组件注入的节点（btnEntry＝插槽条目句柄）
  let legacyHost = false;  // 老前端硬编码形态（组件化之前的产品）：按钮/视图是 index.html 硬编码的，本组件整体让位
  const docKeys = [];       // document keydown 监听（dispose 逐个解绑）

  /* ---------- 小工具（$ / esc 自带，api / confirmCenter / openSettings 用主程序全局） ---------- */

  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s == null ? '' : s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));
  const addDocKey = (fn) => { document.addEventListener('keydown', fn); docKeys.push(fn); };

  /* ---------- DOM 注入（HTML 原样来自原 index.html，id/class 不变） ---------- */

  function injectDOM() {
    // 侧栏入口：向底部插槽申请一个条目（order 2，排在回收站 1 之上；组件注入
    // 先后由资产加载竞速决定，位置只认插槽的序号排序）。骨架、排序、电脑竖排 /
    // 手机三列网格全归插槽——见 app-core.js 的 JX.slot 与 AGENT.md「界面插槽」
    btnEntry = (window.JX && JX.slot) ? JX.slot('sidebar.foot').add({
      key: 'skill-market', id: 'btn-market', order: 2, owner: '组件 skill-market',
      title: '企业技能库 / AI 标准流程：安装/更新 技能、组件与插件',
      label: '企业技能库 / AI 标准流程',
      icon: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M5 7h14l-1.2 12a1.5 1.5 0 0 1-1.5 1.4H7.7A1.5 1.5 0 0 1 6.2 19z"/><path d="M8.5 10V6a3.5 3.5 0 0 1 7 0v4"/></svg>',
    }) : null;
    if (btnEntry) {
      btnEl = btnEntry.el;
    } else {
      // 旧 engine 没有插槽（组件块先于 engine 静默换装生效的窗口期：用户还没
      // 重启）。先辨形态（与 sites-platform 同一套，细节见它那边注释）：
      // · 老前端硬编码形态——index.html 自带 btn-market 与 #market-view，再注入
      //   就是重复条目（id 撞车、入口翻倍），整体让位，重启到新 engine 自动归位；
      // · 中间形态（有 #foot-apps、无插槽）——退回旧版直接注入，入口不因时序
      //   消失（2026-11-06 客户事故的症状）。重注入先清自己上次的按钮；容器
      //   认准 #foot-apps，不兜底 .foot-grid（那是硬编码按钮的家）。
      if (document.getElementById('btn-market')) { legacyHost = true; return; }
      const grid = document.getElementById('foot-apps');
      if (!grid) return;
      grid.querySelector('[data-cx-mount="' + ID + '"]')?.remove();
      btnEl = document.createElement('button');
      btnEl.id = 'btn-market';
      btnEl.dataset.cxMount = ID;
      btnEl.className = 'foot-btn';
      btnEl.dataset.order = '10';
      btnEl.title = '企业技能库 / AI 标准流程：安装/更新 技能、组件与插件';
      btnEl.innerHTML =
        '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M5 7h14l-1.2 12a1.5 1.5 0 0 1-1.5 1.4H7.7A1.5 1.5 0 0 1 6.2 19z"/><path d="M8.5 10V6a3.5 3.5 0 0 1 7 0v4"/></svg>' +
        '<span class="foot-btn-label">企业技能库 / AI 标准流程</span>';
      grid.appendChild(btnEl);
      [...grid.children]
        .sort((a, b) => (parseFloat(a.dataset.order || 50) - parseFloat(b.dataset.order || 50)))
        .forEach((el) => grid.appendChild(el));
    }
    // 市场视图：#main 顶栏之后（与原 index.html 同位；.hidden 全局类控制显隐）
    const main = $('main');
    const topbar = $('topbar');
    if (main && topbar) {
      viewEl = document.createElement('div');
      viewEl.id = 'market-view';
      viewEl.className = 'hidden';
      viewEl.innerHTML =
        '<div class="mk-head">' +
        '<div class="mk-title">' +
        '<h2>企业技能库 / AI 标准流程</h2>' +
        '<span id="mk-server" class="mk-server" title="企业技能库 / AI 标准流程 / 企业小程序地址（设置 · 网络访问 可改）"></span>' +
        '</div>' +
        '<input id="mk-search" type="search" placeholder="搜索名称 / 描述 / 标签…" autocomplete="off" spellcheck="false">' +
        '<button id="mk-refresh" class="mk-icon-btn" title="刷新清单">' +
        '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 1 1-2.64-6.36M21 3v6h-6"/></svg>' +
        '</button>' +
        '</div>' +
        '<div class="mk-tabs">' +
        '<button data-mk-tab="skill" class="mk-tab active">AI 标准流程/技能</button>' +
        '<button data-mk-tab="component" class="mk-tab">标准组件</button>' +
        '<button data-mk-tab="plugin" class="mk-tab">兼容插件</button>' +
        '<button data-mk-tab="mcp" class="mk-tab">MCP</button>' +
        '<button data-mk-tab="requests" class="mk-tab" title="我提交过的技能/组件/插件更新申请">我的申请<span id="mk-req-count" class="mk-badge hidden"></span></button>' +
        '<span class="mk-tabs-rest">' +
        '<span id="mk-count"></span>' +
        '<button id="mk-upload-btn" class="mk-act hidden" title="把一个已安装的用户技能发布到市场服务器（先装后传）">＋ 上传技能</button>' +
        '<button id="mk-ext-market" class="mk-link hidden">管理外部 Claude 市场</button>' +
        '</span>' +
        '</div>' +
        '<div id="mk-list" class="mk-list"></div>';
      main.insertBefore(viewEl, topbar.nextSibling);
    }
    // 上传弹层：modal 是 fixed 全屏遮罩，挂 body 尾即可。标题/说明/ID 标签带
    // id，打开时按类型（技能/组件/插件）改写——三类共用这一个弹层
    modalEl = document.createElement('div');
    modalEl.id = 'mk-upload-modal';
    modalEl.className = 'modal hidden';
    modalEl.innerHTML =
      '<div class="modal-card mku-card">' +
      '<h3 id="mku-title">上传技能到市场</h3>' +
      '<p id="mku-sub" class="mku-sub"></p>' +
      '<div id="mku-skills" class="mku-skills"></div>' +
      '<div class="mku-meta">' +
      '<label><span id="mku-id-label">技能 ID</span> <span class="mku-req">必填</span>' +
      '<input id="mku-id" placeholder="英文短名，如 wechat-chat-ops" autocomplete="off" spellcheck="false">' +
      '</label>' +
      '<label>显示名称 <span class="mku-opt">中文为主</span>' +
      '<input id="mku-name" placeholder="市场上与清单里显示的名字" autocomplete="off">' +
      '</label>' +
      '<label>版本' +
      '<input id="mku-version" placeholder="如 1.0.0" autocomplete="off" spellcheck="false">' +
      '</label>' +
      '<label>标签 <span class="mku-opt">逗号分隔</span>' +
      '<input id="mku-tags" placeholder="如 办公, 自动化" autocomplete="off">' +
      '</label>' +
      '<label class="mku-wide">描述' +
      '<input id="mku-desc" placeholder="一句话说明它做什么（显示在市场的卡片上，上限 1024 字）" autocomplete="off">' +
      '</label>' +
      '<label class="mku-wide">更新说明 <span id="mku-msg-req" class="mku-req hidden">必填</span> <span class="mku-opt" id="mku-msg-opt">这一版改了什么；批准后显示在卡片上</span>' +
      '<textarea id="mku-msg" rows="2" placeholder="如：修复了导出 Excel 表头错位；新增按批次号查询"></textarea>' +
      '</label>' +
      '</div>' +
      '<div id="mku-status" class="mku-status"></div>' +
      '<div class="modal-actions">' +
      '<button id="mku-clear">清空</button>' +
      '<span class="spacer"></span>' +
      '<button id="mku-cancel">取消</button>' +
      '<button id="mku-submit" class="accent" disabled>发布到市场</button>' +
      '</div>' +
      '</div>';
    document.body.appendChild(modalEl);
  }

  /* ---------- 视图开关（body.market-mode 占领主区；与企业小程序互斥） ---------- */

  function marketOpen() {
    return document.body.classList.contains('market-mode');
  }

  function setMarketView(on) {
    // 市场与企业小程序都是主区整页，互斥（sites-platform 组件可能不在场，先探）
    if (on && typeof sitesViewOpen === 'function' && sitesViewOpen() && typeof closeSites === 'function') closeSites();
    document.body.classList.toggle('market-mode', on);
    if (viewEl) viewEl.classList.toggle('hidden', !on); // .hidden 是全局 display:none!important，必须跟着切
    if (btnEl) btnEl.classList.toggle('active', on);
    if (!on) mkuClose(); // 离开市场视图时收起上传技能弹层（上传中不关）
    if (on) {
      // 进市场页就绕过 60s 缓存拉一次最新清单（管理页下架后要尽快消失），
      // 再每 60 秒静默复查一次——市场页开着很久也不会一直显示旧条目
      loadMarket(true);
      startMarketAuto();
    } else {
      stopMarketAuto();
    }
  }

  /* 市场页开着时的自动复查（60 秒，静默：不闪「正在刷新」、不清已渲染的列表） */
  function startMarketAuto() {
    stopMarketAuto();
    mkAutoTimer = setInterval(() => {
      if (!marketOpen() || document.hidden) return;
      loadMarket(true, true);
    }, 60 * 1000);
  }
  function stopMarketAuto() {
    if (mkAutoTimer) { clearInterval(mkAutoTimer); mkAutoTimer = 0; }
  }

  function toggleMarket() {
    if (marketOpen()) closeMarket();
    else openMarket();
  }

  function openMarket() {
    if (typeof narrowClosePanels === 'function') narrowClosePanels(); // 窄屏：从侧栏浮层点进市场页即收起浮层（与进设置/选中会话同一套）
    setMarketView(true);
    const search = $('mk-search');
    if (search) setTimeout(() => search.focus(), 60);
  }

  function closeMarket() { setMarketView(false); }

  /* ---------- 数据加载与渲染 ---------- */

  async function loadMarket(force, silent) {
    const list = $('mk-list');
    if (!list) return;
    if (mkLoading) return;
    mkLoading = true;
    if (!silent) {
      if (force && mkData) list.innerHTML = '<div class="mk-hint">正在刷新清单…</div>';
      else if (!mkData) list.innerHTML = '<div class="mk-hint">正在加载…</div>';
    }
    try {
      mkData = await api('/api/market' + (force ? '?refresh=1' : ''));
    } catch (e) {
      if (silent) { mkLoading = false; return; } // 静默复查失败：保留现有列表，下一轮再试
      mkData = null;
      mkLoading = false;
      renderMarketState(esc('市场读取失败：' + e.message));
      return;
    }
    mkLoading = false;
    renderMarket();
  }

  // renderMarketState 收 HTML 片段（调用方负责转义服务端/异常文本）
  function renderMarketState(html) {
    const list = $('mk-list');
    if (list) list.innerHTML = '<div class="mk-hint">' + html + '</div>';
    const count = $('mk-count');
    if (count) count.textContent = '';
  }

  function renderMarket() {
    // 「＋ 上传」四类都有（技能/组件/插件/MCP 共用先装后传链路）；按钮文字跟 tab 走
    const ubtn = $('mk-upload-btn');
    const typeLabel = { skill: '技能', component: '组件', plugin: '插件', mcp: 'MCP 连接器' }[mkTab];
    if (ubtn) {
      const show = !!typeLabel;
      ubtn.classList.toggle('hidden', !show);
      if (show) {
        ubtn.textContent = '＋ 上传' + typeLabel;
        ubtn.title = '把一个本机已安装的' + typeLabel + '发布到市场服务器（先装后传）';
      }
    }
    if (!mkData) return renderMarketState('清单为空');
    // 「我的申请」页签角标：待审核条数（审核结果另有市场通知，角标只是进门时一眼可见）
    const badge = $('mk-req-count');
    if (badge) {
      const pending = (mkData.requests || []).filter((r) => r.status === 'pending').length;
      badge.textContent = pending ? String(pending) : '';
      badge.classList.toggle('hidden', !pending);
    }
    const server = $('mk-server');
    if (server) {
      server.textContent = mkData.configured ? (mkData.name || mkData.url || '已配置') : '未配置';
      server.classList.toggle('off', !mkData.configured);
    }
    const ext = $('mk-ext-market');
    if (ext) ext.classList.toggle('hidden', mkTab !== 'plugin');
    if (!mkData.configured) { renderUnconfigured(); return; }
    if (mkData.error) {
      renderMarketState(esc(mkData.error) + '（<span class="mk-link" id="mk-retry">重试</span> 或到 设置 · 网络访问 检查市场地址）');
      const retry = $('mk-retry');
      if (retry) retry.onclick = () => loadMarket(true);
      return;
    }
    renderTab();
  }

  function renderUnconfigured() {
    const list = $('mk-list');
    if (!list) return;
    const sug = mkData.suggested || '';
    list.innerHTML =
      '<div class="mk-hint">还没配置企业技能库 / AI 标准流程 / 企业小程序地址。两者由同一台 jxai-server 提供（部署一次，技能/组件/插件装这一处）。' +
      (sug
        ? '<br>检测到远程接入网关，推荐直接用同一台服务器：' +
        '<div class="mk-suggest"><code>' + esc(sug) + '</code></div>' +
        '<div class="mk-suggest-acts"><button id="mk-use-suggested" class="mk-act">填入此地址</button>' +
        '<button id="mk-go-settings" class="mk-act ghost">手动设置</button></div>'
        : '<br>到 设置 · 网络访问 · 企业技能库 / AI 标准流程 的服务器地址里填（如 https://jxaizz.com:2227）。' +
        '<div class="mk-suggest-acts"><button id="mk-go-settings" class="mk-act">去设置</button></div>') +
      '</div>';
    const use = $('mk-use-suggested');
    if (use) use.onclick = async () => {
      use.disabled = true; use.textContent = '保存中…';
      try {
        await api('/api/config', { method: 'POST', body: JSON.stringify({ marketURL: sug }) });
        mkData = null;
        await loadMarket(true);
      } catch (e) { alert('保存失败：' + e.message); use.disabled = false; use.textContent = '填入此地址'; }
    };
    const go = $('mk-go-settings');
    if (go) go.onclick = () => { if (typeof openSettings === 'function') openSettings('network'); };
  }

  function entriesOfTab(tab) {
    if (!mkData) return [];
    if (tab === 'skill') return mkData.skills || [];
    if (tab === 'component') return mkData.components || [];
    if (tab === 'mcp') return mkData.mcps || [];
    return mkData.plugins || [];
  }

  function renderTab() {
    const list = $('mk-list');
    if (!list) return;
    if (mkTab === 'requests') return renderRequests();
    const q = ($('mk-search').value || '').trim().toLowerCase();
    const all = entriesOfTab(mkTab);
    const items = q
      ? all.filter((e) => {
        const hay = ((e.name || '') + ' ' + (e.id || '') + ' ' + (e.description || '') + ' ' + (e.tags || []).join(' ')).toLowerCase();
        return hay.includes(q);
      })
    : all;
    const count = $('mk-count');
    if (count) count.textContent = q ? (all.length ? `匹配 ${items.length}/${all.length} 项` : '') : (all.length ? `共 ${all.length} 项` : '');
    if (!all.length) {
      list.innerHTML = '<div class="mk-hint">' + ({
        skill: '市场里还没有技能。让服务器管理员用 jxai-server publish 发布（或检查市场地址）。',
        component: '市场里还没有组件。',
        plugin: '市场里还没有插件。也可以添加外部 Claude Code 插件市场（右上角入口）。',
        mcp: '市场里还没有 MCP 连接器。点右上角「＋ 上传 MCP 连接器」把本机已装好的连接器发上来（也可以由管理员在服务端管理页 /admin 或 CLI 发布）。',
      })[mkTab] + '</div>';
      return;
    }
    if (!items.length) {
      list.innerHTML = '<div class="mk-hint">没有匹配「' + esc(q) + '」的条目</div>';
      return;
    }
    list.innerHTML = '';
    for (const e of items) list.appendChild(mkCard(e));
  }

  // renderRequests 「我的申请」页签：本人提交过的更新申请（服务端记录，只展示——撤回本期不做）。
  // status ∈ pending / approved / rejected / merged / superseded（服务端 jxai-server 定义）。
  const REQ_STATUS = {
    pending: ['待审核', 'pending'],
    approved: ['已发布', 'ok'],
    rejected: ['已拒绝', 'err'],
    merged: ['已合并', 'ok'],
    superseded: ['已失效', ''],
  };
  const REQ_TYPE = { skill: '技能', component: '组件', plugin: '插件', mcp: 'MCP' };

  function fmtTime(s) {
    if (!s) return '';
    const d = new Date(s);
    if (isNaN(d.getTime())) return String(s);
    return d.toLocaleDateString('zh-CN') + ' ' + d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
  }

  function renderRequests() {
    const list = $('mk-list');
    if (!list) return;
    const reqs = (mkData && mkData.requests) || [];
    const count = $('mk-count');
    if (count) count.textContent = reqs.length ? `共 ${reqs.length} 条` : '';
    if (!reqs.length) {
      list.innerHTML = '<div class="mk-hint">还没有提交过更新申请。<br>装了别人发布的技能 / 组件 / 插件、在自己电脑上改好之后，到对应卡片点「提交更新」：管理员审核通过就发布成新版本（基于谁的版本、谁提交的，服务端都有记录）。</div>';
      return;
    }
    list.innerHTML = '';
    for (const r of reqs) {
      const [stLabel, stKind] = REQ_STATUS[r.status] || [r.status || '未知', ''];
      const row = document.createElement('div');
      row.className = 'mk-req';
      // 结论行：拒绝给理由；已发布/已合并给结果版本；待审核给「等管理员审核」
      let verdict = '';
      if (r.status === 'rejected') verdict = r.reason ? '理由：' + r.reason : '管理员未填理由';
      else if (r.status === 'approved' || r.status === 'merged') verdict = r.resultingVersion ? '已发布为 v' + r.resultingVersion : '';
      else if (r.status === 'pending') verdict = '等管理员审核，结果会通知你';
      else if (r.status === 'superseded') verdict = r.reason || '市场条目已另有更新，这条申请作废';
      row.innerHTML =
        '<div class="mk-req-main"><b>' + esc(r.name || r.item || '?') + '</b>' +
        '<span class="mk-req-id">' + esc(REQ_TYPE[r.type] || r.type || '') + (r.item ? ' · ' + esc(r.item) : '') + '</span>' +
        '<span class="mk-req-ver">' + (r.baseVersion ? 'v' + esc(r.baseVersion) + ' → ' : '') + 'v' + esc(r.proposedVersion || '?') + '</span></div>' +
        (r.message ? '<div class="mk-req-sub">' + esc(r.message) + '</div>' : '') +
        '<div class="mk-req-foot"><span class="mk-req-status ' + stKind + '">' + esc(stLabel) + '</span>' +
        '<span class="mk-req-verdict">' + esc(verdict) + '</span>' +
        '<span class="mk-req-time" title="' + esc(fmtTime(r.reviewedAt || r.createdAt)) + '">' + esc(fmtTime(r.createdAt)) + (r.reviewedAt ? ' · 审于 ' + esc(fmtTime(r.reviewedAt)) : '') + '</span></div>';
      list.appendChild(row);
    }
  }

  function mkCard(e) {
    const card = document.createElement('div');
    card.className = 'mk-card' + (e.installed ? ' installed' : '');
    const tags = (e.tags || []).slice(0, 4)
      .map((t) => `<span class="mk-tag">${esc(t)}</span>`).join('');
    // 更新说明 / 最近贡献：服务端 2026-12 起随清单下发（老服务器没有）；贡献者与归属
    // 相同时不重复显示
    const contrib = (e.publishedBy && e.publishedBy !== e.owner) ? `<div class="mk-contrib">最近贡献：${esc(e.publishedBy)}</div>` : '';
    const changelog = e.changelog ? `<div class="mk-changelog" title="${esc(e.changelog)}">${esc(e.changelog)}</div>` : '';
    card.innerHTML =
      `<div class="mk-card-head"><b title="${esc(e.id)}">${esc(e.name || e.id)}</b>` +
      `<span class="mk-ver" title="${esc(e.id)}">v${esc(e.version || '?')}</span></div>` +
      `<p class="mk-desc">${esc(e.description || '')}</p>` +
      (tags ? `<div class="mk-tags">${tags}</div>` : '') +
      contrib + changelog +
      `<div class="mk-card-foot"></div>`;
    const foot = card.querySelector('.mk-card-foot');

    const typeLabel = { skill: '技能', component: '组件', plugin: '插件', mcp: 'MCP 连接器' }[mkTab];
    if (e.builtin) {
      // 内置组件（随包分发）：市场不给安装/卸载——它随程序静默更新升级，
      // 要停用去 设置 → 组件 关开关。这里只提示归属，避免用户点到报错。
      const st = document.createElement('span');
      st.className = 'mk-installed';
      st.textContent = '内置（随程序更新）';
      foot.appendChild(st);
    } else if (e.installed) {
      // 清单版本低于本机（服务端回滚/撤回了某一版）时按钮叫「回退」，让用户知道不是升
      const st = document.createElement('span');
      st.className = 'mk-installed';
      st.textContent = e.update
        ? `已装 v${e.installedVersion || '?'}（${e.downgrade ? '市场已回退' : '有新版'}）`
        : `已安装 v${e.installedVersion || e.version}`;
      foot.appendChild(st);
      if (e.update) foot.appendChild(mkAction(e.downgrade ? '回退' : '更新', e, 'install'));
      foot.appendChild(mkAction('卸载', e, 'uninstall'));
    } else {
      foot.appendChild(mkAction(`安装${typeLabel === '插件' ? '' : typeLabel}`, e, 'install'));
    }
    // 发布者管理（只能管自己发的）：条目 owner 与本机「发布者姓名」一致时，
    // 多出「更新发布 / 删除」——更新=同 id 发新版本，删除=从市场下架。
    // 别人发布的条目、本机已装：多出「提交更新」（更新申请，管理员审核后发布）。
    const me = (mkData && mkData.me && mkData.me.name) || '';
    if (me && e.owner && e.owner === me) {
      foot.appendChild(mkPublishAction('更新发布', e, 'republish'));
      foot.appendChild(mkPublishAction('删除', e, 'unpublish'));
    } else if (e.canRequest) {
      foot.appendChild(mkPublishAction('提交更新', e, 'request'));
    }
    return card;
  }

  // mkAction 一张卡上的操作按钮（安装/更新/卸载），动作完成后整页重拉 + 组件热刷新。
  function mkAction(label, e, action) {
    const btn = document.createElement('button');
    btn.className = 'mk-act' + (action === 'uninstall' ? ' ghost' : '');
    btn.textContent = label;
    btn.onclick = async () => {
      if (action === 'uninstall') {
        const ok = await confirmCenter(`卸载${e.installed ? '「' + (e.name || e.id) + '」' : ''}？本地文件与设置将一并删除。`);
        if (!ok) return;
      }
      btn.disabled = true;
      // MCP 带文件包（设计软件桥）要落代码 + 建环境 + 装依赖，分钟级，按钮上说清楚
      btn.textContent = action === 'install'
        ? (mkTab === 'mcp' ? '安装中…（下载 + 建环境 + 装依赖，可能要几分钟）' : '安装中…')
        : '卸载中…';
      try {
        const res = await api('/api/market/' + action, {
          method: 'POST',
          body: JSON.stringify({ type: mkTab, id: e.id }),
        });
        // 带文件的 MCP 包装完有后续步骤（如 Blender 端装插件后点 Connect），装完就告诉用户
        const tips = res && Array.isArray(res.notes) ? res.notes : [];
        if (action === 'install' && tips.length) {
          alert('「' + (e.name || e.id) + '」安装完成。后续步骤：\n\n' + tips.join('\n'));
        }
        if (mkTab === 'component' && window.CX && CX.refresh) {
          try { await CX.refresh(); } catch (err) { console.warn('[市场] 组件热刷新失败', err); }
        }
        mkData = null;           // 让 loadMarket 走真拉取（后端清单缓存也会被绕开与否不影响正确性）
        await loadMarket(true);
      } catch (err) {
        alert((action === 'install' ? '安装失败：' : '卸载失败：') + err.message);
        btn.disabled = false;
        btn.textContent = label;
      }
    };
    return btn;
  }

  // mkPublishAction 卡片上的「更新发布 / 提交更新 / 删除」（本人条目显示前两个，别人条目
  // 已装时显示「提交更新」）：更新=同 id 发新版本（复用上传弹层、预填该条目元信息；包体
  // 取自本机已装技能）；提交更新=同 id 提更新申请（弹层多一个必填的更新说明）；删除=下架
  // （进服务端回收站，管理员可恢复；归属校验在服务端做）。
  function mkPublishAction(label, e, action) {
    const btn = document.createElement('button');
    btn.className = 'mk-act' + (action === 'unpublish' ? ' ghost' : '');
    btn.textContent = label;
    btn.title = action === 'request' ? '把自己电脑上改好的这一版提交给管理员审核，通过后发布成新版本' : '';
    btn.onclick = async () => {
      if (action === 'republish') { mkuOpenForEdit(e); return; }
      if (action === 'request') { mkuOpenForRequest(e); return; }
      const ok = await confirmCenter('从市场下架「' + (e.name || e.id) + '」v' + (e.version || '?') +
        '？条目会进服务端回收站（管理员可恢复）；其他同事将无法再安装，已安装的不受影响。');
      if (!ok) return;
      btn.disabled = true;
      btn.textContent = '下架中…';
      try {
        await api('/api/market/unpublish', { method: 'POST', body: JSON.stringify({ type: mkTab, id: e.id, version: e.version }) });
        mkData = null;
        await loadMarket(true);
      } catch (err) {
        alert('下架失败：' + err.message);
        btn.disabled = false;
        btn.textContent = label;
      }
    };
    return btn;
  }

  /* ---------- 绑定（init 里一次） ---------- */

  function bindMarket() {
    if (btnEl) btnEl.onclick = toggleMarket;
    const search = $('mk-search');
    if (search) {
      search.oninput = () => { if (mkData && mkData.configured && !mkData.error) renderTab(); };
    }
    const refresh = $('mk-refresh');
    if (refresh) refresh.onclick = () => loadMarket(true);
    document.querySelectorAll('.mk-tab').forEach((t) => {
      t.onclick = () => {
        document.querySelectorAll('.mk-tab').forEach((x) => x.classList.toggle('active', x === t));
        mkTab = t.dataset.mkTab || 'skill';
        renderMarket();
      };
    });
    const ext = $('mk-ext-market');
    if (ext) ext.onclick = () => { if (typeof openSettings === 'function') openSettings('plugins'); };
    const uploadBtn = $('mk-upload-btn');
    if (uploadBtn) uploadBtn.onclick = mkuShow;
    mkuBind(); // 上传弹层（表单输入 / 提交 / Esc 关闭）
    // Esc 关闭市场视图（有任何弹窗开着时不抢键：确认框/设置自己处理 Esc；
    // 企业小程序的 Esc 由它自己的组件管）
    addDocKey((ev) => {
      if (ev.key !== 'Escape' || !marketOpen()) return;
      const anyModalOpen = [...document.querySelectorAll('.modal')].some((m) => !m.classList.contains('hidden'));
      if (anyModalOpen) return;
      closeMarket();
    });
  }

  /* ---------- 上传到市场（技能 / 组件 / 插件 / MCP 四类共用一个弹层） ----------
     先装后传：从本机已装的东西里选一个 → 后端从安装目录现场打包、走发布
     校验链 → 转发市场服务器。身份=本机发布者姓名（X-Jxai-User 头），归属
     记录与「只能动自己发的」判权都在服务端；下架是进服务端回收站。

     四类的差异收敛在 MKU_TYPES：
       · 列表来源（GET /api/skills 的 user / GET /api/components 的非内置 /
         GET /api/plugins 的 claude 层 / GET /api/mcp 的非内置连接器）；
       · 元信息预填（GET /api/market/publish-meta?type=…，后端单一事实来源）；
       · 技能的 id/版本可手填（回退链与中文→英文 ID 词表在 Go 一份）；
         组件/插件的 id 与版本锁定为包内清单值（manifest.json / plugin.json）
         ——市场条目 id 与安装键、「已装/可更新」判定全锚在它们上，且
         「内容有变化必须升号」的落点就在清单文件里，弹层只读展示。

     提交契约：POST /api/market/publish JSON {type, skillId|componentId|
     pluginKey|mcpRef, id, name, version, description, tags, base?, message?}，成功回
     {ok:1, id, version, sha256, size, message?, pending?, request?}；服务端开了
     发布审核时回 pending:true + message（「已上传成功，等待管理员审核…」），
     非本人条目回 request:{id,status,baseVersion,proposedVersion} + message
     （「已提交更新申请…」）——文案服务器说了算，有 message 就原样弹
     （2026-11-15 口径），三类一致；失败非 2xx + {error, code?}（code 是版本冲突
     的具体原因，文案已写明，前端只展示 error）。 */

  // MKU_TYPES 四类上传的类型差异（见节注释）
  const MKU_TYPES = {
    skill: {
      label: '技能',
      sub: '从<b>已安装的用户技能</b>里选一个发布——技能先在本机装好、试过能用，再上市场。想传新技能，先去 设置 · 技能 安装（支持拖入 zip、.md 文件或文件夹）。',
      empty: '本机还没有安装用户技能。<br>先去 设置 · 技能 安装（支持拖入 zip、.md 文件或技能文件夹），装好、试过能用再回来发布。',
      load: async () => {
        const d = await api('/api/skills');
        return (d.user || []).map((s) => ({ id: s.id, name: s.displayName || s.name || s.id, version: s.version, description: s.description }));
      },
      metaURL: (id) => '/api/market/publish-meta?skill=' + encodeURIComponent(id),
      idPattern: /^[a-z0-9][a-z0-9-]*$/,
      idBad: '技能 ID 只能用纯小写字母/数字/中划线（市场端规则）：像 wechat-chat-ops 这样，不能带中文或空格。',
      lockIdVer: false,
      verSrc: '',
    },
    component: {
      label: '组件',
      sub: '从<b>本机已安装的用户组件</b>里选一个发布——组件先装好、试过能用，再上市场。内置组件随程序分发、随静默更新升级，不走市场；ID 与版本取自组件的 manifest.json（只读），内容有变化先在 manifest.json 里升版本号再传。',
      empty: '本机还没有可上传的用户组件（内置组件随程序分发，不走市场）。<br>先从市场安装，或把组件目录放进 组件/user/，在 设置 · 组件 里能看到它即算装好。',
      load: async () => {
        const d = await api('/api/components?rescan=1');
        return (d.components || []).filter((c) => !c.builtin)
          .map((c) => ({ id: c.id, name: c.name || c.id, version: c.version, description: c.description }));
      },
      metaURL: (id) => '/api/market/publish-meta?type=component&id=' + encodeURIComponent(id),
      idPattern: /^[A-Za-z0-9][A-Za-z0-9._-]*$/,
      idBad: '组件 ID 取自 manifest.json：字母/数字开头，只用字母/数字/中划线/下划线/点。',
      lockIdVer: true,
      verSrc: 'manifest.json',
    },
    plugin: {
      label: '插件',
      sub: '从<b>本机已安装的 Claude Code 插件</b>里选一个发布——市场装的、本地 zip/目录装的都行。ID 与版本取自插件的 plugin.json（只读），内容有变化先升版本号再传。',
      empty: '本机还没有 Claude Code 形态的插件。<br>先在 设置 · 插件 安装（市场安装、本地 zip/目录安装都行），装好再回来发布。',
      load: async () => {
        const d = await api('/api/plugins');
        return (d.plugins || []).filter((p) => p.layer === 'claude')
          .map((p) => ({ id: p.id, name: p.displayName || p.name || p.id, version: p.version, description: p.description }));
      },
      metaURL: (key) => '/api/market/publish-meta?type=plugin&key=' + encodeURIComponent(key),
      idPattern: /^[A-Za-z0-9][A-Za-z0-9._-]*$/,
      idBad: '插件 ID 取自 plugin.json 的 name（清洗后与安装键对齐）：字母/数字开头，只用字母/数字/中划线/下划线/点。',
      lockIdVer: true,
      verSrc: 'plugin.json',
    },
    // MCP：本机没有「安装目录」，对应物是 MCP 连接器（data/mcp-servers.json）。
    // 列表按来源分组：市场装的一包整体算一条（多服务器条目不拆开），其余每个
    // 连接器单独一条；内置连接器随程序分发，列表里直接不出现。包内没有清单
    // 文件，所以 id 与版本都跟技能一样可填（不锁死）。
    mcp: {
      label: 'MCP 连接器',
      sub: '从<b>本机已安装的 MCP 连接器</b>里选一个发布——先在 设置 · MCP 里装好、测通，再上市场（后端把连接器定义现场打成 mcp.json 配置包，另一台装下来就能注册成同样的连接器；命令是本机相对路径的设计软件桥除外——那类要发带 install-manifest.json 的整包，安装时才会落文件）。内置连接器随程序分发，不走市场。',
      empty: '本机还没有可上传的 MCP 连接器（内置连接器随程序分发，不走市场）。<br>先在 设置 · MCP 添加一个（stdio 命令或 http/sse 地址），测通再回来发布。',
      load: async () => {
        const d = await api('/api/mcp');
        const list = d.servers || [];
        const groups = new Map();
        for (const s of list) {
          const src = String(s.source || '');
          if (/^builtin:/.test(src)) continue;
          const m = /^market:(.+)$/.exec(src);
          const ref = m ? m[1] : s.name;
          if (!groups.has(ref)) groups.set(ref, { id: ref, names: [], note: '', disabled: false });
          const g = groups.get(ref);
          g.names.push(s.name);
          if (s.enabled === false) g.disabled = true;
        }
        const out = [];
        for (const g of groups.values()) {
          g.names.sort();
          out.push({
            id: g.id,
            name: g.names.join(' + '),
            version: '',
            description: 'MCP 连接器' + (g.names.length > 1 ? '包（含 ' + g.names.length + ' 个连接器）' : '') + '：' + g.names.join('、'),
            note: g.disabled ? '（已停用）' : '',
          });
        }
        out.sort((x, y) => (x.name || '').localeCompare(y.name || ''));
        return out;
      },
      metaURL: (ref) => '/api/market/publish-meta?type=mcp&ref=' + encodeURIComponent(ref),
      idPattern: /^[A-Za-z0-9][A-Za-z0-9._-]*$/,
      idBad: 'MCP 条目 ID 只能用字母/数字开头，只用字母/数字/中划线/下划线/点（如 sw-drawing-mcp）：中文名或含空格的包请填一个英文 ID。',
      lockIdVer: false,
      idLockVer: true, // 版本可填，但「同号不复用」与组件/插件同一口径
      verSrc: '',
    },
  };

  let mkuType = 'skill';  // 当前弹层类型：skill | component | plugin | mcp（打开时取当前 tab）
  let mkuSkills = [];     // 已装清单（按类型取，元素 {id,name,version,description,note?}）
  let mkuSel = '';        // 选中的条目标识（技能/组件 id、插件 key）
  let mkuSuggested = false; // 技能 ID 是后端词表建议的（不是包内自带或用户手填的）
  let mkuBusy = false;    // 发布在途
  let mkuErr = '';        // 提交失败的提示（优先于「就绪」）
  let mkuExcluded = [];   // 打包时后端剔除的运行时产物（提示「包里少了什么」）
  let mkuTarget = null;   // 「更新发布」/「提交更新」对应的市场条目（在架 version 作为 base 一并提交）；普通上传为 null
  let mkuMode = '';       // '' 普通上传 | 'republish' 本人条目发新版（直发）| 'request' 别人条目提更新申请（管理员审核后发布）

  function mkuOpen() {
    const m = $('mk-upload-modal');
    return !!m && !m.classList.contains('hidden');
  }

  async function mkuShow() {
    if (mkuOpen()) return;
    mkuType = MKU_TYPES[mkTab] ? mkTab : 'skill';
    mkuReset();
    $('mk-upload-modal').classList.remove('hidden');
    await mkuLoadSkills();
  }

  function mkuClose() {
    if (!mkuOpen() || mkuBusy) return; // 发布中不关
    $('mk-upload-modal').classList.add('hidden');
  }

  // mkuOpenForEdit 「更新发布」入口：打开弹层并预填该市场条目的元信息（ID /
  // 显示名 / 描述 / 标签）。技能**版本留空**——更新就是发一个新版本；组件/
  // 插件版本锁定为包内清单值，不在这里清（升号要在 manifest/plugin.json 里
  // 做，弹层会提示）。仍需选中本机已装的条目作为包体来源；没装就装一份再回来。
  async function mkuOpenForEdit(e) {
    await mkuShow();
    mkuMode = 'republish';
    mkuTarget = e;
    $('mku-id').value = e.id || '';
    $('mku-name').value = e.name || '';
    $('mku-desc').value = e.description || '';
    $('mku-tags').value = (e.tags || []).join(', ');
    if (!MKU_TYPES[mkuType].lockIdVer) $('mku-version').value = '';
    mkuRender();
  }

  // mkuOpenForRequest 「提交更新」入口（别人发布的条目、本机已装）：与「更新发布」同一
  // 个弹层，差别在 ① ID 锁死为条目 id（申请必须是同一 条目）② 技能版本预填为市场版本
  // +patch（组件/插件仍锁定为包内清单值）③ 更新说明必填（管理员审核时看，批准后显示
  // 在卡片上）④ 提交时带 base=市场在架版本，服务端据此判断「基于哪一版」、条目已被
  // 别人更新过时提示重新基于。
  async function mkuOpenForRequest(e) {
    await mkuShow();
    mkuMode = 'request';
    mkuTarget = e;
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    const title = $('mku-title');
    if (title) title.textContent = '提交更新申请：' + (e.name || e.id);
    const sub = $('mku-sub');
    if (sub) sub.innerHTML = '把<b>自己电脑上改好的</b>「' + esc(e.name || e.id) + '」提交给管理员审核（市场在架 v' + esc(e.version || '?') +
      '）：通过后以你的名义发布成新版本，更新说明会显示在卡片上；若条目在你之后又被更新过，服务端会提示重新基于最新版。';
    const idEl = $('mku-id');
    if (idEl) { idEl.readOnly = true; idEl.title = '更新申请必须是同一个条目，ID 不可改'; }
    idEl.value = e.id || '';
    $('mku-name').value = e.name || '';
    $('mku-desc').value = e.description || '';
    $('mku-tags').value = (e.tags || []).join(', ');
    if (!T.lockIdVer) $('mku-version').value = bumpPatchVer(e.version); // 解析不了留空让用户填
    const req = $('mku-msg-req');
    if (req) req.classList.remove('hidden');
    mkuRender();
  }

  // bumpPatchVer 市场版本 +patch 作为新版本预填（与后端 semver.go 的 bumpPatch 同规则）；
  // 不是 SemVer 形状返回空串。
  function bumpPatchVer(v) {
    const m = /^\s*v?(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?\s*$/.exec(String(v || ''));
    return m ? (m[1] + '.' + m[2] + '.' + (Number(m[3]) + 1)) : '';
  }

  // mkuApplyType 按当前类型改写弹层文案与只读态（打开弹层时调一次）
  function mkuApplyType() {
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    const title = $('mku-title');
    if (title) title.textContent = '上传' + T.label + '到市场';
    const sub = $('mku-sub');
    if (sub) sub.innerHTML = T.sub;
    const idLabel = $('mku-id-label');
    if (idLabel) idLabel.textContent = T.label + ' ID';
    const idEl = $('mku-id');
    const verEl = $('mku-version');
    if (idEl) {
      idEl.readOnly = T.lockIdVer;
      idEl.title = T.lockIdVer ? ('取自包内清单，不可改（' + (T.verSrc || '') + '）') : '';
    }
    if (verEl) {
      verEl.readOnly = T.lockIdVer;
      verEl.title = T.lockIdVer ? ('取自包内清单，不可改；内容有变化先升 ' + T.verSrc + ' 的版本号') : '';
    }
  }

  function mkuClearForm() {
    mkuSel = '';
    mkuSuggested = false;
    mkuErr = '';
    mkuExcluded = [];
    mkuTarget = null;
    mkuMode = '';
    ['mku-id', 'mku-name', 'mku-version', 'mku-desc', 'mku-tags', 'mku-msg'].forEach((id) => { const el = $(id); if (el) el.value = ''; });
    const req = $('mku-msg-req');
    if (req) req.classList.add('hidden');
    mkuApplyType(); // 标题/说明/ID 只读态回到「普通上传」形态（「提交更新」改过它们）
    mkuRenderSkills();
    mkuRender();
  }

  function mkuReset() {
    mkuSkills = [];
    mkuClearForm();
  }

  function mkuSetStatus(msg, kind) {
    const el = $('mku-status');
    if (!el) return;
    el.className = 'mku-status' + (kind ? ' ' + kind : '');
    el.textContent = msg || '';
  }

  function mkuSize(n) {
    if (!n) return '0 B';
    if (n < 1024) return n + ' B';
    if (n < 1048576) return (n / 1024).toFixed(1) + ' KB';
    return (n / 1048576).toFixed(1) + ' MB';
  }

  /* ---- 已装清单与选择（三类按 MKU_TYPES.load 取数，渲染同一套） ---- */

  async function mkuLoadSkills() {
    const box = $('mku-skills');
    if (!box) return;
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    box.innerHTML = '<div class="mku-skill-empty">正在读取已装' + T.label + '…</div>';
    try {
      mkuSkills = await T.load();
    } catch (e) {
      box.innerHTML = '<div class="mku-skill-empty">已装' + T.label + '读取失败：' + esc(e.message) + '</div>';
      return;
    }
    mkuRenderSkills();
  }

  function mkuRenderSkills() {
    const box = $('mku-skills');
    if (!box) return;
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    if (!mkuSkills.length) {
      box.innerHTML = '<div class="mku-skill-empty">' + T.empty + '</div>';
      return;
    }
    box.innerHTML = '';
    for (const s of mkuSkills) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'mku-skill' + (s.id === mkuSel ? ' sel' : '');
      const disp = s.name || s.id;
      btn.innerHTML =
        '<div class="mku-skill-line"><b>' + esc(disp) + '</b>' +
        (s.version ? '<span class="mku-skill-id">v' + esc(s.version) + '</span>' : '') +
        '<span class="mku-skill-id">' + esc(s.id) + (s.note ? esc(s.note) : '') + '</span></div>' +
        (s.description ? '<div class="mku-skill-desc">' + esc(s.description) + '</div>' : '');
      btn.onclick = () => mkuPick(s.id);
      box.appendChild(btn);
    }
  }

  // mkuPick 选中一个已装条目：拉后端推导的元信息预填表单。技能只填空字段
  // （更新发布时条目既有元信息不被新包内容覆盖）；组件/插件的 id 与版本
  // 锁定为包内清单值——每次选中都以清单为准覆写。
  async function mkuPick(id) {
    if (mkuBusy) return;
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    mkuSel = id;
    mkuErr = '';
    mkuSuggested = false;
    mkuExcluded = [];
    mkuRenderSkills();
    mkuSetStatus('正在推导元信息…');
    try {
      const meta = await api(T.metaURL(id));
      mkuSuggested = !!meta.idSuggested;
      mkuExcluded = meta.excluded || [];
      if (T.lockIdVer) {
        $('mku-id').value = meta.id || '';
        $('mku-version').value = meta.version || '';
      } else {
        const fill = (elId, v) => { const el = $(elId); if (el && v && !el.value) el.value = v; };
        fill('mku-id', meta.id);
        fill('mku-version', meta.version);
      }
      const fill = (elId, v) => { const el = $(elId); if (el && v && !el.value) el.value = v; };
      fill('mku-name', meta.name);
      fill('mku-desc', meta.description);
      fill('mku-tags', (meta.tags || []).join(', '));
    } catch (e) {
      mkuErr = '元信息推导失败：' + e.message + (T.lockIdVer ? '（组件/插件上传要求清单可读，请先修好再传）' : '（仍可手填全部字段提交；后端会再校验一遍）');
    }
    mkuRender();
  }

  /* ---- 渲染与提交闸门 ---- */

  // mkuMarketVersion 市场在架条目的当前版本（同版本拦截的 UX 提示；后端发布
  // 时还会再拦一次）。清单没拉到 / 没这个条目返回 null。
  function mkuMarketVersion(id) {
    if (!mkData || !mkData.configured) return null;
    const list = entriesOfTab(mkuType);
    for (const e of list) {
      if (e.id === id) return e.version || '';
    }
    return null;
  }

  function mkuRender() {
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    const id = ($('mku-id').value || '').trim();
    const idOk = T.idPattern.test(id);
    const name = ($('mku-name').value || '').trim();
    const desc = ($('mku-desc').value || '').trim();
    const ver = ($('mku-version').value || '').trim();
    const note = ($('mku-msg').value || '').trim();
    const isReq = mkuMode === 'request';
    const meName = (mkData && mkData.me && mkData.me.name) || '';
    const mktVer = mkuMarketVersion(id);
    // 同版本拦截：组件/插件/MCP（同号不再复用）一直有；「提交更新」的技能也不允许与在架同版本
    const sameVer = (T.lockIdVer || T.idLockVer || isReq) && id && mktVer !== null && mktVer === ver;
    let msg = '';
    let kind = '';
    if (!mkuSel) {
      msg = '先在上面选一个已安装的' + T.label + '。';
    } else if (!id) {
      msg = T.lockIdVer
        ? T.label + ' ID 没读到（清单里缺 id/name）：请检查包内清单文件。'
        : T.label + ' ID 还没推导出来：请手填英文短名（如 wechat-chat-ops / sw-drawing-mcp）。';
      kind = 'warn';
    } else if (!idOk) {
      msg = T.idBad;
      kind = 'warn';
    } else if (sameVer) {
      msg = '市场里 ' + id + ' 已是 v' + ver + '：' + (T.lockIdVer ? '内容有变化请先升 ' + T.verSrc + ' 的版本号' : '内容有变化请把版本号升一号（如 ' + bumpPatchVer(ver) + '）') + '（同版本重传会被拒）；未变过内容就不用再传。';
      kind = 'warn';
    } else if ([...name].length > 64) {
      msg = '显示名称超过 64 字（行业规范上限），请缩短。';
      kind = 'warn';
    } else if ([...desc].length > 1024) {
      msg = '描述超过 1024 字（行业规范上限）：请精简，详细内容写进包内说明。';
      kind = 'warn';
    } else if (isReq && !note) {
      msg = '请写一句更新说明：这一版改了什么（管理员审核时看，批准后显示在卡片上）。';
      kind = 'warn';
    } else {
      const base = mkuTarget && mkuTarget.version ? mkuTarget.version : mktVer;
      msg = isReq
        ? '将提交更新申请 ' + id + (ver ? ' v' + ver : '') + (base ? '（基于市场 v' + base + '）' : '') + '：包体取自本机已装的「' + esc(mkuSel) + '」，管理员批准后发布。'
        : '将发布 ' + id + (ver ? ' v' + ver : '') + '：包体取自本机已装的「' + esc(mkuSel) + '」。';
      kind = 'ok';
      if ((T.lockIdVer || T.idLockVer) && mktVer) msg += '（市场在架 v' + mktVer + ' → 本次 v' + ver + '）';
      if (mkuSuggested) msg += '（ID 是按中文词表建议的，可改）';
      if (!($('mku-desc').value || '').trim()) msg += '（没写描述：市场卡片上会没有说明文字，建议补一行）';
      if (!isReq && note) msg += '\n更新说明将随本版显示在卡片上。';
      if (mkuExcluded.length) msg += '\n打包已剔除运行时文件：' + mkuExcluded.slice(0, 8).join('、') + (mkuExcluded.length > 8 ? ' 等' : '');
      if (!meName) msg += '（未设置发布者姓名：市场服务器记不了归属，发布会失败——去 设置 · 网络访问 · 企业技能库 / AI 标准流程 填一个）';
    }
    if (mkuBusy) { msg = isReq ? '正在提交…' : '正在发布…'; kind = ''; }
    else if (mkuErr) { msg = mkuErr; kind = 'err'; } // 提交/推导失败的提示盖过「就绪」
    else if (mkuMode === 'republish' && mkuTarget) { msg = '【更新发布】' + mkuTarget.id + ' v' + (mkuTarget.version || '?') + ' → ' + msg; }
    mkuSetStatus(msg, kind);
    const sub = $('mku-submit');
    if (sub) {
      sub.textContent = mkuBusy ? (isReq ? '提交中…' : '发布中…') : (isReq ? '提交申请' : '发布到市场');
      sub.disabled = mkuBusy || !mkuSel || !id || !idOk || sameVer || (isReq && !note);
    }
  }

  /* ---- 绑定（bindMarket 里调一次） ---- */

  function mkuBind() {
    const modal = $('mk-upload-modal');
    if (!modal) return;
    ['mku-id', 'mku-name', 'mku-version', 'mku-desc', 'mku-tags', 'mku-msg'].forEach((id) => {
      const el = $(id);
      if (el) el.oninput = () => mkuRender();
    });
    $('mku-clear').onclick = mkuClearForm;
    $('mku-cancel').onclick = () => mkuClose();
    $('mku-submit').onclick = mkuSubmit;
    modal.addEventListener('click', (e) => { if (e.target === modal) mkuClose(); }); // 点遮罩=取消
    addDocKey((e) => {
      if (e.key !== 'Escape' || !mkuOpen()) return;
      const conf = $('confirm-modal');
      if (conf && !conf.classList.contains('hidden')) return; // 确认框在上层，先关它
      e.stopPropagation();
      mkuClose();
    });
  }

  /* ---- 提交：JSON → POST /api/market/publish（包由后端从安装目录打） ---- */

  async function mkuSubmit() {
    if (mkuBusy || !mkuSel) return;
    const T = MKU_TYPES[mkuType] || MKU_TYPES.skill;
    const id = ($('mku-id').value || '').trim();
    if (!id) { mkuSetStatus('请填' + T.label + ' ID（市场里唯一）', 'warn'); return; }
    const body = {
      type: mkuType,
      id,
      name: ($('mku-name').value || '').trim() || id,
      version: ($('mku-version').value || '').trim(),
      description: ($('mku-desc').value || '').trim(),
      tags: ($('mku-tags').value || '').split(/[,，]/).map((s) => s.trim()).filter(Boolean),
    };
    // 四类各自的「已装来源」引用字段（先装后传）
    if (mkuType === 'component') body.componentId = mkuSel;
    else if (mkuType === 'plugin') body.pluginKey = mkuSel;
    else if (mkuType === 'mcp') body.mcpRef = mkuSel;
    else body.skillId = mkuSel;
    // 「更新发布」/「提交更新」：带上基于的市场版本（服务端判基线是否过期）与更新说明
    //（申请必填；直发可选，有则随本版显示在卡片上）
    if (mkuTarget && mkuTarget.version) body.base = mkuTarget.version;
    if (($('mku-msg').value || '').trim()) body.message = $('mku-msg').value.trim();
    const isReq = mkuMode === 'request';
    if (isReq && !body.message) { mkuSetStatus('请写一句更新说明：这一版改了什么（管理员审核时看）。', 'warn'); return; } // 按钮已禁用，兜住回车/快捷触发
    mkuErr = '';
    mkuBusy = true;
    mkuRender();
    try {
      const r = await api('/api/market/publish', { method: 'POST', body: JSON.stringify(body) });
      mkuBusy = false;
      // 成功文案服务器说了算（审核中是「已上传成功，等待管理员审核…」、更新申请是
      // 「已提交更新申请，审核结果会通知你」）；老服务器没带 message 时回落本地拼的文案
      const fallback = r.request
        ? '已提交更新申请：' + (r.id || id) + (r.version ? ' v' + r.version : '') + '，管理员审核通过后发布，结果会通知你。'
        : '已发布到市场：' + (r.id || id) + (r.version ? ' v' + r.version : '') +
        (r.size ? '（' + mkuSize(r.size) + '，sha256 ' + String(r.sha256 || '').slice(0, 12) + '…）' : '');
      alert(r.message || fallback);
      $('mk-upload-modal').classList.add('hidden');
      mkData = null;
      await loadMarket(true);
    } catch (e) {
      mkuBusy = false;
      // 409 版本冲突等：服务端 error 文案已经写明原因（同版本要升号 / 版本号倒退 / 基线过期）
      mkuErr = (isReq ? '提交失败：' : '发布失败：') + e.message;
      mkuRender();
    }
  }

  /* ---------- 列数：最大化 4 列 / 窗口态 3 列（跨屏幕自适应，不依赖固定像素阈值） ---------- */

  // 判定「窗口是否最大化」：最大化后窗口宽度会等于本屏可用宽（screen.availWidth）。
  // 注意尺度：innerWidth/outerWidth 恒为 CSS 像素，而 screen.* 在部分宿主里报物理像素
  // （本机 1536×864@125%：availWidth=1536 物理 vs 1229 CSS）——故同时按「原值」与
  // 「除以 devicePixelRatio」两种尺度严格比对（容差 4px / 10px），任一命中即算最大化。
  // 不用固定像素阈值（如 ≥1600px）：这类屏幕最大化也只有 ≈1229px 视口，阈值必然失准。
  function updateMarketCols() {
    const iw = window.innerWidth;
    const ow = window.outerWidth || 0;
    const aw = window.screen.availWidth || 0;
    const dpr = window.devicePixelRatio || 1;
    const near = (a, b, tol) => b > 0 && Math.abs(a - b) <= tol;
    const maxed = near(iw, aw, 4) || near(ow, aw, 10) ||
      (dpr > 1 && (near(iw, aw / dpr, 4) || near(ow, aw / dpr, 10)));
    document.body.classList.toggle('mk-4col', iw >= 900 && maxed);
  }
  function onResize() { updateMarketCols(); }

  /* ---------- 设置区（设置 · 网络访问页的 #net-market-cfg 挂载段） ----------
     组件开关归「组件」页，参数归网络访问页（与其他网络配置放一起）。
     init 填充、dispose 清空并隐藏；回显 + 改动即存（单字段 PATCH /api/config，
     失败回滚为服务端值——与设置页 bindRemoteInput 同一套契约）。 */

  async function renderNetCfg() {
    const host = document.getElementById('net-market-cfg');
    if (!host) return;
    host.classList.remove('hidden');
    host.innerHTML =
      '<h4>企业技能库 / AI 标准流程</h4>' +
      '<div class="set-field">' +
      '<div class="sf-label">企业技能库 / AI 标准流程 / 企业小程序地址</div>' +
      '<input id="set-market-url" class="pf-input" placeholder="https://jxaizz.com:2227" autocomplete="off" spellcheck="false">' +
      '<p class="sf-desc">企业技能市场与企业小程序同一台服务端：填服务器地址即可（https://域名或IP:端口），清单与 /sites 等路径后缀由程序自动拼；改动即时生效，留空则市场页显示未配置。</p>' +
      '</div>' +
      '<div class="set-field">' +
      '<div class="sf-label">发布者姓名</div>' +
      '<input id="set-publisher-name" class="pf-input" placeholder="如 张三" autocomplete="off" spellcheck="false">' +
      '<p class="sf-desc">发布技能时随包上报的市场条目归属名：市场卡片上只有「发布者 = 这个姓名」的条目才显示「更新发布 / 删除」（即只能管自己发的）；别人发布的条目装好、改好后点「提交更新」提更新申请（管理员审核后发布），申请也记在这个姓名下。首次接入向导中填的姓名会自动写入这里；留空则不带归属，发布后自己也删不了。</p>' +
      '</div>';
    let c = null;
    try { c = await api('/api/config'); } catch (e) { /* 配置拉取失败：字段留着空着可填，保存时再报 */ }
    const urlEl = host.querySelector('#set-market-url');
    const pubEl = host.querySelector('#set-publisher-name');
    if (c) {
      if (urlEl) urlEl.value = c.marketURL || '';
      if (pubEl) pubEl.value = c.publisherName || '';
    }
    const patch = async (el, key) => {
      const v = el.value.trim();
      try {
        const back = await api('/api/config', { method: 'POST', body: JSON.stringify({ [key]: v }) });
        if (document.activeElement !== el) el.value = back[key] || '';
      } catch (e) {
        alert('保存失败：' + e.message);
        const cur = await api('/api/config').catch(() => null);
        if (cur && document.activeElement !== el) el.value = cur[key] || '';
      }
    };
    if (urlEl) urlEl.onchange = () => patch(urlEl, 'marketURL');
    if (pubEl) pubEl.onchange = () => patch(pubEl, 'publisherName');
  }

  function clearNetCfg() {
    const host = document.getElementById('net-market-cfg');
    if (host) { host.innerHTML = ''; host.classList.add('hidden'); }
  }

  /* ---------- 注册（init 建立一切，dispose 完整撤销） ---------- */

  function init() {
    injectDOM();
    if (legacyHost) return; // 让位形态：老前端的按钮/视图/window 接口全在场，本组件不注入不覆盖
    bindMarket();
    updateMarketCols();
    window.addEventListener('resize', onResize);
    // 主程序引用点（app-chat.js 回首页/开对话收起市场页、app-hotkeys.js 让位
    // 判断）经 window 接口调用，摘除组件后这些引用自动退化为「不存在」
    window.marketOpen = marketOpen;
    window.closeMarket = closeMarket;
    renderNetCfg(); // 设置 · 网络访问页的配置段
  }

  function dispose() {
    if (legacyHost) { legacyHost = false; return; } // 让位形态什么都没装，无可撤
    if (marketOpen()) closeMarket(); // 市场正开着：先还回对话区
    stopMarketAuto();
    window.removeEventListener('resize', onResize);
    docKeys.forEach((fn) => document.removeEventListener('keydown', fn));
    docKeys.length = 0;
    document.body.classList.remove('mk-4col'); // 挂在 body 上的全局类一并撤（组件不留痕）
    if (btnEntry) { btnEntry.remove(); btnEntry = null; btnEl = null; }
    else if (btnEl) { btnEl.remove(); btnEl = null; } // 旧 engine 的 DOM 注入 fallback
    if (viewEl) { viewEl.remove(); viewEl = null; }
    if (modalEl) { modalEl.remove(); modalEl = null; }
    delete window.marketOpen;
    delete window.closeMarket;
    clearNetCfg();
    mkData = null;
    mkLoading = false;
    mkuBusy = false;
    mkuTarget = null;
    mkuMode = '';
  }

  CX.register({ id: ID, init, dispose });
})();
