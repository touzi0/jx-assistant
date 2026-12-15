//go:build !windows && !darwin

package main

// runtimeBlockReject 平台分派（linux/android）：暂不设纯度防线，保持现状
// 放行——误发块由后续 findRootWith 结构校验（需含本平台解释器）兜底。
func runtimeBlockReject(unzipped string) string { return "" }

func rememberRejectedRuntimeBlock(rt, version string) {}
