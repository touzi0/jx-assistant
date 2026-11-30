// 服务端地址的证书策略（2026-11-30 用户口径，第三次修订：判据从"目标主机类型"
// 改成"环节"——这个地址是从哪来的）：
//
// 背景：自建 jxai-server 部署在企业内网时，绝大多数场景**拿不到公网证书**——要么
// https 自签，要么证书只签了某个域名、用 IP 访问必然报
// `x509: cannot validate certificate for 192.168.0.210 because it doesn't contain
// any IP SANs`。以前这类连接会被 TLS 校验拦死，向导里只显示"连不上"，让人误以为
// 是端口/防火墙（2026-10-26 实测有人怀疑 2227 的 UDP 没放行，其实端口全通）。
//
// 规则（按**地址来源**判定，不看"谁在连接"）：
//
//	**发现环节**（局域网 UDP 广播带回的地址）→ **公网 IP 保持严格校验**
//	    广播是无凭据的：任何一台机器（甚至跨网段/隧道过来的）都能抢答"我就是
//	    服务器"，把一个公网 IP 塞给我们。公网 IP 通常也没有匹配的证书，所以这类
//	    目标自然连不上——正是我们要的。这是我们唯一真正担心的风险。
//	**其他所有环节** → **一律放宽：任意 IP + 自签/无证书都能连**
//	    远程网关（wss 拨号）、外网模型渠道、公告、市场、更新、语音、反馈、企业
//	    小程序代理、用户自己填进向导的服务器地址……出差在外用公网 IP/域名连公司
//	    服务器也靠它（用户口径：担心的是"通过公网 IP 给我们发服务器连接"，而不是
//	    公网 IP 本身）。
//	**域名**（jxaizz.com、企业自建域名、api.deepseek.com…）→ 两个环节都跳过校验
//	    域名只可能来自可信渠道——打包时写死的总服务器地址、向导里客户自己填的
//	    地址、公告下发的地址；证书不是它们的安全边界（内网自建服务根本申请不到
//	    证书）。
//	**内网/回环/链路本地 IP**（192.168/16、10/8、172.16/12、127/8、169.254/16、
//	    ::1、fe80::/10、fc00::/7）→ 两个环节都跳过校验
//	    同上；流量仍在 TLS 加密里，比把它降级成 http 安全得多。
//
// 为什么判"地址来源"而不判"谁在连接"：发现与使用在代码里是**分开的两步**——向导
// 先 POST /api/wizard/discover 拿候选地址（UDP 应答），用户点"连接"是紧接着的第二个
// 请求；同步器收到 UDP 变更广播后，也是在另一轮里才去拉公告、做迁移。所以"发现环节"
// 没法用调用点标识，只能由**广播带回来的地址**标识：markDiscovered 把它们登记几分钟
//（发现→连接是同一个动作里的秒级窗口），这期间对它的连接按发现口径走，过期回到普通
// 口径——地址一旦进了配置（用户点了连接、同步迁移成功），它就不再是"广播刚给的"了。
// 总服务器查询（/registry/lookup）不算发现环节：它走的是本地配置的总服务器地址
//（域名/内网），不是"谁都能抢答"的广播。
//
// 代价（明确接受）：域名与内网一律不验证书；发现环节之外对公网 IP 也不验证书，
// 第三方 API（deepseek/zhipu 等）理论上可被中间人冒充。客户端只主动连"用户配置/
// 公告下发的服务端"与这些官方 API，接受该取舍；想整体收紧时把 relaxedTLSFor 里
// tlsSceneGeneral 的分支去掉即可（回到逐目标判类型的老口径）。

package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// tlsScene 证书口径的场景：判据是"地址来自哪个环节"（见文件头）。
type tlsScene int

const (
	// tlsSceneGeneral 发现环节之外的**所有**环节：远程网关/WSS 拨号、外网模型渠道、
	// 公告、市场、更新、语音、反馈、企业小程序代理、用户手填的向导地址……一律放宽。
	tlsSceneGeneral tlsScene = iota

	// tlsSceneDiscovery 局域网 UDP 广播发现环节（广播应答/变更广播带回的地址）：
	// 只有这类地址上的公网 IP 要证书严格——广播谁都能抢答。
	tlsSceneDiscovery
)

// relaxedTLSFor 该主机在该环节下是否跳过证书校验（判据见文件头）。
func relaxedTLSFor(host string, scene tlsScene) bool {
	host = normHost(host)
	if scene == tlsSceneGeneral {
		return true // 发现环节之外一律放宽：任意 IP + 自签/无证书都支持
	}
	if host == "" {
		return false // 发现环节里连目标都不明的，按严格办
	}
	if ip := net.ParseIP(host); ip != nil {
		return !isPublicIP(ip) // 内网/回环/链路本地/未指定照旧放宽，只有公网 IP 要求证书
	}
	return true // 域名（含单标签内网名）：来源可信，免校验
}

// isPublicIP 公网单播 IP——发现环节唯一要守的目标。做成变量是为了可测：本机没有
// 公网地址，端到端验证发现口径的严格性时把回环当成公网（其余走真实拨号与握手）。
var isPublicIP = func(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified()
}

/* ---------- 广播发现来源的地址登记（判"环节"的唯一依据） ---------- */

// discoveryMarkTTL 登记有效期：发现→连接是同一个动作里的秒级窗口（向导一次点击
// 里 discover 完就 connect，广播触发的同步也立即拉公告），2 分钟余量足够；过期即
// 回到普通口径——地址一旦进了配置（连接成功、同步迁移过），它就不是"广播刚给的"。
const discoveryMarkTTL = 2 * time.Minute

var discoveryMarks = struct {
	mu    sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

// markDiscovered 登记一个由局域网广播（UDP 发现应答/变更广播）带回来的服务端地址。
func markDiscovered(serverURL string) {
	host := serverHost(serverURL)
	if host == "" {
		return
	}
	discoveryMarks.mu.Lock()
	discoveryMarks.until[host] = time.Now().Add(discoveryMarkTTL)
	discoveryMarks.mu.Unlock()
}

// sceneForHost 该主机走哪个环节的口径：广播刚给的（登记仍在有效期）→ 发现口径，
// 其余（用户填写/打包内置/公告下发/配置里存着的）→ 普通口径。
func sceneForHost(host string) tlsScene {
	host = normHost(host)
	discoveryMarks.mu.Lock()
	defer discoveryMarks.mu.Unlock()
	until, ok := discoveryMarks.until[host]
	if !ok {
		return tlsSceneGeneral
	}
	if time.Now().After(until) {
		delete(discoveryMarks.until, host)
		return tlsSceneGeneral
	}
	return tlsSceneDiscovery
}

// normHost 主机名规范化（小写、去空白、去 IPv6 方括号）：拨号侧与登记侧同一口径。
func normHost(host string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
}

// serverHost 从服务端地址里取主机名（"https://192.168.0.210:2227/" → "192.168.0.210"；
// 不带协议、带端口的裸地址也认）。
func serverHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "://"); i >= 0 {
		raw = raw[i+3:]
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		raw = raw[:i]
	}
	if h, _, err := net.SplitHostPort(raw); err == nil {
		raw = h
	}
	return normHost(raw)
}

/* ---------- 传输层 ---------- */

// companyTransport 连"自建服务端 / 官方 API"的统一 Transport：按目标主机**及其
// 来源**决定是否校验证书（relaxedTLSFor + sceneForHost），其余参数与
// http.DefaultTransport 一致（连接可共享）。
var companyTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		d := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second},
			Config: &tls.Config{
				ServerName:         host,
				InsecureSkipVerify: relaxedTLSFor(host, sceneForHost(host)),
			},
		}
		return d.DialContext(ctx, network, addr)
	}
	return t
}()

// newCompanyHTTPClient 连公司自建服务端（向导/公告/市场/更新/模型/语音…）的
// http.Client：超时由调用方给，传输层用 companyTransport。
func newCompanyHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: companyTransport}
}

// companyTLSConfig 给 WSS/websocket 拨号用（/hub 中继注册、语音 ws）：是否免校验
// 与 http 侧完全同一口径（发现环节的公网 IP 严格，其余一律放宽）。
func companyTLSConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, InsecureSkipVerify: relaxedTLSFor(host, sceneForHost(host))}
}
