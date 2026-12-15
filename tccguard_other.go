//go:build !darwin

package main

// 非 macOS 平台的占位实现：Windows/Linux/安卓没有 TCC 弹窗机制，open/stat
// 不存在「无人值守挂死」的形态，读操作行为与引入守卫前完全一致——直接透传，
// 零超时、零额外 goroutine。签名与 tccguard_darwin.go 保持一致，tools.go 的
// env* 本地分支因此跨平台同码，平台差异全收在 build tag 两侧。

import "os"

func readFileGuarded(p string) ([]byte, error) { return os.ReadFile(p) }

func statGuarded(p string) (os.FileInfo, error) { return os.Stat(p) }

func listDirGuarded(p string) ([]os.DirEntry, error) { return os.ReadDir(p) }

// walkRootGuarded 非 mac 平台不存在挂起点，恒放行（零开销）。
func walkRootGuarded(root string) error { return nil }
