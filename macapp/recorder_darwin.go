//go:build darwin && cgo

package macapp

/*
// 演示记录器（操作录制器）的三个采集层（macOS）：
//   ① 全局键鼠监听：CGEventTap（kCGSessionEventTap + ListenOnly）挂在专用
//      pthread 的 runloop 上。回调只做「组事件 → 无阻塞调 Go 投递」（对照
//      recorder_windows.go 的钩子分工——慢活全在 Go worker）；自家面板
//      jx_post_mouse 与 cua 注入的事件按事件来源过滤（来源进程号/来源状态），
//      AI 的点击不混进用户的演示（探针实测：合成事件 sourceState=0、
//      srcPID=自己；真硬件事件带 kCGEventSourceStateHIDSystemState=1）。
//   ② 截屏：ScreenCaptureKit 优先（macOS 14+，captureImageWithFilter 返回
//      CGImage；主屏 filter 会话内缓存，免得每次截图都拉 SCShareableContent），
//      dlsym 运行时取 CGWindowListCreateImage 兜底（SDK 15+ 已 obsoleted 该
//      符号、编译期硬错，只能 dlsym；macOS 14.x 也走这条路）。两条路都出
//      CGImage → RGBA 位图上下文 → packed RGBA 交 Go 编 PNG（与 Windows 的
//      产物形态一致）。
//   ③ 录音：AVAudioEngine inputNode tap 采原生格式（交织成 float32 交 Go），
//      Go 侧降混 + 重采样到 16kHz/单声道/16bit；麦克风授权经 AVCaptureDevice
//      authorizationStatus（纯查询）/requestAccessForMediaType（触发系统弹窗）。
// 另有三个小探测：UCKeyTranslate 按当前键盘布局翻译按键字符（CGEventKeyboard
// GetUnicodeString 探针实测不认 Shift/Caps，弃用）、AX 前台应用与聚焦窗口
// 标题（worker 的 400ms 轮询用，带 0.6s 消息超时防前台应用挂死拖住 worker）、
// IsSecureEventInputEnabled（dlsym；Secure Input 开启时键盘事件根本不进
// tap——mac 特有的盲区，如实上报给 worker 记备注）。
//
// 线程约定：RecTapStart/RecTapStop/RecShootScreen/RecAudioStart/RecAudioStop
// 可在任意 goroutine 调用（tap 自带专用线程；SCK/AVAudioEngine 自管理线程）；
// goRecTapEvent 在 tap 线程、goRecAudioFrame 在 AVAudioEngine 渲线程被调——
// 两个 Go 入口都只做「拷贝 + 非阻塞投递」，渲染线程上绝不能慢。
//
// cgo 的每个文件 preamble 是独立编译的 C 翻译单元：本文件自带全部 import，
// 与 bridge_darwin.go/panel_darwin.go 只共享 #cgo 编译参数（框架拼接），C 符号
// 一律 rec 前缀 / gRec 前缀防跨翻译单元撞名。
#cgo LDFLAGS: -framework ScreenCaptureKit -framework AVFoundation -framework Carbon
#import <Cocoa/Cocoa.h>
#import <AVFoundation/AVFoundation.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <Carbon/Carbon.h>
#import <pthread.h>
#import <dlfcn.h>
#import <string.h>
#import <stdlib.h>
#import <unistd.h>

// Go 回调入口（实现见 recorder_cb_darwin.go 的 //export；原型与那边一致）。
extern void goRecTapEvent(int kind, int a, int x, int y);
extern void goRecAudioFrame(float* data, int frames, int channels, double rate);

// tap 事件 kind（与 Go 侧对齐；mouseUp/mouseMoved 订阅但按 Windows 语义不记）
enum {
	kRecKeyD   = 0, // keyDown（a=keycode）
	kRecKeyU   = 1, // keyUp
	kRecMouseD = 2, // mouseDown（a=button 0左 1右 2中 3/4侧；x/y=CG 全局坐标）
	kRecMouseU = 3, // mouseUp（不投递）
	kRecWheel  = 4, // scrollWheel（a=deltaAxis1）
	kRecMove   = 5, // mouseMoved（不投递）
};

// ---- tap 生命周期（专用 pthread + 分片 runloop） ----
static CFMachPortRef gRecTapPort = NULL;
static CFRunLoopRef gRecTapLoop = NULL;
static pthread_t gRecTapThread;
static dispatch_semaphore_t gRecTapReady = NULL; // 就绪信号（成功/失败各投一次）
static dispatch_semaphore_t gRecTapDone = NULL;  // 线程退出信号（stop/弃置等）
static int gRecTapRC = 0;                        // 线程就绪结果（0 成功，负数失败）
static volatile int gRecTapRunning = 0;          // 线程在跑
static volatile int gRecTapAbandon = 0;          // 弃置：分片循环见标志即退
static volatile int gRecTapArmed = 0;            // Go 侧在录（回调快速过滤）
static int64_t gRecSelfPID = 0;

// 注入过滤：来源进程是自己（面板 jx_post_mouse 同进程合成）或来源状态非
// HID 系统态（CGEventPost 出来的合成事件——跨进程的 cua/voicetype 注入也
// 命中；真硬件事件带 kCGEventSourceStateHIDSystemState）。
static BOOL recTapInjected(CGEventRef ev) {
	return CGEventGetIntegerValueField(ev, kCGEventSourceUnixProcessID) == gRecSelfPID ||
		CGEventGetIntegerValueField(ev, kCGEventSourceStateID) != kCGEventSourceStateHIDSystemState;
}

static CGEventRef recTapCallback(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void *info) {
	if (!gRecTapArmed || !event) return event;
	switch (type) {
	case kCGEventTapDisabledByTimeout:
		// 回调太慢被系统超时摘 tap：立即重挂（listen-only 丢几毫秒事件可
		// 接受，整段监听不能丢）
		if (gRecTapPort) CGEventTapEnable(gRecTapPort, true);
		return event;
	case kCGEventKeyDown:
	case kCGEventKeyUp:
		if (recTapInjected(event)) return event;
		goRecTapEvent(type == kCGEventKeyDown ? kRecKeyD : kRecKeyU,
			(int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 0, 0);
		return event;
	case kCGEventFlagsChanged: {
		// 修饰键的按下/抬起都是 flagsChanged（不是 keyDown/keyUp）：按
		// keycode 认键、按事件 flags 认新状态，转成等价 keyDown/keyUp 投递
		//——Go worker 用与 Windows 完全同款的「VK+Up」修饰键状态机。
		// CapsLock 状态位（alphaShift）同理，状态制而非翻转计数、不怕漏事件。
		if (recTapInjected(event)) return event;
		int kc = (int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode);
		CGEventFlags fl = CGEventGetFlags(event);
		BOOL down;
		switch (kc) {
		case 0x38: case 0x3C: down = (fl & kCGEventFlagMaskShift) != 0; break;
		case 0x3B: case 0x3E: down = (fl & kCGEventFlagMaskControl) != 0; break;
		case 0x3A: case 0x3D: down = (fl & kCGEventFlagMaskAlternate) != 0; break;
		case 0x36: case 0x37: down = (fl & kCGEventFlagMaskCommand) != 0; break;
		case 0x39: down = (fl & kCGEventFlagMaskAlphaShift) != 0; break;
		default: down = YES; break; // 未知修饰键（Fn 等）：按按下投递，Go 无表不记
		}
		goRecTapEvent(down ? kRecKeyD : kRecKeyU, kc, 0, 0);
		return event;
	}
	case kCGEventLeftMouseDown:
	case kCGEventRightMouseDown:
	case kCGEventOtherMouseDown: {
		if (recTapInjected(event)) return event;
		CGPoint p = CGEventGetLocation(event); // CG 全局坐标（左上原点、points）
		goRecTapEvent(kRecMouseD, (int)CGEventGetIntegerValueField(event, kCGMouseEventButtonNumber),
			(int)p.x, (int)p.y);
		return event;
	}
	case kCGEventScrollWheel: {
		if (recTapInjected(event)) return event;
		// 惯性滚动（continuous）成串小事件、与滚轮“格”不同语义，不记
		//（Windows 也没有惯性滚动）；Go worker 再做 400ms 同向合并。
		if (CGEventGetIntegerValueField(event, kCGScrollWheelEventIsContinuous)) return event;
		int d = (int)CGEventGetIntegerValueField(event, kCGScrollWheelEventDeltaAxis1);
		if (d == 0) return event;
		goRecTapEvent(kRecWheel, d, 0, 0);
		return event;
	}
	default:
		// mouseMoved/mouseUp 照 Windows 语义不记（move 125Hz 刷屏、up 无信息）
		return event;
	}
}

static void *recTapThreadEntry(void *unused) {
	gRecTapLoop = CFRunLoopGetCurrent();
	CGEventMask mask = (1 << kCGEventKeyDown) | (1 << kCGEventKeyUp) |
		(1 << kCGEventLeftMouseDown) | (1 << kCGEventLeftMouseUp) |
		(1 << kCGEventRightMouseDown) | (1 << kCGEventRightMouseUp) |
		(1 << kCGEventOtherMouseDown) | (1 << kCGEventOtherMouseUp) |
		(1 << kCGEventScrollWheel) | (1 << kCGEventMouseMoved) |
		(1 << kCGEventFlagsChanged);
	gRecTapPort = CGEventTapCreate(kCGSessionEventTap, kCGHeadInsertEventTap,
		kCGEventTapOptionListenOnly, mask, recTapCallback, NULL);
	if (gRecTapPort == NULL) {
		gRecTapRC = -2; // 创建失败（多半缺辅助功能授权）：就绪即退、自清
		if (gRecTapReady) dispatch_semaphore_signal(gRecTapReady);
		if (gRecTapDone) dispatch_semaphore_signal(gRecTapDone);
		return NULL;
	}
	CFRunLoopSourceRef src = CFMachPortCreateRunLoopSource(NULL, gRecTapPort, 0);
	CFRunLoopAddSource(gRecTapLoop, src, kCFRunLoopCommonModes);
	gRecTapRC = 0;
	if (gRecTapReady) dispatch_semaphore_signal(gRecTapReady); // 就绪：开始跑 runloop
	// 0.5s 分片跑 runloop：stop 的 abandon 标志最迟半秒生效，且彻底消除
	// “CFRunLoopStop 打在 Run 之前”的竞态（分片循环每圈都看标志）。
	while (!gRecTapAbandon) {
		CFRunLoopRunInMode(kCFRunLoopDefaultMode, 0.5, false);
	}
	CFRunLoopRemoveSource(gRecTapLoop, src, kCFRunLoopCommonModes);
	CFRelease(src);
	CFMachPortInvalidate(gRecTapPort);
	CFRelease(gRecTapPort);
	gRecTapPort = NULL;
	gRecTapRunning = 0;
	if (gRecTapDone) dispatch_semaphore_signal(gRecTapDone);
	return NULL;
}

void br_rec_tap_stop(void) {
	gRecTapArmed = 0;
	if (!gRecTapRunning || !gRecTapDone) {
		return; // 没在跑（start 从未成功或线程已自清）
	}
	gRecTapAbandon = 1;
	if (gRecTapLoop) CFRunLoopStop(gRecTapLoop); // 立刻唤醒 0.5s 分片等待
	if (dispatch_semaphore_wait(gRecTapDone, dispatch_time(0, 3 * NSEC_PER_SEC)) == 0) {
		pthread_join(gRecTapThread, NULL);
		gRecTapDone = NULL;
	}
	// 3 秒仍没退（理论上到不了）：不 join 不 release（泄漏换安全），线程
	// 退出时对已释放信号量 signal 是 use-after-free——宁可泄漏。
	gRecTapLoop = NULL;
	gRecTapAbandon = 0;
}

// br_rec_tap_start 起监听线程并等就绪（上限 3 秒）。0 成功；-1 就绪超时；
// -2 CGEventTapCreate 失败；-3 线程起不来。
int br_rec_tap_start(void) {
	br_rec_tap_stop(); // 幂等：清掉上一轮（正常为 no-op）
	if (gRecTapRunning) return -4;
	gRecSelfPID = getpid();
	gRecTapArmed = 1;
	gRecTapAbandon = 0;
	gRecTapRC = -1;
	gRecTapReady = dispatch_semaphore_create(0);
	gRecTapDone = dispatch_semaphore_create(0);
	if (pthread_create(&gRecTapThread, NULL, recTapThreadEntry, NULL) != 0) {
		gRecTapArmed = 0;
		gRecTapReady = NULL;
		gRecTapDone = NULL;
		return -3;
	}
	dispatch_semaphore_wait(gRecTapReady, dispatch_time(0, 3 * NSEC_PER_SEC));
	gRecTapReady = NULL;
	int rc = gRecTapRC;
	if (rc != 0) {
		// 失败（或就绪迟到）：弃置并等线程自清。tap 创建失败路径毫秒级退出；
		// 迟到成功路径由分片循环的 abandon 标志收掉（≤0.5s）。
		gRecTapAbandon = 1;
		if (gRecTapLoop) CFRunLoopStop(gRecTapLoop);
		if (dispatch_semaphore_wait(gRecTapDone, dispatch_time(0, 2 * NSEC_PER_SEC)) == 0) {
			pthread_join(gRecTapThread, NULL);
			gRecTapRunning = 0;
			gRecTapDone = NULL;
		}
		gRecTapArmed = 0;
		gRecTapAbandon = 0;
	}
	return rc;
}

// ---- 截屏：SCK 优先（14+），dlsym CGWindowListCreateImage 兜底 ----

static SCContentFilter* gRecSCFilter = nil; // 会话内缓存（RecShotReset 清）
static size_t gRecSCW = 0, gRecSCH = 0;

void br_rec_sc_reset(void) { gRecSCFilter = nil; gRecSCW = 0; gRecSCH = 0; }

// recSCSetup 拉一次 SCShareableContent（3 秒上限），锁定主屏的 filter 与
// 1x 目标尺寸。显示列表可能随用户插拔显示器变化——每个录制会话开始时重置。
static int recSCSetup(void) {
	if (@available(macOS 14.0, *)) {
		__block SCContentFilter* f = nil;
		__block size_t w = 0, h = 0;
		__block BOOL ok = NO;
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		[SCShareableContent getShareableContentWithCompletionHandler:^(SCShareableContent* content, NSError* error) {
			if (content) {
				CGDirectDisplayID main = CGMainDisplayID();
				for (SCDisplay* d in content.displays) {
					if (d.displayID == main) {
						f = [[SCContentFilter alloc] initWithDisplay:d excludingWindows:@[]];
						w = (size_t)d.width; // points = 1x 像素
						h = (size_t)d.height;
						ok = YES;
						break;
					}
				}
			}
			dispatch_semaphore_signal(sem);
		}];
		dispatch_semaphore_wait(sem, dispatch_time(0, 3 * NSEC_PER_SEC));
		if (ok && f != nil) {
			gRecSCFilter = f;
			gRecSCW = w;
			gRecSCH = h;
			return 0;
		}
		return -1;
	}
	return -2; // SCK 不可用（< 14.0）：走兜底
}

static CGImageRef recSCKCapture(void) {
	if (@available(macOS 14.0, *)) {
		if (gRecSCFilter == nil) {
			if (recSCSetup() != 0) return NULL;
		}
		__block CGImageRef img = NULL;
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		SCStreamConfiguration* cfg = [[SCStreamConfiguration alloc] init];
		cfg.width = gRecSCW;
		cfg.height = gRecSCH;   // 1x：视网膜 2x 的 5K 屏单张数 MB、400 张上限
		cfg.showsCursor = YES;  // 会吃 GB 级磁盘；GDI 截屏带光标，对齐
		[SCScreenshotManager captureImageWithFilter:gRecSCFilter configuration:cfg
			completionHandler:^(CGImageRef image, NSError* error) {
				if (image) img = CGImageRetain(image);
				dispatch_semaphore_signal(sem);
			}];
		dispatch_semaphore_wait(sem, dispatch_time(0, 5 * NSEC_PER_SEC));
		return img; // 调用方 CGImageRelease
	}
	return NULL;
}

typedef CGImageRef (*cgwlciFn)(CGRect, CGWindowListOption, CGWindowID, CGWindowImageOption);
static cgwlciFn recCGLCIFn(void) {
	static cgwlciFn fn = NULL;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ fn = (cgwlciFn)dlsym(RTLD_DEFAULT, "CGWindowListCreateImage"); });
	return fn;
}

static CGImageRef recCGLCICapture(void) {
	cgwlciFn fn = recCGLCIFn();
	if (fn == NULL) return NULL;
	// 主屏全域、OnScreenOnly 窗口合成；NominalResolution=1x（与 SCK 口径一致）
	return fn(CGDisplayBounds(CGMainDisplayID()), kCGWindowListOptionOnScreenOnly,
		kCGNullWindowID, kCGWindowImageDefault | kCGWindowImageNominalResolution);
}

// jxRecCG2RGBA CGImage 画进 RGBA8 位图上下文（y 翻转）→ packed RGBA。
// 返回 malloc 缓冲（调用方 free），w/h 经出参带回。
static void* jxRecCG2RGBA(CGImageRef img, size_t* wOut, size_t* hOut) {
	size_t w = CGImageGetWidth(img), h = CGImageGetHeight(img);
	if (w < 8 || h < 8) return NULL;
	void* buf = malloc(w * h * 4);
	if (buf == NULL) return NULL;
	CGColorSpaceRef cs = CGColorSpaceCreateDeviceRGB();
	CGContextRef ctx = CGBitmapContextCreate(buf, w, h, 8, w * 4, cs,
		kCGImageAlphaPremultipliedLast | kCGBitmapByteOrder32Host); // 内存序 RGBA
	CGColorSpaceRelease(cs);
	if (ctx == NULL) {
		free(buf);
		return NULL;
	}
	CGContextTranslateCTM(ctx, 0, (CGFloat)h);
	CGContextScaleCTM(ctx, 1, -1); // CGImage 第 0 行在顶部位图上下文要翻转
	CGContextDrawImage(ctx, CGRectMake(0, 0, w, h), img);
	CGContextRelease(ctx);
	*wOut = w;
	*hOut = h;
	return buf;
}

// br_rec_shoot 截主屏（SCK 优先、dlsym CGWLCI 兜底）。成功时 *out 指向
// malloc 的 packed RGBA（Go 拷贝后调 br_rec_free 释放），w/h 为像素尺寸。
int br_rec_shoot(void** out, size_t* wOut, size_t* hOut) {
	CGImageRef img = recSCKCapture();
	if (img == NULL) img = recCGLCICapture();
	if (img == NULL) return -1;
	void* buf = jxRecCG2RGBA(img, wOut, hOut);
	CFRelease(img); // SCK 路径 retain 过一次；CGWLCI 路径 Create 规则——都该放
	if (buf == NULL) return -1;
	*out = buf;
	return 0;
}

void br_rec_free(void* p) { free(p); }

// ---- 麦克风授权与 AVAudioEngine 采集 ----

static AVAudioEngine* gRecEng = nil;
static volatile int gRecAudioOn = 0;

// br_rec_mic_status 纯查询：0 未确认（从未问过）1 受限 2 已拒绝 3 已授权。
int br_rec_mic_status(void) {
	return (int)[AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio];
}

// br_rec_mic_request 主动申请：触发系统弹窗并阻塞等用户点（已授权时立即
// 返回）。返回 1=已授权 0=拒绝。无人点弹窗时 360 秒上限兜底退出——所有
// 调用方（起录 90s / 权限引导 120s）都等不到这里就先按「未确认」返回；
// 这条只是别把申请线程无限挂死的保险丝。
int br_rec_mic_request(void) {
	if (br_rec_mic_status() == 3) return 1;
	__block BOOL granted = NO;
	dispatch_semaphore_t sem = dispatch_semaphore_create(0);
	[AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio completionHandler:^(BOOL g) {
		granted = g;
		dispatch_semaphore_signal(sem);
	}];
	dispatch_semaphore_wait(sem, dispatch_time(0, 360 * NSEC_PER_SEC));
	return granted ? 1 : 0;
}

// br_rec_audio_start 开麦采集（AVAudioEngine inputNode tap）。0 成功；
// -1 没有可用输入设备（台式机无麦克风等）；-2 引擎启动失败（设备被占用等）；
// -3 ObjC 异常（收口绝不外抛）。
int br_rec_audio_start(void) {
	if (gRecAudioOn) return 0;
	NSError* err = nil;
	@try {
		gRecEng = [[AVAudioEngine alloc] init];
		AVAudioInputNode* in = gRecEng.inputNode;
		AVAudioFormat* fmt = [in outputFormatForBus:0];
		if (fmt == nil || fmt.sampleRate <= 0 || fmt.channelCount <= 0) {
			gRecEng = nil;
			return -1;
		}
		int ch = (int)fmt.channelCount;
		double rate = fmt.sampleRate;
		// 8192 帧 ≈ 170ms@48k：tap 缓冲建议区间 100-400ms（AVAudioNode.h），
		// Go 侧按 100ms 整帧化，帧长由 Go 拼齐、C 侧任意帧长都接。
		[in installTapOnBus:0 bufferSize:8192 format:nil block:^(AVAudioPCMBuffer* buf, AVAudioTime* when) {
			if (!gRecAudioOn || buf == nil) return;
			uint32_t frames = buf.frameLength;
			if (frames == 0 || frames > 65536) return;
			// 渲线程上只做交织拷贝 + 交给 Go（Go 侧降混/重采样在锁内同步完成，
			// µs 级）；float32 平面（常规）/交织/int16 三种排布都接。
			float* inter = (float*)malloc((size_t)frames * (size_t)ch * sizeof(float));
			if (inter == NULL) return;
			if (buf.format.commonFormat == AVAudioPCMFormatFloat32 && !buf.format.interleaved) {
				for (uint32_t i = 0; i < frames; i++) {
					for (int c = 0; c < ch; c++) inter[i * ch + c] = buf.floatChannelData[c][i];
				}
			} else if (buf.format.commonFormat == AVAudioPCMFormatFloat32) {
				memcpy(inter, buf.audioBufferList->mBuffers[0].mData, (size_t)frames * (size_t)ch * sizeof(float));
			} else if (buf.format.commonFormat == AVAudioPCMFormatInt16) {
				int16_t* src = buf.int16ChannelData[0];
				if (src == NULL) { free(inter); return; }
				for (uint32_t i = 0; i < frames; i++) {
					for (int c = 0; c < ch; c++) inter[i * ch + c] = (float)src[i * ch + c] / 32768.0f;
				}
			} else {
				free(inter);
				return;
			}
			goRecAudioFrame(inter, (int)frames, ch, rate);
			free(inter);
		}];
		[gRecEng prepare];
		if (![gRecEng startAndReturnError:&err]) {
			[in removeTapOnBus:0];
			gRecEng = nil;
			return -2;
		}
		gRecAudioOn = 1;
		return 0;
	} @catch (NSException* ex) {
		gRecEng = nil;
		return -3;
	}
}

void br_rec_audio_stop(void) {
	gRecAudioOn = 0; // 先停投递：在途回调即刻变 no-op
	if (gRecEng != nil) {
		@try {
			[gRecEng stop];
			[gRecEng.inputNode removeTapOnBus:0];
		} @catch (NSException* ex) { } // 收尾路径绝不外抛
		gRecEng = nil;
	}
}

// ---- 按键字符翻译（UCKeyTranslate，按当前键盘布局） ----

// br_rec_key_char (keyCode, shift, caps) → 可打印字符（UTF-8，malloc；无
// 可打印字符返回 NULL——控制字符/死键/无布局都归 NULL，Go 侧走键名表）。
char* br_rec_key_char(int keyCode, int shift, int caps) {
	TISInputSourceRef src = TISCopyCurrentKeyboardInputSource();
	if (src == NULL) return NULL;
	CFDataRef layoutData = (CFDataRef)TISGetInputSourceProperty(src, kTISPropertyUnicodeKeyLayoutData);
	char* ret = NULL;
	if (layoutData != NULL) {
		const UCKeyboardLayout* ucl = (const UCKeyboardLayout*)CFDataGetBytePtr(layoutData);
		UInt32 dead = 0;
		UniChar out[8] = {0};
		UniCharCount cnt = 0;
		UInt32 mods = 0;
		// modifierKeyState 是 EventRecord.modifiers 右移 8 位的低位字节
		//（UnicodeUtilities.h 文档原文）：bit1=Shift(0x02)、bit2=CapsLock(0x04)
		//——探针实测 0x02 出大写字母；Carbon 的 shiftKey(0x0200) 全宽值在这里
		// 反而不对，现代 SDK 也已摘掉这些常量，直接写字面量。
		if (shift) mods |= 0x02;
		if (caps) mods |= 0x04;
		OSStatus st = UCKeyTranslate(ucl, (UInt16)keyCode, kUCKeyActionDown, mods,
			LMGetKbdType(), kUCKeyTranslateNoDeadKeysMask, &dead, 8, &cnt, out);
		if (st == noErr && cnt > 0 && !(cnt == 1 && out[0] < 0x20)) {
			CFStringRef s = CFStringCreateWithCharacters(NULL, out, cnt);
			if (s != NULL) {
				CFIndex max = CFStringGetMaximumSizeForEncoding(CFStringGetLength(s), kCFStringEncodingUTF8) + 1;
				ret = (char*)malloc((size_t)max);
				if (ret != NULL) CFStringGetCString(s, ret, max, kCFStringEncodingUTF8);
				CFRelease(s);
			}
		}
	}
	CFRelease(src);
	return ret; // 调用方 br_rec_free
}

// ---- 前台应用与聚焦窗口标题（AX；worker 400ms 轮询用） ----

// br_rec_front_title 返回 "应用 — 窗口标题"（哪个有留哪个；都无返回 NULL；
// malloc，调用方 br_rec_free）。AX 是跨进程 IPC——每个元素都压 0.6 秒消息
// 超时，防前台应用挂死拖住 worker（总上限 ~1.8s，事件通道有 512 缓冲兜着）。
char* br_rec_front_title(void) {
	if (!AXIsProcessTrusted()) return NULL; // 无授权查不了：调用方按无标题处理
	AXUIElementRef sys = AXUIElementCreateSystemWide();
	if (sys == NULL) return NULL;
	AXUIElementSetMessagingTimeout(sys, 0.6);
	char* ret = NULL;
	CFTypeRef appRef = NULL;
	if (AXUIElementCopyAttributeValue(sys, kAXFocusedApplicationAttribute, &appRef) == kAXErrorSuccess && appRef != NULL) {
		AXUIElementRef app = (AXUIElementRef)appRef;
		AXUIElementSetMessagingTimeout(app, 0.6);
		pid_t pid = 0;
		char appBuf[256] = {0};
		if (AXUIElementGetPid(app, &pid) == kAXErrorSuccess && pid > 0) {
			NSRunningApplication* ra = [NSRunningApplication runningApplicationWithProcessIdentifier:pid];
			NSString* n = ra.localizedName;
			if (n != nil) {
				const char* u = [n UTF8String];
				if (u != NULL) strncpy(appBuf, u, sizeof(appBuf) - 1);
			}
		}
		CFTypeRef winRef = NULL;
		char winBuf[512] = {0};
		if (AXUIElementCopyAttributeValue(app, kAXFocusedWindowAttribute, &winRef) == kAXErrorSuccess && winRef != NULL) {
			AXUIElementRef win = (AXUIElementRef)winRef;
			AXUIElementSetMessagingTimeout(win, 0.6);
			CFTypeRef t = NULL;
			if (AXUIElementCopyAttributeValue(win, kAXTitleAttribute, &t) == kAXErrorSuccess && t != NULL) {
				if (CFGetTypeID(t) == CFStringGetTypeID()) {
					CFStringGetCString((CFStringRef)t, winBuf, sizeof(winBuf), kCFStringEncodingUTF8);
				}
				CFRelease(t);
			}
			CFRelease(winRef);
		}
		CFRelease(appRef);
		if (appBuf[0] != '\0' && winBuf[0] != '\0') {
			asprintf(&ret, "%s — %s", appBuf, winBuf);
		} else if (appBuf[0] != '\0') {
			ret = strdup(appBuf);
		} else if (winBuf[0] != '\0') {
			ret = strdup(winBuf);
		}
	}
	CFRelease(sys);
	return ret;
}

// ---- Secure Input 探测 ----

// br_rec_secure_input：Secure Event Input 开启时（密码框/授权弹窗聚焦）键盘
// 事件根本不进 tap——mac 特有盲区，如实上报（worker 记 note 事件提醒材料
// 读者这段键盘输入不可见）。1=开启 0=未开启 -1=查不了（按未开启处理）。
int br_rec_secure_input(void) {
	int (*fn)(void) = (int(*)(void))dlsym(RTLD_DEFAULT, "IsSecureEventInputEnabled");
	if (fn == NULL) return -1;
	return fn();
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// RecSupported 本构建是否具备录制器的三个采集层（无壳 CGO_ENABLED=0 构建
// 没有 ObjC 桥，恒 false——主包 recorderSupported 据此在端点/状态提前公告）。
const RecSupported = true

// RecTapEvent tap 投递的原始事件（Go 侧聚合前的形态）：
// Kind 用 macapp 私有约定：0=keyDown 1=keyUp 2=mouseDown 3=mouseUp 4=wheel
// 5=mouseMove（3/5 由 C 侧按 Windows 语义直接丢弃，不会出现在这里）。
type RecTapEvent struct {
	Kind, A, X, Y int
}

var (
	recTapMu   sync.Mutex
	recTapSink func(RecTapEvent)

	recAudioMu   sync.Mutex
	recAudioSink func(inter []float32, channels int, rate float64)
)

// RecTapStart 起全局键鼠监听。sink 在 tap 线程上被调（只做拷贝 + 非阻塞
// 投递，绝不能慢）。缺辅助功能授权时 CGEventTapCreate 失败，返回可读错误。
func RecTapStart(sink func(RecTapEvent)) error {
	if sink == nil {
		return errors.New("录制监听未注册回调")
	}
	rc := C.br_rec_tap_start()
	if rc != 0 {
		return fmt.Errorf("全局键鼠监听启动失败（错误码 %d；常见原因是「辅助功能」未授权）——请到 系统设置 → 隐私与安全性 → 辅助功能 勾选「坚祥数字助理」后重试", int(rc))
	}
	recTapMu.Lock()
	recTapSink = sink
	recTapMu.Unlock()
	return nil
}

// RecTapStop 停监听（摘 tap、收线程；最多等 3 秒）。
func RecTapStop() {
	recTapMu.Lock()
	recTapSink = nil
	recTapMu.Unlock()
	C.br_rec_tap_stop()
}

// recTapDispatch 供 //export 包装调用（tap 线程上下文，非阻塞）。
func recTapDispatch(kind, a, x, y int) {
	recTapMu.Lock()
	f := recTapSink
	recTapMu.Unlock()
	if f != nil {
		f(RecTapEvent{Kind: kind, A: a, X: x, Y: y})
	}
}

// RecShotReset 重置截屏会话缓存（SCK 的主屏 filter/目标尺寸）：每个录制
// 会话开始时调一次，用户换/插显示器后重锁主屏。
func RecShotReset() {
	C.br_rec_sc_reset()
}

// RecShootScreen 截主屏：packed RGBA 字节 + 像素宽高（Go 侧编 PNG）。
// 失败返回可读错误（SCK 与 dlsym 兜底都没出图——屏幕录制授权被收回等）。
func RecShootScreen() (pix []byte, w, h int, err error) {
	var out unsafe.Pointer
	var cw, chh C.size_t
	if rc := C.br_rec_shoot(&out, &cw, &chh); rc != 0 {
		return nil, 0, 0, errors.New("截屏失败（ScreenCaptureKit 与 CGWindowListCreateImage 均未出图，屏幕录制授权可能已失效）")
	}
	defer C.br_rec_free(out)
	w, h = int(cw), int(chh)
	n := w * h * 4
	if n <= 0 || w > 20000 || h > 20000 {
		return nil, 0, 0, errors.New("截屏尺寸异常")
	}
	return C.GoBytes(out, C.int(n)), w, h, nil
}

// RecMicStatus 麦克风授权状态（AVCaptureDevice）：0 未确认（从未问过）、
// 1 受限、2 已拒绝、3 已授权。纯查询零弹窗。
func RecMicStatus() int {
	return int(C.br_rec_mic_status())
}

// RecMicRequest 主动触发麦克风授权弹窗并等用户答复（已授权立即返回）。
// timeout 是 Go 侧等待上限（弹窗没人点时按「未确认」先行返回）；C 侧另有
// 95 秒硬上限兜底让申请线程最终退出。
func RecMicRequest(timeout time.Duration) (granted, answered bool) {
	ch := make(chan bool, 1)
	go func() { ch <- C.br_rec_mic_request() == 1 }()
	select {
	case g := <-ch:
		return g, true
	case <-time.After(timeout):
		return false, false
	}
}

// RecAudioStart 开麦采集（AVAudioEngine inputNode tap）。onFrame 在引擎
// 渲线程上被调：收到原生格式的交织 float32（channels/rate 描述它），Go 侧
// 自行降混 + 重采样到 16kHz/单声道/16bit。返回错误＝无可用麦克风（调用方
// 降级为纯键鼠+截图，与 Windows 的无麦降级同语义）。
func RecAudioStart(onFrame func(inter []float32, channels int, rate float64)) error {
	if onFrame == nil {
		return errors.New("录音未注册回调")
	}
	recAudioMu.Lock()
	recAudioSink = onFrame
	recAudioMu.Unlock()
	rc := C.br_rec_audio_start()
	if rc != 0 {
		recAudioMu.Lock()
		recAudioSink = nil
		recAudioMu.Unlock()
		return fmt.Errorf("麦克风采集启动失败（错误码 %d；1=没有输入设备 2=设备被占用/引擎启动失败）", int(rc))
	}
	return nil
}

// RecAudioStop 停采集（停引擎、摘 tap；已注册的 onFrame 不再被调）。
func RecAudioStop() {
	C.br_rec_audio_stop()
}

// recAudioDispatch 供 //export 包装调用（渲线程上下文；拷贝后同步交给 sink，
// 返回后 C 侧才 free 缓冲）。
func recAudioDispatch(data *C.float, frames, channels C.int, rate C.double) {
	if data == nil || frames <= 0 || channels <= 0 {
		return
	}
	n := int(frames) * int(channels)
	s := unsafe.Slice((*float32)(unsafe.Pointer(data)), n)
	cp := append([]float32(nil), s...)
	recAudioMu.Lock()
	f := recAudioSink
	recAudioMu.Unlock()
	if f != nil {
		f(cp, int(channels), float64(rate))
	}
}

// RecKeyChar 按当前键盘布局翻译 (keyCode, shift, caps) 的可打印字符；
// 没有可打印字符返回 ""（调用方走键名表兜底）。
func RecKeyChar(keyCode uint32, shift, caps bool) string {
	var sc, cc C.int
	if shift {
		sc = 1
	}
	if caps {
		cc = 1
	}
	p := C.br_rec_key_char(C.int(int32(keyCode)), sc, cc)
	if p == nil {
		return ""
	}
	defer C.br_rec_free(unsafe.Pointer(p))
	return C.GoString(p)
}

// RecFrontTitle 前台应用与聚焦窗口标题（"应用 — 标题"）；查不到返回空。
func RecFrontTitle() string {
	p := C.br_rec_front_title()
	if p == nil {
		return ""
	}
	defer C.br_rec_free(unsafe.Pointer(p))
	return C.GoString(p)
}

// RecSecureInput Secure Event Input 是否开启（查不了按未开启处理）。
func RecSecureInput() bool {
	return C.br_rec_secure_input() == 1
}
