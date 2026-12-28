/* app-share.js —— 「对话分享」主人侧（会话设置卡里的一页 + 加号菜单入口）。
 *
 * 入口（两处，都属低频）：
 *   1. 输入框左下角「＋」菜单最底部「对话分享…」→ 打开本对话设置卡并直达「对话分享」页；
 *   2. 会话设置卡（组件 / 插件 那张）左栏新增的一页「对话分享」（即 cxs-share 页）。
 * 页里做四件事：
 *   - 选档位（可对话 / 仅查看）+ 时长（7 天 / 30 天 / 永久 / 自定义 N 天）+ 备注 → 生成链接；
 *   - 列出该对话已有的分享（可复制链接 / 二维码 / 撤销、显示用量与到期）；
 *   - 亮出当前对话的权限档与风险提示（分享出去 = 对方能用到这个对话当前的工具与权限）；
 *   - 「AI 助理主管主对话」不给分享（shareable=false 时只显示说明）。
 *
 * 链接形态（shares.go shareURLs）：本机/局域网 <地址>/share/<对话号>/<短密钥>；
 * 远程 https://<网关>:<端口>/a/<设备号>#pk=<对话号><短密钥>。再补一条 location.origin
 * 拼的（服务器多用户版靠它：浏览器地址是什么，链接就长什么样）。
 *
 * 权限不在这里改：这一页只「显示」对话当前权限档；要改请回权限面板（分享页里
 * 的访客更是只能看——见 share-page.js）。 */

(function () {
  'use strict';

  var box = null;         // #share-pane 容器
  var curSid = '';        // 正在展示的会话 id
  var curData = null;     // 最近一次 GET /api/sessions/{id}/shares 的结果
  var busy = false;
  var qrOpen = {};        // 已展开二维码的 secret

  function q(sel) { return document.querySelector(sel); }
  function ce(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = String(text);
    return e;
  }
  function sid() { return (typeof state !== 'undefined' && state.cur && state.cur.id) || ''; }

  var PERM_LABELS = { 'read-only': '全电脑只读', 'workspace-write': '只改工作区', 'full': '完全访问' };
  var PERM_RISK = {
    'read-only': { lv: 'lo', txt: '低风险', note: 'AI 只能读、查资料，不能改文件、不能执行会改动的操作。' },
    'workspace-write': { lv: 'mid', txt: '中风险', note: 'AI 可以改工作区里的文件、执行命令；工作区外只读。' },
    'full': { lv: 'hi', txt: '高风险', note: 'AI 可以读写整台电脑上的文件、执行任意命令——对方发消息 = 可能改动整台电脑。' }
  };

  /* ---------- 复制 / 二维码 ---------- */
  function copyText(text, okMsg) {
    var done = function () { toast(okMsg || '已复制'); };
    var fallback = function () {
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.left = '-9999px';
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); done(); } catch (e) { prompt('复制链接：', text); }
      ta.remove();
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(done).catch(fallback);
    } else fallback();
  }

  function qrSvgEl(url, size) {
    // qr.js 的全局编码器：qrLib.qrSVG(text, opts) 异步返回 SVG 字符串（含静区）
    var host = ce('div', 'share-qr-host');
    if (!url) return host;
    if (window.qrLib && typeof qrLib.qrSVG === 'function') {
      qrLib.qrSVG(url, { size: size || 190 }).then(function (svg) {
        host.innerHTML = svg;
      }).catch(function (e) {
        host.textContent = '二维码生成失败（可直接复制链接）';
      });
      return host;
    }
    host.textContent = '二维码不可用（可直接复制链接）';
    return host;
  }

  /* ---------- 链接候选 ---------- */
  function buildUrls(view) {
    // 服务端给的（本机 / 局域网 / 远程）＋ 按当前浏览器地址补一条（服务器多用户版）
    var out = [];
    var seen = {};
    var add = function (kind, label, url) {
      if (!url || seen[url]) return;
      seen[url] = 1;
      out.push({ kind: kind, label: label, url: url });
    };
    var loc = location.origin && location.origin !== 'null' ? location.origin : '';
    if (loc) add('origin', '当前地址', loc + '/share/' + view.sid + '/' + view.secret);
    (view.urls || []).forEach(function (u) {
      if (u && u.url) add(u.kind || 'url', u.label || u.kind || '链接', u.url);
    });
    // 排序：远程 → 当前地址 → 局域网 → 本机
    var rank = { remote: 0, origin: 1, lan: 2, local: 3 };
    out.sort(function (a, b) { return (rank[a.kind] == null ? 9 : rank[a.kind]) - (rank[b.kind] == null ? 9 : rank[b.kind]); });
    return out;
  }

  /* ---------- 渲染 ---------- */
  function renderPane() {
    box = document.getElementById('share-pane');
    if (!box) return;
    var s = sid();
    if (!s) {
      box.innerHTML = '<div class="sp-pane-empty">还没有打开的对话。</div>';
      return;
    }
    var sameSid = (s === curSid && curData);
    curSid = s;
    if (!sameSid) {
      box.innerHTML = '<div class="sp-pane-empty">加载中…</div>';
    }
    api('/api/sessions/' + encodeURIComponent(s) + '/shares').then(function (d) {
      if (curSid !== s) return; // 切走了
      curData = d;
      paint();
    }).catch(function (e) {
      if (curSid !== s) return;
      box.innerHTML = '';
      var err = ce('div', 'sp-pane-empty', '分享信息读取失败：' + (e && e.message || e));
      box.appendChild(err);
    });
  }

  function paint() {
    if (!box) return;
    var d = curData || {};
    box.innerHTML = '';

    // 「AI 助理主管主对话」不给分享
    if (d.shareable === false) {
      var na = ce('div', 'sp-notice sp-notice-warn');
      na.appendChild(ce('b', null, '这个对话不支持分享'));
      na.appendChild(ce('div', null, '「AI 助理主管主对话」带着调用全接口的通道（call_api），分享出去等于把整个客户端交出去。可以分享它派生出来的普通对话。'));
      box.appendChild(na);
      return;
    }

    /* 风险提示：当前对话权限档（只读展示；要改请回权限面板） */
    var perm = d.permission || 'workspace-write';
    var pr = PERM_RISK[perm] || PERM_RISK['workspace-write'];
    var risk = ce('div', 'sp-risk sp-risk-' + pr.lv);
    risk.appendChild(ce('div', 'sp-risk-title', '当前对话权限：' + (PERM_LABELS[perm] || perm) + '（' + pr.txt + '）'));
    risk.appendChild(ce('div', 'sp-risk-note',
      '分享出去后，对方在链接里指挥 AI 用的就是这个对话自己的工具与权限。' + pr.note +
      '想收紧：先回界面把权限档调低（或选「仅查看」）再分享；分享出去的链接不能改权限。'));
    box.appendChild(risk);

    /* 生成表单 */
    var form = ce('div', 'sp-form');

    var row1 = ce('div', 'sp-field');
    row1.appendChild(ce('span', 'sp-field-lbl', '对方可以'));
    var mWrap = ce('div', 'sp-radios');
    var mk = function (name, value, label, checked, hint) {
      var lab = ce('label', 'sp-radio' + (checked ? ' cur' : ''));
      var r = document.createElement('input');
      r.type = 'radio'; r.name = name; r.value = value; if (checked) r.checked = true;
      lab.appendChild(r);
      lab.appendChild(ce('span', null, label));
      if (hint) { var h = ce('span', 'sp-radio-hint', hint); lab.appendChild(h); }
      mWrap.appendChild(lab);
      return lab;
    };
    mk('sp-mode', 'chat', '可对话', true, '看这个对话 + 发消息指挥 AI');
    mk('sp-mode', 'view', '仅查看', false, '只能看，不能发消息');
    row1.appendChild(mWrap);
    form.appendChild(row1);

    var row2 = ce('div', 'sp-field');
    row2.appendChild(ce('span', 'sp-field-lbl', '有效期'));
    var dWrap = ce('div', 'sp-radios');
    var daysOptions = [
      { v: '7', label: '7 天', checked: true },
      { v: '30', label: '30 天', checked: false },
      { v: '0', label: '永久', checked: false },
      { v: 'custom', label: '自定义', checked: false }
    ];
    daysOptions.forEach(function (o) {
      var lab = ce('label', 'sp-radio' + (o.checked ? ' cur' : ''));
      var r = document.createElement('input');
      r.type = 'radio'; r.name = 'sp-days'; r.value = o.v; if (o.checked) r.checked = true;
      lab.appendChild(r);
      lab.appendChild(ce('span', null, o.label));
      dWrap.appendChild(lab);
    });
    var cInp = ce('input', 'sp-days-input');
    cInp.type = 'number'; cInp.min = '1'; cInp.max = String(d.maxDays || 3650); cInp.value = '14';
    cInp.disabled = true;
    dWrap.appendChild(cInp);
    dWrap.appendChild(ce('span', 'sp-days-unit', '天'));
    row2.appendChild(dWrap);
    form.appendChild(row2);

    var row3 = ce('div', 'sp-field');
    row3.appendChild(ce('span', 'sp-field-lbl', '备注'));
    var lblInp = ce('input', 'sp-label-input');
    lblInp.type = 'text';
    lblInp.maxLength = 60;
    lblInp.placeholder = '只自己看（如：给张工的链接）';
    row3.appendChild(lblInp);
    form.appendChild(row3);

    var genRow = ce('div', 'sp-gen-row');
    var genBtn = ce('button', 'sp-gen-btn', '生成分享链接');
    genBtn.type = 'button';
    genBtn.onclick = function () { createShare(form, genBtn); };
    genRow.appendChild(genBtn);
    genRow.appendChild(ce('span', 'sp-gen-hint', '生成后把链接发给对方即可（对方无需登录、无需装客户端）'));
    form.appendChild(genRow);

    // 自定义天数联动
    dWrap.addEventListener('change', function (e) {
      if (e.target && e.target.name === 'sp-days') {
        cInp.disabled = (e.target.value !== 'custom');
        if (!cInp.disabled) { try { cInp.focus(); } catch (err) {} }
        Array.prototype.forEach.call(dWrap.querySelectorAll('.sp-radio'), function (el) {
          el.classList.toggle('cur', el.querySelector('input').checked);
        });
      }
    });
    mWrap.addEventListener('change', function () {
      Array.prototype.forEach.call(mWrap.querySelectorAll('.sp-radio'), function (el) {
        el.classList.toggle('cur', el.querySelector('input').checked);
      });
    });
    box.appendChild(form);

    /* 已有分享 */
    var list = d.shares || [];
    var listHead = ce('div', 'sp-list-head');
    listHead.appendChild(ce('b', null, '这个对话的分享链接'));
    listHead.appendChild(ce('span', 'sp-list-count', list.length ? ('共 ' + list.length + ' 条') : '还没有'));
    box.appendChild(listHead);
    if (!list.length) {
      box.appendChild(ce('div', 'sp-pane-empty', '还没有分享。选好上面的选项后点「生成分享链接」。'));
    }
    list.forEach(function (v) { box.appendChild(shareItemEl(v)); });
  }

  function expiresText(v) {
    if (v.expired) return '已过期';
    if (!v.expiresAt) return '永久有效';
    return '到 ' + String(v.expiresAt).slice(0, 16) + ' 结束';
  }

  function shareItemEl(v) {
    var item = ce('div', 'share-item' + (v.expired ? ' share-item-expired' : ''));
    var head = ce('div', 'share-item-head');
    var badges = ce('div', 'share-badges');
    badges.appendChild(ce('span', 'share-badge ' + (v.mode === 'view' ? 'share-badge-view' : 'share-badge-chat'),
      v.mode === 'view' ? '仅查看' : '可对话'));
    if (v.expired) badges.appendChild(ce('span', 'share-badge share-badge-expired', '已过期'));
    head.appendChild(badges);
    head.appendChild(ce('span', 'share-exp', expiresText(v)));
    if (v.label) head.appendChild(ce('span', 'share-label', '备注：' + v.label));
    head.appendChild(ce('span', 'share-use', '用过 ' + (v.useCount || 0) + ' 次' + (v.lastUsedAt ? '（最近 ' + String(v.lastUsedAt).slice(5, 16) + '）' : '')));
    var acts = ce('div', 'share-item-acts');
    var rv = ce('button', 'share-btn share-btn-danger', '撤销');
    rv.type = 'button';
    rv.onclick = function () { revokeShare(v); };
    acts.appendChild(rv);
    head.appendChild(acts);
    item.appendChild(head);

    /* 链接行：候选下拉 + 只读地址框 + 复制 / 二维码 */
    var urls = buildUrls(v);
    var row = ce('div', 'share-url-row');
    var urlInput = ce('input', 'share-url');
    urlInput.type = 'text';
    urlInput.readOnly = true;
    var sel = ce('select', 'share-url-kind');
    urls.forEach(function (u, i) {
      var o = document.createElement('option');
      o.value = String(i);
      o.textContent = u.label;
      sel.appendChild(o);
    });
    var curIdx = 0;
    urlInput.value = urls.length ? urls[0].url : '';
    sel.onchange = function () {
      curIdx = Number(sel.value) || 0;
      urlInput.value = urls[curIdx] ? urls[curIdx].url : '';
      if (qrOpen[v.secret]) { /* 二维码跟着换 */ }
      var qbox = item.querySelector('.share-qr-box');
      if (qbox && qrOpen[v.secret]) { qbox.innerHTML = ''; qbox.appendChild(qrSvgEl(urlInput.value, 190)); }
    };
    var cp = ce('button', 'share-btn', '复制');
    cp.type = 'button';
    cp.onclick = function () { copyText(urlInput.value, '链接已复制'); };
    var qb = ce('button', 'share-btn', '二维码');
    qb.type = 'button';
    qb.onclick = function () { toggleQr(item, v, function () { return urlInput.value; }); };
    row.appendChild(sel);
    row.appendChild(urlInput);
    row.appendChild(cp);
    row.appendChild(qb);
    item.appendChild(row);

    /* 短密钥说明（可看，不可改）：密钥 = 对话号 + 短密钥 */
    var keyLine = ce('div', 'share-key-line');
    keyLine.appendChild(ce('span', 'share-key-lbl', '密钥（对话号+短密钥）'));
    var keyInput = ce('input', 'share-key');
    keyInput.type = 'text'; keyInput.readOnly = true; keyInput.value = v.shareKey || '';
    keyLine.appendChild(keyInput);
    var kcp = ce('button', 'share-btn share-btn-mini', '复制密钥');
    kcp.type = 'button';
    kcp.onclick = function () { copyText(v.shareKey || '', '密钥已复制'); };
    keyLine.appendChild(kcp);
    item.appendChild(keyLine);

    var tip = ce('div', 'share-tip',
      '去掉短密钥（只留对话号）就什么也连不上——这个密钥只开「这一个对话」这一扇门，不能拿来访问整台设备。');
    item.appendChild(tip);

    var qbox = ce('div', 'share-qr-box');
    if (qrOpen[v.secret]) qbox.appendChild(qrSvgEl(urlInput.value, 190));
    item.appendChild(qbox);

    return item;
  }

  function toggleQr(item, v, getUrl) {
    var qbox = item.querySelector('.share-qr-box');
    if (!qbox) return;
    if (qrOpen[v.secret]) {
      qrOpen[v.secret] = false;
      qbox.innerHTML = '';
      return;
    }
    qrOpen[v.secret] = true;
    qbox.innerHTML = '';
    var url = getUrl();
    qbox.appendChild(qrSvgEl(url, 190));
    qbox.appendChild(ce('div', 'share-qr-url', url));
  }

  /* ---------- 创建 / 撤销 ---------- */
  function createShare(form, btn) {
    if (busy) return;
    var modeEl = form.querySelector('input[name="sp-mode"]:checked');
    var daysEl = form.querySelector('input[name="sp-days"]:checked');
    var mode = modeEl ? modeEl.value : 'chat';
    var dv = daysEl ? daysEl.value : '7';
    var days = 7;
    if (dv === 'custom') {
      var inp = form.querySelector('.sp-days-input');
      days = parseInt((inp && inp.value) || '', 10);
      if (!(days >= 1) || days > ((curData && curData.maxDays) || 3650)) {
        toast('自定义天数请填 1–' + ((curData && curData.maxDays) || 3650) + ' 之间的整数');
        return;
      }
    } else {
      days = parseInt(dv, 10) || 0;
    }
    var label = (form.querySelector('.sp-label-input') || {}).value || '';
    busy = true;
    btn.disabled = true;
    api('/api/sessions/' + encodeURIComponent(curSid) + '/shares', {
      method: 'POST',
      body: JSON.stringify({ mode: mode, days: days, label: label })
    }).then(function (d) {
      busy = false;
      btn.disabled = false;
      if (!d || !d.share) { toast('生成失败：响应异常'); return; }
      toast('分享链接已生成');
      renderPane(); // 重新拉列表（含新的一条）
    }).catch(function (e) {
      busy = false;
      btn.disabled = false;
      toast('生成失败：' + (e && e.message || e));
    });
  }

  async function revokeShare(v) {
    var msg = '撤销这条分享链接？对方将立即打不开这个对话（已打开的页面也会失效）。';
    if (typeof confirmCenter === 'function') {
      var ok = await confirmCenter(msg);
      if (!ok) return;
    } else if (!window.confirm(msg)) return;
    api('/api/shares/revoke', {
      method: 'POST',
      body: JSON.stringify({ sid: v.sid, secret: v.secret })
    }).then(function () {
      toast('已撤销');
      delete qrOpen[v.secret];
      renderPane();
    }).catch(function (e) {
      toast('撤销失败：' + (e && e.message || e));
    });
  }

  /* ---------- 对外 ---------- */
  window.JXShare = {
    renderPane: renderPane,
    // 加号菜单入口：打开本对话设置卡 -> 「对话分享」页
    open: function () {
      if (typeof openCXSessionUI === 'function') {
        openCXSessionUI('cxs-share');
      } else {
        toast('还没有打开的对话');
      }
    }
  };
})();
