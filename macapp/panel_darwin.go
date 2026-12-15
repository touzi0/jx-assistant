//go:build darwin && cgo

package macapp

/*
// 面板（右栏浏览器）的 ObjC 桥：第二个 WKWebView 作为主 WKWebView（=窗口
// contentView）的子视图，按前端矩形上报精确落位。C 源与 bridge_darwin.go
// 的 preamble 拼在同一翻译单元（cgo 同包合并），共用其 handle 表（gTable）、
// 主窗口全局（gMainWin/gMainWv）与 #cgo 编译参数；本文件只放面板域的代码。
//
// 设计约束（阶段零探针 .jxai/tmp/cgo-probe2 的实测结论）：
//   - 回调（didFinish / evaluateJavaScript / takeSnapshot 的 completionHandler）
//     全部发生在进程主线程；回调内只做「拷贝 + 非阻塞投递」；
//   - WKWebView 的 navigationDelegate/UIDelegate/downloadDelegate 是 weak 引用
//     ——delegate 对象必须自持保活：用 objc_setAssociatedObject 绑在 WKWebView
//     上（视图活则 delegate 活，视图释放则 delegate 一起释放，无需表项管理）；
//   - 传给 Go 回调的字符串先 strdup，Go 侧拷贝完释放（ARC 局部对象悬空坑）。
//
// 面板事件与结果回传的通道（实现见 callback_darwin.go）：
//   - goMacappPanelEvent(kind, panelId, url, title)：导航收口 / WebContent 死亡 /
//     下载完成/失败；
//   - goMacappPanelResult(callId, err, json)：evaluateJavaScript 结果（JSON 值或
//     错误描述）与 takeSnapshot 的失败描述；
//   - goMacappPanelData(callId, err, data, len)：takeSnapshot 的 PNG 字节。
//
// 页面的文件选择（<input type=file>）不进上面三条通道：Go 侧在点击前登记好
// 要交出的本地文件（PanelSetUpload），WKUIDelegate 的 runOpenPanel 回调直接把
// 它们交给 WebKit，全程在主线程闭环——文件字节由 WebKit 自己读，不经过 Go
// 内存（大文件也不吃 4/3 的内存膨胀）。
//
// cgo 的每个文件 preamble 是独立编译的 C 翻译单元：本文件自带 import；共享
// bridge_darwin.go 的 handle 表与主窗口全局（那边去掉了 static，这里 extern）。
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <objc/runtime.h>

// 阶段三（真实事件合成与窗口截屏）需要 CoreGraphics（CGEvent 合成）与
// ApplicationServices（AXIsProcessTrusted 守卫）、dlfcn（dlsym 运行时取已
// obsoleted 的 CGWindowListCreateImage 符号）。框架参数在 cgo 的 #cgo 合并
// 语义下全包生效（与 bridge_darwin.go 的 -framework Cocoa/WebKit 拼接）：
#cgo LDFLAGS: -framework CoreGraphics -framework ApplicationServices
#import <ApplicationServices/ApplicationServices.h>
#import <dlfcn.h>

extern long long tablePut(id obj);
extern id tableGet(long long h);
extern void tableRemove(long long h);
extern NSWindow* gMainWin;
extern WKWebView* gMainWv;
extern void jx_main_wv_size_refresh(void);

// 面板事件 kind（1-6 是壳级事件，见 bridge_darwin.go）
enum {
	kEvPanelNav          = 10, // didFinish / didFail：导航收口（url/title 为当前页）
	kEvPanelContentDied  = 11, // 面板 WebContent 进程死亡（Go 侧 reload 自愈）
	kEvPanelDownloadDone = 12, // 下载完成（url 字段＝落盘路径）
	kEvPanelDownloadFail = 13, // 下载失败（url＝目标路径，title＝原因）
};
extern void goMacappPanelEvent(int kind, long long panelId, char* url, char* title);
extern void goMacappPanelResult(long long callId, int err, char* json);
extern void goMacappPanelData(long long callId, int err, void* data, int len);

// associated-object 键（delegate 保活绑定用：地址唯一即可）
static const void* gPanelNavKey = &gPanelNavKey;
static const void* gPanelDLKey = &gPanelDLKey;
@class JXPanelDownloadDelegate;

// 来源校验（文件选择回调用，实现见后）：主 frame 一律放行；子 frame 只接受与
// 顶层面页同源（scheme/host/port 全同）。
static BOOL jx_same_origin_frame(WKFrameInfo* frame, WKWebView* wv);

// ---- 下载委托：落 ~/Downloads，同名顺延不覆盖，结果回报 Go 侧记日志 ----
// （声明在前：JXPanelDelegate 的 didBecomeDownload 要 alloc 它；实现见后）
@interface JXPanelDownloadDelegate : NSObject <WKDownloadDelegate>
@property (assign) long long panelId;
@property (strong) NSURL* destination; // decideDestination 定下的落点（downloadDidFinish 读）
@end

// ---- 面板 delegate：导航收口 + WebContent 自愈 + 新窗口收敛 + 下载路由 ----
// 不做导航守卫：面板是浏览器本体（对齐 Windows 面板——外链在面板内打开是
// 它的本职；主界面守卫在 bridge_darwin.go 的 JXNavDelegate）。
// mediaGrants 是 grants 预授权的 camera/microphone 映射（mac 面板没有
// Chromium 的 Preferences 文件，授权挂在 UIDelegate 的媒体回调上）：key=host
// 模式（如 qq.com），value=允许的权限名集合。
@interface JXPanelDelegate : NSObject <WKNavigationDelegate, WKUIDelegate>
@property (assign) long long panelId;
@property (strong) NSDictionary* mediaGrants; // host 模式 → NSSet（camera/microphone）
// ---- 文件选择（webView:runOpenPanelWithParameters:…）----
// uploadURLs 是 Go 侧为「紧接着这一次点击」登记的程序化文件清单（browser_click
// 的 upload_files）；uploadState：0=无登记 1=待消费 2=已消费。没有登记时走人类
// 路径——真弹 NSOpenPanel，用户在右栏手动选文件的能力必须保留。
@property (strong) NSArray* uploadURLs;
@property (assign) int uploadState;
@property (assign) int uploadUsed;    // 真正交给页面的个数
@property (assign) int uploadDropped; // 因页面只接受单选而被丢掉的个数
@property (strong) NSOpenPanel* openPanel; // 人类路径的在途面板（导航/关闭时收掉）
- (void)jxDropPendingUpload; // 丢弃程序化清单并收掉在途面板（导航/关闭共用）
@end
@implementation JXPanelDelegate
- (void)webView:(WKWebView*)wv didFinishNavigation:(WKNavigation*)nav {
	[self reportCurrent:wv];
}
// 导航失败同样收口（带当前页状态）：等待者放行、地址栏回到当前地址——
// 与 Windows 面板 NavigationCompleted 不读 IsError 的行为对齐（失败也不悬挂）。
- (void)webView:(WKWebView*)wv didFailNavigation:(WKNavigation*)nav withError:(NSError*)error {
	[self reportCurrent:wv];
}
- (void)webView:(WKWebView*)wv didFailProvisionalNavigation:(WKNavigation*)nav withError:(NSError*)error {
	[self reportCurrent:wv];
}
- (void)reportCurrent:(WKWebView*)wv {
	NSString* u = wv.URL.absoluteString;
	NSString* t = wv.title;
	char* cu = strdup(u != nil ? u.UTF8String : "");
	char* ct = strdup(t != nil ? t.UTF8String : "");
	goMacappPanelEvent(kEvPanelNav, self.panelId, cu, ct);
	free(cu); free(ct);
}
- (void)webViewWebContentProcessDidTerminate:(WKWebView*)wv {
	goMacappPanelEvent(kEvPanelContentDied, self.panelId, NULL, NULL);
}
- (WKWebView*)webView:(WKWebView*)wv createWebViewWithConfiguration:(WKWebViewConfiguration*)cfg
        forNavigationAction:(WKNavigationAction*)action windowFeatures:(WKWindowFeatures*)wf {
	// _blank 已由文档级 userScript 收敛为原地导航；漏网的新窗口请求丢弃
	// （壳内不开第二个窗口，右栏面板是唯一的浏览面）。
	return nil;
}
- (void)webView:(WKWebView*)wv decidePolicyForNavigationAction:(WKNavigationAction*)action
        decisionHandler:(void(^)(WKNavigationActionPolicy))handler {
	if (action.shouldPerformDownload) {
		handler(WKNavigationActionPolicyDownload); // a[download] 显式下载：转下载
		return;
	}
	handler(WKNavigationActionPolicyAllow);
}
// response 侧（服务器 Content-Disposition: attachment / 不可显示 MIME 在这里才
// 知道，action 阶段看不到）：转下载，didBecomeDownload 接手。
- (void)webView:(WKWebView*)wv decidePolicyForNavigationResponse:(WKNavigationResponse*)response
        decisionHandler:(void(^)(WKNavigationResponsePolicy))handler {
	if (!response.canShowMIMEType) {
		handler(WKNavigationResponsePolicyDownload);
		return;
	}
	handler(WKNavigationResponsePolicyAllow);
}
// 下载成立（action 侧）：WKDownload 的 delegate（weak 引用）在这里挂上，
// associated 保活。
- (void)webView:(WKWebView*)wv navigationAction:(WKNavigationAction*)action didBecomeDownload:(WKDownload*)download {
	[self attachDownloadDelegate:download];
}
// 下载成立（response 侧）。
- (void)webView:(WKWebView*)wv navigationResponse:(WKNavigationResponse*)response didBecomeDownload:(WKDownload*)download {
	[self attachDownloadDelegate:download];
}
- (void)attachDownloadDelegate:(WKDownload*)download {
	JXPanelDownloadDelegate* dd = [[JXPanelDownloadDelegate alloc] init];
	dd.panelId = self.panelId;
	download.delegate = dd;
	objc_setAssociatedObject(download, gPanelDLKey, dd, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
}
// grants 预授权的媒体映射（browser_open grants → Go 侧解析成 host 模式表）：
// host 匹配（相等或 .suffix）+ 类型匹配则 Grant（等同 Chrome 的站点预授权）；
// 不匹配走 Prompt——WebKit 默认询问，不越权放行。
- (void)webView:(WKWebView*)wv requestMediaCapturePermissionForOrigin:(WKSecurityOrigin*)origin
        initiatedByFrame:(WKFrameInfo*)frame type:(WKMediaCaptureType)type
        decisionHandler:(void(^)(WKPermissionDecision))decisionHandler {
	NSString* host = origin.host;
	BOOL ok = NO;
	for (NSString* pat in self.mediaGrants) {
		BOOL hostMatch = [host isEqualToString:pat]
			|| [host hasSuffix:[@"." stringByAppendingString:pat]];
		if (!hostMatch) continue;
		NSSet* perms = [self.mediaGrants objectForKey:pat];
		BOOL hasCam = [perms containsObject:@"camera"];
		BOOL hasMic = [perms containsObject:@"microphone"];
		switch (type) {
		case WKMediaCaptureTypeCamera:            ok = hasCam; break;
		case WKMediaCaptureTypeMicrophone:        ok = hasMic; break;
		case WKMediaCaptureTypeCameraAndMicrophone: ok = hasCam && hasMic; break;
		}
		if (ok) break;
	}
	decisionHandler(ok ? WKPermissionDecisionGrant : WKPermissionDecisionPrompt);
}

// ---- 文件选择：页面要「选文件」时由我们决定给什么 ----
//
// 不弹系统面板是产品语义：AI 驱动的浏览器里，弹面板＝把活推回给人。所以页面
// 触发 <input type=file> 时，我们把 browser_click 随那次点击登记好的本地文件
// 直接交回去（WebKit 自己读字节，不经 Go 内存）。
//
// 三条纪律（都是踩坑点，踩了不会报错、只会「页面永远等」）：
//   1) completionHandler 必须异步回调（下一轮 runloop）且只调一次——WebKit 对
//      在 delegate 栈上同步回调敏感，重复回调会让页面重复触发 change；
//   2) 取消/给不出文件一律回 @[]（空数组，不是 nil）——nil 在 WebKit 里表示
//      「未处理」，页面会一直挂着；
//   3) 跨源子 frame 的请求一律拒绝：面板加载任意站点，别让第三方 iframe 借
//      我们的通道拿到文件（这就是面板这一侧唯一的「来源校验」）。
// 生命周期：导航开始（新文档＝旧请求作废）、面板关闭（delegate 即将释放）都要
// 把在途请求收成 @[]，否则 handler 悬挂、页面等不到结果。
- (void)webView:(WKWebView*)wv runOpenPanelWithParameters:(WKOpenPanelParameters*)params
        initiatedByFrame:(WKFrameInfo*)frame
        completionHandler:(void (^)(NSArray<NSURL*>*))completionHandler {
	__block BOOL called = NO;
	void (^once)(NSArray<NSURL*>*) = ^(NSArray<NSURL*>* urls) {
		if (called) return;
		called = YES;
		completionHandler(urls != nil ? urls : @[]);
	};
	if (!jx_same_origin_frame(frame, wv)) {
		NSLog(@"[macapp] 拒绝跨源子 frame 的文件选择请求（origin=%@ top=%@，回空清单）",
			frame.securityOrigin, wv.URL);
		dispatch_async(dispatch_get_main_queue(), ^{ once(@[]); });
		return;
	}
	if (self.uploadState == 1) { // 程序化清单：一次性，本次点击专享
		NSArray* list = self.uploadURLs != nil ? self.uploadURLs : @[];
		self.uploadURLs = nil;
		int dropped = 0;
		if (!params.allowsMultipleSelection && list.count > 1) {
			dropped = (int)list.count - 1;
			list = @[[list objectAtIndex:0]]; // 页面只收一个：取第一个，其余如实记丢弃
		}
		self.uploadState = 2;
		self.uploadUsed = (int)list.count;
		self.uploadDropped = dropped;
		NSLog(@"[macapp] 程序化交出 %d 个文件给页面（丢弃 %d）", self.uploadUsed, dropped);
		dispatch_async(dispatch_get_main_queue(), ^{ once(list); });
		return;
	}
	// 人类路径：真弹系统面板（用户在右栏手动上传的能力）
	NSOpenPanel* panel = [[NSOpenPanel alloc] init];
	panel.canChooseFiles = YES;
	if (@available(macOS 10.13.4, *)) { // allowsDirectories 在这之前不存在
		panel.canChooseDirectories = params.allowsDirectories;
	}
	panel.allowsMultipleSelection = params.allowsMultipleSelection;
	self.openPanel = panel;
	[panel beginWithCompletionHandler:^(NSModalResponse resp) {
		NSArray* urls = (resp == NSModalResponseOK) ? panel.URLs : @[];
		self.openPanel = nil;
		once(urls);
	}];
}

// 导航开始：上一份文档的文件选择请求作废（新文档的页面不该收到旧请求的文件）。
- (void)webView:(WKWebView*)wv didStartProvisionalNavigation:(WKNavigation*)nav {
	[self jxDropPendingUpload];
}

// 丢弃程序化清单 + 收掉在途面板。收面板会触发 begin 的 completion（结果非 OK），
// 挂着的 handler 因此收到 @[]——不会悬挂。
- (void)jxDropPendingUpload {
	if (self.uploadState == 1) {
		self.uploadState = 0;
		self.uploadURLs = nil;
	}
	NSOpenPanel* panel = self.openPanel;
	self.openPanel = nil;
	if (panel != nil) {
		[panel cancel:nil];
		[panel close];
	}
}
@end

@implementation JXPanelDownloadDelegate
- (void)download:(WKDownload*)download decideDestinationUsingResponse:(NSURLResponse*)response
        suggestedFilename:(NSString*)suggested completionHandler:(void(^)(NSURL*))completionHandler {
	NSString* name = (suggested != nil && suggested.length > 0) ? suggested
		: [NSString stringWithFormat:@"下载-%lld", (long long)[[NSDate date] timeIntervalSince1970]];
	NSString* dir = [NSSearchPathForDirectoriesInDomains(NSDownloadsDirectory, NSUserDomainMask, YES) firstObject];
	if (dir == nil) dir = NSHomeDirectory();
	NSString* ext = [name pathExtension];
	NSString* stem = [name stringByDeletingPathExtension];
	NSString* base = (ext.length > 0) ? [NSString stringWithFormat:@"%@.%@", stem, ext] : stem;
	NSFileManager* fm = [NSFileManager defaultManager];
	NSString* path = [dir stringByAppendingPathComponent:base];
	for (int n = 2; [fm fileExistsAtPath:path] && n < 1000; n++) {
		base = (ext.length > 0) ? [NSString stringWithFormat:@"%@-%d.%@", stem, n, ext]
		                        : [NSString stringWithFormat:@"%@-%d", stem, n];
		path = [dir stringByAppendingPathComponent:base];
	}
	NSURL* dest = [NSURL fileURLWithPath:path];
	self.destination = dest;
	completionHandler(dest);
}
- (void)downloadDidFinish:(WKDownload*)download {
	NSString* p = self.destination.path;
	char* cp = strdup(p != nil ? p.UTF8String : "");
	goMacappPanelEvent(kEvPanelDownloadDone, self.panelId, cp, NULL);
	free(cp);
}
- (void)download:(WKDownload*)download didFailWithError:(NSError*)error resumeData:(NSData*)resumeData {
	NSString* p = self.destination.path;
	NSString* msg = error.localizedDescription;
	char* cp = strdup(p != nil ? p.UTF8String : "");
	char* cm = strdup(msg != nil ? msg.UTF8String : "");
	goMacappPanelEvent(kEvPanelDownloadFail, self.panelId, cp, cm);
	free(cp); free(cm);
}
@end

// br_panel_create 建面板 WKWebView（主线程）。storeUUID 为空串＝共享默认
// store；blankJS 是 documentStart 注入的 _blank 收敛脚本（空串＝不注入）。
// 返回面板 handle（0=失败：主窗口未就绪）。
long long br_panel_create(const char* storeUUID, const char* blankJS) {
	@autoreleasepool {
		if (gMainWv == nil) return 0;
		WKWebViewConfiguration* cfg = [[WKWebViewConfiguration alloc] init];
		if (storeUUID != NULL && storeUUID[0] != '\0') {
			if (@available(macOS 14.0, *)) {
				// 每会话独立持久 store（macOS 14+ 的公开 API）——登录态/页面互不
				// 串台，对应 Windows 面板的 data/webview-browsers/<会话>/ profile。
				// 低于 macOS 14 退默认共享 store（功能可用，会话间共享登录态）。
				NSUUID* u = [[NSUUID alloc] initWithUUIDString:[NSString stringWithUTF8String:storeUUID]];
				if (u != nil) cfg.websiteDataStore = [WKWebsiteDataStore dataStoreForIdentifier:u];
			}
		}
		NSString* src = [NSString stringWithUTF8String:(blankJS != NULL ? blankJS : "")];
		if (src.length > 0) {
			[cfg.userContentController addUserScript:
				[[WKUserScript alloc] initWithSource:src
					injectionTime:WKUserScriptInjectionTimeAtDocumentStart
					forMainFrameOnly:YES]];
		}
		WKWebView* wv = [[WKWebView alloc] initWithFrame:NSMakeRect(0, 0, 64, 64)
			configuration:cfg];
		// 位置尺寸一律由矩形上报驱动（不随父视图自动缩放）
		[wv setAutoresizingMask:NSViewMinXMargin | NSViewMaxXMargin | NSViewMinYMargin | NSViewMaxYMargin];
		[wv setAllowsBackForwardNavigationGestures:YES]; // 双指轻扫前进/后退：mac 浏览器标准交互
		[gMainWv addSubview:wv];
		JXPanelDelegate* d = [[JXPanelDelegate alloc] init];
		long long h = tablePut(wv);
		d.panelId = h;
		[wv setNavigationDelegate:d];
		[wv setUIDelegate:d];
		objc_setAssociatedObject(wv, gPanelNavKey, d, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
		return h;
	}
}

// br_panel_set_rect 落位（主线程）。坐标换算规则（一次定死，见 Go 侧
// browser_panel_darwin.go 的文件头注释）：前端 CSS px、原点左上 y 向下；
// NSView 默认原点左下 y 向上（isFlipped=NO），父视图翻转则 CSS y 直用，
// 否则 y' = 父高 - y - h。尺度上 CSS px 与 points 天然同尺度（不乘 dpr）。
// visible=0 隐藏（setHidden）：多会话面板互斥显示与浮层让位共用。
void br_panel_set_rect(long long panelId, double x, double y, double w, double h, int visible) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		NSView* parent = [wv superview];
		if (parent == nil) return;
		NSRect pb = [parent bounds];
		double py = [parent isFlipped] ? y : (pb.size.height - y - h);
		[wv setFrame:NSMakeRect(x, py, w, h)];
		[wv setHidden:(visible ? NO : YES)];
	}
}

// 导航（主线程）。file:// 走 loadFileURL 并授权父目录（同目录相对资源可用，
// 对齐 open-view 的本地预览语义）；其余走 loadRequest（scheme 白名单不做，
// WebKit 开不了的地址会自然报错）。
void br_panel_navigate(long long panelId, const char* url) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		NSString* s = [NSString stringWithUTF8String:url];
		NSURL* u = [NSURL URLWithString:s];
		if (u == nil && s.length > 0) u = [NSURL fileURLWithPath:s];
		if (u == nil) return;
		if ([u.scheme caseInsensitiveCompare:@"file"] == NSOrderedSame) {
			[wv loadFileURL:u allowingReadAccessToURL:([u URLByDeletingLastPathComponent] ?: u)];
		} else {
			[wv loadRequest:[NSURLRequest requestWithURL:u]];
		}
	}
}

void br_panel_nav_action(long long panelId, int action) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	if (wv == nil) return;
	switch (action) {
	case 0: [wv goBack]; break;
	case 1: [wv goForward]; break;
	default: [wv reload]; break;
	}
}

void br_panel_reload(long long panelId) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	if (wv != nil) [wv reload];
}

const char* br_panel_url(long long panelId) {
	NSString* t = ((WKWebView*)tableGet(panelId)).URL.absoluteString;
	return t ? strdup(t.UTF8String) : NULL; // Go 侧 free
}
const char* br_panel_title(long long panelId) {
	NSString* t = ((WKWebView*)tableGet(panelId)).title;
	return t ? strdup(t.UTF8String) : NULL; // Go 侧 free
}

// br_json_of 把 evaluateJavaScript 的结果转成 JSON 值文本（null / "…str…" /
// true / 1.5 / {…}）。字符串经 NSJSONSerialization 转义（数组包一层再剥壳，
// 转义规则交给系统）；无法按值序列化的（DOM 节点等）返回 null——CDP
// returnByValue 同语义。
static NSString* br_json_of(id obj) {
	if (obj == nil) return @"null";
	if (obj == (id)kCFBooleanTrue) return @"true";
	if (obj == (id)kCFBooleanFalse) return @"false";
	if ([obj isKindOfClass:[NSNumber class]]) return [obj stringValue];
	if (![NSJSONSerialization isValidJSONObject:@[obj]]) return @"null";
	NSData* d = [NSJSONSerialization dataWithJSONObject:@[obj] options:0 error:nil];
	if (d == nil) return @"null";
	NSString* s = [[NSString alloc] initWithData:d encoding:NSUTF8StringEncoding];
	if (s == nil || s.length < 2) return @"null";
	return [s substringWithRange:NSMakeRange(1, s.length - 2)];
}

// evaluateJavaScript（发起须主线程；completionHandler 在主线程回）。
// err=1 时 json 字段为错误描述。
//
// 错误文本要走 userInfo 里的 WKJavaScriptExceptionMessage：localizedDescription
// 对 JS 异常只说「A JavaScript exception occurred」，页面抛的什么、在哪一行全丢
// （JSON 序列化失败之类还会给一句彻底的废话）。附带行号便于定位。
static NSString* br_js_error_text(NSError* error) {
	NSDictionary* info = error.userInfo;
	NSString* msg = [info objectForKey:@"WKJavaScriptExceptionMessage"];
	NSNumber* line = [info objectForKey:@"WKJavaScriptExceptionLineNumber"];
	if (msg == nil || ![msg isKindOfClass:[NSString class]] || msg.length == 0) {
		msg = error.localizedDescription;
		if (msg == nil) msg = @"";
		return msg;
	}
	if (line != nil && [line isKindOfClass:[NSNumber class]]) {
		return [NSString stringWithFormat:@"%@（第 %d 行）", msg, line.intValue];
	}
	return msg;
}

void br_panel_eval_js(long long panelId, const char* js, long long callId) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	if (wv == nil) {
		goMacappPanelResult(callId, 1, "");
		return;
	}
	NSString* src = [NSString stringWithUTF8String:js];
	[wv evaluateJavaScript:src completionHandler:^(id result, NSError* error) {
		NSString* j = nil;
		if (error != nil) {
			j = br_js_error_text(error);
		} else {
			j = br_json_of(result);
		}
		char* s = strdup(j.UTF8String);
		goMacappPanelResult(callId, error != nil ? 1 : 0, s);
		free(s);
	}];
}

// takeSnapshot（发起须主线程）。hasRect=1 时按 rect（CSS 点，文档坐标）截
// 指定区域——整页截图就是这么做的：先在页面里量 scrollWidth/scrollHeight，
// 再把整幅矩形交进来（WebKit 自己渲染视口外的部分，不需要我们滚动拼接）。
// snapWidth>0 时等比缩放到该输出宽度（防超长页出一张几百 MB 的图）；
// afterUpdates=1 先等一轮渲染再截（刚改完 DOM 立刻截图时避免截到旧帧，macOS
// 10.15+）。失败走结果通道（描述文本）。
void br_panel_snapshot_opts(long long panelId, int hasRect,
                            double rx, double ry, double rw, double rh,
                            double snapWidth, int afterUpdates, long long callId) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	if (wv == nil) {
		goMacappPanelResult(callId, 1, "");
		return;
	}
	WKSnapshotConfiguration* cfg = nil;
	if (hasRect || snapWidth > 0 || afterUpdates) {
		cfg = [[WKSnapshotConfiguration alloc] init];
		if (hasRect) cfg.rect = CGRectMake(rx, ry, rw, rh);
		if (snapWidth > 0) cfg.snapshotWidth = [NSNumber numberWithDouble:snapWidth];
		if (afterUpdates) {
			// afterScreenUpdates 只在 10.15+ 存在（面板本身 14+ 才用独立 store，
			// 但老系统也得能跑）
			if (@available(macOS 10.15, *)) cfg.afterScreenUpdates = YES;
		}
	}
	[wv takeSnapshotWithConfiguration:cfg completionHandler:^(NSImage* image, NSError* error) {
		if (error != nil || image == nil) {
			NSString* msg = error.localizedDescription;
			char* s = strdup(msg != nil ? msg.UTF8String : "");
			goMacappPanelResult(callId, 1, s);
			free(s);
			return;
		}
		CGImageRef cg = [image CGImageForProposedRect:nil context:nil hints:nil];
		if (cg == nil) {
			goMacappPanelResult(callId, 1, "");
			return;
		}
		// 编码必须走 NSBitmapImageRep：mac 的 NSImage 没有 UIImage 的 pngData()
		NSBitmapImageRep* rep = [[NSBitmapImageRep alloc] initWithCGImage:cg];
		NSData* png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
		if (png == nil || png.length == 0) {
			goMacappPanelResult(callId, 1, "");
			return;
		}
		// Go 侧回调内立即 C.GoBytes 拷贝（NSData 活到本 block 结束）
		goMacappPanelData(callId, 0, (void*)png.bytes, (int)png.length);
	}];
}

// br_panel_snapshot 可视区截图（旧签名，等同 opts 全零）。
void br_panel_snapshot(long long panelId, long long callId) {
	br_panel_snapshot_opts(panelId, 0, 0, 0, 0, 0, 0, 0, callId);
}

// ---- 文件选择：Go 侧登记要交给页面的本地文件 ----
//
// 时机很要紧：登记必须落在「那次点击」之前（Go 侧按主队列 FIFO 先投 set 再投
// eval，顺序天然成立），页面在点击处理中同步触发 runOpenPanel 时正好取到它。
// 清单一次性——被紧随的那一次请求消费掉，不会流到页面后来的别的 file input。
static BOOL jx_same_origin_frame(WKFrameInfo* frame, WKWebView* wv) {
	if (frame == nil || frame.isMainFrame) return YES;
	WKSecurityOrigin* o = frame.securityOrigin;
	NSURL* u = wv.URL;
	if (o == nil || u == nil) return NO;
	NSString* proto = u.scheme != nil ? u.scheme : @"";
	NSString* host = u.host != nil ? u.host : @"";
	int port = u.port != nil ? (int)u.port.intValue : 0;
	return [o.protocol isEqualToString:proto] && [o.host isEqualToString:host] && (int)o.port == port;
}

// br_panel_set_upload 登记下一次文件选择要交出的文件（JSON 字符串数组；空数组
// ＝明确取消，页面收到空清单——与用户点「取消」等价）。
void br_panel_set_upload(long long panelId, const char* pathsJSON) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		JXPanelDelegate* d = objc_getAssociatedObject(wv, gPanelNavKey);
		if (d == nil) return;
		NSString* src = [NSString stringWithUTF8String:(pathsJSON != NULL ? pathsJSON : "[]")];
		NSData* data = [src dataUsingEncoding:NSUTF8StringEncoding];
		NSArray* arr = data ? [NSJSONSerialization JSONObjectWithData:data options:0 error:nil] : nil;
		NSMutableArray* urls = [NSMutableArray array];
		for (id p in arr) {
			if (![p isKindOfClass:[NSString class]] || [p length] == 0) continue;
			[urls addObject:[NSURL fileURLWithPath:(NSString*)p]];
		}
		d.uploadURLs = urls;
		d.uploadState = 1;
		d.uploadUsed = 0;
		d.uploadDropped = 0;
	}
}

// br_panel_clear_upload 丢弃尚未被消费的登记（点击收尾用；导航/关闭另有收口）。
void br_panel_clear_upload(long long panelId) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		JXPanelDelegate* d = objc_getAssociatedObject(wv, gPanelNavKey);
		if (d == nil) return;
		if (d.uploadState == 1) {
			d.uploadState = 0;
			d.uploadURLs = nil;
		}
	}
}

// br_panel_upload_state 读登记结果：返回 0=无登记/已丢弃 1=页面还没来取
// 2=已取用；used/dropped 写交出与丢弃的个数（主线程调用）。
int br_panel_upload_state(long long panelId, int* used, int* dropped) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	JXPanelDelegate* d = wv != nil ? objc_getAssociatedObject(wv, gPanelNavKey) : nil;
	if (used != NULL) *used = 0;
	if (dropped != NULL) *dropped = 0;
	if (d == nil) return 0;
	if (used != NULL) *used = d.uploadUsed;
	if (dropped != NULL) *dropped = d.uploadDropped;
	return d.uploadState;
}

// br_panel_close 拆面板（主线程）：反挂 delegate（weak 引用，不反挂的话
// 导航/下载回调会在关闭语义之后继续发生）→ 摘视图 → 停加载 → 移除表项
// （ARC 释放 WKWebView，其 WebContent 进程由 WebKit 异步带退；delegate 随
// associated 对象一起释放）。
void br_panel_close(long long panelId) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		// 在途的文件选择请求先收成 @[]（delegate 马上要释放，不收回来的话页面
		// 的 completionHandler 永远等不到结果）
		JXPanelDelegate* d = objc_getAssociatedObject(wv, gPanelNavKey);
		if (d != nil) [d jxDropPendingUpload];
		[wv setNavigationDelegate:nil];
		[wv setUIDelegate:nil];
		[wv removeFromSuperview];
		[wv stopLoading];
		tableRemove(panelId);
	}
}

// 移除会话的持久 store（profile 回收钩子；异步，fire-and-forget）。
void br_panel_store_remove(const char* uuid) {
	@autoreleasepool {
		if (uuid == NULL || uuid[0] == '\0') return;
		NSString* s = [NSString stringWithUTF8String:uuid];
		if (@available(macOS 14.0, *)) {
			NSUUID* u = [[NSUUID alloc] initWithUUIDString:s];
			if (u == nil) return;
			[WKWebsiteDataStore removeDataStoreForIdentifier:u
				completionHandler:^(NSError* error) {
					if (error != nil) {
						NSLog(@"[macapp] 移除面板数据 store 失败: %@", error);
					}
				}];
		}
	}
}

// ================= 阶段三：AI 真实事件合成与窗口截屏 =================
//
// 【硬安全要求——这段检查不是冗余，删它等于恢复事故路径】合成键鼠事件
// （CGEvent）之前必须 AXIsProcessTrusted() 为真。2026-12-11 真实事故：某会话
// 在 AX 未授权时盲发 CGEvent，Cmd+W 把用户正在用的窗口关掉、Cmd+D 误开
// Safari——未授权的 CGEventPost 照样会发出（tccd 拦不住全部类型），且落点是
// 「当时的系统前台窗口」。守卫在 Go 侧（browserPanel.Click/TypeInto/Scroll
// 入口）统一做；本侧各合成函数 post 前再验一次（纵深防御：未来新增调用点漏
// 守卫时这条还兜得住）。
int br_panel_ax_trusted(void) { return AXIsProcessTrusted() ? 1 : 0; }

// 屏幕录制（Screen Capture）授权预检：/api/status 的「系统权限」区块与设置页
// 一键跳转的数据源。CGPreflightScreenCaptureAccess（macOS 10.15+）是纯查询
// 形态——只报告状态、不弹授权窗（弹窗的是 CGRequestScreenCaptureAccess，
// 刻意不用：探测必须零打扰）。走 dlsym 而不是直接调符号：符号在 10.15 之前
// 的系统上不存在，硬链接会在老机器上启动崩溃；解析不到返回 -1（调用方按
// 「未知」渲染，不误报未授权——与 AxTrusted 的 fail closed 语义区分开）。
typedef bool (*scPreflightFn)(void);
int br_panel_screencapture_preflight(void) {
	static scPreflightFn fn = NULL;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ fn = (scPreflightFn)dlsym(RTLD_DEFAULT, "CGPreflightScreenCaptureAccess"); });
	if (fn == NULL) return -1;
	return fn() ? 1 : 0;
}

// br_panel_screencapture_request 屏幕录制授权的主动申请形态：未授权时弹
// 系统询问窗并等用户响应；已授权时立即返回 1 不打扰。调用时机只在用户点
// 「立即申请」或安装后首次启动（permguide_darwin.go），与 preflight 的
// 零打扰分工见 Go 侧 ScreenCaptureRequest 注释。同走 dlsym（老系统无符号
// 返回 -1）。
typedef bool (*scRequestFn)(void);
int br_panel_screencapture_request(void) {
	static scRequestFn fn = NULL;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ fn = (scRequestFn)dlsym(RTLD_DEFAULT, "CGRequestScreenCaptureAccess"); });
	if (fn == NULL) return -1;
	return fn() ? 1 : 0;
}

// br_gui_session 报告当前进程是否挂在「有用户登录的 GUI 会话」上。
// 依据：CGSessionCopyCurrentDictionary()（CoreGraphics 公开 API）返回本
// session 的属性字典，kCGSSessionOnConsoleKey 键为真＝有用户在 console
// 登录；launchd headless / SSH 拉起的进程拿不到（字典 NULL 或无该键）。
// 键名不在公开头里（私有常量），但值就是字面量本身，直接按字面量取。
// 用途（tccguard_darwin.go P0-2）：TCC 授权弹窗只显示在 GUI 会话上，无
// GUI 时弹窗必然无人可点、open 会无限阻塞——读守卫据此快速失败，不等
// 5 秒超时。
int br_gui_session(void) {
	CFDictionaryRef d = CGSessionCopyCurrentDictionary();
	if (d == NULL) return 0;
	CFNumberRef v = (CFNumberRef)CFDictionaryGetValue(d, CFSTR("kCGSSessionOnConsoleKey"));
	int onConsole = 0;
	if (v != NULL) CFNumberGetValue(v, kCFNumberIntType, &onConsole);
	CFRelease(d);
	return onConsole;
}

// CGEvent 鼠标事件投递（探针4 配方：post 到 kCGHIDEventTap，isTrusted=true）。
// kind: 0=move 1=leftDown 2=leftUp。
static void jx_post_mouse(double x, double y, int kind) {
	CGEventType t = kind == 1 ? kCGEventLeftMouseDown
		: (kind == 2 ? kCGEventLeftMouseUp : kCGEventMouseMoved);
	CGEventRef e = CGEventCreateMouseEvent(NULL, t, CGPointMake(x, y), kCGMouseButtonLeft);
	if (e != NULL) {
		CGEventPost(kCGHIDEventTap, e);
		CFRelease(e);
	}
}

// br_panel_activate 把面板所在窗口提到前台（激活 + key window）。CGEvent 按
// 「系统前台 app」分发——不前置会把键鼠事件发进用户正在用的别的应用（2026-12-11
// 事故机理）。激活是异步的（AppleEvent 往返，要等主 runloop 转一圈才生效），
// 所以拆成两段：本函数只发起激活立即返回；调用方（Go 侧）等 300ms 让 runloop
// 空转处理完激活，再调 br_panel_click（那边有 isActive+isKey 的硬校验，没激
// 活成功就报错不发——绝不把事件盲发进别的 app）。
void br_panel_activate(long long panelId, long long callId) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) { goMacappPanelResult(callId, 1, "面板不存在"); return; }
		NSWindow* win = [wv window];
		if (win == nil) { goMacappPanelResult(callId, 1, "面板不在窗口上"); return; }
		if (![win isVisible]) { goMacappPanelResult(callId, 1, "主窗口当前隐藏（驻留托盘）"); return; }
		[NSApp activateIgnoringOtherApps:YES];
		[win makeKeyAndOrderFront:nil];
		goMacappPanelResult(callId, 0, "");
	}
}

// 激活就绪的硬校验（发事件前的最后一道防线）：app 非前台或窗口非 key 时
// 拒绝合成（返回 0）——此时 CGEvent 会落进别的应用，绝不能发。
static BOOL jx_panel_ready(WKWebView* wv) {
	NSWindow* win = [wv window];
	if (win == nil || ![win isVisible]) return NO;
	if (![[NSApplication sharedApplication] isActive]) return NO;
	if (![win isKeyWindow]) return NO;
	return YES;
}

// br_panel_click 在面板内合成真实鼠标点击。cssX/cssY 是页面内目标点的 CSS px
// （相对面板视口，getBoundingClientRect 算出）；iw/ih 是面板视口的 CSS 尺寸
// （innerWidth/innerHeight，JS 同批报回）——view bounds（points）÷ 视口 CSS
// 尺寸 = 页面缩放比例，坐标乘上它再换算，非 100% 缩放也不偏。
// 链路（探针4 实测验证）：CSS px × 缩放比 → AppKit view 坐标（y 翻转）→
// [view convertPoint:toView:nil]（window 坐标）→ [win convertRectToScreen:]
// （AppKit 全局，左下原点）→ 主屏高度翻转（CG 全局，左上原点）→ CGEvent
// move/down/up 序列 post 到 kCGHIDEventTap。
// 防误伤防线（按序）：AX 授权（函数段头）→ 坐标在面板 bounds 内 → 前台与
// key 状态（jx_panel_ready：未激活报错不发）。调用方须先 br_panel_activate
// 并等激活传播（见其注释）。
void br_panel_click(long long panelId, double cssX, double cssY, double iw, double ih, long long callId) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) { goMacappPanelResult(callId, 1, "面板不存在"); return; }
		if (!AXIsProcessTrusted()) { // 纵深防御（主守卫在 Go 侧，见函数段头注释）
			goMacappPanelResult(callId, 1, "需要辅助功能授权才能模拟点击/输入");
			return;
		}
		NSRect vb = [wv bounds];
		double sx = 1, sy = 1;
		if (iw > 0 && ih > 0) { // 量出来的比例（页面缩放/上报异常时不校准）
			if (vb.size.width / iw >= 0.25 && vb.size.width / iw <= 4) sx = vb.size.width / iw;
			if (vb.size.height / ih >= 0.25 && vb.size.height / ih <= 4) sy = vb.size.height / ih;
		}
		// CSS y 向下（视口原点左上）。WKWebView 的 isFlipped=YES（web 内容坐标
		// 天然 y 向下）——CSS y 直接就是 view y；若容器不翻转才做高度翻转。
		// 真机验证曾在此踩坑：默认按 not-flipped 翻转一次，点击 y 偏了整段
		// (770-目标y)，事件全部落在页面底部。
		double vx = cssX * sx;
		double vy = [wv isFlipped] ? (cssY * sy) : (vb.size.height - cssY * sy);
		if (vx < 1 || vy < 1 || vx > vb.size.width - 1 || vy > vb.size.height - 1) {
			goMacappPanelResult(callId, 1, "点击坐标在面板范围外（页面缩放或视口上报异常）");
			return;
		}
		if (!jx_panel_ready(wv)) {
			goMacappPanelResult(callId, 1, "面板窗口未在前台（激活未完成），为防误伤已取消合成");
			return;
		}
		NSWindow* win = [wv window];
		NSPoint inWin = [wv convertPoint:NSMakePoint(vx, vy) toView:nil];
		NSRect scr = [win convertRectToScreen:NSMakeRect(inWin.x, inWin.y, 0, 0)];
		NSScreen* main = [NSScreen mainScreen];
		double gx = scr.origin.x;
		double gy = main.frame.origin.y + main.frame.size.height - scr.origin.y;
		jx_post_mouse(gx, gy, 0); // move：光标可见地移到目标（AI 要点的位置看得见）
		usleep(60 * 1000);
		jx_post_mouse(gx, gy, 1); // leftDown
		usleep(80 * 1000);
		jx_post_mouse(gx, gy, 2); // leftUp
		goMacappPanelResult(callId, 0, "");
	}
}

// br_panel_insert_text 整段文本经 NSTextInputClient 通道进聚焦的输入框
// （WKWebView 实现 insertText:replacementRange:，等价 Chromium 的
// Input.insertText：不逐键、IME 提交语义、中文整段一次可插、触发 input 事件
// ——React/Vue 的 onChange 都能吃到）。前置：目标元素已由 br_panel_click 真
// 实点击聚焦（first responder 就位）。返回 0=通道不可用（WebView 未实现该
// selector），1=已投递（Go 侧后验 value 确认真生效，不假装成功）。
int br_panel_insert_text(long long panelId, const char* text) {
	WKWebView* wv = (WKWebView*)tableGet(panelId);
	if (wv == nil) return 0;
	if (![wv respondsToSelector:@selector(insertText:replacementRange:)]) return 0;
	NSString* s = [NSString stringWithUTF8String:(text != NULL ? text : "")];
	[(id)wv insertText:s replacementRange:NSMakeRange(NSNotFound, NSNotFound)]; // NSNotFound=当前插入点
	return 1;
}

// br_panel_set_grants 更新面板的媒体预授权表（grantsJSON 形如
// [{"host":"qq.com","perms":["camera","microphone"]}]，Go 侧把 Chromium 的
// origin 语法解析成 host 模式后传入）。挂在 associated delegate 上，立即生效
// ——mac 面板无 Preferences 文件，不像 Chromium 形态需要重启实例。
void br_panel_set_grants(long long panelId, const char* grantsJSON) {
	@autoreleasepool {
		WKWebView* wv = (WKWebView*)tableGet(panelId);
		if (wv == nil) return;
		JXPanelDelegate* d = objc_getAssociatedObject(wv, gPanelNavKey);
		if (d == nil) return;
		NSString* src = [NSString stringWithUTF8String:(grantsJSON != NULL ? grantsJSON : "[]")];
		NSData* data = [src dataUsingEncoding:NSUTF8StringEncoding];
		NSArray* arr = data ? [NSJSONSerialization JSONObjectWithData:data options:0 error:nil] : nil;
		NSMutableDictionary* m = [NSMutableDictionary dictionary];
		for (NSDictionary* g in arr) {
			if (![g isKindOfClass:[NSDictionary class]]) continue;
			NSString* host = [g objectForKey:@"host"];
			NSArray* perms = [g objectForKey:@"perms"];
			if (![host isKindOfClass:[NSString class]] || host.length == 0) continue;
			NSMutableSet* s = [NSMutableSet set];
			for (NSString* p in perms) {
				if ([p isKindOfClass:[NSString class]]) [s addObject:p];
			}
			[m setObject:s forKey:host];
		}
		d.mediaGrants = m;
	}
}

// ---- 窗口级截屏（panel_screenshot：右栏整块，内容类型无关） ----
//
// CGWindowListCreateImage 在 macOS 15+ SDK 已 obsoleted（编译期硬错误，不是
// deprecated 警告），所以不直接调符号，走 dlsym 运行时解析（探针3 实测：符号
// 仍存活、80ms 出图、截自己进程窗口无 TCC 拦截——不需要屏幕录制权限）。
// 不换 ScreenCaptureKit 的理由：SCK 是异步回调体系（SCScreenshotManager 异步
// + 权限模型面向「录别的窗口」），对「截自己窗口」没有收益，反而引入新框架
// 与时序复杂度；dlsym 一行解决且老机器（macOS 14）兼容面更宽。
typedef CGImageRef (*cgwlciFn)(CGRect, CGWindowListOption, CGWindowID, CGWindowImageOption);
static cgwlciFn jx_cgwlci_resolve(void) {
	static cgwlciFn fn = NULL;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ fn = (cgwlciFn)dlsym(RTLD_DEFAULT, "CGWindowListCreateImage"); });
	return fn;
}

// br_panel_capture_rect 截主窗口中「右栏矩形」的画面（panelshot 探针协议：
// 前端 JS 报 #rpanel 的 CSS px 矩形 + 视口 CSS 尺寸，见 panelshot.go）。
// 换算与截屏一次在主线程完成：CSS px ×（主 wv bounds ÷ 视口 CSS 尺寸）→
// view 坐标 → window → convertRectToScreen → CG 全局；窗口整幅截下
// （kCGWindowImageBoundsIgnoreFraming，图像=窗口 frame 物理像素，含标题栏），
// 再按「目标矩形相对窗口 frame」裁剪出右栏。结果 PNG 经 goMacappPanelData
// 回传。窗口隐藏（驻留托盘）时报错——截屏语义是「当前画面」，隐藏时没有。
void br_panel_capture_rect(double cssX, double cssY, double cssW, double cssH,
                           double iw, double ih, long long callId) {
	@autoreleasepool {
		if (gMainWin == nil || gMainWv == nil) {
			goMacappPanelResult(callId, 1, "主窗口未就绪");
			return;
		}
		if (![gMainWin isVisible]) {
			goMacappPanelResult(callId, 1, "主窗口当前隐藏（驻留托盘），先从托盘打开主界面");
			return;
		}
		cgwlciFn fn = jx_cgwlci_resolve();
		if (fn == NULL) {
			goMacappPanelResult(callId, 1, "CGWindowListCreateImage 符号不可用");
			return;
		}
		NSRect vb = [gMainWv bounds];
		double sx = 1, sy = 1;
		if (iw > 0 && ih > 0) {
			if (vb.size.width / iw >= 0.25 && vb.size.width / iw <= 4) sx = vb.size.width / iw;
			if (vb.size.height / ih >= 0.25 && vb.size.height / ih <= 4) sy = vb.size.height / ih;
		}
		// CSS px（主界面文档坐标，y 向下）→ 主 wv 的 view 坐标。主 wv 是
		// WKWebView（isFlipped=YES）：CSS y 直接就是 view y；不翻转的容器才做
		// 高度翻转（与 br_panel_click 的同一坑，同一判法）。
		double inX = cssX * sx, inY;
		if ([gMainWv isFlipped]) {
			inY = cssY * sy;
		} else {
			inY = vb.size.height - (cssY + cssH) * sy;
		}
		NSRect inView = NSMakeRect(inX, inY, cssW * sx, cssH * sy);
		NSRect inWin = [gMainWv convertRect:inView toView:nil];
		NSRect scr = [gMainWin convertRectToScreen:inWin]; // AppKit 全局（左下原点）
		NSRect wf = [gMainWin frame];
		// 图像内偏移（points）：图像原点=窗口 frame 左上；目标矩形左上相对它。
		double offX = scr.origin.x - wf.origin.x;
		double offY = (wf.origin.y + wf.size.height) - (scr.origin.y + scr.size.height);
		double scale = [[gMainWin screen] backingScaleFactor];
		if (scale < 1) scale = 1;
		CGImageRef img = fn(CGRectNull, kCGWindowListOptionIncludingWindow,
			(CGWindowID)[gMainWin windowNumber], kCGWindowImageBoundsIgnoreFraming);
		if (img == nil) {
			goMacappPanelResult(callId, 1, "截屏失败（窗口图像获取为空）");
			return;
		}
		CGRect sub = CGRectMake(offX * scale, offY * scale, scr.size.width * scale, scr.size.height * scale);
		// 裁剪矩形夹在图像范围内（换算取整可能压线 1px）
		sub = CGRectIntersection(sub, CGRectMake(0, 0, CGImageGetWidth(img), CGImageGetHeight(img)));
		if (sub.size.width < 8 || sub.size.height < 8) {
			CFRelease(img);
			goMacappPanelResult(callId, 1, "右栏矩形换算异常（裁剪区域为空）");
			return;
		}
		CGImageRef subImg = CGImageCreateWithImageInRect(img, sub);
		NSBitmapImageRep* rep = subImg ? [[NSBitmapImageRep alloc] initWithCGImage:subImg] : nil;
		NSData* png = rep ? [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}] : nil;
		if (png == nil || png.length == 0) {
			if (subImg != nil) CFRelease(subImg);
			CFRelease(img);
			goMacappPanelResult(callId, 1, "PNG 编码失败");
			return;
		}
		goMacappPanelData(callId, 0, (void*)png.bytes, (int)png.length); // Go 侧回调内立即拷贝
		if (subImg != nil) CFRelease(subImg);
		CFRelease(img);
	}
}

// 主界面 WKWebView 的当前尺寸（points）。主线程写入（建窗与 windowDidResize，
// jx_main_wv_size_refresh），Go 侧任意线程读缓存（64 位对齐 double 的读写
// 是单指令原子，撕裂风险可忽略——仅供矩形比例校准）。
static double gMainWvW = 0, gMainWvH = 0;
void br_main_wv_size(double* w, double* h) { *w = gMainWvW; *h = gMainWvH; }
void jx_main_wv_size_refresh(void) {
	if (gMainWv == nil) { gMainWvW = 0; gMainWvH = 0; return; }
	NSRect b = [gMainWv bounds];
	gMainWvW = b.size.width; gMainWvH = b.size.height;
}
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

var (
	panelCbMu  sync.Mutex
	panelCbMap = map[int64]PanelCallbacks{}

	callMu   sync.Mutex
	callNext int64
	callMap  = map[int64]chan PanelResult{}
)

// CreatePanel 建右栏面板 WKWebView（主线程调用：调用方经 DispatchAsync 投递）。
// storeUUID 为空＝共享默认 store；blankJS 是 documentStart 注入的 _blank 收敛
// 脚本。返回面板 handle。
func CreatePanel(storeUUID, blankJS string, cb PanelCallbacks) (int64, error) {
	cu := C.CString(storeUUID)
	defer C.free(unsafe.Pointer(cu))
	cj := C.CString(blankJS)
	defer C.free(unsafe.Pointer(cj))
	id := int64(C.br_panel_create(cu, cj))
	if id == 0 {
		return 0, fmt.Errorf("创建浏览器面板失败（主窗口未就绪）")
	}
	panelCbMu.Lock()
	panelCbMap[id] = cb
	panelCbMu.Unlock()
	return id, nil
}

// PanelCloseEvents 注销面板事件回调（面板关闭后迟到事件直接丢弃）。
func PanelCloseEvents(id int64) {
	panelCbMu.Lock()
	delete(panelCbMap, id)
	panelCbMu.Unlock()
}

// PanelSetRect 落位（主线程调用）。坐标为 CSS px（换算规则见桥侧注释）。
func PanelSetRect(id int64, x, y, w, h float64, visible bool) {
	C.br_panel_set_rect(C.longlong(id), C.double(x), C.double(y), C.double(w), C.double(h), b2i(visible))
}

// PanelNavigate 导航（主线程调用）。
func PanelNavigate(id int64, url string) {
	cu := C.CString(url)
	defer C.free(unsafe.Pointer(cu))
	C.br_panel_navigate(C.longlong(id), cu)
}

// PanelNavAction back=0 / forward=1 / reload=2（主线程调用）。
func PanelNavAction(id int64, action int) { C.br_panel_nav_action(C.longlong(id), C.int(action)) }

// PanelReload 重新加载（WebContent 自愈用；主线程调用）。
func PanelReload(id int64) { C.br_panel_reload(C.longlong(id)) }

// PanelURL / PanelTitle 当前地址与标题（主线程调用；strdup 的串由 Go 侧释放）。
func PanelURL(id int64) string {
	s := C.br_panel_url(C.longlong(id))
	if s == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s)
}

func PanelTitle(id int64) string {
	s := C.br_panel_title(C.longlong(id))
	if s == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s)
}

// PanelEvalJS 在面板页面执行 JS 并等结果。发起经主队列投递（WKWebView 方法
// 主线程限定）、completionHandler 也在主线程回——所以调用方必须在非主线程的
// goroutine 里等这个 channel（在主线程上等会死锁：回调跑不进来）。
// forget 在超时放弃后调用，清掉注册（迟到回调查不到就丢弃）。
func PanelEvalJS(id int64, js string) (<-chan PanelResult, func()) {
	ch, callId := panelCallNew()
	DispatchAsync(func() {
		cj := C.CString(js)
		defer C.free(unsafe.Pointer(cj))
		C.br_panel_eval_js(C.longlong(id), cj, C.longlong(callId))
	})
	return ch, panelCallForgetFn(callId)
}

// PanelSnapshot 截面板可视区 PNG（发起经主队列投递；同 PanelEvalJS 的等待纪律）。
func PanelSnapshot(id int64) (<-chan PanelResult, func()) {
	return PanelSnapshotWith(id, SnapshotOptions{})
}

// PanelSnapshotWith 带参数截图（整页/缩放/等渲染）。同 PanelSnapshot 的等待纪律。
func PanelSnapshotWith(id int64, o SnapshotOptions) (<-chan PanelResult, func()) {
	ch, callId := panelCallNew()
	DispatchAsync(func() {
		hasRect := C.int(0)
		var rx, ry, rw, rh C.double
		if o.Rect != nil {
			hasRect = 1
			rx, ry, rw, rh = C.double(o.Rect[0]), C.double(o.Rect[1]), C.double(o.Rect[2]), C.double(o.Rect[3])
		}
		au := C.int(0)
		if o.AfterScreenUpdates {
			au = 1
		}
		C.br_panel_snapshot_opts(C.longlong(id), hasRect, rx, ry, rw, rh,
			C.double(o.Width), au, C.longlong(callId))
	})
	return ch, panelCallForgetFn(callId)
}

// PanelSetUpload 登记「紧接着这一次点击」要交给页面文件选择框的本地文件
// （空清单＝明确取消，页面收到空数组）。调用方须保证随后立刻发起那次点击：
// 两者都经主队列投递，FIFO 顺序天然成立；清单一次性，被紧随的那一次
// runOpenPanel 消费（导航或面板关闭时丢弃）。
//
// C 字符串必须在投递的闭包里创建并释放：在闭包外 CString + defer free 的话，
// 闭包真正执行时那块内存早被释放了（读到的内容全看运气）。
func PanelSetUpload(id int64, paths []string) {
	b, err := json.Marshal(paths)
	if err != nil {
		return
	}
	s := string(b)
	DispatchAsync(func() {
		cs := C.CString(s)
		defer C.free(unsafe.Pointer(cs))
		C.br_panel_set_upload(C.longlong(id), cs)
	})
}

// PanelClearUpload 丢弃未被消费的登记（点击收尾用）。
func PanelClearUpload(id int64) {
	DispatchAsync(func() { C.br_panel_clear_upload(C.longlong(id)) })
}

// PanelUploadState 读登记结果（主线程往返）：state 0=无登记/已丢弃 1=页面还没
// 来取 2=已取用；used/dropped 是真正交出的个数与因页面只收单选而丢掉的个数。
func PanelUploadState(id int64) (state, used, dropped int) {
	done := make(chan [3]int, 1)
	DispatchAsync(func() {
		var u, d C.int
		st := int(C.br_panel_upload_state(C.longlong(id), &u, &d))
		done <- [3]int{st, int(u), int(d)}
	})
	select {
	case r := <-done:
		return r[0], r[1], r[2]
	case <-time.After(5 * time.Second):
		return 0, 0, 0
	}
}

// PanelClose 拆面板（经主队列投递；正常关闭路径用）。
func PanelClose(id int64) {
	DispatchAsync(func() { C.br_panel_close(C.longlong(id)) })
	PanelCloseEvents(id)
}

// PanelReleaseSync 拆面板（同步直调，仅主线程：前端重建收尾
// releaseAfterMainLoopGone——旧 runloop 已停时投递会堆积到新 runloop，就地同步拆）。
func PanelReleaseSync(id int64) {
	C.br_panel_close(C.longlong(id))
	PanelCloseEvents(id)
}

// RemovePanelStore 删除该会话的 WKWebsiteDataStore 持久数据（profile 回收
// 钩子；异步 fire-and-forget，可在任意 goroutine 调用）。
func RemovePanelStore(uuid string) {
	if uuid == "" {
		return
	}
	DispatchAsync(func() {
		cu := C.CString(uuid)
		defer C.free(unsafe.Pointer(cu))
		C.br_panel_store_remove(cu)
	})
}

// ---- 阶段三：真实事件合成 / 媒体预授权 / 窗口截屏 ----

// AxTrusted 报告辅助功能（Accessibility）授权状态——合成键鼠事件的硬前置
// （未授权时盲发 CGEvent 会误伤用户当时的前台窗口，2026-12-11 真实事故，
// 见 browser_panel_darwin.go 的守卫）。任意 goroutine 可调（纯查询）。
func AxTrusted() bool { return C.br_panel_ax_trusted() != 0 }

// ScreenCapturePreflight 报告屏幕录制（Screen Capture）授权状态——cua 截屏
// 的硬前置，/api/status 的 sysperms 字段数据源。known=false 表示查询不了
// （老系统无符号，dlsym 解析不到）：界面按「未知」渲染，不误报未授权。
// 纯查询、不触发任何系统弹窗（预检形态，见 C 侧注释）。任意 goroutine 可调。
func ScreenCapturePreflight() (granted, known bool) {
	v := int(C.br_panel_screencapture_preflight())
	return v == 1, v >= 0
}

// ScreenCaptureRequest 主动申请屏幕录制授权：未授权时弹系统询问窗（等用户
// 响应才返回），已授权时立即返回 true 不打扰——与 Preflight 的分工：探测零
// 打扰（status 现查），申请只在用户点「立即申请」/安装后首启触发时调
// （permguide_darwin.go）。known=false＝老系统无该符号（查不了）。注意：
// 用户点了「允许」后 macOS 仍要求本进程重启才真正开始捕获（系统规定），
// 界面文案如实体提示。
func ScreenCaptureRequest() (granted, known bool) {
	v := int(C.br_panel_screencapture_request())
	return v == 1, v >= 0
}

// PermProbeSupported 本构建能否查询系统授权状态：带壳（cgo）构建可以；
// 无壳（CGO_ENABLED=0）桩返回 false——/api/status 据此区分「未授权」与
// 「查询不了」，不把后者误报成前者。
const PermProbeSupported = true

// HasGUISession 报告当前进程是否挂在「有用户登录的 GUI 会话」上——TCC
// 授权弹窗只显示在 GUI 会话上，无 GUI（launchd 后台/SSH 拉起）时弹窗无人
// 可点、触发 TCC 的 open 会无限阻塞。读守卫（tccguard_darwin.go P0-2）
// 据此把超时缩短到亚秒级快速失败，不等 5 秒。依据见 C 侧 br_gui_session
// 注释（CGSessionCopyCurrentDictionary 的 kCGSSessionOnConsoleKey）。
// 任意 goroutine 可调（纯查询，无 GUI 时立即返回）。
func HasGUISession() bool { return C.br_gui_session() != 0 }

// PanelActivate 把面板窗口提到前台（激活+key window）。激活是异步的（要等主
// runloop 转一圈），所以与事件合成拆两段：调用方 activate → 等 300ms（此时主
// 线程空转、激活事件处理完）→ PanelClick/PanelScroll（那边有前台硬校验，没
// 激活成功就报错不发）。等待纪律同 PanelClick。
func PanelActivate(id int64) (<-chan PanelResult, func()) {
	ch, callId := panelCallNew()
	DispatchAsync(func() {
		C.br_panel_activate(C.longlong(id), C.longlong(callId))
	})
	return ch, panelCallForgetFn(callId)
}

// PanelClick 在面板内合成真实鼠标点击（CGEvent，isTrusted=true）。cssX/cssY
// 是页面内目标点 CSS px，iw/ih 是面板视口 CSS 尺寸（缩放校准用）。发起经主
// 队列投递（坐标换算与窗口前置都在主线程），回执经 channel——调用方在非主
// 线程 goroutine 上等（同 PanelEvalJS 的等待纪律）。
func PanelClick(id int64, cssX, cssY, iw, ih float64) (<-chan PanelResult, func()) {
	ch, callId := panelCallNew()
	DispatchAsync(func() {
		C.br_panel_click(C.longlong(id), C.double(cssX), C.double(cssY),
			C.double(iw), C.double(ih), C.longlong(callId))
	})
	return ch, panelCallForgetFn(callId)
}

// PanelInsertText 整段文本经 NSTextInputClient 进聚焦输入框（主线程投递；
// 通道不可用时返回错误——调用方负责后验真生效）。同步回执（无异步回调），
// 经 dispatch 闭包内的 done channel 返回。
func PanelInsertText(id int64, text string) error {
	done := make(chan bool, 1)
	DispatchAsync(func() {
		ct := C.CString(text)
		defer C.free(unsafe.Pointer(ct))
		done <- C.br_panel_insert_text(C.longlong(id), ct) != 0
	})
	select {
	case ok := <-done:
		if !ok {
			return fmt.Errorf("面板文本输入通道不可用（WebView 未实现 NSTextInputClient.insertText）")
		}
		return nil
	case <-time.After(10 * time.Second):
		return fmt.Errorf("输入投递超时（主线程繁忙）")
	}
}

// PanelSetGrants 更新面板的媒体预授权表（JSON：[{"host":"qq.com","perms":
// ["camera","microphone"]}]）。主线程投递，立即生效（mac 面板无 Preferences
// 文件，不需要像 Chromium 形态那样重启实例）。
func PanelSetGrants(id int64, grantsJSON string) {
	// C 字符串在闭包里创建（投递的闭包晚于本函数返回执行，外面 CString + defer
	// free 会读到已释放内存——同 PanelSetUpload 的坑）
	DispatchAsync(func() {
		cj := C.CString(grantsJSON)
		defer C.free(unsafe.Pointer(cj))
		C.br_panel_set_grants(C.longlong(id), cj)
	})
}

// PanelCaptureRect 截主窗口中指定矩形（CSS px，主界面文档坐标，panelshot
// 的探针协议）的画面，返回 PNG。发起经主队列投递，数据经 goMacappPanelData
// 回传（同 PanelSnapshot 的通道）。等待纪律同 PanelEvalJS。
func PanelCaptureRect(cssX, cssY, cssW, cssH, iw, ih float64) (<-chan PanelResult, func()) {
	ch, callId := panelCallNew()
	DispatchAsync(func() {
		C.br_panel_capture_rect(C.double(cssX), C.double(cssY), C.double(cssW), C.double(cssH),
			C.double(iw), C.double(ih), C.longlong(callId))
	})
	return ch, panelCallForgetFn(callId)
}

// MainWvSize 主界面 WKWebView 尺寸（points；读缓存无阻塞）。
func MainWvSize() (float64, float64) {
	var w, h C.double
	C.br_main_wv_size(&w, &h)
	return float64(w), float64(h)
}

// ---- 内部：callId 注册表 ----

func panelCallNew() (<-chan PanelResult, int64) {
	ch := make(chan PanelResult, 1)
	callMu.Lock()
	callNext++
	id := callNext
	callMap[id] = ch
	callMu.Unlock()
	return ch, id
}

func panelCallForgetFn(id int64) func() {
	return func() {
		callMu.Lock()
		delete(callMap, id)
		callMu.Unlock()
	}
}

// panelResultDeliver 结果送达（callback_darwin.go 调；送完即自摘）。
func panelResultDeliver(callId int64, r PanelResult) {
	callMu.Lock()
	ch := callMap[callId]
	delete(callMap, callId)
	callMu.Unlock()
	if ch != nil {
		ch <- r
	}
}

// panelEventDispatch 面板事件分发（callback_darwin.go 调，主线程栈上）。
func panelEventDispatch(kind int, panelId int64, url, title string) {
	panelCbMu.Lock()
	cb, ok := panelCbMap[panelId]
	panelCbMu.Unlock()
	if !ok {
		return
	}
	switch kind {
	case 10: // kEvPanelNav
		if cb.NavDone != nil {
			cb.NavDone(url, title)
		}
	case 11: // kEvPanelContentDied
		if cb.ContentDied != nil {
			cb.ContentDied()
		}
	case 12: // kEvPanelDownloadDone
		if cb.DownloadDone != nil {
			cb.DownloadDone(url)
		}
	case 13: // kEvPanelDownloadFail
		if cb.DownloadFail != nil {
			cb.DownloadFail(url, title)
		}
	}
}

func b2i(b bool) C.int {
	if b {
		return 1
	}
	return 0
}
