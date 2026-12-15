//go:build !darwin

package main

// 整包安装包的平台分派（非 darwin 侧）：pickInstaller 挑 exe 的 Windows
// 语义、下载完成后交给系统默认程序运行。mac 的 .dmg/.pkg 挑选与安装接力
// 在 update_installer_darwin.go。

import (
	"fmt"
	"strings"
)

// pickInstaller 从附件里挑安装包：优先名字含「安装包」的 .exe，其次任意
// .exe。都没有返回空串——客户端就没有可下载物，横幅只提示不发版。
// sourceURL 是本次检查用的发布源地址：Gitea 的 browser_download_url 由
// 服务端 ROOT_URL 生成，若哪天被配回局域网地址，这里按发布源的同
// scheme/host 改写，保证手机等外网设备拿到的永远是可下载的公网地址。
// （darwin 的 .dmg/.pkg 挑选在 update_installer_darwin.go。）
func pickInstaller(assets []releaseAsset, sourceURL string) string {
	fallback := ""
	for _, a := range assets {
		n := strings.ToLower(a.Name)
		if !strings.HasSuffix(n, ".exe") {
			continue
		}
		url := publicizeURL(a.BrowserDownloadURL, sourceURL)
		if strings.Contains(a.Name, "安装包") || strings.Contains(strings.ToLower(a.Name), "setup") || strings.Contains(n, "installer") {
			return url
		}
		if fallback == "" {
			fallback = url
		}
	}
	return fallback
}

// launchInstallerFinal downloadAndRunInstaller 下载完成后交给系统默认程序
// 运行（安装包 exe 即安装器接管）。darwin 的挂载/校验/替换接力在
// update_installer_darwin.go。
func (a *App) launchInstallerFinal(final string) error {
	if err := openPathWithDefaultApp(final); err != nil {
		return fmt.Errorf("安装包已下载但启动失败: %w", err)
	}
	return nil
}
