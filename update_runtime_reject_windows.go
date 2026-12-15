//go:build windows

package main

import "path/filepath"

// runtimeBlockReject 平台分派（Windows）：runtime 块只认纯 Windows 运行时
// （运行时根下只有 python/ 平台目录），mac/linux/android 及混杂包一律
// 说人话拒绝——与 mac 侧 darwinRuntimeBlockReject 对称。
func runtimeBlockReject(unzipped string) string {
	return windowsRuntimeBlockReject(unzipped)
}

// rememberRejectedRuntimeBlock 拒绝后的记忆：补写块版本标记（.version），
// runtimeBlockSkipReason 下轮判 same 直接跳过——通道误发的坏块不能每轮
// 轮询都重拉几百 MB；服务端修复后 bump 版本号重发即可正常下载应用。
// 注意只补标记、不写应用记账（updateBlockState.Runtime）：块从没被真正
// 应用过，记账语义必须留给成功的应用路径。
func rememberRejectedRuntimeBlock(rt, version string) {
	_ = writeMark(filepath.Join(rt, runtimeMarkerName), version)
}
