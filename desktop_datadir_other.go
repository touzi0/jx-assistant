//go:build !darwin

package main

// 非 macOS 平台的编译占位：运行时不会走到（main.go 在 anchored 块无条件
// 调用，mac 之外的桌面形态 DataDir 仍按「exe 旁」的既有语义走），但
// Windows/Linux/安卓构建仍需要符号存在。
func darwinAnchorDataDir(cfg *Config) {}
