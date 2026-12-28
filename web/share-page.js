/* share-page.js —— 对话分享访客页（由 shares.go 的 shareShellHTML 内联进访客页壳）。
 *
 * 这个页面只跟 /api/share/<对话号>/<短密钥>/… 这一小撮接口说话（P = 前缀）：
 *   GET  P              分享信息（标题 / 档位 / 权限档 / 是否在跑）
 *   GET  P/session      该对话的消息窗口（tail / before_seq 接力）
 *   POST P/chat         发消息（SSE 跟随输出）
 *   POST P/interject    执行中插话（一律 steer）
 *   POST P/stop         停止本轮执行
 *   GET  P/run          运行态（轻量）
 *   GET  P/stream       接上正在执行的流（SSE）
 *   GET  P/events       全局事件流按本会话过滤（标题 / 提问 / 运行态轻信号）
 *   GET  P/question     挂着的 AI 提问 / 计划审批
 *   POST P/question     回答提问 / 批计划（{id, answer} 或 {id, stop_timer:true}）
 *   GET  P/attachment   该对话引用到的附件（工具图片信封）
 *
 * 权限边界（2026-12-23 老板定）：权限档在这个页面里**只读**——
 *   - 头部一枚权限牌（可看）；点开是只读说明弹窗（可看，没有任何可点选的档位按钮）；
 *   - 「仅查看」档没有输入框（后端也 403）；其他设置入口一概没有（后端同样不提供）。
 */
(function () {
  'use strict';
  var SID = window.JX_SHARE_SID || '';
  var SEC = window.JX_SHARE_SECRET || '';
  var P = window.JX_SHARE_PREFIX || ('/api/share/' + SID + '/' + SEC);
  var root = document.getElementById('sp-root');
  if (!root || !SID || !SEC) return;

  /* ---------- 小工具 ---------- */
  function ce(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = String(text);
    return e;
  }
  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c];
    });
  }
  function textOf(v) {
    if (v == null) return '';
    if (typeof v === 'string') return v;
    if (Array.isArray(v)) {
      return v.map(function (p) { return (p && typeof p === 'object') ? (p.text || '') : String(p); }).join('\n');
    }
    return String(v);
  }

  /* 权限档（与客户端同一套档位）：只读展示 */
  var PERMS = {
    'read-only': {
      name: '全电脑只读', risk: '低',
      desc: 'AI 可以读文件、检索内容、查资料，但不能写文件，也不能做任何会改动电脑的操作。'
    },
    'workspace-write': {
      name: '只改工作区', risk: '中',
      desc: 'AI 只能改工作区（当前工作目录）里的文件、执行命令；工作区外只读。'
    },
    'full': {
      name: '完全访问', risk: '高',
      desc: 'AI 可以读写整台电脑上的文件、执行任意命令（不受工作区限制）。'
    }
  };
  function permInfo(v) {
    return PERMS[v] || { name: v || '默认', risk: '', desc: '（未知档位，按只读看待）' };
  }

  /* ---------- 状态 ---------- */
  var st = {
    mode: 'view', title: '', perm: '', running: false,
    msgs: [],            // 已加载的行（store 行 JSON）
    oldestSeq: 0,
    older: 0,
    busy: false,         // 正在发送
    streaming: false,    // 正在跟随流
    abort: null,         // 当前 SSE fetch 的 AbortController
    es: null,            // /events 的 EventSource
    questions: [],
    imgCache: {}
  };

  /* ---------- DOM ---------- */
  var headEl, titleEl, subEl, permChipEl, scrollEl, rowsEl, liveEl, olderBtn;
  var footEl, taEl, sendEl, stopEl, noteEl, qEl, permModal;

  function buildSkeleton() {
    root.innerHTML = '';
    root.className = 'sp-root';

    headEl = ce('header', 'sp-head');
    var hmain = ce('div', 'sp-head-main');
    titleEl = ce('div', 'sp-title', '对话分享');
    subEl = ce('div', 'sp-sub', '');
    hmain.appendChild(titleEl);
    hmain.appendChild(subEl);
    headEl.appendChild(hmain);
    permChipEl = ce('button', 'sp-perm-chip');
    permChipEl.type = 'button';
    permChipEl.title = '本对话的权限档（点开查看说明；分享页里不能改）';
    permChipEl.onclick = openPermModal;
    headEl.appendChild(permChipEl);
    root.appendChild(headEl);

    scrollEl = ce('div', 'sp-msgs');
    var inner = ce('div', 'sp-msgs-inner');
    olderBtn = ce('button', 'sp-older', '加载更早的消息');
    olderBtn.type = 'button';
    olderBtn.onclick = loadOlder;
    olderBtn.style.display = 'none';
    inner.appendChild(olderBtn);
    rowsEl = ce('div', 'sp-rows');
    inner.appendChild(rowsEl);
    liveEl = ce('div', 'sp-live');
    inner.appendChild(liveEl);
    scrollEl.appendChild(inner);
    root.appendChild(scrollEl);

    footEl = ce('div', 'sp-foot');
    qEl = ce('div', 'sp-questions');
    footEl.appendChild(qEl);

    var inputRow = ce('div', 'sp-input-row');
    taEl = ce('textarea', 'sp-input');
    taEl.rows = 1;
    taEl.placeholder = '给 AI 发消息…（Enter 发送，Shift+Enter 换行）';
    taEl.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        send();
      }
    });
    taEl.addEventListener('input', autoGrow);
    sendEl = ce('button', 'sp-send', '发送');
    sendEl.type = 'button';
    sendEl.onclick = send;
    stopEl = ce('button', 'sp-stop', '停止');
    stopEl.type = 'button';
    stopEl.onclick = stopRun;
    stopEl.style.display = 'none';
    inputRow.appendChild(taEl);
    inputRow.appendChild(sendEl);
    inputRow.appendChild(stopEl);
    footEl.appendChild(inputRow);

    noteEl = ce('div', 'sp-note', '');
    footEl.appendChild(noteEl);
    root.appendChild(footEl);

    permModal = ce('div', 'sp-modal hidden');
    var card = ce('div', 'sp-modal-card');
    card.id = 'sp-perm-card';
    permModal.appendChild(card);
    permModal.addEventListener('click', function (e) {
      if (e.target === permModal) closePermModal();
    });
    root.appendChild(permModal);

    try { spBootTrace = 'skeleton'; } catch (e) {}
  }
  var spBootTrace = '';

  function autoGrow() {
    taEl.style.height = 'auto';
    taEl.style.height = Math.min(160, taEl.scrollHeight) + 'px';
  }

  /* ---------- 头部 / 权限牌 ---------- */
  function renderHead() {
    titleEl.textContent = st.title || '对话分享';
    var modeTxt = st.mode === 'view' ? '仅查看' : '可对话';
    subEl.textContent = modeTxt + ' · 只在这一个对话里';
    var pi = permInfo(st.perm);
    permChipEl.innerHTML = '';
    var ic = ce('span', 'sp-perm-lock');
    ic.textContent = '🔒';
    permChipEl.appendChild(ic);
    var tx = ce('span', 'sp-perm-txt', '权限：' + pi.name);
    permChipEl.appendChild(tx);
    permChipEl.classList.toggle('sp-perm-high', st.perm === 'full');
    // 仅查看：没有输入区（只留一行说明）
    if (st.mode === 'view') {
      footEl.classList.add('sp-foot-readonly');
      taEl.disabled = true;
      sendEl.style.display = 'none';
      stopEl.style.display = 'none';
      noteEl.textContent = '这是「仅查看」的分享：只能看，不能发消息。';
    } else {
      footEl.classList.remove('sp-foot-readonly');
      taEl.disabled = false;
      sendEl.style.display = '';
      noteEl.textContent = '你经分享链接进入，只能在这个对话里操作（看不到别的对话，也改不了设置与权限）。';
    }
    renderStopBtn();
  }

  function openPermModal() {
    var pi = permInfo(st.perm);
    var card = permModal.querySelector('.sp-modal-card');
    card.innerHTML = '';
    card.appendChild(ce('div', 'sp-modal-title', '本对话的权限档（只读）'));
    var row = ce('div', 'sp-modal-perm');
    row.appendChild(ce('span', 'sp-perm-name', pi.name));
    if (pi.risk) {
      var rk = ce('span', 'sp-perm-risk sp-risk-' + (pi.risk === '高' ? 'hi' : pi.risk === '中' ? 'mid' : 'lo'), '风险：' + pi.risk);
      row.appendChild(rk);
    }
    card.appendChild(row);
    card.appendChild(ce('p', 'sp-modal-desc', pi.desc));
    // 只读展示：没有任何档位按钮 / 切换控件（分享页不能改权限，后端也不接受）
    card.appendChild(ce('p', 'sp-modal-hint', '经分享链接进入只能看，不能改权限档；要调整请让分享者在其客户端里改（权限只在这里展示，不可点选）。'));
    var btn = ce('button', 'sp-modal-ok', '知道了');
    btn.type = 'button';
    btn.onclick = closePermModal;
    card.appendChild(btn);
    permModal.classList.remove('hidden');
    btn.focus();
  }
  function closePermModal() { permModal.classList.add('hidden'); }
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && permModal && !permModal.classList.contains('hidden')) closePermModal();
  });

  /* ---------- 接口 ---------- */
  function api(path, opts) {
    opts = opts || {};
    var init = { method: opts.method || 'GET', headers: {} };
    if (opts.body != null) {
      init.headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(opts.body);
    }
    return fetch(P + path, init).then(function (r) {
      return r.text().then(function (t) {
        var d = null;
        try { d = t ? JSON.parse(t) : {}; } catch (e) { d = null; }
        if (!r.ok) {
          var err = new Error((d && d.error) || ('HTTP ' + r.status));
          err.status = r.status;
          throw err;
        }
        return d || {};
      });
    });
  }

  /* ---------- 消息渲染 ---------- */
  function md(text) {
    var s = textOf(text);
    var imgs = [];
    s = s.replace(/<image\s+attachment="([^"]+)"[^>]*\/?>/g, function (m, name) { imgs.push(name); return ''; });
    var html;
    var safe = esc(s);
    try {
      html = (window.marked && typeof marked.parse === 'function') ? marked.parse(safe) : safe.replace(/\n/g, '<br>');
    } catch (e) {
      html = safe.replace(/\n/g, '<br>');
    }
    return { html: html, imgs: imgs };
  }

  function addImg(host, name) {
    if (!name) return;
    var img = ce('img', 'sp-img');
    img.alt = name;
    img.title = name;
    img.loading = 'lazy';
    host.appendChild(img);
    loadImg(img, name);
  }
  function loadImg(img, name) {
    var cached = st.imgCache[name];
    if (cached) { img.src = cached; return; }
    fetch(P + '/attachment?name=' + encodeURIComponent(name)).then(function (r) {
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.blob();
    }).then(function (b) {
      var u = URL.createObjectURL(b);
      st.imgCache[name] = u;
      img.src = u;
    }).catch(function () {
      img.classList.add('sp-img-broken');
      img.alt = '（图片不可用：' + name + '）';
    });
  }

  function scrollBottom() {
    try { scrollEl.scrollTop = scrollEl.scrollHeight; } catch (e) {}
  }

  function rowEl(row) {
    var kind = row.kind || 'chat';
    var role = row.role || '';
    if (kind === 'report') {
      if (row.origin !== 'interrupt' && row.origin !== 'delivery') return null;
      var note = ce('div', 'sp-row sp-note-row');
      note.appendChild(ce('div', 'sp-note-body', textOf(row.content).slice(0, 600)));
      return note;
    }
    if (kind === 'aiuser' || (kind === 'chat' && role === 'user')) {
      var uw = ce('div', 'sp-row sp-user');
      if (kind === 'aiuser') uw.classList.add('sp-aiuser');
      var ub = ce('div', 'sp-bubble');
      var ur = md(row.content);
      ub.innerHTML = ur.html;
      ur.imgs.forEach(function (nm) { addImg(ub, nm); });
      if (kind === 'aiuser') uw.appendChild(ce('div', 'sp-tag', '系统通知'));
      uw.appendChild(ub);
      return uw;
    }
    if (kind === 'chat' && role === 'assistant') {
      var w = ce('div', 'sp-row sp-bot');
      if (row.thinking) {
        var d = ce('details', 'sp-think');
        d.appendChild(ce('summary', null, '思考过程'));
        d.appendChild(ce('div', 'sp-think-body', row.thinking));
        w.appendChild(d);
      }
      if (row.content != null && textOf(row.content).trim()) {
        var b = ce('div', 'sp-bubble sp-md');
        var r = md(row.content);
        b.innerHTML = r.html;
        r.imgs.forEach(function (nm) { addImg(b, nm); });
        w.appendChild(b);
      }
      var tcs = row.tool_calls || [];
      if (tcs.length) {
        var td = ce('details', 'sp-tools');
        td.appendChild(ce('summary', null, '工具调用 × ' + tcs.length));
        tcs.forEach(function (tc) {
          var nm = (tc.function && tc.function.name) || tc.name || 'tool';
          var line = ce('div', 'sp-tool-line');
          line.appendChild(ce('b', null, nm));
          var args = (tc.function && tc.function.arguments) || tc.arguments || '';
          if (args) line.appendChild(ce('span', null, ' ' + String(args).slice(0, 200)));
          td.appendChild(line);
        });
        w.appendChild(td);
      }
      if (!w.childNodes.length) return null;
      return w;
    }
    if (kind === 'chat' && role === 'tool') {
      var tp = ce('details', 'sp-tools sp-toolout');
      tp.appendChild(ce('summary', null, '工具结果'));
      tp.appendChild(ce('div', 'sp-tool-body', textOf(row.content).slice(0, 4000)));
      return tp;
    }
    return null;
  }

  function renderRows() {
    rowsEl.innerHTML = '';
    if (st.older > 0) {
      olderBtn.style.display = '';
      olderBtn.textContent = '加载更早的消息（还有 ' + st.older + ' 条）';
    } else {
      olderBtn.style.display = 'none';
    }
    if (!st.msgs.length) {
      rowsEl.appendChild(ce('div', 'sp-empty', '这个对话还没有内容。'));
    }
    st.msgs.forEach(function (row) {
      var el = rowEl(row);
      if (el) rowsEl.appendChild(el);
    });
  }

  function appendRow(row) {
    var el = rowEl(row);
    if (!el) return;
    // 移除「空对话」占位
    var empty = rowsEl.querySelector('.sp-empty');
    if (empty) empty.remove();
    rowsEl.appendChild(el);
    scrollBottom();
  }

  /* ---------- 实时区（流式正文 / 思考 / 工具状态） ---------- */
  var live = { think: null, thinkBody: null, text: null, buf: '', thinkBuf: '', tool: null };
  function liveReset() {
    liveEl.innerHTML = '';
    live = { think: null, thinkBody: null, text: null, buf: '', thinkBuf: '', tool: null };
  }
  function liveEnsureText() {
    if (live.text) return live.text;
    live.text = ce('div', 'sp-row sp-bot sp-stream');
    var b = ce('div', 'sp-bubble sp-md');
    live.text.appendChild(b);
    liveEl.appendChild(live.text);
    live.text._body = b;
    return live.text;
  }
  function liveAppendDelta(d) {
    if (!d) return;
    liveEnsureText();
    live.buf += d;
    try { live.text._body.innerHTML = marked.parse(esc(live.buf)); } catch (e) { live.text._body.textContent = live.buf; }
    scrollBottom();
  }
  function liveSetText(t) {
    if (!t) return;
    live.buf = t;
    liveEnsureText();
    try { live.text._body.innerHTML = marked.parse(esc(live.buf)); } catch (e) { live.text._body.textContent = live.buf; }
    scrollBottom();
  }
  function liveSetThink(t) {
    if (!t) return;
    live.thinkBuf = t;
    if (!live.think) {
      live.think = ce('details', 'sp-think sp-stream');
      live.think.open = false;
      live.think.appendChild(ce('summary', null, '思考过程'));
      live.thinkBody = ce('div', 'sp-think-body');
      live.think.appendChild(live.thinkBody);
      liveEl.insertBefore(live.think, liveEl.firstChild);
    }
    live.thinkBody.textContent = live.thinkBuf;
    scrollBottom();
  }
  function liveTool(name, args, done, output) {
    if (!live.tool) {
      live.tool = ce('div', 'sp-tool-live');
      liveEl.appendChild(live.tool);
    }
    live.tool.innerHTML = '';
    live.tool.appendChild(ce('span', 'sp-tool-dot', done ? '✓' : '…'));
    live.tool.appendChild(ce('b', null, name || 'tool'));
    if (!done && args) live.tool.appendChild(ce('span', 'sp-tool-args', ' ' + String(args).slice(0, 120)));
    if (done && output) live.tool.appendChild(ce('span', 'sp-tool-args', ' ' + String(output).slice(0, 120)));
    scrollBottom();
  }

  /* ---------- 提问卡（AI 提问 / 计划审批；访客可答） ---------- */
  function renderQuestions() {
    qEl.innerHTML = '';
    var qs = (st.questions || []).filter(function (q) { return q && q.id; });
    if (!qs.length) return;
    qs.forEach(function (q) {
      var card = ce('div', 'sp-qcard');
      var isPlan = q.kind === 'plan' || q.Kind === 'plan';
      card.appendChild(ce('div', 'sp-qhead', isPlan ? 'AI 提交了一份计划，等你批准' : 'AI 在等你回答'));
      var qtext = q.question || q.Question || q.prompt || '';
      if (qtext) card.appendChild(ce('div', 'sp-qtext', qtext));
      var plan = q.plan || q.Plan || '';
      if (plan) card.appendChild(ce('pre', 'sp-qplan', plan.slice(0, 3000)));
      var opts = q.options || q.Options || [];
      if (st.mode === 'view') {
        card.appendChild(ce('div', 'sp-qhint', '「仅查看」的分享不能作答；等待分享者处理。'));
      } else if (isPlan) {
        var row = ce('div', 'sp-qacts');
        var ok = ce('button', 'sp-qbtn sp-qbtn-ok', '批准计划');
        ok.type = 'button';
        ok.onclick = function () { answerQuestion(q.id, '批准'); };
        var no = ce('button', 'sp-qbtn', '不批准');
        no.type = 'button';
        no.onclick = function () { answerQuestion(q.id, '不批准'); };
        row.appendChild(ok);
        row.appendChild(no);
        card.appendChild(row);
      } else if (opts && opts.length) {
        var row2 = ce('div', 'sp-qacts sp-qopts');
        opts.forEach(function (o) {
          var b = ce('button', 'sp-qbtn', String(o));
          b.type = 'button';
          b.onclick = function () { answerQuestion(q.id, String(o)); };
          row2.appendChild(b);
        });
        card.appendChild(row2);
        var free = ce('div', 'sp-qfree');
        var inp = ce('input', 'sp-qinput');
        inp.placeholder = '或直接输入回答…';
        var sb = ce('button', 'sp-qbtn', '回答');
        sb.type = 'button';
        sb.onclick = function () { if (inp.value.trim()) answerQuestion(q.id, inp.value.trim()); };
        inp.addEventListener('keydown', function (e) { if (e.key === 'Enter' && inp.value.trim()) answerQuestion(q.id, inp.value.trim()); });
        free.appendChild(inp);
        free.appendChild(sb);
        card.appendChild(free);
      } else {
        var free2 = ce('div', 'sp-qfree');
        var inp2 = ce('input', 'sp-qinput');
        inp2.placeholder = '输入你的回答…';
        var sb2 = ce('button', 'sp-qbtn sp-qbtn-ok', '回答');
        sb2.type = 'button';
        sb2.onclick = function () { if (inp2.value.trim()) answerQuestion(q.id, inp2.value.trim()); };
        inp2.addEventListener('keydown', function (e) { if (e.key === 'Enter' && inp2.value.trim()) answerQuestion(q.id, inp2.value.trim()); });
        free2.appendChild(inp2);
        free2.appendChild(sb2);
        card.appendChild(free2);
      }
      qEl.appendChild(card);
    });
  }

  function answerQuestion(id, answer) {
    api('/question', { method: 'POST', body: { id: id, answer: answer } }).then(function () {
      st.questions = (st.questions || []).filter(function (q) { return q.id !== id; });
      renderQuestions();
    }).catch(function (e) {
      toast('回答失败：' + e.message);
    });
  }

  function refreshQuestions() {
    api('/question').then(function (d) {
      st.questions = d.questions || [];
      renderQuestions();
    }).catch(function () {});
  }

  /* ---------- 轻提示 ---------- */
  var toastEl = null, toastTimer = null;
  function toast(msg) {
    if (!toastEl) {
      toastEl = ce('div', 'sp-toast');
      root.appendChild(toastEl);
    }
    toastEl.textContent = msg;
    toastEl.classList.add('on');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { toastEl.classList.remove('on'); }, 2200);
  }

  /* ---------- 运行态 / 流 ---------- */
  function renderStopBtn() {
    var canStop = st.mode !== 'view' && (st.running || st.busy || st.streaming);
    stopEl.style.display = canStop ? '' : 'none';
    stopEl.disabled = !st.running && !st.streaming;
  }

  function setRunning(v) {
    st.running = !!v;
    renderStopBtn();
  }

  function openStream() {
    if (st.streaming) return;
    st.streaming = true;
    renderStopBtn();
    try { liveReset(); } catch (e) {}
    var ctl = (typeof AbortController === 'function') ? new AbortController() : null;
    st.abort = ctl;
    fetch(P + '/stream', { signal: ctl ? ctl.signal : undefined }).then(function (resp) {
      if (!resp.ok || !resp.body) throw new Error('HTTP ' + resp.status);
      return readSSE(resp.body, onRunEvent);
    }).then(function () {
      st.streaming = false;
      st.abort = null;
      onTurnEnd();
    }).catch(function (e) {
      st.streaming = false;
      st.abort = null;
      if (e && e.name === 'AbortError') return;
      onTurnEnd();
    });
  }

  function onTurnEnd() {
    renderStopBtn();
    // 收尾对账：重新拉一次窗口 + 运行态，保证与库一致（也补上断线丢的事件）
    loadTail(true).then(function () {
      api('/run').then(function (d) { setRunning(d.running); }).catch(function () {});
      refreshQuestions();
    });
  }

  function onRunEvent(ev) {
    if (!ev || !ev.type) return;
    switch (ev.type) {
      case 'resume':
        if (ev.thinking) liveSetThink(ev.thinking);
        if (ev.delta) liveSetText(ev.delta);
        break;
      case 'delta':
        liveAppendDelta(ev.delta || '');
        break;
      case 'message':
        acceptMessageEvent(ev);
        break;
      case 'tool_start':
        liveTool(ev.name, ev.args, false, null);
        break;
      case 'tool_end':
        liveTool(ev.name, null, true, ev.output);
        break;
      case 'question_required':
        refreshQuestions();
        break;
      case 'question_resolved':
        st.questions = (st.questions || []).filter(function (q) { return q.id !== ev.questionId; });
        renderQuestions();
        break;
      case 'approval_required':
      case 'approval_resolved':
        // 越权审批归分享者本人：这里只提示，不给按钮
        showApprovalHint(ev.type === 'approval_required');
        break;
      case 'title':
        if (ev.title) { st.title = ev.title; renderHead(); }
        break;
      case 'done':
      case 'stopped':
      case 'error':
        break;
    }
  }

  function showApprovalHint(on) {
    var el = qEl.querySelector('.sp-approval-hint');
    if (!on) { if (el) el.remove(); return; }
    if (el) return;
    var d = ce('div', 'sp-qcard sp-approval-hint');
    d.appendChild(ce('div', 'sp-qhead', 'AI 在等分享者批准一次越权操作'));
    d.appendChild(ce('div', 'sp-qtext', '审批只能由分享者本人处理（分享页里不能审批）。AI 会等那边批准后继续。'));
    qEl.appendChild(d);
  }

  function acceptMessageEvent(ev) {
    var row = ev.message ? Object.assign({}, ev.message) : null;
    if (!row) return;
    row.kind = ev.kind || row.kind || 'chat';
    if (ev.origin) row.origin = ev.origin;
    if (ev.seq) row.seq = ev.seq;
    if (ev.thinking) row.thinking = ev.thinking;
    if (!(row.kind === 'chat' || row.kind === 'aiuser' || row.kind === 'report')) return;
    if (row.kind === 'report' && row.origin !== 'interrupt' && row.origin !== 'delivery') return;
    st.msgs.push(row);
    appendRow(row);
    // 一条消息落库了：实时区的流式正文归位（下一条 delta 重新开始）
    if (row.role === 'assistant') {
      var keepThink = live.thinkBuf;
      liveReset();
      if (keepThink) liveSetThink(keepThink);
    } else if (row.role === 'tool') {
      // 工具结果落库：清掉临时工具状态行
      if (live.tool) { live.tool.remove(); live.tool = null; }
    }
  }

  function readSSE(body, cb) {
    var reader = body.getReader();
    var dec = typeof TextDecoder === 'function' ? new TextDecoder() : null;
    var buf = '';
    function pump() {
      return reader.read().then(function (r) {
        if (r.done) return;
        buf += dec.decode(r.value, { stream: true });
        var idx;
        while ((idx = buf.indexOf('\n\n')) >= 0) {
          var frame = buf.slice(0, idx);
          buf = buf.slice(idx + 2);
          var lines = frame.split('\n');
          for (var i = 0; i < lines.length; i++) {
            var ln = lines[i];
            if (ln.indexOf('data:') !== 0) continue;
            var data = ln.slice(5).trim();
            if (!data) continue;
            var ev = null;
            try { ev = JSON.parse(data); } catch (e) { ev = null; }
            if (ev) cb(ev);
          }
        }
        return pump();
      });
    }
    return pump();
  }

  /* ---------- 发消息 / 插话 / 停止 ---------- */
  function send() {
    if (st.mode === 'view') return;
    var text = taEl.value.trim();
    if (!text || st.busy) return;
    st.busy = true;
    taEl.value = '';
    autoGrow();
    sendEl.disabled = true;

    var isRunning = st.running || st.streaming;
    if (isRunning) {
      // 执行中：插话（后端强制 steer），然后把正在跑的那条流接上
      api('/interject', { method: 'POST', body: { content: text } }).then(function () {
        st.busy = false;
        sendEl.disabled = false;
        openStream();
      }).catch(function (e) {
        st.busy = false;
        sendEl.disabled = false;
        toast('发送失败：' + e.message);
        taEl.value = text;
      });
      return;
    }

    // 空闲：新发一条（响应本身是 SSE 流）
    st.busy = false;
    sendEl.disabled = false;
    setRunning(true);
    liveReset();
    pPostChat(text);
  }

  function pPostChat(text) {
    var ctl = (typeof AbortController === 'function') ? new AbortController() : null;
    st.abort = ctl;
    st.streaming = true;
    renderStopBtn();
    fetch(P + '/chat', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ content: text }),
      signal: ctl ? ctl.signal : undefined
    }).then(function (resp) {
      var ctype = resp.headers.get('content-type') || '';
      if (!resp.ok) {
        return resp.text().then(function (t) {
          var msg = 'HTTP ' + resp.status;
          try { var j = JSON.parse(t); if (j && j.error) msg = j.error; } catch (e) {}
          throw new Error(msg);
        });
      }
      if (ctype.indexOf('text/event-stream') >= 0 && resp.body) {
        return readSSE(resp.body, onRunEvent);
      }
      // 非 SSE（409 等以 JSON 返回）：说明没发出去
      return resp.text().then(function (t) {
        var j = null; try { j = JSON.parse(t); } catch (e) {}
        if (j && j.error) {
          var er = new Error(j.error); er.http = true; throw er;
        }
      });
    }).then(function () {
      st.streaming = false;
      st.abort = null;
      onTurnEnd();
    }).catch(function (e) {
      st.streaming = false;
      st.abort = null;
      if (e && e.name === 'AbortError') { onTurnEnd(); return; }
      toast('发送失败：' + (e && e.message || e));
      // 409（别的请求正在执行）等：回到对账状态，让用户再发
      loadTail(true).then(function () {
        api('/run').then(function (d) { setRunning(d.running); }).catch(function () {});
      });
    });
  }

  function stopRun() {
    if (st.mode === 'view') return;
    api('/stop', { method: 'POST', body: {} }).then(function () {
      toast('已请求停止');
    }).catch(function (e) {
      toast('停止失败：' + e.message);
    });
  }

  /* ---------- 拉历史 ---------- */
  function loadTail(silent) {
    return api('/session?tail=200').then(function (d) {
      st.title = d.title || st.title;
      st.mode = d.mode || st.mode;
      st.perm = d.permission || st.perm;
      st.running = !!d.running;
      st.msgs = d.messages || [];
      st.older = (d.older && (d.older.count || d.older.Count)) || 0;
      if (st.msgs.length) {
        var first = st.msgs[0];
        st.oldestSeq = first.seq || first.Seq || 0;
      }
      renderHead();
      renderRows();
      scrollBottom();
      return d;
    });
  }

  function loadOlder() {
    if (!st.oldestSeq) return;
    olderBtn.disabled = true;
    api('/session?before_seq=' + st.oldestSeq + '&limit=200').then(function (d) {
      var more = d.messages || [];
      st.older = (d.older && (d.older.count || d.older.Count)) || 0;
      if (more.length) {
        st.msgs = more.concat(st.msgs);
        var first = st.msgs[0];
        st.oldestSeq = first.seq || first.Seq || st.oldestSeq;
      }
      renderRows();
      olderBtn.disabled = false;
      // 保持视口位置（往顶部加消息后别乱跳）
      scrollEl.scrollTop = 80;
    }).catch(function (e) {
      olderBtn.disabled = false;
      toast('加载失败：' + e.message);
    });
  }

  /* ---------- 事件流：标题 / 提问 / 运行态轻信号 ---------- */
  function openEvents() {
    try {
      if (typeof EventSource !== 'function') return;
      var es = new EventSource(P + '/events');
      st.es = es;
      es.onmessage = function (m) {
        var ev = null;
        try { ev = JSON.parse(m.data); } catch (e) { return; }
        if (!ev || !ev.type) return;
        if (ev.type === 'title' && ev.title) { st.title = ev.title; renderHead(); }
        else if (ev.type === 'question_required' || ev.type === 'question_resolved') refreshQuestions();
        else if (ev.type === 'done' || ev.type === 'stopped') {
          // 别人（分享者或别的访客）发起的那一轮结束了：轻量对账一次运行态
          if (!st.streaming) {
            api('/run').then(function (d) {
              var was = st.running;
              setRunning(d.running);
              if (!d.running && was) loadTail(true);
            }).catch(function () {});
          }
        }
        else if (ev.type === 'session_updated') {
          // 轻信号：定时刷新一次（运行态 + 提问）
          api('/run').then(function (d) {
            var was = st.running;
            setRunning(d.running);
            if (d.running && !was && !st.streaming) openStream();
          }).catch(function () {});
        }
      };
    } catch (e) {}
  }

  /* ---------- 启动 ---------- */
  function boot() {
    buildSkeleton();
    api('').then(function (d) {
      st.title = d.title || '对话分享';
      st.mode = d.mode || 'view';
      st.perm = d.permission || '';
      st.running = !!d.running;
      renderHead();
      return loadTail();
    }).then(function () {
      refreshQuestions();
      renderStopBtn();
      if (st.running) openStream();
      openEvents();
      if (st.mode === 'chat') {
        try { taEl.focus(); } catch (e) {}
      }
    }).catch(function (e) {
      root.innerHTML = '';
      var box = ce('div', 'sp-fatal');
      box.appendChild(ce('h3', null, '分享链接无效或已失效'));
      box.appendChild(ce('p', null, '链接可能已被撤销、到期，或对话已被删除。请联系分享者重新生成一个链接。'));
      if (e && e.message) box.appendChild(ce('p', 'sp-fatal-sub', String(e.message)));
      root.appendChild(box);
    });
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();
