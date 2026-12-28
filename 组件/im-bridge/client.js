/* im-bridge 组件浏览器半边 —— 设置页（独立分区页）。
 * 五平台开关+凭据、微信扫码绑定、白名单/配对管理、连接状态与日志。
 * 表单（凭据/策略）走设置页右下角统一「保存」；绑定/批准/移除是即时动作。
 * worker 拉起与保活：每次 rpc 调用都带 base（location.origin）。 */

(function () {
  const ID = 'im-bridge';
  let pollTimer = null;
  let bindTimer = null;
  let lastStatus = null;

  async function rpc(action, extra) {
    // base：仅本地直连时传页面 origin——worker 与主程序同机，直连最快；
    // 远程（手机经中继）时 origin 是网关地址，worker 拿它直连会打到网关，
    // 因此不传（worker 沿用 runtime.json 里本地打开页面时记下的地址）。
    const isLocal = /^https?:\/\/(127\.0\.0\.1|localhost|\[::1\])(:\d+)?/i.test(location.origin);
    const body = Object.assign({ action: action, base: isLocal ? location.origin : '' }, extra || {});
    const res = await fetch('/api/c/' + ID + '/rpc', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (!res.ok) throw new Error('worker 未响应（HTTP ' + res.status + '）');
    return await res.json();
  }

  const PLATFORM_META = {
    feishu: {
      name: '飞书', hint: '开放平台自建应用：开「机器人」能力 → 事件订阅选「长连接」→ 订阅「接收消息 im.message.receive_v1」→ 发布版本。',
      fields: [
        { key: 'appID', label: 'App ID', ph: 'cli_xxxxxxxx' },
        { key: 'appSecret', label: 'App Secret', ph: '未配置', secret: true },
      ],
    },
    wechat: {
      name: '微信（iLink Bot）', hint: '微信官方 ClawBot 通道：扫码绑定个人微信号，长轮询收发，全程官方服务器。绑定后 token 自动保存。',
      fields: [],
      bind: true,
    },
    qq: {
      name: 'QQ 官方机器人', hint: 'q.qq.com 创建机器人：群聊需 @机器人（未认证还要求群主/管理员）；被动回复窗口约 5 分钟。openid 体系：让对方先发一条消息再加白。',
      fields: [
        { key: 'appID', label: 'App ID', ph: '机器人 AppID' },
        { key: 'appSecret', label: 'App Secret', ph: '未配置', secret: true },
        { key: 'sandbox', label: '沙箱环境', bool: true },
      ],
    },
    wework: {
      name: '企业微信', hint: '管理后台自建应用（企业内部成员用）：「接收消息」生成 Token/EncodingAESKey，回调 URL 填公网地址并反代到本组件监听端口。',
      fields: [
        { key: 'corpID', label: 'CorpID（企业ID）', ph: 'wwxxxxxx' },
        { key: 'agentID', label: 'AgentID', ph: '1000002', num: true },
        { key: 'secret', label: 'Secret', ph: '未配置', secret: true },
        { key: 'callbackToken', label: '回调 Token', ph: '接收消息配置生成' },
        { key: 'callbackAESKey', label: 'EncodingAESKey', ph: '接收消息配置生成', secret: true },
        { key: 'listenPort', label: '回调监听端口', ph: '18086（公网反代到此端口）', num: true },
      ],
    },
    dingtalk: {
      name: '钉钉', hint: '开放平台企业内部应用：「添加机器人能力」后拿 Client ID/Secret；Stream 模式免公网。群里需 @机器人，单聊直接发。',
      fields: [
        { key: 'clientID', label: 'Client ID（AppKey）', ph: 'dingxxxxxx' },
        { key: 'clientSecret', label: 'Client Secret', ph: '未配置', secret: true },
      ],
    },
  };

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[c]));
  }

  function el(html) {
    const t = document.createElement('template');
    t.innerHTML = html.trim();
    return t.content.firstChild;
  }

  function stateBadge(st) {
    const map = {
      off: ['未启用', 'im-st off'], stopped: ['已停止', 'im-st off'],
      connecting: ['连接中…', 'im-st wait'], connected: ['已连接', 'im-st ok'],
      error: ['异常', 'im-st err'],
    };
    const m = map[st] || [st, 'im-st wait'];
    return '<span class="' + m[1] + '">' + m[0] + '</span>';
  }

  // ---------- 表单值收集（统一「保存」时调用） ----------

  function collectConfig() {
    const cfg = {
      sessionBinding: document.querySelector('#imb-binding').value,
      interjectMode: document.querySelector('#imb-interject').value,
      autoApproveFirst: document.querySelector('#imb-autofirst').checked,
      limits: {
        perChatPerMin: parseInt(document.querySelector('#imb-ratemin').value, 10) || 10,
        perChatPerHour: parseInt(document.querySelector('#imb-ratehour').value, 10) || 120,
      },
      platforms: {},
    };
    for (const pid of Object.keys(PLATFORM_META)) {
      const p = { enabled: document.querySelector('#imb-en-' + pid).checked };
      for (const f of PLATFORM_META[pid].fields) {
        const input = document.querySelector('#imb-f-' + pid + '-' + f.key);
        if (!input) continue;
        if (f.bool) p[f.key] = input.checked;
        else if (f.num) p[f.key] = parseInt(input.value, 10) || 0;
        else p[f.key] = input.value.trim() || (f.secret ? '******' : '');
      }
      cfg.platforms[pid] = p;
    }
    return cfg;
  }

  // ---------- 渲染 ----------

  function mount(root) {
    stopTimers();
    root.innerHTML = '';

    root.appendChild(el(`
      <div class="im-bridge">
        <div class="im-desc">把数字助理接到 IM：飞书 / 微信（官方 iLink Bot）/ QQ 官方机器人 / 企业微信 / 钉钉。
        IM 里发消息 = 吩咐长期助理；助理的回复自动回到来源 IM。白名单外的陌生人不会进入模型（配对码确认后才放行）。</div>

        <div id="imb-overview" class="im-overview"></div>

        <div class="im-block">
          <h4>通用</h4>
          <div class="im-grid">
            <label>会话绑定
              <select id="imb-binding">
                <option value="main">长期助理主对话（记忆连续，默认）</option>
                <option value="per-chat">每个 IM 会话独立（群/私聊隔离）</option>
              </select>
            </label>
            <label>会话忙时新消息
              <select id="imb-interject">
                <option value="steer">插话进当前轮（默认，立即影响执行）</option>
                <option value="queue">排队成下一轮（进系统排队坞）</option>
              </select>
            </label>
            <label>每分钟/每会话上限<input id="imb-ratemin" type="number" min="1" max="60"></label>
            <label>每小时/每会话上限<input id="imb-ratehour" type="number" min="1" max="1000"></label>
            <label class="im-check"><input id="imb-autofirst" type="checkbox"> 首位发消息的人自动绑定为管理员（自部署推荐）</label>
          </div>
        </div>

        <div id="imb-platforms"></div>

        <div class="im-block">
          <h4>白名单与配对</h4>
          <div id="imb-pairs"></div>
          <div id="imb-whitelist"></div>
          <div class="im-wl-add">
            <input id="imb-wl-platform" placeholder="平台（feishu/wechat/qq/wework/dingtalk）">
            <input id="imb-wl-user" placeholder="平台用户标识（让对方发 /whoami 获取）">
            <input id="imb-wl-name" placeholder="备注名（可空）">
            <button type="button" class="im-btn" id="imb-wl-add-btn">加入白名单</button>
          </div>
        </div>

        <div class="im-block">
          <h4>最近事件</h4>
          <div id="imb-log" class="im-log"></div>
        </div>
      </div>`));

    // 平台卡片
    const box = root.querySelector('#imb-platforms');
    for (const pid of Object.keys(PLATFORM_META)) {
      const meta = PLATFORM_META[pid];
      const fields = meta.fields.map((f) => {
        if (f.bool) return '<label class="im-check"><input type="checkbox" id="imb-f-' + pid + '-' + f.key + '"> ' + f.label + '</label>';
        return '<label>' + esc(f.label) + '<input id="imb-f-' + pid + '-' + f.key + '" type="text" placeholder="' + esc(f.ph) + '" autocomplete="off"></label>';
      }).join('');
      const bindUI = meta.bind ? `
        <div class="im-bind">
          <button type="button" class="im-btn primary" id="imb-bind-btn">扫码绑定微信</button>
          <span id="imb-bind-state"></span>
          <div id="imb-bind-qr" class="im-qr"></div>
        </div>` : '';
      box.appendChild(el(`
        <div class="im-block im-platform" data-pid="${pid}">
          <div class="im-plat-head">
            <label class="im-check im-en"><input type="checkbox" id="imb-en-${pid}"> <b>${esc(meta.name)}</b></label>
            <span class="im-state" id="imb-state-${pid}"></span>
          </div>
          <div class="im-hint">${esc(meta.hint)}</div>
          <div class="im-grid">${fields}</div>
          ${bindUI}
        </div>`));
    }

    // 事件
    root.querySelector('#imb-wl-add-btn').onclick = async () => {
      const platform = root.querySelector('#imb-wl-platform').value.trim();
      const userID = root.querySelector('#imb-wl-user').value.trim();
      const name = root.querySelector('#imb-wl-name').value.trim();
      if (!platform || !userID) return alert('平台与用户标识必填');
      try {
        await rpc('whitelist.add', { platform, userID, name });
        root.querySelector('#imb-wl-user').value = '';
        root.querySelector('#imb-wl-name').value = '';
        refresh();
      } catch (e) { alert(e.message); }
    };
    root.querySelector('#imb-bind-btn') && (root.querySelector('#imb-bind-btn').onclick = startBind);

    // 首拉配置+状态；绑定进行中则恢复二维码轮询（mount 重建会清掉旧定时器）
    (async () => {
      try {
        const [cfg, st] = await Promise.all([rpc('config.get'), rpc('status')]);
        fillConfig(cfg.config || {});
        applyStatus(st);
      } catch (e) {
        root.querySelector('#imb-overview').innerHTML =
          '<div class="im-warn">worker 未响应：' + esc(e.message) + '（开关一次本组件或刷新页面重试）</div>';
      }
      try {
        const r = await rpc('bind.status');
        const b = r.bind || {};
        if (b.state === 'pendingScan' || b.state === 'scanned') {
          showBind(b, document.getElementById('imb-bind-state'), document.getElementById('imb-bind-qr'));
          pollBind();
        }
      } catch (e) { /* 无绑定 */ }
    })();

    pollTimer = setInterval(async () => {
      if (!document.getElementById('imb-overview')) return stopTimers();
      try { applyStatus(await rpc('status')); } catch (e) { /* worker 重启中 */ }
    }, 5000);
  }

  function fillConfig(c) {
    const q = (id) => document.getElementById(id);
    if (!q('imb-binding')) return;
    q('imb-binding').value = c.sessionBinding || 'main';
    q('imb-interject').value = c.interjectMode || 'steer';
    q('imb-autofirst').checked = c.autoApproveFirst !== false;
    if (c.limits) {
      q('imb-ratemin').value = c.limits.perChatPerMin || 10;
      q('imb-ratehour').value = c.limits.perChatPerHour || 120;
    }
    const P = (c.platforms || {});
    const plat = (pid) => P[pid] || {};
    for (const pid of Object.keys(PLATFORM_META)) {
      const pc = plat(pid);
      q('imb-en-' + pid).checked = !!pc.enabled;
      for (const f of PLATFORM_META[pid].fields) {
        const input = q('imb-f-' + pid + '-' + f.key);
        if (!input) continue;
        if (f.bool) input.checked = !!pc[f.key];
        else if (f.secret) { input.value = ''; input.placeholder = pc[f.key] ? '已配置（留空不修改）' : f.ph; }
        else if (f.num) input.value = pc[f.key] || '';
        else input.value = pc[f.key] || '';
      }
    }
  }

  function applyStatus(st) {
    lastStatus = st;
    const q = (id) => document.getElementById(id);
    if (!q('imb-overview')) return;
    const overview = q('imb-overview');
    const waiting = (st.platforms || []).filter((p) => p.state === 'connecting').length;
    const ok = (st.platforms || []).filter((p) => p.state === 'connected').length;
    const on = (st.platforms || []).filter((p) => p.enabled).length;
    const remote = !/^https?:\/\/(127\.0\.0\.1|localhost|\[::1\])(:\d+)?/i.test(location.origin);
    let baseCell;
    if (st.base) baseCell = '<b class="im-ok">' + esc(st.base) + '</b>';
    else if (remote) baseCell = '<b class="im-err">未就绪</b>（远程模式：请先在电脑端打开一次本页面，让 worker 记下主程序地址）';
    else baseCell = '<b class="im-err">未就绪</b>';
    overview.innerHTML = `
      <div class="im-ov">
        <span>主程序连接：${baseCell}</span>
        <span>启用平台：<b>${on}</b></span>
        <span>已连接：<b class="im-ok">${ok}</b>${waiting ? '（连接中 ' + waiting + '）' : ''}</span>
        <span>绑定模式：<b>${st.sessionBinding === 'per-chat' ? '每会话独立' : '长期助理主对话'}</b></span>
      </div>`;
    for (const p of st.platforms || []) {
      const node = q('imb-state-' + p.id);
      if (node) node.innerHTML = stateBadge(p.state) + (p.detail ? '<span class="im-detail">' + esc(p.detail) + '</span>' : '');
    }
    // 配对请求
    const pairs = q('imb-pairs');
    const plist = st.pairs || [];
    pairs.innerHTML = plist.length
      ? '<div class="im-pair-list">' + plist.map((p) => `
          <div class="im-pair"><b>${esc(p.code)}</b> · ${esc(p.platform)} · ${esc(p.userID)} ${esc(p.name || '')}
            <button type="button" class="im-btn primary" data-code="${esc(p.code)}" data-act="approve">批准</button>
            <button type="button" class="im-btn" data-code="${esc(p.code)}" data-act="deny">拒绝</button>
          </div>`).join('') + '</div>'
      : '<div class="im-sub">暂无待批准的配对请求（陌生人发消息后会出现在这里）</div>';
    pairs.querySelectorAll('button[data-code]').forEach((b) => {
      b.onclick = async () => {
        try {
          const r = await rpc('pair.' + b.dataset.act, { code: b.dataset.code });
          r.text && r.text.length && void 0; // 提示在刷新后体现
          refresh();
        } catch (e) { alert(e.message); }
      };
    });
    // 白名单
    const wl = q('imb-whitelist');
    const wlist = st.whitelist || [];
    wl.innerHTML = wlist.length
      ? '<table class="im-table"><tr><th>平台</th><th>用户标识</th><th>备注</th><th>角色</th><th></th></tr>' +
        wlist.map((w) => `<tr><td>${esc(w.platform)}</td><td>${esc(w.userID)}</td><td>${esc(w.name || '')}</td><td>${w.role === 'admin' ? '管理员' : '用户'}</td>
          <td><button type="button" class="im-btn" data-p="${esc(w.platform)}" data-u="${esc(w.userID)}">移除</button></td></tr>`).join('') + '</table>'
      : '<div class="im-sub">白名单为空。启用「首位自动绑定」后第一个发消息的人会成为管理员；否则在下方手动添加。</div>';
    wl.querySelectorAll('button[data-p]').forEach((b) => {
      b.onclick = async () => {
        try { await rpc('whitelist.remove', { platform: b.dataset.p, userID: b.dataset.u }); refresh(); } catch (e) { alert(e.message); }
      };
    });
    // 日志
    const logBox = q('imb-log');
    logBox.innerHTML = (st.log || []).slice().reverse().map((li) => {
      const t = new Date(li.at * 1000).toLocaleTimeString('zh-CN', { hour12: false });
      return '<div class="im-log-line k-' + esc(li.kind) + '">[' + t + '] ' + esc(li.text) + '</div>';
    }).join('') || '<div class="im-sub">暂无事件</div>';
  }

  // ---------- 微信扫码绑定 ----------

  async function startBind() {
    try {
      const r = await rpc('bind.start'); // worker 侧已同步等二维码就绪，返回即有码
      showBind(r.bind || {}, document.getElementById('imb-bind-state'), document.getElementById('imb-bind-qr'));
      pollBind();
    } catch (e) { alert(e.message); }
  }

  function pollBind() {
    if (bindTimer) clearInterval(bindTimer);
    bindTimer = setInterval(async () => {
      try {
        const s = await rpc('bind.status');
        const b = s.bind || {};
        showBind(b, document.getElementById('imb-bind-state'), document.getElementById('imb-bind-qr'));
        if (b.state === 'confirmed' || b.state === 'error' || b.state === 'cancelled') {
          clearInterval(bindTimer); bindTimer = null;
          refresh();
        }
      } catch (e) { /* worker 忙 */ }
    }, 2000);
  }

  function showBind(b, stateEl, qrEl) {
    const map = {
      pendingScan: '等待扫码…（扫下方二维码，或在手机上截图后用微信「扫一扫·从相册选取」）',
      scanned: '已扫码，请在手机上确认',
      confirmed: '✅ 绑定成功！token 已保存，通道启动中',
      error: '❌ ' + (b.err || '绑定失败'),
      cancelled: '已取消',
      idle: '未在绑定',
    };
    stateEl.textContent = map[b.state] || b.state;
    if (b.qrPNG) {
      // worker 生成的二维码 PNG（内容=平台绑定页 URL）：电脑直接扫；
      // 手机远程时截图 → 微信扫一扫相册识别。
      qrEl.innerHTML = '<img src="data:image/png;base64,' + esc(b.qrPNG) + '" alt="微信绑定二维码">' +
        (b.qrImg && /^https?:\/\//.test(b.qrImg)
          ? '<div><a href="' + esc(b.qrImg) + '" target="_blank" rel="noopener" class="im-qr-sub">二维码打不开？点此打开平台页面</a></div>'
          : '');
    } else if (b.qrImg && /^https?:\/\//.test(b.qrImg)) {
      qrEl.innerHTML = '<a href="' + esc(b.qrImg) + '" target="_blank" rel="noopener" class="im-qr-link">📱 打开二维码页面，用微信「扫一扫」扫码</a>';
    } else if (b.qrcode) {
      qrEl.innerHTML = '<div class="im-sub">二维码获取中…（凭据 ' + esc(b.qrcode) + '）</div>';
    } else {
      qrEl.innerHTML = '';
    }
  }

  function refresh() {
    rpc('status').then(applyStatus).catch(() => {});
  }

  function stopTimers() {
    if (pollTimer) { clearInterval(pollTimer); pollTimer = null; }
    if (bindTimer) { clearInterval(bindTimer); bindTimer = null; }
  }

  // ---------- 组件注册 ----------

  if (window.CX) {
    CX.register({
      id: ID,
      init() {
        CX.registerSettings({
          id: ID,
          title: '连接其他聊天软件',
          pane: { label: '连接其他聊天软件', icon: '💬' },
          mount,
          async save() {
            try {
              const r = await rpc('config.save', { config: collectConfig() });
              if (!r.ok) { alert(r.err || '保存失败'); return false; }
              refresh();
              return true;
            } catch (e) { alert('保存失败：' + e.message); return false; }
          },
        });
      },
      dispose() {
        stopTimers();
        CX.unregisterSettings(ID);
      },
    });
  }
})();
