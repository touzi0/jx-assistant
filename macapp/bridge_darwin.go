//go:build darwin && cgo

// package macapp 是 macOS 桌面壳的 ObjC 桥（cgo 调 Cocoa/WebKit 开
// NSWindow + WKWebView）。全部 ObjC 代码内嵌在本文件 preamble；回调实现
// （//export）在 callback_darwin.go（cgo 规定 //export 文件的 preamble 不能
// 有函数定义）；非 darwin / 无 cgo 的兜底桩在 stub_other.go 与
// stub_nocgo_darwin.go——主包只在 darwin 的 desktop_darwin.go 里 import 本包，
// 其余平台不 import（.m 级代码不受 build tag 控制，只能靠不 import 隔离）。
//
// 实测纪律（阶段零探针 .jxai/tmp/cgo-probe2 的结论，直接沿用）：
//   - NSApplication 初始化与 [NSApp run] 必须发生在进程初始主线程——调用方
//     （desktop_darwin.go）先 runtime.LockOSThread 再进本包；
//   - Go 侧只持 int64 handle：ObjC 对象由 C 侧 CFDictionary 持有
//     （CFBridgingRetain/Release 与字典配对，ARC 下无野指针）；
//   - 传给 Go 回调的字符串先 strdup（ARC 局部对象 UTF8String 的悬空坑），
//     回调拷贝完立即 free；
//   - 事件循环用 [NSApp run] 全速 runloop：跨线程动作用 dispatch_async
//     （dispatch_get_main_queue）投递，Go 闭包经注册表换 int64 id 传递
//     （不把 Go 指针交给 C 长期持有）；
//   - 本地 http loopback 在 WKWebView 直接可载（ATS 豁免），无需配置。
//
// 线程约定：除 DispatchAsync/RequestStop 可在任意 goroutine 调用外，其余
// 函数一律在主线程（NSApp 所在线程）调用——调用方是 desktop_darwin.go 的
// 窗口循环（LockOSThread 的 main goroutine）或经 DispatchAsync 投递的闭包。
package macapp

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -Wno-deprecated-declarations
#cgo LDFLAGS: -framework Cocoa -framework WebKit

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <pthread.h>
#import <string.h>
#import <stdlib.h>
#import <unistd.h>

// 面板翻译单元（panel_darwin.go）提供的函数：主界面尺寸缓存刷新。
extern void jx_main_wv_size_refresh(void);

// Go 回调入口（实现见 callback_darwin.go 的 //export）。
// navGuard 同步返回 1/0（放行/拦截）；wantCloseToTray 同步返回 1/0（关窗驻留
// 设置，设置页运行期可改，每次关窗现问）；event 是异步通知（kind 见下）。
extern int  goMacappNavGuard(long long wvId, char* url);
extern int  goMacappWantCloseToTray(void);
extern void goMacappEvent(int kind, long long wvId, char* url);
extern void goMacappDispatch(long long id);

// 事件 kind（与 Go 侧 handlers 对齐）
enum {
	kEvContentDied = 1, // WebContent 进程死亡（webViewWebContentProcessDidTerminate）
	kEvTrayOpen    = 2, // 托盘：打开主界面
	kEvTrayReload  = 3, // 托盘：刷新界面
	kEvQuit        = 4, // 请求整体退出（托盘退出 / 关窗直退 / Cmd+Q / Dock 退出）
	kEvActivate    = 5, // 二次启动的唤起广播
	kEvNewWindow   = 6, // window.open / _blank：壳内不开新窗，交 Go 侧转系统浏览器
};

// ---- handle 表：Go 侧只持整数 id，ObjC 对象由 CFDictionary 持有 ----
// （非 static：panel_darwin.go 的翻译单元共用同一张表与主窗口全局）
CFMutableDictionaryRef gTable = NULL;
static long long gNextHandle = 0;

static CFNumberRef tableKey(long long h) {
	return CFNumberCreate(NULL, kCFNumberSInt64Type, &h);
}
long long tablePut(id obj) {
	long long h = ++gNextHandle;
	CFTypeRef ref = CFBridgingRetain(obj); // ARC→CF：转移一条引用进 CF 世界
	CFDictionarySetValue(gTable, tableKey(h), ref);
	CFRelease(ref); // 字典自持一份，抵消初始引用
	return h;
}
id tableGet(long long h) {
	CFNumberRef k = tableKey(h);
	CFTypeRef v = CFDictionaryGetValue(gTable, k);
	CFRelease(k);
	return v ? (__bridge id)v : nil;
}
void tableRemove(long long h) {
	CFNumberRef k = tableKey(h);
	CFDictionaryRemoveValue(gTable, k);
	CFRelease(k);
}

// 全局单点：主窗口（阶段一单窗）与托盘。delegate 进程级复用（窗口重建时更新挂点）。
NSWindow* gMainWin = nil;
WKWebView* gMainWv = nil;
long long gMainWinId = 0, gMainWvId = 0;
static NSStatusItem* gStatusItem = nil;

// ---- App delegate：拦 Cmd+Q / Dock 图标退出。退出唯一入口是托盘菜单
// （与 Windows 壳同语义：意外的 Cmd+Q 不能把会话与运行中任务带走），
// 这里统一改走 Go 侧的正规退出流（置请求 + 停事件循环），本轮拒绝终止。 ----
@interface JXApp : NSObject <NSApplicationDelegate>
@end
@implementation JXApp
- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication*)sender {
	goMacappEvent(kEvQuit, 0, NULL);
	return NSTerminateCancel;
}
// 单实例唤起广播（第二实例 post，本实例收到后恢复主窗口）
- (void)onActivate:(NSNotification*)n {
	goMacappEvent(kEvActivate, 0, NULL);
}
@end
static JXApp* gAppDelegate = nil;

// ---- 窗口 delegate：关窗分流。closeToTray 开（默认）＝隐藏驻留托盘，
// Dock 图标随窗收起（Accessory 策略），进程与后端照跑；关＝走退出流。 ----
@interface JXWinDelegate : NSObject <NSWindowDelegate>
@end
@implementation JXWinDelegate
- (BOOL)windowShouldClose:(NSWindow*)win {
	// 关窗驻留设置每次现问（设置页运行期可改：closeToTray，nil=默认开）
	if (win == gMainWin && goMacappWantCloseToTray()) {
		[win orderOut:nil];
		[NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
		return NO;
	}
	goMacappEvent(kEvQuit, 0, NULL);
	return YES;
}
- (void)windowWillClose:(NSNotification*)n {
	// 程序化销毁（重建/退出收尾）后不再让全局指针指向已释放的窗口
	if ([n object] == gMainWin) { gMainWin = nil; gMainWv = nil; }
}
- (void)windowDidResize:(NSNotification*)n {
	// 主界面尺寸缓存（mainClientSize 比例校准读它，见 panel_darwin.go）
	if ([n object] == gMainWin) jx_main_wv_size_refresh();
}
@end
static JXWinDelegate* gWinDelegate = nil;

// ---- WebView delegate：导航守卫（decidePolicy）+ WebContent 崩溃自愈 +
// 新窗口收敛。wvId 在窗口（重）建时更新。 ----
@interface JXNavDelegate : NSObject <WKNavigationDelegate, WKUIDelegate>
@property (assign) long long wvId;
@end
@implementation JXNavDelegate
- (void)webView:(WKWebView*)wv decidePolicyForNavigationAction:(WKNavigationAction*)action
        decisionHandler:(void(^)(WKNavigationActionPolicy))handler {
	// 只管主 frame 的顶层导航（对齐 Windows 壳的 NavigationStarting 守卫）；
	// 子 frame / 资源一律放行。判定同步问 Go（纯 CPU 判定，回调栈上安全）。
	// targetFrame 为 nil 的（window.open 一类新窗口动作）不在此放行——
	// 新窗口由 createWebViewWith 统一收敛。
	if (action.targetFrame != nil && action.targetFrame.isMainFrame) {
		NSString* s = action.request.URL.absoluteString;
		char* u = strdup(s != nil ? s.UTF8String : "");
		int allow = goMacappNavGuard(self.wvId, u);
		free(u);
		if (!allow) {
			handler(WKNavigationActionPolicyCancel);
			return;
		}
	}
	handler(WKNavigationActionPolicyAllow);
}
- (void)webViewWebContentProcessDidTerminate:(WKWebView*)wv {
	goMacappEvent(kEvContentDied, self.wvId, NULL);
}
- (WKWebView*)webView:(WKWebView*)wv createWebViewWithConfiguration:(WKWebViewConfiguration*)cfg
        forNavigationAction:(WKNavigationAction*)action windowFeatures:(WKWindowFeatures*)wf {
	// 壳内不开第二个 webview 窗口（右栏面板是阶段二的子视图方案）：
	// 目标 URL 交 Go 侧转系统浏览器（与导航守卫拦下的外链同一条路）。
	NSString* s = action.request.URL.absoluteString;
	char* u = strdup(s != nil ? s.UTF8String : "");
	goMacappEvent(kEvNewWindow, self.wvId, u);
	free(u);
	return nil;
}
@end
static JXNavDelegate* gNavDelegate = nil;

// ---- 主界面 WKWebView：禁原生右键菜单（对齐 Windows 壳——go-webview2 在
// Debug=false 时把 WebView2 默认右键菜单与 DevTools 一并禁掉，右键全交给前端
// app-ctxmenu.js 的自绘菜单；不禁的话菜单命中处弹自绘、空白处弹原生 WebKit
// 菜单，两种菜单混着出现）。右栏面板（panel_darwin.go）用普通 WKWebView
// 保留原生菜单——面板内右键「原生 WebKit 行为」是产品语义。 ----
@interface JXWebView : WKWebView
@end
@implementation JXWebView
- (NSMenu*)menuForEvent:(NSEvent*)event { return nil; }
@end

// ---- 托盘：NSStatusItem 挂 NSMenu（左键点图标直接弹菜单，首项「打开主
// 界面」——mac 状态栏的标准形态；Windows 的单击恢复对应到首项一步直达。
// sendActionOn: 左右键分流的写法在新版 NSStatusBarButton 上无该 selector，
// 2026-12-11 实测 unrecognized selector 崩溃，弃用）。 ----
@interface JXTray : NSObject
- (void)menuOpen:(id)sender;
- (void)menuReload:(id)sender;
- (void)menuQuit:(id)sender;
@end
@implementation JXTray
- (void)menuOpen:(id)sender   { goMacappEvent(kEvTrayOpen, 0, NULL); }
- (void)menuReload:(id)sender { goMacappEvent(kEvTrayReload, 0, NULL); }
- (void)menuQuit:(id)sender   { goMacappEvent(kEvQuit, 0, NULL); }
@end
static JXTray* gTrayTarget = nil;

void br_init(void) {
	gTable = CFDictionaryCreateMutable(NULL, 0,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	[NSApplication sharedApplication];
	gAppDelegate = [[JXApp alloc] init];
	[NSApp setDelegate:gAppDelegate];
	[NSApp setActivationPolicy:NSApplicationActivationPolicyRegular];
	gWinDelegate = [[JXWinDelegate alloc] init];
	gNavDelegate = [[JXNavDelegate alloc] init];
}

// 建主窗口（含内嵌 WKWebView）。坐标是 AppKit 全局坐标（左下原点）；
// x/y 传 0/0 时按主屏可见区居中（尺寸默认 1280×880，与 Windows 壳同款）。
long long br_create_window(const char* title, double x, double y, double w, double h) {
	@autoreleasepool {
		if (w <= 0) w = 1280;
		if (h <= 0) h = 880;
		if (x == 0 && y == 0) {
			NSRect vis = [[NSScreen mainScreen] visibleFrame];
			x = vis.origin.x + (vis.size.width - w) / 2;
			y = vis.origin.y + (vis.size.height - h) / 2;
		}
		NSWindow* win = [[NSWindow alloc]
			initWithContentRect:NSMakeRect(x, y, w, h)			styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable |
				NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable
			backing:NSBackingStoreBuffered defer:NO];
		[win setTitle:[NSString stringWithUTF8String:title]];
		[win setMinSize:NSMakeSize(480, 400)];
		[win setDelegate:gWinDelegate];
		WKWebViewConfiguration* cfg = [[WKWebViewConfiguration alloc] init];
		WKWebView* wv = [[JXWebView alloc] initWithFrame:NSMakeRect(0, 0, w, h)
			configuration:cfg];
		[wv setAutoresizingMask:NSViewWidthSizable | NSViewHeightSizable];
		[win setContentView:wv];
		[win makeKeyAndOrderFront:nil];

		gMainWin = win;
		gMainWv = wv;
		gMainWinId = tablePut(win);
		gMainWvId = tablePut(wv);
		gNavDelegate.wvId = gMainWvId;
		[wv setNavigationDelegate:gNavDelegate];
		[wv setUIDelegate:gNavDelegate];
		jx_main_wv_size_refresh();
		return gMainWinId;
	}
}

long long br_webview_of(long long winId) { return gMainWvId; }

void br_load_url(long long wvId, const char* url) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(wvId);
		if (wv == nil) return;
		NSURL* u = [NSURL URLWithString:[NSString stringWithUTF8String:url]];
		if (u == nil) return;
		[wv loadRequest:[NSURLRequest requestWithURL:u]];
	}
}

void br_reload(long long wvId) { [((WKWebView*)tableGet(wvId)) reload]; }

const char* br_page_url(long long wvId) {
	NSString* t = ((WKWebView*)tableGet(wvId)).URL.absoluteString;
	return t ? strdup(t.UTF8String) : NULL; // Go 侧 free
}
const char* br_page_title(long long wvId) {
	NSString* t = ((WKWebView*)tableGet(wvId)).title;
	return t ? strdup(t.UTF8String) : NULL; // Go 侧 free
}

// 注入 JS（fire-and-forget：completionHandler 传 nil，结果走前端自己的
// HTTP 通道回服务端——壳侧没有需要 JS 返回值的调用方）
void br_eval_js(long long wvId, const char* js) {
	WKWebView* wv = (WKWebView*)tableGet(wvId);
	if (wv == nil) return;
	[wv evaluateJavaScript:[NSString stringWithUTF8String:js] completionHandler:nil];
}

void br_show_main_window(long long winId) {
	@autoreleasepool {
		NSWindow* win = (NSWindow*)tableGet(winId);
		if (win == nil) return;
		[NSApp setActivationPolicy:NSApplicationActivationPolicyRegular];
		[NSApp activateIgnoringOtherApps:YES];
		[win makeKeyAndOrderFront:nil];
	}
}

void br_hide_window(long long winId) {
	NSWindow* win = (NSWindow*)tableGet(winId);
	if (win == nil) return;
	[win orderOut:nil];
	[NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
}

// 程序化销毁窗口（重建/退出收尾）。close 的级联释放是 use-after-free 雷
// （2026-12-11 实测：直接 setDelegate:nil + close，退出/重建路径都踩
// SIGSEGV——NSWindow 默认 releaseWhenClosed=YES，dealloc 级联到 WKWebView
// 的 WebKit 清理，与已停的事件循环耦合）。防御序列：全部 delegate 反挂、
// WebView 先从窗口摘下（其释放交给 handle 表/ARC，与窗口生死解耦）、
// releaseWhenClosed=NO（close 只摘屏），对象销毁统一由 tableRemove 归口。
void br_destroy_window(long long winId) {
	@autoreleasepool {
		NSWindow* win = (NSWindow*)tableGet(winId);
		if (win == nil) return;
		BOOL isMain = (win == gMainWin);
		[win setDelegate:nil];
		if (isMain && gMainWv != nil) {
			[gMainWv setNavigationDelegate:nil];
			[gMainWv setUIDelegate:nil];
			[win setContentView:nil]; // WKWebView 摘下交 ARC 释放（字典引用也在其后放掉）
			gMainWv = nil;
		}
		[win setReleasedWhenClosed:NO];
		[win orderOut:nil];
		[win close];
		if (isMain) {
			long long wvId = gMainWvId;
			gMainWin = nil;
			gMainWvId = 0;
			jx_main_wv_size_refresh();
			if (wvId != 0) tableRemove(wvId); // WebView 的表项一并放掉：对象归 ARC 释放，
				// WebContent 进程随之退场（历史实现漏了这步，每次前端重建泄漏一套 WebView）
		}
	}
	tableRemove(winId);
}

void br_window_frame(long long winId, double* x, double* y, double* w, double* h) {
	NSRect f = [(NSWindow*)tableGet(winId) frame];
	*x = f.origin.x; *y = f.origin.y; *w = f.size.width; *h = f.size.height;
}
void br_set_window_frame(long long winId, double x, double y, double w, double h) {
	[(NSWindow*)tableGet(winId) setFrame:NSMakeRect(x, y, w, h) display:YES];
}

// 恢复记忆位置前的校验：与任一屏幕可见区有交集才算数（拔掉外接显示器后
// 记忆位置可能在屏幕外，直接恢复会出现「窗口开着但看不见」）。
int br_frame_on_screen(double x, double y, double w, double h) {
	NSRect r = NSMakeRect(x, y, w, h);
	for (NSScreen* s in [NSScreen screens]) {
		if (NSIntersectsRect(r, [s visibleFrame])) return 1;
	}
	return 0;
}

// 跨线程动作投递：Go 闭包在 Go 侧注册表里换成 int64 id（不把 Go 指针交给
// C 长期持有），主队列 block 执行时凭 id 找回。
void br_dispatch_async(long long id) {
	dispatch_async(dispatch_get_main_queue(), ^{
		goMacappDispatch(id);
	});
}

// 请求结束 [NSApp run]：stop 只做标记，runloop 可能正睡在事件等待上——
// 补一个空事件立刻唤醒（经典配方）。任意线程可调（内部经主队列）。
void br_request_stop(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		[NSApp stop:nil];
		NSEvent* e = [NSEvent otherEventWithType:NSEventTypeApplicationDefined
			location:NSZeroPoint modifierFlags:0 timestamp:0 windowNumber:0
			context:nil subtype:0 data1:0 data2:0];
		[NSApp postEvent:e atStart:YES];
	});
}

// ---- 托盘 ----
void br_setup_tray(const char* iconPath) {
	@autoreleasepool {
		NSStatusBar* bar = [NSStatusBar systemStatusBar];
		gStatusItem = [bar statusItemWithLength:NSVariableStatusItemLength];
		NSButton* btn = [gStatusItem button];
		NSImage* img = nil;
		if (iconPath != NULL && iconPath[0] != '\0') {
			img = [[NSImage alloc] initWithContentsOfFile:[NSString stringWithUTF8String:iconPath]];
		}
		if (img == nil) { // 开发裸二进制没有 bundle 资源：SF Symbol 兜底
			img = [NSImage imageWithSystemSymbolName:@"macwindow.on.rectangle"
				accessibilityDescription:@"坚祥数字助理"];
		}
		if (img != nil) {
			[img setSize:NSMakeSize(18, 18)];
			[btn setImage:img];
		} else {
			[btn setTitle:@"坚祥"];
		}
		if (gTrayTarget == nil) gTrayTarget = [[JXTray alloc] init];
		NSMenu* m = [[NSMenu alloc] initWithTitle:@"坚祥数字助理"];
		NSMenuItem* open = [[NSMenuItem alloc] initWithTitle:@"打开主界面"
			action:@selector(menuOpen:) keyEquivalent:@""];
		NSMenuItem* reload = [[NSMenuItem alloc] initWithTitle:@"刷新界面"
			action:@selector(menuReload:) keyEquivalent:@""];
		NSMenuItem* quit = [[NSMenuItem alloc] initWithTitle:@"退出"
			action:@selector(menuQuit:) keyEquivalent:@""];
		[open setTarget:gTrayTarget]; [reload setTarget:gTrayTarget]; [quit setTarget:gTrayTarget];
		[m addItem:open]; [m addItem:reload];
		[m addItem:[NSMenuItem separatorItem]];
		[m addItem:quit];
		[gStatusItem setMenu:m]; // 菜单挂上后点图标即弹（目标动作经 gTrayTarget 转 Go）
	}
}

void br_teardown_tray(void) {
	if (gStatusItem != nil) {
		[[NSStatusBar systemStatusBar] removeStatusItem:gStatusItem];
		gStatusItem = nil;
	}
}

// ---- 单实例唤起（NSDistributedNotificationCenter，同机用户会话内广播） ----
void br_watch_activate(const char* name) {
	[[NSDistributedNotificationCenter defaultCenter]
		addObserver:gAppDelegate selector:@selector(onActivate:)
		name:[NSString stringWithUTF8String:name] object:nil];
}
void br_post_activate(const char* name) {
	[[NSDistributedNotificationCenter defaultCenter]
		postNotificationName:[NSString stringWithUTF8String:name] object:nil];
}

int br_is_stdout_tty(void) { return isatty(1); }

// 主线程断言：NSApp/NSWindow 只能在进程初始主线程（pthread_main_np）——
// 调用方若迁了线程（LockOSThread 太晚），第一时间给出可读报错而不是
// NSInternalInconsistencyException 崩溃。
int br_is_pthread_main(void) { return pthread_main_np(); }

void br_run(void) { [NSApp run]; }
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

var (
	hMu      sync.RWMutex
	handlers Handlers
	dispMu   sync.Mutex
	dispNext int64
	dispMap  = map[int64]func(){}
	initDone bool
	mainWinH int64
	mainWvH  int64
)

func hget() Handlers {
	hMu.RLock()
	defer hMu.RUnlock()
	return handlers
}

// SetHandlers 注册事件回调（Init 之前调用一次）。
func SetHandlers(h Handlers) {
	hMu.Lock()
	handlers = h
	hMu.Unlock()
}

// Init 初始化 NSApplication（必须进程初始主线程；调用方先 LockOSThread）。
// 线程不对立即报错（NSWindow 实例化会直接 NSInternalInconsistencyException）。
func Init() error {
	if C.br_is_pthread_main() == 0 {
		return fmt.Errorf("mac 桌面壳必须在进程初始主线程启动（desktopLockMainThread 未生效？）")
	}
	C.br_init()
	initDone = true
	return nil
}

// CreateMainWindow 建主窗口（含内嵌 WKWebView），返回窗口 handle 与
// webview handle。坐标为 AppKit 全局坐标；x/y 传 0/0、宽高非正时由桥侧
// 按主屏居中 + 1280×880（与 Windows 壳同尺寸）。
func CreateMainWindow(title string, x, y, w, h float64) (win, wv int64, err error) {
	if !initDone {
		return 0, 0, fmt.Errorf("macapp 尚未 Init")
	}
	ct := C.CString(title)
	defer C.free(unsafe.Pointer(ct))
	id := int64(C.br_create_window(ct, C.double(x), C.double(y), C.double(w), C.double(h)))
	if id == 0 {
		return 0, 0, fmt.Errorf("创建窗口失败")
	}
	mainWinH = id
	mainWvH = int64(C.br_webview_of(C.longlong(id)))
	return mainWinH, mainWvH, nil
}

// LoadURL 让主 WebView 导航（http/https/file；file 的读授权后续按需加）。
func LoadURL(wv int64, url string) {
	cu := C.CString(url)
	defer C.free(unsafe.Pointer(cu))
	C.br_load_url(C.longlong(wv), cu)
}

// Reload 重新加载当前页面。
func Reload(wv int64) { C.br_reload(C.longlong(wv)) }

// PageURL 当前页面地址（诊断/守卫验证用；空串＝尚未加载）。
func PageURL(wv int64) string {
	s := C.br_page_url(C.longlong(wv))
	if s == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s)
}

// PageTitle 当前页面标题。
func PageTitle(wv int64) string {
	s := C.br_page_title(C.longlong(wv))
	if s == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s)
}

// EvalJS 注入 JS（不等待结果）。
func EvalJS(wv int64, js string) {
	cj := C.CString(js)
	defer C.free(unsafe.Pointer(cj))
	C.br_eval_js(C.longlong(wv), cj)
}

// ShowMainWindow 显示并激活主窗口（Dock 图标随之回归）。
func ShowMainWindow(win int64) { C.br_show_main_window(C.longlong(win)) }

// HideWindow 隐藏窗口（Dock 图标收起，进程驻留托盘）。
func HideWindow(win int64) { C.br_hide_window(C.longlong(win)) }

// DestroyWindow 程序化销毁窗口（重建前端 / 退出收尾用；不触发关窗拦截）。
func DestroyWindow(win int64) { C.br_destroy_window(C.longlong(win)) }

// WindowFrame 读取窗口 frame（AppKit 全局坐标）。
func WindowFrame(win int64) (x, y, w, h float64) {
	var cx, cy, cw, ch C.double
	C.br_window_frame(C.longlong(win), &cx, &cy, &cw, &ch)
	return float64(cx), float64(cy), float64(cw), float64(ch)
}

// SetWindowFrame 恢复窗口位置尺寸。
func SetWindowFrame(win int64, x, y, w, h float64) {
	C.br_set_window_frame(C.longlong(win), C.double(x), C.double(y), C.double(w), C.double(h))
}

// FrameOnScreen 报告记忆的窗口矩形是否与任一屏幕可见区有交集（恢复位置
// 前的校验：拔掉外接显示器后记忆位置可能落在屏幕外）。
func FrameOnScreen(x, y, w, h float64) bool {
	return C.br_frame_on_screen(C.double(x), C.double(y), C.double(w), C.double(h)) != 0
}

// DispatchAsync 把 f 投到主线程执行（任意 goroutine 可调）。
func DispatchAsync(f func()) {
	dispMu.Lock()
	dispNext++
	id := dispNext
	dispMap[id] = f
	dispMu.Unlock()
	C.br_dispatch_async(C.longlong(id))
}

// RequestStop 请求 [NSApp run] 返回（任意 goroutine 可调；经主队列）。
func RequestStop() { C.br_request_stop() }

// Run 启动 AppKit 主事件循环，阻塞直到 RequestStop。必须在主线程。
func Run() { C.br_run() }

// SetupTray 建托盘图标（iconPath 为空或加载失败时用 SF Symbol 兜底）。
func SetupTray(iconPath string) {
	cp := C.CString(iconPath)
	defer C.free(unsafe.Pointer(cp))
	C.br_setup_tray(cp)
}

// TeardownTray 撤托盘（退出收尾）。
func TeardownTray() { C.br_teardown_tray() }

// WatchActivate 监听唤起广播（单实例：第二实例 post 后本实例恢复窗口）。
func WatchActivate(name string) {
	cn := C.CString(name)
	defer C.free(unsafe.Pointer(cn))
	C.br_watch_activate(cn)
}

// PostActivate 广播唤起（第二个实例调用后应自行退出）。
func PostActivate(name string) {
	cn := C.CString(name)
	defer C.free(unsafe.Pointer(cn))
	C.br_post_activate(cn)
}

// IsStdoutTTY 报告标准输出是否终端（guiLogRedirect 的落盘判据）。
func IsStdoutTTY() bool { return C.br_is_stdout_tty() != 0 }

// dispatchRun 是主队列 block 回来后的执行入口（callback_darwin.go 调）。
func dispatchRun(id int64) {
	dispMu.Lock()
	f := dispMap[id]
	delete(dispMap, id)
	dispMu.Unlock()
	if f != nil {
		f()
	}
}
