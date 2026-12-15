//go:build darwin

package main

// mac 右栏面板输入路由（JS 优先 + trusted 兜底）的真机 E2E 验收：起
// macapp 桌面壳（NSApp runloop + 主窗口）+ 真实 WKWebView 面板，对真实
// 页面验证 ScrollJS/ClickJS/TypeJS 与 trusted 未授权的可读拒绝。
//
// 运行：JX_PANEL_E2E=1 go test -run TestPanelInputE2E -count=1 -v .
// （需要 GUI 会话；CI/SSH 无头环境自动跳过。）无辅助功能授权的机器正好
// 验证「没有授权也能干活」的主路径——这正是本验收的设计环境。
//
// 线程纪律（macapp 桥的约定）：Init/CreateMainWindow/Run 必须在进程初始
// 主线程——测试函数体 LockOSThread 后先初始化，再让 Run 占住主线程；测试
// 步骤跑在独立 goroutine（等 evaluateJavaScript 回执的 goroutine 绝不能是
// 主线程，见 browser_panel_darwin.go 文件头）。goroutine 里只用 t.Log/t.Errorf
// （Fatal 的 Goexit 只杀本 goroutine、runloop 还挂着，不可用）。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"jxassistant/macapp"
)

// panelE2EPageBasic 基础验收页：长页（滚动证据）+ 改地址的链接（点击证据）
// + 按钮（trusted 拒绝时必须纹丝不动的对照）+ 受控输入（React _valueTracker
// 同款机制：实例上挂值缓存、input 事件对比缓存决定是否消费——JS 路径的原生
// setter 更新底层 value，事件里 el.value ≠ 缓存即「框架收到新值」，镜像 span
// 就是组件状态）。链接上另挂 click 记录器（isTrusted/defaultPrevented），
// 调试用。
const panelE2EPageBasic = `<!doctype html>
<html><head><meta charset="utf-8"><title>路由验收页</title></head>
<body style="height:3200px;margin:16px;font:16px/1.6 system-ui">
<h1 id="h">初始标题</h1>
<p><a id="lnk" href="#clicked">改变地址的链接</a></p>
<p><button id="btn" type="button">改 H1 的按钮</button></p>
<p><input id="ctl" placeholder="受控输入" style="width:320px"></p>
<p>受控镜像: <span id="mirror">（空）</span></p>
<script>
(function(){
  var el = document.getElementById('ctl');
  el._valueTracker = { v: '' }; // React 受控组件同款：值缓存（不改写 value 本身）
  el.addEventListener('input', function(e){
    var cur = e.target.value;
    if (cur !== e.target._valueTracker.v) {
      e.target._valueTracker.v = cur; // 框架消费了这次变化（setState）
      document.getElementById('mirror').textContent = cur;
    }
  });
  document.getElementById('btn').addEventListener('click', function(){
    document.getElementById('h').textContent = '按钮已触发';
  });
  window.__clicks = [];
  document.getElementById('lnk').addEventListener('click', function(e){
    window.__clicks.push({trusted: e.isTrusted, def: e.defaultPrevented});
  });
})();
</script>
<p style="margin-top:2400px">底部锚点</p>
</body></html>`

// panelE2EPageReact 真实 React 18 受控组件验收页（CDN 生产版）：React 的
// onChange（value tracker 机制）必须吃到 JS 路径派发的 input 事件并把值
// 写回受控输入框（镜像 p = 组件状态）。CDN 不可达时 rstat=挂载失败，
// 该段用例自动跳过并如实说明。
const panelE2EPageReact = `<!doctype html>
<html><head><meta charset="utf-8"><title>React受控验收</title>
<script src="https://cdn.jsdelivr.net/npm/react@18.3.1/umd/react.production.min.js"></script>
<script src="https://cdn.jsdelivr.net/npm/react-dom@18.3.1/umd/react-dom.production.min.js"></script>
</head>
<body style="margin:16px;font:16px/1.6 system-ui">
<div id="root"></div>
<p>React 加载状态: <span id="rstat">未知</span></p>
<script>
function App(){
  var s = React.useState('');
  var v = s[0], setV = s[1];
  return React.createElement('div', null,
    React.createElement('input', { id: 'rc', value: v, onChange: function(e){ setV(e.target.value); } }),
    React.createElement('p', { id: 'rm' }, '镜像:' + v));
}
try {
  ReactDOM.createRoot(document.getElementById('root')).render(React.createElement(App));
  document.getElementById('rstat').textContent = '已挂载';
} catch (e) {
  document.getElementById('rstat').textContent = '挂载失败:' + e;
}
</script>
</body></html>`

// panelE2ERunloop AppKit E2E 模式状态（TestMain 设置）：
// 0=未启动（非 E2E 环境/无 GUI）、1=runloop 已在主线程跑、2=Init 失败。
var panelE2ERunloop int32

// TestMain E2E 模式的线程拓扑：go test 的每个测试函数跑在 testing 自己起的
// goroutine 上，天生不在主 goroutine——在测试函数里 LockOSThread 锁到的线程
// 是否「进程初始主线程」纯属调度运气（偶发 Init 失败的根因）。所以 AppKit
// 的初始化上收到这里：TestMain 在 main.main 的直接调用链上（离进程启动最近
// 的用户代码点，生产 main() 同款假设），先锁线程 + Init + 建主窗口，然后
// **主线程跑 [NSApp run] 占住**，m.Run 挪到子 goroutine；测试函数从不直接
// 碰 AppKit（面板操作全经 macapp.DispatchAsync 投主线程——与产品 HTTP 侧
// 同一线程纪律）。非 E2E 环境走原路（os.Exit(m.Run())），零影响。
func TestMain(m *testing.M) {
	runtime.LockOSThread()
	if os.Getenv("JX_PANEL_E2E") == "1" && macapp.HasGUISession() {
		if err := macapp.Init(); err != nil {
			panelE2ERunloop = 2 // 罕见：主 goroutine 已被迁离初始线程——测试侧如实跳过
		} else if _, _, err := macapp.CreateMainWindow("面板输入路由真机验收", 0, 0, 1150, 850); err == nil {
			panelE2ERunloop = 1
			go func() {
				code := m.Run()
				macapp.RequestStop()
				os.Exit(code)
			}()
			macapp.Run() // 主线程占住 runloop；测试收尾经 RequestStop 放行
			select {}    // 不可达：m.Run goroutine 的 os.Exit 先发生
		}
	}
	os.Exit(m.Run())
}

// TestPanelInputE2E 真机验收入口（闸门见文件头）。axTrusted 分两档：
// 本机未授权（常规验收环境）验证主路径可用 + trusted 拒绝可读不失败；
// 已授权的机器额外验证 trusted 合成路径真的执行。
func TestPanelInputE2E(t *testing.T) {
	if os.Getenv("JX_PANEL_E2E") != "1" {
		t.Skip("设 JX_PANEL_E2E=1 才跑（真机 GUI 会话验收）")
	}
	if !macapp.HasGUISession() {
		t.Skip("无 GUI 会话（WindowServer 不可达），真机验收跳过")
	}
	if panelE2ERunloop != 1 {
		t.Fatalf("AppKit runloop 未启动（状态 %d；Init 失败=2 通常是主 goroutine 被调度器迁离初始线程，重跑一次即可）", panelE2ERunloop)
	}
	tmp := t.TempDir()
	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}
	ax := macapp.AxTrusted()
	t.Logf("本机辅助功能授权: %v（未授权正是主路径验收环境；trusted 用例按此分支断言）", ax)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer macapp.RequestStop()
		panelInputE2ERun(t, app, tmp)
	}()
	<-done // 等 goroutine 收尾（RequestStop 由 defer 发出；runloop 在 TestMain）
}

// panelInputE2ERun 验收步骤本体（goroutine 上，只用 Log/Errorf，见文件头）。
func panelInputE2ERun(t *testing.T, app *App, tmp string) {
	p := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "panele2e").(*browserPanel)
	if err := p.SetRect(10, 10, 1000, 700, 2, true); err != nil {
		t.Errorf("面板创建失败: %v", err)
		return
	}

	basicPage := filepath.Join(tmp, "basic.html")
	if err := os.WriteFile(basicPage, []byte(panelE2EPageBasic), 0o644); err != nil {
		t.Errorf("写测试页失败: %v", err)
		return
	}
	if _, title, err := p.Navigate("file://" + basicPage); err != nil {
		t.Errorf("打开测试页失败: %v", err)
		return
	} else if title != "路由验收页" {
		t.Errorf("测试页标题异常: %q", title)
	}

	// ---------- ① 滚动：纯 JS，无授权可用，scrollY 前后有值 ----------
	note, err := p.ScrollJS("down", 5)
	t.Logf("[①滚动] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("ScrollJS 报错: %v", err)
	} else if !strings.Contains(note, "window.scrollY") || !strings.Contains(note, "→") {
		t.Errorf("滚动返回应带 scrollY 前后对比: %q", note)
	}
	if v, e := p.Evaluate(`window.scrollY`); e != nil || toFloat(v) <= 0 {
		t.Errorf("滚动后 scrollY 应 >0（实得 %v, %v）", v, e)
	}
	if note, err = p.ScrollJS("up", 5); err != nil {
		t.Errorf("向上滚动报错: %v", err)
	} else {
		t.Logf("[①滚动-上] note=%q", note)
	}

	// ---------- ② 点击（JS）：链接真的触发，地址真的变 ----------
	note, err = p.ClickJS("#lnk", false)
	t.Logf("[②点击] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("ClickJS 报错: %v", err)
	} else if !strings.Contains(note, "页面有变化") || !strings.Contains(note, "#clicked") {
		t.Errorf("点击返回应含地址变化证据: %q", note)
	}
	if v, e := p.Evaluate(`location.hash`); e != nil || v != "#clicked" {
		if clicks, ce := p.Evaluate(`JSON.stringify(window.__clicks||[])`); ce == nil {
			t.Logf("[②诊断] 链接 click 事件记录=%v", clicks)
		}
		if full, fe := p.Evaluate(`location.href`); fe == nil {
			t.Logf("[②诊断] location.href=%v", full)
		}
		t.Errorf("点击后 hash 应为 #clicked（实得 %v, %v）", v, e)
	}

	// ---------- ③ 输入（JS）：受控组件值 + 组件状态都变 ----------
	const typed = "你好，中文输入123"
	note, err = p.TypeJS("#ctl", typed, true, false)
	t.Logf("[③输入] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("TypeJS 报错: %v", err)
	} else if !strings.Contains(note, "已生效") || !strings.Contains(note, typed) {
		t.Errorf("输入返回应含读回值: %q", note)
	}
	if v, e := p.Evaluate(`document.getElementById('mirror').textContent`); e != nil || v != typed {
		t.Errorf("受控组件状态（镜像）应等于输入 %q（实得 %v, %v）", typed, v, e)
	}

	// ---------- ④ trusted=true：按本机授权状态分支断言 ----------
	if !macapp.AxTrusted() {
		note, err = p.ClickJS("#btn", true)
		t.Logf("[④trusted拒绝] note=%q err=%v", note, err)
		if err != nil {
			t.Errorf("trusted 未授权应返回可读说明而非报错: %v", err)
		} else if !strings.Contains(note, "已取消本次合成") || !strings.Contains(note, "去掉 trusted") {
			t.Errorf("trusted 拒绝说明异常: %q", note)
		}
		if v, e := p.Evaluate(`document.getElementById('h').textContent`); e != nil || v != "初始标题" {
			t.Errorf("trusted 未取消执行时应纹丝不动（实得 %v, %v）", v, e)
		}
		// 输入的 trusted 拒绝同一条说明路径：值保持 ③ 的输入不动
		note, err = p.TypeJS("#ctl", "不该出现的文字", true, true)
		t.Logf("[④b trusted输入拒绝] note=%q err=%v", note, err)
		if err != nil {
			t.Errorf("trusted 输入未授权应返回可读说明而非报错: %v", err)
		} else if !strings.Contains(note, "已取消本次合成") {
			t.Errorf("trusted 输入拒绝说明异常: %q", note)
		}
		if v, e := p.Evaluate(`document.getElementById('ctl').value`); e != nil || v != typed {
			t.Errorf("trusted 输入被拒后值应保持 %q（实得 %v, %v）", typed, v, e)
		}
	} else {
		note, err = p.ClickJS("#btn", true)
		t.Logf("[④trusted执行] note=%q err=%v", note, err)
		if err != nil {
			t.Errorf("trusted 点击报错: %v", err)
		} else if !strings.Contains(note, "trusted 合成点击") {
			t.Errorf("trusted 点击返回异常: %q", note)
		}
		if v, e := p.Evaluate(`document.getElementById('h').textContent`); e != nil || v != "按钮已触发" {
			t.Errorf("trusted 点击应触发按钮（实得 %v, %v）", v, e)
		}
	}

	// ---------- ⑤ 真实 React 18 受控组件（CDN 不可达则跳过） ----------
	reactPage := filepath.Join(tmp, "react.html")
	if err := os.WriteFile(reactPage, []byte(panelE2EPageReact), 0o644); err != nil {
		t.Errorf("写 React 测试页失败: %v", err)
		return
	}
	if _, _, err := p.Navigate("file://" + reactPage); err != nil {
		t.Errorf("打开 React 页失败: %v", err)
		return
	}
	stat := ""
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if v, e := p.Evaluate(`document.getElementById('rstat') ? document.getElementById('rstat').textContent : ''`); e == nil {
			stat, _ = v.(string)
		}
		if strings.HasPrefix(stat, "已挂载") {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Logf("[⑤React] 加载状态=%q", stat)
	if !strings.HasPrefix(stat, "已挂载") {
		t.Logf("React CDN 未就绪（%q），React 用例跳过——基础受控组件已在③覆盖", stat)
		return
	}
	const rtext = "React受控中文输入"
	note, err = p.TypeJS("#rc", rtext, true, false)
	t.Logf("[⑤React输入] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("React 输入报错: %v", err)
	} else if !strings.Contains(note, "已生效") {
		t.Errorf("React 输入返回异常: %q", note)
	}
	if v, e := p.Evaluate(`document.getElementById('rm').textContent`); e != nil || v != "镜像:"+rtext {
		t.Errorf("React 组件状态应同步（实得 %v, %v）", v, e)
	}

	// ---------- ⑥ 既有能力回归：Content / Evaluate / Screenshot ----------
	if u, ti, body, err := p.Content(); err != nil {
		t.Errorf("Content 回归失败: %v", err)
	} else {
		t.Logf("[⑥回归] url=%s title=%q 正文前 60 字=%q", u, ti, clipRunes(body, 60))
	}
	if v, err := p.Evaluate(`1+1`); err != nil || toFloat(v) != 2 {
		t.Errorf("Evaluate 回归异常: %v, %v", v, err)
	}
	if png, err := p.Screenshot(); err != nil {
		t.Errorf("Screenshot 回归失败: %v", err)
	} else if len(png) < 1000 {
		t.Errorf("Screenshot 数据异常（%d 字节）", len(png))
	} else {
		t.Logf("[⑥回归] Screenshot %d 字节 PNG", len(png))
	}
}

// toFloat JSON 反序列化后的数字统一转 float64（数字都是这个形态）。
func toFloat(v any) float64 {
	f, _ := v.(float64)
	return f
}
