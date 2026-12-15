//go:build darwin

package main

// runtimeBlockReject 平台分派（macOS）：沿用既有纯 macOS 纯度检查
// （darwinRuntimeBlockReject，见 update_runtime.go）。
func runtimeBlockReject(unzipped string) string {
	return darwinRuntimeBlockReject(unzipped)
}

// rememberRejectedRuntimeBlock macOS 维持既有行为：拒绝后不落任何标记——
// 版本线相同的坏块由 tag/baseline 出口天然跳过，跨版本线的重拉交给服务端
// 修块解决（不改 mac 侧历史行为）。
func rememberRejectedRuntimeBlock(rt, version string) {}
