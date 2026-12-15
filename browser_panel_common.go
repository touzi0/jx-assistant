package main

import (
	"errors"
	"fmt"
)

// errPanelHidden 面板未显示（右栏收起或浏览器视图未开）时两平台统一的可读
// 错误：桌面面板的视口=面板实际尺寸、截图=面板可见区域，面板不显示这两件
// 事都无从做起——宁可报错指路，也别假装成功（曾把 0 钳进 State 返回
// 「视口已设为 0x0」、隐藏面板的 64×64 占位视图截出 128×128 小图还报成功，
// 2026-12-13 验收缺陷②③）。
var errPanelHidden = errors.New("浏览器面板当前未显示（右栏收起或未打开「浏览器」视图），无法调整视口/截图：请先在右侧栏打开「浏览器」面板后重试（页面与登录态不受影响）")

// 两平台浏览器面板（browser_panel_windows.go / browser_panel_darwin.go）共用的
// 注入脚本：脚本本体是纯 JS，平台差异只在注入通道（WebView2 的
// AddScriptToExecuteOnDocumentCreated / WKUserScript documentStart）——收在
// 这一份，行为永远同版。

// blankInterceptorJS 文档创建时注入的新窗口语义收敛脚本：target=_blank 的
// 链接点击（含 Ctrl/Shift 左键）、中键（auxclick）、_blank 表单与 window.open
// 一律改为本面板原地导航——NewWindowRequested / createWebViewWith 不再触发。
//
// 为什么不用原生新窗口处理器：Windows 侧 WebView2 的 NewWindowRequested args
// vtbl 按 0.9.x 头文件序排布（get_Uri=槽3、put_Handled=槽5），新版运行时实际
// 布局已变——2026-11-18 实测点 target=_blank 链接，put_Handled.Call 即
// 0xc0000005 写访问冲突，整进程无声闪退（recover 兜不住硬件异常），详见
// 《排查报告-20261118-右栏浏览器点超链接闪退》。逐槽重测的实证成本是整进程
// 崩溃（与 desktop_navguard_windows.go 头注释同款结论），JS 拦截完全不碰
// COM ABI，运行时升级免疫；mac 侧同理（WKUIDelegate 的
// createWebViewWith 直接 return nil 兜底）。漏网的浏览器内部路径走
// WebView2 默认弹窗 / WebKit 丢弃，不崩。
const blankInterceptorJS = `(function(){
  var toBlank = function(el){
    if (!el || !el.closest) return null;
    var a = el.closest('a[href]');
    if (!a || a.hasAttribute('download')) return null;
    var t = (a.target || '').toLowerCase();
    if (t === '' || t === '_self' || t === '_parent' || t === '_top') return null;
    return a;
  };
  document.addEventListener('click', function(e){
    var a = toBlank(e.target);
    if (a) { e.preventDefault(); location.href = a.href; }
  }, true);
  document.addEventListener('auxclick', function(e){
    if (e.button !== 1) return;
    var a = toBlank(e.target);
    if (a) { e.preventDefault(); location.href = a.href; }
  }, true);
  document.addEventListener('submit', function(e){
    var f = e.target;
    if (!f || !f.tagName || f.tagName !== 'FORM') return;
    var t = (f.target || '').toLowerCase();
    if (t === '' || t === '_self' || t === '_parent' || t === '_top') return;
    e.preventDefault();
    var old = f.target; f.target = '_self';
    if (f.requestSubmit) { f.requestSubmit(f.submitter || undefined); } else { f.submit(); }
    f.target = old;
  }, true);
  try {
    window.open = function(u){ if (u) location.href = String(u); return null; };
  } catch (_) {}
})();`

// pointerMarkJS 点击/输入前亮出 AI 位置的注入脚本：在目标页面内画临时标记
// 元素（原生面板上 HTML 无法覆盖，只能进页面内部画——两平台同款）。
func pointerMarkJS(x, y float64) string {
	return fmt.Sprintf(`(function(x,y){try{var m=document.getElementById('__jx_ai_marker');`+
		`if(!m){m=document.createElement('div');m.id='__jx_ai_marker';`+
		`m.style.cssText='position:fixed;left:0;top:0;z-index:2147483647;pointer-events:none;`+
		`background:#3b82f6;color:#fff;font:600 11px/1 system-ui;padding:3px 6px;border-radius:4px;`+
		`transform:translate(-50%%,-130%%);box-shadow:0 2px 6px rgba(0,0,0,.35);opacity:0;transition:opacity .2s';`+
		`(document.body||document.documentElement).appendChild(m);}`+
		`m.textContent='AI';m.style.left=x+'px';m.style.top=y+'px';m.style.opacity='1';`+
		`clearTimeout(m.__t);m.__t=setTimeout(function(){m.style.opacity='0';},1500);}catch(e){}})(%g,%g)`, x, y)
}
