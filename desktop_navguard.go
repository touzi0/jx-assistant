package main

// 导航守卫的判定与出壳动作（平台无关）：Windows 壳（desktop_navguard_windows.go
// 的 NavigationStarting）与 mac 壳（desktop_darwin.go 的 decidePolicyForNavigationAction
// → macapp Handlers.NavAllow）共用同一份判定，两平台的拦截语义不会漂移。

import (
	"log"
	"net/url"
	"strings"
)

// navGuardAllow 判定顶层导航目标是否允许留在主 WebView 内：本机服务源
// （127.0.0.1/localhost/[::1] 任意端口）与内部页（about/data/blob/devtools）
// 放行；其余（外网、内网他机、file: 等）一律出壳。解析不了的导航不放行，
// 拦下最安全。
func navGuardAllow(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "about", "data", "blob", "devtools":
		return true
	case "http", "https":
		h := u.Hostname()
		return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
	}
	return false
}

// navGuardOpen 把拦下的目标交给系统默认浏览器。回调栈上不阻塞，异步执行；
// 只转 http/https——其余 scheme（file: 等）没有安全的系统去处，仅拦截记日志。
func navGuardOpen(u string) {
	low := strings.ToLower(u)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		log.Printf("[导航守卫] 非 http(s) 目标不转浏览器，仅拦截: %s", u)
		return
	}
	go func() {
		defer panelRecover("导航守卫转系统浏览器")
		if err := openPathWithDefaultApp(u); err != nil {
			log.Printf("[导航守卫] 系统浏览器打开失败: %v（%s）", err, u)
		}
	}()
}
