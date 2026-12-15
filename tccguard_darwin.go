//go:build darwin

package main

// macOS TCC（隐私保护）读守卫：文件系统读操作的超时保护。
//
// 背景（2026-12-11 manager 会话事故，mac-notes/ai-ux-issues.md A1/P0-1）：
// list_dir 读 ~/Desktop 等 TCC 保护目录且本应用未授权时，macOS 不报错，而是
// 弹授权窗等用户点「允许」——open(2) 在内核里阻塞。无人值守（夜间/后台）时
// 弹窗永远没人点，工具调用无限挂死（事故挂了 8 分钟直到用户手动打断）。Go 的
// os.Open/os.Stat 是同步阻塞且无法取消，工具层必须自己加超时。
//
// 机制（只覆盖「首次触达」的挂起点）：TCC 的目录域（桌面/文稿/下载各是一个
// 授权项）授权一次覆盖整棵子树，未授权时挂点集中在第一次 open。因此：
//   - 读文件/列目录：os.Open 带超时（挂点所在），打开成功后的读内容/枚举不再
//     超时——授权已确认，慢读（大文件、巨型目录）不会被误判成 TCC 挂死；
//   - stat 整体带超时（无 IO 量，不存在慢路径误伤）；
//   - 目录树遍历（envWalkSkip 的 filepath.Walk）只在进树前对 root 做一次 open
//     探测：root 打开成功即代表该目录域可读，子树枚举不会再弹新窗
//     （filepath.Walk 不跟符号链接，跳不进别的 TCC 域）。
//
// 取舍（超时后 goroutine 的归宿）：超时返回错误后，仍在等弹窗结果的 goroutine
// 阻塞在 syscall 上无法取消（Go 的阻塞系统调用不可中断）。这是可接受的：结果
// channel 带缓冲，用户最终在弹窗上做出选择后 open 返回、goroutine 投递完结果
// 即退出；用户一直不点则它一直等（几 KB 栈，不泄漏不膨胀）。换来的是工具层
// 不挂死、错误可读可指路——这正是本守卫的目的。
//
// 超时不重试、不静默：一次超时就返回带指引的错误（去哪里授权、或改用工作区
// 路径）。再试还是挂，重试没有意义。
//
// 无 GUI 会话的快速失败（P0-2，同根因补强）：launchd 后台/SSH 拉起的进程
// 不在 GUI 登录会话上，TCC 授权弹窗显示不出来、必然无人可点——这种情况
// 值不得等 5 秒，守卫把时限缩到亚秒级（fsTCCHeadlessTimeout），错误文案
// 也换成「无 GUI 会话」版。注意不能一概直接拒绝：无 GUI 但已授权的路径
// open 是毫秒级正常返回（launchd 定时任务读已授权目录是正当场景），短超时
// 既快速失败又不误伤。会话形态查 macapp.HasGUISession
// （CGSessionCopyCurrentDictionary 的 kCGSSessionOnConsoleKey）。

import (
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"jxassistant/macapp"
)

// fsTCCReadTimeout TCC 挂起怀疑阈值：mac 上 open/stat 超过该时长仍无结果，
// 按「受隐私保护且未授权（弹窗无人点）」返回可读错误。本地盘正常 open 是
// 亚毫秒级，5 秒绰绰有余；慢卷上的读内容/枚举不在此列（见文件头：那些不限
// 时）。做成常量便于调整。
const fsTCCReadTimeout = 5 * time.Second

// fsTCCHeadlessTimeout 无 GUI 登录会话（launchd 后台/SSH 拉起）时的快速
// 失败时限：弹窗必然无人可点，不值得等主超时；已授权路径毫秒级返回不受
// 影响（800ms 对本地盘 open 足够宽裕）。
const fsTCCHeadlessTimeout = 800 * time.Millisecond

// guiSessionProbe 当前进程是否挂在有用户登录的 GUI 会话上。做成包级 var
// 是为测试可注入（真机形态不可构造）；产品路径恒用 macapp.HasGUISession。
var guiSessionProbe = macapp.HasGUISession

// tccReadErr 超时错误的统一文案：说清「为什么挂」与「怎么办」，别让模型把
// 它当普通 IO 错误去重试（再试还是挂）。
func tccReadErr(p string, d time.Duration) error {
	return fmt.Errorf("读取 %s 超时（%v 无响应）：该路径可能受 macOS 隐私保护（TCC）且本应用未获授权——首次访问会弹系统授权窗等待确认，无人点击便一直等待。请在「系统设置 → 隐私与安全性 → 文件与文件夹」（或「完全磁盘访问权限」）里给「坚祥数字助理」授权后重试，或改用工作区内路径", p, d)
}

// tccHeadlessErr 无 GUI 会话版错误文案：弹窗无人可点是形态本身的问题，
// 指引换到「有用户登录的会话里跑」或「预先完成授权」。
func tccHeadlessErr(p string, d time.Duration) error {
	return fmt.Errorf("读取 %s 失败（%v 内无响应）：当前进程不在 GUI 登录会话上（launchd 后台/SSH 拉起），macOS 的隐私授权弹窗无人可点——未授权的受保护路径会无限等待。请改在有用户登录的会话里运行，或先在「系统设置 → 隐私与安全性 → 文件与文件夹」（或「完全磁盘访问权限」）里给「坚祥数字助理」授权", p, d)
}

// guardedRead 读操作的产品入口：按会话形态选时限（有 GUI＝主超时，无 GUI＝
// 快速失败），超时文案也随之。fn 里的错误原样透传（不是 TCC 问题就不掺和）。
func guardedRead[T any](p string, fn func() (T, error)) (T, error) {
	if guiSessionProbe() {
		return guardedCall(p, fsTCCReadTimeout, fn)
	}
	return guardedCallErr(p, fsTCCHeadlessTimeout, fn, tccHeadlessErr)
}

// guardedCall 在 d 内等 fn 的结果，超时用 errFn 生成错误。泛型是内部实现
// 细节，对外入口是 guardedRead 与下方的 *Guarded 系列。
func guardedCall[T any](p string, d time.Duration, fn func() (T, error)) (T, error) {
	return guardedCallErr(p, d, fn, tccReadErr)
}

// guardedCallErr guardedCall 的错误构造器可定制版（headless 分支换文案用）。
func guardedCallErr[T any](p string, d time.Duration, fn func() (T, error), errFn func(string, time.Duration) error) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1) // 缓冲 1：超时路径里 fn goroutine 完成后仍能投递并退出
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(d):
		var zero T
		return zero, errFn(p, d)
	}
}

// openGuarded 打开文件/目录（TCC 挂点带超时）。打开成功后由调用方负责
// Close；后续的读内容/枚举不设超时（见文件头机制说明）。
func openGuarded(p string) (*os.File, error) {
	return guardedRead(p, func() (*os.File, error) {
		return os.Open(p)
	})
}

// readFileGuarded 读整个文件：open 带 TCC 超时，打开成功后读内容不限时
// （大文件慢读不是 TCC 挂死）。与 os.ReadFile 等价。
func readFileGuarded(p string) ([]byte, error) {
	f, err := openGuarded(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// statGuarded 文件元信息（整体带超时：stat 无 IO 量，不存在慢路径误伤）。
func statGuarded(p string) (os.FileInfo, error) {
	return guardedRead(p, func() (os.FileInfo, error) {
		return os.Stat(p)
	})
}

// listDirGuarded 列目录：open 带超时 + 枚举不限时（巨型目录的枚举是慢不是
// 挂）。与 os.ReadDir 语义一致：错误同源于 open，条目按文件名排序
// （os.ReadDir 内部同样显式排序，readdir 的目录序不保证按名，别依赖它）。
func listDirGuarded(p string) ([]os.DirEntry, error) {
	f, err := openGuarded(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	es, rerr := f.ReadDir(-1)
	if es != nil {
		sort.Slice(es, func(i, j int) bool { return es[i].Name() < es[j].Name() })
	}
	return es, rerr
}

// walkRootGuarded 目录树遍历前的 root 探测（open 即关）：TCC 按目录域授权，
// root 打开成功后子树枚举不会再弹新窗；open 挂在授权弹窗上时给出可读错误，
// 而不是让整棵 filepath.Walk 无限停住。
func walkRootGuarded(root string) error {
	f, err := openGuarded(root)
	if err != nil {
		return err
	}
	return f.Close()
}
